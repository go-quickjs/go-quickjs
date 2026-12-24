package parser

import "testing"

// TestScopeErrorsInEachBody holds that a var meeting a lexical declaration,
// or a declaration made twice, is reported wherever its body is -- a
// function's, an arrow's, a method's, a static block's -- with nothing else
// in the program declaring a name lexically: each kind of declaration that
// may bind a name in a scope marks the body it is in for the check
// (parser.lexical), and the message and position are the walk's.
func TestScopeErrorsInEachBody(t *testing.T) {
	t.Parallel()
	const msg = "identifier \"x\" has already been declared"
	cases := []struct {
		src string
		col int
	}{
		{"function f() { { let x; var x } }", 29},
		{"function f() { { const x = 1; { var x } } }", 37},
		{"function f() { { using x = y; var x } }", 35},
		{"async function f() { { await using x = y; var x } }", 47},
		{"function f() { { class x {} var x } }", 33},
		{"function f() { { function x() {} var x } }", 38},
		{"function f() { { async function x() {} var x } }", 44},
		{"function f() { { function* x() {} var x } }", 39},
		{"function f() { { L: function x() {} var x } }", 41},
		{"function f() { switch (0) { case 0: function x() {} var x } }", 57},
		{"function f() { try {} catch ([x]) { var x } }", 41},
		{"function f() { for (let x;;) { var x } }", 36},
		{"function f(y) { for (const x of y) { var x } }", 42},
		{"var f = () => { { let x; var x } }", 30},
		{"var o = { m() { { let x; var x } } }", 30},
		{"var o = { get m() { { let x; var x } } }", 34},
		{"var c = class { static { let x; var x } }", 37},
		{"var c = class { static { { function x() {} var x } } }", 48},
		{"var c = class { static { { function x() {} } let x; let x } }", 53},
		{"function f(x) { let x }", 17},
		{"function f() { { let x; let x } }", 25},
		{"function f() { { function x() {} let x } }", 18},
	}
	for _, tc := range cases {
		_, err := Parse(tc.src, Options{})
		pe, ok := err.(*Error)
		if !ok {
			t.Errorf("%q: got %v, want %q", tc.src, err, msg)
			continue
		}
		if pe.Msg != msg || pe.Line != 1 || pe.Col != tc.col {
			t.Errorf("%q: got %q at %d:%d, want %q at 1:%d", tc.src, pe.Msg, pe.Line, pe.Col, msg, tc.col)
		}
	}
}

// TestStaticBlockFunctionsAreVars holds that the functions a class's static
// block declares at its top level are var-scoped, as a function body's are:
// a var may have such a function's name, and a lexical declaration may not.
func TestStaticBlockFunctionsAreVars(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{"function x() {} var x", true},
		{"var x; function x() {}", true},
		{"async function x() {} var x", true},
		{"function* x() {} var x", true},
		{"async function* x() {} { var x }", true},
		{"function x() {} function x() {} var x", true},
		{"async function x() {} function x() {}", true},
		{"function x() {} for (var x of y);", true},
		{"function x() {} { let x }", true},
		{"function x() {} try {} catch (x) { var x }", true},
		{"function x() {} var [x] = y", true},
		{"function x() {} let x", false},
		{"let x; function x() {}", false},
		{"const x = 1; async function x() {}", false},
		{"function* x() {} class x {}", false},
		{"let x; var x", false},
		{"function x() {} { let x; var x }", false},
		{"{ function x() {} var x }", false},
		{"{ async function x() {} function x() {} }", false},
		{"{ function x() {} function x() {} }", false},
		{"switch (0) { case 0: function x() {} var x }", false},
	} {
		_, err := Parse("class C { static { "+tc.body+" } }", Options{})
		if (err == nil) != tc.ok {
			t.Errorf("static { %s }: %v, want it accepted: %v", tc.body, err, tc.ok)
		}
		// A function's body takes and refuses the same, being strict too.
		_, err = Parse("function f() { 'use strict'; "+tc.body+" }", Options{})
		if (err == nil) != tc.ok {
			t.Errorf("function f() { %s }: %v, want it accepted: %v", tc.body, err, tc.ok)
		}
	}
}

// TestScopeCheckSkipsVarOnlyCode holds that a program none of whose bodies
// declares a name lexically -- vars, function declarations at a body's top
// level, simple catch parameters, blocks and loops -- is not walked by the
// scope check at all: it looks at no name.
func TestScopeCheckSkipsVarOnlyCode(t *testing.T) {
	t.Parallel()
	src := `var a = 1;
function f(x) {
	var y = function g() { var z; try { z() } catch (e) { var e; } };
	for (var i = 0; i < 3; i++) { var j = i; if (j) { var k } }
	L: function h() {}
	return [x, y, (w) => { var v = w; return v }];
}
switch (a) { case 1: var b; }
`
	var looks uint64
	if _, err := Parse(src, Options{looks: &looks}); err != nil {
		t.Fatal(err)
	}
	if looks != 0 {
		t.Errorf("the scope check looked at %d names, want none", looks)
	}
	looks = 0
	if _, err := Parse(src+"function m() { { let q; var r } }", Options{looks: &looks}); err != nil {
		t.Fatal(err)
	}
	if looks == 0 {
		t.Error("the scope check looked at no name of a body with a let")
	}
}
