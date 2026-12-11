//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"sync"
	"sync/atomic"

	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// A stamped template's hot code is one of the compiler's own sequences
// (a seg method, of assembler calls alone) recorded once for the process
// and copied at each use, its operands added into the fields they change
// (asm/arm64's Stamp): the same words the calls emit, which
// TestStampsAsEmitted holds them to, without encoding them anew. A compile
// emits the sequence itself where its operands are past the stamp's forms,
// in code with pools where a pool would fall due within it or a branch of
// it is to a label past its reach (CanStamp), and in a debugging run.

// stampSlot is a sequence's stamp, recorded at its first use, for the
// layout it was recorded with.
type stampSlot struct {
	_   [0]func()
	mu  sync.Mutex
	rec atomic.Pointer[stampRec]
}

// stampRec is a stamp and the layout it was recorded with; s nil where
// the sequence could not be stamped.
type stampRec struct {
	l *Layout
	s *a64.Stamp
}

// stampOf is slot's stamp of seg, recorded with nops zero operands and n
// labels at its first use, or nil where none is to be used: in code with
// pools where CanStamp says no, in a debugging run, with NoStamps, where NewStamp refused the
// sequence, and for a compile of another Layout than the one recorded.
// The slots are the process's, shared by every compile: recorded once,
// under the slot's lock, for the Layout of the first compile that asks,
// and read by an atomic load; a compile of another Layout gets no stamp
// (r.l != c.l) and emits the sequence itself.
func (c *Compiler) stampOf(slot *stampSlot, seg func(*Compiler, []int64, []Label), nops int, labels []Label) *a64.Stamp {
	if DebugX != 0 || c.noStamps {
		return nil
	}
	r := slot.rec.Load()
	if r == nil {
		var ops0Buf [8]int64
		ops0 := ops0Buf[:nops]
		r = c.recordStamp(slot, seg, ops0, len(labels))
	}
	if r.l != c.l || r.s == nil {
		return nil
	}
	if !c.a.Unpooled && !c.a.CanStamp(r.s, labels) {
		return nil
	}
	return r.s
}

// stampOfAt is stampOf with the base operands ops0, for a sequence whose
// operands at zero are of another form than its uses' (ownedCallCntOps0).
// The slot is recorded with the ops0 of its first use, which every use of
// it must give.
func (c *Compiler) stampOfAt(slot *stampSlot, seg func(*Compiler, []int64, []Label), ops0 []int64, labels []Label) *a64.Stamp {
	if DebugX != 0 || c.noStamps {
		return nil
	}
	r := slot.rec.Load()
	if r == nil {
		r = c.recordStamp(slot, seg, ops0, len(labels))
	}
	if r.l != c.l || r.s == nil {
		return nil
	}
	if !c.a.Unpooled && !c.a.CanStamp(r.s, labels) {
		return nil
	}
	return r.s
}

// stampOfIC1 is stampOfAt for IC form 1 (4096 <= C*CacheSize < 65536,
// off&0xfff != 0): the base index c0 and ops0 are computed only on the cold
// recording path so the hot path performs no division and allocates nothing.
func (c *Compiler) stampOfIC1(slot *stampSlot, seg func(*Compiler, []int64, []Label), nops int, labels []Label) *a64.Stamp {
	if DebugX != 0 || c.noStamps {
		return nil
	}
	r := slot.rec.Load()
	if r == nil {
		r = c.recordStampIC1(slot, seg, nops, len(labels))
	}
	if r.l != c.l || r.s == nil {
		return nil
	}
	if !c.a.Unpooled && !c.a.CanStamp(r.s, labels) {
		return nil
	}
	return r.s
}

// arm64IC1Base returns the base site index c0 for recording IC form 1
// (4096 <= C*CacheSize < 65536, off&0xfff != 0), or false if none fits.
func arm64IC1Base(l *Layout) (int64, bool) {
	cs := int64(l.CacheSize)
	c0 := 4096/cs + 1
	for (c0*cs)&0xfff == 0 || ((c0+1)*cs)&0xfff == 0 || ((c0+2)*cs)&0xfff == 0 {
		c0++
	}
	return c0, (c0+2)*cs < 65536
}

//go:noinline
func (c *Compiler) recordStampIC1(slot *stampSlot, seg func(*Compiler, []int64, []Label), nops int, nlabs int) *stampRec {
	c0, ok := arm64IC1Base(c.l)
	if !ok {
		slot.mu.Lock()
		defer slot.mu.Unlock()
		if cur := slot.rec.Load(); cur != nil {
			return cur
		}
		r := &stampRec{l: c.l}
		slot.rec.Store(r)
		return r
	}
	var ops0Buf [4]int64
	ops0 := ops0Buf[:nops]
	ops0[nops-1] = c0
	return c.recordStamp(slot, seg, ops0, nlabs)
}

// arm64StampRecPool pools reusable compilers for first-time stamp recording so
// sequential recordings reuse one Compiler without heap-allocating per slot
// and concurrent cold starts record different slots without a global mutex.
var arm64StampRecPool = sync.Pool{
	New: func() any {
		sc := new(Compiler)
		sc.a.Reserve(256, 32, 32)
		return sc
	},
}

// recordStamp records slot's stamp (stampOf).
//
//go:noinline
func (c *Compiler) recordStamp(slot *stampSlot, seg func(*Compiler, []int64, []Label), ops0 []int64, n int) *stampRec {
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if r := slot.rec.Load(); r != nil {
		return r
	}
	sc := arm64StampRecPool.Get().(*Compiler)
	sc.recorder(c.l)
	s, err := a64.NewStamp(&sc.a, ops0, n, func(ops []int64, labels []Label) { seg(sc, ops, labels) })
	sc.l = nil
	arm64StampRecPool.Put(sc)
	r := &stampRec{l: c.l}
	if err == nil {
		r.s = s
	}
	slot.rec.Store(r)
	return r
}

