package vm

import (
	"fmt"
	"math"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestRecurringDecimalStrings verifies the per-runtime number string cache:
// recurring numbers return the cached String after their second visit and are
// not displaced by streams of one-off numbers.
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
		if got := r.strGo(r.numberString(cases[c].f)); got != cases[c].want {
			t.Fatalf("round %d: %v formatted %q, want %q", round, cases[c].f, got, cases[c].want)
		}
	}
	for round := range 3 {
		for c := range cases {
			check(round, c)
		}
		for _, c := range []int{0, 1, 3, 0, 0, 3, 3, 1, 0, 2, 2} {
			check(round, c)
		}
	}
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

// TestStringLengthIsInCodeUnits verifies that strLen counts UTF-16 code units
// including surrogate pairs for astral characters.
func TestStringLengthIsInCodeUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	tests := []struct {
		s    string
		want int
	}{
		{"", 0},
		{"abc", 3},
		{"café", 4},
		{"变量", 2},
		{"\U0001F600", 2},
		{"a\U0001F600b", 4},
	}
	for _, tt := range tests {
		if got := r.strLen(r.newString(tt.s)); got != tt.want {
			t.Errorf("newString(%q) len = %d, want %d", tt.s, got, tt.want)
		}
	}
}

// TestStringASCIIDetection verifies StrFlagASCII is set on ASCII strings and
// clear on non-ASCII strings.
func TestStringASCIIDetection(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if !r.strASCII(r.newString("plain ascii")) {
		t.Error("an ASCII string should take the fast path")
	}
	if r.strASCII(r.newString("café")) {
		t.Error("a non-ASCII string must not claim the ASCII fast path")
	}
}

// TestCharCodeAt verifies UTF-16 code unit and code point indexing across
// ASCII and surrogate pairs.
func TestCharCodeAt(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	s := r.newString("abc")
	for i, want := range []int{'a', 'b', 'c'} {
		if got := r.strCharCodeAt(s, i); got != want {
			t.Errorf("strCharCodeAt(%d) = %d, want %d", i, got, want)
		}
	}
	if r.strCharCodeAt(s, 3) != -1 || r.strCharCodeAt(s, -1) != -1 {
		t.Error("an out-of-range index should give -1")
	}

	emoji := r.newString("\U0001F600")
	if got := r.strCharCodeAt(emoji, 0); got != 0xD83D {
		t.Errorf("high surrogate = %#x, want 0xD83D", got)
	}
	if got := r.strCharCodeAt(emoji, 1); got != 0xDE00 {
		t.Errorf("low surrogate = %#x, want 0xDE00", got)
	}
	if got := r.strCodePointAt(emoji, 0); got != 0x1F600 {
		t.Errorf("strCodePointAt(0) = %#x, want 0x1F600", got)
	}
}

// TestSubstring verifies strSubstring clamping, empty ranges, and slices.
func TestSubstring(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	s := r.newString("hello world")
	tests := []struct {
		start, end int
		want       string
	}{
		{0, 5, "hello"},
		{6, 11, "world"},
		{0, 11, "hello world"},
		{3, 3, ""},
		{5, 2, ""},
		{0, 100, "hello world"},
	}
	for _, tt := range tests {
		if got := r.strGo(r.strSubstring(s, tt.start, tt.end)); got != tt.want {
			t.Errorf("strSubstring(%d, %d) = %q, want %q", tt.start, tt.end, got, tt.want)
		}
	}
}

// TestSubstringSplittingASurrogatePair verifies that slicing between halves of
// a surrogate pair produces a lone surrogate rather than U+FFFD.
func TestSubstringSplittingASurrogatePair(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	s := r.newString("a\U0001F600b")
	half := r.strSubstring(s, 1, 2)
	if r.strLen(half) != 1 {
		t.Fatalf("length = %d, want 1", r.strLen(half))
	}
	if got := r.strCharCodeAt(half, 0); got != 0xD83D {
		t.Errorf("lone surrogate = %#x, want 0xD83D", got)
	}
}

// TestConcat verifies short concatenation and empty-string identity.
func TestConcat(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	a, b := r.newString("foo"), r.newString("bar")
	if got := r.strGo(r.strConcat(a, b)); got != "foobar" {
		t.Errorf("strConcat = %q, want %q", got, "foobar")
	}
	if r.strConcat(a, r.emptyStr()) != a {
		t.Error("appending an empty string should return the original")
	}
	if r.strConcat(r.emptyStr(), a) != a {
		t.Error("prepending an empty string should return the original")
	}
}

// TestConcatBuildsARope verifies that long concatenations allocate a
// KindConsString rope and flatten idempotently to the exact text.
func TestConcatBuildsARope(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	long := r.newString(strings.Repeat("x", 100))
	rope := r.strConcat(long, r.newString(strings.Repeat("y", 100)))
	if r.heap.StringKind(heap.Ref(rope)) != heap.KindConsString {
		t.Error("a long concatenation should produce a ConsString rope")
	}
	if r.strLen(rope) != 200 {
		t.Errorf("rope length = %d, want 200", r.strLen(rope))
	}
	want := strings.Repeat("x", 100) + strings.Repeat("y", 100)
	if got := r.strGo(rope); got != want {
		t.Errorf("flattened rope is wrong (len %d, want %d)", len(got), len(want))
	}
	if got := r.strGo(rope); got != want {
		t.Error("flattening twice changed the value")
	}
}

