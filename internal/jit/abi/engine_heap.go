package abi

import (
	"slices"
	"unsafe"
)

// StrFlagBuilding matches heap.StrFlagBuilding (Header.Aux16 bit 3): set while
// a loop's string builder grows its buffer in place and cleared by OpFreeze.
const StrFlagBuilding = 1 << 3

// Offsets of the engine-heap Context fields for mir/baseline emitters.
const (
	OffCageBase       = int32(unsafe.Offsetof(Context{}.CageBase))
	OffAllocCursor    = int32(unsafe.Offsetof(Context{}.AllocCursor))
	OffAllocLimit     = int32(unsafe.Offsetof(Context{}.AllocLimit))
	OffRememberObj    = int32(unsafe.Offsetof(Context{}.RememberObj))
	OffElemBarrier    = int32(unsafe.Offsetof(Context{}.ElemBarrier))
	OffShapeTable     = int32(unsafe.Offsetof(Context{}.ShapeTable))
	OffFrameMap       = int32(unsafe.Offsetof(Context{}.FrameMap))
	OffLevelCellsKeep = int32(unsafe.Offsetof(Context{}.LevelCellsKeep))
	OffPoolRefs       = int32(unsafe.Offsetof(ObjectPool{}.Refs))
	OffPoolProtoRef   = int32(unsafe.Offsetof(ObjectPool{}.ProtoRef))
)

// GoRef reports whether header word w holds a Go-heap pointer (stored in
// HeaderKept.Refs so Go's GC traces it) rather than a raw word or engine-heap
// Value/Ref (stored in HeaderKept.Nums). Only Go-owned runtime pointers
// (LevelClosure, LevelUpvalues, LevelCells) belong in HeaderKept.Refs.
func (w LevelWord) GoRef() bool {
	switch w {
	case LevelClosure, LevelUpvalues, LevelCells, LevelArgcRef:
		return true
	}
	return false
}

// KeepWord returns the address of keep slot slot in c.Stack, whose values are
// one word each: no Encoding is read, for each leaf's call asks.
func (c *Context) KeepWord(slot uint64) *uint64 {
	return (*uint64)(unsafe.Add(c.Stack, uintptr(slot)*unsafe.Sizeof(uint64(0))))
}

// CallRecordWordAt returns the address of the word for CallRecord rec in stack
// using enc's ValueSize (8 bytes).
func CallRecordWordAt(stack unsafe.Pointer, rec *CallRecord, enc *Encoding) *uint64 {
	return (*uint64)(unsafe.Add(stack, int(rec.At)*int(enc.ValueSize)+int(enc.NumOffset)))
}

// ShortBigIntValue boxes bits (signed or unsigned 64-bit integer) into an
// 8-byte engine-heap ShortBigInt Value if it fits in [-2^49, 2^49-1].
func (enc *Encoding) ShortBigIntValue(bits uint64, unsigned bool) (uint64, bool) {
	const (
		shortBigMask = (uint64(1) << 50) - 1
		shortBigMin  = -(int64(1) << 49)
		shortBigMax  = (int64(1) << 49) - 1
	)
	if unsigned {
		if bits > uint64(shortBigMax) {
			return 0, false
		}
		return enc.ShortBigBase | (bits & shortBigMask), true
	}
	s := int64(bits)
	if s < shortBigMin || s > shortBigMax {
		return 0, false
	}
	return enc.ShortBigBase | (bits & shortBigMask), true
}

// UntagRef is the Ref of the object that compiled code holds untagged in a
// register or a spill slot: word itself, or on amd64 the object's address,
// base being the address Refs count from. It is 0 for a word that is neither.
func UntagRef(word, base uint64) uint32 {
	if word>>32 == 0 {
		return uint32(word)
	}
	if at := word - base; at&7 == 0 && at>>35 == 0 {
		return uint32(at >> 3)
	}
	return 0
}

