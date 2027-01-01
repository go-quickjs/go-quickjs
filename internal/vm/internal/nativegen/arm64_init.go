package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// The native initializer, as amd64's (amd64_init.go): its run, its ways
// in from new_w and apply_args, and the forwarder's checks, in arm64's
// instructions, the same scratch words holding the same things.

// initEntry is amd64's.
func (g *armGen) initEntry() Label {
	if !g.initMade {
		g.initMade = true
		g.initL = g.a.NewLabel()
		g.after = append(g.after, g.initRun)
	}
	return g.initL
}

// initValCap loads the property value capacity of the engine-heap object at
// obj into dst (InlineCap if Valn != 255, else ValueArrayHeader.AllocCap
// when Valn == 255 && Vals != 0), jumping to fail if Vals == 0 when
// Valn == 255. tmp is scratch (distinct from dst and obj).
func (g *armGen) initValCap(dst, obj, tmp Reg, fail Label) {
	a := g.a
	ool, done := a.NewLabel(), a.NewLabel()
	a.LoadU8(tmp, obj, offObjValn)
	a.CmpImm(tmp, 255, false)
	a.BCond(EQ, ool)
	a.LoadU8(dst, obj, offObjInlineCap)
	a.B(done)
	a.Bind(ool)
	a.LoadU32(tmp, obj, offObjVals)
	a.Cbz(tmp, fail, false)
	a.Load(dst, rCtx, ncCageBase)
	a.AddLsl(tmp, dst, tmp, 3)
	a.AddImm(tmp, tmp, -int64(heapValueArrayHdrSize), true)
	a.LoadU32(dst, tmp, offVAAllocCap)
	a.Bind(done)
}

// initValLen loads the property count of the engine-heap object at obj into
// dst (Valn if != 255, else ValueArrayHeader.InitLen), jumping to fail if
// Vals == 0 when Valn == 255. tmp is scratch (distinct from dst and obj).
func (g *armGen) initValLen(dst, obj, tmp Reg, fail Label) {
	a := g.a
	done := a.NewLabel()
	a.LoadU8(dst, obj, offObjValn)
	a.CmpImm(dst, 255, false)
	a.BCond(NE, done)
	a.LoadU32(tmp, obj, offObjVals)
	a.Cbz(tmp, fail, false)
	a.Load(dst, rCtx, ncCageBase)
	a.AddLsl(tmp, dst, tmp, 3)
	a.AddImm(tmp, tmp, -int64(heapValueArrayHdrSize), true)
	a.LoadU32(dst, tmp, offVAInitLen)
	a.Bind(done)
}

