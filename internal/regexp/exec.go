package regexp

import (
	"errors"
	"unicode/utf16"
	"unicode/utf8"
)

// The backtracking matcher.
//
// Backtracking is explicit rather than recursive: choice points go on a stack
// that the loop pops on failure. That keeps a deeply nested pattern from
// overflowing the goroutine stack, and it makes the step budget easy to apply.
//
// The budget matters. A backtracking engine has an exponential worst case, and
// a pattern like /(a+)+b/ against a long run of "a" will hit it. An engine
// embedded in a host cannot be allowed to hang, so the matcher gives up after a
// bounded number of steps and reports ErrComplexity, which the caller turns
// into a thrown error.
//
// A caller that can be interrupted -- a JavaScript runtime, which has a
// deadline of its own -- passes a check instead, which the matcher asks every
// few thousand steps, and has no budget: a match takes as long as it takes,
// as it does in V8, until the check says to stop.

// ErrComplexity reports that a match exceeded its step budget.
var ErrComplexity = errors.New("regular expression is too complex")

// maxSteps bounds the work one match attempt may do.
//
// The figure is large enough that no reasonable pattern reaches it -- matching
// a megabyte of text with a linear pattern costs a few million steps -- and
// small enough that a pathological one fails within a second: /(a+)+b/
// against a hundred a's in 0.6 s. A step is an instruction, or a character
// a run or a backreference reads, so that one instruction cannot do many
// steps' work for the price of one.
const maxSteps = 100_000_000

// checkInterval is how many steps a matcher with a check takes between asking
// it.
const checkInterval = 4096

// input is the subject string, viewed either as UTF-16 code units or as code
// points depending on the unicode flag.
type input struct {
	units   []uint16
	unicode bool
}

// length returns the number of positions in the input. Positions are always
// code-unit indices, because lastIndex and the reported capture bounds are.
func (in *input) length() int { return len(in.units) }

// at returns the code point starting at position i and its width in code
// units.
//
// Under the unicode flag a surrogate pair is one character two units wide, so
// that a quantifier applies to the whole of it. Otherwise each unit stands
// alone, which is what makes /./ match half of an emoji.
func (in *input) at(i int) (rune, int) {
	if i < 0 || i >= len(in.units) {
		return -1, 0
	}
	c := rune(in.units[i])
	if in.unicode && utf16.IsSurrogate(c) && i+1 < len(in.units) {
		if combined := utf16.DecodeRune(c, rune(in.units[i+1])); combined != utf8.RuneError {
			return combined, 2
		}
	}
	return c, 1
}

// before returns the code point ending at position i, which lookbehind and the
// word-boundary assertion need.
func (in *input) before(i int) (rune, int) {
	if i <= 0 {
		return -1, 0
	}
	c := rune(in.units[i-1])
	if in.unicode && utf16.IsSurrogate(c) && i >= 2 {
		if combined := utf16.DecodeRune(rune(in.units[i-2]), c); combined != utf8.RuneError {
			return combined, 2
		}
	}
	return c, 1
}

// frame is a saved choice point.
// greedyFrame marks, in counterIdx, the choice point of an opGreedy run:
// pos is where the run now ends and counterVal the least it may end at.
const greedyFrame = -2

// greedyRuneFrame marks the choice point of an opGreedyRune run, which is
// greedyFrame's but for giving back a character rather than a unit.
const greedyRuneFrame = -3

// lazyFrame marks the choice point of an opLazy run: pos is where the run
// now ends, and counterVal the pc of the opLazy whose item takes one more.
const lazyFrame = -4

// frame is a choice point: where to resume, and what to put back first.
//
// Its fields are 32 bits, which every position, count and index fits in --
// the longest string is shorter than that, and a quantifier's bounds are
// kept in a rune -- so that a choice point, which a match pushes one of at
// every turn, is half the size.
type frame struct {
	pc  int32
	pos int32
	// capsLen records how many capture writes had happened, so that undoing a
	// choice point restores the captures as well as the position.
	capsLen int32
	// counter state for the innermost counted quantifier, if any.
	counterIdx int32
	counterVal int32
	// emptyIdx and emptyVal restore an empty-check mark.
	emptyIdx int32
	emptyVal int32
}

// capWrite is one recorded capture assignment, kept so that backtracking can
// roll it back.
type capWrite struct {
	slot int
	prev int
}

