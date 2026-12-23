package vm

import "testing"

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

// superRetrySource makes run(n), of a class of form's and parent's own code:
// n constructions, the first super() of every other one of which throws, or
// calls super() again, and what they came to, each answer once: how many
// objects the parent was given and how many of them were different, whether
// the last was the construction's -- where a super() ran inside another,
// that one's -- and its properties.
func superRetrySource(form, parent string) string {
	return `(() => {
		let seen = [], fail = 0, then = null;
		const note = o => {
			seen.push(o);
			if (then) { const f = then; then = null; f() }
			if (fail) { fail = 0; throw 1 }
		};
		class D extends (` + parent + `) { ` + form + ` }
		return n => {
			const out = new Set();
			for (let i = 0; i < n; i++) {
				seen = [];
				fail = i & 1;
				const o = new D(i);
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

// superRetryRun runs every form over every parent in a runtime make makes,
// n constructions three times over, and gives check, where there is one,
// each runtime after.
func superRetryRun(t *testing.T, make func() *Runtime, n int, check func(t *testing.T, r *Runtime, form, parent string)) {
	t.Helper()
	for _, f := range superRetryForms {
		for _, p := range superRetryParents {
			r := make()
			run, err := r.Run(compileForTest(t, superRetrySource(f.src, p.src)))
			if err != nil {
				t.Fatalf("%s, %s: %v", f.name, p.name, err)
			}
			keys := p.keys + ",z"
			want := "1,1,true,true," + keys + " 2,2,true,true," + keys
			for range 3 {
				v, err := r.Call(run, Undefined, []Value{Int(n)})
				if err != nil {
					t.Errorf("%s, %s: %v", f.name, p.name, err)
					break
				}
				if got := v.String().Go(); got != want {
					t.Errorf("%s, %s: %q, want %q", f.name, p.name, got, want)
					break
				}
			}
			if check != nil {
				check(t, r, f.name, p.name)
			}
			r.Close()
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
		if got, want := v.String().Go(), "1,2,TypeError,true,3,RangeError,true,true"; got != want {
			t.Errorf("native=%v: %q, want %q", native, got, want)
		}
	}
}
