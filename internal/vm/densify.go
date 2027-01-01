package vm

import (
	"math"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

//go:noinline
func (r *Runtime) densify(o Object) { r.densifyTo(o, 0) }

//go:noinline
func (r *Runtime) densifyAdd(o Object, i uint32, v Value) bool {
	if !r.densifyTo(o, uint64(i)+1) {
		return false
	}
	r.storeElem(o, i, v)
	return true
}

func (r *Runtime) densifyTo(o Object, least uint64) bool {
	s := r.objShape(o)
	if r.objFlags(o)&(objHasSparseElements|objExtensible|objArrayLengthWritable|objProtoMet|objSharedElems|objInlineProps) !=
		objHasSparseElements|objExtensible|objArrayLengthWritable || r.objClass(o) != ClassArray || s == nil || s.side != nil {
		return false
	}
	n := uint64(r.heap.ObjElemsLen(heap.Ref(o)))
	length := max(uint64(r.objArrayLenRaw(o)), n, least)
	measure := 2*n + 5*uint64(r.objValn(o))
	if measure < uint64(r.objDensifyAt(o)) || measure < length {
		return false
	}
	keys := r.objKeys(o)
	moved, kept := uint64(0), false
	for _, k := range keys {
		switch {
		case k.flags&propDeleted != 0 || !k.key.IsIndex():
		case k.flags == propDefault && uint64(k.key.Index()) < length:
			moved++
		default:
			kept = true
		}
	}
	if kept || 2*n+5*moved < length || length >= atomIndexTag || length > uint64(r.heap.MaxElems()) {
		r.objSetDensifyAt(o, uint32(min(2*measure, math.MaxUint32)))
		return false
	}
	store, err := r.heap.ObjEnsureElemsCap(heap.Ref(o), uint32(length))
	if err != nil {
		panic(err)
	}
	for i := uint32(n); i < uint32(length); i++ {
		*r.heap.ValueArraySlotPtr(store, i) = elemHole.HeapValue()
	}
	r.heap.ObjSetElemsLen(heap.Ref(o), uint32(length))
	if moved > 0 {
		vals := r.objVals(o)
		rest := make([]Property, 0, len(keys)-int(moved))
		for i, k := range keys {
			switch {
			case k.flags&propDeleted != 0:
			case k.key.IsIndex():
				r.heap.StoreElem(store, k.key.Index(), vals[i].HeapValue())
			default:
				rest = append(rest, Property{key: k.key, flags: k.flags, value: vals[i]})
			}
		}
		proto := s.proto
		r.objSetValn(o, 0)
		r.objSetShape(o, r.rootFor(ClassArray, proto))
		for _, p := range rest {
			r.objAppendProp(o, p)
		}
	}
	r.objSetDensifyAt(o, 0)
	r.objClearFlags(o, objHasSparseElements)
	if verifyShapes {
		r.checkShape(o)
	}
	return true
}
