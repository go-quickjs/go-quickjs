//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// The arm64 templates of properties, globals, upvalues, elements and the
// equalities (amd64_ops.go's in amd64's).

// globalSlot puts in x1 the address of the global slot site C remembers
// while the global epoch is the site's, as get_global's and set_global's
// handlers find it; anything else goes to miss. It uses x3, x4 and x6.
func (c *Compiler) globalSlot(pc, C int, miss Label) {
	a := &c.a
	l := c.l
	if c.t.Shared {
		if c.cache.ep {
			a.Load(x1, ctx, l.CtxFV)
			a.Load(x3, ctx, l.CtxEpochNext)
			c.cmpMem(x3, x1, int32(8*C))
			if !c.cache.epLoop && int32(pc) >= c.cache.epLast {
				c.cache.ep = false
			}
		} else if last := c.lastGlobalInBlock(pc); last > pc {
			// Hold epochs across the remaining global ops in this block;
			// epochsHold leaves x3 = globalEpoch+1 and x1 = CCEpochs.
			c.epochsHold()
			c.cache.epLast = int32(last)
			c.cmpMem(x3, x1, int32(8*C))
		} else {
			// Last (or only) global op in this block: check directly without
			// setting cache.ep so subsequent instructions need no entry stubs.
			a.Load(x3, ctx, l.CtxEpoch)
			a.Load(x3, x3, 0)
			a.AddImm(x3, x3, 1, true)
			a.Load(x1, ctx, l.CtxCC)
			a.Load(x1, x1, l.CCEpochs)
			c.cmpMem(x3, x1, int32(8*C))
		}
	} else {
		a.Load(x3, ctx, l.CtxEpoch)
		a.Load(x3, x3, 0)
		a.AddImm(x3, x3, 1, true)
		c.litUnique(x1, uint64(c.t.EpochsAddr)+8*uint64(C))
		c.cmpMem(x3, x1, 0)
	}
	a.BCond(NE, miss)
	c.icEntry(C)
	a.LoadU32(x3, x1, l.CacheP1)
	a.Cbz(x3, miss, false)
	c.refToPtr(x3, x3, x4)
	a.LoadS32(x1, x1, l.CacheIdx)
	c.loadValn(x4, x3, x5)
	a.Cmp(x1, x4, true)
	a.BCond(HS, miss)
	c.propSlotAddr(x1, x3, x1, x4)
}

// setGlobal is set_global, the global Names[B] = R[A] by site C: the
// slot the site remembers while the global epoch is its written, with
// the engine-heap property barrier. Anything else its handler's.
func (c *Compiler) setGlobal(pc int, w bytecode.RInstr) bool {
	C := int(w.C())
	if C >= c.t.ICSites || C >= c.t.Epochs {
		return false
	}
	miss := c.miss(pc, w)
	if c.t.Shared && c.setGlobalSharedStamped(pc, w.A(), C, miss) {
		c.stats.Owned++
		return true
	}
	c.globalSlot(pc, C, miss)
	c.valueOf(w.A())
	c.a.MovRR(x0, x1)
	c.storeAt(c.propBarrierRoutine())
	c.stats.Owned++
	return true
}

// getGlobal is R[A] = a global's value, by the site's cache entry C while
// the global epoch is the one the site remembers. Anything else its
// handler's, which fills the entry.
func (c *Compiler) getGlobal(pc int, w bytecode.RInstr) bool {
	C := int(w.C())
	if C >= c.t.ICSites || C >= c.t.Epochs {
		return false
	}
	A := w.A()
	miss := c.miss(pc, w)
	if c.t.Shared && c.getGlobalSharedStamped(pc, A, C, miss) {
		c.stats.Owned++
		return true
	}
	c.globalSlot(pc, C, miss)
	c.a.Load(x5, x1, 0)
	c.cache.drop(A)
	c.a.Store(rgs, slotOff(A), x5)
	c.stats.Owned++
	return true
}

// getProp is R[A] = R[B].name by the site's cache entry read at its fixed
// address (readSlot). Any other case the handler's, which fills the
// entry.
func (c *Compiler) getProp(pc int, w bytecode.RInstr) bool {
	C := int(w.C())
	if C >= c.t.ICSites {
		return false
	}
	A, B := w.A(), w.B()
	if c.cache.find(B) >= 0 {
		// A number has no own data property.
		return false
	}
	var goMiss Label = -1
	if c.megaProp(pc, w, C) {
		goMiss = c.goPropMiss(pc, w)
	}
	c.room(1)
	// The object check's miss and the entries' alike: the megamorphic
	// step's way finds which (megaStep).
	miss := c.megaMiss(pc, w)
	if c.getPropStamped(A, B, C, miss) {
		c.stats.Owned++
		return true
	}
	c.object(B, miss)
	c.icEntry(C)
	c.readSlot(miss, goMiss, C)
	c.a.Load(x5, x4, 0)
	c.cache.drop(A)
	c.a.Store(rgs, slotOff(A), x5)
	c.stats.Owned++
	return true
}

// valueOf puts register r's 8-byte NaN-boxed Value in x5: a held number's
// from its register (canonicalized if NaN), any other's from the frame.
func (c *Compiler) valueOf(r uint16) {
	a := &c.a
	if i := c.cache.find(r); i >= 0 {
		x := c.cache.e[i].x
		nan, done := a.NewLabel(), a.NewLabel()
		a.FCmp(x, x)
		a.BCond(VS, nan)
		a.FMovFromF(x5, x)
		a.Bind(done)
		c.laterK(coldItem{f: ckNaNWord, l: labs(nan, done)})
		return
	}
	c.ldSlot(x5, r)
}

// storeAt stores the 8-byte NaN-boxed Value in x5 at [x0] and, when x5 is
// a heap reference, runs the StickyImmix barrier routine (owner in x3,
// slot in x0).
func (c *Compiler) storeAt(barrier Label) {
	a := &c.a
	l := c.l
	l0 := a.NewLabels(2)
	mark, done := l0, l0+1
	a.Store(x0, 0, x5)
	a.ShiftImm(a64.Lsr, x4, x5, 48, true)
	a.CmpImm(x4, int64(l.HeapRefPrefix), false)
	a.BCond(EQ, mark)
	a.Bind(done)
	c.stub(stub{kind: stubLink, at: int32(mark), back: int32(done), to: int32(barrier)})
}

// upvalAddr puts in x3 the address of the Value of the frame closure's
// upvalue idx and in x2 the cell's engine-heap pointer, as amd64's. It uses x1
// and preserves x4 and x5.
func (c *Compiler) upvalAddr(idx uint32, miss Label) {
	a := &c.a
	l := c.l
	a.LoadU32(x1, rgs, 0)
	a.Load(x3, ctx, l.CtxCageBase)
	a.AddLsl(x2, x3, x1, 3)
	a.LoadU32(x1, x2, l.FuncCaptures+int32(idx)*4)
	a.Cbz(x1, miss, false)
	a.AddLsl(x2, x3, x1, 3)
	a.LoadU32(x1, x2, l.CellSlot)
	a.AddLsl(x3, x3, x1, 3)
}

