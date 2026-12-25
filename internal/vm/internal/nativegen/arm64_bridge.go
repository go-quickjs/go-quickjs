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
		inPlaceAt := a.NewLabel()
		a.Bind(copyAt)
		a.CmpImm(rD, 2, false)
		a.BCond(EQ, inPlaceAt)
		g.bridging = true
		g.enter(mode, copyAt)
		g.bridging = false
		// A callee the check runs in place, as amd64's.
		a.Bind(inPlaceAt)
		g.inPlace = true
		g.enter(mode, inPlaceAt)
		g.inPlace = false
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
	// The code's entry word, as amd64's.
	a.Load(rT, rD, off("jitRegEntry.bridgeWord"))
	a.Cbz(rT, fail, true)
	a.Load(rS, rCtx, ncRT)
	a.LoadU8(rT, rS, rtRel(off("Runtime.jitEnabled")))
	a.Cbz(rT, fail, false)
	a.Load(r9, rS, rtRel(off("Runtime.jit")))
	// Room on the bridge stack for the level's entry, as amd64's.
	a.Load(rW, r9, off("jitState.bridges")+8)
	a.Load(rC, r9, off("jitState.bridges")+16)
	a.Cmp(rW, rC, true)
	a.BCond(HS, fail)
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
	// As amd64's: room past the window for the callee's frame, its
	// registers and what any compile lays past them.
	a.Load(rW, rCtx, scr(sWin))
	a.Load(rT, rS, offRtStack)
	a.Op(Sub, rW, rW, rT, true)
	a.ShiftImm(Lsr, rW, rW, 4, true)
	a.Load(rT, rCtx, scr(sE))
	a.Load(rT, rT, offERC)
	a.LoadS32(rT, rT, offRCNumRegs)
	a.Op(Add, rW, rW, rT, true)
	a.Load(rT, r9, off("jitState.regRoom"))
	a.Op(Add, rW, rW, rT, true)
	g.cmpMem(rW, rS, offRtStack+8)
	a.BCond(HI, fail)
	a.Load(rT, r9, off("jitState.ssaSharedFrom"))
	a.Cmp(r8, rT, true)
	a.BCond(LT, fail)
	a.Load(rW, rS, offRtStack)
	a.Load(rT, r9, off("jitState.ssaShared")+off("jitShared.stackBase"))
	a.Cmp(rW, rT, true)
	a.BCond(NE, fail)
	// The callee's scope, as amd64's: by its realm where it has no
	// environment of its own.
	shared := a.NewLabel()
	a.Load(rC, rCtx, scr(sE))
	a.Load(rC, rC, offECl)
	a.Load(rW, rC, offClCode)
	a.Load(rW, rW, off("closureCode.env"))
	a.Cbnz(rW, scope, true)
	a.Load(rW, rC, off("closure.realm"))
	a.Load(rT, r9, off("jitState.ssaShared")+off("jitShared.realm"))
	a.Cmp(rW, rT, true)
	a.BCond(NE, fail)
	a.B(shared)
	a.Bind(scope)
	a.Load(rT, r9, off("jitState.ssaShared")+off("jitShared.global"))
	a.Cmp(rW, rT, true)
	a.BCond(NE, fail)
	a.Bind(shared)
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

// inPlaceIn is amd64's: the in-place copy's end, the call counted, the
// callee's first instruction dispatched.
func (g *armGen) inPlaceIn() {
	a := g.a
	uncounted := a.NewLabel()
	a.Load(r8, rCtx, off("nativeCtx.inPlace"))
	a.Store(rCtx, off("nativeCtx.inPlace"), ZR)
	a.CmpImm(r8, 1, true)
	a.BCond(EQ, uncounted)
	g.incMem(r8, 0, 1)
	a.Bind(uncounted)
	g.dispatch()
}

// bridgeIn is amd64's: rRegs the callee's window, below which enter's
// copy wrote the frame record, whose continuation the level returns to.
func (g *armGen) bridgeIn() {
	a := g.a
	same, changed := a.NewLabel(), a.NewLabel()
	a.Bind(g.bridgeInL)
	a.Load(rS, rCtx, ncRT)
	a.Load(r9, rS, rtRel(off("Runtime.jit")))
	a.Load(r8, r9, off("jitState.ctxTop"))
	a.Load(rC, r9, off("jitState.ssaCtxs"))
	a.LoadIdx(rD, rC, r8, true)
	g.incMem(r9, off("jitState.bridged"), 1)
	g.incMem(r9, off("jitState.bridgeIns"), 1)
	// Its entry on the bridge stack pushed, as amd64's: what enter's copy
	// said of the level, its closure, the budget it begins with and its
	// window's index.
	a.Load(rT, r9, off("jitState.bridges")+8)
	a.AddImm(rC, rT, 1, true)
	a.Store(r9, off("jitState.bridges")+8, rC)
	a.Load(rW, r9, off("jitState.bridges"))
	a.AddLsl(rW, rW, rT, 6)
	a.Load(rC, rCtx, off("nativeCtx.levelKept"))
	a.Store(rW, off("jitBridgeEntry.kept"), rC)
	a.Load(rC, rCtx, off("nativeCtx.levelCtor"))
	a.Store(rW, off("jitBridgeEntry.ctor"), rC)
	a.Store(rW, off("jitBridgeEntry.framed"), ZR)
	a.Store(rW, off("jitBridgeEntry.edges"), rBud)
	a.Load(rC, rCtx, scr(sBase))
	a.Store(rW, off("jitBridgeEntry.base"), rC)
	a.Load(rC, rCtx, scr(sE))
	a.Load(rC, rC, offECl)
	a.Load(rC, rC, offClCode)
	g.addMem(rC, rCtx, ncCCBase)
	a.Load(rC, rC, ccRel(off("closureCode.jitReg")))
	a.Store(rW, off("jitBridgeEntry.e"), rC)
	a.Store(rW, off("jitBridgeEntry.nc"), rCtx)
	a.Store(rW, off("jitBridgeEntry.slot"), r8)
	a.Store(rD, abi.OffNative, rCtx)
	a.Store(rCtx, off("nativeCtx.jitCtx"), rD)
	a.Store(rCtx, off("nativeCtx.jitEdges"), rBud)
	a.Store(rS, offRtBackEdges, rBud)
	g.storeImm(rCtx, ncRetDone, 3)
	a.AddImm(rC, r8, 1, true)
	a.Store(r9, off("jitState.ctxTop"), rC)
	a.Load(rC, rCtx, scr(sBase))
	a.Store(rS, offRtStackTop, rC)
	// The bounds, as amd64's, at the depth the level's own frame makes:
	// rC LevelLimit, rW TailLevel, made only where the level or that depth
	// is not the bridge's last (boundsKey).
	compute := a.NewLabel()
	key := off("jitState.boundsKey")
	a.Load(rK, rS, offRtFrameDepth)
	a.AddImm(rK, rK, 1, true)
	a.Load(rW, r9, key+8)
	a.Cmp(rK, rW, true)
	a.BCond(NE, compute)
	a.Load(rW, r9, key)
	a.Cmp(r8, rW, true)
	a.BCond(EQ, same)
	a.Bind(compute)
	a.Store(r9, key, r8)
	a.Store(r9, key+8, rK)
	a.Load(rC, rS, offRtMaxFrames)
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
	// context holds, from the argument stack at the scratch's sKa, as
	// amd64's.
	noArgs, copyArg, fits := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(r8, rCtx, scr(sRC))
	a.LoadU8(rT, r8, offRCArgs)
	a.Cbz(rT, noArgs, false)
	a.Load(rC, rCtx, off("nativeCtx.levelKept"))
	a.AddImm(rC, rC, -1, true)
	a.Store(rD, abi.OffArgc, rC)
	a.CmpImm(rC, abi.MaxGoArgs, true)
	a.BCond(LS, fits)
	a.MovImm(rC, abi.MaxGoArgs)
	a.Bind(fits)
	a.Load(r8, rCtx, scr(sKa))
	a.ShiftImm(Lsl, r8, r8, 4, true)
	a.Load(rT, rS, offRtArgStack)
	a.Op(Add, r8, r8, rT, true)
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
	// mir's call registers: x0 the level's Prev, x15 the record's
	// continuation, x17 the closure, x16 the link; the callee from the
	// scratch's cache entry.
	a.Load(Reg(17), rCtx, scr(sE))
	a.Load(Reg(17), Reg(17), offECl)
	a.Load(rW, Reg(17), offClCode)
	g.addMem(rW, rCtx, ncCCBase)
	a.Load(rW, rW, ccRel(off("closureCode.jitReg")))
	a.Load(Reg(16), rW, off("jitRegEntry.in"))
	a.Load(rT, rW, off("jitRegEntry.inEntry"))
	// The callee's depth, as amd64's, in x12 until jumpWithDepth.
	a.Load(Reg(12), rCtx, ncRT)
	a.Load(Reg(12), Reg(12), offRtFrameDepth)
	a.AddImm(Reg(12), Reg(12), 1, true)
	a.ShiftImm(Lsl, Reg(12), Reg(12), abi.DepthShift, true)
	// As amd64's: the level's window's index and its mark in its context.
	a.Load(rW, rCtx, scr(sBase))
	a.Store(rD, abi.OffBase, rW)
	a.MovImm(rW, abi.LiveCall)
	a.Store(rD, abi.OffLive, rW)
	// As amd64's: TailFrame 1 for a call's frame that keeps no arguments,
	// not a construction's; FrameThis 0.
	keeps := a.NewLabel()
	a.Store(rD, abi.OffTailFrame, ZR)
	a.Store(rD, abi.OffFrameThis, ZR)
	a.Load(rW, rCtx, off("nativeCtx.levelKept"))
	a.Cbnz(rW, keeps, true)
	a.Load(rW, rCtx, off("nativeCtx.levelCtor"))
	a.Cbnz(rW, keeps, true)
	a.MovImm(rW, 1)
	a.Store(rD, abi.OffTailFrame, rW)
	a.Bind(keeps)
	a.MovRR(Reg(0), rD)
	a.Load(Reg(15), rRegs, recRet)
	// The record's own words in the registers the call entry writes them
	// from, as amd64's: x19 the call, x1 the caller's window, which the
	// entry's record writes leave as they are.
	a.Load(Reg(19), rRegs, recPC)
	a.Load(Reg(1), rRegs, recBase)
	g.jumpWithDepth(rT, Reg(12))
}

