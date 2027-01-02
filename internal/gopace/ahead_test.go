package gopace

import (
	"runtime"
	"runtime/metrics"
	"testing"
)

// TestFiguresReadAhead: the look of a heap that takes more reads Go's figures before it has
// the pace's lock, and none with it held, where nobody else has looked since. Where somebody
// has, the figures are read again: one that counts a cycle less than the pace has noted would
// have it take that cycle for one more, and what was allocated since for less than none.
func TestFiguresReadAhead(t *testing.T) {
	// Serial: runs collections, and counts the looks of the process.
	h, other := NewHeap(), NewHeap()
	defer h.Close()
	defer other.Close()
	for tries := 0; ; tries++ {
		runtime.GC()
		reads := pace.reads.Load()
		h.Holds(0, h.takes.Load()+step)
		if moved.Load() == 0 && pace.reads.Load() == reads {
			break // it has looked
		}
		if tries == 20 { // a cycle asked for before may be noted meanwhile
			t.Fatalf("a look at what a heap has taken: %d reads with the lock held, and %d bytes not looked at; want none of either",
				pace.reads.Load()-reads, moved.Load())
		}
	}

	var readings [8]metrics.Sample
	reads := pace.reads.Load()
	g := readWith(samplesIn(&readings))
	runtime.GC()
	pace.mu.Lock()
	other.settle()
	pace.mu.Lock()
	noted := pace.cycles
	pace.mu.Unlock()
	if noted <= g.cycles {
		t.Fatalf("cycle %d is noted after one more than %d", noted, g.cycles)
	}
	for tries := 0; ; tries++ { // another has the lock: this look is left out
		h.Holds(0, h.takes.Load()+1) // which is too little to look for
		if h.lookAt(g, reads); moved.Load() == 0 {
			break
		}
		if tries == 1000 {
			t.Fatal("no look in 1,000")
		}
		runtime.Gosched()
	}
	pace.mu.Lock()
	defer pace.mu.Unlock()
	if pace.cycles < noted {
		t.Errorf("a look at older figures has cycle %d noted, after %d", pace.cycles, noted)
	}
}
