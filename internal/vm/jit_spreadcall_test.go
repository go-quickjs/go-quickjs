//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// spreadCallSetup's fns are functions of every kind a spread call meets --
// of fewer parameters than arguments and of more, of a rest parameter, of
// arguments, of a receiver, sloppy and strict, arrows, ones that throw,
// that write the array they were given the elements of, that recurse -- and
// lists what they are given: arrays short, empty, longer than native code
// spreads, with a hole, with elements kept as properties, of a class of
// their own, with a property of their own, and what is no array.
const spreadCallSetup = `
	const log = []
	let cur = null, wrote = 0
	function show(v) { return Object.is(v, -0) ? '-0' : v === globalThis ? 'global' : typeof v === 'object' && v !== null ? (Array.isArray(v) ? '[' + v.map(show) + ']' : '{' + Object.keys(v) + '}') : String(v) }
	class Own extends Array {}
	class M { constructor(v) { this.v = v } m(a, b) { return this.v + show(a) + show(b) } r(...xs) { return this.v + xs.length } }
	const obj = new M(4)
	function made(k) { return (a, b) => show(a) + k + show(b) }
	const fns = [
		(a, b) => show(a) + show(b),
		function (a) { return show(a) },
		function () { return 'none' },
		function (a, b, c, d, e, f) { return [a, b, c, d, e, f].map(show).join() },
		(...xs) => xs.length + show(xs),
		(a, ...xs) => show(a) + show(xs),
		function () { return arguments.length + show(Array.from(arguments)) },
		function (a) { a = 1; return arguments.length + show(arguments[0]) + show(arguments[1]) },
		function (a) { 'use strict'; return show(this) + show(a) },
		function (a) { return show(this) + show(a) },
		function (a, b = 3) { return show(a) + show(b) },
		function (a, b) { if (cur !== null && wrote < 400) { wrote++; cur.length = 0; cur.push(9, 8) } return show(a) + show(b) },
		function (a, b) { if (a === 2) throw new RangeError('two' + show(b)); return show(b) },
		function r(n, ...xs) { return n > 0 && n < 6 ? r(n - 1, ...xs) + 'r' : show(xs) },
		function g(n, a) { return n > 0 && n < 6 ? g(...[n - 1, a]) + 'g' : show(a) },
		Math.max, String, M, function* (a) { yield a }, async a => a,
		(a => show(a)).bind(null, 5), 7, null, new Proxy((a, b) => show(b), {}),
		obj.m, obj.r, (a, b) => { let s = 0; for (let i = 0; i < 40; i++) s += i & 3; return s + show(a) },
	]
	const hole = [1, 2, 3]; delete hole[1]
	const sparse = [1]; sparse[90000] = 2; sparse.length = 2
	const own = Own.from([1, 2]), prop = [2, 3]; prop.k = 1
	const lists = () => [[1, 2], [], [2], ['a', null, undefined, {}], [1.5, -0, NaN], [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16],
		[1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17], hole, sparse, own, prop, 'xy', new Set([4, 5]), 5, null, [[1], [2, [3]]], [3, 10n, Symbol.iterator, true]]
	function attempt(f) { try { return show(f()) } catch (e) { return e.name + ':' + e.message } }
	const it = Object.getPrototypeOf([][Symbol.iterator]()), next = it.next, values = Array.prototype[Symbol.iterator]
`

