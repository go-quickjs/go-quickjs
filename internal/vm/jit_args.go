//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Register callees that keep their arguments (regCode's args), inlined with
// their call's arguments (jitRegFeedback's Inline, forwardInline): one that
// reads them by index and counts them alone (jitRegReadsArguments) reads
// the call's (ssa.InlineSite's ReadsArguments), and one that hands them on,
// f.apply(x, arguments) (jitRegForwards), is inlined with them (Arguments),
// its apply_args the call of f with them, f inlined in its turn (Forward).
// The frame Go makes of such a callee's level at an exit inside it is given
// the arguments from its caller's call's window, or from the frame that
// forwarded them (jitRegInlineArgs).

// jitRegReadsArguments reports whether cl's register code keeps its
// arguments only to read them by index and count them (args_index,
// args_len): no arguments object made (arguments), none handed on
// (apply_args), no rest parameter, and no parameter a sloppy function's
// object would alias. A closure no call ran yet, a template of one its
// maker makes (madeInline), is asked by its function's register code, which
// its first call gets.
func jitRegReadsArguments(cl *closure) bool {
	rc := cl.fn.RegCode()
	if cl.reg != nil {
		rc = cl.reg.rc
	}
	if rc == nil || !(rc.UsesArguments || rc.ForwardsArguments) || rc.KeepsArgs || cl.fn.MappedArguments && cl.fn.ParamCount > 0 {
		return false
	}
	for _, w := range rc.Code {
		switch w.Op() {
		case bytecode.RArguments, bytecode.RApplyArgs:
			return false
		}
	}
	return true
}

// jitRegForwards reports whether cl's register code hands its arguments on,
// f.apply(x, arguments) (apply_args), as they were given (compile's
// ForwardsNatively), and makes no arguments object: what reads them besides
// reads them by index and counts them, of no parameter an object would
// alias.
func jitRegForwards(cl *closure) bool {
	c := cl.reg
	if c == nil || !c.args || c.rc.KeepsArgs || !jitcompile.ForwardsNatively(cl.fn) {
		return false
	}
	forwards, reads := false, false
	for _, w := range c.rc.Code {
		switch w.Op() {
		case bytecode.RArguments:
			return false
		case bytecode.RApplyArgs:
			forwards = true
		case bytecode.RArgsIndex:
			reads = true
		}
	}
	return forwards && !(reads && cl.fn.MappedArguments && cl.fn.ParamCount > 0)
}

// jitRegForwardTarget is the function the apply_args at register pc rpc of
// cl's code hands its arguments to, inlined where cl is with argc of them:
// for a construction of ctor, k of this.k.apply(this, arguments), a data
// property of ctor's prototype; else the one function cl's own code learned
// it calls there, its forwards settled (jitRegForwardSeen); else, for a
// construction, f as the read of it finds it now (jitRegForwardGuess). A
// plain call is never inlined for a guess: the forwarder's closures a call
// meets each hand their arguments to a function of their own --
// forward_poly's four -- and inlined for the f of the one the call's cache
// held, the call left native code at three turns in four. A function native
// callers may call, of cl's realm and scope; or nil.
func (r *Runtime) jitRegForwardTarget(cl *closure, ctor Object, rpc, argc int) Object {
	c := cl.reg
	if c == nil || rpc >= len(c.rc.Code) || c.rc.Code[rpc].Op() != bytecode.RApplyArgs || r.applyFn == 0 {
		return 0
	}
	var t Object
	w := c.rc.Code[rpc]
	if ctor != 0 && rpc >= 3 {
		if get := c.rc.Code[rpc-3]; get.Op() == bytecode.RGetProp && get.A() == w.B() && get.B() == 1 {
			// this.k, found on the construction's prototype.
			if key, ok := jitRegSiteName(cl, c.rc, int(get.C())); ok {
				if p := r.objGetOwnVisible(ctor, atomPrototype); p.ok() && p.flags()&propAccessor == 0 && p.value().IsObject() {
					if m := r.objGetOwnVisible(p.value().Object(), key); m.ok() && m.flags()&propAccessor == 0 && m.value().IsObject() {
						t = m.value().Object()
					}
				}
			}
		}
	}
	if t == 0 {
		var learned []jitInline
		if l := r.jit.regLearned[r.jitRegKeyOf(cl)]; l != nil && rpc < len(l.callSites) && l.callSites[rpc] == jitCallNative {
			learned = l.nativeCalls
		}
		for _, x := range learned {
			if int(x.pc) != rpc {
				continue
			}
			o := x.object()
			if t != 0 || x.byCode || x.closure() == nil || o == 0 {
				return 0
			}
			t = o
		}
	}
	if t == 0 && ctor != 0 {
		t = r.jitRegForwardGuess(cl, ctor, rpc)
	}
	if t == 0 || !r.jitNativeTargetOf(r.objFn(t), cl, false) {
		return 0
	}
	tc := r.objFn(t).closure
	if tc.fn == cl.fn || tc.reg == nil || tc.reg.rc != tc.fn.RegCode() || !r.jitRegCallable(t, tc, tc.reg, argc) {
		return 0
	}
	return t
}

