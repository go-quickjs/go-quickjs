//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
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
// inlining (jitInlineLeft), whether Go gave the frame to the callee or gave
// it up: past jitInlineExits the call is made natively. Neither is a throw,
// which counts for nothing (jitRegInlined): taken for one, the callee stayed
// inlined in every code compiled after, which left at each call.
func TestJITInlinedTailCallExitCounts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name string
		// again says the callee's own code leaves at its call: only the
		// inlining's end is asked of it.
		again bool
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
			if len(l.notInline) == 0 {
				t.Errorf("the callee is still inlined after %d exits over 4,000 calls", n)
			}
			// Few, not none: the break stress leaves native code at any call.
			if !c.again && n > 400 {
				t.Errorf("%d exits at the call in tail position over 4,000 calls, want few", n)
			}
		})
	}
}