// matcher holds the state of one match attempt.
type matcher struct {
	prog  *program
	in    *input
	input input
	caps  []int
	trail []capWrite
	stack []frame

	counters []int
	// emptyMarks holds the position at which each guarded repetition last
	// began an iteration.
	emptyMarks []int

	// steps is the work done, a step for each instruction and one for each
	// character a run or a backreference reads at once.
	steps int
	// check, when there is one, is asked every checkInterval steps whether to
	// stop, and the step budget does not apply. checkAt is the step count it
	// is next asked at: steps grows by more than one at a time, so a count
	// it divides may be stepped over.
	check   func() error
	checkAt int
	// look marks a lookaround's matcher, and around is what those of the
	// lookarounds it stands in take.
	look   bool
	around int64
	// busy marks the matcher a pattern lends out, so that a pattern used again
	// while a match is running does not have its state overwritten.
	busy bool
	// skipNext is where the search found each of a pair of first units
	// last (skipUnits), -1 at its start.
	skipNext [2]int
	// bytes is the matcher over an ASCII subject's bytes, lent with this one
	// when the subject is one (see execASCIILent), with storage of its own;
	// made when first needed. The matchers generated from this one have the
	// field, and leave it unused.
	bytes *matcherASCII
	// native is what the pattern's native code runs with, over an ASCII
	// subject's bytes (see native_jit.go): made when first needed, by the
	// matcher over bytes alone; the others leave it unused.
	native *nativeRun
}

//go:generate go run ./internal/asciigen/cmd

// exec runs the program from a starting position, returning the capture slots
// or nil if there is no match.
//
// The matcher is borrowed from the pattern rather than made afresh: matching
// the same pattern over and over is what a program does with one, and its
// backtracking stack and capture trail are what it spends its allocations on.
// A pattern used again while a match is running -- a replacement callback that
// uses the same one -- gets a matcher of its own, as does every match of a
// pattern marked concurrent.
// newMatcher makes a matcher for the pattern.
func (re *Regexp) newMatcher() *matcher {
	return &matcher{
		caps:       make([]int, 2*(re.groupCount+1)),
		counters:   make([]int, re.prog.counters),
		emptyMarks: make([]int, re.prog.emptyChecks),
	}
}

// takeMatcher is a pooled matcher fitted to the pattern: its captures,
// counters and marks the lengths the pattern's program uses.
func (re *Regexp) takeMatcher() *matcher {
	m, _ := matcherPool.Get().(*matcher)
	if m == nil {
		return re.newMatcher()
	}
	m.caps = fitInts(m.caps, 2*(re.groupCount+1))
	m.counters = fitInts(m.counters, re.prog.counters)
	m.emptyMarks = fitInts(m.emptyMarks, re.prog.emptyChecks)
	return m
}

// fitInts is s at length n, reusing its array where it has room.
func fitInts(s []int, n int) []int {
	if cap(s) < n {
		return make([]int, n)
	}
	return s[:n]
}

// maxLentFrames is the most choice points and capture writes a lent matcher
// keeps room for: some kilobytes, for each pattern a runtime keeps compiled.
const maxLentFrames = 256

func (re *Regexp) exec(dst []int, units []uint16, start int, check func() error, sticky bool) ([]int, error) {
	// A pattern that is nothing but characters matches where they are,
	// which is found without a matcher.
	if lit := re.prog.litOnly; lit != nil && !sticky {
		if at := indexUnits(units, lit, start); at >= 0 {
			return append(dst[:0], at, at+len(lit.units)), nil
		}
		return nil, nil
	}
	if lit := re.prog.foldLit; lit != nil && !sticky {
		if at := indexFoldUnits(units, lit, start); at >= 0 {
			return append(dst[:0], at, at+len(lit.units)), nil
		}
		return nil, nil
	}
	if nativeBuilt && re.native != nil {
		// A pattern with native code for UTF-16 has it search, with no
		// more of the matcher than the code uses.
		if caps, done, err := re.execNative(dst, units, start, check, sticky); done {
			return caps, err
		}
	}
	m, lent := re.borrow()
	// The input is the matcher's own, rather than made for each match.
	m.input = input{units: units, unicode: re.flags&FlagUnicode != 0}
	m.ready(re.prog, check)
	if nativeBuilt && re.native != nil {
		re.nativeTick(true)
	}
	// The budget is what this attempt may spend, so it starts again here: a
	// matcher is lent out over and over, and a pattern that had spent its
	// budget once would have been refused for the rest of the program.
	m.steps, m.checkAt = 0, checkInterval
	defer re.giveBack(m, lent)
	return m.search(re, dst, start, sticky)
}

// borrow is the matcher a match of the pattern is made with, marked busy, and
// whether it is the one the core lends.
//
// A Regexp with no matcher of its own borrows the one its core lends.
func (re *Regexp) borrow() (m *matcher, lent bool) {
	m, lent = re.scratch, false
	if m == nil {
		m, lent = re.lent, true
	}
	if m == nil || m.busy || re.concurrent {
		if re.concurrent {
			// Goroutines matching at once each take a pooled matcher.
			m, lent = re.takeMatcher(), false
		} else {
			m = re.newMatcher()
			switch {
			case re.lent == nil:
				re.lent, lent = m, true
			case re.scratch == nil:
				re.scratch, lent = m, false
			default:
				lent = false
			}
		}
	}
	m.busy = true
	return m, lent
}

