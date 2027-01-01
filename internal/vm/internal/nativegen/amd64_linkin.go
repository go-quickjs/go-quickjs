package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// linkSaved are the registers of the optimizing tier's code linkIn and
// linkTail keep in the level's In words (abi.InWords' InSave) until they
// have made the call, so that the code they go back to where they do not
// make it (InLinkFail) finds them as it left them: every register mir's
// allocator assigns (mir's amd64GPRs), which the checks, jitSetUp and the
// barrier's routine (ptrTo, a call of Go) may change. No pointer is kept
// there for the collector: each is the code's, which keeps none in a
// register alone where Go may run. linkSavedX are the float registers it
// assigns (mir's amd64XMMs), which linkTail keeps too (InSaveF): its code
// goes back to an exit that may read them, where linkIn's goes back to a
// call, across which the code keeps none in a register.
var (
	linkSaved  = []Reg{RBX, R8, R9, R10, R12, R13, R15}
	linkSavedX = []XReg{2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
)

// saveLocals..saveDepth and saveAt are defined in offsets.go (shared with
// arm64_linkin.go).
var _ [abi.InSaveWords - 1 - saveDepth]struct{}

// linkSave keeps linkSaved in the In words at in.
func (g *nativeGen) linkSave(in Reg) {
	for i, r := range linkSaved {
		g.a.Store(in, saveAt(i), r)
	}
}

// linkIn is where the optimizing tier's code makes a native call of a
// function that has no optimized code (abi.Encoding's LinkInRoutine: mir's
// call, where its link has no entry), as V8's Call builtin jumps to a
// function's baseline code or the interpreter's trampoline: RDI the level's
// context, whose Locals and Stack the call stored (frameOut); the callee's
// window past the VM's stack's top, its function in register 0, a method
// call's receiver in 1 and the arguments from 2, written by the call, and
// where the call goes on where linkIn does not make it, its call of Go, in
// the In words' InLinkFail; RAX the call's continuation in the level's code
// and RCX its description (a GoCallState: its kind and argument count, its
// PC, the functions Go has made the call of there). It makes the call as
// jitIn makes a call of Go of the level's (jitLevel and jitIn's checks of
// the callee, its frame made past the level's frame by enter's copy, run by
// the handlers) with none of a call of Go's work -- the operands written to
// the context and copied to the window, the level's registers saved past
// its frame -- and the callee's frame record returning to linkBack, which
// returns to the continuation as a native callee returns. The call's state
// is kept as jitIn keeps it (the context's GoState, the In words), with the
// continuation and the call of Go in InLinkRet and InLinkFail, so that what
// Go reads of a call jitIn made -- the frames below the callee's
// (jitInMakeFrames), the levels' walk -- it reads of this one, and Go's end
// of the callee's frame goes on at the continuation (vm's jitLinkInEnd).
// Anything it does not make is the call of Go, every register as it was.
// While a level the bridge entered runs (jitState's bridged), the call is
// Go's, which takes it over: jitLevel would refuse any other level then.
func (g *nativeGen) linkIn() {
	a := g.a
	fail, failEarly, failN := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(g.linkInL)
	a.Load(R11, RDI, abi.OffIn)
	g.linkSave(R11)
	a.Store(RDI, abi.OffGoState, RCX)
	a.Store(R11, abi.OffInLinkRet, RAX)
	a.StoreImm(R11, abi.OffInLive, 0)
	a.StoreImm(R11, abi.OffInSnap, 0)
	a.Load(R8, RDI, abi.OffRegion)
	a.CmpMemImm8(R8, off("jitState.bridged"), 0)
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
	// (jitLevel's levelEndAt), the call's record in its last four slots. Its
	// operands are the window's.
	a.Load(RSI, R10, ncRT)
	a.Load(RDX, RSI, offRtStackTop)
	a.Store(R10, scr(sBase), RDX)
	a.ShiftImm(Shl, RDX, 3, true)
	a.AddMem(RDX, RSI, offRtStack)
	a.Store(R10, scr(sV1), RDX)
	g.linkCall(false, fail, failN)
	g.linkFail(false, fail, failN, failEarly)
}

// linkTail is where a call in tail position goes in the optimizing tier's
// code of a native callee's level deep in the stack (mir's tailDeep) whose
// callee has no optimized code (abi.Encoding's LinkTailRoutine): RDI the
// level's context, whose Locals, Stack and Code the code stored (frameOut),
// RSI its window, the call's operands staged in the context's GoArgs --
// its function, its receiver, its arguments -- RAX the call's kind
// (abi.GoCallMethod for a receiver given, 0 for undefined) 8 bits up and
// its argument count, RCX the level's depth word (abi.LevelDepth), and the
// call's exit in the In words' InLinkFail. As the interpreter gives a frame
// up at such a call (regTail), it gives the level's up -- its caller's
// level on top again, as the level's return leaves it (mir's returnTail):
// the context's Locals, Stack and Code the caller's, from the level's
// frame record and the call marker before its continuation, the stack's
// top the level's window -- and makes the call as linkIn makes the
// caller's call of the level: the caller's call's description, which a
// linked call marker is preceded by (abi.CallMarkerLinked), in the
// context's GoState, the record's continuation in InLinkRet, so that the
// callee returns where the level would have, and Go reads the call as the
// caller's. The callee's window lies past the level's frame, which nothing
// writes until the callee's frame is made, so that anything it does not
// make is the exit, every register and the context's words as they were.
// A call made from frames the caller inlined (the level's depth past the
// caller's by more than one frame), or whose caller's call is not linked,
// is the exit; so is what linkIn does not make.
func (g *nativeGen) linkTail() {
	a := g.a
	fail, failEarly, failN := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(g.linkTailL)
	a.Load(R11, RDI, abi.OffIn)
	g.linkSave(R11)
	for i, x := range linkSavedX {
		a.StoreSD(R11, abi.OffInSaveF+int32(8*i), x)
	}
	a.Store(R11, saveAt(saveOp), RAX)
	a.Store(R11, saveAt(saveDepth), RCX)
	for _, w := range []struct {
		at  int
		off int32
	}{{saveLocals, abi.OffLocals}, {saveStack, abi.OffStack}, {saveCode, abi.OffCode}} {
		a.Load(RAX, RDI, w.off)
		a.Store(R11, saveAt(w.at), RAX)
	}
	a.Load(RCX, RDI, abi.OffStackTop)
	a.Load(RAX, RCX, 0)
	a.Store(R11, saveAt(saveTop), RAX)
	a.StoreImm(R11, abi.OffInLive, 0)
	a.StoreImm(R11, abi.OffInSnap, 0)
	a.Load(R8, RDI, abi.OffRegion)
	a.CmpMemImm8(R8, off("jitState.bridged"), 0)
	a.Jcc(CondNE, failEarly)
	// The call that made the level, by its frame record's continuation
	// (C): linked, its description before its call marker.
	a.Load(RCX, RSI, -32)
	a.Load(RDX, RCX, -abi.CallMarkerSize)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondNS, failEarly)
	a.Load(R8, RCX, -abi.CallMarkerSize-abi.CallLinkSize)
	a.Store(RDI, abi.OffGoState, R8)
	a.Store(R11, abi.OffInLinkRet, RCX)
	// The level's frame given up: the caller's code (the marker's), window
	// and operands' first (the record's), the stack's top the level's
	// window, as its return leaves them.
	a.LoadU32(RDX, RCX, -abi.CallMarkerSize)
	a.Store(RDI, abi.OffCode, RDX)
	a.Load(RDX, RSI, -8)
	a.Store(RDI, abi.OffLocals, RDX)
	a.Load(RDX, RSI, -16)
	a.Store(RDI, abi.OffStack, RDX)
	a.MovRR(RDX, RSI)
	a.OpMem(Sub, RDX, RDI, abi.OffStackBase, true)
	a.ShiftImm(Shr, RDX, 3, true)
	a.Load(RCX, RDI, abi.OffStackTop)
	a.Store(RCX, 0, RDX)
	g.jitLevel(failEarly)
	// The call made from the caller's own code: the level's frame the one
	// past the caller's (jitLevel's InDepth), no inlined frame between.
	a.Load(R11, RDI, abi.OffIn)
	a.Load(RDX, R11, saveAt(saveDepth))
	a.ShiftImm(Shr, RDX, uint8(abi.DepthShift), true)
	a.Lea(RDX, RDX, -1)
	a.CmpMem(RDX, R11, abi.OffInDepth, true)
	a.Jcc(CondNE, fail)
	a.Load(RAX, R11, saveAt(saveOp))
	a.MovRR(RDX, RAX)
	a.ShiftImm(Shr, RDX, 8, true)
	a.MovZX8(RDX, RDX)
	a.Store(R10, scr(sKind), RDX)
	a.MovZX8(RAX, RAX)
	a.Store(R10, scr(sArgc), RAX)
	// The operands where the code staged them; the window four slots past
	// the level's frame's end, the record's room below it.
	a.Lea(RDX, RDI, abi.OffGoArgs)
	a.Store(R10, scr(sV1), RDX)
	a.Load(RDX, R11, saveAt(saveTop))
	a.Lea(RDX, RDX, bytecode.RFrameRecRegs)
	a.Store(R10, scr(sBase), RDX)
	g.linkCall(true, fail, failN)
	g.linkFail(true, fail, failN, failEarly)
}

