package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// The bridge on arm64, as amd64's (amd64_bridge.go). mir's registers of
// a native call there: the context x0, where it returns to x15, the
// callee's closure x17, its link x16; the result's words x15 and x17.

// bridgeCall is amd64's: rC the site's cache entry, rS the window, r9 the
// kind, rW the instruction; the check's way back in rK, its answer rD.
func (g *armGen) bridgeCall() { g.bridgeCallAs(enterCall) }

// bridgeCallAs is amd64's: bridgeCall for a callee entered as mode.
func (g *armGen) bridgeCallAs(mode int) {
	a := g.a
	back, copyAt := a.NewLabel(), a.NewLabel()
	a.Adr(rK, back)
	a.Load(rJ, rCtx, off("nativeCtx.bridge"))
	a.Br(rJ)
	a.Bind(back)
	a.Cbnz(rD, copyAt, false)
	g.outOfLine(func() {
		a.Bind(copyAt)
		g.bridging = true
		g.enter(mode, copyAt)
		g.bridging = false
	})
}

// bridgeCheck is amd64's: back at rK with rD 1, rC, rS, r9 and rW as they
// came, or 0.
func (g *armGen) bridgeCheck() {
	a := g.a
	fail, fits, scope, noCtx := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(g.bridgeCheckL)
	a.Store(rCtx, off("nativeCtx.inPlace"), ZR)
	a.Store(rCtx, scr(sTop), rK)
	a.Store(rCtx, scr(sE), rC)
	a.Store(rCtx, scr(sWin), rS)
	a.Store(rCtx, scr(sKind), r9)
	a.Load(r8, rC, offECl)
	a.Load(r8, r8, offClCode)
	a.Load(rD, r8, off("closureCode.jitReg"))
	a.Cbz(rD, fail, true)
	a.Load(rC, rD, off("jitRegEntry.in"))
	a.Cbz(rC, fail, true)
	a.Load(rT, rD, off("jitRegEntry.code"))
	a.Cbz(rT, fail, true)
	a.Load(rT, rD, off("jitRegEntry.parked"))
	a.Cbnz(rT, fail, true)
	a.LoadU8(rT, rD, off("jitRegEntry.invalid"))
	a.Cbnz(rT, fail, false)
	a.LoadU8(rT, rD, off("jitRegEntry.frameOnly"))
	a.Cbnz(rT, fail, false)
	a.LoadU8(rT, rD, off("jitRegEntry.cached"))
	a.Cbz(rT, fail, false)
	a.Load(r9, rD, off("jitRegEntry.life"))
	a.Cbz(r9, fail, true)
	for _, f := range []string{"jitEntry.entrySlow", "jitEntry.reopt", "jitEntry.notNative"} {
		a.LoadU8(rT, r9, off(f))
		a.Cbnz(rT, fail, false)
	}
	a.Load(rS, rCtx, ncRT)
	a.LoadU8(rT, rS, rtRel(off("Runtime.jitEnabled")))
	a.Cbz(rT, fail, false)
	a.Load(r9, rS, rtRel(off("Runtime.jit")))
	a.Load(r8, r9, off("jitState.ctxTop"))
	a.Load(rC, r9, off("jitState.ssaCtxs")+8)
	a.AddImm(rW, r8, 1, true)
	a.Cmp(rW, rC, true)
	a.BCond(HS, noCtx)
	a.Load(rW, rD, off("jitRegEntry.inlineLevels"))
	a.Cbz(rW, fits, true)
	a.Op(Add, rW, rW, r8, true)
	a.Cmp(rW, rC, true)
	a.BCond(HS, noCtx)
	a.Load(rC, rS, offRtMaxFrames)
	a.Load(rT, rS, offRtFrameDepth)
	a.Op(Sub, rC, rC, rT, true)
	a.SubsImm(rC, rC, 1, true)
	a.Load(rW, rD, off("jitRegEntry.inlineLevels"))
	a.Cmp(rW, rC, true)
	a.BCond(GE, noCtx)
	a.Bind(fits)
	a.Load(rT, r9, off("jitState.ssaSharedFrom"))
	a.Cmp(r8, rT, true)
	a.BCond(LT, fail)
	a.Load(rW, rS, offRtStack)
	a.Load(rT, r9, off("jitState.ssaShared")+off("jitShared.stackBase"))
	a.Cmp(rW, rT, true)
	a.BCond(NE, fail)
	a.Load(rC, rCtx, scr(sE))
	a.Load(rC, rC, offECl)
	a.Load(rW, rC, offClCode)
	a.Load(rW, rW, off("closureCode.env"))
	a.Cbnz(rW, scope, true)
	a.Load(rC, rC, off("closure.realm"))
	a.Load(rW, rC, off("Realm.scope"))
	a.Cbnz(rW, scope, true)
	a.Load(rW, rC, off("Realm.global"))
	a.Bind(scope)
	a.Load(rT, r9, off("jitState.ssaShared")+off("jitShared.global"))
	a.Cmp(rW, rT, true)
	a.BCond(NE, fail)
	// One call past each jitBridgeSample Go's, as amd64's.
	sampled, on := a.NewLabel(), a.NewLabel()
	a.Load(rT, rD, off("jitRegEntry.bridgeLeft"))
	a.SubsImm(rT, rT, 1, true)
	a.BCond(MI, sampled)
	a.Store(rD, off("jitRegEntry.bridgeLeft"), rT)
	a.B(on)
	a.Bind(sampled)
	a.MovImm(rT, uint64(jitBridgeSample))
	a.Store(rD, off("jitRegEntry.bridgeLeft"), rT)
	a.B(fail)
	a.Bind(on)
	a.Load(rC, rCtx, scr(sE))
	a.Load(rS, rCtx, scr(sWin))
	a.Load(r9, rCtx, scr(sKind))
	a.Load(rW, rIP, 0)
	// Whether the callee keeps its arguments (sEnt), as amd64's.
	a.Load(rT, rC, offERC)
	a.LoadU8(rT, rT, offRCArgs)
	a.Store(rCtx, scr(sEnt), rT)
	a.MovImm(rD, 1)
	a.Load(rJ, rCtx, scr(sTop))
	a.Br(rJ)
	a.Bind(noCtx)
	g.incMem(r9, off("jitState.bridgeNoCtx"), 1)
	a.Bind(fail)
	g.inPlaceCheck()
	a.MovImm(rD, 0)
	a.Load(rJ, rCtx, scr(sTop))
	a.Br(rJ)
}

