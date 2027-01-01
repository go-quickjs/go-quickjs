package vm

import (
	"slices"
	"testing"
)

// superRetryForms are constructors that call super() again once one threw,
// or while one runs, and superRetryParents the classes they extend, with
// the properties an instance gets of each. Each parent notes the objects
// its constructor is given (note) and throws at its first of a
// construction where fail is set.
var (
	superRetryForms = []struct{ name, src string }{
		{"catch", `constructor(x) { try { super(x) } catch (e) { super(x + 1) } this.z = 1 }`},
		{"after", `constructor(x) { let ok = false; try { super(x); ok = true } catch (e) { } if (!ok) super(x + 1); this.z = 1 }`},
		{"loop", `constructor(x) { for (;;) try { super(x); break } catch (e) { x++ } this.z = 1 }`},
		{"finally", `constructor(x) { let ok = false; try { super(x); ok = true } finally { if (!ok) { super(x); this.z = 1; return } } this.z = 1 }`},
		{"nested", `constructor(x) { try { try { super(x) } finally { x++ } } catch (e) { super(x) } this.z = 1 }`},
		{"spread", `constructor(...a) { try { super(...a) } catch (e) { super(...a) } this.z = 1 }`},
		{"arrow", `constructor(x) { const s = () => super(x); try { s() } catch (e) { s() } this.z = 1 }`},
		{"shared", `constructor(x) { const t = () => this; try { super(x) } catch (e) { super(x) } t().z = 1 }`},
		{"hot", `constructor(x) { let s = 0; try { super(x) } catch (e) { for (let i = 0; i < 30; i++) s += i; super(s) } this.z = 1 }`},
		{"fields", `z = 1; constructor(x) { try { super(x) } catch (e) { super(x) } }`},
		{"arrowfirst", `constructor(x) { const s = () => super(x); try { s() } catch (e) { super(x + 1) } this.z = 1 }`},
		{"arrowlast", `constructor(x) { const s = () => super(x + 1); try { super(x) } catch (e) { s() } this.z = 1 }`},
		{"arrowcatch", `constructor(x) { const s = () => { try { super(x) } catch (e) { super(x + 1) } }; s(); this.z = 1 }`},
		{"arrowloop", `constructor(x) { const s = () => { for (;;) try { super(x); return } catch (e) { x++ } }; s(); this.z = 1 }`},
		{"arrowhot", `constructor(x) { const s = () => super(x); let n = 0; try { s() } catch (e) { for (let i = 0; i < 30; i++) n += i; super(n) } this.z = 1 }`},
		{"called", `constructor(x) { const s = f => f(); try { super(x) } catch (e) { try { s(() => { throw e }) } catch (e) { super(x) } } this.z = 1 }`},
		{"forof", `constructor(x) { for (const y of [x, x + 1, x + 2]) { try { super(y); break } catch (e) { } } this.z = 1 }`},
		{"close", `constructor(x) { try { for (const y of [x]) super(y) } catch (e) { super(x) } this.z = 1 }`},
		{"closegen", `constructor(x) { let c = 0; try { for (const y of (function* () { try { yield x } finally { c++ } })()) super(y) } catch (e) { super(c) } this.z = 1 }`},
		{"pattern", `constructor(x) { try { const [a = super(x)] = [] } catch (e) { super(x) } this.z = 1 }`},
		{"argument", `constructor(x) { try { note.call(null, super(x)); seen.pop() } catch (e) { super(x) } this.z = 1 }`},
		{"args", `constructor(x) { const f = () => { throw 1 }; try { super(f()) } catch (e) { try { super(x) } catch (e) { try { super(f()) } catch (e) { super(x + 1) } } } this.z = 1 }`},
		{"manyargs", `constructor(x) { try { super(x, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18) } catch (e) { super(x, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18) } this.z = 1 }`},
		{"rethrow", `constructor(x) { try { try { super(x) } catch (e) { throw e } } catch (e) { super(x) } this.z = 1 }`},
		{"finallies", `constructor(x) { let k = 0; for (let i = 0; i < 3; i++) { try { if (k < 1) { super(x); k = 1 } } catch (e) { continue } finally { x++ } } this.z = 1 }`},
		{"inside", `constructor(x) { let ok = false; if (fail) { fail = 0; then = () => { super(x + 1); ok = true } } try { super(x) } catch (e) { if (!ok) throw e } this.z = 1 }`},
	}
	superRetryParents = []struct{ name, src, keys string }{
		{"function", `function (x) { this.a = x; note(this) }`, "a"},
		{"class", `class { constructor(x) { this.a = x; note(this) } }`, "a"},
		{"private", `class { #p = 1; constructor(x) { this.a = x; note(this); this.#p++ } }`, "a"},
		{"fields", `class { f = (note(this), 1); g = 2 }`, "f,g"},
		{"derived", `class extends (class { constructor(x) { this.a = x } }) { constructor(x) { super(x); note(this); this.m = 1 } }`, "a,m"},
		{"default", `class extends (class { constructor(x) { this.a = x; note(this) } }) { }`, "a"},
	}
)

