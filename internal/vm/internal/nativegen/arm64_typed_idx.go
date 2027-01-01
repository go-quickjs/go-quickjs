package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// typedView puts in r8 the typed array data (*typedArrayData) of the
// ExoticHeader object at cage pointer obj, a view good as of the runtime's
// typedEpoch with an element at the uint32 index in idx, or exits.
// rD and rT are its scratch; obj and idx must differ from r8, rD, and rT.
func (g *armGen) typedView(obj, idx Reg) {
	if obj == r8 || idx == r8 || obj == rD || idx == rD || obj == rT || idx == rT {
		panic("nativegen: arm64 typedView: obj and idx must differ from r8, rD, and rT")
	}
	a := g.a
	a.LoadU8(rD, obj, offHdrKind)
	a.CmpImm(rD, int64(ClassTypedArray), false)
	a.BCond(NE, g.exit)
	a.Load(r8, obj, offExoticExtern)
	a.Cbz(r8, g.exit, true)
	a.Load(rD, r8, offESData)
	g.cmpMem(rD, rCtx, ncTypedType)
	a.BCond(NE, g.exit)
	a.Load(r8, r8, offESData+8)
	a.Load(rD, rCtx, off("nativeCtx.typedEpoch"))
	a.Load(rD, rD, 0)
	g.cmpMem(rD, r8, off("typedArrayData.epoch"))
	a.BCond(NE, g.exit)
	g.cmpMem(idx, r8, off("typedArrayData.length"))
	a.BCond(HS, g.exit)
}

// typedRead puts in D0 the element at the index in idx of the typed array
// at cage pointer obj, as amd64's; a BigInt kind goes to *big, its address
// in r8 and its kind in rD; else it exits. r8, r9, rD and rT are its scratch.
func (g *armGen) typedRead(obj, idx Reg, big *Label) {
	a := g.a
	g.typedView(obj, idx)
	a.LoadU8(rD, r8, offTKind)
	a.Load(r8, r8, off("typedArrayData.data"))
	done := a.NewLabel()
	type load struct {
		kinds []elemType
		shift uint8
		emit  func()
	}
	for _, l := range []load{
		{[]elemType{elemFloat64}, 3, func() { a.LoadF(0, r8, 0); g.canon(0) }},
		{[]elemType{elemInt32}, 2, func() { a.LoadS32(r9, r8, 0); a.Scvtf(0, r9, true) }},
		{[]elemType{elemUint8, elemUint8Clamped}, 0, func() { a.LoadU8(r9, r8, 0); a.Scvtf(0, r9, true) }},
		{[]elemType{elemFloat32}, 2, func() {
			a.LoadS(0, r8, 0)
			a.FCvtFromSingle(0, 0)
			g.canon(0)
		}},
		{[]elemType{elemUint32}, 2, func() { a.LoadU32(r9, r8, 0); a.Scvtf(0, r9, true) }},
		{[]elemType{elemInt16}, 1, func() { a.LoadS16(r9, r8, 0); a.Scvtf(0, r9, true) }},
		{[]elemType{elemUint16}, 1, func() { a.LoadU16(r9, r8, 0); a.Scvtf(0, r9, true) }},
		{[]elemType{elemInt8}, 0, func() { a.LoadS8(r9, r8, 0); a.Scvtf(0, r9, true) }},
	} {
		this, next := a.NewLabel(), a.NewLabel()
		for i, k := range l.kinds {
			a.CmpImm(rD, int64(k), false)
			if i == len(l.kinds)-1 {
				a.BCond(NE, next)
			} else {
				a.BCond(EQ, this)
			}
		}
		a.Bind(this)
		a.AddLsl(r8, r8, idx, l.shift)
		l.emit()
		a.B(done)
		a.Bind(next)
	}
	if big != nil {
		// A BigInt kind: big, the element's address in r8, the kind in rD.
		notBig := a.NewLabel()
		a.CmpImm(rD, int64(elemBigInt64), false)
		a.BCond(LO, notBig)
		a.CmpImm(rD, int64(elemBigUint64), false)
		a.BCond(HI, notBig)
		a.AddLsl(r8, r8, idx, 3)
		a.B(*big)
		a.Bind(notBig)
	}
	a.B(g.exit)
	a.Bind(done)
}

