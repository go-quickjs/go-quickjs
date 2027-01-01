//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

import (
	"sync"
	"sync/atomic"

	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// A stamped template's code is one of the compiler's own multi-instruction
// sequences recorded once per Layout on first use and copied thereafter, its
// operands added into the displacement and immediate fields they change
// (asm/amd64's Stamp): the same bytes the calls emit, which
// TestAMD64StampsAsEmitted and TestBaselineStampsSame hold them to, without
// encoding them anew. A compile emits the sequence itself where its
// operands are past the stamps' forms, where a jump of the stamp's would
// not be the one the sequence makes (CanStamp), in unsized code, in a
// debugging run, and with NoStamps.

// The operands' ranges the stamps are recorded over (NewStamp's opsLo and
// opsHi), a form each: every operand in a range has the sequence's
// instructions of the same lengths, so one stamp serves it, and each
// range is wide enough for NewStamp to see the whole field its operand
// changes.
const (
	// amd64Slot8 is a register whose 8-byte Value slot, at slotOff(r) off
	// R12, takes a disp8 (15*8 is 120); amd64Slot32 one that takes a
	// disp32, up to the stamps' own bound, far within a disp32's reach. A
	// register past it is emitted directly.
	amd64Slot8Lo  int64 = 0
	amd64Slot8Hi  int64 = 15
	amd64Slot32Lo int64 = 16
	amd64Slot32Hi int64 = 2046

	// amd64MSlot8 and amd64MSlot32 are a method read's A, which stores
	// R[A] and R[A+1]: both registers of one form. A 15, whose A+1 takes
	// a disp32, is of neither (mslotForm).
	amd64MSlot8Lo  int64 = 0
	amd64MSlot8Hi  int64 = 14
	amd64MSlot32Lo int64 = 16
	amd64MSlot32Hi int64 = 2045

	// amd64IC8 is a cache entry's offset off R15 that takes a disp8, and
	// amd64IC32 one that takes a disp32, up to a megabyte of entries; the
	// same ranges bound a context word's offset off RDI that a jump reads
	// (jmpCtxBounds).
	amd64IC8Lo  int64 = 0
	amd64IC8Hi  int64 = 127
	amd64IC32Lo int64 = 128
	amd64IC32Hi int64 = 1 << 20

	// amd64Addr is a 64-bit word MovAddr encodes in ten bytes whatever
	// its value: an address, or a word laid with one. The high bound has
	// a 1 in each byte, so that NewStamp sees all eight bytes as one
	// field; a larger value patches the same field.
	amd64AddrLo int64 = 0
	amd64AddrHi int64 = 0x0101010101010101

	// amd64U32 is an immediate MovImm encodes in its 32-bit form, which it
	// takes for any value below 2^32: a value past the recorded bound and
	// below 2^32 keeps the form and patches the same four bytes.
	amd64U32Lo int64 = 0
	amd64U32Hi int64 = 0x7fffffff

	// amd64UV8 is an upvalue index whose Ref, at FuncCaptures+4*idx, takes a disp8;
	// amd64UV32 one whose Ref takes a disp32.
	amd64UV8Lo  int64 = 0
	amd64UV8Hi  int64 = 19
	amd64UV32Lo int64 = 20
	amd64UV32Hi int64 = 1<<16 - 1
)

// amd64StampSlot is one form's stamp of a sequence, recorded at its first
// use for its amd64Stamps' Layout. done is set, under mu, once the
// recording has run, whether NewStamp made a stamp or refused the
// sequence (s nil: the sequence is emitted directly at every use). A
// compile reads done without the lock, and s only after it saw done set,
// so compiles on several goroutines share the slot safely.
type amd64StampSlot struct {
	_    [0]func()
	mu   sync.Mutex
	done atomic.Bool
	s    *amd64.Stamp
}

// get is sl's stamp of seg over operands in [opsLo, opsHi] with nlabs
// external labels, recorded at its first use (record); nil where NewStamp
// refused it.
func (sl *amd64StampSlot) get(l *Layout, opsLo, opsHi []int64, nlabs int, seg func(*Compiler, []int64, []Label)) *amd64.Stamp {
	if sl.done.Load() {
		return sl.s
	}
	return sl.record(l, opsLo, opsHi, nlabs, seg)
}

// amd64StampRecPool pools reusable compilers for first-time stamp recording so
// sequential recordings reuse one Compiler without heap-allocating per slot
// and concurrent cold starts record different slots without a global mutex.
var amd64StampRecPool = sync.Pool{
	New: func() any {
		sc := new(Compiler)
		sc.a.Reserve(256, 32, 32)
		sc.a.KeepDisp = slotBases
		return sc
	},
}

// record records sl's stamp (get) under its lock, once however many
// compiles ask at a time: the first records on a pooled recording
// compiler with Layout l, which is all a sequence reads of one; the
// others wait for it and take its stamp. It is not inlined, so that
// get's check of done is.
//
//go:noinline
func (sl *amd64StampSlot) record(l *Layout, opsLo, opsHi []int64, nlabs int, seg func(*Compiler, []int64, []Label)) *amd64.Stamp {
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.done.Load() {
		return sl.s
	}
	sc := amd64StampRecPool.Get().(*Compiler)
	sc.recorder(l)
	s, err := amd64.NewStamp(&sc.a, opsLo, opsHi, nlabs, func(ops []int64, labels []Label) { seg(sc, ops, labels) })
	sc.l = nil
	amd64StampRecPool.Put(sc)
	if err == nil {
		sl.s = s
	}
	sl.done.Store(true)
	return sl.s
}

// amd64Stamps are a Layout's stamps, a slot for each sequence and form,
// indexed by the forms of its operands (slotForm, mslotForm, icForm, the
// upvalue's 0 or 1, jmpForm's mode) and for getProp and getMethod by the
// entry's kind (icKindIdx). The compiles of l's code share them.
type amd64Stamps struct {
	l *Layout

	moveSlot    [2][2]amd64StampSlot       // [aForm][bForm]
	getProp     [4][2][2][2]amd64StampSlot // [kind][aForm][bForm][cForm]
	getMethod   [4][2][2][2]amd64StampSlot // [kind][aForm][bForm][cForm]
	setPropOwn  [2][2][2]amd64StampSlot    // [aForm][bForm][cForm]
	getUpval    [2][2]amd64StampSlot       // [aForm][uvForm]
	getGlobal   [2][2]amd64StampSlot       // [aForm][cForm] (non-shared)
	getIndexArr amd64StampSlot
	setIndexArr amd64StampSlot

	ownedCallPlain       amd64StampSlot
	ownedCallCount       amd64StampSlot
	ownedCallCountShared [2]amd64StampSlot // [offForm]
	ownedCont            [2]amd64StampSlot // [bForm]

	primMethod [2][4]amd64StampSlot // [bNonZero][jmpMode]
	megaRead   [4][4]amd64StampSlot // [protoMode][megaMode]

	getGlobalShared    [3][2][3]amd64StampSlot    // [mode][aForm][ecForm] (shared)
	setGlobalShared    [3][2][3]amd64StampSlot    // [mode][aForm][ecForm] (shared)
	equality           [2][2][2][4]amd64StampSlot // [loose][aForm][bForm][jmpMode]
	truth              [2]amd64StampSlot          // [aForm]
	loadConstShared0   [2]amd64StampSlot          // [aForm] (const 0)
	loadConstSharedOff [2][2]amd64StampSlot       // [aForm][offForm] (const > 0)
	typedRead          [16]amd64StampSlot         // [elemKind]
	typedWrite         [16]amd64StampSlot         // [elemKind]
}

// amd64StampsCache holds, for the process, each Layout's stamps, made at
// the first sized compile with it (getAMD64Stamps) and never evicted: a
// process compiles with few Layouts -- vm's, filled at its init and not
// changed after, and a test's own -- and a Layout's fields do not change
// while it is used, so the stamps recorded from one stay its code's, and
// are keyed by its pointer. amd64StampsMu guards
// the map; amd64StampsLast is the last Layout's stamps, which a compile
// of the same Layout takes by one atomic load, without the lock.
var (
	amd64StampsLast  atomic.Pointer[amd64Stamps]
	amd64StampsMu    sync.Mutex
	amd64StampsCache = map[*Layout]*amd64Stamps{}
)

// getAMD64Stamps is l's stamps (amd64StampsCache), made where l has none
// yet. Compiles on several goroutines may ask at once.
func getAMD64Stamps(l *Layout) *amd64Stamps {
	if p := amd64StampsLast.Load(); p != nil && p.l == l {
		return p
	}
	amd64StampsMu.Lock()
	defer amd64StampsMu.Unlock()
	if p := amd64StampsCache[l]; p != nil {
		amd64StampsLast.Store(p)
		return p
	}
	p := &amd64Stamps{l: l}
	amd64StampsCache[l] = p
	amd64StampsLast.Store(p)
	return p
}

// slotBounds is the range of registers of slotForm's form.
func slotBounds(form int) (int64, int64) {
	if form == 0 {
		return amd64Slot8Lo, amd64Slot8Hi
	}
	return amd64Slot32Lo, amd64Slot32Hi
}

// mslotBounds is the range of method reads' A of mslotForm's form.
func mslotBounds(form int) (int64, int64) {
	if form == 0 {
		return amd64MSlot8Lo, amd64MSlot8Hi
	}
	return amd64MSlot32Lo, amd64MSlot32Hi
}

// icBounds is the range of cache entries' offsets of icForm's form.
func icBounds(form int) (int64, int64) {
	if form == 0 {
		return amd64IC8Lo, amd64IC8Hi
	}
	return amd64IC32Lo, amd64IC32Hi
}

// jmpCtxBounds is the range of context words' offsets of jmpForm's mode
// 2 (a disp8) or 3 (a disp32), the jump's operand.
func jmpCtxBounds(mode int) (int64, int64) {
	if mode == 2 {
		return amd64IC8Lo, amd64IC8Hi
	}
	return amd64IC32Lo, amd64IC32Hi
}

// slotForm returns 0 for disp8 slots (r <= 15), 1 for disp32 slots (16 <= r <= 2046),
// or -1 past the stamps' bounds.
func slotForm(r uint16) int {
	if r <= 15 {
		return 0
	}
	if r <= 2046 {
		return 1
	}
	return -1
}

// mslotForm returns 0 when both r and r+1 fit in disp8 (r <= 14), 1 when both
// are disp32 (16 <= r <= 2045), or -1 otherwise (r == 15 or past bounds).
func mslotForm(r uint16) int {
	if r <= 14 {
		return 0
	}
	if r >= 16 && r <= 2045 {
		return 1
	}
	return -1
}

// icForm returns 0 for a cache entry's offset off R15 that takes a disp8
// (off <= 127), 1 for one that takes a disp32 up to amd64IC32Hi, or -1
// past the stamps' bounds.
func icForm(off int64) int {
	if off < 0 || off > amd64IC32Hi {
		return -1
	}
	if off <= 127 {
		return 0
	}
	return 1
}

// jmpForm is the form of jmpTo's jump to to, as segJmpForm emits it: mode
// 0, a jump to the compile's label lab (to itself, not a routine's); 1, a
// routine's, through the compile's word of its address, lab (rword),
// where the context holds no routines' words; 2 and 3, a routine's,
// through the context's word at off from RDI, a disp8's and a disp32's.
// Mode -1 is a context word past the stamps' bounds (jmpCtxBounds), which
// no stamp serves: the caller emits its sequence itself.
func (c *Compiler) jmpForm(to Label) (mode int, lab Label, off int64) {
	if id := c.routineOf(to); id >= 0 {
		if o, ok := c.ctxRoutine(int(id)); ok {
			if o >= 0 && o <= 127 {
				return 2, -1, int64(o)
			}
			if o >= 128 && int64(o) <= amd64IC32Hi {
				return 3, -1, int64(o)
			}
			// A context word past the stamps' bounds: jmpTo's
			// JmpMem, which no stamp has.
			return -1, -1, 0
		}
		return 1, c.rword[id], 0
	}
	return 0, to, 0
}

// segJmpForm is a stamp's jump of jmpForm's mode, to lab or through the
// context's word at off: the bytes jmpTo emits for it.
func (c *Compiler) segJmpForm(mode int, lab Label, off int32) {
	switch mode {
	case 0:
		c.a.Jmp(lab)
	case 1:
		c.a.JmpLabelMem(lab)
	default:
		c.a.JmpMem(RDI, off)
	}
}

// segMoveSlot is move's copy of R[B], a register not held, to R[A] in
// the frame, as move emits it: operands A and B.
func (c *Compiler) segMoveSlot(ops []int64, _ []Label) {
	a := &c.a
	A, B := uint16(ops[0]), uint16(ops[1])
	a.Load(R9, R12, slotOff(B))
	a.Store(R12, slotOff(A), R9)
}

// moveSlotStamped emits move's copy of R[B] to R[A] by its stamp, and
// reports whether it did: not where the compile has no stamps, a register
// is past the slots' forms, or NewStamp refused the sequence. The
// operands' bounds are made only at the form's first use, done read
// before them.
func (c *Compiler) moveSlotStamped(A, B uint16) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	af, bf := slotForm(A), slotForm(B)
	if af < 0 || bf < 0 {
		return false
	}
	sl := &st.moveSlot[af][bf]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		blo, bhi := slotBounds(bf)
		s = sl.record(c.l, []int64{alo, blo}, []int64{ahi, bhi}, 0, (*Compiler).segMoveSlot)
	}
	if s == nil {
		return false
	}
	ops := [2]int64{int64(A), int64(B)}
	c.a.Stamp(s, ops[:], nil)
	return true
}

