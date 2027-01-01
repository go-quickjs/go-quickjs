//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// instanceOfLayoutsSrc asks instanceof of constructors a parameter holds,
// at sites of its own for each test, each warm before what must be seen
// changes: a constructor of every kind and what is none; a
// Symbol.hasInstance of its own, a parent's, a getter; its prototype
// property assigned, no object, or fixed; its own prototype changed; the
// value a proxy, or one behind another; properties added; and constructors
// of more layouts than the code keeps.
const instanceOfLayoutsSrc = `// Each test is run in a runtime of its own, where its sites know its
// constructors alone; what says, warm, what they answer, or what they throw.
const loops = 400, tests = []
const is = function (v, C) { return v instanceof C }
const all = function (vs, C) { let s = ''; for (let i = 0; i < vs.length; i++) s += is(vs[i], C) ? 1 : 0; return s }
const at = function (vs, C, n) {
  let r
  for (let i = 0; i < n; i++) try { r = all(vs, C) } catch (e) { r = e.constructor.name }
  return r
}
const test = (name, f) => tests.push(() => name + ' ' + f().join())
function F() { this.f = 1 }
function G() { this.g = 1 }
G.of = 1
class A { constructor() { this.a = 1 } }
class B extends A {}
class C extends B {}
class D extends C {}
const vs = [new F, new G, new A, new B, new C, new D, {}, null, undefined, 5, 'a', Symbol.iterator, 10n, Object.create(null), F, []]
test('kinds', () => [F, A, B, C, D].map(K => at(vs, K, loops)))
for (const K of [F, G, A, B, C, D]) test('one ' + K.name, () => [at(vs, K, loops), at(vs, K, loops)])
test('odd', () => {
  const bound = F.bind(null), proxy = new Proxy(F, {}), made = Object.create(Function.prototype)
  bound.prototype = G.prototype
  const plain = { prototype: F.prototype }, arrow = () => 1, asArrow = Object.assign(() => 1, { prototype: F.prototype })
  return [F, bound, F, proxy, F, made, F, plain, arrow, asArrow, 5, null, F].map(K => at(vs, K, loops / 4))
})
for (const [n, make] of [['bound', () => { const b = F.bind(null); b.prototype = G.prototype; return b }], ['proxy', () => new Proxy(F, {})],
  ['made', () => { const o = Object.create(Function.prototype); o.prototype = F.prototype; return o }],
  ['arrow', () => { const o = () => 1; o.prototype = F.prototype; return o }], ['number', () => 5]])
  test('late ' + n, () => { const K = make(); return [at(vs, F, loops), at(vs, K, loops), at(vs, F, loops)] })
test('own', () => {
  function K() {}
  const xs = [new K, 5, {}], r = [at(xs, K, loops)]
  Object.defineProperty(K, Symbol.hasInstance, { value: v => v === 5, configurable: true })
  r.push(at(xs, K, loops))
  delete K[Symbol.hasInstance]
  r.push(at(xs, K, loops))
  return r
})
test('own from the first', () => {
  class K { static [Symbol.hasInstance](v) { return v === 5 } }
  return [at([new K, 5], K, loops), at([new F, 5], F, loops)]
})
test('own getter', () => {
  let n = 0
  class K { static get [Symbol.hasInstance]() { n++; return v => v === 5 } }
  return [at([new K, 5], K, loops), n]
})
test("a parent's", () => {
  class P {}
  class Q extends P {}
  class R extends Q {}
  const xs = [new P, new Q, new R, 5], r = [P, Q, R].map(K => at(xs, K, loops))
  Object.defineProperty(P, Symbol.hasInstance, { value: v => v === 5, configurable: true })
  r.push(...[P, Q, R].map(K => at(xs, K, loops)))
  delete P[Symbol.hasInstance]
  return r.concat([P, Q, R].map(K => at(xs, K, loops)))
})
test('prototype assigned', () => {
  function K() {}
  const xs = [new K, 5], r = [at(xs, K, loops)]
  K.prototype = {}
  xs.push(new K)
  r.push(at(xs, K, loops))
  for (const p of [5, null, undefined, 'a']) { K.prototype = p; r.push(at(xs, K, loops), at([5], K, loops)) }
  K.prototype = Object.getPrototypeOf(xs[0])
  r.push(at(xs, K, loops))
  return r
})
test('prototype fixed', () => {
  function K() {}
  const xs = [new K, 5], r = [at(xs, K, loops)]
  Object.defineProperty(K, 'prototype', { writable: false })
  return r.concat(at(xs, K, loops))
})
test('a new parent', () => {
  function K() {}
  const xs = [new K, 5], r = [at(xs, K, loops)]
  Object.setPrototypeOf(K, { __proto__: Function.prototype, [Symbol.hasInstance]: v => v === 5 })
  r.push(at(xs, K, loops))
  Object.setPrototypeOf(K, null)
  r.push(at(xs, K, loops))
  Object.setPrototypeOf(K, Function.prototype)
  return r.concat(at(xs, K, loops))
})
test('the value', () => {
  const xs = [new F], r = [at(xs, F, loops)]
  let traps = 0
  xs[0] = new Proxy(new F, { getPrototypeOf(t) { traps++; return Object.getPrototypeOf(t) } })
  r.push(at(xs, F, loops), traps === loops)
  xs[0] = Object.create(xs[0])
  r.push(at(xs, F, loops), traps === 2 * loops)
  xs[0] = Object.create(Object.create(Object.create(F.prototype)))
  r.push(at(xs, F, loops))
  Object.setPrototypeOf(xs[0], null)
  return r.concat(at(xs, F, loops))
})
test('properties added', () => {
  function K() {}
  const xs = [new K, 5], r = [at(xs, K, loops)]
  for (let i = 0; i < 7; i++) { K['s' + i] = i; r.push(at(xs, K, loops)) }
  delete K.s3
  return r.concat(at(xs, K, loops))
})
test('many', () => {
  const Ks = [1, 2, 3, 4, 5, 6, 7].map(i => { const K = function () {}; for (let j = 0; j < i; j++) K['m' + i + j] = 1; return K })
  const xs = Ks.map(K => new K)
  return Ks.concat(Ks).map(K => at(xs, K, loops))
})
tests.length`

