package heap

import (
	"bytes"
	"runtime"
	"runtime/debug"
	"slices"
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

// heapsAlive are the heaps of a test that are to count as alive in the process
// (liveRuntimes). The process's count alone does not say it: a heap that a test before let
// go of with no Close counts until Go's collector has found it, which may be in this test.
type heapsAlive struct {
	before int64 // the process's as the test began
	sets   []*mappingSet
}

func (a *heapsAlive) add(h *Heap) *Heap {
	a.sets = append(a.sets, h.cage.owner.set)
	return h
}

// want has n of them count, once each, and the process's count be no more than that.
func (a *heapsAlive) want(t *testing.T, n int) {
	t.Helper()
	got, seen := 0, map[*mappingSet]bool{}
	for _, s := range a.sets {
		s.mu.Lock()
		if s.counted && !seen[s] {
			got++
		}
		s.mu.Unlock()
		seen[s] = true
	}
	if all := liveRuntimes.Load(); got != n || all > a.before+int64(n) || all < int64(n) {
		t.Errorf("%d of the test's heaps count as alive, want %d; %d in the process, %d before", got, n, all, a.before)
	}
}

// TestSmallCageIsKept has a small heap's cage serve the next heap, which
// finds nothing in it, and the closed heap nothing of the next one's.
func TestSmallCageIsKept(t *testing.T) {
	// Serial: the process's kept cages.
	unfenced(t, "no cage of its is kept for another")
	if is64Bit == 0 {
		t.Skip("cages are kept on 64 bits")
	}
	live := heapsAlive{before: liveRuntimes.Load()}
	h := live.add(smallHeap(t, Config{}, 5))
	live.want(t, 1)
	base, first := h.Base(), h.cage.firstRef
	if !h.cage.validateRange(first, 8) {
		t.Error("the heap's first block is not the heap's")
	}
	h.Close()
	if h.Base() != 0 || h.cage.validateRange(first, 8) {
		t.Error("the closed heap has the cage still")
	}
	live.want(t, 0)
	for round := range 5 {
		h = live.add(smallHeap(t, Config{}, 3+round))
		if h.Base() != base {
			t.Errorf("round %d: the heap has a new cage", round)
		}
		if h.cage.firstRef != first {
			t.Errorf("round %d: the objects begin at %#x, want %#x", round, h.cage.firstRef, first)
		}
		live.want(t, 1)
		h.CollectMajor()
		h.Close()
	}
	h.Close() // twice, which gives up nothing of another's
	live.want(t, 0)
	if n := keptCount(); n < 1 {
		t.Error("no cage is kept")
	}
}

// TestCageOfLargeObjectsIsKept: a small heap's cage is kept though there are large objects in
// it, or the memory of dead ones, and holds nothing of them for the next heap, nor for the
// process: that memory has gone back to the system.
func TestCageOfLargeObjectsIsKept(t *testing.T) {
	// Serial: the process's kept cages.
	unfenced(t, "no cage of its is kept for another")
	if is64Bit == 0 {
		t.Skip("cages are kept on 64 bits")
	}
	const large = 300 << 10
	var base uintptr
	for _, dead := range []string{"none", "some", "all", "on their way back", "none"} {
		h := smallHeap(t, Config{}, 1)
		if base != 0 && h.Base() != base {
			t.Fatalf("dead %q: the heap has a new cage", dead)
		}
		base = h.Base()
		roots := liveRoots(h)
		for i := range 4 {
			ref, err := h.allocRawArray(large) // as the allocator has it, not cleared
			if err != nil {
				t.Fatal(err)
			}
			b := bytesAt(h, ref+RawArrayHdrSize>>refShift, large)
			if i := bytes.IndexFunc(b, func(r rune) bool { return r != 0 }); i >= 0 {
				t.Fatalf("dead %q: new memory holds %#x at %d", dead, b[i], i)
			}
			for i := range b {
				b[i] = 0xF9
			}
			if dead == "none" || dead == "some" && i < 2 {
				*roots = append(*roots, ref)
			}
		}
		h.CollectMajor()
		c, set := h.cage, h.cage.owner.set
		if warm := c.warmBytes(); (dead == "none") != (warm == 0) {
			t.Fatalf("dead %q: %d bytes of dead large objects are left", dead, warm)
		}
		if dead == "on their way back" {
			c.trimAside(0)
		}
		n := keptCount()
		if h.Close(); keptCount() != n+1 {
			t.Fatalf("dead %q: the cage is not kept", dead)
		}
		if left := set.warm.Load(); left != 0 || c.warmBytes() != 0 {
			t.Errorf("dead %q: %d bytes count as left still, %d of the closed heap's", dead, left, c.warmBytes())
		}
	}
}

// TestClosedCageGivesNothingBack: a goroutine that gives warm memory back to the system, and
// has the cage of a heap that is closed meanwhile, gives back nothing of it: the memory is the
// next heap's.
func TestClosedCageGivesNothingBack(t *testing.T) {
	// Serial: the process's kept cages.
	unfenced(t, "no cage of its is kept for another")
	if is64Bit == 0 {
		t.Skip("cages are kept on 64 bits")
	}
	const large = 300 << 10
	fill := func(h *Heap) (all [][]byte) {
		roots := liveRoots(h)
		for range 4 {
			ref, err := h.allocRawArray(large)
			if err != nil {
				t.Fatal(err)
			}
			b := bytesAt(h, ref+RawArrayHdrSize>>refShift, large)
			for i := range b {
				b[i] = 0xF9
			}
			*roots, all = append(*roots, ref), append(all, b)
		}
		return all
	}
	for _, c := range []struct {
		name  string
		aside bool
		gives func(c *cage)
	}{
		{"a look at what is not touched", false, func(c *cage) { c.giveBackIdle(time.Now().Add(2 * warmIdle)) }},
		{"a look past the process's bound", false, func(c *cage) { c.giveBackUntouched(); c.giveBackUntouched() }},
		{"what a collection left to give back", true, (*cage).giveAside},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: as the test.
			h := smallHeap(t, Config{}, 1)
			fill(h)
			liveRoots(h) // none
			h.CollectMajor()
			old := h.cage
			if old.giveBackIdle(time.Now()); old.warmBytes() < 4*large {
				t.Fatalf("%d bytes are warm, want %d", old.warmBytes(), 4*large)
			}
			spans := slices.Clone(old.warm.spans)
			if c.aside {
				old.warm.mu.Lock()
				old.warm.going = spans // as trimAside has them, before its goroutine begins
				old.warm.mu.Unlock()
			}
			base, mem := h.Base(), old.mem
			h.Close()
			next := smallHeap(t, Config{}, 1)
			if next.Base() != base {
				t.Fatal("the next heap has another cage")
			}
			objs := fill(next)
			at := uint64(uintptr(unsafe.Pointer(&objs[0][0])) - base)
			if !slices.ContainsFunc(spans, func(sp cageSpan) bool { return at-sp.off < sp.size }) {
				t.Fatal("the next heap's objects lie elsewhere")
			}
			old.mem = mem // which a goroutine on its way has at hand
			c.gives(old)
			old.mem = nil
			defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("the next heap's object is not there: %v", p)
				}
			}()
			for _, b := range objs {
				if n := len(b) - bytes.Count(b, []byte{0xF9}); n != 0 {
					t.Errorf("%d bytes of the next heap's object have changed", n)
				}
			}
			next.Close()
		})
	}
}

