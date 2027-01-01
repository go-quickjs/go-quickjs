package heap

import (
	"fmt"
	"slices"
	"testing"
)

// AppendElems tells the barrier of an old array's store once, however many young
// values it appends, and those live through the next minor collection, which reads the
// store once, and with a mark open that has been through it, through the mark. A store
// the barrier knows already is told which of its cards are written to nonetheless: the
// first value is the last of a card's, and of the most the last one the first of another's.
func TestAppendedTogetherAreTold(t *testing.T) {
	t.Parallel()
	for _, room := range []uint32{300, 1000} { // a store without cards, one with
		for _, n := range []int{2, 3, appendCopies, appendCopies + 1, CardSlots + 2} {
			for mode := range 4 {
				open, known := mode&1 != 0, mode&2 != 0
				t.Run(fmt.Sprintf("%d of %d, mark open %v, store known %v", n, room, open, known), func(t *testing.T) {
					t.Parallel()
					h, root := stepsHeap(t, StepMode{})
					arr, store := appendedTo(t, h, root, room, 2*CardSlots-1)
					h.minorOnly()
					scans := 0
					h.OnRememberedScan = func(owner Ref) {
						if owner == store {
							scans++
						}
					}
					for turn := range 2 {
						var vals []Value
						for range n {
							make := func() (Ref, error) { return h.AllocObject(0, 0) }
							if open {
								vals = append(vals, ObjectValue(letGo(t, h, make)))
								continue
							}
							v, err := make()
							if err != nil {
								t.Fatal(err)
							}
							vals = append(vals, ObjectValue(v))
						}
						if open {
							h.markOpened()
						}
						if known {
							h.StoreElem(store, 0, vals[0])
						}
						before, at := len(h.remSet), h.ObjElemsLen(arr)
						scans = 0
						if !h.AppendElems(h.ObjectHeader(arr), vals) {
							t.Fatal("not appended")
						}
						if told := h.remSet[before:]; known && len(told) != 0 || !known && (len(told) != 1 || told[0] != store) {
							t.Fatalf("turn %d: the barrier has %v more, of the store %d", turn, told, store)
						}
						if got := slotsOf(h, store, at, h.ObjElemsLen(arr)); !slices.Equal(got, vals) {
							t.Fatalf("turn %d: %v appended, want %v", turn, got, vals)
						}
						h.minorOnly()
						if scans != 1 {
							t.Errorf("turn %d: the store was read %d times, want once", turn, scans)
						}
						if open {
							h.checkStep()
							h.CollectMajor()
						}
						for i, v := range vals {
							if !h.IsLive(v.Ref()) {
								t.Errorf("turn %d: value %d is dead", turn, i)
							}
						}
					}
				})
			}
		}
	}
}

// Where the values do not all fit, or the store is not the array's alone, nothing is
// written, and no barrier told.
func TestAppendedTogetherOrNotAtAll(t *testing.T) {
	t.Parallel()
	for _, room := range []uint32{64, 1000} {
		for _, c := range []struct {
			name   string
			left   uint32 // slots free, of 12 values
			shared bool
			empty  bool
			want   bool
		}{
			{"room for all", 12, false, false, true},
			{"for all but one", 11, false, false, false},
			{"for one", 1, false, false, false},
			{"for none", 0, false, false, false},
			{"shared", 30, true, false, false},
			{"no store", 0, false, true, false},
		} {
			t.Run(fmt.Sprintf("%s, of %d", c.name, room), func(t *testing.T) {
				t.Parallel()
				h, root := stepsHeap(t, StepMode{})
				n := room - c.left
				arr, store := appendedTo(t, h, root, room, n)
				h.minorOnly()
				if c.shared {
					h.ValueArrayHeader(store).Flags |= FlagShared
				}
				if c.empty {
					h.ObjSetElems(arr, RefNull)
					n = 0
				}
				was, use, told := slotsOf(h, store, 0, room), h.ValueArrayHeader(store).InitLen, len(h.remSet)
				v, err := h.AllocObject(0, 0)
				if err != nil {
					t.Fatal(err)
				}
				vals := slices.Repeat([]Value{ObjectValue(v)}, 12)
				if got := h.AppendElems(h.ObjectHeader(arr), vals); got != c.want {
					t.Fatalf("appended: %v, want %v", got, c.want)
				}
				if c.want {
					if got := h.ObjElemsLen(arr); got != n+12 {
						t.Errorf("%d elements, want %d", got, n+12)
					}
					return
				}
				if got := h.ObjElemsLen(arr); got != n {
					t.Errorf("%d elements, want %d as before", got, n)
				}
				if !slices.Equal(slotsOf(h, store, 0, room), was) || h.ValueArrayHeader(store).InitLen != use {
					t.Error("the store was written to")
				}
				if len(h.remSet) != told {
					t.Error("the barrier was told")
				}
			})
		}
	}
}

// appendedTo is an array held by root with a store of its own of room slots, n in use.
func appendedTo(t *testing.T, h *Heap, root Ref, room, n uint32) (arr, store Ref) {
	t.Helper()
	arr, err := h.AllocArrayWithFlags(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	h.StoreElem(root, 0, ObjectValue(arr))
	if store, err = h.AllocValueArray(KindValueArray, room); err != nil {
		t.Fatal(err)
	}
	for i := range room {
		h.StoreElem(store, i, Undefined)
	}
	h.ValueArrayHeader(store).InitLen = n
	h.ObjSetElems(arr, store)
	h.ObjSetElemsLen(arr, n)
	return arr, store
}

// slotsOf is what the store's slots from from up to to hold.
func slotsOf(h *Heap, store Ref, from, to uint32) (all []Value) {
	for i := from; i < to; i++ {
		all = append(all, *h.ValueArraySlotPtr(store, i))
	}
	return all
}