// slotForm reports whether register r's slot is at an offset of the
// stamps' forms: its two words' within a scaled 12-bit offset.
func slotForm(r uint16) bool { return slotOff(r)+8 < 8*4096 }

// arm64ICForm returns the stamp form (0 for off < 4096, 1 for 4096 <= off <
// 65536 with off&0xfff != 0), or -1 if site C is outside the stampable forms.
func arm64ICForm(l *Layout, C int) int {
	if C < 0 {
		return -1
	}
	off := int64(C) * int64(l.CacheSize)
	if off < 4096 {
		return 0
	}
	if off < 65536 && off&0xfff != 0 {
		return 1
	}
	return -1
}

// The stamps' slots, one for each stamped sequence (seg...): getProp's and
// getMethod's for an entry of each kind (own, cell-validated, one and two
// prototypes up) and IC offset form (0: <4096, 1: 4096..65535), setProp's own
// entry's, move's, ownedCall's with and without a count, layOwnedCont's body,
// layPrimMethod's start, layRecvStore's, getIndex's and setIndex's Array
// paths, typed array inline read/write paths, upval, getGlobal, truth, and
// loadConst.
var (
	getPropStamps      [4][2]stampSlot // [kindIdx][icForm]
	getMethodStamps    [4][2]stampSlot // [kindIdx][icForm]
	setPropOwnStamps   [2]stampSlot    // [icForm]
	moveSlotStamp      stampSlot
	ownedCallCntStamp  stampSlot
	ownedCallPlainSt   stampSlot
	ownedContBodyStamp stampSlot
	primMethodPreStamp stampSlot
	recvStoreStamp     stampSlot
	getIndexArrStamp   stampSlot
	setIndexArrStamp   stampSlot
	getUpvalStamp      stampSlot
	getGlobalStamps    [3][2]stampSlot // [mode][icForm]
	setGlobalStamps    [3][2]stampSlot // [mode][icForm]
	equalityStamps     [2]stampSlot    // [loose]
	truthStamp         stampSlot
	loadConst0Stamp    stampSlot
	loadConstOffStamp  stampSlot
	typedReadStamps    [16]stampSlot // [elemKind]
	typedWriteStamps   [16]stampSlot // [elemKind]
)

// segReadSlotKind is readSlot's code for an entry of kind ICOwn, ICCell,
// ICProto1 or ICProto2, word for word: the entry at x1 checked against
// the object at x3, to proto where a check fails, then holder bound and
// the slot's address put in x4. It leaves the cold piece and the routine
// readSlot asks for to its caller.
func (c *Compiler) segReadSlotKind(kind int, proto, holder Label) {
	a := &c.a
	l := c.l
	if kind == ICOwn {
		c.shapeCmp(x4, x3, x1, l.CacheOwnShape)
		a.BCond(a64.NE, proto)
	} else {
		c.shapeCmp(x4, x3, x1, l.CacheShape)
		a.BCond(a64.NE, proto)
		a.LoadU8(x6, x1, l.CacheGetter)
		a.Cbnz(x6, proto, false)
		if kind == ICCell {
			a.Load(x4, x1, l.CacheCell)
			a.Cbz(x4, proto, true)
			a.LoadU8(x6, x4, l.CellValid)
			a.Cbz(x6, proto, false)
			a.Load(x3, x1, l.CacheP2)
		} else {
			a.Load(x6, x1, l.CacheCell)
			a.Cbnz(x6, proto, true)
			a.Load(x4, x1, l.CacheP1)
			a.Cbz(x4, proto, true)
			c.shapeCmp(x5, x4, x1, l.CacheS1)
			a.BCond(a64.NE, proto)
			a.Load(x5, x1, l.CacheP2)
			if kind == ICProto1 {
				a.Cbnz(x5, proto, true)
				a.MovRR(x3, x4)
			} else {
				a.Cbz(x5, proto, true)
				c.shapeCmp(x4, x5, x1, l.CacheS2)
				a.BCond(a64.NE, proto)
				a.MovRR(x3, x5)
			}
		}
	}
	a.Bind(holder)
	a.LoadS32(x4, x1, l.CacheIdx)
	c.valp(x4, x3, x4)
}

// segGetPropOwn is get_prop's hot code for an own property, operands A,
// B and C, labels miss, proto, holder, marking and done.
func (c *Compiler) segGetPropOwn(ops []int64, labels []Label) {
	c.segGetPropKind(ICOwn, ops, labels)
}

// segGetPropCell is segGetPropOwn's for a property found by a validity
// cell (ICCell).
func (c *Compiler) segGetPropCell(ops []int64, labels []Label) {
	c.segGetPropKind(ICCell, ops, labels)
}

// segGetPropProto1 is segGetPropOwn's for the prototype's property
// (ICProto1).
func (c *Compiler) segGetPropProto1(ops []int64, labels []Label) {
	c.segGetPropKind(ICProto1, ops, labels)
}

// segGetPropProto2 is segGetPropOwn's for the prototype's prototype's
// property (ICProto2).
func (c *Compiler) segGetPropProto2(ops []int64, labels []Label) {
	c.segGetPropKind(ICProto2, ops, labels)
}

