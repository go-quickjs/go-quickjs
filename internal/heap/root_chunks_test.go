package heap

import (
	"math"
	"runtime"
	"testing"
)

// small is a value that says i and names nothing.
func small(i int32) Value { return Value(math.Float64bits(float64(i))) }

// inChunks is a heap that was given n values, and their cells.
func inChunks(t *testing.T, n int) (*Heap, []*RootCell) {
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	cells := make([]*RootCell, n)
	for i := range cells {
		cells[i] = h.NewHostRoot(small(int32(i)))
	}
	return h, cells
}

// slotsHeld is how many slots t has memory for.
func (t *hostRootTable) slotsHeld() (n int) {
	for i := range t.chunks {
		n += cap(t.chunks[i].slots)
	}
	return n
}

// TestEmptyChunksAreLetGoOf: the slots of values that are gone go too, a chunk at a time,
// and a slot made in the place of one that went is not taken for it.
func TestEmptyChunksAreLetGoOf(t *testing.T) {
	t.Parallel()
	const n = 100*rootSlots - 1
	h, cells := inChunks(t, n)
	table := &h.hostRoots
	if held := table.slotsHeld(); held < n || held > n+2*rootSlots {
		t.Fatalf("%d slots are held for %d values", held, n)
	}
	const which = 50 * rootSlots
	kept := cells[which]
	for _, c := range cells {
		if c != kept {
			h.ReleaseHostRoot(c)
		}
	}
	h.SweepDroppedSinceCycle()
	if held := table.slotsHeld(); held > 2*rootSlots {
		t.Errorf("%d slots are held for one value, want its chunk and the first", held)
	}
	if v, ok := h.ReadHostRoot(kept); !ok || v != small(which) {
		t.Errorf("the value that is kept reads as %v, %v", v, ok)
	}
	// As many again: the places are taken anew.
	again := make([]*RootCell, n-1)
	for i := range again {
		again[i] = h.NewHostRoot(small(-int32(i)))
	}
	if got := len(table.chunks); got != 100 {
		t.Errorf("%d chunks for as many values as before, which had 100", got)
	}
	for i, c := range cells {
		if c != kept && table.freeSlot(c.slot, c.gen) {
			t.Fatalf("the cell of value %d, let go of before, let go of a later one", i)
		}
	}
	runtime.KeepAlive(cells)
	for i, c := range again {
		if v, ok := h.ReadHostRoot(c); !ok || v != small(-int32(i)) {
			t.Fatalf("value %d reads as %v, %v", i, v, ok)
		}
	}
}

// TestSaturatedChunkStays: a chunk with a slot whose generations have come to their end is
// not made anew, for no generation is left that such a slot's cells do not name.
func TestSaturatedChunkStays(t *testing.T) {
	t.Parallel()
	h, cells := inChunks(t, rootSlots-1)
	h.hostRoots.endNext()
	last := h.NewHostRoot(small(1))
	if last.slot != rootSlots {
		t.Fatalf("the value has the slot %d, want the second chunk's first", last.slot)
	}
	h.ReleaseHostRoot(last)
	h.SweepDroppedSinceCycle()
	if h.hostRoots.chunks[1].slots == nil {
		t.Fatal("the chunk of a slot with no generation left was let go of")
	}
	if next := h.NewHostRoot(small(2)); next.slot == last.slot {
		t.Errorf("the slot %d was given again", last.slot)
	}
	runtime.KeepAlive(cells)
}

// TestFewValuesHaveFewSlots: a runtime that is given next to nothing has no whole chunk.
func TestFewValuesHaveFewSlots(t *testing.T) {
	t.Parallel()
	h, _ := inChunks(t, 1)
	if held := h.hostRoots.slotsHeld(); held > rootsFirst {
		t.Errorf("%d slots are held for one value", held)
	}
}