// spreadCallProgram is a program of seed: callers, some called by a loop
// and some by one another, each of the calls of one or of several functions
// with lists, and the rounds that run them, how arrays iterate changed
// between.
func spreadCallProgram(seed uint64) (setup string, rounds []string) {
	r := rand.New(rand.NewPCG(seed, 47))
	pick := func(xs ...string) string { return xs[r.IntN(len(xs))] }
	var b strings.Builder
	b.WriteString(spreadCallSetup)
	call := func(f, a string) string {
		switch r.IntN(9) {
		case 0:
			return f + "(1, ..." + a + ")"
		case 1:
			return f + "(..." + a + ", 7)"
		case 2:
			return "o.m(..." + a + ")"
		case 3:
			return "o.r(..." + a + ")"
		case 4:
			return "(o.f = " + f + ", o.f(..." + a + "))"
		case 5:
			return f + "(..." + a + ", ..." + a + ")"
		}
		return f + "(..." + a + ")"
	}
	for i := range 3 {
		body := call("f", "a")
		if i > 0 && r.IntN(2) == 0 {
			body = pick(fmt.Sprintf("c%d(f, a, o)", r.IntN(i)), fmt.Sprintf("c%d(...[f, a, o])", r.IntN(i)))
		}
		switch r.IntN(5) {
		case 0:
			fmt.Fprintf(&b, "function c%d(f, a, o) { try { return %s } catch (e) { return 'c' + e.message } }\n", i, body)
		case 1:
			fmt.Fprintf(&b, "function c%d(f, a, o) { let k = 1; const g = () => k++; const v = %s; g(); return show(v) + k }\n", i, body)
		case 2:
			fmt.Fprintf(&b, "function c%d(f, a, o) { const v = %s; return show(v) + a.length + %s }\n", i, body, call("f", "a"))
		default:
			fmt.Fprintf(&b, "function c%d(f, a, o) { return %s }\n", i, body)
		}
	}
	nf, nl := 1+r.IntN(5), 1+r.IntN(3)
	var fs, ls []string
	for range nf {
		if r.IntN(6) == 0 {
			fs = append(fs, "made(i % 3)")
		} else {
			fs = append(fs, fmt.Sprintf("fns[%d]", r.IntN(27)))
		}
	}
	// Every other program's lists are arrays native code hands on alone: a
	// call that has met another is Go's from then on (jitRegSpreadIterated).
	handed := r.IntN(2) == 0
	for range nl {
		if handed {
			ls = append(ls, pick("0", "1", "2", "3", "4", "5", "7", "15", "16"))
		} else {
			ls = append(ls, strconv.Itoa(r.IntN(17)))
		}
	}
	fmt.Fprintf(&b, `function run(n) {
		const all = lists(), ls = [%s].map(i => all[i]), h = %d
		let s = ''
		wrote = 0
		for (let i = 0; i < n; i++) {
			const a = cur = ls[i %% ls.length], f = [%s][(i / 7 | 0) %% %d]
			s += attempt(() => c2(f, a, obj)) + ';'
			if (i %% 3 === 0) try { s += show(%s) } catch (e) { s += e.message }
		}
		return s.length + s.slice(-700)
	}
`, strings.Join(ls, ", "), r.IntN(9), strings.Join(fs, ", "), nf, strings.ReplaceAll(call("f", "a"), "o.", "obj."))
	for range 4 {
		rounds = append(rounds, "run(60)")
	}
	changes := []string{
		"it.next = function () { log.push(1); return next.call(this) }", "it.next = next",
		"Array.prototype[Symbol.iterator] = function* () { yield 6; yield 7 }", "Array.prototype[Symbol.iterator] = values",
		"delete Array.prototype[Symbol.iterator]", "Array.prototype[Symbol.iterator] = values",
		"fns[0] = (a, b, c) => 'new' + show(c)", "obj.m = function (...x) { return show(x) }", "Array.prototype[1] = 77", "delete Array.prototype[1]",
	}
	for range 4 {
		k := r.IntN(len(changes))
		rounds = append(rounds, "("+changes[k]+", 0)", "run(60)", "run(60)")
		if k < 6 {
			rounds = append(rounds, "("+changes[k|1]+", 0)", "run(60)")
		}
	}
	return b.String(), append(rounds, "log.length")
}

// TestJITSpreadCallRandom runs generated programs of calls that spread an
// array, compiled under the boundary's stress, every other one's code as
// while the collector marks: every answer is the interpreter's. A failure
// names its seed; QJS_ESCAPE_FIRST and QJS_ESCAPE_PROGRAMS choose others.
func TestJITSpreadCallRandom(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	first, programs := escapeSeedsForTest(60)
	for seed := first; seed < first+programs; seed++ {
		setup, rounds := spreadCallProgram(seed)
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			if seed%2 == 0 {
				jitMarkingForTest(t)
			}
			defer func() {
				if t.Failed() {
					t.Errorf("seed %d:\n%s\n%s", seed, setup[len(spreadCallSetup):], strings.Join(rounds, "\n"))
				}
			}()
			for i, c := range []jitStressConfig{{threshold: true}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 3, background: true, checks: 3}} {
				if builtToCheck() && seed%3 != uint64(i) {
					continue // each has as many seeds that mark as not
				}
				jitAgreesForTestWith(t, c, setup, rounds...)
			}
		})
	}
}

