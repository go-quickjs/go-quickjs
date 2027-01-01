package vm

import (
	"unicode/utf16"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// nearPoint reads a code point near either end of a flat string without
// decoding the whole string into a UTF-16 side table. At the low half of a
// pair it gives that half alone. After two such reads, or for an index
// farther in, leave the caller to make the units that native code can read
// directly.
func (r *Runtime) nearPoint(s String, text string, length, i int) rune {
	return nearPointHdr(r.heap.StringHdr(heap.Ref(s)), text, length, i)
}

func nearPointHdr(sh *heap.StringHeader, text string, length, i int) rune {
	if i >= 8 && length-i > 8 {
		return -1
	}
	if sh != nil {
		if sh.Aux16&heap.StrFlagBuilding != 0 {
			return -1
		}
		if sh.Flags&heap.ColorMask != heap.ColorImmortal {
			switch sh.Aux16 & (heap.StrFlagNearRead1 | heap.StrFlagNearRead2) {
			case 0:
				sh.Aux16 |= heap.StrFlagNearRead1
			case heap.StrFlagNearRead1:
				sh.Aux16 = (sh.Aux16 &^ heap.StrFlagNearRead1) | heap.StrFlagNearRead2
			default:
				return -1
			}
		}
	}
	var at int
	var whole bool
	if i < length-i {
		at, whole = seekUnit(text, 0, 0, i)
	} else {
		at, whole = seekUnitBack(text, len(text), length, i)
	}
	c, _ := wtf8.DecodeRune(text[at:])
	if !whole {
		_, c = utf16.EncodeRune(c)
	}
	return c
}