// linkCall is linkIn's and linkTail's call, R10 the native context jitLevel
// took, RDI the level's context: the callee's checks, of the operands at
// the scratch's sV1 -- its function, a method's receiver after it -- as
// jitIn checks them (a function Go has made the call of at the call,
// JITInSeen, linkIn's alone: a call in tail position is the caller's
// call's), the room for its window at the scratch's sBase, jitSetUp, and
// its frame made by enter's copy -- linkTail's window written first from
// the operands.
func (g *nativeGen) linkCall(tail bool, fail, failN Label) {
	a := g.a
	// The callee: a function of a closure, not bound nor with what only
	// some functions have, of this realm, whose register code the handlers
	// may enter so (regCode's jitIn), which the JIT does not take, with no
	// typed code, learned by Go as its native callers' callee
	// (closureCode's jitInKnown), whose call Go has made here (GoCallState's
	// JITInSeen) -- as jitIn checks it.
	a.Load(RCX, R10, scr(sV1))
	a.Load(R9, RCX, 0)
	g.valToFuncDataCtx(R10, RDX, R9, R8, fail)
	a.LoadU8(R8, RDX, offFDBound)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, fail)
	a.CmpMemImm8(RDX, offFDExtra, 0)
	a.Jcc(CondNE, fail)
	a.Load(RCX, RDX, offFDClosure)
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
	if tail {
		// One the interpreter gives a frame up for at a call in tail
		// position (regTailGives): strict, of the register form's own
		// frame, its locals none apart from its registers.
		a.LoadU8(RDX, R9, off("regCode.wide"))
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, fail)
		a.LoadS32(RDX, R9, off("regCode.locals"))
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondNE, fail)
		a.Load(RDX, RCX, off("closure.fn"))
		a.LoadU8(RDX, RDX, off("Function.Strict"))
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, fail)
	}
	if !tail {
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
	}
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
	recvOff := int32(8)
	if tail {
		recvOff = 16 // GoArgs[1].Num
	}
	a.Load(RDX, RDX, recvOff)
	a.Load(R8, R10, ncObjBits)
	a.Op(Xor, R8, RDX, true)
	a.MovRR32(RDX, R8)
	a.Op(Cmp, R8, RDX, true)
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
	// The stack's top the level's frame's end, which the callee's return
	// gives back (linkBack): linkIn's window's start; linkTail's the given
	// up level's window, its caller's frame's end. jitSetUp's is jitIn's,
	// four slots below a window it lays past the level's frame.
	if tail {
		a.Load(RAX, R9, offRtStackTop)
	} else {
		a.Load(RAX, RDI, scr(sBase))
	}
	a.Store(RSI, abi.OffInBaseTop, RAX)
	a.Load(RAX, RDI, scr(sBase))
	a.ShiftImm(Shl, RAX, 3, true)
	a.AddMem(RAX, R9, offRtStack)
	a.Store(RDI, scr(sWin), RAX)
	goArgs := func(i int32) func() {
		return func() {
			a.Load(RCX, RDI, off("nativeCtx.jitL"))
			a.Lea(RCX, RCX, abi.OffGoArgs+16*i)
		}
	}
	if tail {
		// Raise stackHigh past the window slots linkTail writes before enter
		// can bail to failN.
		a.Load(R8, RDI, scr(sRC))
		a.LoadS32(RCX, R8, offRCParams)
		a.Load(RAX, RDI, scr(sArgc))
		a.Op(Cmp, RAX, RCX, true)
		minOK := a.NewLabel()
		a.Jcc(CondLE, minOK)
		a.MovRR(RAX, RCX)
		a.Bind(minOK)
		a.Store(RDI, scr(sEnd), RAX)
		a.Lea(RAX, RAX, 2)
		a.AddMem(RAX, RDI, scr(sBase))
		hiOK := a.NewLabel()
		a.CmpMem(RAX, R9, offRtStackHigh, true)
		a.Jcc(CondLE, hiOK)
		a.Store(R9, offRtStackHigh, RAX)
		a.Bind(hiOK)
		// linkTail's window: its function, staged first.
		g.jitCopy(0, goArgs(0))
	}
	// A plain call's this: the global object for a function that coerces
	// it, as a call handler's cache gives it (regCallThis), else undefined;
	// a method's, linkTail's, the receiver staged.
	thisDone, undef, own := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, scr(sKind), 0)
	a.Jcc(CondNE, own)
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
	a.Store(RAX, 8, R8)
	a.Jmp(thisDone)
	a.Bind(own)
	if tail {
		g.jitCopy(1, goArgs(1))
	}
	a.Bind(thisDone)
	if tail {
		// Its arguments, as many as it has parameters: enter makes the
		// rest of its bindings undefined, as jitIn's window.
		loop, next, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Load(R8, RDI, scr(sRC))
		a.LoadS32(RCX, R8, offRCParams)
		a.Load(RDX, RDI, scr(sArgc))
		a.Op(Cmp, RDX, RCX, true)
		a.Jcc(CondLE, loop)
		a.MovRR(RDX, RCX)
		a.Bind(loop)
		a.Store(RDI, scr(sEnd), RDX)
		a.StoreImm(RDI, scr(sI), 0)
		a.Bind(next)
		a.Load(RDX, RDI, scr(sI))
		a.CmpMem(RDX, RDI, scr(sEnd), true)
		a.Jcc(CondGE, done)
		g.jitCopyAt(func() {
			a.Load(RCX, RDI, off("nativeCtx.jitL"))
			a.Load(RDX, RDI, scr(sI))
			a.ShiftImm(Shl, RDX, 4, true)
			a.Op(Add, RCX, RDX, true)
			a.Lea(RCX, RCX, abi.OffGoArgs+32)
		}, func() {
			a.Load(RAX, RDI, scr(sI))
			a.ShiftImm(Shl, RAX, 3, true)
			a.AddMem(RAX, RDI, scr(sWin))
			a.Lea(RAX, RAX, 16)
		})
		a.IncMem(RDI, scr(sI))
		a.Jmp(next)
		a.Bind(done)
	}
	// The entry the frame is made from: the callee's closure and register
	// code, each a pointer of Go's, through the barrier.
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offECl)
	a.Load(RCX, RDI, scr(sV0))
	g.ptrTo()
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offERC)
	a.Load(RCX, RDI, scr(sRC))
	g.ptrTo()
	// Store callee Object Ref into jitE.callee for regFrameEnter.
	a.Load(RCX, RDI, scr(sV1))
	a.LoadU32(RCX, RCX, 0)
	a.Store32(RDI, off("nativeCtx.jitE")+offECallee, RCX)
	a.Lea(RCX, RDI, off("nativeCtx.jitE"))
	a.Load(RSI, RDI, scr(sWin))
	a.MovImm(R9, uint64(regCallEnter))
	a.Load(RAX, RDI, scr(sArgc))
	a.ShiftImm(Shl, RAX, 8, true)
	g.jitting, g.linking, g.callCount = true, true, off("jitState.linkIns")
	if tail {
		g.callCount = off("jitState.linkTails")
	}
	g.enter(enterCall, failN)
	g.jitting, g.linking, g.callCount = false, false, 0
	g.linkLaid()
}

