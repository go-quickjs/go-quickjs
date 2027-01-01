//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The parts Go makes of a for...of's start and of a cursor's close whose
// method -- the iterable's Symbol.iterator, the iterator's return -- native
// code calls itself (ssa's iterStart and iterClose, abi.GoCallIter).

// jitPlainProp is the value of o's property key where ordinary objects'
// data properties alone answer it, undefined where none of its chain has
// one; ok is false where anything else may answer: a getter, a proxy, an
// object of another class.
func (r *Runtime) jitPlainProp(o Object, key Atom) (v Value, ok bool) {
	for range 16 {
		switch r.objClass(o) {
		case ClassObject, ClassArray, ClassMap, ClassSet, ClassGenerator:
		default:
			return Undefined, false
		}
		if p := r.objGetOwn(o, key); p.ok() {
			if p.isAccessor() {
				return Undefined, false
			}
			return p.value(), true
		}
		if o = r.objProto(o); o == 0 {
			return Undefined, true
		}
	}
	return Undefined, false
}

// jitPlainMethod is the function written in script that v's data property
// key is (jitPlainProp), one native callers may call of no argument, or the
// uninitialized value for anything else.
func (r *Runtime) jitPlainMethod(v Value, key Atom) Value {
	if !v.IsObject() {
		return uninitialized
	}
	m, _ := r.jitPlainProp(v.Object(), key)
	if fd := r.jitFnOf(m); fd != nil && fd.closure != nil && fd.native == nil && !fd.bound && fd.closure.reg != nil &&
		r.jitRegCallable(m.Object(), fd.closure, fd.closure.reg, 0) {
		return m
	}
	return uninitialized
}

// jitIterMethod is the iterable v's Symbol.iterator, as jitPlainMethod has
// it.
func (r *Runtime) jitIterMethod(v Value) Value {
	return r.jitPlainMethod(v, r.atoms.internSymbol(r.wellKnown.iterator))
}

// jitIterReturn is the return method the close of cursor calls, as
// jitPlainMethod has it: of an iterator whose next is written in script,
// not done, which native code finds in the cursor (ssa.OpCursorCell).
func (r *Runtime) jitIterReturn(cursor Value) Value {
	st := r.cursorOf(cursor)
	if st == nil || st.done || st.arr != 0 || st.forIn || st.delegation || st.asyncIter || !r.jitScriptNext(st) {
		return uninitialized
	}
	return r.jitPlainMethod(st.iter, atomReturn)
}

// jitIterPlain makes the part of a for...of's start or a cursor's close
// ctx asks for (abi.GoCallIter) where that runs no script and throws
// nothing, and reports whether it did: the method's lookup always, which
// answers the uninitialized value where the lookup itself is Go's to make
// with the rest; the cursor of an iterator whose next a data property
// gives; the end of a close whose method returned an object.
func (r *Runtime) jitIterPlain(ctx *abi.Context) bool {
	v := Undefined
	switch ctx.GoOp >> abi.GoOpIndexShift {
	case abi.IterMethod:
		v = r.jitIterMethod(jitGoArg(ctx, 0))
	case abi.IterReturn:
		v = r.jitIterReturn(jitGoArg(ctx, 0))
	case abi.IterOpen:
		iter := jitGoArg(ctx, 0)
		if !iter.IsObject() || r.meter != nil {
			return false
		}
		next, ok := r.jitPlainProp(iter.Object(), atomNext)
		if !ok {
			return false
		}
		v = r.newIterObject(iterState{iter: iter, next: next})
	case abi.IterReturned:
		if !jitGoArg(ctx, 1).IsObject() {
			return false
		}
		if st := r.cursorOf(jitGoArg(ctx, 0)); st != nil {
			st.done = true
		}
	default:
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitRegIterCallMade makes, on its frame, what a for...of's start or a
// cursor's close at register pc rpc of run's code leaves to Go of its
// native calls: the method's call, of the operands' receiver and function,
// where native code did not make it (kind abi.GoCallMethod), or a part
// jitIterPlain does not make (abi.GoCallIter), its result the call's keep
// cell's. What does not go on natively leaves with the instruction's
// answer pending, as a loop's step does (jitRegStepCallMade): a method's
// result made the answer once the frame is written (jitRegStepCalled), the
// method called no more.
func (r *Runtime) jitRegIterCallMade(ctx *abi.Context, idx int, run jitRegRun, rpc int, kind uint64) bool {
	s := r.jit
	f, c := run.f, run.c
	w := regAt(c.code, rpc)
	if kind == abi.GoCallIter && r.jitIterPlain(ctx) {
		return true
	}
	callee := Undefined
	if kind == abi.GoCallMethod {
		callee = jitGoArg(ctx, 1)
	}
	r.noteRegGoCall(run.e, rpc, w, false, callee)
	s.goCalls++
	f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	v := Undefined
	var err error
	switch {
	case kind == abi.GoCallMethod:
		v, err = r.regCall(callee, jitGoArg(ctx, 0), nil)
		if err == nil && callee.IsObject() && !run.e.invalid {
			// One with no code native callers call yet, or one the site has
			// not learned.
			r.jitRegCallSeen(f, c, run.e, rpc, callee)
		}
	case ctx.GoOp>>abi.GoOpIndexShift == abi.IterOpen:
		v, err = r.openIterator(jitGoArg(ctx, 0))
	default:
		// abi.IterReturned, of a result that is no object.
		if st := r.cursorOf(jitGoArg(ctx, 0)); st != nil {
			st.done = true
		}
		err = r.throwReturnResult()
	}
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(&run, idx) {
		s.wholeLeft++
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(&run, err), step: kind == abi.GoCallMethod}
		return false
	}
	*jitGoKept(ctx) = v
	return true
}
