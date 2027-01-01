//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITCallThroughAndDirect is TestCallThroughAndDirect in the compiled
// tiers: every function given baseline code at its first run and never
// optimized, optimized from its second call with no baseline code before
// it, and both, compiled again for what each round learns.
func TestJITCallThroughAndDirect(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	for _, tier := range []struct {
		name                string
		baseline, optimized bool
	}{{"baseline", true, false}, {"optimized", false, true}, {"both", true, true}} {
		t.Run(tier.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true, JITNoBaseline: !tier.baseline}.withNative(true))
			defer r.Close()
			r.SetJITBackground(false)
			if tier.optimized {
				r.SetJITWarmUp(1, 1)
				r.jitState().blFirst = tier.baseline
			} else {
				r.SetJITBaselineFirst(true)
			}
			callThroughRounds(t, r)
			if st := r.JITBaselineStats(); tier.baseline && st.Compiles == 0 {
				t.Error("no baseline code")
			}
			native := 0
			for i := range callThroughForms {
				if e := jitRegLifeForTest(r, fmt.Sprintf("site%d", i)); e != nil && e.ssaStats.entries != 0 {
					native++
				}
			}
			if tier.optimized != (native != 0) {
				t.Errorf("%d of the first function's sites ran optimized code", native)
			}
		})
	}
}

// A call in tail position deep in the stack of a function its site called
// through Function.prototype.call before leaves the site holding the
// function as called itself (regTailRecordCall): held as called through
// call, no call handler and no compile takes it for the call the site
// makes.
func TestDeepTailCallAfterThrough(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function site(o, k, x) { "use strict"; return o[k](x) }
		function deep(d, o, k, x) { return d === 0 ? site(o, k, x) : [deep(d - 1, o, k, x)][0] }
		var f = function (x) { for (var i = 0; i < 2; i++) x += i; return typeof this + x }, o = { f: f }
		deep(40, f, "call", 5) + deep(40, o, "f", 5)`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "objectNaNobject6" {
		t.Errorf("got %s", got)
	}
	calls := r.regCallsRestored(jitGlobalClosureForTest(r, "site"), -1)
	if len(calls) != 1 || calls[0].callee == 0 || calls[0].kind&regCallThrough != 0 {
		t.Errorf("the site's cache: %+v, want one of f called itself", calls)
	}
}
