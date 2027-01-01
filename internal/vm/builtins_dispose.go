package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// Explicit resource management: DisposableStack, AsyncDisposableStack, and
// the disposal they share with using declarations.
//
// A dispose capability is a stack of resources, each a value with the method
// that disposes of it. Disposing runs them last-first. An error from one does
// not stop the rest: it becomes the completion, and an error already in flight
// is kept as what it suppressed, so that nothing thrown is ever lost.
//
// The asynchronous kind awaits what each async disposer returns before going
// on to the next, which native code does by chaining promises: the rest of the
// walk runs from the handler that the awaited promise settles.

// disposableResource is one resource on a capability's stack.
type disposableResource struct {
	value Value
	// method disposes of it. It is undefined only for an `await using` of
	// null or undefined, which disposes of nothing but still awaits once.
	method Value
	async  bool
}

// disposeCapability is a stack of resources waiting to be disposed of.
type disposeCapability struct {
	stack []disposableResource
	seen  seenCount // of stack, by the last collection
}

// take is the stack, which is c's no longer.
func (c *disposeCapability) take() []disposableResource {
	stack := c.stack
	c.stack, c.seen = nil, 0
	return stack
}

func (c *disposeCapability) trace(v *heap.Visitor) {
	for _, res := range c.stack[c.seen.from(v, len(c.stack)):] {
		v.VisitValue(res.value.HeapValue())
		v.VisitValue(res.method.HeapValue())
	}
}

// disposableStackData is a DisposableStack's or an AsyncDisposableStack's
// state.
type disposableStackData struct {
	owner    Object
	async    bool
	disposed bool
	cap      *disposeCapability
}

// addDisposableResource puts a value on the stack, finding its dispose method.
//
// A sync null or undefined is nothing to dispose of and is left off; an async
// one is kept, with no method, for the await it still owes.
func (r *Runtime) addDisposableResource(c *disposeCapability, v Value, async bool) error {
	if v.IsNullish() {
		if !async {
			return nil
		}
		c.stack = append(c.stack, disposableResource{value: Undefined, method: Undefined, async: true})
		return nil
	}
	if !v.IsObject() {
		return r.throwTypeError("%s is not an object and cannot be disposed of", r.describe(v))
	}
	method, err := r.getDisposeMethod(v, async)
	if err != nil {
		return err
	}
	if method.IsUndefined() {
		if async {
			return r.throwTypeError("the value has neither a Symbol.asyncDispose nor a Symbol.dispose method")
		}
		return r.throwTypeError("the value has no Symbol.dispose method")
	}
	c.stack = append(c.stack, disposableResource{value: v, method: method, async: async})
	return nil
}

// addDisposeCallback puts a callback on the stack, to be called with no
// receiver and no arguments.
func (r *Runtime) addDisposeCallback(c *disposeCapability, fn Value, async bool) {
	c.stack = append(c.stack, disposableResource{value: Undefined, method: fn, async: async})
}

// getDisposeMethod is GetDisposeMethod: Symbol.asyncDispose for an async
// resource, falling back to Symbol.dispose -- wrapped so that it returns a
// promise, and so that what it throws rejects that promise rather than
// escaping -- and Symbol.dispose for a sync one.
func (r *Runtime) getDisposeMethod(v Value, async bool) (Value, error) {
	if async {
		m, err := r.getMethod(v, r.atoms.internSymbol(r.wellKnown.asyncDispose))
		if err != nil || !m.IsUndefined() {
			return m, err
		}
		m, err = r.getMethod(v, r.disposeAtom)
		if err != nil || m.IsUndefined() {
			return m, err
		}
		return Obj(r.newNativeFuncWith("", 0, asyncDisposeFromSyncFn, m)), nil
	}
	return r.getMethod(v, r.disposeAtom)
}

func asyncDisposeFromSyncFn(rt *Runtime, this Value, _ []Value) (Value, error) {
	sync := rt.objFn(rt.currentCallee()).capture(0)
	p := rt.newPromise()
	if _, err := rt.callScriptMethod(sync, this, nil); err != nil {
		if _, ok := err.(*Thrown); !ok {
			return Undefined, err
		}
		rt.rejectPromise(p, rt.thrownValue(err))
	} else {
		rt.resolvePromise(p, Undefined)
	}
	return Obj(p), nil
}

func disposeAdoptSyncFn(rt *Runtime, _ Value, _ []Value) (Value, error) {
	fd := rt.objFn(rt.currentCallee())
	_, err := rt.call(fd.capture(0), Undefined, []Value{fd.capture(1)})
	return Undefined, err
}

