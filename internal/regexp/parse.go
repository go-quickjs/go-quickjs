package regexp

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/go-quickjs/go-quickjs/internal/ucd"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// SyntaxError reports a malformed pattern.
type SyntaxError struct {
	Msg     string
	Pattern string
	Pos     int
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("invalid regular expression: /%s/: %s", e.Pattern, e.Msg)
}

// parser turns pattern text into a syntax tree.
//
// The pattern is scanned as UTF-16 code units, like the subject: a pattern is a
// sequence of them, and outside unicode mode that is what it matches against.
// /\u{20BB7}/ without the u flag is two units, each an atom of its own, so a
// quantifier after it repeats only the second. Inside unicode mode the two are
// read back as one character wherever a character is what the grammar wants.
type parser struct {
	src   []rune
	pos   int
	flags Flags

	// groupCount counts capturing groups, which the tree refers to by index,
	// and totalGroups is how many the whole pattern has, which the first
	// pass counts before the body is parsed.
	groupCount  int
	totalGroups int
	// groupNames maps each name to the groups that carry it, in the order
	// they were written. A name has several only where no match can take
	// part in more than one of them.
	groupNames map[string][]int
	// namedRefs records forward references to named groups, resolved once the
	// whole pattern is parsed and every name is known.
	namedRefs []*nodeBackref
	// maxBackref is the largest numeric backreference seen, checked at the end
	// because \1 may legally precede the group it names.
	maxBackref int
	// inClass marks a position inside a character class, where an escape may
	// stand for a character the grammar reserves only there.
	inClass bool
	// depth is how deeply the group or class being parsed is nested, which
	// nest refuses past maxNesting.
	depth int
	// nodeQuirks folds a v-mode class's operands as CompileNodeQuirks says.
	nodeQuirks bool
	// validateOnly skips constructing AST nodes and character sets when the
	// caller only wants syntax validation (Validate).
	validateOnly bool
}

var (
	valEmpty      node = nodeEmpty{}
	valLookAhead  node = nodeLook{behind: false}
	valLookBehind node = nodeLook{behind: true}
)

// maxNesting is how deeply groups and classes may nest. The parser, the
// compiler and the analyses over the tree recurse once a level, and a Go
// stack that overflows ends the process: eight million nested groups did.
// A hundred thousand compile in a second, more than V8's own tests nest and
// ten times what C QuickJS accepts.
const maxNesting = 100_000

// nest enters a nested group or class, refusing one past maxNesting; the
// caller leaves it with unnest.
func (p *parser) nest() error {
	if p.depth > maxNesting {
		return p.errorf("regular expression nests too deeply")
	}
	p.depth++
	return nil
}

func (p *parser) unnest() { p.depth-- }

// patternUnits reads a pattern as the code units it is made of, splitting a
// character beyond the basic plane into the surrogate pair that spells it.
func patternUnits(pattern string) []rune {
	return patternUnitsInto(pattern, nil)
}

func patternUnitsInto(pattern string, buf []rune) []rune {
	var units []rune
	if cap(buf) >= len(pattern) {
		units = buf[:0]
	} else {
		units = make([]rune, 0, len(pattern))
	}
	// The pattern is decoded rather than ranged over: a pattern is a string,
	// and a string may hold a lone surrogate -- which ranging would report as
	// three replacement characters, one per byte of its encoding.
	for i := 0; i < len(pattern); {
		if b := pattern[i]; b < utf8.RuneSelf {
			units = append(units, rune(b))
			i++
			continue
		}
		r, size := wtf8.DecodeRune(pattern[i:])
		i += size
		if r > 0xFFFF {
			hi, lo := utf16.EncodeRune(r)
			units = append(units, hi, lo)
			continue
		}
		units = append(units, r)
	}
	return units
}

// validate checks pattern syntax without building the syntax tree.
func validate(pattern string, flags Flags) error {
	var srcBuf [64]rune
	p := parser{
		src:          patternUnitsInto(pattern, srcBuf[:0]),
		flags:        flags,
		validateOnly: true,
	}
	_, err := p.run()
	return err
}

// parse builds the syntax tree for a pattern.
func parse(pattern string, flags Flags, nodeQuirks bool) (node, int, map[string][]int, error) {
	p := &parser{
		src:        patternUnits(pattern),
		flags:      flags,
		nodeQuirks: nodeQuirks,
	}
	n, err := p.run()
	if err != nil {
		return nil, 0, nil, err
	}
	return n, p.groupCount, p.groupNames, nil
}

