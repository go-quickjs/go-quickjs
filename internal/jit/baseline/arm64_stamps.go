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
// where its code has pools (Unpooled), and in a debugging run.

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
// pools, in a debugging run, with NoStamps, where NewStamp refused the
// sequence, and for a compile of another Layout than the one recorded.
// The slots are the process's, shared by every compile: recorded once,
// under the slot's lock, for the Layout of the first compile that asks,
// and read by an atomic load; a compile of another Layout gets no stamp
// (r.l != c.l) and emits the sequence itself.
func (c *Compiler) stampOf(slot *stampSlot, seg func(*Compiler, []int64, []Label), nops, n int) *a64.Stamp {
	if !c.a.Unpooled || DebugX != 0 || c.noStamps {
		return nil
	}
	r := slot.rec.Load()
	if r == nil {
		r = c.recordStamp(slot, seg, make([]int64, nops), n)
	}
	if r.l != c.l {
		return nil
	}
	return r.s
}

// stampOfAt is stampOf with the base operands ops0, for a sequence whose
// operands at zero are of another form than its uses' (ownedCallCntOps0).
// The slot is recorded with the ops0 of its first use, which every use of
// it must give.
func (c *Compiler) stampOfAt(slot *stampSlot, seg func(*Compiler, []int64, []Label), ops0 []int64, n int) *a64.Stamp {
	if !c.a.Unpooled || DebugX != 0 || c.noStamps {
		return nil
	}
	r := slot.rec.Load()
	if r == nil {
		r = c.recordStamp(slot, seg, ops0, n)
	}
	if r.l != c.l {
		return nil
	}
	return r.s
}

