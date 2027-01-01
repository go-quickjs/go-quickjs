package vm

import "math"

// A callback a built-in calls many times over, kept ready from one call to
// the next (docs/register-interpreter.md, "Frames and calls").

// regCallback is a function of register code a built-in calls many times
// over -- the callback of forEach, some or a sort's comparator -- its
// window reserved at the stack's top and, natively, its code entry's state
// and context kept from one call to the next (regCallbackOf): each call
// writes the window's registers and the frame record and runs the code,
// rather than going through callDirect, regDirect and regEnterW and making
// a code entry anew. A leaf is run so too, with a frame -- one entered
// natively is cheaper than Go's frameless evaluator (pureCallAt) -- but a
// short straight body of numbers and upvalues (regLeafCode), whose register
// code regLeafRun runs in the window faster still: acc + x, a - b. The
// frame record is pushed for the call alone, so that what Go runs between
// two calls -- a comparator's result converted to a number -- finds no
// frame of it.
type regCallback struct {
	_    [0]func()
	r    *Runtime
	o    Object
	cl   *closure
	c    *regCode
	this Value
	// st and ctx are the native code entry's state and context, or nil
	// where the Go table runs the frame.
	st   *regState
	ctx  *nativeCtx
	base int
	// reads is how many arguments the callback can see, all of them
	// where it keeps its arguments. An array method can omit an index
	// beyond that count.
	reads int
	// set is the frame record the state and the context's top frame were
	// last made for, nil where a call has left them otherwise (a tail
	// call's callee, an exit's state): a call in the same record finds
	// them made (nativeCallbackRun).
	set *frame
	// ownThis says the callee's this is the one a call gives it, where an
	// arrow's is its own (callWith).
	ownThis bool
	// declines is how many more calls the interpreter makes for the verdict
	// on the function's code before the code is looked at again, of the
	// batch the last look gave, and declined the state they are counted in
	// once made (jitCallbackDeclined).
	declines, batch uint8
	declined        *jitEntry
	// pure says the callback's calls are pureCall's while that answers them
	// (callPure).
	pure bool
	// below is Runtime.below as the callback was kept, put back at its end: the
	// built-in that calls it may hold references.
	below uint32
	// next is the next of the runtime's callbacks not in use (cbFree).
	next *regCallback
}

// regCallbackOf is fn, called with this, as a regCallback, or nil where its
// calls are callDirect's: a function regDirect does not enter with a frame
// -- not register code of the form's own layout of this realm, a body
// answered from its window or its code (regLeafArg, regLeafConst), a
// generator's or an async function's, a sloppy one of a primitive this --
// or one of a runtime of Node's quirks or a debugger, a stack with no room
// for its window. The JIT keeps a regLeafCode callback too, and a regLeafPure
// one: regDirect and the kept callback run them alike, without a frame. Other
// leaves stay on callDirect with the JIT, as do leaves where the Go table runs
// frames (QJS_NONATIVE), whose loop is slower than the frameless evaluators --
// until they have given up on its body (pureMiss), as a sum of BigInts past a
// word makes them, from when the callback enters it with a frame. The caller
// ends it (end).
func (r *Runtime) regCallbackOf(fn, this Value) *regCallback {
	if !fn.IsObject() || r.nodeQuirks || r.debug != nil {
		return nil
	}
	o := fn.Object()
	fd := r.objFn(o)
	if fd != nil && !fd.planned && fd.closure != nil {
		// A closure made unplanned -- native code's, taken from its pool
		// (jitFillClosures), or one made before its function's code was
		// built -- is planned at its first use as a callback, as
		// callObject plans one after its first call. Unplanned, a sort's
		// comparator native code made had every comparison go through
		// callDirect and regEnterW, to code judged slow and declined
		// there: typed_i64_sort a third slower once its loop ran natively.
		planCall(fd)
	}
	if fd == nil || fd.regCall == nil || fd.closure.realm != r.Realm {
		return nil
	}
	c := fd.regCall
	if c == nil || !c.wide || c.suspends {
		return nil
	}
	regBindPlan(fd, c)
	pure := false
	switch c.leaf {
	case regLeafNone:
	case regLeafArg, regLeafConst:
		// Answered with no frame and no evaluator (regDirect).
		return nil
	default:
		if jitBuilt && r.jitOn() && c.leaf != regLeafCode {
			if c.leaf != regLeafPure {
				return nil
			}
			// Evaluated without a frame, as regDirect's: a frame of its own
			// would count toward the function's compiles.
			pure = fd.closure.pureMiss < pureMissLimit
			break
		}
		if !(regNativeBuilt && r.runNative) && fd.closure.pureMiss < pureMissLimit {
			// The Go table's loop, entered for each call, is slower than
			// the frameless evaluators while they answer the body; once
			// they have given up on it (pureMiss), every call through
			// callDirect would try them again and then enter a frame
			// there, which the callback enters itself.
			return nil
		}
	}
	if fd.arrow {
		this = r.arrowThis(o)
	} else if c.coerceThis && !this.IsObject() {
		if !this.IsNullish() {
			return nil
		}
		this = r.globalThis
	}
	base := r.stackTop
	top := base + int(c.numRegs)
	if top > r.stackEnd && !r.growStack(top) {
		return nil
	}
	// One the runtime keeps from an earlier built-in's call: a built-in
	// that calls its callback once or twice -- a replacement of one match
	// -- had allocated it each time.
	cb := r.cbFree
	if cb != nil {
		r.cbFree = cb.next
	} else {
		cb = new(regCallback)
	}
	*cb = regCallback{r: r, o: o, cl: fd.closure, c: c, this: this, base: base, ownThis: !fd.arrow, pure: pure, below: r.below}
	r.below = belowHolds
	cb.reads = int(c.params)
	if c.args {
		cb.reads = math.MaxInt
	}
	r.stackTop = top
	if top > r.stackHigh {
		r.stackHigh = top
	}
	if regNativeBuilt && r.runNative {
		cb.st, cb.ctx = r.nativeCallback(c)
	}
	return cb
}

