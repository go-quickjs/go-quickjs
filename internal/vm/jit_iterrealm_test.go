//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// What is remembered of how a realm's arrays iterate (jitArrayIter) is let go of with
// the realm: a later realm's Array.prototype comes to lie where the dead one's did,
// and was taken for it, the cells that say its chains are unchanged being the dead
// one's still, which nothing clears.
func TestJITArrayIterationGoesWithItsRealm(t *testing.T) {
	t.Parallel()
	r := lookRuntime(t, true, heap.StepMode{})
	noGoCycles(t, r)
	r.jitState() // which native code has, that asks
	asked := func(re *Realm) (at Object) {
		r.InRealm(re, func() {
			if !r.jitArrayIterates() {
				t.Fatal("the realm's arrays do not iterate as they were made to")
			}
			at = r.proto.array
		})
		return at
	}
	same, last := 0, Object(0)
	for range 6 {
		at := asked(r.NewRealm())
		if at == last {
			same++
		}
		last = at
		r.heap.CollectMajor()
		if got := r.jit.arrayIter; got != (jitArrayIter{}) {
			t.Fatalf("a realm that is gone, Array.prototype at %#x, is remembered: %+v", at, got)
		}
	}
	if same == 0 {
		t.Error("no realm had its Array.prototype where the last one's was: the test shows nothing")
	}
	at := asked(r.Realm)
	r.heap.CollectMinor()
	r.heap.CollectMajor()
	if got := Object(r.jit.arrayIter.proto); got != at {
		t.Errorf("the realm that lives is remembered by %#x, want %#x", got, at)
	}
}

// The name charCodeAt is looked up by is kept by its number (jitState's
// charCodeAtKey), of which no collection is told: it is one of those never freed.
func TestJITCharCodeAtKeyStays(t *testing.T) {
	t.Parallel()
	r := lookRuntime(t, true, heap.StepMode{})
	r.jitState() // which native code has, that asks
	if !r.jitStringMethod().IsObject() {
		t.Fatal("String.prototype.charCodeAt is not the intrinsic")
	}
	if key := r.jit.charCodeAtKey; !r.atoms.keeps(uint32(key)) {
		t.Errorf("the atom %d may be freed", key)
	}
}
