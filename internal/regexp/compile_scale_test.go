package regexp

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// TestGroupNamesShareOnlyAcrossAlternatives pins when two groups may share a
// name -- only where no match can take part in both -- as V8 decides it, now
// that the decision walks a trie of the groups' places rather than comparing
// each with every other.
func TestGroupNamesShareOnlyAcrossAlternatives(t *testing.T) {
	for src, ok := range map[string]bool{
		`(?<a>x)(?<a>y)`:                     false,
		`(?<a>x)|(?<a>y)`:                    true,
		`((?<a>x)|(?<a>y))`:                  true,
		`(?<a>x)|((?<a>y)(?<a>z))`:           false,
		`(?:(?<a>x)|y)(?<a>z)`:               false,
		`(?<a>(?<a>x)|y)`:                    false,
		`(?:(?<a>x)|(?<a>y))|(?<a>z)`:        true,
		`(?:(?<a>x)|(?<a>y))(?<b>z)|(?<b>w)`: true,
		`((?<a>x))|((?<a>y))`:                true,
		`(?<a>x)|(?:(?<a>y)|(?<a>z))`:        true,
	} {
		if _, err := Compile(src, ""); (err == nil) != ok {
			t.Errorf("%s: err = %v, want allowed %v", src, err, ok)
		}
	}
}

// TestCompilingIsLinear pins that compiling does not slow down by the square
// of a pattern's nesting or of its groups sharing a name: a hundred thousand
// nested groups took minutes (KI-16).
func TestCompilingIsLinear(t *testing.T) {
	for name, src := range map[string]string{
		"nested":      strings.Repeat("(", 100000) + strings.Repeat(")", 100000),
		"non-capture": strings.Repeat("(?:", 100000) + strings.Repeat(")", 100000),
		"shared name": strings.TrimSuffix(strings.Repeat("(?<a>x)|", 30000), "|"),
	} {
		start := time.Now()
		if _, err := Compile(src, ""); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("%s took %v", name, d)
		}
	}
}

// TestNestingIsBounded pins maxNesting: groups, lookarounds and v-mode
// classes nest a hundred thousand deep and no deeper, past which the
// pattern is a SyntaxError. Eight million nested groups overflowed the Go
// stack, which ends the process: a pattern could kill its host.
func TestNestingIsBounded(t *testing.T) {
	nested := func(open, close string, n int) string {
		return strings.Repeat(open, n) + "a" + strings.Repeat(close, n)
	}
	for _, tc := range []struct{ open, close, flags string }{
		{"(", ")", ""},
		{"(?:", ")", ""},
		{"(?=", ")", ""},
		{"[", "]", "v"},
	} {
		if _, err := Compile(nested(tc.open, tc.close, maxNesting), tc.flags); err != nil {
			t.Errorf("%s nested %d deep: %v", tc.open, maxNesting, err)
		}
		for _, n := range []int{maxNesting + 1, 8_000_000} {
			_, err := Compile(nested(tc.open, tc.close, n), tc.flags)
			var se *SyntaxError
			if !errors.As(err, &se) || !strings.Contains(se.Msg, "nests too deeply") {
				t.Errorf("%s nested %d deep: %v, want nests too deeply", tc.open, n, err)
			}
		}
	}
}

// TestRepeatsCompileTheirBodyOnce pins that a repeat has its body in the
// program once, whatever its bounds and whatever the body can match: the
// program grows as the pattern's text does.
func TestRepeatsCompileTheirBodyOnce(t *testing.T) {
	t.Parallel()
	for _, open := range []string{"(", "(?:", "(?:|", "(b|"} {
		for _, q := range []string{"*", "+", "?", "{2}", "{2,}", "{0,2}", "{1,2}", "{2,3}"} {
			for _, lazy := range []string{"", "?"} {
				size := func(depth int) int {
					re, err := Compile(strings.Repeat(open, depth)+"a*"+strings.Repeat(")"+q+lazy, depth), "")
					if err != nil {
						t.Fatal(err)
					}
					return len(re.core.prog.code)
				}
				// Each level adds the same.
				one := size(2) - size(1)
				for _, depth := range []int{4, 8, 12} {
					if got, want := size(depth), size(1)+(depth-1)*one; got != want {
						t.Errorf("%s...)%s%s, %d deep: %d instructions, want %d", open, q, lazy, depth, got, want)
						break
					}
				}
			}
		}
	}
}

