package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// Go-side extern payload TracePayload implementations for Runtime.heap GC.
// Every Go struct attached to an engine-heap object via objSetData /
// AttachExtern that holds any engine-heap reference (Value, Object, String,
// Symbol, BigInt, upvalue, *Realm, *Module, *shape) implements
// heap.PayloadTracer here so both minor and major collections trace every
// reachable object without false reclamation.

func visitObjRef(v *heap.Visitor, o Object) {
	if o != 0 && o != absentHolder {
		v.VisitRef(heap.Ref(o))
	}
}

func visitStrRef(v *heap.Visitor, s String) {
	if s != 0 {
		v.VisitRef(heap.Ref(s))
	}
}

func visitFrame(v *heap.Visitor, fr *stackFrame) {
	visitObjRef(v, fr.callee)
	v.VisitValue(fr.this.HeapValue())
}

// TracePayload traces a CallSite object's captured frame references.
func (cs *callSite) TracePayload(v *heap.Visitor) {
	if cs == nil {
		return
	}
	visitFrame(v, &cs.frame)
}

// TracePayload traces a stackTrace's captured frames and cached stack value.
func (st *stackTrace) TracePayload(v *heap.Visitor) {
	if st == nil {
		return
	}
	v.VisitValue(st.value.HeapValue())
	for i := range st.frames {
		visitFrame(v, &st.frames[i])
	}
}

// TracePayload traces a TypedArray's backing ArrayBuffer object.
func (t *typedArrayData) TracePayload(v *heap.Visitor) {
	if t == nil {
		return
	}
	visitObjRef(v, t.buffer)
}

// TracePayload traces a Map or Set's carded KindValueArray entry store.
// Because individual inserts write through StoreElem on entriesRef rather than
// ObjectBarrier on m.owner, minor GC only scans dirty cards of entriesRef.
func (m *jsMap) TracePayload(v *heap.Visitor) {
	if m == nil || m.entriesRef == heap.RefNull {
		return
	}
	v.VisitRef(m.entriesRef)
}

// TracePayload traces the Map/Set referenced by a Map or Set iterator.
func (d *mapIterData) TracePayload(v *heap.Visitor) {
	if d == nil || d.m == nil {
		return
	}
	// Its entries are the collection's to trace, which its barriers tell of.
	if d.m.owner != 0 {
		visitObjRef(v, d.m.owner)
	} else {
		d.m.TracePayload(v)
	}
}

// TracePayload traces a sync-to-async iterator step's output promise and cursor.
func (d *syncToAsyncStepData) TracePayload(v *heap.Visitor) {
	if d == nil {
		return
	}
	visitObjRef(v, d.out)
	if d.st != nil {
		v.VisitValue(d.st.iter.HeapValue())
		v.VisitValue(d.st.next.HeapValue())
		visitObjRef(v, d.st.arr)
	}
}

// TracePayload traces an array iterator's target object.
func (d *arrayIterData) TracePayload(v *heap.Visitor) {
	if d == nil {
		return
	}
	visitObjRef(v, d.a.o)
}

// TracePayload traces a string iterator's underlying String.
func (d *stringIterData) TracePayload(v *heap.Visitor) {
	if d == nil {
		return
	}
	visitStrRef(v, d.s)
}

// TracePayload traces a RegExp String Iterator's matcher and subject string.
func (d *regExpStringIterData) TracePayload(v *heap.Visitor) {
	if d == nil {
		return
	}
	v.VisitValue(d.matcher.HeapValue())
	visitStrRef(v, d.s)
}

// TracePayload traces a RegExp object's creating realm record and cached annex.
func (d *regexpData) TracePayload(v *heap.Visitor) {
	if d == nil {
		return
	}
	if d.realm != nil && d.realm.recordID != 0 {
		v.VisitRecord(heap.RecordRealm, d.realm.recordID)
	}
	if d.re != nil {
		if annex, ok := d.re.Annex().(*regexpAnnex); ok && annex != nil {
			v.VisitTracedRef(annex.source)
			if annex.groups != nil {
				for _, a := range annex.groups.names {
					v.VisitAtom(uint32(a))
				}
				if annex.groups.shape != nil && annex.groups.shape.recordID != 0 {
					v.VisitRecord(heap.RecordShape, annex.groups.shape.recordID)
				}
			}
		}
	}
}

