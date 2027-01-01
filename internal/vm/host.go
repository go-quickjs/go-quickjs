package vm

import (
	"fmt"
	"sort"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The extension points a host builds on: modules whose exports come from Go,
// objects and promises made from Go, and the queue that carries the work
// between them.
//
// Everything here is deliberately small. What a host actually wants -- a
// console, a clock, a filesystem, an HTTP client -- is not the engine's
// business to define, and none of it is present unless the host puts it there.

// NativeExport is one export of a module the host supplies.
type NativeExport struct {
	Name  string
	Value Value
}

// DefineNativeModule registers a module whose exports come from the host rather
// than from source.
//
// The module is already evaluated: it has no body to run, so importing it can
// neither fail nor observe an order. It answers to the specifier it was
// registered under whatever a module loader would make of that name, which is
// what lets `import {readFile} from "fs"` reach the host's fs rather than a
// file called fs.
//
// Registering a name twice replaces what it exports, so that a host can install
// its modules in whatever order suits it.
func (r *Runtime) DefineNativeModule(specifier string, exports []NativeExport) *Module {
	m := r.newModule(specifier, nil)
	m.native = true
	m.state = ModuleEvaluated
	// The namespace lists its exports in sorted order, so the bindings are made
	// in that order too: what a host passes in has no order of its own worth
	// preserving, and this way two runtimes agree.
	sorted := make([]NativeExport, len(exports))
	copy(sorted, exports)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for _, e := range sorted {
		r.objSetOwnRaw(m.env, r.atoms.intern(e.Name), e.Value, propEnumerable)
		m.exports[e.Name] = e.Name
	}
	r.addModule(specifier, m)
	return m
}

// DefineSyntheticModule registers a module a host makes rather than compiles,
// under the name a module loader resolves to it: the names it exports, known
// now, and evaluate, which gives them their values when the module is
// evaluated, in its turn in the graph that imports it, as a body would run. An
// export evaluate gives no value is undefined.
//
// A name already taken keeps its module, which is returned: a loader asked
// for the same module by two importers defines it twice.
func (r *Runtime) DefineSyntheticModule(specifier string, names []string, evaluate func() ([]NativeExport, error)) *Module {
	if m, ok := r.modules[specifier]; ok {
		return m
	}
	m := r.newModule(specifier, nil)
	m.synthetic = evaluate
	for _, name := range names {
		if _, ok := m.exports[name]; ok {
			continue
		}
		r.objSetOwnRaw(m.env, r.atoms.intern(name), Undefined, propEnumerable)
		m.exports[name] = name
	}
	// It imports nothing, so there is nothing to link.
	m.state = ModuleLinked
	r.addModule(specifier, m)
	return m
}

// nativeModule returns a module the host registered under this exact name.
func (r *Runtime) nativeModule(specifier string) *Module {
	if m, ok := r.modules[specifier]; ok && m.native {
		return m
	}
	return nil
}

// NewPlainObject returns an ordinary empty object, for a host assembling a
// value to hand to script.
func (r *Runtime) NewPlainObject() Object { return r.newObj(r.proto.object, ClassObject) }

// NewArrayOf returns an array holding the given values.
func (r *Runtime) NewArrayOf(vals []Value) Object { return r.newArrayFrom(vals) }

// NewFunc returns a callable object wrapping a Go function.
func (r *Runtime) NewFunc(name string, length int, fn NativeFunc) Object {
	return r.newNativeFunc(name, length, fn)
}

// DefineProp installs a data property that a script may write, enumerate and
// delete, which is what a plain assignment would have made.
func (r *Runtime) DefineValue(o Object, name string, v Value) {
	r.objSetOwnRaw(o, r.atoms.intern(name), v, propDefault)
}

// DefineMethod installs a method the way a built-in one is installed: writable
// and configurable, but not enumerable.
func (r *Runtime) DefineMethod(o Object, name string, length int, fn NativeFunc) Object {
	return r.defMethod(o, name, length, fn)
}

// DefineGetter installs a read-only accessor, which is how a host exposes
// something it computes on demand.
func (r *Runtime) DefineGetter(o Object, name string, fn NativeFunc) {
	r.defGetter(o, name, fn)
}

// NewUint8ArrayOf returns a Uint8Array holding a copy of the given bytes.
//
// It is what a host hands back for the contents of a file or the body of a
// response: an array of numbers would be a hundred times the memory and
// nothing a script could pass to anything expecting bytes.
func (r *Runtime) NewUint8ArrayOf(b []byte) Value {
	storage := make([]byte, len(b))
	copy(storage, b)
	buf := r.newBufferOf(r.arrayBufferProto, &arrayBufferData{bytes: storage})
	return Obj(r.newViewOf(r.typedArrayProtoFor(elemUint8), &typedArrayData{buffer: buf, kind: elemUint8, fixedLength: len(b)}))
}

// NewArrayBufferOf returns an ArrayBuffer over b itself, not a copy. external
// marks memory the host keeps using, which the buffer is never transferred to
// another agent with -- that would share it with another goroutine -- and
// immutable makes the buffer immutable: read, and never written, detached or
// transferred.
func (r *Runtime) NewArrayBufferOf(b []byte, external, immutable bool) Value {
	return Obj(r.newBufferOf(r.arrayBufferProto, &arrayBufferData{bytes: b, external: external, immutable: immutable}))
}

// NewTypedArrayOf returns a typed array of the kind named -- "Float64Array"
// -- over the whole of an ArrayBuffer, whose length is a whole number of the
// kind's elements.
func (r *Runtime) NewTypedArrayOf(kind string, buffer Value) (Value, error) {
	k := -1
	for i, info := range elemInfos {
		if info.name == kind {
			k = i
		}
	}
	if k < 0 {
		return Undefined, fmt.Errorf("no typed array is called %s", kind)
	}
	var b *arrayBufferData
	if buffer.IsObject() && r.objClass(buffer.Object()) == ClassArrayBuffer {
		b, _ = r.objData(buffer.Object()).(*arrayBufferData)
	}
	if b == nil || b.detached {
		return Undefined, fmt.Errorf("a %s is made over an ArrayBuffer", kind)
	}
	size := elemInfos[k].size
	if len(b.bytes)%size != 0 {
		return Undefined, fmt.Errorf("a %s over %d bytes would end part-way through an element", kind, len(b.bytes))
	}
	return Obj(r.newViewOf(r.typedArrayProtoFor(elemType(k)), &typedArrayData{buffer: buffer.Object(), kind: elemType(k), fixedLength: len(b.bytes) / size})), nil
}

// Bytes returns the bytes behind a typed array, a DataView or an ArrayBuffer,
// and whether the value was one of those.
//
// The bytes are the ones the object is looking at, not a copy: a host writing
// through them writes what the script sees, which is what makes it possible to
// fill a buffer a script supplied. The bytes of an immutable buffer, which a
// script is promised never change, must not be written, and those of a
// resizable one are only its bytes until the script next resizes it.
func (r *Runtime) Bytes(v Value) ([]byte, bool) {
	if !v.IsObject() {
		return nil, false
	}
	o := v.Object()
	switch data := r.objData(o).(type) {
	case *arrayBufferData:
		if data.detached {
			return nil, false
		}
		return data.bytes, true
	case *typedArrayData:
		storage := data.storage()
		if storage == nil || data.outOfBounds() {
			return nil, false
		}
		start := data.byteOffset
		end := start + data.count()*data.info().size
		if start > len(storage.bytes) || end > len(storage.bytes) {
			return nil, false
		}
		return storage.bytes[start:end], true
	case *dataViewData:
		if data.outOfBounds() {
			return nil, false
		}
		return data.storage().bytes[data.byteOffset:][:data.viewByteLength()], true
	}
	return nil, false
}

// ImmutableBytes is whether the bytes Bytes returns of v are an immutable
// buffer's, which a host must not write.
func (r *Runtime) ImmutableBytes(v Value) bool {
	if !v.IsObject() {
		return false
	}
	switch data := r.objData(v.Object()).(type) {
	case *arrayBufferData:
		return data.immutable
	case *typedArrayData:
		storage := data.storage()
		return storage != nil && storage.immutable
	case *dataViewData:
		storage := data.storage()
		return storage != nil && storage.immutable
	}
	return false
}

// HostPromise is a promise the host settles.
//
// Resolve and Reject queue the reactions rather than running them, exactly as
// settling a promise from script does; the host runs them by draining the job
// queue. Settling one twice does nothing, as it does in script.
type HostPromise struct {
	rt          *Runtime
	promise     Object
	resolve     Object
	reject      Object
	promiseRoot *heap.RootCell
	resolveRoot *heap.RootCell
	rejectRoot  *heap.RootCell
	used        bool
}

// NewHostPromise returns a pending promise and the means to settle it.
func (r *Runtime) NewHostPromise() *HostPromise {
	p := r.newPromise()
	resolve, reject := r.resolvingFunctions(p)
	return &HostPromise{
		rt:          r,
		promise:     p,
		resolve:     resolve,
		reject:      reject,
		promiseRoot: r.NewHostRoot(Obj(p)),
		resolveRoot: r.NewHostRoot(Obj(resolve)),
		rejectRoot:  r.NewHostRoot(Obj(reject)),
	}
}

// settled lets go of the functions, which do nothing more. The promise is
// the host's as long as it has h, which may hand it to script only now; its
// root goes with h.
func (h *HostPromise) settled() {
	if h.resolveRoot != nil {
		h.rt.ReleaseHostRoot(h.resolveRoot)
		h.resolveRoot = nil
	}
	if h.rejectRoot != nil {
		h.rt.ReleaseHostRoot(h.rejectRoot)
		h.rejectRoot = nil
	}
	h.resolve = 0
	h.reject = 0
}

// Value is the promise itself, which is what a host hands back to script.
func (h *HostPromise) Value() Value { return Obj(h.promise) }

// Resolve settles the promise with a value. A thenable is adopted, so
// resolving with another promise makes this one follow it.
func (h *HostPromise) Resolve(v Value) {
	if h.used {
		return
	}
	h.used = true
	defer h.rt.hostLeave(h.rt.hostEnter())
	defer h.settled()
	_, _ = h.rt.callObject(h.resolve, Undefined, []Value{v}, Undefined)
}

// Reject settles the promise with a reason.
func (h *HostPromise) Reject(v Value) {
	if h.used {
		return
	}
	h.used = true
	defer h.rt.hostLeave(h.rt.hostEnter())
	defer h.settled()
	_, _ = h.rt.callObject(h.reject, Undefined, []Value{v}, Undefined)
}

// RejectError rejects with an Error carrying the message of a Go error, which
// is what a host operation that failed usually has to offer.
func (h *HostPromise) RejectError(err error) {
	if h.used {
		return
	}
	h.Reject(h.rt.NewError("Error", err.Error()))
}

// AsyncContext is the async context: the value a job carries from where it
// was queued to where it runs.
func (r *Runtime) AsyncContext() Value { return r.asyncCtx }

// SetAsyncContext makes v the async context, and returns the one before.
func (r *Runtime) SetAsyncContext(v Value) Value {
	prev := r.asyncCtx
	r.asyncCtx = v
	return prev
}

// EnqueueJob adds a microtask, which runs when the queue is next drained.
func (r *Runtime) EnqueueJob(fn func()) { r.enqueueJob(fn) }

// EnqueueHostCode is EnqueueJob for a function that is the host's own code, and nothing
// of the engine's that runs script or the host's code in its turn (Runtime.below).
func (r *Runtime) EnqueueHostCode(fn func()) {
	j := r.newJob()
	j.run, j.realm, j.ctx, j.kind = fn, r.Realm, r.asyncCtx, jobHostCode
}

// NewHostIterator is an iterator over a host's sequence, as for-of, spread
// and the iterator helpers use one: it inherits from %IteratorPrototype%,
// and its next and return are the methods of a prototype the realm makes
// the first time one is asked for. next gives the sequence's next value, or
// false at its end, or an error, which the call to next throws; stop ends
// the sequence early. Once it has ended, at its end, by an error or by
// return, stop has been called and next answers done.
func (r *Runtime) NewHostIterator(next func() (Value, bool, error), stop func()) Value {
	o := r.newObjExt(r.hostIterProto(), ClassObject, objExtensible)
	r.objSetData(o, &hostIter{next: next, stop: stop})
	return Obj(o)
}

// hostIter is a host iterator's sequence and whether it has ended.
type hostIter struct {
	next func() (Value, bool, error)
	stop func()
	// running is set while next runs, which a call of next or return from
	// inside the sequence is refused for, as a generator refuses one.
	running, done bool
}

// end ends the sequence, once.
func (h *hostIter) end() {
	if !h.done {
		h.done = true
		h.stop()
	}
}

// hostIterProto is the realm's prototype of host iterators, made when one
// is first asked for.
func (r *Runtime) hostIterProto() Object {
	if p := r.proto.hostIter; p != 0 {
		return p
	}
	p := r.newObj(r.proto.iterator, ClassObject)
	of := func(rt *Runtime, this Value, name string) (*hostIter, error) {
		if this.IsObject() {
			if h, ok := rt.objData(this.Object()).(*hostIter); ok {
				if h.running {
					return nil, rt.throwTypeError("the iterator is already running")
				}
				return h, nil
			}
		}
		return nil, rt.throwTypeError("%s called on an incompatible receiver", name)
	}
	r.defMethod(p, "next", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		h, err := of(rt, this, "next")
		if err != nil {
			return Undefined, err
		}
		if h.done {
			return Obj(rt.iterResult(Undefined, true)), nil
		}
		h.running = true
		v, ok, err := h.next()
		h.running = false
		if err != nil || !ok {
			defer rt.closeHeld(rt.openHeld())
			rt.holdThrown(err)
			h.end()
			if err != nil {
				return Undefined, err
			}
			return Obj(rt.iterResult(Undefined, true)), nil
		}
		return Obj(rt.iterResult(v, false)), nil
	})
	r.defMethod(p, "return", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		h, err := of(rt, this, "return")
		if err != nil {
			return Undefined, err
		}
		h.end()
		return Obj(rt.iterResult(arg(args, 0), true)), nil
	})
	r.proto.hostIter = p
	return p
}

// PromiseResult is a promise's state: whether v is a promise of this
// runtime's, whether it has settled, and if so with what and whether it was
// rejected. The caller is taking the promise's result, as a then does, so a
// rejection -- now, or later for one still pending -- counts as handled.
func (r *Runtime) PromiseResult(v Value) (result Value, settled, rejected, ok bool) {
	if !v.IsObject() || r.objClass(v.Object()) != ClassPromise {
		return Undefined, false, false, false
	}
	p, ok := r.objData(v.Object()).(*promiseData)
	if !ok {
		return Undefined, false, false, false
	}
	p.handled = true
	switch p.state {
	case promiseFulfilled:
		return p.value, true, false, true
	case promiseRejected:
		return p.value, true, true, true
	}
	return Undefined, false, false, true
}
