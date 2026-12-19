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

// initRun is amd64's: rS the object, rD the plan and rW the store's
// index while the stores are checked; then the scratch alone, which
// ptrStore keeps.
func (g *armGen) initRun() {
	a := g.a
	shapeOff := off("Object.shape")
	L := a.NewLabel
	loop1, existing, next1, cold, idxok, p1ok, hit, hitLoop, hitNext := L(), L(), L(), L(), L(), L(), L(), L(), L()
	phase2, p2start, loop2, zero, have, own, cached, slot, nofit := L(), L(), L(), L(), L(), L(), L(), L(), L()
	ok, made, done, miss := L(), L(), L(), L()
	short, general := L(), L()
	ic := func(f string) int32 { return off("initCache." + f) }
	a.Bind(g.initL)
	a.Load(r9, rCtx, scr(sV1))
	a.Store(rCtx, scr(sBase), r9)
	a.Load(rW, r9, offCCReg)
	a.Load(rD, rW, offRCInitPlan)
	a.Store(rCtx, scr(sNF), rD)
	a.Load(rC, rW, offRCInitPlan+8)
	a.Store(rCtx, scr(sSaved), rC)
	a.Load(rS, rCtx, scr(sKa))
	a.Load(r8, rS, shapeOff)
	a.Cbz(r8, miss, true)
	a.Store(rCtx, scr(sRC), ZR)

	// The template's cache, as amd64's: r9 it, r8 the object's layout.
	a.Load(r9, r9, offCCInit)
	a.Cbz(r9, cold, true)
	g.cmpMem(r8, r9, ic("from"))
	a.BCond(NE, cold)
	a.Load(rC, r9, ic("to"))
	g.cmpMem(rC, rS, shapeOff)
	a.BCond(EQ, hit)
	a.LoadU32(rW, rC, off("shape.n"))
	a.LoadU32(rT, rS, off("Object.valc"))
	a.Cmp(rW, rT, false)
	a.BCond(HI, cold)
	a.CmpImm(rW, int64(linearScanLimit), false)
	a.BCond(LS, idxok)
	g.cmpMemImm(rC, off("shape.index"), 0)
	a.BCond(EQ, cold)
	a.Bind(idxok)
	a.LoadU16(rW, rS, offObjFlags)
	a.AndImm(rW, rW, uint64(objExtensible|objPolyProto), false)
	a.CmpImm(rW, int64(objExtensible), false)
	a.BCond(NE, cold)
	a.Load(rC, r9, ic("p1"))
	a.Cbz(rC, p1ok, true)
	a.Load(rW, rC, shapeOff)
	g.cmpMem(rW, r9, ic("s1"))
	a.BCond(EQ, p1ok)
	a.Load(rC, r9, ic("cell"))
	a.Cbz(rC, cold, true)
	a.LoadU8(rW, rC, offCellValid)
	a.Cbz(rW, cold, false)
	a.Bind(p1ok)
	a.Load(rC, r9, ic("p2"))
	a.Cbz(rC, hit, true)
	a.Load(rW, rC, shapeOff)
	g.cmpMem(rW, r9, ic("s2"))
	a.BCond(NE, cold)
	a.Bind(hit)
	a.Load(rC, r9, ic("to"))
	a.Store(rCtx, scr(sV1), rC)
	a.MovImm(rW, 1<<63)
	a.Store(rCtx, scr(sRC), rW)
	a.LoadU8(r8, r9, ic("plain"))
	a.Cbnz(r8, short, false)
	a.Bind(general)
	a.MovImm(rW, 0)
	a.Bind(hitLoop)
	g.cmpMem(rW, rCtx, scr(sSaved))
	a.BCond(HS, phase2)
	g.initZero(hitNext, miss)
	a.Bind(hitNext)
	a.AddImm(rW, rW, 1, true)
	a.B(hitLoop)

	a.Bind(cold)
	a.Load(r8, rS, shapeOff)
	a.Store(rCtx, scr(sV1), r8)
	a.LoadU32(r9, rS, off("Object.valn"))
	a.Store(rCtx, scr(sTop), r9)
	a.MovImm(rW, 0)
	a.Bind(loop1)
	g.cmpMem(rW, rCtx, scr(sSaved))
	a.BCond(HS, phase2)
	g.initSite()
	a.Load(r8, rCtx, scr(sV1))
	g.cmpMem(r8, rC, off("propCache.ownShape"))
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
	a.Load(r8, rC, off("propCache.next"))
	a.Cbz(r8, own, true)
	a.LoadU32(rS, r8, off("shape.n"))
	a.AddImm(rS, rS, -1, true)
	g.initRecord(slot, nofit)
	a.Bind(own)
	a.LoadS32(rS, rC, off("propCache.idx"))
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
	a.Load(r8, rCtx, scr(sKa))
	a.Load(r8, r8, off("Object.valp"))
	a.AddLsl(rS, r8, rS, 4)
	a.Load(r8, rCtx, scr(sRC))
	a.ShiftReg(Lsr, r8, r8, rW, true)
	a.TstImm(r8, 1, true)
	a.BCond(NE, zero)
	a.AddLsl(rC, rD, rW, 2)
	a.LoadU32(r9, rC, 0)
	g.initArg()
	a.B(have)
	a.Bind(zero)
	a.MovImm(r9, 0)
	a.MovImm(r8, 0)
	a.Bind(have)
	a.Store(rS, 0, r9)
	a.MovRR(rC, r8)
	a.AddImm(rW, rS, 8, true)
	g.ptrStore()
	g.incMem(rCtx, scr(sTop), 1)
	a.B(loop2)

	// The layout the stores leave, as amd64's.
	a.Bind(ok)
	a.Load(rS, rCtx, scr(sKa))
	a.Load(rC, rCtx, scr(sV1))
	g.cmpMem(rC, rS, shapeOff)
	a.BCond(EQ, made)
	a.LoadU32(rD, rC, off("shape.n"))
	a.Store32(rS, off("Object.valn"), rD)
	a.AddImm(rW, rS, int64(shapeOff), true)
	g.ptrStore()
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
// defaults. sTop keeps the cache across barriers, with its argument
// indexes and slots; sSaved keeps the number of stores.
func (g *armGen) initShortStores(done, slow Label) {
	a := g.a
	idle, marking := a.NewLabel(), a.NewLabel()
	a.B(idle)
	a.Bind(marking)
	// Append the idle path to keep the existing native code at its offsets.
	g.end = append(g.end, func() { g.initShortIdle(idle, marking, done, slow) })
	g.cmpMem(r8, rCtx, scr(sEnd))
	a.BCond(HI, slow)
	a.Store(rCtx, scr(sTop), r9)
	for i := 0; i < 4; i++ {
		if i != 0 {
			a.Load(rW, rCtx, scr(sSaved))
			a.CmpImm(rW, int64(i), true)
			a.BCond(LS, done)
		}
		a.Load(rD, rCtx, scr(sTop))
		a.LoadU8(rC, rD, off("initCache.args")+int32(i))
		a.LoadU16(rD, rD, off("initCache.slots")+int32(i*2))
		a.Load(rS, rCtx, scr(sI))
		a.AddLsl(rC, rS, rC, 4)
		a.Load(r9, rC, 0)
		a.Load(r8, rC, 8)
		a.Load(rS, rCtx, scr(sKa))
		a.Load(rS, rS, off("Object.valp"))
		a.AddLsl(rS, rS, rD, 4)
		a.Store(rS, 0, r9)
		a.MovRR(rC, r8)
		a.AddImm(rW, rS, 8, true)
		g.ptrStore()
	}
	a.B(done)
}

// initShortIdle copies a short plan while the collector is idle. There
// is no safe point between the flag's test and the stores; marking takes
// the existing per-pointer barrier path, with need already in r8.
func (g *armGen) initShortIdle(start, marking, done, slow Label) {
	a := g.a
	a.Bind(start)
	a.LoadU8(r8, r9, off("initCache.need"))
	g.wbTest(marking)
	g.cmpMem(r8, rCtx, scr(sEnd))
	a.BCond(HI, slow)
	a.MovRR(rD, r9)
	a.Load(rS, rCtx, scr(sKa))
	a.Load(rS, rS, off("Object.valp"))
	a.Load(rC, rCtx, scr(sI))
	for i := 0; i < 4; i++ {
		if i != 0 {
			a.Load(rT, rCtx, scr(sSaved))
			a.CmpImm(rT, int64(i), true)
			a.BCond(LS, done)
		}
		a.LoadU8(rW, rD, off("initCache.args")+int32(i))
		a.LoadU16(rT, rD, off("initCache.slots")+int32(i*2))
		a.AddLsl(rJ, rS, rT, 4)
		a.AddLsl(rW, rC, rW, 4)
		a.Load(r9, rW, 0)
		a.Load(r8, rW, 8)
		a.Store(rJ, 0, r9)
		a.Store(rJ, 8, r8)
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
	a.Load(r9, r9, offCCInit)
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
	chain := []string{"p1", "s1", "p2", "s2", "cell"}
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
	for _, f := range chain {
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
	cache()
	a.AddImm(rW, r9, int64(ic("to")), true)
	a.Load(rS, rCtx, scr(sKa))
	a.Load(rC, rS, off("Object.shape"))
	g.ptrStore()
	for _, f := range chain {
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
	a.MovImm(r8, uint64(size("propCache")))
	a.Mul(rC, rC, r8)
	a.Load(r8, rCtx, scr(sBase))
	g.addMem(rC, r8, offCCIC)
}

// initAdds is amd64's, of the cache at rC, the object at rS and the
// shape in r8. r9 is its scratch.
func (g *armGen) initAdds(miss Label) {
	a := g.a
	p1ok, p2ok, idxok := a.NewLabel(), a.NewLabel(), a.NewLabel()
	shapeOff := off("Object.shape")
	g.cmpMem(r8, rC, off("propCache.shape"))
	a.BCond(NE, miss)
	a.Load(r8, rC, off("propCache.next"))
	a.Cbz(r8, miss, true)
	g.cmpMem(r8, rCtx, ncSetterNx)
	a.BCond(EQ, miss)
	a.LoadU16(r9, rS, offObjFlags)
	a.TstImm(r9, uint64(objExtensible), false)
	a.BCond(EQ, miss)
	a.Load(r9, rC, off("propCache.p1"))
	a.Cbz(r9, p1ok, true)
	a.Load(r9, r9, shapeOff)
	g.cmpMem(r9, rC, off("propCache.s1"))
	a.BCond(EQ, p1ok)
	a.Load(r9, rC, off("propCache.cell"))
	a.Cbz(r9, miss, true)
	a.LoadU8(r9, r9, offCellValid)
	a.Cbz(r9, miss, false)
	a.Bind(p1ok)
	a.Load(r9, rC, off("propCache.p2"))
	a.Cbz(r9, p2ok, true)
	a.Load(r9, r9, shapeOff)
	g.cmpMem(r9, rC, off("propCache.s2"))
	a.BCond(NE, miss)
	a.Bind(p2ok)
	a.Load(r9, rCtx, scr(sTop))
	a.LoadU32(rC, rS, off("Object.valc"))
	a.Cmp(r9, rC, true)
	a.BCond(HS, miss)
	g.cmpMemImm(r8, off("shape.index"), 0)
	a.BCond(NE, idxok)
	a.CmpImm(r9, int64(linearScanLimit), true)
	a.BCond(HS, miss)
	a.Bind(idxok)
	g.incMem(rCtx, scr(sTop), 1)
	a.Store(rCtx, scr(sV1), r8)
}

// initArg is amd64's: the argument the plan's word in r9 stores, in r9
// and r8. rC is its scratch.
func (g *armGen) initArg() {
	a := g.a
	undef, done := a.NewLabel(), a.NewLabel()
	a.Ubfx(r9, r9, 1, 15)
	g.cmpMem(r9, rCtx, scr(sEnd))
	a.BCond(HS, undef)
	a.Load(rC, rCtx, scr(sI))
	a.AddLsl(rC, rC, r9, 4)
	a.Load(r9, rC, 0)
	a.Load(r8, rC, 8)
	a.B(done)
	a.Bind(undef)
	a.Load(r9, rCtx, ncUndef)
	a.MovImm(r8, 0)
	a.Bind(done)
}

// initFalsy is amd64's, of the value in r9 and r8. rC is its scratch.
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
	g.cmpMem(r9, rCtx, ncObjBits)
	a.BCond(NE, miss)
	a.LoadU16(rC, r8, offObjFlags)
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
	a.LoadU32(r9, r8, offRCFwdKind)
	a.Cbnz(r9, fwd, false)
	a.Load(r9, rS, 24)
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
	a.Load(r9, rD, 16)
	a.Load(r8, rD, 24)
	g.regB(rW)
	g.storeValue()
	a.Bind(fwd)
	g.forwardInit(back, resume)
}

// initWindowArgs is amd64's: the instruction in rW, its window at rS.
func (g *armGen) initWindowArgs() {
	a := g.a
	a.AddImm(r9, rS, 32, true)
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
	propCache := uint64(size("propCache"))
	saved := g.exit
	g.exit = resume
	a.Load(r9, rS, 24)
	a.Store(rCtx, scr(sKa), r9)
	a.LoadU32(r9, r8, offRCFwdKind)
	a.Store(rCtx, scr(sRC), r9)
	a.LoadU32(r9, r8, offRCFwdSites)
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
	a.LoadU8(rD, rC, off("propCache.fills"))
	a.CmpImm(rD, int64(maxCacheFills), false)
	a.BCond(LO, have)
	a.Load(rC, r9, offCCFwd)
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
		a.Load(rD, rS, off("Object.shape"))
		a.Cbz(rD, resume, true)
		a.LoadU32(rD, rD, off("shape.num"))
		a.AndImm(rD, rD, uint64(fwdWays-1), false)
		a.Mul(rD, rD, r8)
		a.Op(Add, rC, rC, rD, true)
		a.B(have)
	})
	a.Bind(have)
	a.Load(rS, rCtx, scr(sKa))
	g.readSlot()
	a.Load(r9, rC, 0)
	g.cmpMem(r9, rCtx, ncObjBits)
	a.BCond(NE, resume)
	a.Load(rS, rC, 8)
	a.LoadU16(rD, rS, offObjFlags)
	a.TstImm(rD, uint64(objHasData), false)
	a.BCond(EQ, resume)
	a.Load(rD, rS, sizeObj+offExtData)
	g.cmpMem(rD, rCtx, ncFuncT)
	a.BCond(NE, resume)
	a.Load(rD, rS, sizeObj+offExtData+8)
	a.LoadU8(r8, rD, offFDBound)
	a.Cbnz(r8, resume, false)
	a.Load(rD, rD, offFdClosure)
	a.Cbz(rD, resume, true)
	a.Load(rD, rD, offClCode)
	g.addMem(rD, rCtx, ncCCBase)
	a.Store(rCtx, scr(sV1), rD)
	a.Load(r8, rD, offCCReg)
	a.Cbz(r8, resume, true)
	// Not a class's constructor's, which a call of it throws for.
	a.LoadU32(r9, r8, offRCInitNew)
	a.Cbnz(r9, resume, false)
	a.Load(r8, r8, offRCInitPlan+8)
	a.Cbz(r8, resume, true)
	a.Load(r9, rCtx, scr(sBase))
	a.Load(rC, r9, offCCIC)
	a.Load(rD, rCtx, scr(sTop))
	a.ShiftImm(Lsr, rD, rD, 16, false)
	a.MovImm(r8, propCache)
	a.Mul(rD, rD, r8)
	a.Op(Add, rC, rC, rD, true)
	g.readSlot()
	a.Load(r9, rC, 0)
	g.cmpMem(r9, rCtx, ncObjBits)
	a.BCond(NE, resume)
	a.Load(r8, rC, 8)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, rtRel(0))
	g.cmpMemImm(rCtx, scr(sRC), int64(fwdCall))
	a.BCond(EQ, isCall)
	g.addMem(rD, rCtx, ncApplyAt)
	a.B(cmpFn)
	a.Bind(isCall)
	g.addMem(rD, rCtx, ncCallFn)
	a.Bind(cmpFn)
	g.cmpMem(r8, rD, 0)
	a.BCond(NE, resume)
	g.exit = saved
	a.Load(rW, rIP, 0)
	g.regA(rS)
	g.cmpMemImm(rCtx, scr(sRC), int64(fwdCall))
	a.BCond(EQ, callArgs)
	g.initWindowArgs()
	a.B(run)
	a.Bind(callArgs)
	// rD the next argument's plan, rC twice its index, r8 the
	// forwarder's argument count.
	a.Load(r8, rCtx, scr(sNF))
	a.Load(rD, r8, offRCFwdArgs)
	a.Load(rC, r8, offRCFwdArgs+8)
	a.Store(rCtx, scr(sEnd), rC)
	a.Op(Add, rC, rC, rC, true)
	a.Store(rCtx, scr(sSaved), rC)
	a.Ubfx(r8, rW, 8, 8)
	a.MovImm(rC, 0)
	a.Bind(argLoop)
	g.cmpMem(rC, rCtx, scr(sSaved))
	a.BCond(HS, run)
	a.Load(rW, rD, off("fwdArg.param"))
	a.CmpImm(rW, 0, true)
	a.BCond(LT, konst)
	a.Cmp(rW, r8, true)
	a.BCond(HS, undef)
	a.AddLsl(rW, rS, rW, 4)
	a.Load(r9, rW, 32)
	a.Load(rW, rW, 40)
	a.B(put)
	a.Bind(konst)
	a.Load(r9, rD, off("fwdArg.k"))
	a.Load(rW, rD, off("fwdArg.k")+8)
	a.B(put)
	a.Bind(undef)
	a.Load(r9, rCtx, ncUndef)
	a.MovImm(rW, 0)
	a.Bind(put)
	a.AddLsl(rT, rCtx, rC, 3)
	a.Store(rT, ncFwdArgs, r9)
	a.Store(rT, ncFwdArgs+8, rW)
	a.AddImm(rC, rC, 2, true)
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
	a.Load(r9, rS, 24)
	a.Store(rCtx, scr(sKa), r9)
	a.Load(r9, rC, offECl)
	a.Load(r9, r9, offClCode)
	g.addMem(r9, rCtx, ncCCBase)
	a.Store(rCtx, scr(sV1), r9)
	a.AddImm(r9, rS, 32, true)
	a.Store(rCtx, scr(sI), r9)
	a.Load(r9, rCtx, scr(sArgc))
	a.Store(rCtx, scr(sEnd), r9)
	a.Adr(r9, back)
	a.Store(rCtx, scr(sKind), r9)
	a.B(g.initEntry())
	a.Bind(back)
	a.Cbz(rW, resume, true)
	a.Load(rW, rIP, 0)
	g.regA(rW)
	a.Load(r9, rCtx, ncUndef)
	a.MovImm(r8, 0)
	g.storeValue()
}

// log2 is n's base-2 logarithm, n a power of 2.
func log2(n int) int {
	k := 0
	for n > 1 {
		n >>= 1
		k++
	}
	return k
}
