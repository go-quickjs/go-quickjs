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
	}{
		{"loop yields", `function* w(n) { if (n > 0) { for (const v of w(n - 1)) yield v } else yield 1 }` + loop, true},
		{"loop yields a sum", `function* w(n) { if (n > 0) { for (const v of w(n - 1)) yield v + 1 } else yield 1 }` + loop, true},
		{"loop keeps", `function* w(n) { let s = 1; if (n > 0) for (const v of w(n - 1)) s += v; yield s }` + loop, true},
		{"loop in a function", `function f(n) { let s = 0; for (const v of w(n)) s += v; return s }
			function* w(n) { yield n > 0 ? f(n - 1) + 1 : 1 }
			function top(n) { return f(n) }`, true},
		{"destructuring", `function* w(n) { if (n > 0) { const [v] = w(n - 1); yield v + 1 } else yield 1 }
			function top(n) { const [v] = w(n); return v }`, true},
		{"next", `function* w(n) { yield n > 0 ? w(n - 1).next().value + 1 : 1 }
			function top(n) { return w(n).next().value }`, true},
		{"next of a value", `function* w(n) { const g = n > 0 ? w(n - 1) : null; yield g ? g.next(n).value + 1 : 1 }
			function top(n) { return w(n).next(0).value }`, true},
		{"yield*", `function* w(n) { if (n > 0) yield* w(n - 1); else yield 1 }` + loop, false},
	} {
		// The deepest n that top answers, by halves, and the answer; a
		// RangeError past it, and nothing else.
		const deepest = `(function () {
			let lo = 1, hi = 1 << 13
			while (lo < hi) {
				const mid = (lo + hi + 1) >> 1
				let ok = false
				try { top(mid); ok = true } catch (e) { if (!(e instanceof RangeError)) throw e }
				if (ok) lo = mid; else hi = mid - 1
			}
			return lo + ":" + top(lo)
		})()`
		for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("%s/stress=%v", c.name, stress.threshold), func(t *testing.T) {
				t.Parallel()
				regFourParallel(t, func(t *testing.T) {
					var got [2]string
					for i, jit := range []bool{false, true} {
						r := newTestRuntime(t, Config{JIT: jit})
						defer func() { r.Close(); r.ReleaseClosed() }()
						r.jitStress = stress
						run := func(src string) string {
							v, err := r.Run(compileForTest(t, src))
							if err != nil {
								t.Fatalf("%s: %v", src, err)
							}
							return regNativeShow(r, v, nil)
						}
						run(c.src)
						run(`for (let i = 0; i < 5000; i++) top(6)`)
						// Under stress native code leaves at every few turns,
						// which leaves levels to the interpreter.
						if jit && !stress.threshold {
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
							if n := steps() - before; (n >= 1000) != c.native {
								// Of what runs where, not of an answer: the
								// depths are compared all the same.
								t.Errorf("%d generators resumed natively 1,000 deep, native %v", n, c.native)
							}
						}
						got[i] = run(deepest)
					}
					if got[0] != got[1] {
						t.Errorf("deepest recursion and its answer: %s with the JIT, %s interpreted", got[1], got[0])
					}
				})
			})
		}
	}
}