// getUpval is R[A] = upvalue BC, copied to the frame.
func (c *Compiler) getUpval(pc int, w bytecode.RInstr) bool {
	miss := c.miss(pc, w)
	A := w.A()
	if c.getUpvalStamped(A, w.BC(), miss) {
		c.stats.Owned++
		return true
	}
	c.upvalAddr(w.BC(), miss)
	c.a.Load(x5, x3, 0)
	c.cache.drop(A)
	c.a.Store(rgs, slotOff(A), x5)
	c.stats.Owned++
	return true
}

// setUpval is upvalue BC = R[A].
func (c *Compiler) setUpval(pc int, w bytecode.RInstr) bool {
	miss := c.miss(pc, w)
	c.upvalAddr(w.BC(), miss)
	c.valueOf(w.A())
	c.a.MovRR(x0, x3)
	c.a.MovRR(x3, x2)
	c.storeAt(c.objBarrierRoutine())
	c.stats.Owned++
	return true
}

// setProp is R[A].name = R[B] by the site's cache entry read at its fixed
// address: an own data property's, of the entry's own shape or of one of
// its polymorphic entries, or the addition the transition of any of them
// makes (setRoutine). Anything else -- a setter, another shape, no room --
// the handler's, which fills the entry.
func (c *Compiler) setProp(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	C := int(w.C())
	if C >= c.t.ICSites || c.cache.find(w.A()) >= 0 {
		return false
	}
	var goMiss Label = -1
	if c.megaProp(pc, w, C) {
		goMiss = c.goPropMiss(pc, w)
	}
	var key uint32
	mega := false
	if l.SharedSize != 0 {
		key, mega = c.siteKey(C)
	}
	// The object check's miss and the entries' alike go to the handler's
	// megamorphic step (megaMiss), whose way finds which; an array
	// length's write's to the handler.
	var miss Label
	if key == l.AtomLength {
		miss = c.miss(pc, w)
	} else {
		miss = c.megaMiss(pc, w)
	}
	A, B := w.A(), w.B()
	store, other, after := a.NewLabel(), a.NewLabel(), a.NewLabel()
	dict := c.dictKey(C)
	var hx XReg
	held := false
	if i := c.cache.find(B); i >= 0 {
		hx, held = c.cache.e[i].x, true
	}
	if dict == 0 && !held {
		// The own entry's stamp. setRoutine is asked here only where
		// the stamp may serve: the direct path below asks a dictionary
		// site's routine first, and routines are laid in the order
		// they are first asked for.
		routine := c.setRoutine()
		if c.setPropOwnStamped(A, B, C, miss, other, store, after) {
			if key != l.AtomLength && !mega {
				c.laterK(coldItem{f: ckRoutine2, l: labs(other, store, miss, routine)})
			} else {
				c.setPropOther(other, store, miss, goMiss, after, routine, B, hx, held, key, mega)
			}
			c.stats.Owned++
			return true
		}
	}
	c.object(A, miss)
	c.icEntry(C)
	if dict != 0 {
		// The entry for dictionary objects, as amd64's.
		a.MovImm(x2, uint64(dict))
		c.link(store)
		a.AdrJump(x0, other)
		c.jmpTo(c.dictWriteRoutine())
	} else {
		a.Load(x4, x1, l.CacheOwnShape)
		c.shapeMatch(x3, x4, x2, other)
		a.LoadS32(x0, x1, l.CacheIdx)
		c.propSlotAddr(x0, x3, x0, x4)
	}
	a.Bind(store)
	routine := c.setRoutine()
	if dict != 0 || key != l.AtomLength && !mega {
		c.laterK(coldItem{f: ckRoutine2, l: labs(other, store, miss, routine)})
	} else {
		c.setPropOther(other, store, miss, goMiss, after, routine, B, hx, held, key, mega)
	}
	c.valueOf(B)
	c.storeAt(c.propBarrierRoutine())
	a.Bind(after)
	c.stats.Owned++
	return true
}

// setPropOther is a write's other case where the site writes an array's
// length or has met many shapes (setProp).
func (c *Compiler) setPropOther(other, store, miss, goMiss, after, _ Label, B uint16, hx XReg, held bool, key uint32, mega bool) {
	k := coldItem{f: ckSetPropOther, l: [5]int32{int32(other), int32(store), int32(miss), int32(goMiss), int32(after)}, r: [2]uint16{B}, x: hx, n: uint64(key)}
	if held {
		k.b |= 1
	}
	if mega {
		k.b |= 2
	}
	c.laterK(k)
}

// setRoutine is the compile's way of a store whose object, at x3, is not
// of the shape its site's entry, at x1, holds its own property for: the
// slot of a polymorphic entry of its shape, or the addition the transition
// of the entry, or of a polymorphic one, makes as the handler's
// addTransition makes it -- the object of the entry's shape, extensible,
// with room for one more value, and nothing up the chain the entry found
// changed -- its count of values and its shape the transition's. On at lnk
// with the slot's address in x0 for the value's store; anything else on at
// x0, a miss. It uses x1, x2, x4, x5, x6 and x8.
func (c *Compiler) setRoutine() Label {
	if c.set >= 0 {
		return c.set
	}
	if c.sharedRoutine(&c.set, rSet) {
		c.setAdd = c.routine(rSetAdd)
		return c.set
	}
	a := &c.a
	c.set, c.setAdd = a.NewLabel(), a.NewLabel()
	c.laterK(coldItem{f: ckSetRoutine})
	return c.set
}

// step compiles a step-and-branch (stepOps).
func (c *Compiler) step(pc int, w bytecode.RInstr, bound int, swap bool, cond bcond) bool {
	if pc+2 > len(c.t.Code) {
		return false
	}
	bits := c.l.LatticeInt32 | c.l.LatticeNumber
	if bound == 1 {
		bits = c.l.LatticeInt32
	}
	a := &c.a
	c.room(2)
	miss := c.miss(pc, w)
	xa := c.num(w.A(), miss)
	k := int64(int8(byte(w>>8)<<1) >> 1)
	c.fconst(0, k)
	xd := c.defCanon(w.A(), c.canon(w.A()))
	a.FArith(a64.FAdd, xd, 0, xa)
	var xb XReg = 1
	if bound != 1 {
		// A bound that is no number: on at the partner, the step made.
		cont := a.NewLabel()
		c.laterK(coldItem{f: ckStepBound, l: [5]int32{int32(cont)}, pc: int32(pc), n: c.snapRef()})
		xb = c.num(w.B(), cont)
	}
	// The partner's byte, of the counter stepped and the bound.
	if bound == 1 {
		c.latticeGuard1(pc+1, bits, xd, true)
	} else {
		c.latticeGuard2(pc+1, bits, xd, xb)
	}
	c.flush()
	if bound == 1 {
		c.fconst(1, int64(int16(w.B())))
	}
	if swap {
		a.FCmp(xb, xd)
	} else {
		a.FCmp(xd, xb)
	}
	// The budget spent at a backward jump: the partner's, which has its
	// own handler compare and leave the check to Go, the step made.
	c.jumpSpent(pc, w, pc+1+int(w.SC()), cond.f(), pc+1)
	c.cache.reset()
	a.B(c.pcLabel(pc + 2))
	c.stats.Owned++
	return true
}

