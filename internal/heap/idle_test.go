package heap

import (
	"errors"
	"runtime"
	"testing"
	"time"
)

// idleHeap is a heap that marks in steps, with some 6 MB alive and as much let go
// of.
func idleHeap(t *testing.T) (*Heap, Ref) {
	t.Helper()
	h, root := stepsHeap(t, StepMode{})
	for i := uint32(0); i < 200; i++ {
		h.StoreElem(root, i%100, ObjectValue(stepsArray(t, h, KindValueArray, 8000)))
	}
	return h, root
}

// CollectIdle makes the collection a step at a time, and at its end memory is given
// back; a heap that has allocated little since is not worth another.
func TestCollectIdleInSteps(t *testing.T) {
	t.Parallel()
	h, _ := idleHeap(t)
	if !h.IdleWorth() {
		t.Fatalf("not worth it with %d KB made", h.SinceGivenBack()>>10)
	}
	before, had := h.stats, h.MemoryStats().CommittedHeapBytes
	n := 0
	for h.CollectIdle(0) {
		if n++; !h.MarkOpen() || h.stats.MajorGCs != before.MajorGCs {
			t.Fatalf("after step %d the mark is open: %v, %d major collections", n, h.MarkOpen(), h.stats.MajorGCs-before.MajorGCs)
		}
		if n == 10000 {
			t.Fatal("it does not end")
		}
	}
	if n == 0 || h.MarkOpen() || h.stats.MajorGCs != before.MajorGCs+1 || h.stats.GivenBack != before.GivenBack+1 {
		t.Errorf("%d steps, the mark open: %v, %d major collections, memory given back %d times; want some, closed, 1 and 1",
			n, h.MarkOpen(), h.stats.MajorGCs-before.MajorGCs, h.stats.GivenBack-before.GivenBack)
	}
	if has := h.MemoryStats().CommittedHeapBytes; has >= had {
		t.Errorf("%d KB committed, of %d before", has>>10, had>>10)
	}
	if h.IdleWorth() {
		t.Errorf("worth it again with %d KB made", h.SinceGivenBack()>>10)
	}
	h.VerifyHeap()
}

// Where much was allocated while the mark was open, what died of it is kept, so
// that CollectIdle has another made, and only then.
func TestCollectIdleAgainWhereBehind(t *testing.T) {
	t.Parallel()
	for _, arrays := range []int{1, 100} {
		h, root := idleHeap(t)
		before := h.stats.GivenBack
		if !h.CollectIdle(0) {
			t.Fatal("it ended in one step")
		}
		for range arrays {
			h.StoreElem(root, 0, ObjectValue(stepsArray(t, h, KindValueArray, 1000)))
		}
		for n := 0; h.CollectIdle(0); n++ {
			if n == 10000 {
				t.Fatal("it does not end")
			}
		}
		want := uint64(1)
		if arrays == 100 {
			want = 2
		}
		if got := h.stats.GivenBack - before; got != want {
			t.Errorf("%d collections with %d arrays made meanwhile, want %d", got, arrays, want)
		}
		h.VerifyHeap()
	}
}

// CollectIdle makes steps where a script's collections make none, and is CollectAll
// in a small heap; where no collection may be made it does nothing.
func TestCollectIdleWithoutSteps(t *testing.T) {
	t.Parallel()
	h, _ := idleHeap(t)
	h.SetSteps(StepMode{})
	if !h.CollectIdle(0) || !h.MarkOpen() {
		t.Error("a large heap is collected at a stroke")
	}
	h, root := stepsHeap(t, StepMode{})
	h.StoreElem(root, 0, ObjectValue(stepsArray(t, h, KindValueArray, 1000)))
	h.CollectMajor()
	before := h.stats
	h.EnterNoGC()
	if h.CollectIdle(0) || h.stats.MajorGCs != before.MajorGCs {
		t.Error("collected where no collection may be made")
	}
	h.LeaveNoGC()
	if h.CollectIdle(0) || h.stats.MajorGCs != before.MajorGCs+1 || h.stats.GivenBack != before.GivenBack+1 {
		t.Errorf("%d major collections, want 1", h.stats.MajorGCs-before.MajorGCs)
	}
}

