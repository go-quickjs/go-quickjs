package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// enterSuper is the enter() mode for ES6 class super() calls (RSuperCall,
// RSuperForward), wired into enter() beside enterNew/enterThrough/enterApply.
const enterSuper = enterApply + 1

// otherBlock is the Go frame at r.frameDepth past the runtime's block at
// hand (cur), R9 the context's rt: in its block where Go has made it, then
// back at slot with the frame in RCX (preserving RDX = rc, R9 = rt, RSI = win);
// a block Go has not made goes to bail. Go's next frame of its own finds the
// block as it is (seekFrameBlock).
func (g *nativeGen) otherBlock(other, slot, bail Label) {
	a := g.a
	a.Bind(other)
	a.Load(RCX, R9, offRtFrameDepth)
	a.MovRR(R8, RCX)
	a.ShiftImm(Shr, R8, uint8(frameBlockShift), true)
	a.CmpMem(R8, R9, offRtFrames+8, true)
	a.Jcc(CondAE, bail)
	g.goFrame(RCX, R9, RAX, R8)
	a.Jmp(slot)
}

// enterDispatch dispatches a callee entered at its first instruction:
// into baseline code's entry word where g.owned and the callee has baseline
// code, else through the dispatcher table.
func (g *nativeGen) enterDispatch() {
	a := g.a
	if !g.owned {
		g.dispatch()
		return
	}
	noCode := a.NewLabel()
	a.Load(RDX, RDI, ncCC)
	a.Load(RDX, RDX, ccRel(off("closureCode.jitBLEntry")))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noCode)
	a.Load(R13, RDI, off("nativeCtx.disp"))
	a.Load(R13, R13, off("nativeTable.addr"))
	a.Load(R13, R13, 8*int32(blSlotBL()))
	a.Store(RDI, ncTable, R13)
	a.JmpReg(RDX)
	a.Bind(noCode)
	a.Load(R13, RDI, off("nativeCtx.disp"))
	a.Load(R13, R13, off("nativeTable.addr"))
	a.Store(RDI, ncTable, R13)
	g.dispatch()
}

// superW is super_call and super_forward: nativeSuper called through callH
// with no exit, leaving the parent constructor's window at the stack's top
// and its entry in ctx.super, which is entered as call_w enters a callee
// (enter), its frame a super()'s (regFrameSuper), whose return superRet /
// superPost ends, binding this (regSuperBound). Anything nativeSuper leaves
// to Go, and a parent whose calls go to the JIT: rhSuperCall's, by an exit
// before anything is written but the stack past the frame's top.
func (g *nativeGen) superW() {
	a := g.a
	after := a.NewLabel()
	g.light(off("nativeCtx.superFn"), after)
	a.Bind(after)
	g.reload(false)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, g.exit)
	a.Load(RAX, RBX, 0)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.MovImm(R9, uint64(regCallEnter))
	g.enter(enterSuper, g.exit)
}

// endThisRef lets go of the top frame's this binding, a derived class's
// constructor's, where it has one, as regEndThisRef does: the runtime's
// cell's value where it is the runtime's cell (cellThis), and the frame's
// binding. RAX is the instruction after it.
func (g *nativeGen) endThisRef() {
	a := g.a
	none, noCell := a.NewLabel(), a.NewLabel()
	a.Load(RSI, RDI, ncNF)
	a.Load(R8, RSI, offFThisRef)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, none)
	a.Load(R9, RDI, ncRC)
	a.TestMem8(R9, off("regCode.cellThis"), 0xFF)
	a.Jcc(CondE, noCell)
	a.Load(R9, RDI, ncUndef)
	a.Store(R8, off("thisBinding.value"), R9)
	a.Bind(noCell)
	a.Lea(RAX, RSI, offFThisRef)
	a.Op(Xor, RCX, RCX, true)
	g.ptrStore()
	a.Load(RAX, RBX, 0)
	a.Bind(none)
}

