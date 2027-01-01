//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Register code's loops of built-ins' calls (README "Array loops"): a call
// of Array.prototype's forEach, reduce, map, filter, some, every, find or
// findIndex, or a typed array's method of those names -- or a sort, its
// comparator inlined (ssa's sortCall) -- that its code's calls of Go have
// made on an array of the realm's, given a closure of the realm's as its
// callback, is made a loop of the code's own by the builder
// (ssa.ForEachSite), its callback called natively: the call learned at its
// call of Go (jitRegForEachSeen), answered by jitRegFeedback's ForEach, and
// a loop that leaves native code finished by Go from its index
// (jitRegLoopLeft), then native code after the call.

// jitRegForEachSeen learns, after Go made the call at register pc rpc of
// f's code e -- call_method_w of argc arguments, callee on recv -- that it
// is a loop's built-in given cb: the next compile makes it a loop of its
// own (ForEach), to be compiled again for it (jitRegReopt), the callback
// compiled for native callers (jitRegNativeCallee). One whose callback is
// another function's, or whose built-in or typed arrays' prototype is
// another, the call is Go's, as a call of too many targets is; one given a
// new closure of the same function each time calls it by its code
// (ssa.CallSite's ByCode). A sort, which native code makes only with its
// comparator inlined (ssa's sortCall), is learned so only of a comparator
// it may call again at will (jitRegSortComparator), and not of a BigInt
// typed array's, whose elements its loop does not compare.
func (r *Runtime) jitRegForEachSeen(f *frame, e *jitRegEntry, rpc int, callee, recv, cb Value, argc int) {
	if argc != 1 && argc != 2 || !callee.IsObject() || !cb.IsObject() || e.invalid {
		return
	}
	o := callee.Object()
	kind := r.jitLoopKind(o)
	var proto Object
	// The callback's calls the built-in makes, about: one for each
	// element, which an invalidated callback spends its budget by
	// (jitRegNativeCalleeN).
	var calls int64
	sort := kind&abi.LoopKindMask == abi.LoopSort
	switch {
	case kind == 0:
		return
	case kind&abi.LoopTyped != 0:
		t := r.jitLoopTyped(recv)
		if t == nil || sort && t.info().big {
			return
		}
		proto = r.objProto(recv.Object())
		calls = int64(t.length)
	case r.plainArray(recv) == 0:
		return
	default:
		calls = int64(len(r.objElems(recv.Object())))
	}
	calls = max(calls, 1)
	fd := r.objFn(cb.Object())
	if fd == nil || fd.native != nil || fd.bound || fd.closure == nil || fd.closure.realm != r.Realm {
		return
	}
	cl := fd.closure
	if cl.reg == nil && r.regOf(cl) == nil {
		// A callback only the built-in has called, which made its frame
		// without the register code a call of it would get -- a sort's
		// comparator -- given it.
		return
	}
	if sort && !jitRegSortComparator(cl.fn, cl.reg.rc) {
		return
	}
	l := r.jitRegLearnedFor(f, e)
	l.pruneTargets(r.jit)
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if int(x.pc) != rpc || !x.forEach {
			continue
		}
		if !x.cb.sameCode(cl) || !x.obj.is(o) || !x.proto.is(proto) {
			return
		}
		if !x.cbObj.is(cb.Object()) && (!x.byCode || x.callback() == nil) {
			// Another callback of its code: the loop's, by its code, from
			// now on -- or, learned so of one that died, of this one --
			// as a call learns the second closure of a code it meets
			// (jitLearnsByCode), a callback made anew at each call of
			// the loop's caller among them. A loop's entry is its own,
			// its callback's object and code beside the built-in's
			// (jitInline's forEach), which the rule's search passes over.
			byCode := x.byCode
			l.calledByCode(i, cl, cb.Object())
			if !byCode {
				r.jitRegReopt(f.cl, e)
			}
		}
		r.jitRegNativeCalleeN(cl, cl.reg, calls, f.cl, -1)
		return
	}
	l.took()
	l.nativeCalls = append(l.nativeCalls, jitInline{pc: int32(rpc), obj: jitWeakObjOf(o), forEach: true, cb: jitWeakClosureOf(cl), cbObj: jitWeakObjOf(cb.Object()), proto: jitWeakObjOf(proto), tmpl: jitTemplateOf(cl)})
	// Decided: a loop of its own, marked so in callSites -- left undecided,
	// its callback's unwinding had the code compiled again (jitRegUnwound)
	// rather than stop calling it.
	if c := f.cl.reg; c != nil && rpc < len(c.rc.Code) {
		if len(l.callSites) != len(c.rc.Code) {
			l.callSites = make([]uint8, len(c.rc.Code))
		}
		l.callSites[rpc] = jitCallNative
	}
	r.jitRegNativeCalleeN(cl, cl.reg, calls, f.cl, -1)
	r.jitRegReopt(f.cl, e)
}