// typedBigRead stores the element at r8 of a BigInt64Array or a
// BigUint64Array, its kind in rD, to register A: inline as a 50-bit
// ShortBigInt when in [-2^49, 2^49-1], or on the heap otherwise
// (bigBoxA).
func (g *armGen) typedBigRead() {
	a := g.a
	unsigned, allocHeap, doAlloc := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(r9, r8, 0)
	a.CmpImm(rD, int64(elemBigUint64), false)
	a.BCond(EQ, unsigned)

	// Signed int64: fits in 50-bit ShortBigInt iff (i << 14) >> 14 == i.
	a.ShiftImm(Lsl, rC, r9, 14, true)
	a.ShiftImm(Asr, rC, rC, 14, true)
	a.Cmp(rC, r9, true)
	a.BCond(NE, allocHeap)
	a.ShiftImm(Lsl, r9, r9, 14, true)
	a.ShiftImm(Lsr, r9, r9, 14, true)
	a.Load(rT, rCtx, ncShortBig)
	a.Op(Orr, r9, r9, rT, true)
	g.storeRegA(r9)

	// Unsigned uint64: fits in 50-bit ShortBigInt iff u >> 49 == 0.
	a.Bind(unsigned)
	a.ShiftImm(Lsr, rC, r9, 49, true)
	uHeap := a.NewLabel()
	a.Cbnz(rC, uHeap, true)
	a.Load(rT, rCtx, ncShortBig)
	a.Op(Orr, r9, r9, rT, true)
	g.storeRegA(r9)

	a.Bind(uHeap)
	a.MovImm(rD, 0) // neg = 0
	a.B(doAlloc)

	// Signed overflow of 50 bits: neg = i < 0, mag = |i| (in r9).
	a.Bind(allocHeap)
	a.MovImm(rD, 0)
	a.CmpImm(r9, 0, true)
	a.BCond(GE, doAlloc)
	a.MovImm(rD, 1)
	a.Neg(r9, r9, true) // two's complement -i (exact for MinInt64 = 1<<63)

	a.Bind(doAlloc)
	g.bigBoxA()
}

// typedWrite stores the number in D1 as the element at the index in idx
// of the typed array at cage pointer obj, as regTypedStore does: a float
// kind's any number, an integer kind's but Uint8ClampedArray's ToInt32 of it
// wrapped to its width where it is below 2^63 in magnitude, NaN's 0; else it
// exits. r8, r9, rD and rT are its scratch.
func (g *armGen) typedWrite(obj, idx Reg) {
	a := g.a
	g.typedView(obj, idx)
	a.LoadU8(rD, r8, off("typedArrayData.readonly"))
	a.Cbnz(rD, g.exit, false)
	a.LoadU8(rD, r8, offTKind)
	a.Load(r8, r8, off("typedArrayData.data"))
	done := a.NewLabel()
	notF64, notF32 := a.NewLabel(), a.NewLabel()
	a.CmpImm(rD, int64(elemFloat64), false)
	a.BCond(NE, notF64)
	a.AddLsl(r8, r8, idx, 3)
	a.StoreF(r8, 0, 1)
	a.B(done)
	a.Bind(notF64)
	a.CmpImm(rD, int64(elemFloat32), false)
	a.BCond(NE, notF32)
	a.FCvtToSingle(3, 1)
	a.AddLsl(r8, r8, idx, 2)
	a.StoreS(r8, 0, 3)
	a.B(done)
	a.Bind(notF32)
	// An integer kind: the number's int64, a limit where it has none.
	a.Fcvtzs(r9, 1)
	type store struct {
		kinds []elemType
		shift uint8
		emit  func()
	}
	for _, st := range []store{
		{[]elemType{elemInt32, elemUint32}, 2, func() { a.Store32(r8, 0, r9) }},
		{[]elemType{elemUint8, elemInt8}, 0, func() { a.Store8(r8, 0, r9) }},
		{[]elemType{elemInt16, elemUint16}, 1, func() { a.Store16(r8, 0, r9) }},
	} {
		this, next := a.NewLabel(), a.NewLabel()
		a.CmpImm(rD, int64(st.kinds[0]), false)
		a.BCond(EQ, this)
		a.CmpImm(rD, int64(st.kinds[1]), false)
		a.BCond(NE, next)
		a.Bind(this)
		g.noInt64(r9)
		a.AddLsl(r8, r8, idx, st.shift)
		st.emit()
		a.B(done)
		a.Bind(next)
	}
	// Uint8ClampedArray's ToUint8Clamp: NaN and what is not above 0 are
	// 0, what is not below 255 255, else the nearest integer, ties to the
	// even one (FRINTN).
	zero, top, put := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpImm(rD, int64(elemUint8Clamped), false)
	a.BCond(NE, g.exit)
	a.Op(Add, r8, r8, idx, true)
	a.FMovToF(3, ZR)
	a.FCmp(1, 3)
	a.BCond(LE, zero)
	a.MovImm(r9, 255)
	a.Scvtf(3, r9, true)
	a.FCmp(1, 3)
	a.BCond(GE, top)
	a.FRint(FRintN, 0, 1)
	a.Fcvtzs(r9, 0)
	a.B(put)
	a.Bind(zero)
	a.MovImm(r9, 0)
	a.B(put)
	a.Bind(top)
	a.MovImm(r9, 255)
	a.Bind(put)
	a.Store8(r8, 0, r9)
	a.Bind(done)
}