// initRun is amd64's: rS the object (*heap.ObjectHeader), rD the plan and
// rW the store's index while the stores are checked; then the scratch
// alone, which propBarrier and ptrStore keep.
func (g *armGen) initRun() {
	a := g.a
	L := a.NewLabel
	loop1, existing, next1, cold, idxok, p1ok, hit, hitLoop, hitNext := L(), L(), L(), L(), L(), L(), L(), L(), L()
	phase2, p2start, loop2, zero, have, own, cached, slot, nofit, nextStore := L(), L(), L(), L(), L(), L(), L(), L(), L(), L()
	ok, okOOL, okSetShape, made, done, miss := L(), L(), L(), L(), L(), L()
	short, general := L(), L()
	ic := func(f string) int32 { return off("initCache." + f) }
	offCCInit := ccRel(off("closureCode.ctorInit"))
	offRCInitPlan := off("regCode.initPlan")

	a.Bind(g.initL)
	a.Load(r9, rCtx, scr(sV1))
	a.Store(rCtx, scr(sBase), r9)
	a.Load(rW, r9, offCCReg)
	a.Load(rD, rW, offRCInitPlan)
	a.Store(rCtx, scr(sNF), rD)
	a.Load(rC, rW, offRCInitPlan+8)
	a.Store(rCtx, scr(sSaved), rC)
	a.Load(rS, rCtx, scr(sKa))
	g.loadShape(r8, rS, rC, rT, miss)
	a.Store(rCtx, scr(sRC), ZR)

	// The template's cache, as amd64's: r9 it, r8 the object's layout.
	a.Load(r9, r9, offCCInit)
	a.Cbz(r9, cold, true)
	g.cmpMem(r8, r9, ic("from"))
	a.BCond(NE, cold)
	a.Load(rC, r9, ic("to"))
	a.Cbz(rC, cold, true)
	a.Cmp(rC, r8, true)
	a.BCond(EQ, hit)
	a.LoadU32(rW, rC, offShapeRecordID)
	a.Cbz(rW, cold, false)
	g.initValCap(rT, rS, rW, cold)
	a.LoadU32(rW, rC, offShapeN)
	a.Cmp(rW, rT, false)
	a.BCond(HI, cold)
	a.CmpImm(rW, int64(linearScanLimit), false)
	a.BCond(LS, idxok)
	g.cmpMemImm(rC, offShapeIndex, 0)
	a.BCond(EQ, cold)
	a.Bind(idxok)
	a.LoadU16(rW, rS, offHdrAux16)
	a.AndImm(rW, rW, uint64(objExtensible|objPolyProto), false)
	a.CmpImm(rW, int64(objExtensible), false)
	a.BCond(NE, cold)
	a.LoadU32(rC, r9, ic("p1"))
	a.Cbz(rC, p1ok, false)
	g.refToPtr(rC, rC, rT)
	// An entry whose chain a cell answers for has no layout here (s1 nil).
	byCell := a.NewLabel()
	a.Load(rW, r9, ic("s1"))
	a.Cbz(rW, byCell, true)
	a.LoadU32(rW, rW, offShapeRecordID)
	a.Cbz(rW, byCell, false)
	a.LoadU32(rT, rC, offHdrAux32)
	a.Cmp(rW, rT, false)
	a.BCond(EQ, p1ok)
	a.Bind(byCell)
	a.Load(rC, r9, ic("cell"))
	a.Cbz(rC, cold, true)
	a.LoadU8(rW, rC, offCellValid)
	a.Cbz(rW, cold, false)
	a.Bind(p1ok)
	a.LoadU32(rC, r9, ic("p2"))
	a.Cbz(rC, hit, false)
	g.refToPtr(rC, rC, rT)
	a.Load(rW, r9, ic("s2"))
	a.Cbz(rW, cold, true)
	a.LoadU32(rW, rW, offShapeRecordID)
	a.LoadU32(rT, rC, offHdrAux32)
	a.Cmp(rW, rT, false)
	a.BCond(NE, cold)

	a.Bind(hit)
	a.Load(rC, r9, ic("to"))
	a.Store(rCtx, scr(sV1), rC)
	a.MovImm(rW, 1<<63)
	a.Store(rCtx, scr(sRC), rW)
	a.LoadU8(r8, r9, ic("plain"))
	a.Cbnz(r8, short, false)
	a.Bind(general)
	a.Load(rD, rCtx, scr(sNF))
	a.MovImm(rW, 0)
	a.Bind(hitLoop)
	g.cmpMem(rW, rCtx, scr(sSaved))
	a.BCond(HS, phase2)
	g.initZero(hitNext, miss)
	a.Bind(hitNext)
	a.AddImm(rW, rW, 1, true)
	a.B(hitLoop)

	a.Bind(cold)
	g.loadShape(r8, rS, rC, rT, miss)
	a.Store(rCtx, scr(sV1), r8)
	g.initValLen(r9, rS, rC, miss)
	a.Store(rCtx, scr(sTop), r9)
	a.Load(rD, rCtx, scr(sNF))
	a.MovImm(rW, 0)
	a.Bind(loop1)
	g.cmpMem(rW, rCtx, scr(sSaved))
	a.BCond(HS, phase2)
	g.initSite()
	a.Load(r8, rCtx, scr(sV1))
	g.cmpMem(r8, rC, offPCOwnShape)
	a.BCond(EQ, existing)
	g.initAdds(miss)
	a.Bind(existing)
	g.initZero(next1, miss)
	a.Bind(next1)
	a.AddImm(rW, rW, 1, true)
	a.B(loop1)

	a.Bind(phase2)
	a.Load(r8, rCtx, scr(sRC))
	a.TstImm(r8, 1<<63, true)
	a.BCond(NE, p2start)
	a.Load(r9, rCtx, scr(sBase))
	a.Load(r9, r9, offCCInit)
	a.Cbz(r9, p2start, true)
	a.LoadU8(rW, r9, ic("fills"))
	a.CmpImm(rW, int64(maxCacheFills), false)
	a.BCond(HS, p2start)
	a.AddImm(rW, r9, int64(ic("from")), true)
	a.MovImm(rC, 0)
	g.ptrStore()
	a.Load(r8, rCtx, scr(sRC))
	a.MovImm(r9, 1<<62)
	a.Op(Orr, r8, r8, r9, true)
	a.Store(rCtx, scr(sRC), r8)

	a.Bind(p2start)
	a.Store(rCtx, scr(sTop), ZR)
	a.Bind(loop2)
	a.Load(rW, rCtx, scr(sTop))
	g.cmpMem(rW, rCtx, scr(sSaved))
	a.BCond(HS, ok)
	a.Load(rD, rCtx, scr(sNF))
	a.Load(r8, rCtx, scr(sRC))
	a.TstImm(r8, 1<<63, true)
	a.BCond(NE, cached)
	g.initSite()
	a.Load(r8, rC, offPCNext)
	a.Cbz(r8, own, true)
	a.LoadU32(rS, r8, offShapeN)
	a.AddImm(rS, rS, -1, true)
	g.initRecord(slot, nofit)
	a.Bind(own)
	a.LoadS32(rS, rC, offPCIdx)
	g.initRecord(slot, nofit)
	a.Bind(nofit)
	a.Load(r8, rCtx, scr(sRC))
	a.MovImm(r9, ^uint64(1<<62))
	a.Op(And, r8, r8, r9, true)
	a.Store(rCtx, scr(sRC), r8)
	a.B(slot)
	a.Bind(cached)
	a.Load(r9, rCtx, scr(sBase))
	a.Load(r9, r9, offCCInit)
	a.AddLsl(r9, r9, rW, 1)
	a.LoadU16(rS, r9, ic("slots"))
	a.Bind(slot)
	// rS = slot index, rW = store index i, rD = plan.ptr.
	a.Load(r8, rCtx, scr(sRC))
	a.ShiftReg(Lsr, r8, r8, rW, true)
	a.TstImm(r8, 1, true)
	a.BCond(NE, zero)
	a.AddLsl(rC, rD, rW, 2)
	a.LoadU32(r9, rC, 0)
	g.initArg()
	a.B(have)
	a.Bind(zero)
	a.MovImm(r9, 0) // +0.0
	a.Bind(have)
	// Store 8-byte Value r9 at obj.Vals[idx], then run StickyImmix propBarrier.
	a.MovRR32(r8, rS)
	a.Load(rS, rCtx, scr(sKa))
	a.LoadU32(rC, rS, offObjVals)
	a.AddUxtw(rC, rCage, rC, 3)
	a.AddLsl(rC, rC, r8, 3)
	a.Store(rC, 0, r9)
	g.propBarrier(rS, r8, r9, nextStore)
	a.Bind(nextStore)
	g.incMem(rCtx, scr(sTop), 1)
	a.B(loop2)

	// The layout the stores leave, as amd64's.
	a.Bind(ok)
	a.Load(rS, rCtx, scr(sKa))
	a.Load(rC, rCtx, scr(sV1))
	a.LoadU32(r8, rC, offShapeRecordID)
	a.LoadU32(rT, rS, offHdrAux32)
	a.Cmp(r8, rT, false)
	a.BCond(EQ, made)
	a.LoadU32(rD, rC, offShapeN)
	a.LoadU8(rT, rS, offObjValn)
	a.CmpImm(rT, 255, false)
	a.BCond(EQ, okOOL)
	a.Store8(rS, offObjValn, rD)
	a.B(okSetShape)
	a.Bind(okOOL)
	a.LoadU32(rT, rS, offObjVals)
	a.Load(r9, rCtx, ncCageBase)
	a.AddLsl(rT, r9, rT, 3)
	a.AddImm(rT, rT, -int64(heapValueArrayHdrSize), true)
	a.Store32(rT, offVAInitLen, rD)
	a.Bind(okSetShape)
	a.Store32(rS, offHdrAux32, r8)
	g.layoutBarrier(rS, made)
	a.Bind(made)
	a.Load(r8, rCtx, scr(sRC))
	a.TstImm(r8, 1<<62, true)
	a.BCond(EQ, done)
	g.initFill(done)
	a.Bind(done)
	a.MovImm(rW, 1)
	a.Load(rK, rCtx, scr(sKind))
	a.Br(rK)
	a.Bind(miss)
	a.MovImm(rW, 0)
	a.Load(rK, rCtx, scr(sKind))
	a.Br(rK)
	a.Bind(short)
	g.initShortStores(ok, general)
}