// TestDeepRopeFlattensWithoutStackOverflow verifies that flattening a 200,000-
// node left-leaning ConsString chain succeeds iteratively without recursion.
func TestDeepRopeFlattensWithoutStackOverflow(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	s := r.newString(strings.Repeat("a", 64))
	b := r.newString("b")
	r.heap.PinValue(Str(b).HeapValue())
	const n = 200000
	for range n {
		s = r.strConcat(s, b)
	}
	if r.strLen(s) != 64+n {
		t.Fatalf("length = %d, want %d", r.strLen(s), 64+n)
	}
	got := r.strGo(s)
	if len(got) != 64+n {
		t.Fatalf("flattened length = %d, want %d", len(got), 64+n)
	}
	if !strings.HasPrefix(got, strings.Repeat("a", 64)) || got[64] != 'b' {
		t.Error("flattened rope has the wrong contents")
	}
}

// TestEquals verifies strEquals across equal, distinct, and rope vs flat pairs.
func TestEquals(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if !r.strEquals(r.newString("abc"), r.newString("abc")) {
		t.Error("equal strings should compare equal")
	}
	if r.strEquals(r.newString("abc"), r.newString("abd")) {
		t.Error("different strings should not compare equal")
	}
	if r.strEquals(r.newString("ab"), r.newString("abc")) {
		t.Error("strings of different lengths should not compare equal")
	}
	rope := r.strConcat(r.newString(strings.Repeat("x", 100)), r.newString(strings.Repeat("y", 100)))
	flat := r.newString(strings.Repeat("x", 100) + strings.Repeat("y", 100))
	if !r.strEquals(rope, flat) {
		t.Error("a rope should equal the flat string with the same contents")
	}
}

// TestCompare verifies UTF-16 code-unit lexicographic comparison.
func TestCompare(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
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
		{"a", "é", -1},
	}
	for _, tt := range tests {
		got := r.strCompare(r.newString(tt.a), r.newString(tt.b))
		if (got < 0) != (tt.want < 0) || (got > 0) != (tt.want > 0) {
			t.Errorf("strCompare(%q, %q) = %d, want sign of %d", tt.a, tt.b, got, tt.want)
		}
	}
}

// TestIndexOf verifies strIndexOf across ASCII and non-ASCII strings.
func TestIndexOf(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	s := r.newString("hello world hello")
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
		if got := r.strIndexOf(s, r.newString(tt.needle), tt.from); got != tt.want {
			t.Errorf("strIndexOf(%q, %d) = %d, want %d", tt.needle, tt.from, got, tt.want)
		}
	}
	u := r.newString("变量 test 变量")
	if got := r.strIndexOf(u, r.newString("test"), 0); got != 3 {
		t.Errorf("strIndexOf on a non-ASCII string = %d, want 3", got)
	}
}

// TestArrayIndexRecognition verifies canonical array index parsing bounds.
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
		{"4294967294", 4294967294, true},
		{"4294967295", 0, false},
		{"01", 0, false},
		{"1.0", 0, false},
		{"-1", 0, false},
		{"", 0, false},
		{"abc", 0, false},
		{"12345678901", 0, false},
	}
	for _, tt := range tests {
		idx, ok := arrayIndexOf(tt.name)
		if ok != tt.ok || (ok && idx != tt.idx) {
			t.Errorf("arrayIndexOf(%q) = (%d, %v), want (%d, %v)",
				tt.name, idx, ok, tt.idx, tt.ok)
		}
	}
}

// BenchmarkConcatLoop measures 1,000 engine-heap rope concatenations.
func BenchmarkConcatLoop(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	chunk := r.newString("abcdefgh")
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinValue(Str(chunk).HeapValue())
	b.ReportAllocs()
	for b.Loop() {
		s := r.emptyStr()
		for range 1000 {
			s = r.strConcat(s, chunk)
		}
		if r.strLen(s) != 8000 {
			b.Fatalf("length = %d", r.strLen(s))
		}
	}
}

// BenchmarkNewStringASCII measures engine-heap flat ASCII string allocation.
func BenchmarkNewStringASCII(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	b.ReportAllocs()
	for b.Loop() {
		r.newString("a moderately long ascii string for scanning")
	}
}

