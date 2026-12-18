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
// each byte's count summed by a multiplication into the top byte, which is
// shifted down before it is made an int: an int of 32 bits keeps only the
// product's low half.
func unitStarts(w uint64) int {
	if w&unitWordHigh == 0 {
		return 8
	}
	starts := (w&(w<<1) | ^w) & unitWordHigh
	lead4 := w & (w << 1) & (w << 2) & (w << 3) & unitWordHigh
	return int((((starts >> 7) + (lead4 >> 7)) * 0x0101010101010101) >> 56)
}

// unitWord is the eight bytes of b at i, which has them.
func unitWord(b string, i int) uint64 {
	s := b[i : i+8]
	return uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
		uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
}

// unitsOn counts on from the position (i, u) a word at a time while code
// unit goal is more than eight units on -- nine at most begin in eight
// bytes, seven and a pair's two at the last -- so that every word counted
// is walked past, and then onto the lead of the next unit: the position
// from which the units left, eight at most, are stepped over one sequence
// at a time from their leads (seekUnit, substringFar).
func unitsOn(b string, i, u, goal int) (int, int) {
	for far := goal - 8; u < far && i+8 <= len(b); i += 8 {
		u += unitStarts(unitWord(b, i))
	}
	for i < len(b) && b[i]&0xC0 == 0x80 {
		i++
	}
	return i, u
}

// unitsBack steps back from the position (j, v), a word at a time, to one
// at or before code unit target -- from the end of b and its units, say --
// on the lead of the unit after it.
func unitsBack(b string, j, v, target int) (int, int) {
	for v > target {
		if j < 8 {
			return 0, 0
		}
		j, v = j-8, v-unitStarts(unitWord(b, j-8))
	}
	for j < len(b) && b[j]&0xC0 == 0x80 {
		j++
	}
	return j, v
}

// seekUnit finds the byte at which code unit target of b begins, counting
// on from the position (i, u), u <= target, i a lead or the end of b: a
// word at a time while far (unitsOn), then a sequence at a time. ok is
// false where target is the second half of a pair, whose four bytes begin
// at the byte returned.
func seekUnit(b string, i, u, target int) (at int, ok bool) {
	if target-u > 8 {
		i, u = unitsOn(b, i, u, target)
	}
	for u < target {
		switch c := b[i]; {
		case c < 0x80:
			i++
		case c < 0xE0:
			i += 2
		case c < 0xF0:
			i += 3
		default:
			if u+1 == target {
				return i, false
			}
			i += 4
			u++
		}
		u++
	}
	return i, true
}

// seekUnitBack is seekUnit from a position after target, (j, v), the end
// of b and its units say: it steps back to one before and counts on.
func seekUnitBack(b string, j, v, target int) (at int, ok bool) {
	j, v = unitsBack(b, j, v, target)
	return seekUnit(b, j, v, target)
}
