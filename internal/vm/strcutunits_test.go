package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// lexSource lexes as a tokenizer does: each token is matched, by a sticky
// pattern, at the start of the rest of the source, src.slice(i), from i on.
// The source is not ASCII, so each match asks the rest for its code units.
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
// as the globals of those names: every chunk of a quarter of the source's
// bytes or more, which all but the last few are, is a cut of it, and its code
// units are the source's at its place, made once for all of them, not a copy
// of its own.
func lexChunksShareUnits(t *testing.T, r *Runtime) {
	t.Helper()
	get := func(name string) Value { return r.objGetOwn(r.global, r.atoms.intern(name)).value() }
	src, chunks := get("src").String(), r.objElems(get("chunks").Object())
	if r.strASCII(src) || r.heap.StringKind(heap.Ref(src)) == heap.KindConsString || len(chunks) < 1000 {
		t.Fatalf("the source: ascii %v, kind %v; %d chunks", r.strASCII(src), r.heap.StringKind(heap.Ref(src)), len(chunks))
	}
	srcUnits := r.heap.CachedUnits16View(heap.Ref(src))
	if srcUnits == nil {
		t.Fatal("source has no cached UTF-16 units after lexing")
	}
	srcRoot := r.heap.StringRootRef(heap.Ref(src))
	_, srcBytes, _ := r.heap.StringMeta(srcRoot)
	copied := 0
	for _, v := range chunks {
		c := v.String()
		parent, cut := r.heap.StringSliceParent(heap.Ref(c))
		if c == src {
			continue
		} else if _, n, _ := r.heap.StringMeta(heap.Ref(c)); n < 64 || srcBytes > 4*n {
			copied++
		} else if at := len(srcUnits) - r.strLen(c); !cut || parent != srcRoot {
			t.Fatalf("a chunk of %d bytes of %d is not a cut of the source", n, srcBytes)
		} else if units := r.strUnits(c); unsafe.SliceData(units) != &srcUnits[at] {
			t.Fatalf("a chunk of %d units does not read the source's units from %d", len(units), at)
		}
		if !strings.HasSuffix(r.strGo(src), r.strGo(c)) {
			t.Fatalf("chunk is not a suffix of src")
		}
	}
	if copied > len(chunks)/100 {
		t.Fatalf("%d of %d chunks are less than a quarter of the source", copied, len(chunks))
	}
}

// lexStarts are where TestLexerCutsShareUnits and its JIT twin lex from.
var lexStarts = []int{0}

// TestLexerCutsShareUnits verifies that a tokenizer slicing a non-ASCII source
// and matching with a sticky RegExp shares the source's cached UTF-16 units
// via SliceString rather than copying them quadratically.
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

// TestCutSharesItsSourcesUnits verifies that a non-ASCII SliceString shares
// its parent's cached UTF-16 units, a slice of a slice flattens its parent to
// the root, an ASCII cut has no UTF-16 units, and a short cut under a memory
// limit copies rather than pinning the parent.
func TestCutSharesItsSourcesUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	text := make([]uint16, 0, 1000)
	for len(text) < 1000 {
		text = append(text, 'é', 'a')
	}
	root := r.fromUnits(text)
	if c := r.strSubstring(root, 10, 20); r.heap.CachedUnits16View(heap.Ref(c)) != nil {
		t.Fatal("a cut of a string without code units has cached units")
	}
	r.strCodeUnits(root)
	c := r.strSubstring(root, 1, 1000)
	cc := r.strSubstring(c, 5, 899)
	if parent, ok := r.heap.StringSliceParent(heap.Ref(c)); !ok || parent != heap.Ref(root) {
		t.Fatalf("cut did not share root parent: ok=%v", ok)
	}
	if parent, ok := r.heap.StringSliceParent(heap.Ref(cc)); !ok || parent != heap.Ref(root) {
		t.Fatalf("cut of a cut did not flatten parent to root: ok=%v", ok)
	}
	units := r.strUnits(root)
	if unsafe.SliceData(r.strUnits(c)) != &units[1] || unsafe.SliceData(r.strUnits(cc)) != &units[6] {
		t.Fatal("a cut has code units of its own, not its source's at its place")
	}
	if !slices.Equal(r.strUnits(c), text[1:1000]) || !slices.Equal(r.strUnits(cc), text[6:900]) {
		t.Fatal("a cut's units are not those it was cut at")
	}
	if a := r.strSubstring(root, 1, 2); !r.strASCII(a) || r.heap.CachedUnits16View(heap.Ref(a)) != nil {
		t.Fatal("an ASCII cut was given units")
	}

	metered := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
	defer metered.Close()
	mroot := metered.fromUnits(text)
	if parent, ok := metered.heap.StringSliceParent(heap.Ref(metered.kept(mroot, metered.strSubstring(mroot, 1, 1000)))); !ok || parent != heap.Ref(mroot) {
		t.Fatal("a long cut under a memory limit does not share its parent's bytes")
	}
	if v := metered.kept(mroot, metered.strSubstring(mroot, 1, 100)); func() bool {
		_, isSlice := metered.heap.StringSliceParent(heap.Ref(v))
		return isSlice
	}() {
		t.Fatal("short cut under a memory limit retained its parent")
	}
	if s := metered.newString(strings.Repeat("ü", 100)); metered.heap.CachedUnits16View(heap.Ref(metered.strSubstring(s, 1, 99))) != nil {
		t.Fatal("a cut was given units its source has not made")
	}
}

// TestCutUnitsAtPairs verifies that substrings beginning or ending between the
// halves of a surrogate pair or at a lone surrogate produce the exact UTF-16
// code units both before and after the root caches its units, and across
// nested slices.
func TestCutUnitsAtPairs(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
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
	unitsOf := func(s String) []uint16 {
		if r.strLen(s) == 0 {
			return nil
		}
		return r.strCodeUnits(s)
	}
	for _, made := range []bool{false, true} {
		for i := 0; i < n; i++ {
			for _, j := range []int{i + 1, i + 2, i + 3, (i + n) / 2, n - 1, n} {
				if j <= i || j > n {
					continue
				}
				sc := r.heap.OpenHandleScope()
				root := r.fromUnits(text)
				r.heap.PinValue(Str(root).HeapValue())
				if made {
					r.strCodeUnits(root)
				}
				sub := r.strSubstring(root, i, j)
				r.heap.PinValue(Str(sub).HeapValue())
				if got := unitsOf(sub); !slices.Equal(got, text[i:j]) {
					t.Fatalf("made %v: [%d, %d) is %x, want %x", made, i, j, got, text[i:j])
				}
				for _, k := range []int{0, 1, 2, (j - i) / 2} {
					for _, l := range []int{k + 1, k + 2, j - i - 1, j - i} {
						if l <= k || l > j-i {
							continue
						}
						if got := unitsOf(r.strSubstring(sub, k, l)); !slices.Equal(got, text[i+k:i+l]) {
							t.Fatalf("made %v: [%d, %d) of [%d, %d) is %x, want %x", made, k, l, i, j, got, text[i+k:i+l])
						}
					}
				}
				r.heap.CloseHandleScope(sc)
			}
		}
	}
}
