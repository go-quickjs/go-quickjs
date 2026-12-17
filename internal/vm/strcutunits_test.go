package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unsafe"
)

// lexSource lexes as a tokenizer does: each token is matched, by a sticky
// pattern, at the start of the rest of the source, src.slice(i), from i on.
// The source is not ASCII, so each match asks the rest for its code units.
// From 0, the first rest is the source itself, which makes them. It stops
// at three quarters of the source, short of where a cut far from the start
// and short is made anew rather than share the source's bytes
// (shareableStart).
const lexSource = `
var piece = "let naïve = 12; // über café\n"
function source(k) { return piece.repeat(300) + k }
function lex(src, i) {
	var re = /[a-zï]+|\d+|\s+|\/\/[^\n]*|./y, chunks = [], stop = src.length * 3 / 4
	while (i < stop) {
		var chunk = src.slice(i)
		re.lastIndex = 0
		i += re.exec(chunk)[0].length
		chunks.push(chunk)
	}
	return chunks
}
`

// lexChunksShareUnits checks the source src and the chunks lex cut from it,
// as the globals of those names: every chunk has code units, and they are
// the source's, made once for all of them, not a copy of its own.
func lexChunksShareUnits(t *testing.T, r *Runtime) {
	t.Helper()
	get := func(name string) Value { return r.global.getOwn(r.atoms.intern(name)).value() }
	src, chunks := get("src").String(), get("chunks").Object().elemsOf()
	if src.ascii || src.left != nil || len(chunks) < 1000 {
		t.Fatalf("the source: ascii %v, a rope %v; %d chunks", src.ascii, src.left != nil, len(chunks))
	}
	// Units outside [from, to) are a copy of the chunk's own: all of them,
	// if the source has none.
	from := uintptr(unsafe.Pointer(src.units16()))
	to := from
	if from != 0 {
		to += 2 * uintptr(src.length)
	}
	asked, own := 0, 0
	for _, v := range chunks {
		c := v.String()
		cu := c.units16()
		if cu == nil {
			continue
		}
		asked++
		if p := uintptr(unsafe.Pointer(cu)); p < from || p >= to {
			own++
		} else if want := from + 2*uintptr(src.length-c.length); p != want {
			t.Fatalf("a chunk of %d units reads the source's units from %d, want %d", c.length, (p-from)/2, (want-from)/2)
		}
	}
	if asked != len(chunks) || own != 0 {
		t.Fatalf("of %d chunks, %d have code units, %d of them a copy of their own", len(chunks), asked, own)
	}
}

// lexStarts are where TestLexerCutsShareUnits and its JIT twin lex from.
var lexStarts = []int{0}

// A tokenizer's src.slice(i), matched by a sticky pattern at every token,
// asks each rest of the source for its code units. Each rest is a cut of
// the source, which shares its bytes; it shares its code units too, the
// source's, made once: they had been a copy for each token, made of all of
// the rest of the source, quadratic in it -- a lexer's 200 KB source made
// gigabytes of them.
func TestLexerCutsShareUnits(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		for _, start := range lexStarts {
			t.Run(fmt.Sprintf("native=%v/from=%d", native, start), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{}.withNative(native))
				defer r.Close()
				if _, err := r.Run(compileForTest(t, lexSource+fmt.Sprintf(`var src = source(0), chunks = lex(src, %d)`, start))); err != nil {
					t.Fatal(err)
				}
				lexChunksShareUnits(t, r)
			})
		}
	}
}

// A cut not ASCII of a string that has made its code units shares them at
// its place, made by Substring -- not into a room by substringInto, a
// piece of a match's result, which makes its own if asked -- and a cut
// of such a cut shares them too; a cut of a string that has made none has
// none until asked, and one that is ASCII none. Under a memory limit, a cut
// kept (keptCut) does not keep its parent's, which nothing counts.
func TestCutSharesItsSourcesUnits(t *testing.T) {
	t.Parallel()
	text := make([]uint16, 0, 1000)
	for len(text) < 1000 {
		text = append(text, 'é', 'a')
	}
	root := fromUnits(text)
	at := func(c *String, off int) bool {
		return unsafe.Pointer(c.units16()) == unsafe.Pointer(&unsafe.Slice(root.units16(), root.length)[off])
	}
	if c := root.Substring(10, 20); c.units16() != nil {
		t.Fatal("a cut of a string without code units has some")
	}
	root.codeUnits()
	c := root.Substring(1, 1000)
	var room String
	in := root.substringInto(&room, 30, 40)
	cc := c.Substring(5, 899)
	if !at(c, 1) || in != &room || in.units16() != nil || !at(cc, 6) {
		t.Fatalf("shared: cut %v, into a room %v, a cut of a cut %v", at(c, 1), in != &room || in.units16() != nil, at(cc, 6))
	}
	if !slices.Equal(c.units(), text[1:1000]) || !slices.Equal(in.units(), text[30:40]) || !slices.Equal(cc.units(), text[6:900]) {
		t.Fatal("a cut's units are not those it was cut at")
	}
	if a := root.Substring(1, 2); !a.ascii || a.units16() != nil {
		t.Fatal("an ASCII cut was given units")
	}
	metered := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
	defer metered.Close()
	if v := metered.kept(root, root.Substring(1, 1000)); !strWithin(v.s, root.s) || v.units16() != nil {
		t.Fatalf("kept under a limit: shares bytes %v, has units %v", strWithin(v.s, root.s), v.units16() != nil)
	}
	if s := NewString(strings.Repeat("ü", 100)); s.Substring(1, 99).units16() != nil {
		t.Fatal("a cut was given units its source has not made")
	}
}

// A cut that begins or ends between the halves of a pair, or at a lone
// surrogate, has the code units it is cut at, whether the string it is cut
// from has made its units or not, and so has a cut of it, at any two
// places.
func TestCutUnitsAtPairs(t *testing.T) {
	t.Parallel()
	var text []uint16
	for i := 0; len(text) < 120; i++ {
		text = append(text, 'a')
		text = utf16.AppendRune(text, 0x1F600)
		text = append(text, 'é')
		if i%5 == 0 {
			text = append(text, 0xD800)
		}
		if i%7 == 0 {
			text = append(text, 0xDC00, 'b')
		}
	}
	n := len(text)
	unitsOf := func(s *String) []uint16 {
		if s.length == 0 {
			return nil
		}
		return s.codeUnits()
	}
	for _, made := range []bool{false, true} {
		for i := 0; i < n; i++ {
			for _, j := range []int{i + 1, i + 2, i + 3, (i + n) / 2, n - 1, n} {
				if j <= i || j > n {
					continue
				}
				root := fromUnits(text)
				if made {
					root.codeUnits()
				}
				if got := unitsOf(root.Substring(i, j)); !slices.Equal(got, text[i:j]) {
					t.Fatalf("made %v: [%d, %d) is %x, want %x", made, i, j, got, text[i:j])
				}
				for _, k := range []int{0, 1, 2, (j - i) / 2} {
					for _, l := range []int{k + 1, k + 2, j - i - 1, j - i} {
						if l <= k || l > j-i {
							continue
						}
						if got := unitsOf(root.Substring(i, j).Substring(k, l)); !slices.Equal(got, text[i+k:i+l]) {
							t.Fatalf("made %v: [%d, %d) of [%d, %d) is %x, want %x", made, k, l, i, j, got, text[i+k:i+l])
						}
					}
				}
			}
		}
	}
}
