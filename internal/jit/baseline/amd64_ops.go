//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/propread"
	"github.com/go-quickjs/go-quickjs/internal/jit/stringunit"
)

// The amd64 compiler's templates: each operation the compiler owns in
// amd64's instructions.

// markUsed sets the word at UsedAddr, where the template has one: its
// code used. It uses RCX.
func (c *Compiler) markUsed() {
	if c.t.UsedAddr == 0 {
		return
	}
	c.a.MovAddr(RCX, uint64(c.t.UsedAddr))
	c.a.StoreImm(RCX, 0, 1)
}

// ccElem puts in r the address of byte at of the running template's
// slice whose data's word is at off past the context's closure code
// (Layout's CC offsets): shared code's.
func (c *Compiler) ccElem(r Reg, off int32, at uint64) {
	a := &c.a
	a.Load(r, RDI, c.l.CtxCC)
	a.Load(r, r, off)
	if at != 0 {
		a.Lea(r, r, int32(at))
	}
}

// latticeAt puts in r the address of the lattice byte of the instruction
// at pc: the running template's, in shared code.
func (c *Compiler) latticeAt(r Reg, pc int) {
	if c.t.Shared {
		c.ccElem(r, c.l.CCOps, uint64(pc))
		return
	}
	c.a.MovAddr(r, uint64(c.t.LatticeAddr)+uint64(pc))
}

// epochsHold finds the running template's global sites' epochs' base and
// the global epoch past one, and keeps them in the context's CtxFV and
// CtxEpochNext words for the block's sites (cache's ep). It uses RCX and
// RSI.
func (c *Compiler) epochsHold() {
	c.epochsFind()
	c.cache.ep = true
}

// epochsFind is epochsHold's loads and stores, RCX the base after them.
func (c *Compiler) epochsFind() {
	a := &c.a
	l := c.l
	a.Load(RSI, RDI, l.CtxEpoch)
	a.Load(RSI, RSI, 0)
	a.OpImm(Add, RSI, 1, true)
	a.Store(RDI, l.CtxEpochNext, RSI)
	a.Load(RCX, RDI, l.CtxCC)
	a.Load(RCX, RCX, l.CCEpochs)
	a.Store(RDI, l.CtxFV, RCX)
}

// countAt puts in r the address of the count at byte off of the template's
// counts (countOff): the running template's, in shared code.
func (c *Compiler) countAt(r Reg, off uint64) {
	if c.t.Shared {
		c.ccElem(r, c.l.CCCounts, off)
		return
	}
	c.a.MovAddr(r, uint64(c.t.CountsAddr)+off)
}

// stress is the stress mode's check before the instruction at pc: the
// count at StressAddr taken down, and where it reaches 0, set again and
// the instruction run by its handler as its miss, its block's registers
// written back, the frame going on at its successor's entry.
func (c *Compiler) stress(pc int, w bytecode.RInstr) {
	a := &c.a
	miss := c.miss(pc, w)
	skip := a.NewLabel()
	a.MovAddr(R9, uint64(c.t.StressAddr))
	a.AddMemImm(R9, 0, -1)
	a.Jcc(CondG, skip)
	a.StoreImm(R9, 0, c.t.Stress)
	a.Jmp(miss)
	a.Bind(skip)
}

// mod is a remainder of two int32s, the dividend +0 or above and the
// divisor not zero, by an integer division: its result an int32 of the
// dividend's sign. Any other remainder, or operand, its handler's.
func (c *Compiler) mod(pc int, w bytecode.RInstr) bool {
	if c.notNumbers(pc) {
		return false
	}
	a := &c.a
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	xc := c.num(w.C(), miss)
	c.latticeGuard2(pc, c.l.LatticeInt32|c.l.LatticeNumber, xb, xc)
	// The dividend: an int32, its sign bit clear (no -0).
	a.MovQFromX(R9, xb)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondS, miss)
	c.int32Of(R8, xb, miss)
	// The divisor: an int32 not zero.
	c.int32Of(RCX, xc, miss)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, miss)
	a.MovRR(RAX, R8)
	a.Cqo()
	a.Idiv(RCX)
	xa := c.defCanon(w.A(), true)
	a.Cvtsi2sd(xa, RDX, true)
	c.stats.Owned++
	return true
}

// toInt32 puts in r's low half ToInt32 of the number in x, the upper
// half the truncation's: its truncation to 64 bits where it is within
// 2^63, and past it, NaN and the infinities, the compile's routine
// (wide32Routine) out of line, which uses R8, R9, RDX and X0.
func (c *Compiler) toInt32(r Reg, x XReg) {
	a := &c.a
	a.Cvttsd2si(r, x)
	a.OpImm(Cmp, r, 1, true)
	wide, back := a.NewLabel(), a.NewLabel()
	a.Jcc(CondO, wide)
	a.Bind(back)
	routine := c.wide32Routine()
	c.laterK(coldItem{f: ckWide32, l: labs(wide, back, routine), x: x, r: [2]uint16{uint16(r)}})
}

// layWide32 is toInt32's way past 2^63: the number in k.x by the routine
// k.lab(2), its answer into register k.r[0], on at k.lab(1).
func (c *Compiler) layWide32(k *coldItem) {
	a := &c.a
	ret := a.NewLabel()
	a.Bind(k.lab(0))
	if k.x != 0 {
		a.SSEOp(MovAPD, 0, k.x)
	}
	a.LeaLabel(R14, ret)
	c.jmpTo(k.lab(2))
	a.Bind(ret)
	a.MovRR(Reg(k.r[0]), R9)
	a.Jmp(k.lab(1))
}

// layNaNWord is k.lab(0): R9 the canonical NaN's word, on at k.lab(1).
func (c *Compiler) layNaNWord(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.a.Load(R9, RDI, c.l.CtxNaN)
	c.a.Jmp(k.lab(1))
}

// wide32Routine is the compile's ToInt32 of the number in X0 whose
// truncation to 64 bits overflowed: past 2^63, the low 32 bits of its
// bits shifted left by its exponent less the 52 of its fraction -- which
// carries the leading one and the exponent's bits past them -- none at 32
// places or more, negated where it is negative; NaN and the infinities 0.
// The answer in R9, its upper half clear; on at R14. It uses R8 and RDX,
// and keeps RAX and RCX.
func (c *Compiler) wide32Routine() Label {
	if c.wide32 >= 0 {
		return c.wide32
	}
	if c.sharedRoutine(&c.wide32, rWide32) {
		return c.wide32
	}
	a := &c.a
	c.wide32 = a.NewLabel()
	c.laterK(coldItem{f: ckWide32Routine, l: labs(c.wide32)})
	return c.wide32
}

// int32Of puts in r the number in x where it is an int32, sign-extended;
// anything else goes to miss. It uses R9 and X3.
func (c *Compiler) int32Of(r Reg, x XReg, miss Label) {
	a := &c.a
	a.Cvttsd2si(r, x)
	a.Movsxd(R9, r)
	a.Op(Cmp, R9, r, true)
	a.Jcc(CondNE, miss)
	a.Cvtsi2sd(3, r, true)
	a.SSEOp(UcomiSD, 3, x)
	a.Jcc(CondNE, miss)
	a.Jcc(CondP, miss)
}

// addProp is add_prop's R[A].name += R[B], and add_prop_imm's += SB, by
// site C, of an own number of the shape the site remembers: its word
// alone written. Anything else its handler's.
func (c *Compiler) addProp(pc int, w bytecode.RInstr, imm bool) bool {
	a := &c.a
	l := c.l
	C := int(w.C())
	if C >= c.t.ICSites || c.cache.find(w.A()) >= 0 {
		return false
	}
	c.room(1)
	miss := c.miss(pc, w)
	var xb XReg = 1
	if !imm {
		xb = c.num(w.B(), miss)
	}
	c.object(w.A(), miss)
	c.icEntry(C)
	a.Load(R8, RCX, l.CacheOwnShape)
	a.CmpMem(R8, RSI, l.ObjShape, true)
	a.Jcc(CondNE, miss)
	a.LoadS32(RDX, RCX, l.CacheIdx)
	a.ShiftImm(Shl, RDX, 4, true)
	a.AddMem(RDX, RSI, l.ObjValp)
	if imm {
		a.MovImm(RAX, uint64(int64(w.SB())))
		a.Cvtsi2sd(1, RAX, true)
	}
	c.numberAdd(RDX, xb, miss)
	c.stats.Owned++
	return true
}

// numberAdd adds the number in x to the number at [r], canonical where a
// NaN, going to miss where [r] holds no number.
func (c *Compiler) numberAdd(r Reg, x XReg, miss Label) {
	a := &c.a
	a.Load(R9, r, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, miss)
	a.MovQToX(0, R9)
	a.SSEOp(AddSD, 0, x)
	done := a.NewLabel()
	a.SSEOp(UcomiSD, 0, 0)
	c.jccNear(CondNP, done)
	a.LoadSD(0, RDI, c.l.CtxNaN)
	a.Bind(done)
	a.StoreSD(r, 0, 0)
}

// addIndex is a statement's update of a dense array's element holding a
// number, by a number: add_index's R[A][R[B]] += R[C], add_index_k's
// R[A][C] += R[B] and add_index_imm's R[A][R[B]] += SC, the element's
// word alone written. Anything else its handler's.
func (c *Compiler) addIndex(pc int, w bytecode.RInstr, op bytecode.ROp) bool {
	a := &c.a
	l := c.l
	A := w.A()
	if c.cache.find(A) >= 0 {
		return false
	}
	c.room(2)
	miss := c.miss(pc, w)
	var xv, xk XReg = 1, 0
	switch op {
	case bytecode.RAddIndex:
		xk = c.num(w.B(), miss)
		xv = c.num(w.C(), miss)
	case bytecode.RAddIndexK:
		xv = c.num(w.B(), miss)
	case bytecode.RAddIndexI:
		xk = c.num(w.B(), miss)
		a.MovImm(RAX, uint64(int64(w.SC())))
		a.Cvtsi2sd(1, RAX, true)
	}
	c.object(A, miss)
	if op == bytecode.RAddIndexK {
		a.MovImm(RCX, uint64(w.C()))
	} else {
		c.index(RCX, xk, miss)
	}
	a.LoadU16(RDX, RSI, l.ObjFlags)
	a.OpImm(And, RDX, int32(l.FlagMapped|l.FlagShared|l.FlagExt), false)
	a.OpImm(Cmp, RDX, int32(l.FlagExt), false)
	a.Jcc(CondNE, miss)
	a.CmpMem(RCX, RSI, l.ObjSize+8, true)
	a.Jcc(CondAE, miss)
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, RSI, l.ObjSize)
	c.numberAdd(RCX, xv, miss)
	c.stats.Owned++
	return true
}

// charCodeAt is char_code_at's s.charCodeAt(i) of a flat string, the
// method String.prototype's entry of the realm's cache of primitives'
// properties holds for the site's key the built-in itself, not bound, and
// i, register X, a number: the code unit at i, NaN as 0, truncated, or
// NaN past the string. A rope, the code units of a string not ASCII not
// made yet, anything else its handler's.
func (c *Compiler) charCodeAt(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	C := int(w.C())
	A, B, X := w.A(), w.B(), uint16(w.X())
	var key uint32
	if C < c.t.ICSites {
		key, _ = c.siteKey(C)
	}
	if key == 0 || l.PrimSize == 0 || c.cache.find(B) >= 0 {
		return false
	}
	c.room(1)
	miss := c.miss(pc, w)
	xi := c.num(X, miss)
	// The string.
	a.Load(R9, R12, slotOff(B))
	a.MovRR(RCX, R9)
	a.Op(Xor, RCX, R10, true)
	a.ShiftImm(Shr, RCX, 16, true)
	a.Jcc(CondNE, miss)
	a.MovZX8(RCX, R9)
	a.OpImm(Cmp, RCX, int32(l.KindString), false)
	a.Jcc(CondNE, miss)
	a.Load(RSI, R12, slotOff(B)+8)
	// The method: String.prototype's entry for the key, of this
	// prototype and its shape, the built-in.
	a.Load(RDX, RDI, l.CtxRT)
	a.Load(RDX, RDX, l.RtRealm)
	a.Load(R8, RDI, l.CtxProtoStr)
	a.LoadIdx(R8, RDX, R8, 1, 0)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, miss)
	a.MovImm(RCX, uint64(int64(key&63)*int64(l.PrimSize)))
	a.AddMem(RCX, RDI, l.CtxPrimProps)
	a.Op(Add, RCX, RDX, true)
	a.LoadU32(R9, RCX, l.PrimKey)
	a.OpImm(Cmp, R9, int32(key), false)
	a.Jcc(CondNE, miss)
	a.CmpMem(R8, RCX, l.PrimProto, true)
	a.Jcc(CondNE, miss)
	a.Load(R9, RCX, l.PrimShape)
	a.CmpMem(R9, R8, l.ObjShape, true)
	a.Jcc(CondNE, miss)
	a.LoadS32(R9, RCX, l.PrimIdx)
	a.ShiftImm(Shl, R9, 4, true)
	a.AddMem(R9, R8, l.ObjValp)
	a.Load(RCX, R9, 0)
	a.CmpMem(RCX, RDI, l.CtxObjBits, true)
	a.Jcc(CondNE, miss)
	a.Load(R9, R9, 8)
	a.LoadU16(RDX, R9, l.ObjFlags)
	a.OpImm(And, RDX, int32(l.FlagHasData), false)
	a.Jcc(CondE, miss)
	a.Load(RDX, R9, l.ObjExtData)
	a.CmpMem(RDX, RDI, l.CtxFuncType, true)
	a.Jcc(CondNE, miss)
	a.Load(R9, R9, l.ObjExtData+8)
	a.LoadU8(RDX, R9, l.FDElemOp)
	a.OpImm(Cmp, RDX, int32(l.ElemStrCharCodeAt), false)
	a.Jcc(CondNE, miss)
	a.LoadU8(RDX, R9, l.FDBound)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, miss)
	// The position, NaN as 0, truncated: below the length, or NaN.
	idx, wide, have, nan, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.SSEOp(MovAPD, 0, xi)
	a.SSEOp(UcomiSD, 0, 0)
	a.Jcc(CondNP, idx)
	a.SSEOp(XorPD, 0, 0)
	a.Bind(idx)
	a.Cvttsd2si(RCX, 0)
	a.CmpMem(RCX, RSI, l.StrLen, true)
	a.Jcc(CondAE, nan)
	a.CmpMemImm8(RSI, l.StrLeft, 0)
	a.Jcc(CondNE, miss)
	a.LoadU8(RDX, RSI, l.StrASCII)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, wide)
	a.Load(RDX, RSI, l.StrS)
	a.LeaIdx(RDX, RDX, RCX, 1, 0)
	a.LoadU8(RCX, RDX, 0)
	a.Bind(have)
	a.Cvtsi2sd(0, RCX, true)
	a.Bind(done)
	xa := c.defCanon(A, true)
	a.SSEOp(MovAPD, xa, 0)
	c.laterK(coldItem{f: ckCharCodeWide, l: labs(wide, miss, have, nan, done)})
	c.stats.Owned++
	return true
}

// iterNext is iter_next of a for-of's cursor over a dense array by the
// intrinsic iterator: its next element but a hole to R[A], the cursor's
// index stepped; past the end of an array of no sparse elements, the
// cursor done and the jump by SC taken, as the handler leaves it. A
// generator's cursor, anything else, its handler's.
func (c *Compiler) iterNext(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	A, B := w.A(), w.B()
	t := pc + 1 + int(w.SC())
	if c.cache.find(B) >= 0 || t <= pc || t >= len(c.t.Code) {
		return false
	}
	miss := c.miss(pc, w)
	c.flush()
	c.object(B, miss)
	a.LoadU8(RCX, RSI, l.ObjClass)
	a.OpImm(Cmp, RCX, int32(l.ClassCursor), false)
	a.Jcc(CondNE, miss)
	a.LoadU8(RCX, RSI, l.ItDone)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, miss)
	a.Load(R8, RSI, l.ItArr)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, miss)
	a.Load(RCX, RSI, l.ItIdx)
	a.LoadU16(RDX, R8, l.ObjFlags)
	a.OpImm(And, RDX, int32(l.FlagExt|l.FlagSparse), false)
	a.OpImm(Cmp, RDX, int32(l.FlagExt), false)
	a.Jcc(CondNE, miss)
	end := a.NewLabel()
	a.CmpMem(RCX, R8, l.ObjSize+8, true)
	a.Jcc(CondAE, end)
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, R8, l.ObjSize)
	a.Load(R9, RCX, 0)
	a.MovImm(RDX, l.HoleWord)
	a.Op(Cmp, R9, RDX, true)
	a.Jcc(CondE, miss)
	a.IncMem(RSI, l.ItIdx)
	c.cache.drop(A)
	c.storeValue(A, 8, RCX)
	c.laterK(coldItem{f: ckStepEnd, l: labs(end), pc: int32(t)})
	c.stats.Owned++
	return true
}

// cmpUpval is a compare-and-branch of R[A] with upvalue B, two numbers;
// anything else its handler's. Its operands have no lattice.
func (c *Compiler) cmpUpval(pc int, w bytecode.RInstr, cond bcond) bool {
	a := &c.a
	c.room(1)
	// The block's slots written back before the upvalue is read: a pointer
	// word's clearing while the collector marks keeps the registers the
	// cache holds alone (barrierRoutine), and X1, the upvalue's, is none.
	// A miss then has nothing to write back.
	c.flush()
	miss := c.miss(pc, w)
	if c.goCompareOK(w) {
		// What is no number Go's comparison's (compare.go).
		miss = c.goCompareMiss(pc, w)
	}
	xa := c.num(w.A(), miss)
	c.upvalAddr(uint32(w.B()), miss)
	a.Load(R9, RSI, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, miss)
	a.MovQToX(1, R9)
	a.SSEOp(UcomiSD, 1, xa)
	c.jump(pc, w, pc+1+int(w.SC()), cond)
	c.cache.reset()
	c.stats.Owned++
	return true
}

