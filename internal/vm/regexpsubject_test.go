package vm

import (
	"math/rand/v2"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// An ASCII string matched against a pattern -- by each method that takes
// one -- is matched by its bytes and is not given code units, which would be
// twice its bytes for as long as it lived; one that is not ASCII is.
func TestRegExpASCIISubjectKeepsNoUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var names = ["exec", "test", "match", "matchAll", "search", "split", "replace", "replaceFn", "replace$", "sticky"]
		var subjects = names.map(n => n + " subject " + "x".repeat(40)), wide = "wide é subject"
		var fns = [s => /s(u)b/.exec(s), s => /sub/g.test(s), s => s.match(/\w+/g), s => [...s.matchAll(/b/g)],
			s => s.search(/ject/), s => s.split(/ /), s => s.replace(/s/g, "t"), s => s.replace(/s/g, m => m),
			s => s.replace(/(s)/g, "$1$1"), s => /x+/y.exec(s)]
		subjects.forEach((s, i) => fns[i](s)); /é/.test(wide)`)); err != nil {
		t.Fatal(err)
	}
	get := func(name string) Value { return r.objGetOwn(r.global, r.atoms.intern(name)).value() }
	subjects := get("subjects").Object()
	for i, v := range r.objElems(subjects) {
		if s := v.String(); r.strUnits(s) != nil {
			t.Errorf("subject %d, %q: given code units", i, r.strGo(s))
		}
	}
	if r.strUnits(get("wide").String()) == nil {
		t.Error("a subject not ASCII was matched without its code units")
	}
}

// TestSubjectCut: a piece cut from a subject is the string its substring is, flags and
// all, from wherever the last was cut: of text of every width, of pairs of surrogates
// and of halves of them, at every place of a short subject.
func TestSubjectCut(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	rng := rand.New(rand.NewPCG(1, 2))
	kinds := [][]uint16{{'a'}, {'b', ' '}, {0xE9}, {0x7FF}, {0x800}, {0x6771, 0x4EAC}, {0xFFFF}, {0xD83D, 0xDE00}, {0xD83D}, {0xDE00}}
	for n := range 200 {
		var units []uint16
		for range 1 + rng.IntN(24) {
			units = append(units, kinds[rng.IntN(1+n%len(kinds))]...)
		}
		s := r.newString(wtf8.FromUTF16(units))
		var j subject
		j.read(r, s)
		for range 60 {
			i := rng.IntN(len(units) + 1)
			k := i + rng.IntN(len(units)+1-i)
			got, want := j.cut(r, i, k), r.strSubstring(s, i, k)
			gn, gb, gf := r.heap.StringMeta(heap.Ref(got))
			wn, wb, wf := r.heap.StringMeta(heap.Ref(want))
			if r.strGo(got) != r.strGo(want) || gn != wn || gb != wb || gf != wf {
				t.Fatalf("%x cut at %d and %d: %q, %d units, flags %x; want %q, %d, %x", units, i, k, r.strGo(got), gn, gf, r.strGo(want), wn, wf)
			}
		}
	}
}
