package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// instanceOf is instanceof: R[A] = R[B] instanceof R[C], answered as
// instanceOfAt answers it by ordinaryHasInstance, without running
// anything a script could see: R[C] an object whose Symbol.hasInstance
// the site's cache (Aux[pc]) finds is the realm's (the runtime's
// hasInstanceFn), a function not bound, whose own prototype property is a
// data property holding an object, found in its table; R[B] a primitive,
// false, or an object whose prototypes, walked as proto walks them, are
// no proxies. Anything else exits, before anything is written: Go fills
// the site's cache, makes a prototype not made yet, and throws.
func (g *nativeGen) instanceOf() { g.instanceOfMode(false) }

func (g *nativeGen) instanceOfMode(branch bool) {
	g.instanceOfBody(branch, false)
}

// checkUnboundFunc validates that the Object at objPtr is a non-bound
// ClassFunction with a valid *funcData extern slot, jumping to fail
// otherwise. Preserves objPtr, RCX and RDX; clobbers R8 and R9.
func (g *nativeGen) checkUnboundFunc(objPtr Reg, fail Label) {
	a := g.a
	a.CmpMem8(objPtr, offHdrKind, uint8(ClassFunction))
	a.Jcc(CondNE, fail)
	a.Load(R8, objPtr, offFuncExtern)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	a.Load(R9, R8, offESData)
	a.CmpMem(R9, RDI, ncFuncType, true)
	a.Jcc(CondNE, fail)
	a.Load(R8, R8, offESData+8)
	a.CmpMem8(R8, offFDBound, 0)
	a.Jcc(CondNE, fail)
}

