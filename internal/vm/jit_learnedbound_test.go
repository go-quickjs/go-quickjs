//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// TestJITLearnedExemptBounded holds each of learnedExempt's guards, which
// may stay at a site built generic, to what its reason says ends its
// deoptimizations, by count: a function meets more and more of what its
// guard fails for, and its deoptimizations, counted at its sites
// (jitLearned's siteDeopts), stop at a bound -- before a site reaches the
// top of its ladder (jitSiteDeopts), none past it (topDeopts) -- however
// much more it meets: a property site, fed or not, jitPropertyCases, a
// shape each, then megamorphic; a BigInt operator one; a branch none, of
// any value. Each answer is the interpreter's.
func TestJITLearnedExemptBounded(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// shapes is a list of n objects of shapes of their own, each with x,
	// from the kth on.
	shapes := func(k, n int) string {
		var b strings.Builder
		b.WriteString("[")
		for i := k; i < k+n; i++ {
			fmt.Fprintf(&b, "{p%d: %d, x: %d},", i, i, i)
		}
		b.WriteString("]")
		return b.String()
	}
	// one is a round of call, a format of a list, for each shape from k
	// on, one at a time: each a shape the code was not compiled for.
	one := func(call string, k, n int) []string {
		var rounds []string
		for i := k; i < k+n; i++ {
			rounds = append(rounds, fmt.Sprintf(call, shapes(i, 1)))
		}
		return rounds
	}
	cases := []struct {
		name, setup string
		// rounds are run in turn, each many times: the first teaches the
		// sites, the rest meet more of what fails, a property site a shape
		// at a time.
		rounds []string
		fn     string
		// least and bound are how many deoptimizations the rounds must
		// have counted: at least least, so that the guard was met at a site
		// built generic, and at most bound.
		least, bound int
	}{
		{
			// A branch decides every value (OpTruth): once built so, no kind
			// of value fails it.
			"truth", `function br(xs) { let s = 0; for (let i = 0; i < xs.length; i++) { if (xs[i]) s++ } return s }`,
			[]string{"br([1, 2, 0, 3])", "br([1, 'a', '', null, undefined, {}, [], NaN, -0, 1n, 0n, true])", "br([Symbol(), 2.5, -1, 'b', [1], () => 1, new Map(), false])"},
			"br", 0, 1,
		},
		{
			// A property site's cases (OpPropRead and the rest): each failure
			// adds a shape; past jitPropertyCases the site is megamorphic, its
			// guards leaving to Go.
			"cases", `function rd(os) { let s = 0; for (let i = 0; i < os.length; i++) s += os[i].x; return s }`,
			one("rd(%s)", 0, 16),
			"rd", 2, jitPropertyCases,
		},
		{
			// A property site of no feedback, compiled at the function's first
			// call, before the read ran: its failure gives it a shape or a
			// mark.
			"unfed", `function nf(os) { let s = 0; for (let i = 0; i < os.length; i++) s += os[i].x; return s }`,
			one("nf(%s)", 0, 16),
			"nf", 2, jitPropertyCases,
		},
		{
			// A BigInt operator made on its low bits: a failure marks the
			// operator, made on its low bits no more.
			"bigint", `function bg(a, b, n) { let s = 0n; for (let i = 0; i < n; i++) s += a * b; return s }`,
			[]string{"bg(3n, 5n, 50)", "bg(2n ** 70n, 3n, 50)", "bg(-(2n ** 200n), 2n ** 90n, 50)"},
			"bg", 1, 1, // the one failure that marks the operator
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			both := jitBothForTest(t, c.setup)
			r := both.jit
			if c.name == "unfed" {
				// Compiled at the first call, before the read runs.
				r.jitCallThreshold, r.jitICThreshold = 1, 1
				r.jitStress = jitStressConfig{threshold: true}
			}
			total := func() int {
				l := regLifeNamedForTest(r, c.fn)
				if l == nil {
					return 0
				}
				n := 0
				for _, d := range l.siteDeopts {
					n += int(d.n)
				}
				return n
			}
			var after []int
			for _, round := range c.rounds {
				for range 40 {
					both.agree(t, round)
				}
				after = append(after, total())
			}
			if e := regEntryNamedForTest(r, c.fn); e == nil || e.life == nil || e.life.ssaStats.entries == 0 {
				t.Fatalf("%s has no code it runs: %+v", c.fn, e)
			}
			last := after[len(after)-1]
			t.Logf("%s's deoptimizations counted after each round: %v", c.fn, after)
			if last < c.least || last > c.bound || r.jit.topDeopts != 0 || after[len(after)-1] != after[len(after)-2] {
				t.Errorf("%s deoptimized %v times by round, %d to %d and none in the last; %d past a site's top", c.fn, after, c.least, c.bound, r.jit.topDeopts)
			}
		})
	}
}
