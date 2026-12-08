//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestBaselineCappedCheckKeepsRequest has a function's loop spend its
// budget and ask for its code (life.requested), and checks that its next
// call compiles it with both tiers as with the optimizing tier alone: the
// function's code, at that call, not code for its frame's loop. A call
// check the baseline tier's budget armed alone (blCapRuns) had taken the
// call for its own, spent the baseline's budget and gone on in the
// interpreter, the request left waiting: the frame's loop raised its
// urgency and was compiled first, the function's code at the call after,
// two compiles for one (DeltaBlue's Plan.execute, its first run 25%
// longer).
func TestBaselineCappedCheckKeepsRequest(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || !jitSSABackend {
		t.Skip("no baseline code in this build")
	}
	const src = `
function item(x) { return x + 1 }
function lp(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + item(i)) | 0; return s }
`
	compiles := func(t *testing.T, both bool) string {
		setTestSwitch(t, func(c *testConfig) { c.jit.noBaseline = !both; c.jit.blBatch = -1 })
		events := jitTierTraceForTest(t)
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		r.jitStress = jitStressConfig{}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		fv, _ := r.GetProp(Obj(r.Global()), r.Intern("lp"))
		// Two calls whose loops do nothing -- the second's check arms
		// the calls with no more than the baseline tier's budget has
		// left -- then calls whose loops spend the budget.
		for k, n := range []int{0, 0, 250, 250, 250, 250, 250, 250} {
			want := n * (n + 1) / 2
			v, err := r.Call(fv, Undefined, []Value{Int32(int32(n))})
			if err != nil || v.Number() != float64(want) {
				t.Fatalf("call %d: lp(%d) = %v, %v", k, n, v, err)
			}
		}
		var s string
		for _, e := range *events {
			if e.Func.Name == "lp" {
				s += fmt.Sprintf("%s at %d; ", e.Reason, e.Invocations)
			}
		}
		return s
	}
	var alone, both string
	t.Run("alone", func(t *testing.T) {
		// Serial: the test compares the cases' compiles (alone, both)
		// after them.
		nativeForTest(t, true)
		alone = compiles(t, false)
	})
	t.Run("both", func(t *testing.T) {
		// Serial: the test compares the cases' compiles (alone, both)
		// after them.
		nativeForTest(t, true)
		both = compiles(t, true)
	})
	if both != alone {
		t.Errorf("lp's compiles with both tiers %q, with the optimizing tier alone %q", both, alone)
	}
}