// TestLoneSurrogateStringOperations checks that an unpaired surrogate behaves
// like any other code unit through every string operation.
func TestLoneSurrogateStringOperations(t *testing.T) {
	t.Parallel()
	const hi, lo = 0xD83D, 0xDE00
	newUnits := func(r *Runtime, units ...uint16) String { return r.fromUnits(units) }

	t.Run("length counts one unit", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		if got := r.strLen(newUnits(r, hi)); got != 1 {
			t.Errorf("Len() = %d, want 1", got)
		}
		if got := r.strLen(newUnits(r, 'a', hi, 'b')); got != 3 {
			t.Errorf("Len() = %d, want 3", got)
		}
		if got := r.strLen(newUnits(r, hi, lo)); got != 2 {
			t.Errorf("Len() of a pair = %d, want 2", got)
		}
	})

	t.Run("charCodeAt reads it back", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		s := newUnits(r, 'a', hi, 'b')
		for i, want := range []int{'a', hi, 'b'} {
			if got := r.strCharCodeAt(s, i); got != want {
				t.Errorf("CharCodeAt(%d) = %#x, want %#x", i, got, want)
			}
		}
	})

	t.Run("codePointAt does not combine an unpaired half", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		s := newUnits(r, hi, 'a')
		if got := r.strCodePointAt(s, 0); got != hi {
			t.Errorf("CodePointAt(0) = %#x, want %#x", got, hi)
		}
		if got := r.strCodePointAt(newUnits(r, hi, lo), 0); got != 0x1F600 {
			t.Errorf("CodePointAt(0) of a pair = %#x, want 0x1F600", got)
		}
	})

	t.Run("substring preserves it", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		s := newUnits(r, 'a', hi, lo, 'b')
		left, right := r.strSubstring(s, 0, 2), r.strSubstring(s, 2, 4)
		if r.strLen(left) != 2 || r.strCharCodeAt(left, 1) != hi {
			t.Errorf("left half lost the high surrogate: %#x", r.strCharCodeAt(left, 1))
		}
		if r.strLen(right) != 2 || r.strCharCodeAt(right, 0) != lo {
			t.Errorf("right half lost the low surrogate: %#x", r.strCharCodeAt(right, 0))
		}
	})

	t.Run("concat rejoins into a valid pair", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		joined := r.strConcat(newUnits(r, hi), newUnits(r, lo))
		if r.strLen(joined) != 2 {
			t.Fatalf("Len() = %d, want 2", r.strLen(joined))
		}
		if r.strCodePointAt(joined, 0) != 0x1F600 {
			t.Errorf("rejoined halves = %#x, want 0x1F600", r.strCodePointAt(joined, 0))
		}
	})

	t.Run("equality distinguishes surrogates", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		if !r.strEquals(newUnits(r, hi), newUnits(r, hi)) {
			t.Error("identical lone surrogates should compare equal")
		}
		if r.strEquals(newUnits(r, hi), newUnits(r, lo)) {
			t.Error("different surrogates should not compare equal")
		}
		if r.strEquals(newUnits(r, hi), r.newString("\uFFFD")) {
			t.Error("a lone surrogate should not equal U+FFFD")
		}
	})

	t.Run("ordering is by code unit", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		if r.strCompare(newUnits(r, 'a'), newUnits(r, hi)) >= 0 {
			t.Error("'a' should sort before a high surrogate")
		}
		if r.strCompare(newUnits(r, hi), newUnits(r, lo)) >= 0 {
			t.Error("a high surrogate should sort before a low one")
		}
	})

	t.Run("indexOf finds one", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		s := newUnits(r, 'a', 'b', hi, 'c')
		if got := r.strIndexOf(s, newUnits(r, hi), 0); got != 2 {
			t.Errorf("IndexOf(lone surrogate) = %d, want 2", got)
		}
		if got := r.strIndexOf(s, newUnits(r, lo), 0); got != -1 {
			t.Errorf("IndexOf(absent surrogate) = %d, want -1", got)
		}
	})

	t.Run("not treated as ASCII", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		if r.strASCII(newUnits(r, hi)) {
			t.Error("a lone surrogate must not take the ASCII fast path")
		}
	})
}

// TestLoneSurrogateRoundTripsThroughGoString verifies that WTF-8 encoding
// preserves lone surrogates losslessly through strGo and newString.
func TestLoneSurrogateRoundTripsThroughGoString(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	const hi = 0xD83D
	original := r.fromUnits([]uint16{'a', hi, 'b'})

	rebuilt := r.newString(r.strGo(original))
	if r.strLen(rebuilt) != r.strLen(original) {
		t.Fatalf("length changed: %d -> %d", r.strLen(original), r.strLen(rebuilt))
	}
	for i := 0; i < r.strLen(original); i++ {
		if r.strCharCodeAt(rebuilt, i) != r.strCharCodeAt(original, i) {
			t.Errorf("unit %d changed: %#x -> %#x",
				i, r.strCharCodeAt(original, i), r.strCharCodeAt(rebuilt, i))
		}
	}
}

