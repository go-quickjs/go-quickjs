//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitFreqBothForTest is jitBothForTest with the JIT's own thresholds, so
// that the existing tiers run, and count, a function's calls while it
// warms, as in ordinary use; pick is not inlined, so that its own code is
// compiled from its counts.
func jitFreqBothForTest(t *testing.T, setup string) jitBoth {
	t.Helper()
	runtime.GC()
	holdCollector(t)
	jitNoInlineForTest(t, "pick")
	both := jitBothForTest(t, setup)
	jitDefaultsForTest(both.jit)
	return both
}

// jitInlinesForTest is how many times the last compile of the function
// name inlined the closure of each of srcs, the global expressions.
func jitInlinesForTest(t *testing.T, r *Runtime, inlined map[string][]uintptr, name string, srcs ...string) []int {
	t.Helper()
	var n []int
	for _, src := range srcs {
		n = append(n, jitCountForTest(inlined[name], jitClosureForTest(t, r, src)))
	}
	return n
}

// A call made less often than V8's min_inlining_frequency (0.05, as V8
// runs) for each invocation of the function compiled, as the existing
// tiers counted it while the function warmed, is not inlined, whatever its
// size, and one made more often is: pick calls hot at each of its
// invocations and cold, as long, once in a hundred; little, of four
// instructions, once in twenty-five.
// Each answer is the interpreter's.
func TestJITInlinesFrequentCalls(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitNativeCountsForTest(t)
	inlined := jitInlinedForTest(t)
	both := jitFreqBothForTest(t, `
		function hot(o) { return (o.x + 3) * (o.y - 3) + (o.x ^ o.y) - (o.y | 3) * o.x }
		function cold(o) { return (o.y + 3) * (o.x - 3) + (o.y ^ o.x) - (o.x | 3) * o.y }
		function little(o) { let t = o.x; return t }
		function pick(o, i) {
			let s = hot(o)
			if (i % 100 === 99) s += cold(o)
			if (i % 25 === 24) s += little(o)
			return s
		}
		function drive(n, o) { let s = 0; for (let i = 0; i < n; i++) s = (s + pick(o, i)) | 0; return s }
		var p = {x: 5, y: 9}`)
	both.agree(t, `drive(2000, p)`, `drive(500, p)`)
	r := both.jit
	if ok, runs := jitCountedForTest(r, "pick"); !ok || runs < 100 {
		t.Fatalf("pick has no code compiled from its counts: code %v, %d runs counted", ok, runs)
	}
	if got := jitInlinesForTest(t, r, inlined, "pick", `hot`, `cold`, `little`); got[0] != 1 || got[1] != 0 || got[2] != 0 {
		t.Errorf("pick inlines hot, cold and little %v times, want 1, 0, 0", got)
	}
}

// Inlining's budget goes to the calls that save the most for it, as V8's
// JSInliningHeuristic takes its candidates by frequency over size: pick's
// five calls of callees of 207 bytes (ssa's inlineSize), four of which the
// budget (920, each with a fifth to spare) holds, are made once at each
// invocation but b0's, the first, made one in four; it is the one not
// inlined. In the order of their PCs, b0 had been.
func TestJITInlinesByFrequency(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitNativeCountsForTest(t)
	inlined := jitInlinedForTest(t)
	body := `return ((o.a + o.b * 3 - o.c) * (o.b - o.a) + (o.c ^ o.a) - (o.a | o.c) * o.b + (o.c - o.b)) ^ ((o.b + o.c * 5 - o.a) * (o.c - o.b) + (o.a ^ o.b) - (o.b | o.a) * o.c)`
	both := jitFreqBothForTest(t, `
		function b0(o) { `+body+` }
		function b1(o) { `+body+` }
		function b2(o) { `+body+` }
		function b3(o) { `+body+` }
		function b4(o) { `+body+` }
		function pick(o, i) {
			let s = 0
			if (i % 4 === 0) s += b0(o)
			s += b1(o) + b2(o) + b3(o) + b4(o)
			return s | 0
		}
		function drive(n, o) { let s = 0; for (let i = 0; i < n; i++) s = (s + pick(o, i)) | 0; return s }
		var p = {a: 3, b: 2, c: 7}`)
	both.agree(t, `drive(2000, p)`, `drive(500, p)`)
	r := both.jit
	if n := jitInlineSizeForTest(r, jitGlobalClosure(r, "b0")); n*42 > ssa.MaxInlineTotal*10 || n*52 <= ssa.MaxInlineTotal*10 {
		t.Fatalf("b0 is %d bytes: want four, not five, within the budget", n)
	}
	if got := jitInlinesForTest(t, r, inlined, "pick", `b0`, `b1`, `b2`, `b3`, `b4`); got[0] != 0 || got[1] != 1 || got[2] != 1 || got[3] != 1 || got[4] != 1 {
		t.Errorf("pick inlines b0 to b4 %v times, want 0, 1, 1, 1, 1", got)
	}
}

// A call inside a callee inlined is inlined only where it is made often
// enough for each invocation of the root, its frequency in the callee
// times the callee's, as V8 scales an inlinee's call frequencies; else it
// is made natively from the callee's frame. mid, whose calls the existing
// tiers counted over its own budget, calls leaf at one in fifty of its
// invocations: pick, calling mid at three in ten, inlines mid and calls
// leaf, made 0.006 times one of pick's, below V8's minimum -- inlined
// with it while an inlined frame made no calls; calling mid at one in
// twenty-five, it inlines neither. pick has a loop, so that Go enters its
// code. Each answer is the interpreter's.
func TestJITInlinesCalleesColdCalls(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitNativeCountsForTest(t)
	inlined := jitInlinedForTest(t)
	setup := func(often string) string {
		return `
		function leaf(o) { let t = (o.x * 3 + o.y) | 0; return t }
		function mid(o, i) { let s = o.x + 1; if (i % 50 === 0) s += leaf(o); return s }
		function pick(o, i) { let s = o.y; for (let j = 0; j < 2; j++) s = (s * 3 + j) | 0; if (` + often + `) s += mid(o, i); return s }
		function drive(n, o) { with (o) {} let s = 0; for (let i = 0; i < n; i++) s = (s + pick(o, i)) | 0; return s }
		function warm(n, o) { with (o) {} let s = 0; for (let i = 0; i < n; i++) s = (s + mid(o, i)) | 0; return s }
		var p = {x: 5, y: 9}`
	}
	for _, c := range []struct {
		often     string
		mid, leaf int
	}{{`i % 10 >= 7`, 1, 0}, {`i % 25 === 24`, 0, 0}} {
		both := jitFreqBothForTest(t, setup(c.often))
		// mid's own budget spent in warm, and pick's in drive, which the
		// JIT does not compile (with): their calls counted, neither
		// compiled for a native caller before.
		both.agree(t, `warm(1000, p)`, `drive(3000, p)`, `drive(500, p)`)
		r := both.jit
		ok, _ := jitCountedForTest(r, "pick")
		_, midRuns := jitCountedForTest(r, "mid")
		if !ok || midRuns < uint64(jitCountsEnough) {
			t.Fatalf("%s: pick has no code, or mid too few counts: code %v, %d runs of mid counted", c.often, ok, midRuns)
		}
		if got := jitInlinesForTest(t, r, inlined, "pick", `mid`, `leaf`); got[0] != c.mid || got[1] != c.leaf {
			t.Errorf("%s: pick inlines mid and leaf %v times, want %d and %d", c.often, got, c.mid, c.leaf)
		}
	}
}
