//go:build amd64 || arm64

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// cardStore is a storage with cards that stores of a function go into.
type cardStore struct {
	name string
	// made makes the storage, of n slots, and target is a store's left side for
	// slot %d.
	made, target string
	// values is the storage.
	values func(r *Runtime) []Value
}

const cardSlots = 1100

var cardStores = []cardStore{
	{"array", fmt.Sprintf(`var o = Array(%d).fill(0)`, cardSlots), `o[%d]`, func(r *Runtime) []Value {
		return r.objElems(r.objGetOwn(r.global, r.atoms.intern("o")).value().Object())
	}},
	{"object", fmt.Sprintf(`var o = {}; for (let i = 0; i < %d; i++) o["p" + i] = 0`, cardSlots), `o.p%d`, func(r *Runtime) []Value {
		return r.objVals(r.objGetOwn(r.global, r.atoms.intern("o")).value().Object())
	}},
	{"global object", fmt.Sprintf(`for (let i = 0; i < %d; i++) globalThis["p" + i] = 0`, cardSlots), `p%d`, func(r *Runtime) []Value {
		return r.objVals(r.global)
	}},
	// By the handler of a property's store, which the object above, a table of
	// its own keys, is not stored into by.
	{"global object's property", fmt.Sprintf(`for (let i = 0; i < %d; i++) globalThis["p" + i] = 0; var o = globalThis`, cardSlots), `o.p%d`, func(r *Runtime) []Value {
		return r.objVals(r.global)
	}},
}

// cardTier is what runs the stores. told is how many calls of Go they come to
// where the collector is not told of their storage yet: 0 where Go makes them.
type cardTier struct {
	name string
	cfg  func() Config
	told int64
}

// cardTiers are what makes the stores: the first is what the others are held to.
var cardTiers = []cardTier{
	{"Go's handlers", func() Config { return Config{test: &testConfig{}}.withNative(false) }, 0},
	{"native handlers", func() Config { return Config{test: &testConfig{}}.withNative(true) }, 1},
}

// cardsOf are the flags and the card bytes of the storage that vs is the
// start of, and whether it is young.
func cardsOf(t *testing.T, vs []Value) (flags uint8, cards []byte, young bool) {
	t.Helper()
	p := unsafe.Pointer(&vs[0])
	h := (*heap.ValueArrayHeader)(unsafe.Add(p, -heap.ValueArrayHdrSize))
	if !h.IsCarded() || h.AllocCap < cardSlots {
		t.Fatalf("a storage of %d slots, with cards %v", h.AllocCap, h.IsCarded())
	}
	at := (*byte)(unsafe.Add(p, uintptr(h.AllocCap)*heap.ValueSize))
	return h.Flags, slices.Clone(unsafe.Slice(at, (h.AllocCap+8*heap.CardSlots-1)/(8*heap.CardSlots))), h.Color() == heap.ColorYoung
}

// cardState is how a storage is as the stores begin: young, or old and told of
// to the collector or not, and with a mark in steps open. grown is of an array
// that was old and told of, and then outgrew its storage: the one it has now is
// young, with cards of its own. holder is that the collector is told of the object
// whose values these are, and not of them.
type cardState struct {
	name                              string
	young, told, steps, grown, holder bool
}

// cardMarks is what stores did: whether the collector is told of the storage,
// the cards that are marked, and how many calls of Go they were.
type cardMarks struct {
	told  bool
	cards []byte
	calls int64
}