// initShortStores makes a cached plan's at most four stores without
// defaults directly when the object is inline (Valn != 255), already
// logged (FlagLogged != 0, true for all fresh young objects), and all
// needed arguments are present; otherwise falls back to general.
func (g *armGen) initShortStores(done, slow Label) {
	a := g.a
	// r9 = *initCache, rS = objPtr.
	a.LoadU8(rT, rS, offObjValn)
	a.CmpImm(rT, 255, false)
	a.BCond(EQ, slow)
	a.LoadU8(rT, rS, offHdrFlags)
	a.TstImm(rT, uint64(heapFlagLogged), false)
	a.BCond(EQ, slow)
	a.LoadU8(r8, r9, off("initCache.need"))
	g.cmpMem(r8, rCtx, scr(sEnd))
	a.BCond(HI, slow)
	a.MovRR(rD, r9)
	a.LoadU32(r8, rS, offObjVals)
	a.Load(rT, rCtx, ncCageBase)
	a.AddLsl(rS, rT, r8, 3) // valsBase in rS
	a.Load(rC, rCtx, scr(sI))
	for i := 0; i < 4; i++ {
		if i != 0 {
			a.Load(rT, rCtx, scr(sSaved))
			a.CmpImm(rT, int64(i), true)
			a.BCond(LS, done)
		}
		a.LoadU8(rW, rD, off("initCache.args")+int32(i))
		a.LoadU16(rT, rD, off("initCache.slots")+int32(i*2))
		a.LoadIdx(r9, rC, rW, true)
		a.AddLsl(rJ, rS, rT, 3)
		a.Store(rJ, 0, r9)
	}
	a.B(done)
}

