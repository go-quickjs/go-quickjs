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
// a construction, whose result the level's end makes (contIn's
// levelEnd).
func (g *nativeGen) bridgeCallAs(mode int) {
	a := g.a
	back, copyAt, inPlaceAt := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LeaLabel(R8, back)
	a.JmpMem(RDI, off("nativeCtx.bridge"))
	a.Bind(back)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, copyAt)
	g.outOfLine(func() {
		a.Bind(copyAt)
		a.OpImm(Cmp, RDX, 2, false)
		a.Jcc(CondE, inPlaceAt)
		g.bridging = true
		saved := g.entFast
		g.entFast = false
		g.enter(mode, copyAt)
		g.bridging = false
		// A callee the check runs in place (inPlaceCheck): its frame made
		// as for any call, the call counted toward its retry where the
		// check says, and its first instruction dispatched (inPlaceIn).
		a.Bind(inPlaceAt)
		g.inPlace = true
		g.enter(mode, inPlaceAt)
		g.inPlace = false
		g.entFast = saved
	})
}

// bridgeCheck is the feedback variant's bridge (bridgeCall): where the
// callee's code may be entered by the bridge -- its entry word set (vm's
// jitRegEntry.bridgeWord, which the events of Go's per-call policy set)
// and the runtime's state letting it -- back at R8 with EDX 1, RCX, RSI,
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
	// The code the template names, and its entry word (vm's
	// jitRegEntry.bridgeWord): not 0 where the code's state lets the bridge
	// enter it, which the events that change that state set, so that no
	// call asks the state itself.
	a.Load(R8, RCX, offECl)
	a.Load(R8, R8, offClCode)
	a.Load(RDX, R8, off("closureCode.jitReg"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, fail)
	a.CmpMemImm8(RDX, off("jitRegEntry.bridgeWord"), 0)
	a.Jcc(CondE, fail)
	// The JIT on, and a context free: the next, and as many past it as
	// its inlined frames take (jitRegLevelsFit) within the VM's frames'
	// limit, the callee's frame counted.
	a.Load(RSI, RDI, ncRT)
	a.TestMem8(RSI, rtRel(off("Runtime.jitEnabled")), 0xff)
	a.Jcc(CondE, fail)
	a.Load(R9, RSI, rtRel(off("Runtime.jit")))
	// Room on the bridge stack for the level's entry (jitState's
	// bridges), which Go grows where a call it makes finds it full
	// (vm's jitBridgeLink).
	a.Load(RAX, R9, off("jitState.bridges")+8)
	a.CmpMem(RAX, R9, off("jitState.bridges")+16, true)
	a.Jcc(CondAE, fail)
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
	// Room past the window for the callee's frame as its code lays it
	// and as Go expands it -- its registers and what any compile lays
	// past them (vm's jitState regRoom, which native callers' StackEnd
	// leaves below the stack's end): the handlers' check is of its
	// registers alone.
	a.Load(RAX, RDI, scr(sWin))
	a.OpMem(Sub, RAX, RSI, offRtStack, true)
	a.ShiftImm(Shr, RAX, 4, true)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RCX, RCX, offERC)
	a.LoadS32(RCX, RCX, offRCNumRegs)
	a.Op(Add, RAX, RCX, true)
	a.OpMem(Add, RAX, R9, off("jitState.regRoom"), true)
	a.CmpMem(RAX, RSI, offRtStack+8, true)
	a.Jcc(CondA, fail)
	// What the contexts share theirs, from this one on (jitShareContexts):
	// the VM's stack and the callee's scope (vm's closure.scope).
	a.OpMem(Cmp, R8, R9, off("jitState.ssaSharedFrom"), true)
	a.Jcc(CondL, fail)
	a.Load(RAX, RSI, offRtStack)
	a.OpMem(Cmp, RAX, R9, off("jitState.ssaShared")+off("jitShared.stackBase"), true)
	a.Jcc(CondNE, fail)
	// A callee with no environment of its own has its realm's scope: the
	// contexts' where the realm is the one they share it of (jitShared's
	// realm); one with an environment, the environment.
	scope, shared := a.NewLabel(), a.NewLabel()
	a.Load(RCX, RDI, scr(sE))
	a.Load(RCX, RCX, offECl)
	a.Load(RAX, RCX, offClCode)
	a.Load(RAX, RAX, off("closureCode.env"))
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondNE, scope)
	a.Load(RAX, RCX, off("closure.realm"))
	a.OpMem(Cmp, RAX, R9, off("jitState.ssaShared")+off("jitShared.realm"), true)
	a.Jcc(CondNE, fail)
	a.Jmp(shared)
	a.Bind(scope)
	a.OpMem(Cmp, RAX, R9, off("jitState.ssaShared")+off("jitShared.global"), true)
	a.Jcc(CondNE, fail)
	a.Bind(shared)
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

// inPlaceIn is the end of enter's copy for a callee the bridge's check
// runs in place (inPlaceCheck), its frame made the top one, R12 its
// window: the call counted toward its retry where the check says
// (nativeCtx.inPlace the count's address, or 1 for none), and its first
// instruction dispatched as a call handler dispatches it.
func (g *nativeGen) inPlaceIn() {
	a := g.a
	uncounted := a.NewLabel()
	a.Load(R8, RDI, off("nativeCtx.inPlace"))
	a.StoreImm(RDI, off("nativeCtx.inPlace"), 0)
	a.OpImm(Cmp, R8, 1, true)
	a.Jcc(CondE, uncounted)
	a.IncMem(R8, 0)
	a.Bind(uncounted)
	g.dispatch()
}

