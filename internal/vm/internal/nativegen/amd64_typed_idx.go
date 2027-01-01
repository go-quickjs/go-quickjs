package nativegen

import (
	"math"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// typedView puts in R8 the typed array data (*typedArrayData) of the
// ExoticHeader object at cage pointer obj, a view good as of the runtime's
// typedEpoch with an element at the uint32 index in idx, or exits.
// RDX and R9 are its scratch; obj and idx must differ from them and R8.
func (g *nativeGen) typedView(obj, idx Reg) {
	if obj == R8 || idx == R8 || obj == RDX || idx == RDX || obj == R9 || idx == R9 {
		panic("nativegen: amd64 typedView: obj and idx must differ from R8, R9 and RDX")
	}
	a := g.a
	a.LoadU8(RDX, obj, offHdrKind)
	a.OpImm(Cmp, RDX, int32(ClassTypedArray), false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, obj, offExoticExtern)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	a.Load(R9, R8, offESData)
	a.CmpMem(R9, RDI, ncTypedType, true)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, R8, offESData+8)
	a.Load(RDX, RDI, off("nativeCtx.typedEpoch"))
	a.Load(RDX, RDX, 0)
	a.CmpMem(RDX, R8, off("typedArrayData.epoch"), true)
	a.Jcc(CondNE, g.exit)
	a.CmpMem(idx, R8, off("typedArrayData.length"), true)
	a.Jcc(CondAE, g.exit)
}

// typedRead puts in X0 the element at the index in idx of the typed array
// at cage pointer obj, a number of any kind but a float16 or a BigInt, as
// runReg's typed tail reads it; a BigInt kind jumps to *big with the element's
// address in R8 and its kind in RDX; else it exits. R8, R9 and RDX are its scratch.
func (g *nativeGen) typedRead(obj, idx Reg, big *Label) {
	a := g.a
	g.typedView(obj, idx)
	a.LoadU8(RDX, R8, offTKind)
	a.Load(R8, R8, off("typedArrayData.data"))
	done := a.NewLabel()
	type load struct {
		kinds []elemType
		scale uint8
		emit  func()
	}
	for _, l := range []load{
		{[]elemType{elemFloat64}, 8, func() { a.LoadSD(0, R8, 0); g.canon(0) }},
		{[]elemType{elemInt32}, 4, func() { a.LoadS32(R9, R8, 0); a.Cvtsi2sd(0, R9, true) }},
		{[]elemType{elemUint8, elemUint8Clamped}, 1, func() { a.LoadU8(R9, R8, 0); a.Cvtsi2sd(0, R9, true) }},
		{[]elemType{elemFloat32}, 4, func() {
			a.LoadSS(0, R8, 0)
			a.Cvtss2sd(0, 0)
			g.canon(0)
		}},
		{[]elemType{elemUint32}, 4, func() { a.LoadU32(R9, R8, 0); a.Cvtsi2sd(0, R9, true) }},
		{[]elemType{elemInt16}, 2, func() { a.LoadS16(R9, R8, 0); a.Cvtsi2sd(0, R9, true) }},
		{[]elemType{elemUint16}, 2, func() { a.LoadU16(R9, R8, 0); a.Cvtsi2sd(0, R9, true) }},
		{[]elemType{elemInt8}, 1, func() { a.LoadS8(R9, R8, 0); a.Cvtsi2sd(0, R9, true) }},
	} {
		this, next := a.NewLabel(), a.NewLabel()
		for i, k := range l.kinds {
			a.OpImm(Cmp, RDX, int32(k), false)
			if i == len(l.kinds)-1 {
				a.Jcc(CondNE, next)
			} else {
				a.Jcc(CondE, this)
			}
		}
		a.Bind(this)
		a.LeaIdx(R8, R8, idx, l.scale, 0)
		l.emit()
		a.Jmp(done)
		a.Bind(next)
	}
	if big != nil {
		// A BigInt kind: big, the element's address in R8, the kind in RDX.
		notBig := a.NewLabel()
		a.OpImm(Cmp, RDX, int32(elemBigInt64), false)
		a.Jcc(CondB, notBig)
		a.OpImm(Cmp, RDX, int32(elemBigUint64), false)
		a.Jcc(CondA, notBig)
		a.LeaIdx(R8, R8, idx, 8, 0)
		a.Jmp(*big)
		a.Bind(notBig)
	}
	a.Jmp(g.exit)
	a.Bind(done)
}