// initZero is amd64's, of the store at index rW of the plan at rD. rC, r8
// and r9 are its scratch.
func (g *armGen) initZero(next, miss Label) {
	a := g.a
	a.AddLsl(rC, rD, rW, 2)
	a.LoadU32(r9, rC, 0)
	a.TstImm(r9, 1, false)
	a.BCond(EQ, next)
	g.initArg()
	g.initFalsy(next, miss)
	a.MovImm(r9, 1)
	a.ShiftReg(Lsl, r9, r9, rW, true)
	a.Load(r8, rCtx, scr(sRC))
	a.Op(Orr, r8, r8, r9, true)
	a.Store(rCtx, scr(sRC), r8)
}

// initRecord is amd64's, of the slot in rS of the store at index rW. r8
// and r9 are its scratch.
func (g *armGen) initRecord(slot, nofit Label) {
	a := g.a
	a.Load(r8, rCtx, scr(sRC))
	a.TstImm(r8, 1<<62, true)
	a.BCond(EQ, slot)
	a.CmpImm(rS, 0xFFFF, true)
	a.BCond(HI, nofit)
	a.Load(r9, rCtx, scr(sBase))
	a.Load(r9, r9, ccRel(off("closureCode.ctorInit")))
	a.AddLsl(r9, r9, rW, 1)
	a.Store16(r9, off("initCache.slots"), rS)
	a.B(slot)
}

