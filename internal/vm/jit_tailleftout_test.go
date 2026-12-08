//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strconv"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// tailLeftOutSetup's functions end in calls in tail position, as the
// strict code's forwarders a compiler's walkers are full of do: down
// inlines top, top mid and mid leaf, mid and leaf -- with work of their own,
// leaf a loop -- also compiled on their own. Deep in the stack, where
// the interpreter gives top's frame up to mid and mid's to leaf, native
// code calls mid natively with top's inlined frame left out (ssa's
// tailDeep) -- mid's level where top's frame would have been -- and mid's
// code jumps to leaf's, its frame given to it: the stack traces of the
// throws there, the frames Go makes of the levels, are the interpreter's.
const tailLeftOutSetup = `
	"use strict"
	function leaf(o, k) { let s = k; for (let i = 0; i < 2; i++) s = s * 3 + i; return s % 1009 + o.y }
	function mid(o, k) { const t = k * 2 + 1; return leaf(o, t * t % 1013 + k) }
	function top(o, k) { return mid(o, k + 1) }
	function down(n, o, k) { if (n === 0) { const s = top(o, k); return s } const r = down(n - 1, o, k); return r }
	function probe(n) { try { return down(n, null, 1) } catch (e) { return e.stack } }
	function deep(n) { const o = { y: 2 }; let r = 0; for (let i = 0; i < 6; i++) r += down(n, o, i); return r }
`

// A call in tail position in an inlined frame, deep in the stack, is made
// natively with the frame left out, and one in a function's own frame of a
// callee it inlines is a jump to that callee's code, neither left to Go:
// down keeps top inlined, and none of the deep rounds leaves native code at
// a call in tail position, where each had been an exit, then the inlining
// given up (jitInlineLeft). Every answer, the stack traces of throws at
// every depth from 24 to 44, is the interpreter's, idle and under the
// stress budgets.
func TestJITTailCallLeavesInlinedFrameOut(t *testing.T) {
	t.Parallel()
	built := jitBuiltIfRegForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	warm := []string{`(() => { const o = { y: 3 }; let r = 0; for (let i = 0; i < 400; i++) r += top(o, i) + mid(o, i) + leaf(o, i); return r })()`}
	for n := 0; n <= 8; n += 4 {
		warm = append(warm, `deep(`+strconv.Itoa(n)+`)`)
	}
	var rounds []string
	for range 20 {
		for n := 36; n <= 44; n += 4 {
			rounds = append(rounds, `deep(`+strconv.Itoa(n)+`)`)
		}
	}
	r := jitAgreesForTest(t, tailLeftOutSetup, warm...)
	before := r.jit.regHostOps[bytecode.RCallWT]
	jitRunRoundsLikeInterpForTest(t, r, tailLeftOutSetup, rounds...)
	if n := r.jit.regHostOps[bytecode.RCallWT] - before; n != 0 {
		t.Errorf("the deep rounds left native code %d times at a call in tail position", n)
	}
	if inlinedAt, _, ok := jitInlinedAtForTest(r, built, "down"); !ok || inlinedAt == 0 {
		t.Errorf("down no longer inlines top: %+v", jitCodeEntryNamedForTest(r, "down"))
	}
	var probes []string
	for n := 24; n <= 44; n++ {
		probes = append(probes, `probe(`+strconv.Itoa(n)+`)`, `deep(`+strconv.Itoa(n)+`)`)
	}
	all := append(append(append([]string{}, warm...), rounds...), probes...)
	jitAgreesForTest(t, tailLeftOutSetup, all...)
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, tailLeftOutSetup, all...)
	}
}

// jitRunRoundsLikeInterpForTest runs rounds on r, which ran setup, and on a
// runtime of the interpreter's that runs setup first: each answer the
// interpreter's.
func jitRunRoundsLikeInterpForTest(t *testing.T, r *Runtime, setup string, rounds ...string) {
	t.Helper()
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	if _, err := want.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for i, src := range rounds {
		src = "''+(" + src + ")"
		wv, werr := want.Run(compileForTest(t, src))
		gv, gerr := r.Run(compileForTest(t, src))
		if werr != nil || gerr != nil {
			t.Fatalf("round %d (%s): error %v, interpreter's %v", i, src, gerr, werr)
		}
		if got, want := gv.String().Go(), wv.String().Go(); got != want {
			t.Fatalf("round %d (%s): got %s, interpreter %s", i, src, got, want)
		}
	}
}
