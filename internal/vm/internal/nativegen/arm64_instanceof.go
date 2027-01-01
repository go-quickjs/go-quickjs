package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// instanceOf is instanceof by ordinaryHasInstance, as amd64's
// (amd64_instanceof.go).
func (g *armGen) instanceOf() { g.instanceOfMode(false) }

func (g *armGen) instanceOfMode(branch bool) {
	g.instanceOfBody(branch, false)
}

// checkUnboundFunc validates that the Object at objPtr is a non-bound
// ClassFunction with a valid *funcData extern slot, jumping to fail
// otherwise. Preserves objPtr, rC, rD; clobbers r8, r9, rT.
func (g *armGen) checkUnboundFunc(objPtr Reg, fail Label) {
	a := g.a
	a.LoadU8(r8, objPtr, offHdrKind)
	a.CmpImm(r8, int64(ClassFunction), false)
	a.BCond(NE, fail)
	a.Load(r8, objPtr, offFuncExtern)
	a.Cbz(r8, fail, true)
	a.Load(r9, r8, offESData)
	a.Load(rT, rCtx, ncFuncType)
	a.Cmp(r9, rT, true)
	a.BCond(NE, fail)
	a.Load(r8, r8, offESData+8)
	a.LoadU8(r9, r8, offFDBound)
	a.Cbnz(r9, fail, false)
}

