package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Where a typed array's elements are and how many, which Go reads of its data
// (typedArrayData's data and length) and native code of the object itself
// (heap.View). Both are written here alone, and the second from the first
// (writeView). In a file of its own, sorting after the interpreter's, so that
// what is here moves none of their code.

// A typed array's class is the kind the heap makes a View for.
const (
	_ = ClassTypedArray - Class(heap.KindTyped)
	_ = Class(heap.KindTyped) - ClassTypedArray
)

// cacheView fills in what is read of t: where its elements are
// and how many, as its buffer has them now, and whether it may be written,
// holding as of epoch, the runtime's typedEpoch. Whether a script's read of
// the typed array's length gives that length is not the view's to say: it is
// said not to until the prototypes have been asked (Runtime.cacheView).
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
	t.noLength = true
	t.epoch = epoch
	if heap.BigEndian && elemInfos[t.kind].size > 1 {
		// A buffer's elements are little-endian, and who goes by this copy
		// reads them as the machine's: it never holds.
		t.epoch = 0
	}
}

// storageNow is t.storage for an access that t's copy does not answer. Where another
// agent has made a shared buffer longer, which advances no epoch of this runtime's, the
// copy is short of what t has: the epoch is advanced, so that whoever goes by the copy
// has it made again.
func (t *typedArrayData) storageNow() *arrayBufferData {
	b := t.storage()
	if b != nil && b.block != nil && t.epoch == t.rt.typedEpoch && t.length < t.countIn(b) {
		t.rt.bufferChanged(0, b)
	}
	return b
}

// writeView has native code read of the typed array o what its data t says. It
// is called wherever that has changed.
func (r *Runtime) writeView(o Object, t *typedArrayData) {
	*r.heap.TypedView(heap.Ref(o)) = heap.View{Data: uintptr(t.data), Length: t.length, Epoch: t.epoch,
		Kind: uint8(t.kind), ReadOnly: t.readonly, NoLength: t.noLength}
}

// ownLengthAdded notes on o, a typed array, that it is given a property of
// its own named length: native code asks Go for its length from here
// (typedArrayData's noLength), whatever the copy of its view is as of.
func (r *Runtime) ownLengthAdded(o Object) {
	if t, ok := r.objData(o).(*typedArrayData); ok {
		t.ownLength, t.noLength = true, true
		r.writeView(o, t)
	}
}

// cacheView is t.cacheView as of r's typedEpoch, t the view of a typed array
// of the prototype proto, and says whether a read of that array's length
// gives the view's (noLength).
func (r *Runtime) cacheView(proto Object, t *typedArrayData) *typedArrayData {
	t.rt = r
	t.cacheView(r.typedEpoch)
	t.noLength = t.gone || t.ownLength || !r.plainLength(proto)
	return t
}

// viewAnew makes the view of the typed array o, of the data t, anew
// (cacheView).
func (r *Runtime) viewAnew(o Object, t *typedArrayData) {
	r.cacheView(r.objProto(o), t)
	r.writeView(o, t)
}

// viewNow makes the view of the typed array o, of the data t, anew where what
// native code reads of it is as of an epoch before the runtime's, so that an
// element Go has read or written is native code's from the next on.
func (r *Runtime) viewNow(o Object, t *typedArrayData) {
	if !heap.BigEndian && r.heap.TypedView(heap.Ref(o)).Epoch != r.typedEpoch {
		r.viewAnew(o, t)
	}
}

// plainLength reports whether a read of the length of a typed array of the
// prototype proto, with no length of its own, runs a realm's own getter of
// %TypedArray%.prototype, whose answer the view has: the first object from
// proto up that has a length has that getter. What it finds of the chain is
// kept with the chain's validity cell (protoCell's typed), whose end makes
// every view's copy stale, as V8 guards its loads of a typed array's length
// by the prototype chain's validity cell.
func (r *Runtime) plainLength(proto Object) bool {
	if proto != 0 && r.objFlags(proto)&objPolyProto == 0 {
		if info := infoOf[struct{}](r.objShape(proto)); info != nil && info.cell.typed {
			return true
		}
	}
	return r.plainLengthSlow(proto)
}

func (r *Runtime) plainLengthSlow(proto Object) bool {
	if proto == 0 {
		return false
	}
	cell := r.chainCell(proto)
	if cell == nil {
		return false
	}
	for p := proto; p != 0; p = r.objProto(p) {
		if r.objSynthesizes(p, atomLength) {
			return false
		}
		i := r.objFindOwn(p, atomLength)
		if i < 0 {
			continue
		}
		if r.objShape(p).keys[i].flags&(propAccessor|propDeleted|propPrivate|propUninit) != propAccessor {
			return false
		}
		get, _, ok := r.accessorOf(r.objVals(p)[i])
		if !ok || get == 0 {
			return false
		}
		realm := r.Realm
		if fd := r.objFn(get); fd == nil {
			return false
		} else if fd.realm != nil {
			realm = fd.realm
		}
		cell.typed = get == realm.typedLengthFn
		return cell.typed
	}
	return false
}

// typedLength is the length of o, a typed array of the view t, as a read of
// it from o gives it, where that runs no script: false where o has a length
// of its own, or the getter the read would run is no realm's own
// (plainLength).
func (r *Runtime) typedLength(o Object, t *typedArrayData) (int, bool) {
	if t.epoch != r.typedEpoch || r.heap.TypedView(heap.Ref(o)).Epoch != t.epoch {
		r.viewAnew(o, t)
	}
	if !t.noLength {
		return t.length, true
	}
	if t.ownLength && r.objFindOwn(o, atomLength) >= 0 || !r.plainLength(r.objProto(o)) {
		return 0, false
	}
	// Of a view that is gone, or that had a length of its own once, or whose
	// copy was made with no word of its prototypes (asmHeap), native code's
	// to read from here on in the last case.
	t.noLength = t.gone || t.ownLength
	r.writeView(o, t)
	return t.count(), true
}

// protoMoved makes the copy of o's view stale, o a typed array whose
// prototype has changed, and with it what a read of its length gives.
func (r *Runtime) protoMoved(o Object) {
	if t, ok := r.objData(o).(*typedArrayData); ok {
		t.epoch = 0
		r.writeView(o, t)
	}
}

// bufferChanged records that the bytes of buffer o's data b moved or changed
// length, or that it was detached: every view's copy of them (cacheView) is
// stale, and the copies native code reads with no check of the epoch are made
// again here -- the heaps' cells (asmHeapsAt) and the contexts of the typed code
// under way (typedHeapsAt) -- so that typed code reads its heap's place again
// after every call.
func (r *Runtime) bufferChanged(o Object, b *arrayBufferData) {
	if o != 0 {
		r.payloadResized(o, b)
	}
	r.typedEpoch++
	if r.asmHeaps != nil {
		r.asmHeapsAt()
	}
	if len(r.typedRuns) != 0 {
		r.typedHeapsAt()
	}
}

// typedHeapsAt gives the context of each typed code entry under way, the outer
// ones too, its heap's base and length as they are now (nativeTypedCtx).
//
//go:noinline
func (r *Runtime) typedHeapsAt() {
	for _, run := range r.typedRuns {
		if run.ctx != nil && run.ctx.typedCtx().heap != nil {
			run.ctx.heapAt(r)
		}
	}
}

// heapAt gives ctx, a typed entry's with a heap, its heap's base and length as of
// r's typedEpoch.
func (ctx *nativeCtx) heapAt(r *Runtime) {
	t := ctx.typedCtx()
	h := t.heap
	h.at(r)
	t.heapBase, t.heapLen = uintptr(h.base), h.len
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
