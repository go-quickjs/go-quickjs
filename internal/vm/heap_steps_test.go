package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// markInStepsSrcs are scripts that write into what a mark in steps has been
// through, each in a way of its own: run(n) is n rounds, and gives what they come
// to.
var markInStepsSrcs = map[string]string{
	// Names, numbers and symbols that are keys from while a mark is open on, and
	// some that nothing had any more, whose atom may still be there.
	"keys": `const held = []; let live = {};
function run(n) { let s = '';
  for (let i = 0; i < n; i++) {
    const o = held[i % 50] || (held[i % 50] = {});
    o['a key of round ' + (i % 170)] = i; o[4294967296 + i % 90] = i; o[Symbol('s' + i)] = {i};
    if (i % 7 === 0) live = {['only ' + (i % 13)]: [i]};
    if (i % 60 === 59) { held[i % 50] = {last: Object.keys(o).length}; s = Object.keys(live) + live[Object.keys(live)[0]] }
  }
  for (const o of held) { const y = Object.getOwnPropertySymbols(o); s += Object.keys(o).join() + y.length + (y.length ? y[0].description + o[y[0]].i : '') }
  return s }`,
	// An object's store of properties, which grows and is replaced.
	"stores": `const held = Array.from({length: 60}, () => ({}));
function run(n) { let s = 0;
  for (let i = 0; i < n; i++) { const o = held[i % 60]; o['p' + (i % 37)] = {v: i}; if (i % 11 === 0) delete o['p' + (i % 5)] }
  for (const o of held) for (const k in o) s += o[k].v;
  return s }`,
	// Elements, of an array longer than a step scans at once too.
	"elements": `const long = new Array(9000).fill(null), few = [];
function run(n) { let s = 0;
  for (let i = 0; i < n; i++) { long[(i * 7919) % 9000] = [i]; few.push({i}); if (few.length > 300) few.splice(3, 280) }
  for (const e of long) if (e) s += e[0];
  for (const e of few) s += e.i;
  return s }`,
	// What closures close over, and what generators at rest have saved.
	"frames": `const gens = []; function* gen(k) { let o = {k}; for (;;) { const q = [o.k]; o = {k: o.k + 1}; yield q } }
function counter() { let o = {n: 0}; return () => (o = {n: o.n + 1}).n }
const cs = Array.from({length: 40}, counter);
function run(n) { let s = 0;
  for (let i = 0; i < n; i++) { const g = gens[i % 40] || (gens[i % 40] = gen(i)); s += g.next().value[0] + cs[i % 40](); if (i % 97 === 0) gens[i % 40] = gen(i) }
  return s }`,
	// The collections, weak ones too, a key of which is written before its value
	// has any other holder.
	"collections": `const m = new Map, w = new WeakMap, keys = []; const set = new Set;
function run(n) { let s = 0;
  for (let i = 0; i < n; i++) { const k = keys[i % 80] || (keys[i % 80] = {}); w.set(k, {i, k}); m.set('m' + (i % 120), {i}); set.add(k); if (i % 31 === 0) { set.delete(k); keys[i % 80] = {} } }
  for (const k of keys) { const e = w.get(k); if (e) s += e.i + (e.k === k) } for (const [, e] of m) s += e.i;
  return s + set.size }`,
	// The cursors of for...in, which the runtime uses again and again, and of
	// for...of: what a loop walks is written into one with no barrier.
	"cursors": `const held = [];
function walk(o, d) { let s = 0; for (const k in o) { s += k.length + o[k]; if (d) s += walk(held[o[k] % 23], d - 1); if (s & 1) o = {} } return s }
function run(n) { let s = 0;
  for (let i = 0; i < n; i++) { const o = {['c' + i % 60]: i, b: 1}; o['d' + i % 41] = 2; held[i % 23] = o; s += walk(o, i % 3); for (const v of [o, held]) s += v.b | 0 }
  return s }`,
	// Code made meanwhile, with its functions' literals and sites.
	"code": `const fns = [];
function make(i) { return i % 2 ? function (a) { const o = {['q' + i]: [a, 'x' + i]}; return () => o['q' + i][0] + /z(a)/.source.length } : a => () => class { static n = a + i; m() { return a } } }
function run(n) { let s = 0;
  for (let i = 0; i < n; i++) { fns[i % 90] = make(i)(i); for (let j = 0; j < 3 && j < fns.length; j++) { const f = fns[j](); s += typeof f === 'number' ? f : f.n + new f().m() } }
  return s }`,
	// What is old and not marked yet, and goes to a new object that alone has it
	// then, more of it than one collection's table tells apart (stepMark.told).
	"moved": `const tree = Array.from({length: 4000}, (_, i) => ({v: {n: i, next: {n: i}}})), has = [];
function run(n) { let s = 0;
  for (let i = 0; i < n; i++) {
    const from = tree[(i * 1567) % 4000], c = from.v, k = i % 1500, was = has[k];
    from.v = null;
    has[k] = {from, one: {c}, two: c && [c.next]};
    if (c) c.next = {n: i};
    if (was) was.from.v = was.one.c || {n: i, next: was.two};
  }
  for (const h of has) s += (h.one.c ? h.one.c.n + (h.one.c.next || {n: 1}).n : 1) + (h.two && h.two[0] ? h.two[0].n : 3);
  for (const t of tree) if (t.v) s += t.v.n + (t.v.next && t.v.next[0] || {n: 2}).n;
  return s }`,
	// What a built-in function has on Go's stack alone while it calls the script,
	// for longer than a mark lasts.
	"held by Go": `function run(n) { n >>= 2;
  const make = i => { let o = {i}; for (let j = 0; j < 6; j++) o = {i, o: j % 3 ? o : null, a: [j]}; return o };
  const all = Array.from({length: n}, (_, i) => make(i)).map((o, i) => [o, make(i)]).filter(e => make(e[0].i).i % 3);
  return JSON.stringify(all.reduce((a, e) => a.concat([e[0].i + e[1].o.a[0]]).slice(-9), []), (k, v) => (make(1), v)) }`,
}