// postStep is post_inc or post_dec of a number: R[A] = R[B], then R[B] =
// R[A] + 1 or - 1. Anything else its handler's.
func (c *Compiler) postStep(pc int, w bytecode.RInstr, inc bool) bool {
	if c.notNumbers(pc) {
		return false
	}
	a := &c.a
	A, B := w.A(), w.B()
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(B, miss)
	c.latticeGuard1(pc, c.l.LatticeInt32|c.l.LatticeNumber, xb, false)
	canon := c.canon(B)
	a.MovImm(RAX, 1)
	a.Cvtsi2sd(1, RAX, true)
	a.SSEOp(MovAPD, 0, xb)
	if inc {
		a.SSEOp(AddSD, 0, 1)
	} else {
		a.SSEOp(SubSD, 0, 1)
	}
	a.SSEOp(MovAPD, 2, xb)
	// A sum with one keeps a canonical NaN.
	xa := c.defCanon(A, canon)
	a.SSEOp(MovAPD, xa, 2)
	xb = c.defCanon(B, canon)
	a.SSEOp(MovAPD, xb, 0)
	c.stats.Owned++
	return true
}

// arithInt32 is add_i32's, sub_i32's and add_imm_i32's ToInt32 of the
// sum or difference of two numbers, or of one and SC where imm; anything
// else its handler's.
func (c *Compiler) arithInt32(pc int, w bytecode.RInstr, op fop, imm bool) bool {
	if c.notNumbers(pc) {
		return false
	}
	a := &c.a
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	var xc XReg = 1
	if imm {
		c.latticeGuard1(pc, c.l.LatticeInt32, xb, true)
		a.MovImm(RAX, uint64(int64(w.SC())))
		a.Cvtsi2sd(1, RAX, true)
	} else {
		xc = c.num(w.C(), miss)
		c.latticeGuard2(pc, c.l.LatticeInt32|c.l.LatticeNumber, xb, xc)
	}
	a.SSEOp(MovAPD, 0, xb)
	a.SSEOp(op.sse(), 0, xc)
	c.toInt32(RAX, 0)
	xa := c.defCanon(w.A(), true)
	a.Cvtsi2sd(xa, RAX, false)
	c.stats.Owned++
	return true
}

// latticeGuard1 records x0's kind (and an int32 immediate where imm) when
// pc's lattice byte has none of bits yet; the common already-recorded check
// stays inline without constructing a slice.
func (c *Compiler) latticeGuard1(pc int, bits uint8, x0 XReg, imm bool) {
	if c.latticeSet(pc, bits) {
		return
	}
	c.emitLatticeGuard(pc, bits, x0, 0, 1, imm)
}

// latticeGuard2 records x0 and x1's kinds when pc's lattice byte has none of
// bits yet.
func (c *Compiler) latticeGuard2(pc int, bits uint8, x0, x1 XReg) {
	if c.latticeSet(pc, bits) {
		return
	}
	c.emitLatticeGuard(pc, bits, x0, x1, 2, false)
}

// emitLatticeGuard emits the lattice test and queues ckLearn out of line.
//
//go:noinline
func (c *Compiler) emitLatticeGuard(pc int, bits uint8, x0, x1 XReg, n uint64, imm bool) {
	a := &c.a
	l0 := a.NewLabels(2)
	learn, back := l0, l0+1
	c.latticeAt(RCX, pc)
	a.TestMem8(RCX, 0, bits)
	a.Jcc(CondE, learn)
	a.Bind(back)
	k := coldItem{
		f: ckLearn,
		l: [5]int32{int32(learn), int32(back), int32(c.learnRoutine(x0)), -1},
		n: n,
	}
	if n == 2 {
		k.l[3] = int32(c.learnRoutine(x1))
	}
	if imm {
		k.r[0] = 1
	}
	c.laterK(k)
}

// layLearn is latticeGuard's learning: the routines k.lab(2:2+k.n) of the
// numbers' kinds, and the immediate's, an int32's, where k.r[0]; on at
// k.lab(1).
func (c *Compiler) layLearn(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	n := int(k.n)
	if k.r[0] == 0 && n > 0 {
		for i := range n - 1 {
			next := a.NewLabel()
			to := k.lab(2 + i)
			if id := c.routineOf(to); id >= 0 {
				if off, ok := c.ctxRoutine(id); ok {
					a.EmitStubLink(next, off)
					a.Bind(next)
					continue
				}
			}
			a.LeaLabel(R14, next)
			c.jmpTo(to)
			a.Bind(next)
		}
		to := k.lab(2 + n - 1)
		if id := c.routineOf(to); id >= 0 {
			if off, ok := c.ctxRoutine(id); ok {
				a.EmitStubLink(k.lab(1), off)
				return
			}
		}
		a.LeaLabel(R14, k.lab(1))
		c.jmpTo(to)
		return
	}
	for i := range n {
		next := a.NewLabel()
		to := k.lab(2 + i)
		if id := c.routineOf(to); id >= 0 {
			if off, ok := c.ctxRoutine(id); ok {
				a.EmitStubLink(next, off)
				a.Bind(next)
				continue
			}
		}
		a.LeaLabel(R14, next)
		c.jmpTo(to)
		a.Bind(next)
	}
	if k.r[0] != 0 {
		// The immediate's kind, an int32's, where the byte lacks it.
		a.LoadU8(R8, RCX, 0)
		a.OpImm(Or, R8, int32(c.l.LatticeInt32), false)
		a.Store8(RCX, 0, R8)
	}
	a.Jmp(k.lab(1))
}

// learnRoutine is the compile's shared learning of the number in x, for
// the lattice byte at RCX, as the feedback dispatcher learns it: where the
// byte has no number's bit yet, x's kind, an int32's or a double's, added
// to it; on at R14. It uses R8, R9, RSI and X3.
func (c *Compiler) learnRoutine(x XReg) Label {
	i := int(x - cacheRegs[0])
	if c.learns[i] >= 0 {
		return c.learns[i]
	}
	if c.sharedRoutine(&c.learns[i], rLearn+i) {
		return c.learns[i]
	}
	a := &c.a
	r := a.NewLabel()
	c.learns[i] = r
	c.laterK(coldItem{f: ckLearnRoutine, l: labs(r), x: x})
	return r
}

// arith is R[A] = R[B] op R[C], op SC, or op 1, of numbers: held in
// registers, a slot that is no number its handler's.
func (c *Compiler) arith(pc int, w bytecode.RInstr, op fop, operand int) bool {
	if c.notNumbers(pc) {
		return false
	}
	bits := c.l.LatticeInt32 | c.l.LatticeNumber
	if operand == 1 {
		bits = c.l.LatticeInt32
	}
	a := &c.a
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	var xc XReg = 1
	if operand == 0 {
		xc = c.num(w.C(), miss)
		c.latticeGuard2(pc, bits, xb, xc)
	} else {
		c.latticeGuard1(pc, bits, xb, operand == 1)
	}
	switch operand {
	case 0:
	case 1:
		a.MovImm(RAX, uint64(int64(w.SC())))
		a.Cvtsi2sd(1, RAX, true)
	case 2:
		a.MovImm(RAX, 1)
		a.Cvtsi2sd(1, RAX, true)
	}
	// A sum with an immediate keeps a canonical NaN; a product with one,
	// or an operation of two registers, may make the processor's.
	xa := c.defCanon(w.A(), operand != 0 && op != fMul && c.canon(w.B()))
	// Through X0, which the next template's conversion of an immediate
	// into it (cvtsi2sd, which keeps the rest of the register) then
	// depends on rather than on X0's value from the loop's turn before:
	// a sum written straight to its register made loop_sum's chain of
	// dependences a turn long, a third slower.
	a.EmitArith(op.sse(), xa, xb, xc)
	c.stats.Owned++
	return true
}

// negate is R[A] = -R[B] of a number held in a register: its sign bit
// flipped. What is no number its handler's.
func (c *Compiler) negate(pc int, w bytecode.RInstr) bool {
	if c.notNumbers(pc) {
		return false
	}
	a := &c.a
	c.room(2)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	// Its operand's kind, as the feedback dispatcher records it: compiled
	// at a first run, a negation had recorded none, and code compiled from
	// the lattice met no number there -- Box2D's TimeOfImpact, its
	// callers' calls entering its baseline code, compiled four times more.
	c.latticeGuard1(pc, c.l.LatticeInt32|c.l.LatticeNumber, xb, false)
	a.MovImm(RAX, 1<<63)
	a.MovQToX(1, RAX)
	a.SSEOp(MovAPD, 0, xb)
	a.SSEOp(XorPD, 0, 1)
	xa := c.defCanon(w.A(), false)
	a.SSEOp(MovAPD, xa, 0)
	c.stats.Owned++
	return true
}

// bitwise is R[A] = R[B] op R[C], or op SC, of numbers held in
// registers, each made an int32 (toInt32). The result, an int32 or, of
// >>>, a uint32, held as a number.
func (c *Compiler) bitwise(pc int, w bytecode.RInstr, k bitOp) bool {
	if c.notNumbers(pc) {
		return false
	}
	a := &c.a
	bits := c.l.LatticeInt32 | c.l.LatticeNumber
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	if k.imm {
		c.latticeGuard1(pc, bits, xb, true)
	} else {
		xc := c.num(w.C(), miss)
		c.latticeGuard2(pc, bits, xb, xc)
		c.toInt32(RCX, xc)
	}
	c.toInt32(RAX, xb)
	switch {
	case k.isShift && k.imm:
		a.ShiftImm(k.op.shift(), RAX, uint8(w.SC()&31), false)
	case k.isShift:
		a.ShiftCL(k.op.shift(), RAX, false)
	case k.imm:
		a.OpImm(k.op.alu(), RAX, w.SC(), false)
	default:
		a.Op(k.op.alu(), RAX, RCX, false)
	}
	xa := c.defCanon(w.A(), true)
	if k.unsigned {
		// The 32-bit operation cleared the upper half: a uint32.
		a.Cvtsi2sd(xa, RAX, true)
	} else {
		a.Cvtsi2sd(xa, RAX, false)
	}
	c.stats.Owned++
	return true
}

// nullJump is jnull or jnotnull, the jump taken where R[A] is null --
// or undefined, but where X's RNullStrict bit says === -- (when) or is
// not: a number held never is; an object that is == null (Annex B's
// [[IsHTMLDDA]]) its handler's.
func (c *Compiler) nullJump(pc int, w bytecode.RInstr, when bool) bool {
	a := &c.a
	l := c.l
	A := w.A()
	strict := w.X()&bytecode.RNullStrict != 0
	held := c.cache.find(A) >= 0
	var miss Label = -1
	if !held && !strict {
		miss = c.miss(pc, w)
	}
	c.flush()
	target := pc + 1 + int(w.SC())
	yes, no := a.NewLabel(), a.NewLabel()
	if !held {
		a.Load(R9, R12, slotOff(A))
		a.CmpMem(R9, RDI, l.CtxNull, true)
		c.jccNear(CondE, yes)
		if !strict {
			a.CmpMem(R9, RDI, l.CtxUndef, true)
			c.jccNear(CondE, yes)
			a.CmpMem(R9, RDI, l.CtxObjBits, true)
			c.jccNear(CondNE, no)
			a.Load(R8, R12, slotOff(A)+8)
			a.LoadU16(RCX, R8, l.ObjFlags)
			a.OpImm(And, RCX, int32(l.FlagHTMLDDA), false)
			a.Jcc(CondNE, miss)
		}
		c.jmpNear(no)
	} else {
		c.jmpNear(no)
	}
	if when {
		a.Bind(yes)
		c.jump(pc, w, target, bcAlways)
		a.Bind(no)
	} else {
		a.Bind(no)
		c.jump(pc, w, target, bcAlways)
		a.Bind(yes)
	}
	c.cache.reset()
	c.stats.Owned++
	return true
}

// jumpTypeof is jtypeof: the jump taken where typeof R[A] is, or is not
// where X's RCmpTrue bit is clear, the type X names -- undefined, object,
// boolean, number, string or function; a symbol's and a BigInt's are the
// handler's -- as the handlers' typeIndex finds it: a number held is a
// number; an object that is == null or a proxy the handler's.
func (c *Compiler) jumpTypeof(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	t := w.X() &^ l.CmpTrue
	want := w.X()&l.CmpTrue != 0
	if t > 7 || t == 5 || t == 6 {
		return false
	}
	A := w.A()
	held := c.cache.find(A) >= 0
	var miss Label = -1
	if !held {
		miss = c.miss(pc, w)
	}
	c.flush()
	target := pc + 1 + int(w.SC())
	match, other, odd := a.NewLabel(), a.NewLabel(), a.NewLabel()
	if held {
		if t == 3 {
			a.Jmp(match)
		} else {
			a.Jmp(other)
		}
	} else {
		a.Load(R9, R12, slotOff(A))
		switch t {
		case 0:
			// undefined, or document.all's kind of object, whose typeof
			// is "undefined": the handler's.
			a.CmpMem(R9, RDI, l.CtxUndef, true)
			a.Jcc(CondE, match)
			a.CmpMem(R9, RDI, l.CtxObjBits, true)
			a.Jcc(CondNE, odd)
			a.Load(R8, R12, slotOff(A)+8)
			a.LoadU16(RDX, R8, l.ObjFlags)
			a.OpImm(And, RDX, int32(l.FlagHTMLDDA), false)
			a.Jcc(CondNE, miss)
			a.Jmp(other)
		case 2:
			a.CmpMem(R9, RDI, l.CtxTrue, true)
			a.Jcc(CondE, match)
			a.CmpMem(R9, RDI, l.CtxFalse, true)
			a.Jcc(CondE, match)
			a.Jmp(odd)
		case 3:
			a.Op(Cmp, R9, R10, true)
			a.Jcc(CondB, match)
			a.Jmp(other)
		case 4:
			a.Op(Cmp, R9, R10, true)
			a.Jcc(CondB, other)
			a.MovRR(RCX, R9)
			a.Op(Xor, RCX, R10, true)
			a.ShiftImm(Shr, RCX, 16, true)
			a.Jcc(CondNE, other)
			a.MovZX8(RCX, R9)
			a.OpImm(Cmp, RCX, int32(l.KindString), false)
			a.Jcc(CondE, match)
			a.Jmp(odd)
		case 1, 7:
			// An object: a function's where its data is one's, a
			// proxy's and one == null the handler's; else an object's.
			// null is an object's too.
			fn, plainObj := a.NewLabel(), a.NewLabel()
			if t == 1 {
				a.CmpMem(R9, RDI, l.CtxNull, true)
				a.Jcc(CondE, match)
			}
			a.CmpMem(R9, RDI, l.CtxObjBits, true)
			a.Jcc(CondNE, odd)
			a.Load(R8, R12, slotOff(A)+8)
			a.LoadU16(RDX, R8, l.ObjFlags)
			a.MovRR(RCX, RDX)
			a.OpImm(And, RCX, int32(l.FlagHTMLDDA), false)
			a.Jcc(CondNE, miss)
			a.OpImm(And, RDX, int32(l.FlagHasData), false)
			a.Jcc(CondE, plainObj)
			a.Load(RCX, R8, l.ObjExtData)
			a.CmpMem(RCX, RDI, l.CtxFuncType, true)
			a.Jcc(CondE, fn)
			a.CmpMem(RCX, RDI, l.CtxProxyType, true)
			a.Jcc(CondE, miss)
			a.Bind(plainObj)
			if t == 1 {
				a.Jmp(match)
				a.Bind(fn)
				a.Jmp(other)
			} else {
				a.Jmp(other)
				a.Bind(fn)
				a.Jmp(match)
			}
		}
	}
	if !held {
		// A value of no type typeof names -- an uninitialized binding's
		// -- the handler's.
		c.laterK(coldItem{f: ckTypeofOdd, l: labs(odd, other, miss)})
	} else {
		a.Bind(odd)
	}
	yes, no := match, other
	if !want {
		yes, no = other, match
	}
	a.Bind(yes)
	c.jump(pc, w, target, bcAlways)
	a.Bind(no)
	c.cache.reset()
	c.stats.Owned++
	return true
}

// loadConst is R[A] = Constants[BC]: a number held, any other Value
// copied from the template's constants, its pointer word stored as the
// handlers store one.
func (c *Compiler) loadConst(pc int, w bytecode.RInstr) bool {
	a := &c.a
	i := int(w.BC())
	if i >= c.t.Consts {
		return false
	}
	A := w.A()
	c.room(1)
	if n := c.t.ConstNumber; n != nil {
		if bits, ok := n(i); ok {
			x := c.defCanon(A, true)
			a.MovImm(RAX, bits)
			a.MovQToX(x, RAX)
			c.stats.Owned++
			return true
		}
	}
	c.cache.drop(A)
	if c.t.Shared {
		if c.loadConstSharedStamped(A, i) {
			c.stats.Owned++
			return true
		}
		c.ccElem(RCX, c.l.CCConsts, 16*uint64(i))
	} else {
		a.MovAddr(RCX, uint64(c.t.ConstsAddr)+16*uint64(i))
	}
	a.Load(R9, RCX, 0)
	c.storeValue(A, 8, RCX)
	c.stats.Owned++
	return true
}

// cmp is a compare-and-branch of numbers: A with B, or with the
// immediate SB, the jump taken on cond.
func (c *Compiler) cmp(pc int, w bytecode.RInstr, imm, swap bool, cond bcond) bool {
	if c.notNumbers(pc) {
		// A site that has met what is no number: Go's comparison, called
		// (compare.go).
		if !c.goCompareOK(w) {
			return false
		}
		c.endBlock()
		c.goCompare(pc, w, false)
		c.stats.Owned++
		return true
	}
	bits := c.l.LatticeInt32 | c.l.LatticeNumber
	if imm {
		bits = c.l.LatticeInt32
	}
	a := &c.a
	c.room(2)
	miss := c.miss(pc, w)
	xa := c.num(w.A(), miss)
	var xb XReg = 1
	if !imm {
		xb = c.num(w.B(), miss)
		c.latticeGuard2(pc, bits, xa, xb)
	} else {
		c.latticeGuard1(pc, bits, xa, true)
	}
	// The block ends at the branch: its slots written back, which the
	// compare's flags must follow, the registers kept for a loop's back
	// edge.
	c.flush()
	if imm {
		a.MovImm(RAX, uint64(int64(int16(w.B()))))
		a.Cvtsi2sd(1, RAX, true)
	}
	if swap {
		a.SSEOp(UcomiSD, xb, xa)
	} else {
		a.SSEOp(UcomiSD, xa, xb)
	}
	c.jump(pc, w, pc+1+int(w.SC()), cond)
	c.cache.reset()
	c.stats.Owned++
	return true
}

// jump is the branch of the instruction w at pc to target, on cond (or
// always), the frame written. A backward one spends a turn of the
// interrupt budget, R11, as the handlers' jumps do -- its end the
// handler's, which leaves the check to Go -- and its distance of the
// template's work for back edges, whose end ends the budget, as the
// feedback dispatcher's jumps do.
func (c *Compiler) jump(pc int, w bytecode.RInstr, target int, cond bcond) {
	c.jumpSpent(pc, w, target, cond, pc)
}

