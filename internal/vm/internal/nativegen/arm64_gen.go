package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// A for-of's step over a generator of register code, and its yield, as
// amd64's (amd64_gen.go) in arm64's instructions.

// genPtr stores the pointer word load puts in rC at the field off of the
// object whose address is scratch word base, where it differs (ptrTo).
func (g *armGen) genPtr(base int, off int32, load func()) {
	a := g.a
	load()
	a.Load(rW, rCtx, scr(base))
	a.AddImm(rW, rW, int64(off), true)
	g.ptrTo()
}

// genNil clears the pointer word at off of the object at scratch word
// base, and the words after it, n in all.
func (g *armGen) genNil(base int, off int32, n int) {
	a := g.a
	g.genPtr(base, off, func() { a.MovImm(rC, 0) })
	if n > 1 {
		a.Load(rS, rCtx, scr(base))
		for i := 1; i < n; i++ {
			a.Store(rS, off+int32(8*i), ZR)
		}
	}
}

// genCopy moves the window between the stack and the generator's saved
// values, sEnd registers in all. With the collector idle keep the two
// addresses and the count in registers. While marking, ptrTo may lose
// every scratch register, so keep the index in the context.
func (g *armGen) genCopy(dst, src int) {
	a := g.a
	copying, marking, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.wbTest(marking)
	a.Load(rD, rCtx, scr(sEnd))
	a.Cbz(rD, done, true)
	a.Load(rC, rCtx, scr(src))
	a.Load(rW, rCtx, scr(dst))
	a.Bind(copying)
	a.LoadQ(0, rC, 0)
	a.StoreQ(rW, 0, 0)
	a.AddImm(rC, rC, 16, true)
	a.AddImm(rW, rW, 16, true)
	a.AddImm(rD, rD, -1, true)
	a.Cbnz(rD, copying, true)
	g.outOfLine(func() {
		a.Bind(marking)
		loop := a.NewLabel()
		a.Store(rCtx, scr(sI), ZR)
		a.Bind(loop)
		a.Load(rC, rCtx, scr(sI))
		g.cmpMem(rC, rCtx, scr(sEnd))
		a.BCond(GE, done)
		a.ShiftImm(Lsl, rC, rC, 4, true)
		a.Load(rD, rCtx, scr(src))
		a.Op(Add, rD, rD, rC, true)
		a.Load(rW, rCtx, scr(dst))
		a.Op(Add, rW, rW, rC, true)
		a.Load(r8, rD, 0)
		a.Store(rW, 0, r8)
		a.Load(rC, rD, 8)
		a.AddImm(rW, rW, 8, true)
		g.ptrTo()
		a.Load(rC, rCtx, scr(sI))
		a.AddImm(rC, rC, 1, true)
		a.Store(rCtx, scr(sI), rC)
		a.B(loop)
	})
	a.Bind(done)
}