// initFill is amd64's.
func (g *armGen) initFill(done Label) {
	a := g.a
	L := a.NewLabel
	loop, next, first, put, own := L(), L(), L(), L(), L()
	pc := func(f string) int32 { return off("propCache." + f) }
	ic := func(f string) int32 { return off("initCache." + f) }
	offCCInit := ccRel(off("closureCode.ctorInit"))
	chainRefs := []string{"p1", "p2"}
	chainPtrs := []string{"s1", "s2", "cell"}
	a.Store(rCtx, scr(sV1), ZR)
	a.Store(rCtx, scr(sTop), ZR)
	a.Bind(loop)
	a.Load(rW, rCtx, scr(sTop))
	g.cmpMem(rW, rCtx, scr(sSaved))
	a.BCond(HS, put)
	a.Load(rD, rCtx, scr(sNF))
	g.initSite()
	a.Load(r9, rC, pc("next"))
	a.Cbz(r9, next, true)
	a.Load(r8, rCtx, scr(sV1))
	a.Cbz(r8, first, true)
	for _, f := range chainRefs {
		a.LoadU32(r9, rC, pc(f))
		a.LoadU32(rT, r8, pc(f))
		a.Cmp(r9, rT, false)
		a.BCond(NE, done)
	}
	for _, f := range chainPtrs {
		a.Load(r9, rC, pc(f))
		g.cmpMem(r9, r8, pc(f))
		a.BCond(NE, done)
	}
	a.B(next)
	a.Bind(first)
	a.Store(rCtx, scr(sV1), rC)
	a.Bind(next)
	g.incMem(rCtx, scr(sTop), 1)
	a.B(loop)
	a.Bind(put)
	a.MovImm(rW, 0)
	a.Load(rD, rCtx, scr(sNF))
	g.initSite()
	a.Load(r8, rC, pc("ownShape"))
	a.Load(r9, rC, pc("next"))
	a.Cbz(r9, own, true)
	a.Load(r8, rC, pc("shape"))
	a.Bind(own)
	a.Store(rCtx, scr(sTop), r8)
	cache := func() {
		a.Load(r9, rCtx, scr(sBase))
		a.Load(r9, r9, offCCInit)
	}
	// cache.to = rt.shapeTable[obj.Aux32] (via ptrStore).
	a.Load(rS, rCtx, scr(sKa))
	g.loadShape(rC, rS, r8, rT, done)
	cache()
	a.AddImm(rW, r9, int64(ic("to")), true)
	g.ptrStore()
	// Copy 32-bit Object Refs p1, p2 directly.
	cache()
	a.Load(r8, rCtx, scr(sV1))
	for _, f := range chainRefs {
		skip := L()
		a.MovImm(rC, 0)
		a.Cbz(r8, skip, true)
		a.LoadU32(rC, r8, pc(f))
		a.Bind(skip)
		a.Store32(r9, ic(f), rC)
	}
	// Copy Go pointers s1, s2, cell via ptrStore.
	for _, f := range chainPtrs {
		skip := L()
		cache()
		a.AddImm(rW, r9, int64(ic(f)), true)
		a.MovImm(rC, 0)
		a.Load(r8, rCtx, scr(sV1))
		a.Cbz(r8, skip, true)
		a.Load(rC, r8, pc(f))
		a.Bind(skip)
		g.ptrStore()
	}
	cache()
	a.LoadU8(rW, r9, ic("fills"))
	a.AddImm(rW, rW, 1, false)
	a.Store8(r9, ic("fills"), rW)
	a.AddImm(rW, r9, int64(ic("from")), true)
	a.Load(rC, rCtx, scr(sTop))
	g.ptrStore()
}

// initSite is amd64's: the cache of the store at index rW of the plan at
// rD, of the closureCode at sBase, in rC. r8 is its scratch.
func (g *armGen) initSite() {
	a := g.a
	a.AddLsl(rC, rD, rW, 2)
	a.LoadU32(rC, rC, 0)
	a.ShiftImm(Lsr, rC, rC, 16, false)
	a.MovImm(r8, uint64(sizePropCache))
	a.Mul(rC, rC, r8)
	a.Load(r8, rCtx, scr(sBase))
	g.addMem(rC, r8, offCCIC)
}

// initAdds is amd64's, of the cache at rC, the object at rS and the
// shape in r8. Preserves rW, rD, rS; r8, r9, rC, rT and rK are its scratch.
func (g *armGen) initAdds(miss Label) {
	a := g.a
	p1ok, p2ok, idxok := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.cmpMem(r8, rC, offPCShape)
	a.BCond(NE, miss)
	a.Load(r8, rC, offPCNext)
	a.Cbz(r8, miss, true)
	g.cmpMem(r8, rCtx, ncSetterNx)
	a.BCond(EQ, miss)
	a.LoadU32(r9, r8, offShapeRecordID)
	a.Cbz(r9, miss, false)
	a.Store(rCtx, scr(sV1), r8)
	a.LoadU16(r9, rS, offHdrAux16)
	a.TstImm(r9, uint64(objExtensible), false)
	a.BCond(EQ, miss)
	a.LoadU32(r9, rC, offPCP1)
	a.Cbz(r9, p1ok, false)
	g.refToPtr(r9, r9, rT)
	// An entry whose chain a cell answers for has no layout here (s1 nil).
	byCell := a.NewLabel()
	a.Load(rT, rC, offPCS1)
	a.Cbz(rT, byCell, true)
	a.LoadU32(rT, rT, offShapeRecordID)
	a.Cbz(rT, byCell, false)
	a.LoadU32(rK, r9, offHdrAux32)
	a.Cmp(rT, rK, false)
	a.BCond(EQ, p1ok)
	a.Bind(byCell)
	a.Load(r9, rC, offPCCell)
	a.Cbz(r9, miss, true)
	a.LoadU8(r9, r9, offCellValid)
	a.Cbz(r9, miss, false)
	a.Bind(p1ok)
	a.LoadU32(r9, rC, offPCP2)
	a.Cbz(r9, p2ok, false)
	g.refToPtr(r9, r9, rT)
	a.Load(rT, rC, offPCS2)
	a.Cbz(rT, miss, true)
	a.LoadU32(rT, rT, offShapeRecordID)
	a.LoadU32(rK, r9, offHdrAux32)
	a.Cmp(rT, rK, false)
	a.BCond(NE, miss)
	a.Bind(p2ok)
	g.initValCap(rC, rS, r9, miss)
	a.Load(r9, rCtx, scr(sTop))
	a.Cmp(r9, rC, true)
	a.BCond(HS, miss)
	a.Load(r8, rCtx, scr(sV1))
	g.cmpMemImm(r8, offShapeIndex, 0)
	a.BCond(NE, idxok)
	a.CmpImm(r9, int64(linearScanLimit), true)
	a.BCond(HS, miss)
	a.Bind(idxok)
	g.incMem(rCtx, scr(sTop), 1)
}

