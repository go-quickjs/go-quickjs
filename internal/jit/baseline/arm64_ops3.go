//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/propread"
)

// The arm64 templates of property reads through the caches: the inline
// entry, the shared lookups of prototypes and polymorphic entries, the
// realm's shared cache and the objects' own tables, and methods
// (amd64_ops.go's in amd64's).

// readSlot puts in x4 the address of the slot the site's cache entry, at
// x1, finds for the object at x3: the object's own, or a prototype's its
// entry names and still holds, as the handlers' readSlot finds it but for
// a polymorphic site's other entries, which miss. A getter's, or a chain
// whose validity cell has gone, misses; the shared cache's miss goes to
// goMiss where it is not -1, as amd64's.
func (c *Compiler) readSlot(miss, goMiss Label, C int) {
	a := &c.a
	l := c.l
	kind := c.icKind(C)
	if kind == ICDict {
		if key := c.dictKey(C); key != 0 {
			// The entry for dictionary objects, as amd64's.
			back, other, holder := a.NewLabel(), a.NewLabel(), a.NewLabel()
			a.MovImm(x2, uint64(key))
			c.link(back)
			a.AdrJump(x0, other)
			c.jmpTo(c.dictRoutine())
			c.laterK(coldItem{f: ckRoutine2, l: labs(other, holder, miss, c.protoRoutine())})
			c.laterK(coldItem{f: ckDictHolder, l: labs(holder, back)})
			a.Bind(back)
			return
		}
	}
	holder, proto := a.NewLabel(), a.NewLabel()
	if kind == ICOwn {
		a.Load(x4, x1, l.CacheOwnShape)
		c.shapeMatch(x3, x4, x5, proto)
	} else {
		// A prototype's property, the entry's kind at the compile: its
		// checks in line, as the shared lookup makes them; the entry of
		// another kind by then, or a check that fails, the shared
		// lookup's, which finds the holder or the miss.
		a.Load(x4, x1, l.CacheShape)
		c.shapeMatch(x3, x4, x5, proto)
		a.LoadU8(x6, x1, l.CacheGetter)
		a.Cbnz(x6, proto, false)
		switch kind {
		case ICCell:
			a.Load(x4, x1, l.CacheCell)
			a.Cbz(x4, proto, true)
			a.LoadU8(x6, x4, l.CellValid)
			a.Cbz(x6, proto, false)
			a.LoadU32(x4, x1, l.CacheP2)
			a.Cbz(x4, proto, false)
			a.CmpImm(x4, -1, false)
			a.BCond(EQ, proto)
			c.refToPtr(x3, x4, x5)
		case ICProto1, ICProto2:
			a.Load(x6, x1, l.CacheCell)
			a.Cbnz(x6, proto, true)
			a.LoadU32(x4, x1, l.CacheP1)
			a.Cbz(x4, proto, false)
			c.refToPtr(x4, x4, x5)
			a.Load(x5, x1, l.CacheS1)
			c.shapeMatch(x4, x5, x2, proto)
			a.LoadU32(x5, x1, l.CacheP2)
			if kind == ICProto1 {
				a.Cbnz(x5, proto, false)
				a.MovRR(x3, x4)
			} else {
				a.Cbz(x5, proto, false)
				a.CmpImm(x5, -1, false)
				a.BCond(EQ, proto)
				c.refToPtr(x5, x5, x2)
				a.Load(x4, x1, l.CacheS2)
				c.shapeMatch(x5, x4, x2, proto)
				a.MovRR(x3, x5)
			}
		}
	}
	a.Bind(holder)
	a.LoadS32(x4, x1, l.CacheIdx)
	c.propSlotAddr(x4, x3, x4, x5)
	slot := a.NewLabel()
	a.Bind(slot)
	routine := c.protoRoutine()
	var key uint32
	mega := false
	if l.SharedSize != 0 {
		key, mega = c.siteKey(C)
	}
	if !mega {
		c.laterK(coldItem{f: ckRoutine2, l: labs(proto, holder, miss, routine)})
		return
	}
	c.megaRoutine()
	shared := miss
	if goMiss >= 0 {
		// The shared cache's miss is Go's (prop.go).
		shared = goMiss
	}
	c.laterK(coldItem{f: ckMegaRead, l: labs(proto, holder, shared, slot), n: uint64(key) | uint64(uint32(miss))<<32})
}

// layRoutine2 is amd64's (amd64_ops.go): k.l[0], the routine k.l[3], on
// at k.l[1] (lnk) or k.l[2] (x0).
func (c *Compiler) layRoutine2(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	a.EmitRoutine2(lnk, x0, k.lab(1), k.lab(2), k.lab(3))
}

// layMegaRead is amd64's (amd64_ops.go).
func (c *Compiler) layMegaRead(k *coldItem) {
	a := &c.a
	l := c.l
	other, filling := a.NewLabel(), a.NewLabel()
	a.Bind(k.lab(0))
	c.link(k.lab(1))
	// A site that has not given up its entries yet (MaxFills): its misses
	// the handler's, which fills them (amd64's layMegaRead).
	a.LoadU8(x4, x1, l.CacheFills)
	a.CmpImm(x4, int64(l.MaxFills), false)
	a.BCond(LO, filling)
	a.AdrJump(x0, other)
	c.jmpTo(c.protoRoutine())
	a.Bind(filling)
	a.AdrJump(x0, Label(int32(k.n>>32)))
	c.jmpTo(c.protoRoutine())
	a.Bind(other)
	a.MovImm(x2, uint64(uint32(k.n)))
	c.link(k.lab(3))
	a.AdrJump(x0, k.lab(2))
	c.jmpTo(c.megaRoutine())
}