// instanceOfBody accepts the constructor's cage pointer in rS where known,
// otherwise reads it from C. The global-read handler shares the same checks
// and walk. Captures g.exit so deferred paths honor a temporary exit label
// (RGetGlobalInstanceOf's rollback miss).
func (g *armGen) instanceOfBody(branch, known bool) {
	a := g.a
	onExit := g.exit
	scan, next, found, loop, yes, no, store :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel()
	miss, value := a.NewLabel(), a.NewLabel()
	if !known {
		g.regC(rD)
		a.Load(r9, rD, 0)
		g.objectFromVal(rS, r8, r9, onExit)
	}
	// The site, Aux[pc]: &ic[Aux[pc]]. A global read has just read
	// its own through the same pointer.
	if !known {
		a.Cbz(rIC, onExit, true)
	}
	a.Load(r8, rCtx, ncRC)
	a.Load(r8, r8, offRCAux)
	a.Cbz(r8, onExit, true)
	a.Load(r9, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, r9, true)
	a.ShiftImm(Lsr, rC, rC, 1, true)
	a.Op(Add, r8, r8, rC, true)
	a.LoadU32(rC, r8, 0)
	a.MovImm(rT, uint64(sizePropCache))
	a.Mul(rC, rC, rT)
	a.Op(Add, rC, rC, rIC, true)
	// Fast path: cached instanceProto slot on the site (instanceOfSite),
	// falling straight through to value on a hit; miss path is out of line.
	g.instanceOfSite(miss, onExit)
	g.late = append(g.late, func() {
		a.Bind(miss)
		g.instanceOfReadSlot(rS, onExit)
		// Symbol.hasInstance must equal the running realm's hasInstanceFn.
		a.Load(r8, rC, 0)
		a.Load(r9, rCtx, ncRT)
		a.Load(r9, r9, offRtRealm)
		g.addMem(r9, rCtx, off("nativeCtx.hasInst"))
		a.LoadU32(r9, r9, 0)
		a.Cbz(r9, onExit, false)
		a.Op(Orr, r9, rObjBits, r9, true)
		a.Cmp(r8, r9, true)
		a.BCond(NE, onExit)
		// A function, not bound.
		g.checkUnboundFunc(rS, onExit)
		// Its own prototype, a data property holding an object, found in its
		// table, of at most 16 keys, its values in the object or apart.
		a.LoadU32(r8, rS, offHdrAux32)
		a.Load(r9, rCtx, ncRT)
		a.Load(rT, r9, offRtShapeTable+8)
		a.Cmp(r8, rT, true)
		a.BCond(HS, onExit)
		a.Load(r9, r9, offRtShapeTable)
		a.LoadIdx(r9, r9, r8, true)
		a.Cbz(r9, onExit, true)
		a.LoadU32(rD, r9, offShapeN)
		a.CmpImm(rD, 16, false)
		a.BCond(HI, onExit)
		a.Load(r9, r9, offShapeKeys)
		a.MovImm(rC, 0)
		a.Bind(scan)
		a.Cmp(rC, rD, true)
		a.BCond(HS, onExit)
		a.MovImm(rT, uint64(sizePropKey))
		a.Mul(r8, rC, rT)
		a.Op(Add, r8, r8, r9, true)
		a.LoadU32(rT, r8, offPKKey)
		a.MovImm(rJ, uint64(uint32(atomPrototype)))
		a.Cmp(rT, rJ, false)
		a.BCond(NE, next)
		a.LoadU8(rT, r8, offPKFlags)
		a.TstImm(rT, uint64(uint8(propOddKey)), false)
		a.BCond(EQ, found)
		a.B(onExit)
		a.Bind(next)
		a.AddImm(rC, rC, 1, true)
		a.B(scan)
		a.Bind(found)
		a.LoadU32(r8, rS, offObjVals)
		a.Cbz(r8, onExit, false)
		a.AddUxtw(r8, rCage, r8, 3)
		a.AddLsl(r8, r8, rC, 3)
		a.Load(r9, r8, 0)
		a.Op(Eor, rT, r9, rObjBits, true)
		a.ShiftImm(Lsr, rJ, rT, 32, true)
		a.Cbnz(rJ, onExit, true)
		a.Cbz(rT, onExit, false)
		a.MovRR32(rC, rT)
		a.B(value)
	})
	// The value: a primitive is no instance; an object's prototypes are
	// walked, a proxy's trap left to Go. targetProto Ref is in rC.
	a.Bind(value)
	a.Load(rW, rIP, 0)
	g.regB(rD)
	a.Load(r9, rD, 0)
	a.Op(Eor, rT, r9, rObjBits, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, no, true)
	a.Cbz(rT, no, false)
	a.MovRR32(r8, rT) // curObj Ref in r8
	a.Load(r9, rCtx, ncRT)
	a.Load(rS, r9, offRtShapeTable)
	a.Bind(loop)
	a.AddUxtw(r9, rCage, r8, 3)
	a.LoadU8(rT, r9, offHdrKind)
	a.CmpImm(rT, int64(ClassProxy), false)
	a.BCond(EQ, onExit)
	poly, have := a.NewLabel(), a.NewLabel()
	a.LoadU16(rT, r9, offHdrAux16)
	a.TstImm(rT, uint64(objPolyProto), false)
	a.BCond(NE, poly)
	// Every object's number has its place in the table (amd64's).
	a.LoadU32(r8, r9, offHdrAux32)
	a.LoadIdx(r9, rS, r8, true)
	a.Cbz(r9, no, true)
	a.LoadU32(r8, r9, offShapeProto)
	a.Bind(have)
	a.Cmp(r8, rC, false)
	a.BCond(EQ, yes)
	a.Cbnz(r8, loop, false)
	a.B(no)
	a.Bind(poly)
	a.LoadU32(r8, r9, offObjVals)
	a.Cbz(r8, no, false)
	a.AddUxtw(r9, rCage, r8, 3)
	a.Load(r9, r9, 0)
	a.Op(Eor, rT, r9, rObjBits, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, no, true)
	a.MovRR32(r8, rT)
	a.B(have)
	if branch {
		a.Bind(yes)
		a.MovImm(rD, uint64(bytecode.RJmpT))
		a.B(store)
		a.Bind(no)
		a.MovImm(rD, uint64(bytecode.RJmpF))
		a.Bind(store)
		skip, forward := a.NewLabel(), a.NewLabel()
		a.LoadU8(rC, rIP, 8)
		a.Cmp(rC, rD, false)
		a.BCond(NE, skip)
		a.LoadS32(rC, rIP, 12)
		a.CmpImm(rC, 0, true)
		a.BCond(PL, forward)
		a.CmpImm(rBud, 1, true)
		a.BCond(LE, onExit)
		a.AddImm(rBud, rBud, -1, true)
		a.Bind(forward)
		a.AddLsl(rIP, rIP, rC, 3)
		a.Bind(skip)
		a.AddImm(rIP, rIP, 16, true)
		g.dispatch()
		return
	}
	a.Bind(yes)
	a.Load(r9, rCtx, ncTrue)
	a.B(store)
	a.Bind(no)
	a.Load(r9, rCtx, ncFalse)
	a.Bind(store)
	g.storeRegA(r9)
}

