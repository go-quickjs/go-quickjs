package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// bigWords replaces the Value in lo by the 128-bit integer hi:lo it is as a
// BigInt: one held in the Value, or one of the heap's of a single limb; with
// wide not set, one of the int64 range alone. Anything else exits. RCX is
// its scratch; lo and hi are neither it nor each other.
func (g *nativeGen) bigWords(lo, hi Reg, wide bool) {
	a := g.a
	onHeap, pos, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpMem(lo, RDI, ncShortBig, true)
	a.Jcc(CondB, onHeap)
	a.ShiftImm(Shl, lo, 14, true)
	a.ShiftImm(Sar, lo, 14, true)
	a.MovRR(hi, lo)
	a.ShiftImm(Sar, hi, 63, true)
	a.Jmp(done)
	a.Bind(onHeap)
	g.checkTagRef(hi, lo, RCX, bigTagHigh, g.exit)
	g.refToPtr(hi, hi, RCX)
	a.LoadU32(RCX, hi, offHdrAux32) // limbs
	a.OpImm(Cmp, RCX, 1, false)
	a.Jcc(CondNE, g.exit)
	a.Load(lo, hi, heap.HeapBigIntHdrSize)
	a.LoadU16(RCX, hi, offHdrAux16)
	a.Op(Xor, hi, hi, false)
	a.OpImm(And, RCX, 1, false)
	a.Jcc(CondE, pos)
	g.neg(lo)
	a.OpImm(Sub, hi, 1, true)
	a.Bind(pos)
	if !wide {
		a.MovRR(RCX, lo)
		a.ShiftImm(Sar, RCX, 63, true)
		a.Op(Cmp, RCX, hi, true)
		a.Jcc(CondNE, g.exit)
	}
	a.Bind(done)
}

// neg negates the 64-bit integer in r.
func (g *nativeGen) neg(r Reg) {
	g.a.OpImm(Xor, r, -1, true)
	g.a.OpImm(Add, r, 1, true)
}

// bigCmp sets the flags as an unsigned compare of A with B (of B with A
// where swap) would for two BigInts bigWords takes, which it compares as
// 128-bit integers; anything else exits. RAX is read again after.
func (g *nativeGen) bigCmp(swap bool) {
	a := g.a
	g.decB(RSI)
	a.LoadIdx(RSI, R12, RSI, 1, 0)
	g.bigCmpWith(swap)
}

// bigCmpU is bigCmp of upvalue B with A (cmpU's order).
func (g *nativeGen) bigCmpU() {
	a := g.a
	g.decB(RCX)
	a.ShiftImm(Shr, RCX, 3, true)
	g.upvalSlot(RSI, R8, R9, RCX)
	a.Load(RSI, RSI, 0)
	g.bigCmpWith(true)
}

// bigCmpWith is bigCmp with B's Value, or the upvalue's, in RSI.
func (g *nativeGen) bigCmpWith(swap bool) {
	a := g.a
	hiSame, done := a.NewLabel(), a.NewLabel()
	g.decA(R9)
	a.LoadIdx(R9, R12, R9, 1, 0)
	g.bigWords(R9, R8, true)
	g.bigWords(RSI, RAX, true)
	x0, x1, y0, y1 := R9, R8, RSI, RAX
	if swap {
		x0, x1, y0, y1 = RSI, RAX, R9, R8
	}
	a.Op(Cmp, x1, y1, true)
	a.Jcc(CondE, hiSame)
	// The high words differ: compared signed, as unsigned with the sign
	// bit flipped.
	a.MovImm(RCX, 1<<63)
	a.Op(Xor, x1, RCX, true)
	a.Op(Xor, y1, RCX, true)
	a.Op(Cmp, x1, y1, true)
	a.Jmp(done)
	a.Bind(hiSame)
	a.Op(Cmp, x0, y0, true)
	a.Bind(done)
	a.Load(RAX, RBX, 0)
}

