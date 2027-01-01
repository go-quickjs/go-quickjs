package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"

// The native initializer. A construction whose constructor's code has an
// initializer's plan (package vm's regCode initPlan: the register
// compiler's RegCode.Stores) -- a body that only stores its parameters in
// this, some made 0 where falsy -- has its stores made here, without the
// constructor's frame; so has one through a forwarder (fwdKind), whose
// method, this.k, has a plan and whose apply or call is the realm's, and an
// apply_args whose target has one. nativeNew and nativeApply say where the
// handler may try (3): the JIT not running, no interrupt due, the frames the
// bodies would have had within the limit. Every store is checked first, as
// set_prop's handler checks it (an own writable data property of the
// shape the stores before it leave, or an addition addTransition would
// make), and a parameter made 0 is decided; anything else, and the body
// runs, in its frame, with nothing written. The stores are then made in
// order, each at its slot -- an own property's, or the one its addition's
// layout gives it, in the room the check found -- with StickyImmix
// property barriers; and the layout the last leaves and its count of
// values are given the object once, with no layout between them that any
// code could have seen.

// initEntry is the label of initRun, emitted once after the handlers.
func (g *nativeGen) initEntry() Label {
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
func (g *nativeGen) initValCap(dst, obj, tmp Reg, fail Label) {
	a := g.a
	ool, done := a.NewLabel(), a.NewLabel()
	a.LoadU8(tmp, obj, offObjValn)
	a.OpImm(Cmp, tmp, 255, false)
	a.Jcc(CondE, ool)
	a.LoadU8(dst, obj, offObjInlineCap)
	a.Jmp(done)
	a.Bind(ool)
	a.LoadU32(tmp, obj, offObjVals)
	a.Op(Test, tmp, tmp, false)
	a.Jcc(CondE, fail)
	a.Load(dst, RDI, ncCageBase)
	a.LeaIdx(tmp, dst, tmp, 8, -heapValueArrayHdrSize)
	a.LoadU32(dst, tmp, offVAAllocCap)
	a.Bind(done)
}

// initValLen loads the property count of the engine-heap object at obj into
// dst (Valn if != 255, else ValueArrayHeader.InitLen), jumping to fail if
// Vals == 0 when Valn == 255. tmp is scratch (distinct from dst and obj).
func (g *nativeGen) initValLen(dst, obj, tmp Reg, fail Label) {
	a := g.a
	done := a.NewLabel()
	a.LoadU8(dst, obj, offObjValn)
	a.OpImm(Cmp, dst, 255, false)
	a.Jcc(CondNE, done)
	a.LoadU32(tmp, obj, offObjVals)
	a.Op(Test, tmp, tmp, false)
	a.Jcc(CondE, fail)
	a.Load(dst, RDI, ncCageBase)
	a.LeaIdx(tmp, dst, tmp, 8, -heapValueArrayHdrSize)
	a.LoadU32(dst, tmp, offVAInitLen)
	a.Bind(done)
}

// initRun makes the stores of the plan of the code of the closureCode at
// sV1 (relative to cc, as ncCCBase makes it) in the engine-heap object at
// sKa (*heap.ObjectHeader), of the 8-byte arguments at sI, sEnd of them,
// and goes on at the address in sKind, RAX 1 where it made them and 0
// where it made none. It keeps in the scratch the closureCode (sBase), the
// plan and its length (sNF, sSaved), the shape and count of values the
// stores so far leave (sV1, sTop) -- then the last one's shape and the
// store made -- and the stores whose parameter is made 0 (sRC), whose bit
// 63 says the template's initCache answered for the object (a hit) and bit
// 62 that the stores refill it.
//
// An object of the layout the cache went from, its chain as the cache's
// additions found it, with room for the layout it went to, is a hit: no
// store is checked, the parameters made 0 are decided, and each value
// goes to the slot the cache says. Any other is checked store by store,
// as set_prop's handler checks each, and refills the cache.
func (g *nativeGen) initRun() {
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
	a.Load(R9, RDI, scr(sV1))
	a.Store(RDI, scr(sBase), R9)
	a.Load(RAX, R9, offCCReg)
	a.Load(RDX, RAX, offRCInitPlan)
	a.Store(RDI, scr(sNF), RDX)
	a.Load(RCX, RAX, offRCInitPlan+8)
	a.Store(RDI, scr(sSaved), RCX)
	a.Load(RSI, RDI, scr(sKa))
	g.loadShape(R8, RSI, RCX, miss)
	a.StoreImm(RDI, scr(sRC), 0)

	// The template's cache: R9 it, R8 the object's layout (*shape), RSI the
	// object (*heap.ObjectHeader).
	a.Load(R9, R9, offCCInit)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, cold)
	a.CmpMem(R8, R9, ic("from"), true)
	a.Jcc(CondNE, cold)
	a.Load(RCX, R9, ic("to"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, cold)
	a.Op(Cmp, RCX, R8, true)
	a.Jcc(CondE, hit)
	// Additions: to must have a registered recordID, room for the values of
	// to, its index past the linear scan's keys, the object extensible with
	// its prototype in its layout, and the chain as the additions' caches
	// checked it (initAdds).
	a.LoadU32(RAX, RCX, offShapeRecordID)
	a.Op(Test, RAX, RAX, false)
	a.Jcc(CondE, cold)
	g.initValCap(RDX, RSI, RAX, cold)
	a.LoadU32(RAX, RCX, offShapeN)
	a.Op(Cmp, RAX, RDX, false)
	a.Jcc(CondA, cold)
	a.OpImm(Cmp, RAX, linearScanLimit, false)
	a.Jcc(CondBE, idxok)
	a.CmpMemImm8(RCX, offShapeIndex, 0)
	a.Jcc(CondE, cold)
	a.Bind(idxok)
	a.LoadU16(RAX, RSI, offHdrAux16)
	a.OpImm(And, RAX, int32(objExtensible|objPolyProto), false)
	a.OpImm(Cmp, RAX, int32(objExtensible), false)
	a.Jcc(CondNE, cold)
	a.LoadU32(RCX, R9, ic("p1"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, p1ok)
	g.refToPtr(RCX, RCX, RAX)
	// An entry whose chain a cell answers for has no layout here (s1 nil).
	byCell := a.NewLabel()
	a.Load(RAX, R9, ic("s1"))
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, byCell)
	a.LoadU32(RAX, RAX, offShapeRecordID)
	a.Op(Test, RAX, RAX, false)
	a.Jcc(CondE, byCell)
	a.CmpMem(RAX, RCX, offHdrAux32, false)
	a.Jcc(CondE, p1ok)
	a.Bind(byCell)
	a.Load(RCX, R9, ic("cell"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, cold)
	a.LoadU8(RAX, RCX, offCellValid)
	a.Op(Test, RAX, RAX, false)
	a.Jcc(CondE, cold)
	a.Bind(p1ok)
	a.LoadU32(RCX, R9, ic("p2"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, hit)
	g.refToPtr(RCX, RCX, RAX)
	a.Load(RAX, R9, ic("s2"))
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, cold)
	a.LoadU32(RAX, RAX, offShapeRecordID)
	a.CmpMem(RAX, RCX, offHdrAux32, false)
	a.Jcc(CondNE, cold)

	// A hit: the layout the stores leave is to; only the parameters made
	// 0 are decided.
	a.Bind(hit)
	a.Load(RCX, R9, ic("to"))
	a.Store(RDI, scr(sV1), RCX)
	a.MovImm(RAX, 1<<63)
	a.Store(RDI, scr(sRC), RAX)
	a.LoadU8(R8, R9, ic("plain"))
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, short)
	a.Bind(general)
	a.Load(RDX, RDI, scr(sNF))
	a.Op(Xor, RAX, RAX, false)
	a.Bind(hitLoop)
	a.CmpMem(RAX, RDI, scr(sSaved), true)
	a.Jcc(CondAE, phase2)
	g.initZero(hitNext, miss)
	a.Bind(hitNext)
	a.OpImm(Add, RAX, 1, true)
	a.Jmp(hitLoop)

	// Each store checked: RSI the object, RDX the plan, RAX the store's
	// index.
	a.Bind(cold)
	g.loadShape(R8, RSI, RCX, miss)
	a.Store(RDI, scr(sV1), R8)
	g.initValLen(R9, RSI, RCX, miss)
	a.Store(RDI, scr(sTop), R9)
	a.Load(RDX, RDI, scr(sNF))
	a.Op(Xor, RAX, RAX, false)
	a.Bind(loop1)
	a.CmpMem(RAX, RDI, scr(sSaved), true)
	a.Jcc(CondAE, phase2)
	g.initSite()
	a.Load(R8, RDI, scr(sV1))
	a.CmpMem(R8, RCX, offPCOwnShape, true)
	a.Jcc(CondE, existing)
	g.initAdds(miss)
	a.Bind(existing)
	g.initZero(next1, miss)
	a.Bind(next1)
	a.OpImm(Add, RAX, 1, true)
	a.Jmp(loop1)

	// Checked store by store, the cache is refilled where it may be: its
	// from emptied first, then each slot recorded as it is written.
	a.Bind(phase2)
	a.Load(R8, RDI, scr(sRC))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondS, p2start)
	a.Load(R9, RDI, scr(sBase))
	a.Load(R9, R9, offCCInit)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, p2start)
	a.LoadU8(RAX, R9, ic("fills"))
	a.OpImm(Cmp, RAX, maxCacheFills, false)
	a.Jcc(CondAE, p2start)
	a.Lea(RAX, R9, ic("from"))
	a.Op(Xor, RCX, RCX, false)
	g.ptrStore()
	a.Load(R8, RDI, scr(sRC))
	a.MovImm(R9, 1<<62)
	a.Op(Or, R8, R9, true)
	a.Store(RDI, scr(sRC), R8)

	// Each store made, its index at sTop, at its slot: the cache's on a
	// hit; else an own property's idx, an addition's the last of its
	// transition's layout -- the values past valn in the room the checks
	// found. sV1 keeps the layout the stores leave, given the object once
	// they are all made.
	a.Bind(p2start)
	a.StoreImm(RDI, scr(sTop), 0)
	a.Bind(loop2)
	a.Load(RAX, RDI, scr(sTop))
	a.CmpMem(RAX, RDI, scr(sSaved), true)
	a.Jcc(CondAE, ok)
	a.Load(RDX, RDI, scr(sNF))
	a.Load(R8, RDI, scr(sRC))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondS, cached)
	g.initSite()
	a.Load(R8, RCX, offPCNext)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, own)
	a.LoadU32(RSI, R8, offShapeN)
	a.OpImm(Sub, RSI, 1, true)
	g.initRecord(slot, nofit)
	a.Bind(own)
	a.LoadS32(RSI, RCX, offPCIdx)
	g.initRecord(slot, nofit)
	a.Bind(nofit)
	// A slot past 16 bits: no refill.
	a.Load(R8, RDI, scr(sRC))
	a.MovImm(R9, ^uint64(1<<62))
	a.Op(And, R8, R9, true)
	a.Store(RDI, scr(sRC), R8)
	a.Jmp(slot)
	a.Bind(cached)
	a.Load(R9, RDI, scr(sBase))
	a.Load(R9, R9, offCCInit)
	a.LeaIdx(R9, R9, RAX, 2, ic("slots"))
	a.LoadU16(RSI, R9, 0)
	a.Bind(slot)
	// RSI = slot index, RAX = store index i, RDX = plan.ptr.
	a.Load(R8, RDI, scr(sRC))
	a.Bt(R8, RAX)
	a.Jcc(CondB, zero)
	a.LeaIdx(RCX, RDX, RAX, 4, 0)
	a.LoadU32(R9, RCX, 0)
	g.initArg()
	a.Jmp(have)
	a.Bind(zero)
	a.Op(Xor, R9, R9, false) // +0.0
	a.Bind(have)
	// Store 8-byte Value R9 at obj.Vals[idx], then run StickyImmix propBarrier.
	a.MovRR32(R8, RSI)
	a.Load(RSI, RDI, scr(sKa))
	a.LoadU32(RCX, RSI, offObjVals)
	a.Load(RAX, RDI, ncCageBase)
	a.LeaIdx(RCX, RAX, RCX, 8, 0)
	a.StoreIdx(RCX, R8, 8, 0, R9)
	g.propBarrier(RSI, R8, R9, RCX, nextStore)
	a.Bind(nextStore)
	a.IncMem(RDI, scr(sTop))
	a.Jmp(loop2)

	// The layout the stores leave: the count of values past them, then the
	// layout's recordID in obj.Aux32.
	a.Bind(ok)
	a.Load(RSI, RDI, scr(sKa))
	a.Load(RCX, RDI, scr(sV1))
	a.LoadU32(R8, RCX, offShapeRecordID)
	a.CmpMem(R8, RSI, offHdrAux32, false)
	a.Jcc(CondE, made)
	a.LoadU32(RDX, RCX, offShapeN)
	a.LoadU8(RAX, RSI, offObjValn)
	a.OpImm(Cmp, RAX, 255, false)
	a.Jcc(CondE, okOOL)
	a.Store8(RSI, offObjValn, RDX)
	a.Jmp(okSetShape)
	a.Bind(okOOL)
	a.LoadU32(RAX, RSI, offObjVals)
	a.Load(R9, RDI, ncCageBase)
	a.LeaIdx(RAX, R9, RAX, 8, -heapValueArrayHdrSize)
	a.Store32(RAX, offVAInitLen, RDX)
	a.Bind(okSetShape)
	a.Store32(RSI, offHdrAux32, R8)
	g.layoutBarrier(RSI, RSI, made)
	a.Bind(made)
	a.Load(R8, RDI, scr(sRC))
	a.MovImm(R9, 62)
	a.Bt(R8, R9)
	a.Jcc(CondAE, done)
	g.initFill(done)
	a.Bind(done)
	a.MovImm(RAX, 1)
	a.JmpMem(RDI, scr(sKind))
	a.Bind(miss)
	a.Op(Xor, RAX, RAX, false)
	a.JmpMem(RDI, scr(sKind))
	a.Bind(short)
	g.initShortStores(ok, general)
}

