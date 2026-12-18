package bytecode_test

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestScriptLinesAreTheLexers holds a script's lines to the lexer's: a
// syntax error after each line terminator, and after pairs of them, is on
// the line Script.Position gives its offset, so that a stack's position and
// a syntax error's count lines alike.
func TestScriptLinesAreTheLexers(t *testing.T) {
	t.Parallel()
	terms := []string{"\n", "\r", "\r\n", "\u2028", "\u2029"}
	var srcs []string
	for _, a := range terms {
		srcs = append(srcs, "x;"+a+"y; @", "/*"+a+"*/ @", "`"+a+"` @", "`${1}"+a+"` @", "// c"+a+"@")
		if a == "\u2028" || a == "\u2029" {
			// Only these may stand in a string literal, as written or
			// after an escape's backslash, which continues the line.
			srcs = append(srcs, "'"+a+"' @", "'\\n"+a+"' @", "'\\"+a+"' @")
		}
		for _, b := range terms {
			srcs = append(srcs, "x;"+a+b+"y;"+b+a+"@")
		}
	}
	for _, src := range srcs {
		_, err := parser.Parse(src, parser.Options{})
		pe, ok := err.(*parser.Error)
		if !ok {
			t.Errorf("%q: %v, want a syntax error", src, err)
			continue
		}
		line, col := bytecode.NewScript("a.js", src).Position(int32(strings.IndexByte(src, '@')))
		if int(line) != pe.Line || int(col) != pe.Col {
			t.Errorf("%q: the parser's error is at %d:%d, the script's position %d:%d", src, pe.Line, pe.Col, line, col)
		}
	}
}

// TestScriptLinesPastOtherE2Bytes holds that a string literal's 0xE2 byte
// that does not begin U+2028 or U+2029 -- the euro sign's, a lone one, one
// the text ends two bytes after -- ends no line, while a separator beside
// it does, as written or after an escape: the lexer's string scan steps
// over the separators alone, and its lines are the script's.
func TestScriptLinesPastOtherE2Bytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		src       string
		line, col int
	}{
		{"'€' @", 1, 5},
		{"'\\n€' @", 1, 7},
		{"'€\u2028€' @", 2, 4},
		{"'\\t€\u2029€' @", 2, 4},
		{"'\xe2' @", 1, 5},
		{"'\\n\xe2\x80' @", 1, 8},
		{"x = '€\u2028';\n'\\x41\u2029€' @", 4, 4},
	} {
		_, err := parser.Parse(tc.src, parser.Options{})
		pe, ok := err.(*parser.Error)
		if !ok {
			t.Errorf("%q: %v, want a syntax error", tc.src, err)
			continue
		}
		line, col := bytecode.NewScript("a.js", tc.src).Position(int32(strings.IndexByte(tc.src, '@')))
		if pe.Line != tc.line || pe.Col != tc.col || int(line) != tc.line || int(col) != tc.col {
			t.Errorf("%q: the parser's error is at %d:%d, the script's position %d:%d, want %d:%d", tc.src, pe.Line, pe.Col, line, col, tc.line, tc.col)
		}
	}
}
