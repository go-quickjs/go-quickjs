package regexp

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// find runs a pattern and returns the matched text, or "" with ok false.
func find(t *testing.T, pattern, flags, subject string) (string, bool) {
	t.Helper()
	re, err := Compile(pattern, flags)
	if err != nil {
		t.Fatalf("compiling /%s/%s: %v", pattern, flags, err)
	}
	caps, err := re.MatchString(subject, 0)
	if err != nil {
		t.Fatalf("matching /%s/%s against %q: %v", pattern, flags, subject, err)
	}
	if caps == nil {
		return "", false
	}
	units := wtf8.ToUTF16(subject)
	return wtf8.FromUTF16(units[caps[0]:caps[1]]), true
}

// checkMatch asserts that a pattern matches a subject, yielding want.
func checkMatch(t *testing.T, pattern, flags, subject, want string) {
	t.Helper()
	got, ok := find(t, pattern, flags, subject)
	if !ok {
		t.Errorf("/%s/%s against %q: no match, want %q", pattern, flags, subject, want)
		return
	}
	if got != want {
		t.Errorf("/%s/%s against %q = %q, want %q", pattern, flags, subject, got, want)
	}
}

// checkNoMatch asserts that a pattern does not match.
func checkNoMatch(t *testing.T, pattern, flags, subject string) {
	t.Helper()
	if got, ok := find(t, pattern, flags, subject); ok {
		t.Errorf("/%s/%s against %q matched %q, want no match", pattern, flags, subject, got)
	}
}

func TestLiterals(t *testing.T) {
	checkMatch(t, "abc", "", "xxabcyy", "abc")
	checkMatch(t, "a", "", "a", "a")
	checkNoMatch(t, "abc", "", "abd")
	checkMatch(t, "", "", "anything", "")
}

func TestQuantifiers(t *testing.T) {
	tests := []struct{ pattern, subject, want string }{
		{"a*", "aaa", "aaa"},
		{"a+", "aaa", "aaa"},
		{"a?", "aaa", "a"},
		{"a{2}", "aaa", "aa"},
		{"a{2,}", "aaaa", "aaaa"},
		{"a{2,3}", "aaaa", "aaa"},
		{"ab*", "a", "a"},
		{"ab*c", "ac", "ac"},
		{"(ab)+", "ababab", "ababab"},
		// A counted quantifier is not unrolled, so a large bound is cheap.
		{"a{1,1000}", "aaa", "aaa"},
	}
	for _, tt := range tests {
		checkMatch(t, tt.pattern, "", tt.subject, tt.want)
	}
	checkNoMatch(t, "a{3}", "", "aa")
}

// TestQuantifierCountsSaturate pins that a count past 2**31-1 is taken as
// 2**31-1, as V8 and QuickJS take it: as a maximum it is unbounded, as a
// minimum never met, and two such counts are in order. A count that fitted
// an int but not 32 bits was cut by the compiler, so {0,4294967296} matched
// nothing and {0,4294967297} one character; one that fitted neither was
// 2**30, and {2147483648,2147483647} was out of order. Answers checked
// against Node and C QuickJS.
func TestQuantifierCountsSaturate(t *testing.T) {
	for _, max := range []string{"2147483647", "2147483648", "4294967296", "4294967297", "99999999999999999999"} {
		checkMatch(t, "a{0,"+max+"}", "", "aaa", "aaa")
		checkMatch(t, "a{2,"+max+"}", "", "aaa", "aaa")
		checkNoMatch(t, "^a{"+max+"}$", "", "aaa")
		checkNoMatch(t, "a{"+max+",}", "", "aaa")
	}
	for _, src := range []string{"a{4294967297,4294967296}", "a{2147483648,2147483647}", "a{99999999999999999999,99999999999999999998}"} {
		checkNoMatch(t, src, "", "aaa")
	}
	for _, src := range []string{"a{3,2}", "a{2147483647,2147483646}"} {
		if _, err := Compile(src, ""); err == nil {
			t.Errorf("/%s/ compiled; want numbers out of order", src)
		}
	}
}

