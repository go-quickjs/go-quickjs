//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITGeneratorRecursionDepth checks that a recursion through generators
// overflows the VM's frames at the depth it does interpreted, once native
// code resumes them: a resumption has two frames, the realm's next's and the
// generator's own, which the level's depth word counts (abi.GenFrames).
//
// Native code resumes a generator whose code is compiled at a loop's step,
// whatever the loop does with the value -- yields it, as it is or not, or
// keeps it -- at a destructuring's step, and at a call of next with and
// without an argument: each such shape resumes one at every level here,
// which the test counts. A yield* does not: Go makes its steps, and the
// depth is the interpreter's by that. The functions are warmed first: code
// compiled on the way down leaves the levels below it to the interpreter. The
// depth is the same with native code left at every few turns.
func TestJITGeneratorRecursionDepth(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const loop = "function top(n) { let s = 0; for (const x of w(n)) s += x; return s }\n"
	for _, c := range []struct {
		name, src string
		native    bool
		// ordinary has the shape run without stress in a process under its
		// own too: left at every few turns, its native code is not as deep
		// as a wrong count of its frames shows at.
		ordinary bool
	}{
		{"loop yields", `function* w(n) { if (n > 0) { for (const v of w(n - 1)) yield v } else yield 1 }` + loop, true, false},
		{"loop yields a sum", `function* w(n) { if (n > 0) { for (const v of w(n - 1)) yield v + 1 } else yield 1 }` + loop, true, false},
		{"loop keeps", `function* w(n) { let s = 1; if (n > 0) for (const v of w(n - 1)) s += v; yield s }` + loop, true, true},
		{"loop in a function", `function f(n) { let s = 0; for (const v of w(n)) s += v; return s }
			function* w(n) { yield n > 0 ? f(n - 1) + 1 : 1 }
			function top(n) { return f(n) }`, true, true},
		{"destructuring", `function* w(n) { if (n > 0) { const [v] = w(n - 1); yield v + 1 } else yield 1 }
			function top(n) { const [v] = w(n); return v }`, true, false},
		{"next", `function* w(n) { yield n > 0 ? w(n - 1).next().value + 1 : 1 }
			function top(n) { return w(n).next().value }`, true, false},
		{"next of a value", `function* w(n) { const g = n > 0 ? w(n - 1) : null; yield g ? g.next(n).value + 1 : 1 }
			function top(n) { return w(n).next(0).value }`, true, false},
		{"yield*", `function* w(n) { if (n > 0) yield* w(n - 1); else yield 1 }` + loop, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, native := range []bool{true, false} {
				t.Run(map[bool]string{true: "native", false: "nonative"}[native], func(t *testing.T) {
					t.Parallel()
					nativeForTest(t, native)
					deepest, answer := genDepthInterpreted(t, c.src)
					for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
						if !stress.threshold && jitStressDefault.threshold && !c.ordinary {
							// The process's own stress is the other
							// setting, which finds the shape's depth.
							continue
						}
						t.Run(fmt.Sprintf("stress=%v", stress.threshold), func(t *testing.T) {
							t.Parallel()
							regMarkingModesParallel(t, func(t *testing.T) {
								genDepthCompiled(t, c.src, stress, c.native, deepest, answer)
							})
						})
					}
				})
			}
		})
	}
}

// genDepthRuntime makes a runtime of cfg that has run src, and gives it with
// what runs a script in it.
func genDepthRuntime(t *testing.T, cfg Config, stress jitStressConfig, src string) (*Runtime, func(string) string) {
	t.Helper()
	r := newTestRuntime(t, cfg)
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.jitStress = stress
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		return regNativeShow(r, v, nil)
	}
	run(src)
	return r, run
}

// genDepthInterpreted gives the deepest n that src's top answers
// interpreted, by halves, and the answer; a RangeError past it, and nothing
// else.
func genDepthInterpreted(t *testing.T, src string) (deepest int, answer float64) {
	t.Helper()
	r, _ := genDepthRuntime(t, Config{}, jitStressConfig{}, src)
	at := func(script string) float64 {
		v, err := r.Run(compileForTest(t, script))
		if err != nil {
			t.Fatalf("%s: %v", script, err)
		}
		return v.Number()
	}
	deepest = int(at(`(function () {
		let lo = 1, hi = 1 << 13
		while (lo < hi) {
			const mid = (lo + hi + 1) >> 1
			let ok = false
			try { top(mid); ok = true } catch (e) { if (!(e instanceof RangeError)) throw e }
			if (ok) lo = mid; else hi = mid - 1
		}
		return lo
	})()`))
	return deepest, at(fmt.Sprintf("top(%d)", deepest))
}

// genDepthCompiled checks that src's top, warmed with the JIT, gives answer
// at the deepest n that answers interpreted, and a RangeError at the next.
func genDepthCompiled(t *testing.T, src string, stress jitStressConfig, native bool, deepest int, answer float64) {
	r, run := genDepthRuntime(t, Config{JIT: true}, stress, src)
	run(`for (let i = 0; i < 5000; i++) top(6)`)
	// Under stress native code leaves at every few turns, which leaves
	// levels to the interpreter.
	if !stress.threshold {
		steps := func() (n uint64) {
			for _, l := range r.jit.regLinks {
				if l.gen != 0 {
					n += l.in
				}
			}
			return n
		}
		before := steps()
		run(`top(1000)`)
		if n := steps() - before; (n >= 1000) != native {
			// Of what runs where, not of an answer: the depths are
			// compared all the same.
			countErrorf(t, "%d generators resumed natively 1,000 deep, native %v", n, native)
		}
	}
	for _, c := range []struct {
		n    int
		want string
	}{{deepest, fmt.Sprintf("answers %v", answer)}, {deepest + 1, "RangeError"}} {
		var got string
		v, err := r.Run(compileForTest(t, fmt.Sprintf(`(function () {
			try { return top(%d) } catch (e) { if (!(e instanceof RangeError)) throw e; return "RangeError" }
		})()`, c.n)))
		switch {
		case err != nil:
			t.Fatal(err)
		case v.IsNumber():
			got = fmt.Sprintf("answers %v", v.Number())
		default:
			got = r.StrCopyGo(v.String())
		}
		if got != c.want {
			t.Errorf("%d deep: %s with the JIT, %s interpreted", c.n, got, c.want)
		}
	}
}
