//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
)

// An arithmetic, bitwise or shift operator whose site met an object
// (abi.GoCallOperate, ssa.CallSite's Operate), one of a single operand among
// them (ir.Form), goes to the comparison's native routine (nativegen's
// jitCompare), which converts an object by its method, called natively, and
// makes the operator of two numbers. What it does not make Go makes here, on
// the values the code passed: the instruction reads nothing else, and writes
// one register, which the code writes from the call's keep cell -- or a
// postfix step's two, the second native code's to step, but for a BigInt
// (jitOperatorPending). Run whole by its handler (jitRegWhole)
// its registers were given the operands and put back, and the cells opened
// on them again: 680 micro-operations of the 6,500 a difference of two
// Dates took.

// jitOperatorOps are the bytecode's operators of ir's that
// abi.GoCallOperate has.
var jitOperatorOps = [...]bytecode.Op{
	ir.Add: bytecode.OpAdd, ir.Sub: bytecode.OpSub, ir.Mul: bytecode.OpMul, ir.Div: bytecode.OpDiv,
	ir.BitAnd: bytecode.OpBitAnd, ir.BitOr: bytecode.OpBitOr, ir.BitXor: bytecode.OpBitXor,
	ir.Shl: bytecode.OpShl, ir.Shr: bytecode.OpShr, ir.UShr: bytecode.OpUShr,
	ir.Mod: bytecode.OpMod, ir.Pow: bytecode.OpPow,
}

// jitFormOps are the unary operators ir's forms of one operand are, but
// ++ and --.
var jitFormOps = [...]bytecode.Op{
	ir.FormNeg: bytecode.OpNeg, ir.FormPos: bytecode.OpPos, ir.FormNot: bytecode.OpBitNot, ir.FormNumeric: bytecode.OpToNumeric,
	ir.FormPostInc: bytecode.OpToNumeric, ir.FormPostDec: bytecode.OpToNumeric,
}

// jitGoOperates reports whether word, a call of Go's (abi.Context's GoOp),
// is an operator's (abi.GoCallOperate), of those jitCompare's routine is
// called for.
func jitGoOperates(word uint64) bool {
	return word>>abi.GoOpKindShift&0xff == abi.GoCallOperate
}

