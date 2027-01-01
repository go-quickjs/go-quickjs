//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestJITRefsAreUntagged: compiled code makes an address of a Ref by an
// index, which a Value's word, its tag in the upper half, may not be
// (abi.Encoding's CheckRefs). Each case reads through words that are Values,
// in the code of a heap that checks what is done to it, where a tag taken
// for part of a Ref traps.
func TestJITRefsAreUntagged(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ name, src string }{
		{"equal strings", `
			var a = [], b = [];
			for (var i = 0; i < 8; i++) { a.push("k" + (i & 3) + "\u0100".repeat(i & 1)); b.push("k" + (i % 3) + "\u0100".repeat(i & 1)) }
			function f(i) { return a[i & 7] === b[i & 7] ? 1 : a[i & 7] == b[i * 3 & 7] ? 2 : 0 }`},
		{"equal to null", `
			var v = [{}, null, [], undefined, "s", 0, f, 1n];
			function f(i) { var x = v[i & 7], y = v[i * 5 & 7]; return (x == null ? 1 : 0) + (y != null ? 2 : 0) + (x == y ? 4 : 0) }`},
		{"truth", `
			var v = ["", "s", {}, 0, [], 1n, 0n, null, 2, "", undefined, f, NaN, Symbol(), true, false];
			function f(i) { var x = v[i & 15]; return (x ? 1 : 0) + (!v[i * 7 & 15] ? 2 : 0) + ((x && "a") ? 4 : 0) + ((v[i & 1]) ? 8 : 0) }`},
		{"string sums", `
			var v = ["ab", 3, "\u0100", 1.5, "x".repeat(40), -7, "", 1e21];
			function f(i) { var x = v[i & 7], y = v[i >> 3 & 7], s = x + "-" + y + i; return s.length + (x + y + "").length }`},
		{"accessors", `
			class A { constructor(n) { this.n = n } get g() { return this.n + 1 } set g(v) { this.n = v } }
			var o = new A(1), p = { n: 4, get g() { return this.n * 2 } };
			function f(i) { o.g = i & 15; return o.g + p.g }`},
		{"cursors", `
			var a = [1, 2, 3], m = new Map([[1, 2], [3, 4]]);
			function* gen(n) { for (var i = 0; i < n; i++) yield i }
			function f(i) {
				var s = 0;
				for (var x of a) s += x;
				for (var [k, w] of m) s += k * w;
				for (var y of gen(i & 3)) s += y;
				for (var z of m.keys()) { s += z; if (i & 1) break }
				var [p, q] = a;
				return s + p + q;
			}`},
		{"for-in", `
			var o = { a: 1, b: 2, c: 3 }, d = { x: 5, y: 6 };
			function f(i) { var s = 0; for (var k in i & 1 ? o : d) s += (i & 1 ? o : d)[k]; return s }`},
		{"bigints", `
			var v = [1n, 1n << 50n, -(1n << 60n), (1n << 63n) - 1n];
			function f(i) { var x = v[i & 3], y = BigInt.asIntN(64, x * 3n + 1n); return Number(BigInt.asUintN(64, y ^ x) & 1023n) + (x < y ? 1 : 0) }`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			src := c.src + `
				var sum = 0;
				for (var i = 0; i < 6000; i++) sum = (sum * 31 + f(i)) % 1000003;
				sum`
			eval := func(cfg Config) (*Runtime, float64) {
				r := newTestRuntime(t, cfg)
				t.Cleanup(func() { r.Close() })
				r.SetJITWarmUp(8, 8)
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r, v.Number()
			}
			_, want := eval(Config{})
			r, got := eval(Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
			if got != want {
				t.Errorf("%v with the JIT, want %v", got, want)
			}
			if !r.jit.enc.CheckRefs {
				t.Error("the code does not check its Refs")
			}
			if s := r.JITStats(); s.Compiled == 0 {
				t.Error("nothing was compiled: the test tests nothing")
			}
		})
	}
}
