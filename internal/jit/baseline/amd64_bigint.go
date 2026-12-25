//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// The amd64 compiler's BigInt templates (bigint.go): the native handlers'
// fast paths of BigInts held in their Values (nativegen's bigShort,
// bigArith, bigStoreA, bigCmp, typedBigRead and typedBigWrite), and the
// operators the handlers leave to Go -- bitwise ones, shifts, division and
// remainder -- made of the same unpacked 128-bit integers.

// bigOperand puts in lo and hi, a 128-bit two's complement integer, the
// BigInt register r holds in its Value: one of the int64 range, and where
// wide one past it; anything else goes to miss. It uses RDX and RCX.
func (c *Compiler) bigOperand(r uint16, lo, hi Reg, wide bool, miss Label) {
	c.a.Load(lo, R12, slotOff(r))
	c.a.Load(RDX, R12, slotOff(r)+8)
	c.bigWords(lo, hi, wide, miss)
}

// bigWords is bigOperand of the Value whose number word is in lo and whose
// pointer word is in RDX.
func (c *Compiler) bigWords(lo, hi Reg, wide bool, miss Label) {
	a := &c.a
	l := c.l
	low := l.ShortBigLowBits
	notInt, done := a.NewLabel(), a.NewLabel()
	if !wide {
		notInt = miss
	}
	a.MovImm(RCX, l.ShortIntBase)
	a.Op(Cmp, lo, RCX, true)
	a.Jcc(CondB, notInt)
	// The low bits from the number word, the high ones the byte of the
	// table the pointer word points at.
	a.ShiftImm(Shl, lo, 64-low, true)
	a.ShiftImm(Shr, lo, 64-low, true)
	a.Load(RCX, RDI, l.CtxBigHigh)
	a.Op(Sub, RDX, RCX, true)
	a.ShiftImm(Shl, RDX, low, true)
	a.Op(Or, lo, RDX, true)
	a.MovRR(hi, lo)
	a.ShiftImm(Sar, hi, 63, true)
	a.Bind(done)
	if !wide {
		return
	}
	c.laterK(coldItem{f: ckBigWordsWide, l: labs(notInt, miss, done), r: [2]uint16{uint16(lo), uint16(hi)}})
}

// layBigWordsWide is bigWords' wide path, k's labels notInt, miss and
// done, its registers lo and hi.
func (c *Compiler) layBigWordsWide(k *coldItem) {
	a := &c.a
	l := c.l
	low := l.ShortBigLowBits
	notInt, miss, done := k.lab(0), k.lab(1), k.lab(2)
	lo, hi := Reg(k.r[0]), Reg(k.r[1])
	// One past the int64 range: the low bits of its 65 from the
	// number word, the next ones and the 65th the byte of the wide
	// table.
	a.Bind(notInt)
	a.MovImm(RCX, l.ShortBigBase)
	a.Op(Cmp, lo, RCX, true)
	a.Jcc(CondB, miss)
	a.ShiftImm(Shl, lo, 64-low, true)
	a.ShiftImm(Shr, lo, 64-low, true)
	a.Load(RCX, RDI, l.CtxBigHighX)
	a.Op(Sub, RDX, RCX, true)
	a.MovRR(hi, RDX)
	a.ShiftImm(Shr, hi, 64-low, true)
	a.ShiftImm(Shl, hi, 63, true)
	a.ShiftImm(Sar, hi, 63, true)
	a.OpImm(And, RDX, 1<<(64-low)-1, true)
	a.ShiftImm(Shl, RDX, low, true)
	a.Op(Or, lo, RDX, true)
	a.Jmp(done)
}

// bigStore stores the 128-bit integer R8:R9 to register A as a BigInt held
// in its Value: of the int64 range where R8 is R9's sign, else, where
// wide, one past it where R8 is 0 (2^63 up) or -1 (below -2^63, -2^64
// not); anything else goes to miss. It uses RCX and RDX.
func (c *Compiler) bigStore(A uint16, wide bool, miss Label) {
	a := &c.a
	l := c.l
	low := l.ShortBigLowBits
	past, done := a.NewLabel(), a.NewLabel()
	if !wide {
		past = miss
	}
	a.MovRR(RDX, R9)
	a.ShiftImm(Sar, RDX, 63, true)
	a.Op(Cmp, RDX, R8, true)
	a.Jcc(CondNE, past)
	a.MovRR(R8, R9)
	a.ShiftImm(Shr, R8, low, true)
	a.AddMem(R8, RDI, l.CtxBigHigh)
	a.MovImm(RCX, l.ShortIntBase)
	a.Bind(done)
	a.ShiftImm(Shl, R9, 64-low, true)
	a.ShiftImm(Shr, R9, 64-low, true)
	a.Op(Or, R9, RCX, true)
	c.cache.drop(A)
	c.storeNumPtr(A)
	if !wide {
		return
	}
	c.laterK(coldItem{f: ckBigStoreWide, l: labs(past, miss, done)})
}

