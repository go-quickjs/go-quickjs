package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// A for-of's step over a generator of register code, and its yield, done
// here (docs/register-interpreter.md, "Generators and async functions"):
// the iter_next handler enters the generator's frame as regGenStep and
// regGenRun enter it -- next's frame and the generator's pushed, the
// generator's window copied to the stack's top, the caller's state on the
// native frame stack, its kind regFrameGenStep -- and goes on in its code
// at the yield's continuation; the yield handler suspends it as regGenRun
// does -- the window copied back, the frames popped -- and goes on in the
// caller past iter_next with the value. Go keeps the rest: a first step, a
// generator suspended elsewhere than at a yield, one with captures kept or
// arguments, a return, a throw, a yield with captures open, yield*; a
// frame the code entered that Go ends, nativeGenEnd ends.

// genEntry is gen_entry of a frame's first run: nothing to do, as
// regGenEntry does nothing then; a throw injected (savedSP negative) is Go's.
func (g *nativeGen) genEntry() {
	a := g.a
	zero := a.NewLabel()
	a.Load(RSI, RDI, ncNF)
	a.Load(RCX, RSI, off("frame.savedSP"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondS, g.exit)
	a.Jcc(CondE, zero)
	a.StoreImm(RSI, off("frame.savedSP"), 0)
	a.Bind(zero)
	g.next()
}

// genPtr stores the Go pointer word load puts in RCX at the field off of the
// Go-heap struct whose address is scratch word base, with Go's write barrier.
func (g *nativeGen) genPtr(base int, fieldOff int32, load func()) {
	a := g.a
	load()
	a.Load(RAX, RDI, scr(base))
	a.Lea(RAX, RAX, fieldOff)
	g.ptrTo()
}

// genNil clears the Go pointer word at fieldOff of the Go-heap struct at
// scratch word base, and the words after it, n in all (a slice's length
// and capacity, a string's length).
func (g *nativeGen) genNil(base int, fieldOff int32, n int) {
	a := g.a
	g.genPtr(base, fieldOff, func() { a.Op(Xor, RCX, RCX, true) })
	if n > 1 {
		a.Load(RSI, RDI, scr(base))
		for i := 1; i < n; i++ {
			a.StoreImm(RSI, fieldOff+int32(8*i), 0)
		}
	}
}

// genCopy moves the window between the ValueStack and the generator's saved
// 8-byte Values, sEnd registers in all. Neither holds Go pointers, so no Go
// write barrier is needed; genYield runs the StickyImmix object barrier on
// g.self after copying back into g.vals.
func (g *nativeGen) genCopy(dst, src int) {
	a := g.a
	copying, done := a.NewLabel(), a.NewLabel()
	a.Load(RCX, RDI, scr(sEnd))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, done)
	a.Load(RDX, RDI, scr(src))
	a.Load(RAX, RDI, scr(dst))
	a.Bind(copying)
	a.Load(R8, RDX, 0)
	a.Store(RAX, 0, R8)
	a.OpImm(Add, RDX, 8, true)
	a.OpImm(Add, RAX, 8, true)
	a.OpImm(Sub, RCX, 1, true)
	a.Jcc(CondNE, copying)
	a.Bind(done)
}