// typedBigRead stores the element at R8 of a BigInt64Array or a
// BigUint64Array, its kind in RDX, to register A: inline as a 50-bit
// ShortBigInt when in [-2^49, 2^49-1], or on the heap otherwise
// (bigBoxA).
func (g *nativeGen) typedBigRead() {
	a := g.a
	unsigned, allocHeap, doAlloc := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(R9, R8, 0)
	a.OpImm(Cmp, RDX, int32(elemBigUint64), false)
	a.Jcc(CondE, unsigned)

	// Signed int64: fits in 50-bit ShortBigInt iff (i << 14) >> 14 == i.
	a.MovRR(RCX, R9)
	a.ShiftImm(Shl, RCX, 14, true)
	a.ShiftImm(Sar, RCX, 14, true)
	a.Op(Cmp, RCX, R9, true)
	a.Jcc(CondNE, allocHeap)
	a.ShiftImm(Shl, R9, 14, true)
	a.ShiftImm(Shr, R9, 14, true)
	a.Load(RCX, RDI, ncShortBig)
	a.Op(Or, R9, RCX, true)
	g.storeRegA(R9)

	// Unsigned uint64: fits in 50-bit ShortBigInt iff u >> 49 == 0.
	a.Bind(unsigned)
	a.MovRR(RCX, R9)
	a.ShiftImm(Shr, RCX, 49, true)
	a.Op(Test, RCX, RCX, true)
	uHeap := a.NewLabel()
	a.Jcc(CondNE, uHeap)
	a.Load(RCX, RDI, ncShortBig)
	a.Op(Or, R9, RCX, true)
	g.storeRegA(R9)

	a.Bind(uHeap)
	a.Op(Xor, RDX, RDX, false) // neg = 0
	a.Jmp(doAlloc)

	// Signed overflow of 50 bits: neg = i < 0, mag = |i| (in R9).
	a.Bind(allocHeap)
	a.Op(Xor, RDX, RDX, false)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondNS, doAlloc)
	a.MovImm(RDX, 1)
	a.OpImm(Xor, R9, -1, true)
	a.OpImm(Add, R9, 1, true) // two's complement -i (exact for MinInt64 = 1<<63)

	a.Bind(doAlloc)
	g.bigBoxA()
}

