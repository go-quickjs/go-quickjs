package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// seenLists are the lists, of roots or of one owner, whose length a script
// decides. make is a script that adds n entries to one, each, written n times, one
// that adds one, and more one that has a minor collection told of the owner again.
var seenLists = []struct {
	name, make, each, more string
	noRoot                 bool // a major collection is not given it by the roots
}{
	{name: "jobs of reactions", make: `for (let i = 0; i < n; i++) Promise.resolve({i}).then(function (v) { return v })`},
	{name: "jobs of thenables", make: `for (let i = 0; i < n; i++) Promise.resolve({then(f) { f({i}) }})`},
	{name: "jobs of awaits", make: `async function f(o) { await o; return o } for (let i = 0; i < n; i++) f({i})`},
	{name: "jobs of async generators", make: `async function* g(o) { yield o; yield {o} } for (let i = 0; i < n; i++) { const it = g({i}); it.next(); it.next() }`},
	{name: "jobs of combinators", make: `for (let i = 0; i < n; i++) Promise.all([i, {i}])`},
	{name: "microtasks", make: `for (let i = 0; i < n; i++) queueMicrotask(function () { return i })`},
	{name: "rejections nobody takes", make: `for (let i = 0; i < n; i++) Promise.reject({i})`},
	{name: "registered symbols", make: `for (let i = 0; i < n; i++) Symbol.for("s" + i)`},
	{name: "symbols that are keys", noRoot: true, make: `var kept = []; for (let i = 0; i < n; i++) { const s = Symbol(); kept.push(s); ({})[s] = 0 }`},
	{name: "values kept for the job", make: `for (let i = 0; i < n; i++) new WeakRef({i})`},
	{name: "waits of Atomics.waitAsync", make: `const a = new Int32Array(new SharedArrayBuffer(4)); for (let i = 0; i < n; i++) Atomics.waitAsync(a, 0, 0)`},
	{name: "templates", make: `const t = function (s) { return s };`, each: "t`a`;"},
	{name: "registries", make: `var kept = {}; for (let i = 0; i < n; i++) new FinalizationRegistry(function () {}).register(kept, i)`},

	{name: "weak references", make: `const kept = []; function add() { const o = {}; kept.push(o, new WeakRef(o)) } for (let i = 0; i < n; i++) add()`, more: `add()`},
	{name: "arrows made before super()", noRoot: true, make: `const a = []; class P {} class C extends P { constructor() { a.push(() => this); return {} } } for (let i = 0; i < n; i++) new C()`, more: `new C()`},
	{name: "callbacks that wait", noRoot: true, make: `const f = new FinalizationRegistry(function () {}); for (let i = 0; i < n; i++) f.register({}, i)`, more: `collect()`},

	{name: "a list being sorted", make: `let k = 0; Array.from({length: n + 2}, function (_, i) { return {i} }).sort(function (a, b) { if (++k == n + 1) { collect(); count() } return b.i - a.i })`},
	{name: "a list being sorted in a copy", make: `let k = 0; Array.from({length: n + 2}, function (_, i) { return {i} }).toSorted(function (a, b) { if (++k == n + 1) { collect(); count() } return b.i - a.i })`},
	{name: "a list being gathered", make: `function* g() { for (let i = 0; i < n; i++) yield {i}; collect(); yield {}; count() } g().toArray()`},
	{name: "a typed array's values being gathered", make: `function* g() { for (let i = 0; i < n; i++) yield 10n ** 30n + BigInt(i); collect(); yield 1n; count() } new BigInt64Array(g())`},
	{name: "arguments being gathered", make: `const a = {length: n + 1}; for (let i = 0; i < n; i++) a[i] = {i}; Object.defineProperty(a, n, {get() { collect(); count() }}); Reflect.apply(function () {}, null, a)`},
	{name: "a set's entries", make: `const s = new Set(); for (let i = 0; i < n; i++) s.add({i}); s.union({size: 0, has() {}, *keys() { collect(); yield {}; count() }})`},
	{name: "what JSON.parse remembers", make: `JSON.parse(JSON.stringify(Array(n / 25).fill(Array(25).fill("s"))), function (k, v, c) { if (k == "") { collect(); count() } return v })`},
	{name: "what a clone has met", make: `clone({l: Array.from({length: n}, function (_, i) { return {i} }), get z() { collect(); count() }})`},
	{name: "rejections being reported", make: `var left = n + 1; function report() { if (--left == 0) { collect(); count() } } for (let i = 0; i <= n; i++) Promise.reject({i})`},

	{name: "reactions of a promise", noRoot: true, make: `const p = new Promise(function () {}); for (let i = 0; i < n; i++) p.then(function () { return i })`, more: `p.then(function () {})`},
	{name: "awaits of a promise", noRoot: true, make: `const p = new Promise(function () {}); async function f(o) { await p; return o } for (let i = 0; i < n; i++) f({i})`, more: `f({})`},
	{name: "requests of an async generator", noRoot: true, make: `async function* g() { await new Promise(function () {}) } const it = g(); for (let i = 0; i < n; i++) it.next({i})`, more: `it.next({})`},
	{name: "registrations of a registry", noRoot: true, make: `const kept = [], f = new FinalizationRegistry(function () {}); function add(i) { const o = {}; kept.push(o); f.register(o, {i}) } for (let i = 0; i < n; i++) add(i)`, more: `add(0)`},
	{name: "results of a combinator", noRoot: true, make: `const has = []; Promise.all(Array.from({length: n + 2}, function () { return {then(f) { has.push(f) }} }));
		Promise.resolve().then(function () {}).then(function () { for (let i = 0; i < n; i++) has[i]({i}) }).then(function () { collect(); has[n]({}) }).then(count)`},
	{name: "results of a combinator with keys", noRoot: true, make: `const has = [], o = {}; for (let i = 0; i < n + 2; i++) o["k" + i] = {then(f) { has.push(f) }}; Promise.allSettledKeyed(o);
		Promise.resolve().then(function () {}).then(function () { for (let i = n; i > 0; i--) has[i]({i}) }).then(function () { collect(); has[0]({}) }).then(count)`},
	{name: "resources of a stack", noRoot: true, make: `const s = new DisposableStack(); for (let i = 0; i < n; i++) s.defer(function () { return i })`, more: `s.defer(function () {})`},
	{name: "a chunk of an iterator", noRoot: true, make: `function* g() { for (let i = 0; i < n; i++) yield {i}; collect(); yield {}; count() } for (const c of g().chunks(n + 2));`},
	{name: "what Iterator.concat has to open", noRoot: true, make: `const it = Iterator.concat(...Array.from({length: n + 3}, function () { return [1] })); it.next()`, more: `it.next(); it.next()`},
	{name: "the iterators of Iterator.zip", noRoot: true, make: `Iterator.zip(function* () { for (let i = 0; i < n; i++) yield [i]; collect(); yield [1]; count() }())`},
	{name: "index keys of an object", noRoot: true, make: `const o = {}; for (let i = 0; i < n; i++) o[i] = {i}`, more: `o[n >> 1] = {}`},
	{name: "sparse index keys of an object", noRoot: true, make: `const o = {}; for (let i = 0; i < n; i++) o[i * 5000] = {i}`, more: `o[5000] = {}; o[3] = {}`},
}