// instanceOfBody accepts the constructor's cage pointer in RSI where known,
// otherwise reads it from C. The global-read handler shares the same checks
// and walk. Captures g.exit so deferred paths honor a temporary exit label
// (RGetGlobalInstanceOf's rollback miss).
func (g *nativeGen) instanceOfBody(branch, known bool) {
	a := g.a
	onExit := g.exit
	scan, next, found, loop, yes, no, store :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel()
	miss, value := a.NewLabel(), a.NewLabel()
	if !known {
		g.decC(RDX)
		g.objectOr(RSI, R8, RDX, R9, onExit)
	}
	// The site, Aux[pc]: &ic[Aux[pc]]. A global read has just read
	// its own through the same pointer.
	if !known {
		a.Op(Test, R15, R15, true)
		a.Jcc(CondE, onExit)
	}
	a.Load(R8, RDI, ncRC)
	a.Load(R8, R8, offRCAux)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, onExit)
	a.MovRR(RCX, RBX)
	a.Load(R9, RDI, ncCodeBase)
	a.Op(Sub, RCX, R9, true)
	a.ShiftImm(Shr, RCX, 1, true)
	a.Op(Add, R8, RCX, true)
	a.LoadU32(RCX, R8, 0)
	a.ImulImm(RCX, RCX, sizePropCache, true)
	a.Op(Add, RCX, R15, true)
	// Fast path: cached instanceProto slot on the site (instanceOfSite),
	// falling straight through to value on a hit; miss path is out of line.
	g.instanceOfSite(miss, onExit)
	g.late = append(g.late, func() {
		a.Bind(miss)
		g.instanceOfReadSlot(RSI, onExit)
		// Symbol.hasInstance must equal the running realm's hasInstanceFn.
		a.Load(R8, RCX, 0)
		a.Load(R9, RDI, ncRT)
		a.Load(R9, R9, offRtRealm)
		a.AddMem(R9, RDI, off("nativeCtx.hasInst"))
		a.LoadU32(R9, R9, 0)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, onExit)
		a.OpMem(Or, R9, RDI, ncObjBits, true)
		a.Op(Cmp, R8, R9, true)
		a.Jcc(CondNE, onExit)
		// A function, not bound.
		g.checkUnboundFunc(RSI, onExit)
		// Its own prototype, a data property holding an object: its key
		// found in its table, of at most 16 keys, its values in the object
		// or apart.
		a.LoadU32(R8, RSI, offHdrAux32)
		a.Load(R9, RDI, ncRT)
		a.CmpMem(R8, R9, offRtShapeTable+8, true)
		a.Jcc(CondAE, onExit)
		a.Load(R9, R9, offRtShapeTable)
		a.LoadIdx(R9, R9, R8, 8, 0)
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, onExit)
		a.LoadU32(RDX, R9, offShapeN)
		a.OpImm(Cmp, RDX, 16, false)
		a.Jcc(CondA, onExit)
		a.Load(R9, R9, offShapeKeys)
		a.Op(Xor, RCX, RCX, true)
		a.Bind(scan)
		a.Op(Cmp, RCX, RDX, true)
		a.Jcc(CondAE, onExit)
		a.LeaIdx(R8, R9, RCX, uint8(sizePropKey), 0)
		a.LoadU32(RAX, R8, offPKKey)
		a.OpImm(Cmp, RAX, atomPrototype, false)
		a.Jcc(CondNE, next)
		a.LoadU8(RAX, R8, offPKFlags)
		a.OpImm(And, RAX, propOddKey, false)
		a.Jcc(CondE, found)
		a.Jmp(onExit)
		a.Bind(next)
		a.OpImm(Add, RCX, 1, true)
		a.Jmp(scan)
		a.Bind(found)
		a.LoadU32(R8, RSI, offObjVals)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, onExit)
		g.refToPtr(R8, R8, R9)
		a.LoadIdx(R9, R8, RCX, 8, 0)
		g.checkTagRef(RCX, R9, R8, objTagHigh, onExit)
		a.Jmp(value)
	})
	// The value: a primitive is no instance; an object's prototypes are
	// walked, a proxy's trap left to Go. targetProto Ref is in RCX.
	a.Bind(value)
	a.Load(RAX, RBX, 0)
	g.decB(RDX)
	a.LoadU32Idx(R9, R12, RDX, 4)
	a.OpImm(Cmp, R9, int32(objTagHigh), false)
	a.Jcc(CondNE, no)
	a.LoadU32Idx(R8, R12, RDX, 0) // curObj Ref in R8
	a.Load(R9, RDI, ncRT)
	a.Load(RSI, R9, offRtShapeTable)
	base := g.cage(RDX)
	a.Bind(loop)
	a.LeaIdx(R9, base, R8, 8, 0)
	a.CmpMem8(R9, offHdrKind, uint8(ClassProxy))
	a.Jcc(CondE, onExit)
	poly, have := a.NewLabel(), a.NewLabel()
	a.TestMem8(R9, offHdrAux16+1, uint8(objPolyProto>>8))
	a.Jcc(CondNE, poly)
	// Every object's number has its place in the table, that of no layout
	// too, where there is none.
	a.LoadU32(R8, R9, offHdrAux32)
	a.LoadIdx(R9, RSI, R8, 8, 0)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, no)
	a.LoadU32(R8, R9, offShapeProto)
	a.Bind(have)
	a.Op(Cmp, R8, RCX, false)
	a.Jcc(CondE, yes)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, loop)
	a.Jmp(no)
	a.Bind(poly)
	a.LoadU32(R8, R9, offObjVals)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, no)
	a.LeaIdx(R9, base, R8, 8, 0)
	a.LoadU32(R8, R9, 4)
	a.OpImm(Cmp, R8, int32(objTagHigh), false)
	a.Jcc(CondNE, no)
	a.LoadU32(R8, R9, 0)
	a.Jmp(have)
	if branch {
		a.Bind(yes)
		a.MovImm(RDX, uint64(bytecode.RJmpT))
		a.Jmp(store)
		a.Bind(no)
		a.MovImm(RDX, uint64(bytecode.RJmpF))
		a.Bind(store)
		skip, forward := a.NewLabel(), a.NewLabel()
		a.LoadU8(RCX, RBX, 8)
		a.Op(Cmp, RCX, RDX, false)
		a.Jcc(CondNE, skip)
		a.LoadS32(RCX, RBX, 12)
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondNS, forward)
		a.OpImm(Cmp, R11, 1, true)
		a.Jcc(CondLE, onExit)
		a.OpImm(Sub, R11, 1, true)
		a.Bind(forward)
		a.LeaIdx(RBX, RBX, RCX, 8, 0)
		a.Bind(skip)
		a.OpImm(Add, RBX, 16, true)
		g.dispatch()
		return
	}
	a.Bind(yes)
	a.Load(R9, RDI, ncTrue)
	a.Jmp(store)
	a.Bind(no)
	a.Load(R9, RDI, ncFalse)
	a.Bind(store)
	g.storeRegA(R9)
}