// bridgeIn is the feedback variant's bridgeIn (bridgeEnter): the
// callee's code entered by its link's call entry in the next context, as
// a native caller of the optimizing tier enters it, R12 its window, below
// which enter's copy (enterLevel) wrote the frame record, whose
// continuation the level returns to (mir's returnTail): no frame of the
// handlers' made, nothing of theirs left to undo at its return but what
// a continuation does after any level (contIn's levelEnd). The context's
// retDone says a level of the code runs (3), the context the level's
// (jitCtx), the budget it began with (jitEdges); the runtime's contexts'
// top past it, its bridged levels one more, its budget the handlers',
// the stack's top the callee's window, which the code's frame begins at,
// and the contexts' bounds the VM's frames' at this depth, the level one
// of them (jitShareContexts).
func (g *nativeGen) bridgeIn() {
	a := g.a
	a.Align(16)
	a.Bind(g.bridgeInL)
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
	// Its entry on the bridge stack (vm's jitBridgeEntry), pushed, the
	// check having found its room: what enter's copy said of it, its
	// closure, the cache entry's, the budget it begins with and its
	// window's index, which names it -- for its end (levelEnd) and Go's
	// take of it, in no word of its context's; then the context's state of
	// the level.
	a.Load(R10, R9, off("jitState.bridges")+8)
	a.Lea(RCX, R10, 1)
	a.Store(R9, off("jitState.bridges")+8, RCX)
	a.ShiftImm(Shl, R10, 6, true)
	a.AddMem(R10, R9, off("jitState.bridges"))
	a.Load(RCX, RDI, off("nativeCtx.levelKept"))
	a.Store(R10, off("jitBridgeEntry.kept"), RCX)
	a.Load(RCX, RDI, off("nativeCtx.levelCtor"))
	a.Store(R10, off("jitBridgeEntry.ctor"), RCX)
	a.StoreImm(R10, off("jitBridgeEntry.framed"), 0)
	a.Store(R10, off("jitBridgeEntry.edges"), R11)
	a.Load(RCX, RDI, scr(sBase))
	a.Store(R10, off("jitBridgeEntry.base"), RCX)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RCX, RCX, offECl)
	a.Load(RCX, RCX, offClCode)
	a.AddMem(RCX, RDI, ncCCBase)
	a.Load(RCX, RCX, ccRel(off("closureCode.jitReg")))
	a.Store(R10, off("jitBridgeEntry.e"), RCX)
	a.Store(R10, off("jitBridgeEntry.nc"), RDI)
	a.Store(R10, off("jitBridgeEntry.slot"), R8)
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
	// frames to tailCallDepth (jitShareContexts), at the depth the level's
	// own frame makes, which the runtime's frame depth does not count; a
	// change of them told (ssaSharedGen). Made only where the level or that
	// depth is not the one the bridge last made them for (jitState's
	// boundsKey, which each of Go's writes of them resets): an entry of a
	// loop's calls of a callee finds them made.
	pos, tailPos, lim, same, changed, compute := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	key := off("jitState.boundsKey")
	a.Load(RAX, RSI, offRtFrameDepth)
	a.Lea(RAX, RAX, 1)
	a.CmpMem(RAX, R9, key+8, true)
	a.Jcc(CondNE, compute)
	a.CmpMem(R8, R9, key, true)
	a.Jcc(CondE, same)
	a.Bind(compute)
	a.Store(R9, key, R8)
	a.Store(R9, key+8, RAX)
	a.Load(RCX, RSI, offRtMaxFrames)
	a.Op(Sub, RCX, RAX, true)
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
	a.Op(Sub, R10, RAX, true)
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
	// A callee that keeps its arguments (enter's copy put them on the
	// argument stack, from the scratch's sKa, levelKept of them): their
	// count and as many as the context holds, in its context, as a native
	// call gives them (abi.Context's Argc, Args), the words as they are:
	// the argument stack keeps them alive.
	noArgs, copyArg, copied, fits := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(R8, RDI, scr(sRC))
	a.LoadU8(RCX, R8, offRCArgs)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, noArgs)
	a.Load(RCX, RDI, off("nativeCtx.levelKept"))
	a.OpImm(Sub, RCX, 1, true)
	a.Store(RDX, abi.OffArgc, RCX)
	a.OpImm(Cmp, RCX, abi.MaxGoArgs, true)
	a.Jcc(CondBE, fits)
	a.MovImm(RCX, abi.MaxGoArgs)
	a.Bind(fits)
	a.Load(R8, RDI, scr(sKa))
	a.ShiftImm(Shl, R8, 4, true)
	a.Load(RAX, RSI, offRtArgStack)
	a.Op(Add, R8, RAX, true)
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
	// The code entered: the level's context in the context register,
	// which its call entry takes as every level's (no context of its
	// own), where it returns to -- the record's
	// continuation, which enter's copy wrote -- its closure and its link
	// in mir's call registers (callRet RAX, callClosure RCX, callLink
	// R11), the callee from the scratch's cache entry.
	a.Load(RCX, RDI, scr(sE))
	a.Load(RCX, RCX, offECl)
	a.Load(RAX, RCX, offClCode)
	a.AddMem(RAX, RDI, ncCCBase)
	a.Load(RAX, RAX, ccRel(off("closureCode.jitReg")))
	a.Load(R11, RAX, off("jitRegEntry.in"))
	a.Load(R8, RAX, off("jitRegEntry.inEntry"))
	// The callee's depth word (abi.LevelDepth): the frame past the
	// runtime's count, the first level of its run, in R10 until
	// jumpWithDepth puts it in mir's register.
	a.Load(R10, RDI, ncRT)
	a.Load(R10, R10, offRtFrameDepth)
	a.Lea(R10, R10, 1)
	a.ShiftImm(Shl, R10, abi.DepthShift, true)
	// The level's window's index (the scratch's base, where the stack's
	// top is) and its mark, in its context, which its call entry no longer
	// writes: Go's views of the levels past it start below it.
	a.Load(R9, RDI, scr(sBase))
	a.Store(RDX, abi.OffBase, R9)
	a.StoreImm(RDX, abi.OffLive, abi.LiveCall)
	// Whether its calls in tail position give its frame up (abi.Context's
	// TailFrame, which the code's entry takes into its header where it
	// lays one), as a native caller says it at its call (ssa.CallSite's
	// TailFrame): a call's frame that keeps no arguments, not a
	// construction's, as the interpreter gives one up (regTail). Its
	// entry on the bridge stack names its function's code, not its
	// closure, which a frame given up no longer holds (jitBridgeEntry's
	// e). FrameThis, no frame of Go's: a native callee's.
	keeps := a.NewLabel()
	a.StoreImm(RDX, abi.OffTailFrame, 0)
	a.StoreImm(RDX, abi.OffFrameThis, 0)
	a.CmpMemImm8(RDI, off("nativeCtx.levelKept"), 0)
	a.Jcc(CondNE, keeps)
	a.CmpMemImm8(RDI, off("nativeCtx.levelCtor"), 0)
	a.Jcc(CondNE, keeps)
	a.StoreImm(RDX, abi.OffTailFrame, 1)
	a.Bind(keeps)
	a.MovRR(RDI, RDX)
	a.Load(RAX, R12, recRet)
	// The call entry writes the frame record's continuation, call and
	// caller's window (mir's frameRecord): the words enter's copy wrote,
	// in the registers it writes them from, which it leaves as they are.
	a.Load(RBX, R12, recPC)
	a.Load(RSI, R12, recBase)
	g.jumpWithDepth(R8, R10)
}

// depthReg is mir's regDepth, the register a native call passes its
// callee's frame depth in (abi.LevelDepth): R13, which is the handlers'
// rTab too. jumpWithDepth alone sets it, in the instruction before its
// jump, so that no read of rTab can follow its write.
const depthReg = R13

// jumpWithDepth sets depthReg from from and jumps to target, an optimized
// code's call entry.
func (g *nativeGen) jumpWithDepth(target, from Reg) {
	g.a.MovRR(depthReg, from)
	g.a.JmpReg(target)
}

