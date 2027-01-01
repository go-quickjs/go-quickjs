package heap

import (
	"math"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestLookBetweenMarksKeepsOffTheNext: once the slots have been looked through between two
// marks none is looked at in the next one, which so finds dead what was dropped since. That
// one more cycle has been counted is no reason: the count comes after its end, and the look
// may have come before it.
func TestLookBetweenMarksKeepsOffTheNext(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts Go's cycles.
	h, err := New(Config{GoGC: func() {}, MajorMinBytes: math.MaxInt64 / 4, Checks: Checks{VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	give := func() *RootCell {
		ref, err := h.AllocObject(1, 0)
		if err != nil {
			t.Fatal(err)
		}
		return h.NewHostRoot(ObjectValue(ref))
	}
	marks := false
	h.GoMarks = func() bool { return marks }
	kept := give()
	runtime.GC()
	// With at cycles counted the last look was begun, and with end it was over. They are
	// counted on another goroutine, and a look at which one more was is made again. None is
	// made for a cycle that is counted only after a look had heard of it.
	at, end := uint64(0), uint64(0)
	look := func() {
		for {
			passed, saw := gopace.Passed(), h.hostRoots.sawCycle
			if h.SweepDroppedHostRoots(); h.hostRoots.sawCycle != saw {
				at, end = passed, gopace.Passed()
			}
			if gopace.Passed() == passed {
				return
			}
		}
	}
	look()
	for range 6 {
		give()
		now := gopace.Passed()
		marks = true
		if may := h.mayLook(now); may && now < at+2 {
			t.Fatalf("a look may be made in a mark with %d cycles counted, the last was made with %d", now, at)
		}
		marks = false
		runtime.GC()
		look()
	}
	marks = true
	if h.mayLook(at+1) || !h.mayLook(end+2) {
		t.Errorf("with a look made with %d to %d counted, one in a mark may be made with %d: %t, with %d: %t", at, end, at+1, h.mayLook(at+1), end+2, h.mayLook(end+2))
	}
	marks = false
	runtime.KeepAlive(kept)
}
