package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// otherBlock is amd64's: Go frame at r.frameDepth past cur, r9 the
// context's rt, leaving the frame in rC and reloading rD = scr(sRC)
// (preserving r9 = rt, rS = win).
func (g *armGen) otherBlock(other, slot, bail Label) {
	a := g.a
	a.Bind(other)
	a.Load(r8, r9, offRtFrameDepth)
	a.ShiftImm(Lsr, rC, r8, uint8(frameBlockShift), true)
	g.cmpMem(rC, r9, offRtFrames+8)
	a.BCond(HS, bail)
	g.goFrame(r8)
	a.MovRR(rC, r8)
	a.Load(rD, rCtx, scr(sRC))
	a.B(slot)
}

// enterDispatch is amd64's: the callee's baseline entry word where g.owned
// and the callee has baseline code, else dispatch through rTab.
func (g *armGen) enterDispatch() {
	a := g.a
	if !g.owned {
		g.dispatch()
		return
	}
	noCode := a.NewLabel()
	a.Load(rJ, rCtx, ncCC)
	a.Load(rJ, rJ, ccRel(off("closureCode.jitBLEntry")))
	a.Cbz(rJ, noCode, true)
	a.Load(rTab, rCtx, off("nativeCtx.disp"))
	a.Load(rTab, rTab, off("nativeTable.addr"))
	a.Load(rTab, rTab, 8*int32(blSlotBL()))
	a.Store(rCtx, ncTable, rTab)
	a.Br(rJ)
	a.Bind(noCode)
	a.Load(rTab, rCtx, off("nativeCtx.disp"))
	a.Load(rTab, rTab, off("nativeTable.addr"))
	a.Store(rCtx, ncTable, rTab)
	g.dispatch()
}

// superW is super_call and super_forward, as amd64's: nativeSuper called
// through callH with no exit, then the parent entered, its frame a
// super()'s.
func (g *armGen) superW() {
	a := g.a
	after := a.NewLabel()
	g.light(off("nativeCtx.superFn"), after)
	a.Bind(after)
	g.reload(false)
	a.Cbz(rW, g.exit, true)
	a.Load(rW, rIP, 0)
	a.Load(rC, rCtx, scr(sE))
	a.Load(rS, rCtx, scr(sWin))
	a.MovImm(r9, uint64(regCallEnter))
	g.enter(enterSuper, g.exit)
}

// endThisRef lets go of the top frame's this binding, as amd64's. rW is
// the instruction after it.
func (g *armGen) endThisRef() {
	a := g.a
	none, noCell := a.NewLabel(), a.NewLabel()
	a.Load(rS, rCtx, ncNF)
	a.Load(r8, rS, offFThisRef)
	a.Cbz(r8, none, true)
	a.Load(r9, rCtx, ncRC)
	a.LoadU8(rT, r9, off("regCode.cellThis"))
	a.Cbz(rT, noCell, false)
	a.Load(r9, rCtx, ncUndef)
	a.Store(r8, off("thisBinding.value"), r9)
	a.Bind(noCell)
	a.AddImm(rW, rS, int64(offFThisRef), true)
	a.MovImm(rC, 0)
	g.ptrStore()
	a.Load(rW, rIP, 0)
	a.Bind(none)
}

// retPop is ret's end of a frame the code entered, its 8-byte return Value
// in rV0, as amd64's: an entered frame's arguments given back to the
// argument stack (without clearing nf.args.ptr), the frame closed, the
// depth one less, and on at the continuation its frame record holds, r8
// the window that ended, rC the caller's window, r9 0.
func (g *armGen) retPop() {
	a := g.a
	a.Load(rS, rCtx, ncNF)
	a.Load(r8, rCtx, ncRT)
	notEnt := a.NewLabel()
	a.LoadU8(rC, rS, offFRegKind)
	a.CmpImm(rC, int64(regFrameEnter), false)
	a.BCond(NE, notEnt)
	a.Load(rC, rS, offFArgs+8)
	a.Load(rD, r8, offRtArgStack+8)
	a.Op(Sub, rD, rD, rC, true)
	a.Store(r8, offRtArgStack+8, rD)
	a.Store(rS, offFArgs+8, ZR)
	a.Store(rS, offFArgs+16, ZR)
	a.Bind(notEnt)
	a.Store8(rS, offFRegKind, ZR)
	g.incMem(r8, offRtFrameDepth, -1)

	a.Load(rD, rCtx, ncRC)
	a.LoadS32(rC, rD, offRCLocals)
	a.AddLsl(r8, rRegs, rC, 3)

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

	a.Load(rC, r8, recBase)
	a.MovImm(r9, 0)
	a.Load(rJ, r8, recRet)
	a.Br(rJ)
}