// armDepthReg is amd64's depthReg: mir's a64Depth, x20, the handlers'
// rRegs too, set by jumpWithDepth alone, in the instruction before its
// jump.
const armDepthReg = rRegs

// jumpWithDepth is amd64's.
func (g *armGen) jumpWithDepth(target, from Reg) {
	g.a.MovRR(armDepthReg, from)
	g.a.Br(target)
}

// levelEnd is amd64's: rD the level's context, rCtx the native context, r9
// where to go on, rRegs and rIP the caller's window and call, r8 the
// level's window, the value in the scratch's sV0 and sV1. It keeps rCtx,
// r8, r9, rRegs, rIP and x8 (blCont's way back).
func (g *armGen) levelEnd() {
	a := g.a
	a.Bind(g.levelEndL)
	a.Load(rS, rCtx, ncRT)
	a.Load(rC, rS, rtRel(off("Runtime.jit")))
	// Its entry on the bridge stack popped, rTag its address until
	// levelRegs, as amd64's.
	a.Load(rW, rC, off("jitState.bridges")+8)
	a.AddImm(rW, rW, -1, true)
	a.Store(rC, off("jitState.bridges")+8, rW)
	a.Load(rTag, rC, off("jitState.bridges"))
	a.AddLsl(rTag, rTag, rW, 6)
	a.Load(rW, rTag, off("jitBridgeEntry.slot"))
	a.Store(rC, off("jitState.ctxTop"), rW)
	a.Store(rD, abi.OffNative, ZR)
	// As amd64's: no native call's level in the context any more.
	a.Store(rD, abi.OffLive, ZR)
	g.incMem(rC, off("jitState.bridged"), -1)
	a.Store(rCtx, off("nativeCtx.jitCtx"), ZR)
	g.storeImm(rCtx, ncRetDone, 0)
	a.Load(rBud, rS, offRtBackEdges)
	none := a.NewLabel()
	a.Load(rC, rTag, off("jitBridgeEntry.e"))
	a.Cbz(rC, none, true)
	a.Load(rW, rTag, off("jitBridgeEntry.edges"))
	a.Op(Subs, rW, rW, rBud, true)
	a.BCond(LE, none)
	a.Load(rT, rC, off("jitRegEntry.loopMean"))
	a.Mul(rW, rW, rT)
	a.Load(rC, rC, off("jitRegEntry.life"))
	a.Cbz(rC, none, true)
	a.Load(rT, rC, off("jitEntry.bridgeWork"))
	a.Op(Add, rW, rW, rT, true)
	a.Store(rC, off("jitEntry.bridgeWork"), rW)
	a.Bind(none)
	// The arguments the level kept given back, and a construction's result
	// made, whether a call made its frame or not, as amd64's.
	noKept, notCtor, isObj := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(rC, rTag, off("jitBridgeEntry.kept"))
	a.Cbz(rC, noKept, true)
	a.Load(rT, rS, offRtArgStack+8)
	a.Op(Sub, rT, rT, rC, true)
	a.AddImm(rT, rT, 1, true)
	a.Store(rS, offRtArgStack+8, rT)
	a.Bind(noKept)
	a.Load(rT, rTag, off("jitBridgeEntry.ctor"))
	a.Cbz(rT, notCtor, true)
	a.Load(rC, rCtx, scr(sV0))
	g.cmpMem(rC, rCtx, ncObjBits)
	a.BCond(EQ, isObj)
	a.Load(rC, r8, 16)
	a.Store(rCtx, scr(sV0), rC)
	a.Load(rC, r8, 24)
	a.Store(rCtx, scr(sV1), rC)
	a.Bind(isObj)
	a.Bind(notCtor)
	// A level a call of which by the handlers made a frame of theirs: that
	// frame popped and on at the continuation's callerState, as amd64's.
	unframed, low := a.NewLabel(), a.NewLabel()
	a.Load(rT, rTag, off("jitBridgeEntry.framed"))
	a.Cbz(rT, unframed, true)
	a.Load(rW, rCtx, ncNF)
	a.Store8(rW, offFRegKind, ZR)
	a.Store(rW, offFArgs+8, ZR)
	g.incMem(rS, offRtFrameDepth, -1)
	a.Load(rC, rCtx, ncDepth)
	a.AddImm(rC, rC, -1, true)
	a.Store(rCtx, ncDepth, rC)
	a.Load(rT, rCtx, ncFramed)
	a.Cmp(rC, rT, true)
	a.BCond(GE, low)
	a.Store(rCtx, ncFramed, rC)
	a.Bind(low)
	g.storeImm(rCtx, ncTopOK, 0)
	g.levelRegs()
	a.Load(rJ, rCtx, scr(sI))
	a.Br(rJ)
	a.Bind(unframed)
	// The stack's top the caller's, as amd64's.
	base, top := a.NewLabel(), a.NewLabel()
	a.Load(rT, rCtx, ncDepth)
	a.Cbz(rT, base, true)
	a.Load(rW, rS, offRtStack)
	a.Op(Sub, rW, rRegs, rW, true)
	a.ShiftImm(Lsr, rW, rW, 4, true)
	a.Load(rC, rCtx, ncRC)
	a.LoadS32(rT, rC, offRCNumRegs)
	a.Op(Add, rW, rW, rT, true)
	a.B(top)
	a.Bind(base)
	a.Load(rW, rCtx, ncBaseTop)
	a.Bind(top)
	a.Store(rS, offRtStackTop, rW)
	a.Load(rIC, rCtx, ncIC)
	g.levelRegs()
	a.Br(r9)
}

