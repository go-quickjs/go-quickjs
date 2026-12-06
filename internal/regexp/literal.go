package regexp

// A pattern's required literal is a run of characters every match contains,
// at a distance from where the match begins that has bounds: the "Qngr(" in
// (^|[^\\])"\/Qngr\(, which is 0 or 1 characters in. A search looks for the
// literal first and tries only the positions it could have been reached from,
// rather than every position in turn: a subject without it has no match, found
// by one scan, and one with it is tried only where it is. The first units say
// which positions a match can begin at; this says where it can, which is what
// a pattern that can begin with nearly anything needs.
//
// It is worked out for a pattern without the unicode flag, where a character
// is a code unit and the distance a count of them.

// literalOnly is the code units of a pattern that is nothing but characters
// of the Basic Multilingual Plane, none of them a surrogate, or nil: what
// such a pattern matches is that run of units, where it is first found.
func literalOnly(n node) []uint16 {
	var units []uint16
	add := func(n node) bool {
		c, ok := n.(nodeChar)
		if !ok || c.r >= 0x10000 || isSurrogateRune(c.r) {
			return false
		}
		units = append(units, uint16(c.r))
		return true
	}
	switch n := n.(type) {
	case nodeChar:
		if !add(n) {
			return nil
		}
	case nodeSeq:
		for _, item := range n.items {
			if !add(item) {
				return nil
			}
		}
	default:
		return nil
	}
	return units
}

// literal is code units a search looks for, and, where every one is ASCII,
// the same as bytes, which a search over bytes looks for with strings.Index.
type literal struct {
	units []uint16
	// ascii is the units as bytes when isASCII is set.
	ascii   string
	isASCII bool
	// rare is the index of the unit a search over code units looks for
	// first (rareUnit).
	rare int
}

// newLiteral is the literal of units.
func newLiteral(units []uint16) *literal {
	l := &literal{units: units}
	l.setASCII()
	return l
}

// unitFrequency is how often each ASCII unit is found in text, on a log
// scale of 0 to 255: the bytes of test262's tests, 40 MB of script --
// code, its strings and its comments. A unit past ASCII counts as
// pastASCIIFrequency.
var unitFrequency = [128]uint8{
	32, 0, 0, 0, 0, 0, 0, 0, 0, 83, 231, 26, 26, 88, 0, 0,
	0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
	255, 153, 215, 144, 161, 154, 123, 193, 214, 214, 185, 169, 226, 211, 223, 212,
	222, 215, 210, 199, 196, 192, 193, 188, 185, 191, 208, 206, 145, 198, 171, 164,
	131, 198, 187, 200, 197, 201, 190, 161, 173, 194, 141, 146, 188, 186, 184, 186,
	191, 104, 182, 198, 205, 172, 185, 159, 116, 165, 162, 202, 181, 202, 138, 182,
	169, 236, 207, 224, 223, 245, 216, 212, 218, 233, 189, 180, 227, 218, 235, 235,
	221, 150, 238, 234, 240, 222, 203, 200, 200, 215, 164, 197, 162, 197, 106, 0,
}

// pastASCIIFrequency is the frequency rareUnit gives a unit past ASCII:
// rarer than a lowercase letter, but not than most capitals, as a
// subject that has one has others.
const pastASCIIFrequency = 160

// rareUnit is the index of the unit of units the least frequent in text
// (unitFrequency), the first of them: the one a search looks for, which a
// subject has the fewest of that are not the literal's. A literal's first
// unit had been, which in JSON is often a quotation mark -- Octane's
// search for "\/Qngr( stopped at every one of a subject's 358, where it
// has 31 Q.
func rareUnit(units []uint16) int {
	best, rare := 256, 0
	for i, u := range units {
		f := pastASCIIFrequency
		if u < 128 {
			f = int(unitFrequency[u])
		}
		if f < best {
			best, rare = f, i
		}
	}
	return rare
}

// setASCII sets ascii and isASCII from the units, and rare.
func (l *literal) setASCII() {
	l.rare = rareUnit(l.units)
	b := make([]byte, len(l.units))
	for i, u := range l.units {
		if u >= 0x80 {
			l.ascii, l.isASCII = "", false
			return
		}
		b[i] = byte(u)
	}
	l.ascii, l.isASCII = string(b), true
}