// initArg is amd64's: the 8-byte Value of the argument the plan's word in
// r9 stores, in r9. rC is its scratch.
func (g *armGen) initArg() {
	a := g.a
	undef, done := a.NewLabel(), a.NewLabel()
	a.Ubfx(r9, r9, 1, 15)
	g.cmpMem(r9, rCtx, scr(sEnd))
	a.BCond(HS, undef)
	a.Load(rC, rCtx, scr(sI))
	a.LoadIdx(r9, rC, r9, true)
	a.B(done)
	a.Bind(undef)
	a.Load(r9, rCtx, ncUndef)
	a.Bind(done)
}

// initFalsy is amd64's, of the 8-byte Value in r9. Preserves rW, rD, rS;
// rC, r8, rT and rK are its scratch.
func (g *armGen) initFalsy(truthy, miss Label) {
	a := g.a
	notNum, falsy := a.NewLabel(), a.NewLabel()
	a.Cmp(r9, rTag, true)
	a.BCond(HS, notNum)
	// 0, -0 and NaN: equal to 0, or unordered.
	a.FMovToF(0, r9)
	a.FMovToF(1, ZR)
	a.FCmp(0, 1)
	a.BCond(EQ, falsy)
	a.BCond(VS, falsy)
	a.B(truthy)
	a.Bind(notNum)
	for _, w := range []int32{ncUndef, ncNull, ncFalse} {
		g.cmpMem(r9, rCtx, w)
		a.BCond(EQ, falsy)
	}
	g.cmpMem(r9, rCtx, ncTrue)
	a.BCond(EQ, truthy)
	a.Load(rT, rCtx, ncObjBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rC, rT, 32, true)
	a.Cbnz(rC, miss, true)
	a.Cbz(rT, miss, false)
	a.MovRR32(r8, rT)
	g.refToPtr(r8, r8, rC)
	a.LoadU16(rC, r8, offHdrAux16)
	a.TstImm(rC, uint64(objHTMLDDA), false)
	a.BCond(NE, miss)
	a.B(truthy)
	a.Bind(falsy)
}

// newInit is amd64's: at hook, the flags nativeNew's answer's compare
// with 2 left.
func (g *armGen) newInit(hook, resume, done Label) {
	a := g.a
	fwd, back := a.NewLabel(), a.NewLabel()
	a.Bind(hook)
	a.BCond(EQ, done)
	a.Load(rW, rIP, 0)
	g.newSite()
	a.Load(r8, rC, offERC)
	a.LoadU32(r9, r8, off("regCode.fwdKind"))
	a.Cbnz(r9, fwd, false)
	// The constructor's own plan: object at win[1] (offset 8), args at win[2] (offset 16).
	a.Load(r9, rS, 8)
	a.MovRR32(r9, r9)
	g.refToPtr(r9, r9, rD)
	a.Store(rCtx, scr(sKa), r9)
	a.Load(r9, rC, offECl)
	a.Load(r9, r9, offClCode)
	g.addMem(r9, rCtx, ncCCBase)
	a.Store(rCtx, scr(sV1), r9)
	g.initWindowArgs()
	a.Adr(r9, back)
	a.Store(rCtx, scr(sKind), r9)
	a.B(g.initEntry())
	a.Bind(back)
	a.Cbz(rW, resume, true)
	a.Load(rW, rIP, 0)
	g.regA(rD)
	a.Load(r9, rD, 8)
	g.regB(rD)
	a.Store(rD, 0, r9)
	g.next()
	a.Bind(fwd)
	g.forwardInit(back, resume)
}

