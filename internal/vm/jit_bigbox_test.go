//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITBoxesBigIntsNatively checks that optimized code makes the BigInts of
// one digit that no value holds itself on the engine heap, with a call of Go
// only where a block of the heap has no room: of Uint64s and of Int64s of both
// signs, the ends of their ranges and the values next to what a value holds
// itself, each as the interpreter has it; and that a runtime with a memory
// limit answers the same.
func TestJITBoxesBigIntsNatively(t *testing.T) {
	t.Parallel()
	const setup = `
const u = [0n, 1n, (1n << 49n) - 1n, 1n << 49n, (1n << 49n) + 1n, (1n << 50n), (1n << 63n) - 1n, 1n << 63n, (1n << 64n) - 1n]
const s = [0n, -1n, (1n << 49n) - 1n, 1n << 49n, -(1n << 49n), -(1n << 49n) - 1n, (1n << 63n) - 1n, -(1n << 63n), 1n - (1n << 63n)]
const out = new Array(64).fill(0n)
function unsigned(n, k) { for (let i = 0; i < n; i++) out[i & 63] = BigInt.asUintN(64, u[i % 9] + k); return out.join() }
function signed(n, k) { for (let i = 0; i < n; i++) out[i & 63] = BigInt.asIntN(64, s[i % 9] + k); return out.join() }
`
	for _, name := range []string{"unsigned", "signed"} {
		for _, limit := range []int64{0, 1 << 30} {
			run := func(r *Runtime, src string) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			plain := newTestRuntime(t, Config{})
			defer plain.Close()
			run(plain, setup+`""`)
			r := jitRuntimeForTest(t, Config{JIT: true, MemoryLimit: limit})
			run(r, setup+`""`)
			for range 3 {
				run(r, name+"(9000, 0n)")
			}
			for _, k := range []string{"0n", "1n", "-1n"} {
				calls := r.jit.goCalls
				src := name + "(9000, " + k + ")"
				if got, want := run(r, src), run(plain, src); got != want {
					t.Fatalf("limit %d: %s: compiled %s, the interpreter %s", limit, src, got, want)
				}
				if n := r.jit.goCalls - calls; limit == 0 && n > 60 {
					t.Errorf("%s: %d calls of Go for 9000 BigInts, want one a block", src, n)
				}
			}
			if e, _ := jitStatsOfForTest(r, jitGlobalClosureForTest(r, name)); e == nil {
				t.Fatalf("%s was not compiled", name)
			}
		}
	}
}
