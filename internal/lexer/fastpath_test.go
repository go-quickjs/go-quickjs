package lexer

import (
	"fmt"
	"strings"
	"testing"
)

// dumpTokens is every token of src, with its kind, value, raw text and
// number, up to the end or the first error.
func dumpTokens(src string) string {
	l := New(src)
	var b strings.Builder
	for {
		tok, err := l.Next()
		if err != nil {
			fmt.Fprintf(&b, " ERR %v", err)
			break
		}
		if tok.Kind == EOF {
			break
		}
		fmt.Fprintf(&b, " [%v %q %q %v]", tok.Kind, tok.Value, tok.Raw, tok.Num)
	}
	return strings.TrimSpace(b.String())
}

// TestNumbersBesideNamesScanAsBefore holds the short decimal literals,
// which NextInto scans itself, and what may follow one -- a name, an
// escape, a separator, a dot, a non-ASCII character -- to what the
// numeric literal's full scan gave: the same tokens, and the same error,
// message and position.
func TestNumbersBesideNamesScanAsBefore(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ src, want string }{
		{"1a", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 2)"},
		{"1\\u0061", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 2)"},
		{"1\\u{61}", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 2)"},
		{"1\\", "[number \"1\" \"1\" 1] ERR SyntaxError: invalid escape in identifier (line 1, column 2)"},
		{"0x1a", "[number \"0x1a\" \"0x1a\" 26]"},
		{"1.5e", "ERR SyntaxError: missing exponent (line 1, column 4)"},
		{"0a", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 2)"},
		{"0\\u0061", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 2)"},
		{"0", "[number \"0\" \"0\" 0]"},
		{"7", "[number \"7\" \"7\" 7]"},
		{"123456789012345", "[number \"123456789012345\" \"123456789012345\" 1.23456789012345e+14]"},
		{"1234567890123456", "[number \"1234567890123456\" \"1234567890123456\" 1.234567890123456e+15]"},
		{"12345678901234567890", "[number \"12345678901234567890\" \"12345678901234567890\" 1.2345678901234567e+19]"},
		{"1_000", "[number \"1_000\" \"1_000\" 1000]"},
		{"1_", "ERR SyntaxError: invalid numeric separator (line 1, column 2)"},
		{"0_1", "ERR SyntaxError: a numeric separator may not follow a leading zero (line 1, column 2)"},
		{"08", "[number \"08\" \"08\" 8]"},
		{"09.5", "[number \"09.5\" \"09.5\" 9.5]"},
		{"010", "[number \"010\" \"010\" 8]"},
		{"1n", "[bigint \"1\" \"1n\" 0]"},
		{"0n", "[bigint \"0\" \"0n\" 0]"},
		{"1e3", "[number \"1e3\" \"1e3\" 1000]"},
		{"1.", "[number \"1.\" \"1.\" 1]"},
		{"1..toString", "[number \"1.\" \"1.\" 1] [punctuator \".\" \"\" 0] [identifier \"toString\" \"\" 0]"},
		{"5.toString", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 3)"},
		{"1$", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 2)"},
		{"1_a", "ERR SyntaxError: invalid numeric separator (line 1, column 2)"},
		{"1ℵ", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 2)"},
		{"1\\u00a0", "[number \"1\" \"1\" 1] ERR SyntaxError: invalid character in identifier (line 1, column 2)"},
		{"0.", "[number \"0.\" \"0.\" 0]"},
		{"0x", "ERR SyntaxError: missing digits after radix prefix (line 1, column 1)"},
		{"3in x", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 2)"},
		{"0in x", "ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column 2)"},
	} {
		if got := dumpTokens(c.src); got != c.want {
			t.Errorf("%q:\n got %s\nwant %s", c.src, got, c.want)
		}
	}
}

// TestReusedTokenHoldsNothingStale scans each source twice, once into one
// Token reused throughout, as the parser does, and once into a fresh Token
// for each token: NextInto clears a literal's fields only after a literal,
// and a token must not keep anything of the one before it.
func TestReusedTokenHoldsNothingStale(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`a = 1.5 + "s" - 'q\n' * 0x10 / b; c = 12n ? d : e`,
		"x = `t` + 2; y = `u\\x41` - z",
		`"\101" + 1; if (x) { return "a" } else 7`,
		"1;\n'x';\n`y`;\n0n;\nfoo",
		`f(1, "a", 2.5e3, 'b', 0b1, x, 0o7, y, #p, "\8")`,
		// A template part whose escape is ill formed has no value, after
		// a name as after anything else.
		"prio`\\u`rityLevel; a`\\x` + b `ok`",
	} {
		reused, fresh := New(src), New(src)
		var tok Token
		for i := 0; ; i++ {
			err1 := reused.NextInto(&tok)
			var want Token
			err2 := fresh.NextInto(&want)
			if (err1 == nil) != (err2 == nil) {
				t.Fatalf("%q token %d: errors %v and %v", src, i, err1, err2)
			}
			if err1 != nil {
				break
			}
			if tok != want {
				t.Errorf("%q token %d: reused %+v, fresh %+v", src, i, tok, want)
			}
			if tok.Kind == EOF {
				break
			}
		}
	}
}

// No IdentifierStart or digit may follow a numeric literal: the source
// character after one must be neither, so a name written right after a
// numeral, with an escape or after a BigInt's n or a legacy octal's
// digits, is a SyntaxError where it starts, as every engine has it.
func TestNumberThenIdentifierIsAnError(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		src string
		col int
	}{
		{"1a", 2}, {`1\u0061`, 2}, {`1\u{61}`, 2}, {"0x1g", 4}, {"1n_", 3}, {"1.5e3x", 6},
		{"3in []", 2}, {`0\u0061`, 2}, {`0b1\u0061`, 4}, {`1.\u0061`, 3}, {`1n\u0061`, 3},
		{`08\u0061`, 3}, {"010a", 4}, {"0777n", 5}, {"0n$", 3}, {`0x1\u0061`, 4},
	} {
		want := fmt.Sprintf("[] ERR SyntaxError: identifier starts immediately after numeric literal (line 1, column %d)", c.col)
		if got := "[] " + dumpTokens(c.src); got != want {
			t.Errorf("%q: %s, want %s", c.src, got, want)
		}
	}
}

// The literals a name may not follow still scan, with their values: the
// check is after a literal, not inside one.
func TestNumbersBeforeNoNameScan(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ src, want string }{
		{"0x1a", `[number "0x1a" "0x1a" 26]`},
		{"0b1", `[number "0b1" "0b1" 1]`},
		{"0o7", `[number "0o7" "0o7" 7]`},
		{"1e3", `[number "1e3" "1e3" 1000]`},
		{"1_000", `[number "1_000" "1_000" 1000]`},
		{".5", `[number ".5" ".5" 0.5]`},
		{"5..toString()", `[number "5." "5." 5] [punctuator "." "" 0] [identifier "toString" "" 0] [punctuator "(" "" 0] [punctuator ")" "" 0]`},
		{"1n", `[bigint "1" "1n" 0]`},
		{"0x1Fn", `[bigint "0x1F" "0x1Fn" 0]`},
		{"1 in x", `[number "1" "1" 1] [keyword "in" "" 0] [identifier "x" "" 0]`},
		{"1\u00a0", `[number "1" "1" 1]`},
	} {
		if got := dumpTokens(c.src); got != c.want {
			t.Errorf("%q: %s, want %s", c.src, got, c.want)
		}
	}
}