func (p *parser) run() (node, error) {
	// Named groups have to be discovered before the body is parsed, because a
	// reference may precede its definition and because the presence of any
	// named group changes how \k is treated.
	if err := p.scanGroupNames(); err != nil {
		return nil, err
	}

	n, err := p.parseAlternation()
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.src) {
		// The only way to stop early is an unbalanced ')'.
		return nil, p.errorf("unmatched ')'")
	}
	if p.maxBackref > p.groupCount {
		// A reference to a group that does not exist is an error under the u
		// flag and an octal escape otherwise, which scanEscape already handled;
		// reaching here means the strict reading applies.
		if p.flags&FlagUnicode != 0 {
			return nil, p.errorf("invalid backreference \\%d", p.maxBackref)
		}
	}
	for _, ref := range p.namedRefs {
		idxs, ok := p.groupNames[ref.name]
		if !ok {
			return nil, p.errorf("invalid named backreference \\k<%s>", ref.name)
		}
		ref.index = idxs[0]
		if len(idxs) > 1 {
			ref.indices = idxs
		}
	}
	return n, nil
}

func (p *parser) errorf(format string, args ...any) error {
	return &SyntaxError{
		Msg:     fmt.Sprintf(format, args...),
		Pattern: string(p.src),
		Pos:     p.pos,
	}
}

func (p *parser) atEnd() bool { return p.pos >= len(p.src) }

func (p *parser) peek() rune {
	if p.atEnd() {
		return -1
	}
	return p.src[p.pos]
}

func (p *parser) peekAt(n int) rune {
	if p.pos+n >= len(p.src) {
		return -1
	}
	return p.src[p.pos+n]
}

func (p *parser) next() rune {
	r := p.src[p.pos]
	p.pos++
	return r
}

func (p *parser) eat(r rune) bool {
	if p.peek() == r {
		p.pos++
		return true
	}
	return false
}

