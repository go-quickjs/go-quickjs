//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"
)

// accessorFnsSetup's loops read and write accessors of more than one
// function: an object literal's, each object's closures of its own; the
// overrides of a class hierarchy, two, four and six of them; one put in
// place of another, or taken away, the layout the same; one that replaces
// itself with its value; ones that throw, leave native code, are arrows,
// bound, built-in or generators; and one read by a key.
const accessorFnsSetup = `
	function cell(v) { let n = v; return { get x() { return n }, set x(w) { n = w * 2 }, get self() { return typeof this.x === 'number' ? n + 1 : 0 } } }
	function own(n) { let s = 0; for (let i = 0; i < n; i++) { const c = cell(i); s += c.x + c.self } return s }
	function owned(n) { let s = 0; for (let i = 0; i < n; i++) { const c = cell(0); c.x = i; s += c.x } return s }
	class A { constructor(v) { this.v = v } get kind() { return 1 } set put(w) { this.v = w } }
	class B extends A { get kind() { return this.v } set put(w) { this.v = w + 1 } }
	class C extends A { get kind() { return this.v * 2 } set put(w) { this.v = -w } }
	class D extends B { get kind() { return this.v + 100 } }
	class E extends A { get kind() { return 'e' } }
	class F extends C { get kind() { return named(this) } }
	function named(o) { return o.v - 7 }
	const two = [new A(1), new B(5)], four = [new A(1), new B(5), new C(6), new D(8)], six = [new A(1), new B(5), new C(6), new D(8), new E(9), new F(3)]
	function kinds(os, n) { let s = 0; for (let i = 0; i < n; i++) s += os[i % os.length].kind; return s }
	function kinds2(n) { return kindsOf(two, n) }
	function kinds4(n) { return kindsOf4(four, n) }
	function kindsOf(os, n) { let s = 0; for (let i = 0; i < n; i++) s += os[i % os.length].kind; return s }
	function kindsOf4(os, n) { let s = 0; for (let i = 0; i < n; i++) s += os[i % os.length].kind; return s }
	function puts(n) { let s = 0; for (let i = 0; i < n; i++) { const o = four[i & 3]; const v = o.v; o.put = i; s += o.v; o.v = v } return s }
	function swapped(n) {
		const o = {}; let s = '';
		Object.defineProperty(o, 'p', { get() { return 1 }, set(v) {}, configurable: true });
		for (let i = 0; i < n; i++) {
			if (i % 8 === 5) Object.defineProperty(o, 'p', { get() { return i } });
			if (i % 8 === 6) Object.defineProperty(o, 'p', { get: undefined });
			if (i % 8 === 7) Object.defineProperty(o, 'p', { get: function f() { return typeof f } });
			s += o.p;
		}
		return s;
	}
	function lazy(n) { let s = 0; for (let i = 0; i < n; i++) { const o = { get v() { const w = { k: i }; Object.defineProperty(this, 'v', { value: w }); return w } }; s += o.v.k + o.v.k } return s }
	function throwing(n) { let s = 0; for (let i = 0; i < n; i++) { const o = { get v() { if (i % 7 === 3) throw new RangeError('at ' + i); return i }, set v(w) { if (w % 5 === 2) throw new TypeError('to ' + w) } }; try { s += o.v; o.v = i } catch (e) { s += e.message.length } } return s }
	function leaving(n) { let s = 0; for (let i = 0; i < n; i++) { const o = { get v() { const q = i % 50 === 49 ? 'q' : 1; return q + 1 } }; const v = o.v; s += typeof v === 'string' ? 1000 : v } return s }
	function others(n) {
		let s = 0;
		for (let i = 0; i < n; i++) {
			const o = {};
			const get = [() => i, function () { return i + this.z }.bind({ z: 2 }), Array.prototype.indexOf, function* () { yield i }, function () { return i }, class { }][i % 6];
			Object.defineProperty(o, 'g', { get });
			try { const v = o.g; s += typeof v === 'number' ? v : 0.5 } catch (e) { s += e instanceof TypeError ? 0.25 : 1e9 }
		}
		return s;
	}
	function keyed(n) { let s = 0; const ks = ['x', 'x']; for (let i = 0; i < n; i++) s += cell(i)[ks[i & 1]]; return s }
	function reads(o) { return o.x + 1 }
	function inlined(n) { let s = 0; for (let i = 0; i < n; i++) s += reads(cell(i)); return s }
	function reads2(o) { return o.kind }
	function inlined2(n) { let s = 0; for (let i = 0; i < n; i++) s += reads2(two[i & 1]); return s }
	function method(n) { let s = 0; for (let i = 0; i < n; i++) { const o = { get m() { return function (a) { return a + i } } }; s += o.m(1) } return s }`

