package heap

import (
	"slices"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

// TestDecodeUnits16: a string's code units, by the decoder that takes short
// sequences in place, are those of its code points one by one: sequences of each
// size beside each other and at the end, lone surrogates, and bytes that are
// none.
func TestDecodeUnits16(t *testing.T) {
	t.Parallel()
	parts := []string{"", "a", "é", "日", "\U0001F600", "\xed\xa0\x80", "\xed\xb0\x80", "\x80", "\xc3", "\xe6\x97", "\xf0\x9f\x98", "\xff"}
	for _, a := range parts {
		for _, b := range parts {
			for _, c := range parts {
				s := a + b + c
				var want []uint16
				for i := 0; i < len(s); {
					cp, n := decodeWTF8Rune(s[i:])
					if i += n; cp > 0xFFFF {
						want = utf16.AppendRune(want, cp)
					} else {
						want = append(want, uint16(cp))
					}
				}
				got := make([]uint16, len(want))
				if n := decodeUnits16(got, s); n != len(want) || !slices.Equal(got, want) {
					t.Errorf("%+q (valid %v): %d units %x, want %x", s, utf8.ValidString(s), n, got, want)
				}
			}
		}
	}
}