// instanceOfLayoutsWant is what Node answers.
const instanceOfLayoutsWant = `kinds 1000000000000000,0011110000000000,0001110000000000,0000110000000000,0000010000000000
one F 1000000000000000,1000000000000000
one G 0100000000000000,0100000000000000
one A 0011110000000000,0011110000000000
one B 0001110000000000,0001110000000000
one C 0000110000000000,0000110000000000
one D 0000010000000000,0000010000000000
odd 1000000000000000,1000000000000000,1000000000000000,1000000000000000,1000000000000000,0000000000000000,1000000000000000,TypeError,TypeError,1000000000000000,TypeError,TypeError,1000000000000000
late bound 1000000000000000,1000000000000000,1000000000000000
late proxy 1000000000000000,1000000000000000,1000000000000000
late made 1000000000000000,0000000000000000,1000000000000000
late arrow 1000000000000000,1000000000000000,1000000000000000
late number 1000000000000000,TypeError,1000000000000000
own 100,010,100
own from the first 01,10
own getter 01,800
a parent's 1110,0110,0010,0001,0001,0001,1110,0110,0010
prototype assigned 10,001,TypeError,0,TypeError,0,TypeError,0,TypeError,0,100
prototype fixed 10,10
a new parent 10,01,10,10
the value 1,1,true,1,true,1,0
properties added 10,10,10,10,10,10,10,10,10
many 1000000,0100000,0010000,0001000,0000100,0000010,0000001,1000000,0100000,0010000,0001000,0000100,0000010,0000001`

