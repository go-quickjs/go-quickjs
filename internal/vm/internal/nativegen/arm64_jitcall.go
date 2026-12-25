package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// jitCall is amd64's (amd64_jitcall.go): rC the address of the function's
// Value, rK the level's context, rCtx its native context; on at cont with
// x0 the level's context, as from jitBack; to leaf with r9 the callee's
// register code and the flags of its kind's compare with regLeafArg; to
// getter with r9 it, r8 its closureCode and rD the cache site; to fail with
// rK the level's context.
func (g *armGen) jitCall(s jitCallSpec, cont, leaf, getter, fail Label) {
	a := g.a
	failN, plain, bridged, back := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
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
	a.Load(r9, r8, offCCReg)
	a.Cbz(r9, fail, true)
	a.Load(rT, r8, ccRel(off("closureCode.regTyped")))
	a.Cbnz(rT, fail, true)
	a.LoadU8(rD, r9, offRCLeaf)
	a.CmpImm(rD, int64(regLeafArg), false)
	a.BCond(HS, leaf)
	a.Load(rT, r9, off("regCode.leafNative"))
	a.Ubfx(rD, rT, 0, 16)
	a.CmpImm(rD, int64(leafGetThis), false)
	a.Ubfx(rD, rT, 16, 16)
	a.BCond(EQ, getter)
	a.LoadU8(rD, r9, off("regCode.callIn"))
	a.Cbz(rD, fail, false)
	a.LoadU8(rD, r8, ccRel(off("closureCode.asmTried")))
	a.Cbz(rD, fail, false)
	a.Store(rCtx, scr(sRC), r9)
	if s.check {
		// The inlined frames it is made from, as amd64's.
		own := a.NewLabel()
		a.Store(rCtx, scr(sSaved), ZR)
		a.Load(r8, rK, abi.OffIn)
		a.Load(r8, r8, s.desc)
		a.Load(rT, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Inline)))
		a.Cbz(rT, own, true)
		g.inlinedFrames(fail)
		a.Bind(own)
		// x0 the level's context again for jitUnlevel and jitLevel.
		a.MovRR(Reg(0), rK)
		g.jitUnlevel()
		a.Load(rT, Reg(0), abi.OffIn)
		a.Store(rT, abi.OffInSnap, ZR)
		g.jitLevel(fail)
		a.Load(rS, rCtx, ncRT)
		a.Load(r9, rCtx, scr(sRC))
	}
	// Room, a frame, no interrupt due, as jitIn's; rS the runtime.
	a.Load(rD, rS, offRtStackTop)
	a.AddImm(rD, rD, 2, true)
	a.Store(rCtx, scr(sBase), rD)
	a.LoadS32(r8, r9, offRCNumRegs)
	a.Op(Add, r8, r8, rD, true)
	g.cmpMem(r8, rS, offRtStack+8)
	a.BCond(HI, fail)
	a.Load(rD, rK, abi.OffIn)
	a.Load(rD, rD, abi.OffInDepth)
	g.addMem(rD, rCtx, scr(sSaved))
	g.cmpMem(rD, rS, offRtMaxFrames)
	a.BCond(GE, fail)
	g.cmpMemImm(rS, offRtInterrupt, 1)
	a.BCond(LE, fail)
	a.Load(rT, rS, offRtFrameBase)
	a.Op(Sub, rD, rD, rT, true)
	g.cmpMem(rD, rS, offRtCur+8)
	a.BCond(HS, fail)
	// The call's description, which jitBack takes as a call of Go's, and
	// where it goes on: cont.
	a.Load(rC, rK, abi.OffIn)
	a.Load(rC, rC, s.desc)
	a.Store(rK, abi.OffGoState, rC)
	a.Adr(rT, cont)
	a.Store(rK, abi.OffGoResume, rT)
	g.jitSetUp()
	// The callee's window: its function, its this.
	a.Load(rD, rCtx, scr(sBase))
	a.Load(rT, r9, offRtStack)
	a.AddLsl(rD, rT, rD, 4)
	a.Store(rCtx, scr(sWin), rD)
	g.jitCopy(0, func() { a.Load(rC, rCtx, scr(sV1)) })
	g.jitCopy(1, func() {
		a.Load(rC, rCtx, off("nativeCtx.jitL"))
		a.AddImm(rC, rC, int64(s.recv), true)
	})
	// What the builtin is doing, and its argument, where it has a parameter
	// for it, as amd64's.
	noArg := a.NewLabel()
	a.Load(rD, rCtx, off("nativeCtx.jitL"))
	a.Load(rD, rD, abi.OffIn)
	g.storeImm(rD, s.stage, int64(s.stageAs))
	a.Load(rD, rD, s.way)
	a.Ubfx(rD, rD, 0, 1)
	a.Store(rCtx, scr(sArgc), rD)
	a.Cbz(rD, noArg, true)
	a.Load(r8, rCtx, scr(sRC))
	a.LoadS32(rD, r8, offRCParams)
	a.Cbz(rD, noArg, true)
	g.jitCopy(2, func() {
		a.Load(rC, rCtx, off("nativeCtx.jitL"))
		a.Load(rC, rC, abi.OffIn)
		a.Load(rC, rC, s.desc)
		a.Load(rC, rC, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)))
		a.AddImm(rC, rC, int64(s.arg), true)
	})
	a.Bind(noArg)
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offECl), true)
	a.Load(rC, rCtx, scr(sV0))
	g.ptrTo()
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offERC), true)
	a.Load(rC, rCtx, scr(sRC))
	g.ptrTo()
	inputs := func() {
		a.AddImm(rC, rCtx, int64(off("nativeCtx.jitE")), true)
		a.Load(rS, rCtx, scr(sWin))
		a.MovImm(r9, uint64(regCallEnter))
		a.Load(rW, rCtx, scr(sArgc))
		a.ShiftImm(Lsl, rW, rW, 8, true)
	}
	// A function whose calls go to the JIT, as amd64's: by the bridge, or
	// in place, or Go's.
	cc := func() {
		a.Load(r8, rCtx, off("nativeCtx.jitE")+offECl)
		a.Load(r8, r8, offClCode)
		g.addMem(r8, rCtx, ncCCBase)
	}
	cc()
	a.LoadU8(rD, r8, offCCJITEnters)
	a.Cbz(rD, plain, false)
	// A leaf's calls have no bridge, as amd64's.
	a.Load(rD, rCtx, scr(sRC))
	a.LoadU8(rD, rD, offRCLeaf)
	a.Cbnz(rD, plain, false)
	inputs()
	a.Adr(rK, back)
	a.Load(rJ, rCtx, off("nativeCtx.bridge"))
	a.Br(rJ)
	a.Bind(back)
	// 1 by the bridge; 2 in place (the check's inPlaceCheck); 0 Go's.
	a.CmpImm(rD, 1, true)
	a.BCond(EQ, bridged)
	unlinked := a.NewLabel()
	a.Cbz(rD, unlinked, true)
	a.Load(r8, rCtx, off("nativeCtx.inPlace"))
	a.Store(rCtx, off("nativeCtx.inPlace"), ZR)
	a.CmpImm(r8, 1, true)
	a.BCond(EQ, plain)
	g.incMem(r8, 0, 1)
	a.B(plain)
	// Code the bridge has no link to: in place, as amd64's.
	a.Bind(unlinked)
	cc()
	a.Load(rD, r8, ccRel(off("closureCode.jitReg")))
	a.Cbz(rD, failN, true)
	for _, f := range []string{"jitRegEntry.code", "jitRegEntry.life"} {
		a.Load(rT, rD, off(f))
		a.Cbz(rT, failN, true)
	}
	for _, f := range []string{"jitRegEntry.in", "jitRegEntry.osrAt"} {
		a.Load(rT, rD, off(f))
		a.Cbnz(rT, failN, true)
	}
	for _, f := range []string{"jitRegEntry.invalid", "jitRegEntry.frameOnly"} {
		a.LoadU8(rT, rD, off(f))
		a.Cbnz(rT, failN, false)
	}
	a.Load(rD, rD, off("jitRegEntry.life"))
	a.LoadU8(rT, rD, off("jitEntry.reopt"))
	a.Cbnz(rT, failN, false)
	a.Bind(plain)
	inputs()
	g.jitting, g.entFast, g.callCount = true, true, s.count
	g.enter(enterCall, failN)
	a.Bind(bridged)
	a.Load(rW, rCtx, scr(sArgc))
	a.ShiftImm(Lsl, rW, rW, 8, true)
	g.bridging = true
	g.enter(enterCall, failN)
	g.jitting, g.entFast, g.bridging, g.callCount = false, false, false, 0
	for len(g.calls) != 0 || len(g.near) != 0 {
		fs := append(g.near, g.calls...)
		g.near, g.calls = nil, nil
		for _, f := range fs {
			f()
		}
	}
	for _, l := range g.exits {
		a.Bind(l)
	}
	g.exits = nil
	a.Bind(failN)
	g.windowLeft()
	g.jitRestore()
	a.Load(rK, rCtx, off("nativeCtx.jitL"))
	a.Load(rT, rK, abi.OffIn)
	a.Store(rT, s.stage, ZR)
	a.Load(rT, rK, abi.OffGoSite)
	a.Store(rK, abi.OffGoResume, rT)
	a.Store(rK, abi.OffGoState, ZR)
	a.B(fail)
}
