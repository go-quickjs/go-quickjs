package lexer

import (
	"strings"
	"testing"
)

// TestIndentationSkipped holds the token after a line's indentation to its
// place -- its offset, its line and its column -- for every length of the
// indentation from none to past three of the eight spaces the skip looks
// at once, with a tab or a line break among them, and at the source's end.
func TestIndentationSkipped(t *testing.T) {
	t.Parallel()
	for k := range 27 {
		for _, mid := range []string{"", "\t", "\n"} {
			ind := strings.Repeat(" ", k) + mid + strings.Repeat(" ", k%9)
			src := "a\n" + ind + "b"
			l := New(src)
			if _, err := l.Next(); err != nil {
				t.Fatal(err)
			}
			tok, err := l.Next()
			if err != nil {
				t.Fatal(err)
			}
			line, start := 2, 2
			if mid == "\n" {
				line, start = 3, 2+k+1
			}
			if tok.Value != "b" || tok.Pos != len(src)-1 || tok.Line != line || tok.LineStart != start || !tok.NewlineBefore {
				t.Errorf("%q: %q at %d, line %d from %d, newline %v; want \"b\" at %d, line %d from %d",
					src, tok.Value, tok.Pos, tok.Line, tok.LineStart, tok.NewlineBefore, len(src)-1, line, start)
			}
			l = New("a\n" + ind)
			l.Next()
			if tok, err := l.Next(); err != nil || tok.Kind != EOF {
				t.Errorf("%q: %v %v, want the end", "a\n"+ind, tok, err)
			}
		}
	}
}