// TestSeenListsAreNotReadAgain: what a minor collection is given does not grow
// with what a list has since before the last one, and what the roots give a major
// one grows with it once. The half of n that a minor collection may be given more
// is above the 256 texts of keyAtoms, which a program that makes names fills and
// a major collection empties of those that nothing else has.
func TestSeenListsAreNotReadAgain(t *testing.T) {
	t.Parallel()
	for _, l := range seenLists {
		t.Run(l.name, func(t *testing.T) {
			t.Parallel()
			const n = 1000
			var minor, major, looks [3]int
			for i := range minor {
				r := newTestRuntime(t, Config{})
				counted := false
				r.defMethod(r.global, "collect", 0, func(*Runtime, Value, []Value) (Value, error) {
					collectBelow(r, r.heap.CollectMinor)
					return Undefined, nil
				})
				r.defMethod(r.global, "count", 0, func(*Runtime, Value, []Value) (Value, error) {
					minor[i], major[i], counted = r.heap.MinorVisits(), r.heap.MajorVisits(), true
					return Undefined, nil
				})
				defineClone(r)
				r.OnUnhandledRejection(func(Value, Value) {
					if f, err := r.getProp(r.global, r.atoms.intern("report"), Undefined); err != nil {
						t.Error(err)
					} else if r.isCallable(f) {
						if _, err := r.call(f, Undefined, nil); err != nil {
							t.Error(err)
						}
					}
				})
				end := "collect(); " + l.more + "; count()"
				if strings.Contains(l.make, "count()") {
					end = ""
				}
				stressRun(t, r, fmt.Sprintf("{ const n = %d; %s\n%s\n%s }", n*i, l.make, strings.Repeat(l.each, n*i), end))
				if err := r.DrainJobs(); err != nil {
					t.Fatal(err)
				}
				if !counted {
					t.Fatal("not counted")
				}
				// One more look right after a minor collection, which leaves nothing new.
				r.heap.CollectMinor()
				r.sweepWeakCollections(false, func(heap.Ref) bool { looks[i]++; return true })
			}
			if minor[2] > minor[0]+n/2 {
				t.Errorf("a minor collection is given %v with 0, %d and %d entries", minor, n, 2*n)
			}
			// The caches of a function that has filled one are looked through whole: as
			// many as the program has text for.
			if l.each == "" && looks[2] > looks[0]+n/2 {
				t.Errorf("a minor collection asks of %v whether they are alive with 0, %d and %d entries", looks, n, 2*n)
			}
			if one, two := major[1]-major[0], major[2]-major[0]; one < n/2 != l.noRoot || two > max(one*21/10, n/10) {
				t.Errorf("a major collection is given %v by the roots with 0, %d and %d entries", major, n, 2*n)
			}
		})
	}
}

