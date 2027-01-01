package propread

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"

// AMD64 emits the reads on amd64: the object in RSI, the context in RDI,
// the key in RDX, a site's entry in RCX, R8 and R9 scratch.
type AMD64 struct {
	A *Asm
	L *Layout
	// Fail is where a read the code does not answer goes.
	Fail Label
	// Site puts the address of the site's entry in dst again; it may use
	// R8. Where it is nil, the address is the word at SiteFrom+SiteOff.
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
func (e *AMD64) site(dst Reg) {
	if e.Site != nil {
		e.Site(dst)
		return
	}
	e.A.Load(dst, e.SiteFrom, e.SiteOff)
}

// realm is Realm, or its loads as data.
func (e *AMD64) realm(dst Reg) {
	if e.Realm != nil {
		e.Realm(dst)
		return
	}
	e.A.Load(dst, e.RealmFrom, e.RealmOff[0])
	e.A.Load(dst, dst, e.RealmOff[1])
}

// loadShape loads the *shape of the engine-heap object at obj into dst
// via obj.Aux32 (shape.recordID) and rt.shapeTable[id], going to Fail if
// id == 0, out of bounds, or nil. tmp is scratch (must differ from obj).
// dst may equal tmp.
func (e *AMD64) loadShape(dst, obj, tmp Reg) {
	a, l := e.A, e.L
	a.LoadU32(tmp, obj, l.ObjShape)
	if dst == tmp {
		// Need a separate register for rt; caller guarantees dst != tmp when needed.
		panic("propread: loadShape dst == tmp")
	}
	a.Load(dst, RDI, l.CtxRT)
	a.CmpMem(tmp, dst, l.RtShapeTable+8, true)
	a.Jcc(CondAE, e.Fail)
	a.Load(dst, dst, l.RtShapeTable)
	a.LoadIdx(dst, dst, tmp, 8, 0)
	a.Op(Test, dst, dst, true)
	a.Jcc(CondE, e.Fail)
}

// loadValn puts the property count of the engine-heap object at obj in dst:
// obj.Valn (uint8), or, when Valn == 255, ValueArrayHeader.InitLen (uint32)
// at cageBase + obj.Vals<<3 - VAHdrSize + VAInitLen. tmp is scratch (must
// differ from dst and obj).
func (e *AMD64) loadValn(dst, obj, tmp Reg) {
	a, l := e.A, e.L
	done := a.NewLabel()
	a.LoadU8(dst, obj, l.ObjValn)
	a.OpImm(Cmp, dst, 255, false)
	a.Jcc(CondNE, done)
	a.LoadU32(tmp, obj, l.ObjValp)
	a.Load(dst, RDI, l.CtxCageBase)
	a.LeaIdx(tmp, dst, tmp, 8, -l.VAHdrSize)
	a.LoadU32(dst, tmp, l.VAInitLen)
	a.Bind(done)
}

// valSlot puts the address of property slot idx (register, uint32/int32) of
// the engine-heap object at obj into dst (cageBase + obj.Vals<<3 + idx<<3).
// tmp is scratch (must differ from obj, idx, and dst).
func (e *AMD64) valSlot(dst, obj, idx, tmp Reg) {
	a, l := e.A, e.L
	a.LoadU32(tmp, obj, l.ObjValp)
	a.Load(dst, RDI, l.CtxCageBase)
	a.LeaIdx(dst, dst, tmp, 8, 0)
	a.LeaIdx(dst, dst, idx, 8, 0)
}

// shapeMatch checks that the engine-heap object at obj has the shape at
// [cache + cacheOff] (*shape pointer): non-nil, recordID != 0, and
// recordID == obj.Aux32, else Fail. tmp is scratch (must differ from obj
// and cache).
func (e *AMD64) shapeMatch(obj, cache Reg, cacheOff int32, tmp Reg) {
	a, l := e.A, e.L
	a.Load(tmp, cache, cacheOff)
	a.Op(Test, tmp, tmp, true)
	a.Jcc(CondE, e.Fail)
	a.LoadU32(tmp, tmp, l.ShapeRecordID)
	a.CmpMem(tmp, obj, l.ObjShape, false)
	a.Jcc(CondNE, e.Fail)
}

// DictObject goes to Fail unless the site's entry in site is the entry for
// dictionary objects (vm's dictShape) and the object in RSI is one (vm's
// dictObject): an ordinary object, whose layout is its own, not the global
// object, its prototype its layout's. It leaves the object's shape in R8.
// R9 is its scratch.
func (e *AMD64) DictObject(site Reg) {
	a, l := e.A, e.L
	a.Load(R8, site, l.CacheShape)
	a.CmpMem(R8, RDI, l.CtxDictShape, true)
	a.Jcc(CondNE, e.Fail)
	a.LoadU8(R9, RSI, l.ObjClass)
	a.OpImm(Cmp, R9, l.ClassObject, false)
	a.Jcc(CondNE, e.Fail)
	a.LoadU16(R9, RSI, l.ObjFlags)
	a.OpImm(And, R9, l.PolyProto, false)
	a.Jcc(CondNE, e.Fail)
	e.realm(R9)
	a.MovRR(R8, RSI)
	a.OpMem(Sub, R8, RDI, l.CtxCageBase, true)
	a.ShiftImm(Shr, R8, 3, true)
	a.CmpMem(R8, R9, l.RealmGlobal, false)
	a.Jcc(CondE, e.Fail)
	e.loadShape(R8, RSI, R9)
	ok := a.NewLabel()
	a.LoadU8(R9, R8, l.ShapeUnique)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondNE, ok)
	a.LoadU8(R9, R8, l.ShapeLoose)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, e.Fail)
	a.Bind(ok)
}

