package regexp

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf16"
)

// roomWays are how a pattern comes to match a subject: over an ASCII string's
// bytes and over code units, with the matchers. Native code adds its own.
var roomWays = map[string]func(re *Regexp, s string) ([]int, error){
	"bytes": func(re *Regexp, s string) ([]int, error) { return re.MatchASCIICheckedInto(nil, s, 0, nil) },
	"units": func(re *Regexp, s string) ([]int, error) {
		return re.MatchCheckedInto(nil, utf16.Encode([]rune(s)), 0, nil)
	},
}

// stacksOf is the bytes of the largest stack that re keeps.
func stacksOf(re *Regexp) int64 {
	most := int64(0)
	for _, m := range []*matcher{re.scratch, re.lent} {
		if m == nil {
			continue
		}
		most = max(most, int64(cap(m.stack))*frameBytes, int64(cap(m.trail))*writeBytes, m.native.bytes())
		if a := m.bytes; a != nil {
			most = max(most, int64(cap(a.stack))*frameBytes, int64(cap(a.trail))*writeBytes, a.native.bytes())
		}
	}
	return most
}

// roomPatterns take a choice point, a capture write or a lookaround's choice
// point for each character of a subject of a's and b's.
var roomPatterns = []string{`^(?:a|b)*$`, `^(?:(a)|b)*$`, `^(?:(a)(b))*$`, `^(?:a??b??)*$`, `^(?=(?:a|b)*$)`, `^(?=(?=(?:(a)|b)*$))`}

// askRoom has re ask what is refused from limit bytes on, and keeps the most
// that it asked for.
func askRoom(re *Regexp, limit int64) (most *int64, refused error) {
	most, refused = new(int64), errors.New("no room")
	re.AskRoom(func(n int64) error {
		*most = max(*most, n)
		if n > limit {
			return refused
		}
		return nil
	})
	return most, refused
}

// TestMatchAsksForItsRoom pins that the stacks a match works with never grow
// past what it has asked for, that it ends with the error it is refused with,
// and that the pattern matches as before then.
func TestMatchAsksForItsRoom(t *testing.T) {
	t.Parallel()
	const limit = 200 << 10
	const page = 8 << 10 // what the allocator rounds such a size up to
	long := strings.Repeat("ab", 20000)
	for _, pat := range roomPatterns {
		for name, match := range roomWays {
			re := roomPattern(t, pat, name)
			most, _ := askRoom(re, 1<<40)
			if caps, err := match(re, long); caps == nil || err != nil {
				t.Fatalf("%s, %s: %v, %v, want a match", pat, name, caps, err)
			}
			if *most <= limit || *most+page < stacksOf(re) {
				t.Errorf("%s, %s: asked for %d bytes at the most, and a stack takes %d", pat, name, *most, stacksOf(re))
			}

			re = roomPattern(t, pat, name)
			most, refused := askRoom(re, limit)
			if caps, err := match(re, long); err != refused {
				t.Errorf("%s, %s: %v, %v, want the error that the room was refused with", pat, name, caps, err)
			}
			if got := stacksOf(re); got > limit+page {
				t.Errorf("%s, %s: a stack takes %d bytes, past the %d it was given", pat, name, got, limit)
			}
			*most = 0
			if caps, err := match(re, long[:60]); caps == nil || err != nil {
				t.Errorf("%s, %s: after one refused: %v, %v, want a match", pat, name, caps, err)
			}
			if *most != 0 {
				t.Errorf("%s, %s: a short match asked for %d bytes", pat, name, *most)
			}
		}
	}
}

// TestMatchKeepsNoLargeStack pins that a pattern keeps its stacks from match to
// match, and lets go of one that is very large when the match ends.
func TestMatchKeepsNoLargeStack(t *testing.T) {
	t.Parallel()
	for _, pat := range roomPatterns[:2] {
		for name, match := range roomWays {
			re := roomPattern(t, pat, name)
			most, _ := askRoom(re, 1<<40)
			small, large := strings.Repeat("ab", 20000), strings.Repeat("ab", 350000)
			for i, want := range []bool{true, false, false} {
				*most = 0
				if caps, err := match(re, small); caps == nil || err != nil {
					t.Fatalf("%s, %s: %v, %v, want a match", pat, name, caps, err)
				}
				if got := *most != 0; got != want {
					t.Errorf("%s, %s, match %d: its stacks grew is %v, want %v", pat, name, i, got, want)
				}
			}
			if caps, err := match(re, large); caps == nil || err != nil {
				t.Fatalf("%s, %s: %v, %v, want a match", pat, name, caps, err)
			}
			if *most <= keepsStack {
				t.Fatalf("%s, %s: the match asked for %d bytes, no more than a pattern keeps", pat, name, *most)
			}
			if got := stacksOf(re); got > keepsStack {
				t.Errorf("%s, %s: the pattern keeps a stack of %d bytes", pat, name, got)
			}
		}
	}
}