// bigArith is R[A] = R[B] op R[C] of two BigInts bigWords takes, whose
// answer is one it takes too: a sum or a difference of any two, a product of
// two of the int64 range. Anything else exits.
func (g *nativeGen) bigArith(op SSE) {
	a := g.a
	wide := op != MulSD
	g.decB(R9)
	a.LoadIdx(R9, R12, R9, 1, 0)
	g.decC(RSI)
	a.LoadIdx(RSI, R12, RSI, 1, 0)
	g.bigWords(R9, R8, wide)
	g.bigWords(RSI, RAX, wide)
	switch op {
	case AddSD:
		a.Op(Add, R9, RSI, true)
		a.Op(Adc, R8, RAX, true)
	case SubSD:
		a.Op(Sub, R9, RSI, true)
		a.Op(Sbb, R8, RAX, true)
	case MulSD:
		a.Imul(R9, RSI)
		a.Jcc(CondO, g.exit)
		a.MovRR(R8, R9)
		a.ShiftImm(Sar, R8, 63, true)
	}
	g.bigStoreA()
}

// bigBits is R[A] = R[B] op R[C] of two BigInts bigWords takes, op a bitwise
// operator or a shift, one of a count from 0 to 63; a shift to the left whose
// magnitude is past 64 bits, and anything else, exits.
func (g *nativeGen) bigBits(op bytecode.Op) {
	a := g.a
	shift := op == bytecode.OpShl || op == bytecode.OpShr
	g.bigOperands(!shift)
	switch op {
	case bytecode.OpBitAnd, bytecode.OpBitOr, bytecode.OpBitXor:
		alu := map[bytecode.Op]ALU{bytecode.OpBitAnd: And, bytecode.OpBitOr: Or, bytecode.OpBitXor: Xor}[op]
		a.Op(alu, R9, RSI, true)
		a.Op(alu, R8, RAX, true)
	case bytecode.OpShl, bytecode.OpShr:
		a.OpImm(Cmp, RSI, 63, true)
		a.Jcc(CondA, g.exit)
		a.MovRR(RCX, RSI)
		if op == bytecode.OpShr {
			// The bits below 0's from a negative one's complement, which
			// is 0 or more.
			a.Op(Xor, R9, R8, true)
			a.ShiftCL(Shr, R9, true)
			a.Op(Xor, R9, R8, true)
			break
		}
		// The magnitude, which the shift back must give again.
		g.bigSign(R9, R8)
		a.MovRR(RDX, R9)
		a.ShiftCL(Shl, R9, true)
		a.MovRR(RAX, R9)
		a.ShiftCL(Shr, RAX, true)
		a.Op(Cmp, RAX, RDX, true)
		a.Jcc(CondNE, g.exit)
		g.bigSign(R9, R8)
	}
	g.bigStoreA()
}

// bigSign makes of the 128-bit integer sign:r, sign all its high word, the
// magnitude in r, and of a magnitude, not 0 where sign is set, the integer.
func (g *nativeGen) bigSign(r, sign Reg) {
	g.a.Op(Xor, r, sign, true)
	g.a.Op(Sub, r, sign, true)
}

// bigOperands loads R[B] as the 128-bit integer R8:R9 and R[C] as RAX:RSI
// (bigWords); with wide not set, R[C] is of the int64 range. RAX is the
// instruction before and no more after.
func (g *nativeGen) bigOperands(wide bool) {
	a := g.a
	g.decB(R9)
	a.LoadIdx(R9, R12, R9, 1, 0)
	g.decC(RSI)
	a.LoadIdx(RSI, R12, RSI, 1, 0)
	g.bigWords(R9, R8, true)
	g.bigWords(RSI, RAX, wide)
}