// inPlaceCheck is amd64's (amd64_bridge.go): a leaf or code judged slow
// at its entries, run in place by the handlers, back at sTop with rD 2,
// rC, rS, r9 and rW as they came, and nativeCtx.inPlace the count's
// address or 1.
func (g *armGen) inPlaceCheck() {
	a := g.a
	none, in, one := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(rC, rCtx, scr(sE))
	a.Load(r8, rC, offECl)
	a.Load(r8, r8, offClCode)
	a.Load(rD, r8, off("closureCode.jitReg"))
	a.Cbz(rD, none, true)
	a.Load(rT, rD, off("jitRegEntry.code"))
	a.Cbz(rT, none, true)
	for _, f := range []string{"jitRegEntry.invalid", "jitRegEntry.frameOnly"} {
		a.LoadU8(rT, rD, off(f))
		a.Cbnz(rT, none, false)
	}
	a.LoadU8(rT, rC, offEKind)
	leaf := a.NewLabel()
	a.TstImm(rT, uint64(regCallLeaf), false)
	a.BCond(NE, leaf)
	a.Load(r8, rD, off("jitRegEntry.life"))
	a.Cbz(r8, none, true)
	a.LoadU8(rT, r8, off("jitEntry.entrySlow"))
	a.Cbz(rT, none, false)
	a.LoadU8(rT, r8, off("jitEntry.reopt"))
	a.Cbnz(rT, none, false)
	a.LoadU8(rT, rD, off("jitRegEntry.callee"))
	a.Cbnz(rT, one, false)
	a.MovRR(rD, r8)
	a.Load(rC, rD, off("jitEntry.slowCalls"))
	a.AddImm(rC, rC, 1, true)
	a.Load(rT, rD, off("jitEntry.slowSince"))
	a.Op(Sub, rC, rC, rT, true)
	a.LoadU8(rT, rD, off("jitEntry.slowBackoff"))
	a.MovImm(rW, lay.konst("jitNativeRetry"))
	a.ShiftReg(Lsl, rW, rW, rT, true)
	a.Cmp(rC, rW, true)
	a.BCond(HS, none)
	a.AddImm(r8, rD, int64(off("jitEntry.slowCalls")), true)
	a.B(in)
	a.Bind(leaf)
	a.LoadU8(rT, rD, off("jitRegEntry.cached"))
	a.Cbz(rT, none, false)
	a.Load(rT, rD, off("jitRegEntry.parked"))
	a.Cbnz(rT, none, true)
	a.Bind(one)
	a.MovImm(r8, 1)
	a.Bind(in)
	a.Store(rCtx, off("nativeCtx.inPlace"), r8)
	a.Load(rC, rCtx, scr(sE))
	a.Load(rS, rCtx, scr(sWin))
	a.Load(r9, rCtx, scr(sKind))
	a.Load(rW, rIP, 0)
	a.MovImm(rD, 2)
	a.Load(rJ, rCtx, scr(sTop))
	a.Br(rJ)
	a.Bind(none)
}

// bridgeEnter is amd64's.
func (g *armGen) bridgeEnter() {
	g.a.Load(rJ, rCtx, off("nativeCtx.bridgeIn"))
	g.a.Br(rJ)
}

// bridgeIn is amd64's.
func (g *armGen) bridgeIn() {
	a := g.a
	same, changed := a.NewLabel(), a.NewLabel()
	a.Bind(g.bridgeInL)
	// A callee the check runs in place (inPlaceCheck): the call counted
	// where the check says, its first instruction dispatched as a call
	// handler dispatches it.
	notIn, uncounted := a.NewLabel(), a.NewLabel()
	a.Load(r8, rCtx, off("nativeCtx.inPlace"))
	a.Cbz(r8, notIn, true)
	a.Store(rCtx, off("nativeCtx.inPlace"), ZR)
	a.CmpImm(r8, 1, true)
	a.BCond(EQ, uncounted)
	g.incMem(r8, 0, 1)
	a.Bind(uncounted)
	g.dispatch()
	a.Bind(notIn)
	a.Load(rS, rCtx, ncRT)
	a.Load(r9, rS, rtRel(off("Runtime.jit")))
	a.Load(r8, r9, off("jitState.ctxTop"))
	a.Load(rC, r9, off("jitState.ssaCtxs"))
	a.LoadIdx(rD, rC, r8, true)
	g.incMem(r9, off("jitState.bridged"), 1)
	g.incMem(r9, off("jitState.bridgeIns"), 1)
	a.Store(rD, abi.OffNative, rCtx)
	a.Store(rCtx, off("nativeCtx.jitCtx"), rD)
	a.Store(rCtx, off("nativeCtx.jitEdges"), rBud)
	a.Store(rS, offRtBackEdges, rBud)
	g.storeImm(rCtx, ncRetDone, 3)
	a.AddImm(rC, r8, 1, true)
	a.Store(r9, off("jitState.ctxTop"), rC)
	a.Load(rC, rCtx, scr(sBase))
	a.Store(rS, offRtStackTop, rC)
	// The bounds, as amd64's: rC LevelLimit, rW TailLevel.
	a.Load(rC, rS, offRtMaxFrames)
	a.Load(rK, rS, offRtFrameDepth)
	a.Op(Subs, rC, rC, rK, true)
	a.Csel(rC, rC, ZR, GE, true)
	a.Op(Add, rC, rC, r8, true)
	a.Store(r9, off("jitState.levelBound"), rC)
	a.Load(rW, r9, off("jitState.ssaCtxs")+8)
	a.Cmp(rC, rW, true)
	a.Csel(rC, rC, rW, LS, true)
	a.MovImm(rW, uint64(tailCallDepth))
	a.Op(Subs, rW, rW, rK, true)
	a.Csel(rW, rW, ZR, GE, true)
	a.Op(Add, rW, rW, r8, true)
	bounds := off("jitState.bounds")
	a.Load(rK, r9, bounds+abi.OffBoundsLevelLimit)
	a.Cmp(rC, rK, true)
	a.BCond(NE, changed)
	a.Load(rK, r9, bounds+abi.OffBoundsTailLevel)
	a.Cmp(rW, rK, true)
	a.BCond(EQ, same)
	a.Bind(changed)
	a.Store(r9, bounds+abi.OffBoundsLevelLimit, rC)
	a.Store(r9, bounds+abi.OffBoundsTailLevel, rW)
	g.incMem(r9, off("jitState.ssaSharedGen"), 1)
	a.Bind(same)
	// A callee that keeps its arguments: their count and as many as the
	// context holds, in its context, as amd64's.
	noArgs, copyArg, fits := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(r8, rCtx, ncRC)
	a.LoadU8(rT, r8, offRCArgs)
	a.Cbz(rT, noArgs, false)
	a.Load(r8, rCtx, ncNF)
	a.Load(rC, r8, offFArgs+8)
	a.Store(rD, abi.OffArgc, rC)
	a.CmpImm(rC, abi.MaxGoArgs, true)
	a.BCond(LS, fits)
	a.MovImm(rC, abi.MaxGoArgs)
	a.Bind(fits)
	a.Load(r8, r8, offFArgs)
	a.AddImm(rW, rD, int64(abi.OffArgs), true)
	a.Bind(copyArg)
	a.Cbz(rC, noArgs, true)
	a.Load(rT, r8, 0)
	a.Store(rW, 0, rT)
	a.Load(rT, r8, 8)
	a.Store(rW, 8, rT)
	a.AddImm(r8, r8, 16, true)
	a.AddImm(rW, rW, 16, true)
	a.AddImm(rC, rC, -1, true)
	a.B(copyArg)
	a.Bind(noArgs)
	// mir's call registers: x0 the level's Prev, x15 the adapter, x17
	// the closure, x16 the link.
	a.Load(rT, rCtx, ncCC)
	a.Load(rT, rT, ccRel(off("closureCode.jitReg")))
	a.Load(Reg(16), rT, off("jitRegEntry.in"))
	a.Load(rT, rT, off("jitRegEntry.inEntry"))
	a.Load(Reg(17), rCtx, ncCl)
	a.Load(Reg(0), rD, abi.OffPrev)
	a.Adr(Reg(15), g.adapter)
	a.Br(rT)
}

