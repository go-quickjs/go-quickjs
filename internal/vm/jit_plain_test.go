//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
	"unsafe"
)

// plainSetup's functions make the calls of Go a call from native code makes
// without a frame where they run nothing (jitGoCallPlain): a Map's and a
// Set's get, has, set, add and delete, a WeakMap's and a WeakSet's, of
// objects and an unregistered symbol, Date.now, String(x) of every kind of
// primitive, an array's length written, a write a site's cache answers --
// and, beside each, what still needs the frame: a receiver of the wrong
// kind, a key a weak collection takes none of, an object whose toString
// runs, a length that is no length or not writable, a setter, a read-only
// property.
const plainSetup = `
	function mapLoop(m, n) { let s = 0; for (let i = 0; i < n; i++) { if (m.set(i % 7, i) !== m) s -= 1000; if (m.has(i % 9)) s += m.get(i % 9); if (m.delete(i % 11)) s += 100 } return s }
	function maps(n) {
		const m = new Map(); const r = mapLoop(m, n);
		m.set(NaN, 1); m.set(-0, 2);
		return r + ':' + m.size + ':' + m.get(NaN) + ':' + m.get(0) + ':' + m.has(+0) + ':' + m.delete(99) + ':' + m.delete(NaN) + ':' + Object.is(m.keys().next().value, -0) + ':' + (m.set(5, 5) === m)
	}
	function setLoop(st, n) { let c = 0; for (let i = 0; i < n; i++) { if (st.add(i % 5) !== st) c -= 1000; if (st.has(i % 8)) c++; if (i % 13 === 0 && st.delete(i % 5)) c += 100 } return c }
	function sets(n) { const st = new Set(); const r = setLoop(st, n); return r + ':' + st.size + ':' + st.delete(1) + ':' + st.delete(1) + ':' + st.size + ':' + (st.add(-0) === st) + ':' + Object.is([...st].pop(), 0) }
	function wrongReceiver() { try { Map.prototype.get.call(new Set(), 1); return 'no' } catch (e) { return e.constructor.name } }
	function wrongDelete() { try { Map.prototype.delete.call(new Set([1]), 1); return 'no' } catch (e) { return e.constructor.name + ':' + Set.prototype.delete.call(new Set([1]), 1) } }
	var xs = [1, 2.5, -0, NaN, 'a', true, undefined, null, 10n, Symbol('d'), 1e21, -1e-7]
	function stringLoop(n) { let out = ''; for (let i = 0; i < n; i++) out = String(xs[i % xs.length]) + String() + String(i, 'x'); return out }
	function strings(n) { return stringLoop(n) + '|' + xs.map(x => String(x)).join(',') }
	var called = 0
	var withToString = { toString() { called++; return 'T' } }
	function stringObj(n) { called = 0; let s; for (let i = 0; i < n; i++) s = String(withToString); return s + called }
	function newString() { const s = new String(5); return typeof s + ':' + s.length }
	function lengthLoop(a, n) { for (let i = n; i-- > 0;) a.length = i; return a }
	function lengths(n) {
		const a = []; for (let i = 0; i < n; i++) a[i] = i;
		const r = lengthLoop(a, n).length; a.length = 3;
		const b = [1, 2, 3]; let e = ''; try { b.length = 1.5 } catch (x) { e = x.constructor.name }
		return r + ':' + a.length + ':' + (1 in a) + ':' + a[2] + ':' + e + ':' + b.length
	}
	function frozenLength() { 'use strict'; const a = Object.freeze([1, 2]); try { a.length = 0; return 'no' } catch (e) { return e.constructor.name + a.length } }
	function sloppyFrozenLength() { const a = Object.freeze([1, 2]); a.length = 0; return a.length }
	function sparseLength() { const a = []; a[100000] = 1; a.length = 5; return a.length + ':' + (100000 in a) }
	function writeLoop(n) { let o; for (let i = 0; i < n; i++) { o = {}; o.a = 1; o.b = 2; o.c = 3; o.d = 4; o.e = 5; o.f = 6; o.g = 7; o.h = 8; o.i = 9; o.j = 10; o.k = 11; o.a = 12 } return o }
	function writes(n) { return JSON.stringify(writeLoop(n)) }
	class WithSetter { set v(x) { this._v = x * 2 } }
	function setter(n) { const o = new WithSetter(); for (let i = 0; i < n; i++) o.v = i; return o._v }
	function readOnly(n) { const o = Object.defineProperty({}, 'x', { value: 1, writable: false }); for (let i = 0; i < n; i++) o.x = i; return o.x }
	function weakLoop(m, keys, n) { let s = 0; for (let i = 0; i < n; i++) { const k = keys[i % keys.length]; if (m.set(k, i) !== m) s -= 1000; if (m.has(keys[(i + 1) % keys.length])) s += m.get(k); if (i % 5 === 0 && m.delete(k)) s += 100 } return s }
	function weaks(n) {
		const keys = []; for (let i = 0; i < 7; i++) keys.push({ i });
		const m = new WeakMap(); const r = weakLoop(m, keys, n);
		const sym = Symbol('u'); m.set(sym, 'S');
		return r + ':' + m.has(keys[0]) + ':' + m.get(keys[1]) + ':' + m.get({}) + ':' + m.has(sym) + ':' + m.get(sym) + ':' + m.delete({}) + ':' + m.delete(sym) + ':' + m.has(sym)
	}
	function weakSetLoop(st, keys, n) { let c = 0; for (let i = 0; i < n; i++) { const k = keys[i % keys.length]; if (st.add(k) !== st) c -= 1000; if (st.has(keys[(i + 2) % keys.length])) c++; if (i % 4 === 0 && st.delete(k)) c += 100 } return c }
	function weakSets(n) { const keys = []; for (let i = 0; i < 5; i++) keys.push([i]); const st = new WeakSet(); const r = weakSetLoop(st, keys, n); return r + ':' + st.has(keys[0]) + ':' + st.has({}) + ':' + st.delete({}) }
	function weakErrors() {
		const out = [];
		for (const f of [() => new WeakMap().set(1, 1), () => new WeakMap().set(Symbol.for('r'), 1), () => new WeakSet().add('s'), () => WeakMap.prototype.get.call(new Map(), {}), () => WeakSet.prototype.has.call(new WeakMap(), {}), () => WeakMap.prototype.set.call({}, {}, 1)])
			try { f(); out.push('no') } catch (e) { out.push(e.constructor.name) }
		return out.join(',') + ':' + new WeakMap().get(1) + ':' + new WeakMap().has(1) + ':' + new WeakMap().delete(1) + ':' + new WeakSet().has(1)
	}
	function dateLoop(n) { let t = 0, ok = true; for (let i = 0; i < n; i++) { const d = Date.now(); if (d < t) ok = false; t = d } return ok && typeof t === 'number' && Number.isInteger(t) }
	function strLeafLoop(s, n) { let h = 0, out = ''; for (let i = 0; i < n; i++) { const k = i % 4; out = s.at(k) + s.codePointAt(k) + s.startsWith('a', k) + s.endsWith('d', k + 1) + s.toUpperCase() + s.toLowerCase() + s.trim() + s.trimStart() + s.trimEnd() + s.isWellFormed() + s.toWellFormed() + s.concat(k, 'z') + s.repeat(k) + s.padStart(k + 8, '-') + s.padEnd(k + 8) + s.normalize() + s.localeCompare('b') + String.fromCodePoint(65 + k); h = (h * 31 + out.length) | 0 } return h + '|' + out }
	function strLeaves(n) { return strLeafLoop(' aBcd ', n) }
	function numLeafLoop(xs, n) { let h = 0, out = ''; for (let i = 0; i < n; i++) { const x = xs[i % xs.length]; out = Number(x) + ':' + Boolean(x) + ':' + Number.isInteger(x) + ':' + Number.isSafeInteger(x); out += ':' + Number.isFinite(x) + ':' + Number.isNaN(x) + ':' + isNaN(x) + ':' + isFinite(x); out += ':' + parseFloat(x); h = (h * 31 + out.length) | 0 } return h + '|' + out }
	function numLeaves(n) { return numLeafLoop([1.5, '42', true, null, undefined, NaN, -0, '0x10', 1e21, ' 7px'], n) }
`

