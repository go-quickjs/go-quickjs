package nativegen

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// keyedStore is set_index's store of a key string, and define_index's,
// by the site's keyed store cache (the VM's reg_table_keyed.go, its
// keyedStore): the object pointer in RSI and the 8-byte key Value in R9.
// The key is a string whose entry in the runtime's keyAtoms names an atom,
// no index's (keyFind), as Go's stringKey finds it; the site is Aux[pc]'s,
// as instanceof's; its entry and then its poly's are compared with the
// object's shape and the key (keyedEntry): an own slot's is written with
// StickyImmix propBarrier, a transition's added as set_prop adds one
// (addTransition), which checks what the addition asks of the object and
// its prototypes and exits where the table has no room. Anything else
// exits, before anything is written, to the operation's Go handler, which
// stores the long way and fills the cache. The C operand is the value.
func (g *nativeGen) keyedStore() {
	a := g.a
	// The key (TagString Ref in R9), its atom in EAX.
	g.checkTagRef(R9, R9, RCX, strTagHigh, g.exit)
	g.keySet(RCX, R9, RDX)
	g.keyFind(RCX, R9, g.exit)
	a.LoadU8(RDX, RCX, off("keyAtom.none"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, g.exit)
	a.LoadU32(RAX, RCX, off("keyAtom.atom"))
	a.Op(Test, RAX, RAX, false)
	a.Jcc(CondS, g.exit)
	g.auxSite()
	g.keyedEntries(g.decC)
}

// auxSite puts in RCX the site Aux[pc] names, &ic[Aux[pc]], or exits
// where it names none. R8 and R9 are its scratch.
func (g *nativeGen) auxSite() {
	a := g.a
	// The site, Aux[pc]: &ic[Aux[pc]], in RCX.
	a.Load(R8, RDI, ncRC)
	a.Load(R8, R8, offRCAux)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	a.MovRR(RCX, RBX)
	a.Load(R9, RDI, ncCodeBase)
	a.Op(Sub, RCX, R9, true)
	a.ShiftImm(Shr, RCX, 1, true)
	a.Op(Add, R8, RCX, true)
	a.LoadU32(RCX, R8, 0)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	a.MovImm(R8, uint64(sizePropCache))
	a.Imul(RCX, R8)
	a.Op(Add, RCX, R15, true)
}

// keyedEntries is keyedStore's store once the key's atom is in EAX, the
// site in RCX and the object in RSI: by the site's entry or one of its
// poly's, the value the register of the instruction dec decodes. Anything
// else exits.
func (g *nativeGen) keyedEntries(dec func(Reg)) {
	a := g.a
	poly, loop, next, own, trans := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// The object's shape recordID, in EDX.
	a.LoadU32(RDX, RSI, offHdrAux32)
	g.keyedEntry(own, trans, poly)
	// The poly's entries, their count left in X1.
	a.Bind(poly)
	a.Load(R8, RCX, offPCPoly)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	a.LoadU8(R9, R8, offPolyN)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, g.exit)
	a.MovQToX(1, R9)
	a.AddMem(R8, RDI, ncPolyEnt)
	a.MovRR(RCX, R8)
	a.Bind(loop)
	g.keyedEntry(own, trans, next)
	a.Bind(next)
	a.OpImm(Add, RCX, sizePropCache, true)
	a.MovQFromX(R9, 1)
	a.OpImm(Sub, R9, 1, false)
	a.MovQToX(1, R9)
	a.Jcc(CondNE, loop)
	a.Jmp(g.exit)
	// An own slot: the value at idx, with StickyImmix propBarrier.
	// The instruction word, which the atom took the place of, read again.
	a.Bind(own)
	a.Load(RAX, RBX, 0)
	dec(RDX)
	a.LoadIdx(R9, R12, RDX, 1, 0) // val in R9
	a.LoadS32(R8, RCX, offPCIdx)  // idx in R8
	a.LoadU32(RCX, RSI, offObjVals)
	base := g.cage(RAX)
	a.LeaIdx(RCX, base, RCX, 8, 0)
	a.StoreIdx(RCX, R8, 8, 0, R9)
	g.propStored(RSI, R8, R9, RCX)
	// A transition: the value at the address in RDX added.
	a.Bind(trans)
	a.Load(RAX, RBX, 0)
	dec(RDX)
	a.LeaIdx(RDX, R12, RDX, 1, 0)
	g.addTransition(g.exit)
}