// ready gives m the program to run and the check to ask, and its input,
// storing only what changes: a matcher is lent to match after match of
// one pattern, mostly without a check, and each store of a pointer is a
// write barrier's while the collector runs, as it mostly is where
// matches are made in a loop.
func (m *matcher) ready(prog *program, check func() error) {
	if m.prog != prog {
		m.prog = prog
	}
	if m.in != &m.input {
		m.in = &m.input
	}
	if m.check != nil || check != nil {
		m.check = check
	}
}

// giveBack is done with a matcher borrow gave.
func (re *Regexp) giveBack(m *matcher, lent bool) {
	m.busy = false
	// The input is not held on to: it would keep the subject string alive
	// for as long as the pattern. A match over bytes gave it none.
	if m.input.units != nil {
		m.input = input{}
	}
	if m.check != nil {
		m.check = nil
	}
	if largeMatcher(m) {
		re.outgrown(m, lent)
	}
	if re.concurrent {
		matcherPool.Put(m)
	}
}

// outgrown is done with a matcher that a match has made large, lent by the
// core or not: what is too large to keep goes now.
//
// A core lends only a small matcher, since it lives as long as the runtime's
// cache of patterns: one that is large yet is the borrower's from now on, and
// goes when the borrower does.
func (re *Regexp) outgrown(m *matcher, lent bool) {
	m.letGo()
	if a := m.bytes; a != nil {
		a.letGo()
	}
	if lent && re.lent == m && largeMatcher(m) {
		re.lent, re.scratch = nil, m
	}
}

// largeMatcher reports whether m, or its matcher over bytes, has room for
// more choice points or capture writes than a lent matcher keeps.
func largeMatcher(m *matcher) bool {
	if cap(m.stack) > maxLentFrames || cap(m.trail) > maxLentFrames {
		return true
	}
	if m.native.large() {
		return true
	}
	a := m.bytes
	return a != nil && (cap(a.stack) > maxLentFrames || cap(a.trail) > maxLentFrames || a.native.large())
}

// search is the leftmost match at or after start, into dst, made with the
// matcher exec has made ready.
//
// It and the rest of the matcher's methods are also compiled over the bytes
// of an ASCII string, in exec_ascii.go, which is generated from this file: a
// code unit handed on is converted to uint16 where it is, which compiles to
// nothing here and is what the copy needs.
func (m *matcher) search(re *Regexp, dst []int, start int, sticky bool) ([]int, error) {
	in := m.in
	first := re.prog.first
	// lit is the required literal and litAt where it was last found: a match
	// can begin only where it is within reach, so the positions before that
	// are passed over, and a subject without it has no match.
	lit, litAt := re.prog.lit, -1
	if re.prog.anchored {
		// A pattern that begins with ^, without the m flag, matches at the
		// start of the subject or nowhere: it is tried there alone, as a
		// sticky one is where it is asked to match.
		if start != 0 {
			return nil, nil
		}
		sticky = true
	}
	if sticky || in.unicode {
		lit = nil
	}
	if nativeBuilt && re.native != nil {
		// A pattern with native code for the subject's kind has it search.
		if caps, done, err := m.searchNative(re, dst, start, sticky, lit); done {
			return caps, err
		}
	}
	m.reset()
	m.skipNext = [2]int{-1, -1}
	for pos := start; pos <= in.length(); {
		if lit != nil {
			if litAt < pos+lit.minOff {
				if litAt = indexUnits(in.units, &lit.literal, pos+lit.minOff); litAt < 0 {
					return nil, nil
				}
			}
			pos = max(pos, litAt-lit.maxOff)
		}
		if first != nil && !in.unicode && !sticky {
			// Where no match can begin, none is tried. Without the unicode
			// flag a character is a code unit, so the units no match can
			// begin with are passed over in a loop of their own.
			if pos = skipUnits(in.units, pos, first, &m.skipNext); pos >= len(in.units) {
				return nil, nil
			}
			if lit != nil && litAt < pos+lit.minOff {
				// Past where the literal could be reached from: it is
				// looked for again.
				continue
			}
		} else if first != nil {
			// Where no match can begin, none is tried: a position is passed
			// over as the search below would pass it, a character at a
			// time, so that under the unicode flag it never lands inside a
			// surrogate pair.
			if pos >= len(in.units) || !first.admits(uint16(in.units[pos])) {
				if pos >= len(in.units) || sticky {
					return nil, nil
				}
				_, w := in.at(pos)
				if w == 0 {
					w = 1
				}
				pos += w
				continue
			}
		}
		ok, err := m.attempt(re, pos)
		if err != nil {
			return nil, err
		}
		if ok {
			return append(dst[:0], m.caps...), nil
		}
		// Undo any groups written before the first choice point. The
		// next attempt writes its own start in slot zero.
		if len(m.trail) != 0 {
			m.undoCaps(0)
		}
		// A sticky pattern is anchored at the start position and does not
		// search forward.
		if sticky {
			return nil, nil
		}
		// Advance by a whole character, so that under the unicode flag the
		// search never starts in the middle of a surrogate pair.
		if !in.unicode {
			pos++
			continue
		}
		_, w := in.at(pos)
		if w == 0 {
			w = 1
		}
		pos += w
	}
	return nil, nil
}

