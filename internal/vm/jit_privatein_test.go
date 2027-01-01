//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// #x in o in every way the JIT runs it (privateInCheck): the optimizing
// tier's code, compiled at the first call and at its own thresholds, on
// the spot and in the background, over the baseline tier's, over the Go
// handlers, under budgets and forced deoptimizations; native code seeing
// the collector idle and marking.
func TestJITPrivateIn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, m := range []struct {
		name                          string
		baseline, only, goHandlers    bool
		background, ordinaryThreshold bool
		stress                        jitStressConfig
	}{
		{name: "optimized"},
		{name: "ordinary thresholds", ordinaryThreshold: true},
		{name: "baseline first", baseline: true},
		{name: "baseline alone", baseline: true, only: true},
		{name: "Go handlers", goHandlers: true},
		{name: "background", background: true, baseline: true},
		{name: "deoptimized", stress: jitStressConfig{budget: 3, deopt: 7}},
	} {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("%s, marking=%v", m.name, marking), func(t *testing.T) {
				t.Parallel()
				if m.baseline {
					setTestSwitch(t, func(c *testConfig) {
						c.jit.baselineTier, c.jit.baselineFirst, c.jit.baselineOnly = true, true, m.only
					})
				}
				if marking {
					jitMarkingForTest(t)
				}
				r := newTestRuntime(t, Config{JIT: true}.withNative(!m.goHandlers))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				jitDefaultsForTest(r)
				r.jitStress = m.stress
				if !m.ordinaryThreshold {
					r.SetJITWarmUp(1, 1)
				}
				r.SetJITBackground(m.background)
				privateInCheck(t, r, 40)
				if r.jit.backendPanics != 0 {
					t.Errorf("%d compiles refused for a backend panic", r.jit.backendPanics)
				}
			})
		}
	}
}

// What #x in o asks of Go once its site has learned: nothing where the
// object has the member, of any kind, of a layout the site met; one call
// each, which makes no frame, where it does not, or the site has given up,
// or the object is a proxy, whose layout no cache remembers, or the key is
// another evaluation's of the class than the site's layouts have; and
// native code left for none of them. Each question starts on a class of its
// own, whose site first met what warm asks of it.
func TestJITPrivateInCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n = 1000
	for _, c := range []struct {
		name, warm, src string
		want            string
		calls           int
		// interpreted has the interpreter run count, and the method too,
		// which alone is not worth native code (regHostOnly): its cases
		// hold the answers, and no call of Go from native code.
		interpreted bool
	}{
		{"field", "", "count(A.f, objects[0], 1000)", "1000", 0, false},
		{"method", "", "count(A.m, objects[0], 1000)", "1000", 0, false},
		{"accessor", "", "count(A.g, objects[0], 1000)", "1000", 0, false},
		{"setter", "", "count(A.w, objects[0], 1000)", "1000", 0, false},
		{"static field", "", "count(A.s, A, 1000)", "1000", 0, false},
		{"static method", "", "count(A.t, A, 1000)", "1000", 0, false},
		{"proxy given the member", "", "count(P.p, given, 1000)", "1000", n, false},
		{"two layouts", "", "countOf(A.f, [objects[0], objects[1]], 500)", "1000", 0, false},
		{"met misses first", "count(A.f, objects[2], 1000)", "count(A.f, objects[0], 1000)", "1000", 0, false},
		{"met another layout first", "count(A.f, objects[1], 1000)", "count(A.f, objects[0], 1000)", "1000", 0, false},
		{"absent", "", "count(A.f, objects[2], 1000)", "0", n, false},
		{"absent, hits met first", "count(A.f, objects[0], 1000)", "count(A.f, objects[2], 1000)", "0", n, false},
		{"proxy of an object with it", "count(A.f, objects[0], 1000)", "count(A.f, objects[6], 1000)", "0", n, false},
		{"another evaluation's object", "count(A.f, objects[0], 1000)", "count(A.f, objects[7], 1000)", "0", n, false},
		{"another evaluation's key", "count(A.f, objects[0], 1000)", "count(A2.f, objects[0], 1000)", "0", n, false},
		{"another evaluation's key and object", "count(A.f, objects[0], 1000)", "count(A2.f, objects[7], 1000)", "1000", n, false},
		{"given up", "countOf(A.f, many, 100)", "countOf(A.f, many, 40)", "960", 40 * 24, false},
		{"interpreted caller", "", "count(A.f, objects[0], 1000)", "1000", 0, true},
		{"interpreted caller, met misses first", "count(A.f, objects[2], 1000)", "count(A.f, objects[0], 1000)", "1000", 0, true},
		{"interpreted caller, met another layout first", "count(A.f, objects[1], 1000)", "count(A.f, objects[0], 1000)", "1000", 0, true},
		{"interpreted caller, absent", "count(A.f, objects[0], 1000)", "count(A.f, objects[2], 1000)", "0", 0, true},
	} {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("%s, marking=%v", c.name, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				calls := 0
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitStress.background = false
				run := func(src string) string {
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return r.strGo(v.String())
				}
				run(privateInSrc + ";''")
				if c.interpreted {
					jitClosureOfForTest(t, r, "count").closureCode.jitRegRefused = true
				}
				if c.warm != "" {
					for range 6 {
						run("'' + " + c.warm)
					}
				}
				for range 12 {
					run("'' + " + c.src)
				}
				calls = 0
				hosts, ran := r.jit.hosts, jitRanForTest(t, r)
				if got := run("'' + " + c.src); got != c.want {
					t.Errorf("%s is %s, want %s", c.src, got, c.want)
				}
				if !c.interpreted {
					ran()
				}
				// A few more are the call's own, whatever n.
				if calls > c.calls+8 {
					countErrorf(t, "%d calls of Go, want %d", calls, c.calls)
				}
				if left := r.jit.hosts - hosts; left > 4 {
					countErrorf(t, "native code left %d times", left)
				}
			})
		}
	}
}