// TestJITSpreadCallNative checks that native code calls a function given an
// array's elements itself, Go nothing: one function, one of a rest
// parameter, one of arguments, a method, one made anew at each run, several
// at one call, and of an array the call's other arguments are part of; that
// Go calls one of Math's functions without a frame (jitSpreadMath), also at a
// call that has a function in turn; and that a call of more elements than
// native code spreads is Go's.
func TestJITSpreadCallNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarkingParallel(t, func(t *testing.T) {
		r := jitAgreesForTestWith(t, jitStressConfig{}, `
			const k = (a, b) => a + b, sum = (...xs) => xs[0] + xs.length, count = function () { return arguments.length + arguments[0] }
			const o = { v: 2, m(a, b) { return this.v + a + b } }, as = [[1, 2], [3, 4, 5]], long = Array.from({ length: 17 }, (_, i) => i)
			const ks = [k, sum, count, (a, b) => a - b, (a, b) => a * b, (a, b) => a & b]
			function one(f, a) { return f(...a) }
			function several(f, a) { return f(...a) }
			function meth(o, a) { return o.m(...a) }
			function lead(f, a) { return f(1, ...a) }
			function each(n, f, g) { let s = 0; for (let i = 0; i < n; i++) s += f(g, as[i & 1]); return s }
			function plain(n) { return each(n, one, k) }
			function anew(n) { return each(n, one, (a, b) => a + b + n) }
			function method(n) { let s = 0; for (let i = 0; i < n; i++) s += meth(o, as[i & 1]); return s }
			function rest(n) { let s = 0; for (let i = 0; i < n; i++) s += sum(...as[i & 1]); return s }
			function args(n) { let s = 0; for (let i = 0; i < n; i++) s += count(...as[i & 1]); return s }
			function first(n) { let s = 0; for (let i = 0; i < n; i++) s += lead(k, as[i & 1]); return s }
			function many(n) { let s = 0; for (let i = 0; i < n; i++) s += several(ks[i % 6], as[i & 1]); return s }
			function gaps(n) { let s = 0; const a = [1, , 3], g = (...xs) => xs[1] === undefined ? xs[2] : 0; for (let i = 0; i < n; i++) s += one(g, a); return s }
			function native(n) { let s = 0; for (let i = 0; i < n; i++) s += Math.max(...as[i & 1]); return s }
			function mixed(n) { let s = 0; for (let i = 0; i < n; i++) s += (i & 1 ? k : Math.max)(...as[i & 1]); return s }
			function past(n) { let s = 0; for (let i = 0; i < n; i++) s += sum(...long); return s }
		`)
		for _, c := range []struct {
			name string
			most uint64
			all  bool
		}{{"plain", 0, false}, {"anew", 1, false}, {"method", 0, false}, {"rest", 0, false}, {"args", 0, false}, {"first", 0, false}, {"many", 0, false}, {"gaps", 1, false}, {"native", 0, false}, {"mixed", 0, false}, {"past", 0, true}} {
			src := compileForTest(t, c.name+"(3000)")
			for range 12 {
				if _, err := r.Run(src); err != nil {
					t.Fatal(err)
				}
			}
			before, hosts := r.jit.goCalls, regLifeNamedForTest(r, c.name).ssaStats.hosts
			if _, err := r.Run(src); err != nil {
				t.Fatal(err)
			}
			if r.jitTest.breaks != nil {
				// QJS_JIT_STRESS's break=N changes how often native code
				// calls Go and leaves: the answers alone are asked.
				continue
			}
			if n := regLifeNamedForTest(r, c.name).ssaStats.hosts - hosts; n > 2 {
				t.Errorf("%s left native code %d times", c.name, n)
			}
			switch n := r.jit.goCalls - before; {
			case c.all && n < 1000 && !regLifeNamedForTest(r, c.name).loopSlow:
				t.Errorf("%s: %d calls of Go, want each turn's", c.name, n)
			case !c.all && n > c.most:
				t.Errorf("%s: %d calls of Go, want at most %d", c.name, n, c.most)
			}
		}
	})
}

