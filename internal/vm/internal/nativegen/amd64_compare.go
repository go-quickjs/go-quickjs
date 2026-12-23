package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// jitCompare is the native comparison (vm's jit_gostub.go, jitCmpCache): a
// branch's comparison that may run script, which the optimizing tier's
// code makes through its routine (abi.GoStubCompare) and which that
// routine sends here where the level has a native context (vm's
// jitCompareStub): RDI the level's context, RCX the comparison's
// description, RAX where its code goes on, its operands in GoArgs. As
// V8's LessThan builtin converts an object operand by its valueOf, called
// through the Call builtin on the same stack, it converts each object
// operand -- of a shape its caches name, no Symbol.toPrimitive on its
// chain, valueOf a function's -- by a native Call of its valueOf
// (jitCall): a frame of the handlers' pushed past the level's, as jitIn
// pushes a call's, its record returning to jitBack, which goes on here,
// past the call; a number the operand's from then on. Two numbers it
// compares, the boolean to the call's keep cell, and goes on in the code.
// Anything else it leaves to Go (the native context's jitCmpGo, vm's
// jitCompareRestGo) with what it did: the operands it made numbers, and,
// past a valueOf that answered anything else, that answer in the keep cell
// and its operand in the native context's jitCmpStage. Laid at the
// block's end, after jitIn's own routines, so that it moves nothing.
func (g *nativeGen) jitCompare() {
	a := g.a
	toGo, toGoEarly := a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(g.cmpL)
	a.Load(R11, RDI, abi.OffIn)
	a.Store(R11, abi.OffInCmpSt, RCX)
	a.Store(RDI, abi.OffGoSite, RAX)
	a.Store(RDI, abi.OffGoResume, RAX)
	a.StoreImm(R11, abi.OffInLive, 1)
	a.StoreImm(R11, abi.OffInSnap, 0)
	a.StoreImm(R11, abi.OffInCmpStage, 0)
	// The native context of the loop that runs the level, R10, its level
	// this (jitTake): what a comparison that calls no valueOf with a frame
	// needs; one that does checks the level may call by the handlers
	// (jitLevel) at that call.
	g.jitTake(toGoEarly)
	// A comparison of the level's own code, with its caches.
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInCmpSt)
	a.CmpMemImm8(RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Inline)), 0)
	a.Jcc(CondNE, toGo)
	a.CmpMemImm8(RCX, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)), 0)
	a.Jcc(CondE, toGo)
	deep, shallow := a.NewLabel(), a.NewLabel()
	g.cmpLeafRoom(deep)
	a.Bind(shallow)
	// Each operand a number or an object; a loose equality's not both
	// objects, which Go compares as they are.
	objs := RSI
	a.Op(Xor, objs, objs, false)
	for i := range 2 {
		num, next := a.NewLabel(), a.NewLabel()
		a.Load(R8, RDI, abi.OffGoArgs+16*int32(i))
		a.CmpMem(R8, R10, ncObjBits, true)
		a.Jcc(CondNE, num)
		a.OpImm(Add, objs, 1, false)
		a.Jmp(next)
		a.Bind(num)
		g.cmpNumber(R8, R9, toGo)
		a.Bind(next)
	}
	notEq := a.NewLabel()
	a.Load(RDX, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.ShiftImm(Shr, RDX, uint8(abi.GoOpIndexShift), true)
	a.MovZX8(RDX, RDX)
	for _, op := range []ir.Operator{ir.Lt, ir.Le, ir.Gt, ir.Ge} {
		a.OpImm(Cmp, RDX, int32(op), false)
		a.Jcc(CondE, notEq)
	}
	a.OpImm(Cmp, objs, 2, false)
	a.Jcc(CondE, toGo)
	a.Bind(notEq)
	// Each object operand converted by its valueOf, in order.
	for i := range 2 {
		conv := a.NewLabel()
		done := a.NewLabel()
		a.Load(R8, RDI, abi.OffGoArgs+16*int32(i))
		a.CmpMem(R8, R10, ncObjBits, true)
		a.Jcc(CondE, conv)
		a.Jmp(done)
		a.Bind(conv)
		g.cmpConvert(i, toGo)
		a.Bind(done)
	}
	// Two numbers: compared, the boolean to the call's keep cell.
	g.cmpNumbers()
	// What it does not make, Go's: RDI the level's context, RCX the
	// description and RAX where the code goes on, as the routine came, the
	// native context's level put back where jitLevel took it.
	a.Bind(toGo)
	g.jitUnlevel()
	a.Bind(toGoEarly)
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInCmpSt)
	a.Load(RAX, RDI, abi.OffGoSite)
	a.Load(R9, RDI, abi.OffRegion)
	a.JmpMem(R9, off("jitState.inCmpGo"))
	a.Bind(deep)
	g.cmpDeep(shallow, toGo)
}