// ForEach is ssa.ForEachFeedback's: the loop of a built-in's call that the
// call_method_w at the program's instruction pc was seen to make
// (jitRegForEachSeen), its callback called natively, through its link, its
// window made from the loop's operands (ssa.CallSite's Window), as a
// register call's native call is (regCallSite), or inlined in the loop
// (callbackInline).
func (f *jitRegFeedback) ForEach(pc int) (ssa.ForEachSite, bool) {
	q := f.callCtx()
	return jitForEachOf(&q, pc, jitInlineLive{f})
}

// jitRegSortComparator reports, of fn's register code rc, whether fn, a
// sort's comparator, is a body native code may call again at will (ssa's
// sortCall), given numbers -- a function, an arrow or a method a call runs
// the body of, of the register form's own frame layout, no binding of its
// own past its parameters, whose every instruction reads its parameters,
// the temporaries it wrote, constants that are numbers, computes with an
// operator, compares, branches forward or returns: no read of its function
// or its this, no call, no property, no global, no captured binding, no
// write but of a temporary. Called with numbers, it makes only numbers,
// booleans, undefined and null, runs nothing and changes nothing.
func jitRegSortComparator(fn *bytecode.Function, rc *bytecode.RegCode) bool {
	if fn == nil || rc == nil || !rc.Wide || !fn.DirectCall || fn.Kind != bytecode.KindNormal && fn.Kind != bytecode.KindArrow && fn.Kind != bytecode.KindMethod ||
		fn.Generator || fn.Async || fn.HasRest || fn.HasDirectEval || !fn.HasSimpleParams || fn.ParamsAreLexical ||
		fn.UsesArguments || fn.UsesThis || fn.LocalCount != fn.ParamCount || rc.Params != fn.ParamCount || rc.Inits != 0 ||
		rc.This >= 0 || rc.ThisRef || rc.UsesArguments || rc.ForwardsArguments || rc.KeepsArgs || len(rc.Handlers) != 0 ||
		rc.LocalReg != nil || len(rc.Code) > 64 {
		return false
	}
	consts := fn.Constants
	if rc.Constants != nil {
		consts = rc.Constants
	}
	temp := 2 + rc.Params
	// A register read: a parameter or a temporary; one written: a
	// temporary.
	read := func(x uint16) bool { return int(x) >= 2 && int(x) < rc.NumRegs }
	write := func(x uint16) bool { return int(x) >= temp && int(x) < rc.NumRegs }
	operator := func(op bytecode.Op) bool {
		switch op {
		case bytecode.OpAdd, bytecode.OpSub, bytecode.OpMul, bytecode.OpDiv, bytecode.OpMod,
			bytecode.OpBitAnd, bytecode.OpBitOr, bytecode.OpBitXor, bytecode.OpShl, bytecode.OpShr, bytecode.OpUShr,
			bytecode.OpLt, bytecode.OpLe, bytecode.OpGt, bytecode.OpGe, bytecode.OpEq, bytecode.OpNe, bytecode.OpStrictEq, bytecode.OpStrictNe:
			return true
		}
		return false
	}
	forward := func(pc int, off int32) bool { return off >= 0 && pc+1+int(off) <= len(rc.Code) }
	for pc, w := range rc.Code {
		ok := true
		switch w.Op() {
		case bytecode.RNop, bytecode.RRetUndef:
		case bytecode.RLoadInt, bytecode.RLoadUndef, bytecode.RLoadNull, bytecode.RLoadTrue, bytecode.RLoadFalse:
			ok = write(w.A())
		case bytecode.RLoadConst:
			k := int(w.BC())
			ok = write(w.A()) && k < len(consts) && consts[k].Kind == bytecode.ConstNumber
		case bytecode.RMove, bytecode.RInc, bytecode.RDec,
			bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI, bytecode.RAddI, bytecode.RSubI,
			bytecode.RMulI, bytecode.RAddII32:
			ok = write(w.A()) && read(w.B())
		case bytecode.RUnary:
			switch bytecode.Op(w.X()) {
			case bytecode.OpNeg, bytecode.OpPos, bytecode.OpToNumeric, bytecode.OpNot, bytecode.OpBitNot:
				ok = write(w.A()) && read(w.B())
			default:
				ok = false
			}
		case bytecode.RAdd:
			ok = w.X()&bytecode.RAddAppend == 0 && write(w.A()) && read(w.B()) && read(w.C())
		case bytecode.RSub, bytecode.RMul, bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr,
			bytecode.RAddI32, bytecode.RSubI32:
			ok = write(w.A()) && read(w.B()) && read(w.C())
		case bytecode.RBin:
			ok = operator(bytecode.Op(w.X())) && write(w.A()) && read(w.B()) && read(w.C())
		case bytecode.RRet:
			ok = read(w.A())
		case bytecode.RJmp:
			ok = forward(pc, int32(w.BC()))
		case bytecode.RJmpF, bytecode.RJmpT:
			ok = read(w.A()) && forward(pc, int32(w.BC()))
		case bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe,
			bytecode.RJSEq, bytecode.RJSNe, bytecode.RJEq, bytecode.RJNe:
			ok = read(w.A()) && read(w.B()) && forward(pc, w.SC())
		case bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI, bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI,
			bytecode.RJSEqI, bytecode.RJSNeI, bytecode.RJEqI, bytecode.RJNeI, bytecode.RJNull, bytecode.RJNotNull, bytecode.RJBool:
			ok = read(w.A()) && forward(pc, w.SC())
		case bytecode.RStepJLt, bytecode.RStepJLe:
			// A step and its partner, which is checked as itself.
			ok = write(w.A()) && read(w.A()) && read(w.B()) && forward(pc, w.SC())
		case bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI:
			ok = write(w.A()) && read(w.A()) && forward(pc, w.SC())
		default:
			ok = false
		}
		if !ok {
			return false
		}
	}
	return true
}