// retPop is ret's end of a frame the code entered, its 8-byte return Value
// in R9: an entered frame's arguments given back to the argument stack
// (without clearing nf.args.ptr, avoiding Go's write barrier on every return),
// the frame closed, the depth one less, and on at the continuation its frame
// record holds, RAX the return Value, R8 the window that ended, RSI the
// caller's window, and R9 0 (not a JIT level).
func (g *nativeGen) retPop() {
	a := g.a
	a.Load(RSI, RDI, ncNF)
	a.Load(R8, RDI, ncRT)
	notEnt := a.NewLabel()
	a.LoadU8(RCX, RSI, offFRegKind)
	a.OpImm(Cmp, RCX, regFrameEnter, false)
	a.Jcc(CondNE, notEnt)
	a.Load(RCX, RSI, offFArgs+8)
	a.Load(RDX, R8, offRtArgStack+8)
	a.Op(Sub, RDX, RCX, true)
	a.Store(R8, offRtArgStack+8, RDX)
	// Clear nf.args.len/cap so a reused regFrameCall slot passes tailTo's
	// offFArgs+8 check; nf.args.ptr stays untouched (no Go pointer write
	// barrier), and nativeMakeCall clears f.args when materializing Go frames.
	a.Op(Xor, RCX, RCX, false)
	a.Store(RSI, offFArgs+8, RCX)
	a.Store(RSI, offFArgs+16, RCX)
	a.Bind(notEnt)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(RSI, offFRegKind, RCX)
	a.DecMem(R8, offRtFrameDepth)

	// Ended window R8 = regs + rc.locals*8 (nativeRecord at R8-32..R8-8).
	a.Load(RDX, RDI, ncRC)
	a.LoadS32(RCX, RDX, offRCLocals)
	a.LeaIdx(R8, R12, RCX, 8, 0)

	// Decrement depth; clamp framed = min(framed, depth); topOK = 0.
	a.Load(RCX, RDI, ncDepth)
	a.OpImm(Sub, RCX, 1, true)
	a.Store(RDI, ncDepth, RCX)
	a.CmpMem(RCX, RDI, ncFramed, true)
	frOK := a.NewLabel()
	a.Jcc(CondGE, frOK)
	a.Store(RDI, ncFramed, RCX)
	a.Bind(frOK)
	a.StoreImm(RDI, ncTopOK, 0)

	a.MovRR(RAX, R9)
	a.Load(RSI, R8, recBase)
	a.Op(Xor, R9, R9, false)
	a.JmpMem(R8, recRet)
}

// superRet is ret's of a super()'s frame (regFrameSuper), RSI its frame
// record: the parent's construction ended as a construction's -- its
// upvalues closed, its this binding let go of where it is a derived
// class's -- and the caller's this bound as superBind binds it (superPost),
// to what the parent returned where that is an object other than the this
// it was given. A caller whose this binding is bound already throws: Go's,
// by an exit before anything is written.
func (g *nativeGen) superRet(undef bool) {
	a := g.a
	noCap, have, base := a.NewLabel(), a.NewLabel(), a.NewLabel()
	// The caller's Go frame: the base frame's, or the one below the top's.
	a.CmpMemImm8(RDI, ncDepth, 1)
	a.Jcc(CondE, base)
	a.Load(R9, RDI, ncRT)
	a.Load(R8, R9, offRtFrameDepth)
	a.OpImm(Sub, R8, 2, true)
	g.goFrame(R8, R9, RAX, RCX)
	a.Jmp(have)
	a.Bind(base)
	a.Load(R8, RDI, ncSt)
	a.Load(R8, R8, offStF)
	a.Bind(have)
	a.Load(R8, R8, offFThisRef)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	a.LoadU8(R9, R8, off("thisBinding.init"))
	a.Op(Test, R9, R9, false)
	a.Jcc(CondNE, g.exit)
	a.Load(RSI, RDI, ncNF)
	a.CmpMemImm8(RSI, offFOpenUp+8, 0)
	a.Jcc(CondE, noCap)
	a.StoreImm(RDI, scr(sV0), 0)
	a.StoreImm(RDI, scr(sV1), -1)
	g.closeUps()
	a.Load(RAX, RBX, 0)
	a.Bind(noCap)
	g.endThisRef()
	if undef {
		a.Load(R9, RDI, ncUndef)
	} else {
		a.Load(RAX, RBX, 0)
		g.decA(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
	}
	a.Load(RSI, RDI, ncNF)
	a.MovImm(RCX, uint64(regFrameEnter))
	a.Store8(RSI, offFRegKind, RCX)
	g.retPop()
}

// superPost is super()'s continuation's end (contSuper), after contIn and
// callerState have restored the derived constructor's frame and stashed the
// parent's return Value in scr(sV0): the caller's this bound to what the
// parent returned when it is an object other than the this it was given,
// its binding's value and initialized flag set, and R[A] and register 1 set
// to the bound this (regSuperBound).
func (g *nativeGen) superPost() {
	a := g.a
	keep := a.NewLabel()
	// The caller's this: what the parent returned, an object other than
	// the this it was given.
	a.Load(RSI, RDI, ncNF)
	a.Load(R8, RDI, scr(sV0))
	a.Load(RCX, RDI, ncObjBits)
	a.Op(Xor, RCX, R8, true)
	a.MovRR32(RDX, RCX)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondNE, keep)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, keep)
	a.CmpMem(R8, RSI, offFThis, true)
	a.Jcc(CondE, keep)
	a.Store(RSI, offFThis, R8)
	a.Bind(keep)
	// Its binding's value and initialized.
	a.Load(RAX, RSI, offFThisRef)
	a.Load(R8, RSI, offFThis)
	a.Store(RAX, off("thisBinding.value"), R8)
	a.MovImm(RCX, 1)
	a.Store8(RAX, off("thisBinding.init"), RCX)
	// R[A] and register 1 the this (8-byte Value, offset 8 for register 1).
	a.Store(R12, 8, R8)
	a.Load(RAX, RBX, 0)
	g.decA(RDX)
	a.StoreIdx(R12, RDX, 1, 0, R8)
}

