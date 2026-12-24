package compiler

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// Which functions need the scopes they are written inside (Function's
// NeedsScopes): one that looks a name up in them, has a direct eval, or
// makes a function that does, and no other -- none outside every scope,
// whatever it holds itself. Each source's functions named y need them, and
// those named n do not; each as it was compiled, and as it comes back from
// being frozen.
func TestNeedsScopes(t *testing.T) {
	t.Parallel()
	frozen := map[byte]int{}
	for _, tc := range []struct {
		src     string
		eval    int  // the scopes around the source, a direct eval's
		program bool // the source's own code needs them
	}{
		// No scope around: a function's own with or eval gives it none.
		{src: `function n(o) { with (o) { x } } function n1() { eval("") } function n2() { return x }`},
		{src: `function n(o) { with (o) { (function y() { return x }) } }`},
		{src: `function n() { eval(""); return function y() { return x } }`},
		{src: `function n() { eval(""); return function n1(a) { return a + 1 } }`},
		{src: `function n() { "use strict"; eval(""); return function n1() { return x } }`},
		// Names: read, written, called, typeof'd, deleted, a loop's.
		{src: `with (o) { (function y() { return x }) }`},
		{src: `with (o) { (function y() { x = 1 }); (function y1() { x() }); (function y2() { typeof x }); (function y3() { delete x }) }`},
		{src: `with (o) { (function y() { for (x of []) ; }); (function y1() { ({ x } = {}) }); (function y2(a = x) {}) }`},
		{src: `with (o) { (function n(a) { var b = a; let c = b; return a + b + c }); (function n1() { return this }); (function n2() { return arguments[0] }) }`},
		// A function the scope is around at a distance, and what makes it.
		{src: `with (o) { (function y() { return function y1() { return () => x } }) }`},
		{src: `with (o) { (function y() { function n(a) { return a } function y1() { return x } }) }`},
		{src: `with (o) { (function y() { class C { m() { return x } } }) }`},
		{src: `with (o) { (function y() { class C { [x]() {} } }) }`},
		{src: `with (o) { (function y() { class C { f = x } }) }`},
		// A direct eval hands them on, a strict one's too.
		{src: `with (o) { (function y() { eval("x") }) }`},
		{src: `with (o) { (function y() { "use strict"; eval("x") }) }`},
		{src: `with (o) { (function y() { return function y1() { eval("x") } }) }`},
		// Generators and async functions.
		{src: `with (o) { (function* y() { yield x }); (async function y1() { await x }); (function* n(a) { yield a }) }`},
		// Code a direct eval runs inside a scope.
		{src: `function n(a) { return a } n(1)`, eval: 1, program: true},
		{src: `(function n(a) { return a })(1)`, eval: 1},
		{src: `(function y() { return x })()`, eval: 1, program: true},
		{src: `x`, eval: 2, program: true},
		{src: `1 + 1`, eval: 1},
	} {
		prog, err := parser.Parse(tc.src, parser.Options{})
		if err != nil {
			t.Fatalf("%s: %v", tc.src, err)
		}
		opts := Options{Text: tc.src}
		if tc.eval != 0 {
			opts.EvalWithDepth, opts.EvalConfigurable = tc.eval, true
		}
		main, err := Compile(prog, opts)
		if err != nil {
			t.Fatalf("%s: %v", tc.src, err)
		}
		if main.NeedsScopes != tc.program {
			t.Errorf("%s: its own code needs scopes: %v, want %v", tc.src, main.NeedsScopes, tc.program)
		}
		named := 0
		var walk func(fn *bytecode.Function)
		walk = func(fn *bytecode.Function) {
			for _, c := range fn.Pool() {
				if c.Fn == nil {
					continue
				}
				if c.Fn.Frozen() && c.Fn.Name != "" {
					frozen[c.Fn.Name[0]]++
				}
				if name := c.Fn.Name; name != "" && (name[0] == 'y' || name[0] == 'n') {
					named++
					if want := name[0] == 'y'; c.Fn.NeedsScopes != want {
						t.Errorf("%s: %s needs scopes: %v, want %v", tc.src, name, c.Fn.NeedsScopes, want)
					}
				}
				walk(c.Fn)
			}
		}
		walk(main)
		if named == 0 && !tc.program && tc.eval == 0 {
			t.Errorf("%s: no function of it was found", tc.src)
		}
		regcomp.FreezeNow(main)
		walk(main)
	}
	if frozen['y'] == 0 || frozen['n'] == 0 {
		t.Errorf("functions frozen: %d that need scopes, %d that do not", frozen['y'], frozen['n'])
	}
}
