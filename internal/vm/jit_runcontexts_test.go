//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// A run Go begins at a context past those made has them made where two
// chunks make them, and otherwise is declined, its frame the
// interpreter's, nothing made. A call native code makes into the handlers
// moves ctxTop past its run's levels and as many more as the frames from
// the run's to the level's, for Go's views of those levels, whether the
// contexts are made or not, the handlers' frames Go has not made below the
// run counted; a run Go begins beneath the call -- where the callee gives
// its frame to a function with code by a call in tail position -- begins at
// that ctxTop. Go grew the contexts by one chunk there and indexed past
// them: a strict tail call among functions with and without code, 45
// frames deep, panicked with "index out of range [46] with length 16",
// which closed the runtime. ctxTop is moved here as the call into the
// handlers moves it: just past what two chunks make, and past the contexts
// by thousands, as past an interpreted recursion thousands of frames
// deep; a chain of strict tail calls among functions with code, given the
// frame in place (regRestartRun), runs in the interpreter at each, in a
// loop; and with ctxTop put back, the code is entered again.
func TestJITRunPastContextsMade(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(8, 8)
	r.SetJITBackground(false)
	if _, err := r.Run(compileForTest(t, `
		function g(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return s }
		var hop = (function () {
			'use strict';
			function chain(n, s) { return n === 0 ? s : hop(n - 1, s + 1) }
			function hop(n, s) { return chain(n, s) }
			return hop })();
		function rec(n, k) { if (n === 0) return hop(k, 0); var x = rec(n - 1, k); return x }
		for (var k = 0; k < 40; k++) g(10)`)); err != nil {
		t.Fatal(err)
	}
	hasCode := func(names ...string) {
		t.Helper()
		for _, name := range names {
			if !jitCallbackCodeForTest(r, name).code {
				t.Fatalf("%s has no code: the test tests nothing", name)
			}
		}
	}
	hasCode("g")
	s := r.jit
	run := func(at int, src string, want float64) (entered bool, made int) {
		t.Helper()
		top, entries, before := s.ctxTop, s.entries, len(s.ssaCtxs)
		s.ctxTop, r.jitTest.topMoved = at, true
		v, err := r.Run(compileForTest(t, src))
		s.ctxTop, r.jitTest.topMoved = top, false
		if err != nil {
			t.Fatalf("at context %d, %s: %v", at, src, err)
		}
		if got := v.Number(); got != want {
			t.Errorf("at context %d, %s = %v, want %v", at, src, got, want)
		}
		return s.entries != entries, len(s.ssaCtxs) - before
	}
	made := len(s.ssaCtxs)
	// Two chunks make four times as many as there are.
	in := 4*max(made, jitContexts) - 2
	if entered, n := run(in, `g(100)`, 4950); !entered || len(s.ssaCtxs) <= in+1 || len(s.ssaCtxs) > 4*max(made, jitContexts) {
		t.Errorf("a run at context %d of %d made: entered %v, %d contexts made, %d now", in, made, entered, n, len(s.ssaCtxs))
	}
	if _, err := r.Run(compileForTest(t, `for (var k = 0; k < 40; k++) rec(40, 100)`)); err != nil {
		t.Fatal(err)
	}
	hasCode("chain", "hop")
	made = len(s.ssaCtxs)
	for _, at := range []int{4*made + 6, 5000} {
		if entered, n := run(at, `g(100)`, 4950); entered || n != 0 {
			t.Errorf("a run at context %d of %d made: entered %v, %d contexts made; want the interpreter's, none made", at, made, entered, n)
		}
		if entered, n := run(at, `rec(40, 10000)`, 10000); entered || n != 0 {
			t.Errorf("a chain of 10000 tail calls at context %d of %d made: entered %v, %d contexts made; want the interpreter's, none made", at, made, entered, n)
		}
	}
	if entered, _ := run(s.ctxTop, `g(100)`, 4950); !entered {
		t.Error("with ctxTop put back, g's code was not entered")
	}
}