// initWindowArgs is amd64's: the instruction in rW, its window at rS.
func (g *armGen) initWindowArgs() {
	a := g.a
	a.AddImm(r9, rS, 16, true)
	a.Store(rCtx, scr(sI), r9)
	a.Ubfx(r9, rW, 8, 8)
	a.Store(rCtx, scr(sEnd), r9)
}

// forwardInit is amd64's: the entry at rC, the window at rS, the
// forwarder's code at r8.
func (g *armGen) forwardInit(back, resume Label) {
	a := g.a
	have, isCall, cmpFn, callArgs, argLoop, konst, undef, put, run := a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	propCache := uint64(sizePropCache)
	ncFwdArgs := off("nativeCtx.fwdArgs")
	saved := g.exit
	g.exit = resume
	a.Load(r9, rS, 8)
	a.MovRR32(r9, r9)
	g.refToPtr(r9, r9, rD)
	a.Store(rCtx, scr(sKa), r9)
	a.LoadU32(r9, r8, off("regCode.fwdKind"))
	a.Store(rCtx, scr(sRC), r9)
	a.LoadU32(r9, r8, off("regCode.fwdSites"))
	a.Store(rCtx, scr(sTop), r9)
	a.Store(rCtx, scr(sNF), r8)
	a.Load(r9, rC, offECl)
	a.Load(r9, r9, offClCode)
	g.addMem(r9, rCtx, ncCCBase)
	a.Store(rCtx, scr(sBase), r9)
	a.Load(rC, r9, offCCIC)
	a.Load(rD, rCtx, scr(sTop))
	a.AndImm(rD, rD, 0xFFFF, true)
	a.MovImm(r8, propCache)
	a.Mul(rD, rD, r8)
	a.Op(Add, rC, rC, rD, true)
	a.LoadU8(rD, rC, offPCFills)
	a.CmpImm(rD, int64(maxCacheFills), false)
	a.BCond(LO, have)
	a.Load(rC, r9, ccRel(off("closureCode.fwd")))
	a.Cbz(rC, resume, true)
	// The table's entry of the object's shape, which the shape's number
	// picks, out of line (final), past the handlers whose places the
	// number's load and the test of no shape would have moved: an object
	// with no shape yet is Go's, which gives it one.
	table := a.NewLabel()
	a.B(table)
	g.final = append(g.final, func() {
		a.Bind(table)
		a.Load(rS, rCtx, scr(sKa))
		g.loadShape(rD, rS, r9, rT, resume)
		a.LoadU32(rD, rD, offShapeNum)
		a.AndImm(rD, rD, uint64(fwdWays-1), false)
		a.Mul(rD, rD, r8)
		a.Op(Add, rC, rC, rD, true)
		a.B(have)
	})
	a.Bind(have)
	a.Load(rS, rCtx, scr(sKa))
	g.readSlot(rS)
	// Method Value in r9; validate non-bound closure function with a non-class initPlan.
	a.Load(r9, rC, 0)
	g.valToFuncData(rD, r9, r8, resume)
	a.LoadU8(r8, rD, offFDBound)
	a.Cbnz(r8, resume, false)
	a.Load(rD, rD, offFDClosure)
	a.Cbz(rD, resume, true)
	a.Load(rD, rD, offClCode)
	g.addMem(rD, rCtx, ncCCBase)
	a.Store(rCtx, scr(sV1), rD)
	a.Load(r8, rD, offCCReg)
	a.Cbz(r8, resume, true)
	// Not a class's constructor's, which a call of it throws for.
	a.LoadU32(rC, r8, off("regCode.initNew"))
	a.Cbnz(rC, resume, false)
	a.Load(r8, r8, off("regCode.initPlan")+8)
	a.Cbz(r8, resume, true)
	// Method object pointer in rS for reading its apply or call.
	a.MovRR32(rS, r9)
	g.refToPtr(rS, rS, r8)
	a.Load(r9, rCtx, scr(sBase))
	a.Load(rC, r9, offCCIC)
	a.Load(rD, rCtx, scr(sTop))
	a.ShiftImm(Lsr, rD, rD, 16, false)
	a.MovImm(r8, propCache)
	a.Mul(rD, rD, r8)
	a.Op(Add, rC, rC, rD, true)
	g.readSlot(rS)
	a.Load(r9, rC, 0)
	a.Load(rT, rCtx, ncObjBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rC, rT, 32, true)
	a.Cbnz(rC, resume, true)
	a.MovRR32(r8, rT)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, offRtRealm)
	g.cmpMemImm(rCtx, scr(sRC), int64(fwdCall))
	a.BCond(EQ, isCall)
	g.addMem(rD, rCtx, ncApplyAt)
	a.B(cmpFn)
	a.Bind(isCall)
	g.addMem(rD, rCtx, ncCallFn)
	a.Bind(cmpFn)
	a.LoadU32(rT, rD, 0)
	a.Cmp(r8, rT, false)
	a.BCond(NE, resume)
	g.exit = saved
	a.Load(rW, rIP, 0)
	g.regA(rS)
	g.cmpMemImm(rCtx, scr(sRC), int64(fwdCall))
	a.BCond(EQ, callArgs)
	g.initWindowArgs()
	a.B(run)
	a.Bind(callArgs)
	// rD the next argument's plan, rC its index, r8 the forwarder's
	// argument count.
	a.Load(r8, rCtx, scr(sNF))
	a.Load(rD, r8, off("regCode.fwdArgs"))
	a.Load(rC, r8, off("regCode.fwdArgs")+8)
	a.Store(rCtx, scr(sEnd), rC)
	a.Ubfx(r8, rW, 8, 8)
	a.MovImm(rC, 0)
	a.Bind(argLoop)
	g.cmpMem(rC, rCtx, scr(sEnd))
	a.BCond(HS, run)
	a.Load(rW, rD, off("fwdArg.param"))
	a.CmpImm(rW, 0, true)
	a.BCond(LT, konst)
	a.Cmp(rW, r8, true)
	a.BCond(HS, undef)
	a.AddLsl(rW, rS, rW, 3)
	a.Load(r9, rW, 16)
	a.B(put)
	a.Bind(konst)
	a.Load(r9, rD, off("fwdArg.k"))
	a.B(put)
	a.Bind(undef)
	a.Load(r9, rCtx, ncUndef)
	a.Bind(put)
	a.AddLsl(rT, rCtx, rC, 3)
	a.Store(rT, ncFwdArgs, r9)
	a.AddImm(rC, rC, 1, true)
	a.AddImm(rD, rD, int64(size("fwdArg")), true)
	a.B(argLoop)
	a.Bind(run)
	isApply := a.NewLabel()
	g.cmpMemImm(rCtx, scr(sRC), int64(fwdCall))
	a.BCond(NE, isApply)
	a.AddImm(r9, rCtx, int64(ncFwdArgs), true)
	a.Store(rCtx, scr(sI), r9)
	a.Bind(isApply)
	a.Adr(r9, back)
	a.Store(rCtx, scr(sKind), r9)
	a.B(g.initEntry())
}

// applyInit is amd64's.
func (g *armGen) applyInit(hook, resume Label) {
	a := g.a
	back := a.NewLabel()
	a.Bind(hook)
	a.Cbz(rW, g.exit, true)
	a.Load(rC, rCtx, scr(sE))
	a.Load(rS, rCtx, scr(sWin))
	a.Load(r9, rS, 8)
	a.MovRR32(r9, r9)
	g.refToPtr(r9, r9, rD)
	a.Store(rCtx, scr(sKa), r9)
	a.Load(r9, rC, offECl)
	a.Load(r9, r9, offClCode)
	g.addMem(r9, rCtx, ncCCBase)
	a.Store(rCtx, scr(sV1), r9)
	a.AddImm(r9, rS, 16, true)
	a.Store(rCtx, scr(sI), r9)
	a.Load(r9, rCtx, scr(sArgc))
	a.Store(rCtx, scr(sEnd), r9)
	a.Adr(r9, back)
	a.Store(rCtx, scr(sKind), r9)
	a.B(g.initEntry())
	a.Bind(back)
	a.Cbz(rW, resume, true)
	a.Load(rW, rIP, 0)
	a.Load(r9, rCtx, ncUndef)
	g.storeRegA(r9)
}