// segReadSlotKind is readSlot's code for an entry of kind ICOwn, ICCell,
// ICProto1 or ICProto2, byte for byte: the entry at RCX checked against
// the object at RSI, to proto where a check fails, then holder bound and
// the slot's address put in R8. It leaves the cold piece and the routine
// readSlot asks for to its caller.
func (c *Compiler) segReadSlotKind(kind int, proto, holder Label) {
	a := &c.a
	l := c.l
	if kind == ICOwn {
		a.Load(R8, RCX, l.CacheOwnShape)
		c.shapeMatch(RSI, R8, R9, proto)
	} else {
		a.Load(R8, RCX, l.CacheShape)
		c.shapeMatch(RSI, R8, R9, proto)
		a.TestMem8(RCX, l.CacheGetter, 0xFF)
		a.Jcc(CondNE, proto)
		switch kind {
		case ICCell:
			a.Load(R8, RCX, l.CacheCell)
			a.Op(Test, R8, R8, true)
			a.Jcc(CondE, proto)
			a.TestMem8(R8, l.CellValid, 0xFF)
			a.Jcc(CondE, proto)
			a.LoadU32(R8, RCX, l.CacheP2)
			a.Op(Test, R8, R8, false)
			a.Jcc(CondE, proto)
			a.OpImm(Cmp, R8, -1, false)
			a.Jcc(CondE, proto)
			c.refToPtr(RSI, R8, R9)
		case ICProto1, ICProto2:
			a.CmpMemImm8(RCX, l.CacheCell, 0)
			a.Jcc(CondNE, proto)
			a.LoadU32(R8, RCX, l.CacheP1)
			a.Op(Test, R8, R8, false)
			a.Jcc(CondE, proto)
			c.refToPtr(R8, R8, R9)
			a.Load(R9, RCX, l.CacheS1)
			c.shapeMatch(R8, R9, RDX, proto)
			a.LoadU32(R9, RCX, l.CacheP2)
			if kind == ICProto1 {
				a.Op(Test, R9, R9, false)
				a.Jcc(CondNE, proto)
				a.MovRR(RSI, R8)
			} else {
				a.Op(Test, R9, R9, false)
				a.Jcc(CondE, proto)
				a.OpImm(Cmp, R9, -1, false)
				a.Jcc(CondE, proto)
				c.refToPtr(R9, R9, RDX)
				a.Load(R8, RCX, l.CacheS2)
				c.shapeMatch(R9, R8, RDX, proto)
				a.MovRR(RSI, R9)
			}
		}
	}
	a.Bind(holder)
	a.LoadS32(R8, RCX, l.CacheIdx)
	c.propSlotAddr(R8, RSI, R8, R9)
}