// genStep is iter_next's step of a generator's cursor, the cursor in rS,
// the instruction in rW; anything it does not answer exits before
// anything is written.
func (g *armGen) genStep(mapStep Label) {
	a := g.a
	realmOK := a.NewLabel()
	a.Ubfx(rD, rW, 16, 16)
	a.ShiftImm(Lsl, rD, rD, 4, true)
	a.Store(rCtx, scr(sV1), rD)
	// Not a for-in's (forInStep), and stepped by the realm's next.
	forIn := a.NewLabel()
	a.LoadU8(rC, rS, offItForIn)
	a.Cbnz(rC, forIn, false)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, rtRel(0))
	a.Load(rD, rD, offRealmNext)
	a.Cbz(rD, mapStep, true)
	g.cmpMem(rD, rS, offItNext+8)
	a.BCond(NE, mapStep)
	a.LoadU16(rC, rD, offObjFlags)
	a.TstImm(rC, uint64(objHasData), false)
	a.BCond(EQ, g.exit)
	a.Load(rC, rD, sizeObj+offExtData)
	g.cmpMem(rC, rCtx, ncFuncT)
	a.BCond(NE, g.exit)
	a.Store(rCtx, scr(sV0), rD)
	// A generator of register code suspended at a yield, with nothing
	// kept but its window.
	a.Load(r9, rS, offItIter)
	g.cmpMem(r9, rCtx, ncObjBits)
	a.BCond(NE, g.exit)
	a.Load(r8, rS, offItIter+8)
	a.Bind(g.genObj)
	a.LoadU8(rC, r8, offObjClass)
	a.CmpImm(rC, int64(ClassGenerator), false)
	a.BCond(NE, g.exit)
	a.AddImm(r8, r8, int64(offGen), true)
	a.LoadU8(rC, r8, offGReg)
	a.Cbz(rC, g.exit, false)
	a.LoadU8(rC, r8, offGState)
	a.CmpImm(rC, int64(genSuspendedYield), false)
	a.BCond(HI, g.exit)
	a.LoadU8(rC, r8, offGAwaitJob)
	a.Cbnz(rC, g.exit, false)
	a.Load(rC, r8, offGSaved)
	a.Cbnz(rC, g.exit, true)
	a.Load(rC, r8, offGRare)
	a.Cbnz(rC, g.exit, true)
	a.LoadU32(rC, r8, offGNargs)
	a.Cbnz(rC, g.exit, false)
	a.Store(rCtx, scr(sE), r8)
	// Of this realm, or of none.
	a.Load(r9, r8, offGCl)
	a.Load(rC, r9, offClRealm)
	a.Cbz(rC, realmOK, true)
	a.Load(rD, rCtx, ncRT)
	g.cmpMem(rC, rD, rtRel(0))
	a.BCond(NE, g.exit)
	a.Bind(realmOK)
	// Its register code, which keeps no arguments.
	a.Load(rD, r9, offClCode)
	g.addMem(rD, rCtx, ncCCBase)
	a.Load(rC, rD, offCCReg)
	a.Cbz(rC, g.exit, true)
	a.LoadU8(rD, rC, offRCArgs)
	a.Cbnz(rD, g.exit, false)
	a.Store(rCtx, scr(sRC), rC)
	// Its pc: past a yield, at the jump past the yield's return path;
	// or past end_params, its body's first step, which sends nothing.
	first, pcOK := a.NewLabel(), a.NewLabel()
	a.LoadU32(rD, r8, offGPC)
	a.Cbz(rD, g.exit, false)
	a.Load(rS, rC, offRCCode)
	a.AddLsl(rS, rS, rD, 3)
	a.Load(r9, rS, -8)
	a.Ubfx(r8, r9, 0, 8)
	a.CmpImm(r8, int64(bytecode.REndParams), false)
	a.BCond(EQ, first)
	a.CmpImm(r8, int64(bytecode.RYield), false)
	a.BCond(NE, g.exit)
	// The yield's register, less genFrom, in vals.
	a.Ubfx(r9, r9, 16, 16)
	a.LoadS32(r8, rC, offRCGenFrom)
	a.Store(rCtx, scr(sEnt), r8)
	a.Op(Sub, r9, r9, r8, true)
	a.Store(rCtx, scr(sKa), r9)
	a.Load(r9, rS, 0)
	a.Ubfx(r8, r9, 0, 8)
	a.CmpImm(r8, int64(bytecode.RJmp), false)
	a.BCond(NE, g.exit)
	a.ShiftImm(Asr, r9, r9, 32, true)
	a.Op(Add, r9, r9, rD, true)
	a.AddImm(r9, r9, 1, true)
	a.Store(rCtx, scr(sKind), r9)
	a.B(pcOK)
	a.Bind(first)
	a.Store(rCtx, scr(sKind), rD)
	a.MovImm(r8, ^uint64(0))
	a.Store(rCtx, scr(sKa), r8)
	a.LoadS32(r8, rC, offRCGenFrom)
	a.Store(rCtx, scr(sEnt), r8)
	a.Bind(pcOK)
	// The window at the stack's top, past its frame record's two
	// registers, with room.
	a.Load(r9, rCtx, ncRT)
	a.Load(rD, r9, offRtStackTop)
	a.AddImm(rD, rD, int64(-recRet/16), true)
	a.Store(rCtx, scr(sBase), rD)
	a.LoadS32(r8, rC, offRCNumRegs)
	a.Op(Add, r8, r8, rD, true)
	g.cmpMem(r8, r9, offRtStack+8)
	a.BCond(HI, g.exit)
	// The depth for next's frame and the generator's, the interrupt
	// budget, both frame records in the block at hand.
	a.Load(rD, r9, offRtFrameDepth)
	a.AddImm(rC, rD, 1, true)
	g.cmpMem(rC, r9, offRtMaxFrames)
	a.BCond(GE, g.exit)
	g.cmpMemImm(r9, offRtInterrupt, 1)
	a.BCond(LE, g.exit)
	a.Load(r8, r9, offRtFrameBase)
	a.Op(Subs, rD, rD, r8, true)
	a.BCond(MI, g.exit)
	a.AddImm(rC, rD, 1, true)
	g.cmpMem(rC, r9, offRtCur+8)
	a.BCond(HS, g.exit)
	a.MovImm(r8, uint64(sizeFrame))
	a.Mul(rC, rC, r8)
	g.addMem(rC, r9, offRtCur)
	a.Store(rCtx, scr(sNF), rC)

	// Nothing is written before here.
	//
	// The interrupt budget, the depth, the stack top.
	g.incMem(r9, offRtInterrupt, -1)
	a.Load(rC, r9, offRtFrameDepth)
	a.AddImm(rC, rC, 2, true)
	a.Store(r9, offRtFrameDepth, rC)
	high, top := a.NewLabel(), a.NewLabel()
	g.cmpMem(rC, r9, offRtFrameHigh)
	a.BCond(LE, high)
	a.Store(r9, offRtFrameHigh, rC)
	a.Bind(high)
	a.Load(r8, rCtx, scr(sRC))
	a.LoadS32(rC, r8, offRCNumRegs)
	g.addMem(rC, rCtx, scr(sBase))
	a.Store(r9, offRtStackTop, rC)
	g.cmpMem(rC, r9, offRtStackHigh)
	a.BCond(LE, top)
	a.Store(r9, offRtStackHigh, rC)
	a.Bind(top)
	// The generator executing, undefined sent to its yield's register.
	a.Load(r8, rCtx, scr(sE))
	a.MovImm(rC, uint64(genExecuting))
	a.Store8(r8, offGState, rC)
	sent := a.NewLabel()
	a.Load(rC, rCtx, scr(sKa))
	a.CmpImm(rC, 0, true)
	a.BCond(MI, sent)
	a.ShiftImm(Lsl, rC, rC, 4, true)
	g.addMem(rC, r8, offGVals)
	a.Load(rD, rCtx, ncUndef)
	a.Store(rC, 0, rD)
	a.AddImm(rW, rC, 8, true)
	a.MovImm(rC, 0)
	g.ptrTo()
	a.Bind(sent)
	// next's frame record, as regGenStep writes it.
	a.Load(rC, rCtx, scr(sNF))
	a.AddImm(rC, rC, -int64(sizeFrame), true)
	a.Store(rCtx, scr(sSaved), rC)
	g.genNil(sSaved, offFCl, 1)
	g.genPtr(sSaved, offFNative+8, func() {
		a.Load(rC, rCtx, scr(sV0))
		a.Load(rC, rC, sizeObj+offExtData+8)
		a.Load(rD, rC, offFDName)
		a.Load(rC, rC, offFDName+8)
		a.Load(rS, rCtx, scr(sSaved))
		a.Store(rS, offFNative, rD)
	})
	g.genPtr(sSaved, offFThis+8, func() {
		a.Load(rS, rCtx, scr(sSaved))
		a.Load(rC, rCtx, ncObjBits)
		a.Store(rS, offFThis, rC)
		a.Load(rC, rCtx, scr(sE))
		a.AddImm(rC, rC, -int64(offGen), true)
	})
	g.genPtr(sSaved, offFNewTgt+8, func() {
		a.Load(rS, rCtx, scr(sSaved))
		a.Load(rC, rCtx, ncUndef)
		a.Store(rS, offFNewTgt, rC)
		a.MovImm(rC, 0)
	})
	g.genPtr(sSaved, offFCallee, func() { a.Load(rC, rCtx, scr(sV0)) })
	g.genNil(sSaved, offFArgs, 3)
	a.Load(rS, rCtx, scr(sSaved))
	a.Store(rS, offFHandlers+8, ZR)
	a.Store(rS, offFOpenUp+8, ZR)
	// The generator's, as regGenRun writes it.
	a.Load(rS, rCtx, scr(sNF))
	a.Load(rC, rCtx, scr(sBase))
	a.Store(rS, offFBase, rC)
	a.Store(rS, offFSavedSP, ZR)
	a.Store32(rS, offFPC, ZR)
	a.Store8(rS, offFParams, ZR)
	a.MovImm(rC, uint64(regFrameGenStep))
	a.Store8(rS, offFRegKind, rC)
	g.genPtr(sNF, offFCl, func() {
		a.Load(rC, rCtx, scr(sE))
		a.Load(rC, rC, offGCl)
	})
	g.genPtr(sNF, offFThis+8, func() {
		a.Load(rD, rCtx, scr(sE))
		a.Load(rS, rCtx, scr(sNF))
		a.Load(rC, rD, offGThis)
		a.Store(rS, offFThis, rC)
		a.Load(rC, rD, offGThis+8)
	})
	g.genPtr(sNF, offFNewTgt+8, func() {
		a.Load(rS, rCtx, scr(sNF))
		a.Load(rC, rCtx, ncUndef)
		a.Store(rS, offFNewTgt, rC)
		a.MovImm(rC, 0)
	})
	g.genPtr(sNF, offFCallee, func() {
		a.Load(rC, rCtx, scr(sE))
		a.Load(rC, rC, offGCallee)
	})
	g.genNil(sNF, offFLocals, 3)
	g.genNil(sNF, offFArgs, 3)
	g.genNil(sNF, offFOpenUp, 3)
	g.genNil(sNF, offFHandlers, 3)
	g.genNil(sNF, offFThisRef, 1)
	g.genNil(sNF, offFEvalVars, 1)
	g.genNil(sNF, offFWith, 3)
	// native's name, whose pointer is its second word.
	g.genNil(sNF, offFNative+8, 1)
	a.Load(rS, rCtx, scr(sNF))
	a.Store(rS, offFNative, ZR)
	// The window: vals to the registers from genFrom; below it, the
	// callee's register and this's.
	a.Load(r9, rCtx, ncRT)
	a.Load(rC, rCtx, scr(sBase))
	a.ShiftImm(Lsl, rC, rC, 4, true)
	g.addMem(rC, r9, offRtStack)
	a.Store(rCtx, scr(sWin), rC)
	a.Load(r8, rCtx, scr(sRC))
	a.LoadS32(rD, r8, offRCNumRegs)
	a.Load(r9, rCtx, scr(sEnt))
	a.Op(Sub, rD, rD, r9, true)
	a.Store(rCtx, scr(sEnd), rD)
	a.AddLsl(rC, rC, r9, 4)
	a.Store(rCtx, scr(sTop), rC)
	a.Load(r8, rCtx, scr(sE))
	a.Load(rC, r8, offGVals)
	a.Store(rCtx, scr(sArgc), rC)
	g.genCopy(sTop, sArgc)
	whole, noCallee := a.NewLabel(), a.NewLabel()
	a.Load(rC, rCtx, scr(sEnt))
	a.Cbz(rC, whole, true)
	g.genPtr(sWin, 8, func() {
		a.Load(rD, rCtx, scr(sE))
		a.Load(rS, rCtx, scr(sWin))
		a.Load(rC, rD, offGCallee)
		a.Load(r8, rCtx, ncObjBits)
		a.Cbnz(rC, noCallee, true)
		a.Load(r8, rCtx, ncUndef)
		a.Bind(noCallee)
		a.Store(rS, 0, r8)
	})
	g.genPtr(sWin, 24, func() {
		a.Load(rD, rCtx, scr(sE))
		a.Load(rS, rCtx, scr(sWin))
		a.Load(rC, rD, offGThis)
		a.Store(rS, 16, rC)
		a.Load(rC, rD, offGThis+8)
	})
	a.Bind(whole)
	// The caller's pc and the frame record, the generator's closure its
	// closure; the step's frames whole.
	g.framedUp()
	g.record(enterGen, scr(sWin))
	// The generator's frame the top; on at the continuation.
	a.Load(rRegs, rCtx, scr(sWin))
	a.Store(rCtx, ncRegs, rRegs)
	a.Load(rC, rCtx, scr(sE))
	a.Load(r8, rC, offGCl)
	a.Store(rCtx, ncCl, r8)
	a.Load(r8, r8, offClCode)
	g.addMem(r8, rCtx, ncCCBase)
	a.Store(rCtx, ncCC, r8)
	a.Load(rIC, r8, offCCIC)
	a.Store(rCtx, ncIC, rIC)
	a.Load(r8, rCtx, scr(sRC))
	a.Store(rCtx, ncRC, r8)
	a.Load(rIP, r8, offRCCode)
	a.Store(rCtx, ncCodeBase, rIP)
	a.Load(rC, rCtx, scr(sNF))
	a.Store(rCtx, ncNF, rC)
	a.Store(rCtx, ncFV, ZR)
	a.Load(rC, rCtx, scr(sKind))
	a.AddLsl(rIP, rIP, rC, 3)
	g.dispatch()
	a.Bind(forIn)
	g.forInStep()
}