// TestJITSpreadCallWaysOut runs each thing that keeps native code from
// handing on an array's elements, or that changes them while the callee
// runs, once the code hands them on: every answer, with the calls each
// iteration made and what each error's stack names, is the interpreter's.
// The rounds of a case after the first that no code hands on find the calls
// Go's (jitRegSpreadIterated).
func TestJITSpreadCallWaysOut(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const values = Array.prototype[Symbol.iterator], it = Object.getPrototypeOf([][Symbol.iterator]()), next = it.next
		let log = [], during = null, at = -1, turn = 0, list = [1, 2, 3], G = 10
		const say = x => { log.push(x) }
		function k(a, b, c) { if (turn === at && during !== null) during(); return a + '/' + b + '/' + c + '/' + G }
		function r(...xs) { if (turn === at && during !== null) during(); return xs.length + ':' + xs }
		function g() { if (turn === at && during !== null) during(); return arguments.length + ':' + arguments[1] }
		function names(e) { return e.name + ':' + e.message + ':' + String(e.stack).split('\n').map(l => (l.match(/at (\w+)/) || [])[1]).join() }
		function f(k, a) { return k(...a) }
		function caught(k, a) { try { return k(...a) } catch (e) { return names(e) } }
		function deep(k, a) { const v = f(k, a), w = caught(k, a); return v + w }
		function run(n) {
			const out = []
			for (turn = 0; turn < n; turn++) {
				let v
				try { v = turn % 3 === 0 ? k(...list) : turn % 3 === 1 ? f(turn & 4 ? r : k, list) : deep(turn & 8 ? g : k, list) } catch (e) { v = names(e) }
				if (out.at(-1) !== v) out.push(v)
			}
			const l = log
			log = []
			return out.join(' ') + ' | ' + l.length + ' ' + l.slice(0, 40)
		}
		function when(n, f) { at = n; during = f; try { return run(60) } finally { during = null } }
	`
	const back = "(Array.prototype[Symbol.iterator] = values, it.next = next, list = [1, 2, 3], G = 10, run(60))"
	for _, c := range []struct {
		name   string
		rounds []string
	}{
		{"iterator before", []string{"(Array.prototype[Symbol.iterator] = function () { say('i' + this.length); return values.call(this) }, run(60))"}},
		{"iterator during", []string{"when(20, () => { Array.prototype[Symbol.iterator] = function* () { say('g'); yield 7; yield 8 } })"}},
		{"iterator a getter", []string{"(Object.defineProperty(Array.prototype, Symbol.iterator, { configurable: true, get() { say('get'); return values } }), run(60))",
			"(Object.defineProperty(Array.prototype, Symbol.iterator, { configurable: true, writable: true, enumerable: false, value: values }), run(60))"}},
		{"iterator deleted", []string{"(delete Array.prototype[Symbol.iterator], run(60))"}},
		{"iterator deleted during", []string{"when(31, () => { delete Array.prototype[Symbol.iterator] })"}},
		{"next before", []string{"(it.next = function () { say('n'); return next.call(this) }, run(60))"}},
		{"next during", []string{"when(22, () => { it.next = function () { say('n'); const s = next.call(this); return s.done ? s : { done: false, value: s.value * 2 } } })"}},
		{"next throws", []string{"when(13, () => { let n = 0; it.next = function () { if (++n % 3 === 0) throw new RangeError('n' + n); return next.call(this) } })"}},
		{"own iterator", []string{"(list[Symbol.iterator] = function* () { say('own'); yield 4 }, run(60))",
			"(list = [1, 2], when(17, () => { list[Symbol.iterator] = function* () { say('own'); yield 4 } }))"}},
		{"iterator that returns", []string{"(list = { [Symbol.iterator]() { let n = 0; return { next() { say('n'); if (++n > 2) throw new Error('third'); return { done: false, value: n } }, return() { say('r'); return {} } } } }, run(60))"}},
		{"holes", []string{"(list = [, 2], run(60))", "(list = [1, , ,], run(60))", "(list = [{}, , 'c', , 2.5, , , , , , 11], run(60))", "(list = [{}, , 'c', , 2.5, , , , , , 11, , ], run(60))",
			"(list = new Array(16), list[15] = -0, run(60))", "(list = new Array(17), run(60))", "(list.k = 1, list.length = 4, run(60))", "(Object.prototype[2] = 'o', run(60))", "(delete Object.prototype[2], run(60))"}},
		{"holes under another prototype", []string{"(list = Object.setPrototypeOf([1, , 3], Object.setPrototypeOf(['p', 'q', 'r'], Array.prototype)), run(60))",
			"(list = [1, , 3], run(60))", "(Object.setPrototypeOf(Array.prototype, { 1: 'under', __proto__: Object.prototype }), run(60))"}},
		{"hole", []string{"(list = [1, , 3], run(60))", "(Array.prototype[1] = 'p', run(60))",
			"(Object.defineProperty(Array.prototype, 1, { configurable: true, get() { say('p1'); return this.length } }), run(60))", "(delete Array.prototype[1], run(60))"}},
		{"hole during", []string{"when(25, () => { delete list[1] })", "(list = [1, 2, 3], when(26, () => { delete list[0]; Array.prototype[0] = 'q' }))",
			"(list = [1, , 3], when(27, () => { Array.prototype[1] = 'r' }))", "(delete Array.prototype[1], run(60))", "(delete Array.prototype[0], run(60))"}},
		{"prototype elements", []string{"(Array.prototype[3] = 'x', run(60))", "(list.length = 5, run(60))", "(delete Array.prototype[3], run(60))"}},
		{"getter element", []string{"(Object.defineProperty(list, 1, { configurable: true, get() { say('e'); return list.length } }), run(60))",
			"(Object.defineProperty(list, 1, { configurable: true, get() { say('t'); throw new TypeError('get') } }), run(60))",
			"(Object.defineProperty(list, 0, { configurable: true, get() { say('s'); list.length = 1; return 0 } }), run(60))"}},
		{"getter element during", []string{"when(19, () => { Object.defineProperty(list, 2, { get() { say('e'); return say } }) })"}},
		{"length during", []string{"when(16, () => { list.length = 1 })", "(list = [1, 2, 3], when(16, () => { list.push(4, 5) }))",
			"(list = [1, 2, 3], when(16, () => { for (let i = 0; i < 40; i++) list.push(i) }))", "(list = [1, 2, 3], when(18, () => { list.length = 0; list.length = 9 }))"}},
		{"written during", []string{"(list = [1, 2, 3], when(14, () => { list[0] = 'w'; list.reverse() }))", "when(15, () => { list = [{}, 1.5, -0] })"}},
		{"frozen", []string{"(Object.freeze(list), run(60))", "(list = Object.seal([3, 4]), run(60))", "(list = Object.preventExtensions([3, , 4]), run(60))"}},
		{"lengths", []string{"(list = [], run(60))", "(list = Array.from({ length: 16 }, (_, i) => i), run(60))", "(list = Array.from({ length: 17 }, (_, i) => i), run(60))",
			"(list = Array.from({ length: 300 }, (_, i) => i), run(60))", "(list = [], list[70000] = 1, list.length = 3, run(60))"}},
		{"subclass", []string{"(list = class extends Array {}.from([5, 6]), run(60))",
			"(list = class extends Array { *[Symbol.iterator]() { say('c'); yield 9 } }.from([5, 6]), run(60))", "(list = Object.setPrototypeOf([1, 2], null), run(60))"}},
		{"proxy", []string{"(list = new Proxy([1, 2, 3], {}), run(60))", "(list = new Proxy([1, 2, 3], { get(o, p, q) { say(String(p)); return Reflect.get(o, p, q) } }), run(30))"}},
		{"not an array", []string{"(list = new Set([1, 'b']), run(60))", "(list = 'xyz', run(60))", "(list = null, run(60))", "(list = undefined, run(60))", "(list = 5, run(60))",
			"(list = {}, run(60))", "(list = new Uint8Array([1, 2]), run(60))", "(list = (function () { return arguments })(1, 2), run(60))"}},
		{"code broken during", []string{"when(21, () => { G = 11 })", "when(23, () => { list.__proto__ = Object.create(Array.prototype) })", "(list = [1, 2, 3], when(24, () => { values.x = 1; it.y = 2; Array.prototype.z = 3 }))"}},
		{"callee throws", []string{"when(27, () => { throw new RangeError('during') })", "when(28, () => { null.x })"}},
		{"calls itself during", []string{"when(20, () => { at = -1; say(run(9)); turn = 20 })"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rounds := []string{"run(60)", "run(60)", "run(60)"}
			for _, x := range c.rounds {
				rounds = append(rounds, x, "run(60)", "run(60)")
			}
			rounds = append(rounds, back, "run(60)")
			for _, s := range []jitStressConfig{{}, {threshold: true}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 3, background: true, checks: 3}} {
				jitAgreesForTestWith(t, s, setup, rounds...)
			}
		})
	}
}

// TestJITSpreadCallOtherRealm has code that spreads its realm's arrays with
// holes given another's, whose Array.prototype has an element and whose
// arrays its own iterator: each answers as the interpreter's, whichever
// realm's iteration the runtime looked at last.
func TestJITSpreadCallOtherRealm(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var other, here = [1, , 3], full = [1, 2, 3]
		function k(a, b, c) { return a + '/' + b + '/' + c }
		function f(a) { return k(...a) }
		function run(n, a) { let s = ''; for (let i = 0; i < n; i++) s = f(a); return s }
	`
	const others = `Array.prototype[1] = 'p';
		({ holes: [4, , 6], full: [4, 5, 6], spread(n, a) { let s = 0; for (let i = 0; i < n; i++) s += this.most(a); return s }, most(a) { return Math.max(...a) },
			own() { const it = Object.getPrototypeOf([][Symbol.iterator]()), next = it.next; it.next = function () { const s = next.call(this); return s.done ? s : { done: false, value: s.value + '!' } } } })`
	want, r := newTestRuntime(t, Config{}), jitRuntimeForTest(t, Config{JIT: true})
	for _, rt := range []*Runtime{want, r} {
		rt.jitStress = jitStressConfig{}
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		v, err := rt.RunIn(rt.NewRealm(), compileForTest(t, others))
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.SetProp(Obj(rt.Global()), rt.Intern("other"), v); err != nil {
			t.Fatal(err)
		}
	}
	for _, src := range []string{"run(3000, here)", "run(3000, full)", "run(3000, here)", "run(9, other.holes)", "run(9, other.full)", "other.spread(3000, other.full) + run(9, other.holes) + run(9, other.full)",
		"run(3000, here)", "other.spread(3000, here) + run(9, here)", "(other.own(), other.spread(3000, other.full)) + run(9, other.full) + run(9, other.holes)", "run(3000, here) + run(3000, full)",
		"(Array.prototype[1] = 'q', run(3000, here)) + run(9, other.holes)"} {
		w, werr := want.Run(compileForTest(t, src))
		g, gerr := r.Run(compileForTest(t, src))
		if werr != nil || gerr != nil {
			t.Fatalf("%s: %v; the interpreter: %v", src, gerr, werr)
		}
		if want.strGo(w.String()) != r.strGo(g.String()) {
			t.Errorf("%s = %s; the interpreter: %s", src, r.strGo(g.String()), want.strGo(w.String()))
		}
	}
}