// equality is ==, !=, === or !== that branches, of two numbers -- equal
// where neither is NaN and they compare equal -- or of one Value and
// itself, equal however compared, or of two objects, equal where they are
// one, or of two flat strings of the same text; anything else its
// handler's. Against an immediate, a strict compare of what is no number
// is unequal.
func (c *Compiler) equality(pc int, w bytecode.RInstr, loose, eq, imm bool) bool {
	a := &c.a
	c.room(2)
	miss := c.miss(pc, w)
	if loose && c.goCompareOK(w) {
		// A loose equality of what the code does not compare: Go's
		// (compare.go).
		miss = c.goCompareMiss(pc, w)
	}
	A, B := w.A(), w.B()
	l0 := a.NewLabels(3)
	yes, no, next := l0, l0+1, l0+2
	ia, ib := c.cache.find(A), -1
	if !imm {
		ib = c.cache.find(B)
	}
	c.flush()
	if imm || ia >= 0 && ib >= 0 {
		// Numbers, or a number and what may not be one.
		var xa XReg = 0
		if ia >= 0 {
			xa = c.cache.e[ia].x
		} else {
			c.ldSlot(x5, A)
			a.Cmp(x5, tag, true)
			if loose {
				a.BCond(HS, miss)
			} else {
				a.BCond(HS, no)
			}
			a.FMovToF(0, x5)
		}
		var xb XReg = 1
		if imm {
			c.fconst(1, int64(int16(B)))
		} else {
			xb = c.cache.e[ib].x
		}
		a.FCmp(xa, xb)
		a.BCond(NE, no)
		a.B(yes)
	} else if ia < 0 && ib < 0 && c.equalityStamped(loose, A, B, yes, no, miss) {
		// Stamped uncached equality path.
	} else {
		l1 := a.NewLabels(2)
		words, strs := l1, l1+1
		c.valueOf(A)
		a.MovRR(x2, x5)
		c.valueOf(B)
		a.Cmp(x2, tag, true)
		a.BCond(HS, words)
		a.Cmp(x5, tag, true)
		a.BCond(HS, miss)
		a.FMovToF(0, x2)
		a.FMovToF(1, x5)
		a.FCmp(0, 1)
		a.BCond(NE, no)
		a.B(yes)
		a.Bind(words)
		// The same non-float NaN-boxed Value: equal.
		a.Cmp(x2, x5, true)
		a.BCond(EQ, yes)
		// Different values: compare upper 32-bit tags.
		a.ShiftImm(a64.Lsr, x1, x2, 32, true)
		a.ShiftImm(a64.Lsr, x4, x5, 32, true)
		a.Cmp(x1, x4, false)
		if loose {
			a.BCond(NE, miss)
		} else {
			a.BCond(NE, no)
		}
		if c.l.StrS != 0 {
			a.CmpImm(x1, int64(c.l.TagStrHi), false)
			a.BCond(EQ, strs)
		}
		a.CmpImm(x1, int64(c.l.TagHeapBigHi), false)
		a.BCond(EQ, miss)
		a.B(no)
		a.Bind(strs)
		if c.l.StrS != 0 {
			a.MovRR32(x3, x2)
			a.MovRR32(x4, x5)
			a.Load(x6, ctx, c.l.CtxCageBase)
			a.AddLsl(x3, x6, x3, 3)
			a.AddLsl(x4, x6, x4, 3)
			c.link(yes)
			a.AdrJump(x0, no)
			a.AdrJump(x1, miss)
			c.jmpTo(c.strEqRoutine())
		}
	}
	target := pc + 1 + int(w.SC())
	if eq {
		a.Bind(yes)
		c.jump(pc, w, target, always)
		a.Bind(no)
	} else {
		a.Bind(no)
		c.jump(pc, w, target, always)
		a.Bind(yes)
	}
	a.Bind(next)
	c.cache.reset()
	c.stats.Owned++
	return true
}

// strEqRoutine is the compile's comparison of the strings at x3 and x4, as
// the handlers' flatEq compares them: where both are flat and their
// lengths no more than the handlers' longest, their texts eight bytes at a
// time, on at lnk where equal and at x0 where not; anything else on at
// x1, a miss. It uses x2, x5, x6 and x8.
func (c *Compiler) strEqRoutine() Label {
	if c.strEq >= 0 {
		return c.strEq
	}
	if c.sharedRoutine(&c.strEq, rStrEq) {
		return c.strEq
	}
	a := &c.a
	c.strEq = a.NewLabel()
	c.laterK(coldItem{f: ckStrEqRoutine})
	return c.strEq
}

// getLength is R[A] = R[B].length of a dense array or of a string: a
// number, held. Anything else its handler's.
func (c *Compiler) getLength(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	A, B := w.A(), w.B()
	if c.cache.find(B) >= 0 {
		return false
	}
	c.room(1)
	miss := c.miss(pc, w)
	str, num := a.NewLabel(), a.NewLabel()
	c.ldSlot(x5, B)
	c.objectFromVal(x3, x5, x1, str)
	a.LoadU8(x1, x3, l.ObjClass)
	a.CmpImm(x1, int64(l.ClassArray), false)
	a.BCond(NE, miss)
	c.elemsDense(l.FlagSparse|l.FlagExt, miss)
	a.LoadU32(x1, x3, l.ArrLen)
	a.Bind(num)
	xa := c.defCanon(A, true)
	a.Scvtf(xa, x1, true)
	c.laterK(coldItem{f: ckLengthStr, l: labs(str, miss, num)})
	c.stats.Owned++
	return true
}

// getIndex is R[A] = R[B][R[C]] of a dense array and a number index an
// element of it -- no hole -- copied to the frame, or of a typed array's
// element (typedRoutine); anything else its handler's. get_index_imm's
// index is the immediate C.
func (c *Compiler) getIndex(pc int, w bytecode.RInstr, imm bool) bool {
	a := &c.a
	l := c.l
	A, B, C := w.A(), w.B(), w.C()
	if pc >= len(c.t.Lattice) || c.cache.find(B) >= 0 {
		return false
	}
	if kind, ok := c.bigElemKind(pc, false); ok {
		return c.bigElemRead(pc, w, imm, kind)
	}
	if c.bigElems(pc, false) {
		return false
	}
	if c.t.Lattice[pc]&(l.ElemKinded|l.ElemKeyString) == l.ElemKeyString {
		// A string key's read, a for-in's of an array's index among
		// them: its handler's.
		return false
	}
	c.room(1)
	miss := c.miss(pc, w)
	var xc XReg
	if !imm {
		xc = c.num(C, miss)
	}
	c.object(B, miss)
	if imm {
		a.MovImm(x1, uint64(C))
	} else {
		c.index(x1, xc, miss)
	}
	l0 := a.NewLabels(2)
	other, merge := l0, l0+1
	// The site's one typed element type, where its lattice records one,
	// read in line; any other the routine's, the site's generic path.
	kind, inline := c.typedKind(pc, false)
	routine := c.typedRoutine()
	k := coldItem{f: ckIndexTyped, l: [5]int32{int32(other), int32(merge), int32(miss), -1, int32(routine)}, b: kind << 1, pc: int32(pc)}
	if inline {
		k.b |= 1
	}
	c.laterK(k)
	// An Array's element, read in line (segGetIndexArr); an object of
	// another class to other, the typed read above.
	labels := [2]Label{other, miss}
	if s := c.stampOf(&getIndexArrStamp, (*Compiler).segGetIndexArr, 0, labels[:]); s != nil {
		a.Stamp(s, nil, labels[:])
	} else {
		c.segGetIndexArr(nil, labels[:])
	}
	if c.t.Lattice[pc]&l.ElemArray == 0 {
		// An Array read, recorded as the feedback dispatcher records it.
		ll := a.NewLabels(2)
		learn, back := ll, ll+1
		c.latticeAt(x2, pc)
		a.LoadU8(x6, x2, 0)
		a.TstImm(x6, uint64(l.ElemArray), false)
		a.BCond(EQ, learn)
		a.Bind(back)
		c.laterK(coldItem{f: ckIndexLearn, l: [5]int32{int32(learn), int32(back)}})
	}
	c.cache.drop(A)
	a.Bind(merge)
	a.Store(rgs, slotOff(A), x5)
	c.stats.Owned++
	return true
}