// A site that has met accessors of several functions calls the one its
// property has natively, by its code -- the closures of its own an object
// literal gives each object -- or its object, a class hierarchy's
// overrides, or through its link past those it checks: as V8's code calls
// the accessor its feedback's handler loads. The second function had made
// the site megamorphic for good, its every read and write a call of Go,
// 1.2 times the interpreter's time for an object literal's getter. What
// native code calls none of -- an arrow, a bound function, a built-in, a
// generator's, a pair without the function -- is Go's. Every answer is
// the interpreter's, with the collector idle and marking.
func TestJITAccessorFunctions(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			rounds := []string{}
			for range 10 {
				rounds = append(rounds, `own(60)`, `owned(60)`, `kinds2(60)`, `kinds4(60)`, `kinds(six, 60)`, `puts(60)`, `swapped(40)`, `lazy(40)`,
					`throwing(40)`, `leaving(100)`, `others(60)`, `keyed(40)`, `inlined(60)`, `inlined2(60)`, `method(40)`)
			}
			r := jitAgreesForTest(t, accessorFnsSetup, rounds...)
			r.SetJITReport(true)
			defer holdCollectorNow(t)()
			for _, c := range []struct{ run, want string }{
				{"own(2000)", "4000000"}, {"owned(2000)", "3998000"}, {"kinds2(2000)", "6000"}, {"kinds4(2000)", "63000"},
				{"puts(2000)", "1000000"}, {"inlined(2000)", "2001000"}, {"inlined2(2000)", "6000"},
			} {
				run := func() RegNativeStats {
					if v, err := r.Run(compileForTest(t, "''+"+c.run)); err != nil || r.strGo(v.String()) != c.want {
						t.Fatalf("%s = %s, %v; want %s", c.run, r.strGo(v.String()), err, c.want)
					}
					return r.RegNativeStats()
				}
				// Twice for the code to be compiled for what it met.
				run()
				before := run()
				st := run()
				if n := st.GoCalls - before.GoCalls; n > 20 || st.Hosts-before.Hosts > 2 || st.Guards != before.Guards {
					t.Errorf("%s: %d calls of Go, %d exits, %d guard failures; want hardly any: %v", c.run, n, st.Hosts-before.Hosts, st.Guards-before.Guards, st.GoCallOps)
				}
			}
		})
	}
}

// TestJITAccessorsMadeAnewAfterCollections runs loops that read, by a name
// or by a key, or write an accessor of the objects they make, with a major
// collection every hundred objects, which takes their getters: the site
// keeps what it learned by the getters' code. It had known a getter by the
// object, forgotten with it, the next object's learned as the site's first
// and failed at by the object after that, until the site was given up, each
// read and write a call of Go for good. Afterwards the loops call Go hardly
// ever and leave native code nowhere, and few guards have failed.
func TestJITAccessorsMadeAnewAfterCollections(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ run, want string }{
		{"read", "1999000"}, {"written", "3998000"}, {"inlined", "2001000"}, {"byKey", "1999000"}, {"either", "1998000"},
	} {
		t.Run(c.run, func(t *testing.T) {
			t.Parallel()
			// The native handlers whatever QJS_NONATIVE says: they alone
			// record what an element read's key is (jitLatticeMake), which
			// the read by a key is compiled for.
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			run := func(n, every int) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, fmt.Sprintf("''+%s(%d, %d)", c.run, n, every)))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			r.SetProp(Obj(r.Global()), r.Intern("collect"), r.NewFunction("collect", 0, func(*Runtime, Value, []Value) (Value, error) {
				r.heap.RequestMajorGC()
				return Undefined, nil
			}))
			if _, err := r.Run(compileForTest(t, `
				function cell(v) { let n = v; return { get x() { return n }, set x(w) { n = w * 2 } } }
				function less(v) { let n = v; return { get x() { return n - 1 }, set x(w) { n = w } } }
				function read(n, m) { let s = 0; for (let i = 0; i < n; i++) { s += cell(i).x; if (m && i % m === m - 1) collect() } return s }
				function written(n, m) { let s = 0; for (let i = 0; i < n; i++) { const c = cell(0); c.x = i; s += c.x; if (m && i % m === m - 1) collect() } return s }
				function reads(o) { return o.x + 1 }
				function inlined(n, m) { let s = 0; for (let i = 0; i < n; i++) { s += reads(cell(i)); if (m && i % m === m - 1) collect() } return s }
				function byKey(n, m) { let s = 0; const ks = ['x', 'x']; for (let i = 0; i < n; i++) { s += cell(i)[ks[i & 1]]; if (m && i % m === m - 1) collect() } return s }
				function either(n, m) { let s = 0; for (let i = 0; i < n; i++) { s += (i & 1 ? less : cell)(i).x; if (m && i % m === m - 1) collect() } return s }`)); err != nil {
				t.Fatal(err)
			}
			for range 20 {
				run(200, 100)
			}
			warm := r.RegNativeStats()
			if warm.Guards > 6 {
				t.Errorf("%d guards failed over 40 collections; want a few", warm.Guards)
			}
			defer holdCollectorNow(t)()
			r.SetJITReport(true)
			run(2000, 0)
			before := r.RegNativeStats()
			if got := run(2000, 0); got != c.want {
				t.Errorf("answers %s, want %s", got, c.want)
			}
			st := r.RegNativeStats()
			if n := st.GoCalls - before.GoCalls; n > 20 || st.Hosts-before.Hosts > 2 || st.Guards != before.Guards {
				t.Errorf("%d calls of Go, %d exits, %d guard failures; want hardly any: %v", n, st.Hosts-before.Hosts, st.Guards-before.Guards, st.GoCallOps)
			}
		})
	}
}

