package regexp

// Compiling a pattern into a program for the backtracking matcher.
//
// The instruction set is the classic Thompson one plus what backtracking needs:
// opSplit creates a choice point, opSave records a capture boundary, and the
// counted quantifiers use an explicit counter rather than being unrolled, so
// that a{1,10000} costs ten instructions rather than ten thousand.

import (
	"slices"
	"unicode/utf16"
)

type opcode uint8

const (
	// opChar matches one specific code point.
	opChar opcode = iota
	// opCharFold matches a code point up to case folding: one of folds[arg],
	// or where arg is -1 one that canonicalizes to r.
	opCharFold
	// opClass matches against the set at index arg.
	opClass
	// opAny matches any code point; opAnyNotNL excludes line terminators.
	opAny
	opAnyNotNL
	// opSplit tries arg first and arg2 on failure.
	opSplit
	opJmp
	// opSave stores the current position in capture slot arg.
	opSave
	opMatch
	// opBackref matches the text captured by group arg, or with a non-zero
	// arg2 by whichever group of refSets[arg2-1] took part.
	opBackref
	opBackrefFold
	// The zero-width assertions.
	opAssertStart
	opAssertEnd
	opWordBoundary
	opNotWordBoundary
	// opLook runs the sub-program at arg as a lookaround.
	opLook
	// opCounterInit, opCounterInc and opCounterCheck implement a counted
	// quantifier without unrolling it.
	opCounterInit
	opCounterInc
	// opClearCaps unsets the capture slots of the groups inside a repeated
	// atom, which every iteration starts by doing: a group that matched on an
	// earlier pass is not part of the match unless it matches again.
	opClearCaps
	// opEmptyCheck fails a repetition whose body matched nothing, which is what
	// stops (a*)* from looping forever. Its arg2 is 0 where an iteration
	// begins, 1 where it ends, and 2 where one begins that the quantifier
	// requires, which may match nothing.
	opEmptyCheck
	// opGreedy is a greedy * or + of the one-unit matcher that follows it --
	// a character, a class, a dot -- outside unicode mode and matching
	// rightwards: it takes the longest run it can, at least arg units, and
	// gives them back one at a time as the rest fails, from one choice point
	// rather than one per unit.
	opGreedy
	// opGreedyRune is opGreedy under the unicode flag, of a character, a
	// class or a dot, which may each match a pair of surrogates: its run is
	// of characters, at least arg of them, and it gives them back a
	// character at a time.
	opGreedyRune
	// opLazy is a lazy *? or +? of the one-character matcher that follows
	// it, rightwards: it takes the arg characters it must, at most one, and
	// then one more each time the rest fails, from one choice point rather
	// than one per character. A character is a code unit, or with a
	// non-zero arg2 a code point, as the unicode flag reads one.
	opLazy
	// opString matches the run of characters runs[arg], rightwards: what a
	// sequence of opChar would, as one comparison of code units.
	opString
)

// instr is one instruction of the program.
type instr struct {
	op opcode
	// arg and arg2 carry jump targets, capture slots, class indices or counter
	// bounds, depending on the opcode.
	arg, arg2 int
	r         rune
	// rev marks an instruction that consumes leftwards, inside a lookbehind.
	rev bool
	// quick, for an alternation's opSplit, is 1 more than the index in
	// firsts of the units its first branch can begin with, or 0: where the
	// unit at the position is not one of them, the branch cannot match there
	// and is passed over without a choice point.
	quick uint16
}