// segGetPropKind is getProp's code for an entry of kind, as getProp emits
// it with its object check, icEntry, readSlot and the value's store:
// operands A, B and the entry's offset, labels miss, proto and holder.
func (c *Compiler) segGetPropKind(kind int, ops []int64, labels []Label) {
	a := &c.a
	A, B, off := uint16(ops[0]), uint16(ops[1]), int32(ops[2])
	miss, proto, holder := labels[0], labels[1], labels[2]
	c.object(B, miss)
	a.Lea(RCX, R15, off)
	c.segReadSlotKind(kind, proto, holder)
	a.Load(R9, R8, 0)
	a.Store(R12, slotOff(A), R9)
}

// icKindIdx is the index of the getProp and getMethod stamps of an entry
// of kind, or -1 for a kind they have none of (ICDict).
func icKindIdx(kind int) int {
	switch kind {
	case ICOwn:
		return 0
	case ICCell:
		return 1
	case ICProto1:
		return 2
	case ICProto2:
		return 3
	}
	return -1
}

// getPropStamped emits getProp's code by its stamp for site C's kind of
// entry, then readSlot's cold piece, and reports whether it did: not for
// a dictionary entry, a megamorphic site (its shared cache's way is
// readSlot's), operands past the forms, or a sequence NewStamp refused.
func (c *Compiler) getPropStamped(A, B uint16, C int, miss Label) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	kind, mega := c.icInfo(C)
	ki := icKindIdx(kind)
	if ki < 0 {
		return false
	}
	l := c.l
	if l.SharedSize != 0 && mega {
		return false
	}
	off := int64(C) * int64(l.CacheSize)
	af, bf, cf := slotForm(A), slotForm(B), icForm(off)
	if af < 0 || bf < 0 || cf < 0 {
		return false
	}
	sl := &st.getProp[ki][af][bf][cf]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		blo, bhi := slotBounds(bf)
		clo, chi := icBounds(cf)
		s = sl.record(l, []int64{alo, blo, clo}, []int64{ahi, bhi, chi}, 3,
			func(c *Compiler, ops []int64, labels []Label) { c.segGetPropKind(kind, ops, labels) })
	}
	if s == nil {
		return false
	}
	a := &c.a
	l0 := a.NewLabels(2)
	proto, holder := l0, l0+1
	ops := [3]int64{int64(A), int64(B), off}
	labels := [3]Label{miss, proto, holder}
	a.Stamp(s, ops[:], labels[:])
	c.laterK(coldItem{f: ckRoutine2, l: [5]int32{int32(proto), int32(holder), int32(miss), int32(c.protoRoutine())}})
	c.cache.drop(A)
	return true
}

// segGetMethodKind is getMethod's code for an object's method from an
// entry of kind, as getMethod emits it past primMethod: the object check
// to prim, the receiver's store to R[A+1], icEntry, readSlot and the
// method's store to R[A], done bound last. Operands A, B and the entry's
// offset; labels prim, proto, holder and done.
func (c *Compiler) segGetMethodKind(kind int, ops []int64, labels []Label) {
	a := &c.a
	A, B, off := uint16(ops[0]), uint16(ops[1]), int32(ops[2])
	prim, proto, holder, done := labels[0], labels[1], labels[2], labels[3]
	a.Load(R9, R12, slotOff(B))
	c.objectFromVal(RSI, R9, R8, prim)
	a.Store(R12, slotOff(A+1), R9)
	a.Lea(RCX, R15, off)
	c.segReadSlotKind(kind, proto, holder)
	a.Load(R9, R8, 0)
	a.Store(R12, slotOff(A), R9)
	a.Bind(done)
}

// getMethodStamped emits getMethod's code by its stamp for site C's kind
// of entry, then readSlot's cold piece, and reports whether it did: not
// for a dictionary entry, a megamorphic site, operands past the forms
// (mslotForm for A), or a sequence NewStamp refused.
func (c *Compiler) getMethodStamped(A, B uint16, C int, prim, done, miss Label) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	kind, mega := c.icInfo(C)
	ki := icKindIdx(kind)
	if ki < 0 {
		return false
	}
	l := c.l
	if l.SharedSize != 0 && mega {
		return false
	}
	off := int64(C) * int64(l.CacheSize)
	af, bf, cf := mslotForm(A), slotForm(B), icForm(off)
	if af < 0 || bf < 0 || cf < 0 {
		return false
	}
	sl := &st.getMethod[ki][af][bf][cf]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := mslotBounds(af)
		blo, bhi := slotBounds(bf)
		clo, chi := icBounds(cf)
		s = sl.record(l, []int64{alo, blo, clo}, []int64{ahi, bhi, chi}, 4,
			func(c *Compiler, ops []int64, labels []Label) { c.segGetMethodKind(kind, ops, labels) })
	}
	if s == nil {
		return false
	}
	a := &c.a
	l0 := a.NewLabels(2)
	proto, holder := l0, l0+1
	ops := [3]int64{int64(A), int64(B), off}
	labels := [4]Label{prim, proto, holder, done}
	a.Stamp(s, ops[:], labels[:])
	c.laterK(coldItem{f: ckRoutine2, l: [5]int32{int32(proto), int32(holder), int32(miss), int32(c.protoRoutine())}})
	c.cache.drop(A)
	c.cache.drop(A + 1)
	return true
}

// segSetPropOwn is setProp's code for a site whose entry is not the one
// for dictionary objects and whose value is not held, as setProp emits
// it: the object check, icEntry, the own shape's check to other, store
// bound, R[B] stored at the slot (to mark when a heap reference), done
// and after bound. Operands A, B and the entry's offset; labels miss,
// other, store, mark, done and after.
func (c *Compiler) segSetPropOwn(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	A, B, off := uint16(ops[0]), uint16(ops[1]), int32(ops[2])
	miss, other, store, mark, done, after := labels[0], labels[1], labels[2], labels[3], labels[4], labels[5]
	c.object(A, miss)
	a.Lea(RCX, R15, off)
	a.Load(R8, RCX, l.CacheOwnShape)
	c.shapeMatch(RSI, R8, RDX, other)
	a.LoadS32(RAX, RCX, l.CacheIdx)
	c.propSlotAddr(RAX, RSI, RAX, R8)
	a.Bind(store)
	a.Load(R9, R12, slotOff(B))
	a.Store(RAX, 0, R9)
	a.MovRR(R8, R9)
	a.ShiftImm(Shr, R8, 48, true)
	a.OpImm(Cmp, R8, int32(l.HeapRefPrefix), false)
	a.Jcc(CondE, mark)
	a.Bind(done)
	a.Bind(after)
}

// setPropOwnStamped emits segSetPropOwn by its stamp, and reports whether
// it did, with the store's mark and done labels for storeAt's stub,
// which the caller adds after other's cold piece, in setProp's order: not
// where the compile has no stamps, operands are past the forms, or
// NewStamp refused the sequence.
func (c *Compiler) setPropOwnStamped(A, B uint16, C int, miss, other, store, after Label) (mark, done Label, ok bool) {
	st := c.arch.st
	if st == nil {
		return -1, -1, false
	}
	off := int64(C) * int64(c.l.CacheSize)
	af, bf, cf := slotForm(A), slotForm(B), icForm(off)
	if af < 0 || bf < 0 || cf < 0 {
		return -1, -1, false
	}
	sl := &st.setPropOwn[af][bf][cf]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		blo, bhi := slotBounds(bf)
		clo, chi := icBounds(cf)
		s = sl.record(c.l, []int64{alo, blo, clo}, []int64{ahi, bhi, chi}, 6, (*Compiler).segSetPropOwn)
	}
	if s == nil {
		return -1, -1, false
	}
	a := &c.a
	mark, done = a.NewLabel(), a.NewLabel()
	ops := [3]int64{int64(A), int64(B), off}
	labels := [6]Label{miss, other, store, mark, done, after}
	a.Stamp(s, ops[:], labels[:])
	return mark, done, true
}

