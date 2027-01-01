package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/propread"
)

// The megamorphic paths of get_prop and set_prop, as amd64's
// (amd64_mega.go): a site that has given up answered by the realm's caches
// of such sites, laid out after every other code of the block.

// siteKey puts the key the instruction in rW names in dst, as arrayLength
// reads it. r9 is its scratch.
func (g *armGen) siteKey(dst Reg) {
	a := g.a
	a.ShiftImm(Lsr, dst, rW, 48, true)
	a.Load(r9, rCtx, ncRC)
	a.Load(r9, r9, offRCSiteName)
	a.AddLsl(r9, r9, dst, 2)
	a.LoadU32(dst, r9, 0)
	a.Load(r9, rCtx, ncCC)
	a.Load(r9, r9, offCCNames)
	a.AddLsl(r9, r9, dst, 2)
	a.LoadU32(dst, r9, 0)
}

// sharedMix is amd64's: idx the multiplication of the shape in s, not
// nil, by its number, and the key in key the caches are indexed by. tmp
// is its scratch.
func (g *armGen) sharedMix(idx, s, key, tmp Reg) {
	a := g.a
	a.LoadU32(idx, s, offShapeNum)
	a.EorLsl(idx, idx, key, 24)
	a.MovImm(tmp, 0x9e3779b97f4a7c15)
	a.Mul(idx, idx, tmp)
}

// loadShape loads the *shape of the engine-heap object at obj into dst
// via obj.Aux32 (shape.recordID) and rt.shapeTable[id], jumping to fail if
// id == 0, out of bounds, or nil. tmp1 and tmp2 are scratch (distinct from dst and obj).
func (g *armGen) loadShape(dst, obj, tmp1, tmp2 Reg, fail Label) {
	a := g.a
	a.LoadU32(tmp1, obj, offHdrAux32)
	a.Load(dst, rCtx, ncRT)
	a.Load(tmp2, dst, offRtShapeTable+8)
	a.Cmp(tmp1, tmp2, true)
	a.BCond(HS, fail)
	a.Load(dst, dst, offRtShapeTable)
	a.LoadIdx(dst, dst, tmp1, true)
	a.Cbz(dst, fail, true)
}

// megaReadSlot is amd64's: readSlot whose misses at a site that has
// given up are a megaRead's of their own.
func (g *armGen) megaReadSlot() {
	a := g.a
	miss, indexed := a.NewLabel(), a.NewLabel()
	name := a.NewLabel()
	g.megaMiss = miss
	g.noteMegaEntry(miss)
	g.readSlot(rS)
	ret := g.megaRet
	g.megaMiss, g.megaRet = 0, 0
	g.final = append(g.final, func() { g.ownName(name, ret) })
	g.mega = append(g.mega, func() { g.megaRead(miss, ret, indexed, name) })
	g.megaIdx = append(g.megaIdx, func() { g.megaReadIndexed(indexed, ret) })
}

// noteMegaEntry is amd64's: l, the megamorphic step of the handler being
// emitted, recorded where its operation is one of megaEntryOps. Its entry
// is a contract with baseline code as amd64's: rCtx the context, the
// instruction's address in the register code and rW the instruction as
// at the handler's entry, the frame's, the table's and the caches'
// registers as the handlers keep them; rS the object; for get_method_w the
// receiver also in the scratch's sV0; for set_prop rD the address of the
// value's register.
func (g *armGen) noteMegaEntry(l Label) {
	for i, op := range megaEntryOps {
		if g.op == op && g.megaEntry[i] == 0 {
			g.megaEntry[i] = l
		}
	}
}