// program is a compiled pattern.
type program struct {
	code []instr
	// first is the units a match can begin with, or nil when any can; see
	// firstUnits.
	first *firstUnits
	// anchored is set when a match can begin only at the start of the
	// subject; see anchoredStart.
	anchored bool
	// lit is a literal every match contains near its start, or nil; see
	// requiredLit. Only a pattern without the unicode flag has one.
	lit *requiredLit
	// litOnly is the pattern's code units where it is nothing but them --
	// no group, no class, no case folding, no unicode flag -- so that a match
	// is where they are found, which a search answers without the matcher.
	litOnly *literal
	// foldLit is, for a pattern of the i flag and not the unicode flag
	// that is nothing but ASCII characters, each matching only itself and
	// its other case in ASCII, those characters in lower case: a match is
	// where they are found, their case aside, which a search answers
	// without the matcher (indexFoldASCII, indexFoldUnits).
	foldLit *literal
	// classOnly is set where the pattern is one character class and
	// nothing else, classes[0], so that a match is the first unit the
	// class takes in, which a search answers without the matcher (see
	// classonly.go).
	classOnly bool
	classes   []*charSet
	// folds holds the characters each opCharFold matches.
	folds []foldSet
	// runs holds the code units each opString matches.
	runs []*literal
	// firsts holds the units each quick opSplit's first branch can begin
	// with.
	firsts []firstUnits
	// asciiClasses is, for each class, which ASCII characters it matches --
	// folding and negation applied -- which are most of what a class is asked
	// about, answered with a bit rather than a search.
	asciiClasses [][2]uint64
	// looks holds the sub-programs of lookarounds, referenced by index.
	looks []lookProgram
	// refSets holds the groups each reference to a shared name may mean.
	refSets [][]int
	// counters is the number of counted quantifiers, which sizes the matcher's
	// counter array.
	counters int
	// emptyChecks is the number of repetitions that need an empty-body guard.
	emptyChecks int
	// room is asked before what a match works with grows; see AskRoom.
	room func(bytes int64) error
	// unicodeFold says which case-insensitive comparison the program uses. It
	// is a property of the whole program: a modifier group may turn the i flag
	// on and off, but nothing can change the u flag partway through.
	unicodeFold bool
}

// lookProgram is a lookaround's body plus how it is applied.
type lookProgram struct {
	code   []instr
	behind bool
	negate bool
}

// compiler builds a program from a syntax tree.
type compiler struct {
	prog  *program
	flags Flags
	// reverse compiles for right-to-left matching, which is how a lookbehind
	// is evaluated: its body matches ending at the lookbehind's position and
	// works leftwards, so its terms run last-first and each consumes the
	// character before the cursor rather than the one at it.
	reverse bool
	// noGreedy keeps opGreedy to items that match ASCII alone: opGreedy
	// takes a code unit to be a character, and the program is for the
	// matcher over UTF-8, where only a byte of ASCII is one.
	noGreedy bool
	// runLen is how many items runAt's last run took.
	runLen int
	// opts is which of its forms the compile leaves out.
	opts compileOpts
}

// compileOpts leaves forms of the program out, which a test turns off to
// compare the program without them; the zero value, every compile's but a
// test's, has them all.
type compileOpts struct {
	// noAnchor leaves out anchoredStart's anchor; noRuns runAt's runs;
	// noQuick quickFirst's splits; noGreedy opGreedy; noUnroll a repeat's
	// iterations written out.
	noAnchor, noRuns, noQuick, noGreedy, noUnroll bool
	// nodeQuirks parses the pattern as CompileNodeQuirks does.
	nodeQuirks bool
}

func compileNode(n node, flags Flags) *program {
	return compileNodeFor(n, flags, false, compileOpts{})
}

// compileNodeFor is compileNode for the matcher over UTF-8 where utf8 is
// set, the forms opts leaves out left out.
func compileNodeFor(n node, flags Flags, utf8 bool, opts compileOpts) *program {
	c := &compiler{prog: &program{
		unicodeFold: flags&(FlagUnicode|FlagUnicodeSets) != 0,
	}, flags: flags, noGreedy: utf8, opts: opts}
	// Slot 0 and 1 hold the whole match's bounds, so group k uses slots 2k and
	// 2k+1.
	c.emit(instr{op: opSave, arg: 0})
	c.compile(n)
	c.emit(instr{op: opSave, arg: 1})
	c.emit(instr{op: opMatch})
	c.prog.first = firstOf(n, flags&FlagIgnoreCase != 0, c.prog.unicodeFold)
	c.prog.anchored = !opts.noAnchor && anchoredStart(n)
	if flags&(FlagUnicode|FlagUnicodeSets) == 0 {
		c.prog.lit = requiredOf(n, flags&FlagIgnoreCase != 0)
		if !utf8 && flags&FlagIgnoreCase == 0 {
			if units := literalOnly(n); units != nil {
				c.prog.litOnly = newLiteral(units)
			}
		}
		if !utf8 && flags&FlagIgnoreCase != 0 {
			if units := literalOnly(n); units != nil {
				c.prog.foldLit = foldLiteralOf(units)
			}
		}
	}
	c.prog.asciiClasses = make([][2]uint64, len(c.prog.classes))
	for i, s := range c.prog.classes {
		c.prog.asciiClasses[i] = s.asciiMembers(c.prog.unicodeFold)
	}
	c.prog.classOnly = !utf8 && classOnlyOf(n, c.prog.code)
	return c.prog
}