// levelRegs reloads, after a level of optimized code, the registers the
// handlers keep that the code does not: the table, the tag base and the
// barrier's flag, as the bridge's return did (bridgeAdapter).
func (g *armGen) levelRegs() {
	a := g.a
	a.Load(rTab, rCtx, ncTable)
	a.Load(rTag, rCtx, ncTagBase)
	a.Load(rWB, rCtx, ncWB)
	a.LoadU8(rWB, rWB, 0)
}

// jitLevel is amd64's: x0 the level's context, which rK holds after it
// and x0 still, rCtx the native context, r9 the jitState; it uses rT, rJ,
// rC, rD, rS and r8.
func (g *armGen) jitLevel(failEarly Label) {
	a := g.a
	depthDone, depth, root := a.NewLabel(), a.NewLabel(), a.NewLabel()
	bridged, commit, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.MovRR(rK, Reg(0))
	a.Load(r9, rK, abi.OffRegion)
	// A level the bridge entered on top, as amd64's (bridgedTop): rJ its
	// entry.
	{
		none := a.NewLabel()
		a.Load(rJ, r9, off("jitState.bridges")+8)
		a.Cbz(rJ, none, true)
		a.Load(rC, r9, off("jitState.bridges"))
		a.AddLsl(rJ, rC, rJ, 6)
		a.AddImm(rJ, rJ, -int64(size("jitBridgeEntry")), true)
		a.Load(rC, rJ, off("jitBridgeEntry.slot"))
		a.Load(rT, r9, off("jitState.regRunAt"))
		a.Cmp(rC, rT, true)
		a.BCond(HS, bridged)
		a.Bind(none)
	}
	a.Load(rCtx, r9, off("jitState.inNC"))
	a.Cbz(rCtx, failEarly, true)
	a.Load(rT, r9, off("jitState.bridged"))
	a.Cbnz(rT, failEarly, true)
	// The run's root context, rJ; the level, rC.
	a.Load(rJ, r9, off("jitState.regRunAt"))
	a.Cbz(rJ, failEarly, true)
	a.SubsImm(rJ, rJ, 1, true)
	a.Load(rC, rK, abi.OffLevel)
	a.Load(r8, rCtx, ncRT)
	a.Load(rD, r8, offRtFrameDepth)
	a.Cmp(rC, rJ, true)
	a.BCond(NE, failEarly)
	// The run's own level, as amd64's: its window the context's Base's.
	g.ownWindow(rS, rT)
	a.BCond(EQ, root)
	// A native callee's level on top, as amd64's.
	g.jitLevelGens(failEarly)
	// Its closure, its frame's core's, as amd64's: r8 the runtime again.
	a.Load(r8, rCtx, ncRT)
	g.levelEndAt(rS, rT, r8)
	// Its depth, its core's, as amd64's.
	a.Load(rD, rS, coreNum)
	a.ShiftImm(Lsr, rD, rD, abi.DepthShift, true)
	a.Load(rS, rS, coreRef)
	a.Cbz(rS, failEarly, true)
	a.Load(rS, rS, offClCode)
	g.addMem(rS, rCtx, ncCCBase)
	a.Load(rS, rS, offCCReg)
	a.Cbz(rS, failEarly, true)
	a.LoadU8(rT, rS, off("regCode.typed"))
	a.Cbnz(rT, failEarly, false)
	a.B(depth)
	// The run's own level, as amd64's.
	a.Bind(root)
	a.Bind(depth)
	a.Bind(depthDone)
	// The level's In words, rS.
	a.Load(rS, rK, abi.OffIn)
	a.Store(rS, abi.OffInDepth, rD)
	a.Store(rS, abi.OffInFramed, ZR)
	a.AddImm(r8, rJ, 1, true)
	a.Store(rS, abi.OffInRunAt, r8)
	// The loop's top frame's Go frame made.
	a.Load(r8, rCtx, ncDepth)
	g.cmpMem(r8, rCtx, ncFramed)
	a.BCond(NE, failEarly)
	// The native context the call's, its level this.
	a.Bind(commit)
	a.Store(rS, abi.OffInNC, rCtx)
	a.Load(r8, rCtx, off("nativeCtx.jitL"))
	a.Store(rS, abi.OffInPrevNL, r8)
	a.Store(rCtx, off("nativeCtx.jitL"), rK)
	a.B(done)
	// A level the handlers entered with no frame of their own, as
	// amd64's: its frame made theirs first (levelFrame).
	a.Bind(bridged)
	g.ownWindow(rS, rT)
	a.BCond(NE, failEarly)
	// Its run its entry's slot (InRunAt); its native context the entry's.
	a.Load(rS, rK, abi.OffIn)
	a.Load(r8, rJ, off("jitBridgeEntry.slot"))
	a.AddImm(r8, r8, 1, true)
	a.Store(rS, abi.OffInRunAt, r8)
	a.Load(rCtx, rJ, off("jitBridgeEntry.nc"))
	g.levelFrame(failEarly)
	a.Load(rS, rK, abi.OffIn)
	a.Load(r8, rCtx, ncRT)
	a.Load(rD, r8, offRtFrameDepth)
	a.Store(rS, abi.OffInDepth, rD)
	a.Store(rS, abi.OffInFramed, ZR)
	a.Load(r8, rCtx, ncDepth)
	g.cmpMem(r8, rCtx, ncFramed)
	a.BCond(EQ, commit)
	// One past the frames Go has made: cmpMem's temporary is rT.
	a.SubsImm(rJ, r8, 1, true)
	g.cmpMem(rJ, rCtx, ncFramed)
	a.BCond(NE, failEarly)
	a.Store(rCtx, ncFramed, r8)
	g.storeImm(rS, abi.OffInFramed, 1)
	a.B(commit)
	a.Bind(done)
}