// genStep is iter_next's step of a generator's cursor, the *iterState in
// RSI, the instruction in RAX; anything it does not answer exits before
// anything is written. genObj is the shared entry point jumped to by
// genNext with genObjPtr in R8 and realm.genNextFn Ref in scr(sV0).
func (g *nativeGen) genStep(mapStep, genObj Label) {
	a := g.a
	realmOK := a.NewLabel()
	// Scratch: sE the *generator, sV0 genNextFn Ref, sV1 genNextFn *funcData,
	// sRC its *regCode, sKind the pc it goes on at, sKa the register a
	// resumption by next sends undefined to, sBase the window's base, sNF the
	// generator's frame, sEnt genFrom.
	// Not a for-in's (forInStep), and stepped by the realm's next.
	forIn := a.NewLabel()
	a.LoadU8(RCX, RSI, off("iterState.forIn"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, forIn)
	a.Load(RDX, RDI, ncRT)
	a.Load(RDX, RDX, offRtRealm)
	a.LoadU32(RDX, RDX, off("Realm.genNextFn"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, mapStep)
	a.Load(RCX, RDI, ncObjBits)
	a.Op(Or, RCX, RDX, true)
	a.CmpMem(RCX, RSI, off("iterState.next"), true)
	a.Jcc(CondNE, mapStep)
	a.Store(RDI, scr(sV0), RDX)
	// A generator of register code suspended at a yield, with nothing
	// kept but its window: no captures, no arguments, nothing rare.
	a.Load(R9, RSI, off("iterState.iter"))
	g.objectFromVal(R8, RCX, R9, g.exit)
	a.Bind(genObj)
	a.LoadU8(RCX, R8, offHdrKind)
	a.OpImm(Cmp, RCX, int32(ClassGenerator), false)
	a.Jcc(CondNE, g.exit)
	g.exoticData(R8, R8, g.exit)
	a.LoadU8(RCX, R8, off("generator.reg"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	a.LoadU8(RCX, R8, off("generator.state"))
	a.OpImm(Cmp, RCX, genSuspendedYield, false)
	a.Jcc(CondA, g.exit)
	a.LoadU8(RCX, R8, off("generator.awaitJob"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, g.exit)
	a.CmpMemImm8(R8, off("generator.saved"), 0)
	a.Jcc(CondNE, g.exit)
	a.CmpMemImm8(R8, off("generator.rare"), 0)
	a.Jcc(CondNE, g.exit)
	a.LoadU32(RCX, R8, off("generator.nargs"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, g.exit)
	a.Store(RDI, scr(sE), R8)
	// next's name, which its frame shows: its *funcData, a function's as the
	// realm's genNextFn is.
	a.LoadU32(R9, RDI, scr(sV0))
	g.refToPtr(R9, R9, RCX)
	g.exoticData(RCX, R9, g.exit)
	a.Store(RDI, scr(sV1), RCX)
	a.Load(R8, RDI, scr(sE))
	// Of this realm, or of none.
	a.Load(R9, R8, off("generator.cl"))
	a.Load(RCX, R9, offClRealm)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, realmOK)
	a.Load(RDX, RDI, ncRT)
	a.CmpMem(RCX, RDX, offRtRealm, true)
	a.Jcc(CondNE, g.exit)
	a.Bind(realmOK)
	// Its register code, which keeps no arguments.
	a.Load(RDX, R9, offClCode)
	a.AddMem(RDX, RDI, ncCCBase)
	a.Load(RCX, RDX, offCCReg)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, g.exit)
	a.LoadU8(RDX, RCX, offRCArgs)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, g.exit)
	a.Store(RDI, scr(sRC), RCX)
	// Its pc: past a yield, at the jump past the yield's return path,
	// which a resumption by next takes; or past end_params, its body's
	// first step, which sends nothing (regGenResume).
	first, pcOK := a.NewLabel(), a.NewLabel()
	a.LoadU32(RDX, R8, off("generator.pc"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, g.exit)
	a.Load(RSI, RCX, offRCCode)
	a.LoadIdx(R9, RSI, RDX, 8, -8)
	a.MovZX8(R8, R9)
	a.OpImm(Cmp, R8, int32(bytecode.REndParams), false)
	a.Jcc(CondE, first)
	a.OpImm(Cmp, R8, int32(bytecode.RYield), false)
	a.Jcc(CondNE, g.exit)
	// The yield's register, less genFrom, in vals.
	a.ShiftImm(Shr, R9, 16, true)
	a.OpImm(And, R9, 0xFFFF, false)
	a.LoadS32(R8, RCX, off("regCode.genFrom"))
	a.Store(RDI, scr(sEnt), R8)
	a.Op(Sub, R9, R8, true)
	a.Store(RDI, scr(sKa), R9)
	a.LoadIdx(R9, RSI, RDX, 8, 0)
	a.MovZX8(R8, R9)
	a.OpImm(Cmp, R8, int32(bytecode.RJmp), false)
	a.Jcc(CondNE, g.exit)
	a.ShiftImm(Sar, R9, 32, true)
	a.Op(Add, R9, RDX, true)
	a.OpImm(Add, R9, 1, true)
	a.Store(RDI, scr(sKind), R9)
	a.Jmp(pcOK)
	a.Bind(first)
	a.Store(RDI, scr(sKind), RDX)
	a.StoreImm(RDI, scr(sKa), -1)
	a.LoadS32(R8, RCX, off("regCode.genFrom"))
	a.Store(RDI, scr(sEnt), R8)
	a.Bind(pcOK)
	// The window at the stack's top, past its frame record's four
	// 8-byte registers, with room in both len(r.stack) and *ctx.stackComm.
	a.Load(R9, RDI, ncRT)
	a.Load(RDX, R9, offRtStackTop)
	a.OpImm(Add, RDX, -recRet/8, true)
	a.Store(RDI, scr(sBase), RDX)
	a.LoadS32(R8, RCX, offRCNumRegs)
	a.Op(Add, R8, RDX, true)
	a.CmpMem(R8, R9, offRtStack+8, true)
	a.Jcc(CondA, g.exit)
	a.Load(RDX, RDI, ncStackComm)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, g.exit)
	a.LoadU32(RDX, RDX, 0)
	a.Op(Cmp, R8, RDX, true)
	a.Jcc(CondA, g.exit)
	// The depth for next's frame and the generator's, the interrupt
	// budget, both frame records in the block at hand.
	a.Load(RDX, R9, offRtFrameDepth)
	a.Lea(RCX, RDX, 1)
	a.CmpMem(RCX, R9, offRtMaxFrames, true)
	a.Jcc(CondGE, g.exit)
	a.CmpMemImm8(R9, offRtInterrupt, 1)
	a.Jcc(CondLE, g.exit)
	a.Load(R8, R9, offRtFrameBase)
	a.Op(Sub, RDX, R8, true)
	a.Jcc(CondS, g.exit)
	a.Lea(RCX, RDX, 1)
	a.CmpMem(RCX, R9, offRtCur+8, true)
	a.Jcc(CondAE, g.exit)
	a.MovImm(R8, uint64(sizeFrame))
	a.Imul(RCX, R8)
	a.AddMem(RCX, R9, offRtCur)
	a.Store(RDI, scr(sNF), RCX)

	// Nothing is written before here.
	//
	// The interrupt budget, the depth, the stack top.
	a.DecMem(R9, offRtInterrupt)
	a.Load(RCX, R9, offRtFrameDepth)
	a.OpImm(Add, RCX, 2, true)
	a.Store(R9, offRtFrameDepth, RCX)
	high := a.NewLabel()
	a.CmpMem(RCX, R9, offRtFrameHigh, true)
	a.Jcc(CondLE, high)
	a.Store(R9, offRtFrameHigh, RCX)
	a.Bind(high)
	a.Load(R8, RDI, scr(sRC))
	a.LoadS32(RCX, R8, offRCNumRegs)
	a.AddMem(RCX, RDI, scr(sBase))
	g.storeStackTop(R9, RCX)
	// The generator executing, undefined sent to its yield's register.
	sent := a.NewLabel()
	a.Load(R8, RDI, scr(sE))
	a.MovImm(RCX, uint64(genExecuting))
	a.Store8(R8, off("generator.state"), RCX)
	a.Load(RCX, RDI, scr(sKa))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondS, sent)
	a.Load(RDX, R8, off("generator.vals"))
	a.Load(R9, RDI, ncUndef)
	a.StoreIdx(RDX, RCX, 8, 0, R9)
	a.Bind(sent)
	// next's frame record, as regGenStep writes it: no closure, next's
	// name, the generator object its this, undefined new.target, next
	// its callee, no arguments, no handlers, captures, thisRef, withScopes
	// or evalVars.
	a.Load(RCX, RDI, scr(sNF))
	a.OpImm(Sub, RCX, sizeFrame, true)
	a.Store(RDI, scr(sSaved), RCX)
	g.genNil(sSaved, offFCl, 1)
	g.genPtr(sSaved, offFNative, func() {
		a.Load(RCX, RDI, scr(sV1))
		a.Load(RDX, RCX, off("funcData.name")+8)
		a.Load(RCX, RCX, off("funcData.name"))
		a.Load(RSI, RDI, scr(sSaved))
		a.Store(RSI, offFNative+8, RDX)
	})
	g.genNil(sSaved, offFArgs, 3)
	g.genNil(sSaved, offFThisRef, 1)
	g.genNil(sSaved, offFWith, 3)
	a.Load(RSI, RDI, scr(sSaved))
	a.Load(R8, RDI, scr(sE))
	a.LoadU32(RCX, R8, off("generator.self"))
	a.Load(RDX, RDI, ncObjBits)
	a.Op(Or, RCX, RDX, true)
	a.Store(RSI, offFThis, RCX)
	a.Load(RCX, RDI, ncUndef)
	a.Store(RSI, offFNewTgt, RCX)
	a.Load(RCX, RDI, scr(sV0))
	a.Store32(RSI, offFCallee, RCX)
	a.Op(Xor, RCX, RCX, false)
	a.Store32(RSI, offFEvalVars, RCX)
	a.Store8(RSI, offFRegKind, RCX)
	a.StoreImm(RSI, off("frame.handlers")+8, 0)
	a.StoreImm(RSI, offFOpenUp+8, 0)
	// The generator's, as regGenRun writes it: its closure, its base, pc
	// 0, its this and callee, nothing kept, nothing rare; its kind the
	// step's.
	g.genPtr(sNF, offFCl, func() {
		a.Load(RCX, RDI, scr(sE))
		a.Load(RCX, RCX, off("generator.cl"))
	})
	g.genNil(sNF, offFLocals, 3)
	g.genNil(sNF, offFArgs, 3)
	g.genNil(sNF, offFOpenUp, 3)
	g.genNil(sNF, off("frame.handlers"), 3)
	g.genNil(sNF, offFThisRef, 1)
	g.genNil(sNF, offFWith, 3)
	g.genNil(sNF, offFNative, 2)
	a.Load(RSI, RDI, scr(sNF))
	a.Load(R8, RDI, scr(sE))
	a.Load(RCX, RDI, scr(sBase))
	a.Store(RSI, offFBase, RCX)
	a.StoreImm(RSI, off("frame.savedSP"), 0)
	a.Op(Xor, RCX, RCX, false)
	a.Store32(RSI, offFPC, RCX)
	a.Store8(RSI, off("frame.paramsOnly"), RCX)
	a.Store32(RSI, offFEvalVars, RCX)
	a.MovImm(RCX, uint64(regFrameGenStep))
	a.Store8(RSI, offFRegKind, RCX)
	a.Load(RCX, R8, off("generator.this"))
	a.Store(RSI, offFThis, RCX)
	a.Load(RCX, RDI, ncUndef)
	a.Store(RSI, offFNewTgt, RCX)
	a.LoadU32(RCX, R8, off("generator.callee"))
	a.Store32(RSI, offFCallee, RCX)
	// The window: vals to the registers from genFrom; below it, the
	// callee's register and this's, which a resumption makes again.
	a.Load(R9, RDI, ncRT)
	a.Load(RCX, RDI, scr(sBase))
	a.ShiftImm(Shl, RCX, 3, true)
	a.AddMem(RCX, R9, offRtStack)
	a.Store(RDI, scr(sWin), RCX)
	a.Load(R8, RDI, scr(sRC))
	a.LoadS32(RDX, R8, offRCNumRegs)
	a.Load(R9, RDI, scr(sEnt))
	a.Op(Sub, RDX, R9, true)
	a.Store(RDI, scr(sEnd), RDX)
	a.ShiftImm(Shl, R9, 3, true)
	a.Op(Add, RCX, R9, true)
	a.Store(RDI, scr(sTop), RCX)
	a.Load(R8, RDI, scr(sE))
	a.Load(RCX, R8, off("generator.vals"))
	a.Store(RDI, scr(sArgc), RCX)
	g.genCopy(sTop, sArgc)
	whole, noCallee := a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, scr(sEnt), 0)
	a.Jcc(CondE, whole)
	a.Load(RDX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.LoadU32(RCX, RDX, off("generator.callee"))
	a.Load(R8, RDI, ncUndef)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, noCallee)
	a.Load(R8, RDI, ncObjBits)
	a.Op(Or, R8, RCX, true)
	a.Bind(noCallee)
	a.Store(RSI, 0, R8)
	a.Load(R8, RDX, off("generator.this"))
	a.Store(RSI, 8, R8)
	a.Bind(whole)
	// The caller's pc and the 4-slot frame record; the step's frames whole.
	a.MovRR(RAX, RBX)
	a.Load(R8, RDI, ncCodeBase)
	a.Op(Sub, RAX, R8, true)
	a.ShiftImm(Shr, RAX, 3, true)
	a.OpImm(Add, RAX, 1, true)
	a.Load(R8, RDI, ncNF)
	a.Store32(R8, offFPC, RAX)
	a.Load(RSI, RDI, scr(sWin))
	a.LeaLabel(RAX, g.contB)
	a.Store(RSI, recRet, RAX)
	a.Load(RAX, RDI, ncCl)
	a.Store(RSI, recClos, RAX)
	a.Store(RSI, recPC, RBX)
	a.Store(RSI, recBase, R12)
	framedDone := a.NewLabel()
	a.Load(R8, RDI, ncDepth)
	a.CmpMem(R8, RDI, ncFramed, true)
	a.Jcc(CondNE, framedDone)
	a.IncMem(RDI, ncFramed)
	a.Bind(framedDone)
	a.IncMem(RDI, ncDepth)
	a.IncMem(RDI, ncMade)
	a.StoreImm(RDI, ncTopOK, 0)
	// The generator's frame the top: its window, its closure's caches,
	// constants, epochs and call sites, its code and frame record; on at
	// the continuation.
	a.MovRR(R12, RSI)
	a.Store(RDI, ncRegs, R12)
	a.Load(RCX, RDI, scr(sE))
	a.Load(R8, RCX, off("generator.cl"))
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
	a.Load(RCX, RDI, scr(sNF))
	a.Store(RDI, ncNF, RCX)
	a.StoreImm(RDI, ncFV, 0)
	a.Load(RCX, RDI, scr(sKind))
	a.LeaIdx(RBX, RBX, RCX, 8, 0)
	g.dispatch()
	g.late = append(g.late, func() {
		a.Bind(forIn)
		g.forInStep()
	})
}

// genNext is call_method_w of the realm's generator next with no
// argument, its site's cached built-in (RCX the cache's entry, RSI the
// window, RAX the instruction): the generator its receiver stepped as
// iter_next steps a cursor's (genStep, from genObj), the call's register B
// where the value goes, and the step's yield and return making next's
// result object of it (iterResult) by nativeIterRes, as next makes it. A
// step genStep does not take, any other call, goes to miss.
func (g *nativeGen) genNext(miss, genObj Label) {
	a := g.a
	a.MovZX8(RDX, RAX)
	a.OpImm(Cmp, RDX, int32(bytecode.RCallMW), false)
	a.Jcc(CondNE, miss)
	a.MovRR32(RDX, RAX)
	a.ShiftImm(Shr, RDX, 8, false)
	a.OpImm(And, RDX, 0xFF, false)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, miss)
	a.LoadU32(R9, RCX, offECallee)
	a.Load(RDX, RDI, ncRT)
	a.Load(RDX, RDX, offRtRealm)
	a.CmpMem(R9, RDX, off("Realm.genNextFn"), false)
	a.Jcc(CondNE, miss)
	a.Load(RDX, RSI, 8)
	a.Store(RDI, scr(sV0), R9)
	g.objectFromVal(R8, R9, RDX, miss)
	a.Jmp(genObj)
}