// tailTo is tail_call_w's and tail_call_method_w's call once the stack is
// tailCallDepth deep, made by a frame the code entered itself by call_w:
// the frame given to the callee in place, as regTailTo gives it -- the
// arguments moved to the parameters, the rest of the bindings undefined,
// the frame record the callee's -- and the callee's code run in it, its
// caller's state on the native frame stack where call_w put it, so that
// its return goes to the frame's caller. The callee is the one the site's
// cache knows, entered as call_w enters it (regCallEnter, regCallThis),
// whose code may take a frame in place (regCode.tailTo). The frame must
// be call_w's, which has no new.target, with nothing of its own set --
// no this binding, arguments, with or eval scope, or captures open on it
// -- as regTailTo requires. Anything else exits before anything is written:
// Go gives the frame up or makes the call (rhCallWT).
func (g *nativeGen) tailTo() {
	a := g.a
	thisOK, loop, loopEnd, undef, undefEnd, noTop :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, ncDepth, 0)
	a.Jcc(CondE, g.exit)
	// The frame's Go frame: a call's, keeping no arguments and with no
	// upvalues open on it -- what every entry writes, a lazily made
	// frame's too (enter), and the closure that opens one keeps.
	a.Load(RSI, RDI, ncNF)
	a.LoadU8(R8, RSI, offFRegKind)
	a.OpImm(Cmp, R8, regFrameCall, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RSI, offFArgs+8)
	a.Load(R9, RSI, offFOpenUp+8)
	a.Op(Or, R8, R9, true)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondNE, g.exit)
	// No this binding, with scopes nor eval scope, its fields read only
	// where Go has made the frame (depth <= ctx.framed): a frame past
	// ctx.framed has none, its slot holding what an earlier frame left.
	// Three invariants make that so, which the package's tests check
	// (vm's stacktop_check_test.go, native_maketop_test.go): a this
	// binding is only on a frame of another kind than a call's, which the
	// kind check above stops; with_push, which alone sets the other two,
	// runs where Go has made every frame (nativeTop); and nativeMakeTop,
	// which makes a top frame alone above frames Go has not made, clears
	// all three.
	made := a.NewLabel()
	a.Load(R8, RDI, ncDepth)
	a.CmpMem(R8, RDI, ncFramed, true)
	a.Jcc(CondG, made)
	a.Load(R8, RSI, offFThisRef)
	a.Load(R9, RSI, offFWith)
	a.Op(Or, R8, R9, true)
	a.LoadU32(R9, RSI, offFEvalVars)
	a.Op(Or, R8, R9, true)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondNE, g.exit)
	a.Bind(made)
	// e := &calls[C], its callee the window's.
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Load(R9, RDI, ncCC)
	a.CmpMem(RCX, R9, offCCRegCalls+8, true)
	a.Jcc(CondAE, g.exit)
	a.MovImm(R8, uint64(sizeE))
	a.Imul(RCX, R8)
	a.AddMem(RCX, R9, offCCRegCalls)
	g.decA(RDX)
	a.LeaIdx(RSI, R12, RDX, 1, 0)
	a.Load(R9, RSI, 0)
	a.Load(R8, RDI, ncObjBits)
	a.Op(Xor, R8, R9, true)
	a.MovRR32(RDX, R8)
	a.Op(Cmp, R8, RDX, true)
	a.Jcc(CondNE, g.exit)
	a.LoadU32(R8, RCX, offECallee)
	a.Op(Cmp, RDX, R8, false)
	a.Jcc(CondNE, g.exit)
	// The this: the receiver as it is, or the cache's (8-byte Value).
	a.Load(R8, RSI, 8)
	a.LoadU8(RDX, RCX, offEKind)
	a.OpImm(Cmp, RDX, regCallEnter, false)
	a.Jcc(CondE, thisOK)
	a.OpImm(Cmp, RDX, regCallThis, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RCX, offEThis)
	a.Bind(thisOK)
	// Its code, taking the frame in place, and the stack's room for it.
	a.Load(RDX, RCX, offERC)
	a.Store(RDI, scr(sE), RCX)
	a.LoadU8(RCX, RDX, offRCTailTo)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	a.Store(RDI, scr(sWin), RSI)
	a.Store(RDI, scr(sRC), RDX)
	a.Store(RDI, scr(sV0), R8)
	// The frame's window, its base in the stack (8-byte slots):
	// check both len(r.stack) and committed slots (*ctx.stackComm).
	a.Load(RCX, RDI, ncRT)
	a.MovRR(R9, R12)
	a.OpMem(Sub, R9, RCX, offRtStack, true)
	a.ShiftImm(Shr, R9, 3, true)
	a.LoadS32(R8, RDX, offRCNumRegs)
	a.Op(Add, R9, R8, true)
	a.CmpMem(R9, RCX, offRtStack+8, true)
	a.Jcc(CondA, g.exit)
	a.Load(R8, RDI, ncStackComm)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	a.LoadU32(R8, R8, 0)
	a.Op(Cmp, R9, R8, true)
	a.Jcc(CondA, g.exit)
	a.Store(RDI, scr(sTop), R9)
	a.CmpMemImm8(RCX, offRtInterrupt, 1)
	a.Jcc(CondLE, g.exit)
	// The arguments the parameters take: min(argc, params).
	a.MovRR(R8, RAX)
	a.ShiftImm(Shr, R8, 8, true)
	a.MovZX8(R8, R8)
	a.LoadS32(R9, RDX, offRCParams)
	argc := a.NewLabel()
	a.Op(Cmp, R8, R9, true)
	a.Jcc(CondLE, argc)
	a.MovRR(R8, R9)
	a.Bind(argc)
	a.Store(RDI, scr(sArgc), R8)
	if g.owned {
		// Baseline code's call (the owned variant's), which counts its
		// calls itself, past the feedback dispatcher's note: the site
		// noted as one that ran deep (countDeepAMD64), as the
		// dispatcher's own part notes it (feedbackDeepAMD64).
		noSite := a.NewLabel()
		counts := feedbackCounts()
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 48, true)
		a.OpImm(Add, RCX, 1, true)
		a.Load(R9, RDI, ncCC)
		a.CmpMem(RCX, R9, counts+8, true)
		a.Jcc(CondAE, noSite)
		a.Load(R8, R9, counts)
		a.LeaIdx(R8, R8, RCX, 8, 0)
		countDeepAMD64(a, R8)
		a.Bind(noSite)
	}

	// Nothing is written before here but that note, which holds of the
	// call whatever it goes on to.
	//
	// The run the frame ends here counted, where the context counts
	// runs, as regTickTail counts it: its counts' runs; its work, the
	// call's position plus one (RCX), of the budget's work left, its next
	// call Go's at none; and of the baseline budget's (blLeft), added as a
	// return adds it.
	noTick, noCount, blCount := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(RDX, RDI, off("nativeCtx.tickAt"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noTick)
	a.Load(R9, RDI, ncCC)
	a.Load(R8, RDI, off("nativeCtx.countsAt"))
	a.LoadIdx(RCX, R9, R8, 1, 8)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, noCount)
	a.LoadIdx(RCX, R9, R8, 1, 0)
	a.IncMem(RCX, 0)
	a.Bind(noCount)
	blRunWorkAMD64(a)
	a.LoadIdx(R8, R9, RDX, 1, 0)
	a.Op(Sub, R8, RCX, true)
	a.StoreIdx(R9, RDX, 1, 0, R8)
	a.Jcc(CondG, blCount)
	a.MovImm(R8, 1)
	a.Store8(R9, offCCJITEnters, R8)
	a.Bind(blCount)
	a.Load(RDX, RDI, off("nativeCtx.blAt"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noTick)
	a.LoadIdx(R8, R9, RDX, 1, 0)
	a.Op(Add, R8, RCX, true)
	a.StoreIdx(R9, RDX, 1, 0, R8)
	a.Jcc(CondNO, noTick)
	a.Load(RDX, RDI, off("nativeCtx.blPollAt"))
	a.Load(R8, RDI, ncRT)
	a.LoadIdx(RCX, R8, RDX, 1, 0)
	a.OpImm(Cmp, RCX, 1, true)
	a.Jcc(CondNE, noTick)
	a.MovImm(RCX, 1)
	a.Store8(R9, offCCJITEnters, RCX)
	a.Bind(noTick)
	// The arguments moved down to the parameters, in order: each source
	// lies past its destination (the window is the frame's or past it),
	// read before anything at or past it is written (8-byte Values, no
	// write barrier on ValueStack).
	a.Load(RSI, RDI, scr(sWin))
	a.Load(R9, RDI, scr(sArgc))
	a.Op(Xor, RCX, RCX, true)
	a.Bind(loop)
	a.Op(Cmp, RCX, R9, true)
	a.Jcc(CondGE, loopEnd)
	a.LoadIdx(R8, RSI, RCX, 8, 16)
	a.StoreIdx(R12, RCX, 8, 16, R8)
	a.OpImm(Add, RCX, 1, true)
	a.Jmp(loop)
	a.Bind(loopEnd)
	// Register 0 the callee (Obj(e.callee)), 1 the this.
	a.Load(RCX, RDI, scr(sE))
	a.LoadU32(R8, RCX, offECallee)
	a.OpMem(Or, R8, RDI, ncObjBits, true)
	a.Store(R12, 0, R8)
	a.Load(R8, RDI, scr(sV0))
	a.Store(R12, 8, R8)
	// Parameters no argument was given for, and the bindings past them:
	// undefined, from min(argc, params) to params+inits.
	a.Load(RCX, RDI, scr(sArgc))
	a.Load(R8, RDI, scr(sRC))
	a.LoadS32(R9, R8, offRCParams)
	a.LoadS32(RSI, R8, offRCInits)
	a.Op(Add, R9, RSI, true)
	a.Load(R8, RDI, ncUndef)
	a.Bind(undef)
	a.Op(Cmp, RCX, R9, true)
	a.Jcc(CondGE, undefEnd)
	a.StoreIdx(R12, RCX, 8, 16, R8)
	a.OpImm(Add, RCX, 1, true)
	a.Jmp(undef)
	a.Bind(undefEnd)
	// The stack's top, the interrupt budget.
	a.Load(R9, RDI, ncRT)
	a.DecMem(R9, offRtInterrupt)
	a.Load(RDX, RDI, scr(sTop))
	a.CmpMem(RDX, R9, offRtStackTop, true)
	a.Jcc(CondLE, noTop)
	a.Store(R9, offRtStackTop, RDX)
	a.CmpMem(RDX, R9, offRtStackHigh, true)
	a.Jcc(CondLE, noTop)
	a.Store(R9, offRtStackHigh, RDX)
	a.Bind(noTop)
	// The Go frame the callee's, a call's, which Go makes from the record
	// and the window when it needs it (nativeMake): the frames Go has made
	// no more than the ones below it.
	low := a.NewLabel()
	a.Load(R8, RDI, ncDepth)
	a.OpImm(Sub, R8, 1, true)
	a.CmpMem(R8, RDI, ncFramed, true)
	a.Jcc(CondGE, low)
	a.Store(RDI, ncFramed, R8)
	a.Bind(low)
	// new.target undefined, where the callee reads it, as call_w's.
	nt := a.NewLabel()
	a.Load(R8, RDI, scr(sRC))
	a.LoadU8(RCX, R8, offRCNewTarget)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, nt)
	a.Load(RSI, RDI, ncNF)
	a.Load(R8, RDI, ncUndef)
	a.Store(RSI, offFNewTgt, R8)
	a.Bind(nt)
	// The callee's code, caches and constants the top frame's; Go makes
	// the frame's state again at its next exit (topOK).
	a.Load(RCX, RDI, scr(sE))
	a.Load(R8, RCX, offECl)
	a.Store(RDI, ncCl, R8)
	a.Load(R8, R8, offClCode)
	a.AddMem(R8, RDI, ncCCBase)
	a.Store(RDI, ncCC, R8)
	a.Op(Xor, R15, R15, false)
	a.Load(R9, R8, offCCIC+8)
	a.Op(Test, R9, R9, true)
	noIC := a.NewLabel()
	a.Jcc(CondE, noIC)
	a.Load(R15, R8, offCCIC)
	a.Bind(noIC)
	a.Store(RDI, ncIC, R15)
	a.Load(R8, RDI, scr(sRC))
	a.Store(RDI, ncRC, R8)
	a.Load(RBX, R8, offRCCode)
	a.Store(RDI, ncCodeBase, RBX)
	a.StoreImm(RDI, ncFV, 0)
	a.StoreImm(RDI, ncTopOK, 0)
	g.enterDispatch()
}

