package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// A for-of's step over a generator of register code, and its yield, as
// amd64's (amd64_gen.go) in arm64's instructions.

// genEntry is gen_entry of a frame's first run, as amd64's.
func (g *armGen) genEntry() {
	a := g.a
	a.Load(rS, rCtx, ncNF)
	a.Load(rC, rS, off("frame.savedSP"))
	a.CmpImm(rC, 0, true)
	a.BCond(LT, g.exit)
	a.Store(rS, off("frame.savedSP"), ZR)
	g.next()
}

// genPtr stores the Go pointer word load puts in rC at the field fieldOff
// of the Go-heap struct whose address is scratch word base, with Go's write
// barrier.
func (g *armGen) genPtr(base int, fieldOff int32, load func()) {
	a := g.a
	load()
	a.Load(rW, rCtx, scr(base))
	a.AddImm(rW, rW, int64(fieldOff), true)
	g.ptrTo()
}

// genNil clears the Go pointer word at fieldOff of the Go-heap struct at
// scratch word base, and the words after it, n in all.
func (g *armGen) genNil(base int, fieldOff int32, n int) {
	a := g.a
	g.genPtr(base, fieldOff, func() { a.MovImm(rC, 0) })
	if n > 1 {
		a.Load(rS, rCtx, scr(base))
		for i := 1; i < n; i++ {
			a.Store(rS, fieldOff+int32(8*i), ZR)
		}
	}
}

// genCopy moves the window between the ValueStack and the generator's saved
// 8-byte Values, sEnd registers in all. Neither holds Go pointers, so no Go
// write barrier is needed; genYield runs the StickyImmix object barrier on
// g.self after copying back into g.vals.
func (g *armGen) genCopy(dst, src int) {
	a := g.a
	copying, done := a.NewLabel(), a.NewLabel()
	a.Load(rD, rCtx, scr(sEnd))
	a.Cbz(rD, done, true)
	a.Load(rC, rCtx, scr(src))
	a.Load(rW, rCtx, scr(dst))
	a.Bind(copying)
	a.Load(r8, rC, 0)
	a.Store(rW, 0, r8)
	a.AddImm(rC, rC, 8, true)
	a.AddImm(rW, rW, 8, true)
	a.AddImm(rD, rD, -1, true)
	a.Cbnz(rD, copying, true)
	a.Bind(done)
}

