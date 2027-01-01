package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// strText is amd64's: the address of a string in p replaced by that of its
// text's first byte, the 32-bit word at lenOff of its header in n; a rope
// not flattened goes to fail, p then of no use. tmp is its scratch; p, n and
// tmp are distinct.
func (g *armGen) strText(p, n, tmp Reg, lenOff int32, fail Label) {
	a := g.a
	other, done := a.NewLabel(), a.NewLabel()
	a.LoadU32(n, p, lenOff)
	a.LoadU8(tmp, p, offHdrKind)
	a.CmpImm(tmp, int64(heapKindFlatASCII), false)
	a.BCond(NE, other)
	a.AddImm(p, p, int64(heapStringHdrSize), true)
	a.Bind(done)
	g.late = append(g.late, func() {
		again, utf8, ext, thin, offset := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		// n's upper half collects the offset of a slice in its parent.
		a.Bind(again)
		a.LoadU8(tmp, p, offHdrKind)
		a.CmpImm(tmp, int64(heapKindFlatASCII), false)
		a.BCond(NE, other)
		a.AddImm(p, p, int64(heapStringHdrSize), true)
		a.B(offset)
		a.Bind(other)
		a.CmpImm(tmp, int64(heapKindFlatUTF8), false)
		a.BCond(EQ, utf8)
		a.CmpImm(tmp, int64(heapKindExternString), false)
		a.BCond(EQ, ext)
		a.CmpImm(tmp, int64(heapKindThinString), false)
		a.BCond(EQ, thin)
		a.CmpImm(tmp, int64(heapKindSliceString), false)
		a.BCond(NE, fail)
		a.LoadU32(tmp, p, off("SliceStringObj.ByteOffset"))
		a.AddLsl(n, n, tmp, 32)
		g.strLink(p, off("SliceStringObj.Parent"))
		a.B(again)
		a.Bind(thin)
		g.strLink(p, off("ConsStringObj.Left"))
		a.B(again)
		a.Bind(utf8)
		a.AddImm(p, p, int64(heapFlatUTF8DataOffset), true)
		a.B(offset)
		a.Bind(ext)
		a.Load(p, p, offExternDataPtr)
		a.Bind(offset)
		a.ShiftImm(Lsr, tmp, n, 32, true)
		a.Op(Add, p, p, tmp, true)
		a.MovRR32(n, n)
		a.B(done)
	})
}

// strLink replaces the address of an object in p by that of the one its Ref
// at the offset at names.
func (g *armGen) strLink(p Reg, at int32) {
	g.a.LoadU32(p, p, at)
	g.refToPtrFast(p, p)
}

// flatEq is amd64's, of the strings at the addresses in rD and rS. rC, r8,
// rT and rJ are its scratch; rW is kept.
func (g *armGen) flatEq(eq, ne Label) {
	a := g.a
	loop, tail := a.NewLabel(), a.NewLabel()
	g.strText(rD, rC, rT, offStrByteLen, g.exit)
	g.strText(rS, r8, rT, offStrByteLen, g.exit)
	a.Cmp(rC, r8, false)
	a.BCond(NE, ne)
	a.CmpImm(rC, nativeFlatEqMax, false)
	a.BCond(HI, g.exit)
	a.Bind(loop)
	a.CmpImm(rC, 8, true)
	a.BCond(LO, tail)
	a.Load(rT, rD, 0)
	a.Load(rJ, rS, 0)
	a.Cmp(rT, rJ, true)
	a.BCond(NE, ne)
	a.AddImm(rD, rD, 8, true)
	a.AddImm(rS, rS, 8, true)
	a.AddImm(rC, rC, -8, true)
	a.B(loop)
	a.Bind(tail)
	a.Cbz(rC, eq, true)
	a.LoadU8(rT, rD, 0)
	a.LoadU8(rJ, rS, 0)
	a.Cmp(rT, rJ, false)
	a.BCond(NE, ne)
	a.AddImm(rD, rD, 1, true)
	a.AddImm(rS, rS, 1, true)
	a.AddImm(rC, rC, -1, true)
	a.B(tail)
}