// requiredLit is a pattern's required literal: its code units, and the least
// and the most units between the start of a match and the literal.
type requiredLit struct {
	literal
	minOff, maxOff int
}

// maxLitOffset bounds the distance a literal is looked for at: past it, the
// positions to try before each occurrence are too many for finding it first
// to save anything.
const maxLitOffset = 64

// requiredOf is the required literal of a pattern whose case is folded when
// fold is set, or nil when it has none worth searching for: none of two
// characters or more at a bounded distance from the start.
func requiredOf(n node, fold bool) *requiredLit {
	var best, run requiredLit
	lo, hi := 0, 0
	end := func() {
		if len(run.units) > len(best.units) {
			best = run
		}
		run = requiredLit{}
	}
	var walk func(n node) bool
	walk = func(n node) bool {
		switch n := n.(type) {
		case nodeSeq:
			for _, item := range n.items {
				if !walk(item) {
					return false
				}
			}
			return true
		case nodeGroup:
			return walk(n.item)
		case nodeChar:
			if n.r < 0x10000 && !isSurrogateRune(n.r) && (!fold || !hasCase(n.r)) {
				if len(run.units) == 0 {
					run.minOff, run.maxOff = lo, hi
				}
				run.units = append(run.units, uint16(n.r))
				lo++
				hi++
				return true
			}
		}
		// Anything else ends the run, and moves the bounds by its width.
		end()
		wlo, whi := width(n)
		lo += wlo
		if whi < 0 || hi+whi > maxLitOffset {
			return false
		}
		hi += whi
		return true
	}
	walk(n)
	end()
	if len(best.units) < 2 || best.maxOff > maxLitOffset {
		return nil
	}
	best.setASCII()
	return &best
}

// width is the least and the most code units a node matches without the
// unicode flag, the most -1 when it has no bound.
func width(n node) (lo, hi int) {
	switch n := n.(type) {
	case nodeEmpty, nodeAssert, nodeLook:
		return 0, 0
	case nodeChar:
		if n.r >= 0x10000 {
			return 2, 2
		}
		return 1, 1
	case nodeAny, nodeClass:
		return 1, 1
	case nodeSeq:
		for _, item := range n.items {
			l, h := width(item)
			lo += l
			if hi >= 0 {
				if h < 0 {
					hi = -1
				} else {
					hi += h
				}
			}
		}
		return lo, hi
	case nodeAlt:
		for i, alt := range n.alts {
			l, h := width(alt)
			if i == 0 || l < lo {
				lo = l
			}
			if i == 0 || hi >= 0 && (h < 0 || h > hi) {
				hi = h
			}
		}
		return lo, hi
	case nodeRepeat:
		l, h := width(n.item)
		lo = l * n.min
		switch {
		case n.max < 0 || h < 0:
			if h == 0 {
				return lo, 0
			}
			return lo, -1
		case h > 0 && n.max > maxLitOffset/h:
			return lo, -1
		}
		return lo, h * n.max
	case nodeGroup:
		return width(n.item)
	case nodeModifier:
		return width(n.item)
	}
	// A backreference matches what its group did, of any length.
	return 0, -1
}

// hasCase reports whether a character folds to another, which a
// case-insensitive literal would then have to match too.
func hasCase(r rune) bool {
	if r < 128 {
		return r|0x20 >= 'a' && r|0x20 <= 'z'
	}
	// Past ASCII, a character may fold to an ASCII one -- the Kelvin sign to k
	// -- or be folded to, so none is taken as caseless.
	return true
}

func isSurrogateRune(r rune) bool { return r >= 0xD800 && r <= 0xDFFF }

// hasUnits reports whether lit's units are s's at pos: an opString's match.
func hasUnits(s []uint16, l *literal, pos int) bool {
	n := len(l.units)
	if uint(pos) > uint(len(s)) || n > len(s)-pos {
		return false
	}
	for i, u := range s[pos : pos+n] {
		if u != l.units[i] {
			return false
		}
	}
	return true
}

