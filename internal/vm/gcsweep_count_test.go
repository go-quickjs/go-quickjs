package vm

import (
	"runtime"
	"testing"
)

// TestCycleCountMakesNothing: the count of Go's cycles makes nothing on Go's heap as it is
// told of one and waits for the next: over its memory limit Go would begin that for it.
func TestCycleCountMakesNothing(t *testing.T) {
	// Serial: counts allocations. Go's alone: no script runs, and it is Go's collector that would
	// begin a cycle for them.
	s := &gcSentinel{}
	if n := testing.AllocsPerRun(100, func() {
		cycleCounted(s)
		runtime.SetFinalizer(s, nil)
	}); n != 0 {
		t.Errorf("a cycle counted makes %v objects", n)
	}
}
