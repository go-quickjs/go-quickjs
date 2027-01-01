package propread

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// arm64's registers, as the native handlers name them after amd64's: the
// object, the key and a site's entry, scratch, and the context.
const (
	rW   Reg = 0  // amd64's RAX
	rC   Reg = 1  // amd64's RCX
	rD   Reg = 2  // RDX
	rS   Reg = 3  // RSI
	r8   Reg = 4  // R8
	r9   Reg = 5  // R9
	rT   Reg = 6  // a temporary
	rK   Reg = 17 // a temporary
	rCtx Reg = 25 // RDI
)

// ARM64 is AMD64's on arm64: the object in x3, the context in x25, the
// key in x2, a site's entry in x1; x4, x5, x6 and x17 scratch.
type ARM64 struct {
	A *Asm
	L *Layout
	// Fail is where a read the code does not answer goes.
	Fail Label
	// Site puts the address of the site's entry in dst again; it may use
	// x6. Where it is nil, the address is the word at SiteFrom+SiteOff.
	Site func(dst Reg)
	// Realm puts the address of the realm in dst. Where it is nil, the
	// realm is the word at RealmOff[1] past the word at
	// RealmFrom+RealmOff[0].
	Realm func(dst Reg)
	// SiteFrom, SiteOff, RealmFrom and RealmOff say Site's and Realm's
	// loads as data, for an emitter that keeps no func values (the
	// baseline compiler's, whose compile allocates nothing).
	SiteFrom, RealmFrom Reg
	SiteOff             int32
	RealmOff            [2]int32
}

// site is Site, or its load as data.
func (e *ARM64) site(dst Reg) {
	if e.Site != nil {
		e.Site(dst)
		return
	}
	e.A.Load(dst, e.SiteFrom, e.SiteOff)
}

// realm is Realm, or its loads as data.
func (e *ARM64) realm(dst Reg) {
	if e.Realm != nil {
		e.Realm(dst)
		return
	}
	e.A.Load(dst, e.RealmFrom, e.RealmOff[0])
	e.A.Load(dst, dst, e.RealmOff[1])
}

// loadShape loads the *shape of the engine-heap object at obj into dst
// via obj.Aux32 (shape.recordID) and rt.shapeTable[id], going to Fail if
// id == 0, out of bounds, or nil. tmp1 and tmp2 are scratch.
func (e *ARM64) loadShape(dst, obj, tmp1, tmp2 Reg) {
	a, l := e.A, e.L
	a.LoadU32(tmp1, obj, l.ObjShape)
	a.Load(dst, rCtx, l.CtxRT)
	a.Load(tmp2, dst, l.RtShapeTable+8)
	a.Cmp(tmp1, tmp2, true)
	a.BCond(HS, e.Fail)
	a.Load(dst, dst, l.RtShapeTable)
	a.LoadIdx(dst, dst, tmp1, true)
	a.Cbz(dst, e.Fail, true)
}

// loadValn puts the property count of the engine-heap object at obj in dst:
// obj.Valn (uint8), or, when Valn == 255, ValueArrayHeader.InitLen (uint32)
// at cageBase + obj.Vals<<3 - VAHdrSize + VAInitLen. tmp is scratch (must
// differ from dst and obj).
func (e *ARM64) loadValn(dst, obj, tmp Reg) {
	a, l := e.A, e.L
	done := a.NewLabel()
	a.LoadU8(dst, obj, l.ObjValn)
	a.CmpImm(dst, 255, false)
	a.BCond(NE, done)
	a.LoadU32(tmp, obj, l.ObjValp)
	a.Load(dst, rCtx, l.CtxCageBase)
	a.AddLsl(tmp, dst, tmp, 3)
	a.AddImm(tmp, tmp, -int64(l.VAHdrSize), true)
	a.LoadU32(dst, tmp, l.VAInitLen)
	a.Bind(done)
}

// valSlot puts the address of property slot idx of the engine-heap object
// at obj into dst (cageBase + obj.Vals<<3 + idx<<3). tmp is scratch (must
// differ from obj, idx, and dst).
func (e *ARM64) valSlot(dst, obj, idx, tmp Reg) {
	a, l := e.A, e.L
	a.LoadU32(tmp, obj, l.ObjValp)
	a.Load(dst, rCtx, l.CtxCageBase)
	a.AddLsl(dst, dst, tmp, 3)
	a.AddLsl(dst, dst, idx, 3)
}