// An idle heap keeps no more blocks than there is something alive in, wherever in
// their chunks they lie, and nothing a deep call left on the value stack; a heap whose
// system refuses keeps them. What is given back is used again.
func TestCollectIdleGivesFreeBlocks(t *testing.T) {
	t.Parallel()
	unfenced(t, "what it freed waits, neither given back nor used")
	for _, refused := range []bool{false, true} {
		discarded := uint64(0)
		h, err := New(Config{Hooks: &ReserveHooks{KeepsWarm: func() bool { return false }, Discard: func(mem []byte) error {
			if refused {
				return errors.New("the pages stay")
			}
			discarded += uint64(len(mem))
			return osDiscard(mem)
		}}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		stack, err := h.NewValueStack(1 << 16)
		if err != nil {
			t.Fatal(err)
		}
		if err := stack.Commit(1 << 16); err != nil {
			t.Fatal(err)
		}
		if err := stack.RaiseHighWater(1 << 15); err != nil {
			t.Fatal(err)
		}
		var roots, kept []Ref
		h.TraceRoots = func(v *Visitor) {
			for _, r := range roots {
				v.VisitRef(r)
			}
			for _, r := range kept {
				v.VisitRef(r)
			}
		}
		fill := func() {
			for i := range 200_000 {
				ref, err := h.AllocRawArray(112)
				if err != nil {
					t.Fatal(err)
				}
				if roots = append(roots, ref); i%20_000 == 0 {
					kept = append(kept, ref)
				}
				h.Safepoint()
			}
		}
		idle := func() {
			for n := 0; h.CollectIdle(0); n++ {
				if n == 10_000 {
					t.Fatal("it does not end")
				}
			}
			h.GiveFree()
		}
		for range 2 { // the second time of blocks that were given back
			fill()
			roots = nil
			idle()
			h.VerifyHeap()
			if n := (h.MemoryStats().CommittedHeapBytes - h.cage.stackBytes) / BlockSize; !goMemory && !refused && osPageSize <= BlockSize && n > uint64(len(kept)) {
				t.Errorf("%d blocks are committed with %d objects alive", n, len(kept))
			}
			if n := h.cage.givenBlocks; (n != 0) != (!goMemory && !refused) {
				t.Errorf("refused %v: %d blocks are given back one by one", refused, n)
			}
		}
		if (discarded >= stack.commBytes) != (!goMemory && !refused) {
			t.Errorf("refused %v: %d KB given back, of a stack of %d KB and blocks", refused, discarded>>10, stack.commBytes>>10)
		}
		kept = nil
		idle()
		if n := h.cage.committedBytes - h.cage.stackBytes; n != 0 || h.cage.givenBlocks != 0 {
			t.Errorf("%d KB of chunks are committed with nothing alive, %d blocks of them given back", n>>10, h.cage.givenBlocks)
		}
		fill()
		h.CollectMajor()
		h.VerifyHeap()
	}
}

// The first heaps of a process that are at rest keep a nursery's blocks, and no more of
// them; one that is closed leaves its place to another.
func TestRestingHeapsKeepSome(t *testing.T) {
	// Serial: how many keep some is the process's.
	unfenced(t, "what it freed waits, neither given back nor used")
	rest := func() (h *Heap, kept uint64) {
		h, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.Close() })
		for range 400_000 {
			if _, err := h.AllocRawArray(112); err != nil {
				t.Fatal(err)
			}
			h.Safepoint()
		}
		for h.CollectIdle(time.Millisecond) {
		}
		h.GiveFree()
		return h, h.MemoryStats().CommittedHeapBytes
	}
	var keep []*Heap
	for range restHeaps + 3 {
		switch h, kept := rest(); {
		case kept != 0 && kept <= h.cfg.MinorTrigger:
			keep = append(keep, h)
		case kept != 0 && !goMemory:
			t.Errorf("a heap at rest keeps %d KB, want %d at most", kept>>10, h.cfg.MinorTrigger>>10)
		}
	}
	if goMemory {
		return
	}
	if len(keep) == 0 || len(keep) > restHeaps {
		t.Fatalf("%d heaps at rest keep some, want %d at most", len(keep), restHeaps)
	}
	if _, kept := rest(); kept != 0 {
		t.Errorf("another keeps %d KB", kept>>10)
	}
	keep[0].Close()
	if _, kept := rest(); kept == 0 {
		t.Error("where one was closed another keeps none")
	}
}

// An idle collection lets go of the roots whose cells the host has dropped, and of what
// they alone kept.
func TestCollectIdleDroppedRoots(t *testing.T) {
	// Serial: forces collections.
	h, _ := idleHeap(t)
	const size = 1 << 20
	for range 20 {
		ref, err := h.AllocRawArray(size)
		if err != nil {
			t.Fatal(err)
		}
		if h.NewHostRoot(ObjectValue(ref)) == nil {
			t.Fatal("no root")
		}
	}
	had := h.MemoryStats().LargeObjectBytes
	for end := time.Now().Add(20 * time.Second); had-h.MemoryStats().LargeObjectBytes < 19*size; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d KB of large objects are left, of %d", h.MemoryStats().LargeObjectBytes>>10, had>>10)
		}
		runtime.GC()
		for h.CollectIdle(0) {
		}
	}
}

// A host that goes on calling while CollectIdle's mark is open, and allocates little,
// makes none of its steps: they are not for its calls to pay.
func TestCollectIdleStepsAreItsOwn(t *testing.T) {
	t.Parallel()
	h, _ := idleHeap(t)
	if !h.CollectIdle(0) || !h.MarkOpen() {
		t.Fatal("no mark is open")
	}
	steps, minors := h.Steps().Steps, h.stats.MinorGCs
	h.AgeForTest(time.Hour)
	h.steps.ended += -time.Hour
	for range 10 * quietTurns {
		h.TurnEnded()
		h.Safepoint()
	}
	if got := h.Steps().Steps; got != steps || h.stats.MinorGCs != minors || !h.MarkOpen() {
		t.Errorf("%d steps and %d minor collections in turns that do nothing, the mark open: %v; want none, and open", got-steps, h.stats.MinorGCs-minors, h.MarkOpen())
	}
	for h.CollectIdle(0) {
	}
	if h.MarkOpen() {
		t.Error("the mark is open still")
	}
}