// genStep is iter_next's step of a generator's cursor, the *iterState in
// rS, the instruction in rW; anything it does not answer exits before
// anything is written. genObj is the shared entry point jumped to by
// genNext with genObjPtr in r8 and realm.genNextFn Ref in scr(sV0).
func (g *armGen) genStep(mapStep, genObj Label) {
	a := g.a
	realmOK := a.NewLabel()
	// Not a for-in's (forInStep), and stepped by the realm's next.
	forIn := a.NewLabel()
	a.LoadU8(rC, rS, off("iterState.forIn"))
	a.Cbnz(rC, forIn, false)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, offRtRealm)
	a.LoadU32(rD, rD, off("Realm.genNextFn"))
	a.Cbz(rD, mapStep, false)
	a.Op(Orr, rC, rObjBits, rD, true)
	g.cmpMem(rC, rS, off("iterState.next"))
	a.BCond(NE, mapStep)
	a.Store(rCtx, scr(sV0), rD)
	// A generator of register code suspended at a yield, with nothing
	// kept but its window.
	a.Load(r9, rS, off("iterState.iter"))
	g.objectFromVal(r8, rC, r9, g.exit)
	a.Bind(genObj)
	a.LoadU8(rC, r8, offHdrKind)
	a.CmpImm(rC, int64(ClassGenerator), false)
	a.BCond(NE, g.exit)
	g.exoticData(r8, r8, g.exit)
	a.LoadU8(rC, r8, off("generator.reg"))
	a.Cbz(rC, g.exit, false)
	a.LoadU8(rC, r8, off("generator.state"))
	a.CmpImm(rC, int64(genSuspendedYield), false)
	a.BCond(HI, g.exit)
	a.LoadU8(rC, r8, off("generator.awaitJob"))
	a.Cbnz(rC, g.exit, false)
	a.Load(rC, r8, off("generator.saved"))
	a.Cbnz(rC, g.exit, true)
	a.Load(rC, r8, off("generator.rare"))
	a.Cbnz(rC, g.exit, true)
	a.LoadU32(rC, r8, off("generator.nargs"))
	a.Cbnz(rC, g.exit, false)
	a.Store(rCtx, scr(sE), r8)
	// next's name, which its frame shows: its *funcData (amd64's genStep).
	a.LoadU32(r9, rCtx, scr(sV0))
	g.refToPtrFast(r9, r9)
	g.exoticData(rC, r9, g.exit)
	a.Store(rCtx, scr(sV1), rC)
	a.Load(r8, rCtx, scr(sE))
	// Of this realm, or of none.
	a.Load(r9, r8, off("generator.cl"))
	a.Load(rC, r9, offClRealm)
	a.Cbz(rC, realmOK, true)
	a.Load(rD, rCtx, ncRT)
	g.cmpMem(rC, rD, offRtRealm)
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
	a.LoadU32(rD, r8, off("generator.pc"))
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
	a.LoadS32(r8, rC, off("regCode.genFrom"))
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
	a.LoadS32(r8, rC, off("regCode.genFrom"))
	a.Store(rCtx, scr(sEnt), r8)
	a.Bind(pcOK)
	// The window at the stack's top, past its frame record's four
	// 8-byte registers, with room in both len(r.stack) and *ctx.stackComm.
	a.Load(r9, rCtx, ncRT)
	a.Load(rD, r9, offRtStackTop)
	a.AddImm(rD, rD, int64(-recRet/8), true)
	a.Store(rCtx, scr(sBase), rD)
	a.LoadS32(r8, rC, offRCNumRegs)
	a.Op(Add, r8, r8, rD, true)
	g.cmpMem(r8, r9, offRtStack+8)
	a.BCond(HI, g.exit)
	a.Load(rD, rCtx, ncStackComm)
	a.Cbz(rD, g.exit, true)
	a.LoadU32(rD, rD, 0)
	a.Cmp(r8, rD, true)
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
	high := a.NewLabel()
	g.cmpMem(rC, r9, offRtFrameHigh)
	a.BCond(LE, high)
	a.Store(r9, offRtFrameHigh, rC)
	a.Bind(high)
	a.Load(r8, rCtx, scr(sRC))
	a.LoadS32(rC, r8, offRCNumRegs)
	g.addMem(rC, rCtx, scr(sBase))
	g.storeStackTop(r9, rC, rT)
	// The generator executing, undefined sent to its yield's register.
	a.Load(r8, rCtx, scr(sE))
	a.MovImm(rC, uint64(genExecuting))
	a.Store8(r8, off("generator.state"), rC)
	sent := a.NewLabel()
	a.Load(rC, rCtx, scr(sKa))
	a.CmpImm(rC, 0, true)
	a.BCond(MI, sent)
	a.Load(rD, r8, off("generator.vals"))
	a.AddLsl(rD, rD, rC, 3)
	a.Load(r9, rCtx, ncUndef)
	a.Store(rD, 0, r9)
	a.Bind(sent)
	// next's frame record, as regGenStep writes it.
	a.Load(rC, rCtx, scr(sNF))
	a.AddImm(rC, rC, -int64(sizeFrame), true)
	a.Store(rCtx, scr(sSaved), rC)
	g.genNil(sSaved, offFCl, 1)
	g.genPtr(sSaved, offFNative, func() {
		a.Load(rC, rCtx, scr(sV1))
		a.Load(rD, rC, off("funcData.name")+8)
		a.Load(rC, rC, off("funcData.name"))
		a.Load(rS, rCtx, scr(sSaved))
		a.Store(rS, offFNative+8, rD)
	})
	g.genNil(sSaved, offFArgs, 3)
	g.genNil(sSaved, offFThisRef, 1)
	g.genNil(sSaved, offFWith, 3)
	a.Load(rS, rCtx, scr(sSaved))
	a.Load(r8, rCtx, scr(sE))
	a.LoadU32(rC, r8, off("generator.self"))
	a.Op(Orr, rC, rObjBits, rC, true)
	a.Store(rS, offFThis, rC)
	a.Load(rC, rCtx, ncUndef)
	a.Store(rS, offFNewTgt, rC)
	a.Load(rC, rCtx, scr(sV0))
	a.Store32(rS, offFCallee, rC)
	a.Store32(rS, offFEvalVars, ZR)
	a.Store8(rS, offFRegKind, ZR)
	a.Store(rS, off("frame.handlers")+8, ZR)
	a.Store(rS, offFOpenUp+8, ZR)
	// The generator's, as regGenRun writes it.
	g.genPtr(sNF, offFCl, func() {
		a.Load(rC, rCtx, scr(sE))
		a.Load(rC, rC, off("generator.cl"))
	})
	g.genNil(sNF, offFLocals, 3)
	g.genNil(sNF, offFArgs, 3)
	g.genNil(sNF, offFOpenUp, 3)
	g.genNil(sNF, off("frame.handlers"), 3)
	g.genNil(sNF, offFThisRef, 1)
	g.genNil(sNF, offFWith, 3)
	g.genNil(sNF, offFNative, 2)
	a.Load(rS, rCtx, scr(sNF))
	a.Load(r8, rCtx, scr(sE))
	a.Load(rC, rCtx, scr(sBase))
	a.Store(rS, offFBase, rC)
	a.Store(rS, off("frame.savedSP"), ZR)
	a.Store32(rS, offFPC, ZR)
	a.Store8(rS, off("frame.paramsOnly"), ZR)
	a.Store32(rS, offFEvalVars, ZR)
	a.MovImm(rC, uint64(regFrameGenStep))
	a.Store8(rS, offFRegKind, rC)
	a.Load(rC, r8, off("generator.this"))
	a.Store(rS, offFThis, rC)
	a.Load(rC, rCtx, ncUndef)
	a.Store(rS, offFNewTgt, rC)
	a.LoadU32(rC, r8, off("generator.callee"))
	a.Store32(rS, offFCallee, rC)
	// The window: vals to the registers from genFrom; below it, the
	// callee's register and this's.
	a.Load(r9, rCtx, ncRT)
	a.Load(rC, rCtx, scr(sBase))
	a.ShiftImm(Lsl, rC, rC, 3, true)
	g.addMem(rC, r9, offRtStack)
	a.Store(rCtx, scr(sWin), rC)
	a.Load(r8, rCtx, scr(sRC))
	a.LoadS32(rD, r8, offRCNumRegs)
	a.Load(r9, rCtx, scr(sEnt))
	a.Op(Sub, rD, rD, r9, true)
	a.Store(rCtx, scr(sEnd), rD)
	a.AddLsl(rC, rC, r9, 3)
	a.Store(rCtx, scr(sTop), rC)
	a.Load(r8, rCtx, scr(sE))
	a.Load(rC, r8, off("generator.vals"))
	a.Store(rCtx, scr(sArgc), rC)
	g.genCopy(sTop, sArgc)
	whole, noCallee := a.NewLabel(), a.NewLabel()
	a.Load(rC, rCtx, scr(sEnt))
	a.Cbz(rC, whole, true)
	a.Load(rD, rCtx, scr(sE))
	a.Load(rS, rCtx, scr(sWin))
	a.LoadU32(rC, rD, off("generator.callee"))
	a.Load(r8, rCtx, ncUndef)
	a.Cbz(rC, noCallee, false)
	a.Op(Orr, r8, rObjBits, rC, true)
	a.Bind(noCallee)
	a.Store(rS, 0, r8)
	a.Load(r8, rD, off("generator.this"))
	a.Store(rS, 8, r8)
	a.Bind(whole)
	// The caller's pc and the 4-slot frame record; the step's frames whole.
	a.Load(rT, rCtx, ncCodeBase)
	a.Op(Sub, rT, rIP, rT, true)
	a.ShiftImm(Lsr, rT, rT, 3, true)
	a.AddImm(rT, rT, 1, true)
	a.Load(r8, rCtx, ncNF)
	a.Store32(r8, offFPC, rT)
	a.Load(rS, rCtx, scr(sWin))
	a.Adr(rT, g.contB)
	a.Store(rS, recRet, rT)
	a.Load(rT, rCtx, ncCl)
	a.Store(rS, recClos, rT)
	a.Store(rS, recPC, rIP)
	a.Store(rS, recBase, rRegs)
	framedDone := a.NewLabel()
	a.Load(r8, rCtx, ncDepth)
	a.Load(rT, rCtx, ncFramed)
	a.Cmp(r8, rT, true)
	a.BCond(NE, framedDone)
	g.incMem(rCtx, ncFramed, 1)
	a.Bind(framedDone)
	g.incMem(rCtx, ncDepth, 1)
	g.incMem(rCtx, ncMade, 1)
	a.Store(rCtx, ncTopOK, ZR)
	// The generator's frame the top; on at the continuation.
	a.MovRR(rRegs, rS)
	a.Store(rCtx, ncRegs, rRegs)
	a.Load(rC, rCtx, scr(sE))
	a.Load(r8, rC, off("generator.cl"))
	a.Store(rCtx, ncCl, r8)
	a.Load(r8, r8, offClCode)
	g.addMem(r8, rCtx, ncCCBase)
	a.Store(rCtx, ncCC, r8)
	a.MovImm(rIC, 0)
	a.Load(rT, r8, offCCIC+8)
	noIC := a.NewLabel()
	a.Cbz(rT, noIC, true)
	a.Load(rIC, r8, offCCIC)
	a.Bind(noIC)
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
	base, barSlow, barDone := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.cmpMemImm(rCtx, ncDepth, 0)
	a.BCond(EQ, base)
	a.Load(rS, rCtx, ncNF)
	a.LoadU8(rC, rS, offFRegKind)
	a.CmpImm(rC, int64(regFrameGenStep), false)
	a.BCond(NE, g.exit)
	a.Load(rC, rS, offFOpenUp+8)
	a.Cbnz(rC, g.exit, true)
	a.Load(rC, rS, offFWith+8)
	a.Cbnz(rC, g.exit, true)
	// The value.
	g.regB(r8)
	a.Load(r9, r8, 0)
	a.Store(rCtx, scr(sV0), r9)
	// The generator, next's frame's this, its pc and state.
	g.genOfStep(rD)
	a.Store(rCtx, scr(sE), rD)
	a.Load(r9, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, r9, true)
	a.ShiftImm(Lsr, rC, rC, 3, true)
	a.AddImm(rC, rC, 1, false)
	a.Store32(rD, off("generator.pc"), rC)
	a.MovImm(rC, uint64(genSuspendedYield))
	a.Store8(rD, off("generator.state"), rC)
	a.MovImm(rC, 1)
	a.Store8(rD, off("generator.started"), rC)
	a.Store8(rD, off("generator.delegating"), ZR)
	// The window from genFrom back to vals.
	a.Load(r8, rCtx, ncRC)
	a.LoadS32(rC, r8, offRCNumRegs)
	a.LoadS32(r9, r8, off("regCode.genFrom"))
	a.Op(Sub, rC, rC, r9, true)
	a.Store(rCtx, scr(sEnd), rC)
	a.AddLsl(r9, rRegs, r9, 3)
	a.Store(rCtx, scr(sWin), r9)
	a.Load(rC, rD, off("generator.vals"))
	a.Store(rCtx, scr(sTop), rC)
	g.genCopy(sTop, sWin)
	// StickyImmix object barrier on g.self since g.vals is traced by g.TracePayload.
	a.Load(rD, rCtx, scr(sE))
	a.LoadU32(rC, rD, off("generator.self"))
	g.refToPtrFast(r8, rC)
	a.LoadU8(rT, r8, offHdrFlags)
	a.TstImm(rT, uint64(heapFlagLogged), false)
	a.BCond(EQ, barSlow)
	a.Bind(barDone)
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
	g.storeImm(rCtx, ncRetDone, 2)
	a.B(g.exitRet)

	g.late = append(g.late, func() {
		a.Bind(barSlow)
		g.callRememberObj(rC, barDone)
	})
}