// fieldDefine is define_field at a cache site, a class's field, and with
// private define_private: the object R[A] given the value R[B] as its own
// property, named by names[C] or keyed by the private name in R[C], by the
// site's entries (keyedEntries), which only a define fills (the VM's
// siteDefine); or, where the site has given up, by the realm's cache of
// additions (megaWrite's deep), which asks of the prototypes more than a
// define need. An object literal's field, whose X is 0, has no site and
// exits before anything is asked, as anything else does.
func (g *nativeGen) fieldDefine(private bool) {
	a := g.a
	given := a.NewLabel()
	if !private {
		a.TestImm(RAX, 1<<8, false)
		a.Jcc(CondE, g.exit)
	}
	g.decA(RDX)
	g.object(RSI, R8, RDX, R9)
	if private {
		// A symbol's atom.
		g.decC(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
		g.checkTagRef(R8, R9, RCX, symTagHigh, g.exit)
		g.refToPtr(RCX, R8, RDX)
		a.LoadU32(RAX, RCX, offSymAtom)
		a.Op(Test, RAX, RAX, false)
		a.Jcc(CondE, g.exit)
	} else {
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 48, true)
		a.OpImm(Cmp, RCX, bytecode.RNameFar, false)
		a.Jcc(CondE, g.exit)
		a.Load(R9, RDI, ncCC)
		a.Load(R9, R9, offCCNames)
		a.LeaIdx(R9, R9, RCX, 4, 0)
		a.LoadU32(RAX, R9, 0)
		// An index is Go's.
		a.Op(Test, RAX, RAX, false)
		a.Jcc(CondS, g.exit)
	}
	g.auxSite()
	if g.hasDeep {
		a.LoadU8(R8, RCX, offPCFills)
		a.OpImm(Cmp, R8, maxCacheFills, false)
		a.Jcc(CondAE, given)
	}
	g.keyedEntries(g.decB)
	if g.hasDeep {
		a.Bind(given)
		a.LoadU8(R8, RSI, offHdrKind)
		a.OpImm(Cmp, R8, int32(ClassObject), false)
		a.Jcc(CondNE, g.exit)
		a.MovRR32(RCX, RAX)
		a.Load(RAX, RBX, 0)
		g.decB(RDX)
		a.LeaIdx(RDX, R12, RDX, 1, 0)
		a.Jmp(g.deep)
	}
}

// keyedEntry goes to own where the keyed site's entry at RCX is of the
// object's shape recordID, in EDX, and is an own slot whose key, the
// shape's at its slot, is the atom in EAX; to trans where it is of the
// shape and is a transition whose next shape's key is that atom; and to
// miss otherwise. R8 and R9 are its scratch.
func (g *nativeGen) keyedEntry(own, trans, miss Label) {
	a := g.a
	ownKey := a.NewLabel()
	if s := sizePropKey; s != 1 && s != 2 && s != 4 && s != 8 {
		panic(fmt.Sprintf("nativegen: a propKey of %d bytes, no index's scale", s))
	}
	a.CmpMem(RDX, RCX, offPCShapeID, false)
	a.Jcc(CondNE, miss)
	a.Load(R8, RCX, offPCNext)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, ownKey)
	a.CmpMem(R8, RDI, ncSetterNx, true)
	a.Jcc(CondE, miss)
	a.CmpMem(RAX, R8, off("shape.key"), false)
	a.Jcc(CondE, trans)
	a.Jmp(miss)
	a.Bind(ownKey)
	a.Load(R8, RCX, offPCShape)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, miss)
	a.LoadS32(R9, RCX, offPCIdx)
	a.Load(R8, R8, offShapeKeys)
	a.LeaIdx(R8, R8, R9, uint8(sizePropKey), 0)
	a.CmpMem(RAX, R8, offPKKey, false)
	a.Jcc(CondE, own)
	a.Jmp(miss)
}

// inIndex is in of the number in R9, an index an atom holds, and the object
// at RSI: its element of an array or an ordinary object, or of one up their
// chain, as hasIndexQuick finds it; an object of another kind or of index
// keys exits.
func (g *nativeGen) inIndex() {
	a := g.a
	loop, noElems, yes, no, store := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.MovQToX(0, R9)
	a.Cvttsd2si(R8, 0)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondS, g.exit)
	a.MovImm(RDX, uint64(uint32(atomIndexTag)))
	a.Op(Cmp, R8, RDX, true)
	a.Jcc(CondAE, g.exit)
	a.Cvtsi2sd(1, R8, true)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondNE, g.exit)
	a.Jcc(CondP, g.exit)
	a.Bind(loop)
	a.LoadU8(RDX, RSI, offHdrKind)
	a.OpImm(Cmp, RDX, int32(ClassArray), false)
	a.Jcc(CondA, g.exit)
	a.LoadU16(RDX, RSI, offHdrAux16)
	a.MovRR32(RCX, RDX)
	a.OpImm(And, RCX, int32(objPolyProto), false)
	a.Jcc(CondNE, g.exit)
	a.OpImm(And, RDX, int32(objHasExt), false)
	a.Jcc(CondE, noElems)
	a.CmpMem(R8, RSI, offArrLen, false)
	a.Jcc(CondAE, noElems)
	a.LoadU32(R9, RSI, offArrElems)
	base := g.cage(RDX)
	a.LeaIdx(RDX, base, R9, 8, 0)
	a.LoadIdx(R9, RDX, R8, 8, 0)
	a.CmpMem(R9, RDI, ncHole, true)
	a.Jcc(CondNE, yes)
	a.Bind(noElems)
	g.noIndexKeys(RSI)
	a.LoadU32(R9, RSI, offHdrAux32)
	a.Load(RDX, RDI, ncRT)
	a.Load(RDX, RDX, offRtShapeTable)
	a.LoadIdx(R9, RDX, R9, 8, 0)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, no)
	a.LoadU32(R9, R9, offShapeProto)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, no)
	g.refToPtr(RSI, R9, RDX)
	a.Jmp(loop)
	a.Bind(yes)
	a.Load(R9, RDI, ncTrue)
	a.Jmp(store)
	a.Bind(no)
	a.Load(R9, RDI, ncFalse)
	a.Bind(store)
	g.storeRegA(R9)
}