// megaRead is amd64's: get_prop's miss at a site that has given up, the
// object in rS, answered by the realm's shared cache or the object's own
// table, back at ret with the value's address in rC; an object that is no
// ordinary one goes to name, and anything else exits. rW keeps the
// instruction; r8, r9, rD, rT and rK are its scratch.
func (g *armGen) megaRead(miss, ret, indexed, name Label) {
	a := g.a
	found, nocell, p1, have, notAbsent := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	own := a.NewLabel()
	dict := a.NewLabel()
	esz := sizeSharedEntry
	a.Bind(miss)
	g.site(rC)
	a.LoadU8(r8, rC, offPCFills)
	a.CmpImm(r8, int64(maxCacheFills), false)
	a.BCond(LO, dict)
	// Reject proxies before probing sharedProp.
	a.LoadU8(r8, rS, offHdrKind)
	a.CmpImm(r8, int64(ClassProxy), false)
	a.BCond(EQ, g.exit)
	g.siteKey(rD)
	a.ShiftImm(Lsr, r9, rD, 31, false)
	a.Cbnz(r9, g.exit, false)
	g.loadShape(r8, rS, r9, rK, name)
	// Poly-proto objects are not cached in Realm.shared; fall through to own scan.
	a.LoadU16(rC, rS, offHdrAux16)
	a.TstImm(rC, uint64(objPolyProto), false)
	a.BCond(NE, own)
	g.sharedMix(r9, r8, rD, rK)
	a.ShiftImm(Lsr, r9, r9, 64-sharedCacheBits, true)
	a.AndImm(r9, r9, ^uint64(1), true)
	a.MovImm(rK, uint64(esz))
	a.Mul(r9, r9, rK)
	a.Load(rC, rCtx, ncRT)
	a.Load(rC, rC, offRtRealm)
	a.Load(rC, rC, offRealmShared)
	a.Cbz(rC, own, true)
	a.Op(Add, r9, r9, rC, true)
	for k := int32(0); k < 2; k++ {
		next := a.NewLabel()
		a.Load(rC, r9, k*esz+offSEShape)
		a.Cmp(r8, rC, true)
		a.BCond(NE, next)
		a.LoadU32(rC, r9, k*esz+offSEKey)
		a.Cmp(rC, rD, false)
		a.BCond(NE, next)
		if k != 0 {
			a.AddImm(r9, r9, int64(esz), true)
		}
		a.B(found)
		a.Bind(next)
	}
	a.B(own)
	a.Bind(found)
	a.Load(rC, r9, offSECell)
	a.Cbz(rC, nocell, true)
	a.LoadU8(rC, rC, offCellValid)
	a.Cbz(rC, g.exit, false)
	a.LoadU32(r8, r9, offSEP2)
	a.Cbz(r8, g.exit, false)
	a.MovImm(rK, 0xffffffff)
	a.Cmp(r8, rK, false)
	a.BCond(NE, notAbsent)
	a.AddImm(rC, rCtx, int64(ncUndef), true)
	a.B(ret)
	a.Bind(notAbsent)
	g.refToPtr(rS, r8, rK)
	a.B(have)
	a.Bind(nocell)
	a.LoadU32(rC, r9, offSEP1)
	a.Cbz(rC, have, false)
	g.refToPtr(rC, rC, rK)
	a.Load(r8, r9, offSES1)
	a.Cbz(r8, g.exit, true)
	a.LoadU32(r8, r8, offShapeRecordID)
	a.LoadU32(rK, rC, offHdrAux32)
	a.Cmp(r8, rK, false)
	a.BCond(NE, g.exit)
	a.LoadU32(r8, r9, offSEP2)
	a.Cbz(r8, p1, false)
	g.refToPtr(r8, r8, rK)
	a.Load(rD, r9, offSES2)
	a.Cbz(rD, g.exit, true)
	a.LoadU32(rD, rD, offShapeRecordID)
	a.LoadU32(rK, r8, offHdrAux32)
	a.Cmp(rD, rK, false)
	a.BCond(NE, g.exit)
	a.MovRR(rS, r8)
	a.B(have)
	a.Bind(p1)
	a.MovRR(rS, rC)
	a.Bind(have)
	a.LoadS32(r8, r9, offSEIdx)
	a.CmpImm(r8, 0, true)
	a.BCond(LT, g.exit)
	a.LoadU32(r9, rS, offObjVals)
	a.Load(rK, rCtx, ncCageBase)
	a.AddLsl(rC, rK, r9, 3)
	a.AddLsl(rC, rC, r8, 3)
	a.B(ret)
	// As amd64's: none for the shape and the key, the object's own plain
	// data property of a table of no index.
	e := g.props()
	e.Fail = name
	e.Own(own, indexed, func() { a.B(ret) })
	g.dictRead(dict, own, ret, name)
}