// bridgeAdapter is amd64's: x0 the context before the level's, the
// value's words in x15 and x17.
func (g *armGen) bridgeAdapter() {
	a := g.a
	a.Bind(g.adapter)
	a.Load(rD, Reg(0), abi.OffNext)
	a.Load(rCtx, rD, abi.OffNative)
	a.Store(rD, abi.OffNative, ZR)
	a.Store(rCtx, scr(sV0), Reg(15))
	a.Store(rCtx, scr(sV1), Reg(17))
	a.Store(rCtx, ncRetDone, ZR)
	a.Store(rCtx, off("nativeCtx.jitCtx"), ZR)
	a.Load(rS, rCtx, ncRT)
	a.Load(r9, rS, rtRel(off("Runtime.jit")))
	a.Load(rC, rD, abi.OffLevel)
	a.Store(r9, off("jitState.ctxTop"), rC)
	g.incMem(r9, off("jitState.bridged"), -1)
	a.Load(rBud, rS, offRtBackEdges)
	// The back edges the level took, at its loops' mean length, as
	// amd64's (jitEntry's bridgeWork).
	none := a.NewLabel()
	a.Load(rW, rCtx, ncCC)
	a.Load(rW, rW, ccRel(off("closureCode.jitReg")))
	a.Cbz(rW, none, true)
	a.Load(rC, rCtx, off("nativeCtx.jitEdges"))
	a.Op(Subs, rC, rC, rBud, true)
	a.BCond(LE, none)
	a.Load(rK, rW, off("jitRegEntry.loopMean"))
	a.Mul(rC, rC, rK)
	a.Load(rW, rW, off("jitRegEntry.life"))
	a.Cbz(rW, none, true)
	a.Load(rK, rW, off("jitEntry.bridgeWork"))
	a.Op(Add, rC, rC, rK, true)
	a.Store(rW, off("jitEntry.bridgeWork"), rC)
	a.Bind(none)
	a.Load(rRegs, rCtx, ncRegs)
	// A construction's frame: its result, where not an object, its
	// receiver, register 1, as amd64's.
	notCtor := a.NewLabel()
	a.Load(r8, rCtx, ncNF)
	a.LoadU8(r9, r8, offFRegKind)
	a.CmpImm(r9, int64(regFrameConstruct), false)
	a.BCond(NE, notCtor)
	a.Load(r9, rCtx, scr(sV0))
	g.cmpMem(r9, rCtx, ncObjBits)
	a.BCond(EQ, notCtor)
	a.Load(r9, rRegs, 16)
	a.Store(rCtx, scr(sV0), r9)
	a.Load(r9, rRegs, 24)
	a.Store(rCtx, scr(sV1), r9)
	a.Bind(notCtor)
	a.Load(rTab, rCtx, ncTable)
	a.Load(rIC, rCtx, ncIC)
	a.Load(rTag, rCtx, ncTagBase)
	a.Load(rWB, rCtx, ncWB)
	a.LoadU8(rWB, rWB, 0)
	g.retPop()
}

