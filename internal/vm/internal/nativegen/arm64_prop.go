package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// polyOwnStore is amd64's probe, retaining the source address in rD and
// the instruction word in rW: an entry of the object's own slot goes to
// own, one of an addition to add with the entry in rC; a site with no
// other shapes, or none of the object's, goes to none.
func (g *armGen) polyOwnStore(start, own, add, none Label) {
	a := g.a
	loop, found, trans, next := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(start)
	a.Load(r8, rC, offPCPoly)
	a.Cbz(r8, none, true)
	a.LoadU8(r9, r8, offPolyN)
	a.Cbz(r9, none, false)
	g.addMem(r8, rCtx, ncPolyEnt)
	a.LoadU32(rC, rS, offHdrAux32)
	a.Bind(loop)
	a.LoadU32(rT, r8, offPCOwnShapeID)
	a.Cmp(rC, rT, false)
	a.BCond(EQ, found)
	a.LoadU32(rT, r8, offPCShapeID)
	a.Cmp(rC, rT, false)
	a.BCond(EQ, trans)
	a.Bind(next)
	a.AddImm(r8, r8, int64(sizePropCache), true)
	a.SubsImm(r9, r9, 1, false)
	a.BCond(NE, loop)
	a.B(none)
	a.Bind(found)
	a.MovRR(rC, r8)
	a.B(own)
	// As amd64's: an addition's entry, where it has a transition.
	a.Bind(trans)
	a.Load(rT, r8, offPCNext)
	a.Cbz(rT, next, true)
	a.MovRR(rC, r8)
	a.B(add)
}

