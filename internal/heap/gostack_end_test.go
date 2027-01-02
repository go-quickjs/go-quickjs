package heap

import (
	"runtime"
	"testing"
	"unsafe"
)

// newEnded is a heap whose collections read the stack, with what is dead poisoned.
func newEnded(t *testing.T) *Heap {
	t.Helper()
	if goStackError() != nil || !EndsStack {
		t.Skip("the stack is read whole here, or not at all")
	}
	h := newScanned(t, apart())
	t.Cleanup(h.Close)
	return h
}

// A hostEntry is a guard's.
type hostEntry struct{ word uintptr }

// hostWords are a host's variables, the last of them more than ArgumentHomes above the end
// of the frame that has them.
type hostWords [4 * ArgumentHomes]uintptr

// hostCalls is a host's frame with the reference of a string in each form that a word may
// have, and in no other place of the stack, over a call of a function that enters as one
// with a guard does, and calls f. It returns the complement of the string's reference.
//
//go:noinline
func hostCalls(h *Heap, f func()) Ref {
	var a hostWords
	scanWipe() // so that the next one lies where the string's maker did
	not := hostHas(h, &a)
	scanWipe()
	hostEnters(h, f)
	runtime.KeepAlive(&a)
	return not
}

//go:noinline
func hostHas(h *Heap, a *hostWords) Ref {
	r := scanMake(h, "the host's")
	last := len(a) - 1
	a[last], a[last-3], a[last-6], a[last-8] = uintptr(r), uintptr(StringValue(r)), placeOf(r), h.cage.addrOf(r)
	return ^r
}

//go:noinline
func hostEnters(h *Heap, f func()) {
	var e hostEntry
	h.HostEnters(unsafe.Pointer(&e))
	f()
	runtime.KeepAlive(&e)
}

func collectAs(h *Heap, major bool) {
	if major {
		h.CollectMajor()
	} else {
		h.CollectMinor()
	}
}

// TestHostEnds: from the frame that has an entry's guard on, a collection reads the
// stack, and none of the host's frames above, until the entry has ended.
func TestHostEnds(t *testing.T) {
	t.Parallel()
	for _, major := range []bool{false, true} {
		h := newEnded(t)
		var within string
		not := hostCalls(h, func() {
			held := scanMake(h, "the entry's")
			collectAs(h, major)
			within = scanRead(h, held)
			h.HostLeft()
		})
		if !h.Poisoned(^not) {
			t.Errorf("major %v: a word of the host's frame held a string", major)
		}
		if within != "the entry's" {
			t.Errorf("major %v: what a variable under the entry had is %q", major, within)
		}
		scanWipe()
		not = hostCalls(h, func() {
			h.HostLeft()
			collectAs(h, major)
		})
		if h.Poisoned(^not) {
			t.Errorf("major %v: with no entry the frame above is not read", major)
		}
	}
}

// guarded has the guard and its arguments, the last of which it has asked for before.
//
//go:noinline
func guarded(h *Heap, major bool, v Value) string {
	var e hostEntry
	h.HostEnters(unsafe.Pointer(&e))
	collectAs(h, major)
	s := scanRead(h, v.Ref())
	h.HostLeft()
	runtime.KeepAlive(&e)
	return s
}

// TestHostEndHasTheEntrysArguments: what the function with the guard was given is read,
// wherever the compiler has it.
func TestHostEndHasTheEntrysArguments(t *testing.T) {
	t.Parallel()
	for _, major := range []bool{false, true} {
		h := newEnded(t)
		if got := guarded(h, major, scanTag(h)); got != "valuevalue" {
			t.Errorf("major %v: an argument of the entry's is %q", major, got)
		}
	}
}

// TestHostEndMovesOut: a word above one entry's end that is as it was at the last
// collection, and below the next one's, is read by the collection of that. It has a
// place where no object was at the first and a string is at the second: a word that a
// collection has read may be passed over at the next, but not this one.
func TestHostEndMovesOut(t *testing.T) {
	t.Parallel()
	h := newEnded(t)
	scanWipe() // for the stack to be as large from here on, as moving it writes to its words
	hostEndMovesOut(t, h)
}

//go:noinline
func hostEndMovesOut(t *testing.T, h *Heap) {
	var e hostEntry
	var at [2048]uint32
	// The block after the first string's is the next that an empty one is asked of. What
	// that string's own has free is given before it, or not at all with Checks' Fences.
	block := h.cage.addrOf(scanMake(h, "first")) &^ (BlockSize - 1)
	first := uint32(h.cage.refOf(block + BlockSize))
	for i := range at {
		at[i] = first + uint32(i)
	}
	hostEndMoves(t, h, &e, &at) // which leaves each word of this frame as it is
	runtime.KeepAlive(&e)
	at = [2048]uint32{} // they are other tests' references, where their stacks come to lie
	runtime.KeepAlive(&at)
}