func (c *compiler) emit(in instr) int {
	c.prog.code = append(c.prog.code, in)
	return len(c.prog.code) - 1
}

func (c *compiler) here() int { return len(c.prog.code) }

func (c *compiler) addClass(s *charSet) int {
	c.prog.classes = append(c.prog.classes, s)
	return len(c.prog.classes) - 1
}

func (c *compiler) compile(n node) {
	switch t := n.(type) {
	case nodeEmpty:
		// Nothing to emit.

	case nodeChar:
		if c.flags&FlagIgnoreCase != 0 {
			// The characters it matches are listed where they are few, as
			// they are for every character there is.
			arg := -1
			if set, ok := foldSetOf(t.r, c.prog.unicodeFold); ok {
				arg = len(c.prog.folds)
				c.prog.folds = append(c.prog.folds, set)
			}
			c.emit(instr{
				op:  opCharFold,
				r:   canonical(t.r, c.prog.unicodeFold),
				arg: arg,
				rev: c.reverse,
			})
			return
		}
		c.emit(instr{op: opChar, r: t.r, rev: c.reverse})

	case nodeAny:
		if t.dotAll {
			c.emit(instr{op: opAny, rev: c.reverse})
			return
		}
		c.emit(instr{op: opAnyNotNL, rev: c.reverse})

	case nodeClass:
		set := t.set
		if set.wordComplement && c.foldsWordChars() {
			// \W is what the word characters leave out, and under the i and u
			// flags together they take in the two characters that fold into
			// ASCII: \W does not match those, though \w does.
			set = classNotFoldWord
		}
		if c.flags&FlagIgnoreCase != 0 && !set.foldCase && !set.exact {
			set = set.folded()
		}
		c.emit(instr{op: opClass, arg: c.addClass(set), rev: c.reverse})

	case nodeSeq:
		// Matching leftwards means the last term is the one nearest the
		// cursor, so it goes first.
		if c.reverse {
			for i := len(t.items) - 1; i >= 0; i-- {
				c.compile(t.items[i])
			}
			return
		}
		for i := 0; i < len(t.items); {
			if units := c.runAt(t.items[i:]); units != nil {
				c.emit(instr{op: opString, arg: len(c.prog.runs)})
				c.prog.runs = append(c.prog.runs, newLiteral(units))
				i += c.runLen
				continue
			}
			c.compile(t.items[i])
			i++
		}

	case nodeAlt:
		c.compileAlt(t)

	case nodeGroup:
		if t.index == 0 {
			c.compile(t.item)
			return
		}
		// Leftwards the end is reached first, so the slots are filled in the
		// other order and the group still reads start-then-end.
		first, second := 2*t.index, 2*t.index+1
		if c.reverse {
			first, second = second, first
		}
		c.emit(instr{op: opSave, arg: first})
		c.compile(t.item)
		c.emit(instr{op: opSave, arg: second})

	case nodeRepeat:
		c.compileRepeat(t)

	case nodeModifier:
		// The flags apply only inside, so they are swapped in for the subtree
		// and restored afterwards.
		saved := c.flags
		c.flags = t.flags
		c.compile(t.item)
		c.flags = saved

	case nodeAssert:
		switch t.kind {
		case assertStart:
			c.emit(instr{op: opAssertStart, arg: boolArg(t.multiline)})
		case assertEnd:
			c.emit(instr{op: opAssertEnd, arg: boolArg(t.multiline)})
		case assertWordBoundary:
			c.emit(instr{op: opWordBoundary, arg: boolArg(c.foldsWordChars())})
		default:
			c.emit(instr{op: opNotWordBoundary, arg: boolArg(c.foldsWordChars())})
		}

	case nodeLook:
		c.compileLook(t)

	case *nodeBackref:
		op := opBackref
		if c.flags&FlagIgnoreCase != 0 {
			op = opBackrefFold
		}
		in := instr{op: op, arg: t.index, rev: c.reverse}
		if len(t.indices) > 1 {
			c.prog.refSets = append(c.prog.refSets, t.indices)
			in.arg2 = len(c.prog.refSets)
		}
		c.emit(in)
	}
}

