//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

import (
	"math"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The amd64 compiler's typed templates (typed.go).

// typedOp compiles the instruction w at pc of typed code where it has a
// template, and reports whether it did; where not, its handler runs it.
func (c *Compiler) typedOp(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	A, B, C := w.A(), w.B(), w.C()
	op := w.Op()
	if !typedTemplated(op) {
		return false
	}
	ldI := func(dst Reg, r uint16) { a.Load(dst, R12, slotOff(r)) }
	ldF := func(dst XReg, r uint16) { a.LoadSD(dst, R12, slotOff(r)) }
	stI := func(src Reg) { a.Store(R12, slotOff(A), src) }
	stF := func(src XReg) { a.StoreSD(R12, slotOff(A), src) }
	// box stores the number in x to Value A, where it holds no pointer.
	box := func(x XReg) {
		miss := c.miss(pc, w)
		a.CmpMemImm8(R12, slotOff(A)+8, 0)
		a.Jcc(CondNE, miss)
		stF(x)
	}
	intOp := func(alu ALU, imm bool) {
		ldI(R9, B)
		if imm {
			a.OpImm(alu, R9, w.SC(), false)
		} else {
			ldI(RCX, C)
			a.Op(alu, R9, RCX, false)
		}
		stI(R9)
	}
	shiftOp := func(sh Shift, imm bool) {
		ldI(R9, B)
		if imm {
			a.ShiftImm(sh, R9, uint8(w.SC()&31), false)
		} else {
			ldI(RCX, C)
			a.ShiftCL(sh, R9, false)
		}
		stI(R9)
	}
	setOp := func(cond Cond) {
		ldI(R9, B)
		ldI(RCX, C)
		a.Op(Cmp, R9, RCX, false)
		c.setcc(cond, R9)
		stI(R9)
	}
	target := pc + 1 + int(w.SC())
	jump := func(cond Cond) {
		c.flush()
		c.jump(pc, w, target, bcond(cond))
		c.cache.reset()
	}
	jReg := func(cond Cond) {
		ldI(R9, A)
		ldI(RCX, B)
		a.Op(Cmp, R9, RCX, false)
		jump(cond)
	}
	jImm := func(cond Cond) {
		ldI(R9, A)
		a.OpImm(Cmp, R9, w.SB(), false)
		jump(cond)
	}
	fcmp := func(x, y uint16) {
		ldF(0, x)
		ldF(1, y)
		a.SSEOp(UcomiSD, 0, 1)
	}
	fOp := func(sse SSE) {
		ldF(0, B)
		ldF(1, C)
		a.SSEOp(sse, 0, 1)
		stF(0)
	}
	// addr puts in RSI the heap element's address, int32(R[B] + SC) with
	// its low bits of the element size cleared, sign-extended; out of the
	// heap it goes to out.
	addr := func(shift uint8, out Label) {
		ldI(R9, B)
		a.OpImm(Add, R9, w.SC(), false)
		a.Movsxd(R9, R9)
		if shift > 0 {
			a.OpImm(And, R9, -(int32(1) << shift), true)
		}
		a.CmpMem(R9, RDI, l.CtxHeapLen, true)
		a.Jcc(CondAE, out)
		a.Load(RSI, RDI, l.CtxHeapBase)
		a.Op(Add, RSI, R9, true)
	}
	loadI := func(shift uint8, load func(dst, base Reg, disp int32)) {
		out, done := a.NewLabel(), a.NewLabel()
		addr(shift, out)
		load(R8, RSI, 0)
		stI(R8)
		c.laterK(coldItem{f: ckTypedOutZero, l: labs(out, done), r: [2]uint16{A}})
		a.Bind(done)
	}
	storeI := func(shift uint8, store func(base Reg, disp int32, src Reg)) {
		out := a.NewLabel()
		addr(shift, out)
		ldI(R8, A)
		store(RSI, 0, R8)
		a.Bind(out)
	}
	cell := func(miss Label) { c.upvalAddr(w.BC(), miss) }
	div := func(signed, rem bool) {
		zero, done := a.NewLabel(), a.NewLabel()
		ldI(R9, B)
		ldI(RCX, C)
		if signed {
			a.Movsxd(R9, R9)
			a.Movsxd(RCX, RCX)
		} else {
			a.MovRR32(R9, R9)
			a.MovRR32(RCX, RCX)
		}
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondE, zero)
		a.MovRR(RAX, R9)
		if signed {
			a.Cqo()
			a.Idiv(RCX)
		} else {
			a.Op(Xor, RDX, RDX, false)
			c.divU(RCX)
		}
		if rem {
			a.MovRR(R9, RDX)
		} else {
			a.MovRR(R9, RAX)
		}
		a.Bind(done)
		stI(R9)
		c.laterK(coldItem{f: ckTypedDivZero, l: labs(zero, done)})
	}
	switch op {
	case bytecode.RNop:
	case bytecode.RJmp:
		c.endBlock()
		c.jump(pc, w, pc+1+int(int32(w.BC())), bcAlways)
	case bytecode.TMov:
		ldI(R9, B)
		stI(R9)
	case bytecode.TIConst:
		a.MovImm(R9, uint64(w.BC()))
		stI(R9)
	case bytecode.TFConst:
		if int(w.BC()) >= len(c.t.Floats) {
			return false
		}
		a.MovImm(R9, math.Float64bits(c.t.Floats[w.BC()]))
		stI(R9)
	case bytecode.TConvI, bytecode.TConvF:
		// A Value that is a number; anything else, which may run code,
		// its handler's.
		miss := c.miss(pc, w)
		a.CmpMem(R10, R12, slotOff(B), true)
		a.Jcc(CondBE, miss)
		if op == bytecode.TConvF {
			ldI(R9, B)
			stI(R9)
			break
		}
		ldF(0, B)
		c.toInt32(R8, 0)
		stI(R8)
	case bytecode.TIBox:
		ldI(R9, B)
		a.Cvtsi2sd(0, R9, false)
		box(0)
	case bytecode.TUBox:
		ldI(R9, B)
		a.MovRR32(R9, R9)
		a.Cvtsi2sd(0, R9, true)
		box(0)
	case bytecode.TFBox:
		ldF(0, B)
		done := a.NewLabel()
		a.SSEOp(UcomiSD, 0, 0)
		a.Jcc(CondNP, done)
		a.LoadSD(0, RDI, l.CtxNaN)
		a.Bind(done)
		box(0)
	case bytecode.TAdd:
		intOp(Add, false)
	case bytecode.TSub:
		intOp(Sub, false)
	case bytecode.TMul:
		ldI(R9, B)
		ldI(RCX, C)
		a.Imul32(R9, RCX)
		stI(R9)
	case bytecode.TDivS:
		div(true, false)
	case bytecode.TDivU:
		div(false, false)
	case bytecode.TRemS:
		div(true, true)
	case bytecode.TRemU:
		div(false, true)
	case bytecode.TAnd:
		intOp(And, false)
	case bytecode.TOr:
		intOp(Or, false)
	case bytecode.TXor:
		intOp(Xor, false)
	case bytecode.TShl:
		shiftOp(Shl, false)
	case bytecode.TShr:
		shiftOp(Sar, false)
	case bytecode.TUShr:
		shiftOp(Shr, false)
	case bytecode.TAddI:
		intOp(Add, true)
	case bytecode.TAndI:
		intOp(And, true)
	case bytecode.TOrI:
		intOp(Or, true)
	case bytecode.TXorI:
		intOp(Xor, true)
	case bytecode.TShlI:
		shiftOp(Shl, true)
	case bytecode.TShrI:
		shiftOp(Sar, true)
	case bytecode.TUShrI:
		shiftOp(Shr, true)
	case bytecode.TNeg:
		ldI(R9, B)
		a.Op(Xor, RCX, RCX, false)
		a.Op(Sub, RCX, R9, false)
		stI(RCX)
	case bytecode.TNot:
		ldI(R9, B)
		a.OpImm(Xor, R9, -1, false)
		stI(R9)
	case bytecode.TLNot:
		ldI(R9, B)
		a.Op(Test, R9, R9, false)
		c.setcc(CondE, R9)
		stI(R9)
	case bytecode.TLtS:
		setOp(CondL)
	case bytecode.TLeS:
		setOp(CondLE)
	case bytecode.TLtU:
		setOp(CondB)
	case bytecode.TLeU:
		setOp(CondBE)
	case bytecode.TEq:
		setOp(CondE)
	case bytecode.TNe:
		setOp(CondNE)
	case bytecode.TJLtS:
		jReg(CondL)
	case bytecode.TJLeS:
		jReg(CondLE)
	case bytecode.TJLtU:
		jReg(CondB)
	case bytecode.TJLeU:
		jReg(CondBE)
	case bytecode.TJEq:
		jReg(CondE)
	case bytecode.TJNe:
		jReg(CondNE)
	case bytecode.TJLtSI:
		jImm(CondL)
	case bytecode.TJLeSI:
		jImm(CondLE)
	case bytecode.TJGtSI:
		jImm(CondG)
	case bytecode.TJGeSI:
		jImm(CondGE)
	case bytecode.TJEqI:
		jImm(CondE)
	case bytecode.TJNeI:
		jImm(CondNE)
	case bytecode.TJZ, bytecode.TJNZ:
		ldI(R9, A)
		a.Op(Test, R9, R9, false)
		if op == bytecode.TJZ {
			jump(CondE)
		} else {
			jump(CondNE)
		}
	case bytecode.TFAdd:
		fOp(AddSD)
	case bytecode.TFSub:
		fOp(SubSD)
	case bytecode.TFMul:
		fOp(MulSD)
	case bytecode.TFDiv:
		fOp(DivSD)
	case bytecode.TFNeg, bytecode.TFAbs:
		ldI(R9, B)
		if op == bytecode.TFNeg {
			a.MovImm(RCX, 1<<63)
			a.Op(Xor, R9, RCX, true)
		} else {
			a.MovImm(RCX, 1<<63-1)
			a.Op(And, R9, RCX, true)
		}
		stI(R9)
	case bytecode.TFSqrt:
		ldF(0, B)
		Sqrt(a, 0, 0)
		stF(0)
	case bytecode.TFRound:
		ldF(0, B)
		a.Cvtsd2ss(1, 0)
		a.Cvtss2sd(0, 1)
		stF(0)
	case bytecode.TFLt, bytecode.TFLe:
		// x < y as y > x, false of a NaN.
		fcmp(C, B)
		if op == bytecode.TFLt {
			c.setcc(CondA, R9)
		} else {
			c.setcc(CondAE, R9)
		}
		stI(R9)
	case bytecode.TFEq, bytecode.TFNe:
		// == of an ordered pair alone; != of an unordered one too.
		fcmp(B, C)
		no, yes, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
		if op == bytecode.TFEq {
			// An unordered pair is not equal: false, as an ordered
			// pair that differs.
			a.Jcc(CondP, no)
			a.Jcc(CondE, yes)
		} else {
			a.Jcc(CondP, yes)
			a.Jcc(CondNE, yes)
		}
		a.Bind(no)
		a.Op(Xor, R9, R9, false)
		a.Jmp(done)
		a.Bind(yes)
		a.MovImm(R9, 1)
		a.Bind(done)
		stI(R9)
	case bytecode.TJFLt:
		fcmp(B, A)
		jump(CondA)
	case bytecode.TJFNLt:
		fcmp(B, A)
		jump(CondBE)
	case bytecode.TJFLe:
		fcmp(B, A)
		jump(CondAE)
	case bytecode.TJFNLe:
		fcmp(B, A)
		jump(CondB)
	case bytecode.TJFEq:
		fcmp(A, B)
		c.flush()
		no := a.NewLabel()
		a.Jcc(CondP, no)
		c.jump(pc, w, target, bcE)
		a.Bind(no)
		c.cache.reset()
	case bytecode.TJFNe:
		fcmp(A, B)
		c.flush()
		c.jump(pc, w, target, bcP)
		fcmp(A, B)
		c.jump(pc, w, target, bcNE)
		c.cache.reset()
	case bytecode.TI2FS:
		ldI(R9, B)
		a.Cvtsi2sd(0, R9, false)
		stF(0)
	case bytecode.TI2FU:
		ldI(R9, B)
		a.MovRR32(R9, R9)
		a.Cvtsi2sd(0, R9, true)
		stF(0)
	case bytecode.TF2I:
		ldF(0, B)
		c.toInt32(R8, 0)
		stI(R8)
	case bytecode.TLd8S:
		loadI(0, a.LoadS8)
	case bytecode.TLd8U:
		loadI(0, a.LoadU8)
	case bytecode.TLd16S:
		loadI(1, a.LoadS16)
	case bytecode.TLd16U:
		loadI(1, a.LoadU16)
	case bytecode.TLd32:
		loadI(2, a.LoadU32)
	case bytecode.TLdF32, bytecode.TLdF64:
		out, done := a.NewLabel(), a.NewLabel()
		if op == bytecode.TLdF32 {
			addr(2, out)
			a.LoadU32(R8, RSI, 0)
			a.MovQToX(1, R8)
			a.Cvtss2sd(0, 1)
		} else {
			addr(3, out)
			a.LoadSD(0, RSI, 0)
		}
		stF(0)
		c.laterK(coldItem{f: ckTypedOutNaN, l: labs(out, done), r: [2]uint16{A}})
		a.Bind(done)
	case bytecode.TSt8:
		storeI(0, a.Store8)
	case bytecode.TSt16:
		storeI(1, a.Store16)
	case bytecode.TSt32:
		storeI(2, a.Store32)
	case bytecode.TStF32:
		out := a.NewLabel()
		addr(2, out)
		ldF(0, A)
		a.Cvtsd2ss(1, 0)
		a.MovQFromX(R8, 1)
		a.Store32(RSI, 0, R8)
		a.Bind(out)
	case bytecode.TStF64:
		storeI(3, a.Store)
	case bytecode.TGGetI, bytecode.TGGetF:
		// A module variable's cell, while it holds a number.
		miss := c.miss(pc, w)
		cell(miss)
		a.Load(R9, RSI, 0)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, miss)
		if op == bytecode.TGGetF {
			stI(R9)
			break
		}
		a.MovQToX(0, R9)
		c.toInt32(R8, 0)
		stI(R8)
	case bytecode.TGSetI, bytecode.TGSetF:
		// A cell that holds no pointer, its number word written.
		miss := c.miss(pc, w)
		cell(miss)
		a.CmpMemImm8(RSI, 8, 0)
		a.Jcc(CondNE, miss)
		if op == bytecode.TGSetI {
			ldI(R9, A)
			a.Cvtsi2sd(0, R9, false)
		} else {
			ldF(0, A)
			done := a.NewLabel()
			a.SSEOp(UcomiSD, 0, 0)
			a.Jcc(CondNP, done)
			a.LoadSD(0, RDI, l.CtxNaN)
			a.Bind(done)
		}
		a.StoreSD(RSI, 0, 0)
	default:
		return false
	}
	c.stats.Owned++
	return true
}

