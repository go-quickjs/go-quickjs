//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// rangeDepthSetup recurses until the VM's frame limit throws a RangeError:
// f through g, which f's code inlines, so that each of f's levels stands
// for two frames; h through itself; and k through a callee it inlines that
// calls back, its frames many registers each, so that its depth is bound
// by the stack's slots as much as by the frame limit. Each records how deep
// it got and the top frames of the error's stack.
const rangeDepthSetup = `
var max = 0;
function g(n) { return f(n + 1) }
function f(n) { if (n > max) max = n; return g(n) + 1 }
function h(n) { if (n > max) max = n; return h(n + 1) + 1 }
function k2(n, a, b, c, d) { return k(n + 1, a + 1, b, c, d) }
function k(n, a, b, c, d) { if (n > max) max = n; var x = a + b, y = c + d, z = x * y, w = z - x; return k2(n, w, x, y, z) + 1 }
function top(e) { var s = String(e.stack).split(String.fromCharCode(10)); return s.slice(0, 4).join("|") }
function run(fn) { max = 0; try { fn(0, 1, 2, 3, 4) } catch (e) { return e.name + " " + max + " " + top(e) } return "none" }
function rounds(n) { var out = []; for (var i = 0; i < n; i++) out.push(run(f) + " / " + run(h) + " / " + run(k)); return out.join(";") }`

// TestJITRangeErrorAtInterpretersDepth runs recursions to the VM's frame
// limit, through callees the JIT inlines and not (rangeDepthSetup), and
// holds the depth each reaches before its RangeError, and the error's top
// frames, to the interpreter's: with the JIT on, plain and under the stress
// lines, idle and marking. A level's inlined frames count as the frames
// they stand for.
func TestJITRangeErrorAtInterpretersDepth(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	run := func(t *testing.T, cfg Config, c jitStressConfig) string {
		r := newTestRuntime(t, cfg)
		t.Cleanup(r.Close)
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitStress = c
		}
		if _, err := r.Run(compileForTest(t, rangeDepthSetup)); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, "rounds(30)"))
		if err != nil {
			t.Fatal(err)
		}
		return v.String().Go()
	}
	want := run(t, Config{}, jitStressConfig{})
	for i, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 5}} {
		t.Run(fmt.Sprintf("stress%d", i), func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				if got := run(t, Config{JIT: true}.withNative(true), c); got != want {
					t.Errorf("stress %d: %.400s\nwant %.400s", i, got, want)
				}
			})
		})
	}
}
