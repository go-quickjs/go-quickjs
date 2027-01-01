package vm

import (
	"errors"
	"fmt"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The register interpreter's tail calls (tail_call_w and
// tail_call_method_w; docs/register-interpreter.md, "Frames and calls"),
// in a file that sorts after the package's others but the layout lock's
// last pad: what only a tail call runs moves none of the call path's code.
// regPlan and the direct entry of a function with tail calls are here too:
// with the call path grown by the tail calls' checks of its errors, 192
// bytes, its 192 bytes leave the slow path, regIn, regNative and runReg where
// they were before tail calls (weak_map_set, has_own_method_hit and
// array_in 5 to 9% slower at every placement there).

// regCallEnd is regCall's end in an error: where its frame ended in a tail
// call (errTailCall), the chain the call starts made by regTailLoop,
// unless the loop called it (tailLoopDepth). A direct register entry also
// finishes its tail calls here, after closing its frame (regDirectTail).
//
//go:noinline
func (r *Runtime) regCallEnd(v Value, err error) (Value, error) {
	if err == errTailCall && r.tailLoopDepth != r.frameDepth {
		return r.regTailLoop()
	}
	return v, err
}

// regTailLoop is the loop over the calls a chain of frames ended in
// (errTailCall), each made in place of the last at this depth.
//
//go:noinline
func (r *Runtime) regTailLoop() (Value, error) {
	saved := r.tailLoopDepth
	r.tailLoopDepth = r.frameDepth
	defer func() { r.tailLoopDepth = saved }()
	v, err := Undefined, errTailCall
	for err == errTailCall {
		tc := r.pendingTail
		r.pendingTail = tailCall{}
		// A bound function is resolved to its target here, as run's
		// tailTarget resolves it: called through the built-in, each would
		// make its call a level deeper.
		_, this, args, o, ok, terr := r.tailTarget(tc) // gcroot: the callee is compiled: its frame has them before it runs
		switch {
		case terr != nil:
			return Undefined, terr
		case ok:
			v, err = r.regCall(Obj(o), this, args)
		default:
			v, err = r.regCall(tc.callee, tc.this, tc.args)
		}
	}
	return v, err
}

// regMissEnd is regCallMiss's end of a call that ended in an error, which
// it returns: where the callee's frame, entered by regEnterW, was given to
// a callee in place (errRegRestart), the frame -- the one past the top, as
// regEnterW left it -- run again, and where it ended in a tail call
// (errTailCall), the call made, its value written to the stack at dst.
//
//go:noinline
func (r *Runtime) regMissEnd(err error, dst int) error {
	if err == errRegRestart {
		u := uint(r.frameDepth)
		return r.regCallWEnd(&r.frames[u/frameBlockSize][u%frameBlockSize], regFrameEnter, err, r.stackTop, dst)
	}
	return r.regCallWEnd(nil, 0, err, 0, dst)
}

// regTailRest is the call a register frame, gone, ended in (errTailCall,
// r.pendingTail), made where the frame's caller would have had its value:
// by regCall, whose loop makes every later call of the chain in place.
func (r *Runtime) regTailRest() (Value, error) {
	if givenRunCheck != nil {
		givenRunCheck(r)
	}
	tc := r.pendingTail
	r.pendingTail = tailCall{}
	return r.regCall(tc.callee, tc.this, tc.args)
}

// regDirectTail enters a direct callback whose frame may be replaced or
// given up by a tail call. The entry closes its frame first; a replacement
// is reopened in the same slot, and a pending call is consumed here unless
// regTailLoop already owns the chain at this depth.
func (r *Runtime) regDirectTail(o Object, cl *closure, c *regCode, base, m int, args []Value) (Value, error) {
	var v Value
	var err error
	if r.nodeQuirks {
		v, err = r.regDirectLegacy(o, cl, c, base, m, args)
	} else {
		v, err = r.regEnterW(o, cl, c, base, m, args, Undefined)
	}
	return r.regTailEntryEnd(v, err, base)
}

// regTailEntryEnd finishes a direct or retained callback's tail
// completion, after its entry closed the frame. A retained callback keeps
// its original window reserved between calls, even if a tail replacement
// used a larger one.
func (r *Runtime) regTailEntryEnd(v Value, err error, saved int) (Value, error) {
	if err == errRegRestart {
		v, err = r.regRerun(r.frameAt(r.frameDepth), regFrameEnter, saved)
	}
	r.stackTop = saved
	if err != nil {
		return r.regCallEnd(v, err)
	}
	return v, nil
}

// regTailCallW is tail_call_w and tail_call_method_w: call_w and
// call_method_w in tail position. Once the stack is tailCallDepth deep, the
// frame f, an ordinary call's, is given to the callee in place
// (regTailInPlace, errRegRestart) or given up (regTail, errTailCall), the
// error the frame ends with, and its run counted as ended there
// (regTickTail); otherwise, or where neither can be, the call is call_w's
// (rhCallW), whose return the frame makes after it, and it reports false.
//
//go:noinline
func (r *Runtime) regTailCallW(f *frame, c *regCode, pc int, w bytecode.RInstr, wb int) (error, bool) {
	f.pc = uint32(pc) + 1
	cl := f.cl
	cc := cl.closureCode
	r.regTailRecordCall(cl, c, w, wb)
	if r.regTailInPlace(f, c, w, wb) {
		r.regTickTailAt(cc, pc)
		r.regTailRan(cl, c, w)
		return errRegRestart, true
	}
	if r.regTail(f, w, wb) {
		r.regTickTailAt(cc, pc)
		r.regTailRan(cl, c, w)
		return errTailCall, true
	}
	return nil, false
}

// regTailRecordCall records the callee of a deep tail call into cl's call-site
// cache, matching what regCallSlow records for shallow calls so the JIT sees
// built-in leaves, intrinsics, Function.prototype.call targets, and JS callees
// even for functions only ever reached past tailCallDepth. Only the JIT reads
// what it records -- a call in tail position that deep is made in place
// (regTailInPlace), past the site's cache -- so a build without it records
// nothing.
func (r *Runtime) regTailRecordCall(cl *closure, c *regCode, w bytecode.RInstr, wb int) {
	if !jitBuilt || c.typed || c.rc.CallSites == 0 || uint(w.C()) >= uint(c.rc.CallSites) {
		return
	}
	base := wb + int(w.A())
	if base >= len(r.stack) {
		return
	}
	callee := r.stack[base]
	if !callee.IsObject() {
		return
	}
	o := callee.Object()
	if cl.regCalls == nil {
		r.regCallsMake(cl, c)
	}
	if !cl.regCallsYoung {
		r.regCallsHold(cl.closureCode)
	}
	e := &cl.regCalls[w.C()]
	if w.Op().MethodCall() && o == r.callFn {
		if int(w.X()) < 1 || base+1 >= len(r.stack) || !r.stack[base+1].IsObject() {
			return
		}
		ro := r.stack[base+1].Object()
		if e.callee == ro && e.kind&regCallThrough != 0 {
			return
		}
		rfd := r.objFn(ro)
		switch {
		case rfd == nil || rfd.bound:
			return
		case rfd.native != nil:
			if (rfd.realm == nil || rfd.realm == r.Realm) && ro != r.callFn {
				*e = regCallCache{callee: ro, kind: regCallNative | regCallThrough}
			}
		case rfd.closure != nil && !legacyKept(r.nodeQuirks, rfd.closure.fn, rfd.closure.reg):
			rcl, rrc, kind, this, enter := r.regCallKind(ro, rfd, true, c)
			if enter && kind != 0 && !regTypedCross(rrc, c) {
				e.callee, e.cl, e.rc, e.this, e.kind = ro, rcl, rrc, this, kind|regCallThrough
			}
		}
		return
	}
	if e.callee == o && e.kind != 0 && e.kind&regCallThrough == 0 {
		return
	}
	fd := r.objFn(o)
	if fd == nil || fd.bound {
		return
	}
	if fd.closure != nil {
		tcl, trc, kind, this, _ := r.regCallKind(o, fd, w.Op().MethodCall(), c)
		if kind != 0 {
			regCacheCallee(e, o, tcl, trc, this, kind, c)
		}
		return
	}
	if fd.native != nil && (fd.realm == nil || fd.realm == r.Realm) && o != r.callFn {
		// As regCallSlow caches a built-in, Function.prototype.call
		// itself never one: its site's calls are regCallThrough's.
		*e = regCallCache{callee: o, kind: regCallNative}
	}
}

// regCallWEnd is regCallW's end of a frame nf, of kind kind, that ended
// in an error,
// which it returns, the frame closed and the stack's top saved again;
// where the frame was given to a callee in place (errRegRestart), the
// frame run again, and where it ended in a tail call (errTailCall), the
// call made, its value written to the stack at dst.
//
//go:noinline
func (r *Runtime) regCallWEnd(nf *frame, kind uint8, err error, saved, dst int) error {
	var v Value
	if err == errRegRestart {
		v, err = r.regRerun(nf, kind, saved)
	}
	if err == errTailCall {
		v, err = r.regTailRest()
	}
	if err != nil {
		return err
	}
	r.stack[dst] = v
	return nil
}

// regRerun runs again frame f, of kind kind, which its caller has closed
// and whose stack top was saved, where a tail call has given it to a callee
// in place (regTailTo): opened again at the same depth with the callee's
// registers, run by regRestartRun, and closed.
func (r *Runtime) regRerun(f *frame, kind uint8, saved int) (Value, error) {
	r.frameDepth++
	if top := f.base + int(r.regRestart.numRegs); top > r.stackTop {
		r.stackTop = top
		if top > r.stackHigh {
			r.stackHigh = top
		}
	}
	f.regKind = kind
	v, err := r.regRestartRun(f)
	f.regKind = 0
	r.frameDepth--
	r.stackTop = saved
	return v, err
}

// errRegRestart is how a call in tail position tells runReg's caller that
// its frame is now the callee's (regTailInPlace), to run from its first
// instruction with r.regRestart's code (regRestartRun): the loop leaves
// through its fail tail, which regCatch leaves to the caller.
//
// regRestartRun runs frame f again with the code a tail call gave it, as
// many times as its tail calls give it another. Each is a call, counted
// for the host's interrupt as regEnterW counts one: a loop of calls in
// tail position is stopped as a loop is. Code with native code is run in
// it, as regEnterW runs a call's (jitRegEnter): a recursion through calls
// in tail position deeper than tailCallDepth had run in the interpreter
// from there on, its functions' native code never entered.
//
//go:noinline
func (r *Runtime) regRestartRun(f *frame) (Value, error) {
	v, err := Undefined, errRegRestart
	for err == errRegRestart {
		if givenRunCheck != nil {
			givenRunCheck(r)
		}
		rc := r.regRestart
		r.regRestart = nil
		if r.interruptCounter--; r.interruptCounter <= 0 {
			if err = r.checkInterruptNow(); err != nil {
				break
			}
			r.checkedSafepoint()
		}
		if jitBuilt && f.cl.jitEnters && f.cl.reg == rc {
			v, err = r.jitRegEnter(f, f.cl, rc, f.base-int(rc.locals), 0)
			continue
		}
		v, err = r.runReg(f, rc, 0)
	}
	// The captures of the code the frame was given, which its caller
	// closes only by the first code's.
	if len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
	}
	return v, err
}