// jumpSpent is jump, the instruction at spent run by its handler where
// the budget is spent.
func (c *Compiler) jumpSpent(pc int, w bytecode.RInstr, target int, cond bcond, spentPC int) {
	a := &c.a
	if target < 0 || target >= len(c.t.Code) {
		// Never the case of verified code: the handler's.
		c.toHandler(pc, w)
		return
	}
	if !c.leader[target] {
		// A jump lands at the start of a block only, whose code holds no
		// register the jumping path may not: target lists every jump
		// the compiler owns.
		panic(fmt.Sprintf("baseline: %v at %d jumps to %d, no block's start", w.Op(), pc, target))
	}
	if target > pc {
		if cond == bcAlways {
			a.Jmp(c.pcLabel(target))
		} else {
			a.Jcc(cond.cc(), c.pcLabel(target))
		}
		return
	}
	// Backward: the budget's spending inline, past a jump over it where
	// the branch is not taken.
	skip := a.NewLabel()
	if cond != bcAlways {
		c.jccNear(cond.invert().cc(), skip)
	}
	spent, edgesEnd := a.NewLabel(), a.NewLabel()
	if c.countsEdges() {
		// The running template's work.
		a.Load(R9, RDI, c.l.CtxCC)
		a.AddMemImm(R9, c.l.CCEdges, int32(target-pc-1))
		a.Jcc(CondLE, edgesEnd)
	}
	a.OpImm(Sub, R11, 1, true)
	a.Jcc(CondLE, spent)
	a.Jmp(c.backTo(target))
	a.Bind(skip)
	c.laterK(coldItem{f: ckSpent, l: labs(edgesEnd, spent), pc: int32(spentPC)})
}

// laySpent is a backward jump's ways where its budget is spent, the
// instruction at k.pc run by its handler.
func (c *Compiler) laySpent(k *coldItem) {
	a := &c.a
	spentPC := int(k.pc)
	if c.countsEdges() {
		// The template's work for back edges spent: the interrupt budget
		// ended, as the feedback dispatcher's jumps end it, what was left of
		// it taken off the runtime's credit, and the jump the handler's, which
		// leaves the check to Go.
		a.Bind(k.lab(0))
		c.markUsed()
		a.Load(R9, RDI, c.l.CtxRT)
		a.OpImm(Sub, R11, 1, true)
		a.SubToMem(R9, c.l.RtEdgeCredit, R11)
		a.MovImm(R11, 1)
		c.toHandler(spentPC, c.t.Code[spentPC])
	}
	// The budget spent: the jump the handler's, the budget as it found
	// it.
	a.Bind(k.lab(1))
	c.markUsed()
	a.OpImm(Add, R11, 1, true)
	c.toHandler(spentPC, c.t.Code[spentPC])
}

// truth is jmp_true or jmp_false of a number, or of a boolean, the jump
// taken where R[A] is truthy (when) or falsy; any other value its
// handler's.
func (c *Compiler) truth(pc int, w bytecode.RInstr, when bool) bool {
	a := &c.a
	c.endBlock()
	l0 := a.NewLabels(2)
	slow, no := l0, l0+1
	if !c.truthStamped(w.A(), slow, no) {
		l1 := a.NewLabels(2)
		isNum, yes := l1, l1+1
		a.Load(R9, R12, slotOff(w.A()))
		a.Op(Cmp, R9, R10, true)
		c.jccNear(CondB, isNum)
		a.MovImm(R8, c.l.TrueWord)
		a.Op(Cmp, R9, R8, true)
		c.jccNear(CondE, yes)
		for _, falsy := range []uint64{c.l.FalseWord, c.l.UndefWord, c.l.NullWord} {
			a.MovImm(R8, falsy)
			a.Op(Cmp, R9, R8, true)
			c.jccNear(CondE, no)
		}
		a.Jmp(slow)
		a.Bind(isNum)
		// A number: truthy where neither zero nor NaN.
		a.MovQToX(0, R9)
		a.SSEOp(XorPD, 1, 1)
		a.SSEOp(UcomiSD, 0, 1)
		c.jccNear(CondP, no)
		c.jccNear(CondE, no)
		a.Bind(yes)
	}
	target := pc + 1 + int(int32(w.BC()))
	next := a.NewLabel()
	if when {
		c.jump(pc, w, target, bcAlways)
		a.Bind(no)
	} else {
		c.jmpNear(next)
		a.Bind(no)
		c.jump(pc, w, target, bcAlways)
	}
	a.Bind(next)
	c.laterK(coldItem{f: ckToHandler, l: [5]int32{int32(slow)}, pc: int32(pc), w: w})
	c.stats.Owned++
	return true
}

// layToHandler is k.lab(0): the instruction k.w at k.pc run by its handler.
func (c *Compiler) layToHandler(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.toHandler(int(k.pc), k.w)
}

// move is R[A] = R[B]: a number held in a register stays held, for A
// too; any other register's Value is copied in the frame, its pointer
// word stored as the handlers store one, and A's held number, if any,
// forgotten.
func (c *Compiler) move(pc int, w bytecode.RInstr) {
	a := &c.a
	A, B := w.A(), w.B()
	if A == B {
		return
	}
	c.room(1)
	if i := c.cache.find(B); i >= 0 {
		xb := c.cache.e[i].x
		xa := c.defCanon(A, c.cache.e[i].canon)
		a.SSEOp(MovAPD, xa, xb)
		return
	}
	c.cache.drop(A)
	if c.moveSlotStamped(A, B) {
		return
	}
	a.Load(R9, R12, slotOff(B))
	c.storeValue(A, slotOff(B)+8, R12)
	_ = pc
}

// storeValue stores a Value to register A in the frame: its number word
// in R9, its pointer word at [base+refOff], stored plainly while the
// collector does not mark and, where it differs from the frame's, by the
// barrier's routine while it does.
func (c *Compiler) storeValue(A uint16, refOff int32, base Reg) {
	c.a.Load(R8, base, refOff)
	c.storeNumPtr(A)
}

// storeNumPtr stores a Value to register A in the frame, its number word
// in R9 and its pointer word in R8, as storeValue stores one.
func (c *Compiler) storeNumPtr(A uint16) {
	a := &c.a
	l0 := a.NewLabels(2)
	marking, done := l0, l0+1
	baseOff := slotOff(A)
	if a.Sized {
		// The same bytes as the calls below, encoded at once
		// (segStoreNumPtrHot's, which the stamps copy).
		a.EmitStoreNumPtr(baseOff, marking, done)
	} else {
		a.Store(R12, baseOff, R9)
		TestMarking(a)
		a.Jcc(CondNE, marking)
		a.Store(R12, baseOff+8, R8)
		a.Bind(done)
	}
	c.stub(stub{kind: stubImm, at: int32(marking), back: int32(done), to: int32(c.slotStoreRoutine()), imm: uint64(baseOff + 8)})
}

// slotStoreRoutine is the compile's store of R8 at [R12+RAX], a frame
// slot's pointer word, while the collector marks, by the barrier's
// routine where it differs from the frame's; on at R14.
func (c *Compiler) slotStoreRoutine() Label {
	if c.slotStore >= 0 {
		return c.slotStore
	}
	if c.sharedRoutine(&c.slotStore, rSlotStore) {
		return c.slotStore
	}
	a := &c.a
	c.slotStore = a.NewLabel()
	barrier := c.barrierRoutine()
	c.laterK(coldItem{f: ckSlotStoreRoutine, l: labs(barrier)})
	return c.slotStore
}

// object puts in RSI the object register r holds, going to miss where
// it holds none.
func (c *Compiler) object(r uint16, miss Label) {
	a := &c.a
	a.Load(R9, R12, slotOff(r))
	a.CmpMem(R9, RDI, c.l.CtxObjBits, true)
	a.Jcc(CondNE, miss)
	a.Load(RSI, R12, slotOff(r)+8)
}

// icEntry puts in RCX the address of the site's cache entry C: R15 is
// the frame's first entry's.
func (c *Compiler) icEntry(C int) {
	a := &c.a
	off := int64(C) * int64(c.l.CacheSize)
	if DebugX&8 != 0 && c.t.ICAddr != 0 {
		// A debugging run's check that R15 is the template's.
		ok := a.NewLabel()
		a.MovAddr(RCX, uint64(c.t.ICAddr))
		a.Op(Cmp, RCX, R15, true)
		a.Jcc(CondE, ok)
		a.Ud2()
		a.Bind(ok)
	}
	a.Lea(RCX, R15, int32(off))
}

// globalSlot puts in RCX the address of the global slot site C remembers
// while the global epoch is the site's, as get_global's and set_global's
// handlers find it; anything else goes to miss.
func (c *Compiler) globalSlot(pc, C int, miss Label) {
	a := &c.a
	l := c.l
	if c.t.Shared {
		if c.cache.ep {
			a.Load(RCX, RDI, l.CtxFV)
			a.Load(RSI, RDI, l.CtxEpochNext)
			a.CmpMem(RSI, RCX, int32(8*C), true)
			if !c.cache.epLoop && int32(pc) >= c.cache.epLast {
				c.cache.ep = false
			}
		} else if last := c.lastGlobalInBlock(pc); last > pc {
			// Hold epochs across the remaining global ops in this block;
			// epochsHold leaves RSI = globalEpoch+1 and RCX = CCEpochs.
			c.epochsHold()
			c.cache.epLast = int32(last)
			a.CmpMem(RSI, RCX, int32(8*C), true)
		} else {
			// Last (or only) global op in this block: check directly without
			// setting cache.ep so subsequent instructions need no entry stubs.
			a.Load(RSI, RDI, l.CtxEpoch)
			a.Load(RSI, RSI, 0)
			a.OpImm(Add, RSI, 1, true)
			a.Load(RCX, RDI, l.CtxCC)
			a.Load(RCX, RCX, l.CCEpochs)
			a.CmpMem(RSI, RCX, int32(8*C), true)
		}
	} else {
		a.Load(RSI, RDI, l.CtxEpoch)
		a.Load(RSI, RSI, 0)
		a.OpImm(Add, RSI, 1, true)
		a.MovAddr(RCX, uint64(c.t.EpochsAddr)+8*uint64(C))
		a.CmpMem(RSI, RCX, 0, true)
	}
	a.Jcc(CondNE, miss)
	c.icEntry(C)
	a.Load(RSI, RCX, l.CacheP1)
	a.LoadS32(RCX, RCX, l.CacheIdx)
	a.LoadU32(R8, RSI, l.ObjValn)
	a.Op(Cmp, RCX, R8, true)
	a.Jcc(CondAE, miss)
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, RSI, l.ObjValp)
}

// setGlobal is set_global, the global Names[B] = R[A] by site C: the
// slot the site remembers while the global epoch is its written, its
// pointer word as the handlers store one. Anything else its handler's.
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
	c.a.MovRR(RAX, RCX)
	c.storeAt()
	c.stats.Owned++
	return true
}

// getGlobal is R[A] = a global's value, by the site's cache entry C
// while the global epoch is the one the site remembers: the global
// object's slot the entry names, within its values. Anything else its
// handler's, which fills the entry.
func (c *Compiler) getGlobal(pc int, w bytecode.RInstr) bool {
	a := &c.a
	C := int(w.C())
	if C >= c.t.ICSites || C >= c.t.Epochs {
		return false
	}
	A := w.A()
	miss := c.miss(pc, w)
	if c.t.Shared {
		if c.getGlobalSharedStamped(pc, A, C, miss) {
			c.stats.Owned++
			return true
		}
	} else if c.getGlobalStamped(A, C, miss) {
		c.stats.Owned++
		return true
	}
	c.globalSlot(pc, C, miss)
	a.Load(R9, RCX, 0)
	c.cache.drop(A)
	c.storeValue(A, 8, RCX)
	c.stats.Owned++
	return true
}

// getProp is R[A] = R[B].name of an own data property, by the site's
// cache entry read at its fixed address: the object's shape its own shape
// and the value at its slot. Any other case -- not an object, another
// shape, a prototype's, a getter -- the handler's, which fills the entry.
func (c *Compiler) getProp(pc int, w bytecode.RInstr) bool {
	a := &c.a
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
	a.Load(R9, R8, 0)
	c.cache.drop(A)
	c.storeValue(A, 8, R8)
	c.stats.Owned++
	return true
}

// valueOf puts register r's Value's words in R9 (number) and R8
// (pointer): a held number's from its register, any other's from the
// frame.
func (c *Compiler) valueOf(r uint16) {
	a := &c.a
	if i := c.cache.find(r); i >= 0 {
		x := c.cache.e[i].x
		nan, done := a.NewLabel(), a.NewLabel()
		a.SSEOp(UcomiSD, x, x)
		a.Jcc(CondP, nan)
		a.MovQFromX(R9, x)
		a.Bind(done)
		a.Op(Xor, R8, R8, false)
		c.laterK(coldItem{f: ckNaNWord, l: labs(nan, done)})
		return
	}
	a.Load(R9, R12, slotOff(r))
	a.Load(R8, R12, slotOff(r)+8)
}

// storeAt stores the Value in R9 and R8 at [RAX]: its pointer word as the
// handlers store one.
func (c *Compiler) storeAt() {
	a := &c.a
	l0 := a.NewLabels(2)
	marking, done := l0, l0+1
	a.Store(RAX, 0, R9)
	TestMarking(a)
	a.Jcc(CondNE, marking)
	a.Store(RAX, 8, R8)
	a.Bind(done)
	c.stub(stub{kind: stubStoreAt, at: int32(marking), back: int32(done), to: int32(c.barrierRoutine())})
}

// upvalAddr puts in RSI the address of the Value of the frame closure's
// upvalue idx, going to miss past the closure's upvalues.
func (c *Compiler) upvalAddr(idx uint32, miss Label) {
	a := &c.a
	l := c.l
	a.Load(RSI, RDI, l.CtxCl)
	if idx < 128 {
		// The upvalues' count past idx.
		a.CmpMemImm8(RSI, l.ClUpvals+8, int8(idx))
		a.Jcc(CondLE, miss)
	} else {
		a.MovImm(RCX, uint64(idx))
		a.CmpMem(RCX, RSI, l.ClUpvals+8, true)
		a.Jcc(CondAE, miss)
	}
	a.Load(RSI, RSI, l.ClUpvals)
	a.Load(RSI, RSI, int32(idx)*8)
	a.Load(RSI, RSI, 0)
}

// getUpval is R[A] = upvalue BC, copied to the frame.
func (c *Compiler) getUpval(pc int, w bytecode.RInstr) bool {
	a := &c.a
	miss := c.miss(pc, w)
	A := w.A()
	if c.getUpvalStamped(A, w.BC(), miss) {
		c.stats.Owned++
		return true
	}
	c.upvalAddr(w.BC(), miss)
	a.Load(R9, RSI, 0)
	c.cache.drop(A)
	c.storeValue(A, 8, RSI)
	c.stats.Owned++
	return true
}

// setUpval is upvalue BC = R[A].
func (c *Compiler) setUpval(pc int, w bytecode.RInstr) bool {
	a := &c.a
	miss := c.miss(pc, w)
	c.upvalAddr(w.BC(), miss)
	c.valueOf(w.A())
	a.MovRR(RAX, RSI)
	c.storeAt()
	c.stats.Owned++
	return true
}

// setProp is R[A].name = R[B] by the site's cache entry read at its
// fixed address: an own data property's, of the entry's own shape or of
// one of its polymorphic entries, or the addition the transition of any of
// them makes (setRoutine). Anything else -- a setter, another shape, no room --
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
	A := w.A()
	B := w.B()
	dict := c.dictKey(C)
	var hx XReg
	held := false
	if i := c.cache.find(B); i >= 0 {
		hx, held = c.cache.e[i].x, true
	}
	store, other, after := a.NewLabel(), a.NewLabel(), a.NewLabel()
	if dict == 0 && !held {
		// The own entry's code by its stamp (segSetPropOwn), with the
		// cold piece and the stub the path below adds, in its order.
		if marking, done, ok := c.setPropOwnStamped(A, B, C, miss, other, store, after); ok {
			routine := c.setRoutine()
			if key != l.AtomLength && !mega {
				c.laterK(coldItem{f: ckRoutine2, l: labs(other, store, miss, routine)})
			} else {
				c.setPropOther(other, store, miss, goMiss, after, routine, B, hx, held, key, mega)
			}
			c.stub(stub{kind: stubStoreAt, at: int32(marking), back: int32(done), to: int32(c.barrierRoutine())})
			c.stats.Owned++
			return true
		}
	}
	c.object(A, miss)
	c.icEntry(C)
	if dict != 0 {
		// The entry for dictionary objects: the slot found by the
		// routine as the handlers' write finds it; an object it does not
		// answer, the shared lookup's.
		a.MovImm(RDX, uint64(dict))
		a.LeaLabel(R14, store)
		a.LeaLabel(RAX, other)
		c.jmpTo(c.dictWriteRoutine())
	} else {
		a.Load(R8, RCX, l.CacheOwnShape)
		a.CmpMem(R8, RSI, l.ObjShape, true)
		a.Jcc(CondNE, other)
		a.LoadS32(RAX, RCX, l.CacheIdx)
		a.ShiftImm(Shl, RAX, 4, true)
		a.AddMem(RAX, RSI, l.ObjValp)
	}
	a.Bind(store)
	routine := c.setRoutine()
	if dict != 0 || key != l.AtomLength && !mega {
		c.laterK(coldItem{f: ckRoutine2, l: labs(other, store, miss, routine)})
	} else {
		c.setPropOther(other, store, miss, goMiss, after, routine, B, hx, held, key, mega)
	}
	c.valueOf(B)
	c.storeAt()
	a.Bind(after)
	c.stats.Owned++
	return true
}

// dictWriteRoutine is the compile's write of a site's entry for
// dictionary objects (vm's dictShape), at RCX, for the object at RSI and
// the key in EDX, as the handlers' write at such an entry finds its slot
// (propread's OwnWrite): the object a dictionary object, its own plain
// writable data property, of a layout Go is not told of the writes of. On
// at R14 with the slot's address in RAX for the value's store; anything
// else on at RAX as it came, with the entry's address in RCX again. It
// uses RDX, R8 and R9, and the scratch's words CtxScrSite, CtxScrMiss and
// the one IndexFind keeps the key in.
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
	e := c.propsAMD64(none)
	done := func() { a.JmpReg(R14) }
	a.Bind(c.dictW)
	c.layDictWrite(&e, indexed, none, done)
}

