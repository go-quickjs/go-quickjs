//go:build quickjs_wasm

package wasmjs

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/wasm/internal/engine"
)

// What wasm holds of JavaScript's.
//
// A JavaScript value wasm holds -- an externref in a table, a global, a
// struct, a frame; the function an import calls -- is a slot of the heap's
// (heap.TracedRef), which is no root. A major collection comes to it through
// wasm's objects (engine.Walker): from the objects that stand for them, which
// are payloads of the heap's, and from the calls that run (api's calls). So a
// cycle through both sides goes: an instance whose import's closure has the
// instance, a table with an object that has the table. A slot no walk comes
// to is free with the collection, its generation another from then on: what
// still names it is told so, and never another value's.
//
// A minor collection does not walk. The slots made since the last collection
// are its roots, and what an older slot names is old.
//
// What the bridge has in Go alone while script may run it holds. Of wasm's --
// arguments converted before the next one's conversion runs script -- hold does.
// Of JavaScript's -- what is converted for it, or read of it, before the next is
// -- the runtime does, until the scope that is open is closed (vm.Runtime's
// OpenHeld): a list whole (HoldValues, as listToJS's), a value by itself
// (HoldValue). Script need not run for that: the object that stands for a struct
// is made by a call (gcObject), and a collection comes at any.

// trace is what wasm is given for v, for hostValue: a slot of the heap's for
// what a collection frees, else v itself.
func (a *api) trace(v vm.Value) any {
	if v.NeedsHostRoot() {
		return a.rt.Heap().AllocTracedRef(v.HeapValue())
	}
	return v
}

// hostValue is the JavaScript value h stands for, which wasm held (trace).
func (a *api) hostValue(h any) vm.Value {
	switch h := h.(type) {
	case vm.Value:
		return h
	case heap.TracedRef:
		v, ok := a.rt.Heap().ReadTracedRef(h)
		if !ok {
			panic("wasmjs: a value WebAssembly holds was collected: the walk of its objects did not come to it")
		}
		return vm.Value(v)
	case *engine.Past:
		panic("wasmjs: WebAssembly reads " + h.String())
	}
	return vm.Undefined
}

// hold keeps r, and what it reaches, until unhold of the length held had
// before.
func (a *api) hold(r engine.Ref) {
	if !r.IsNull() && !r.IsI31() {
		a.held = append(a.held, r)
	}
}

func (a *api) unhold(n int) {
	clear(a.held[n:])
	a.held = a.held[:n]
}

// walker is the walk of wasm's objects of the collection v is of, which begins
// at p. A collection that marks in steps walks from there once more at its end:
// nothing tells it what a script or wasm's code has written meanwhile into what
// the walk had been at.
func (a *api) walker(v *heap.Visitor, p heap.Payload) *engine.Walker {
	v.WalksFrom(p)
	a.walk.Gen, a.visitor = v.TracedGen(), v
	return &a.walk
}

// visitHost visits what the walk came to of JavaScript's.
func (a *api) visitHost(h any) {
	switch h := h.(type) {
	case heap.TracedRef:
		a.visitor.VisitTracedRef(h)
	case error:
		// What JavaScript threw, of an exception made of it.
		if t, ok := thrownValue(h); ok {
			a.visitor.VisitValue(t.HeapValue())
		}
	case *engine.Past:
		panic("wasmjs: a frame has " + h.String())
	}
}

// checkWalked panics where a value a running call has in its frames goes with
// the collection (heap.Heap's OnTracedSweep).
func (a *api) checkWalked(stays func(heap.TracedRef) bool) {
	a.calls.CheckWalked(func(h any, where string) {
		if tr, ok := h.(heap.TracedRef); ok && !stays(tr) {
			panic("wasmjs: a collection frees the value in " + where)
		}
	})
}

// TracePayload walks the table a WebAssembly.Table stands for.
func (d *tableData) TracePayload(v *heap.Visitor) {
	if v.IsMajor() {
		d.a.walker(v, d).Table(d.t) // noscript: a walk grows no memory
	}
}

// TracePayload walks the global a WebAssembly.Global stands for.
func (d *globalData) TracePayload(v *heap.Visitor) {
	if v.IsMajor() {
		d.a.walker(v, d).Global(d.g) // noscript: a walk grows no memory
	}
}

// TracePayload walks the struct or array an opaque object stands for.
func (d *gcSlot) TracePayload(v *heap.Visitor) {
	if v.IsMajor() {
		d.a.walker(v, d).Ref(d.ref) // noscript: a walk grows no memory
	}
}

// TracePayload walks the exception a WebAssembly.Exception stands for.
func (d *exceptionData) TracePayload(v *heap.Visitor) {
	if v.IsMajor() {
		d.a.walker(v, d).Ref(engine.ExnRef(d.e)) // noscript: a walk grows no memory
	}
}

// TracePayload walks the function an exported function calls.
func (s *funcSlot) TracePayload(v *heap.Visitor) {
	if v.IsMajor() {
		s.a.walker(v, s).Function(s.fn) // noscript: a walk grows no memory
	}
}

// TracePayload traces the cached buffer on a WebAssembly.Memory payload.
func (d *memoryData) TracePayload(v *heap.Visitor) {
	if d != nil {
		v.VisitValue(d.buf.HeapValue())
	}
}

// TracePayload traces the exports object on a WebAssembly.Instance payload,
// and walks the instance.
func (d *instanceData) TracePayload(v *heap.Visitor) {
	if d.exports != 0 {
		v.VisitRef(heap.Ref(d.exports))
	}
	if v.IsMajor() {
		d.a.walker(v, d).Instance(d.inst) // noscript: a walk grows no memory
	}
}

// TracePayload traces the wrapped JS function on a WebAssembly.Suspending payload.
func (d *suspendingData) TracePayload(v *heap.Visitor) {
	if d != nil {
		v.VisitValue(d.fn.HeapValue())
	}
}

// TracePayload traces the runtime's WebAssembly namespace, prototypes, cached
// helper functions, and ESM instance map, and walks the calls that run and
// what the bridge holds.
func (inst *installation) TracePayload(v *heap.Visitor) {
	if inst == nil {
		return
	}
	v.VisitValue(inst.proxy.HeapValue())
	v.VisitValue(inst.objectProto.HeapValue())
	v.VisitValue(inst.objectAssign.HeapValue())
	a := inst.built
	if a == nil {
		return
	}
	visitObj := func(o vm.Object) {
		if o != 0 {
			v.VisitRef(heap.Ref(o))
		}
	}
	visitObj(a.ns)
	visitObj(a.moduleProto)
	visitObj(a.instanceProto)
	visitObj(a.memoryProto)
	visitObj(a.tableProto)
	visitObj(a.globalProto)
	visitObj(a.tagProto)
	visitObj(a.exceptionProto)
	visitObj(a.suspendingProto)
	visitObj(a.compileErrorProto)
	visitObj(a.linkErrorProto)
	visitObj(a.runtimeErrorProto)
	visitObj(a.suspendErrorProto)
	visitObj(a.jsTagObj)
	v.VisitValue(a.proxy.HeapValue())
	visitObj(a.objectProto)
	v.VisitValue(a.objectAssign.HeapValue())
	visitObj(a.opaque)
	v.VisitValue(a.streamFn.HeapValue())
	v.VisitValue(a.streamThen.HeapValue())
	for k, val := range a.esmInstances {
		visitObj(k)
		visitObj(val)
	}
	if v.IsMajor() {
		w := a.walker(v, inst)
		w.Calls(a.calls) // noscript: a walk grows no memory
		for _, r := range a.held {
			w.Ref(r) // noscript: as above
		}
	}
}