// TestSeenListsAreChecked: a heap that checks what is remembered finds a young
// object in an entry that the last collection visited or that a table was given
// without a word, and in no other.
func TestSeenListsAreChecked(t *testing.T) {
	t.Parallel()
	obj := func(r *Runtime, name string) any {
		v, err := r.getProp(r.global, r.atoms.intern(name), Obj(r.global))
		if err != nil {
			panic(err)
		}
		r.heap.ObjectBarrier(heap.Ref(v.Object()))
		return r.objData(v.Object())
	}
	for _, c := range []struct {
		list, make, in string
		tells          func(r *Runtime, o Object) // nil if a script that does as make tells
		fault          func(r *Runtime, o Object)
	}{
		{"jobs", `for (let i = 0; i < 10; i++) Promise.resolve({i}).then(function (v) { return v })`, "",
			func(r *Runtime, o Object) { r.microtasks[12].value = Obj(o) },
			func(r *Runtime, o Object) { r.microtasks[3].value = Obj(o) }},
		{"rejections", `for (let i = 0; i < 10; i++) Promise.reject({i})`, "",
			func(r *Runtime, o Object) { r.maybeUnhandled[12] = o },
			func(r *Runtime, o Object) { r.maybeUnhandled[3] = o }},
		{"kept values", ``, "",
			func(r *Runtime, o Object) {
				r.releaseKeptValues()
				for range 4 {
					r.keptAlive = append(r.keptAlive, Obj(r.newObj(r.proto.object, ClassObject)))
				}
				r.heap.CollectMinor()
				r.keptAlive = append(r.keptAlive, Obj(o))
			},
			func(r *Runtime, o Object) { r.keptAlive[1] = Obj(o) }},
		{"registered symbols", `for (let i = 0; i < 10; i++) Symbol.for(i + ":" + Math.random())`, "", nil,
			func(r *Runtime, _ Object) { r.symbolRegistry["fault"] = r.newRegisteredSymbol("fault") }},
		{"waits", `for (let i = 0; i < 10; i++) Atomics.waitAsync(new Int32Array(new SharedArrayBuffer(4)), 0, 0)`, "", nil,
			func(r *Runtime, o Object) { r.waitAsyncPromises[2] = o }},
		{"registries", `new FinalizationRegistry(function () {}).register({}, 0)`, "", nil,
			func(r *Runtime, o Object) { r.finalizing[o] = struct{}{} }},
		{"templates", "var kept = kept || function () { (function (s) { return s })`a` }; kept()", "", nil,
			func(r *Runtime, o Object) {
				for _, ts := range r.templateCache {
					ts.objects[0] = o
					return
				}
			}},
		{"symbols that are keys", `for (let i = 0; i < 10; i++) ({})[Symbol()] = 0`, "", nil,
			func(r *Runtime, _ Object) {
				r.atoms.internSymbol(r.newSymbol("fault", true))
				r.atoms.symbolsNew = r.atoms.symbolsNew[:len(r.atoms.symbolsNew)-1]
			}},

		{"reactions", `var p = p || new Promise(function () {}); for (let i = 0; i < 10; i++) p.then(function () { return i })`, " of its *vm.promiseData",
			func(r *Runtime, o Object) { obj(r, "p").(*promiseData).reactions[12].result = o },
			func(r *Runtime, o Object) { obj(r, "p").(*promiseData).reactions[3].result = o }},
		{"registrations", `var kept = {}, f = f || new FinalizationRegistry(function () {}); for (let i = 0; i < 10; i++) f.register(kept, {i})`, " of its *vm.finalizationData",
			func(r *Runtime, o Object) { obj(r, "f").(*finalizationData).cells[12].held = Obj(o) },
			func(r *Runtime, o Object) { obj(r, "f").(*finalizationData).cells[3].held = Obj(o) }},
		{"resources", `var s = s || new DisposableStack(); for (let i = 0; i < 10; i++) s.defer(function () { return i })`, " of its *vm.disposableStackData",
			func(r *Runtime, o Object) { obj(r, "s").(*disposableStackData).cap.stack[12].method = Obj(o) },
			func(r *Runtime, o Object) { obj(r, "s").(*disposableStackData).cap.stack[3].method = Obj(o) }},
	} {
		t.Run(c.list, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
			stressRun(t, r, c.make)
			r.heap.CollectMinor()
			stressRun(t, r, c.make) // which the next collection looks at
			if c.tells != nil {
				c.tells(r, r.newObj(r.proto.object, ClassObject))
			}
			if l := r.heap.Unremembered(); len(l) != 0 {
				t.Errorf("before the fault: %q", l)
			}
			c.fault(r, r.newObj(r.proto.object, ClassObject))
			want := "in what the next minor collection passes over" + c.in
			if c.in == "" {
				want += ", visited by vm." // and by which line of the walk
			}
			if l := r.heap.Unremembered(); len(l) != 1 || !strings.Contains(l[0], want) {
				t.Errorf("found %q, want one with %q", l, want)
			}
			r.heap.EndCollections()
		})
	}
}