// addTransition is amd64's: set_prop's addition once the object (in rS) is
// known to be of the shape of the entry at rC, its store bound at store
// where given (megaWrite's), with the value's address in rD. Handles both
// inline capacity (Valn < InlineCap) and out-of-line PropStore capacity
// (Valn == 255 && InitLen < AllocCap). Loads cageBase from rCtx so it is
// safe when jumped to from baseline's megaWrite without rCage pinned.
func (g *armGen) addTransition(store ...Label) {
	a := g.a
	p1ok, p2ok, idxok, ool, oolIdxOK, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(r8, rC, offPCNext)
	a.Cbz(r8, g.exit, true)
	g.cmpMem(r8, rCtx, ncSetterNx)
	a.BCond(EQ, g.exit)
	a.LoadU16(r9, rS, offHdrAux16)
	a.TstImm(r9, uint64(objExtensible), false)
	a.BCond(EQ, g.exit)
	a.LoadU32(r9, rC, offPCP1)
	a.Cbz(r9, p1ok, false)
	g.refToPtr(r9, r9, rT)
	// An entry whose chain a cell answers for has no layout here (s1 nil).
	byCell := a.NewLabel()
	a.Load(rT, rC, offPCS1)
	a.Cbz(rT, byCell, true)
	a.LoadU32(rT, rT, offShapeRecordID)
	a.Cbz(rT, byCell, false)
	a.LoadU32(rK, r9, offHdrAux32)
	a.Cmp(rT, rK, false)
	a.BCond(EQ, p1ok)
	a.Bind(byCell)
	a.Load(r9, rC, offPCCell)
	a.Cbz(r9, g.exit, true)
	a.LoadU8(r9, r9, offCellValid)
	a.Cbz(r9, g.exit, false)
	a.Bind(p1ok)
	a.LoadU32(r9, rC, offPCP2)
	a.Cbz(r9, p2ok, false)
	g.refToPtr(r9, r9, rT)
	a.Load(rT, rC, offPCS2)
	a.Cbz(rT, g.exit, true)
	a.LoadU32(rT, rT, offShapeRecordID)
	a.LoadU32(rK, r9, offHdrAux32)
	a.Cmp(rT, rK, false)
	a.BCond(NE, g.exit)
	a.Bind(p2ok)
	if len(store) != 0 {
		a.Bind(store[0])
	}
	// Next shape must have a registered recordID.
	a.Cbz(r8, g.exit, true)
	a.LoadU32(rC, r8, offShapeRecordID)
	a.Cbz(rC, g.exit, false)
	// Fast inline room: Valn < InlineCap (implies Valn != 255 and Vals != 0).
	a.LoadU8(r9, rS, offObjValn)
	a.LoadU8(rT, rS, offObjInlineCap)
	a.Cmp(r9, rT, false)
	a.BCond(HS, ool)
	// A shape of no index past linearScanLimit values is given one by Go.
	g.cmpMemImm(r8, offShapeIndex, 0)
	a.BCond(NE, idxok)
	a.CmpImm(r9, int64(linearScanLimit), false)
	a.BCond(HS, g.exit)
	a.Bind(idxok)
	// Store 8-byte value at Vals[Valn], bump Valn, set Aux32 = next.recordID.
	a.Load(r8, rD, 0) // val in r8
	a.LoadU32(rW, rS, offObjVals)
	a.AddUxtw(rW, rCage, rW, 3)
	a.AddLsl(rW, rW, r9, 3)
	a.Store(rW, 0, r8)
	a.AddImm(r9, r9, 1, false)
	a.Store8(rS, offObjValn, r9)
	a.Store32(rS, offHdrAux32, rC)
	// The barrier of the layout, which is the value's too.
	g.layoutBarrier(rS, done)
	a.Bind(done)
	g.next()

	// Out-of-line PropStore append when Valn == 255 && InitLen < AllocCap.
	g.late = append(g.late, func() {
		a.Bind(ool)
		a.CmpImm(r9, 255, false)
		a.BCond(NE, g.exit)
		a.LoadU32(rW, rS, offObjVals)
		a.Cbz(rW, g.exit, false)
		a.Load(rK, rCtx, ncCageBase)
		a.AddLsl(rW, rK, rW, 3)
		a.AddImm(rW, rW, -int64(heapValueArrayHdrSize), true) // vaPtr in rW
		a.LoadU32(r9, rW, offVAInitLen)
		a.LoadU32(rT, rW, offVAAllocCap)
		a.Cmp(r9, rT, false)
		a.BCond(HS, g.exit)
		g.cmpMemImm(r8, offShapeIndex, 0)
		a.BCond(NE, oolIdxOK)
		a.CmpImm(r9, int64(linearScanLimit), false)
		a.BCond(HS, g.exit)
		a.Bind(oolIdxOK)
		// r9 = idx, rW = vaPtr, rC = nextID, rD = &val, rS = objPtr, rK = cageBase.
		a.Load(r8, rD, 0) // val in r8
		a.AddLsl(rT, rW, r9, 3)
		a.Store(rT, heapValueArrayHdrSize, r8)
		a.AddImm(rT, r9, 1, false)
		a.Store32(rW, offVAInitLen, rT)
		a.Store32(rS, offHdrAux32, rC)
		// The layout's barrier, then the value's, as amd64's.
		logged, back := a.NewLabel(), a.NewLabel()
		a.LoadU8(rT, rS, offHdrFlags)
		a.TstImm(rT, uint64(heapFlagLogged), false)
		a.BCond(NE, logged)
		a.Store(rCtx, scr(sKa), rS)
		a.Store(rCtx, scr(sKind), r9)
		a.Store(rCtx, scr(sV1), r8)
		a.Op(Sub, rT, rS, rK, true)
		a.ShiftImm(Lsr, rT, rT, 3, true)
		g.callRememberObj(rT, back)
		a.Bind(back)
		a.Load(rS, rCtx, scr(sKa))
		a.Load(r9, rCtx, scr(sKind))
		a.Load(r8, rCtx, scr(sV1))
		a.Bind(logged)
		g.propBarrier(rS, r9, r8, done)
		a.B(done)
	})
}

// getPropNext reads two adjacent data properties without storing the
// intermediate temporary. A miss leaves both reads to their Go handlers.
func (g *armGen) getPropNext() {
	a := g.a
	g.regB(rD)
	g.objectPtr(rS, rD)
	for i := 0; i < 2; i++ {
		g.site(rC)
		g.megaReadSlot()
		if i == 0 {
			a.Load(r9, rC, 0)
			g.objectFromVal(rS, r8, r9, g.exit)
			a.Load(rW, rIP, 8)
		}
	}
	a.Load(r9, rC, 0)
	a.AddImm(rIP, rIP, 8, true)
	g.storeRegA(r9)
}