func disposeAdoptAsyncFn(rt *Runtime, _ Value, _ []Value) (Value, error) {
	fd := rt.objFn(rt.currentCallee())
	return rt.call(fd.capture(0), Undefined, []Value{fd.capture(1)})
}

// getMethod is GetMethod: a property, whose key is a symbol's, that must be
// callable if it is there.
func (r *Runtime) getMethod(v Value, key Atom) (Value, error) {
	m, err := r.getValueProp(v, key)
	if err != nil {
		return Undefined, err
	}
	if m.IsNullish() {
		return Undefined, nil
	}
	if !r.isCallable(m) {
		return Undefined, r.throwTypeError("%s is not a function", r.symbolDesc(r.atoms.symbol(key)))
	}
	return m, nil
}

// suppress folds a new error into the completion so far: the first error is
// the completion, and each later one becomes a SuppressedError holding it.
// An error that is not a JavaScript exception -- the host cancelling -- is
// never folded; it ends the disposal.
func (r *Runtime) suppress(completion, err error) error {
	if _, ok := err.(*Thrown); !ok {
		return err
	}
	if completion == nil {
		return err
	}
	if _, ok := completion.(*Thrown); !ok {
		return completion
	}
	e := r.newError(errSuppressed, "An error was suppressed during disposal")
	r.objSetOwnRaw(e, r.atoms.intern("error"), r.thrownValue(err), propWritable|propConfigurable)
	r.objSetOwnRaw(e, r.atoms.intern("suppressed"), r.thrownValue(completion), propWritable|propConfigurable)
	return r.throw(Obj(e))
}

// disposeResources disposes of a stack whose resources are all sync, and
// returns the completion as it stands at the end: the one it was given, or
// what the disposers threw.
//
// The resources stay in the capability until the last disposer has run: its
// owner, a using scope in its frame's register or the DisposableStack that is
// a built-in's this, has the collector read them there. No script sees them,
// the stack having been said to be disposed of.
func (r *Runtime) disposeResources(c *disposeCapability, completion error) error {
	if completion != nil {
		return r.disposeThrowing(c, len(c.stack), completion)
	}
	for i := len(c.stack) - 1; i >= 0; i-- {
		res := &c.stack[i]
		if _, err := r.callScriptMethod(res.method, res.value, nil); err != nil {
			if _, ok := err.(*Thrown); !ok {
				c.take()
				return err
			}
			return r.disposeThrowing(c, i, err)
		}
	}
	c.take()
	return nil
}

// disposeThrowing is disposeResources of the first n resources, with a
// completion, which nothing but Go's memory has.
func (r *Runtime) disposeThrowing(c *disposeCapability, n int, completion error) error {
	d := &heldCompletion{completion}
	sc := r.openHeld()
	r.hold(d)
	for i := n - 1; i >= 0; i-- {
		res := &c.stack[i]
		if _, err := r.callScriptMethod(res.method, res.value, nil); err != nil {
			d.err = r.suppress(d.err, err)
			if _, ok := err.(*Thrown); !ok {
				break
			}
		}
	}
	// As callNative's, with no defer: a panic drops what is held with the
	// entry it ends.
	r.closeHeld(sc)
	c.take()
	return d.err
}

// heldCompletion is a completion that disposers still to run may add to.
type heldCompletion struct{ err error }

func (d *heldCompletion) traceHeld(v *heap.Visitor) { visitThrown(v, d.err) }

// disposeResourcesAsync disposes of a stack that may hold async resources,
// awaiting each as the specification does, and calls finish with the
// completion once it is done.
//
// The awaits are real ones, so that everything else waiting its turn gets it
// in the order the specification gives: an async disposer's result is
// awaited, a sync one that follows an `await using` of nothing is preceded by
// an await, and a stack whose only async entries disposed of nothing still
// awaits once at the end.
type disposeAsyncState struct {
	stack      []disposableResource
	seen       seenCount // of stack, by the last collection
	idx        int
	completion error
	needsAwait bool
	hasAwaited bool
	finalAwait bool
	promise    Object
	hostErr    error
	syncPhase  bool
}

func (st *disposeAsyncState) settle(r *Runtime) {
	switch st.completion.(type) {
	case nil:
		r.resolvePromise(st.promise, Undefined)
	case *Thrown:
		r.rejectPromise(st.promise, r.thrownValue(st.completion))
	default:
		if st.syncPhase {
			st.hostErr = st.completion
		} else {
			r.rejectPromise(st.promise, r.thrownValue(st.completion))
		}
	}
}