// linkFail is where linkIn and linkTail go where they do not make the call:
// what enter leaves to Go, RDI the native context, left before the
// callee's frame is made (failN), and anything the checks refuse, RDI the
// level's context, after jitLevel (fail) or before it (failEarly). They go
// on where the code said (InLinkFail) as the code left it: the registers
// it kept, the level's window and operands' first, no call of the
// handlers' under way -- linkTail's the context's words it changed, the
// VM's stack's top and the float registers too.
func (g *nativeGen) linkFail(tail bool, fail, failN, failEarly Label) {
	a := g.a
	for _, l := range g.exits {
		a.Bind(l)
	}
	g.exits = nil
	a.Bind(failN)
	g.windowLeft()
	g.jitRestore()
	a.Load(RDI, RDI, off("nativeCtx.jitL"))
	a.Bind(fail)
	g.jitUnlevel()
	a.Bind(failEarly)
	a.StoreImm(RDI, abi.OffGoState, 0)
	a.Load(RAX, RDI, abi.OffIn)
	a.Load(R11, RAX, abi.OffInLinkFail)
	a.StoreImm(RAX, abi.OffInLinkRet, 0)
	if tail {
		for _, w := range []struct {
			at  int
			off int32
		}{{saveLocals, abi.OffLocals}, {saveStack, abi.OffStack}, {saveCode, abi.OffCode}} {
			a.Load(RCX, RAX, saveAt(w.at))
			a.Store(RDI, w.off, RCX)
		}
		a.Load(RDX, RDI, abi.OffStackTop)
		a.Load(RCX, RAX, saveAt(saveTop))
		a.Store(RDX, 0, RCX)
		for i, x := range linkSavedX {
			a.LoadSD(x, RAX, abi.OffInSaveF+int32(8*i))
		}
	}
	for i, r := range linkSaved {
		a.Load(r, RAX, saveAt(i))
	}
	a.Load(RSI, RDI, abi.OffLocals)
	a.Load(RDX, RDI, abi.OffStack)
	a.JmpReg(R11)
}

