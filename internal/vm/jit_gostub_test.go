//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// mathStubSetup's loops have Go compute Math's functions through their own
// routines (abi.GoStub): Math.pow and ** of what is no exact power, % of
// what is no integer's, sin, exp, log, cbrt and tanh, atan2 and hypot --
// NaN, the infinities, the zeros of either sign, denormals among the
// operands -- with an int32 and a float live across each, which the routine
// clobbers the registers of. Each result's bits, NaN made one marker, go to
// a Float64Array whose words are hashed, so that a result whose sign or
// last bit differs differs.
const mathStubSetup = `
const xs = [2.5, -2, 0, -0, NaN, Infinity, -Infinity, 5e-324, 7, -3.75, 1e300, 0.1]
const ys = [0.5, -1.5, 3.25, NaN, -0, 1e10, -Infinity, 0.1, 2, -3, Infinity, 1e-310, 7.5]
function hash(out) { const u = new Uint32Array(out.buffer); let h = 0; for (let i = 0; i < u.length; i++) h = (Math.imul(h, 31) + u[i]) | 0; return h }
function put(out, i, r) { out[i] = r !== r ? -12345.5 : r }
function pows(n) {
	const out = new Float64Array(n * 2); let k = 3, f = 0.25
	for (let i = 0; i < n; i++) {
		const x = xs[i % xs.length], y = ys[i % ys.length]
		put(out, 2 * i, Math.pow(x, y) + k); put(out, 2 * i + 1, (x + f) ** y)
		k ^= i & 5; f += 0.5
	}
	return hash(out) + ':' + k + ':' + f
}
function mods(n) {
	const out = new Float64Array(n); let k = 1, f = 0.75
	for (let i = 0; i < n; i++) {
		const x = xs[i % xs.length] * f, y = ys[(i * 7) % ys.length]
		put(out, i, x % y + k); k = (k * 3 + i) & 255; f += 0.125
	}
	return hash(out) + ':' + k + ':' + f
}
function unary(n) {
	const out = new Float64Array(n * 5); let k = 2, f = 1.5
	for (let i = 0; i < n; i++) {
		const x = xs[i % xs.length] + f
		put(out, 5 * i, Math.sin(x)); put(out, 5 * i + 1, Math.exp(x / 7)); put(out, 5 * i + 2, Math.log(x))
		put(out, 5 * i + 3, Math.cbrt(x) * k); put(out, 5 * i + 4, Math.tanh(x))
		k = (k + i) % 11; f -= 0.375
	}
	return hash(out) + ':' + k + ':' + f
}
function binary(n) {
	const out = new Float64Array(n * 2); let k = 5, f = -0.5
	for (let i = 0; i < n; i++) {
		const x = xs[i % xs.length], y = ys[(i * 5) % ys.length] + f
		put(out, 2 * i, Math.atan2(x, y) * k); put(out, 2 * i + 1, Math.hypot(x, y) + f)
		k = (k ^ i) & 15; f += 0.25
	}
	return hash(out) + ':' + k + ':' + f
}
`

// The Math functions Go computes are made through their own routines
// (abi.Encoding's GoStubs), with no description of the call and no other
// call of Go on the way -- pow's and %'s too, which had saved every
// register around jit's callGo -- and give the interpreter's results bit
// for bit, the values live across them kept, with collections at the calls
// (jitTestConfig's goCallWork) and with the code compiled for a collector
// that marks.
func TestJITMathStubs(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		if marking {
			jitMarkingForTest(t)
		}
		calls := 0
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.goCallWork = func() {
				if calls++; calls%97 == 0 {
					runtime.GC()
				}
			}
		})
		var rounds []string
		for range 6 {
			rounds = append(rounds, "pows(200)", "mods(200)", "unary(100)", "binary(150)")
		}
		r := jitAgreesForTest(t, mathStubSetup, rounds...)
		for _, name := range []string{"pows", "mods", "unary", "binary"} {
			jitNativeForTest(t, r, name)
		}
		stubs, goCalls := r.jit.goStub, calls
		if _, err := r.Run(compileForTest(t, "''+pows(200)+mods(200)+unary(100)+binary(150)")); err != nil {
			t.Fatal(err)
		}
		// Of pow's 400 calls, those of an exact power are native, as are %'s
		// of integers; atan2's and hypot's 300, and sin's 100 at least, are
		// Go's.
		got := r.jit.goStub - stubs
		t.Logf("marking %v: %d calls through the routines", marking, got)
		if got < 200+2*150+100 {
			t.Errorf("marking %v: %d calls of Math's functions through their routines", marking, got)
		}
		if calls == goCalls {
			t.Errorf("marking %v: the routines did not do the test's work at a call of Go", marking)
		}
	}
}