// segGetUpval is getUpval's code for an upvalue within amd64UV32Hi, as getUpval
// emits it: upvalAddr and the Value's copy to R[A]. Operands A and the
// upvalue's index; label miss.
func (c *Compiler) segGetUpval(ops []int64, labels []Label) {
	a := &c.a
	A, idx := uint16(ops[0]), uint32(ops[1])
	miss := labels[0]
	c.upvalAddr(idx, miss)
	a.Load(R9, RSI, 0)
	a.Store(R12, slotOff(A), R9)
}

// getUpvalStamped emits getUpval's code by its stamp, and reports whether
// it did: not where the compile has no stamps, for an upvalue past
// amd64UV32Hi, for A past the slots' forms, or where NewStamp refused the sequence.
func (c *Compiler) getUpvalStamped(A uint16, idx uint32, miss Label) bool {
	st := c.arch.st
	if st == nil || int64(idx) > amd64UV32Hi {
		return false
	}
	af := slotForm(A)
	if af < 0 {
		return false
	}
	uvf := 0
	if int64(idx) > amd64UV8Hi {
		uvf = 1
	}
	sl := &st.getUpval[af][uvf]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		ulo, uhi := amd64UV8Lo, amd64UV8Hi
		if uvf == 1 {
			ulo, uhi = amd64UV32Lo, amd64UV32Hi
		}
		s = sl.record(c.l, []int64{alo, ulo}, []int64{ahi, uhi}, 1, (*Compiler).segGetUpval)
	}
	if s == nil {
		return false
	}
	ops := [2]int64{int64(A), int64(idx)}
	labels := [1]Label{miss}
	c.a.Stamp(s, ops[:], labels[:])
	c.cache.drop(A)
	return true
}

// segGetGlobal is getGlobal's code in a template's own code (not
// Shared), as getGlobal emits it with globalSlot: the site's epoch at its
// address checked against the global one, the slot of the entry's holder
// bounds-checked, and its Value stored to R[A]. Operands A, the epoch's
// address and the entry's offset; label miss.
func (c *Compiler) segGetGlobal(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	A, epochAddr, off := uint16(ops[0]), uint64(ops[1]), int32(ops[2])
	miss := labels[0]
	a.Load(RSI, RDI, l.CtxEpoch)
	a.Load(RSI, RSI, 0)
	a.OpImm(Add, RSI, 1, true)
	a.MovAddr(RCX, epochAddr)
	a.CmpMem(RSI, RCX, 0, true)
	a.Jcc(CondNE, miss)
	a.Lea(RCX, R15, off)
	a.LoadU32(RSI, RCX, l.CacheP1)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, miss)
	c.refToPtr(RSI, RSI, R8)
	a.LoadS32(RCX, RCX, l.CacheIdx)
	c.loadValn(R8, RSI, R9)
	a.Op(Cmp, RCX, R8, true)
	a.Jcc(CondAE, miss)
	c.propSlotAddr(RCX, RSI, RCX, R8)
	a.Load(R9, RCX, 0)
	a.Store(R12, slotOff(A), R9)
}

// getGlobalStamped emits getGlobal's code by its stamp, and reports
// whether it did: not in Shared code, whose epochs are the running
// template's (globalSlot), where the compile has no stamps, operands are
// past the forms, or NewStamp refused the sequence.
func (c *Compiler) getGlobalStamped(A uint16, C int, miss Label) bool {
	st := c.arch.st
	if st == nil || c.t.Shared {
		return false
	}
	off := int64(C) * int64(c.l.CacheSize)
	af, cf := slotForm(A), icForm(off)
	if af < 0 || cf < 0 {
		return false
	}
	sl := &st.getGlobal[af][cf]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		clo, chi := icBounds(cf)
		s = sl.record(c.l, []int64{alo, amd64AddrLo, clo}, []int64{ahi, amd64AddrHi, chi}, 1, (*Compiler).segGetGlobal)
	}
	if s == nil {
		return false
	}
	ops := [3]int64{int64(A), int64(uint64(c.t.EpochsAddr) + 8*uint64(C)), off}
	labels := [1]Label{miss}
	c.a.Stamp(s, ops[:], labels[:])
	c.cache.drop(A)
	return true
}

// segGetGlobalSharedMode is getGlobal's code in Shared code for one of the
// three epoch-check modes: 0 (held in CtxFV/CtxEpochNext), 1 (hold via
// epochsFind), or 2 (direct check without holding). Operands A, 8*C and
// C*CacheSize; label miss.
func (c *Compiler) segGetGlobalSharedMode(mode int, ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	A, eOff, cOff := uint16(ops[0]), int32(ops[1]), int32(ops[2])
	miss := labels[0]
	switch mode {
	case 0:
		a.Load(RCX, RDI, l.CtxFV)
		a.Load(RSI, RDI, l.CtxEpochNext)
	case 1:
		c.epochsFind()
	default:
		a.Load(RSI, RDI, l.CtxEpoch)
		a.Load(RSI, RSI, 0)
		a.OpImm(Add, RSI, 1, true)
		a.Load(RCX, RDI, l.CtxCC)
		a.Load(RCX, RCX, l.CCEpochs)
	}
	a.CmpMem(RSI, RCX, eOff, true)
	a.Jcc(CondNE, miss)
	a.Lea(RCX, R15, cOff)
	a.LoadU32(RSI, RCX, l.CacheP1)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, miss)
	c.refToPtr(RSI, RSI, R8)
	a.LoadS32(RCX, RCX, l.CacheIdx)
	c.loadValn(R8, RSI, R9)
	a.Op(Cmp, RCX, R8, true)
	a.Jcc(CondAE, miss)
	c.propSlotAddr(RCX, RSI, RCX, R8)
	a.Load(R9, RCX, 0)
	a.Store(R12, slotOff(A), R9)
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
// with the same epoch-hold cache update as globalSlot.
func (c *Compiler) getGlobalSharedStamped(pc int, A uint16, C int, miss Label) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	eOff := int64(8 * C)
	cOff := int64(C) * int64(c.l.CacheSize)
	af, ef, cf := slotForm(A), icForm(eOff), icForm(cOff)
	if af < 0 || ef < 0 || cf < 0 {
		return false
	}
	ecf := ef + cf // 0: both disp8, 1: eOff disp8 & cOff disp32, 2: both disp32
	if ef == 1 && cf == 0 {
		return false
	}
	mode := 2
	last := pc
	if c.cache.ep {
		mode = 0
	} else if last = c.lastGlobalInBlock(pc); last > pc {
		mode = 1
	}
	sl := &st.getGlobalShared[mode][af][ecf]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		elo, ehi := icBounds(ef)
		clo, chi := icBounds(cf)
		seg := (*Compiler).segGetGlobalSharedDirect
		if mode == 0 {
			seg = (*Compiler).segGetGlobalSharedHeld
		} else if mode == 1 {
			seg = (*Compiler).segGetGlobalSharedHold
		}
		s = sl.record(c.l, []int64{alo, elo, clo}, []int64{ahi, ehi, chi}, 1, seg)
	}
	if s == nil {
		return false
	}
	ops := [3]int64{int64(A), eOff, cOff}
	labels := [1]Label{miss}
	c.a.Stamp(s, ops[:], labels[:])
	if mode == 0 {
		if !c.cache.epLoop && int32(pc) >= c.cache.epLast {
			c.cache.ep = false
		}
	} else if mode == 1 {
		c.cache.ep = true
		c.cache.epLast = int32(last)
	}
	c.cache.drop(A)
	return true
}