// levelEnd is a continuation's end of a level of optimized code the
// handlers entered with no frame of their own (enterLevel), R8 the
// level's window, RDX its context, RDI the native context that entered
// it, R9 where to go on, R12 and RBX the caller's window and call, the
// value in the scratch's sV0 and sV1, the caller's state the top frame's
// still -- a routine of the bridge's block, which every native context of
// a build with the JIT names (nativeCtx's levelEnd):
// the level's state let go of -- its context's Native, the native
// context's level (jitCtx) and retDone, the contexts' top its own again,
// the bridged levels one fewer -- the back edges it took counted toward
// its function's work at its loops' mean length (jitEntry's bridgeWork),
// the arguments it kept on the argument stack (levelKept) given back, a
// construction's result made as ret makes one (levelCtor: what is not an
// object gives the receiver, the level's register 1), the stack's top the
// caller's, and the registers the handlers keep that the code does not,
// read again after the call: the budget the runtime's, which the code
// counted, the table, the caches and the tag base with the barrier's
// flag. It keeps RDI, R8, R9, R12, RBX and R14 (blCont's way back).
func (g *nativeGen) levelEnd() {
	a := g.a
	a.Align(16)
	a.Bind(g.levelEndL)
	a.Load(RSI, RDI, ncRT)
	a.Load(RCX, RSI, rtRel(off("Runtime.jit")))
	// Its entry on the bridge stack popped (bridgeIn's), R10 its address,
	// read below before anything pushes again.
	a.Load(R10, RCX, off("jitState.bridges")+8)
	a.OpImm(Sub, R10, 1, true)
	a.Store(RCX, off("jitState.bridges")+8, R10)
	a.ShiftImm(Shl, R10, 6, true)
	a.AddMem(R10, RCX, off("jitState.bridges"))
	a.Load(RAX, R10, off("jitBridgeEntry.slot"))
	a.Store(RCX, off("jitState.ctxTop"), RAX)
	a.StoreImm(RDX, abi.OffNative, 0)
	// No native call's level in the context any more (bridgeIn's
	// LiveCall): the level ended, and no return of native code clears it.
	a.StoreImm(RDX, abi.OffLive, 0)
	a.DecMem(RCX, off("jitState.bridged"))
	a.StoreImm(RDI, off("nativeCtx.jitCtx"), 0)
	a.StoreImm(RDI, ncRetDone, 0)
	a.Load(R11, RSI, offRtBackEdges)
	none := a.NewLabel()
	a.Load(RCX, R10, off("jitBridgeEntry.e"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, none)
	a.Load(RAX, R10, off("jitBridgeEntry.edges"))
	a.Op(Sub, RAX, R11, true)
	a.Jcc(CondLE, none)
	a.ImulMem(RAX, RCX, off("jitRegEntry.loopMean"), true)
	a.Load(RCX, RCX, off("jitRegEntry.life"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, none)
	a.OpMem(Add, RAX, RCX, off("jitEntry.bridgeWork"), true)
	a.Store(RCX, off("jitEntry.bridgeWork"), RAX)
	a.Bind(none)
	// The arguments the level kept given back, and a construction's result
	// made -- what is not an object gives the receiver, the level's
	// register 1 (R8+16) -- whether a call made its frame or not.
	noKept, notCtor, isObj := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(RCX, R10, off("jitBridgeEntry.kept"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, noKept)
	a.Load(RAX, RSI, offRtArgStack+8)
	a.Op(Sub, RAX, RCX, true)
	a.OpImm(Add, RAX, 1, true)
	a.Store(RSI, offRtArgStack+8, RAX)
	a.Bind(noKept)
	a.CmpMemImm8(R10, off("jitBridgeEntry.ctor"), 0)
	a.Jcc(CondE, notCtor)
	a.Load(RCX, RDI, scr(sV0))
	a.CmpMem(RCX, RDI, ncObjBits, true)
	a.Jcc(CondE, isObj)
	a.Load(RCX, R8, 16)
	a.Store(RDI, scr(sV0), RCX)
	a.Load(RCX, R8, 24)
	a.Store(RDI, scr(sV1), RCX)
	a.Bind(isObj)
	a.Bind(notCtor)
	// A level whose call by the handlers made it a frame of theirs
	// (levelFramed): that frame popped, as a return pops one (retPop), and
	// on at the continuation's callerState, the scratch's sI, which makes
	// the caller's state the top frame's again.
	unframed, low := a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(R10, off("jitBridgeEntry.framed"), 0)
	a.Jcc(CondE, unframed)
	a.Load(RAX, RDI, ncNF)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(RAX, offFRegKind, RCX)
	a.Store(RAX, offFArgs+8, RCX)
	a.DecMem(RSI, offRtFrameDepth)
	a.Load(RCX, RDI, ncDepth)
	a.OpImm(Sub, RCX, 1, true)
	a.Store(RDI, ncDepth, RCX)
	a.CmpMem(RCX, RDI, ncFramed, true)
	a.Jcc(CondGE, low)
	a.Store(RDI, ncFramed, RCX)
	a.Bind(low)
	a.StoreImm(RDI, ncTopOK, 0)
	a.Load(R13, RDI, ncTable)
	g.tagRefresh()
	a.JmpMem(RDI, scr(sI))
	a.Bind(unframed)
	// The stack's top the caller's: past its registers, or the base
	// frame's as its run was entered.
	base, top := a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, ncDepth, 0)
	a.Jcc(CondE, base)
	a.MovRR(RAX, R12)
	a.OpMem(Sub, RAX, RSI, offRtStack, true)
	a.ShiftImm(Shr, RAX, 4, true)
	a.Load(RCX, RDI, ncRC)
	a.LoadS32(RDX, RCX, offRCNumRegs)
	a.Op(Add, RAX, RDX, true)
	a.Jmp(top)
	a.Bind(base)
	a.Load(RAX, RDI, ncBaseTop)
	a.Bind(top)
	a.Store(RSI, offRtStackTop, RAX)
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	g.tagRefresh()
	a.JmpReg(R9)
}

// jitLevel is jitIn's, and the native comparison's (jitCompare), check
// that the level whose context RDI is may call by the handlers, and its
// taking of the native context it calls on, failEarly where it may not,
// RDI the level's context -- the context of its run, which every level
// of the run runs in -- nothing written. A level the handlers entered
// with no frame of their own (its bridge stack entry, bridgedTop) may
// not: Go takes it over, its frame made, and calls (vm's jitBridgeTakeAll); nor a native callee's
// level of such a run, whose call Go makes. Any other level: a run a
// native loop runs (jitState's inNC, through the context's Region, the
// jitState), the run calls of Go are of (regRunAt), no level the bridge
// entered that Go has not taken over below it, the level the run's own --
// the loop's top frame's, its window the context's Base's -- or a native
// callee's level of it, on top, its window the one the call of Go's
// routine wrote (the context's Locals), with no generator function's
// level from it down to the run's (jitLevelGens), of a closure whose
// register code is not typed, and the loop's top frame's Go frame made. A
// level whose function makes calls in tail position is taken as any other:
// its frame given to another function's code natively has that function's
// header (mir's tailEntry lays it, its closure the one the call's checks
// found), which the closure is read from, and a run's own frame Go gives
// to another function's code (vm's jitRegTailTo) has no native context
// for the rest of its stretch (inNC 0), nor after (jitInNCFor). Its frame's depth in the context's
// InDepth: the runtime's for the run's own level, and for a native
// callee's its depth word's (abi.LevelDepth), past the run's frame, the
// frames of the calls inlined below it and a built-in loop's frame. Then
// the native context the call's (InNC), its level's context this one (its
// jitL, the one before kept in InPrevNL, which jitUnlevel puts back), the
// run kept (InRunAt); R10 the native context, R9 the jitState. It uses
// RAX, RCX, RDX, RSI, R8 and R11.
func (g *nativeGen) jitLevel(failEarly Label) {
	a := g.a
	depthDone, depth, root := a.NewLabel(), a.NewLabel(), a.NewLabel()
	bridged, commit, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(R9, RDI, abi.OffRegion)
	g.bridgedTop(R10, R8, bridged)
	a.Load(R10, R9, off("jitState.inNC"))
	a.Op(Test, R10, R10, true)
	a.Jcc(CondE, failEarly)
	a.CmpMemImm8(R9, off("jitState.bridged"), 0)
	a.Jcc(CondNE, failEarly)
	// The run's root context, RAX, regRunAt's past one; the level, RCX.
	a.Load(RAX, R9, off("jitState.regRunAt"))
	a.Lea(RAX, RAX, -1)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondS, failEarly)
	a.Load(RCX, RDI, abi.OffLevel)
	a.Load(R8, R10, ncRT)
	a.Load(RDX, R8, offRtFrameDepth)
	a.Op(Cmp, RCX, RAX, true)
	a.Jcc(CondNE, failEarly)
	// The run's own level: its window the context's Base's.
	g.ownWindow(RSI)
	a.Jcc(CondE, root)
	// A native callee's level on top: no generator's resumption among the
	// levels from it down to the run's (jitLevelGens), its closure's
	// register code not typed.
	g.jitLevelGens(failEarly)
	// Its closure, its frame's core's (abi.CoreAt): the level runs on top,
	// its frame ending at the stack's top. R8 the runtime again.
	a.Load(R8, R10, ncRT)
	g.levelEndAt(R11, RSI, R8)
	// Its depth, its core's (abi.LevelDepth): the interpreter's count of
	// its frame, as its native caller gave it -- past the run's, the
	// frames of the calls inlined below it and a built-in loop's frame.
	a.Load(RDX, R11, coreNum)
	a.ShiftImm(Shr, RDX, abi.DepthShift, true)
	a.Load(R11, R11, coreRef)
	a.Op(Test, R11, R11, true)
	a.Jcc(CondE, failEarly)
	a.Load(RSI, R11, offClCode)
	a.AddMem(RSI, R10, ncCCBase)
	a.Load(RSI, RSI, offCCReg)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, failEarly)
	a.LoadU8(RSI, RSI, off("regCode.typed"))
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondNE, failEarly)
	a.Jmp(depth)
	// The run's own level.
	a.Bind(root)
	a.Bind(depth)
	a.Bind(depthDone)
	// The level's In words, R11.
	a.Load(R11, RDI, abi.OffIn)
	a.Store(R11, abi.OffInDepth, RDX)
	a.StoreImm(R11, abi.OffInFramed, 0)
	a.Lea(R8, RAX, 1)
	a.Store(R11, abi.OffInRunAt, R8)
	// The loop's top frame's Go frame made: the callee's frame is the
	// first past what Go has made of it (nativeMake).
	a.Load(R8, R10, ncDepth)
	a.CmpMem(R8, R10, ncFramed, true)
	a.Jcc(CondNE, failEarly)
	// The native context the call's, its level this.
	a.Bind(commit)
	a.Store(R11, abi.OffInNC, R10)
	a.Load(R8, R10, off("nativeCtx.jitL"))
	a.Store(R11, abi.OffInPrevNL, R8)
	a.Store(R10, off("nativeCtx.jitL"), RDI)
	a.Jmp(done)
	// A level the handlers entered with no frame of their own (its
	// bridge stack entry): its frame made theirs, on top of its caller's, the native
	// context's top frame, where no call of it has made it yet
	// (levelFrame); then its frame at the runtime's frame depth, its own
	// run's root as far as the call goes (InRunAt). Its Go frame, where Go
	// has not made it -- a call's, which Go makes from its record
	// (nativeMake) -- is counted made while the call is under way
	// (InFramed), so that the frames Go makes from the records past it are
	// the callee's alone, and is made where Go reads one (jitInMakeFrames).
	a.Bind(bridged)
	g.ownWindow(RSI)
	a.Jcc(CondNE, failEarly)
	// Its own run as far as the call goes, its entry's slot (InRunAt);
	// the native context its entry's.
	a.Load(R11, RDI, abi.OffIn)
	a.Load(R8, R10, off("jitBridgeEntry.slot"))
	a.Lea(R8, R8, 1)
	a.Store(R11, abi.OffInRunAt, R8)
	a.Load(R10, R10, off("jitBridgeEntry.nc"))
	g.levelFrame(failEarly)
	a.Load(R11, RDI, abi.OffIn)
	a.Load(R8, R10, ncRT)
	a.Load(RDX, R8, offRtFrameDepth)
	a.Store(R11, abi.OffInDepth, RDX)
	a.StoreImm(R11, abi.OffInFramed, 0)
	a.Load(R8, R10, ncDepth)
	a.CmpMem(R8, R10, ncFramed, true)
	a.Jcc(CondE, commit)
	a.Lea(RSI, R8, -1)
	a.CmpMem(RSI, R10, ncFramed, true)
	a.Jcc(CondNE, failEarly)
	a.Store(R10, ncFramed, R8)
	a.StoreImm(R11, abi.OffInFramed, 1)
	a.Jmp(commit)
	a.Bind(done)
}