// TestWhatARepeatHoldsIsWorkedOutOnce counts how often what the repeats and
// alternations around a node ask of it is worked out: once each, whatever
// stands around it.
func TestWhatARepeatHoldsIsWorkedOutOnce(t *testing.T) {
	t.Parallel()
	const deep = 1000
	for _, q := range []string{")*", ")+", "|b)?", "){2,}"} {
		tree, _, _, err := parse(strings.Repeat("(", deep)+"a*"+strings.Repeat(q, deep), 0, false)
		if err != nil {
			t.Fatal(err)
		}
		compileNode(tree, 0)
		nodes, worked := 0, 0
		for n := tree; n != nil; {
			var facts *nodeFacts
			switch of := n.(type) {
			case nodeRepeat:
				facts, n = of.facts, of.item
			case nodeAlt:
				facts, n = of.facts, of.alts[0]
			case nodeGroup:
				n = of.item
			default:
				n = nil
			}
			if facts == nil {
				continue
			}
			nodes++
			worked += int(facts.worked)
			if facts.worked > 4 { // whether it is empty, its groups, and its first by either case
				t.Fatalf("%s: what node %d holds was worked out %d times", q, nodes, facts.worked)
			}
		}
		if nodes <= deep || worked < deep {
			t.Errorf("%s: %d nodes, what they hold worked out %d times in all", q, nodes, worked)
		}
	}
}

// TestRequiredIterationsMayMatchNothing pins what tells a quantifier's
// required iterations from those past them: a required one may match nothing,
// and sets its groups so; one past them that matches nothing is none, and
// what its groups were is put back.
func TestRequiredIterationsMayMatchNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		src, in string
		want    []int
	}{
		{`(a|)+`, "aa", []int{0, 2, 1, 2}},
		{`(a|)+?`, "aa", []int{0, 1, 0, 1}},
		{`(a|)+?$`, "aa", []int{0, 2, 1, 2}},
		{`(a|)+b`, "aab", []int{0, 3, 1, 2}},
		{`(|a)+`, "aa", []int{0, 2, 1, 2}},
		{`(|a)+b`, "aab", []int{0, 3, 1, 2}},
		{`(a*)+`, "b", []int{0, 0, 0, 0}},
		{`(a*)+c`, "aabc", []int{3, 4, 3, 3}},
		{`(a*)b\1+`, "b", []int{0, 1, 0, 0}},
		{`(a|){2,}`, "a", []int{0, 1, 1, 1}},
		{`(a|){2,}`, "aaa", []int{0, 3, 2, 3}},
		{`(a|){2,}?b`, "aab", []int{0, 3, 1, 2}},
		{`(a|){3,}b`, "ab", []int{0, 2, 1, 1}},
		{`(|a){2,}`, "aaa", []int{0, 3, 2, 3}},
		{`(|a){2,}b`, "aaab", []int{0, 4, 2, 3}},
		{`(a|){1,2}b`, "ab", []int{0, 2, 0, 1}},
		{`(a|){2,3}b`, "aab", []int{0, 3, 1, 2}},
		{`(a|){2,3}b`, "aaaab", []int{1, 5, 3, 4}},
		{`(|a){2,3}?b`, "aaab", []int{0, 4, 2, 3}},
		{`(a|){2}`, "a", []int{0, 1, 1, 1}},
		{`(?:(a)|(b)|){2,}`, "ab", []int{0, 2, -1, -1, 1, 2}},
		{`(?:(a)|(b)|){2,}c`, "abac", []int{0, 4, 2, 3, -1, -1}},
		{`(?:(a*)(b*)){2,}`, "abb", []int{0, 3, 3, 3, 3, 3}},
		{`((a|)+x|){2,}y`, "axaxy", []int{0, 5, 2, 4, 2, 3}},
		{`(?:(?=(a))|){2,}a`, "a", []int{0, 1, 0, 1}},
		{`(?:(?=(a)))+a`, "a", []int{0, 1, 0, 1}},
		{`(?:(a)|\b)+`, "ab", []int{0, 1, 0, 1}},
		{`(?<=(a|)+)b`, "aab", []int{2, 3, 0, 1}},
		{`(?<=(a|){2,})b`, "aab", []int{2, 3, 0, 1}},
		{`((a*)+b)+`, "aabab", []int{0, 5, 3, 5, 3, 4}},
		{`(((a|)+|b)+c){2,}`, "acbc", []int{0, 4, 2, 4, 2, 3, -1, -1}},
	} {
		for _, prefix := range []string{"", "\u4e00"} {
			re, err := Compile(tc.src, "")
			if err != nil {
				t.Fatal(err)
			}
			want := slices.Clone(tc.want)
			for i := range want {
				if want[i] >= 0 {
					want[i] += len([]rune(prefix))
				}
			}
			for range 4 { // the last ones by native code, where there is some
				got, err := re.MatchChecked(utf16.Encode([]rune(prefix+tc.in)), len([]rune(prefix)), nil)
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("/%s/ on %q: %v, %v, want %v", tc.src, prefix+tc.in, got, err, want)
				}
				if prefix != "" {
					continue
				}
				if got, err := re.MatchASCIIInto(nil, tc.in, 0, nil); err != nil || !slices.Equal(got, want) {
					t.Errorf("/%s/ on the bytes %q: %v, %v, want %v", tc.src, tc.in, got, err, want)
				}
			}
		}
	}
}