// setIndex is R[A][R[B]] = R[C] of an object with dense elements of its
// own -- an array's, not a literal's shared ones, not mapped arguments --
// and a number index an element of it, no hole, or one past them (an
// append), or a typed array's element (typedStoreRoutine): any value
// stored, with the element barrier. Anything else its handler's.
// set_index_imm's index is the immediate B.
func (c *Compiler) setIndex(pc int, w bytecode.RInstr, imm bool) bool {
	a := &c.a
	l := c.l
	A, B := w.A(), w.B()
	if c.cache.find(A) >= 0 {
		return false
	}
	if kind, ok := c.bigElemKind(pc, true); ok {
		return c.bigElemWrite(pc, w, imm, kind)
	}
	if c.bigElems(pc, true) {
		return false
	}
	c.room(1)
	miss := c.miss(pc, w)
	var xb XReg
	if !imm {
		xb = c.num(B, miss)
	}
	c.object(A, miss)
	if imm {
		a.MovImm(x1, uint64(B))
	} else {
		c.index(x1, xb, miss)
	}
	l0 := a.NewLabels(5)
	other, done, past, store, hole := l0, l0+1, l0+2, l0+3, l0+4
	if pc < len(c.t.Lattice) && c.t.Lattice[pc]&l.ElemWroteTyped != 0 {
		// A site that has stored to typed arrays: theirs first.
		a.LoadU8(x2, x3, l.ObjClass)
		a.CmpImm(x2, int64(l.ClassTyped), false)
		a.BCond(EQ, other)
	}
	labels := [3]Label{other, past, hole}
	if s := c.stampOf(&setIndexArrStamp, (*Compiler).segSetIndexArr, 0, labels[:]); s != nil {
		a.Stamp(s, nil, labels[:])
	} else {
		c.segSetIndexArr(nil, labels[:])
	}
	// A hole: filled where nothing on the array or its chain can see the
	// store, the compile's.
	c.laterK(coldItem{f: ckRoutine2, l: [5]int32{int32(hole), int32(store), int32(miss), int32(c.fillRoutine())}})
	a.Bind(store)
	c.valueOf(w.C())
	a.MovRR(x0, x1)
	c.storeAt(c.elemBarrierRoutine())
	a.Bind(done)
	// Past the elements: an append at the length, the compile's; else,
	// as the handlers go on, a typed array's store.
	c.laterK(coldItem{f: ckRoutine2, l: [5]int32{int32(past), int32(store), int32(other), int32(c.appendRoutine())}})
	if pc >= len(c.t.Lattice) {
		c.laterK(coldItem{f: ckJmpTo, l: [5]int32{int32(other), int32(miss)}})
		c.stats.Owned++
		return true
	}
	C := w.C()
	var xc XReg = 0
	held := false
	if i := c.cache.find(C); i >= 0 {
		xc, held = c.cache.e[i].x, true
	}
	// The site's one typed element type, where its lattice records one,
	// written in line; any other the routine's, the site's generic path.
	kind, inline := c.typedKind(pc, true)
	routine := c.typedStoreRoutine()
	k := coldItem{f: ckIndexTypedStore, l: [5]int32{int32(other), int32(miss), int32(done), int32(routine)}, b: kind << 2, x: xc, r: [2]uint16{C}, pc: int32(pc)}
	if held {
		k.b |= 1
	}
	if inline {
		k.b |= 2
	}
	c.laterK(k)
	c.stats.Owned++
	return true
}

// appendRoutine is the compile's room for an element appended to the
// array at x3 at its length, the index in x1, as the handlers' append
// makes it: the array's own, extensible, of a writable length, dense, not
// a literal's shared elements, with room past its elements, and no index
// key on it or up its chain of ordinary objects and arrays of no elements.
// The length one past the index, and on at lnk with x1 the element's
// address; anything else on at x0, a miss. fillRoutine's entry fills a
// hole of the element at x1, which it keeps. They use x2, x4, x5 and x9.
func (c *Compiler) appendRoutine() Label {
	if c.appendR >= 0 {
		return c.appendR
	}
	if c.sharedRoutine(&c.appendR, rAppend) {
		c.fillR = c.routine(rFill)
		return c.appendR
	}
	a := &c.a
	c.appendR, c.fillR = a.NewLabel(), a.NewLabel()
	c.laterK(coldItem{f: ckAppendRoutine})
	return c.appendR
}

// noIndexKeys goes to fail where the object in obj may have an index key:
// its layout's index says it has one, or, with no index, it has values.
// It uses x2, x6, and x8.
func (c *Compiler) noIndexKeys(obj Reg, fail Label) {
	a := &c.a
	l := c.l
	noIdx, fine := a.NewLabel(), a.NewLabel()
	a.LoadU32(x2, obj, l.ObjShape)
	a.Load(x6, ctx, l.CtxRT)
	a.Load(x8, x6, l.RtShapeTable+8)
	a.Cmp(x2, x8, true)
	a.BCond(HS, fail)
	a.Load(x6, x6, l.RtShapeTable)
	a.LoadIdx(x2, x6, x2, true)
	a.Cbz(x2, noIdx, true)
	a.Load(x2, x2, l.ShapeIndex)
	a.Cbz(x2, noIdx, true)
	a.LoadU8(x2, x2, l.IdxIndexKeys)
	a.Cbnz(x2, fail, false)
	a.B(fine)
	a.Bind(noIdx)
	a.LoadU8(x2, obj, l.ObjValn)
	a.Cbnz(x2, fail, false)
	a.Bind(fine)
}