// typedWrite stores the number in X1 as the element at the index in idx
// of the typed array at cage pointer obj, as regTypedStore does: a float
// kind's any number, an integer kind's but Uint8ClampedArray's ToInt32 of it
// wrapped to its width where it is below 2^63 in magnitude; else it exits.
// R8, R9 and RDX are its scratch.
func (g *nativeGen) typedWrite(obj, idx Reg) {
	a := g.a
	g.typedView(obj, idx)
	a.LoadU8(RDX, R8, off("typedArrayData.readonly"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, g.exit)
	a.LoadU8(RDX, R8, offTKind)
	a.Load(R8, R8, off("typedArrayData.data"))
	done := a.NewLabel()
	notF64, notF32 := a.NewLabel(), a.NewLabel()
	a.OpImm(Cmp, RDX, int32(elemFloat64), false)
	a.Jcc(CondNE, notF64)
	a.LeaIdx(R8, R8, idx, 8, 0)
	a.StoreSD(R8, 0, 1)
	a.Jmp(done)
	a.Bind(notF64)
	a.OpImm(Cmp, RDX, int32(elemFloat32), false)
	a.Jcc(CondNE, notF32)
	a.Cvtsd2ss(3, 1)
	a.MovQFromX(R9, 3)
	a.LeaIdx(R8, R8, idx, 4, 0)
	a.Store32(R8, 0, R9)
	a.Jmp(done)
	a.Bind(notF32)
	// An integer kind: the number's int64, which is 2^63's bits where it
	// is none (a NaN, an infinity, 2^63 or more in magnitude).
	a.Cvttsd2si(R9, 1)
	type store struct {
		kinds []elemType
		scale uint8
		emit  func()
	}
	for _, st := range []store{
		{[]elemType{elemInt32, elemUint32}, 4, func() { a.Store32(R8, 0, R9) }},
		{[]elemType{elemUint8, elemInt8}, 1, func() { a.Store8(R8, 0, R9) }},
		{[]elemType{elemInt16, elemUint16}, 2, func() { a.Store16(R8, 0, R9) }},
	} {
		this, next := a.NewLabel(), a.NewLabel()
		a.OpImm(Cmp, RDX, int32(st.kinds[0]), false)
		a.Jcc(CondE, this)
		a.OpImm(Cmp, RDX, int32(st.kinds[1]), false)
		a.Jcc(CondNE, next)
		a.Bind(this)
		// 2^63's bits: no int64 (or exactly -2^63, left to Go too).
		a.MovImm(RDX, 1<<63)
		a.Op(Cmp, R9, RDX, true)
		a.Jcc(CondE, g.exit)
		a.LeaIdx(R8, R8, idx, st.scale, 0)
		st.emit()
		a.Jmp(done)
		a.Bind(next)
	}
	// Uint8ClampedArray's ToUint8Clamp: NaN and what is not above 0 are
	// 0, what is not below 255 255, else the nearest integer, ties to the
	// even one.
	zero, top, put, up := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.OpImm(Cmp, RDX, int32(elemUint8Clamped), false)
	a.Jcc(CondNE, g.exit)
	a.LeaIdx(R8, R8, idx, 1, 0)
	a.SSEOp(XorPD, 3, 3)
	a.SSEOp(UcomiSD, 1, 3)
	a.Jcc(CondP, zero)
	a.Jcc(CondBE, zero)
	a.MovImm(R9, 255)
	a.Cvtsi2sd(3, R9, true)
	a.SSEOp(UcomiSD, 1, 3)
	a.Jcc(CondAE, top)
	a.Cvttsd2si(R9, 1)
	a.Cvtsi2sd(3, R9, true)
	a.SSEOp(MovAPD, 0, 1)
	a.SSEOp(SubSD, 0, 3)
	a.MovImm(RDX, math.Float64bits(0.5))
	a.MovQToX(3, RDX)
	a.SSEOp(UcomiSD, 0, 3)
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
	a.Bind(done)
}

// typedBigWrite stores register C, a BigInt (ShortBigInt or HeapBigInt), as
// the element at the index in idx of the BigInt64Array or BigUint64Array at
// cage pointer obj: its low 64 bits, ToBigInt64's and ToBigUint64's wrapping;
// anything else exits.
func (g *nativeGen) typedBigWrite(obj, idx Reg) {
	a := g.a
	heapBig, haveLow := a.NewLabel(), a.NewLabel()
	a.Store(RDI, scr(sI), idx)
	g.decC(RDX)
	a.LoadIdx(R9, R12, RDX, 1, 0)
	a.CmpMem(R9, RDI, ncShortBig, true)
	a.Jcc(CondB, heapBig)
	// 50-bit ShortBigInt: sign-extend low 50 bits to int64.
	a.ShiftImm(Shl, R9, 14, true)
	a.ShiftImm(Sar, R9, 14, true)
	a.Jmp(haveLow)

	// HeapBigInt: read low 64-bit limb and negate if negative.
	a.Bind(heapBig)
	g.checkTagRef(R8, R9, RDX, ncHeapBigBits, g.exit)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, g.exit)
	g.refToPtr(R8, R8, RDX)
	a.Op(Xor, R9, R9, false)
	a.LoadU32(RDX, R8, offHdrAux32) // limb count
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, haveLow)
	a.Load(R9, R8, heap.HeapBigIntHdrSize) // limb 0
	a.LoadU16(RDX, R8, offHdrAux16)
	a.OpImm(And, RDX, 1, false)
	a.Jcc(CondE, haveLow)
	a.OpImm(Xor, R9, -1, true)
	a.OpImm(Add, R9, 1, true)

	a.Bind(haveLow)
	a.Store(RDI, scr(sV0), R9)
	a.Load(idx, RDI, scr(sI))
	g.typedView(obj, idx)
	a.LoadU8(RDX, R8, off("typedArrayData.readonly"))
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, g.exit)
	a.LoadU8(RDX, R8, offTKind)
	a.OpImm(Cmp, RDX, int32(elemBigInt64), false)
	a.Jcc(CondB, g.exit)
	a.OpImm(Cmp, RDX, int32(elemBigUint64), false)
	a.Jcc(CondA, g.exit)
	a.Load(R8, R8, off("typedArrayData.data"))
	a.LeaIdx(R8, R8, idx, 8, 0)
	a.Load(R9, RDI, scr(sV0))
	a.Store(R8, 0, R9)
}
