package vm

import (
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The register interpreter's calls and slow paths: what its loop does out
// of line, so that the loop's cases stay small (see reg_run.go).

// regCall calls callee with this and args from the register interpreter. A
// function of this realm that has register code, and that a call runs with
// nothing to establish but its frame, is run here directly: its frame made
// here, its registers run by runReg, with no recover and no other Go call
// between the two loops. Anything else is called by callDirect. A frame
// that ended in a tail
// call (errTailCall) has its callee called in its place, in this same call
// of regCall, as run does: a chain of tail calls runs in constant space.
func (r *Runtime) regCall(callee, this Value, args []Value) (Value, error) {
	if !callee.IsObject() {
		return r.callDirect(callee, this, args)
	}
	o := callee.Object()
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound {
		return r.callDirect(callee, this, args)
	}
	cl := fd.closure
	c := cl.reg
	if c == nil {
		c = r.regOf(cl)
	}
	if c == nil || c.wide || cl.realm != r.Realm {
		return r.callDirect(callee, this, args)
	}
	if fd.extra != nil {
		// An arrow whose surroundings are its this alone; anything else a
		// function carries of its surroundings is runFD's to establish.
		x := fd.extra
		if !fd.arrow || x.lexThisRef != nil || x.rare != nil {
			return r.callDirect(callee, this, args)
		}
		this = r.arrowThis(o)
	}
	if c.coerceThis && !this.IsObject() {
		if !this.IsNullish() {
			return r.callDirect(callee, this, args)
		}
		this = r.globalThis
	}
	if err := r.tick(); err != nil {
		return Undefined, err
	}
	if r.frameDepth >= r.maxFrames {
		return Undefined, r.throwRangeError("maximum call stack size exceeded")
	}
	base := r.stackTop
	top := base + int(c.numRegs)
	if top > r.stackEnd && !r.growStack(top) {
		return Undefined, r.throwRangeError("maximum call stack size exceeded")
	}
	r.stackTop = top
	if top > r.stackHigh {
		r.stackHigh = top
	}
	lc := int(c.locals)
	locals := r.stack[base : base+lc : base+lc]
	m := min(int(c.params), len(locals), len(args))
	//lint:ignore S1001 a loop, not copy
	for i, a := range args[:m] {
		locals[i] = a
	}
	for i := m; i < len(locals); i++ {
		locals[i] = Undefined
	}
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
	f.cl = cl
	f.locals = locals
	f.base = base + lc
	f.pc = 0
	f.regKind = 0
	f.this = this
	f.newTarget = Undefined
	f.callee = o
	f.args = args
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
	if f.thisRef != nil {
		f.thisRef = nil
	}
	if f.withScopes != nil {
		f.withScopes = nil
	}
	if f.evalVars != 0 {
		f.evalVars = 0
	}
	if len(f.handlers) != 0 {
		f.handlers = f.handlers[:0]
	}
	if f.native != "" {
		f.native = ""
	}
	if f.savedSP != 0 {
		f.savedSP = 0
	}
	v, err := r.runRegHolding(f, c, 0)
	r.popFrameOf(f, base)
	if err != nil {
		return r.regCallEnd(v, err)
	}
	return v, err
}

// regCallMiss is a call rhCallW's cache does not answer: a site's first
// call or a new callee, a body answered without a frame, a frame that keeps
// its arguments, a this to coerce, or a callee of no register code.
//
//go:noinline
func (r *Runtime) regCallMiss(f *frame, c *regCode, w bytecode.RInstr, wb, pc int) error {
	v, err := r.regCallSlow(f, c, w, wb+int(w.A()), pc)
	if err != nil {
		return r.regMissEnd(err, wb+int(w.B()))
	}
	r.stack[wb+int(w.B())] = v
	return nil
}

// regGenCall is a call of o, a generator function or an async function of
// this realm with closure cl, whose window is at base: its object made as
// callClosure makes it, the receiver coerced as there, with no frame, since
// the body does not run until the object is stepped; an async function's
// first step is made at once (runAsync), an error binding its parameters
// rejecting its promise.
func (r *Runtime) regGenCall(o Object, cl *closure, method bool, base, argc int) (Value, error) {
	if err := r.tick(); err != nil {
		return Undefined, err
	}
	this := Undefined
	if method {
		this = r.stack[base+1]
	}
	if fn := cl.fn; fn.UsesThis && !fn.Strict && !this.IsObject() {
		if !this.IsNullish() {
			w, err := r.toObject(this)
			if err != nil {
				return Undefined, err
			}
			this = Obj(w)
		} else {
			this = r.globalThis
		}
	}
	async := cl.fn.Async
	if async && !cl.fn.Generator && !cl.fn.HasDirectEval {
		// Its first run made as a call, the generator made only where it
		// suspends (regAsyncRun).
		if c := r.regGenOf(cl, o); c != nil && !c.args {
			if fd := r.objFn(o); fd != nil && fd.extra == nil {
				return r.regAsyncRun(o, cl, c, this, base, argc), nil
			}
		}
	}
	gen, err := r.newGenerator(cl, this, r.stack[base+2:base+2+argc], o, async, Undefined)
	if err != nil {
		if async {
			p := r.newPromise()
			r.rejectPromise(p, r.thrownValue(err))
			return Obj(p), nil
		}
		return Undefined, err
	}
	if async {
		g := r.genOf(gen)
		g.level = true
		return r.runAsync(g), nil
	}
	return Obj(gen), nil
}

// regMarkedRest is regMarkedCall's call of o on recv with args: a
// built-in's as callRest makes it, without callDirect's search; anything
// else's as register code calls (regCall).
func (r *Runtime) regMarkedRest(o Object, recv Value, args []Value) (Value, error) {
	if fd := r.objFn(o); fd != nil && fd.native != nil {
		return r.callRest(o, fd, recv, args)
	}
	return r.regCall(Obj(o), recv, args)
}

// regMarked reports whether call_method_w pc's Aux, aux, marks a call of o
// that regMarkedCall makes: of anything where the call makes its literal
// argument; of the realm's exec or test on a literal; of its exec or
// replace whose value is dead, or exec's reused at a site execReuseOf has
// (regReuseSites). What regMarkedCall does otherwise is the call
// regNative or rhCallW makes, slower.
func (r *Runtime) regMarked(c *regCode, o Object, pc int, m uint8) bool {
	switch {
	case m&bytecode.RMarkLitArg != 0:
		return true
	case m&bytecode.RMarkLitRecv != 0:
		return o == r.regexpExecFn || o == r.regexpTestFn
	case m&bytecode.RMarkReuse != 0:
		return o == r.regexpExecFn && regReuseAt(c, pc) != nil
	case m&bytecode.RMarkDead != 0:
		return o == r.regexpExecFn || o == r.strReplaceFn
	}
	return false
}

// regAuxAt is the Aux of the instruction at pc, or 0.
func regAuxAt(c *regCode, pc int) uint32 {
	if pc < len(c.rc.Aux) {
		return c.rc.Aux[pc]
	}
	return 0
}

// regNameIdx is the index in the function's names of op, the name
// operand of the instruction at pc: op itself, or, where it is RNameFar,
// the index past 16 bits FarNames has for the instruction. Only cold
// operations and miss paths read a name.
func regNameIdx(c *regCode, pc int, op uint16) uint32 {
	if op == bytecode.RNameFar {
		return c.rc.FarNames[pc]
	}
	return uint32(op)
}

// regName is the name regNameIdx finds, of closure cl's names.
func regName(cl *closure, c *regCode, pc int, op uint16) Atom {
	return cl.names[regNameIdx(c, pc, op)]
}

// regReuseAt is the reuse site of call_method_w pc, or nil.
func regReuseAt(c *regCode, pc int) *execReuseSite {
	if s := regAt(c.code, pc).C(); int(s) < len(c.reuse) {
		return c.reuse[s]
	}
	return nil
}

// regCallKind is how a call site of register code enters fd's closure, a
// method's call or not: of the form's own layout, not suspending, of this
// realm, neither a class's constructor nor with a direct eval (enter),
// the kind its cache gives it and the this that kind writes -- 0 where
// its this is not one a cache can give, an arrow's of a derived
// constructor, say. rc is the code a call enters: the closure's typed
// code where it has some (regTypedOf), for a site of typed code or for
// one of ordinary code where the callee is no leaf, answered without a
// frame; its ordinary code otherwise. A site enters code of its own
// code's kind and heap alone (regCacheCallee). caller is the site's code,
// nil for none.
func (r *Runtime) regCallKind(o Object, fd *funcData, method bool, caller *regCode) (cl *closure, rc *regCode, kind uint8, this Value, enter bool) {
	cl = fd.closure
	if rc = cl.reg; rc == nil {
		rc = r.regOf(cl)
		if rc != nil && rc.rc.Leaf != bytecode.LeafNone && !fd.planned {
			// A leaf's code, compiled at its first call, is entered at
			// once from then on (planCall), as any other closure's
			// register code makes.
			planCall(fd)
		}
	}
	if rc == nil || !rc.wide || rc.suspends || cl.realm != r.Realm || isClassConstructorKind(cl.fn.Kind) || cl.fn.HasDirectEval {
		return cl, rc, 0, Undefined, false
	}
	if x := fd.extra; x == nil {
		switch {
		case !method:
			kind, this = regCallThis, Undefined
			if rc.coerceThis {
				this = r.globalThis
			}
		case rc.coerceThis:
			kind = regCallObjThis
		default:
			kind = regCallEnter
		}
	} else if fd.arrow && x.lexThisRef == nil && x.rare == nil {
		kind, this = regCallThis, r.arrowThis(o)
	}
	if cl.regTyped != nil || !cl.asmTried {
		if t := r.regTypedOf(o, cl); t != nil && (caller != nil && caller.typed || rc.leaf == regLeafNone) {
			rc = t
			if tw := t.typedExt().twin; tw != nil {
				// A runtime with the JIT's: the closure whose code is the
				// typed code (asmTwin), its frames' and its native code's.
				cl = tw
			}
		}
	}
	return cl, rc, kind, this, true
}

// regCacheCallee makes site e's cache callee o's, of closure cl and code
// rc, entered as kind with this, marked where rhCallW leaves it to
// regCallMiss: a leaf, a frame that keeps its arguments, and code a code
// entry of its own runs (regCallCross, regTypedCross). caller is the site's
// code, nil for none.
func regCacheCallee(e *regCallCache, o Object, cl *closure, rc *regCode, this Value, kind uint8, caller *regCode) {
	e.callee, e.cl, e.rc, e.this, e.kind = o, cl, rc, this, kind
	if rc.leaf != regLeafNone {
		e.kind |= regCallOut | regCallLeaf
	} else if rc.args {
		e.kind |= regCallOut
	}
	if regTypedCross(rc, caller) {
		e.kind |= regCallCross
	}
}

// regTypedCross reports whether code rc, called from code caller (nil for
// none), is entered in a code entry of its own: code of another kind,
// typed or ordinary, whose table the entry's context does not hold, or
// typed code of another heap than the caller's, which the entry's context
// does not hold either. A typed function with no heap is entered in its
// caller's entry, whatever its heap; its own callees with one are then
// entered in entries of their own.
func regTypedCross(rc, caller *regCode) bool {
	typed := caller != nil && caller.typed
	if rc.typed != typed {
		return true
	}
	if !typed {
		return false
	}
	h := rc.typedExt().heap
	return h != nil && h != caller.typedExt().heap
}

func (r *Runtime) regCallSlow(f *frame, c *regCode, w bytecode.RInstr, base, pc int) (Value, error) {
	argc := int(w.X())
	method := w.Op().MethodCall()
	callee := r.stack[base]
	if callee.IsObject() {
		o := callee.Object()
		if f.cl.regCalls == nil && c.rc.CallSites > 0 {
			r.regCallsMake(f.cl, c)
		}
		var e *regCallCache
		if calls := f.cl.regCalls; uint(w.C()) < uint(len(calls)) {
			e = &calls[w.C()]
			if !f.cl.regCallsYoung {
				r.regCallsHold(f.cl.closureCode)
			}
		}
		var (
			cl   *closure
			rc   *regCode
			kind uint8
			this Value
		)
		if e != nil && e.callee == o && e.kind == regCallGen {
			return r.regGenCall(o, e.cl, method, base, argc)
		}
		if method && pc < len(c.rc.Marks) {
			// A call its marks say regMarkedCall makes where they are the
			// callee's, and the site then sends it there.
			if m := c.rc.Marks[pc]; m != 0 && r.regMarked(c, o, pc, m) {
				if e != nil {
					*e = regCallCache{callee: o, kind: regCallMarked}
				}
				return r.regMarkedCall(f, c, base, argc, pc, m, regAuxAt(c, pc))
			}
		}
		if e != nil && e.callee == o && e.cl != nil && e.kind&regCallThrough == 0 {
			// A callee the site knows, whose call is not rhCallW's alone:
			// a closure, and not one it called through
			// Function.prototype.call (regCallThrough), whose kind says how
			// that call enters it.
			cl, rc, kind, this = e.cl, e.rc, e.kind&^regCallMarks, e.this
		} else if fd := r.objFn(o); fd != nil && fd.closure != nil && !fd.bound {
			var enter bool
			cl, rc, kind, this, enter = r.regCallKind(o, fd, method, c)
			if fn := cl.fn; !enter && e != nil && fn.Generator != fn.Async && fd.extra == nil && cl.realm == r.Realm {
				// A generator or an async function of this realm: the site
				// makes its object as callClosure makes one (regCallGen),
				// without the generic call's search.
				e.callee, e.cl, e.rc, e.this, e.kind = o, cl, nil, Undefined, regCallGen
				return r.regGenCall(o, cl, method, base, argc)
			}
			if kind != 0 && e != nil {
				regCacheCallee(e, o, cl, rc, this, kind, c)
			}
		}
		switch kind {
		case regCallThis:
			r.stack[base+1] = this
		case regCallObjThis:
			if !r.stack[base+1].IsObject() {
				// A this to coerce: the generic call's.
				kind = 0
			}
		}
		if kind != 0 {
			// A body that only reads or writes a property of its this, or
			// computes a value calling nothing, is answered without a frame,
			// as callDirect answers it (leafCall, pureCall): its frame would
			// cost more than its body. A pure body that calls is run as
			// register code, faster than the frameless evaluator's calls.
			// Where the native handlers run, whose call of a pure body's
			// cached entry runs its frame, a pure body's run is counted as
			// that frame's return counts it (regTickTail): uncounted, the
			// miss that begins each turn, and each after a collector's
			// cycle lets the caches go mid-turn, was a run the function's
			// budget never saw, its count a matter of when the collector
			// ran. A body of this's property alone the native handlers
			// answer without a frame too, counting no run, and so does
			// its miss.
			if leaf := rc.leaf; leaf != regLeafNone {
				if leaf == regLeafPure {
					if cl.pureMiss < pureMissLimit {
						if v, ok := r.pureCall(o, r.objFn(o), r.stack[base+1], r.stack[base+2:base+2+argc]); ok {
							if r.runNative {
								r.regTickTail(cl.closureCode)
							}
							return v, nil
						}
					}
					if cl.pureMiss >= pureMissLimit && e != nil && e.callee == o && !rc.args {
						// A body the frameless evaluator has given up on,
						// for good: its calls are entered as frames.
						e.kind &^= regCallOut | regCallLeaf
					}
				} else if this := r.stack[base+1]; leaf == regLeafThis && this.IsObject() {
					if v, ok := r.leafCall(cl, this.Object(), r.stack[base+2:base+2+argc]); ok {
						return v, nil
					}
				}
			}
			if argc > int(rc.keep) && !rc.args {
				// The arguments past the parameters, which the bindings
				// overwrite: f.arguments reads them. A frame that keeps
				// its arguments has them in f.args.
				r.regKeepWindow(base, int(rc.keep), argc)
			}
			if rc.typed {
				// Typed code, which the typed table runs: a site of typed
				// code, or a crossing from ordinary code (regCallCross).
				return r.regEnterWTyped(o, cl, rc, base, argc)
			}
			return r.regEnterW(o, cl, rc, base, argc, r.stack[base+2:base+2+argc], Undefined)
		}
	}
	if method && callee.IsObject() && callee.Object() == r.callFn {
		// f.call(t, ...): f called with this t in call's frame, without
		// the generic call's search for call and then for f.
		if v, err, ok := r.regCallThrough(f, c, w, base, argc); ok {
			return v, err
		}
		return r.callThrough(r.callFn, r.stack[base+1], r.stack[base+2:base+2+argc])
	}
	if calls := f.cl.regCalls; callee.IsObject() && uint(w.C()) < uint(len(calls)) && !c.typed {
		// A built-in of this realm: the site calls it as callDirect does,
		// without the generic call's search (regNative). Not at a site of
		// typed code, whose native code would call it with no exit, after
		// which it would read its heap as it was before the call.
		o := callee.Object()
		if fd := r.objFn(o); fd != nil && fd.native != nil && !fd.bound && (fd.realm == nil || fd.realm == r.Realm) && o != r.callFn {
			calls[w.C()] = regCallCache{callee: o, kind: regCallNative, elemOp: fd.elemOp}
		}
	}
	if regReportOn {
		r.regCrossOf(regCrossOut, callee)
	}
	if r.below == belowOpen {
		if v, err, ok := r.regCallOpen(w, base, argc, callee); ok {
			return v, err
		}
	}
	this := Undefined
	if method {
		this = r.stack[base+1]
	}
	return r.regCall(callee, this, r.stack[base+2:base+2+argc])
}

// regCallsMake makes the call caches of cl's register code c, at its
// first call or construction.
//
//go:noinline
func (r *Runtime) regCallsMake(cl *closure, c *regCode) {
	if jitBuilt {
		// With the counts of the feedback dispatcher's calls, where the
		// JIT runs (newRegCallsCounted): one call, as without the JIT.
		cl.regCalls = r.newRegCallsCounted(cl.closureCode, c.rc.CallSites)
	} else {
		cl.regCalls = r.newRegCalls(cl.closureCode, c.rc.CallSites)
	}
}

// regCallOpen is regCallSlow's call of what is called as well by a site's own means,
// or an entry's, which hold nothing (Runtime.below), at the first call too: that may be
// the one that waits for as long as the program runs. It reports false for any other.
//
//go:noinline
func (r *Runtime) regCallOpen(w bytecode.RInstr, base, argc int, callee Value) (Value, error, bool) {
	if !callee.IsObject() {
		return Undefined, nil, false
	}
	o := callee.Object()
	fd := r.objFn(o)
	if fd == nil {
		return Undefined, nil, false
	}
	args := r.stack[base+2 : base+2+argc]
	if fd.bound {
		v, err := r.callHostOther(o, fd, Undefined, args)
		return v, err, true
	}
	if fd.native != nil {
		if !fd.planned || fd.realm != nil && fd.realm != r.Realm {
			return Undefined, nil, false
		}
		// A function of the host's. Its value is left in the window's first
		// register, as regCallThrough leaves one.
		if err := r.regHost(o, fd, bytecode.MakeR(w.Op(), w.X(), 0, 0, w.C()), base); err != nil {
			return Undefined, err, true
		}
		return r.stack[base], nil, true
	}
	if fd.closure == nil || fd.closure.realm != r.Realm {
		return Undefined, nil, false
	}
	// One that no site enters: with a direct eval of its own, an async arrow, an arrow
	// of more than a this.
	this := Undefined
	if w.Op().MethodCall() {
		this = r.stack[base+1]
	}
	v, err := r.callOpen(callee, this, args)
	return v, err, true
}

// regThroughOpen is callThrough, of the window at base, where the levels below are
// open: call's frame has the function behind it, its this and its arguments.
//
//go:noinline
func (r *Runtime) regThroughOpen(base, argc int) (Value, error, bool) {
	if r.below != belowOpen || !regIsObject(&r.stack[base+1]) {
		return Undefined, nil, false
	}
	f, args := r.stack[base+1], r.stack[base+2:base+2+argc]
	if fd := r.objFn(f.Object()); fd == nil || fd.native != nil && !fd.planned {
		return Undefined, nil, false
	}
	if err := r.pushNativeFrame(r.callFn, f, args, Undefined); err != nil {
		return Undefined, err, true
	}
	this := Undefined
	if argc > 0 {
		this, args = args[0], args[1:]
	}
	v, err := r.callOpen(f, this, args)
	r.frameDepth--
	return v, err, true
}

// regCallThrough is call_method_w's call of the realm's
// Function.prototype.call, f.call(t, ...), its window at base: f, a
// function the site's cache holds marked regCallThrough, entered in the
// window one register on -- f its callee, t its this, the arguments after
// -- as call_w enters the callee its cache holds (regEnterW), without
// call's frame, which a stack trace and a caller passes over (V8 has
// none); and the cache made f's where f is one the call handler enters
// so, the native handler's to enter from then on -- a leaf with a frame,
// as the handler enters one Go answers frameless otherwise, and one that
// keeps its arguments as regEnterW enters it. A built-in of this realm is
// called as the site would call it (regNative), one register on. ok is
// false where the call is callThrough's: no this given, a callee of
// another kind, a this to coerce -- unless the levels below are open
// (regThroughOpen).
func (r *Runtime) regCallThrough(f *frame, c *regCode, w bytecode.RInstr, base, argc int) (Value, error, bool) {
	calls := f.cl.regCalls
	if argc < 1 || uint(w.C()) >= uint(len(calls)) || !regIsObject(&r.stack[base+1]) {
		return r.regThroughOpen(base, argc)
	}
	e, o := &calls[w.C()], r.stack[base+1].Object()
	if e.callee != o || e.kind&regCallThrough == 0 {
		fd := r.objFn(o)
		switch {
		case fd == nil || fd.bound:
			return r.regThroughOpen(base, argc)
		case fd.native != nil:
			// A built-in of this realm: called as the site would call it
			// (regNative), one register on.
			if fd.realm != nil && fd.realm != r.Realm || o == r.callFn {
				return r.regThroughOpen(base, argc)
			}
			*e = regCallCache{callee: o, kind: regCallNative | regCallThrough}
		case fd.closure == nil || legacyKept(r.nodeQuirks, fd.closure.fn, fd.closure.reg):
			// f.arguments reads the arguments as call passed them
			// (regDirectLegacy): callThrough's.
			return r.regThroughOpen(base, argc)
		default:
			cl, rc, kind, this, enter := r.regCallKind(o, fd, true, c)
			if !enter || kind == 0 || regTypedCross(rc, c) {
				return r.regThroughOpen(base, argc)
			}
			e.callee, e.cl, e.rc, e.this, e.kind = o, cl, rc, this, kind|regCallThrough
		}
	}
	if e.kind == regCallNative|regCallThrough {
		// The built-in's call of the window one register on, the
		// arguments one fewer (regNative), its value left in the window's
		// first register, which the call's caller writes to R[B]: the
		// window need not be the frame's register A -- a call Go makes for
		// native code puts it past the stack's top (jitRegGoCallMade),
		// where base less A plus B had named another of the frame's
		// registers, which native code reads again from its slot.
		ws := bytecode.MakeR(w.Op(), w.X()-1, 1, 0, w.C())
		if err := r.regNative(o, ws, base); err != nil {
			return Undefined, err, true
		}
		return r.stack[base], nil, true
	}
	nb := base + 1
	switch e.kind &^ regCallThrough {
	case regCallThis:
		r.stack[nb+1] = e.this
	case regCallObjThis:
		if !r.stack[nb+1].IsObject() {
			return r.regThroughOpen(base, argc)
		}
	}
	n := argc - 1
	if n > int(e.rc.keep) {
		// The arguments past the parameters, which the bindings
		// overwrite: f.arguments reads them.
		r.regKeepWindow(nb, int(e.rc.keep), n)
	}
	if jitBuilt {
		// The link the owned handlers' bridge enters its code by from now
		// on, as nativeJITCall gives it to a call's callee.
		r.jitBridgeLink(e.cl, e.rc)
		r.jitNoteThrough(e.cl)
	}
	v, err := r.regEnterW(o, e.cl, e.rc, nb, n, r.stack[nb+2:nb+2+n], Undefined)
	if jitBuilt {
		r.jitNoteDone()
	}
	return v, err, true
}

// regCallCache is a call site's cache: the function it called last, its
// closure and register code, how it is entered, and the this a call that
// is not a method's gives it.
// ctorFast caches the steady-state instance shape, inline room, and optional
// LeafSetThis inline-init layout for native bump allocation in RNewW. Kept
// behind a pointer on regCallCache so non-constructor call sites pay only 8B.
type ctorFast struct {
	root          *shape
	final         *shape
	s1            *shape
	s2            *shape
	initFnShape   *shape       // forwarder: shape of proto.initialize (proving no own apply)
	fnProtoShape  *shape       // forwarder: shape of Function.prototype
	initCC        *closureCode // forwarder: closureCode of proto.initialize (check jitEnters == 0)
	argIdx        uint64       // byte i = parameter index (0..255) for inline slot i (up to 8)
	proto         Object
	p1            Object
	p2            Object
	initFn        Object // forwarder: expected proto.initialize function (0 for direct ctor)
	fnProto       Object // forwarder: Function.prototype
	applyFn       Object // forwarder: intrinsic Function.prototype.apply
	initMethodIdx int32  // forwarder: slot of initialize on proto
	applyIdx      int32  // forwarder: slot of apply on Function.prototype
	room          uint8
	initN         uint8
	enterDirect   uint8 // not 0 when RNewW can bump-allocate itself: 1, enter ctor; 2, try its native initializer first
	zeroMask      uint8 // bit i = 1 when slot i defaults falsy arg to +0.0
	initTries     uint8 // attempts before falling back to enterDirect
}

type regCallCache struct {
	callee   Object
	protoIdx int32
	cl       *closure
	rc       *regCode
	// this is a call's receiver.
	this Value
	// protoShape and protoIdx cache the constructor's prototype slot for
	// regCallConstruct (regCtorThis).
	protoShape *shape
	ctor       *ctorFast
	kind       uint8
	elemOp     uint8
	// unmade marks a construction's entry whose class ended in a built-in
	// when it was written (extendsNative): the class's constructor is
	// entered with no object, which its super() makes.
	unmade bool
}

// The kinds of regCallCache: what entering the callee takes of its this.
// regCallOut marks one rhCallW leaves to regCallMiss: a body answered
// without a frame, or a frame that keeps its arguments.
const (
	// regCallEnter is a method's call of a function whose this is the
	// method's receiver as it is.
	regCallEnter = 1 + iota
	// regCallThis writes the cache's this: a plain call's undefined or
	// global object, or an arrow's this.
	regCallThis
	// regCallObjThis is a method's call of a function that coerces its
	// this, entered as it is for an object receiver.
	regCallObjThis

	// regCallNative is a built-in of this realm, which regNative calls.
	regCallNative = 4
	// regCallGen is a generator function of this realm, whose object
	// regGenCall makes.
	regCallGen = 5
	// regCallMarked is the realm's exec or replace at a call_method_w
	// whose Aux marks its value dead or reused, which regMarkedCall
	// calls: the mark costs the site's other callees nothing.
	regCallMarked = 6
	// regCallConstruct is new_w's: a base constructor of this realm with
	// register code, whose objects' room is settled, and that gives its
	// objects nothing but what its body stores (regConstruct), its object
	// made as regCtorThis makes it.
	regCallConstruct = 7

	regCallOut = 8
	// regCallLeaf marks a callee whose body rhCallW may answer without a
	// frame (leafCall, pureCall).
	regCallLeaf = 16
	// regCallThrough marks the cache of a call of the realm's
	// Function.prototype.call, f.call(t, ...), whose callee, closure, code
	// and kind are f's, entered in the window one register on
	// (regCallThrough): no kind's, so that neither rhCallW nor the call
	// handler's hit takes it for a call of f, nor the JIT's feedback, and
	// none a turn's end restores (regCallsRestored). A reader that finds f
	// itself the entry's callee and asks for no one kind asks for this
	// mark: the entry says nothing of a call of f (regCallSlow,
	// regTailRecordCall).
	regCallThrough = 32
	// regCallCross marks a callee whose code is of another kind than the
	// site's, typed or ordinary: entered in a code entry of its own, by
	// the table of its kind, from the miss (regCallSlow), which none of
	// the hit paths' compares of the kind lets through.
	regCallCross = 64
)

// regCallMarks are the marks of a call cache's kind that say how a call
// enters its callee, not what it gives it as this.
const regCallMarks = regCallOut | regCallLeaf | regCallCross

// regIsObject reports whether *v is an object, its tag read as a word.
func regIsObject(v *Value) bool {
	return v.IsObject()
}

// regClearFrame clears what a frame's last user left that a register
// frame has none of.
//
//go:noinline
func regClearFrame(f *frame) {
	f.this = Undefined
	f.newTarget = Undefined
	f.thisRef = nil
	f.withScopes = nil
	f.evalVars = 0
	f.native = ""
	f.args = nil
}

// regClosure is closure_w: a closure of the nested function constant BC,
// each upvalue it takes from this frame open on the register the code's
// capture table names for it.
func (r *Runtime) regClosure(f *frame, c *regCode, w bytecode.RInstr, wb int) Object {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	k := w.BC()
	tmpl := f.cl.consts[k]
	t := r.templateOf(tmpl)
	caps := c.rc.Caps[k]
	if c.wide {
		// What an arrow captures of this is the frame's register 1, which
		// the frame record does not keep (regEnterW).
		f.this = r.stack[wb+1]
	}
	if t.fn.CapturesByValue {
		// What it takes by value copied from its registers, as
		// newClosureIn's newClosureByValue copies it from the slots.
		return r.regMadeClosure(newClosureByValue[struct{}](r, f, t, caps, wb))
	}
	// Fill the closure's capture list directly from the register mapping.
	// Only bindings first opened here need cells of their own.
	ups := t.fn.Upvalues
	o, fd, captured := r.newFunction(f, t)
	for i, u := range ups {
		if !u.FromParent {
			captured[i] = r.captures(f.callee)[u.Index]
			continue
		}
		slot := &r.stack[wb+int(caps[i])]
		up := r.openOn(f, slot)
		if up == 0 {
			up = r.newOpenUpvalPtr(slot)
			f.openUpvalues = append(f.openUpvalues, up)
		}
		captured[i] = up
	}
	made := r.finishClosure(f, t, o, fd)
	if verifyShapes {
		checkScopes(t.fn, fd.extra)
	}
	return r.regMadeClosure(made)
}

// regMadeClosure is closure_w's closure o, its function's code planned
// where it has been built, as makeClosure plans: a function's code is built
// at its first call, which plans the closure called (planCall), so that one
// never called is never compiled (bytecode.RegLater).
func (r *Runtime) regMadeClosure(o Object) Object {
	if fd := r.objFn(o); fd != nil {
		if atomic.LoadPointer(&fd.closure.fn.VMCode) != nil {
			planCall(fd)
			// A pure body's too, which planCall leaves undecided for
			// pureCall: a closure register code makes enters its code at
			// once (regPlan), whose callers -- a built-in's callback above
			// all -- then run the code the JIT learns from and compiles.
			regPlan(fd)
		}
	}
	return o
}

// regRunFD runs what runFD would run -- a call of cl, the callee's
// function data fd, or top-level code, whose callee is nil -- as register
// code entered directly, its frame given what runFD gives one of its
// surroundings: the with objects and an eval's variables of the functions
// around it, a scope for the variables of its own direct eval, and the
// this binding of a derived constructor's construction or an arrow
// sharing one. It reports false, having done nothing, where cl has no
// register code to enter so: a generator's body, and a function with no
// register code (errNoRegCode). A chain of tail calls the frame ends in is made
// here, in its place.
//
//go:noinline
func (r *Runtime) regRunFD(cl *closure, this Value, args []Value, newTarget Value, callee Object, fd *funcData) (Value, error, bool) {
	if verifyWindows {
		verifyScriptEntered(r, "script")
	}
	c := cl.reg
	if c == nil {
		if c = r.regOf(cl); c == nil {
			return Undefined, nil, false
		}
	}
	if c.suspends {
		return Undefined, nil, false
	}
	fn := cl.fn
	// The this binding super() binds: a derived constructor's
	// construction makes one, holding the object made for it until then
	// -- Undefined where super() is to make it (constructUnmade) --
	// and an arrow written inside one shares it, as runFD's frames do.
	var thisRef *thisBinding
	cell := false
	if fd != nil {
		if fd.arrow {
			if fd.extra != nil {
				thisRef = fd.extra.lexThisRef
			}
		} else if fd.ctorKind == ctorDerived && !newTarget.IsUndefined() {
			if c.cellThis {
				// The runtime's cell for the frame's depth, which nothing
				// keeps past the frame: the construction allocates its
				// object alone.
				d := r.frameDepth
				if d >= len(r.thisCells) {
					r.thisCells = make([]thisBinding, d+d/2+16)
				}
				thisRef = &r.thisCells[d]
				*thisRef = thisBinding{value: this}
				cell = true
			} else {
				thisRef = &thisBinding{value: this}
			}
		}
	}
	if regReportOn {
		regNoteCross(regCrossEnter, fn, "")
	}
	if fn.CoerceThis && !this.IsObject() && newTarget.IsUndefined() {
		if this.IsNullish() {
			this = r.globalThis
		} else {
			r.EnterNoGC()
			o, err := r.toObject(this)
			r.LeaveNoGC()
			if err != nil {
				return Undefined, err, true
			}
			this = Obj(o)
		}
	}
	var with []Object // gcroot: the callee has them, and then the frame
	var evalVars Object
	if fd != nil && fd.extra != nil {
		if w := fd.extra.with(); len(w) > 0 {
			with = w[:len(w):len(w)]
		}
		evalVars = fd.extra.evalVars()
	}
	if fn.HasDirectEval {
		// A scope of its own for the variables the eval declares, inside
		// what the functions around it put on the chain, as runFD's.
		evalVars = r.newObj(0, ClassObject)
		r.objAddFlags(evalVars, objEvalVars)
		with = append(with[:len(with):len(with)], evalVars)
	}
	base := r.stackTop
	if top := base + int(c.numRegs); top > r.stackEnd && !r.growStack(top) {
		return Undefined, r.throwRangeError("maximum call stack size exceeded"), true
	}
	m := min(int(c.params), len(args))
	w := r.stack[base : base+2+m : base+2+m]
	w[0] = Undefined
	if callee != 0 {
		w[0] = Obj(callee)
	}
	w[1] = this
	for i, a := range args[:m] {
		w[2+i] = a
	}
	var v Value
	var err error
	if r.nodeQuirks && !fn.Strict && !c.args {
		// f.arguments may read the arguments as they were passed: kept
		// where legacyKept says so, which regScopedLegacy asks. The test
		// here is as it is for the call path's code to stay as it is.
		v, err = r.regScopedLegacy(callee, cl, c, base, m, args, newTarget, thisRef, with, evalVars)
	} else {
		v, err = r.regEnterScoped(callee, cl, c, base, m, args, newTarget, thisRef, with, evalVars)
	}
	if cell {
		// The object is the construction's now, not the cell's to keep.
		thisRef.value = Undefined
	}
	if err == errTailCall && r.tailLoopDepth != r.frameDepth {
		// The chain made here, in constant space; inside regTailLoop's
		// call at this depth, by its loop (regCall).
		v, err = r.regTailLoop()
	}
	return v, err, true
}

// regEnterScoped is regEnterW's entry of a frame regRunFD has made the
// window of, given the surroundings regRunFD found for it.
func (r *Runtime) regEnterScoped(o Object, cl *closure, rc *regCode, base, argc int, args []Value, newTarget Value, thisRef *thisBinding, with []Object, evalVars Object) (Value, error) {
	top := base + int(rc.numRegs)
	if (top > r.stackEnd || r.frameDepth >= r.maxFrames) && !r.frameRoom(top) {
		return Undefined, r.regEnterRefused(base, argc, nil)
	}
	saved := r.stackTop
	if argEnd := base + 2 + argc; argEnd > r.stackTop {
		r.stackTop = argEnd
		if argEnd > r.stackHigh {
			r.stackHigh = argEnd
		}
	}
	var pollGC bool
	if r.interruptCounter--; r.interruptCounter <= 0 {
		if err := r.checkInterruptNow(); err != nil {
			r.stackTop = saved
			return Undefined, r.regEnterRefused(base, argc, err)
		}
		pollGC = true
	}
	if top > r.stackTop {
		r.stackTop = top
		if top > r.stackHigh {
			r.stackHigh = top
		}
	}
	var kept []Value
	if rc.args {
		ka := len(r.argStack)
		r.argStack = append(r.argStack, args...)
		kept = r.argStack[ka:len(r.argStack):len(r.argStack)]
	}
	for i := base + 2 + min(argc, int(rc.params)); i < base+2+int(rc.params)+int(rc.inits); i++ {
		r.stack[i] = Undefined
	}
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
	f.cl = cl
	f.callee = o
	f.base = base
	f.pc = 0
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
	regClearFrame(f)
	if len(f.handlers) != 0 {
		f.handlers = f.handlers[:0]
	}
	f.withScopes, f.evalVars = with, evalVars
	f.newTarget = newTarget
	// The frame record's this is what super() reads and rebinds
	// (superCall), and what a direct eval's code shares: register 1
	// otherwise, which regSyncThis writes back before either.
	f.this, f.thisRef = r.stack[base+1], thisRef
	f.regKind = regFrameEnter
	if rc.args {
		f.args = kept
		p := int(rc.params)
		f.locals = r.stack[base+2 : base+2+p : base+2+p]
	}
	if pollGC {
		r.checkedSafepoint()
	}
	var v Value
	var err error
	if jitBuilt && cl.jitEnters && thisRef == nil && with == nil && evalVars == 0 {
		// Its function's calls go to the JIT, as regEnterW's (jitRegEnter):
		// a frame of nothing more of its surroundings than regEnterW's --
		// no this binding a derived constructor shares, no with or eval
		// scope, which native code does not look in.
		v, err = r.jitRegEnter(f, cl, rc, base, 0)
	} else {
		if jitBuilt && cl.jitEnters && with == nil && evalVars == 0 {
			// A this binding, which Go does not enter code with: its runs
			// still spend its budget, for its native callers
			// (jitRegScopedTier). One in a with or an eval's scope has
			// code no caller enters (jitRegTargetFree).
			r.jitRegScopedTier(cl, rc)
		}
		v, err = r.runReg(f, rc, 0)
	}
	if err == errRegRestart {
		v, err = r.regRestartRun(f)
	}
	f.regKind = 0
	if len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
	}
	f.withScopes, f.evalVars, f.thisRef = nil, 0, nil
	r.frameDepth--
	r.stackTop = saved
	if saved > r.stackHigh {
		r.stackHigh = saved
	}
	if a := f.args; a != nil {
		r.argStack = r.argStack[:len(r.argStack)-len(a)]
	}
	return v, err
}

