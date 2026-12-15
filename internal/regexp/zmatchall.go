package regexp

import (
	"strings"
	"unsafe"
)

// LiteralASCII returns the nonempty text a search for re matches on an
// ASCII subject, or "" if a search for that text would not suffice.
func (re *Regexp) LiteralASCII() string {
	if lit := re.prog.litOnly; lit != nil && lit.isASCII && re.flags&FlagSticky == 0 && !re.prog.classOnly {
		return lit.ascii
	}
	return ""
}

// WideLiteral returns the read-only units of an exact non-ASCII literal
// searched anywhere, or nil. literalOnly excludes surrogates, so neither
// end of its encoding can cut a pair in WTF-8.
func (re *Regexp) WideLiteral() []uint16 {
	if lit := re.prog.litOnly; lit != nil && !lit.isASCII && re.flags&FlagSticky == 0 {
		return lit.units
	}
	return nil
}

// ClassASCII returns the read-only bitmap of a single character class
// searched anywhere on an ASCII subject. A sticky search stops at the
// first gap and cannot use the bitmap alone.
func (re *Regexp) ClassASCII() *[2]uint64 {
	if re.prog.classOnly && re.flags&FlagSticky == 0 {
		return &re.prog.asciiClasses[0]
	}
	return nil
}

// MatchAllASCIIInto is generic, instantiated by its caller with struct{}
// alone, so that its code is the caller's package's, laid out after its
// functions, and the package's own code is where it was: the engine's
// package vm, laid out after this one, is sensitive to where its code is.

// MatchAllASCIIInto appends to spans the matches of the pattern, global,
// over an ASCII subject s, one after another from its start, as a global
// replace or match collects them: each from where the last ended, past an
// empty one by one unit, until a match finds nothing or would begin past the
// end. Each is MatchASCIICheckedInto's at its start, its step budget its
// own, but the matcher is borrowed once for them all, not for each, and a
// pattern of nothing but characters, or of one class, is searched for where
// it is. tick is called before each match after the first, as the caller's
// loop counts its turns. A match's error or tick's ends the matches: next
// is then where the match it ended at would have begun, and -1 where the
// matches ran out. With whole, retain just the whole match's two offsets
// per hit, followed by the final hit's group offsets for the legacy statics.
// A failed search or interrupt must leave that last successful hit intact.
func MatchAllASCIIInto[_ any](re *Regexp, spans []int, s string, check, tick func() error, whole bool) (out []int, next int, err error) {
	return MatchAllASCIIIntoBatches[struct{}](re, spans, s, check, tick, whole, nil)
}

