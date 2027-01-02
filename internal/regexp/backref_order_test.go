package regexp

import (
	"slices"
	"testing"
	"unicode/utf16"
)

// swapGroupOne makes re record group 1's end as its start and its start as
// its end, which no compiled pattern does.
func swapGroupOne(re *Regexp) {
	swap := func(code []instr) {
		for i := range code {
			if in := &code[i]; in.op == opSave && in.arg&^1 == 2 {
				in.arg ^= 1
			}
		}
	}
	swap(re.prog.code)
	for _, look := range re.prog.looks {
		swap(look.code)
	}
}

// TestBackrefNeedsItsGroupInOrder pins that a group whose end comes before
// its start counts as unset: a back reference to it matches nothing.
func TestBackrefNeedsItsGroupInOrder(t *testing.T) {
	t.Parallel()
	for _, flags := range []string{"", "i", "u", "iu"} {
		for _, tc := range []struct {
			src   string
			start int
			want  []int
		}{
			{`(ab)\1c`, 0, []int{0, 3, 2, 0}},
			{`(?<n>ab)\k<n>c`, 0, []int{0, 3, 2, 0}},
			{`(?<=\1(ab))c`, 2, []int{2, 3, 2, 0}},
		} {
			re, err := Compile(tc.src, flags)
			if err != nil {
				t.Fatal(err)
			}
			swapGroupOne(re)
			if got, err := re.MatchChecked(utf16.Encode([]rune("abc")), tc.start, nil); err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("/%s/%s: %v, %v, want %v", tc.src, flags, got, err, tc.want)
			}
			if got, err := re.SearchASCIICheckedInto(nil, "abc", tc.start, nil); err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("/%s/%s on bytes: %v, %v, want %v", tc.src, flags, got, err, tc.want)
			}
			wide, err := CompileUTF8(tc.src, flags)
			if err != nil {
				t.Fatal(err)
			}
			swapGroupOne(wide)
			if got, err := wide.MatchUTF8Into(nil, "abc", tc.start, nil); err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("/%s/%s on UTF-8: %v, %v, want %v", tc.src, flags, got, err, tc.want)
			}
		}
	}
}