// recordStamp records slot's stamp (stampOf).
func (c *Compiler) recordStamp(slot *stampSlot, seg func(*Compiler, []int64, []Label), ops0 []int64, n int) *stampRec {
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if r := slot.rec.Load(); r != nil {
		return r
	}
	sc := &Compiler{l: c.l}
	s, err := a64.NewStamp(&sc.a, ops0, n, func(ops []int64, labels []Label) { seg(sc, ops, labels) })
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

// The stamps' slots, one for each stamped sequence (seg...): getProp's and
// getMethod's for an entry of each kind (own, cell-validated, one and two
// prototypes up), setProp's own entry's, move's, ownedCall's with and
// without a count, layOwnedCont's body, layRoutine2's, layPrimMethod's
// start, layRecvStore's, getIndex's Array read, and the link's and the
// storeAt's stubs (stubImm's link shares stubLinkStamp).
var (
	getPropStamp       stampSlot
	getPropCellStamp   stampSlot
	getPropProto1Stamp stampSlot
	getPropProto2Stamp stampSlot
	getMethodOwnStamp  stampSlot
	getMethodCellStamp stampSlot
	getMethodP1Stamp   stampSlot
	getMethodP2Stamp   stampSlot
	setPropOwnStamp    stampSlot
	moveSlotStamp      stampSlot
	ownedCallCntStamp  stampSlot
	ownedCallPlainSt   stampSlot
	ownedContBodyStamp stampSlot
	routine2Stamp      stampSlot
	primMethodPreStamp stampSlot
	recvStoreStamp     stampSlot
	getIndexArrStamp   stampSlot
	stubLinkStamp      stampSlot
	stubStoreAtStamp   stampSlot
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
	if !slotForm(A) || !slotForm(B) || int64(C)*int64(l.CacheSize) >= 4096 {
		return false
	}
	kind := c.icKind(C)
	var slot *stampSlot
	var seg func(*Compiler, []int64, []Label)
	switch kind {
	case ICOwn:
		slot, seg = &getPropStamp, (*Compiler).segGetPropOwn
	case ICCell:
		slot, seg = &getPropCellStamp, (*Compiler).segGetPropCell
	case ICProto1:
		slot, seg = &getPropProto1Stamp, (*Compiler).segGetPropProto1
	case ICProto2:
		slot, seg = &getPropProto2Stamp, (*Compiler).segGetPropProto2
	default:
		return false
	}
	if l.SharedSize != 0 {
		if _, mega := c.siteKey(C); mega {
			return false
		}
	}
	a := &c.a
	proto, holder, marking, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	ops := [3]int64{int64(A), int64(B), int64(C)}
	labels := [5]Label{miss, proto, holder, marking, done}
	if s := c.stampOf(slot, seg, len(ops), len(labels)); s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segGetPropKind(kind, ops[:], labels[:])
	}
	// readSlot's cold piece and storeNumPtr's stub, in their order.
	c.laterK(coldItem{f: ckRoutine2, l: labs(proto, holder, miss, c.protoRoutine())})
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
	if !slotForm(A) || !slotForm(A+1) || !slotForm(B) || int64(C)*int64(l.CacheSize) >= 4096 {
		return false
	}
	kind := c.icKind(C)
	var slot *stampSlot
	var seg func(*Compiler, []int64, []Label)
	switch kind {
	case ICOwn:
		slot, seg = &getMethodOwnStamp, (*Compiler).segGetMethodOwn
	case ICCell:
		slot, seg = &getMethodCellStamp, (*Compiler).segGetMethodCell
	case ICProto1:
		slot, seg = &getMethodP1Stamp, (*Compiler).segGetMethodProto1
	case ICProto2:
		slot, seg = &getMethodP2Stamp, (*Compiler).segGetMethodProto2
	default:
		return false
	}
	if l.SharedSize != 0 {
		if _, mega := c.siteKey(C); mega {
			return false
		}
	}
	a := &c.a
	recvMark, recv, proto, holder, marking, storeDone := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	ops := [3]int64{int64(A), int64(B), int64(C)}
	labels := [8]Label{prim, recvMark, recv, proto, holder, marking, storeDone, done}
	if s := c.stampOf(slot, seg, len(ops), len(labels)); s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segGetMethodKind(kind, ops[:], labels[:])
	}
	// Preserve exact cold/stub order as getMethod's unstamped path.
	c.laterK(coldItem{f: ckRecvStore, l: labs(recvMark, recv, c.barrierRoutine()), r: [2]uint16{A + 1, B}})
	c.laterK(coldItem{f: ckRoutine2, l: labs(proto, holder, miss, c.protoRoutine())})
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
	if !slotForm(A) || !slotForm(B) || int64(C)*int64(l.CacheSize) >= 4096 {
		return false
	}
	a := &c.a
	marking, done := a.NewLabel(), a.NewLabel()
	ops := [3]int64{int64(A), int64(B), int64(C)}
	labels := [6]Label{miss, other, store, marking, done, after}
	if s := c.stampOf(&setPropOwnStamp, (*Compiler).segSetPropOwn, len(ops), len(labels)); s != nil {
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
	marking, done := a.NewLabel(), a.NewLabel()
	ops := [2]int64{int64(A), int64(B)}
	labels := [2]Label{marking, done}
	if s := c.stampOf(&moveSlotStamp, (*Compiler).segMoveSlot, len(ops), len(labels)); s != nil {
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

// segRoutine2 is layRoutine2's code: labels[0] bound, the routine
// labels[3] gone to, on at labels[1] (lnk) or labels[2] (x0). No
// operands.
func (c *Compiler) segRoutine2(ops []int64, labels []Label) {
	a := &c.a
	a.Bind(labels[0])
	c.link(labels[1])
	a.AdrJump(x0, labels[2])
	c.jmpTo(labels[3])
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

// segStubLink is a stub's way to its routine: lnk set to labels[0] (back)
// and the jump to labels[1] (to). No operands.
func (c *Compiler) segStubLink(ops []int64, labels []Label) {
	c.link(labels[0])
	c.jmpTo(labels[1])
}

// segStubStoreAt is a stubStoreAt stub's code: the pointer word x4 at
// x0+8 left where the slot already holds it, on at back, else stored by
// the barrier's routine to. No operands; labels back and to.
func (c *Compiler) segStubStoreAt(ops []int64, labels []Label) {
	a := &c.a
	back, to := labels[0], labels[1]
	a.AddImm(x0, x0, 8, true)
	a.Load(x6, x0, 0)
	a.Cmp(x4, x6, true)
	a.BCond(a64.EQ, back)
	a.MovRR(x1, x4)
	c.link(back)
	c.jmpTo(to)
}
