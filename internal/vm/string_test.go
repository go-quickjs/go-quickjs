package vm

import (
	"fmt"
	"math"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unsafe"
)

// The number string cache: every number formats as ToString says, a
// number formatted again is the cached string from its second visit on,
// and a stream of numbers each formatted once leaves it there. Numbers that
// share an entry -- integers 64 apart, a double whose words land there,
// an integer and a double -- each keep their own string however
// they alternate, and the edges of the safe integers, which past 2^53 are
// placed as doubles, -0, NaN and the infinities give node's strings.
func TestRecurringDecimalStrings(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	slot := func(f float64) uint32 {
		bits := math.Float64bits(f)
		if i := int64(f); float64(i) == f && f > -1<<53 && f < 1<<53 {
			return uint32(i) & (numberStringsSize - 1)
		}
		return (uint32(bits) ^ uint32(bits>>32)) * 0x9E3779B9 >> (32 - numberStringsBits)
	}
	// A double in the slot of 1024 + 64k: 3.25, whose words, xored and
	// spread, fall there too (checked below).
	const double = 3.25
	cases := []struct {
		f    float64
		want string
	}{
		{1024, "1024"}, {1088, "1088"}, {-1088, "-1088"}, {double, "3.25"},
		{-1024, "-1024"}, {1056, "1056"}, {0.1, "0.1"}, {-2.5e-7, "-2.5e-7"},
		{1e21, "1e+21"}, {123456789012, "123456789012"}, {5e-324, "5e-324"},
		{math.NaN(), "NaN"}, {math.Inf(1), "Infinity"}, {math.Inf(-1), "-Infinity"},
		{math.Copysign(0, -1), "0"},
		{1 << 53, "9007199254740992"}, {1<<53 - 1, "9007199254740991"}, {1<<53 - 2, "9007199254740990"},
		{1<<53 + 2, "9007199254740994"}, {-(1 << 53), "-9007199254740992"}, {-(1 << 53) - 2, "-9007199254740994"},
		{-(1<<53 - 1), "-9007199254740991"},
	}
	if slot(1024) != slot(1088) || slot(1024) != slot(double) {
		t.Fatalf("slots %d, %d, %d: the test's numbers should share one", slot(1024), slot(1088), slot(double))
	}
	check := func(round int, c int) {
		t.Helper()
		if got := r.numberString(cases[c].f).Go(); got != cases[c].want {
			t.Fatalf("round %d: %v formatted %q, want %q", round, cases[c].f, got, cases[c].want)
		}
	}
	for round := range 3 {
		for c := range cases {
			check(round, c)
		}
		// Alternating in the shared slot, twice in a row, and back.
		for _, c := range []int{0, 1, 3, 0, 0, 3, 3, 1, 0, 2, 2} {
			check(round, c)
		}
	}
	// A second visit in a row admits a number; then it is the cached string,
	// before and after 10,000 numbers each formatted once.
	r.numberString(0.25)
	kept := r.numberString(0.25)
	if r.numberString(0.25) != kept {
		t.Fatal("a number formatted again is not the cached string")
	}
	for i := range 10000 {
		r.numberString(float64(i) + 0.5)
	}
	if r.numberString(0.25) != kept {
		t.Fatal("numbers formatted once displaced a recurring one")
	}
}

func TestStringLengthIsInCodeUnits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		s    string
		want int
	}{
		{"", 0},
		{"abc", 3},
		{"café", 4},       // é is one code unit
		{"变量", 2},         // CJK characters are one code unit each
		{"\U0001F600", 2}, // an emoji is a surrogate pair, so two units
		{"a\U0001F600b", 4},
	}
	for _, tt := range tests {
		if got := NewString(tt.s).Len(); got != tt.want {
			t.Errorf("NewString(%q).Len() = %d, want %d", tt.s, got, tt.want)
		}
	}
}

func TestStringASCIIDetection(t *testing.T) {
	t.Parallel()
	if !NewString("plain ascii").ascii {
		t.Error("an ASCII string should take the fast path")
	}
	if NewString("café").ascii {
		t.Error("a non-ASCII string must not claim the ASCII fast path")
	}
}

func TestCharCodeAt(t *testing.T) {
	t.Parallel()
	s := NewString("abc")
	for i, want := range []int{'a', 'b', 'c'} {
		if got := s.CharCodeAt(i); got != want {
			t.Errorf("CharCodeAt(%d) = %d, want %d", i, got, want)
		}
	}
	if s.CharCodeAt(3) != -1 || s.CharCodeAt(-1) != -1 {
		t.Error("an out-of-range index should give -1")
	}

	// A surrogate pair must be readable as its two halves.
	emoji := NewString("\U0001F600")
	if got := emoji.CharCodeAt(0); got != 0xD83D {
		t.Errorf("high surrogate = %#x, want 0xD83D", got)
	}
	if got := emoji.CharCodeAt(1); got != 0xDE00 {
		t.Errorf("low surrogate = %#x, want 0xDE00", got)
	}
	// CodePointAt combines them again.
	if got := emoji.CodePointAt(0); got != 0x1F600 {
		t.Errorf("CodePointAt(0) = %#x, want 0x1F600", got)
	}
}

