package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The table of an object that properties go through is as large as what is in it:
// its keys, its values and its index, whatever has been deleted, in one that a
// cache has remembered at each change and one that none has.
func TestDeletedPropertiesLeaveTheTable(t *testing.T) {
	t.Parallel()
	for _, live := range []int{0, 1, 7, 8, 9, 20, 300} {
		for _, seen := range []bool{false, true} {
			t.Run(fmt.Sprintf("live=%d/seen=%v", live, seen), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{})
				stressRun(t, r, `var o = {}; 1`)
				o := globalObject(r, "o")
				key := func(i int) Atom { return r.atoms.intern(fmt.Sprint("key ", i)) }
				add := func(i int) {
					r.objAppendProp(o, Property{key: key(i), value: Int(i), flags: propDefault})
				}
				for i := range live {
					add(i)
				}
				made, places := 0, 0
				for i := range 4000 {
					add(live + i)
					was := r.objShape(o)
					if seen && was.unique {
						was.marks |= shapeSeen
					}
					keys, counted := was.keys, r.layoutTables.counted
					if !r.objDeleteOwn(o, key(i)) {
						t.Fatal("a key is not deleted")
					}
					s := r.objShape(o)
					if s.unique && was.unique && len(s.keys) != 0 && &s.keys[0] != &keys[0] {
						made++
						if s == was {
							t.Fatal("the places have changed in one layout")
						}
						if n, want := r.layoutTables.counted-counted, s.tableBytes(); n != want {
							t.Fatalf("a table of %d bytes made anew counts %d", want, n)
						}
					}
					places = max(places, int(s.n))
				}
				s, h := r.objShape(o), heap.Ref(o)
				if most := 2*live + fewDeleted + 2; places > most || cap(s.keys) > 4*most || int(r.heap.ObjValsCap(h)) > 4*most {
					t.Errorf("%d properties have had %d places, and have room for %d keys and %d values", live, places, cap(s.keys), r.heap.ObjValsCap(h))
				}
				if x := s.index; x != nil && len(x.slots.e) > 8*(2*live+fewDeleted) {
					t.Errorf("%d properties have an index of %d", live, len(x.slots.e))
				}
				if most := 4000/fewDeleted + 1; made > most {
					t.Errorf("4000 deletions made the table anew %d times, want %d at most", made, most)
				}
				for i := range live {
					if p := r.objGetOwn(o, key(4000+i)); !p.ok() || p.value() != Int(4000+i) {
						t.Fatalf("key %d is not what it was given", 4000+i)
					}
				}
				r.checkShape(o)
			})
		}
	}
}