// instanceOfSite is instanceof's probe of the prototype slot the site's
// cache keeps (propCache.instanceProto, noteInstanceOfSite): RCX the
// site, RSI the constructor's cage pointer. The site's shape proves an
// immutable inherited Symbol.hasInstance and a plain prototype property;
// the function's identity need not match: its kind and bound flag are
// checked, and its prototype read anew, then walked for at value. A slot
// marked siteDerived is of a constructor whose own prototype has no
// Symbol.hasInstance either, a derived class's: there the shape proves only
// what that prototype is, and the rest of the chain is asked, out of line,
// what the entry says of it: the shape of the one object before the holder,
// or the chain's validity cell. With no slot, or another shape, it falls
// back to miss for Symbol.hasInstance lookup through the site's propCache.
func (g *nativeGen) instanceOfSite(miss, onExit Label) {
	a := g.a
	other, proved := a.NewLabel(), a.NewLabel()
	a.LoadS16(RDX, RCX, offPCInstanceProto)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondLE, other)
	a.Bind(proved)
	g.late = append(g.late, func() {
		a.Bind(other)
		a.Jcc(CondE, miss)
		cell := a.NewLabel()
		a.OpImm(And, RDX, int32(siteDerived-1), false)
		a.Load(R8, RCX, offPCCell)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondNE, cell)
		a.LoadU32(R8, RCX, offPCP1)
		g.refToPtr(R8, R8, R9)
		a.Load(R9, RCX, offPCS1)
		a.LoadU32(R9, R9, offShapeRecordID)
		a.CmpMem(R9, R8, offHdrAux32, false)
		a.Jcc(CondE, proved)
		a.Jmp(miss)
		a.Bind(cell)
		a.CmpMem8(R8, offCellValid, 0)
		a.Jcc(CondNE, proved)
		a.Jmp(miss)
	})
	a.TestMem8(RSI, offHdrAux16+1, uint8(objPolyProto>>8))
	a.Jcc(CondNE, miss)
	// The slot is noted for a layout, of a number that is not 0, and goes
	// with it (cacheSweep.prop, refill).
	a.LoadU32(R8, RCX, offPCShapeID)
	a.CmpMem(R8, RSI, offHdrAux32, false)
	a.Jcc(CondNE, miss)
	// A shape can be shared with a bound function or a non-function.
	g.checkUnboundFunc(RSI, miss)
	a.OpImm(Sub, RDX, 1, true)
	a.LoadU32(R8, RSI, offObjVals)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, onExit)
	g.refToPtr(R8, R8, R9)
	a.LoadU32IdxScaled(R9, R8, RDX, 3, 4)
	a.OpImm(Cmp, R9, int32(objTagHigh), false)
	a.Jcc(CondNE, onExit)
	a.LoadU32IdxScaled(RCX, R8, RDX, 3, 0)
}

// instanceOfReadSlot resolves the Symbol.hasInstance slot at site RCX on
// objPtr (RSI) without invoking the megamorphic w.C() fallback (since
// instanceof's site comes from Aux[pc], not w.C()), leaving the slot
// address in RCX or jumping to onExit.
func (g *nativeGen) instanceOfReadSlot(objPtr Reg, onExit Label) {
	a := g.a
	miss, poly, checkEntry, hit, holder, checkCell, p2check, loadSlot :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()

	a.LoadU32(R9, objPtr, offHdrAux32)
	a.LoadU32(R8, RCX, offPCOwnShapeID)
	a.Op(Cmp, R8, R9, false)
	a.Jcc(CondNE, miss)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, onExit)
	a.LoadU32(R8, objPtr, offObjVals)
	a.LoadS32(R9, RCX, offPCIdx)
	base := g.cage(RCX)
	a.LeaIdx(RCX, base, R8, 8, 0)
	a.LeaIdx(RCX, RCX, R9, 8, 0)
	a.Jmp(hit)

	g.late = append(g.late, func() {
		a.Bind(miss)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, onExit)
		a.LoadU32(R8, RCX, offPCShapeID)
		a.Op(Cmp, R8, R9, false)
		a.Jcc(CondE, checkEntry)

		a.Bind(poly)
		a.Load(R8, RCX, offPCPoly)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, onExit)
		a.LoadU8(RDX, R8, offPolyN)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, onExit)
		a.AddMem(R8, RDI, ncPolyEnt)
		loop, foundPoly := a.NewLabel(), a.NewLabel()
		a.Bind(loop)
		a.LoadU32(RCX, R8, offPCShapeID)
		a.Op(Cmp, RCX, R9, false)
		a.Jcc(CondE, foundPoly)
		a.OpImm(Add, R8, sizePropCache, true)
		a.OpImm(Sub, RDX, 1, false)
		a.Jcc(CondNE, loop)
		a.Jmp(onExit)

		a.Bind(foundPoly)
		a.MovRR(RCX, R8)

		a.Bind(checkEntry)
		a.LoadU8(R8, RCX, offPCGetter)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, onExit)
		a.Load(R8, RCX, offPCNext)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondNE, onExit)
		a.Load(R8, RCX, offPCCell)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondNE, checkCell)
		a.LoadU32(R8, RCX, offPCP1)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, holder)
		a.MovRR(RDX, objPtr)
		a.Jmp(loadSlot)

		a.Bind(holder)
		g.refToPtr(RDX, R8, R9)
		a.Load(R8, RCX, offPCS1)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, onExit)
		a.LoadU32(R8, R8, offShapeRecordID)
		a.LoadU32(R9, RDX, offHdrAux32)
		a.Op(Cmp, R8, R9, false)
		a.Jcc(CondNE, onExit)
		a.LoadU32(R8, RCX, offPCP2)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, loadSlot)
		a.Bind(p2check)
		g.refToPtr(RDX, R8, R9)
		a.Load(R8, RCX, offPCS2)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, onExit)
		a.LoadU32(R8, R8, offShapeRecordID)
		a.LoadU32(R9, RDX, offHdrAux32)
		a.Op(Cmp, R8, R9, false)
		a.Jcc(CondNE, onExit)
		a.Jmp(loadSlot)

		a.Bind(checkCell)
		a.LoadU8(R8, R8, offCellValid)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, onExit)
		a.LoadU32(R8, RCX, offPCP2)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, onExit)
		a.OpImm(Cmp, R8, -1, false)
		a.Jcc(CondE, onExit)
		g.refToPtr(RDX, R8, R9)

		a.Bind(loadSlot)
		a.LoadS32(R9, RCX, offPCIdx)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondS, onExit)
		a.LoadU32(R8, RDX, offObjVals)
		base := g.cage(RCX)
		a.LeaIdx(RCX, base, R8, 8, 0)
		a.LeaIdx(RCX, RCX, R9, 8, 0)
		a.Jmp(hit)
	})
	a.Bind(hit)
}