func TestSubstring(t *testing.T) {
	t.Parallel()
	s := NewString("hello world")
	tests := []struct {
		start, end int
		want       string
	}{
		{0, 5, "hello"},
		{6, 11, "world"},
		{0, 11, "hello world"},
		{3, 3, ""},
		{5, 2, ""},              // an inverted range is empty
		{0, 100, "hello world"}, // clamped to the length
	}
	for _, tt := range tests {
		if got := s.Substring(tt.start, tt.end).Go(); got != tt.want {
			t.Errorf("Substring(%d, %d) = %q, want %q", tt.start, tt.end, got, tt.want)
		}
	}
}

func TestSubstringSplittingASurrogatePair(t *testing.T) {
	t.Parallel()
	// Slicing between the halves of a pair is legal and yields a lone
	// surrogate, which must survive rather than becoming U+FFFD.
	s := NewString("a\U0001F600b")
	half := s.Substring(1, 2)
	if half.Len() != 1 {
		t.Fatalf("length = %d, want 1", half.Len())
	}
	if got := half.CharCodeAt(0); got != 0xD83D {
		t.Errorf("lone surrogate = %#x, want 0xD83D", got)
	}
}

func TestConcat(t *testing.T) {
	t.Parallel()
	a, b := NewString("foo"), NewString("bar")
	if got := a.Concat(b).Go(); got != "foobar" {
		t.Errorf("Concat = %q, want %q", got, "foobar")
	}
	// Concatenating with the empty string returns the other operand unchanged.
	if a.Concat(NewString("")) != a {
		t.Error("appending an empty string should return the original")
	}
	if NewString("").Concat(a) != a {
		t.Error("prepending an empty string should return the original")
	}
}

func TestConcatBuildsARope(t *testing.T) {
	t.Parallel()
	// Long concatenations must defer the copy, or repeated appends are
	// quadratic. The result is still correct once flattened.
	long := NewString(strings.Repeat("x", 100))
	r := long.Concat(NewString(strings.Repeat("y", 100)))
	if r.left == nil {
		t.Error("a long concatenation should produce a rope")
	}
	if r.Len() != 200 {
		t.Errorf("rope length = %d, want 200", r.Len())
	}
	want := strings.Repeat("x", 100) + strings.Repeat("y", 100)
	if got := r.Go(); got != want {
		t.Errorf("flattened rope is wrong (len %d, want %d)", len(got), len(want))
	}
	// Flattening is idempotent.
	if got := r.Go(); got != want {
		t.Error("flattening twice changed the value")
	}
}

func TestDeepRopeFlattensWithoutStackOverflow(t *testing.T) {
	t.Parallel()
	// A loop of `s += x` builds a left-leaning chain as deep as the iteration
	// count. Flattening must not recurse over it.
	s := NewString(strings.Repeat("a", 64))
	const n = 200000
	for i := 0; i < n; i++ {
		s = s.Concat(NewString("b"))
	}
	if s.Len() != 64+n {
		t.Fatalf("length = %d, want %d", s.Len(), 64+n)
	}
	got := s.Go()
	if len(got) != 64+n {
		t.Fatalf("flattened length = %d, want %d", len(got), 64+n)
	}
	if !strings.HasPrefix(got, strings.Repeat("a", 64)) || got[64] != 'b' {
		t.Error("flattened rope has the wrong contents")
	}
}

func TestEquals(t *testing.T) {
	t.Parallel()
	if !NewString("abc").Equals(NewString("abc")) {
		t.Error("equal strings should compare equal")
	}
	if NewString("abc").Equals(NewString("abd")) {
		t.Error("different strings should not compare equal")
	}
	if NewString("ab").Equals(NewString("abc")) {
		t.Error("strings of different lengths should not compare equal")
	}
	// A rope must compare equal to the flat string with the same contents.
	rope := NewString(strings.Repeat("x", 100)).Concat(NewString(strings.Repeat("y", 100)))
	flat := NewString(strings.Repeat("x", 100) + strings.Repeat("y", 100))
	if !rope.Equals(flat) {
		t.Error("a rope should equal the flat string with the same contents")
	}
}

