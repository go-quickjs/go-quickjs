package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// jitTake is amd64's: x0 the level's context, which rK holds after it,
// rCtx the native context, r9 the jitState; it uses rT, rS and r8.
func (g *armGen) jitTake(failEarly Label) {
	a := g.a
	a.MovRR(rK, Reg(0))
	a.Load(r9, rK, abi.OffRegion)
	a.Load(rCtx, r9, off("jitState.inNC"))
	a.Cbz(rCtx, failEarly, true)
	a.Load(rT, r9, off("jitState.bridged"))
	a.Cbnz(rT, failEarly, true)
	a.Load(rS, rK, abi.OffIn)
	a.Store(rS, abi.OffInNC, rCtx)
	a.Store(rS, abi.OffInFramed, ZR)
	a.Load(r8, rCtx, off("nativeCtx.jitL"))
	a.Store(rS, abi.OffInPrevNL, r8)
	a.Store(rCtx, off("nativeCtx.jitL"), rK)
}

// jitCompare is amd64's (amd64_compare.go): x0 the level's context, x17
// (rK) the comparison's description and x15 where its code goes on, as
// vm's jitCompareStub came; rK holds the level's context and rCtx the
// native context while it runs. What it leaves to Go goes to the
// jitState's inCmpGo with x0, x17 and x15 as the routine came; R30, as
// native code left it, untouched.
func (g *armGen) jitCompare() {
	a := g.a
	toGo, toGoEarly := a.NewLabel(), a.NewLabel()
	a.Bind(g.cmpL)
	a.Load(r8, Reg(0), abi.OffIn)
	a.Store(r8, abi.OffInCmpSt, Reg(17))
	a.Store(Reg(0), abi.OffGoSite, Reg(15))
	a.Store(Reg(0), abi.OffGoResume, Reg(15))
	g.storeImm(r8, abi.OffInLive, 1)
	a.Store(r8, abi.OffInSnap, ZR)
	a.Store(r8, abi.OffInCmpStage, ZR)
	// The loop's native context taken, as amd64's (jitTake).
	g.jitTake(toGoEarly)
	a.Load(rC, rK, abi.OffIn)
	a.Load(rC, rC, abi.OffInCmpSt)
	a.Load(rT, rC, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)))
	a.Cbz(rT, toGo, true)
	deep, shallow := a.NewLabel(), a.NewLabel()
	g.cmpLeafRoom(deep)
	a.Bind(shallow)
	// Each operand a number, an object or a primitive that is no symbol; a
	// loose equality's neither undefined nor null, nor both objects.
	a.MovImm(rS, 0)
	a.Load(rD, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.Ubfx(rD, rD, uint8(abi.GoOpIndexShift), 8)
	for i := range 2 {
		num, prim, next := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Load(r8, rK, abi.OffGoArgs+16*int32(i))
		g.cmpObject(r8, r9, num)
		a.AddImm(rS, rS, 1, true)
		a.B(next)
		a.Bind(num)
		g.cmpNumber(r8, r9, prim)
		a.B(next)
		a.Bind(prim)
		g.cmpSymbol(r8, r9, rT, toGo)
		a.CmpImm(rD, int64(ir.Eq), true)
		a.BCond(NE, next)
		g.cmpMem(r8, rCtx, ncUndef)
		a.BCond(EQ, toGo)
		g.cmpMem(r8, rCtx, ncNull)
		a.BCond(EQ, toGo)
		a.Bind(next)
	}
	notEq := a.NewLabel()
	a.CmpImm(rD, int64(ir.Eq), true)
	a.BCond(NE, notEq)
	a.CmpImm(rS, 2, true)
	a.BCond(EQ, toGo)
	a.Bind(notEq)
	for i := range 2 {
		done := a.NewLabel()
		a.Load(r8, rK, abi.OffGoArgs+16*int32(i))
		g.cmpObject(r8, r9, done)
		g.cmpConvert(i, toGo)
		a.Bind(done)
	}
	g.cmpNumbers(toGo)
	// Go's: x0, x17 and x15 as the routine came, the native context's
	// level put back where jitLevel took it.
	a.Bind(toGo)
	a.MovRR(Reg(0), rK)
	g.jitUnlevel()
	a.Bind(toGoEarly)
	a.Load(r9, Reg(0), abi.OffRegion)
	a.Load(Reg(15), Reg(0), abi.OffGoSite)
	a.Load(rK, Reg(0), abi.OffIn)
	a.Load(rK, rK, abi.OffInCmpSt)
	a.Load(rJ, r9, off("jitState.inCmpGo"))
	a.Br(rJ)
	a.Bind(deep)
	g.cmpDeep(shallow, toGo)
}

