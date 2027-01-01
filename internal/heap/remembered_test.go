package heap

import (
	"strings"
	"testing"
	"unsafe"
)

// Each kind of edge from what is old to what is young is found before a minor
// collection where no barrier told of it, or one told of another object, while
// a handle keeps the young object alive all the same; and is not where one did
// (Unremembered).
func TestUnrememberedIsFound(t *testing.T) {
	t.Parallel()
	type edges struct {
		h                                 *Heap
		obj, grown, arr, carded, cell, fn Ref
		weak, ext                         Ref
		payload                           *testPayload
		rec                               *testShapeRecord
		recID                             uint32
		other                             Ref // old, and no owner of what is stored
	}
	raw := func(h *Heap, store Ref, i uint32, v Ref) { *h.ValueArraySlotPtr(store, i) = ObjectValue(v) }
	for _, c := range []struct {
		name  string
		store func(e *edges, v Ref)
		tell  func(e *edges)
		want  string
	}{
		{"an inline property", func(e *edges, v Ref) {
			*(*Value)(e.h.cage.ptrAt(e.h.ObjectHeader(e.obj).Vals)) = ObjectValue(v)
		}, func(e *edges) { e.h.ObjectBarrier(e.obj) }, "in it,"},
		{"a property of a table", func(e *edges, v Ref) { raw(e.h, e.h.ObjPropStoreRef(e.grown), 9, v) },
			func(e *edges) { e.h.ObjectBarrier(e.grown) }, "in property slot 9 of its table"},
		{"a property of a table, whose own barrier", func(e *edges, v Ref) { raw(e.h, e.h.ObjPropStoreRef(e.grown), 9, v) },
			func(e *edges) { e.h.ElementBarrierRef(e.h.ObjPropStoreRef(e.grown), 9) }, "in property slot 9 of its table"},
		{"an element", func(e *edges, v Ref) { raw(e.h, e.arr, 3, v) },
			func(e *edges) { e.h.ElementBarrierRef(e.arr, 3) }, "in slot 3,"},
		{"an element of many", func(e *edges, v Ref) { raw(e.h, e.carded, 700, v) },
			func(e *edges) { e.h.ElementBarrierRef(e.carded, 700) }, "in slot 700,"},
		{"an element whose neighbours' card is dirty", func(e *edges, v Ref) {
			e.h.ElementBarrierRef(e.carded, 3)
			raw(e.h, e.carded, 700, v)
		}, func(e *edges) { e.h.StoreElemRange(e.carded, 600, 800) }, "in slot 700, whose card is clean,"},
		{"a captured variable", func(e *edges, v Ref) { e.h.CellHeader(e.cell).Value = ObjectValue(v) },
			func(e *edges) { e.h.ObjectBarrier(e.cell) }, "in it,"},
		{"a function's capture", func(e *edges, v Ref) {
			*(*Ref)(unsafe.Add(e.h.cage.ptrAt(e.fn), FunctionHdrSize)) = v
		}, func(e *edges) { e.h.ObjectBarrier(e.fn) }, "in it,"},
		{"an ephemeron table's value", func(e *edges, v Ref) {
			raw(e.h, e.weak, 0, e.other)
			raw(e.h, e.weak, 1, v)
		}, func(e *edges) { e.h.StoreElemRange(e.weak, 0, 2) }, "in slot 1,"},
		{"an ephemeron table's key", func(e *edges, v Ref) {
			raw(e.h, e.weak, 2, v)
			*e.h.ValueArraySlotPtr(e.weak, 3) = Undefined
		}, func(e *edges) { e.h.StoreElemRange(e.weak, 2, 4) }, "in slot 2,"},
		{"a payload", func(e *edges, v Ref) { e.payload.refs = append(e.payload.refs, v) },
			func(e *edges) { e.h.ObjectBarrier(e.ext) }, "in its *heap.testPayload, behind a pointer,"},
		{"a record", func(e *edges, v Ref) { e.rec.forInKeys = v },
			func(e *edges) { e.h.TouchRecord(RecordShape, e.recID) }, "(*heap.testShapeRecord), which is not touched, has the young object"},
	} {
		for _, told := range []string{"no one", "another", "the owner"} {
			t.Run(c.name+" told of to "+told, func(t *testing.T) {
				t.Parallel()
				h, err := New(Config{Checks: Checks{Remembered: 1}})
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
				must := func(ref Ref, err error) Ref {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
					h.PinValue(ObjectValue(ref))
					return ref
				}
				array := func(kind Kind, n uint32) Ref {
					a := must(h.AllocValueArray(kind, n))
					for i := range n {
						h.StoreElem(a, i, Undefined)
					}
					h.ValueArrayHeader(a).InitLen = n
					return a
				}
				defer h.CloseHandleScope(h.OpenHandleScope())
				e := &edges{h: h}
				e.obj = must(h.AllocObject(0, 2))
				h.SetInlineProp(e.obj, 0, Undefined)
				e.grown = must(h.AllocObject(0, 0))
				for range 20 {
					if _, err := h.ObjAppendProp(e.grown, Undefined); err != nil {
						t.Fatal(err)
					}
				}
				e.arr, e.carded = array(KindValueArray, 8), array(KindValueArray, 1000)
				if !h.ValueArrayHeader(e.carded).IsCarded() {
					t.Fatal("an array of 1000 elements has no cards")
				}
				e.weak = array(KindEphemeronTable, 4)
				e.cell = must(h.AllocCell(Undefined))
				e.fn = must(h.AllocFunction(0, 0, 1))
				e.ext = must(h.AllocExotic(KindObject, 0, 0, ObjFlagHasExt))
				e.payload = &testPayload{}
				h.AttachExtern(e.ext, e.payload, 64, ExternGoHeap)
				e.other = must(h.AllocObject(0, 0))
				e.rec = &testShapeRecord{}
				e.recID = h.RegisterRecord(RecordShape, e.rec)
				h.CollectMinor()
				if found := h.Unremembered(); len(found) != 0 {
					t.Fatalf("before anything is stored: %q", found)
				}

				c.store(e, must(h.AllocObject(0, 0)))
				switch told {
				case "another":
					h.ObjectBarrier(e.other)
				case "the owner":
					c.tell(e)
				}
				found := h.Unremembered()
				if told == "the owner" {
					if len(found) != 0 {
						t.Errorf("found, of a store the owner's barrier told of: %q", found)
					}
				} else if len(found) != 1 || !strings.Contains(found[0], c.want) {
					t.Errorf("found %q, want one with %q", found, c.want)
				}
				c.tell(e)
				h.CollectMinor()
				if found := h.Unremembered(); len(found) != 0 {
					t.Errorf("found, once the collection has made all of it old: %q", found)
				}
			})
		}
	}
}