func TestLazyQuantifiers(t *testing.T) {
	// A lazy quantifier prefers the shortest match, which is the whole point.
	checkMatch(t, "a+?", "", "aaa", "a")
	checkMatch(t, "a*?b", "", "aaab", "aaab")
	checkMatch(t, "<.+?>", "", "<a><b>", "<a>")
	checkMatch(t, "<.+>", "", "<a><b>", "<a><b>")
	checkMatch(t, "a{2,4}?", "", "aaaa", "aa")
}

func TestAlternation(t *testing.T) {
	checkMatch(t, "a|b", "", "b", "b")
	checkMatch(t, "abc|abd", "", "abd", "abd")
	// Alternatives are tried in order, so the first that matches wins even if
	// a later one would match more.
	checkMatch(t, "a|ab", "", "ab", "a")
	checkMatch(t, "(?:foo|bar)baz", "", "barbaz", "barbaz")
	checkNoMatch(t, "a|b", "", "c")
}

func TestCharacterClasses(t *testing.T) {
	tests := []struct{ pattern, subject, want string }{
		{"[abc]+", "cab!", "cab"},
		{"[α-ω]+", "ΰαωϊ", "αω"},
		{"[^α-ω]+", "αΰϊω", "ΰϊ"},
		{"[a-z]+", "abc", "abc"},
		{"[^a-z]+", "ABC", "ABC"},
		{"[0-9]+", "123", "123"},
		{`\d+`, "a123b", "123"},
		{`\w+`, " ab_1 ", "ab_1"},
		{`\s+`, "a  b", "  "},
		{`[\d\s]+`, "1 2", "1 2"},
		{`[\-a]+`, "-a", "-a"},
		{"[a-]+", "a-", "a-"},
		{`[\]]`, "]", "]"},
		// A negated class still excludes what a shorthand inside it covers.
		{`[^\d]+`, "abc1", "abc"},
	}
	for _, tt := range tests {
		checkMatch(t, tt.pattern, "", tt.subject, tt.want)
	}
	checkNoMatch(t, `\D`, "", "5")
	checkNoMatch(t, `\W`, "", "a")
}

func TestAnchors(t *testing.T) {
	checkMatch(t, "^abc", "", "abc", "abc")
	checkNoMatch(t, "^abc", "", "xabc")
	checkMatch(t, "abc$", "", "xabc", "abc")
	checkNoMatch(t, "abc$", "", "abcx")
	checkMatch(t, "^$", "", "", "")

	// Under the m flag the anchors also match at line boundaries.
	checkMatch(t, "^b", "m", "a\nb", "b")
	checkNoMatch(t, "^b", "", "a\nb")
	checkMatch(t, "a$", "m", "a\nb", "a")
}

func TestWordBoundary(t *testing.T) {
	checkMatch(t, `\bfoo\b`, "", "a foo b", "foo")
	checkNoMatch(t, `\bfoo\b`, "", "afoob")
	checkMatch(t, `\Bfoo`, "", "afoo", "foo")
	checkNoMatch(t, `\Bfoo`, "", " foo")
}

func TestDot(t *testing.T) {
	checkMatch(t, "a.c", "", "abc", "abc")
	// Dot excludes line terminators unless the s flag is set.
	checkNoMatch(t, "a.c", "", "a\nc")
	checkMatch(t, "a.c", "s", "a\nc", "a\nc")
}

func TestGroupsAndCaptures(t *testing.T) {
	re, err := Compile(`(\d+)-(\d+)`, "")
	if err != nil {
		t.Fatal(err)
	}
	caps, err := re.MatchString("x 12-34 y", 0)
	if err != nil {
		t.Fatal(err)
	}
	if caps == nil {
		t.Fatal("expected a match")
	}
	if re.GroupCount() != 2 {
		t.Errorf("GroupCount() = %d, want 2", re.GroupCount())
	}
	// Slots are [whole, group1, group2] as start/end pairs.
	want := []int{2, 7, 2, 4, 5, 7}
	for i, w := range want {
		if caps[i] != w {
			t.Errorf("caps[%d] = %d, want %d (all: %v)", i, caps[i], w, caps)
		}
	}
}