// noIndexKeys is amd64's: exits unless the object in obj has no key that is
// an array index (its shape's index says so, or Valn == 0). Leaves the
// object's shape in rC, or 0. Preserves obj and r9; uses rD and rT as scratch.
func (g *armGen) noIndexKeys(obj Reg) {
	a := g.a
	noIdx, ok := a.NewLabel(), a.NewLabel()
	a.LoadU32(rD, obj, offHdrAux32)
	a.Load(rC, rCtx, ncRT)
	a.Load(rT, rC, offRtShapeTable+8)
	a.Cmp(rD, rT, true)
	a.BCond(HS, g.exit)
	a.Load(rC, rC, offRtShapeTable)
	a.LoadIdx(rC, rC, rD, true)
	a.Cbz(rC, noIdx, true)
	a.Load(rD, rC, offShapeIndex)
	a.Cbz(rD, noIdx, true)
	a.LoadU8(rD, rD, offIdxIndexKeys)
	a.Cbnz(rD, g.exit, false)
	a.B(ok)
	a.Bind(noIdx)
	a.LoadU8(rD, obj, offObjValn)
	a.Cbnz(rD, g.exit, false)
	a.Bind(ok)
}

// arrayLength is amd64's set_prop of an array's own length: the object in
// rS, the value's address in rD, the instruction in rW.
//
// Any other class goes to other, as amd64's.
func (g *armGen) arrayLength(start, other Label) {
	a := g.a
	loop, done, setLen := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(start)
	a.LoadU8(r8, rS, offHdrKind)
	a.CmpImm(r8, int64(ClassArray), false)
	a.BCond(NE, other)
	// The name: names[siteName[C]].
	a.ShiftImm(Lsr, rC, rW, 48, true)
	a.Load(r9, rCtx, ncRC)
	a.Load(r9, r9, offRCSiteName)
	a.AddLsl(r9, r9, rC, 2)
	a.LoadU32(rC, r9, 0)
	a.Load(r9, rCtx, ncCC)
	a.Load(r9, r9, offCCNames)
	a.AddLsl(r9, r9, rC, 2)
	a.LoadU32(rC, r9, 0)
	a.MovImm(rT, uint64(uint32(atomLength)))
	a.Cmp(rC, rT, false)
	a.BCond(NE, g.exit)
	want := objArrayLengthWritable | objHasExt
	a.LoadU16(r8, rS, offHdrAux16)
	a.AndImm(r8, r8, uint64(want|objHasSparseElements|objSharedElems), false)
	a.CmpImm(r8, int64(want), false)
	a.BCond(NE, g.exit)
	// The value: a number whose uint32 is itself.
	a.Load(r9, rD, 0)
	a.Cmp(r9, rTag, true)
	a.BCond(HS, g.exit)
	a.LoadF(1, rD, 0)
	a.Fcvtzs(r9, 1)
	a.ShiftImm(Lsr, rT, r9, 32, true)
	a.Cbnz(rT, g.exit, true)
	a.Ucvtf(3, r9, true)
	a.FCmp(1, 3)
	a.BCond(NE, g.exit)
	// No longer than the elements: growing is Go's.
	a.LoadU32(r8, rS, offArrLen)
	a.Cmp(r9, r8, false)
	a.BCond(HI, g.exit)
	g.noIndexKeys(rS)
	// Same length writes nothing.
	a.Cmp(r9, r8, false)
	a.BCond(EQ, done)
	// Truncate non-shared dense ValueArray: clear [newLen, va.InitLen) to
	// Undefined, then update va.InitLen and arr.Length.
	a.LoadU32(rD, rS, offArrElems)
	a.Cbz(rD, setLen, false)
	a.Load(rC, rCtx, ncCageBase)
	a.AddLsl(rC, rC, rD, 3) // elemsPtr in rC
	a.AddImm(rK, rC, -int64(heapValueArrayHdrSize), true)
	a.LoadU32(r8, rK, offVAInitLen)
	a.Cmp(r9, r8, false)
	a.BCond(HS, setLen)
	a.Load(rW, rCtx, ncUndef)
	a.MovRR32(rD, r9)
	a.Bind(loop)
	a.AddLsl(rT, rC, rD, 3)
	a.Store(rT, 0, rW)
	a.AddImm(rD, rD, 1, false)
	a.Cmp(rD, r8, false)
	a.BCond(LO, loop)
	a.Store32(rK, offVAInitLen, r9)
	a.Bind(setLen)
	a.Store32(rS, offArrLen, r9)
	a.Bind(done)
	g.next()
}
