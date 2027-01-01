package vm

import (
	"slices"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A typed array's view's copy of where its elements are and how many,
// which native code reads (typedArrayData's data and length). In a file of
// its own, sorting after the interpreter's, so that what is here moves
// none of their code.

// cacheView fills in what native code reads of t: where its elements are
// and how many, as its buffer has them now, and whether it may be written,
// holding as of epoch, the runtime's typedEpoch.
func (t *typedArrayData) cacheView(epoch uint64) {
	b := t.storage()
	n := t.countIn(b)
	t.data = nil
	if n > 0 {
		t.data = unsafe.Pointer(&b.bytes[t.byteOffset])
	}
	t.length = n
	t.readonly = b != nil && b.immutable
	t.gone = b == nil || b.detached || t.byteOffset > len(b.bytes) ||
		!t.tracking && t.byteOffset+t.fixedLength*elemInfos[t.kind].size > len(b.bytes) ||
		t.tracking && b.block != nil
	t.noLength = t.gone || t.ownLength
	t.epoch = epoch
	if heap.BigEndian && elemInfos[t.kind].size > 1 {
		// A buffer's elements are little-endian, and who goes by this copy
		// reads them as the machine's: it never holds.
		t.epoch = 0
	}
}

// ownLengthAdded notes on o, a typed array, that it is given a property of
// its own named length: native code asks Go for its length from here
// (typedArrayData's noLength), whatever the copy of its view is as of.
func (r *Runtime) ownLengthAdded(o Object) {
	if t, ok := r.objData(o).(*typedArrayData); ok {
		t.ownLength, t.noLength = true, true
	}
}

// cacheView is t.cacheView as of r's typedEpoch.
func (r *Runtime) cacheView(t *typedArrayData) *typedArrayData {
	t.rt = r
	t.cacheView(r.typedEpoch)
	return t
}

// bufferChanged records that the bytes of buffer o's data b moved or changed
// length, or that it was detached: every view's copy of them (cacheView) is
// stale.
func (r *Runtime) bufferChanged(o Object, b *arrayBufferData) {
	if o != 0 {
		r.payloadResized(o, b)
	}
	r.typedEpoch++
	if r.asmHeaps != nil {
		r.asmHeapsAt()
	}
}

// sweepAsmHeaps drops, at a collection of the engine heap, the heaps whose
// buffer it found dead. The typed code that reads one is as dead, as its
// closure's upvalues hold the view and so the buffer, but the heap itself is
// Go's to collect, later: asked meanwhile for its bytes (asmHeapsAt), it
// would read the buffer's object where there is none, or another.
func (r *Runtime) sweepAsmHeaps(isLive func(heap.Ref) bool) {
	r.asmHeaps = slices.DeleteFunc(r.asmHeaps, func(w weak.Pointer[asmHeap]) bool {
		h := w.Value()
		return h == nil || !isLive(heap.Ref(h.view.buffer))
	})
}

// asmHeapsAt makes the heaps native code reads current (asmHeapKeep), and
// lets go of those collected.
//
//go:noinline
func (r *Runtime) asmHeapsAt() {
	n := 0
	for _, w := range r.asmHeaps {
		if h := w.Value(); h != nil {
			h.at(r)
			r.asmHeaps[n] = w
			n++
		}
	}
	clear(r.asmHeaps[n:])
	r.asmHeaps = r.asmHeaps[:n]
}
