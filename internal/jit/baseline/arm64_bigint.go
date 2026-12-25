//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// The arm64 compiler's BigInt templates (bigint.go, amd64_bigint.go's in
// arm64's): an unpacked BigInt is a 128-bit two's complement integer in
// two registers, its low word and its high one.

// The shifted-register forms the templates use: dst = n op (m shifted by
// s), the shift LSL (0), LSR (1) or ASR (2).
func (c *Compiler) shifted(base uint32, dst, n, m Reg, kind, s uint32) {
	c.raw(base | kind<<22 | uint32(m)<<16 | (s&63)<<10 | uint32(n)<<5 | uint32(dst))
}

const (
	opAddShifted  = 0x8B000000
	opOrrShifted  = 0xAA000000
	opSubsShifted = 0xEB000000
	opAdc         = 0x9A000000
	opSbc         = 0xDA000000
	shLsl         = 0
	shLsr         = 1
	shAsr         = 2
)

// bigOperand puts in lo and hi the BigInt register r holds in its Value:
// one of the int64 range, and where wide one past it; anything else goes
// to miss. It uses x2 and x6.
func (c *Compiler) bigOperand(r uint16, lo, hi Reg, wide bool, miss Label) {
	c.ldSlot(lo, r)
	c.ldPtr(x2, r)
	c.bigWords(lo, hi, wide, miss)
}

// bigWords is bigOperand of the Value whose number word is in lo and whose
// pointer word is in x2.
func (c *Compiler) bigWords(lo, hi Reg, wide bool, miss Label) {
	a := &c.a
	l := c.l
	low := l.ShortBigLowBits
	notInt, done := a.NewLabel(), a.NewLabel()
	if !wide {
		notInt = miss
	}
	c.const64(x6, l.ShortIntBase)
	a.Cmp(lo, x6, true)
	a.BCond(LO, notInt)
	// The low bits from the number word, the high ones the byte of the
	// table the pointer word points at.
	a.Ubfx(lo, lo, 0, low)
	a.Load(x6, ctx, l.CtxBigHigh)
	a.Op(a64.Sub, x2, x2, x6, true)
	c.shifted(opOrrShifted, lo, lo, x2, shLsl, uint32(low))
	a.ShiftImm(a64.Asr, hi, lo, 63, true)
	a.Bind(done)
	if !wide {
		return
	}
	c.laterK(coldItem{f: ckBigWordsWide, l: labs(notInt, miss, done), r: [2]uint16{uint16(lo), uint16(hi)}})
}