// segGetPropKind is getProp's code for an entry of kind, as getProp emits
// it with its object check, icEntry, readSlot and the value's store:
// operands A, B and C, labels miss, proto, holder, marking and done.
func (c *Compiler) segGetPropKind(kind int, ops []int64, labels []Label) {
	a := &c.a
	A, B, C := uint16(ops[0]), uint16(ops[1]), int(ops[2])
	miss, proto, holder, marking, done := labels[0], labels[1], labels[2], labels[3], labels[4]
	c.object(B, miss)
	c.icEntry(C)
	c.segReadSlotKind(kind, proto, holder)
	a.Load(x5, x4, 0)
	a.Load(x4, x4, 8)
	c.storeNumPtrHot(A, marking, done)
}

// getPropStamped is getProp's path for an ICOwn, ICCell, ICProto1 or
// ICProto2 site whose operands fit the stamps' forms (the entry's offset
// within a 12-bit immediate), not megamorphic: the code by its stamp, or
// emitted itself where stampOf gives none, then readSlot's cold piece
// and storeNumPtr's stub. It reports whether it took the site.
func (c *Compiler) getPropStamped(A, B uint16, C int, miss Label) bool {
	l := c.l
	if !slotForm(A) || !slotForm(B) {
		return false
	}
	cf := arm64ICForm(l, C)
	if cf < 0 {
		return false
	}
	kind, mega := c.icInfo(C)
	var ki int
	var seg func(*Compiler, []int64, []Label)
	switch kind {
	case ICOwn:
		ki, seg = 0, (*Compiler).segGetPropOwn
	case ICCell:
		ki, seg = 1, (*Compiler).segGetPropCell
	case ICProto1:
		ki, seg = 2, (*Compiler).segGetPropProto1
	case ICProto2:
		ki, seg = 3, (*Compiler).segGetPropProto2
	default:
		return false
	}
	if l.SharedSize != 0 && mega {
		return false
	}
	a := &c.a
	l0 := a.NewLabels(4)
	proto, holder, marking, done := l0, l0+1, l0+2, l0+3
	ops := [3]int64{int64(A), int64(B), int64(C)}
	labels := [5]Label{miss, proto, holder, marking, done}
	var s *a64.Stamp
	if cf == 0 {
		s = c.stampOf(&getPropStamps[ki][0], seg, len(ops), labels[:])
	} else {
		s = c.stampOfIC1(&getPropStamps[ki][1], seg, len(ops), labels[:])
	}
	if s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segGetPropKind(kind, ops[:], labels[:])
	}
	// readSlot's cold piece and storeNumPtr's stub, in their order.
	c.laterK(coldItem{f: ckRoutine2, l: [5]int32{int32(proto), int32(holder), int32(miss), int32(c.protoRoutine())}})
	c.cache.drop(A)
	c.stub(stub{kind: stubImm, at: int32(marking), back: int32(done), to: int32(c.slotStoreRoutine()), imm: uint64(slotOff(A) + 8)})
	return true
}

// segGetMethodOwn is segGetMethodKind for an own property (ICOwn).
func (c *Compiler) segGetMethodOwn(ops []int64, labels []Label) {
	c.segGetMethodKind(ICOwn, ops, labels)
}

// segGetMethodCell is segGetMethodKind for a property found by a validity
// cell (ICCell).
func (c *Compiler) segGetMethodCell(ops []int64, labels []Label) {
	c.segGetMethodKind(ICCell, ops, labels)
}

// segGetMethodProto1 is segGetMethodKind for the prototype's property
// (ICProto1).
func (c *Compiler) segGetMethodProto1(ops []int64, labels []Label) {
	c.segGetMethodKind(ICProto1, ops, labels)
}

// segGetMethodProto2 is segGetMethodKind for the prototype's prototype's
// property (ICProto2).
func (c *Compiler) segGetMethodProto2(ops []int64, labels []Label) {
	c.segGetMethodKind(ICProto2, ops, labels)
}

// segGetMethodKind is getMethod's code for an object's method from an
// entry of kind, as getMethod emits it past primMethod: the object check
// to prim, the receiver's store to R[A+1] (to recvMark while the
// collector marks, on at recv), icEntry, readSlot and the method's store
// to R[A], end bound last. Operands A, B and C; labels prim, recvMark,
// recv, proto, holder, marking, done and end.
func (c *Compiler) segGetMethodKind(kind int, ops []int64, labels []Label) {
	a := &c.a
	A, B, C := uint16(ops[0]), uint16(ops[1]), int(ops[2])
	prim, recvMark, recv, proto, holder, marking, done, end := labels[0], labels[1], labels[2], labels[3], labels[4], labels[5], labels[6], labels[7]
	c.ldSlot(x5, B)
	c.isObject(x5, prim)
	c.ldPtr(x3, B)
	a.Store(rgs, slotOff(A+1), x5)
	c.testMarking(recvMark)
	a.Store(rgs, slotOff(A+1)+8, x3)
	a.Bind(recv)
	c.icEntry(C)
	c.segReadSlotKind(kind, proto, holder)
	a.Load(x5, x4, 0)
	a.Load(x4, x4, 8)
	c.storeNumPtrHot(A, marking, done)
	a.Bind(end)
}

