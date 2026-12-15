package regexp

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// Failed starts need no undo record for the whole match. Only the
// successful attempt's bounds may escape, even on a reused matcher.
func TestWholeMatchBounds(t *testing.T) {
	t.Parallel()
	re, err := Compile(`[ab]+[23]`, "u")
	if err != nil {
		t.Fatal(err)
	}
	m := re.newMatcher()
	m.ready(re.prog, nil)
	m.input.unicode = true
	for _, tc := range []struct {
		s    string
		want []int
	}{
		{"aa1bb2", []int{3, 6}},
		{"ab1", nil},
		{"🙂a1b3", []int{4, 6}},
		{"a2", []int{0, 2}},
	} {
		m.input.units = wtf8.ToUTF16(tc.s)
		got, err := m.search(re, nil, 0, false)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("search %q: %v, %v, want %v", tc.s, got, err, tc.want)
		}
		if cap(m.trail) != 0 {
			t.Fatal("whole match grew the capture trail")
		}
	}
}
