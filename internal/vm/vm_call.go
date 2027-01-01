package vm

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
)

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
// What a built-in has the collector keep (heldrefs.go) is let go as it
// returns, so that one opens no scope of its own: they count on the scope
// here, which is opened for every one, whatever it holds.
func (r *Runtime) callNative(fd *funcData, this Value, args []Value) (Value, error) { // gcroot: args are its frame's (nativeFrame), or a leaf's, which does not collect (watchLeaf)
	if verifyWindows && r.below > belowOpen && (r.below >= belowCode || !fd.planned) {
		panic("vm: a built-in is entered under what was said of the host's code: " + fd.name.text())
	}
	sc := r.openHeld()
	v, err := fd.native(r, this, args)
	r.closeHeld(sc)
	return v, err
}

// nativeFrame pushes the frame a built-in runs in, so that stack traces
// include it; the caller pops it when the built-in returns.
func (r *Runtime) nativeFrame(o Object, fd *funcData, this Value, args []Value, newTarget Value) error {
	if r.frameDepth >= r.maxFrames {
		return r.throwRangeError("maximum call stack size exceeded")
	}
	if verifyShapes {
		verifyNoMarkerArgs(fd, this, args)
	}
	f := r.pushFrame()
	// The closure and new.target are written whatever was there: the frame
	// last at this depth was usually a compiled function's, with a closure,
	// so a test would only add a load and a branch to the store. The
	// handlers and open upvalues are almost always empty already, and are
	// reset only where they are not, as runFD does: a read is cheaper than a
	// pointer written.
	f.cl = nil
	f.native = fd.name.text()
	f.this = this
	f.newTarget = newTarget
	f.callee = o
	f.args = args
	if f.thisRef != nil {
		f.thisRef = nil
	}
	if f.withScopes != nil {
		f.withScopes = nil
	}
	f.evalVars = 0
	if len(f.handlers) != 0 {
		f.handlers = f.handlers[:0]
	}
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
	return nil
}

// pushNativeFrame is what callObject does for the built-in o up to running
// it: the call is counted, and its frame pushed. It is for running what a
// built-in of this realm does directly, as the built-in would.
func (r *Runtime) pushNativeFrame(o Object, this Value, args []Value, newTarget Value) error {
	if err := r.tick(); err != nil {
		return err
	}
	return r.nativeFrame(o, r.objFn(o), this, args, newTarget)
}