// jitRegLoopLeft is jitRegLeft for e's code, run on f's window at wb, that
// left in ctx inside a loop of a built-in's call (abi.Context's Loop) -- a
// check of the loop's, its back edge's poll, its callback's call, which
// Go made (regPending) or which had no native code to call: Go goes on
// with the loop from its index (jitRegLoopFinish), as V8's builtin
// continuation frames go on in the builtin, the callback's answer first
// where the call was made, then the call's result to its register, and
// native code goes on after the call where it has an entry there.
func (r *Runtime) jitRegLoopLeft(f *frame, c *regCode, e *jitRegEntry, wb int, ctx *abi.Context) (next, pc int, v Value, done bool, err error, native bool) {
	s := r.jit
	exitPC := int(ctx.ExitPC)
	loop := r.jitHeaderWord(ctx, abi.LevelLoop)
	r.jitSetHeader(ctx, abi.LevelLoop, 0)
	r.jitRegMaterialize(f, e, wb)
	// The callbacks Go calls may run in this context (jitRegLeftOn).
	jitHeaderGone(ctx)
	after, res := false, Undefined
	var lerr error
	if p := s.regPending; p.set && p.pc == exitPC && p.ctx == int(jitLevelOf(ctx).Index()) && !p.whole {
		// The callback's call, which Go made or finished: its answer.
		s.regPending = jitGoPending{}
		after, res, lerr = true, p.v, p.err
	}
	switch ctx.ExitKind {
	case abi.ExitDeopt:
		s.guards++
		e.life.ssaStats.guards++
		// A check of the loop's: at its site's top, Go's call (ForEach).
		r.jitRegSiteDeopted(f, c, e, wb, exitPC, jitSiteGuard)
		r.jitRegInvalidate(f.cl, e, "loop", jitTierSite{nil, exitPC, exitPC})
	case abi.ExitPoll:
		s.budgets++
		r.fillEdges(s.backEdgeBudget())
		if lerr == nil {
			lerr = r.checkInterruptPoll()
		}
	default:
		s.hosts++
		e.life.ssaStats.hosts++
	}
	// The call's function, receiver and callback, in its window, as the
	// loop was given them.
	var callee, recv, cb Value
	w := regAt(c.code, exitPC)
	if a := wb + int(w.A()); a+2 < len(r.stack) {
		callee, recv, cb = r.stack[a], r.stack[a+1], r.stack[a+2]
	}
	// Left for a callback whose template has no register code yet
	// (jitCodeWanting), which Go's calls of it give it.
	wanting := ctx.ExitKind == abi.ExitHost && !after && cb.IsObject() && r.jitCodeWanting(e, cb.Object())
	res, lerr = r.jitRegLoopFinish(f, c, e, wb, exitPC, loop, after, res, lerr)
	s.codePaused = wanting
	if lerr == nil && r.stopped == nil {
		// What the loop was given, which the code learns as at a call of
		// Go that made it (jitRegForEachSeen): a callback made anew at
		// each call of the code, which the loop's check of its object
		// had left at; and the callback's calls Go made finishing the
		// loop, which it spends its budget by where it is invalidated.
		r.jitRegForEachSeen(f, e, exitPC, callee, recv, cb, int(w.X()))
	}
	next, ran, ferr := r.regFinishCall(f, c, wb, exitPC, res, lerr)
	switch {
	case !ran:
		return 0, exitPC, Undefined, false, nil, false
	case ferr != nil:
		return 0, 0, Undefined, false, ferr, false
	case r.stopped != nil:
		return 0, 0, Undefined, false, r.stopped, false
	}
	return next, 0, Undefined, false, nil, true
}

