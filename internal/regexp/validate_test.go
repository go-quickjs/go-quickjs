package regexp

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// validatePieces are what the patterns of TestValidateAgreesWithParse are
// made of: every kind of atom, group, escape, class and quantifier, and
// what is malformed about each.
var validatePieces = []string{
	"a", "b", "-", "^", "$", ".", "|", "(", ")", "(?:", "(?=", "(?!", "(?<=", "(?<!",
	"(?<n>", "(?<m>", "\\k<n>", "\\k<x>", "\\k", "(?i:", "(?-i:", "(?im-s:", "(?ii:", "(?i-i:",
	"[", "]", "[^", "\\d", "\\D", "\\w", "\\s", "\\b", "\\B", "\\1", "\\2", "\\0", "\\07", "\\8",
	"\\u0041", "\\u{1F600}", "\\u{110000}", "\\x4", "\\x41", "\\cA", "\\c1", "\\p{L}", "\\P{Lu}",
	"\\p{Script=Greek}", "\\p{RGI_Emoji}", "\\q{ab|c}", "&&", "--", "[a-z]", "[z-a]", "[\\d-z]",
	"*", "+", "?", "*?", "{2}", "{2,}", "{2,3}", "{3,2}", "{", "}", "{,1}", "\\", "\\/", "\\-",
	"😀", "é",
}

// validateFlags are the flags the patterns are checked under.
var validateFlags = []string{"", "u", "v", "i", "iu", "m", "s", "iv", "d"}

// Validate checks a pattern without building its tree (validateOnly), and
// must accept and reject exactly what a parse that builds it does, with
// the same message: it is what a regexp literal is checked by as the
// script is read, and the tree is built at its first use.
func TestValidateAgreesWithParse(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(1, 2))
	var b strings.Builder
	checked, accepted := 0, 0
	for i := 0; i < 8000; i++ {
		b.Reset()
		for n := rng.IntN(7) + 1; n > 0; n-- {
			b.WriteString(validatePieces[rng.IntN(len(validatePieces))])
		}
		pattern := b.String()
		for _, fs := range validateFlags {
			flags, err := ParseFlags(fs)
			if err != nil {
				t.Fatal(err)
			}
			_, _, _, perr := parse(pattern, flags, false)
			verr := validate(pattern, flags)
			checked++
			if perr == nil {
				accepted++
			}
			if fmt.Sprint(perr) != fmt.Sprint(verr) {
				t.Errorf("/%s/%s: parse says %v, validate %v", pattern, fs, perr, verr)
			}
		}
	}
	// Both kinds must be well represented for the agreement to mean much.
	if accepted < checked/10 || accepted > checked*9/10 {
		t.Errorf("%d of %d patterns accepted", accepted, checked)
	}
}