// TestIterationsBeginWithTheirGroupsUnset pins that an iteration, a required
// one or one past them, begins with no group of the body's set: what an
// earlier one captured does not show in the match.
func TestIterationsBeginWithTheirGroupsUnset(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		src, in string
		want    []int
	}{
		{`(?:(a)|b|){1,2}`, "ab", []int{0, 2, -1, -1}},
		{`(?:(a)|b|)+`, "ab", []int{0, 2, -1, -1}},
		{`(?:(a)|b|)*`, "ab", []int{0, 2, -1, -1}},
		{`(?:(a)|b|){2}`, "ab", []int{0, 2, -1, -1}},
		{`(?:(a)|b|){2,}`, "aab", []int{0, 3, -1, -1}},
		{`(?:(a)|b|){2,3}`, "aab", []int{0, 3, -1, -1}},
		{`(?:(a)|b|){1,2}?c`, "abc", []int{0, 3, -1, -1}},
		{`(?:(a)|(b)|){1,3}`, "aba", []int{0, 3, 2, 3, -1, -1}},
		{`(?:(a)|(b)|){1,2}c`, "abc", []int{0, 3, -1, -1, 1, 2}},
		{`(?:(?<x>a)|b|){1,2}`, "ab", []int{0, 2, -1, -1}},
		{`(?<=(?:(a)|b|){1,2})c`, "bac", []int{2, 3, -1, -1}},
	} {
		re, err := Compile(tc.src, "")
		if err != nil {
			t.Fatal(err)
		}
		for range 4 { // the last ones by native code, where there is some
			if got, err := re.SearchCheckedInto(nil, utf16.Encode([]rune(tc.in)), 0, nil); err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("/%s/ on %q: %v, %v, want %v", tc.src, tc.in, got, err, tc.want)
			}
			if got, err := re.SearchASCIICheckedInto(nil, tc.in, 0, nil); err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("/%s/ on the bytes %q: %v, %v, want %v", tc.src, tc.in, got, err, tc.want)
			}
		}
	}
}