// sharedPair puts in x5 the address of the pair of the realm's shared
// cache's entries the shape in x4 and the key in w2 index: (shape>>4 ^
// key<<24) * 0x9e3779b97f4a7c15, its top bits the pair's index, shifted by
// down more, then up by up; where the realm has none, it goes to none. It
// uses x1.
func (c *Compiler) sharedPair(down, up uint8, esz int32, field int32, none Label) {
	a := &c.a
	l := c.l
	noShape := a.NewLabel()
	a.MovImm(x5, 0)
	a.Cbz(x4, noShape, true)
	a.LoadU32(x5, x4, l.ShapeNum)
	a.Bind(noShape)
	a.ShiftImm(a64.Lsl, x1, x2, 24, true)
	a.Op(a64.Eor, x5, x5, x1, true)
	c.lit(x1, 0x9e3779b97f4a7c15)
	a.Mul(x5, x5, x1)
	a.ShiftImm(a64.Lsr, x5, x5, uint8(64-l.SharedBits)+down, true)
	if up > 0 {
		a.ShiftImm(a64.Lsl, x5, x5, up, true)
	} else {
		a.AndImm(x5, x5, ^uint64(1), true)
	}
	a.MovImm(x1, uint64(esz))
	a.Mul(x5, x5, x1)
	a.Load(x1, ctx, l.CtxRT)
	a.Load(x1, x1, l.RtRealm)
	a.Load(x1, x1, field)
	a.Cbz(x1, none, true)
	a.Op(a64.Add, x5, x5, x1, true)
}

// ownScan finds, in the object at x3's table of no index (its shape in
// x4), the key in w2: an ordinary object's own plain data property, found
// by its keys as the handlers' scan finds it, writable where write; on at
// lnk with its value's address in out, at none where the table has no such
// key, at fail where the key is not of a plain property. It uses x1, x4,
// x5 and x6.
func (c *Compiler) ownScan(out Reg, write bool, none, fail Label) {
	a := &c.a
	l := c.l
	loop, next := a.NewLabel(), a.NewLabel()
	c.loadValn(x5, x3, x6)
	a.Load(x1, x4, l.ShapeKeys)
	a.Bind(loop)
	a.Cbz(x5, none, true)
	a.LoadU32(x4, x1, l.KeyKey)
	a.Cmp(x4, x2, false)
	a.BCond(NE, next)
	a.LoadU8(x4, x1, l.KeyFlags)
	c.keyPlain(x4, write, fail)
	c.loadValn(x4, x3, x6)
	a.Op(a64.Sub, x4, x4, x5, true)
	c.propSlotAddr(out, x3, x4, x6)
	a.Br(lnk)
	a.Bind(next)
	a.AddImm(x1, x1, int64(l.KeySize), true)
	a.SubsImm(x5, x5, 1, true)
	a.B(loop)
}

// keyPlain goes to fail where the key flags in r are not a plain data
// property's (or, where write, those of a writable one that compiled code
// did not take as constant).
func (c *Compiler) keyPlain(r Reg, write bool, fail Label) {
	a := &c.a
	l := c.l
	if !write {
		a.TstImm(r, uint64(l.KeyOdd), false)
		a.BCond(NE, fail)
		return
	}
	a.AndImm(r, r, uint64(l.KeyOdd|l.KeyWritable|l.KeyTaken), false)
	a.CmpImm(r, int64(l.KeyWritable), false)
	a.BCond(NE, fail)
}

