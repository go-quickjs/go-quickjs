package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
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
// frames leave for Go, the native loop runs them, and where Go ends the
// callee's frame it goes on with the builtin's work from where it stood
// (vm's jitInEnd, the builtin's stage).

// leafGetThis is the low half of a regCode's leafNative for `return this.k`
// (vm's regGetterLeaf), whose next is the get_prop's cache site.
const leafGetThis = int32(bytecode.RGetProp) | int32(bytecode.LeafGetThis)<<8

// jitCmpConst is one of vm's jitCmpWay, the methods an operand of a
// comparison or an operator converts by.
func jitCmpConst(name string) int32 { return int32(lay.konst(name)) }

// jitCallSpec is what a builtin's native Call (jitCall) is given: the
// level's In word holding the builtin's call's description (an
// abi.GoCallState, which jitBack takes as a call of Go's: its keep cell,
// where the answer goes), the level's context's offset of the receiver's
// Value, the level's In word that says, while the callee's frames run,
// what the builtin was doing (stageAs, 0 where the call is refused or
// done), and the jitState's count of the calls it made.
type jitCallSpec struct {
	desc, recv, stage, stageAs, count int32
	// way is the level's In word whose low bit says the function is given
	// one argument, the Value at arg past the description's LeafForm.
	way, arg int32
	// check says the level's native context was only taken (jitTake):
	// once the callee is found to need a frame (no leaf), the level is
	// checked as jitIn checks one (jitLevel), taken again with its depth,
	// failing where it may not call by the handlers; and the inlined frames
	// it is made from are counted there, by its description (inlinedFrames).
	check bool
}

