//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// TestJITFunctionsAlikeShareASnapshot holds a compile's snapshot to one for
// the functions of a template whose captured bindings answer what is asked of
// them alike, and to one for each that they answer otherwise: two functions of
// one template inlined in f, a and b, and how many snapshots its gathers make
// of them. Alike is the value each binding asked of gives -- the same
// constructor, receiver or function, not one of its layout -- and the kind of
// typed array it holds, or none; what no gather asked of may differ.
func TestJITFunctionsAlikeShareASnapshot(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const f = `
		function f(n) { let s = 0; for (let i = 0; i < n; i++) s += a(o, i, false) + b(o, i, false); return s }`
	for _, c := range []struct {
		name, src string
		want      int
	}{
		{"what they capture not asked", `
			function make(k) { return function (o, i) { return k + i } }
			const o = {}, a = make(1), b = make(2.5)`, 1},
		{"one constructor", `
			class P {}
			function make(K, k) { return function (o) { return o instanceof K ? k : 0 } }
			const o = new P(), a = make(P, 1), b = make(P, 2)`, 1},
		{"two constructors", `
			class P {}
			class Q {}
			function make(K) { return function (o) { return o instanceof K ? 1 : 0 } }
			const o = new P(), a = make(P), b = make(Q)`, 2},
		{"arrays of one type", `
			function make(t) { return function (o, i, on) { return on ? t[i] : i } }
			const o = {}, a = make(new Int8Array(4)), b = make(new Int8Array(8))`, 1},
		{"arrays of two types", `
			function make(t) { return function (o, i, on) { return on ? t[i] : i } }
			const o = {}, a = make(new Int8Array(4)), b = make(new Float64Array(4))`, 2},
		{"a receiver of two layouts", `
			function make(g) { return function (o, i, on) { return on ? g.x : i } }
			const o = {}, a = make({x: 1}), b = make({y: 1, x: 2})`, 2},
		{"two receivers of one layout", `
			function make(g) { return function (o, i, on) { return on ? g.x : i } }
			const o = {}, a = make({x: 1}), b = make({x: 2})`, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			jitDefaultsForTest(r)
			jitRunForTest(t, r, c.src+f+`
				for (let i = 0; i < 20; i++) f(300)`)
			if n := jitBuildsSameForTest(t, r, "f"); n != 2 {
				t.Errorf("%d callees inlined, want 2", n)
			}
			j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "f"))
			defer jit.PutWorkspace(j.w)
			a, err := r.Run(compileForTest(t, "a"))
			if err != nil {
				t.Fatal(err)
			}
			nodes, functions := 0, 0
			for _, n := range j.snap.s.walk.order {
				if n.cl != r.objFn(a.Object()).closure {
					continue
				}
				n.callees(func(x *jitWalkCallee) {
					functions++
					if x.s != nil && !x.shares {
						nodes++
					}
				})
			}
			if functions != 2 || nodes != c.want {
				t.Errorf("%d snapshots of %d functions, want %d of 2", nodes, functions, c.want)
			}
		})
	}
}