func TestCompare(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a, b string
		want int
	}{
		{"a", "b", -1},
		{"b", "a", 1},
		{"a", "a", 0},
		{"ab", "abc", -1},
		{"abc", "ab", 1},
		{"", "a", -1},
		// Comparison is by code unit, so a non-ASCII string orders by its
		// UTF-16 value.
		{"a", "é", -1},
	}
	for _, tt := range tests {
		got := NewString(tt.a).Compare(NewString(tt.b))
		if (got < 0) != (tt.want < 0) || (got > 0) != (tt.want > 0) {
			t.Errorf("Compare(%q, %q) = %d, want sign of %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestIndexOf(t *testing.T) {
	t.Parallel()
	s := NewString("hello world hello")
	tests := []struct {
		needle string
		from   int
		want   int
	}{
		{"hello", 0, 0},
		{"hello", 1, 12},
		{"world", 0, 6},
		{"missing", 0, -1},
		{"", 0, 0},
		{"", 5, 5},
		{"o", 5, 7},
	}
	for _, tt := range tests {
		if got := s.IndexOf(NewString(tt.needle), tt.from); got != tt.want {
			t.Errorf("IndexOf(%q, %d) = %d, want %d", tt.needle, tt.from, got, tt.want)
		}
	}
	// Searching a non-ASCII string uses the code-unit path.
	u := NewString("变量 test 变量")
	if got := u.IndexOf(NewString("test"), 0); got != 3 {
		t.Errorf("IndexOf on a non-ASCII string = %d, want 3", got)
	}
}

func TestArrayIndexRecognition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		idx  uint32
		ok   bool
	}{
		{"0", 0, true},
		{"1", 1, true},
		{"42", 42, true},
		{"4294967294", 4294967294, true}, // the largest legal index
		{"4294967295", 0, false},         // reserved as the length
		{"01", 0, false},                 // not canonical
		{"1.0", 0, false},
		{"-1", 0, false},
		{"", 0, false},
		{"abc", 0, false},
		{"12345678901", 0, false}, // too long
	}
	for _, tt := range tests {
		idx, ok := arrayIndexOf(tt.name)
		if ok != tt.ok || (ok && idx != tt.idx) {
			t.Errorf("arrayIndexOf(%q) = (%d, %v), want (%d, %v)",
				tt.name, idx, ok, tt.idx, tt.ok)
		}
	}
}

func BenchmarkConcatLoop(b *testing.B) {
	// The rope representation is what keeps this linear.
	b.ReportAllocs()
	for b.Loop() {
		s := NewString("")
		for i := 0; i < 1000; i++ {
			s = s.Concat(NewString("abcdefgh"))
		}
		if s.Len() != 8000 {
			b.Fatalf("length = %d", s.Len())
		}
	}
}

func BenchmarkNewStringASCII(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		NewString("a moderately long ascii string for scanning")
	}
}

// newStringFromUnits builds a String from raw UTF-16 code units, which is how a
// script produces one via String.fromCharCode.
func newStringFromUnits(units ...uint16) *String { return fromUnits(units) }

// TestLoneSurrogateStringOperations checks that an unpaired surrogate behaves
// like any other code unit through every string operation.
//
// JavaScript strings are not required to be well formed, so these are ordinary
// values a script can produce and must keep working with.
func TestLoneSurrogateStringOperations(t *testing.T) {
	t.Parallel()
	const hi, lo = 0xD83D, 0xDE00

	t.Run("length counts one unit", func(t *testing.T) {
		if got := newStringFromUnits(hi).Len(); got != 1 {
			t.Errorf("Len() = %d, want 1", got)
		}
		if got := newStringFromUnits('a', hi, 'b').Len(); got != 3 {
			t.Errorf("Len() = %d, want 3", got)
		}
		// A valid pair is still two units.
		if got := newStringFromUnits(hi, lo).Len(); got != 2 {
			t.Errorf("Len() of a pair = %d, want 2", got)
		}
	})

	t.Run("charCodeAt reads it back", func(t *testing.T) {
		s := newStringFromUnits('a', hi, 'b')
		for i, want := range []int{'a', hi, 'b'} {
			if got := s.CharCodeAt(i); got != want {
				t.Errorf("CharCodeAt(%d) = %#x, want %#x", i, got, want)
			}
		}
	})

	t.Run("codePointAt does not combine an unpaired half", func(t *testing.T) {
		// A high surrogate not followed by a low one is its own code point.
		s := newStringFromUnits(hi, 'a')
		if got := s.CodePointAt(0); got != hi {
			t.Errorf("CodePointAt(0) = %#x, want %#x", got, hi)
		}
		// A valid pair does combine.
		if got := newStringFromUnits(hi, lo).CodePointAt(0); got != 0x1F600 {
			t.Errorf("CodePointAt(0) of a pair = %#x, want 0x1F600", got)
		}
	})

	t.Run("substring preserves it", func(t *testing.T) {
		s := newStringFromUnits('a', hi, lo, 'b')
		// Splitting the pair leaves a lone surrogate on each side.
		left, right := s.Substring(0, 2), s.Substring(2, 4)
		if left.Len() != 2 || left.CharCodeAt(1) != hi {
			t.Errorf("left half lost the high surrogate: %#x", left.CharCodeAt(1))
		}
		if right.Len() != 2 || right.CharCodeAt(0) != lo {
			t.Errorf("right half lost the low surrogate: %#x", right.CharCodeAt(0))
		}
	})

	t.Run("concat rejoins into a valid pair", func(t *testing.T) {
		joined := newStringFromUnits(hi).Concat(newStringFromUnits(lo))
		if joined.Len() != 2 {
			t.Fatalf("Len() = %d, want 2", joined.Len())
		}
		if joined.CodePointAt(0) != 0x1F600 {
			t.Errorf("rejoined halves = %#x, want 0x1F600", joined.CodePointAt(0))
		}
	})

	t.Run("equality distinguishes surrogates", func(t *testing.T) {
		if !newStringFromUnits(hi).Equals(newStringFromUnits(hi)) {
			t.Error("identical lone surrogates should compare equal")
		}
		if newStringFromUnits(hi).Equals(newStringFromUnits(lo)) {
			t.Error("different surrogates should not compare equal")
		}
		// A lone surrogate must not equal the replacement character, which is
		// what a lossy encoding would turn it into.
		if newStringFromUnits(hi).Equals(NewString("�")) {
			t.Error("a lone surrogate should not equal U+FFFD")
		}
	})

	t.Run("ordering is by code unit", func(t *testing.T) {
		// 'a' (0x61) sorts before a surrogate (0xD83D).
		if newStringFromUnits('a').Compare(newStringFromUnits(hi)) >= 0 {
			t.Error("'a' should sort before a high surrogate")
		}
		// A high surrogate sorts before a low one.
		if newStringFromUnits(hi).Compare(newStringFromUnits(lo)) >= 0 {
			t.Error("a high surrogate should sort before a low one")
		}
	})

	t.Run("indexOf finds one", func(t *testing.T) {
		s := newStringFromUnits('a', 'b', hi, 'c')
		if got := s.IndexOf(newStringFromUnits(hi), 0); got != 2 {
			t.Errorf("IndexOf(lone surrogate) = %d, want 2", got)
		}
		if got := s.IndexOf(newStringFromUnits(lo), 0); got != -1 {
			t.Errorf("IndexOf(absent surrogate) = %d, want -1", got)
		}
	})

	t.Run("not treated as ASCII", func(t *testing.T) {
		if newStringFromUnits(hi).ascii {
			t.Error("a lone surrogate must not take the ASCII fast path")
		}
	})
}

