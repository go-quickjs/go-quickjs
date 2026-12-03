package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// bridgeCall is a call handler's jitCall, RCX the site's cache entry,
// RSI the window, R9 the cache's kind and RAX the instruction: the
// bridge's check, the context's (bridge), which comes back to back with
// EDX 1 where the callee's code may be entered by the bridge -- on to the
// frame's making, enter's copy for the bridge (out of line), which goes
// on in the bridge's entry of the code (the context's bridgeIn) -- and 0
// where not, on to Go's call (light), what follows.
func (g *nativeGen) bridgeCall() {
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
		g.enter(enterCall, copyAt)
		g.entFast = saved
		g.bridging = false
	})
}

// bridgeCheck is the feedback variant's bridge (bridgeCall): where the
// callee's code may be entered by the bridge -- nothing of Go's per-call
// policy applying (vm's jitRegEnter) -- back at R8 with EDX 1, RCX, RSI,
// R9 and RAX as they came and no arguments kept (sEnt); else EDX 0. It
// writes nothing but the scratch: sE, sWin and sKind, which enter writes
// first too, and sTop, where back is kept, which enter writes later.
func (g *nativeGen) bridgeCheck() {
	a := g.a
	fail := a.NewLabel()
	a.Align(16)
	a.Bind(g.bridgeCheckL)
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
	// On: the registers back, and no arguments kept (sEnt).
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.Load(R9, RDI, scr(sKind))
	a.Load(RAX, RBX, 0)
	a.StoreImm(RDI, scr(sEnt), 0)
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
	a.Op(Xor, RDX, RDX, false)
	a.JmpMem(RDI, scr(sTop))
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
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	a.Load(R10, RDI, ncWB)
	a.LoadU8(R10, R10, 0)
	a.Store8(RDI, ncTagBase, R10)
	a.Load(R10, RDI, ncTagBase)
	g.retPop()
}

// bridgeAMD64 lays the feedback variant's bridge routines in its block
// (bridgeCheck, bridgeIn, bridgeAdapter), and gives b their offsets once
// the block is made.
func bridgeAMD64(a *Asm, v *variant) func(b *block) {
	g := &nativeGen{a: a, v: v}
	g.bridgeCheckL, g.bridgeInL, g.adapter = a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.bridgeCheck()
	g.bridgeIn()
	g.bridgeAdapter()
	return func(b *block) {
		b.bridgeCheck, b.bridgeIn = a.Offset(g.bridgeCheckL), a.Offset(g.bridgeInL)
	}
}
