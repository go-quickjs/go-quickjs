//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A loop's counter that a call in the loop is passed, boxed for it, stays
// an int32 phi (ssa's intPhiUses): the call takes the box whatever the
// phi's type, as V8 tags a Word32 at a call. So does the counter merged
// with a value a call is passed (Permute's i = n1, n1 passed to
// permute). The answers are the interpreter's.
func TestJITIntPhiPassedToCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var mu sync.Mutex
	// Of each function, its last compile's int32 phis.
	int32Phis := map[string]int{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "g" }
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if fn.Name != "f" && fn.Name != "h" {
				return
			}
			n := 0
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if v.Op == ssa.OpPhi && v.Type == ssa.Int32 {
						n++
					}
				}
			}
			mu.Lock()
			int32Phis[fn.Name] = n
			mu.Unlock()
		}
	})
	const setup = `
		var a = [3, 1, 4, 1, 5, 9, 2, 6, 5, 3]
		function g(x) { return x & 7 }
		function f(n) { var s = 0; for (var i = 0; i < n; i++) s += a[i & 7] * 0.5 + g(i); return s }
		function h(n) {
			var s = 0, m = n - 1
			for (var i = m; i >= 0; i--) { s += a[i & 7] * 0.5 + g(m) }
			return s
		}`
	// The counters are int32 phis where native handlers fed their steps'
	// sites (withNative), as TestJITInductionSteps' are; the interpreter's
	// answers are the reference.
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	run := func(src string) {
		t.Helper()
		var got [2]string
		for i, rt := range []*Runtime{ref, r} {
			v, err := rt.Run(compileForTest(t, "String("+src+")"))
			if err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			got[i] = rt.strGo(v.String())
		}
		if got[0] != got[1] {
			t.Fatalf("%s: %s, interpreter %s", src, got[1], got[0])
		}
	}
	for _, rt := range []*Runtime{ref, r} {
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	for range 60 {
		run("f(200)")
		run("h(200)")
	}
	run("f(1000)")
	run("h(1000)")
	run("h(1)")
	run("h(0)")
	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"f", "h"} {
		if int32Phis[name] == 0 {
			t.Errorf("%s: no int32 phi: its counter, passed to a call or merged with what one is, is a double", name)
		}
	}
}
