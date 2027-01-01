//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// breakUses are the operations that can run script in the middle of a loop,
// besides the operators TestJITConversionsBreakCode has: v is an object whose
// every method, accessor and conversion breaks what the loop's code depends
// on, x the object broken, and m what the use answers.
var breakUses = []struct{ name, src string }{
	// Operators whose other operand is an object with no script, or one that
	// answers no number.
	{"v < a bound valueOf", "if (v < wb) m++"}, {"v * a bound valueOf", "m += v * wb"}, {"v % a bound valueOf", "m += v % wb"},
	{"v < a date", "if (v < dt) m++"}, {"v - a date", "m += (v - dt) & 7"}, {"v + a date", "m += (v + dt).length"},
	{"v * a BigInt", "try { m += Number(vb * 3n) } catch (e) { m += 7 }"}, {"v < a BigInt", "if (vb < 3n) m++"}, {"a BigInt's v + 1", "try { m += vb + 1 } catch (e) { m += 7 }"},
	{"v + a symbol", "try { m += v + sy } catch (e) { m += 7 }"}, {"v - a symbol", "try { m += v - sy } catch (e) { m += 7 }"},
	// Operators of one operand.
	{"-v", "m += -v"}, {"+v", "m += +v"}, {"~v", "m += ~v"}, {"v++", "{ let q = v; q++; m += q }"},
	// Other conversions.
	{"a template", "m += `${v}`.length"}, {"String", "m += String(v).length"}, {"Number", "m += Number(v)"}, {"Math.abs", "m += Math.abs(v)"}, {"Math.min", "m += Math.min(v, 3)"}, {"Math.max", "m += Math.max(3, v)"},
	{"parseInt", "m += parseInt(v)"}, {"charCodeAt", "m += 'abc'.charCodeAt(v)"}, {"includes", "m += 'a1b'.includes(v) ? 2 : 3"}, {"at", "m += arr.at(v)"},
	{"a key read", "m += (arr[v] || 5)"}, {"a key asked for", "m += (v in arr) ? 2 : 3"}, {"a key written", "arr2[v] = i; m += arr2.length"}, {"a computed key", "m += Object.keys({ [v]: 1 }).length"},
	{"a typed array's store", "ta[0] = v; m += ta[0]"}, {"an array's length written", "arr3.length = v; m += arr3.length"}, {"a length read", "m += lg(v).length"},
	// Accessors, methods, traps.
	{"a getter", "m += v.gx"}, {"a getter by a key", "m += v[gxs[i & 1]]"}, {"a setter", "v.gx = 3; m++"}, {"a symbol's getter", "m += v[sy]"}, {"a symbol's method", "m += v[sm]()"}, {"a method", "m += v.meth()"}, {"a method that ends in a call", "m += v.mt()"}, {"a method that ends in a call of one that keeps its arguments", "m += v.ma()"},
	{"a method that throws", "try { m += v.thr() } catch (e) { m += e }"}, {"a method that throws, a finally", "try { v.thr() } catch { m += 2 } finally { m++ }"},
	{"a private getter", "m += V.pg(v)"}, {"a private setter", "V.ps(v); m++"}, {"a private method", "m += V.pm(v)"},
	{"a private getter of many layouts", "m += V.pg(laid(v))"}, {"a private setter of many layouts", "V.ps(laid(v)); m++"}, {"a private getter of many classes", "{ const K = made[turn++ & 7]; m += K.pg(new K(x)) }"},
	{"a getter through super", "m += new S(x).sg()"},
	{"instanceof", "m += (v instanceof HI) ? 2 : 3"}, {"a proxy's has", "m += ('a' in px(v)) ? 2 : 3"}, {"a proxy's delete", "m += (delete px(v).a) ? 2 : 3"},
	// Built-ins' callbacks and calls through them.
	{"forEach", "arr.forEach(() => { v.meth() }); m++"}, {"map", "m += arr.map(z => v.meth()).length"}, {"sort", "[2, 1].sort(() => v.meth()); m++"}, {"replace", "m += 'aba'.replace(/b/, () => v.meth()).length"}, {"reduce", "m += arr.reduce((p, q) => p + v.meth(), 0)"},
	{"JSON.stringify", "m += JSON.stringify(vj(v)).length"}, {"concat", "m += [].concat(cs(v)).length"}, {"Array.from", "m += Array.from(it(v)).length"},
	{"apply", "m += v.meth.apply(v, [1])"}, {"call", "m += v.meth.call(v)"}, {"Reflect.apply", "m += Reflect.apply(v.meth, v, [])"}, {"bind", "m += v.meth.bind(v)()"}, {"apply of arguments", "m += via(v, 1, 2)"}, {"apply of the loop's own arguments", "m += v.meth.apply(v, arguments)"},
	// Iterators, generators, spreads.
	{"a spread of an array", "m += v.meth(...arr)"}, {"a spread argument", "m += v.meth(...it(v))"}, {"a spread array", "m += [...it(v)].length"}, {"for of", "for (const z of it(v)) m += z"}, {"for of with a result's getter", "for (const z of results(v)) m += z"}, {"for of a generator", "for (const z of gen(v)) m += z"}, {"for of with a bound next", "for (const z of bn(v)) m += z"}, {"for of with a next that reads its arguments", "for (const z of an(v)) m += z"}, {"for of with a class's next", "for (const z of new It(v)) m += z"}, {"for of with a class's next and a result's getter", "for (const z of new Ir(v)) m += z"}, {"for of with a class's next that ends in a call", "for (const z of new In(v)) m += z"}, {"destructuring", "{ const [a, ...b] = it(v); m += a + b.length }"},
	{"an object's spread", "m += Object.keys({ ...og(v) }).length"}, {"an object's spread and no more", "{ const z = { ...og(v) }; m++ }"}, {"a class whose base has a getter", "{ class Q extends bc(v) {} m++ }"}, {"an object's rest", "{ const { q, ...z } = og(v); m += Object.keys(z).length }"},
	// Constructions.
	{"new", "m += new C1(v).r"}, {"new of a derived class", "m += new C2(v).r"}, {"new of a class with no constructor", "m += new C5(v).r"}, {"new of a function", "m += new C6(v).r"}, {"new of a function that returns a number", "m += new C7(v).r"}, {"new of a class whose loop calls super", "m += new C3(mk(), v).s"}, {"Reflect.construct", "m += Reflect.construct(C1, [v], C2).r"},
}