var errRegRestart = errors.New("register frame restarted")

// givenRunCheck, which the package's tests set, checks as Go runs a frame a
// call in tail position gave to another function, or makes the call a frame
// ended in, that no native loop names a frame whose state is not its own.
var givenRunCheck func(r *Runtime)

// regTailInPlace is a call in tail position, the stack deep, of a function
// of this realm whose register code is of the form's own layout and needs
// nothing of its surroundings: the frame f, regCallW's or regEnterW's, an
// ordinary call's, its arguments kept nowhere, becomes the callee's -- its
// captured bindings closed, the arguments moved to the parameters, the
// rest of the bindings undefined -- with no unwinding and no frame made.
// It reports whether it did.
func (r *Runtime) regTailInPlace(f *frame, c *regCode, w bytecode.RInstr, wb int) bool {
	win := regWindow(r.stack, wb+int(w.A()))
	if !win[0].IsObject() {
		return false
	}
	o := win[0].Object()
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound || fd.native != nil || fd.closure.realm != r.Realm {
		return false
	}
	cl := fd.closure
	rc := cl.reg
	if rc == nil {
		rc = r.regOf(cl)
	}
	if rc == nil || isClassConstructorKind(cl.fn.Kind) {
		return false
	}
	this := Undefined
	if w.Op().MethodCall() {
		this = win[1]
	}
	if x := fd.extra; x != nil {
		if !fd.arrow || x.lexThisRef != nil || x.rare != nil {
			return false
		}
		this = r.arrowThis(o)
	} else if rc.coerceThis && !this.IsObject() {
		if !this.IsNullish() {
			return false
		}
		this = r.globalThis
	}
	return r.regTailTo(f, w, wb, o, cl, rc, this)
}