// jitInNC is amd64's: x0 the level's context, which rK holds after it,
// rCtx the native context jitLevel takes. It uses rK, rCtx, rT and r8,
// which jitIn's entries have written.
func (g *armGen) jitInNC(failEarly Label) {
	a := g.a
	own, done, none := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.MovRR(rK, Reg(0))
	a.Load(r8, rK, abi.OffRegion)
	a.Load(rCtx, r8, off("jitState.bridges")+8)
	a.Cbz(rCtx, none, true)
	a.Load(rT, r8, off("jitState.bridges"))
	a.AddLsl(rCtx, rT, rCtx, 6)
	a.AddImm(rCtx, rCtx, -int64(size("jitBridgeEntry")), true)
	a.Load(rT, rCtx, off("jitBridgeEntry.slot"))
	a.Load(r8, r8, off("jitState.regRunAt"))
	a.Cmp(rT, r8, true)
	a.BCond(HS, own)
	a.Bind(none)
	a.Load(rCtx, rK, abi.OffRegion)
	a.Load(rCtx, rCtx, off("jitState.inNC"))
	a.Cbz(rCtx, failEarly, true)
	a.B(done)
	a.Bind(own)
	a.Load(rCtx, rCtx, off("jitBridgeEntry.nc"))
	a.Bind(done)
}

// ownWindow is amd64's: the flags for whether the level on top of the run
// whose context is rK is the run's own, which EQ then says. It uses r and
// t.
func (g *armGen) ownWindow(r, t Reg) {
	a := g.a
	a.Load(r, rK, abi.OffBase)
	a.Load(t, rK, abi.OffStackBase)
	a.AddLsl(r, t, r, 4)
	a.Load(t, rK, abi.OffLocals)
	a.Cmp(r, t, true)
}

// levelFrame is amd64's: the level whose context is rK, of native context
// rCtx, a frame of the handlers', failEarly where Go must make it. It uses
// rW, rC, rD, rS, r8, rT and rJ.
func (g *armGen) levelFrame(failEarly Label) {
	a := g.a
	have, full, afterKind, notHigh := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(r8, rCtx, ncRT)
	g.bridgeTop(rS, rT, r8)
	a.Load(rT, rS, off("jitBridgeEntry.framed"))
	a.Cbnz(rT, have, true)
	a.Load(rD, r8, offRtFrameDepth)
	g.cmpMem(rD, r8, offRtMaxFrames)
	a.BCond(GE, failEarly)
	a.Load(rJ, r8, offRtFrameBase)
	a.Op(Sub, rS, rD, rJ, true)
	g.cmpMem(rS, r8, offRtCur+8)
	a.BCond(HS, failEarly)
	a.MovImm(rJ, uint64(sizeFrame))
	a.Mul(rS, rS, rJ)
	g.addMem(rS, r8, offRtCur)
	// What the frame's last user left set (enter's test).
	a.Load(rJ, rS, offFThisRef)
	for _, off := range []int32{offFEvalVars, offFWith, offFNative + 8} {
		a.Load(rC, rS, off)
		a.Op(Orr, rJ, rJ, rC, true)
	}
	a.Cbnz(rJ, failEarly, true)
	g.bridgeTop(rT, rJ, r8)
	a.Load(rJ, rT, off("jitBridgeEntry.kept"))
	a.Cbnz(rJ, full, true)
	a.Load(rJ, rT, off("jitBridgeEntry.ctor"))
	a.Cbnz(rJ, full, true)
	// Given natively to code that keeps its arguments or reads
	// new.target: Go's to make, as amd64's.
	a.Load(rC, rK, abi.OffBase)
	a.ShiftImm(Lsl, rC, rC, 4, true)
	g.addMem(rC, r8, offRtStack)
	a.Load(rC, rC, 8)
	a.Load(rC, rC, sizeObj+offExtData+8)
	a.Load(rC, rC, off("funcData.closure"))
	g.pastRecord(rC, failEarly)
	a.Store(rS, offFOpenUp+8, ZR)
	a.Store(rS, offFArgs+8, ZR)
	a.MovImm(rC, uint64(regFrameCall))
	a.Store8(rS, offFRegKind, rC)
	a.B(afterKind)

	// A construction's level or one that keeps its arguments: its Go frame
	// written whole where every frame below it is made, as amd64's.
	a.Bind(full)
	a.Load(rJ, rCtx, ncDepth)
	g.cmpMem(rJ, rCtx, ncFramed)
	a.BCond(NE, failEarly)
	a.Store(rCtx, scr(sI), rK)
	a.Store(rCtx, scr(sNF), rS)
	a.Load(rW, rK, abi.OffBase)
	a.Store(rS, offFBase, rW)
	a.ShiftImm(Lsl, rW, rW, 4, true)
	g.addMem(rW, r8, offRtStack)
	a.Store(rCtx, scr(sWin), rW)
	a.Store32(rS, offFPC, ZR)
	a.Store(rS, offFOpenUp+8, ZR)
	a.Store(rS, offFArgs+8, ZR)
	a.MovImm(rC, uint64(regFrameEnter))
	a.Store8(rS, offFRegKind, rC)
	a.Load(rWB, rCtx, ncWB)
	// The frame's closure, the level's: its callee's, as amd64's.
	a.Load(rD, rCtx, scr(sWin))
	a.Load(rC, rD, 8)
	a.Load(rC, rC, sizeObj+offExtData+8)
	a.Load(rC, rC, off("funcData.closure"))
	a.AddImm(rW, rS, int64(offFCl), true)
	g.ptrTo()
	// Its callee, the window's register 0.
	a.Load(rD, rCtx, scr(sWin))
	a.Load(rC, rD, 8)
	a.Load(rS, rCtx, scr(sNF))
	a.AddImm(rW, rS, int64(offFCallee), true)
	g.ptrTo()
	// A level that keeps its arguments: the frame's args and its locals,
	// as amd64's.
	noKeptF := a.NewLabel()
	a.Load(rK, rCtx, scr(sI))
	a.Load(r8, rCtx, ncRT)
	g.bridgeTop(rD, rC, r8)
	a.Load(rD, rD, off("jitBridgeEntry.kept"))
	a.Cbz(rD, noKeptF, true)
	a.AddImm(rD, rD, -1, true)
	a.Load(rS, rCtx, scr(sNF))
	a.Store(rS, offFArgs+8, rD)
	a.Store(rS, offFArgs+16, rD)
	a.Load(r8, rCtx, ncRT)
	a.Load(rC, r8, offRtArgStack+8)
	a.Op(Sub, rC, rC, rD, true)
	a.ShiftImm(Lsl, rC, rC, 4, true)
	g.addMem(rC, r8, offRtArgStack)
	a.AddImm(rW, rS, int64(offFArgs), true)
	g.ptrTo()
	a.Load(rK, rCtx, scr(sI))
	// Its parameters' count, its callee's code's, as amd64's.
	a.Load(rD, rCtx, scr(sWin))
	a.Load(rD, rD, 8)
	a.Load(rD, rD, sizeObj+offExtData+8)
	a.Load(rD, rD, off("funcData.closure"))
	a.Load(rD, rD, offClCode)
	g.addMem(rD, rCtx, ncCCBase)
	a.Load(rD, rD, offCCReg)
	a.LoadS32(rD, rD, offRCParams)
	a.Load(rS, rCtx, scr(sNF))
	a.Store(rS, offFLocals+8, rD)
	a.Store(rS, offFLocals+16, rD)
	a.Load(rC, rCtx, scr(sWin))
	a.AddImm(rC, rC, 32, true)
	a.AddImm(rW, rS, int64(offFLocals), true)
	g.ptrTo()
	a.Bind(noKeptF)
	// A construction's: its kind and new.target, as amd64's.
	notCtorF, ctorDoneF := a.NewLabel(), a.NewLabel()
	a.Load(rK, rCtx, scr(sI))
	a.Load(r8, rCtx, ncRT)
	g.bridgeTop(rD, rC, r8)
	a.Load(rD, rD, off("jitBridgeEntry.ctor"))
	a.Cbz(rD, notCtorF, true)
	a.Load(rS, rCtx, scr(sNF))
	a.MovImm(rC, uint64(regFrameConstruct))
	a.Store8(rS, offFRegKind, rC)
	a.Load(r8, rCtx, ncObjBits)
	a.Store(rS, offFNewTgt, r8)
	a.Load(rD, rCtx, scr(sWin))
	a.Load(rC, rD, 8)
	a.AddImm(rW, rS, int64(offFNewTgt+8), true)
	g.ptrTo()
	a.B(ctorDoneF)
	a.Bind(notCtorF)
	a.Load(rS, rCtx, scr(sNF))
	a.Load(r8, rCtx, ncUndef)
	a.Store(rS, offFNewTgt, r8)
	a.MovRR(rC, ZR)
	a.AddImm(rW, rS, int64(offFNewTgt+8), true)
	g.ptrTo()
	a.Bind(ctorDoneF)
	// rK, rS (the frame) and r8 (the runtime) again; the frame counted made.
	a.Load(rK, rCtx, scr(sI))
	a.Load(rS, rCtx, scr(sNF))
	a.Load(r8, rCtx, ncRT)
	g.incMem(rCtx, ncFramed, 1)

	a.Bind(afterKind)
	g.incMem(r8, offRtFrameDepth, 1)
	a.Load(rC, r8, offRtFrameDepth)
	g.cmpMem(rC, r8, offRtFrameHigh)
	a.BCond(LE, notHigh)
	a.Store(r8, offRtFrameHigh, rC)
	a.Bind(notHigh)
	g.incMem(rCtx, ncDepth, 1)
	g.storeImm(rCtx, ncTopOK, 0)
	a.Store(rCtx, ncNF, rS)
	a.Load(rC, rK, abi.OffBase)
	a.ShiftImm(Lsl, rC, rC, 4, true)
	g.addMem(rC, r8, offRtStack)
	a.Store(rCtx, ncRegs, rC)
	g.levelFrameState()
	g.bridgeTop(rS, rJ, r8)
	g.storeImm(rS, off("jitBridgeEntry.framed"), 1)
	a.Store(rK, abi.OffGiven, ZR)
	done := a.NewLabel()
	a.B(done)
	// As amd64's: a frame of theirs already, its state made again of its
	// window's callee where a call in tail position gave the frame to
	// another function's code natively since (the context's Given).
	a.Bind(have)
	a.Load(rJ, rK, abi.OffGiven)
	a.Cbz(rJ, done, true)
	a.Load(rJ, rS, off("jitBridgeEntry.kept"))
	a.Cbnz(rJ, done, true)
	a.Load(rJ, rS, off("jitBridgeEntry.ctor"))
	a.Cbnz(rJ, done, true)
	a.Load(r8, rCtx, ncRT)
	a.Load(rC, rK, abi.OffBase)
	a.ShiftImm(Lsl, rC, rC, 4, true)
	g.addMem(rC, r8, offRtStack)
	a.Load(rJ, rC, 8)
	a.Load(rJ, rJ, sizeObj+offExtData+8)
	a.Load(rJ, rJ, off("funcData.closure"))
	g.pastRecord(rJ, failEarly)
	g.storeImm(rCtx, ncTopOK, 0)
	g.levelFrameState()
	a.Store(rK, abi.OffGiven, ZR)
	a.Bind(done)
}

