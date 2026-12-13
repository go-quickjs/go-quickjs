package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// linkSavedARM is amd64's linkSaved: the registers of mir's arm64GPRs
// linkIn's checks and jitSetUp use, kept in the level's context's operands
// until it has made the call.
var linkSavedARM = []Reg{3, 4, 5, 6, 7, 19, 20, 21, 22, 23, 24, 25}

// linkIn is amd64's (amd64_linkin.go): x0 the level's context, x15 the
// call's continuation and x17 its description, the call of Go it was in
// the In words' InLinkFail; rK holds the level's context and rCtx the
// native context while the call is checked; anything refused goes to that
// call of Go with x0 the level's context, x1 and x2 its window and
// operands' first, and the registers it kept as they were.
func (g *armGen) linkIn() {
	a := g.a
	fail, failEarly, failN := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.farBarrier = true
	defer func() { g.farBarrier = false }()
	a.Bind(g.linkInL)
	for i, r := range linkSavedARM {
		a.Store(Reg(0), abi.OffGoArgs+int32(i)*16, r)
	}
	a.Store(Reg(0), abi.OffGoState, Reg(17))
	a.Load(r8, Reg(0), abi.OffIn)
	a.Store(r8, abi.OffInLinkRet, Reg(15))
	a.Store(r8, abi.OffInLive, ZR)
	a.Store(r8, abi.OffInSnap, ZR)
	a.Load(rT, Reg(0), abi.OffNative)
	a.Cbnz(rT, failEarly, true)
	g.jitLevel(failEarly)
	// The call's kind and argument count, as amd64's.
	a.Load(r8, rK, abi.OffGoState)
	a.Load(r9, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.Ubfx(rW, r9, uint8(abi.GoOpKindShift), 8)
	a.Store(rCtx, scr(sKind), rW)
	a.Ubfx(rD, r9, uint8(abi.GoOpArgcShift), 8)
	a.Store(rCtx, scr(sArgc), rD)
	// The callee's window at the stack's top, as amd64's.
	a.Load(rS, rCtx, ncRT)
	a.Load(rD, rS, offRtStackTop)
	a.Store(rCtx, scr(sBase), rD)
	a.Load(rT, rS, offRtStack)
	a.AddLsl(rC, rT, rD, 4)
	a.Store(rCtx, scr(sV1), rC)
	// The callee, its register 0, as amd64's.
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
	a.LoadU8(rD, r8, ccRel(off("closureCode.jitInKnown")))
	a.Cbz(rD, fail, false)
	seen := a.NewLabel()
	a.Load(rD, rC, off("closure.fn"))
	a.Load(rJ, rK, abi.OffGoState)
	a.Load(rJ, rJ, int32(unsafe.Offsetof(abi.GoCallState{}.JITInSeen)))
	a.Cbz(rJ, fail, true)
	n := int32(len(abi.JITInSeen{}))
	for k := range n {
		g.cmpMem(rD, rJ, 8*k)
		a.BCond(EQ, seen)
	}
	a.Load(rT, rJ, 8*(n-1))
	a.CmpImm(rT, -1, true)
	a.BCond(NE, fail)
	a.Bind(seen)
	a.Store(rCtx, scr(sRC), r9)
	// A method's call of a function that coerces its this, of an object
	// alone, its receiver the window's register 1.
	thisOK := a.NewLabel()
	a.Load(rT, rCtx, scr(sKind))
	a.Cbz(rT, thisOK, true)
	a.LoadU8(rD, r9, off("regCode.coerceThis"))
	a.Cbz(rD, thisOK, false)
	a.Load(rD, rCtx, scr(sV1))
	a.Load(rD, rD, 16)
	g.cmpMem(rD, rCtx, ncObjBits)
	a.BCond(NE, fail)
	a.Bind(thisOK)
	// Room past the window, a frame, no interrupt due, as amd64's.
	a.Load(rD, rCtx, scr(sBase))
	a.LoadS32(r8, r9, offRCNumRegs)
	a.Op(Add, r8, r8, rD, true)
	g.cmpMem(r8, rS, offRtStack+8)
	a.BCond(HI, fail)
	a.Load(rD, rK, abi.OffIn)
	a.Load(rD, rD, abi.OffInDepth)
	g.cmpMem(rD, rS, offRtMaxFrames)
	a.BCond(GE, fail)
	g.cmpMemImm(rS, offRtInterrupt, 1)
	a.BCond(LE, fail)
	a.ShiftImm(Lsr, rD, rD, uint8(frameBlockShift), true)
	g.cmpMem(rD, rS, offRtFrames+8)
	a.BCond(HS, fail)
	a.Store(rCtx, scr(sSaved), ZR)
	g.jitSetUp()
	// The stack's top the window's start, as amd64's; the window.
	a.Load(rT, rCtx, scr(sBase))
	a.Store(rD, abi.OffInBaseTop, rT)
	a.Load(rC, r9, offRtStack)
	a.AddLsl(rC, rC, rT, 4)
	a.Store(rCtx, scr(sWin), rC)
	// A plain call's this, as amd64's.
	thisDone, undef := a.NewLabel(), a.NewLabel()
	a.Load(rT, rCtx, scr(sKind))
	a.Cbnz(rT, thisDone, true)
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
	a.Bind(thisDone)
	// The entry the frame is made from, as amd64's.
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offECl), true)
	a.Load(rC, rCtx, scr(sV0))
	g.ptrTo()
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offERC), true)
	a.Load(rC, rCtx, scr(sRC))
	g.ptrTo()
	a.AddImm(rC, rCtx, int64(off("nativeCtx.jitE")), true)
	a.Load(rS, rCtx, scr(sWin))
	a.MovImm(r9, uint64(regCallEnter))
	a.Load(rW, rCtx, scr(sArgc))
	a.ShiftImm(Lsl, rW, rW, 8, true)
	g.jitting, g.linking, g.entFast, g.callCount = true, true, true, off("jitState.linkIns")
	g.enter(enterCall, failN)
	g.jitting, g.linking, g.entFast, g.callCount = false, false, false, 0
	g.linkLaid()
	// What enter leaves to Go, before the callee's frame is made, and
	// anything the checks refuse: the call of Go, as the call left it.
	for _, l := range g.exits {
		a.Bind(l)
	}
	g.exits = nil
	a.Bind(failN)
	g.jitRestore()
	a.Bind(fail)
	a.Load(Reg(0), rCtx, off("nativeCtx.jitL"))
	g.jitUnlevel()
	a.Bind(failEarly)
	a.Store(Reg(0), abi.OffGoState, ZR)
	a.Load(rT, Reg(0), abi.OffIn)
	a.Load(rJ, rT, abi.OffInLinkFail)
	a.Store(rT, abi.OffInLinkRet, ZR)
	for i, r := range linkSavedARM {
		a.Load(r, Reg(0), abi.OffGoArgs+int32(i)*16)
	}
	a.Load(Reg(1), Reg(0), abi.OffLocals)
	a.Load(Reg(2), Reg(0), abi.OffStack)
	a.Br(rJ)
}

