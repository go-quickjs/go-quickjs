//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// An inlined callee's call whose operand is no object when the callee
// leaves native code there: target, learned as the function the loop's
// code inlined, rebound to a number. The call's own check of the
// learned functions misses, and the owner's learning asked of the
// operand what function it is, of a nil object: every run with the JIT
// died with a nil dereference in Go, where the interpreter throws the
// call's TypeError. A non-object is no function native callers could
// call; Go's call throws, and the script catches it, in every tier.
func TestJITInlinedCallOfANonObject(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, rebind := range []string{"5", "'f'", "null", "undefined", "({})"} {
		t.Run(rebind, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			src := `
				function callee(x) { return target(x) }
				let target = function (x) { return x + 1 }
				let s = 0
				for (let i = 0; i < 200000; i++) s += callee(i)
				target = ` + rebind + `
				let got
				try { callee(3); got = 'no throw' } catch (e) { got = e.name }
				s + ' ' + got`
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(v.String()), "20000100000 TypeError"; got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}
