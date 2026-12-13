package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// linkSaved are the registers of the optimizing tier's code linkIn keeps in
// the level's context's operands (abi.Context's GoArgs, their number
// words) until it has made the call, so that the call of Go it goes on to
// where it does not make it (InLinkFail) finds them as the call left them:
// every allocatable register linkIn's checks and jitSetUp use (mir's
// amd64GPRs). No pointer is kept there for the collector: each is the
// code's, which keeps none in a register alone across a call.
var linkSaved = []Reg{RBX, R8, R9, R10, R12, R13, R15}

// linkIn is where the optimizing tier's code makes a native call of a
// function that has no optimized code (abi.Encoding's LinkInRoutine: mir's call,
// where its link has no entry), as V8's Call builtin jumps to a function's
// baseline code or the interpreter's trampoline: RDI the level's context,
// whose Locals and Stack the call stored (frameOut); the callee's window
// past the VM's stack's top, its function in register 0, a method call's
// receiver in 1 and the arguments from 2, written by the call, and where
// the call goes on where linkIn does not make it, its call of Go, in the
// In words' InLinkFail; RAX the call's continuation in the level's code
// and RCX its description (a GoCallState: its kind and argument count, its
// PC, the functions Go has made the call of there). It makes the call as jitIn makes a call of
// Go of the level's (jitLevel and jitIn's checks of the callee, its frame
// made past the level's frame by enter's copy, run by the handlers) with
// none of a call of Go's work -- the operands written to the context and
// copied to the window, the level's registers saved past its frame -- and
// the callee's frame record returning to linkBack, which returns to the
// continuation as a native callee returns. The call's state is kept as
// jitIn keeps it (the context's GoState, the In words), with the
// continuation and the call of Go in InLinkRet and InLinkFail, so that what
// Go reads of a call jitIn made -- the frames below the callee's
// (jitInMakeFrames), the levels' walk -- it reads of this one, and Go's end
// of the callee's frame goes on at the continuation (vm's jitLinkInEnd).
// Anything it does not make is the call of Go, every register as it was.
// A level the bridge entered (its Native) is Go's call's, which takes it
// over.
func (g *nativeGen) linkIn() {
	a := g.a
	fail, failEarly, failN := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(g.linkInL)
	for i, r := range linkSaved {
		a.Store(RDI, abi.OffGoArgs+int32(i)*16, r)
	}
	a.Store(RDI, abi.OffGoState, RCX)
	a.Load(R8, RDI, abi.OffIn)
	a.Store(R8, abi.OffInLinkRet, RAX)
	a.StoreImm(R8, abi.OffInLive, 0)
	a.StoreImm(R8, abi.OffInSnap, 0)
	a.CmpMemImm8(RDI, abi.OffNative, 0)
	a.Jcc(CondNE, failEarly)
	g.jitLevel(failEarly)
	// The call's kind and argument count, from its description.
	a.Load(R8, RDI, abi.OffGoState)
	a.Load(R9, R8, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.MovRR(RAX, R9)
	a.ShiftImm(Shr, RAX, uint8(abi.GoOpKindShift), true)
	a.MovZX8(RAX, RAX)
	a.Store(R10, scr(sKind), RAX)
	a.MovRR(RDX, R9)
	a.ShiftImm(Shr, RDX, uint8(abi.GoOpArgcShift), true)
	a.MovZX8(RDX, RDX)
	a.Store(R10, scr(sArgc), RDX)
	// The callee's window, at the stack's top: the level's frame ends there
	// (jitLevel's levelEndAt), the call's record in its last two slots.
	a.Load(RSI, R10, ncRT)
	a.Load(RDX, RSI, offRtStackTop)
	a.Store(R10, scr(sBase), RDX)
	a.ShiftImm(Shl, RDX, 4, true)
	a.AddMem(RDX, RSI, offRtStack)
	a.Store(R10, scr(sV1), RDX)
	// The callee, its register 0: a function of a closure, not bound nor
	// with what only some functions have, of this realm, whose register
	// code the handlers may enter so (regCode's jitIn), which the JIT does
	// not take, with no typed code, learned by Go as its native callers'
	// callee (closureCode's jitInKnown), whose call Go has made here
	// (GoCallState's JITInSeen) -- as jitIn checks it.
	a.Load(R9, RDX, 0)
	a.CmpMem(R9, R10, ncObjBits, true)
	a.Jcc(CondNE, fail)
	a.Load(RSI, RDX, 8)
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
	a.LoadU8(RDX, R8, offCCJITEnters)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, fail)
	a.Load(R9, R8, offCCReg)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, fail)
	a.LoadU8(RDX, R9, off("regCode.jitIn"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, fail)
	a.CmpMemImm8(R8, ccRel(off("closureCode.regTyped")), 0)
	a.Jcc(CondNE, fail)
	a.LoadU8(RDX, R8, ccRel(off("closureCode.asmTried")))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, fail)
	a.LoadU8(RDX, R8, ccRel(off("closureCode.jitInKnown")))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, fail)
	seen := a.NewLabel()
	a.Load(RDX, RCX, off("closure.fn"))
	a.Load(R11, RDI, abi.OffGoState)
	a.Load(R11, R11, int32(unsafe.Offsetof(abi.GoCallState{}.JITInSeen)))
	a.Op(Test, R11, R11, true)
	a.Jcc(CondE, fail)
	n := int32(len(abi.JITInSeen{}))
	for k := range n {
		a.CmpMem(RDX, R11, 8*k, true)
		a.Jcc(CondE, seen)
	}
	a.CmpMemImm8(R11, 8*(n-1), -1)
	a.Jcc(CondNE, fail)
	a.Bind(seen)
	a.Store(R10, scr(sRC), R9)
	// A method's call of a function that coerces its this, of an object
	// alone, entered with it as it is (regCallObjThis).
	thisOK := a.NewLabel()
	a.CmpMemImm8(R10, scr(sKind), 0)
	a.Jcc(CondE, thisOK)
	a.LoadU8(RDX, R9, off("regCode.coerceThis"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, thisOK)
	a.Load(RDX, R10, scr(sV1))
	a.Load(RDX, RDX, 16)
	a.CmpMem(RDX, R10, ncObjBits, true)
	a.Jcc(CondNE, fail)
	a.Bind(thisOK)
	// Room for the callee's registers past the window; a frame past the
	// depth in the block at hand; no interrupt due: what enter would leave
	// to Go, as jitIn checks them.
	a.Load(RDX, R10, scr(sBase))
	a.LoadS32(R8, R9, offRCNumRegs)
	a.Op(Add, R8, RDX, true)
	a.CmpMem(R8, RSI, offRtStack+8, true)
	a.Jcc(CondA, fail)
	a.Load(RDX, RDI, abi.OffIn)
	a.Load(RDX, RDX, abi.OffInDepth)
	a.CmpMem(RDX, RSI, offRtMaxFrames, true)
	a.Jcc(CondGE, fail)
	a.CmpMemImm8(RSI, offRtInterrupt, 1)
	a.Jcc(CondLE, fail)
	a.ShiftImm(Shr, RDX, uint8(frameBlockShift), true)
	a.CmpMem(RDX, RSI, offRtFrames+8, true)
	a.Jcc(CondAE, fail)
	// The call is made from the level's own code, no callee it inlined.
	a.StoreImm(R10, scr(sSaved), 0)
	g.jitSetUp()
	// The stack's top the level's frame's end, the window's start, which
	// the callee's return gives back (linkBack): jitSetUp's is jitIn's, two
	// slots below a window it lays past the level's frame.
	a.Load(RAX, RDI, scr(sBase))
	a.Store(RSI, abi.OffInBaseTop, RAX)
	a.ShiftImm(Shl, RAX, 4, true)
	a.AddMem(RAX, R9, offRtStack)
	a.Store(RDI, scr(sWin), RAX)
	// A plain call's this: the global object for a function that coerces
	// it, as a call handler's cache gives it (regCallThis), else undefined.
	thisDone, undef := a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, scr(sKind), 0)
	a.Jcc(CondNE, thisDone)
	a.Load(R8, RDI, scr(sRC))
	a.LoadU8(RDX, R8, off("regCode.coerceThis"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, undef)
	g.jitCopy(1, func() {
		a.Load(RCX, RDI, ncRT)
		a.Load(RCX, RCX, rtRel(off("Runtime.Realm")))
		a.Lea(RCX, RCX, off("Realm.globalThis"))
	})
	a.Jmp(thisDone)
	a.Bind(undef)
	a.Load(RAX, RDI, scr(sWin))
	a.Load(R8, RDI, ncUndef)
	a.Store(RAX, 16, R8)
	a.Lea(RAX, RAX, 24)
	a.Op(Xor, RCX, RCX, true)
	g.ptrTo()
	a.Bind(thisDone)
	// The entry the frame is made from: the callee's closure and register
	// code, each pointer word through the barrier.
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offECl)
	a.Load(RCX, RDI, scr(sV0))
	g.ptrTo()
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offERC)
	a.Load(RCX, RDI, scr(sRC))
	g.ptrTo()
	a.Lea(RCX, RDI, off("nativeCtx.jitE"))
	a.Load(RSI, RDI, scr(sWin))
	a.MovImm(R9, uint64(regCallEnter))
	a.Load(RAX, RDI, scr(sArgc))
	a.ShiftImm(Shl, RAX, 8, true)
	g.jitting, g.linking, g.entFast, g.callCount = true, true, true, off("jitState.linkIns")
	g.enter(enterCall, failN)
	g.jitting, g.linking, g.entFast, g.callCount = false, false, false, 0
	g.linkLaid()
	// What enter leaves to Go, RDI the native context, is left before the
	// callee's frame is made: the call of Go, as is anything the checks
	// above refuse, RDI the level's context.
	for _, l := range g.exits {
		a.Bind(l)
	}
	g.exits = nil
	a.Bind(failN)
	g.jitRestore()
	a.Load(RDI, RDI, off("nativeCtx.jitL"))
	a.Bind(fail)
	g.jitUnlevel()
	a.Bind(failEarly)
	// The call of Go, as the call left it: the registers it kept, the
	// level's window and operands' first, no call of the handlers' under
	// way.
	a.StoreImm(RDI, abi.OffGoState, 0)
	a.Load(RAX, RDI, abi.OffIn)
	a.Load(R11, RAX, abi.OffInLinkFail)
	a.StoreImm(RAX, abi.OffInLinkRet, 0)
	for i, r := range linkSaved {
		a.Load(r, RDI, abi.OffGoArgs+int32(i)*16)
	}
	a.Load(RSI, RDI, abi.OffLocals)
	a.Load(RDX, RDI, abi.OffStack)
	a.JmpReg(R11)
}

