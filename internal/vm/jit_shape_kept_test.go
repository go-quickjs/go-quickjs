//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

func init() {
	soon := func(r *Runtime) {
		r.jitCallThreshold, r.jitICThreshold = 1, 1
		r.jitStress = jitStressConfig{threshold: true}
	}
	baseline := &testConfig{}
	baseline.jit.baselineTier, baseline.jit.baselineOnly, baseline.jit.baselineFirst = true, true, true
	layoutTiers = append(layoutTiers,
		layoutTier{"baseline", Config{JIT: true, test: baseline}.withNative(true), soon},
		layoutTier{"optimizing", Config{JIT: true}.withNative(true), soon})
}

// Objects that the optimizing tier's code leaves unmade, made by Go where several
// frames of it leave, share a layout or have each its own: each is the prototype of
// what is made with it, and a read through one of them finds what its own chain has,
// after changes of the others and of the prototypes above them.
func TestObjectsMadeAtAnExitAreApart(t *testing.T) {
	t.Parallel()
	for _, made := range []string{"[d, 2]", "new Array(d, 2)", "{a0: d, length: 2}", "new K(d)"} {
		for _, room := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/room %v", made, room), func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.SetEvaluator(captureEvaluator)
				if !room {
					noRoomForTest(r)
				}
				re := r.NewRealm()
				held := r.NewRealmRoot(re)
				defer r.ReleaseHostRoot(held)
				run := func(src string) string {
					t.Helper()
					v, err := r.RunIn(re, compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return r.toGoString(t, v)
				}
				want := func(name, src, want string) {
					t.Helper()
					if got := run(src); got != want {
						t.Errorf("%s: %s, want %s", name, got, want)
					}
				}
				run(`class K { constructor(a) { this.a0 = a; this.length = 2 } }
					var kept = []
					function deep(d, leave) { const a = ` + made + `; let s = 0; if (d > 0) s = deep(d - 1, leave); if (leave) { kept.left = d; kept.push(a) } return s + a.length }`)
				for range 6 {
					run("deep(9, false)")
				}
				was := r.jit.materialized
				run("deep(9, true)")
				if n := r.jit.materialized - was; n != 10 && !strings.HasPrefix(made, "{") && !strings.HasPrefix(made, "new K") {
					t.Errorf("Go made %d of 10 objects that the code had left unmade", n)
				}
				// An object made of the first, read at sites of its own until they have what
				// they read; then the second is changed, and the others have theirs.
				run(`var up = Object.getPrototypeOf(kept[0]), top = Object.prototype, of = [], sites = []
					for (let i = 0; i < 40; i++) top["pad" + i] = i
					top.a = "top's a"; top.b = "top's b"
					function make(x) { of.push(Object.create(x)); sites.push([..."abc"].map(k => new Function("o", "return o." + k))) }
					function look() { let last; for (let i = 0; i < 100; i++) last = of.map((o, j) => sites[j].map(f => f(o)).join()); return [...new Set(last)].join("; ") }`)
				want("the first", "make(kept[0]); look()", "top's a,top's b,")
				if !room {
					r.shapes.held = 0
					sweepShapes[struct{}](r.shapes)
				}
				want("the others, the second changed", "kept[1].own = 1; kept.slice(1).forEach(make); look()", "top's a,top's b,")
				want("an object made with each of them as its prototype has it",
					"kept.map((x, i) => Object.getPrototypeOf(of[i]) === x).join()", strings.Repeat("true,", 9)+"true")
				want("a name on the prototype", "up.a = \"up's a\"; look()", "up's a,top's b,")
				want("data made an accessor", "Object.defineProperty(top, 'b', {get() { return 'got ' + typeof this }, configurable: true}); look()", "up's a,got object,")
				want("a name added at the top", "top.c = \"top's c\"; look()", "up's a,got object,top's c")
				want("an accessor made data", "Object.defineProperty(top, 'b', {value: 'data', configurable: true}); look()", "up's a,data,top's c")
				want("names taken away", "delete up.a; delete top.a; delete top.b; look()", ",,top's c")
				want("a name of the second's", "kept[0].own = 2; kept[1].b = 'its b'; look()", ",,top's c; ,its b,top's c")
				want("the prototype of the second changed", "Object.setPrototypeOf(kept[1], {c: 'other'}); look()", ",,top's c; ,its b,other")
				r.heap.CollectMajor()
				r.heap.VerifyHeap()
			})
		}
	}
}
