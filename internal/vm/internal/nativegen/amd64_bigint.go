package nativegen

import (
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
	g.checkTagRef(hi, lo, RCX, ncHeapBigBits, g.exit)
	a.Op(Test, hi, hi, false)
	a.Jcc(CondE, g.exit)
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
	a.Load(RDX, RDI, ncCageBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.Load(R9, RDI, ncHeapBigBits)
	a.Op(Or, R9, RCX, true)
	g.storeRegA(R9)
}