// stringStubSetup's loops have Go make a string's + through the routines of
// their own (abi.GoStubAppend, GoStubAdd, GoStubConcat): a builder's
// s += x of strings, numbers, booleans and null, a prepend, a template of
// four parts and a concatenation of three, with an int32 and a float live
// across each; withSymbol's + of a symbol, which Go refuses, leaves for
// the exit, which throws the interpreter's TypeError.
const stringStubSetup = `
const parts = ['ab', 7, 'c', true, null, -0, 1.5, 'xyz', 12345678901234567890n]
function build(n) {
	let s = '', p = '', t = '', k = 1, f = 0.5
	for (let i = 0; i < n; i++) {
		const x = parts[i % parts.length]
		s += x; p = (i % 10) + p.slice(0, 20)
		t = ` + "`" + `${x}-${k}:${f}|${i}` + "`" + ` + t.slice(0, 30)
		k = (k * 5 + i) & 1023; f += 0.25
	}
	return s.length + ':' + s.slice(-40) + ':' + p + ':' + t + ':' + k + ':' + f
}
function withSymbol(n) {
	let s = ''
	try { for (let i = 0; i < n; i++) s += (i == n - 3 ? Symbol('q') : 'z') } catch (e) { return e.constructor.name + ':' + s.length }
	return s
}
`

// A string's + Go makes -- a builder's append, any other +, a template's
// or a concatenation's parts joined -- goes through the operation's own
// routine (abi.Encoding's GoStubs), its operands in the context's GoArgs,
// past jitGoDirect's and jitHostCall's dispatch, with the interpreter's
// answers, a refusal leaving for the exit, which throws as the interpreter
// does; with collections at the calls and with the code compiled for a
// collector that marks.
func TestJITStringStubs(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		if marking {
			jitMarkingForTest(t)
		}
		calls := 0
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.goCallWork = func() {
				if calls++; calls%89 == 0 {
					runtime.GC()
				}
			}
		})
		var rounds []string
		for range 6 {
			rounds = append(rounds, "build(300)", "withSymbol(40)")
		}
		r := jitAgreesForTest(t, stringStubSetup, rounds...)
		jitNativeForTest(t, r, "build")
		stubs := r.jit.goStub
		if _, err := r.Run(compileForTest(t, "''+build(300)")); err != nil {
			t.Fatal(err)
		}
		// An append, a + and a template's parts a turn, at least.
		if got := r.jit.goStub - stubs; got < 3*300 {
			t.Errorf("marking %v: %d calls of a string's + through their routines in 300 turns", marking, got)
		}
	}
}

// keyedStubSetup's loops have Go make the keyed operations native code
// leaves to it through their routines (abi.GoStubDelete, GoStubIndexOf,
// GoStubIndex, GoStubKeyedWrite, GoStubHas): a property's delete, sloppy
// and strict, a frozen object's in strict code throwing its TypeError
// from the exit; a string's and an array's search, from a position too; a
// read and a write by keys no array's index -- strings, a symbol, a number
// past the elements -- and the in operator, a proxy's has trap among them,
// which Go refuses, the exit running it.
const keyedStubSetup = `
const keys = ['a', 'b', 'length', 'x1', 'q', 'zz']
const sym = Symbol('s')
const handler = { has(t, k) { trapped++; return k === 'q' } }
let trapped = 0
function keyed(n) {
	let h = 0, k = 7, f = 0.5
	for (let i = 0; i < n; i++) {
		const o = { a: 1, b: 2, x1: i, [sym]: 3 }
		const key = keys[i % keys.length]
		o[key + (i & 1)] = i; o[sym] = h
		h = (h * 31 + (o[key] | 0) + (o['a' + (i & 1)] | 0) + ((key in o) ? 1 : 0)) | 0
		delete o[key]; delete o.b
		h = (h + Object.keys(o).length + ('hello world'.indexOf(key.charAt(0), i % 4)) + [3, 1, i, 4].indexOf(i, 1) + ('b' in o ? 1 : 0)) | 0
		k = (k * 3 + i) & 255; f += 0.125
	}
	return h + ':' + k + ':' + f
}
function strictDelete(n) {
	'use strict'
	const frozen = Object.freeze({ a: 1, b: 2 })
	let d = 0
	try { for (let i = 0; i < n; i++) { const o = { a: i, b: 1 }; delete o[keys[i % 2]]; d += Object.keys(o).length; if (i == n - 2) delete frozen[keys[i % 2]] } } catch (e) { return e.constructor.name + ':' + d }
	return 'no error:' + d
}
function proxied(n) {
	trapped = 0
	const p = new Proxy({}, handler)
	let c = 0
	for (let i = 0; i < n; i++) { const t = i % 5 == 4 ? p : { q: 1 }; if (keys[i % keys.length] in t) c++ }
	return c + ':' + trapped
}
`