// initShortStores makes a cached plan's at most four stores without
// defaults directly when the object is inline (Valn != 255), already
// logged (FlagLogged != 0, true for all fresh young objects), and all
// needed arguments are present; otherwise falls back to general, which
// runs propBarrier on every store and handles missing arguments.
func (g *nativeGen) initShortStores(done, slow Label) {
	a := g.a
	// R9 = *initCache, RSI = objPtr.
	a.LoadU8(RAX, RSI, offObjValn)
	a.OpImm(Cmp, RAX, 255, false)
	a.Jcc(CondE, slow)
	a.TestMem8(RSI, offHdrFlags, heapFlagLogged)
	a.Jcc(CondE, slow)
	a.LoadU8(R8, R9, off("initCache.need"))
	a.CmpMem(R8, RDI, scr(sEnd), true)
	a.Jcc(CondA, slow)
	a.MovRR(RDX, R9)
	a.LoadU32(R8, RSI, offObjVals)
	a.Load(RSI, RDI, ncCageBase)
	a.LeaIdx(RSI, RSI, R8, 8, 0) // valsBase in RSI
	a.Load(RCX, RDI, scr(sI))    // argsBase in RCX
	for i := 0; i < 4; i++ {
		if i != 0 {
			a.Load(R9, RDI, scr(sSaved))
			a.OpImm(Cmp, R9, int32(i), true)
			a.Jcc(CondBE, done)
		}
		a.LoadU8(RAX, RDX, off("initCache.args")+int32(i))
		a.LoadU16(R8, RDX, off("initCache.slots")+int32(i*2))
		a.LoadIdx(R9, RCX, RAX, 8, 0)
		a.StoreIdx(RSI, R8, 8, 0, R9)
	}
	a.Jmp(done)
}