// jitCall is the native Call of the function whose Value RCX addresses,
// RDI the level's context and R10 its native context, the scratch's
// sSaved the inlined frames it is made from (inlinedFrames; s.check has it
// written once a frame is needed): its this the
// level's Value at s.recv, no arguments or one (s.way), its answer in the description's
// keep cell and on at cont, RDI the level's context, as from jitBack. Its
// callee: a closure's function, not bound and with nothing only some
// functions have, of this realm, with no typed code, whose register code a
// call may enter as a frame (regCode's callIn), its typed code tried. A
// leaf the handlers answer from its code (regCode's leaf of regLeafArg or
// past) goes to leaf, R9 its register code and the flags of its kind's
// compare with regLeafArg, nothing written; one that is `return this.k` to
// getter, R9 its register code, R8 its closureCode and RDX the get_prop's
// cache site. Anything refused goes to fail, RDI the level's context, with
// nothing written that Go reads.
func (g *nativeGen) jitCall(s jitCallSpec, cont, leaf, getter, fail Label) {
	a := g.a
	failN, plain, bridged, back := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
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
	a.Load(RDX, R9, off("regCode.leafNative"))
	a.MovRR(R11, RDX)
	a.OpImm(And, R11, 0xffff, false)
	a.ShiftImm(Shr, RDX, 16, true)
	a.OpImm(Cmp, R11, leafGetThis, false)
	a.Jcc(CondE, getter)
	a.LoadU8(RDX, R9, off("regCode.callIn"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, fail)
	a.LoadU8(RDX, R8, ccRel(off("closureCode.asmTried")))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, fail)
	a.Store(R10, scr(sRC), R9)
	if s.check {
		// Made from a callee the level's code inlined, the method's frame is
		// past the inlined ones, which Go makes where it needs them, as a
		// call's from one is (jitIn's jitInline).
		own := a.NewLabel()
		a.StoreImm(R10, scr(sSaved), 0)
		a.Load(R8, RDI, abi.OffIn)
		a.Load(R8, R8, s.desc)
		a.CmpMemImm8(R8, int32(unsafe.Offsetof(abi.GoCallState{}.Inline)), 0)
		a.Jcc(CondE, own)
		g.inlinedFrames(fail)
		a.Bind(own)
		g.jitUnlevel()
		a.Load(R11, RDI, abi.OffIn)
		a.StoreImm(R11, abi.OffInSnap, 0)
		g.jitLevel(fail)
		a.Load(RSI, R10, ncRT)
		a.Load(R9, R10, scr(sRC))
	}
	// Room, a frame, no interrupt due, as jitIn's.
	a.Load(RDX, RSI, offRtStackTop)
	a.Lea(RDX, RDX, 2)
	a.Store(R10, scr(sBase), RDX)
	a.LoadS32(R8, R9, offRCNumRegs)
	a.Op(Add, R8, RDX, true)
	a.CmpMem(R8, RSI, offRtStack+8, true)
	a.Jcc(CondA, fail)
	a.Load(RDX, RDI, abi.OffIn)
	a.Load(RDX, RDX, abi.OffInDepth)
	a.AddMem(RDX, R10, scr(sSaved))
	a.CmpMem(RDX, RSI, offRtMaxFrames, true)
	a.Jcc(CondGE, fail)
	a.CmpMemImm8(RSI, offRtInterrupt, 1)
	a.Jcc(CondLE, fail)
	a.OpMem(Sub, RDX, RSI, offRtFrameBase, true)
	a.CmpMem(RDX, RSI, offRtCur+8, true)
	a.Jcc(CondAE, fail)
	// The call's description, which jitBack takes as a call of Go's, and
	// where it goes on: cont.
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(RCX, RCX, s.desc)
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
	// What the builtin is doing, from here to jitBack or failN, and its
	// argument, where it has a parameter for it.
	noArg := a.NewLabel()
	a.StoreImm(RDI, scr(sArgc), 0)
	a.Load(RAX, RDI, off("nativeCtx.jitL"))
	a.Load(RAX, RAX, abi.OffIn)
	a.StoreImm(RAX, s.stage, s.stageAs)
	a.TestMem8(RAX, s.way, 1)
	a.Jcc(CondE, noArg)
	a.StoreImm(RDI, scr(sArgc), 1)
	a.Load(R8, RDI, scr(sRC))
	a.LoadS32(RCX, R8, offRCParams)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, noArg)
	g.jitCopy(2, func() {
		a.Load(RCX, RDI, off("nativeCtx.jitL"))
		a.Load(RCX, RCX, abi.OffIn)
		a.Load(RCX, RCX, s.desc)
		a.Load(RCX, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)))
		a.Lea(RCX, RCX, s.arg)
	})
	a.Bind(noArg)
	// The entry the frame is made from, through the barrier.
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offECl)
	a.Load(RCX, RDI, scr(sV0))
	g.ptrTo()
	a.Lea(RAX, RDI, off("nativeCtx.jitE")+offERC)
	a.Load(RCX, RDI, scr(sRC))
	g.ptrTo()
	// The argument count where a call's instruction keeps it, RAX.
	argc := func() {
		a.Load(RAX, RDI, scr(sArgc))
		a.ShiftImm(Shl, RAX, 8, true)
	}
	inputs := func() {
		a.Lea(RCX, RDI, off("nativeCtx.jitE"))
		a.Load(RSI, RDI, scr(sWin))
		a.MovImm(R9, uint64(regCallEnter))
		argc()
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
	// A leaf's calls have no bridge (vm's jitBridgeLink): in place, the few
	// instructions it is.
	a.Load(RDX, RDI, scr(sRC))
	a.LoadU8(RDX, RDX, offRCLeaf)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, plain)
	inputs()
	a.LeaLabel(R8, back)
	a.JmpMem(RDI, off("nativeCtx.bridge"))
	a.Bind(back)
	// 1 by the bridge; 2 in place, the call counted toward the retry
	// where the check says (inPlaceCheck: nativeCtx.inPlace the count's
	// address), as the call handlers' bridge counts it; 0 Go's.
	a.OpImm(Cmp, RDX, 1, false)
	a.Jcc(CondE, bridged)
	unlinked := a.NewLabel()
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, unlinked)
	a.Load(R8, RDI, off("nativeCtx.inPlace"))
	a.StoreImm(RDI, off("nativeCtx.inPlace"), 0)
	a.OpImm(Cmp, R8, 1, true)
	a.Jcc(CondE, plain)
	a.IncMem(R8, 0)
	a.Jmp(plain)
	// Refused: of code the bridge has no link to -- its captured registers
	// closed by its frame's end in Go, its new.target read (vm's
	// jitBridgeLink) -- the function runs in place, by the handlers, where
	// Go had entered its code at each call, twice an operator, for more
	// than the interpreter spends on both. Code that is invalid, due to be
	// compiled again or for a frame's loop alone, or none yet, is Go's,
	// which compiles it.
	a.Bind(unlinked)
	cc()
	a.Load(RDX, R8, ccRel(off("closureCode.jitReg")))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, failN)
	for _, f := range []string{"jitRegEntry.code", "jitRegEntry.life"} {
		a.CmpMemImm8(RDX, off(f), 0)
		a.Jcc(CondE, failN)
	}
	for _, f := range []string{"jitRegEntry.in", "jitRegEntry.osrAt"} {
		a.CmpMemImm8(RDX, off(f), 0)
		a.Jcc(CondNE, failN)
	}
	for _, f := range []string{"jitRegEntry.invalid", "jitRegEntry.frameOnly"} {
		a.TestMem8(RDX, off(f), 0xff)
		a.Jcc(CondNE, failN)
	}
	a.Load(RDX, RDX, off("jitRegEntry.life"))
	a.TestMem8(RDX, off("jitEntry.reopt"), 0xff)
	a.Jcc(CondNE, failN)
	a.Bind(plain)
	inputs()
	g.jitting, g.entFast, g.callCount = true, true, s.count
	g.enter(enterCall, failN)
	a.Bind(bridged)
	argc()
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
	g.windowLeft()
	g.jitRestore()
	a.Load(RDI, RDI, off("nativeCtx.jitL"))
	a.Load(RAX, RDI, abi.OffIn)
	a.StoreImm(RAX, s.stage, 0)
	a.Load(RAX, RDI, abi.OffGoSite)
	a.Store(RDI, abi.OffGoResume, RAX)
	a.StoreImm(RDI, abi.OffGoState, 0)
	a.Jmp(fail)
}