// runAt is the code units of the run of characters items begins with, where
// two or more can be matched as one opString, or nil; runLen is then how
// many items it takes. A run is matched rightwards, without folding, and
// not by the matcher over UTF-8, whose units are bytes. Under the unicode
// flag a character past the Basic Multilingual Plane is its pair of units,
// which a comparison of units matches as the character, but a surrogate of
// the pattern's own ends the run: it is a character only where the subject
// does not pair it.
func (c *compiler) runAt(items []node) []uint16 {
	if c.reverse || c.noGreedy || c.flags&FlagIgnoreCase != 0 || c.opts.noRuns {
		return nil
	}
	unicode := c.flags&(FlagUnicode|FlagUnicodeSets) != 0
	var units []uint16
	n := 0
	for _, item := range items {
		ch, ok := item.(nodeChar)
		if !ok || unicode && isSurrogateRune(ch.r) {
			break
		}
		if ch.r >= 0x10000 {
			hi, lo := utf16.EncodeRune(ch.r)
			units = append(units, uint16(hi), uint16(lo))
		} else {
			units = append(units, uint16(ch.r))
		}
		n++
	}
	if n < 2 {
		return nil
	}
	c.runLen = n
	return units
}

// quickFirst is an opSplit's quick for its first branch n: what n can begin
// with, kept in firsts, where every way through it begins by consuming a
// unit, rightwards, and fewer than 2**16 are kept; or 0.
func (c *compiler) quickFirst(n node) uint16 {
	if c.opts.noQuick || c.reverse || len(c.prog.firsts) >= 1<<16-1 {
		return 0
	}
	f := firstOf(n, c.flags&FlagIgnoreCase != 0, c.prog.unicodeFold)
	if f == nil {
		return 0
	}
	c.prog.firsts = append(c.prog.firsts, *f)
	return uint16(len(c.prog.firsts))
}

// quickRepeat gives the opSplit at pc of a greedy repetition t, whose
// first branch is another iteration, the quick of t's body: where the body
// cannot begin with the unit at hand, the loop ends without a choice point
// to come back to and fail.
func (c *compiler) quickRepeat(pc int, t nodeRepeat) {
	if t.greedy {
		c.prog.code[pc].quick = c.quickFirst(t.item)
	}
}

// compileAlt lays out alternatives as a chain of choice points.
func (c *compiler) compileAlt(t nodeAlt) {
	var exits []int
	for i, alt := range t.alts {
		if i == len(t.alts)-1 {
			// The last alternative needs no choice point: failing it fails the
			// whole alternation.
			c.compile(alt)
			break
		}
		split := c.emit(instr{op: opSplit})
		c.prog.code[split].arg = c.here()
		c.prog.code[split].quick = c.quickFirst(alt)
		c.compile(alt)
		exits = append(exits, c.emit(instr{op: opJmp}))
		c.prog.code[split].arg2 = c.here()
	}
	for _, e := range exits {
		c.prog.code[e].arg = c.here()
	}
}

// compileRepeat emits a quantifier.
//
// The common unbounded forms get a two-instruction loop. A counted form uses a
// runtime counter rather than being unrolled, so that {0,65535} is small.

// oneUnit reports whether a node matches exactly one code unit outside unicode
// mode, and compiles to one instruction that does: a character of the basic
// plane, a class, a dot.
func oneUnit(n node) bool {
	switch t := n.(type) {
	case nodeChar:
		return t.r <= 0xFFFF
	case nodeAny, nodeClass:
		return true
	}
	return false
}

// asciiOnly reports whether a node oneUnit accepts matches ASCII characters
// alone, without the unicode flag: none past ASCII is one of them, and none
// folds into them, since the uppercase rule the i flag then uses never takes
// a character past ASCII into it.
func asciiOnly(n node) bool {
	switch t := n.(type) {
	case nodeChar:
		return t.r < 0x80
	case nodeClass:
		if t.set.negated || t.set.wordComplement {
			return false
		}
		for _, rg := range t.set.ranges {
			if rg.hi >= 0x80 {
				return false
			}
		}
		return true
	}
	return false
}

