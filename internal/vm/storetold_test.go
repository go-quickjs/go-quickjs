package vm

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// ownerStore is a store into an object or an array whose barrier has to tell the
// collector of what holds the value, where that is old and the collector is told of it
// neither since nor by the store before.
type ownerStore struct {
	name string
	// made is what make returns: an object whose slot, at, every store goes to.
	made, at string
	// then changes one made, o, before the store, whose site has met none changed so.
	then string
	// elems is that the value lies in the storage of o's elements, which has cards or
	// not, and apart that the values of o's properties have a storage of their own.
	elems, cards, apart bool
	// read is what has the value then, and is "" where the store leaves o as it is.
	read string
}

var ownerStores = []ownerStore{
	{name: "property", made: `{p: 0}`, at: `.p`, read: `o.p`},
	{name: "property among values apart", made: `(() => { const x = {}; for (const k in lots) x[k] = 0; return x })()`, at: `.p30`, apart: true, read: `o.p30`},
	{name: "element", made: `[0, 0, 0, 0]`, at: `[2]`, elems: true, read: `o[2]`},
	{name: "element at an index", made: `[0, 0, 0, 0]`, at: `[two]`, elems: true, read: `o[2]`},
	{name: "element with cards", made: `Array(1100).fill(0)`, at: `[700]`, elems: true, cards: true, read: `o[700]`},
	{name: "element with cards at an index", made: `Array(1100).fill(0)`, at: `[two]`, elems: true, cards: true, read: `o[2]`},
	{name: "hole", made: `[0, , 0, 0]`, at: `[1]`, elems: true, read: `o[1]`},
	{name: "frozen object", made: `{p: 0}`, at: `.p`, then: `Object.freeze(o)`},
	{name: "frozen array", made: `[0, 0, 0, 0]`, at: `[2]`, then: `Object.freeze(o)`},
	{name: "accessor", made: `{p: 0}`, at: `.p`, then: `Object.defineProperty(o, "p", taken)`},
	{name: "accessor among elements", made: `[0, 0, 0, 0]`, at: `[2]`, then: `Object.defineProperty(o, 2, taken)`},
	{name: "hole under an accessor", made: `[0, , 0, 0]`, at: `[1]`,
		then: `Object.setPrototypeOf(o, Object.create(Array.prototype, {1: taken}))`, elems: true},
}

// ownerValues are what is stored, and whether that is a reference, which alone is told of.
var ownerValues = []struct {
	name, src, json string
	ref             bool
}{
	{"an object", `{x: 7}`, `{"v":{"x":7}}`, true},
	{"a string", `"s" + two`, `{"v":"s2"}`, true},
	{"a number", `1.5`, `{"v":1.5}`, false},
	{"true", `true`, `{"v":true}`, false},
	{"undefined", `void 0`, `{}`, false},
}

// ownerState is how what is stored into is as the store comes.
type ownerState struct {
	name              string
	young, told, open bool
}