// indexFind finds the key in w2 in the object at x3's indexed table, its
// index in x4, as the handlers' indexFind finds it -- the index's recent
// entry for the key, confirmed by the table; else the slots from the
// key's home on, what they say remembered in the recent entry -- a plain
// data property's (writable where write): on at lnk with its value's
// address in out, at none where the table has no such key, at fail where
// the key is not of a plain property. It uses x1, x4, x5, x6 and x8.
func (c *Compiler) indexFind(out Reg, write bool, none, fail Label) {
	a := &c.a
	l := c.l
	slots, loop, hit, empty, rem, remember := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	recent := func(dst, idx Reg) {
		a.AndImm(dst, x2, 15, false)
		a.AddLsl(dst, idx, dst, 3)
		a.AddImm(dst, dst, int64(l.IdxRecent), true)
	}
	recent(x5, x4)
	a.LoadU32(x6, x5, 0)
	a.Cmp(x2, x6, false)
	a.BCond(NE, slots)
	a.LoadS32(x1, x5, 4)
	a.B(remember)
	a.Bind(slots)
	// x5 the entries, x4 their mask, x1 the entry.
	a.Load(x5, x4, l.IdxSlots)
	a.Load(x4, x4, l.IdxSlots+8)
	a.SubsImm(x4, x4, 1, true)
	a.MovImm(x1, uint64(uint32(l.SlotHomeMul)))
	a.MulW(x1, x1, x2)
	a.ShiftImm(a64.Lsr, x1, x1, uint8(l.SlotHomeShift), false)
	a.Bind(loop)
	a.Op(a64.And, x1, x1, x4, true)
	a.LoadIdx(x8, x5, x1, true)
	a.Cmp(x8, x2, false)
	a.BCond(EQ, hit)
	a.ShiftImm(a64.Lsr, x8, x8, 32, true)
	a.CmpImm(x8, int64(l.SlotEmpty), false)
	a.BCond(EQ, empty)
	a.AddImm(x1, x1, 1, true)
	a.B(loop)
	a.Bind(hit)
	a.AddLsl(x8, x5, x1, 3)
	a.LoadS32(x1, x8, 4)
	a.CmpImm(x1, 0, true)
	a.BCond(GE, rem)
	a.Bind(empty)
	a.MovImm(x1, ^uint64(0))
	a.Bind(rem)
	// What the slots say, remembered: the key and its position or -1.
	c.loadObjShape(x4, x3, x5, fail)
	a.Load(x4, x4, l.ShapeIndex)
	recent(x5, x4)
	a.Store32(x5, 0, x2)
	a.Store32(x5, 4, x1)
	a.Bind(remember)
	// x1 the position: checked against the table.
	a.CmpImm(x1, 0, true)
	a.BCond(LT, none)
	c.loadValn(x5, x3, x4)
	a.Cmp(x1, x5, true)
	a.BCond(HS, none)
	c.loadObjShape(x4, x3, x5, fail)
	a.Load(x4, x4, l.ShapeKeys)
	a.AddLsl(x4, x4, x1, 3)
	a.LoadU32(x6, x4, l.KeyKey)
	a.Cmp(x2, x6, false)
	a.BCond(NE, none)
	a.LoadU8(x5, x4, l.KeyFlags)
	c.keyPlain(x5, write, fail)
	c.propSlotAddr(out, x3, x1, x5)
	a.Br(lnk)
}

// megaRoutine is the compile's read of the realm's shared cache, of the
// object at x3 and the key in w2, as the handlers' megaRead reads it: the
// pair of entries the object's shape and the key index, one of the shape
// and the key, its holder found as the entry says -- by its chain's
// validity cell, or the object, or its prototype of the entry's shape, or
// that one's -- or, where none is, the object's own plain data property
// (ownScan, indexFind); on at lnk with the value's address in x4; anything
// else on at x0, a miss. It uses x1, x2, x4, x5, x6 and x8.
func (c *Compiler) megaRoutine() Label {
	if c.mega >= 0 {
		return c.mega
	}
	if c.sharedRoutine(&c.mega, rMega) {
		return c.mega
	}
	a := &c.a
	c.mega = a.NewLabel()
	c.laterK(coldItem{f: ckMegaRoutine})
	return c.mega
}

// megaWriteRoutine is the compile's write of an object's own plain
// writable data property, the object at x3 and the key in w2, found in
// its table by a scan or by its index as megaRoutine finds one to read,
// its layout not one RegExp's fast paths trust (pristine), or of an
// addition the realm's cache of additions holds: on at lnk with the slot's
// address in x0; anything else on at x0, a miss. It uses x1, x2, x4, x5,
// x6, x8 and x9.
func (c *Compiler) megaWriteRoutine() Label {
	if c.megaW >= 0 {
		return c.megaW
	}
	if c.sharedRoutine(&c.megaW, rMegaW) {
		return c.megaW
	}
	a := &c.a
	c.megaW = a.NewLabel()
	c.laterK(coldItem{f: ckMegaWriteRoutine})
	return c.megaW
}

// dictRoutine is amd64's: the read of a site's entry for dictionary
// objects at x1, for the object at x3 and the key in x2 (propread), on at
// lnk with the slot's address in x4, or else at x0 with the entry's
// address in x1 again.
func (c *Compiler) dictRoutine() Label {
	if c.dict >= 0 {
		return c.dict
	}
	if c.sharedRoutine(&c.dict, rDict) {
		return c.dict
	}
	a := &c.a
	c.dict = a.NewLabel()
	c.laterK(coldItem{f: ckDictRoutine})
	return c.dict
}

// layDictRoutine is dictRoutine's routine, laid with the cold code.
func (c *Compiler) layDictRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	none, own, indexed := a.NewLabel(), a.NewLabel(), a.NewLabel()
	e := c.propsARM64(none)
	back := func() {
		a.MovRR(x4, x1)
		a.Br(lnk)
	}
	a.Bind(c.dict)
	a.Store(ctx, l.CtxScrSite, x1)
	e.DictObject(x1)
	a.LoadU32(x5, x1, l.Props.CacheP1)
	a.Cbz(x5, own, false)
	e.DictProto(back)
	e.Own(own, indexed, back)
	e.OwnIndexed(indexed, back)
	a.Bind(none)
	a.Load(x1, ctx, l.CtxScrSite)
	a.Br(x0)
}