// maxUnrolled is the most required iterations of one character written out
// rather than counted: enough for a date, a time or a UUID's groups, without
// a pattern like a{1000} growing a thousand instructions.
const maxUnrolled = 16

// oneCharacter reports whether a node matches exactly one character and
// compiles to one instruction, with or without the unicode flag: a character,
// a class, a dot. A repeat of one has no captures to reset between iterations
// and no iteration that matches nothing.
func oneCharacter(n node) bool {
	switch n.(type) {
	case nodeChar, nodeAny, nodeClass:
		return true
	}
	return false
}

func (c *compiler) compileRepeat(t nodeRepeat) {
	if !c.opts.noGreedy && t.greedy && t.max < 0 && t.min <= 1 && !c.reverse &&
		c.flags&(FlagUnicode|FlagUnicodeSets) == 0 && oneUnit(t.item) && (!c.noGreedy || asciiOnly(t.item)) {
		c.emit(instr{op: opGreedy, arg: t.min})
		c.compile(t.item)
		return
	}
	if !c.opts.noGreedy && t.greedy && t.max < 0 && t.min <= 1 && !c.reverse && !c.noGreedy &&
		c.flags&(FlagUnicode|FlagUnicodeSets) != 0 && oneCharacter(t.item) {
		c.emit(instr{op: opGreedyRune, arg: t.min})
		c.compile(t.item)
		return
	}
	if !c.opts.noGreedy && !t.greedy && t.max < 0 && t.min <= 1 && !c.reverse {
		unicode := c.flags&(FlagUnicode|FlagUnicodeSets) != 0
		if !unicode && oneUnit(t.item) && (!c.noGreedy || asciiOnly(t.item)) {
			c.emit(instr{op: opLazy, arg: t.min})
			c.compile(t.item)
			return
		}
		if unicode && !c.noGreedy && oneCharacter(t.item) {
			c.emit(instr{op: opLazy, arg: t.min, arg2: 1})
			c.compile(t.item)
			return
		}
	}

	if !c.opts.noUnroll && t.min > 0 && t.min <= maxUnrolled && oneCharacter(t.item) && (t.min > 1 || t.max >= 0) {
		// The required iterations of one character are written out, as RE2
		// and V8 write them: \d{4} is four \d, with no counter to keep and no
		// choice point to push for each. What may repeat past them is a
		// repeat of its own, which for \d{2,} is a \d+ after one \d.
		// Leftwards the rest is nearer the cursor, so it comes first; the
		// iterations are all alike and capture nothing, so which of them
		// the optional ones are changes nothing but the order.
		fixed, rest := t.min, nodeRepeat{item: t.item, min: 0, max: t.max - t.min, greedy: t.greedy, facts: t.facts}
		if t.max < 0 {
			fixed, rest.min, rest.max = t.min-1, 1, -1
		}
		if c.reverse && rest.max != 0 {
			c.compileRepeat(rest)
		}
		for i := 0; i < fixed; i++ {
			c.compile(t.item)
		}
		if !c.reverse && rest.max != 0 {
			c.compileRepeat(rest)
		}
		return
	}

	// A body that can match the empty string needs a guard, or an unbounded
	// repetition of it would never terminate -- and an iteration that matched
	// nothing is not one, so whatever it captured is undone.
	needsGuard := t.max < 0 && t.itemEmpty()

	switch {
	case t.min == 0 && t.max == 1:
		// ?
		//
		// The one iteration is guarded like any other: a body that matched
		// nothing is not an iteration at all, so the captures it wrote are
		// undone -- which is what makes `(?=(a))?` leave its group unset.
		//
		// Its groups are not unset as it begins, as a loop's are at each
		// iteration (clearCapsFor): an atom is entered with its groups
		// unset the first time it is entered -- nothing but the atom sets
		// them, backtracking to before it puts back what it set, and a
		// loop around it unsets them at each of its iterations -- and a ?
		// enters its atom once. The instruction was a dispatch of every
		// optional group, four of the twenty-five a URL's pattern runs.
		split := c.emit(instr{op: opSplit})
		c.setSplit(split, t.greedy, c.here(), 0)
		c.quickRepeat(split, t)
		guard := -1
		if t.itemEmpty() {
			guard = c.prog.emptyChecks
			c.prog.emptyChecks++
			c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 0})
		}
		c.compile(t.item)
		if guard >= 0 {
			c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 1})
		}
		c.patchSplitAlt(split, t.greedy, c.here())
		return

	case t.min == 0 && t.max < 0:
		// *
		start := c.here()
		split := c.emit(instr{op: opSplit})
		c.setSplit(split, t.greedy, c.here(), 0)
		c.quickRepeat(split, t)
		guard := -1
		if needsGuard {
			guard = c.prog.emptyChecks
			c.prog.emptyChecks++
			c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 0})
		}
		c.clearCapsFor(t)
		c.compile(t.item)
		if needsGuard {
			c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 1})
		}
		c.emit(instr{op: opJmp, arg: start})
		c.patchSplitAlt(split, t.greedy, c.here())
		return

	case t.min == 1 && t.max < 0:
		// +
		if needsGuard {
			// The first iteration is required, and a required iteration has no
			// empty check: `(a*)b\1+` matches "b", because the one repetition
			// of an empty backreference is allowed to match nothing. It enters
			// the loop past the choice point, and past the check's beginning.
			guard := c.prog.emptyChecks
			c.prog.emptyChecks++
			c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 2})
			first := c.emit(instr{op: opJmp})
			start := c.here()
			split := c.emit(instr{op: opSplit})
			c.setSplit(split, t.greedy, c.here(), 0)
			c.quickRepeat(split, t)
			c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 0})
			c.prog.code[first].arg = c.here()
			c.clearCapsFor(t)
			c.compile(t.item)
			c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 1})
			c.emit(instr{op: opJmp, arg: start})
			c.patchSplitAlt(split, t.greedy, c.here())
			return
		}
		start := c.here()
		c.clearCapsFor(t)
		c.compile(t.item)
		split := c.emit(instr{op: opSplit})
		c.setSplit(split, t.greedy, start, c.here())
		c.quickRepeat(split, t)
		return
	}

	// Over a body that can match nothing, an iteration past the minimum that
	// matches nothing is no iteration, so /(a|){0,2}b/ leaves "a" in its group
	// on "ab"; and past the minimum of {n,} it would go round for ever, or
	// until the step budget ran out. The n required ones are not checked.
	guard := -1
	if t.itemEmpty() && t.max != t.min {
		guard = c.prog.emptyChecks
		c.prog.emptyChecks++
	}

	// The general counted form.
	counter := c.prog.counters
	c.prog.counters++
	c.emit(instr{op: opCounterInit, arg: counter})

	start := c.here()
	// opCounterInc carries the bounds: it consumes an iteration if one is
	// available and branches otherwise.
	inc := c.emit(instr{op: opCounterInc, arg: counter, arg2: t.min})
	c.prog.code[inc].r = rune(t.max)

	// A required iteration goes on past the split, an optional one from its
	// branch: where the check tells the two apart, each has its beginning.
	split := c.emit(instr{op: opSplit})
	required := -1
	if guard >= 0 && t.min > 0 {
		c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 2})
		required = c.emit(instr{op: opJmp})
	}
	c.setSplit(split, t.greedy, c.here(), 0)
	c.quickRepeat(split, t)
	if guard >= 0 {
		c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 0})
	}
	if required >= 0 {
		c.prog.code[required].arg = c.here()
	}
	c.clearCapsFor(t)
	c.compile(t.item)
	if guard >= 0 {
		c.emit(instr{op: opEmptyCheck, arg: guard, arg2: 1})
	}
	c.emit(instr{op: opJmp, arg: start})
	c.patchSplitAlt(split, t.greedy, c.here())
}

