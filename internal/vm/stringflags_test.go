package vm

import (
	"errors"
	"strings"
	"testing"
	"unsafe"
)

// TestBuiltStringsKnowThemselves pins that the strings String's methods
// write themselves -- trimmed, padded, repeated, joined, converted, made of
// code units -- carry what newString would find in their text: the length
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
	defer r.Close()
	for _, e := range exprs {
		if _, err := r.Run(compileForTest(t, "var f = () => "+e)); err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		for range 3 {
			got, err := r.Run(compileForTest(t, "f()"))
			if err != nil || !got.IsString() {
				t.Fatalf("%s: %v, %v", e, got, err)
			}
			s := got.String()
			want := r.newString(r.strGo(s))
			if r.strLen(s) != r.strLen(want) || r.strASCII(s) != r.strASCII(want) ||
				r.strEndsHigh(s) != r.strEndsHigh(want) || r.strStartsLow(s) != r.strStartsLow(want) {
				t.Errorf("%s: length %d ascii %v endsHigh %v startsLow %v; its text's are %d %v %v %v", e,
					r.strLen(s), r.strASCII(s), r.strEndsHigh(s), r.strStartsLow(s),
					r.strLen(want), r.strASCII(want), r.strEndsHigh(want), r.strStartsLow(want))
			}
		}
	}
}

// TestPartsBuilderSurrogateChain verifies that partsBuilder merges adjacent
// high/low surrogates across 128 chunks and reports exact UTF-16 unit counts.
func TestPartsBuilderSurrogateChain(t *testing.T) {
	t.Parallel()
	const hi, lo = "\xed\xa0\xbd", "\xed\xb8\x80"
	r := newTestRuntime(t, Config{})
	b := r.newParts()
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

// TestPartsRefusedAreNotCopied: a piece by which a string would be longer than one may be,
// or its runtime past the memory limit, is refused before room is made for it. That is as
// much again as the pieces before it with it: String.raw, near the longest string, held
// 640 MB for one that it then refused, on 32 bits where that ends a process.
func TestPartsRefusedAreNotCopied(t *testing.T) {
	// On 32 bits the longest string alone, 256 MB in one piece, is much of the
	// address space: no parallel test runs beside it there.
	heavyAlone(t)
	r := newTestRuntime(t, Config{})
	b := r.newParts()
	b.WriteString("a")
	b.WriteString(unsafe.String(unsafe.SliceData(make([]byte, maxStringLength)), maxStringLength))
	if b.WriteString("b"); b.sb.Len() != 1 {
		t.Errorf("%d bytes are written, want the one before the piece that was refused", b.sb.Len())
	}
	if b.sb.Cap() > 1<<10 {
		t.Errorf("room for %d bytes was made for a string longer than any may be", b.sb.Cap())
	}
	for _, end := range []func() error{b.check, func() error { _, err := b.built(); return err }} {
		if err := end(); err == nil || err.Error() != "RangeError: Invalid string length" {
			t.Errorf("%v, want RangeError: Invalid string length", err)
		}
	}

	const limit = 32 << 20
	for _, n := range []int{8 << 20, 100} {
		r := newTestRuntime(t, Config{MemoryLimit: limit})
		b := r.newParts()
		piece := strings.Repeat("e", n)
		had, room := 0, 0
		for b.check() == nil && b.sb.Len() <= limit+builderChunk {
			had, room = b.sb.Len(), b.sb.Cap()
			b.WriteString(piece)
		}
		if n > builderChunk && b.sb.Len() != had || b.sb.Len() > limit+builderChunk {
			t.Errorf("pieces of %d: %d bytes are written under a limit of %d", n, b.sb.Len(), limit)
		}
		if b.sb.Cap() != room {
			t.Errorf("pieces of %d: for the one refused the room of %d bytes was made %d", n, room, b.sb.Cap())
		}
		if v, err := b.built(); n > builderChunk && !errors.Is(err, ErrMemoryLimit) {
			t.Errorf("pieces of %d: %v, %v past the memory limit, want %v", n, v, err, ErrMemoryLimit)
		}
	}
}

// TestPairsRefusedAreNotWritten: a pair whose halves are of two pieces is refused as a
// piece is: after one that was, and where there is no room for it past the memory limit.
func TestPairsRefusedAreNotWritten(t *testing.T) {
	t.Parallel()
	const (
		limit = 8 << 20
		high  = "\xed\xa0\xbd"
		low   = "\xed\xb8\x80"
	)
	r := newTestRuntime(t, Config{MemoryLimit: limit})
	b := r.newParts()
	b.WriteString("a")
	b.WriteString(strings.Repeat("e", 2*limit) + high)
	b.WriteString(low)
	if _, err := b.built(); b.sb.Len() != 1 || !errors.Is(err, ErrMemoryLimit) {
		t.Errorf("%d bytes are written and the error is %v, want the one before the piece that was refused and %v", b.sb.Len(), err, ErrMemoryLimit)
	}

	b = newTestRuntime(t, Config{MemoryLimit: limit}).newParts()
	b.sb.Grow(limit + builderChunk) // as if before the limit
	room := b.sb.Cap()
	b.sb.WriteString(strings.Repeat("e", room-2))
	b.WriteString(high)
	b.WriteString(low)
	if b.sb.Len() != room-2 || b.sb.Cap() != room {
		t.Errorf("%d bytes are written with room for %d, want %d and %d", b.sb.Len(), b.sb.Cap(), room-2, room)
	}
	if _, err := b.built(); !errors.Is(err, ErrMemoryLimit) {
		t.Errorf("the error is %v, want %v", err, ErrMemoryLimit)
	}

	b = r.newParts()
	b.WriteString("a" + high)
	b.WriteString(low + "b")
	if s := b.String(); s != "a\U0001f600b" {
		t.Errorf("a pair over the boundary makes %q", s)
	}
}

// TestRepeatedSurrogateBoundaries verifies String.prototype.repeat, padEnd,
// and padStart when repeated pieces join unpaired surrogates at boundaries.
func TestRepeatedSurrogateBoundaries(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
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