// instanceOfSite is amd64's: rC the site, rS the constructor's cage pointer.
func (g *armGen) instanceOfSite(miss, onExit Label) {
	a := g.a
	other, proved := a.NewLabel(), a.NewLabel()
	a.LoadS16(rD, rC, offPCInstanceProto)
	a.CmpImm(rD, 0, true)
	a.BCond(LE, other)
	a.Bind(proved)
	g.late = append(g.late, func() {
		a.Bind(other)
		a.BCond(EQ, miss)
		cell := a.NewLabel()
		a.AndImm(rD, rD, uint64(siteDerived-1), true)
		a.Load(r8, rC, offPCCell)
		a.Cbnz(r8, cell, true)
		a.LoadU32(r8, rC, offPCP1)
		a.AddUxtw(r8, rCage, r8, 3)
		a.LoadU32(r8, r8, offHdrAux32)
		a.Load(r9, rC, offPCS1)
		a.LoadU32(r9, r9, offShapeRecordID)
		a.Cmp(r8, r9, false)
		a.BCond(EQ, proved)
		a.B(miss)
		a.Bind(cell)
		a.LoadU8(r8, r8, offCellValid)
		a.Cbnz(r8, proved, false)
		a.B(miss)
	})
	a.LoadU16(r8, rS, offHdrAux16)
	a.TstImm(r8, uint64(objPolyProto), false)
	a.BCond(NE, miss)
	// The slot is noted for a layout, of a number that is not 0, and goes
	// with it (cacheSweep.prop, refill).
	a.LoadU32(r8, rC, offPCShapeID)
	a.LoadU32(r9, rS, offHdrAux32)
	a.Cmp(r8, r9, false)
	a.BCond(NE, miss)
	// A shape can be shared with a bound function or a non-function.
	g.checkUnboundFunc(rS, miss)
	a.AddImm(rD, rD, -1, true)
	a.LoadU32(r8, rS, offObjVals)
	a.Cbz(r8, onExit, false)
	a.AddUxtw(r8, rCage, r8, 3)
	a.AddLsl(r8, r8, rD, 3)
	a.Load(r9, r8, 0)
	a.Op(Eor, rT, r9, rObjBits, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, onExit, true)
	a.Cbz(rT, onExit, false)
	a.MovRR32(rC, rT)
}

