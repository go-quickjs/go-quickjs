//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// The tier trace names a property site's deoptimization by what the site
// was when the code was compiled (jitTierDeoptWhy): a miss at a site
// compiled for a shape is mono, whatever the site's own cache holds by
// then -- here nothing, as a site's compiled from what its runs inlined in
// a caller learned; one at a write the code was compiled with no feedback
// for is unfed. Named by the cache
// alone, the miss had been unfed too, and Octane's Typescript's 82
// "unfed" deoptimizations were nearly all misses at fed sites.
func TestJITDeoptNamedBySiteAtCompile(t *testing.T) {
	const src = `
		function mk() {
			return function get(o) {
				var s = 0;
				for (var i = 0; i < 2; i++) s = (s + i) | 0;
				return (o.a + s) | 0;
			};
		}
		var g1 = mk(), B = { b: 0, a: 2 };
		function call(o, k) {
			var s = 0;
			for (var i = 0; i < 2; i++) s = (s + i) | 0;
			if (k > 0) o.c = s;
			return s;
		}
		var target = { a: 1 };
	`
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			nativeForTest(t, native)
			regBothMarking(t, func(t *testing.T) {
				events := jitTierTraceForTest(t)
				r := jitRuntimeForTest(t, Config{JIT: true})
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				run := func(code string, want float64) {
					t.Helper()
					v, err := r.Run(compileForTest(t, code))
					if err != nil || v.Number() != want {
						t.Fatalf("%s = %v, %v; want %v", code, v, err, want)
					}
				}
				for range 8 {
					run(`g1({ a: 1 })`, 2)
				}
				// The site's own cache holding no shape, as one whose code was
				// compiled from what its runs inlined in a caller learned,
				// its own cache never filled: the code, compiled for the
				// first receiver's shape, misses at another's.
				g1 := r.objFn(r.objGetOwn(r.global, r.atoms.intern("g1")).value().Object()).closure
				copy(g1.ic, newPropCaches(len(g1.ic)-1))
				run(`g1(B)`, 3)
				for range 8 {
					run(`call(target, 0)`, 1)
				}
				run(`call(target, 1)`, 1)
				var get, write string
				for _, e := range *events {
					if !e.Deopt {
						continue
					}
					switch e.Func.Name {
					case "get":
						get = e.Reason
					case "call":
						write = e.Reason
					}
				}
				if get != "read/mono" {
					t.Errorf("get's miss at a site compiled for a shape named %q, want read/mono (%s)", get, jitTierLines(*events))
				}
				if write != "write/unfed" {
					t.Errorf("call's deoptimization at a write compiled with no feedback named %q, want write/unfed (%s)", write, jitTierLines(*events))
				}
			})
		})
	}
}
