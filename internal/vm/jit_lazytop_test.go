//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITPutOffAfterJitInMadeFrames has a callee the handlers run for a
// native callee's level (jitIn) read a stack -- every put-off level's
// frame made (jitMakeLazyFrames), and those jitIn's calls under way have
// below them (jitInMakeFrames) -- and then call a run whose native
// callee puts off a built-in's call (jitRegBuiltinPutOff), its levels
// never made; and the same with the stack read after that run, the
// jitIn call's end putting back the depth it kept as it began. The
// put-off call's end puts back the depth below which Go makes frames as
// it found it, which no make changed while the call was under way: the
// check (jitCheckLazyTop) had compared it with jitLazyDone's sum of the
// records below and the depths of jitIn's calls under way, which counts
// frames a make has made, and panicked ("put-off levels' end puts back
// depth 0, jitLazyDone's 4", and "depth 3, ... 0").
func TestJITPutOffAfterJitInMadeFrames(t *testing.T) {
	t.Parallel()
	const setup = `
	function trace() {
		try { null.p } catch (e) { return e.stack.length > 0 ? 1 : 0 }
	}
	function innerCallee(x) { return hostLeaf(x) + 1 }
	function innerRoot(x) {
		var s = 0;
		for (var i = 0; i < 3; i++) s += innerCallee(x + i);
		return s;
	}
	function bridgeBefore(x) { var b = trace(); return [x].map(innerRoot)[0] + b }
	function bridgeAfter(x) { var a = [x].map(innerRoot)[0]; return a + trace() }
	function bridgeBoth(x) { var b = trace(); var a = innerRoot(x); return a + b + trace() }
	function mid(f, x) {
		var s = 0;
		for (var i = 0; i < 2; i++) s += f(x + i);
		return s;
	}
	function outer(f, n) {
		var s = 0;
		for (var i = 0; i < n; i++) s += mid(f, i);
		return s;
	}`
	for _, stress := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("stress=%v/marking=%v", stress, marking), func(t *testing.T) {
				t.Parallel()
				nativeMarking(t, marking)
				if marking {
					jitMarkingForTest(t)
				}
				run := func(jitOn bool) string {
					r := newTestRuntime(t, Config{JIT: jitOn}.withNative(jitOn))
					defer r.Close()
					if jitOn {
						r.SetJITWarmUp(1, 1)
						if stress {
							r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
						}
					}
					r.objSetOwnRaw(r.global, r.atoms.intern("hostLeaf"), Obj(r.newNativeFunc("hostLeaf", 1, func(_ *Runtime, _ Value, args []Value) (Value, error) {
						return args[0], nil
					})), propDefault)
					if _, err := r.Run(compileForTest(t, setup)); err != nil {
						t.Fatal(err)
					}
					if jitOn {
						for _, name := range []string{"bridgeBefore", "bridgeAfter", "bridgeBoth", "trace"} {
							jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
						}
					}
					var out string
					for _, f := range []string{"bridgeBefore", "bridgeAfter", "bridgeBoth"} {
						v, err := r.Run(compileForTest(t, "String(outer("+f+", 60))"))
						if err != nil {
							t.Fatal(err)
						}
						out += r.strGo(v.String()) + ";"
					}
					return out
				}
				if got, want := run(true), run(false); got != want {
					t.Errorf("got %s, want %s", got, want)
				}
			})
		}
	}
}
