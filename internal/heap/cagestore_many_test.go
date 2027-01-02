package heap

import (
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// markedHeap is a heap that has a word of its own, mark, all over the memory it may hand on:
// its first chunk's blocks, a large object that lives and one that is dead, and its value
// stack.
type markedHeap struct {
	*Heap
	mark   uint64
	live   []uint64
	blocks [][]uint64
	stack  *ValueStack
}

// lastMark counts the marks: its high bytes are ones that no header or reference has.
var lastMark atomic.Uint64

const (
	markHigh   = 0xA7C3 << 48
	markLarge  = 300 << 10
	markStack  = 32 << 10
	markObject = 7900 &^ 7
)

// wordsOf is b, which begins at a multiple of eight.
func wordsOf(b []byte) []uint64 {
	return unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(b))), len(b)/8)
}

// foreign fails if b has the mark of any heap.
func foreign(t *testing.T, where string, b []byte) {
	t.Helper()
	for i, w := range wordsOf(b) {
		if w>>48 == markHigh>>48 {
			t.Errorf("%s has at %d what heap %d wrote", where, i*8, w&^(0xFFFF<<48))
			return
		}
	}
}

// newMarked makes one, and looks through each part of its memory for another's mark before
// it writes there.
func newMarked(t *testing.T, objects int) *markedHeap {
	t.Helper()
	h, err := New(Config{})
	if err != nil {
		t.Error(err)
		return nil
	}
	m := &markedHeap{Heap: h, mark: markHigh | lastMark.Add(1)}
	if c := h.cage; c.chunkReady || len(c.chunks) != 0 {
		foreign(t, "the first chunk", c.mem[c.first:c.first+ChunkSize])
	}
	roots := liveRoots(h)
	write := func(w []uint64) {
		for i := range w {
			w[i] = m.mark
		}
	}
	for range objects {
		ref, err := h.AllocRawArray(markObject)
		if err != nil {
			t.Error(err)
			return nil
		}
		*roots = append(*roots, ref)
		w := wordsOf(bytesAt(h, ref+RawArrayHdrSize>>refShift, markObject))
		write(w)
		m.blocks = append(m.blocks, w)
	}
	for i := range 2 {
		ref, err := h.allocRawArray(markLarge) // as the allocator has it, not cleared
		if err != nil {
			t.Error(err)
			return nil
		}
		b := bytesAt(h, ref+RawArrayHdrSize>>refShift, markLarge)
		foreign(t, "a large object", b)
		write(wordsOf(b))
		if i == 0 {
			*roots = append(*roots, ref)
			m.live = wordsOf(b)
		}
	}
	if m.stack, err = h.NewValueStack(markStack); err == nil {
		err = m.stack.Commit(markStack)
	}
	if err != nil {
		t.Error(err)
		return nil
	}
	foreign(t, "the value stack", m.stack.mem[:markStack*ValueSize])
	write(wordsOf(m.stack.mem[:markStack*ValueSize]))
	return m
}

// alone reports whether all that m wrote is there still: nobody else has its memory.
func (m *markedHeap) alone(t *testing.T) {
	t.Helper()
	for _, w := range append(m.blocks, m.live, wordsOf(m.stack.mem[:markStack*ValueSize])) {
		for i, x := range w {
			if x != m.mark {
				t.Errorf("heap %d has %#x at %d, where it wrote its mark", m.mark&^(0xFFFF<<48), x, i*8)
				return
			}
		}
	}
}

// TestKeptCagesShowNothing: of heaps made, filled and closed on many goroutines, each finds in
// no part of its memory what another wrote, and its own there until it is closed. Each has a
// word of its own, and looks for all the others'.
func TestKeptCagesShowNothing(t *testing.T) {
	// Serial: the process's kept cages.
	unfenced(t, "no cage of its is kept for another")
	if is64Bit == 0 {
		t.Skip("cages are kept on 64 bits")
	}
	for _, c := range []struct {
		name           string
		procs          int // 0 for as many as there are
		goroutines, of int // heaps each makes, one after another
	}{
		{"one processor, one goroutine", 1, 1, 200},
		{"one processor, many", 1, 32, 12},
		{"many", 0, 32, 12},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: as the test.
			// Before processors are taken away: what Go has to call as a cycle ends may wait
			// with one of them until it is back (golang/go#83361).
			emptyKept(t)
			if c.procs != 0 {
				defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(c.procs))
			}
			var taken atomic.Int64
			var g sync.WaitGroup
			for range c.goroutines {
				g.Go(func() {
					var base uintptr
					for i := range c.of {
						m := newMarked(t, 1+i%3)
						if m == nil {
							return
						}
						if m.Base() == base {
							taken.Add(1)
						}
						base = m.Base()
						if i%2 == 0 {
							m.CollectMajor() // the dead object is kept warm, or given back
						}
						runtime.Gosched()
						m.alone(t)
						m.Close()
						if n := keptCount(); n > maxKeptCages {
							t.Errorf("%d cages are kept, want %d at the most", n, maxKeptCages)
						}
					}
				})
			}
			g.Wait()
			if c.goroutines == 1 && taken.Load() == 0 {
				t.Error("no heap had the cage of the one before")
			}
		})
	}
}

// emptyKept has Go's collector run until no cage is kept.
func emptyKept(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); keptCount() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d cages are kept by an idle process", keptCount())
		}
		runtime.GC()
	}
}

// TestKeptCagesOfManyAtOnce: of many heaps open at once and closed at once, no more cages are
// kept than there is room for, these are zero, and the next heaps take them, each another one.
func TestKeptCagesOfManyAtOnce(t *testing.T) {
	// Serial: the process's kept cages.
	unfenced(t, "no cage of its is kept for another")
	if is64Bit == 0 {
		t.Skip("cages are kept on 64 bits")
	}
	const many = 32
	emptyKept(t)
	together := func(f func(i int)) {
		start := make(chan struct{})
		var g sync.WaitGroup
		for i := range many {
			g.Go(func() { <-start; f(i) })
		}
		close(start)
		g.Wait()
	}
	var heaps [many]*markedHeap
	apart := func(when string) {
		t.Helper()
		at := map[uintptr]bool{}
		for _, m := range heaps {
			if m == nil {
				t.Fatal("a heap was not made")
			}
			if at[m.Base()] {
				t.Fatalf("%s: two open heaps have one cage", when)
			}
			at[m.Base()] = true
			m.alone(t)
		}
	}
	for _, when := range []string{"first", "then", "last"} {
		together(func(i int) { heaps[i] = newMarked(t, 1+i%3) })
		apart(when)
		if n := keptCount(); n != 0 {
			t.Errorf("%s: %d cages are kept still with %d heaps made", when, n, many)
		}
		// A kept cage is released once two of Go's cycles have been told of (ageKeptCages).
		// One is told of after the other, and first to who looks for warm memory and needs
		// this lock: no more than one that is on its way comes until the cages are counted.
		warmCages.Lock()
		together(func(i int) { heaps[i].Close() })
		keptCages.Lock()
		warmCages.Unlock()
		if n := len(keptCages.cages); n != maxKeptCages {
			t.Errorf("%s: %d cages are kept of %d, want %d", when, n, many, maxKeptCages)
		}
		for _, k := range keptCages.cages {
			if i := slices.IndexFunc(wordsOf(k.mem[k.first:k.first+ChunkSize]), func(w uint64) bool { return w != 0 }); i >= 0 {
				t.Errorf("%s: a kept cage is not zero at %d of its first chunk", when, i*8)
			}
		}
		keptCages.Unlock()
	}
	emptyKept(t)
}