// dictWriteRoutine is amd64's: the write of a site's entry for
// dictionary objects at x1, for the object at x3 and the key in x2
// (propread's OwnWrite), on at lnk with the slot's address in x0, or else
// at x0 as it came with the entry's address in x1 again.
func (c *Compiler) dictWriteRoutine() Label {
	if c.dictW >= 0 {
		return c.dictW
	}
	if c.sharedRoutine(&c.dictW, rDictW) {
		return c.dictW
	}
	a := &c.a
	c.dictW = a.NewLabel()
	c.laterK(coldItem{f: ckDictWriteRoutine})
	return c.dictW
}

// layDictWriteRoutine is dictWriteRoutine's routine, laid with the cold code.
func (c *Compiler) layDictWriteRoutine(k *coldItem) {
	a := &c.a
	none, indexed := a.NewLabel(), a.NewLabel()
	e := c.propsARM64(none)
	done := func() { a.Br(lnk) }
	a.Bind(c.dictW)
	c.layDictWrite(&e, indexed, none, done)
}

// layDictWrite is dictWriteRoutine's body, the key in x2.
func (c *Compiler) layDictWrite(e *propread.ARM64, indexed, none Label, done func()) {
	a := &c.a
	l := c.l
	a.Store(ctx, l.CtxScrSite, x1)
	a.Store(ctx, l.CtxScrMiss, x0)
	e.DictObject(x1)
	a.MovRR(x1, x2)
	e.OwnWrite(indexed, none, done)
	e.OwnWriteIndexed(indexed, none, done)
	a.Bind(none)
	a.Load(x1, ctx, l.CtxScrSite)
	a.Load(x0, ctx, l.CtxScrMiss)
	a.Br(x0)
}

// dictWriteMissRoutine is amd64's: setRoutine's miss, the write of the
// entry for dictionary objects at x1 where it is one, the key found from
// the entry's place; else on at x0.
func (c *Compiler) dictWriteMissRoutine() Label {
	if c.dictWMiss >= 0 {
		return c.dictWMiss
	}
	if c.sharedRoutine(&c.dictWMiss, rDictWMiss) {
		return c.dictWMiss
	}
	a := &c.a
	c.dictWMiss = a.NewLabel()
	c.laterK(coldItem{f: ckDictWriteMissRoutine})
	return c.dictWMiss
}

// layDictWriteMissRoutine is dictWriteMissRoutine's routine, laid with the cold code.
func (c *Compiler) layDictWriteMissRoutine(k *coldItem) {
	a := &c.a
	none, indexed, miss := a.NewLabel(), a.NewLabel(), a.NewLabel()
	e := c.propsARM64(none)
	a.Bind(c.dictWMiss)
	c.isDictEntry(miss)
	c.siteKeyOf(x2)
	c.layDictWrite(&e, indexed, none, func() { a.Br(lnk) })
	a.Bind(miss)
	a.Br(x0)
}

// dictMissRoutine is amd64's: protoRoutine's miss, the read of the entry
// for dictionary objects at x1 where it is one, the key found from the
// entry's place, on at lnk, protoRoutine's holder, with x3 the holder and
// x1 an entry of the slot's index (the scratch's word CtxScrMiss); else on
// at x0 with the entry's address in x1 again.
func (c *Compiler) dictMissRoutine() Label {
	if c.dictMiss >= 0 {
		return c.dictMiss
	}
	if c.sharedRoutine(&c.dictMiss, rDictMiss) {
		return c.dictMiss
	}
	a := &c.a
	c.dictMiss = a.NewLabel()
	c.laterK(coldItem{f: ckDictMissRoutine})
	return c.dictMiss
}

// layDictMissRoutine is dictMissRoutine's routine, laid with the cold code.
func (c *Compiler) layDictMissRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	none, own, indexed, miss := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	e := c.propsARM64(none)
	holder := func() {
		a.LoadU32(x5, x3, l.ObjValp)
		a.Load(x6, ctx, l.CtxCageBase)
		a.AddLsl(x5, x6, x5, 3)
		a.Op(a64.Sub, x1, x1, x5, true)
		a.ShiftImm(a64.Lsr, x1, x1, 3, true)
		a.Store(ctx, l.CtxScrMiss, x1)
		a.AddImm(x1, ctx, int64(l.CtxScrMiss-l.CacheIdx), true)
		a.Br(lnk)
	}
	a.Bind(c.dictMiss)
	c.isDictEntry(miss)
	a.Store(ctx, l.CtxScrSite, x1)
	c.siteKeyOf(x2)
	e.DictObject(x1)
	a.LoadU32(x5, x1, l.Props.CacheP1)
	a.Cbz(x5, own, false)
	e.DictProto(holder)
	e.Own(own, indexed, holder)
	e.OwnIndexed(indexed, holder)
	a.Bind(none)
	a.Load(x1, ctx, l.CtxScrSite)
	a.Bind(miss)
	a.Br(x0)
}

// isDictEntry is amd64's: on at miss unless the entry at x1 is the one
// for dictionary objects. It uses x4 and x6.
func (c *Compiler) isDictEntry(miss Label) {
	a := &c.a
	l := c.l
	a.Load(x4, x1, l.Props.CacheShape)
	a.Load(x6, ctx, l.Props.CtxDictShape)
	a.Cmp(x4, x6, true)
	a.BCond(NE, miss)
}