// jitRegLoopFinish is jitLoopFinishAt on f's register frame, its window at
// wb, e's code having left at the loop's call, register pc rpc of c: the
// loop's slots past the window and the scratch slots, where native code
// keeps them (jitRegSlot), the frame's pc past the call meanwhile.
func (r *Runtime) jitRegLoopFinish(f *frame, c *regCode, e *jitRegEntry, wb, rpc int, loop uint64, after bool, v Value, err error) (Value, error) {
	p := e.p
	at := jitRegSlotIndex(p, wb, p.Locals+int(loop&0xffffffff)-1)
	return r.jitLoopFinishAt(f, at, uint32(rpc)+1, loop, after, v, err)
}

// jitRegSlotIndex is where in the VM's stack slot i of p, past its Locals,
// is in a register frame whose window is at wb (jitRegSlot).
func jitRegSlotIndex(p *ir.Program, wb, i int) int {
	scratch := p.Locals - jitRegScratchBase(p)
	return wb + p.Regs + scratch + i - p.Locals
}

// jitRegPushLoopFrame pushes the frame of the built-in whose call register
// code makes a loop of (abi.Context's Loop, loop), its callback's caller,
// as Go's forEach has a frame while its callback runs (nativeFrame), for
// the frames Go makes of a callback inlined in the loop, which a stack
// trace shows: "at Array.forEach". Its receiver is arr, the loop's array,
// or, were arr no object, which the tests hold never to be, the prototype
// of the loop's kind. It returns the frame.
func (r *Runtime) jitRegPushLoopFrame(loop uint64, arr Value) *frame {
	kind := int(loop >> 32)
	fe := r.jitLoopFn(kind)
	this := Obj(r.proto.array)
	if t := kind >> abi.LoopTypedShift; kind&abi.LoopTyped != 0 && t < len(r.typedArrayProtos) && r.typedArrayProtos[t] != 0 {
		this = Obj(r.typedArrayProtos[t])
	}
	if arr.IsObject() {
		this = arr
	} else if r.test != nil {
		panic("vm: a built-in's loop whose call does not say its array")
	}
	nf := r.pushFrame()
	nf.cl, nf.native, nf.this, nf.newTarget, nf.callee, nf.args = nil, r.objFn(fe).name.text(), this, Undefined, fe, nil
	if len(nf.handlers) != 0 {
		nf.handlers = nf.handlers[:0]
	}
	if len(nf.openUpvalues) != 0 {
		nf.openUpvalues = nf.openUpvalues[:0]
	}
	return nf
}

