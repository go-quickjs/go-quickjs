package heap

import (
	"bytes"
	"runtime"
	"testing"
	"time"
	"unsafe"
)

// smallHeap is a heap with a value stack and some objects, every byte of
// what it took written.
func smallHeap(t *testing.T, cfg Config, blocks int) *Heap {
	t.Helper()
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	st, err := h.NewValueStack(64 << 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Commit(64 << 10); err != nil {
		t.Fatal(err)
	}
	roots := liveRoots(h)
	for range blocks * BlockSize / 8000 {
		ref, err := h.AllocRawArray(7900)
		if err != nil {
			t.Fatal(err)
		}
		*roots = append(*roots, ref)
		b := bytesAt(h, ref+RawArrayHdrSize>>refShift, 7900)
		if i := bytes.IndexFunc(b, func(r rune) bool { return r != 0 }); i >= 0 {
			t.Fatalf("new memory holds %#x at %d", b[i], i)
		}
		for i := range b {
			b[i] = 0xF9
		}
	}
	for i := range uint32(64 << 10) {
		if v := st.Slot(i); v.IsHeapRef() {
			t.Fatalf("slot %d of a new stack holds the reference %#x", i, uint64(v))
		}
		_ = st.SetSlot(i, ObjectValue(Ref(i)))
	}
	return h
}

func bytesAt(h *Heap, ref Ref, n int) []byte {
	return unsafe.Slice((*byte)(h.cage.ptrAt(ref)), n)
}

func keptCount() int {
	keptCages.Lock()
	defer keptCages.Unlock()
	return len(keptCages.cages)
}

// TestSmallCageIsKept has a small heap's cage serve the next heap, which
// finds nothing in it, and the closed heap nothing of the next one's.
func TestSmallCageIsKept(t *testing.T) {
	// Serial: the process's kept cages.
	unfenced(t, "no cage of its is kept for another")
	if is64Bit == 0 {
		t.Skip("cages are kept on 64 bits")
	}
	live := liveRuntimes.Load()
	h := smallHeap(t, Config{}, 5)
	base, first := h.Base(), h.cage.firstRef
	if !h.cage.validateRange(first, 8) {
		t.Error("the heap's first block is not the heap's")
	}
	h.Close()
	if h.Base() != 0 || h.cage.validateRange(first, 8) {
		t.Error("the closed heap has the cage still")
	}
	if n := liveRuntimes.Load(); n != live {
		t.Errorf("%d runtimes count as alive, want %d", n, live)
	}
	for round := range 5 {
		h = smallHeap(t, Config{}, 3+round)
		if h.Base() != base {
			t.Errorf("round %d: the heap has a new cage", round)
		}
		if h.cage.firstRef != first {
			t.Errorf("round %d: the objects begin at %#x, want %#x", round, h.cage.firstRef, first)
		}
		if n := liveRuntimes.Load(); n != live+1 {
			t.Errorf("%d runtimes count as alive, want %d", n, live+1)
		}
		h.CollectMajor()
		h.Close()
	}
	h.Close() // twice, which gives up nothing of another's
	if n := keptCount(); n < 1 {
		t.Error("no cage is kept")
	}
}

// TestKeptCagesAreBounded closes heaps the store is not for, more than it
// has room for, and leaves it alone: it is empty two of Go's cycles later.
func TestKeptCagesAreBounded(t *testing.T) {
	// Serial: the process's kept cages, and collections.
	unfenced(t, "no cage of its is kept for another")
	if is64Bit == 0 {
		t.Skip("cages are kept on 64 bits")
	}
	live := liveRuntimes.Load()
	empty := func() bool {
		for deadline := time.Now().Add(20 * time.Second); keptCount() != 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				return false
			}
			runtime.GC()
		}
		return true
	}
	if !empty() {
		t.Fatalf("%d cages are kept by an idle process", keptCount())
	}
	for name, h := range map[string]*Heap{
		"a large heap":       smallHeap(t, Config{}, maxKeptBlocks+1),
		"a checked heap":     smallHeap(t, Config{Checks: Checks{Poison: true}}, 1),
		"a heap with hooks":  smallHeap(t, Config{Hooks: &ReserveHooks{MaxCageBytes: MinCageBytes}}, 1),
		"a heap cut short":   smallHeap(t, Config{}, 1),
		"a heap of a string": smallHeap(t, Config{}, 1),
	} {
		switch name {
		case "a heap cut short":
			h.busy = true
		case "a heap of a string":
			if _, err := h.AllocRawArray(100 << 10); err != nil {
				t.Fatal(err)
			}
		}
		if h.Close(); keptCount() != 0 {
			t.Fatalf("the cage of %s is kept", name)
		}
	}
	var heaps []*Heap
	for range maxKeptCages + 5 {
		heaps = append(heaps, smallHeap(t, Config{}, 2))
	}
	for _, h := range heaps {
		h.Close()
	}
	if n := keptCount(); n != maxKeptCages {
		t.Errorf("%d cages are kept, want %d", n, maxKeptCages)
	}
	if !empty() {
		t.Errorf("%d cages are kept by an idle process", keptCount())
	}
	if n := liveRuntimes.Load(); n != live {
		t.Errorf("%d runtimes count as alive, want %d", n, live)
	}
}

// TestKeptCagesConcurrently makes and closes small heaps on goroutines of
// their own, while Go's collector ages what is kept.
func TestKeptCagesConcurrently(t *testing.T) {
	t.Parallel()
	for range 8 {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			for i := range 30 {
				h := smallHeap(t, Config{}, 1+i%3)
				h.CollectMinor()
				h.Close()
			}
		})
	}
}