// genYield is yield in a generator's frame genStep entered, as amd64's.
func (g *armGen) genYield() {
	a := g.a
	base := a.NewLabel()
	g.cmpMemImm(rCtx, ncDepth, 0)
	a.BCond(EQ, base)
	a.Load(rS, rCtx, ncNF)
	a.LoadU8(rC, rS, offFRegKind)
	a.CmpImm(rC, int64(regFrameGenStep), false)
	a.BCond(NE, g.exit)
	a.Load(rC, rS, offFOpenUp)
	a.Cbnz(rC, g.exit, true)
	a.Load(rC, rS, offFWith+8)
	a.Cbnz(rC, g.exit, true)
	// The value.
	g.regB(r8)
	a.Load(r9, r8, 0)
	a.Store(rCtx, scr(sV0), r9)
	a.Load(r9, r8, 8)
	a.Store(rCtx, scr(sV1), r9)
	// The generator, next's frame's this, its pc and state.
	g.genOfStep(rD)
	a.Store(rCtx, scr(sE), rD)
	a.Load(r9, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, r9, true)
	a.ShiftImm(Lsr, rC, rC, 3, true)
	a.AddImm(rC, rC, 1, false)
	a.Store32(rD, offGPC, rC)
	a.MovImm(rC, uint64(genSuspendedYield))
	a.Store8(rD, offGState, rC)
	a.MovImm(rC, 1)
	a.Store8(rD, offGStarted, rC)
	a.Store8(rD, offGDeleg, ZR)
	// The window from genFrom back to vals.
	a.Load(r8, rCtx, ncRC)
	a.LoadS32(rC, r8, offRCNumRegs)
	a.LoadS32(r9, r8, offRCGenFrom)
	a.Op(Sub, rC, rC, r9, true)
	a.Store(rCtx, scr(sEnd), rC)
	a.AddLsl(r9, rRegs, r9, 4)
	a.Store(rCtx, scr(sWin), r9)
	a.Load(rC, rD, offGVals)
	a.Store(rCtx, scr(sTop), rC)
	g.genCopy(sTop, sWin)
	// The frame no step's; next's and its own popped.
	a.Load(rS, rCtx, ncNF)
	a.Store8(rS, offFRegKind, ZR)
	g.genPop()
	// The caller past its iter_next, the value in its register A (B of a
	// call of next()).
	g.genValue()
	a.AddImm(rIP, rIP, 8, true)
	a.Store(rCtx, ncIP, rIP)
	g.genWrap(false)
	// The base frame's, as amd64's: retDone 2, and nativeRun suspends it.
	a.Bind(base)
	g.regB(r8)
	a.Load(r9, r8, 0)
	a.Store(rCtx, scr(sV0), r9)
	a.Load(r9, r8, 8)
	a.Store(rCtx, scr(sV1), r9)
	g.storeImm(rCtx, ncRetDone, 2)
	a.B(g.exitRet)
}