// jitRegLoopArrayIn is the array of the loop, loop its header word, that
// the code in context i calls its callback from (jitRegPushLoopFrame's
// arr): what the call's state says of the loop's first slot, which native
// code writes only as it leaves; Undefined where the state does not say.
func (r *Runtime) jitRegLoopArrayIn(i int, loop uint64) Value {
	return jitLoopArray(jit.CallSlot(r.jit.ssaCtxs[i], int(loop&0xffffffff)-1))
}

// jitLoopArray is the value of word, a loop's array, if ok says there is
// one.
func jitLoopArray(word uint64, ok bool) Value {
	if !ok {
		return Undefined
	}
	return Value(word)
}

// jitRegLoopArray is jitRegLoopArrayIn of the call whose state is st, made
// by a level whose window is window and whose operands' first is stack, as
// the frame record of the callback names them: run is the run's context.
func (r *Runtime) jitRegLoopArray(run *abi.Context, st *abi.CallState, window, stack uintptr, loop uint64) Value {
	wi, ok1 := r.jitStackIndex(window)
	si, ok2 := r.jitStackIndex(stack)
	if st == nil || !ok1 || !ok2 {
		return Undefined
	}
	return jitLoopArray(jit.CallSlotOf(run, st, unsafe.Pointer(&r.stack[wi]), unsafe.Pointer(&r.stack[si]), int(loop&0xffffffff)-1))
}

// jitLoopCallsHeld is the call caches of cl's register code where one of them
// holds a built-in native code makes a loop of (jitLoopKind), and nil where
// none does. The caches are read as a compile's feedback reads them
// (regCallsRestored).
func (r *Runtime) jitLoopCallsHeld(cl *closure) []regCallCache {
	calls := r.regCallsRestored(cl, -1)
	for i := range calls {
		if o := calls[i].callee; o != 0 && r.jitLoopKind(o) != 0 {
			return calls
		}
	}
	return nil
}

// jitLoopCallsTake takes into h, the hints of a function whose register code
// is rc and whose call caches are calls (jitLoopCallsHeld), the method calls
// whose caches hold a built-in native code makes a loop of, which the
// host-only rule counts as loops (compile.Hints' LoopCalls): a function whose
// work is a forEach's or a map's callbacks is compiled, and its calls of Go
// learn the loop (jitRegForEachSeen) for its next compile.
func (r *Runtime) jitLoopCallsTake(h *jitcompile.Hints, rc *bytecode.RegCode, calls []regCallCache, steps *int) {
	for rpc, w := range rc.Code {
		if w.Op() != bytecode.RCallMW || uint(w.C()) >= uint(len(calls)) {
			continue
		}
		if o := calls[w.C()].callee; o != 0 && r.jitLoopKind(o) != 0 {
			jitHintInsert(&h.LoopCalls, int32(rpc), steps)
		}
	}
	*steps += len(rc.Code)
}