// segSetGlobalSharedMode is setGlobal's code in Shared mode for an uncached
// register A and one of the three epoch-check modes. Operands A, eOff (8*C),
// cOff (C*CacheSize); labels miss, mark and done.
func (c *Compiler) segSetGlobalSharedMode(mode int, ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	A, eOff, cOff := uint16(ops[0]), int32(ops[1]), int32(ops[2])
	miss, mark, done := labels[0], labels[1], labels[2]
	switch mode {
	case 0:
		a.Load(RCX, RDI, l.CtxFV)
		a.Load(RSI, RDI, l.CtxEpochNext)
	case 1:
		c.epochsFind()
	default:
		a.Load(RSI, RDI, l.CtxEpoch)
		a.Load(RSI, RSI, 0)
		a.OpImm(Add, RSI, 1, true)
		a.Load(RCX, RDI, l.CtxCC)
		a.Load(RCX, RCX, l.CCEpochs)
	}
	a.CmpMem(RSI, RCX, eOff, true)
	a.Jcc(CondNE, miss)
	a.Lea(RCX, R15, cOff)
	a.LoadU32(RSI, RCX, l.CacheP1)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, miss)
	c.refToPtr(RSI, RSI, R8)
	a.LoadS32(RCX, RCX, l.CacheIdx)
	c.loadValn(R8, RSI, R9)
	a.Op(Cmp, RCX, R8, true)
	a.Jcc(CondAE, miss)
	c.propSlotAddr(RCX, RSI, RCX, R8)
	a.Load(R9, R12, slotOff(A))
	a.MovRR(RAX, RCX)
	a.Store(RAX, 0, R9)
	a.MovRR(R8, R9)
	a.ShiftImm(Shr, R8, 48, true)
	a.OpImm(Cmp, R8, int32(l.HeapRefPrefix), false)
	a.Jcc(CondE, mark)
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
// when A is not held in the register cache.
func (c *Compiler) setGlobalSharedStamped(pc int, A uint16, C int, miss Label) bool {
	st := c.arch.st
	if st == nil || c.cache.find(A) >= 0 {
		return false
	}
	eOff := int64(8 * C)
	cOff := int64(C) * int64(c.l.CacheSize)
	af, ef, cf := slotForm(A), icForm(eOff), icForm(cOff)
	if af < 0 || ef < 0 || cf < 0 {
		return false
	}
	ecf := ef + cf
	if ef == 1 && cf == 0 {
		return false
	}
	mode := 2
	last := pc
	if c.cache.ep {
		mode = 0
	} else if last = c.lastGlobalInBlock(pc); last > pc {
		mode = 1
	}
	sl := &st.setGlobalShared[mode][af][ecf]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		elo, ehi := icBounds(ef)
		clo, chi := icBounds(cf)
		seg := (*Compiler).segSetGlobalSharedDirect
		if mode == 0 {
			seg = (*Compiler).segSetGlobalSharedHeld
		} else if mode == 1 {
			seg = (*Compiler).segSetGlobalSharedHold
		}
		s = sl.record(c.l, []int64{alo, elo, clo}, []int64{ahi, ehi, chi}, 3, seg)
	}
	if s == nil {
		return false
	}
	a := &c.a
	l0 := a.NewLabels(2)
	mark, done := l0, l0+1
	ops := [3]int64{int64(A), eOff, cOff}
	labels := [3]Label{miss, mark, done}
	a.Stamp(s, ops[:], labels[:])
	if mode == 0 {
		if !c.cache.epLoop && int32(pc) >= c.cache.epLast {
			c.cache.ep = false
		}
	} else if mode == 1 {
		c.cache.ep = true
		c.cache.epLast = int32(last)
	}
	c.stub(stub{kind: stubLink, at: int32(mark), back: int32(done), to: int32(c.propBarrierRoutine())})
	return true
}

// segEquality is equality's two-register uncached body with string compare,
// its jump to strEqRoutine of jmpForm's mode. Operands A, B and (in modes
// 2 and 3) the context word's offset; labels yes, no, miss, and strEq's
// jmpForm label.
func (c *Compiler) segEquality(loose bool, mode int, ops []int64, labels []Label) {
	a := &c.a
	A, B := uint16(ops[0]), uint16(ops[1])
	yes, no, miss, strLab := labels[0], labels[1], labels[2], labels[3]
	l0 := a.NewLabels(2)
	words, strs := l0, l0+1
	a.Load(R9, R12, slotOff(A))
	a.MovRR(RDX, R9)
	a.Load(R9, R12, slotOff(B))
	a.Op(Cmp, RDX, R10, true)
	c.jccNear(CondAE, words)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, miss)
	a.MovQToX(0, RDX)
	a.MovQToX(1, R9)
	a.SSEOp(UcomiSD, 0, 1)
	c.jccNear(CondP, no)
	c.jccNear(CondNE, no)
	c.jmpNear(yes)
	a.Bind(words)
	a.Op(Cmp, RDX, R9, true)
	c.jccNear(CondE, yes)
	a.MovRR(RCX, RDX)
	a.ShiftImm(Shr, RCX, 32, true)
	a.MovRR(R8, R9)
	a.ShiftImm(Shr, R8, 32, true)
	a.Op(Cmp, RCX, R8, false)
	if loose {
		a.Jcc(CondNE, miss)
	} else {
		c.jccNear(CondNE, no)
	}
	a.OpImm(Cmp, RCX, int32(c.l.TagStrHi), false)
	c.jccNear(CondE, strs)
	a.OpImm(Cmp, RCX, int32(c.l.TagHeapBigHi), false)
	a.Jcc(CondE, miss)
	c.jmpNear(no)
	a.Bind(strs)
	a.MovRR32(RSI, RDX)
	a.MovRR32(R8, R9)
	a.Load(RCX, RDI, c.l.CtxCageBase)
	a.LeaIdx(RSI, RCX, RSI, 8, 0)
	a.LeaIdx(R8, RCX, R8, 8, 0)
	a.LeaLabel(R14, yes)
	a.LeaLabel(RAX, no)
	a.LeaLabel(RCX, miss)
	var off int32
	if mode >= 2 {
		off = int32(ops[2])
	}
	c.segJmpForm(mode, strLab, off)
}

// equalityStamped emits equality's two-register uncached body by its stamp.
func (c *Compiler) equalityStamped(loose bool, A, B uint16, yes, no, miss Label) bool {
	st := c.arch.st
	if st == nil || c.l.StrS == 0 {
		return false
	}
	af, bf := slotForm(A), slotForm(B)
	if af < 0 || bf < 0 {
		return false
	}
	mode, jlab, joff := c.jmpForm(c.strEqRoutine())
	if mode < 0 {
		return false
	}
	li := 0
	if loose {
		li = 1
	}
	sl := &st.equality[li][af][bf][mode]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		blo, bhi := slotBounds(bf)
		rLo, rHi := []int64{alo, blo}, []int64{ahi, bhi}
		if mode >= 2 {
			jlo, jhi := jmpCtxBounds(mode)
			rLo, rHi = append(rLo, jlo), append(rHi, jhi)
		}
		lo, m := loose, mode
		s = sl.record(c.l, rLo, rHi, 4,
			func(c *Compiler, ops []int64, labels []Label) { c.segEquality(lo, m, ops, labels) })
	}
	if s == nil {
		return false
	}
	labels := [4]Label{yes, no, miss, jlab}
	if !c.a.CanStamp(s, labels[:]) {
		return false
	}
	if mode >= 2 {
		ops := [3]int64{int64(A), int64(B), joff}
		c.a.Stamp(s, ops[:], labels[:])
	} else {
		ops := [2]int64{int64(A), int64(B)}
		c.a.Stamp(s, ops[:], labels[:])
	}
	return true
}