// cmpObject is amd64's: on past it where the Value x is an object's, to no
// where not, t its scratch, rCtx the native context.
func (g *armGen) cmpObject(x, t Reg, no Label) {
	a := g.a
	a.Load(t, rCtx, ncObjBits)
	a.Op(Eor, t, x, t, true)
	a.ShiftImm(Lsr, t, t, 32, true)
	a.Cbnz(t, no, true)
}

// cmpSymbol is amd64's: to yes where the Value x is a symbol's; t and u its
// scratch.
func (g *armGen) cmpSymbol(x, t, u Reg, yes Label) {
	a := g.a
	a.ShiftImm(Lsr, t, x, 32, true)
	a.MovImm(u, symbolBits>>32)
	a.Cmp(t, u, true)
	a.BCond(EQ, yes)
}

// cmpShape is amd64's: in dst the record number of the shape of the object
// at o, to fail where it has none.
func (g *armGen) cmpShape(dst, o Reg) {
	a := g.a
	a.LoadU32(dst, o, offHdrAux32)
}

// cmpShapeIs is amd64's: on where the shape the cache names at m past base
// is of record number id, to fail where not or where it names none; t its
// scratch.
func (g *armGen) cmpShapeIs(id, base Reg, m int32, t Reg, fail Label) {
	a := g.a
	a.Load(t, base, m)
	a.Cbz(t, fail, true)
	a.LoadU32(t, t, offShapeRecordID)
	a.Cmp(id, t, false)
	a.BCond(NE, fail)
}

// cmpNumber is amd64's: on past it where x is a number's word, to fail
// where not, t its scratch, rCtx the native context.
func (g *armGen) cmpNumber(x, t Reg, fail Label) {
	a := g.a
	a.Load(t, rCtx, ncTagBase)
	a.AndImm(t, t, ^uint64(1), true)
	a.Cmp(x, t, true)
	a.BCond(HS, fail)
}