// TestLoneSurrogateSurvivesRopeFlattening checks that ConsString ropes preserve
// lone surrogates and coalesce adjacent high/low surrogate pairs into a single
// WTF-8 4-byte sequence.
func TestLoneSurrogateSurvivesRopeFlattening(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	const hi, lo = 0xD83D, 0xDE00
	pad := r.newString(strings.Repeat("x", 100))

	left := r.strConcat(pad, r.fromUnits([]uint16{hi}))
	rope := r.strConcat(left, r.strConcat(r.fromUnits([]uint16{hi}), pad))
	if r.heap.StringKind(heap.Ref(rope)) != heap.KindConsString {
		t.Fatal("expected a ConsString rope")
	}
	if got, want := r.strLen(rope), 100+1+1+100; got != want {
		t.Fatalf("Len() = %d, want %d", got, want)
	}
	if got := r.strCharCodeAt(rope, 100); got != hi {
		t.Errorf("unit 100 = %#x, want %#x", got, hi)
	}
	if got := r.strCharCodeAt(rope, 101); got != hi {
		t.Errorf("unit 101 = %#x, want %#x", got, hi)
	}

	joined := r.strConcat(left, r.strConcat(r.fromUnits([]uint16{lo}), pad))
	if got, want := r.strLen(joined), 100+1+1+100; got != want {
		t.Fatalf("Len() = %d, want %d", got, want)
	}
	if got := r.strCharCodeAt(joined, 100); got != hi {
		t.Errorf("unit 100 = %#x, want %#x", got, hi)
	}
	if got := r.strCharCodeAt(joined, 101); got != lo {
		t.Errorf("unit 101 = %#x, want %#x", got, lo)
	}
	if got := r.strCodePointAt(joined, 100); got != 0x1F600 {
		t.Errorf("CodePointAt(100) = %#x, want 0x1F600", got)
	}
	if got, want := r.strGo(joined), r.strGo(pad)+"\U0001F600"+r.strGo(pad); got != want {
		t.Errorf("joined = %q, want %q", got, want)
	}
}

// TestSearchUnitsMatchesNaive checks the linear searches against naive
// quadratic scans on random strings over a small alphabet.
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
	for range 20000 {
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

// TestTrimSurrogateEnds verifies that stripping a trailing high surrogate or
// leading low surrogate produces exact text, length, and flags.
func TestTrimSurrogateEnds(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, u := range [][]uint16{
		{}, {'x'}, {'é'}, {0xd800}, {0xdc00}, {0xd83d, 0xde00},
		{0xdc00, 'a', 0xd800}, utf16.Encode([]rune(strings.Repeat("界😀", 512))),
	} {
		want := r.fromUnits(u)
		hi := r.fromUnits(append(slices.Clone(u), 0xd800))
		lo := r.fromUnits(append([]uint16{0xdc00}, u...))
		for _, got := range []String{r.strWithoutLast(hi), r.strWithoutFirst(lo)} {
			if r.strGo(got) != r.strGo(want) || r.strLen(got) != r.strLen(want) ||
				r.strASCII(got) != r.strASCII(want) || r.strStartsLow(got) != r.strStartsLow(want) ||
				r.strEndsHigh(got) != r.strEndsHigh(want) {
				t.Fatalf("trimming around %x gave %q, want %q", u, r.strGo(got), r.strGo(want))
			}
		}
	}
}

// TestConcatAcrossSurrogatesAgreesWithUnits verifies that joining strings of
// arbitrary rope shapes whose ends form surrogate pairs yields the canonical
// WTF-8 spelling and exact UTF-16 code units.
func TestConcatAcrossSurrogatesAgreesWithUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	rng := rand.New(rand.NewSource(3))
	pieces := [][]uint16{
		{0xD83D}, {0xDE00}, {'a'}, {0xD83D, 'x', 0xDE00}, {0xDE00, 'b', 0xD83D},
		{0xD800, 0xD800}, {0xDC00, 0xDC00}, []uint16(utf16.Encode([]rune(strings.Repeat("long enough to be a rope ", 3)))),
	}
	for trial := 0; trial < 2000; trial++ {
		sc := r.heap.OpenHandleScope()
		var want []uint16
		s := r.emptyStr()
		for n := rng.Intn(12); n >= 0; n-- {
			p := pieces[rng.Intn(len(pieces))]
			want = append(want, p...)
			if rng.Intn(2) == 0 {
				s = r.strConcat(s, r.fromUnits(p))
			} else {
				var rest []uint16
				for m := rng.Intn(3); m >= 0; m-- {
					rest = append(rest, pieces[rng.Intn(len(pieces))]...)
				}
				want = append(want, rest...)
				s = r.strConcat(s, r.strConcat(r.fromUnits(p), r.fromUnits(rest)))
			}
		}
		r.heap.PinValue(Str(s).HeapValue())
		if got := r.strCodeUnits(s); !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Fatalf("trial %d: units %x, want %x", trial, got, want)
		}
		if r.strLen(s) != len(want) {
			t.Fatalf("trial %d: length %d, want %d", trial, r.strLen(s), len(want))
		}
		if flat := r.fromUnits(want); r.strGo(s) != r.strGo(flat) {
			t.Fatalf("trial %d: spelled %q, want %q", trial, r.strGo(s), r.strGo(flat))
		}
		r.heap.CloseHandleScope(sc)
	}
}

// TestPrefixCutsWhereACharacterBegins verifies strPrefix stops cleanly on
// character boundaries.
func TestPrefixCutsWhereACharacterBegins(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	s := r.strConcat(r.newString(strings.Repeat("é", 40)), r.newString(strings.Repeat("x", 40)))
	for maxLen, want := range map[int]string{
		5: "éé", 6: "ééé", 200: strings.Repeat("é", 40) + strings.Repeat("x", 40),
	} {
		if got := r.strPrefix(s, maxLen); got != want {
			t.Errorf("strPrefix(%d) = %q, want %q", maxLen, got, want)
		}
	}
}

