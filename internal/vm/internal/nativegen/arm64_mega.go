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
	a.LoadU32(idx, s, off("shape.num"))
	a.EorLsl(idx, idx, key, 24)
	a.MovImm(tmp, 0x9e3779b97f4a7c15)
	a.Mul(idx, idx, tmp)
}

// megaReadSlot is amd64's: readSlot whose misses at a site that has
// given up are a megaRead's of their own.
func (g *armGen) megaReadSlot() {
	a := g.a
	miss, indexed := a.NewLabel(), a.NewLabel()
	name := a.NewLabel()
	g.megaMiss = miss
	g.noteMegaEntry(miss)
	g.readSlot()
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
	found, nocell, p1, have := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	own := a.NewLabel()
	dict := a.NewLabel()
	esz := size("sharedEntry")
	a.Bind(miss)
	g.site(rC)
	a.LoadU8(r8, rC, off("propCache.fills"))
	a.CmpImm(r8, int64(maxCacheFills), false)
	a.BCond(LO, dict)
	g.siteKey(rD)
	a.ShiftImm(Lsr, r9, rD, 31, false)
	a.Cbnz(r9, g.exit, false)
	a.Load(r8, rS, off("Object.shape"))
	a.Cbz(r8, name, true)
	g.sharedMix(r9, r8, rD, rK)
	a.ShiftImm(Lsr, r9, r9, 64-sharedCacheBits, true)
	a.AndImm(r9, r9, ^uint64(1), true)
	a.MovImm(rK, uint64(esz))
	a.Mul(r9, r9, rK)
	a.Load(rC, rCtx, ncRT)
	a.Load(rC, rC, rtRel(0))
	a.Load(rC, rC, offRealmShared)
	a.Cbz(rC, own, true)
	a.Op(Add, r9, r9, rC, true)
	for k := int32(0); k < 2; k++ {
		next := a.NewLabel()
		a.Load(rC, r9, k*esz+off("sharedEntry.shape"))
		a.Cmp(r8, rC, true)
		a.BCond(NE, next)
		a.LoadU32(rC, r9, k*esz+off("sharedEntry.key"))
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
	a.Load(rC, r9, off("sharedEntry.cell"))
	a.Cbz(rC, nocell, true)
	a.LoadU8(rC, rC, off("protoCell.valid"))
	a.Cbz(rC, g.exit, false)
	a.Load(rS, r9, off("sharedEntry.p2"))
	a.Cbz(rS, g.exit, true)
	a.B(have)
	a.Bind(nocell)
	a.Load(rC, r9, off("sharedEntry.p1"))
	a.Cbz(rC, have, true)
	a.Load(r8, rC, off("Object.shape"))
	a.Load(rK, r9, off("sharedEntry.s1"))
	a.Cmp(r8, rK, true)
	a.BCond(NE, g.exit)
	a.Load(r8, r9, off("sharedEntry.p2"))
	a.Cbz(r8, p1, true)
	a.Load(rD, r8, off("Object.shape"))
	a.Load(rK, r9, off("sharedEntry.s2"))
	a.Cmp(rD, rK, true)
	a.BCond(NE, g.exit)
	a.MovRR(rS, r8)
	a.B(have)
	a.Bind(p1)
	a.MovRR(rS, rC)
	a.Bind(have)
	a.LoadS32(rC, r9, off("sharedEntry.idx"))
	a.ShiftImm(Lsl, rC, rC, 4, true)
	a.Load(rK, rS, off("Object.valp"))
	a.Op(Add, rC, rC, rK, true)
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
	a.Load(r9, rC, off("propCache.p1"))
	a.Cbz(r9, own, true)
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
	a.LoadU8(r8, rC, off("propCache.fills"))
	a.CmpImm(r8, int64(maxCacheFills), false)
	a.BCond(LO, dict)
	a.Bind(given)
	a.LoadU8(r8, rS, offObjClass)
	a.CmpImm(r8, int64(ClassObject), false)
	a.BCond(NE, g.exit)
	g.siteKey(rC)
	a.ShiftImm(Lsr, r9, rC, 31, false)
	a.Cbnz(r9, g.exit, false)
	a.Load(r8, rS, off("Object.shape"))
	a.Cbz(r8, g.exit, true)
	g.props().OwnWrite(indexed, deep, func() {
		g.loadValue(rD)
		g.storeValue()
	})
	// An addition the realm's cache holds, as amd64's: the object's flags
	// first.
	a.Bind(deep)
	a.LoadU16(rK, rS, offObjFlags)
	a.MovImm(rT, uint64(objExtensible|objPolyProto))
	a.Op(And, rK, rK, rT, false)
	a.CmpImm(rK, int64(objExtensible), false)
	a.BCond(NE, g.exit)
	a.Load(r8, rS, off("Object.shape"))
	a.Cbz(r8, g.exit, true)
	g.sharedMix(r9, r8, rC, rK)
	a.ShiftImm(Lsr, r9, r9, 64-sharedCacheBits+deepWaysLog, true)
	a.ShiftImm(Lsl, r9, r9, deepWaysLog, true)
	a.MovImm(rK, uint64(dsz))
	a.Mul(r9, r9, rK)
	a.Load(rK, rCtx, ncRT)
	a.Load(rK, rK, rtRel(0))
	a.Load(rK, rK, offRealmDeep)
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
	a.Bind(found)
	a.Store(rCtx, scr(sI), rD)
	a.Load(rW, r8, off("shape.proto"))
	a.LoadS32(rC, r9, off("deepAdd.n"))
	a.AddImm(r8, r9, int64(off("deepAdd.up")), true)
	a.Bind(chain)
	a.Cbz(rC, end, false)
	a.Load(rK, r8, 0)
	a.Cmp(rW, rK, true)
	a.BCond(NE, g.exit)
	a.Load(rD, rW, off("Object.shape"))
	a.Load(rK, r8, off("deepAdd.shapes")-off("deepAdd.up"))
	a.Cmp(rD, rK, true)
	a.BCond(NE, g.exit)
	a.LoadU16(rD, rW, offObjFlags)
	a.MovImm(rT, uint64(objPolyProto))
	a.Tst(rD, rT, false)
	a.BCond(NE, g.exit)
	a.Load(rW, rW, off("Object.shape"))
	a.Load(rW, rW, off("shape.proto"))
	a.AddImm(r8, r8, 8, true)
	a.SubsImm(rC, rC, 1, false)
	a.B(chain)
	a.Bind(end)
	a.Cbnz(rW, g.exit, true)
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
	g.props().OwnWriteIndexed(indexed, deep, func() {
		g.loadValue(rD)
		g.storeValue()
	})
}

// props is amd64's: the emitter of propread's reads for the handler being
// emitted.
func (g *armGen) props() *propread.ARM64 {
	return &propread.ARM64{A: g.a, L: propLayout(), Fail: g.exit, Site: g.site, Realm: func(dst Reg) {
		g.a.Load(dst, rCtx, ncRT)
		g.a.Load(dst, dst, rtRel(0))
	}}
}
