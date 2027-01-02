package regcomp

import (
	"math"
	"runtime"
	"testing"
)

// TestASTsAgeTwoCycles pins the window the counts chose: a compile's
// functions not called keep their ASTs through the first of the
// collector's cycles after its compile and let go of them at the second,
// the cycle count wrapping as it may.
func TestASTsAgeTwoCycles(t *testing.T) {
	t.Parallel()
	for _, born := range []uint32{0, 7, math.MaxUint32 - 1, math.MaxUint32} {
		for after, want := range []bool{false, false, true, true} {
			if got := dueAt(born+uint32(after), born); got != want {
				t.Errorf("born at %d, %d cycles on: due %v, want %v", born, after, got, want)
			}
		}
	}
}

// TestAgingMakesNothing: where no tree is to be let go of, the aging makes nothing on Go's
// heap as it is told of a cycle and waits for the next: over its memory limit Go would begin
// that for it.
func TestAgingMakesNothing(t *testing.T) {
	// Serial: counts allocations, and ages the trees of the process.
	s := &agingSentinel{}
	if n := testing.AllocsPerRun(100, func() {
		cycleAges(s)
		runtime.SetFinalizer(s, nil)
	}); n != 0 {
		t.Errorf("a cycle's aging makes %v objects", n)
	}
}
