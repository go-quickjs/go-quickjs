//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"testing"
)

// TestJITChainLinks is TestChainLinks in the JIT's tiers.
func TestJITChainLinks(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "chain_links", "chainLinks()")
}

// TestJITChainLinksCells reads, in code compiled with the feedback of the
// runs before it, through a chain an object in the middle of which was given
// a prototype after the first reads: the code takes the chain by its cell,
// which a change of that prototype breaks, before the run and in the middle
// of its loop, and the answers are the Go table's, idle and while the
// collector marks. The read alternates with one of an object's own x, the
// last its cache is filled with: a site whose cache is left at the entry
// of a chain deeper than two is compiled as a megamorphic one
// (megamorphicOf), which takes no cell.
func TestJITChainLinksCells(t *testing.T) {
	t.Parallel()
	js, err := os.ReadFile("testdata/chain_links.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js) + `
var P = { x: 1, w: 0 }, own = { x: 2 };
link(P, o => o.x);
function work(n, at) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		if (i === at) { delete P.x; Object.defineProperty(P, 'w', { get() { return 3 } }) }
		var v = (i & 1 ? own : O2).x;
		s += (v === undefined ? 10 : v) + O2.w;
	}
	return s;
}
''`
	regBothMarkingNative(t, func(t *testing.T) {
		ref := newTestRuntime(t, Config{}.withNative(false))
		defer ref.Close()
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		show := func(r *Runtime, code string) string {
			t.Helper()
			v, err := r.Run(compileForTest(t, code))
			if err != nil {
				t.Fatalf("%s: %v", code, err)
			}
			return r.strGo(v.String())
		}
		show(ref, src)
		show(r, src)
		for range 2 {
			show(r, "var t = 0; for (var j = 0; j < 300; j++) t += work(20, -1); '' + t")
		}
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
		e := r.objFn(fn.Object()).closure.closureCode.jitReg
		if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
			t.Fatalf("work has no valid code that takes a chain by its cell: %+v", e)
		}
		for _, code := range []string{"'' + work(200, 150)", "P.x = 5; '' + work(200, -1)"} {
			if got, want := show(r, code), show(ref, code); got != want {
				t.Fatalf("%s: %s, want the Go table's %s", code, got, want)
			}
		}
		if !e.invalid {
			t.Error("the change left work's code valid")
		}
	})
}