// DictProto is the read of a dictionary object's entry where it names
// prototypes (vm's dictRead), from the object, a dictionary object
// (DictObject), in RSI, its shape in R8 and the key in RDX: the object has
// no property of the key -- its keys scanned, or its index asked
// (IndexFind) -- its prototype is the entry's p1, of its s1, and p1's the
// entry's p2, of its s2, where it names one; done with the value's address
// in R8. RCX and R9 are its scratch, and RDX where the entry names p2.
func (e *AMD64) DictProto(done func()) {
	a, l := e.A, e.L
	scan, absent, p2, have, indexed := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(R8, l.ShapeIndex, 0)
	a.Jcc(CondNE, indexed)
	a.Load(RCX, R8, l.ShapeKeys)
	e.loadValn(R9, RSI, R8)
	a.Bind(scan)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, absent)
	a.LoadU32(R8, RCX, l.KeyKey)
	a.Op(Cmp, R8, RDX, false)
	a.Jcc(CondE, e.Fail)
	a.OpImm(Add, RCX, l.KeySize, true)
	a.OpImm(Sub, R9, 1, true)
	a.Jmp(scan)
	a.Bind(absent)
	e.site(RCX)
	e.loadShape(R8, RSI, R9)
	a.LoadU32(R8, R8, l.ShapeProto)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, e.Fail)
	a.CmpMem(R8, RCX, l.CacheP1, false)
	a.Jcc(CondNE, e.Fail)
	a.Load(R9, RDI, l.CtxCageBase)
	a.LeaIdx(R8, R9, R8, 8, 0)
	e.shapeMatch(R8, RCX, l.CacheS1, R9)
	a.LoadU32(R9, RCX, l.CacheP2)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondNE, p2)
	a.Jmp(have)
	a.Bind(p2)
	a.LoadU16(RDX, R8, l.ObjFlags)
	a.OpImm(And, RDX, l.PolyProto, false)
	a.Jcc(CondNE, e.Fail)
	a.LoadU32(R8, R8, l.ObjShape)
	a.Load(RDX, RDI, l.CtxRT)
	a.CmpMem(R8, RDX, l.RtShapeTable+8, true)
	a.Jcc(CondAE, e.Fail)
	a.Load(RDX, RDX, l.RtShapeTable)
	a.LoadIdx(RDX, RDX, R8, 8, 0)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, e.Fail)
	a.CmpMem(R9, RDX, l.ShapeProto, false)
	a.Jcc(CondNE, e.Fail)
	a.Load(RDX, RDI, l.CtxCageBase)
	a.LeaIdx(R8, RDX, R9, 8, 0)
	e.shapeMatch(R8, RCX, l.CacheS2, RDX)
	a.Bind(have)
	a.LoadS32(R9, RCX, l.CacheIdx)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondS, e.Fail)
	a.MovRR(RSI, R8)
	e.valSlot(R8, RSI, R9, RCX)
	done()
	a.Bind(indexed)
	e.IndexFind(RDX, R8, RCX, R9, e.Fail, absent)
}

