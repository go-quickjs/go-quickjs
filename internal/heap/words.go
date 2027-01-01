package heap

import (
	"math/bits"
	"runtime"
)

// Several fields of a header are written as one word of 64 bits, which costs
// one store and is what native code loads. Which end of the word a field lies
// at is the machine's byte order: the words are made here.

// BigEndian says that the first byte of a word is its highest.
const BigEndian = runtime.GOARCH == "mips" || runtime.GOARCH == "mips64" ||
	runtime.GOARCH == "ppc64" || runtime.GOARCH == "s390x"

// youngWord is the Header of a young object, which no barrier has to tell the
// collector of.
func youngWord(kind Kind, aux16 uint16, aux32 uint32) uint64 {
	const flags = uint64(ColorYoung | FlagLogged)
	if BigEndian {
		return uint64(kind)<<56 | flags<<48 | uint64(aux16)<<32 | uint64(aux32)
	}
	return uint64(kind) | flags<<8 | uint64(aux16)<<16 | uint64(aux32)<<32
}

// externWord is what youngWord's has beside of an object made with a payload.
func externWord() uint64 {
	if BigEndian {
		return uint64(FlagHasExtern) << 48
	}
	return uint64(FlagHasExtern) << 8
}

// valsWord is an ObjectHeader's second word: Vals and InlineCap, and no value
// yet.
func valsWord(vals Ref, inlineCap uint8) uint64 {
	if BigEndian {
		return uint64(vals)<<32 | uint64(inlineCap)<<24
	}
	return uint64(vals) | uint64(inlineCap)<<32
}

// pairWord is two fields of 32 bits, first the one at the lower address.
func pairWord(first, second uint32) uint64 {
	if BigEndian {
		return uint64(first)<<32 | uint64(second)
	}
	return uint64(first) | uint64(second)<<32
}

// Word is the first 64 bits of b's magnitude, the lowest. Its words are Go's
// uint, the lowest first: two of them where a uint has 32 bits.
func (b *HeapBigIntObj) Word() uint64 {
	w := *(*uint64)(b.Words())
	if BigEndian && bits.UintSize == 32 {
		return bits.RotateLeft64(w, 32)
	}
	return w
}

// SetWord makes w b's magnitude, of 64 bits.
func (b *HeapBigIntObj) SetWord(w uint64) {
	if BigEndian && bits.UintSize == 32 {
		w = bits.RotateLeft64(w, 32)
	}
	*(*uint64)(b.Words()) = w
}