// layDictWrite is dictWriteRoutine's body, the key in EDX.
func (c *Compiler) layDictWrite(e *propread.AMD64, indexed, none Label, done func()) {
	a := &c.a
	l := c.l
	a.Store(RDI, l.CtxScrSite, RCX)
	a.Store(RDI, l.CtxScrMiss, RAX)
	e.DictObject(RCX)
	a.MovRR(RCX, RDX)
	e.OwnWrite(indexed, none, done)
	e.OwnWriteIndexed(indexed, none, done)
	a.Bind(none)
	a.Load(RCX, RDI, l.CtxScrSite)
	a.Load(RAX, RDI, l.CtxScrMiss)
	a.JmpReg(RAX)
}

// dictWriteMissRoutine is setRoutine's miss: where the site's entry at
// RCX is the one for dictionary objects -- a site that met them after its
// code was compiled -- the write dictWriteRoutine makes, the key found
// from the entry's place (siteKeyOf); anything else on at RAX, a miss.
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
	e := c.propsAMD64(none)
	a.Bind(c.dictWMiss)
	c.isDictEntry(miss)
	c.siteKeyOf(RDX)
	c.layDictWrite(&e, indexed, none, func() { a.JmpReg(R14) })
	a.Bind(miss)
	a.JmpReg(RAX)
}

// dictMissRoutine is protoRoutine's miss: where the site's entry at RCX
// is the one for dictionary objects -- a site that met them after its code
// was compiled -- the read dictRoutine makes, the key found from the
// entry's place (siteKeyOf), on at R14, protoRoutine's holder, with RSI
// the holder and RCX an entry of the slot's index: the context's scratch
// word CtxScrMiss, as an entry's index is read. Anything else on at RAX
// with the entry's address in RCX again.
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
	e := c.propsAMD64(none)
	// The slot at addr as the holder's index, in the scratch's word
	// the entry RCX is made to name.
	holder := func(addr Reg) func() {
		return func() {
			a.Load(R9, RSI, l.ObjValp)
			a.Op(Sub, addr, R9, true)
			a.ShiftImm(Shr, addr, 4, true)
			a.Store(RDI, l.CtxScrMiss, addr)
			a.Lea(RCX, RDI, l.CtxScrMiss-l.CacheIdx)
			a.JmpReg(R14)
		}
	}
	a.Bind(c.dictMiss)
	c.isDictEntry(miss)
	a.Store(RDI, l.CtxScrSite, RCX)
	c.siteKeyOf(RDX)
	e.DictObject(RCX)
	a.Load(R9, RCX, l.Props.CacheP1)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, own)
	e.DictProto(holder(R8))
	e.Own(own, indexed, holder(RCX))
	e.OwnIndexed(indexed, holder(RCX))
	a.Bind(none)
	a.Load(RCX, RDI, l.CtxScrSite)
	a.Bind(miss)
	a.JmpReg(RAX)
}

// isDictEntry goes to miss unless the site's entry at RCX is the one for
// dictionary objects (vm's dictShape). It uses R8.
func (c *Compiler) isDictEntry(miss Label) {
	a := &c.a
	l := c.l
	a.Load(R8, RCX, l.Props.CacheShape)
	a.CmpMem(R8, RDI, l.Props.CtxDictShape, true)
	a.Jcc(CondNE, miss)
}

// siteKeyOf puts in dst the key of the site whose entry is at RCX: its
// number, from its place past the frame's first entry's (R15, entryDiv),
// the register code's name of it, the closure code's atom of the name. It
// uses R9.
func (c *Compiler) siteKeyOf(dst Reg) {
	a := &c.a
	l := c.l
	shift, inv := entryDiv(l.CacheSize)
	a.MovRR(dst, RCX)
	a.Op(Sub, dst, R15, true)
	if shift > 0 {
		a.ShiftImm(Shr, dst, shift, true)
	}
	if inv != 1 {
		a.MovImm(R9, inv)
		a.Imul(dst, R9)
	}
	a.Load(R9, RDI, l.CtxRC)
	a.Load(R9, R9, l.RCSiteName)
	a.LeaIdx(R9, R9, dst, 4, 0)
	a.LoadU32(dst, R9, 0)
	a.Load(R9, RDI, l.CtxCC)
	a.Load(R9, R9, l.CCNames)
	a.LeaIdx(R9, R9, dst, 4, 0)
	a.LoadU32(dst, R9, 0)
}

// propsAMD64 is propread's emitter for the routines: a miss at fail, the
// site's entry kept in the scratch's word CtxScrSite.
func (c *Compiler) propsAMD64(fail Label) propread.AMD64 {
	l := c.l
	return propread.AMD64{A: &c.a, L: &l.Props, Fail: fail,
		SiteFrom: RDI, SiteOff: l.CtxScrSite,
		RealmFrom: RDI, RealmOff: [2]int32{l.CtxRT, l.RtRealm}}
}

// layDictHolder is readSlot's way from the shared lookup's holder at a
// site of the entry for dictionary objects (label 0): the slot's address
// in R8, from the entry's index, on at label 1.
func (c *Compiler) layDictHolder(k *coldItem) {
	a, l := &c.a, c.l
	a.Bind(k.lab(0))
	a.LoadS32(R8, RCX, l.CacheIdx)
	a.ShiftImm(Shl, R8, 4, true)
	a.AddMem(R8, RSI, l.ObjValp)
	a.Jmp(k.lab(1))
}

// setPropOther is a write's other case where the site writes an array's
// length or has met many shapes (setProp); the shared cache's miss is
// goMiss where it is not -1 (prop.go).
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

// setRoutine is the compile's way of a store whose object, at RSI, is
// not of the shape its site's entry, at RCX, holds its own property for:
// the slot of a polymorphic entry of its shape, or the addition the
// transition of the entry, or of a polymorphic one, makes as the
// handler's addTransition makes it -- the object of the entry's shape,
// extensible, with room for one more value, and nothing up the chain the
// entry found changed -- its count of values and its shape the
// transition's. On at R14 with the slot's address in RAX for the value's
// store; anything else on at RAX, a miss.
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
	barrier := c.barrierRoutine()
	c.laterK(coldItem{f: ckSetRoutine, l: labs(barrier)})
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
	a.MovImm(RAX, uint64(k))
	a.Cvtsi2sd(0, RAX, true)
	a.SSEOp(AddSD, 0, xa)
	xd := c.defCanon(w.A(), c.canon(w.A()))
	a.SSEOp(MovAPD, xd, 0)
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
		a.MovImm(RAX, uint64(int64(int16(w.B()))))
		a.Cvtsi2sd(1, RAX, true)
	}
	if swap {
		a.SSEOp(UcomiSD, xb, xd)
	} else {
		a.SSEOp(UcomiSD, xd, xb)
	}
	// The budget spent at a backward jump: the partner's, which has its
	// own handler compare and leave the check to Go, the step made.
	c.jumpSpent(pc, w, pc+1+int(w.SC()), cond, pc+1)
	c.cache.reset()
	a.Jmp(c.pcLabel(pc + 2))
	c.stats.Owned++
	return true
}

// literal is R[A] = undefined, null, true or false: its word, in the
// frame.
func (c *Compiler) literal(w bytecode.RInstr, word uint64) {
	a := &c.a
	A := w.A()
	c.cache.drop(A)
	// The context's word where it has it: seven bytes, not a 64-bit
	// immediate's ten.
	switch l := c.l; {
	case word == l.TrueWord && l.CtxTrue != 0:
		a.Load(R9, RDI, l.CtxTrue)
	case word == l.FalseWord && l.CtxFalse != 0:
		a.Load(R9, RDI, l.CtxFalse)
	case word == l.UndefWord && l.CtxUndef != 0:
		a.Load(R9, RDI, l.CtxUndef)
	case word == l.NullWord && l.CtxNull != 0:
		a.Load(R9, RDI, l.CtxNull)
	default:
		a.MovImm(R9, word)
	}
	a.Store(R12, slotOff(A), R9)
	clr, back := a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(R12, slotOff(A)+8, 0)
	a.Jcc(CondNE, clr)
	a.Bind(back)
	c.stub(stub{kind: stubLea, at: int32(clr), back: int32(back), to: int32(c.clearRoutine()), imm: uint64(uint32(slotOff(A) + 8))})
}

// equality is ==, !=, === or !== that branches, of two numbers -- equal
// where neither is NaN and they compare equal -- or of one Value and
// itself, equal however compared, or of two objects, equal where they
// are one; anything else its handler's. Against an immediate, a strict
// compare of what is no number is unequal.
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
			a.Load(R9, R12, slotOff(A))
			a.Op(Cmp, R9, R10, true)
			if loose {
				a.Jcc(CondAE, miss)
			} else {
				c.jccNear(CondAE, no)
			}
			a.MovQToX(0, R9)
		}
		var xb XReg = 1
		if imm {
			a.MovImm(RAX, uint64(int64(int16(B))))
			a.Cvtsi2sd(1, RAX, true)
		} else {
			xb = c.cache.e[ib].x
		}
		a.SSEOp(UcomiSD, xa, xb)
		c.jccNear(CondP, no)
		c.jccNear(CondNE, no)
		c.jmpNear(yes)
	} else if ia < 0 && ib < 0 && c.equalityStamped(loose, A, B, yes, no, miss) {
		// Stamped uncached equality path.
	} else {
		l1 := a.NewLabels(2)
		words, objs := l1, l1+1
		c.valueOf(A)
		a.MovRR(RDX, R9)
		a.MovRR(RSI, R8)
		c.valueOf(B)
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
		// The same Value: equal. Two objects: equal where one. Strictly,
		// two words that differ are two Values of different types or of
		// one held one way, a BigInt's, never equal.
		a.Op(Cmp, RDX, R9, true)
		if loose {
			a.Jcc(CondNE, miss)
		} else {
			c.jccNear(CondNE, no)
		}
		a.Op(Cmp, RSI, R8, true)
		c.jccNear(CondE, yes)
		a.CmpMem(RDX, RDI, c.l.CtxObjBits, true)
		c.jccNear(CondE, objs)
		if c.l.StrS == 0 && c.l.StrLeft == 0 {
			a.Jmp(miss)
		} else {
			// Two strings: their texts compared, where both are flat.
			a.MovRR(RCX, RDX)
			a.Op(Xor, RCX, R10, true)
			a.ShiftImm(Shr, RCX, 16, true)
			a.Jcc(CondNE, miss)
			a.MovZX8(RCX, RDX)
			a.OpImm(Cmp, RCX, int32(c.l.KindString), false)
			a.Jcc(CondNE, miss)
			a.LeaLabel(R14, yes)
			a.LeaLabel(RAX, no)
			a.LeaLabel(RCX, miss)
			c.jmpTo(c.strEqRoutine())
		}
		a.Bind(objs)
		c.jmpNear(no)
	}
	target := pc + 1 + int(w.SC())
	if eq {
		a.Bind(yes)
		c.jump(pc, w, target, bcAlways)
		a.Bind(no)
	} else {
		a.Bind(no)
		c.jump(pc, w, target, bcAlways)
		a.Bind(yes)
	}
	a.Bind(next)
	c.cache.reset()
	c.stats.Owned++
	return true
}

// strEqRoutine is the compile's comparison of the strings at RSI and R8,
// as the handlers' flatEq compares them: where both are flat and their
// lengths no more than the handlers' longest, their texts eight bytes at a
// time, on at R14 where equal and at RAX where not; anything else on at
// RCX, a miss. It uses RCX, RDX, R9 and the context's scratch.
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
	a.Load(R9, R12, slotOff(B))
	a.Load(R8, R12, slotOff(B)+8)
	a.CmpMem(R9, RDI, l.CtxObjBits, true)
	a.Jcc(CondNE, str)
	a.LoadU8(RCX, R8, l.ObjClass)
	a.OpImm(Cmp, RCX, int32(l.ClassArray), false)
	a.Jcc(CondNE, miss)
	a.LoadU16(RCX, R8, l.ObjFlags)
	a.OpImm(And, RCX, int32(l.FlagSparse|l.FlagExt), false)
	a.OpImm(Cmp, RCX, int32(l.FlagExt), false)
	a.Jcc(CondNE, miss)
	a.Load(RCX, R8, l.ObjSize+8)
	a.Bind(num)
	xa := c.defCanon(A, true)
	a.Cvtsi2sd(xa, RCX, true)
	c.laterK(coldItem{f: ckLengthStr, l: labs(str, miss, num)})
	c.stats.Owned++
	return true
}

// getIndex is R[A] = R[B][R[C]] of a dense array and a number index an
// element of it -- no hole -- copied to the frame; anything else its
// handler's. Owned where the read's element lattice has an array's bit,
// which the fast path would record. get_index_imm's index is the
// immediate C.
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
	a.Load(R9, R12, slotOff(B))
	a.CmpMem(R9, RDI, l.CtxObjBits, true)
	a.Jcc(CondNE, miss)
	a.Load(RSI, R12, slotOff(B)+8)
	if imm {
		// get_index_imm's index, the immediate C.
		a.MovImm(RCX, uint64(C))
	} else {
		c.index(RCX, xc, miss)
	}
	l0 := a.NewLabels(2)
	other, merge := l0, l0+1
	// A typed array's element: the compile's typed read, which records
	// the typed array in the site's element lattice as the dispatcher
	// does, on at merge with the element's number in R9 and RCX a zero
	// pointer word's address.
	// The site's one typed element type, where its lattice records one,
	// read in line; any other the routine's, the site's generic path.
	kind, inline := c.typedKind(pc, false)
	var zero Label = -1
	if inline {
		zero = c.zeroWords()
	}
	routine := c.typedRoutine()
	k := coldItem{f: ckIndexTyped, l: [5]int32{int32(other), int32(merge), int32(miss), int32(zero), int32(routine)}, b: kind << 1, pc: int32(pc)}
	if inline {
		k.b |= 1
	}
	c.laterK(k)
	// An Array's element, read in line (segGetIndexArr); an object of
	// another class to other, the typed read above.
	if !c.getIndexArrStamped(other, miss) {
		a.LoadU8(RDX, RSI, l.ObjClass)
		a.OpImm(Cmp, RDX, int32(l.ClassArray), false)
		a.Jcc(CondNE, other)
		a.LoadU16(RDX, RSI, l.ObjFlags)
		a.OpImm(And, RDX, int32(l.FlagMapped|l.FlagExt), false)
		a.OpImm(Cmp, RDX, int32(l.FlagExt), false)
		a.Jcc(CondNE, miss)
		a.CmpMem(RCX, RSI, l.ObjSize+8, true)
		a.Jcc(CondAE, miss)
		a.ShiftImm(Shl, RCX, 4, true)
		a.AddMem(RCX, RSI, l.ObjSize)
		a.Load(R9, RCX, 0)
		a.MovImm(RDX, l.HoleWord)
		a.Op(Cmp, R9, RDX, true)
		a.Jcc(CondE, miss)
	}
	if c.t.Lattice[pc]&l.ElemArray == 0 {
		// An Array read, recorded as the feedback dispatcher records it.
		ll := a.NewLabels(2)
		learn, back := ll, ll+1
		c.latticeAt(RDX, pc)
		a.TestMem8(RDX, 0, l.ElemArray)
		a.Jcc(CondE, learn)
		a.Bind(back)
		c.laterK(coldItem{f: ckIndexLearn, l: [5]int32{int32(learn), int32(back)}})
	}
	c.cache.drop(A)
	a.Bind(merge)
	c.storeValue(A, 8, RCX)
	c.stats.Owned++
	return true
}

// index puts in r the number in x where it is an integer of 32 bits
// unsigned, the index of an element; anything else goes to miss. It uses
// RDX and X3.
func (c *Compiler) index(r Reg, x XReg, miss Label) {
	a := &c.a
	a.Cvttsd2si(r, x)
	a.MovRR32(RDX, r)
	a.Op(Cmp, RDX, r, true)
	a.Jcc(CondNE, miss)
	a.Cvtsi2sd(3, r, true)
	a.SSEOp(UcomiSD, x, 3)
	a.Jcc(CondNE, miss)
	a.Jcc(CondP, miss)
}

// setIndex is R[A][R[B]] = R[C] of an object with dense elements of its
// own -- an array's, not a literal's shared ones, not mapped arguments --
// and a number index an element of it, no hole: any value stored, its
// pointer word as the handlers store one. Anything else its handler's.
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
	a.Load(R9, R12, slotOff(A))
	a.CmpMem(R9, RDI, l.CtxObjBits, true)
	a.Jcc(CondNE, miss)
	a.Load(RSI, R12, slotOff(A)+8)
	if imm {
		// set_index_imm's index, the immediate B.
		a.MovImm(RCX, uint64(B))
	} else {
		c.index(RCX, xb, miss)
	}
	l0 := a.NewLabels(5)
	other, done, past, store, hole := l0, l0+1, l0+2, l0+3, l0+4
	if pc < len(c.t.Lattice) && c.t.Lattice[pc]&l.ElemWroteTyped != 0 {
		// A site that has stored to typed arrays: theirs first, which
		// the elements' checks and the append's would only send on.
		a.LoadU8(RDX, RSI, l.ObjClass)
		a.OpImm(Cmp, RDX, int32(l.ClassTyped), false)
		a.Jcc(CondE, other)
	}
	if !c.setIndexArrStamped(other, past, hole) {
		a.LoadU16(RDX, RSI, l.ObjFlags)
		a.OpImm(And, RDX, int32(l.FlagMapped|l.FlagShared|l.FlagExt), false)
		a.OpImm(Cmp, RDX, int32(l.FlagExt), false)
		a.Jcc(CondNE, other)
		a.CmpMem(RCX, RSI, l.ObjSize+8, true)
		a.Jcc(CondAE, past)
		a.ShiftImm(Shl, RCX, 4, true)
		a.AddMem(RCX, RSI, l.ObjSize)
		a.MovImm(RDX, l.HoleWord)
		a.CmpMem(RDX, RCX, 0, true)
		a.Jcc(CondE, hole)
	}
	// A hole: filled where nothing on the array or its chain can see the
	// store, the compile's.
	c.laterK(coldItem{f: ckRoutine2, l: [5]int32{int32(hole), int32(store), int32(miss), int32(c.fillRoutine())}})
	a.Bind(store)
	c.valueOf(w.C())
	a.MovRR(RAX, RCX)
	c.storeAt()
	a.Bind(done)
	// Past the elements: an append at the length, the compile's; else,
	// as the handlers go on, a typed array's store.
	c.laterK(coldItem{f: ckRoutine2, l: [5]int32{int32(past), int32(store), int32(other), int32(c.appendRoutine())}})
	// A typed array's element: the compile's typed store of a number,
	// which records the kind in the site's write lattice as the feedback
	// dispatcher records it.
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
// array at RSI at its length, the index in RCX, as the handlers' append
// makes it: the array's own, extensible, of a writable length, dense, not
// a literal's shared elements, with room past its elements, and no index
// key on it or up its chain of ordinary objects and arrays of no elements.
// The length one past the index, and on at R14 with RCX the element's
// address; anything else on at RAX, a miss. It uses RDX, R8, R9 and X1.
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

