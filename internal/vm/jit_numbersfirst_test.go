//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// numbersFirstOps are operators of a and b whose site calls Go or a routine
// for what is no number.
var numbersFirstOps = []struct{ name, body string }{
	{"add", "r = @ + b"}, {"add constant", "r = @ + 1"}, {"subtract", "r = @ - b"}, {"subtract constant", "r = @ - 1"},
	{"multiply", "r = @ * b"}, {"remainder", "r = @ % b"}, {"or", "r = @ | b"}, {"negate", "r = -@"}, {"add int32", "r = (@ + b) | 0"},
	{"less, value", "r = @ < b"}, {"at least a constant, value", "r = @ >= 2"},
	{"less, branch", "if (@ < b) r++"}, {"more than a constant, branch", "if (@ > 2) r++"},
}

// An operator whose site met another kind of value first makes two numbers
// natively (the ssa package's numbersFirst), calling neither its routine nor
// Go for them, whichever place its operand is read from. A site that had met
// an object called its routine for every pair of numbers after it.
func TestJITNumbersAfterOtherKinds(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n = 4000
	places := []struct{ name, params, load string }{
		{"local", "a, b, n", "a"}, {"property", "o, b, n", "o.p"}, {"element", "e, b, n", "e[i & 1]"},
	}
	for _, marking := range jitMarkingModes() {
		for _, met := range []struct{ name, value string }{{"object", "{ valueOf() { return 3 } }"}, {"date", "new Date(3)"}, {"string", "'a'"}} {
			t.Run(fmt.Sprintf("%s/marking=%v", met.name, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				calls := 0
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
				var b strings.Builder
				for i, op := range numbersFirstOps {
					for j, p := range places {
						fmt.Fprintf(&b, "function f%d_%d(%s) { let r = 0; for (let i = 0; i < n; i++) { %s } return r }\n", i, j, p.params, strings.ReplaceAll(op.body, "@", p.load))
					}
				}
				b.WriteString("const met = " + met.value + ", args = [x => x, x => ({ p: x }), x => [x, x]];\n")
				r, run := jitTierRuntimeForTest(t, 100, b.String())
				for i, op := range numbersFirstOps {
					for j, p := range places {
						// The site meets the value while the interpreter runs
						// it; the numbers' first run compiles the loop.
						for range 3 {
							run(fmt.Sprintf("f%d_%d(args[%d](met), met, 20)", i, j, j))
						}
						numbers := fmt.Sprintf("f%d_%d(args[%d](7), 3, %d)", i, j, j, n)
						run(numbers)
						// What the operators' routine made, or left to Go.
						calls = 0
						made, _, left := r.JITCompareCounts()
						run(numbers)
						if calls == 0 {
							// A loop's code calls Go for its budget some
							// times in as many turns.
							countErrorf(t, "%s, %s: the interpreter ran it", op.name, p.name)
						}
						madeNow, _, leftNow := r.JITCompareCounts()
						calls += int(madeNow - made + leftNow - left)
						if calls > n/20 {
							countErrorf(t, "%s, %s: %d calls in %d turns", op.name, p.name, calls, n)
						}
					}
				}
			})
		}
	}
}