// regLeafLen counts the instructions through the first return, or gives
// zero for a body regLeafRun cannot run. It takes straight
// code to its first return, of at most regLeafMax instructions, each a
// load, a move, an upvalue's read or store or an arithmetic operation of
// numbers, reading neither the callee's register nor its this's, writing
// no parameter's register, making at most regLeafStores stores to
// upvalues and reading none it has stored to. The stores are held until
// the return, so a run that gives up has changed nothing the frame that
// then runs the body could see: the arguments are where they were, and no
// store has been made.
func regLeafLen(rc *bytecode.RegCode) int {
	var stored []uint32
	for i, w := range rc.Code {
		if i >= regLeafMax {
			return 0
		}
		switch w.Op() {
		case bytecode.RRet:
			if w.A() < 2 {
				return 0
			}
			return i + 1
		case bytecode.RRetUndef:
			return i + 1
		case bytecode.RSetUpval:
			if len(stored) == regLeafStores || w.A() < 2 {
				return 0
			}
			stored = append(stored, uint32(w.BC()))
			continue
		case bytecode.RGetUpval:
			if slices.Contains(stored, uint32(w.BC())) {
				return 0
			}
		case bytecode.RAdd, bytecode.RSub, bytecode.RMul:
			if w.B() < 2 || w.C() < 2 {
				return 0
			}
		case bytecode.RAddI, bytecode.RSubI, bytecode.RMulI, bytecode.RInc, bytecode.RDec, bytecode.RMove:
			if w.B() < 2 {
				return 0
			}
		case bytecode.RLoadInt, bytecode.RLoadConst, bytecode.RLoadUndef, bytecode.RLoadNull,
			bytecode.RLoadTrue, bytecode.RLoadFalse:
		default:
			return 0
		}
		if int(w.A()) < 2+rc.Params {
			return 0
		}
	}
	return 0
}

