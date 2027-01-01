package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// What a function is given after it was made is kept though a collection
// came between, after which the function is old and a minor collection does
// not look at it: a class's field initializer, which is given once the
// elements' computed keys ran, a method's home object, and the this an
// arrow made before super() shares with the constructor, bound by a native
// parent's construction, by a parent that returns an object of its own, by
// a super() in the arrow itself, and as an async arrow waits. Each minor is
// checked against a trace of everything.
func TestFunctionPartsGivenLate(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native handlers %v", native), func(t *testing.T) {
			t.Parallel()
			functionPartsGivenLate(t, Config{}.withNative(native), func(*Runtime) {})
		})
	}
}

// functionPartsGivenLate runs TestFunctionPartsGivenLate's scripts, each in
// a runtime of cfg that setup is given first.
func functionPartsGivenLate(t *testing.T, cfg Config, setup func(*Runtime)) {
	test := *cfg.test
	test.heapChecks = &heap.Checks{VerifyMinor: true, Poison: true}
	cfg.test = &test
	for _, c := range []struct{ name, src, want string }{
		{"a field initializer", `
			function make(v) { return class { [(minorGC(), "a")] = v; [(minorGC(), "b")] = "b" + v } }
			var C = make(3); minorGC(); minorGC(); churn();
			var o = new C; o.a + o.b`, "3b3"},
		{"a home object", `
			function make(v) { return class extends B { [(minorGC(), "m")]() { return super.v() + v } static { minorGC() } } }
			class B { v() { return "v" } }
			var C = make(3); minorGC(); minorGC(); churn(); new C().m()`, "v3"},
		{"a native parent's object", `
			var get;
			function run(v) { new M(v) }
			class M extends Map { constructor() { get = () => this; minorGC(); super([[1, 2]]) } }
			run(); minorGC(); churn(); String(get().get(1))`, "2"},
		{"a parent's own object", `
			var get;
			function run(v) { new M(v) }
			class P { constructor(v) { return { v } } }
			class M extends P { constructor(v) { get = () => this; minorGC(); super(v) } }
			for (var i = 0, s = ""; i < 20; i++) { run("v" + i); minorGC(); churn(); s += get().v }
			s`, "v0v1v2v3v4v5v6v7v8v9v10v11v12v13v14v15v16v17v18v19"},
		{"a second super() after one that threw", `
			var get, fail = true;
			function run(v) { new M(v) }
			class P { constructor(v) { if (fail) throw 1; this.v = v } }
			class M extends P { constructor(v) {
				get = () => this; minorGC();
				fail = true; try { super(v) } catch { minorGC() }
				fail = false; super(v) } }
			for (var i = 0, s = ""; i < 20; i++) { run("v" + i); minorGC(); churn(); s += get().v }
			s`, "v0v1v2v3v4v5v6v7v8v9v10v11v12v13v14v15v16v17v18v19"},
		{"a super() in the arrow", `
			var get;
			function run(v) { new M(v) }
			class M extends Array { constructor() { var bind = () => super(1, 2, 3); get = () => this; minorGC(); bind() } }
			run(); minorGC(); churn(); get().join()`, "1,2,3"},
		{"an async arrow that waits", `
			var out = "", go;
			function run() { new M }
			class M extends Array { constructor() { (async () => { await new Promise(r => go = r); out += this.join() })(); minorGC(); super(1, 2, 3) } }
			run(); minorGC(); churn(); go(); go = null; Promise.resolve().then(() => 0).then(() => 0); ""`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			setup(r)
			installHeapGC(t, r)
			got, err := r.Run(compileForTest(t, `
					function churn() { for (var i = 0, a = []; i < 200; i++) a.push({ i, s: "churn" + i }); return a.length }
					`+c.src))
			if err != nil {
				t.Fatal(err)
			}
			if s := r.toGoString(t, got); s != c.want {
				t.Errorf("got %q, want %q", s, c.want)
			}
			if err := r.DrainJobs(); err != nil {
				t.Fatal(err)
			}
			if v, err := r.Run(compileForTest(t, `typeof out === "string" ? out : "1,2,3"`)); err != nil || r.toGoString(t, v) != "1,2,3" {
				t.Errorf("the async arrow's this: got %v, %v", v, err)
			}
		})
	}
}