// TestRopesOfEveryShapeFlatten verifies that left-leaning, right-leaning, and
// balanced ConsString ropes flatten to the exact expected UTF-16 code units.
func TestRopesOfEveryShapeFlatten(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	rng := rand.New(rand.NewSource(7))
	units := func(s string) []uint16 { return utf16.Encode([]rune(s)) }
	pieces := [][]uint16{units("a"), units("bc"), units(strings.Repeat("d", 70)), units("é"), units("𝄞"),
		{0xd83d}, {0xde00}, units("xyz"), units(strings.Repeat("é", 40))}
	for round := range 300 {
		sc := r.heap.OpenHandleScope()
		var build func(depth int) (String, []uint16)
		build = func(depth int) (String, []uint16) {
			if depth == 0 || rng.Intn(4) == 0 {
				p := pieces[rng.Intn(len(pieces))]
				return r.fromUnits(p), slices.Clone(p)
			}
			switch rng.Intn(3) {
			case 0:
				s, u := build(depth - 1)
				for range 1 + rng.Intn(30) {
					tStr, tu := build(0)
					s, u = r.strConcat(s, tStr), append(u, tu...)
				}
				return s, u
			case 1:
				s, u := build(depth - 1)
				for range 1 + rng.Intn(30) {
					tStr, tu := build(0)
					s, u = r.strConcat(tStr, s), append(slices.Clone(tu), u...)
				}
				return s, u
			}
			a, au := build(depth - 1)
			b, bu := build(depth - 1)
			return r.strConcat(a, b), append(au, bu...)
		}
		s, want := build(4)
		r.heap.PinValue(Str(s).HeapValue())
		if r.strLen(s) != len(want) {
			t.Fatalf("round %d: length %d, want %d", round, r.strLen(s), len(want))
		}
		if got := r.strCodeUnits(s); !slices.Equal(got, want) {
			t.Fatalf("round %d: flattened to %q, want %q", round, string(utf16.Decode(got)), string(utf16.Decode(want)))
		}
		r.heap.CloseHandleScope(sc)
	}
}

// TestAppendedRopeFlattensZeroGoAllocs verifies that flattening a deep left-
// leaning ConsString rope allocates in Runtime.heap without Go heap churn.
func TestAppendedRopeFlattensZeroGoAllocs(t *testing.T) {
	// Serial: measures process-wide Go allocations with testing.AllocsPerRun.
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}}})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	head := r.newString(strings.Repeat("a", 64))
	b := r.newString("b")
	r.heap.PinValue(Str(head).HeapValue())
	r.heap.PinValue(Str(b).HeapValue())

	ropes := make([]String, 0, 101)
	for range 101 {
		s := head
		for range 5000 {
			s = r.strConcat(s, b)
		}
		r.heap.PinValue(Str(s).HeapValue())
		ropes = append(ropes, s)
	}
	i, at := 0, r.heap.TotalAllocatedBytes()
	made := testing.AllocsPerRun(100, func() {
		if _, err := r.heap.FlattenString(heap.Ref(ropes[i])); err != nil {
			t.Fatal(err)
		}
		i++
	})
	// Of the engine's, the flat string alone: no stack of the pieces.
	if n, want := (r.heap.TotalAllocatedBytes()-at)/uint64(i), uint64(heap.StringHdrSize+64+5000); n < want || n > want+16 {
		t.Errorf("flattening a rope of 5,000 appends took %d bytes of the engine's heap, want %d", n, want)
	}
	if got := r.strGo(ropes[0]); got != strings.Repeat("a", 64)+strings.Repeat("b", 5000) {
		t.Errorf("flattened to %d bytes, wrong", len(got))
	}
	if skipUnlessAllocsOrdinary(t); made != 0 {
		t.Errorf("flattening a rope of 5,000 appends made %v Go allocations, want 0", made)
	}
}

// TestRopeHasNoUnits: a rope of non-ASCII pieces has no code units of its
// own; asked for them it becomes flat, once, and they are its text's.
func TestRopeHasNoUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	left, right := strings.Repeat("é", 40), strings.Repeat("ü", 40)
	s := r.strConcat(r.newString(left), r.newString(right))
	keepValue(t, r, Str(s))
	if r.heap.StringKind(heap.Ref(s)) != heap.KindConsString || r.heap.CachedUnits16View(heap.Ref(s)) != nil {
		t.Fatal("a long join is not a rope with no units")
	}
	u := r.strCodeUnits(s)
	if r.heap.StringKind(heap.Ref(s)) == heap.KindConsString || r.heap.CachedUnits16View(heap.Ref(s)) == nil {
		t.Fatal("a rope asked for its units is a rope still, or keeps none")
	}
	if !slices.Equal(u, utf16.Encode([]rune(left+right))) || r.strGo(s) != left+right {
		t.Errorf("flattened: %d units of %q", len(u), r.strGo(s))
	}
	at := r.heap.TotalAllocatedBytes()
	if r.strCodeUnits(s); r.heap.TotalAllocatedBytes() != at {
		t.Error("the units were made twice")
	}
}