// regLeafStores is how many stores to upvalues a body regLeafRun runs may
// make: they are held until it returns.
const regLeafStores = 4

// regLeafMax is the longest body regLeafRun runs: past it, a frame costs
// less than the run's dispatch, as pureByTree finds for pure bodies.
const regLeafMax = 12

// regLeafOp is an instruction of a body regLeafRun runs: its operation
// one of a few numbered densely, so that the run's switch is a jump table,
// and a load's value or an immediate's number made once.
type regLeafOp struct {
	op      uint8
	a, b, c uint16
	k       Value
}

// The operations of regLeafOp.
const (
	rlMove = iota
	rlLoad
	rlGetUp
	rlSetUp
	rlAdd
	rlSub
	rlMul
	// rlAddK adds k: add_imm, sub_imm of the negated immediate (x - y is
	// x + -y, -0 and NaN alike), inc and dec.
	rlAddK
	// rlMulK multiplies by k: mul_imm.
	rlMulK
	rlRet
	rlRetUndef
)

// regLeafOps is rc's code as regLeafRun runs it, or nil for a body it cannot run.
func regLeafOps(fn *bytecode.Function, rc *bytecode.RegCode) []regLeafOp {
	n := regLeafLen(rc)
	if n == 0 {
		return nil
	}
	ops := make([]regLeafOp, n)
	for i, w := range rc.Code[:n] {
		o := regLeafOp{a: w.A(), b: w.B(), c: w.C()}
		switch w.Op() {
		case bytecode.RMove:
			o.op = rlMove
		case bytecode.RLoadInt, bytecode.RLoadConst, bytecode.RLoadUndef, bytecode.RLoadNull, bytecode.RLoadTrue, bytecode.RLoadFalse:
			v, ok := regConstOf(regConsts(fn, rc), w)
			if !ok {
				return nil
			}
			o.op, o.k = rlLoad, v
		case bytecode.RGetUpval:
			o.op, o.b = rlGetUp, uint16(w.BC())
		case bytecode.RSetUpval:
			o.op, o.b = rlSetUp, uint16(w.BC())
		case bytecode.RAdd:
			o.op = rlAdd
		case bytecode.RSub:
			o.op = rlSub
		case bytecode.RMul:
			o.op = rlMul
		case bytecode.RAddI:
			o.op, o.k = rlAddK, Float(float64(w.SC()))
		case bytecode.RSubI:
			o.op, o.k = rlAddK, Float(-float64(w.SC()))
		case bytecode.RMulI:
			o.op, o.k = rlMulK, Float(float64(w.SC()))
		case bytecode.RInc:
			o.op, o.k = rlAddK, Float(1)
		case bytecode.RDec:
			o.op, o.k = rlAddK, Float(-1)
		case bytecode.RRet:
			o.op = rlRet
		default:
			o.op = rlRetUndef
		}
		ops[i] = o
	}
	return ops
}