// An instanceof whose constructor nothing names -- a parameter's, as in the
// _classCallCheck of a class compiled to a function -- is answered natively
// by the layouts of the constructors its site has met (instanceOfLayouts):
// every answer is Node's, with the collector marking or not.
func TestJITInstanceOfLayouts(t *testing.T) {
	t.Parallel()
	for _, m := range []struct {
		name string
		cfg  Config
		mark bool
	}{{"interpreted", Config{}, false}, {"compiled", Config{JIT: true}, false}, {"marking", Config{JIT: true}, true}} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			if m.mark {
				jitMarkingForTest(t)
			}
			for i, want := range strings.Split(instanceOfLayoutsWant, "\n") {
				r := newTestRuntime(t, m.cfg)
				if v, err := r.Run(compileForTest(t, instanceOfLayoutsSrc)); err != nil || int(v.Number()) <= i {
					t.Fatal(v, err)
				}
				v, err := r.Run(compileForTest(t, fmt.Sprintf("tests[%d]()", i)))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("got %s, Node %s", got, want)
				}
			}
		})
	}
}

// The site's layouts are what its cache met, as a property read's: with up
// to jitPropertyCases of them, met in the interpreter or since, warm code
// makes the operator with no call of Go and no exit. Past them, and at a
// site that met a constructor its layout does not answer for, Go answers,
// called from native code or from the interpreter, with no exit either.
// Each layout met after the code was compiled costs each site one
// deoptimization at most, a bound function one, and a constructor whose
// prototype is no object, whose layout may answer, two.
func TestJITInstanceOfLayoutsNative(t *testing.T) {
	t.Parallel()
	const setup = `
const Ks = []
for (let i = 0; i < 7; i++) { const K = function () {}; for (let j = 0; j < i; j++) K['m' + j] = 1; Ks.push(K) }
class A {} class B extends A {} class C extends B {} class D extends C {}
const bound = Ks[0].bind(null)
bound.prototype = {}
const none = function () {}
none.prototype = 5
const arrow = () => 1; arrow.x = 1; arrow.y = 2; arrow.prototype = {}
const sets = { one: [Ks[0]], arrow: [arrow], derived: [D], a: [A], four: [A, B, C, Ks[2]], seven: Ks, bound: [Ks[0], bound], none: [Ks[0], none] }, objects = {}
for (const k in sets) objects[k] = sets[k].map(K => K === bound || K === none ? {} : Object.create(K.prototype))
function loop(vs, Ks, n) {
  let c = 0
  for (let i = 0; i < n; i++) { const k = i % Ks.length; if (vs[k] instanceof Ks[k]) c++; if (5 instanceof Ks[k]) c++ }
  return c
}
`
	for _, tc := range []struct {
		name, warm, late, run string
		native                bool
		deopts                uint64
	}{
		{"one", "loop(objects.one, sets.one, 9000)", "0", "loop(objects.one, sets.one, 1200)", true, 0},
		{"derived", "loop(objects.derived, sets.derived, 9000)", "0", "loop(objects.derived, sets.derived, 1200)", true, 0},
		{"a prototype after other keys", "loop(objects.arrow, sets.arrow, 9000)", "0", "loop(objects.arrow, sets.arrow, 1200)", true, 0},
		{"four", "loop(objects.four, sets.four, 9000)", "0", "loop(objects.four, sets.four, 1200)", true, 0},
		{"four, three late", "loop(objects.a, sets.a, 9000)", "loop(objects.four, sets.four, 900)", "loop(objects.four, sets.four, 1200)", true, 6},
		{"seven", "loop(objects.seven, sets.seven, 9000)", "0", "loop(objects.seven, sets.seven, 1200)", false, 0},
		{"seven, six late", "loop(objects.one, sets.one, 9000)", "loop(objects.seven, sets.seven, 900)", "loop(objects.seven, sets.seven, 1200)", false, 10},
		{"a bound function late", "loop(objects.one, sets.one, 9000)", "loop(objects.bound, sets.bound, 900)", "loop(objects.bound, sets.bound, 1200)", false, 2},
		{"no prototype late", "loop(objects.one, sets.one, 9000)", "try { loop(objects.none, sets.none, 900) } catch (e) {}", "loop(objects.one, sets.one, 1200)", false, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			run := func(src string) {
				t.Helper()
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			run(setup)
			run(tc.warm)
			run(tc.warm)
			guards := r.jit.guards
			for range 40 {
				run(tc.late)
			}
			if d := r.jit.guards - guards; d > tc.deopts {
				countErrorf(t, "%d deoptimizations at the late layouts, want %d at most", d, tc.deopts)
			}
			loop := jitGlobalClosureForTest(r, "loop")
			calls, hosts, guards := r.jit.goCalls, r.jit.hosts, r.jit.guards
			run(tc.run)
			calls, hosts, guards = r.jit.goCalls-calls, r.jit.hosts-hosts, r.jit.guards-guards
			if e, _ := jitStatsOfForTest(r, loop); e == nil {
				countSkipf(t, "loop was not compiled")
			}
			if tc.native && calls != 0 || hosts != 0 || guards != 0 {
				countErrorf(t, "%d calls of Go, %d exits and %d deoptimizations, want none", calls, hosts, guards)
			}
		})
	}
}

