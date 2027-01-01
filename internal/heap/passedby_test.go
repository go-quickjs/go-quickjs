package heap

import (
	"math"
	"math/rand"
	"runtime"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestGoCyclePaysForItself: a small heap is collected after any cycle of Go's that the
// host ran, and after another once it has made as much as it had in use. One that such a
// cycle has passed by, and that has made anything since its last collection, is worth one
// once its runtime is left alone, and is asked to be looked at; a collection ends that.
func TestGoCyclePaysForItself(t *testing.T) {
	// Serial: forces a cycle of Go's.
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.OpenHandleScope()
	h.PinValue(ObjectValue(stepsArray(t, h, KindValueArray, 64<<10)))
	hosts := func(known bool) { // whether a cycle that comes is known for the host's
		if h.hostCycles = math.MaxUint64; known {
			h.hostCycles = 0
		}
	}
	h.CollectAll()
	h.IdleOver()
	h.IdleWanted()
	had := h.inUse()
	if had < 512<<10 || had > h.cfg.MajorMinBytes || h.IdleWorth() {
		t.Fatalf("%d KB are in use, worth a collection at rest: %v; want a small heap that is not", had>>10, h.IdleWorth())
	}
	hosts(false)
	majors := h.stats.MajorGCs
	if h.AfterGoCycle() || h.passedBy || h.IdleWanted() {
		t.Fatal("a cycle has a heap looked at that has made nothing since it was collected, and of which the host dropped nothing")
	}
	const each = 32 << 10
	stepsArray(t, h, KindValueArray, 4<<10-16)
	for made := uint64(each); made < had*3/4; made += each {
		if h.AfterGoCycle() {
			t.Fatalf("collected with %d KB made of %d that had been in use", made>>10, had>>10)
		}
		if !h.IdleWorth() || !h.IdleSoon() || h.IdleWanted() != (made == each) {
			t.Fatalf("passed by with %d KB made: worth a collection at rest %v, soon %v; want both, and to be looked at once", made>>10, h.IdleWorth(), h.IdleSoon())
		}
		stepsArray(t, h, KindValueArray, 4<<10-16)
	}
	for range 16 {
		stepsArray(t, h, KindValueArray, 4<<10-16)
	}
	if !h.AfterGoCycle() || h.stats.MajorGCs != majors+1 {
		t.Errorf("%d major collections after a cycle with %d KB made, %d in use before; want 1", h.stats.MajorGCs-majors, (h.madeAll()-h.hostRoots.madeThen)>>10, had>>10)
	}
	if h.passedBy {
		t.Error("passed by still, though collected since")
	}
	stepsArray(t, h, KindValueArray, 4<<10-16)
	if h.AfterGoCycle() || !h.passedBy {
		t.Error("the heap is not passed by the cycle that follows")
	}
	for !h.goPace.Collect(runtime.GC, nil) {
		runtime.Gosched() // one that a test before this asked for may be under way
	}
	for !gopace.Await(time.Second) {
	}
	if !h.AfterGoCycle() || h.passedBy {
		t.Error("the heap was not collected after a cycle it had asked for, which the host may have asked for as well")
	}
	stepsArray(t, h, KindValueArray, 4<<10-16)
	if h.AfterGoCycle() {
		t.Error("the heap was collected twice for a cycle it had asked for")
	}
	hosts(true)
	h.AfterGoCycle() // those that were
	runtime.GC()
	majors = h.stats.MajorGCs
	if !h.AfterGoCycle() || h.stats.MajorGCs != majors+1 || h.passedBy {
		t.Error("a small heap was not collected after a cycle the host had Go run")
	}
}

// TestPaceIsToldWhatIsMade: whatever is allocated, and however, the pace of Go's collector
// has been told of it at once, but for what is used of the piece the heap allocates from.
func TestPaceIsToldWhatIsMade(t *testing.T) {
	t.Parallel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	rng := rand.New(rand.NewSource(1))
	var overflowed, large int
	most := uint64(0)
	for range 50_000 {
		size := 8 + rng.Intn(100)
		switch rng.Intn(200) {
		case 0:
			size = 2*MaxImmixObjSize + rng.Intn(64<<10)
			large++
		case 1, 2, 3, 4, 5, 6, 7, 8:
			size = 1000 + rng.Intn(3000) // seldom fits in a hole
		}
		was := h.ovCursor
		ref, err := h.AllocRawArray(uint32(size))
		if err != nil {
			t.Fatal(err)
		}
		if rng.Intn(8) == 0 {
			h.PinValue(ObjectValue(ref))
		}
		if h.ovCursor != was {
			overflowed++
		}
		if told := h.goPace.AllMade(); told != h.totalAllocated {
			t.Fatalf("after one of %d bytes the pace has been told of %d, %d are counted", size, told, h.totalAllocated)
		}
		most = max(most, uint64(h.cursor-h.cursorAtReconcile))
		h.Safepoint()
	}
	if most > BlockSize || most == 0 {
		t.Errorf("up to %d bytes were not told of, want no more than a piece's %d", most, BlockSize)
	}
	if overflowed == 0 || large == 0 || h.stats.MinorGCs == 0 {
		t.Errorf("%d in an overflow block, %d large, %d collections: want some of each", overflowed, large, h.stats.MinorGCs)
	}
}