// regHeld is a store regLeafRun holds until its body returns: the slot of
// an upvalue and the value.
type regHeld struct {
	u upvalue
	v Value
}

// regLeafStore makes regLeafRun's held stores, in their order.
func (r *Runtime) regLeafStore(held []regHeld) {
	for _, h := range held {
		r.storeUpval(h.u, h.v)
	}
}

// regOf is the register code of cl's function, built if the function has
// not been run yet, and kept in its template for regCall's next call of it;
// or nil.
func (r *Runtime) regOf(cl *closure) *regCode {
	built := atomic.LoadPointer(&cl.fn.VMCode) == nil
	c := firstReg(cl.fn)
	if built && c != nil {
		r.templateCompiled(cl, c)
	}
	if c != nil && cl.reg == nil {
		r.regExtend(cl, c)
	}
	cl.reg = c
	if c != nil && cl.closureCode != nil {
		r.attachCodeRecord(cl.closureCode, c)
	}
	return c
}

// regStackOp is the operator of each specialised operation, whose slow
// path is the operator's.
var regStackOp = [256]bytecode.Op{
	bytecode.RAndI: bytecode.OpBitAnd, bytecode.ROrI: bytecode.OpBitOr, bytecode.RXorI: bytecode.OpBitXor,
	bytecode.RShlI: bytecode.OpShl, bytecode.RShrI: bytecode.OpShr, bytecode.RUShrI: bytecode.OpUShr,
	bytecode.RBitAnd: bytecode.OpBitAnd, bytecode.RBitOr: bytecode.OpBitOr, bytecode.RBitXor: bytecode.OpBitXor,
	bytecode.RShl: bytecode.OpShl, bytecode.RShr: bytecode.OpShr, bytecode.RUShr: bytecode.OpUShr,
	bytecode.RAdd: bytecode.OpAdd, bytecode.RSub: bytecode.OpSub, bytecode.RMul: bytecode.OpMul,
	bytecode.RMulI: bytecode.OpMul, bytecode.RAddI32: bytecode.OpAdd, bytecode.RSubI32: bytecode.OpSub,
	bytecode.RAddII32: bytecode.OpAdd,
}