// MatchAllASCIIIntoBatches is MatchAllASCIIInto with an optional consumer of
// completed hits, with groups unless whole is set. The last hit stays
// in the returned slice with its groups, even after a miss or interrupt.
// The consumer must finish reading the hits before returning.
func MatchAllASCIIIntoBatches[_ any](re *Regexp, spans []int, s string, check, tick func() error, whole bool, batch func([]int)) (out []int, next int, err error) {
	b := unsafe.Slice(unsafe.StringData(s), len(s))
	sticky := re.flags&FlagSticky != 0
	prog := re.prog
	var (
		m    *matcher
		a    *matcherASCII
		lent bool
	)
	first := len(spans)
	flush := 0
	if batch != nil {
		flush = batchEnd(first, re.groupCount, whole)
	}
	if t := re.LiteralASCII(); t != "" {
		// Where the literal is next, from where the last ended.
		for pos := 0; pos <= len(s); {
			if len(spans) > first {
				if err := tick(); err != nil {
					return spans, pos, err
				}
			}
			if !strings.HasPrefix(s[pos:], t) {
				k := strings.Index(s[pos:], t)
				if k < 0 {
					break
				}
				pos += k
			}
			at := pos
			pos = at + len(t)
			spans = append(spans, at, pos)
			if len(spans) == flush {
				batch(spans[first : len(spans)-2])
				spans = append(spans[:first], at, pos)
			}
		}
		return spans, -1, nil
	}
	// A search writes its destination only on success. With whole,
	// write the next hit over the previous one's groups, keeping them
	// intact on a miss or an error.
	at, drop := first, 0
	if whole {
		drop = 2 * re.groupCount
	}
	// A pattern of an alternative anchored at the start and one of a run
	// of a class to the end has its matches past the start found where the
	// run begins (trimTail).
	tail := trimTailOf[struct{}](prog, sticky)
	runAt := -1
	for pos := 0; pos <= len(b); {
		if len(spans) > first {
			if err := tick(); err != nil {
				if a != nil {
					re.giveBackASCII(m, a, lent)
				}
				return spans, pos, err
			}
		}
		// Each match is written where it is appended.
		buf := spans[at:at]
		var caps []int
		// At the start, where the tail's pattern has its anchored
		// alternative, the start alone is tried.
		stk := sticky || tail.ok
		switch {
		case tail.ok && pos > 0:
			if runAt < 0 {
				runAt = tail.runStart(b)
			}
			caps = tail.match(buf, b, pos, runAt, re.groupCount)
		case prog.classOnly:
			caps = re.classMatchASCII(buf, b, pos, sticky)
		case prog.litOnly != nil && !sticky:
			if at := indexUnitsASCII(b, prog.litOnly, pos); at >= 0 {
				caps = append(buf[:0], at, at+len(prog.litOnly.units))
			}
		case prog.foldLit != nil && !sticky:
			if at := indexFoldASCII(b, prog.foldLit, pos); at >= 0 {
				caps = append(buf[:0], at, at+len(prog.foldLit.units))
			}
		case nativeBuilt && re.native != nil:
			if caps, err = re.execASCIILent(buf, b, pos, check, stk); err != nil {
				if a != nil {
					re.giveBackASCII(m, a, lent)
				}
				return spans, pos, err
			}
		default:
			if a == nil {
				// As execASCIILent makes its matcher ready.
				m, lent = re.borrow()
				if a = m.bytes; a == nil {
					a = &matcherASCII{}
					m.bytes = a
				}
				if len(a.caps) != len(m.caps) {
					a.caps = fitInts(a.caps, len(m.caps))
				}
				if len(a.counters) != len(m.counters) {
					a.counters = fitInts(a.counters, len(m.counters))
				}
				if len(a.emptyMarks) != len(m.emptyMarks) {
					a.emptyMarks = fitInts(a.emptyMarks, len(m.emptyMarks))
				}
				a.input = inputASCII{units: b, unicode: re.flags&FlagUnicode != 0}
				a.ready(prog, check)
			}
			a.steps, a.checkAt = 0, checkInterval
			if caps, err = a.search(re, buf, pos, stk); err != nil {
				if a != nil {
					re.giveBackASCII(m, a, lent)
				}
				return spans, pos, err
			}
		}
		if caps == nil && tail.ok && pos == 0 {
			// Nothing at the start: the run's match past it, if any.
			runAt = tail.runStart(b)
			caps = tail.match(buf, b, 1, runAt, re.groupCount)
		}
		if caps == nil {
			break
		}
		if pos = caps[1]; caps[0] == caps[1] {
			pos++
		}
		// Each search appends to buf. A hit that fit is already in
		// place. Only a search that outgrew buf needs a copy.
		if len(caps) <= cap(buf) {
			spans = spans[:at+len(caps)]
		} else if at == 0 {
			spans = caps
		} else {
			spans = append(spans[:at], caps...)
		}
		at = len(spans) - drop
		if at == flush {
			spans = flushMatches[struct{}](spans, first, len(spans)-len(caps), batch)
			at = len(spans) - drop
		}
	}
	if a != nil {
		re.giveBackASCII(m, a, lent)
	}
	return spans, -1, nil
}

