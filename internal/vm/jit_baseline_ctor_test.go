//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// A construction from native code of a class whose constructor has not
// run, its register code not made yet, reaches the baseline tier's check
// without one: none is made for it then. It had read the missing
// register code's length.
func TestBaselineConstructUnmade(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	baselineTierForTest(t)
	src := `class P { constructor(x) { this.x = x } }
	function f(n) { let s = 0; for (let i = 0; i < n; i++) s += new P(i).x; return s }
	String(f(100) + f(1000))`
	want := nativeRunSrc(t, src, false)
	// f compiled at its first run, its construction of P made from
	// native code before P has run.
	r := jitRuntimeForTest(t, Config{JIT: true})
	v, err := jitRunFirstSourceForTest(t, r, src)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Fatalf("baseline %s, the interpreter %s", got, want)
	}
}