// regJumpCmp is each compare-and-branch operation's comparison: its stack
// form operator, whether it jumps when the comparison does not hold, and
// whether its right operand is a register.
var regJumpCmp = [256]struct {
	op              bytecode.Op
	not, reg, upval bool
}{
	bytecode.RJLtU: {bytecode.OpLt, false, false, true}, bytecode.RJNLtU: {bytecode.OpLt, true, false, true},
	bytecode.RJLeU: {bytecode.OpLe, false, false, true}, bytecode.RJNLeU: {bytecode.OpLe, true, false, true},
	bytecode.RJLt: {bytecode.OpLt, false, true, false}, bytecode.RJNLt: {bytecode.OpLt, true, true, false},
	bytecode.RJLe: {bytecode.OpLe, false, true, false}, bytecode.RJNLe: {bytecode.OpLe, true, true, false},
	bytecode.RJGt: {bytecode.OpGt, false, true, false}, bytecode.RJNGt: {bytecode.OpGt, true, true, false},
	bytecode.RJGe: {bytecode.OpGe, false, true, false}, bytecode.RJNGe: {bytecode.OpGe, true, true, false},
	bytecode.RJLtI: {bytecode.OpLt, false, false, false}, bytecode.RJNLtI: {bytecode.OpLt, true, false, false},
	bytecode.RJLeI: {bytecode.OpLe, false, false, false}, bytecode.RJNLeI: {bytecode.OpLe, true, false, false},
	bytecode.RJGtI: {bytecode.OpGt, false, false, false}, bytecode.RJNGtI: {bytecode.OpGt, true, false, false},
	bytecode.RJGeI: {bytecode.OpGe, false, false, false}, bytecode.RJNGeI: {bytecode.OpGe, true, false, false},
	bytecode.RJEq: {bytecode.OpEq, false, true, false}, bytecode.RJNe: {bytecode.OpEq, true, true, false},
	bytecode.RJEqI: {bytecode.OpEq, false, false, false}, bytecode.RJNeI: {bytecode.OpEq, true, false, false},
	bytecode.RJNull: {bytecode.OpEq, false, false, false}, bytecode.RJNotNull: {bytecode.OpEq, true, false, false},
	// A step-and-branch's, its partner's.
	bytecode.RStepJLt: {bytecode.OpLt, false, true, false}, bytecode.RStepJLe: {bytecode.OpLe, false, true, false},
	bytecode.RStepJLtI: {bytecode.OpLt, false, false, false}, bytecode.RStepJGtI: {bytecode.OpGt, false, false, false},
	bytecode.RStepJGeI: {bytecode.OpGe, false, false, false}, bytecode.RStepJLeU: {bytecode.OpLe, false, false, true},
}

// regConstruct is new_w: new callee with the argc arguments of the window
// at base, whose site's cache is calls[site] (none where the site is past
// calls). A base constructor of this realm with register code of the
// form's own layout -- a function's or a class's -- runs in the window as
// a register frame, its object made as constructWithTarget makes it -- its
// prototype, its room, the root its objects start from -- and the room it
// came to need noted. Once its objects' room is settled (the root
// tracked), the site's cache is made the constructor's
// (regCallConstruct), which the native handler enters itself, its object
// made by Go with no exit (nativeNew). Anything else is constructed as
// construct constructs it.
func (r *Runtime) regConstruct(at *closure, site uint16, callee Value, base, argc int) (Value, error) {
	var calls []regCallCache
	if at != nil {
		calls = at.regCalls
	}
	args := r.stack[base+2 : base+2+argc : base+2+argc]
	if !callee.IsObject() {
		return r.construct(callee, args)
	}
	o := callee.Object()
	fd := r.objFn(o)
	// Whether the site's cache holds this constructor already, from an
	// earlier construction: then none of the work below that fills it
	// is done again, as none was before the native handler had a cache.
	noted := false
	if uint(site) < uint(len(calls)) {
		e := &calls[site]
		noted = e.callee == o && e.kind == regCallConstruct && fd != nil && fd.closure != nil && e.rc == fd.closure.reg
	}
	// regCtorBase, in line: asked at every construction of the Go table's.
	if fd == nil || fd.closure == nil || fd.bound || fd.ctorKind != ctorBase || fd.closure.realm != r.Realm ||
		r.proxyOf(o) != nil || fd.extra != nil && !regCtorScopesOK(fd) {
		if !noted && fd != nil && fd.ctorKind == ctorDerived && uint(site) < uint(len(calls)) {
			if cl, rc, ok := r.regCtorEntered(o, fd); ok {
				// A derived class's, which the native handler enters with
				// its this binding (nativeNew); its construction here is
				// construct's, as before. One of a built-in makes no
				// object (regCallCache's unmade).
				r.regCtorNote(at, site, o, cl, rc)
				calls[site].unmade = r.extendsNative(o)
			}
		}
		if argc == 0 && fd != nil && fd.native != nil && r.meter == nil {
			// new Map(), which needs no frame.
			if m := r.newCollection(o); m != 0 {
				return Obj(m), nil
			}
		}
		if r.below == belowOpen && fd != nil && fd.native != nil && fd.planned && fd.ctorKind != ctorNone && !fd.bound && fd.realm == r.Realm {
			return r.constructOpen(o, fd, args)
		}
		return r.construct(callee, args)
	}
	cl := fd.closure
	if jitBuilt && cl.jitEnters && cl.reg != nil {
		// The link the owned handlers' bridge enters its code by from now
		// on, as nativeJITCall gives it to a call's callee: a base
		// constructor, whose frame a construction's entry makes whole.
		r.jitBridgeLink(cl, cl.reg)
	}
	if jitBuilt && cl.jitEnters && cl.reg != nil && r.jitBLTierOn() {
		// Its baseline budget spent: the tier's check, which a
		// construction that makes no frame (leafForward) would not reach;
		// none for a function whose register code is not made yet.
		r.jitRegScopedTier(cl, cl.reg)
	}
	if leafKind(cl) == bytecode.LeafForward {
		// What hands its arguments on, the construction answers without a
		// frame (leafForward); the native handler enters it with one,
		// whose apply_args it makes too, once its objects' room is
		// settled.
		if !noted && uint(site) < uint(len(calls)) {
			if p := r.objGetOwnVisible(o, atomPrototype); p.ok() && p.flags()&propAccessor == 0 && p.value().IsObject() {
				if root := r.shapes.ctorRoot(o, fd, p.value().Object()); root == nil || root.tracked() {
					if ecl, rc, ok := r.regCtorEntered(o, fd); ok {
						r.regCtorNote(at, site, o, ecl, rc)
					}
				}
			}
		}
		return r.construct(callee, args)
	}
	rc := cl.reg
	if rc == nil {
		rc = r.regOf(cl)
	}
	if rc == nil || !rc.wide || rc.suspends || cl.fn.HasDirectEval {
		return r.construct(callee, args)
	}
	var protoVal Value
	var err error
	if p := r.objGetOwnVisible(o, atomPrototype); p.ok() && p.flags()&propAccessor == 0 {
		protoVal = p.value()
	} else if protoVal, err = r.getProp(o, atomPrototype, Obj(o)); err != nil {
		return Undefined, err
	}
	var proto Object
	if protoVal.IsObject() {
		proto = protoVal.Object()
	} else if proto, err = r.protoForNewTarget(o, r.proto.object); err != nil {
		return Undefined, err
	}
	root := r.shapes.ctorRoot(o, fd, proto)
	if !noted && uint(site) < uint(len(calls)) && (root == nil || root.tracked()) {
		// Its objects' room settled: the site's to construct with from now
		// on.
		r.regCtorNote(at, site, o, cl, rc)
	}
	obj := r.newOrdinary(fd, root, proto, root.roomFor(fd))
	this := Obj(obj)
	if leaf := leafKind(cl); leaf != bytecode.LeafNone && leaf != bytecode.LeafPure {
		// A body that only stores its parameters in this, without a frame
		// where leafCall can.
		if _, done := r.leafCall(cl, obj, args); done {
			root.noteBuilt(fd, int(r.objValn(obj)))
			return this, nil
		}
	}
	r.stack[base+1] = this
	if argc > int(rc.keep) && !rc.args {
		// As regCallSlow keeps a call's.
		r.regKeepWindow(base, int(rc.keep), argc)
	}
	// The object made is its frame's this, in the window, which is nobody else's as long
	// as it runs: a construction gives its frame up to no tail call (regTailGives).
	res, err := r.regEnterW(o, cl, rc, base, argc, args, Obj(o))
	if err != nil {
		return Undefined, err
	}
	root.noteBuilt(fd, int(r.objValn(obj)))
	if res.IsObject() {
		return res, nil
	}
	return this, nil
}