func tracePromiseCap(v *heap.Visitor, cap *promiseCapability) {
	if cap == nil {
		return
	}
	visitObjRef(v, cap.promise)
	v.VisitValue(cap.resolve.HeapValue())
	v.VisitValue(cap.reject.HeapValue())
}

// TracePayload traces a Promise's settled value and pending reactions.
func (p *promiseData) TracePayload(v *heap.Visitor) {
	if p == nil {
		return
	}
	v.VisitValue(p.value.HeapValue())
	for i := range p.reactions {
		rc := &p.reactions[i]
		v.VisitValue(rc.onFulfilled.HeapValue())
		v.VisitValue(rc.onRejected.HeapValue())
		visitObjRef(v, rc.result)
		tracePromiseCap(v, rc.cap)
		v.VisitValue(rc.ctx.HeapValue())
		// A generator is its object's to trace, which its barriers tell of;
		// an async function's has none.
		if rc.gen != nil && rc.gen.self != 0 {
			visitObjRef(v, rc.gen.self)
		} else if rc.gen != nil {
			rc.gen.TracePayload(v)
		}
	}
}

// TracePayload traces a resolving pair's target promise.
func (p *resolvingPair) TracePayload(v *heap.Visitor) {
	if p == nil {
		return
	}
	visitObjRef(v, p.promise)
}

// TracePayload traces a PromiseCapability's promise, resolve, and reject.
func (c *promiseCapability) TracePayload(v *heap.Visitor) {
	tracePromiseCap(v, c)
}

// TracePayload traces what a Promise combinator's element shares with the others.
func (e *combinatorElem) TracePayload(v *heap.Visitor) {
	if e != nil && e.state != nil {
		visitObjRef(v, e.state.owner)
	}
}

// TracePayload traces what a Promise combinator's elements share.
func (st *combinatorState) TracePayload(v *heap.Visitor) {
	tracePromiseCap(v, st.cap)
	for _, k := range st.keys {
		v.VisitAtom(uint32(k))
	}
	for _, val := range st.values {
		v.VisitValue(val.HeapValue())
	}
}

// TracePayload traces an Iterator Helper's iterators, callbacks, and buffers.
func (h *iterHelperData) TracePayload(v *heap.Visitor) {
	if h == nil {
		return
	}
	v.VisitValue(h.iter.HeapValue())
	v.VisitValue(h.next.HeapValue())
	v.VisitValue(h.fn.HeapValue())
	v.VisitValue(h.inner.HeapValue())
	v.VisitValue(h.innerNext.HeapValue())
	for _, val := range h.buf {
		v.VisitValue(val.HeapValue())
	}
	for _, item := range h.concat {
		v.VisitValue(item.method.HeapValue())
		v.VisitValue(item.iterable.HeapValue())
	}
	if h.zip != nil {
		for _, it := range h.zip.iters {
			v.VisitValue(it.iter.HeapValue())
			v.VisitValue(it.next.HeapValue())
		}
		for _, val := range h.zip.padding {
			v.VisitValue(val.HeapValue())
		}
		for _, a := range h.zip.keys {
			v.VisitAtom(uint32(a))
		}
	}
	v.VisitValue(h.argv[0].HeapValue())
	v.VisitValue(h.argv[1].HeapValue())
}

// TracePayload traces an Iterator.from wrapper's underlying iterator and next.
func (w *wrapData) TracePayload(v *heap.Visitor) {
	if w == nil {
		return
	}
	v.VisitValue(w.iter.HeapValue())
	v.VisitValue(w.next.HeapValue())
}