// superRet is ret's of a super()'s frame, as amd64's.
func (g *armGen) superRet(undef bool) {
	a := g.a
	noCap, have, base := a.NewLabel(), a.NewLabel(), a.NewLabel()
	// The caller's Go frame: the base frame's, or the one below the top's.
	g.cmpMemImm(rCtx, ncDepth, 1)
	a.BCond(EQ, base)
	a.Load(r9, rCtx, ncRT)
	a.Load(r8, r9, offRtFrameDepth)
	a.AddImm(r8, r8, -2, true)
	g.goFrame(r8)
	a.B(have)
	a.Bind(base)
	a.Load(r8, rCtx, ncSt)
	a.Load(r8, r8, offStF)
	a.Bind(have)
	a.Load(r8, r8, offFThisRef)
	a.Cbz(r8, g.exit, true)
	a.LoadU8(r9, r8, off("thisBinding.init"))
	a.Cbnz(r9, g.exit, false)
	a.Load(rS, rCtx, ncNF)
	g.cmpMemImm(rS, offFOpenUp+8, 0)
	a.BCond(EQ, noCap)
	a.Store(rCtx, scr(sV0), ZR)
	a.MovImm(rC, ^uint64(0))
	a.Store(rCtx, scr(sV1), rC)
	g.closeUps()
	a.Load(rW, rIP, 0)
	a.Bind(noCap)
	g.endThisRef()
	if undef {
		a.Load(rV0, rCtx, ncUndef)
	} else {
		a.Load(rW, rIP, 0)
		g.regA(rD)
		a.Load(rV0, rD, 0)
	}
	a.Load(rS, rCtx, ncNF)
	a.MovImm(rC, uint64(regFrameEnter))
	a.Store8(rS, offFRegKind, rC)
	g.retPop()
}

// superPost is super()'s continuation's end, as amd64's.
func (g *armGen) superPost() {
	a := g.a
	keep := a.NewLabel()
	a.Load(rS, rCtx, ncNF)
	a.Load(r8, rCtx, scr(sV0))
	a.Op(Eor, rT, r8, rObjBits, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, keep, true)
	a.Cbz(rT, keep, false)
	g.cmpMem(r8, rS, offFThis)
	a.BCond(EQ, keep)
	a.Store(rS, offFThis, r8)
	a.Bind(keep)
	a.Load(rW, rS, offFThisRef)
	a.Load(r8, rS, offFThis)
	a.Store(rW, off("thisBinding.value"), r8)
	a.MovImm(rC, 1)
	a.Store8(rW, off("thisBinding.init"), rC)
	// R[A] and register 1 the this (8-byte Value, offset 8 for register 1).
	a.Store(rRegs, 8, r8)
	a.Load(rW, rIP, 0)
	g.regA(rD)
	a.Store(rD, 0, r8)
}

