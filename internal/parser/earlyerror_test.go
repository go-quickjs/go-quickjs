package parser

import "testing"

// The early errors the parser reports that the compiler's walk reported
// before it: the walk compiles a function only when it is reached, and the
// parser reads every function's text. Each case's message and position are
// what the walk reported.
func TestEarlyErrorsOnceTheWalks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		src       string
		module    bool
		eval      bool
		msg       string
		line, col int
	}{
		{src: "class C { #x; m() { delete this.#x } }", msg: "a private name cannot be deleted: #x", line: 1, col: 21},
		{src: "class C { #x; m() {\n  return () => delete this?.#x } }", msg: "a private name cannot be deleted: #x", line: 2, col: 16},
		{src: "class C { #x; m(o) { function f() { delete o.p.#x } } }", msg: "a private name cannot be deleted: #x", line: 1, col: 37},
		{src: "function f() { return `a\\u{g}b` }", msg: "invalid escape sequence in template literal", line: 1, col: 23},
		{src: "class C { m(o) { return function () { return o.#y } } }", msg: "private name #y is not declared in an enclosing class", line: 1, col: 46},
		{src: "class C { #x; m() { class D { n(o) { return #x in o && #z in o } } } }", msg: "private name #z is not declared in an enclosing class", line: 1, col: 56},
		{src: "class C { m(o) { return o.#later } #later }", msg: "", line: 0, col: 0},
		{src: "function f() { return ({ a, b = 1 }) }", msg: "unsupported expression *ast.AssignPattern", line: 1, col: 29},
		{src: "function f(o) { ({ a, b = 1 } = o); [{ c = 2 }] = o; return ({ d = 3 }) => d }", msg: "", line: 0, col: 0},
		{src: "var x;\nexport { x as z };\nexport { x as z };", module: true, msg: "duplicate export \"z\"", line: 3, col: 10},
		{src: "export { missing };", module: true, msg: "\"missing\" is not declared in this module", line: 1, col: 10},
		{src: "import { eval } from \"m\";", module: true, msg: "cannot import as \"eval\"", line: 1, col: 1},
		{src: "function x() {}\n{ var x; }", module: true, msg: "identifier \"x\" has already been declared", line: 2, col: 1},
		{src: "function f() {\n  { let x; { var [y, x] = o } } }", msg: "identifier \"x\" has already been declared", line: 2, col: 18},
		{src: "function f() { for (let i of a) { var i } }", msg: "identifier \"i\" has already been declared", line: 1, col: 39},
		{src: "function f() { try {} catch (e) { var e } }", msg: "", line: 0, col: 0},
		{src: "var g;\nlet g;", msg: "identifier \"g\" has already been declared", line: 1, col: 5},
		{src: "function f() { { let x; class x {} } }", msg: "identifier \"x\" has already been declared", line: 1, col: 25},
		{src: "function f() { { function g() {} let g; } }", msg: "identifier \"g\" has already been declared", line: 1, col: 18},
		{src: "function f() { { function g() {} function g() {} } }", msg: "", line: 0, col: 0},
		{src: "'use strict'; function f() { { function g() {} function g() {} } }", msg: "identifier \"g\" has already been declared", line: 1, col: 48},
		{src: "function f() { { async function g() {} function g() {} } }", msg: "identifier \"g\" has already been declared", line: 1, col: 40},
		{src: "function f(a) {\n  let a }", msg: "identifier \"a\" has already been declared", line: 2, col: 3},
		{src: "function f() { function g() {} const g = 1 }", msg: "identifier \"g\" has already been declared", line: 1, col: 32},
		{src: "function f(o) { for (const [k, k] of o); }", msg: "identifier \"k\" has already been declared", line: 1, col: 22},
		{src: "function f() { try {} catch ([e, e]) {} }", msg: "identifier \"e\" has already been declared", line: 1, col: 30},
		{src: "function f() { try {} catch (e) { let e } }", msg: "identifier \"e\" has already been declared", line: 1, col: 35},
		{src: "function f() { switch (1) { case 0: let s; case 1: class s {} } }", msg: "identifier \"s\" has already been declared", line: 1, col: 52},
		{src: "class A {}\nclass A {}", msg: "\"A\" has already been declared", line: 2, col: 1},
		{src: "class A {}\nclass A {}", eval: true, msg: "identifier \"A\" has already been declared", line: 2, col: 1},
		{src: "function f(o) { let v; var v }", msg: "identifier \"v\" has already been declared", line: 1, col: 28},
		{src: "class C { static { function g() {} function g() {} } }"},
		{src: "class C { static { function g() {} let g } }", msg: "identifier \"g\" has already been declared", line: 1, col: 36},
		{src: "function f() { { async function g() {} function g() {} let x; let x } }", msg: "identifier \"x\" has already been declared", line: 1, col: 63},
		{src: "try {} catch ({a = function () { let x; let x }}) {}", msg: "identifier \"x\" has already been declared", line: 1, col: 41},
		{src: "let {a = function () { let x; let x }} = {};", msg: "identifier \"x\" has already been declared", line: 1, col: 31},
		{src: "function f() { \"use strict\"; { function g() {} function g() {} } }", msg: "identifier \"g\" has already been declared", line: 1, col: 48},
		{src: "function f() { { let g; function g() {} } }", msg: "identifier \"g\" has already been declared", line: 1, col: 25},
		// Of two early errors, the one reported is the first in the parser's
		// order: a class body's private names are resolved as the body ends,
		// and the duplicate declarations once the whole program is read.
		{src: "let d; let d;\nclass C { m() { return this.#missing } }", msg: "private name #missing is not declared in an enclosing class", line: 2, col: 24},
		{src: "function f(o) { return o?.#x }", msg: "private name #x is not declared in an enclosing class", line: 1, col: 24},
		{src: "function f() {\n  return {__proto__: 1, a, __proto__: 2} }", msg: "an object literal may have only one __proto__ property", line: 2, col: 28},
		{src: "f(() => ({__proto__: x, __proto__: y}))", msg: "an object literal may have only one __proto__ property", line: 1, col: 25},
		{src: "() => `${1}\n\\01`", msg: "invalid escape sequence in template literal", line: 1, col: 7},
	}
	for _, tc := range cases {
		_, err := Parse(tc.src, Options{Module: tc.module, Eval: tc.eval})
		if tc.msg == "" {
			if err != nil {
				t.Errorf("%q: %v", tc.src, err)
			}
			continue
		}
		pe, ok := err.(*Error)
		if !ok {
			t.Errorf("%q: got %v, want %q", tc.src, err, tc.msg)
			continue
		}
		if pe.Msg != tc.msg || pe.Line != tc.line || pe.Col != tc.col {
			t.Errorf("%q: got %q at %d:%d, want %q at %d:%d", tc.src, pe.Msg, pe.Line, pe.Col, tc.msg, tc.line, tc.col)
		}
	}
}