// jitInNC is jitIn's finding of the native context jitLevel takes for the
// level whose context RDI is, R10, before it weighs the level: a level the
// bridge entered's own, its bridge stack entry's (bridgedTop), else the
// native loop's that runs the run (jitState's inNC, through the context's
// Region), failEarly where there is none. It uses R10 and R11.
func (g *nativeGen) jitInNC(failEarly Label) {
	a := g.a
	own, done, none := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(R11, RDI, abi.OffRegion)
	a.Load(R10, R11, off("jitState.bridges")+8)
	a.Op(Test, R10, R10, true)
	a.Jcc(CondE, none)
	a.ShiftImm(Shl, R10, 6, true)
	a.AddMem(R10, R11, off("jitState.bridges"))
	a.Lea(R10, R10, -size("jitBridgeEntry"))
	a.Load(R11, R11, off("jitState.regRunAt"))
	a.CmpMem(R11, R10, off("jitBridgeEntry.slot"), true)
	a.Load(R11, RDI, abi.OffRegion)
	a.Jcc(CondBE, own)
	a.Bind(none)
	a.Load(R10, R11, off("jitState.inNC"))
	a.Op(Test, R10, R10, true)
	a.Jcc(CondE, failEarly)
	a.Jmp(done)
	a.Bind(own)
	a.Load(R10, R10, off("jitBridgeEntry.nc"))
	a.Bind(done)
}

// bridgedTop goes to bridged where the level on top of the context RDI,
// R9 its jitState, is one the bridge entered or a native callee of one:
// the bridge stack's top entry (vm's jitBridgeEntry) entered past the
// innermost run of Go's (its slot at or past regRunAt), dst its address.
// A level the bridge entered runs on top until it ends or Go takes it,
// which pops its entry; a run Go begins past it is past its slot. It uses
// tmp.
func (g *nativeGen) bridgedTop(dst, tmp Reg, bridged Label) {
	a := g.a
	none := a.NewLabel()
	a.Load(dst, R9, off("jitState.bridges")+8)
	a.Op(Test, dst, dst, true)
	a.Jcc(CondE, none)
	a.ShiftImm(Shl, dst, 6, true)
	a.AddMem(dst, R9, off("jitState.bridges"))
	a.Lea(dst, dst, -size("jitBridgeEntry"))
	a.Load(tmp, dst, off("jitBridgeEntry.slot"))
	a.CmpMem(tmp, R9, off("jitState.regRunAt"), true)
	a.Jcc(CondAE, bridged)
	a.Bind(none)
}

// ownWindow sets the flags for whether the level on top of the run whose
// context is RDI is the run's own, which CondE then says: the window its
// call of Go's routine wrote (the context's Locals) the context's Base's.
// It uses r.
func (g *nativeGen) ownWindow(r Reg) {
	a := g.a
	a.Load(r, RDI, abi.OffBase)
	a.ShiftImm(Shl, r, 4, true)
	a.AddMem(r, RDI, abi.OffStackBase)
	a.CmpMem(r, RDI, abi.OffLocals, true)
}

// levelFrame makes the frame of the level whose context is RDI, which the
// handlers of native context R10 entered with no frame of their own, a
// frame of theirs, as their call handler makes a call's (enter): its Go
// frame at the runtime's depth, in the block at hand -- a call's, which Go
// makes from its record where it reads one (nativeMake); a
// construction's (its bridge entry's ctor) or one that keeps its
// arguments (its kept) written whole, each pointer word through the barrier's routine, where every frame below
// it is made (the context's framed at its depth), and counted made -- the
// depths one more, the native context's top frame this one; where a call
// of it made it already (its bridge entry's framed), nothing. A whole
// frame with one below it not made, or a frame past the block at hand or
// the frames' limit: failEarly, Go's call, which makes it (vm's
// jitBridgeTake), as it is for a level whose frame a call in tail position
// gave natively to code that keeps its arguments or reads new.target,
// which its entry, the entered function's, knows nothing of: Go makes its
// frame, with the arguments in the level's area (jitBridgeGivenArgs). It
// uses RAX, RCX, RDX, RSI and R8.
func (g *nativeGen) levelFrame(failEarly Label) {
	a := g.a
	have, full, afterKind := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(R8, R10, ncRT)
	g.bridgeTop(RCX, RAX, R8)
	a.CmpMemImm8(RCX, off("jitBridgeEntry.framed"), 0)
	a.Jcc(CondNE, have)
	a.Load(RDX, R8, offRtFrameDepth)
	a.CmpMem(RDX, R8, offRtMaxFrames, true)
	a.Jcc(CondGE, failEarly)
	a.MovRR(RSI, RDX)
	a.OpMem(Sub, RSI, R8, offRtFrameBase, true)
	a.CmpMem(RSI, R8, offRtCur+8, true)
	a.Jcc(CondAE, failEarly)
	a.MovImm(RAX, uint64(sizeFrame))
	a.Imul(RSI, RAX)
	a.AddMem(RSI, R8, offRtCur)
	// What the frame's last user left set (enter's test).
	a.Load(RAX, RSI, offFThisRef)
	for _, off := range []int32{offFEvalVars, offFWith, offFNative + 8} {
		a.Load(RCX, RSI, off)
		a.Op(Or, RAX, RCX, true)
	}
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondNE, failEarly)
	g.bridgeTop(RCX, RAX, R8)
	a.CmpMemImm8(RCX, off("jitBridgeEntry.kept"), 0)
	a.Jcc(CondNE, full)
	a.CmpMemImm8(RCX, off("jitBridgeEntry.ctor"), 0)
	a.Jcc(CondNE, full)
	a.Load(RCX, RDI, abi.OffBase)
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, R8, offRtStack)
	a.Load(RCX, RCX, 8)
	a.Load(RCX, RCX, sizeObj+offExtData+8)
	a.Load(RCX, RCX, off("funcData.closure"))
	g.pastRecord(RCX, failEarly)
	a.Op(Xor, RCX, RCX, false)
	a.Store(RSI, offFOpenUp+8, RCX)
	a.Store(RSI, offFArgs+8, RCX)
	a.MovImm(RCX, uint64(regFrameCall))
	a.Store8(RSI, offFRegKind, RCX)
	a.Jmp(afterKind)

	// A construction's level (its entry's ctor) or one that keeps its arguments
	// (its kept): its Go frame written whole, an entered one's or a
	// construction's, where every frame below it is made, and counted made,
	// so that Go makes none of it from a record (nativeMake).
	a.Bind(full)
	a.Load(RAX, R10, ncDepth)
	a.CmpMem(RAX, R10, ncFramed, true)
	a.Jcc(CondNE, failEarly)
	a.Store(R10, scr(sI), RDI)
	a.Store(R10, scr(sNF), RSI)
	a.Load(RAX, RDI, abi.OffBase)
	a.Store(RSI, offFBase, RAX)
	a.ShiftImm(Shl, RAX, 4, true)
	a.AddMem(RAX, R8, offRtStack)
	a.Store(R10, scr(sWin), RAX)
	a.Op(Xor, RCX, RCX, false)
	a.Store32(RSI, offFPC, RCX)
	a.Store(RSI, offFOpenUp+8, RCX)
	a.Store(RSI, offFArgs+8, RCX)
	a.MovImm(RCX, uint64(regFrameEnter))
	a.Store8(RSI, offFRegKind, RCX)
	// RDI the native context, R10 the barrier's flag, as ptrTo takes them.
	a.MovRR(RDI, R10)
	g.tagRefresh()
	g.farBarrier = true
	// The frame's closure, the level's: its callee's, the window's
	// register 0, which a construction's or a level that keeps its
	// arguments never gives up (bridgeIn's TailFrame).
	a.Load(RDX, RDI, scr(sWin))
	a.Load(RCX, RDX, 8)
	a.Load(RCX, RCX, sizeObj+offExtData+8)
	a.Load(RCX, RCX, off("funcData.closure"))
	a.Load(RSI, RDI, scr(sNF))
	a.Lea(RAX, RSI, offFCl)
	g.ptrTo()
	// Its callee, the window's register 0.
	a.Load(RDX, RDI, scr(sWin))
	a.Load(RCX, RDX, 8)
	a.Load(RSI, RDI, scr(sNF))
	a.Lea(RAX, RSI, offFCallee)
	g.ptrTo()
	// A level that keeps its arguments: the frame's args, the argc-1 on the
	// argument stack's top (its entry's kept is argc+1), and its locals, the
	// parameters' registers of the window.
	noKeptF := a.NewLabel()
	a.Load(R8, RDI, ncRT)
	g.bridgeTop(RDX, RCX, R8)
	a.Load(RDX, RDX, off("jitBridgeEntry.kept"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noKeptF)
	a.OpImm(Sub, RDX, 1, true)
	a.Load(RSI, RDI, scr(sNF))
	a.Store(RSI, offFArgs+8, RDX)
	a.Store(RSI, offFArgs+16, RDX)
	a.Load(R8, RDI, ncRT)
	a.Load(RCX, R8, offRtArgStack+8)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, R8, offRtArgStack)
	a.Lea(RAX, RSI, offFArgs)
	g.ptrTo()
	// Its parameters' count, its callee's code's.
	a.Load(RDX, RDI, scr(sWin))
	a.Load(RDX, RDX, 8)
	a.Load(RDX, RDX, sizeObj+offExtData+8)
	a.Load(RDX, RDX, off("funcData.closure"))
	a.Load(RDX, RDX, offClCode)
	a.AddMem(RDX, RDI, ncCCBase)
	a.Load(RDX, RDX, offCCReg)
	a.LoadS32(RDX, RDX, offRCParams)
	a.Load(RSI, RDI, scr(sNF))
	a.Store(RSI, offFLocals+8, RDX)
	a.Store(RSI, offFLocals+16, RDX)
	a.Load(RCX, RDI, scr(sWin))
	a.Lea(RCX, RCX, 32)
	a.Lea(RAX, RSI, offFLocals)
	g.ptrTo()
	a.Bind(noKeptF)
	// A construction's: its kind, and its new.target the callee; any other
	// frame's new.target undefined.
	notCtorF, ctorDoneF := a.NewLabel(), a.NewLabel()
	a.Load(R8, RDI, ncRT)
	g.bridgeTop(RDX, RCX, R8)
	a.CmpMemImm8(RDX, off("jitBridgeEntry.ctor"), 0)
	a.Jcc(CondE, notCtorF)
	a.Load(RSI, RDI, scr(sNF))
	a.MovImm(RCX, uint64(regFrameConstruct))
	a.Store8(RSI, offFRegKind, RCX)
	a.Load(R8, RDI, ncObjBits)
	a.Store(RSI, offFNewTgt, R8)
	a.Load(RDX, RDI, scr(sWin))
	a.Load(RCX, RDX, 8)
	a.Lea(RAX, RSI, offFNewTgt+8)
	g.ptrTo()
	a.Jmp(ctorDoneF)
	a.Bind(notCtorF)
	a.Load(RSI, RDI, scr(sNF))
	a.Load(R8, RDI, ncUndef)
	a.Store(RSI, offFNewTgt, R8)
	a.Op(Xor, RCX, RCX, true)
	a.Lea(RAX, RSI, offFNewTgt+8)
	g.ptrTo()
	a.Bind(ctorDoneF)
	g.farBarrier = false
	// R10 the native context again, RDI the level's context, RSI the frame,
	// R8 the runtime; the frame counted made.
	a.MovRR(R10, RDI)
	a.Load(RDI, R10, scr(sI))
	a.Load(RSI, R10, scr(sNF))
	a.Load(R8, R10, ncRT)
	a.IncMem(R10, ncFramed)

	a.Bind(afterKind)
	// The depths.
	notHigh := a.NewLabel()
	a.IncMem(R8, offRtFrameDepth)
	a.Load(RCX, R8, offRtFrameDepth)
	a.CmpMem(RCX, R8, offRtFrameHigh, true)
	a.Jcc(CondLE, notHigh)
	a.Store(R8, offRtFrameHigh, RCX)
	a.Bind(notHigh)
	a.IncMem(R10, ncDepth)
	a.StoreImm(R10, ncTopOK, 0)
	// The top frame's state: its window, closure, caches, code, Go frame.
	a.Store(R10, ncNF, RSI)
	a.Load(RCX, RDI, abi.OffBase)
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, R8, offRtStack)
	a.Store(R10, ncRegs, RCX)
	g.levelFrameState()
	g.bridgeTop(RCX, RAX, R8)
	a.StoreImm(RCX, off("jitBridgeEntry.framed"), 1)
	a.StoreImm(RDI, abi.OffGiven, 0)
	done := a.NewLabel()
	a.Jmp(done)
	// A frame of theirs already (have): its state made where a call of the
	// level made it, of the function whose code the level ran then. A call
	// in tail position deep in the stack may have given the frame to
	// another function's code natively since (bridgeIn's TailFrame), its
	// window's callee then, which the context's Given says: the state made
	// again of that one, so that the handlers' call, and the frames Go
	// makes of it, find the code the level runs, as a take makes it (vm's
	// jitBridgeFrame). The closure's address in the state does not say
	// whether the frame was given, and is not asked. A construction's level
	// and one that keeps its arguments (the entry's ctor and kept) give no
	// frame up: a native callee of theirs set Given.
	a.Bind(have)
	a.CmpMemImm8(RDI, abi.OffGiven, 0)
	a.Jcc(CondE, done)
	a.CmpMemImm8(RCX, off("jitBridgeEntry.kept"), 0)
	a.Jcc(CondNE, done)
	a.CmpMemImm8(RCX, off("jitBridgeEntry.ctor"), 0)
	a.Jcc(CondNE, done)
	a.Load(R8, R10, ncRT)
	a.Load(RCX, RDI, abi.OffBase)
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, R8, offRtStack)
	a.Load(RAX, RCX, 8)
	a.Load(RAX, RAX, sizeObj+offExtData+8)
	a.Load(RAX, RAX, off("funcData.closure"))
	g.pastRecord(RAX, failEarly)
	a.StoreImm(R10, ncTopOK, 0)
	g.levelFrameState()
	a.StoreImm(RDI, abi.OffGiven, 0)
	a.Bind(done)
}

