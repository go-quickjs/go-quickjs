package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// linkSavedARM and linkSavedF are amd64's linkSaved and linkSavedX: mir's
// arm64GPRs and arm64FPRs, kept in the level's In words (InSave, InSaveF)
// until linkIn or linkTail has made the call.
var (
	linkSavedARM = []Reg{3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 19, 20, 21, 22, 23, 24, 25}
	linkSavedF   = func() (fs []FReg) {
		for f := FReg(3); f <= 31; f++ {
			fs = append(fs, f)
		}
		return fs
	}()
)

func init() {
	if len(linkSavedARM) > saveLocals || len(linkSavedF) > abi.InSaveWords {
		panic("nativegen: the In words' InSave too small for arm64 linkTail's registers")
	}
}

// linkSave keeps linkSavedARM in the In words at in.
func (g *armGen) linkSave(in Reg) {
	for i, r := range linkSavedARM {
		g.a.Store(in, saveAt(i), r)
	}
}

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
	a.Load(rJ, Reg(0), abi.OffIn)
	g.linkSave(rJ)
	a.Store(Reg(0), abi.OffGoState, Reg(17))
	a.Store(rJ, abi.OffInLinkRet, Reg(15))
	a.Store(rJ, abi.OffInLive, ZR)
	a.Store(rJ, abi.OffInSnap, ZR)
	a.Load(rT, Reg(0), abi.OffRegion)
	a.Load(rT, rT, off("jitState.bridged"))
	a.Cbnz(rT, failEarly, true)
	g.jitLevel(failEarly)
	// The call's kind and argument count, as amd64's.
	a.Load(r8, rK, abi.OffGoState)
	a.Load(r9, r8, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.Ubfx(rW, r9, uint8(abi.GoOpKindShift), 8)
	a.Store(rCtx, scr(sKind), rW)
	a.Ubfx(rD, r9, uint8(abi.GoOpArgcShift), 8)
	a.Store(rCtx, scr(sArgc), rD)
	// The callee's window at the stack's top, its operands, as amd64's.
	a.Load(rS, rCtx, ncRT)
	a.Load(rD, rS, offRtStackTop)
	a.Store(rCtx, scr(sBase), rD)
	a.Load(rT, rS, offRtStack)
	a.AddLsl(rC, rT, rD, 3)
	a.Store(rCtx, scr(sV1), rC)
	g.linkCall(false, fail, failN)
	g.linkFail(false, fail, failN, failEarly)
}

// linkTail is amd64's: x0 the level's context, x1 its window, x15 the
// call's kind and argument count, x17 the level's depth word, the call's
// exit in the In words' InLinkFail.
func (g *armGen) linkTail() {
	a := g.a
	fail, failEarly, failN := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.farBarrier = true
	defer func() { g.farBarrier = false }()
	a.Bind(g.linkTailL)
	a.Load(rJ, Reg(0), abi.OffIn)
	g.linkSave(rJ)
	for i, f := range linkSavedF {
		a.StoreF(rJ, abi.OffInSaveF+int32(8*i), f)
	}
	a.Store(rJ, saveAt(saveOp), Reg(15))
	a.Store(rJ, saveAt(saveDepth), Reg(17))
	for _, w := range []struct {
		at  int
		off int32
	}{{saveLocals, abi.OffLocals}, {saveStack, abi.OffStack}, {saveCode, abi.OffCode}} {
		a.Load(rT, Reg(0), w.off)
		a.Store(rJ, saveAt(w.at), rT)
	}
	a.Load(rD, Reg(0), abi.OffStackTop)
	a.Load(rT, rD, 0)
	a.Store(rJ, saveAt(saveTop), rT)
	a.Store(rJ, abi.OffInLive, ZR)
	a.Store(rJ, abi.OffInSnap, ZR)
	a.Load(rT, Reg(0), abi.OffRegion)
	a.Load(rT, rT, off("jitState.bridged"))
	a.Cbnz(rT, failEarly, true)
	// The call that made the level, linked, as amd64's.
	a.Load(rS, Reg(1), -32)
	a.Load(rD, rS, -abi.CallMarkerSize)
	a.CmpImm(rD, 0, true)
	a.BCond(GE, failEarly)
	a.Load(r8, rS, -abi.CallMarkerSize-abi.CallLinkSize)
	a.Store(Reg(0), abi.OffGoState, r8)
	a.Store(rJ, abi.OffInLinkRet, rS)
	// The level's frame given up, as amd64's.
	a.LoadU32(rD, rS, -abi.CallMarkerSize)
	a.Store(Reg(0), abi.OffCode, rD)
	a.Load(rD, Reg(1), -8)
	a.Store(Reg(0), abi.OffLocals, rD)
	a.Load(rD, Reg(1), -16)
	a.Store(Reg(0), abi.OffStack, rD)
	a.Load(rT, Reg(0), abi.OffStackBase)
	a.Op(Sub, rD, Reg(1), rT, true)
	a.ShiftImm(Lsr, rD, rD, 3, true)
	a.Load(rT, Reg(0), abi.OffStackTop)
	a.Store(rT, 0, rD)
	g.jitLevel(failEarly)
	// The call made from the caller's own code, as amd64's.
	a.Load(rJ, rK, abi.OffIn)
	a.Load(rD, rJ, saveAt(saveDepth))
	a.ShiftImm(Lsr, rD, rD, uint8(abi.DepthShift), true)
	a.AddImm(rD, rD, -1, true)
	g.cmpMem(rD, rJ, abi.OffInDepth)
	a.BCond(NE, fail)
	a.Load(rT, rJ, saveAt(saveOp))
	a.Ubfx(rD, rT, 8, 8)
	a.Store(rCtx, scr(sKind), rD)
	a.Ubfx(rD, rT, 0, 8)
	a.Store(rCtx, scr(sArgc), rD)
	a.AddImm(rD, rK, int64(abi.OffGoArgs), true)
	a.Store(rCtx, scr(sV1), rD)
	a.Load(rD, rJ, saveAt(saveTop))
	a.AddImm(rD, rD, bytecode.RFrameRecRegs, true)
	a.Store(rCtx, scr(sBase), rD)
	g.linkCall(true, fail, failN)
	g.linkFail(true, fail, failN, failEarly)
}

