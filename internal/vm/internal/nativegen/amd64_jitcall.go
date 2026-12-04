package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// The native Call: a builtin of the feedback block's, run for a level of
// the optimizing tier's code, calls a function of the script's as V8's
// builtins call through the Call builtin, on the same stack: the
// callee's frame pushed past the level's on the native frame stack of the
// level's native context, as jitIn pushes the frame of a call the level's
// code makes, its record returning to jitBack, which goes on in the
// builtin, never through Go's entry of a function. Whatever code the
// callee has: its register code, run by the handlers; its optimized code,
// entered by the bridge where the bridge may (bridgeCheck); and, where Go
// would decline that code to the interpreter -- judged slow, its retry not
// due -- its register code run by the handlers in place, the call counted
// toward the retry as Go counts it (vm's jitRegRetrySlow). Where its
// frames leave for Go, Go runs them (vm's jitInRegion) and goes on with
// the builtin's work from where it stood (the builtin's stage).

// jitCallSpec is what a builtin's native Call (jitCall) is given: the
// native context's word holding the builtin's call's description (an
// abi.GoCallState, which jitBack takes as a call of Go's: its keep cell,
// where the answer goes), the level's context's offset of the receiver's
// Value, the native context's word that says, while the callee's frames
// run, what the builtin was doing (stageAs, 0 where the call is refused
// or done), and its count of the calls it made.
type jitCallSpec struct {
	desc, recv, stage, stageAs, count int32
}