// pastRecord is amd64's: to yes where the code of the closure cl, of native
// context rCtx, keeps its arguments or reads new.target. It uses cl and rT.
func (g *armGen) pastRecord(cl Reg, yes Label) {
	a := g.a
	a.Load(cl, cl, offClCode)
	g.addMem(cl, rCtx, ncCCBase)
	a.Load(cl, cl, offCCReg)
	a.LoadU8(rT, cl, offRCArgs)
	a.Cbnz(rT, yes, false)
	a.LoadU8(rT, cl, offRCNewTarget)
	a.Cbnz(rT, yes, false)
}

// levelFrameState is amd64's: rC the level's window, rCtx the native
// context. It uses rC and rJ.
func (g *armGen) levelFrameState() {
	a := g.a
	a.Load(rC, rC, 8)
	a.Load(rC, rC, sizeObj+offExtData+8)
	a.Load(rC, rC, off("funcData.closure"))
	a.Store(rCtx, ncCl, rC)
	a.Load(rC, rC, offClCode)
	g.addMem(rC, rCtx, ncCCBase)
	a.Store(rCtx, ncCC, rC)
	a.Load(rJ, rC, offCCIC)
	a.Store(rCtx, ncIC, rJ)
	a.Load(rJ, rC, offCCReg)
	a.Store(rCtx, ncRC, rJ)
	a.Load(rJ, rJ, offRCCode)
	a.Store(rCtx, ncCodeBase, rJ)
	a.Store(rCtx, ncFV, ZR)
}

// bridgeTop is amd64's: dst the bridge stack's top entry, rt the runtime,
// using tmp.
func (g *armGen) bridgeTop(dst, tmp, rt Reg) {
	a := g.a
	a.Load(dst, rt, rtRel(off("Runtime.jit")))
	a.Load(tmp, dst, off("jitState.bridges")+8)
	a.Load(dst, dst, off("jitState.bridges"))
	a.AddLsl(dst, dst, tmp, 6)
	a.AddImm(dst, dst, -int64(size("jitBridgeEntry")), true)
}

// jitLevelGens is amd64's: rK the run's context, r9 the jitState, rCtx
// the native context; it uses rC, rS, r8 and rT.
func (g *armGen) jitLevelGens(failEarly Label) {
	a := g.a
	walk, skip, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadU8(rT, r9, off("jitState.regGens"))
	a.Cbz(rT, done, false)
	a.Load(r8, rCtx, ncRT)
	g.levelEndAt(rS, rT, r8)
	a.Load(rC, rK, abi.OffLocals)
	a.Load(r8, rK, abi.OffBase)
	a.Load(rT, rK, abi.OffStackBase)
	a.AddLsl(r8, rT, r8, 4)
	a.Bind(walk)
	a.Cmp(rC, r8, true)
	a.BCond(EQ, done)
	a.BCond(LO, failEarly)
	a.Load(rT, rS, coreRef)
	a.Cbz(rT, skip, true)
	a.Load(rT, rT, off("closure.fn"))
	a.LoadU8(rT, rT, off("Function.Generator"))
	a.Cbnz(rT, failEarly, false)
	a.Bind(skip)
	a.MovRR(rS, rC)
	a.Load(rC, rC, -8)
	a.B(walk)
	a.Bind(done)
}