// callDirect is call for the engine's own calls of what is most often a
// compiled function: the interpreter's call instructions, f.call(...), a
// bound function's target, a getter or setter a property cache remembers,
// and the callbacks built-ins call once per element: sort's, forEach's,
// map's and the other array methods', the iterator helpers', Map's and Set's
// forEach, groupBy's, Array.from's and %TypedArray%.from's mapping,
// replace's function, JSON's replacer and reviver. What call would find out
// through callObject and callClosure, it asks in one place, in this order:
//
//   - a function regPlan has given its register code is called on it, by
//     regDirect;
//   - a Math function given numbers is applied here, without a frame;
//   - Function.prototype.call is made by callThrough;
//   - a compiled function of this realm that runs when called -- not a
//     generator, whose body waits for next(), not a class constructor,
//     which a call refuses, not bound -- is run directly: a pure body by
//     pureCall, and a leaf that reads or writes its this by leafCall,
//     without a frame where they can, and otherwise by runFD, after which
//     planCall decides about it;
//   - a built-in of this realm is called in a native frame.
//
// Anything else is called as call calls it.
//
// callRest, which the register interpreter's calls ask once they have made
// the first test themselves, repeats every case after it: a change to one
// is a change to both.
func (r *Runtime) callDirect(callee, this Value, args []Value) (Value, error) { // gcroot: a frame has them, and a leaf that failed has not collected (watchLeaf)
	if callee.IsObject() {
		o := callee.Object()
		fd := r.objFn(o)
		// A function regPlan has given its register code is called on
		// it, without what the rest asks of a call.
		if fd != nil && fd.regCall != nil && fd.closure.realm == r.Realm && fd.closure.reg != nil {
			if err := r.tick(); err != nil {
				return Undefined, err
			}
			return r.regDirect(o, fd, fd.regCall, this, args)
		}
		if r.interruptCounter == 1 && fd != nil && fd.native != nil {
			// The heap's request may stand (fillCalls), and what follows calls
			// some built-ins uncounted.
			if err := r.checkInterruptCall(o, this, args, Undefined); err != nil {
				return Undefined, err
			}
		}
		if fd != nil && fd.mathOp != 0 {
			// Math.floor(x) and its kind, given a number, and Math.max(a, b)
			// and Math.min(a, b), given two, cannot throw or call anything,
			// so no frame is made to show in a stack trace: the function is
			// applied here.
			if v, ok := r.mathCall(fd.mathOp, args); ok {
				return v, nil
			}
		}
		if o == r.callFn {
			return r.callThrough(o, this, args)
		}
		if fd != nil && fd.native == nil && !fd.bound &&
			fd.closure != nil && fd.closure.realm == r.Realm {
			if fn := fd.closure.fn; fn.DirectCall {
				if err := r.tick(); err != nil {
					return Undefined, err
				}
				// A body that only reads or writes a property of its this is
				// answered here where it can be, without a frame.
				if c := fd.closure.reg; c == nil {
				} else if leaf := c.rc.Leaf; leaf == bytecode.LeafPure {
					if pureFirst(fd, c.rc) {
						if v, ok := r.pureCall(o, fd, this, args); ok {
							return v, nil
						}
					}
				} else if leaf != bytecode.LeafNone && this.IsObject() {
					if v, ok := r.leafCall(fd.closure, this.Object(), args); ok {
						return v, nil
					}
				}
				newTarget := Undefined
				if fd.arrow {
					this, newTarget = r.arrowThis(o), fd.extra.newTarget()
				}
				v, err := r.runFD(fd.closure, this, args, newTarget, o, fd)
				if err == errNoSuper {
					err = r.throwError(errReference, "%s", errNoSuper.Error())
				}
				if !fd.planned {
					planCall(fd)
				}
				return v, err
			}
		}
		if fd != nil && fd.native != nil && !fd.bound && (fd.realm == nil || fd.realm == r.Realm) {
			// A built-in of this realm is called as callObject calls one,
			// without going through call and callObject to find out.
			if op := fd.elemOp; op >= elemNativeFirst {
				// A native leaf, its own function called without a frame
				// where its check passes (leafChecks).
				if r.meter == nil && leafChecks[op](r, this, args) {
					v, err := r.callNative(fd, this, args)
					if err == nil {
						return v, nil
					}
				}
			} else if op != 0 {
				// Array.prototype.push or pop on a dense array of its own,
				// which calls nothing and cannot throw: as Math's functions,
				// it is applied without a frame to show in a stack trace.
				if v, ok := r.pureElemOp(op, this, args, true); ok {
					return v, nil
				}
			}
			if r.interruptCounter--; r.interruptCounter <= 0 {
				if err := r.checkInterruptCall(o, this, args, Undefined); err != nil {
					return Undefined, err
				}
			}
			if err := r.nativeFrame(o, fd, this, args, Undefined); err != nil {
				return Undefined, err
			}
			v, err := r.callNative(fd, this, args)
			r.frameDepth--
			if r.meter != nil && err == nil {
				err = r.chargeResult(v)
			}
			return v, err
		}
	}
	return r.call(callee, this, args)
}

// callThrough is f.call(x, ...rest) from the interpreter's loop: what call
// does, done here -- its frame pushed, as the built-in would have it, and f
// called with x and the rest the way the loop calls a function, rather than
// through call's own and then call's call of f. A class uses it to run its
// parent's constructor on the object it is building.
func (r *Runtime) callThrough(call Object, f Value, args []Value) (Value, error) {
	this, rest := Undefined, args // gcroot: the frame has them
	if len(args) > 0 {
		this, rest = args[0], args[1:]
	}
	if err := r.pushNativeFrame(call, f, args, Undefined); err != nil {
		return Undefined, err
	}
	v, err := r.callDirect(f, this, rest)
	r.frameDepth--
	return v, err
}