// The keyed operations Go makes go through their own routines
// (abi.Encoding's GoStubs), past jitGoDirect's and jitHostCall's dispatch,
// with the interpreter's answers, what Go refuses -- a strict delete that
// throws, a proxy's trap -- leaving for the exit, which makes it as the
// interpreter does; with collections at the calls and with the code
// compiled for a collector that marks.
func TestJITKeyedStubs(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		if marking {
			jitMarkingForTest(t)
		}
		calls := 0
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.goCallWork = func() {
				if calls++; calls%83 == 0 {
					runtime.GC()
				}
			}
		})
		var rounds []string
		for range 6 {
			rounds = append(rounds, "keyed(200)", "strictDelete(60)", "proxied(60)")
		}
		r := jitAgreesForTest(t, keyedStubSetup, rounds...)
		jitNativeForTest(t, r, "keyed")
		stubs := r.jit.goStub
		if _, err := r.Run(compileForTest(t, "''+keyed(200)")); err != nil {
			t.Fatal(err)
		}
		if got := r.jit.goStub - stubs; got < 2*200 {
			t.Errorf("marking %v: %d keyed calls of Go through their routines in 200 turns", marking, got)
		}
	}
}

// plainStubSetup's loops have Go make the calls it makes without a frame
// through their routines, by kind (abi.GoStubSet, GoStubForOf, GoStubRest,
// GoStubStep, GoStubForIn): a destructuring's rest of an array and a
// for...of over one -- a hole's and a getter's element among them, which
// the step makes with its frame -- a for...in over objects of several
// layouts and a proxy's, which runs its trap with the frame, and writes of
// many layouts' properties, a setter's among them, run with the frame.
const plainStubSetup = `
let got = 0
const withGetter = [1, 2, 3]; Object.defineProperty(withGetter, 5, { get() { got++; return 9 } })
const arrays = [[1, 2, 3, 4], [5, , 7], withGetter, [8]]
const shapes = [{ a: 1 }, { b: 2, a: 3 }, { c: 4, d: 5, a: 6 }, { set a(v) { got += v } }, { e: 7 }]
const prox = new Proxy({ p: 1, q: 2 }, { ownKeys(t) { got++; return Reflect.ownKeys(t) } })
function plain(n) {
	got = 0
	let h = 0, k = 3, f = 0.25
	for (let i = 0; i < n; i++) {
		const [x, ...rest] = arrays[i % arrays.length]
		for (const y of arrays[(i + 1) % arrays.length]) h = (h * 7 + (y | 0)) | 0
		const o = shapes[i % shapes.length]
		for (const key in (i % 9 == 8 ? prox : o)) h = (h + key.length) | 0
		o.a = i
		h = (h * 31 + (x | 0) + rest.length) | 0
		k = (k * 5 + i) & 255; f += 0.5
	}
	return h + ':' + k + ':' + f + ':' + got
}
`

// The calls Go makes without a frame where it can -- a property's write,
// a for...of's cursor, a destructuring's rest, a loop's step, a for...in's
// cursor -- go through their own routines by kind (abi.Encoding's
// GoStubs), and with their frame where that does not make them, with the
// interpreter's answers; with collections at the calls and with the code
// compiled for a collector that marks.
func TestJITPlainStubs(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		if marking {
			jitMarkingForTest(t)
		}
		calls := 0
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.goCallWork = func() {
				if calls++; calls%79 == 0 {
					runtime.GC()
				}
			}
		})
		var rounds []string
		for range 8 {
			rounds = append(rounds, "plain(180)")
		}
		r := jitAgreesForTest(t, plainStubSetup, rounds...)
		jitNativeForTest(t, r, "plain")
		stubs := r.jit.goStub
		if _, err := r.Run(compileForTest(t, "''+plain(180)")); err != nil {
			t.Fatal(err)
		}
		if got := r.jit.goStub - stubs; got < 2*180 {
			t.Errorf("marking %v: %d calls of Go by kind through their routines in 180 turns", marking, got)
		}
	}
}

