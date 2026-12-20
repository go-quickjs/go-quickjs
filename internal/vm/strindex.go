package vm

import (
	"unicode/utf16"

	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// nearPoint reads a code point near either end of a flat string without
// decoding the whole string. At the low half of a pair it gives that
// half alone. After two such reads, or for an index farther in, leave
// the caller to make the units that native code can read directly.
func (s *String) nearPoint(i int) rune {
	const (
		readOnce  = 0x10 // apart from the append counts, builder marks and strRooted
		readTwice = readOnce + 1
	)
	if i >= 8 && s.length-i > 8 || s.building {
		return -1
	}
	switch s.ropes {
	case 0:
		s.ropes = readOnce
	case readOnce:
		s.ropes = readTwice
	default:
		return -1
	}
	var at int
	var whole bool
	if i < s.length-i {
		at, whole = seekUnit(s.s, 0, 0, i)
	} else {
		at, whole = seekUnitBack(s.s, len(s.s), s.length, i)
	}
	c, _ := wtf8.DecodeRune(s.s[at:])
	if !whole {
		_, c = utf16.EncodeRune(c)
	}
	return c
}
