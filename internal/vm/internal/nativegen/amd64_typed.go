package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// typedAMD64 emits all typed (asm.js) operations on amd64 for the 8-byte
// engine heap.
func typedAMD64(v *variant) (*block, error) {
	loadTypedOffsets()
	g := &nativeGen{a: &Asm{}, v: v}
	a := g.a
	g.exit, g.exitRet, g.exitAfter = a.NewLabel(), a.NewLabel(), a.NewLabel()

	labels := map[bytecode.ROp]Label{}
	var order []bytecode.ROp
	h := func(op bytecode.ROp, body func()) {
		if !v.has(op) {
			return
		}
		a.Align(16)
		l := a.NewLabel()
		a.Bind(l)
		labels[op] = l
		order = append(order, op)
		body()
	}

	reg := func(which byte) (off Reg) {
		switch which {
		case 'A':
			off = RDX
			g.decA(off)
		case 'B':
			off = RSI
			g.decB(off)
		default:
			off = R8
			g.decC(off)
		}
		return off
	}
	ldI := func(dst Reg, which byte) { a.LoadIdx(dst, R12, reg(which), 1, 0) }
	ldF := func(dst XReg, which byte) { a.LoadSDIdx(dst, R12, reg(which), 0) }
	stI := func(src Reg) {
		g.decA(RDX)
		a.StoreIdx(R12, RDX, 1, 0, src)
		g.next()
	}
	stF := func(src XReg) {
		g.decA(RDX)
		a.StoreSDIdx(R12, RDX, 1, 0, src)
		g.next()
	}
	box := func(x XReg) {
		g.decA(RDX)
		a.StoreSDIdx(R12, RDX, 1, 0, x)
		g.next()
	}

	intOp := func(op ALU, imm bool) {
		ldI(R9, 'B')
		if imm {
			g.immSC(RCX)
		} else {
			ldI(RCX, 'C')
		}
		a.Op(op, R9, RCX, false)
		stI(R9)
	}
	shiftOp := func(op Shift, imm bool) {
		ldI(R9, 'B')
		if imm {
			g.immSC(RCX)
		} else {
			ldI(RCX, 'C')
		}
		a.ShiftCL(op, R9, false)
		stI(R9)
	}
	setOp := func(c Cond) {
		ldI(R9, 'B')
		ldI(RCX, 'C')
		a.Op(Cmp, R9, RCX, false)
		a.Setcc(c, R9)
		a.MovZX8(R9, R9)
		stI(R9)
	}
	jump := func(c Cond) {
		tk := a.NewLabel()
		a.Jcc(c, tk)
		g.next()
		a.Bind(tk)
		g.immSC(RCX)
		g.taken(RCX)
	}
	jReg := func(c Cond) {
		ldI(R9, 'A')
		ldI(RCX, 'B')
		a.Op(Cmp, R9, RCX, false)
		jump(c)
	}
	jImm := func(c Cond) {
		ldI(R9, 'A')
		g.immSB(RCX)
		a.Op(Cmp, R9, RCX, false)
		jump(c)
	}
	fcmp := func(x, y byte) {
		ldF(0, x)
		ldF(1, y)
		a.SSEOp(UcomiSD, 0, 1)
	}
	fOp := func(op SSE) {
		ldF(0, 'B')
		ldF(1, 'C')
		a.SSEOp(op, 0, 1)
		stF(0)
	}
	addr := func(shift uint8, out Label) {
		ldI(R9, 'B')
		g.immSC(RCX)
		a.Op(Add, R9, RCX, false)
		a.Movsxd(R9, R9)
		if shift > 0 {
			a.OpImm(And, R9, -(int32(1) << shift), true)
		}
		a.CmpMem(R9, RDI, ncHeapLen, true)
		a.Jcc(CondAE, out)
		a.Load(RSI, RDI, ncHeapBase)
		a.Op(Add, RSI, R9, true)
	}
	loadI := func(shift uint8, load func(dst, base Reg, disp int32)) {
		out := a.NewLabel()
		addr(shift, out)
		load(R8, RSI, 0)
		stI(R8)
		a.Bind(out)
		a.Op(Xor, R8, R8, false)
		stI(R8)
	}
	storeI := func(shift uint8, store func(base Reg, disp int32, src Reg)) {
		out := a.NewLabel()
		addr(shift, out)
		ldI(R8, 'A')
		store(RSI, 0, R8)
		a.Bind(out)
		g.next()
	}
	cell := func() {
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 32, true)
		g.upvalSlot(RSI, R8, R9, RCX)
	}

	h(bytecode.TMov, func() { ldI(R9, 'B'); stI(R9) })
	h(bytecode.TIConst, func() {
		a.MovRR(R9, RAX)
		a.ShiftImm(Shr, R9, 32, true)
		stI(R9)
	})
	h(bytecode.TFConst, func() {
		a.Load(R8, RDI, ncRC)
		a.Load(R8, R8, offRCFloats)
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 32, true)
		a.LoadIdx(R9, R8, RCX, 8, 0)
		stI(R9)
	})
	h(bytecode.TConvI, func() {
		g.decB(RSI)
		g.num(0, RSI)
		g.toInt32(R8, 0)
		stI(R8)
	})
	h(bytecode.TConvF, func() {
		ldI(R9, 'B')
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, g.exit)
		stI(R9)
	})
	h(bytecode.TIBox, func() {
		ldI(R9, 'B')
		a.Cvtsi2sd(0, R9, false)
		box(0)
	})
	h(bytecode.TUBox, func() {
		ldI(R9, 'B')
		a.MovRR32(R9, R9)
		a.Cvtsi2sd(0, R9, true)
		box(0)
	})
	h(bytecode.TFBox, func() {
		ldF(0, 'B')
		g.canon(0)
		box(0)
	})
	h(bytecode.TAdd, func() { intOp(Add, false) })
	h(bytecode.TSub, func() { intOp(Sub, false) })
	h(bytecode.TMul, func() {
		ldI(R9, 'B')
		ldI(RCX, 'C')
		a.Imul32(R9, RCX)
		stI(R9)
	})
	div := func(signed, rem bool) {
		zero := a.NewLabel()
		ldI(R9, 'B')
		ldI(RCX, 'C')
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
			a.Div(RCX)
		}
		res := RAX
		if rem {
			res = RDX
		}
		a.MovRR(R9, res)
		a.Load(RAX, RBX, 0)
		stI(R9)
		a.Bind(zero)
		a.Op(Xor, R9, R9, false)
		stI(R9)
	}
	h(bytecode.TDivS, func() { div(true, false) })
	h(bytecode.TDivU, func() { div(false, false) })
	h(bytecode.TRemS, func() { div(true, true) })
	h(bytecode.TRemU, func() { div(false, true) })
	h(bytecode.TAnd, func() { intOp(And, false) })
	h(bytecode.TOr, func() { intOp(Or, false) })
	h(bytecode.TXor, func() { intOp(Xor, false) })
	h(bytecode.TShl, func() { shiftOp(Shl, false) })
	h(bytecode.TShr, func() { shiftOp(Sar, false) })
	h(bytecode.TUShr, func() { shiftOp(Shr, false) })
	h(bytecode.TAddI, func() { intOp(Add, true) })
	h(bytecode.TAndI, func() { intOp(And, true) })
	h(bytecode.TOrI, func() { intOp(Or, true) })
	h(bytecode.TXorI, func() { intOp(Xor, true) })
	h(bytecode.TShlI, func() { shiftOp(Shl, true) })
	h(bytecode.TShrI, func() { shiftOp(Sar, true) })
	h(bytecode.TUShrI, func() { shiftOp(Shr, true) })
	h(bytecode.TNeg, func() {
		ldI(R9, 'B')
		a.Op(Xor, RCX, RCX, false)
		a.Op(Sub, RCX, R9, false)
		stI(RCX)
	})
	h(bytecode.TNot, func() { ldI(R9, 'B'); a.Not32(R9); stI(R9) })
	h(bytecode.TLNot, func() {
		ldI(R9, 'B')
		a.Op(Test, R9, R9, false)
		a.Setcc(CondE, R9)
		a.MovZX8(R9, R9)
		stI(R9)
	})
	h(bytecode.TLtS, func() { setOp(CondL) })
	h(bytecode.TLeS, func() { setOp(CondLE) })
	h(bytecode.TLtU, func() { setOp(CondB) })
	h(bytecode.TLeU, func() { setOp(CondBE) })
	h(bytecode.TEq, func() { setOp(CondE) })
	h(bytecode.TNe, func() { setOp(CondNE) })
	h(bytecode.TJLtS, func() { jReg(CondL) })
	h(bytecode.TJLeS, func() { jReg(CondLE) })
	h(bytecode.TJLtU, func() { jReg(CondB) })
	h(bytecode.TJLeU, func() { jReg(CondBE) })
	h(bytecode.TJEq, func() { jReg(CondE) })
	h(bytecode.TJNe, func() { jReg(CondNE) })
	h(bytecode.TJLtSI, func() { jImm(CondL) })
	h(bytecode.TJLeSI, func() { jImm(CondLE) })
	h(bytecode.TJGtSI, func() { jImm(CondG) })
	h(bytecode.TJGeSI, func() { jImm(CondGE) })
	h(bytecode.TJEqI, func() { jImm(CondE) })
	h(bytecode.TJNeI, func() { jImm(CondNE) })
	h(bytecode.TJZ, func() { ldI(R9, 'A'); a.Op(Test, R9, R9, false); jump(CondE) })
	h(bytecode.TJNZ, func() { ldI(R9, 'A'); a.Op(Test, R9, R9, false); jump(CondNE) })
	h(bytecode.TFAdd, func() { fOp(AddSD) })
	h(bytecode.TFSub, func() { fOp(SubSD) })
	h(bytecode.TFMul, func() { fOp(MulSD) })
	h(bytecode.TFDiv, func() { fOp(DivSD) })
	h(bytecode.TFNeg, func() { ldI(R9, 'B'); a.MovImm(RCX, 1<<63); a.Op(Xor, R9, RCX, true); stI(R9) })
	h(bytecode.TFAbs, func() { ldI(R9, 'B'); a.MovImm(RCX, 1<<63-1); a.Op(And, R9, RCX, true); stI(R9) })
	h(bytecode.TFSqrt, func() { ldF(0, 'B'); a.SSEOp(SqrtSD, 0, 0); stF(0) })
	h(bytecode.TFRound, func() { ldF(0, 'B'); a.Cvtsd2ss(1, 0); a.Cvtss2sd(0, 1); stF(0) })
	fset := func(x, y byte, c Cond) {
		fcmp(x, y)
		a.Setcc(c, R9)
		a.MovZX8(R9, R9)
		stI(R9)
	}
	h(bytecode.TFLt, func() { fset('C', 'B', CondA) })
	h(bytecode.TFLe, func() { fset('C', 'B', CondAE) })
	h(bytecode.TFEq, func() {
		fcmp('B', 'C')
		a.Setcc(CondE, R9)
		a.Setcc(CondNP, RCX)
		a.Op(And, R9, RCX, false)
		a.MovZX8(R9, R9)
		stI(R9)
	})
	h(bytecode.TFNe, func() {
		fcmp('B', 'C')
		a.Setcc(CondNE, R9)
		a.Setcc(CondP, RCX)
		a.Op(Or, R9, RCX, false)
		a.MovZX8(R9, R9)
		stI(R9)
	})
	h(bytecode.TJFLt, func() { fcmp('B', 'A'); jump(CondA) })
	h(bytecode.TJFNLt, func() { fcmp('B', 'A'); jump(CondBE) })
	h(bytecode.TJFLe, func() { fcmp('B', 'A'); jump(CondAE) })
	h(bytecode.TJFNLe, func() { fcmp('B', 'A'); jump(CondB) })
	h(bytecode.TJFEq, func() {
		fcmp('A', 'B')
		no, tk := a.NewLabel(), a.NewLabel()
		a.Jcc(CondP, no)
		a.Jcc(CondE, tk)
		a.Bind(no)
		g.next()
		a.Bind(tk)
		g.immSC(RCX)
		g.taken(RCX)
	})
	h(bytecode.TJFNe, func() {
		fcmp('A', 'B')
		tk := a.NewLabel()
		a.Jcc(CondP, tk)
		a.Jcc(CondNE, tk)
		g.next()
		a.Bind(tk)
		g.immSC(RCX)
		g.taken(RCX)
	})
	h(bytecode.TI2FS, func() { ldI(R9, 'B'); a.Cvtsi2sd(0, R9, false); stF(0) })
	h(bytecode.TI2FU, func() { ldI(R9, 'B'); a.MovRR32(R9, R9); a.Cvtsi2sd(0, R9, true); stF(0) })
	h(bytecode.TF2I, func() { ldF(0, 'B'); g.toInt32(R8, 0); stI(R8) })
	h(bytecode.TLd8S, func() { loadI(0, a.LoadS8) })
	h(bytecode.TLd8U, func() { loadI(0, a.LoadU8) })
	h(bytecode.TLd16S, func() { loadI(1, a.LoadS16) })
	h(bytecode.TLd16U, func() { loadI(1, a.LoadU16) })
	h(bytecode.TLd32, func() { loadI(2, a.LoadU32) })
	loadF := func(shift uint8, f32 bool) {
		out := a.NewLabel()
		addr(shift, out)
		if f32 {
			a.LoadSS(1, RSI, 0)
			a.Cvtss2sd(0, 1)
		} else {
			a.LoadSD(0, RSI, 0)
		}
		// A NaN of the heap's may have a reference's tag for its bits.
		a.SSEOp(UcomiSD, 0, 0)
		a.Jcc(CondP, out)
		stF(0)
		a.Bind(out)
		a.Load(R8, RDI, ncNaN)
		stI(R8)
	}
	h(bytecode.TLdF32, func() { loadF(2, true) })
	h(bytecode.TLdF64, func() { loadF(3, false) })
	h(bytecode.TSt8, func() { storeI(0, a.Store8) })
	h(bytecode.TSt16, func() { storeI(1, a.Store16) })
	h(bytecode.TSt32, func() { storeI(2, a.Store32) })
	h(bytecode.TStF32, func() {
		out := a.NewLabel()
		addr(2, out)
		ldF(0, 'A')
		a.Cvtsd2ss(1, 0)
		a.MovQFromX(R8, 1)
		a.Store32(RSI, 0, R8)
		a.Bind(out)
		g.next()
	})
	h(bytecode.TStF64, func() { storeI(3, a.Store) })
	h(bytecode.TGGetI, func() {
		cell()
		a.Load(R9, RSI, 0)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, g.exit)
		a.LoadSD(0, RSI, 0)
		g.toInt32(R8, 0)
		stI(R8)
	})
	h(bytecode.TGGetF, func() {
		cell()
		a.Load(R9, RSI, 0)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, g.exit)
		stI(R9)
	})
	h(bytecode.TGSetI, func() {
		cell()
		ldI(R9, 'A')
		a.Cvtsi2sd(0, R9, false)
		a.StoreSD(RSI, 0, 0)
		g.next()
	})
	h(bytecode.TGSetF, func() {
		cell()
		ldF(0, 'A')
		g.canon(0)
		a.StoreSD(RSI, 0, 0)
		g.next()
	})

	for i := 0; i < len(g.late); i++ {
		g.late[i]()
	}
	a.Bind(g.exit)
	a.JmpMem(R13, 8*slotExit)
	a.Bind(g.exitRet)
	a.JmpMem(R13, 8*slotExitRet)

	code, err := a.Finish()
	if err != nil {
		return nil, err
	}
	b := &block{
		code:        code,
		exit:        a.Offset(g.exit),
		exitRet:     a.Offset(g.exitRet),
		at:          make(map[bytecode.ROp]int, len(labels)),
		order:       order,
		resume:      -1,
		typedResume: -1,
		megaEntries: [3]int{-1, -1, -1},
	}
	for op, l := range labels {
		b.at[op] = a.Offset(l)
	}
	return b, nil
}