// getMethodStamped is getMethod's path for an ICOwn, ICCell, ICProto1 or
// ICProto2 site whose operands fit the stamps' forms, not megamorphic:
// the code by its stamp, or emitted itself where stampOf gives none, then
// the receiver's store's and readSlot's cold pieces and storeNumPtr's
// stub in getMethod's order. It reports whether it took the site.
func (c *Compiler) getMethodStamped(A, B uint16, C int, prim, done, miss Label) bool {
	l := c.l
	if !slotForm(A) || !slotForm(A+1) || !slotForm(B) {
		return false
	}
	cf := arm64ICForm(l, C)
	if cf < 0 {
		return false
	}
	kind, mega := c.icInfo(C)
	var ki int
	var seg func(*Compiler, []int64, []Label)
	switch kind {
	case ICOwn:
		ki, seg = 0, (*Compiler).segGetMethodOwn
	case ICCell:
		ki, seg = 1, (*Compiler).segGetMethodCell
	case ICProto1:
		ki, seg = 2, (*Compiler).segGetMethodProto1
	case ICProto2:
		ki, seg = 3, (*Compiler).segGetMethodProto2
	default:
		return false
	}
	if l.SharedSize != 0 && mega {
		return false
	}
	a := &c.a
	l0 := a.NewLabels(6)
	recvMark, recv, proto, holder, marking, storeDone := l0, l0+1, l0+2, l0+3, l0+4, l0+5
	ops := [3]int64{int64(A), int64(B), int64(C)}
	labels := [8]Label{prim, recvMark, recv, proto, holder, marking, storeDone, done}
	var s *a64.Stamp
	if cf == 0 {
		s = c.stampOf(&getMethodStamps[ki][0], seg, len(ops), labels[:])
	} else {
		s = c.stampOfIC1(&getMethodStamps[ki][1], seg, len(ops), labels[:])
	}
	if s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segGetMethodKind(kind, ops[:], labels[:])
	}
	// Preserve exact cold/stub order as getMethod's unstamped path.
	c.laterK(coldItem{f: ckRecvStore, l: [5]int32{int32(recvMark), int32(recv), int32(c.barrierRoutine())}, r: [2]uint16{A + 1, B}})
	c.laterK(coldItem{f: ckRoutine2, l: [5]int32{int32(proto), int32(holder), int32(miss), int32(c.protoRoutine())}})
	c.cache.drop(A)
	c.cache.drop(A + 1)
	c.stub(stub{kind: stubImm, at: int32(marking), back: int32(storeDone), to: int32(c.slotStoreRoutine()), imm: uint64(slotOff(A) + 8)})
	return true
}

// segSetPropOwn is setProp's code for a site whose entry is not the one
// for dictionary objects and whose value is not held, as setProp emits
// it: the object check, icEntry, the own shape's check to other, store
// bound, R[B] stored at the slot (to marking while the collector marks),
// done and after bound. Operands A, B and C; labels miss, other, store,
// marking, done and after.
func (c *Compiler) segSetPropOwn(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	A, B, C := uint16(ops[0]), uint16(ops[1]), int(ops[2])
	miss, other, store, marking, done, after := labels[0], labels[1], labels[2], labels[3], labels[4], labels[5]
	c.object(A, miss)
	c.icEntry(C)
	c.shapeCmp(x4, x3, x1, l.CacheOwnShape)
	a.BCond(a64.NE, other)
	a.LoadS32(x0, x1, l.CacheIdx)
	c.valp(x0, x3, x0)
	a.Bind(store)
	c.ldSlot(x5, B)
	c.ldPtr(x4, B)
	a.Store(x0, 0, x5)
	c.testMarking(marking)
	a.Store(x0, 8, x4)
	a.Bind(done)
	a.Bind(after)
}

// setPropOwnStamped is segSetPropOwn's path where the operands fit the
// stamps' forms: the code by its stamp, or emitted itself where stampOf
// gives none, and storeAt's stub. It reports whether it took the site;
// the caller lays other's cold piece.
func (c *Compiler) setPropOwnStamped(A, B uint16, C int, miss, other, store, after Label) bool {
	l := c.l
	if !slotForm(A) || !slotForm(B) {
		return false
	}
	cf := arm64ICForm(l, C)
	if cf < 0 {
		return false
	}
	a := &c.a
	l0 := a.NewLabels(2)
	marking, done := l0, l0+1
	ops := [3]int64{int64(A), int64(B), int64(C)}
	labels := [6]Label{miss, other, store, marking, done, after}
	var s *a64.Stamp
	if cf == 0 {
		s = c.stampOf(&setPropOwnStamps[0], (*Compiler).segSetPropOwn, len(ops), labels[:])
	} else {
		s = c.stampOfIC1(&setPropOwnStamps[1], (*Compiler).segSetPropOwn, len(ops), labels[:])
	}
	if s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segSetPropOwn(ops[:], labels[:])
	}
	c.stub(stub{kind: stubStoreAt, at: int32(marking), back: int32(done), to: int32(c.barrierRoutine())})
	return true
}

// segMoveSlot is move's copy of R[B], a register not held, to R[A] in
// the frame, as move emits it (ldSlot and storeValue): operands A and B,
// labels marking and done.
func (c *Compiler) segMoveSlot(ops []int64, labels []Label) {
	A, B := uint16(ops[0]), uint16(ops[1])
	marking, done := labels[0], labels[1]
	c.ldSlot(x5, B)
	c.a.Load(x4, rgs, slotOff(B)+8)
	c.storeNumPtrHot(A, marking, done)
}

// moveSlotStamped is move's copy where both registers fit the slots'
// forms: the code by its stamp, or emitted itself where stampOf gives
// none, and storeNumPtr's stub. It reports whether it took the copy.
func (c *Compiler) moveSlotStamped(A, B uint16) bool {
	if !slotForm(A) || !slotForm(B) {
		return false
	}
	a := &c.a
	l0 := a.NewLabels(2)
	marking, done := l0, l0+1
	ops := [2]int64{int64(A), int64(B)}
	labels := [2]Label{marking, done}
	if s := c.stampOf(&moveSlotStamp, (*Compiler).segMoveSlot, len(ops), labels[:]); s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segMoveSlot(ops[:], labels[:])
	}
	c.stub(stub{kind: stubImm, at: int32(marking), back: int32(done), to: int32(c.slotStoreRoutine()), imm: uint64(slotOff(A) + 8)})
	return true
}