// TestLoneSurrogateRoundTripsThroughGoString checks the boundary where a
// JavaScript string is handed to Go code and back.
func TestLoneSurrogateRoundTripsThroughGoString(t *testing.T) {
	t.Parallel()
	const hi = 0xD83D
	original := newStringFromUnits('a', hi, 'b')

	// Go() must not be lossy: rebuilding from the bytes gives the same units.
	rebuilt := NewString(original.Go())
	if rebuilt.Len() != original.Len() {
		t.Fatalf("length changed: %d -> %d", original.Len(), rebuilt.Len())
	}
	for i := 0; i < original.Len(); i++ {
		if rebuilt.CharCodeAt(i) != original.CharCodeAt(i) {
			t.Errorf("unit %d changed: %#x -> %#x",
				i, original.CharCodeAt(i), rebuilt.CharCodeAt(i))
		}
	}
}

// TestLoneSurrogateSurvivesRopeFlattening checks that the deferred-copy path
// preserves surrogates too, on both sides of a rope boundary.
func TestLoneSurrogateSurvivesRopeFlattening(t *testing.T) {
	t.Parallel()
	const hi, lo = 0xD83D, 0xDE00
	pad := NewString(strings.Repeat("x", 100))

	// Two high halves meet at the boundary, so nothing pairs and the copy is
	// deferred, which is what makes this a rope at all.
	left := pad.Concat(newStringFromUnits(hi))
	rope := left.Concat(newStringFromUnits(hi).Concat(pad))
	if rope.left == nil {
		t.Fatal("expected a rope")
	}
	if got, want := rope.Len(), 100+1+1+100; got != want {
		t.Fatalf("Len() = %d, want %d", got, want)
	}
	// Flattening must leave both halves where they were.
	if got := rope.CharCodeAt(100); got != hi {
		t.Errorf("unit 100 = %#x, want %#x", got, hi)
	}
	if got := rope.CharCodeAt(101); got != hi {
		t.Errorf("unit 101 = %#x, want %#x", got, hi)
	}

	// Where the two halves do pair, they are one character: the concatenation
	// spells it as one sequence rather than deferring a copy that would leave
	// two, since a character has one spelling whatever built it.
	joined := left.Concat(newStringFromUnits(lo).Concat(pad))
	if got, want := joined.Len(), 100+1+1+100; got != want {
		t.Fatalf("Len() = %d, want %d", got, want)
	}
	if got := joined.CharCodeAt(100); got != hi {
		t.Errorf("unit 100 = %#x, want %#x", got, hi)
	}
	if got := joined.CharCodeAt(101); got != lo {
		t.Errorf("unit 101 = %#x, want %#x", got, lo)
	}
	if got := joined.CodePointAt(100); got != 0x1F600 {
		t.Errorf("CodePointAt(100) = %#x, want 0x1F600", got)
	}
	if got, want := joined.Go(), pad.Go()+"\U0001F600"+pad.Go(); got != want {
		t.Errorf("joined = %q, want %q", got, want)
	}
}