// manyCollections are ways to have many collections come while a script runs.
var manyCollections = []struct {
	checks heap.Checks
	steps  heap.StepMode
}{
	{checks: heap.Checks{Poison: true, Remembered: 1}},
	{checks: heap.Checks{Poison: true, Remembered: 1}, steps: heap.StepMode{On: true, Small: true, Every: 1, Objects: 300, Hold: 4}},
	{checks: heap.Checks{Poison: true, Remembered: 1}, steps: heap.StepMode{On: true, Small: true, Every: 1, Objects: 20, Hold: 2}},
	// The mark has been everywhere at once, and stays open.
	{checks: heap.Checks{Poison: true, Remembered: 1}, steps: heap.StepMode{On: true, Small: true, Every: 1, Objects: 1 << 20, Hold: 6}},
	{checks: heap.Checks{Stress: heap.StressMinor, Every: 50, VerifyMinor: true, Remembered: 1}},
	{checks: heap.Checks{Stress: heap.StressMajor, Every: 50, Remembered: 1}},
}

// TestListsOverCollections: what a list of one owner holds outlives the minor
// collections that come as it grows, is written, cut and moved, those too that
// come while a mark is open which has been at the owner, or has not. A box is
// something that does not count as reached by the mark once a minor collection has
// kept it (heap's promotable), so that the mark is to be told of it. Two of the
// lists do not come to that: Iterator.concat's is made at once, with its owner,
// and a frame has in its registers what its await using declarations hold.
func TestListsOverCollections(t *testing.T) {
	t.Parallel()
	const n = 120
	const all = n * (n - 1) / 2
	for _, l := range []struct {
		name, src string
		want      int
	}{
		{"reactions", `var go, p = new Promise(function (f) { go = f });
			each(function (i) { const o = {i}; p.then(function (v) { sum += o.i + v.i }) }); go({i: 1})`, all + n},
		{"awaits", `var go, p = new Promise(function (f) { go = f }); async function f(o) { const q = {i: o.i}; const v = await p; sum += o.i + q.i + v.i }
			each(function (i) { f({i}) }); go({i: 1})`, 2*all + n},
		{"requests", `var go, p = new Promise(function (f) { go = f }); async function* g() { await p; for (let v = {i: 0}; ; ) { sum += v.i; v = yield {i: v.i} } }
			const it = g(); each(function (i) { it.next({i}).then(function (r) { sum += r.value.i }) }); go();
			p.then(function () { each(function (i) { it.next({i}) }) })`, 3 * all},
		{"registrations", `var f = new FinalizationRegistry(function (h) { sum += h.i }), kept = [];
			each(function (i) { const o = {}; kept.push(o); f.register(o, box(i), o); if (i % 9 == 8) f.unregister(kept[i - 8]) }); kept = null`,
			all - 9*(13*12/2)},
		{"results", `const has = []; class P extends Promise { static resolve(v) { return v } }
			P.all(Array.from({length: n}, function () { return {then(f) { has.push(f) }} })).then(function (l) { for (const o of l) sum += o.i });
			each(function (i) { has[i * 7 % n](box(i)) })`, all},
		{"results with keys", `const has = [], o = {}; class P extends Promise { static resolve(v) { return v } }
			for (let i = 0; i < n; i++) o["k" + i] = {then(f) { has.push(f) }};
			P.allKeyed(o).then(function (l) { for (const k in l) sum += l[k].i });
			each(function (i) { has[i * 7 % n](box(i)) })`, all},
		{"resources", `let s = new DisposableStack(); Date.prototype[Symbol.dispose] = function () { sum += this.i };
			each(function (i) { s.use(box(i)); if (i == 50) s = s.move() }); s.dispose()`, all},
		{"async resources", `const s = new AsyncDisposableStack(); Date.prototype[Symbol.asyncDispose] = async function () { trash(); await null; sum += this.i };
			each(function (i) { s.use(box(i)) }); s.disposeAsync()`, all},
		{"await using", `Date.prototype[Symbol.asyncDispose] = async function () { trash(); await null; collect(); sum += this.i };
			(async function () { await using a = box(1), b = box(2); trash(); collect(); await null; await using c = box(3); trash(); collect() })()`, 6},
		{"chunks", `function* g() { for (let i = 0; i < n; i++) { trash(); if (i % 10 == 0) collect(); yield box(i) } }
			for (const c of g().chunks(50)) for (const o of c) sum += o.i; for (const w of g().windows(40)) sum += w[0].i`, all + 81*80/2},
		{"concat", `for (const o of Iterator.concat(...Array.from({length: n}, function (_, i) { return {*[Symbol.iterator]() { trash(); if (i % 10 == 0) collect(); yield {i} }} }))) sum += o.i`, all},
		{"zip", `const src = function* () { for (let i = 0; i < n; i++) { trash(); if (i % 10 == 0) collect(); yield (function* () { if (i % 2) yield {i} })() } };
			const pad = function* () { for (let i = 0; i < n; i++) { trash(); if (i % 10 == 0) collect(); yield box(i) } };
			for (const l of Iterator.zip(src(), {mode: "longest", padding: pad()})) for (const o of l) sum += o.i`, all},
		{"index keys", `const o = {}; each(function (i) { o[i] = {i: 0} }); each(function (i) { o[i * 7 % n] = box(i) }); delete o[0]; each(function (i) { sum += o[i] ? o[i].i : 0 })`, all},
		{"sparse index keys", `const o = {}; each(function (i) { o[i * 5000] = {i: 0} }); each(function (i) { o[i * 7 % n * 5000] = box(i) }); delete o[0]; for (const k in o) sum += o[k].i`, all},
		{"a sort", `const a = Array.from({length: n}, function (_, i) { return box(i * 7 % n) }); let k = 0;
			a.sort(function (x, y) { a.length = 0; trash(); if (++k % 30 == 0) collect(); return x.i - y.i }); for (const o of a) sum += o.i`, all},
		{"a sort in a copy", `const a = Array.from({length: n}, function (_, i) { return box(i * 7 % n) }); let k = 0;
			for (const o of a.toSorted(function (x, y) { a.length = 0; trash(); if (++k % 30 == 0) collect(); return x.i - y.i })) sum += o.i`, all},
		{"gathered", `for (const o of boxes().toArray()) sum += o.i`, all},
		{"gathered numbers", `for (const v of new BigInt64Array(boxes().map(function (o) { return 10n ** 30n - 10n ** 30n + BigInt(o.i) }))) sum += Number(v)`, all},
		{"arguments", `const a = {length: n}, it = boxes(); for (let i = 0; i < n; i++) Object.defineProperty(a, i, {get() { return it.next().value }});
			Reflect.apply(function (...l) { for (const o of l) sum += o.i }, null, a)`, all},
		{"a set's entries", `const s = new Set(boxes()); for (const o of s.union({size: 0, has() {}, *keys() { s.clear(); yield* boxes() }})) sum += o.i`, 2 * all},
		{"a parsed text", `const l = Array.from({length: n}, function (_, i) { return "s" + i }); JSON.parse(JSON.stringify(l), function (k, v, c) {
			if (k == 0) for (let i = 0; i < n; i++) this[i] = "s" + i; trash(); if (k % 10 == 0) collect(); if (c.source == '"s' + k + '"') sum += +k; return v })`, all},
		{"a clone", `for (const o of clone(Array.from({length: n}, function (_, i) { return {get o() { trash(); if (i % 10 == 0) collect(); return {i} }} }))) sum += o.o.i`, all},
		{"wrapped arguments", `sum = new ShadowRealm().evaluate("(function (...l) { let s = 0; for (const f of l) s += f(); return s })")(...boxes().map(function (o) { return function () { return o.i } }))`, all},
	} {
		for i, c := range manyCollections {
			t.Run(fmt.Sprint(l.name, "/", i), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &c.checks, heapSteps: &c.steps}})
				r.SetEvaluator(captureEvaluator)
				defineClone(r)
				r.defMethod(r.global, "collect", 0, func(*Runtime, Value, []Value) (Value, error) {
					collectBelow(r, r.heap.CollectMinor)
					return Undefined, nil
				})
				stressRun(t, r, fmt.Sprintf(`var sum = 0, n = %d;
					function box(i) { const d = new Date(0); d.i = i; return d }
					function* boxes() { for (let i = 0; i < n; i++) { trash(); if (i %% 10 == 0) collect(); yield box(i) } }
					function trash() { for (let k = 0; k < 20; k++) ({k}) }
					function each(f) { for (let i = 0; i < n; i++) { f(i); trash(); if (i %% 10 == 0) collect() } }
					{ %s }`, n, l.src))
				for range 3 {
					if err := r.DrainJobs(); err != nil {
						t.Fatal(err)
					}
					r.heap.CollectMajor()
				}
				if got := stressRun(t, r, `String(sum)`); got != fmt.Sprint(l.want) {
					t.Errorf("%+v: got %s, want %d", c, got, l.want)
				}
			})
		}
	}
}