// TestLatin1CharactersShared verifies that single Latin-1 character strings
// [128..255] are shared per runtime and preserve exact JS string semantics.
func TestLatin1CharactersShared(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if a, b := r.latin1CharString(0xe9), r.latin1CharString(0xe9); a != b || r.strLen(a) != 1 || r.strCharCodeAt(a, 0) != 0xe9 || r.strGo(a) != "é" {
		t.Fatalf("latin1CharString(0xe9) = %q, %v", r.strGo(a), a == b)
	}
	v, err := r.Run(compileForTest(t, `
		const s = 'aéÿĀ'
		let out = []
		for (let c = 120; c < 260; c += 7) out.push(String.fromCharCode(c).charCodeAt(0) === c && String.fromCharCode(c).length === 1)
		out.push(s[1] === 'é', s.charAt(2) === 'ÿ', s[3] === 'Ā', String.fromCharCode(233, 233) === 'éé')
		out.every(x => x)`))
	if err != nil || !r.Truthy(v) {
		t.Fatalf("= %v, %v", v, err)
	}
}

// TestConsStringFlattensAndCachesUnits verifies that a non-ASCII ConsString
// rope starts with no cached UTF-16 units and flattens to a flat string when
// code units are requested.
func TestConsStringFlattensAndCachesUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	a := r.newString(strings.Repeat("é", 40))
	rope := r.strConcat(a, r.newString(strings.Repeat("ü", 40)))
	if r.heap.StringKind(heap.Ref(rope)) != heap.KindConsString || r.heap.CachedUnits16View(heap.Ref(rope)) != nil {
		t.Fatal("a long join is not a ConsString rope without cached units")
	}
	u := r.strCodeUnits(rope)
	if len(u) != 80 || u[0] != 'é' || u[79] != 'ü' {
		t.Fatalf("flattened units: %d units", len(u))
	}
	if r.strGo(rope) != strings.Repeat("é", 40)+strings.Repeat("ü", 40) {
		t.Error("the flattened string is wrong")
	}
}

// TestPadPrefixUnits verifies padString across surrogate boundaries, unpaired
// surrogates, and varying padding lengths.
func TestPadPrefixUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	thisStr := func(_ *Runtime, v Value) (String, error) { return v.String(), nil }
	for _, f := range [][]uint16{
		{'a', 0, 0xe9, 0xffff, 0xd83d, 0xde00, 'z'},
		{0xdc00, 0xd800, 0xd801, 0xdc01, 'x'},
		{0xd83d, 0xde00, 0xd83e, 0xde01},
		{0xdc00, 0xd800},
		{0xdc00, 0xd83d, 0xde00, 'a', 0xd800},
		{0xd800, 0xdc00, 0xdbff, 0xdfff, 0xd83f, 0xdfff, 0xdbc0, 0xdc00, 0xd87e, 0xdc1d},
		slices.Repeat([]uint16{0xdc00, 'x', 0xd800}, 24),
	} {
		repeated := slices.Repeat(f, 5)
		for _, s := range [][]uint16{
			nil, {'a'}, {0xdc00, 'x'}, {'x', 0xd800},
			{0xdc00, 'x', 0xd800}, slices.Repeat([]uint16{'x'}, 64),
		} {
			for n := 1; n <= len(repeated); n++ {
				for _, start := range []bool{false, true} {
					sc := r.heap.OpenHandleScope()
					a, b := s, repeated[:n]
					if start {
						a, b = b, a
					}
					want := r.fromUnits(slices.Concat(a, b))
					r.heap.PinValue(Str(want).HeapValue())
					sStr := r.fromUnits(s)
					r.heap.PinValue(Str(sStr).HeapValue())
					fStr := r.fromUnits(f)
					r.heap.PinValue(Str(fStr).HeapValue())
					v, err := r.padString(thisStr, Str(sStr), []Value{Int(n + len(s)), Str(fStr)}, start)
					if err != nil {
						t.Fatal(err)
					}
					got := v.String()
					r.heap.PinValue(Str(got).HeapValue())
					if r.strGo(got) != r.strGo(want) || r.strLen(got) != r.strLen(want) ||
						r.strASCII(got) != r.strASCII(want) || r.strStartsLow(got) != r.strStartsLow(want) ||
						r.strEndsHigh(got) != r.strEndsHigh(want) {
						t.Fatalf("joining %x and %x: got %q, want %q", a, b, r.strGo(got), r.strGo(want))
					}
					r.heap.CloseHandleScope(sc)
				}
			}
		}
	}
}