// jitIn is amd64's (amd64_bridge.go): x0 the level's context, its call's
// description in GoState, GoResume where the call goes on; jitInFast's
// x17 the description and x15 where it goes on, GoFast's. rK holds the
// level's context and rCtx the native context while the call is checked;
// anything refused goes to jitFail (callGo) with x0 the level's context,
// or for jitInFast to jitGoFast with x17 and x15 as they came.
func (g *armGen) jitIn() {
	a := g.a
	fail, failN, body := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.farBarrier = true
	defer func() { g.farBarrier = false }()
	a.Bind(g.jitInFastL)
	a.Load(rCtx, Reg(0), abi.OffRegion)
	a.Store(Reg(0), abi.OffGoState, Reg(17))
	a.Store(Reg(0), abi.OffGoResume, Reg(15))
	a.Store(Reg(0), abi.OffGoSite, Reg(15))
	g.storeImm(rCtx, off("nativeCtx.jitLive"), 1)
	a.B(body)
	a.Bind(g.jitInL)
	a.Load(rCtx, Reg(0), abi.OffRegion)
	a.Store(rCtx, off("nativeCtx.jitLive"), ZR)
	a.Bind(body)
	a.MovRR(rK, Reg(0))
	a.Store(rCtx, off("nativeCtx.jitL"), rK)
	// The level the native context was given for, as amd64's.
	g.jitInFailL, g.jitRebindL, g.jitCheckedL = fail, a.NewLabel(), a.NewLabel()
	a.Load(rT, rK, abi.OffNative)
	a.Cbnz(rT, fail, true)
	a.Load(r8, rK, abi.OffCode)
	g.cmpMem(r8, rCtx, off("nativeCtx.jitCode"))
	a.BCond(NE, g.jitRebindL)
	// At the window, in the run and at the frame depth it had then, or
	// rebound to the level (jitRebind), as amd64's.
	a.Load(r8, rK, abi.OffLocals)
	g.cmpMem(r8, rCtx, off("nativeCtx.jitLocals"))
	a.BCond(NE, g.jitRebindL)
	a.Load(r8, rCtx, ncRT)
	a.Load(r9, r8, offRtFrameDepth)
	g.cmpMem(r9, rCtx, off("nativeCtx.jitFrom"))
	a.BCond(NE, g.jitRebindL)
	a.Load(r8, r8, rtRel(off("Runtime.jit")))
	a.Load(r9, r8, off("jitState.regRunAt"))
	g.cmpMem(r9, rCtx, off("nativeCtx.jitRunAt"))
	a.BCond(NE, g.jitRebindL)
	a.Bind(g.jitCheckedL)
	// The call's description: a call of a function, plain or a method's,
	// of the level's own code, of no more operands than the context holds.
	a.Load(r8, rK, abi.OffGoState)
	a.Cbz(r8, fail, true)
	// Of the level's own code, or of a callee it inlined, as amd64's.
	g.jitInlineL, g.jitInlineBackL = a.NewLabel(), a.NewLabel()
	a.Store(rCtx, scr(sSaved), ZR)
	a.Load(rT, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Inline)))
	a.Cbnz(rT, g.jitInlineL, true)
	a.Bind(g.jitInlineBackL)
	a.Load(r9, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.Ubfx(rW, r9, 0, 8)
	a.CmpImm(rW, int64(ssa.GoCall), false)
	a.BCond(NE, fail)
	a.Ubfx(rW, r9, uint8(abi.GoOpKindShift), 8)
	a.CmpImm(rW, abi.GoCallMethod, true)
	a.BCond(HI, fail)
	a.Store(rCtx, scr(sKind), rW)
	a.Ubfx(rD, r9, uint8(abi.GoOpArgcShift), 8)
	a.Store(rCtx, scr(sArgc), rD)
	a.AddImm(rC, rD, 2, true)
	a.CmpImm(rC, abi.MaxGoArgs, true)
	a.BCond(HI, fail)
	// The callee, as amd64's.
	a.AddLsl(rC, rK, rW, 4)
	a.AddImm(rC, rC, int64(abi.OffGoArgs), true)
	a.Store(rCtx, scr(sV1), rC)
	a.Load(r9, rC, 0)
	g.cmpMem(r9, rCtx, ncObjBits)
	a.BCond(NE, fail)
	a.Load(rS, rC, 8)
	a.LoadU16(rD, rS, offObjFlags)
	a.TstImm(rD, uint64(objHasData), false)
	a.BCond(EQ, fail)
	a.Load(rD, rS, sizeObj+offExtData)
	g.cmpMem(rD, rCtx, ncFuncT)
	a.BCond(NE, fail)
	a.Load(rD, rS, sizeObj+offExtData+8)
	a.LoadU8(r8, rD, offFDBound)
	a.Cbnz(r8, fail, false)
	a.Load(rT, rD, off("funcData.extra"))
	a.Cbnz(rT, fail, true)
	a.Load(rC, rD, offFdClosure)
	a.Cbz(rC, fail, true)
	a.Store(rCtx, scr(sV0), rC)
	a.Load(rS, rCtx, ncRT)
	a.Load(r8, rC, offClRealm)
	g.cmpMem(r8, rS, rtRel(off("Runtime.Realm")))
	a.BCond(NE, fail)
	a.Load(r8, rC, offClCode)
	g.addMem(r8, rCtx, ncCCBase)
	a.LoadU8(rD, r8, offCCJITEnters)
	a.Cbnz(rD, fail, false)
	a.Load(r9, r8, offCCReg)
	a.Cbz(r9, fail, true)
	a.LoadU8(rD, r9, off("regCode.jitIn"))
	a.Cbz(rD, fail, false)
	a.Load(rT, r8, ccRel(off("closureCode.regTyped")))
	a.Cbnz(rT, fail, true)
	a.LoadU8(rD, r8, ccRel(off("closureCode.asmTried")))
	a.Cbz(rD, fail, false)
	// Learned by Go as its native callers' callee, as amd64's.
	a.LoadU8(rD, r8, ccRel(off("closureCode.jitInKnown")))
	a.Cbz(rD, fail, false)
	// A function Go has made the call of here, as amd64's.
	seen := a.NewLabel()
	a.Load(rD, rC, off("closure.fn"))
	a.Load(rJ, rK, abi.OffGoState)
	at := int32(unsafe.Offsetof(abi.GoCallState{}.JITInSeen))
	n := int32(len(abi.GoCallState{}.JITInSeen))
	for k := range n {
		g.cmpMem(rD, rJ, at+8*k)
		a.BCond(EQ, seen)
	}
	// abi.JITInAny, all ones.
	a.Load(rT, rJ, at+8*(n-1))
	a.CmpImm(rT, -1, true)
	a.BCond(NE, fail)
	a.Bind(seen)
	a.Store(rCtx, scr(sRC), r9)
	// A method's call of a function that coerces its this, of an object
	// alone.
	thisOK := a.NewLabel()
	a.Load(rT, rCtx, scr(sKind))
	a.Cbz(rT, thisOK, true)
	a.LoadU8(rD, r9, off("regCode.coerceThis"))
	a.Cbz(rD, thisOK, false)
	a.Load(rD, rK, abi.OffGoArgs)
	g.cmpMem(rD, rCtx, ncObjBits)
	a.BCond(NE, fail)
	a.Bind(thisOK)
	// No frame of the handlers' above the level's, room, a frame, no
	// interrupt due, as amd64's.
	g.cmpMemImm(rCtx, ncDepth, 0)
	a.BCond(NE, fail)
	a.Load(rD, rS, offRtStackTop)
	a.AddImm(rD, rD, 2, true)
	a.Store(rCtx, scr(sBase), rD)
	a.LoadS32(r8, r9, offRCNumRegs)
	a.Op(Add, r8, r8, rD, true)
	g.cmpMem(r8, rS, offRtStack+8)
	a.BCond(HI, fail)
	// The depth its frame is made at, as amd64's.
	a.Load(rD, rCtx, off("nativeCtx.jitDepth"))
	g.addMem(rD, rCtx, scr(sSaved))
	g.cmpMem(rD, rS, offRtMaxFrames)
	a.BCond(GE, fail)
	g.cmpMemImm(rS, offRtInterrupt, 1)
	a.BCond(LE, fail)
	a.Load(rT, rS, offRtFrameBase)
	a.Op(Sub, rD, rD, rT, true)
	g.cmpMem(rD, rS, offRtCur+8)
	a.BCond(HS, fail)
	g.jitSetUp()
	// The callee's window, as amd64's.
	a.Load(rD, rCtx, scr(sBase))
	a.Load(rT, r9, offRtStack)
	a.AddLsl(rD, rT, rD, 4)
	a.Store(rCtx, scr(sWin), rD)
	g.jitCopy(0, func() { a.Load(rC, rCtx, scr(sV1)) })
	ownThis, thisDone, undef := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(rT, rCtx, scr(sKind))
	a.Cbnz(rT, ownThis, true)
	a.Load(r8, rCtx, scr(sRC))
	a.LoadU8(rD, r8, off("regCode.coerceThis"))
	a.Cbz(rD, undef, false)
	g.jitCopy(1, func() {
		a.Load(rC, rCtx, ncRT)
		a.Load(rC, rC, rtRel(off("Runtime.Realm")))
		a.AddImm(rC, rC, int64(off("Realm.globalThis")), true)
	})
	a.B(thisDone)
	a.Bind(undef)
	a.Load(rW, rCtx, scr(sWin))
	a.Load(r8, rCtx, ncUndef)
	a.Store(rW, 16, r8)
	a.AddImm(rW, rW, 24, true)
	a.MovImm(rC, 0)
	g.ptrTo()
	a.B(thisDone)
	a.Bind(ownThis)
	g.jitCopy(1, func() {
		a.Load(rC, rCtx, off("nativeCtx.jitL"))
		a.AddImm(rC, rC, int64(abi.OffGoArgs), true)
	})
	a.Bind(thisDone)
	loop, done, next := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(r8, rCtx, scr(sRC))
	a.LoadS32(rC, r8, offRCParams)
	a.Load(rD, rCtx, scr(sArgc))
	a.Cmp(rD, rC, true)
	a.BCond(LE, loop)
	a.MovRR(rD, rC)
	a.Bind(loop)
	a.Store(rCtx, scr(sEnd), rD)
	a.Store(rCtx, scr(sI), ZR)
	a.Bind(next)
	a.Load(rD, rCtx, scr(sI))
	g.cmpMem(rD, rCtx, scr(sEnd))
	a.BCond(GE, done)
	g.jitCopyAt(func() {
		a.Load(rC, rCtx, scr(sV1))
		a.Load(rD, rCtx, scr(sI))
		a.AddLsl(rC, rC, rD, 4)
		a.AddImm(rC, rC, 16, true)
	}, func() {
		a.Load(rD, rCtx, scr(sI))
		a.Load(rW, rCtx, scr(sWin))
		a.AddLsl(rW, rW, rD, 4)
		a.AddImm(rW, rW, 32, true)
	})
	g.incMem(rCtx, scr(sI), 1)
	a.B(next)
	a.Bind(done)
	// The entry the frame is made from, as amd64's.
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offECl), true)
	a.Load(rC, rCtx, scr(sV0))
	g.ptrTo()
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offERC), true)
	a.Load(rC, rCtx, scr(sRC))
	g.ptrTo()
	// enter's inputs: rC the entry, rS the window, r9 the kind, rW an
	// instruction word with the argument count.
	a.AddImm(rC, rCtx, int64(off("nativeCtx.jitE")), true)
	a.Load(rS, rCtx, scr(sWin))
	a.MovImm(r9, uint64(regCallEnter))
	a.Load(rW, rCtx, scr(sArgc))
	a.ShiftImm(Lsl, rW, rW, 8, true)
	g.jitting, g.entFast = true, true
	g.enter(enterCall, failN)
	g.jitting, g.entFast = false, false
	for len(g.calls) != 0 || len(g.near) != 0 {
		fs := append(g.near, g.calls...)
		g.near, g.calls = nil, nil
		for _, f := range fs {
			f()
		}
	}
	// What enter leaves to Go, before the callee's frame is made, and
	// anything the checks refuse: the call of Go, x0 the level's context.
	for _, l := range g.exits {
		a.Bind(l)
	}
	g.exits = nil
	a.Bind(failN)
	g.jitRestore()
	live := a.NewLabel()
	a.Bind(fail)
	a.Load(Reg(0), rCtx, off("nativeCtx.jitL"))
	g.cmpMemImm(rCtx, off("nativeCtx.jitLive"), 0)
	a.BCond(NE, live)
	a.Load(rJ, rCtx, off("nativeCtx.jitFail"))
	a.Br(rJ)
	a.Bind(live)
	a.Load(Reg(17), Reg(0), abi.OffGoState)
	a.Load(Reg(15), Reg(0), abi.OffGoResume)
	a.Load(rJ, rCtx, off("nativeCtx.jitGoFast"))
	a.Br(rJ)
}

