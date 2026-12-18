package wtf8

// ASCIIPrefix and what follows it are a file of their own, after
// wtf8.go and the layout lock's pad XA (wtf8_a_layoutpad.go), which
// holds ASCIIPrefix at its offset: JSON.stringify's strings ask it.

import (
	"math/bits"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// ASCIIPrefix is the length of the longest prefix of s that is ASCII, found a
// word at a time.
func ASCIIPrefix(s string) int {
	i := 0
	for ; i+8 <= len(s); i += 8 {
		if w := Load64(s, i) & highBits; w != 0 {
			return i + bits.TrailingZeros64(w)>>3
		}
	}
	for ; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			break
		}
	}
	return i
}

// highBits is the top bit of each byte of a word.
const highBits = 0x8080808080808080

// Load64 is the eight bytes of s from i as a word, the first the lowest,
// whatever the machine's order: the compiler makes it one load where the
// machine can load a word at any address.
func Load64(s string, i int) uint64 {
	b := s[i : i+8]
	return uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
}

// WellFormed reports whether s contains no lone surrogate, which is what
// String.prototype.isWellFormed tests.
//
// A surrogate's three bytes begin with 0xED, which no sequence has after its
// first byte, so the bytes are searched for it (strings.IndexByte) rather
// than decoded a character at a time.
func WellFormed(s string) bool {
	for i := 0; ; i++ {
		j := strings.IndexByte(s[i:], 0xED)
		if j < 0 {
			return true
		}
		i += j
		if _, ok := decodeSurrogateAt(s, i); ok {
			return false
		}
	}
}

// ToWellFormed replaces every lone surrogate with U+FFFD, which is what
// String.prototype.toWellFormed does.
func ToWellFormed(s string) string {
	if WellFormed(s) {
		return s
	}
	buf := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			buf = append(buf, s[i])
			i++
			continue
		}
		if _, ok := decodeSurrogateAt(s, i); ok {
			buf = utf8.AppendRune(buf, utf8.RuneError)
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		buf = utf8.AppendRune(buf, r)
		i += size
	}
	return string(buf)
}

// UnpairedEnds reports whether a string ends with an unpaired high surrogate or
// begins with an unpaired low surrogate.
//
// Those are the two ends a concatenation has to look at: joining the first to
// the second makes a code point, which WTF-8 spells as one sequence rather than
// two.
func UnpairedEnds(s string) (endsHigh, startsLow bool) {
	if len(s) < 3 {
		return false, false
	}
	if c, ok := decodeSurrogateAt(s, len(s)-3); ok && c >= surrHighMin && c <= surrHighMax {
		endsHigh = true
	}
	if c, ok := decodeSurrogateAt(s, 0); ok && c >= surrLowMin && c <= surrLowMax {
		startsLow = true
	}
	return endsHigh, startsLow
}

// AppendJoin appends s to dst, combining a surrogate pair split across the
// boundary into the single code point it spells.
//
// It is what a builder that assembles a string out of pieces needs: a string is
// its code units, so the two halves that meet at a boundary are the same
// character as the pair -- and a character has one spelling, or two strings
// with the same code units would not compare equal.
func AppendJoin(dst []byte, s string) []byte {
	if len(dst) >= 3 && len(s) >= 3 {
		hi, hok := decodeSurrogateBytes(dst[len(dst)-3:])
		lo, lok := decodeSurrogateAt(s, 0)
		if hok && lok && hi >= surrHighMin && hi <= surrHighMax &&
			lo >= surrLowMin && lo <= surrLowMax {
			dst = utf8.AppendRune(dst[:len(dst)-3], utf16.DecodeRune(hi, lo))
			return append(dst, s[3:]...)
		}
	}
	return append(dst, s...)
}

// decodeSurrogateBytes is decodeSurrogateAt over the bytes a builder holds.
func decodeSurrogateBytes(b []byte) (rune, bool) {
	if len(b) < 3 || b[0] != 0xED {
		return 0, false
	}
	b1, b2 := b[1], b[2]
	if b1 < 0xA0 || b1 > 0xBF || b2 < 0x80 || b2 > 0xBF {
		return 0, false
	}
	return 0xD000 | rune(b1&0x3F)<<6 | rune(b2&0x3F), true
}

// Join concatenates two WTF-8 strings, combining a surrogate pair split across
// the boundary into the single code point it spells.
func Join(a, b string) string {
	if len(a) >= 3 && len(b) >= 3 {
		hi, hok := decodeSurrogateAt(a, len(a)-3)
		lo, lok := decodeSurrogateAt(b, 0)
		if hok && lok && hi >= surrHighMin && hi <= surrHighMax &&
			lo >= surrLowMin && lo <= surrLowMax {
			var buf []byte
			buf = append(buf, a[:len(a)-3]...)
			buf = utf8.AppendRune(buf, utf16.DecodeRune(hi, lo))
			buf = append(buf, b[3:]...)
			return string(buf)
		}
	}
	return a + b
}

// DecodeUTF16 decodes valid WTF-8 of known length in code units. The
// caller has already validated the bytes and counted the units. In
// particular a three-byte sequence may encode an unpaired surrogate.
//
// It is last in the file, after Scan, so that Scan keeps its place in the
// binary: json_parse_unicode spends a quarter of its instructions there.
func DecodeUTF16(s string, length int) []uint16 {
	out := make([]uint16, length)
	for i, j := 0, 0; i < len(s); j++ {
		c := s[i]
		switch {
		case c < 0x80:
			out[j] = uint16(c)
			i++
		case c < 0xe0:
			out[j] = uint16(c&31)<<6 | uint16(s[i+1]&63)
			i += 2
		case c < 0xf0:
			out[j] = uint16(c&15)<<12 | uint16(s[i+1]&63)<<6 | uint16(s[i+2]&63)
			i += 3
		default:
			v := uint32(c&7)<<18 | uint32(s[i+1]&63)<<12 | uint32(s[i+2]&63)<<6 | uint32(s[i+3]&63)
			v -= 0x10000
			out[j] = 0xd800 + uint16(v>>10)
			j++
			out[j] = 0xdc00 + uint16(v&1023)
			i += 4
		}
	}
	return out
}