// genNext is call_method_w of the realm's generator next with no
// argument, as amd64's: rC the cache's entry, rS the window, rW the
// instruction.
func (g *armGen) genNext(miss Label) {
	a := g.a
	a.Ubfx(rD, rW, 0, 8)
	a.CmpImm(rD, int64(bytecode.RCallMW), false)
	a.BCond(NE, miss)
	a.Ubfx(rD, rW, 8, 8)
	a.Cbnz(rD, miss, false)
	a.Load(r9, rC, offECallee)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, rtRel(0))
	g.cmpMem(r9, rD, offRealmNext)
	pop := a.NewLabel()
	a.BCond(NE, pop)
	g.final = append(g.final, func() { a.Bind(pop); g.pop(miss) })
	a.Load(r8, rS, 16)
	g.cmpMem(r8, rCtx, ncObjBits)
	a.BCond(NE, miss)
	a.Load(r8, rS, 24)
	a.Store(rCtx, scr(sV0), r9)
	a.Ubfx(rD, rW, 32, 16)
	a.ShiftImm(Lsl, rD, rD, 4, true)
	a.Store(rCtx, scr(sV1), rD)
	a.B(g.genObj)
}

// genWrap makes the value a step next() entered gave its caller's
// register B next's result, as amd64's; rIP is where the caller goes on,
// written to the context. Then on.
func (g *armGen) genWrap(done bool) {
	a := g.a
	after, on := a.NewLabel(), a.NewLabel()
	a.Load(rW, rIP, -8)
	a.Ubfx(rC, rW, 0, 8)
	a.CmpImm(rC, int64(bytecode.RCallMW), false)
	a.BCond(NE, on)
	// nativeIterRes(regs, w, done, ctx) through callH, as litCall calls
	// nativeLit.
	a.Store(rCtx, ncBudget, rBud)
	a.Adr(r8, after)
	a.Store(rCtx, ncAfter, r8)
	a.MovRR(rC, rW)
	a.MovImm(rD, 0)
	if done {
		a.MovImm(rD, 1)
	}
	a.MovRR(rS, rCtx)
	a.MovRR(rW, rRegs)
	a.Load(rFn, rCtx, ncIterResFn)
	a.Load(rJ, rCtx, ncCallH)
	a.Br(rJ)
	a.Bind(after)
	g.reload()
	a.Bind(on)
	g.dispatch()
}

