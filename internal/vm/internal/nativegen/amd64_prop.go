package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"

// polyOwnStore finds the object's shape among the site's other shapes, as
// setPropCached's walk of them does: an entry of its own writable slot goes
// to own, which shares the ordinary store and barrier, and an entry of an
// addition to add, the entry in RCX, whose transition addTransition makes.
// The source address stays in RDX and the instruction word in RAX. A site
// with no other shapes, or none of the object's, goes to none: an array's
// length, or the realm's caches where the site has given up (megaWrite).
func (g *nativeGen) polyOwnStore(start, own, add, none Label) {
	a := g.a
	loop, found, trans, next := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(start)
	a.Load(R8, RCX, offPCPoly)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, none)
	a.LoadU8(R9, R8, offPolyN)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, none)
	a.AddMem(R8, RDI, ncPolyEnt)
	a.LoadU32(RCX, RSI, offHdrAux32)
	a.Bind(loop)
	a.CmpMem(RCX, R8, offPCOwnShapeID, false)
	a.Jcc(CondE, found)
	a.CmpMem(RCX, R8, offPCShapeID, false)
	a.Jcc(CondE, trans)
	a.Bind(next)
	a.OpImm(Add, R8, sizePropCache, true)
	a.OpImm(Sub, R9, 1, false)
	a.Jcc(CondNE, loop)
	a.Jmp(none)
	a.Bind(found)
	a.MovRR(RCX, R8)
	a.Jmp(own)
	// An entry of the object's shape that is no own slot's: an addition's
	// where it has a transition, which addTransition checks; any other,
	// a setter's or a prototype's, is Go's.
	a.Bind(trans)
	a.CmpMemImm8(R8, offPCNext, 0)
	a.Jcc(CondE, next)
	a.MovRR(RCX, R8)
	a.Jmp(add)
}