// TestSearchUnitsMatchesNaive checks the linear searches against the obvious
// quadratic ones, on random strings over a small alphabet where near misses
// are everywhere.
func TestSearchUnitsMatchesNaive(t *testing.T) {
	t.Parallel()
	naive := func(a, b []uint16, from int) int {
		for i := from; i+len(b) <= len(a); i++ {
			if slices.Equal(a[i:i+len(b)], b) {
				return i
			}
		}
		return -1
	}
	naiveLast := func(a, b []uint16, end int) int {
		for i := min(end, len(a)-len(b)); i >= 0; i-- {
			if slices.Equal(a[i:i+len(b)], b) {
				return i
			}
		}
		return -1
	}
	rng := rand.New(rand.NewSource(1))
	gen := func(n int) []uint16 {
		out := make([]uint16, n)
		for i := range out {
			out[i] = uint16('a' + rng.Intn(2))
		}
		return out
	}
	for n := 0; n < 20000; n++ {
		a, b := gen(rng.Intn(60)), gen(rng.Intn(20))
		from := rng.Intn(len(a) + 1)
		if got, want := indexUnits(a, b, from), naive(a, b, from); got != want {
			t.Fatalf("indexUnits(%q, %q, %d) = %d, want %d", string(utf16.Decode(a)), string(utf16.Decode(b)), from, got, want)
		}
		if end := rng.Intn(len(a)+1) - len(b); end >= 0 {
			if got, want := lastIndexUnits(a, b, end), naiveLast(a, b, end); got != want {
				t.Fatalf("lastIndexUnits(%q, %q, %d) = %d, want %d", string(utf16.Decode(a)), string(utf16.Decode(b)), end, got, want)
			}
		}
	}
}

// A lone surrogate cut off either end of a flat string leaves what the
// other units make: their bytes, their count and what the ends are.
func TestTrimSurrogateEnds(t *testing.T) {
	t.Parallel()
	for _, u := range [][]uint16{
		{}, {'x'}, {'é'}, {0xd800}, {0xdc00}, {0xd83d, 0xde00},
		{0xdc00, 'a', 0xd800}, utf16.Encode([]rune(strings.Repeat("界😀", 512))),
	} {
		want := fromUnits(u)
		hi := fromUnits(append(slices.Clone(u), 0xd800))
		lo := fromUnits(append([]uint16{0xdc00}, u...))
		for _, got := range []*String{hi.withoutLast(), lo.withoutFirst()} {
			if got.Go() != want.Go() || got.length != want.length || got.ascii != want.ascii ||
				got.startsLow != want.startsLow || got.endsHigh != want.endsHigh {
				t.Fatalf("trimming around %x gave %+v, want %+v", u, got, want)
			}
		}
	}
}

// TestConcatAcrossSurrogatesAgreesWithUnits pins that joining strings whose
// ends are the halves of a pair -- which takes the halves off the ends of
// the ropes rather than flattening them -- gives the code units of the
// pieces laid end to end, in the one WTF-8 spelling those units have,
// whatever shape of rope either side is.
func TestConcatAcrossSurrogatesAgreesWithUnits(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(3))
	pieces := [][]uint16{
		{0xD83D}, {0xDE00}, {'a'}, {0xD83D, 'x', 0xDE00}, {0xDE00, 'b', 0xD83D},
		{0xD800, 0xD800}, {0xDC00, 0xDC00}, []uint16(utf16.Encode([]rune(strings.Repeat("long enough to be a rope ", 3)))),
	}
	for trial := 0; trial < 2000; trial++ {
		var want []uint16
		s := emptyString
		for n := rng.Intn(12); n >= 0; n-- {
			p := pieces[rng.Intn(len(pieces))]
			want = append(want, p...)
			if rng.Intn(2) == 0 {
				s = s.Concat(fromUnits(p))
			} else {
				// Built up from the other side, a rope leans the other way.
				var rest []uint16
				for m := rng.Intn(3); m >= 0; m-- {
					rest = append(rest, pieces[rng.Intn(len(pieces))]...)
				}
				want = append(want, rest...)
				s = s.Concat(fromUnits(p).Concat(fromUnits(rest)))
			}
		}
		if got := s.codeUnits(); !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Fatalf("trial %d: units %x, want %x", trial, got, want)
		}
		if s.length != len(want) {
			t.Fatalf("trial %d: length %d, want %d", trial, s.length, len(want))
		}
		if flat := fromUnits(want); s.Go() != flat.Go() {
			t.Fatalf("trial %d: spelled %q, want %q", trial, s.Go(), flat.Go())
		}
	}
}

// TestPrefixCutsWhereACharacterBegins pins what a bound function's name
// shows of a long one.
func TestPrefixCutsWhereACharacterBegins(t *testing.T) {
	t.Parallel()
	s := NewString(strings.Repeat("é", 40)).Concat(NewString(strings.Repeat("x", 40)))
	for max, want := range map[int]string{
		5: "éé", 6: "ééé", 200: strings.Repeat("é", 40) + strings.Repeat("x", 40),
	} {
		if got := s.prefix(max); got != want {
			t.Errorf("prefix(%d) = %q, want %q", max, got, want)
		}
	}
}