// shapeMatch checks that the engine-heap object at obj has the shape at
// [cache + cacheOff] (*shape pointer): non-nil, recordID != 0, and
// recordID == obj.Aux32, else Fail. tmp1 and tmp2 are scratch.
func (e *ARM64) shapeMatch(obj, cache Reg, cacheOff int32, tmp1, tmp2 Reg) {
	a, l := e.A, e.L
	a.Load(tmp1, cache, cacheOff)
	a.Cbz(tmp1, e.Fail, true)
	a.LoadU32(tmp1, tmp1, l.ShapeRecordID)
	a.LoadU32(tmp2, obj, l.ObjShape)
	a.Cmp(tmp1, tmp2, false)
	a.BCond(NE, e.Fail)
}

// DictObject is AMD64's: Fail unless the site's entry in site is for
// dictionary objects and the object in x3 is one; the object's shape left
// in x4. x5, x6 and x17 are its scratch.
func (e *ARM64) DictObject(site Reg) {
	a, l := e.A, e.L
	ok := a.NewLabel()
	a.Load(r8, site, l.CacheShape)
	a.Load(rK, rCtx, l.CtxDictShape)
	a.Cmp(r8, rK, true)
	a.BCond(NE, e.Fail)
	a.LoadU8(r9, rS, l.ObjClass)
	a.CmpImm(r9, int64(l.ClassObject), false)
	a.BCond(NE, e.Fail)
	a.LoadU16(r9, rS, l.ObjFlags)
	a.MovImm(rK, uint64(l.PolyProto))
	a.Tst(r9, rK, false)
	a.BCond(NE, e.Fail)
	e.realm(r9)
	a.LoadU32(r9, r9, l.RealmGlobal)
	a.Load(rK, rCtx, l.CtxCageBase)
	a.Op(Sub, r8, rS, rK, true)
	a.ShiftImm(Lsr, r8, r8, 3, true)
	a.Cmp(r8, r9, false)
	a.BCond(EQ, e.Fail)
	e.loadShape(r8, rS, r9, rK)
	a.LoadU8(r9, r8, l.ShapeUnique)
	a.Cbnz(r9, ok, false)
	a.LoadU8(r9, r8, l.ShapeLoose)
	a.Cbz(r9, e.Fail, false)
	a.Bind(ok)
}

// DictProto is AMD64's: a dictionary object's entry that names
// prototypes, the object in x3, its shape in x4 and the key in x2; done
// with the value's address in x1. x4, x5, x6 and x17 are its scratch, and
// x2 where the entry names p2.
func (e *ARM64) DictProto(done func()) {
	a, l := e.A, e.L
	scan, absent, p2, have, indexed := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(r9, r8, l.ShapeIndex)
	a.Cbnz(r9, indexed, true)
	a.Load(rC, r8, l.ShapeKeys)
	e.loadValn(r9, rS, rK)
	a.Bind(scan)
	a.Cbz(r9, absent, false)
	a.LoadU32(r8, rC, l.KeyKey)
	a.Cmp(r8, rD, false)
	a.BCond(EQ, e.Fail)
	a.AddImm(rC, rC, int64(l.KeySize), true)
	a.SubsImm(r9, r9, 1, false)
	a.B(scan)
	a.Bind(absent)
	e.site(rC)
	e.loadShape(r8, rS, r9, rK)
	a.LoadU32(r8, r8, l.ShapeProto)
	a.Cbz(r8, e.Fail, false)
	a.LoadU32(rK, rC, l.CacheP1)
	a.Cmp(r8, rK, false)
	a.BCond(NE, e.Fail)
	a.Load(rK, rCtx, l.CtxCageBase)
	a.AddLsl(r8, rK, r8, 3)
	e.shapeMatch(r8, rC, l.CacheS1, r9, rK)
	a.LoadU32(r9, rC, l.CacheP2)
	a.Cbnz(r9, p2, false)
	a.B(have)
	a.Bind(p2)
	a.LoadU16(rD, r8, l.ObjFlags)
	a.MovImm(rK, uint64(l.PolyProto))
	a.Tst(rD, rK, false)
	a.BCond(NE, e.Fail)
	e.loadShape(rD, r8, rT, rK)
	a.LoadU32(rD, rD, l.ShapeProto)
	a.Cmp(r9, rD, false)
	a.BCond(NE, e.Fail)
	a.Load(rK, rCtx, l.CtxCageBase)
	a.AddLsl(r8, rK, r9, 3)
	e.shapeMatch(r8, rC, l.CacheS2, rD, rK)
	a.Bind(have)
	a.LoadS32(r9, rC, l.CacheIdx)
	a.CmpImm(r9, 0, true)
	a.BCond(LT, e.Fail)
	a.MovRR(rS, r8)
	e.valSlot(rC, rS, r9, rK)
	done()
	a.Bind(indexed)
	e.IndexFind(rD, r8, rC, r9, rT, rK, e.Fail, absent)
}