// jitRegForwardsInline reports whether cl, a forwarding function
// (jitRegForwards), may be inlined with argc arguments of its call, a
// construction's of ctor or, nil, a plain call's: each function it hands
// them on to is known (jitRegForwardTarget) and keeps none of them but to
// read them or hand them on, in its turn, depth levels on.
func (r *Runtime) jitRegForwardsInline(cl *closure, ctor Object, argc, depth int) bool {
	if depth <= 0 || r.jitNoInlined(cl.fn) {
		return false
	}
	any := false
	for rpc, w := range cl.reg.rc.Code {
		if w.Op() != bytecode.RApplyArgs {
			continue
		}
		any = true
		t := r.jitRegForwardTarget(cl, ctor, rpc, argc)
		if t == 0 {
			return false
		}
		tc := r.objFn(t).closure
		if tc.reg.args && !jitRegReadsArguments(tc) && (!jitRegForwards(tc) || !r.jitRegForwardsInline(tc, 0, argc, depth-1)) {
			return false
		}
	}
	return any
}

// jitRegSiteName is the key of property site n of cl's register code rc
// (RegCode's SiteName).
func jitRegSiteName(cl *closure, rc *bytecode.RegCode, n int) (Atom, bool) {
	if n >= len(rc.SiteName) || int(rc.SiteName[n]) >= len(cl.names) {
		return 0, false
	}
	return cl.names[rc.SiteName[n]], true
}

