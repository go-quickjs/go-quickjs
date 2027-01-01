//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// A callee whose compile for its native callers is queued in the
// background is run by jitIn while it waits (jitRegArmQueued): its calls
// are native, one in each jitQueuedPeriod runs a call of Go that looks at
// the compile, not every call one; and it is installed at such a look
// once done, its code entered from then on. QJS_JIT_STRESS's background
// schedule holds T's run's compile queued (checks), then lets it go.
func TestJITQueuedCalleeRunsByJitIn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		r := jitBackgroundRuntime(t)
		r.jitStress = jitStressConfig{background: true, checks: 1}
		r.jitCallThreshold, r.jitICThreshold = 400, 30
		r.SetJITReport(true)
		if !r.jitInOn() {
			t.Skip("no calls by the handlers for native code (jitInOn)")
		}
		if _, err := r.Run(compileForTest(t, ownBudgetSetup)); err != nil {
			t.Fatal(err)
		}
		run := func(n, m int) {
			t.Helper()
			want := 0
			for i := range n {
				want += []int{1, 2, 3, 4, 5, 21}[i%m]
			}
			v, err := r.Run(compileForTest(t, fmt.Sprintf("byNative(%d, %d)", n, m)))
			if err != nil || v.Number() != float64(want) {
				t.Fatalf("byNative(%d, %d) = %v, %v; want %d", n, m, v, err, want)
			}
		}
		for range 4 {
			run(600, 5)
		}
		fv, err := r.Run(compileForTest(t, "kinds[5].run"))
		if err != nil || !fv.IsObject() {
			t.Fatalf("T's run: %v, %v", fv, err)
		}
		cl := r.objFn(fv.Object()).closure
		key := r.jitRegKeyOf(cl)
		goCalls := func() uint64 {
			ops := r.RegNativeStats().GoCallOps
			return ops["call_method_w->function"] + ops["call_w->function"]
		}
		// Compiles handed over from here wait: T's run's, once fed.
		r.jitStress.checks = 1 << 15
		before := goCalls()
		ins0, _, _, _ := r.JITInCounts()
		const calls = 600
		for range 6 {
			run(600, 6)
		}
		if r.jit.regPendingJobs[key] == nil || jitHasCodeOfForTest(r, cl) {
			countFatalf(t, "T's run's compile not waiting: pending %v, code %v", r.jit.regPendingJobs[key] != nil, jitHasCodeOfForTest(r, cl))
		}
		ins1, _, _, _ := r.JITInCounts()
		n := goCalls() - before
		if n > calls/jitQueuedPeriod+8 {
			countErrorf(t, "T's run called through Go %d times of %d; want about one in %d", n, calls, jitQueuedPeriod)
		}
		if ins1-ins0 < calls*3/4 {
			countErrorf(t, "jitIn made %d of T's run's %d calls", ins1-ins0, calls)
		}
		t.Logf("T's run: %d calls, %d through Go, %d by jitIn, its compile waiting", calls, n, ins1-ins0)
		// Let go: installed at the next look, its code entered.
		r.jitStress.checks = 1
		for range 2 {
			run(600, 6)
		}
		if !jitHasCodeOfForTest(r, cl) {
			countErrorf(t, "T's run not installed once its compile was let go")
		}
	})
}