// jitTake is the native comparison's taking of the native context of the
// loop that runs the level whose context RDI is, failEarly where there is
// none or the level is one the bridge entered (jitLevel's first checks),
// nothing written: R10 the native context, its level this one, the one
// before kept in the level's InPrevNL, which jitUnlevel puts back. A
// comparison whose operands' valueOf are leaves calls nothing with a
// frame and needs no more of the level; one that calls a valueOf with a
// frame checks the level as jitIn does (jitLevel) at the call. It uses R8,
// R9 and R11.
func (g *nativeGen) jitTake(failEarly Label) {
	a := g.a
	a.Load(R9, RDI, abi.OffRegion)
	a.Load(R10, R9, off("jitState.inNC"))
	a.Op(Test, R10, R10, true)
	a.Jcc(CondE, failEarly)
	a.CmpMemImm8(R9, off("jitState.bridged"), 0)
	a.Jcc(CondNE, failEarly)
	a.Load(R11, RDI, abi.OffIn)
	a.Store(R11, abi.OffInNC, R10)
	a.StoreImm(R11, abi.OffInFramed, 0)
	a.Load(R8, R10, off("nativeCtx.jitL"))
	a.Store(R11, abi.OffInPrevNL, R8)
	a.Store(R10, off("nativeCtx.jitL"), RDI)
}

// cmpNumber goes on past it where x, a Value's number word, is a number's,
// to fail where not: a tag lies at or above tagBase, the context's (R10's
// native context's), whose low bit, the barrier's flag, no number reaches.
func (g *nativeGen) cmpNumber(x, t Reg, fail Label) {
	a := g.a
	a.Load(t, R10, ncTagBase)
	a.OpImm(And, t, -2, true)
	a.Op(Cmp, x, t, true)
	a.Jcc(CondAE, fail)
}

