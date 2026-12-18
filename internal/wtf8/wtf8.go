// Package wtf8 encodes and decodes JavaScript strings that contain lone
// surrogates.
//
// A JavaScript string is a sequence of UTF-16 code units with no well-formedness
// requirement, so "\uD83D" -- the high half of an emoji with nothing after it --
// is a perfectly ordinary one-code-unit string. Slicing between the halves of a
// surrogate pair produces one, String.fromCharCode can produce one directly, and
// a script may compare, concatenate and index them like any other string.
//
// Go's string type is UTF-8, and Go's UTF-8 machinery refuses to represent a
// surrogate: utf8.EncodeRune and strings.Builder.WriteRune both substitute
// U+FFFD, and ranging over a string decodes a surrogate's bytes as U+FFFD. An
// engine that stores JavaScript strings as Go strings must therefore encode
// surrogates itself.
//
// WTF-8 is that encoding. It is UTF-8 extended to allow the three-byte form for
// the surrogate range U+D800..U+DFFF, which is exactly the encoding Go's
// decoders reject. Because the surrogate range is otherwise unused in UTF-8,
// well-formed text is unaffected: WTF-8 and UTF-8 agree on every string that
// contains no lone surrogate.
package wtf8

import (
	"math/bits"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

const (
	surrogateMin = 0xD800
	surrogateMax = 0xDFFF
	// surrHighMin and surrLowMin bound the two halves of a pair.
	surrHighMin = 0xD800
	surrHighMax = 0xDBFF
	surrLowMin  = 0xDC00
	surrLowMax  = 0xDFFF
)

// IsSurrogate reports whether r is in the surrogate range.
func IsSurrogate(r rune) bool { return r >= surrogateMin && r <= surrogateMax }

// RuneLen returns the number of bytes needed to encode r, including the
// three-byte form for a surrogate.
func RuneLen(r rune) int {
	if IsSurrogate(r) {
		return 3
	}
	n := utf8.RuneLen(r)
	if n < 0 {
		// An out-of-range value encodes as the replacement character.
		return 3
	}
	return n
}

// AppendRune appends the encoding of r to dst.
func AppendRune(dst []byte, r rune) []byte {
	if IsSurrogate(r) {
		// The ordinary three-byte UTF-8 layout, applied to a value Go's encoder
		// would reject.
		return append(dst,
			byte(0xE0|(r>>12)),
			byte(0x80|((r>>6)&0x3F)),
			byte(0x80|(r&0x3F)))
	}
	return utf8.AppendRune(dst, r)
}

// DecodeRune decodes the code point at the start of s, recognizing the
// three-byte encoding of a surrogate.
//
// It returns utf8.RuneError with a size of 1 for invalid input, matching
// utf8.DecodeRuneInString so that callers can treat the two alike.
func DecodeRune(s string) (r rune, size int) {
	if len(s) == 0 {
		return utf8.RuneError, 0
	}
	if s[0] < utf8.RuneSelf {
		return rune(s[0]), 1
	}
	if r, ok := decodeSurrogateAt(s, 0); ok {
		return r, 3
	}
	return utf8.DecodeRuneInString(s)
}

// decodeSurrogateAt reports whether a surrogate is encoded at s[i:].
//
// The three-byte encoding of U+D800..U+DFFF always begins with 0xED followed by
// a continuation byte in 0xA0..0xBF, which is what distinguishes it from every
// well-formed three-byte sequence.
func decodeSurrogateAt(s string, i int) (rune, bool) {
	if i+2 >= len(s) || s[i] != 0xED {
		return 0, false
	}
	b1, b2 := s[i+1], s[i+2]
	if b1 < 0xA0 || b1 > 0xBF || b2 < 0x80 || b2 > 0xBF {
		return 0, false
	}
	return 0xD000 | rune(b1&0x3F)<<6 | rune(b2&0x3F), true
}

// DecodeSurrogateAt exposes the surrogate check for callers that scan a string
// themselves.
func DecodeSurrogateAt(s string, i int) (rune, bool) { return decodeSurrogateAt(s, i) }

// ToUTF16 converts a WTF-8 string to UTF-16 code units, which is the
// representation JavaScript semantics are defined over.
func ToUTF16(s string) []uint16 {
	out := make([]uint16, 0, len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			out = append(out, uint16(c))
			i++
			continue
		}
		if r, ok := decodeSurrogateAt(s, i); ok {
			out = append(out, uint16(r))
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r > 0xFFFF {
			hi, lo := utf16.EncodeRune(r)
			out = append(out, uint16(hi), uint16(lo))
		} else {
			out = append(out, uint16(r))
		}
		i += size
	}
	return out
}

// FromUTF16 converts UTF-16 code units to WTF-8.
//
// A valid surrogate pair is combined into a single code point, so that a string
// built from well-formed halves is ordinary UTF-8; an unpaired half is encoded
// on its own rather than replaced.
func FromUTF16(u []uint16) string {
	s, _ := FromUTF16ASCII(u)
	return s
}

// FromUTF16ASCII is FromUTF16, and reports whether every code unit is ASCII.
//
// The text's length is measured first, so that it is written once, into room
// of its size.
func FromUTF16ASCII(u []uint16) (string, bool) {
	n, ascii := 0, true
	for i := 0; i < len(u); i++ {
		switch c := rune(u[i]); {
		case c < utf8.RuneSelf:
			n++
		case c < 0x800:
			n += 2
			ascii = false
		case c >= surrHighMin && c <= surrHighMax && i+1 < len(u) &&
			rune(u[i+1]) >= surrLowMin && rune(u[i+1]) <= surrLowMax:
			n += 4
			i++
			ascii = false
		default:
			n += 3
			ascii = false
		}
	}
	if n == 0 {
		return "", true
	}
	// Short text is written on the stack and converted, which costs a string
	// of a byte nothing at all and a short one the allocator's smallest
	// size; longer text is written into room of its own, which becomes the
	// string.
	if n <= 32 {
		var short [32]byte
		return string(appendUTF16(short[:0], u, ascii)), ascii
	}
	buf := appendUTF16(make([]byte, 0, n), u, ascii)
	return unsafe.String(unsafe.SliceData(buf), len(buf)), ascii
}

// appendUTF16 appends the WTF-8 encoding of UTF-16 code units, every one of
// them ASCII where ascii says so.
func appendUTF16(buf []byte, u []uint16, ascii bool) []byte {
	if ascii {
		for _, c := range u {
			buf = append(buf, byte(c))
		}
		return buf
	}
	for i := 0; i < len(u); i++ {
		c := rune(u[i])
		switch {
		case c < utf8.RuneSelf:
			buf = append(buf, byte(c))
		case c < 0x800:
			buf = append(buf, byte(0xC0|c>>6), byte(0x80|c&0x3F))
		case c >= surrHighMin && c <= surrHighMax && i+1 < len(u) &&
			rune(u[i+1]) >= surrLowMin && rune(u[i+1]) <= surrLowMax:
			buf = utf8.AppendRune(buf, utf16.DecodeRune(c, rune(u[i+1])))
			i++
		default:
			// The three-byte layout, which a lone surrogate has too.
			buf = append(buf, byte(0xE0|c>>12), byte(0x80|(c>>6)&0x3F), byte(0x80|c&0x3F))
		}
	}
	return buf
}

// Count returns the number of UTF-16 code units a WTF-8 string encodes, which
// is what JavaScript reports as its length.
//
// The characters most text is made of are told from their bytes here. A first
// byte with its range's limits on the second -- 0xE0, 0xED, 0xF0, 0xF4 -- and
// anything malformed are left to the decoder below, which alone says what
// such a byte counts for.
func Count(s string) int {
	n, _ := Scan(s)
	return n
}

// Scan is Count, and reports too whether s is canonical WTF-8: valid UTF-8
// but for surrogates in their three-byte form, no two of which make a pair
// (which WTF-8 spells as the pair's code point). What Count makes of any
// other bytes -- a byte no sequence takes counts for one code unit, U+FFFD
// -- is what Canonical writes, so that the two agree on the length.
func Scan(s string) (n int, canonical bool) {
	canonical = true
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			n++
			i++
			continue
		}
		switch {
		case c >= 0xC2 && c < 0xE0:
			if i+1 < len(s) && s[i+1]&0xC0 == 0x80 {
				n++
				i += 2
				continue
			}
		case c > 0xE0 && c < 0xF0 && c != 0xED:
			if i+2 < len(s) && s[i+1]&0xC0 == 0x80 && s[i+2]&0xC0 == 0x80 {
				n++
				i += 3
				continue
			}
		case c > 0xF0 && c < 0xF4:
			if i+3 < len(s) && s[i+1]&0xC0 == 0x80 && s[i+2]&0xC0 == 0x80 && s[i+3]&0xC0 == 0x80 {
				n += 2
				i += 4
				continue
			}
		}
		if c, ok := decodeSurrogateAt(s, i); ok {
			// An encoded surrogate is one code unit despite being three bytes.
			if c <= surrHighMax {
				if lo, ok := decodeSurrogateAt(s, i+3); ok && lo >= surrLowMin {
					canonical = false
				}
			}
			n++
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			canonical = false
		}
		if r > 0xFFFF {
			// A code point outside the basic multilingual plane is a pair.
			n += 2
		} else {
			n++
		}
		i += size
	}
	return n, canonical
}

// Canonical returns s as canonical WTF-8 (Scan): every byte no sequence
// takes is replaced by U+FFFD, one for each such byte, as ranging over a Go
// string decodes it, and two encoded surrogates that make a pair are joined
// into the pair's code point. The code units are those Count counts.
func Canonical(s string) string {
	buf := make([]byte, 0, len(s)+8)
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			buf = append(buf, c)
			i++
			continue
		}
		if hi, ok := decodeSurrogateAt(s, i); ok {
			if hi <= surrHighMax {
				if lo, ok := decodeSurrogateAt(s, i+3); ok && lo >= surrLowMin {
					buf = utf8.AppendRune(buf, utf16.DecodeRune(hi, lo))
					i += 6
					continue
				}
			}
			buf = append(buf, s[i:i+3]...)
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			buf = utf8.AppendRune(buf, utf8.RuneError)
		} else {
			buf = append(buf, s[i:i+size]...)
		}
		i += size
	}
	return string(buf)
}

// IsASCII reports whether every byte is below 0x80, in which case byte offsets
// and code-unit offsets coincide and indexing needs no conversion.
func IsASCII(s string) bool {
	return ASCIIPrefix(s) == len(s)
}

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
