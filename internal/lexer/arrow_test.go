package lexer

import "testing"

// TestArrowMayFollowIsExact holds ArrowMayFollow, asked after an identifier,
// to true only where `=>` follows on the line or may past a block comment
// or a byte past ASCII, and to false where '-', '<' or '/' begins what can
// be no arrow's: each of those had sent the parser to lex the next token
// and rewind.
func TestArrowMayFollowIsExact(t *testing.T) {
	t.Parallel()
	cases := []struct {
		src  string
		want bool
	}{
		{"a => 1", true},
		{"a\t=> 1", true},
		{"a /* c */ => 1", true},
		{"a => 1", true},
		{"a = 1", false},
		{"a == 1", false},
		{"a - b", false},
		{"a -- > 1", false},
		{"a --> 1", false},
		{"a < b", false},
		{"a <!-- c", false},
		{"a / b / c", false},
		{"a // c", false},
		{"a /re/g", false},
		{"a\n=> 1", false},
		{"a", false},
	}
	for _, tc := range cases {
		l := New(tc.src)
		if _, err := l.Next(); err != nil {
			t.Fatal(err)
		}
		if got := l.ArrowMayFollow(); got != tc.want {
			t.Errorf("%q: ArrowMayFollow() = %v, want %v", tc.src, got, tc.want)
		}
	}
}
