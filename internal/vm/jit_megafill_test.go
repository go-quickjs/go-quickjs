//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// A named site's fills each teach its function (jitLearned) until the one
// that takes it past its cases, after which the compile makes it
// megamorphic whatever it holds (jitCacheMegamorphic) and no fill moves
// the count; a keyed site's teach it until it gives up (maxCacheFills),
// and a private member's, compiled from its entries, at any count. Seven
// receivers of seven layouts, each the first of its layout at the site,
// with the native handlers and with the Go table.
func TestJITLearningPastCases(t *testing.T) {
	t.Parallel()
	const src = `
function named(o) { return o.x }
function keyed(o, k) { o[k] = 1 }
class A { #x = 1; static get(o) { return o.#x } }
var getX = A.get;
var classes = [A, class extends A { f1 = 0 }, class extends A { f2 = 0 }, class extends A { f3 = 0 },
	class extends A { f4 = 0 }, class extends A { f5 = 0 }, class extends A { f6 = 0 }];
function plain(i) { var o = {}; for (var j = 0; j < i; j++) o["p" + j] = j; o.x = i; return o }
`
	cases := []struct {
		name, fn, call string
		// counts says, for the n-th fill, whether it moves the count.
		counts func(n int) bool
	}{
		{"named", "named", "named(plain(%d))", func(n int) bool { return n <= 1+maxPolyEntries+1 }},
		{"keyed", "keyed", "keyed(plain(%d), 'x')", func(int) bool { return true }},
		{"private", "getX", "getX(new classes[%d]())", func(int) bool { return true }},
	}
	for _, native := range []bool{true, false} {
		for _, k := range cases {
			t.Run(fmt.Sprintf("%s/native=%v", k.name, native), func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
				// The interpreter alone: no compile, so that every fill is
				// its handlers'.
				r.SetJITWarmUp(1<<20, 1<<20)
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				cl := r.objFn(globalObject(r, k.fn)).closure
				fills := func() int {
					n := 0
					for i := range cl.ic {
						n = max(n, int(cl.ic[i].fills))
					}
					return n
				}
				for i := range 7 {
					was, count := fills(), cl.jitLearned
					if _, err := r.Run(compileForTest(t, fmt.Sprintf(k.call, i))); err != nil {
						t.Fatal(err)
					}
					n := fills()
					if n != was+1 {
						countFatalf(t, "receiver %d: the site's fills went from %d to %d, want one more", i, was, n)
					}
					if moved := cl.jitLearned != count; moved != k.counts(n) {
						countErrorf(t, "fill %d: the count of learnings moved %v, want %v", n, moved, k.counts(n))
					}
				}
				if r.jitLearns != 0 {
					t.Errorf("%d learnings left untold", r.jitLearns)
				}
			})
		}
	}
}

// The fill that takes a site past its cases counts as a learning even
// where what the site holds, entries and the entries it had before (seen),
// is the same after it: the site is compiled megamorphic from it, and
// fills after it count nothing, so a site whose crossing went uncounted
// would never have its function asked for that compile. f's site filled
// with four layouts, then with the first again, entry for entry.
func TestJITLearningCrossingCounted(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(1<<20, 1<<20)
	if _, err := r.Run(compileForTest(t, `function f(o) { return o.x }`)); err != nil {
		t.Fatal(err)
	}
	cl := r.objFn(globalObject(r, "f")).closure
	// f never runs, so that its caches learn from the fills below alone.
	r.regOf(cl)
	c := &cl.ic[0]
	var layouts [1 + maxPolyEntries]shape
	fill := func(i int) {
		learns := r.jitLearnsNow()
		r.fillCache(c, propCache{shape: &layouts[i], idx: 1, fills: c.fills + 1}, true)
		r.regFilled(cl, learns)
	}
	for i := range layouts {
		fill(i)
	}
	if jitCacheMegamorphic(c) {
		t.Fatalf("the site is megamorphic at %d fills, within its cases", c.fills)
	}
	var before jitHeld
	jitHeldOf(c, &before)
	count := cl.jitLearned
	fill(0)
	var after jitHeld
	jitHeldOf(c, &after)
	if !before.same(&after) {
		t.Fatal("the fill changed what the site holds: no test of a crossing that changes nothing else")
	}
	if !jitCacheMegamorphic(c) {
		t.Fatalf("the site is not megamorphic at %d fills", c.fills)
	}
	if cl.jitLearned == count {
		t.Error("the fill that took the site past its cases did not move the count of learnings")
	}
	count = cl.jitLearned
	fill(1)
	if cl.jitLearned != count {
		t.Error("a fill past the site's cases moved the count of learnings")
	}
}
