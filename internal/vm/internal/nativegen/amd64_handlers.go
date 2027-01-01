package nativegen

import (
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

func nativeEmit(v *variant) (*block, error) {
	return nativeEmitWith(&nativeGen{a: &Asm{}, v: v})
}

func ownedAMD64(v *variant) (*block, error) {
	return nativeEmitWith(&nativeGen{a: &Asm{}, v: v, owned: true})
}

func nativeEmitWith(g *nativeGen) (*block, error) {
	v := g.v
	a := g.a
	g.exit, g.exitRet, g.exitAfter = a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.contB, g.contA, g.contSuper = a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.genRet, g.genObj = g.exit, g.exit
	if v.has(bytecode.RYield) {
		g.genRet, g.genObj = a.NewLabel(), a.NewLabel()
	}

	labels := map[bytecode.ROp]Label{}
	// The handlers' bodies, which are emitted once all are known, in
	// handlerOps' order: so any may go to another's label.
	bodies := map[bytecode.ROp]func(){}
	h := func(op bytecode.ROp, body func()) {
		if !v.has(op) {
			return
		}
		labels[op] = a.NewLabel()
		bodies[op] = body
	}

	var far []bytecode.ROp
	farLabels := map[bytecode.ROp]Label{}
	var missing []bytecode.ROp
	label := func(op bytecode.ROp) Label {
		if l, ok := labels[op]; ok {
			return l
		}
		if v.has(op) {
			missing = append(missing, op)
			return a.NewLabel()
		}
		if l, ok := farLabels[op]; ok {
			return l
		}
		farLabels[op] = a.NewLabel()
		far = append(far, op)
		return farLabels[op]
	}

	if v == plain {
		a.Load(RBX, RDI, ncIP)
		a.Load(R12, RDI, ncRegs)
		a.Load(R13, RDI, ncTable)
		a.Load(R15, RDI, ncIC)
		a.Load(R11, RDI, ncBudget)
		a.Load(R10, RDI, ncTagBase)
		g.dispatch()
		g.exitStub()
	}

	// siteSlot resolves the cached global binding's value slot into RSI, a
	// reference to scale from the base it returns (cage), with the owner
	// object's reference in R9 and the property's index in R8, for a site whose
	// epoch is the global one: it was filled with a binding the object has, and
	// since then that object's table has only been appended to (regNoteGlobal).
	// A cache that a collection has emptied names no object, and exits.
	siteSlot := func() Reg {
		g.site(RCX)
		a.LoadU32(R9, RCX, offPCP1)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, g.exit)
		a.LoadS32(R8, RCX, offPCIdx)
		base := g.cage(RCX)
		a.LoadU32IdxScaled(RSI, base, R9, 3, offObjVals)
		a.Op(Add, RSI, R8, true)
		return base
	}
	// globalSlot validates the global epoch for site C and resolves its slot as
	// siteSlot does.
	globalSlot := func(constCheck Label) Reg {
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 48, true)
		a.Load(R8, RDI, ncCC)
		a.CmpMem(RCX, R8, offCCRegEpochs+8, true)
		a.Jcc(CondAE, g.exit)
		a.ShiftImm(Shl, RCX, 3, true)
		a.AddMem(RCX, R8, offCCRegEpochs)
		a.Load(RCX, RCX, 0)
		a.Load(RSI, RDI, ncEpoch)
		a.Load(RSI, RSI, 0)
		a.OpImm(Add, RSI, 1, true)
		a.Op(Cmp, RCX, RSI, true)
		if constCheck != 0 {
			a.Jcc(CondNE, constCheck)
		} else {
			a.Jcc(CondNE, g.exit)
		}
		return siteSlot()
	}

	h(bytecode.RNop, func() { g.next() })
	h(bytecode.RMove, func() {
		g.decB(RSI)
		a.LoadIdx(R9, R12, RSI, 1, 0)
		g.storeRegA(R9)
	})
	h(bytecode.RLoadConst, func() {
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 32, true)
		a.Load(R8, RDI, ncCC)
		a.Load(R8, R8, offCCConsts)
		a.LoadIdx(R9, R8, RCX, 8, 0)
		g.storeRegA(R9)
	})
	h(bytecode.RGetGlobal, func() {
		base := globalSlot(0)
		a.LoadIdx(R9, base, RSI, 8, 0)
		g.storeRegA(R9)
	})
	h(bytecode.RLoadInt, func() {
		a.MovRR(RCX, RAX)
		a.ShiftImm(Sar, RCX, 32, true)
		a.Cvtsi2sd(0, RCX, true)
		g.storeA(0)
	})
	h(bytecode.RLoadUndef, func() { a.Load(R9, RDI, ncUndef); g.storeRegA(R9) })
	h(bytecode.RLoadNull, func() { a.Load(R9, RDI, ncNull); g.storeRegA(R9) })
	h(bytecode.RLoadTrue, func() { a.Load(R9, RDI, ncTrue); g.storeRegA(R9) })
	h(bytecode.RLoadFalse, func() { a.Load(R9, RDI, ncFalse); g.storeRegA(R9) })
	h(bytecode.RLoadUninit, func() { a.Load(R9, RDI, ncUninit); g.storeRegA(R9) })
	h(bytecode.RLoadEmpty, func() { a.Load(R9, RDI, ncEmptyStrVal); g.storeRegA(R9) })
	h(bytecode.RGetUpval, func() {
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 32, true)
		g.upvalSlot(RSI, R8, R9, RCX)
		a.Load(R9, RSI, 0)
		g.storeRegA(R9)
	})
	h(bytecode.RSetUpval, func() {
		done := a.NewLabel()
		g.decA(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 32, true)
		g.upvalSlot(RSI, R8, RDX, RCX)
		a.Store(RSI, 0, R9)
		g.objBarrier(R8, RDX, R9, RCX, done)
		a.Bind(done)
		g.next()
	})
	h(bytecode.RJLtU, func() { g.cmpU(CondA) })
	h(bytecode.RSetGlobal, func() {
		// Written; or, of a constant binding whose epoch the site negated
		// (closureCode.regEpochs), compared bit-for-bit as rhSetGlobal does.
		same := a.NewLabel()
		g.late = append(g.late, func() {
			a.Bind(same)
			a.Op(Add, RCX, RSI, true)
			a.Jcc(CondNE, g.exit)
			base := siteSlot()
			a.LoadIdx(R9, base, RSI, 8, 0)
			g.decA(RDX)
			a.LoadIdx(RSI, R12, RDX, 1, 0)
			a.Op(Cmp, R9, RSI, true)
			a.Jcc(CondNE, g.exit)
			g.next()
		})
		base := globalSlot(same)
		g.decA(RDX)
		a.LoadIdx(RAX, R12, RDX, 1, 0)
		a.StoreIdx(base, RSI, 8, 0, RAX)
		ptr := a.NewLabel()
		a.Op(Cmp, RAX, R10, true)
		a.Jcc(CondAE, ptr)
		g.next()
		g.late = append(g.late, func() {
			a.Bind(ptr)
			a.LeaIdx(RSI, base, R9, 8, 0)
			a.MovRR(R9, RAX)
			g.propStoredPtr(RSI, R8, R9, RCX)
		})
	})
	for _, imm := range []bool{false, true} {
		op := bytecode.RAddProp
		if imm {
			op = bytecode.RAddPropI
		}
		h(op, func() {
			g.decA(RDX)
			g.objectRef(R8, RDX, R9, g.exit)
			if imm {
				g.immSB(R9)
				a.Cvtsi2sd(1, R9, true)
			} else {
				g.decB(RDX)
				g.num(1, RDX)
			}
			g.site(RCX)
			base := g.ownSlot(RDX, R8, g.exit)
			// The property's number is read once, tested in a register and
			// moved to the sum's. Every other handler reads a number twice
			// from memory, to test it and to have it (num): a register's
			// value was stored just before, and a processor forwards the
			// store to a floating-point load 3 or 4 cycles sooner than the
			// move takes, which a loop's counter pays at each turn. A
			// property's was mostly stored a turn before.
			a.LoadIdx(R9, base, R8, 8, 0)
			a.Op(Cmp, R9, R10, true)
			a.Jcc(CondAE, g.exit)
			a.MovQToX(0, R9)
			a.SSEOp(AddSD, 0, 1)
			g.canon(0)
			a.StoreSDIdx(base, R8, 8, 0, 0)
			g.next()
		})
	}
	h(bytecode.RJNLtU, func() { g.cmpU(CondBE) })
	h(bytecode.RJLeU, func() { g.cmpU(CondAE) })
	h(bytecode.RJNLeU, func() { g.cmpU(CondB) })
	h(bytecode.RJEq, func() { g.looseEq(true) })
	h(bytecode.RJNe, func() { g.looseEq(false) })
	h(bytecode.RKeyOfBase, func() {
		key := a.NewLabel()
		g.decC(RSI)
		a.LoadIdx(R9, R12, RSI, 1, 0)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondB, key)
		a.MovRR(RCX, R9)
		a.ShiftImm(Shr, RCX, 32, true)
		a.MovImm(RDX, stringBits>>32)
		a.Op(Cmp, RCX, RDX, true)
		a.Jcc(CondE, key)
		a.MovImm(RDX, symbolBits>>32)
		a.Op(Cmp, RCX, RDX, true)
		a.Jcc(CondNE, g.exit)
		a.Bind(key)
		g.storeRegA(R9)
	})
	h(bytecode.RAdd, func() { g.arith(AddSD, 0) })
	h(bytecode.RSub, func() { g.arith(SubSD, 0) })
	h(bytecode.RMul, func() { g.arith(MulSD, 0) })
	h(bytecode.RAddI, func() { g.arith(AddSD, 1) })
	h(bytecode.RSubI, func() { g.arith(SubSD, 1) })
	h(bytecode.RInc, func() { g.arith(AddSD, 2) })
	h(bytecode.RDec, func() { g.arith(SubSD, 2) })
	h(bytecode.RPostInc, func() { g.postStep(AddSD) })
	h(bytecode.RAndI, func() { g.bitImm(func() { a.Op(And, R9, RCX, false) }) })
	h(bytecode.ROrI, func() { g.bitImm(func() { a.Op(Or, R9, RCX, false) }) })
	h(bytecode.RShlI, func() { g.bitImm(func() { a.ShiftCL(Shl, R9, false) }) })
	h(bytecode.RShrI, func() { g.bitImm(func() { a.ShiftCL(Sar, R9, false) }) })
	h(bytecode.RBitAnd, func() { g.bitReg(bytecode.OpBitAnd, func() { a.Op(And, R9, RCX, false) }) })
	h(bytecode.RJmp, func() {
		g.immBC(RCX)
		g.taken(RCX)
	})
	h(bytecode.RJLt, func() { g.cmp(false, true, CondA, false) })
	h(bytecode.RJNLt, func() { g.cmp(false, true, CondBE, false) })
	h(bytecode.RJNGt, func() { g.cmp(false, false, CondBE, false) })
	h(bytecode.RJGe, func() { g.cmp(false, false, CondAE, false) })
	h(bytecode.RJNGe, func() { g.cmp(false, false, CondB, false) })
	h(bytecode.RJLtI, func() { g.cmp(true, true, CondA, false) })
	h(bytecode.RJNLtI, func() { g.cmp(true, true, CondBE, false) })
	h(bytecode.RJLeI, func() { g.cmp(true, true, CondAE, false) })
	h(bytecode.RJNLeI, func() { g.cmp(true, true, CondB, false) })
	h(bytecode.RJGtI, func() { g.cmp(true, false, CondA, false) })
	h(bytecode.RJNGtI, func() { g.cmp(true, false, CondBE, false) })
	h(bytecode.RJGeI, func() { g.cmp(true, false, CondAE, false) })
	h(bytecode.RJNGeI, func() { g.cmp(true, false, CondB, false) })
	h(bytecode.RJNeI, func() { g.cmp(true, false, CondNE, true) })
	for _, op := range []bytecode.ROp{bytecode.RJmpF, bytecode.RJmpT} {
		jumpIf := op == bytecode.RJmpT
		h(op, func() {
			isTrue, isFalse, notBool, notObj, tagged := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
			g.decA(RDX)
			a.LoadIdx(R9, R12, RDX, 1, 0)
			a.CmpMem(R9, RDI, ncTrue, true)
			a.Jcc(CondE, isTrue)
			a.Bind(notBool)
			a.CmpMem(R9, RDI, ncFalse, true)
			a.Jcc(CondE, isFalse)
			a.Op(Cmp, R9, R10, true)
			a.Jcc(CondAE, tagged)
			a.LoadSDIdx(0, R12, RDX, 0)
			a.SSEOp(XorPD, 1, 1)
			a.SSEOp(UcomiSD, 0, 1)
			a.Jcc(CondP, isFalse)
			a.Jcc(CondE, isFalse)
			a.Jmp(isTrue)

			a.Bind(tagged)
			a.CmpMem(R9, RDI, ncUndef, true)
			a.Jcc(CondE, isFalse)
			a.CmpMem(R9, RDI, ncNull, true)
			a.Jcc(CondE, isFalse)
			// Object: true unless objHTMLDDA.
			g.checkTagRef(R8, R9, RCX, objTagHigh, notObj)
			g.refToPtr(RCX, R8, RSI)
			a.LoadU16(RCX, RCX, offHdrAux16)
			a.OpImm(And, RCX, int32(objHTMLDDA), false)
			a.Jcc(CondNE, isFalse)
			a.Jmp(isTrue)

			a.Bind(notObj)
			// String: true iff Length != 0.
			g.checkTagRef(R8, R9, RCX, strTagHigh, g.exit)
			g.refToPtr(RCX, R8, RSI)
			a.LoadU32(RCX, RCX, offStrLength)
			a.Op(Test, RCX, RCX, false)
			a.Jcc(CondE, isFalse)

			a.Bind(isTrue)
			if jumpIf {
				g.immBC(RCX)
				g.taken(RCX)
				a.Bind(isFalse)
				g.next()
			} else {
				g.next()
				a.Bind(isFalse)
				g.immBC(RCX)
				g.taken(RCX)
			}
		})
	}
	h(bytecode.RJEqI, func() {
		ne := a.NewLabel()
		g.decA(RDX)
		g.num(0, RDX)
		g.immSB(RCX)
		a.Cvtsi2sd(1, RCX, true)
		a.SSEOp(UcomiSD, 0, 1)
		a.Jcc(CondP, ne)
		a.Jcc(CondNE, ne)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(ne)
		g.next()
	})
	h(bytecode.RUnary, func() {
		pos, not := a.NewLabel(), a.NewLabel()
		g.decB(RSI)
		g.num(0, RSI)
		a.MovRR32(R8, RAX)
		a.ShiftImm(Shr, R8, 8, false)
		a.OpImm(And, R8, 0xFF, false)
		a.OpImm(Cmp, R8, int32(bytecode.OpPos), false)
		a.Jcc(CondE, pos)
		a.OpImm(Cmp, R8, int32(bytecode.OpToNumeric), false)
		a.Jcc(CondE, pos)
		a.OpImm(Cmp, R8, int32(bytecode.OpBitNot), false)
		a.Jcc(CondE, not)
		a.OpImm(Cmp, R8, int32(bytecode.OpNeg), false)
		a.Jcc(CondNE, g.exit)
		a.MovImm(RCX, 1<<63)
		a.MovQToX(1, RCX)
		a.SSEOp(XorPD, 0, 1)
		a.Bind(pos)
		g.canon(0)
		g.storeA(0)
		a.Bind(not)
		g.toInt32(R9, 0)
		a.OpImm(Xor, R9, -1, false)
		a.Cvtsi2sd(0, R9, false)
		g.storeA(0)
	})
	for _, op := range []bytecode.ROp{bytecode.RJNull, bytecode.RJNotNull} {
		jumpIfNull := op == bytecode.RJNull
		h(op, func() {
			isNull, notNull := a.NewLabel(), a.NewLabel()
			g.decA(RDX)
			a.LoadIdx(R9, R12, RDX, 1, 0)
			a.CmpMem(R9, RDI, ncNull, true)
			a.Jcc(CondE, isNull)
			// X & RNullStrict != 0: strict === null / !== null.
			a.LoadU8(RCX, RBX, 1)
			a.OpImm(And, RCX, bytecode.RNullStrict, false)
			a.Jcc(CondNE, notNull)
			a.CmpMem(R9, RDI, ncUndef, true)
			a.Jcc(CondE, isNull)
			// Check HTMLDDA if object.
			g.checkTagRef(R8, R9, RCX, objTagHigh, notNull)
			g.refToPtr(RCX, R8, RSI)
			a.LoadU16(RCX, RCX, offHdrAux16)
			a.OpImm(And, RCX, int32(objHTMLDDA), false)
			a.Jcc(CondNE, g.exit)
			if jumpIfNull {
				a.Bind(notNull)
				g.next()
				a.Bind(isNull)
			} else {
				a.Jmp(notNull)
				a.Bind(isNull)
				g.next()
				a.Bind(notNull)
			}
			g.immSC(RCX)
			g.taken(RCX)
		})
	}
	h(bytecode.RGetMethodW, func() {
		prim, storeMethod := a.NewLabel(), a.NewLabel()
		g.decB(RSI)
		a.LoadIdx(R8, R12, RSI, 1, 0)
		a.Store(RDI, scr(sV0), R8)
		g.checkTagRef(R8, R8, R9, objTagHigh, prim)
		g.site(RCX)
		g.megaReadValue()
		a.Bind(storeMethod)
		g.decA(RDX)
		a.StoreIdx(R12, RDX, 1, 0, R9)
		a.Load(R8, RDI, scr(sV0))
		a.StoreIdx(R12, RDX, 1, 8, R8)
		g.next()

		g.late = append(g.late, func() {
			a.Bind(prim)
			isNum, haveProto := a.NewLabel(), a.NewLabel()
			a.Load(RDX, RDI, ncRT)
			a.Load(RDX, RDX, offRtRealm)
			a.Op(Cmp, R8, R10, true)
			a.Jcc(CondB, isNum)
			g.checkTagRef(R9, R8, RCX, strTagHigh, g.exit)
			a.Load(RCX, RDI, ncProtoStr)
			a.Op(Add, RCX, RDX, true)
			a.LoadU32(R9, RCX, 0)
			a.Jmp(haveProto)
			a.Bind(isNum)
			a.Load(RCX, RDI, ncProtoNum)
			a.Op(Add, RCX, RDX, true)
			a.LoadU32(R9, RCX, 0)
			a.Bind(haveProto)
			a.Op(Test, R9, R9, false)
			a.Jcc(CondE, g.exit)
			// name = cc.names[rc.siteName[w.C()]] in R8.
			a.MovRR(RCX, RAX)
			a.ShiftImm(Shr, RCX, 48, true)
			a.Load(RSI, RDI, ncRC)
			a.Load(RSI, RSI, offRCSiteName)
			a.LeaIdx(RSI, RSI, RCX, 4, 0)
			a.LoadU32(RCX, RSI, 0)
			a.Load(RSI, RDI, ncCC)
			a.Load(RSI, RSI, offCCNames)
			a.LeaIdx(RSI, RSI, RCX, 4, 0)
			a.LoadU32(R8, RSI, 0)
			// pe = &realm.primProps[name & 63] in RCX.
			a.MovRR32(RCX, R8)
			a.OpImm(And, RCX, 63, false)
			a.ImulImm(RCX, RCX, sizePrimEntry, true)
			a.AddMem(RDX, RDI, ncPrimProps)
			a.Op(Add, RCX, RDX, true)
			a.CmpMem(R8, RCX, offPEKey, false)
			a.Jcc(CondNE, g.exit)
			a.CmpMem(R9, RCX, offPEProto, false)
			a.Jcc(CondNE, g.exit)
			a.Load(RSI, RCX, offPEShape)
			a.Op(Test, RSI, RSI, true)
			a.Jcc(CondE, g.exit)
			a.TestMem8(RSI, offShapeMarks, shapeDropped)
			a.Jcc(CondNE, g.exit)
			a.LoadU32(RDX, RSI, offShapeRecordID)
			a.Op(Test, RDX, RDX, false)
			a.Jcc(CondE, g.exit)
			base := g.cage(RSI)
			a.LeaIdx(RSI, base, R9, 8, 0)
			a.CmpMem(RDX, RSI, offHdrAux32, false)
			a.Jcc(CondNE, g.exit)
			a.LoadU32(RDX, RSI, offObjVals)
			base = g.cage(RSI)
			a.LeaIdx(RSI, base, RDX, 8, 0)
			a.LoadS32(RDX, RCX, offPEIdx)
			a.LoadIdx(R9, RSI, RDX, 8, 0)
			a.Jmp(storeMethod)
		})
	})
	h(bytecode.RJSEqI, func() {
		notNum := a.NewLabel()
		g.decA(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, notNum)
		a.LoadSDIdx(0, R12, RDX, 0)
		g.immSB(RCX)
		a.Cvtsi2sd(1, RCX, true)
		a.SSEOp(UcomiSD, 0, 1)
		a.Jcc(CondP, notNum)
		a.Jcc(CondNE, notNum)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(notNum)
		g.next()
	})
	h(bytecode.RJSEq, func() { g.strictEq(true) })
	h(bytecode.RJSNe, func() { g.strictEq(false) })
	h(bytecode.RJSNeI, func() {
		tk := a.NewLabel()
		g.decA(RDX)
		g.numOr(0, RDX, tk)
		g.immSB(RCX)
		a.Cvtsi2sd(1, RCX, true)
		a.SSEOp(UcomiSD, 0, 1)
		a.Jcc(CondP, tk)
		a.Jcc(CondNE, tk)
		g.next()
		a.Bind(tk)
		g.immSC(RCX)
		g.taken(RCX)
	})
	getProp := func() {
		g.decB(RSI)
		g.objectRef(R8, RSI, R9, g.exit)
		g.site(RCX)
		g.megaReadValue()
		g.storeRegA(R9)
	}
	h(bytecode.RGetProp, getProp)
	h(bytecode.RGetMethod, getProp)
	h(bytecode.RSetProp, func() {
		poly, ownStore, add, trans, length, mega, store, indexed, deep :=
			a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
			a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
			a.NewLabel()
		// The object is read and written by its reference, scaled, as a met
		// property's read does it (readSlotOr): its address is made for a
		// pointer's barrier and past a miss alone.
		ptr, miss := a.NewLabel(), a.NewLabel()
		g.decA(RDX)
		g.objectRef(R8, RDX, R9, g.exit)
		g.decB(RDX)
		g.site(RCX)
		base := g.cage(RSI)
		a.LoadU32IdxScaled(RAX, base, R8, 3, offHdrAux32)
		a.CmpMem(RAX, RCX, offPCOwnShapeID, false)
		a.Jcc(CondNE, miss)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		a.LoadU32IdxScaled(RAX, base, R8, 3, offObjVals)
		a.LoadS32(RDX, RCX, offPCIdx)
		a.Op(Add, RAX, RDX, true)
		a.StoreIdx(base, RAX, 8, 0, R9)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, ptr)
		g.next()
		g.noteMegaEntry(mega)
		g.late = append(g.late, func() {
			// The owner's flags by its reference too, and both at once: that its
			// values lie in it, and that it is told of already or young. Its
			// address is made where the store may have to be told of.
			a.Bind(ptr)
			told := a.NewLabel()
			want := int32(heapFlagLogged)<<hdrWordBit(offHdrFlags) | int32(objInlineProps)<<hdrWordBit(offHdrAux16)
			a.LoadU32IdxScaled(RAX, base, R8, 3, offHdrKind)
			a.OpImm(And, RAX, want, false)
			a.OpImm(Cmp, RAX, want, false)
			a.Jcc(CondNE, told)
			g.next()
			a.Bind(told)
			a.LeaIdx(RSI, base, R8, 8, 0)
			a.MovRR(R8, RDX)
			g.propStoredPtr(RSI, R8, R9, RCX)
			a.Bind(ownStore)
			a.Load(R9, RDX, 0)
			a.LoadU32(RAX, RSI, offObjVals)
			a.LoadS32(R8, RCX, offPCIdx)
			a.LeaIdx(RDX, g.cage(RCX), RAX, 8, 0)
			a.StoreIdx(RDX, R8, 8, 0, R9)
			g.propStored(RSI, R8, R9, RCX)
			a.Bind(miss)
			// The layout's number in R8, &regs[B] in RDX and the instruction
			// for what follows.
			a.LeaIdx(RSI, base, R8, 8, 0)
			a.MovRR(R8, RAX)
			a.Load(RAX, RBX, 0)
			a.Op(Add, RDX, R12, true)
			a.Bind(add)
			a.LoadU32(R9, RCX, offPCShapeID)
			a.Op(Cmp, R8, R9, false)
			a.Jcc(CondNE, poly)
			a.Bind(trans)
			g.addTransition(g.exit, store)
			g.polyOwnStore(poly, ownStore, trans, length)
			g.arrayLength(length, mega)
		})
		if g.op == bytecode.RSetProp {
			g.deep, g.hasDeep = deep, true
		}
		g.mega = append(g.mega, func() { g.megaWrite(mega, store, indexed, deep) })
		g.megaIdx = append(g.megaIdx, func() { g.megaWriteIndexed(indexed, deep) })
	})

	// Dense array element reads/writes (ArrayHeader.Elems -> ValueArrayHeader).
	// loadDenseElems puts the elements' ref in elemsRef, their address in
	// elemsPtr and their count in lenReg, and goes to miss for an object that
	// can have none (objHasExt) or whose elements are its frame's
	// (objMappedArguments). Every object with an ExoticHeader has objHasExt:
	// a typed array comes out with no elements and a count of 0, so that the
	// caller tells it from an array where the index is not below the count.
	mayHaveElems := func(objPtr, tmp Reg, extraForbid objFlags, miss Label) {
		a.LoadU16(tmp, objPtr, offHdrAux16)
		a.OpImm(And, tmp, int32(objHasExt|objMappedArguments|extraForbid), false)
		a.OpImm(Cmp, tmp, int32(objHasExt), false)
		a.Jcc(CondNE, miss)
	}
	loadDenseElems := func(objPtr, elemsPtr, elemsRef, lenReg Reg, extraForbid objFlags, miss Label) {
		if elemsPtr == elemsRef {
			panic("nativegen: loadDenseElems requires distinct elemsPtr and elemsRef")
		}
		mayHaveElems(objPtr, lenReg, extraForbid, miss)
		a.LoadU32(elemsRef, objPtr, offArrElems)
		a.LoadU32(lenReg, objPtr, offArrLen)
		base := g.cage(elemsPtr)
		a.LeaIdx(elemsPtr, base, elemsRef, 8, 0)
	}
	// numToUint32 converts float64 in x into uint32 index in dst; exits if not
	// exact non-negative uint32.
	numToUint32 := func(dst Reg, x XReg) {
		// The low half alone converted back: no other number equals it.
		a.Cvttsd2si(dst, x)
		a.MovRR32(dst, dst)
		a.Cvtsi2sd(1, dst, true)
		a.SSEOp(UcomiSD, x, 1)
		a.Jcc(CondP, g.exit)
		a.Jcc(CondNE, g.exit)
	}

	// denseElem puts in R9 the element at the index in R8 of the object at
	// RSI, or goes to miss, as loadDenseElems does, with nothing but R9
	// changed: a typed array's way to its own path. RCX is its scratch.
	denseElem := func(miss Label) {
		mayHaveElems(RSI, R9, 0, miss)
		a.CmpMem(R8, RSI, offArrLen, false)
		a.Jcc(CondAE, miss)
		a.LoadU32(R9, RSI, offArrElems)
		base := g.cage(RCX)
		a.LeaIdx(RCX, base, R9, 8, 0)
		a.LoadIdx(R9, RCX, R8, 8, 0)
	}

	checkNotHole := func(val Reg) {
		ok, chk := a.NewLabel(), a.NewLabel()
		a.Op(Cmp, val, R10, true)
		a.Jcc(CondAE, chk)
		a.Bind(ok)
		g.late = append(g.late, func() {
			a.Bind(chk)
			a.CmpMem(val, RDI, ncHole, true)
			a.Jcc(CondE, g.exit)
			a.Jmp(ok)
		})
	}
	h(bytecode.RGetIndex, func() {
		str, have, typed, big := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		g.decB(RSI)
		g.object(RSI, R8, RSI, R9)
		g.decC(RDX)
		g.numOr(0, RDX, str)
		numToUint32(R8, 0)
		a.Bind(have)
		denseElem(typed)
		checkNotHole(R9)
		g.storeRegA(R9)
		g.late = append(g.late, func() {
			a.Bind(str)
			a.LoadIdx(R9, R12, RDX, 1, 0)
			g.keyIndex()
			a.MovRR(R8, RCX)
			a.Jmp(have)
			a.Align(64)
			a.Bind(typed)
			a.MovRR(RCX, R8)
			g.typedRead(RSI, RCX, &big)
			g.storeA(0)
			a.Bind(big)
			g.typedBigRead()
		})
	})
	h(bytecode.RGetIndexI, func() {
		typed, big := a.NewLabel(), a.NewLabel()
		g.decB(RSI)
		g.object(RSI, R8, RSI, R9)
		a.MovRR(R8, RAX)
		a.ShiftImm(Shr, R8, 48, true)
		denseElem(typed)
		checkNotHole(R9)
		g.storeRegA(R9)
		g.late = append(g.late, func() {
			a.Align(64)
			a.Bind(typed)
			a.MovRR(RCX, R8)
			g.typedRead(RSI, RCX, &big)
			g.storeA(0)
			a.Bind(big)
			g.typedBigRead()
		})
	})
	h(bytecode.RGetIndexPre, func() {
		g.decB(RSI)
		g.object(RSI, R8, RSI, R9)
		g.decC(RDX)
		g.num(0, RDX)
		// k = key + int8(X)
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shl, RCX, 48, true)
		a.ShiftImm(Sar, RCX, 56, true)
		a.Cvtsi2sd(1, RCX, true)
		a.SSEOp(AddSD, 0, 1)
		numToUint32(R8, 0)
		loadDenseElems(RSI, RCX, R9, RDX, 0, g.exit)
		a.Op(Cmp, R8, RDX, false)
		a.Jcc(CondAE, g.exit)
		a.LoadIdx(R9, RCX, R8, 8, 0)
		checkNotHole(R9)
		g.decC(RDX)
		a.StoreSDIdx(R12, RDX, 1, 0, 0)
		g.storeRegA(R9)
	})
	h(bytecode.RGetIndexPost, func() {
		g.decB(RSI)
		g.object(RSI, R8, RSI, R9)
		g.decC(RDX)
		g.num(0, RDX)
		numToUint32(R8, 0)
		loadDenseElems(RSI, RCX, R9, RDX, 0, g.exit)
		a.Op(Cmp, R8, RDX, false)
		a.Jcc(CondAE, g.exit)
		a.LoadIdx(R9, RCX, R8, 8, 0)
		checkNotHole(R9)
		// R[C] = key + int8(X)
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shl, RCX, 48, true)
		a.ShiftImm(Sar, RCX, 56, true)
		a.Cvtsi2sd(1, RCX, true)
		a.SSEOp(AddSD, 0, 1)
		g.canon(0)
		g.decC(RDX)
		a.StoreSDIdx(R12, RDX, 1, 0, 0)
		g.storeRegA(R9)
	})
	// checkCleanArrayChain verifies that objPtr (in RSI) is a dense plain
	// ClassArray with no index keys on itself or its prototype chain (and no
	// elements on its prototypes), matching Runtime.fillHole / appendElem.
	// Clobbers RAX, RCX, RDX, R9; preserves RSI and R8.
	checkCleanArrayChain := func(miss Label, needLenWritable bool) {
		a.LoadU8(R9, RSI, offHdrKind)
		a.OpImm(Cmp, R9, int32(ClassArray), false)
		a.Jcc(CondNE, miss)
		want := objExtensible | objHasExt
		if needLenWritable {
			want |= objArrayLengthWritable
		}
		forbid := objHasSparseElements | objMappedArguments | objSharedElems | objPolyProto | objElemsWatched
		a.LoadU16(R9, RSI, offHdrAux16)
		a.OpImm(And, R9, int32(want|forbid), false)
		a.OpImm(Cmp, R9, int32(want), false)
		a.Jcc(CondNE, miss)
		a.MovRR(RCX, RSI)
		loop, okChain := a.NewLabel(), a.NewLabel()
		a.Bind(loop)
		a.LoadU32(R9, RCX, offHdrAux32)
		a.Load(RDX, RDI, ncRT)
		a.CmpMem(R9, RDX, offRtShapeTable+8, true)
		a.Jcc(CondAE, miss)
		a.Load(RDX, RDX, offRtShapeTable)
		a.LoadIdx(RDX, RDX, R9, 8, 0)
		a.Op(Test, RDX, RDX, true)
		a.Jcc(CondE, okChain)
		a.Load(R9, RDX, offShapeIndex)
		noIdx, idxOK := a.NewLabel(), a.NewLabel()
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, noIdx)
		a.TestMem8(R9, offIdxIndexKeys, 0xFF)
		a.Jcc(CondNE, miss)
		a.Jmp(idxOK)
		a.Bind(noIdx)
		a.LoadS32(R9, RDX, offShapeN)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondNE, miss)
		a.Bind(idxOK)
		a.LoadU32(R9, RDX, offShapeProto)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, okChain)
		base := g.cage(RAX)
		a.LeaIdx(RCX, base, R9, 8, 0)
		a.LoadU8(R9, RCX, offHdrKind)
		protoOK := a.NewLabel()
		a.OpImm(Cmp, R9, int32(ClassObject), false)
		a.Jcc(CondE, protoOK)
		a.OpImm(Cmp, R9, int32(ClassArray), false)
		a.Jcc(CondNE, miss)
		a.Bind(protoOK)
		a.LoadU16(R9, RCX, offHdrAux16)
		a.OpImm(And, R9, int32(objPolyProto), false)
		a.Jcc(CondNE, miss)
		a.LoadU16(R9, RCX, offHdrAux16)
		a.OpImm(And, R9, int32(objHasExt), false)
		a.Jcc(CondE, loop)
		a.LoadU32(R9, RCX, offArrLen)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondNE, miss)
		a.Jmp(loop)
		a.Bind(okChain)
	}
	// elemByRef finds the element at the index in R8 of the object whose
	// reference is in RSI, a dense array of its own elements: their reference in
	// RDX and the element's, to scale from the cage's base, in R9. It goes to
	// miss for another object and to past for an index not below the length.
	// The handlers are no owned variant's.
	elemByRef := func(miss, past Label) {
		// The header's first word at once, its kind, flags and Aux16
		// (mayHaveElems).
		if offHdrAux16 != offHdrKind+2 {
			panic("nativegen: an object's Aux16 is not in its header's first word")
		}
		has := uint32(objHasExt) << 16
		a.LoadU32IdxScaled(R9, cageReg, RSI, 3, offHdrKind)
		a.OpImm(And, R9, int32(uint32(objHasExt|objMappedArguments|objSharedElems)<<16), false)
		a.OpImm(Cmp, R9, int32(has), false)
		a.Jcc(CondNE, miss)
		a.CmpIdx32(R8, cageReg, RSI, 8, offArrLen)
		a.Jcc(CondAE, past)
		a.LoadU32IdxScaled(RDX, cageReg, RSI, 3, offArrElems)
		a.LeaIdx(R9, RDX, R8, 1, 0)
	}
	// addElem adds the number in X1 to that element, a number.
	addElem := func() {
		elemByRef(g.exit, g.exit)
		g.numIdx(0, cageReg, R9, 8, 0, g.exit)
		a.SSEOp(AddSD, 0, 1)
		g.canon(0)
		a.StoreSDIdx(cageReg, R9, 8, 0, 0)
		g.next()
	}
	// setIndexBody stores to the object whose reference is in RSI at the index
	// in R8. A dense array's element is found by the references alone, scaled
	// from the cage's base (these handlers are no owned variant's): each
	// address made of one would hold up the loads behind it.
	setIndexBody := func() {
		done, bar, chkHole, past, doStore, noElems, typed, bigW :=
			a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
			a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		elemByRef(noElems, past)
		// By its tag's half: the old value is as often an object as a number.
		a.CmpIdx32Imm(cageReg, R9, 8, 4, int32(holeTagHigh))
		a.Jcc(CondE, chkHole)
		a.Bind(doStore)
		g.decC(RCX)
		a.LoadIdx(RCX, R12, RCX, 1, 0)
		a.StoreIdx(cageReg, R9, 8, 0, RCX)
		a.Op(Cmp, RCX, R10, true)
		a.Jcc(CondAE, bar)
		a.Bind(done)
		g.next()
		g.late = append(g.late, func() {
			// 12 bytes into a line: there the kinds' stores, which are jumped
			// over one after another, lie across the fewest lines.
			a.Align(64)
			a.Nop(8)
			a.Bind(noElems)
			a.LeaIdx(RSI, cageReg, RSI, 8, 0) // 4 bytes
			a.Bind(typed)
			a.MovRR(RCX, R8)
			g.decC(RDX)
			g.numOr(1, RDX, bigW)
			g.typedWrite(RSI, RCX)
			g.next()
			a.Bind(bigW)
			g.typedBigWrite(RSI, RCX)
			g.next()

			a.Bind(chkHole)
			a.Store(RDI, scr(sV1), RDX)
			a.LeaIdx(RSI, cageReg, RSI, 8, 0)
			checkCleanArrayChain(g.exit, false)
			a.Load(RDX, RDI, scr(sV1))
			a.LeaIdx(R9, RDX, R8, 1, 0)
			a.Load(RAX, RBX, 0)
			a.Jmp(doStore)

			a.Bind(past)
			a.LeaIdx(RSI, cageReg, RSI, 8, 0)
			a.LoadU32(RDX, RSI, offArrElems)
			a.Op(Test, RDX, RDX, false)
			a.Jcc(CondE, typed)
			a.CmpMem(R8, RSI, offArrLen, false)
			a.Jcc(CondNE, g.exit)
			base := g.cage(RCX)
			a.LeaIdx(RCX, base, RDX, 8, 0)
			a.LoadU32(R9, RCX, -heapValueArrayHdrSize+offVAAllocCap)
			a.Op(Cmp, R8, R9, false)
			a.Jcc(CondAE, g.exit)
			a.Store(RDI, scr(sV0), RCX)
			a.Store(RDI, scr(sV1), RDX)
			checkCleanArrayChain(g.exit, true)
			a.Load(RCX, RDI, scr(sV0))
			a.Load(RDX, RDI, scr(sV1))
			a.Load(RAX, RBX, 0)
			g.decC(R9)
			a.LoadIdx(R9, R12, R9, 1, 0)
			a.StoreIdx(RCX, R8, 8, 0, R9)
			a.Lea(RAX, R8, 1)
			skipInit := a.NewLabel()
			a.CmpMem(RAX, RCX, -heapValueArrayHdrSize+offVAInitLen, false)
			a.Jcc(CondBE, skipInit)
			a.Store32(RCX, -heapValueArrayHdrSize+offVAInitLen, RAX)
			a.Bind(skipInit)
			a.Store32(RSI, offArrLen, RAX)
			a.Op(Cmp, R9, R10, true)
			a.Jcc(CondB, done)
			a.MovRR(RCX, R9)
			a.Bind(bar)
			g.elemStoredPtr(RDX, R8, RCX, RSI)
		})
	}
	keyed := a.NewLabel()
	h(bytecode.RSetIndex, func() {
		g.decA(RSI)
		g.objectRef(RSI, RSI, R9, g.exit)
		g.decB(RDX)
		noNum := a.NewLabel()
		g.numOr(0, RDX, noNum)
		numToUint32(R8, 0)
		setIndexBody()
		g.late = append(g.late, func() {
			a.Bind(noNum)
			a.LeaIdx(RSI, cageReg, RSI, 8, 0)
			a.Bind(keyed)
			a.LoadIdx(R9, R12, RDX, 1, 0)
			g.keyedStore()
		})
	})
	h(bytecode.RSetIndexI, func() {
		g.decA(RSI)
		g.objectRef(RSI, RSI, R9, g.exit)
		a.MovRR(R8, RAX)
		a.ShiftImm(Shr, R8, 32, true)
		a.OpImm(And, R8, 0xFFFF, false)
		setIndexBody()
	})

	// typeIndex maps the 8-byte engine-heap Value in R9 to its typeof index
	// (0..7) in RCX, exiting on Proxy or unknown tags. Preserves RAX.
	typeIndex := func() {
		done, notNum, chkOther, isBig := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, notNum)
		a.MovImm(RCX, uint64(typeNumber))
		a.Jmp(done)

		a.Bind(notNum)
		g.checkTagRef(R8, R9, RDX, objTagHigh, chkOther)
		g.refToPtr(RSI, R8, RDX)
		a.LoadU16(R8, RSI, offHdrAux16)
		a.MovImm(RCX, uint64(typeUndefined))
		a.OpImm(And, R8, int32(objHTMLDDA), false)
		a.Jcc(CondNE, done)
		a.LoadU8(R8, RSI, offHdrKind)
		a.MovImm(RCX, uint64(typeFunction))
		a.OpImm(Cmp, R8, int32(ClassFunction), false)
		a.Jcc(CondE, done)
		a.OpImm(Cmp, R8, int32(ClassProxy), false)
		a.Jcc(CondE, g.exit)
		a.MovImm(RCX, uint64(typeObject))
		a.Jmp(done)

		a.Bind(chkOther)
		a.CmpMem(R9, RDI, ncShortBig, true)
		a.Jcc(CondAE, isBig)
		a.MovRR(R8, R9)
		a.ShiftImm(Shr, R8, 32, true)
		notStr := a.NewLabel()
		a.MovImm(RDX, stringBits>>32)
		a.Op(Cmp, R8, RDX, true)
		a.Jcc(CondNE, notStr)
		a.MovImm(RCX, uint64(typeString))
		a.Jmp(done)
		a.Bind(notStr)
		notUndef := a.NewLabel()
		a.MovImm(RDX, tagUndefined>>32)
		a.Op(Cmp, R8, RDX, true)
		a.Jcc(CondNE, notUndef)
		a.MovImm(RCX, uint64(typeUndefined))
		a.Jmp(done)
		a.Bind(notUndef)
		notNull := a.NewLabel()
		a.MovImm(RDX, tagNull>>32)
		a.Op(Cmp, R8, RDX, true)
		a.Jcc(CondNE, notNull)
		a.MovImm(RCX, uint64(typeObject))
		a.Jmp(done)
		a.Bind(notNull)
		notBool := a.NewLabel()
		a.MovImm(RDX, tagBool>>32)
		a.Op(Cmp, R8, RDX, true)
		a.Jcc(CondNE, notBool)
		a.MovImm(RCX, uint64(typeBoolean))
		a.Jmp(done)
		a.Bind(notBool)
		notSym := a.NewLabel()
		a.MovImm(RDX, symbolBits>>32)
		a.Op(Cmp, R8, RDX, true)
		a.Jcc(CondNE, notSym)
		a.MovImm(RCX, uint64(typeSymbol))
		a.Jmp(done)
		a.Bind(notSym)
		a.MovImm(RDX, heapBigBits>>32)
		a.Op(Cmp, R8, RDX, true)
		a.Jcc(CondNE, g.exit)
		a.Bind(isBig)
		a.MovImm(RCX, uint64(typeBigInt))
		a.Bind(done)
	}
	h(bytecode.RTypeof, func() {
		g.decB(RSI)
		a.LoadIdx(R9, R12, RSI, 1, 0)
		typeIndex()
		a.Load(R8, RDI, ncTypeofs)
		a.LeaIdx(R8, R8, RCX, 4, 0)
		a.LoadU32(R8, R8, 0)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, g.exit)
		a.Load(R9, RDI, ncStrBits)
		a.Op(Or, R9, R8, true)
		g.storeRegA(R9)
	})
	h(bytecode.RIn, func() {
		// R[A] = R[B] in R[C]: a string key's answer the realm's in cache
		// remembers of an object's layout and chain (hasCached), a number's
		// by inIndex; anything else Go's, which fills the cache.
		index := a.NewLabel()
		g.decC(RSI)
		g.object(RSI, R8, RSI, R9)
		g.decB(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondB, index)
		a.LoadU16(R8, RSI, offHdrAux16)
		a.OpImm(And, R8, int32(objPolyProto), false)
		a.Jcc(CondNE, g.exit)
		g.checkTagRef(RDX, R9, RCX, strTagHigh, g.exit)
		a.LoadU32(R9, RSI, offHdrAux32)
		a.Load(RCX, RDI, ncRT)
		a.CmpMem(R9, RCX, offRtShapeTable+8, true)
		a.Jcc(CondAE, g.exit)
		a.Load(RCX, RCX, offRtShapeTable)
		a.LoadIdx(RCX, RCX, R9, 8, 0)
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondE, g.exit)
		a.MovRR(R8, RDX)
		a.ShiftImm(Shr, R8, 1, true)
		a.MovRR(R9, RCX)
		a.ShiftImm(Shr, R9, 4, true)
		a.Op(Xor, R8, R9, true)
		a.MovImm(R9, hasCacheMul)
		a.Imul(R8, R9)
		a.ShiftImm(Shr, R8, 64-hasCacheBits+hasCacheWaysLog, true)
		a.ShiftImm(Shl, R8, hasCacheWaysLog, true)
		a.MovImm(R9, uint64(sizeHasEntry))
		a.Imul(R8, R9)
		a.Load(RSI, RDI, ncRT)
		a.Load(RSI, RSI, offRtRealm)
		a.Load(RSI, RSI, offRealmHas)
		a.Op(Test, RSI, RSI, true)
		a.Jcc(CondE, g.exit)
		a.Op(Add, R8, RSI, true)
		a.LoadU32(RSI, RCX, offShapeProto)
		hit := a.NewLabel()
		for way := range int(hasCacheWays) {
			nextWay := g.exit
			if way+1 < int(hasCacheWays) {
				nextWay = a.NewLabel()
			}
			base := int32(way) * sizeHasEntry
			a.CmpMem(RDX, R8, base+offHEKey, false)
			a.Jcc(CondNE, nextWay)
			a.CmpMem(RCX, R8, base+offHEShape, true)
			a.Jcc(CondNE, nextWay)
			a.CmpMem(RSI, R8, base+offHEProto, false)
			a.Jcc(CondNE, nextWay)
			a.Load(R9, R8, base+offHECell)
			a.Op(Test, R9, R9, true)
			a.Jcc(CondE, nextWay)
			a.LoadU8(R9, R9, offCellValid)
			a.Op(Test, R9, R9, false)
			a.Jcc(CondE, nextWay)
			a.LoadU8(R9, R8, base+offHEHas)
			a.Jmp(hit)
			if way+1 < int(hasCacheWays) {
				a.Bind(nextWay)
			}
		}
		a.Bind(hit)
		a.Load(RCX, RDI, ncFalse)
		a.Op(Test, R9, R9, false)
		done := a.NewLabel()
		a.Jcc(CondE, done)
		a.Load(RCX, RDI, ncTrue)
		a.Bind(done)
		g.storeRegA(RCX)
		g.outOfLine(func() {
			a.Bind(index)
			g.inIndex()
		})
	})
	h(bytecode.RGetLength, func() {
		// An array's length but a sparse one's, a string's; a function's
		// is ownLength's.
		notArr, num, fn, word := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		g.final = append(g.final, func() { g.ownLength(fn, num, word) })
		g.decB(RSI)
		a.LoadIdx(R9, R12, RSI, 1, 0)
		// Array?
		g.checkTagRef(R8, R9, RCX, objTagHigh, notArr)
		g.refToPtr(RCX, R8, RDX)
		a.LoadU8(RDX, RCX, offHdrKind)
		a.OpImm(Cmp, RDX, int32(ClassArray), false)
		a.Jcc(CondNE, fn)
		a.LoadU16(RDX, RCX, offHdrAux16)
		a.OpImm(And, RDX, int32(objHasExt|objHasSparseElements), false)
		a.OpImm(Cmp, RDX, int32(objHasExt), false)
		a.Jcc(CondNE, g.exit)
		a.LoadU32(RCX, RCX, offArrLen)
		a.Bind(num)
		a.Cvtsi2sd(0, RCX, true)
		a.Bind(word)
		g.storeA(0)

		a.Bind(notArr)
		g.checkTagRef(R8, R9, RCX, strTagHigh, g.exit)
		g.refToPtr(RCX, R8, RDX)
		a.LoadU32(R8, RCX, offStrLength)
		a.Cvtsi2sd(0, R8, true)
		g.storeA(0)
	})

	h(bytecode.RCallW, func() { g.call(false) })
	h(bytecode.RCallMW, func() { g.call(true) })
	h(bytecode.RRet, func() { g.ret(false) })
	h(bytecode.RRetUndef, func() { g.ret(true) })

	h(bytecode.RBitOr, func() { g.bitReg(bytecode.OpBitOr, func() { a.Op(Or, R9, RCX, false) }) })
	h(bytecode.RBitXor, func() { g.bitReg(bytecode.OpBitXor, func() { a.Op(Xor, R9, RCX, false) }) })
	h(bytecode.RShl, func() { g.bitReg(bytecode.OpShl, func() { a.ShiftCL(Shl, R9, false) }) })
	h(bytecode.RShr, func() { g.bitReg(bytecode.OpShr, func() { a.ShiftCL(Sar, R9, false) }) })
	h(bytecode.RUShr, func() { g.bitReg(bytecode.OpUShr, func() { a.ShiftCL(Shr, R9, false) }, true) })
	h(bytecode.RXorI, func() { g.bitImm(func() { a.Op(Xor, R9, RCX, false) }) })
	h(bytecode.RUShrI, func() { g.bitImm(func() { a.ShiftCL(Shr, R9, false) }, true) })
	h(bytecode.RJLe, func() { g.cmp(false, true, CondAE, false) })
	h(bytecode.RJNLe, func() { g.cmp(false, true, CondB, false) })
	h(bytecode.RJGt, func() { g.cmp(false, false, CondA, false) })
	h(bytecode.RPostDec, func() { g.postStep(SubSD) })
	genStep, mapStep := a.NewLabel(), a.NewLabel()
	h(bytecode.RIterNext, func() { g.iterNext(genStep) })

	// A call in tail position while the stack is shallow is call_w's or
	// call_method_w's (rhCallWT); deeper, reuse the frame in place (tailTo).
	tailL := a.NewLabel()
	for _, pair := range [2]struct{ op, shallow bytecode.ROp }{
		{bytecode.RCallWT, bytecode.RCallW},
		{bytecode.RCallMWT, bytecode.RCallMW},
	} {
		h(pair.op, func() {
			a.Load(R9, RDI, ncRT)
			a.Load(RCX, R9, offRtFrameDepth)
			a.OpImm(Cmp, RCX, tailCallDepth, true)
			a.Jcc(CondGE, tailL)
			a.Jmp(label(pair.shallow))
		})
	}
	if v.has(bytecode.RCallWT) || v.has(bytecode.RCallMWT) {
		g.calls = append(g.calls, func() {
			a.Bind(tailL)
			g.tailTo()
		})
	}

	h(bytecode.RCharCodeAt, func() {
		// Validate R[B] is a non-null TagString and stash its cage pointer in scr(sV0).
		g.decB(RSI)
		a.LoadIdx(R9, R12, RSI, 1, 0)
		g.checkTagRef(R8, R9, RDX, strTagHigh, g.exit)
		g.refToPtr(RSI, R8, RDX)
		a.Store(RDI, scr(sV0), RSI)

		// Validate String.prototype.charCodeAt via Realm.primProps[key&63].
		a.Load(RDX, RDI, ncRT)
		a.Load(RDX, RDX, offRtRealm)
		a.Load(RCX, RDI, ncProtoStr)
		a.LeaIdx(RCX, RDX, RCX, 1, 0)
		a.LoadU32(R9, RCX, 0)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, g.exit)
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 48, true)
		a.Load(RSI, RDI, ncRC)
		a.Load(RSI, RSI, offRCSiteName)
		a.LeaIdx(RSI, RSI, RCX, 4, 0)
		a.LoadU32(RCX, RSI, 0)
		a.Load(RSI, RDI, ncCC)
		a.Load(RSI, RSI, offCCNames)
		a.LeaIdx(RSI, RSI, RCX, 4, 0)
		a.LoadU32(R8, RSI, 0) // key atom
		a.MovRR32(RCX, R8)
		a.OpImm(And, RCX, 63, false)
		a.ImulImm(RCX, RCX, sizePrimEntry, true)
		a.AddMem(RDX, RDI, ncPrimProps)
		a.Op(Add, RCX, RDX, true) // pe
		a.CmpMem(R8, RCX, offPEKey, false)
		a.Jcc(CondNE, g.exit)
		a.CmpMem(R9, RCX, offPEProto, false)
		a.Jcc(CondNE, g.exit)
		a.Load(RSI, RCX, offPEShape)
		a.Op(Test, RSI, RSI, true)
		a.Jcc(CondE, g.exit)
		a.TestMem8(RSI, offShapeMarks, shapeDropped)
		a.Jcc(CondNE, g.exit)
		a.LoadU32(RDX, RSI, offShapeRecordID)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, g.exit)
		g.refToPtr(RSI, R9, RSI) // String.prototype ptr
		a.CmpMem(RDX, RSI, offHdrAux32, false)
		a.Jcc(CondNE, g.exit)
		a.LoadS32(RCX, RCX, offPEIdx)
		a.LoadU32(R8, RSI, offObjVals)
		g.refToPtr(RSI, R8, RDX)
		a.LoadIdx(R9, RSI, RCX, 8, 0) // method value
		g.valToFuncData(R8, R9, RCX, g.exit)
		a.LoadU8(RDX, R8, offFDElemOp)
		a.OpImm(Cmp, RDX, elemStrCharCodeAt, false)
		a.Jcc(CondNE, g.exit)
		a.LoadU8(RDX, R8, offFDBound)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondNE, g.exit)

		// Read index register R[X]: number -> charCodeUnit (FlatASCII, FlatUTF8 + directUnit, ExternString).
		g.decX(RDX)
		g.num(0, RDX)
		a.Load(RSI, RDI, scr(sV0))
		g.charCodeUnit(g.exit, g.storeA)
	})

	h(bytecode.RAddIndex, func() {
		// A=obj, B=index, C=delta (reg_table.go: rsAddIndex).
		g.decA(RSI)
		g.objectRef(RSI, RSI, R9, g.exit)
		g.decB(RDX)
		g.num(0, RDX)
		numToUint32(R8, 0)
		g.decC(RDX)
		g.num(1, RDX)
		addElem()
	})
	h(bytecode.RAddIndexK, func() {
		// A=obj, B=delta, C=imm index (reg_table.go: rhAddIndexK).
		g.decA(RSI)
		g.objectRef(RSI, RSI, R9, g.exit)
		a.MovRR(R8, RAX)
		a.ShiftImm(Shr, R8, 48, true)
		g.decB(RDX)
		g.num(1, RDX)
		addElem()
	})
	h(bytecode.RAddIndexI, func() {
		// A=obj, B=index, SC=signed imm delta (reg_table.go: rsAddIndexI).
		g.decA(RSI)
		g.objectRef(RSI, RSI, R9, g.exit)
		g.decB(RDX)
		g.num(0, RDX)
		numToUint32(R8, 0)
		g.immSC(RCX)
		a.Cvtsi2sd(1, RCX, true)
		addElem()
	})

	privateSlot := func() {
		g.decC(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		g.checkTagRef(R8, R9, RCX, symTagHigh, g.exit)
		g.refToPtr(RCX, R8, RDX)
		a.LoadU32(RDX, RCX, offSymAtom)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, g.exit)
		a.MovRR(RCX, RBX)
		a.Load(R8, RDI, ncCodeBase)
		a.Op(Sub, RCX, R8, true)
		a.ShiftImm(Shr, RCX, 3, true)
		a.Load(R8, RDI, ncRC)
		a.Load(R8, R8, offRCAux)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, g.exit)
		a.LeaIdx(R8, R8, RCX, 4, 0)
		a.LoadU32(RCX, R8, 0)
		a.ShiftImm(Shr, RCX, 16, false)
		a.Op(Test, RCX, RCX, false)
		a.Jcc(CondE, g.exit)
		a.MovImm(R8, uint64(sizePropCache))
		a.Imul(RCX, R8)
		a.Op(Add, RCX, R15, true)
		a.Load(R9, RCX, offPCOwnShape)
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, g.exit)
		a.LoadU32(R8, R9, offShapeRecordID)
		a.CmpMem(R8, RSI, offHdrAux32, false)
		a.Jcc(CondNE, g.exit)
		a.LoadS32(R8, RCX, offPCIdx)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondS, g.exit)
		a.Load(R9, R9, offShapeKeys)
		a.LeaIdx(R9, R9, R8, 8, 0)
		a.CmpMem(RDX, R9, offPKKey, false)
		a.Jcc(CondNE, g.exit)
		a.LoadU32(R9, RSI, offObjVals)
		base := g.cage(RCX)
		a.LeaIdx(RCX, base, R9, 8, 0)
		a.LeaIdx(RCX, RCX, R8, 8, 0)
	}
	h(bytecode.RGetPrivate, func() {
		g.decB(RSI)
		g.object(RSI, R8, RSI, R9)
		privateSlot()
		a.Load(R9, RCX, 0)
		g.storeRegA(R9)
	})
	h(bytecode.RSetPrivate, func() {
		g.decA(RSI)
		g.object(RSI, R8, RSI, R9)
		privateSlot()
		g.decB(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		a.Store(RCX, 0, R9)
		g.propStored(RSI, R8, R9, RCX)
	})
	h(bytecode.RYield, func() {
		g.genYield()
		a.Bind(genStep)
		g.genStep(mapStep, g.genObj)
		g.outOfLine(func() {
			a.Bind(g.genRet)
			g.genReturn()
		})
	})
	h(bytecode.RCloseRegs, g.closeRegs)
	h(bytecode.RClosureW, func() {
		after := a.NewLabel()
		g.light(ncClosureFn, after)
		a.Bind(after)
		a.MovRR(R9, RAX)
		g.reload(false)
		a.Load(RAX, RBX, 0)
		g.storeRegA(R9)
	})
	h(bytecode.RSwitch, func() { g.switchW() })
	h(bytecode.RBin, func() { g.binOp() })
	h(bytecode.RNewObjectLit, func() {
		slow, after := a.NewLabel(), a.NewLabel()
		a.MovRR32(R8, RAX)
		a.ShiftImm(Shr, R8, 8, false)
		a.OpImm(And, R8, 0xFF, false)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, slow)
		a.OpImm(Cmp, R8, maxBlockRoom, false)
		a.Jcc(CondA, slow)
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 48, true)
		a.ImulImm(RCX, RCX, sizePropCache, true)
		a.Op(Add, RCX, R15, true)
		a.Load(RSI, RCX, offPCS1)
		a.Op(Test, RSI, RSI, true)
		a.Jcc(CondE, slow)
		a.CmpMem(RSI, RCX, offPCShape, true)
		a.Jcc(CondNE, slow)
		a.Load(RDX, RSI, offShapeNext)
		a.Op(Test, RDX, RDX, true)
		a.Jcc(CondE, slow)
		a.LoadU32(RDX, RSI, offShapeProto)
		a.Load(R9, RDI, ncRT)
		a.Load(R9, R9, offRtRealm)
		a.CmpMem(RDX, R9, offRealmProtoObj, false)
		a.Jcc(CondNE, slow)
		a.Load(RDX, RCX, offPCNext)
		a.Op(Test, RDX, RDX, true)
		a.Jcc(CondE, slow)
		a.LoadU32(R9, RDX, offShapeRecordID)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, slow)
		a.LoadU8(RDX, RSI, offShapeSlack)
		useSlack := a.NewLabel()
		a.Op(Cmp, RDX, R8, false)
		a.Jcc(CondA, useSlack)
		a.MovRR(RDX, R8)
		a.Bind(useSlack)
		a.OpImm(Cmp, RDX, maxBlockRoom, false)
		a.Jcc(CondA, slow)
		// sz = (m + 2) * 8 in RAX (reloaded from [RBX] below or in slow).
		a.Lea(RAX, RDX, 2)
		a.ShiftImm(Shl, RAX, 3, true)
		a.Load(RSI, RDI, ncHeapCursor)
		a.Load(RCX, RSI, 0)
		a.Load(RSI, RDI, ncHeapLimit)
		a.Load(RSI, RSI, 0)
		a.Op(Sub, RSI, RCX, true)
		a.Op(Cmp, RSI, RAX, true)
		a.Jcc(CondB, slow)
		a.Op(Add, RAX, RCX, true)
		a.Load(RSI, RDI, ncHeapCursor)
		a.Store(RSI, 0, RAX)
		// ref = (cur - cageBase) >> 3 in RSI.
		a.MovRR(RSI, RCX)
		base := g.cage(RAX)
		a.Op(Sub, RSI, base, true)
		a.ShiftImm(Shr, RSI, 3, true)
		// word0 = KindObject | (ColorYoung|FlagLogged)<<8 | (objExtensible|objInlineProps)<<16 | sid<<32.
		hdrLo := uint64(heapKindObject) | uint64(heapColorYoung|heapFlagLogged)<<8 | uint64(objExtensible|objInlineProps)<<16
		a.ShiftImm(Shl, R9, 32, true)
		a.MovImm(RAX, hdrLo)
		a.Op(Or, RAX, R9, true)
		a.Store(RCX, 0, RAX)
		// word1 = (ref+2) | (m<<32) | (n<<40).
		a.Lea(RAX, RSI, 2)
		a.ShiftImm(Shl, RDX, 32, true)
		a.Op(Or, RAX, RDX, true)
		a.MovRR(R9, R8)
		a.ShiftImm(Shl, R9, 40, true)
		a.Op(Or, RAX, R9, true)
		a.Store(RCX, 8, RAX)
		// Copy n property values from &regs[w.B()] to cur+16.
		a.Load(RAX, RBX, 0)
		g.decB(RDX)
		a.Op(Add, RDX, R12, true)
		a.OpImm(Add, RCX, heapObjectHdrSize, true)
		copyLoop := a.NewLabel()
		a.Bind(copyLoop)
		a.Load(R9, RDX, 0)
		a.Store(RCX, 0, R9)
		a.OpImm(Add, RDX, 8, true)
		a.OpImm(Add, RCX, 8, true)
		a.OpImm(Sub, R8, 1, false)
		a.Jcc(CondNE, copyLoop)
		a.Load(R9, RDI, ncObjBits)
		a.Op(Or, R9, RSI, true)
		g.storeRegA(R9)

		g.late = append(g.late, func() {
			a.Bind(slow)
			a.Load(RAX, RBX, 0)
			g.light(ncLitFn, after)
			a.Bind(after)
			g.reload(false)
			g.next()
		})
	})
	h(bytecode.RNewArrayE, func() {
		slow, after := a.NewLabel(), a.NewLabel()
		a.Load(RCX, RDI, ncRT)
		a.Load(RCX, RCX, offRtMeter)
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondNE, slow)
		a.Load(RSI, RDI, ncCC)
		a.Load(RSI, RSI, offCCArrays)
		a.Op(Test, RSI, RSI, true)
		a.Jcc(CondE, slow)
		a.MovRR(R8, RAX)
		a.ShiftImm(Shr, R8, 32, true)
		a.OpImm(And, R8, 0xFFFF, false)
		a.CmpMem(R8, RSI, 8, true)
		a.Jcc(CondAE, slow)
		a.Load(RSI, RSI, 0)
		a.LoadIdx(RSI, RSI, R8, 8, 0)
		a.Op(Test, RSI, RSI, true)
		a.Jcc(CondE, slow)
		a.LoadU8(R8, RSI, offARWait)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, slow)
		a.Load(RDX, RSI, offARRoom)
		a.Op(Test, RDX, RDX, true)
		a.Jcc(CondNE, slow)
		a.LoadU32(R9, RSI, offARShapeID)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, slow)
		// Bump allocate 32-byte KindArray.
		a.Load(RDX, RDI, ncHeapCursor)
		a.Load(RCX, RDX, 0)
		a.Load(RAX, RDI, ncHeapLimit)
		a.Load(RAX, RAX, 0)
		a.Op(Sub, RAX, RCX, true)
		a.OpImm(Cmp, RAX, heapArrayHdrSize, true)
		a.Jcc(CondB, slow)
		a.Lea(RAX, RCX, heapArrayHdrSize)
		a.Store(RDX, 0, RAX)
		a.OpImm(Sub, R8, 1, false)
		a.Store8(RSI, offARWait, R8)
		// ref = (cur - cageBase) >> 3 in RSI.
		a.MovRR(RSI, RCX)
		base := g.cage(RAX)
		a.Op(Sub, RSI, base, true)
		a.ShiftImm(Shr, RSI, 3, true)
		arrHdrLo := uint64(heapKindArray) | uint64(heapColorYoung|heapFlagLogged)<<8 | uint64(objExtensible|objArrayLengthWritable|objHasExt)<<16
		a.ShiftImm(Shl, R9, 32, true)
		a.MovImm(RAX, arrHdrLo)
		a.Op(Or, RAX, R9, true)
		a.Store(RCX, 0, RAX)
		a.Op(Xor, R9, R9, false)
		a.Store(RCX, 8, R9)
		a.Store(RCX, 16, R9)
		a.Store(RCX, 24, R9)
		a.Load(RAX, RBX, 0)
		a.Load(R9, RDI, ncObjBits)
		a.Op(Or, R9, RSI, true)
		g.storeRegA(R9)

		g.late = append(g.late, func() {
			a.Bind(slow)
			a.Load(RAX, RBX, 0)
			g.light(ncLitFn, after)
			a.Bind(after)
			g.reload(false)
			g.next()
		})
	})
	h(bytecode.RStrFreeze, func() {
		freeze := a.NewLabel()
		a.Jmp(freeze)
		g.late = append(g.late, func() {
			done := a.NewLabel()
			a.Bind(freeze)
			g.decA(RSI)
			a.LoadIdx(R9, R12, RSI, 1, 0)
			g.checkTagRef(RDX, R9, RCX, strTagHigh, done)
			base := g.cage(RSI)
			a.LeaIdx(RSI, base, RDX, 8, 0)
			a.TestMem8(RSI, offHdrAux16, uint8(strFlagBuilding))
			a.Jcc(CondE, done)
			a.LoadU8(RCX, RSI, offHdrAux16)
			a.OpImm(And, RCX, ^int32(strFlagBuilding), false)
			a.Store8(RSI, offHdrAux16, RCX)
			a.Bind(done)
			g.next()
		})
	})
	h(bytecode.RJTypeof, func() {
		take, ne, eq := a.NewLabel(), a.NewLabel(), a.NewLabel()
		g.decA(RSI)
		a.LoadIdx(R9, R12, RSI, 1, 0)
		typeIndex()
		a.MovRR32(R8, RAX)
		a.ShiftImm(Shr, R8, 8, false)
		a.MovRR32(R9, R8)
		a.OpImm(And, R9, ^rCmpTrue&0xFF, false)
		a.OpImm(And, R8, rCmpTrue, false)
		a.Op(Cmp, RCX, R9, false)
		a.Jcc(CondE, eq)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, take)
		a.Jmp(ne)
		a.Bind(eq)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, ne)
		a.Bind(take)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(ne)
		g.next()
	})
	h(bytecode.RStrPart, func() {
		done := a.NewLabel()
		g.decA(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondB, done)
		g.checkTagRef(R8, R9, RCX, strTagHigh, g.exit)
		a.Bind(done)
		g.next()
	})
	h(bytecode.RGenEntry, g.genEntry)

	h(bytecode.RStepJLt, func() { g.stepCmp(0, CondA, false) })
	h(bytecode.RStepJLe, func() { g.stepCmp(0, CondAE, false) })
	h(bytecode.RStepJLtI, func() { g.stepCmp(1, CondA, false) })
	h(bytecode.RStepJGtI, func() { g.stepCmp(1, CondA, true) })
	h(bytecode.RStepJGeI, func() { g.stepCmp(1, CondAE, true) })
	h(bytecode.RStepJLeU, func() { g.stepCmp(2, CondAE, false) })

	h(bytecode.RMulI, func() { g.mulImm() })
	h(bytecode.RAddI32, func() { g.arithI32(AddSD, false) })
	h(bytecode.RSubI32, func() { g.arithI32(SubSD, false) })
	h(bytecode.RAddII32, func() { g.arithI32(AddSD, true) })
	h(bytecode.RNewW, func() { g.newW() })
	h(bytecode.RInstanceOf, g.instanceOf)
	h(bytecode.RSuperCall, g.superW)
	h(bytecode.RSuperForward, g.superW)
	h(bytecode.RDerivedRet, g.derivedRet)
	h(bytecode.RApplyArgs, func() { g.applyW() })
	h(bytecode.RArgsIndex, g.argsIndex)
	h(bytecode.RIterClose, g.iterClose)
	h(bytecode.RIterStep, g.iterStep)
	h(bytecode.RGetPropNext, g.getPropNext)
	h(bytecode.RInstanceOfNext, func() {
		if g.owned {
			a.Jmp(g.exit)
			return
		}
		g.instanceOfMode(true)
	})
	h(bytecode.RJBool, func() {
		g.decA(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		a.MovRR32(RCX, RAX)
		a.ShiftImm(Shr, RCX, 8, false)
		a.Load(R8, RDI, ncFalse)
		a.MovRR32(RDX, RCX)
		a.OpImm(And, RDX, 1, false)
		useFalse := a.NewLabel()
		a.Jcc(CondE, useFalse)
		a.Load(R8, RDI, ncTrue)
		a.Bind(useFalse)
		// equal = (R9 == R8), want = (X & RCmpTrue != 0)
		a.Op(Cmp, R9, R8, true)
		a.Setcc(CondE, R9)
		a.MovZX8(R9, R9)
		a.ShiftImm(Shr, RCX, 7, false) // RCmpTrue is bit 7 (0x80)
		a.OpImm(And, RCX, 1, false)
		a.Op(Cmp, R9, RCX, false)
		tk := a.NewLabel()
		a.Jcc(CondE, tk)
		g.next()
		a.Bind(tk)
		g.immSC(RCX)
		g.taken(RCX)
	})
	h(bytecode.RDefineIndex, func() {
		g.decA(RSI)
		g.object(RSI, R8, RSI, R9)
		g.decB(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		a.Jmp(keyed)
	})
	h(bytecode.RGetGlobalInstanceOf, g.getGlobalInstanceOf)
	h(bytecode.RArgsLen, func() {
		g.decB(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		g.tagged(RCX, R9, objTagHigh)
		a.Jcc(CondE, g.exit)
		a.Load(RSI, RDI, ncNF)
		a.Load(RCX, RSI, offFArgs+8)
		a.Cvtsi2sd(0, RCX, true)
		g.storeA(0)
	})
	h(bytecode.RAppend, g.appendStr)
	h(bytecode.RLit, func() {
		body := a.NewLabel()
		a.Jmp(body)
		g.outOfLine(func() {
			a.Bind(body)
			g.regexpLitTest()
		})
	})
	withMiss := a.NewLabel()
	h(bytecode.RWithGetThis, func() { a.Jmp(withMiss) })
	h(bytecode.RWithGet, func() {
		a.Bind(withMiss)
		g.withAbsent()
	})
	h(bytecode.RWithPop, g.withPop)
	h(bytecode.RDefineField, func() { g.fieldDefine(false) })
	h(bytecode.RDefinePrivate, func() { g.fieldDefine(true) })
	h(bytecode.RNewArrayK, func() {
		g.site(RCX)
		a.LoadU32(R8, RCX, offPCP1)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, g.exit)
		a.LoadS32(R9, RCX, offPCIdx)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondS, g.exit)
		base := g.cage(RDX)
		a.LeaIdx(RSI, base, R8, 8, 0)
		a.LoadU32(R9, RSI, offArrElems)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, g.exit)
		a.LeaIdx(R8, base, R9, 8, -heapValueArrayHdrSize)
		a.LoadU32(R8, R8, offHdrAux32)
		a.OpImm(Cmp, R8, sharedGiveUp, false)
		a.Jcc(CondAE, g.exit)
		a.Load(R8, RDI, ncHeapCursor)
		a.Load(RCX, R8, 0)
		a.Load(R9, RDI, ncHeapLimit)
		a.Load(R9, R9, 0)
		a.Op(Sub, R9, RCX, true)
		a.OpImm(Cmp, R9, heapArrayHdrSize, true)
		a.Jcc(CondB, g.exit)
		a.Lea(R9, RCX, heapArrayHdrSize)
		a.Store(R8, 0, R9)
		a.MovRR(R8, RCX)
		a.Op(Sub, R8, base, true)
		a.ShiftImm(Shr, R8, 3, true)
		a.Load(RDX, RSI, 0)
		a.MovImm(R9, ^(uint64(0xFF)<<8 | uint64(objInlineProps)<<16))
		a.Op(And, RDX, R9, true)
		a.MovImm(R9, uint64(heapColorYoung|heapFlagLogged)<<8)
		a.Op(Or, RDX, R9, true)
		a.Store(RCX, 0, RDX)
		a.Op(Xor, R9, R9, false)
		a.Store(RCX, 8, R9)
		a.Load(RDX, RSI, offArrElems)
		a.Store(RCX, offArrElems, RDX)
		a.Store(RCX, offArrArrayLen, R9)
		a.Load(R9, RDI, ncObjBits)
		a.Op(Or, R9, R8, true)
		g.storeRegA(R9)
	})

	order, err := inOrder("amd64", bodies)
	if err != nil {
		return nil, err
	}
	for _, op := range order {
		g.op = op
		if slices.Contains(usedOps, op) {
			a.Align(64)
		} else {
			a.Align(16)
		}
		if v == plain {
			for range 8 * linesBefore[op] {
				a.Nop(8)
			}
		}
		a.Bind(labels[op])
		bodies[op]()
	}
	if v == plain {
		// A line of padding, which nothing runs into: what comes after the
		// handlers then lies as far from them as when its loops' sets of the
		// op cache were counted, though iter_close and iter_step have since
		// become shorter by a line (docs/optimizing.md, "The order of the
		// native handlers"). It is no alignment: a few bytes more would cut
		// that code into other lines.
		for range 8 {
			a.Nop(8)
		}
	}

	if v.has(bytecode.RYield) {
		a.Bind(mapStep)
		g.mapStep()
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("amd64: handler jumped to that there is none of: %v", missing)
	}

	if v == plain {
		g.emitCont()
	}
	if g.owned {
		// blCont: a return's continuation in a caller's baseline code,
		// its way back in R14 (baseline/amd64_owned.go).
		g.blCont = a.NewLabel()
		a.Bind(g.blCont)
		var after Label
		g.contIn(&after)
		g.callerState(1)
		a.Bind(after)
		a.JmpReg(R14)
		g.afterTail()
	}

	// Emit out-of-line slow paths (drain late after each group in case they append to late).
	li := 0
	drainLate := func() {
		for ; li < len(g.late); li++ {
			g.late[li]()
		}
	}
	drainLate()
	for i := 0; i < len(g.calls); i++ {
		g.calls[i]()
	}
	drainLate()
	for i := 0; i < len(g.after); i++ {
		g.after[i]()
	}
	drainLate()
	for i := 0; i < len(g.final); i++ {
		g.final[i]()
	}
	drainLate()
	for i := 0; i < len(g.mega); i++ {
		g.mega[i]()
	}
	drainLate()
	for i := 0; i < len(g.megaIdx); i++ {
		g.megaIdx[i]()
	}
	drainLate()
	for i := 0; i < len(g.last); i++ {
		g.last[i]()
	}
	drainLate()

	if v != plain {
		a.Bind(g.exit)
		g.leaveOwned()
		a.JmpMem(R13, 8*slotExit)
		a.Bind(g.exitRet)
		g.leaveOwned()
		a.JmpMem(R13, 8*slotExitRet)
		for _, op := range far {
			a.Bind(farLabels[op])
			g.leaveOwned()
			a.JmpMem(R13, int32(8*int(op)))
		}
	}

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
	for i, l := range g.megaEntry {
		if l != 0 {
			b.megaEntries[i] = a.Offset(l)
		}
	}
	if g.owned {
		b.blCont = a.Offset(g.blCont)
	}
	for op, l := range labels {
		b.at[op] = a.Offset(l)
	}
	return b, nil
}