// deletedPropsSrcs are scripts that delete most of an object's properties where
// something is on its way through them, or has their places: each gives what it
// comes to as a string, after check() of the runs before.
var deletedPropsSrcs = map[string]struct{ src, want string }{
	// Every way through an object's keys, of objects with their values inside and
	// apart, of a handful of properties and more than a byte counts.
	"enumerations": {`
	const make = n => { const o = {}; for (let i = 0; i < n + 30; i++) o['k' + i] = i; for (let i = 0; i < 30; i++) delete o['k' + i]; return o };
	const drop = (o, n) => { for (let i = 30; i < n + 30; i++) if (i % 9 !== 4) delete o['k' + i] };
	const sum = a => a.length + ':' + a.slice(0, 3) + ':' + a.slice(-2);
	const ways = {
	  forIn(o, n) { const got = []; let i = 0; for (const k in o) { got.push(k + '=' + o[k]); if (i++ === 2) drop(o, n) } return got },
	  nested(o, n) { const got = []; let i = 0; for (const k in o) { if (i++ < 2) for (const q in o) { got.push(q); if (i === 2) drop(o, n) } got.push(k) } return got },
	  getter(o, n) { Object.defineProperty(o, 'k33', {enumerable: true, configurable: true, get() { drop(o, n); return 'got' }}); return Object.entries({...o}) },
	  assign(o, n) { Object.defineProperty(o, 'k33', {enumerable: true, configurable: true, get() { drop(o, n); return 'got' }}); return Object.entries(Object.assign({}, o)) },
	  entries(o, n) { Object.defineProperty(o, 'k33', {enumerable: true, configurable: true, get() { drop(o, n); return 'got' }}); return Object.entries(o) },
	  values(o, n) { Object.defineProperty(o, 'k33', {enumerable: true, configurable: true, get() { drop(o, n); return 'got' }}); return Object.values(o) },
	  rest(o, n) { Object.defineProperty(o, 'k33', {enumerable: true, configurable: true, get() { drop(o, n); return 'got' }}); const {k30, ...rest} = o; return Object.entries(rest) },
	  stringify(o, n) { o.k33 = {toJSON() { drop(o, n); return 'got' }}; return JSON.stringify(o).split(',') },
	  replacer(o, n) { return JSON.stringify(o, function (k, v) { if (k === 'k33') drop(o, n); return v }).split(',') },
	  parse(o, n) { return Object.entries(JSON.parse(JSON.stringify(o), function (k, v) { if (k === 'k33') { drop(this, n); return 'got' } return v })) },
	  descriptors(o, n) { return Object.entries(Object.defineProperties({}, Object.getOwnPropertyDescriptors(o))).concat((drop(o, n), Object.entries(o))) },
	  keys(o, n) { const got = []; for (const k of Object.keys(o)) { if (k === 'k33') drop(o, n); got.push(o[k]) } return got },
	  setter(o, n) { const to = {set k33(v) { drop(o, n) }}; Object.assign(to, o); return Object.entries(to) },
	};
	let out = '';
	for (let turn = 0; turn < 3; turn++) for (const n of [5, 12, 40, 260]) for (const w in ways) out += w + n + ' ' + sum(ways[w](make(n), n)) + '\n';
	out`, ""},
	// What sites have remembered: reads, writes, calls, additions, in, delete and
	// accessors, of an object and of its prototype.
	"sites": {`
	function use(o) { let s = 0; o.b = o.a + 1; s += o.b + o.m() + ('c' in o ? 1 : 0) + (o.acc || 0); o.acc = 2; return s + (o.gone === undefined ? 10 : 100) }
	const fresh = () => { const o = {}; for (let i = 0; i < 60; i++) o['x' + i] = i; o.gone = 1; o.a = 1; o.b = 2; o.m = function () { return this.a }; o.c = 3;
	  Object.defineProperty(o, 'acc', {get() { return this.v | 0 }, set(v) { this.v = v }, configurable: true}); return o };
	let out = [];
	for (let turn = 0; turn < 40; turn++) {
	  const o = fresh(), kid = Object.create(o); let s = 0;
	  for (let i = 0; i < 60; i++) { s += use(o) + use(kid); delete o['x' + i]; if (i === 12) { delete o.gone; o.gone = 5; delete o.gone } }
	  delete o.c; s += use(o) + use(kid); o.x1 = 7; s += use(kid) + kid.x1;
	  out.push(s + Object.keys(o).join());
	}
	new Set(out).size + ' ' + out[0]`, ""},
	// The methods a loop asks for where the realm made them, one gone and the same
	// function there by another name.
	"iteration": {`
	const tries = [];
	const round = (what, f) => { try { tries[tries.length] = what + f() } catch (e) { tries[tries.length] = what + e.name } };
	const loop = v => { let s = 0; for (const x of v) s += x.length || x; return s };
	const cut = (p, a, b, c) => { for (let i = 0; i < 40; i++) p['q' + i] = i; const ks = Reflect.ownKeys(p); for (let i = 0; i < ks.length; i++) if (ks[i] !== a && ks[i] !== b && ks[i] !== c) delete p[ks[i]] };
	const m = new Map([[1, 2]]), st = new Set([5]), a = [1, 2, 3];
	for (let i = 0; i < 50; i++) loop(m) + loop(st) + loop(a);
	round('map ', () => loop(m)); cut(Map.prototype, 'entries', 'constructor'); round('map without ', () => loop(m)); round('entries ', () => loop(m.entries()));
	cut(Set.prototype, 'values', Symbol.iterator); round('set ', () => loop(st)); delete Set.prototype[Symbol.iterator]; round('set without ', () => loop(st));
	const {push, join} = Array.prototype; cut(Array.prototype, 'values', 'length', 'constructor'); round('array without ', () => loop(a)); round('spread ', () => [...a].length); round('values ', () => loop(a.values()));
	const mp = Object.getPrototypeOf(m.entries()); mp.other = mp.next; cut(mp, 'other'); round('next gone ', () => loop(m.entries()));
	join.call(tries)`, "map 2,map without TypeError,entries 2,set 5,set without TypeError,array without TypeError,spread TypeError,values 6,next gone TypeError"},
	// Global bindings keep their places.
	"globals": {`
	globalThis.g0 = 'zero'; const read = () => { try { return [g5, g0, late].join() } catch (e) { return typeof g5 + '!' } };
	let out = new Set();
	// g5 is where another binding would come to be were the marks taken out.
	for (let i = 0; i < 800; i++) { globalThis['t' + i] = i; if (i === 100) globalThis.g5 = 'five' }
	for (let i = 0; i < 300; i++) globalThis['u' + i] = 'u' + i;
	globalThis.late = 'late';
	for (let i = 0; i < 50; i++) out.add(read());
	for (let i = 0; i < 800; i++) { delete globalThis['t' + i]; out.add(read()) }
	for (let i = 0; i < 50; i++) out.add(read());
	delete globalThis.g5; out.add(read()); globalThis.g6 = 'six'; out.add(read() + g6); globalThis.g5 = 'again'; out.add(read());
	[...out].join(' ')`, "five,zero,late undefined! undefined!six again,zero,late"},
	// Functions, whose name and length are looked for at the first places, classes'
	// private names, arrays with index keys past their elements, a record of index
	// keys, and arguments.
	"kinds": {`
	let out = new Set();
	for (let turn = 0; turn < 40; turn++) {
	  const f = function (a, b) {}; for (let i = 0; i < 50; i++) f['p' + i] = i; f.last = 'l';
	  let s = f.length + f.name; for (let i = 0; i < 50; i++) delete f['p' + i]; s += f.length + f.name + f.last;
	  delete f.length; for (let i = 0; i < 50; i++) f['p' + i] = i; for (let i = 0; i < 50; i++) delete f['p' + i]; s += f.length + f.name + f.last + (new f() instanceof f);
	  delete f.name; delete f.last; for (let i = 0; i < 50; i++) { f['p' + i] = i; delete f['p' + i] } s += f.length + '[' + f.name + ']' + (new f() instanceof f);
	  class P { #x = 1; #y() { return 2 } read() { return this.#x + this.#y() + (#x in this) } } const p = new P;
	  for (let i = 0; i < 50; i++) p['q' + i] = i; for (let i = 0; i < 50; i++) { delete p['q' + i]; s += p.read() }
	  const a = [1, 2]; a[1e9] = 3; for (let i = 0; i < 50; i++) a[2e6 + i] = i; a.x = 'x'; a.length = 1; s += a.length + a.x + Object.keys(a);
	  const d = {}; for (let i = 0; i < 50; i++) d['n' + i] = i; for (let i = 100; i < 150; i++) d[i * 7] = i; for (let i = 0; i < 48; i++) { delete d['n' + i]; s += d[700 + i * 7] } d[5] = 5; s += Object.keys(d).length + d[5] + d.n49;
	  (function () { for (let i = 0; i < 50; i++) arguments['r' + i] = i; for (let i = 0; i < 50; i++) delete arguments['r' + i]; s += arguments.length + arguments[1]; delete arguments.length; s += arguments.length })(1, 2, 3);
	  out.add(s);
	}
	out.size + [...out][0].length + [...out][0]`, ""},
}

