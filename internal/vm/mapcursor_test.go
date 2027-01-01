package vm

import (
	"runtime"
	"testing"
)

// mapCursorSetup's rounds walk Maps, Sets and their iterators with for...of,
// spreads, patterns and yield*, with the methods a loop looks up as they were
// made, and with each replaced, shadowed, made a getter or taken away, on the
// object, its prototype and the prototypes above, and put back; loops inside
// loops, left by a break and a throw; a collection changed as it is walked; and
// collections inside. log holds which replacement ran, how often.
const mapCursorSetup = `
const M = () => new Map([[1, 'a'], [2, 'b']]), S = () => new Set(['x', 'y'])
const walk = it => { let s = ''; for (const v of it) s += v + ';'; return s }
const all = () => [M(), S(), M().keys(), M().values(), M().entries(), S().values(), S().entries()].map(walk).join(' ')
const MI = Object.getPrototypeOf(M().keys()), SI = Object.getPrototypeOf(S().keys()), I = Object.getPrototypeOf(MI)
const kept = (o, k, f) => {
	const d = Object.getOwnPropertyDescriptor(o, k); f()
	try { return all() } finally { if (d) Object.defineProperty(o, k, d); else delete o[k] }
}
let log = ''
const rounds = {
	plain: () => all(),
	own: () => {
		const m = M(), s = S(), it = M().keys(), n = M().keys()
		m[Symbol.iterator] = function* () { yield 'own' }; s[Symbol.iterator] = () => m.keys()
		it[Symbol.iterator] = () => S().values(); n.next = () => ({ done: true })
		return [m, s, it, n].map(walk).join(' ')
	},
	other: () => { const m = M(), it = M().keys(); m.p = 1; it.p = 1; return walk(m) + walk(it) },
	sub: () => {
		class A extends Map {} class B extends Set { *[Symbol.iterator]() { yield 'sub'; yield* super.values() } }
		return walk(new A([[1, 2]])) + walk(new B(['x']))
	},
	mapIter: () => kept(Map.prototype, Symbol.iterator, () => { Map.prototype[Symbol.iterator] = Map.prototype.keys }),
	setIter: () => kept(Set.prototype, Symbol.iterator, () => { Object.defineProperty(Set.prototype, Symbol.iterator, { get() { log += 'g'; return Set.prototype.entries }, configurable: true }) }),
	mapNext: () => { const n = MI.next; return kept(MI, 'next', () => { MI.next = function () { log += 'n'; return n.call(this) } }) },
	setNext: () => { const n = SI.next; return kept(SI, 'next', () => { Object.defineProperty(SI, 'next', { get() { log += 'N'; return n }, configurable: true }) }) },
	shadowed: () => kept(MI, Symbol.iterator, () => { MI[Symbol.iterator] = function () { log += 's'; return this } }),
	above: () => { const f = I[Symbol.iterator]; return kept(I, Symbol.iterator, () => { Object.defineProperty(I, Symbol.iterator, { value() { log += 'a'; return this }, configurable: true, writable: true }) }) },
	proto: () => { Object.setPrototypeOf(SI, { [Symbol.iterator]() { log += 'p'; return this } }); try { return all() } finally { Object.setPrototypeOf(SI, I) } },
	gone: () => { const d = Object.getOwnPropertyDescriptor(I, Symbol.iterator); delete I[Symbol.iterator]
		try { return all() } catch (e) { return e.name } finally { Object.defineProperty(I, Symbol.iterator, d) } },
	nested: () => { let s = ''; const m = M(), t = S(); for (const [k, v] of m) for (const x of t) { for (const y of t.values()) { s += k + v + x + y; break } } return s },
	thrown: () => { let s = ''; const t = S(); for (const x of t) { try { for (const y of t) { s += x + y; throw 0 } } catch { for (const z of t) s += z } } return s },
	changed: () => { const t = new Set([1]); let s = ''; for (const x of t) { s += x; if (x < 5) t.add(x + 1); t.delete(x) } return s + t.size },
	twice: () => { const it = S().values(); let s = ''; for (const x of it) { s += x; for (const y of it) s += y } return s + walk(it) },
	spread: () => [...M()].join('|') + [...S()] + Array.from(M().values()) + new Set(M().keys()).size + (([a, b]) => a + b)(S()),
	proxied: () => { try { return walk(new Proxy(S(), {})) } catch (e) { return e.name } },
	generator: () => { function* g() { yield* S(); yield* M().keys() } return walk(g()) },
	collected: () => { let s = ''; for (const x of S()) { collect(); for (const y of M().values()) { s += x + y; collect() } } return s },
}
`