// SafepointMap describes which general-purpose registers (saved in Context.Regs
// or InWords.InSave) and which of the frame's spill slots hold traceable
// engine-heap references at a call. Calls at which the same are live share one,
// so that none is written once its code is made.
//
// Each bit i in RegMask means saved register i holds a tagged Value (when the
// corresponding bit in RawRefMask is 0) or an untagged reference (when 1):
// what UntagRef takes.
// Each bit j in SpillMask, and in SpillWords for the slots from 64 on, means slot j
// past the frame's SpillBase holds a tagged Value, or an untagged reference
// where bit j of the raw mask is set. The keep cells follow the spill slots,
// and are named as they are (docs/engine-heap-design.md, "Maps of native
// frames"). Any other slot holds nothing live.
type SafepointMap struct {
	RegMask      uint32 // bit i = saved GPR i is a live reference
	RawRefMask   uint32 // bit i = saved GPR i is an untagged reference (subset of RegMask)
	SpillMask    uint64 // slots 0..63 with a live reference
	RawSpillMask uint64 // those of them whose reference is untagged
	// SpillWords and RawSpillWords are the same of the slots from 64 on, 64 a
	// word, no longer than they need to be.
	SpillWords, RawSpillWords []uint64
}

// SpillLive reports whether spill slot i holds a traceable reference at m.
func (m *SafepointMap) SpillLive(i int) bool {
	if uint(i) < 64 {
		return m.SpillMask&(1<<uint(i)) != 0
	}
	return spillBit(m.SpillWords, i)
}

// SpillRaw reports whether spill slot i holds an untagged reference at m.
func (m *SafepointMap) SpillRaw(i int) bool {
	if uint(i) < 64 {
		return m.RawSpillMask&(1<<uint(i)) != 0
	}
	return spillBit(m.RawSpillWords, i)
}

// spillBit is the bit of slot i, 64 or a later one, in words.
func spillBit(words []uint64, i int) bool {
	w := i/64 - 1
	return uint(w) < uint(len(words)) && words[w]&(1<<uint(i%64)) != 0
}

// SetSpillLive marks spill slot i, if it is one, as holding a traceable
// reference in m.
func (m *SafepointMap) SetSpillLive(i int) {
	switch {
	case i < 0:
	case i < 64:
		m.SpillMask |= 1 << uint(i)
	default:
		m.SpillWords = setSpillBit(m.SpillWords, i)
	}
}

// SetRawSpill marks spill slot i as holding a live untagged reference in m.
func (m *SafepointMap) SetRawSpill(i int) {
	m.SetSpillLive(i)
	switch {
	case i < 0:
	case i < 64:
		m.RawSpillMask |= 1 << uint(i)
	default:
		m.RawSpillWords = setSpillBit(m.RawSpillWords, i)
	}
}

// ClearRawSpill has spill slot i, if it holds a reference in m, hold a tagged
// one.
func (m *SafepointMap) ClearRawSpill(i int) {
	if uint(i) < 64 {
		m.RawSpillMask &^= 1 << uint(i)
	} else if spillBit(m.RawSpillWords, i) {
		m.RawSpillWords[i/64-1] &^= 1 << uint(i%64)
	}
}

func setSpillBit(words []uint64, i int) []uint64 {
	w := i/64 - 1
	for len(words) <= w {
		words = append(words, 0)
	}
	words[w] |= 1 << uint(i%64)
	return words
}

// Trim has the words of slots from 64 on end with one that names a slot, as
// Same has them.
func (m *SafepointMap) Trim() {
	m.SpillWords, m.RawSpillWords = trimWords(m.SpillWords), trimWords(m.RawSpillWords)
}

func trimWords(words []uint64) []uint64 {
	n := len(words)
	for n > 0 && words[n-1] == 0 {
		n--
	}
	return words[:n]
}

// Same reports whether m and o, both trimmed, name the same.
func (m *SafepointMap) Same(o *SafepointMap) bool {
	return m.RegMask == o.RegMask && m.RawRefMask == o.RawRefMask && m.SpillMask == o.SpillMask && m.RawSpillMask == o.RawSpillMask &&
		slices.Equal(m.SpillWords, o.SpillWords) && slices.Equal(m.RawSpillWords, o.RawSpillWords)
}

// The forms of a string that is not flat but whose text lies in one place all
// the same, by their headers' kinds, and where each says where, as package heap
// has them (the VM holds the two to be the same): a flattened rope leads to the
// string it was made (StrThinTo); part of a string has its parent, flat or Go's,
// and where it begins there, in bytes and in code units; and one whose bytes Go
// holds has their address. The last two have their code units, or 0, as a flat
// string's header has them past it. A string whose flags have StrFlagASCII has a
// byte for each unit.
const (
	StrKindThin   = 77
	StrKindExtern = 78
	StrKindSlice  = 79
	StrFlagASCII  = 1

	StrThinTo          = 16
	StrSliceParent     = 16
	StrSliceUnits      = 20
	StrSliceByteOffset = 24
	StrSliceUnitOffset = 28
	StrExternData      = 16
	StrExternUnits     = 28
)