// indexUnits is the first position at or after from where lit occurs in s, or
// -1. Look for the estimated rare unit first. A failed comparison gives
// another unit worth searching for in this subject.
func indexUnits(s []uint16, l *literal, from int) int {
	lit := l.units
	k, last := l.rare, len(s)-len(lit)
search:
	for i := from; i <= last; {
		p := indexUnit(s, i+k, lit[k]) - k
		if p > last {
			return -1
		}
		for j, u := range lit {
			if s[p+j] != u {
				// Try the rejecting unit once. If it too is
				// common, return to the original filter.
				if k == l.rare {
					k = j
				} else {
					k = l.rare
				}
				i = p + 1
				continue search
			}
		}
		return p
	}
	return -1
}

// foldLiteralOf is the literal of a pattern of the i flag, not the unicode
// flag, whose units are a literal's (literalOnly): the units in lower case,
// where each is ASCII and matches, case folded, only itself and its other
// case in ASCII, as every ASCII character does without the unicode flag,
// whose folding keeps a character past ASCII from matching one in it --
// the Kelvin sign is no k -- or nil.
func foldLiteralOf(units []uint16) *literal {
	lower := make([]uint16, len(units))
	for i, u := range units {
		if u >= 0x80 {
			return nil
		}
		set, ok := foldSetOf(rune(u), false)
		if !ok {
			return nil
		}
		l := lowerASCII(byte(u))
		for _, f := range set {
			if f >= 0x80 || lowerASCII(byte(f)) != l {
				return nil
			}
		}
		lower[i] = uint16(l)
	}
	return newLiteral(lower)
}

// lowerASCII is c in lower case, if it is an ASCII capital.
func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// foldPair is a fold literal's unit at i and its other case, the same
// unit where it has none.
func (l *literal) foldPair(i int) (lo, up byte) {
	lo = l.ascii[i]
	up = lo
	if 'a' <= lo && lo <= 'z' {
		up = lo - ('a' - 'A')
	}
	return lo, up
}

// indexFoldASCII is the first position at or after from where the fold
// literal l (foldLiteralOf) is in s, an ASCII subject, case aside, or -1:
// either case of its rare unit is looked for with bytes.IndexByte where it
// would be in an occurrence from each position on, the two kept apart, as
// indexPairFrom keeps them, so that the text is read past once however
// often one case is found, and the literal compared where one is.
func indexFoldASCII(s []byte, l *literal, from int) int {
	lit := l.ascii
	k, last := l.rare, len(s)-len(lit)
	lo, up := l.foldPair(k)
	next := [2]int{-1, -1}
	if lo == up {
		next[1] = len(s)
	}
	for i := from; i <= last; {
		pos := i + k
		if next[0] < pos {
			next[0] = indexByteFrom(s, pos, lo)
		}
		if next[1] < pos {
			next[1] = indexByteFrom(s, pos, up)
		}
		p := min(next[0], next[1]) - k
		if p > last {
			return -1
		}
		if equalFoldASCII(s[p:p+len(lit)], lit) {
			return p
		}
		i = p + 1
	}
	return -1
}

// equalFoldASCII reports whether b is lower, a fold literal's text, case
// aside.
func equalFoldASCII(b []byte, lower string) bool {
	for i := range len(lower) {
		if c, l := b[i], lower[i]; c != l && (l < 'a' || l > 'z' || c != l-('a'-'A')) {
			return false
		}
	}
	return true
}

// indexFoldUnits is indexFoldASCII over code units: a unit past ASCII is
// none of the literal's, nor either of their cases.
func indexFoldUnits(s []uint16, l *literal, from int) int {
	lit := l.ascii
	k, last := l.rare, len(s)-len(lit)
	lo, up := l.foldPair(k)
	for i := from; i <= last; {
		p := indexUnit(s, i+k, uint16(lo))
		if up != lo {
			p = min(p, indexUnit(s[:p], i+k, uint16(up)))
		}
		p -= k
		if p > last {
			return -1
		}
		j := 0
		for j < len(lit) {
			c, l := s[p+j], lit[j]
			if c != uint16(l) && (l < 'a' || l > 'z' || c != uint16(l-('a'-'A'))) {
				break
			}
			j++
		}
		if j == len(lit) {
			return p
		}
		i = p + 1
	}
	return -1
}