// dictRead is amd64's: megaRead's read at a site that has not given up,
// whose entry is for dictionary objects, of such an object, as vm's
// dictRead makes it -- its own plain data property (own's scan), or the
// property the entry found on its prototypes, the object having none of
// the key. The site in rC, the object in rS, the instruction in rW; back at
// ret with the value's address in rC. A site with no such entry, and an
// object that is no dictionary, go to name. r8, r9, rD, rT and rK are its
// scratch.
func (g *armGen) dictRead(dict, own, ret, name Label) {
	a := g.a
	e := g.props()
	a.Bind(dict)
	e.Fail = name
	e.DictObject(rC)
	e.Fail = g.exit
	g.siteKey(rD)
	a.LoadU32(r9, rC, offPCP1)
	a.Cbz(r9, own, false)
	e.DictProto(func() { a.B(ret) })
}

// dictObject is amd64's: it exits unless the site in site has an entry
// for dictionary objects and the object in rS is one, and leaves the
// object's shape in r8. r9 and rK are its scratch.
func (g *armGen) dictObject(site Reg) { g.props().DictObject(site) }

// megaWrite is amd64's: set_prop's miss at a site that has given up, an
// ordinary object in rS and the value's address in rD -- an own plain
// writable data property of a table of no index written in place, or the
// realm's cache's addition made by addTransition's store at store, the
// next shape in r8. Anything else exits. r8, r9, rC, rT, rK and rW are its
// scratch, and the scratch's sI keeps the value's address.
func (g *armGen) megaWrite(miss, store, indexed, deep Label) {
	a := g.a
	found, chain, end := a.NewLabel(), a.NewLabel(), a.NewLabel()
	dsz := size("deepAdd")
	dict, given := a.NewLabel(), a.NewLabel()
	a.Bind(miss)
	g.site(rC)
	a.LoadU8(r8, rC, offPCFills)
	a.CmpImm(r8, int64(maxCacheFills), false)
	a.BCond(LO, dict)
	a.Bind(given)
	a.LoadU8(r8, rS, offHdrKind)
	a.CmpImm(r8, int64(ClassObject), false)
	a.BCond(NE, g.exit)
	g.siteKey(rC)
	a.ShiftImm(Lsr, r9, rC, 31, false)
	a.Cbnz(r9, g.exit, false)
	g.loadShape(r8, rS, r9, rK, g.exit)
	g.props().OwnWrite(indexed, deep, func() {
		// rW = slot addr, r8 = prop index, rD = &regs[B], rS = objPtr.
		// Load cageBase from rCtx (baseline's megaStep does not pin rCage).
		done := a.NewLabel()
		a.Load(r9, rD, 0)
		a.Store(rW, 0, r9)
		g.propBarrier(rS, r8, r9, done)
		a.Bind(done)
		g.next()
	})
	// An addition the realm's cache holds, as amd64's: the object's flags
	// first.
	a.Bind(deep)
	a.LoadU16(rK, rS, offHdrAux16)
	a.MovImm(rT, uint64(objExtensible|objPolyProto))
	a.Op(And, rK, rK, rT, false)
	a.CmpImm(rK, int64(objExtensible), false)
	a.BCond(NE, g.exit)
	g.loadShape(r8, rS, r9, rK, g.exit)
	g.sharedMix(r9, r8, rC, rK)
	a.ShiftImm(Lsr, r9, r9, 64-sharedCacheBits+deepWaysLog, true)
	a.ShiftImm(Lsl, r9, r9, deepWaysLog, true)
	a.MovImm(rK, uint64(dsz))
	a.Mul(r9, r9, rK)
	a.Load(rK, rCtx, ncRT)
	a.Load(rK, rK, offRtRealm)
	a.Load(rK, rK, off("Realm.deep"))
	a.Cbz(rK, g.exit, true)
	a.Op(Add, r9, r9, rK, true)
	for w := int32(0); w < 1<<deepWaysLog; w++ {
		next := a.NewLabel()
		a.LoadU32(rK, r9, w*dsz+off("deepAdd.key"))
		a.Cmp(rK, rC, false)
		a.BCond(NE, next)
		a.Load(rK, r9, w*dsz+off("deepAdd.from"))
		a.Cmp(r8, rK, true)
		a.BCond(NE, next)
		if w != 0 {
			a.AddImm(r9, r9, int64(w*dsz), true)
		}
		a.B(found)
		a.Bind(next)
	}
	a.B(g.exit)
	// Walk prototype chain against deepAdd.up ([8]Object, 4-byte Refs) and
	// deepAdd.shapes ([8]*shape, 8-byte pointers).
	a.Bind(found)
	a.Store(rCtx, scr(sI), rD)
	a.LoadU32(rW, r8, offShapeProto)
	a.LoadS32(rT, r9, off("deepAdd.n"))
	a.Store(rCtx, scr(sEnd), rT)
	a.MovImm(rC, 0) // index i = 0..n-1
	a.Bind(chain)
	g.cmpMem(rC, rCtx, scr(sEnd))
	a.BCond(HS, end)
	a.Cbz(rW, g.exit, false)
	a.AddLsl(r8, r9, rC, 2)
	a.LoadU32(rK, r8, off("deepAdd.up"))
	a.Cmp(rW, rK, false)
	a.BCond(NE, g.exit)
	g.refToPtr(rD, rW, rK)
	a.LoadU16(rK, rD, offHdrAux16)
	a.MovImm(rT, uint64(objPolyProto))
	a.Tst(rK, rT, false)
	a.BCond(NE, g.exit)
	a.AddLsl(r8, r9, rC, 3)
	a.Load(r8, r8, off("deepAdd.shapes"))
	a.Cbz(r8, g.exit, true)
	a.LoadU32(rW, r8, offShapeRecordID)
	a.LoadU32(rK, rD, offHdrAux32)
	a.Cmp(rW, rK, false)
	a.BCond(NE, g.exit)
	a.LoadU32(rW, r8, offShapeProto)
	a.AddImm(rC, rC, 1, true)
	a.B(chain)
	a.Bind(end)
	a.Cbnz(rW, g.exit, false)
	a.Load(r8, r9, off("deepAdd.next"))
	a.Load(rD, rCtx, scr(sI))
	a.B(store)
	// As amd64's: a site whose entry is for dictionary objects, and a
	// dictionary object, written as at a site that has given up.
	a.Bind(dict)
	g.dictObject(rC)
	a.B(given)
}

