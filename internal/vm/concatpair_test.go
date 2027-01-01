package vm

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestPairMemoAnswers verifies that the short-concatenation memo answers every
// concatenation accurately across flat, sliced, ASCII, and non-ASCII strings.
func TestPairMemoAnswers(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const bad = []
		const long = 'abcdefghijklmnopqrstuvwxyz0123456789'.repeat(4)
		for (let round = 0; round < 3; round++) {
			for (let i = 0; i < 3000; i++) {
				const a = long.slice(i % 30, i % 30 + 1 + i % 20), b = String(i % 97)
				let s = a + b
				if (s !== a.concat(b) || s.length !== a.length + b.length) bad.push(s)
				s = '<' + a; s += b; s += '\u00e9'
				if (s !== '<' + a.concat(b, '\u00e9')) bad.push(s)
			}
		}
		let row = ''
		for (let i = 0; i < 2000; i++) { row = '<td>'; row += 'x' + (i & 7); row += '</td>' }
		bad.push(row)
		bad.join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "<td>x7</td>" {
		t.Fatalf("got %q", got)
	}
	if r.concats == nil {
		t.Fatal("no memo after thousands of short concatenations")
	}
}

// TestPairMemoReuses verifies that a remembered short ASCII concatenation
// returns the cached engine-heap String without Go allocations, and that
// distinct pieces producing the same bytes also hit the cache by content.
func TestPairMemoReuses(t *testing.T) {
	// Serial: measures Go heap allocations with testing.AllocsPerRun.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	a, b := r.newString("<td>"), r.newString("alpha")
	r.heap.PinValue(Str(a).HeapValue())
	r.heap.PinValue(Str(b).HeapValue())

	for i := 0; i < pairMemoAfter+10; i++ {
		r.concatShort(a, b)
	}
	first := r.concatShort(a, b)
	r.heap.PinValue(Str(first).HeapValue())
	if n := allocsPerRun(t, r, 100, 0, func() {
		if s := r.concatShort(a, b); s != first {
			t.Fatal("a second result for the same pieces")
		}
		r.concatShort(b, a)
	}); n != 0 {
		t.Errorf("a remembered concatenation allocates %v times", n)
	}
	// The same bytes from other pieces find the result by its bytes.
	if s := r.concatShort(r.newString("<td>al"), r.newString("pha")); s != first {
		t.Errorf("the same bytes made %q anew", r.strGo(s))
	}
}

// TestPairMemoNotMetered verifies that a runtime with a memory limit keeps no
// concatenation memo so allocations are accurately metered.
func TestPairMemoNotMetered(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 64 << 20})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `let s; for (let i = 0; i < 5000; i++) { s = 'a' + (i & 3); s += 'b' }`)); err != nil {
		t.Fatal(err)
	}
	if r.concats != nil {
		t.Error("a metered runtime made the memo")
	}
}

// TestRepeatMemo verifies that repeatMemoized caches repeated short strings,
// distinguishes different periods of equal length, and joins surrogate pairs
// across repetition boundaries.
func TestRepeatMemo(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.concatCount = pairMemoAfter
	for _, text := range []string{"abc", "é", "水", "😀", "\xed\xb0\x80", "\xed\xa0\x80"} {
		s := r.newString(text)
		first := repeatMemoized[struct{}](r, s, 3)
		again := repeatMemoized[struct{}](r, r.newString(text), 3)
		if first != again || r.strGo(first) != strings.Repeat(text, 3) || r.strLen(first) != r.strLen(s)*3 ||
			r.strStartsLow(first) != r.strStartsLow(s) || r.strEndsHigh(first) != r.strEndsHigh(s) {
			t.Fatalf("repeat of %q: %v, %v", text, first, again)
		}
	}
	// Same size and matching prefix, but a different period.
	m := r.concats
	for i := range m.repeats {
		m.repeats[i] = r.newString("abababababab")
		m.periods[i] = 2
	}
	if got := r.strGo(repeatMemoized[struct{}](r, r.newString("aba"), 4)); got != "abaabaabaaba" {
		t.Fatal(got)
	}
	// Texts around the eight bytes that are hashed and compared as one word,
	// each in the slot of the one before, whose repeat has as many bytes or
	// begins with the same: "aaa" twice and "aa" three times are one text.
	for n := 1; n <= 9; n++ {
		for _, text := range []string{strings.Repeat("a", n), strings.Repeat("a", n-1) + "b", "b" + strings.Repeat("a", n-1)} {
			for count := 2; n*count < ropeThreshold; count++ {
				want := strings.Repeat(text, count)
				s := r.newString(text)
				first := repeatMemoized[struct{}](r, s, count)
				if got := r.strGo(first); got != want {
					t.Fatalf("%q repeated %d times: %q", text, count, got)
				}
				if again := repeatMemoized[struct{}](r, s, count); again != first {
					t.Fatalf("%q repeated %d times is made again", text, count)
				}
			}
		}
	}
	// Each interior high/low pair becomes a single four-byte rune.
	s := r.newString("\xed\xb0\x80\xed\xa0\x80")
	if got := r.strGo(repeatMemoized[struct{}](r, s, 2)); got != "\xed\xb0\x80\U00010000\xed\xa0\x80" {
		t.Fatalf("surrogate join: %q", got)
	}
}

