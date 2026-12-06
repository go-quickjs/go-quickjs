package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// bridgeCall is a call handler's jitCall, RCX the site's cache entry,
// RSI the window, R9 the cache's kind and RAX the instruction: the
// bridge's check, the context's (bridge), which comes back to back with
// EDX 1 where the callee's code may be entered by the bridge -- on to the
// frame's making, enter's copy for the bridge (out of line), which goes
// on in the bridge's entry of the code (the context's bridgeIn) -- and 0
// where not, on to Go's call (light), what follows.
func (g *nativeGen) bridgeCall() { g.bridgeCallAs(enterCall) }

// bridgeCallAs is bridgeCall for a callee entered as mode: a call's
// (enterCall), one through Function.prototype.call (enterThrough), its
// window one register on and its argument count in the scratch's sArgc,
// or a construction's (enterNew), its object in its window's register 1,
// its frame a construction's, whose result the bridge's return makes
// (bridgeAdapter).
func (g *nativeGen) bridgeCallAs(mode int) {
	a := g.a
	back, copyAt := a.NewLabel(), a.NewLabel()
	a.LeaLabel(R8, back)
	a.JmpMem(RDI, off("nativeCtx.bridge"))
	a.Bind(back)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, copyAt)
	g.outOfLine(func() {
		a.Bind(copyAt)
		g.bridging = true
		saved := g.entFast
		g.entFast = false
		g.enter(mode, copyAt)
		g.entFast = saved
		g.bridging = false
	})
}

// bridgeCheck is the feedback variant's bridge (bridgeCall): where the
// callee's code may be entered by the bridge -- nothing of Go's per-call
// policy applying (vm's jitRegEnter) -- back at R8 with EDX 1, RCX, RSI,
// R9 and RAX as they came and no arguments kept (sEnt); else EDX 0. It
// writes nothing but the scratch: sE, sWin and sKind, which enter writes
// first too, and sTop, where back is kept, which enter writes later; and
// nativeCtx.inPlace, cleared first, which says a callee runs in place
// (inPlaceCheck) from the check to the frame's making.
func (g *nativeGen) bridgeCheck() {
	a := g.a
	fail := a.NewLabel()
	a.Align(16)
	a.Bind(g.bridgeCheckL)
	a.StoreImm(RDI, off("nativeCtx.inPlace"), 0)
	a.Store(RDI, scr(sTop), R8)
	a.Store(RDI, scr(sE), RCX)
	a.Store(RDI, scr(sWin), RSI)
	a.Store(RDI, scr(sKind), R9)
	// The code's entry and state: a link, its call entry, code, valid,
	// cached, not a loop's alone, not parked; its life judged neither slow
	// nor due to compile again nor called by Go alone.
	a.Load(R8, RCX, offECl)
	a.Load(R8, R8, offClCode)
	a.Load(RDX, R8, off("closureCode.jitReg"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, fail)
	a.Load(RCX, RDX, off("jitRegEntry.in"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, fail)
	a.CmpMemImm8(RDX, off("jitRegEntry.code"), 0)
	a.Jcc(CondE, fail)
	a.CmpMemImm8(RDX, off("jitRegEntry.parked"), 0)
	a.Jcc(CondNE, fail)
	a.TestMem8(RDX, off("jitRegEntry.invalid"), 0xff)
	a.Jcc(CondNE, fail)
	a.TestMem8(RDX, off("jitRegEntry.frameOnly"), 0xff)
	a.Jcc(CondNE, fail)
	a.TestMem8(RDX, off("jitRegEntry.cached"), 0xff)
	a.Jcc(CondE, fail)
	a.Load(R9, RDX, off("jitRegEntry.life"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, fail)
	for _, f := range []string{"jitEntry.entrySlow", "jitEntry.reopt", "jitEntry.notNative"} {
		a.TestMem8(R9, off(f), 0xff)
		a.Jcc(CondNE, fail)
	}
	// The JIT on, and a context free: the next, and as many past it as
	// its inlined frames take (jitRegLevelsFit) within the VM's frames'
	// limit, the callee's frame counted.
	a.Load(RSI, RDI, ncRT)
	a.TestMem8(RSI, rtRel(off("Runtime.jitEnabled")), 0xff)
	a.Jcc(CondE, fail)
	a.Load(R9, RSI, rtRel(off("Runtime.jit")))
	a.Load(R8, R9, off("jitState.ctxTop"))
	a.Load(RCX, R9, off("jitState.ssaCtxs")+8)
	noCtx := a.NewLabel()
	a.Lea(RAX, R8, 1)
	a.Op(Cmp, RAX, RCX, true)
	a.Jcc(CondAE, noCtx)
	fits := a.NewLabel()
	a.Load(RAX, RDX, off("jitRegEntry.inlineLevels"))
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, fits)
	a.Op(Add, RAX, R8, true)
	a.Op(Cmp, RAX, RCX, true)
	a.Jcc(CondAE, noCtx)
	a.Load(RCX, RSI, offRtMaxFrames)
	a.OpMem(Sub, RCX, RSI, offRtFrameDepth, true)
	a.OpImm(Sub, RCX, 1, true)
	a.Load(RAX, RDX, off("jitRegEntry.inlineLevels"))
	a.Op(Cmp, RAX, RCX, true)
	a.Jcc(CondGE, noCtx)
	a.Bind(fits)
	// What the contexts share theirs, from this one on (jitShareContexts):
	// the VM's stack and the callee's scope (vm's closure.scope).
	a.OpMem(Cmp, R8, R9, off("jitState.ssaSharedFrom"), true)
	a.Jcc(CondL, fail)
	a.Load(RAX, RSI, offRtStack)
	a.OpMem(Cmp, RAX, R9, off("jitState.ssaShared")+off("jitShared.stackBase"), true)
	a.Jcc(CondNE, fail)
	scope := a.NewLabel()
	a.Load(RCX, RDI, scr(sE))
	a.Load(RCX, RCX, offECl)
	a.Load(RAX, RCX, offClCode)
	a.Load(RAX, RAX, off("closureCode.env"))
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondNE, scope)
	a.Load(RCX, RCX, off("closure.realm"))
	a.Load(RAX, RCX, off("Realm.scope"))
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondNE, scope)
	a.Load(RAX, RCX, off("Realm.global"))
	a.Bind(scope)
	a.OpMem(Cmp, RAX, R9, off("jitState.ssaShared")+off("jitShared.global"), true)
	a.Jcc(CondNE, fail)
	// One call past each jitBridgeSample Go's, which judges the code at
	// its entry (jitRegEntry's bridgeLeft, counted again from here).
	a.DecMem(RDX, off("jitRegEntry.bridgeLeft"))
	sampled := a.NewLabel()
	a.Jcc(CondS, sampled)
	// On: the registers back, and whether the callee keeps its arguments
	// (sEnt), its frame then an entered one's, which keeps them, whose
	// code the bridge gives them (bridgeIn).
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.Load(R9, RDI, scr(sKind))
	a.Load(RAX, RBX, 0)
	a.Load(R8, RCX, offERC)
	a.LoadU8(R8, R8, offRCArgs)
	a.Store(RDI, scr(sEnt), R8)
	a.MovImm(RDX, 1)
	a.JmpMem(RDI, scr(sTop))
	// No context free: counted (JITBridgeCounts), the call Go's, which
	// makes more of them where it may (jitGrowContexts).
	a.Bind(sampled)
	a.StoreImm(RDX, off("jitRegEntry.bridgeLeft"), jitBridgeSample)
	a.Jmp(fail)
	a.Bind(noCtx)
	a.IncMem(R9, off("jitState.bridgeNoCtx"))
	a.Bind(fail)
	g.inPlaceCheck()
	a.Op(Xor, RDX, RDX, false)
	a.JmpMem(RDI, scr(sTop))
}

