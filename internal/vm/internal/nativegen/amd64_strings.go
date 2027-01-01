package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// nativeFlatEqMax is the longest text flatEq and switch compare, in bytes.
const nativeFlatEqMax = 1024

// strText replaces the address of a string in p by that of its text's first
// byte, and puts in n the 32-bit word at lenOff of its header, its length in
// code units or in bytes: of a flat string, one whose bytes Go holds, part
// of either (a slice), and a rope that has been flattened, which leads to
// one of them; a rope that has not goes to fail, p then of no use. tmp is
// its scratch; p, n and tmp are distinct.
func (g *nativeGen) strText(p, n, tmp Reg, lenOff int32, fail Label) {
	a := g.a
	other, done := a.NewLabel(), a.NewLabel()
	a.LoadU32(n, p, lenOff)
	a.LoadU8(tmp, p, offHdrKind)
	a.OpImm(Cmp, tmp, int32(heapKindFlatASCII), false)
	a.Jcc(CondNE, other)
	a.OpImm(Add, p, heapStringHdrSize, true)
	a.Bind(done)
	g.late = append(g.late, func() {
		again, utf8, ext, thin, offset := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		// n's upper half collects the offset of a slice in its parent.
		a.Bind(again)
		a.LoadU8(tmp, p, offHdrKind)
		a.OpImm(Cmp, tmp, int32(heapKindFlatASCII), false)
		notASCII := a.NewLabel()
		a.Jcc(CondNE, notASCII)
		a.OpImm(Add, p, heapStringHdrSize, true)
		a.Jmp(offset)
		a.Bind(notASCII)
		a.Bind(other)
		a.OpImm(Cmp, tmp, int32(heapKindFlatUTF8), false)
		a.Jcc(CondE, utf8)
		a.OpImm(Cmp, tmp, int32(heapKindExternString), false)
		a.Jcc(CondE, ext)
		a.OpImm(Cmp, tmp, int32(heapKindThinString), false)
		a.Jcc(CondE, thin)
		a.OpImm(Cmp, tmp, int32(heapKindSliceString), false)
		a.Jcc(CondNE, fail)
		a.LoadU32(tmp, p, off("SliceStringObj.ByteOffset"))
		a.ShiftImm(Shl, tmp, 32, true)
		a.Op(Add, n, tmp, true)
		g.strLink(p, off("SliceStringObj.Parent"))
		a.Jmp(again)
		a.Bind(thin)
		g.strLink(p, off("ConsStringObj.Left"))
		a.Jmp(again)
		a.Bind(utf8)
		a.OpImm(Add, p, heapFlatUTF8DataOffset, true)
		a.Jmp(offset)
		a.Bind(ext)
		a.Load(p, p, offExternDataPtr)
		a.Bind(offset)
		a.MovRR(tmp, n)
		a.ShiftImm(Shr, tmp, 32, true)
		a.Op(Add, p, tmp, true)
		a.MovRR32(n, n)
		a.Jmp(done)
	})
}

// strLink replaces the address of an object in p by that of the one its Ref
// at the offset at names.
func (g *nativeGen) strLink(p Reg, at int32) {
	g.a.LoadU32(p, p, at)
	g.a.ShiftImm(Shl, p, 3, true)
	g.a.AddMem(p, RDI, ncCageBase)
}

// flatEq goes to eq or ne as the strings at the addresses in R9 and R8, of
// one length in code units, are equal or not, where strText finds their
// texts: compared as strEquals compares them, eight bytes at a time; a rope
// exits. RAX is read again before either.
func (g *nativeGen) flatEq(eq, ne Label) {
	a := g.a
	loop, tail, same, differ := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.strText(R9, RCX, RAX, offStrByteLen, g.exit)
	g.strText(R8, RSI, RAX, offStrByteLen, g.exit)
	a.Op(Cmp, RCX, RSI, false)
	a.Jcc(CondNE, differ)
	// A long text is Go's: the exit reads the runtime's counters again,
	// which a host's stop zeroes, as a loop that compares it each turn
	// would otherwise not notice until its budget ran out
	// (TestSlowTurnsAreInterruptible).
	a.OpImm(Cmp, RCX, nativeFlatEqMax, false)
	a.Jcc(CondA, g.exit)
	a.Bind(loop)
	a.OpImm(Cmp, RCX, 8, true)
	a.Jcc(CondB, tail)
	a.Load(RAX, R9, 0)
	a.CmpMem(RAX, R8, 0, true)
	a.Jcc(CondNE, differ)
	a.OpImm(Add, R9, 8, true)
	a.OpImm(Add, R8, 8, true)
	a.OpImm(Sub, RCX, 8, true)
	a.Jmp(loop)
	a.Bind(tail)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, same)
	a.LoadU8(RAX, R9, 0)
	a.LoadU8(RSI, R8, 0)
	a.Op(Cmp, RAX, RSI, false)
	a.Jcc(CondNE, differ)
	a.OpImm(Add, R9, 1, true)
	a.OpImm(Add, R8, 1, true)
	a.OpImm(Sub, RCX, 1, true)
	a.Jmp(tail)
	a.Bind(same)
	a.Load(RAX, RBX, 0)
	a.Jmp(eq)
	a.Bind(differ)
	a.Load(RAX, RBX, 0)
	a.Jmp(ne)
}