// open has the callback's calls find the levels below as the built-in found them,
// open: for one that holds nothing of its own over a call.
func (cb *regCallback) open() { cb.r.below = belowOpen }

// elementArgs gives an array method a list for its calls. A kept callback
// copies its parameters to its window, so its list stays on the stack and
// the receiver can be set once. Only callDirect needs a heap list, which
// the method reuses, filling all three entries anew each time.
func elementArgs(ready *regCallback, receiver Value) ([3]Value, *[3]Value) {
	if ready == nil {
		return [3]Value{}, new([3]Value)
	}
	return [3]Value{2: receiver}, nil
}

// reduceArgs is elementArgs with the accumulator before the element.
func reduceArgs(ready *regCallback, receiver Value) ([4]Value, *[4]Value) {
	if ready == nil {
		return [4]Value{}, new([4]Value)
	}
	return [4]Value{3: receiver}, nil
}

// call calls the callback with args, as callDirect would, and returns what
// it returns.
func (cb *regCallback) call(args []Value) (Value, error) {
	r, c := cb.r, cb.c
	if r.stopped != nil {
		return Undefined, r.stopped
	}
	if r.frameDepth >= r.maxFrames {
		return Undefined, r.throwRangeError("maximum call stack size exceeded")
	}
	// The call counted, as callDirect counts it.
	if r.interruptCounter--; r.interruptCounter <= 0 {
		if err := cb.poll(); err != nil {
			return Undefined, err
		}
		r.callSafepoint(cb.o, cb.this, args, Undefined)
	}
	if c.leaf == regLeafCode && cb.cl.pureMiss < pureMissLimit {
		// A short straight body of numbers and upvalues, run as its
		// register code in the window without a frame (regLeafRun), where
		// that is faster than entering it with one: the parameters'
		// arguments where the body reads them, the rest unread.
		m := min(int(c.params), len(args))
		w := regWindow(r.stack, cb.base)
		for i, a := range args[:m] {
			w[2+i] = a
		}
		if v, ok := r.regLeafRun(cb.o, cb.cl, c, cb.base, m); ok {
			return v, nil
		}
	} else if cb.pure {
		return cb.callPure(args)
	}
	// The window: the callee, its this, the parameters' arguments, and the
	// parameters none was given for and the bindings past them undefined.
	w := regWindow(r.stack, cb.base)
	w[0], w[1] = Obj(cb.o), cb.this
	m := min(len(args), int(c.params))
	for i, a := range args[:m] {
		w[2+i] = a
	}
	for i := m; i < int(c.params+c.inits); i++ {
		w[2+i] = Undefined
	}
	// The frame record, as regEnterW writes it.
	off := r.frameDepth - r.frameBase
	if uint(off) >= uint(len(r.cur)) {
		r.seekFrameBlock()
		off = r.frameDepth - r.frameBase
	}
	r.frameDepth++
	if r.frameDepth > r.frameHigh {
		r.frameHigh = r.frameDepth
	}
	f := &r.cur[off]
	f.cl = cb.cl
	f.callee = cb.o
	f.base = cb.base
	f.pc = 0
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
	if f.thisRef != nil || f.withScopes != nil || f.evalVars != 0 || f.native != "" || f.args != nil {
		regClearFrame(f)
	}
	f.this = Undefined
	f.newTarget = Undefined
	f.regKind = regFrameEnter
	if c.args {
		cb.keepArgs(f, args)
	}
	enters := jitBuilt && cb.cl.jitEnters
	if jitBuilt && cb.declines != 0 {
		cb.declines--
		enters = false
	}
	var v Value
	var err error
	switch {
	case enters && !(jitRegSlowEntered(cb.cl) && r.jitCallbackDeclined(cb)):
		// Native code made from its register code, or its budget spent
		// and the compile due, as regEnterW's call (jitRegEnter): a
		// built-in's callback is a call like any other, its runs spending
		// its budget and entering its code. Not code judged slow at its
		// entries, which Go would not enter (jitCallbackDeclined, as
		// jitRegEnter asks jitRegDeclines): the kept callback's handlers
		// run it, as the interpreter would, the call counted toward the
		// code's retry.
		r.jitNoteCallback(cb.cl)
		v, err = r.jitRegEnter(f, cb.cl, c, cb.base, 0)
		r.jitNoteDone()
	case cb.st != nil:
		// The feedback dispatcher counts the return for both tiers,
		// including returns from baseline code.
		v, err = r.nativeCallbackRun(cb, f, w)
	default:
		v, err = r.runReg(f, c, 0)
	}
	f.regKind = 0
	if len(f.openUpvalues)+len(f.args) != 0 {
		r.closeCallback(f)
	}
	r.frameDepth--
	if c.fn.HasTailCall {
		return r.regTailEntryEnd(v, err, cb.base+int(c.numRegs))
	}
	return v, err
}