// jitGoOperatePlain is jitGoStagedPlain of an operator: of two numbers
// -- a remainder's and a power's, which the routine leaves to Go once it has
// converted them -- or of two primitives that are no symbol nor BigInt, a
// string's addition among them.
func (r *Runtime) jitGoOperatePlain(ctx *abi.Context, a, b Value) bool {
	if a.IsNumber() && b.IsNumber() {
		v := jitOperateNumbers(ir.Operator(ctx.GoOp>>abi.GoOpIndexShift), a, b)
		if ir.Form(ctx.GoOp>>abi.GoOpFormShift) == ir.FormInt32 {
			v = Int32(jsnum.ToInt32(v.num))
		}
		*jitGoKept(ctx) = v
		return true
	}
	if !jitPlainOperand(a) || !jitPlainOperand(b) {
		return false
	}
	v, err := r.jitOperate(jitOperateSite{}, ctx.GoOp, a, b, -1)
	if err != nil {
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitOperateNumbers is op of the numbers a and b.
func jitOperateNumbers(op ir.Operator, a, b Value) Value {
	if op == ir.Mod || op == ir.Pow {
		return Float(numericOp(jitOperatorOps[op], a.Number(), b.Number()))
	}
	v, _ := pureArith(jitOperatorOps[op], a, b)
	return v
}

// jitRegOperatorMade makes, for native code, the operator of ctx's call
// (abi.GoCallOperate) at register pc rpc of run's frame, w, on the operands
// the code passed (abi.Context's GoArgs), and marks the site as its slow
// function does. Where the native routine began it and left it to Go after
// an operand's valueOf (jitState's cmpResume), it goes on with that answer
// in place of the operand's conversion (jitCmpApply); else, of an object
// operand, it learns first what the routine needs (jitCmpLearn).
func (r *Runtime) jitRegOperatorMade(ctx *abi.Context, idx int, run jitRegRun, rpc int, w bytecode.RInstr) bool {
	s, f := r.jit, run.f
	a, b := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
	op := ir.Operator(ctx.GoOp >> abi.GoOpIndexShift)
	at, after := jitOperateSite{run.c, rpc, a, b}, -1
	if p := s.cmpResume; p.set {
		s.cmpResume = jitCmpResume{}
		a, b, after = jitCmpApply(a, b, p)
	} else if a.IsObject() || b.IsObject() {
		r.jitCmpLearn(ctx, idx, &run, jitOperatorOps[op], a, b)
	}
	f.pc = uint32(rpc) + 1
	s.goCalls++
	r.noteRegGoCall(w, true, Value{})
	last, shared := s.ssaCtx, s.ssaSharedGen
	v, err := r.jitOperate(at, ctx.GoOp, a, b, after)
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	return r.jitRegOperatorDone(ctx, idx, run, rpc, w, v, err)
}

// jitRegOperatorDone is the end of an operator Go made for native code at
// register pc rpc of run's frame, w, with its answer v or what it threw,
// err (jitRegOperatorMade, jitInCompared): the answer to the call's keep
// cell. What does not go on at the next instruction Go finishes at the
// exit native code then takes (regPending): a throw as a call's is, to the
// frame's handler, and past the instruction, its result to its register,
// where the runtime stopped or the code was found invalid.
func (r *Runtime) jitRegOperatorDone(ctx *abi.Context, idx int, run jitRegRun, rpc int, w bytecode.RInstr, v Value, err error) bool {
	s := r.jit
	if err != nil {
		if !r.jitRegCaught(ctx, &run, idx, rpc, err) {
			s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, err: err}
		}
		return false
	}
	if r.stopped != nil || run.e == nil || run.e.invalid || run.leave || jitPostBig(w, v) {
		s.regPending = r.jitOperatorPending(w, rpc, idx, v, nil)
		s.wholeLeft++
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitOperatorPending is what the exit of an operator native code called Go
// or the handlers for, w at register pc rpc of the level in context idx,
// finishes it with: err, or its answer v, in its register, past it -- a
// postfix step's the old value, and the step's its operand's.
func (r *Runtime) jitOperatorPending(w bytecode.RInstr, rpc, idx int, v Value, err error) jitGoPending {
	if err == nil && jitPosts(w) {
		by := 1.0
		if w.Op() == bytecode.RPostDec {
			by = -1
		}
		var next Value
		if next, err = r.regStep(v, by); err == nil {
			return jitGoPending{set: true, pc: rpc, ctx: idx, whole: true, next: rpc + 1, reg: int(w.B()), v: next, post: true, oldReg: int(w.A()), old: v}
		}
	}
	if err != nil {
		return jitGoPending{set: true, pc: rpc, ctx: idx, err: err}
	}
	return jitGoPending{set: true, pc: rpc, ctx: idx, whole: true, next: rpc + 1, reg: int(w.A()), v: v}
}

// jitPosts reports whether w is a postfix step, whose operator's answer is
// its old value (ir.FormPostInc).
func jitPosts(w bytecode.RInstr) bool {
	return w.Op() == bytecode.RPostInc || w.Op() == bytecode.RPostDec
}

// jitPostBig reports whether v is the old value of a postfix step w that
// native code does not step: a BigInt.
func jitPostBig(w bytecode.RInstr, v Value) bool { return v.IsBigInt() && jitPosts(w) }

// jitOperateSite is an operator's site, register pc rpc of c, and its
// operands a and b as they came to it, which the site is marked by: a
// string or a BigInt an object's conversion gave marks nothing
// (stringMark). None, c nil, is marked by nothing.
type jitOperateSite struct {
	c    *regCode
	rpc  int
	a, b Value
}

// stringMark marks the site for a string among its operands.
func (at *jitOperateSite) stringMark(r *Runtime) {
	if at.c != nil {
		(&regState{r: r, c: at.c}).stringMark(at.rpc, at.a, at.b)
	}
}

// bigMark marks the site for the BigInt v made of two (regBigOf).
func (at *jitOperateSite) bigMark(r *Runtime, v Value) {
	if at.c != nil && v.IsBigInt() {
		r.regBigOf(at.c, at.rpc, at.a, at.b, v)
	}
}

// jitOperate is the operator of a call's word (abi.GoCallOperate) of a and
// b, in its form (ir.Form), at at, as its slow function makes it (rsAdd,
// rsSub and the rest), the site marked as that marks it. a and b are the
// site's operands, but for one its method has converted (jitCmpApply).
// Where an operand's conversion goes on (after), it is converted first, as
// jitCompareOps's is.
func (r *Runtime) jitOperate(at jitOperateSite, word uint64, a, b Value, after int) (Value, error) {
	a, b, err := r.jitCmpConverted(a, b, after)
	if err != nil {
		return Undefined, err
	}
	var v Value
	op := ir.Operator(word >> abi.GoOpIndexShift)
	switch form := ir.Form(word >> abi.GoOpFormShift); form {
	case ir.FormNone:
	case ir.FormInt32:
		v, err = r.jitOperate(at, word&^(0xff<<abi.GoOpFormShift), a, b, -1)
		if err != nil || v.IsNumber() {
			return Int32(jsnum.ToInt32(v.num)), err
		}
		if at.c != nil && r.frameDepth > 0 {
			// The | 0's own position, where a BigInt's throws (regOrZero).
			r.frameAt(r.frameDepth - 1).pc = at.c.rc.Aux[at.rpc] + 1
		}
		return r.regBinImm(bytecode.OpBitOr, v, 0)
	case ir.FormAppend:
		at.stringMark(r)
		return strAppendOp[struct{}](r, a, b)
	case ir.FormPrepend:
		if !a.IsString() || !b.IsString() {
			return r.add(a, b)
		}
		if p, s := a.String(), b.String(); r.meter == nil && p.length+s.length <= maxStringLength {
			if head := asciiHead(p, s); head != nil {
				head.putPrefix(p, s)
				return b, nil
			}
		}
		s, err := r.prependString(a.String(), b.String())
		return Str(s), err
	default:
		switch b = a; form {
		case ir.FormInc:
			v, err = r.regStep(a, 1)
		case ir.FormDec:
			v, err = r.regStep(a, -1)
		default:
			v, err = r.regUnary(jitFormOps[form], a)
		}
		if err == nil {
			at.b = at.a
			at.bigMark(r, v)
		}
		return v, err
	}
	switch op {
	case ir.Add:
		at.stringMark(r)
		v, err = r.add(a, b)
	case ir.Sub, ir.Mul:
		v, err = r.arith(jitOperatorOps[op], a, b)
	default:
		v, err = r.regBinary(jitOperatorOps[op], a, b)
	}
	if err == nil {
		at.bigMark(r, v)
	}
	return v, err
}

// jitGoStaged reports whether word, a call of Go's (abi.Context's GoOp),
// is one the native routine makes (jitCompare): a comparison's or an
// operator's.
func jitGoStaged(word uint64) bool {
	k := word >> abi.GoOpKindShift & 0xff
	return k == abi.GoCallOperate || k == abi.GoCallCompare
}

// jitInlineOperated is an operator or a comparison made for native code
// from a callee it inlined (abi.GoCallState's Inline): what Go makes of it
// (jitInCompare), and where it is -- its register instruction w at pc of
// the inlined callee's code, and at, the register pc of the code's own
// call the frames are inlined at, which its exit names.
type jitInlineOperated struct {
	jitInCompare
	pc, at int
}

// jitOperateInlined makes the operator or the comparison ctx's call, of
// run's level in context idx, is from a callee its code inlined, on the
// frames of the callees it is made from, which Go makes of the call's
// state past run's (jitRegCallFrames), as jitRegGoCallInlined makes a
// call: the site the innermost's. Where an operand's method the routine
// called has answered (p), or thrown err, it goes on with that
// (jitCmpApply); else it learns first what the routine needs (jitCmpLearn).
// A run of no frame shows none.
func (r *Runtime) jitOperateInlined(ctx *abi.Context, idx int, run jitRegRun, p jitCmpResume, err error) jitInlineOperated {
	s := r.jit
	st := jitGoCallStateOf(ctx)
	c := (*closure)(nativePtr(&st.Inline)).reg
	at, _ := jit.CallPC(ctx)
	x := jitInlineOperated{pc: int(st.InlinePC), at: int(at)}
	x.w, x.operate, x.err = regAt(c.code, x.pc), jitGoOperates(st.Op), err
	if err != nil {
		return x
	}
	a, b := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
	op := ir.Operator(st.Op >> abi.GoOpIndexShift)
	if !p.set && (a.IsObject() || b.IsObject()) {
		r.jitCmpLearn(ctx, idx, &run, jitStagedOp(st.Op), a, b)
	}
	site := jitOperateSite{c, x.pc, a, b}
	a, b, after := jitCmpApply(a, b, p)
	s.goCalls++
	r.noteRegGoCall(x.w, true, Value{})
	var shown []*frame
	if run.f != nil {
		run.f.pc = uint32(at) + 1
		shown = r.jitRegCallFrames(idx, run.c, nil)
	}
	last, shared := s.ssaCtx, s.ssaSharedGen
	if x.operate {
		x.v, x.err = r.jitOperate(site, st.Op, a, b, after)
	} else {
		x.res, x.err = r.jitCompareOps(jitCompareOp(op), a, b, after)
		if x.err == nil && b.IsBigInt() {
			r.regBigOf(c, x.pc, a, b, a)
		}
	}
	r.jitRegPopShown(shown, len(shown))
	s.ssaCtx = last
	if s.ssaSharedGen != shared && run.f != nil {
		r.jitShareContexts(idx, run.f)
	}
	return x
}

// jitStagedOp is the bytecode's operator of a call of Go's word the native
// routine makes (jitGoStaged).
func jitStagedOp(word uint64) bytecode.Op {
	op := ir.Operator(word >> abi.GoOpIndexShift)
	if jitGoOperates(word) {
		return jitOperatorOps[op]
	}
	return jitCompareOp(op)
}

// jitInlineOperatedDone is the end of x, made for ctx's call, as
// jitRegOperatorDone's and jitRegCompareDone's: the answer to the call's
// keep cell, or, what does not go on, to the exit native code then takes,
// which makes the inlined frames and goes on in the innermost
// (jitRegInlined) -- a throw of the innermost's too: an inlined callee has
// no handlers, its callers' take it there.
func (r *Runtime) jitInlineOperatedDone(ctx *abi.Context, idx int, run *jitRegRun, x jitInlineOperated) bool {
	if x.err != nil || r.stopped != nil || run.e == nil || run.e.invalid || run.leave || x.operate && jitPostBig(x.w, x.v) {
		r.jit.regPending = x.pending(r, idx)
		r.jit.wholeLeft++
		return false
	}
	if x.operate {
		*jitGoKept(ctx) = x.v
	} else {
		*jitGoKept(ctx) = Bool(x.res)
	}
	return true
}

// pending is x's answer, or what it threw, as the exit of its call, of the
// level in context idx, takes it (regFinishWhole).
func (x *jitInlineOperated) pending(r *Runtime, idx int) jitGoPending {
	p := jitComparePending(x.w, x.pc, idx, x.res, x.err)
	if x.operate {
		p = r.jitOperatorPending(x.w, x.pc, idx, x.v, x.err)
	}
	p.pc, p.whole, p.inline = x.at, true, true
	return p
}

// jitRegOperatedInlined is jitRegGoCallInlined of an operator or a
// comparison (jitGoStaged): made on the inlined frames, or, begun by the
// routine and left after an operand's valueOf (jitState's cmpResume), gone
// on with.
func (r *Runtime) jitRegOperatedInlined(ctx *abi.Context, idx int, run jitRegRun) bool {
	p := r.jit.cmpResume
	r.jit.cmpResume = jitCmpResume{}
	return r.jitInlineOperatedDone(ctx, idx, &run, r.jitOperateInlined(ctx, idx, run, p, nil))
}
