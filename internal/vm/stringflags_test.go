package vm

import (
	"strings"
	"testing"
)

// TestBuiltStringsKnowThemselves pins that the strings String's methods
// write themselves -- trimmed, padded, repeated, joined, converted, made of
// code units -- carry what NewString would find in their text: the length
// in code units, whether every one is ASCII, and the unpaired surrogates at
// either end, which indexing, comparison and the next join rely on but no
// script can see directly. Each is made three times.
func TestBuiltStringsKnowThemselves(t *testing.T) {
	t.Parallel()
	exprs := []string{
		`" abc ".trim()`, `"\u00a0abc\u00a0".trim()`, `"\u3000\u00e9\u3000".trimStart()`,
		`" \ud83d\u3000".trimEnd()`, `"\u2028\ude00x ".trim()`, `" \ud83d\ude00\u00e9\u3000".trim()`,
		`"\u00e9".padStart(3, "ab")`, `"\ud83d".padStart(3, "ab")`, `"\ude00".padEnd(3, "ab")`,
		`"x".padEnd(90, "ab")`, `"\u00e9".repeat(70).padEnd(72, "-")`, `"a".padStart(4, "\u00e9")`,
		`"ab".repeat(3)`, `"\ud83d".repeat(2)`, `"\ude00x".repeat(2)`, `"\ude00\ud83d".repeat(3)`,
		`"\u00e9\ud83d\ude00".repeat(40)`, `"Hello".toUpperCase()`, `"ab".repeat(60).toLowerCase()`,
		`String.fromCharCode(65, 66)`, `String.fromCharCode(0xD83D, 0xDE00)`, `String.fromCharCode(0xDE00, 0x41, 0xD83D)`,
		`String.fromCharCode(0xE9)`, `String.fromCharCode(0xE9, 0x100)`, `String.fromCodePoint(0x1F600, 0xD83D)`,
		`String.fromCodePoint(0xDE00, 0x41)`, `String.fromCodePoint(65)`, `String.fromCodePoint(...Array(50).fill(0x1F600))`,
		`"a".concat("b", 1)`, `"\u00e9".concat("x")`, `"x".concat("\ud83d", "")`, `"".concat("", "\ude00", "y")`,
		`"\ud83d".concat("\ude00")`, `"x".repeat(40).concat("y".repeat(40))`, `"\u00e9\ud800".toWellFormed()`,
		`"abc".toWellFormed()`,
	}
	r := newTestRuntime(t, Config{})
	for _, e := range exprs {
		if _, err := r.Run(compileForTest(t, "var f = () => "+e)); err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		for i := 0; i < 3; i++ {
			got, err := r.Run(compileForTest(t, "f()"))
			if err != nil || !got.IsString() {
				t.Fatalf("%s: %v, %v", e, got, err)
			}
			s := got.String()
			want := NewString(s.Go())
			if s.length != want.length || s.ascii != want.ascii || s.endsHigh != want.endsHigh || s.startsLow != want.startsLow {
				t.Errorf("%s: length %d ascii %v endsHigh %v startsLow %v; its text's are %d %v %v %v", e,
					s.length, s.ascii, s.endsHigh, s.startsLow, want.length, want.ascii, want.endsHigh, want.startsLow)
			}
		}
	}
}

func TestPartsBuilderSurrogateChain(t *testing.T) {
	t.Parallel()
	const hi, lo = "\xed\xa0\xbd", "\xed\xb8\x80"
	var b partsBuilder
	b.counting = true
	b.WriteString("a" + hi)
	for range 128 {
		b.WriteString(lo + "é" + hi)
	}
	b.WriteString(lo)
	if got := b.String(); got != "a"+strings.Repeat("😀é", 128)+"😀" || b.units != 387 {
		t.Fatalf("joined text %q, %d UTF-16 units", got, b.units)
	}
}

func TestRepeatedSurrogateBoundaries(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `
		let fill = "\ude00é\ud83d";
		let twice = "\ude00é😀é\ud83d";
		[fill.repeat(2) === twice,
		 "x".padEnd(7, fill) === "x" + twice,
		 "x".padEnd(8, fill) === "x\ude00é😀é😀",
		 "x".padStart(9, fill) === "\ude00é😀é😀éx"].every(Boolean)
	`))
	if err != nil || !v.IsBool() || !v.BoolValue() {
		t.Fatalf("repeat and padding at surrogate boundaries: got %v, %v", v, err)
	}
}
