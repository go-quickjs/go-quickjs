package regexp

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

// matchAllOneByOne is MatchAllASCIIInto's matches made as a global replace had made
// it: a match of MatchASCIICheckedInto's at each start, the tick before each
// after the first.
func matchAllOneByOne(re *Regexp, spans []int, s string, check, tick func() error, whole bool) ([]int, int, error) {
	first := len(spans)
	if whole {
		all, next, err := matchAllOneByOne(re, nil, s, check, tick, false)
		return append(spans, wholeSpans(re, all)...), next, err
	}
	var buf []int
	for pos := 0; pos <= len(s); {
		if len(spans) > first {
			if err := tick(); err != nil {
				return spans, pos, err
			}
		}
		caps, err := re.MatchASCIICheckedInto(buf, s, pos, check)
		if err != nil {
			return spans, pos, err
		}
		if caps == nil {
			break
		}
		buf = caps
		spans = append(spans, caps...)
		if pos = caps[1]; caps[0] == caps[1] {
			pos++
		}
	}
	return spans, -1, nil
}

// wholeSpans projects the ordinary capture list onto all the whole
// matches and the last one's groups, independently of the search loop.
func wholeSpans(re *Regexp, all []int) []int {
	var out []int
	width := 2 * (re.GroupCount() + 1)
	for len(all) > width {
		out = append(out, all[:2]...)
		all = all[width:]
	}
	return append(out, all...)
}

// MatchAllASCIIInto, which borrows the matcher once for all its matches and
// searches for a literal or a class where it is, finds what a match from
// each start in turn finds -- every span, where it stops and its error --
// for patterns of every kind, sticky and anchored ones among them, with the
// tick failing at each of its first calls, and where a match spends the
// step budget.
func TestMatchAllASCIIAgrees(t *testing.T) {
	patterns := []struct{ src, flags string }{
		{"a", "g"}, {"ab", "g"}, {"aa", "g"}, {"needle", "g"}, {"[ab]", "g"}, {"\\s", "g"}, {"a|b", "g"},
		{"(a)(b)?", "g"}, {"(a)|(b)", "g"}, {"a*", "g"}, {"(?:)", "g"}, {"^", "g"}, {"$", "g"}, {"^a", "gm"},
		{"\\s+|^\\s*|\\s*$", "g"}, {"^\\s*|\\s*$", "g"}, {"(\\d*)(\\D*)", "g"}, {"\\bk\\w*", "g"},
		{"a", "gy"}, {"ab", "gy"}, {"[ab]", "gy"}, {"(a)b", "gy"}, {"k", "gi"}, {"[a-z]+", "gi"},
		{"\\w", "gu"}, {"a", "gd"}, {"(?<n>a)", "g"}, {"x*", "gy"}, {"(?<=a)b", "g"},
		// A trim's: an alternative anchored at the start and a run to the
		// end (trimTail), and ones like it it must not take.
		{`^\s+|\s+$`, "g"}, {`\s+$|^\s+`, "g"}, {`^[\s\xa0]+|[\s\xa0]+$`, "g"}, {`^\s*|\s*$`, "gi"},
		{`^(a)(b)?|[ab]*$`, "g"}, {`^k|[a\n ]+$`, "g"}, {`^\s+|\s+$`, "gm"}, {`^\s+|\s+$`, "gy"},
		{`^\s+|\s+(?=$)`, "g"}, {`^\s+|\s+\b`, "g"}, {`^a|b$`, "g"}, {`a|\s+$`, "g"},
	}
	alphabet := []string{"a", "b", "c", "k", "K", " ", "\n", "1", "7", "ab", "aab", "needle", "_", "  ", "\t"}
	r := rand.New(rand.NewSource(5))
	subjects := []string{"", "a", "ab", strings.Repeat("a", 30) + "c"}
	for i := 0; i < 150; i++ {
		s := ""
		for j := r.Intn(16); j >= 0; j-- {
			s += alphabet[r.Intn(len(alphabet))]
		}
		subjects = append(subjects, s)
	}
	errTick := errors.New("tick")
	for _, p := range patterns {
		re, err := Compile(p.src, p.flags)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range subjects {
			for stop := 0; stop <= 6; stop++ {
				for _, whole := range []bool{false, true} {
					var got, want string
					for i, all := range []func(*Regexp, []int, string, func() error, func() error, bool) ([]int, int, error){
						MatchAllASCIIInto[struct{}], matchAllOneByOne,
					} {
						ticks := 0
						tick := func() error {
							if ticks++; stop > 0 && ticks >= stop {
								return errTick
							}
							return nil
						}
						spans, next, err := all(re, []int{7, 7}, s, nil, tick, whole)
						out := fmt.Sprint(spans, next, err, ticks)
						if i == 0 {
							got = out
						} else {
							want = out
						}
					}
					if got != want {
						t.Errorf("/%s/%s on %q, whole=%t, tick failing at %d: got %s, want %s", p.src, p.flags, s, whole, stop, got, want)
					}
				}
			}
		}
	}
	// The budget is each match's own, as a match's in turn is.
	re, err := Compile("(a+)+b", "g")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"ab" + strings.Repeat("a", 40) + "c", strings.Repeat("ab", 100)} {
		spans, next, err := MatchAllASCIIInto[struct{}](re, nil, s, nil, func() error { return nil }, false)
		wspans, wnext, werr := matchAllOneByOne(re, nil, s, nil, func() error { return nil }, false)
		if !slices.Equal(spans, wspans) || next != wnext || err != werr {
			t.Errorf("%.10q...: got %v %d %v, want %v %d %v", s, spans, next, err, wspans, wnext, werr)
		}
	}
}