// Own is the read, from own, of the object's own plain data property of
// the key in RDX, of an ordinary object in RSI whose shape is in R8: of a
// table of no index found by its keys as plainOwnAt finds it, done with
// the value's address in RCX; of one with an index, at indexed (OwnIndexed).
// A key the object has not, or of no plain data property, goes to Fail.
// R8 and R9 are its scratch.
func (e *AMD64) Own(own, indexed Label, done func()) {
	a, l := e.A, e.L
	ownLoop, ownNext := a.NewLabel(), a.NewLabel()
	a.Bind(own)
	a.LoadU8(R9, RSI, l.ObjClass)
	a.OpImm(Cmp, R9, l.ClassObject, false)
	a.Jcc(CondNE, e.Fail)
	a.CmpMemImm8(R8, l.ShapeIndex, 0)
	a.Jcc(CondNE, indexed)
	a.Load(RCX, R8, l.ShapeKeys)
	e.loadValn(R9, RSI, R8)
	a.Bind(ownLoop)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, e.Fail)
	a.LoadU32(R8, RCX, l.KeyKey)
	a.Op(Cmp, R8, RDX, false)
	a.Jcc(CondNE, ownNext)
	a.LoadU8(R8, RCX, l.KeyFlags)
	a.OpImm(And, R8, l.OddKey, false)
	a.Jcc(CondNE, e.Fail)
	e.loadValn(R8, RSI, RCX)
	a.Op(Sub, R8, R9, true)
	e.valSlot(RCX, RSI, R8, R9)
	done()
	a.Bind(ownNext)
	a.OpImm(Add, RCX, l.KeySize, true)
	a.OpImm(Sub, R9, 1, true)
	a.Jmp(ownLoop)
}

// OwnIndexed is Own's read where the object's table has an index, from
// indexed: the key found as vm's findOwn finds it (IndexFind), a plain
// data property done with the value's address in RCX.
func (e *AMD64) OwnIndexed(indexed Label, done func()) {
	a, l := e.A, e.L
	found := a.NewLabel()
	a.Bind(indexed)
	e.IndexFind(RDX, R8, RCX, R9, found, e.Fail)
	a.Bind(found)
	a.LoadU8(R9, R8, l.KeyFlags)
	a.OpImm(And, R9, l.OddKey, false)
	a.Jcc(CondNE, e.Fail)
	a.MovRR(R8, RCX)
	e.valSlot(RCX, RSI, R8, R9)
	done()
}

// OwnWrite is the write of the object's own plain writable data property
// of the key in RCX, of an ordinary object in RSI whose shape, not nil, is
// in R8, as setPropCached makes it: of a table of no index found by its
// keys, of one with an index at indexed (OwnWriteIndexed), done with the
// value's place in RAX -- where the object's layout is not one Go is told
// of the writes of (pristine), nor the property one (Taken). A key the object has not goes to absent;
// anything else to Fail. R8 and R9 are its scratch.
func (e *AMD64) OwnWrite(indexed, absent Label, done func()) {
	a, l := e.A, e.L
	scan, scanNext := a.NewLabel(), a.NewLabel()
	// Its own, in a table of no index: the keys scanned.
	a.CmpMemImm8(R8, l.ShapeIndex, 0)
	a.Jcc(CondNE, indexed)
	a.Load(RAX, R8, l.ShapeKeys)
	e.loadValn(R9, RSI, R8)
	a.Bind(scan)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, absent)
	a.LoadU32(R8, RAX, l.KeyKey)
	a.Op(Cmp, R8, RCX, false)
	a.Jcc(CondNE, scanNext)
	a.LoadU8(R8, RAX, l.KeyFlags)
	a.OpImm(And, R8, l.OddKey|l.Writable|l.Taken, false)
	a.OpImm(Cmp, R8, l.Writable, false)
	a.Jcc(CondNE, e.Fail)
	e.loadShape(R8, RSI, RAX)
	a.LoadU8(R8, R8, l.ShapePristine)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, e.Fail)
	// The value's place: the table's length less the keys left, the one
	// found among them.
	e.loadValn(R8, RSI, RAX)
	a.Op(Sub, R8, R9, true)
	e.valSlot(RAX, RSI, R8, R9)
	done()
	a.Bind(scanNext)
	a.OpImm(Add, RAX, l.KeySize, true)
	a.OpImm(Sub, R9, 1, true)
	a.Jmp(scan)
}

// OwnWriteIndexed is OwnWrite's where the object's table has an index,
// from indexed: the key found as vm's findOwn finds it (IndexFind), done
// with the value's place in RAX; a key the object has not goes to absent.
func (e *AMD64) OwnWriteIndexed(indexed, absent Label, done func()) {
	a, l := e.A, e.L
	found := a.NewLabel()
	a.Bind(indexed)
	e.IndexFind(RCX, R8, RAX, R9, found, absent)
	a.Bind(found)
	a.LoadU8(R9, R8, l.KeyFlags)
	a.OpImm(And, R9, l.OddKey|l.Writable|l.Taken, false)
	a.OpImm(Cmp, R9, l.Writable, false)
	a.Jcc(CondNE, e.Fail)
	e.loadShape(R8, RSI, R9)
	a.LoadU8(R8, R8, l.ShapePristine)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, e.Fail)
	a.MovRR(R8, RAX)
	e.valSlot(RAX, RSI, R8, R9)
	done()
}