// constructOpen is regConstruct's construction by the built-in o of this realm where
// the levels below are open, for one that asks whether they are (saysOpen): as
// constructNative makes it, of new.target itself.
//
//go:noinline
func (r *Runtime) constructOpen(o Object, fd *funcData, args []Value) (Value, error) {
	if err := r.pushNativeFrame(o, Undefined, args, Obj(o)); err != nil {
		return Undefined, err
	}
	b, saved := r.below, r.usedNewTargetProto
	r.sayHost(o)
	v, err := r.callNative(fd, Undefined, args)
	r.below, r.usedNewTargetProto = b, saved
	r.frameDepth--
	if r.meter != nil && err == nil {
		err = r.chargeResult(v)
	}
	if err == nil && !v.IsObject() {
		v = Obj(r.newObj(r.proto.object, ClassObject)) // as constructNative
	}
	return v, err
}

// regCtorNote makes the cache of at's new_w site the construction's with o, of
// closure cl and register code rc (regCallConstruct), written only where
// it holds something else: a construction the native handler leaves to Go
// passes here each time, and the three pointers' stores, barriers and all,
// had been made at every one.
func (r *Runtime) regCtorNote(at *closure, site uint16, o Object, cl *closure, rc *regCode) {
	e := &at.regCalls[site]
	if e.callee != o || e.cl != cl || e.rc != rc || e.kind != regCallConstruct {
		if !at.regCallsYoung {
			r.regCallsHold(at.closureCode)
		}
		*e = regCallCache{callee: o, cl: cl, rc: rc, kind: regCallConstruct}
	}
}

// regCtorBase reports whether o, of funcData fd with a closure, is a base
// constructor regConstruct runs as a register frame: a function's or a
// base class's of this realm, neither bound nor a proxy's target, with no
// with or eval scope of its surroundings to establish, which runFD's frames
// would have. regConstruct, which the Go table's loop calls for every
// construction, spells the same test out in line.
func (r *Runtime) regCtorBase(o Object, fd *funcData) bool {
	return !fd.bound && fd.ctorKind == ctorBase && fd.closure.realm == r.Realm && r.objClass(o) != ClassProxy &&
		(fd.extra == nil || regCtorScopesOK(fd))
}

// regCtorScopesOK reports whether fd's side fields leave a constructor of
// it nothing to establish but its this (regCtorBase): no arrow's this, no
// with or eval scope of its surroundings.
func regCtorScopesOK(fd *funcData) bool {
	x := fd.extra
	return !fd.arrow && x.lexThisRef == nil && len(x.with()) == 0 && x.evalVars() == 0
}

// regCtorEntered is the closure and register code of o, of funcData fd,
// where a construction with it, or a super() calling it, is entered as a
// register frame with nothing to establish but its this, its this binding
// for a derived class's, and its new.target: a constructor of this realm,
// a base one (regCtorBase) or a derived class's, with no with or eval
// scope, of the form's own layout, neither suspending nor with a direct
// eval. ok is false for anything else.
func (r *Runtime) regCtorEntered(o Object, fd *funcData) (cl *closure, rc *regCode, ok bool) {
	if fd.closure == nil {
		return nil, nil, false
	}
	switch fd.ctorKind {
	case ctorBase:
		if !r.regCtorBase(o, fd) {
			return nil, nil, false
		}
	case ctorDerived:
		if fd.bound || fd.closure.realm != r.Realm || r.proxyOf(o) != nil || fd.extra != nil {
			return nil, nil, false
		}
	default:
		return nil, nil, false
	}
	cl = fd.closure
	if rc = cl.reg; rc == nil {
		rc = r.regOf(cl)
		if rc != nil && rc.rc.Leaf != bytecode.LeafNone && !fd.planned {
			// A leaf's code, compiled at its first call, is entered at
			// once from then on (planCall), as any other closure's
			// register code makes.
			planCall(fd)
		}
	}
	if rc == nil || !rc.wide || rc.suspends || cl.fn.HasDirectEval {
		return nil, nil, false
	}
	return cl, rc, true
}

// regCtorThis is the object a construction with e's callee, of funcData
// fd, a constructor its site's cache holds (regCallConstruct), is made:
// of the callee's prototype, its own data property holding an object, and
// of its root, whose room is settled (tracked) where it is a base
// constructor's, as regConstruct and constructWithTarget make it; or nil,
// the construction then regConstruct's, which reads the prototype however
// it is and notes the room an object came to need. The entry's this, which
// a construction has no use for, remembers where the callee's shape keeps
// prototype -- the shape in ref, the slot in num -- so that a construction
// reads the slot by one compare; the value is read afresh, so that one
// assigned takes effect, and a shape remembered is changed in place by
// nothing (remember). at is the template whose cache e is, nil for none.
func (r *Runtime) regCtorThis(at *closureCode, e *regCallCache, fd *funcData) Object {
	o := e.callee
	var p Value
	if s := r.objShape(o); s != nil && s == e.protoShape {
		p = r.objVals(o)[e.protoIdx]
	} else {
		own := r.objGetOwnVisible(o, atomPrototype)
		if !own.ok() || own.flags()&propAccessor != 0 {
			return 0
		}
		p = own.value()
		if i := r.objFindOwn(o, atomPrototype); i >= 0 && s != nil && !s.loose &&
			s.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) == 0 {
			if at != nil && !at.regCallsYoung {
				r.regCallsHold(at)
			}
			e.protoShape, e.protoIdx = remember(s), i
		}
	}
	if !p.IsObject() {
		return 0
	}
	proto := p.Object()
	root := r.shapes.ctorRoot(o, fd, proto)
	var obj Object
	if root != nil {
		if root.tracked() {
			if fd.closure.sharedProtos {
				obj = r.newRoomyObject(root, ClassObject, int(root.slack))
			}
		} else if fd.ctorKind != ctorDerived {
			return 0
		} else {
			root.noteBuilt(fd, 0)
		}
	}
	if obj == 0 {
		obj = r.newOrdinary(fd, root, proto, root.roomFor(fd))
	}
	if obj != 0 && root != nil && root.tracked() && fd.ctorKind != ctorDerived && e.protoShape != nil &&
		r.objFlags(proto)&(objPolyProto|objProtoMet) == objProtoMet &&
		r.objShape(proto) != nil && r.objShape(proto).unique && root.recordID != 0 {
		room := int(root.slack)
		if room <= 0 {
			room = 3
		}
		if room <= maxBlockRoom && r.objShape(obj) == root {
			cf := e.ctor
			var direct uint8
			needsInit := e.rc != nil && (len(e.rc.initPlan) > 0 || e.rc.fwdKind == fwdApply)
			if !needsInit {
				if leaf := leafKind(fd.closure); leaf == bytecode.LeafNone || leaf == bytecode.LeafPure || leaf == bytecode.LeafForward {
					direct = r.ctorDirect(e.rc)
				}
			}
			if cf == nil || cf.proto != proto || cf.root != root {
				cf = &ctorFast{
					root:        remember(root),
					proto:       proto,
					room:        uint8(room),
					enterDirect: direct,
				}
				e.ctor = cf
				if at != nil && !at.regCallsYoung {
					r.regCallsHold(at)
				}
			} else {
				cf.room = uint8(room)
				if cf.initN == 0 && (!needsInit || cf.initTries >= 2) {
					cf.enterDirect = direct
					if needsInit {
						if leaf := leafKind(fd.closure); leaf == bytecode.LeafNone || leaf == bytecode.LeafPure || leaf == bytecode.LeafForward {
							cf.enterDirect = r.ctorDirect(e.rc)
						}
					}
				}
			}
		}
	}
	return obj
}

// regThisBinding is the this binding of a derived constructor's frame,
// cl's with register code rc, that a construction or a super() enters at
// the runtime's depth now, holding this, as regRunFD makes it: the
// runtime's cell for the depth where nothing keeps it past the frame
// (cellThis), which the frame's end clears (regEndThisRef).
func (r *Runtime) regThisBinding(rc *regCode, this Value) *thisBinding {
	if !rc.cellThis {
		return &thisBinding{value: this}
	}
	d := r.frameDepth
	if d >= len(r.thisCells) {
		r.thisCells = make([]thisBinding, d+d/2+16)
	}
	b := &r.thisCells[d]
	*b = thisBinding{value: this}
	return b
}