// A rope of any shape flattens to its pieces in order: built by appends (a
// left spine, which flatten walks without a stack, filling its buffer from
// the end), by prepends, by joining ropes, and by appending ropes, with
// non-ASCII pieces and surrogate halves that the joins make code points of.
func TestRopesOfEveryShapeFlatten(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(7))
	units := func(s string) []uint16 { return utf16.Encode([]rune(s)) }
	pieces := [][]uint16{units("a"), units("bc"), units(strings.Repeat("d", 70)), units("é"), units("𝄞"),
		{0xd83d}, {0xde00}, units("xyz"), units(strings.Repeat("é", 40))}
	for round := range 300 {
		var build func(depth int) (*String, []uint16)
		build = func(depth int) (*String, []uint16) {
			if depth == 0 || rng.Intn(4) == 0 {
				p := pieces[rng.Intn(len(pieces))]
				return fromUnits(p), slices.Clone(p)
			}
			switch rng.Intn(3) {
			case 0:
				// Appends: a left spine.
				s, u := build(depth - 1)
				for range 1 + rng.Intn(30) {
					t, tu := build(0)
					s, u = s.Concat(t), append(u, tu...)
				}
				return s, u
			case 1:
				// Prepends: a right spine.
				s, u := build(depth - 1)
				for range 1 + rng.Intn(30) {
					t, tu := build(0)
					s, u = t.Concat(s), append(slices.Clone(tu), u...)
				}
				return s, u
			}
			a, au := build(depth - 1)
			b, bu := build(depth - 1)
			return a.Concat(b), append(au, bu...)
		}
		s, want := build(4)
		if s.Len() != len(want) {
			t.Fatalf("round %d: length %d, want %d", round, s.Len(), len(want))
		}
		if got := s.codeUnits(); !slices.Equal(got, want) {
			t.Fatalf("round %d: flattened to %q, want %q", round, string(utf16.Decode(got)), string(utf16.Decode(want)))
		}
	}
}

// Flattening a rope built by appends makes its buffer and nothing else: a
// stack of the pieces still to write had cost 40 bytes a character, and
// sizing the buffer as much again.
func TestAppendedRopeFlattensInOneAllocation(t *testing.T) {
	ropes := make([]*String, 0, 101)
	for range 101 {
		s := NewString(strings.Repeat("a", 64))
		for range 5000 {
			s = s.Concat(NewString("b"))
		}
		ropes = append(ropes, s)
	}
	i := 0
	if n := testing.AllocsPerRun(100, func() {
		ropes[i].flatten()
		i++
	}); n > 1 {
		t.Errorf("flattening a rope of 5,000 appends made %v allocations", n)
	}
	if got := ropes[0].Go(); got != strings.Repeat("a", 64)+strings.Repeat("b", 5000) {
		t.Errorf("flattened to %d bytes, wrong", len(got))
	}
}

// A string of one character from 128 to 255 is the runtime's own, as an
// ASCII one is (latin1CharString): String.fromCharCode, indexing and charAt
// make none, and each answer is the character.
func TestLatin1CharactersShared(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if a, b := r.latin1CharString(0xe9), r.latin1CharString(0xe9); a != b || a.Len() != 1 || a.CharCodeAt(0) != 0xe9 || a.Go() != "é" {
		t.Fatalf("latin1CharString(0xe9) = %q, %v", a.Go(), a == b)
	}
	v, err := r.Run(compileForTest(t, `
		const s = 'aéÿĀ'
		let out = []
		for (let c = 120; c < 260; c += 7) out.push(String.fromCharCode(c).charCodeAt(0) === c && String.fromCharCode(c).length === 1)
		out.push(s[1] === 'é', s.charAt(2) === 'ÿ', s[3] === 'Ā', String.fromCharCode(233, 233) === 'éé')
		out.every(x => x)`))
	if err != nil || !v.Truthy() {
		t.Fatalf("= %v, %v", v, err)
	}
}

// A String is 48 bytes on a 64-bit platform, Go's size class below 64, a
// rope's right side and a flat string's code units sharing one word (aux):
// a rope has no units, and a flat string no right side. A rope of non-ASCII
// pieces answers its units only once flat, its right side gone.
func TestStringSharesItsLastWord(t *testing.T) {
	t.Parallel()
	if is64Bit == 1 && unsafe.Sizeof(String{}) != 48 {
		t.Errorf("a String is %d bytes, want 48", unsafe.Sizeof(String{}))
	}
	a := NewString(strings.Repeat("é", 40))
	r := a.Concat(NewString(strings.Repeat("ü", 40)))
	if r.left == nil || r.units16() != nil || r.rightSide() == nil {
		t.Fatal("a long join is not a rope with a right side and no units")
	}
	u := r.codeUnits()
	if r.left != nil || r.units16() == nil || len(u) != 80 || u[0] != 'é' || u[79] != 'ü' {
		t.Fatalf("flattened units: rope %v, %d units", r.left != nil, len(u))
	}
	if r.Go() != strings.Repeat("é", 40)+strings.Repeat("ü", 40) {
		t.Error("the flattened string is wrong")
	}
}

func TestPadPrefixUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	thisStr := func(_ *Runtime, v Value) (*String, error) { return v.String(), nil }
	for _, f := range [][]uint16{
		{'a', 0, 0xe9, 0xffff, 0xd83d, 0xde00, 'z'},
		{0xdc00, 0xd800, 0xd801, 0xdc01, 'x'},
		{0xd83d, 0xde00, 0xd83e, 0xde01},
		{0xdc00, 0xd800},
		{0xdc00, 0xd83d, 0xde00, 'a', 0xd800},
		slices.Repeat([]uint16{0xdc00, 'x', 0xd800}, 24),
	} {
		repeated := slices.Repeat(f, 5)
		for _, s := range [][]uint16{
			nil, {'a'}, {0xdc00, 'x'}, {'x', 0xd800},
			{0xdc00, 'x', 0xd800}, slices.Repeat([]uint16{'x'}, 64),
		} {
			for n := 1; n <= len(repeated); n++ {
				for _, start := range []bool{false, true} {
					a, b := s, repeated[:n]
					if start {
						a, b = b, a
					}
					want := fromUnits(slices.Concat(a, b))
					v, err := r.padString(thisStr, Str(fromUnits(s)), []Value{Int(n + len(s)), Str(fromUnits(f))}, start)
					if err != nil {
						t.Fatal(err)
					}
					got := v.String()
					if got.Go() != want.Go() || got.length != want.length || got.ascii != want.ascii ||
						got.startsLow != want.startsLow || got.endsHigh != want.endsHigh {
						t.Fatalf("joining %x and %x: got %+v, want %+v", a, b, got, want)
					}
				}
			}
		}
	}
}

func TestTrimStringEncoding(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	for _, spaces := range []string{" \t\n\v\f\r", " \t\n\v\f\r\u00a0\u1680\u2003\u2028\u2029\u202f\u205f\u3000\ufeff "} {
		for _, body := range []string{"", "X", "ASCII", "\x00\x1f", "é", "😀", "\u0085\u180e\u200b", "\xed\xb0\x80x\xed\xa0\x80"} {
			for _, left := range []bool{false, true} {
				for _, right := range []bool{false, true} {
					s := NewString(spaces + body + spaces)
					text := body
					if !left {
						text = spaces + text
					}
					if !right {
						text += spaces
					}
					if body == "" && (left || right) {
						text = ""
					}
					want := NewString(text)
					got := r.trimString(s, left, right)
					if got.Go() != want.Go() || got.length != want.length || got.ascii != want.ascii ||
						got.startsLow != want.startsLow || got.endsHigh != want.endsHigh {
						t.Fatalf("trim %q, left=%v right=%v: got %+v, want %+v", body, left, right, got, want)
					}
				}
			}
		}
	}
}

// Positions returned by byte searches are UTF-16 indices. Include
// boundaries inside a pair, which must go to the code-unit matcher.
func TestStringSearchWide(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(7))
	alphabet := []uint16{'a', 'b', 0, 0x80, 0x7ff, 0x800, 0xd800, 0xdc00, 0xdbff, 0xdfff, 0xffff, '東', '京', '語'}
	gen := func(n int) []uint16 {
		u := make([]uint16, n)
		for i := range u {
			u[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return u
	}
	for round := 0; round < 10000; round++ {
		a, b := gen(rng.Intn(100)+1), gen(rng.Intn(12))
		if round%2 == 0 {
			lo := rng.Intn(len(a))
			b = a[lo:min(len(a), lo+len(b))]
		}
		s, needle := fromUnits(a), fromUnits(b)
		if n := textUnits(s.Go()); n != len(a) {
			t.Fatalf("count %x: %d, want %d", a, n, len(a))
		}
		for _, i := range []int{0, len(a) - 1} {
			if got := s.edgeUnit(i == 0); got != a[i] {
				t.Fatalf("edge %x at %d: %x", a, i, got)
			}
		}
		if len(a) < len(b) {
			if s.IndexOf(needle, 0) != -1 || s.LastIndexOf(needle, len(a)) != -1 {
				t.Fatal("longer needle matched")
			}
			continue
		}
		for _, start := range []int{0, rng.Intn(len(a) - len(b) + 1)} {
			end := len(a) - len(b) - start
			if got, want := s.IndexOf(needle, start), indexUnits(a, b, start); got != want {
				t.Fatalf("index %x in %x from %d: %d, want %d", b, a, start, got, want)
			}
			if got, want := s.LastIndexOf(needle, end), lastIndexUnits(a, b, end); got != want {
				t.Fatalf("last index %x in %x at %d: %d, want %d", b, a, end, got, want)
			}
		}
	}
}

func TestStringSearchWithoutUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	s := NewString("😀" + strings.Repeat("中", 8192)).Concat(NewString("!尾😀"))
	if s.IndexOf(NewString("!"), 0) != 8194 || s.IndexOf(NewString("missing"), 0) != -1 || s.LastIndexOf(NewString("尾"), s.Len()) != 8195 {
		t.Fatal("wide search")
	}
	if r.unitString(s, 0).CharCodeAt(0) != 0xd83d || r.unitString(s, s.Len()-1).CharCodeAt(0) != 0xde00 {
		t.Fatal("surrogate edge")
	}
	if s.units16() != nil {
		t.Fatal("a search or end read built the full code unit cache")
	}
	if s.IndexOf(newStringFromUnits(0xde00), 0) != 1 || s.LastIndexOf(newStringFromUnits(0xd83d), s.Len()) != s.Len()-2 {
		t.Fatal("search inside a pair")
	}
}