// setcc sets r to 1 where cond holds of the flags, else 0.
func (c *Compiler) setcc(cond Cond, r Reg) {
	a := &c.a
	yes, done := a.NewLabel(), a.NewLabel()
	a.Jcc(cond, yes)
	a.Op(Xor, r, r, false)
	a.Jmp(done)
	a.Bind(yes)
	a.MovImm(r, 1)
	a.Bind(done)
}

// divU is RAX = RDX:RAX / src, RDX the remainder, unsigned.
func (c *Compiler) divU(src Reg) { DivU(&c.a, src) }

// layTypedOutZero is a typed integer load's path past the heap, at k's
// label 0: zero stored to register k.r[0], on at its label 1.
func (c *Compiler) layTypedOutZero(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	a.Op(Xor, R8, R8, false)
	a.Store(R12, slotOff(k.r[0]), R8)
	a.Jmp(k.lab(1))
}

// layTypedDivZero is a typed division's path of a zero divisor, at k's
// label 0: zero in R9, on at its label 1.
func (c *Compiler) layTypedDivZero(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	a.Op(Xor, R9, R9, false)
	a.Jmp(k.lab(1))
}

// layTypedOutNaN is a typed float load's path past the heap, at k's label
// 0: NaN stored to register k.r[0], on at its label 1.
func (c *Compiler) layTypedOutNaN(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	a.Load(R8, RDI, c.l.CtxNaN)
	a.Store(R12, slotOff(k.r[0]), R8)
	a.Jmp(k.lab(1))
}