// TestJobsOverCollections: what jobs hold outlives the minor and the major
// collections that come while they wait, and while the queue is used up, moved
// down and filled again.
func TestJobsOverCollections(t *testing.T) {
	t.Parallel()
	for _, c := range manyCollections {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &c.checks, heapSteps: &c.steps}})
		lost := 0
		r.OnUnhandledRejection(func(reason, _ Value) {
			i, err := r.getProp(reason.Object(), r.atoms.intern("i"), reason)
			if err != nil {
				t.Error(err)
			}
			lost += int(i.Number())
		})
		stressRun(t, r, `
			var sum = 0, n = 100;
			async function later(o) { await o; const p = {i: o.i}; await null; return p }
			async function* gen(o) { const got = yield {i: o.i}; yield {i: got.i + o.i} }
			function start(k) {
				for (let i = 0; i < n; i++) {
					Promise.resolve({i}).then(function (v) { sum += v.i; if (k) queueMicrotask(function () { sum += v.i }) });
					later({i}).then(function (v) { sum += v.i });
					Promise.all([{i}, later({i})]).then(function (l) { sum += l[0].i + l[1].i });
					const it = gen({i});
					it.next(); it.next({i}).then(function (v) { sum += v.value.i });
					Promise.reject({i});
				}
			}
			start(1)`)
		r.heap.CollectMinor()
		stressRun(t, r, `start(0)`)
		r.heap.CollectMinor()
		r.heap.CollectMajor()
		stressRun(t, r, `Promise.resolve().then(function () { start(1) })`)
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
		// 3 times: the reaction, the async function, the combinator's two and the
		// generator's two; and twice the microtask.
		if got, want := stressRun(t, r, `String(sum)`)+fmt.Sprint(" ", lost), fmt.Sprintf("%d %d", (3*6+2)*100*99/2, 3*100*99/2); got != want {
			t.Errorf("%+v: got %s, want %s", c, got, want)
		}
		// The lists begin anew, each time with fewer entries than the last had.
		for n := 3; n > 0; n-- {
			stressRun(t, r, fmt.Sprintf(`sum = 0; for (let i = 0; i < %d; i++) { Promise.reject({i: 1}); Promise.resolve({i}).then(function (v) { sum++ }) }`, n))
			r.heap.CollectMinor()
			lost = 0
			if err := r.DrainJobs(); err != nil {
				t.Fatal(err)
			}
			if got := stressRun(t, r, `String(sum)`); got != fmt.Sprint(n) || lost != n {
				t.Errorf("%+v: anew, got %s and %d, want %d", c, got, lost, n)
			}
		}
	}
}