// TestMarkInSteps runs each script with a mark in steps held open over most of
// it, a few objects a step, beside a runtime whose major collections mark at a
// stroke: the results agree, and the heap finds nothing the steps have lost
// (heap's checkStep and checkSteps, and VerifyHeap).
//
// Of package vm's tests it alone sees a fault in how a heap that lists no objects
// goes through what a minor collection keeps meanwhile (drainPromoted): none of the
// others found any of five put there, in whatever way CI runs them. So its scripts
// are not to do less: "moved" has more than stepMark.told tells apart go from old
// to new between two collections.
func TestMarkInSteps(t *testing.T) {
	t.Parallel()
	for name, src := range markInStepsSrcs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// made is a runtime that has run the script, with run to be called.
			made := func(steps heap.StepMode) (*Runtime, func() string) {
				checks := heapChecksDefault
				checks.Poison, checks.Stress, checks.Every = true, heap.StressMinor, 25
				if steps.Nursery != 0 {
					checks = heap.Checks{VerifyHeap: true}
				}
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &checks, heapSteps: &steps}})
				noGoCycles(t, r)
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				return r, func() string {
					v, err := r.Run(compileForTest(t, "run(2000)"))
					if err != nil {
						t.Fatalf("%+v: %v", steps, err)
					}
					return r.toGoString(t, v)
				}
			}
			_, stroke := made(heap.StepMode{})
			var want []string
			for _, c := range []struct {
				name  string
				steps heap.StepMode
			}{
				{"few", heap.StepMode{On: true, Every: 1, Objects: 300, Hold: 5}},
				{"many", heap.StepMode{On: true, Every: 2, Objects: 3000, Hold: 3}},
				// A heap that knows its objects one by one goes through what a minor
				// collection keeps in a way of its own (drainPromoted). This one
				// does not, and is looked through after each collection instead. Its
				// steps are of so many objects that a mark of what "keys" makes, ever
				// more, ends within some ten collections: each looks at all there is.
				{"unlisted", heap.StepMode{On: true, Every: 1, Objects: 3000, Hold: 4, Nursery: 64}},
			} {
				r, run := made(c.steps)
				// How many marks end in a run goes by the calls and jumps the
				// CPU's handlers leave to Go, whose polls collect.
				enough := func() bool { s := r.heap.Steps(); return s.Finished >= 5 && s.Steps >= 2*s.Opened }
				for i := 0; i < 4 || !enough(); i++ {
					// One with nothing forced collects by what a run allocates.
					if i == 40 && c.steps.Nursery == 0 || i == 200 {
						t.Fatalf("%s: %+v: too few steps to say anything", c.name, r.heap.Steps())
					}
					if i == len(want) {
						want = append(want, stroke())
					}
					if got := run(); got != want[i] {
						t.Fatalf("%s, run %d: %.200s, not %.200s as at a stroke", c.name, i, got, want[i])
					}
				}
			}
		})
	}
}

// TestProcessMarksInSteps is for the lane that has every runtime hold marks open
// (QJS_GC_STEPS=every=N...): a runtime made as the other tests' does.
func TestProcessMarksInSteps(t *testing.T) {
	t.Parallel()
	if heapSteps.Every == 0 {
		t.Skip("no marks held open in this process")
	}
	r := newTestRuntime(t, Config{})
	if _, err := r.Run(compileForTest(t, markInStepsSrcs["stores"]+"; for (let i = 0; i < 50; i++) run(3000)")); err != nil {
		t.Fatal(err)
	}
	if s := r.heap.Steps(); s.Finished == 0 || s.Steps <= s.Opened {
		t.Errorf("%+v: no marks held open", s)
	}
}