// noIndexKeys goes to fail where the object in obj may have an index
// key: its layout's index says it has one, or, with no index, it has
// values. It uses RDX.
func (c *Compiler) noIndexKeys(obj Reg, fail Label) {
	a := &c.a
	l := c.l
	noIdx, fine := a.NewLabel(), a.NewLabel()
	a.Load(RDX, obj, l.ObjShape)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noIdx)
	a.Load(RDX, RDX, l.ShapeIndex)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noIdx)
	a.LoadU8(RDX, RDX, l.IdxIndexKeys)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, fail)
	a.Jmp(fine)
	a.Bind(noIdx)
	a.LoadU32(RDX, obj, l.ObjValn)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, fail)
	a.Bind(fine)
}

// arrayLength lays set_prop of an array's own length, the object in
// RSI, the value register B's, held in hx where held: an ordinary array
// of its own dense elements (no index key, its length writable, its
// storage not shared with a literal's) given a number that is a length
// no more than its own, its elements past the new length cleared, the
// last first, then the length, as the handlers truncate it; the same
// length writes nothing. Then on at done. Another class goes to other;
// anything else, a longer length, a value that is no length, to miss,
// before anything is written.
func (c *Compiler) arrayLength(B uint16, hx XReg, held bool, other, miss, done Label) {
	a := &c.a
	l := c.l
	loop, cleared, back := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadU8(R8, RSI, l.ObjClass)
	a.OpImm(Cmp, R8, int32(l.ClassArray), false)
	a.Jcc(CondNE, other)
	want := int32(l.FlagLengthWritable | l.FlagExt)
	a.LoadU16(R8, RSI, l.ObjFlags)
	a.OpImm(And, R8, want|int32(l.FlagSparse|l.FlagShared), false)
	a.OpImm(Cmp, R8, want, false)
	a.Jcc(CondNE, miss)
	if held {
		a.SSEOp(MovAPD, 1, hx)
	} else {
		a.Load(R9, R12, slotOff(B))
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, miss)
		a.MovQToX(1, R9)
	}
	// A number whose uint32 is itself, no more than the length.
	a.Cvttsd2si(R9, 1)
	a.MovRR32(R8, R9)
	a.Op(Cmp, R8, R9, true)
	a.Jcc(CondNE, miss)
	a.Cvtsi2sd(3, R9, true)
	a.SSEOp(UcomiSD, 1, 3)
	a.Jcc(CondNE, miss)
	a.Jcc(CondP, miss)
	a.CmpMem(R9, RSI, l.ObjSize+8, true)
	a.Jcc(CondA, miss)
	c.noIndexKeys(RSI, miss)
	// From the last element down, each cleared, then the length one
	// less: the array and the new length kept in the scratch across a
	// pointer's clearing, which keeps no register.
	a.Store(RDI, l.CtxScratch+48, RSI)
	a.Store(RDI, l.CtxScratch+56, R9)
	a.Bind(loop)
	a.Load(RSI, RDI, l.CtxScratch+48)
	a.Load(R9, RSI, l.ObjSize+8)
	a.CmpMem(R9, RDI, l.CtxScratch+56, true)
	a.Jcc(CondBE, done)
	a.OpImm(Sub, R9, 1, true)
	a.MovRR(RAX, R9)
	a.ShiftImm(Shl, RAX, 4, true)
	a.AddMem(RAX, RSI, l.ObjSize)
	a.Op(Xor, RCX, RCX, false)
	a.Store(RAX, 0, RCX)
	a.CmpMem(RCX, RAX, 8, true)
	a.Jcc(CondE, cleared)
	a.Lea(RAX, RAX, 8)
	a.LeaLabel(R14, back)
	c.jmpTo(c.clearRoutine())
	a.Bind(back)
	a.Load(RSI, RDI, l.CtxScratch+48)
	a.Load(R9, RSI, l.ObjSize+8)
	a.OpImm(Sub, R9, 1, true)
	a.Bind(cleared)
	a.Store(RSI, l.ObjSize+8, R9)
	a.Jmp(loop)
}

// typedStoreRoutine is the compile's store of the number in X0 to a typed
// array's element, the object at RSI and the index, a uint32, in RCX, as
// the handlers store one: a view of the views' epoch that may be written,
// the index within its length: an integer's of the number's int32 (ToInt32
// of a number within 2^63; past, the handler's), a float's of the number,
// its kind recorded in the site's write lattice byte, at R9, as the
// feedback dispatcher records it -- the kind plus one where the byte has
// met none, several where it has met another. Uint8Clamped, float16 and
// BigInt kinds are the handler's. On at R14; anything else on at RAX, a
// miss. It uses RDX, R8 and R9.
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
// object at RSI and the index, a uint32, in RCX, as the handlers read one:
// a view of the views' epoch, the index within its length, an element of
// a number's kind (no float16's, no BigInt's) made a number, a NaN the
// canonical one, the typed array recorded in the site's element lattice
// byte, at R9, where it lacks it. On at R14 with its word in R9 and RCX the
// address of a zero pointer word; anything else on at RAX, a miss. It uses
// RDX, R8 and X0.
func (c *Compiler) typedRoutine() Label {
	if c.typed >= 0 {
		return c.typed
	}
	if c.sharedRoutine(&c.typed, rTyped) {
		return c.typed
	}
	a := &c.a
	c.typed = a.NewLabel()
	zero := c.zeroWords()
	c.laterK(coldItem{f: ckTypedRoutine, l: labs(zero)})
	return c.typed
}

// zeroWords is the label of the compile's two zero words, laid with its
// cold code: a Value's pointer word of none at their address plus 8.
func (c *Compiler) zeroWords() Label {
	if c.zero16 >= 0 {
		return c.zero16
	}
	a := &c.a
	c.zero16 = a.NewLabel()
	c.laterK(coldItem{f: ckZeroWords})
	return c.zero16
}

// readSlot puts in R8 the address of the slot the site's cache entry, at
// RCX, finds for the object at RSI: the object's own, or a prototype's
// its entry names and still holds, as the handlers' readSlot finds it
// but for a polymorphic site's other entries, which miss. A getter's, or
// a chain whose validity cell has gone, misses; at a megamorphic site,
// whose misses are Go's where goMiss is not -1 (prop.go), the shared
// cache's miss goes to goMiss.
func (c *Compiler) readSlot(miss, goMiss Label, C int) {
	a := &c.a
	l := c.l
	kind := c.icKind(C)
	if kind == ICDict {
		if key := c.dictKey(C); key != 0 {
			// The entry for dictionary objects: read by the routine,
			// which looks in the object's table as the handlers' read
			// does, and comes back with the slot's address; an object it
			// does not answer -- of a layout the site's polymorphic
			// entries hold, say -- the shared lookup's, as at any other
			// site.
			back, other, holder := a.NewLabel(), a.NewLabel(), a.NewLabel()
			a.MovImm(RDX, uint64(key))
			a.LeaLabel(R14, back)
			a.LeaLabel(RAX, other)
			c.jmpTo(c.dictRoutine())
			c.laterK(coldItem{f: ckRoutine2, l: labs(other, holder, miss, c.protoRoutine())})
			c.laterK(coldItem{f: ckDictHolder, l: labs(holder, back)})
			a.Bind(back)
			return
		}
	}
	holder, proto := a.NewLabel(), a.NewLabel()
	if kind == ICOwn {
		a.Load(R8, RCX, l.CacheOwnShape)
		a.CmpMem(R8, RSI, l.ObjShape, true)
		a.Jcc(CondNE, proto)
	} else {
		// A prototype's property, the entry's kind at the compile: its
		// checks in line, as the shared lookup makes them; the entry of
		// another kind by then, or a check that fails, the shared
		// lookup's, which finds the holder or the miss.
		a.Load(R8, RCX, l.CacheShape)
		a.CmpMem(R8, RSI, l.ObjShape, true)
		a.Jcc(CondNE, proto)
		a.TestMem8(RCX, l.CacheGetter, 0xFF)
		a.Jcc(CondNE, proto)
		switch kind {
		case ICCell:
			a.Load(R8, RCX, l.CacheCell)
			a.Op(Test, R8, R8, true)
			a.Jcc(CondE, proto)
			a.TestMem8(R8, l.CellValid, 0xFF)
			a.Jcc(CondE, proto)
			a.Load(RSI, RCX, l.CacheP2)
		case ICProto1, ICProto2:
			a.CmpMemImm8(RCX, l.CacheCell, 0)
			a.Jcc(CondNE, proto)
			a.Load(R8, RCX, l.CacheP1)
			a.Op(Test, R8, R8, true)
			a.Jcc(CondE, proto)
			a.Load(R9, R8, l.ObjShape)
			a.CmpMem(R9, RCX, l.CacheS1, true)
			a.Jcc(CondNE, proto)
			a.Load(R9, RCX, l.CacheP2)
			if kind == ICProto1 {
				a.Op(Test, R9, R9, true)
				a.Jcc(CondNE, proto)
				a.MovRR(RSI, R8)
			} else {
				a.Op(Test, R9, R9, true)
				a.Jcc(CondE, proto)
				a.Load(R8, R9, l.ObjShape)
				a.CmpMem(R8, RCX, l.CacheS2, true)
				a.Jcc(CondNE, proto)
				a.MovRR(RSI, R9)
			}
		}
	}
	a.Bind(holder)
	a.LoadS32(R8, RCX, l.CacheIdx)
	a.ShiftImm(Shl, R8, 4, true)
	a.AddMem(R8, RSI, l.ObjValp)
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
	megaR := c.megaRoutine()
	shared := miss
	if goMiss >= 0 {
		// The shared cache's miss is Go's (prop.go).
		shared = goMiss
	}
	c.laterK(coldItem{f: ckMegaRead, l: labs(proto, holder, shared, slot), n: uint64(key) | uint64(uint32(miss))<<32})
	_ = megaR
}

// layRoutine2 is k.lab(0): the routine k.lab(3), on at k.lab(1) (R14) or k.lab(2)
// (RAX), as the routines that go on at either take them -- a read's
// other case, a prototype's property or a polymorphic site's, the shared
// lookup, on at the holder or the miss; a write's, an addition's; a
// hole's fill or an append, on at the store or the miss.
func (c *Compiler) layRoutine2(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	if id := c.routineOf(k.lab(3)); id >= 0 {
		if off, ok := c.ctxRoutine(id); ok {
			// A routine reached through the context's word: the
			// sequence below, encoded at once.
			a.EmitRoutine2(k.lab(1), k.lab(2), off)
			return
		}
	}
	a.LeaLabel(R14, k.lab(1))
	a.LeaLabel(RAX, k.lab(2))
	c.jmpTo(k.lab(3))
}

// layMegaRead is the other case of a site whose entries had been filled
// again at the compile (siteKey's mega): the shared lookup, then, once the
// site has given them up (MaxFills), the realm's shared cache of the
// object's shape and the site's key, the low half of k.n, on at the
// value's address or the miss. A site that has not given them up yet
// misses into its handler, k.n's high half, which fills its entries as
// the interpreter's misses fill them, so that the optimizing tier learns
// every shape the site meets, and the site gives up where the
// interpreter's does.
func (c *Compiler) layMegaRead(k *coldItem) {
	if c.layMegaReadStamped(k) {
		return
	}
	a := &c.a
	l := c.l
	other, filling := a.NewLabel(), a.NewLabel()
	a.Bind(k.lab(0))
	a.LeaLabel(R14, k.lab(1))
	a.LoadU8(R8, RCX, l.CacheFills)
	a.OpImm(Cmp, R8, int32(l.MaxFills), false)
	a.Jcc(CondB, filling)
	a.LeaLabel(RAX, other)
	c.jmpTo(c.protoRoutine())
	a.Bind(filling)
	a.LeaLabel(RAX, Label(int32(k.n>>32)))
	c.jmpTo(c.protoRoutine())
	a.Bind(other)
	a.MovImm(RDX, uint64(uint32(k.n)))
	a.LeaLabel(R14, k.lab(3))
	a.LeaLabel(RAX, k.lab(2))
	c.jmpTo(c.megaRoutine())
}

// megaRoutine is the compile's read of the realm's shared cache, of the
// object at RSI and the key in EDX, as the handlers' megaRead reads it:
// the pair of entries the object's shape and the key index, one of the
// shape and the key, its holder found as the entry says -- by its chain's
// validity cell, or the object, or its prototype of the entry's shape, or
// that one's -- on at R14 with the value's address in R8; anything else on
// at RAX, a miss. It uses RCX, RDX, R8 and R9.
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
// writable data property, the object at RSI and the key in EDX, found in
// its table by a scan or by its index as megaRoutine finds one to read,
// its layout not one RegExp's fast paths trust (pristine): on at R14 with
// the slot's address in RAX; anything else on at RAX, a miss. It uses
// RCX, RDX, R8 and R9.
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

// protoRoutine is the compile's one lookup, for the object at RSI, of the
// holder the site's cache entry at RCX names: a prototype the entry names
// where its chain is as the entry found it, or, through the entry's
// polymorphic ones, the object itself or the prototype that one of them of
// its shape names (RCX then that entry): RSI the holder and on at R14, or,
// where none, on at RAX. It uses R8, R9 and RDX.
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

// dictRoutine is the compile's read of a site's entry for dictionary
// objects (vm's dictShape), at RCX, for the object at RSI and the key in
// EDX, as the handlers' read of such an entry makes it (propread): the
// object a dictionary object, its own plain data property, found by its
// keys or its index; or, where the entry names prototypes, the object
// having none of the key, the property the entry found on them, each of
// its shape. On at R14 with the slot's address in R8; anything else on at
// RAX with the entry's address in RCX again, and the object in RSI. It
// uses RDX, R8 and R9, and the scratch's word CtxScrSite and the one
// IndexFind keeps the key in.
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
	e := c.propsAMD64(none)
	back := func() {
		a.MovRR(R8, RCX)
		a.JmpReg(R14)
	}
	a.Bind(c.dict)
	a.Store(RDI, l.CtxScrSite, RCX)
	e.DictObject(RCX)
	a.Load(R9, RCX, l.Props.CacheP1)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, own)
	e.DictProto(func() { a.JmpReg(R14) })
	e.Own(own, indexed, back)
	e.OwnIndexed(indexed, back)
	a.Bind(none)
	a.Load(RCX, RDI, l.CtxScrSite)
	a.JmpReg(RAX)
}

// polyEntry looks, for the object at RSI, through the polymorphic
// entries of the site's entry at RCX for one of its shape: RCX that
// entry, and on at own where it is of an own data property, at entry
// where it is of another kind, which the lookup takes as the site's
// own entry; none, or no entries, misses.
func (c *Compiler) polyEntry(miss, own, entry Label) {
	a := &c.a
	l := c.l
	loop, hit := a.NewLabel(), a.NewLabel()
	a.Load(R8, RCX, l.CachePoly)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, miss)
	a.LoadU8(R9, R8, l.PolyN)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, miss)
	a.Lea(R8, R8, l.PolyEntries)
	a.Load(RDX, RSI, l.ObjShape)
	a.Bind(loop)
	a.CmpMem(RDX, R8, l.CacheShape, true)
	a.Jcc(CondE, hit)
	a.OpImm(Add, R8, l.CacheSize, true)
	a.OpImm(Sub, R9, 1, false)
	a.Jcc(CondNE, loop)
	a.Jmp(miss)
	a.Bind(hit)
	a.MovRR(RCX, R8)
	a.CmpMem(RDX, RCX, l.CacheOwnShape, true)
	a.Jcc(CondE, own)
	a.Jmp(entry)
}

// getMethod is get_method_w of an object's method: R[A] = R[B].name, as
// get_prop reads it, and R[A+1] = R[B], the receiver. A primitive's
// method, and every miss, its handler's.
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
	a.Load(R9, R12, slotOff(B))
	a.CmpMem(R9, RDI, l.CtxObjBits, true)
	a.Jcc(CondNE, prim)
	a.Load(RSI, R12, slotOff(B)+8)
	// The receiver, an object, to A+1 first, which only the call that
	// follows reads: R9 is its word, the object's; its pointer stored as
	// one, the receiver read again from B after a barrier's store.
	recvOff := slotOff(A+1) + 8
	a.Store(R12, slotOff(A+1), R9)
	marking, recv := a.NewLabel(), a.NewLabel()
	TestMarking(a)
	a.Jcc(CondNE, marking)
	a.Store(R12, recvOff, RSI)
	a.Bind(recv)
	c.laterK(coldItem{f: ckRecvStore, l: labs(marking, recv, c.barrierRoutine()), r: [2]uint16{A + 1, B}})
	c.icEntry(C)
	c.readSlot(miss, -1, C)
	a.Load(R9, R8, 0)
	c.cache.drop(A)
	c.cache.drop(A + 1)
	c.storeValue(A, 8, R8)
	a.Bind(done)
	c.stats.Owned++
	return true
}

// primMethod lays, at prim, get_method_w's read of a string's or a
// number's method, R9 the receiver's number word: the compile's routine
// (primRoutine), given the key, the registers' offsets and where to go
// on, at done, or miss; a BigInt's, Go's, at big.
func (c *Compiler) primMethod(prim, done, miss, big Label, A, B uint16, key uint32) {
	c.laterK(coldItem{f: ckPrimMethod, l: labs(prim, done, miss, big), r: [2]uint16{A, B}, n: uint64(key)})
	c.primRoutine()
}

// layPrimMethod is primMethod's way (k.l: prim, done, miss, big; k.r: A,
// B; k.n the key).
func (c *Compiler) layPrimMethod(k *coldItem) {
	if c.layPrimMethodStamped(k) {
		return
	}
	a := &c.a
	a.Bind(k.lab(0))
	// A BigInt's method, which the handler leaves to Go: Go's at once.
	a.MovImm(RCX, c.l.ShortBigBase-1)
	a.Op(Cmp, R9, RCX, true)
	a.Jcc(CondAE, k.lab(3))
	a.LeaLabel(RCX, k.lab(2))
	a.Store(RDI, c.l.CtxScratch+96, RCX)
	a.MovImm(RDX, k.n)
	a.MovImm(RAX, uint64(uint32(slotOff(k.r[0])))|uint64(uint32(slotOff(k.r[1])))<<32)
	a.LeaLabel(R14, k.lab(1))
	c.jmpTo(c.primRoutine())
}

