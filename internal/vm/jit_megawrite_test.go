//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// A store at a site that has met more layouts than its code holds is
// native code's by the megamorphic cache's entry, which Go fills where it
// makes the store for want of one: of a property an object has, past the
// abi.MaxScan ones native code looks through itself, and of one it adds,
// whether the site's own cache holds the layout or not. Of a layout it
// held, Go had filled none: such a store was Go's for good once a cycle of
// the collector's had emptied the cache, and of a large object's own
// property from the first.
func TestJITMegamorphicStoreFillsItsEntry(t *testing.T) {
	// Serial: forces collections and counts calls of Go.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const make = (k, n) => { const o = { ['q' + k]: 1 }; for (let i = 0; i < n; i++) o['p' + i] = i; return o };
		const own = (n, size) => { const os = Array.from({ length: n }, (_, k) => Object.assign(make(k, size), { z: 0 })); return count => Array.from({ length: count }, (_, i) => os[i % n]) };
		// Empty objects of n classes by turns, and the adders, closures of
		// one function: each adds to objects of a class of its own, which
		// its own cache holds from two calls the interpreter makes, and all
		// run the code compiled for a few of the classes.
		let adders;
		const empty = n => {
			const Cs = Array.from({ length: n }, () => class { });
			adders = Array.from({ length: n }, () => function (o, v) { o.z = v });
			Cs.forEach((C, k) => { for (let i = 0; i < 2; i++) adders[k](new C, i) });
			return count => Array.from({ length: count }, (_, i) => new Cs[i % n]);
		};
		function store(o, v) { o.z = v }
		let os;
		function stores(os) { for (let i = 0; i < os.length; i++) store(os[i], i); return os.at(-1).z }
		function adds(os) { for (let i = 0; i < os.length; i++) adders[i % adders.length](os[i], i); return os.at(-1).z + Object.keys(os[0]).length - 1 }
	`
	for _, marking := range []bool{false, true} {
		for _, n := range []int{5, 6, 8, 13} {
			for _, c := range []struct{ name, set, run string }{
				{"small", "const set = own(%d, 3)", "stores(os)"},
				{"large", "const set = own(%d, 12)", "stores(os)"},
				{"added", "const set = empty(%d)", "adds(os)"},
			} {
				t.Run(fmt.Sprintf("marking=%v/%s/%d", marking, c.name, n), func(t *testing.T) {
					// Serial: forces collections and counts calls of Go.
					if marking {
						jitMarkingForTest(t)
					}
					r := jitRuntimeForTest(t, Config{JIT: true})
					r.jitStress = jitStressConfig{}
					run := func(src string) {
						t.Helper()
						if _, err := r.Run(compileForTest(t, src)); err != nil {
							t.Fatal(err)
						}
					}
					run(setup)
					run(fmt.Sprintf(c.set, n))
					run("for (let i = 0; i < 5; i++) { os = set(20000); " + c.run + " }")
					for range 3 {
						run("os = set(10000)")
						// The collection it forces first empties the
						// megamorphic cache (turnCachesEmpty) and leaves the
						// sites' own.
						v, calls := jitCountGoCalls(t, r, c.run)
						if v.Number() != 9999 {
							t.Errorf("%s = %v, want 9999", c.run, v.Number())
						}
						if calls > 100 {
							t.Errorf("%d calls of Go for 10000 turns, want 100 at most", calls)
						}
					}
				})
			}
		}
	}
}