// regTailTo is regTailInPlace's frame given to o, of closure cl and
// register code rc, called with this, which its caller has found.
func (r *Runtime) regTailTo(f *frame, w bytecode.RInstr, wb int, o Object, cl *closure, rc *regCode, this Value) bool {
	if !r.regTailGives(f, cl, rc) {
		return false
	}
	base := f.base
	if len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
		f.openUpvalues = f.openUpvalues[:0]
	}
	argc := min(int(w.X()), int(rc.params))
	src := wb + int(w.A()) + 2
	nw := regWindow(r.stack, base)
	copy(r.stack[base+2:base+2+argc], r.stack[src:src+argc])
	nw[0], nw[1] = Obj(o), this
	for i := min(argc, int(rc.params)); i < int(rc.params+rc.inits); i++ {
		nw[2+i] = Undefined
	}
	if top := base + int(rc.numRegs); top > r.stackTop {
		r.stackTop = top
		if top > r.stackHigh {
			r.stackHigh = top
		}
	}
	// The frame's call, an instruction of the giver's code, is under way:
	// the state the frame is run by, the Go handlers' or a native loop's,
	// is made the callee's as it ends, where its loop goes on with the
	// frame (regRestartRun, nativeRestart, nativeRestartDeep) or ends it
	// for Go to run the callee's native code (nativeRestartEnds).
	r.regGive(f, o, cl, rc, base-int(rc.locals), nil)
	f.this, f.pc = this, 0
	if rc.newTarget {
		f.newTarget = Undefined
	}
	r.regRestart = rc
	return true
}