func TestMatchAllUTF16(t *testing.T) {
	t.Parallel()
	// é😀é, with the pair at offsets 1 and 2.
	units := []uint16{'é', 0xd83d, 0xde00, 'é'}
	for _, tc := range []struct {
		src, flags string
		full       bool
		want       []int
	}{
		{"é", "g", false, []int{0, 1, 3, 4}},
		{"É", "gi", false, []int{0, 1, 3, 4}},
		{"[é]", "gy", false, []int{0, 1}},
		{"(é)(😀)?", "gu", true, []int{0, 3, 0, 1, 1, 3, 3, 4, 3, 4, -1, -1}},
		{"^é", "g", false, []int{0, 1}},
		{"(.)", "gv", true, []int{0, 1, 0, 1, 1, 3, 1, 3, 3, 4, 3, 4}},
		{"(?:)", "g", false, []int{0, 0, 1, 1, 2, 2, 3, 3, 4, 4}},
		{"(?:)", "gu", true, []int{0, 0, 1, 1, 3, 3, 4, 4}},
		{"(?:)", "g", true, []int{0, 0, 1, 1, 3, 3, 4, 4}},
	} {
		re, err := Compile(tc.src, tc.flags)
		if err != nil {
			t.Fatal(err)
		}
		for _, stop := range []bool{true, false} {
			halt := errors.New("stop")
			tick := func() error {
				if stop {
					return halt
				}
				return nil
			}
			got, next, err := MatchAllInto[struct{}](re, []int{-1}, units, tc.full, func() error { return nil }, tick, false)
			want, at, failure := tc.want, -1, error(nil)
			if stop {
				want, at, failure = want[:2*(re.GroupCount()+1)], want[1], halt
				if at == want[0] {
					at++
				}
			}
			if !slices.Equal(got, append([]int{-1}, want...)) || next != at || err != failure {
				t.Errorf("/%s/%s full=%t: got %v, %d, %v; want prefix followed by %v, %d, %v", tc.src, tc.flags, tc.full, got, next, err, want, at, failure)
			}
			// Leave enough room for the matcher to write into spans directly.
			dst := make([]int, 1, 64)
			dst[0] = -1
			got, next, err = MatchAllInto[struct{}](re, dst, units, tc.full, func() error { return nil }, tick, true)
			if !slices.Equal(got, append([]int{-1}, wholeSpans(re, want)...)) || next != at || err != failure {
				t.Errorf("/%s/%s full=%t: whole matches %v, %d, %v; complete captures %v", tc.src, tc.flags, tc.full, got, next, err, want)
			}
			for _, m := range []*matcher{re.lent, re.scratch} {
				if m != nil && (m.busy || m.input.units != nil || m.check != nil) {
					t.Fatal("matcher still busy or retaining input or check")
				}
			}
		}
	}
}

// A batch ends on a complete hit even if the capture width does not
// divide batchSlots. An interrupt just after the flush leaves one full
// hit for the statics and preserves the caller's prefix.
func TestMatchAllCaptureBatches(t *testing.T) {
	t.Parallel()
	re, err := Compile("(a)(b)?", "g")
	if err != nil {
		t.Fatal(err)
	}
	const hits = batchSlots/6 + 1
	s := strings.Repeat("aba", hits)
	units := make([]uint16, len(s))
	for i := range s {
		units[i] = uint16(s[i])
	}
	stop := errors.New("stop")
	for _, ascii := range []bool{true, false} {
		var got []int
		calls := 0
		tick := func() error {
			calls++
			if calls == hits {
				return stop
			}
			return nil
		}
		batch := func(spans []int) { got = append(got, spans...) }
		prefix := []int{91, 92, 93}
		var out []int
		var next int
		if ascii {
			out, next, err = MatchAllASCIIIntoBatches[struct{}](re, prefix, s, nil, tick, false, batch)
		} else {
			out, next, err = MatchAllIntoBatches[struct{}](re, prefix, units, false, nil, tick, false, batch)
		}
		if err != stop || len(got) != (hits-1)*6 || len(out) != len(prefix)+6 || !slices.Equal(out[:len(prefix)], prefix) {
			t.Fatalf("ascii=%v: %v, %d flushed, %d left", ascii, err, len(got), len(out))
		}
		got = append(got, out[len(prefix):]...)
		at := 0
		for i := 0; i < hits; i++ {
			want := []int{at, at + 1, at, at + 1, -1, -1}
			if i%2 == 0 {
				want[1], want[4], want[5] = at+2, at+1, at+2
			}
			if !slices.Equal(got[i*6:i*6+6], want) {
				t.Fatalf("ascii=%v hit %d: got %v want %v", ascii, i, got[i*6:i*6+6], want)
			}
			at = want[1]
		}
		if next != at {
			t.Fatalf("ascii=%v: next %d want %d", ascii, next, at)
		}
	}
}
