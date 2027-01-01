//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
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