// ownedCallCntOps0 is segOwnedCallCount's base operand, the count's
// offset: the least a call's count has (countOff's 8*(1+C)), and not 0,
// at which ccElem leaves out its add and the sequence is of another form.
var ownedCallCntOps0 = [1]int64{8}

// segOwnedCallCount is ownedCall's code in Shared code with a count: the
// count, at operand 0 past the context's counts (ccElem), taken up, then
// segOwnedCallPlain's. Labels cont and next.
func (c *Compiler) segOwnedCallCount(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	off := uint64(ops[0])
	cont, next := labels[0], labels[1]
	c.ccElem(x4, l.CCCounts, off)
	a.Load(x5, x4, 0)
	a.AddImm(x5, x5, 1, true)
	a.Store(x4, 0, x5)
	a.Adr(x4, cont)
	a.Store(ctx, l.CtxBLRet, x4)
	a.Adr(x4, next)
	a.Store(ctx, l.CtxBLNext, x4)
}

// segOwnedCallPlain is ownedCall's setting of the continuation's address,
// cont, and the next instruction's, next, in the context. No operands.
func (c *Compiler) segOwnedCallPlain(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	cont, next := labels[0], labels[1]
	a.Adr(x4, cont)
	a.Store(ctx, l.CtxBLRet, x4)
	a.Adr(x4, next)
	a.Store(ctx, l.CtxBLNext, x4)
}

// segOwnedContBody is layOwnedCont's code past the jump to the owned
// continuation routine: back bound, and the returned Value, in the
// context's CtxV0 and CtxV1, stored to R[B] (storeValue's). Operand B;
// labels back, marking and done.
func (c *Compiler) segOwnedContBody(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	B := uint16(ops[0])
	back, marking, done := labels[0], labels[1], labels[2]
	a.Bind(back)
	a.Load(x5, ctx, l.CtxV0)
	a.Load(x4, ctx, l.CtxV1)
	c.storeNumPtrHot(B, marking, done)
}

// segPrimMethodPre is layPrimMethod's start: labels[0] (prim) bound, a
// BigInt's receiver to labels[1] (big), and the address of labels[2]
// (miss) in the context's scratch word. No operands; the key and the
// registers' offsets that follow vary in form, and are emitted directly.
func (c *Compiler) segPrimMethodPre(ops []int64, labels []Label) {
	a := &c.a
	a.Bind(labels[0])
	c.const64(x1, c.l.ShortBigBase-1)
	a.Cmp(x5, x1, true)
	a.BCond(a64.HS, labels[1])
	a.AdrJump(x1, labels[2])
	a.Store(ctx, c.l.CtxScratch+96, x1)
}

// segRecvStore is layRecvStore's code: the receiver's pointer word, x3,
// stored to R[A1] by the barrier's routine, the receiver read again from
// R[B], on at recv. Operands A1 and B; labels marking (bound here), back
// (bound here), the barrier's routine and recv.
func (c *Compiler) segRecvStore(ops []int64, labels []Label) {
	a := &c.a
	A1, B := uint16(ops[0]), uint16(ops[1])
	marking, back, barrier, recv := labels[0], labels[1], labels[2], labels[3]
	a.Bind(marking)
	a.AddImm(x0, rgs, int64(slotOff(A1)+8), true)
	a.MovRR(x1, x3)
	c.link(back)
	c.jmpTo(barrier)
	a.Bind(back)
	c.ldPtr(x3, B)
	a.B(recv)
}

// segGetIndexArr is getIndex's read of an Array's element: the object at
// x3 not an Array to other; one whose elements are not its extension's
// alone, an index in x1 past them, or a hole, to miss; the element's
// number word left in x5 and its address in x1. No operands; labels other
// and miss.
func (c *Compiler) segGetIndexArr(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	other, miss := labels[0], labels[1]
	a.LoadU8(x2, x3, l.ObjClass)
	a.CmpImm(x2, int64(l.ClassArray), false)
	a.BCond(a64.NE, other)
	c.elemsDense(l.FlagMapped|l.FlagExt, miss)
	c.elemAt(x1, x1, miss)
	a.Load(x5, x1, 0)
	c.const64(x2, l.HoleWord)
	a.Cmp(x5, x2, true)
	a.BCond(a64.EQ, miss)
}

// segSetIndexArr is setIndex's check and address calculation for an Array's
// dense element: flags check to other, bounds check to past, slot address in
// x1, hole check to hole. No operands; labels other, past and hole.
func (c *Compiler) segSetIndexArr(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	other, past, hole := labels[0], labels[1], labels[2]
	c.elemsDense(l.FlagMapped|l.FlagShared|l.FlagExt, other)
	c.elemAt(x1, x1, past)
	c.const64(x2, l.HoleWord)
	c.cmpMem(x2, x1, 0)
	a.BCond(a64.EQ, hole)
}

// segGetUpval is getUpval's code for an upvalue index below 4096 and register
// A within slotForm: upvalAddr, the Value's words and their store to R[A].
// Operands A and idx; labels miss, marking and done.
func (c *Compiler) segGetUpval(ops []int64, labels []Label) {
	a := &c.a
	A, idx := uint16(ops[0]), uint32(ops[1])
	miss, marking, done := labels[0], labels[1], labels[2]
	c.upvalAddr(idx, miss)
	a.Load(x5, x3, 0)
	a.Load(x4, x3, 8)
	c.storeNumPtrHot(A, marking, done)
}

