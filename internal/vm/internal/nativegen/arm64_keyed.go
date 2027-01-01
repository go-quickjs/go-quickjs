package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// keyedStore is amd64's: set_index's and define_index's store of a key
// string by the site's keyed store cache. The object pointer is in rS and
// the 8-byte key Value is in r9; the key's atom is kept in rK and the
// poly's count in rJ.
func (g *armGen) keyedStore() {
	a := g.a
	// The key (TagString Ref in r9), its atom in rK.
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rC, rT, 32, true)
	a.Cbnz(rC, g.exit, true)
	a.Cbz(rT, g.exit, false)
	a.MovRR32(r9, rT)
	g.keySet(r8, r9)
	g.keyFind(r8, r9, g.exit)
	a.LoadU8(rC, r8, off("keyAtom.none"))
	a.Cbnz(rC, g.exit, false)
	a.LoadU32(rK, r8, off("keyAtom.atom"))
	a.ShiftImm(Lsr, rC, rK, 31, false)
	a.Cbnz(rC, g.exit, false)
	g.auxSite()
	g.keyedEntries(g.regC)
}

// auxSite is amd64's: the site Aux[pc] names in rC. r8, r9 and rT are its
// scratch.
func (g *armGen) auxSite() {
	a := g.a
	// The site, Aux[pc]: &ic[Aux[pc]], in rC.
	a.Load(r8, rCtx, ncRC)
	a.Load(r8, r8, offRCAux)
	a.Cbz(r8, g.exit, true)
	a.Load(r9, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, r9, true)
	a.ShiftImm(Lsr, rC, rC, 1, true)
	a.Op(Add, r8, r8, rC, true)
	a.LoadU32(rC, r8, 0)
	a.Cbz(rC, g.exit, false)
	a.MovImm(rT, uint64(sizePropCache))
	a.Mul(rC, rC, rT)
	a.Op(Add, rC, rC, rIC, true)
}

// keyedEntries is amd64's: the store by the site at rC, the key's atom in
// rK and the object in rS, of the value whose address dec gives.
func (g *armGen) keyedEntries(dec func(Reg)) {
	a := g.a
	poly, loop, next, own, trans := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// The object's shape recordID, in rD.
	a.LoadU32(rD, rS, offHdrAux32)
	g.keyedEntry(own, trans, poly)
	// The poly's entries, their count left in rJ.
	a.Bind(poly)
	a.Load(r8, rC, offPCPoly)
	a.Cbz(r8, g.exit, true)
	a.LoadU8(rJ, r8, offPolyN)
	a.Cbz(rJ, g.exit, false)
	g.addMem(r8, rCtx, ncPolyEnt)
	a.MovRR(rC, r8)
	a.Bind(loop)
	g.keyedEntry(own, trans, next)
	a.Bind(next)
	a.AddImm(rC, rC, int64(sizePropCache), true)
	a.SubsImm(rJ, rJ, 1, true)
	a.BCond(NE, loop)
	a.B(g.exit)
	// An own slot: the value at idx, with StickyImmix propBarrier.
	a.Bind(own)
	dec(r8)
	a.Load(r9, r8, 0)           // val in r9
	a.LoadS32(r8, rC, offPCIdx) // idx in r8
	a.LoadU32(rT, rS, offObjVals)
	a.AddUxtw(rC, rCage, rT, 3)
	a.AddLsl(rC, rC, r8, 3)
	a.Store(rC, 0, r9)
	g.propStored(rS, r8, r9)
	// A transition: the value at the address in rD added.
	a.Bind(trans)
	dec(rD)
	g.addTransition()
}

