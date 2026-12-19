package parser

import "testing"

// TestSubStatementDeclarations holds what may be the body of an if or a
// loop to the grammar, as parseSubStatement tells the declarations it
// refuses by their tokens' codes: a class, a const, a `let [`, an async
// function, a function outside sloppy if, and the escaped and contextual
// spellings that are none of them.
func TestSubStatementDeclarations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		src string
		ok  bool
	}{
		{"if (x) class C {}", false},
		{"if (x) const a = 1;", false},
		{"if (x) let [a] = b;", false},
		{"if (x) let\nx = 1;", true},
		{"if (x) async function f() {}", false},
		{"if (x) async\nfunction f() {}", true},
		{"if (x) function f() {}", true},
		{"if (x) function* f() {}", false},
		{"'use strict'; if (x) function f() {}", false},
		{"while (x) function f() {}", false},
		{"if (x) async: ;", true},
		{"if (x) L: function f() {}", false},
		{"if (x) cl\\u0061ss;", false},
		{"if (x) \\u0061sync;", true},
		{"for (;;) x;", true},
		{"if (x) return;", false},
		{"function g() { if (x) return; }", true},
	}
	for _, tc := range cases {
		_, err := Parse(tc.src, Options{})
		if (err == nil) != tc.ok {
			t.Errorf("%q: %v, want ok %v", tc.src, err, tc.ok)
		}
	}
}