// initZero decides the parameter of the store at index RAX of the plan at
// RDX where the plan makes it 0 when falsy, marking the store at sRC, and
// goes on at next; at miss where the body decides. RCX, R8 and R9 are its
// scratch.
func (g *nativeGen) initZero(next, miss Label) {
	a := g.a
	a.LeaIdx(RCX, RDX, RAX, 4, 0)
	a.LoadU32(R9, RCX, 0)
	a.TestMem8(RCX, 0, 1)
	a.Jcc(CondE, next)
	g.initArg()
	g.initFalsy(next, miss)
	a.MovRR(RCX, RAX)
	a.MovImm(R9, 1)
	a.ShiftCL(Shl, R9, true)
	a.Load(R8, RDI, scr(sRC))
	a.Op(Or, R8, R9, true)
	a.Store(RDI, scr(sRC), R8)
}

// initRecord, with the slot of the store at index RAX in RSI, records it
// as the cache's where the stores refill it, and goes on at slot; at
// nofit where it is past 16 bits. R8 and R9 are its scratch.
func (g *nativeGen) initRecord(slot, nofit Label) {
	a := g.a
	a.Load(R8, RDI, scr(sRC))
	a.MovImm(R9, 62)
	a.Bt(R8, R9)
	a.Jcc(CondAE, slot)
	a.OpImm(Cmp, RSI, 0xFFFF, true)
	a.Jcc(CondA, nofit)
	a.Load(R9, RDI, scr(sBase))
	a.Load(R9, R9, ccRel(off("closureCode.ctorInit")))
	a.LeaIdx(R9, R9, RAX, 2, off("initCache.slots"))
	a.Store16(R9, 0, RSI)
	a.Jmp(slot)
}

