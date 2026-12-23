//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITFrameFunctions is TestFrameFunctions with the JIT: over enough
// turns that each case is seen by the handlers, under a bridged level, from
// optimized code Go entered and from its native callees, inlined and not,
// every turn's frames the same. Idle and while the collector marks, by
// optimized code from the first call, with exits forced, and by baseline
// code alone.
func TestJITFrameFunctions(t *testing.T) {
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
				frameFunctionsCheck(t, r, 400)
				if mode == "baseline" {
					return
				}
				native := map[string]uint64{}
				for key, l := range r.jit.regLinks {
					if fn := key.Value(); fn != nil {
						native[fn.Name] += l.in
					}
				}
				for _, name := range []string{"A", "D", "T", "S", "target", "f"} {
					if mode == "noinline" && native[name] == 0 {
						t.Errorf("%s: never called natively (%v)", name, native)
					}
				}
			})
		}
	}
}