// arrayLength lays set_prop of an array's own length, the object in x3,
// the value register B's, held in hx where held: an ordinary array of its
// own dense elements (no index key, its length writable, its storage not
// shared with a literal's) given a number that is a length no more than
// its own, its elements past the new length cleared, the last first, then
// the length, as the handlers truncate it; the same length writes nothing.
// Then on at done. Another class goes to other; anything else to miss,
// before anything is written.
func (c *Compiler) arrayLength(B uint16, hx XReg, held bool, other, miss, done Label) {
	a := &c.a
	l := c.l
	loop := a.NewLabel()
	a.LoadU8(x4, x3, l.ObjClass)
	a.CmpImm(x4, int64(l.ClassArray), false)
	a.BCond(NE, other)
	want := l.FlagLengthWritable | l.FlagExt
	a.LoadU16(x4, x3, l.ObjFlags)
	a.AndImm(x4, x4, uint64(want|l.FlagSparse|l.FlagShared), false)
	a.CmpImm(x4, int64(want), false)
	a.BCond(NE, miss)
	if held {
		a.FMov(1, hx)
	} else {
		c.ldSlot(x5, B)
		a.Cmp(x5, tag, true)
		a.BCond(HS, miss)
		a.FMovToF(1, x5)
	}
	// A number whose uint32 is itself, no more than the length.
	c.index(x5, 1, miss)
	a.LoadU32(x4, x3, l.ArrLen)
	a.Cmp(x5, x4, true)
	a.BCond(HI, miss)
	c.noIndexKeys(x3, miss)
	// Same length writes nothing.
	a.LoadU32(x4, x3, l.ArrLen)
	a.Cmp(x4, x5, true)
	a.BCond(LS, done)
	// Clear [newLen, oldLen) with Undefined (no write barrier needed)
	// and update both ArrayHeader.Length and ValueArrayHeader.InitLen.
	a.LoadU32(x0, x3, l.ArrElems)
	a.Cbz(x0, miss, false)
	c.refToPtr(x0, x0, x2)
	a.Load(x1, ctx, l.CtxUndef)
	a.Bind(loop)
	a.SubsImm(x4, x4, 1, true)
	a.AddLsl(x6, x0, x4, 3)
	a.Store(x6, 0, x1)
	a.Cmp(x4, x5, true)
	a.BCond(HI, loop)
	a.Store32(x3, l.ArrLen, x5)
	a.Store32(x0, -l.VAHdrSize+l.VAInitLen, x5)
	a.B(done)
}

// typedData puts in x4 the typed array data of the object at x3 where it
// is a typed array of the views' epoch and x1, the index, is within its
// length; anything else goes to fail. It uses x2 and x6.
func (c *Compiler) typedData(fail Label) {
	a := &c.a
	l := c.l
	a.LoadU8(x2, x3, l.ObjClass)
	a.CmpImm(x2, int64(l.ClassTyped), false)
	a.BCond(NE, fail)
	c.externData(x4, x3, l.ObjExtData, l.CtxTypedType, x2, fail)
	a.Load(x2, ctx, l.CtxTypedEpoch)
	a.Load(x2, x2, 0)
	c.cmpMem(x2, x4, l.TEpoch)
	a.BCond(NE, fail)
	c.cmpMem(x1, x4, l.TLength)
	a.BCond(HS, fail)
}

// kindSwitch lays, for each case, a compare of the kind in x2 with its
// kinds, the case's code where one is, on to the next case where none.
func (c *Compiler) kindSwitch(cases []kindCase) {
	a := &c.a
	for _, k := range cases {
		this, next := a.NewLabel(), a.NewLabel()
		for i, kind := range k.kinds {
			a.CmpImm(x2, int64(kind), false)
			if i == len(k.kinds)-1 {
				a.BCond(NE, next)
			} else {
				a.BCond(EQ, this)
			}
		}
		a.Bind(this)
		k.emit()
		a.Bind(next)
	}
}

type kindCase struct {
	kinds []uint8
	emit  func()
}

// typedStoreRoutine is the compile's store of the number in D0 to a typed
// array's element, the object at x3 and the index, a uint32, in x1, as
// the handlers store one: a view of the views' epoch that may be written,
// the index within its length: an integer's of the number's int32 (ToInt32
// of a number within 2^63; past, the handler's), a float's of the number,
// its kind recorded in the site's write lattice byte, at x5, as the
// feedback dispatcher records it. Uint8Clamped, float16 and BigInt kinds
// are the handler's. On at lnk; anything else on at x0, a miss. It uses
// x2, x4, x5, x6 and x8.
func (c *Compiler) typedStoreRoutine() Label {
	if c.typedStore >= 0 {
		return c.typedStore
	}
	if c.sharedRoutine(&c.typedStore, rTypedStore) {
		return c.typedStore
	}
	a := &c.a
	c.typedStore = a.NewLabel()
	c.laterK(coldItem{f: ckTypedStoreRoutine})
	return c.typedStore
}

// typedRoutine is the compile's read of a typed array's element, the
// object at x3 and the index, a uint32, in x1, as the handlers read one: a
// view of the views' epoch, the index within its length, an element of a
// number's kind (no float16's, no BigInt's) made a number, a NaN the
// canonical one, the typed array recorded in the site's element lattice
// byte, at x5, where it lacks it. On at lnk with its Value in x5;
// anything else on at x0, a miss. It uses x2, x4, x6, x8 and D0.
func (c *Compiler) typedRoutine() Label {
	if c.typed >= 0 {
		return c.typed
	}
	if c.sharedRoutine(&c.typed, rTyped) {
		return c.typed
	}
	a := &c.a
	c.typed = a.NewLabel()
	c.laterK(coldItem{f: ckTypedRoutine})
	return c.typed
}