// cmpConvert is amd64's: operand i converted by its method (vm's
// jitCmpWay), rK the level's context and rCtx its native context; rJ holds
// the comparison's caches while they are read.
func (g *armGen) cmpConvert(i int, fail Label) {
	a := g.a
	at := off("jitCmpCache.op0")
	if i == 1 {
		at = off("jitCmpCache.op1")
	}
	sym, val, str := at+off("jitCmpOperand.sym"), at+off("jitCmpOperand.val"), at+off("jitCmpOperand.str")
	a.LoadU32(rS, rK, abi.OffGoArgs+16*int32(i))
	a.Cbz(rS, fail, false)
	g.refToPtr(rS, rS, r8)
	a.Load(rC, rK, abi.OffIn)
	a.Load(rJ, rC, abi.OffInCmpSt)
	a.Load(rJ, rJ, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)))
	a.LoadU8(rD, rJ, at+off("jitCmpOperand.way"))
	a.Store(rC, abi.OffInCmpWay, rD)
	// Its shape the one its caches are of, as amd64's.
	g.cmpShape(r8, rS)
	a.LoadU32(r9, rJ, sym+offPCShapeID)
	a.Cmp(r8, r9, false)
	a.BCond(NE, fail)
	absent := func() {
		a.Load(r9, rJ, sym+off("propCache.cell"))
		a.Cbz(r9, fail, true)
		a.LoadU8(rT, r9, offCellValid)
		a.Cbz(rT, fail, false)
	}
	other, more, toString, call := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	got := a.NewLabel()
	if jitCmpConst("jitCmpValueOf") != 0 {
		panic("nativegen: jitCmpValueOf is not 0")
	}
	a.Cbnz(rD, other, true)
	absent()
	g.cmpHolder(val, fail)
	a.B(call)
	a.Bind(other)
	a.CmpImm(rD, int64(jitCmpConst("jitCmpToPrimitive")), true)
	a.BCond(NE, more)
	g.cmpHolder(sym, fail)
	a.B(call)
	// A Date's, its class's Symbol.toPrimitive and valueOf, which one object
	// holds: its time value.
	a.Bind(more)
	a.CmpImm(rD, int64(jitCmpConst("jitCmpDate")), true)
	a.BCond(NE, toString)
	g.cmpHolderVals(sym, fail)
	for _, m := range []struct {
		c  int32
		fn string
	}{{sym, "toPrim"}, {val, "method"}} {
		a.LoadS32(r8, rJ, m.c+off("propCache.idx"))
		a.AddLsl(r8, rC, r8, 3)
		a.Load(r8, r8, 0)
		g.cmpMem(r8, rJ, at+off("jitCmpOperand."+m.fn))
		a.BCond(NE, fail)
	}
	a.LoadU8(rD, rS, offHdrKind)
	a.CmpImm(rD, int64(ClassDate), false)
	a.BCond(NE, fail)
	// The date is its payload, as amd64's.
	a.Load(rD, rS, offExoticExtern)
	a.Cbz(rD, fail, true)
	a.Load(rD, rD, offESData+8)
	a.LoadF(0, rD, 0)
	a.FMovFromF(r9, 0)
	a.B(got)
	// Object.prototype.valueOf, then toString's.
	a.Bind(toString)
	absent()
	g.cmpHolder(val, fail)
	a.Load(r8, rC, 0)
	g.cmpMem(r8, rJ, off("jitCmpCache.valueOf"))
	a.BCond(NE, fail)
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
	// A leaf, as amd64's: a constant's value, or an own property's, the
	// operand's.
	a.Bind(leaf)
	a.BCond(EQ, fail)
	a.Load(r9, r9, offRCLeafVal)
	a.Bind(leafVal)
	prim := a.NewLabel()
	g.cmpNumber(r9, rD, prim)
	a.B(got)
	a.Bind(prim)
	notObj := a.NewLabel()
	g.cmpObject(r9, rD, notObj)
	a.B(fail)
	a.Bind(notObj)
	g.cmpSymbol(r9, rD, rT, fail)
	if i == 0 {
		alone := a.NewLabel()
		a.Load(r8, rK, abi.OffGoArgs+16)
		g.cmpObject(r8, rD, alone)
		a.B(fail)
		a.Bind(alone)
	}
	a.Store(rK, abi.OffGoArgs+16*int32(i), r9)
	a.Store(rK, abi.OffGoArgs+16*int32(i)+8, ZR)
	a.B(fail)
	a.Bind(getter)
	a.Load(r8, r8, offCCIC)
	a.MovImm(rT, uint64(size("propCache")))
	a.Mul(rD, rD, rT)
	a.Op(Add, r8, r8, rD, true)
	a.LoadU32(rS, rK, abi.OffGoArgs+16*int32(i))
	g.refToPtr(rS, rS, rT)
	g.cmpShape(rD, rS)
	g.cmpShapeIs(rD, r8, off("propCache.ownShape"), r9, fail)
	a.LoadU32(rS, rS, offObjVals)
	a.Cbz(rS, fail, false)
	g.refToPtr(rS, rS, rT)
	a.LoadS32(rD, r8, off("propCache.idx"))
	a.AddLsl(rD, rS, rD, 3)
	a.Load(r9, rD, 0)
	a.B(leafVal)
	a.Bind(cont)
	// The native context's level this again, which jitBack gave back.
	g.jitRelevel()
	a.MovRR(rK, Reg(0))
	a.Load(rC, rK, abi.OffIn)
	a.Load(rC, rC, abi.OffInCmpSt)
	a.Load(r8, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	// As amd64's: the frame's slot Keep past the operands' first.
	a.Load(r9, rK, abi.OffStack)
	a.AddLsl(r8, r9, r8, 3)
	a.Load(r9, r8, 0)
	g.cmpNumber(r9, rD, fail)
	a.Load(rT, rK, abi.OffIn)
	a.Store(rT, abi.OffInCmpStage, ZR)
	a.Bind(got)
	a.Store(rK, abi.OffGoArgs+16*int32(i), r9)
	a.Store(rK, abi.OffGoArgs+16*int32(i)+8, ZR)
	a.Load(rT, rK, abi.OffGoSite)
	a.Store(rK, abi.OffGoResume, rT)
}

// cmpHolder is amd64's: in rC the address of the Value the object rS has by
// the cache at c past rJ, the comparison's caches. It uses rD, r8, r9 and
// rT.
func (g *armGen) cmpHolder(c int32, fail Label) {
	a := g.a
	g.cmpHolderVals(c, fail)
	a.LoadS32(r8, rJ, c+off("propCache.idx"))
	a.AddLsl(rC, rC, r8, 3)
}

