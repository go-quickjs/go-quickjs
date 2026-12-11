//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

// The arm64 compiler's register cache: its loads, write-backs and pointer
// stores (cache.go's bookkeeping, amd64_cache.go's in amd64's).

// loadNum loads register r's number into x, checked: a slot not a number
// goes to miss. The word is compared in x6 and the number loaded into x
// straight, as a store just made forwards to the load.
func (c *Compiler) loadNum(x XReg, r uint16, miss Label) {
	a := &c.a
	c.ldSlot(x6, r)
	a.Cmp(x6, tag, true)
	a.BCond(HS, miss)
	a.LoadF(x, rgs, slotOff(r))
}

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
			a.StoreF(rgs, slotOff(e.slot), e.x)
			continue
		}
		nan, back := a.NewLabel(), a.NewLabel()
		if DebugX&2 == 0 {
			a.FCmp(e.x, e.x)
			a.BCond(VS, nan)
		}
		a.Bind(back)
		a.StoreF(rgs, slotOff(e.slot), e.x)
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
		a.Load(x6, rgs, off)
		a.Cbnz(x6, clr, true)
		a.Bind(back)
		c.stub(stub{kind: stubLea, at: int32(clr), back: int32(back), to: int32(clear), imm: uint64(uint32(off))})
	}
}

// storePtr stores x1 at [x0], a pointer word, plainly while the collector
// does not mark and by the barrier's routine while it does.
func (c *Compiler) storePtr() {
	a := &c.a
	barrier, done := a.NewLabel(), a.NewLabel()
	c.testMarking(barrier)
	a.Store(x0, 0, x1)
	a.Bind(done)
	routine := c.barrierRoutine()
	c.stub(stub{kind: stubLink, at: int32(barrier), back: int32(done), to: int32(routine)})
}

// clearRoutine is the compile's routine that stores zero at [x0], a
// pointer word, and goes on at lnk.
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

// layBarrier lays the barrier's routine (barrierRoutine): the store of x1
// at [x0] by the context's routine, on at lnk after it, the pinned
// registers put back and the registers the cache holds kept in the context
// meanwhile.
func (c *Compiler) layBarrier() {
	a := &c.a
	l := c.l
	cont := a.NewLabel()
	a.Bind(c.barrier)
	for x := cacheRegs[0]; x <= c.maxX; x++ {
		a.StoreF(ctx, l.CtxBLX+8*int32(x-cacheRegs[0]), x)
	}
	a.Store(ctx, l.CtxScratch+24, lnk)
	a.Store(ctx, l.CtxBudget, bud)
	c.storeCall(cont)
	a.Bind(cont)
	a.Load(rgs, ctx, l.CtxRegs)
	a.Load(tab, ctx, l.CtxTable)
	a.Load(icr, ctx, l.CtxIC)
	a.Load(bud, ctx, l.CtxBudget)
	a.Load(tag, ctx, l.CtxTagBase)
	for x := cacheRegs[0]; x <= c.maxX; x++ {
		a.LoadF(x, ctx, l.CtxBLX+8*int32(x-cacheRegs[0]))
	}
	a.Load(lnk, ctx, l.CtxScratch+24)
	a.Br(lnk)
}

// layClearRoutine lays clearRoutine's routine at k's label 0, the barrier's routine its
// label 1.
func (c *Compiler) layClearRoutine(k *coldItem) {
	a := &c.a
	barrier := k.lab(1)
	a.Bind(c.clear)
	a.MovImm(x1, 0)
	c.testMarking(barrier)
	a.Store(x0, 0, xzr)
	a.Br(lnk)
}
