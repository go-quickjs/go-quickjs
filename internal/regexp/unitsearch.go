package regexp

import (
	"bytes"
	"encoding/binary"
	"unsafe"
)

// A subject past ASCII is matched by its code units, which Go has no
// bytes.IndexByte for. indexUnit looks for one byte of the unit with
// bytes.IndexByte over the units' bytes, and takes a byte found in the
// unit's place for it where the rest of that unit is the unit's too. The
// byte is the low one, which differs from character to character, where
// the high byte is shared by a script's characters -- 0 for every ASCII
// and Latin-1 one. A unit whose low byte is 0 is looked for four units at
// a time, as a word: whether any of its lanes is the unit -- the test for
// a zero lane of the word xored with it, which only ever errs towards yes,
// the lanes then read one by one.

// laneOnes and laneHighs are a 1 and the high bit of each 16-bit lane of
// a word.
const (
	laneOnes  = 0x0001000100010001
	laneHighs = 0x8000800080008000
)

// lowByte is where a unit's low byte is in its two bytes in memory: 0 on a
// little-endian machine, 1 on a big-endian one.
var lowByte = int(binary.NativeEndian.Uint16([]byte{0, 1}) & 1)

// indexUnit is the first position of u in s from pos on, or len(s).
func indexUnit(s []uint16, pos int, u uint16) int {
	if pos < len(s) && s[pos] == u {
		return pos
	}
	if n := len(s) - pos; n >= 16 && byte(u) != 0 {
		return indexUnitByte(s, pos, u)
	} else if n >= 8 {
		b := unitBytes(s)
		want := uint64(u) * laneOnes
		for ; pos+4 <= len(s); pos += 4 {
			w := binary.NativeEndian.Uint64(b[2*pos:]) ^ want
			if (w-laneOnes)&^w&laneHighs != 0 {
				break
			}
		}
	}
	for ; pos < len(s); pos++ {
		if s[pos] == u {
			return pos
		}
	}
	return len(s)
}

// indexUnitByte is indexUnit by u's low byte, which is not 0.
func indexUnitByte(s []uint16, pos int, u uint16) int {
	b, c := unitBytes(s), byte(u)
	for at := 2*pos + lowByte; ; at++ {
		i := bytes.IndexByte(b[at:], c)
		if i < 0 {
			return len(s)
		}
		at += i
		// A byte found at the other place in its unit is a high byte.
		if k := at >> 1; at&1 == lowByte && s[k] == u {
			return k
		}
	}
}

// unitBytes views UTF-16 units as their bytes in memory.
func unitBytes(s []uint16) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(s))), 2*len(s))
}