// cmpHolderVals is amd64's: in rC the values of the object that holds what
// the cache at c finds.
func (g *armGen) cmpHolderVals(c int32, fail Label) {
	a := g.a
	pc := func(f string) int32 { return c + off("propCache."+f) }
	noCell, proto1, have := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(r9, rJ, pc("cell"))
	a.Cbz(r9, noCell, true)
	a.LoadU8(rT, r9, offCellValid)
	a.Cbz(rT, fail, false)
	a.LoadU32(rD, rJ, pc("p2"))
	a.Cbz(rD, fail, false)
	g.refToPtr(rD, rD, r9)
	a.B(have)
	a.Bind(noCell)
	a.LoadU32(rD, rJ, pc("p1"))
	a.Cbnz(rD, proto1, false)
	a.MovRR(rD, rS)
	a.B(have)
	a.Bind(proto1)
	g.refToPtr(rD, rD, r9)
	g.cmpShape(r8, rD)
	g.cmpShapeIs(r8, rJ, pc("s1"), r9, fail)
	a.LoadU32(r9, rJ, pc("p2"))
	a.Cbz(r9, have, false)
	g.refToPtr(rD, r9, r8)
	g.cmpShape(r8, rD)
	g.cmpShapeIs(r8, rJ, pc("s2"), r9, fail)
	a.Bind(have)
	a.LoadU32(rC, rD, offObjVals)
	a.Cbz(rC, fail, false)
	g.refToPtr(rC, rC, r8)
}

// cmpLeafRoom is amd64's: rC the comparison's description; it uses rT.
func (g *armGen) cmpLeafRoom(deep Label) {
	a := g.a
	a.LoadU8(rT, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Room)))
	a.Cbnz(rT, deep, false)
}

// cmpDeep is amd64's: rK the level's context, rCtx its native context, rC
// the comparison's description; it uses rD, rS, rT and r8.
func (g *armGen) cmpDeep(in, fail Label) {
	a := g.a
	have := a.NewLabel()
	a.Load(r8, rCtx, ncRT)
	a.Load(rD, r8, offRtFrameDepth)
	g.ownWindow(rS, rT)
	a.BCond(EQ, have)
	g.levelEndAt(rS, rT, r8)
	a.Load(rD, rS, coreNum)
	a.ShiftImm(Lsr, rD, rD, abi.DepthShift, true)
	a.Bind(have)
	a.LoadU8(rT, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Room)))
	a.Op(Add, rD, rD, rT, true)
	g.cmpMem(rD, r8, offRtMaxFrames)
	a.BCond(LT, in)
	a.B(fail)
}

// cmpNumbers is amd64's: rK the level's context, rCtx its native
// context.
func (g *armGen) cmpNumbers(toGo Label) {
	a := g.a
	yes, no, store, unordered := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	arith, bits, lt, eq := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadF(0, rK, abi.OffGoArgs)
	a.LoadF(1, rK, abi.OffGoArgs+16)
	a.Load(rC, rK, abi.OffIn)
	a.Load(rC, rC, abi.OffInCmpSt)
	a.Load(rD, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.Ubfx(rD, rD, uint8(abi.GoOpIndexShift), 8)
	// The operators in order, as amd64's.
	a.CmpImm(rD, int64(ir.Lt), true)
	a.BCond(LO, arith)
	a.BCond(EQ, lt)
	a.CmpImm(rD, int64(ir.Eq), true)
	a.BCond(HI, bits)
	a.BCond(EQ, eq)
	for _, c := range []struct {
		op   ir.Operator
		n, m FReg
		cond Cond
	}{
		// After FCMP an unordered pair is below and not equal, which
		// neither GT nor GE holds for.
		{ir.Le, 1, 0, GE}, {ir.Gt, 0, 1, GT}, {ir.Ge, 0, 1, GE}, {ir.Lt, 1, 0, GT},
	} {
		next := a.NewLabel()
		switch c.op {
		case ir.Le, ir.Gt:
			a.CmpImm(rD, int64(c.op), true)
			a.BCond(NE, next)
		case ir.Lt:
			a.Bind(lt)
		}
		a.FCmp(c.n, c.m)
		a.BCond(c.cond, yes)
		a.BCond(VS, unordered)
		a.B(no)
		a.Bind(next)
	}
	a.Bind(eq)
	a.FCmp(0, 1)
	a.BCond(EQ, yes)
	a.BCond(VS, unordered)
	a.Bind(no)
	a.Load(r9, rCtx, ncFalse)
	a.B(store)
	a.Bind(yes)
	a.Load(r9, rCtx, ncTrue)
	a.Bind(store)
	a.Load(r8, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	a.Load(rW, rK, abi.OffStack)
	a.AddLsl(r8, rW, r8, 3)
	a.Store(r8, 0, r9)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, rtRel(off("Runtime.jit")))
	g.incMem(rD, off("jitState.jitCmps"), 1)
	a.Load(rK, rCtx, off("nativeCtx.jitL"))
	a.Load(rC, rK, abi.OffIn)
	a.Load(rC, rC, abi.OffInCmpSt)
	a.Store(rK, abi.OffGoLast, rC)
	a.Store(rK, abi.OffGoStatus, ZR)
	a.MovRR(Reg(0), rK)
	g.jitUnlevel()
	a.Load(rT, Reg(0), abi.OffGoSite)
	a.Br(rT)
	a.Bind(unordered)
	g.cmpBothNumbers(toGo)
	a.B(no)
	g.cmpArith(arith, bits, toGo)
	// The answer | 0 (ir.FormInt32), as amd64's: a NaN's is 0.
	a.LoadU8(rD, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Op))+abi.GoOpFormShift/8)
	a.CmpImm(rD, int64(ir.FormInt32), false)
	a.BCond(NE, store)
	a.Fcvtzs(r8, 0)
	g.cmpNoInt64(r8, toGo)
	g.int32Out(0, r8, false)
	a.FMovFromF(r9, 0)
	a.B(store)
}

