//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

// The amd64 compiler's register cache: its loads, write-backs and
// pointer stores.

// writeBack writes snap's dirty slots to the frame: every number word
// first, a NaN made the canonical one, then the pointer words that may
// not be zero cleared, by the barrier's routine while the collector marks,
// which keeps the registers the cache holds (barrierRoutine).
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
	var clear Label = -1
	for _, e := range snap {
		if !e.dirty || e.refZero {
			continue
		}
		if clear < 0 {
			clear = c.clearRoutine()
		}
		clr, back := a.NewLabel(), a.NewLabel()
		off := slotOff(e.slot) + 8
		a.CmpMemImm8(R12, off, 0)
		a.Jcc(CondNE, clr)
		a.Bind(back)
		c.stub(stub{kind: stubLea, at: int32(clr), back: int32(back), to: int32(clear), imm: uint64(uint32(off))})
	}
}

// storePtr stores RCX at [RAX], a pointer word, plainly while the
// collector does not mark and by the barrier's routine while it does.
func (c *Compiler) storePtr() {
	a := &c.a
	barrier, done := a.NewLabel(), a.NewLabel()
	TestMarking(a)
	a.Jcc(CondNE, barrier)
	a.Store(RAX, 0, RCX)
	a.Bind(done)
	routine := c.barrierRoutine()
	c.stub(stub{kind: stubLink, at: int32(barrier), back: int32(done), to: int32(routine)})
}

// clearRoutine is the compile's routine that stores zero at [RAX], a
// pointer word, and goes on at R14.
func (c *Compiler) clearRoutine() Label {
	if c.clear >= 0 {
		return c.clear
	}
	if c.sharedRoutine(&c.clear, rClear) {
		return c.clear
	}
	a := &c.a
	c.clear = a.NewLabel()
	barrier := c.barrierRoutine()
	c.laterK(coldItem{f: ckClearRoutine, l: labs(c.clear, barrier)})
	return c.clear
}

// layClearRoutine lays clearRoutine's routine at k's label 0, the
// barrier's routine its label 1.
func (c *Compiler) layClearRoutine(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	a.Op(Xor, RCX, RCX, false)
	TestMarking(a)
	a.Jcc(CondNE, k.lab(1))
	a.Store(RAX, 0, RCX)
	a.JmpReg(R14)
}

// layBarrier lays the barrier's routine (barrierRoutine).
func (c *Compiler) layBarrier() {
	a := &c.a
	l := c.l
	cont := a.NewLabel()
	a.Bind(c.barrier)
	for x := cacheRegs[0]; x <= c.maxX; x++ {
		a.StoreSD(RDI, l.CtxBLX+8*int32(x-cacheRegs[0]), x)
	}
	a.Store(RDI, l.CtxScratch+24, R14)
	a.Store(RDI, l.CtxBudget, R11)
	StoreCall(a, l.CtxStore, cont)
	a.Bind(cont)
	a.Load(R12, RDI, l.CtxRegs)
	a.Load(R13, RDI, l.CtxTable)
	a.Load(R15, RDI, l.CtxIC)
	a.Load(R11, RDI, l.CtxBudget)
	a.Load(R10, RDI, l.CtxTagBase)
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