// bigStore stores the 128-bit integer x4:x5 to register A as a BigInt held
// in its Value: of the int64 range where x4 is x5's sign, else, where
// wide, one past it where x4 is 0 (2^63 up) or -1 (below -2^63, -2^64
// not); anything else goes to miss. It uses x6.
func (c *Compiler) bigStore(A uint16, wide bool, miss Label) {
	a := &c.a
	l := c.l
	low := l.ShortBigLowBits
	past, done := a.NewLabel(), a.NewLabel()
	if !wide {
		past = miss
	}
	c.shifted(opSubsShifted, xzr, x4, x5, shAsr, 63)
	a.BCond(NE, past)
	a.ShiftImm(a64.Lsr, x4, x5, low, true)
	a.Load(x6, ctx, l.CtxBigHigh)
	a.Op(a64.Add, x4, x4, x6, true)
	c.const64(x6, l.ShortIntBase)
	a.Bind(done)
	a.Ubfx(x5, x5, 0, low)
	a.Op(a64.Orr, x5, x5, x6, true)
	c.cache.drop(A)
	c.storeNumPtr(A)
	if !wide {
		return
	}
	c.laterK(coldItem{f: ckBigStoreWide, l: labs(past, miss, done)})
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
	c.bigOperand(B, x5, x4, in, miss)
	c.bigOperand(C, x3, x1, in, miss)
	shiftCount := func(done Label) {
		// The count, from 0 to 63, in x3; none, nothing to shift.
		a.Cbnz(x1, miss, true)
		a.CmpImm(x3, 63, true)
		a.BCond(HI, miss)
		a.Cbz(x3, done, true)
		a.Neg(x6, x3, true)
	}
	switch k {
	case bigAdd:
		a.Op(a64.Adds, x5, x5, x3, true)
		c.shifted(opAdc, x4, x4, x1, 0, 0)
	case bigSub:
		a.Op(a64.Subs, x5, x5, x3, true)
		c.shifted(opSbc, x4, x4, x1, 0, 0)
	case bigMul:
		a.Smulh(x4, x5, x3)
		a.Mul(x5, x5, x3)
	case bigAnd:
		a.Op(a64.And, x5, x5, x3, true)
		a.Op(a64.And, x4, x4, x1, true)
	case bigOr:
		a.Op(a64.Orr, x5, x5, x3, true)
		a.Op(a64.Orr, x4, x4, x1, true)
	case bigXor:
		a.Op(a64.Eor, x5, x5, x3, true)
		a.Op(a64.Eor, x4, x4, x1, true)
	case bigShl:
		done := a.NewLabel()
		shiftCount(done)
		// The low word's bits past the count, into the high word: a shift
		// by 64 less it, modulo 64.
		a.ShiftReg(a64.Lsr, x6, x5, x6, true)
		a.ShiftReg(a64.Lsl, x4, x4, x3, true)
		a.Op(a64.Orr, x4, x4, x6, true)
		a.ShiftReg(a64.Lsl, x5, x5, x3, true)
		a.Bind(done)
	case bigSar:
		done := a.NewLabel()
		shiftCount(done)
		a.ShiftReg(a64.Lsl, x6, x4, x6, true)
		a.ShiftReg(a64.Lsr, x5, x5, x3, true)
		a.Op(a64.Orr, x5, x5, x6, true)
		a.ShiftReg(a64.Asr, x4, x4, x3, true)
		a.Bind(done)
	case bigDiv, bigMod:
		// Of a divisor neither 0 nor -1, whose quotient of the least
		// int64 is past the range.
		a.Cbz(x3, miss, true)
		a.CmpImm(x3, -1, true)
		a.BCond(EQ, miss)
		a.Sdiv(x6, x5, x3)
		if k == bigDiv {
			a.MovRR(x5, x6)
		} else {
			a.Msub(x5, x6, x3, x5)
		}
		a.ShiftImm(a64.Asr, x4, x5, 63, true)
	}
	c.bigStore(A, wide, miss)
	a.Bind(end)
	c.stats.Owned++
	return true
}

// lightCall calls the Go function whose func value is fn, as the handlers' light calls of Go call one (callH, with no exit,
// the func value in x26), with the instruction w at pc: the registers the
// block holds kept in the context across it, the pinned ones put back
// after, the barrier flag read again by callH. Where it returns 0, on at
// fail; else at end.
func (c *Compiler) lightCall(pc int, w bytecode.RInstr, fn uint64, fail, end Label) {
	a := &c.a
	l := c.l
	after := a.NewLabel()
	for x := cacheRegs[0]; x <= c.maxX; x++ {
		a.StoreF(ctx, l.CtxBLX+8*int32(x-cacheRegs[0]), x)
	}
	c.litOff(ip, uint64(c.t.CodeAddr), uint64(pc)*8)
	a.Store(ctx, l.CtxIP, ip)
	a.Store(ctx, l.CtxBudget, bud)
	a.Adr(x4, after)
	a.Store(ctx, l.CtxAfter, x4)
	a.Load(x1, ip, 0)
	a.MovRR(x0, rgs)
	a.MovImm(x2, uint64(pc))
	a.MovRR(x3, ctx)
	c.lit(26, fn)
	a.Load(x16, ctx, l.CtxCallH)
	a.Br(x16)
	a.Bind(after)
	a.Store(ctx, l.CtxAfter, xzr)
	a.Load(rgs, ctx, l.CtxRegs)
	a.Load(tab, ctx, l.CtxTable)
	a.Load(icr, ctx, l.CtxIC)
	a.Load(bud, ctx, l.CtxBudget)
	a.Load(tag, ctx, l.CtxTagBase)
	for x := cacheRegs[0]; x <= c.maxX; x++ {
		a.LoadF(x, ctx, l.CtxBLX+8*int32(x-cacheRegs[0]))
	}
	a.Cbz(x0, fail, false)
	a.B(end)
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
	c.bigOperand(A, x5, x4, true, miss)
	c.bigOperand(B, x3, x1, true, miss)
	x0r, x1r, y0r, y1r := x5, x4, x3, x1
	if swap {
		x0r, x1r, y0r, y1r = x3, x1, x5, x4
	}
	hiSame, done := a.NewLabel(), a.NewLabel()
	a.Cmp(x1r, y1r, true)
	a.BCond(EQ, hiSame)
	c.logic(a64.Eor, x6, x1r, 1<<63, true)
	c.logic(a64.Eor, x2, y1r, 1<<63, true)
	a.Cmp(x6, x2, true)
	a.B(done)
	a.Bind(hiSame)
	a.Cmp(x0r, y0r, true)
	a.Bind(done)
	c.jump(pc, w, pc+1+int(w.SC()), cond.i())
	c.cache.reset()
	c.stats.Owned++
	return true
}