// The source of a regular expression that a pattern keeps, which only the
// pattern's holders come to, goes with them in a mark in steps, as in one at a
// stroke, and so does a symbol that is a key of theirs, which every minor
// collection keeps.
func TestMarkInStepsFreesWhatIsNamed(t *testing.T) {
	t.Parallel()
	const n = 1200
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true},
		heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 500, Hold: 3}}})
	noGoCycles(t, r)
	symbols := len(r.atoms.bySymbol)
	before := r.heap.TracedRefsLiveCount()
	stressRun(t, r, `var kept = /kept(a|b)/; kept.source;
		(function () { for (let i = 0; i < 1200; i++) { new RegExp("x" + i + "(a|b)").source; ({})[Symbol()] = i } })()`)
	if got := r.heap.TracedRefsLiveCount() - before; got < n/2 {
		t.Fatalf("%d sources are kept, want about %d", got, n)
	}
	if got := len(r.atoms.bySymbol) - symbols; got < n/2 {
		t.Fatalf("%d symbols are keys, want about %d", got, n)
	}
	for was, i := r.heap.Steps().Finished, 0; r.heap.Steps().Finished < was+3; i++ {
		if i == 1000 {
			t.Fatal("no mark in steps comes to its end")
		}
		r.heap.CollectMinor()
	}
	if got := r.heap.TracedRefsLiveCount() - before; got > maxRegExpCache+n/10 {
		t.Errorf("%d of %d sources are kept after the marks, of patterns that nothing has", got, n)
	}
	if got := len(r.atoms.bySymbol) - symbols; got > n/5 {
		t.Errorf("%d of %d symbols are keys after the marks, of objects that nothing has", got, n)
	}
	if got := stressRun(t, r, `kept.source`); got != "kept(a|b)" {
		t.Errorf("the source of a pattern that is held is %q", got)
	}
}

// Code prepared while a mark in steps is open, and held by Go alone until it
// runs, is not freed at the end of the mark, which finds it on the goroutine's
// stack, nor is what it has: the functions it makes, their constants and names.
func TestMarkInStepsKeepsPreparedCode(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(h *heap.Heap){
		"in steps":    func(h *heap.Heap) { h.RequestMark(); h.Safepoint() },
		"at a stroke": func(h *heap.Heap) { h.CollectMajor() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testKeepsPreparedCode(t, end)
		})
	}
}

func testKeepsPreparedCode(t *testing.T, end func(h *heap.Heap)) {
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true},
		heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 1 << 20, Hold: 1000}}})
	if r.noStackScan {
		t.Skip("no stack is read here")
	}
	noGoCycles(t, r)
	// In a call of Go's, whose stack a collection reads.
	runs := r.NewFunction("runs", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
		fn := compileForTest(t, fmt.Sprintf(`(function () { const o = {['key' + %d]: 'text %[1]d', own%[1]d: 1};
			const f = () => { const p = {inner%[1]d: 'more %[1]d'}; return p.inner%[1]d + /x%[1]d/.source }; return Object.keys(o) + o['key' + %[1]d] + f() })()`, int(args[0].Number())))
		collectBelow(r, r.heap.CollectMinor)
		s := r.heap.Steps()
		if s.Opened != s.Finished+1 {
			t.Errorf("no mark is open: %+v", s)
		}
		cl := r.prepare(fn)
		for range 3 {
			collectBelow(r, r.heap.CollectMinor)
		}
		end(r.heap)
		if now := r.heap.Steps(); now.Finished != s.Finished+1 {
			t.Errorf("the mark is not ended: %+v", now)
		}
		if cl.recordDead {
			t.Error("the code is dead")
		}
		return r.run(cl, r.globalThis, nil, Undefined, 0)
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("runs"), runs); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		if got, want := stressRun(t, r, fmt.Sprintf("runs(%d)", i)), fmt.Sprintf("key%d,own%[1]dtext %[1]dmore %[1]dx%[1]d", i); got != want {
			t.Fatalf("%q, want %q", got, want)
		}
	}
}

// A store that no barrier told of, made after a runtime's last collection, is
// found as the test that made the runtime ends (lookAtEnd): into an object that
// an open mark has been at, and into one where no mark is open.
func TestLookAtEndFindsAStore(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{true, false} {
		for _, lost := range []bool{true, false} {
			t.Run(fmt.Sprintf("open=%v/lost=%v", open, lost), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true},
					heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 1 << 20, Hold: 1000}}})
				noGoCycles(t, r)
				stressRun(t, r, `var o = {x: 1}; 1`)
				for range 3 {
					r.heap.CollectMinor()
				}
				if !open {
					r.heap.CollectMajor()
				}
				if lost {
					r.heap.MisTell(func(heap.Ref) heap.Ref { return heap.RefNull })
				}
				// The run's own frames are gone at the look, and with them
				// all else that has the object.
				if _, err := r.Run(compileForTest(t, `o.x = {y: 2}; 1`)); err != nil {
					t.Fatal(err)
				}
				if err := lookAtEnd(r); (err != nil) != lost {
					t.Errorf("the look at the end says %v", err)
				}
				if lost {
					r.ReleaseClosed() // the heap is broken: no other look
				}
			})
		}
	}
}
