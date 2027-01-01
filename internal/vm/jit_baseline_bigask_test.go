//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestBaselineBigIntAsksAtNextEdge: what an operator of BigInts in baseline code
// (nativeBLBig) allocates may have the heap ask for a collection, by the back edges'
// budget, which the code has in a register then: the request reaches it, and the
// clock falls by the edges run and no more. A loop with no call, for each operator's
// way: a word's (pureBigArith) and a longer one's (bigOp, bigBits).
func TestBaselineBigIntAsksAtNextEdge(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, op, a, b string }{
		{"word", "+", "1n << 60n", "3n"},
		{"word bits", "|", "1n << 60n", "3n"},
		{"long", "+", "1n << 70n", "3n"},
		{"long bits", "|", "1n << 70n", "3n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			baselineTierForTest(t)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			t.Cleanup(r.Close)
			run := func(src string) {
				t.Helper()
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			run("function loop(a, b, n) { for (var i = 0; i < n; i++) var s = a " + c.op + " b; return s }")
			const n = 1000000
			call := "loop(" + c.a + ", " + c.b + ", 1000000)"
			run(call)
			if jitGlobalClosureForTest(r, "loop").closureCode.jitBL == nil {
				t.Fatal("loop has no baseline code")
			}
			clock, minors := r.edgeClock(), r.heap.MemoryStats().MinorGCs
			run(call)
			if got := r.heap.MemoryStats().MinorGCs - minors; got < 3 {
				t.Fatalf("%d collections, the test needs some", got)
			}
			if fell := clock - r.edgeClock(); fell < n-1 || fell > n {
				t.Errorf("the clock fell by %d in %d turns", fell, n)
			}
		})
	}
}