// applyCall is target.apply(this, arguments) by the built-in apply, given
// the arguments themselves: target called with them as a call from the
// interpreter's loop is made, by callDirect, so that a function called this
// way is planned (planCall) like any other. A function of the script's is
// called without apply's frame, as nativeApply enters one: nothing shows
// that frame but the depth at which the call is refused, which is to be the
// same whichever of the two makes it. Another target has apply's frame, as
// the built-in would have it.
func (r *Runtime) applyCall(target, this Value, args []Value) (Value, error) {
	// What the frame records, and what holds the target and its this where
	// there is none: kept on the runtime's argument stack rather than
	// allocated.
	i := len(r.argStack)
	r.argStack = append(r.argStack, this, Undefined)
	var fd *funcData
	if target.IsObject() {
		fd = r.objFn(target.Object())
	}
	var v Value
	var err error
	if fd != nil && fd.closure != nil && !fd.bound {
		r.argStack[i+1] = target
		v, err = r.callDirect(target, this, args)
	} else if err = r.pushNativeFrame(r.applyFn, target, r.argStack[i:i+2:i+2], Undefined); err == nil {
		v, err = r.callDirect(target, this, args)
		r.frameDepth--
	}
	clear(r.argStack[i:])
	r.argStack = r.argStack[:i]
	return v, err
}

// callDenseArgs is apply's call of target with a dense array's elements,
// at most one interrupt interval of them, as its arguments: each indexed
// read counted toward the interrupt check together, through the check
// where it falls due within them -- where no debugger or meter can see the
// elements change at it; a debugger takes the ordinary argument list --
// and the call made by callSpreadArgs. Its instantiation, as
// callSharedArgs', lays it out apart from the hot code.
func callDenseArgs[_ any](r *Runtime, target, this Value, o Object, elems []Value) (Value, error) {
	n := len(elems)
	// Without a debugger or meter the poll cannot change the
	// elements. Count the remaining reads after it as tick does.
	if n > 0 && n >= r.interruptCounter {
		if r.debug != nil {
			args, err := r.argumentList(Obj(o)) // gcroot: the frame has them
			if err != nil {
				return Undefined, err
			}
			return r.call(target, this, args)
		}
		n -= max(r.interruptCounter, 1)
		if err := r.checkInterruptNow(); err != nil {
			return Undefined, err
		}
	}
	r.interruptCounter -= n
	return r.callSpreadArgs(target, this, o, elems)
}

// callSpreadArgs calls with a snapshot of the dense array's elements.
// Shared literal storage already is a snapshot: writing the array detaches
// it. A compiled callee binds its arguments into its own frame. A native
// callee can write its argument slice, so it must still receive a copy.
func (r *Runtime) callSpreadArgs(target, this Value, source Object, elems []Value) (Value, error) {
	if r.objFlags(source)&objSharedElems != 0 && target.IsObject() {
		o := target.Object()
		if fd := r.objFn(o); fd != nil && fd.closure != nil && !fd.bound && fd.native == nil {
			return callSharedArgs[struct{}](r, o, this, elems)
		}
	}
	return r.callCopiedArgs(target, this, elems)
}

// callCopiedArgs keeps a snapshot while the target runs. Nested calls reserve
// their own space above it, and a callee that keeps arguments copies them.
func (r *Runtime) callCopiedArgs(target, this Value, elems []Value) (Value, error) {
	// A large one-off spread need not enlarge the stack for later calls.
	if len(elems) > interruptCheckInterval {
		return r.call(target, this, slices.Clone(elems))
	}
	start := len(r.argStack)
	r.argStack = append(r.argStack, elems...)
	end := len(r.argStack)
	defer func() {
		clear(r.argStack[start:])
		r.argStack = r.argStack[:start]
	}()
	return r.call(target, this, r.argStack[start:end:end])
}

// callClosure calls a compiled function, in the realm it belongs to, for a caller that
// may hold a reference (Runtime.below).
//
//go:noinline
func (r *Runtime) callClosure(o Object, fd *funcData, this Value, args []Value, newTarget Value) (Value, error) {
	b := r.below
	r.below = belowHolds
	v, err := r.callClosureOpen(o, fd, this, args, newTarget)
	r.below = b
	return v, err
}