// genNext is call_method_w of the realm's generator next with no
// argument, as amd64's: rC the cache's entry, rS the window, rW the
// instruction.
func (g *armGen) genNext(miss, genObj Label) {
	a := g.a
	a.Ubfx(rD, rW, 0, 8)
	a.CmpImm(rD, int64(bytecode.RCallMW), false)
	a.BCond(NE, miss)
	a.Ubfx(rD, rW, 8, 8)
	a.Cbnz(rD, miss, false)
	a.LoadU32(r9, rC, offECallee)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, offRtRealm)
	a.LoadU32(rT, rD, off("Realm.genNextFn"))
	a.Cmp(r9, rT, false)
	a.BCond(NE, miss)
	a.Load(rD, rS, 8)
	a.Store(rCtx, scr(sV0), r9)
	g.objectFromVal(r8, r9, rD, miss)
	a.B(genObj)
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
	// nativeIterRes(regs, w, done, ctx) through callH, as light calls nativeLit.
	a.Store(rCtx, ncBudget, rBud)
	a.Load(rD, rCtx, ncRT)
	a.Store(rD, offRtBackEdges, rBud)
	a.Adr(r8, after)
	a.Store(rCtx, ncAfter, r8)
	a.MovRR(rC, rW)
	a.MovImm(rD, 0)
	if done {
		a.MovImm(rD, 1)
	}
	a.MovRR(rS, rCtx)
	a.MovRR(rW, rRegs)
	a.Load(rFn, rCtx, off("nativeCtx.iterResFn"))
	a.Load(rJ, rCtx, ncCallH)
	a.Br(rJ)
	a.Bind(after)
	g.reload(false)
	a.Bind(on)
	g.dispatch()
}