// jitSetUp is amd64's: rCtx the native context, rK the level's context;
// r9 the runtime after it.
func (g *armGen) jitSetUp() {
	a := g.a
	// On: the frame depth, the next free context, the level in a region
	// and the stack's top, as amd64's.
	a.Load(r9, rCtx, ncRT)
	a.Load(rT, r9, offRtFrameDepth)
	a.Store(rCtx, off("nativeCtx.jitDepth0"), rT)
	a.Load(rT, rCtx, off("nativeCtx.jitDepth"))
	a.Load(rC, rCtx, scr(sSaved))
	a.Op(Add, rT, rT, rC, true)
	a.Store(r9, offRtFrameDepth, rT)
	// The depth below which Go makes the frames below the callee's, as
	// amd64's.
	lazyOK := a.NewLabel()
	a.Load(rC, r9, rtRel(off("Runtime.jitLazyTop")))
	a.Store(rCtx, off("nativeCtx.jitLazy0"), rC)
	a.Load(r8, rCtx, off("nativeCtx.jitFrom"))
	a.Cmp(rT, r8, true)
	a.BCond(EQ, lazyOK)
	a.Cmp(rT, rC, true)
	a.BCond(LE, lazyOK)
	a.Store(r9, rtRel(off("Runtime.jitLazyTop")), rT)
	a.Bind(lazyOK)
	a.Load(r8, r9, rtRel(off("Runtime.jit")))
	a.Load(rT, r8, off("jitState.ctxTop"))
	a.Store(rCtx, off("nativeCtx.jitTop0"), rT)
	a.Load(rT, rK, abi.OffLevel)
	a.AddImm(rT, rT, 1, true)
	a.Store(r8, off("jitState.ctxTop"), rT)
	a.Load(rT, r8, off("jitState.jitInL"))
	a.Store(rCtx, off("nativeCtx.jitPrevL"), rT)
	a.Store(r8, off("jitState.jitInL"), rK)
	a.Load(rT, rCtx, scr(sBase))
	a.SubsImm(rT, rT, 2, true)
	a.Store(rCtx, ncBaseTop, rT)
	// The level's frame the top frame again, from the base state; rIP its
	// call, the pinned registers the context's.
	a.Load(rD, rCtx, ncSt)
	a.Load(rRegs, rD, offStRegs)
	a.Store(rCtx, ncRegs, rRegs)
	a.Load(r8, rD, offStC)
	a.Store(rCtx, ncRC, r8)
	a.Load(rW, r8, offRCCode)
	a.Store(rCtx, ncCodeBase, rW)
	a.Load(rS, rD, offStF)
	a.Store(rCtx, ncNF, rS)
	// The closure the state's, as amd64's.
	a.Load(rC, rD, offStCl)
	a.Store(rCtx, ncCl, rC)
	a.Load(rC, rC, offClCode)
	g.addMem(rC, rCtx, ncCCBase)
	a.Store(rCtx, ncCC, rC)
	a.Load(rIC, rC, offCCIC)
	a.Store(rCtx, ncIC, rIC)
	a.Load(rC, rK, abi.OffGoState)
	a.LoadU32(rIP, rC, int32(unsafe.Offsetof(abi.GoCallState{}.PC)))
	a.AddLsl(rIP, rW, rIP, 3)
	a.Store(rCtx, ncIP, rIP)
	a.Load(r9, rCtx, ncRT)
	a.Load(rBud, r9, offRtBackEdges)
	a.Store(rCtx, ncBudget, rBud)
	a.Load(rTab, rCtx, ncTable)
	a.Load(rTag, rCtx, ncTagBase)
	a.Load(rWB, rCtx, ncWB)
	a.LoadU8(rWB, rWB, 0)
}

