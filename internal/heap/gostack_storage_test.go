package heap

import (
	"runtime"
	"runtime/debug"
	"slices"
	"testing"
	"unsafe"
)

// An array's storage that has been replaced, or whose array is gone, is kept with what
// it holds for as long as a variable of Go has an address in it: of any element, or
// past the last, which a loop's pointer comes to. It is old here and an element young,
// of which a minor collection knows by the store alone.
func TestDroppedStorageOnTheStack(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	lies := apart()
	for _, n := range []uint32{1, 6, CardThreshold, CardThreshold + 1, 5000, 1 << 17} {
		for _, at := range []uint32{0, 1, n / 2, n - 1, n} {
			for _, majors := range [][]bool{{false}, {false, false, false}, {true}, {false, true, false}} {
				if at > n {
					continue
				}
				if i, got := droppedAfter(t, lies, n, at, majors, true); got != "an element" {
					t.Errorf("%d elements, the address of element %d, major collections %v: element %d is %q", n, at, majors, i, got)
				}
				if slices.Contains(majors, true) {
					continue // a major traces the element wherever it is, or finds it freed
				}
				// Where the store did not tell of it, it is gone, by which this test sees that.
				// Go's collector may have moved the stack after the wipe, though, to where an
				// earlier heap's reference is left that names it: in the next it lies elsewhere.
				i, got := droppedAfter(t, lies, n, at, majors, false)
				for again := 0; got == "an element" && again < 2; again++ {
					lies = apart()
					i, got = droppedAfter(t, lies, n, at, majors, false)
				}
				if got == "an element" {
					t.Errorf("%d elements, the address of element %d, major collections %v: element %d, of which the store did not tell, is there in each of three heaps", n, at, majors, i)
				}
			}
		}
	}
}

// droppedAfter is what the element that droppedStorage gives is after the collections,
// with the address of element at on the stack, and which element that was.
//
//go:noinline
func droppedAfter(t *testing.T, lies, n, at uint32, majors []bool, told bool) (uint32, string) {
	h := newScanned(t, lies)
	defer h.Close()
	p, i := droppedStorage(h, n, at, told)
	scanWipe()
	for _, major := range majors {
		if major {
			h.CollectMajor()
		} else {
			h.CollectMinor()
		}
		for range 50 {
			scanMake(h, "another in its place")
		}
	}
	read := storageAt
	if !told {
		read = storageGone
	}
	got := read(h, p, i, at)
	runtime.KeepAlive(p)
	return i, got
}

// droppedStorage makes a storage of n old numbers, gives one a young string and returns
// the address of element at, which is all there is of the storage, and which was given.
//
//go:noinline
func droppedStorage(h *Heap, n, at uint32, told bool) (unsafe.Pointer, uint32) {
	sc := h.OpenHandleScope()
	store, err := h.AllocValueArray(KindValueArray, n)
	if err != nil {
		panic(err)
	}
	h.ValueArrayHeader(store).InitLen = n
	for i := range n {
		*h.ValueArraySlotPtr(store, i) = Value(0)
	}
	h.PinRef(store)
	h.CollectMajor()
	i := n * 2 / 3
	v := StringValue(scanMake(h, "an element"))
	if told {
		h.StoreElem(store, i, v)
	} else {
		*h.ValueArraySlotPtr(store, i) = v
	}
	h.CloseHandleScope(sc)
	return unsafe.Pointer(h.ValueArraySlotPtr(store, at)), i
}

// storageGone is storageAt of what was freed, which may be unreadable (Checks.Fences).
func storageGone(h *Heap, p unsafe.Pointer, i, at uint32) (got string) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if recover() != nil {
			got = "unreadable"
		}
	}()
	return storageAt(h, p, i, at)
}

// storageAt is the string that the element i is, by the address of element at.
//
//go:noinline
func storageAt(h *Heap, p unsafe.Pointer, i, at uint32) string {
	return scanRead(h, (*(*Value)(unsafe.Add(p, (int(i)-int(at))*int(ValueSize)))).Ref())
}