// siteKeyOf is amd64's: the key of the site whose entry is at x1, in dst.
// It uses x5 and x6.
func (c *Compiler) siteKeyOf(dst Reg) {
	a := &c.a
	l := c.l
	shift, inv := entryDiv(l.CacheSize)
	a.Op(a64.Sub, dst, x1, icr, true)
	if shift > 0 {
		a.ShiftImm(a64.Lsr, dst, dst, shift, true)
	}
	if inv != 1 {
		a.MovImm(x6, inv)
		a.Mul(dst, dst, x6)
	}
	a.Load(x5, ctx, l.CtxRC)
	a.Load(x5, x5, l.RCSiteName)
	a.AddLsl(x5, x5, dst, 2)
	a.LoadU32(dst, x5, 0)
	a.Load(x5, ctx, l.CtxCC)
	a.Load(x5, x5, l.CCNames)
	a.AddLsl(x5, x5, dst, 2)
	a.LoadU32(dst, x5, 0)
}

// propsARM64 is propsAMD64's.
func (c *Compiler) propsARM64(fail Label) propread.ARM64 {
	l := c.l
	return propread.ARM64{A: &c.a, L: &l.Props, Fail: fail,
		SiteFrom: ctx, SiteOff: l.CtxScrSite,
		RealmFrom: ctx, RealmOff: [2]int32{l.CtxRT, l.RtRealm}}
}

// layDictHolder is amd64's: the slot's address in x4, on at label 1.
func (c *Compiler) layDictHolder(k *coldItem) {
	a, l := &c.a, c.l
	a.Bind(k.lab(0))
	a.LoadS32(x4, x1, l.CacheIdx)
	c.propSlotAddr(x4, x3, x4, x5)
	a.B(k.lab(1))
}

// protoRoutine is the compile's one lookup, for the object at x3, of the
// holder the site's cache entry at x1 names: a prototype the entry names
// where its chain is as the entry found it, or, through the entry's
// polymorphic ones, the object itself or the prototype that one of them
// of its shape names (x1 then that entry): x3 the holder and on at lnk,
// or, where none, on at x0. It uses x2, x4, x5 and x6.
func (c *Compiler) protoRoutine() Label {
	if c.proto >= 0 {
		return c.proto
	}
	if c.sharedRoutine(&c.proto, rProto) {
		return c.proto
	}
	a := &c.a
	c.proto = a.NewLabel()
	c.laterK(coldItem{f: ckProtoRoutine})
	return c.proto
}

// polyEntry looks, for the object at x3, through the polymorphic entries
// of the site's entry at x1 for one of its shape: x1 that entry, and on
// at own where it is of an own data property, at entry where it is of
// another kind, which the lookup takes as the site's own entry; none, or
// no entries, misses.
func (c *Compiler) polyEntry(miss, own, entry Label) {
	a := &c.a
	l := c.l
	loop, next, hit := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(x4, x1, l.CachePoly)
	a.Cbz(x4, miss, true)
	a.LoadU8(x5, x4, l.PolyN)
	a.Cbz(x5, miss, false)
	a.AddImm(x4, x4, int64(l.PolyEntries), true)
	a.LoadU32(x2, x3, l.ObjShape)
	a.Bind(loop)
	a.Load(x6, x4, l.CacheShape)
	a.Cbz(x6, next, true)
	a.LoadU32(x6, x6, l.ShapeRecordID)
	a.Cmp(x2, x6, false)
	a.BCond(EQ, hit)
	a.Bind(next)
	a.AddImm(x4, x4, int64(l.CacheSize), true)
	a.SubsImm(x5, x5, 1, false)
	a.BCond(NE, loop)
	a.B(miss)
	a.Bind(hit)
	a.MovRR(x1, x4)
	a.Load(x6, x1, l.CacheOwnShape)
	a.Cbz(x6, entry, true)
	a.LoadU32(x6, x6, l.ShapeRecordID)
	a.Cmp(x2, x6, false)
	a.BCond(EQ, own)
	a.B(entry)
}

// getMethod is get_method_w of an object's method: R[A] = R[B].name, as
// get_prop reads it, and R[A+1] = R[B], the receiver. A string's or a
// number's method by the realm's cache of their properties (primRoutine);
// every miss its handler's.
func (c *Compiler) getMethod(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	C := int(w.C())
	A, B := w.A(), w.B()
	var key uint32
	if C < c.t.ICSites {
		key, _ = c.siteKey(C)
	}
	if C >= c.t.ICSites || c.cache.find(B) >= 0 && (key == 0 || l.PrimSize == 0) {
		return false
	}
	if i := c.cache.find(B); i >= 0 {
		// A number held: the frame's, for the primitive's read.
		c.writeBack(c.cache.e[i : i+1])
		c.cache.drop(B)
	}
	c.room(1)
	// A primitive's miss, the object's and the entries' alike: the
	// megamorphic step's way finds which (megaStep).
	miss := c.megaMiss(pc, w)
	prim, done := a.NewLabel(), a.NewLabel()
	if key == 0 || l.PrimSize == 0 {
		prim = miss
	} else {
		c.primMethod(prim, done, miss, c.goMiss(pc, w, false), A, B, key)
	}
	if c.getMethodStamped(A, B, C, prim, done, miss) {
		c.stats.Owned++
		return true
	}
	c.ldSlot(x5, B)
	c.objectFromVal(x3, x5, x4, prim)
	// The receiver, an object, to A+1 first, which only the call that
	// follows reads: ValueStack holds no Go pointers, so a plain store.
	a.Store(rgs, slotOff(A+1), x5)
	c.icEntry(C)
	c.readSlot(miss, -1, C)
	a.Load(x5, x4, 0)
	c.cache.drop(A)
	c.cache.drop(A + 1)
	a.Store(rgs, slotOff(A), x5)
	a.Bind(done)
	c.stats.Owned++
	return true
}