// laySetRoutine lays setRoutine's routines.
func (c *Compiler) laySetRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	loop, other, next, hit, add, fail, full := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	trans := a.NewLabel()
	p1ok, p2ok, idxok := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.set)
	// The polymorphic entries' own properties, and their additions.
	a.LoadU32(x4, x3, l.ObjShape)
	a.Load(x5, x1, l.CachePoly)
	a.Cbz(x5, add, true)
	a.LoadU8(x2, x5, l.PolyN)
	a.Cbz(x2, add, false)
	a.AddImm(x5, x5, int64(l.PolyEntries), true)
	a.Bind(loop)
	a.Load(x6, x5, l.CacheOwnShape)
	a.Cbz(x6, other, true)
	a.LoadU32(x6, x6, l.ShapeRecordID)
	a.Cmp(x4, x6, false)
	a.BCond(EQ, hit)
	a.Bind(other)
	a.Load(x6, x5, l.CacheShape)
	a.Cbz(x6, next, true)
	a.LoadU32(x6, x6, l.ShapeRecordID)
	a.Cmp(x4, x6, false)
	a.BCond(EQ, trans)
	a.Bind(next)
	a.AddImm(x5, x5, int64(l.CacheSize), true)
	a.SubsImm(x2, x2, 1, false)
	a.BCond(NE, loop)
	a.B(add)
	a.Bind(hit)
	a.LoadS32(x0, x5, l.CacheIdx)
	c.propSlotAddr(x0, x3, x0, x4)
	a.Br(lnk)
	// An entry of the object's shape that is no own slot's: the addition
	// it makes, if it has a transition.
	a.Bind(trans)
	a.Load(x6, x5, l.CacheNext)
	a.Cbz(x6, next, true)
	a.MovRR(x1, x5)
	// The addition by the entry's transition.
	a.Bind(add)
	a.Load(x4, x1, l.CacheShape)
	c.shapeMatch(x3, x4, x2, fail)
	a.Load(x4, x1, l.CacheNext)
	a.Cbz(x4, fail, true)
	c.cmpMem(x4, ctx, l.CtxSetterNext)
	a.BCond(EQ, fail)
	a.LoadU16(x2, x3, l.ObjFlags)
	a.TstImm(x2, uint64(l.FlagExtensible), false)
	a.BCond(EQ, fail)
	a.LoadU32(x2, x1, l.CacheP1)
	a.Cbz(x2, p1ok, false)
	c.refToPtr(x2, x2, x6)
	p1cell := a.NewLabel()
	a.Load(x5, x1, l.CacheS1)
	c.shapeMatch(x2, x5, x5, p1cell)
	a.B(p1ok)
	a.Bind(p1cell)
	a.Load(x2, x1, l.CacheCell)
	a.Cbz(x2, fail, true)
	a.LoadU8(x2, x2, l.CellValid)
	a.Cbz(x2, fail, false)
	a.Bind(p1ok)
	a.LoadU32(x2, x1, l.CacheP2)
	a.Cbz(x2, p2ok, false)
	a.CmpImm(x2, -1, false)
	a.BCond(EQ, fail)
	c.refToPtr(x2, x2, x6)
	a.Load(x5, x1, l.CacheS2)
	c.shapeMatch(x2, x5, x5, fail)
	a.Bind(p2ok)
	a.Bind(c.setAdd)
	// Room for the value (inline room only: Valn < InlineCap, which
	// excludes out-of-line Valn == 255); a shape of no index past the
	// linear scan's values is given one by Go.
	a.LoadU32(x8, x4, l.ShapeRecordID)
	a.Cbz(x8, full, false)
	a.LoadU8(x2, x3, l.ObjValn)
	a.LoadU8(x5, x3, l.ObjValc)
	a.Cmp(x2, x5, false)
	a.BCond(HS, full)
	a.Load(x6, x4, l.ShapeIndex)
	a.Cbnz(x6, idxok, true)
	a.CmpImm(x2, int64(l.LinearScanLimit), true)
	a.BCond(HS, full)
	a.Bind(idxok)
	// The value's slot at valn, valn past it, then the shape's uint32
	// recordID and its barrier, whatever the value; the value is stored at lnk.
	c.propSlotAddr(x0, x3, x2, x5)
	a.AddImm(x2, x2, 1, false)
	a.Store8(x3, l.ObjValn, x2)
	a.Store32(x3, l.ObjShape, x8)
	tell := a.NewLabel()
	a.LoadU8(x8, x3, l.ObjHdrFlags)
	a.TstImm(x8, uint64(l.HeapFlagLogged), false)
	a.BCond(EQ, tell)
	a.Br(lnk)
	// The collector is told of the object, as amd64's.
	a.Bind(tell)
	told := a.NewLabel()
	a.Store(ctx, l.CtxScratch+32, x0)
	a.Store(ctx, l.CtxScratch+40, x3)
	a.Store(ctx, l.CtxScratch+48, lnk)
	a.AdrJump(lnk, told)
	c.jmpTo(c.objBarrierRoutine())
	a.Bind(told)
	a.Load(x0, ctx, l.CtxScratch+32)
	a.Load(x3, ctx, l.CtxScratch+40)
	a.Load(lnk, ctx, l.CtxScratch+48)
	a.Br(lnk)
	// No room: a miss, as amd64's.
	a.Bind(full)
	a.Br(x0)
	a.Bind(fail)
	// The entry for dictionary objects, as amd64's.
	c.jmpTo(c.dictWriteMissRoutine())
}

// layStrEqRoutine lays strEqRoutine's routine.
func (c *Compiler) layStrEqRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	loop, tail, differ, fail, same := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.strEq)
	// UTF-16 length mismatch immediately decides inequality for any string kind.
	a.LoadU32(x8, x3, l.StrLen)
	a.LoadU32(x6, x4, l.StrLen)
	a.Cmp(x8, x6, false)
	a.BCond(NE, differ)
	// Accept both KindFlatASCII (+StrS) and KindFlatUTF8 (+StrUTF8Data).
	a.LoadU8(x6, x3, l.ObjClass)
	a.AddImm(x5, x3, int64(l.StrS), true)
	s1ok := a.NewLabel()
	a.CmpImm(x6, int64(l.KindFlatASCII), false)
	a.BCond(EQ, s1ok)
	if l.KindFlatUTF8 != 0 {
		a.CmpImm(x6, int64(l.KindFlatUTF8), false)
		a.BCond(NE, fail)
		a.AddImm(x5, x3, int64(l.StrUTF8Data), true)
	} else {
		a.B(fail)
	}
	a.Bind(s1ok)
	a.LoadU8(x6, x4, l.ObjClass)
	a.AddImm(x2, x4, int64(l.StrS), true)
	s2ok := a.NewLabel()
	a.CmpImm(x6, int64(l.KindFlatASCII), false)
	a.BCond(EQ, s2ok)
	if l.KindFlatUTF8 != 0 {
		a.CmpImm(x6, int64(l.KindFlatUTF8), false)
		a.BCond(NE, fail)
		a.AddImm(x2, x4, int64(l.StrUTF8Data), true)
	} else {
		a.B(fail)
	}
	a.Bind(s2ok)
	a.LoadU32(x8, x3, l.StrByteLen)
	a.LoadU32(x6, x4, l.StrByteLen)
	a.Cmp(x8, x6, false)
	a.BCond(NE, differ)
	a.CmpImm(x8, 1024, true)
	a.BCond(HI, fail)
	a.MovRR(x3, x5)
	a.Bind(loop)
	a.CmpImm(x8, 8, true)
	a.BCond(LO, tail)
	a.Load(x5, x3, 0)
	a.Load(x6, x2, 0)
	a.Cmp(x5, x6, true)
	a.BCond(NE, differ)
	a.AddImm(x3, x3, 8, true)
	a.AddImm(x2, x2, 8, true)
	a.SubsImm(x8, x8, 8, true)
	a.B(loop)
	a.Bind(tail)
	a.Cbz(x8, same, true)
	a.LoadU8(x5, x3, 0)
	a.LoadU8(x6, x2, 0)
	a.Cmp(x5, x6, false)
	a.BCond(NE, differ)
	a.AddImm(x3, x3, 1, true)
	a.AddImm(x2, x2, 1, true)
	a.SubsImm(x8, x8, 1, true)
	a.B(tail)
	a.Bind(same)
	a.Br(lnk)
	a.Bind(differ)
	a.Br(x0)
	a.Bind(fail)
	a.Br(x1)
}

