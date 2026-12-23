package regcomp_test

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bundletest"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// frozenSources have, between them, every part of a record that a frozen
// function may have.
var frozenSources = []string{
	`function f(a, b = a + 1, ...r) { var s = ""; for (var i = 0; i < a; i++) { s = "x" + s; s += b } return [s, r, () => s] }`,
	`function f(o) { with (o) { return function () { return x + (() => y)() } } }`,
	`function f(a, g = () => a) { var a = 2; { function g2() { return a } } return [a, g, g2] }`,
	`function f(f2 = () => f) { var f = 1; return f + f2 }`,
	`function f() { var a = arguments, n = a.length; return a[0] + a[1] + n }`,
	`function f(o) { for (let k of [k2 => o, o]) { try { return o.a } catch (e) { o.b = () => e } finally { o.c = 1 } } }`,
	`function f(B) { return class C extends B { #p = 1; static #q = 2; static s = 3; ["k"] = 4; static { this.t = 5 }
		constructor(a) { super(a); const g = () => super.m() } m() { return this.#p + C.#q } static #n() {} get v() { return #p in this } } }`,
	`function f(o) { const K = 4, S = "s", N = -1n, T = true; return () => { let r = undefined; return [K, S, N, T, null, r] } }`,
	`function f(n) { "use strict"; return n ? f(n - 1) : g(n) } function g(n) { "use strict"; if (n) return f(n); return n && g(n - 1) }`,
	`async function* f(x) { for await (const y of x) yield* y } const h = async (a, {b = a} = {}) => await b;`,
	`function f(n) { for (var i = 0; i < n; i++) { var g = function () { return 1 } } return g }`,
	`function f(s) { return s ? eval(s) : (() => tag` + "`a${s}b`" + `)() } function k() { return () => () => 1 }`,
	`"use strict"; var o = { m() { return () => super.x }, get a() { return function () { return new.target } }, [(() => 1)()](v) { return () => v } }`,
	"\ufeffvar é = function ñ(ü) { return () => ü + \"\\u00e9\" + 0.1 }; function u\\u0061() { return () => ua }",
}

// Every function that can be frozen comes back from its bytes as it was, its
// tables, its record and the functions it makes: those of the sources above
// and of the bundle corpus, where it is.
func TestFrozenFunctionsThawAsTheyWere(t *testing.T) {
	t.Parallel()
	freeze := func(t *testing.T, name, src string) {
		t.Helper()
		prog, err := parser.Parse(src, parser.Options{})
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		fn, err := compiler.Compile(prog, compiler.Options{Source: name, Text: src})
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		frozen, kept, bytes := regcomp.FreezeAll(t, fn)
		t.Logf("%.40q: %d functions in %d bytes, %d kept", name, frozen, bytes, kept)
		if frozen == 0 {
			t.Errorf("%q: no function frozen", name)
		}
	}
	for _, src := range frozenSources {
		freeze(t, src, src)
	}
	for _, b := range bundletest.All {
		t.Run(b.Name, func(t *testing.T) {
			t.Parallel()
			freeze(t, b.File, bundletest.Read(t, b))
		})
	}
}

// A function without locals comes back with the table of none it had, not
// with no table, and so do its constants, whole record and all else.
func TestFrozenFunctionWithoutLocals(t *testing.T) {
	t.Parallel()
	empty := 0
	for _, src := range []string{`function f() {}`, `function f() { return g() + 1.5 }`, `function f() { return this }`, `function f(a) { return a }`} {
		prog, err := parser.Parse(src, parser.Options{})
		if err != nil {
			t.Fatal(err)
		}
		main, err := compiler.Compile(prog, compiler.Options{Source: "s.js", Text: src})
		if err != nil {
			t.Fatal(err)
		}
		diff, locals := regcomp.ThawedAsItWas(t, main.Pool()[0].Fn)
		if diff != "" {
			t.Errorf("%q: %s", src, diff)
		}
		if locals != nil && len(locals) == 0 {
			empty++
		}
	}
	if empty == 0 {
		t.Error("no function had an empty table of locals, which this test is about")
	}
}

// A function's code compiled from its text thaws none of the functions
// written in it that the text says the end of: its methods and accessors, a
// class's or an object's. A class's constructor, whose text is the class's,
// and what the compiler makes of its fields it does, for the functions in
// them.
func TestCompilingAClassThawsNoMethod(t *testing.T) {
	t.Parallel()
	src := `function f(k) {
		class C { x = () => 1; constructor() { this.g = () => 2 } m() { return () => 3 } get a() { return () => 4 } static set b(v) { this.v = () => v } [k]() {} static { this.s = () => 5 } }
		return [C, { o() { return () => 6 }, get p() { return () => 7 }, set p({q}) { this.q = () => q } }, function inner() { return () => 8 }, () => () => 9]
	}`
	compile := func() *bytecode.Function {
		prog, err := parser.Parse(src, parser.Options{})
		if err != nil {
			t.Fatal(err)
		}
		main, err := compiler.Compile(prog, compiler.Options{Source: "s.js", Text: src})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range main.Pool() {
			if c.Fn != nil && c.Fn.Name == "f" {
				return c.Fn
			}
		}
		t.Fatal("no f")
		return nil
	}
	f, g := compile(), compile()
	regcomp.FreezeNow(f)
	if !f.Frozen() {
		t.Fatal("f cannot be frozen")
	}
	rc, want := f.RegCode(), g.RegCode()
	if rc == nil || want == nil || !slices.Equal(rc.Code, want.Code) {
		t.Fatalf("f compiles otherwise thawed:\n%v\n%v", rc, want)
	}
	frozen := 0
	for _, c := range rc.Constants {
		if c.Fn == nil || c.Fn.Text == "" || c.Fn.Kind == bytecode.KindConstructor {
			continue
		}
		if !c.Fn.Frozen() {
			t.Errorf("%s, %q, was thawed", c.Fn.Name, c.Fn.Text)
			continue
		}
		frozen++
	}
	if frozen != 9 {
		t.Errorf("%d functions are frozen, want 9", frozen)
	}
}