//go:noinline
func hostEndMoves(t *testing.T, h *Heap, e *hostEntry, at *[2048]uint32) {
	hostEnters(h, func() {
		collectAs(h, false)
		h.HostLeft()
	})
	h.HostEnters(unsafe.Pointer(e))
	defer h.HostLeft()
	last := Ref(at[len(at)-1])
	var made []Ref
	for r := Ref(0); r < last; {
		r = scanMake(h, "after")
		if r >= Ref(at[len(at)/2]) && r < last {
			made = append(made, ^r)
		}
	}
	if len(made) == 0 {
		t.Fatalf("nothing was allocated from %#x to %#x", at[len(at)/2], last)
	}
	scanWipe()
	collectAs(h, false)
	for _, not := range made {
		if h.Poisoned(^not) || h.CopyGo(^not) != "after" {
			t.Fatalf("the string at %#x is gone", ^not)
		}
	}
}

// TestHostEndWhereTheStackMoves: the end is where it was in a stack that has grown since
// the entry, and in one that Go has made smaller. The collections are major ones, of which
// the last tells: the memory that a stack moves to may have been this one's before, with
// the string's references where a frame leaves words as they are, and what one minor
// collection has kept is no other's to look at.
func TestHostEndWhereTheStackMoves(t *testing.T) {
	// Serial: it forces a collection of Go's, which is what makes a stack smaller.
	h := newEnded(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var grown, less bool
		not := hostCalls(h, func() {
			held, low := scanMake(h, "the entry's"), goStackLow()
			look := func() bool {
				was := low
				low = goStackLow()
				scanWipe()
				h.CollectMajor()
				if s := scanRead(h, held); s != "the entry's" {
					t.Errorf("what a variable under the entry had is %q", s)
				}
				return low != was
			}
			for n := uintptr(20_000); !grown && n < 1_000_000; n *= 2 {
				stackProbes(n, stackProbe, func() { grown = look() })
			}
			look()
			for i := 0; !less && i < 10; i++ {
				runtime.GC()
				less = look()
			}
			h.HostLeft()
		})
		if !grown || !less {
			t.Errorf("the stack has grown: %v, and become smaller: %v", grown, less)
		}
		if !h.Poisoned(^not) {
			t.Error("a word of the host's frame held a string")
		}
	}()
	<-done
}

// hostDeeper has an entry further from its stack's top than the tests have any.
//
//go:noinline
func hostDeeper(h *Heap) {
	var a [4096]uintptr
	hostEnters(h, func() {})
	runtime.KeepAlive(&a)
}

//go:noinline
func newHostEntry() *hostEntry { return new(hostEntry) }

// TestHostEndOfAnotherStack: the end is that of the goroutine the entry is on, and none
// where the guard is on no stack.
func TestHostEndOfAnotherStack(t *testing.T) {
	t.Parallel()
	h := newEnded(t)
	not := hostCalls(h, func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			hostDeeper(h)
		}()
		<-done
		collectAs(h, true)
		h.HostLeft()
	})
	if h.Poisoned(^not) {
		t.Error("the end of another goroutine's stack is taken for this one's")
	}
	h.HostEnters(unsafe.Pointer(newHostEntry()))
	if n := h.goStack.hostEnd; n != 0 {
		t.Errorf("a guard in Go's heap has %d words above it", n)
	}
}

// TestHostEndAfterAnotherStacksCollection: a collection on another goroutine, made while
// the entry's waits, reads that one's stack whole, and the next one here is within the
// entry's end again and takes no word for one it has seen.
//
// A string that the host's word alone names may be held all the same: Go's collector halves
// a stack of which little is used, and the memory it moves to then is wiped by nobody and
// may be that of a stack this test had. So that is asked of up to three heaps.
func TestHostEndAfterAnotherStacksCollection(t *testing.T) {
	t.Parallel()
	for _, major := range []bool{false, true} {
		held := true
		for tries := 0; held && tries < 3; tries++ {
			held = endAfterAnothers(t, major)
		}
		if held {
			t.Errorf("major %v: a word of the host's frame held a string, in each of three heaps", major)
		}
	}
}

// endAfterAnothers is TestHostEndAfterAnotherStacksCollection with one heap, and reports
// whether the string of the host's frame is there after the collections.
func endAfterAnothers(t *testing.T, major bool) bool {
	h := newEnded(t)
	s := &h.goStack
	not := hostCalls(h, func() {
		end := s.hostEnd
		collectAs(h, major)
		if end == 0 || s.past != end {
			t.Errorf("major %v: the first collection left %d words alone, want %d, not 0", major, s.past, end)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			held := scanMake(h, "the other's")
			scanWipe()
			collectAs(h, major)
			if s.past != 0 {
				t.Errorf("major %v: the other goroutine's left %d words alone", major, s.past)
			}
			if got := scanRead(h, held); got != "the other's" {
				t.Errorf("major %v: what the other goroutine had is %q", major, got)
			}
		}()
		<-done
		held := scanMake(h, "the entry's")
		scanWipe()
		collectAs(h, major)
		if s.past != end {
			t.Errorf("major %v: the last collection left %d words alone, want %d", major, s.past, end)
		}
		if got := scanRead(h, held); got != "the entry's" {
			t.Errorf("major %v: what a variable under the entry had is %q", major, got)
		}
		h.HostLeft()
	})
	// The first of the collections here has let go of it.
	return !h.Poisoned(^not)
}