// Own is AMD64's: the object's own plain data property of the key in x2,
// an ordinary object in x3 whose shape is in x4, done with the value's
// address in x1; at indexed where its table has an index. x4, x5 and x17
// are its scratch.
func (e *ARM64) Own(own, indexed Label, done func()) {
	a, l := e.A, e.L
	ownLoop, ownNext := a.NewLabel(), a.NewLabel()
	a.Bind(own)
	a.LoadU8(r9, rS, l.ObjClass)
	a.CmpImm(r9, int64(l.ClassObject), false)
	a.BCond(NE, e.Fail)
	a.Load(r9, r8, l.ShapeIndex)
	a.Cbnz(r9, indexed, true)
	a.Load(rC, r8, l.ShapeKeys)
	e.loadValn(r9, rS, rK)
	a.Bind(ownLoop)
	a.Cbz(r9, e.Fail, false)
	a.LoadU32(r8, rC, l.KeyKey)
	a.Cmp(r8, rD, false)
	a.BCond(NE, ownNext)
	a.LoadU8(r8, rC, l.KeyFlags)
	a.MovImm(rK, uint64(uint32(l.OddKey)))
	a.Tst(r8, rK, false)
	a.BCond(NE, e.Fail)
	e.loadValn(r8, rS, rK)
	a.Op(Sub, r8, r8, r9, true)
	e.valSlot(rC, rS, r8, rK)
	done()
	a.Bind(ownNext)
	a.AddImm(rC, rC, int64(l.KeySize), true)
	a.SubsImm(r9, r9, 1, false)
	a.B(ownLoop)
}

// OwnIndexed is AMD64's: Own's read of a table that has an index, done
// with the value's address in x1.
func (e *ARM64) OwnIndexed(indexed Label, done func()) {
	a, l := e.A, e.L
	found := a.NewLabel()
	a.Bind(indexed)
	e.IndexFind(rD, r8, rC, r9, rT, rK, found, e.Fail)
	a.Bind(found)
	a.LoadU8(r9, r8, l.KeyFlags)
	a.TstImm(r9, uint64(uint32(l.OddKey)), false)
	a.BCond(NE, e.Fail)
	a.MovRR(r8, rC)
	e.valSlot(rC, rS, r8, rK)
	done()
}

// OwnWrite is AMD64's: the object's own plain writable data property of
// the key in x1, an ordinary object in x3 whose shape, not nil, is in x4,
// done with the value's place in x0; a key the object has not at absent,
// a table with an index at indexed. x4, x5, x6 and x17 are its scratch.
func (e *ARM64) OwnWrite(indexed, absent Label, done func()) {
	a, l := e.A, e.L
	scan, scanNext := a.NewLabel(), a.NewLabel()
	// Its own, in a table of no index: the keys scanned.
	a.Load(r9, r8, l.ShapeIndex)
	a.Cbnz(r9, indexed, true)
	a.Load(rK, r8, l.ShapeKeys)
	e.loadValn(r9, rS, rT)
	a.Bind(scan)
	a.Cbz(r9, absent, false)
	a.LoadU32(rT, rK, l.KeyKey)
	a.Cmp(rT, rC, false)
	a.BCond(NE, scanNext)
	a.LoadU8(rT, rK, l.KeyFlags)
	a.MovImm(r8, uint64(uint32(l.OddKey|l.Writable|l.Taken)))
	a.Op(And, rT, rT, r8, false)
	a.CmpImm(rT, int64(l.Writable), false)
	a.BCond(NE, e.Fail)
	e.loadShape(r8, rS, rT, rK)
	a.LoadU8(r8, r8, l.ShapePristine)
	a.Cbnz(r8, e.Fail, false)
	e.loadValn(r8, rS, rT)
	a.Op(Sub, r8, r8, r9, true)
	e.valSlot(rW, rS, r8, rT)
	done()
	a.Bind(scanNext)
	a.AddImm(rK, rK, int64(l.KeySize), true)
	a.SubsImm(r9, r9, 1, false)
	a.B(scan)
}

