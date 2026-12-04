package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// jitCall is amd64's (amd64_jitcall.go): rC the address of the function's
// Value, rK the level's context, rCtx its native context; on at cont with
// x0 the level's context, as from jitBack; to leaf with r9 the callee's
// register code and the flags of its kind's compare with regLeafArg; to
// fail with rK the level's context.
func (g *armGen) jitCall(s jitCallSpec, cont, leaf, fail Label) {
	a := g.a
	failN, plain, bridged, back := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Store(rCtx, scr(sSaved), ZR)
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
	a.LoadU8(rD, r9, off("regCode.callIn"))
	a.Cbz(rD, fail, false)
	a.LoadU8(rD, r8, ccRel(off("closureCode.asmTried")))
	a.Cbz(rD, fail, false)
	a.Store(rCtx, scr(sRC), r9)
	// No frame of the handlers' above the level's, room, a frame, no
	// interrupt due, as jitIn's; rS the runtime.
	g.cmpMemImm(rCtx, ncDepth, 0)
	a.BCond(NE, fail)
	a.Load(rD, rS, offRtStackTop)
	a.AddImm(rD, rD, 2, true)
	a.Store(rCtx, scr(sBase), rD)
	a.LoadS32(r8, r9, offRCNumRegs)
	a.Op(Add, r8, r8, rD, true)
	g.cmpMem(r8, rS, offRtStack+8)
	a.BCond(HI, fail)
	a.Load(rD, rCtx, off("nativeCtx.jitDepth"))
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
	a.Load(rC, rCtx, s.desc)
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
	a.Store(rCtx, scr(sArgc), ZR)
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offECl), true)
	a.Load(rC, rCtx, scr(sV0))
	g.ptrTo()
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offERC), true)
	a.Load(rC, rCtx, scr(sRC))
	g.ptrTo()
	g.storeImm(rCtx, s.stage, int64(s.stageAs))
	inputs := func() {
		a.AddImm(rC, rCtx, int64(off("nativeCtx.jitE")), true)
		a.Load(rS, rCtx, scr(sWin))
		a.MovImm(r9, uint64(regCallEnter))
		a.MovImm(rW, 0)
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
	inputs()
	a.Adr(rK, back)
	a.Load(rJ, rCtx, off("nativeCtx.bridge"))
	a.Br(rJ)
	a.Bind(back)
	a.Cbnz(rD, bridged, true)
	cc()
	a.Load(rD, r8, ccRel(off("closureCode.jitReg")))
	a.Cbz(rD, failN, true)
	a.Load(rT, rD, off("jitRegEntry.code"))
	a.Cbz(rT, failN, true)
	for _, f := range []string{"jitRegEntry.invalid", "jitRegEntry.frameOnly", "jitRegEntry.callee"} {
		a.LoadU8(rT, rD, off(f))
		a.Cbnz(rT, failN, false)
	}
	a.Load(rD, rD, off("jitRegEntry.life"))
	a.Cbz(rD, failN, true)
	a.LoadU8(rT, rD, off("jitEntry.entrySlow"))
	a.Cbz(rT, failN, false)
	a.LoadU8(rT, rD, off("jitEntry.reopt"))
	a.Cbnz(rT, failN, false)
	a.Load(rC, rD, off("jitEntry.slowCalls"))
	a.AddImm(rC, rC, 1, true)
	a.Load(rT, rD, off("jitEntry.slowSince"))
	a.Op(Sub, rC, rC, rT, true)
	a.LoadU8(rT, rD, off("jitEntry.slowBackoff"))
	a.MovImm(rW, lay.konst("jitNativeRetry"))
	a.ShiftReg(Lsl, rW, rW, rT, true)
	a.Cmp(rC, rW, true)
	a.BCond(HS, failN)
	g.incMem(rD, off("jitEntry.slowCalls"), 1)
	a.Bind(plain)
	inputs()
	g.jitting, g.entFast, g.callCount = true, true, s.count
	g.enter(enterCall, failN)
	a.Bind(bridged)
	a.MovImm(rW, 0)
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
	g.jitRestore()
	a.Store(rCtx, s.stage, ZR)
	a.Load(rK, rCtx, off("nativeCtx.jitL"))
	a.Load(rT, rK, abi.OffGoSite)
	a.Store(rK, abi.OffGoResume, rT)
	a.Store(rK, abi.OffGoState, ZR)
	a.B(fail)
}