// scanGroupNames makes a pass over the pattern recording every (?<name> group,
// so that a backreference can be resolved wherever it appears.
//
// Two groups may share a name only where no match can take part in both:
// where they sit in different alternatives of one disjunction. So the pass
// tracks the alternatives as well: stack holds, for each disjunction around
// the current position, outermost first, which it is and which of its
// alternatives the position is in.
func (p *parser) scanGroupNames() error {
	idx := 0
	inClass := false
	var stackBuf [8]groupPlace
	stack := stackBuf[:1]
	disjunctions := 1
	var places map[string]*placeTrie
	for i := 0; i < len(p.src); i++ {
		switch p.src[i] {
		case '\\':
			i++ // skip whatever is escaped
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '|':
			if !inClass {
				stack[len(stack)-1].alt++
			}
		case '(':
			if inClass {
				continue
			}
			// The group sits where its parenthesis is, and what it holds is a
			// disjunction of its own.
			// place is read before anything else is pushed, and an append
			// leaves the elements it covers as they are.
			place := stack
			stack = append(stack, groupPlace{disjunction: disjunctions})
			disjunctions++
			if i+1 < len(p.src) && p.src[i+1] == '?' {
				// Only (?<name> is a capturing group; (?<= and (?<! are
				// lookbehind, and (?: (?= (?! are not capturing.
				if i+2 < len(p.src) && p.src[i+2] == '<' &&
					i+3 < len(p.src) && p.src[i+3] != '=' && p.src[i+3] != '!' {
					// The name is read the same way the body will read it, so
					// that an escape in it names the same group both times.
					sub := parser{src: p.src, pos: i + 3, flags: p.flags}
					name, err := sub.parseGroupName()
					if err != nil {
						return err
					}
					i = sub.pos - 1
					idx++
					// A name shared by two groups that could both take part
					// in a match would make match.groups ambiguous.
					if places == nil {
						places = make(map[string]*placeTrie)
					}
					t := places[name]
					if t == nil {
						t = &placeTrie{}
						places[name] = t
					}
					if !t.add(place) {
						return p.errorf("duplicate group name %q", name)
					}
					if p.groupNames == nil {
						p.groupNames = make(map[string][]int)
					}
					p.groupNames[name] = append(p.groupNames[name], idx)
				}
				continue
			}
			idx++
		case ')':
			if !inClass && len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	p.totalGroups = idx
	return nil
}

// groupPlace is one step of where a group sits: a disjunction around it, and
// which of that disjunction's alternatives it is in.
type groupPlace struct {
	disjunction, alt int
}

// placeTrie holds the places of the groups that share a name, as a trie of
// their paths, so that whether a new one could take part in a match with any
// of them is a walk down its own path rather than a comparison with each.
//
// A match cannot take part in groups at two places only when, where their
// paths first differ, they are in different alternatives of one disjunction.
// It can when they first differ in which disjunction they are in -- groups
// side by side in one alternative -- or when one path is the other's
// beginning, or they are the same.
type placeTrie struct {
	// end marks a place that ends here.
	end bool
	// next is the places going on from here, by the disjunction and then
	// the alternative of their next step.
	next map[int]map[int]*placeTrie
}

// add adds a place, reporting false -- and adding nothing -- when a match
// could take part in both it and a place already held.
func (t *placeTrie) add(place []groupPlace) bool {
	n, walked := t, 0
	for _, step := range place {
		if n.end {
			// A place held is where this one's path begins.
			return false
		}
		for d := range n.next {
			if d != step.disjunction {
				// A place held first differs from this one in its
				// disjunction: a group beside this one's.
				return false
			}
		}
		child := n.next[step.disjunction][step.alt]
		if child == nil {
			// The places held go on in other alternatives of this one's
			// disjunction, none of which can share a match with it.
			break
		}
		n, walked = child, walked+1
	}
	if walked == len(place) && (n.end || len(n.next) > 0) {
		// A place held is this one, or its path begins with this one's.
		return false
	}
	n = t
	for _, step := range place {
		if n.next == nil {
			n.next = map[int]map[int]*placeTrie{}
		}
		alts := n.next[step.disjunction]
		if alts == nil {
			alts = map[int]*placeTrie{}
			n.next[step.disjunction] = alts
		}
		child := alts[step.alt]
		if child == nil {
			child = &placeTrie{}
			alts[step.alt] = child
		}
		n = child
	}
	n.end = true
	return true
}

// parseAlternation parses a sequence of alternatives separated by '|'.
func (p *parser) parseAlternation() (node, error) {
	if err := p.nest(); err != nil {
		return nil, err
	}
	defer p.unnest()
	first, err := p.parseSequence()
	if err != nil {
		return nil, err
	}
	if p.peek() != '|' {
		return first, nil
	}
	if p.validateOnly {
		for p.eat('|') {
			if _, err := p.parseSequence(); err != nil {
				return nil, err
			}
		}
		return valEmpty, nil
	}
	alts := []node{first}
	for p.eat('|') {
		n, err := p.parseSequence()
		if err != nil {
			return nil, err
		}
		alts = append(alts, n)
	}
	return nodeAlt{alts: alts, facts: new(nodeFacts)}, nil
}

// parseSequence parses terms until an alternation bar or a closing paren.
func (p *parser) parseSequence() (node, error) {
	if p.validateOnly {
		for !p.atEnd() && p.peek() != '|' && p.peek() != ')' {
			if _, err := p.parseTerm(); err != nil {
				return nil, err
			}
		}
		return valEmpty, nil
	}
	var items []node
	for !p.atEnd() && p.peek() != '|' && p.peek() != ')' {
		n, err := p.parseTerm()
		if err != nil {
			return nil, err
		}
		if n == nil {
			continue
		}
		items = append(items, n)
	}
	switch len(items) {
	case 0:
		return nodeEmpty{}, nil
	case 1:
		return items[0], nil
	}
	return nodeSeq{items: items}, nil
}

// parseTerm parses one atom with its quantifier, if any.
func (p *parser) parseTerm() (node, error) {
	atom, quantifiable, err := p.parseAtom()
	if err != nil {
		return nil, err
	}
	if atom == nil {
		return nil, nil
	}

	min, max, ok, err := p.parseQuantifier()
	if err != nil {
		return nil, err
	}
	if !ok {
		return atom, nil
	}
	if !quantifiable {
		// A quantifier on an assertion is an error under the u flag; in sloppy
		// mode a lookahead may be quantified, which is a legacy allowance.
		if p.flags&FlagUnicode != 0 {
			return nil, p.errorf("nothing to repeat")
		}
		// The allowance covers lookahead alone. A lookbehind was introduced
		// long afterwards, so there is nothing to be compatible with.
		look, isLook := atom.(nodeLook)
		if !isLook || look.behind {
			return nil, p.errorf("nothing to repeat")
		}
	}
	greedy := !p.eat('?')
	// A quantifier applies to an atom, and a quantified atom is not one: x{1}*
	// and x{1}{2} have no reading. The punctuation forms are caught when the
	// next term tries to start with them, but a brace would otherwise be taken
	// for a literal.
	if p.quantifierFollows() {
		return nil, p.errorf("nothing to repeat")
	}
	if p.validateOnly {
		return valEmpty, nil
	}
	return nodeRepeat{item: atom, min: min, max: max, greedy: greedy, facts: new(nodeFacts)}, nil
}

// quantifierFollows reports whether a quantifier starts at the current
// position, without consuming it.
func (p *parser) quantifierFollows() bool {
	save := p.pos
	_, _, ok, err := p.parseQuantifier()
	p.pos = save
	return ok || err != nil
}

// parseQuantifier reads *, +, ? or {n,m}, reporting whether one was present.
func (p *parser) parseQuantifier() (min, max int, ok bool, err error) {
	switch p.peek() {
	case '*':
		p.pos++
		return 0, -1, true, nil
	case '+':
		p.pos++
		return 1, -1, true, nil
	case '?':
		p.pos++
		return 0, 1, true, nil
	case '{':
		// A brace that does not form a valid quantifier is a literal in sloppy
		// mode, so the position is restored rather than reported.
		save := p.pos
		p.pos++
		lo, okLo := p.parseDecimal()
		if !okLo {
			p.pos = save
			return 0, 0, false, nil
		}
		hi := lo
		if p.eat(',') {
			if p.peek() == '}' {
				hi = -1
			} else {
				var okHi bool
				hi, okHi = p.parseDecimal()
				if !okHi {
					p.pos = save
					return 0, 0, false, nil
				}
			}
		}
		if !p.eat('}') {
			p.pos = save
			return 0, 0, false, nil
		}
		if hi >= 0 && lo > hi {
			return 0, 0, false, p.errorf("numbers out of order in {} quantifier")
		}
		return lo, hi, true, nil
	}
	return 0, 0, false, nil
}

// maxDecimal is where parseDecimal saturates: a quantifier's count past it
// is taken as it, as V8 (kMaxInt) and QuickJS (INT32_MAX) take one. It is
// longer than any string, so as a maximum it is unbounded and as a minimum
// never met; and it fits an int and a rune on every platform, where a
// larger count, cut to 32 bits by the compiler, made {0,4294967296} a
// maximum of none.
const maxDecimal = math.MaxInt32

func (p *parser) parseDecimal() (int, bool) {
	start := p.pos
	n := 0
	for !p.atEnd() && p.peek() >= '0' && p.peek() <= '9' {
		// Saturated before it is multiplied, which on 32 bits would overflow.
		if d := int(p.peek() - '0'); n > (maxDecimal-d)/10 {
			n = maxDecimal
		} else {
			n = n*10 + d
		}
		p.pos++
	}
	if p.pos == start {
		return 0, false
	}
	return n, true
}

// parseAtom parses a single element, reporting whether a quantifier may follow.
func (p *parser) parseAtom() (n node, quantifiable bool, err error) {
	switch r := p.peek(); r {
	case '^':
		p.pos++
		if p.validateOnly {
			return valEmpty, false, nil
		}
		return nodeAssert{kind: assertStart, multiline: p.flags&FlagMultiline != 0}, false, nil
	case '$':
		p.pos++
		if p.validateOnly {
			return valEmpty, false, nil
		}
		return nodeAssert{kind: assertEnd, multiline: p.flags&FlagMultiline != 0}, false, nil
	case '.':
		p.pos++
		if p.validateOnly {
			return valEmpty, true, nil
		}
		return nodeAny{dotAll: p.flags&FlagDotAll != 0}, true, nil
	case '(':
		return p.parseGroup()
	case '[':
		if p.flags&FlagUnicodeSets != 0 {
			// The v flag makes a class a set expression rather than a flat
			// list, and one that can denote strings as well as code points.
			n, err := p.parseClassSet()
			if err != nil {
				return nil, false, err
			}
			return n, true, nil
		}
		set, err := p.parseClass()
		if err != nil {
			return nil, false, err
		}
		if p.validateOnly {
			return valEmpty, true, nil
		}
		return nodeClass{set: set}, true, nil
	case '\\':
		return p.parseEscape()
	case '*', '+', '?':
		return nil, false, p.errorf("nothing to repeat")
	case ')':
		return nil, false, nil
	case '{':
		// A lone brace is a literal, but only when it cannot start a
		// quantifier: /{a}/ is the three characters, while /{1}/ is a
		// quantifier with nothing to apply to.
		if p.flags&FlagUnicode != 0 || p.quantifierFollows() {
			return nil, false, p.errorf("nothing to repeat")
		}
		p.pos++
		if p.validateOnly {
			return valEmpty, true, nil
		}
		return nodeChar{r: '{'}, true, nil
	case ']', '}':
		if p.flags&FlagUnicode != 0 {
			return nil, false, p.errorf("lone quantifier brackets")
		}
		p.pos++
		if p.validateOnly {
			return valEmpty, true, nil
		}
		return nodeChar{r: r}, true, nil
	}

	r := p.next()
	// A surrogate pair in the pattern is one character under the u flag.
	if p.flags&FlagUnicode != 0 && utf16.IsSurrogate(r) && !p.atEnd() {
		if combined := utf16.DecodeRune(r, p.peek()); combined != utf8.RuneError {
			p.pos++
			r = combined
		}
	}
	if p.validateOnly {
		return valEmpty, true, nil
	}
	return nodeChar{r: r}, true, nil
}

// parseGroup parses a parenthesized construct.
func (p *parser) parseGroup() (node, bool, error) {
	p.pos++ // consume '('

	if p.eat('?') {
		switch {
		case p.eat(':'):
			inner, err := p.parseAlternation()
			if err != nil {
				return nil, false, err
			}
			if !p.eat(')') {
				return nil, false, p.errorf("unterminated group")
			}
			if p.validateOnly {
				return valEmpty, true, nil
			}
			return nodeGroup{item: inner}, true, nil

		case isModifierStart(p.peek()):
			return p.parseModifierGroup()

		case p.eat('='):
			return p.finishLook(false, false)
		case p.eat('!'):
			return p.finishLook(false, true)

		case p.peek() == '<' && p.peekAt(1) == '=':
			p.pos += 2
			return p.finishLook(true, false)
		case p.peek() == '<' && p.peekAt(1) == '!':
			p.pos += 2
			return p.finishLook(true, true)

		case p.eat('<'):
			// A named capturing group.
			name, err := p.parseGroupName()
			if err != nil {
				return nil, false, err
			}
			p.groupCount++
			idx := p.groupCount
			inner, err := p.parseAlternation()
			if err != nil {
				return nil, false, err
			}
			if !p.eat(')') {
				return nil, false, p.errorf("unterminated group")
			}
			if p.validateOnly {
				return valEmpty, true, nil
			}
			return nodeGroup{item: inner, index: idx, name: name}, true, nil
		}
		return nil, false, p.errorf("invalid group")
	}

	p.groupCount++
	idx := p.groupCount
	inner, err := p.parseAlternation()
	if err != nil {
		return nil, false, err
	}
	if !p.eat(')') {
		return nil, false, p.errorf("unterminated group")
	}
	if p.validateOnly {
		return valEmpty, true, nil
	}
	return nodeGroup{item: inner, index: idx}, true, nil
}

// finishLook parses the body of a lookaround, whose opener has been consumed.
func (p *parser) finishLook(behind, negate bool) (node, bool, error) {
	inner, err := p.parseAlternation()
	if err != nil {
		return nil, false, err
	}
	if !p.eat(')') {
		return nil, false, p.errorf("unterminated group")
	}
	// A lookaround is zero-width, so a quantifier on it is meaningless; sloppy
	// mode allows it on a lookahead for compatibility, which parseTerm handles.
	if p.validateOnly {
		if behind {
			return valLookBehind, false, nil
		}
		return valLookAhead, false, nil
	}
	return nodeLook{item: inner, behind: behind, negate: negate}, false, nil
}

func (p *parser) parseGroupName() (string, error) {
	var sb strings.Builder
	first := true
	for !p.atEnd() && p.peek() != '>' {
		r := p.next()
		// A name is an identifier, and an identifier is written in characters
		// rather than code units whatever the flags say.
		if utf16.IsSurrogate(r) && !p.atEnd() {
			if combined := utf16.DecodeRune(r, p.peek()); combined != utf8.RuneError {
				p.pos++
				r = combined
			}
		}
		if r == '\\' {
			// A group name may spell a character with an escape, whatever the
			// flags say: the name is an identifier, and an identifier written
			// in a pattern has the same escapes one written in source does.
			if !p.eat('u') {
				return "", p.errorf("only a Unicode escape may appear in a group name")
			}
			saved := p.flags
			p.flags |= FlagUnicode
			esc, err := p.parseUnicodeEscape()
			p.flags = saved
			if err != nil {
				return "", err
			}
			r = esc
		}
		// A group name is an identifier, so that it can be read back as
		// match.groups.name without quoting.
		if first && !isGroupNameStart(r) {
			return "", p.errorf("a group name cannot start with %q", string(r))
		}
		if !first && !isGroupNamePart(r) {
			return "", p.errorf("%q is not valid in a group name", string(r))
		}
		first = false
		sb.WriteRune(r)
	}
	if !p.eat('>') {
		return "", p.errorf("unterminated group name")
	}
	if sb.Len() == 0 {
		return "", p.errorf("empty group name")
	}
	return sb.String(), nil
}

// isGroupNameStart and isGroupNamePart are the identifier rules, which is
// what a group name has to satisfy: RegExpIdentifierStart's ID_Start, $ and _,
// and RegExpIdentifierPart's ID_Continue, $, ZWNJ and ZWJ.
func isGroupNameStart(r rune) bool {
	return r == '$' || r == '_' || ucd.IsIDStart(r)
}

func isGroupNamePart(r rune) bool {
	return r == '$' || r == 0x200C || r == 0x200D || ucd.IsIDContinue(r)
}

// parseEscape parses a backslash sequence outside a character class.
func (p *parser) parseEscape() (node, bool, error) {
	p.pos++ // consume '\'
	if p.atEnd() {
		return nil, false, p.errorf("\\ at end of pattern")
	}

	switch r := p.peek(); r {
	case 'b':
		p.pos++
		if p.validateOnly {
			return valEmpty, false, nil
		}
		return nodeAssert{kind: assertWordBoundary}, false, nil
	case 'B':
		p.pos++
		if p.validateOnly {
			return valEmpty, false, nil
		}
		return nodeAssert{kind: assertNotWordBoundary}, false, nil

	case 'd', 'D', 'w', 'W', 's', 'S':
		p.pos++
		if p.validateOnly {
			return valEmpty, true, nil
		}
		return nodeClass{set: p.shorthandClass(r)}, true, nil

	case 'p', 'P':
		if p.flags&FlagUnicode == 0 {
			// Without the u flag these are just the letters.
			p.pos++
			if p.validateOnly {
				return valEmpty, true, nil
			}
			return nodeChar{r: r}, true, nil
		}
		p.pos++
		if p.flags&FlagUnicodeSets != 0 {
			save := p.pos
			name, err := p.readPropertyName()
			if err != nil {
				return nil, false, err
			}
			if v, ok := unicodeStringPropertyValue(name); ok {
				if r == 'P' {
					return nil, false, p.errorf("a property of strings cannot be negated")
				}
				// A property of strings compiles to an alternation, which is
				// what it denotes; quantifying it groups it first.
				return v.node(), true, nil
			}
			p.pos = save
		}
		set, err := p.parseUnicodeProperty(r == 'P')
		if err != nil {
			return nil, false, err
		}
		return nodeClass{set: set}, true, nil

	case 'k':
		p.pos++
		// `\k` names a group only in a pattern that has one, or under the u
		// flag. Elsewhere it is the letter k, and what follows is whatever it
		// looks like: `/\k<x>/` matches the text "k<x>".
		named := len(p.groupNames) > 0 || p.flags&FlagUnicode != 0
		if !named {
			if p.validateOnly {
				return valEmpty, true, nil
			}
			return nodeChar{r: 'k'}, true, nil
		}
		if !p.eat('<') {
			return nil, false, p.errorf("invalid \\k escape")
		}
		name, err := p.parseGroupName()
		if err != nil {
			return nil, false, err
		}
		ref := &nodeBackref{name: name}
		p.namedRefs = append(p.namedRefs, ref)
		return ref, true, nil

	case '1', '2', '3', '4', '5', '6', '7', '8', '9':
		save := p.pos
		n, _ := p.parseDecimal()
		if n > p.totalGroups && p.flags&(FlagUnicode|FlagUnicodeSets) == 0 {
			// A reference to a group the pattern does not have is, outside
			// unicode mode, what it would have been before there were
			// references: a legacy octal escape, or \8 and \9 the digits
			// themselves. /(a)\2/ matches "a\x02".
			p.pos = save
			if r <= '7' {
				ch := p.parseOctal()
				if p.validateOnly {
					return valEmpty, true, nil
				}
				return nodeChar{r: ch}, true, nil
			}
			p.pos++
			if p.validateOnly {
				return valEmpty, true, nil
			}
			return nodeChar{r: r}, true, nil
		}
		if n > p.maxBackref {
			p.maxBackref = n
		}
		if p.validateOnly {
			return valEmpty, true, nil
		}
		return &nodeBackref{index: n}, true, nil
	}

	r, err := p.parseCharEscape()
	if err != nil {
		return nil, false, err
	}
	if p.validateOnly {
		return valEmpty, true, nil
	}
	return nodeChar{r: r}, true, nil
}

// shorthandClass returns the set a single-letter class escape denotes.
func (p *parser) shorthandClass(r rune) *charSet {
	var base *charSet
	switch r {
	case 'd':
		base = classDigit
	case 'D':
		base = classNotDigit
	case 'w':
		base = classWord
	case 'W':
		base = classNotWord
		if p.flags&FlagIgnoreCase != 0 && p.flags&(FlagUnicode|FlagUnicodeSets) != 0 {
			// Inside a class the set is merged into the enclosing one here,
			// where the flags in force are the ones written on the pattern.
			// A modifier group is handled where it is compiled.
			base = classNotFoldWord
		}
	case 's':
		base = classSpace
	default:
		base = classNotSpace
	}
	// \w under both i and u additionally matches the Kelvin sign and the long
	// s, because those fold to k and s. Copying the set keeps the shared one
	// free of the flag.
	if p.flags&FlagIgnoreCase != 0 && (r == 'w' || r == 'W') {
		return base.folded()
	}
	return base
}

// readPropertyName reads the body of a \p{...} escape.
func (p *parser) readPropertyName() (string, error) {
	if !p.eat('{') {
		return "", p.errorf("invalid \\p escape")
	}
	var sb strings.Builder
	for !p.atEnd() && p.peek() != '}' {
		sb.WriteRune(p.next())
	}
	if !p.eat('}') {
		return "", p.errorf("unterminated \\p escape")
	}
	return sb.String(), nil
}

// parseUnicodeProperty parses a \p{...} escape that denotes code points.
func (p *parser) parseUnicodeProperty(negate bool) (*charSet, error) {
	name, err := p.readPropertyName()
	if err != nil {
		return nil, err
	}
	set, ok := p.propertySet(name, negate)
	if !ok {
		// A property of strings is a property, but only under v and only where
		// something that can match more than one character is allowed.
		if _, isStr := unicodeStringProperties[name]; isStr || name == "RGI_Emoji" {
			if p.flags&FlagUnicodeSets == 0 {
				return nil, p.errorf("%q is a property of strings, which needs the v flag", name)
			}
			return nil, p.errorf("%q is a property of strings, which a character class range cannot use", name)
		}
		return nil, p.errorf("unknown Unicode property %q", name)
	}
	return set, nil
}

// parseCharEscape resolves an escape that denotes a single character.
func (p *parser) parseCharEscape() (rune, error) {
	r := p.next()
	switch r {
	case 'n':
		return '\n', nil
	case 'r':
		return '\r', nil
	case 't':
		return '\t', nil
	case 'v':
		return '\v', nil
	case 'f':
		return '\f', nil
	case '0':
		// \0 is NUL unless a digit follows, which makes it a legacy octal
		// escape outside unicode mode -- and nothing at all inside it, where
		// \0 may not be followed by a digit.
		if p.peek() >= '0' && p.peek() <= '9' {
			if p.flags&FlagUnicode == 0 {
				p.pos--
				return p.parseOctal(), nil
			}
			return 0, p.errorf("\\0 cannot be followed by a digit")
		}
		return 0, nil
	case 'c':
		// A control escape: \cA is U+0001.
		if c := p.peek(); (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			p.pos++
			return c % 32, nil
		}
		if p.flags&FlagUnicode != 0 {
			return 0, p.errorf("invalid \\c escape")
		}
		// Inside a class, outside unicode mode, a digit or an underscore
		// makes a control character too.
		if c := p.peek(); p.inClass && ((c >= '0' && c <= '9') || c == '_') {
			p.pos++
			return c % 32, nil
		}
		// Otherwise a stray \c is a literal backslash, and the c is read
		// again as what follows it.
		p.pos--
		return '\\', nil
	case 'x':
		if v, ok := p.parseHexDigits(2); ok {
			return v, nil
		}
		if p.flags&FlagUnicode != 0 {
			return 0, p.errorf("invalid \\x escape")
		}
		return 'x', nil
	case 'u':
		return p.parseUnicodeEscape()
	}

	if r >= '1' && r <= '7' && p.flags&FlagUnicode == 0 {
		p.pos--
		return p.parseOctal(), nil
	}
	if p.flags&FlagUnicode != 0 && !p.escapableRune(r) {
		// Under the u flag an escaped character stands for itself only where
		// the escape is needed: a character the grammar gives a meaning to.
		// Anything else is an error rather than the character.
		return 0, p.errorf("invalid escape \\%c", r)
	}
	return r, nil
}

// escapableRune reports whether a character may be escaped to stand for itself
// under the u and v flags, which is a shorter list than it looks: only what the
// grammar would otherwise read as syntax.
func (p *parser) escapableRune(r rune) bool {
	switch r {
	case '^', '$', '\\', '.', '*', '+', '?', '(', ')', '[', ']', '{', '}', '|', '/':
		return true
	}
	if !p.inClass {
		return false
	}
	// A class may escape the character that would otherwise be a range.
	if r == '-' {
		return true
	}
	// The v flag reserves more punctuation inside a class, for the set
	// operators and for syntax it may give a meaning to later.
	if p.flags&FlagUnicodeSets != 0 {
		switch r {
		case '&', '!', '#', '%', ',', ':', ';', '<', '=', '>', '@', '`', '~':
			return true
		}
	}
	return false
}

// parseUnicodeEscape reads \uXXXX or \u{...}, combining a surrogate pair when
// the u flag is set.
func (p *parser) parseUnicodeEscape() (rune, error) {
	if p.eat('{') {
		if p.flags&FlagUnicode == 0 {
			// Without the u flag, \u{2} is "u" repeated twice, so the brace is
			// not part of the escape.
			p.pos--
			return 'u', nil
		}
		start := p.pos
		for !p.atEnd() && p.peek() != '}' {
			p.pos++
		}
		v, err := strconv.ParseInt(string(p.src[start:p.pos]), 16, 32)
		if err != nil || v > 0x10FFFF {
			return 0, p.errorf("invalid Unicode escape")
		}
		if !p.eat('}') {
			return 0, p.errorf("unterminated Unicode escape")
		}
		return rune(v), nil
	}

	v, ok := p.parseHexDigits(4)
	if !ok {
		if p.flags&FlagUnicode != 0 {
			return 0, p.errorf("invalid Unicode escape")
		}
		return 'u', nil
	}
	// Under the u flag a leading surrogate joins with a following one.
	if p.flags&FlagUnicode != 0 && utf16.IsSurrogate(v) &&
		p.peek() == '\\' && p.peekAt(1) == 'u' {
		save := p.pos
		p.pos += 2
		if lo, ok := p.parseHexDigits(4); ok {
			if combined := utf16.DecodeRune(v, lo); combined != utf8.RuneError {
				return combined, nil
			}
		}
		p.pos = save
	}
	return v, nil
}

func (p *parser) parseHexDigits(n int) (rune, bool) {
	if p.pos+n > len(p.src) {
		return 0, false
	}
	var v rune
	for i := range n {
		c := p.src[p.pos+i]
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, false
		}
		v = v<<4 | d
	}
	p.pos += n
	return v, true
}

// parseOctal reads a legacy octal escape of up to three digits.
func (p *parser) parseOctal() rune {
	v := rune(0)
	for i := 0; i < 3 && !p.atEnd(); i++ {
		c := p.peek()
		if c < '0' || c > '7' {
			break
		}
		next := v*8 + (c - '0')
		if next > 0xFF {
			break
		}
		v = next
		p.pos++
	}
	return v
}

// parseClass parses a bracketed character class.
func (p *parser) parseClass() (*charSet, error) {
	p.pos++ // consume '['
	p.inClass = true
	defer func() { p.inClass = false }()
	var set *charSet
	if !p.validateOnly {
		set = newCharSet()
		set.negated = p.eat('^')
		if p.flags&FlagIgnoreCase != 0 {
			set.foldCase = true
		}
	} else {
		p.eat('^')
	}

	for {
		if p.atEnd() {
			return nil, p.errorf("unterminated character class")
		}
		if p.eat(']') {
			if set != nil {
				set.normalize()
			}
			return set, nil
		}

		lo, isClass, classSet, err := p.parseClassAtom()
		if err != nil {
			return nil, err
		}
		if isClass {
			// A shorthand cannot be an endpoint of a range.
			if p.peek() == '-' && p.peekAt(1) != ']' && p.flags&FlagUnicode != 0 {
				return nil, p.errorf("invalid character class range")
			}
			if set != nil {
				set.addSet(classSet)
			}
			continue
		}

		// A '-' makes a range unless it is the last character before ']'.
		if p.peek() == '-' && p.peekAt(1) != ']' && p.peekAt(1) != -1 {
			p.pos++
			hi, hiIsClass, hiSet, err := p.parseClassAtom()
			if err != nil {
				return nil, err
			}
			if hiIsClass {
				if p.flags&FlagUnicode != 0 {
					return nil, p.errorf("invalid character class range")
				}
				// In sloppy mode the dash is literal and the shorthand stands
				// on its own: [%-\d] is %, - and the digits.
				if set != nil {
					set.addChar(lo)
					set.addChar('-')
					set.addSet(hiSet)
				}
				continue
			}
			if lo > hi {
				return nil, p.errorf("range out of order in character class")
			}
			if set != nil {
				set.addRange(lo, hi)
			}
			continue
		}
		if set != nil {
			set.addChar(lo)
		}
	}
}

// parseClassAtom parses one element of a character class, which is either a
// single character or a shorthand set.
func (p *parser) parseClassAtom() (r rune, isClass bool, set *charSet, err error) {
	if p.peek() != '\\' {
		c := p.next()
		if p.flags&FlagUnicode != 0 && utf16.IsSurrogate(c) && !p.atEnd() {
			if combined := utf16.DecodeRune(c, p.peek()); combined != utf8.RuneError {
				p.pos++
				c = combined
			}
		}
		return c, false, nil, nil
	}

	p.pos++ // consume '\'
	if p.atEnd() {
		return 0, false, nil, p.errorf("\\ at end of pattern")
	}
	switch c := p.peek(); c {
	case 'd', 'D', 'w', 'W', 's', 'S':
		p.pos++
		return 0, true, p.shorthandClass(c), nil
	case 'p', 'P':
		if p.flags&FlagUnicode != 0 {
			p.pos++
			s, err := p.parseUnicodeProperty(c == 'P')
			if err != nil {
				return 0, false, nil, err
			}
			return 0, true, s, nil
		}
	case 'b':
		// Inside a class \b is a backspace rather than a word boundary.
		p.pos++
		return '\b', false, nil, nil
	case '-':
		p.pos++
		return '-', false, nil, nil
	}
	c, err := p.parseCharEscape()
	return c, false, nil, err
}

// isModifierStart reports whether a character can begin an inline modifier.
func isModifierStart(r rune) bool {
	return r == 'i' || r == 'm' || r == 's' || r == '-'
}

// parseModifierGroup parses `(?flags:...)` and `(?flags-flags:...)`.
//
// The flags apply only to what the group contains, so the parser's own flags
// are changed for the inner parse and restored afterwards. Everything that
// depends on them -- whether `.` matches a newline, whether `^` is per-line,
// whether a literal folds case -- is decided while parsing or compiling that
// subtree, so restoring is enough to confine them.
func (p *parser) parseModifierGroup() (node, bool, error) {
	var add, remove, seen Flags

	readFlags := func(into *Flags) error {
		for {
			r := p.peek()
			var f Flags
			switch r {
			case 'i':
				f = FlagIgnoreCase
			case 'm':
				f = FlagMultiline
			case 's':
				f = FlagDotAll
			default:
				return nil
			}
			// A flag may appear once across both halves: `(?i-i:)` is as much a
			// contradiction as `(?ii:)` is a repeat.
			if seen&f != 0 {
				return p.errorf("duplicate modifier %q", string(r))
			}
			seen |= f
			*into |= f
			p.pos++
		}
	}

	if err := readFlags(&add); err != nil {
		return nil, false, err
	}
	if p.eat('-') {
		if err := readFlags(&remove); err != nil {
			return nil, false, err
		}
	}
	// Either half may be empty, but not both: (?:...) is the plain group, and
	// (?-:...) would be a modifier group that modifies nothing.
	if add == 0 && remove == 0 {
		return nil, false, p.errorf("a modifier group must name a flag")
	}
	if !p.eat(':') {
		return nil, false, p.errorf("a modifier group must be followed by \":\"")
	}

	saved := p.flags
	p.flags = (p.flags | add) &^ remove
	inner, err := p.parseAlternation()
	innerFlags := p.flags
	p.flags = saved
	if err != nil {
		return nil, false, err
	}
	if !p.eat(')') {
		return nil, false, p.errorf("unterminated group")
	}
	if p.validateOnly {
		return valEmpty, true, nil
	}
	return nodeModifier{flags: innerFlags, item: inner}, true, nil
}
