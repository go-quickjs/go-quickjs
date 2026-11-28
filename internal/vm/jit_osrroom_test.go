//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// osrRoomSetup's f starts with a loop's header, a do...while, which no
// poll starts (ssa's startPoll), and inlines g in the loop; deep's loop,
// entered by on-stack replacement once hot, recurses through an inlined
// step that calls deep natively from its frame.
const osrRoomSetup = `
	var s = 0, o = { a: 3, b: 4 }, deepest = 0
	function g(o, i) { return o.a * i + o.b }
	function f(n) { do { s = (s + g(o, n)) | 0; n-- } while (n > 0); return s }
	function step(n, lim) { return deep(n + 1, lim) + 1 }
	function deep(n, lim) {
		deepest = n
		let t = 0
		for (let i = 0; i < 40; i++) { t = (t + i) | 0; if (i === 20 && n < lim) t = (t + step(n, lim)) | 0 }
		return t
	}
	function probe() {
		deepest = 0
		try { deep(0, 1e9) } catch (e) { return e.constructor.name + ' ' + deepest }
		return 'none'
	}
`

// Code whose start is a loop's header checks the room its inlined frames
// take once, where a call enters it -- at the end of its start's entry,
// before the loop -- and not at the inlined call inside the loop; Go checks
// it where it enters elsewhere, a loop's header by on-stack replacement
// among them. A recursion whose levels enter by on-stack replacement meets
// the frame limit at the interpreter's depth. Every answer is the
// interpreter's.
func TestJITFrameRoomAtLoopStart(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	type rooms struct{ entry, inside int }
	got := map[string]rooms{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			var n rooms
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if v.Op != ssa.OpFrameRoom {
						continue
					}
					if b.PC < 0 {
						n.entry++
					} else {
						n.inside++
					}
				}
			}
			got[fn.Name] = n
		}
	})
	rounds := []string{}
	for range 40 {
		rounds = append(rounds, `f(50)`, `deep(0, 30)`)
	}
	rounds = append(rounds, `probe()`, `deep(0, 200)`, `probe()`)
	r := jitAgreesForTest(t, osrRoomSetup, rounds...)
	if n, ok := got["f"]; !ok || n.entry != 1 || n.inside != 0 {
		t.Errorf("f's frame room checks: %+v (compiled %v); want one, at its start's entry, none in the loop", n, ok)
	}
	jitNativeForTest(t, r, "f")
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
				jitAgreesForTestWith(t, c, osrRoomSetup, rounds...)
			}
		})
	}
}