// typedBigWrite stores register C, a BigInt (ShortBigInt or HeapBigInt), as
// the element at the index in idx of the BigInt64Array or BigUint64Array at
// cage pointer obj, as amd64's; anything else exits.
func (g *armGen) typedBigWrite(obj, idx Reg) {
	a := g.a
	heapBig, haveLow := a.NewLabel(), a.NewLabel()
	a.Store(rCtx, scr(sI), idx)
	g.regC(rD)
	a.Load(r9, rD, 0)
	g.cmpMem(r9, rCtx, ncShortBig)
	a.BCond(LO, heapBig)
	// 50-bit ShortBigInt: sign-extend low 50 bits to int64.
	a.ShiftImm(Lsl, r9, r9, 14, true)
	a.ShiftImm(Asr, r9, r9, 14, true)
	a.B(haveLow)

	// HeapBigInt: read low 64-bit limb and negate if negative.
	a.Bind(heapBig)
	a.Load(rT, rCtx, ncHeapBigBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, r8, rT, 32, true)
	a.Cbnz(r8, g.exit, true)
	a.Cbz(rT, g.exit, false)
	g.refToPtrFast(r8, rT)
	a.MovImm(r9, 0)
	a.LoadU32(rD, r8, offHdrAux32) // limb count
	a.Cbz(rD, haveLow, false)
	a.Load(r9, r8, heap.HeapBigIntHdrSize) // limb 0
	a.LoadU16(rD, r8, offHdrAux16)
	a.TstImm(rD, 1, false)
	a.BCond(EQ, haveLow)
	a.Neg(r9, r9, true)

	a.Bind(haveLow)
	a.Store(rCtx, scr(sV0), r9)
	a.Load(idx, rCtx, scr(sI))
	g.typedView(obj, idx)
	a.LoadU8(rD, r8, off("typedArrayData.readonly"))
	a.Cbnz(rD, g.exit, false)
	a.LoadU8(rD, r8, offTKind)
	a.CmpImm(rD, int64(elemBigInt64), false)
	a.BCond(LO, g.exit)
	a.CmpImm(rD, int64(elemBigUint64), false)
	a.BCond(HI, g.exit)
	a.Load(r8, r8, off("typedArrayData.data"))
	a.AddLsl(r8, r8, idx, 3)
	a.Load(r9, rCtx, scr(sV0))
	a.Store(r8, 0, r9)
}
