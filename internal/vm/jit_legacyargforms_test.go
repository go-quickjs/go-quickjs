//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"
)

// TestJITLegacyArgumentsForms holds native code to the answers
// TestLegacyArgumentsForms pins, at every one of the calls: before the code is
// made, in it, and after it is left. Where the build checks (builtToCheck) each form
// is in one of the three settings, by turns.
func TestJITLegacyArgumentsForms(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for i, s := range []struct {
		name string
		c    jitStressConfig
		runs int
	}{
		{"default", jitStressConfig{}, 300},
		{"threshold", jitStressConfig{threshold: true}, 60},
		{"budget", jitStressConfig{threshold: true, budget: 3, deopt: 7}, 120},
	} {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			for j, c := range slices.Concat(legacyArgsForms, legacyArgsThroughCall, legacyArgsThroughApply, legacyArgsCallbacks) {
				if builtToCheck() && j%3 != i {
					continue
				}
				r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: true})
				r.jitStress = s.c
				if got := legacyArgsForTest(t, r, c.src, s.runs); got != c.want {
					t.Errorf("%s: %s\ngot  %s\nwant %s", c.name, c.src, got, c.want)
				}
			}
		})
	}
}

// TestJITLegacyArgumentsTailCalled is TestLegacyArgumentsTailCalled in native
// code.
func TestJITLegacyArgumentsTailCalled(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []jitStressConfig{{}, {threshold: true}, {threshold: true, budget: 3, deopt: 7}} {
		r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: true})
		r.jitStress = c
		legacyArgsTailsForTest(t, r, 60)
	}
}
