package parser

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/ast"
)

// TestArrowAfterAnIdentifier holds what follows an identifier to the
// parse the grammar gives it, as the lexer's arrow lookahead decides
// whether to try a one-parameter arrow: an arrow past a block comment, a
// SyntaxError for `=>` past a line's end -- after a line comment, or a
// script's `<!--` -- and an expression for `-`, `<`, `-->` in a line,
// `/`, which a module's `<!--` and `-->` are too.
func TestArrowAfterAnIdentifier(t *testing.T) {
	t.Parallel()
	cases := []struct {
		src    string
		module bool
		want   string // "arrow", "expr" or "error"
	}{
		{src: "a => 1", want: "arrow"},
		{src: "a /* c */ => 1", want: "arrow"},
		{src: "a /* c\n */ => 1", want: "error"},
		{src: "a // c\n=> 1", want: "error"},
		{src: "a <!-- c\n=> 1", want: "error"},
		{src: "a <!-- c\n=> 1", module: true, want: "error"},
		{src: "a <!-- c", want: "expr"},
		{src: "a <!-- c", module: true, want: "expr"},
		{src: "x = a --> 1", want: "expr"},
		{src: "x = a --> 1", module: true, want: "expr"},
		{src: "a\n--> 1", want: "expr"},
		{src: "a\n--> 1", module: true, want: "error"},
		{src: "a - b", want: "expr"},
		{src: "a < b", want: "expr"},
		{src: "a / b / c", want: "expr"},
		{src: "a\n/b/g.test(c)", want: "expr"},
		{src: "x = a /re/i", want: "expr"},
		{src: "a ? b => 1 : c", want: "expr"},
	}
	for _, tc := range cases {
		prog, err := Parse(tc.src, Options{Module: tc.module})
		got := "expr"
		switch {
		case err != nil:
			got = "error"
		case len(prog.Body) > 0:
			if es, ok := prog.Body[0].(*ast.ExprStmt); ok {
				if fn, ok := es.X.(*ast.FuncLit); ok && fn.Kind == ast.FuncArrow {
					got = "arrow"
				}
			}
		}
		if got != tc.want {
			t.Errorf("%q (module %v): %s (%v), want %s", tc.src, tc.module, got, err, tc.want)
		}
	}
}