// compareStubSetup's loops branch on comparisons that meet objects, which
// Go compares whole through their routine (abi.GoStubCompare): of two
// registers, of a register and an immediate, a loose equality -- each
// object converted by its valueOf, which counts its calls and writes a
// binding the loop reads -- and of primitives at the same sites, which Go
// compares without the frame; one valueOf throws, inside a try, which
// the exit finishes.
const compareStubSetup = `
let conv = 0, seen = 0
function V(v) { this.v = v }
V.prototype.valueOf = function () { conv++; seen = this.v; return this.v }
const bad = { valueOf() { throw new RangeError('no') } }
const vals = [new V(1), new V(7), 3, '5', new V(5)]
function cmp(n) {
	conv = 0
	let h = 0
	for (let i = 0; i < n; i++) {
		const a = vals[i % vals.length], b = vals[(i + 2) % vals.length]
		if (a < b) h = (h * 3 + 1) | 0
		if (a >= 4) h = (h * 5 + 2 + seen) | 0
		if (a == 5) h = (h * 7 + 3) | 0
		for (let j = 0; j < 24; j++) h = (h * 31 + j) | 0
	}
	return h + ':' + conv
}
function thrower(n) {
	let k = 0
	for (let i = 0; i < n; i++) {
		try {
			if ((i % 50 == 49 ? bad : new V(i)) < 10) k++
		} catch (e) { k += e instanceof RangeError ? 100 : 1000 }
	}
	return k
}
`

// A branch's comparison Go makes whole (ssa.CallSite's Compare) goes
// through its own routine (abi.GoStubCompare), of its two operands: without
// the frame for primitives, with it for an object's valueOf, which may
// write a binding the code reads after; a valueOf that throws is thrown
// from the exit to the frame's handler. The interpreter's answers, with
// collections at the calls and with the code compiled for a collector
// that marks.
func TestJITCompareStubs(t *testing.T) {
	// Serial: forces collections (runtime.GC at every 83rd call of Go),
	// each of every running test's heap: beside the parallel tests it
	// took ten to twenty times as long, and slowed the rest.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		if marking {
			jitMarkingForTest(t)
		}
		calls := 0
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.goCallWork = func() {
				if calls++; calls%83 == 0 {
					runtime.GC()
				}
			}
		})
		var rounds []string
		for range 30 {
			rounds = append(rounds, "cmp(210)", "thrower(200)")
		}
		r := jitAgreesForTest(t, compareStubSetup, rounds...)
		jitNativeForTest(t, r, "cmp")
		stubs := r.jit.goStub
		if _, err := r.Run(compileForTest(t, "''+cmp(210)")); err != nil {
			t.Fatal(err)
		}
		if got := r.jit.goStub - stubs; got < 2*210 {
			t.Errorf("marking %v: %d comparisons through their routine in 210 turns", marking, got)
		}
	}
}

// viaLeafSetup's loops call a leaf through Function.prototype.call --
// hasOwnProperty.call(o, k) of a local, own and missing keys, an array's
// index among them -- once of null, which throws the interpreter's
// TypeError from the exit; ownsOf's call meets hasOwnProperty, then a
// function of the script's, which its check sends the general way.
const viaLeafSetup = `
const objs = [{ a: 1, b: undefined }, [7, 8], { length: 0 }, Object.create({ a: 2 })]
const ks = ['a', 'b', 0, 'length', 'toString', '1']
function owns(n, bad) {
	const own = Object.prototype.hasOwnProperty
	let c = 0, h = 1
	try {
		for (let i = 0; i < n; i++) {
			if (own.call(i == bad ? null : objs[i % objs.length], ks[i % ks.length])) c++
			h = (h * 3 + c) & 1023
		}
	} catch (e) { return e.constructor.name + ':' + c }
	return c + ':' + h
}
function ownsOf(n, own) {
	let c = 0
	for (let i = 0; i < n; i++) if (own.call(objs[i % objs.length], ks[i % ks.length])) c++
	return c
}
`

