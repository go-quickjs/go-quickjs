//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// A call of Go of a built-in from native code asks nothing of jitIn's: no
// handler runs a built-in, so neither the attach nor the learning has
// anything to do with it (jitInClosure). A closure's function the JIT does
// not take still asks both.
func TestJITInSkipsBuiltins(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		r := jitRuntimeForTest(t, Config{JIT: true})
		jitDefaultsForTest(r)
		r.SetJITReport(true)
		want := newTestRuntime(t, Config{})
		t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
		both := jitBoth{jit: r, want: want}
		both.script(t, `
			function w(o) { with (o) { return n } }
			function builtins(k, o) { let s = 0; for (let i = 0; i < k; i++) s += JSON.stringify({a: i}).length + Object.keys(o).length; return s }
			function closures(k, o) { let s = 0; for (let i = 0; i < k; i++) s += w(o); return s }`)
		for range 20 {
			both.agree(t, `builtins(100, {n: 2})`, `closures(100, {n: 2})`)
		}
		for _, name := range []string{"builtins", "closures"} {
			if e := regEntryNamedForTest(r, name); e == nil || e.invalid {
				countFatalf(t, "%s has no code: %+v", name, e)
			}
		}
		asked, calls := r.jit.jitInAsked, builtinCallsOfGo(r)
		both.agree(t, `builtins(1000, {n: 2})`)
		if builtinCallsOfGo(r) == calls {
			countFatalf(t, "builtins' code made no call of Go of the built-ins in 1,000 turns")
		}
		if n := r.jit.jitInAsked - asked; n != 0 {
			countErrorf(t, "builtins' calls of Go of the built-ins asked jitIn %d times", n)
		}
		if r.jit.jitInAsked == 0 {
			countErrorf(t, "closures' calls of w asked jitIn nothing")
		}
	})
}

// builtinCallsOfGo is how many calls of Go of built-ins native code made:
// of JSON.stringify and Object.keys.
func builtinCallsOfGo(r *Runtime) uint64 {
	var n uint64
	for k, v := range r.RegNativeStats().GoCallOps {
		if strings.HasSuffix(k, "->stringify") || strings.HasSuffix(k, "->keys") {
			n += v
		}
	}
	return n
}