// levelEndAt is amd64's: r the address of the frame's end of the level of
// context rK, the link word's where its In's InSnap says, of runtime rt,
// which may not be rT (addMem's); it uses t and rT.
func (g *armGen) levelEndAt(r, t, rt Reg) {
	a := g.a
	have := a.NewLabel()
	a.Load(r, rt, offRtStackTop)
	a.Load(t, rK, abi.OffIn)
	a.Load(t, t, abi.OffInSnap)
	a.Cbz(t, have, true)
	a.ShiftImm(Lsl, r, r, 4, true)
	g.addMem(r, rt, offRtStack)
	a.Load(r, r, -16)
	a.Bind(have)
	a.ShiftImm(Lsl, r, r, 4, true)
	g.addMem(r, rt, offRtStack)
}

// jitUnlevel is amd64's: x0 the level's context; it uses r8, rD and rT.
func (g *armGen) jitUnlevel() {
	a := g.a
	a.Load(rT, Reg(0), abi.OffIn)
	a.Load(r8, rT, abi.OffInPrevNL)
	a.Load(rD, rT, abi.OffInNC)
	a.Store(rD, off("nativeCtx.jitL"), r8)
	g.jitUnframed(Reg(0), rD)
}

// jitUnframed is amd64's: ctx the level's context, nc its native
// context; it uses r8 and rT.
func (g *armGen) jitUnframed(ctx, nc Reg) {
	a := g.a
	skip := a.NewLabel()
	a.Load(rT, ctx, abi.OffIn)
	a.Load(rT, rT, abi.OffInFramed)
	a.Cbz(rT, skip, true)
	a.Load(r8, nc, ncDepth)
	a.SubsImm(r8, r8, 1, true)
	a.Store(nc, ncFramed, r8)
	a.Bind(skip)
}

// jitRelevel is amd64's: x0 the level's context, rCtx the native context
// after it; it uses r8 and rT.
func (g *armGen) jitRelevel() {
	a := g.a
	skip := a.NewLabel()
	a.Load(rT, Reg(0), abi.OffIn)
	a.Load(rCtx, rT, abi.OffInNC)
	a.Load(r8, rCtx, off("nativeCtx.jitL"))
	a.Store(rT, abi.OffInPrevNL, r8)
	a.Store(rCtx, off("nativeCtx.jitL"), Reg(0))
	a.Load(rT, rT, abi.OffInFramed)
	a.Cbz(rT, skip, true)
	a.Load(r8, rCtx, ncDepth)
	a.Store(rCtx, ncFramed, r8)
	a.Bind(skip)
}

// jitFail is amd64's: x0 the level's context; x17 and x15 the call's
// description and where it goes on for the call's routine (inGoFast).
func (g *armGen) jitFail() {
	a := g.a
	live := a.NewLabel()
	a.Load(r9, Reg(0), abi.OffRegion)
	a.Load(rT, Reg(0), abi.OffIn)
	a.Load(rT, rT, abi.OffInLive)
	a.Cbnz(rT, live, true)
	a.Load(rJ, r9, off("jitState.inFail"))
	a.Br(rJ)
	a.Bind(live)
	a.Load(Reg(17), Reg(0), abi.OffGoState)
	a.Load(Reg(15), Reg(0), abi.OffGoResume)
	a.Load(rJ, r9, off("jitState.inGoFast"))
	a.Br(rJ)
}

// jitIn is amd64's (amd64_bridge.go): x0 the level's context, its call's
// description in GoState, GoResume where the call goes on; jitInFast's
// x17 the description and x15 where it goes on, the call's routine's. rK holds the
// level's context and rCtx the native context while the call is checked;
// anything refused goes to the call of Go (jitFail) with x0 the level's
// context, or for jitInFast to the call's routine with x17 and x15 as they
// came.
func (g *armGen) jitIn() {
	a := g.a
	fail, failEarly, failN, body := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	failC := a.NewLabel()
	g.farBarrier = true
	defer func() { g.farBarrier = false }()
	a.Bind(g.jitInFastL)
	a.Store(Reg(0), abi.OffGoState, Reg(17))
	a.Store(Reg(0), abi.OffGoResume, Reg(15))
	a.Store(Reg(0), abi.OffGoSite, Reg(15))
	a.Load(r8, Reg(0), abi.OffIn)
	g.storeImm(r8, abi.OffInLive, 1)
	a.Store(r8, abi.OffInSnap, ZR)
	a.B(body)
	a.Bind(g.jitInL)
	a.Load(r8, Reg(0), abi.OffIn)
	a.Store(r8, abi.OffInLive, ZR)
	// From savingCall, as amd64's (levelEndAt).
	g.storeImm(r8, abi.OffInSnap, 1)
	a.Bind(body)
	// The call and its callee checked before the level is weighed, as
	// amd64's.
	g.jitInFailL = failC
	g.jitInNC(failEarly)
	// The call's description: a call of a function, plain or a method's,
	// of the level's own code, of no more operands than the context holds.
	a.Load(r8, rK, abi.OffGoState)
	a.Cbz(r8, failC, true)
	// Of the level's own code, or of a callee it inlined, as amd64's.
	g.jitInlineL, g.jitInlineBackL = a.NewLabel(), a.NewLabel()
	a.Store(rCtx, scr(sSaved), ZR)
	a.Load(rT, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Inline)))
	a.Cbnz(rT, g.jitInlineL, true)
	a.Bind(g.jitInlineBackL)
	a.Load(r9, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.Ubfx(rW, r9, 0, 8)
	a.CmpImm(rW, int64(ssa.GoCall), false)
	a.BCond(NE, failC)
	a.Ubfx(rW, r9, uint8(abi.GoOpKindShift), 8)
	a.CmpImm(rW, abi.GoCallMethod, true)
	a.BCond(HI, failC)
	a.Store(rCtx, scr(sKind), rW)
	a.Ubfx(rD, r9, uint8(abi.GoOpArgcShift), 8)
	a.Store(rCtx, scr(sArgc), rD)
	a.AddImm(rC, rD, 2, true)
	a.CmpImm(rC, abi.MaxGoArgs, true)
	a.BCond(HI, failC)
	// The callee, as amd64's.
	a.AddLsl(rC, rK, rW, 4)
	a.AddImm(rC, rC, int64(abi.OffGoArgs), true)
	a.Store(rCtx, scr(sV1), rC)
	a.Load(r9, rC, 0)
	g.cmpMem(r9, rCtx, ncObjBits)
	a.BCond(NE, failC)
	a.Load(rS, rC, 8)
	a.LoadU16(rD, rS, offObjFlags)
	a.TstImm(rD, uint64(objHasData), false)
	a.BCond(EQ, failC)
	a.Load(rD, rS, sizeObj+offExtData)
	g.cmpMem(rD, rCtx, ncFuncT)
	a.BCond(NE, failC)
	a.Load(rD, rS, sizeObj+offExtData+8)
	a.LoadU8(r8, rD, offFDBound)
	a.Cbnz(r8, failC, false)
	a.Load(rT, rD, off("funcData.extra"))
	a.Cbnz(rT, failC, true)
	a.Load(rC, rD, offFdClosure)
	a.Cbz(rC, failC, true)
	a.Store(rCtx, scr(sV0), rC)
	a.Load(rS, rCtx, ncRT)
	a.Load(r8, rC, offClRealm)
	g.cmpMem(r8, rS, rtRel(off("Runtime.Realm")))
	a.BCond(NE, failC)
	a.Load(r8, rC, offClCode)
	g.addMem(r8, rCtx, ncCCBase)
	a.LoadU8(rD, r8, offCCJITEnters)
	a.Cbnz(rD, failC, false)
	a.Load(r9, r8, offCCReg)
	a.Cbz(r9, failC, true)
	a.LoadU8(rD, r9, off("regCode.jitIn"))
	a.Cbz(rD, failC, false)
	a.Load(rT, r8, ccRel(off("closureCode.regTyped")))
	a.Cbnz(rT, failC, true)
	a.LoadU8(rD, r8, ccRel(off("closureCode.asmTried")))
	a.Cbz(rD, failC, false)
	// Learned by Go as its native callers' callee, as amd64's.
	a.LoadU8(rD, r8, ccRel(off("closureCode.jitInKnown")))
	a.Cbz(rD, failC, false)
	// A function Go has made the call of here, as amd64's.
	seen := a.NewLabel()
	a.Load(rD, rC, off("closure.fn"))
	a.Load(rJ, rK, abi.OffGoState)
	a.Load(rJ, rJ, int32(unsafe.Offsetof(abi.GoCallState{}.JITInSeen)))
	a.Cbz(rJ, failC, true)
	n := int32(len(abi.JITInSeen{}))
	for k := range n {
		g.cmpMem(rD, rJ, 8*k)
		a.BCond(EQ, seen)
	}
	// abi.JITInAny, all ones.
	a.Load(rT, rJ, 8*(n-1))
	a.CmpImm(rT, -1, true)
	a.BCond(NE, failC)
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
	a.BCond(NE, failC)
	a.Bind(thisOK)
	a.MovRR(Reg(0), rK)
	g.jitLevel(failEarly)
	// The runtime, rS, and the callee's register code, r9, again.
	a.Load(rS, rCtx, ncRT)
	a.Load(r9, rCtx, scr(sRC))
	// Room, a frame, no interrupt due, as amd64's.
	a.Load(rD, rS, offRtStackTop)
	a.AddImm(rD, rD, 2, true)
	a.Store(rCtx, scr(sBase), rD)
	a.LoadS32(r8, r9, offRCNumRegs)
	a.Op(Add, r8, r8, rD, true)
	g.cmpMem(r8, rS, offRtStack+8)
	a.BCond(HI, fail)
	// The depth its frame is made at, as amd64's.
	a.Load(rD, rK, abi.OffIn)
	a.Load(rD, rD, abi.OffInDepth)
	g.addMem(rD, rCtx, scr(sSaved))
	g.cmpMem(rD, rS, offRtMaxFrames)
	a.BCond(GE, fail)
	g.cmpMemImm(rS, offRtInterrupt, 1)
	a.BCond(LE, fail)
	a.ShiftImm(Lsr, rD, rD, uint8(frameBlockShift), true)
	g.cmpMem(rD, rS, offRtFrames+8)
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
	g.windowLeft()
	g.jitRestore()
	a.Bind(fail)
	a.Load(Reg(0), rCtx, off("nativeCtx.jitL"))
	g.jitUnlevel()
	a.Bind(failEarly)
	g.jitFail()
	// A refusal of the call's checks before jitLevel: x0 the level's
	// context again.
	a.Bind(failC)
	a.MovRR(Reg(0), rK)
	a.B(failEarly)
}