// A method call of a leaf through the realm's Function.prototype.call,
// G.call(x, ...), learned at its plain call of Go (jitViaLeafSeen), is made
// as a leaf's call of G once the code is compiled again (ssa's
// windowViaLeaf, through abi.Encoding's LeafFast): no call of Go's
// dispatch, nor the plain call's decode, at each; with the interpreter's
// answers -- of null, which throws from the exit, and of a call that meets
// another function, which its check sends the general way; with
// collections at the calls and with the code compiled for a collector that
// marks.
func TestJITViaLeaf(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		if marking {
			jitMarkingForTest(t)
		}
		calls := 0
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.goCallWork = func() {
				if calls++; calls%71 == 0 {
					runtime.GC()
				}
			}
		})
		var rounds []string
		for range 8 {
			rounds = append(rounds, "owns(300, -1)", "ownsOf(200, Object.prototype.hasOwnProperty)")
		}
		rounds = append(rounds, "owns(300, 150)", "owns(300, -1)")
		for range 4 {
			rounds = append(rounds, "ownsOf(200, function (k) { return k === 'a' })", "ownsOf(200, Object.prototype.hasOwnProperty)")
		}
		r := jitAgreesForTest(t, viaLeafSetup, rounds...)
		e := jitNativeForTest(t, r, "owns")
		if len(e.viaLeaves) == 0 {
			t.Errorf("marking %v: owns learned no leaf called through call", marking)
		}
		leaves, goFast, stubs := r.jit.leafFast, r.jit.goFast, r.jit.goStub
		if _, err := r.Run(compileForTest(t, "''+owns(300, -1)")); err != nil {
			t.Fatal(err)
		}
		if got := r.jit.leafFast - leaves; got < 300 {
			t.Errorf("marking %v: %d of 300 hasOwnProperty.call made as a leaf's call", marking, got)
		}
		if r.jit.goFast != goFast || r.jit.goStub-stubs > 2 {
			t.Errorf("marking %v: %d calls through GoFast, %d through routines of their own", marking, r.jit.goFast-goFast, r.jit.goStub-stubs)
		}
	}
}

// builtinCallSetup's loop calls built-ins of native bodies, no leaves, at
// the run's own level -- String.prototype.slice and Object.keys at every
// turn, Array.prototype.slice and JSON.parse at some -- and catches what
// JSON.parse throws at a few, the stack's line of the loop's frame kept.
const builtinCallSetup = `
'use strict'
var abc = 'abcdefgh', O = {p: 1, q: 2, r: 3}, A3 = [1, 2, 3]
function work(n) {
	let s = 0, f = 0.5, out = ''
	for (let i = 0; i < n; i++) {
		s = (s + i * 3) | 0; s ^= s >>> 5; s = (s * 7 + 1) | 0; s ^= s << 3; s = (s + i) | 0; s ^= s >>> 7
		s = (s * 5 + 3) | 0; s ^= s >>> 11; s = (s + (i ^ s)) | 0; s ^= s << 2; s = (s + 1) | 0; s ^= s >>> 3
		s = (s + abc.slice(i & 3).length) | 0
		s = (s + Object.keys(O).length) | 0
		if ((i & 3) == 1) s = (s + A3.slice(i & 1).length) | 0
		if ((i & 7) == 2) s = (s + JSON.parse('{"a":' + (i & 15) + '}').a) | 0
		if ((i & 255) == 7) { try { JSON.parse('{bad' + i) } catch (e) { out += e.name + ':' + e.stack.split('\n')[1] + ';' } }
		f += 0.25
	}
	return s + ':' + f + ':' + out
}
`

// A built-in's call at the run's own level is made through the call's
// routine (abi.GoStubCall, jitCallGo) -- not GoFast's every question of
// every kind of call of Go -- and gives the interpreter's results, a throw
// the loop's handler catches and its stack trace among them.
func TestJITBuiltinCallRoutine(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var rounds []string
	for range 6 {
		rounds = append(rounds, "work(2000)")
	}
	r := jitAgreesForTest(t, builtinCallSetup, rounds...)
	jitNativeForTest(t, r, "work")
	stubs, fast := r.jit.goStub, r.jit.goFast
	if _, err := r.Run(compileForTest(t, "''+work(2000)")); err != nil {
		t.Fatal(err)
	}
	gotStubs, gotFast := r.jit.goStub-stubs, r.jit.goFast-fast
	t.Logf("%d calls through the routines, %d through GoFast", gotStubs, gotFast)
	// slice and keys at each of 2,000 turns, Array's slice at 500, parse at
	// 250; GoFast's way the 8 calls of parse that throw, their site never
	// settled (jitRegCallSettle counts the calls that return), and the 8 of
	// split, a leaf's, after them.
	if gotStubs < 2*2000+500+250 || gotFast > 16 {
		t.Errorf("%d calls through the routines, %d through GoFast: want the built-ins' calls through the call's routine", gotStubs, gotFast)
	}
}
