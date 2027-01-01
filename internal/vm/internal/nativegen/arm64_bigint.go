package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// bigWords is amd64's: the Value in lo replaced by the 128-bit integer hi:lo
// it is as a BigInt held in the Value or of a single limb, one of the int64
// range alone with wide not set; anything else exits. rT is its scratch.
func (g *armGen) bigWords(lo, hi Reg, wide bool) {
	a := g.a
	onHeap, pos, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.cmpMem(lo, rCtx, ncShortBig)
	a.BCond(LO, onHeap)
	a.Sbfx(lo, lo, 0, 50)
	a.ShiftImm(Asr, hi, lo, 63, true)
	a.B(done)
	a.Bind(onHeap)
	a.ShiftImm(Lsr, hi, lo, 32, true)
	a.MovImm(rT, heapBigBits>>32)
	a.Cmp(hi, rT, true)
	a.BCond(NE, g.exit)
	a.AddUxtw(hi, rCage, lo, 3)
	a.LoadU32(rT, hi, offHdrAux32) // limbs
	a.CmpImm(rT, 1, false)
	a.BCond(NE, g.exit)
	a.Load(lo, hi, heap.HeapBigIntHdrSize)
	a.LoadU16(rT, hi, offHdrAux16)
	a.MovImm(hi, 0)
	a.TstImm(rT, 1, false)
	a.BCond(EQ, pos)
	a.Neg(lo, lo, true)
	a.MovImm(hi, ^uint64(0))
	a.Bind(pos)
	if !wide {
		a.ShiftImm(Asr, rT, lo, 63, true)
		a.Cmp(rT, hi, true)
		a.BCond(NE, g.exit)
	}
	a.Bind(done)
}

// u is the condition of an unsigned compare of integers.
func (c cc) u() Cond {
	return [...]Cond{ccA: HI, ccAE: HS, ccB: LO, ccBE: LS, ccNE: NE}[c]
}

// bigCmp sets the flags as an unsigned compare of A with B (of B with A
// where swap) would for two BigInts bigWords takes, which it compares as
// 128-bit integers; anything else exits.
func (g *armGen) bigCmp(swap bool) {
	g.regB(rS)
	g.a.Load(rS, rS, 0)
	g.bigCmpWith(swap)
}

// bigCmpU is bigCmp of upvalue B with A (cmpU's order).
func (g *armGen) bigCmpU() {
	a := g.a
	a.Ubfx(rC, rW, 32, 16)
	g.upvalSlot(rS, r8, r9, rC)
	a.Load(rS, rS, 0)
	g.bigCmpWith(true)
}

// bigCmpWith is bigCmp with B's Value, or the upvalue's, in rS.
func (g *armGen) bigCmpWith(swap bool) {
	a := g.a
	hiSame, done := a.NewLabel(), a.NewLabel()
	g.regA(r9)
	a.Load(r9, r9, 0)
	g.bigWords(r9, r8, true)
	g.bigWords(rS, rC, true)
	x0, x1, y0, y1 := r9, r8, rS, rC
	if swap {
		x0, x1, y0, y1 = rS, rC, r9, r8
	}
	a.Cmp(x1, y1, true)
	a.BCond(EQ, hiSame)
	// The high words differ: compared signed, as unsigned with the sign
	// bit flipped.
	a.MovImm(rT, 1<<63)
	a.Op(Eor, x1, x1, rT, true)
	a.Op(Eor, y1, y1, rT, true)
	a.Cmp(x1, y1, true)
	a.B(done)
	a.Bind(hiSame)
	a.Cmp(x0, y0, true)
	a.Bind(done)
}

// bigArith is amd64's: R[A] = R[B] op R[C] of two BigInts bigWords takes.
func (g *armGen) bigArith(op FOp) {
	a := g.a
	wide := op != FMul
	g.regB(r9)
	a.Load(r9, r9, 0)
	g.regC(rS)
	a.Load(rS, rS, 0)
	g.bigWords(r9, r8, wide)
	g.bigWords(rS, rC, wide)
	switch op {
	case FAdd:
		a.Op(Adds, r9, r9, rS, true)
		a.Cset(rT, HS)
		a.Op(Add, r8, r8, rC, true)
		a.Op(Add, r8, r8, rT, true)
	case FSub:
		a.Op(Subs, r9, r9, rS, true)
		a.Cset(rT, LO)
		a.Op(Sub, r8, r8, rC, true)
		a.Op(Sub, r8, r8, rT, true)
	case FMul:
		a.Smulh(r8, r9, rS)
		a.Mul(r9, r9, rS)
		a.ShiftImm(Asr, rT, r9, 63, true)
		a.Cmp(rT, r8, true)
		a.BCond(NE, g.exit)
	}
	g.bigStoreA()
}

// bigBits is amd64's: a bitwise operator, or a shift of a count from 0 to 63.
func (g *armGen) bigBits(op bytecode.Op) {
	a := g.a
	shift := op == bytecode.OpShl || op == bytecode.OpShr
	g.bigOperands(!shift)
	switch op {
	case bytecode.OpBitAnd, bytecode.OpBitOr, bytecode.OpBitXor:
		alu := map[bytecode.Op]ALU{bytecode.OpBitAnd: And, bytecode.OpBitOr: Orr, bytecode.OpBitXor: Eor}[op]
		a.Op(alu, r9, r9, rS, true)
		a.Op(alu, r8, r8, rC, true)
	case bytecode.OpShl, bytecode.OpShr:
		a.CmpImm(rS, 63, true)
		a.BCond(HI, g.exit)
		if op == bytecode.OpShr {
			a.Op(Eor, r9, r9, r8, true)
			a.ShiftReg(Lsr, r9, r9, rS, true)
			a.Op(Eor, r9, r9, r8, true)
			break
		}
		g.bigSign(r9, r8)
		a.ShiftReg(Lsl, rD, r9, rS, true)
		a.ShiftReg(Lsr, rT, rD, rS, true)
		a.Cmp(rT, r9, true)
		a.BCond(NE, g.exit)
		a.MovRR(r9, rD)
		g.bigSign(r9, r8)
	}
	g.bigStoreA()
}

