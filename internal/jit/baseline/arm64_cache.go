//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// The arm64 compiler's register cache: its loads, write-backs and barrier
// routines (cache.go's bookkeeping, amd64_cache.go's in amd64's).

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
}

// layBarrier lays whichever StickyImmix barrier routines were requested
// (objBarrier, propBarrier, elemBarrier) and their shared trampoline calls
// (CtxRememberObj, CtxElemBarrier) that save/restore cacheRegs D4..maxX
// and lnk.
func (c *Compiler) layBarrier() {
	a := &c.a
	l := c.l
	ret := a.NewLabel()
	callRem, callElem := a.NewLabel(), a.NewLabel()
	needRem, needElem := false, false

	// rObjBarrier: owner ptr in x3, return in lnk.
	if c.objBarrier >= 0 {
		needRem = true
		a.Bind(c.objBarrier)
		a.LoadU8(x1, x3, l.ObjHdrFlags)
		a.TstImm(x1, uint64(l.HeapFlagLogged), false)
		a.BCond(NE, ret)
		a.Load(x6, ctx, l.CtxCageBase)
		a.Op(a64.Sub, x1, x3, x6, true)
		a.ShiftImm(a64.Lsr, x1, x1, 3, true)
		a.B(callRem)
	}

	// rPropBarrier: owner ptr in x3, slot ptr in x0, return in lnk.
	if c.propBarrier >= 0 {
		needRem, needElem = true, true
		ool, carded := a.NewLabel(), a.NewLabel()
		a.Bind(c.propBarrier)
		a.LoadU8(x1, x3, l.ObjValn)
		a.CmpImm(x1, 255, false)
		a.BCond(EQ, ool)
		a.LoadU8(x1, x3, l.ObjHdrFlags)
		a.TstImm(x1, uint64(l.HeapFlagLogged), false)
		a.BCond(NE, ret)
		a.Load(x6, ctx, l.CtxCageBase)
		a.Op(a64.Sub, x1, x3, x6, true)
		a.ShiftImm(a64.Lsr, x1, x1, 3, true)
		a.B(callRem)

		a.Bind(ool)
		a.LoadU32(x4, x3, l.ObjValp)
		a.AddImm(x4, x4, -int64(l.VAHdrSize>>3), false)
		a.Load(x5, ctx, l.CtxCageBase)
		a.AddLsl(x1, x5, x4, 3)
		a.LoadU8(x6, x1, l.ObjHdrFlags)
		a.TstImm(x6, uint64(l.HeapFlagCarded), false)
		a.BCond(NE, carded)
		a.LoadU8(x6, x3, l.ObjHdrFlags)
		a.TstImm(x6, uint64(l.HeapFlagLogged), false)
		a.BCond(NE, ret)
		a.Op(a64.Sub, x1, x3, x5, true)
		a.ShiftImm(a64.Lsr, x1, x1, 3, true)
		a.B(callRem)

		a.Bind(carded)
		a.TstImm(x6, uint64(l.HeapColorMask), false)
		a.BCond(EQ, ret)
		a.AddImm(x1, x1, int64(l.VAHdrSize), true)
		a.Op(a64.Sub, x1, x0, x1, true)
		a.ShiftImm(a64.Lsr, x1, x1, 3, true)
		a.MovRR32(x0, x4)
		a.B(callElem)
	}

	// rElemBarrier: array ptr in x3, slot ptr in x0, return in lnk.
	if c.elemBarrier >= 0 {
		needRem, needElem = true, true
		carded := a.NewLabel()
		a.Bind(c.elemBarrier)
		a.LoadU32(x4, x3, l.ArrElems)
		a.AddImm(x4, x4, -int64(l.VAHdrSize>>3), false)
		a.Load(x5, ctx, l.CtxCageBase)
		a.AddLsl(x1, x5, x4, 3)
		a.LoadU8(x6, x1, l.ObjHdrFlags)
		a.TstImm(x6, uint64(l.HeapFlagCarded), false)
		a.BCond(NE, carded)
		a.TstImm(x6, uint64(l.HeapFlagLogged), false)
		a.BCond(NE, ret)
		a.MovRR32(x1, x4)
		a.B(callRem)

		a.Bind(carded)
		a.TstImm(x6, uint64(l.HeapColorMask), false)
		a.BCond(EQ, ret)
		a.AddImm(x1, x1, int64(l.VAHdrSize), true)
		a.Op(a64.Sub, x1, x0, x1, true)
		a.ShiftImm(a64.Lsr, x1, x1, 3, true)
		a.MovRR32(x0, x4)
		a.B(callElem)
	}

	a.Bind(ret)
	a.Br(lnk)

	restore := a.NewLabel()
	if needRem {
		a.Bind(callRem)
		for x := cacheRegs[0]; x <= c.maxX; x++ {
			a.StoreF(ctx, l.CtxBLX+8*int32(x-cacheRegs[0]), x)
		}
		a.Store(ctx, l.CtxScratch+24, lnk)
		a.AdrJump(x16, restore)
		a.Load(x17, ctx, l.CtxRememberObj)
		a.Br(x17)
	}
	if needElem {
		a.Bind(callElem)
		for x := cacheRegs[0]; x <= c.maxX; x++ {
			a.StoreF(ctx, l.CtxBLX+8*int32(x-cacheRegs[0]), x)
		}
		a.Store(ctx, l.CtxScratch+24, lnk)
		a.AdrJump(x16, restore)
		a.Load(x17, ctx, l.CtxElemBarrier)
		a.Br(x17)
	}
	a.Bind(restore)
	for x := cacheRegs[0]; x <= c.maxX; x++ {
		a.LoadF(x, ctx, l.CtxBLX+8*int32(x-cacheRegs[0]))
	}
	a.Load(lnk, ctx, l.CtxScratch+24)
	a.Br(lnk)
}