// genWrap makes the value a step that next() entered gave to its caller's
// register B next's result object, done or not, where the instruction
// before RBX, the caller's call, is call_method_w (genNext's); RBX is
// where the caller goes on, written to the context. Then on.
func (g *nativeGen) genWrap(done bool) {
	a := g.a
	after, on := a.NewLabel(), a.NewLabel()
	a.Load(RAX, RBX, -8)
	a.MovZX8(RCX, RAX)
	a.OpImm(Cmp, RCX, int32(bytecode.RCallMW), false)
	a.Jcc(CondNE, on)
	// nativeIterRes(regs, w, done, ctx) through callH, as light calls nativeLit.
	a.Store(RDI, ncBudget, R11)
	a.Load(RDX, RDI, ncRT)
	a.Store(RDX, offRtBackEdges, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RBX, RAX)
	a.Op(Xor, RCX, RCX, false)
	if done {
		a.MovImm(RCX, 1)
	}
	a.MovRR(RSI, RDI)
	a.MovRR(RAX, R12)
	a.Load(RDX, RDI, off("nativeCtx.iterResFn"))
	a.JmpMem(RDI, ncCallH)
	a.Bind(after)
	g.reload(false)
	a.Bind(on)
	g.dispatch()
}

// genYield is yield in a generator's frame genStep entered: the frame
// suspended as regGenRun suspends it -- its pc past the yield, its window
// copied back to vals, next's frame and its own popped -- and the caller
// on past its iter_next with the value. Any other frame's yield, and one
// with captures open on its registers or inside a with, is Go's.
func (g *nativeGen) genYield() {
	a := g.a
	base, barSlow, barDone := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, ncDepth, 0)
	a.Jcc(CondE, base)
	a.Load(RSI, RDI, ncNF)
	a.LoadU8(RCX, RSI, offFRegKind)
	a.OpImm(Cmp, RCX, regFrameGenStep, false)
	a.Jcc(CondNE, g.exit)
	a.CmpMemImm8(RSI, offFOpenUp+8, 0)
	a.Jcc(CondNE, g.exit)
	// The with objects it is inside, which the generator keeps (saveWith).
	a.CmpMemImm8(RSI, offFWith+8, 0)
	a.Jcc(CondNE, g.exit)
	// The value.
	g.decB(R8)
	a.LoadIdx(R9, R12, R8, 1, 0)
	a.Store(RDI, scr(sV0), R9)
	// The generator, next's frame's this, its pc and state.
	g.genOfStep(RDX, RCX)
	a.Store(RDI, scr(sE), RDX)
	a.MovRR(RCX, RBX)
	a.Load(R9, RDI, ncCodeBase)
	a.Op(Sub, RCX, R9, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.OpImm(Add, RCX, 1, false)
	a.Store32(RDX, off("generator.pc"), RCX)
	a.MovImm(RCX, uint64(genSuspendedYield))
	a.Store8(RDX, off("generator.state"), RCX)
	a.MovImm(RCX, 1)
	a.Store8(RDX, off("generator.started"), RCX)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(RDX, off("generator.delegating"), RCX)
	// The window from genFrom back to vals.
	a.Load(R8, RDI, ncRC)
	a.LoadS32(RCX, R8, offRCNumRegs)
	a.LoadS32(R9, R8, off("regCode.genFrom"))
	a.Op(Sub, RCX, R9, true)
	a.Store(RDI, scr(sEnd), RCX)
	a.ShiftImm(Shl, R9, 3, true)
	a.Op(Add, R9, R12, true)
	a.Store(RDI, scr(sWin), R9)
	a.Load(RCX, RDX, off("generator.vals"))
	a.Store(RDI, scr(sTop), RCX)
	g.genCopy(sTop, sWin)
	// StickyImmix object barrier on g.self since g.vals is traced by g.TracePayload.
	a.Load(RDX, RDI, scr(sE))
	a.LoadU32(RCX, RDX, off("generator.self"))
	g.refToPtr(R8, RCX, R9)
	a.TestMem8(R8, offHdrFlags, heapFlagLogged)
	a.Jcc(CondE, barSlow)
	a.Bind(barDone)
	// The frame no step's; next's and its own popped.
	a.Load(RSI, RDI, ncNF)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(RSI, offFRegKind, RCX)
	g.genPop()
	// The caller past its iter_next, the value in its register A (B of a
	// call of next()).
	g.genValue()
	a.OpImm(Add, RBX, 8, true)
	a.Store(RDI, ncIP, RBX)
	g.genWrap(false)
	// The base frame's, a generator's body Go resumed (regGenRun): its
	// value in the scratch, retDone 2, and nativeRun suspends it, as
	// rhYield and regYield would.
	a.Bind(base)
	g.decB(R8)
	a.LoadIdx(R9, R12, R8, 1, 0)
	a.Store(RDI, scr(sV0), R9)
	a.StoreImm(RDI, ncRetDone, 2)
	a.Jmp(g.exitRet)

	g.late = append(g.late, func() {
		a.Bind(barSlow)
		g.callRememberObj(RCX, barDone)
	})
}