// TestWeakListsOverCollections: over many collections, what is weakly held is
// there as long as something else has it, then not, and its callback comes once.
func TestWeakListsOverCollections(t *testing.T) {
	t.Parallel()
	const n = 200
	for i, c := range manyCollections {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &c.checks, heapSteps: &c.steps}})
			stressRun(t, r, fmt.Sprintf(`var n = %d, kept = [], refs = [], told = Array(n).fill(0), f = new FinalizationRegistry(function (i) { told[i]++ });
				function add(i) {
					const o = new Date(0);
					o.i = i;
					if (i %% 2) kept.push(o);
					refs.push(new WeakRef(o));
					f.register(o, i, o);
					if (i %% 5 == 0) new FinalizationRegistry(function (i) { told[i] += 100 }).register(o, i);
				}`, n))
			turn := func(src string) {
				stressRun(t, r, src)
				if err := r.DrainJobs(); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < n; i += 10 {
				turn(fmt.Sprintf(`for (let i = %d, k; i < %[1]d + 10; i++) for (add(i), k = 0; k < 20; k++) ({k})`, i))
				r.heap.CollectMinor()
			}
			turn(``)
			// The minor collections tell of those that died young, but for a few that the
			// stack has a word for. Where one comes at each few safepoints, it comes within a
			// turn, which keeps what it made: that is old then, and a major one's.
			if got := stressRun(t, r, `String(told.filter(function (k) { return k }).length)`); len(got) < 2 && c.checks.Stress != heap.StressMinor {
				t.Errorf("minor collections have told of %s that died, want nearly %d", got, n/2)
			}
			turn(`for (const o of kept) if (o.i % 8 == 1) f.unregister(o); kept = kept.filter(function (o) { return o.i % 4 == 3 })`)
			for range 2 {
				r.heap.CollectMajor()
				turn(``)
			}
			f, err := r.getProp(r.global, r.atoms.intern("f"), Undefined)
			if err != nil {
				t.Fatal(err)
			}
			if d := r.objData(f.Object()).(*finalizationData); 2*d.retired > len(d.cells) || len(d.cells) > 2*n/4+10 {
				t.Errorf("the registry has %d cells, %d of them retired, for %d objects that are alive", len(d.cells), d.retired, n/4)
			}
			stressRun(t, r, `var wrong = [], left = 0;
				for (let i = 0; i < n; i++) {
					const o = refs[i].deref(), dead = o === undefined;
					if (!dead && o.i !== i || dead && i % 4 == 3) wrong.push(i + " is " + (dead ? "gone" : o.i));
					if (!dead && i % 4 != 3) left++;
					const want = !dead || i % 8 == 1 ? 0 : 1;
					if (told[i] % 100 != want) wrong.push(i + " told " + told[i]);
				}
				// A word of the goroutine's stack may keep one or two.
				if (left > 3) wrong.push(left + " are left");
				wrong = wrong.join(", ")`)
			if got := stressRun(t, r, `wrong`); got != "" {
				t.Error(got)
			}
		})
	}
}

// defineClone defines clone, which copies a value as a message does.
func defineClone(r *Runtime) {
	r.defMethod(r.global, "clone", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
		s, err := rt.Serialize(args[0], nil, nil)
		if err != nil {
			return Undefined, err
		}
		return rt.Deserialize(s, nil)
	})
}

// TestSerializeKeepsWhatItMet drops, in a getter, the objects that a clone has met:
// they stay until it is done, for it knows them by where they lie.
func TestSerializeKeepsWhatItMet(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	met, gone := 0, 0
	r.defMethod(r.global, "look", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		collectBelow(rt, rt.heap.CollectMajor)
		for _, e := range rt.held {
			if s, ok := e.refs.(*serializer); ok {
				for o := range s.memory {
					if met++; !rt.heap.IsLive(heap.Ref(o)) {
						gone++
					}
				}
			}
		}
		return Undefined, nil
	})
	defineClone(r)
	stressRun(t, r, `clone({ x: Array.from({ length: 100 }, (_, n) => ({ n })), get y() { this.x.length = 0; look() } }); ""`)
	if met < 100 || gone != 0 {
		t.Errorf("of %d objects met %d are gone", met, gone)
	}
}
