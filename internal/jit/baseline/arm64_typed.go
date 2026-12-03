//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"math"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// The arm64 compiler's typed templates (typed.go): the typed handlers'
// (nativegen's arm64_typed.go) over the slots' fixed offsets, as
// amd64_typed.go's are amd64's. An I register's int32 is its word's low
// 32 bits, which the W forms read and write, a result's upper half clear.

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
	ldI := func(dst Reg, r uint16) { c.ldSlot(dst, r) }
	ldF := func(dst XReg, r uint16) { a.LoadF(dst, rgs, slotOff(r)) }
	stI := func(src Reg) { a.Store(rgs, slotOff(A), src) }
	stF := func(src XReg) { a.StoreF(rgs, slotOff(A), src) }
	// box stores the number in x to Value A, where it holds no pointer.
	box := func(x XReg) {
		miss := c.miss(pc, w)
		c.ldPtr(x6, A)
		a.Cbnz(x6, miss, true)
		stF(x)
	}
	intOp := func(alu a64.ALU, imm bool) {
		ldI(x5, B)
		switch {
		case imm && alu == a64.Add:
			a.AddImm(x5, x5, int64(w.SC()), false)
		case imm:
			c.logic(alu, x5, x5, uint64(int64(w.SC())), false)
		default:
			ldI(x1, C)
			a.Op(alu, x5, x5, x1, false)
		}
		stI(x5)
	}
	shiftOp := func(sh a64.Shift, imm bool) {
		ldI(x5, B)
		if imm {
			a.ShiftImm(sh, x5, x5, uint8(w.SC()&31), false)
		} else {
			ldI(x1, C)
			a.ShiftReg(sh, x5, x5, x1, false)
		}
		stI(x5)
	}
	setOp := func(cond Cond) {
		ldI(x5, B)
		ldI(x1, C)
		a.Cmp(x5, x1, false)
		a.Cset(x5, cond)
		stI(x5)
	}
	target := pc + 1 + int(w.SC())
	jump := func(cond Cond) {
		c.jump(pc, w, target, cond)
		c.cache.reset()
	}
	jReg := func(cond Cond) {
		c.flush()
		ldI(x5, A)
		ldI(x1, B)
		a.Cmp(x5, x1, false)
		jump(cond)
	}
	jImm := func(cond Cond) {
		c.flush()
		ldI(x5, A)
		a.CmpImm(x5, int64(w.SB()), false)
		jump(cond)
	}
	fcmp := func(x, y uint16) {
		ldF(0, x)
		ldF(1, y)
		a.FCmp(0, 1)
	}
	fOp := func(op a64.FOp) {
		ldF(0, B)
		ldF(1, C)
		a.FArith(op, 0, 0, 1)
		stF(0)
	}
	// addr puts in x3 the heap element's address, int32(R[B] + SC) with
	// its low bits of the element size cleared, sign-extended; out of the
	// heap it goes to out.
	addr := func(shift uint8, out Label) {
		ldI(x5, B)
		a.AddImm(x5, x5, int64(w.SC()), false)
		a.Sxtw(x5, x5)
		if shift > 0 {
			a.AndImm(x5, x5, ^uint64(1<<shift-1), true)
		}
		c.cmpMem(x5, ctx, l.CtxHeapLen)
		a.BCond(HS, out)
		a.Load(x3, ctx, l.CtxHeapBase)
		a.Op(a64.Add, x3, x3, x5, true)
	}
	loadI := func(shift uint8, load func(dst, base Reg, disp int32)) {
		out, done := a.NewLabel(), a.NewLabel()
		addr(shift, out)
		load(x4, x3, 0)
		stI(x4)
		c.laterK(coldItem{f: ckTypedOutZero, l: labs(out, done), r: [2]uint16{A}})
		a.Bind(done)
	}
	storeI := func(shift uint8, store func(base Reg, disp int32, src Reg)) {
		out := a.NewLabel()
		addr(shift, out)
		ldI(x4, A)
		store(x3, 0, x4)
		a.Bind(out)
	}
	nanCanon := func() {
		done := a.NewLabel()
		a.FCmp(0, 0)
		a.BCond(VC, done)
		a.LoadF(0, ctx, l.CtxNaN)
		a.Bind(done)
	}
	div := func(signed, rem bool) {
		zero, done := a.NewLabel(), a.NewLabel()
		ldI(x5, B)
		ldI(x1, C)
		if signed {
			a.Sxtw(x5, x5)
			a.Sxtw(x1, x1)
		} else {
			a.MovRR32(x5, x5)
			a.MovRR32(x1, x1)
		}
		a.Cbz(x1, zero, true)
		if signed {
			a.Sdiv(x6, x5, x1)
		} else {
			a.Udiv(x6, x5, x1)
		}
		if rem {
			a.Msub(x5, x6, x1, x5)
		} else {
			a.MovRR(x5, x6)
		}
		a.Bind(done)
		stI(x5)
		c.laterK(coldItem{f: ckTypedDivZero, l: labs(zero, done)})
	}
	switch op {
	case bytecode.RNop:
	case bytecode.RJmp:
		c.endBlock()
		c.jump(pc, w, pc+1+int(int32(w.BC())), always)
	case bytecode.TMov:
		ldI(x5, B)
		stI(x5)
	case bytecode.TIConst:
		a.MovImm(x5, uint64(w.BC()))
		stI(x5)
	case bytecode.TFConst:
		if int(w.BC()) >= len(c.t.Floats) {
			return false
		}
		c.const64(x5, math.Float64bits(c.t.Floats[w.BC()]))
		stI(x5)
	case bytecode.TConvI, bytecode.TConvF:
		// A Value that is a number; anything else, which may run code,
		// its handler's.
		miss := c.miss(pc, w)
		ldI(x5, B)
		a.Cmp(x5, tag, true)
		a.BCond(HS, miss)
		if op == bytecode.TConvF {
			stI(x5)
			break
		}
		a.FMovToF(0, x5)
		c.toInt32(x4, 0)
		stI(x4)
	case bytecode.TIBox:
		ldI(x5, B)
		a.Scvtf(0, x5, false)
		box(0)
	case bytecode.TUBox:
		ldI(x5, B)
		a.Ucvtf(0, x5, false)
		box(0)
	case bytecode.TFBox:
		ldF(0, B)
		nanCanon()
		box(0)
	case bytecode.TAdd:
		intOp(a64.Add, false)
	case bytecode.TSub:
		intOp(a64.Sub, false)
	case bytecode.TMul:
		ldI(x5, B)
		ldI(x1, C)
		a.MulW(x5, x5, x1)
		stI(x5)
	case bytecode.TDivS:
		div(true, false)
	case bytecode.TDivU:
		div(false, false)
	case bytecode.TRemS:
		div(true, true)
	case bytecode.TRemU:
		div(false, true)
	case bytecode.TAnd:
		intOp(a64.And, false)
	case bytecode.TOr:
		intOp(a64.Orr, false)
	case bytecode.TXor:
		intOp(a64.Eor, false)
	case bytecode.TShl:
		shiftOp(a64.Lsl, false)
	case bytecode.TShr:
		shiftOp(a64.Asr, false)
	case bytecode.TUShr:
		shiftOp(a64.Lsr, false)
	case bytecode.TAddI:
		intOp(a64.Add, true)
	case bytecode.TAndI:
		intOp(a64.And, true)
	case bytecode.TOrI:
		intOp(a64.Orr, true)
	case bytecode.TXorI:
		intOp(a64.Eor, true)
	case bytecode.TShlI:
		shiftOp(a64.Lsl, true)
	case bytecode.TShrI:
		shiftOp(a64.Asr, true)
	case bytecode.TUShrI:
		shiftOp(a64.Lsr, true)
	case bytecode.TNeg:
		ldI(x5, B)
		a.Neg(x1, x5, false)
		stI(x1)
	case bytecode.TNot:
		ldI(x5, B)
		a.Mvn(x5, x5, false)
		stI(x5)
	case bytecode.TLNot:
		ldI(x5, B)
		a.CmpImm(x5, 0, false)
		a.Cset(x5, EQ)
		stI(x5)
	case bytecode.TLtS:
		setOp(LT)
	case bytecode.TLeS:
		setOp(LE)
	case bytecode.TLtU:
		setOp(LO)
	case bytecode.TLeU:
		setOp(LS)
	case bytecode.TEq:
		setOp(EQ)
	case bytecode.TNe:
		setOp(NE)
	case bytecode.TJLtS:
		jReg(LT)
	case bytecode.TJLeS:
		jReg(LE)
	case bytecode.TJLtU:
		jReg(LO)
	case bytecode.TJLeU:
		jReg(LS)
	case bytecode.TJEq:
		jReg(EQ)
	case bytecode.TJNe:
		jReg(NE)
	case bytecode.TJLtSI:
		jImm(LT)
	case bytecode.TJLeSI:
		jImm(LE)
	case bytecode.TJGtSI:
		jImm(GT)
	case bytecode.TJGeSI:
		jImm(GE)
	case bytecode.TJEqI:
		jImm(EQ)
	case bytecode.TJNeI:
		jImm(NE)
	case bytecode.TJZ, bytecode.TJNZ:
		c.flush()
		ldI(x5, A)
		a.CmpImm(x5, 0, false)
		if op == bytecode.TJZ {
			jump(EQ)
		} else {
			jump(NE)
		}
	case bytecode.TFAdd:
		fOp(a64.FAdd)
	case bytecode.TFSub:
		fOp(a64.FSub)
	case bytecode.TFMul:
		fOp(a64.FMul)
	case bytecode.TFDiv:
		fOp(a64.FDiv)
	case bytecode.TFNeg:
		ldF(0, B)
		a.FNeg(0, 0)
		stF(0)
	case bytecode.TFAbs:
		ldF(0, B)
		a.FAbs(0, 0)
		stF(0)
	case bytecode.TFSqrt:
		ldF(0, B)
		a.FSqrt(0, 0)
		stF(0)
	case bytecode.TFRound:
		ldF(0, B)
		a.FCvtToSingle(1, 0)
		a.FCvtFromSingle(0, 1)
		stF(0)
	case bytecode.TFLt, bytecode.TFLe:
		// x < y as y > x, false of a NaN.
		fcmp(C, B)
		if op == bytecode.TFLt {
			a.Cset(x5, GT)
		} else {
			a.Cset(x5, GE)
		}
		stI(x5)
	case bytecode.TFEq, bytecode.TFNe:
		// == of an ordered pair alone; != of an unordered one too.
		fcmp(B, C)
		if op == bytecode.TFEq {
			a.Cset(x5, EQ)
		} else {
			a.Cset(x5, NE)
		}
		stI(x5)
	case bytecode.TJFLt:
		c.flush()
		fcmp(B, A)
		jump(GT)
	case bytecode.TJFNLt:
		c.flush()
		fcmp(B, A)
		jump(LE)
	case bytecode.TJFLe:
		c.flush()
		fcmp(B, A)
		jump(GE)
	case bytecode.TJFNLe:
		c.flush()
		fcmp(B, A)
		jump(LT)
	case bytecode.TJFEq:
		c.flush()
		fcmp(A, B)
		jump(EQ)
	case bytecode.TJFNe:
		c.flush()
		fcmp(A, B)
		jump(NE)
	case bytecode.TI2FS:
		ldI(x5, B)
		a.Scvtf(0, x5, false)
		stF(0)
	case bytecode.TI2FU:
		ldI(x5, B)
		a.Ucvtf(0, x5, false)
		stF(0)
	case bytecode.TF2I:
		ldF(0, B)
		c.toInt32(x4, 0)
		stI(x4)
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
			a.LoadS(1, x3, 0)
			a.FCvtFromSingle(0, 1)
		} else {
			addr(3, out)
			a.LoadF(0, x3, 0)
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
		a.FCvtToSingle(1, 0)
		a.StoreS(x3, 0, 1)
		a.Bind(out)
	case bytecode.TStF64:
		storeI(3, a.Store)
	case bytecode.TGGetI, bytecode.TGGetF:
		// A module variable's cell, while it holds a number.
		miss := c.miss(pc, w)
		c.upvalAddr(w.BC(), miss)
		a.Load(x5, x3, 0)
		a.Cmp(x5, tag, true)
		a.BCond(HS, miss)
		if op == bytecode.TGGetF {
			stI(x5)
			break
		}
		a.FMovToF(0, x5)
		c.toInt32(x4, 0)
		stI(x4)
	case bytecode.TGSetI, bytecode.TGSetF:
		// A cell that holds no pointer, its number word written.
		miss := c.miss(pc, w)
		c.upvalAddr(w.BC(), miss)
		a.Load(x6, x3, 8)
		a.Cbnz(x6, miss, true)
		if op == bytecode.TGSetI {
			ldI(x5, A)
			a.Scvtf(0, x5, false)
		} else {
			ldF(0, A)
			nanCanon()
		}
		a.StoreF(x3, 0, 0)
	default:
		return false
	}
	c.stats.Owned++
	return true
}

// layTypedOutZero is a typed integer load's path past the heap, at k's
// label 0: zero stored to register k.r[0], on at its label 1.
func (c *Compiler) layTypedOutZero(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	a.Store(rgs, slotOff(k.r[0]), xzr)
	a.B(k.lab(1))
}

// layTypedDivZero is a typed division's path of a zero divisor, at k's
// label 0: zero in x5, on at its label 1.
func (c *Compiler) layTypedDivZero(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	a.MovImm(x5, 0)
	a.B(k.lab(1))
}

// layTypedOutNaN is a typed float load's path past the heap, at k's label
// 0: NaN stored to register k.r[0], on at its label 1.
func (c *Compiler) layTypedOutNaN(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	a.Load(x4, ctx, c.l.CtxNaN)
	a.Store(rgs, slotOff(k.r[0]), x4)
	a.B(k.lab(1))
}