// cmpConvert converts operand i, an object, RDI the level's context and
// R10 its native context: of the shape its caches name (vm's
// jitCmpCache), with no Symbol.toPrimitive on its chain (sym, an entry of
// a chain's cell and absentHolder) and valueOf a data property (val, read
// where propCache.holder finds it), a function's, called by the native
// Call (jitCall) with the operand its this, no arguments. A leaf's answer
// from its code -- a constant, or a parameter, undefined -- is read with no
// frame, the frame it would have within the limit (cmpLeafRoom). A number
// the answer, the operand's; anything else Go's, past the call. Anything
// refused, before the call, to fail.
func (g *nativeGen) cmpConvert(i int, fail Label) {
	a := g.a
	sym, val := off("jitCmpCache.sym0"), off("jitCmpCache.val0")
	if i == 1 {
		sym, val = off("jitCmpCache.sym1"), off("jitCmpCache.val1")
	}
	pc := func(c int32, f string) int32 { return c + off("propCache."+f) }
	noCell, proto1, haveH := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(RSI, RDI, abi.OffGoArgs+16*int32(i)+8)
	a.Load(R8, RSI, off("Object.shape"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInCmpSt)
	a.Load(R11, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)))
	// No Symbol.toPrimitive: the chain's cell valid.
	a.CmpMem(R8, R11, pc(sym, "shape"), true)
	a.Jcc(CondNE, fail)
	a.Load(R9, R11, pc(sym, "cell"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, fail)
	a.CmpMemImm8(R9, off("protoCell.valid"), 0)
	a.Jcc(CondE, fail)
	// valueOf's holder: the object, a prototype or two of its layout's,
	// or the one its chain's cell names.
	a.CmpMem(R8, R11, pc(val, "shape"), true)
	a.Jcc(CondNE, fail)
	a.Load(R9, R11, pc(val, "cell"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, noCell)
	a.CmpMemImm8(R9, off("protoCell.valid"), 0)
	a.Jcc(CondE, fail)
	a.Load(RDX, R11, pc(val, "p2"))
	a.Jmp(haveH)
	a.Bind(noCell)
	a.Load(RDX, R11, pc(val, "p1"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondNE, proto1)
	a.MovRR(RDX, RSI)
	a.Jmp(haveH)
	a.Bind(proto1)
	a.Load(R9, RDX, off("Object.shape"))
	a.CmpMem(R9, R11, pc(val, "s1"), true)
	a.Jcc(CondNE, fail)
	a.Load(R9, R11, pc(val, "p2"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, haveH)
	a.Load(R8, R9, off("Object.shape"))
	a.CmpMem(R8, R11, pc(val, "s2"), true)
	a.Jcc(CondNE, fail)
	a.MovRR(RDX, R9)
	a.Bind(haveH)
	// The method's Value: RCX its address.
	a.Load(RCX, RDX, off("Object.valp"))
	a.LoadS32(R8, R11, pc(val, "idx"))
	a.ShiftImm(Shl, R8, 4, true)
	a.Op(Add, RCX, R8, true)
	cont, gotNum, leaf := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.jitCall(jitCallSpec{
		desc:  abi.OffInCmpSt,
		recv:  abi.OffGoArgs + 16*int32(i),
		stage: abi.OffInCmpStage, stageAs: int32(i + 1),
		count: off("jitState.jitCmpCalls"),
		check: true,
	}, cont, leaf, fail)
	// A leaf (jitCall's leaf, R9 its register code): a constant's value, a
	// number, the operand's with no frame; a parameter's, undefined, and
	// any other constant Go's, which calling it again cannot tell.
	a.Bind(leaf)
	a.Jcc(CondE, fail)
	a.Load(R8, R9, offRCLeafVal)
	g.cmpNumber(R8, RDX, fail)
	a.MovRR(R9, R8)
	a.Jmp(gotNum)
	// On past the call, RDI the level's context: its answer in the call's
	// keep cell; a number the operand's, anything else Go's, the answer in
	// the cell and its operand in the native context's jitCmpStage.
	a.Bind(cont)
	// The native context's level this again, which jitBack gave back.
	g.jitRelevel()
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInCmpSt)
	a.Load(R8, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	a.ShiftImm(Shl, R8, 4, true)
	// The call's keep cell: the frame's slot Keep past the operands' first
	// (abi.Context.KeepAt).
	a.AddMem(R8, RDI, abi.OffStack)
	a.Load(R9, R8, 0)
	g.cmpNumber(R9, RDX, fail)
	a.Load(R8, RDI, abi.OffIn)
	a.StoreImm(R8, abi.OffInCmpStage, 0)
	a.Bind(gotNum)
	a.Store(RDI, abi.OffGoArgs+16*int32(i), R9)
	a.StoreImm(RDI, abi.OffGoArgs+16*int32(i)+8, 0)
	a.Load(RAX, RDI, abi.OffGoSite)
	a.Store(RDI, abi.OffGoResume, RAX)
}

// cmpLeafRoom goes on where a method the comparison answers with no frame
// -- a leaf from its code -- may have the frame it would have,
// to fail where that is at the frame limit, where the call throws. The code
// says so once, for all of a level's comparisons (GoCallState's Room 0: its
// start checked it, ssa's roomAtStart), the depth of a level being one
// while it lives; any other code's is asked here, out of line (cmpDeep).
// RCX is the comparison's description; it uses RSI.
func (g *nativeGen) cmpLeafRoom(deep Label) {
	a := g.a
	a.LoadU8(RSI, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Room)))
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondNE, deep)
}

