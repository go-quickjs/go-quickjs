package quickjs_test

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// madeWithin are the ways for a host function to have the runtime allocate that come to
// no safepoint of a script's: each makes a value, or a text, of which nothing is kept.
var madeWithin = []struct {
	name  string
	n     int
	bytes int // on Go's heap for each, if that is most of it
	of    func(rt *quickjs.Runtime, o quickjs.Value) error
}{
	{"an object", 600_000, 0, func(rt *quickjs.Runtime, _ quickjs.Value) error { rt.NewObject(); return nil }},
	{"an array", 200_000, 0, func(rt *quickjs.Runtime, _ quickjs.Value) error { _, err := rt.NewArray(1, 2, 3); return err }},
	{"a buffer of 64 KB", 6000, 64 << 10, func(rt *quickjs.Runtime, _ quickjs.Value) error { rt.NewBytes(within64k); return nil }},
	{"a small buffer", 100_000, 0, func(rt *quickjs.Runtime, _ quickjs.Value) error { rt.NewBytes(within64k[:100]); return nil }},
	{"a getter's object", 300_000, 0, func(_ *quickjs.Runtime, o quickjs.Value) error { _, err := o.Get("made"); return err }},
	{"a property's object", 300_000, 0, func(_ *quickjs.Runtime, o quickjs.Value) error { _, err := o.Get("kept"); return err }},
	{"a text written", 300_000, 0, func(_ *quickjs.Runtime, o quickjs.Value) error { return o.Set("text", withinText) }},
	{"a map converted", 60_000, 0, func(rt *quickjs.Runtime, _ quickjs.Value) error {
		_, err := rt.Encode(map[string]any{"a": 1, "b": []int{1, 2, 3}})
		return err
	}},
	{"an error's object", 30_000, 0, func(rt *quickjs.Runtime, _ quickjs.Value) error { _ = rt.ThrowTypeError("no"); return nil }},
}

var within64k, withinText = make([]byte, 64<<10), strings.Repeat("text ", 20)

// TestWithinOneCallIsCollected: what a host function makes and drops within one call of a
// script's is collected while the call goes on, as it is where each is made by a call of
// its own: neither heap grows with how many there are.
//
// A large buffer, on Go's heap, goes by a cycle of Go's that finds the value dropped, a
// collection here, and a second cycle. How much is made meanwhile is by how late each of
// them comes, several times as much on a machine whose processors others have. So what is
// left of those is judged after cycles that the test has run, twice within the call, and
// what there was between them only for whether any of it went.
func TestWithinOneCallIsCollected(t *testing.T) {
	// Serial: Go's collections, and its heap's size
	for _, tc := range madeWithin {
		t.Run(tc.name, func(t *testing.T) {
			// Serial: Go's collections, and its heap's size
			rt := quickjs.New()
			defer rt.Close()
			o := evalIn(t, rt, `({ get made() { return { a: 1 } }, kept: { b: 2 }, text: '' })`)
			h := apitest.Heap(rt)
			var most, mostGo uint64
			before := h.MemoryStats()
			var began runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&began)
			goMore := func() uint64 {
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				return m.HeapAlloc - min(m.HeapAlloc, began.HeapAlloc)
			}
			const mostLeft = 24 << 20
			var left []uint64 // of Go's heap, after cycles
			rt.Set("make", func() error {
				for i := range tc.n {
					if err := tc.of(rt, o); err != nil {
						return err
					}
					if i%(tc.n/30) == 0 {
						most, mostGo = max(most, h.MemoryStats().CommittedHeapBytes), max(mostGo, goMore())
					}
					if tc.bytes != 0 && (i == tc.n/2 || i == tc.n-1) {
						// Three do where nothing is under way as the first is asked for. A
						// mark in steps that is may keep what died since it began, and is
						// made again.
						for range 10 {
							for had := gopace.Passed(); gopace.Passed() == had; {
								runtime.GC()
								runtime.Gosched() // for the goroutine that counts it
							}
							if goMore() <= mostLeft {
								break
							}
							if err := tc.of(rt, o); err != nil {
								return err
							}
						}
						left = append(left, goMore())
					}
				}
				return nil
			})
			during := uint64(0)
			rt.Set("note", func() { during = h.MemoryStats().MinorGCs + h.MemoryStats().MajorGCs })
			evalIn(t, rt, `make(); note(); 1`)
			if n := during - before.MinorGCs - before.MajorGCs; n == 0 {
				t.Error("no collection was made within the call")
			}
			t.Logf("%d KB of the engine's heap committed, %d KB of Go's more, %d bytes after its cycles", most>>10, mostGo>>10, left)
			if most > 24<<20 {
				t.Errorf("the engine's heap came to %d MB", most>>20)
			}
			for _, l := range left {
				if l > mostLeft {
					t.Errorf("%d MB more on Go's heap after its cycles within the call, of %d made", l>>20, tc.n*tc.bytes>>20)
				}
			}
			if limit := uint64(max(48<<20, tc.n*tc.bytes/2)); mostGo > limit {
				t.Errorf("Go's heap came to %d MB more, of %d made", mostGo>>20, tc.n*tc.bytes>>20)
			}
			if s, err := o.Get("kept"); err != nil || !s.IsObject() {
				t.Errorf("the object's property is %v, %v", s, err)
			}
		})
	}
}

