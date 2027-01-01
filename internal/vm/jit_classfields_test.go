//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITClassFields is TestClassFields with the JIT, idle and while the
// collector marks: by optimized code from the first call, inlining and not,
// with exits forced, and by baseline code alone.
func TestJITClassFields(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, mode := range []string{"default", "warm", "noinline", "stress", "baseline"} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", mode, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				if mode == "noinline" {
					regNoInline(t)
				}
				if mode == "baseline" && !blArch() {
					t.Skip("no baseline compiler on this architecture")
				}
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				r.SetJITBackground(false)
				switch mode {
				case "warm", "noinline":
					r.SetJITWarmUp(1, 1)
				case "stress":
					regStressForTest(r, jitStressConfig{budget: 3, deopt: 7})
				case "baseline":
					r.jitState().blOnly = true
				}
				classFieldsCheck(t, r, 400)
			})
		}
	}
}