// initFill ends the cache's refill, the stores made and their slots
// recorded: where every addition's cache checked the chain alike, the
// chain they checked, the layout the stores leave (to), the count of
// fills, and the layout they went from last, which the first store's
// cache names; each Go pointer through ptrStore, p1/p2 as 32-bit Object
// Refs. Anything else leaves the cache empty. It goes on at done.
func (g *nativeGen) initFill(done Label) {
	a := g.a
	L := a.NewLabel
	loop, next, first, put, own := L(), L(), L(), L(), L()
	pc := func(f string) int32 { return off("propCache." + f) }
	ic := func(f string) int32 { return off("initCache." + f) }
	offCCInit := ccRel(off("closureCode.ctorInit"))
	chainRefs := []string{"p1", "p2"}
	chainPtrs := []string{"s1", "s2", "cell"}
	// sV1 the first addition's cache, sTop the store.
	a.StoreImm(RDI, scr(sV1), 0)
	a.StoreImm(RDI, scr(sTop), 0)
	a.Bind(loop)
	a.Load(RAX, RDI, scr(sTop))
	a.CmpMem(RAX, RDI, scr(sSaved), true)
	a.Jcc(CondAE, put)
	a.Load(RDX, RDI, scr(sNF))
	g.initSite()
	a.CmpMemImm8(RCX, pc("next"), 0)
	a.Jcc(CondE, next)
	a.Load(R8, RDI, scr(sV1))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, first)
	for _, f := range chainRefs {
		a.LoadU32(R9, RCX, pc(f))
		a.CmpMem(R9, R8, pc(f), false)
		a.Jcc(CondNE, done)
	}
	for _, f := range chainPtrs {
		a.Load(R9, RCX, pc(f))
		a.CmpMem(R9, R8, pc(f), true)
		a.Jcc(CondNE, done)
	}
	a.Jmp(next)
	a.Bind(first)
	a.Store(RDI, scr(sV1), RCX)
	a.Bind(next)
	a.IncMem(RDI, scr(sTop))
	a.Jmp(loop)
	a.Bind(put)
	// The layout they went from, at sTop: the first store's cache's,
	// own or added to.
	a.Op(Xor, RAX, RAX, false)
	a.Load(RDX, RDI, scr(sNF))
	g.initSite()
	a.Load(R8, RCX, pc("ownShape"))
	a.CmpMemImm8(RCX, pc("next"), 0)
	a.Jcc(CondE, own)
	a.Load(R8, RCX, pc("shape"))
	a.Bind(own)
	a.Store(RDI, scr(sTop), R8)
	cache := func() {
		a.Load(R9, RDI, scr(sBase))
		a.Load(R9, R9, offCCInit)
	}
	// cache.to = rt.shapeTable[obj.Aux32] (via ptrStore).
	a.Load(RSI, RDI, scr(sKa))
	g.loadShape(RCX, RSI, R8, done)
	cache()
	a.Lea(RAX, R9, ic("to"))
	g.ptrStore()
	// Copy 32-bit Object Refs p1, p2 directly.
	cache()
	a.Load(R8, RDI, scr(sV1))
	for _, f := range chainRefs {
		skip := L()
		a.Op(Xor, RCX, RCX, false)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, skip)
		a.LoadU32(RCX, R8, pc(f))
		a.Bind(skip)
		a.Store32(R9, ic(f), RCX)
	}
	// Copy Go pointers s1, s2, cell via ptrStore.
	for _, f := range chainPtrs {
		skip := L()
		cache()
		a.Lea(RAX, R9, ic(f))
		a.Op(Xor, RCX, RCX, false)
		a.Load(R8, RDI, scr(sV1))
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, skip)
		a.Load(RCX, R8, pc(f))
		a.Bind(skip)
		g.ptrStore()
	}
	cache()
	a.LoadU8(RAX, R9, ic("fills"))
	a.OpImm(Add, RAX, 1, false)
	a.Store8(R9, ic("fills"), RAX)
	a.Lea(RAX, R9, ic("from"))
	a.Load(RCX, RDI, scr(sTop))
	g.ptrStore()
}