// regGive gives frame f, one Go has made, to function o, of closure cl
// and register code rc, in place, its window at wb: the one way a made
// frame comes to run another function's code -- the interpreter's call
// in tail position (regTailTo), the optimizing tier's by Go
// (jitRegTailTo), Go's take of a level whose frame native code gave away
// (jitBridgeFrame). Where n, a native context, has f for its top frame
// and no instruction of the giver's is under way on it, its state of the
// frame is made the callee's with it (nativeGiven); the interpreter's
// give, made by such an instruction, passes none, its loop making the
// state the callee's as the instruction ends. What a frame is made with
// as it is pushed is not a give; TestFrameGivesGoThroughRegGive holds
// the package to it.
func (r *Runtime) regGive(f *frame, o Object, cl *closure, rc *regCode, wb int, n *nativeCtx) {
	f.cl, f.callee = cl, o
	if n != nil && n.nf == uintptr(unsafe.Pointer(f)) {
		r.nativeGiven(n, f, cl, rc, wb)
	}
}

// regTailGives reports whether frame f may be given in place to closure
// cl, of register code rc, by a call in tail position (regTailTo, and
// native code's, jitRegTailTo): an ordinary call's frame -- rhCallW's,
// which has no new.target whatever its record holds, as rhCallW writes it
// only for a callee that reads it, or regEnterW's of no construction --
// that shares no derived constructor's this, keeps no arguments and has
// no with or eval scope, to strict register code of the form's own layout
// that keeps no arguments and does not suspend, with room on the stack.
// A sloppy callee is given a frame of its own: its f.arguments reads its
// count from its caller's instruction (regLegacyArgs).
func (r *Runtime) regTailGives(f *frame, cl *closure, rc *regCode) bool {
	return (f.regKind == regFrameCall || f.regKind == regFrameEnter && f.newTarget.IsUndefined()) &&
		f.thisRef == nil && f.args == nil && f.withScopes == nil && f.evalVars == 0 &&
		rc.wide && !rc.suspends && !rc.args && rc.locals == 0 && cl.fn.Strict && r.windowRoom(f.base+int(rc.numRegs))
}

// regTail is call_w or call_method_w of a call in tail position once the
// stack is tailCallDepth deep: the frame f, an ordinary call's, is given up,
// its loop leaving with errTailCall and the call pending (r.pendingTail),
// its arguments copied out of the window the callee's frame may reuse. It
// reports false where f is a construct's or shares a derived constructor's
// this, whose call is made the ordinary way.
func (r *Runtime) regTail(f *frame, w bytecode.RInstr, wb int) bool {
	switch f.regKind {
	case regFrameCall:
	default:
		// regEnterW's, regCall's, or a frame runFD made, whose loop leaves
		// with errTailCall.
		if !f.newTarget.IsUndefined() || f.thisRef != nil {
			return false
		}
	}
	win := regWindow(r.stack, wb+int(w.A()))
	this := Undefined
	if w.Op().MethodCall() {
		this = win[1]
	}
	r.pendingTail = tailCall{callee: win[0], this: this, args: append([]Value(nil), win[2:2+int(w.X())]...)}
	return true
}