// derivedRet is derived_ret: R[A], what a derived class's constructor
// returns, as derivedResult makes it in the frame with a this binding:
// an object or a primitive but undefined as it is, and undefined the
// binding's this once super() has bound it. A frame of no binding, or one
// not bound yet, which throws: Go's.
func (g *nativeGen) derivedRet() {
	a := g.a
	done := a.NewLabel()
	g.decA(RDX)
	a.LoadIdx(R9, R12, RDX, 1, 0)
	a.CmpMem(R9, RDI, ncUndef, true)
	a.Jcc(CondNE, done)
	a.Load(RSI, RDI, ncNF)
	a.Load(RSI, RSI, offFThisRef)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, g.exit)
	a.LoadU8(R9, RSI, off("thisBinding.init"))
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, g.exit)
	a.Load(R9, RSI, off("thisBinding.value"))
	a.StoreIdx(R12, RDX, 1, 0, R9)
	a.Bind(done)
	g.next()
}

// argsIndex is args_index: R[A] = arguments[R[C]] in a function that has
// not made its arguments object (R[B] no object), an integer index below
// the frame's arguments' count read from its kept arguments, as
// rsArgsIndex reads them; an index of a mapped parameter, which a mapped
// object would read from the parameter's register, and anything else, Go's.
func (g *nativeGen) argsIndex() {
	a := g.a
	g.decB(RDX)
	a.LoadIdx(R9, R12, RDX, 1, 0)
	g.tagged(RCX, R9, objTagHigh)
	a.Jcc(CondE, g.exit)
	g.decC(RDX)
	g.num(0, RDX)
	a.Cvttsd2si(R8, 0)
	a.MovRR32(RCX, R8)
	a.Op(Cmp, R8, RCX, true)
	a.Jcc(CondNE, g.exit)
	a.Cvtsi2sd(1, R8, true)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondP, g.exit)
	a.Jcc(CondNE, g.exit)
	a.Load(RSI, RDI, ncNF)
	a.CmpMem(R8, RSI, offFArgs+8, true)
	a.Jcc(CondAE, g.exit)
	notMapped := a.NewLabel()
	a.Load(RCX, RDI, ncCl)
	a.Load(RCX, RCX, offClFn)
	a.LoadU8(RDX, RCX, offFnMappedArgs)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, notMapped)
	a.CmpMem(R8, RCX, offFnParamCount, true)
	a.Jcc(CondB, g.exit)
	a.Bind(notMapped)
	a.Load(RCX, RSI, offFArgs)
	a.LoadIdx(R9, RCX, R8, 8, 0)
	g.storeRegA(R9)
}