// initSite puts in RCX the cache of the store at index RAX of the plan at
// RDX, of the closureCode at sBase. R8 is its scratch.
func (g *nativeGen) initSite() {
	a := g.a
	a.LeaIdx(RCX, RDX, RAX, 4, 0)
	a.LoadU32(RCX, RCX, 0)
	a.ShiftImm(Shr, RCX, 16, false)
	a.MovImm(R8, uint64(sizePropCache))
	a.Imul(RCX, R8)
	a.Load(R8, RDI, scr(sBase))
	a.AddMem(RCX, R8, offCCIC)
}

// initAdds checks the addition the cache at RCX makes to the object at
// RSI of the shape at sV1 (in R8), as addTransition checks it, its count
// of values at sTop; and makes the transition's shape and the count past
// it the stores' so far. Anything else goes to miss. Preserves RAX, RDX,
// RSI; R8, R9 and RCX are its scratch.
func (g *nativeGen) initAdds(miss Label) {
	a := g.a
	p1ok, p2ok, idxok := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpMem(R8, RCX, offPCShape, true)
	a.Jcc(CondNE, miss)
	a.Load(R8, RCX, offPCNext)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, miss)
	a.CmpMem(R8, RDI, ncSetterNx, true)
	a.Jcc(CondE, miss)
	a.LoadU32(R9, R8, offShapeRecordID)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, miss)
	a.Store(RDI, scr(sV1), R8)
	a.LoadU16(R9, RSI, offHdrAux16)
	a.OpImm(And, R9, int32(objExtensible), false)
	a.Jcc(CondE, miss)
	a.LoadU32(R9, RCX, offPCP1)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, p1ok)
	g.refToPtr(R9, R9, R8)
	// An entry whose chain a cell answers for has no layout here (s1 nil).
	byCell := a.NewLabel()
	a.Load(R8, RCX, offPCS1)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, byCell)
	a.LoadU32(R8, R8, offShapeRecordID)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, byCell)
	a.CmpMem(R8, R9, offHdrAux32, false)
	a.Jcc(CondE, p1ok)
	a.Bind(byCell)
	a.Load(R9, RCX, offPCCell)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, miss)
	a.LoadU8(R9, R9, offCellValid)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, miss)
	a.Bind(p1ok)
	a.LoadU32(R9, RCX, offPCP2)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, p2ok)
	g.refToPtr(R9, R9, R8)
	a.Load(R8, RCX, offPCS2)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, miss)
	a.LoadU32(R8, R8, offShapeRecordID)
	a.CmpMem(R8, R9, offHdrAux32, false)
	a.Jcc(CondNE, miss)
	a.Bind(p2ok)
	g.initValCap(RCX, RSI, R9, miss)
	a.Load(R9, RDI, scr(sTop))
	a.Op(Cmp, R9, RCX, true)
	a.Jcc(CondAE, miss)
	a.Load(R8, RDI, scr(sV1))
	a.CmpMemImm8(R8, offShapeIndex, 0)
	a.Jcc(CondNE, idxok)
	a.OpImm(Cmp, R9, linearScanLimit, true)
	a.Jcc(CondAE, miss)
	a.Bind(idxok)
	a.IncMem(RDI, scr(sTop))
}

