//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The objects that wait in the pool of a pattern's rests have their count of values
// already, and values that are some: a word on the goroutine's stack may lead a
// collection to one, which had then followed what lay there before.
func TestJITRestPoolHasValues(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Nothing overwritten, for what died is what the pool's objects lie on.
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Remembered: 1 << 30}}}.withNative(true))
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`const K = "a", from = { a: 1, b: 2, c: 3 };
		function rest(o, k) { const { [k]: _, ...x } = o; return x }
		function litter(n) { let l; for (let i = 0; i < n; i++) l = [{ p: {}, q: {} }, l && i % 50 ? l : null]; return l }
		var some;
		function rests(n) { let x; for (let i = 0; i < n; i++) x = rest(from, K); return x }
		rests(2000)`)
	v, err := r.Run(compileForTest(t, "from"))
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for range 20 {
		run("some = litter(3000); some = null")
		r.heap.CollectMajor()
		run("some = rests(3)")
		for e := r.objShape(v.Object()).side.rest; e != nil; e = e.next {
			pool := (*abi.ObjectPool)(e.pool)
			if pool == nil {
				continue
			}
			for _, p := range pool.Refs[:pool.Count] {
				vals := r.objVals(Object(p))
				if len(vals) != 2 {
					t.Fatalf("an object of the pool has %d values, want room for 2 in use", len(vals))
				}
				for i, v := range vals {
					seen++
					if v != Undefined {
						t.Fatalf("value %d of an object in the pool is %#x, want undefined", i, uint64(v))
					}
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("no object waited in the pool: the test does not come to what it is about")
	}
}