// linkBack is where the callee of a native call linkIn made returns, its
// frame popped (retPop), the value in RAX and RCX: what jitBack does but
// for the call's result -- the budget the runtime's again, the stack's top
// the level's frame's end, what jitSetUp raised put back (jitRestore), the
// loop's top frame the record's caller, the native context's level the one
// before -- and then the level's return as every native callee's return
// leaves it (mir's returnTail): the value in RAX and RCX, R8 the window
// that ended, RSI and RDX the level's window and operands' first, RDI its
// context, on at the call's continuation (InLinkRet), the call's
// description cleared and its mark (ExitNative) with it.
func (g *nativeGen) linkBack() {
	a := g.a
	a.Align(16)
	a.Bind(g.linkBackL)
	var after Label
	g.contIn(&after)
	g.callerState(1)
	a.Bind(after)
	a.Load(R9, RDI, ncRT)
	a.Store(R9, offRtBackEdges, R11)
	a.Store(RDI, ncBudget, R11)
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(RCX, RDX, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInBaseTop)
	a.Store(R9, offRtStackTop, RCX)
	g.jitRestore()
	// Its Go frame the one at the frame depth linkIn found.
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(RSI, RDX, abi.OffIn)
	a.Load(RSI, RSI, abi.OffInDepth0)
	a.Lea(RSI, RSI, -1)
	a.Load(R9, RDI, ncRT)
	g.goFrame(RSI)
	a.Store(RDI, ncNF, RSI)
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(RCX, RDX, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInPrevNL)
	a.Store(RDI, off("nativeCtx.jitL"), RCX)
	a.MovRR(R10, RDI)
	g.jitUnframed(RDX)
	a.StoreImm(RDX, abi.OffGoState, 0)
	a.StoreImm(RDX, abi.OffGoStatus, 0)
	a.StoreImm(RDX, abi.OffExitKind, 0)
	// The return's registers, the value from the scratch.
	a.Load(R8, RDX, abi.OffIn)
	a.Load(R11, R8, abi.OffInLinkRet)
	a.StoreImm(R8, abi.OffInLinkRet, 0)
	a.Load(R8, R8, abi.OffInBaseTop)
	a.ShiftImm(Shl, R8, 4, true)
	a.AddMem(R8, RDX, abi.OffStackBase)
	a.Load(RAX, R10, scr(sV0))
	a.Load(RCX, R10, scr(sV1))
	a.MovRR(RDI, RDX)
	a.MovRR(R9, RDI)
	a.Load(RSI, RDI, abi.OffLocals)
	a.Load(RDX, RDI, abi.OffStack)
	a.JmpReg(R11)
	g.linkLaid()
}

// linkLaid lays what linkIn's and linkBack's copies of enter and contIn
// left out of line, past them.
func (g *nativeGen) linkLaid() {
	for len(g.late) != 0 || len(g.calls) != 0 || len(g.near) != 0 {
		fs := append(append(g.late, g.near...), g.calls...)
		g.late, g.near, g.calls = nil, nil, nil
		for _, f := range fs {
			f()
		}
	}
}
