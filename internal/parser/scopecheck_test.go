package parser

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// TestScopeCheckLinear pins the scope check of many lexical bindings beside
// many vars as linear: n lets and n vars at a script's top level, in a
// function and in a block, each checked at n and at 2n, the names the check
// looks at for the larger at most three times the smaller's -- twice is
// linear, four times quadratic. Checking each var at every let around it had
// taken seconds for 65,600 top-level lets; a scope of many names is given an
// index (indexedNames). The count is the check's work, not a time.
func TestScopeCheckLinear(t *testing.T) {
	t.Parallel()
	decls := func(b *strings.Builder, n int) {
		for i := 0; i < n; i++ {
			fmt.Fprintf(b, "let v%d = %d;\n", i, i)
		}
		for i := 0; i < n; i++ {
			fmt.Fprintf(b, "var w%d = %d;\n", i, i)
		}
	}
	shapes := []struct {
		name          string
		before, after string
	}{
		{"script", "", ""},
		{"function", "function f() {\n", "}\n"},
		{"block", "function f() {\n{\n", "}\n}\n"},
	}
	const n = 4100
	for _, sh := range shapes {
		looks := func(n int) uint64 {
			var b strings.Builder
			b.WriteString(sh.before)
			decls(&b, n)
			b.WriteString(sh.after)
			var looks uint64
			if _, err := Parse(b.String(), Options{looks: &looks}); err != nil {
				t.Fatal(err)
			}
			return looks
		}
		small, large := looks(n), looks(2*n)
		if small == 0 || float64(large) > 3*float64(small) {
			t.Errorf("%s: %d bindings looked at %d, %d at %d", sh.name, n, small, 2*n, large)
		}
	}
}

// TestVarMeetsLexicalInPatterns pins the var/lexical rule inside a function
// written in a binding pattern's default -- a declaration's, a catch
// parameter's, a for-of head's -- which the check once never walked: a var
// meeting a block's let there was accepted, and one meeting the function's
// own let was reported at the let by the compiler's walk. Each is reported
// at the var, as everywhere else.
func TestVarMeetsLexicalInPatterns(t *testing.T) {
	t.Parallel()
	const msg = "identifier \"x\" has already been declared"
	cases := []struct {
		src string
		col int
	}{
		{"let {a = function () { { let x; var x } }} = {};", 37},
		{"try {} catch ({a = function () { { let x; var x } }}) {}", 47},
		{"let {a = function () { let x; var x }} = {};", 35},
		{"for (const {a = function () { let x; var x }} of []) ;", 42},
		{"for ({a = function () { let x; var x }} of []) ;", 36},
	}
	for _, tc := range cases {
		_, err := Parse(tc.src, Options{})
		pe, ok := err.(*Error)
		if !ok || pe.Msg != msg || pe.Line != 1 || pe.Col != tc.col {
			t.Errorf("%q: got %v, want %q at 1:%d", tc.src, err, msg, tc.col)
		}
	}
}

// TestDuplicatesIndexedAsScanned holds the duplicate-declaration check's two
// ways to one answer: a scan of a scope's few names and an index of many
// (indexedNames). Each program is parsed as written and with twice
// indexedNames more names declared at the end of the scope at @, after
// what is reported, which must be the same error or none.
func TestDuplicatesIndexedAsScanned(t *testing.T) {
	t.Parallel()
	var pad strings.Builder
	pad.WriteString(" let ")
	for i := 0; i < 2*indexedNames; i++ {
		if i > 0 {
			pad.WriteString(", ")
		}
		fmt.Fprintf(&pad, "p%d", i)
	}
	pad.WriteString("; ")
	cases := []struct {
		src  string
		fail bool
	}{
		{"let a; let b; @", false},
		{"let a; let a; @", true},
		{"function g() {} let g; @", true},
		{"function g() {} function g() {} @", false},
		{"function f(a, {b}) { let c; let b; @}", true},
		{"function f() { function g() {} let g; @}", true},
		{"function f() { { function g() {} function g() {} @} }", false},
		{"function f() { 'use strict'; { function g() {} function g() {} @} }", true},
		{"function f() { { async function g() {} function g() {} @} }", true},
		{"function f() { { function g() {} let g; @} }", true},
		{"function f() { { let g; function g() {} @} }", true},
		{"function f() { { async function g() {} function g() {} let x; let x; @} }", true},
		{"class C { static { function g() {} function g() {} @} }", false},
		{"class C { static { function g() {} let g; @} }", true},
		{"try {} catch (e) { let e; @}", true},
		{"try {} catch ([e]) { function e() {} @}", true},
		{"switch (0) { case 0: let s; case 1: class s {} @}", true},
		{"let x = 1; x; @", false},
	}
	for _, tc := range cases {
		_, scanned := Parse(strings.Replace(tc.src, "@", "", 1), Options{})
		_, indexed := Parse(strings.Replace(tc.src, "@", pad.String(), 1), Options{})
		if (scanned != nil) != tc.fail || !reflect.DeepEqual(scanned, indexed) {
			t.Errorf("%q: scanned %v, indexed %v, want an error %v", tc.src, scanned, indexed, tc.fail)
		}
	}
}