// regPlan gives a closure of a template with register code of the form's
// own layout that code as its regCall, where nothing of its surroundings
// but an arrow's this is to establish, so that callDirect -- a built-in's
// callback, the interpreter's call -- enters the register code at once.
// An arrow's this is the one it captured, which regCall and regDirect give
// it.
func regPlan(fd *funcData) {
	if fd.regCall != nil || fd.bound || fd.native != nil || fd.closure == nil {
		return
	}
	c := (*regCode)(atomic.LoadPointer(&fd.closure.fn.VMCode))
	if c == nil || !c.wide || c.suspends {
		return
	}
	if isClassConstructorKind(fd.closure.fn.Kind) {
		// A class's constructor is only constructed, which construct and
		// runFD make: a call throws, and a derived one's this is bound.
		return
	}
	if fd.closure.fn.HasDirectEval {
		// A frame with a scope of its own for the eval's variables,
		// which runFD makes.
		return
	}
	if x := fd.extra; x != nil && (!fd.arrow || x.lexThisRef != nil || x.rare != nil) {
		return
	}
	regBindPlan(fd, c)
	fd.regCall = c
}

// planCall decides, once after a call that has built its function's
// register code, whether calls of fd's function enter the code at once
// (regPlan). A pure body's do too, as those of a closure register code
// makes always had: a built-in calling it runs the code the JIT learns
// from. A call from inside another pure body is still evaluated frameless
// (pureInvoke).
func planCall(fd *funcData) {
	cl := fd.closure
	fn := cl.fn
	if atomic.LoadPointer(&fn.VMCode) == nil {
		return
	}
	fd.planned = true
	regPlan(fd)
}

// regKeepWindow keeps the arguments from parameter params (regCode.keep)
// of the register frame about to be made at base with argc arguments,
// which its bindings or a closure's stores may overwrite in its window, for
// f.arguments (regLegacyArgs), which only WithNodeQuirks has: at the
// frame's depth, with the frame's base and callee, which regLegacyArgs
// checks, in a slice of the runtime's that the next such call at that
// depth reuses. Only a call with more arguments than parameters pays for
// it: regCallW and regCallSlow call it past one compare. A built-in's
// callback (regDirect) keeps all of them, the built-in's
// (regDirectLegacy).
//
//go:noinline
func (r *Runtime) regKeepWindow(base, params, argc int) {
	if !r.nodeQuirks {
		// No f.arguments to read them.
		return
	}
	d := r.frameDepth
	for len(r.regExtras) <= d {
		r.regExtras = append(r.regExtras, regExtra{})
	}
	e := &r.regExtras[d]
	e.base, e.callee, e.all = base, 0, false
	if v := r.stack[base]; v.IsObject() {
		e.callee = v.Object()
	}
	e.vals = append(e.vals[:0], r.stack[base+2+params:base+2+argc]...)
}

// A regExtra is what regKeepWindow kept of a call: the arguments past the
// parameters of the frame at base with callee; or, all set, every argument
// regDirectLegacy's call passed.
type regExtra struct {
	base   int
	callee Object
	vals   []Value
	all    bool
}

// regDirectLegacy is regDirect's entry of a frame under WithNodeQuirks,
// where f.arguments reads a sloppy function's arguments: a built-in's
// callback, a call through call, apply or a bound function, a tail call
// made by a frame given up -- whose caller's instruction, if any, is not
// the call's. It keeps every argument the call passed at the frame's depth,
// with its base and callee, which regLegacyArgs checks, until the frame
// returns.
//
//go:noinline
func (r *Runtime) regDirectLegacy(o Object, cl *closure, c *regCode, base, m int, args []Value) (Value, error) {
	if !legacyKept(true, cl.fn, c) {
		// No f.arguments, or the arguments kept in the frame's args.
		return r.regEnterW(o, cl, c, base, m, args, Undefined)
	}
	d := r.frameDepth
	for len(r.regExtras) <= d {
		r.regExtras = append(r.regExtras, regExtra{})
	}
	e := &r.regExtras[d]
	e.base, e.callee, e.all = base, o, true
	e.vals = append(e.vals[:0], args...)
	v, err := r.regEnterW(o, cl, c, base, m, args, Undefined)
	if e := &r.regExtras[d]; e.all && e.base == base && e.callee == o {
		clear(e.vals)
		e.vals, e.callee, e.all = e.vals[:0], 0, false
	}
	return v, err
}