// superRetryArounds are the ways a construction is reached: from a loop, a
// generator, an async function before its first await, by a class that
// extends the one that calls super() again, with a constructor of its own
// or none, whose own object that one's is then not, by a constructor's
// throw caught outside it, and by Reflect.construct.
var superRetryArounds = []struct{ name, src string }{
	{"plain", `i => new D(i)`},
	{"generator", `(() => { const g = (function* () { let i = yield; for (;;) i = yield new D(i) })(); g.next(); return i => g.next(i).value })()`},
	{"async", `i => { let o; (async () => { o = new D(i); await 0 })(); return o }`},
	{"derived", `(() => { class E extends D { constructor(x) { super(x) } } return i => fixed(new E(i), E) })()`},
	{"default", `(() => { class E extends D { } return i => fixed(new E(i), E) })()`},
	{"reflect", `i => Reflect.construct(D, [i], D)`},
}

// superRetrySource makes run(n), of a class of form's and parent's own code:
// n constructions, the first super() of every other one of which throws, or
// calls super() again, and what they came to, each answer once: how many
// objects the parent was given and how many of them were different, whether
// the last was the construction's -- where a super() ran inside another,
// that one's -- and its properties.
func superRetrySource(form, parent, around string) string {
	return `(() => {
		let seen = [], fail = 0, then = null;
		const note = o => {
			seen.push(o);
			if (then) { const f = then; then = null; f() }
			if (fail) { fail = 0; throw 1 }
		};
		class D extends (` + parent + `) { ` + form + ` }
		const fixed = (o, E) => {
			if (Object.getPrototypeOf(o) !== E.prototype) throw new Error('not of new.target');
			return Object.setPrototypeOf(o, D.prototype);
		};
		const make = ` + around + `;
		return n => {
			const out = new Set();
			for (let i = 0; i < n; i++) {
				seen = [];
				fail = i & 1;
				const o = make(i);
				out.add([seen.length, new Set(seen).size, o === seen[seen.length - 1], Object.getPrototypeOf(o) === D.prototype, Object.keys(o)].join());
			}
			return [...out].join(' ');
		};
	})()`
}

// Each super() of a constructor makes an object of its own: the one after a
// super() that threw, whose parent's constructor had given its object to
// someone or had put a private name on it, and one that runs while another
// does -- for every kind of parent that is code, in every form a
// constructor can call it again in. The second had been given the first's
// object: an instance the program had seen fail came back as another's, a
// field's second definition of a private name threw.
func TestSuperRetry(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		t.Run(map[bool]string{true: "native", false: "gotable"}[native], func(t *testing.T) {
			t.Parallel()
			superRetryRun(t, func() *Runtime { return newTestRuntime(t, Config{}.withNative(native)) }, 40, nil)
		})
	}
}