// genReturn is ret and ret_undef in a generator's frame genStep entered,
// as amd64's.
func (g *armGen) genReturn() {
	a := g.a
	a.Load(rS, rCtx, ncNF)
	a.Load(rC, rS, offFOpenUp)
	a.Cbnz(rC, g.exit, true)
	// The value, which a step next() entered gives its caller.
	haveVal := a.NewLabel()
	a.Load(r8, rCtx, ncUndef)
	a.MovImm(r9, 0)
	a.Ubfx(rC, rW, 0, 8)
	a.CmpImm(rC, int64(bytecode.RRetUndef), false)
	a.BCond(EQ, haveVal)
	g.regA(rD)
	a.Load(r8, rD, 0)
	a.Load(r9, rD, 8)
	a.Bind(haveVal)
	a.Store(rCtx, scr(sV0), r8)
	a.Store(rCtx, scr(sV1), r9)
	a.Store8(rS, offFRegKind, ZR)
	g.genOfStep(rD)
	a.MovImm(rC, uint64(genCompleted))
	a.Store8(rD, offGState, rC)
	g.genPop()
	// The caller at its iter_next: the cursor done, the loop left; at a
	// call of next(), on past it with the value made its result.
	cursor := a.NewLabel()
	a.Load(rW, rIP, 0)
	a.Ubfx(rC, rW, 0, 8)
	a.CmpImm(rC, int64(bytecode.RCallMW), false)
	a.BCond(NE, cursor)
	g.genValue()
	a.AddImm(rIP, rIP, 8, true)
	a.Store(rCtx, ncIP, rIP)
	g.genWrap(true)
	a.Bind(cursor)
	a.Load(rW, rIP, 0)
	g.regB(rS)
	a.Load(rS, rS, 8)
	a.MovImm(rC, 1)
	a.Store8(rS, offItDone, rC)
	g.immSC(rC)
	a.AddLsl(rIP, rIP, rC, 3)
	a.AddImm(rIP, rIP, 8, true)
	g.dispatch()
}