// genReturn is ret and ret_undef in a generator's frame genStep entered:
// the generator done, as regGenRun and regGenNext end it, next's frame
// and its own popped, and the caller's loop left as regGenStep and
// regIterNext leave it -- the cursor done and released, iter_next's jump taken -- the
// value dropped, as a for-of drops it. A frame with captures open on its
// registers is Go's (nativeGenEnd).
func (g *nativeGen) genReturn() {
	a := g.a
	a.Load(RSI, RDI, ncNF)
	a.CmpMemImm8(RSI, offFOpenUp+8, 0)
	a.Jcc(CondNE, g.exit)
	// The value, which a step next() entered gives its caller.
	haveVal := a.NewLabel()
	a.Load(R8, RDI, ncUndef)
	a.MovZX8(RCX, RAX)
	a.OpImm(Cmp, RCX, int32(bytecode.RRetUndef), false)
	a.Jcc(CondE, haveVal)
	g.decA(RDX)
	a.LoadIdx(R8, R12, RDX, 1, 0)
	a.Bind(haveVal)
	a.Store(RDI, scr(sV0), R8)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(RSI, offFRegKind, RCX)
	g.genOfStep(RDX, RCX)
	a.MovImm(RCX, uint64(genCompleted))
	a.Store8(RDX, off("generator.state"), RCX)
	g.genPop()
	// The caller at its iter_next: the cursor done, the loop left; at a
	// call of next(), on past it with the value made its result.
	cursor := a.NewLabel()
	a.Load(RAX, RBX, 0)
	a.MovZX8(RCX, RAX)
	a.OpImm(Cmp, RCX, int32(bytecode.RCallMW), false)
	a.Jcc(CondNE, cursor)
	g.genValue()
	a.OpImm(Add, RBX, 8, true)
	a.Store(RDI, ncIP, RBX)
	g.genWrap(true)
	a.Bind(cursor)
	g.decB(RSI)
	a.LoadIdx(R9, R12, RSI, 1, 0)
	a.MovRR32(RSI, R9)
	g.refToPtr(RSI, RSI, RDX)
	a.Load(RSI, RSI, offExoticExtern)
	a.Load(RSI, RSI, offESData+8)
	a.MovImm(RCX, 1)
	a.Store8(RSI, off("iterObject.st")+off("iterState.done"), RCX)
	a.Store8(RSI, off("iterObject.st")+off("iterState.released"), RCX)
	g.immSC(RCX)
	a.LeaIdx(RBX, RBX, RCX, 8, 8)
	g.dispatch()
}