// mapCursorWant is each round's answer and log, Node's (v22.22.1).
var mapCursorWant = [][2]string{
	{"plain", "1,a;2,b; x;y; 1;2; a;b; 1,a;2,b; x;y; x,x;y,y;/"},
	{"own", "own; 1;2; x;y; /"},
	{"other", "1,a;2,b;1;2;/"},
	{"sub", "1,2;sub;x;/"},
	{"mapIter", "1;2; x;y; 1;2; a;b; 1,a;2,b; x;y; x,x;y,y;/"},
	{"setIter", "1,a;2,b; x,x;y,y; 1;2; a;b; 1,a;2,b; x;y; x,x;y,y;/g"},
	{"mapNext", "1,a;2,b; x;y; 1;2; a;b; 1,a;2,b; x;y; x,x;y,y;/nnnnnnnnnnnn"},
	{"setNext", "1,a;2,b; x;y; 1;2; a;b; 1,a;2,b; x;y; x,x;y,y;/NNN"},
	{"shadowed", "1,a;2,b; x;y; 1;2; a;b; 1,a;2,b; x;y; x,x;y,y;/sss"},
	{"above", "1,a;2,b; x;y; 1;2; a;b; 1,a;2,b; x;y; x,x;y,y;/aaaaa"},
	{"proto", "1,a;2,b; x;y; 1;2; a;b; 1,a;2,b; x;y; x,x;y,y;/pp"},
	{"gone", "TypeError/"},
	{"nested", "1axx1ayx2bxx2byx/"},
	{"thrown", "xxxyyxxy/"},
	{"changed", "123450/"},
	{"twice", "xy/"},
	{"spread", "1,a|2,bx,ya,b2xy/"},
	{"proxied", "TypeError/"},
	{"generator", "x;y;1;2;/"},
	{"collected", "xaxbyayb/"},
}

// A loop over a Map, a Set or their iterators looks up and calls nothing while
// what it would look up is the intrinsics (mapCursorOf), and sees each change
// of them: every round answers as Node does, three times over.
func TestMapCursor(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	mapCursorCollect(r)
	if _, err := r.Run(compileForTest(t, mapCursorSetup)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		for _, w := range mapCursorWant {
			v, err := r.Run(compileForTest(t, "log = ''; rounds."+w[0]+"() + '/' + log"))
			if err != nil {
				t.Fatalf("%s: %v", w[0], err)
			}
			if got := r.strGo(v.String()); got != w[1] {
				t.Errorf("%s = %s, want %s", w[0], got, w[1])
			}
		}
	}
}

// mapCursorCollect gives r's scripts collect(), which asks for a major
// collection.
func mapCursorCollect(r *Runtime) {
	r.objSetOwnRaw(r.global, r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0,
		func(r *Runtime, _ Value, _ []Value) (Value, error) {
			r.heap.RequestMajorGC()
			return Undefined, nil
		})), propDefault)
}

// The cursor a loop over a Set has released the next loop takes, and one over
// an array too; one whose loop is under way it does not.
func TestMapCursorTaken(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.cursorTurn = 0 // or a poisoned heap has every other loop make its own
	v, err := r.Run(compileForTest(t, `const s = new Set([1]), m = new Map([[1, 2]]), keys = m.keys(); [s, m, keys, m.entries(), [1]]`))
	if err != nil {
		t.Fatal(err)
	}
	start := func(i int) Value {
		t.Helper()
		c, err := r.startForOf(r.objElems(v.Object())[i])
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	end := func(c Value) {
		t.Helper()
		for more := true; more; {
			_, next, err := r.iterNext(c)
			if err != nil {
				t.Fatal(err)
			}
			more = next
		}
		r.loopEnded(c)
	}
	defer runtime.KeepAlive(r.NewHostRoot(v))
	first := start(0)
	if st := r.cursorOf(first); st.mapStep == nil || !st.next.isObjPtr(r.mapWalks[1].next) {
		t.Fatal("a loop over a Set is not of mapCursorOf's cursor")
	}
	second := start(2)
	if second.Object() == first.Object() {
		t.Fatal("a loop took a cursor whose loop had not finished")
	}
	end(second)
	for i, what := range []string{"a Set", "a Map", "a Map's keys", "a Map's entries", "an array"} {
		c := start(i)
		if c.Object() != second.Object() {
			t.Errorf("a loop over %s did not take the cursor released", what)
		}
		if (i == 1 || i == 3) && r.cursorOf(c).mapStep != nil {
			t.Errorf("%s: a cursor of entries is stepped as one of values", what)
		}
		end(c)
	}
}