// indexFind is amd64's: vm's findOwn of the key in key in the table of the
// object in rS, whose layout has an index -- its recent entry, else its
// slots, what they say remembered in the recent entry. At found, i is the
// property's position and s the address of its key among the layout's;
// at absent, the object has none of the key. key is kept; s, i, t, u and v
// are its scratch.
func (g *armGen) indexFind(key, s, i, t, u, v Reg, found, absent Label) {
	g.props().IndexFind(key, s, i, t, u, v, found, absent)
}

// megaReadIndexed is amd64's: megaRead's own property of a table that has
// an index, the object in rS and the key in rD, back at ret with the
// value's address in rC.
func (g *armGen) megaReadIndexed(indexed, ret Label) {
	a := g.a
	g.props().OwnIndexed(indexed, func() { a.B(ret) })
}

// megaWriteIndexed is amd64's: megaWrite's own property of a table that
// has an index, the object in rS, the key in rC and the value's address in
// rD, written in place; a key the object has not goes on to deep.
func (g *armGen) megaWriteIndexed(indexed, deep Label) {
	a := g.a
	g.props().OwnWriteIndexed(indexed, deep, func() {
		// rW = slot addr, r8 = prop index, rD = &regs[B], rS = objPtr.
		done := a.NewLabel()
		a.Load(r9, rD, 0)
		a.Store(rW, 0, r9)
		g.propBarrier(rS, r8, r9, done)
		a.Bind(done)
		g.next()
	})
}

// props is amd64's: the emitter of propread's reads for the handler being
// emitted.
func (g *armGen) props() *propread.ARM64 {
	return &propread.ARM64{A: g.a, L: propLayout(), Fail: g.exit, Site: g.site, Realm: func(dst Reg) {
		g.a.Load(dst, rCtx, ncRT)
		g.a.Load(dst, dst, offRtRealm)
	}}
}
