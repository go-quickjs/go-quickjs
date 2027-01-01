//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestBaselineBigIntAsksAtNextEdge: what an operator of BigInts in baseline code
// (nativeBLBig) allocates may have the heap ask for a collection, by the back edges'
// budget, which the code has in a register then: the request reaches it, and the
// clock falls by the edges run and no more. A loop with no call, for each operator's
// way: a word's (pureBigArith) and a longer one's (bigOp, bigBits).
func TestBaselineBigIntAsksAtNextEdge(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, op, a, b string }{
		{"word", "+", "1n << 60n", "3n"},
		{"word bits", "|", "1n << 60n", "3n"},
		{"long", "+", "1n << 70n", "3n"},
		{"long bits", "|", "1n << 70n", "3n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			baselineTierForTest(t)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			t.Cleanup(r.Close)
			run := func(src string) {
				t.Helper()
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			run("function loop(a, b, n) { for (var i = 0; i < n; i++) var s = a " + c.op + " b; return s }")
			const n = 1000000
			call := "loop(" + c.a + ", " + c.b + ", 1000000)"
			run(call)
			if jitGlobalClosureForTest(r, "loop").closureCode.jitBL == nil {
				t.Fatal("loop has no baseline code")
			}
			clock, was := r.edgeClock(), r.heap.GCCycles() // of either kind: a stress setting may make them all major
			run(call)
			if got := r.heap.GCCycles() - was; got < 3 {
				t.Fatalf("%d collections, the test needs some", got)
			}
			if fell := clock - r.edgeClock(); fell < n-1 || fell > n {
				t.Errorf("the clock fell by %d in %d turns", fell, n)
			}
		})
	}
}

// TestJITBudgetSetWhileCodeHasIt: in the build with quickjs_verify, a function that
// baseline code calls and that sets the budget of back edges before it has taken it
// from the code (budgetTaken), or after it has given it back, panics.
func TestJITBudgetSetWhileCodeHasIt(t *testing.T) {
	t.Parallel()
	if !verifyWindows {
		t.Skip("only the build with quickjs_verify notes who has the budget")
	}
	for _, c := range []struct {
		name  string
		f     func(r *Runtime, ctx *nativeCtx)
		wrong bool
	}{
		{"taken", func(r *Runtime, ctx *nativeCtx) { r.budgetTaken(ctx); r.collectSoon(1); r.budgetGiven(ctx) }, false},
		{"not taken", func(r *Runtime, ctx *nativeCtx) { r.collectSoon(1) }, true},
		{"given back", func(r *Runtime, ctx *nativeCtx) { r.budgetTaken(ctx); r.budgetGiven(ctx); r.collectSoon(1) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(r.Close)
			ctx := &nativeCtx{st: &regState{r: r}, budget: 700}
			defer func() {
				r.codeBudget = false
				msg, _ := recover().(string)
				if c.wrong != strings.Contains(msg, "while baseline code has it") {
					t.Errorf("panicked with %q, want a panic: %v", msg, c.wrong)
				}
			}()
			blCalled(func(_ *[1 << 16]Value, _ bytecode.RInstr, _ int, ctx *nativeCtx) int { c.f(ctx.st.r, ctx); return 1 })(nil, 0, 0, ctx)
			if ctx.budget != 1 {
				t.Errorf("the code goes on with a budget of %d, want 1", ctx.budget)
			}
		})
	}
}