// TestTrimStringEncoding verifies trimString preserves exact UTF-16 length,
// ASCII flag, and unpaired-surrogate boundary flags across Unicode whitespace.
func TestTrimStringEncoding(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, spaces := range []string{" \t\n\v\f\r", " \t\n\v\f\r\u00a0\u1680\u2003\u2028\u2029\u202f\u205f\u3000\ufeff "} {
		for _, body := range []string{"", "X", "ASCII", "\x00\x1f", "é", "😀", "\u0085\u180e\u200b", "\xed\xb0\x80x\xed\xa0\x80"} {
			for _, left := range []bool{false, true} {
				for _, right := range []bool{false, true} {
					sc := r.heap.OpenHandleScope()
					s := r.newString(spaces + body + spaces)
					r.heap.PinValue(Str(s).HeapValue())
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
					want := r.newString(text)
					r.heap.PinValue(Str(want).HeapValue())
					got := r.trimString(s, left, right)
					r.heap.PinValue(Str(got).HeapValue())
					if r.strGo(got) != r.strGo(want) || r.strLen(got) != r.strLen(want) ||
						r.strASCII(got) != r.strASCII(want) || r.strStartsLow(got) != r.strStartsLow(want) ||
						r.strEndsHigh(got) != r.strEndsHigh(want) {
						t.Fatalf("trim %q, left=%v right=%v: got %q, want %q", body, left, right, r.strGo(got), r.strGo(want))
					}
					r.heap.CloseHandleScope(sc)
				}
			}
		}
	}
}

// TestStringSearchWide verifies strIndexOf, strLastIndexOf, strEdgeUnit, and
// textUnits against UTF-16 unit searches across random wide strings and
// surrogate pairs.
func TestStringSearchWide(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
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
		sc := r.heap.OpenHandleScope()
		a, b := gen(rng.Intn(100)+1), gen(rng.Intn(12))
		if round%2 == 0 {
			lo := rng.Intn(len(a))
			b = a[lo:min(len(a), lo+len(b))]
		}
		s, needle := r.fromUnits(a), r.fromUnits(b)
		r.heap.PinValue(Str(s).HeapValue())
		r.heap.PinValue(Str(needle).HeapValue())
		if n := textUnits(r.strGo(s)); n != len(a) {
			t.Fatalf("count %x: %d, want %d", a, n, len(a))
		}
		for _, i := range []int{0, len(a) - 1} {
			if got := r.strEdgeUnit(s, i == 0); got != a[i] {
				t.Fatalf("edge %x at %d: %x", a, i, got)
			}
		}
		if len(a) < len(b) {
			if r.strIndexOf(s, needle, 0) != -1 || r.strLastIndexOf(s, needle, len(a)) != -1 {
				t.Fatal("longer needle matched")
			}
			r.heap.CloseHandleScope(sc)
			continue
		}
		for _, start := range []int{0, rng.Intn(len(a) - len(b) + 1)} {
			end := len(a) - len(b) - start
			if got, want := r.strIndexOf(s, needle, start), indexUnits(a, b, start); got != want {
				t.Fatalf("index %x in %x from %d: %d, want %d", b, a, start, got, want)
			}
			if got, want := r.strLastIndexOf(s, needle, end), lastIndexUnits(a, b, end); got != want {
				t.Fatalf("last index %x in %x at %d: %d, want %d", b, a, end, got, want)
			}
		}
		r.heap.CloseHandleScope(sc)
	}
}

// TestStringSearchWithoutUnits verifies that searching a wide string or
// reading its ends does not eagerly allocate a cached UTF-16 unit array.
func TestStringSearchWithoutUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	s := r.strConcat(r.newString("😀"+strings.Repeat("中", 8192)), r.newString("!尾😀"))
	if r.strIndexOf(s, r.newString("!"), 0) != 8194 || r.strIndexOf(s, r.newString("missing"), 0) != -1 ||
		r.strLastIndexOf(s, r.newString("尾"), r.strLen(s)) != 8195 {
		t.Fatal("wide search")
	}
	if r.strCharCodeAt(r.unitString(s, 0), 0) != 0xd83d || r.strCharCodeAt(r.unitString(s, r.strLen(s)-1), 0) != 0xde00 {
		t.Fatal("surrogate edge")
	}
	if r.heap.CachedUnits16View(heap.Ref(s)) != nil {
		t.Fatal("a search or end read built the full code unit cache")
	}
	if r.strIndexOf(s, r.fromUnits([]uint16{0xde00}), 0) != 1 || r.strLastIndexOf(s, r.fromUnits([]uint16{0xd83d}), r.strLen(s)) != r.strLen(s)-2 {
		t.Fatal("search inside a pair")
	}
}

// TestCharCodeAtLeavesRopeFlat verifies that calling charCodeAt on a non-ASCII
// ConsString rope returns the exact UTF-16 code unit and flattens the rope in
// place.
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
			if r.heap.StringKind(heap.Ref(s)) != heap.KindConsString {
				t.Fatal("the subject is not a ConsString rope")
			}
			v, err = r.Run(compileForTest(t, fmt.Sprintf("at(rope, %d)", u.i)))
			if err != nil || v.Number() != float64(u.want) {
				t.Fatalf("jit %v, unit %d: %v, %v, want %d", jit, u.i, v, err, u.want)
			}
			if _, ok := r.heap.StringFlatView(heap.Ref(s)); !ok {
				t.Errorf("jit %v: rope did not become flat after charCodeAt(%d)", jit, u.i)
			}
		}
	}
}