// jitCall is the native Call of the function whose Value RCX addresses,
// RDI the level's context and R10 its native context: its this the
// level's Value at s.recv, no arguments, its answer in the description's
// keep cell and on at cont, RDI the level's context, as from jitBack. Its
// callee: a closure's function, not bound and with nothing only some
// functions have, of this realm, with no typed code, whose register code a
// call may enter as a frame (regCode's callIn), its typed code tried. A
// leaf the handlers answer from its code (regCode's leaf of regLeafArg or
// past) goes to leaf, R9 its register code and the flags of its kind's
// compare with regLeafArg, nothing written. Anything refused goes to fail,
// RDI the level's context, with nothing written that Go reads.
func (g *nativeGen) jitCall(s jitCallSpec, cont, leaf, fail Label) {
	a := g.a
	failN, plain, bridged, back := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.StoreImm(R10, scr(sSaved), 0)
	a.Store(R10, scr(sV1), RCX)
	a.Load(R9, RCX, 0)
	a.CmpMem(R9, R10, ncObjBits, true)
	a.Jcc(CondNE, fail)
	a.Load(RSI, RCX, 8)
	a.LoadU16(RDX, RSI, offObjFlags)
	a.OpImm(And, RDX, int32(objHasData), false)
	a.Jcc(CondE, fail)
	a.Load(RDX, RSI, sizeObj+offExtData)
	a.CmpMem(RDX, R10, ncFuncT, true)
	a.Jcc(CondNE, fail)
	a.Load(RDX, RSI, sizeObj+offExtData+8)
	a.LoadU8(R8, RDX, offFDBound)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, fail)
	a.CmpMemImm8(RDX, off("funcData.extra"), 0)
	a.Jcc(CondNE, fail)
	a.Load(RCX, RDX, offFdClosure)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, fail)
	a.Store(R10, scr(sV0), RCX)
	a.Load(RSI, R10, ncRT)
	a.Load(R8, RCX, offClRealm)
	a.CmpMem(R8, RSI, rtRel(off("Runtime.Realm")), true)
	a.Jcc(CondNE, fail)
	a.Load(R8, RCX, offClCode)
	a.AddMem(R8, R10, ncCCBase)
	a.Load(R9, R8, offCCReg)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, fail)
	a.CmpMemImm8(R8, ccRel(off("closureCode.regTyped")), 0)
	a.Jcc(CondNE, fail)
	a.LoadU8(RDX, R9, offRCLeaf)
	a.OpImm(Cmp, RDX, regLeafArg, false)
	a.Jcc(CondAE, leaf)
	a.LoadU8(RDX, R9, off("regCode.callIn"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, fail)
	a.LoadU8(RDX, R8, ccRel(off("closureCode.asmTried")))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, fail)
	a.Store(R10, scr(sRC), R9)
	// No frame of the handlers' above the level's, room, a frame, no
	// interrupt due, as jitIn's.
	a.CmpMemImm8(R10, ncDepth, 0)
	a.Jcc(CondNE, fail)
	a.Load(RDX, RSI, offRtStackTop)
	a.Lea(RDX, RDX, 2)
	a.Store(R10, scr(sBase), RDX)
	a.LoadS32(R8, R9, offRCNumRegs)
	a.Op(Add, R8, RDX, true)
	a.CmpMem(R8, RSI, offRtStack+8, true)
	a.Jcc(CondA, fail)
	a.Load(RDX, R10, off("nativeCtx.jitDepth"))
	a.CmpMem(RDX, RSI, offRtMaxFrames, true)
	a.Jcc(CondGE, fail)
	a.CmpMemImm8(RSI, offRtInterrupt, 1)
	a.Jcc(CondLE, fail)
	a.OpMem(Sub, RDX, RSI, offRtFrameBase, true)
	a.CmpMem(RDX, RSI, offRtCur+8, true)
	a.Jcc(CondAE, fail)
	// The call's description, which jitBack takes as a call of Go's, and
	// where it goes on: cont.
	a.Load(RCX, R10, s.desc)
	a.Store(RDI, abi.OffGoState, RCX)
	a.LeaLabel(RAX, cont)
	a.Store(RDI, abi.OffGoResume, RAX)
	g.jitSetUp()
	// The callee's window at the base: its function, its this, each
	// pointer word through the barrier while the collector marks; enter
	// makes its bindings undefined.
	a.Load(RDX, RDI, scr(sBase))
	a.ShiftImm(Shl, RDX, 4, true)
	a.AddMem(RDX, R9, offRtStack)
	a.Store(RDI, scr(sWin), RDX)
	g.jitCopy(0, func() { a.Load(RCX, RDI, scr(sV1)) })
	g.jitCopy(1, func() {
		a.Load(RCX, RDI, off("nativeCtx.jitL"))
		a.Lea(RCX, RCX, s.recv)
	})
	a.StoreImm(RDI, scr(sArgc), 0)
	// The entry the frame is made from, through the barrier.
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offECl)
	a.Load(RCX, RDI, scr(sV0))
	g.ptrTo()
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offERC)
	a.Load(RCX, RDI, scr(sRC))
	g.ptrTo()
	a.StoreImm(RDI, s.stage, s.stageAs)
	inputs := func() {
		a.Lea(RCX, RDI, off("nativeCtx.jitE"))
		a.Load(RSI, RDI, scr(sWin))
		a.MovImm(R9, uint64(regCallEnter))
		a.Op(Xor, RAX, RAX, false)
	}
	// A function whose calls go to the JIT: its optimized code by the
	// bridge where the bridge may; else in place, where Go would decline
	// its code to the interpreter -- judged slow, not due to be compiled
	// again nor retried -- counted toward the retry as Go counts the
	// calls it declines (jitRegRetrySlow); else Go's.
	cc := func() {
		a.Load(R8, RDI, off("nativeCtx.jitE")+offECl)
		a.Load(R8, R8, offClCode)
		a.AddMem(R8, RDI, ncCCBase)
	}
	cc()
	a.LoadU8(RDX, R8, offCCJITEnters)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, plain)
	inputs()
	a.LeaLabel(R8, back)
	a.JmpMem(RDI, off("nativeCtx.bridge"))
	a.Bind(back)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, bridged)
	cc()
	a.Load(RDX, R8, ccRel(off("closureCode.jitReg")))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, failN)
	a.CmpMemImm8(RDX, off("jitRegEntry.code"), 0)
	a.Jcc(CondE, failN)
	for _, f := range []string{"jitRegEntry.invalid", "jitRegEntry.frameOnly", "jitRegEntry.callee"} {
		a.TestMem8(RDX, off(f), 0xff)
		a.Jcc(CondNE, failN)
	}
	a.Load(RDX, RDX, off("jitRegEntry.life"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, failN)
	a.TestMem8(RDX, off("jitEntry.entrySlow"), 0xff)
	a.Jcc(CondE, failN)
	a.TestMem8(RDX, off("jitEntry.reopt"), 0xff)
	a.Jcc(CondNE, failN)
	// slowCalls+1-slowSince < jitNativeRetry<<slowBackoff, then counted.
	a.Load(RAX, RDX, off("jitEntry.slowCalls"))
	a.Lea(RAX, RAX, 1)
	a.OpMem(Sub, RAX, RDX, off("jitEntry.slowSince"), true)
	a.LoadU8(RCX, RDX, off("jitEntry.slowBackoff"))
	a.MovImm(R8, lay.konst("jitNativeRetry"))
	a.ShiftCL(Shl, R8, true)
	a.Op(Cmp, RAX, R8, true)
	a.Jcc(CondAE, failN)
	a.IncMem(RDX, off("jitEntry.slowCalls"))
	a.Bind(plain)
	inputs()
	g.jitting, g.entFast, g.callCount = true, true, s.count
	g.enter(enterCall, failN)
	a.Bind(bridged)
	a.Op(Xor, RAX, RAX, false)
	g.bridging = true
	g.enter(enterCall, failN)
	g.jitting, g.entFast, g.bridging, g.callCount = false, false, false, 0
	for len(g.late) != 0 || len(g.calls) != 0 || len(g.near) != 0 {
		fs := append(append(g.late, g.near...), g.calls...)
		g.late, g.near, g.calls = nil, nil, nil
		for _, f := range fs {
			f()
		}
	}
	// What enter leaves to Go, RDI the native context, before the callee's
	// frame is made, and what the checks past the set-up refuse: put back,
	// then fail.
	for _, l := range g.exits {
		a.Bind(l)
	}
	g.exits = nil
	a.Bind(failN)
	g.jitRestore()
	a.StoreImm(RDI, s.stage, 0)
	a.Load(RDI, RDI, off("nativeCtx.jitL"))
	a.Load(RAX, RDI, abi.OffGoSite)
	a.Store(RDI, abi.OffGoResume, RAX)
	a.StoreImm(RDI, abi.OffGoState, 0)
	a.Jmp(fail)
}