// layAppendRoutine lays appendRoutine's routines.
func (c *Compiler) layAppendRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	fail, loop, done, ok, noElems := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	own := func(append bool) {
		a.LoadU8(x2, x3, l.ObjClass)
		a.CmpImm(x2, int64(l.ClassArray), false)
		a.BCond(NE, fail)
		want := l.FlagExtensible | l.FlagExt
		if append {
			want |= l.FlagLengthWritable
		}
		a.LoadU16(x2, x3, l.ObjFlags)
		a.AndImm(x2, x2, uint64(want|l.FlagSparse|l.FlagMapped|l.FlagShared|l.FlagPolyProto), false)
		a.CmpImm(x2, int64(want), false)
		a.BCond(NE, fail)
		if append {
			a.LoadU32(x2, x3, l.ArrLen)
			a.Cmp(x1, x2, true)
			a.BCond(NE, fail)
			a.LoadU32(x2, x3, l.ArrElems)
			a.Cbz(x2, fail, false)
			a.Load(x5, ctx, l.CtxCageBase)
			a.AddLsl(x5, x5, x2, 3)
			a.AddImm(x5, x5, -int64(l.VAHdrSize), true)
			a.LoadU32(x2, x5, l.VAAllocCap)
			a.Cmp(x1, x2, true)
			a.BCond(HS, fail)
		}
		c.noIndexKeys(x3, fail)
	}
	chain, fill := a.NewLabel(), a.NewLabel()
	a.Bind(c.fillR)
	own(false)
	a.MovImm(x9, 0)
	a.B(chain)
	a.Bind(c.appendR)
	own(true)
	a.MovImm(x9, 1)
	a.Bind(chain)
	// The chain: ordinary objects and arrays of no elements, no index
	// keys, no prototype of their own word.
	a.MovRR(x4, x3)
	a.Bind(loop)
	a.LoadU32(x2, x4, l.ObjShape)
	a.Load(x4, ctx, l.CtxRT)
	a.Load(x6, x4, l.RtShapeTable+8)
	a.Cmp(x2, x6, true)
	a.BCond(HS, fail)
	a.Load(x4, x4, l.RtShapeTable)
	a.LoadIdx(x4, x4, x2, true)
	a.Cbz(x4, done, true)
	a.LoadU32(x4, x4, l.ShapeProto)
	a.Cbz(x4, done, false)
	c.refToPtr(x4, x4, x2)
	a.LoadU8(x2, x4, l.ObjClass)
	a.CmpImm(x2, int64(l.ClassObject), false)
	a.BCond(EQ, ok)
	a.CmpImm(x2, int64(l.ClassArray), false)
	a.BCond(NE, fail)
	a.Bind(ok)
	a.LoadU16(x2, x4, l.ObjFlags)
	a.TstImm(x2, uint64(l.FlagPolyProto), false)
	a.BCond(NE, fail)
	a.TstImm(x2, uint64(l.FlagExt), false)
	a.BCond(EQ, noElems)
	a.LoadU32(x6, x4, l.ArrLen)
	a.Cbnz(x6, fail, false)
	a.Bind(noElems)
	c.noIndexKeys(x4, fail)
	a.B(loop)
	a.Bind(done)
	a.Cbz(x9, fill, true)
	// The length past the index (updating ValueArrayHeader.InitLen as
	// well), and the element's address.
	a.AddImm(x5, x1, 1, true)
	a.Store32(x3, l.ArrLen, x5)
	a.LoadU32(x2, x3, l.ArrElems)
	a.Load(x4, ctx, l.CtxCageBase)
	a.AddLsl(x4, x4, x2, 3)
	initOK := a.NewLabel()
	a.LoadU32(x2, x4, -l.VAHdrSize+l.VAInitLen)
	a.Cmp(x5, x2, false)
	a.BCond(LS, initOK)
	a.Store32(x4, -l.VAHdrSize+l.VAInitLen, x5)
	a.Bind(initOK)
	a.AddLsl(x1, x4, x1, 3)
	a.Bind(fill)
	a.Br(lnk)
	a.Bind(fail)
	a.Br(x0)
}

// layTypedStoreRoutine lays typedStoreRoutine's routine.
func (c *Compiler) layTypedStoreRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	fail, met, recorded := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.typedStore)
	c.typedData(fail)
	// The kind and the read-only flag past it, one half-word: a
	// kind's alone where the view may be written.
	a.LoadU16(x2, x4, l.TKind)
	a.CmpImm(x2, 0xFF, false)
	a.BCond(HI, fail)
	// The kind recorded: where the byte has met none, its kind plus
	// one; where it has met another, several.
	a.LoadU8(x8, x5, 0)
	a.TstImm(x8, uint64(l.ElemWroteTyped), false)
	a.BCond(NE, met)
	a.AddImm(x8, x2, int64(l.ElemWroteTyped)+1, false)
	a.Store8(x5, 0, x8)
	a.B(recorded)
	a.Bind(met)
	a.AndImm(x8, x8, uint64(l.ElemWroteKind), false)
	a.AddImm(x6, x2, 1, false)
	a.Cmp(x8, x6, false)
	a.BCond(EQ, recorded)
	a.LoadU8(x8, x5, 0)
	c.logic(a64.Orr, x8, x8, uint64(l.ElemWroteSeveral), false)
	a.Store8(x5, 0, x8)
	a.Bind(recorded)
	a.Load(x4, x4, l.TData)
	a.Fcvtzs(x5, 0)
	// An integer's store: the truncation's low bits, where it did not
	// saturate.
	intStore := func(scale uint8, st func(base Reg, disp int32, src Reg)) func() {
		return func() {
			c.eorAsr63(x6, x5)
			a.AddsImm(xzr, x6, 1, true)
			a.BCond(VS, fail)
			a.AddLsl(x4, x4, x1, scale)
			st(x4, 0, x5)
			a.Br(lnk)
		}
	}
	c.kindSwitch([]kindCase{
		{[]uint8{l.ElemF64}, func() {
			a.AddLsl(x4, x4, x1, 3)
			a.StoreF(x4, 0, 0)
			a.Br(lnk)
		}},
		{[]uint8{l.ElemF32}, func() {
			a.FCvtToSingle(0, 0)
			a.AddLsl(x4, x4, x1, 2)
			a.StoreS(x4, 0, 0)
			a.Br(lnk)
		}},
		{[]uint8{l.ElemI32, l.ElemU32}, intStore(2, a.Store32)},
		{[]uint8{l.ElemU8, l.ElemI8}, intStore(0, a.Store8)},
		{[]uint8{l.ElemI16, l.ElemU16}, intStore(1, a.Store16)},
	})
	a.Bind(fail)
	a.Br(x0)
}