// genOfStep puts in r the generator of the top frame, a step genStep
// entered, as amd64's.
func (g *armGen) genOfStep(r Reg) {
	a := g.a
	a.Load(r, rCtx, ncNF)
	a.Load(r, r, offFThis+8-sizeFrame)
	a.AddImm(r, r, int64(offGen), true)
}

// genPop pops a step genStep entered, as amd64's.
func (g *armGen) genPop() {
	a := g.a
	a.Load(r9, rCtx, ncRT)
	g.incMem(r9, offRtFrameDepth, -2)
	g.popDepth()
	a.MovRR(r8, rRegs)
	a.Load(rIP, r8, recPC)
	a.Load(rRegs, r8, recBase)
	g.callerState(2)
}

// genValue stores a step's value in its caller's register, as amd64's.
func (g *armGen) genValue() {
	a := g.a
	b, have := a.NewLabel(), a.NewLabel()
	a.Load(rW, rIP, 0)
	a.Ubfx(rC, rW, 0, 8)
	a.CmpImm(rC, int64(bytecode.RCallMW), false)
	a.BCond(EQ, b)
	g.regA(rD)
	a.B(have)
	a.Bind(b)
	g.regB(rD)
	a.Bind(have)
	a.Load(rC, rCtx, scr(sV0))
	a.Store(rD, 0, rC)
	a.AddImm(rW, rD, 8, true)
	a.Load(rC, rCtx, scr(sV1))
	g.ptrTo()
}
