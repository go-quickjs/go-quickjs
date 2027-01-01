package vm

import "testing"

// TestSpreadGetters: {...o} of an object with accessors reads its enumerable
// keys, those it had as the copy began, in order, each as it is when its turn
// comes: a getter may delete, add or redefine a later one. The answers are those
// of the steps the specification gives, made by script, whichever way the
// engine goes.
func TestSpreadGetters(t *testing.T) {
	t.Parallel()
	const src = `
const steps = o => { const t = {}; if (o != null) for (const k of Reflect.ownKeys(o)) { const d = Reflect.getOwnPropertyDescriptor(o, k); if (d && d.enumerable) t[k] = o[k] } return t };
const show = o => Reflect.ownKeys(o).map(k => { const d = Object.getOwnPropertyDescriptor(o, k); return String(k) + "=" + ("value" in d ? typeof d.value == "object" && d.value ? "{" + Object.keys(d.value) + "}" : String(d.value) : "accessor") + (d.enumerable ? "" : "!e") + (d.writable ? "" : "!w") }).join();
let log;
const sym = Symbol("s");
const makers = {
	plain: () => ({ a: 1, get b() { log.push("b"); return this.a + 1 }, c: 3 }),
	first: () => ({ get b() { return Object.keys(this).join("") }, c: 3 }),
	setterOnly: () => ({ a: 1, set b(v) { log.push("set") }, c: 3 }),
	both: () => ({ get b() { return 5 }, set b(v) { log.push("set") }, c: 3 }),
	two: () => ({ get a() { log.push("a"); return 1 }, x: 2, get b() { log.push("b"); return 3 } }),
	deletes: () => ({ get a() { delete this.c; return 1 }, b: 2, c: 3, d: 4 }),
	deletesNext: () => ({ get a() { delete this.b; return 1 }, b: 2, c: 3 }),
	deletesSelf: () => ({ get a() { delete this.a; return 1 }, b: 2, c: 3 }),
	deletesAndAdds: () => ({ get a() { delete this.b; this.b = 9; return 1 }, b: 2, c: 3 }),
	adds: () => ({ get a() { this.z = 9; return 1 }, b: 2 }),
	writes: () => ({ get a() { this.b = 9; return 1 }, b: 2 }),
	hides: () => ({ get a() { Object.defineProperty(this, "c", { enumerable: false }); return 1 }, b: 2, c: 3, d: 4 }),
	toGetter: () => ({ get a() { Object.defineProperty(this, "c", { get() { log.push("late"); return this.b } }); return 1 }, b: 2, c: 3 }),
	otherGetter: () => ({ get a() { Object.defineProperty(this, "b", { get() { return "new" } }); return 1 }, get b() { return "old" }, c: 3 }),
	toData: () => ({ get a() { Object.defineProperty(this, "b", { value: "data" }); return 1 }, get b() { return "old" }, c: 3 }),
	freezes: () => ({ get a() { Object.freeze(this); return 1 }, b: 2, get c() { return 3 } }),
	proto: () => ({ get a() { Object.setPrototypeOf(this, { b: 7, q: 1 }); delete this.b; return 1 }, b: 2, c: 3 }),
	throws: () => ({ a: 1, get b() { throw new RangeError("b") }, get c() { log.push("c") } }),
	symbol: () => ({ get a() { return 1 }, [sym]: 2, b: 3 }),
	symbolGetter: () => ({ a: 1, get [sym]() { log.push("sym"); return 2 }, b: 3 }),
	hidden: () => Object.defineProperty({ get a() { return 1 }, b: 2, c: 3 }, "b", { enumerable: false }),
	hiddenGetter: () => Object.defineProperty({ a: 1, c: 3 }, "b", { get() { log.push("hidden") }, configurable: true }),
	index: () => ({ get b() { return 1 }, 7: "seven", 1: "one", get 3() { return "three" } }),
	addsIndex: () => ({ get a() { this[0] = "zero"; return 1 }, b: 2 }),
	inherits: () => ({ __proto__: { get p() { log.push("p") } }, get a() { return 1 }, b: 2 }),
	dictionary: () => { const o = {}; for (let i = 0; i < 80; i++) o["k" + i] = i; for (let i = 0; i < 77; i++) delete o["k" + i]; Object.defineProperty(o, "g", { get() { delete this.k78; this.y = 1; return "g" }, enumerable: true, configurable: true }); o.last = 5; return o },
	many: () => { const o = {}; for (let i = 0; i < 40; i++) { const k = i; if (i % 3) o["k" + i] = i; else Object.defineProperty(o, "k" + i, { get() { log.push(k); if (k == 21) { delete this.k25; this.k26 = "w" } return -k }, enumerable: true, configurable: true }) } return o },
	collects: () => ({ get a() { delete this.b; const junk = []; for (let i = 0; i < 3000; i++) junk.push({ ["j" + i]: i }); return junk.length }, ["b" + Math.floor(1.5)]: 2, ["c" + Math.floor(2.5)]: { x: 1 } }),
	proxy: () => new Proxy({ get a() { return 1 }, b: 2, c: 3 }, { ownKeys(t) { log.push("ownKeys"); return Reflect.ownKeys(t) }, getOwnPropertyDescriptor(t, k) { log.push("desc " + k); return Reflect.getOwnPropertyDescriptor(t, k) }, get(t, k, r) { log.push("get " + k); if (k == "a") delete t.b; return Reflect.get(t, k, r) } }),
	class: () => { class A { x = 1; get y() { return 2 } } const a = new A; Object.defineProperty(a, "z", { get() { return this.x }, enumerable: true }); return a },
	array: () => Object.defineProperty([1, , 3], "g", { get() { return this.length }, enumerable: true }),
	function: () => Object.defineProperty(function f(a) {}, "g", { get() { return this.length }, enumerable: true }),
};
const run = f => { log = []; let r; try { r = show(f()) } catch (e) { r = e.name + " " + e.message } return r + " | " + log };
const bad = [];
let copies = 0;
for (const name in makers) for (let i = 0; i < 60; i++) {
	const want = run(() => steps(makers[name]())), got = run(() => ({ ...makers[name]() }));
	// After others, a key of the literal's own among those copied, and one after.
	const want2 = run(() => { const t = { b: "own", q: 0 }, s = steps(makers[name]()); for (const k of Reflect.ownKeys(s)) t[k] = s[k]; t.c = "last"; return t });
	const got2 = run(() => ({ b: "own", q: 0, ...makers[name](), c: "last" }));
	// The same object twice: the first copy's getters have changed it.
	const twice = f => run(() => { const o = makers[name](); return { one: f(o), two: f(o) } });
	const want3 = twice(steps), got3 = twice(o => ({ ...o }));
	copies += 4;
	for (const [g, w] of [[got, want], [got2, want2], [got3, want3]]) if (g !== w) { bad.push(name + " " + i + ": " + g + ", want " + w); break }
}
copies + " copies, " + bad.length + " wrong " + bad.slice(0, 4).join("; ")`
	for name, cfg := range map[string]Config{"native": Config{}.withNative(true), "table": Config{}.withNative(false), "jit": {JIT: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(v.String()), "7680 copies, 0 wrong "; got != want {
				t.Errorf("%s, want %s", got, want)
			}
		})
	}
}