// MissesASCII reports whether a match of the pattern, neither global nor
// sticky, of the ASCII subject s from start is sure to find nothing, which
// a look at the subject says before any matcher is borrowed: a pattern
// anchored at the start, without the m flag, whose matches each begin with
// one of its first units, tried at the start alone, where the unit there
// is not one of them, or there is none; any other whose required literal
// is not in the subject where a match from start could reach it, or whose
// one first unit, or either of two, is not in it from start -- what the
// search would find first, before it tried any position. A match that
// finds nothing then costs no borrowed matcher, no reset of its captures
// and no attempt that fails at its first instruction: /^ba/ of a subject
// of other units had been a third of exec's work. Patterns of one literal
// or of one class, searched for where they are without a matcher, are
// left to their match. It is generic for the reason MatchAllASCIIInto is.
func MissesASCII[_ any](re *Regexp, s string, start int) bool {
	p := re.prog
	if p.classOnly || p.litOnly != nil || start > len(s) {
		return false
	}
	if !p.anchored {
		if l := p.lit; l != nil && l.isASCII {
			if from := start + l.minOff; from > len(s)-len(l.ascii) || !strings.Contains(s[from:], l.ascii) {
				return true
			}
		}
		if f := p.first; f != nil && (f.sole || f.pair) {
			t := s[start:]
			return strings.IndexByte(t, f.single) < 0 && (!f.pair || strings.IndexByte(t, f.second) < 0)
		}
		return false
	}
	if p.first == nil {
		return false
	}
	if start != 0 || len(s) == 0 {
		return true
	}
	u := s[0]
	return u < 128 && p.first.ascii[u>>6]&(1<<(u&63)) == 0
}

// trimTail is, for a pattern of two alternatives, one beginning with ^ and
// the other a greedy run of at least min units of class cls and then $ --
// /^\s+|\s+$/, a trim's, either way round -- neither under the m flag nor
// sticky, what its matches past the start are: the anchored alternative
// matches only at the start, and the run only where it reaches the end,
// from where the subject's last unit outside the class is passed (or any
// position after), at least min units before the end. A global search
// had tried every position, a failed attempt at each.
type trimTail[_ any] struct {
	ok       bool
	cls, min int
	classes  [][2]uint64
}

// trimTailOf is prog's trimTail, not ok where prog is no such pattern.
func trimTailOf[_ any](prog *program, sticky bool) trimTail[struct{}] {
	code := prog.code
	n := len(code)
	if sticky || n < 9 || code[0].op != opSave || code[0].arg != 0 || code[1].op != opSplit || code[1].arg != 2 ||
		code[n-1].op != opMatch || code[n-2].op != opSave || code[n-2].arg != 1 {
		return trimTail[struct{}]{}
	}
	b := code[1].arg2
	if b < 4 || b >= n-2 || code[b-1].op != opJmp || code[b-1].arg != n-2 {
		return trimTail[struct{}]{}
	}
	first, second := code[2:b-1], code[b:n-2]
	run, anchored := first, second
	if !trimRun[struct{}](run) {
		run, anchored = second, first
	}
	if !trimRun[struct{}](run) || len(anchored) == 0 || anchored[0].op != opAssertStart || anchored[0].arg != 0 {
		return trimTail[struct{}]{}
	}
	for _, in := range code {
		if in.rev {
			return trimTail[struct{}]{}
		}
	}
	return trimTail[struct{}]{ok: true, cls: run[1].arg, min: run[0].arg, classes: prog.asciiClasses}
}

// trimRun reports whether r is a trimTail's run: a greedy run of a class,
// then $ without the m flag.
func trimRun[_ any](r []instr) bool {
	return len(r) == 3 && r[0].op == opGreedy && r[1].op == opClass && r[2].op == opAssertEnd && r[2].arg == 0
}

// runStart is where the run of the class that ends the subject b begins.
func (t trimTail[_]) runStart(b []byte) int {
	c := &t.classes[t.cls]
	i := len(b)
	for i > 0 {
		if u := b[i-1]; u >= 128 || c[u>>6]&(1<<(u&63)) == 0 {
			break
		}
		i--
	}
	return i
}