// segGetIndexArr is getIndex's read of an Array's element, as getIndex
// emits it: the object at RSI not an Array to other; one whose flags are
// not FlagExt without FlagMapped, an index in RCX past the array's
// length, or a hole, to miss; the element's Value left in R9. No
// operands; labels other and miss.
func (c *Compiler) segGetIndexArr(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	other, miss := labels[0], labels[1]
	a.LoadU8(RDX, RSI, l.ObjClass)
	a.OpImm(Cmp, RDX, int32(l.ClassArray), false)
	a.Jcc(CondNE, other)
	a.LoadU16(RDX, RSI, l.ObjFlags)
	a.OpImm(And, RDX, int32(l.FlagMapped|l.FlagExt), false)
	a.OpImm(Cmp, RDX, int32(l.FlagExt), false)
	a.Jcc(CondNE, miss)
	a.LoadU32(RDX, RSI, l.ArrLen)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondAE, miss)
	a.LoadU32(RDX, RSI, l.ArrElems)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, miss)
	a.Op(Add, RDX, RCX, true)
	a.Load(R9, RDI, l.CtxCageBase)
	a.LoadIdx(R9, R9, RDX, 8, 0)
	a.MovImm(RDX, l.HoleWord)
	a.Op(Cmp, R9, RDX, true)
	a.Jcc(CondE, miss)
}

// getIndexArrStamped emits segGetIndexArr by its stamp, and reports
// whether it did: not where the compile has no stamps or NewStamp refused
// the sequence.
func (c *Compiler) getIndexArrStamped(other, miss Label) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	s := st.getIndexArr.get(c.l, nil, nil, 2, (*Compiler).segGetIndexArr)
	if s == nil {
		return false
	}
	labels := [2]Label{other, miss}
	c.a.Stamp(s, nil, labels[:])
	return true
}

// segSetIndexArr is setIndex's check and address calculation for an Array's
// dense element: flags check to other, bounds check to past, slot address in
// RCX, hole check to hole. No operands; labels other, past and hole.
func (c *Compiler) segSetIndexArr(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	other, past, hole := labels[0], labels[1], labels[2]
	a.LoadU16(RDX, RSI, l.ObjFlags)
	a.OpImm(And, RDX, int32(l.FlagMapped|l.FlagShared|l.FlagExt), false)
	a.OpImm(Cmp, RDX, int32(l.FlagExt), false)
	a.Jcc(CondNE, other)
	a.LoadU32(RDX, RSI, l.ArrLen)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondAE, past)
	a.LoadU32(RDX, RSI, l.ArrElems)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, past)
	a.Op(Add, RDX, RCX, true)
	a.Load(R8, RDI, l.CtxCageBase)
	a.LeaIdx(RCX, R8, RDX, 8, 0)
	a.MovImm(RDX, l.HoleWord)
	a.CmpMem(RDX, RCX, 0, true)
	a.Jcc(CondE, hole)
}

// setIndexArrStamped emits segSetIndexArr by its stamp.
func (c *Compiler) setIndexArrStamped(other, past, hole Label) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	s := st.setIndexArr.get(c.l, nil, nil, 3, (*Compiler).segSetIndexArr)
	if s == nil {
		return false
	}
	labels := [3]Label{other, past, hole}
	c.a.Stamp(s, nil, labels[:])
	return true
}

// segTruth is truth's test of R[A] (number, true, false, undefined, null)
// leaving truthy values falling through past yes, falsy values jumping to
// no, and any other value jumping to slow. Operand A; labels slow and no.
func (c *Compiler) segTruth(ops []int64, labels []Label) {
	a := &c.a
	A := uint16(ops[0])
	slow, no := labels[0], labels[1]
	l0 := a.NewLabels(2)
	isNum, yes := l0, l0+1
	a.Load(R9, R12, slotOff(A))
	a.Op(Cmp, R9, R10, true)
	c.jccNear(CondB, isNum)
	a.MovImm(R8, c.l.TrueWord)
	a.Op(Cmp, R9, R8, true)
	c.jccNear(CondE, yes)
	a.MovImm(R8, c.l.FalseWord)
	a.Op(Cmp, R9, R8, true)
	c.jccNear(CondE, no)
	a.MovImm(R8, c.l.UndefWord)
	a.Op(Cmp, R9, R8, true)
	c.jccNear(CondE, no)
	a.MovImm(R8, c.l.NullWord)
	a.Op(Cmp, R9, R8, true)
	c.jccNear(CondE, no)
	a.Jmp(slow)
	a.Bind(isNum)
	a.MovQToX(0, R9)
	a.SSEOp(XorPD, 1, 1)
	a.SSEOp(UcomiSD, 0, 1)
	c.jccNear(CondP, no)
	c.jccNear(CondE, no)
	a.Bind(yes)
}

// truthStamped emits segTruth by its stamp.
func (c *Compiler) truthStamped(A uint16, slow, no Label) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	af := slotForm(A)
	if af < 0 {
		return false
	}
	sl := &st.truth[af]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		s = sl.record(c.l, []int64{alo}, []int64{ahi}, 2, (*Compiler).segTruth)
	}
	if s == nil {
		return false
	}
	ops := [1]int64{int64(A)}
	labels := [2]Label{slow, no}
	c.a.Stamp(s, ops[:], labels[:])
	return true
}

// segLoadConstShared0 is loadConst's non-number Shared load for constant 0.
// Operand A.
func (c *Compiler) segLoadConstShared0(ops []int64, _ []Label) {
	a := &c.a
	l := c.l
	A := uint16(ops[0])
	a.Load(RCX, RDI, l.CtxCC)
	a.Load(RCX, RCX, l.CCConsts)
	a.Load(R9, RCX, 0)
	a.Store(R12, slotOff(A), R9)
}

// segLoadConstSharedOff is loadConst's non-number Shared load for constant i > 0
// at byte offset 8*i (operand 1). Operands A and 8*i.
func (c *Compiler) segLoadConstSharedOff(ops []int64, _ []Label) {
	a := &c.a
	l := c.l
	A, off := uint16(ops[0]), int32(ops[1])
	a.Load(RCX, RDI, l.CtxCC)
	a.Load(RCX, RCX, l.CCConsts)
	a.Lea(RCX, RCX, off)
	a.Load(R9, RCX, 0)
	a.Store(R12, slotOff(A), R9)
}

// loadConstSharedStamped emits Shared loadConst's non-number path by its stamp.
func (c *Compiler) loadConstSharedStamped(A uint16, i int) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	af := slotForm(A)
	if af < 0 {
		return false
	}
	a := &c.a
	if i == 0 {
		sl := &st.loadConstShared0[af]
		var s *amd64.Stamp
		if sl.done.Load() {
			s = sl.s
		} else {
			alo, ahi := slotBounds(af)
			s = sl.record(c.l, []int64{alo}, []int64{ahi}, 0, (*Compiler).segLoadConstShared0)
		}
		if s == nil {
			return false
		}
		ops := [1]int64{int64(A)}
		a.Stamp(s, ops[:], nil)
		return true
	}
	off := int64(8 * i)
	of := icForm(off)
	if of < 0 {
		return false
	}
	sl := &st.loadConstSharedOff[af][of]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		alo, ahi := slotBounds(af)
		olo, ohi := icBounds(of)
		s = sl.record(c.l, []int64{alo, olo}, []int64{ahi, ohi}, 0, (*Compiler).segLoadConstSharedOff)
	}
	if s == nil {
		return false
	}
	ops := [2]int64{int64(A), off}
	a.Stamp(s, ops[:], nil)
	return true
}

