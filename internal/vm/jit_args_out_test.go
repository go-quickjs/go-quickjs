//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITArgumentsOutRandom is TestArgumentsOutRandom with the JIT: its
// code compiled at the default counts of calls and at the first call, on
// the spot and in the background, and left part way and entered again; the
// last alone, and the default counts for one part, in a process whose own
// stress compiles at the first call, and in a short run.
func TestJITArgumentsOutRandom(t *testing.T) {
	t.Parallel()
	parts := argsOutPrograms(t)
	if !allocsOrdinary() {
		parts = parts[:1] // Under checkptr, as escapeSeedsForTest.
	}
	for i, part := range parts {
		for _, c := range []struct {
			name     string
			defaults bool
			stress   jitStressConfig
		}{
			{name: "defaults", defaults: true},
			{name: "background", defaults: true, stress: jitStressConfig{background: true, checks: 1}},
			{name: "first", stress: jitStressConfig{threshold: true}},
			{name: "deopt", stress: jitStressConfig{threshold: true, budget: 3, deopt: 7}},
		} {
			if (jitStressDefault.threshold || testing.Short()) && c.stress.deopt == 0 && (c.name != "defaults" || i != 7) {
				continue
			}
			t.Run(fmt.Sprintf("%s/%d", c.name, i), func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true})
				if c.defaults {
					jitDefaultsForTest(r)
				}
				r.jitStress = c.stress
				argsOutAnswers(t, r, part)
				if r.JITStats().Entries == 0 {
					countErrorf(t, "nothing ran native code")
				}
			})
		}
	}
}