// genOfStep puts in dst the *generator of the top frame, a step genStep
// entered: next's frame's this (the Go frame below the generator's), whose
// ExternSlot holds *generator. tmp must differ from dst and RDI.
func (g *nativeGen) genOfStep(dst, tmp Reg) {
	a := g.a
	a.Load(dst, RDI, ncNF)
	a.Load(dst, dst, offFThis-sizeFrame)
	a.MovRR32(dst, dst)
	g.refToPtr(dst, dst, tmp)
	a.Load(dst, dst, offExoticExtern)
	a.Load(dst, dst, offESData+8)
}

// genPop pops a step genStep entered, the top frame: next's frame and the
// generator's, the depth one less, and its caller, RBX its iter_next or
// its call of next() and R12 its window, the top frame again
// (callerState).
func (g *nativeGen) genPop() {
	a := g.a
	a.Load(R9, RDI, ncRT)
	a.Load(RCX, R9, offRtFrameDepth)
	a.OpImm(Sub, RCX, 2, true)
	a.Store(R9, offRtFrameDepth, RCX)
	a.Load(RCX, RDI, ncDepth)
	a.OpImm(Sub, RCX, 1, true)
	a.Store(RDI, ncDepth, RCX)
	a.CmpMem(RCX, RDI, ncFramed, true)
	frOK := a.NewLabel()
	a.Jcc(CondGE, frOK)
	a.Store(RDI, ncFramed, RCX)
	a.Bind(frOK)
	a.StoreImm(RDI, ncTopOK, 0)
	a.MovRR(R8, R12)
	a.Load(RBX, R8, recPC)
	a.Load(R12, R8, recBase)
	g.callerState()
}

// genValue stores the 8-byte Value of a step in scr(sV0) in the register
// of its caller's instruction at RBX it goes to: B of a call of next(), A
// of iter_next.
func (g *nativeGen) genValue() {
	a := g.a
	b, have := a.NewLabel(), a.NewLabel()
	a.Load(RAX, RBX, 0)
	a.MovZX8(RCX, RAX)
	a.OpImm(Cmp, RCX, int32(bytecode.RCallMW), false)
	a.Jcc(CondE, b)
	g.decA(RDX)
	a.Jmp(have)
	a.Bind(b)
	g.decB(RDX)
	a.Bind(have)
	a.Load(RCX, RDI, scr(sV0))
	a.StoreIdx(R12, RDX, 1, 0, RCX)
}