// tailTo is tail_call_w's and tail_call_method_w's call once the stack is
// deep, as amd64's: the frame the code entered by call_w given to the
// callee its site's cache knows in place, as regTailTo gives it; anything
// else exits before anything is written.
func (g *armGen) tailTo() {
	a := g.a
	thisOK, loop, loopEnd, undef, undefEnd, noTop, argc :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.cmpMemImm(rCtx, ncDepth, 0)
	a.BCond(EQ, g.exit)
	// The frame's Go frame: a call's, keeping no arguments and with no
	// upvalues open on it, what every entry writes; its this binding,
	// with scopes and eval scope read only where Go has made it, by the
	// invariants amd64's states and vm's tests check.
	a.Load(rS, rCtx, ncNF)
	a.LoadU8(r8, rS, offFRegKind)
	a.CmpImm(r8, int64(regFrameCall), false)
	a.BCond(NE, g.exit)
	a.Load(r8, rS, offFArgs+8)
	a.Load(r9, rS, offFOpenUp+8)
	a.Op(Orr, r8, r8, r9, true)
	a.Cbnz(r8, g.exit, true)
	made := a.NewLabel()
	a.Load(r8, rCtx, ncDepth)
	a.Load(r9, rCtx, ncFramed)
	a.Cmp(r8, r9, true)
	a.BCond(GT, made)
	a.Load(r8, rS, offFThisRef)
	a.Load(r9, rS, offFWith)
	a.Op(Orr, r8, r8, r9, true)
	a.LoadU32(r9, rS, offFEvalVars)
	a.Op(Orr, r8, r8, r9, true)
	a.Cbnz(r8, g.exit, true)
	a.Bind(made)
	// e := &calls[C], its callee the window's.
	a.ShiftImm(Lsr, rC, rW, 48, true)
	a.Load(r9, rCtx, ncCC)
	g.cmpMem(rC, r9, offCCRegCalls+8)
	a.BCond(HS, g.exit)
	a.MovImm(r8, uint64(sizeE))
	a.Mul(rC, rC, r8)
	g.addMem(rC, r9, offCCRegCalls)
	g.regA(rS)
	a.Load(r9, rS, 0)
	a.Op(Eor, rT, r9, rObjBits, true)
	a.ShiftImm(Lsr, rD, rT, 32, true)
	a.Cbnz(rD, g.exit, true)
	a.MovRR32(rD, rT)
	a.LoadU32(r8, rC, offECallee)
	a.Cmp(rD, r8, false)
	a.BCond(NE, g.exit)
	// The this: the receiver as it is, or the cache's (8-byte Value).
	a.Load(r8, rS, 8)
	a.LoadU8(rD, rC, offEKind)
	a.CmpImm(rD, int64(regCallEnter), false)
	a.BCond(EQ, thisOK)
	a.CmpImm(rD, int64(regCallThis), false)
	a.BCond(NE, g.exit)
	a.Load(r8, rC, offEThis)
	a.Bind(thisOK)
	// Its code, taking the frame in place, and the stack's room for it.
	a.Load(rD, rC, offERC)
	a.LoadU8(rT, rD, offRCTailTo)
	a.Cbz(rT, g.exit, false)
	a.Store(rCtx, scr(sE), rC)
	a.Store(rCtx, scr(sWin), rS)
	a.Store(rCtx, scr(sRC), rD)
	a.Store(rCtx, scr(sV0), r8)
	// The frame's window, its base in the stack (8-byte slots):
	// check both len(r.stack) and committed slots (*ctx.stackComm).
	a.Load(rC, rCtx, ncRT)
	a.Load(rT, rC, offRtStack)
	a.Op(Sub, r9, rRegs, rT, true)
	a.ShiftImm(Lsr, r9, r9, 3, true)
	a.LoadS32(rT, rD, offRCNumRegs)
	a.Op(Add, r9, r9, rT, true)
	g.cmpMem(r9, rC, offRtStack+8)
	a.BCond(HI, g.exit)
	a.Load(rT, rCtx, ncStackComm)
	a.Cbz(rT, g.exit, true)
	a.LoadU32(rT, rT, 0)
	a.Cmp(r9, rT, true)
	a.BCond(HI, g.exit)
	a.Store(rCtx, scr(sTop), r9)
	g.cmpMemImm(rC, offRtInterrupt, 1)
	a.BCond(LE, g.exit)
	// The arguments the parameters take: min(argc, params).
	a.Ubfx(r8, rW, 8, 8)
	a.LoadS32(r9, rD, offRCParams)
	a.Cmp(r8, r9, true)
	a.BCond(LE, argc)
	a.MovRR(r8, r9)
	a.Bind(argc)
	a.Store(rCtx, scr(sArgc), r8)
	if g.owned {
		// Baseline code's call, the site noted as one that ran deep, as
		// amd64's.
		noSite := a.NewLabel()
		counts := feedbackCounts()
		a.ShiftImm(Lsr, rC, rW, 48, true)
		a.AddImm(rC, rC, 1, true)
		a.Load(r9, rCtx, ncCC)
		a.Load(rD, r9, counts+8)
		a.Cmp(rC, rD, true)
		a.BCond(HS, noSite)
		a.Load(r8, r9, counts)
		a.AddLsl(r8, r8, rC, 3)
		countDeepARM64(a, r8)
		a.Bind(noSite)
	}

	// Nothing is written before here but that note, as amd64's. The run
	// the frame ends here counted, where the context counts runs: its
	// work, the call's position plus one, of the budget's left, and of the
	// baseline budget's, as amd64's.
	noTick, noCount, blCount := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(rD, rCtx, off("nativeCtx.tickAt"))
	a.Cbz(rD, noTick, true)
	a.Load(r9, rCtx, ncCC)
	a.Load(r8, rCtx, off("nativeCtx.countsAt"))
	a.Op(Add, r8, r9, r8, true)
	a.Load(rC, r8, 8)
	a.Cbz(rC, noCount, true)
	a.Load(rC, r8, 0)
	g.incMem(rC, 0, 1)
	a.Bind(noCount)
	a.Op(Add, r8, r9, rD, true)
	blRunWorkARM64(a)
	a.Load(rD, r8, 0)
	a.Op(Subs, rD, rD, rC, true)
	a.Store(r8, 0, rD)
	a.BCond(GT, blCount)
	a.MovImm(rD, 1)
	a.Store8(r9, offCCJITEnters, rD)
	a.Bind(blCount)
	a.Load(r8, rCtx, off("nativeCtx.blAt"))
	a.Cbz(r8, noTick, true)
	a.Op(Add, r8, r9, r8, true)
	a.Load(rD, r8, 0)
	a.Op(Adds, rD, rD, rC, true)
	a.Store(r8, 0, rD)
	a.BCond(VC, noTick)
	a.Load(rD, rCtx, off("nativeCtx.blPollAt"))
	a.Load(r8, rCtx, ncRT)
	a.Op(Add, r8, r8, rD, true)
	a.Load(rC, r8, 0)
	a.CmpImm(rC, 1, true)
	a.BCond(NE, noTick)
	a.MovImm(rC, 1)
	a.Store8(r9, offCCJITEnters, rC)
	a.Bind(noTick)
	// The arguments moved down to the parameters, in order (8-byte Values,
	// no write barrier on ValueStack).
	a.Load(rS, rCtx, scr(sWin))
	a.Load(r9, rCtx, scr(sArgc))
	a.MovImm(rC, 0)
	a.Bind(loop)
	a.Cmp(rC, r9, true)
	a.BCond(GE, loopEnd)
	a.AddLsl(rT, rS, rC, 3)
	a.Load(r8, rT, 16)
	a.AddLsl(rT, rRegs, rC, 3)
	a.Store(rT, 16, r8)
	a.AddImm(rC, rC, 1, true)
	a.B(loop)
	a.Bind(loopEnd)
	// Register 0 the callee (Obj(e.callee)), 1 the this.
	a.Load(rC, rCtx, scr(sE))
	a.LoadU32(r8, rC, offECallee)
	a.Op(Orr, r8, rObjBits, r8, true)
	a.Store(rRegs, 0, r8)
	a.Load(r8, rCtx, scr(sV0))
	a.Store(rRegs, 8, r8)
	// Parameters no argument was given for, and the bindings past them:
	// undefined, from min(argc, params) to params+inits.
	a.Load(rC, rCtx, scr(sArgc))
	a.Load(r8, rCtx, scr(sRC))
	a.LoadS32(r9, r8, offRCParams)
	a.LoadS32(rS, r8, offRCInits)
	a.Op(Add, r9, r9, rS, true)
	a.Load(r8, rCtx, ncUndef)
	a.Bind(undef)
	a.Cmp(rC, r9, true)
	a.BCond(GE, undefEnd)
	a.AddLsl(rT, rRegs, rC, 3)
	a.Store(rT, 16, r8)
	a.AddImm(rC, rC, 1, true)
	a.B(undef)
	a.Bind(undefEnd)
	// The stack's top, the interrupt budget.
	a.Load(r9, rCtx, ncRT)
	g.incMem(r9, offRtInterrupt, -1)
	a.Load(rD, rCtx, scr(sTop))
	g.cmpMem(rD, r9, offRtStackTop)
	a.BCond(LE, noTop)
	a.Store(r9, offRtStackTop, rD)
	g.cmpMem(rD, r9, offRtStackHigh)
	a.BCond(LE, noTop)
	a.Store(r9, offRtStackHigh, rD)
	a.Bind(noTop)
	// The Go frame the callee's, a call's, which Go makes when it needs it,
	// as amd64's.
	low := a.NewLabel()
	a.Load(r8, rCtx, ncDepth)
	a.AddImm(r8, r8, -1, true)
	a.Load(rT, rCtx, ncFramed)
	a.Cmp(r8, rT, true)
	a.BCond(GE, low)
	a.Store(rCtx, ncFramed, r8)
	a.Bind(low)
	// new.target undefined, where the callee reads it, as call_w's.
	nt := a.NewLabel()
	a.Load(r8, rCtx, scr(sRC))
	a.LoadU8(rC, r8, offRCNewTarget)
	a.Cbz(rC, nt, false)
	a.Load(rS, rCtx, ncNF)
	a.Load(r8, rCtx, ncUndef)
	a.Store(rS, offFNewTgt, r8)
	a.Bind(nt)
	// The callee's code, caches and constants the top frame's; Go makes
	// the frame's state again at its next exit (topOK).
	a.Load(rC, rCtx, scr(sE))
	a.Load(r8, rC, offECl)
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
	a.Store(rCtx, ncFV, ZR)
	a.Store(rCtx, ncTopOK, ZR)
	g.enterDispatch()
}