func TestNonParticipatingGroupIsMinusOne(t *testing.T) {
	re, _ := Compile(`(a)|(b)`, "")
	caps, err := re.MatchString("b", 0)
	if err != nil {
		t.Fatal(err)
	}
	// The first group did not participate, so its slots stay -1 rather than
	// reporting an empty match.
	if caps[2] != -1 || caps[3] != -1 {
		t.Errorf("group 1 = [%d,%d], want [-1,-1]", caps[2], caps[3])
	}
	if caps[4] != 0 || caps[5] != 1 {
		t.Errorf("group 2 = [%d,%d], want [0,1]", caps[4], caps[5])
	}
}

func TestNamedGroups(t *testing.T) {
	re, err := Compile(`(?<year>\d{4})-(?<month>\d{2})`, "")
	if err != nil {
		t.Fatal(err)
	}
	names := re.GroupNames()
	if len(names) != 2 || len(names["year"]) != 1 || names["year"][0] != 1 ||
		len(names["month"]) != 1 || names["month"][0] != 2 {
		t.Errorf("group names = %v, want year:[1] month:[2]", names)
	}
	caps, err := re.MatchString("2024-03", 0)
	if err != nil || caps == nil {
		t.Fatalf("no match: %v", err)
	}
	if caps[2] != 0 || caps[3] != 4 {
		t.Errorf("year group = [%d,%d], want [0,4]", caps[2], caps[3])
	}
}

func TestNonCapturingGroup(t *testing.T) {
	re, _ := Compile(`(?:ab)+(c)`, "")
	if re.GroupCount() != 1 {
		t.Errorf("GroupCount() = %d, want 1", re.GroupCount())
	}
	checkMatch(t, `(?:ab)+c`, "", "ababc", "ababc")
}

func TestBackreferences(t *testing.T) {
	checkMatch(t, `(a)\1`, "", "aa", "aa")
	checkNoMatch(t, `(a)\1`, "", "ab")
	checkMatch(t, `(\w+)\s\1`, "", "hello hello", "hello hello")
	checkMatch(t, `(?<x>a)\k<x>`, "", "aa", "aa")
	// A backreference to a group that did not participate matches empty.
	checkMatch(t, `(?:(a)|b)\1c`, "", "bc", "bc")
	// Case folding applies to backreferences under the i flag.
	checkMatch(t, `(a)\1`, "i", "aA", "aA")
}

func TestIgnoreCase(t *testing.T) {
	checkMatch(t, "abc", "i", "ABC", "ABC")
	checkMatch(t, "[a-z]+", "i", "ABC", "ABC")
	checkMatch(t, "ÄÖÜ", "i", "äöü", "äöü")
	checkNoMatch(t, "abc", "", "ABC")
}

func TestLookahead(t *testing.T) {
	// A positive lookahead constrains without consuming.
	checkMatch(t, `foo(?=bar)`, "", "foobar", "foo")
	checkNoMatch(t, `foo(?=bar)`, "", "foobaz")
	checkMatch(t, `foo(?!bar)`, "", "foobaz", "foo")
	checkNoMatch(t, `foo(?!bar)`, "", "foobar")
	checkMatch(t, `\d+(?= dollars)`, "", "42 dollars", "42")
}

func TestLookbehind(t *testing.T) {
	checkMatch(t, `(?<=\$)\d+`, "", "$42", "42")
	checkNoMatch(t, `(?<=\$)\d+`, "", "#42")
	checkMatch(t, `(?<!\$)\d+`, "", "#42", "42")
	// A variable-length lookbehind is legal in JavaScript, unlike in many
	// other engines.
	checkMatch(t, `(?<=ab+)c`, "", "abbbc", "c")
}