// addTransition is set_prop's addition once the object (in RSI) is known to
// be of the shape of the entry at RCX: the entry's transition, which a
// keyed store's entry of the object's shape and key takes too (keyedStore).
// The value's address is in RDX. Its first checks leave by early, a jump to
// the exit stub near them.
//
// With store, it binds there its store, the object in RSI, the next shape
// in R8 and the value's address in RDX: megaWrite's addition from the
// realm's cache takes it. Handles both inline capacity (Valn < InlineCap)
// and out-of-line PropStore capacity (Valn == 255 && InitLen < AllocCap).
func (g *nativeGen) addTransition(early Label, store ...Label) {
	a := g.a
	p1ok, p2ok, idxok, ool, oolIdxOK, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(R8, RCX, offPCNext)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, early)
	a.CmpMem(R8, RDI, ncSetterNx, true)
	a.Jcc(CondE, early)
	a.LoadU16(R9, RSI, offHdrAux16)
	a.OpImm(And, R9, int32(objExtensible), false)
	a.Jcc(CondE, early)
	a.LoadU32(R9, RCX, offPCP1)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, p1ok)
	g.refToPtr(R9, R9, RAX)
	// An entry whose chain a cell answers for has no layout here (s1 nil).
	byCell := a.NewLabel()
	a.Load(RAX, RCX, offPCS1)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, byCell)
	a.LoadU32(RAX, RAX, offShapeRecordID)
	a.Op(Test, RAX, RAX, false)
	a.Jcc(CondE, byCell)
	a.CmpMem(RAX, R9, offHdrAux32, false)
	a.Jcc(CondE, p1ok)
	a.Bind(byCell)
	a.Load(R9, RCX, offPCCell)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, g.exit)
	a.LoadU8(R9, R9, offCellValid)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, g.exit)
	a.Bind(p1ok)
	a.LoadU32(R9, RCX, offPCP2)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, p2ok)
	g.refToPtr(R9, R9, RAX)
	a.Load(RAX, RCX, offPCS2)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, g.exit)
	a.LoadU32(RAX, RAX, offShapeRecordID)
	a.CmpMem(RAX, R9, offHdrAux32, false)
	a.Jcc(CondNE, g.exit)
	a.Bind(p2ok)
	if len(store) != 0 {
		a.Bind(store[0])
	}
	// Next shape must have a registered recordID.
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	a.LoadU32(RCX, R8, offShapeRecordID)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	// Fast inline room: Valn < InlineCap (implies Valn != 255 and Vals != 0).
	a.LoadU8(R9, RSI, offObjValn)
	a.LoadU8(RAX, RSI, offObjInlineCap)
	a.Op(Cmp, R9, RAX, false)
	a.Jcc(CondAE, ool)
	// A shape of no index past linearScanLimit values is given one by Go.
	a.CmpMemImm8(R8, offShapeIndex, 0)
	a.Jcc(CondNE, idxok)
	a.OpImm(Cmp, R9, linearScanLimit, false)
	a.Jcc(CondAE, g.exit)
	a.Bind(idxok)
	// Store 8-byte value at Vals[Valn], bump Valn, set Aux32 = next.recordID.
	a.Load(R8, RDX, 0) // val in R8
	a.LoadU32(RDX, RSI, offObjVals)
	a.Load(RAX, RDI, ncCageBase)
	a.LeaIdx(RDX, RAX, RDX, 8, 0)
	a.StoreIdx(RDX, R9, 8, 0, R8)
	a.OpImm(Add, R9, 1, false)
	a.Store8(RSI, offObjValn, R9)
	a.Store32(RSI, offHdrAux32, RCX)
	// The barrier of the layout, which is the value's too.
	g.layoutBarrier(RSI, RSI, done)
	a.Bind(done)
	g.next()

	// Out-of-line PropStore append when Valn == 255 && InitLen < AllocCap.
	g.late = append(g.late, func() {
		a.Bind(ool)
		a.OpImm(Cmp, R9, 255, false)
		a.Jcc(CondNE, g.exit)
		a.LoadU32(RAX, RSI, offObjVals)
		a.Op(Test, RAX, RAX, false)
		a.Jcc(CondE, g.exit)
		a.Load(R9, RDI, ncCageBase)
		a.LeaIdx(RAX, R9, RAX, 8, -heapValueArrayHdrSize) // vaPtr in RAX
		a.LoadU32(R9, RAX, offVAInitLen)
		a.CmpMem(R9, RAX, offVAAllocCap, false)
		a.Jcc(CondAE, g.exit)
		a.CmpMemImm8(R8, offShapeIndex, 0)
		a.Jcc(CondNE, oolIdxOK)
		a.OpImm(Cmp, R9, linearScanLimit, false)
		a.Jcc(CondAE, g.exit)
		a.Bind(oolIdxOK)
		// R9 = idx, RAX = vaPtr, RCX = nextID, RDX = &val, RSI = objPtr.
		a.Load(R8, RDX, 0) // val in R8
		a.StoreIdx(RAX, R9, 8, heapValueArrayHdrSize, R8)
		a.Lea(RDX, R9, 1)
		a.Store32(RAX, offVAInitLen, RDX)
		a.Store32(RSI, offHdrAux32, RCX)
		// The layout's barrier, then the value's, which marks the card of a
		// store that has cards.
		logged := a.NewLabel()
		a.TestMem8(RSI, offHdrFlags, heapFlagLogged)
		a.Jcc(CondNE, logged)
		a.Store(RDI, scr(sKa), RSI)
		a.Store(RDI, scr(sKind), R9)
		a.Store(RDI, scr(sV1), R8)
		a.MovRR(RCX, RSI)
		a.OpMem(Sub, RCX, RDI, ncCageBase, true)
		a.ShiftImm(Shr, RCX, 3, true)
		back := a.NewLabel()
		g.callRememberObj(RCX, back)
		a.Bind(back)
		a.Load(RSI, RDI, scr(sKa))
		a.Load(R9, RDI, scr(sKind))
		a.Load(R8, RDI, scr(sV1))
		a.Bind(logged)
		g.propBarrier(RSI, R9, R8, RCX, done)
		a.Jmp(done)
	})
}

// getPropNext reads two adjacent data properties without storing the
// intermediate temporary. A miss leaves both reads to their Go handlers.
func (g *nativeGen) getPropNext() {
	a := g.a
	g.decB(RDX)
	g.object(RSI, R8, RDX, R9)
	for i := 0; i < 2; i++ {
		g.site(RCX)
		g.megaReadSlot()
		if i == 0 {
			a.Load(R9, RCX, 0)
			g.objectFromVal(RSI, R8, R9, g.exit)
			a.Load(RAX, RBX, 8)
		}
	}
	a.Load(R9, RCX, 0)
	a.OpImm(Add, RBX, 8, true)
	g.storeRegA(R9)
}