// breakWrites are operations that write what a loop's reads through a
// prototype chain depend on, with no script run.
var breakWrites = []struct{ name, src string }{
	{"a store", "x.k = 100"}, {"a keyed store", "x[kk] = 100"}, {"a megamorphic store", "for (const z of megas(x)) z.k = 100"}, {"Object.assign", "Object.assign(x, { k: 100 })"},
	{"defineProperty", "Object.defineProperty(x, 'k', { value: 100, configurable: true, writable: true })"}, {"setPrototypeOf", "Object.setPrototypeOf(x, { k: 100 })"}, {"a __proto__ store", "x.__proto__ = { k: 100 }"},
	{"a class's field", "new (class extends Ret { k = 100 })(x)"}, {"a declared class's field", "new F2(x)"}, {"a computed field", "new F3(x)"}, {"a constructor's store", "new F4(x)"},
	{"__defineGetter__", "x.__defineGetter__('k', () => 100)"}, {"a delete and a store", "delete x.z; x.k = 100"}, {"three stores", "x.z = 9; x.w = 1; x.k = 100"},
	{"a private field and a store", "new F5(x)"}, {"private methods and a store", "new F6(x)"},
}

// breakGlobals are those that write a global binding: in the runs that break
// nothing, another one of the same object, so that the site knows it.
var breakGlobals = []struct{ name, src string }{
	{"a global's store", "if (x === target) G = 100; else H = 100"}, {"a global object's keyed store", "globalThis[x === target ? gk : other()] = 100"}, {"Reflect.set of a global object", "Reflect.set(globalThis, x === target ? 'G' : 'H', 100)"},
	{"a function's global store", "setG(x)"}, {"a global object's defineProperty", "Object.defineProperty(globalThis, x === target ? 'G' : 'H', { value: 100 })"},
}

// breakElems are those that give a prototype of arrays an element, or, in the
// runs that break nothing, a property.
var breakElems = []struct{ name, src string }{
	{"an element's store", "AP[x === target ? 3 : 'q'] = 100"}, {"an element's store by a computed index", "AP[x === target ? i + 1 : 'q'] = 100"}, {"an element's store by its name", "OP[x === target ? '3' : other()] = 100"},
	{"an element of Object.prototype", "OP[x === target ? 3 : other()] = 100"}, {"a push", "AP.push.apply(AP, x === target ? [1, 1, 1, 100] : [])"}, {"a length and an element", "{ const a = x === target ? AP : []; a.length = 4; a[3] = 100 }"},
}

