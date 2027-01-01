//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// TestJITInstanceOfOwedPrototype: an instanceof whose constructor owes its
// prototype when the site first meets it is made natively once warm, as one of
// a constructor that has made objects is. The site is that of a function made
// anew at every call, of two such functions by turns, of a parameter, and of a
// constructor met first by compiled code, whose exit teaches the site; the
// constructor is given another prototype between two runs. A constructor made
// anew at every turn owes its prototype each time it is asked, so that no
// layout the site learns is one it meets: Go answers, after two
// deoptimizations at most.
func TestJITInstanceOfOwedPrototype(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
function F() {} function G() {} function H() {} function I() {}
const o = {}, some = [o, 5, null, 'a'], make = K => function (v) { return v instanceof K }, both = [make(F), make(G)], Ks = [F, G]
function anew(n) { let c = 0; for (let i = 0; i < n; i++) { const is = make(F); if (is(some[i & 3])) c++ } return c }
function turns(n) { let c = 0; for (let i = 0; i < n; i++) if (both[i & 1](some[i >> 1 & 3])) c++; return c }
function given(n, Ks) { let c = 0; for (let i = 0; i < n; i++) if (some[i >> 1 & 3] instanceof Ks[i & 1]) c++; return c }
function fresh(n) { let c = 0; for (let i = 0; i < n; i++) if (some[i & 3] instanceof function () {}) c++; return c }
const late = [H, I]
late.map(K => { K.x = 1 })
`
	for _, tc := range []struct {
		name, warm, late, run string
		want                  float64
		guards                uint64 // at late's, at most
		native                bool
	}{
		{"a closure made anew", "anew(4000)", "0", "anew(4000)", 0, 0, true},
		{"two constructors by turns", "turns(4000)", "0", "turns(4000)", 0, 0, true},
		{"a parameter's", "given(4000, Ks)", "0", "given(4000, Ks)", 0, 0, true},
		{"met first by compiled code", "given(4000, Ks)", "given(400, late)", "given(4000, late)", 0, 1, true},
		{"a prototype replaced", "turns(4000)", "(F.prototype = Object.prototype, turns(400))", "turns(4000)", 500, 0, true},
		{"a prototype replaced and put back", "turns(4000)", "P = F.prototype, F.prototype = Object.prototype, turns(400), F.prototype = P, 0", "turns(4000)", 0, 0, true},
		{"a constructor made anew", "0", "fresh(4000)", "fresh(4000)", 0, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			run := func(src string) float64 {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return v.Number()
			}
			run(setup + "var P\n0")
			for range 10 {
				run(tc.warm)
			}
			guards, hosts := r.jit.guards, r.jit.hosts
			for range 10 {
				run(tc.late)
			}
			if d := r.jit.guards - guards; d > tc.guards {
				countErrorf(t, "%d deoptimizations at the late constructors, want %d at most", d, tc.guards)
			}
			if d := r.jit.hosts - hosts; d > 10 {
				countErrorf(t, "%d exits in 10 runs", d)
			}
			ran := jitRanForTest(t, r)
			calls, guards, hosts := r.jit.goCalls, r.jit.guards, r.jit.hosts
			if v := run(tc.run); v != tc.want {
				t.Errorf("%s is %v, want %v", tc.run, v, tc.want)
			}
			if calls, guards, hosts = r.jit.goCalls-calls, r.jit.guards-guards, r.jit.hosts-hosts; guards != 0 || hosts != 0 || tc.native && calls > 100 {
				// Pools of closures are filled by calls of Go, many at a time.
				countErrorf(t, "warm, %s makes %d calls of Go, %d deoptimizations and %d exits", strings.TrimSpace(tc.run), calls, guards, hosts)
			}
			if tc.native {
				ran()
			}
		})
	}
}

// TestJITInstanceOfOwedPrototypeUnseen is TestInstanceOfOwedPrototype with
// every function compiled at its first call.
func TestJITInstanceOfOwedPrototypeUnseen(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetEvaluator(captureEvaluator)
	if got := stressRun(t, r, owedPrototypeSrc); got != owedPrototypeWant {
		t.Error(firstDifference(got, owedPrototypeWant))
	}
	if jitSSABackend && jitNativeEntries(r) == 0 {
		t.Error("no native code ran")
	}
}
