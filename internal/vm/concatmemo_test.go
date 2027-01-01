package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// memoSlotsApart says the texts take slots of their own in the memo: when
// two share a slot, each join of one evicts the other's string.
func memoSlotsApart(texts ...string) bool {
	seen := map[uint64]bool{}
	for _, s := range texts {
		at := memoHash(s) & (concatMemoSlots - 1)
		if seen[at] {
			return false
		}
		seen[at] = true
	}
	return true
}

// concatMemoSrc joins the same parts over and over, as a tree's leaves do
// ('String for key ' + tag + ' in leaf node' for every leaf of one tag), and
// texts that differ only in where a surrogate's half is: a join's flags
// (startsLow, endsHigh) are its parts', and a string the memo holds is
// returned only for a join that would have made the same.
const concatMemoSrc = `
function leaves(tags, n) {
  const out = []
  for (const tag of tags)
    for (let i = 0; i < n; i++) out.push('String for key ' + tag + ' in leaf node')
  return out
}
function numbers(n) {
  const out = []
  for (let i = 0; i < n; i++) out.push(` + "`key-${i % 4}`" + `)
  return out
}
function halves() {
  const hi = '\uD83D', lo = '\uDE00', out = []
  for (let i = 0; i < 4; i++) {
    out.push('a' + hi + '-', 'a' + hi + lo, '-' + lo + 'b', hi + lo + '-')
    out.push(` + "`${hi}${lo}`" + `, ` + "`x${hi}`" + `, ` + "`${lo}x`" + `)
  }
  return out.map(s => s.length + ':' + [...s].length + ':' + s.codePointAt(1) + ':' + encodeURIComponent(s.replace(/[\uD800-\uDFFF]/g, '?')))
}
`

func TestConcatMemo(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	if _, err := r.Run(compileForTest(t, concatMemoSrc)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `leaves(['1234.5678', 'abc', '1234.5678'], 40)`))
	if err != nil {
		t.Fatal(err)
	}
	elems := r.objElems(v.Object())
	distinct := map[String]bool{}
	for i, e := range elems {
		tag := []string{"1234.5678", "abc", "1234.5678"}[i/40]
		if got, want := r.strGo(e.String()), "String for key "+tag+" in leaf node"; got != want {
			t.Fatalf("leaf %d is %q, want %q", i, got, want)
		}
		distinct[e.String()] = true
	}
	// One string for each text: the memo made each once.
	if len(distinct) != 2 && memoSlotsApart("String for key 1234.5678 in leaf node", "String for key abc in leaf node") {
		t.Errorf("%d distinct strings for 2 texts", len(distinct))
	}
	v, err = r.Run(compileForTest(t, `numbers(40)`))
	if err != nil {
		t.Fatal(err)
	}
	distinct = map[String]bool{}
	for i, e := range r.objElems(v.Object()) {
		if got, want := r.strGo(e.String()), fmt.Sprintf("key-%d", i%4); got != want {
			t.Fatalf("key %d is %q, want %q", i, got, want)
		}
		distinct[e.String()] = true
	}
	if len(distinct) != 4 && memoSlotsApart("key-0", "key-1", "key-2", "key-3") {
		t.Errorf("%d distinct strings for 4 texts", len(distinct))
	}
	v, err = r.Run(compileForTest(t, `halves().join(' ')`))
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	const once = "3:3:55357:a%3F- 3:2:128512:a%3F%3F 3:3:56832:-%3Fb 3:2:56832:%3F%3F- 2:1:56832:%3F%3F 2:2:55357:x%3F 2:2:120:%3Fx"
	want := once
	for range 3 {
		want += " " + once
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("halves\n got %s\nwant %s", got, want)
	}
	t.Run("recent", func(t *testing.T) {
		r := newTestRuntime(t, Config{})
		defer r.Close()
		parts := []Value{Str(r.newString("pre-")), Str(r.newString("abc")), Str(r.newString("-post"))}
		first := r.joinMemoized(parts)
		if got := r.joinMemoized(parts); got != first || r.concatMemo.recentGate.hits != 1 {
			t.Fatal("repeated pieces did not use the recent join")
		}
		// The address alone cannot establish identity: input storage can
		// be reused, and a builder can change without moving its bytes.
		impostor := r.newString("pre-abd-post")
		r.concatMemo.recent.s = impostor
		if got := r.joinMemoized(parts); r.strGo(got) != "pre-abc-post" || got == impostor {
			t.Fatalf("recent join with another text returned %q", r.strGo(got))
		}
		r.heap.Header(heap.Ref(parts[1].String())).Aux16 |= heap.StrFlagBuilding
		hits := r.concatMemo.recentGate.hits
		if got := r.joinMemoized(parts); r.strGo(got) != "pre-abc-post" || r.concatMemo.recentGate.hits != hits {
			t.Fatal("recent join used a builder's pieces")
		}
	})
}

