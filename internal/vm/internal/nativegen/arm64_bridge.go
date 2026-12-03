package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// The bridge on arm64, as amd64's (amd64_bridge.go). mir's registers of
// a native call there: the context x0, where it returns to x15, the
// callee's closure x17, its link x16; the result's words x15 and x17.

// bridgeCall is amd64's: rC the site's cache entry, rS the window, r9 the
// kind, rW the instruction; the check's way back in rK, its answer rD.
func (g *armGen) bridgeCall() {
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
		g.enter(enterCall, copyAt)
		g.bridging = false
	})
}

// bridgeCheck is amd64's: back at rK with rD 1, rC, rS, r9 and rW as they
// came, or 0.
func (g *armGen) bridgeCheck() {
	a := g.a
	fail, fits, scope, noCtx := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(g.bridgeCheckL)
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
	g.storeImm(rCtx, scr(sEnt), 0)
	a.MovImm(rD, 1)
	a.Load(rJ, rCtx, scr(sTop))
	a.Br(rJ)
	a.Bind(noCtx)
	g.incMem(r9, off("jitState.bridgeNoCtx"), 1)
	a.Bind(fail)
	a.MovImm(rD, 0)
	a.Load(rJ, rCtx, scr(sTop))
	a.Br(rJ)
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
	a.Load(rTab, rCtx, ncTable)
	a.Load(rIC, rCtx, ncIC)
	a.Load(rTag, rCtx, ncTagBase)
	a.Load(rWB, rCtx, ncWB)
	a.LoadU8(rWB, rWB, 0)
	g.retPop()
}

// bridgeARM64 is bridgeAMD64's.
func bridgeARM64(a *Asm, v *variant) func(b *block) {
	g := &armGen{a: a, v: v}
	g.bridgeCheckL, g.bridgeInL, g.adapter = a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.bridgeCheck()
	g.bridgeIn()
	g.bridgeAdapter()
	return func(b *block) {
		b.bridgeCheck, b.bridgeIn = a.Offset(g.bridgeCheckL), a.Offset(g.bridgeInL)
	}
}