// forwardInline is the call apply_args at the program's instruction pc of
// an inlined forwarding callee (f.fwd) makes: of the function it hands its
// arguments on to (jitRegForwardTarget), inlined with the arguments its own
// call gave it (ssa.InlineSite's Forward) -- one that reads them, so
// (ReadsArguments), one that forwards them in turn, so too (Arguments).
func (f *jitRegFeedback) forwardInline(pc int) (ssa.InlineSite, bool) {
	fb := f.fb
	r := fb.r
	fwd := f.fwd
	rpc := int(f.p.Origin[pc])
	t := r.jitRegForwardTarget(fb.cl, fwd.ctor, rpc, fwd.argc)
	if t == 0 {
		return ssa.InlineSite{}, false
	}
	tc := r.objFn(t).closure
	if tc.fn == fb.keep().fn || r.jitNoInlined(tc.fn) {
		return ssa.InlineSite{}, false
	}
	kind, reads, forwards := jitLowerInline, false, false
	if tc.reg.args {
		switch {
		case jitRegReadsArguments(tc):
			reads = true
		case jitRegForwards(tc) && r.jitRegForwardsInline(tc, 0, fwd.argc, jitInlineDepth):
			kind, forwards = jitLowerForward, true
		default:
			return ssa.InlineSite{}, false
		}
	}
	p, err := r.jitRegLower(tc, tc.reg.rc, kind)
	if err != nil {
		return ssa.InlineSite{}, false
	}
	r.jitRegSeenInlined(fb.keep(), tc)
	k := fb.keep()
	sc := k.scratch
	cfb := r.jitCalleeFeedback(k, tc, t)
	var callee *jitRegFeedback
	if sc != nil {
		pair := sc.newCalleePair()
		pair.fb = cfb
		pair.f = jitRegFeedback{fb: &pair.fb, rc: tc.fn.RegCode(), p: p}
		callee = &pair.f
		if forwards {
			callee.fwd = sc.newForwardFrame()
			*callee.fwd = jitForwardFrame{argc: fwd.argc}
		}
	} else {
		callee = jitRegFeedbackWith(cfb, tc.fn.RegCode(), p)
		if forwards {
			callee.fwd = &jitForwardFrame{argc: fwd.argc}
		}
	}
	k.holders = append(k.holders, t, r.applyFn)
	k.inlined = append(k.inlined, tc)
	return ssa.InlineSite{
		Program: p, Feedback: callee, Callee: uintptr(t), Closure: uintptr(unsafe.Pointer(tc)),
		Argc: fwd.argc, Params: 2 + int(tc.reg.params), ThisSlot: -1, Window: true,
		Forward: true, Apply: uintptr(r.applyFn), Arguments: forwards, ReadsArguments: reads,
		Upvalues: jitUpvalueCells(t, tc),
		// x may be a primitive, or undefined, which a sloppy callee's this
		// is coerced from by Go; a construction's is its object.
		Coerce: tc.reg.coerceThis,
	}, true
}

// forwardProperty is the property site of the read at register pc rpc of
// key, of a forwarding constructor's frame (bytecode.LeafForward,
// this.k.apply(this, arguments)) inlined in its construction (f.fwd), known
// from its receiver: this.k, the first read, as an object of the
// construction's pool finds it -- the next its filling makes -- and k's
// apply, the second, as k does (jitRegForwardTarget). Compiled for what the
// forwarder's own cache met -- the classes of every construction it made, a
// library's -- the inlined read left native code at each class it had not
// met, and the construction, once it had left often enough, was made by a
// native call of the forwarder, whose apply_args calls up to jitCallTargets
// methods natively and the rest by Go: RayTrace's IntersectionInfo's
// initialize, by Go at every construction from then on, in some runs.
func (f *jitRegFeedback) forwardProperty(rpc int, key Atom) (ssa.PropertySite, bool) {
	fb := f.fb
	r, cl, rc := fb.r, fb.cl, f.rc
	if cl == nil || rc.Leaf != bytecode.LeafForward || len(rc.Code) < 4 || rpc > 1 {
		return ssa.PropertySite{}, false
	}
	get, apply := rc.Code[0], rc.Code[1]
	if get.Op() != bytecode.RGetProp || get.B() != 1 || apply.Op() != bytecode.RGetProp || apply.B() != get.A() {
		return ssa.PropertySite{}, false
	}
	call := -1
	for i, w := range rc.Code {
		if w.Op() == bytecode.RApplyArgs {
			call = i
			break
		}
	}
	if call < 0 || rc.Code[call].B() != get.A() || rc.Code[call].B()+1 != apply.A() {
		return ssa.PropertySite{}, false
	}
	var recv Object
	if rpc == 0 {
		recv = r.jitPoolObject(f.fwd.ctor)
	} else {
		recv = r.jitRegForwardTarget(cl, f.fwd.ctor, call, f.fwd.argc)
	}
	if recv == 0 {
		return ssa.PropertySite{}, false
	}
	// The cache is the question's alone, which siteOf reads and does not
	// keep: the compile scratch's one, emptied, where it has one.
	var cp *propCache
	if sc := fb.keep().scratch; sc != nil {
		sc.fwdCache = propCache{}
		cp = &sc.fwdCache
	} else {
		cp = new(propCache)
	}
	r.fillScratch(cp, recv, key, false)
	return fb.siteOf(key, false, cp)
}

