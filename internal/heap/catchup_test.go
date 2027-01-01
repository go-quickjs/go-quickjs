package heap

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestCatchUp: a host that has got ahead of Go's collector with what it may have dropped
// waits between turns for a cycle, and the heap is collected for what that found; for no
// longer than waitMost where the cycle takes its time, and not again before it has
// allocated more; and no more for what turned out to be kept.
func TestCatchUp(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	// gate, while it is held, keeps h's own cycles from beginning.
	var gate sync.Mutex
	var begun atomic.Int32
	h, err := New(Config{GoGC: func() { begun.Add(1); gate.Lock(); gate.Unlock(); runtime.GC() }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const size = 4 << 20
	text := strings.Repeat("x", size)
	give := func(n int) (cells []*RootCell) {
		for range n {
			s, err := h.AllocFlatASCIIString(text)
			if err != nil {
				t.Fatal(err)
			}
			cells = append(cells, h.NewHostRoot(StringValue(s)))
		}
		return cells
	}
	// The pace asks for cycles of its own, which are not h's, at a major collection.
	major := func() {
		h.CollectMajor()
		for !gopace.Await(waitMost) {
		}
	}
	// caught calls in, as a host does turn after turn, until the heap was collected for a
	// cycle or there is nothing to wait for. A call that goes on without has waited its
	// time.
	caught := func() bool {
		for h.hostRoots.behind {
			h.hostRoots.waitedAt, h.stats.WaitedMost = 0, 0
			if h.CatchUp() {
				return true
			}
			if waited := time.Duration(h.stats.WaitedMost); waited < waitMost {
				t.Errorf("went on after %v, want %v", waited, waitMost)
				return false
			}
		}
		return false
	}
	major()
	give(2)
	major()
	if h.CatchUp() || h.stats.CatchUps != 0 {
		t.Error("waited for 8 MB")
	}

	// A cycle that ends in time, or in the time of some turns.
	kept := give(40)
	major()
	if h.hostRoots.behind == false {
		t.Fatal("not behind with 160 MB")
	}
	kept = nil
	if !caught() {
		t.Error("no collection for 168 MB dropped")
	}
	if n := h.MemoryStats().LargeObjectBytes; n >= 8*size {
		t.Errorf("%d MB are left of what was dropped", n>>20)
	}

	// One that does not: the host goes on, waits again once it has allocated more, at an
	// allocation as well, and is caught up with in the end.
	gate.Lock()
	was := begun.Load()
	kept = give(40)
	h.CollectMajor()
	for begun.Load() == was { // one of the pace's may be under way
		h.hostRoots.waitedAt = 0
		h.CatchUp()
	}
	h.hostRoots.waitedAt = 0
	waits := h.stats.CatchUps
	for range 3 {
		if h.CatchUp() {
			t.Fatal("caught up with by a cycle that is not over")
		}
	}
	if n := h.stats.CatchUps - waits; n != 1 {
		t.Errorf("waited %d times with nothing allocated, want 1", n)
	}
	kept = append(kept, give(3)...)
	if n := h.stats.CatchUps - waits; n < 2 {
		t.Errorf("waited %d times by 12 MB later, want 2 at least", n)
	}
	runtime.KeepAlive(kept)
	kept = nil
	gate.Unlock()
	for range 1000 {
		if give(1); h.MemoryStats().LargeObjectBytes < 40*size {
			break
		}
		h.Safepoint()
	}
	if n := h.MemoryStats().LargeObjectBytes; n >= 40*size {
		t.Errorf("%d MB are left once the cycle is over", n>>20)
	}

	// Kept: a cycle finds them alive, and nothing waits for them again.
	kept = give(40)
	major()
	caught()
	waits = h.stats.CatchUps
	major()
	h.hostRoots.waitedAt = 0
	if h.CatchUp(); h.stats.CatchUps != waits {
		t.Error("waited for what was found alive")
	}

	// 40 MB more that may have been dropped: a short call into the runtime does not pay
	// for asking.
	kept = append(kept, give(10)...)
	major()
	asked := gopace.GoalsAsked()
	for range 1000 {
		h.CatchUp()
	}
	if n := gopace.GoalsAsked() - asked; asked == 0 || n != 0 {
		t.Errorf("Go's figures read %d times in 1,000 calls, %d before; want 0, and some", n, asked)
	}
	runtime.KeepAlive(kept)
}