// plainRounds are plainSetup's calls and their answers, Node's
// (v26.10.0).
var plainRounds = [][2]string{
	{`maps(30)`, `2310:3:1:2:true:false:true:false:true`},
	{`sets(30)`, `320:4:false:false:4:true:false`},
	{`wrongReceiver()`, `TypeError`},
	{`wrongDelete()`, `TypeError:true`},
	{`strings(30)`, `true29|1,2.5,0,NaN,a,true,undefined,null,10,Symbol(d),1e+21,-1e-7`},
	{`stringObj(30)`, `T30`},
	{`newString()`, `object:1`},
	{`lengths(30)`, `0:3:false:undefined:RangeError:3`},
	{`frozenLength()`, `TypeError2`},
	{`sloppyFrozenLength()`, `2`},
	{`sparseLength()`, `5:false`},
	{`writes(30)`, `{"a":12,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9,"j":10,"k":11}`},
	{`setter(30)`, `58`},
	{`readOnly(30)`, `1`},
	{`weaks(30)`, `940:true:29:undefined:true:S:false:true:false`},
	{`weakSets(30)`, `820:true:false:false`},
	{`weakErrors()`, `TypeError,TypeError,TypeError,TypeError,TypeError,TypeError:undefined:false:false:false`},
	{`dateLoop(30)`, `true`},
	{`strLeaves(30)`, `-11054032|a97truefalse ABCD  abcd aBcdaBcd  aBcdtrue aBcd  aBcd 1z aBcd --- aBcd  aBcd     aBcd -1B`},
	{`numLeaves(30)`, `789818714|NaN:true:false:false:false:false:true:false:7`},
}