// jitSetUp is amd64's: rCtx the native context, rK the level's context
// (its jitL), rD its In words while it runs; r9 the runtime after it.
func (g *armGen) jitSetUp() {
	a := g.a
	a.Load(rD, rK, abi.OffIn)
	// The level's words code beneath the call may write, kept in its In
	// words (InLevel) until jitRestore writes them back, as amd64's.
	for i, at := range abi.InLevelWords {
		a.Load(rT, rK, at)
		a.Store(rD, abi.OffInLevel+int32(8*i), rT)
	}
	// The frame depth, the depth below which Go makes frames, the quiet of
	// regexp results' reuse, the next free context, the level whose callee
	// jitIn runs, the contexts' generation, the loop's level and retDone,
	// and the stack's top, kept in the level's context, as amd64's.
	a.Load(r9, rCtx, ncRT)
	a.Load(rT, r9, offRtFrameDepth)
	a.Store(rD, abi.OffInDepth0, rT)
	a.Load(rT, rD, abi.OffInDepth)
	a.Load(rC, rCtx, scr(sSaved))
	a.Op(Add, rT, rT, rC, true)
	a.Store(r9, offRtFrameDepth, rT)
	lazyOK, lazy := a.NewLabel(), a.NewLabel()
	a.Load(rC, r9, rtRel(off("Runtime.jitLazyTop")))
	a.Store(rD, abi.OffInLazy0, rC)
	a.Load(r8, rD, abi.OffInDepth0)
	a.Cmp(rT, r8, true)
	a.BCond(NE, lazy)
	a.Load(r8, rD, abi.OffInFramed)
	a.Cbz(r8, lazyOK, true)
	a.Bind(lazy)
	a.Cmp(rT, rC, true)
	a.BCond(LE, lazyOK)
	a.Store(r9, rtRel(off("Runtime.jitLazyTop")), rT)
	a.Bind(lazyOK)
	a.LoadS32(rT, r9, rtRel(off("Runtime.reuseQuiet")))
	a.AddImm(rT, rT, 1, false)
	a.Store32(r9, rtRel(off("Runtime.reuseQuiet")), rT)
	a.Load(r8, r9, rtRel(off("Runtime.jit")))
	a.Load(rT, r8, off("jitState.ctxTop"))
	a.Store(rD, abi.OffInTop0, rT)
	// The next free context past the views, as amd64's.
	a.Load(rT, rD, abi.OffInRunAt)
	a.Load(rC, rD, abi.OffInDepth)
	a.Op(Add, rT, rT, rC, true)
	a.Load(rC, rD, abi.OffInDepth0)
	a.Op(Sub, rT, rT, rC, true)
	a.Store(r8, off("jitState.ctxTop"), rT)
	a.Load(rT, r8, off("jitState.jitInL"))
	a.Store(rD, abi.OffInPrevL, rT)
	a.Store(r8, off("jitState.jitInL"), rD)
	a.Load(rT, r8, off("jitState.ssaSharedGen"))
	a.Store(rD, abi.OffInShared, rT)
	a.Load(rT, rCtx, off("nativeCtx.jitCtx"))
	a.Store(rD, abi.OffInJitCtx, rT)
	a.Store(rCtx, ncRetDone, ZR)
	a.Load(rT, rCtx, scr(sBase))
	a.SubsImm(rT, rT, 2, true)
	a.Store(rD, abi.OffInBaseTop, rT)
	// The handlers' state the loop's top frame's; rIP its call, the
	// pinned registers the context's.
	a.Load(rRegs, rCtx, ncRegs)
	a.Load(rIC, rCtx, ncIC)
	a.Load(rW, rCtx, ncCodeBase)
	a.Load(rC, rK, abi.OffGoState)
	a.LoadU32(rIP, rC, int32(unsafe.Offsetof(abi.GoCallState{}.PC)))
	a.AddLsl(rIP, rW, rIP, 3)
	a.Store(rCtx, ncIP, rIP)
	a.Load(rBud, r9, offRtBackEdges)
	a.Store(rCtx, ncBudget, rBud)
	a.Load(rTab, rCtx, ncTable)
	a.Load(rTag, rCtx, ncTagBase)
	a.Load(rWB, rCtx, ncWB)
	a.LoadU8(rWB, rWB, 0)
}