// withAbsent is withAbsent's walk for a single scope (RWithGet and
// RWithGetThis). Only a made frame has the scope to read. A property, an
// uncertain lookup or a name in FarNames leaves the whole probe to Go.
func (g *nativeGen) withAbsent() {
	a := g.a
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Jcc(CondE, g.exit)
	a.Load(RSI, RDI, ncDepth)
	a.CmpMem(RSI, RDI, ncFramed, true)
	a.Jcc(CondG, g.exit)
	a.Load(RSI, RDI, ncNF)
	a.CmpMemImm8(RSI, offFWith+8, 1)
	a.Jcc(CondNE, g.exit)
	a.Load(RSI, RSI, offFWith)
	a.LoadU32(RSI, RSI, 0) // Object Ref (uint32)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, g.exit)
	a.LoadU16(RCX, RBX, 4)
	a.OpImm(Cmp, RCX, bytecode.RNameFar, false)
	a.Jcc(CondE, g.exit)
	a.Load(R9, RDI, ncCC)
	a.Load(R9, R9, offCCNames)
	a.LeaIdx(R9, R9, RCX, 4, 0)
	a.LoadU32(RCX, R9, 0)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondS, g.exit)

	loop, next, absent := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(loop)
	g.refToPtr(RSI, RSI, RDX)
	a.LoadU8(RDX, RSI, offHdrKind)
	a.OpImm(Cmp, RDX, int32(ClassObject), false)
	a.Jcc(CondNE, g.exit)
	a.LoadU16(RDX, RSI, offHdrAux16)
	a.OpImm(And, RDX, int32(objPolyProto), false)
	a.Jcc(CondNE, g.exit)
	// Resolve sh = shapeTable[obj.Aux32] into R8 (nil if it has none).
	a.LoadU32(RDX, RSI, offHdrAux32)
	a.Load(R9, RDI, ncRT)
	a.CmpMem(RDX, R9, offRtShapeTable+8, true)
	a.Jcc(CondAE, g.exit)
	a.Load(R9, R9, offRtShapeTable)
	a.LoadIdx(R8, R9, RDX, 8, 0)
	a.LoadU8(RDX, RSI, offObjValn)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, next)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	a.Load(R9, R8, offShapeIndex)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, g.exit)
	a.MovRR32(RDX, RCX)
	a.OpImm(And, RDX, 15, false)
	a.LeaIdx(R9, R9, RDX, 8, off("propIndex.recent"))
	a.CmpMem(RCX, R9, off("recentKey.key"), false)
	a.Jcc(CondNE, g.exit)
	a.LoadU32(RDX, R9, off("recentKey.idx"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNS, g.exit)
	a.Bind(next)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, absent)
	a.LoadU32(RSI, R8, offShapeProto)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondNE, loop)

	// The found flag's register is Aux[pc]: store False there, leaving
	// the value and receiver registers alone.
	a.Bind(absent)
	a.Load(R8, RDI, ncRC)
	a.Load(R8, R8, offRCAux)
	a.MovRR(RCX, RBX)
	a.OpMem(Sub, RCX, RDI, ncCodeBase, true)
	a.ShiftImm(Shr, RCX, 1, true)
	a.Op(Add, R8, RCX, true)
	a.LoadU32(RDX, R8, 0)
	a.Load(R9, RDI, ncFalse)
	a.StoreIdx(R12, RDX, 8, 0, R9)
	g.next()
}

