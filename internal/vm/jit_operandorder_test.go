//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITOperandOrder is TestOperandOrder in the baseline tier and in the
// optimizing tier, compiling at the first call, the latter also with its
// code left part way and entered again.
func TestJITOperandOrder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		baseline bool
		stress   jitStressConfig
	}{
		{name: "baseline", baseline: true},
		{name: "optimizing", stress: jitStressConfig{threshold: true}},
		{name: "deopt", stress: jitStressConfig{threshold: true, budget: 3, deopt: 7}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.jitStress = c.stress
			if c.baseline {
				r.SetJITBaselineFirst(true)
			}
			operandOrderRun(t, r, false)
			if s := r.JITStats(); s.Entries+s.Baseline == 0 {
				t.Error("nothing ran native code")
			} else {
				t.Logf("%d templates with baseline code, %d programs compiled, %d entries", s.Baseline, s.Compiled, s.Entries)
			}
		})
	}
}
