package vm

import (
	"math"
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Indexed-key records for ordinary objects backed by Runtime.heap's
// KindRecordWord (for indices < 63) and KindExotic(*ordElems) (past 63),
// stored under the private atomElemsSlot property as an 8-byte
// TagElemsRecordSlot Value (zero Go pointers in Value).

const recordWordLimit = 63
const recordWordRoom = recordWordLimit

func wordRank(bits64 uint64, i uint32) int {
	return bits.OnesCount64(bits64 & (1<<i - 1))
}

func (r *Runtime) isRecordWordRef(ref heap.Ref) bool {
	return ref != heap.RefNull && r.recordWord(ref).Kind == heap.KindRecordWord
}

func (r *Runtime) ordElemsOfRef(ref heap.Ref) *ordElems {
	if ref == heap.RefNull {
		return nil
	}
	h := r.refs.Object(ref)
	if !h.HasExtern() {
		return nil
	}
	e, _ := r.refs.Payload(h).(*ordElems)
	return e
}

func (r *Runtime) recordWordVals(ref heap.Ref) []Value {
	return valuesOf(r.recordWord(ref).Vals())
}

// recordWord is the header of the record ref, not null, of one word where its
// kind says so (isRecordWordRef).
func (r *Runtime) recordWord(ref heap.Ref) *heap.RecordWordObj {
	return (*heap.RecordWordObj)(r.refs.Ptr(ref))
}

// putRecordVal stores v at j of the values of the record ref of one word, whose
// header is rw.
func (r *Runtime) putRecordVal(ref heap.Ref, rw *heap.RecordWordObj, j int, v Value) {
	rw.Vals()[j] = v.HeapValue()
	if v.IsHeapRef() && rw.Flags&heap.FlagLogged == 0 {
		r.heap.RememberOwner(ref)
	}
}

// recordSlotIn is where in its table o, of the layout s, has the record of its
// index keys (atomElemsSlot), having one (objElemRecord).
func (r *Runtime) recordSlotIn(o Object, s *shape) int32 {
	if s.recSlot > 0 {
		return int32(s.recSlot - 1)
	}
	return r.findRecordSlotIdx(o)
}

// recordRefIn is the record of o, which has one, whose header is h and whose
// layout is s.
func (r *Runtime) recordRefIn(o Object, h *heap.ObjectHeader, s *shape) heap.Ref {
	return r.headVal(h, r.recordSlotIn(o, s)).HeapValue().Ref()
}

//go:noinline
func (r *Runtime) findRecordSlotIdx(o Object) int32 {
	i := r.objFindOwn(o, atomElemsSlot)
	if i < 0 {
		panic("vm: an object marked with a record of its elements has none")
	}
	if s := r.objShape(o); s != nil && !s.loose && i < math.MaxInt16 {
		s.recSlot = int16(i + 1)
	}
	return i
}

func (r *Runtime) recordRefOf(o Object) (heap.Ref, int32) {
	h := r.head(o)
	if headFlags(h)&objElemRecord == 0 {
		return heap.RefNull, -1
	}
	idx := r.recordSlotIn(o, r.headShape(h))
	return r.headVal(h, idx).HeapValue().Ref(), idx
}

func (r *Runtime) recGet(o Object, i uint32) (Value, bool) {
	ref, _ := r.recordRefOf(o)
	return r.recGetRef(ref, i)
}

// recGetRef is the value of the index i in the record ref, or false where it
// has none, or there is no record.
func (r *Runtime) recGetRef(ref heap.Ref, i uint32) (Value, bool) {
	if ref == heap.RefNull {
		return Undefined, false
	}
	rw := r.recordWord(ref)
	if rw.Kind != heap.KindRecordWord {
		return r.ordElemsOfRef(ref).get(i)
	}
	if i >= recordWordLimit || rw.Mask&(1<<i) == 0 {
		return Undefined, false
	}
	return Value(rw.Val(wordRank(rw.Mask, i))), true
}

func (r *Runtime) recHas(o Object, i uint32) bool {
	ref, _ := r.recordRefOf(o)
	if ref == heap.RefNull {
		return false
	}
	if r.isRecordWordRef(ref) {
		b := r.heap.RecordWordHeader(ref).Mask
		return i < recordWordLimit && b&(1<<i) != 0
	}
	return r.ordElemsOfRef(ref).has(i)
}

func (r *Runtime) recSetRef(ref heap.Ref, i uint32, val Value) bool {
	if ref == heap.RefNull {
		return false
	}
	rw := r.recordWord(ref)
	if rw.Kind != heap.KindRecordWord {
		return r.ordElemsOfRef(ref).set(r, i, val)
	}
	if i >= recordWordLimit || rw.Mask&(1<<i) == 0 {
		return false
	}
	r.putRecordVal(ref, rw, wordRank(rw.Mask, i), val)
	return true
}

func (r *Runtime) recCount(o Object) int {
	ref, _ := r.recordRefOf(o)
	if ref == heap.RefNull {
		return 0
	}
	if r.isRecordWordRef(ref) {
		return bits.OnesCount64(r.heap.RecordWordHeader(ref).Mask)
	}
	return int(r.ordElemsOfRef(ref).n)
}

func (r *Runtime) recIndices(o Object, dst []uint32) []uint32 {
	ref, _ := r.recordRefOf(o)
	if ref == heap.RefNull {
		return dst
	}
	if r.isRecordWordRef(ref) {
		for b := r.heap.RecordWordHeader(ref).Mask; b != 0; b &= b - 1 {
			dst = append(dst, uint32(bits.TrailingZeros64(b)))
		}
		return dst
	}
	return r.ordElemsOfRef(ref).indices(dst)
}

func (r *Runtime) recPutAt(o Object, slotIdx int32, ref heap.Ref, i uint32, val Value) {
	rw := r.recordWord(ref)
	if rw.Kind != heap.KindRecordWord {
		r.ordElemsOfRef(ref).put(r, i, val)
		return
	}
	if i >= recordWordLimit {
		r.recordToElems(o, slotIdx, ref).put(r, i, val)
		return
	}
	b := rw.Mask
	n := bits.OnesCount64(b)
	room := int(rw.Aux16)
	if b>>i == 0 && n < room {
		r.putRecordVal(ref, rw, n, val)
		rw.Mask = b | (1 << i)
		return
	}
	j := wordRank(b, i)
	if b&(1<<i) != 0 {
		r.putRecordVal(ref, rw, j, val)
		return
	}
	if n == room {
		newRoom := min(max(n+1, n+n/2+recordFirstRoom), recordWordRoom)
		newRef, err := r.heap.AllocRecordWordCap(b|(1<<i), newRoom)
		if err != nil {
			return
		}
		oldVals := valuesOf(rw.Vals())
		newVals := r.recordWordVals(newRef)
		copy(newVals, oldVals[:j])
		newVals[j] = val
		copy(newVals[j+1:], oldVals[j:n])
		r.storeProp(o, slotIdx, elemsRecordValue(newRef))
		r.retireRecordWord(ref)
		return
	}
	vals := valuesOf(rw.Vals())
	copy(vals[j+1:n+1], vals[j:n]) // store: moved within a storage that is told of whole
	r.putRecordVal(ref, rw, j, val)
	rw.Mask = b | (1 << i)
}

func (r *Runtime) recRemove(o Object, i uint32) bool {
	ref, _ := r.recordRefOf(o)
	if ref == heap.RefNull {
		return false
	}
	if !r.isRecordWordRef(ref) {
		return r.ordElemsOfRef(ref).remove(i)
	}
	rw := r.heap.RecordWordHeader(ref)
	b := rw.Mask
	if i >= recordWordLimit || b&(1<<i) == 0 {
		return false
	}
	j, n := wordRank(b, i), bits.OnesCount64(b)
	rw.Mask = b &^ (1 << i)
	vals := r.recordWordVals(ref)
	for k := j; k < n-1; k++ {
		vals[k] = vals[k+1] // store: moved within a storage that is told of whole
	}
	vals[n-1] = Undefined
	return true
}

//go:noinline
func (r *Runtime) recordToElems(o Object, slotIdx int32, ref heap.Ref) *ordElems {
	b := r.heap.RecordWordHeader(ref).Mask
	vals := r.recordWordVals(ref)
	top := 0
	if b != 0 {
		top = 64 - bits.LeadingZeros64(b)
	}
	e := newRecordRoom(max(top, recordFirstRoom))
	exRef := r.allocOrdElemsBox(e)
	for j, b2 := 0, b; b2 != 0; j, b2 = j+1, b2&(b2-1) {
		e.put(r, uint32(bits.TrailingZeros64(b2)), vals[j])
	}
	r.storeProp(o, slotIdx, elemsRecordValue(exRef))
	r.retireRecordWord(ref)
	return e
}

// retireRecordWord empties ref, a record of one word its object has another
// in place of: a for...in walking its indices asks no more than whether it
// has them still (forInState.recRef).
func (r *Runtime) retireRecordWord(ref heap.Ref) { r.heap.RecordWordHeader(ref).Mask = 0 }

func (r *Runtime) newWordRecord(o Object, room int) heap.Ref {
	if room <= 0 {
		room = recordFirstRoom
	}
	ref, err := r.heap.AllocRecordWordCap(0, min(room, recordWordRoom))
	if err != nil {
		return heap.RefNull
	}
	r.giveRecord(o, ref)
	return ref
}