// segOwnedCallPlain is ownedCall's code past the block's write-back, in a
// template's own code, as ownedCall emits it: the continuation's and the
// next instruction's addresses in the context, RBX the instruction's
// address, RAX the instruction, and the jump to the owned handler.
// Operands the instruction's address, the instruction and the handler's
// address, each a MovAddr's; labels cont and next.
func (c *Compiler) segOwnedCallPlain(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	a.LeaLabel(RCX, labels[0])
	a.Store(RDI, l.CtxBLRet, RCX)
	a.LeaLabel(RCX, labels[1])
	a.Store(RDI, l.CtxBLNext, RCX)
	a.MovAddr(RBX, uint64(ops[0]))
	a.MovAddr(RAX, uint64(ops[1]))
	a.MovAddr(RDX, uint64(ops[2]))
	a.JmpReg(RDX)
}

// segOwnedCallCount is segOwnedCallPlain after the call's count is taken
// up, at its address, operand 3 (countAt's MovAddr, then IncMem).
func (c *Compiler) segOwnedCallCount(ops []int64, labels []Label) {
	a := &c.a
	a.MovAddr(RCX, uint64(ops[3]))
	a.IncMem(RCX, 0)
	c.segOwnedCallPlain(ops[:3], labels)
}

// segOwnedCallCountShared is segOwnedCallPlain after the Shared call's count
// is incremented at [CtxCC.CCCounts + off] (operand 3, non-zero).
func (c *Compiler) segOwnedCallCountShared(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	a.Load(RCX, RDI, l.CtxCC)
	a.Load(RCX, RCX, l.CCCounts)
	a.Lea(RCX, RCX, int32(ops[3]))
	a.IncMem(RCX, 0)
	c.segOwnedCallPlain(ops[:3], labels)
}

// ownedCallStamped emits ownedCall's call by its stamp, for both Shared and
// per-template code, with or without a call count.
func (c *Compiler) ownedCallStamped(codeAddr, w, ownedAddr, countOff uint64, cont, next Label) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	labels := [2]Label{cont, next}
	if countOff == 0 {
		sl := &st.ownedCallPlain
		var s *amd64.Stamp
		if sl.done.Load() {
			s = sl.s
		} else {
			s = sl.record(c.l,
				[]int64{amd64AddrLo, amd64AddrLo, amd64AddrLo},
				[]int64{amd64AddrHi, amd64AddrHi, amd64AddrHi},
				2, (*Compiler).segOwnedCallPlain)
		}
		if s == nil {
			return false
		}
		ops := [3]int64{int64(codeAddr), int64(w), int64(ownedAddr)}
		c.a.Stamp(s, ops[:], labels[:])
		return true
	}
	if c.t.Shared {
		of := icForm(int64(countOff))
		if of < 0 {
			return false
		}
		sl := &st.ownedCallCountShared[of]
		var s *amd64.Stamp
		if sl.done.Load() {
			s = sl.s
		} else {
			olo, ohi := icBounds(of)
			s = sl.record(c.l,
				[]int64{amd64AddrLo, amd64AddrLo, amd64AddrLo, olo},
				[]int64{amd64AddrHi, amd64AddrHi, amd64AddrHi, ohi},
				2, (*Compiler).segOwnedCallCountShared)
		}
		if s == nil {
			return false
		}
		ops := [4]int64{int64(codeAddr), int64(w), int64(ownedAddr), int64(countOff)}
		c.a.Stamp(s, ops[:], labels[:])
		return true
	}
	sl := &st.ownedCallCount
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		s = sl.record(c.l,
			[]int64{amd64AddrLo, amd64AddrLo, amd64AddrLo, amd64AddrLo},
			[]int64{amd64AddrHi, amd64AddrHi, amd64AddrHi, amd64AddrHi},
			2, (*Compiler).segOwnedCallCount)
	}
	if s == nil {
		return false
	}
	ops := [4]int64{int64(codeAddr), int64(w), int64(ownedAddr), int64(uint64(c.t.CountsAddr) + countOff)}
	c.a.Stamp(s, ops[:], labels[:])
	return true
}

// segOwnedCont is layOwnedCont's continuation, as it emits it: the throw
// prefix binding cont, the jump through the word wOwned to the owned
// continuation routine, back here, the returned Value stored to R[B], the
// baseline table from the word wTable again, and the jump to next.
// Operand B; labels cont, wOwned, wTable and next.
func (c *Compiler) segOwnedCont(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	B := uint16(ops[0])
	cont, wOwned, wTable, next := labels[0], labels[1], labels[2], labels[3]
	back := a.NewLabel()
	c.throwPrefix(cont)
	a.LeaLabel(R14, back)
	a.JmpLabelMem(wOwned)
	a.Bind(back)
	a.Load(R9, RDI, l.CtxV0)
	a.Store(R12, slotOff(B), R9)
	a.LoadLabel(R13, wTable)
	a.Store(RDI, l.CtxTable, R13)
	a.Jmp(next)
}

// layOwnedContStamped emits layOwnedCont's code by its stamp, and reports
// whether it did: not where the compile has no stamps, the layout's exit
// slot is below 128 (the throw prefix's jump then a disp8's; vm's slot is
// past it), B is past the slots' forms, NewStamp refused the sequence, or
// next is bound within a short jump's reach (below). Of its other
// external labels, cont is bound by the stamp, and the words are read
// RIP-relative, a disp32 at any distance: next alone is a jump's target
// that may be bound already.
func (c *Compiler) layOwnedContStamped(k *coldItem) bool {
	st := c.arch.st
	if st == nil || c.l.ExitSlot < 128 {
		return false
	}
	B := k.w.B()
	bf := slotForm(B)
	if bf < 0 {
		return false
	}
	sl := &st.ownedCont[bf]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		blo, bhi := slotBounds(bf)
		s = sl.record(c.l, []int64{blo}, []int64{bhi}, 4, (*Compiler).segOwnedCont)
	}
	if s == nil {
		return false
	}
	a := &c.a
	next, cont := c.pcLabel(int(k.pc)+1), k.lab(0)
	// The sequence's last jump, to next, is a long one in the stamp:
	// where next is bound within a short jump's reach behind it, the
	// sequence emitted itself makes it short, and the stamp does not
	// serve (CanStamp). The check is made before the words the stamp
	// needs are asked for, which the direct path asks for in its own
	// order: in their places the continuation's label, which the sequence
	// binds, unbound until then.
	labels := [4]Label{cont, cont, cont, next}
	if !a.CanStamp(s, labels[:]) {
		return false
	}
	wOwned := c.word(c.l.OwnedCont)
	wTable := c.word(c.l.BLTable)
	ops := [1]int64{int64(B)}
	labels = [4]Label{cont, wOwned, wTable, next}
	a.Stamp(s, ops[:], labels[:])
	return true
}

// segPrimMethod is layPrimMethod's code, as it emits it, its jump to the
// primitive's routine of jmpForm's mode: a BigInt's receiver to big,
// miss's address in the context's scratch word, the key in RDX, the
// registers' offsets in RAX, done in R14, and the jump. Operands the
// key, the packed offsets and, in modes 2 and 3, the context word's
// offset; labels prim (bound here), done, miss, big and the routine's
// jmpForm label.
func (c *Compiler) segPrimMethod(mode int, ops []int64, labels []Label) {
	a := &c.a
	a.Bind(labels[0])
	a.MovImm(RCX, c.l.ShortBigBase)
	a.Op(Cmp, R9, RCX, true)
	a.Jcc(CondAE, labels[3])
	a.LeaLabel(RCX, labels[2])
	a.Store(RDI, c.l.CtxScratch+96, RCX)
	a.MovImm(RDX, uint64(ops[0]))
	a.MovImm(RAX, uint64(ops[1]))
	a.LeaLabel(R14, labels[1])
	var off int32
	if mode >= 2 {
		off = int32(ops[2])
	}
	c.segJmpForm(mode, labels[4], off)
}

