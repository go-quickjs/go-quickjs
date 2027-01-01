package vm

// Calls and frames: what a call from the interpreter's loop or from a
// built-in goes through to run a function, and the frames it makes.
// Kept with the rest of the hot path; see the package comment.

// call invokes a callable value.
func (r *Runtime) call(fn Value, this Value, args []Value) (Value, error) {
	if !fn.IsObject() {
		return Undefined, r.throwTypeError("%s is not a function", r.describe(fn))
	}
	return r.callObject(fn.Object(), this, args, Undefined)
}

// callObject invokes a function object, dispatching to a native
// implementation, a bound function or compiled bytecode.
func (r *Runtime) callObject(o Object, this Value, args []Value, newTarget Value) (Value, error) {
	// Calls are counted as well as instructions, because a program can run for
	// a long time without either finishing a frame's instruction budget or
	// leaving one loop: deep recursion, or a loop whose every iteration calls
	// something expensive. Both pass through here, and the count is nothing
	// beside the cost of the call it is attached to.
	if r.interruptCounter--; r.interruptCounter <= 0 {
		if err := r.checkInterruptCall(o, this, args, newTarget); err != nil {
			return Undefined, err
		}
	}
	if p := r.proxyOf(o); p != nil {
		if !newTarget.IsUndefined() {
			return r.proxyConstruct(p, args, newTarget)
		}
		return r.proxyCall(p, this, args)
	}
	fd := r.objFn(o)
	if fd == nil {
		return Undefined, r.throwTypeError("value is not a function")
	}

	// A bound function prepends its stored arguments and replaces `this`,
	// except under `new`, where the original `this` is discarded anyway.
	if fd.bound {
		if newTarget.IsUndefined() {
			return r.callBound(fd, args)
		}
		// On the argument stack, as callBound's are.
		i, merged := len(r.argStack), args // gcroot: the caller has args, and the argument stack the rest
		if len(fd.extra.rare.boundArgs) > 0 {
			r.argStack = append(append(r.argStack, fd.extra.rare.boundArgs...), args...)
			merged = r.argStack[i:len(r.argStack):len(r.argStack)]
		}
		boundThis := fd.extra.rare.boundThis
		if !newTarget.IsUndefined() {
			boundThis = this
		}
		// Each bound function in a chain is a level of Go recursion with no
		// frame of its own, so it is counted, or a long enough chain would
		// take the call past the Go stack.
		if err := r.nest(); err != nil {
			r.argStack = r.argStack[:i]
			return Undefined, err
		}
		v, err := r.callObject(fd.extra.rare.boundTarget, boundThis, merged, newTarget)
		clear(r.argStack[i:])
		r.argStack = r.argStack[:i]
		r.unnest()
		return v, err
	}

	if fd.native != nil {
		if err := r.nativeFrame(o, fd, this, args, newTarget); err != nil {
			return Undefined, err
		}
		// A built-in runs in its own realm, whoever calls it.
		var v Value
		var err error
		if re := fd.realm; re != nil && re != r.Realm {
			prev := r.pushRealm(re)
			v, err = r.callNative(fd, this, args)
			r.popRealm(prev)
		} else {
			v, err = r.callNative(fd, this, args)
		}
		r.frameDepth--
		if r.meter != nil && err == nil {
			err = r.chargeResult(v)
		}
		return v, err
	}

	if fd.closure == nil {
		return Undefined, r.throwTypeError("function has no implementation")
	}
	// So does a compiled function.
	var v Value
	var err error
	if re := fd.closure.realm; re != r.Realm {
		prev := r.pushRealm(re)
		v, err = r.callClosure(o, fd, this, args, newTarget)
		r.popRealm(prev)
	} else {
		v, err = r.callClosure(o, fd, this, args, newTarget)
	}
	if err == errNoSuper {
		err = r.throwError(errReference, "%s", errNoSuper.Error())
	}
	return v, err
}

// callNative runs the built-in fd, and is the one place that does
// (TestBuiltinsRunInOnePlace): whoever calls one -- the interpreter, native
// code's calls of Go, another built-in -- has the same said of the
// collector. A built-in holds references in variables of Go, which a
// collection finds in the goroutine's stack; where it cannot read that, none is
// made until the built-in is back (mayCollect). this and args are its frame's,
// which the collector reads (nativeFrame), or it is a leaf that runs no script.
// What a built-in has the collector keep (heldrefs.go) is in a scope of its
// own: there is none here.
func (r *Runtime) callNative(fd *funcData, this Value, args []Value) (Value, error) { // gcroot: args are its frame's (nativeFrame), or a leaf's, which does not collect (watchLeaf)
	if verifyWindows && r.below > belowOpen && (r.below >= belowCode || !fd.planned) {
		panic("vm: a built-in is entered under what was said of the host's code: " + fd.name.text())
	}
	return fd.native(r, this, args)
}