// withAbsent is the single-scope miss of with_get and with_get_this,
// as on amd64.
func (g *armGen) withAbsent() {
	a := g.a
	a.ShiftImm(Lsr, rC, rW, 48, true)
	a.Cbz(rC, g.exit, false)
	a.Load(r8, rCtx, ncDepth)
	g.cmpMem(r8, rCtx, ncFramed)
	a.BCond(GT, g.exit)
	a.Load(rS, rCtx, ncNF)
	g.cmpMemImm(rS, offFWith+8, 1)
	a.BCond(NE, g.exit)
	a.Load(rS, rS, offFWith)
	a.LoadU32(rS, rS, 0) // Object Ref (uint32)
	a.Cbz(rS, g.exit, false)
	a.Ubfx(rC, rW, 32, 16)
	a.CmpImm(rC, bytecode.RNameFar, false)
	a.BCond(EQ, g.exit)
	a.Load(r9, rCtx, ncCC)
	a.Load(r9, r9, offCCNames)
	a.AddLsl(r9, r9, rC, 2)
	a.LoadU32(rC, r9, 0)
	a.TstImm(rC, uint64(atomIndexTag), false)
	a.BCond(NE, g.exit)

	loop, next, absent := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(loop)
	g.refToPtrFast(rS, rS)
	a.LoadU8(rD, rS, offHdrKind)
	a.CmpImm(rD, int64(ClassObject), false)
	a.BCond(NE, g.exit)
	a.LoadU16(rD, rS, offHdrAux16)
	a.TstImm(rD, uint64(objPolyProto), false)
	a.BCond(NE, g.exit)
	a.LoadU32(rD, rS, offHdrAux32)
	a.Load(r9, rCtx, ncRT)
	a.Load(rT, r9, offRtShapeTable+8)
	a.Cmp(rD, rT, true)
	a.BCond(HS, g.exit)
	a.Load(r9, r9, offRtShapeTable)
	a.LoadIdx(r8, r9, rD, true)
	a.LoadU8(rD, rS, offObjValn)
	a.Cbz(rD, next, false)
	a.Cbz(r8, g.exit, true)
	a.Load(r9, r8, offShapeIndex)
	a.Cbz(r9, g.exit, true)
	a.AndImm(rD, rC, 15, false)
	a.AddLsl(r9, r9, rD, 3)
	a.LoadU32(rD, r9, off("propIndex.recent")+off("recentKey.key"))
	a.Cmp(rD, rC, false)
	a.BCond(NE, g.exit)
	a.LoadS32(rD, r9, off("propIndex.recent")+off("recentKey.idx"))
	a.CmpImm(rD, 0, true)
	a.BCond(GE, g.exit)
	a.Bind(next)
	a.Cbz(r8, absent, true)
	a.LoadU32(rS, r8, offShapeProto)
	a.Cbnz(rS, loop, false)

	a.Bind(absent)
	a.Load(r8, rCtx, ncRC)
	a.Load(r8, r8, offRCAux)
	a.Load(r9, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, r9, true)
	a.ShiftImm(Lsr, rC, rC, 1, true)
	a.Op(Add, r8, r8, rC, true)
	a.LoadU32(rD, r8, 0)
	a.AddLsl(rD, rRegs, rD, 3)
	a.Load(r9, rCtx, ncFalse)
	a.Store(rD, 0, r9)
	g.next()
}