// TestLimitWithinOneCall: a host function that keeps what it makes goes past the limit of
// memory within one call. What makes a value there has no error to give, and gives the
// value; the limit is told as the script's outermost call ends, with the JIT and without.
func TestLimitWithinOneCall(t *testing.T) {
	t.Parallel()
	limit, values := apitest.Fewer(8<<20, 1<<20), apitest.Fewer(300_000, 60_000)
	for _, opts := range [][]quickjs.Option{nil, {quickjs.WithJIT()}} {
		rt := quickjs.New(append(opts, quickjs.WithMemoryLimit(int64(limit)))...)
		defer rt.Close()
		apitest.CollectSeldom(rt, 5000)
		var kept []quickjs.Value
		rt.Set("make", func() (int, error) {
			for i := range values {
				v := rt.NewObject()
				if !v.IsObject() {
					return 0, fmt.Errorf("value %d is %v", i, v)
				}
				kept = append(kept, v)
			}
			return len(kept), nil
		})
		ran := false
		rt.Set("after", func() { ran = true })
		_, err := rt.Eval(`let n; for (let i = 0; i < 3; i++) n = make(); try { for (let i = 0; i < 1e6; i++) n += i } catch { } after(); n`)
		if !errors.Is(err, quickjs.ErrMemoryLimit) {
			t.Errorf("JIT %t: the script ends with %v, %d values kept, want the limit's error", opts != nil, err, len(kept))
		}
		if ran {
			t.Errorf("JIT %t: the script went on past its limit", opts != nil)
		}
		runtime.KeepAlive(kept)
	}
}