// breakKinds are what the loop reads, what breaks it, and the break's reason
// as the tier trace names it (jitDepsBreak): a property found up a prototype
// chain, a global binding never written, a hole asked for by in, which is
// false while no prototype has an element.
var breakKinds = []struct {
	name, read, change, reason string
	own                        []struct{ name, src string } // the uses besides breakUses
}{
	{"a chain's property", "o.k", "x.k = 100", "chain", breakWrites},
	{"a global", "G", "if (x === target) G = 100", "global", breakGlobals},
	{"no element", "(i in ho ? 100 : 1)", "if (x === target) AP[3] = 100", "no elements", breakElems},
}

// breakLevels are where the loop with the use runs: LOW is its function's
// body, which reads on after the use. Each runs it twice a call, the second
// time with the object that is broken. A class's own method is V.low, which
// reads v's private members itself.
var breakLevels = []struct{ name, src string }{
	{"a native callee's level", `function low(o, x) { LOW }
		function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) s = s * 3 + low(o, i ? x : plain()); return s }`},
	{"the code Go entered", `function live(o, x1) { let r = 0; for (let j = 0; j < 2; j++) { const x = j ? x1 : plain(); OPERANDS; let s = 0, m = 0; for (let i = 0; i < 6; i++) { s += READ; if (i == 2) { USE } } r = r * 3 + s * 10 + m } return r }`},
	// Past the frames from which on a call in tail position gives its frame up
	// (tailCallDepth).
	{"a level below others", `function low(o, x, n) { if (n > 0) return low(o, x, n - 1) + 1; LOW }
		function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) s = s * 3 + low(o, i ? x : plain(), 40); return s }`},
	{"an inlined callee", `function use(v, vb, m, x, i) { USE; return m }
		function low(o, x) { OPERANDS; let s = 0, m = 0; for (let i = 0; i < 6; i++) { s += READ; if (i == 2) m = use(v, vb, m, x, i) } return s * 10 + m }
		function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) s = s * 3 + low(o, i ? x : plain()); return s }`},
	{"a level below a generator", `function low(o, x) { LOW }
		function* steps(o, x) { yield low(o, plain()); yield low(o, x) }
		function live(o, x) { let s = 0; for (const z of steps(o, x)) s = s * 3 + z; return s }`},
	{"a generator", `function* low(o, x) { OPERANDS; let s = 0, m = 0; for (let i = 0; i < 6; i++) { s += READ; if (i == 2) { USE } if (i == 1) yield s } yield s * 10 + m }
		function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) for (const z of low(o, i ? x : plain())) s = s * 3 + z; return s }`},
	{"a class's own method", `function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) s = s * 3 + V.low(o, i ? x : plain()); return s }`},
	{"a level the handlers called", `function low(o, x) { LOW }
		function mid(o, x) { return low(o, x) + 1 }
		function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) s = s * 3 + mid(o, i ? x : plain()); return s }`},
}

// breakInlined is the inlined callee of breakLevels, breakGenerator,
// breakOwnMethod and breakBelowHandlers its last three.
const breakInlined, breakGenerator, breakOwnMethod, breakBelowHandlers = 3, 5, 6, 7

// breakCallees are which of the functions the uses run have no compiled
// code, so that the handlers run them: each way the callee that breaks the
// code comes back to the level that waits. v's are its methods, accessors and
// conversions, private ones too. Apart, no function is inlined: the smallest
// constructor is a native call's callee then, whose window Go finds.
var breakCallees = []struct {
	name              string
	vs, change, apart bool
}{
	{"v's functions the handlers'", true, false, false},
	{"and what breaks the code", true, true, false},
	{"all compiled", false, false, false},
	{"all compiled, none inlined", false, false, true},
}

// breakCompiled and breakApart are the last two of breakCallees.
const breakCompiled, breakApart = 2, 3