// regScopedLegacy is regDirectLegacy for a frame regRunFD enters: every
// argument kept for f.arguments (regLegacyArgs) while the frame runs.
func (r *Runtime) regScopedLegacy(o Object, cl *closure, c *regCode, base, m int, args []Value, newTarget Value, thisRef *thisBinding, with []Object, evalVars Object) (Value, error) {
	if !legacyKept(true, cl.fn, c) {
		return r.regEnterScoped(o, cl, c, base, m, args, newTarget, thisRef, with, evalVars)
	}
	d := r.frameDepth
	for len(r.regExtras) <= d {
		r.regExtras = append(r.regExtras, regExtra{})
	}
	e := &r.regExtras[d]
	e.base, e.callee, e.all = base, o, true
	e.vals = append(e.vals[:0], args...)
	v, err := r.regEnterScoped(o, cl, c, base, m, args, newTarget, thisRef, with, evalVars)
	if e := &r.regExtras[d]; e.all && e.base == base && e.callee == o {
		clear(e.vals)
		e.vals, e.callee, e.all = e.vals[:0], 0, false
	}
	return v, err
}

// regExtrasLetGo lets go of the arguments regKeepWindow kept for calls that
// have returned, deeper than any frame now (clearReturnedFrames), keeping
// the slices' room.
func (r *Runtime) regExtrasLetGo() {
	for i := r.frameDepth; i < len(r.regExtras); i++ {
		e := &r.regExtras[i]
		clear(e.vals[:cap(e.vals)])
		e.vals, e.callee, e.all = e.vals[:0], 0, false
	}
}

// regLegacyArgs is the arguments f.arguments reads of register frame f, at
// depth i, made by regCallW or regEnterW, which keep no slice of them, or a
// construction's: the count from its caller's instruction (regLegacyCount),
// the parameters from the window, and the arguments past those the window
// keeps (regCode.keep) from what regKeepWindow kept. A frame
// regDirectLegacy entered has every argument kept, and one native code
// entered for an apply its caller's (regLegacyApplied). Of any, a parameter
// kept in the frame alone is read as it is now (legacyReadsNow). It reports
// false where neither says how many there were.
func (r *Runtime) regLegacyArgs(i int, f *frame) ([]Value, bool) {
	c := f.cl.reg
	if c == nil {
		return nil, false
	}
	if c.args {
		// It keeps its arguments itself, and has none: it was given none,
		// whatever the instruction counts.
		return nil, true
	}
	var kept []Value
	all := false
	if i < len(r.regExtras) {
		if e := &r.regExtras[i]; e.base == f.base && e.callee == f.callee {
			kept, all = e.vals, e.all
		}
	}
	var args []Value
	if all {
		args = append(args, kept...)
	} else if applied, ok := r.regLegacyApplied(i); ok {
		args = append(args, applied...)
	} else {
		argc := r.regLegacyCount(i, f)
		if argc < 0 {
			return nil, false
		}
		args = make([]Value, argc)
		in := min(argc, int(c.keep))
		copy(args, r.stack[f.base+2:f.base+2+in])
		n := copy(args[in:], kept)
		for k := in + n; k < argc; k++ {
			args[k] = Undefined
		}
	}
	for k := 0; k < len(args) && k < int(c.params); k++ {
		if legacyReadsNow(f.cl.fn, k) {
			args[k] = r.stack[f.base+2+k]
		}
	}
	return args, true
}

// regLegacyApplied is the arguments of the frame at depth i where native code
// called it as its caller handed on its own, g.apply(x, arguments)
// (apply_args): the caller's, which its frame has as they were passed. Native
// code makes such a call only where no assignment to a parameter would show in
// them (compile's ForwardsNatively); Go makes any other, and keeps them.
func (r *Runtime) regLegacyApplied(i int) ([]Value, bool) {
	c, pc := r.regLegacyCaller(i)
	if c == nil || regAt(c.code, pc).Op() != bytecode.RApplyArgs {
		return nil, false
	}
	caller := r.frameAt(i - 1)
	if fn := caller.cl.fn; verifyWindows && fn.MappedArguments && fn.ParamCount > 0 && fn.AssignsParams {
		panic("vm: Go's call of an apply_args kept no arguments for f.arguments")
	}
	return caller.args, true
}

