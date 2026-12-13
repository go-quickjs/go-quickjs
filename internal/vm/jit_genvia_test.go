//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strconv"
	"strings"
	"testing"
)

// jitGenViaScript is TestJITGenericCallThrough's: G.call(x, a) at one site
// of four functions, two sloppy and two strict, and five receivers -- an
// object, a number, undefined, null and a string -- each function telling
// the receiver it was given.
const jitGenViaScript = `
	function sl0(a) { return (this === globalThis ? "g" : typeof this) + a; }
	function sl1(a) { return (this === globalThis ? "G" : typeof this) + (a + 1); }
	function st0(a) { "use strict"; return (this === undefined ? "u" : this === null ? "n" : typeof this) + a; }
	function st1(a) { "use strict"; return (this === undefined ? "U" : this === null ? "N" : typeof this) + (a + 1); }
	var fs = [sl0, st0, sl1, st1];
	var xs = [{}, 7, undefined, null, "s"];
	function run(n) {
		var out = "";
		for (var i = 0; i < n; i++) out += fs[i % 4].call(xs[i % 5], i % 3) + ",";
		return out;
	}
	function count(n) {
		var k = 0;
		for (var i = 0; i < n; i++) k += fs[i % 4].call(xs[i % 5], i % 3).length;
		return k;
	}`

// jitGenViaWant is run(n) of jitGenViaScript, worked out as the language
// says: a sloppy function's this an object -- a primitive boxed, undefined
// and null the global object -- and a strict one's the receiver as it is.
func jitGenViaWant(n int) string {
	var b strings.Builder
	for i := range n {
		f, x, a := i%4, i%5, i%3
		sloppy := f == 0 || f == 2
		if f >= 2 {
			a++
		}
		var this string
		switch {
		case sloppy && (x == 2 || x == 3):
			this = "g"
			if f == 2 {
				this = "G"
			}
		case sloppy:
			this = "object"
		case x == 0:
			this = "object"
		case x == 1:
			this = "number"
		case x == 2:
			this = "u"
			if f == 3 {
				this = "U"
			}
		case x == 3:
			this = "n"
			if f == 3 {
				this = "N"
			}
		default:
			this = "string"
		}
		b.WriteString(this + strconv.Itoa(a) + ",")
	}
	return b.String()
}

// TestJITGenericCallThrough checks that G.call(x, ...) at a site that has
// met several functions G is made natively through G's link (mir's
// genericViaCallee and genericCheck), x the callee's receiver, rather than
// by Go at every call, and that every receiver is the one the language
// gives: a strict function's x as it is, a sloppy one's an object, a
// primitive boxed and undefined or null the global object -- which Go
// makes, at the call the generic check leaves to it. Such a site had been
// compiled as a call of Go: Web Tooling's acorn made 155,000 a run.
func TestJITGenericCallThrough(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, jitGenViaScript, "run(40)", "count(3000)", "run(40)", "count(3000)", "run(40)", "count(3000)", "run(400)")
	for _, n := range []int{20, 400} {
		v, err := r.Run(compileForTest(t, "run("+strconv.Itoa(n)+")"))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := v.String().Go(), jitGenViaWant(n); got != want {
			t.Fatalf("run(%d) = %q, want %q", n, got, want)
		}
	}
	r.SetJITReport(true)
	before := r.RegNativeStats().GoCallOps["call_method_w->call"]
	const calls = 4 * 3000
	for range 4 {
		if _, err := r.Run(compileForTest(t, "count(3000)")); err != nil {
			t.Fatal(err)
		}
	}
	// The strict functions' calls, half of them, and the sloppy ones' of
	// an object receiver, a tenth, natively: Go's are the sloppy ones' of
	// a primitive, undefined or null, which it coerces -- 4,800 of the
	// 12,000, where the base had made 10,278.
	st := r.RegNativeStats()
	t.Logf("entries %d, calls of Go %v, host exits %v", st.Entries, st.GoCallOps, st.HostOps)
	if d, most := st.GoCallOps["call_method_w->call"]-before, uint64(calls*2/5+calls/20); d > most {
		t.Errorf("G.call(x, a): %d calls of Go over %d calls, want at most %d", d, calls, most)
	}
}
