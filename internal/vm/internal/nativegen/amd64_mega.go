package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/propread"
)

// The megamorphic paths of get_prop and set_prop: a site whose cache has
// given up (maxCacheFills) answered by the realm's caches of such sites,
// which Go fills as it makes their reads and writes -- the reads' by the
// object's shape and the key (vm's sharedProp, sharedCache), the
// additions' with the chain they were made along (vm's deepStore,
// deepAdds) -- as V8's interpreter's handlers probe its stub cache. A
// site that has not given up, or one the caches say nothing of, exits as
// before. They are laid out after every other code of the block, so that
// they move none of it: the handlers' misses reach them by jumps that had
// gone to the exit, of the same length.

// siteKey puts the key the instruction in RAX names, names[siteName[C]],
// in dst, as arrayLength reads it. R9 is its scratch.
func (g *nativeGen) siteKey(dst Reg) {
	a := g.a
	a.MovRR(dst, RAX)
	a.ShiftImm(Shr, dst, 48, true)
	a.Load(R9, RDI, ncRC)
	a.Load(R9, R9, offRCSiteName)
	a.LeaIdx(R9, R9, dst, 4, 0)
	a.LoadU32(dst, R9, 0)
	a.Load(R9, RDI, ncCC)
	a.Load(R9, R9, offCCNames)
	a.LeaIdx(R9, R9, dst, 4, 0)
	a.LoadU32(dst, R9, 0)
}

// sharedMix puts in idx the multiplication sharedProp and deepSetOf index
// their caches by, of the shape in s, not nil, and the key in key:
// (s's number ^ key<<24) * 0x9e3779b97f4a7c15. tmp is its scratch.
func (g *nativeGen) sharedMix(idx, s, key, tmp Reg) {
	a := g.a
	a.LoadU32(idx, s, off("shape.num"))
	a.MovRR(tmp, key)
	a.ShiftImm(Shl, tmp, 24, true)
	a.Op(Xor, idx, tmp, true)
	a.MovImm(tmp, 0x9e3779b97f4a7c15)
	a.Imul(idx, tmp)
}

// megaReadSlot is readSlot at a read's site whose misses, the site having
// given up, are megaRead's: get_prop's and get_method's, get_method_w's and
// get_prop_next's two -- each a megaRead of its own, laid out after every
// other code, the index's finding after them all (megaIdx), as the
// handlers were given them.
func (g *nativeGen) megaReadSlot() {
	a := g.a
	miss, indexed := a.NewLabel(), a.NewLabel()
	g.megaMiss = miss
	g.noteMegaEntry(miss)
	g.readSlot()
	ret := g.megaRet
	g.megaMiss, g.megaRet = 0, 0
	name := g.exit
	if g.s == nil {
		// A function's name last, of an object megaRead has found to be
		// no ordinary one (ownName): a read of an ordinary object that
		// megaRead answers asks nothing for it. A stencil leaves it to
		// the handler.
		name = a.NewLabel()
		g.final = append(g.final, func() { g.ownName(name, ret) })
	}
	g.mega = append(g.mega, func() { g.megaRead(miss, ret, indexed, name) })
	g.megaIdx = append(g.megaIdx, func() { g.megaReadIndexed(indexed, ret) })
}

// noteMegaEntry records l, the megamorphic step of the handler being
// emitted, where its operation is one of megaEntryOps. The step's entry is
// a contract with baseline code, which enters it past the handler's own
// entry and its checks, at a miss of its own: RDI the context, RBX the
// instruction's address in the register code and RAX the instruction, as
// at the handler's entry; R12, R13, R15, R10 and R11 the frame's
// registers, the table, the site caches, the tag base and the budget, as
// the handlers keep them; RSI the object, an ordinary object (get_prop's
// and get_method_w's B, set_prop's A); for get_method_w the receiver also
// in the scratch's sV0, which the handler keeps it in; for set_prop RDX
// the address of the value's register. The step goes on as the handler
// does from there: the answer stored and the next instruction dispatched
// by R13, or an exit.
func (g *nativeGen) noteMegaEntry(l Label) {
	if g.s != nil {
		return
	}
	for i, op := range megaEntryOps {
		if g.op == op && g.megaEntry[i] == 0 {
			g.megaEntry[i] = l
		}
	}
}