// regLegacyCaller is the register code of the caller of the frame at depth i
// and the instruction its pc is past, which is where a call sets it; or nil.
func (r *Runtime) regLegacyCaller(i int) (*regCode, int) {
	if i == 0 {
		return nil, 0
	}
	caller := r.frameAt(i - 1)
	if caller.cl == nil || caller.cl.reg == nil || caller.pc == 0 || int(caller.pc-1) >= len(caller.cl.reg.rc.Code) {
		return nil, 0
	}
	return caller.cl.reg, int(caller.pc - 1)
}

// regConverts reports whether op is an operator or a comparison that converts
// its operands to primitives, which native code may have its routine make
// (compile's Operate, and a branch's comparison): one whose instruction does
// nothing else that calls a function.
func regConverts(op bytecode.ROp) bool {
	switch op {
	case bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBin, bytecode.RAppend,
		bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr,
		bytecode.RAddI, bytecode.RSubI, bytecode.RMulI,
		bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI,
		bytecode.RAddI32, bytecode.RSubI32, bytecode.RAddII32,
		bytecode.RUnary, bytecode.RInc, bytecode.RDec, bytecode.RPostInc, bytecode.RPostDec,
		bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe,
		bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI, bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI,
		bytecode.RJLtU, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU,
		bytecode.RJEq, bytecode.RJNe, bytecode.RJEqI, bytecode.RJNeI,
		bytecode.RStepJLt, bytecode.RStepJLe, bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI, bytecode.RStepJLeU:
		return true
	}
	return false
}

// regLegacyCount is how many arguments the caller of the frame at depth i
// passed it, by the one instruction of the caller's register code its pc is
// past: a call's or a construction's own count, for a derived class's
// constructor that passes its arguments on theirs, a setter's one, and a
// getter's, a conversion's (regConverts) and an iterator's methods' none. A built-in whose callback
// has no arguments kept is one native code makes a loop of, which passes as
// many as it is said to (jitLoopPasses). It is -1 where the caller is
// neither or the instruction is none of these: every other call has its
// arguments kept, or the verifier's build panics.
//
// A frame called through Function.prototype.call (regFrameThrough) was
// given one less than the instruction counts, which is call's receiver.
func (r *Runtime) regLegacyCount(i int, f *frame) int {
	c, pc := r.regLegacyCaller(i)
	if c == nil {
		if i == 0 || r.frameAt(i-1).cl != nil {
			return -1
		}
		n := -1
		if caller := r.frameAt(i - 1); caller.callee != 0 {
			if re := r.frameRealm(caller); re != nil {
				n = re.jitLoopPasses(caller.callee)
			}
		}
		if verifyWindows && n < 0 {
			panic("vm: a built-in's call of a function kept no arguments for f.arguments")
		}
		return n
	}
	switch w := regAt(c.code, pc); w.Op() {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RNewW:
		n := int(w.X())
		if f.regKind == regFrameThrough {
			n = max(n-1, 0)
		}
		return n
	case bytecode.RSuperCall:
		return int(w.B())
	case bytecode.RSuperForward:
		return len(r.frameAt(i - 1).args)
	case bytecode.RSetProp, bytecode.RAddProp, bytecode.RAddPropI:
		// A setter's, native code's call (jitRegFeedback's accessorAt):
		// Go's keeps them. An addition's read it leaves to Go.
		return 1
	case bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetMethodW, bytecode.RGetIndex:
		// A getter's, native code's call.
		return 0
	case bytecode.RForOfStart, bytecode.RIterNext, bytecode.RIterStep, bytecode.RIterClose:
		// The iterable's Symbol.iterator, its iterator's next or return, native
		// code's call (the JIT's protocolSites): Go's keeps them.
		return 0
	default:
		if regConverts(w.Op()) {
			// An operand's valueOf or toString, the comparison's routine's
			// call (nativegen's jitCompare). Symbol.toPrimitive, which is
			// given a hint, it leaves to Go (jitCmpFindWay).
			return 0
		}
		if verifyWindows {
			panic(fmt.Sprintf("vm: the call of a function at %v kept no arguments for f.arguments", w.Op()))
		}
		return -1
	}
}