// layRecvStore is get_method's store of the receiver, RSI, to register
// k.r[0]'s pointer word while the collector marks, by the barrier's
// routine k.lab(2), the receiver read again from register k.r[1] after it,
// on at k.lab(1).
func (c *Compiler) layRecvStore(k *coldItem) {
	if c.layRecvStoreStamped(k) {
		return
	}
	a := &c.a
	back := a.NewLabel()
	a.Bind(k.lab(0))
	a.Lea(RAX, R12, slotOff(k.r[0])+8)
	a.MovRR(RCX, RSI)
	a.LeaLabel(R14, back)
	c.jmpTo(k.lab(2))
	a.Bind(back)
	a.Load(RSI, R12, slotOff(k.r[1])+8)
	a.Jmp(k.lab(1))
}

// primRoutine is the compile's read of a string's or a number's method,
// as the handlers' primMethod reads it, R9 the receiver's number word and
// EDX the site's key: the realm's prototype of the receiver's kind, its
// cache of their properties' entry for the key, of that prototype and its
// shape, the method; R[A] the method and R[A+1] the receiver, their frame
// offsets in RAX's low and high halves; on at R14, or, where anything is
// otherwise, at the context's scratch word's address.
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

// loadInt is x = the int32 v, a number.
func (c *Compiler) loadInt(x XReg, v int32) {
	c.a.MovImm(RAX, uint64(int64(v)))
	c.a.Cvtsi2sd(x, RAX, true)
}

// loadEmpty is R[A] = the empty string, the context's.
func (c *Compiler) loadEmpty(A uint16) {
	c.a.Load(R9, RDI, c.l.CtxStrBits)
	c.storeValue(A, c.l.CtxEmptyStr, RDI)
}

// jmp is an unconditional jump of the instruction w at pc to target.
func (c *Compiler) jmp(pc int, w bytecode.RInstr, target int) { c.jump(pc, w, target, bcAlways) }

// layWide32Routine lays the routine at k's label 0 of a number's low 32 bits as an integer, the
// wide32 routine.
func (c *Compiler) layWide32Routine(k *coldItem) {
	a := &c.a
	zero, pos := a.NewLabel(), a.NewLabel()
	a.Bind(k.lab(0))
	a.MovQFromX(R9, 0)
	a.MovRR(RDX, R9)
	a.ShiftImm(Shr, RDX, 52, true)
	a.OpImm(And, RDX, 0x7FF, false)
	a.OpImm(Sub, RDX, 1075, false)
	a.OpImm(Cmp, RDX, 32, false)
	a.Jcc(CondAE, zero)
	a.MovRR(R8, RCX)
	a.MovRR(RCX, RDX)
	a.MovRR(RDX, R9)
	a.ShiftCL(Shl, RDX, true)
	a.MovRR(RCX, R8)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondNS, pos)
	a.Op(Xor, R9, R9, false)
	a.Op(Sub, R9, RDX, true)
	a.MovRR32(R9, R9)
	a.JmpReg(R14)
	a.Bind(pos)
	a.MovRR32(R9, RDX)
	a.JmpReg(R14)
	a.Bind(zero)
	a.Op(Xor, R9, R9, false)
	a.JmpReg(R14)
}

// layCharCodeWide is a charCodeAt's cold paths: a two-byte string's at k's label 0, NaN at
// its label 3, its labels miss, have and done 1, 2 and 4.
func (c *Compiler) layCharCodeWide(k *coldItem) {
	a := &c.a
	l := c.l
	wide, miss, have, nan, done := k.lab(0), k.lab(1), k.lab(2), k.lab(3), k.lab(4)
	a.Bind(wide)
	a.Load(RDX, RSI, l.StrAux)
	a.Op(Test, RDX, RDX, true)
	direct := a.NewLabel()
	a.Jcc(CondE, direct)
	a.LeaIdx(RDX, RDX, RCX, 2, 0)
	a.LoadU16(RCX, RDX, 0)
	a.Jmp(have)
	a.Bind(direct)
	stringunit.AMD64(a, RSI, RCX, RDX, l.StrS, l.StrLen, miss)
	a.Jmp(have)
	a.Bind(nan)
	a.LoadSD(0, RDI, l.CtxNaN)
	a.Jmp(done)
}

// layStepEnd is a for-in step's path past the end at k's label 0: the cursor done,
// and on to the loop's exit at k.pc.
func (c *Compiler) layStepEnd(k *coldItem) {
	a := &c.a
	l := c.l
	end, t := k.lab(0), int(k.pc)
	// Past the end: the cursor done, the loop left.
	a.Bind(end)
	a.MovImm(RCX, 1)
	a.Store8(RSI, l.ItDone, RCX)
	a.Jmp(c.pcLabel(t))
}

// layLearnRoutine lays learnRoutine's routine of register k.x at k's label 0.
func (c *Compiler) layLearnRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	r, x := k.lab(0), k.x
	a.Bind(r)
	double, have, next := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.TestMem8(RCX, 0, l.LatticeInt32|l.LatticeNumber)
	a.Jcc(CondNE, next)
	a.Cvttsd2si32(R9, x)
	a.Cvtsi2sd(3, R9, false)
	a.SSEOp(UcomiSD, x, 3)
	a.Jcc(CondNE, double)
	a.Jcc(CondP, double)
	a.MovImm(RSI, uint64(l.LatticeInt32))
	a.Op(Test, R9, R9, false)
	a.Jcc(CondNE, have)
	a.MovQFromX(R8, x)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondNS, have)
	a.Bind(double)
	a.MovImm(RSI, uint64(l.LatticeNumber))
	a.Bind(have)
	a.LoadU8(R8, RCX, 0)
	a.Op(Or, R8, RSI, false)
	a.Store8(RCX, 0, R8)
	a.Bind(next)
	a.JmpReg(R14)
}

// laySlotStoreRoutine lays slotStoreRoutine's routine, the barrier's at k's label 0.
func (c *Compiler) laySlotStoreRoutine(k *coldItem) {
	a := &c.a
	barrier := k.lab(0)
	same := a.NewLabel()
	a.Bind(c.slotStore)
	a.CmpIdx(R8, R12, RAX, 1, 0)
	a.Jcc(CondE, same)
	a.LeaIdx(RAX, R12, RAX, 1, 0)
	a.MovRR(RCX, R8)
	c.jmpTo(barrier)
	a.Bind(same)
	a.JmpReg(R14)
}

// laySetRoutine lays setRoutine's routines, the barrier's at k's label 0.
func (c *Compiler) laySetRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	barrier := k.lab(0)
	loop, hit, add, fail, full := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	trans, next := a.NewLabel(), a.NewLabel()
	p1ok, p2ok, idxok, shaped := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.set)
	// The polymorphic entries' own properties, and their additions.
	a.Load(R9, RCX, l.CachePoly)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, add)
	a.LoadU8(RDX, R9, l.PolyN)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, add)
	a.Lea(R9, R9, l.PolyEntries)
	a.Load(R8, RSI, l.ObjShape)
	a.Bind(loop)
	a.CmpMem(R8, R9, l.CacheOwnShape, true)
	a.Jcc(CondE, hit)
	a.CmpMem(R8, R9, l.CacheShape, true)
	a.Jcc(CondE, trans)
	a.Bind(next)
	a.OpImm(Add, R9, l.CacheSize, true)
	a.OpImm(Sub, RDX, 1, false)
	a.Jcc(CondNE, loop)
	a.Jmp(add)
	a.Bind(hit)
	a.LoadS32(RAX, R9, l.CacheIdx)
	a.ShiftImm(Shl, RAX, 4, true)
	a.AddMem(RAX, RSI, l.ObjValp)
	a.JmpReg(R14)
	// An entry of the object's shape that is no own slot's: the addition
	// it makes, if it has a transition.
	a.Bind(trans)
	a.CmpMemImm8(R9, l.CacheNext, 0)
	a.Jcc(CondE, next)
	a.MovRR(RCX, R9)
	// The addition by the entry's transition.
	a.Bind(add)
	a.Load(R8, RCX, l.CacheShape)
	a.CmpMem(R8, RSI, l.ObjShape, true)
	a.Jcc(CondNE, fail)
	a.Load(R8, RCX, l.CacheNext)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	a.CmpMem(R8, RDI, l.CtxSetterNext, true)
	a.Jcc(CondE, fail)
	a.LoadU16(RDX, RSI, l.ObjFlags)
	a.OpImm(And, RDX, int32(l.FlagExtensible), false)
	a.Jcc(CondE, fail)
	a.Load(RDX, RCX, l.CacheP1)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, p1ok)
	a.Load(RDX, RDX, l.ObjShape)
	a.CmpMem(RDX, RCX, l.CacheS1, true)
	a.Jcc(CondE, p1ok)
	a.Load(RDX, RCX, l.CacheCell)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, fail)
	a.LoadU8(RDX, RDX, l.CellValid)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, fail)
	a.Bind(p1ok)
	a.Load(RDX, RCX, l.CacheP2)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, p2ok)
	a.Load(RDX, RDX, l.ObjShape)
	a.CmpMem(RDX, RCX, l.CacheS2, true)
	a.Jcc(CondNE, fail)
	a.Bind(p2ok)
	a.Bind(c.setAdd)
	// Room for the value; a shape of no index past the linear scan's
	// values is given one by Go.
	a.LoadU32(RDX, RSI, l.ObjValn)
	a.LoadU32(R9, RSI, l.ObjValc)
	a.Op(Cmp, RDX, R9, true)
	a.Jcc(CondAE, full)
	a.CmpMemImm8(R8, l.ShapeIndex, 0)
	a.Jcc(CondNE, idxok)
	a.OpImm(Cmp, RDX, l.LinearScanLimit, true)
	a.Jcc(CondAE, full)
	a.Bind(idxok)
	// The value's slot at valn, valn past it, then the shape, a
	// pointer's store; the value is stored at R14.
	a.MovRR(RAX, RDX)
	a.ShiftImm(Shl, RAX, 4, true)
	a.AddMem(RAX, RSI, l.ObjValp)
	a.OpImm(Add, RDX, 1, false)
	a.Store32(RSI, l.ObjValn, RDX)
	a.Store(RDI, l.CtxScratch+56, RAX)
	a.Lea(RAX, RSI, l.ObjShape)
	a.MovRR(RCX, R8)
	TestMarking(a)
	a.Jcc(CondNE, shaped)
	a.Store(RAX, 0, RCX)
	a.Load(RAX, RDI, l.CtxScratch+56)
	a.JmpReg(R14)
	a.Bind(shaped)
	cont := a.NewLabel()
	a.Store(RDI, l.CtxScratch+48, R14)
	a.LeaLabel(R14, cont)
	c.jmpTo(barrier)
	a.Bind(cont)
	a.Load(RAX, RDI, l.CtxScratch+56)
	a.Load(R14, RDI, l.CtxScratch+48)
	a.JmpReg(R14)
	// No room: a miss, from the addition's own entry (setAdd) too,
	// which is given no site's entry.
	a.Bind(full)
	a.JmpReg(RAX)
	a.Bind(fail)
	// The entry for dictionary objects, met after the code was
	// compiled: written, if it can be, as the code writes it.
	c.jmpTo(c.dictWriteMissRoutine())
}

// layStrEqRoutine lays strEqRoutine's routine.
func (c *Compiler) layStrEqRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	loop, tail, differ, fail := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.strEq)
	a.Store(RDI, l.CtxScratch+96, RCX)
	a.CmpMemImm8(RSI, l.StrLeft, 0)
	a.Jcc(CondNE, fail)
	a.CmpMemImm8(R8, l.StrLeft, 0)
	a.Jcc(CondNE, fail)
	a.Load(RCX, RSI, l.StrS+8)
	a.CmpMem(RCX, R8, l.StrS+8, true)
	a.Jcc(CondNE, differ)
	a.OpImm(Cmp, RCX, 1024, true)
	a.Jcc(CondA, fail)
	a.Load(RSI, RSI, l.StrS)
	a.Load(RDX, R8, l.StrS)
	a.Bind(loop)
	a.OpImm(Cmp, RCX, 8, true)
	a.Jcc(CondB, tail)
	a.Load(R9, RSI, 0)
	a.CmpMem(R9, RDX, 0, true)
	a.Jcc(CondNE, differ)
	a.OpImm(Add, RSI, 8, true)
	a.OpImm(Add, RDX, 8, true)
	a.OpImm(Sub, RCX, 8, true)
	a.Jmp(loop)
	a.Bind(tail)
	a.Op(Test, RCX, RCX, true)
	same := a.NewLabel()
	a.Jcc(CondE, same)
	a.LoadU8(R9, RSI, 0)
	a.LoadU8(R8, RDX, 0)
	a.Op(Cmp, R9, R8, false)
	a.Jcc(CondNE, differ)
	a.OpImm(Add, RSI, 1, true)
	a.OpImm(Add, RDX, 1, true)
	a.OpImm(Sub, RCX, 1, true)
	a.Jmp(tail)
	a.Bind(same)
	a.JmpReg(R14)
	a.Bind(differ)
	a.JmpReg(RAX)
	a.Bind(fail)
	a.JmpMem(RDI, l.CtxScratch+96)
}

// layAppendRoutine lays appendRoutine's routines.
func (c *Compiler) layAppendRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	fail, loop, done, ok, noElems := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	noIndexKeys := func(obj Reg) { c.noIndexKeys(obj, fail) }
	// The array's own: extensible, dense, of its own elements and
	// prototype word, and no index key; where append, a writable
	// length, the index at it and room past it.
	own := func(append bool) {
		a.LoadU8(RDX, RSI, l.ObjClass)
		a.OpImm(Cmp, RDX, int32(l.ClassArray), false)
		a.Jcc(CondNE, fail)
		want := int32(l.FlagExtensible | l.FlagExt)
		if append {
			want |= int32(l.FlagLengthWritable)
		}
		a.LoadU16(RDX, RSI, l.ObjFlags)
		a.OpImm(And, RDX, want|int32(l.FlagSparse|l.FlagMapped|l.FlagShared|l.FlagPolyProto), false)
		a.OpImm(Cmp, RDX, want, false)
		a.Jcc(CondNE, fail)
		if append {
			a.CmpMem(RCX, RSI, l.ObjSize+8, true)
			a.Jcc(CondNE, fail)
			a.CmpMem(RCX, RSI, l.ObjSize+16, true)
			a.Jcc(CondAE, fail)
		}
		noIndexKeys(RSI)
	}
	// A hole's fill: the array's own, then its chain's, the
	// element's address in RCX kept.
	chain, fill := a.NewLabel(), a.NewLabel()
	a.Bind(c.fillR)
	own(false)
	a.Op(Xor, R9, R9, false)
	a.Jmp(chain)
	a.Bind(c.appendR)
	own(true)
	a.MovImm(R9, 1)
	a.Bind(chain)
	a.MovQToX(1, R9)
	// The chain: ordinary objects and arrays of no elements, no index
	// keys, no prototype of their own word.
	a.MovRR(R8, RSI)
	a.Bind(loop)
	a.Load(R8, R8, l.ObjShape)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, done)
	a.Load(R8, R8, l.ShapeProto)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, done)
	a.LoadU8(RDX, R8, l.ObjClass)
	a.OpImm(Cmp, RDX, int32(l.ClassObject), false)
	a.Jcc(CondE, ok)
	a.OpImm(Cmp, RDX, int32(l.ClassArray), false)
	a.Jcc(CondNE, fail)
	a.Bind(ok)
	a.LoadU16(RDX, R8, l.ObjFlags)
	a.MovRR(R9, RDX)
	a.OpImm(And, R9, int32(l.FlagPolyProto), false)
	a.Jcc(CondNE, fail)
	a.OpImm(And, RDX, int32(l.FlagExt), false)
	a.Jcc(CondE, noElems)
	a.CmpMemImm8(R8, l.ObjSize+8, 0)
	a.Jcc(CondNE, fail)
	a.Bind(noElems)
	noIndexKeys(R8)
	a.Jmp(loop)
	a.Bind(done)
	a.MovQFromX(R9, 1)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, fill)
	// The length past the index, and the element's address.
	a.Lea(R9, RCX, 1)
	a.Store(RSI, l.ObjSize+8, R9)
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, RSI, l.ObjSize)
	a.Bind(fill)
	a.JmpReg(R14)
	a.Bind(fail)
	a.JmpReg(RAX)
}