// inPlaceCheck is the bridge check's (bridgeCheck) way past a callee
// whose code it does not enter: where Go would not enter it either --
// a leaf (regCallLeaf) whose code the cache holds and has not parked,
// which Go answers without its code, or code judged slow at its entries
// (entrySlow), not due to be compiled again nor retried -- the callee
// runs in place, by the handlers: back at the scratch's sTop with EDX 2,
// RCX, RSI, R9 and RAX as they came, and nativeCtx.inPlace set: to the
// address of the code's count of the calls Go declines (jitEntry's
// slowCalls) where the call counts toward the retry, as Go counts it
// (jitRegRetrySlow), else 1. The count is made once the frame is
// (bridgeIn, the native Call's jitCall), so that a call its making leaves
// to Go is counted once, by Go. Else it goes on, to EDX 0. Given a round
// trip through Go to be declined, each call of such a callee had cost
// about 875 ns, where the handlers' call costs some 15 and its code
// entered by the bridge some 35 a tiny body: Typescript's first run made
// 148,000 calls of leaves and 82,000 of code judged slow so.
func (g *nativeGen) inPlaceCheck() {
	a := g.a
	none, in, one := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(RCX, RDI, scr(sE))
	a.Load(R8, RCX, offECl)
	a.Load(R8, R8, offClCode)
	a.Load(RDX, R8, off("closureCode.jitReg"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, none)
	a.CmpMemImm8(RDX, off("jitRegEntry.code"), 0)
	a.Jcc(CondE, none)
	for _, f := range []string{"jitRegEntry.invalid", "jitRegEntry.frameOnly"} {
		a.TestMem8(RDX, off(f), 0xff)
		a.Jcc(CondNE, none)
	}
	leaf := a.NewLabel()
	a.TestMem8(RCX, offEKind, uint8(regCallLeaf))
	a.Jcc(CondNE, leaf)
	a.Load(R8, RDX, off("jitRegEntry.life"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, none)
	a.TestMem8(R8, off("jitEntry.entrySlow"), 0xff)
	a.Jcc(CondE, none)
	a.TestMem8(R8, off("jitEntry.reopt"), 0xff)
	a.Jcc(CondNE, none)
	// Code for native callers alone (jitRegEntry's callee), which Go
	// declines uncounted.
	a.TestMem8(RDX, off("jitRegEntry.callee"), 0xff)
	a.Jcc(CondNE, one)
	a.MovRR(RDX, R8)
	// slowCalls+1-slowSince < jitNativeRetry<<slowBackoff, then counted.
	a.Load(RAX, RDX, off("jitEntry.slowCalls"))
	a.Lea(RAX, RAX, 1)
	a.OpMem(Sub, RAX, RDX, off("jitEntry.slowSince"), true)
	a.LoadU8(RCX, RDX, off("jitEntry.slowBackoff"))
	a.MovImm(R8, lay.konst("jitNativeRetry"))
	a.ShiftCL(Shl, R8, true)
	a.Op(Cmp, RAX, R8, true)
	a.Jcc(CondAE, none)
	// Counted where the frame is made (bridgeIn): the count's address.
	a.Lea(R8, RDX, off("jitEntry.slowCalls"))
	a.Jmp(in)
	// A leaf whose code the cache holds and has not parked, the code
	// Go's or its native callers' alone (jitRegEntry's callee): one Go
	// would let go of or put back (jitRegScopedTier) is Go's.
	a.Bind(leaf)
	a.TestMem8(RDX, off("jitRegEntry.cached"), 0xff)
	a.Jcc(CondE, none)
	a.CmpMemImm8(RDX, off("jitRegEntry.parked"), 0)
	a.Jcc(CondNE, none)
	a.Bind(one)
	a.MovImm(R8, 1)
	a.Bind(in)
	a.Store(RDI, off("nativeCtx.inPlace"), R8)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.Load(R9, RDI, scr(sKind))
	a.Load(RAX, RBX, 0)
	a.MovImm(RDX, 2)
	a.JmpMem(RDI, scr(sTop))
	a.Bind(none)
}

// bridgeEnter is the end of enter's copy for the bridge (bridgeCall), the
// callee's frame made the top one, R12 its window, the scratch's sBase its
// window's index: the callee's code entered by the bridge's routine (the
// context's bridgeIn).
func (g *nativeGen) bridgeEnter() {
	g.a.JmpMem(RDI, off("nativeCtx.bridgeIn"))
}

// bridgeIn is the feedback variant's bridgeIn (bridgeEnter): the
// callee's code entered by its link's call entry in the next context, as
// a native caller of the optimizing tier enters it (mir's callEntry), its
// return the adapter (bridgeAdapter). The context's retDone says a level
// of the code runs (3), the context the level's (jitCtx), the budget it
// began with (jitEdges); the runtime's contexts' top past it, its bridged
// levels one more, its budget the handlers', the stack's top the callee's
// window, which the code's frame begins at, and the contexts' bounds the
// VM's frames' at this depth (jitShareContexts).
func (g *nativeGen) bridgeIn() {
	a := g.a
	a.Align(16)
	a.Bind(g.bridgeInL)
	// A callee the check runs in place (inPlaceCheck): its frame made, the
	// call counted toward its retry where the check says, and its first
	// instruction dispatched as a call handler dispatches it.
	notIn, uncounted := a.NewLabel(), a.NewLabel()
	a.Load(R8, RDI, off("nativeCtx.inPlace"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, notIn)
	a.StoreImm(RDI, off("nativeCtx.inPlace"), 0)
	a.OpImm(Cmp, R8, 1, true)
	a.Jcc(CondE, uncounted)
	a.IncMem(R8, 0)
	a.Bind(uncounted)
	a.Load(RAX, RBX, 0)
	a.MovZX8(RCX, RAX)
	a.JmpIdx(R13, RCX, 8, 0)
	a.Bind(notIn)
	a.Load(RSI, RDI, ncRT)
	a.Load(R9, RSI, rtRel(off("Runtime.jit")))
	a.Load(R8, R9, off("jitState.ctxTop"))
	a.Load(RCX, R9, off("jitState.ssaCtxs"))
	a.LoadIdx(RDX, RCX, R8, 8, 0)
	// Counted as a native caller's call is, in the link's (LinkIn, at the
	// call entry): no entry of Go's, whose stretch Go judges
	// (jitRegStretchWork), until Go takes the level over (jitBridgeTake).
	a.IncMem(R9, off("jitState.bridged"))
	a.IncMem(R9, off("jitState.bridgeIns"))
	// The level's context, and the context's state of it.
	a.Store(RDX, abi.OffNative, RDI)
	a.Store(RDI, off("nativeCtx.jitCtx"), RDX)
	a.Store(RDI, off("nativeCtx.jitEdges"), R11)
	a.Store(RSI, offRtBackEdges, R11)
	a.StoreImm(RDI, ncRetDone, 3)
	a.Lea(RCX, R8, 1)
	a.Store(R9, off("jitState.ctxTop"), RCX)
	a.Load(RCX, RDI, scr(sBase))
	a.Store(RSI, offRtStackTop, RCX)
	// The bounds: LevelLimit min(contexts, levelBound), levelBound the
	// level plus the frames the VM has left, TailLevel the level plus the
	// frames to tailCallDepth (jitShareContexts); a change of them told
	// (ssaSharedGen).
	pos, tailPos, lim, same, changed := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(RCX, RSI, offRtMaxFrames)
	a.OpMem(Sub, RCX, RSI, offRtFrameDepth, true)
	a.Jcc(CondGE, pos)
	a.Op(Xor, RCX, RCX, true)
	a.Bind(pos)
	a.Op(Add, RCX, R8, true)
	a.Store(R9, off("jitState.levelBound"), RCX)
	a.Load(R10, R9, off("jitState.ssaCtxs")+8)
	a.Op(Cmp, RCX, R10, true)
	a.Jcc(CondBE, lim)
	a.MovRR(RCX, R10)
	a.Bind(lim)
	a.MovImm(R10, uint64(tailCallDepth))
	a.OpMem(Sub, R10, RSI, offRtFrameDepth, true)
	a.Jcc(CondGE, tailPos)
	a.Op(Xor, R10, R10, true)
	a.Bind(tailPos)
	a.Op(Add, R10, R8, true)
	bounds := off("jitState.bounds")
	a.CmpMem(RCX, R9, bounds+abi.OffBoundsLevelLimit, true)
	a.Jcc(CondNE, changed)
	a.CmpMem(R10, R9, bounds+abi.OffBoundsTailLevel, true)
	a.Jcc(CondE, same)
	a.Bind(changed)
	a.Store(R9, bounds+abi.OffBoundsLevelLimit, RCX)
	a.Store(R9, bounds+abi.OffBoundsTailLevel, R10)
	a.IncMem(R9, off("jitState.ssaSharedGen"))
	a.Bind(same)
	// A callee that keeps its arguments (its frame an entered one, with
	// them kept, regFrameEnter's args): their count and as many as the
	// context holds, in its context, as a native call gives them
	// (abi.Context's Argc, Args), the words as they are: the frame keeps
	// them alive.
	noArgs, copyArg, copied, fits := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(R8, RDI, ncRC)
	a.LoadU8(RCX, R8, offRCArgs)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, noArgs)
	a.Load(R8, RDI, ncNF)
	a.Load(RCX, R8, offFArgs+8)
	a.Store(RDX, abi.OffArgc, RCX)
	a.OpImm(Cmp, RCX, abi.MaxGoArgs, true)
	a.Jcc(CondBE, fits)
	a.MovImm(RCX, abi.MaxGoArgs)
	a.Bind(fits)
	a.Load(R8, R8, offFArgs)
	a.Lea(R10, RDX, abi.OffArgs)
	a.Bind(copyArg)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, copied)
	a.Load(RAX, R8, 0)
	a.Store(R10, 0, RAX)
	a.Load(RAX, R8, 8)
	a.Store(R10, 8, RAX)
	a.Lea(R8, R8, 16)
	a.Lea(R10, R10, 16)
	a.OpImm(Sub, RCX, 1, true)
	a.Jmp(copyArg)
	a.Bind(copied)
	a.Bind(noArgs)
	// The code entered: the context before the level's in the context
	// register (the level's Prev), where it returns to, its closure and
	// its link in mir's call registers (callRet RAX, callClosure RCX,
	// callLink R11).
	a.Load(RAX, RDI, ncCC)
	a.Load(RAX, RAX, ccRel(off("closureCode.jitReg")))
	a.Load(R11, RAX, off("jitRegEntry.in"))
	a.Load(R8, RAX, off("jitRegEntry.inEntry"))
	a.Load(RCX, RDI, ncCl)
	a.Load(RDI, RDX, abi.OffPrev)
	a.LeaLabel(RAX, g.adapter)
	a.JmpReg(R8)
}

// bridgeAdapter is where a level the bridge entered returns (its context's
// ReturnTo), from mir's returnTail: RDI the context before the level's,
// the value's words in RAX and RCX. The handlers' context found by the
// level's (Prev's Next, its Native), the level's state let go of -- its
// context's Native, the handlers' jitCtx and retDone, the contexts' top
// its own again, the bridged levels one fewer -- the pinned registers
// from the context (the barrier's flag read again, as nativeEnter reads
// it), the budget the runtime's, which the code counted, and the value
// in the scratch: the callee's frame ends as ret's does (retPop).
func (g *nativeGen) bridgeAdapter() {
	a := g.a
	a.Align(16)
	a.Bind(g.adapter)
	a.Load(RDX, RDI, abi.OffNext)
	a.Load(RDI, RDX, abi.OffNative)
	a.StoreImm(RDX, abi.OffNative, 0)
	a.Store(RDI, scr(sV0), RAX)
	a.Store(RDI, scr(sV1), RCX)
	a.StoreImm(RDI, ncRetDone, 0)
	a.StoreImm(RDI, off("nativeCtx.jitCtx"), 0)
	a.Load(RSI, RDI, ncRT)
	a.Load(R9, RSI, rtRel(off("Runtime.jit")))
	a.Load(RAX, RDX, abi.OffLevel)
	a.Store(R9, off("jitState.ctxTop"), RAX)
	a.DecMem(R9, off("jitState.bridged"))
	a.Load(R11, RSI, offRtBackEdges)
	// The back edges the level took, the budget it began with less the
	// budget now, at its code's loops' mean length: its function's work
	// (jitEntry's bridgeWork).
	none := a.NewLabel()
	a.Load(RCX, RDI, ncCC)
	a.Load(RCX, RCX, ccRel(off("closureCode.jitReg")))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, none)
	a.Load(RAX, RDI, off("nativeCtx.jitEdges"))
	a.Op(Sub, RAX, R11, true)
	a.Jcc(CondLE, none)
	a.ImulMem(RAX, RCX, off("jitRegEntry.loopMean"), true)
	a.Load(RCX, RCX, off("jitRegEntry.life"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, none)
	a.OpMem(Add, RAX, RCX, off("jitEntry.bridgeWork"), true)
	a.Store(RCX, off("jitEntry.bridgeWork"), RAX)
	a.Bind(none)
	a.Load(R12, RDI, ncRegs)
	// A construction's frame (enterNew's): what is not an object returned
	// gives its receiver, register 1, as ret makes a construction's result.
	notCtor := a.NewLabel()
	a.Load(RSI, RDI, ncNF)
	a.LoadU8(RCX, RSI, offFRegKind)
	a.OpImm(Cmp, RCX, regFrameConstruct, false)
	a.Jcc(CondNE, notCtor)
	a.Load(RCX, RDI, scr(sV0))
	a.CmpMem(RCX, RDI, ncObjBits, true)
	a.Jcc(CondE, notCtor)
	a.Load(RCX, R12, 16)
	a.Store(RDI, scr(sV0), RCX)
	a.Load(RCX, R12, 24)
	a.Store(RDI, scr(sV1), RCX)
	a.Bind(notCtor)
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	a.Load(R10, RDI, ncWB)
	a.LoadU8(R10, R10, 0)
	a.Store8(RDI, ncTagBase, R10)
	a.Load(R10, RDI, ncTagBase)
	g.retPop()
}

// jitIn is where a level of the optimizing tier's code makes a call of Go
// (mir's savingCall) while its context names a native context of the
// handlers (Region): RDI the level's context, its registers saved, its
// call's description in GoState, its operands in GoArgs, and GoResume
// where the call goes on. Where the call is a call of a function, a plain
// one or a method's, of strict register code of this realm the JIT does
// not take, whose frame a call handler makes as it is (regCode's jitIn),
// with no frame of the handlers above the level's and room for the
// callee's: the callee's window made at the stack's top past its frame
// record's two registers, from the operands, each pointer word through the
// barrier while the collector marks; the level's frame the native
// context's top frame again (its base frame); the callee's frame made as a
// call handler makes it (enter, as jitIn's copy), its record returning to
// jitBack, the level marked (ExitNative), and the callee run by the
// handlers. Anything else is the call of Go it was, at the context's
// jitFail (jit's callGo), with nothing written but the native context's
// state and scratch and the stack past its top.
//
// jitInFast is its entry for a call of Go that goes to GoFast (mir's
// goCallingLive): the call's description in RCX and where it goes on in
// RAX, which it puts in GoState, GoResume and GoSite, so that the call
// goes on as one from savingCall would -- jitBack's jump to GoResume, Go's
// at GoSite where it goes on elsewhere (vm's jitInRegion) -- and which go
// back to RCX and RAX for GoFast (nativeCtx's jitGoFast) where it does not
// enter the callee.
func (g *nativeGen) jitIn() {
	a := g.a
	fail, failN, body := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(g.jitInFastL)
	a.Load(R10, RDI, abi.OffRegion)
	a.Store(RDI, abi.OffGoState, RCX)
	a.Store(RDI, abi.OffGoResume, RAX)
	a.Store(RDI, abi.OffGoSite, RAX)
	a.StoreImm(R10, off("nativeCtx.jitLive"), 1)
	a.Jmp(body)
	a.Align(16)
	a.Bind(g.jitInL)
	a.Load(R10, RDI, abi.OffRegion)
	a.StoreImm(R10, off("nativeCtx.jitLive"), 0)
	a.Bind(body)
	a.Store(R10, off("nativeCtx.jitL"), RDI)
	// The level the native context was given for (vm's jitInAttach): one
	// no bridge entered, running the code it ran then at the window it
	// had then -- a context a later level runs in names its native context
	// still, which it is rebound to (jitRebind): a level of other code, at
	// another window, frame depth or run.
	g.jitInFailL, g.jitRebindL, g.jitCheckedL = fail, a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, abi.OffNative, 0)
	a.Jcc(CondNE, fail)
	a.Load(R8, RDI, abi.OffCode)
	a.CmpMem(R8, R10, off("nativeCtx.jitCode"), true)
	a.Jcc(CondNE, g.jitRebindL)
	a.Load(R8, RDI, abi.OffLocals)
	a.CmpMem(R8, R10, off("nativeCtx.jitLocals"), true)
	a.Jcc(CondNE, g.jitRebindL)
	a.Load(R8, R10, ncRT)
	a.Load(R9, R8, offRtFrameDepth)
	a.CmpMem(R9, R10, off("nativeCtx.jitFrom"), true)
	a.Jcc(CondNE, g.jitRebindL)
	a.Load(R8, R8, rtRel(off("Runtime.jit")))
	a.Load(R9, R8, off("jitState.regRunAt"))
	a.CmpMem(R9, R10, off("nativeCtx.jitRunAt"), true)
	a.Jcc(CondNE, g.jitRebindL)
	a.Bind(g.jitCheckedL)
	// The call's description: a call of a function, plain or a method's,
	// of no more operands than the context holds.
	a.Load(R8, RDI, abi.OffGoState)
	// A call whose code wrote GoOp itself has none (jit's ExpandGoCall).
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	a.Load(R9, R8, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	// Of the level's own code, or of a callee it inlined, whose frames --
	// the scratch's sSaved of them -- the callee's frame is made past,
	// their depths left for Go to make them at where the callee's frames
	// leave for it (jitInline, vm's jitInRegion).
	g.jitInlineL, g.jitInlineBackL = a.NewLabel(), a.NewLabel()
	a.StoreImm(R10, scr(sSaved), 0)
	a.CmpMemImm8(R8, int32(unsafe.Offsetof(abi.GoCallState{}.Inline)), 0)
	a.Jcc(CondNE, g.jitInlineL)
	a.Bind(g.jitInlineBackL)
	a.MovZX8(RAX, R9)
	a.OpImm(Cmp, RAX, int32(ssa.GoCall), false)
	a.Jcc(CondNE, fail)
	a.MovRR(RAX, R9)
	a.ShiftImm(Shr, RAX, uint8(abi.GoOpKindShift), true)
	a.MovZX8(RAX, RAX)
	a.OpImm(Cmp, RAX, abi.GoCallMethod, false)
	a.Jcc(CondA, fail)
	a.Store(R10, scr(sKind), RAX)
	a.MovRR(RDX, R9)
	a.ShiftImm(Shr, RDX, uint8(abi.GoOpArgcShift), true)
	a.MovZX8(RDX, RDX)
	a.Store(R10, scr(sArgc), RDX)
	a.Lea(RCX, RDX, 2)
	a.OpImm(Cmp, RCX, abi.MaxGoArgs, true)
	a.Jcc(CondA, fail)
	// The callee, the operand after a method's receiver: a function of a
	// closure, not bound, not an arrow, of this realm, whose register code
	// the handlers may enter so (jitIn), and the JIT does not take.
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shl, RCX, 4, true)
	a.Lea(RCX, RCX, abi.OffGoArgs)
	a.Op(Add, RCX, RDI, true)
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
	// Learned by Go as its native callers' callee (closureCode's
	// jitInKnown): until then its calls are Go's, which learns them.
	a.LoadU8(RDX, R8, ccRel(off("closureCode.jitInKnown")))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, fail)
	// A function Go has made the call of here (GoCallState's JITInSeen):
	// any other's call Go's, which learns its target (vm's jitInLearn).
	seen := a.NewLabel()
	a.Load(RDX, RCX, off("closure.fn"))
	a.Load(R11, RDI, abi.OffGoState)
	at := int32(unsafe.Offsetof(abi.GoCallState{}.JITInSeen))
	n := int32(len(abi.GoCallState{}.JITInSeen))
	for k := range n {
		a.CmpMem(RDX, R11, at+8*k, true)
		a.Jcc(CondE, seen)
	}
	// abi.JITInAny, all ones.
	a.CmpMemImm8(R11, at+8*(n-1), -1)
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
	a.Load(RDX, R10, off("nativeCtx.jitL"))
	a.Load(RDX, RDX, abi.OffGoArgs)
	a.CmpMem(RDX, R10, ncObjBits, true)
	a.Jcc(CondNE, fail)
	a.Bind(thisOK)
	// No frame of the handlers' above the level's; room for the callee's
	// registers past the record's two at the stack's top; a frame past the
	// depth in the block at hand; no interrupt due: what enter would leave
	// to Go.
	a.CmpMemImm8(R10, ncDepth, 0)
	a.Jcc(CondNE, fail)
	a.Load(RDX, RSI, offRtStackTop)
	a.Lea(RDX, RDX, 2)
	a.Store(R10, scr(sBase), RDX)
	a.LoadS32(R8, R9, offRCNumRegs)
	a.Op(Add, R8, RDX, true)
	a.CmpMem(R8, RSI, offRtStack+8, true)
	a.Jcc(CondA, fail)
	// The depth its frame is made at: past the level's frame, and those of
	// the native levels below it, whose depths Go keeps for them
	// (nativeCtx's jitDepth), and of the inlined frames the call is made
	// from.
	a.Load(RDX, R10, off("nativeCtx.jitDepth"))
	a.AddMem(RDX, R10, scr(sSaved))
	a.CmpMem(RDX, RSI, offRtMaxFrames, true)
	a.Jcc(CondGE, fail)
	a.CmpMemImm8(RSI, offRtInterrupt, 1)
	a.Jcc(CondLE, fail)
	a.OpMem(Sub, RDX, RSI, offRtFrameBase, true)
	a.CmpMem(RDX, RSI, offRtCur+8, true)
	a.Jcc(CondAE, fail)
	g.jitSetUp()
	// The callee's window at the base: its function, its this -- the
	// receiver, undefined for a plain call -- and as many arguments as it
	// has parameters, each pointer word through the barrier while the
	// collector marks; enter makes the rest of its bindings undefined.
	a.Load(RDX, RDI, scr(sBase))
	a.ShiftImm(Shl, RDX, 4, true)
	a.AddMem(RDX, R9, offRtStack)
	a.Store(RDI, scr(sWin), RDX)
	g.jitCopy(0, func() { a.Load(RCX, RDI, scr(sV1)) })
	ownThis, thisDone, undef := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, scr(sKind), 0)
	a.Jcc(CondNE, ownThis)
	a.Load(R8, RDI, scr(sRC))
	a.LoadU8(RDX, R8, off("regCode.coerceThis"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, undef)
	// A plain call of a function that coerces its this: the global
	// object, as a call handler's cache gives it (regCallThis).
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
	a.Jmp(thisDone)
	a.Bind(ownThis)
	g.jitCopy(1, func() {
		a.Load(RCX, RDI, off("nativeCtx.jitL"))
		a.Lea(RCX, RCX, abi.OffGoArgs)
	})
	a.Bind(thisDone)
	loop, done := a.NewLabel(), a.NewLabel()
	a.Load(R8, RDI, scr(sRC))
	a.LoadS32(RCX, R8, offRCParams)
	a.Load(RDX, RDI, scr(sArgc))
	a.Op(Cmp, RDX, RCX, true)
	a.Jcc(CondLE, loop)
	a.MovRR(RDX, RCX)
	a.Bind(loop)
	a.Store(RDI, scr(sEnd), RDX)
	a.StoreImm(RDI, scr(sI), 0)
	next := a.NewLabel()
	a.Bind(next)
	a.Load(RDX, RDI, scr(sI))
	a.CmpMem(RDX, RDI, scr(sEnd), true)
	a.Jcc(CondGE, done)
	g.jitCopyAt(func() {
		a.Load(RCX, RDI, scr(sV1))
		a.Load(RDX, RDI, scr(sI))
		a.ShiftImm(Shl, RDX, 4, true)
		a.Op(Add, RCX, RDX, true)
		a.Lea(RCX, RCX, 16)
	}, func() {
		a.Load(RAX, RDI, scr(sI))
		a.ShiftImm(Shl, RAX, 4, true)
		a.AddMem(RAX, RDI, scr(sWin))
		a.Lea(RAX, RAX, 32)
	})
	a.IncMem(RDI, scr(sI))
	a.Jmp(next)
	a.Bind(done)
	// The entry the frame is made from: the callee's closure and register
	// code, each pointer word through the barrier.
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offECl)
	a.Load(RCX, RDI, scr(sV0))
	g.ptrTo()
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offERC)
	a.Load(RCX, RDI, scr(sRC))
	g.ptrTo()
	// enter's inputs: the entry, the window, its kind and the argument
	// count where an instruction keeps it.
	a.Lea(RCX, RDI, off("nativeCtx.jitE"))
	a.Load(RSI, RDI, scr(sWin))
	a.MovImm(R9, uint64(regCallEnter))
	a.Load(RAX, RDI, scr(sArgc))
	a.ShiftImm(Shl, RAX, 8, true)
	g.jitting, g.entFast = true, true
	g.enter(enterCall, failN)
	g.jitting, g.entFast = false, false
	for len(g.late) != 0 || len(g.calls) != 0 || len(g.near) != 0 {
		fs := append(append(g.late, g.near...), g.calls...)
		g.late, g.near, g.calls = nil, nil, nil
		for _, f := range fs {
			f()
		}
	}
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
	live := a.NewLabel()
	a.Load(R10, RDI, abi.OffRegion)
	a.CmpMemImm8(R10, off("nativeCtx.jitLive"), 0)
	a.Jcc(CondNE, live)
	a.Load(R9, R10, off("nativeCtx.jitFail"))
	a.JmpReg(R9)
	a.Bind(live)
	a.Load(RCX, RDI, abi.OffGoState)
	a.Load(RAX, RDI, abi.OffGoResume)
	a.Load(R9, R10, off("nativeCtx.jitGoFast"))
	a.JmpReg(R9)
}

