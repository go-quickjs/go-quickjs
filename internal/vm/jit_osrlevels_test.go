//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// osrLevelsSetup's loop inlines a chain five calls deep at every turn.
const osrLevelsSetup = `
	function e5(o) { return o.v + 1 }
	function d4(o) { return e5(o) + 1 }
	function c3(o) { return d4(o) + 1 }
	function b2(o) { return c3(o) + 1 }
	function a1(o) { return b2(o) + 1 }
	function loop(n) { const o = { v: 1 }; let t = 0; for (let i = 0; i < n; i++) t = (t + a1(o)) | 0; return t }
`

// Code compiled for a frame at a loop has no start: Go makes its every
// entry, and checks there the room and the contexts its inlined frames
// take (ssa.Func's FrameRoom and FrameLevels), so the code checks neither,
// at its calls in the loop or anywhere. Kept at each inlined call, the
// contexts' check was made at every turn, and, the code's FrameLevels
// none, Go made no contexts at its entry: the first turn to take the
// deepest inlined path left there, and the function, called once, was
// compiled again for the entry after the call it left at (Octane's
// Richards' schedule). Called once, loop is compiled once and never left.
func TestJITOSRChecksLevelsAtEntry(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				nativeForTest(t, native)
				if marking {
					jitMarkingForTest(t)
				}
				rooms := map[string]int{}
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
						for _, b := range f.Blocks {
							for _, v := range b.Values {
								if v.Op == ssa.OpFrameRoom {
									rooms[fn.Name]++
								}
							}
						}
					}
				})
				events := jitTierTraceForTest(t)
				r := jitAgreesForTestWith(t, jitStressConfig{}, osrLevelsSetup, `loop(200000)`)
				var compiles []JITTierEvent
				for _, e := range *events {
					if !e.Deopt && e.Func.Name == "loop" {
						compiles = append(compiles, e)
					}
				}
				life, re := jitNamedForTest(r, "loop")
				if len(compiles) != 1 || compiles[0].Reason != "first+osr" || re == nil || re.code == nil || !re.frameOnly {
					t.Fatalf("loop, called once, compiled %d times, want once, for its frame at the loop:\n%s", len(compiles), jitTierLines(compiles))
				}
				if n := rooms["loop"]; n != 0 || re.inlineLevels < 4 {
					t.Fatalf("loop's code checks its frames' room %d times, its levels %d; want none, Go checking at least 4 levels at its entry", n, re.inlineLevels)
				}
				if life.goOns != 0 {
					t.Fatalf("the interpreter went on with loop %d times, want none", life.goOns)
				}
			})
		}
	}
}
