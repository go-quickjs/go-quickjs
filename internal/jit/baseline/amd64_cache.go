//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

// The amd64 compiler's register cache: its loads, write-backs and
// pointer stores.

// writeBack writes snap's dirty slots to the frame: every 8-byte float64
// Value, a NaN made the canonical one. ValueStack slots hold no Go pointers,
// so no write barrier or pointer-word clearing is needed.
func (c *Compiler) writeBack(snap []centry) {
	a := &c.a
	for _, e := range snap {
		if !e.dirty {
			continue
		}
		if e.canon {
			a.StoreSD(R12, slotOff(e.slot), e.x)
			continue
		}
		nan, back := a.NewLabel(), a.NewLabel()
		if DebugX&2 == 0 {
			a.SSEOp(UcomiSD, e.x, e.x)
			a.Jcc(CondP, nan)
		}
		a.Bind(back)
		a.StoreSD(R12, slotOff(e.slot), e.x)
		c.stub(stub{kind: stubNaN, at: int32(nan), back: int32(back), x: e.x})
	}
}

// layBarrier lays whichever StickyImmix barrier routines were requested
// (objBarrier, propBarrier, elemBarrier) and their shared trampoline calls
// (CtxRememberObj, CtxElemBarrier) that save/restore cacheRegs XMM4..maxX,
// R11, and R14.
func (c *Compiler) layBarrier() {
	a := &c.a
	l := c.l
	ret := a.NewLabel()
	callRem, callElem := a.NewLabel(), a.NewLabel()
	needRem, needElem := false, false

	// rObjBarrier: owner ptr in RSI, return in R14.
	if c.objBarrier >= 0 {
		needRem = true
		a.Bind(c.objBarrier)
		a.TestMem8(RSI, l.ObjHdrFlags, l.HeapFlagLogged)
		a.Jcc(CondNE, ret)
		a.MovRR(RCX, RSI)
		a.OpMem(Sub, RCX, RDI, l.CtxCageBase, true)
		a.ShiftImm(Shr, RCX, 3, true)
		a.Jmp(callRem)
	}

	// rPropBarrier: owner ptr in RSI, slot ptr in RAX, return in R14.
	if c.propBarrier >= 0 {
		needRem, needElem = true, true
		ool, carded := a.NewLabel(), a.NewLabel()
		a.Bind(c.propBarrier)
		a.LoadU8(RCX, RSI, l.ObjValn)
		a.OpImm(Cmp, RCX, 255, false)
		a.Jcc(CondE, ool)
		a.TestMem8(RSI, l.ObjHdrFlags, l.HeapFlagLogged)
		a.Jcc(CondNE, ret)
		a.MovRR(RCX, RSI)
		a.OpMem(Sub, RCX, RDI, l.CtxCageBase, true)
		a.ShiftImm(Shr, RCX, 3, true)
		a.Jmp(callRem)

		a.Bind(ool)
		a.LoadU32(R8, RSI, l.ObjValp)
		a.OpImm(Sub, R8, l.VAHdrSize>>3, false)
		a.Load(R9, RDI, l.CtxCageBase)
		a.LeaIdx(RCX, R9, R8, 8, 0)
		a.TestMem8(RCX, l.ObjHdrFlags, l.HeapFlagCarded)
		a.Jcc(CondNE, carded)
		a.TestMem8(RSI, l.ObjHdrFlags, l.HeapFlagLogged)
		a.Jcc(CondNE, ret)
		a.MovRR(RCX, RSI)
		a.Op(Sub, RCX, R9, true)
		a.ShiftImm(Shr, RCX, 3, true)
		a.Jmp(callRem)

		a.Bind(carded)
		a.TestMem8(RCX, l.ObjHdrFlags, l.HeapColorMask)
		a.Jcc(CondE, ret)
		a.OpImm(Add, RCX, l.VAHdrSize, true)
		a.Op(Sub, RAX, RCX, true)
		a.ShiftImm(Shr, RAX, 3, true)
		a.MovRR32(RCX, RAX)
		a.MovRR32(RAX, R8)
		a.Jmp(callElem)
	}

	// rElemBarrier: array ptr in RSI, slot ptr in RAX, return in R14.
	if c.elemBarrier >= 0 {
		needRem, needElem = true, true
		carded := a.NewLabel()
		a.Bind(c.elemBarrier)
		a.LoadU32(R8, RSI, l.ArrElems)
		a.OpImm(Sub, R8, l.VAHdrSize>>3, false)
		a.Load(R9, RDI, l.CtxCageBase)
		a.LeaIdx(RCX, R9, R8, 8, 0)
		a.TestMem8(RCX, l.ObjHdrFlags, l.HeapFlagCarded)
		a.Jcc(CondNE, carded)
		a.TestMem8(RCX, l.ObjHdrFlags, l.HeapFlagLogged)
		a.Jcc(CondNE, ret)
		a.MovRR32(RCX, R8)
		a.Jmp(callRem)

		a.Bind(carded)
		a.TestMem8(RCX, l.ObjHdrFlags, l.HeapColorMask)
		a.Jcc(CondE, ret)
		a.OpImm(Add, RCX, l.VAHdrSize, true)
		a.Op(Sub, RAX, RCX, true)
		a.ShiftImm(Shr, RAX, 3, true)
		a.MovRR32(RCX, RAX)
		a.MovRR32(RAX, R8)
		a.Jmp(callElem)
	}

	a.Bind(ret)
	a.JmpReg(R14)

	restore := a.NewLabel()
	if needRem {
		a.Bind(callRem)
		for x := cacheRegs[0]; x <= c.maxX; x++ {
			a.StoreSD(RDI, l.CtxBLX+8*int32(x-cacheRegs[0]), x)
		}
		a.Store(RDI, l.CtxScratch+24, R14)
		a.Store(RDI, l.CtxBudget, R11)
		a.LeaLabel(R11, restore)
		a.JmpMem(RDI, l.CtxRememberObj)
	}
	if needElem {
		a.Bind(callElem)
		for x := cacheRegs[0]; x <= c.maxX; x++ {
			a.StoreSD(RDI, l.CtxBLX+8*int32(x-cacheRegs[0]), x)
		}
		a.Store(RDI, l.CtxScratch+24, R14)
		a.Store(RDI, l.CtxBudget, R11)
		a.LeaLabel(R11, restore)
		a.JmpMem(RDI, l.CtxElemBarrier)
	}
	a.Bind(restore)
	a.Load(R11, RDI, l.CtxBudget)
	for x := cacheRegs[0]; x <= c.maxX; x++ {
		a.LoadSD(x, RDI, l.CtxBLX+8*int32(x-cacheRegs[0]))
	}
	a.Load(R14, RDI, l.CtxScratch+24)
	a.JmpReg(R14)
}

// loadNum loads register r's number into x, checked: a slot not a number
// goes to miss.
func (c *Compiler) loadNum(x XReg, r uint16, miss Label) {
	a := &c.a
	// The tag compared where it is and the number loaded into x
	// straight: a slot a store has just written forwards to the load
	// without a crossing from the integer registers.
	a.CmpMem(R10, R12, slotOff(r), true)
	a.Jcc(CondBE, miss)
	a.LoadSD(x, R12, slotOff(r))
}