// jitSetUp is jitIn's, and the native Call's (jitCall), making of the
// handlers' state for the callee, R10 the native context and the scratch's
// sBase the callee's window and sSaved its inlined frames: the level's
// frame the native context's top frame again, from its base state; the
// depths, contexts and the level in a region raised, as kept; RBX the
// level's call, from its description (GoState); RDI the native context,
// R9 the runtime, and the pinned registers the handlers', the barrier's
// flag read again.
func (g *nativeGen) jitSetUp() {
	a := g.a
	// On: the handlers' state. The level's frame the top frame again, from
	// the base state: its window, code, Go frame, closure and caches; RBX
	// its call, the budget the runtime's, the barrier's flag read again.
	a.MovRR(RDI, R10)
	// The runtime's frame depth the level's frame's, past the native
	// levels'; the next free context the one past the level's, which a
	// bridge in the callee's frames takes; the level the one in a region
	// (jitState's jitInL) -- each as it was kept, for jitBack, Go's end of
	// the region and a refusal to put back. Integers, stored as they are.
	a.Load(R9, RDI, ncRT)
	a.Load(RAX, R9, offRtFrameDepth)
	a.Store(RDI, off("nativeCtx.jitDepth0"), RAX)
	a.Load(RAX, RDI, off("nativeCtx.jitDepth"))
	a.AddMem(RAX, RDI, scr(sSaved))
	a.Store(R9, offRtFrameDepth, RAX)
	// A native callee's level -- its frame past the run's -- has no frames
	// of Go's below the callee's, its own nor its levels', nor has a call
	// made from inlined callees theirs: the depth below which Go makes them
	// when it reads one (Runtime's jitLazyTop, frameAt) raised past the
	// callee's frame's, as it was kept.
	lazyOK := a.NewLabel()
	a.Load(RCX, R9, rtRel(off("Runtime.jitLazyTop")))
	a.Store(RDI, off("nativeCtx.jitLazy0"), RCX)
	a.CmpMem(RAX, RDI, off("nativeCtx.jitFrom"), true)
	a.Jcc(CondE, lazyOK)
	a.Op(Cmp, RAX, RCX, true)
	a.Jcc(CondLE, lazyOK)
	a.Store(R9, rtRel(off("Runtime.jitLazyTop")), RAX)
	a.Bind(lazyOK)
	a.Load(R8, R9, rtRel(off("Runtime.jit")))
	a.Load(RAX, R8, off("jitState.ctxTop"))
	a.Store(RDI, off("nativeCtx.jitTop0"), RAX)
	a.Load(RAX, RDI, off("nativeCtx.jitL"))
	a.Load(RAX, RAX, abi.OffLevel)
	a.Lea(RAX, RAX, 1)
	a.Store(R8, off("jitState.ctxTop"), RAX)
	a.Load(RAX, R8, off("jitState.jitInL"))
	a.Store(RDI, off("nativeCtx.jitPrevL"), RAX)
	a.Load(RAX, RDI, off("nativeCtx.jitL"))
	a.Store(R8, off("jitState.jitInL"), RAX)
	// The stack's top the level's at the call, which the callee's
	// return gives back (jitBack, nativePop).
	a.Load(RAX, RDI, scr(sBase))
	a.Lea(RAX, RAX, -2)
	a.Store(RDI, ncBaseTop, RAX)
	a.Load(RDX, RDI, ncSt)
	a.Load(R12, RDX, offStRegs)
	a.Store(RDI, ncRegs, R12)
	a.Load(R8, RDX, offStC)
	a.Store(RDI, ncRC, R8)
	a.Load(RAX, R8, offRCCode)
	a.Store(RDI, ncCodeBase, RAX)
	a.Load(RSI, RDX, offStF)
	a.Store(RDI, ncNF, RSI)
	// The closure the state's, not its Go frame's: a native callee's
	// level's frame is made for Go's calls from it (jitRegGoCallNested),
	// and its depth taken by other frames between them.
	a.Load(RCX, RDX, offStCl)
	a.Store(RDI, ncCl, RCX)
	a.Load(RCX, RCX, offClCode)
	a.AddMem(RCX, RDI, ncCCBase)
	a.Store(RDI, ncCC, RCX)
	a.Load(R15, RCX, offCCIC)
	a.Store(RDI, ncIC, R15)
	a.Load(RCX, RDI, off("nativeCtx.jitL"))
	a.Load(RCX, RCX, abi.OffGoState)
	a.LoadU32(RBX, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.PC)))
	a.ShiftImm(Shl, RBX, 3, true)
	a.Op(Add, RBX, RAX, true)
	a.Store(RDI, ncIP, RBX)
	a.Load(R9, RDI, ncRT)
	a.Load(R11, R9, offRtBackEdges)
	a.Store(RDI, ncBudget, R11)
	a.Load(R13, RDI, ncTable)
	a.Load(R10, RDI, ncWB)
	a.LoadU8(R10, R10, 0)
	a.Store8(RDI, ncTagBase, R10)
	a.Load(R10, RDI, ncTagBase)
}