// A call of Go from native code that runs nothing -- a collection's
// lookup, addition or deletion, String of a primitive, an array's length
// written, a write its site's cache answers -- is made without the frame
// and the pins of one that may run script (jitGoCallPlain): each answer is
// Node's and the interpreter's, and the loops that make only such calls
// make none of Go's that count (ssaStats' goCalls) and never leave their
// code.
func TestJITPlainGoCalls(t *testing.T) {
	t.Parallel()
	jitOSRAtCompileForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const repeats = 6
	var rounds []string
	for range repeats {
		for _, r := range plainRounds {
			rounds = append(rounds, r[0])
		}
	}
	r := jitAgreesForTest(t, plainSetup, rounds...)
	for _, round := range plainRounds {
		v, err := r.Run(compileForTest(t, "''+("+round[0]+")"))
		if err != nil {
			t.Fatalf("%s: %v", round[0], err)
		}
		if got := v.String().Go(); got != round[1] {
			t.Errorf("%s = %s, want %s", round[0], got, round[1])
		}
	}
	// A collection's methods are read once in each invocation, by Go: a
	// call of Go with its frame at most in a round, which invokes its loop
	// once, against the thirty turns of each loop's -- counted over one
	// more round each, warm, as a loop compiled late counts those of its
	// warm-up too, and a caller compiled since calls it natively, no entry
	// of its own.
	for _, c := range [][2]string{
		{"mapLoop", "maps(30)"}, {"setLoop", "sets(30)"}, {"stringLoop", "strings(30)"},
		{"lengthLoop", "lengths(30)"}, {"writeLoop", "writes(30)"}, {"weakLoop", "weaks(30)"},
		{"weakSetLoop", "weakSets(30)"}, {"dateLoop", "dateLoop(30)"}, {"strLeafLoop", "strLeaves(30)"},
		{"numLeafLoop", "numLeaves(30)"},
	} {
		e := jitNativeForTest(t, r, c[0])
		calls, entries, hosts := e.ssaStats.goCalls, e.ssaStats.entries, e.ssaStats.hosts
		if _, err := r.Run(compileForTest(t, c[1])); err != nil {
			t.Fatalf("%s: %v", c[1], err)
		}
		calls, entries, hosts = e.ssaStats.goCalls-calls, e.ssaStats.entries-entries, e.ssaStats.hosts-hosts
		if calls > 1 || hosts != 0 {
			t.Errorf("%s made %d calls of Go with frames in a round (%d entries) and left its code %d times", c[0], calls, entries, hosts)
		}
	}
}