// TestStringRopeSearch verifies single-unit and multi-unit searches across
// nested ConsString ropes, including surrogate pairs and matches spanning the
// join.
func TestStringRopeSearch(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	a := r.strConcat(r.newString(strings.Repeat("界", 200)), r.newString("😀甲"))
	b := r.strConcat(r.newString("乙😀"), r.newString(strings.Repeat("界", 200)))
	s := r.strConcat(a, b)
	for _, tt := range []struct {
		needle      String
		first, last int
	}{
		{r.newString("界"), 0, 405},
		{r.newString("甲"), 202, 202},
		{r.newString("乙"), 203, 203},
		{r.fromUnits([]uint16{0xd83d}), 200, 204},
		{r.fromUnits([]uint16{0xde00}), 201, 205},
		{r.newString("!"), -1, -1},
	} {
		if i, k := r.strIndexOf(s, tt.needle, 0), r.strLastIndexOf(s, tt.needle, r.strLen(s)); i != tt.first || k != tt.last {
			t.Fatalf("%q at %d and %d, want %d and %d", r.strGo(tt.needle), i, k, tt.first, tt.last)
		}
	}
	if r.strGo(r.unitString(s, 0)) != "界" || r.strGo(r.unitString(s, r.strLen(s)-1)) != "界" {
		t.Fatal("wrong character at an end")
	}
	ends := r.strConcat(a, b)
	if r.strGo(r.unitString(ends, 0)) != "界" || r.strGo(r.unitString(ends, r.strLen(ends)-1)) != "界" {
		t.Fatal("wrong character at an end of a rope")
	}
	if r.heap.StringKind(heap.Ref(ends)) != heap.KindConsString {
		t.Fatal("a read of an end flattened the rope")
	}
	if r.strIndexOf(s, r.newString("甲乙"), 0) != 202 || r.strLastIndexOf(s, r.newString("甲乙"), r.strLen(s)) != 202 {
		t.Fatal("missed a match spanning the join")
	}
}

// TestStringThreeByteUnits verifies fixed-width 3-byte UTF-8 indexing and
// slicing without allocating a cached UTF-16 unit array.
func TestStringThreeByteUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	u := slices.Repeat([]uint16{0x800, 0xdfff, '界', 0xd800, 0xffff}, 100)
	s := r.fromUnits(u)
	for i, want := range u {
		if r.strCharCodeAt(s, i) != int(want) || r.strCodePointAt(s, i) != rune(want) {
			t.Fatalf("unit %d: want %04x", i, want)
		}
		cut := r.strSubstring(s, i, i+1)
		ref := r.fromUnits(u[i : i+1])
		if !r.strEquals(cut, ref) || r.strEndsHigh(cut) != r.strEndsHigh(ref) || r.strStartsLow(cut) != r.strStartsLow(ref) {
			t.Fatalf("unit %d: bad cut %q", i, r.strGo(cut))
		}
		if _, isSlice := r.heap.StringSliceParent(heap.Ref(cut)); isSlice {
			t.Fatalf("unit %d 1-char cut retained the source", i)
		}
	}
	if r.heap.CachedUnits16View(heap.Ref(s)) != nil {
		t.Fatal("fixed-width reads made a UTF-16 copy")
	}
	for _, x := range []string{"界A", "語é", "界😀語"} {
		s := r.newString(x)
		for i, want := range utf16.Encode([]rune(x)) {
			if r.strCharCodeAt(s, i) != int(want) {
				t.Fatalf("%q unit %d: want %04x", x, i, want)
			}
		}
	}
}

// TestStringNearPoint verifies that reading code points/units near either end
// of a mixed-width string avoids building the full UTF-16 unit cache until an
// interior index or a third one near an end is read.
func TestStringNearPoint(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	units := []uint16{'a', 0xd800, 'é', 0xd83d, 0xde00, '界', 0xdc00, 'z'}
	units = append(units, units...)
	units = append(units, units...)
	for i, u := range units {
		s := r.fromUnits(units)
		want := rune(u)
		if i+1 < len(units) {
			if c := utf16.DecodeRune(want, rune(units[i+1])); c != 0xfffd {
				want = c
			}
		}
		if got := r.strCodePointAt(s, i); got != want {
			t.Fatalf("point %d: got %x, want %x", i, got, want)
		}
		if got := r.strCharCodeAt(s, i); got != int(u) {
			t.Fatalf("unit %d: got %x, want %x", i, got, u)
		}
		if near := i < 8 || len(units)-i <= 8; near != (r.heap.CachedUnits16View(heap.Ref(s)) == nil) {
			t.Fatalf("unit %d: near %v, cached %v", i, near, r.heap.CachedUnits16View(heap.Ref(s)) != nil)
		}
		if r.strCodePointAt(s, i) != want || r.heap.CachedUnits16View(heap.Ref(s)) == nil {
			t.Fatalf("unit %d: repeated read did not use the code units", i)
		}
	}
}
