//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// A loop that writes a property an object of a loose layout has is native
// from its first compile, the write no call of Go, and never judged slow:
// the write has given the object a layout the code is compiled for
// (storeShape).
func TestJITLooseObjectsWriteIsNative(t *testing.T) {
	t.Parallel()
	for _, object := range []string{"[1]", "new Map()", "new Date(0)", "function () {}"} {
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		// What this counts, the stress modes' deoptimizations and budgets
		// change.
		r.jitStress = jitStressConfig{}
		r.SetJITReport(true)
		run := func(src string) Value {
			t.Helper()
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		run(`var o = Object.setPrototypeOf(` + object + `, Object.create(null)); o.y = 0
			function f(o) { for (var i = 0; i < 200; i++) o.y = i; return o.y }
			function g() { var s = 0; for (var j = 0; j < 100; j++) s += f(o); return s }`)
		for range 20 {
			run(`g()`)
		}
		before := r.JITStats()
		calls := r.jit.goCalls
		if v := run(`g()`); !v.sameBits(Int(19900)) {
			t.Errorf("%s: got %v", object, v)
		}
		after := r.JITStats()
		if after.Entries == before.Entries || after.Interpreted != before.Interpreted || r.jit.goCalls != calls {
			t.Errorf("%s: entries %d, runs finished in the interpreter %d, calls of Go %d; want some, 0, 0", object,
				after.Entries-before.Entries, after.Interpreted-before.Interpreted, r.jit.goCalls-calls)
		}
		for _, f := range r.JITReport() {
			if f.SlowJudged != 0 {
				t.Errorf("%s: %s judged slow %d times", object, f.Name, f.SlowJudged)
			}
		}
	}
}