// linkBack is where the callee of a native call linkIn made returns, its
// frame popped (ret), the 8-byte value in RAX: what jitBack does but
// for the call's result -- the budget the runtime's again, the stack's top
// the level's frame's end, what jitSetUp raised put back (jitRestore), the
// loop's top frame the record's caller, the native context's level the one
// before -- and then the level's return as every native callee's return
// leaves it (mir's returnTail): the value in RAX, R8 the window
// that ended, RSI and RDX the level's window and operands' first, RDI its
// context, on at the call's continuation (InLinkRet), the call's
// description cleared and its mark (ExitNative) with it.
func (g *nativeGen) linkBack() {
	a := g.a
	a.Align(16)
	a.Bind(g.linkBackL)
	var after Label
	g.contIn(&after)
	g.callerState()
	a.Bind(after)
	a.Load(R9, RDI, ncRT)
	a.Store(R9, offRtBackEdges, R11)
	a.Store(RDI, ncBudget, R11)
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(RCX, RDX, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInBaseTop)
	g.storeStackTop(R9, RCX)
	g.jitRestore()
	// Its Go frame the one at the frame depth linkIn found.
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(RSI, RDX, abi.OffIn)
	a.Load(RSI, RSI, abi.OffInDepth0)
	a.Lea(RSI, RSI, -1)
	a.Load(R9, RDI, ncRT)
	g.goFrame(RSI, R9, RAX, RCX)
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
	a.ShiftImm(Shl, R8, 3, true)
	a.AddMem(R8, RDX, abi.OffStackBase)
	a.Load(RAX, R10, scr(sV0))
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
