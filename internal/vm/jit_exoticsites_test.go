//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestExoticSites in code of both tiers, compiled at once and at the
// ordinary thresholds, the collector idle and marking.
func TestJITExoticSites(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, m := range []struct {
		name                       string
		baseline, only, goHandlers bool
		ordinary                   bool
		stress                     jitStressConfig
	}{
		{name: "optimized"},
		{name: "ordinary thresholds", ordinary: true, baseline: true},
		{name: "baseline alone", baseline: true, only: true},
		{name: "Go handlers", goHandlers: true},
		{name: "deoptimized", stress: jitStressConfig{budget: 3, deopt: 7}},
	} {
		for _, marking := range jitMarkingModes() {
			for _, part := range exoticSites {
				t.Run(fmt.Sprintf("%s, %s, marking=%v", m.name, part, marking), func(t *testing.T) {
					t.Parallel()
					if m.baseline {
						if m.only && (!blArch() || nativeBaselineTable == 0) {
							t.Skip("no baseline code in this build")
						}
						setTestSwitch(t, func(c *testConfig) {
							c.jit.baselineTier, c.jit.baselineFirst, c.jit.baselineOnly = true, true, m.only
						})
					}
					if marking {
						jitMarkingForTest(t)
					}
					r := newTestRuntime(t, Config{JIT: true}.withNative(!m.goHandlers))
					t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
					jitDefaultsForTest(r)
					r.jitStress = m.stress
					rounds := 6
					if !m.ordinary {
						r.SetJITWarmUp(1, 1)
						rounds = 1
					}
					exoticSitesCheck(t, r, part, rounds)
					if r.jit.backendPanics != 0 {
						t.Errorf("%d compiles refused for a backend panic", r.jit.backendPanics)
					}
					if st := r.RegNativeStats(); !m.only && st.Entries == 0 {
						t.Error("nothing ran in optimized code")
					}
				})
			}
		}
	}
}