// linkBack is amd64's: the return of a callee linkIn ran to the call's
// continuation as every native callee's return leaves it (mir's
// returnTail): the value in x15 and x17, x4 the window that ended, x1 and
// x2 the level's window and operands' first, x0 and x5 its context, on at
// x16, the call's continuation (InLinkRet).
func (g *armGen) linkBack() {
	a := g.a
	a.Bind(g.linkBackL)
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
	a.Load(rC, rD, abi.OffIn)
	a.Load(rC, rC, abi.OffInPrevNL)
	a.Store(rCtx, off("nativeCtx.jitL"), rC)
	g.jitUnframed(rD, rCtx)
	a.Store(rD, abi.OffGoState, ZR)
	a.Store(rD, abi.OffGoStatus, ZR)
	a.Store(rD, abi.OffExitKind, ZR)
	a.Load(r8, rD, abi.OffIn)
	a.Load(rJ, r8, abi.OffInLinkRet)
	a.Store(r8, abi.OffInLinkRet, ZR)
	a.Load(r8, r8, abi.OffInBaseTop)
	a.Load(rT, rD, abi.OffStackBase)
	a.AddLsl(r8, rT, r8, 4)
	a.Load(Reg(15), rCtx, scr(sV0))
	a.Load(Reg(17), rCtx, scr(sV1))
	a.MovRR(Reg(0), rD)
	a.MovRR(r9, Reg(0))
	a.Load(Reg(1), Reg(0), abi.OffLocals)
	a.Load(Reg(2), Reg(0), abi.OffStack)
	a.Br(rJ)
	g.linkLaid()
}

// linkLaid is amd64's: what linkIn's and linkBack's copies left out of
// line, past them.
func (g *armGen) linkLaid() {
	for len(g.calls) != 0 || len(g.near) != 0 {
		fs := append(g.near, g.calls...)
		g.near, g.calls = nil, nil
		for _, f := range fs {
			f()
		}
	}
}