// TestKeptCageGivesItsRestUp: a heap among those at rest that keep some leaves its place as
// its cage is kept, and the next heap of the cage has none.
func TestKeptCageGivesItsRestUp(t *testing.T) {
	// Serial: how many keep some is the process's, as its kept cages are.
	unfenced(t, "no cage of its is kept for another")
	if is64Bit == 0 {
		t.Skip("cages are kept on 64 bits")
	}
	h := smallHeap(t, Config{}, 1)
	set := h.cage.owner.set
	if !h.keepsWarm() {
		t.Skipf("%d heaps at rest keep some already", resting.Load())
	}
	if h.Close(); set.rests.Load() {
		t.Error("the closed heap is one of them still")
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
	live := heapsAlive{before: liveRuntimes.Load()}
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
		"a large heap":             smallHeap(t, Config{}, maxKeptBlocks+1),
		"a checked heap":           smallHeap(t, Config{Checks: Checks{Poison: true}}, 1),
		"a heap with hooks":        smallHeap(t, Config{Hooks: &ReserveHooks{MaxCageBytes: MinCageBytes}}, 1),
		"a heap cut short":         smallHeap(t, Config{}, 1),
		"a heap whose runtime was": smallHeap(t, Config{}, 1),
	} {
		live.add(h)
		switch name {
		case "a heap cut short":
			h.busy = true
		case "a heap whose runtime was":
			h.EndCollections()
		}
		if h.Close(); keptCount() != 0 {
			t.Fatalf("the cage of %s is kept", name)
		}
	}
	var heaps []*Heap
	for range maxKeptCages + 5 {
		heaps = append(heaps, live.add(smallHeap(t, Config{}, 2)))
	}
	live.want(t, len(heaps))
	for _, h := range heaps {
		h.Close()
	}
	if n := keptCount(); n != maxKeptCages {
		t.Errorf("%d cages are kept, want %d", n, maxKeptCages)
	}
	if !empty() {
		t.Errorf("%d cages are kept by an idle process", keptCount())
	}
	live.want(t, 0)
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