// layBigStoreWide is bigStore's wide path, k's labels past, miss and done.
func (c *Compiler) layBigStoreWide(k *coldItem) {
	a := &c.a
	l := c.l
	low := l.ShortBigLowBits
	past, miss, done := k.lab(0), k.lab(1), k.lab(2)
	pos, store := a.NewLabel(), a.NewLabel()
	a.Bind(past)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, pos)
	a.OpImm(Cmp, R8, -1, true)
	a.Jcc(CondNE, miss)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, miss)
	a.MovImm(R8, 1<<(64-low))
	a.Jmp(store)
	a.Bind(pos)
	a.Op(Xor, R8, R8, false)
	a.Bind(store)
	a.MovRR(RDX, R9)
	a.ShiftImm(Shr, RDX, low, true)
	a.Op(Add, R8, RDX, true)
	a.AddMem(R8, RDI, l.CtxBigHighX)
	a.MovImm(RCX, l.ShortBigBase)
	a.Jmp(done)
}

// bigArith is R[A] = R[B] op R[C] of two BigInts held in their Values,
// whose answer is one too: of the int64 range alone where not wide. A
// product, a quotient and a remainder are of two of the int64 range; a
// shift's count from 0 to 63.
func (c *Compiler) bigArith(pc int, w bytecode.RInstr, k bigKind, wide bool) bool {
	A, B, C := w.A(), w.B(), w.C()
	if c.cache.find(B) >= 0 || c.cache.find(C) >= 0 {
		return false
	}
	a := &c.a
	// Whatever the fast path does not make, Go's operator in the code's
	// generic path.
	end := a.NewLabel()
	miss := c.bigGeneric(pc, w, end)
	in := wide && k != bigMul && k != bigDiv && k != bigMod
	c.bigOperand(B, R9, R8, in, miss)
	c.bigOperand(C, RSI, RAX, in, miss)
	shiftCount := func() {
		// The count, from 0 to 63, in RCX.
		a.Op(Test, RAX, RAX, true)
		a.Jcc(CondNE, miss)
		a.OpImm(Cmp, RSI, 63, true)
		a.Jcc(CondA, miss)
		a.MovRR(RCX, RSI)
	}
	switch k {
	case bigAdd:
		a.Op(Add, R9, RSI, true)
		a.Op(amd64.Adc, R8, RAX, true)
	case bigSub:
		a.Op(Sub, R9, RSI, true)
		a.Op(amd64.Sbb, R8, RAX, true)
	case bigMul:
		a.MovRR(RAX, R9)
		a.ImulWide(RSI)
		a.MovRR(R9, RAX)
		a.MovRR(R8, RDX)
	case bigAnd:
		a.Op(And, R9, RSI, true)
		a.Op(And, R8, RAX, true)
	case bigOr:
		a.Op(Or, R9, RSI, true)
		a.Op(Or, R8, RAX, true)
	case bigXor:
		a.Op(Xor, R9, RSI, true)
		a.Op(Xor, R8, RAX, true)
	case bigShl:
		done := a.NewLabel()
		shiftCount()
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondE, done)
		a.MovRR(RDX, R9)
		a.ShiftCL(Shl, R9, true)
		a.ShiftCL(Shl, R8, true)
		// The low word's bits past the count, into the high word: a shift
		// by 64 less it, modulo 64.
		a.MovImm(RCX, 64)
		a.Op(Sub, RCX, RSI, false)
		a.ShiftCL(Shr, RDX, true)
		a.Op(Or, R8, RDX, true)
		a.Bind(done)
	case bigSar:
		done := a.NewLabel()
		shiftCount()
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondE, done)
		a.MovRR(RDX, R8)
		a.ShiftCL(Shr, R9, true)
		a.ShiftCL(Sar, R8, true)
		a.MovImm(RCX, 64)
		a.Op(Sub, RCX, RSI, false)
		a.ShiftCL(Shl, RDX, true)
		a.Op(Or, R9, RDX, true)
		a.Bind(done)
	case bigDiv, bigMod:
		// Of a divisor neither 0 nor -1, which IDIV would fault on with
		// the least int64.
		a.Op(Test, RSI, RSI, true)
		a.Jcc(CondE, miss)
		a.OpImm(Cmp, RSI, -1, true)
		a.Jcc(CondE, miss)
		a.MovRR(RAX, R9)
		a.Cqo()
		a.Idiv(RSI)
		if k == bigDiv {
			a.MovRR(R9, RAX)
		} else {
			a.MovRR(R9, RDX)
		}
		a.MovRR(R8, R9)
		a.ShiftImm(Sar, R8, 63, true)
	}
	c.bigStore(A, wide, miss)
	a.Bind(end)
	c.stats.Owned++
	return true
}