// breakUseSrc is the script of use at level, kind's: first() runs it with
// nothing broken until its code is compiled, second() breaks what the code
// depends on and leaves in answer what each call of live said. With locals
// the loop's function has breakLocals more registers. With again the loop
// reads a global besides, which early() has the use break: what runs after it
// is code compiled anew, at places that were left before.
func breakUseSrc(b breakRun, use string) string {
	level, read, change := b.level, breakKinds[b.kind].read, breakKinds[b.kind].change
	if b.again {
		read, change = read+" + W", "if (stage) { W = 1; return } "+change
	}
	const low = `OPERANDS; let s = 0, m = 0; for (let i = 0; i < 6; i++) { s += READ; if (i == 2) { USE } } return s * 10 + m`
	operands, more := "const v = new V(x), vb = new VB(x)", ""
	if b.locals {
		// Read before the loop alone: native code keeps none of them, so that
		// the frame of a level entered with its parameters alone, once Go has
		// written it, reaches past the window its callee had.
		for i := range breakLocals {
			operands += fmt.Sprintf(", l%d = v.n + %d", i, i)
			more += fmt.Sprintf(" + l%d", i)
		}
		operands += "; if (" + more[3:] + " < 0) return 0"
	}
	live := strings.NewReplacer("LOW", strings.NewReplacer("OPERANDS", operands, "USE", use, "READ", read).Replace(low),
		"OPERANDS", operands, "USE", use, "READ", read).Replace(breakLevels[level].src)
	own := ""
	if level == breakOwnMethod {
		own = strings.NewReplacer("OPERANDS", operands, "USE", strings.NewReplacer("V.pg(v)", "v.#g", "V.ps(v)", "v.#g = 1", "V.pm(v)", "v.#m()").Replace(use),
			"READ", read).Replace("static low(o, x) { " + low + " }")
	}
	return `
		var stage = 0; stage = 1; stage = 0;
		var W = 0, before = ""; before = "before ";
		var G = 1, H = 1, gk = "G", ho = [, , , , , , , ,], AP = Array.prototype, OP = Object.prototype;
		var turn = 0, others = ["H", "I", "J", "K", "L", "M", "N", "O"];
		function other() { return others[turn++ & 7] } // so many names that a site keeps none of them
		var calls = 0, answer, arr = [1, 2, 3], arr2 = [1, 2, 3], arr3 = [1, 2, 3], sy = Symbol("sy"), sm = Symbol("sm"), kk = "k", gxs = ["gx", "gx"], ta = new Float64Array(2), dt = new Date(5);
		var wb = { valueOf: (function () { calls++; return 2 }).bind(null) };
		function A() { this.a = 1 } A.prototype.k = 1; A.prototype.j = 1;
		function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.z = 3;
		new A; new A; new B; new B;
		var mk = () => new B, target = B.prototype;
		function plain() { return Object.create({ q: 1 }) }
		function setG(x) { if (x === target) G = 100 }
		function change(x) { calls++; ` + change + ` }
		class V {
			constructor(x) { this.x = x; this.n = 0 }
			valueOf() { change(this.x); return 1 }
			toString() { change(this.x); return "1" }
			get gx() { change(this.x); return 2 }
			set gx(q) { change(this.x) }
			get [sy]() { change(this.x); return 2 }
			[sm]() { change(this.x); return 2 }
			meth() { change(this.x); return 2 }
			mt() { change(this.x); return two(this) }
			ma() { change(this.x); return kept(this, 1) }
			thr() { change(this.x); throw 5 }
			get #g() { change(this.x); return 2 }
			set #g(q) { change(this.x) }
			#m() { change(this.x); return 2 }
			static pg(v) { return v.#g }
			static ps(v) { v.#g = 1 }
			static pm(v) { return v.#m() }
			` + own + `
		}
		class VB { constructor(x) { this.x = x } valueOf() { change(this.x); return 2n } }
		class HI { static [Symbol.hasInstance](v) { change(v.x); return true } }
		class S extends V { sg() { return super.gx } }
		var made = others.map(() => class { #p = 1; constructor(x) { this.x = x } get #g() { change(this.x); return 2 } static pg(v) { return v.#g } });
		function laid(v) { v[other()] = 1; return v }
		function px(v) { return new Proxy({ a: 1 }, { has() { change(v.x); return true }, deleteProperty() { change(v.x); return true } }) }
		function vj(v) { return { toJSON() { change(v.x); return 12 } } }
		function via(v) { return v.meth.apply(v, arguments) }
		function it(v) { let c = 0; return { [Symbol.iterator]() { return this }, next() { if (c == 1) change(v.x); return { value: 1, done: c++ == 3 } } } }
		function two(v) { return v.n + 2 }
		function kept(v, n) { return arguments.length + v.n + n }
		function step(o) { const c = o.c++; if (c == 1) change(o.v.x); return { value: 1, done: c == 3 } }
		function bn(v) { return { [Symbol.iterator]() { return this }, next: step.bind(null, { c: 0, v }) } }
		function an(v) { return { c: 0, v, [Symbol.iterator]() { return this }, next() { const o = this, n = arguments.length; const c = o.c++; if (c == 1) change(o.v.x); return { value: 1 + n, done: c == 3 } } } }
		class It { constructor(v) { this.v = v; this.c = 0 } [Symbol.iterator]() { return this } next() { if (this.c == 1) change(this.v.x); return { value: 1, done: this.c++ == 3 } } }
		class Ir extends It { next() { const v = this.v, c = this.c++; return { get value() { if (c == 1) change(v.x); return 1 }, done: c == 3 } } }
		class In extends It { next() { return step(this) } }
		function bc(v) { const f = function () { }.bind(null); Object.defineProperty(f, "prototype", { get() { change(v.x); return null } }); return f }
		function results(v) { let c = 0; return { [Symbol.iterator]() { return this }, next() { return { get value() { if (c == 2) change(v.x); return 1 }, done: c++ == 3 } } } }
		function* gen(v) { yield 1; change(v.x); yield 2 }
		function og(v) { return { q: 1, get b() { change(v.x); return 1 }, c: 2 } }
		function cs(v) { return { get [Symbol.isConcatSpreadable]() { change(v.x); return false } } }
		function lg(v) { return { get length() { change(v.x); return 4 } } }
		function megas(x) { return [{ a1: 1 }, { a2: 1 }, { a3: 1 }, { a4: 1 }, { a5: 1 }, { a6: 1 }, { a7: 1 }, { a8: 1 }, { a9: 1 }, x] }
		class C1 { constructor(v) { change(v.x); this.r = 2 } }
		class C2 extends C1 { constructor(v) { super(v); this.t = 1 } }
		class C3 extends C1 { constructor(o, v) { let s = 0; for (let i = 0; i < 6; i++) { s += ` + read + `; if (i == 2) super(v) } this.s = s } }
		class C5 extends C1 {}
		function C6(v) { change(v.x); this.r = 2 }
		function C7(v) { change(v.x); this.r = 2; return 9 }
		class Ret { constructor(x) { return x } }
		class F2 extends Ret { k = 100 }
		class F3 extends Ret { [kk] = 100 }
		class F4 extends Ret { constructor(x) { super(x); this.k = 100 } }
		class F5 extends Ret { #p = 1; constructor(x) { super(x); this.k = 100 } }
		class F6 extends Ret { #m() { } get #g() { return 1 } constructor(x) { super(x); this.k = 100 } }
		` + live + `
		function first(n) { for (let r = 0; r < n; r++) live(mk(), plain()) }
		function early() {
			const c = calls;
			stage = 1;
			before += live(mk(), plain()) + ", " + (calls - c) + " calls; ";
			stage = 0;
			W = 1; // where the use writes alone
		}
		function second() {
			const c = calls;
			let a;
			try { a = live(mk(), target) } catch (e) { a = e.message }
			answer = (W ? before : "") + a + ", " + (calls - c) + " calls; then " + live(mk(), plain());
		}`
}