// jitRestore puts back what jitIn raised and kept, RDI the native context:
// the runtime's frame depth, the next free context and the level in a
// region before the call. It uses R8 and RCX.
func (g *nativeGen) jitRestore() {
	a := g.a
	a.Load(R8, RDI, ncRT)
	a.Load(RCX, RDI, off("nativeCtx.jitDepth0"))
	a.Store(R8, offRtFrameDepth, RCX)
	a.Load(RCX, RDI, off("nativeCtx.jitLazy0"))
	a.Store(R8, rtRel(off("Runtime.jitLazyTop")), RCX)
	a.Load(R8, R8, rtRel(off("Runtime.jit")))
	a.Load(RCX, RDI, off("nativeCtx.jitTop0"))
	a.Store(R8, off("jitState.ctxTop"), RCX)
	a.Load(RCX, RDI, off("nativeCtx.jitPrevL"))
	a.Store(R8, off("jitState.jitInL"), RCX)
}

// jitCopy writes the operand whose address src puts in RCX to register r
// of the callee's window (the scratch's sWin) as jitIn copies them.
func (g *nativeGen) jitCopy(r int32, src func()) {
	a := g.a
	g.jitCopyAt(src, func() {
		a.Load(RAX, RDI, scr(sWin))
		a.Lea(RAX, RAX, 16*r)
	})
}