// layTypedStoreRoutine lays typedStoreRoutine's routine.
func (c *Compiler) layTypedStoreRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	fail, met, recorded := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.typedStore)
	a.LoadU8(RDX, RSI, l.ObjClass)
	a.OpImm(Cmp, RDX, int32(l.ClassTyped), false)
	a.Jcc(CondNE, fail)
	a.LoadU16(RDX, RSI, l.ObjFlags)
	a.OpImm(And, RDX, int32(l.FlagHasData), false)
	a.Jcc(CondE, fail)
	a.Load(R8, RSI, l.ObjExtData)
	a.CmpMem(R8, RDI, l.CtxTypedType, true)
	a.Jcc(CondNE, fail)
	a.Load(R8, RSI, l.ObjExtData+8)
	a.Load(RDX, RDI, l.CtxTypedEpoch)
	a.Load(RDX, RDX, 0)
	a.CmpMem(RDX, R8, l.TEpoch, true)
	a.Jcc(CondNE, fail)
	a.CmpMem(RCX, R8, l.TLength, true)
	a.Jcc(CondAE, fail)
	// The kind and the read-only flag past it, one word: a kind's
	// alone where the view may be written.
	a.LoadU16(RDX, R8, l.TKind)
	a.OpImm(Cmp, RDX, 0xFF, false)
	a.Jcc(CondA, fail)
	// The kind recorded: where the byte has met none, its kind plus
	// one; where it has met another, several.
	a.Store(RDI, l.CtxScratch+56, R8)
	a.TestMem8(R9, 0, l.ElemWroteTyped)
	a.Jcc(CondNE, met)
	a.Lea(R8, RDX, int32(l.ElemWroteTyped)+1)
	a.Store8(R9, 0, R8)
	a.Jmp(recorded)
	a.Bind(met)
	a.LoadU8(R8, R9, 0)
	a.OpImm(And, R8, int32(l.ElemWroteKind), false)
	a.Lea(RDX, RDX, 1)
	a.Op(Cmp, R8, RDX, false)
	a.Lea(RDX, RDX, -1)
	a.Jcc(CondE, recorded)
	a.LoadU8(R8, R9, 0)
	a.OpImm(Or, R8, int32(l.ElemWroteSeveral), false)
	a.Store8(R9, 0, R8)
	a.Bind(recorded)
	a.Load(R8, RDI, l.CtxScratch+56)
	a.Load(R8, R8, l.TData)
	a.Cvttsd2si(R9, 0)
	type store struct {
		kinds []uint8
		scale uint8
		float bool
		emit  func()
	}
	for _, k := range []store{
		{[]uint8{l.ElemF64}, 8, true, func() { a.StoreSD(R8, 0, 0) }},
		{[]uint8{l.ElemF32}, 4, true, func() {
			a.Cvtsd2ss(0, 0)
			a.MovQFromX(R9, 0)
			a.Store32(R8, 0, R9)
		}},
		{[]uint8{l.ElemI32, l.ElemU32}, 4, false, func() { a.Store32(R8, 0, R9) }},
		{[]uint8{l.ElemU8, l.ElemI8}, 1, false, func() { a.Store8(R8, 0, R9) }},
		{[]uint8{l.ElemI16, l.ElemU16}, 2, false, func() { a.Store16(R8, 0, R9) }},
	} {
		this, next := a.NewLabel(), a.NewLabel()
		for i, kind := range k.kinds {
			a.OpImm(Cmp, RDX, int32(kind), false)
			if i == len(k.kinds)-1 {
				a.Jcc(CondNE, next)
			} else {
				a.Jcc(CondE, this)
			}
		}
		a.Bind(this)
		if !k.float {
			a.OpImm(Cmp, R9, 1, true)
			a.Jcc(CondO, fail)
		}
		a.LeaIdx(R8, R8, RCX, k.scale, 0)
		k.emit()
		a.JmpReg(R14)
		a.Bind(next)
	}
	a.Bind(fail)
	a.JmpReg(RAX)
}

// layTypedRoutine lays typedRoutine's routine, zeroWords' at k's label 0.
func (c *Compiler) layTypedRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	zero := k.lab(0)
	fail, done, canon := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.typed)
	a.LoadU8(RDX, RSI, l.ObjClass)
	a.OpImm(Cmp, RDX, int32(l.ClassTyped), false)
	a.Jcc(CondNE, fail)
	a.LoadU16(RDX, RSI, l.ObjFlags)
	a.OpImm(And, RDX, int32(l.FlagHasData), false)
	a.Jcc(CondE, fail)
	a.Load(R8, RSI, l.ObjExtData)
	a.CmpMem(R8, RDI, l.CtxTypedType, true)
	a.Jcc(CondNE, fail)
	a.Load(R8, RSI, l.ObjExtData+8)
	a.Load(RDX, RDI, l.CtxTypedEpoch)
	a.Load(RDX, RDX, 0)
	a.CmpMem(RDX, R8, l.TEpoch, true)
	a.Jcc(CondNE, fail)
	a.CmpMem(RCX, R8, l.TLength, true)
	a.Jcc(CondAE, fail)
	// The lattice byte: the element type merged in as the feedback
	// dispatcher merges it -- recorded where the byte has met
	// Arrays at most, several where it records another, a plain
	// typed array's bit where it has met other receivers. RCX is
	// kept in X1 meanwhile.
	seen, kinded, plain, store := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.MovQToX(1, RCX)
	a.LoadU8(RCX, R9, 0)
	a.LoadU8(RDX, R8, l.TKind)
	a.OpImm(Add, RDX, 1, false)
	a.ShiftImm(Shl, RDX, l.ElemKindShift, false)
	a.OpImm(Or, RDX, int32(l.ElemKinded|l.ElemTyped), false)
	a.TestMem8(R9, 0, l.ElemKinded)
	a.Jcc(CondNE, kinded)
	a.TestMem8(R9, 0, ^l.ElemArray)
	a.Jcc(CondNE, plain)
	a.Op(Or, RCX, RDX, false)
	a.Jmp(store)
	a.Bind(kinded)
	a.Op(Xor, RDX, RCX, false)
	a.OpImm(And, RDX, int32(l.ElemKindMask), false)
	a.Jcc(CondE, seen)
	a.TestMem8(R9, 0, l.ElemSeveral)
	a.Jcc(CondNE, seen)
	a.OpImm(Or, RCX, int32(l.ElemSeveral), false)
	a.Jmp(store)
	a.Bind(plain)
	a.TestMem8(R9, 0, l.ElemTyped)
	a.Jcc(CondNE, seen)
	a.OpImm(Or, RCX, int32(l.ElemTyped), false)
	a.Bind(store)
	a.Store8(R9, 0, RCX)
	a.Bind(seen)
	a.MovQFromX(RCX, 1)
	a.LoadU8(RDX, R8, l.TKind)
	a.Load(R8, R8, l.TData)
	type load struct {
		kinds []uint8
		scale uint8
		float bool
		emit  func()
	}
	for _, k := range []load{
		{[]uint8{l.ElemF64}, 8, true, func() { a.LoadSD(0, R8, 0) }},
		{[]uint8{l.ElemI32}, 4, false, func() { a.LoadS32(R9, R8, 0) }},
		{[]uint8{l.ElemU8, l.ElemU8C}, 1, false, func() { a.LoadU8(R9, R8, 0) }},
		{[]uint8{l.ElemF32}, 4, true, func() {
			a.LoadU32(R9, R8, 0)
			a.MovQToX(0, R9)
			a.Cvtss2sd(0, 0)
		}},
		{[]uint8{l.ElemU32}, 4, false, func() { a.LoadU32(R9, R8, 0) }},
		{[]uint8{l.ElemI16}, 2, false, func() { a.LoadS16(R9, R8, 0) }},
		{[]uint8{l.ElemU16}, 2, false, func() { a.LoadU16(R9, R8, 0) }},
		{[]uint8{l.ElemI8}, 1, false, func() { a.LoadS8(R9, R8, 0) }},
	} {
		this, next := a.NewLabel(), a.NewLabel()
		for i, kind := range k.kinds {
			a.OpImm(Cmp, RDX, int32(kind), false)
			if i == len(k.kinds)-1 {
				a.Jcc(CondNE, next)
			} else {
				a.Jcc(CondE, this)
			}
		}
		a.Bind(this)
		a.LeaIdx(R8, R8, RCX, k.scale, 0)
		k.emit()
		if k.float {
			a.Jmp(canon)
		} else {
			// An integer: made a number, never a NaN.
			a.Cvtsi2sd(0, R9, true)
			a.Jmp(done)
		}
		a.Bind(next)
	}
	a.Bind(fail)
	a.JmpReg(RAX)
	a.Bind(canon)
	a.SSEOp(UcomiSD, 0, 0)
	a.Jcc(CondNP, done)
	a.LoadSD(0, RDI, l.CtxNaN)
	a.Bind(done)
	a.MovQFromX(R9, 0)
	LeaData(a, RCX, zero)
	a.JmpReg(R14)
}

// layZeroWords lays zeroWords' routine.
func (c *Compiler) layZeroWords(k *coldItem) {
	a := &c.a
	a.Align(8)
	a.Bind(c.zero16)
	a.Quad(0)
	a.Quad(0)
}

// layMegaRoutine lays megaRoutine's routine.
func (c *Compiler) layMegaRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	fail, found, nocell, p1, have := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	esz := l.SharedSize
	a.Bind(c.mega)
	a.Load(R8, RSI, l.ObjShape)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	// (shape's number ^ key<<24) * 0x9e3779b97f4a7c15, its top bits
	// the pair's index.
	a.LoadU32(R9, R8, l.ShapeNum)
	a.MovRR32(RCX, RDX)
	a.ShiftImm(Shl, RCX, 24, true)
	a.Op(Xor, R9, RCX, true)
	a.MovImm(RCX, 0x9e3779b97f4a7c15)
	a.Imul(R9, RCX)
	a.ShiftImm(Shr, R9, uint8(64-l.SharedBits), true)
	a.OpImm(And, R9, -2, true)
	a.MovImm(RCX, uint64(esz))
	a.Imul(R9, RCX)
	a.Load(RCX, RDI, l.CtxRT)
	a.Load(RCX, RCX, l.RtRealm)
	a.Load(RCX, RCX, l.RealmShared)
	a.Op(Test, RCX, RCX, true)
	noShared := a.NewLabel()
	a.Jcc(CondE, noShared)
	a.Op(Add, R9, RCX, true)
	for k := int32(0); k < 2; k++ {
		next := a.NewLabel()
		a.CmpMem(R8, R9, k*esz+l.SharedShape, true)
		a.Jcc(CondNE, next)
		a.LoadU32(RCX, R9, k*esz+l.SharedKey)
		a.Op(Cmp, RCX, RDX, false)
		a.Jcc(CondNE, next)
		if k != 0 {
			a.OpImm(Add, R9, esz, true)
		}
		a.Jmp(found)
		a.Bind(next)
	}
	a.Bind(noShared)
	// None for the shape and the key: the object's own plain data
	// property, of an ordinary object's table of no index, found by
	// its keys as the handlers' scan finds it.
	own, ownLoop, ownNext := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Jmp(own)
	a.Bind(fail)
	a.JmpReg(RAX)
	a.Bind(own)
	a.Load(R8, RSI, l.ObjShape)
	a.LoadU8(R9, RSI, l.ObjClass)
	a.OpImm(Cmp, R9, int32(l.ClassObject), false)
	a.Jcc(CondNE, fail)
	indexed := a.NewLabel()
	a.CmpMemImm8(R8, l.ShapeIndex, 0)
	a.Jcc(CondNE, indexed)
	a.LoadU32(R9, RSI, l.ObjValn)
	a.Load(RCX, R8, l.ShapeKeys)
	a.Bind(ownLoop)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, fail)
	a.LoadU32(R8, RCX, l.KeyKey)
	a.Op(Cmp, R8, RDX, false)
	a.Jcc(CondNE, ownNext)
	a.LoadU8(R8, RCX, l.KeyFlags)
	a.OpImm(And, R8, int32(l.KeyOdd), false)
	a.Jcc(CondNE, fail)
	a.LoadU32(R8, RSI, l.ObjValn)
	a.Op(Sub, R8, R9, true)
	a.ShiftImm(Shl, R8, 4, true)
	a.AddMem(R8, RSI, l.ObjValp)
	a.JmpReg(R14)
	a.Bind(ownNext)
	a.OpImm(Add, RCX, l.KeySize, true)
	a.OpImm(Sub, R9, 1, true)
	a.Jmp(ownLoop)
	// An indexed table's: the key found as the handlers' indexFind
	// finds it -- the index's recent entry for the key, confirmed by
	// the table; else the slots from the key's home on, what they say
	// remembered in the recent entry -- a plain data property's.
	{
		slots, loop, hit, none, remember, found := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(indexed)
		// R8 the shape's index, R9 the recent entry.
		a.Load(R8, R8, l.ShapeIndex)
		a.MovRR32(RCX, RDX)
		a.OpImm(And, RCX, 15, false)
		a.LeaIdx(R9, R8, RCX, 8, l.IdxRecent)
		a.CmpMem(RDX, R9, 0, false)
		a.Jcc(CondNE, slots)
		a.LoadS32(RCX, R9, 4)
		a.Jmp(remember)
		a.Bind(slots)
		// R9 the entries, R8 their mask, RCX the entry.
		a.Load(R9, R8, l.IdxSlots)
		a.Load(R8, R8, l.IdxSlots+8)
		a.OpImm(Sub, R8, 1, true)
		a.MovImm(RCX, uint64(uint32(l.SlotHomeMul)))
		a.Imul32(RCX, RDX)
		a.ShiftImm(Shr, RCX, uint8(l.SlotHomeShift), false)
		a.Store(RDI, l.CtxScratch+80, R14)
		a.Bind(loop)
		a.Op(And, RCX, R8, true)
		a.LoadIdx(R14, R9, RCX, 8, 0)
		a.Op(Cmp, R14, RDX, false)
		a.Jcc(CondE, hit)
		a.ShiftImm(Shr, R14, 32, true)
		a.OpImm(Cmp, R14, l.SlotEmpty, false)
		a.Jcc(CondE, none)
		a.OpImm(Add, RCX, 1, true)
		a.Jmp(loop)
		a.Bind(hit)
		a.LeaIdx(R14, R9, RCX, 8, 0)
		a.LoadS32(RCX, R14, 4)
		a.Load(R14, RDI, l.CtxScratch+80)
		a.Op(Test, RCX, RCX, true)
		rem := a.NewLabel()
		a.Jcc(CondNS, rem)
		a.Bind(none)
		a.Load(R14, RDI, l.CtxScratch+80)
		a.MovImm(RCX, ^uint64(0))
		a.Bind(rem)
		// What the slots say, remembered: the key and its position or
		// -1.
		a.Load(R8, RSI, l.ObjShape)
		a.Load(R8, R8, l.ShapeIndex)
		a.MovRR32(R9, RDX)
		a.OpImm(And, R9, 15, false)
		a.LeaIdx(R9, R8, R9, 8, l.IdxRecent)
		a.Store32(R9, 0, RDX)
		a.Store32(R9, 4, RCX)
		a.Bind(remember)
		// RCX the position: checked against the table.
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondS, fail)
		a.LoadU32(R9, RSI, l.ObjValn)
		a.Op(Cmp, RCX, R9, true)
		a.Jcc(CondAE, fail)
		a.Load(R8, RSI, l.ObjShape)
		a.Load(R8, R8, l.ShapeKeys)
		a.LeaIdx(R8, R8, RCX, 8, 0)
		a.CmpMem(RDX, R8, l.KeyKey, false)
		a.Jcc(CondNE, fail)
		a.LoadU8(R9, R8, l.KeyFlags)
		a.OpImm(And, R9, int32(l.KeyOdd), false)
		a.Jcc(CondNE, fail)
		a.Bind(found)
		a.ShiftImm(Shl, RCX, 4, true)
		a.AddMem(RCX, RSI, l.ObjValp)
		a.MovRR(R8, RCX)
		a.JmpReg(R14)
	}
	a.Bind(found)
	a.Load(RCX, R9, l.SharedCell)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, nocell)
	a.TestMem8(RCX, l.CellValid, 0xFF)
	a.Jcc(CondE, fail)
	a.Load(RSI, R9, l.SharedP2)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, fail)
	a.Jmp(have)
	a.Bind(nocell)
	a.Load(RCX, R9, l.SharedP1)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, have)
	a.Load(R8, RCX, l.ObjShape)
	a.CmpMem(R8, R9, l.SharedS1, true)
	a.Jcc(CondNE, fail)
	a.Load(R8, R9, l.SharedP2)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, p1)
	a.Load(RDX, R8, l.ObjShape)
	a.CmpMem(RDX, R9, l.SharedS2, true)
	a.Jcc(CondNE, fail)
	a.MovRR(RSI, R8)
	a.Jmp(have)
	a.Bind(p1)
	a.MovRR(RSI, RCX)
	a.Bind(have)
	a.LoadS32(R8, R9, l.SharedIdx)
	a.ShiftImm(Shl, R8, 4, true)
	a.AddMem(R8, RSI, l.ObjValp)
	a.JmpReg(R14)
}