// breakRun is one way of running a use: where, what is broken, whose
// callees are compiled, and whether the collector marks and the compiles
// are the background's.
type breakRun struct {
	kind, level, callees int
	marking, background  bool
	// table has the Go handler table run what the interpreter does, not the
	// native handlers: Go, not they, runs then what native code calls and
	// finishes what left it.
	table bool
	// locals has the loop's function have many registers, again its code
	// broken and compiled anew before the break that is asked about.
	locals, again bool
	// turns is how often live runs before the turn that breaks the code.
	turns int
	// calm has the runtime take none of the process's stress
	// (QJS_JIT_STRESS).
	calm bool
}

// asked reports whether b's compiles are as the test asks: under
// QJS_JIT_STRESS code comes and goes on its own.
func (b breakRun) asked() bool { return b.calm || breakAsked() }

// breakLocals is how many registers more the loop's function has where a run
// asks for many: more than native code's frame has words of its own.
const breakLocals = 40

// breakTurns are turns enough for all a run calls to be compiled.
const breakTurns = 60

func (b breakRun) String() string {
	s := fmt.Sprintf("%s, %s, %s, marking %v, background %v", breakKinds[b.kind].name, breakLevels[b.level].name, breakCallees[b.callees].name, b.marking, b.background)
	if b.table {
		s += ", the Go handler table"
	}
	if b.locals {
		s += ", many registers"
	}
	if b.again {
		s += ", broken before"
	}
	if b.calm {
		s += ", no stress"
	}
	if b.turns != breakTurns {
		s += fmt.Sprintf(", after %d turns", b.turns)
	}
	return s
}