// IndexFind is vm's findOwn of the key in key in the table of the object
// in RSI, whose layout has an index (more than linearScanLimit
// properties): the index's recent entry for the key, what it says checked
// against the table, as findOwn checks it; or else the index's slots,
// probed as slotTable.get probes them, what they say remembered in the
// recent entry as findOwn remembers it -- a key and a position, no
// pointer. At found, i is the property's position and s the address of
// its key among the layout's; at absent, the object has no property of the
// key. key is kept; s, i and t are its scratch, and the context's scratch
// word holds the key while the slots are probed.
func (e *AMD64) IndexFind(key, s, i, t Reg, found, absent Label) {
	a, l := e.A, e.L
	l.check()
	slots, loop, hit, none, remember := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	recent := l.IdxRecent
	// The recent entry: a position, which the table's key there and its
	// length confirm, or none.
	e.loadShape(t, RSI, s)
	a.Load(t, t, l.ShapeIndex)
	a.MovRR32(i, key)
	a.OpImm(And, i, 15, false)
	a.LeaIdx(s, t, i, 8, recent)
	a.CmpMem(key, s, l.RecentKey, false)
	a.Jcc(CondNE, slots)
	a.LoadS32(i, s, l.RecentIdx)
	a.Op(Test, i, i, true)
	a.Jcc(CondS, absent)
	e.loadValn(t, RSI, s)
	a.Op(Cmp, i, t, true)
	a.Jcc(CondAE, absent)
	e.loadShape(s, RSI, t)
	a.Load(s, s, l.ShapeKeys)
	a.LeaIdx(s, s, i, 8, 0)
	a.CmpMem(key, s, l.KeyKey, false)
	a.Jcc(CondNE, slots)
	a.LoadU8(t, s, l.KeyFlags)
	a.OpImm(And, t, l.Deleted, false)
	a.Jcc(CondNE, slots)
	a.Jmp(found)
	// The slots, from the key's home on, to the key's entry or an empty
	// one: s their base, t their mask, i the entry, key the entry's word
	// while the key waits in the scratch.
	a.Bind(slots)
	e.loadShape(t, RSI, s)
	a.Load(t, t, l.ShapeIndex)
	a.Load(s, t, l.IdxSlots)
	a.Load(t, t, l.IdxSlots+8)
	a.OpImm(Sub, t, 1, true)
	a.MovImm(i, l.SlotHomeMul)
	a.Imul32(i, key)
	a.ShiftImm(Shr, i, uint8(l.SlotHomeShift), false)
	a.Store(RDI, l.CtxScratchKey, key)
	a.Bind(loop)
	a.Op(And, i, t, true)
	a.LoadIdx(key, s, i, 8, 0)
	a.CmpMem(key, RDI, l.CtxScratchKey, false)
	a.Jcc(CondE, hit)
	a.ShiftImm(Shr, key, 32, true)
	a.OpImm(Cmp, key, l.SlotEmpty, false)
	a.Jcc(CondE, none)
	a.OpImm(Add, i, 1, true)
	a.Jmp(loop)
	a.Bind(hit)
	a.LeaIdx(t, s, i, 8, 0)
	a.LoadS32(i, t, l.SlotIdx)
	a.Op(Test, i, i, true)
	a.Jcc(CondNS, remember)
	a.Bind(none)
	a.MovImm(i, ^uint64(0))
	// What the slots say, remembered: the key, and its position or -1 --
	// a deleted entry's too, as get reports it missing -- then checked
	// against the table, as findOwn checks it.
	a.Bind(remember)
	a.Load(key, RDI, l.CtxScratchKey)
	e.loadShape(t, RSI, s)
	a.Load(t, t, l.ShapeIndex)
	a.MovRR32(s, key)
	a.OpImm(And, s, 15, false)
	a.LeaIdx(t, t, s, 8, recent)
	a.Store32(t, l.RecentKey, key)
	a.Store32(t, l.RecentIdx, i)
	a.Op(Test, i, i, true)
	a.Jcc(CondS, absent)
	e.loadValn(t, RSI, s)
	a.Op(Cmp, i, t, true)
	a.Jcc(CondAE, absent)
	e.loadShape(s, RSI, t)
	a.Load(s, s, l.ShapeKeys)
	a.LeaIdx(s, s, i, 8, 0)
	a.CmpMem(key, s, l.KeyKey, false)
	a.Jcc(CondNE, absent)
	a.LoadU8(t, s, l.KeyFlags)
	a.OpImm(And, t, l.Deleted, false)
	a.Jcc(CondNE, absent)
	a.Jmp(found)
}