// jitRestore is amd64's: rCtx the native context, its jitL the level's
// context; it uses r8, rC and rD.
func (g *armGen) jitRestore() {
	a := g.a
	a.Load(r8, rCtx, off("nativeCtx.jitL"))
	a.Load(rD, r8, abi.OffIn)
	for i, at := range abi.InLevelWords {
		a.Load(rC, rD, abi.OffInLevel+int32(8*i))
		a.Store(r8, at, rC)
	}
	a.Load(r8, rCtx, ncRT)
	a.Load(rC, rD, abi.OffInDepth0)
	a.Store(r8, offRtFrameDepth, rC)
	a.Load(rC, rD, abi.OffInLazy0)
	a.Store(r8, rtRel(off("Runtime.jitLazyTop")), rC)
	a.LoadS32(rC, r8, rtRel(off("Runtime.reuseQuiet")))
	a.SubsImm(rC, rC, 1, false)
	a.Store32(r8, rtRel(off("Runtime.reuseQuiet")), rC)
	a.Load(r8, r8, rtRel(off("Runtime.jit")))
	a.Load(rC, rD, abi.OffInTop0)
	a.Store(r8, off("jitState.ctxTop"), rC)
	a.Load(rC, rD, abi.OffInPrevL)
	a.Store(r8, off("jitState.jitInL"), rC)
	a.Load(rC, rD, abi.OffInJitCtx)
	a.Store(rCtx, off("nativeCtx.jitCtx"), rC)
	g.storeImm(rCtx, ncRetDone, 3)
}

// windowLeft is amd64's: the stack's high water raised past the frame of
// a callee whose window is written and whose frame is not made. It uses rC,
// rD, r8 and cmpMem's.
func (g *armGen) windowLeft() {
	a := g.a
	kept := a.NewLabel()
	a.Load(r8, rCtx, scr(sRC))
	a.LoadS32(rD, r8, offRCNumRegs)
	a.Load(rC, rCtx, scr(sBase))
	a.Op(Add, rD, rD, rC, true)
	a.Load(r8, rCtx, ncRT)
	g.cmpMem(rD, r8, offRtStackHigh)
	a.BCond(LE, kept)
	a.Store(r8, offRtStackHigh, rD)
	a.Bind(kept)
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
	a.Load(rD, rD, abi.OffIn)
	a.Store(rD, abi.OffInLevel+8*abi.InLevelExitKind, rT)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, rtRel(off("Runtime.jit")))
	if g.callCount != 0 {
		g.incMem(rD, g.callCount, 1)
	} else {
		g.incMem(rD, off("jitState.jitIns"), 1)
	}
}

// jitBack is amd64's: x0 the level's context at its GoResume.
func (g *armGen) jitBack() {
	a := g.a
	a.Bind(g.jitBackL)
	// The value kept, and the loop's top frame the record's caller again,
	// as amd64's.
	var after Label
	g.contIn(&after)
	g.callerState(1)
	a.Bind(after)
	a.Load(r9, rCtx, ncRT)
	a.Store(r9, offRtBackEdges, rBud)
	a.Store(rCtx, ncBudget, rBud)
	a.Load(rD, rCtx, off("nativeCtx.jitL"))
	a.Load(rC, rD, abi.OffIn)
	a.Load(rC, rC, abi.OffInBaseTop)
	a.Store(r9, offRtStackTop, rC)
	g.jitRestore()
	a.Load(rD, rCtx, off("nativeCtx.jitL"))
	a.Load(rS, rD, abi.OffIn)
	a.Load(rS, rS, abi.OffInDepth0)
	a.AddImm(rS, rS, -1, true)
	a.Load(r9, rCtx, ncRT)
	g.goFrame(rS)
	a.Store(rCtx, ncNF, rS)
	a.Load(rD, rCtx, off("nativeCtx.jitL"))
	a.Load(r8, rD, abi.OffGoState)
	a.Load(r8, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	// As amd64's: the frame's slot Keep past the operands' first.
	a.Load(rW, rD, abi.OffStack)
	a.AddLsl(rW, rW, r8, 4)
	a.Load(rC, rCtx, scr(sV0))
	a.Store(rW, 0, rC)
	a.AddImm(rW, rW, 8, true)
	a.Load(rC, rCtx, scr(sV1))
	g.ptrTo()
	a.Load(rD, rCtx, off("nativeCtx.jitL"))
	a.Load(rC, rD, abi.OffIn)
	a.Load(rC, rC, abi.OffInPrevNL)
	a.Store(rCtx, off("nativeCtx.jitL"), rC)
	g.jitUnframed(rD, rCtx)
	a.Load(rC, rD, abi.OffGoState)
	a.Store(rD, abi.OffGoLast, rC)
	a.Store(rD, abi.OffGoState, ZR)
	a.Store(rD, abi.OffGoStatus, ZR)
	a.Store(rD, abi.OffExitKind, ZR)
	a.MovRR(Reg(0), rD)
	a.Load(rJ, Reg(0), abi.OffGoResume)
	a.Br(rJ)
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
	g.bridgeCheckL, g.bridgeInL, g.levelEndL = a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.jitInL, g.jitInFastL, g.jitBackL, g.levelBackL = a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.bridgeCheck()
	g.bridgeIn()
	g.levelEnd()
	g.jitIn()
	g.jitBack()
	g.cmpL = a.NewLabel()
	g.linkInL, g.linkTailL, g.linkBackL = a.NewLabel(), a.NewLabel(), a.NewLabel()
	late = func() {
		g.jitInline()
		g.jitCompare()
		g.levelBack()
		g.linkIn()
		g.linkTail()
		g.linkBack()
	}
	return late, func(b *block) {
		b.bridgeCheck, b.bridgeIn, b.levelEnd = a.Offset(g.bridgeCheckL), a.Offset(g.bridgeInL), a.Offset(g.levelEndL)
		b.jitIn, b.jitBack, b.jitInFast = a.Offset(g.jitInL), a.Offset(g.jitBackL), a.Offset(g.jitInFastL)
		b.cmp, b.levelBack = a.Offset(g.cmpL), a.Offset(g.levelBackL)
		b.linkIn, b.linkTail, b.linkBack = a.Offset(g.linkInL), a.Offset(g.linkTailL), a.Offset(g.linkBackL)
	}
}

// levelBack is amd64's: rCtx the native context, rBud the budget.
func (g *armGen) levelBack() {
	a := g.a
	a.Bind(g.levelBackL)
	g.contIn(nil)
	a.Store(rCtx, ncBudget, rBud)
	a.Load(r9, rCtx, ncRT)
	a.Load(r9, r9, rtRel(off("Runtime.jit")))
	g.storeImm(r9, off("jitState.levelRet"), 1)
	g.storeImm(rCtx, ncRetDone, 3)
	a.Ret()
}