// noIndexKeys exits unless the object in obj has no key that is an array
// index, as Runtime.noIndexKeys says: its shape's index says so, or it has
// no keys (Valn == 0). Preserves obj and R9; uses RDX and RCX as scratch.
func (g *nativeGen) noIndexKeys(obj Reg) {
	a := g.a
	noIdx, ok := a.NewLabel(), a.NewLabel()
	a.LoadU32(RDX, obj, offHdrAux32)
	a.Load(RCX, RDI, ncRT)
	a.CmpMem(RDX, RCX, offRtShapeTable+8, true)
	a.Jcc(CondAE, g.exit)
	a.Load(RCX, RCX, offRtShapeTable)
	a.LoadIdx(RDX, RCX, RDX, 8, 0)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noIdx)
	a.Load(RDX, RDX, offShapeIndex)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noIdx)
	a.LoadU8(RDX, RDX, offIdxIndexKeys)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, g.exit)
	a.Jmp(ok)
	a.Bind(noIdx)
	a.LoadU8(RDX, obj, offObjValn)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, g.exit)
	a.Bind(ok)
}

// arrayLength is set_prop of an array's own length, which no entry of a
// site holds, as rsSetPropLength and setProp's first case write it: from
// polyOwnStore, the object in RSI, the value's address in RDX, the
// instruction in RAX. An ordinary array of its own dense elements (no index
// key, its length writable, its storage not shared with a literal's) given
// a number that is a length no more than its own: ObjSetElemsLen's
// truncation, the slots past the new length cleared to Undefined for the
// collector and ValueArray.InitLen and ArrayHeader.Length updated; the same
// length writes nothing. Anything else exits before it writes: a longer
// length, storage to unshare, a value that is not a length (whose
// RangeError is Go's), another name or object. R8, R9, RCX and RDX are its
// scratch.
//
// Any other class goes to other, a site's megamorphic write (megaWrite).
func (g *nativeGen) arrayLength(start, other Label) {
	a := g.a
	loop, done, setLen := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(start)
	a.LoadU8(R8, RSI, offHdrKind)
	a.OpImm(Cmp, R8, int32(ClassArray), false)
	a.Jcc(CondNE, other)
	// The name: names[siteName[C]].
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Load(R9, RDI, ncRC)
	a.Load(R9, R9, offRCSiteName)
	a.LeaIdx(R9, R9, RCX, 4, 0)
	a.LoadU32(RCX, R9, 0)
	a.Load(R9, RDI, ncCC)
	a.Load(R9, R9, offCCNames)
	a.LeaIdx(R9, R9, RCX, 4, 0)
	a.LoadU32(RCX, R9, 0)
	a.OpImm(Cmp, RCX, atomLength, false)
	a.Jcc(CondNE, g.exit)
	want := objArrayLengthWritable | objHasExt
	a.LoadU16(R8, RSI, offHdrAux16)
	a.OpImm(And, R8, int32(want|objHasSparseElements|objSharedElems), false)
	a.OpImm(Cmp, R8, int32(want), false)
	a.Jcc(CondNE, g.exit)
	// The value: a number whose uint32 is itself.
	a.Load(R9, RDX, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, g.exit)
	a.LoadSD(1, RDX, 0)
	a.Cvttsd2si(R9, 1)
	a.MovRR32(R8, R9)
	a.Op(Cmp, R8, R9, true)
	a.Jcc(CondNE, g.exit)
	a.Cvtsi2sd(3, R9, true)
	a.SSEOp(UcomiSD, 1, 3)
	a.Jcc(CondNE, g.exit)
	a.Jcc(CondP, g.exit)
	// No longer than the elements: growing is Go's.
	a.LoadU32(R8, RSI, offArrLen)
	a.Op(Cmp, R9, R8, false)
	a.Jcc(CondA, g.exit)
	g.noIndexKeys(RSI)
	// Same length writes nothing.
	a.Op(Cmp, R9, R8, false)
	a.Jcc(CondE, done)
	// Truncate non-shared dense ValueArray: clear [newLen, va.InitLen) to
	// Undefined, then update va.InitLen and arr.Length.
	a.LoadU32(RDX, RSI, offArrElems)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, setLen)
	a.Load(RCX, RDI, ncCageBase)
	a.LeaIdx(RCX, RCX, RDX, 8, 0) // elemsPtr in RCX
	a.LoadU32(R8, RCX, -heapValueArrayHdrSize+offVAInitLen)
	a.Op(Cmp, R9, R8, false)
	a.Jcc(CondAE, setLen)
	a.Load(RAX, RDI, ncUndef)
	a.MovRR32(RDX, R9)
	a.Bind(loop)
	a.StoreIdx(RCX, RDX, 8, 0, RAX)
	a.OpImm(Add, RDX, 1, false)
	a.Op(Cmp, RDX, R8, false)
	a.Jcc(CondB, loop)
	a.Store32(RCX, -heapValueArrayHdrSize+offVAInitLen, R9)
	a.Bind(setLen)
	a.Store32(RSI, offArrLen, R9)
	a.Bind(done)
	g.next()
}