// TestJITSpreadCallIterated has a spread call meet what native code cannot
// hand on the elements of: a Set, a string, a generator, an array of an
// iterator of its own, one while its realm's arrays iterate otherwise --
// at its first call; once native code makes the call itself; once it does,
// at an exit, the function called being none; and while a compile that
// makes it natively is in the background. It is Go's from then on
// (jitRegSpreadIterated): the functions it learned are let go, code that
// calls them is compiled again, once, and none calls them after, however
// many arrays follow; every answer is the interpreter's.
func TestJITSpreadCallIterated(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const k = (a, b) => a + '/' + b, five = 5, as = [[1, 2], [3, 4, 5]], values = Array.prototype[Symbol.iterator]
		const own = [1, 2]; own[Symbol.iterator] = function* () { yield 'own' }
		const kinds = { set: new Set([6, 7]), string: 'xy', get generator() { return (function* () { yield 8; yield 9 })() }, own }
		function site(f, a) { return f(...a) }
		function arrays(n) { let s = 0; for (let i = 0; i < n; i++) s += site(k, as[i & 1]).length; return s }
		function mixed(n, kind) { let s = ''; for (let i = 0; i < n; i++) { const v = site(k, i & 1 ? kinds[kind] : as[i & 3 ? 1 : 0]); if (i < 4) s += v + ' '; else s = s.slice(0, 40) + v } return s }
		function none(kind) { try { return site(five, kinds[kind]) } catch (e) { return e.name + ':' + e.message } }
		function replaced() { Array.prototype[Symbol.iterator] = function* () { yield 'r' }; try { return site(k, as[0]) } finally { Array.prototype[Symbol.iterator] = values } }
	`
	meets := map[string][2]string{"replaced": {"replaced()", "replaced() + arrays(9)"}}
	for _, kind := range []string{"set", "string", "generator", "own"} {
		meets[kind] = [2]string{"site(k, kinds." + kind + ")", "mixed(3000, '" + kind + "')"}
		meets["none of "+kind] = [2]string{"none('" + kind + "')", "mixed(3000, '" + kind + "')"}
	}
	for kind, meet := range meets {
		for _, when := range []string{"first", "native", "pending"} {
			t.Run(kind+"/"+when, func(t *testing.T) {
				t.Parallel()
				compiles := 0
				jitTestSwitch(t, func(c *jitTestConfig) {
					c.tierHook = func(e JITTierEvent) {
						if e.Func.Name == "site" && !e.Deopt {
							compiles++
						}
					}
				})
				want := newTestRuntime(t, Config{})
				var r *Runtime
				if when == "pending" {
					// Each installed at the fourth check after it is handed
					// over.
					r = jitBackgroundRuntime(t)
					r.jitStress = jitStressConfig{background: true, checks: 4}
				} else {
					r = jitRuntimeForTest(t, Config{JIT: true})
				}
				run := func(src string) {
					t.Helper()
					w, werr := want.Run(compileForTest(t, src))
					g, gerr := r.Run(compileForTest(t, src))
					if werr != nil || gerr != nil {
						t.Fatalf("%s: %v; the interpreter: %v", src, gerr, werr)
					}
					if w, g := want.strGo(w.String()), r.strGo(g.String()); w != g {
						t.Fatalf("%s = %q; the interpreter: %q", src, g, w)
					}
				}
				for _, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(compileForTest(t, setup)); err != nil {
						t.Fatal(err)
					}
				}
				// Under the stress that breaks code (QJS_JIT_STRESS's break)
				// the answers alone: the code that is to call natively may
				// never be there.
				broken := r.jitTest.breaks != nil
				// What the call has learned: its state, and the functions.
				learned := func() (state uint8, calls int) {
					for key, l := range r.jitState().regLearned {
						fn := key.Value()
						if fn == nil || fn.Name != "site" || l.callSites == nil {
							continue
						}
						rpc := slices.IndexFunc(fn.RegCode().Code, func(w bytecode.RInstr) bool { return w.Op() == bytecode.RCallSpread })
						return l.callSites[rpc], jitCountAt(l.nativeCalls, rpc)
					}
					return 0, 0
				}
				switch when {
				case "native":
					for range 6 {
						run("''+arrays(3000)")
					}
					if state, calls := learned(); !broken && (state != jitCallNative || calls != 1) {
						t.Fatalf("the call's state is %d, %d functions learned: want it native", state, calls)
					}
				case "pending":
					pending := func() bool {
						if !regNativeDefault {
							// On the Go handlers (QJS_NONATIVE) the code is
							// there before the run that asked for it ends.
							_, calls := learned()
							return calls != 0
						}
						for key := range r.jitState().regPendingJobs {
							if fn := key.Value(); fn != nil && fn.Name == "site" {
								_, calls := learned()
								return calls != 0
							}
						}
						return false
					}
					for i := 0; !pending(); i++ {
						if broken && i == 200 {
							break
						}
						if i == 5000 {
							state, calls := learned()
							t.Fatalf("no compile with the learned function was handed over: the call's state is %d, %d functions learned, %d compiles", state, calls, compiles)
						}
						run("''+arrays(5)")
					}
				}
				run("''+" + meet[0])
				if state, calls := learned(); !broken && when == "native" && (state != jitCallDone || calls != 0) {
					t.Errorf("at once after, the call's state is %d, %d functions learned: want it Go's", state, calls)
				}
				before := compiles
				for range 6 {
					run("''+" + meet[1])
					run("''+arrays(3000)")
				}
				if broken {
					return
				}
				if state, calls := learned(); state != jitCallDone || calls != 0 {
					t.Errorf("the call's state is %d, %d functions learned: want it Go's for good", state, calls)
				}
				// The one handed over before, too. A call that met it first
				// is compiled for whatever else its function learns, never
				// for this.
				most := map[string]int{"native": 1, "pending": 2}[when]
				if n := compiles - before; when != "first" && n > most {
					t.Errorf("site compiled %d times after the call met what is no array, want at most %d", n, most)
				}
				if e := jitRegEntryNamedForTest(r, "site"); e != nil && e.code != nil && len(e.targets) != 0 {
					t.Errorf("site's code calls %d functions natively", len(e.targets))
				}
			})
		}
	}
}

// TestJITSpreadCallIteratedInLoop has the spread call of a loop, native in
// the code compiled for the loop's frames, meet Sets alone from one call of
// its function on: neither the function's code nor that for the loop calls
// a function natively afterwards, and the code, each of whose turns is a
// call of Go, is judged slow, for the interpreter to run.
func TestJITSpreadCallIteratedInLoop(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const k = (a, b) => a + b, array = [1, 2], set = new Set([3, 4])
		function loop(n, a) { let s = 0; for (let i = 0; i < n; i++) s = (s + k(...a)) | 0; return s }
	`
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%v", background), func(t *testing.T) {
			t.Parallel()
			want := newTestRuntime(t, Config{})
			var r *Runtime
			if background {
				r = jitBackgroundRuntime(t)
				r.jitStress = jitStressConfig{background: true, checks: 4}
			} else {
				r = jitRuntimeForTest(t, Config{JIT: true})
			}
			run := func(src string) {
				t.Helper()
				w, werr := want.Run(compileForTest(t, src))
				g, gerr := r.Run(compileForTest(t, src))
				if werr != nil || gerr != nil {
					t.Fatalf("%s: %v; the interpreter: %v", src, gerr, werr)
				}
				if w.Number() != g.Number() {
					t.Fatalf("%s = %v; the interpreter: %v", src, g.Number(), w.Number())
				}
			}
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
			}
			// Under the stress that breaks code the answers alone, as above.
			broken := r.jitTest.breaks != nil
			// Whether loop's code calls natively, and how many of those for
			// its loop alone, which the compiles on the spot make none of:
			// the function's is entered at its start.
			native := func() (own bool, loops int) {
				e := jitRegEntryNamedForTest(r, "loop")
				if e == nil || e.life == nil {
					return false, 0
				}
				for _, o := range e.life.osr {
					if o.code != nil && !o.invalid && o.callsNative {
						loops++
					}
				}
				return e.code != nil && e.callsNative, loops
			}
			for i := 0; ; i++ {
				if own, loops := native(); own && (loops != 0 || !background) {
					break
				}
				if i == 40 {
					if broken {
						break
					}
					t.Fatal("no code calls k natively")
				}
				run("loop(3000, array)")
			}
			for range 12 {
				run("loop(3000, set)")
			}
			if broken {
				return
			}
			if own, loops := native(); own || loops != 0 {
				t.Errorf("loop's code still calls natively: %v, and %d codes for its loop", own, loops)
			}
			if e := jitRegEntryNamedForTest(r, "loop"); e == nil || !e.life.entrySlow {
				t.Error("loop's code, each of whose turns is a call of Go, is not judged slow")
			}
		})
	}
}