// lightCall calls the Go function whose func value is fn, as the handlers' light calls of Go call one (callH, with no exit),
// with the instruction w at pc: the registers the block holds kept in the
// context across it, the pinned ones put back after. Where it returns 0,
// on at fail; else at end.
func (c *Compiler) lightCall(pc int, w bytecode.RInstr, fn uint64, fail, end Label) {
	a := &c.a
	l := c.l
	after := a.NewLabel()
	for x := cacheRegs[0]; x <= c.maxX; x++ {
		a.StoreSD(RDI, l.CtxBLX+8*int32(x-cacheRegs[0]), x)
	}
	a.MovAddr(RBX, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.Store(RDI, l.CtxIP, RBX)
	a.Store(RDI, l.CtxBudget, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, l.CtxAfter, R8)
	a.MovRR(RAX, R12)
	a.MovAddr(RBX, uint64(w))
	a.MovImm(RCX, uint64(pc))
	a.MovRR(RSI, RDI)
	a.MovAddr(RDX, fn)
	a.JmpMem(RDI, l.CtxCallH)
	a.Bind(after)
	a.StoreImm(RDI, l.CtxAfter, 0)
	a.Load(R12, RDI, l.CtxRegs)
	a.Load(R13, RDI, l.CtxTable)
	a.Load(R15, RDI, l.CtxIC)
	a.Load(R11, RDI, l.CtxBudget)
	a.Load(R10, RDI, l.CtxTagBase)
	for x := cacheRegs[0]; x <= c.maxX; x++ {
		a.LoadSD(x, RDI, l.CtxBLX+8*int32(x-cacheRegs[0]))
	}
	a.Op(Test, RAX, RAX, false)
	a.Jcc(CondE, fail)
	a.Jmp(end)
}

// bigCmp is a compare-and-branch of two BigInts held in their Values, A
// with B (B with A where swap), compared as 128-bit integers, the jump
// taken on cond: the flags made an unsigned compare's, the high words'
// signed compare made one by their sign bits flipped.
func (c *Compiler) bigCmp(pc int, w bytecode.RInstr, swap bool, cond bcond) bool {
	A, B := w.A(), w.B()
	if c.cache.find(A) >= 0 || c.cache.find(B) >= 0 {
		return false
	}
	a := &c.a
	miss := c.miss(pc, w)
	if c.bigHeap(pc) {
		miss = c.goMiss(pc, w, true)
	}
	c.flush()
	c.bigOperand(A, R9, R8, true, miss)
	c.bigOperand(B, RSI, RAX, true, miss)
	x0, x1, y0, y1 := R9, R8, RSI, RAX
	if swap {
		x0, x1, y0, y1 = RSI, RAX, R9, R8
	}
	hiSame, done := a.NewLabel(), a.NewLabel()
	a.Op(Cmp, x1, y1, true)
	a.Jcc(CondE, hiSame)
	a.MovImm(RCX, 1<<63)
	a.Op(Xor, x1, RCX, true)
	a.Op(Xor, y1, RCX, true)
	a.Op(Cmp, x1, y1, true)
	a.Jmp(done)
	a.Bind(hiSame)
	a.Op(Cmp, x0, y0, true)
	a.Bind(done)
	c.jump(pc, w, pc+1+int(w.SC()), cond)
	c.cache.reset()
	c.stats.Owned++
	return true
}

// typedView puts in R8 the typed array data of the object at RSI where
// it is a typed array of the views' epoch of kind, and RCX, the index, is
// within its length; anything else goes to miss. It uses RDX.
func (c *Compiler) typedView(kind uint8, write bool, miss Label) {
	a := &c.a
	l := c.l
	a.LoadU8(RDX, RSI, l.ObjClass)
	a.OpImm(Cmp, RDX, int32(l.ClassTyped), false)
	a.Jcc(CondNE, miss)
	a.LoadU16(RDX, RSI, l.ObjFlags)
	a.OpImm(And, RDX, int32(l.FlagHasData), false)
	a.Jcc(CondE, miss)
	a.Load(R8, RSI, l.ObjExtData)
	a.CmpMem(R8, RDI, l.CtxTypedType, true)
	a.Jcc(CondNE, miss)
	a.Load(R8, RSI, l.ObjExtData+8)
	a.Load(RDX, RDI, l.CtxTypedEpoch)
	a.Load(RDX, RDX, 0)
	a.CmpMem(RDX, R8, l.TEpoch, true)
	a.Jcc(CondNE, miss)
	a.CmpMem(RCX, R8, l.TLength, true)
	a.Jcc(CondAE, miss)
	a.LoadU8(RDX, R8, l.TKind)
	a.OpImm(Cmp, RDX, int32(kind), false)
	a.Jcc(CondNE, miss)
	if write {
		a.LoadU8(RDX, R8, l.TReadonly)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondNE, miss)
	}
}