// breakRuns are the runs of the uth use of kind: one that the handlers'
// breaker comes back to, of a native callee's level, the code Go entered or
// a level below others, one with each kind; two at an inlined callee, one
// where every callee is compiled and one where the breaker is not; one of
// the other levels, callees and modes, the next use the next; one of a
// native callee's level of many registers where every callee is a native
// call's; and one of the Go handler table's at each level in turn. With
// QUICKJS_JIT_FULL set they are all of them. None has src, the use, read the
// arguments of a generator, which is never compiled then. Where the process
// stresses the JIT, a constructor whose loop calls super has its runs again
// without the stress: in none with it does Go make a super() that breaks the
// code calling it (jitRegSuperMade).
func breakRuns(kind, u int, src string) []breakRun {
	var all []breakRun
	if jitFullTests {
		for level := range breakLevels {
			for callees := range breakCallees {
				for mode := range 4 {
					// All four ways of locals and again at each level and
					// callees, and of marking and background.
					all = append(all, breakRun{kind: kind, level: level, callees: callees, marking: mode&1 != 0, background: mode&2 != 0,
						locals: mode&1 != level&1, again: mode>>1 != callees&1, turns: breakTurns})
				}
				all = append(all, breakRun{kind: kind, level: level, callees: callees, marking: level&1 != callees&1, table: true, locals: level&2 != 0, again: callees&2 != 0, turns: breakTurns})
			}
		}
	} else {
		all = []breakRun{
			{kind: kind, level: (u + kind) % 3, callees: (u + kind) / 2 % 2, marking: u%4 >= 2, again: u%3 == 0, turns: breakTurns},
			{kind: kind, level: breakInlined, callees: breakCompiled, marking: u%4 < 2, locals: u%2 != 0, turns: breakTurns},
			{kind: kind, level: breakInlined, callees: u % 2, marking: u%4 >= 2, locals: u%3 == 0, turns: breakTurns},
			{kind: kind, level: 1 + u%(len(breakLevels)-1), callees: u / 2 % len(breakCallees), marking: u%2 != 0, background: true, locals: u%3 == 1, again: u%3 == 2, turns: breakTurns},
			{kind: kind, level: 0, callees: breakApart, marking: u%2 != 0, locals: true, again: u%4 >= 2, turns: breakTurns},
			{kind: kind, level: u % len(breakLevels), callees: u / 8 % len(breakCallees), marking: u%3 == 0, table: true, locals: u%5 == 0, again: u%4 == 1, turns: breakTurns},
		}
	}
	if !breakAsked() && strings.Contains(src, "new C3(") {
		for _, b := range all {
			b.calm = true
			all = append(all, b)
		}
	}
	return slices.DeleteFunc(all, func(b breakRun) bool { return b.level == breakGenerator && strings.Contains(src, "arguments") })
}

// breakTiers is the tiers the ith run of a kind's uth use is made with: both,
// or the optimizing one alone, by turns, so that each use has each in every
// other run; with QUICKJS_JIT_FULL set every run is made with each in turn.
func breakTiers(kind, u, i int) []Config {
	tiers := []Config{{JIT: true, JITNoBaseline: true}, {JIT: true}}
	if jitFullTests {
		return tiers
	}
	return tiers[(kind+u+i)%2:][:1]
}

