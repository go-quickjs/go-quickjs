package vm

import (
	"hash/fnv"
	"strings"
	"testing"
)

// TestSpreadIteratorsPatched: a spread and the built-ins that walk an iterable
// call the iterator's method and its next that are there when they come to
// them, wherever those were read before: with Symbol.iterator of the arrays',
// the Maps' or the Sets' prototype, or their iterators' next, replaced between two walks,
// during one -- by a getter, by the replaced method, by an element's -- by a
// getter in their place, deleted, made again, put back, inherited, or
// another realm's.
func TestSpreadIteratorsPatched(t *testing.T) {
	t.Parallel()
	const src = `
const iter = Symbol.iterator, arrayIter = Object.getPrototypeOf([][iter]()), mapIter = Object.getPrototypeOf(new Map().entries()), setIter = Object.getPrototypeOf(new Set().values());
const places = { array: [Array.prototype, iter], arrayNext: [arrayIter, "next"], map: [Map.prototype, iter], mapNext: [mapIter, "next"], set: [Set.prototype, iter], setNext: [setIter, "next"] };
const sources = { array: () => [1, 2, 3], hole: () => [1, , 3], map: () => new Map([[1, 2], [3, 4]]), set: () => new Set([1, 2, 3]), own: () => Object.assign([1, 2, 3], { x: 1 }), args: () => (function () { return arguments })(1, 2, 3), typed: () => new Uint8Array([1, 2, 3]), string: () => "abc", sub: () => new (class extends Array {})(1, 2, 3), subSet: () => new (class extends Set {})([1, 2, 3]), arrayIter: () => [1, 2, 3].values(), entries: () => [5, 6].entries(), setIter: () => new Set([1, 2, 3]).values(), iterProp: () => Object.assign([1, 2, 3].values(), { next: () => ({ done: true }) }), nullProto: () => Object.setPrototypeOf([1, 2, 3], null), getter: () => [1, 2, 3] };
const count = (...a) => a.length + ":" + a;
const walks = { call: s => count(...s), literal: s => [0, ...s].join(), construct: s => new Array(...s).join(), from: s => Array.from(s).join(), set: s => [...new RealSet(s).values()].length };
const RealSet = Set, step = Reflect.apply;
// The steps the walk takes by the specification, called by script alone: what is
// called is recorded, and a walk of the engine's calls the same.
let log = [];
const show = f => { log = []; let r; try { r = f() } catch (e) { r = e.name } return r + " / " + log.join() };
const patches = {
	none: () => {},
	wrapped(o, k) { const was = o[k]; o[k] = function () { log.push("w"); return step(was, this, arguments) } },
	getter(o, k) { const was = o[k]; Object.defineProperty(o, k, { get() { log.push("g"); return was }, configurable: true }) },
	frozen(o, k) { Object.defineProperty(o, k, { writable: false }) },
	number(o, k) { o[k] = 5 },
	short(o, k) { let n = 0; const was = o[k]; o[k] = function () { log.push("s"); if (++n == 2) o[k] = function () { log.push("late"); return step(was, this, arguments) }; return step(was, this, arguments) } },
	deleted(o, k) { delete o[k] },
	again(o, k) { const was = o[k]; delete o[k]; o[k] = function () { log.push("a"); return step(was, this, arguments) } },
	moved(o, k) { const was = o[k]; delete o[k]; o[k] = was },
};
// A method put back is where the realm made it, but for one that was deleted: the
// patches that delete one come last.
// Nothing here from the patch to its end is a walk but the one that is asked about.
const keep = Object.keys(places).map(p => ({ o: places[p][0], k: places[p][1], d: Object.getOwnPropertyDescriptor(places[p][0], places[p][1]) }));
const restore = () => { for (let i = 0; i < keep.length; i++) { const p = keep[i]; Object.defineProperty(p.o, p.k, p.d) } };
const out = [], names = Object.keys(sources);
for (const patch in patches) for (const place in places) for (const walk in walks) {
	const o = places[place][0], k = places[place][1], lines = [[], [], []];
	// Before, with the patch, and with it taken back.
	for (let phase = 0; phase < 3; phase++) {
		const objects = names.map(s => sources[s]());
		if (phase == 1) patches[patch](o, k);
		for (let i = 0; i < names.length; i++) lines[phase].push(names[i] + " " + show(() => walks[walk](objects[i])));
		if (phase == 1) restore();
	}
	if (lines[0].join() !== lines[2].join()) out.push("not back: " + place + " " + patch + " " + walk);
	out.push(place + " " + patch + " " + walk + ": " + lines[1].join("; "));
}
// Replaced while a walk is under way.
const during = [];
{
	const a = [1, 2, 3, 4], was = arrayIter.next;
	Object.defineProperty(a, 1, { get() { arrayIter.next = function () { log.push("n"); return step(was, this, []) }; return "got" } });
	during.push(show(() => count(...a, ...[7, 8])), show(() => count(...[7, 8])));
	restore();
	during.push(show(() => count(...[7, 8])));
	const it = { [iter]() { let n = 0; return { next() { if (++n == 2) Array.prototype[iter] = function () { log.push("i"); return step(keep[0].d.value, [9], []) }; return { done: n > 3, value: n } } } } };
	during.push(show(() => count(...it, ...[7, 8], ...new Set([1]))));
	restore();
	during.push(show(() => count(...[7, 8])));
	setIter.next = () => ({ done: true });
	during.push(show(() => count(...new Set([1, 2]), ...new Map([[1, 2]]))));
	restore();
	Array.prototype[1] = "inherited";
	during.push(show(() => count(...[1, , 3])));
	delete Array.prototype[1];
	Object.prototype[1] = "above";
	during.push(show(() => count(...[1, , 3])));
	delete Object.prototype[1];
	Object.defineProperty(Array.prototype, 1, { get() { log.push("hole"); return this.length }, configurable: true });
	during.push(show(() => count(...[1, , 3])));
	delete Array.prototype[1];
	Object.setPrototypeOf(Array.prototype, { __proto__: null, 1: "between" });
	during.push(show(() => count(...[1, , 3])));
	Object.setPrototypeOf(Array.prototype, Object.prototype);
	during.push(show(() => count(...[1, , 3])));
}
out.concat(during).join("\n")`
	// The answers that Node 22 gives too, by their hash.
	const lines, want = 281, uint64(0x3f6352fa45e9863d)
	for name, cfg := range map[string]Config{"table": Config{}.withNative(false), "native": Config{}.withNative(true), "jit": {JIT: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			got := r.strGo(v.String())
			h := fnv.New64a()
			h.Write([]byte(got))
			if n := strings.Count(got, "\n") + 1; n != lines || h.Sum64() != want {
				if i := strings.Index(got, "not back"); i >= 0 {
					got = got[i:]
				}
				t.Errorf("%d lines of the hash %#x, want %d of %#x:\n%.2000s", n, h.Sum64(), lines, want, got)
			}
		})
	}
}