// primMethod lays, at prim, get_method_w's read of a string's or a
// number's method, x5 the receiver's word: the compile's routine
// (primRoutine), given the key, the registers' offsets and where to go on,
// at done, or miss; a BigInt's, Go's, at big.
func (c *Compiler) primMethod(prim, done, miss, big Label, A, B uint16, key uint32) {
	c.laterK(coldItem{f: ckPrimMethod, l: labs(prim, done, miss, big), r: [2]uint16{A, B}, n: uint64(key)})
	c.primRoutine()
}

// layPrimMethod is primMethod's way (k.l: prim, done, miss, big; k.r: A,
// B; k.n the key).
func (c *Compiler) layPrimMethod(k *coldItem) {
	a := &c.a
	// A BigInt's method, which the handler leaves to Go: Go's at once.
	labels := [3]Label{k.lab(0), k.lab(3), k.lab(2)}
	if s := c.stampOf(&primMethodPreStamp, (*Compiler).segPrimMethodPre, 0, labels[:]); s != nil {
		a.Stamp(s, nil, labels[:])
	} else {
		c.segPrimMethodPre(nil, labels[:])
	}
	a.MovImm(x2, k.n)
	a.MovImm(x0, uint64(uint32(slotOff(k.r[0])))|uint64(uint32(slotOff(k.r[1])))<<32)
	c.link(k.lab(1))
	c.jmpTo(c.primRoutine())
}

// primRoutine is the compile's read of a string's or a number's method, as
// the handlers' primMethod reads it, x5 the receiver's word and w2
// the site's key: the realm's prototype of the receiver's kind, its cache
// of their properties' entry for the key, of that prototype and its shape,
// the method; R[A] the method and R[A+1] the receiver, their frame offsets
// in x0's low and high halves; on at lnk, or, where anything is otherwise,
// at the context's scratch word's address.
func (c *Compiler) primRoutine() Label {
	if c.prim >= 0 {
		return c.prim
	}
	if c.sharedRoutine(&c.prim, rPrim) {
		return c.prim
	}
	a := &c.a
	c.prim = a.NewLabel()
	c.laterK(coldItem{f: ckPrimRoutine})
	return c.prim
}

// layMegaRoutine lays megaRoutine's routine.
func (c *Compiler) layMegaRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	fail, found, nocell, p1, have, noShared, indexed := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	esz := l.SharedSize
	a.Bind(c.mega)
	c.loadObjShape(x4, x3, x5, fail)
	c.sharedPair(0, 0, esz, l.RealmShared, noShared)
	for k := int32(0); k < 2; k++ {
		next := a.NewLabel()
		c.cmpMem(x4, x5, k*esz+l.SharedShape)
		a.BCond(NE, next)
		a.LoadU32(x1, x5, k*esz+l.SharedKey)
		a.Cmp(x1, x2, false)
		a.BCond(NE, next)
		if k != 0 {
			a.AddImm(x5, x5, int64(esz), true)
		}
		a.B(found)
		a.Bind(next)
	}
	a.Bind(noShared)
	// None for the shape and the key: the object's own plain data
	// property, of an ordinary object.
	c.loadObjShape(x4, x3, x5, fail)
	a.LoadU8(x5, x3, l.ObjClass)
	a.CmpImm(x5, int64(l.ClassObject), false)
	a.BCond(NE, fail)
	a.Load(x6, x4, l.ShapeIndex)
	a.Cbnz(x6, indexed, true)
	c.ownScan(x4, false, fail, fail)
	a.Bind(indexed)
	a.Load(x4, x4, l.ShapeIndex)
	c.indexFind(x4, false, fail, fail)
	a.Bind(fail)
	a.Br(x0)
	a.Bind(found)
	a.Load(x1, x5, l.SharedCell)
	a.Cbz(x1, nocell, true)
	a.LoadU8(x6, x1, l.CellValid)
	a.Cbz(x6, fail, false)
	a.LoadU32(x1, x5, l.SharedP2)
	a.Cbz(x1, fail, false)
	absent := a.NewLabel()
	a.CmpImm(x1, -1, false)
	a.BCond(EQ, absent)
	c.refToPtr(x3, x1, x6)
	a.B(have)
	a.Bind(absent)
	a.AddImm(x4, ctx, int64(l.CtxUndef), true)
	a.Br(lnk)
	a.Bind(nocell)
	a.LoadU32(x1, x5, l.SharedP1)
	a.Cbz(x1, have, false)
	c.refToPtr(x1, x1, x6)
	a.Load(x4, x5, l.SharedS1)
	c.shapeMatch(x1, x4, x4, fail)
	a.LoadU32(x4, x5, l.SharedP2)
	a.Cbz(x4, p1, false)
	a.CmpImm(x4, -1, false)
	a.BCond(EQ, fail)
	c.refToPtr(x4, x4, x6)
	a.Load(x2, x5, l.SharedS2)
	c.shapeMatch(x4, x2, x2, fail)
	a.MovRR(x3, x4)
	a.B(have)
	a.Bind(p1)
	a.MovRR(x3, x1)
	a.Bind(have)
	a.LoadS32(x4, x5, l.SharedIdx)
	a.CmpImm(x4, 0, false)
	a.BCond(LT, fail)
	c.propSlotAddr(x4, x3, x4, x1)
	a.Br(lnk)
}