// jitCopyAt writes the operand whose address src puts in RCX to the
// register whose address dst puts in RAX: the number word, then the
// pointer word through the barrier while the collector marks (ptrTo).
func (g *nativeGen) jitCopyAt(src, dst func()) {
	a := g.a
	dst()
	a.MovRR(R8, RAX)
	src()
	a.Load(R9, RCX, 0)
	a.Store(R8, 0, R9)
	a.Load(RCX, RCX, 8)
	a.Lea(RAX, R8, 8)
	g.ptrTo()
}

// jitEnter is the end of enter's copy for jitIn: the level marked
// (ExitNative), so that whatever of the callee's frames leaves for Go
// meets the level's run there, and the callee run by the handlers.
func (g *nativeGen) jitEnter() {
	g.jitMark()
	// The callee's tier: its baseline code, entered at its entry word
	// (closureCode's jitBLEntry) with the baseline table the context's,
	// as the owned variant's calls enter it; the feedback dispatcher's
	// table where it has none (nativeCtx's disp, jitInAttach's).
	a := g.a
	noCode := a.NewLabel()
	a.Load(R13, RDI, off("nativeCtx.disp"))
	a.Load(R13, R13, off("nativeTable.addr"))
	a.Load(RCX, RDI, ncCC)
	a.Load(RCX, RCX, ccRel(off("closureCode.jitBLEntry")))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, noCode)
	a.Load(R13, R13, 8*int32(blSlotBL()))
	a.Store(RDI, ncTable, R13)
	a.JmpReg(RCX)
	a.Bind(noCode)
	a.Store(RDI, ncTable, R13)
	g.dispatch()
}