func (m *matcher) reset() {
	// A successful attempt always writes both bounds of the whole match.
	for i := 2; i < len(m.caps); i++ {
		m.caps[i] = -1
	}
	for i := range m.counters {
		m.counters[i] = 0
	}
	for i := range m.emptyMarks {
		m.emptyMarks[i] = -1
	}
	if len(m.trail) != 0 {
		m.trail = m.trail[:0]
	}
	if len(m.stack) != 0 {
		m.stack = m.stack[:0]
	}
}

// run executes a program from pos, reporting whether it matched.
func (m *matcher) run(code []instr, pos int) (bool, error) {
	pc := 0
	// A forward read of a unit that is a character of its own -- any unit
	// without the unicode flag, and any but a surrogate with it -- is done
	// in place by the instructions that read one, rather than by read: the
	// call is most of what the commonest instructions cost.
	units, unicode := m.in.units, m.in.unicode
	for {
		m.steps++
		if m.check != nil {
			if m.steps >= m.checkAt {
				m.checkAt = m.steps + checkInterval
				if err := m.check(); err != nil {
					return false, err
				}
			}
		} else if m.steps > maxSteps {
			return false, ErrComplexity
		}

		in := &code[pc]
		switch in.op {
		case opChar:
			if !in.rev && uint(pos) < uint(len(units)) {
				if u := units[pos]; !unicode || !utf16.IsSurrogate(rune(u)) {
					if rune(u) != in.r {
						goto backtrack
					}
					pos++
					pc++
					break
				}
			}
			r, w := m.read(in.rev, pos)
			if r != in.r {
				goto backtrack
			}
			pos = m.advance(in.rev, pos, w)
			pc++

		case opString:
			// A run of characters is compared as code units, and is the
			// steps its characters one by one would have been.
			lit := m.prog.runs[in.arg]
			if !hasUnits(units, lit, pos) {
				goto backtrack
			}
			pos += len(lit.units)
			m.steps += len(lit.units) - 1
			pc++

		case opCharFold:
			r, w := m.read(in.rev, pos)
			if in.arg >= 0 {
				if !m.prog.folds[in.arg].has(r) {
					goto backtrack
				}
			} else if r < 0 || canonical(r, m.prog.unicodeFold) != in.r {
				goto backtrack
			}
			pos = m.advance(in.rev, pos, w)
			pc++

		case opClass:
			if !in.rev && uint(pos) < uint(len(units)) {
				if u := units[pos]; u < 128 {
					if m.prog.asciiClasses[in.arg][u>>6]&(1<<(u&63)) == 0 {
						goto backtrack
					}
					pos++
					pc++
					break
				}
			}
			r, w := m.read(in.rev, pos)
			if r < 0 {
				goto backtrack
			}
			if r < 128 {
				if m.prog.asciiClasses[in.arg][r>>6]&(1<<(r&63)) == 0 {
					goto backtrack
				}
			} else if !m.prog.classes[in.arg].contains(r, m.prog.unicodeFold) {
				goto backtrack
			}
			pos = m.advance(in.rev, pos, w)
			pc++

		case opAny:
			r, w := m.read(in.rev, pos)
			if r < 0 {
				goto backtrack
			}
			pos = m.advance(in.rev, pos, w)
			pc++

		case opAnyNotNL:
			r, w := m.read(in.rev, pos)
			if r < 0 || isLineTerminator(r) {
				goto backtrack
			}
			pos = m.advance(in.rev, pos, w)
			pc++

		case opSplit:
			// A first branch that cannot begin with the unit here is passed
			// over, as trying it and failing would, with no choice point.
			if q := in.quick; q != 0 {
				if uint(pos) >= uint(len(units)) || !m.prog.firsts[q-1].admits(uint16(units[pos])) {
					pc = in.arg2
					break
				}
			}
			// The second branch becomes a choice point to return to, pushed
			// here as push would push it.
			if n := len(m.stack); n < cap(m.stack) {
				m.stack = m.stack[:n+1]
				m.stack[n] = frame{pc: int32(in.arg2), pos: int32(pos), capsLen: int32(len(m.trail)), counterIdx: -1}
			} else {
				m.growStack(frame{pc: int32(in.arg2), pos: int32(pos), capsLen: int32(len(m.trail)), counterIdx: -1})
			}
			pc = in.arg

		case opJmp:
			pc = in.arg

		case opSave:
			// The whole match begins before any choice and ends only
			// on success. A new attempt overwrites the start, and no
			// backreference can read either slot.
			if in.arg < 2 {
				m.caps[in.arg] = pos
			} else if caps := m.caps; len(m.trail) < cap(m.trail) {
				// setCap, where the trail has room.
				m.trail = append(m.trail, capWrite{slot: in.arg, prev: caps[in.arg]})
				caps[in.arg] = pos
			} else {
				m.setCap(in.arg, pos)
			}
			pc++

		case opMatch:
			return true, nil

		case opAssertStart:
			if pos == 0 {
				pc++
				break
			}
			// Multiline is carried by the instruction rather than read from
			// the pattern's flags, because an inline modifier can turn it on
			// or off for part of the pattern.
			if in.arg != 0 {
				if r, _ := m.in.before(pos); isLineTerminator(r) {
					pc++
					break
				}
			}
			goto backtrack

		case opAssertEnd:
			if pos == m.in.length() {
				pc++
				break
			}
			if in.arg != 0 {
				if r, _ := m.in.at(pos); isLineTerminator(r) {
					pc++
					break
				}
			}
			goto backtrack

		case opWordBoundary, opNotWordBoundary:
			prev, _ := m.in.before(pos)
			next, _ := m.in.at(pos)
			fold := in.arg != 0
			atBoundary := isWordChar(prev, fold) != isWordChar(next, fold)
			if atBoundary == (in.op == opWordBoundary) {
				pc++
				break
			}
			goto backtrack

		case opBackref, opBackrefFold:
			g := in.arg
			if in.arg2 != 0 {
				for _, k := range m.prog.refSets[in.arg2-1] {
					if m.caps[2*k] >= 0 {
						g = k
						break
					}
				}
			}
			if 2*g+1 >= len(m.caps) {
				// No such group: it matched nothing, as one that did not
				// take part would have.
				pc++
				break
			}
			start, end := m.caps[2*g], m.caps[2*g+1]
			if start < 0 || end < start {
				// A group that never participated matches the empty string
				// rather than failing. One whose end comes before its start
				// counts as unset, as one without an end does.
				pc++
				break
			}
			n := end - start
			// Leftwards the reference matches the text ending at the cursor,
			// so the comparison starts n units before it.
			at := pos
			if in.rev {
				at = pos - n
				if at < 0 {
					goto backtrack
				}
			} else if pos+n > m.in.length() {
				goto backtrack
			}
			// The comparison reads n characters, which is n steps of work:
			// charged as one, a backreference let a pattern run for many
			// times its budget.
			m.steps += n
			if !m.compareRange(start, at, n, in.op == opBackrefFold) {
				goto backtrack
			}
			pos = at
			if !in.rev {
				pos = pos + n
			}
			pc++

		case opLook:
			ok, err := m.runLook(in.arg, pos)
			if err != nil {
				return false, err
			}
			if !ok {
				goto backtrack
			}
			pc++

		case opCounterInit:
			// A counted loop inside another loop is entered afresh at each
			// of the outer one's iterations, each with a count of its own.
			// The count the loop had is put back when backtracking undoes
			// the entry: otherwise a choice point left inside an earlier
			// iteration's loop resumes with the later one's count, runs
			// iterations it has run already, and leaves the same choice
			// point again, for ever. A loop entered for the first time
			// has the 0 it had at the start, which needs no putting back.
			if cur := m.counters[in.arg]; cur != 0 {
				m.push(frame{
					pc: -1, counterIdx: int32(in.arg), counterVal: int32(cur),
					pos: int32(pos), capsLen: int32(len(m.trail)), emptyIdx: -1,
				})
				m.counters[in.arg] = 0
			}
			pc++

		case opCounterInc:
			// The counter is incremented and checked against the bounds the
			// instruction carries: min in arg2, max in r.
			min, max := in.arg2, int(in.r)
			cur := m.counters[in.arg]
			if max >= 0 && cur >= max {
				// The maximum is reached, so the loop must exit. The exit is
				// two instructions on: past the split.
				pc = m.exitOfCounterLoop(code, pc)
				break
			}
			m.counters[in.arg] = cur + 1
			m.push(frame{
				pc: -1, counterIdx: int32(in.arg), counterVal: int32(cur),
				pos: int32(pos), capsLen: int32(len(m.trail)), emptyIdx: -1,
			})
			if cur < min {
				// Below the minimum the body is mandatory, so the choice point
				// the following split would create is skipped.
				pc += 2
				break
			}
			pc++

		case opClearCaps:
			// Every iteration starts with the groups inside it unset: one that
			// matched on an earlier pass is not part of the match unless it
			// matches again.
			for g := in.arg; g <= in.arg2; g++ {
				both := m.caps[2*g : 2*g+2 : 2*g+2]
				if both[0] < 0 && both[1] < 0 {
					continue
				}
				if cap(m.trail)-len(m.trail) >= 2 {
					// setCap of both, where the trail has room.
					m.trail = append(m.trail, capWrite{slot: 2 * g, prev: both[0]}, capWrite{slot: 2*g + 1, prev: both[1]})
					both[0], both[1] = -1, -1
				} else {
					m.setCap(2*g, -1)
					m.setCap(2*g+1, -1)
				}
			}
			pc++

		case opGreedy:
			// The run is taken whole, and each unit of it counts as the step
			// it would have been.
			item := code[pc+1]
			units := m.in.units
			end := pos
			// Each kind of unit is scanned for by a loop of its own, which
			// asks nothing it does not need to of each unit.
			switch item.op {
			case opClass:
				ascii := &m.prog.asciiClasses[item.arg]
				for end < len(units) {
					if u := units[end]; u < 128 {
						if ascii[u>>6]&(1<<(u&63)) == 0 {
							break
						}
					} else if !m.prog.classes[item.arg].contains(rune(u), m.prog.unicodeFold) {
						break
					}
					end++
				}
			case opChar:
				for end < len(units) && rune(units[end]) == item.r {
					end++
				}
			case opAny:
				end = len(units)
			default:
				for end < len(units) && m.unitMatches(item, uint16(units[end])) {
					end++
				}
			}
			m.steps += end - pos
			if end-pos < in.arg {
				goto backtrack
			}
			if lo := pos + in.arg; end > lo {
				// One choice point stands for every shorter run, down to
				// the least the loop may take.
				m.push(frame{pc: int32(pc + 2), pos: int32(end), capsLen: int32(len(m.trail)), counterIdx: greedyFrame, counterVal: int32(lo)})
			}
			pos = end
			pc += 2

		case opGreedyRune:
			// The run is of characters, read one by one: under the unicode
			// flag a pair of surrogates is one. Each unit of it counts as a
			// step, as opGreedy's does.
			item := code[pc+1]
			end := pos
			if item.op == opAny {
				end = m.in.length()
			} else {
				for {
					r, w := m.in.at(end)
					if w == 0 || !m.runeMatches(item, r) {
						break
					}
					end += w
				}
			}
			m.steps += end - pos
			lo := pos
			if in.arg > 0 {
				if end == pos {
					goto backtrack
				}
				// The least run is one character: what the first is.
				_, w := m.in.at(pos)
				lo = pos + w
			}
			if end > lo {
				m.push(frame{pc: int32(pc + 2), pos: int32(end), capsLen: int32(len(m.trail)), counterIdx: greedyRuneFrame, counterVal: int32(lo)})
			}
			pos = end
			pc += 2

		case opLazy:
			// What must be taken is, and the rest is tried from there; one
			// more character is taken only once it fails (see lazyFrame).
			if in.arg > 0 {
				w := m.lazyStep(in, &code[pc+1], pos)
				if w == 0 {
					goto backtrack
				}
				pos += w
			}
			m.push(frame{pc: int32(pc + 2), pos: int32(pos), capsLen: int32(len(m.trail)), counterIdx: lazyFrame, counterVal: int32(pc)})
			pc += 2

		case opEmptyCheck:
			if in.arg2 != 1 {
				// Entering an iteration: remember where it started, or, of
				// a required one, no position, which may match nothing.
				m.push(frame{
					pc: -1, emptyIdx: int32(in.arg), emptyVal: int32(m.emptyMarks[in.arg]),
					pos: int32(pos), capsLen: int32(len(m.trail)), counterIdx: -1,
				})
				m.emptyMarks[in.arg] = pos
				if in.arg2 == 2 {
					m.emptyMarks[in.arg] = -1
				}
				pc++
				break
			}
			// Leaving one: if nothing was consumed, the repetition cannot make
			// progress and must stop rather than loop.
			if m.emptyMarks[in.arg] == pos {
				goto backtrack
			}
			pc++

		default:
			goto backtrack
		}
		continue

	backtrack:
		for {
			top := len(m.stack) - 1
			if top < 0 {
				return false, nil
			}
			// The choice point is read where it is: a greedy run's stays
			// there while it has more to give, changed in place rather than
			// popped and pushed again for each unit it gives back.
			f := &m.stack[top]
			if len(m.trail) > int(f.capsLen) {
				m.undoCaps(int(f.capsLen))
			}
			if f.counterIdx == greedyFrame {
				// A greedy run gives back one unit, and stays a choice
				// point while it has more to give.
				p := f.pos - 1
				pc, pos = int(f.pc), int(p)
				if p > f.counterVal {
					f.pos = p
				} else {
					m.stack = m.stack[:top]
				}
				break
			}
			if f.counterIdx == greedyRuneFrame {
				// A character is given back: the one the run ends with,
				// which is a pair where the run read one. A run that began
				// between the halves of a pair has the second for its first
				// character, which reading back would take for the pair: it
				// is given back no further than where the run may end.
				_, w := m.in.before(int(f.pos))
				p := f.pos - int32(w)
				if p > f.counterVal {
					f.pos = p
				} else {
					p = f.counterVal
					m.stack = m.stack[:top]
				}
				pc, pos = int(f.pc), int(p)
				break
			}
			if f.counterIdx == lazyFrame {
				// A lazy run takes one more character, and stays a choice
				// point while it can, where it is; once it cannot, it is
				// popped and backtracking goes on.
				if w := m.lazyStep(&code[f.counterVal], &code[f.counterVal+1], int(f.pos)); w > 0 {
					f.pos += int32(w)
					pc, pos = int(f.pc), int(f.pos)
					break
				}
				m.stack = m.stack[:top]
				continue
			}
			// Any other is popped. What it holds is read after: nothing is
			// pushed before it is.
			m.stack = m.stack[:top]
			if f.counterIdx >= 0 && f.pc == -1 {
				m.counters[f.counterIdx] = int(f.counterVal)
				continue
			}
			if f.emptyIdx >= 0 && f.pc == -1 {
				m.emptyMarks[f.emptyIdx] = int(f.emptyVal)
				continue
			}
			pc, pos = int(f.pc), int(f.pos)
			break
		}
	}
}

