//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// inlineTailSetup's functions call one that is inlined and ends in a call in
// tail position, deep in the stack the frame's end. method's, several's and
// reads' give their frame to the callee in place (errRegRestart); counted's,
// which reads its arguments, gives it up (errTailCall).
const inlineTailSetup = `"use strict";
	class C { constructor(x) { this.x = x; } m(y) { return this.x + y; } }
	class D extends C { m(y) { return this.x - y; } }
	const cs = [new C(1), new D(2), new C(3)], o = { k: 7 };
	function add(x, y) { return x + y; }
	function k(o) { return o.k; }
	function viaMethod(x) { return cs[0].m(x); }
	function viaSeveral(x) { return cs[x % 3].m(x); }
	function viaRead(x) { return k(o); }
	function viaCounted(x) { const n = arguments.length; return add(x, n); }
	function method(x) { const v = viaMethod(x); return v + 1; }
	function several(x) { const v = viaSeveral(x); return v + 1; }
	function reads(x) { const v = viaRead(x); return v + x; }
	function counted(x) { const v = viaCounted(x); return v + 1; }
	function run(f, n) { let s = 0; for (let i = 0; i < n; i++) s += f(i) + 0; return s; }
	function deep(d, f, n) { return d === 0 ? run(f, n) : deep(d - 1, f, n) + 0; }
	function drive(f, d, m) { let s = 0; for (let i = 0; i < m; i++) s += deep(d, f, 50) + 0; return s; }`

// TestJITInlinedTailCallExitCounts checks that an exit at a call in tail
// position, deep in the stack, of a function inlined counts against its
// inlining (jitInlineLeft): past jitInlineExits the call is made natively.
// It is no throw, which counts for nothing (jitRegInlined): taken for one,
// the callee stayed inlined in every code compiled after, which left at each
// call. counted's, which reads its arguments, counts for nothing: its own
// code leaves at its call too (jitRegTailTaken), so it stays inlined.
func TestJITInlinedTailCallExitCounts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name string
		// stays says the callee's own code leaves at its call too.
		stays bool
	}{{"method", false}, {"several", false}, {"reads", false}, {"counted", true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var warms, rounds []string
			for range 12 {
				warms = append(warms, fmt.Sprintf("drive(%s, 40, 20)", c.name))
			}
			for range 4 {
				rounds = append(rounds, fmt.Sprintf("drive(%s, 40, 20)", c.name))
			}
			r := jitAgreesForTest(t, inlineTailSetup, warms...)
			exits := func() uint64 {
				h := r.RegNativeStats().HostOps
				return h["tail_call_w"] + h["tail_call_method_w"]
			}
			before := exits()
			jitRunRoundsLikeInterpForTest(t, r, inlineTailSetup, rounds...)
			n := exits() - before
			cl := jitGlobalClosureForTest(r, c.name)
			l := r.jit.regLearnedOf(r.jitRegKeyOf(cl))
			t.Logf("%d exits at the call in tail position, not inlined at %v", n, l.notInline)
			if stays := len(l.notInline) == 0; stays != c.stays {
				t.Errorf("the callee is still inlined: %v after %d exits over 4,000 calls, want %v", stays, n, c.stays)
			}
			// Few, not none: the break stress leaves native code at any call.
			if !c.stays && n > 400 {
				t.Errorf("%d exits at the call in tail position over 4,000 calls, want few", n)
			}
		})
	}
}

// TestJITInlinedTailCallTaken checks that an exit at a call in tail
// position, deep in the stack, of a function inlined counts against its
// inlining only where the function's own code, called natively, makes the
// call (jitRegTailTaken). A generic call of that code's does not jump to an
// arrow (abi.LinkNoTail): counted, the exits a call of twelve functions left
// at before they had code ended the inlining, whose code calls each of them
// natively once it has code, and an arrow's call left at each from then on.
// Nor does an exit count of a function that reads its arguments, whose own
// code does not give up its frame (jitcompile.GivesFrame): it stays inlined,
// for its calls where the stack is shallow.
func TestJITInlinedTailCallTaken(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const body = "{ let s = 1; for (let i = 0; i < 3; i++) s += x; return s }, "
	arrow, function := "x => "+body, "function(x) "+body
	const element = "function site(x) { return fs[x % 12](x); }"
	for _, c := range []struct {
		name, fs, site string
		// keeps says site's own code gives up its frame to no callee, and
		// leaves at its call as the code inlining it does.
		keeps bool
	}{
		{"arrows", strings.Repeat(arrow, 12), element, false},
		{"functions", strings.Repeat(function, 12), element, false},
		{"by turns", strings.Repeat(arrow+function, 6), element, false},
		{"arrow methods", strings.Repeat("{ m: "+strings.TrimSuffix(arrow, ", ")+" }, ", 12), "function site(x) { return fs[x % 12].m(x); }", false},
		{"reads arguments", function, "function site(x) { if (arguments.length > 1) return 0; return fs[0](x); }", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			setup := `"use strict"; const fs = [` + c.fs + `]; ` + c.site + `
				function loop(n) { let s = 0; for (let i = 0; i < n; i++) { const v = site(i); s += v; } return s; }
				function deep(d, n) { const v = d === 0 ? loop(n) : deep(d - 1, n); return v; }`
			// The JIT's own thresholds: compiled at its first call, a callee
			// has code before the exits are enough to end the inlining.
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			jitDefaultsForTest(r)
			r.SetJITBackground(false)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			rounds := slices.Repeat([]string{"deep(60, 1000)"}, 4)
			for range 10 {
				jitRunRoundsLikeInterpForTest(t, r, setup, rounds...)
			}
			before := r.JITStats().Hosts
			jitRunRoundsLikeInterpForTest(t, r, setup, rounds...)
			n := r.JITStats().Hosts - before
			l := r.jit.regLearnedOf(r.jitRegKeyOf(jitGlobalClosureForTest(r, "loop")))
			t.Logf("%d exits, not inlined at %v", n, l.notInline)
			if v, ok := jitViewForTest(r, jitGlobalClosureForTest(r, "loop")); !ok || v.code == nil {
				t.Error("loop has no code")
			}
			if c.keeps && len(l.notInline) != 0 {
				t.Errorf("site is not inlined at %v after its exits, which its own code makes too", l.notInline)
			}
			if !c.keeps && n > 40 {
				t.Errorf("%d exits over 4,000 calls, want none", n)
			}
		})
	}
}
