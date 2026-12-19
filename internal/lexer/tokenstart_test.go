package lexer

import (
	"testing"
	"unicode/utf8"
)

// TestTokenStartBytes holds the table NextInto's skip of spaces stops at
// to the test it stands for, byte by byte: printable ASCII but '/', '<'
// and '-'.
func TestTokenStartBytes(t *testing.T) {
	t.Parallel()
	for i := range 256 {
		c := byte(i)
		want := c > ' ' && c < utf8.RuneSelf && c != '/' && c != '<' && c != '-'
		if tokenStartByte[c] != want {
			t.Errorf("tokenStartByte[%#x] = %v, want %v", c, tokenStartByte[c], want)
		}
	}
}