// exitOfCounterLoop finds where a counted loop continues once its maximum is
// reached.
//
// The layout emitted by compileRepeat is: opCounterInc, opSplit, body...,
// opJmp. The split's branches are an iteration, in the loop, and the exit
// past its end.
func (m *matcher) exitOfCounterLoop(code []instr, pc int) int {
	split := code[pc+1]
	if split.op != opSplit {
		return pc + 1
	}
	return max(split.arg, split.arg2)
}

func (m *matcher) push(f frame) {
	if len(m.stack) < cap(m.stack) {
		m.stack = append(m.stack, f)
		return
	}
	m.growStack(f)
}

// growStack is push on a full stack. Where that is refused the room to grow,
// the match ends with the error at its next instruction, which takes no choice
// point back: f is left out.
func (m *matcher) growStack(f frame) {
	if !m.refused(grownBytes(len(m.stack), frameBytes)) {
		m.stack = append(m.stack, f)
	}
}

// refused asks for the room of a stack that is to grow to n bytes, if the
// pattern is to ask (AskRoom), and reports whether it was refused, which ends
// the match as its check would: at the next instruction, with the error.
func (m *matcher) refused(n int64) bool {
	if n < asksRoomFrom || m.prog.room == nil {
		return false
	}
	if m.look {
		// Nothing but the match knows of a lookaround's stacks.
		n += m.around + m.stacksBytes()
	}
	err := m.prog.room(n)
	if err == nil {
		return false
	}
	m.check, m.checkAt = func() error { return err }, 0
	return true
}