// match is the run's match of b from pos on, where the run at its end
// begins at runAt, into dst, of the pattern's groups unset, or nil.
func (t trimTail[_]) match(dst []int, b []byte, pos, runAt, groups int) []int {
	start := max(pos, runAt)
	if start > len(b) || len(b)-start < t.min {
		return nil
	}
	dst = append(dst[:0], start, len(b))
	for range groups {
		dst = append(dst, -1, -1)
	}
	return dst
}

// MatchAllInto is MatchAllASCIIInto over UTF-16 code units. The pattern
// determines where a match can start. The caller's fullUnicode, from
// the flags property, determines how far to advance past an empty match.
func MatchAllInto[_ any](re *Regexp, spans []int, units []uint16, fullUnicode bool, check, tick func() error, whole bool) ([]int, int, error) {
	return MatchAllIntoBatches[struct{}](re, spans, units, fullUnicode, check, tick, whole, nil)
}

// MatchAllIntoBatches is MatchAllInto with an optional consumer of
// completed hits, with groups unless whole is set. The last hit stays
// in the returned slice with its groups, even after a miss or interrupt.
// The consumer must finish reading the hits before returning.
func MatchAllIntoBatches[_ any](re *Regexp, spans []int, units []uint16, fullUnicode bool, check, tick func() error, whole bool, batch func([]int)) ([]int, int, error) {
	sticky := re.flags&FlagSticky != 0
	unicode := re.flags&(FlagUnicode|FlagUnicodeSets) != 0
	var m *matcher
	if !re.NeverFails(false) && !(nativeBuilt && re.native != nil) {
		var lent bool
		m, lent = re.borrow()
		defer re.giveBack(m, lent)
		m.input = input{units: units, unicode: re.flags&FlagUnicode != 0}
		m.ready(re.prog, check)
	}
	first := len(spans)
	flush := 0
	if batch != nil {
		flush = batchEnd(first, re.groupCount, whole)
	}
	// As on ASCII, only another successful match overwrites the groups.
	at, drop := first, 0
	if whole {
		drop = 2 * re.groupCount
	}
	for pos := 0; pos <= len(units); {
		if len(spans) > first {
			if err := tick(); err != nil {
				return spans, pos, err
			}
		}
		start := pos
		if unicode && start > 0 && start < len(units) && units[start]&0xfc00 == 0xdc00 && units[start-1]&0xfc00 == 0xd800 {
			start--
		}
		var caps []int
		var err error
		if m == nil {
			// Keep the literal, single class and native searches.
			caps, err = re.MatchCheckedInto(spans[at:at], units, start, check)
		} else {
			// Each match has its own step budget. Read its captures
			// before the next search resets them.
			m.steps, m.checkAt = 0, checkInterval
			caps, err = m.search(re, m.caps[:0], start, sticky)
		}
		if err != nil {
			return spans, pos, err
		}
		if caps == nil {
			break
		}
		if pos = caps[1]; pos == caps[0] {
			if fullUnicode && pos+1 < len(units) && units[pos]&0xfc00 == 0xd800 && units[pos+1]&0xfc00 == 0xdc00 {
				pos++
			}
			pos++
		}
		spans = append(spans[:at], caps...)
		at = len(spans) - drop
		if at == flush {
			spans = flushMatches[struct{}](spans, first, len(spans)-len(caps), batch)
			at = len(spans) - drop
		}
	}
	return spans, -1, nil
}

// batchSlots bounds the working set of a replace that consumes hits
// as they arrive. Keep complete records, even for one very wide match.
const batchSlots = 16384

func batchEnd(first, groups int, whole bool) int {
	width := 2
	if !whole {
		width += 2 * groups
	}
	return first + (max(1, batchSlots/width)+1)*width
}

// flushMatches leaves one complete hit for the legacy statics and for
// the tick before the next search. A zero flush position is unreachable
// after a hit, so callers without a consumer never enter this path.
func flushMatches[_ any](spans []int, first, last int, batch func([]int)) []int {
	batch(spans[first:last])
	return append(spans[:first], spans[last:]...)
}