// A runtime whose joins never repeat turns its memo off, its strings
// dropped, and on again after concatMemoOff joins.
func TestConcatMemoTurnsOff(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
for (let i = 0; i < 5000; i++) globalThis.last = 'k' + i + 'v'
`)); err != nil {
		t.Fatal(err)
	}
	m := r.concatMemo
	if m == nil || m.off == 0 {
		t.Fatalf("memo not off after joins that never repeat: %+v", m)
	}
	for _, s := range m.slots {
		if s != 0 {
			t.Fatal("memo off but still keeps strings")
		}
	}
	if m.recent.s != 0 {
		t.Fatal("memo off but still keeps its recent join")
	}
	off := m.off
	if _, err := r.Run(compileForTest(t, `for (let i = 0; i < 10; i++) globalThis.last = 'k' + i + 'v'`)); err != nil {
		t.Fatal(err)
	}
	if m.off != off-10 {
		t.Errorf("off went from %d to %d over 10 joins", off, m.off)
	}
}

// Under a memory limit joins are charged as they always were, and the
// memo is not used.
func TestConcatMemoNotMetered(t *testing.T) {
	r := newTestRuntime(t, Config{})
	r.setMemoryLimit(1 << 30)
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `for (let i = 0; i < 100; i++) globalThis.last = 'k' + (i & 1) + 'v'`)); err != nil {
		t.Fatal(err)
	}
	if r.concatMemo != nil {
		t.Error("memo made under a memory limit")
	}
}

// A memo hit is a string whose whole text is the join's, not one whose text
// falls in the same slot: a slot holding another text of the same length,
// or one differing in its last byte, is replaced, never returned.
func TestConcatMemoCollision(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `function j(a) { return 'pre-' + a + '-post' }`)); err != nil {
		t.Fatal(err)
	}
	const want = "pre-abc-post"
	at := memoHash(want) & (concatMemoSlots - 1)
	for _, other := range []string{"pre-abd-post", "pre-abc-posu", "PRE-ABC-POST", "pre-abc-pos", "x"} {
		if r.concatMemo == nil {
			r.concatMemo = new(concatMemo)
		}
		impostor := r.newString(other)
		r.concatMemo.slots[at] = impostor
		r.concatMemo.recent = joinRecent{}
		v, err := r.Run(compileForTest(t, `j('abc')`))
		if err != nil {
			t.Fatal(err)
		}
		if got := v.String(); got == impostor || r.strGo(got) != want {
			t.Fatalf("slot holding %q: join gave %q (impostor %v)", other, r.strGo(got), got == impostor)
		}
		if s := r.concatMemo.slots[at]; s == impostor || r.strGo(s) != want {
			t.Errorf("slot holding %q: not replaced by the join's string", other)
		}
	}
	// The same text with other flags is not the join's either.
	odd := r.newString(want + "\u00e9")
	r.concatMemo.slots[at] = odd
	r.concatMemo.recent = joinRecent{}
	v, err := r.Run(compileForTest(t, `j('abc')`))
	if err != nil {
		t.Fatal(err)
	}
	if v.String() == odd || !r.strASCII(v.String()) {
		t.Error("join returned a string whose flags differ from its own")
	}
}

// The memos' slots are the same in every process: a memo's hash has a
// seed of its own, fixed (memoSalt), and the pair memo's is the same hash
// of the same bytes. Seeded per process, as a Map's keys are, which join
// gave back the string it made before -- whose code units a read had made
// since -- and which a new one, varied from one run of a program to the
// next: PdfJS's font tables did, and with them its exits from native code.
func TestMemoHashFixed(t *testing.T) {
	for _, c := range []struct {
		s string
		h uint64
	}{
		{"", 0x270bd5f45277f1bb},
		{"a", 0x2cf5f3581b348ffc},
		{"key-0", 0xa58b58760ed83470},
		{"String for key abc in leaf node", 0xc287930c1fce0e8f},
		{"0123456789abcdef0123", 0x70f2439aea2f7af3},
	} {
		if got := memoHash(c.s); got != c.h {
			t.Errorf("memoHash(%q) = %#x, want %#x", c.s, got, c.h)
		}
	}
	r := newTestRuntime(t, Config{})
	for n := 1; n <= 8; n++ {
		// What follows a short text in its string's first word is no part of it.
		text := "zyxwvuts"[:n]
		word, k := r.refs.FlatASCIIWord(heap.Ref(r.newString(text)))
		if k != n || memoHashWord(firstBytes(word|^firstBytes(^uint64(0), n), n), n) != memoHash(text) {
			t.Errorf("memoHashWord and memoHash differ on %q", text)
		}
	}
	var b [ropeThreshold]byte
	const text = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ+_"
	for n := 1; n < ropeThreshold; n++ {
		copy(b[:], text[:n])
		if concatHash(&b, n) != memoHash(text[:n]) {
			t.Fatalf("concatHash and memoHash differ on %q", text[:n])
		}
	}
}

// collidingTexts is n texts of the form pre + i + post whose memoHash
// agrees with the first's on the bits mask keeps, shifted by shift.
func collidingTexts(pre, post string, n int, shift uint, mask uint64) []string {
	var out []string
	want := uint64(0)
	for i := 0; len(out) < n; i++ {
		s := fmt.Sprint(pre, i, post)
		h := memoHash(s) >> shift & mask
		if len(out) == 0 {
			want = h
		}
		if h == want {
			out = append(out, s)
		}
	}
	return out
}

// A fixed seed lets a script choose texts that share a memo's slot. Each
// then only misses: the join makes its string as it would without the
// memo, and the memo, finding few of its lookups hit, turns itself off --
// that memo alone, the runtime's other memos and another runtime's on --
// and on again later, where it finds its strings again (and turns itself
// off again if the collisions go on). Joins of three parts (concatMemo)
// and concatenations of two strings (pairMemo).
func TestMemoCollisionsOnlyMiss(t *testing.T) {
	t.Parallel()
	ids := collidingTexts("c", "v", 64, 0, concatMemoSlots-1)
	pairs := collidingTexts("p", "-q", 64, 64-pairMemoBits, pairMemoSets-1)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	other := newTestRuntime(t, Config{})
	defer other.Close()
	var nums, heads []string
	for _, s := range ids {
		nums = append(nums, s[1:len(s)-1])
	}
	for _, s := range pairs {
		heads = append(heads, fmt.Sprintf("%q", s[:len(s)-2]))
	}
	src := fmt.Sprintf(`var ids = [%s], heads = [%s]
function joins(n) { let s = ''; for (let i = 0; i < n; i++) s = 'c' + ids[i & 63] + 'v'; return s }
function pairs(n) { let s = ''; for (let i = 0; i < n; i++) s = heads[i & 63] + '-q'; return s }
function same(n) { const out = []; for (let i = 0; i < n; i++) out.push('c' + ids[0] + 'v', heads[0] + '-q'); return out }`,
		joinStrings(nums), joinStrings(heads))
	for _, rt := range []*Runtime{r, other} {
		if _, err := rt.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run := func(rt *Runtime, src string) Value {
		t.Helper()
		v, err := rt.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// Repeating texts in the other runtime, and pairs here, first: both
	// memos on and hitting.
	run(other, "same(2000)")
	run(r, "same(2000)")
	if r.concats == nil || r.concats.gate.skip != 0 || r.concatMemo == nil || r.concatMemo.off != 0 {
		t.Fatal("the memos are not on after repeating texts")
	}
	// Colliding joins: each a miss, and the join memo turns itself off.
	n := 3 * concatMemoJudged
	if got := r.strGo(run(r, fmt.Sprintf("joins(%d)", n)).String()); got != ids[(n-1)&63] {
		t.Fatalf("joins gave %q, want %q", got, ids[(n-1)&63])
	}
	m := r.concatMemo
	if m.off == 0 {
		t.Fatalf("the join memo is still on after colliding joins: %d of %d hit", m.hits, m.seen)
	}
	for _, s := range m.slots {
		if s != 0 {
			t.Fatal("the join memo is off but keeps strings")
		}
	}
	if r.concats.gate.skip != 0 {
		t.Error("the colliding joins turned the pair memo off too")
	}
	if other.concatMemo.off != 0 {
		t.Error("the colliding joins turned another runtime's memo off")
	}
	// Colliding pairs: the pair memo's gate skips it.
	if got := r.strGo(run(r, "pairs(5000)").String()); got != pairs[(5000-1)&63] {
		t.Fatalf("pairs gave %q, want %q", got, pairs[(5000-1)&63])
	}
	if r.concats.gate.skip == 0 {
		t.Fatalf("the pair memo is still on after colliding concatenations")
	}
	if other.concats.gate.skip != 0 {
		t.Error("the colliding concatenations turned another runtime's pair memo off")
	}
	// Both come back once their pauses are spent, and find their strings.
	run(r, fmt.Sprintf("same(%d).length", max(m.off, r.concats.gate.skip)))
	if m.off != 0 || r.concats.gate.skip != 0 {
		t.Fatalf("the memos did not come back (join memo off for %d more, pair memo skips %d more)", m.off, r.concats.gate.skip)
	}
	out := r.objElems(run(r, "same(8)").Object())
	for i := 2; i < len(out); i++ {
		if out[i].String() != out[i-2].String() {
			t.Fatalf("a repeated text at %d is a new string: the memos found nothing after coming back", i)
		}
	}
}

// joinStrings joins quoted or numeric source texts with commas.
func joinStrings(s []string) string {
	out := ""
	for i, x := range s {
		if i > 0 {
			out += ","
		}
		out += x
	}
	return out
}

// A join's empty part keeps nothing apart: a high surrogate's half before
// it and a low one's after it make one code point, which a string spelled
// with the pair equals; and an empty part at either end leaves the next
// part's unpaired half at the join's end, for the join after it to pair.
// Short joins (the memo's) and long ones (joinValues's) alike.
func TestJoinPairsAcrossEmptyParts(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const out = []
		const hi = 'x\uD83D', lo = '\uDE00y', e = '', long = 'z'.repeat(80)
		for (let i = 0; i < 3; i++) {
			out.push(`+"`${hi}${e}${lo}`"+` === 'x\uD83D\uDE00y')
			out.push(`+"`${hi}${e}${e}${lo}${long}`"+` === 'x\uD83D\uDE00y' + long)
			out.push(`+"`${long}${hi}${e}${lo}`"+` === long + 'x\uD83D\uDE00y')
			const head = `+"`${e}${lo}`"+`
			out.push('\uD800' + head === '\uD800\uDE00y')
			const tail = `+"`${hi}${e}`"+`
			out.push(tail + '\uDC00' === 'x\uD83D\uDC00')
			out.push(`+"`${e}${lo}${long}`"+`.length, `+"`${hi}${e}${lo}`"+`.length)
		}
		out.join()`))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("true,true,true,true,true,82,4,", 3)
	if got := r.strGo(v.String()); got != want[:len(want)-1] {
		t.Fatalf("got %q, want %q", got, want[:len(want)-1])
	}
}