func (st *disposeAsyncState) step(r *Runtime) {
	for ; st.idx >= 0; st.idx-- {
		res := st.stack[st.idx]
		if !res.async && st.needsAwait && !st.hasAwaited {
			st.needsAwait = false
			st.syncPhase = false
			r.awaitThenState(Undefined, st)
			return
		}
		if res.method.IsUndefined() {
			st.needsAwait = true
			continue
		}
		v, err := r.callScriptMethod(res.method, res.value, nil)
		if err != nil {
			st.completion = r.suppress(st.completion, err)
			if _, ok := err.(*Thrown); !ok {
				st.settle(r)
				return
			}
			continue
		}
		if res.async {
			st.hasAwaited = true
			st.idx--
			st.syncPhase = false
			r.awaitThenState(v, st)
			return
		}
	}
	if st.needsAwait && !st.hasAwaited {
		st.finalAwait = true
		st.syncPhase = false
		r.awaitThenState(Undefined, st)
		return
	}
	st.settle(r)
}

func (st *disposeAsyncState) onFulfilled(rt *Runtime, _ Value) {
	if st.finalAwait {
		st.settle(rt)
		return
	}
	st.step(rt)
}

func (st *disposeAsyncState) onRejected(rt *Runtime, reason Value) {
	if st.finalAwait {
		st.settle(rt)
		return
	}
	if st.hasAwaited {
		st.completion = rt.suppress(st.completion, rt.throw(reason))
	}
	st.step(rt)
}

func (r *Runtime) disposeResourcesAsync(c *disposeCapability, p Object) error {
	stack := c.take()
	st := &disposeAsyncState{
		stack:     stack,
		idx:       len(stack) - 1,
		promise:   p,
		syncPhase: true,
	}
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.holdPayload(st)
	st.step(r)
	return st.hostErr
}

func (r *Runtime) initDisposeBuiltins() {
	r.initDisposableStack(false)
	r.initDisposableStack(true)

	// Iterator.prototype[Symbol.dispose] closes the iterator, so that
	// `using it = ...` does what a loop left early does.
	r.defSymbolMethod(r.proto.iterator, r.wellKnown.dispose, "[Symbol.dispose]", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			ret, err := rt.getValueProp(this, atomReturn)
			if err != nil {
				return Undefined, err
			}
			if ret.IsNullish() {
				return Undefined, nil
			}
			if !rt.isCallable(ret) {
				return Undefined, rt.throwTypeError("the iterator's return is not a function")
			}
			_, err = rt.call(ret, this, nil)
			return Undefined, err
		})

	// %AsyncIteratorPrototype%[Symbol.asyncDispose] does the same for an async
	// iterator, and answers with a promise that settles once return has.
	r.defSymbolMethod(r.proto.asyncIterator, r.wellKnown.asyncDispose, "[Symbol.asyncDispose]", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			p := rt.newPromise()
			fail := func(err error) (Value, error) {
				if _, ok := err.(*Thrown); !ok {
					return Undefined, err
				}
				rt.rejectPromise(p, rt.thrownValue(err))
				return Obj(p), nil
			}
			ret, err := rt.getValueProp(this, atomReturn)
			if err != nil {
				return fail(err)
			}
			if ret.IsNullish() {
				rt.resolvePromise(p, Undefined)
				return Obj(p), nil
			}
			if !rt.isCallable(ret) {
				return fail(rt.throwTypeError("the iterator's return is not a function"))
			}
			res, err := rt.call(ret, this, nil)
			if err != nil {
				return fail(err)
			}
			wrapped, err := rt.promiseResolveWith(Obj(rt.promiseCtor), res)
			if err != nil {
				return fail(err)
			}
			// What return resolves to is not the answer: the promise settles
			// with undefined.
			unwrap := rt.newNativeFunc("", 1, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				return Undefined, nil
			})
			rt.promiseThenInto(wrapped.Object(), Obj(unwrap), Undefined, p)
			return Obj(p), nil
		})
}