// fieldDefine is amd64's: a class's field, and with private a private
// one, defined by its site's entries, or by the realm's cache of
// additions where the site has given up.
func (g *armGen) fieldDefine(private bool) {
	a := g.a
	given := a.NewLabel()
	if !private {
		a.TstImm(rW, 1<<8, false)
		a.BCond(EQ, g.exit)
	}
	g.regA(rD)
	g.object(rS, r8, rD)
	if private {
		g.regC(rD)
		a.Load(r9, rD, 0)
		a.Load(rT, rCtx, ncSymBits)
		a.Op(Eor, rT, r9, rT, true)
		a.ShiftImm(Lsr, rC, rT, 32, true)
		a.Cbnz(rC, g.exit, true)
		a.Cbz(rT, g.exit, false)
		a.MovRR32(r8, rT)
		g.refToPtr(rC, r8, rD)
		a.LoadU32(rK, rC, offSymAtom)
		a.Cbz(rK, g.exit, false)
	} else {
		a.ShiftImm(Lsr, rC, rW, 48, true)
		a.MovImm(rT, bytecode.RNameFar)
		a.Cmp(rC, rT, false)
		a.BCond(EQ, g.exit)
		a.Load(r9, rCtx, ncCC)
		a.Load(r9, r9, offCCNames)
		a.AddLsl(r9, r9, rC, 2)
		a.LoadU32(rK, r9, 0)
		// An index is Go's.
		a.ShiftImm(Lsr, rC, rK, 31, false)
		a.Cbnz(rC, g.exit, false)
	}
	g.auxSite()
	if g.hasDeep {
		a.LoadU8(r8, rC, offPCFills)
		a.CmpImm(r8, int64(maxCacheFills), false)
		a.BCond(HS, given)
	}
	g.keyedEntries(g.regB)
	if g.hasDeep {
		a.Bind(given)
		a.LoadU8(r8, rS, offHdrKind)
		a.CmpImm(r8, int64(ClassObject), false)
		a.BCond(NE, g.exit)
		a.MovRR(rC, rK)
		g.regB(rD)
		a.B(g.deep)
	}
}

// keyedEntry is amd64's: to own or trans where the entry at rC is of the
// object's shape recordID, in rD, and of the key whose atom is in rK, to
// miss otherwise. r8, r9 and rT are its scratch.
func (g *armGen) keyedEntry(own, trans, miss Label) {
	a := g.a
	ownKey := a.NewLabel()
	a.LoadU32(rT, rC, offPCShapeID)
	a.Cmp(rT, rD, false)
	a.BCond(NE, miss)
	a.Load(r8, rC, offPCNext)
	a.Cbz(r8, ownKey, true)
	g.cmpMem(r8, rCtx, ncSetterNx)
	a.BCond(EQ, miss)
	a.LoadU32(r9, r8, off("shape.key"))
	a.Cmp(r9, rK, false)
	a.BCond(EQ, trans)
	a.B(miss)
	a.Bind(ownKey)
	a.Load(r8, rC, offPCShape)
	a.Cbz(r8, miss, true)
	a.LoadS32(r9, rC, offPCIdx)
	a.Load(r8, r8, offShapeKeys)
	a.MovImm(rT, uint64(sizePropKey))
	a.Mul(r9, r9, rT)
	a.Op(Add, r8, r8, r9, true)
	a.LoadU32(r9, r8, offPKKey)
	a.Cmp(r9, rK, false)
	a.BCond(EQ, own)
	a.B(miss)
}

// inIndex is amd64's: in of the number in r9 and the object at rS.
func (g *armGen) inIndex() {
	a := g.a
	loop, noElems, yes, no, store := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.FMovToF(0, r9)
	a.Fcvtzs(r8, 0)
	// Below atomIndexTag, a negative one's 64 bits past it.
	a.MovImm(rD, uint64(uint32(atomIndexTag)))
	a.Cmp(r8, rD, true)
	a.BCond(HS, g.exit)
	a.Scvtf(1, r8, true)
	a.FCmp(0, 1)
	a.BCond(NE, g.exit)
	a.Bind(loop)
	a.LoadU8(rD, rS, offHdrKind)
	a.CmpImm(rD, int64(ClassArray), false)
	a.BCond(HI, g.exit)
	a.LoadU16(rD, rS, offHdrAux16)
	a.TstImm(rD, uint64(objPolyProto), false)
	a.BCond(NE, g.exit)
	a.TstImm(rD, uint64(objHasExt), false)
	a.BCond(EQ, noElems)
	a.LoadU32(rD, rS, offArrLen)
	a.Cmp(r8, rD, true)
	a.BCond(HS, noElems)
	a.LoadU32(r9, rS, offArrElems)
	g.refToPtrFast(rD, r9)
	a.LoadIdx(r9, rD, r8, true)
	g.cmpMem(r9, rCtx, ncHole)
	a.BCond(NE, yes)
	a.Bind(noElems)
	g.noIndexKeys(rS)
	a.LoadU32(r9, rS, offHdrAux32)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, offRtShapeTable)
	a.LoadIdx(r9, rD, r9, true)
	a.Cbz(r9, no, true)
	a.LoadU32(r9, r9, offShapeProto)
	a.Cbz(r9, no, false)
	g.refToPtrFast(rS, r9)
	a.B(loop)
	a.Bind(yes)
	a.Load(r9, rCtx, ncTrue)
	a.B(store)
	a.Bind(no)
	a.Load(r9, rCtx, ncFalse)
	a.Bind(store)
	g.storeRegA(r9)
}