// pastRecord goes to yes where the code of the closure cl, of native
// context R10, reads of its frame what a call's record does not hold: the
// arguments it keeps or new.target (regCode's args, newTarget). It uses cl.
func (g *nativeGen) pastRecord(cl Reg, yes Label) {
	a := g.a
	a.Load(cl, cl, offClCode)
	a.AddMem(cl, R10, ncCCBase)
	a.Load(cl, cl, offCCReg)
	a.TestMem8(cl, offRCArgs, 0xFF)
	a.Jcc(CondNE, yes)
	a.TestMem8(cl, offRCNewTarget, 0xFF)
	a.Jcc(CondNE, yes)
}

// levelFrameState makes the state of the top frame of native context R10,
// a level the handlers' bridge entered whose window RCX is, of its
// window's callee (register 0), the function whose code it runs -- a call
// in tail position that gave the frame up natively wrote the one it gave
// it to there with the frame (mir's windowTailJump): its closure, its
// closure's caches and constants, its register code. It uses RAX and RCX.
func (g *nativeGen) levelFrameState() {
	a := g.a
	a.Load(RCX, RCX, 8)
	a.Load(RCX, RCX, sizeObj+offExtData+8)
	a.Load(RCX, RCX, off("funcData.closure"))
	a.Store(R10, ncCl, RCX)
	a.Load(RCX, RCX, offClCode)
	a.AddMem(RCX, R10, ncCCBase)
	a.Store(R10, ncCC, RCX)
	a.Load(RAX, RCX, offCCIC)
	a.Store(R10, ncIC, RAX)
	a.Load(RAX, RCX, offCCReg)
	a.Store(R10, ncRC, RAX)
	a.Load(RAX, RAX, offRCCode)
	a.Store(R10, ncCodeBase, RAX)
	a.StoreImm(R10, ncFV, 0)
}

// bridgeTop leaves in dst the address of the bridge stack's top entry
// (vm's jitState bridges, jitBridgeEntry), rt the runtime, using tmp: the
// entry of the level the bridge entered last, which the level that calls
// by the handlers is (jitLevel's bridged levels: no native callee of one
// calls so).
func (g *nativeGen) bridgeTop(dst, tmp, rt Reg) {
	a := g.a
	a.Load(dst, rt, rtRel(off("Runtime.jit")))
	a.Load(tmp, dst, off("jitState.bridges")+8)
	a.ShiftImm(Shl, tmp, 6, true)
	a.Load(dst, dst, off("jitState.bridges"))
	a.Op(Add, dst, tmp, true)
	a.Lea(dst, dst, -size("jitBridgeEntry"))
}

// jitLevelGens is jitLevel's check that no level of the run whose context
// is RDI, from the native callee's level on top down to the run's own,
// may be a generator's resumption (vm's jitRegGensIn), failEarly where one
// may: where a link has had a generator entry (jitState's regGens, R9 the
// jitState), each level's closure, its frame's core's (abi.CoreAt), a
// generator function's. The levels are found by their frame records: the
// top's frame ends at the stack's top (levelEndAt) and its window is the
// context's Locals; each level's caller's frame ends at the level's
// window, below which its record names the caller's window -- down to the
// run's own, the context's Base's. A window below it is a breach of the
// records: failEarly, Go's call. It uses RCX, RSI, R8 and R11, R10 the
// native context.
func (g *nativeGen) jitLevelGens(failEarly Label) {
	a := g.a
	walk, skip, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadU8(R11, R9, off("jitState.regGens"))
	a.Op(Test, R11, R11, false)
	a.Jcc(CondE, done)
	a.Load(R8, R10, ncRT)
	g.levelEndAt(RSI, R11, R8)
	a.Load(RCX, RDI, abi.OffLocals)
	a.Load(R8, RDI, abi.OffBase)
	a.ShiftImm(Shl, R8, 4, true)
	a.AddMem(R8, RDI, abi.OffStackBase)
	a.Bind(walk)
	a.Op(Cmp, RCX, R8, true)
	a.Jcc(CondE, done)
	a.Jcc(CondB, failEarly)
	a.Load(R11, RSI, coreRef)
	a.Op(Test, R11, R11, true)
	a.Jcc(CondE, skip)
	a.Load(R11, R11, off("closure.fn"))
	a.LoadU8(R11, R11, off("Function.Generator"))
	a.Op(Test, R11, R11, false)
	a.Jcc(CondNE, failEarly)
	a.Bind(skip)
	// The caller's: its frame's end this level's window, its window the
	// record's (the second slot's pointer word).
	a.MovRR(RSI, RCX)
	a.Load(RCX, RCX, -8)
	a.Jmp(walk)
	a.Bind(done)
}