// linkCall is amd64's: rK the level's context, rCtx the native context.
func (g *armGen) linkCall(tail bool, fail, failN Label) {
	a := g.a
	// The callee, as amd64's.
	a.Load(rC, rCtx, scr(sV1))
	a.Load(r9, rC, 0)
	g.valToFuncData(rD, r9, r8, fail)
	a.LoadU8(r8, rD, offFDBound)
	a.Cbnz(r8, fail, false)
	a.Load(rT, rD, offFDExtra)
	a.Cbnz(rT, fail, true)
	a.Load(rC, rD, offFDClosure)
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
	if tail {
		// One the interpreter gives a frame up for, as amd64's.
		a.LoadU8(rD, r9, off("regCode.wide"))
		a.Cbz(rD, fail, false)
		a.LoadS32(rD, r9, off("regCode.locals"))
		a.Cbnz(rD, fail, false)
		a.Load(rD, rC, off("closure.fn"))
		a.LoadU8(rD, rD, off("Function.Strict"))
		a.Cbz(rD, fail, false)
	}
	if !tail {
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
	}
	a.Store(rCtx, scr(sRC), r9)
	// A method's call of a function that coerces its this, of an object
	// alone, its receiver the operand after the function.
	thisOK := a.NewLabel()
	a.Load(rT, rCtx, scr(sKind))
	a.Cbz(rT, thisOK, true)
	a.LoadU8(rD, r9, off("regCode.coerceThis"))
	a.Cbz(rD, thisOK, false)
	a.Load(rD, rCtx, scr(sV1))
	recvOff := int32(8)
	if tail {
		recvOff = 16 // GoArgs[1].Num
	}
	a.Load(rD, rD, recvOff)
	a.Load(rT, rCtx, ncObjBits)
	a.Op(Eor, rT, rD, rT, true)
	a.ShiftImm(Lsr, rT, rT, 32, true)
	a.Cbnz(rT, fail, true)
	a.Bind(thisOK)
	// Room past the window, a frame, no interrupt due, as amd64's.
	a.Load(rD, rCtx, scr(sBase))
	a.LoadS32(r8, r9, offRCNumRegs)
	a.Op(Add, r8, r8, rD, true)
	g.cmpMem(r8, rS, offRtStackEnd)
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
	// The stack's top the callee's return gives back, as amd64's; the
	// window.
	if tail {
		a.Load(rT, r9, offRtStackTop)
	} else {
		a.Load(rT, rCtx, scr(sBase))
	}
	a.Store(rD, abi.OffInBaseTop, rT)
	a.Load(rT, rCtx, scr(sBase))
	a.Load(rC, r9, offRtStack)
	a.AddLsl(rC, rC, rT, 3)
	a.Store(rCtx, scr(sWin), rC)
	goArgs := func(i int32) func() {
		return func() {
			a.Load(rC, rCtx, off("nativeCtx.jitL"))
			a.AddImm(rC, rC, int64(abi.OffGoArgs+16*i), true)
		}
	}
	if tail {
		// Raise stackHigh past the window slots linkTail writes before enter
		// can bail to failN.
		a.Load(r8, rCtx, scr(sRC))
		a.LoadS32(rC, r8, offRCParams)
		a.Load(rW, rCtx, scr(sArgc))
		a.Cmp(rW, rC, true)
		minOK := a.NewLabel()
		a.BCond(LE, minOK)
		a.MovRR(rW, rC)
		a.Bind(minOK)
		a.Store(rCtx, scr(sEnd), rW)
		a.AddImm(rW, rW, 2, true)
		g.addMem(rW, rCtx, scr(sBase))
		hiOK := a.NewLabel()
		g.cmpMem(rW, r9, offRtStackHigh)
		a.BCond(LE, hiOK)
		a.Store(r9, offRtStackHigh, rW)
		a.Bind(hiOK)
		g.jitCopy(0, goArgs(0))
	}
	// A plain call's this, a method's linkTail's receiver, as amd64's.
	thisDone, undef, own := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(rT, rCtx, scr(sKind))
	a.Cbnz(rT, own, true)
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
	a.Store(rW, 8, r8)
	a.B(thisDone)
	a.Bind(own)
	if tail {
		g.jitCopy(1, goArgs(1))
	}
	a.Bind(thisDone)
	if tail {
		// Its arguments, as amd64's.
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
			a.Load(rC, rCtx, off("nativeCtx.jitL"))
			a.Load(rD, rCtx, scr(sI))
			a.AddLsl(rC, rC, rD, 4)
			a.AddImm(rC, rC, int64(abi.OffGoArgs+32), true)
		}, func() {
			a.Load(rD, rCtx, scr(sI))
			a.Load(rW, rCtx, scr(sWin))
			a.AddLsl(rW, rW, rD, 3)
			a.AddImm(rW, rW, 16, true)
		})
		g.incMem(rCtx, scr(sI), 1)
		a.B(next)
		a.Bind(done)
	}
	// The entry the frame is made from, as amd64's.
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offECl), true)
	a.Load(rC, rCtx, scr(sV0))
	g.ptrTo()
	a.AddImm(rW, rCtx, int64(off("nativeCtx.jitE")+offERC), true)
	a.Load(rC, rCtx, scr(sRC))
	g.ptrTo()
	a.Load(rC, rCtx, scr(sV1))
	a.LoadU32(rC, rC, 0)
	a.Store32(rCtx, off("nativeCtx.jitE")+offECallee, rC)
	a.AddImm(rC, rCtx, int64(off("nativeCtx.jitE")), true)
	a.Load(rS, rCtx, scr(sWin))
	a.MovImm(r9, uint64(regCallEnter))
	a.Load(rW, rCtx, scr(sArgc))
	a.ShiftImm(Lsl, rW, rW, 8, true)
	g.jitting, g.linking, g.callCount = true, true, off("jitState.linkIns")
	if tail {
		g.callCount = off("jitState.linkTails")
	}
	g.enter(enterCall, failN)
	g.jitting, g.linking, g.callCount = false, false, 0
	g.linkLaid()
}