// The first charCodeAt of a rope past ASCII leaves it flat, in either
// half of it and at either end, whoever runs it: the handlers and compiled
// code read the units after it in place, in a flat string alone.
func TestCharCodeAtLeavesRopeFlat(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, jitBuilt} {
		r := newTestRuntime(t, Config{JIT: jit})
		defer r.Close()
		if _, err := r.Run(compileForTest(t, `
			function at(s, i) { return s.charCodeAt(i) }
			for (let i = 0; i < 20000; i++) at("h\u00e9llo", i % 5);
			var rope`)); err != nil {
			t.Fatal(err)
		}
		for _, u := range []struct{ i, want int }{{0, 0xe9}, {7, 0xe9}, {100, 0x4e2d}, {219, 'b'}} {
			v, err := r.Run(compileForTest(t, `rope = "\u00e9".repeat(100) + "\u4e2db".repeat(60)`))
			if err != nil {
				t.Fatal(err)
			}
			s := v.String()
			if s.left == nil {
				t.Fatal("the subject is no rope")
			}
			v, err = r.Run(compileForTest(t, fmt.Sprintf("at(rope, %d)", u.i)))
			if err != nil || v.Number() != float64(u.want) {
				t.Fatalf("jit %v, unit %d: %v, %v, want %d", jit, u.i, v, err, u.want)
			}
			if s.left != nil {
				t.Errorf("jit %v: still a rope after a read of unit %d", jit, u.i)
			}
		}
	}
}

// A one-unit search cannot straddle the join. A longer needle can.
// Include a nested child and an index inside a supplementary character.
func TestStringRopeSearch(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	a := NewString(strings.Repeat("界", 200)).Concat(NewString("😀甲"))
	b := NewString("乙😀").Concat(NewString(strings.Repeat("界", 200)))
	s := a.Concat(b)
	for _, tt := range []struct {
		needle      *String
		first, last int
	}{
		{NewString("界"), 0, 405},
		{NewString("甲"), 202, 202},
		{NewString("乙"), 203, 203},
		{newStringFromUnits(0xd83d), 200, 204},
		{newStringFromUnits(0xde00), 201, 205},
		{NewString("!"), -1, -1},
	} {
		if i, k := s.IndexOf(tt.needle, 0), s.LastIndexOf(tt.needle, s.Len()); i != tt.first || k != tt.last {
			t.Fatalf("%q at %d and %d, want %d and %d", tt.needle.Go(), i, k, tt.first, tt.last)
		}
	}
	if r.unitString(s, 0).Go() != "界" || r.unitString(s, s.Len()-1).Go() != "界" {
		t.Fatal("wrong character at an end")
	}
	if s.left == nil {
		t.Fatal("a search for one unit or a read of an end flattened the rope")
	}
	if s.IndexOf(NewString("甲乙"), 0) != 202 || s.LastIndexOf(NewString("甲乙"), s.Len()) != 202 {
		t.Fatal("missed a match spanning the join")
	}
}

func TestStringThreeByteUnits(t *testing.T) {
	t.Parallel()
	u := slices.Repeat([]uint16{0x800, 0xdfff, '界', 0xd800, 0xffff}, 100)
	s := fromUnits(u)
	for i, want := range u {
		if s.CharCodeAt(i) != int(want) || s.CodePointAt(i) != rune(want) {
			t.Fatalf("unit %d: want %04x", i, want)
		}
		cut := s.Substring(i, i+1)
		ref := fromUnits(u[i : i+1])
		if !cut.Equals(ref) || cut.endsHigh != ref.endsHigh || cut.startsLow != ref.startsLow {
			t.Fatalf("unit %d: bad cut %q", i, cut.Go())
		}
		if !shareableStart(i, i+1) && strWithin(cut.s, s.s) {
			t.Fatalf("unit %d retained the source", i)
		}
	}
	if s.units16() != nil {
		t.Fatal("fixed-width reads made a UTF-16 copy")
	}
	for _, x := range []string{"界A", "語é", "界😀語"} {
		s := NewString(x)
		for i, want := range utf16.Encode([]rune(x)) {
			if s.CharCodeAt(i) != int(want) {
				t.Fatalf("%q unit %d: want %04x", x, i, want)
			}
		}
	}
}

func TestStringNearPoint(t *testing.T) {
	t.Parallel()
	units := []uint16{'a', 0xd800, 'é', 0xd83d, 0xde00, '界', 0xdc00, 'z'}
	units = append(units, units...)
	units = append(units, units...)
	for i, u := range units {
		s := fromUnits(units)
		want := rune(u)
		if i+1 < len(units) {
			if c := utf16.DecodeRune(want, rune(units[i+1])); c != 0xfffd {
				want = c
			}
		}
		if got := s.CodePointAt(i); got != want {
			t.Fatalf("point %d: got %x, want %x", i, got, want)
		}
		if got := s.CharCodeAt(i); got != int(u) {
			t.Fatalf("unit %d: got %x, want %x", i, got, u)
		}
		if near := i < 8 || len(units)-i <= 8; near != (s.units16() == nil) {
			t.Fatalf("unit %d: near %v, cached %v", i, near, s.units16() != nil)
		}
		if s.CodePointAt(i) != want || s.units16() == nil {
			t.Fatalf("unit %d: repeated read did not use the code units", i)
		}
	}
}