// setSplit points a choice point at its two targets, swapping them for a lazy
// quantifier so that the shorter match is tried first.
func (c *compiler) setSplit(pc int, greedy bool, preferred, other int) {
	if greedy {
		c.prog.code[pc].arg, c.prog.code[pc].arg2 = preferred, other
		return
	}
	c.prog.code[pc].arg, c.prog.code[pc].arg2 = other, preferred
}

// patchSplitAlt fills in whichever branch of a choice point was left open.
func (c *compiler) patchSplitAlt(pc int, greedy bool, target int) {
	if greedy {
		c.prog.code[pc].arg2 = target
		return
	}
	c.prog.code[pc].arg = target
}

// compileLook compiles a lookaround into its own program.
func (c *compiler) compileLook(t nodeLook) {
	// A lookaround sets its own direction: a lookbehind inside a lookahead
	// still matches leftwards, and a lookahead inside a lookbehind rightwards.
	sub := &compiler{prog: c.prog, flags: c.flags, reverse: t.behind, noGreedy: c.noGreedy, opts: c.opts}
	// The body is compiled into a scratch buffer and then moved, so that its
	// jump targets are relative to its own start.
	saved := c.prog.code
	c.prog.code = nil
	sub.compile(t.item)
	sub.emit(instr{op: opMatch})
	body := c.prog.code
	c.prog.code = saved

	idx := len(c.prog.looks)
	c.prog.looks = append(c.prog.looks, lookProgram{
		code: body, behind: t.behind, negate: t.negate,
	})
	c.emit(instr{op: opLook, arg: idx})
}

