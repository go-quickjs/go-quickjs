//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestBaselineForInStep runs for-in loops over an array and an object in
// baseline code: iter_next after its for_in_start is its handler's from
// the compile, not the array template's miss at every turn, and each
// answer is the interpreter's. Its runtimes run without the stress mode
// (QJS_BLSTRESS), whose misses into the handlers are counted as any.
func TestBaselineForInStep(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount, c.jit.blStress = true, -1 })
	src := `function f(o) { var s = 0, k; for (k in o) s += o[k] + k.length; return s }
	var a = [], o = {}; for (var i = 0; i < 50; i++) { a.push(i); o["p" + i] = i }
	var t = 0; for (var j = 0; j < 400; j++) t += f(j & 1 ? a : o); String(t)`
	want := nativeRunSrc(t, src, false)
	got, r := baselineRunSrc(t, src)
	defer r.Close()
	if got != want {
		t.Fatalf("baseline %s, want %s", got, want)
	}
	if n := r.jit.blMisses[bytecode.RIterNext]; n != 0 {
		t.Errorf("iter_next of a for-in missed into its handler %d times", n)
	}
}