// coreNum and coreRef are the displacements of a level's core's words --
// its depth and its closure (abi.LevelDepth, LevelClosure) -- from its
// frame's end: the slot below its frame records' two (abi.CoreDisp).
const (
	coreNum = -3 * 16
	coreRef = -3*16 + 8
)

// levelEndAt leaves in r the address of the frame's end of the level of
// context RDI, which runs on top, of runtime rt: the stack's top, or, where
// the level's call came by JITIn from the routine that saved its registers
// past its frame's end (its In's InSnap; mir's savingCall), the end the
// snapshot's link word names, the slot below the top -- the one reader that
// may meet a snapshot under a window, as V8's frames chain by their saved
// frame pointers. It uses t.
func (g *nativeGen) levelEndAt(r, t, rt Reg) {
	a := g.a
	have := a.NewLabel()
	a.Load(r, rt, offRtStackTop)
	a.Load(t, RDI, abi.OffIn)
	a.CmpMemImm8(t, abi.OffInSnap, 0)
	a.Jcc(CondE, have)
	a.ShiftImm(Shl, r, 4, true)
	a.AddMem(r, rt, offRtStack)
	a.Load(r, r, -16)
	a.Bind(have)
	a.ShiftImm(Shl, r, 4, true)
	a.AddMem(r, rt, offRtStack)
}

// jitUnlevel puts back what jitLevel took, RDI the level's context: its
// native context's level the one before, and the frames Go has made what
// they were (InFramed). It uses R8 and R10.
func (g *nativeGen) jitUnlevel() {
	a := g.a
	a.Load(R8, RDI, abi.OffIn)
	a.Load(R10, R8, abi.OffInNC)
	a.Load(R8, R8, abi.OffInPrevNL)
	a.Store(R10, off("nativeCtx.jitL"), R8)
	g.jitUnframed(RDI)
}

// jitUnframed puts back the native context R10's count of the frames Go
// has made where jitLevel counted the level's frame made (its context
// ctx's In words' InFramed): one fewer than its depth, the level's. It
// uses R8.
func (g *nativeGen) jitUnframed(ctx Reg) {
	a := g.a
	skip := a.NewLabel()
	a.Load(R8, ctx, abi.OffIn)
	a.CmpMemImm8(R8, abi.OffInFramed, 0)
	a.Jcc(CondE, skip)
	a.Load(R8, R10, ncDepth)
	a.Lea(R8, R8, -1)
	a.Store(R10, ncFramed, R8)
	a.Bind(skip)
}

// jitRelevel takes the native context again for the level whose context
// RDI is, once a call jitLevel took it for has come back (jitBack gives it
// back): its level this, the one before kept. R10 the native context; it
// uses R8 and RCX.
func (g *nativeGen) jitRelevel() {
	a := g.a
	skip := a.NewLabel()
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(R10, RCX, abi.OffInNC)
	a.Load(R8, R10, off("nativeCtx.jitL"))
	a.Store(RCX, abi.OffInPrevNL, R8)
	a.Store(R10, off("nativeCtx.jitL"), RDI)
	// The level's frame counted made again where jitLevel counted it so.
	a.CmpMemImm8(RCX, abi.OffInFramed, 0)
	a.Jcc(CondE, skip)
	a.Load(R8, R10, ncDepth)
	a.Store(R10, ncFramed, R8)
	a.Bind(skip)
}

// jitFail is jitIn's way to the call of Go it does not make, RDI the
// level's context: the call's routine (abi.GoStubCall's; the jitState's
// inGoFast), RCX and RAX the call's description and where it goes on, for
// a call that came by jitInFast (its InLive), else the call of Go (jit's
// CallGo), the jitState's words.
func (g *nativeGen) jitFail() {
	a := g.a
	live := a.NewLabel()
	a.Load(R9, RDI, abi.OffIn)
	a.CmpMemImm8(R9, abi.OffInLive, 0)
	a.Load(R9, RDI, abi.OffRegion)
	a.Jcc(CondNE, live)
	a.JmpMem(R9, off("jitState.inFail"))
	a.Bind(live)
	a.Load(RCX, RDI, abi.OffGoState)
	a.Load(RAX, RDI, abi.OffGoResume)
	a.JmpMem(R9, off("jitState.inGoFast"))
}

// jitIn is where a level of the optimizing tier's code makes a call of Go
// (mir's savingCall) while its context names the runs' word for calls by
// the handlers (Region): RDI the level's context, its registers saved, its
// call's description in GoState, its operands in GoArgs, and GoResume
// where the call goes on. Where the level may call by the handlers
// (jitLevel) and the call is a call of a function, a plain one or a
// method's, of strict register code of this realm the JIT does not take,
// whose frame a call handler makes as it is (regCode's jitIn), with room
// for the callee's: the callee's window made at the stack's top past its
// frame record's two registers, from the operands, each pointer word
// through the barrier while the collector marks; the callee's frame made
// past the loop's top frame as a call handler makes it (enter, as jitIn's
// copy), its record returning to jitBack, the level marked (ExitNative),
// and the callee run by the handlers. Anything else is the call of Go it
// was (jitFail: jit's callGo), with nothing written but the native
// context's scratch, the level's context's In words and the stack past its
// top.
//
// jitInFast is its entry for a call of Go that goes to the call's routine
// (mir's goCallingLive, abi.GoStubCall): the call's description in RCX and
// where it goes on in RAX, which it puts in GoState, GoResume and GoSite,
// so that the call goes on as one from savingCall would -- jitBack's jump
// to GoResume, Go's at GoSite where it goes on elsewhere (vm's jitInEnd)
// -- and which go back to RCX and RAX for that routine where it does not
// enter the callee.
func (g *nativeGen) jitIn() {
	a := g.a
	fail, failEarly, failN, body := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(g.jitInFastL)
	a.Store(RDI, abi.OffGoState, RCX)
	a.Store(RDI, abi.OffGoResume, RAX)
	a.Store(RDI, abi.OffGoSite, RAX)
	a.Load(R11, RDI, abi.OffIn)
	a.StoreImm(R11, abi.OffInLive, 1)
	a.StoreImm(R11, abi.OffInSnap, 0)
	a.Jmp(body)
	a.Align(16)
	a.Bind(g.jitInL)
	a.Load(R11, RDI, abi.OffIn)
	a.StoreImm(R11, abi.OffInLive, 0)
	// From savingCall, which saved the level's registers past its frame's
	// end, its link word under the top (levelEndAt).
	a.StoreImm(R11, abi.OffInSnap, 1)
	a.Bind(body)
	// The call and its callee are checked before the level is weighed
	// (jitLevel): most calls of Go jitIn does not make are of a built-in,
	// which had cost the level's taking and its putting back, about 3 ns a
	// call. Their checks write the scratch of the native context jitLevel
	// takes alone, which jitInNC finds as it does.
	g.jitInFailL = failEarly
	g.jitInNC(failEarly)
	// The call's description: a call of a function, plain or a method's,
	// of no more operands than the context holds.
	a.Load(R8, RDI, abi.OffGoState)
	// A call whose code wrote GoOp itself has none (jit's ExpandGoCall).
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, failEarly)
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
	a.Jcc(CondNE, failEarly)
	a.MovRR(RAX, R9)
	a.ShiftImm(Shr, RAX, uint8(abi.GoOpKindShift), true)
	a.MovZX8(RAX, RAX)
	a.OpImm(Cmp, RAX, abi.GoCallMethod, false)
	a.Jcc(CondA, failEarly)
	a.Store(R10, scr(sKind), RAX)
	a.MovRR(RDX, R9)
	a.ShiftImm(Shr, RDX, uint8(abi.GoOpArgcShift), true)
	a.MovZX8(RDX, RDX)
	a.Store(R10, scr(sArgc), RDX)
	a.Lea(RCX, RDX, 2)
	a.OpImm(Cmp, RCX, abi.MaxGoArgs, true)
	a.Jcc(CondA, failEarly)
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
	a.Jcc(CondNE, failEarly)
	a.Load(RSI, RCX, 8)
	a.LoadU16(RDX, RSI, offObjFlags)
	a.OpImm(And, RDX, int32(objHasData), false)
	a.Jcc(CondE, failEarly)
	a.Load(RDX, RSI, sizeObj+offExtData)
	a.CmpMem(RDX, R10, ncFuncT, true)
	a.Jcc(CondNE, failEarly)
	a.Load(RDX, RSI, sizeObj+offExtData+8)
	a.LoadU8(R8, RDX, offFDBound)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, failEarly)
	a.CmpMemImm8(RDX, off("funcData.extra"), 0)
	a.Jcc(CondNE, failEarly)
	a.Load(RCX, RDX, offFdClosure)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, failEarly)
	a.Store(R10, scr(sV0), RCX)
	a.Load(RSI, R10, ncRT)
	a.Load(R8, RCX, offClRealm)
	a.CmpMem(R8, RSI, rtRel(off("Runtime.Realm")), true)
	a.Jcc(CondNE, failEarly)
	a.Load(R8, RCX, offClCode)
	a.AddMem(R8, R10, ncCCBase)
	a.LoadU8(RDX, R8, offCCJITEnters)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, failEarly)
	a.Load(R9, R8, offCCReg)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, failEarly)
	a.LoadU8(RDX, R9, off("regCode.jitIn"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, failEarly)
	a.CmpMemImm8(R8, ccRel(off("closureCode.regTyped")), 0)
	a.Jcc(CondNE, failEarly)
	a.LoadU8(RDX, R8, ccRel(off("closureCode.asmTried")))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, failEarly)
	// Learned by Go as its native callers' callee (closureCode's
	// jitInKnown): until then its calls are Go's, which learns them.
	a.LoadU8(RDX, R8, ccRel(off("closureCode.jitInKnown")))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, failEarly)
	// A function Go has made the call of here (GoCallState's JITInSeen):
	// any other's call Go's, which learns its target (vm's jitInLearn).
	seen := a.NewLabel()
	a.Load(RDX, RCX, off("closure.fn"))
	a.Load(R11, RDI, abi.OffGoState)
	a.Load(R11, R11, int32(unsafe.Offsetof(abi.GoCallState{}.JITInSeen)))
	a.Op(Test, R11, R11, true)
	a.Jcc(CondE, failEarly)
	n := int32(len(abi.JITInSeen{}))
	for k := range n {
		a.CmpMem(RDX, R11, 8*k, true)
		a.Jcc(CondE, seen)
	}
	// abi.JITInAny, all ones.
	a.CmpMemImm8(R11, 8*(n-1), -1)
	a.Jcc(CondNE, failEarly)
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
	a.Load(RDX, RDI, abi.OffGoArgs)
	a.CmpMem(RDX, R10, ncObjBits, true)
	a.Jcc(CondNE, failEarly)
	a.Bind(thisOK)
	g.jitLevel(failEarly)
	// The runtime, RSI, and the callee's register code, R9, again.
	a.Load(RSI, R10, ncRT)
	a.Load(R9, R10, scr(sRC))
	// Room for the callee's registers past the record's two at the
	// stack's top; a frame past the depth in the block at hand; no
	// interrupt due: what enter would leave to Go.
	a.Load(RDX, RSI, offRtStackTop)
	a.Lea(RDX, RDX, 2)
	a.Store(R10, scr(sBase), RDX)
	a.LoadS32(R8, R9, offRCNumRegs)
	a.Op(Add, R8, RDX, true)
	a.CmpMem(R8, RSI, offRtStack+8, true)
	a.Jcc(CondA, fail)
	// The depth its frame is made at: past the level's frame, and those of
	// the native levels below it, whose frames Go makes where it reads one
	// (the context's InDepth, jitLevel's), and of the inlined frames the
	// call is made from.
	a.Load(RDX, RDI, abi.OffIn)
	a.Load(RDX, RDX, abi.OffInDepth)
	a.AddMem(RDX, R10, scr(sSaved))
	a.CmpMem(RDX, RSI, offRtMaxFrames, true)
	a.Jcc(CondGE, fail)
	a.CmpMemImm8(RSI, offRtInterrupt, 1)
	a.Jcc(CondLE, fail)
	a.ShiftImm(Shr, RDX, uint8(frameBlockShift), true)
	a.CmpMem(RDX, RSI, offRtFrames+8, true)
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
	g.windowLeft()
	g.jitRestore()
	a.Load(RDI, RDI, off("nativeCtx.jitL"))
	a.Bind(fail)
	g.jitUnlevel()
	a.Bind(failEarly)
	g.jitFail()
}