// TestJITAccessorByCodeIsTheObjectsOwn reads and writes, in code compiled for
// accessors by their code, objects of one layout whose accessors are
// closures of one function: each runs with what its own object's captured,
// and one of another realm in its own. The functions the code was compiled
// for are dead by then.
func TestJITAccessorByCodeIsTheObjectsOwn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	maker := compileForTest(t, `(function (v) { let n = v; return [function () { return who + n }, function (w) { n = w + who }] })`)
	for _, in := range []struct {
		re        *Realm
		who, name string
	}{{r.Realm, "a", "ours"}, {keepRealm(t, r), "b", "theirs"}} {
		if _, err := r.RunIn(in.re, compileForTest(t, "globalThis.who = '"+in.who+"'")); err != nil {
			t.Fatal(err)
		}
		f, err := r.RunIn(in.re, maker)
		if err == nil {
			err = r.SetProp(Obj(r.Global()), r.Intern(in.name), f)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	run(`function object([get, set]) { const o = {}; Object.defineProperty(o, 'x', { get, set }); return o }
		function here(v) { return object(ours(v)) }
		function there(v) { return object(theirs(v)) }
		function each(os) { let s = ''; for (let i = 0; i < os.length; i++) { const o = os[i]; s += o.x; o.x = i; s += o.x + ' ' } return s }
		function made(n) { const os = []; for (let i = 0; i < n; i++) os.push(here(i)); return each(os).length }; ''`)
	for range 40 {
		run("for (let i = 0; i < 10; i++) made(20); ''")
		r.heap.RequestMajorGC()
	}
	run("for (let i = 0; i < 100; i++) made(20); ''")
	before := r.RegNativeStats()
	if got, want := run("each([here(7), here(8), here('z')])"), "a7a0a a8a1a aza2a "; got != want {
		t.Errorf("objects of one realm: %q, want %q", got, want)
	}
	if st := r.RegNativeStats(); st.Guards != before.Guards || st.Entries == before.Entries {
		t.Errorf("%d guards failed, %d entries; want none, in native code", st.Guards-before.Guards, st.Entries-before.Entries)
	}
	for range 30 {
		if got, want := run("each([here(7), there(8), here('z'), there(9)])"), "a7a0a b8b1b aza2a b9b3b "; got != want {
			t.Fatalf("objects of two realms: %q, want %q", got, want)
		}
	}
}

// TestJITAccessorsKeepNoOtherRealm has one function read an accessor of
// objects that two realms made, one after another, each of which the host
// then drops: what the read learned of their getters holds no template of
// theirs, which would keep the realm for as long as the function that reads
// is in use. A read of its own realm's objects holds one of their getter.
func TestJITAccessorsKeepNoOtherRealm(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	run := func(re *Realm, src string) Value {
		t.Helper()
		v, err := r.RunIn(re, compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	const objects = `(function () {
		const os = [], mk = v => { let n = v; return { get x() { return n } } }
		for (let i = 0; i < 300; i++) os.push(mk(i))
		return os })()`
	run(r.Realm, `function read(os) { let s = 0; for (let i = 0; i < 300; i++) s += os[i].x; return s }
		function readOurs(os) { let s = 0; for (let i = 0; i < 300; i++) s += os[i].x; return s }
		function many(read, os) { for (let i = 0; i < 20; i++) if (read(os) !== 44850) throw new Error('wrong') }`)
	templates := func() (ours, others int) {
		for _, e := range r.jit.regCache {
			if e.life == nil {
				continue
			}
			for i := range e.life.poly {
				fns := slices.Clone(e.life.poly[i].accessorFns)
				for _, a := range e.life.poly[i].accessors {
					fns = append(fns, a.jitAccessorFn)
				}
				for _, f := range fns {
					if cl := (*closure)(f.tmpl); cl == nil {
						continue
					} else if cl.realm == r.Realm {
						ours++
					} else {
						others++
					}
				}
			}
		}
		return ours, others
	}
	for range 2 {
		re, drop := rootedRealm(r)
		os := run(re, objects)
		if err := r.SetProp(Obj(r.Global()), r.Intern("theirs"), os); err != nil {
			t.Fatal(err)
		}
		run(r.Realm, `many(read, theirs); theirs = null`)
		drop()
		if ours, others := templates(); ours != 0 || others != 0 {
			t.Errorf("the read holds %d templates of its realm's getters and %d of another's; want none", ours, others)
		}
	}
	run(r.Realm, `many(readOurs, `+objects+`)`)
	if ours, others := templates(); ours == 0 || others != 0 {
		t.Errorf("the reads hold %d templates of their realm's getters and %d of another's; want some and none", ours, others)
	}
}
