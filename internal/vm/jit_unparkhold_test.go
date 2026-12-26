//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"testing"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitUnparkHoldCase is what of parked code dies as it is put back: the
// last reference to x but the code's, which f's code holds in a slot of its own
// or in the source of a pool it takes from (pool). fails has an object of
// f's code's die before, so that the code is let go of and its pools alone
// are put back.
type jitUnparkHoldCase struct {
	name, src, call string
	want            float64
	pool, fails     bool
}

const jitUnparkHoldPool = `
	function x(n) { this.v = n }
	delete x.prototype.constructor;
	function g(x, n) { return new x(n) }
	function f(x, n) { var s = 0; for (var i = 0; i < n; i++) s += g(x, i).v; return s }`

var jitUnparkHoldCases = []jitUnparkHoldCase{
	{"entry", `
	function make(k) { return function x(i) { return i * k } }
	var x = make(7);
	function f(x, n) { var s = 0; for (var i = 0; i < n; i++) s += x(i); return s }`, `f(x, 20)`, 7 * 190, false, false},
	{"pool", jitUnparkHoldPool, `for (var i = 0; i < 4; i++) g(x, 3); f(x, 20)`, 190, true, false},
	{"pool of code let go", jitUnparkHoldPool, `for (var i = 0; i < 4; i++) g(x, 3); f(x, 20)`, 190, true, true},
}

// Parked code is put back whole or let go of, also where a collection ends
// between the reading of what it held and the writing back, and the
// program holds none of it any longer: no slot of code put back in the
// cache is left without what it held. x is let go of there and collections
// forced: x held by a slot of f's entry; by the source of a pool alone,
// which f's code and g's share, each put back; and by that pool as f's
// code, an object of its own dead, is let go of and the pool put back for
// g's. With the collector idle and marking.
func TestJITUnparkHoldsWhatItRead(t *testing.T) {
	// Serial: forces collections (runtime.GC), as its subtests do.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range jitUnparkHoldCases {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: forces collections (runtime.GC).
				if marking {
					jitMarkingForTest(t)
				}
				jitFlushForTest(t)
				r := jitRuntimeForTest(t, Config{JIT: true})
				if _, err := r.Run(compileForTest(t, c.src)); err != nil {
					t.Fatal(err)
				}
				round := compileForTest(t, c.call)
				for i := range 300 {
					if v, err := r.Run(round); err != nil || v.Number() != c.want {
						t.Fatalf("round %d: %v, %v", i, v, err)
					}
					r.jitDrain()
				}
				s := r.jit
				fe := s.regCache[r.jitRegKeyOf(jitGlobalClosure(r, "f"))]
				if fe == nil || fe.code == nil || fe.keep == nil {
					t.Fatal("f not compiled")
				}
				var dead weak.Pointer[byte]
				if c.fails {
					o := r.NewObject()
					fe.keep.holders, dead = append(fe.keep.holders, o), weak.Make((*byte)(unsafe.Pointer(o)))
				}
				// x is held by the test alone, and the code: the turns after end
				// with what the calls' caches hold let go of.
				held := r.global.getOwn(r.atoms.intern("x")).value().Object()
				at := unsafe.Pointer(held)
				if !c.pool {
					// Code holds a callee's closure.
					at = unsafe.Pointer(held.fn().closure)
				}
				for range 3 {
					if _, err := r.Run(compileForTest(t, `x = null`)); err != nil {
						t.Fatal(err)
					}
				}
				s.jitRegPark()
				x := weak.Make((*byte)(at))
				at = nil

				// The entries whose code or pools hold x, each with every slot
				// parking cleared of it.
				type parked struct {
					e     *jitRegEntry
					name  string
					slots []*unsafe.Pointer
				}
				var all []parked
				inEntry, inPool := 0, 0
				poolSlots := map[*abi.ObjectPool][]*unsafe.Pointer{}
				for key, e := range s.regParked {
					p := parked{e: e, name: key.Value().Name}
					has := false
					if c.pool {
						// Held by the pool's source alone.
						e.parked.slots = slices.DeleteFunc(e.parked.slots, func(sl jitParkSlot) bool {
							return sl.w == x || c.fails && e == fe && sl.w != dead
						})
					}
					add := func(l []jitParkSlot, n *int) {
						for _, sl := range l {
							p.slots = append(p.slots, sl.at)
							if sl.w == x {
								*n, has = *n+1, true
							}
						}
					}
					add(e.parked.slots, &inEntry)
					for _, pool := range e.parked.pools {
						if rp := s.parkedPools[pool]; rp != nil {
							add(rp.slots, &inPool)
							for _, sl := range rp.slots {
								poolSlots[pool] = append(poolSlots[pool], sl.at)
							}
						}
					}
					if has {
						all = append(all, p)
					}
				}
				// f's code holds x; or f's and g's share the one pool that does.
				want := [3]int{1, 1, 0}
				if c.pool {
					want = [3]int{2, 0, 2}
				}
				if got := [3]int{len(all), inEntry, inPool}; got != want {
					t.Fatalf("x is held by %d of the parked entries, in %d slots of theirs and %d of their pools, not %v", len(all), inEntry, inPool, want)
				}

				// The test's reference to x goes at the first writing back.
				asked, died := 0, false
				s.parkedHeld = func() {
					asked++
					held = nil
					for range 3 {
						runtime.GC()
					}
					died = x.Value() == nil
				}
				back := 0
				if c.fails {
					// f's code, whose object is dead already, is let go of first,
					// and the pool's source put back whole, for g's to take.
					for range 3 {
						runtime.GC()
					}
					if s.jitRegUnpark(fe) || fe.code != nil {
						t.Fatal("f's code, whose object died, was put back")
					}
					for pool, l := range poolSlots {
						for _, sl := range l {
							if *sl != nil || s.parkedPools[pool] != nil {
								continue
							}
							t.Fatal("a pool was put back with a slot of its source empty: what it held died as it was")
						}
					}
				}
				for _, p := range all {
					if p.e == fe && c.fails {
						continue
					}
					if !s.jitRegUnpark(p.e) {
						if p.e.code != nil || s.regCache[p.e.key] == p.e {
							t.Fatalf("%s's code, not put back, was not let go of", p.name)
						}
						continue
					}
					back++
					for i, sl := range p.slots {
						if *sl == nil {
							t.Fatalf("%s's code was put back with slot %d of %d empty: what it held died as it was", p.name, i, len(p.slots))
						}
					}
				}
				s.parkedHeld = nil
				if x.Value() == nil || died {
					t.Fatal("x, held by code put back, is dead")
				}
				// Every entry is back whole, but f's where it was let go of and
				// its pool put back for it.
				wantBack := len(all)
				if c.fails {
					wantBack--
				}
				if asked != len(all) || back != wantBack {
					t.Fatalf("%d writings back, %d entries put back, not %d and %d", asked, back, len(all), wantBack)
				}
				if err := regLinksHeldForTest(s); err != nil {
					t.Fatal(err)
				}
				if !c.pool {
					return
				}
				if len(s.parkedPools) != 0 {
					t.Fatalf("%d pools parked still, their code put back", len(s.parkedPools))
				}
				// The code runs on, with x again.
				r.global.getOwn(r.atoms.intern("x")).setValue(Obj((*Object)(unsafe.Pointer(x.Value()))))
				for i := range 20 {
					if v, err := r.Run(round); err != nil || v.Number() != c.want {
						t.Fatalf("put back, round %d: %v, %v", i, v, err)
					}
				}
			})
		}
	}
}