// layMegaWriteRoutine lays megaWriteRoutine's routine.
func (c *Compiler) layMegaWriteRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	fail, deep, indexed, out := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	add := c.setAddLabel()
	a.Bind(c.megaW)
	// The slot's address is made in x9, x0 the miss's way until it is
	// found. An object with no layout -- no property and no prototype, as
	// Object.create(null) makes one -- is the handler's.
	c.loadObjShape(x4, x3, x5, fail)
	// A layout RegExp's fast paths trust (pristine) is Go's to write.
	a.LoadU8(x6, x4, l.ShapePristine)
	a.Cbnz(x6, fail, false)
	a.LoadU8(x5, x3, l.ObjClass)
	a.CmpImm(x5, int64(l.ClassObject), false)
	a.BCond(NE, fail)
	a.Load(x6, x4, l.ShapeIndex)
	a.Cbnz(x6, indexed, true)
	cont := a.NewLabel()
	a.Store(ctx, l.CtxScratch+80, lnk)
	c.link(cont)
	c.ownScan(x9, true, deep, fail)
	a.Bind(indexed)
	a.Store(ctx, l.CtxScratch+80, lnk)
	c.link(cont)
	a.Load(x4, x4, l.ShapeIndex)
	c.indexFind(x9, true, deep, fail)
	a.Bind(cont)
	a.Load(lnk, ctx, l.CtxScratch+80)
	a.Bind(out)
	a.MovRR(x0, x9)
	a.Br(lnk)
	a.Bind(fail)
	a.Br(x0)
	// An addition the realm's cache holds, to an object extensible and
	// of its prototype in its layout: its set's entries, by the shape
	// and the key; its chain the entry's, each prototype the one it
	// names, of its shape, none past the last; made by the set
	// routine's addition with the entry's next shape in x4.
	dsz := l.DeepSize
	dfound, chain, chainEnd := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(deep)
	a.Load(lnk, ctx, l.CtxScratch+80)
	a.LoadU16(x8, x3, l.ObjFlags)
	a.AndImm(x8, x8, uint64(l.FlagExtensible|l.FlagPolyProto), false)
	a.CmpImm(x8, int64(l.FlagExtensible), false)
	a.BCond(NE, fail)
	c.loadObjShape(x4, x3, x5, fail)
	c.sharedPair(uint8(l.DeepWaysLog), uint8(l.DeepWaysLog), dsz, l.RealmDeep, fail)
	for k := int32(0); k < 1<<l.DeepWaysLog; k++ {
		next := a.NewLabel()
		a.LoadU32(x8, x5, k*dsz+l.DeepKey)
		a.Cmp(x8, x2, false)
		a.BCond(NE, next)
		c.cmpMem(x4, x5, k*dsz+l.DeepFrom)
		a.BCond(NE, next)
		if k != 0 {
			a.AddImm(x5, x5, int64(k*dsz), true)
		}
		a.B(dfound)
		a.Bind(next)
	}
	a.B(fail)
	a.Bind(dfound)
	a.LoadU32(x8, x4, l.ShapeProto)
	a.LoadS32(x1, x5, l.DeepN)
	a.MovImm(x4, 0)
	a.Bind(chain)
	a.Cmp(x4, x1, true)
	a.BCond(HS, chainEnd)
	a.Cbz(x8, fail, false)
	a.AddImm(x6, x5, int64(l.DeepUp), true)
	a.AddLsl(x6, x6, x4, 2)
	a.LoadU32(x2, x6, 0)
	a.Cmp(x8, x2, false)
	a.BCond(NE, fail)
	c.refToPtr(x8, x8, x2)
	a.LoadU16(x2, x8, l.ObjFlags)
	a.TstImm(x2, uint64(l.FlagPolyProto), false)
	a.BCond(NE, fail)
	a.LoadU32(x8, x8, l.ObjShape)
	a.AddImm(x6, x5, int64(l.DeepShapes), true)
	a.LoadIdx(x2, x6, x4, true)
	a.Cbz(x2, fail, true)
	a.LoadU32(x6, x2, l.ShapeRecordID)
	a.Cmp(x8, x6, false)
	a.BCond(NE, fail)
	a.LoadU32(x8, x2, l.ShapeProto)
	a.AddImm(x4, x4, 1, true)
	a.B(chain)
	a.Bind(chainEnd)
	a.Cbnz(x8, fail, false)
	a.Load(x4, x5, l.DeepNext)
	a.B(add)
}

