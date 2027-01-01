//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// The calls of Go a run makes between the install of code compiled in the
// background and its own going on in it are not judged
// (jitRegSuperseded): the loop, whose generators the new code makes and
// steps natively, is not slow for them.
func TestJITSupersededCodeIsNotJudged(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, checks := range []uint16{1, 2, 3, 5, 8} {
		t.Run(fmt.Sprint(checks), func(t *testing.T) {
			t.Parallel()
			r := jitBackgroundForTest(t, checks)
			defer r.Close()
			jitCallForTest(t, r, `
				function* gen(x) { yield x }
				function steps(n) { let s = 0; for (let i = 0; i < n; i++) s += gen(1).next().value; return s }
				steps(40000)`, 40000)
			l := jitNativeForTest(t, r, "steps")
			if len(l.genMakes) == 0 || len(l.genSteps) == 0 {
				t.Fatalf("the loop learned %d generator functions and %d steps", len(l.genMakes), len(l.genSteps))
			}
			if l.loopSlow {
				t.Errorf("loop judged slow, %d calls of Go judged", l.ssaStats.runGoCalls)
			}
		})
	}
}