// jitRestore is amd64's; it uses r8 and rC.
func (g *armGen) jitRestore() {
	a := g.a
	a.Load(r8, rCtx, ncRT)
	a.Load(rC, rCtx, off("nativeCtx.jitDepth0"))
	a.Store(r8, offRtFrameDepth, rC)
	a.Load(rC, rCtx, off("nativeCtx.jitLazy0"))
	a.Store(r8, rtRel(off("Runtime.jitLazyTop")), rC)
	a.Load(r8, r8, rtRel(off("Runtime.jit")))
	a.Load(rC, rCtx, off("nativeCtx.jitTop0"))
	a.Store(r8, off("jitState.ctxTop"), rC)
	a.Load(rC, rCtx, off("nativeCtx.jitPrevL"))
	a.Store(r8, off("jitState.jitInL"), rC)
}

// jitCopy and jitCopyAt are amd64's: the operand whose address src puts in
// rC to the register whose address dst puts in rW.
func (g *armGen) jitCopy(r int32, src func()) {
	a := g.a
	g.jitCopyAt(src, func() {
		a.Load(rW, rCtx, scr(sWin))
		a.AddImm(rW, rW, int64(16*r), true)
	})
}

func (g *armGen) jitCopyAt(src, dst func()) {
	a := g.a
	dst()
	a.MovRR(r8, rW)
	src()
	a.Load(r9, rC, 0)
	a.Store(r8, 0, r9)
	a.Load(rC, rC, 8)
	a.AddImm(rW, r8, 8, true)
	g.ptrTo()
}

// jitEnter is amd64's.
func (g *armGen) jitEnter() {
	g.jitMark()
	// The callee's tier, as amd64's.
	a := g.a
	noCode := a.NewLabel()
	a.Load(rTab, rCtx, off("nativeCtx.disp"))
	a.Load(rTab, rTab, off("nativeTable.addr"))
	a.Load(rJ, rCtx, ncCC)
	a.Load(rJ, rJ, ccRel(off("closureCode.jitBLEntry")))
	a.Cbz(rJ, noCode, true)
	a.Load(rTab, rTab, 8*int32(blSlotBL()))
	a.Store(rCtx, ncTable, rTab)
	a.Br(rJ)
	a.Bind(noCode)
	a.Store(rCtx, ncTable, rTab)
	g.dispatch()
}