// layProtoRoutine lays protoRoutine's routine, an entry of an absent
// property as amd64's.
func (c *Compiler) layProtoRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	noCell, p1Holder, poly, none, done, absent := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	entry := a.NewLabel()
	a.Bind(c.proto)
	a.Bind(entry)
	a.Load(x4, x1, l.CacheShape)
	c.shapeMatch(x3, x4, x5, poly)
	a.LoadU8(x4, x1, l.CacheGetter)
	a.Cbnz(x4, none, false)
	a.LoadS32(x4, x1, l.CacheIdx)
	a.CmpImm(x4, 0, false)
	a.BCond(LT, none)
	a.Load(x4, x1, l.CacheCell)
	a.Cbz(x4, noCell, true)
	a.LoadU8(x4, x4, l.CellValid)
	a.Cbz(x4, none, false)
	a.LoadU32(x4, x1, l.CacheP2)
	a.Cbz(x4, none, false)
	a.CmpImm(x4, -1, false)
	a.BCond(EQ, absent)
	c.refToPtr(x3, x4, x5)
	a.Br(lnk)
	a.Bind(absent)
	a.Load(x3, ctx, l.CtxAbsentObj)
	a.Br(lnk)
	a.Bind(noCell)
	a.LoadU32(x4, x1, l.CacheP1)
	a.Cbz(x4, done, false)
	c.refToPtr(x4, x4, x5)
	a.Load(x5, x1, l.CacheS1)
	c.shapeMatch(x4, x5, x2, none)
	a.LoadU32(x5, x1, l.CacheP2)
	a.Cbz(x5, p1Holder, false)
	a.CmpImm(x5, -1, false)
	a.BCond(EQ, none)
	c.refToPtr(x5, x5, x2)
	a.Load(x2, x1, l.CacheS2)
	c.shapeMatch(x5, x2, x2, none)
	a.MovRR(x3, x5)
	a.Br(lnk)
	a.Bind(p1Holder)
	a.MovRR(x3, x4)
	a.Br(lnk)
	a.Bind(poly)
	c.polyEntry(none, done, entry)
	a.Bind(none)
	// The entry for dictionary objects, as amd64's.
	c.jmpTo(c.dictMissRoutine())
	a.Bind(done)
	a.Br(lnk)
}

// layPrimRoutine lays primRoutine's routine.
func (c *Compiler) layPrimRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	num, have, fail := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.prim)
	a.Store(ctx, l.CtxScratch+104, x0)
	a.Store(ctx, l.CtxScratch+112, lnk)
	a.Load(x3, ctx, l.CtxRT)
	a.Load(x3, x3, l.RtRealm)
	a.Cmp(x5, tag, true)
	a.BCond(LO, num)
	a.ShiftImm(a64.Lsr, x1, x5, 32, true)
	a.CmpImm(x1, int64(l.TagStrHi), false)
	a.BCond(NE, fail)
	a.Load(x4, ctx, l.CtxProtoStr)
	a.B(have)
	a.Bind(num)
	a.Load(x4, ctx, l.CtxProtoNum)
	a.Bind(have)
	a.Op(a64.Add, x4, x3, x4, true)
	a.LoadU32(x4, x4, 0)
	a.Cbz(x4, fail, false)
	// Its entry, primProps[key&63], of this prototype and its shape.
	a.AndImm(x1, x2, 63, false)
	a.MovImm(x5, uint64(l.PrimSize))
	a.Mul(x1, x1, x5)
	a.Load(x6, ctx, l.CtxPrimProps)
	a.Op(a64.Add, x1, x1, x6, true)
	a.Op(a64.Add, x1, x1, x3, true)
	a.LoadU32(x5, x1, l.PrimKey)
	a.Cmp(x5, x2, false)
	a.BCond(NE, fail)
	a.LoadU32(x6, x1, l.PrimProto)
	a.Cmp(x4, x6, false)
	a.BCond(NE, fail)
	c.refToPtr(x4, x4, x5)
	a.Load(x5, x1, l.PrimShape)
	c.shapeMatch(x4, x5, x5, fail)
	a.LoadS32(x5, x1, l.PrimIdx)
	c.propSlotAddr(x5, x4, x5, x6)
	a.Load(x4, x5, 0)
	// The receiver, R[B], to A+1, and the method to A (ValueStack holds
	// no Go pointers).
	a.Load(x2, ctx, l.CtxScratch+104)
	a.ShiftImm(a64.Lsr, x1, x2, 32, true)
	a.MovRR32(x2, x2)
	a.LoadIdx(x5, rgs, x1, false)
	a.Op(a64.Add, x0, rgs, x2, true)
	a.Store(x0, 8, x5)
	a.Store(x0, 0, x4)
	a.Load(lnk, ctx, l.CtxScratch+112)
	a.Br(lnk)
	a.Bind(fail)
	a.Load(x6, ctx, l.CtxScratch+96)
	a.Br(x6)
}