// initArg puts in R9 the 8-byte Value of the argument the plan's word in
// R9 stores: its parameter's, of the sEnd at sI, or undefined past them.
// RCX is its scratch.
func (g *nativeGen) initArg() {
	a := g.a
	undef, done := a.NewLabel(), a.NewLabel()
	a.ShiftImm(Shr, R9, 1, false)
	a.OpImm(And, R9, 0x7FFF, false)
	a.CmpMem(R9, RDI, scr(sEnd), true)
	a.Jcc(CondAE, undef)
	a.Load(RCX, RDI, scr(sI))
	a.LoadIdx(R9, RCX, R9, 8, 0)
	a.Jmp(done)
	a.Bind(undef)
	a.Load(R9, RDI, ncUndef)
	a.Bind(done)
}

// initFalsy goes on past it where the 8-byte Value in R9 is falsy, to
// truthy where it is not, and to miss where it is a string, a symbol, a
// BigInt or document.all's stand-in, whose body decides. RCX and R8 are
// its scratch; RAX, RDX and RSI are preserved.
func (g *nativeGen) initFalsy(truthy, miss Label) {
	a := g.a
	notNum, falsy := a.NewLabel(), a.NewLabel()
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, notNum)
	// 0, -0 and NaN: equal to 0, or unordered (UcomiSD sets ZF=1 on NaN).
	a.MovQToX(0, R9)
	a.SSEOp(XorPD, 1, 1)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondE, falsy)
	a.Jmp(truthy)
	a.Bind(notNum)
	for _, w := range []int32{ncUndef, ncNull, ncFalse} {
		a.CmpMem(R9, RDI, w, true)
		a.Jcc(CondE, falsy)
	}
	a.CmpMem(R9, RDI, ncTrue, true)
	a.Jcc(CondE, truthy)
	a.Load(RCX, RDI, ncObjBits)
	a.Op(Xor, RCX, R9, true)
	a.MovRR32(R8, RCX)
	a.Op(Cmp, RCX, R8, true)
	a.Jcc(CondNE, miss)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, miss)
	g.refToPtr(R8, R8, RCX)
	a.LoadU16(RCX, R8, offHdrAux16)
	a.OpImm(And, RCX, int32(objHTMLDDA), false)
	a.Jcc(CondNE, miss)
	a.Jmp(truthy)
	a.Bind(falsy)
}

// newInit is new_w's way to the native initializer, at hook where
// nativeNew reported 2 or more: 2, done, a body leafCall answered; 3, the
// constructor's plan tried, or its forwarder's method's, and done where
// it made its stores, R[B] the object, or the constructor entered at
// resume where it made none.
func (g *nativeGen) newInit(hook, resume, done Label) {
	a := g.a
	fwd, back := a.NewLabel(), a.NewLabel()
	a.Bind(hook)
	a.Jcc(CondE, done)
	a.Load(RAX, RBX, 0)
	g.newSite()
	a.Load(R8, RCX, offERC)
	a.LoadU32(R9, R8, off("regCode.fwdKind"))
	a.Op(Test, R9, R9, false)
	a.Jcc(CondNE, fwd)
	// The constructor's own plan: the object at win[1] (offset 8), the
	// arguments the window's (offset 16).
	a.Load(R9, RSI, 8)
	a.MovRR32(R9, R9)
	g.refToPtr(R9, R9, RDX)
	a.Store(RDI, scr(sKa), R9)
	a.Load(R9, RCX, offECl)
	a.Load(R9, R9, offClCode)
	a.AddMem(R9, RDI, ncCCBase)
	a.Store(RDI, scr(sV1), R9)
	g.initWindowArgs()
	a.LeaLabel(R9, back)
	a.Store(RDI, scr(sKind), R9)
	a.Jmp(g.initEntry())
	a.Bind(back)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, resume)
	a.Load(RAX, RBX, 0)
	g.decA(RDX)
	a.LoadIdx(R9, R12, RDX, 1, 8)
	g.decB(RDX)
	a.StoreIdx(R12, RDX, 1, 0, R9)
	g.next()
	a.Bind(fwd)
	g.forwardInit(back, resume)
}