// TestCallbacksMayMakeValues: wherever the runtime calls code of the host's, the code may
// make values, and drop them, each of which has all that is dead overwritten; what the
// runtime holds there meanwhile is right after, and the script goes on.
func TestCallbacksMayMakeValues(t *testing.T) {
	t.Parallel()
	for _, c := range callbacks {
		if c.of == "Runtime.SetClock" || c.of == "Runtime.SetClock, for Temporal" || c.of == "Runtime.SetRandomSource" {
			continue // which call nothing of the runtime's
		}
		t.Run(c.of, func(t *testing.T) {
			t.Parallel()
			rt := newStressedQuiet(t, quickjs.WithSourceMaps(func(string, string) ([]byte, string, error) { return nil, "", errors.New("no map") }))
			called, ran := 0, false
			rt.Set("on", func() { ran = true })
			cb := func() {
				called++
				makeSome(t, rt)
			}
			var err error
			if c.direct != nil {
				err = c.direct(rt, cb)
			} else {
				if c.install != nil {
					if err := c.install(rt, cb); err != nil {
						t.Fatal(err)
					}
				}
				_, err = rt.Eval(c.src)
				if err == nil {
					err = rt.RunJobs()
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.of != "WithSourceMaps" && called == 0 {
				t.Error("the host's code was not called")
			}
			if !ran && !strings.HasPrefix(c.of, "CloneCodec.Revive") && !strings.HasPrefix(c.of, "AsyncWork") {
				t.Error("the script did not go on")
			}
		})
	}
}

// makeSome makes values of several kinds and drops them.
func makeSome(t *testing.T, rt *quickjs.Runtime) {
	for i := range 4 {
		o := rt.NewObject()
		if err := o.Set("text", fmt.Sprint("text ", i)); err != nil {
			t.Error(err)
		}
		if a, err := rt.NewArray(o, i, "b"); err != nil {
			t.Error(err)
		} else if v, err := a.Index(0); err != nil {
			t.Error(err)
		} else if s, err := v.Get("text"); err != nil || s.String() != fmt.Sprint("text ", i) {
			t.Errorf("the text is %v, %v", s, err)
		}
		rt.NewBytes(within64k[:300])
	}
}

// newStressedQuiet is newStressed without its functions, for parallel tests.
func newStressedQuiet(t *testing.T, opts ...quickjs.Option) *quickjs.Runtime {
	rt := quickjs.New(opts...)
	t.Cleanup(func() { rt.Close() })
	apitest.Heap(rt).SetChecks(heap.Checks{Stress: heap.StressMajor, Every: 1, Poison: true})
	return rt
}

// TestHostFunctionUnderBuiltins: a host function is what a built-in, an operator or a
// caller in any tier calls back, and makes values that it drops; each has what is dead
// overwritten. The program's result is that of a script's function in its place.
func TestHostFunctionUnderBuiltins(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`Array.from({ length: 12 }, (_, i) => ({ k: (i * 7) % 12, s: 'v' + i })).sort((a, b) => (f(), a.k - b.k)).map(x => x.s).join()`,
		`Array.from({ length: 12 }, (_, i) => 's' + i).toSorted((a, b) => (f(), a < b ? 1 : -1)).join()`,
		`Array.from({ length: 9 }, (_, i) => (f(), { i, s: 'x' + i })).map(o => (f(), [o.s, { o }])).filter(a => (f(), a[1].o.i % 2)).flatMap(a => (f(), [a[0], a[1].o.s])).join()`,
		`Array.from({ length: 9 }, (_, i) => 'y' + i).reduce((a, x) => (f(), { a, x }), null).x`,
		`'a1b2c3d4'.replace(/([a-z])(\d)/g, (m, a, b) => (f(), b + a + m)) + 'xyz'.replaceAll('y', () => (f(), 'long text ' + 1))`,
		`JSON.stringify(JSON.parse('{"a":[1,{"b":"text"},3],"c":{"d":[{"e":"f"}]}}', function (k, v) { f(); return typeof v === 'number' ? { v } : v }))`,
		`JSON.stringify({ a: { toJSON() { f(); return { x: 'made ' + 1 } } }, b: [1, { get c() { f(); return 'got ' + 2 } }] }, (k, v) => (f(), v))`,
		`String(Object.entries(Object.groupBy(Array.from({ length: 9 }, (_, i) => 'g' + i), s => (f(), 'k' + s.charCodeAt(1) % 3))))`,
		`[...new Map(Map.groupBy(Array.from({ length: 9 }, (_, i) => ({ i })), o => (f(), 'k' + o.i % 3)))].map(([k, v]) => k + v.map(o => o.i)).join()`,
		`{ const p = new Proxy({ a: 'x' + 1 }, { get(t, k) { f(); return { v: t[k] + '!' } }, has() { f(); return true }, ownKeys() { f(); return ['a', 'b' + 1] }, getOwnPropertyDescriptor() { f(); return { value: 'd' + 1, enumerable: true, configurable: true } } }); p.a.v + ('q' in p) + Object.keys(p) + JSON.stringify(Object.assign({}, p)) }`,
		`{ const o = { [Symbol.toPrimitive](h) { f(); return h === 'number' ? 7 : 'prim ' + h } }; o + '' + (+o) + ` + "`${o}`" + ` + (o < 9) + [1, 2, 3].at(o - 7) }`,
		`{ const it = { *[Symbol.iterator]() { for (let i = 0; i < 6; i++) { f(); yield { i, t: 't' + i } } } }; const [a, b, ...c] = it; a.t + b.t + c.map(o => o.t) + [...it].length + new Set(it).size + Math.max(...Array.from(it, o => (f(), o.i))) }`,
		`{ class A { constructor(x) { f(); this.x = { x } } get y() { f(); return [this.x] } static s = (f(), 'static ' + 1) } class B extends A { z = (f(), 'field ' + 2); constructor(...a) { super(...a); f() } } const b = new B('arg ' + 1, f()); b.x.x + b.y[0].x + b.z + B.s }`,
		`{ let s = ''; for (let i = 0; i < 200; i++) { const o = { i, t: 'loop ' + i }; f(o, i, 'more ' + i); s = o.t } s }`,
		`{ const g = (a, b) => { f(); return [a, b, 'r' + a] }; let s; for (let i = 0; i < 200; i++) s = g({ i }, 'b' + i); s[0].i + s[1] + s[2] }`,
		`{ const b = f.bind(null, 'x' + 1), r = []; for (let i = 0; i < 5; i++) { b(i); r.push(Reflect.apply(f, null, ['t' + i]) ?? 'u' + i, f.call({ i }, i) ?? i) } r.join() }`,
		`{ try { try { throw { e: 'thrown ' + 1 } } finally { f() } } catch (e) { f(); e.e } }`,
		`{ let u = ''; label: for (const k in { a: 1, b: 2, c: 3 }) { f(); u += k + 'v' } u + ` + "((s, ...v) => (f(), s.raw.join('|') + v))`a${{}}b${'t' + 1}c`" + ` }`,
		`new Date({ valueOf() { f(); return 86400000 } }).toISOString() + BigInt({ valueOf() { f(); return 12345678901234567890n } }) + 'x'.padStart({ valueOf() { f(); return 9 } }, 'ab' + 1)`,
		`{ const a = new Uint8Array(20).map((_, i) => (f(), 20 - i)); a.sort((x, y) => (f(), x - y)); a.join() + Array.from(a.subarray(2, 5), x => (f(), { x })).map(o => o.x) }`,
		`'aXbXc'.split({ [Symbol.split](s) { f(); return [s + 1, { s }] } })[1].s + /(?<n>b)/[Symbol.replace]('abc', (...a) => (f(), a.at(-1).n + 'g' + 1))`,
	} {
		for _, opts := range [][]quickjs.Option{nil, {quickjs.WithJIT()}} {
			if opts != nil && vm.HostJITEnabled == nil {
				continue // the same code again: this build has no JIT
			}
			n := 3
			if opts != nil {
				n = 10 // for code to be compiled, and run
			}
			run := func(rt *quickjs.Runtime) string {
				var got string
				for range n {
					v, err := rt.Eval(src)
					if err != nil {
						return "error: " + err.Error()
					}
					got = v.String()
				}
				return got
			}
			want := quickjs.New(opts...)
			evalIn(t, want, `globalThis.f = () => {}`)
			rt := newStressedQuiet(t, opts...)
			if err := rt.Set("f", func(args ...quickjs.Value) {
				if len(args) > 1 && !args[0].IsObject() && !args[0].IsString() {
					t.Errorf("%s: an argument is %v", src, args[0])
				}
				makeSome(t, rt)
			}); err != nil {
				t.Fatal(err)
			}
			if got, w := run(rt), run(want); got != w || strings.HasPrefix(w, "error") {
				t.Errorf("%s\nJIT %t: %q, want %q", src, opts != nil, got, w)
			}
			want.Close()
		}
	}
}

// TestMarkEndsWithinOneCall: a mark in steps that is opened while a host function makes
// values within one call goes on as each ends, and is ended there, in steps. The test asks
// for the mark. None need be due in the call: one is once the heap is three times what the
// last major collection left, and where that one fell, early among the objects made before
// the call or after them all, decides whether the call comes to so much.
//
// How many objects it takes goes by the machine: a step ends by time, and marks what it can.
// So the function makes objects until the mark has ended, and the heap is held to what it
// may come to by then. Once it has grown by half, or by 32 MB where that is more, the minor
// collection that finds it so ends the mark at once. To that comes what is made between two
// minor collections, a nursery's worth at the most.
func TestMarkEndsWithinOneCall(t *testing.T) {
	// Serial: Go's heap: where it grows by half, a mark's rest is done at once.
	rt := quickjs.New()
	defer rt.Close()
	h := apitest.Heap(rt)
	h.SetChecks(heap.Checks{})                       // which collect for themselves, and open no mark
	h.SetSteps(heap.StepMode{On: true, Small: true}) // however fast a stroke is
	evalIn(t, rt, `globalThis.live = Array.from({ length: 300000 }, (_, i) => ({ i, o: { i } })); 1`)
	h.CollectMajor() // after which no mark is open
	inUse := func() uint64 {
		s := h.MemoryStats()
		return s.OccupiedLineBytes + s.LargeObjectBytes + s.GoExternalBytes + s.RecordBytes
	}
	const nursery = 4 << 20
	var began, ended heap.StepStats
	var from, most, bound uint64
	made := 0
	rt.Set("make", func() {
		began, from = h.Steps(), inUse()
		bound = from + max(from/2, 32<<20) + nursery
		h.RequestMark()
		kept := make([]quickjs.Value, 20_000)
		// Where no mark is open the heap need not grow so far: the count ends it then.
		for ended = began; ended.Finished == began.Finished && most <= bound && made < 6_000_000; made++ {
			kept[made%len(kept)] = rt.NewObject()
			if made%1000 == 0 {
				ended, most = h.Steps(), max(most, inUse())
			}
		}
	})
	evalIn(t, rt, `make(); if (live[299999].o.i !== 299999) throw 1; 1`)
	opened, finished, steps := ended.Opened-began.Opened, ended.Finished-began.Finished, ended.Steps-began.Steps
	hurried := ended.Hurried - began.Hurried
	t.Logf("%d marks opened, %d ended, %d of them at once, in %d steps, over %d objects; %d bytes in use, and %d at the most", opened, finished, hurried, steps, made, from, most)
	if most > bound {
		t.Errorf("the heap has come from %d bytes to %d, past the %d by which the mark was to be ended", from, most, bound)
	}
	if opened != 1 || finished != 1 || steps < 4 {
		t.Errorf("%d marks were opened within the call, %d ended, in %d steps", opened, finished, steps)
	}
	// Where every pointer is checked a step marks a small part of what it does else, and the
	// heap may come to where the mark is ended at once.
	if hurried != 0 && !checksPointers() {
		t.Errorf("the mark was ended at once, after %d steps", steps)
	}
}
