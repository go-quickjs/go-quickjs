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
		name      string
		jit       jitTestConfig
		elsewhere []string
	}{
		{"baseline", jitTestConfig{baselineTier: true, baselineOnly: true, baselineFirst: true}, nil},
		// What a construction there meets is what the JIT has learned, whose lists and
		// checks are its own (checkJITListed, checkJITSwept).
		{"optimizing", jitTestConfig{noBaseline: true}, []string{"a construction"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			testToldStores(t, func(t *testing.T) *Runtime {
				r := toldRuntime(t, Config{JIT: true, JITNoBaseline: c.jit.noBaseline}, testConfig{jit: c.jit})
				r.jitCallThreshold, r.jitICThreshold = 1, 1
				r.jitStress = jitStressConfig{}
				return r
			}, c.elsewhere...)
		})
	}
}
