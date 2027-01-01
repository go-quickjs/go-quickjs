//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// What the JIT has a function remember of young objects is listed as its
// caches are (TestYoungCachesListed).
func TestYoungCachesListedJIT(t *testing.T) {
	t.Parallel()
	cases := append([]youngCacheCase{
		{"a callee of an earlier turn", "the record of an earlier turn's calls", "call", []string{`
		var call = function (f) { return f(3) };
		var fill = function () { var k = 2; var f = function (x) { var a = [x]; return a[0] * k }; for (var i = 0, s = 0; i < 20; i++) s += call(f); return s };
		fill() + ""`, `minorGC(); "," + fill()`}, "120,120"},
		{"what a call site learned", "the JIT's call feedback", "call", []string{`
		function call(f) { return f(3) }
		function fill(k) {
			var f = function (x) { var a = [x]; return a[0] * k }, g = function (x) { var b = [k]; return b[0] * x };
			for (var i = 0, s = 0; i < 20; i++) s += call(f) + call(g);
			return s }
		var a = fill(2); minorGC(); a + "," + fill(2)`}, "240,240"},
		{"a holder past two prototypes", "the property cache", "read", []string{`
		function read(o) { return o.x }
		function fill() {
			class A { get w() { return 2 } } A.prototype.x = 1;
			class B extends A {} class C extends B {} class D extends C {}
			for (var i = 0, s = 0; i < 40; i++) s += read(new D);
			return s }
		var a = fill(); minorGC(); a + "," + fill()`}, "40,40"},
		{"an addition under many prototypes", "the property cache", "add", []string{`
		function add(o) { o.y = 4; return o.y }
		function fill() { var p = {}; for (var i = 0; i < 5; i++) p = Object.create(p); for (var i = 0, s = 0; i < 40; i++) s += add(Object.create(p)); return s }
		var a = fill(); minorGC(); a + "," + fill()`}, "160,160"},
		{"an object's own getter", "the property cache", "read", []string{`
		function read(o) { return o.x }
		function fill() { var o = { v: 1, get x() { return this.v } }; for (var i = 0, s = 0; i < 40; i++) s += read(o); return s }
		var a = fill(); minorGC(); a + "," + fill()`}, "40,40"},
	}, youngCacheCases...)
	testYoungCaches(t, cases, true, func(t *testing.T) *Runtime {
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		jitDefaultsForTest(r) // the handlers fill the caches before a compile
		return r
	})
	if jitStressDefault != (jitStressConfig{}) {
		testYoungCaches(t, cases, false, func(t *testing.T) *Runtime { return newTestRuntime(t, Config{JIT: true}) })
	}
}

// A collection that takes dead entries from a function's caches is no change
// of what the function learned: one that spends its budget toward its
// compile goes on with it. Counted as one, a function that met objects that
// die began its budget again at each collection.
func TestSweepIsNoLearning(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `
		function read(o) { return o.x }
		for (var i = 0; i < 3; i++) { let F = function () { this.y = 1 }; F.prototype.x = 1; read(new F) }`)); err != nil {
		t.Fatal(err)
	}
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("read")).value().Object()).closure
	learned, site := cl.jitLearned, &cl.ic[len(cl.ic)-1]
	if learned == 0 || site.shape == noShape {
		t.Fatal("read learned nothing")
	}
	r.heap.CollectMajor()
	if site.shape != noShape {
		t.Fatal("the collection took nothing of read's site")
	}
	if cl.jitLearned != learned {
		t.Errorf("the collection counted as %d changes of what read learned, want none", cl.jitLearned-learned)
	}
}
