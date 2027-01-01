package heap

import (
	"runtime"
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
	for _, n := range []uint32{1, 6, CardThreshold, CardThreshold + 1, 5000, 1 << 17} {
		for _, at := range []uint32{0, 1, n / 2, n - 1, n} {
			for _, majors := range [][]bool{{false}, {false, false, false}, {true}, {false, true, false}} {
				for _, told := range []bool{true, false} {
					if at > n || !told && majors[0] {
						continue
					}
					h, err := New(Config{Checks: Checks{Poison: true}})
					if err != nil {
						t.Fatal(err)
					}
					h.InFrame = func() bool { return true }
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
					// Where the store did not tell of it, it is gone, by which this test sees that.
					if got := storageAt(h, p, i, at); (got == "an element") != told {
						t.Errorf("%d elements, the address of element %d, major collections %v, told of the store %v: element %d is %q", n, at, majors, told, i, got)
					}
					runtime.KeepAlive(p)
					h.Close()
				}
			}
		}
	}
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

//go:noinline
func storageAt(h *Heap, p unsafe.Pointer, i, at uint32) string {
	return scanRead(h, (*(*Value)(unsafe.Add(p, (int(i)-int(at))*int(ValueSize)))).Ref())
}