// regEndThisRef ends the this binding of nf, a derived constructor's frame
// of register code rc the native code entered, as regRunFD ends one: the
// runtime's cell lets go of the object, and the frame of the binding.
func regEndThisRef(nf *frame, rc *regCode) {
	if rc.cellThis {
		nf.thisRef.value = Undefined
	}
	nf.thisRef = nil
}

// regAddProp is add_prop's slow path: the property read as get_prop
// reads it, b added, and the sum stored as set_prop stores it, through the
// site's entry, which the store fills.
func (r *Runtime) regAddProp(cl *closure, c *regCode, pc int, w bytecode.RInstr, obj, b Value) error {
	name := cl.names[c.siteName[w.C()]]
	cur, err := r.getValueProp(obj, name)
	if err != nil {
		return err
	}
	var sum Value
	if w.X() != 0 {
		sum, err = r.regStep(cur, b.Number())
	} else {
		sum, err = r.add(cur, b)
	}
	if err != nil {
		return err
	}
	if r.jitOn() && sum.IsBigInt() {
		if !b.IsBigInt() {
			b = cur // a step's
		}
		r.regBigOf(c, pc, cur, b, sum)
	}
	if obj.IsObject() {
		ic := &cl.ic[w.C()]
		learns := r.jitLearnsNow()
		err := r.setPropCached(ic, obj.Object(), name, sum, cl.fn.Strict)
		r.regFilled(cl, learns)
		return err
	}
	return r.setValueProp(obj, name, sum, cl.fn.Strict)
}

// regAddIndex is add_index's slow path: the key converted once, as
// key_of_base converts it, the element read, b added as + adds or, for an
// update, stepped as ++ steps, and the sum stored, at store, the stack
// instruction whose position the store's errors take.
func (r *Runtime) regAddIndex(f *frame, c *regCode, pc int, obj, key, b Value, update bool) error {
	if !key.IsString() && !key.IsNumber() && !key.IsSymbol() {
		if obj.IsNullish() {
			return r.throwTypeError("cannot read property of %s", r.describe(obj))
		}
		k, err := r.toPropertyKey(key)
		if err != nil {
			return err
		}
		key = r.keyToValue(k)
	}
	cur, err := r.getIndexed(obj, key)
	if err != nil {
		return err
	}
	var sum Value
	if update {
		sum, err = r.regStep(cur, b.Number())
	} else {
		sum, err = r.add(cur, b)
	}
	if err != nil {
		return err
	}
	if r.jitOn() && sum.IsBigInt() {
		if !b.IsBigInt() {
			b = cur // a step's
		}
		r.regBigOf(c, pc, cur, b, sum)
		r.jitElemUpdateSeen(f.cl, pc, obj)
	}
	f.pc = c.rc.Aux[pc] + 1
	return r.setIndexed(obj, key, sum, f.cl.fn.Strict)
}

// regThrow lends a Thrown to an exception its direct caller will catch.
func (r *Runtime) regThrow(v Value) *Thrown {
	t := r.caught
	if t == nil {
		t = &Thrown{local: true}
	} else {
		r.caught = nil
	}
	t.Value = v
	return t
}

// regIn is key in obj.
func (r *Runtime) regIn(key, obj Value) (Value, error) {
	if !obj.IsObject() {
		return Undefined, r.throwTypeError("the right operand of \"in\" must be an object")
	}
	// An index straight to its walk; a name to the cache, then to its walk,
	// which remembers the answer there (hasCached).
	o := obj.Object()
	if key.IsNumber() {
		f := key.Number()
		if i := uint32(f); float64(i) == f && i < atomIndexTag {
			if has, ok := hasIndexQuick(r, o, i); ok {
				return Bool(has), nil
			}
		}
	} else if has, ok := hasCached(r, key, o); ok {
		return Bool(has), nil
	} else if has, ok := hasQuick(r, key, o); ok {
		return Bool(has), nil
	}
	var n propertyName
	if err := r.toPropertyName(key, &n); err != nil {
		return Undefined, err
	}
	k, known := r.keyFor(obj.Object(), &n)
	if !known {
		return False, nil
	}
	has, err := r.hasPropErr(obj.Object(), k)
	return Bool(has), err
}

// regDelete is delete obj[key], delete_prop.
func (r *Runtime) regDelete(obj, key Value, strict bool) (Value, error) {
	if obj.IsNullish() {
		return Undefined, r.throwTypeError("cannot delete a property of %s", r.describe(obj))
	}
	var n propertyName
	if err := r.toPropertyName(key, &n); err != nil {
		return Undefined, err
	}
	if !obj.IsObject() {
		var err error
		if obj, err = toObjectValue(r, obj); err != nil {
			return Undefined, err
		}
	}
	k, has := r.keyFor(obj.Object(), &n)
	if !has {
		return True, nil
	}
	ok, err := r.deleteProp(obj.Object(), k, strict)
	return Bool(ok), err
}

// regThrowDeadZone is the ReferenceError of a read of a binding in its dead
// zone, at the check at pc.
// next is the pc after the read's.
func (r *Runtime) regThrowDeadZone(f *frame, c *regCode, next int) error {
	pc := next - 1
	f.pc = uint32(pc) + 1
	return r.throwReferenceError("cannot access %q before initialization", f.cl.fn.Locals[regNameIdx(c, pc, regAt(c.code, pc).B())].Name)
}

// regGetGlobal is get_global's slow path: the global's read, then the
// layout of the global object the site found the slot in noted,
// for the loop's check.
func (r *Runtime) regGetGlobal(f *frame, cl *closure, c *regCode, pc int, w bytecode.RInstr) (Value, error) {
	at := regNameIdx(c, pc, w.B())
	v, err := r.getGlobalAt(f, cl, at, uint32(w.C()))
	if err == nil {
		if name := cl.names[at]; r.lexShadows(name) {
			r.regNoteGlobalLex(f, cl, w.C(), name, false)
		} else {
			r.regNoteGlobal(cl, w.C(), name, false)
		}
	}
	return v, err
}

// regSetGlobal is set_global's, or set_global_strict's, slow path.
func (r *Runtime) regSetGlobal(f *frame, cl *closure, c *regCode, pc int, w bytecode.RInstr, v Value) error {
	at := regNameIdx(c, pc, w.B())
	var err error
	strict := cl.fn.Strict || w.X()&bytecode.RMarkStrict != 0
	if w.X()&bytecode.RSetGlobalAsk != 0 {
		err = r.setGlobalStrict(f, cl, at, uint32(w.C()), v, strict)
	} else {
		err = r.setGlobalIn(f, cl, at, uint32(w.C()), v, strict)
	}
	if err == nil {
		if name := cl.names[at]; r.lexShadows(name) {
			r.regNoteGlobalLex(f, cl, w.C(), name, true)
		} else {
			r.regNoteGlobal(cl, w.C(), name, true)
		}
	}
	return err
}

// regNoteGlobalLex is regNoteGlobal's of a name a script-level lexical
// binding has (lexShadows), which getGlobalAt reads in globalLex: the
// site's slot the binding's, at the global epoch, where it is
// initialized -- out of its dead zone for good -- and, for a write, not a
// constant, in a frame whose scope is the realm's global one with no
// variables of a direct eval in front of it. globalLex's table is only
// appended to, and no binding of it is declared again, so that the slot
// is the binding's for good: the epoch is the one rhGetGlobal checks of
// the global object's sites, which it reads either of; otherwise the site
// stays Go's.
func (r *Runtime) regNoteGlobalLex(f *frame, cl *closure, site uint16, name Atom, write bool) {
	if site == 0 {
		return
	}
	if cl.regEpochs == nil {
		r.newRegEpochs(cl.closureCode, len(cl.ic))
	}
	cl.regEpochs[site] = 0
	lex := r.globalLex
	if f.evalVars != 0 || !r.isGlobalScope(cl.scope()) || r.objShape(lex) == nil {
		return
	}
	i := r.objFindOwn(lex, name)
	if i < 0 {
		return
	}
	mask := propAccessor | propPrivate | propDeleted | propUninit
	want := propFlags(0)
	if write {
		mask |= propWritable
		want = propWritable
	}
	if r.objShape(lex).keys[i].flags&mask != want || r.objVals(lex)[i].IsUninitialized() {
		return
	}
	s := &cl.ic[site]
	s.idx = i
	r.cacheGlobal(s, lex)
	cl.regEpochs[site] = r.shapes.globalEpoch + 1
	if jitBuilt && write && !r.globalVaries(lex, name) {
		// As regNoteGlobal's.
		cl.regEpochs[site] = -cl.regEpochs[site]
	}
}

// regNoteGlobal remembers, at global site site of cl's code, the global
// epoch it found name's binding it may read or write in place at: a plain data
// property of the global object -- a writable one for a write -- of a
// layout of its own, which no script-level lexical binding shadows. While
// the epoch is what it was, nothing of that has changed (shapeTree's
// globalEpoch): the global object's table has only been appended to and no
// lexical binding of a name it has declared (declareGlobalLex). The epoch
// is kept as one more than it is, so that a site never filled is never
// current.
func (r *Runtime) regNoteGlobal(cl *closure, site uint16, name Atom, write bool) {
	if site == 0 {
		// No site (regcomp's site16): the entry serves any name, which
		// Go checks of it at each access.
		return
	}
	if cl.regEpochs == nil {
		r.newRegEpochs(cl.closureCode, len(cl.ic))
	}
	cl.regEpochs[site] = 0
	s := &cl.ic[site]
	env := s.p1
	if env == 0 || env != cl.scope() || s.idx < 0 || int(s.idx) >= int(r.objValn(env)) || r.objShape(env) == nil {
		// The scope is another object than the site found the name in where
		// its realm has become a context since (Contextify).
		return
	}
	sh := r.objShape(env)
	if r.objFlags(env)&objGlobalBindings == 0 || !sh.unique || sh.loose || sh.tree != r.shapes {
		return
	}
	p := sh.keys[s.idx]
	if p.key != name || r.lexShadows(name) {
		return
	}
	mask := propAccessor | propPrivate | propDeleted | propUninit
	want := propFlags(0)
	if write {
		mask |= propWritable
		want = propWritable
	}
	if p.flags&mask == want {
		cl.regEpochs[site] = r.shapes.globalEpoch + 1
		if jitBuilt && write && !r.globalVaries(env, name) {
			// A constant binding, whose value the site compares, and whose
			// next one Go writes (globalCells).
			cl.regEpochs[site] = -cl.regEpochs[site]
		}
	}
}