// The calls jitGoCallPlain makes are the realm's built-ins' alone: one
// replaced, or a receiver of the wrong kind, goes through the frame, which
// calls the replacement or throws as the built-in does.
func TestJITPlainGoCallsReplaced(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function loop(m, n) { let s = ''; for (let i = 0; i < n; i++) { m.set(i, i); s = m.delete(i) + ':' + String(i) } return s }
		function drive(m) { let s; for (let k = 0; k < 20; k++) s = loop(m, 30); return s }
	`
	for _, round := range [][2]string{
		// Node's (v26.10.0) answers.
		{`drive(new Map())`, `true:29`},
		{`(drive(new Map()), Map.prototype.delete = function (k) { return 'gone' + k }, drive(new Map()))`, `gone29:29`},
		{`(drive(new Map()), String = function (x) { return 'S' + x }, drive(new Map()))`, `true:S29`},
		{`(() => { drive(new Map()); try { return drive({ set() {}, delete: Map.prototype.delete }) } catch (e) { return e.constructor.name } })()`, `TypeError`},
	} {
		r := jitAgreesForTest(t, setup, round[0])
		v, err := r.Run(compileForTest(t, "''+("+round[0]+")"))
		if err != nil {
			t.Fatalf("%s: %v", round[0], err)
		}
		if got := v.String().Go(); got != round[1] {
			t.Errorf("%s = %s, want %s", round[0], got, round[1])
		}
	}
}

// Every leaf native code may call without a frame (jitLeafOp, of the
// runtime's leafFns) passes jitPlainSet's filter, however many there are: a
// table of them had taken 32, and left String's last two, by a map's order,
// to calls with frames.
func TestJITPlainSetHoldsEveryLeaf(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	n := 0
	for _, o := range r.leafFns {
		if fd := o.fn(); fd != nil && jitLeafOp(fd.elemOp) {
			n++
			if !r.jitPlainFn(uintptr(unsafe.Pointer(o))) {
				t.Errorf("leaf %d (op %d) is not in jitPlainSet", n, fd.elemOp)
			}
		}
	}
	if n <= 32 {
		t.Fatalf("%d leaves, want more than a table of 32 took", n)
	}
}

// TestJITNewTypedArrayPlain verifies direct TypedArray length construction
// through jitNewPlain from both root functions and native callees, including
// edge-case arguments (0, undefined, NaN, fractions, negative/Infinity RangeError,
// ArrayBuffer/array sources, and calling without new), idle and while marking.
func TestJITNewTypedArrayPlain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
	function makeU8(n) { return new Uint8Array(n); }
	function makeI32(n) { return new Int32Array(n); }
	function makeF64(n) { return new Float64Array(n); }
	function makeEmpty() { return new Uint8Array(); }
	function makeCallee(n) {
		const a = makeU8(n);
		const b = makeI32(n);
		return a.length + b.length + a.byteLength + b.byteLength + (a instanceof Uint8Array ? 1 : 0);
	}
	function runBatch(n) {
		let s = 0;
		for (let i = 0; i < 60; i++) {
			s += makeCallee(n);
			const f = makeF64(n);
			s += f.byteLength;
		}
		return s;
	}
	function checkEdge(x) {
		try {
			const a = makeU8(x);
			return a.length + ":" + a.byteLength + ":" + (a.length > 0 ? a[0] : -1);
		} catch (e) {
			return e.name;
		}
	}
	function callNoNew(n) {
		try {
			return Uint8Array(n);
		} catch (e) {
			return e.name;
		}
	}
	`
	rounds := []string{
		`runBatch(8)`,
		`runBatch(16)`,
		`runBatch(0)`,
		`makeEmpty().length`,
		`checkEdge(undefined)`,
		`checkEdge(NaN)`,
		`checkEdge(-0)`,
		`checkEdge(0.5)`,
		`checkEdge(-0.5)`,
		`checkEdge(3.9)`,
		`checkEdge(-1)`,
		`checkEdge(Infinity)`,
		`checkEdge([7, 8, 9])`,
		`checkEdge(new ArrayBuffer(5))`,
		`callNoNew(4)`,
	}
	for _, marking := range jitMarkingModes() {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			jitAgreesForTest(t, src, rounds...)
		})
	}
}
