//go:build quickjs_jit

package stdlib_test

import (
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// TestVMContextClosuresOfOtherCallers calls a function of one global object
// often from code of another, a node:vm context's from the host's and the
// host's from a context's, until the JIT has compiled it for that caller:
// the closures it makes, and what those make, are its own global's -- the
// this of a sloppy closure, its prototype, that of a literal, of an error
// thrown in it and of what new makes of it -- as in Node, and as without
// the JIT.
func TestVMContextClosuresOfOtherCallers(t *testing.T) {
	t.Parallel()
	const src = `
import("node:vm").then(({default: vm}) => {
	const PO = Object.getPrototypeOf, N = 30000;
	globalThis.where = "host";
	const cases = [
		["this", "return function () { return this.where }", (f, g) => f()],
		["this, Reflect.apply", "return function () { return this.where }", (f, g) => Reflect.apply(f, undefined, [])],
		["this, called with null", "return function () { return this.where }", (f, g) => f.call(null)],
		["this of a closure's closure", "return function () { return function () { return this.where } }", (f, g) => f()()],
		["prototype", "return function () {}", (f, g) => PO(f) === g.Function.prototype ? g.where : "other"],
		["new", "return function () {}", (f, g) => PO(PO(new f())) === g.Object.prototype ? g.where : "other"],
		["object", "return function () { return {a: k} }", (f, g) => PO(f()) === g.Object.prototype ? g.where : "other"],
		["array", "return function () { return [k] }", (f, g) => PO(f()) === g.Array.prototype ? g.where : "other"],
		["regexp", "return function () { return /x/ }", (f, g) => PO(f()) === g.RegExp.prototype ? g.where : "other"],
		["arguments", "return function () { return arguments }", (f, g) => PO(f()) === g.Object.prototype ? g.where : "other"],
		["TypeError", "return function () { try { null.x } catch (e) { return e } }", (f, g) => PO(f()) === g.TypeError.prototype ? g.where : "other"],
		["ReferenceError", "return function () { try { missing } catch (e) { return e } }", (f, g) => PO(f()) === g.ReferenceError.prototype ? g.where : "other"],
		["literal of the maker", "return {a: k}", (o, g) => PO(o) === g.Object.prototype ? g.where : "other"],
		["array of the maker", "return [k, k]", (o, g) => PO(o) === g.Array.prototype ? g.where : "other"],
	];
	// What a case makes, asked in the caller's code, and told by the maker's global.
	const loop = "(function (box, ask, g, want, N) { const make = k => box.mk(k); let bad = 0, first = ''; for (let i = 0; i < N; i++) { const v = ask(make(i), g); if (v !== want && bad++ === 0) first = i + ': ' + v } return bad ? bad + ' wrong, first ' + first : 'ok' })";
	for (const [name, body, ask] of cases) {
		const maker = "(function mk(k) { " + body + " })";
		const ctx = vm.createContext({});
		vm.runInContext("var where = 'context'", ctx);
		const inner = vm.runInContext("globalThis", ctx);
		const out = [];
		// The host calls the context's.
		out.push(vm.runInThisContext(loop)({ mk: vm.runInContext(maker, ctx) }, ask, inner, "context", N));
		// The context calls the host's.
		out.push(vm.runInContext(loop, ctx)({ mk: vm.runInThisContext(maker) }, ask, globalThis, "host", N));
		console.log(name + ": " + out.join(", "));
	}
}).catch(e => console.error(e && e.stack || e))`
	names := []string{"this", "this, Reflect.apply", "this, called with null", "this of a closure's closure", "prototype", "new", "object", "array", "regexp", "arguments", "TypeError", "ReferenceError", "literal of the maker", "array of the maker"}
	want := ""
	for _, n := range names {
		want += n + ": ok, ok\n"
	}
	for _, c := range []struct {
		name string
		opts []quickjs.Option
	}{
		{"interpreter", nil},
		{"jit", []quickjs.Option{quickjs.WithJIT()}},
		{"jit on the spot", []quickjs.Option{quickjs.WithJIT(), quickjs.WithJITBackground(false)}},
		{"optimizing tier alone", []quickjs.Option{quickjs.WithJIT(), quickjs.WithJITBaseline(false)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			out, errOut := run(t, stdlib.Config{}, src, c.opts...)
			if errOut != "" {
				t.Fatalf("stderr: %s", errOut)
			}
			if out != strings.TrimSuffix(want, "\n") {
				t.Errorf("got\n%s", out)
			}
		})
	}
}