// layPrimMethodStamped emits layPrimMethod's code by its stamp, and
// reports whether it did. The packed offsets take MovImm's 32-bit form
// where B's half is 0 (bNonZero 0) and its 64-bit form otherwise; it
// declines a key past 32 bits, packed offsets of MovImm's sign-extended
// form, a routine's context word past the stamps' bounds, a sequence
// NewStamp refused, and a jump of the stamp's that would be a short one
// emitted directly (CanStamp): to big and, in mode 0, to the routine's
// label. prim is bound by the stamp, and done and miss are only addressed
// (LeaLabel), a disp32 at any distance.
func (c *Compiler) layPrimMethodStamped(k *coldItem) bool {
	st := c.arch.st
	if st == nil || k.n>>32 != 0 {
		return false
	}
	packed := uint64(uint32(slotOff(k.r[0]))) | uint64(uint32(slotOff(k.r[1])))<<32
	bNonZero := 0
	if packed>>32 != 0 {
		if int64(packed) == int64(int32(packed)) {
			return false
		}
		bNonZero = 1
	}
	mode, jlab, joff := c.jmpForm(c.primRoutine())
	if mode < 0 {
		return false
	}
	sl := &st.primMethod[bNonZero][mode]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		var pmLo, pmHi []int64
		if bNonZero == 0 {
			pmLo, pmHi = []int64{amd64U32Lo, amd64U32Lo}, []int64{amd64U32Hi, amd64U32Hi}
		} else {
			pmLo, pmHi = []int64{amd64U32Lo, amd64AddrLo + (1 << 32)}, []int64{amd64U32Hi, amd64AddrHi + (1 << 32)}
		}
		if mode >= 2 {
			jlo, jhi := jmpCtxBounds(mode)
			pmLo, pmHi = append(pmLo, jlo), append(pmHi, jhi)
		}
		m := mode
		s = sl.record(c.l, pmLo, pmHi, 5,
			func(c *Compiler, ops []int64, labels []Label) { c.segPrimMethod(m, ops, labels) })
	}
	if s == nil {
		return false
	}
	labels := [5]Label{k.lab(0), k.lab(1), k.lab(2), k.lab(3), jlab}
	if !c.a.CanStamp(s, labels[:]) {
		return false
	}
	if mode >= 2 {
		ops := [3]int64{int64(k.n), int64(packed), joff}
		c.a.Stamp(s, ops[:], labels[:])
	} else {
		ops := [2]int64{int64(k.n), int64(packed)}
		c.a.Stamp(s, ops[:], labels[:])
	}
	return true
}

// segMegaRead is layMegaRead's code, as it emits it, its jumps to the
// prototype lookup's routine of jmpForm's mode pmode and to the shared
// cache's of mmode. Operands the key and, for each mode of 2 or 3 in
// that order, its context word's offset; labels proto (bound here),
// holder, the handler's miss, slot, the shared cache's miss, and the two
// routines' jmpForm labels.
func (c *Compiler) segMegaRead(pmode, mmode int, ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	other, filling := a.NewLabel(), a.NewLabel()
	a.Bind(labels[0])
	a.LeaLabel(R14, labels[1])
	a.LoadU8(R8, RCX, l.CacheFills)
	a.OpImm(Cmp, R8, int32(l.MaxFills), false)
	a.Jcc(CondB, filling)
	a.LeaLabel(RAX, other)
	opIdx := 1
	var poff int32
	if pmode >= 2 {
		poff = int32(ops[opIdx])
		opIdx++
	}
	c.segJmpForm(pmode, labels[5], poff)
	a.Bind(filling)
	a.LeaLabel(RAX, labels[2])
	c.segJmpForm(pmode, labels[5], poff)
	a.Bind(other)
	a.MovImm(RDX, uint64(ops[0]))
	a.LeaLabel(R14, labels[3])
	a.LeaLabel(RAX, labels[4])
	var moff int32
	if mmode >= 2 {
		moff = int32(ops[opIdx])
	}
	c.segJmpForm(mmode, labels[6], moff)
}

// layMegaReadStamped emits layMegaRead's code by its stamp, and reports
// whether it did: not where the compile has no stamps, the key is past
// amd64U32Hi, a routine's context word is past the stamps' bounds, NewStamp
// refused the sequence, or a jump of the stamp's would be a short one
// emitted directly (CanStamp): in mode 0, to a routine's label. The other
// labels are bound by the stamp or only addressed (LeaLabel).
func (c *Compiler) layMegaReadStamped(k *coldItem) bool {
	st := c.arch.st
	if st == nil {
		return false
	}
	key := uint32(k.n)
	if key > uint32(amd64U32Hi) {
		return false
	}
	pmode, plab, poff := c.jmpForm(c.protoRoutine())
	mmode, mlab, moff := c.jmpForm(c.megaRoutine())
	if pmode < 0 || mmode < 0 {
		return false
	}
	sl := &st.megaRead[pmode][mmode]
	var s *amd64.Stamp
	if sl.done.Load() {
		s = sl.s
	} else {
		lo := []int64{amd64U32Lo}
		hi := []int64{amd64U32Hi}
		if pmode >= 2 {
			jlo, jhi := jmpCtxBounds(pmode)
			lo, hi = append(lo, jlo), append(hi, jhi)
		}
		if mmode >= 2 {
			jlo, jhi := jmpCtxBounds(mmode)
			lo, hi = append(lo, jlo), append(hi, jhi)
		}
		pm, mm := pmode, mmode
		s = sl.record(c.l, lo, hi, 7,
			func(c *Compiler, ops []int64, labels []Label) { c.segMegaRead(pm, mm, ops, labels) })
	}
	if s == nil {
		return false
	}
	labels := [7]Label{k.lab(0), k.lab(1), Label(int32(k.n >> 32)), k.lab(3), k.lab(2), plab, mlab}
	if !c.a.CanStamp(s, labels[:]) {
		return false
	}
	var opsBuf [3]int64
	ops := opsBuf[:1]
	ops[0] = int64(key)
	if pmode >= 2 {
		ops = append(ops, poff)
	}
	if mmode >= 2 {
		ops = append(ops, moff)
	}
	c.a.Stamp(s, ops, labels[:])
	return true
}

// typedReadInlineStamped emits typedReadInline(kind, miss) by its zero-operand
// stamp for element type kind, falling back to direct emission if unavailable.
func (c *Compiler) typedReadInlineStamped(kind uint8, miss Label) {
	st := c.arch.st
	if st != nil && int(kind) < len(st.typedRead) {
		sl := &st.typedRead[kind]
		var s *amd64.Stamp
		if sl.done.Load() {
			s = sl.s
		} else {
			k := kind
			s = sl.record(c.l, nil, nil, 1, func(c *Compiler, _ []int64, labels []Label) {
				c.typedReadInline(k, labels[0])
			})
		}
		if s != nil {
			labels := [1]Label{miss}
			if c.a.CanStamp(s, labels[:]) {
				c.a.Stamp(s, nil, labels[:])
				return
			}
		}
	}
	c.typedReadInline(kind, miss)
}

// typedWriteInlineStamped emits typedWriteInline(kind, miss) by its
// zero-operand stamp for element type kind, falling back to direct emission.
func (c *Compiler) typedWriteInlineStamped(kind uint8, miss Label) {
	st := c.arch.st
	if st != nil && int(kind) < len(st.typedWrite) {
		sl := &st.typedWrite[kind]
		var s *amd64.Stamp
		if sl.done.Load() {
			s = sl.s
		} else {
			k := kind
			s = sl.record(c.l, nil, nil, 1, func(c *Compiler, _ []int64, labels []Label) {
				c.typedWriteInline(k, labels[0])
			})
		}
		if s != nil {
			labels := [1]Label{miss}
			if c.a.CanStamp(s, labels[:]) {
				c.a.Stamp(s, nil, labels[:])
				return
			}
		}
	}
	c.typedWriteInline(kind, miss)
}

// slotBases are the registers whose operands a stamp is made for one form of,
// from offset 0: the frame's slots', the caches', the context's words', and
// those of what a stamp has loaded into RCX, a table of epochs or constants.
const slotBases = 1<<R12 | 1<<R15 | 1<<RDI | 1<<RCX