// Deletions while something is on its way through the properties, or has their
// places, change nothing of what a script sees: with the tables of most deleted
// ones made anew, and with every mark left where it is.
func TestDeletedPropertiesUnderway(t *testing.T) {
	t.Parallel()
	for name, c := range deletedPropsSrcs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var want string
			for _, m := range []struct {
				name   string
				keep   bool
				checks *heap.Checks
				steps  *heap.StepMode
			}{
				{"marks left", true, nil, nil},
				{"plain", false, nil, nil},
				{"stress", false, &heap.Checks{Poison: true, Stress: heap.StressMinor, Every: 7}, nil},
				{"steps", false, &heap.Checks{Poison: true, Stress: heap.StressMinor, Every: 25}, &heap.StepMode{On: true, Every: 1, Objects: 300, Hold: 5}},
			} {
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: m.checks, heapSteps: m.steps, keepDeleted: m.keep}})
				noGoCycles(t, r)
				got := stressRun(t, r, c.src)
				if n := r.test.compacted; (n >= 4) == (m.keep || name == "globals") {
					t.Fatalf("%s: %d tables made anew", m.name, n)
				}
				if m.keep {
					if want = got; c.want != "" && got != c.want {
						t.Fatalf("%s: got  %s\nwant %s", m.name, got, c.want)
					}
					continue
				}
				if got != want {
					a, b := strings.Split(got, "\n"), strings.Split(want, "\n")
					for i := range min(len(a), len(b)) {
						if a[i] != b[i] {
							t.Fatalf("%s: line %d is %.300s\nwant %.300s", m.name, i, a[i], b[i])
						}
					}
					t.Fatalf("%s: %d lines, want %d", m.name, len(a), len(b))
				}
			}
		})
	}
}
