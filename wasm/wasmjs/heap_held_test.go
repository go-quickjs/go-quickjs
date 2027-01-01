//go:build quickjs_wasm

package wasmjs_test

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestHeapWasmListsAreKept: what the bridge has converted for JavaScript, or read
// of it, is kept while it goes on with the rest. The object that stands for a
// struct is made by a call, at which a collection may come, and an import may be
// read by a getter. There are many of each, since a word left on the goroutine's
// stack keeps one or two.
func TestHeapWasmListsAreKept(t *testing.T) {
	t.Parallel()
	const pairs = 12
	many := func(s string) string { return strings.TrimSpace(strings.Repeat(s+" ", pairs)) }
	src := `(module
		(type $s (struct (field i64)))
		(import "m" "take" (func $take (param ` + many("i64 (ref $s)") + `) (result i32)))
		(import "m" "wait" (func $wait (param ` + many("i64 (ref $s)") + `) (result i32)))
		(global $n (mut i64) (i64.const 0x1000000000000000))
		(func $big (result i64) (global.set $n (i64.add (global.get $n) (i64.const 1))) (global.get $n))
		(func $new (result (ref $s)) (struct.new $s (global.get $n)))
		(func (export "of") (param (ref $s)) (result i64) (struct.get $s 0 (local.get 0)))
		(func (export "results") (result ` + many("i64 (ref $s)") + `) ` + many("(call $big) (call $new)") + `)
		(func (export "arguments") (result i32) ` + many("(call $big) (call $new)") + ` (call $take))
		(func (export "suspended") (result i32) ` + many("(call $big) (call $new)") + ` (call $wait)))`
	var consts strings.Builder
	consts.WriteString("(module\n")
	for i := range pairs {
		n := string(rune('a' + i))
		consts.WriteString(`(import "text" "constant ` + n + `" (global $c` + n + ` externref)) (import "m" "` + n + `" (global $m` + n + ` externref))
			(export "c` + n + `" (global $c` + n + `)) (export "m` + n + `" (global $m` + n + "))\n")
	}
	consts.WriteString(")")
	for _, tc := range []struct{ name, script string }{
		{"results", `check("results", e.results()); out = bad.join("; ") || "right"`},
		{"arguments", `e.arguments(); out = bad.join("; ") || "right"`},
		{"suspended", `(async () => { await WebAssembly.promising(e.suspended)(); out = bad.join("; ") || "right" })()`},
		{"string constants", `
			const from = {};
			for (let i = 0; i < 12; i++) {
				const n = String.fromCharCode(97 + i);
				Object.defineProperty(from, n, {get() { churn(); return "import " + n }});
			}
			const g = new WebAssembly.Instance(constants, {m: from}).exports;
			for (let i = 0; i < 12; i++) {
				const n = String.fromCharCode(97 + i);
				if (g["c" + n].value !== "constant " + n) bad.push("constant " + n + " is " + g["c" + n].value);
				if (g["m" + n].value !== "import " + n) bad.push("import " + n + " is " + g["m" + n].value);
			}
			out = bad.join("; ") || "right"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := newRuntime(t)
			if _, err := rt.Eval(`
				var pad, out, bad = [];
				var mod = new WebAssembly.Module(` + watBytes(t, src) + `);
				var constants = new WebAssembly.Module(` + watBytes(t, consts.String()) + `, {importedStringConstants: "text"});
				function churn() { for (let i = 0; i < 3; i++) pad = {i, s: "s" + i} }
				// Each pair is a number and a struct with the same.
				function check(what, l) {
					churn();
					for (let i = 0; i < l.length; i += 2)
						if (typeof l[i] !== "bigint" || l[i] !== e.of(l[i + 1])) bad.push(what + " " + i + ": " + String(l[i]));
					return 0;
				}
				var e = new WebAssembly.Instance(mod, {m: {
					take: (...l) => check("arguments", l),
					wait: new WebAssembly.Suspending(async (...l) => check("suspended", l)),
				}}).exports;`); err != nil {
				t.Fatal(err)
			}
			apitest.Heap(rt).SetChecks(heap.Checks{Stress: heap.StressMajor, Every: 1, Poison: true})
			if _, err := rt.Eval(tc.script); err != nil {
				t.Fatal(err)
			}
			if got := eval(t, rt, `out`); got != "right" {
				t.Error(got)
			}
		})
	}
}