// withPop is RWithPop: like regWithPop, shorten frame.withScopes without
// changing a scope captured by a closure. At the last scope clear
// frame.withScopes (via ptrStore) and frame.scope[0] (4-byte Object Ref).
func (g *nativeGen) withPop() {
	a := g.a
	more := a.NewLabel()
	a.Load(RSI, RDI, ncDepth)
	a.CmpMem(RSI, RDI, ncFramed, true)
	a.Jcc(CondG, g.exit)
	a.Load(RSI, RDI, ncNF)
	a.Load(RCX, RSI, offFWith+8)
	a.OpImm(Sub, RCX, 1, true)
	a.Jcc(CondB, g.exit)
	a.Store(RSI, offFWith+8, RCX)
	a.Jcc(CondNE, more)
	a.Store(RSI, offFWith+16, RCX)
	a.Store32(RSI, off("frame.scope"), RCX)
	a.Lea(RAX, RSI, offFWith)
	g.ptrStore()
	a.Bind(more)
	g.next()
}

// getGlobalInstanceOf is RGetGlobalInstanceOf: fuses a cached global read
// with the immediately following RInstanceOfNext (+ RJmpT/RJmpF). No
// register is written before completion: a miss rolls RBX back to the
// global read so Go replays it and feeds R[C] to ordinary instanceof.
func (g *nativeGen) getGlobalInstanceOf() {
	a := g.a
	// Validate global epoch for site C.
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Load(R8, RDI, ncCC)
	a.CmpMem(RCX, R8, offCCRegEpochs+8, true)
	a.Jcc(CondAE, g.exit)
	a.ShiftImm(Shl, RCX, 3, true)
	a.AddMem(RCX, R8, offCCRegEpochs)
	a.Load(RCX, RCX, 0)
	a.Load(RSI, RDI, ncEpoch)
	a.Load(RSI, RSI, 0)
	a.OpImm(Add, RSI, 1, true)
	a.Op(Cmp, RCX, RSI, true)
	a.Jcc(CondNE, g.exit)
	// Resolve global property slot into RCX.
	g.site(RCX)
	a.LoadU32(R9, RCX, offPCP1)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, g.exit)
	g.refToPtr(RSI, R9, R8)
	// A slot below 0 is past any length, compared unsigned.
	a.LoadU32(R8, RCX, offPCIdx)
	a.LoadU32(R9, RSI, offObjVals)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, g.exit)
	a.LoadU8(RDX, RSI, offObjValn)
	a.OpImm(Cmp, RDX, 255, false)
	oolLen, haveLen := a.NewLabel(), a.NewLabel()
	a.Jcc(CondE, oolLen)
	a.Bind(haveLen)
	a.Op(Cmp, R8, RDX, false)
	a.Jcc(CondAE, g.exit)
	a.Load(RCX, RDI, ncCageBase)
	a.LeaIdx(RCX, RCX, R9, 8, 0)
	a.LeaIdx(RCX, RCX, R8, 8, 0)
	g.late = append(g.late, func() {
		a.Bind(oolLen)
		a.Load(RDX, RDI, ncCageBase)
		a.LeaIdx(RDX, RDX, R9, 8, -heapValueArrayHdrSize)
		a.LoadU32(RDX, RDX, offVAInitLen)
		a.Jmp(haveLen)
	})
	// Load constructor Value; must be non-null TagObject -> cage ptr in RSI.
	a.Load(R8, RCX, 0)
	g.objectFromVal(RSI, R9, R8, g.exit)
	a.OpImm(Add, RBX, 8, true)
	a.Load(RAX, RBX, 0)
	miss := a.NewLabel()
	saved := g.exit
	// No register has changed: a miss replays the global read so the
	// ordinary instanceof receives its constructor in C.
	g.exit = miss
	g.instanceOfBody(true, true)
	g.exit = saved
	a.Bind(miss)
	a.OpImm(Sub, RBX, 8, true)
	a.Jmp(g.exit)
}