// jitMark is amd64's.
func (g *armGen) jitMark() {
	a := g.a
	a.Load(rD, rCtx, off("nativeCtx.jitL"))
	a.MovImm(rT, uint64(abi.ExitNative))
	a.Store(rD, abi.OffExitKind, rT)
	if g.callCount != 0 {
		g.incMem(rCtx, g.callCount, 1)
	} else {
		g.incMem(rCtx, off("nativeCtx.jitIns"), 1)
	}
}

// jitBack is amd64's: x0 the level's context at its GoResume.
func (g *armGen) jitBack() {
	a := g.a
	a.Bind(g.jitBackL)
	a.Load(r9, rCtx, ncRT)
	a.Store(r9, offRtBackEdges, rBud)
	a.Store(rCtx, ncBudget, rBud)
	a.Load(rC, rCtx, ncBaseTop)
	a.Store(r9, offRtStackTop, rC)
	g.jitRestore()
	a.Load(rD, rCtx, off("nativeCtx.jitL"))
	a.Load(r8, rD, abi.OffGoState)
	a.Load(r8, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	a.AddLsl(rW, rD, r8, 4)
	a.AddImm(rW, rW, int64(abi.OffKeep), true)
	a.Load(rC, rCtx, scr(sV0))
	a.Store(rW, 0, rC)
	a.AddImm(rW, rW, 8, true)
	a.Load(rC, rCtx, scr(sV1))
	g.ptrTo()
	a.Load(rD, rCtx, off("nativeCtx.jitL"))
	a.Load(rC, rD, abi.OffGoState)
	a.Store(rD, abi.OffGoLast, rC)
	a.Store(rD, abi.OffGoState, ZR)
	a.Store(rD, abi.OffGoStatus, ZR)
	a.Store(rD, abi.OffExitKind, ZR)
	a.MovRR(Reg(0), rD)
	a.Load(rJ, Reg(0), abi.OffGoResume)
	a.Br(rJ)
}

// jitOut is amd64's.
func (g *armGen) jitOut() {
	a := g.a
	a.Bind(g.jitOutL)
	g.storeImm(rCtx, ncRetDone, 4)
	a.Store(rCtx, ncIP, rIP)
	a.Store(rCtx, ncBudget, rBud)
	a.Ret()
}

// jitRebind is amd64's: rCtx the native context, rK the level's context.
func (g *armGen) jitRebind() {
	a := g.a
	fail := g.jitInFailL
	nested, haveCl := a.NewLabel(), a.NewLabel()
	a.Bind(g.jitRebindL)
	g.cmpMemImm(rCtx, ncDepth, 0)
	a.BCond(NE, fail)
	a.Load(r8, rCtx, ncRT)
	a.Load(r9, r8, rtRel(off("Runtime.jit")))
	// The run's root context, rW; the level, rC, its or past.
	a.Load(rW, r9, off("jitState.regRunAt"))
	a.Cbz(rW, fail, true)
	a.SubsImm(rW, rW, 1, true)
	a.Load(rC, rK, abi.OffLevel)
	a.Cmp(rC, rW, true)
	a.BCond(LO, fail)
	// The run's frame the runtime's top frame.
	a.Load(rD, r8, offRtFrameDepth)
	a.Store(rCtx, scr(sV0), rD)
	g.frameSlot(rS, rD, fail)
	g.cmpMem(rW, r9, off("jitState.regRuns")+8)
	a.BCond(HS, fail)
	a.MovImm(rT, uint64(size("jitRegRun")))
	a.Mul(rJ, rW, rT)
	g.addMem(rJ, r9, off("jitState.regRuns"))
	g.cmpMem(rS, rJ, off("jitRegRun.f"))
	a.BCond(NE, fail)
	// The level's frame's depth past it (vm's jitInLevelDepth), and its
	// slot.
	a.Load(rD, rCtx, scr(sV0))
	a.Op(Add, rD, rD, rC, true)
	a.Op(Sub, rD, rD, rW, true)
	// A native callee's level a built-in's loop calls -- the context
	// below it its caller's, not an inlined callee's (LiveSkip) past the
	// run's, and in a loop (its Loop) -- has the built-in's frame below
	// its own (vm's jitInLoopBelow): one more.
	depth, loopFrame := a.NewLabel(), a.NewLabel()
	a.Cmp(rC, rW, true)
	a.BCond(EQ, depth)
	a.Load(rT, r9, off("jitState.ssaCtxs"))
	a.SubsImm(rS, rC, 1, true)
	a.LoadIdx(rT, rT, rS, true)
	a.Load(rS, rT, abi.OffLoop)
	a.Cbz(rS, depth, true)
	a.Load(rS, rT, abi.OffLive)
	a.CmpImm(rS, abi.LiveSkip, true)
	a.BCond(NE, loopFrame)
	a.CmpImm(rC, 1, true)
	a.BCond(NE, depth)
	a.Bind(loopFrame)
	a.AddImm(rD, rD, 1, true)
	a.Bind(depth)
	a.Store(rCtx, scr(sV1), rD)
	g.frameSlot(rS, rD, fail)
	a.Store(rCtx, scr(sWin), rS)
	a.Cmp(rC, rW, true)
	a.BCond(NE, nested)
	// The run's own level.
	a.Load(rT, rK, abi.OffReturnTo)
	a.Cbnz(rT, fail, true)
	a.LoadU8(rT, rJ, off("jitRegRun.given"))
	a.Cbnz(rT, fail, false)
	a.Load(rT, rJ, off("jitRegRun.own"))
	a.Cbnz(rT, fail, true)
	a.Load(rD, rS, off("frame.cl"))
	a.B(haveCl)
	// A native callee's level.
	a.Bind(nested)
	a.LoadU8(rT, r9, off("jitState.regGens"))
	a.Cbnz(rT, fail, false)
	a.Load(rT, rK, abi.OffReturnTo)
	a.Cbz(rT, fail, true)
	a.Load(rD, rK, abi.OffClosure)
	a.Bind(haveCl)
	a.Cbz(rD, fail, true)
	a.Store(rCtx, scr(sRC), rD)
	// The closure's register code: the state's, or of other code none Go's
	// attach refuses, as amd64's.
	same := a.NewLabel()
	a.Load(r8, rD, offClCode)
	g.addMem(r8, rCtx, ncCCBase)
	a.Load(r8, r8, offCCReg)
	a.Load(rJ, rCtx, ncSt)
	g.cmpMem(r8, rJ, offStC)
	a.BCond(EQ, same)
	a.Cbz(r8, fail, true)
	a.LoadU8(rT, r8, off("regCode.typed"))
	a.Cbnz(rT, fail, false)
	a.Load(rT, rD, off("closure.fn"))
	a.LoadU8(rT, rT, off("Function.HasTailCall"))
	a.Cbnz(rT, fail, false)
	a.Bind(same)
	// What jitIn checks, integers.
	a.Load(rT, rK, abi.OffCode)
	a.Store(rCtx, off("nativeCtx.jitCode"), rT)
	a.Load(rT, rK, abi.OffLocals)
	a.Store(rCtx, off("nativeCtx.jitLocals"), rT)
	a.Load(rT, rCtx, scr(sV0))
	a.Store(rCtx, off("nativeCtx.jitFrom"), rT)
	a.Load(rT, r9, off("jitState.regRunAt"))
	a.Store(rCtx, off("nativeCtx.jitRunAt"), rT)
	a.Load(rT, rCtx, scr(sV1))
	a.Store(rCtx, off("nativeCtx.jitDepth"), rT)
	a.Load(r8, rCtx, ncRT)
	a.Load(rT, rK, abi.OffLocals)
	a.Load(rD, r8, offRtStack)
	a.Op(Sub, rT, rT, rD, true)
	a.ShiftImm(Lsr, rT, rT, 4, true)
	a.Store(rJ, off("regState.wb"), rT)
	g.incMem(r9, off("jitState.jitInRebinds"), 1)
	// Its registers, frame and closure, through the barrier.
	a.Load(rWB, rCtx, ncWB)
	a.LoadU8(rWB, rWB, 0)
	for _, f := range []struct {
		at  int32
		val func()
	}{
		{offStRegs, func() {
			a.Load(rC, rCtx, off("nativeCtx.jitL"))
			a.Load(rC, rC, abi.OffLocals)
		}},
		{offStF, func() { a.Load(rC, rCtx, scr(sWin)) }},
		{offStCl, func() { a.Load(rC, rCtx, scr(sRC)) }},
		{offStC, func() {
			a.Load(rC, rCtx, scr(sRC))
			a.Load(rC, rC, offClCode)
			g.addMem(rC, rCtx, ncCCBase)
			a.Load(rC, rC, offCCReg)
		}},
	} {
		a.Load(rW, rCtx, ncSt)
		a.AddImm(rW, rW, int64(f.at), true)
		f.val()
		g.ptrTo()
	}
	a.Load(rK, rCtx, off("nativeCtx.jitL"))
	a.B(g.jitCheckedL)
}

// jitInline is amd64's: r8 the call's state, rK the level's context.
func (g *armGen) jitInline() {
	a := g.a
	fail := g.jitInFailL
	a.Bind(g.jitInlineL)
	a.Load(rC, rK, abi.OffCallState)
	a.Cbz(rC, fail, true)
	a.LoadU16(rW, rC, int32(unsafe.Offsetof(abi.CallState{}.InlineN)))
	a.Cbz(rW, fail, true)
	a.LoadU32(rD, rC, int32(unsafe.Offsetof(abi.CallState{}.InlineAt)))
	a.Op(Add, rD, rD, rW, true)
	a.SubsImm(rD, rD, 1, true)
	a.MovImm(rT, uint64(unsafe.Sizeof(abi.ExitInline{})))
	a.Mul(rD, rD, rT)
	a.Load(rS, rC, int32(unsafe.Offsetof(abi.CallState{}.Frame)))
	g.addMem(rD, rS, int32(unsafe.Offsetof(abi.ExitFrame{}.Inlines)))
	a.Load(rS, rD, int32(unsafe.Offsetof(abi.ExitInline{}.Closure)))
	g.cmpMem(rS, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Inline)))
	a.BCond(NE, fail)
	a.LoadU32(rS, r8, int32(unsafe.Offsetof(abi.GoCallState{}.InlinePC)))
	g.cmpMem(rS, rD, int32(unsafe.Offsetof(abi.ExitInline{}.PC)))
	a.BCond(NE, fail)
	a.Store(rCtx, scr(sSaved), rW)
	a.B(g.jitInlineBackL)
}