// TestSpreadOfAnotherRealms: an array, a Map or a Set of another realm is
// walked by the methods of its realm's prototypes, patched or not, and those of
// the realm that spreads it are not asked.
func TestSpreadOfAnotherRealms(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{"table": Config{}.withNative(false), "native": Config{}.withNative(true), "jit": {JIT: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			other := r.NewRealm()
			root := r.NewRealmRoot(other)
			defer r.ReleaseHostRoot(root)
			sc := r.heap.OpenHandleScope()
			defer r.heap.CloseHandleScope(sc)
			run := func(re *Realm, src string) Value {
				t.Helper()
				v, err := r.RunIn(re, compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				r.heap.PinValue(v.HeapValue())
				return v
			}
			makes := []Value{run(other, "() => [1, , 3]"), run(other, "() => new Map().set(1, 2)"), run(other, "() => new Set().add(1).add(2)"), run(other, "() => [4, 5].values()")}
			walk := run(r.Realm, "make => { let s; for (let i = 0; i < 40; i++) s = [0, ...make()].join(); return s }")
			check := func(when string, want ...string) {
				t.Helper()
				for i, m := range makes {
					v, err := r.Call(walk, Undefined, []Value{m})
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != want[i] {
						t.Errorf("%s: %s, want %s", when, got, want[i])
					}
				}
			}
			check("as made", "0,1,,3", "0,1,2", "0,1,2", "0,4,5")
			patch := `for (const p of [Array.prototype, Map.prototype, Set.prototype]) p[Symbol.iterator] = function* () { yield "p" }
				Object.getPrototypeOf([].keys()).next = () => ({ done: true });`
			run(r.Realm, `var saved = [Array, Map, Set].map(c => c.prototype[Symbol.iterator]), arrayIter = Object.getPrototypeOf([].keys()), next = arrayIter.next;`+patch)
			check("this realm's patched", "0,1,,3", "0,1,2", "0,1,2", "0,4,5")
			run(r.Realm, `arrayIter.next = next; saved.forEach((m, i) => { [Array, Map, Set][i].prototype[Symbol.iterator] = m })`)
			run(other, patch)
			check("the other's patched", "0,p", "0,p", "0,p", "0")
		})
	}
}