// bigElemRead is get_index's R[A] = R[B][R[C]] (get_index_imm's index the
// immediate C) of a BigInt64Array or a BigUint64Array of kind, the site's
// one, the element made a BigInt held in its Value; anything else its
// handler's.
func (c *Compiler) bigElemRead(pc int, w bytecode.RInstr, imm bool, kind uint8) bool {
	a := &c.a
	A, B, C := w.A(), w.B(), w.C()
	c.room(1)
	miss := c.miss(pc, w)
	var xc XReg
	if !imm {
		xc = c.num(C, miss)
	}
	c.object(B, miss)
	if imm {
		a.MovImm(RCX, uint64(C))
	} else {
		c.index(RCX, xc, miss)
	}
	c.typedView(kind, false, miss)
	a.Load(R8, R8, c.l.TData)
	a.LoadIdx(R9, R8, RCX, 8, 0)
	if kind == c.l.ElemBigU64 {
		a.Op(Xor, R8, R8, false)
	} else {
		a.MovRR(R8, R9)
		a.ShiftImm(Sar, R8, 63, true)
	}
	c.bigStore(A, true, miss)
	c.stats.Owned++
	return true
}

// bigElemWrite is set_index's R[A][R[B]] = R[C] (set_index_imm's index the
// immediate B) of a BigInt64Array or a BigUint64Array of kind, the site's
// one, and a BigInt held in its Value: its low 64 bits, ToBigInt64's and
// ToBigUint64's wrapping. Anything else its handler's.
func (c *Compiler) bigElemWrite(pc int, w bytecode.RInstr, imm bool, kind uint8) bool {
	a := &c.a
	A, B, C := w.A(), w.B(), w.C()
	if c.cache.find(C) >= 0 {
		return false
	}
	c.room(1)
	miss := c.miss(pc, w)
	var xb XReg
	if !imm {
		xb = c.num(B, miss)
	}
	c.bigOperand(C, RAX, R8, true, miss)
	c.object(A, miss)
	if imm {
		a.MovImm(RCX, uint64(B))
	} else {
		c.index(RCX, xb, miss)
	}
	c.typedView(kind, true, miss)
	a.Load(R8, R8, c.l.TData)
	a.LeaIdx(R8, R8, RCX, 8, 0)
	a.Store(R8, 0, RAX)
	c.stats.Owned++
	return true
}