// frameSlot puts in dst the address of the frame at depth-1, depth in
// depth, in the frames' block at hand -- r8 the runtime -- going to fail
// where it is past it. rT is its scratch.
func (g *armGen) frameSlot(dst, depth Reg, fail Label) {
	a := g.a
	a.SubsImm(dst, depth, 1, true)
	a.Load(rT, r8, offRtFrameBase)
	a.Op(Sub, dst, dst, rT, true)
	a.Load(rT, r8, offRtCur+8)
	a.Cmp(dst, rT, true)
	a.BCond(HS, fail)
	a.MovImm(rT, uint64(size("frame")))
	a.Mul(dst, dst, rT)
	a.Load(rT, r8, offRtCur)
	a.Op(Add, dst, dst, rT, true)
}

// bridgeARM64 is bridgeAMD64's.
func bridgeARM64(a *Asm, v *variant) (late func(), set func(b *block)) {
	g := &armGen{a: a, v: v}
	g.bridgeCheckL, g.bridgeInL, g.adapter = a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.jitInL, g.jitInFastL, g.jitBackL, g.jitOutL = a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.bridgeCheck()
	g.bridgeIn()
	g.bridgeAdapter()
	g.jitIn()
	g.jitBack()
	g.jitOut()
	g.cmpL = a.NewLabel()
	return func() { g.jitRebind(); g.jitInline(); g.jitCompare() }, func(b *block) {
		b.bridgeCheck, b.bridgeIn = a.Offset(g.bridgeCheckL), a.Offset(g.bridgeInL)
		b.jitIn, b.jitOut, b.jitInFast = a.Offset(g.jitInL), a.Offset(g.jitOutL), a.Offset(g.jitInFastL)
		b.cmp = a.Offset(g.cmpL)
	}
}