// jitMark is jitEnter's but for the dispatch: the level marked
// (ExitNative), and the call counted -- jitIn's, or the native Call's at
// its count (callCount).
func (g *nativeGen) jitMark() {
	a := g.a
	a.Load(RAX, RDI, off("nativeCtx.jitL"))
	a.StoreImm(RAX, abi.OffExitKind, int32(abi.ExitNative))
	if g.callCount != 0 {
		a.IncMem(RDI, g.callCount)
	} else {
		a.IncMem(RDI, off("nativeCtx.jitIns"))
	}
}

// jitBack is where the callee of a level jitIn entered returns, its frame
// popped (retPop), the value in the scratch: the budget the runtime's
// again, the value the call's result (the level's keep cell its
// description names), the description taken as Go's call takes it
// (GoLast, GoState cleared), the level's mark cleared, and on in the
// level's code where the call of Go goes on (GoResume), its context in
// RDI.
func (g *nativeGen) jitBack() {
	a := g.a
	a.Align(16)
	a.Bind(g.jitBackL)
	a.Load(R9, RDI, ncRT)
	a.Store(R9, offRtBackEdges, R11)
	// The stack's top the level's again, which a return leaves where the
	// callee's frames raised it.
	a.Load(RCX, RDI, ncBaseTop)
	a.Store(R9, offRtStackTop, RCX)
	a.Store(RDI, ncBudget, R11)
	g.jitRestore()
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(R8, RDX, abi.OffGoState)
	a.Load(R8, R8, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	a.ShiftImm(Shl, R8, 4, true)
	a.Lea(RAX, R8, abi.OffKeep)
	a.Op(Add, RAX, RDX, true)
	a.Load(RCX, RDI, scr(sV0))
	a.Store(RAX, 0, RCX)
	a.Lea(RAX, RAX, 8)
	a.Load(RCX, RDI, scr(sV1))
	g.ptrTo()
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(RCX, RDX, abi.OffGoState)
	a.Store(RDX, abi.OffGoLast, RCX)
	a.StoreImm(RDX, abi.OffGoState, 0)
	a.StoreImm(RDX, abi.OffGoStatus, 0)
	a.StoreImm(RDX, abi.OffExitKind, 0)
	a.MovRR(RDI, RDX)
	a.JmpMem(RDI, abi.OffGoResume)
}

// jitOut is the continuation Go gives the frame record of a callee jitIn
// entered, in place of jitBack, once Go runs the callee's frames (vm's
// nativeRegion): its return, the value in the scratch, leaves for Go
// (retDone 4), which goes on in the level after the call.
func (g *nativeGen) jitOut() {
	a := g.a
	a.Align(16)
	a.Bind(g.jitOutL)
	a.StoreImm(RDI, ncRetDone, 4)
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.Ret()
}

// jitRebind is where jitIn, the native context RDI's level's, found the
// level of other code than it was given for, or of the code it was given
// for at another window, frame depth or run: a later run of it in the
// context (vm's jitInStaleFrom), or another level there. It writes the native context anew for the level, as
// Go's jitInAttach would, and goes on in jitIn's checks' place: the
// window; the frame depths, the runtime's and the level's frame's
// (vm's jitInLevelDepth: the runtime's past one for each level from the
// run's root context on, the root regRunAt's past one); the run; and the
// base state's window base and registers, its frame -- the slot of the
// level's frame, which Go makes where it needs it -- and its closure,
// each pointer word through the barrier while the collector marks. Where
// Go's attach would refuse the level, or check what it cannot, the call
// is Go's, which gives the level a native context of its own: a native
// context in use; a level below the root; a run whose frame is not the
// runtime's top frame -- frames of the handlers' past it, a run the
// bridge entered from them; the root's level, but a native callee's
// context, a frame given away by a call in tail position, or a run of a
// native callee's own levels; a native callee's, but with a generator's
// resumption possibly among the levels below it, or no closure in its
// context; typed code, or a function with calls in tail position, as
// Go's attach refuses them; a slot past the frames' block at hand. A
// level of other code than the state's has the state's register code
// and the context's Code written too, which the handlers' state is made
// from at each call (jitSetUp). Laid after the block's handlers and
// routines, so that it moves none.
func (g *nativeGen) jitRebind() {
	a := g.a
	fail := g.jitInFailL
	nested, haveCl := a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(g.jitRebindL)
	// No frame of the handlers' above the level's: a native context in use
	// is no other level's to take.
	a.CmpMemImm8(R10, ncDepth, 0)
	a.Jcc(CondNE, fail)
	a.Load(R8, R10, ncRT)
	a.Load(R9, R8, rtRel(off("Runtime.jit")))
	// The run's root context, regRunAt's past one; the level its or past.
	a.Load(RAX, R9, off("jitState.regRunAt"))
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, fail)
	a.Lea(RAX, RAX, -1)
	a.Load(RCX, RDI, abi.OffLevel)
	a.Op(Cmp, RCX, RAX, true)
	a.Jcc(CondB, fail)
	// The run's frame the runtime's top frame: native code runs the run
	// and its native callees' levels, no frame past them -- none the
	// handlers run, nor a run the bridge entered from them.
	a.Load(RDX, R8, offRtFrameDepth)
	a.Store(R10, scr(sV0), RDX)
	a.Lea(RSI, RDX, -1)
	a.OpMem(Sub, RSI, R8, offRtFrameBase, true)
	a.CmpMem(RSI, R8, offRtCur+8, true)
	a.Jcc(CondAE, fail)
	a.MovImm(R11, uint64(size("frame")))
	a.Imul(RSI, R11)
	a.AddMem(RSI, R8, offRtCur)
	a.CmpMem(RAX, R9, off("jitState.regRuns")+8, true)
	a.Jcc(CondAE, fail)
	a.MovRR(R11, RAX)
	a.MovImm(RDX, uint64(size("jitRegRun")))
	a.Imul(R11, RDX)
	a.AddMem(R11, R9, off("jitState.regRuns"))
	a.CmpMem(RSI, R11, off("jitRegRun.f"), true)
	a.Jcc(CondNE, fail)
	// The level's frame's depth past it (vm's jitInLevelDepth), and its
	// slot in the frames' block at hand.
	a.Load(RDX, R10, scr(sV0))
	a.Op(Add, RDX, RCX, true)
	a.Op(Sub, RDX, RAX, true)
	// A native callee's level a built-in's loop calls -- the context
	// below it its caller's, not an inlined callee's (LiveSkip) past the
	// run's, and in a loop (its Loop) -- has the built-in's frame below
	// its own (vm's jitInLoopBelow): one more.
	depth, loopFrame := a.NewLabel(), a.NewLabel()
	a.Op(Cmp, RCX, RAX, true)
	a.Jcc(CondE, depth)
	a.Load(RSI, R9, off("jitState.ssaCtxs"))
	a.LoadIdx(RSI, RSI, RCX, 8, -8)
	a.CmpMemImm8(RSI, abi.OffLoop, 0)
	a.Jcc(CondE, depth)
	a.CmpMemImm8(RSI, abi.OffLive, abi.LiveSkip)
	a.Jcc(CondNE, loopFrame)
	a.Lea(RSI, RCX, -1)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondNE, depth)
	a.Bind(loopFrame)
	a.Lea(RDX, RDX, 1)
	a.Bind(depth)
	a.Store(R10, scr(sV1), RDX)
	a.Lea(RSI, RDX, -1)
	a.OpMem(Sub, RSI, R8, offRtFrameBase, true)
	a.CmpMem(RSI, R8, offRtCur+8, true)
	a.Jcc(CondAE, fail)
	a.MovImm(RDX, uint64(size("frame")))
	a.Imul(RSI, RDX)
	a.AddMem(RSI, R8, offRtCur)
	a.Store(R10, scr(sWin), RSI)
	a.Op(Cmp, RCX, RAX, true)
	a.Jcc(CondNE, nested)
	// The run's own level: no native callee's context, its frame not given
	// away, the run's own.
	a.CmpMemImm8(RDI, abi.OffReturnTo, 0)
	a.Jcc(CondNE, fail)
	a.LoadU8(RDX, R11, off("jitRegRun.given"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, fail)
	a.CmpMemImm8(R11, off("jitRegRun.own"), 0)
	a.Jcc(CondNE, fail)
	a.Load(RDX, RSI, off("frame.cl"))
	a.Jmp(haveCl)
	// A native callee's level: its closure its context's.
	a.Bind(nested)
	a.LoadU8(RDX, R9, off("jitState.regGens"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, fail)
	a.CmpMemImm8(RDI, abi.OffReturnTo, 0)
	a.Jcc(CondE, fail)
	a.Load(RDX, RDI, abi.OffClosure)
	a.Bind(haveCl)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, fail)
	a.Store(R10, scr(sRC), RDX)
	// The closure's register code: the state's, or, of other code, none Go's
	// attach refuses -- typed code, which the typed table runs, or a
	// function whose calls in tail position may give its frame away.
	same := a.NewLabel()
	a.Load(R8, RDX, offClCode)
	a.AddMem(R8, R10, ncCCBase)
	a.Load(R8, R8, offCCReg)
	a.Load(R11, R10, ncSt)
	a.CmpMem(R8, R11, offStC, true)
	a.Jcc(CondE, same)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	a.LoadU8(RAX, R8, off("regCode.typed"))
	a.Op(Test, RAX, RAX, false)
	a.Jcc(CondNE, fail)
	a.Load(RAX, RDX, off("closure.fn"))
	a.LoadU8(RAX, RAX, off("Function.HasTailCall"))
	a.Op(Test, RAX, RAX, false)
	a.Jcc(CondNE, fail)
	a.Bind(same)
	// What jitIn checks, integers stored as they are.
	a.Load(RAX, RDI, abi.OffCode)
	a.Store(R10, off("nativeCtx.jitCode"), RAX)
	a.Load(RAX, RDI, abi.OffLocals)
	a.Store(R10, off("nativeCtx.jitLocals"), RAX)
	a.Load(RAX, R10, scr(sV0))
	a.Store(R10, off("nativeCtx.jitFrom"), RAX)
	a.Load(RAX, R9, off("jitState.regRunAt"))
	a.Store(R10, off("nativeCtx.jitRunAt"), RAX)
	a.Load(RAX, R10, scr(sV1))
	a.Store(R10, off("nativeCtx.jitDepth"), RAX)
	// The base state's window base, in values from the stack's start.
	a.Load(R8, R10, ncRT)
	a.Load(RAX, RDI, abi.OffLocals)
	a.OpMem(Sub, RAX, R8, offRtStack, true)
	a.ShiftImm(Shr, RAX, 4, true)
	a.Store(R11, off("regState.wb"), RAX)
	a.IncMem(R9, off("jitState.jitInRebinds"))
	// Its registers, frame, closure and register code, through the
	// barrier: RDI the native context, R10 the flag, as the handlers have
	// them.
	a.MovRR(RDI, R10)
	a.Load(R10, RDI, ncWB)
	a.LoadU8(R10, R10, 0)
	a.Store8(RDI, ncTagBase, R10)
	a.Load(R10, RDI, ncTagBase)
	for _, f := range []struct {
		at  int32
		val func()
	}{
		{offStRegs, func() {
			a.Load(RCX, RDI, off("nativeCtx.jitL"))
			a.Load(RCX, RCX, abi.OffLocals)
		}},
		{offStF, func() { a.Load(RCX, RDI, scr(sWin)) }},
		{offStCl, func() { a.Load(RCX, RDI, scr(sRC)) }},
		{offStC, func() {
			a.Load(RCX, RDI, scr(sRC))
			a.Load(RCX, RCX, offClCode)
			a.AddMem(RCX, RDI, ncCCBase)
			a.Load(RCX, RCX, offCCReg)
		}},
	} {
		a.Load(RAX, RDI, ncSt)
		a.Lea(RAX, RAX, f.at)
		f.val()
		g.ptrTo()
	}
	// On in jitIn: R10 the native context, RDI the level's.
	a.MovRR(R10, RDI)
	a.Load(RDI, R10, off("nativeCtx.jitL"))
	a.Jmp(g.jitCheckedL)
}