// instanceOfReadSlot is amd64's: resolves Symbol.hasInstance at site rC on
// objPtr (rS) without invoking megamorphic w.C() fallback.
func (g *armGen) instanceOfReadSlot(objPtr Reg, onExit Label) {
	a := g.a
	miss, poly, checkEntry, hit, holder, checkCell, p2check, loadSlot :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()

	a.LoadU32(r9, objPtr, offHdrAux32)
	a.LoadU32(r8, rC, offPCOwnShapeID)
	a.Cmp(r8, r9, false)
	a.BCond(NE, miss)
	a.Cbz(r8, onExit, false)
	a.LoadU32(r8, objPtr, offObjVals)
	a.LoadS32(r9, rC, offPCIdx)
	a.AddUxtw(rC, rCage, r8, 3)
	a.AddLsl(rC, rC, r9, 3)
	a.B(hit)

	g.late = append(g.late, func() {
		a.Bind(miss)
		a.Cbz(r9, onExit, false)
		a.LoadU32(r8, rC, offPCShapeID)
		a.Cmp(r8, r9, false)
		a.BCond(EQ, checkEntry)

		a.Bind(poly)
		a.Load(r8, rC, offPCPoly)
		a.Cbz(r8, onExit, true)
		a.LoadU8(rD, r8, offPolyN)
		a.Cbz(rD, onExit, false)
		a.Load(rT, rCtx, ncPolyEnt)
		a.Op(Add, r8, r8, rT, true)
		loop, foundPoly := a.NewLabel(), a.NewLabel()
		a.Bind(loop)
		a.LoadU32(rT, r8, offPCShapeID)
		a.Cmp(rT, r9, false)
		a.BCond(EQ, foundPoly)
		a.AddImm(r8, r8, int64(sizePropCache), true)
		a.SubsImm(rD, rD, 1, false)
		a.BCond(NE, loop)
		a.B(onExit)

		a.Bind(foundPoly)
		a.MovRR(rC, r8)

		a.Bind(checkEntry)
		a.LoadU8(r8, rC, offPCGetter)
		a.Cbnz(r8, onExit, false)
		a.Load(r8, rC, offPCNext)
		a.Cbnz(r8, onExit, true)
		a.Load(r8, rC, offPCCell)
		a.Cbnz(r8, checkCell, true)
		a.LoadU32(r8, rC, offPCP1)
		a.Cbnz(r8, holder, false)
		a.MovRR(rD, objPtr)
		a.B(loadSlot)

		a.Bind(holder)
		a.AddUxtw(rD, rCage, r8, 3)
		a.Load(r8, rC, offPCS1)
		a.Cbz(r8, onExit, true)
		a.LoadU32(r8, r8, offShapeRecordID)
		a.LoadU32(r9, rD, offHdrAux32)
		a.Cmp(r8, r9, false)
		a.BCond(NE, onExit)
		a.LoadU32(r8, rC, offPCP2)
		a.Cbz(r8, loadSlot, false)
		a.Bind(p2check)
		a.AddUxtw(rD, rCage, r8, 3)
		a.Load(r8, rC, offPCS2)
		a.Cbz(r8, onExit, true)
		a.LoadU32(r8, r8, offShapeRecordID)
		a.LoadU32(r9, rD, offHdrAux32)
		a.Cmp(r8, r9, false)
		a.BCond(NE, onExit)
		a.B(loadSlot)

		a.Bind(checkCell)
		a.LoadU8(r8, r8, offCellValid)
		a.Cbz(r8, onExit, false)
		a.LoadU32(r8, rC, offPCP2)
		a.Cbz(r8, onExit, false)
		a.MovImm(rT, 0xffffffff)
		a.Cmp(r8, rT, false)
		a.BCond(EQ, onExit)
		a.AddUxtw(rD, rCage, r8, 3)

		a.Bind(loadSlot)
		a.LoadS32(r9, rC, offPCIdx)
		a.CmpImm(r9, 0, true)
		a.BCond(LT, onExit)
		a.LoadU32(r8, rD, offObjVals)
		a.AddUxtw(rC, rCage, r8, 3)
		a.AddLsl(rC, rC, r9, 3)
		a.B(hit)
	})
	a.Bind(hit)
}

// derivedRet is derived_ret, as amd64's.
func (g *armGen) derivedRet() {
	a := g.a
	done := a.NewLabel()
	g.regA(rD)
	a.Load(r9, rD, 0)
	g.cmpMem(r9, rCtx, ncUndef)
	a.BCond(NE, done)
	a.Load(rS, rCtx, ncNF)
	a.Load(rS, rS, offFThisRef)
	a.Cbz(rS, g.exit, true)
	a.LoadU8(r9, rS, off("thisBinding.init"))
	a.Cbz(r9, g.exit, false)
	a.Load(r9, rS, off("thisBinding.value"))
	a.Store(rD, 0, r9)
	a.Bind(done)
	g.next()
}

// argsIndex is args_index, as amd64's.
func (g *armGen) argsIndex() {
	a := g.a
	g.regB(rD)
	a.Load(r9, rD, 0)
	a.Op(Eor, rT, r9, rObjBits, true)
	a.ShiftImm(Lsr, rT, rT, 32, true)
	a.Cbz(rT, g.exit, true)
	g.regC(rD)
	g.num(0, rD)
	a.Fcvtzs(r8, 0)
	a.ShiftImm(Lsr, rT, r8, 32, true)
	a.Cbnz(rT, g.exit, true)
	a.Ucvtf(1, r8, true)
	a.FCmp(0, 1)
	a.BCond(NE, g.exit)
	a.Load(rS, rCtx, ncNF)
	a.Load(r9, rS, offFArgs+8)
	a.Cmp(r8, r9, true)
	a.BCond(HS, g.exit)
	notMapped := a.NewLabel()
	a.Load(rC, rCtx, ncCl)
	a.Load(rC, rC, offClFn)
	a.LoadU8(rT, rC, offFnMappedArgs)
	a.Cbz(rT, notMapped, false)
	a.Load(rT, rC, offFnParamCount)
	a.Cmp(r8, rT, true)
	a.BCond(LO, g.exit)
	a.Bind(notMapped)
	a.Load(rC, rS, offFArgs)
	a.LoadIdx(r9, rC, r8, true)
	g.storeRegA(r9)
}