// regFilled tells the tier that a cache of cl's function learned
// something -- a shape, a holder, that the site gives up -- since learns
// was r's count of learnings (jitLearnsNow), read before the fill: the
// change is counted as cl's, and the budget's raise for it from now
// (jitICChanged). A fill with what the cache held before is none.
func (r *Runtime) regFilled(cl *closure, learns uint32) {
	if jitBuilt && r.jitLearnsNow() != learns {
		r.jitICChanged(cl, learns)
	}
}

// regGetProp is get_prop's slow path.
func (r *Runtime) regGetProp(cl *closure, c *regCode, w bytecode.RInstr, obj Value) (Value, error) {
	site := w.C()
	name := cl.names[c.siteName[site]]
	if obj.IsObject() {
		o := obj.Object()
		ic := &cl.ic[site]
		if r.objClass(o) == ClassFunction && r.objSynthesizes(o, name) {
			if v, ok := r.ownNameAt(cl, ic, o, name); ok {
				return v, nil
			}
		}
		learns := r.jitLearnsNow()
		// A plain own property of a small table, remembered for the loop's
		// check of the next object of its layout (ownScan).
		if v, ok := r.ownScan(ic, o, name); ok {
			r.regFilled(cl, learns)
			return v, nil
		}
		v, ok, err := r.cachedGet(ic, o, name)
		r.regFilled(cl, learns)
		if ok {
			return v, err
		}
	}
	return r.siteValueProp(obj, name)
}

// regGetMethod is get_prop_this's slow path.
func (r *Runtime) regGetMethod(cl *closure, c *regCode, w bytecode.RInstr, obj Value) (Value, error) {
	site := w.C()
	name := cl.names[c.siteName[site]]
	if obj.IsObject() {
		ic := &cl.ic[site]
		if o := obj.Object(); r.objClass(o) == ClassFunction && r.objSynthesizes(o, name) {
			if v, ok := r.ownNameAt(cl, ic, o, name); ok {
				return v, nil
			}
		}
		learns := r.jitLearnsNow()
		if v, ok := r.ownScan(ic, obj.Object(), name); ok {
			r.regFilled(cl, learns)
			return v, nil
		}
		v, ok := r.cachedProp(ic, obj.Object(), name)
		r.regFilled(cl, learns)
		if ok {
			return v, nil
		}
	} else {
		// A string's or a number's method, from the cache of its
		// prototype's data properties that primData fills: s.indexOf,
		// n.toString.
		var p Object
		if obj.IsString() {
			p = r.proto.str
		} else if obj.IsNumber() {
			p = r.proto.number
		}
		if e := &r.primProps[name&63]; p != 0 && e.key == name && e.proto == p && e.shape == r.objShape(p) {
			if verifyShapes {
				r.checkShape(p)
			}
			return r.objVals(p)[e.idx], nil
		}
	}
	return r.siteValueProp(obj, name)
}

// regSetProp is set_prop's slow path.
func (r *Runtime) regSetProp(cl *closure, c *regCode, w bytecode.RInstr, obj, v Value) error {
	site := w.C()
	name := cl.names[c.siteName[site]]
	if obj.IsObject() {
		ic := &cl.ic[site]
		learns := r.jitLearnsNow()
		err := r.setPropCached(ic, obj.Object(), name, v, cl.fn.Strict)
		r.regFilled(cl, learns)
		return err
	}
	if jitBuilt && r.jitOn() && !obj.IsNullish() {
		// A primitive's property written, which the site remembers for
		// the code compiled for it (jitNotePrimWrite).
		cl.ic[site].jitNotePrimWrite()
	}
	return r.setValueProp(obj, name, v, cl.fn.Strict)
}

// regDefineField is define_field.
func (r *Runtime) regDefineField(cl *closure, name Atom, obj, v Value) error {
	if !obj.IsObject() {
		return nil
	}
	// An index is the record's (ordelems.go), which defineOwnProp gives it.
	if o := obj.Object(); r.objClass(o) == ClassObject && r.objFlags(o)&objExtensible != 0 && !name.IsIndex() {
		if next := r.objTransition(o, name, propDefault); next != nil {
			r.objAppendTransition(o, v, markProgram(next))
			return nil
		}
	}
	err := r.defineOwnProp(obj.Object(), name, v, propDefault)
	markProgram(r.objShape(obj.Object()))
	return err
}

// regNewObject is new_object, at pc of cl's register code.
func (r *Runtime) regNewObject(cl *closure, w bytecode.RInstr, pc int) Object {
	// With the room the site's objects came to need (outgrowProps learns
	// it on a site's own root), where the literal says less: of the
	// realm's root for {}, the room the site learned (literalkeys.go).
	if int(w.B()) >= literalMapCacheSize {
		return literalOwnTable[struct{}](r, int(w.B()))
	}
	ic := &cl.ic[w.C()]
	fresh := ic.shape == noShape
	if fresh {
		if w.B() == 0 {
			keyEmptySite[struct{}](r, ic)
		} else if w.X() != 0 {
			keyObjectSite[struct{}](r, cl, pc, ic)
		}
	}
	root := r.shapes.siteRoot(ic, r.proto.object)
	if fresh {
		cl.siteLearned(ic, siteHeld{})
	}
	m := int(w.B())
	if root != nil && int(root.slack) > m {
		m = int(root.slack)
	}
	if root == nil {
		return r.newShapedLiteral(r.rootFor(ClassObject, r.proto.object), ClassObject, m)
	}
	if root.rootClass == emptyRootClass {
		// {}: the room its site learned of its own objects, for names and
		// for a record of their index keys (literalkeys.go).
		if ic.fills != 0 {
			return siteMake[struct{}](r, ic, root, m)
		}
		return r.newShapedRecord(root, ClassObject, max(m, emptySiteNames(ic)), siteRecord(ic))
	}
	if ic.idx&siteRecNone != 0 {
		// A site a sample of which had no record: the room the literal and
		// its root say.
		return r.newShapedLiteral(root, ClassObject, m)
	}
	return siteObject[struct{}](r, ic, root, m)
}

// A register frame's regKind (frame's, whose comment says who writes it and
// who may read it): what a stack trace reads of the frame where the heap
// frame's this and newTarget are not written.
const (
	// regFrameCall is rhCallW's frame: its this is its window's second
	// register, and it is no construct.
	regFrameCall = 1 + iota
	// regFrameEnter is regEnterW's: its this is its window's, its
	// new.target the frame's.
	regFrameEnter
	// regFrameThrough is regFrameEnter of a frame Go makes of a native
	// level called through Function.prototype.call, WithNodeQuirks: the
	// caller's instruction counts its receiver too, which f.arguments leaves
	// out (regLegacyCount). It keeps no arguments and is no construction's.
	// Before regFrameGenStep, from which on the call handlers' return takes
	// a frame's kind for one it does not end.
	regFrameThrough
	// regFrameAwaitJob is an async function's, resumed by its await's
	// job from the job queue, its this and new.target the frame's
	// (regColdGen).
	regFrameAwaitJob
	// regFrameGenStep is a generator's, a for-of's step the native code
	// entered itself (the iter_next handler), its this and new.target the
	// frame's: a yield, a return or a throw ends the step
	// (nativeGenEnd), not its caller's call.
	regFrameGenStep
	// regFrameConstruct is a construction's the native code entered
	// itself (new_w's handler): regEnterW's frame, its new.target the
	// frame's, whose return gives its this, register 1, where it returns
	// what is not an object; a derived class's has its this binding too,
	// which its end lets go of.
	regFrameConstruct
	// regFrameSuper is a super()'s call of the parent constructor the
	// native code entered itself (super_call's handler): a construction's
	// of the derived constructor's object and new.target, whose return
	// binds the caller's this (superBind), which Go makes.
	regFrameSuper
)

// regFrameThis is the this and new.target of register frame f, for a stack
// trace.
func (r *Runtime) regFrameThis(f *frame) (this, newTarget Value) {
	if f.regKind == regFrameAwaitJob || f.regKind == regFrameGenStep {
		return f.this, f.newTarget
	}
	this = r.stack[f.base+1]
	newTarget = Undefined
	if f.regKind == regFrameEnter || f.regKind == regFrameThrough || f.regKind == regFrameConstruct || f.regKind == regFrameSuper {
		newTarget = f.newTarget
	}
	return this, newTarget
}

// directCatch recognizes a direct window call
// whose caller has a handler at the recorded instruction: the frame below f
// is the one f's frame record names, by its closure and window, at a call.
// A level of optimized code's call (jitIn) records the code of its run's
// frame for the call's address, not the call's: the caller where the level
// is the run's own, whose window the record names, while a native callee's
// level, or a callee inlined, has a frame of its own window below f.
func (r *Runtime) directCatch(f *frame) bool {
	if f.regKind != regFrameCall || r.frameDepth < 2 || f.base < bytecode.RFrameRecRegs {
		return false
	}
	caller := r.frameAt(r.frameDepth - 2)
	cl := caller.cl
	if cl == nil || cl.reg == nil || cl.regTyped != nil || len(cl.reg.rc.Handlers) == 0 {
		return false
	}
	pc := int(caller.pc) - 1
	c := cl.reg
	if uint(pc) >= uint(len(c.rc.Code)) {
		return false
	}
	switch regAt(c.code, pc).Op() {
	case bytecode.RCallW, bytecode.RCallMW:
		if c.rc.HandlerAt(pc) == nil {
			return false
		}
		rec := regWindow(r.stack, f.base-bytecode.RFrameRecRegs)
		if rec[1] == Int(int(cl.recordID)) &&
			rec[2] == Int(pc) &&
			rec[3] == Int(caller.base-int(c.locals)) {
			return true
		}
		at := uintptr(c.code) + uintptr(pc)*8
		if jitBuilt && jitLevelsRecord(uintptr(rec[0])) {
			at = uintptr(c.code)
		}
		return rec[0] != 0 &&
			uintptr(rec[1]) == uintptr(unsafe.Pointer(cl)) &&
			uintptr(rec[2]) == at &&
			uintptr(rec[3]) == uintptr(unsafe.Pointer(regWindow(r.stack, caller.base-int(c.locals))))
	}
	return false
}