// jitInline is jitIn's check of a call made from a callee the level's code
// inlined (GoCallState's Inline), R8 the call's state and RDI the level's
// context, R9 kept: the call's description of the inlined frames it is made
// from (Context's CallState), which Go makes the frames of where it needs
// them (vm's jitRegCallFrames), the innermost the one the call's state
// names, as Go's jitGoFrameCall checks; their count in the scratch's
// sSaved. Anything else is the call of Go. Laid at the block's end.
func (g *nativeGen) jitInline() {
	a := g.a
	fail := g.jitInFailL
	a.Align(16)
	a.Bind(g.jitInlineL)
	a.Load(RCX, RDI, abi.OffCallState)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, fail)
	a.LoadU16(RAX, RCX, int32(unsafe.Offsetof(abi.CallState{}.InlineN)))
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, fail)
	// The innermost: Frame.Inlines[InlineAt+InlineN-1].
	a.LoadU32(RDX, RCX, int32(unsafe.Offsetof(abi.CallState{}.InlineAt)))
	a.Op(Add, RDX, RAX, true)
	a.Lea(RDX, RDX, -1)
	a.MovImm(R11, uint64(unsafe.Sizeof(abi.ExitInline{})))
	a.Imul(RDX, R11)
	a.Load(R11, RCX, int32(unsafe.Offsetof(abi.CallState{}.Frame)))
	a.AddMem(RDX, R11, int32(unsafe.Offsetof(abi.ExitFrame{}.Inlines)))
	a.Load(R11, RDX, int32(unsafe.Offsetof(abi.ExitInline{}.Closure)))
	a.CmpMem(R11, R8, int32(unsafe.Offsetof(abi.GoCallState{}.Inline)), true)
	a.Jcc(CondNE, fail)
	a.LoadU32(R11, R8, int32(unsafe.Offsetof(abi.GoCallState{}.InlinePC)))
	a.CmpMem(R11, RDX, int32(unsafe.Offsetof(abi.ExitInline{}.PC)), true)
	a.Jcc(CondNE, fail)
	a.Store(R10, scr(sSaved), RAX)
	a.Jmp(g.jitInlineBackL)
}

// bridgeAMD64 lays the feedback variant's bridge routines in its block
// (bridgeCheck, bridgeIn, bridgeAdapter, and jitIn, jitBack and jitOut,
// the other way), and gives b their offsets once the block is made; late
// lays what it lays after the block's routines (jitRebind).
func bridgeAMD64(a *Asm, v *variant) (late func(), set func(b *block)) {
	g := &nativeGen{a: a, v: v}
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

// jitIn reads the operands of a call of Go as 16-byte words (abi.GoArg)
// on the 64-bit hosts the generator runs on; on a 32-bit one, where the
// package still builds, the check is 0 ^ 0.
const host64 = unsafe.Sizeof(uintptr(0)) / 8

var _ [0]struct{} = [unsafe.Sizeof(abi.GoArg{})*host64 ^ 16*host64]struct{}{}