// jitSetUp is jitIn's, and the native Call's (jitCall), making of the
// handlers' state for the callee, R10 the native context, its jitL the
// level's context, and the scratch's sBase the callee's window and sSaved
// its inlined frames: the runtime's frame depth the callee's frame's
// below, the depth below which Go makes frames, the next free context, the
// level whose callee jitIn runs (jitState's jitInL, which names its In
// words, InPrevL the next's), the native context's level of its loop
// and its retDone (0: what leaves for Go from the callee's frames is the
// handlers'), Go's quiet of regexp results' reuse, and the stack's top --
// each as it found it kept in the level's context (its In words), which
// jitBack, a refusal and Go's end of the call (vm's jitInEnd) put back
// (jitRestore); RBX the level's call, from its description (GoState), in
// the top frame's code -- the loop's top frame's state the native
// context's, the level's or its run's, which the callee's record keeps;
// RDI the native context, R9 the runtime, and the pinned registers the
// handlers', the barrier's flag read again.
func (g *nativeGen) jitSetUp() {
	a := g.a
	a.MovRR(RDI, R10)
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	// The level's In words, RSI, which keep the level's words code
	// beneath the call may write (abi.InWords' InLevel) until jitRestore
	// writes them back; each an integer or an address no collector needs
	// from them, stored as it is.
	a.Load(RSI, RDX, abi.OffIn)
	for i, at := range abi.InLevelWords {
		a.Load(RAX, RDX, at)
		a.Store(RSI, abi.OffInLevel+int32(8*i), RAX)
	}
	// The runtime's frame depth the level's frame's, past the native
	// levels' and the inlined frames the call is made from; integers,
	// stored as they are.
	a.Load(R9, RDI, ncRT)
	a.Load(RAX, R9, offRtFrameDepth)
	a.Store(RSI, abi.OffInDepth0, RAX)
	a.Load(RAX, RSI, abi.OffInDepth)
	a.AddMem(RAX, RDI, scr(sSaved))
	a.Store(R9, offRtFrameDepth, RAX)
	// A native callee's level -- its frame past the run's -- has no frames
	// of Go's below the callee's, its own nor its levels', nor has a call
	// made from inlined callees theirs: the depth below which Go makes them
	// when it reads one (Runtime's jitLazyTop, frameAt) raised past the
	// callee's frame's, as it was kept.
	// So has a level the bridge entered whose Go frame Go has not made
	// (InFramed).
	lazyOK, lazy := a.NewLabel(), a.NewLabel()
	a.Load(RCX, R9, rtRel(off("Runtime.jitLazyTop")))
	a.Store(RSI, abi.OffInLazy0, RCX)
	a.CmpMem(RAX, RSI, abi.OffInDepth0, true)
	a.Jcc(CondNE, lazy)
	a.CmpMemImm8(RSI, abi.OffInFramed, 0)
	a.Jcc(CondE, lazyOK)
	a.Bind(lazy)
	a.Op(Cmp, RAX, RCX, true)
	a.Jcc(CondLE, lazyOK)
	a.Store(R9, rtRel(off("Runtime.jitLazyTop")), RAX)
	a.Bind(lazyOK)
	// Regexp results not reused while the level's code is suspended, which
	// may hold one in a register (Runtime's reuseQuiet).
	a.LoadS32(RAX, R9, rtRel(off("Runtime.reuseQuiet")))
	a.Lea(RAX, RAX, 1)
	a.Store32(R9, rtRel(off("Runtime.reuseQuiet")), RAX)
	a.Load(R8, R9, rtRel(off("Runtime.jit")))
	a.Load(RAX, R8, off("jitState.ctxTop"))
	a.Store(RSI, abi.OffInTop0, RAX)
	// The next free context past the run's, and past the views Go may
	// make of a native callee's level's run's levels while the call is
	// under way (vm's jitLevelViews, from jitInMakeFrames): no more of
	// them than frames from the run's to the level's (InDepth past
	// InDepth0).
	a.Load(RAX, RSI, abi.OffInRunAt)
	a.AddMem(RAX, RSI, abi.OffInDepth)
	a.OpMem(Sub, RAX, RSI, abi.OffInDepth0, true)
	a.Store(R8, off("jitState.ctxTop"), RAX)
	a.Load(RAX, R8, off("jitState.jitInL"))
	a.Store(RSI, abi.OffInPrevL, RAX)
	a.Store(R8, off("jitState.jitInL"), RSI)
	a.Load(RAX, R8, off("jitState.ssaSharedGen"))
	a.Store(RSI, abi.OffInShared, RAX)
	a.Load(RAX, RDI, off("nativeCtx.jitCtx"))
	a.Store(RSI, abi.OffInJitCtx, RAX)
	a.StoreImm(RDI, ncRetDone, 0)
	// The stack's top the level's at the call, which the callee's
	// return gives back (jitBack).
	a.Load(RAX, RDI, scr(sBase))
	a.Lea(RAX, RAX, -2)
	a.Store(RSI, abi.OffInBaseTop, RAX)
	// The handlers' state: the loop's top frame's, the native context's;
	// RBX the level's call.
	a.Load(R12, RDI, ncRegs)
	a.Load(R15, RDI, ncIC)
	a.Load(RAX, RDI, ncCodeBase)
	a.Load(RCX, RDX, abi.OffGoState)
	a.LoadU32(RBX, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.PC)))
	a.ShiftImm(Shl, RBX, 3, true)
	a.Op(Add, RBX, RAX, true)
	a.Store(RDI, ncIP, RBX)
	a.Load(R11, R9, offRtBackEdges)
	a.Store(RDI, ncBudget, R11)
	a.Load(R13, RDI, ncTable)
	g.tagRefresh()
}

