//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestCursorMix's programs in native code: of the baseline tier and of both, in a
// heap that writes over the cursors given back, which finds one that is still read
// at the read; and the first program compiled at its first call, too, whose exits
// and deoptimizations have Go go on in the middle of loops and patterns. The seeds
// that QUICKJS_CURSORMIX names run in the plain heap as well, by each tier, by both
// and compiled at the first call, and in the one that collects in steps, for more
// rounds: what a program finds there it finds in the first heap's first round.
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
	optimizing, baseline := plain, cursorHeaps["poison"]
	optimizing.jit.noBaseline = true
	baseline.jit.baselineTier, baseline.jit.baselineOnly, baseline.jit.baselineFirst = true, true, true
	interpreted := func(t *testing.T) *Runtime { c := plain; return newTestRuntime(t, Config{test: &c}) }
	makes := []func(*testing.T) *Runtime{interpreted, with(baseline, jitStressConfig{}), with(cursorHeaps["poison"], jitStressConfig{})}
	atOnce := with(cursorHeaps["minors"], stress)
	if os.Getenv("QUICKJS_CURSORMIX") != "" {
		makes = append(makes, atOnce, with(plain, jitStressConfig{}), with(optimizing, jitStressConfig{}), with(plain, stress), with(cursorHeaps["steps"], jitStressConfig{}))
		cursorMixAgrees(t, cursorMixSeeds(t, 0), 4, makes...)
		return
	}
	cursorMixAgrees(t, []uint64{1}, 2, append(makes, atOnce)...)
	cursorMixAgrees(t, []uint64{2, 3, 4, 5, 6}, 2, makes...)
}