// clearCapsFor emits the instruction that unsets the groups inside a repeated
// atom, if it has any.
func (c *compiler) clearCapsFor(t nodeRepeat) {
	lo, hi := t.itemGroups()
	if lo > hi {
		return
	}
	c.emit(instr{op: opClearCaps, arg: lo, arg2: hi})
}

// groupRange reports the lowest and highest capturing group index in a subtree,
// or an empty range when it has none. Groups are numbered in source order, so
// the subtree's groups are exactly the indices between them.
func groupRange(n node) (lo, hi int) {
	lo, hi = 1<<30, -1
	add := func(l, h int) { lo, hi = min(lo, l), max(hi, h) }
	var walk func(node)
	walk = func(n node) {
		switch t := n.(type) {
		case nodeGroup:
			if t.index > 0 {
				add(t.index, t.index)
			}
			walk(t.item)
		case nodeSeq:
			for _, item := range t.items {
				walk(item)
			}
		case nodeAlt:
			for _, alt := range t.alts {
				walk(alt)
			}
		case nodeRepeat:
			add(t.itemGroups())
		case nodeLook:
			walk(t.item)
		case nodeModifier:
			walk(t.item)
		}
	}
	walk(n)
	return lo, hi
}

// canMatchEmpty reports whether a node can succeed without consuming input.
//
// A repetition whose body can match nothing needs a guard, because the matcher
// would otherwise loop on it forever: (a*)* is the classic case.
func canMatchEmpty(n node) bool {
	switch t := n.(type) {
	case nodeEmpty, nodeAssert, nodeLook:
		return true
	case nodeModifier:
		return canMatchEmpty(t.item)
	case nodeChar, nodeAny, nodeClass:
		return false
	case *nodeBackref:
		// A backreference to a group that matched nothing consumes nothing.
		return true
	case nodeSeq:
		for _, item := range t.items {
			if !canMatchEmpty(item) {
				return false
			}
		}
		return true
	case nodeAlt:
		if f := t.facts; !f.emptyKnown {
			f.worked++
			f.emptyKnown, f.empty = true, slices.ContainsFunc(t.alts, canMatchEmpty)
		}
		return t.facts.empty
	case nodeGroup:
		return canMatchEmpty(t.item)
	case nodeRepeat:
		return t.min == 0 || t.itemEmpty()
	}
	return true
}

// itemEmpty is canMatchEmpty of t's item.
func (t nodeRepeat) itemEmpty() bool {
	if f := t.facts; !f.emptyKnown {
		f.worked++
		f.emptyKnown, f.empty = true, canMatchEmpty(t.item)
	}
	return t.facts.empty
}

// itemGroups is groupRange of t's item.
func (t nodeRepeat) itemGroups() (lo, hi int) {
	f := t.facts
	if !f.groupsKnown {
		f.worked++
		f.lo, f.hi = groupRange(t.item)
		f.groupsKnown = true
	}
	return f.lo, f.hi
}

// foldsWordChars reports whether \b counts the two characters outside ASCII
// that fold into it, which it does under the i and u flags together.
func (c *compiler) foldsWordChars() bool {
	return c.flags&FlagIgnoreCase != 0 && c.prog.unicodeFold
}

// boolArg packs a per-instruction flag into the generic arg field.
func boolArg(b bool) int {
	if b {
		return 1
	}
	return 0
}