// OwnWriteIndexed is AMD64's: OwnWrite's of a table with an index, done
// with the value's place in x0.
func (e *ARM64) OwnWriteIndexed(indexed, absent Label, done func()) {
	a, l := e.A, e.L
	found := a.NewLabel()
	a.Bind(indexed)
	e.IndexFind(rC, r8, rW, r9, rT, rK, found, absent)
	a.Bind(found)
	a.LoadU8(r9, r8, l.KeyFlags)
	a.MovImm(rT, uint64(uint32(l.OddKey|l.Writable|l.Taken)))
	a.Op(And, r9, r9, rT, false)
	a.CmpImm(r9, int64(l.Writable), false)
	a.BCond(NE, e.Fail)
	e.loadShape(r8, rS, rT, rK)
	a.LoadU8(r8, r8, l.ShapePristine)
	a.Cbnz(r8, e.Fail, false)
	a.MovRR(r8, rW)
	e.valSlot(rW, rS, r8, rT)
	done()
}

// IndexFind is AMD64's: vm's findOwn of the key in key in the table of the
// object in x3, whose layout has an index -- its recent entry, else its
// slots, what they say remembered in the recent entry. At found, i is the
// property's position and s the address of its key among the layout's; at
// absent, the object has none of the key. key is kept; s, i, t, u and v
// are its scratch.
func (e *ARM64) IndexFind(key, s, i, t, u, v Reg, found, absent Label) {
	a, l := e.A, e.L
	l.check()
	slots, loop, hit, none, remember := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	recent := l.IdxRecent
	// The recent entry, confirmed by the table's key there and its length.
	e.loadShape(t, rS, u, v)
	a.Load(t, t, l.ShapeIndex)
	a.AndImm(i, key, 15, false)
	a.AddLsl(s, t, i, 3)
	a.AddImm(s, s, int64(recent), true)
	a.LoadU32(u, s, l.RecentKey)
	a.Cmp(u, key, false)
	a.BCond(NE, slots)
	a.LoadS32(i, s, l.RecentIdx)
	a.CmpImm(i, 0, true)
	a.BCond(LT, absent)
	e.loadValn(t, rS, u)
	a.Cmp(i, t, true)
	a.BCond(HS, absent)
	e.loadShape(s, rS, u, v)
	a.Load(s, s, l.ShapeKeys)
	a.AddLsl(s, s, i, 3)
	a.LoadU32(u, s, l.KeyKey)
	a.Cmp(u, key, false)
	a.BCond(NE, slots)
	a.LoadU8(u, s, l.KeyFlags)
	a.TstImm(u, uint64(uint32(l.Deleted)), false)
	a.BCond(NE, slots)
	a.B(found)
	// The slots, from the key's home on: s their base, t their mask, u
	// the entry's address.
	a.Bind(slots)
	e.loadShape(t, rS, u, v)
	a.Load(t, t, l.ShapeIndex)
	a.Load(s, t, l.IdxSlots)
	a.Load(t, t, l.IdxSlots+8)
	a.SubsImm(t, t, 1, true)
	a.MovImm(i, l.SlotHomeMul)
	a.MulW(i, i, key)
	a.ShiftImm(Lsr, i, i, uint8(l.SlotHomeShift), false)
	a.Bind(loop)
	a.Op(And, i, i, t, true)
	a.AddLsl(u, s, i, 3)
	a.LoadU32(v, u, l.SlotKey)
	a.Cmp(v, key, false)
	a.BCond(EQ, hit)
	a.LoadS32(v, u, l.SlotIdx)
	a.CmpImm(v, int64(l.SlotEmpty), false)
	a.BCond(EQ, none)
	a.AddImm(i, i, 1, true)
	a.B(loop)
	a.Bind(hit)
	a.LoadS32(i, u, l.SlotIdx)
	a.CmpImm(i, 0, true)
	a.BCond(GE, remember)
	a.Bind(none)
	a.MovImm(i, ^uint64(0))
	// Remembered, then checked against the table, as amd64's.
	a.Bind(remember)
	e.loadShape(t, rS, u, v)
	a.Load(t, t, l.ShapeIndex)
	a.AndImm(u, key, 15, false)
	a.AddLsl(t, t, u, 3)
	a.Store32(t, recent+l.RecentKey, key)
	a.Store32(t, recent+l.RecentIdx, i)
	a.CmpImm(i, 0, true)
	a.BCond(LT, absent)
	e.loadValn(t, rS, u)
	a.Cmp(i, t, true)
	a.BCond(HS, absent)
	e.loadShape(s, rS, u, v)
	a.Load(s, s, l.ShapeKeys)
	a.AddLsl(s, s, i, 3)
	a.LoadU32(u, s, l.KeyKey)
	a.Cmp(u, key, false)
	a.BCond(NE, absent)
	a.LoadU8(u, s, l.KeyFlags)
	a.TstImm(u, uint64(uint32(l.Deleted)), false)
	a.BCond(NE, absent)
	a.B(found)
}