// layTypedRoutine lays typedRoutine's routine.
func (c *Compiler) layTypedRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	fail, done, canon := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.typed)
	c.typedData(fail)
	// The lattice byte: the element type merged in as the feedback
	// dispatcher merges it -- recorded where the byte has met Arrays
	// at most, several where it records another, a plain typed
	// array's bit where it has met other receivers.
	seen, kinded, plain, store := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadU8(x8, x5, 0)
	a.LoadU8(x2, x4, l.TKind)
	a.AddImm(x2, x2, 1, false)
	a.ShiftImm(a64.Lsl, x2, x2, l.ElemKindShift, false)
	c.logic(a64.Orr, x2, x2, uint64(l.ElemKinded|l.ElemTyped), false)
	a.TstImm(x8, uint64(l.ElemKinded), false)
	a.BCond(NE, kinded)
	a.TstImm(x8, uint64(^l.ElemArray), false)
	a.BCond(NE, plain)
	a.Op(a64.Orr, x8, x8, x2, false)
	a.B(store)
	a.Bind(kinded)
	a.Op(a64.Eor, x2, x2, x8, false)
	a.TstImm(x2, uint64(l.ElemKindMask), false)
	a.BCond(EQ, seen)
	a.TstImm(x8, uint64(l.ElemSeveral), false)
	a.BCond(NE, seen)
	c.logic(a64.Orr, x8, x8, uint64(l.ElemSeveral), false)
	a.B(store)
	a.Bind(plain)
	a.TstImm(x8, uint64(l.ElemTyped), false)
	a.BCond(NE, seen)
	c.logic(a64.Orr, x8, x8, uint64(l.ElemTyped), false)
	a.Bind(store)
	a.Store8(x5, 0, x8)
	a.Bind(seen)
	a.LoadU8(x2, x4, l.TKind)
	a.Load(x4, x4, l.TData)
	intLoad := func(scale uint8, ld func(dst, base Reg, disp int32)) func() {
		return func() {
			a.AddLsl(x4, x4, x1, scale)
			ld(x5, x4, 0)
			// An integer: made a number, never a NaN.
			a.Scvtf(0, x5, true)
			a.B(done)
		}
	}
	c.kindSwitch([]kindCase{
		{[]uint8{l.ElemF64}, func() {
			a.AddLsl(x4, x4, x1, 3)
			a.LoadF(0, x4, 0)
			a.B(canon)
		}},
		{[]uint8{l.ElemI32}, intLoad(2, a.LoadS32)},
		{[]uint8{l.ElemU8, l.ElemU8C}, intLoad(0, a.LoadU8)},
		{[]uint8{l.ElemF32}, func() {
			a.AddLsl(x4, x4, x1, 2)
			a.LoadS(0, x4, 0)
			a.FCvtFromSingle(0, 0)
			a.B(canon)
		}},
		{[]uint8{l.ElemU32}, intLoad(2, a.LoadU32)},
		{[]uint8{l.ElemI16}, intLoad(1, a.LoadS16)},
		{[]uint8{l.ElemU16}, intLoad(1, a.LoadU16)},
		{[]uint8{l.ElemI8}, intLoad(0, a.LoadS8)},
	})
	a.Bind(fail)
	a.Br(x0)
	a.Bind(canon)
	a.FCmp(0, 0)
	a.BCond(VC, done)
	a.LoadF(0, ctx, l.CtxNaN)
	a.Bind(done)
	a.FMovFromF(x5, 0)
	a.Br(lnk)
}

// laySetPropOther is setPropOther's case, its arguments k's labels 0 to 5, k.r[0], k.x,
// k.b's bits 1 and 2 and k.n.
func (c *Compiler) laySetPropOther(k *coldItem) {
	a := &c.a
	l := c.l
	other, store, miss, goMiss, after := k.lab(0), k.lab(1), k.lab(2), k.lab(3), k.lab(4)
	routine := c.setRoutine()
	B, hx, held, key, mega := k.r[0], k.x, k.b&1 != 0, uint32(k.n), k.b&2 != 0
	a.Bind(other)
	if key == l.AtomLength {
		// An array's length, which no entry holds.
		notArray := a.NewLabel()
		c.arrayLength(B, hx, held, notArray, miss, after)
		a.Bind(notArray)
	}
	c.link(store)
	if !mega {
		a.AdrJump(x0, miss)
		c.jmpTo(routine)
		return
	}
	// A site that has not given up its entries yet (MaxFills): its
	// misses the handler's, which fills them (amd64's layMegaRead).
	filling := a.NewLabel()
	a.LoadU8(x4, x1, l.CacheFills)
	a.CmpImm(x4, int64(l.MaxFills), false)
	a.BCond(LO, filling)
	// A site that has given up its entries: the object's own property
	// written in place where the entries find nothing.
	megaW := a.NewLabel()
	a.AdrJump(x0, megaW)
	c.jmpTo(routine)
	a.Bind(megaW)
	a.MovImm(x2, uint64(key))
	c.link(store)
	if goMiss >= 0 {
		a.AdrJump(x0, goMiss)
	} else {
		a.AdrJump(x0, miss)
	}
	c.jmpTo(c.megaWriteRoutine())
	a.Bind(filling)
	a.AdrJump(x0, miss)
	c.jmpTo(routine)
}

// layStepBound is step's bound that is no number, at k's label 0: k.s's slots written
// back, on at the partner's, k.pc+1.
func (c *Compiler) layStepBound(k *coldItem) {
	a := &c.a
	cont, pc, snap := k.lab(0), int(k.pc), c.snapOf(k.n)
	a.Bind(cont)
	c.writeBack(snap)
	a.B(c.pcLabel(pc + 1))
}

// layLengthStr is getLength's string at k's label 0: its length, on at its label 2,
// anything else its label 1.
func (c *Compiler) layLengthStr(k *coldItem) {
	a := &c.a
	l := c.l
	str, miss, num := k.lab(0), k.lab(1), k.lab(2)
	a.Bind(str)
	c.stringFromVal(x3, x5, x1, miss)
	a.LoadU32(x1, x3, l.StrLen)
	a.B(num)
}

// layIndexTyped is getIndex's typed array's element at k's label 0: the site's one
// element type (k.b>>1) read in line where k.b&1, else the typed routine at
// its label 4, the lattice's byte at k.n.
func (c *Compiler) layIndexTyped(k *coldItem) {
	a := &c.a
	other, merge, miss, routine := k.lab(0), k.lab(1), k.lab(2), k.lab(4)
	inline, kind, pc := k.b&1 != 0, uint8(k.b>>1), int(k.pc)
	a.Bind(other)
	if inline {
		generic := a.NewLabel()
		c.typedReadInlineStamped(kind, generic)
		a.B(merge)
		a.Bind(generic)
	}
	c.latticeAt(x5, pc)
	a.EmitRoutine2(lnk, x0, merge, miss, routine)
}

// layIndexLearn is getIndex's record of an Array read at k's label 0, the lattice's
// byte's address in x2, on at its label 1.
func (c *Compiler) layIndexLearn(k *coldItem) {
	a := &c.a
	l := c.l
	learn, back := k.lab(0), k.lab(1)
	a.Bind(learn)
	a.LoadU8(x4, x2, 0)
	c.logic(a64.Orr, x4, x4, uint64(l.ElemArray), false)
	a.Store8(x2, 0, x4)
	a.B(back)
}

// layJmpTo is a jump at k's label 0 to its label 1.
func (c *Compiler) layJmpTo(k *coldItem) {
	a := &c.a
	other, miss := k.lab(0), k.lab(1)
	a.Bind(other)
	a.B(miss)
}

// layIndexTypedStore is setIndex's typed array's element at k's label 0: its number, held
// in k.x where k.b&1, else register k.r[0]'s, written in line as the site's
// one element type (k.b>>2) where k.b&2, else by the typed store routine at
// its label 3.
func (c *Compiler) layIndexTypedStore(k *coldItem) {
	a := &c.a
	other, miss, done, routine := k.lab(0), k.lab(1), k.lab(2), k.lab(3)
	held, inline, kind, xc, C, pc := k.b&1 != 0, k.b&2 != 0, uint8(k.b>>2), k.x, k.r[0], int(k.pc)
	a.Bind(other)
	if held {
		a.FMov(0, xc)
	} else {
		c.ldSlot(x5, C)
		a.Cmp(x5, tag, true)
		a.BCond(HS, miss)
		a.FMovToF(0, x5)
	}
	if inline {
		generic := a.NewLabel()
		c.typedWriteInlineStamped(kind, generic)
		a.B(done)
		a.Bind(generic)
	}
	c.latticeAt(x5, pc)
	a.EmitRoutine2(lnk, x0, done, miss, routine)
}
