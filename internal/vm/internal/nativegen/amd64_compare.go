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
// operand -- of a shape its caches name, by the method they say
// (cmpConvert) -- by a native Call of it (jitCall): a frame of the handlers' pushed past the level's, as jitIn
// pushes a call's, its record returning to jitBack, which goes on here,
// past the call; a number the operand's from then on. Two numbers it
// compares, the boolean to the call's keep cell, and goes on in the code.
// An operator whose site met an object (abi.GoCallOperate) comes here too:
// two numbers it adds, subtracts and the rest (cmpArith; ir.Form), the number to the
// keep cell. Anything else it leaves to Go (the native context's jitCmpGo, vm's
// jitCompareRestGo) with what it did: the operands it made numbers, and,
// past a method that answered anything else, that answer in the keep cell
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
	// Its caches.
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInCmpSt)
	a.CmpMemImm8(RCX, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)), 0)
	a.Jcc(CondE, toGo)
	deep, shallow := a.NewLabel(), a.NewLabel()
	g.cmpLeafRoom(deep)
	a.Bind(shallow)
	// Each operand a number, an object or a primitive that is no symbol,
	// whose conversion throws; a loose equality's neither undefined nor
	// null, which equal no object converted, nor both objects, which Go
	// compares as they are.
	objs := RSI
	a.Op(Xor, objs, objs, false)
	a.Load(RDX, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.ShiftImm(Shr, RDX, uint8(abi.GoOpIndexShift), true)
	a.MovZX8(RDX, RDX)
	for i := range 2 {
		num, prim, next := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Load(R8, RDI, abi.OffGoArgs+16*int32(i))
		a.CmpMem(R8, R10, ncObjBits, true)
		a.Jcc(CondNE, num)
		a.OpImm(Add, objs, 1, false)
		a.Jmp(next)
		a.Bind(num)
		g.cmpNumber(R8, R9, prim)
		a.Jmp(next)
		a.Bind(prim)
		if i == 0 {
			g.cmpFreeze()
		}
		a.MovImm(R9, tagBase|uint64(KindSymbol))
		a.Op(Cmp, R8, R9, true)
		a.Jcc(CondE, toGo)
		a.OpImm(Cmp, RDX, int32(ir.Eq), false)
		a.Jcc(CondNE, next)
		a.CmpMem(R8, R10, ncUndef, true)
		a.Jcc(CondE, toGo)
		a.MovImm(R9, tagBase|uint64(KindNull))
		a.Op(Cmp, R8, R9, true)
		a.Jcc(CondE, toGo)
		a.Bind(next)
	}
	notEq := a.NewLabel()
	a.OpImm(Cmp, RDX, int32(ir.Eq), false)
	a.Jcc(CondNE, notEq)
	a.OpImm(Cmp, objs, 2, false)
	a.Jcc(CondE, toGo)
	a.Bind(notEq)
	// Each object operand converted by its method, in order.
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
	// Two numbers: compared or operated on, the answer to the call's keep
	// cell.
	g.cmpNumbers(toGo)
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

// cmpFreeze has a string on the left, R8 the operand's word, that an append
// owns (building) no longer grown in place, as Runtime.add leaves it, where
// the operand on the right is an object: what converts that one may append
// to the binding the string was read from. Its flag is a byte of no pointer,
// written where it is set (str_freeze). It uses R9 and R11.
func (g *nativeGen) cmpFreeze() {
	a := g.a
	frozen := a.NewLabel()
	a.MovImm(R9, tagBase|uint64(KindString))
	a.Op(Cmp, R8, R9, true)
	a.Jcc(CondNE, frozen)
	a.Load(R9, RDI, abi.OffGoArgs+16)
	a.CmpMem(R9, R10, ncObjBits, true)
	a.Jcc(CondNE, frozen)
	a.Load(R9, RDI, abi.OffGoArgs+8)
	a.TestMem8(R9, offStrBuilding, 0xff)
	a.Jcc(CondE, frozen)
	a.Op(Xor, R11, R11, false)
	a.Store8(R9, offStrBuilding, R11)
	a.Bind(frozen)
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
// jitCmpOperand), by the method Go learned objects of it convert by
// (jitCmpWay) -- the function Symbol.toPrimitive finds, given the
// operator's hint; with no Symbol.toPrimitive on its chain, the one valueOf
// finds; and, where that is Object.prototype's own valueOf, which answers
// the object, the one toString does; and of a Date whose two are the
// realm's own, its time value, no method called -- each a data property
// (cmpHolder),
// a function's, called by the native Call (jitCall) with the operand its
// this. A leaf's answer from its code -- a constant, a parameter,
// undefined, or an own data property of the operand where the callee's
// cache names its shape -- is read with no frame, the frame it would have
// within the limit (cmpLeafRoom); one with a frame is made past the frames
// of the callees the level's code inlined (jitCall). A number the answer, the operand's;
// anything else Go's, past the call. Anything refused, before the call, to fail.
func (g *nativeGen) cmpConvert(i int, fail Label) {
	a := g.a
	at := off("jitCmpCache.op0")
	if i == 1 {
		at = off("jitCmpCache.op1")
	}
	sym, val, str := at+off("jitCmpOperand.sym"), at+off("jitCmpOperand.val"), at+off("jitCmpOperand.str")
	a.Load(RSI, RDI, abi.OffGoArgs+16*int32(i)+8)
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(R11, RCX, abi.OffInCmpSt)
	a.Load(R11, R11, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)))
	a.Load(R8, RSI, off("Object.shape"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	// No Symbol.toPrimitive: the chain's cell valid.
	absent := func() {
		a.CmpMem(R8, R11, sym+off("propCache.shape"), true)
		a.Jcc(CondNE, fail)
		a.Load(R9, R11, sym+off("propCache.cell"))
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, fail)
		a.CmpMemImm8(R9, off("protoCell.valid"), 0)
		a.Jcc(CondE, fail)
	}
	other, more, toString, call := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	got, date := a.NewLabel(), a.NewLabel()
	if jitCmpConst("jitCmpValueOf") != 0 {
		panic("nativegen: jitCmpValueOf is not 0")
	}
	a.TestMem8(R11, at+off("jitCmpOperand.way"), 0xff)
	a.Jcc(CondNE, other)
	a.StoreImm(RCX, abi.OffInCmpWay, 0)
	absent()
	g.cmpHolder(val, fail)
	a.Jmp(call)
	a.Bind(other)
	a.LoadU8(RDX, R11, at+off("jitCmpOperand.way"))
	a.Store(RCX, abi.OffInCmpWay, RDX)
	a.OpImm(Cmp, RDX, jitCmpConst("jitCmpToPrimitive"), false)
	a.Jcc(CondNE, more)
	g.cmpHolder(sym, fail)
	a.Jmp(call)
	// A Date's, its class's Symbol.toPrimitive and valueOf: its time value.
	a.Bind(more)
	a.OpImm(Cmp, RDX, jitCmpConst("jitCmpDate"), false)
	a.Jcc(CondNE, toString)
	for _, m := range []struct {
		c  int32
		fn string
	}{{sym, "toPrim"}, {val, "method"}} {
		g.cmpHolder(m.c, fail)
		a.Load(R8, RCX, 8)
		a.CmpMem(R8, R11, at+off("jitCmpOperand."+m.fn), true)
		a.Jcc(CondNE, fail)
		a.Load(R8, RSI, off("Object.shape"))
	}
	a.LoadU8(RDX, RSI, offObjClass)
	a.OpImm(Cmp, RDX, int32(ClassDate), false)
	a.Jcc(CondNE, fail)
	a.LoadU16(RDX, RSI, offObjFlags)
	a.OpImm(And, RDX, int32(objHasExt|objHasData), false)
	a.OpImm(Cmp, RDX, int32(objHasExt), false)
	a.Jcc(CondNE, fail)
	a.Load(R9, RSI, off("dateObject.d"))
	a.MovQToX(0, R9)
	a.SSEOp(UcomiSD, 0, 0)
	a.Jcc(CondNP, date)
	a.Load(R9, R10, ncNaN)
	a.Bind(date)
	a.Jmp(got)
	// Object.prototype.valueOf, then toString's.
	a.Bind(toString)
	absent()
	g.cmpHolder(val, fail)
	a.Load(R8, RCX, 8)
	a.CmpMem(R8, R11, off("jitCmpCache.valueOf"), true)
	a.Jcc(CondNE, fail)
	a.Load(R8, RSI, off("Object.shape"))
	g.cmpHolder(str, fail)
	a.Bind(call)
	cont, leaf, getter, leafVal := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.jitCall(jitCallSpec{
		desc:  abi.OffInCmpSt,
		recv:  abi.OffGoArgs + 16*int32(i),
		stage: abi.OffInCmpStage, stageAs: int32(i + 1),
		way: abi.OffInCmpWay, arg: off("jitCmpCache.hint"),
		count: off("jitState.jitCmpCalls"),
		check: true,
	}, cont, leaf, getter, fail)
	// A leaf (jitCall's leaf, R9 its register code): a constant's value the
	// operand's with no frame; a parameter's, undefined, Go's, which calling
	// it again cannot tell.
	a.Bind(leaf)
	a.Jcc(CondE, fail)
	a.Load(RSI, R9, offRCLeafVal+8)
	a.Load(R9, R9, offRCLeafVal)
	a.Bind(leafVal)
	prim := a.NewLabel()
	g.cmpNumber(R9, RDX, prim)
	a.Jmp(got)
	// Another primitive's, which its function or the operand holds: Go's to
	// finish with, but where the other operand converts after it, which may
	// let go of it, or it is a symbol, which throws first.
	a.Bind(prim)
	a.CmpMem(R9, R10, ncObjBits, true)
	a.Jcc(CondE, fail)
	a.MovImm(RDX, tagBase|uint64(KindSymbol))
	a.Op(Cmp, R9, RDX, true)
	a.Jcc(CondE, fail)
	if i == 0 {
		a.Load(RDX, RDI, abi.OffGoArgs+16)
		a.CmpMem(RDX, R10, ncObjBits, true)
		a.Jcc(CondE, fail)
	}
	a.Store(RDI, abi.OffGoArgs+16*int32(i), R9)
	a.Store(RDI, abi.OffGoArgs+16*int32(i)+8, RSI)
	a.Jmp(fail)
	// `return this.k`: k the operand's own, by the callee's own cache.
	a.Bind(getter)
	a.Load(R8, R8, offCCIC)
	a.OpImm(And, RDX, 0xffff, false)
	a.MovImm(R9, uint64(size("propCache")))
	a.Imul(RDX, R9)
	a.Op(Add, R8, RDX, true)
	a.Load(RSI, RDI, abi.OffGoArgs+16*int32(i)+8)
	a.Load(RDX, R8, off("propCache.ownShape"))
	a.CmpMem(RDX, RSI, offObjShape, true)
	a.Jcc(CondNE, fail)
	a.LoadS32(RDX, R8, off("propCache.idx"))
	a.ShiftImm(Shl, RDX, 4, true)
	a.AddMem(RDX, RSI, off("Object.valp"))
	a.Load(R9, RDX, 0)
	a.Load(RSI, RDX, 8)
	a.Jmp(leafVal)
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
	a.Bind(got)
	a.Store(RDI, abi.OffGoArgs+16*int32(i), R9)
	a.StoreImm(RDI, abi.OffGoArgs+16*int32(i)+8, 0)
	a.Load(RAX, RDI, abi.OffGoSite)
	a.Store(RDI, abi.OffGoResume, RAX)
}

// cmpHolder finds in RCX the address of the Value the object RSI has by
// the cache at c past R11, the comparison's caches, a data property of its
// own, a prototype's or two's of its layout's, or the holder's its chain's
// cell names (propCache.holder); to fail where the cache is of another
// shape than the object's, R8, or the chain has changed. It uses RDX, R8 and
// R9.
func (g *nativeGen) cmpHolder(c int32, fail Label) {
	a := g.a
	pc := func(f string) int32 { return c + off("propCache."+f) }
	noCell, proto1, have := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpMem(R8, R11, pc("shape"), true)
	a.Jcc(CondNE, fail)
	a.Load(R9, R11, pc("cell"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, noCell)
	a.CmpMemImm8(R9, off("protoCell.valid"), 0)
	a.Jcc(CondE, fail)
	a.Load(RDX, R11, pc("p2"))
	a.Jmp(have)
	a.Bind(noCell)
	a.Load(RDX, R11, pc("p1"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondNE, proto1)
	a.MovRR(RDX, RSI)
	a.Jmp(have)
	a.Bind(proto1)
	a.Load(R9, RDX, off("Object.shape"))
	a.CmpMem(R9, R11, pc("s1"), true)
	a.Jcc(CondNE, fail)
	a.Load(R9, R11, pc("p2"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, have)
	a.Load(R8, R9, off("Object.shape"))
	a.CmpMem(R8, R11, pc("s2"), true)
	a.Jcc(CondNE, fail)
	a.MovRR(RDX, R9)
	a.Bind(have)
	a.Load(RCX, RDX, off("Object.valp"))
	a.LoadS32(R8, R11, pc("idx"))
	a.ShiftImm(Shl, R8, 4, true)
	a.Op(Add, RCX, R8, true)
}

// cmpLeafRoom goes on where a method the comparison answers with no frame
// -- a leaf from its code, a Date's own -- may have the frame it would have,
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
// operator, or makes another operator of them (cmpArith; toGo what it does
// not), RDI the level's context and R10 its native context: the boolean or
// the number to the call's keep cell -- its pointer word cleared through the
// barrier while the collector marks, in the handlers' state -- the call
// taken as Go's would be (GoLast), and on in the code where it goes on.
func (g *nativeGen) cmpNumbers(toGo Label) {
	a := g.a
	yes, no, store, unordered := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	arith, bits, lt, eq := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadSD(0, RDI, abi.OffGoArgs)
	a.LoadSD(1, RDI, abi.OffGoArgs+16)
	a.Load(RCX, RDI, abi.OffIn)
	a.Load(RCX, RCX, abi.OffInCmpSt)
	a.Load(RDX, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.ShiftImm(Shr, RDX, uint8(abi.GoOpIndexShift), true)
	a.MovZX8(RDX, RDX)
	// The operators in order: the arithmetic ones, Lt, Le, Gt, Ge, Eq, the
	// bitwise ones and the shifts.
	a.OpImm(Cmp, RDX, int32(ir.Lt), false)
	a.Jcc(CondB, arith)
	a.Jcc(CondE, lt)
	a.OpImm(Cmp, RDX, int32(ir.Eq), false)
	a.Jcc(CondA, bits)
	a.Jcc(CondE, eq)
	for _, c := range []struct {
		op       ir.Operator
		dst, src XReg
		cond     Cond
	}{
		// a < b is b > a, a <= b b >= a; an unordered pair sets CF, which
		// neither A nor AE holds for.
		{ir.Le, 1, 0, CondAE}, {ir.Gt, 0, 1, CondA}, {ir.Ge, 0, 1, CondAE}, {ir.Lt, 1, 0, CondA},
	} {
		next := a.NewLabel()
		switch c.op {
		case ir.Le, ir.Gt:
			a.OpImm(Cmp, RDX, int32(c.op), false)
			a.Jcc(CondNE, next)
		case ir.Lt:
			a.Bind(lt)
		}
		a.SSEOp(UcomiSD, c.dst, c.src)
		a.Jcc(c.cond, yes)
		a.Jcc(CondP, unordered)
		a.Jmp(no)
		a.Bind(next)
	}
	// A loose equality: equal and ordered.
	a.Bind(eq)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondP, unordered)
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
	// A NaN, or a primitive that is no number, whose word is one's.
	a.Bind(unordered)
	g.cmpBothNumbers(toGo)
	a.Jmp(no)
	g.cmpArith(arith, bits, toGo)
	// The answer | 0 (ir.FormInt32), of a number past 64 bits' integers
	// Go's.
	a.LoadU8(RDX, RCX, int32(unsafe.Offsetof(abi.GoCallState{}.Op))+abi.GoOpFormShift/8)
	a.OpImm(Cmp, RDX, int32(ir.FormInt32), false)
	a.Jcc(CondNE, store)
	a.MovQToX(0, R9)
	a.MovImm(R8, 1<<63)
	a.Cvttsd2si(R9, 0)
	a.Op(Cmp, R9, R8, true)
	far, near := a.NewLabel(), a.NewLabel()
	a.Jcc(CondE, far)
	a.Bind(near)
	a.Movsxd(R9, R9)
	a.Cvtsi2sd(0, R9, true)
	a.MovQFromX(R9, 0)
	a.Jmp(store)
	// A NaN's integer is 0.
	a.Bind(far)
	a.SSEOp(UcomiSD, 0, 0)
	a.Jcc(CondNP, toGo)
	a.Op(Xor, R9, R9, false)
	a.Jmp(near)
}

// cmpBothNumbers goes on where both operands in GoArgs are numbers, to
// fail where one is another primitive, whose word, a NaN's, had made the
// answer of the two one: what is left of the comparison or the operator is
// Go's. It uses R8 and R9.
func (g *nativeGen) cmpBothNumbers(fail Label) {
	a := g.a
	for i := range 2 {
		a.Load(R8, RDI, abi.OffGoArgs+16*int32(i))
		g.cmpNumber(R8, R9, fail)
	}
}

// cmpArith makes in R9 the number the operator in RDX has of the numbers in
// X0 and X1, R10 the native context: a sum, a difference, a product or a
// quotient, a NaN the canonical one; or a bitwise operator's or a shift's
// of integers of 64 bits, a NaN's 0: entered at arith for the first, at bits
// for the others. A remainder, a power and a number past 64 bits' integers
// are Go's, at toGo. RCX, the call's description, stays; it uses R8 and R11.
func (g *nativeGen) cmpArith(arith, bits, toGo Label) {
	a := g.a
	num, done := a.NewLabel(), a.NewLabel()
	a.Bind(arith)
	for _, c := range []struct {
		op  ir.Operator
		sse SSE
	}{{ir.Add, AddSD}, {ir.Sub, SubSD}, {ir.Mul, MulSD}, {ir.Div, DivSD}} {
		next := a.NewLabel()
		if c.op != ir.Div {
			a.OpImm(Cmp, RDX, int32(c.op), false)
			a.Jcc(CondNE, next)
		}
		a.SSEOp(c.sse, 0, 1)
		if c.op != ir.Div {
			a.Jmp(num)
		}
		a.Bind(next)
	}
	a.Bind(num)
	a.MovQFromX(R9, 0)
	a.SSEOp(UcomiSD, 0, 0)
	a.Jcc(CondNP, done)
	g.cmpBothNumbers(toGo)
	a.Load(R9, R10, ncNaN)
	a.Jmp(done)
	// An operand that is no number, a NaN's word, has no such integer; a
	// NaN's is 0.
	a.Bind(bits)
	a.MovImm(R8, 1<<63)
	ints := [2]Reg{R9, R11}
	var far, near [2]Label
	for i, x := range ints {
		far[i], near[i] = a.NewLabel(), a.NewLabel()
		a.Cvttsd2si(x, XReg(i))
		a.Op(Cmp, x, R8, true)
		a.Jcc(CondE, far[i])
		a.Bind(near[i])
	}
	// The count of a shift in CL, the description kept in R8.
	a.MovRR(R8, RCX)
	a.MovRR(RCX, R11)
	signed, unsigned := a.NewLabel(), a.NewLabel()
	for _, c := range []struct {
		op   ir.Operator
		emit func()
	}{
		{ir.BitAnd, func() { a.Op(And, R9, RCX, false) }},
		{ir.BitOr, func() { a.Op(Or, R9, RCX, false) }},
		{ir.BitXor, func() { a.Op(Xor, R9, RCX, false) }},
		{ir.Shl, func() { a.ShiftCL(Shl, R9, false) }},
		{ir.Shr, func() { a.ShiftCL(Sar, R9, false) }},
		{ir.UShr, func() { a.ShiftCL(Shr, R9, false) }},
	} {
		next := a.NewLabel()
		a.OpImm(Cmp, RDX, int32(c.op), false)
		a.Jcc(CondNE, next)
		c.emit()
		if c.op == ir.UShr {
			a.Jmp(unsigned)
		} else {
			a.Jmp(signed)
		}
		a.Bind(next)
	}
	a.MovRR(RCX, R8)
	a.Jmp(toGo)
	for i, x := range ints {
		a.Bind(far[i])
		a.SSEOp(UcomiSD, XReg(i), XReg(i))
		a.Jcc(CondNP, toGo)
		a.Load(R11, RDI, abi.OffGoArgs+16*int32(i))
		g.cmpNumber(R11, R8, toGo)
		a.MovImm(R8, 1<<63)
		a.Op(Xor, x, x, false)
		a.Jmp(near[i])
	}
	a.Bind(signed)
	a.Movsxd(R9, R9)
	a.Bind(unsigned)
	// The 32-bit shift cleared R9's upper half: converted as the 64-bit
	// integer it is.
	a.Cvtsi2sd(0, R9, true)
	a.MovQFromX(R9, 0)
	a.MovRR(RCX, R8)
	a.Bind(done)
}