// callClosureOpen is callClosure for a caller that holds nothing.
func (r *Runtime) callClosureOpen(o Object, fd *funcData, this Value, args []Value, newTarget Value) (Value, error) { // gcroot: args are the frame's: regRunFD refuses before it has run any
	// An arrow ignores the this and new.target it was called with.
	if fd.arrow {
		this = r.arrowThis(o)
		newTarget = fd.extra.newTarget()
	}

	// A generator or async function does not run its body on call. A generator
	// returns an object whose next method drives it; an async function starts
	// immediately but returns a promise at its first await.
	if fn := fd.closure.fn; isGeneratorTemplate(fn) {
		// A generator builds its frames itself, so the receiver is coerced here
		// rather than by run: a sloppy-mode async function called with no
		// receiver sees the global object like any other.
		if fn.UsesThis && !this.IsObject() && !fn.Strict {
			if this.IsNullish() {
				this = r.globalThis
			} else {
				w, err := r.toObject(this)
				if err != nil {
					return Undefined, err
				}
				this = Obj(w)
			}
		}
		gen, err := r.newGenerator(fd.closure, this, args, o, fn.Async, newTarget)
		if err != nil {
			// A generator binds its parameters at the call, so a destructuring
			// error surfaces here rather than at the first next(). An async
			// function turns it into a rejection instead, which is what makes
			// an async function never throw synchronously.
			if fn.Async && !fn.Generator {
				p := r.newPromise()
				r.rejectPromise(p, r.thrownValue(err))
				return Obj(p), nil
			}
			return Undefined, err
		}
		g := r.genOf(gen)
		switch {
		case fn.Generator:
			// An async generator is still a generator: it returns an object
			// whose next method drives it, differing only in that the method
			// returns a promise.
			return Obj(gen), nil
		case fn.Async:
			g.level = true
			return r.runAsync(g), nil
		}
		return Obj(gen), nil
	}
	// A class constructor has to be constructed. Calling one would run its
	// body with no object to initialize -- and in a derived class with no
	// `this` at all, since super() is what binds it.
	if newTarget.IsUndefined() && isClassConstructorKind(fd.closure.fn.Kind) {
		return Undefined, r.throwTypeError(
			"class constructor %s cannot be invoked without \"new\"", fd.name.text())
	}
	if fd.closure.fn.Reg != nil {
		// Register mode's code, entered as its own (regRunFD).
		if v, err, ok := r.regRunFD(fd.closure, this, args, newTarget, o, fd); ok {
			return v, err
		}
	}
	return r.runFD(fd.closure, this, args, newTarget, o, fd)
}

// isClassConstructorKind reports whether a function is a class's constructor,
// which is the one kind that may only be constructed.
func isClassConstructorKind(k bytecode.FuncKind) bool {
	return k == bytecode.KindConstructor || k == bytecode.KindDerivedConstructor
}

// describe renders a value for an error message without risking a callback
// into user code, which toString would.
func (r *Runtime) describe(v Value) string {
	switch v.Kind() {
	case KindUndefined:
		return "undefined"
	case KindNull:
		return "null"
	case KindString:
		return "\"" + r.strGo(v.String()) + "\""
	case KindNumber:
		return jsnum.FormatFloat(v.Number())
	case KindBool:
		if v.BoolValue() {
			return "true"
		}
		return "false"
	}
	return v.Kind().String()
}

// run executes a compiled function, and the chain of tail calls it ends in.
//
// A frame that ends in a tail call is given up before the callee's frame is
// made, in this same call of run, so that a chain of them uses one frame and
// one level of the Go stack however long it is. A callee this cannot be done
// for -- a native function, a proxy, a generator -- is called the ordinary
// way, which ends the chain.
func (r *Runtime) run(cl *closure, this Value, args []Value, newTarget Value, callee Object) (Value, error) {
	var fd *funcData
	if callee != 0 {
		fd = r.objFn(callee)
	}
	if cl.fn.Reg != nil {
		if v, err, ok := r.regRunFDHolding(cl, this, args, newTarget, callee, fd); ok {
			return v, err
		}
	}
	return r.runFD(cl, this, args, newTarget, callee, fd)
}

// callSharedArgs calls o, a script function, with a literal's shared
// elements as its arguments, which binding them copies: through callDirect,
// which runs a leaf without a frame, below the frame limit and without a
// meter, and through callObject otherwise.
func callSharedArgs[_ any](r *Runtime, o Object, this Value, elems []Value) (Value, error) {
	if r.frameDepth < r.maxFrames && r.meter == nil {
		return r.callDirect(Obj(o), this, elems)
	}
	return r.callObject(o, this, elems, Undefined)
}