// letGo lets go of the stacks larger than a pattern keeps from match to match.
func (m *matcher) letGo() {
	if int64(cap(m.stack))*frameBytes > keepsStack {
		m.stack = nil
	}
	if int64(cap(m.trail))*writeBytes > keepsStack {
		m.trail = nil
	}
	m.native.letGo()
}

// stacksBytes is what m's choice points and capture writes take.
func (m *matcher) stacksBytes() int64 {
	return int64(cap(m.stack))*frameBytes + int64(cap(m.trail))*writeBytes
}

// unitMatches reports whether one code unit is what a one-unit matcher --
// the instruction opGreedy repeats -- matches.
func (m *matcher) unitMatches(in instr, u uint16) bool {
	r := rune(u)
	switch in.op {
	case opChar:
		return r == in.r
	case opCharFold:
		if in.arg >= 0 {
			return m.prog.folds[in.arg].has(r)
		}
		return canonical(r, m.prog.unicodeFold) == in.r
	case opClass:
		if r < 128 {
			return m.prog.asciiClasses[in.arg][r>>6]&(1<<(r&63)) != 0
		}
		return m.prog.classes[in.arg].contains(r, m.prog.unicodeFold)
	case opAny:
		return true
	default:
		return !isLineTerminator(r)
	}
}