// A class compiled to a function constructs through a helper that checks its
// receiver, _classCallCheck(this, C): inlined with the constructor, the
// check native, a construction makes no call of Go and leaves at nothing,
// with one class's constructor or a derived one's.
func TestJITInstanceOfInHelper(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(`
function check(instance, C) { if (!(instance instanceof C)) throw new TypeError("Cannot call a class as a function") }
var P = function () { function P(x) { check(this, P); this.x = x } return P }()
var Q = function (P) { function Q(x) { check(this, Q); P.call(this, x); this.y = x } Q.prototype = Object.create(P.prototype); Object.setPrototypeOf(Q, P); return Q }(P)
function make(n) { let s = 0; for (let i = 0; i < n; i++) s += new P(i).x + new Q(i).y; return s }
function caught(f) { try { f() } catch (e) { return e.constructor.name } }`)
	for range 6 {
		run("make(9000)")
	}
	calls, hosts, guards := r.jit.goCalls, r.jit.hosts, r.jit.guards
	ran := jitRanForTest(t, r)
	if v := run("make(1000)"); v.Number() != 999000 {
		t.Errorf("make(1000) is %v", v.Number())
	}
	ran()
	// Pools of objects are filled by calls of Go, many objects at a time.
	if calls, hosts, guards = r.jit.goCalls-calls, r.jit.hosts-hosts, r.jit.guards-guards; calls > 100 || hosts > 100 || guards != 0 {
		t.Errorf("2000 constructions: %d calls of Go, %d exits, %d deoptimizations", calls, hosts, guards)
	}
	if v := run("[caught(() => P(1)), caught(() => Q.call({}, 1)), caught(() => Q.call(new P(1), 1)), caught(() => P.call(new Q(1), 1))].join()"); r.strGo(v.String()) != "TypeError,TypeError,TypeError," {
		t.Errorf("called as functions: %s", r.strGo(v.String()))
	}
}

// A constructor of another realm has that realm's Symbol.hasInstance, which
// Go calls: the answers are the interpreter's whichever the site met first.
func TestJITInstanceOfLayoutsRealms(t *testing.T) {
	t.Parallel()
	const src = `
function at(v, C, n) { let c = 0; for (let i = 0; i < n; i++) if (v instanceof C) c++; return c }
function A() {}
const out = [], B = foreign[0], a = new A, b = foreign[1]
for (const [v, C] of SETS) out.push(at(v, C, 3000))
out.join()`
	// Node's, the foreign values from vm.runInNewContext.
	for _, tc := range [][2]string{
		{"[[a, A], [b, B], [b, A], [a, B], [a, A]]", "3000,3000,0,0,3000"},
		{"[[b, B], [a, A], [a, B], [b, A], [b, B]]", "3000,3000,0,0,3000"},
	} {
		r := newTestRuntime(t, Config{JIT: true})
		fv, err := r.RunIn(r.NewRealm(), compileForTest(t, "function FB() {} [FB, new FB()]"))
		if err == nil {
			err = r.SetProp(Obj(r.Global()), r.Intern("foreign"), fv)
		}
		if err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, strings.Replace(src, "SETS", tc[0], 1)))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != tc[1] {
			t.Errorf("%s: %s, want %s", tc[0], got, tc[1])
		}
	}
}