// jitRegInlineArgs is the arguments of the frame Go makes of an inlined
// callee's level that keeps them (regCode's args), whose caller's code c,
// its window at cwb, made the call at register pc at: those of the call's
// window -- call_w's, call_method_w's, new_w's -- or, for apply_args, the
// arguments of the caller's own frame, args, which it hands on.
func (r *Runtime) jitRegInlineArgs(c *regCode, cwb, at int, args []Value) []Value {
	if at >= len(c.rc.Code) {
		return nil
	}
	switch w := regAt(c.code, at); jitRegCallOp(w.Op()) {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RNewW:
		a := cwb + int(w.A()) + 2
		return append([]Value(nil), r.stack[a:a+int(w.X())]...)
	case bytecode.RApplyArgs:
		return append([]Value(nil), args...)
	}
	return nil
}

// jitInlineArgsAt is a copy of the arguments an inlined callee's frame
// keeps, its window at wb in stack, where args, its context's InlineArgs
// (abi.Context's, ssa's InlineState Args), says they are: 1 plus their
// count, shifted 32 bits, and how far below wb the first is. Nil for none.
func jitInlineArgsAt(stack []Value, wb int, args uint64) []Value {
	n, off := int(args>>32)-1, int(uint32(args))
	if n < 0 || off > wb || wb-off+n > len(stack) {
		return nil
	}
	return append([]Value(nil), stack[wb-off:wb-off+n]...)
}

// jitRegForwardGuess is f of the apply_args at register pc rpc of cl's
// code, f.apply(x, arguments), as the read of f just before it finds it now
// -- a global's, a captured binding's of the constructor ctor: what a
// forwarding construction inlined hands its arguments to, its call inlined,
// which checks it is. Or nil.
func (r *Runtime) jitRegForwardGuess(cl *closure, ctor Object, rpc int) Object {
	rc := cl.reg.rc
	if rpc < 3 {
		return 0
	}
	w, apply, get := rc.Code[rpc], rc.Code[rpc-2], rc.Code[rpc-3]
	if apply.Op() != bytecode.RGetProp || apply.A() != w.B()+1 || apply.B() != w.B() || get.A() != w.B() {
		return 0
	}
	var v Value
	switch get.Op() {
	case bytecode.RGetGlobal:
		i := uint32(get.B())
		if get.B() == bytecode.RNameFar {
			if rpc-3 >= len(rc.FarNames) {
				return 0
			}
			i = rc.FarNames[rpc-3]
		}
		if int(i) >= len(cl.names) {
			return 0
		}
		var ok bool
		if v, ok = r.jitGlobalValue(cl, cl.names[i]); !ok {
			return 0
		}
	case bytecode.RGetUpval, bytecode.RGetUpvalCheck:
		k := int(get.BC())
		caps := r.jitCaptures(cl, ctor)
		if k >= len(caps) || caps[k] == 0 {
			return 0
		}
		v = r.getUpval(caps[k])
	default:
		return 0
	}
	if !v.IsObject() {
		return 0
	}
	return v.Object()
}