// megaRead is a read's miss at a site that has given up (megaReadSlot),
// from readSlot at miss, the object in RSI and the instruction in RAX: the
// read answered by the realm's shared cache (vm's sharedProp), its pair of
// entries for the object's shape and the key, the entry's holder found as
// its holder method finds it, or, where it has none, by the object's own
// table, back at ret with the value's address in RCX, as readSlot leaves
// it. An object that is no ordinary one, or has no layout, and that the
// cache has no entry for goes to name (ownName), RSI and RAX as they were:
// the cache has none for a function's name while the function answers it
// itself (vm's synthesizes). Anything else exits. R8, R9, RDX and RSI are
// its scratch.
func (g *nativeGen) megaRead(miss, ret, indexed, name Label) {
	a := g.a
	found, nocell, p1, have := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	own := a.NewLabel()
	dict := a.NewLabel()
	esz := size("sharedEntry")
	a.Bind(miss)
	// The site again: its entries' probe has left another there.
	g.site(RCX)
	a.LoadU8(R8, RCX, off("propCache.fills"))
	a.OpImm(Cmp, R8, maxCacheFills, false)
	a.Jcc(CondB, dict)
	g.siteKey(RDX)
	// An index, which sharedProp answers nothing of.
	a.MovRR32(R9, RDX)
	a.ShiftImm(Shr, R9, 31, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RSI, off("Object.shape"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, name)
	g.sharedMix(R9, R8, RDX, RCX)
	a.ShiftImm(Shr, R9, 64-sharedCacheBits, true)
	a.OpImm(And, R9, -2, true)
	a.MovImm(RCX, uint64(esz))
	a.Imul(R9, RCX)
	a.Load(RCX, RDI, ncRT)
	a.Load(RCX, RCX, rtRel(0))
	a.Load(RCX, RCX, offRealmShared)
	// None made yet: a site's own reads are ownScan's, which fill none.
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, own)
	a.Op(Add, R9, RCX, true)
	// The pair's entries, each of the shape and the key.
	for k := int32(0); k < 2; k++ {
		next := a.NewLabel()
		a.CmpMem(R8, R9, k*esz+off("sharedEntry.shape"), true)
		a.Jcc(CondNE, next)
		a.LoadU32(RCX, R9, k*esz+off("sharedEntry.key"))
		a.Op(Cmp, RCX, RDX, false)
		a.Jcc(CondNE, next)
		if k != 0 {
			a.OpImm(Add, R9, esz, true)
		}
		a.Jmp(found)
		a.Bind(next)
	}
	a.Jmp(own)
	// The holder: by the chain's cell, valid, its p2; or the object, or
	// its p1 of s1, or p1's p2 of s2.
	a.Bind(found)
	a.Load(RCX, R9, off("sharedEntry.cell"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, nocell)
	a.LoadU8(RCX, RCX, off("protoCell.valid"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	a.Load(RSI, R9, off("sharedEntry.p2"))
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, g.exit)
	a.Jmp(have)
	a.Bind(nocell)
	a.Load(RCX, R9, off("sharedEntry.p1"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, have)
	a.Load(R8, RCX, off("Object.shape"))
	a.CmpMem(R8, R9, off("sharedEntry.s1"), true)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, R9, off("sharedEntry.p2"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, p1)
	a.Load(RDX, R8, off("Object.shape"))
	a.CmpMem(RDX, R9, off("sharedEntry.s2"), true)
	a.Jcc(CondNE, g.exit)
	a.MovRR(RSI, R8)
	a.Jmp(have)
	a.Bind(p1)
	a.MovRR(RSI, RCX)
	a.Bind(have)
	a.LoadS32(RCX, R9, off("sharedEntry.idx"))
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, RSI, off("Object.valp"))
	a.Jmp(ret)
	// None for the shape and the key: the object's own plain data
	// property, of an ordinary object's table of no index, found by its
	// keys as plainOwnAt finds it -- a site's own reads, which the shared
	// cache never holds (vm's ownScan answers them first).
	e := g.props()
	e.Fail = name
	e.Own(own, indexed, func() { a.Jmp(ret) })
	g.dictRead(dict, own, ret, name)
}

// dictRead is megaRead's read at a site that has not given up, whose entry
// is for dictionary objects (vm's dictShape: one entry for every object
// whose layout is its own), of such an object, as vm's dictRead makes it:
// its own plain data property, found by own's scan of its table; or,
// where the entry names prototypes, the object having no property of the
// key, the property the entry found on them, each of its shape. The site
// in RCX, the object in RSI and the instruction in RAX; back at ret with
// the value's address in RCX. A site with no such entry, and an object that
// is no dictionary, go to name (megaRead). Anything else exits, Go's
// dictRead then answering as before. R8, R9 and RDX are its scratch.
func (g *nativeGen) dictRead(dict, own, ret, name Label) {
	a := g.a
	e := g.props()
	a.Bind(dict)
	e.Fail = name
	e.DictObject(RCX)
	e.Fail = g.exit
	g.siteKey(RDX)
	a.Load(R9, RCX, off("propCache.p1"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, own)
	e.DictProto(func() {
		a.MovRR(RCX, R8)
		a.Jmp(ret)
	})
}

// dictObject exits unless the site in site has an entry for dictionary
// objects and the object in RSI is one (vm's dictObject): an ordinary
// object, whose layout is its own, not the global object, its prototype
// its layout's. It leaves the object's shape in R8. R9 is its scratch.
func (g *nativeGen) dictObject(site Reg) { g.props().DictObject(site) }

// megaWrite is set_prop's miss at a site that has given up, from
// arrayLength at miss, an ordinary object in RSI and the value's address
// in RDX, as setPropCached makes such a write: a plain
// writable data property the object has in a table small enough to scan,
// written in place (where its layout is not one RegExp's methods' fast
// paths trust, pristine, which Go tells it is no longer); or the addition
// the realm's cache of additions holds for the object's shape and the key
// (vm's deepStore), where the object is extensible and its prototypes are
// the entry's, each of its shape, the last's prototype none -- made by
// addTransition's store at store, as the site's own transition's, the
// entry's next shape in R8, room and the barrier as there. Anything else
// exits. R8, R9, RAX and RCX are its scratch, and the scratch's sI keeps
// the value's address.
func (g *nativeGen) megaWrite(miss, store, indexed, deep Label) {
	a := g.a
	found, chain, end := a.NewLabel(), a.NewLabel(), a.NewLabel()
	dsz := size("deepAdd")
	dict, given := a.NewLabel(), a.NewLabel()
	a.Bind(miss)
	// The site again: its entries' probe has left another there.
	g.site(RCX)
	a.LoadU8(R8, RCX, off("propCache.fills"))
	a.OpImm(Cmp, R8, maxCacheFills, false)
	a.Jcc(CondB, dict)
	a.Bind(given)
	a.LoadU8(R8, RSI, offObjClass)
	a.OpImm(Cmp, R8, int32(ClassObject), false)
	a.Jcc(CondNE, g.exit)
	g.siteKey(RCX)
	a.MovRR32(R9, RCX)
	a.ShiftImm(Shr, R9, 31, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RSI, off("Object.shape"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	g.props().OwnWrite(indexed, deep, func() {
		g.loadValue(RDX)
		g.storeValue()
	})
	// An addition the realm's cache holds, to an object extensible and of
	// its prototype in its layout, which the cache holds none for else
	// (fillDeepStore): its set, deepWays entries, by the shape and the key.
	a.Bind(deep)
	a.LoadU16(RAX, RSI, offObjFlags)
	a.OpImm(And, RAX, int32(objExtensible|objPolyProto), false)
	a.OpImm(Cmp, RAX, int32(objExtensible), false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RSI, off("Object.shape"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	g.sharedMix(R9, R8, RCX, RAX)
	a.ShiftImm(Shr, R9, 64-sharedCacheBits+deepWaysLog, true)
	a.ShiftImm(Shl, R9, deepWaysLog, true)
	a.MovImm(RAX, uint64(dsz))
	a.Imul(R9, RAX)
	a.Load(RAX, RDI, ncRT)
	a.Load(RAX, RAX, rtRel(0))
	a.Load(RAX, RAX, offRealmDeep)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, g.exit)
	a.Op(Add, R9, RAX, true)
	for w := int32(0); w < 1<<deepWaysLog; w++ {
		next := a.NewLabel()
		a.LoadU32(RAX, R9, w*dsz+off("deepAdd.key"))
		a.Op(Cmp, RAX, RCX, false)
		a.Jcc(CondNE, next)
		a.CmpMem(R8, R9, w*dsz+off("deepAdd.from"), true)
		a.Jcc(CondNE, next)
		if w != 0 {
			a.OpImm(Add, R9, w*dsz, true)
		}
		a.Jmp(found)
		a.Bind(next)
	}
	a.Jmp(g.exit)
	// Its chain the entry's: each prototype the one it names, of its
	// shape, none past the last.
	a.Bind(found)
	a.Store(RDI, scr(sI), RDX)
	a.Load(RAX, R8, off("shape.proto"))
	a.LoadS32(RCX, R9, off("deepAdd.n"))
	a.Lea(R8, R9, off("deepAdd.up"))
	a.Bind(chain)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, end)
	a.CmpMem(RAX, R8, 0, true)
	a.Jcc(CondNE, g.exit)
	a.Load(RDX, RAX, off("Object.shape"))
	a.CmpMem(RDX, R8, off("deepAdd.shapes")-off("deepAdd.up"), true)
	a.Jcc(CondNE, g.exit)
	a.LoadU16(RDX, RAX, offObjFlags)
	a.OpImm(And, RDX, int32(objPolyProto), false)
	a.Jcc(CondNE, g.exit)
	// The prototype's own prototype, its layout's: a shape it has, which
	// the entry's says.
	a.Load(RAX, RAX, off("Object.shape"))
	a.Load(RAX, RAX, off("shape.proto"))
	a.OpImm(Add, R8, 8, true)
	a.OpImm(Sub, RCX, 1, true)
	a.Jmp(chain)
	a.Bind(end)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, R9, off("deepAdd.next"))
	a.Load(RDX, RDI, scr(sI))
	a.Jmp(store)
	// A site that has not given up, whose entry is for dictionary objects
	// (vm's dictShape), and a dictionary object: written as at a site that
	// has, as vm's setPropCached writes a plain writable property such an
	// entry finds.
	a.Bind(dict)
	g.dictObject(RCX)
	a.Jmp(given)
}

// indexFind is vm's findOwn of the key in key in the table of the object in
// RSI, whose layout has an index (more than linearScanLimit properties):
// the index's recent entry for the key, what it says checked against the
// table, as findOwn checks it; or else the index's slots, probed as
// slotTable.get probes them, what they say remembered in the recent entry
// as findOwn remembers it -- a key and a position, no pointer. At found, i
// is the property's position and s the address of its key among the
// layout's; at absent, the object has no property of the key. key is kept;
// s, i and t are its scratch, and the scratch's sEnd holds the key while
// the slots are probed.
func (g *nativeGen) indexFind(key, s, i, t Reg, found, absent Label) {
	g.props().IndexFind(key, s, i, t, found, absent)
}

// megaReadIndexed is megaRead's read of the object's own property where
// its table has an index, from indexed, the object in RSI and the key in
// RDX: found as vm's findOwn finds it (indexFind), a plain data property
// back at ret with the value's address in RCX. A key the object has not,
// or of no plain data property, exits.
func (g *nativeGen) megaReadIndexed(indexed, ret Label) {
	a := g.a
	g.props().OwnIndexed(indexed, func() { a.Jmp(ret) })
}

// megaWriteIndexed is megaWrite's write of the object's own property
// where its table has an index, from indexed, the object in RSI, the key
// in RCX and the value's address in RDX: a plain writable data property
// found as vm's findOwn finds it (indexFind) written in place, its layout
// not pristine, as megaWrite's scan writes one; a key the object has not
// goes on to deep, the realm's cache of additions; anything else exits.
func (g *nativeGen) megaWriteIndexed(indexed, deep Label) {
	g.props().OwnWriteIndexed(indexed, deep, func() {
		g.loadValue(RDX)
		g.storeValue()
	})
}

// props is the emitter of the reads propread holds for the handler being
// emitted: its exit, its site again from the instruction, its realm from
// the context.
func (g *nativeGen) props() *propread.AMD64 {
	return &propread.AMD64{A: g.a, L: propLayout(), Fail: g.exit, Site: g.site, Realm: func(dst Reg) {
		g.a.Load(dst, RDI, ncRT)
		g.a.Load(dst, dst, rtRel(0))
	}}
}