// Code goes on after an operation only while what it depends on holds:
// whatever the operation ran or wrote that breaks it -- a conversion of
// either operand, an accessor, a built-in's callback, an iterator's step, a
// construction, a store of its own -- the level that waited leaves the code
// with the operation's answer, neither reading by what no longer holds nor
// running the operation, or any part of it, again. Each answer, with the
// count of the script's calls in it, is the interpreter's; and in each run
// something the loop's own code depended on broke.
//
// Wherever Go goes on in native code after what may have run script it asks
// whether the code is valid, and each such question decides in some run made
// without QUICKJS_JIT_FULL too: without it an answer is wrong. The run is
// one here, but for three of them: a private accessor's call and
// jitRegStretchEnd, which TestJITBreakingFirstCalls has, and a comparison a
// stub hands Go (jitCompareRestGo), which TestJITConversionsBreakCode has.
// Two decide in none: jitLeftForDue's only says where Go goes on, and what
// jitLinkInEnd goes on at in code whose dependency broke is the call's lazy
// prefix already (jitLazyFrames).
func TestJITBreakingUses(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The runs, those whose loop waited in its code for what the use called,
	// and how many there are.
	var ran, waited atomic.Int32
	runs := 0
	for kind, k := range breakKinds {
		uses := append(append([]struct{ name, src string }(nil), breakUses...), k.own...)
		for u, use := range uses {
			for i := range breakRuns(kind, u, use.src) {
				runs += len(breakTiers(kind, u, i))
			}
			t.Run(k.name+"/"+use.name, func(t *testing.T) {
				t.Parallel()
				want := map[string]string{}
				all, wait := 0, 0
				for i, b := range breakRuns(kind, u, use.src) {
					src := breakUseSrc(b, use.src)
					if _, ok := want[src]; !ok {
						want[src], _, _ = breakAnswer(t, Config{}, b, src)
					}
					for _, cfg := range breakTiers(kind, u, i) {
						got, broke, waits := breakAnswer(t, cfg, b, src)
						if got != want[src] {
							t.Errorf("%v, baseline tier %v: %s, the interpreter %s", b, !cfg.JITNoBaseline, got, want[src])
						}
						if !broke && b.asked() {
							countErrorf(t, "%v, baseline tier %v: nothing the loop's code depended on broke", b, !cfg.JITNoBaseline)
						}
						all++
						if waits {
							wait++
						}
					}
				}
				ran.Add(int32(all))
				waited.Add(int32(wait))
				if jitFullTests && breakAsked() && wait == 0 {
					countErrorf(t, "the loop's code waited for the use in none of %d runs", all)
				}
			})
		}
	}
	t.Cleanup(func() {
		// Fewer where -run chose among the uses.
		n, w := int(ran.Load()), int(waited.Load())
		t.Logf("%d runs of %d, the loop's code waiting for the use in %d", n, runs, w)
		if n == runs && breakAsked() && w*1000 < n*breakWaits {
			countErrorf(t, "the loop's code waited for the use in %d of %d runs, fewer than %d in a thousand", w, n, breakWaits)
		}
	})
}

// breakWaits is in how many of a thousand of a test's runs, at least, the
// loop's code waits in a call while the use breaks what it depends on. In the
// others it has left at the use, or in a callee it inlined, where Go goes on,
// and is asked before the loop goes on in it. It waited in 855 of a thousand
// of TestJITBreakingUses's runs, in 809 with QUICKJS_JIT_FULL, and in 815 of
// TestJITBreakingFirstCalls's: the same count in every run, on two machines,
// loaded or not, as nothing it counts goes by the clock. The room below is
// for changes of what native code leaves for, each of which moves a few uses;
// a use that loses all its waits is found by the full form, which asks for
// one of each use.
const breakWaits = 700

// breakAsked reports whether the process leaves the tests' compiles as they
// ask: it has no QJS_JIT_STRESS.
func breakAsked() bool { return jitStressDefault == (jitStressConfig{}) }

// TestJITBreakingFirstCalls breaks what the loop's code depends on as
// TestJITBreakingUses does, after each number of turns up to where all is
// compiled: so too in the first call its code makes of a function, before
// that has code a native caller enters, which Go makes and links once.
// v's functions read their arguments, as the handlers run no such function for
// a native caller (regCode's jitIn), and have a finally: without it the loop's
// code waited for them in 585 of a thousand runs.
func TestJITBreakingFirstCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Under checkptr one count of turns in three, each way, asks the same of
	// the pointers.
	every := 1
	if builtWithCheckptr() {
		every = 3
	}
	var ran, waited atomic.Int32
	runs := 0
	for _, use := range breakUses {
		switch use.name {
		case "a method", "a getter", "a setter", "a private getter", "a private setter", "a private method", "+v", "new", "for of", "map":
		default:
			continue
		}
		runs += 2 * 2 * 2 * 24 / every * 2
		t.Run(use.name, func(t *testing.T) {
			t.Parallel()
			for _, level := range []int{0, breakOwnMethod} {
				src := strings.ReplaceAll(breakUseSrc(breakRun{level: level}, use.src), "{ change(this.x)", "{ try { this.n += arguments.length } finally { this.n++ } change(this.x)")
				for _, src := range []string{src, strings.NewReplacer("i ? x : plain()", "i ? plain() : x").Replace(src)} {
					for n := 0; n < 2*24; n += every {
						b := breakRun{level: level, callees: breakCompiled, marking: n&1 != 0, table: n >= 24, turns: n % 24}
						want, _, _ := breakAnswer(t, Config{}, b, src)
						for _, cfg := range []Config{{JIT: true}, {JIT: true, JITNoBaseline: true}} {
							got, _, waits := breakAnswer(t, cfg, b, src)
							if got != want {
								t.Errorf("%v, baseline tier %v: %s, the interpreter %s", b, !cfg.JITNoBaseline, got, want)
							}
							if ran.Add(1); waits {
								waited.Add(1)
							}
						}
					}
				}
			}
		})
	}
	t.Cleanup(func() {
		n, w := int(ran.Load()), int(waited.Load())
		t.Logf("%d runs of %d, the loop's code waiting for the use in %d", n, runs, w)
		if n == runs && breakAsked() && w*1000 < n*breakWaits {
			countErrorf(t, "the loop's code waited for the use in %d of %d runs, fewer than %d in a thousand", w, n, breakWaits)
		}
	})
}

