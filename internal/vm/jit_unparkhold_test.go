//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"
	"unsafe"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// jitUnparkHoldCase is what parked code holds of x, a function, which the
// test holds beside it: its closure in a slot of f's code's own, or x in the
// source of a pool that code takes from (pool). fails has an object of f's
// code's die before, so that the code is let go of and its pools alone are
// put back.
type jitUnparkHoldCase struct {
	name, src, call string
	want            float64
	pool, fails     bool
}

const jitUnparkHoldPool = `
	function x(n) { this.v = n }
	delete x.prototype.constructor;
	var made = new x(1);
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

// Parked code is put back whole or let go of, also where one of Go's
// collections ends between the reading of what it held and the writing back,
// and the program holds none of it any longer: no slot of code put back in
// the cache is left without what it held. x is held by a slot of f's entry;
// by the source of a pool alone, which f's code and g's share, each put
// back; and by that pool as f's code, an object of its own dead by a
// collection of the engine's heap while parked, is let go of and the pool
// put back for g's. With the collector idle and marking.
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
					countSkipf(t, "f not compiled")
				}
				if c.fails {
					// Listed, as a store into the code's keep is (jitYoung).
					fe.keep.holders = append(fe.keep.holders, r.NewObject())
					s.young.entry(fe)
				}
				// x is held by the test alone, and the code: the turns after end
				// with what the calls' caches hold let go of.
				held := globalObject(r, "x")
				root := r.NewHostRoot(Obj(held))
				at := (*byte)(unsafe.Pointer(r.objFn(held).closure))
				for range 3 {
					if _, err := r.Run(compileForTest(t, `x = null`)); err != nil {
						t.Fatal(err)
					}
				}
				s.jitRegPark()
				x := weak.Make(at)
				at = nil

				// The entries whose code or pools hold x: f's code its closure,
				// or f's and g's the one pool whose source has x its constructor.
				type parked struct {
					e     *jitRegEntry
					name  string
					slots []*unsafe.Pointer
				}
				var all []parked
				for key, e := range s.regParked {
					p := parked{e: e, name: key.Value().Name}
					has := false
					for _, sl := range e.parked.slots {
						p.slots = append(p.slots, sl.at)
						has = has || !c.pool && sl.w == x
					}
					for _, pool := range e.parked.pools {
						rp := s.parkedPools[pool]
						if rp == nil {
							continue
						}
						for _, sl := range rp.slots {
							p.slots = append(p.slots, sl.at)
						}
						src := (*jitPoolSource)(pool.Source)
						has = has || c.pool && src != nil && src.ctor == held
					}
					if has {
						all = append(all, p)
					}
				}
				want := 1
				if c.pool {
					want = 2
				}
				if len(all) != want {
					t.Fatalf("x is held by %d of the parked entries, not %d", len(all), want)
				}
				if c.fails {
					// f's code, whose object dies, is let go of first, and the
					// pool put back whole, for g's to take.
					r.heap.CollectMajor()
				}

				// Go's collections as the slots are written back.
				asked, died := 0, false
				s.parkedHeld = func() {
					asked++
					for range 3 {
						runtime.GC()
					}
					died = died || x.Value() == nil
				}
				back := 0
				if c.fails {
					if s.jitRegUnpark(fe) || fe.code != nil {
						t.Fatal("f's code, whose object died, was put back")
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
					countSkipf(t, "%d writings back, %d entries put back, not %d and %d", asked, back, len(all), wantBack)
				}
				if err := regLinksHeldForTest(s); err != nil {
					t.Fatal(err)
				}
				if c.pool && len(s.parkedPools) != 0 {
					t.Fatalf("%d pools parked still, their code put back", len(s.parkedPools))
				}
				// The code runs on, with x again: where a pool's source has it,
				// the code put back alone held it through collections of its
				// heap.
				if c.pool {
					r.ReleaseHostRoot(root)
				}
				r.heap.CollectMinor()
				r.heap.CollectMajor()
				if err := r.SetProp(Obj(r.Global()), r.Intern("x"), Obj(held)); err != nil {
					t.Fatal(err)
				}
				for i := range 20 {
					if v, err := r.Run(round); err != nil || v.Number() != c.want {
						t.Fatalf("put back, round %d: %v, %v", i, v, err)
					}
				}
			})
		}
	}
}