// strUnit is amd64's: to have with rC the code unit at the index in rC of
// the string at the address in rS, or the code point there with pair, the
// index past the string's last in scr(sEnd). rD, rS, rT, r8 and, with pair,
// r9 are its scratch, rW is kept.
func (g *armGen) strUnit(pair bool, miss, have Label) {
	a := g.a
	again, other, units := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(again)
	a.LoadU8(rD, rS, offHdrKind)
	a.CmpImm(rD, int64(heapKindFlatASCII), false)
	a.BCond(NE, other)
	a.AddImm(rD, rS, int64(heapStringHdrSize), true)
	a.LoadU8Idx(rC, rD, rC)

	g.outOfLine(func() {
		a.Bind(other)
		ext, slice, thin, direct := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.CmpImm(rD, int64(heapKindFlatUTF8), false)
		a.BCond(NE, ext)
		a.LoadU32(rD, rS, heapStringHdrSize) // units16 Ref
		a.Cbz(rD, direct, false)
		a.Bind(units)
		g.refToPtrFast(rD, rD)
		a.AddLsl(rD, rD, rC, 1)
		if pair {
			// A high surrogate and a low one after it are a pair's code point.
			a.AddImm(r9, rC, 1, true)
			a.LoadU16(rC, rD, heap.RawArrayHdrSize)
			a.AddImm(r8, rC, -0xD800, false)
			a.CmpImm(r8, 0x400, false)
			a.BCond(HS, have)
			g.cmpMem(r9, rCtx, scr(sEnd))
			a.BCond(HS, have)
			a.LoadU16(r9, rD, heap.RawArrayHdrSize+2)
			a.AddImm(r9, r9, -0xDC00, false)
			a.CmpImm(r9, 0x400, false)
			a.BCond(HS, have)
			a.AddLsl(rC, r9, r8, 10)
			a.AddImm(rC, rC, 0x10000, true)
		} else {
			a.LoadU16(rC, rD, heap.RawArrayHdrSize)
		}
		a.B(have)

		// Its code units not made, each three bytes long: no surrogate
		// pair among them, whose code point is of four.
		a.Bind(direct)
		a.LoadU32(rD, rS, offStrLength)
		a.AddLsl(rD, rD, rD, 1)
		a.LoadU32(rT, rS, offStrByteLen)
		a.Cmp(rD, rT, true)
		a.BCond(NE, miss)
		a.AddLsl(rD, rC, rC, 1)
		a.Op(Add, rD, rS, rD, true)
		a.AddImm(rD, rD, int64(heapFlatUTF8DataOffset), true)
		a.LoadU8(rC, rD, 0)
		a.AndImm(rC, rC, 15, false)
		for off := int32(1); off <= 2; off++ {
			a.LoadU8(rT, rD, off)
			a.AndImm(rT, rT, 63, false)
			a.AddLsl(rC, rT, rC, 6)
		}
		a.B(have)

		wide, sliceWide := a.NewLabel(), a.NewLabel()
		a.Bind(ext)
		a.CmpImm(rD, int64(heapKindExternString), false)
		a.BCond(NE, slice)
		a.LoadU16(rD, rS, offHdrAux16)
		a.TstImm(rD, uint64(strFlagASCII), false)
		a.BCond(EQ, wide)
		a.Load(rD, rS, offExternDataPtr)
		a.LoadU8Idx(rC, rD, rC)
		a.B(have)
		a.Bind(wide)
		a.LoadU32(rD, rS, off("ExternStringObj.Units16"))
		a.Cbnz(rD, units, false)
		a.B(miss)

		// A slice: of ASCII, the byte of its text; else the unit of its
		// parent past where it starts there, of its own units where it has
		// them.
		a.Bind(slice)
		a.CmpImm(rD, int64(heapKindSliceString), false)
		a.BCond(NE, thin)
		a.LoadU16(rD, rS, offHdrAux16)
		a.TstImm(rD, uint64(strFlagASCII), false)
		a.BCond(EQ, sliceWide)
		g.strText(rS, r8, rD, offStrLength, miss)
		a.LoadU8Idx(rC, rS, rC)
		a.B(have)
		a.Bind(sliceWide)
		a.LoadU32(rD, rS, off("SliceStringObj.Units16"))
		a.Cbnz(rD, units, false)
		a.LoadU32(r8, rS, off("SliceStringObj.UnitOffset"))
		a.Op(Add, rC, rC, r8, true)
		if pair {
			g.addMem(r8, rCtx, scr(sEnd))
			a.Store(rCtx, scr(sEnd), r8)
		}
		g.strLink(rS, off("SliceStringObj.Parent"))
		a.B(again)
		// A flattened rope is the string it leads to.
		a.Bind(thin)
		a.CmpImm(rD, int64(heapKindThinString), false)
		a.BCond(NE, miss)
		g.strLink(rS, off("ConsStringObj.Left"))
		a.B(again)
	})
}