// genReturn is ret and ret_undef in a generator's frame genStep entered,
// as amd64's.
func (g *armGen) genReturn() {
	a := g.a
	a.Load(rS, rCtx, ncNF)
	a.Load(rC, rS, offFOpenUp+8)
	a.Cbnz(rC, g.exit, true)
	// The value, which a step next() entered gives its caller.
	haveVal := a.NewLabel()
	a.Load(r8, rCtx, ncUndef)
	a.Ubfx(rC, rW, 0, 8)
	a.CmpImm(rC, int64(bytecode.RRetUndef), false)
	a.BCond(EQ, haveVal)
	g.regA(rD)
	a.Load(r8, rD, 0)
	a.Bind(haveVal)
	a.Store(rCtx, scr(sV0), r8)
	a.Store8(rS, offFRegKind, ZR)
	g.genOfStep(rD)
	a.MovImm(rC, uint64(genCompleted))
	a.Store8(rD, off("generator.state"), rC)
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
	g.regB(rS)
	a.Load(r9, rS, 0)
	a.MovRR32(rS, r9)
	g.refToPtrFast(rS, rS)
	a.Load(rS, rS, offExoticExtern)
	a.Load(rS, rS, offESData+8)
	a.MovImm(rC, 1)
	a.Store8(rS, off("iterObject.st")+off("iterState.done"), rC)
	a.Store8(rS, off("iterObject.st")+off("iterState.released"), rC)
	g.immSC(rC)
	a.AddLsl(rIP, rIP, rC, 3)
	a.AddImm(rIP, rIP, 8, true)
	g.dispatch()
}

