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
				// The calls each function's link counts, and those it counted
				// before the function was compiled again (calledIn).
				native := map[string]uint64{}
				for key, l := range r.jit.regLinks {
					if fn := key.Value(); fn != nil {
						native[fn.Name] += l.in
						if e := r.jit.regCache[key]; e != nil && e.life != nil {
							native[fn.Name] += e.life.calledIn
						}
					}
				}
				if mode == "noinline" {
					// The base classes' additions fail a guard at the first
					// object of each further subclass, four at the most
					// (TestJITChainAdditionLayouts).
					guards := map[string]uint64{"A": 4, "T": 1, "S": 1}
					for key, l := range r.jit.regLearned {
						fn := key.Value()
						if fn == nil || guards[fn.Name] == 0 {
							continue
						}
						if l.ssaStats.guards != guards[fn.Name] {
							countErrorf(t, "%s: %d guards failed, want %d", fn.Name, l.ssaStats.guards, guards[fn.Name])
						}
						delete(guards, fn.Name)
					}
					if len(guards) != 0 {
						countErrorf(t, "no guards counted of %v", guards)
					}
				}
				for _, name := range []string{"A", "D", "T", "S", "target", "f"} {
					if mode == "noinline" && native[name] == 0 {
						countErrorf(t, "%s: never called natively (%v)", name, native)
					}
				}
			})
		}
	}
}