// lazyStep is how many units an opLazy run's next character, the one at pos,
// takes, which item matches, or 0 where there is none it matches. The step
// it is counts against the budget.
func (m *matcher) lazyStep(lz, item *instr, pos int) int {
	m.steps++
	if lz.arg2 == 0 {
		if pos < len(m.in.units) && m.unitMatches(*item, uint16(m.in.units[pos])) {
			return 1
		}
		return 0
	}
	r, w := m.in.at(pos)
	if w == 0 || !m.runeMatches(*item, r) {
		return 0
	}
	return w
}

// runeMatches reports whether a character is what a one-character matcher --
// the instruction opGreedyRune repeats -- matches.
func (m *matcher) runeMatches(in instr, r rune) bool {
	switch in.op {
	case opChar:
		return r == in.r
	case opCharFold:
		if in.arg >= 0 {
			return m.prog.folds[in.arg].has(r)
		}
		return canonical(r, m.prog.unicodeFold) == in.r
	case opClass:
		if r < 128 {
			return m.prog.asciiClasses[in.arg][r>>6]&(1<<(r&63)) != 0
		}
		return m.prog.classes[in.arg].contains(r, m.prog.unicodeFold)
	case opAny:
		return true
	default:
		return !isLineTerminator(r)
	}
}

// setCap records a capture write so that backtracking can undo it. Where the
// trail is refused the room to grow, the match ends as growStack's does.
func (m *matcher) setCap(slot, pos int) {
	if n := len(m.trail); n < cap(m.trail) || !m.refused(grownBytes(n, writeBytes)) {
		m.trail = append(m.trail, capWrite{slot: slot, prev: m.caps[slot]})
	}
	m.caps[slot] = pos
}

