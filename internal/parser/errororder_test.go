package parser

import "testing"

// A program with two errors reports the first the parser meets, and an
// error in the token after an assignment operator is met before the
// target the operator follows is checked: `new T = 262Error()` is the
// numeral's missing exponent, not the invalid target.
func TestAssignmentOperandsErrorBeforeTarget(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ src, want string }{
		{"new T = 262Error()", "SyntaxError: missing exponent (line 1, column 12)"},
		{"f() += 1e", "SyntaxError: missing exponent (line 1, column 9)"},
		{"f() ||= 'a", "SyntaxError: unterminated string literal (line 1, column 9)"},
		{"new T = 1", "SyntaxError: invalid assignment target (line 1, column 7)"},
		{"f() &&= 1", "SyntaxError: invalid assignment target (line 1, column 5)"},
		{"1 -= 2", "SyntaxError: invalid assignment target (line 1, column 3)"},
	} {
		_, err := Parse(c.src, Options{})
		if err == nil || err.Error() != c.want {
			t.Errorf("%q: %v, want %s", c.src, err, c.want)
		}
	}
}
