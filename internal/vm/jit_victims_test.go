//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// TestJITVictimsTotalOrder: what makeRoom reclaims is in one order however
// the cache's maps give it. Refusals of functions with no state, numbered
// by their compiles (jitState's regSerial), and the states of other
// functions, numbered as states are made (jitState's serial), share a class
// and an epoch, and their numbers meet: tied, they had been taken in the
// order the maps gave them, which differs from one listing to the next.
func TestJITVictimsTotalOrder(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	s := r.jitState()
	if s.regCache == nil {
		s.regCache = map[jitKey]*jitRegEntry{}
	}
	if s.regLearned == nil {
		s.regLearned = map[jitKey]*jitEntry{}
	}
	const n = 64
	var fns []*bytecode.Function
	var keys []jitKey
	name := map[any]int{}
	for i := range n {
		// A refusal of a function with no state, its compile's number i+1;
		// and the state of another function, its own number i+1 too.
		fe, fl := &bytecode.Function{}, &bytecode.Function{}
		fns = append(fns, fe, fl)
		ke := jitKey{weak.Make(fe), r.jitRealmKey()}
		kl := jitKey{weak.Make(fl), r.jitRealmKey()}
		keys = append(keys, ke, kl)
		e := &jitRegEntry{key: ke, serial: uint32(i + 1), bytes: 64}
		l := &jitEntry{jitLearned: &jitLearned{reg: true}}
		l.serial, l.regCounted, l.bytes = uint64(i+1), true, 64
		s.regCache[ke], s.regLearned[kl] = e, l
		name[e], name[l] = 2*i, 2*i+1
	}
	t.Cleanup(func() {
		for _, k := range keys {
			delete(s.regCache, k)
			delete(s.regLearned, k)
		}
	})
	order := func() []int {
		if !s.listVictims(s.epoch(), 0) {
			t.Fatal("nothing listed")
		}
		var got []int
		for s.victimHeap > 0 {
			x := s.victimTake()
			if x.re != nil {
				got = append(got, name[x.re])
			} else if x.e != nil {
				got = append(got, name[x.e])
			}
		}
		// What was taken holds nothing of the cache's in the list.
		for i := range s.victims {
			// Field by field: the type is compared by nothing else.
			v := &s.victims[i]
			if v.key != (jitKey{}) || v.bl != (weak.Pointer[regCode]{}) || v.tu != nil || v.e != nil || v.re != nil || v.l != nil ||
				v.reg || v.compiled || v.class != 0 || v.used != 0 || v.serial != 0 || v.bytes != 0 {
				t.Fatalf("victim %d taken is still in the list", i)
			}
		}
		s.victims, s.victimsAt, s.victimHeap, s.victimLeft = nil, 0, 0, 0
		return got
	}
	first := order()
	if len(first) != 2*n {
		t.Fatalf("listed %d of the %d victims", len(first), 2*n)
	}
	// Each state before the refusal of its number, the numbers rising.
	for i, got := range first {
		if want := i ^ 1; got != want {
			t.Fatalf("victim %d is %d, want %d (order %v)", i, got, want, first)
		}
	}
	for range 20 {
		if got := order(); !slices.Equal(got, first) {
			t.Fatalf("listed in another order:\n%v\nthen\n%v", first, got)
		}
	}
	runtime.KeepAlive(fns)
}