func (m *matcher) undoCaps(n int) {
	for len(m.trail) > n {
		w := m.trail[len(m.trail)-1]
		m.trail = m.trail[:len(m.trail)-1]
		m.caps[w.slot] = w.prev
	}
}

// read returns the code point the cursor is about to consume, which is the one
// after it going rightwards and the one before it going leftwards.
func (m *matcher) read(rev bool, pos int) (rune, int) {
	if rev {
		return m.in.before(pos)
	}
	return m.in.at(pos)
}

// advance moves the cursor over a code point in the direction being matched.
func (m *matcher) advance(rev bool, pos, w int) int {
	if rev {
		return pos - w
	}
	return pos + w
}

// compareRange tests whether n code units at two positions are equal.
func (m *matcher) compareRange(a, b, n int, fold bool) bool {
	for i := 0; i < n; i++ {
		x, y := rune(m.in.units[a+i]), rune(m.in.units[b+i])
		if x == y {
			continue
		}
		if !fold || canonical(x, m.prog.unicodeFold) != canonical(y, m.prog.unicodeFold) {
			return false
		}
	}
	return true
}

// runLook evaluates a lookaround at a position.
func (m *matcher) runLook(idx, pos int) (bool, error) {
	look := m.prog.looks[idx]

	// A lookaround runs in its own matcher state, but shares the capture array
	// so that a group inside a positive lookahead is visible afterwards -- and
	// the undo log with it, so that backtracking past the lookaround takes
	// those captures back again.
	base := len(m.trail)
	sub := &matcher{
		prog:       m.prog,
		in:         m.in,
		caps:       m.caps,
		trail:      m.trail,
		counters:   make([]int, m.prog.counters),
		emptyMarks: make([]int, m.prog.emptyChecks),
		steps:      m.steps,
		checkAt:    m.checkAt,
		check:      m.check,
		look:       true,
	}
	if m.look {
		sub.around = m.around + m.stacksBytes()
	}
	for i := range sub.emptyMarks {
		sub.emptyMarks[i] = -1
	}

	// A lookbehind's body was compiled to match leftwards, so it runs from the
	// lookbehind's position like any other sub-program and walks back from
	// there.
	ok, err := sub.run(look.code, pos)
	m.steps, m.checkAt = sub.steps, sub.checkAt
	if err != nil {
		m.trail = sub.trail
		return false, err
	}

	// A lookaround that did not match leaves no captures behind, and neither
	// does a negative one that did: in both cases nothing of it is part of the
	// match.
	if !ok || look.negate {
		sub.undoCaps(base)
	}
	m.trail = sub.trail
	if look.negate {
		return !ok, nil
	}
	return ok, nil
}