// getUpvalStamped emits getUpval's code by its stamp, with storeNumPtr's stub.
func (c *Compiler) getUpvalStamped(A uint16, idx uint32, miss Label) bool {
	if !slotForm(A) || idx >= 4096 {
		return false
	}
	a := &c.a
	l0 := a.NewLabels(2)
	marking, done := l0, l0+1
	ops := [2]int64{int64(A), int64(idx)}
	labels := [3]Label{miss, marking, done}
	if s := c.stampOf(&getUpvalStamp, (*Compiler).segGetUpval, len(ops), labels[:]); s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segGetUpval(ops[:], labels[:])
	}
	c.cache.drop(A)
	c.stub(stub{kind: stubImm, at: int32(marking), back: int32(done), to: int32(c.slotStoreRoutine()), imm: uint64(slotOff(A) + 8)})
	return true
}

// segGetGlobalSharedMode is getGlobal's code in Shared mode for one of the
// three epoch-check modes: 0 (held), 1 (hold via epochsFind), 2 (direct).
// Operands A and C; labels miss, marking and done.
func (c *Compiler) segGetGlobalSharedMode(mode int, ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	A, C := uint16(ops[0]), int(ops[1])
	miss, marking, done := labels[0], labels[1], labels[2]
	switch mode {
	case 0:
		a.Load(x1, ctx, l.CtxFV)
		a.Load(x3, ctx, l.CtxEpochNext)
	case 1:
		c.epochsFind()
	default:
		a.Load(x3, ctx, l.CtxEpoch)
		a.Load(x3, x3, 0)
		a.AddImm(x3, x3, 1, true)
		a.Load(x1, ctx, l.CtxCC)
		a.Load(x1, x1, l.CCEpochs)
	}
	c.cmpMem(x3, x1, int32(8*C))
	a.BCond(a64.NE, miss)
	c.icEntry(C)
	a.Load(x3, x1, l.CacheP1)
	a.LoadS32(x1, x1, l.CacheIdx)
	a.LoadU32(x4, x3, l.ObjValn)
	a.Cmp(x1, x4, true)
	a.BCond(a64.HS, miss)
	c.valp(x1, x3, x1)
	a.Load(x5, x1, 0)
	a.Load(x4, x1, 8)
	c.storeNumPtrHot(A, marking, done)
}

func (c *Compiler) segGetGlobalSharedHeld(ops []int64, labels []Label) {
	c.segGetGlobalSharedMode(0, ops, labels)
}

func (c *Compiler) segGetGlobalSharedHold(ops []int64, labels []Label) {
	c.segGetGlobalSharedMode(1, ops, labels)
}

func (c *Compiler) segGetGlobalSharedDirect(ops []int64, labels []Label) {
	c.segGetGlobalSharedMode(2, ops, labels)
}

// getGlobalSharedStamped emits getGlobal's code in Shared mode by its stamp,
// with storeNumPtr's stub and the same epoch-hold cache update as globalSlot.
func (c *Compiler) getGlobalSharedStamped(pc int, A uint16, C int, miss Label) bool {
	l := c.l
	if !slotForm(A) || C >= 4096 {
		return false
	}
	cf := arm64ICForm(l, C)
	if cf < 0 {
		return false
	}
	mode := 2
	last := pc
	seg := (*Compiler).segGetGlobalSharedDirect
	if c.cache.ep {
		mode = 0
		seg = (*Compiler).segGetGlobalSharedHeld
	} else if last = c.lastGlobalInBlock(pc); last > pc {
		mode = 1
		seg = (*Compiler).segGetGlobalSharedHold
	}
	a := &c.a
	l0 := a.NewLabels(2)
	marking, done := l0, l0+1
	ops := [2]int64{int64(A), int64(C)}
	labels := [3]Label{miss, marking, done}
	var s *a64.Stamp
	if cf == 0 {
		s = c.stampOf(&getGlobalStamps[mode][0], seg, len(ops), labels[:])
	} else {
		s = c.stampOfIC1(&getGlobalStamps[mode][1], seg, len(ops), labels[:])
	}
	if s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segGetGlobalSharedMode(mode, ops[:], labels[:])
	}
	if mode == 0 {
		if !c.cache.epLoop && int32(pc) >= c.cache.epLast {
			c.cache.ep = false
		}
	} else if mode == 1 {
		c.cache.ep = true
		c.cache.epLast = int32(last)
	}
	c.cache.drop(A)
	c.stub(stub{kind: stubImm, at: int32(marking), back: int32(done), to: int32(c.slotStoreRoutine()), imm: uint64(slotOff(A) + 8)})
	return true
}

// segSetGlobalSharedMode is setGlobal's code in Shared mode for an uncached
// register A and one of the three epoch-check modes: 0 (held), 1 (hold via
// epochsFind), 2 (direct). Operands A and C; labels miss, marking and done.
func (c *Compiler) segSetGlobalSharedMode(mode int, ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	A, C := uint16(ops[0]), int(ops[1])
	miss, marking, done := labels[0], labels[1], labels[2]
	switch mode {
	case 0:
		a.Load(x1, ctx, l.CtxFV)
		a.Load(x3, ctx, l.CtxEpochNext)
	case 1:
		c.epochsFind()
	default:
		a.Load(x3, ctx, l.CtxEpoch)
		a.Load(x3, x3, 0)
		a.AddImm(x3, x3, 1, true)
		a.Load(x1, ctx, l.CtxCC)
		a.Load(x1, x1, l.CCEpochs)
	}
	c.cmpMem(x3, x1, int32(8*C))
	a.BCond(a64.NE, miss)
	c.icEntry(C)
	a.Load(x3, x1, l.CacheP1)
	a.LoadS32(x1, x1, l.CacheIdx)
	a.LoadU32(x4, x3, l.ObjValn)
	a.Cmp(x1, x4, true)
	a.BCond(a64.HS, miss)
	c.valp(x1, x3, x1)
	c.ldSlot(x5, A)
	c.ldPtr(x4, A)
	a.MovRR(x0, x1)
	a.Store(x0, 0, x5)
	c.testMarking(marking)
	a.Store(x0, 8, x4)
	a.Bind(done)
}