// bigSign is amd64's: a magnitude of a 128-bit integer sign:r, and back.
func (g *armGen) bigSign(r, sign Reg) {
	g.a.Op(Eor, r, r, sign, true)
	g.a.Op(Sub, r, r, sign, true)
}

// bigOperands loads R[B] as the 128-bit integer r8:r9 and R[C] as rC:rS.
func (g *armGen) bigOperands(wide bool) {
	a := g.a
	g.regB(r9)
	a.Load(r9, r9, 0)
	g.regC(rS)
	a.Load(rS, rS, 0)
	g.bigWords(r9, r8, true)
	g.bigWords(rS, rC, wide)
}

// bigBin is amd64's: bin's quotient or remainder of two BigInts.
func (g *armGen) bigBin() {
	a := g.a
	rem, signed, some := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadU8(rT, rIP, 1)
	a.AddImm(rT, rT, -int64(bytecode.OpDiv), false)
	a.CmpImm(rT, int64(bytecode.OpMod-bytecode.OpDiv), false)
	a.BCond(HI, g.exit)
	g.bigOperands(true)
	g.bigSign(r9, r8)
	g.bigSign(rS, rC)
	a.Cbz(rS, g.exit, true)
	a.Udiv(rD, r9, rS)
	a.LoadU8(rT, rIP, 1)
	a.CmpImm(rT, int64(bytecode.OpDiv), false)
	a.BCond(NE, rem)
	a.MovRR(r9, rD)
	a.Op(Eor, r8, r8, rC, true)
	a.B(signed)
	a.Bind(rem)
	a.Msub(r9, rD, rS, r9) // of the dividend's sign
	a.Bind(signed)
	a.Cbnz(r9, some, true)
	a.MovImm(r8, 0)
	a.Bind(some)
	g.bigSign(r9, r8)
	g.bigStoreA()
}

// bigStoreA stores the 128-bit integer r8:r9 to register A as a BigInt, held
// in its Value where it is of 50 bits and else on the heap (bigBoxA); one
// whose magnitude is past 64 bits exits.
func (g *armGen) bigStoreA() {
	a := g.a
	box, boxed := a.NewLabel(), a.NewLabel()
	a.Sbfx(rD, r9, 0, 50)
	a.Cmp(rD, r9, true)
	a.BCond(NE, box)
	a.ShiftImm(Asr, rD, rD, 63, true)
	a.Cmp(rD, r8, true)
	a.BCond(NE, box)
	a.Ubfx(r9, r9, 0, 50)
	a.Load(rT, rCtx, ncShortBig)
	a.Op(Orr, r9, r9, rT, true)
	g.storeRegA(r9)
	a.Bind(box)
	a.MovImm(rD, 0)
	a.Cbz(r8, boxed, true)
	a.CmpImm(r8, -1, true)
	a.BCond(NE, g.exit)
	a.Neg(r9, r9, true)
	a.Cbz(r9, g.exit, true) // -2^64
	a.MovImm(rD, 1)
	a.Bind(boxed)
	g.bigBoxA()
}

// bigBoxA stores to register A a BigInt on the heap of the one limb in r9,
// negative where rD is 1 and not where it is 0, made in the nursery's
// current block; where that has no room, or the runtime counts its memory,
// it exits.
func (g *armGen) bigBoxA() {
	a := g.a
	const size = heap.HeapBigIntHdrSize + 8
	a.Load(rC, rCtx, ncRT)
	a.Load(rC, rC, offRtMeter)
	a.Cbnz(rC, g.exit, true)
	a.Load(rS, rCtx, ncHeapCursor)
	a.Load(rC, rS, 0) // cur
	a.Load(r8, rCtx, ncHeapLimit)
	a.Load(r8, r8, 0) // lim
	a.Op(Sub, r8, r8, rC, true)
	a.CmpImm(r8, size, true)
	a.BCond(LO, g.exit)
	a.AddImm(r8, rC, size, true)
	a.Store(rS, 0, r8)
	// Header: Kind=KindHeapBigInt, Flags=ColorYoung|FlagLogged, Aux16=neg, Aux32=1.
	a.MovImm(rT, uint64(heap.KindHeapBigInt)|uint64(heapColorYoung|heapFlagLogged)<<8|uint64(1)<<32)
	a.AddLsl(rD, rT, rD, 16)
	a.Store(rC, 0, rD)
	a.Store(rC, 8, ZR) // Pad
	a.Store(rC, heap.HeapBigIntHdrSize, r9)
	a.Op(Sub, rC, rC, rCage, true)
	a.ShiftImm(Lsr, rC, rC, 3, true)
	a.Load(r9, rCtx, ncHeapBigBits)
	a.Op(Orr, r9, r9, rC, true)
	g.storeRegA(r9)
}
