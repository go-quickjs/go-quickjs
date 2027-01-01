//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// depsSrc's functions each run a loop whose calls reach k, a function of
// Go's, which breaks the test's dependency once its argument is the
// global at: f calls g natively, which calls k; d calls k itself; e calls
// g2, which it inlines, which calls h natively, which calls k. k(x) is x,
// and every answer is the interpreter's whatever code ran.
const depsSrc = `
var at = -1;
function g(x) { var y = k(x); return y + 1; }
function f(n) { var s = 0; for (var i = 0; i < n; i++) s += g(i) * 2; return s; }
function d(n) { var s = 0; for (var i = 0; i < n; i++) s += k(i) * 2 + 2; return s; }
function h(x) { var y = k(x); return y + 1; }
function g2(x) { return h(x); }
function e(n) { var s = 0; for (var i = 0; i < n; i++) s += g2(i) * 2; return s; }
`

// depsWant is the answer of each of depsSrc's functions for n: the sum of
// (i+1)*2 over i below n.
func depsWant(n int) float64 { return float64(n * (n + 1)) }

// TestJITDepsBreakLazy breaks a dependency a function's code was compiled
// with -- one only tests make (jitTestConfig's deps) -- while that code is
// under way, each way it can be:
//   - callee: from a call of Go its native callee makes, the callee then
//     returning to the code's lazy exit (jitLazyFrames, abi.ExitLazy);
//   - breaker: from a call of Go the code makes itself, the breaking frame:
//     the call's return finds the code invalid and leaves at the call;
//   - inlined: from a call of Go made from a callee the code inlined;
//   - skip: from a native callee of a callee the code inlined, which
//     returns past the inlined frame's contexts to the lazy exit
//     (abi.LiveSkip);
//   - install: before the code is installed, which finds the dependency
//     broken (jitDepsCommit).
//
// Each run's answer is the interpreter's, the code is invalid after, and
// the way was taken. Idle and while the collector marks.
func TestJITDepsBreakLazy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		entry    string
		noInline []string
		inlined  string
		early    bool
		// lazy says the way is the lazy exit (1), is not (-1), or may be
		// either (0): a call of Go's function from an inlined frame is a
		// native call where the code calls the function natively.
		lazy int
	}{
		{"callee", "f", []string{"g", "k"}, "", false, 1},
		{"breaker", "d", []string{"k"}, "", false, -1},
		{"inlined", "f", []string{"k"}, "g", false, 0},
		{"skip", "e", []string{"h", "k"}, "g2", false, 1},
		{"install", "f", []string{"g", "k"}, "", true, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				dep := &jitDeps{}
				if tc.early {
					dep.broken = true
				}
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.deps = func(cl *closure) *jitDeps {
						if cl.fn.Name == tc.entry {
							return dep
						}
						return nil
					}
					jc.noInline = func(fn *bytecode.Function) bool { return slices.Contains(tc.noInline, fn.Name) }
				})
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				k := r.NewFunction("k", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
					x := args[0]
					at, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("at"))
					if x.Number() == at.Number() {
						rt.jitDepsBreak(dep, "test")
					}
					return x, nil
				})
				if err := r.SetProp(Obj(r.Global()), r.Intern("k"), k); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(compileForTest(t, depsSrc)); err != nil {
					t.Fatal(err)
				}
				// Warmed up by many calls, their calls learned: the code that
				// runs next is the function's, which the dependency breaks
				// under.
				warm := fmt.Sprintf("var t = 0; for (var j = 0; j < 500; j++) t += %s(20); t", tc.entry)
				for range 2 {
					v, err := r.Run(compileForTest(t, warm))
					if err != nil || v.Number() != 500*depsWant(20) {
						t.Fatalf("warm-up: %v, %v", v, err)
					}
				}
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern(tc.entry))
				cl := r.objFn(fn.Object()).closure
				e := cl.closureCode.jitReg
				s := r.jit
				if tc.early {
					if s.depRefused == 0 {
						t.Fatal("code compiled with a broken dependency was installed valid")
					}
				} else if e == nil || e.code == nil || e.invalid {
					t.Fatalf("%s has no valid code to break", tc.entry)
				}
				if tc.inlined != "" && !slices.Contains(jitInlinedNamesForTest(r, tc.entry), tc.inlined) {
					t.Fatalf("%s's code inlined %v, not %s", tc.entry, jitInlinedNamesForTest(r, tc.entry), tc.inlined)
				}
				exits := s.lazyExits
				v, err := r.Run(compileForTest(t, fmt.Sprintf("at = 150; %s(200)", tc.entry)))
				if err != nil || v.Number() != depsWant(200) {
					t.Fatalf("broken mid-run: %v, %v, want %v", v, err, depsWant(200))
				}
				if !tc.early && !e.invalid {
					t.Fatal("the code a broken dependency of which it was compiled with is valid still")
				}
				if tc.lazy > 0 && s.lazyExits == exits {
					t.Fatal("no native call returned to the code's lazy exit")
				}
				if tc.lazy < 0 && s.lazyExits != exits {
					t.Fatalf("%d native calls returned to the lazy exit, where the way is another", s.lazyExits-exits)
				}
				// Compiled again, its answers right: the dependency is broken
				// for good, so each code it is compiled with is invalid at
				// its install.
				v, err = r.Run(compileForTest(t, fmt.Sprintf("at = -1; var t = 0; for (var j = 0; j < 500; j++) t += %s(20); t", tc.entry)))
				if err != nil || v.Number() != 500*depsWant(20) {
					t.Fatalf("after: %v, %v", v, err)
				}
			})
		})
	}
}