// cmpDeep is cmpLeafRoom's question asked of the level, back to in where
// the frame is within the limit, to fail where not: the level RDI's depth
// the runtime's for the run's own level, its core's for a native callee's,
// as jitLevel finds it, and the description's Room past it. R10 is the
// native context; it uses RDX, RSI, R8 and R11.
func (g *nativeGen) cmpDeep(in, fail Label) {
	a := g.a
	have := a.NewLabel()
	a.Load(R8, R10, ncRT)
	a.Load(RDX, R8, offRtFrameDepth)
	g.ownWindow(RSI)
	a.Jcc(CondE, have)
	g.levelEndAt(R11, RSI, R8)
	a.Load(RDX, R11, coreNum)
	a.ShiftImm(Shr, RDX, abi.DepthShift, true)
	a.Bind(have)
	a.LoadU8(RSI, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Room)))
	a.Op(Add, RDX, RSI, true)
	a.CmpMem(RDX, R8, offRtMaxFrames, true)
	a.Jcc(CondL, in)
	a.Jmp(fail)
}

// cmpNumbers compares the two numbers in GoArgs by the comparison's
// operator, RDI the level's context and R10 its native context: the
// boolean to the call's keep cell -- its pointer word cleared through the
// barrier while the collector marks, in the handlers' state -- the call
// taken as Go's would be (GoLast), and on in the code where it goes on.
func (g *nativeGen) cmpNumbers() {
	a := g.a
	yes, no, store := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadSD(0, RDI, abi.OffGoArgs)
	a.LoadSD(1, RDI, abi.OffGoArgs+16)
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInCmpSt)
	a.Load(RDX, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.ShiftImm(Shr, RDX, uint8(abi.GoOpIndexShift), true)
	a.MovZX8(RDX, RDX)
	for _, c := range []struct {
		op       ir.Operator
		dst, src XReg
		cond     Cond
	}{
		// a < b is b > a, a <= b b >= a; an unordered pair sets CF, which
		// neither A nor AE holds for.
		{ir.Lt, 1, 0, CondA}, {ir.Le, 1, 0, CondAE}, {ir.Gt, 0, 1, CondA}, {ir.Ge, 0, 1, CondAE},
	} {
		next := a.NewLabel()
		a.OpImm(Cmp, RDX, int32(c.op), false)
		a.Jcc(CondNE, next)
		a.SSEOp(UcomiSD, c.dst, c.src)
		a.Jcc(c.cond, yes)
		a.Jmp(no)
		a.Bind(next)
	}
	// A loose equality: equal and ordered.
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondP, no)
	a.Jcc(CondE, yes)
	a.Bind(no)
	a.Load(R9, R10, ncFalse)
	a.Jmp(store)
	a.Bind(yes)
	a.Load(R9, R10, ncTrue)
	a.Bind(store)
	a.Load(R8, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	a.ShiftImm(Shl, R8, 4, true)
	a.AddMem(R8, RDI, abi.OffStack)
	a.Store(R8, 0, R9)
	a.Lea(RAX, R8, 8)
	// The pointer word: the handlers' state for the barrier, RDI the
	// native context, R10 the flag, RBX and R11 as it has them.
	a.MovRR(RDI, R10)
	g.tagRefresh()
	a.Load(RBX, RDI, ncIP)
	a.Load(R11, RDI, ncBudget)
	a.Op(Xor, RCX, RCX, false)
	g.ptrTo()
	a.Load(RAX, RDI, ncRT)
	a.Load(RAX, RAX, rtRel(off("Runtime.jit")))
	a.IncMem(RAX, off("jitState.jitCmps"))
	a.Load(RDI, RDI, off("nativeCtx.jitL"))
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInCmpSt)
	a.Store(RDI, abi.OffGoLast, RCX)
	a.StoreImm(RDI, abi.OffGoStatus, 0)
	g.jitUnlevel()
	a.JmpMem(RDI, abi.OffGoSite)
}