// typedReadInline reads the element at the index in RCX of the typed
// array at RSI, of kind, the site's one type, made a number, its word in
// R9, a NaN the canonical one; anything else goes to miss. It uses RDX,
// R8 and X0.
func (c *Compiler) typedReadInline(kind uint8, miss Label) {
	a := &c.a
	l := c.l
	c.typedView(kind, false, miss)
	a.Load(R8, R8, l.TData)
	float := false
	switch kind {
	case l.ElemF64:
		a.LeaIdx(R8, R8, RCX, 8, 0)
		a.LoadSD(0, R8, 0)
		float = true
	case l.ElemF32:
		a.LeaIdx(R8, R8, RCX, 4, 0)
		a.LoadU32(R9, R8, 0)
		a.MovQToX(0, R9)
		a.Cvtss2sd(0, 0)
		float = true
	case l.ElemI32:
		a.LeaIdx(R8, R8, RCX, 4, 0)
		a.LoadS32(R9, R8, 0)
	case l.ElemU32:
		a.LeaIdx(R8, R8, RCX, 4, 0)
		a.LoadU32(R9, R8, 0)
	case l.ElemI16:
		a.LeaIdx(R8, R8, RCX, 2, 0)
		a.LoadS16(R9, R8, 0)
	case l.ElemU16:
		a.LeaIdx(R8, R8, RCX, 2, 0)
		a.LoadU16(R9, R8, 0)
	case l.ElemI8:
		a.LeaIdx(R8, R8, RCX, 1, 0)
		a.LoadS8(R9, R8, 0)
	default: // U8, U8C
		a.LeaIdx(R8, R8, RCX, 1, 0)
		a.LoadU8(R9, R8, 0)
	}
	if float {
		done := a.NewLabel()
		a.SSEOp(UcomiSD, 0, 0)
		a.Jcc(CondNP, done)
		a.LoadSD(0, RDI, l.CtxNaN)
		a.Bind(done)
	} else {
		a.Cvtsi2sd(0, R9, true)
	}
	a.MovQFromX(R9, 0)
}

// typedWriteInline stores the number in X0 as the element at the index in
// RCX of the typed array at RSI, of kind, the site's one type, writable: a
// float's of the number, an integer's of its ToInt32 within 2^63 (past,
// the handler's), Uint8Clamped's of its ToUint8Clamp; anything else goes
// to miss. It uses RDX, R8, R9, X1 and X3.
func (c *Compiler) typedWriteInline(kind uint8, miss Label) {
	a := &c.a
	l := c.l
	c.typedView(kind, true, miss)
	a.Load(R8, R8, l.TData)
	switch kind {
	case l.ElemF64:
		a.LeaIdx(R8, R8, RCX, 8, 0)
		a.StoreSD(R8, 0, 0)
		return
	case l.ElemF32:
		a.Cvtsd2ss(0, 0)
		a.MovQFromX(R9, 0)
		a.LeaIdx(R8, R8, RCX, 4, 0)
		a.Store32(R8, 0, R9)
		return
	case l.ElemU8C:
		// ToUint8Clamp, as the handlers make it: NaN and what is not
		// above 0 are 0, what is not below 255 255, else the nearest
		// integer, ties to the even one.
		zero, top, put, up := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.LeaIdx(R8, R8, RCX, 1, 0)
		a.SSEOp(XorPD, 3, 3)
		a.SSEOp(UcomiSD, 0, 3)
		a.Jcc(CondP, zero)
		a.Jcc(CondBE, zero)
		a.MovImm(R9, 255)
		a.Cvtsi2sd(3, R9, true)
		a.SSEOp(UcomiSD, 0, 3)
		a.Jcc(CondAE, top)
		a.Cvttsd2si(R9, 0)
		a.Cvtsi2sd(3, R9, true)
		a.SSEOp(MovAPD, 1, 0)
		a.SSEOp(SubSD, 1, 3)
		a.MovImm(RDX, 0x3FE0000000000000)
		a.MovQToX(3, RDX)
		a.SSEOp(UcomiSD, 1, 3)
		a.Jcc(CondA, up)
		a.Jcc(CondB, put)
		a.MovRR(RDX, R9)
		a.OpImm(And, RDX, 1, false)
		a.Jcc(CondE, put)
		a.Bind(up)
		a.OpImm(Add, R9, 1, false)
		a.Jmp(put)
		a.Bind(zero)
		a.Op(Xor, R9, R9, false)
		a.Jmp(put)
		a.Bind(top)
		a.MovImm(R9, 255)
		a.Bind(put)
		a.Store8(R8, 0, R9)
		return
	}
	a.Cvttsd2si(R9, 0)
	a.OpImm(Cmp, R9, 1, true)
	a.Jcc(CondO, miss)
	switch kind {
	case l.ElemI32, l.ElemU32:
		a.LeaIdx(R8, R8, RCX, 4, 0)
		a.Store32(R8, 0, R9)
	case l.ElemI16, l.ElemU16:
		a.LeaIdx(R8, R8, RCX, 2, 0)
		a.Store16(R8, 0, R9)
	default: // U8, I8
		a.LeaIdx(R8, R8, RCX, 1, 0)
		a.Store8(R8, 0, R9)
	}
}
