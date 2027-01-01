package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// Write-barrier choke points for property slots, dense element slots, and
// captured variable cells (docs/engine-heap-design.md, "The write barrier").
// All mutations into Runtime.heap-resident objects run through these helpers
// so StickyImmix object and element barriers stay exact.

func (r *Runtime) storeProp(o Object, i int32, v Value) {
	r.heap.ObjStoreProp(heap.Ref(o), uint32(i), v.HeapValue())
}

func (r *Runtime) storeElem(o Object, i uint32, v Value) {
	r.heap.ObjStoreElem(heap.Ref(o), i, v.HeapValue())
}

func (r *Runtime) storeUpval(u upvalue, v Value) {
	if r.setUpval(u, v) {
		r.heap.ObjectBarrier(heap.Ref(u))
	}
}

// setUpval is storeUpval's store, and reports whether its barrier is owed. The
// interpreter's handlers inline it (intendedInlining), which storeUpval, a call
// in it, is too large for, and make the call only for a reference.
func (r *Runtime) setUpval(u upvalue, v Value) (owed bool) {
	*r.refs.CellValue(heap.Ref(u)) = v.HeapValue()
	return v.IsHeapRef()
}

func (r *Runtime) closeUpval(u upvalue) {
	if u != 0 {
		r.heap.CloseCell(heap.Ref(u))
	}
}
