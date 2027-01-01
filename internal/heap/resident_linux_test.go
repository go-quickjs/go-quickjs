package heap

import (
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// residentPages is how many pages of mem the system has backed.
func residentPages(t *testing.T, mem []byte) int {
	t.Helper()
	page := os.Getpagesize()
	vec := make([]byte, (len(mem)+page-1)/page)
	if _, _, e := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(unsafe.SliceData(mem))), uintptr(len(mem)), uintptr(unsafe.Pointer(&vec[0]))); e != 0 {
		t.Skip("mincore: ", e)
	}
	n := 0
	for _, b := range vec {
		n += int(b & 1)
	}
	return n
}

// TestCommittedStackIsNotTouched has a committed value stack take memory
// where its slots are written alone, and a collection leave it so. Commit
// filled the whole stack, four megabytes for each runtime.
func TestCommittedStackIsNotTouched(t *testing.T) {
	t.Parallel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const slots = 512 << 10
	st, err := h.NewValueStack(slots)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Commit(slots); err != nil {
		t.Fatal(err)
	}
	if v := st.Slot(slots - 1); v.IsHeapRef() || !v.IsNumber() {
		t.Errorf("a slot nothing has written is %#x, want a number", uint64(v))
	}
	_ = st.SetSlot(0, FloatValue(1))
	if err := st.SetTop(1); err != nil {
		t.Fatal(err)
	}
	h.CollectMinor()
	h.CollectMajor()
	// The first slot's page and the last's.
	if n := residentPages(t, st.mem); n > 2 {
		t.Errorf("%d pages of the stack are backed, want 2", n)
	}
}

// TestUnusedBlocksAreNotTouched has a chunk take memory for the blocks in
// use: none for the headers of the others, whether the chunk is new, swept
// or committed again.
func TestUnusedBlocksAreNotTouched(t *testing.T) {
	t.Parallel()
	unfenced(t, "what it freed waits, neither given back nor used")
	// With hooks no cage is taken from those kept of closed heaps, whose pages
	// stay in memory.
	h, err := New(Config{Hooks: &ReserveHooks{}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	roots := liveRoots(h)
	for round := range 3 {
		*roots = nil
		h.cage.spent = true // which keeps no chunk warm
		h.CollectMajor()    // from the second round on, the chunk is given back
		ref, err := h.AllocRawArray(64)
		if err != nil {
			t.Fatal(err)
		}
		*roots = append(*roots, ref)
		h.CollectMajor()
		if n := len(h.cage.chunks); n != 1 {
			t.Fatalf("round %d: %d chunks, want 1", round, n)
		}
		if n := h.HoleSummary().FreeBlocks; n != blocksPerChunk-1 {
			t.Errorf("round %d: %d blocks are free, want %d", round, n, blocksPerChunk-1)
		}
		pages := max(1, 4096/os.Getpagesize())
		if n := residentPages(t, h.cage.chunks[0].mem()); n > pages {
			t.Errorf("round %d: %d pages of the chunk are backed, want %d", round, n, pages)
		}
	}
}