// linkFail is amd64's: what enter leaves to Go, before the callee's frame
// is made, and anything the checks refuse, on where the code said, as it
// left it.
func (g *armGen) linkFail(tail bool, fail, failN, failEarly Label) {
	a := g.a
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
	a.Store(Reg(0), abi.OffGoState, ZR)
	a.Load(rT, Reg(0), abi.OffIn)
	a.Load(rJ, rT, abi.OffInLinkFail)
	a.Store(rT, abi.OffInLinkRet, ZR)
	if tail {
		for _, w := range []struct {
			at  int
			off int32
		}{{saveLocals, abi.OffLocals}, {saveStack, abi.OffStack}, {saveCode, abi.OffCode}} {
			a.Load(rD, rT, saveAt(w.at))
			a.Store(Reg(0), w.off, rD)
		}
		a.Load(rC, Reg(0), abi.OffStackTop)
		a.Load(rD, rT, saveAt(saveTop))
		a.Store(rC, 0, rD)
		for i, f := range linkSavedF {
			a.LoadF(f, rT, abi.OffInSaveF+int32(8*i))
		}
	}
	// rT, x6, is among the registers kept: the In words in rK, x17, for
	// their reads.
	a.MovRR(rK, rT)
	for i, r := range linkSavedARM {
		a.Load(r, rK, saveAt(i))
	}
	a.Load(Reg(1), Reg(0), abi.OffLocals)
	a.Load(Reg(2), Reg(0), abi.OffStack)
	a.Br(rJ)
}

// linkBack is amd64's: the return of a callee linkIn ran to the call's
// continuation as every native callee's return leaves it (mir's
// returnTail): the 8-byte value in x15, x4 the window that ended, x1 and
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
	g.storeStackTop(r9, rC, rT)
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
	a.AddLsl(r8, rT, r8, 3)
	a.Load(Reg(15), rCtx, scr(sV0))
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
	for len(g.late) != 0 || len(g.calls) != 0 || len(g.near) != 0 {
		fs := append(append(g.late, g.near...), g.calls...)
		g.late, g.near, g.calls = nil, nil, nil
		for _, f := range fs {
			f()
		}
	}
}
