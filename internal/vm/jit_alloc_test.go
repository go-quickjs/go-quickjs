//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Object literals, additions to captured bindings, push
// and pop (pureElemOp, which native code's growth of an array calls too), a
// for...in's cursors used again (forincursor.go) and arrays grown past
// 16,384 elements (heap.ObjEnsureElemsCap) answer as the interpreter does with
// the JIT on, the interpreter warming code up and running what native code
// leaves -- under every stress setting, with the collector idle and while
// it marks -- and native code runs some of each.
func TestJITLiteralsUpvalueAddsPushes(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		// The string doubled past the longest would pass jitDifferential's
		// memory limit first: doubled twelve times.
		upvalues := strings.Replace(upvalueAddTestSrc, "i < 40", "i < 12", 1)
		// Fewer and smaller arrays than the interpreter's test grows, past
		// each length where growth changes still: every setting runs them,
		// one leaving native code at each poll.
		growth := strings.NewReplacer("r < 3", "r < 2", "16384, 16385, 18433, 40000", "16385, 18433, 28000", "b = pushes3(n)", "b = pushes3(n / 3 | 0)").Replace(arrayGrowthTestSrc)
		for name, src := range map[string]string{"literals": literalTestSrc, "upvalue adds": upvalues, "push and pop": pushTestSrc, "for-in cursors": forInCursorTestSrc, "array growth": growth} {
			t.Run(name, func(t *testing.T) {
				if marking {
					jitMarkingForTest(t)
				}
				if st := jitDifferential(t, src); st.SSAEntries == 0 {
					countErrorf(t, "marking %v: no native entry", marking)
				}
			})
		}
	}
}

// A push of values that hold no pointer keeps its result, the array's new
// length, in the call's keep cell, a slot of the frame past its spill
// slots, from the operands' register: written against the context's, it
// had written the length over the context's words -- a fault, or a run
// that went on with a context of a value's words -- and left the cell as
// the stack had it, so that its read gave whatever was there, and an exit
// copied a stale reference from it into the interpreter's frame. Each
// result read from its cell, compiled at the first call, the array holey
// so that nothing else answers the call; with a memory limit, as the
// differential runs have, under which the stale cell showed, and with
// none.
func TestJITPushResultInItsKeepCell(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, limit := range []int64{16 << 20, 0} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			t.Parallel()
			jitPushResultInItsKeepCell(t, limit)
		})
	}
}

func jitPushResultInItsKeepCell(t *testing.T, limit int64) {
	const src = `
function f(a) { let _k = 0; return a.push(1) + 10 * a.push(2, 3) }
function g(a) { let _k = 0; return [a.push(), a.push(1), a.push(2, 3), a.push(f, 'x', null, undefined)] }
const out = []
for (let i = 0; i < 50; i++) out.push(f([7, , 9]))
for (let i = 0; i < 20; i++) out.push(g([1, , 3]).join())
out.join('|')`
	r := newTestRuntime(t, Config{JIT: true, MemoryLimit: limit})
	r.jitCallThreshold, r.jitICThreshold = 1, 1
	r.jitStress = jitStressConfig{threshold: true}
	got, _ := jitRunWithin(t, r, src, time.Minute)
	want := strings.TrimSuffix(strings.Repeat("64|", 50)+strings.Repeat("3,4,6,10|", 20), "|")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if r.JITStats().SSAEntries == 0 {
		t.Fatal("no native entry")
	}
}