// withPop is RWithPop, as amd64's.
func (g *armGen) withPop() {
	a := g.a
	more := a.NewLabel()
	a.Load(r8, rCtx, ncDepth)
	g.cmpMem(r8, rCtx, ncFramed)
	a.BCond(GT, g.exit)
	a.Load(rS, rCtx, ncNF)
	a.Load(rC, rS, offFWith+8)
	a.Cbz(rC, g.exit, true)
	a.AddImm(rC, rC, -1, true)
	a.Store(rS, offFWith+8, rC)
	a.Cbnz(rC, more, true)
	a.Store(rS, offFWith+16, ZR)
	a.Store32(rS, off("frame.scope"), ZR)
	a.AddImm(rW, rS, int64(offFWith), true)
	a.MovImm(rC, 0)
	g.ptrStore()
	a.Bind(more)
	g.next()
}

// getGlobalInstanceOf is RGetGlobalInstanceOf, as amd64's.
func (g *armGen) getGlobalInstanceOf() {
	a := g.a
	// Validate global epoch for site C.
	a.ShiftImm(Lsr, rC, rW, 48, true)
	a.Load(r8, rCtx, ncCC)
	a.Load(rT, r8, offCCRegEpochs+8)
	a.Cmp(rC, rT, true)
	a.BCond(HS, g.exit)
	a.Load(rT, r8, offCCRegEpochs)
	a.LoadIdx(rC, rT, rC, true)
	a.Load(rS, rCtx, ncEpoch)
	a.Load(rS, rS, 0)
	a.AddImm(rS, rS, 1, true)
	a.Cmp(rC, rS, true)
	a.BCond(NE, g.exit)
	// Resolve global property slot into rC.
	g.site(rC)
	a.LoadU32(r9, rC, offPCP1)
	a.Cbz(r9, g.exit, false)
	g.refToPtrFast(rS, r9)
	// A slot below 0 is past any length, compared unsigned.
	a.LoadU32(r8, rC, offPCIdx)
	a.LoadU32(r9, rS, offObjVals)
	a.Cbz(r9, g.exit, false)
	a.LoadU8(rD, rS, offObjValn)
	a.CmpImm(rD, 255, false)
	oolLen, haveLen := a.NewLabel(), a.NewLabel()
	a.BCond(EQ, oolLen)
	a.Bind(haveLen)
	a.Cmp(r8, rD, false)
	a.BCond(HS, g.exit)
	a.AddUxtw(rC, rCage, r9, 3)
	a.AddLsl(rC, rC, r8, 3)
	g.late = append(g.late, func() {
		a.Bind(oolLen)
		a.AddUxtw(rT, rCage, r9, 3)
		a.AddImm(rT, rT, -int64(heapValueArrayHdrSize), true)
		a.LoadU32(rD, rT, offVAInitLen)
		a.B(haveLen)
	})
	// Load constructor Value; must be non-null TagObject -> cage ptr in rS.
	a.Load(r8, rC, 0)
	g.objectFromVal(rS, r9, r8, g.exit)
	a.AddImm(rIP, rIP, 8, true)
	a.Load(rW, rIP, 0)
	miss := a.NewLabel()
	saved := g.exit
	// No register has changed: a miss replays the global read so the
	// ordinary instanceof receives its constructor in C.
	g.exit = miss
	g.instanceOfBody(true, true)
	g.exit = saved
	a.Bind(miss)
	a.AddImm(rIP, rIP, -8, true)
	a.B(g.exit)
}