// breakAnswer is what src's second() answers in a runtime of cfg run as b
// says; whether something the loop's own code depended on broke meanwhile --
// not what another function's did, as a use's store may; and whether that code
// was waiting for the use then, in a run or a native callee's level.
func breakAnswer(t *testing.T, cfg Config, b breakRun, src string) (answer string, broke, waits bool) {
	t.Helper()
	r := newTestRuntime(t, cfg.withNative(!b.table))
	var loop *closure // the loop's function
	var reason string // what is to break its code
	if cfg.JIT {
		if b.calm {
			r.jitStress = jitStressConfig{}
		}
		r.SetJITWarmUp(8, 8)
		r.SetJITBackground(false)
		if b.marking {
			marking := uint8(1)
			r.jitTest.marking = &marking
			if r.jit != nil {
				r.jit.jitSetEncoding()
			}
		}
		if breakCallees[b.callees].apart {
			r.jitTest.noInline = func(*bytecode.Function) bool { return true }
		}
		if b.background && b.asked() {
			r.jitStress = jitStressConfig{background: true, checks: 3}
		}
		r.jitTest.tierHook = func(e JITTierEvent) {
			if loop == nil || !e.Deopt || e.Func.Name != loop.fn.Name || e.Reason != reason {
				return
			}
			broke = true
			for _, l := range r.jitLevelsForTest() {
				waits = waits || l.fn == loop.fn
			}
			for i := range min(len(r.jit.regRuns), r.jit.ctxTop+1) {
				run := &r.jit.regRuns[i]
				waits = waits || run.f != nil && run.f.cl != nil && run.f.cl.fn == loop.fn
			}
		}
	}
	run := func(src string) Value {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("%v: %v", b, err)
		}
		return v
	}
	run(src)
	refuse := func(o Object) {
		if o != 0 && r.objFn(o) != nil && r.objFn(o).closure != nil {
			r.objFn(o).closure.closureCode.jitRegRefused = true
		}
	}
	if b.level == breakBelowHandlers {
		refuse(run("mid").Object())
	}
	if breakCallees[b.callees].change {
		refuse(run("change").Object())
	}
	for _, s := range []string{"V.prototype", "VB.prototype", "new V(null)"} {
		if !breakCallees[b.callees].vs {
			break
		}
		o := run(s).Object()
		for _, k := range r.objShape(o).keys {
			if p := r.objGetOwn(o, k.key); p.isAccessor() {
				pair := p.value().accessorPair()
				refuse(r.accessorGetter(pair))
				refuse(r.accessorSetter(pair))
			} else if p.ok() && p.value().IsObject() {
				refuse(p.value().Object())
			}
		}
	}
	run(fmt.Sprintf("first(%d)", b.turns))
	reason = breakKinds[b.kind].reason
	if b.again {
		reason = "global"
	}
	loop = r.objFn(run("V.low || (typeof low == 'function' ? low : live)").Object()).closure
	if b.again {
		run("early()")
		if cfg.JIT && !broke && b.asked() {
			countErrorf(t, "%v, baseline tier %v: nothing the loop's code depended on broke the first time", b, !cfg.JITNoBaseline)
		}
		loop, broke, waits = nil, false, false
		run(fmt.Sprintf("first(%d)", b.turns))
		reason = breakKinds[b.kind].reason
		loop = r.objFn(run("V.low || (typeof low == 'function' ? low : live)").Object()).closure
	}
	run("second()")
	loop = nil
	if r.jit != nil {
		if n := len(r.jit.inLeft); n != 0 {
			t.Errorf("%v, baseline tier %v: %d calls left to their refusal never answered", b, !cfg.JITNoBaseline, n)
		}
	}
	return r.strGo(run("answer").String()), broke, waits
}
