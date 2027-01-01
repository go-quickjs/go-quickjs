//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// byTemplateProgram is a program a host keeps and runs again, its code in a
// function as a bundle's is: each run makes aa and ob anew, which nothing
// reaches once the run is over, and ob, which works a little first, calls
// aa in tail position at every call.
const byTemplateProgram = `
String((function () {
	function aa(a, b) { var s = 0; for (var k = 0; k < 3; k++) s += a * k + b; return s }
	function ob(a, b) { var t = 0; for (var j = 0; j < 4; j++) t += (a ^ j) & 7; if (t < 0) return 0; return aa(a + t, b) }
	var s = 0
	for (var i = 0; i < 400; i++) s = (s + ob(i, 1)) | 0
	return s
})())`

// A kept program's call of a function of its own -- a closure each run
// makes anew, of one template -- is learned by its code once the site has
// met a second run's (jitRegSameTemplate), as V8's call feedback goes to
// the closure's feedback cell: ob's code is native from the second run, and
// leaves at its call of aa in no later run. Its parked code holds no run's
// aa, so that a collection between runs, which frees the run's, lets it be
// put back as it was: before, the call checked aa's object, left native code
// once a run, and the parked code, holding the last run's aa, was let go of
// where a collection had freed it -- ob then compiled again with what it had
// learned forgotten, every call of aa a call through Go (the fresh suite's
// ProgramBundle, React DOM's renderer).
func TestJITKeptProgramCallsByTemplate(t *testing.T) {
	// Serial: forces collections (runtime.GC), each a cycle over the
	// whole process's heap, which beside the parallel tests scans
	// theirs too and stalls them.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	want := jitInWantForTest(t, "", byTemplateProgram)
	regBothMarking(t, func(t *testing.T) {
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
		jitDefaultsForTest(r)
		fn := compileForTest(t, byTemplateProgram)
		exitsOf := func() (exits, native uint64, status string) {
			for _, f := range r.JITReport() {
				if f.Name == "ob [reg]" {
					return f.Hosts + f.Guards + f.Ended, f.Native, f.Status
				}
			}
			return 0, 0, ""
		}
		run := func() {
			t.Helper()
			v, err := r.Run(fn)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		}
		for range 3 {
			run()
		}
		exits, native, status := exitsOf()
		if status != "native" || native == 0 {
			t.Fatalf("ob after three runs: %s, %d runs native", status, native)
		}
		flushed := r.JITCacheCounts()
		for k := range 8 {
			// A collection between runs frees the last run's closures.
			runtime.GC()
			run()
			e, n, st := exitsOf()
			if e != exits {
				t.Errorf("run %d: ob left its code %d times, want none after its second run's", k+4, e-exits)
			}
			if st != "native" || n <= native {
				t.Errorf("run %d: ob %s, %d runs native, %d before", k+4, st, n, native)
			}
			exits, native = e, n
		}
		if n := r.JITCacheCounts() - flushed; n != 0 {
			t.Errorf("%d codes let go of between runs, want none: ob's parked code held no run's closure", n)
		}
		if e := regEntryNamedForTest(r, "ob"); e == nil || e.life == nil {
			t.Fatal("ob has no code")
		} else {
			// Learned by its code alone: no run's aa as a target of its own,
			// which the code compiled from it would check by its object and
			// hold, as each compile from the site's cache had added before.
			byCode, byObject := 0, 0
			for _, x := range e.life.nativeCalls {
				if cl := x.closure(); cl != nil && cl.fn.Name == "aa" {
					if x.byCode {
						byCode++
					} else {
						byObject++
					}
				}
			}
			if byCode != 1 || byObject != 0 {
				t.Errorf("ob's call of aa learned by its code %d times, by a run's object %d times; want once by its code", byCode, byObject)
			}
		}
	})
}

// Closures of one template that differ in what their code reads of them --
// captured bindings, a method's home object, an arrow's this -- called from
// one site in turn, which learns them by their code (jitRegSameTemplate):
// each call gets its own closure's, the native call giving the callee the
// closure it called (mir's byCode), and none is inlined, whose body would
// read the closure the site learned (jitInlineTarget refuses a target
// checked by its code).
func TestJITByTemplateClosuresDiffer(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
	function mk(k) { return function g(x) { return x + k } }
	var g1 = mk(1), g2 = mk(100)
	function base(v) { return { v: v } }
	function mkM(p) { return { __proto__: p, m() { return super.v } } }
	var m1 = mkM(base(7)), m2 = mkM(base(70))
	function mkA(o) { return (function () { return () => this.w }).call(o) }
	var a1 = mkA({ w: 3 }), a2 = mkA({ w: 30 })
	function site(f, x) { return f(x) }
	function msite(o) { return o.m() }
	function drive(n) {
		var s = 0
		for (var i = 0; i < n; i++) {
			s += site(i & 1 ? g1 : g2, i)
			s += msite(i % 3 ? m1 : m2)
			s += site(i & 2 ? a1 : a2, 0)
		}
		return s
	}`
	const src = "'' + drive(3000)"
	want := jitInWantForTest(t, setup, src)
	regBothMarking(t, func(t *testing.T) {
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
		jitDefaultsForTest(r)
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		}
		// A call's target learned by its code is called, never inlined: an
		// inlined body would read the closure the site learned. (A method
		// read's own inlining, msite's of m, checks the method it read,
		// which holds for that closure alone.)
		byCode := 0
		for _, name := range []string{"site", "drive"} {
			e := regEntryNamedForTest(r, name)
			if e == nil || e.life == nil {
				// Whether site has code goes by which of its callees its
				// cache holds as its budget ends, one with code or one
				// without (jitRegCallsNatively), and the polls a collection
				// asks for move that.
				countErrorf(t, "%s has no code", name)
				continue
			}
			for _, x := range e.life.nativeCalls {
				if !x.byCode || x.closure() == nil {
					continue
				}
				byCode++
				if e.keep == nil {
					continue
				}
				for _, cl := range e.keep.inlined {
					if cl.fn == x.closure().fn {
						t.Errorf("%s inlined %q, which it calls by its code", name, cl.fn.Name)
					}
				}
			}
		}
		if byCode == 0 {
			countErrorf(t, "no call learned its target by its code")
		}
	})
}
