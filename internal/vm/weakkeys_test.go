package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// weakKeyKinds makes a chain of WeakMap entries with a key of each kind there is: each
// value has the next key, and a mark that says which it is. Three maps take turns, and
// the last of them is itself what an entry leads to.
const weakKeyKinds = `
class A { #p = 1; x = 2 }
class B extends Array {}
const kinds = [
  () => ({}), () => ({a: 1, b: {}}), () => [], () => [1, [2]], () => new Array(300), () => new B, () => new A,
  () => Symbol(), () => Symbol("described"), () => Object(Symbol("boxed")), () => Object("s"), () => Object(1n),
  () => function () {}, () => () => 1, () => class { static x = {} }, () => async () => 1, () => function* () {},
  () => Math.max.bind(null, 1), () => ({get a() { return 1 }}), () => Object.freeze({a: 1}),
  () => new Proxy({}, {}), () => new Proxy(function () {}, {}), () => Proxy.revocable({}, {}).proxy,
  () => new Uint8Array(4), () => new Float64Array(40), () => new ArrayBuffer(8), () => new ArrayBuffer(8, {maxByteLength: 16}),
  () => new SharedArrayBuffer(8), () => new DataView(new ArrayBuffer(8)),
  () => new Map, () => new Map([[{}, {}]]), () => new Set, () => new WeakMap, () => new WeakSet, () => new WeakRef({}),
  () => new FinalizationRegistry(() => {}), () => Promise.resolve(1), () => new Promise(() => {}),
  () => (function* () { yield 1 })(), () => [1].values(), () => new Map([[1, 2]]).entries(), () => "ab"[Symbol.iterator](),
  () => "ab".matchAll(/a/g), () => new Date(0), () => /x/g, () => new Error("e"), () => (function () { return arguments })(1),
  () => Object.create(null), () => new Number(1), () => new AggregateError([]), () => JSON.parse('{"a":[1]}'), () => structured(),
];
function structured() { const o = {}; for (let i = 0; i < 200; i++) o["k" + i] = i; for (let i = 0; i < 199; i++) delete o["k" + i]; return o }
var head, maps, made;
function make(rounds) {
  const keys = [];
  for (let r = 0; r < rounds; r++) for (let i = 0; i < kinds.length; i++) keys.push(kinds[r % 2 ? kinds.length - 1 - i : i]());
  maps = [new WeakMap, new WeakMap];
  const last = new WeakMap, of = [maps[0], maps[1], last];
  for (let i = keys.length - 2; i >= 0; i--) of[i < 2 ? i : i % 3].set(keys[i], i % 2 ? {next: keys[i + 1], i, last: i < 9 && last} : {__proto__: {next: keys[i + 1], last: i < 9 && last}, i});
  head = keys[0]; made = keys.length;
}
function walk() {
  const of = [...maps]; let k = head, i = 0;
  for (; i < made - 1; i++) {
    const v = of[i < 2 ? i : i % 3].get(k);
    if (!v || v.i !== i) return "stops at " + i;
    of[2] ??= v.last || undefined; k = v.next;
  }
  return "whole";
}`

// TestWeakMapKeyKinds: a chain of entries with keys of every kind is whole after each
// kind of collection, in heaps that look for a key that was marked and its value not.
func TestWeakMapKeyKinds(t *testing.T) {
	t.Parallel()
	all := heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true}
	for name, m := range map[string]struct {
		checks heap.Checks
		steps  heap.StepMode
	}{
		"plain":   {heap.Checks{}, heap.StepMode{}},
		"checked": {all, heap.StepMode{}},
		"steps":   {all, heap.StepMode{On: true, Small: true, Every: 1, Objects: 200, Hold: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &m.checks, heapSteps: &m.steps}})
			defer r.Close()
			runForTest(t, r, weakKeyKinds)
			whole := func(when string) {
				t.Helper()
				if got := stressRun(t, r, "walk()"); got != "whole" {
					t.Fatalf("%s: the chain %s", when, got)
				}
			}
			for round := range 3 {
				runForTest(t, r, fmt.Sprintf("make(%d)", round+1))
				r.heap.CollectMinor()
				whole("a minor collection")
				runForTest(t, r, "make(2)")
				r.heap.CollectMajor()
				whole("a major collection")
				for range 8 { // in steps, where the heap marks so
					runForTest(t, r, "for (let i = 0, a = []; i < 3000; i++) a[i % 50] = {i}")
					r.heap.CollectMinor()
				}
				whole("more minor collections")
			}
			if _, waited := r.heap.WeakPairs(); waited == 0 {
				t.Error("no pair waited: the test shows nothing")
			}
			if m.steps.On && r.heap.Steps().Finished == 0 {
				t.Error("no mark in steps was ended")
			}
		})
	}
}

// TestCachedShapesWait: layouts that caches name, whose prototypes the pairs of a WeakMap
// lead to, are kept in a few rounds, and wait for their prototypes.
func TestCachedShapesWait(t *testing.T) {
	t.Parallel()
	const n = 300
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}, heapSteps: &heap.StepMode{}}})
	defer r.Close()
	r.SetEvaluator(captureEvaluator)
	runForTest(t, r, fmt.Sprintf(`var map = new WeakMap, fns = [], first = {}, refs = [];
(function () { let proto = first;
  for (let i = 0; i < %d; i++) { const s = Symbol(), next = {i};
    const f = new Function("proto", "s", "class C { constructor() { this[s] = 1; this.x = 1 } } C.prototype = proto; function D() { this[s] = 1; this.x = 1 } D.prototype = proto; return new D().x/*" + i + "*/");
    f(proto, s); f(proto, s); fns.push(f); map.set(s, next); refs.push(new WeakRef(next)); proto = next } })()`, n))
	rounds, asked := 0, 0
	r.heap.TraceLast = func(v *heap.Visitor, mark func()) {
		asked = len(r.cachedShapes)
		r.keepCachedShapes(v, func() { rounds++; mark() }, true)
	}
	_, before := r.heap.WeakPairs()
	r.heap.CollectMajor()
	_, waited := r.heap.WeakPairs()
	if asked < n {
		t.Fatalf("the caches name %d layouts: the test shows nothing", asked)
	}
	if rounds > 8 {
		t.Errorf("%d rounds for %d layouts", rounds, asked)
	}
	if waited -= before; waited < n/2 || waited > uint64(asked+2*n) {
		t.Errorf("%d layouts and pairs waited, of %d and %d", waited, asked, n)
	}
	if got := stressRun(t, r, `String(refs.filter(r => r.deref()).length)`); got != fmt.Sprint(n) {
		t.Errorf("%s of %d prototypes live", got, n)
	}
}