// callPure is call's end for a callback whose calls are pureCall's: it answers
// the call, or has call make it with a frame, and every one from there once
// pureCall has given up on the body pureMissLimit times. call does not come
// back from it, which has call's other ways, the frame's above all, keep
// nothing in memory over a call that they do not make.
//
//go:noinline
func (cb *regCallback) callPure(args []Value) (Value, error) {
	r := cb.r
	if v, ok := r.pureCall(cb.o, r.objFn(cb.o), cb.this, args); ok {
		return v, nil
	}
	// call counts the call a second time: no more often than pureCall may
	// give up on the body.
	cb.pure = false
	v, err := cb.call(args)
	cb.pure = cb.cl.pureMiss < pureMissLimit
	return v, err
}

// callWith calls the callback with args and this, an object, where its
// calls are given a this each (a reviver's, the object holding the value).
func (cb *regCallback) callWith(this Value, args []Value) (Value, error) {
	if cb.ownThis {
		cb.this = this
	}
	return cb.call(args)
}

// end lets go of the callback's window and code entry, and gives it back
// to the runtime (cbFree), holding nothing.
func (cb *regCallback) end() {
	r := cb.r
	if jitBuilt && cb.declined != nil {
		cb.jitDeclinesMade()
	}
	if cb.st != nil {
		nativeReset(cb.ctx)
		r.regLeave(cb.st)
	}
	r.stackTop = cb.base
	r.below = cb.below
	*cb = regCallback{next: r.cbFree}
	r.cbFree = cb
}

// reduceDirect gives a reducer that can inspect its arguments all four
// values on each call. Keep the heap writes out of the loops.
//
//go:noinline
func (r *Runtime) reduceDirect(cb Value, args *[4]Value, acc, el Value, i int64, receiver Value) (Value, error) {
	args[0], args[1], args[2], args[3] = acc, el, Float(float64(i)), receiver
	return r.callDirect(cb, Undefined, args[:])
}

// keepArgs gives a callback all its arguments as regEnterW does. A
// mapped arguments object aliases the parameters in its window.
// Keep the slice growth and its spill slots out of calls that need no list.
//
//go:noinline
func (cb *regCallback) keepArgs(f *frame, args []Value) {
	r := cb.r
	at := len(r.argStack)
	r.argStack = append(r.argStack, args...)
	f.args = r.argStack[at:len(r.argStack):len(r.argStack)]
	end := cb.base + 2 + int(cb.c.params)
	f.locals = r.stack[cb.base+2 : end : end]
}

// closeCallback closes the parameters before the next call can reuse
// the window, then gives back the arguments the frame kept.
func (r *Runtime) closeCallback(f *frame) {
	if len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
	}
	if a := f.args; a != nil {
		at := len(r.argStack) - len(a)
		clear(r.argStack[at:])
		r.argStack = r.argStack[:at]
		f.args = nil
	}
}