// typedView puts in x4 the typed array data of the object at x3 where it
// is a typed array of the views' epoch of kind, writable where write, and
// x1, the index, is within its length; anything else goes to miss. It uses
// x2 and x6.
func (c *Compiler) typedView(kind uint8, write bool, miss Label) {
	a := &c.a
	l := c.l
	c.typedData(miss)
	a.LoadU8(x2, x4, l.TKind)
	a.CmpImm(x2, int64(kind), false)
	a.BCond(NE, miss)
	if write {
		a.LoadU8(x2, x4, l.TReadonly)
		a.Cbnz(x2, miss, false)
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
		a.MovImm(x1, uint64(C))
	} else {
		c.index(x1, xc, miss)
	}
	c.typedView(kind, false, miss)
	a.Load(x4, x4, c.l.TData)
	a.LoadIdx(x5, x4, x1, true)
	if kind == c.l.ElemBigU64 {
		a.MovImm(x4, 0)
	} else {
		a.ShiftImm(a64.Asr, x4, x5, 63, true)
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
	c.bigOperand(C, x8, x9, true, miss)
	c.object(A, miss)
	if imm {
		a.MovImm(x1, uint64(B))
	} else {
		c.index(x1, xb, miss)
	}
	c.typedView(kind, true, miss)
	a.Load(x4, x4, c.l.TData)
	a.AddLsl(x4, x4, x1, 3)
	a.Store(x4, 0, x8)
	c.stats.Owned++
	return true
}

// typedReadInline reads the element at the index in x1 of the typed array
// at x3, of kind, the site's one type, made a number, its word in x5, a
// NaN the canonical one; anything else goes to miss. It uses x2, x4, x6
// and D0.
func (c *Compiler) typedReadInline(kind uint8, miss Label) {
	a := &c.a
	l := c.l
	c.typedView(kind, false, miss)
	a.Load(x4, x4, l.TData)
	float := false
	switch kind {
	case l.ElemF64:
		a.AddLsl(x4, x4, x1, 3)
		a.LoadF(0, x4, 0)
		float = true
	case l.ElemF32:
		a.AddLsl(x4, x4, x1, 2)
		a.LoadS(0, x4, 0)
		a.FCvtFromSingle(0, 0)
		float = true
	case l.ElemI32:
		a.AddLsl(x4, x4, x1, 2)
		a.LoadS32(x5, x4, 0)
	case l.ElemU32:
		a.AddLsl(x4, x4, x1, 2)
		a.LoadU32(x5, x4, 0)
	case l.ElemI16:
		a.AddLsl(x4, x4, x1, 1)
		a.LoadS16(x5, x4, 0)
	case l.ElemU16:
		a.AddLsl(x4, x4, x1, 1)
		a.LoadU16(x5, x4, 0)
	case l.ElemI8:
		a.Op(a64.Add, x4, x4, x1, true)
		a.LoadS8(x5, x4, 0)
	default: // U8, U8C
		a.LoadU8Idx(x5, x4, x1)
	}
	if float {
		done := a.NewLabel()
		a.FCmp(0, 0)
		a.BCond(VC, done)
		a.LoadF(0, ctx, l.CtxNaN)
		a.Bind(done)
	} else {
		a.Scvtf(0, x5, true)
	}
	a.FMovFromF(x5, 0)
}

// typedWriteInline stores the number in D0 as the element at the index in
// x1 of the typed array at x3, of kind, the site's one type, writable: a
// float's of the number, an integer's of its ToInt32 within 2^63 (past,
// the handler's), Uint8Clamped's of its ToUint8Clamp; anything else goes
// to miss. It uses x2, x4, x5, x6 and D3.
func (c *Compiler) typedWriteInline(kind uint8, miss Label) {
	a := &c.a
	l := c.l
	c.typedView(kind, true, miss)
	a.Load(x4, x4, l.TData)
	switch kind {
	case l.ElemF64:
		a.AddLsl(x4, x4, x1, 3)
		a.StoreF(x4, 0, 0)
		return
	case l.ElemF32:
		a.FCvtToSingle(0, 0)
		a.AddLsl(x4, x4, x1, 2)
		a.StoreS(x4, 0, 0)
		return
	case l.ElemU8C:
		// ToUint8Clamp, as the handlers make it: NaN and what is not
		// above 0 are 0, what is not below 255 255, else the nearest
		// integer, ties to the even one (FRINTN).
		zero, top, put := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.FMovToF(3, xzr)
		a.FCmp(0, 3)
		a.BCond(LE, zero)
		a.MovImm(x5, 255)
		a.Scvtf(3, x5, true)
		a.FCmp(0, 3)
		a.BCond(GE, top)
		a.FRint(a64.FRintN, 3, 0)
		a.Fcvtzs(x5, 3)
		a.B(put)
		a.Bind(zero)
		a.MovImm(x5, 0)
		a.B(put)
		a.Bind(top)
		a.MovImm(x5, 255)
		a.Bind(put)
		a.Store8Idx(x4, x1, x5)
		return
	}
	a.Fcvtzs(x5, 0)
	c.eorAsr63(x6, x5)
	a.AddsImm(xzr, x6, 1, true)
	a.BCond(VS, miss)
	switch kind {
	case l.ElemI32, l.ElemU32:
		a.AddLsl(x4, x4, x1, 2)
		a.Store32(x4, 0, x5)
	case l.ElemI16, l.ElemU16:
		a.AddLsl(x4, x4, x1, 1)
		a.Store16(x4, 0, x5)
	default: // U8, I8
		a.Store8Idx(x4, x1, x5)
	}
}

// layBigWordsWide is bigWords' wide path, k's labels notInt, miss and done, its registers
// lo and hi.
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
	c.const64(x6, l.ShortBigBase)
	a.Cmp(lo, x6, true)
	a.BCond(LO, miss)
	a.Ubfx(lo, lo, 0, low)
	a.Load(x6, ctx, l.CtxBigHighX)
	a.Op(a64.Sub, x2, x2, x6, true)
	a.Sbfx(hi, x2, 64-low, 1)
	a.Ubfx(x2, x2, 0, 64-low)
	c.shifted(opOrrShifted, lo, lo, x2, shLsl, uint32(low))
	a.B(done)
}

// layBigStoreWide is bigStore's wide path, k's labels past, miss and done.
func (c *Compiler) layBigStoreWide(k *coldItem) {
	a := &c.a
	l := c.l
	low := l.ShortBigLowBits
	past, miss, done := k.lab(0), k.lab(1), k.lab(2)
	pos, store := a.NewLabel(), a.NewLabel()
	a.Bind(past)
	a.Cbz(x4, pos, true)
	a.CmpImm(x4, -1, true)
	a.BCond(NE, miss)
	a.Cbz(x5, miss, true)
	a.MovImm(x4, 1<<(64-low))
	a.B(store)
	a.Bind(pos)
	a.MovImm(x4, 0)
	a.Bind(store)
	c.shifted(opAddShifted, x4, x4, x5, shLsr, uint32(low))
	a.Load(x6, ctx, l.CtxBigHighX)
	a.Op(a64.Add, x4, x4, x6, true)
	c.const64(x6, l.ShortBigBase)
	a.B(done)
}