func TestMatchFromOffset(t *testing.T) {
	re, _ := Compile("a", "")
	caps, err := re.MatchString("aaa", 1)
	if err != nil {
		t.Fatal(err)
	}
	if caps == nil || caps[0] != 1 {
		t.Errorf("match from offset 1 started at %v, want 1", caps)
	}
}

func TestSticky(t *testing.T) {
	re, _ := Compile("a", "y")
	// A sticky pattern is anchored at the start position and does not search.
	if caps, _ := re.MatchString("ba", 0); caps != nil {
		t.Error("a sticky pattern should not search forward")
	}
	if caps, _ := re.MatchString("ba", 1); caps == nil {
		t.Error("a sticky pattern should match at the exact position")
	}
}

func TestUnicodeFlag(t *testing.T) {
	// Without the u flag a surrogate pair is two characters, so . matches half
	// of one; with it the pair is a single character.
	checkMatch(t, ".", "u", "\U0001F600", "\U0001F600")
	if got, _ := find(t, ".", "", "\U0001F600"); len([]rune(got)) != 1 {
		// The half-match is a lone surrogate, which is one rune once decoded.
		t.Logf("without u, . matched %q", got)
	}
	checkMatch(t, `\u{1F600}`, "u", "\U0001F600", "\U0001F600")
	checkMatch(t, `[\u{1F600}]`, "u", "\U0001F600", "\U0001F600")
}

func TestUnicodePropertyEscapes(t *testing.T) {
	checkMatch(t, `\p{L}+`, "u", "abcДЕ1", "abcДЕ")
	checkMatch(t, `\p{Nd}+`, "u", "12a", "12")
	checkMatch(t, `\P{L}+`, "u", "123a", "123")
	checkMatch(t, `\p{Script=Greek}+`, "u", "αβγa", "αβγ")
}