// genOfStep puts in dst the *generator of the top frame, a step genStep
// entered, as amd64's.
func (g *armGen) genOfStep(dst Reg) {
	a := g.a
	a.Load(dst, rCtx, ncNF)
	a.Load(dst, dst, offFThis-sizeFrame)
	a.MovRR32(dst, dst)
	g.refToPtrFast(dst, dst)
	a.Load(dst, dst, offExoticExtern)
	a.Load(dst, dst, offESData+8)
}

// genPop pops a step genStep entered, as amd64's.
func (g *armGen) genPop() {
	a := g.a
	a.Load(r9, rCtx, ncRT)
	g.incMem(r9, offRtFrameDepth, -2)
	a.Load(rC, rCtx, ncDepth)
	a.AddImm(rC, rC, -1, true)
	a.Store(rCtx, ncDepth, rC)
	a.Load(rT, rCtx, ncFramed)
	a.Cmp(rC, rT, true)
	frOK := a.NewLabel()
	a.BCond(GE, frOK)
	a.Store(rCtx, ncFramed, rC)
	a.Bind(frOK)
	a.Store(rCtx, ncTopOK, ZR)
	a.MovRR(r8, rRegs)
	a.Load(rIP, r8, recPC)
	a.Load(rRegs, r8, recBase)
	g.callerState()
}

// genValue stores the 8-byte Value of a step in scr(sV0) in its caller's
// register, as amd64's.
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
}
