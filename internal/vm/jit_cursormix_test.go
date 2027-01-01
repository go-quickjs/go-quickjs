//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestCursorMix's programs in native code, of each tier and of both, compiled at
// the first call, whose exits and deoptimizations have Go go on in the middle of
// loops and patterns.
func TestJITCursorMix(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	with := func(c testConfig, stress jitStressConfig) func(*testing.T) *Runtime {
		return func(t *testing.T) *Runtime {
			c := c
			r := jitRuntimeForTest(t, Config{JIT: true, test: &c})
			r.jitStress = stress
			return r
		}
	}
	stress := jitStressConfig{threshold: true, budget: 3, deopt: 7}
	plain := testConfig{heapChecks: &heap.Checks{}}
	optimizing, baseline := plain, plain
	optimizing.jit.noBaseline = true
	baseline.jit.baselineTier, baseline.jit.baselineOnly, baseline.jit.baselineFirst = true, true, true
	interpreted := func(t *testing.T) *Runtime { c := plain; return newTestRuntime(t, Config{test: &c}) }
	makes := []func(*testing.T) *Runtime{interpreted, with(plain, jitStressConfig{}), with(optimizing, jitStressConfig{}), with(baseline, jitStressConfig{}),
		with(plain, stress), with(cursorHeaps["poison"], jitStressConfig{}), with(cursorHeaps["minors"], stress), with(cursorHeaps["steps"], jitStressConfig{})}
	cursorMixAgrees(t, cursorMixSeeds(t, 6), 4, makes...)
}