func TestEscapes(t *testing.T) {
	tests := []struct{ pattern, subject, want string }{
		{`\n`, "\n", "\n"},
		{`\t`, "\t", "\t"},
		{`\x41`, "A", "A"},
		{`A`, "A", "A"},
		{`\.`, ".", "."},
		{`\\`, `\`, `\`},
		{`\$`, "$", "$"},
		{`\cA`, "\x01", "\x01"},
		{`a\/b`, "a/b", "a/b"},
	}
	for _, tt := range tests {
		checkMatch(t, tt.pattern, "", tt.subject, tt.want)
	}
}

func TestNestedQuantifiers(t *testing.T) {
	checkMatch(t, `(a+)+`, "", "aaa", "aaa")
	checkMatch(t, `(a*)*`, "", "aaa", "aaa")
	// A repetition whose body matches nothing must terminate rather than loop.
	checkMatch(t, `(a*)*`, "", "", "")
	checkMatch(t, `(?:)*`, "", "x", "")
	// The empty alternative fails the iteration's empty check, which backtracks
	// into the "a" alternative, so the loop does make progress.
	checkMatch(t, `(|a)*`, "", "aa", "aa")
}

func TestCatastrophicBacktrackingIsBounded(t *testing.T) {
	// This is the classic exponential case. The engine must give up rather
	// than hang, so that a hostile pattern cannot stall the host.
	re, err := Compile(`(a+)+b`, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = re.MatchString(strings.Repeat("a", 100), 0)
	if err == nil {
		t.Skip("the match completed; the engine found it without backtracking")
	}
	if !errors.Is(err, ErrComplexity) {
		t.Errorf("error = %v, want ErrComplexity", err)
	}
}

// TestBackreferencesChargeTheirLength pins that a backreference's comparison
// costs a step for each character it reads, in each matcher that has them:
// charged as one step, (a+)\1b against ten thousand a's ran 24 seconds before
// its budget ran out, where the budget is meant to stop a match in well under
// one. It goes by the characters that the pattern is known to read, and by no
// clock: a match is given up that reads more than the budget in few
// instructions, and a check is asked as often as what is read warrants, however
// many steps one instruction charges. The UTF-8 matcher has no backreferences,
// and is asked the same of a run that is given up character by character.
func TestBackreferencesChargeTheirLength(t *testing.T) {
	t.Parallel()
	re, err := Compile(`(a+)\1b`, "")
	if err != nil {
		t.Fatal(err)
	}
	re8, err := CompileUTF8(`(a+)b`, "")
	if err != nil {
		t.Fatal(err)
	}
	// From each place the group takes what is left, n characters, and gives them
	// up one by one; the backreference reads as many as the group has, where
	// twice as many are there.
	compared := func(n int) (read int) {
		for ; n > 0; n-- {
			half := n / 2
			read += half * (half + 1) / 2
		}
		return read
	}
	taken := func(n int) int { return n * (n + 1) / 2 }
	type match func(s string, check func() error) error
	for _, c := range []struct {
		name      string
		read      func(n int) int
		over, all int // the lengths of a subject that is given up, and of one that is read through
		match     match
	}{
		{"utf16", compared, 1500, 600, func(s string, check func() error) error {
			units := make([]uint16, len(s))
			for i := range s {
				units[i] = uint16(s[i])
			}
			_, err := re.MatchChecked(units, 0, check)
			return err
		}},
		{"ascii", compared, 1500, 600, func(s string, check func() error) error {
			_, err := re.MatchASCIIInto(nil, s, 0, check)
			return err
		}},
		{"ascii lent", compared, 1500, 600, func(s string, check func() error) error {
			_, err := re.MatchASCIICheckedInto(nil, s, 0, check)
			return err
		}},
		{"utf8", taken, 15000, 3000, func(s string, check func() error) error {
			_, err := re8.MatchUTF8Into(nil, s, 0, check)
			return err
		}},
	} {
		if read := c.read(c.over); read <= maxSteps {
			t.Fatalf("%s: %d characters are read, want more than the budget", c.name, read)
		}
		if err := c.match(strings.Repeat("a", c.over), nil); !errors.Is(err, ErrComplexity) {
			t.Errorf("%s: %v, want ErrComplexity", c.name, err)
		}
		// With a check there is no budget. The next question is due a whole
		// interval after the last was asked, which one instruction may be late by.
		calls := 0
		if err := c.match(strings.Repeat("a", c.all), func() error { calls++; return nil }); err != nil {
			t.Errorf("%s with a check: %v", c.name, err)
		}
		if want := c.read(c.all) / (checkInterval + c.all); calls < want {
			t.Errorf("%s: the check was asked %d times while %d characters were read, want %d at least", c.name, calls, c.read(c.all), want)
		}
		stop := errors.New("stop")
		if err := c.match(strings.Repeat("a", c.all), func() error { return stop }); !errors.Is(err, stop) {
			t.Errorf("%s with a check that stops: %v, want the check's error", c.name, err)
		}
	}
}

// A matcher from a pool asks a match's check from that match's first steps
// on, whatever the match before it spent: the mark of when to ask next,
// left where the last match had taken it, had put the first question of
// the next one off by as many steps.
func TestPooledMatcherAsksItsCheck(t *testing.T) {
	// Serial: the pools are the process's, and a collection empties them.
	re, err := Compile(`(a+)b`, "")
	if err != nil {
		t.Fatal(err)
	}
	re8, err := CompileUTF8(`(a+)b`, "")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Repeat("a", 2000)
	for name, match := range map[string]func(check func() error) error{
		"ascii": func(check func() error) error { _, err := re.MatchASCIIInto(nil, s, 0, check); return err },
		"utf8":  func(check func() error) error { _, err := re8.MatchUTF8Into(nil, s, 0, check); return err },
	} {
		first := 0
		for i := range 8 {
			calls := 0
			if err := match(func() error { calls++; return nil }); err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				first = calls
			}
			if calls == 0 || calls != first {
				t.Errorf("%s: match %d asked its check %d times, the first %d", name, i, calls, first)
			}
		}
	}
}

// The step budget is what one match may spend, not what a pattern may spend in
// its lifetime: the matcher is lent out again for every match, and a pattern
// used enough times would otherwise be refused for the rest of the program.
func TestBudgetIsPerMatch(t *testing.T) {
	re, err := Compile(`(a+)+b`, "")
	if err != nil {
		t.Fatal(err)
	}
	// One attempt that spends the whole budget.
	if _, err := re.MatchString(strings.Repeat("a", 100), 0); !errors.Is(err, ErrComplexity) {
		t.Skipf("the match completed with %v; the engine found it without backtracking", err)
	}
	// The next one starts again with a budget of its own.
	caps, err := re.MatchString("aab", 0)
	if err != nil {
		t.Fatalf("the match after an exhausted one: %v", err)
	}
	if caps == nil {
		t.Fatal("the match after an exhausted one found nothing")
	}
}

func TestSyntaxErrors(t *testing.T) {
	for _, pattern := range []string{
		"(", "[", "a{2,1}", `\`, "(?<", "a**",
	} {
		if _, err := Compile(pattern, ""); err == nil {
			t.Errorf("/%s/ compiled, want a syntax error", pattern)
		}
	}
	// A flag that does not exist, and a duplicate one.
	if _, err := Compile("a", "q"); err == nil {
		t.Error("an unknown flag should be rejected")
	}
	if _, err := Compile("a", "gg"); err == nil {
		t.Error("a duplicate flag should be rejected")
	}
}

// TestClassSetEarlyErrors pins two of a v-mode class's early errors, as
// Node has them. A range is an operand of a union alone: the operands of &&
// and -- are characters, strings and nested classes, so that [a-z&&b] is a
// syntax error while [[a-z]&&b] and [a-z[b]] are classes. And a negated class
// may not be written with what may denote a string (MayContainStrings),
// whatever the operations leave of it: a difference may if its first
// operand may, an intersection if both do.
func TestClassSetEarlyErrors(t *testing.T) {
	for _, tt := range []struct{ pattern, flags string }{
		{`[a-z&&b]`, "v"}, {`[b&&a-z]`, "v"}, {`[a-z--b]`, "v"}, {`[b--a-z]`, "v"},
		{`[b--c--a-z]`, "v"}, {`[[b]&&c&&a-z]`, "v"},
		{`[^\q{AB}--\q{AB}]`, "v"}, {`[^[\q{AB}--\q{AB}]]`, "v"}, {`[^[^\q{AB}--\q{AB}]]`, "v"},
		{`[^\q{AB|c}--\q{ab}]`, "iv"}, {`[^\p{RGI_Emoji}--\p{RGI_Emoji}]`, "v"}, {`[^\q{}]`, "v"},
		{`[^a\q{}]`, "v"},
	} {
		_, err := Compile(tt.pattern, tt.flags)
		var se *SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("/%s/%s: %v, want a syntax error", tt.pattern, tt.flags, err)
		}
	}
	for _, pattern := range []string{
		`[[a-z]&&b]`, `[b--[a-z]]`, `[a-z[b]]`, `[a-zb-c]`, `[a&&b]`,
		`[^\q{AB}&&a]`, `[^[\q{AB}&&a]]`, `[^\q{a|b}]`, `[^\p{RGI_Emoji}&&a]`, `[^a&&\q{AB}]`,
	} {
		if _, err := Compile(pattern, "v"); err != nil {
			t.Errorf("/%s/v: %v", pattern, err)
		}
	}
}

func TestLoneSurrogateInSubject(t *testing.T) {
	// A pattern must be able to match a lone surrogate, since a JavaScript
	// string may contain one.
	re, err := Compile(".", "")
	if err != nil {
		t.Fatal(err)
	}
	units := []uint16{0xD83D}
	caps, err := re.Match(units, 0)
	if err != nil {
		t.Fatal(err)
	}
	if caps == nil || caps[0] != 0 || caps[1] != 1 {
		t.Errorf("matching a lone surrogate gave %v, want [0 1]", caps)
	}
}

func BenchmarkSimpleLiteral(b *testing.B) {
	re, _ := Compile("hello", "")
	subject := wtf8.ToUTF16(strings.Repeat("x", 200) + "hello")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := re.Match(subject, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCharClass(b *testing.B) {
	re, _ := Compile(`[a-z]+[0-9]+`, "")
	subject := wtf8.ToUTF16("abcdefghij0123456789")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := re.Match(subject, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCaptureGroups(b *testing.B) {
	re, _ := Compile(`(\w+)@(\w+)\.(\w+)`, "")
	subject := wtf8.ToUTF16("contact: someone@example.com")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := re.Match(subject, 0); err != nil {
			b.Fatal(err)
		}
	}
}

// A property of strings denotes sequences rather than code points, which is the
// thing the v flag adds: the set of emoji a platform should render cannot be
// written as a character class at all.
func TestUnicodeStringProperties(t *testing.T) {
	cases := []struct {
		pattern, flags, input string
		want                  bool
	}{
		{`^\p{RGI_Emoji}+$`, "v", "\U0001F1E6\U0001F1E8", true},
		{`^\p{Basic_Emoji}+$`, "v", "\U0001F004", true},
		{`^\p{Emoji_Keycap_Sequence}+$`, "v", "1️⃣", true},
		{`^\p{Emoji_Keycap_Sequence}+$`, "v", "1️", false},
		{`^\p{RGI_Emoji_Flag_Sequence}+$`, "v", "\U0001F1E6\U0001F1E8", true},
		{`^\p{RGI_Emoji_ZWJ_Sequence}+$`, "v",
			"\U0001F468‍\U0001F469‍\U0001F467", true},
		// RGI_Emoji is the union of the others, assembled rather than stored.
		{`^\p{RGI_Emoji}+$`, "v", "1️⃣", true},
		{`^\p{RGI_Emoji}+$`, "v", "a", false},

		// One inside a class takes part in the set operations.
		{`^[\p{RGI_Emoji}]+$`, "v", "\U0001F1E6\U0001F1E8", true},
		{`^[\p{Basic_Emoji}--\q{\u{1F004}}]+$`, "v", "\U0001F004", false},
		{`^[\p{RGI_Emoji}&&\p{Basic_Emoji}]+$`, "v", "\U0001F004", true},
		{`^[\q{a}\p{Basic_Emoji}]+$`, "v", "a", true},
	}
	for _, tc := range cases {
		re, err := Compile(tc.pattern, tc.flags)
		if err != nil {
			t.Errorf("/%s/%s: %v", tc.pattern, tc.flags, err)
			continue
		}
		m, err := re.MatchString(tc.input, 0)
		if err != nil {
			t.Errorf("/%s/%s: %v", tc.pattern, tc.flags, err)
			continue
		}
		if got := m != nil; got != tc.want {
			t.Errorf("/%s/%s matched %q: got %v, want %v",
				tc.pattern, tc.flags, tc.input, got, tc.want)
		}
	}

	bad := []struct{ pattern, flags string }{
		// It needs the v flag, since u has nothing that can match two
		// characters.
		{`\p{RGI_Emoji}`, "u"},
		// There is no sensible "every string but these".
		{`\P{RGI_Emoji}`, "v"},
		{`[^\p{RGI_Emoji}]`, "v"},
		// And a range endpoint has to be one character.
		{`[a-\p{RGI_Emoji}]`, "v"},
	}
	for _, tc := range bad {
		if _, err := Compile(tc.pattern, tc.flags); err == nil {
			t.Errorf("/%s/%s: accepted, want a syntax error", tc.pattern, tc.flags)
		}
	}
}

// The property tables are keyed by every spelling the language allows, so a
// name outside them is not a property escape at all.
func TestUnicodePropertyNames(t *testing.T) {
	for _, name := range []string{
		"General_Category=Lu", "gc=Lu", "Lu", "Lowercase_Letter",
		"Script=Latin", "Script=Latn", "sc=Latn", "scx=Adlm",
		"Script_Extensions=Adlam", "ASCII", "Any", "Assigned", "White_Space",
	} {
		if _, ok := unicodeClass(name, false); !ok {
			t.Errorf("\\p{%s} should be a property", name)
		}
	}
	for _, name := range []string{
		// Properties that exist in Unicode but that the language does not
		// admit, because they are defined only to derive others.
		"Other_Alphabetic", "Full_Composition_Exclusion", "Expands_On_NFC",
		"Grapheme_Link", "Hyphen", "Prepended_Concatenation_Mark",
		// Properties no engine is asked to carry.
		"Line_Break", "Block=Adlam",
		// A bare script, which has to be written Script=Latin.
		"Latin", "Adlam",
		// Spelled loosely, which is deliberately not matched loosely.
		"ascii", "lu", "General_category=Lu",
		// A binary property given a value.
		"ASCII=Y", "ASCII=Yes",
		// A non-binary property given none.
		"General_Category", "Script", "Script_Extensions",
		"", "=", "=Latin",
	} {
		if _, ok := unicodeClass(name, false); ok {
			t.Errorf("\\p{%s} should not be a property", name)
		}
	}
}

// TestCountedEmptyIteration pins that an iteration of a counted quantifier
// past its minimum that matches nothing is no iteration, as for * and +: the
// counted form never checked, so the empty alternative ran as a last
// iteration and overwrote the group (KI-39). The answers are V8's.
func TestCountedEmptyIteration(t *testing.T) {
	for _, tt := range []struct{ pattern, subject, want string }{
		{"(a|){0,2}b", "ab", "a"},
		{"(a|){1,3}b", "aab", "a"},
		{"(a?){0,5}x", "aax", "a"},
		{"(a|){1,3}?b", "ab", "a"},
		// A required iteration may match nothing.
		{"(a*){2}", "aa", ""},
		{"(a|b|){3}c", "abc", ""},
	} {
		re, err := Compile(tt.pattern, "")
		if err != nil {
			t.Fatal(err)
		}
		caps, err := re.MatchString(tt.subject, 0)
		if err != nil || caps == nil {
			t.Fatalf("/%s/ on %q: %v, %v", tt.pattern, tt.subject, caps, err)
		}
		units := wtf8.ToUTF16(tt.subject)
		if got := wtf8.FromUTF16(units[caps[2]:caps[3]]); got != tt.want {
			t.Errorf("/%s/ on %q: group %q, want %q", tt.pattern, tt.subject, got, tt.want)
		}
	}
}

// Compare single ranges with the ASCII bitmap and a Unicode property.
func BenchmarkClassRun(b *testing.B) {
	for _, tc := range []struct{ name, pattern, flags, text string }{
		{"ASCII", "[a-z]+", "", "azmb"},
		{"BMP", "[α-ω]+", "", "αβγω"},
		{"Negated", "[^0-9]+", "", "世界λπ"},
		{"Astral", "[😀-🙏]+", "u", "😀😄🙏"},
		{"Fold", "[α-ω]+", "iu", "ΑβΓω"},
		{"Property", "\\p{L}+", "u", "世界λπ"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			re, err := Compile(tc.pattern, tc.flags)
			if err != nil {
				b.Fatal(err)
			}
			s := wtf8.ToUTF16(strings.Repeat(tc.text, 64) + "0")
			var dst [2]int
			b.ReportAllocs()
			for b.Loop() {
				m, err := re.MatchCheckedInto(dst[:], s, 0, nil)
				if err != nil || len(m) != 2 || m[0] != 0 || m[1] != len(s)-1 {
					b.Fatal(m, err)
				}
			}
		})
	}
}