// initDisposableStack defines DisposableStack, or with async
// AsyncDisposableStack.
func (r *Runtime) initDisposableStack(async bool) {
	name, disposeName, hint := "DisposableStack", "dispose", r.wellKnown.dispose
	if async {
		name, disposeName, hint = "AsyncDisposableStack", "disposeAsync", r.wellKnown.asyncDispose
	}
	proto := r.newObj(r.proto.object, ClassObject)
	var ctor Object
	ctor = r.newCtorWith(name, 0, proto, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if err := rt.requireNew(name); err != nil {
			return Undefined, err
		}
		p, err := rt.protoFromNewTargetErr(rt.objFn(rt.currentCallee()).capture(0).Object())
		if err != nil {
			return Undefined, err
		}
		o := rt.newObjExt(p, ClassObject, objExtensible)
		rt.objSetData(o, &disposableStackData{async: async, cap: &disposeCapability{}})
		return Obj(o), nil
	}, Obj(proto))

	stackOf := func(rt *Runtime, this Value, method string) (*disposableStackData, error) {
		if this.IsObject() {
			if d, ok := rt.objData(this.Object()).(*disposableStackData); ok && d.async == async {
				return d, nil
			}
		}
		return nil, rt.throwTypeError("%s.prototype.%s called on an incompatible receiver", name, method)
	}
	// The methods that add to a stack refuse one that has been disposed of,
	// since nothing would ever dispose of what they added.
	liveStackOf := func(rt *Runtime, this Value, method string) (*disposableStackData, error) {
		d, err := stackOf(rt, this, method)
		if err != nil {
			return nil, err
		}
		if d.disposed {
			return nil, rt.throwError(errReference, "the %s has already been disposed of", name)
		}
		return d, nil
	}

	r.defGetter(proto, "disposed", func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := stackOf(rt, this, "disposed")
		if err != nil {
			return Undefined, err
		}
		return Bool(d.disposed), nil
	})

	var dispose Object
	if async {
		dispose = r.defMethod(proto, disposeName, 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
			// Everything, a receiver of the wrong kind included, is answered
			// through the promise.
			p := rt.newPromise()
			d, err := stackOf(rt, this, disposeName)
			if err != nil {
				rt.rejectPromise(p, rt.thrownValue(err))
				return Obj(p), nil
			}
			if d.disposed {
				rt.resolvePromise(p, Undefined)
				return Obj(p), nil
			}
			d.disposed = true
			if hostErr := rt.disposeResourcesAsync(d.cap, p); hostErr != nil {
				return Undefined, hostErr
			}
			return Obj(p), nil
		})
	} else {
		dispose = r.defMethod(proto, disposeName, 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
			d, err := stackOf(rt, this, disposeName)
			if err != nil {
				return Undefined, err
			}
			if d.disposed {
				return Undefined, nil
			}
			d.disposed = true
			return Undefined, rt.disposeResources(d.cap, nil)
		})
	}
	// Symbol.dispose, or Symbol.asyncDispose, is the same function object.
	r.objSetOwnRaw(proto, r.atoms.internSymbol(hint), Obj(dispose), propWritable|propConfigurable)

	r.defMethod(proto, "use", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := liveStackOf(rt, this, "use")
		if err != nil {
			return Undefined, err
		}
		v := arg(args, 0)
		err = rt.addDisposableResource(d.cap, v, async)
		if d.owner != 0 {
			rt.heap.ObjectBarrier(heap.Ref(d.owner))
		}
		if err != nil {
			return Undefined, err
		}
		return v, nil
	})

	r.defMethod(proto, "adopt", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := liveStackOf(rt, this, "adopt")
		if err != nil {
			return Undefined, err
		}
		v, onDispose := arg(args, 0), arg(args, 1)
		if !rt.isCallable(onDispose) {
			return Undefined, rt.throwTypeError("%s.prototype.adopt requires a function", name)
		}
		// The callback is handed the value, and for a sync stack what it
		// returns is not kept.
		adoptFn := disposeAdoptSyncFn
		if async {
			adoptFn = disposeAdoptAsyncFn
		}
		fn := rt.newNativeFuncWith("", 0, adoptFn, onDispose, v)
		rt.addDisposeCallback(d.cap, Obj(fn), async)
		if d.owner != 0 {
			rt.heap.ObjectBarrier(heap.Ref(d.owner))
		}
		return v, nil
	})

	r.defMethod(proto, "defer", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := liveStackOf(rt, this, "defer")
		if err != nil {
			return Undefined, err
		}
		onDispose := arg(args, 0)
		if !rt.isCallable(onDispose) {
			return Undefined, rt.throwTypeError("%s.prototype.defer requires a function", name)
		}
		rt.addDisposeCallback(d.cap, onDispose, async)
		if d.owner != 0 {
			rt.heap.ObjectBarrier(heap.Ref(d.owner))
		}
		return Undefined, nil
	})

	// move hands everything on the stack to a new one, which is always of
	// the intrinsic kind, and leaves this one disposed of with nothing on it.
	r.defMethodWith(proto, "move", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := liveStackOf(rt, this, "move")
		if err != nil {
			return Undefined, err
		}
		o := rt.newObjExt(rt.objFn(rt.currentCallee()).capture(0).Object(), ClassObject, objExtensible)
		rt.objSetData(o, &disposableStackData{async: async, cap: d.cap})
		d.cap = &disposeCapability{}
		d.disposed = true
		return Obj(o), nil
	}, Obj(proto))

	r.defToStringTag(proto, name)
	_ = ctor
}