// cmpBothNumbers is amd64's: rK the level's context, rCtx its native
// context; it uses r8 and r9.
func (g *armGen) cmpBothNumbers(fail Label) {
	a := g.a
	for i := range 2 {
		a.Load(r8, rK, abi.OffGoArgs+16*int32(i))
		g.cmpNumber(r8, r9, fail)
	}
}

// cmpArith is amd64's: in r9 the number the operator in rD has of the
// numbers in F0 and F1, rCtx the native context; it uses rS, rT and r8. A
// NaN's integer is 0, as ToInt32's is.
func (g *armGen) cmpArith(arith, bits, toGo Label) {
	a := g.a
	num, done := a.NewLabel(), a.NewLabel()
	a.Bind(arith)
	for _, c := range []struct {
		op ir.Operator
		f  FOp
	}{{ir.Add, FAdd}, {ir.Sub, FSub}, {ir.Mul, FMul}, {ir.Div, FDiv}} {
		next := a.NewLabel()
		if c.op != ir.Div {
			a.CmpImm(rD, int64(c.op), true)
			a.BCond(NE, next)
		}
		a.FArith(c.f, 0, 0, 1)
		if c.op != ir.Div {
			a.B(num)
		}
		a.Bind(next)
	}
	a.Bind(num)
	ordered := a.NewLabel()
	a.FCmp(0, 0)
	a.BCond(VC, ordered)
	g.cmpBothNumbers(toGo)
	a.Bind(ordered)
	g.canon(0)
	a.B(done)
	// A NaN's integer is 0 here, another primitive's word's too.
	a.Bind(bits)
	g.cmpBothNumbers(toGo)
	for i, x := range []Reg{r8, rS} {
		a.Fcvtzs(x, FReg(i))
		g.cmpNoInt64(x, toGo)
	}
	signed, unsigned := a.NewLabel(), a.NewLabel()
	for _, c := range []struct {
		op   ir.Operator
		emit func()
	}{
		{ir.BitAnd, func() { a.Op(And, r8, r8, rS, false) }},
		{ir.BitOr, func() { a.Op(Orr, r8, r8, rS, false) }},
		{ir.BitXor, func() { a.Op(Eor, r8, r8, rS, false) }},
		{ir.Shl, func() { a.ShiftReg(Lsl, r8, r8, rS, false) }},
		{ir.Shr, func() { a.ShiftReg(Asr, r8, r8, rS, false) }},
		{ir.UShr, func() { a.ShiftReg(Lsr, r8, r8, rS, false) }},
	} {
		next := a.NewLabel()
		a.CmpImm(rD, int64(c.op), true)
		a.BCond(NE, next)
		c.emit()
		if c.op == ir.UShr {
			a.B(unsigned)
		} else {
			a.B(signed)
		}
		a.Bind(next)
	}
	a.B(toGo)
	a.Bind(signed)
	g.int32Out(0, r8, false)
	a.B(done)
	a.Bind(unsigned)
	g.int32Out(0, r8, true)
	a.Bind(done)
	a.FMovFromF(r9, 0)
}

// cmpNoInt64 goes to fail where r, FCVTZS's answer, is either limit (as
// noInt64): a number of no int64.
func (g *armGen) cmpNoInt64(r Reg, fail Label) {
	a := g.a
	a.CmpImm(r, 1, true)
	a.BCond(VS, fail)
	a.CmpImm(r, -1, true)
	a.BCond(VS, fail)
}

// int32Out makes x the 32-bit integer in r's low half, signed or not.
func (g *armGen) int32Out(x FReg, r Reg, unsigned bool) {
	if unsigned {
		g.a.Ucvtf(x, r, false)
	} else {
		g.a.Scvtf(x, r, false)
	}
}