// initWindowArgs makes the arguments of the instruction in RAX, whose
// window is at RSI, the native initializer's: sI (&win[2]) and sEnd.
func (g *nativeGen) initWindowArgs() {
	a := g.a
	a.Lea(R9, RSI, 16)
	a.Store(RDI, scr(sI), R9)
	a.MovRR(R9, RAX)
	a.ShiftImm(Shr, R9, 8, true)
	a.MovZX8(R9, R9)
	a.Store(RDI, scr(sEnd), R9)
}

// forwardInit is a construction through a forwarder, the entry at RCX,
// its window at RSI and its code at R8: this.k read as the forwarder's
// body reads it, at its site, or in its table (vm's fwdSite) where the
// site has given up, a plain data property holding a function of a
// closure, not bound, whose code has a plan; its apply's or call's read,
// the realm's built-in; then the plan made on the object R[A+1], given
// the forwarder's arguments as apply hands them on, or as call does,
// laid at the context's fwdArgs; back at back. A method whose plan is a
// class constructor's (initNew), anything else, enters the forwarder at
// resume.
func (g *nativeGen) forwardInit(back, resume Label) {
	a := g.a
	have, isCall, cmpFn, callArgs, argLoop, konst, undef, put, run := a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	propCache := uint64(sizePropCache)
	ncFwdArgs := off("nativeCtx.fwdArgs")
	saved := g.exit
	g.exit = resume
	a.Load(R9, RSI, 8)
	a.MovRR32(R9, R9)
	g.refToPtr(R9, R9, RDX)
	a.Store(RDI, scr(sKa), R9)
	a.LoadU32(R9, R8, off("regCode.fwdKind"))
	a.Store(RDI, scr(sRC), R9)
	a.LoadU32(R9, R8, off("regCode.fwdSites"))
	a.Store(RDI, scr(sTop), R9)
	a.Store(RDI, scr(sNF), R8)
	a.Load(R9, RCX, offECl)
	a.Load(R9, R9, offClCode)
	a.AddMem(R9, RDI, ncCCBase)
	a.Store(RDI, scr(sBase), R9)
	// The method's cache: the site's, or the table's entry of the
	// object's shape.
	a.Load(RCX, R9, offCCIC)
	a.Load(RDX, RDI, scr(sTop))
	a.OpImm(And, RDX, 0xFFFF, false)
	a.MovImm(R8, propCache)
	a.Imul(RDX, R8)
	a.Op(Add, RCX, RDX, true)
	a.LoadU8(RDX, RCX, offPCFills)
	a.OpImm(Cmp, RDX, maxCacheFills, false)
	a.Jcc(CondB, have)
	a.Load(RCX, R9, ccRel(off("closureCode.fwd")))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, resume)
	// The table's entry of the object's shape, which the shape's number
	// picks, out of line (final), past the handlers whose places the
	// number's load and the test of no shape would have moved: an object
	// with no shape yet is Go's, which gives it one.
	table := a.NewLabel()
	a.Jmp(table)
	g.final = append(g.final, func() {
		a.Bind(table)
		a.Load(RSI, RDI, scr(sKa))
		g.loadShape(RDX, RSI, R9, resume)
		a.LoadU32(RDX, RDX, offShapeNum)
		a.OpImm(And, RDX, fwdWays-1, false)
		a.Imul(RDX, R8)
		a.Op(Add, RCX, RDX, true)
		a.Jmp(have)
	})
	a.Bind(have)
	a.Load(RSI, RDI, scr(sKa))
	g.readSlot(RSI)
	// Method Value in R9; validate non-bound closure function with a non-class initPlan.
	a.Load(R9, RCX, 0)
	g.valToFuncData(RDX, R9, R8, resume)
	a.LoadU8(R8, RDX, offFDBound)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, resume)
	a.Load(RDX, RDX, offFDClosure)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, resume)
	a.Load(RDX, RDX, offClCode)
	a.AddMem(RDX, RDI, ncCCBase)
	a.Store(RDI, scr(sV1), RDX)
	a.Load(R8, RDX, offCCReg)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, resume)
	a.CmpMemImm8(R8, off("regCode.initPlan")+8, 0)
	a.Jcc(CondE, resume)
	// Not a class's constructor's, which a call of it throws for.
	a.LoadU32(RCX, R8, off("regCode.initNew"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, resume)
	// Method object pointer in RSI for reading its apply or call.
	a.MovRR32(RSI, R9)
	g.refToPtr(RSI, RSI, R8)
	// Its apply or call, the realm's.
	a.Load(R9, RDI, scr(sBase))
	a.Load(RCX, R9, offCCIC)
	a.Load(RDX, RDI, scr(sTop))
	a.ShiftImm(Shr, RDX, 16, false)
	a.MovImm(R8, propCache)
	a.Imul(RDX, R8)
	a.Op(Add, RCX, RDX, true)
	g.readSlot(RSI)
	a.Load(R9, RCX, 0)
	g.checkTagRef(R8, R9, RCX, ncObjBits, resume)
	a.Load(RDX, RDI, ncRT)
	a.Load(RDX, RDX, offRtRealm)
	a.CmpMemImm8(RDI, scr(sRC), int8(fwdCall))
	a.Jcc(CondE, isCall)
	a.AddMem(RDX, RDI, ncApplyAt)
	a.Jmp(cmpFn)
	a.Bind(isCall)
	a.AddMem(RDX, RDI, ncCallFn)
	a.Bind(cmpFn)
	a.CmpMem(R8, RDX, 0, false)
	a.Jcc(CondNE, resume)
	g.exit = saved
	// The arguments: apply's, the window's; call's, laid at fwdArgs.
	a.Load(RAX, RBX, 0)
	g.decA(RDX)
	a.LeaIdx(RSI, R12, RDX, 1, 0)
	a.CmpMemImm8(RDI, scr(sRC), int8(fwdCall))
	a.Jcc(CondE, callArgs)
	g.initWindowArgs()
	a.Jmp(run)
	a.Bind(callArgs)
	// RDX the next argument's plan, RCX its index, R8 the forwarder's
	// argument count.
	a.Load(R8, RDI, scr(sNF))
	a.Load(RDX, R8, off("regCode.fwdArgs"))
	a.Load(RCX, R8, off("regCode.fwdArgs")+8)
	a.Store(RDI, scr(sEnd), RCX)
	a.MovRR(R8, RAX)
	a.ShiftImm(Shr, R8, 8, true)
	a.MovZX8(R8, R8)
	a.Op(Xor, RCX, RCX, false)
	a.Bind(argLoop)
	a.CmpMem(RCX, RDI, scr(sEnd), true)
	a.Jcc(CondAE, run)
	a.Load(RAX, RDX, off("fwdArg.param"))
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondS, konst)
	a.Op(Cmp, RAX, R8, true)
	a.Jcc(CondAE, undef)
	a.LoadIdx(R9, RSI, RAX, 8, 16)
	a.Jmp(put)
	a.Bind(konst)
	a.Load(R9, RDX, off("fwdArg.k"))
	a.Jmp(put)
	a.Bind(undef)
	a.Load(R9, RDI, ncUndef)
	a.Bind(put)
	a.StoreIdx(RDI, RCX, 8, ncFwdArgs, R9)
	a.OpImm(Add, RCX, 1, true)
	a.OpImm(Add, RDX, size("fwdArg"), true)
	a.Jmp(argLoop)
	a.Bind(run)
	a.CmpMemImm8(RDI, scr(sRC), int8(fwdCall))
	isApply := a.NewLabel()
	a.Jcc(CondNE, isApply)
	a.Lea(R9, RDI, ncFwdArgs)
	a.Store(RDI, scr(sI), R9)
	a.Bind(isApply)
	a.LeaLabel(R9, back)
	a.Store(RDI, scr(sKind), R9)
	a.Jmp(g.initEntry())
}

