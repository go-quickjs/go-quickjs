//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITLookAheadToldOfStores is TestLookAheadToldOfStores in the code of either tier
// and what Go does for it.
func TestJITLookAheadToldOfStores(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name string
		jit  jitTestConfig
	}{
		{"baseline", jitTestConfig{baselineTier: true, baselineOnly: true, baselineFirst: true}},
		{"optimizing", jitTestConfig{noBaseline: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			testToldStores(t, func(t *testing.T) *Runtime {
				r := toldRuntime(t, Config{JIT: true, JITNoBaseline: c.jit.noBaseline}, testConfig{jit: c.jit})
				r.jitCallThreshold, r.jitICThreshold = 1, 1
				r.jitStress = jitStressConfig{}
				return r
			})
		})
	}
}
