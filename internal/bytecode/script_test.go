package bytecode

import (
	"sync"
	"testing"
)

func TestScriptPositions(t *testing.T) {
	s := NewScript("a.js", "ab\n\ncd😀e\n")
	s.SetOffset(10, 3)
	if s.lineStarts != nil {
		t.Error("the line table was made before a position was asked for")
	}
	for _, tt := range []struct{ pos, line, col int32 }{
		{0, 11, 4}, {2, 11, 6}, {3, 12, 1}, {4, 13, 1}, {6, 13, 3}, {10, 13, 5}, {11, 13, 6}, {12, 14, 1},
	} {
		if line, col := s.Position(tt.pos); line != tt.line || col != tt.col {
			t.Errorf("Position(%d) = %d:%d, want %d:%d", tt.pos, line, col, tt.line, tt.col)
		}
	}
	if line, col := s.Position(13); line != 0 || col != 0 {
		t.Errorf("past the end: %d:%d", line, col)
	}
	if len(s.lineStarts) != cap(s.lineStarts) {
		t.Errorf("a table of %d lines holds room for %d", len(s.lineStarts), cap(s.lineStarts))
	}
}

// A compiled Program's script is shared by the runtimes running it.
func TestScriptLinesConcurrent(t *testing.T) {
	s := NewScript("a.js", "a\nb\nc\nd\n")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if line, _ := s.Position(4); line != 3 {
				t.Errorf("line %d", line)
			}
		}()
	}
	wg.Wait()
}

// TestScriptPositionsAtEveryLineTerminator pins a line as ending at each of
// the language's line terminators, as the lexer ends a syntax error's: LF,
// CR, U+2028 and U+2029, a CR followed by LF ending one line. Counting LF
// alone, a position after any other was on the line before.
func TestScriptPositionsAtEveryLineTerminator(t *testing.T) {
	t.Parallel()
	// Lines start at 0 (a), 2 (b), 5 (c), 9 (d), 13 (e), 15 (empty), 16 (f).
	s := NewScript("a.js", "a\rb\r\nc\u2028d\u2029e\n\rf")
	for _, tt := range []struct{ pos, line, col int32 }{
		{0, 1, 1}, {1, 1, 2}, {2, 2, 1}, {3, 2, 2}, {4, 2, 3}, {5, 3, 1}, {6, 3, 2},
		{9, 4, 1}, {10, 4, 2}, {13, 5, 1}, {14, 5, 2}, {15, 6, 1}, {16, 7, 1}, {17, 7, 2},
	} {
		if line, col := s.Position(tt.pos); line != tt.line || col != tt.col {
			t.Errorf("Position(%d) = %d:%d, want %d:%d", tt.pos, line, col, tt.line, tt.col)
		}
	}
	if len(s.lineStarts) != 7 || cap(s.lineStarts) != 7 {
		t.Errorf("a table of %d lines holds room for %d, want 7", len(s.lineStarts), cap(s.lineStarts))
	}
	for _, tt := range []struct {
		text  string
		lines int
	}{
		{"a\r", 2}, {"\r\n", 2}, {"\r\r", 3}, {"\n\r", 3}, {"\u2028\u2029", 3},
		{"\xe2\x80", 1}, {"\u2027\u202a", 1}, {"\u00e2\u0080\u00a8", 1},
	} {
		if got := lineStartsOf(tt.text); len(got) != tt.lines || cap(got) != tt.lines {
			t.Errorf("%q: %d lines, room for %d, want %d", tt.text, len(got), cap(got), tt.lines)
		}
	}
}

// TestLineStartsCRLF pins text whose line terminators are LF and CR LF
// alone to the table its LFs give, the lines IndexByte's split finds: a CR
// LF ends one line, after its LF. Text with a CR LF had been scanned a byte
// at a time, Web Tooling's cli.js among it.
func TestLineStartsCRLF(t *testing.T) {
	t.Parallel()
	byLF := func(text string) []int32 {
		starts := []int32{0}
		for i := 0; i < len(text); i++ {
			if text[i] == '\n' {
				starts = append(starts, int32(i+1))
			}
		}
		return starts
	}
	long := ""
	for i := range 300 {
		if i%3 == 0 {
			long += "line\r\n"
		} else {
			long += "x\n"
		}
	}
	for _, text := range []string{
		"\r\n", "a\r\nb", "a\r\nb\r\n", "\r\n\r\n\n", "a\nb\r\nc\n\r\n", long,
	} {
		got, want := lineStartsOf(text), byLF(text)
		if len(got) != len(want) || cap(got) != len(want) {
			t.Errorf("%.20q: %d lines, room for %d, want %d", text, len(got), cap(got), len(want))
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%.20q: line %d starts at %d, want %d", text, i+1, got[i], want[i])
				break
			}
		}
	}
}
