package lexer

import (
	"strings"
	"testing"
)

// lineStartsForTest is where each line of src starts, every line
// terminator -- LF, CR, CRLF as one, U+2028, U+2029 -- ending one.
func lineStartsForTest(src string) []int {
	starts := []int{0}
	for i := 0; i < len(src); {
		w := lineTerminatorWidth(src, i)
		if w == 0 {
			i++
			continue
		}
		if src[i] == '\r' && i+1 < len(src) && src[i+1] == '\n' {
			w = 2
		}
		i += w
		starts = append(starts, i)
	}
	return starts
}

// TestCommentsEndWhereTheyDo holds the token after a line or a block
// comment to its offset, its line, its line's start and whether a line
// break came before it: the comment searched for its end rather than
// stepped through, it ends a line comment at LF, CR, CRLF, U+2028 and
// U+2029 and at no other 0xE2 (the euro sign, a lone 0xE2, one the text
// ends inside), and counts the line breaks inside a block comment, of
// every kind.
func TestCommentsEndWhereTheyDo(t *testing.T) {
	t.Parallel()
	texts := []string{"", " c ", "€", "\xe2", "a\xe2\x80b", "€\xe2\x80", "*", "/", "*/*"}
	terms := []string{"\n", "\r", "\r\n", " ", " "}
	var srcs []string
	for _, x := range texts {
		for _, t := range terms {
			srcs = append(srcs, "a //"+x+t+"b", "a //"+x+t+"//"+x+t+"  b")
		}
		if x != "*/*" {
			srcs = append(srcs, "a /*"+x+"*/ b", "a /*"+x+"*/\nb")
			for _, t := range terms {
				srcs = append(srcs, "a /*"+x+t+x+"*/ b", "a /*"+t+t+x+"*/b", "a\n/*"+x+t+"*/\n  b")
			}
		}
	}
	srcs = append(srcs, "a /*/ */ b", "a /**/b", "a /***/ b", "a /*\n*\n*/ b", "a // c\xe2")
	for _, src := range srcs {
		l := New(src)
		if _, err := l.Next(); err != nil {
			t.Fatal(err)
		}
		tok, err := l.Next()
		if err != nil {
			t.Errorf("%q: %v", src, err)
			continue
		}
		pos := strings.LastIndexByte(src, 'b')
		if !strings.HasSuffix(src, "b") {
			pos = len(src)
		}
		starts := lineStartsForTest(src)
		line, start := 0, 0
		for i, s := range starts {
			if s <= pos {
				line, start = i+1, s
			}
		}
		nl := line > 1
		if tok.Pos != pos || tok.Line != line || tok.LineStart != start || tok.NewlineBefore != nl {
			t.Errorf("%q: at %d, line %d from %d, newline %v; want %d, line %d from %d, newline %v",
				src, tok.Pos, tok.Line, tok.LineStart, tok.NewlineBefore, pos, line, start, nl)
		}
	}
	// A comment the source ends with, its `*/` the last bytes, and ones the
	// end cuts short, inside its `*/` too.
	for _, src := range []string{"a /**/", "a /* c */", "a /* c\r\n*/", "a // c"} {
		l := New(src)
		l.Next()
		if tok, err := l.Next(); err != nil || tok.Kind != EOF {
			t.Errorf("%q: %v %v, want the end", src, tok, err)
		}
	}
	for _, src := range []string{"a /*", "a /* c", "a /* c\n", "a /* c *", "a /*/", "a /* c\u2028*"} {
		l := New(src)
		l.Next()
		if _, err := l.Next(); err == nil || !strings.Contains(err.Error(), "unterminated comment") {
			t.Errorf("%q: %v, want an unterminated comment", src, err)
		}
	}
}
