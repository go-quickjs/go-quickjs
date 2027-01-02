package heap

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/amxtest"
)

// fencedHeap is a heap that fences what it frees, with one object pinned.
func fencedHeap(t *testing.T) (*Heap, Ref) {
	t.Helper()
	if !canFence {
		t.Skip("this system's memory cannot be made unreadable by the block")
	}
	h, err := New(Config{Checks: Checks{Fences: true}, NoStackScan: true}) // what a test looks at is dead
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	h.OpenHandleScope()
	root := stepsArray(t, h, KindValueArray, 8)
	h.PinValue(ObjectValue(root))
	return h, root
}

// faultOf is what reading ref's header stops with, "" where it does not, and noAddress
// where it stops and Go was not told at what address.
func faultOf(h *Heap, ref Ref) (said string) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case string:
			said = r
		case runtime.Error:
			said = noAddress
		default:
			panic(r)
		}
	}()
	defer h.explainFaults()()
	runtime.KeepAlive(h.Header(ref).Kind)
	return ""
}

const noAddress = "a fault with no address"

// TestFencesStopStaleUse: with Checks' Fences a reference used after its object was
// freed stops the program and says what freed the memory: a small object's, in either
// kind of collection, and a large one's.
func TestFencesStopStaleUse(t *testing.T) {
	t.Parallel()
	amxtest.Skip(t)
	for _, c := range []struct {
		name    string
		elems   uint32
		collect func(h *Heap)
		by      string
	}{
		{"small, minor", 100, (*Heap).CollectMinor, "a block, freed after 0 minor and 0 major collections, still kept out of use, by heap.(*Heap).collectMinor"},
		{"small, major", 100, (*Heap).CollectMajor, "a block, freed after 0 minor and 0 major collections, still kept out of use, by heap.(*Heap).collectMajor"},
		{"large, minor", 5000, (*Heap).CollectMinor, "a large object's memory, freed after 0 minor and 0 major collections, still kept out of use, by heap"},
		{"large, major", 5000, (*Heap).CollectMajor, "a large object's memory, freed after 0 minor and 0 major collections, still kept out of use, by heap"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h, root := fencedHeap(t)
			var dead Ref
			for range 200 { // more than the block of root
				dead = stepsArray(t, h, KindValueArray, c.elems)
			}
			if said := faultOf(h, dead); said != "" {
				t.Fatalf("stopped before the object died: %s", said)
			}
			c.collect(h)
			said := faultOf(h, dead)
			// Go takes the address from the signal's frame on ppc64le (dar), in which qemu
			// 10.2.1 has none: that it stops is all there is to see then.
			untold := said == noAddress && strings.HasPrefix(runtime.GOARCH, "ppc64")
			if !untold && (!strings.Contains(said, "is used after it was freed") || !strings.Contains(said, c.by)) {
				t.Errorf("stopped with %q, want %q in it", said, c.by)
			}
			if said := faultOf(h, root); said != "" {
				t.Errorf("a live object's use stopped: %s", said)
			}
		})
	}
}

// TestFencedMemoryIsUsedAgain: what a heap has fenced it takes again, the oldest first,
// once more than fenceBytes waits, and all of it where it has no other memory.
func TestFencedMemoryIsUsedAgain(t *testing.T) {
	t.Parallel()
	h, root := fencedHeap(t)
	fill := func() Ref {
		var last Ref
		for range 3 * BlockSize / 816 {
			last = stepsArray(t, h, KindValueArray, 100)
		}
		h.CollectMinor()
		return last
	}
	first := fill()
	most := uint64(0)
	for range 2 * fenceBytes / (3 * BlockSize) {
		fill()
		most = max(most, h.cage.fences.bytes)
	}
	if most > fenceBytes || most < fenceBytes/2 {
		t.Errorf("%d bytes waited at most, want no more than %d and most of it", most, fenceBytes)
	}
	if said := h.Freed(h.cage.addrOf(first)); !strings.Contains(said, "in use again since") {
		t.Errorf("the first block's history does not say that it is in use again: %q", said)
	}
	if h.cage.unfence(0); h.cage.fences.bytes != 0 || len(h.cage.fences.parts) != 0 {
		t.Error("something waits still")
	}
	for range 100 {
		a := stepsArray(t, h, KindValueArray, 100)
		for i := range uint32(100) {
			if v := *h.ValueArraySlotPtr(a, i); v != Undefined {
				t.Fatalf("a new array's element %d is %#x", i, uint64(v))
			}
		}
	}
	if h.Header(root).Kind != KindValueArray {
		t.Error("the live array is none any more")
	}
}

// TestFenceLog: the file LogFences names has a line for each part, with its addresses.
func TestFenceLog(t *testing.T) {
	t.Parallel()
	name := filepath.Join(t.TempDir(), "log")
	l, err := newFenceLog(name)
	if err != nil {
		t.Fatal(err)
	}
	defer l.file.Close()
	h, _ := fencedHeap(t)
	h.cage.fences.log = l
	stepsArray(t, h, KindValueArray, 5000)
	h.CollectMajor()
	text, err := os.ReadFile(fmt.Sprintf("%s.%d", name, os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	if want := h.cage.fences.notes[0].String(); !strings.Contains(string(text), want) || len(text)%fenceLine != 0 {
		t.Errorf("the log of %d bytes has no line %q", len(text), want)
	}
}

// TestFencesOfDroppedHeaps: what waited in a heap counts no more for the process once
// the heap is closed, or its mappings are released as those of a dropped one.
func TestFencesOfDroppedHeaps(t *testing.T) {
	t.Parallel()
	for _, end := range []func(h *Heap){(*Heap).Close, func(h *Heap) { h.cage.owner.set.releaseAll() }} {
		h, _ := fencedHeap(t)
		for range 20 {
			stepsArray(t, h, KindValueArray, 5000)
		}
		h.CollectMajor()
		set := h.cage.owner.set
		if n := set.fenced.Load(); n != int64(len(h.cage.fences.parts)) || n < 20 {
			t.Fatalf("%d parts are counted, want the %d that wait, 20 at least", n, len(h.cage.fences.parts))
		}
		h.cage.unfence(h.cage.fences.bytes / 2)
		if n := set.fenced.Load(); n != int64(len(h.cage.fences.parts)) || n == 0 {
			t.Fatalf("%d parts are counted, want the %d that wait still", n, len(h.cage.fences.parts))
		}
		end(h)
		if n := set.fenced.Load(); n != 0 {
			t.Errorf("%d parts are counted after the end", n)
		}
	}
}

// TestFencesQuiet: a run whose heaps left more than a tenth of what they freed readable
// is said to be one.
func TestFencesQuiet(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		done, refused uint64
		quiet         bool
	}{{0, 0, false}, {90, 10, false}, {89, 11, true}, {0, 1, true}, {33122, 400000, true}} {
		var r CheckRuns
		r.Fences.Store(c.done)
		r.FencesRefused.Store(c.refused)
		if said := r.FencesQuiet(); (said != "") != c.quiet {
			t.Errorf("%d fenced and %d not: %q", c.done, c.refused, said)
		}
	}
}