func (c *Compiler) segSetGlobalSharedHeld(ops []int64, labels []Label) {
	c.segSetGlobalSharedMode(0, ops, labels)
}

func (c *Compiler) segSetGlobalSharedHold(ops []int64, labels []Label) {
	c.segSetGlobalSharedMode(1, ops, labels)
}

func (c *Compiler) segSetGlobalSharedDirect(ops []int64, labels []Label) {
	c.segSetGlobalSharedMode(2, ops, labels)
}

// setGlobalSharedStamped emits setGlobal's code in Shared mode by its stamp
// when A is not held in the register cache and fits slotForm.
func (c *Compiler) setGlobalSharedStamped(pc int, A uint16, C int, miss Label) bool {
	l := c.l
	if !slotForm(A) || C >= 4096 || c.cache.find(A) >= 0 {
		return false
	}
	cf := arm64ICForm(l, C)
	if cf < 0 {
		return false
	}
	mode := 2
	last := pc
	seg := (*Compiler).segSetGlobalSharedDirect
	if c.cache.ep {
		mode = 0
		seg = (*Compiler).segSetGlobalSharedHeld
	} else if last = c.lastGlobalInBlock(pc); last > pc {
		mode = 1
		seg = (*Compiler).segSetGlobalSharedHold
	}
	a := &c.a
	l0 := a.NewLabels(2)
	marking, done := l0, l0+1
	ops := [2]int64{int64(A), int64(C)}
	labels := [3]Label{miss, marking, done}
	var s *a64.Stamp
	if cf == 0 {
		s = c.stampOf(&setGlobalStamps[mode][0], seg, len(ops), labels[:])
	} else {
		s = c.stampOfIC1(&setGlobalStamps[mode][1], seg, len(ops), labels[:])
	}
	if s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segSetGlobalSharedMode(mode, ops[:], labels[:])
	}
	if mode == 0 {
		if !c.cache.epLoop && int32(pc) >= c.cache.epLast {
			c.cache.ep = false
		}
	} else if mode == 1 {
		c.cache.ep = true
		c.cache.epLast = int32(last)
	}
	c.stub(stub{kind: stubStoreAt, at: int32(marking), back: int32(done), to: int32(c.barrierRoutine())})
	return true
}

// segEqualityMode is equality's two-register uncached body with string compare.
// Operands A and B; labels yes, no, miss, and strEq.
func (c *Compiler) segEqualityMode(loose bool, ops []int64, labels []Label) {
	a := &c.a
	A, B := uint16(ops[0]), uint16(ops[1])
	yes, no, miss, strEq := labels[0], labels[1], labels[2], labels[3]
	l0 := a.NewLabels(2)
	words, objs := l0, l0+1
	c.ldSlot(x5, A)
	c.ldPtr(x4, A)
	a.MovRR(x2, x5)
	a.MovRR(x3, x4)
	c.ldSlot(x5, B)
	c.ldPtr(x4, B)
	a.Cmp(x2, tag, true)
	a.BCond(a64.HS, words)
	a.Cmp(x5, tag, true)
	a.BCond(a64.HS, miss)
	a.FMovToF(0, x2)
	a.FMovToF(1, x5)
	a.FCmp(0, 1)
	a.BCond(a64.NE, no)
	a.B(yes)
	a.Bind(words)
	a.Cmp(x2, x5, true)
	if loose {
		a.BCond(a64.NE, miss)
	} else {
		a.BCond(a64.NE, no)
	}
	a.Cmp(x3, x4, true)
	a.BCond(a64.EQ, yes)
	c.cmpMem(x2, ctx, c.l.CtxObjBits)
	a.BCond(a64.EQ, objs)
	c.isString(x2, miss)
	c.link(yes)
	a.AdrJump(x0, no)
	a.AdrJump(x1, miss)
	a.B(strEq)
	a.Bind(objs)
	a.B(no)
}

func (c *Compiler) segEqualityStrict(ops []int64, labels []Label) {
	c.segEqualityMode(false, ops, labels)
}

func (c *Compiler) segEqualityLoose(ops []int64, labels []Label) {
	c.segEqualityMode(true, ops, labels)
}

// equalityStamped emits equality's two-register uncached body by its stamp.
func (c *Compiler) equalityStamped(loose bool, A, B uint16, yes, no, miss Label) bool {
	if !slotForm(A) || !slotForm(B) || (c.l.StrS == 0 && c.l.StrLeft == 0) {
		return false
	}
	li := 0
	seg := (*Compiler).segEqualityStrict
	if loose {
		li = 1
		seg = (*Compiler).segEqualityLoose
	}
	strEq := c.strEqRoutine()
	ops := [2]int64{int64(A), int64(B)}
	labels := [4]Label{yes, no, miss, strEq}
	if s := c.stampOf(&equalityStamps[li], seg, len(ops), labels[:]); s != nil {
		c.a.Stamp(s, ops[:], labels[:])
		return true
	}
	return false
}