// TestJITSpreadCallIteratedOfNone has a loop whose spread call is native
// leave at it every other turn, for an array and what is no function: that
// teaches the call nothing. Of what is no array, at one turn, Go makes the
// call, before the function is looked at, and the call is Go's from then on
// (jitRegSpreadIterated).
func TestJITSpreadCallIteratedOfNone(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const k = (a, b) => a + '/' + b, five = 5, as = [[1, 2], [3, 4, 5]], set = new Set([6, 7])
		function loop(n, given) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const a = i & 1 ? as[0] : i === 50 ? given : as[1]
				try { s += (i & 1 ? k : five)(...a) } catch (e) { s += 1 }
			}
			return s
		}
	`
	for _, c := range []struct {
		name, last string
		state      uint8
	}{{"array", "as[0]", jitCallNative}, {"set", "set", jitCallDone}, {"string", "'xy'", jitCallDone}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := jitAgreesForTestWith(t, jitStressConfig{threshold: true}, setup, "loop(60, as[1])", "loop(60, as[1])", "loop(60, as[1])", "loop(60, as[1])", "loop(60, as[1])", "loop(60, "+c.last+")")
			if r.jitTest.breaks != nil {
				return // the answers alone, as above
			}
			for key, l := range r.jitState().regLearned {
				if fn := key.Value(); fn != nil && fn.Name == "loop" && l.callSites != nil {
					rpc := slices.IndexFunc(fn.RegCode().Code, func(w bytecode.RInstr) bool { return w.Op() == bytecode.RCallSpread })
					if state := l.callSites[rpc]; state != c.state {
						t.Errorf("the call's state is %d, want %d", state, c.state)
					}
					return
				}
			}
			t.Error("loop learned nothing")
		})
	}
}