// bigBin is bin's R[A] = R[B] op R[C], op X, of two BigInts bigWords takes: a
// quotient or a remainder, truncated, of a divisor that is not 0. Anything
// else exits.
func (g *nativeGen) bigBin() {
	a := g.a
	rem, signed := a.NewLabel(), a.NewLabel()
	a.LoadU8(RCX, RBX, 1)
	a.OpImm(Sub, RCX, int32(bytecode.OpDiv), false)
	a.OpImm(Cmp, RCX, int32(bytecode.OpMod-bytecode.OpDiv), false)
	a.Jcc(CondA, g.exit)
	g.bigOperands(true)
	// The magnitudes, RCX the divisor's sign.
	g.bigSign(R9, R8)
	a.MovRR(RCX, RAX)
	g.bigSign(RSI, RCX)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, g.exit)
	a.MovRR(RAX, R9)
	a.Op(Xor, RDX, RDX, false)
	a.Div(RSI)
	a.LoadU8(RSI, RBX, 1)
	a.OpImm(Cmp, RSI, int32(bytecode.OpDiv), false)
	a.Jcc(CondNE, rem)
	a.MovRR(R9, RAX)
	a.Op(Xor, R8, RCX, true)
	a.Jmp(signed)
	a.Bind(rem)
	a.MovRR(R9, RDX) // of the dividend's sign
	a.Bind(signed)
	some := a.NewLabel()
	a.Op(Test, R9, R9, true)
	a.Jcc(CondNE, some)
	a.Op(Xor, R8, R8, false)
	a.Bind(some)
	g.bigSign(R9, R8)
	g.bigStoreA()
}

// bigStoreA stores the 128-bit integer R8:R9 to register A as a BigInt, held
// in its Value where it is of 50 bits and else on the heap (bigBoxA); one
// whose magnitude is past 64 bits exits. RAX is read again first.
func (g *nativeGen) bigStoreA() {
	a := g.a
	box, neg := a.NewLabel(), a.NewLabel()
	a.MovRR(RDX, R9)
	a.ShiftImm(Shl, RDX, 14, true)
	a.ShiftImm(Sar, RDX, 14, true)
	a.Op(Cmp, RDX, R9, true)
	a.Jcc(CondNE, box)
	a.ShiftImm(Sar, RDX, 63, true)
	a.Op(Cmp, RDX, R8, true)
	a.Jcc(CondNE, box)
	a.Load(RAX, RBX, 0)
	a.ShiftImm(Shl, R9, 14, true)
	a.ShiftImm(Shr, R9, 14, true)
	a.Load(RCX, RDI, ncShortBig)
	a.Op(Or, R9, RCX, true)
	g.storeRegA(R9)
	a.Bind(box)
	a.Load(RAX, RBX, 0)
	a.Op(Xor, RDX, RDX, false)
	boxed := a.NewLabel()
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, boxed)
	a.OpImm(Cmp, R8, -1, true)
	a.Jcc(CondNE, g.exit)
	a.Bind(neg)
	g.neg(R9)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, g.exit) // -2^64
	a.MovImm(RDX, 1)
	a.Bind(boxed)
	g.bigBoxA()
}

// bigBoxA stores to register A a BigInt on the heap of the one limb in R9,
// negative where RDX is 1 and not where it is 0, made in the nursery's
// current block; where that has no room, or the runtime counts its memory,
// it exits.
func (g *nativeGen) bigBoxA() {
	a := g.a
	const size = heap.HeapBigIntHdrSize + 8
	a.Load(RCX, RDI, ncRT)
	a.Load(RCX, RCX, offRtMeter)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondNE, g.exit)
	a.Load(RSI, RDI, ncHeapCursor)
	a.Load(RCX, RSI, 0) // cur
	a.Load(R8, RDI, ncHeapLimit)
	a.Load(R8, R8, 0) // lim
	a.Op(Sub, R8, RCX, true)
	a.OpImm(Cmp, R8, size, true)
	a.Jcc(CondB, g.exit)
	a.Lea(R8, RCX, size)
	a.Store(RSI, 0, R8)
	// Header: Kind=KindHeapBigInt, Flags=ColorYoung|FlagLogged, Aux16=neg, Aux32=1.
	a.ShiftImm(Shl, RDX, 16, true)
	a.MovImm(R8, uint64(heap.KindHeapBigInt)|uint64(heapColorYoung|heapFlagLogged)<<8|uint64(1)<<32)
	a.Op(Or, RDX, R8, true)
	a.Store(RCX, 0, RDX)
	a.Op(Xor, RDX, RDX, false)
	a.Store(RCX, 8, RDX) // Pad
	a.Store(RCX, heap.HeapBigIntHdrSize, R9)
	base := g.cage(RDX)
	a.Op(Sub, RCX, base, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.Load(R9, RDI, ncHeapBigBits)
	a.Op(Or, R9, RCX, true)
	g.storeRegA(R9)
}