// run makes the storage s and has tier store an object in its slots at, three
// times each, and collects. It reports false where a collection came between.
func (st cardState) run(t *testing.T, tier cardTier, s cardStore, at []int) (m cardMarks, ok bool) {
	t.Helper()
	cfg := tier.cfg()
	counters := new(nativeCounters)
	cfg.test.counters = counters
	cfg.test.heapChecks = &heap.Checks{Remembered: 1, Poison: true, VerifyMinor: true}
	cfg.test.heapSteps = &heap.StepMode{}
	if st.steps {
		cfg.test.heapSteps = &heap.StepMode{On: true, Small: true, Every: 1, Objects: 20, Hold: 100}
	}
	r := newTestRuntime(t, cfg)
	defer r.Close()
	var body strings.Builder
	for _, slot := range at {
		fmt.Fprintf(&body, s.target+" = v; ", slot)
	}
	// The sites learn on numbers, which mark nothing.
	stressRun(t, r, s.made+`; function step(v) { for (let i = 0; i < 3; i++) { `+body.String()+`} }
		function first(v) { `+fmt.Sprintf(s.target, 600)+` = v }
		for (let i = 0; i < 40; i++) { step(i); first(i) }`)
	if !st.young || st.grown {
		r.heap.CollectMinor()
		r.heap.CollectMinor()
	}
	if st.told || st.grown {
		stressRun(t, r, `first({x: 1})`)
	}
	if st.grown {
		stressRun(t, r, `while (o.length < 3000) o.push(0)`)
	}
	if st.holder {
		r.heap.RememberOwner(heap.Ref(globalObject(r, "o")))
	}
	flags, _, young := cardsOf(t, s.values(r))
	if young != st.young || !young && (flags&heap.FlagLogged != 0) != st.told || r.heap.MarkOpen() != st.steps {
		return m, false
	}
	color, before := flags&heap.ColorMask, r.heap.GCCycles()
	counters.cards = 0
	stressRun(t, r, `step({x: 7})`)
	m.calls = counters.cards
	flags, m.cards, _ = cardsOf(t, s.values(r))
	m.told = flags&heap.FlagLogged != 0
	if flags&heap.ColorMask != color || r.heap.GCCycles() != before {
		return m, false
	}
	if l := r.heap.Unremembered(); len(l) != 0 {
		t.Errorf("%s: not told of: %q", tier.name, l)
	}
	r.heap.CollectMinor()
	r.heap.CollectMinor()
	for _, slot := range at {
		if got := stressRun(t, r, `String(`+fmt.Sprintf(s.target, slot)+`.x)`); got != "7" {
			t.Errorf("%s: slot %d has %s after a collection, want 7", tier.name, slot, got)
		}
	}
	return m, true
}

// TestNativeStoresMarkCards: a store of a reference into a storage with cards
// marks what Go's barrier does, whoever makes it, whatever the storage's age,
// told of or not and with a mark in steps open; calls Go for the first store
// alone; and leaves nothing that a collection does not find.
func TestNativeStoresMarkCards(t *testing.T) {
	t.Parallel()
	const card = heap.CardSlots
	slots := map[string][]int{
		"the first":              {0},
		"the last":               {cardSlots - 1},
		"a card's last":          {card - 1},
		"a card's first":         {card},
		"both sides of a border": {card - 1, card},
		"a byte's border":        {8*card - 1, 8 * card},
		"two cards":              {3 * card, 11*card + 5},
		"one twice":              {700, 700},
	}
	states := []cardState{
		{name: "young", young: true},
		{name: "old"},
		{name: "old and told of", told: true},
		{name: "old, told of and grown", young: true, grown: true},
		{name: "old, its object told of", holder: true},
		{name: "old, a mark open", steps: true},
		{name: "old and told of, a mark open", told: true, steps: true},
	}
	for _, s := range cardStores {
		for _, st := range states {
			if st.grown && s.name != "array" || st.holder && (s.name == "array" || s.name == "global object") {
				continue
			}
			for where, at := range slots {
				t.Run(fmt.Sprintf("%s/%s/%s", s.name, st.name, where), func(t *testing.T) {
					t.Parallel()
					var want cardMarks
					for i, tier := range cardTiers {
						if i > 0 && !newTestRuntime(t, tier.cfg()).runNative {
							t.Skip("no native handlers")
						}
						var got cardMarks
						ok := false
						for try := 0; try < 100 && !ok; try++ {
							// Again where a collection of its own came between.
							got, ok = st.run(t, tier, s, at)
						}
						if !ok {
							t.Fatalf("%s: never run with no collection between", tier.name)
						}
						if i == 0 {
							want = got
							if st.young != !slices.ContainsFunc(got.cards, func(b byte) bool { return b != 0 }) {
								t.Errorf("Go marks %x", got.cards)
							}
						} else if got.told != want.told || !slices.Equal(got.cards, want.cards) {
							t.Errorf("%s: told of %v and cards %x, want Go's %v and %x", tier.name, got.told, got.cards, want.told, want.cards)
						}
						calls := tier.told
						if st.young || st.told {
							calls = 0
						}
						if got.calls != calls {
							t.Errorf("%s: %d calls of Go, want %d", tier.name, got.calls, calls)
						}
					}
				})
			}
		}
	}
}
