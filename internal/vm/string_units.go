package vm

// Where a code unit of WTF-8 text begins, found by counting rather than
// decoding. A byte begins a code unit unless it continues a sequence
// (10xxxxxx); a four-byte sequence (from 0xF0) spells a pair, two units, and
// every other sequence one, a lone surrogate's three bytes too. So the units
// that begin in a span of bytes are its bytes, less its continuation bytes,
// plus its four-byte leads, counted eight bytes at a time.
//
// A position is a byte i and the number u of units that begin before it,
// which i may lie inside a sequence of: the count is the same either way.

// unitWordHigh is each byte's top bit of a word of eight bytes.
const unitWordHigh = 0x8080808080808080

// unitStarts is how many code units begin in the eight bytes of w: one at
// each byte that is no continuation, and a second at each four-byte lead,
// each byte's count summed by a multiplication.
func unitStarts(w uint64) int {
	if w&unitWordHigh == 0 {
		return 8
	}
	starts := (w&(w<<1) | ^w) & unitWordHigh
	lead4 := w & (w << 1) & (w << 2) & (w << 3) & unitWordHigh
	return int(((starts>>7)+(lead4>>7))*0x0101010101010101) >> 56
}

// unitWord is the eight bytes of b at i, which has them.
func unitWord(b string, i int) uint64 {
	s := b[i : i+8]
	return uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
		uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
}

// seekUnits finds the bytes at which code units first and second of b
// begin, u <= first <= second <= the units of b, counting on from the
// position (i, u): a cut's two ends in one walk. split is 1 where first,
// and 2 where second, is the second half of a pair, whose four bytes begin
// at the byte returned for it; the walk stops at the first such.
func seekUnits(b string, i, u, first, second int) (at1, at2, split int) {
	goal := first
	for {
		for i+8 <= len(b) {
			n := unitStarts(unitWord(b, i))
			if u+n > goal {
				break
			}
			i, u = i+8, u+n
		}
		for ; i < len(b); i++ {
			c := b[i]
			if c&0xC0 == 0x80 {
				continue
			}
			if u == goal {
				break
			}
			if c >= 0xF0 {
				if u+1 == goal {
					if goal == first {
						return i, i, 1
					}
					return at1, i, 2
				}
				u += 2
			} else {
				u++
			}
		}
		if goal == second {
			if goal == first {
				return i, i, 0
			}
			return at1, i, 0
		}
		at1, goal = i, second
	}
}

// unitsBack steps back from the position (j, v), a word at a time, to one
// at or before code unit target: the end of b and its units, say.
func unitsBack(b string, j, v, target int) (int, int) {
	for v > target {
		if j < 8 {
			return 0, 0
		}
		j, v = j-8, v-unitStarts(unitWord(b, j-8))
	}
	return j, v
}

// seekUnit finds the byte at which code unit target of b begins, counting
// on from the position (i, u), u <= target. ok is false where target is
// the second half of a pair, whose four bytes begin at the byte returned.
func seekUnit(b string, i, u, target int) (at int, ok bool) {
	at, _, split := seekUnits(b, i, u, target, target)
	return at, split == 0
}

// seekUnitBack is seekUnit from a position after target, (j, v), the end
// of b and its units say: it steps back to one before and counts on.
func seekUnitBack(b string, j, v, target int) (at int, ok bool) {
	j, v = unitsBack(b, j, v, target)
	return seekUnit(b, j, v, target)
}