// segTruth is truth's test of R[A] (number, true, false, undefined, null),
// falling through past yes for truthy values, branching to no for falsy, and
// branching to slow for anything else. Operand A; labels slow and no.
func (c *Compiler) segTruth(ops []int64, labels []Label) {
	a := &c.a
	A := uint16(ops[0])
	slow, no := labels[0], labels[1]
	l0 := a.NewLabels(2)
	isNum, yes := l0, l0+1
	c.ldSlot(x5, A)
	a.Cmp(x5, tag, true)
	a.BCond(a64.LO, isNum)
	c.const64(x4, c.l.TrueWord)
	a.Cmp(x5, x4, true)
	a.BCond(a64.EQ, yes)
	c.const64(x4, c.l.FalseWord)
	a.Cmp(x5, x4, true)
	a.BCond(a64.EQ, no)
	c.const64(x4, c.l.UndefWord)
	a.Cmp(x5, x4, true)
	a.BCond(a64.EQ, no)
	c.const64(x4, c.l.NullWord)
	a.Cmp(x5, x4, true)
	a.BCond(a64.EQ, no)
	a.B(slow)
	a.Bind(isNum)
	a.FMovToF(0, x5)
	c.raw(0x1E602008) // FCMP D0, #0.0
	a.BCond(a64.EQ, no)
	a.BCond(a64.VS, no)
	a.Bind(yes)
}

// truthStamped emits segTruth by its stamp when A fits slotForm.
func (c *Compiler) truthStamped(A uint16, slow, no Label) bool {
	if !slotForm(A) {
		return false
	}
	ops := [1]int64{int64(A)}
	labels := [2]Label{slow, no}
	if s := c.stampOf(&truthStamp, (*Compiler).segTruth, len(ops), labels[:]); s != nil {
		c.a.Stamp(s, ops[:], labels[:])
		return true
	}
	return false
}

// loadConstOffOps0 is segLoadConstSharedOff's base operands: A=0, i=1 (i=0
// omits AddImm in ccElem and uses loadConst0Stamp).
var loadConstOffOps0 = [2]int64{0, 1}

// segLoadConstShared0 is loadConst's non-number Shared load for constant 0.
// Operand A; labels marking and done.
func (c *Compiler) segLoadConstShared0(ops []int64, labels []Label) {
	a := &c.a
	A := uint16(ops[0])
	c.ccElem(x1, c.l.CCConsts, 0)
	a.Load(x5, x1, 0)
	a.Load(x4, x1, 8)
	c.storeNumPtrHot(A, labels[0], labels[1])
}

// segLoadConstSharedOff is loadConst's non-number Shared load for constant i
// with 1 <= i < 256 (16*i < 4096). Operands A and i; labels marking and done.
func (c *Compiler) segLoadConstSharedOff(ops []int64, labels []Label) {
	a := &c.a
	A, i := uint16(ops[0]), uint64(ops[1])
	c.ccElem(x1, c.l.CCConsts, 16*i)
	a.Load(x5, x1, 0)
	a.Load(x4, x1, 8)
	c.storeNumPtrHot(A, labels[0], labels[1])
}

// loadConstSharedStamped emits Shared loadConst's non-number path by its stamp.
func (c *Compiler) loadConstSharedStamped(A uint16, i int) bool {
	if !slotForm(A) || i < 0 || 16*i >= 4096 {
		return false
	}
	a := &c.a
	l0 := a.NewLabels(2)
	marking, done := l0, l0+1
	labels := [2]Label{marking, done}
	if i == 0 {
		ops := [1]int64{int64(A)}
		if s := c.stampOf(&loadConst0Stamp, (*Compiler).segLoadConstShared0, len(ops), labels[:]); s != nil {
			a.Stamp(s, ops[:], labels[:])
		} else {
			c.segLoadConstShared0(ops[:], labels[:])
		}
	} else {
		ops := [2]int64{int64(A), int64(i)}
		if s := c.stampOfAt(&loadConstOffStamp, (*Compiler).segLoadConstSharedOff, loadConstOffOps0[:], labels[:]); s != nil {
			a.Stamp(s, ops[:], labels[:])
		} else {
			c.segLoadConstSharedOff(ops[:], labels[:])
		}
	}
	c.stub(stub{kind: stubImm, at: int32(marking), back: int32(done), to: int32(c.slotStoreRoutine()), imm: uint64(slotOff(A) + 8)})
	return true
}

// typedReadInlineStamped emits typedReadInline(kind, miss) by its zero-operand
// stamp for element type kind, falling back to direct emission if unavailable.
func (c *Compiler) typedReadInlineStamped(kind uint8, miss Label) {
	if DebugX == 0 && !c.noStamps && int(kind) < len(typedReadStamps) {
		slot := &typedReadStamps[kind]
		r := slot.rec.Load()
		if r == nil {
			k := kind
			r = c.recordStamp(slot, func(sc *Compiler, _ []int64, lbs []Label) {
				sc.typedReadInline(k, lbs[0])
			}, nil, 1)
		}
		if r.l == c.l && r.s != nil {
			labels := [1]Label{miss}
			if c.a.Unpooled || c.a.CanStamp(r.s, labels[:]) {
				c.a.Stamp(r.s, nil, labels[:])
				return
			}
		}
	}
	c.typedReadInline(kind, miss)
}

// typedWriteInlineStamped emits typedWriteInline(kind, miss) by its
// zero-operand stamp for element type kind, falling back to direct emission.
func (c *Compiler) typedWriteInlineStamped(kind uint8, miss Label) {
	if DebugX == 0 && !c.noStamps && int(kind) < len(typedWriteStamps) {
		slot := &typedWriteStamps[kind]
		r := slot.rec.Load()
		if r == nil {
			k := kind
			r = c.recordStamp(slot, func(sc *Compiler, _ []int64, lbs []Label) {
				sc.typedWriteInline(k, lbs[0])
			}, nil, 1)
		}
		if r.l == c.l && r.s != nil {
			labels := [1]Label{miss}
			if c.a.Unpooled || c.a.CanStamp(r.s, labels[:]) {
				c.a.Stamp(r.s, nil, labels[:])
				return
			}
		}
	}
	c.typedWriteInline(kind, miss)
}