// jitRestore puts back what jitSetUp raised and kept, RDI the native
// context, its jitL the level's context: the level's words its In words
// kept (InLevel), the runtime's frame depth, the depth below which Go
// makes frames, the next free context, the chain of levels whose callees
// jitIn runs, Go's quiet of regexp results' reuse, and the
// native context's level of its loop and retDone (3: the level's code
// runs). It uses R8, RCX and RDX.
func (g *nativeGen) jitRestore() {
	a := g.a
	a.Load(R8, RDI, off("nativeCtx.jitL"))
	a.Load(RDX, R8, abi.OffIn)
	for i, at := range abi.InLevelWords {
		a.Load(RCX, RDX, abi.OffInLevel+int32(8*i))
		a.Store(R8, at, RCX)
	}
	a.Load(R8, RDI, ncRT)
	a.Load(RCX, RDX, abi.OffInDepth0)
	a.Store(R8, offRtFrameDepth, RCX)
	a.Load(RCX, RDX, abi.OffInLazy0)
	a.Store(R8, rtRel(off("Runtime.jitLazyTop")), RCX)
	a.LoadS32(RCX, R8, rtRel(off("Runtime.reuseQuiet")))
	a.Lea(RCX, RCX, -1)
	a.Store32(R8, rtRel(off("Runtime.reuseQuiet")), RCX)
	a.Load(R8, R8, rtRel(off("Runtime.jit")))
	a.Load(RCX, RDX, abi.OffInTop0)
	a.Store(R8, off("jitState.ctxTop"), RCX)
	a.Load(RCX, RDX, abi.OffInPrevL)
	a.Store(R8, off("jitState.jitInL"), RCX)
	a.Load(RCX, RDX, abi.OffInJitCtx)
	a.Store(RDI, off("nativeCtx.jitCtx"), RCX)
	a.StoreImm(RDI, ncRetDone, 3)
}

// windowLeft raises the stack's high water past the frame of the callee
// whose window the scratch's sBase is, sRC its register code, for a call
// left after its operands were written there and before its frame was made:
// as far as enter would have, since a turn's end clears no slot past the
// high water. RDI the native context; it uses RAX and R8.
func (g *nativeGen) windowLeft() {
	a := g.a
	kept := a.NewLabel()
	a.Load(R8, RDI, scr(sRC))
	a.LoadS32(RAX, R8, offRCNumRegs)
	a.AddMem(RAX, RDI, scr(sBase))
	a.Load(R8, RDI, ncRT)
	a.CmpMem(RAX, R8, offRtStackHigh, true)
	a.Jcc(CondLE, kept)
	a.Store(R8, offRtStackHigh, RAX)
	a.Bind(kept)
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
	a.Load(RAX, RAX, abi.OffIn)
	a.StoreImm(RAX, abi.OffInLevel+8*abi.InLevelExitKind, int32(abi.ExitNative))
	a.Load(RAX, RDI, ncRT)
	a.Load(RAX, RAX, rtRel(off("Runtime.jit")))
	if g.callCount != 0 {
		a.IncMem(RAX, g.callCount)
	} else {
		a.IncMem(RAX, off("jitState.jitIns"))
	}
}

// jitBack is where the callee of a level jitIn entered returns, its frame
// popped (retPop), the value in the scratch: the budget the runtime's
// again, the stack's top the level's, what jitSetUp raised put back
// (jitRestore) and the native context's level the one before, the value
// the call's result (the level's keep cell its description names), the
// description taken as Go's call takes it (GoLast, GoState cleared), the
// level's mark cleared, and on in the level's code where the call of Go
// goes on (GoResume), its context in RDI.
func (g *nativeGen) jitBack() {
	a := g.a
	a.Align(16)
	a.Bind(g.jitBackL)
	// The value, in RAX and RCX, kept in the scratch (contIn); the loop's
	// top frame the record's caller again -- the level's, or its run's --
	// as a return's continuation makes it (callerState), R8 the window of
	// the frame that ended.
	var after Label
	g.contIn(&after)
	g.callerState(1)
	a.Bind(after)
	a.Load(R9, RDI, ncRT)
	a.Store(R9, offRtBackEdges, R11)
	a.Store(RDI, ncBudget, R11)
	// The stack's top the level's again, which a return leaves where the
	// callee's frames raised it.
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(RCX, RDX, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInBaseTop)
	a.Store(R9, offRtStackTop, RCX)
	g.jitRestore()
	// Its Go frame the one at the frame depth jitIn found, past which the
	// callee's and any inlined or native callees' frames were.
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(RSI, RDX, abi.OffIn)
	a.Load(RSI, RSI, abi.OffInDepth0)
	a.Lea(RSI, RSI, -1)
	a.Load(R9, RDI, ncRT)
	g.goFrame(RSI)
	a.Store(RDI, ncNF, RSI)
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(R8, RDX, abi.OffGoState)
	a.Load(R8, R8, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	a.ShiftImm(Shl, R8, 4, true)
	// The call's keep cell: the frame's slot Keep past the operands' first
	// (abi.Context.KeepAt).
	a.MovRR(RAX, R8)
	a.AddMem(RAX, RDX, abi.OffStack)
	a.Load(RCX, RDI, scr(sV0))
	a.Store(RAX, 0, RCX)
	a.Lea(RAX, RAX, 8)
	a.Load(RCX, RDI, scr(sV1))
	g.ptrTo()
	a.Load(RDX, RDI, off("nativeCtx.jitL"))
	a.Load(RCX, RDX, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInPrevNL)
	a.Store(RDI, off("nativeCtx.jitL"), RCX)
	a.MovRR(R10, RDI)
	g.jitUnframed(RDX)
	a.Load(RCX, RDX, abi.OffGoState)
	a.Store(RDX, abi.OffGoLast, RCX)
	a.StoreImm(RDX, abi.OffGoState, 0)
	a.StoreImm(RDX, abi.OffGoStatus, 0)
	a.StoreImm(RDX, abi.OffExitKind, 0)
	a.MovRR(RDI, RDX)
	a.JmpMem(RDI, abi.OffGoResume)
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
// (bridgeCheck, bridgeIn, and jitIn and jitBack, the other
// way), and gives b their offsets once the block is made; late lays what
// it lays after the block's routines (jitInline, jitCompare, levelBack,
// and linkIn, linkTail and linkBack, the native call's way to the
// handlers).
func bridgeAMD64(a *Asm, v *variant) (late func(), set func(b *block)) {
	g := &nativeGen{a: a, v: v}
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

// levelBack is the continuation of the frame record of a level Go unwound
// as a frame of the native loop (vm's jitUnwindBegin), where the frame's
// return comes (retPop), its value in the scratch: Go's to go on with
// (vm's jitLevelReturned), by the loop's exit of a level (retDone 3), the
// jitState's levelRet saying whose, the budget the context's. It is laid
// after the block's routines, so that no routine before it moves.
func (g *nativeGen) levelBack() {
	a := g.a
	a.Align(16)
	a.Bind(g.levelBackL)
	g.contIn(nil)
	a.Store(RDI, ncBudget, R11)
	a.Load(R9, RDI, ncRT)
	a.Load(R9, R9, rtRel(off("Runtime.jit")))
	a.StoreImm(R9, off("jitState.levelRet"), 1)
	a.StoreImm(RDI, ncRetDone, 3)
	a.Ret()
}

// jitIn reads the operands of a call of Go as 16-byte words (abi.GoArg)
// on the 64-bit hosts the generator runs on; on a 32-bit one, where the
// package still builds, the check is 0 ^ 0.
const host64 = unsafe.Sizeof(uintptr(0)) / 8

var _ [0]struct{} = [unsafe.Sizeof(abi.GoArg{})*host64 ^ 16*host64]struct{}{}

// tagRefresh puts the barrier's flag, read again, in the low byte of the
// tag word, R10 and the context's tagBase, RDI the context: the whole
// word, tagHi with the flag, in one store, so that the handlers' 8-byte
// loads of it are forwarded from that store. A byte store into the word,
// loaded whole after it, is not forwarded: the load waits until the store,
// and every store before it, has reached the cache.
func (g *nativeGen) tagRefresh() {
	a := g.a
	a.Load(R10, RDI, ncWB)
	a.LoadU8(R10, R10, 0)
	a.OpMem(Or, R10, RDI, ncTagHi, true)
	a.Store(RDI, ncTagBase, R10)
}
