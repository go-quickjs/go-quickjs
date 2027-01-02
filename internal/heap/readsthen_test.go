package heap

import (
	"runtime"
	"testing"
)

// TestReadsAndThenNothing: a host that reads 1,000 values, keeps none and does nothing more
// with the runtime but let it look, as it is told to after a cycle of Go's, sees them go with
// the first cycle. One of five tries is to show it, for a word left in a register holds a group.
func TestReadsAndThenNothing(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for range 5 {
		g := newGroupedHost(t)
		g.give(1000)
		runtime.GC()
		g.h.CycleSeen()
		for more := true; more; {
			_, more = g.h.LookDropped()
		}
		n := g.h.HostRootsLiveCount()
		if n == 0 {
			return
		}
		t.Logf("%d values are held after one cycle", n)
	}
	t.Error("so in each of five tries")
}
