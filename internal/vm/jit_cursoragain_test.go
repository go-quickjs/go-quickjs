//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
)

// TestCursorTakenAgain's programs with the JIT, whose code steps a loop's cursor
// itself and has Go find the end (jitStepPlain): compiled at the first call, and
// with frames made at exits and deoptimizations every few checks, so that a
// loop's last turn leaves its code too.
func TestJITCursorTakenAgain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, c := range cursorHeaps {
		for stress, cfg := range map[string]jitStressConfig{"": {}, "/stress": {threshold: true, budget: 3, deopt: 7}} {
			if stress == "" && builtWithCheckptr() {
				continue // As underCheckptr says.
			}
			if verifyShapes && (stress == "") != (name == "plain" || name == "minors" || name == "steps") {
				continue // As builtToCheck says: each heap has one of the two.
			}
			t.Run(name+stress, func(t *testing.T) {
				t.Parallel()
				c := c
				r := jitRuntimeForTest(t, Config{JIT: true, test: &c})
				r.jitStress = cfg
				rounds := 40
				if cfg.threshold {
					rounds = 10 // The code is there from the first on, and its second compiles.
				}
				runCursorsAgain(t, r, rounds)
				// These patterns take the longest to compile: they run in one heap
				// as the tiers come to them and in one compiled at the first call,
				// each of which finds a cursor taken too early in its first round.
				if name+stress == "plain" || name+stress == "poison/stress" {
					runEndedPatterns(t, r, 10)
				}
				if r.jit == nil || r.jit.entries == 0 {
					countErrorf(t, "no native code ran")
				}
			})
		}
	}
}
