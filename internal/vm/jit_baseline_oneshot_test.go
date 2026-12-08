//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestBaselineOneShotLoopsHoldNothing runs a hundred scripts, each a short
// loop run once, as a host that evaluates a small script for each request
// does, with both tiers: none of them is given the JIT's state of its
// function, and the JIT holds no more for them than for the first. A loop's first back edge,
// which has counted nothing, had spent the baseline tier's budget all the
// same, and the spend made the function's state: SmallEval's 5,000
// scripts held 7.7 MiB more a run.
func TestBaselineOneShotLoopsHoldNothing(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	if r.jitCallThreshold <= 1 {
		t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
	}
	held := 0
	for k := 0; k < 100; k++ {
		src := fmt.Sprintf(`var s = %d; for (var i = 0; i < 16; i++) s += i; s`, k)
		v, err := r.Run(compileForTest(t, src))
		if err != nil || v.Number() != float64(k+120) {
			t.Fatalf("script %d: %v, %v", k, v, err)
		}
		if k == 0 && r.jit != nil {
			// The runtime's own state, which the first script makes.
			held = r.jit.held()
		}
	}
	if s := r.jit; s != nil && (len(s.regLearned) != 0 || s.held() != held) {
		t.Fatalf("one-shot loops gave %d functions the JIT's state, %d bytes held (%d after the first)", len(s.regLearned), s.held(), held)
	}
}