// strUnit goes on to have, bound right after it, with RCX the code unit at the
// index in RCX, below the length, of the string at the address in RSI -- where
// pair is set, the code point of a surrogate pair that starts there, the index
// past the string's last in scr(sEnd) -- found as CachedUnits16View and
// strFlatView find it: a string of ASCII by its text, whichever kind it is of;
// another by its code units, or where each is three bytes long, by those; to
// miss where it is a rope or its code units are not made yet. A flat string of
// ASCII falls through. RDX, RSI, R8 and, with pair, R9 are its scratch, RAX is
// kept.
func (g *nativeGen) strUnit(pair bool, miss, have Label) {
	a := g.a
	again, other, units := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(again)
	a.LoadU8(RDX, RSI, offHdrKind)
	a.OpImm(Cmp, RDX, int32(heapKindFlatASCII), false)
	a.Jcc(CondNE, other)
	a.LoadU8Idx(RCX, RSI, RCX, heapStringHdrSize)

	g.outOfLine(func() {
		a.Bind(other)
		ext, slice, thin, direct := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.OpImm(Cmp, RDX, int32(heapKindFlatUTF8), false)
		a.Jcc(CondNE, ext)
		a.LoadU32(RDX, RSI, heapStringHdrSize) // units16 Ref
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, direct)
		a.Bind(units)
		g.refToPtr(RDX, RDX, R8)
		a.LeaIdx(RDX, RDX, RCX, 2, heap.RawArrayHdrSize)
		if pair {
			// A high surrogate and a low one after it are a pair's code point.
			a.MovRR(R9, RCX)
			a.LoadU16(RCX, RDX, 0)
			a.MovRR(R8, RCX)
			a.OpImm(Sub, R8, 0xD800, false)
			a.OpImm(Cmp, R8, 0x400, false)
			a.Jcc(CondAE, have)
			a.OpImm(Add, R9, 1, true)
			a.CmpMem(R9, RDI, scr(sEnd), true)
			a.Jcc(CondAE, have)
			a.LoadU16(R9, RDX, 2)
			a.OpImm(Sub, R9, 0xDC00, false)
			a.OpImm(Cmp, R9, 0x400, false)
			a.Jcc(CondAE, have)
			a.ShiftImm(Shl, R8, 10, false)
			a.LeaIdx(RCX, R8, R9, 1, 0x10000)
		} else {
			a.LoadU16(RCX, RDX, 0)
		}
		a.Jmp(have)

		// Its code units not made, each three bytes long: no surrogate
		// pair among them, whose code point is of four.
		a.Bind(direct)
		a.LoadU32(RDX, RSI, offStrLength)
		a.LeaIdx(RDX, RDX, RDX, 2, 0)
		a.CmpMem(RDX, RSI, offStrByteLen, false)
		a.Jcc(CondNE, miss)
		a.LeaIdx(RDX, RCX, RCX, 2, 0)
		a.LeaIdx(RDX, RSI, RDX, 1, heapFlatUTF8DataOffset)
		a.LoadU8(RCX, RDX, 0)
		a.OpImm(And, RCX, 15, false)
		for off := int32(1); off <= 2; off++ {
			a.LoadU8(R8, RDX, off)
			a.OpImm(And, R8, 63, false)
			a.ShiftImm(Shl, RCX, 6, false)
			a.Op(Or, RCX, R8, false)
		}
		a.Jmp(have)

		wide, sliceWide := a.NewLabel(), a.NewLabel()
		a.Bind(ext)
		a.OpImm(Cmp, RDX, int32(heapKindExternString), false)
		a.Jcc(CondNE, slice)
		a.TestMem8(RSI, offHdrAux16, uint8(strFlagASCII))
		a.Jcc(CondE, wide)
		a.Load(RDX, RSI, offExternDataPtr)
		a.LeaIdx(RDX, RDX, RCX, 1, 0)
		a.LoadU8(RCX, RDX, 0)
		a.Jmp(have)
		a.Bind(wide)
		a.LoadU32(RDX, RSI, off("ExternStringObj.Units16"))
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondNE, units)
		a.Jmp(miss)

		// A slice: of ASCII, the byte of its text; else the unit of its
		// parent past where it starts there, of its own units where it has
		// them.
		a.Bind(slice)
		a.OpImm(Cmp, RDX, int32(heapKindSliceString), false)
		a.Jcc(CondNE, thin)
		a.TestMem8(RSI, offHdrAux16, uint8(strFlagASCII))
		a.Jcc(CondE, sliceWide)
		g.strText(RSI, R8, RDX, offStrLength, miss)
		a.LeaIdx(RDX, RSI, RCX, 1, 0)
		a.LoadU8(RCX, RDX, 0)
		a.Jmp(have)
		a.Bind(sliceWide)
		a.LoadU32(RDX, RSI, off("SliceStringObj.Units16"))
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondNE, units)
		a.LoadU32(R8, RSI, off("SliceStringObj.UnitOffset"))
		a.Op(Add, RCX, R8, true)
		if pair {
			a.AddMem(R8, RDI, scr(sEnd))
			a.Store(RDI, scr(sEnd), R8)
		}
		g.strLink(RSI, off("SliceStringObj.Parent"))
		a.Jmp(again)
		// A flattened rope is the string it leads to.
		a.Bind(thin)
		a.OpImm(Cmp, RDX, int32(heapKindThinString), false)
		a.Jcc(CondNE, miss)
		g.strLink(RSI, off("ConsStringObj.Left"))
		a.Jmp(again)
	})
}
