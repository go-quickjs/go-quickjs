package wtf8

import (
	"math/rand"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

// The high and low halves of U+1F600 GRINNING FACE, used throughout as
// representative surrogates.
const (
	hi = 0xD83D
	lo = 0xDE00
)

func TestGoRefusesToEncodeSurrogates(t *testing.T) {
	// This is the reason the package exists. If Go ever started encoding
	// surrogates, the hand-rolled encoder could be dropped.
	var sb strings.Builder
	sb.WriteRune(hi)
	if sb.String() != string(utf8.RuneError) {
		t.Fatalf("WriteRune(%#x) produced % x; Go's behaviour has changed and "+
			"this package's premise should be revisited", hi, sb.String())
	}
}

func TestRoundTripLoneSurrogate(t *testing.T) {
	for _, r := range []rune{0xD800, 0xDBFF, 0xDC00, 0xDFFF, hi, lo} {
		encoded := string(AppendRune(nil, r))
		if len(encoded) != 3 {
			t.Errorf("encoding %#x produced %d bytes, want 3", r, len(encoded))
		}
		got, size := DecodeRune(encoded)
		if got != r || size != 3 {
			t.Errorf("DecodeRune(encoding of %#x) = (%#x, %d), want (%#x, 3)",
				r, got, size, r)
		}
		// The code unit must survive a trip through UTF-16 as well.
		units := ToUTF16(encoded)
		if len(units) != 1 || rune(units[0]) != r {
			t.Errorf("ToUTF16(encoding of %#x) = %#x, want one unit %#x",
				r, units, r)
		}
	}
}

func TestOrdinaryTextIsUnchanged(t *testing.T) {
	// WTF-8 and UTF-8 must agree on every well-formed string, or the encoding
	// would not be a drop-in replacement.
	for _, s := range []string{
		"", "abc", "café", "变量", "\U0001F600", "a\U0001F600b",
		"mixed ASCII and 日本語 text",
	} {
		if got := FromUTF16(ToUTF16(s)); got != s {
			t.Errorf("round trip of %q gave %q", s, got)
		}
		if !WellFormed(s) {
			t.Errorf("%q should be well formed", s)
		}
		if got := ToWellFormed(s); got != s {
			t.Errorf("ToWellFormed(%q) = %q, want it unchanged", s, got)
		}
	}
}

func TestSurrogatePairIsCombined(t *testing.T) {
	// A well-formed pair must become one code point, not two encoded halves,
	// so that the result is ordinary UTF-8.
	s := FromUTF16([]uint16{hi, lo})
	if s != "\U0001F600" {
		t.Errorf("FromUTF16(pair) = % x, want the emoji", s)
	}
	if len(s) != 4 {
		t.Errorf("combined pair is %d bytes, want 4 (ordinary UTF-8)", len(s))
	}
	if !WellFormed(s) {
		t.Error("a combined pair should be well formed")
	}
}

func TestUnpairedHalvesAreKept(t *testing.T) {
	tests := []struct {
		name  string
		units []uint16
	}{
		{"lone high", []uint16{hi}},
		{"lone low", []uint16{lo}},
		{"reversed pair", []uint16{lo, hi}},
		{"high then ASCII", []uint16{hi, 'a'}},
		{"ASCII then low", []uint16{'a', lo}},
		{"two highs", []uint16{hi, hi}},
		{"high at end", []uint16{'a', 'b', hi}},
	}
	for _, tt := range tests {
		s := FromUTF16(tt.units)
		got := ToUTF16(s)
		if len(got) != len(tt.units) {
			t.Errorf("%s: round trip gave %d units, want %d", tt.name, len(got), len(tt.units))
			continue
		}
		for i := range tt.units {
			if got[i] != tt.units[i] {
				t.Errorf("%s: unit %d = %#x, want %#x", tt.name, i, got[i], tt.units[i])
			}
		}
		if WellFormed(s) {
			t.Errorf("%s: should not be well formed", tt.name)
		}
	}
}

func TestCount(t *testing.T) {
	tests := []struct {
		units []uint16
		want  int
	}{
		{[]uint16{}, 0},
		{[]uint16{'a', 'b'}, 2},
		{[]uint16{hi}, 1},
		{[]uint16{hi, lo}, 2}, // a pair is two code units
		{[]uint16{'a', hi, 'b'}, 3},
		{[]uint16{lo, hi}, 2}, // reversed halves are two lone surrogates
	}
	for _, tt := range tests {
		s := FromUTF16(tt.units)
		if got := Count(s); got != tt.want {
			t.Errorf("Count(%#x) = %d, want %d", tt.units, got, tt.want)
		}
	}
	// Counting must agree with the code units the same string decodes to.
	for _, s := range []string{"abc", "café", "\U0001F600", "变量x"} {
		if Count(s) != len(ToUTF16(s)) {
			t.Errorf("Count(%q) disagrees with ToUTF16", s)
		}
	}
}

func TestToWellFormed(t *testing.T) {
	// Each lone surrogate becomes exactly one replacement character.
	s := FromUTF16([]uint16{'a', hi, 'b'})
	got := ToWellFormed(s)
	if got != "a�b" {
		t.Errorf("ToWellFormed = %q, want %q", got, "a�b")
	}
	// A valid pair must survive untouched.
	pair := FromUTF16([]uint16{hi, lo})
	if ToWellFormed(pair) != pair {
		t.Error("a valid surrogate pair should be left alone")
	}
}

func TestRuneLen(t *testing.T) {
	tests := []struct {
		r    rune
		want int
	}{
		{'a', 1},
		{0xE9, 2},    // é
		{0x4E2D, 3},  // 中
		{0x1F600, 4}, // emoji
		{hi, 3},      // a lone surrogate takes the three-byte form
		{lo, 3},
	}
	for _, tt := range tests {
		if got := RuneLen(tt.r); got != tt.want {
			t.Errorf("RuneLen(%#x) = %d, want %d", tt.r, got, tt.want)
		}
		if got := len(AppendRune(nil, tt.r)); got != tt.want {
			t.Errorf("AppendRune(%#x) wrote %d bytes, want %d", tt.r, got, tt.want)
		}
	}
}

func TestDecodeRuneMatchesUTF8ForValidInput(t *testing.T) {
	// For any string without a lone surrogate the decoder must behave exactly
	// like the standard one, so that ordinary text takes the same path.
	for _, s := range []string{"a", "é", "中", "\U0001F600", "\xff", ""} {
		gotR, gotN := DecodeRune(s)
		wantR, wantN := utf8.DecodeRuneInString(s)
		if gotR != wantR || gotN != wantN {
			t.Errorf("DecodeRune(%q) = (%#x, %d), want (%#x, %d)",
				s, gotR, gotN, wantR, wantN)
		}
	}
}

func TestIsSurrogate(t *testing.T) {
	for _, r := range []rune{0xD800, 0xDBFF, 0xDC00, 0xDFFF} {
		if !IsSurrogate(r) {
			t.Errorf("IsSurrogate(%#x) = false", r)
		}
	}
	for _, r := range []rune{'a', 0xD7FF, 0xE000, 0x1F600} {
		if IsSurrogate(r) {
			t.Errorf("IsSurrogate(%#x) = true", r)
		}
	}
}

func TestIsASCII(t *testing.T) {
	if !IsASCII("plain") || !IsASCII("") {
		t.Error("ASCII strings should be recognized")
	}
	if IsASCII("café") || IsASCII(FromUTF16([]uint16{hi})) {
		t.Error("non-ASCII strings should not be recognized as ASCII")
	}
}

func TestDecodeSurrogateRejectsNonSurrogateThreeByteSequences(t *testing.T) {
	// 中 is a three-byte sequence starting 0xE4, and U+FFFD starts 0xEF; the
	// surrogate check must not claim either.
	for _, s := range []string{"中", "�", "퟿", ""} {
		if _, ok := DecodeSurrogateAt(s, 0); ok {
			t.Errorf("DecodeSurrogateAt(%q) claimed a surrogate", s)
		}
	}
	// A truncated encoding must not be misread either.
	enc := string(AppendRune(nil, hi))
	for i := 1; i < 3; i++ {
		if _, ok := DecodeSurrogateAt(enc[:i], 0); ok {
			t.Errorf("a %d-byte prefix was decoded as a surrogate", i)
		}
	}
}

func BenchmarkToUTF16ASCII(b *testing.B) {
	s := strings.Repeat("abcdefgh", 16)
	b.ReportAllocs()
	b.SetBytes(int64(len(s)))
	for b.Loop() {
		ToUTF16(s)
	}
}

func BenchmarkCountASCII(b *testing.B) {
	s := strings.Repeat("abcdefgh", 16)
	b.ReportAllocs()
	b.SetBytes(int64(len(s)))
	for b.Loop() {
		Count(s)
	}
}

// FromUTF16ASCII measures its text before writing it, and writes the common
// lengths out by hand. Both must give what encoding unit by unit gives, for
// every kind of unit: ASCII, two and three bytes, a pair, either half alone,
// and a pair split by the end of the slice.
func TestFromUTF16MatchesUnitByUnit(t *testing.T) {
	ref := func(u []uint16) string {
		var buf []byte
		for i := 0; i < len(u); i++ {
			c := rune(u[i])
			if c >= surrHighMin && c <= surrHighMax && i+1 < len(u) {
				if lo := rune(u[i+1]); lo >= surrLowMin && lo <= surrLowMax {
					buf = utf8.AppendRune(buf, utf16.DecodeRune(c, lo))
					i++
					continue
				}
			}
			buf = AppendRune(buf, c)
		}
		return string(buf)
	}
	units := []uint16{0, 'a', 0x7F, 0x80, 0x7FF, 0x800, 0xD7FF, 0xD800, 0xDBFF, 0xDC00, 0xDFFF, 0xE000, 0xFFFF}
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 20000; n++ {
		u := make([]uint16, rng.Intn(12))
		for i := range u {
			u[i] = units[rng.Intn(len(units))]
		}
		want := ref(u)
		got, ascii := FromUTF16ASCII(u)
		if got != want || ascii != IsASCII(want) || FromUTF16(u) != want {
			t.Fatalf("%x: got %q (ascii %v), want %q", u, got, ascii, want)
		}
	}
}

// wellFormedByRunes is WellFormed as it was written, a character at a time,
// which TestWellFormedMatchesDecoding holds the search for 0xED to.
func wellFormedByRunes(s string) bool {
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			i++
			continue
		}
		if _, ok := decodeSurrogateAt(s, i); ok {
			return false
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return true
}

// TestWellFormedMatchesDecoding pins WellFormed to the decoding it replaced,
// over text of lone surrogates, pairs, the characters that share 0xED with
// them (U+D000 to U+D7FF) and malformed bytes, a 0xED cut short at the end.
func TestWellFormedMatchesDecoding(t *testing.T) {
	pieces := []string{"a", "\xc3\xa9", "\xed\x9f\xbf", "\xed\x80\x80", "\xed\xa0\x80", "\xed\xbf\xbf",
		"\xed", "\xed\xa0", "\xf0\x9f\x98\x80", "\xe2\xed\xa0\x80", "\xff", "\x80"}
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 20000; n++ {
		var b strings.Builder
		for k := rng.Intn(6); k >= 0; k-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		s := b.String()
		if got, want := WellFormed(s), wellFormedByRunes(s); got != want {
			t.Fatalf("WellFormed(%q) = %v, want %v", s, got, want)
		}
	}
	for _, s := range []string{"", "abc", "\xed\xa0\x80", "x\xed\xb0\x80", "\xed\x9f\xbf\xed\xa0\x80"} {
		if got, want := WellFormed(s), wellFormedByRunes(s); got != want {
			t.Errorf("WellFormed(%q) = %v, want %v", s, got, want)
		}
	}
}

// oldCount is Count without the characters it tells from their bytes: what
// the decoder says of each.
func oldCount(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if _, ok := decodeSurrogateAt(s, i); ok {
			n++
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
		i += size
	}
	return n
}

// Count reads bytes that are not WTF-8 as the decoder does, whichever they
// are, as what it tells from their bytes must not change what a string a host
// made counts for.
func TestCountAgreesWithTheDecoder(t *testing.T) {
	bytes := []byte{0, 'a', 0x7F, 0x80, 0x90, 0x9F, 0xA0, 0xBF, 0xC0, 0xC1, 0xC2, 0xDF, 0xE0, 0xE1, 0xEC, 0xED, 0xEE, 0xEF, 0xF0, 0xF1, 0xF3, 0xF4, 0xF5, 0xFF}
	r := rand.New(rand.NewSource(1))
	b := make([]byte, 0, 12)
	for range 2000000 {
		b = b[:0]
		for range r.Intn(12) {
			b = append(b, bytes[r.Intn(len(bytes))])
		}
		if got, want := Count(string(b)), oldCount(string(b)); got != want {
			t.Fatalf("Count(%x) = %d, want %d", b, got, want)
		}
	}
}

func TestASCIIPrefix(t *testing.T) {
	for n := range 40 {
		s := []byte(strings.Repeat("a", 40))
		if got := ASCIIPrefix(string(s[:n])); got != n {
			t.Errorf("ASCIIPrefix of %d ASCII bytes = %d", n, got)
		}
		for _, c := range []byte{0x80, 0xC3, 0xFF} {
			s[n] = c
			if got := ASCIIPrefix(string(s)); got != n {
				t.Errorf("ASCIIPrefix with %x at %d = %d", c, n, got)
			}
			if IsASCII(string(s)) {
				t.Errorf("IsASCII with %x at %d", c, n)
			}
		}
	}
}

// TestCanonical pins what a Go string of any bytes becomes: a byte no
// sequence takes is U+FFFD, one for each such byte, as ranging over the
// string decodes it, and surrogates encoded one by one that make a pair are
// the pair's code point -- the code units Count counts in both.
func TestCanonical(t *testing.T) {
	tests := []struct {
		in, want  string
		canonical bool
	}{
		{"", "", true},
		{"abc", "abc", true},
		{"café\U0001F600", "café\U0001F600", true},
		{"a\xed\xa0\xbd", "a\xed\xa0\xbd", true},                       // a lone high surrogate
		{"\xed\xb8\x80\xed\xa0\xbd", "\xed\xb8\x80\xed\xa0\xbd", true}, // low, then high
		{"x\xffy", "x\uFFFDy", false},
		{"ab\xff", "ab\uFFFD", false},
		{"a\xc3", "a\uFFFD", false},
		{"a\xe2\x82", "a\uFFFD\uFFFD", false},
		{"\xf0\x9f\x98", "\uFFFD\uFFFD\uFFFD", false},
		{"\xc0\x80", "\uFFFD\uFFFD", false}, // an overlong NUL
		{"\xed\xa0", "\uFFFD\uFFFD", false}, // a surrogate cut short
		{"\xed\xa0\xbd\xed\xb8\x80", "\U0001F600", false},
		{"\uFFFD", "\uFFFD", true}, // the replacement character itself
	}
	for _, tt := range tests {
		n, canonical := Scan(tt.in)
		if canonical != tt.canonical {
			t.Errorf("Scan(%q) canonical = %v, want %v", tt.in, canonical, tt.canonical)
		}
		got := Canonical(tt.in)
		if got != tt.want {
			t.Errorf("Canonical(%q) = %q, want %q", tt.in, got, tt.want)
		}
		if m, ok := Scan(got); !ok || m != n {
			t.Errorf("Canonical(%q) = %q: Scan gives %d, %v; want %d, true", tt.in, got, m, ok, n)
		}
		if n != len(ToUTF16(got)) {
			t.Errorf("Scan(%q) = %d units; Canonical's decode to %d", tt.in, n, len(ToUTF16(got)))
		}
	}
	// Random bytes: Canonical's output is canonical and keeps the count.
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		b := make([]byte, rng.Intn(12))
		for j := range b {
			b[j] = byte(rng.Intn(256))
			if rng.Intn(4) == 0 {
				b[j] = 0xED
			}
		}
		n, _ := Scan(string(b))
		out := Canonical(string(b))
		if m, ok := Scan(out); !ok || m != n {
			t.Fatalf("Canonical(%q) = %q: Scan gives %d, %v; want %d, true", b, out, m, ok, n)
		}
	}
}

func TestDecodeUTF16(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(9))
	for i := 0; i < 2000; i++ {
		u := make([]uint16, rng.Intn(128))
		for k := range u {
			u[k] = uint16(rng.Intn(65536))
		}
		text := FromUTF16(u)
		got := DecodeUTF16(text, len(u))
		if cap(got) != len(u) || !slices.Equal(got, u) {
			t.Fatalf("%x decoded to %x, want %x", text, got, u)
		}
	}
}