// layMegaWriteRoutine lays megaWriteRoutine's routine.
func (c *Compiler) layMegaWriteRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	fail, found, nocell, p1, have := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	ownW, deep := a.NewLabel(), a.NewLabel()
	add := c.setAddLabel()
	esz := l.SharedSize
	a.Bind(c.megaW)
	a.Jmp(ownW)
	a.Load(R8, RSI, l.ObjShape)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	// (shape's number ^ key<<24) * 0x9e3779b97f4a7c15, its top bits
	// the pair's index.
	a.LoadU32(R9, R8, l.ShapeNum)
	a.MovRR32(RCX, RDX)
	a.ShiftImm(Shl, RCX, 24, true)
	a.Op(Xor, R9, RCX, true)
	a.MovImm(RCX, 0x9e3779b97f4a7c15)
	a.Imul(R9, RCX)
	a.ShiftImm(Shr, R9, uint8(64-l.SharedBits), true)
	a.OpImm(And, R9, -2, true)
	a.MovImm(RCX, uint64(esz))
	a.Imul(R9, RCX)
	a.Load(RCX, RDI, l.CtxRT)
	a.Load(RCX, RCX, l.RtRealm)
	a.Load(RCX, RCX, l.RealmShared)
	a.Op(Test, RCX, RCX, true)
	noShared := a.NewLabel()
	a.Jcc(CondE, noShared)
	a.Op(Add, R9, RCX, true)
	for k := int32(0); k < 2; k++ {
		next := a.NewLabel()
		a.CmpMem(R8, R9, k*esz+l.SharedShape, true)
		a.Jcc(CondNE, next)
		a.LoadU32(RCX, R9, k*esz+l.SharedKey)
		a.Op(Cmp, RCX, RDX, false)
		a.Jcc(CondNE, next)
		if k != 0 {
			a.OpImm(Add, R9, esz, true)
		}
		a.Jmp(found)
		a.Bind(next)
	}
	a.Bind(noShared)
	// None for the shape and the key: the object's own plain data
	// property, of an ordinary object's table of no index, found by
	// its keys as the handlers' scan finds it.
	own, ownLoop, ownNext := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Jmp(own)
	a.Bind(fail)
	a.JmpReg(RAX)
	a.Bind(own)
	a.Bind(ownW)
	a.Load(R8, RSI, l.ObjShape)
	// An object with no layout -- no property and no prototype, as
	// Object.create(null) makes one -- is the handler's.
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	// A layout RegExp's fast paths trust (pristine) is Go's to write.
	a.TestMem8(R8, l.ShapePristine, 0xFF)
	a.Jcc(CondNE, fail)
	a.LoadU8(R9, RSI, l.ObjClass)
	a.OpImm(Cmp, R9, int32(l.ClassObject), false)
	a.Jcc(CondNE, fail)
	indexed := a.NewLabel()
	a.CmpMemImm8(R8, l.ShapeIndex, 0)
	a.Jcc(CondNE, indexed)
	a.LoadU32(R9, RSI, l.ObjValn)
	a.Load(RCX, R8, l.ShapeKeys)
	a.Bind(ownLoop)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, deep)
	a.LoadU32(R8, RCX, l.KeyKey)
	a.Op(Cmp, R8, RDX, false)
	a.Jcc(CondNE, ownNext)
	a.LoadU8(R8, RCX, l.KeyFlags)
	a.OpImm(And, R8, int32(l.KeyOdd|l.KeyWritable), false)
	a.OpImm(Cmp, R8, int32(l.KeyWritable), false)
	a.Jcc(CondNE, fail)
	a.LoadU32(R8, RSI, l.ObjValn)
	a.Op(Sub, R8, R9, true)
	a.ShiftImm(Shl, R8, 4, true)
	a.AddMem(R8, RSI, l.ObjValp)
	a.MovRR(RAX, R8)
	a.JmpReg(R14)
	a.Bind(ownNext)
	a.OpImm(Add, RCX, l.KeySize, true)
	a.OpImm(Sub, R9, 1, true)
	a.Jmp(ownLoop)
	// An indexed table's: the key found as the handlers' indexFind
	// finds it -- the index's recent entry for the key, confirmed by
	// the table; else the slots from the key's home on, what they say
	// remembered in the recent entry -- a plain data property's.
	{
		slots, loop, hit, none, remember, found := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(indexed)
		// R8 the shape's index, R9 the recent entry.
		a.Load(R8, R8, l.ShapeIndex)
		a.MovRR32(RCX, RDX)
		a.OpImm(And, RCX, 15, false)
		a.LeaIdx(R9, R8, RCX, 8, l.IdxRecent)
		a.CmpMem(RDX, R9, 0, false)
		a.Jcc(CondNE, slots)
		a.LoadS32(RCX, R9, 4)
		a.Jmp(remember)
		a.Bind(slots)
		// R9 the entries, R8 their mask, RCX the entry.
		a.Load(R9, R8, l.IdxSlots)
		a.Load(R8, R8, l.IdxSlots+8)
		a.OpImm(Sub, R8, 1, true)
		a.MovImm(RCX, uint64(uint32(l.SlotHomeMul)))
		a.Imul32(RCX, RDX)
		a.ShiftImm(Shr, RCX, uint8(l.SlotHomeShift), false)
		a.Store(RDI, l.CtxScratch+80, R14)
		a.Bind(loop)
		a.Op(And, RCX, R8, true)
		a.LoadIdx(R14, R9, RCX, 8, 0)
		a.Op(Cmp, R14, RDX, false)
		a.Jcc(CondE, hit)
		a.ShiftImm(Shr, R14, 32, true)
		a.OpImm(Cmp, R14, l.SlotEmpty, false)
		a.Jcc(CondE, none)
		a.OpImm(Add, RCX, 1, true)
		a.Jmp(loop)
		a.Bind(hit)
		a.LeaIdx(R14, R9, RCX, 8, 0)
		a.LoadS32(RCX, R14, 4)
		a.Load(R14, RDI, l.CtxScratch+80)
		a.Op(Test, RCX, RCX, true)
		rem := a.NewLabel()
		a.Jcc(CondNS, rem)
		a.Bind(none)
		a.Load(R14, RDI, l.CtxScratch+80)
		a.MovImm(RCX, ^uint64(0))
		a.Bind(rem)
		// What the slots say, remembered: the key and its position or
		// -1.
		a.Load(R8, RSI, l.ObjShape)
		a.Load(R8, R8, l.ShapeIndex)
		a.MovRR32(R9, RDX)
		a.OpImm(And, R9, 15, false)
		a.LeaIdx(R9, R8, R9, 8, l.IdxRecent)
		a.Store32(R9, 0, RDX)
		a.Store32(R9, 4, RCX)
		a.Bind(remember)
		// RCX the position: checked against the table.
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondS, deep)
		a.LoadU32(R9, RSI, l.ObjValn)
		a.Op(Cmp, RCX, R9, true)
		a.Jcc(CondAE, deep)
		a.Load(R8, RSI, l.ObjShape)
		a.Load(R8, R8, l.ShapeKeys)
		a.LeaIdx(R8, R8, RCX, 8, 0)
		a.CmpMem(RDX, R8, l.KeyKey, false)
		a.Jcc(CondNE, deep)
		a.LoadU8(R9, R8, l.KeyFlags)
		a.OpImm(And, R9, int32(l.KeyOdd|l.KeyWritable), false)
		a.OpImm(Cmp, R9, int32(l.KeyWritable), false)
		a.Jcc(CondNE, fail)
		a.Bind(found)
		a.ShiftImm(Shl, RCX, 4, true)
		a.AddMem(RCX, RSI, l.ObjValp)
		a.MovRR(RAX, RCX)
		a.JmpReg(R14)
	}
	a.Bind(found)
	a.Load(RCX, R9, l.SharedCell)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, nocell)
	a.TestMem8(RCX, l.CellValid, 0xFF)
	a.Jcc(CondE, fail)
	a.Load(RSI, R9, l.SharedP2)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, fail)
	a.Jmp(have)
	a.Bind(nocell)
	a.Load(RCX, R9, l.SharedP1)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, have)
	a.Load(R8, RCX, l.ObjShape)
	a.CmpMem(R8, R9, l.SharedS1, true)
	a.Jcc(CondNE, fail)
	a.Load(R8, R9, l.SharedP2)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, p1)
	a.Load(RDX, R8, l.ObjShape)
	a.CmpMem(RDX, R9, l.SharedS2, true)
	a.Jcc(CondNE, fail)
	a.MovRR(RSI, R8)
	a.Jmp(have)
	a.Bind(p1)
	a.MovRR(RSI, RCX)
	a.Bind(have)
	a.LoadS32(R8, R9, l.SharedIdx)
	a.ShiftImm(Shl, R8, 4, true)
	a.AddMem(R8, RSI, l.ObjValp)
	a.JmpReg(R14)
	// An addition the realm's cache holds, to an object extensible
	// and of its prototype in its layout: its set's entries, by the
	// shape and the key; its chain the entry's, each prototype the
	// one it names, of its shape, none past the last; made by the
	// set routine's addition with the entry's next shape in R8.
	{
		dsz := l.DeepSize
		dfound, chain, chainEnd := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(deep)
		a.LoadU16(RBX, RSI, l.ObjFlags)
		a.OpImm(And, RBX, int32(l.FlagExtensible|l.FlagPolyProto), false)
		a.OpImm(Cmp, RBX, int32(l.FlagExtensible), false)
		a.Jcc(CondNE, fail)
		a.Load(R8, RSI, l.ObjShape)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, fail)
		a.LoadU32(R9, R8, l.ShapeNum)
		a.MovRR32(RCX, RDX)
		a.ShiftImm(Shl, RCX, 24, true)
		a.Op(Xor, R9, RCX, true)
		a.MovImm(RCX, 0x9e3779b97f4a7c15)
		a.Imul(R9, RCX)
		a.ShiftImm(Shr, R9, uint8(64-l.SharedBits+l.DeepWaysLog), true)
		a.ShiftImm(Shl, R9, uint8(l.DeepWaysLog), true)
		a.MovImm(RCX, uint64(dsz))
		a.Imul(R9, RCX)
		a.Load(RCX, RDI, l.CtxRT)
		a.Load(RCX, RCX, l.RtRealm)
		a.Load(RCX, RCX, l.RealmDeep)
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondE, fail)
		a.Op(Add, R9, RCX, true)
		for k := int32(0); k < 1<<l.DeepWaysLog; k++ {
			next := a.NewLabel()
			a.LoadU32(RBX, R9, k*dsz+l.DeepKey)
			a.Op(Cmp, RBX, RDX, false)
			a.Jcc(CondNE, next)
			a.CmpMem(R8, R9, k*dsz+l.DeepFrom, true)
			a.Jcc(CondNE, next)
			if k != 0 {
				a.OpImm(Add, R9, k*dsz, true)
			}
			a.Jmp(dfound)
			a.Bind(next)
		}
		a.Jmp(fail)
		a.Bind(dfound)
		a.Load(RBX, R8, l.ShapeProto)
		a.LoadS32(RCX, R9, l.DeepN)
		a.Lea(R8, R9, l.DeepUp)
		a.Bind(chain)
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondE, chainEnd)
		a.CmpMem(RBX, R8, 0, true)
		a.Jcc(CondNE, fail)
		a.Load(RDX, RBX, l.ObjShape)
		a.CmpMem(RDX, R8, l.DeepShapes-l.DeepUp, true)
		a.Jcc(CondNE, fail)
		a.LoadU16(RDX, RBX, l.ObjFlags)
		a.OpImm(And, RDX, int32(l.FlagPolyProto), false)
		a.Jcc(CondNE, fail)
		a.Load(RBX, RBX, l.ObjShape)
		a.Load(RBX, RBX, l.ShapeProto)
		a.OpImm(Add, R8, 8, true)
		a.OpImm(Sub, RCX, 1, true)
		a.Jmp(chain)
		a.Bind(chainEnd)
		a.Op(Test, RBX, RBX, true)
		a.Jcc(CondNE, fail)
		a.Load(R8, R9, l.DeepNext)
		a.Jmp(add)
	}
}

// layProtoRoutine lays protoRoutine's routine.
func (c *Compiler) layProtoRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	noCell, p1Holder, poly, none, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	entry := a.NewLabel()
	a.Bind(c.proto)
	a.Bind(entry)
	a.Load(R8, RCX, l.CacheShape)
	a.CmpMem(R8, RSI, l.ObjShape, true)
	a.Jcc(CondNE, poly)
	a.LoadU8(R8, RCX, l.CacheGetter)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, none)
	a.Load(R8, RCX, l.CacheCell)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, noCell)
	a.LoadU8(R8, R8, l.CellValid)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, none)
	a.Load(RSI, RCX, l.CacheP2)
	a.JmpReg(R14)
	a.Bind(noCell)
	a.Load(R8, RCX, l.CacheP1)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, done)
	a.Load(R9, R8, l.ObjShape)
	a.CmpMem(R9, RCX, l.CacheS1, true)
	a.Jcc(CondNE, none)
	a.Load(R9, RCX, l.CacheP2)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, p1Holder)
	a.Load(RDX, R9, l.ObjShape)
	a.CmpMem(RDX, RCX, l.CacheS2, true)
	a.Jcc(CondNE, none)
	a.MovRR(RSI, R9)
	a.JmpReg(R14)
	a.Bind(p1Holder)
	a.MovRR(RSI, R8)
	a.JmpReg(R14)
	a.Bind(poly)
	c.polyEntry(none, done, entry)
	a.Bind(none)
	// The entry for dictionary objects, met after the code was
	// compiled: read, if it can be, as the code reads it.
	c.jmpTo(c.dictMissRoutine())
	a.Bind(done)
	a.JmpReg(R14)
}

// layPrimRoutine lays primRoutine's routine.
func (c *Compiler) layPrimRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	num, have, fail := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(c.prim)
	a.Store(RDI, l.CtxScratch+104, RAX)
	a.Store(RDI, l.CtxScratch+112, R14)
	a.Load(RSI, RDI, l.CtxRT)
	a.Load(RSI, RSI, l.RtRealm)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondB, num)
	a.MovRR(RCX, R9)
	a.Op(Xor, RCX, R10, true)
	a.ShiftImm(Shr, RCX, 16, true)
	a.Jcc(CondNE, fail)
	a.MovZX8(RCX, R9)
	a.OpImm(Cmp, RCX, int32(l.KindString), false)
	a.Jcc(CondNE, fail)
	a.Load(R8, RDI, l.CtxProtoStr)
	a.Jmp(have)
	a.Bind(num)
	a.Load(R8, RDI, l.CtxProtoNum)
	a.Bind(have)
	a.LoadIdx(R8, RSI, R8, 1, 0)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, fail)
	// Its entry, primProps[key&63], of this prototype and its shape.
	a.MovRR32(RCX, RDX)
	a.OpImm(And, RCX, 63, false)
	a.MovImm(R9, uint64(l.PrimSize))
	a.Imul(RCX, R9)
	a.AddMem(RCX, RDI, l.CtxPrimProps)
	a.Op(Add, RCX, RSI, true)
	a.LoadU32(R9, RCX, l.PrimKey)
	a.Op(Cmp, R9, RDX, false)
	a.Jcc(CondNE, fail)
	a.CmpMem(R8, RCX, l.PrimProto, true)
	a.Jcc(CondNE, fail)
	a.Load(R9, RCX, l.PrimShape)
	a.CmpMem(R9, R8, l.ObjShape, true)
	a.Jcc(CondNE, fail)
	a.LoadS32(R9, RCX, l.PrimIdx)
	a.ShiftImm(Shl, R9, 4, true)
	a.AddMem(R9, R8, l.ObjValp)
	a.Store(RDI, l.CtxScratch+88, R9)
	// The receiver, R[B], to A+1.
	a.Load(RDX, RDI, l.CtxScratch+104)
	a.MovRR(RCX, RDX)
	a.ShiftImm(Shr, RCX, 32, true)
	a.MovRR32(RDX, RDX)
	a.LoadIdx(R9, R12, RCX, 1, 0)
	a.LoadIdx(R8, R12, RCX, 1, 8)
	a.LeaIdx(RAX, R12, RDX, 1, 16)
	c.storeAt()
	// The method to A.
	a.Load(RCX, RDI, l.CtxScratch+88)
	a.Load(R9, RCX, 0)
	a.Load(R8, RCX, 8)
	a.Load(RDX, RDI, l.CtxScratch+104)
	a.MovRR32(RDX, RDX)
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	c.storeAt()
	a.Load(R14, RDI, l.CtxScratch+112)
	a.JmpReg(R14)
	a.Bind(fail)
	a.JmpMem(RDI, l.CtxScratch+96)
}

// layTypeofOdd is jumpTypeof's value of no type typeof names, at k's label 0: an
// uninitialized binding's the handler's (its label 2), any other its label 1.
func (c *Compiler) layTypeofOdd(k *coldItem) {
	a := &c.a
	l := c.l
	odd, other, miss := k.lab(0), k.lab(1), k.lab(2)
	a.Bind(odd)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondB, other)
	a.MovZX8(RCX, R9)
	a.OpImm(Cmp, RCX, int32(l.KindUndefined), false)
	a.Jcc(CondB, miss)
	a.Jmp(other)
}

// layStepBound is step's bound that is no number, at k's label 0: k.s's slots written
// back, on at the partner's, k.pc+1.
func (c *Compiler) layStepBound(k *coldItem) {
	a := &c.a
	cont, pc, snap := k.lab(0), int(k.pc), c.snapOf(k.n)
	a.Bind(cont)
	c.writeBack(snap)
	a.Jmp(c.pcLabel(pc + 1))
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
	a.LeaLabel(R14, store)
	filling := a.NewLabel()
	if mega {
		// A site that has not given up its entries yet (MaxFills):
		// its misses the handler's, which fills them (layMegaRead).
		a.LoadU8(R8, RCX, l.CacheFills)
		a.OpImm(Cmp, R8, int32(l.MaxFills), false)
		a.Jcc(CondB, filling)
	} else {
		a.LeaLabel(RAX, miss)
		c.jmpTo(routine)
		return
	}
	// A site that has given up its entries: the object's own property
	// written in place where the entries find nothing.
	megaW := a.NewLabel()
	a.LeaLabel(RAX, megaW)
	c.jmpTo(routine)
	a.Bind(megaW)
	a.MovImm(RDX, uint64(key))
	a.LeaLabel(R14, store)
	if goMiss >= 0 {
		a.LeaLabel(RAX, goMiss)
	} else {
		a.LeaLabel(RAX, miss)
	}
	c.jmpTo(c.megaWriteRoutine())
	a.Bind(filling)
	a.LeaLabel(RAX, miss)
	c.jmpTo(routine)
}

// layLengthStr is getLength's string at k's label 0: its length, on at its label 2,
// anything else its label 1.
func (c *Compiler) layLengthStr(k *coldItem) {
	a := &c.a
	l := c.l
	str, miss, num := k.lab(0), k.lab(1), k.lab(2)
	a.Bind(str)
	a.MovImm(RCX, l.StringWord)
	a.Op(Cmp, R9, RCX, true)
	a.Jcc(CondNE, miss)
	a.Load(RCX, R8, l.StrLen)
	a.Jmp(num)
}

// layIndexTyped is getIndex's typed array's element at k's label 0: the site's one
// element type (k.b>>1) read in line where k.b&1, else the typed routine at
// its label 4, the lattice's byte at k.n.
func (c *Compiler) layIndexTyped(k *coldItem) {
	a := &c.a
	other, merge, miss, zero, routine := k.lab(0), k.lab(1), k.lab(2), k.lab(3), k.lab(4)
	inline, kind, pc := k.b&1 != 0, uint8(k.b>>1), int(k.pc)
	a.Bind(other)
	if inline {
		generic := a.NewLabel()
		c.typedReadInlineStamped(kind, generic)
		LeaData(a, RCX, zero)
		a.Jmp(merge)
		a.Bind(generic)
	}
	c.latticeAt(R9, pc)
	if id := c.routineOf(routine); id >= 0 {
		if off, ok := c.ctxRoutine(id); ok {
			a.EmitRoutine2(merge, miss, off)
			return
		}
	}
	a.LeaLabel(R14, merge)
	a.LeaLabel(RAX, miss)
	c.jmpTo(routine)
}

// layIndexLearn is getIndex's record of an Array read at k's label 0, on at its label 1.
func (c *Compiler) layIndexLearn(k *coldItem) {
	a := &c.a
	l := c.l
	learn, back := k.lab(0), k.lab(1)
	a.Bind(learn)
	a.LoadU8(R8, RDX, 0)
	a.OpImm(Or, R8, int32(l.ElemArray), false)
	a.Store8(RDX, 0, R8)
	a.Jmp(back)
}

// layJmpTo is a jump at k's label 0 to its label 1.
func (c *Compiler) layJmpTo(k *coldItem) {
	a := &c.a
	other, miss := k.lab(0), k.lab(1)
	a.Bind(other)
	a.Jmp(miss)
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
		a.SSEOp(MovAPD, 0, xc)
	} else {
		a.Load(R9, R12, slotOff(C))
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, miss)
		a.MovQToX(0, R9)
	}
	if inline {
		generic := a.NewLabel()
		c.typedWriteInlineStamped(kind, generic)
		a.Jmp(done)
		a.Bind(generic)
	}
	c.latticeAt(R9, pc)
	if id := c.routineOf(routine); id >= 0 {
		if off, ok := c.ctxRoutine(id); ok {
			a.EmitRoutine2(done, miss, off)
			return
		}
	}
	a.LeaLabel(R14, done)
	a.LeaLabel(RAX, miss)
	c.jmpTo(routine)
}