// jitRegForwardMade makes, for native code, the apply_args at register pc
// rpc of run's frame, f.apply(x, arguments) of the realm's apply, which the
// code checked, f, apply and x its call's operands (ssa.CallSite's Forward
// of Go): f called with x and the frame's arguments, from the context its
// call or its entry wrote them to (jitForwardEntry) -- or the frame's own
// past what a context holds. What it calls the code learns, to call
// natively once compiled again (jitRegCallSeen).
func (r *Runtime) jitRegForwardMade(ctx *abi.Context, idx int, run jitRegRun, rpc int) bool {
	s := r.jit
	f, c := run.f, run.c
	var argBuf [abi.MaxGoArgs]Value
	var args []Value
	if jitLevelOf(ctx).Live() == 0 && ctx.ViewOf == 0 {
		if in := ctx.Ins(); in != nil {
			switch {
			case in.RootArgc <= uint64(len(in.RootArgs)):
				args = jitRootArgsInto(ctx, argBuf[:], int(in.RootArgc))
			case f.args != nil && len(f.args) == int(in.RootArgc):
				args = f.args
			default:
				return false
			}
		} else {
			return false
		}
	} else {
		switch {
		case ctx.Argc <= uint64(len(ctx.Args)):
			args = r.jitContextArgsInto(ctx, argBuf[:])
		case f.args != nil && len(f.args) == int(ctx.Argc):
			args = f.args
		default:
			return false
		}
	}
	target, this := jitGoArg(ctx, 0), jitGoArg(ctx, 2)
	if run.e != nil && run.e.life != nil {
		run.e.life.ssaStats.goCall(run.own)
	}
	s.goCalls++
	r.noteRegGoCall(run.e, rpc, regAt(c.code, rpc), false, target)
	f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	// A copy: a native call's next call writes the context over.
	i, n := len(r.argStack), len(args)
	r.argStack = append(r.argStack, args...)
	v, err := r.applyCall(target, this, r.argStack[i:i+n:i+n])
	clear(r.argStack[i:])
	r.argStack = r.argStack[:i]
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	if err == nil && r.stopped == nil {
		r.jitRegCallSeenOf(f, c, run.e, rpc, target, true)
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(&run, idx) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(&run, err)}
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitRegApplyFed marks, in an apply_args's byte of its function's lattice
// (jitRegOps), which the feedback dispatcher writes for no apply_args, a
// site whose forwards the interpreter's feedback settled
// (jitRegApplyMet): nothing more is fed there.
const jitRegApplyFed = 1

// jitRegApplyMet is the interpreter's call feedback at the apply_args at
// register pc rpc of f's code c, f.apply(x, arguments) of the realm's
// apply, which calls o: the function apply calls, recorded as the site's
// own, as a call IC records apply's receiver where its target is
// Function.prototype.apply (ic-callable.tq 154-160, CallFeedbackContent's
// kReceiver), which the optimizing compiler calls as the target
// (js-call-reducer.cc 2864-2867, ReduceFunctionPrototypeApply's receiver
// relation turned the target's). It is fed to the forward's settling as a
// call of Go native code makes is (jitRegForwardSeen), so that the
// function's first compile calls the functions it settles on natively and
// a caller may inline the forwarder with its one. Learned only at native
// code's calls of Go, a forward whose function no read just before it
// finds (Box2D's K.b2X.apply(this, arguments), jitRegForwardGuess) was
// Go's at each call of the forwarder's first code until a compile for it
// was due. Fed until the site settles, which its byte then says, and while
// the function has no code that runs, whose calls of Go and exits learn
// the site from then on (jitRegCallSeenOf); on the native handlers alone,
// whose runs record a lattice (jitLatticeMake).
//
//go:noinline
func (r *Runtime) jitRegApplyMet(f *frame, c *regCode, rpc int, o Object) {
	cl := f.cl
	cc := cl.closureCode
	if cc == nil || c == nil || c.typed || cl.reg != c || uint(rpc) >= uint(len(cc.jitRegOps)) || uint(rpc) >= uint(len(c.rc.Code)) ||
		cc.jitRegOps[rpc] != 0 || c.rc.Code[rpc].Op() != bytecode.RApplyArgs {
		return
	}
	e := cc.jitReg
	if e != nil && !e.invalid {
		return
	}
	var tc *closure
	if fd := r.objFn(o); fd != nil && fd.closure != nil {
		// The function, whatever its state: its register code made as the
		// call is about to make it, where it has not run yet. Judged by
		// code it had only once it had run, a forward's first targets --
		// a class library's initializers, met before their first call --
		// were none, and the site was settled as Go's for good: every
		// forward a call of Go, no target compiled for its native caller.
		rc := fd.closure.reg
		if rc == nil {
			rc = r.regOf(fd.closure)
		}
		if rc != nil && r.jitRegCallable(o, fd.closure, rc, 0) {
			tc = fd.closure
		}
	}
	r.jitRegForwardSeen(f, c, e, rpc, o, tc)
	if l := r.jitRegLearnedFor(f, e); l == nil || rpc >= len(l.callSites) || l.callSites[rpc] == jitCallNative || l.callSites[rpc] == jitCallDone {
		cc.jitRegOps[rpc] = jitRegApplyFed
	}
}

// Reads of arguments objects as values -- a callee's returned, one kept in
// a local -- learned as V8's keyed loads and loads of length learn their
// receivers' kinds: an element read whose receiver has been an unmapped
// arguments object's, by an index it has an element at
// (jitRegArgsElemSeen), and a length read whose receiver has been an
// arguments object of the realm's layout (jitRegLengthSeen), are
// marked jitArgsRead in their function's typedReads, which no other read's
// PC is, so that TypedRead and TypedBigRead take it for none, and what
// keeps and carries typedReads keeps and carries it too. Native code reads
// such an element by its cell, as an Array's, and such a length, its own
// data property, from the object's table (ssa.ArgumentsFeedback); a read
// that fails where it is marked is learned as any other receiver's -- the
// element Go's (keyedReads), the length generic. Each had been a call of
// Go, which cost native code more than the interpreter's read:
// microbench's arguments_object ran slower with the JIT than without. An
// element write whose receiver has been such an object, at an index it has
// an element at, is marked the same way (jitRegElemSeen), and native code
// stores over such an element in place, an index it has none at left to
// Go, as V8's keyed store handles an arguments object's elements in
// bounds alone (src/ic/ic.cc:2591-2596, and :2794-2800, which keeps such a
// receiver's store mode kInBounds): each had left native code, Go
// storing it.
const jitArgsRead = 1 << 28

// jitFuncLength marks a get_length whose receiver has been a function, in
// typedReads as jitArgsRead is: native code reads its length where the
// function answers it itself, or from its table, where it is the first
// property (ssa.LengthOfFunction).
const jitFuncLength = 1 << 27

// jitFuncOwnLength marks one marked jitFuncLength too whose first function
// had its length in its table: native code looks there first
// (ssa.LengthOfOwn). Nothing but its size keeps a function's PC below these
// marks; past this one it would say no more than which is asked first.
const jitFuncOwnLength = 1 << 26

// jitArgsElemReadable reports whether o[k] is an unmapped arguments
// object's element, k an index it has a dense element at: what native code
// reads of one (ssa.ArrayOfArguments).
func (r *Runtime) jitArgsElemReadable(o, k Value) bool {
	if !o.IsObject() || !k.IsNumber() {
		return false
	}
	obj := o.Object()
	if r.objClass(obj) != ClassArguments || r.objFlags(obj)&(objMappedArguments|objHasExt) != objHasExt {
		return false
	}
	i := uint32(k.Number())
	elems := r.objElems(obj)
	return float64(i) == k.Number() && uint(i) < uint(len(elems)) && !isHole(elems[i])
}

// jitRegArgsElemSeen learns the element read at register pc rpc, of
// receiver o at key k, in l, as one of an arguments object's
// (jitArgsRead), where it is one native code reads and the read is not
// marked so already. It reports whether it learned it.
func (r *Runtime) jitRegArgsElemSeen(l *jitEntry, rpc int, o, k Value) bool {
	pc := int32(rpc) | jitArgsRead
	if !r.jitArgsElemReadable(o, k) || jitHintHas(l.typedReads, pc, &l.hintSteps) {
		return false
	}
	jitHintInsert(&l.typedReads, pc, &l.hintSteps)
	return true
}

// jitRegLengthSeen learns, at a deoptimization of e's code at register pc
// rpc of c, e's register code or a callee's inlined in it, whose frame's
// window at wb holds the state at the instruction's start, what the
// receiver of a get_length was, where native code reads its length, and
// reports whether the next compile reads what this one did not; the site is
// generic otherwise. Each kind of receiver is learned by itself, whatever
// else the site has met or its function's state has forgotten: an arguments
// object of the realm's layouts by its mark (jitArgsRead), a function by
// its (jitFuncLength), and a plain object whose own length is a number by
// its shape alone, a case of the site's (jitPolySite), up to four. No mark
// says that a site has cases: they go with its function's code
// (regForgotten), the marks stay, and a mark left without them would have
// the next compile made for what the site never met, and the plain object
// it fails at taken for one it knows.
func (r *Runtime) jitRegLengthSeen(l *jitEntry, c *regCode, e *jitRegEntry, wb, rpc int) bool {
	if rpc < 0 || rpc >= len(c.rc.Code) {
		return false
	}
	w := c.rc.Code[rpc]
	if w.Op() != bytecode.RGetLength || wb+int(w.B()) >= len(r.stack) {
		return false
	}
	o := r.stack[wb+int(w.B())]
	if !o.IsObject() {
		return false
	}
	obj := o.Object()
	switch r.objClass(obj) {
	case ClassFunction:
		pc := int32(rpc) | jitFuncLength
		if !r.jitFuncLengthReadable(obj) || jitHintHas(l.typedReads, pc, &l.hintSteps) {
			return false
		}
		jitHintInsert(&l.typedReads, pc, &l.hintSteps)
		if !r.objSynthesizes(obj, atomLength) {
			jitHintInsert(&l.typedReads, int32(rpc)|jitFuncOwnLength, &l.hintSteps)
		}
		return true
	case ClassArguments:
		if sh := r.objShape(obj); !slices.Contains(r.argsLayouts[:], sh) || jitArgsLengthAt(sh) < 0 {
			return false
		}
		pc := int32(rpc) | jitArgsRead
		if jitHintHas(l.typedReads, pc, &l.hintSteps) {
			// Marked already, for the realm's other layout where the realm
			// had made no object of this one yet: code not compiled for it
			// is compiled again, for both. What the whole code keeps
			// answers for the site: this code was compiled after the mark
			// (jitRegDeoptLearn's siteStale), so that its site has every
			// layout the realm had then, and of one made since no site of
			// the code keeps the shape, which no object had.
			return e.keep != nil && !slices.Contains(e.keep.shapes, r.objShape(obj))
		}
		jitHintInsert(&l.typedReads, pc, &l.hintSteps)
		return true
	case ClassObject:
		sh := r.objCacheShape(obj)
		if sh == nil {
			return false
		}
		idx := r.objFindOwn(obj, atomLength)
		if idx < 0 || idx >= sh.n || int(idx) >= int(r.objValn(obj)) ||
			sh.keys[idx].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 ||
			!r.objVals(obj)[idx].IsNumber() {
			return false
		}
		p := jitPolySiteAt(l, rpc)
		for _, cs := range p.cases {
			if cs.shape == sh {
				return false
			}
		}
		if len(p.cases) >= len(ssa.ArgumentsSite{}.Objects) {
			return false
		}
		remember(sh)
		p.length = true
		p.cases = append(p.cases, propCache{shape: sh, idx: idx})
		return true
	}
	return false
}

// jitFuncLengthReadable reports whether native code reads the length of the
// function o (jitFuncLength).
func (r *Runtime) jitFuncLengthReadable(o Object) bool {
	if r.objSynthesizes(o, atomLength) {
		return r.objFn(o) != nil
	}
	i := r.objFindOwn(o, atomLength)
	return i == 0 && r.objShape(o).keys[0].flags&(propAccessor|propDeleted|propPrivate|propUninit) == 0 && r.objValAt(o, 0).IsNumber()
}

// jitArgsLengthAt is where an arguments object of shape s has its length,
// a data property, in its table: -1 where s is an object's own (unique),
// which it changes in place, or has its length elsewhere, or as an
// accessor. An arguments object's shape is loose, no cache's to remember,
// but the realm's layout of them (argsLayouts) is a template its objects
// share, which none changes in place: an object whose keys or their
// attributes change is given a copy of its own first (appendProp,
// layoutChanged), so that an object of the template's shape has its keys.
func jitArgsLengthAt(s *shape) int32 {
	if s == nil || s.unique || s.n == 0 {
		return -1
	}
	if k := s.keys[0]; k.key != atomLength || k.flags&(propAccessor|propDeleted|propPrivate) != 0 {
		return -1
	}
	return 0
}

// ArgumentsRead is ssa.ArgumentsFeedback's (argumentsAt), at the
// program's instruction pc: an element's read or write, or a length's
// read.
func (f *jitRegFeedback) ArgumentsRead(pc int) (ssa.ArgumentsSite, bool) {
	if pc < 0 || pc >= len(f.p.Code) || pc >= len(f.p.Origin) {
		return ssa.ArgumentsSite{}, false
	}
	op := f.p.Code[pc].Op
	if op != ir.ArrayRead && op != ir.ArrayWrite && op != ir.ArrayLength {
		return ssa.ArgumentsSite{}, false
	}
	rpc := int(f.p.Origin[pc])
	if rpc >= len(f.rc.Code) || (op == ir.ArrayLength) != (f.rc.Code[rpc].Op() == bytecode.RGetLength) {
		return ssa.ArgumentsSite{}, false
	}
	return f.argumentsAt(rpc)
}

// argumentsAt is ArgumentsRead's answer of the register code: whether the
// element read or write at register pc rpc is marked as an arguments
// object's (jitArgsRead); or what the get_length there has met beside
// arrays and strings (jitRegLengthSeen): the shapes of the realm's
// arguments objects, unmapped and mapped, that have it as their first
// property (jitArgsLengthAt), where it is marked so, those of the plain
// objects of its cases, and whether it is marked as a function's. The
// shapes are kept with the code.
func (f *jitRegFeedback) argumentsAt(rpc int) (ssa.ArgumentsSite, bool) {
	l := f.fb.e
	if l == nil {
		return ssa.ArgumentsSite{}, false
	}
	length := f.rc.Code[rpc].Op() == bytecode.RGetLength
	args := jitHintHas(l.typedReads, int32(rpc)|jitArgsRead, &l.hintSteps)
	if !length {
		return ssa.ArgumentsSite{}, args
	}
	var site ssa.ArgumentsSite
	site.Function = jitHintHas(l.typedReads, int32(rpc)|jitFuncLength, &l.hintSteps)
	site.FunctionOwn = site.Function && jitHintHas(l.typedReads, int32(rpc)|jitFuncOwnLength, &l.hintSteps)
	met := site.Function
	k := f.fb.keep()
	if p := jitPolyAt(l.poly, rpc); p != nil {
		for i, cs := range p.cases {
			if i >= len(site.Objects) || cs.shape == nil {
				break
			}
			k.shapes = append(k.shapes, cs.shape)
			site.Objects[i] = uintptr(unsafe.Pointer(cs.shape))
			site.Indices[i] = cs.idx
			met = true
		}
	}
	for i, t := range f.fb.r.argsLayouts {
		if !args {
			break
		}
		if t == nil || jitArgsLengthAt(t) < 0 {
			continue
		}
		// Kept for as long as the code is, which compares its address;
		// not remembered, as a cache's shape is: a template is never
		// changed in place.
		k.shapes = append(k.shapes, t)
		site.Shapes[i] = uintptr(unsafe.Pointer(t))
		met = true
	}
	return site, met
}
