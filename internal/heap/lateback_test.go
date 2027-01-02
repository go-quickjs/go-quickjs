package heap

import (
	"bytes"
	"testing"
)

// lateHeap is a heap that marks in steps, or at a stroke, with 48 MB of large objects and as much
// of small ones that are dead, a mark in steps ready for its last step, and so
// little allocated since the last collections that none of it is worth keeping.
// gave has the sizes of the pieces the system is given back.
func lateHeap(t *testing.T, steps bool) (h *Heap, gave *[]uint64) {
	t.Helper()
	if is64Bit != 1 {
		t.Skip("on 32 bits each large object and each chunk is a mapping of its own")
	}
	gave = new([]uint64)
	h, err := New(Config{Steps: StepMode{On: steps, Small: steps}, Hooks: &ReserveHooks{Decommit: func(mem []byte) error {
		*gave = append(*gave, uint64(len(mem)))
		return osDecommit(mem)
	}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}
	add := func(n, size int) {
		for range n {
			ref, err := h.AllocRawArray(uint32(size))
			if err != nil {
				t.Fatal(err)
			}
			roots = append(roots, ref)
			h.Safepoint()
		}
	}
	add(24, 2<<20)
	add(48<<20/1024, 1000)
	for range 2 { // the second finds no large object allocated since the first
		h.CollectMajor()
		add(int(h.cfg.MinorTrigger)/1024, 1000)
	}
	h.CollectMajor()
	h.minorOnly()
	if h.steps.on || h.cage.warmBytes() != 0 {
		t.Fatalf("a mark is open (%v), or %d bytes are warm", h.steps.on, h.cage.warmBytes())
	}
	if roots = nil; steps {
		h.markOpened()
		h.minorOnly()
	}
	*gave = nil
	return h, gave
}

// lateSum is how much the pieces are together.
func lateSum(gave []uint64) (sum uint64) {
	for _, n := range gave {
		sum += n
	}
	return sum
}

// The last step of a mark gives no pages back. The minor collections after it do,
// some of it each, until no more is left than a major collection at a stroke leaves,
// and what lies side by side in one piece.
func TestLastStepLeavesPagesToMinors(t *testing.T) {
	t.Parallel()
	unfenced(t, "what it freed waits, and no page is left for later")
	h, gave := lateHeap(t, true)
	was := h.cage.committedBytes
	h.lastStep()
	if len(*gave) != 0 || h.cage.committedBytes != was {
		t.Fatalf("the last step gave %d pieces back, of %d bytes", len(*gave), lateSum(*gave))
	}
	if n := h.inUse(); n > 1<<20 {
		t.Fatalf("%d bytes are in use of nothing", n)
	}
	all, minors := uint64(0), 0
	for ; h.late.on; minors++ {
		*gave = (*gave)[:0]
		h.minorOnly()
		sum := lateSum(*gave)
		if sum > lateBytes || len(*gave) > lateBytes/ChunkSize+1 {
			t.Errorf("minor collection %d gave %d pieces back, of %d bytes, want %d bytes at most", minors, len(*gave), sum, lateBytes)
		}
		if all += sum; minors == 100 {
			t.Fatal("there is no end to what is given back")
		}
	}
	if h.cage.committedBytes != was-all {
		t.Errorf("%d bytes are committed, want %d less than %d", h.cage.committedBytes, all, was)
	}
	h.VerifyHeap()

	stroke, _ := lateHeap(t, false)
	stroke.minorTrigger = stroke.cfg.MinorTrigger // as a last step has it, by which blocks are kept
	stroke.CollectMajor()
	if got, want := h.cage.committedBytes, stroke.cage.committedBytes; got > want+ChunkSize || got < want {
		t.Errorf("%d MB are committed after %d minor collections, want the %d MB that are at once", got>>20, minors, want>>20)
	}

	// What was given back is there again for what is allocated next, once, and is zero.
	var arrays []Ref
	for i := range 24 {
		ref, err := h.AllocRawArray(4 << 20)
		if err != nil {
			t.Fatal(err)
		}
		arrays = append(arrays, ref)
		for j, b := range h.RawArrayBytes(ref) {
			if b != 0 {
				t.Fatalf("byte %d of new object %d is %d", j, i, b)
			}
			h.RawArrayBytes(ref)[j] = byte(i + 1)
		}
	}
	for i, ref := range arrays {
		if j := bytes.IndexFunc(h.RawArrayBytes(ref), func(r rune) bool { return r != rune(i+1) }); j >= 0 {
			t.Fatalf("byte %d of object %d is another's", j, i)
		}
	}
	h.VerifyHeap()
}

// What waits to be given back is what the program is given first, large objects and
// blocks: the memory committed does not grow by it.
func TestLatePagesAreUsedFirst(t *testing.T) {
	t.Parallel()
	unfenced(t, "what it freed waits, and no page is left for later")
	h, _ := lateHeap(t, true)
	h.lastStep()
	was := h.cage.committedBytes
	for range 16 {
		if _, err := h.AllocRawArray(2 << 20); err != nil {
			t.Fatal(err)
		}
	}
	for range 16 << 20 / 1024 {
		if _, err := h.AllocRawArray(1000); err != nil {
			t.Fatal(err)
		}
	}
	if n := h.cage.committedBytes; n > was {
		t.Errorf("%d MB more are committed with %d MB waiting to be given back", (n-was)>>20, 96)
	}
}

// A heap that comes near its limit, or is to be made small, keeps nothing for later.
func TestLatePagesGoAtOnceWhereMemoryIsShort(t *testing.T) {
	t.Parallel()
	unfenced(t, "what it freed waits, and no page is left for later")
	for name, short := range map[string]func(h *Heap){
		"near the limit": func(h *Heap) { h.cage.hooks.NearLimit = func() bool { return true }; h.nearLimit = true },
		"reserve open":   func(h *Heap) { h.cage.spent = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, gave := lateHeap(t, true)
			h.lastStep()
			if !h.late.on || len(*gave) != 0 {
				t.Fatal("the last step left nothing to give back")
			}
			short(h)
			h.minorOnly()
			if h.late.on || lateSum(*gave) < 80<<20 {
				t.Errorf("%d MB were given back, want all at once", lateSum(*gave)>>20)
			}
		})
	}
	h, gave := lateHeap(t, true)
	h.lastStep()
	h.CollectAll()
	if h.late.on || lateSum(*gave) < 80<<20 {
		t.Errorf("CollectAll gave %d MB back, want all", lateSum(*gave)>>20)
	}
}