// run makes the store s of value v in the state st, and fails t where it tells the
// collector of other than it has to, or through no function of native code's where native,
// or where a collection frees what was stored. It reports false where a collection came
// between.
func (st ownerState) run(t *testing.T, native bool, s ownerStore, v, json string, ref bool) bool {
	t.Helper()
	cfg := Config{test: &testConfig{
		heapChecks: &heap.Checks{Remembered: 1, Poison: true, VerifyMinor: true},
		heapSteps:  &heap.StepMode{},
	}}.withNative(native)
	if st.open {
		cfg.test.heapSteps = &heap.StepMode{On: true, Small: true, Every: 1, Objects: 20, Hold: 100}
	}
	r := newTestRuntime(t, cfg)
	defer r.Close()
	// The accessor runs once before the count begins: its function's code is made at the
	// first call, and a record written while MisTell stands is not told of, which the look
	// for what was not told of would find.
	stressRun(t, r, `var o, got = 0, two = 2, lots = {}; for (let i = 0; i < 40; i++) lots["p" + i] = 0;
		var taken = {configurable: true, set(v) { got = v }, get() { return 0 }};
		function make() { return `+s.made+` }
		function step(x, v) { for (let i = 0; i < 3; i++) x`+s.at+` = v }
		for (let i = 0; i < 40; i++) step(make(), i % 3 ? i : lots);
		o = make(); `+s.then+`; if (`+fmt.Sprint(s.read == "")+`) o`+s.at+` = 0`)
	o := globalObject(r, "o")
	owner := heap.Ref(o)
	if s.elems {
		at := uintptr(unsafe.Pointer(&r.objElems(o)[0]))
		owner = r.heap.RefOf(at - heap.ValueArrayHdrSize)
	} else if s.apart && r.head(o).Valn != 255 {
		t.Fatal("the values do not lie apart")
	}
	if !st.young {
		r.heap.CollectMinor()
		r.heap.CollectMinor()
	}
	if st.told {
		r.heap.RememberOwner(owner)
	}
	h := r.heap.Header(owner)
	color, flags, cycles := h.Color(), h.Flags, r.heap.GCCycles()
	if (color == heap.ColorYoung) != st.young || !st.young && (flags&heap.FlagLogged != 0) != st.told || r.heap.MarkOpen() != st.open {
		return false
	}
	if flags&heap.FlagCarded != 0 != s.cards {
		t.Fatalf("the storage has cards: %v", !s.cards)
	}
	times, by := 0, false
	r.heap.MisTell(func(told heap.Ref) heap.Ref {
		if told == owner {
			times++
			by = by || calledByNative()
		}
		return told
	})
	stressRun(t, r, `step(o, `+v+`)`)
	if r.heap.GCCycles() != cycles || h.Color() != color {
		return false
	}
	want := 0
	if ref && s.read != "" && !st.young && !st.told {
		want = 1
	}
	if times != want || by != (native && want != 0) {
		t.Errorf("the collector was told %d times, by native code %v, want %d", times, by, want)
	}
	if l := r.heap.Unremembered(); len(l) != 0 {
		t.Errorf("not told of: %q", l)
	}
	r.heap.MisTell(nil)
	for _, collect := range []func(){func() {}, r.heap.CollectMinor, r.heap.CollectMinor, r.heap.CollectMajor} {
		collect()
		read := s.read
		if read == "" {
			if read = `got`; !strings.Contains(s.then, "taken") {
				read, json = `o`+s.at, `{"v":0}`
			}
		}
		if got := stressRun(t, r, `JSON.stringify({v: `+read+`})`); got != json {
			t.Fatalf("there is %s, want %s", got, json)
		}
	}
	return true
}

// calledByNative reports whether native code has told the collector, of whose telling this
// is called.
func calledByNative() bool {
	pcs := make([]uintptr, 8)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if slices.ContainsFunc(plantedByNative, func(name string) bool { return strings.HasSuffix(f.Function, name) }) {
			return true
		}
		if !more {
			return false
		}
	}
}

// TestStoresTellOfTheirOwner: a store of a reference into an old object, or an old array,
// tells the collector of what holds it, once; and no store tells of one that is young or
// told of already, of a value that is no reference, or where a frozen owner or an accessor
// has nothing stored in it. With a mark in steps open and without, by Go's handlers and
// by the native ones.
func TestStoresTellOfTheirOwner(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		for _, s := range ownerStores {
			for _, st := range []ownerState{
				{name: "young", young: true},
				{name: "old"},
				{name: "old and told of", told: true},
				{name: "old, a mark open", open: true},
				{name: "old and told of, a mark open", told: true, open: true},
			} {
				t.Run(fmt.Sprintf("native %v/%s/%s", native, s.name, st.name), func(t *testing.T) {
					t.Parallel()
					if native && !newTestRuntime(t, Config{test: &testConfig{}}.withNative(true)).runNative {
						t.Skip("no native handlers")
					}
					for _, v := range ownerValues {
						ok := false
						for try := 0; try < 100 && !ok; try++ {
							ok = st.run(t, native, s, v.src, v.json, v.ref)
						}
						if !ok {
							t.Fatalf("%s: never run with no collection between", v.name)
						}
					}
				})
			}
		}
	}
}