// TestRepeatOperandOrder verifies ECMAScript evaluation order and error types
// for String.prototype.repeat.
func TestRepeatOperandOrder(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const log = [], receiver = {toString(){log.push('s');return 'x'}};
		const count = {valueOf(){log.push('n');return 2.5}};
		log.push(String.prototype.repeat.call(receiver,count));
		log.push('y'.repeat(2.5), 'z'.repeat(-0.5), 'a'.repeat(NaN));
		for (const n of [-1, Infinity, -Infinity, 1n]) {
			try { ''.repeat(n); } catch (e) { log.push(e.name); }
		}
		log.join('|')
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "s|n|xx|yy|||RangeError|RangeError|RangeError|TypeError" {
		t.Fatal(got)
	}
}

// TestRepeatMemoReleasesStorage: a cached repeat has its own bytes, though its
// source is a cut of a large string, which a collection takes while the repeat
// stays; an evicted repeat goes at the next.
func TestRepeatMemoReleasesStorage(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.concatCount = pairMemoAfter

	// Build a large parent and slice two bytes from it; the repeated result
	// must be a flat string rather than a slice retaining the large parent.
	parent := r.newString(strings.Repeat("ab", 1<<19))
	src := r.strSubstring(parent, 0, 2)
	out := repeatMemoized[struct{}](r, src, 3)
	source, result := watchObject(r, Object(parent)), watchObject(r, Object(out))
	if _, isSlice := r.heap.StringSliceParent(heap.Ref(out)); isSlice {
		t.Fatal("cached repeat is a slice retaining its source")
	}
	if got := r.strGo(out); got != "ababab" {
		t.Fatalf("cached repeat = %q, want ababab", got)
	}
	collectApart(r)
	if source.alive() {
		t.Fatal("a cached repeat retains its source's parent")
	}
	if !result.alive() {
		t.Fatal("expected the repeat to remain cached")
	}
	// Evicting the slot with a colliding period+count replaces the entry.
	evict := repeatMemoized[struct{}](r, r.newString("ab"), 3+len(r.concats.repeats))
	if evict == out {
		t.Fatal("colliding repeat did not evict previous entry")
	}
	collectApart(r)
	if result.alive() {
		t.Fatal("evicted repeat is still reachable")
	}
}

// TestConcatOfEveryKind has concat of up to ten arguments, of each kind in each place:
// what String makes of each, put together, the objects' converted in their order with a
// collection in each. One past the argument that makes the string too long is not
// converted, nor one past a symbol.
func TestConcatOfEveryKind(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{}.withNative(native))
		defer r.Close()
		if err := r.SetProp(Obj(r.Global()), r.Intern("collect"), r.NewFunction("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			collectBelow(r, r.heap.CollectMajor)
			return Undefined, nil
		})); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, `
			const bad = [], log = []
			let made = 0
			const object = k => ({ toString() { log.push(k); const s = 'made ' + made++; collect(); return s } })
			const kinds = ['', 'a', '\ud83d', '\ude00', 'é', 'long '.repeat(60), 7, 1023, 1024, -0, 0.1, NaN, 1e21, true, false, null, undefined, 5n, [1, [2]], object]
			const text = a => a === object ? 'made ' + made++ : String(a)
			const receivers = ['', 'x', '\ud83d', 'y'.repeat(300), new String('held'), 12345.5, true]
			for (const s of receivers) for (let n = 0; n <= 10; n++) for (let at = 0; at < kinds.length; at++) {
				const args = Array.from({length: n}, (_, i) => kinds[(at + i * 7) % kinds.length])
				const from = made
				const want = args.reduce((x, a) => x + text(a), String(s))
				made = from
				log.length = 0
				const got = ''.concat.apply(s, args.map((a, i) => a === object ? object(i) : a))
				if (got !== want || got.length !== want.length) bad.push(got + ' for ' + want)
				if (log.join() !== args.map((a, i) => a === object ? i : -1).filter(i => i >= 0).join()) bad.push('order ' + log)
			}
			let long = 'z'
			for (;;) { try { long += long } catch { break } }
			const fails = f => { log.length = 0; try { f(); return 'nothing' } catch (e) { return e.name + ' after ' + log.length } }
			bad.push(fails(() => long.concat(long, object(0))), fails(() => long.concat(object(0), long, 1, object(1))),
				fails(() => 'a'.concat(1, Symbol(), object(0))), fails(() => 'a'.concat(object(0), Symbol(), object(1))))
			bad.join('\n')`))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(v.String()), "RangeError after 0\nRangeError after 1\nTypeError after 0\nTypeError after 1"; got != want {
			t.Errorf("native %v: got %q, want %q", native, got, want)
		}
	}
}