// superRetryRun runs every form over every parent, reached from a loop, and
// some over a class reached in every other way (superRetryArounds), n
// constructions three times over, in runtimes make makes: one for a form's
// parents, one for the forms reached in one of the other ways. check, where
// there is one, is given each of the first after.
func superRetryRun(t *testing.T, make func() *Runtime, n int, check func(t *testing.T, r *Runtime, form string)) {
	t.Helper()
	one := func(r *Runtime, around, form, parent int) {
		a, f, p := superRetryArounds[around], superRetryForms[form], superRetryParents[parent]
		name := a.name + ", " + f.name + ", " + p.name
		run, err := r.Run(compileForTest(t, superRetrySource(f.src, p.src, a.src)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// The program's functions live until the runtime is closed, for check
		// to count what the JIT knows of them.
		keepValue(t, r, run)
		keys := p.keys + ",z"
		want := "1,1,true,true," + keys + " 2,2,true,true," + keys
		for range 3 {
			v, err := r.Call(run, Undefined, []Value{Int(n)})
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("%s: %q, want %q", name, got, want)
				return
			}
		}
	}
	for form, f := range superRetryForms {
		r := make()
		for parent := range superRetryParents {
			one(r, 0, form, parent)
		}
		if check != nil {
			check(t, r, f.name)
		}
		r.Close()
	}
	for around := 1; around < len(superRetryArounds); around++ {
		r := make()
		for form, f := range superRetryForms {
			if slices.Contains([]string{"catch", "loop", "arrow", "arrowfirst", "closegen", "manyargs", "finallies"}, f.name) {
				one(r, around, form, 1)
			}
		}
		r.Close()
	}
}

// An async arrow calls super() again once it has awaited, the constructor
// having returned: the second makes an object of its own, which becomes
// the constructor's this.
func TestSuperRetryAwait(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		for _, jit := range []bool{true, false} {
			r := newTestRuntime(t, Config{JIT: jit}.withNative(native))
			defer r.Close()
			if _, err := r.Run(compileForTest(t, `
				let fail = 0, seen, out = new Set();
				class P { constructor(x) { this.a = x; seen.push(this); if (fail) { fail = 0; throw 1 } } }
				class D extends P { constructor(x) {
					const s = async () => { try { super(x) } catch (e) { await 0; super(x) } this.z = 1 };
					return { done: s(), get: () => this };
				} }
				(async () => {
					for (let i = 0; i < 200; i++) {
						seen = [];
						fail = i & 1;
						const o = new D(i);
						await o.done;
						out.add([seen.length, new Set(seen).size, o.get() === seen[seen.length - 1], o.get() instanceof D, Object.keys(o.get())].join());
					}
				})()`)); err != nil {
				t.Fatal(err)
			}
			if err := r.runMicrotasks(); err != nil {
				t.Fatal(err)
			}
			v, err := r.Run(compileForTest(t, `[...out].join(' ')`))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(v.String()), "1,1,true,true,a,z 2,2,true,true,a,z"; got != want {
				t.Errorf("native=%v jit=%v: %q, want %q", native, jit, got, want)
			}
		}
	}
}

// What a super() with a built-in parent makes after one that threw is the
// built-in's, on new.target's prototype.
func TestSuperRetryNative(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{}.withNative(native))
		defer r.Close()
		v, err := r.Run(compileForTest(t, `
			class M extends Map { constructor(x) { try { super(x) } catch (e) { super([[1, 2]]); this.e = e.name } } }
			class A extends Array { constructor(x) { try { super(x) } catch (e) { super(3); this.e = e.name } } }
			const out = new Set();
			for (let i = 0; i < 20; i++) {
				const m = new M(1), a = new A(-1);
				out.add([m.size, m.get(1), m.e, m instanceof M, a.length, a.e, a instanceof A, Array.isArray(a)].join());
			}
			[...out].join(' ')`))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(v.String()), "1,2,TypeError,true,3,RangeError,true,true"; got != want {
			t.Errorf("native=%v: %q, want %q", native, got, want)
		}
	}
}