// TracePayload traces a DisposableStack's registered resources.
func (d *disposableStackData) TracePayload(v *heap.Visitor) {
	if d == nil || d.cap == nil {
		return
	}
	for _, res := range d.cap.stack {
		v.VisitValue(res.value.HeapValue())
		v.VisitValue(res.method.HeapValue())
	}
}

// TracePayload traces an in-flight AsyncDisposableStack disposal state's
// resources, result promise, and thrown completion.
func (st *disposeAsyncState) TracePayload(v *heap.Visitor) {
	if st == nil {
		return
	}
	for _, res := range st.stack {
		v.VisitValue(res.value.HeapValue())
		v.VisitValue(res.method.HeapValue())
	}
	visitObjRef(v, st.promise)
	visitThrown(v, st.completion)
}

// TracePayload traces an in-flight deferred module import's module record and
// result promise.
func (st *deferredAsyncDepsState) TracePayload(v *heap.Visitor) {
	if st == nil {
		return
	}
	if st.mod != nil && st.mod.recordID != 0 {
		v.VisitRecord(heap.RecordModule, st.mod.recordID)
	}
	visitObjRef(v, st.result)
}

// TracePayload traces a lazy global entry's getter function and key atom.
func (e *lazyGlobalEntry) TracePayload(v *heap.Visitor) {
	if e == nil {
		return
	}
	v.VisitAtom(uint32(e.key))
	visitObjRef(v, e.getter)
}

// TracePayload traces a ShadowRealm object's realm record.
func (d *shadowRealmData) TracePayload(v *heap.Visitor) {
	if d == nil || d.realm == nil || d.realm.recordID == 0 {
		return
	}
	v.VisitRecord(heap.RecordRealm, d.realm.recordID)
}

// TracePayload traces an Array.fromAsync state object's references.
func (st *fromAsyncState) TracePayload(v *heap.Visitor) {
	if st == nil {
		return
	}
	visitObjRef(v, st.result)
	visitObjRef(v, st.target)
	v.VisitValue(st.iter.HeapValue())
	v.VisitValue(st.next.HeapValue())
	if st.a != nil {
		visitObjRef(v, st.a.o)
	}
	v.VisitValue(st.mapper.HeapValue())
	v.VisitValue(st.thisArg.HeapValue())
	v.VisitValue(st.pendingReason.HeapValue())
}

// TracePayload traces an Intl.Segments object's subject string.
func (d *segmentsData) TracePayload(v *heap.Visitor) {
	if d == nil {
		return
	}
	visitStrRef(v, d.input)
}

// TracePayload traces an Intl.Segmenter iterator's underlying segments string.
func (d *segmentIterData) TracePayload(v *heap.Visitor) {
	if d == nil || d.segments == nil {
		return
	}
	visitStrRef(v, d.segments.input)
}

// TracePayload traces a Module namespace object's module record.
func (m *Module) TracePayload(v *heap.Visitor) {
	if m == nil || m.recordID == 0 {
		return
	}
	v.VisitRecord(heap.RecordModule, m.recordID)
}

// TracePayload traces a deferred module namespace object's module record.
func (d *deferredModule) TracePayload(v *heap.Visitor) {
	if d == nil || d.m == nil || d.m.recordID == 0 {
		return
	}
	v.VisitRecord(heap.RecordModule, d.m.recordID)
}

// TracePayload traces a module namespace getter's source module record and key atom.
func (d *nsBindingGetterData) TracePayload(v *heap.Visitor) {
	if d == nil {
		return
	}
	v.VisitAtom(uint32(d.key))
	if d.src != nil && d.src.recordID != 0 {
		v.VisitRecord(heap.RecordModule, d.src.recordID)
	}
}

// TracePayload traces a dynamic import evaluation state's module and result promise.
func (st *importEvalState) TracePayload(v *heap.Visitor) {
	if st == nil {
		return
	}
	if st.mod != nil && st.mod.recordID != 0 {
		v.VisitRecord(heap.RecordModule, st.mod.recordID)
	}
	visitObjRef(v, st.result)
}