// applyInit is apply_args's way to the native initializer, at hook where
// nativeApply reported other than 1: 0, Go's; 3, its target's plan tried
// on the this of the window nativeApply made, and done where it made its
// stores, R[A] undefined, or the target entered at resume where it made
// none.
func (g *nativeGen) applyInit(hook, resume Label) {
	a := g.a
	back := a.NewLabel()
	a.Bind(hook)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, g.exit)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.Load(R9, RSI, 8)
	a.MovRR32(R9, R9)
	g.refToPtr(R9, R9, RDX)
	a.Store(RDI, scr(sKa), R9)
	a.Load(R9, RCX, offECl)
	a.Load(R9, R9, offClCode)
	a.AddMem(R9, RDI, ncCCBase)
	a.Store(RDI, scr(sV1), R9)
	a.Lea(R9, RSI, 16)
	a.Store(RDI, scr(sI), R9)
	a.Load(R9, RDI, scr(sArgc))
	a.Store(RDI, scr(sEnd), R9)
	a.LeaLabel(R9, back)
	a.Store(RDI, scr(sKind), R9)
	a.Jmp(g.initEntry())
	a.Bind(back)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, resume)
	a.Load(RAX, RBX, 0)
	a.Load(R9, RDI, ncUndef)
	g.storeRegA(R9)
}
