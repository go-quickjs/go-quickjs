//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// keyOfBaseSetup makes functions that read and write one computed member
// with an expression between, whose key key_of_base converts once: f over
// numbers by index, g over an object's keys, h and its kind a logical
// assignment.
const keyOfBaseSetup = `
	var kinds = [Array, Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Int32Array, Uint32Array, Float32Array, Float64Array]
	function mk(K, n) { const a = new K(n); for (let i = 0; i < n; i++) a[i] = i; return a }
	function axpy(x, y, k, n) { for (let i = 0; i < n; i++) x[i] += k * y[i]; return x[n - 1] }
	function dec(x, y, k, n) { for (let i = 0; i < n; i++) x[i] -= y[i] & k; return x[0] }
	function orIn(x, y, n) { for (let i = 0; i < n; i++) x[i] ||= y[i]; return x[0] }
	function count(o, ks, w, n) { for (let i = 0; i < n; i++) o[ks[i & 3]] += w[i & 3] * 2; return o.b }
	function init(o, ks, w, n) { for (let i = 0; i < n; i++) o[ks[i & 3]] ??= w[i & 3] * 2; return o.b }
	const words = ['a', 'b', 'c', 'd'], sym = Symbol(), syms = [sym, sym, 'a', 1], ones = [1, 1, 1, 1]
	function obj() { return {a: 0, b: 0, c: 0, d: 0, 1: 0, [sym]: 0, get [sym]() { return this.a }, set [sym](v) { this.a = v }} }
`

// The key of a computed member that is read and then written, x[i] += v, is
// taken whatever its receiver is: over an Array, each kind of typed array,
// and then both in the one function, and by strings and symbols, the code
// is compiled for what its sites met, its deoptimizations and compiles a
// fixed few however long it runs. The key's guard had been an Array's
// element's, and built so whatever it had learned: over a Float64Array the
// loop deoptimized at each entry and was compiled again after each, 5,019
// times in 60 runs of NavierStokes with its Arrays made Float64Arrays.
func TestJITKeyOfBaseLearns(t *testing.T) {
	// Serial: its subtests hold the collector.
	type call struct {
		name, src      string
		guards, reopts uint64
	}
	var calls []call
	for i := range 10 {
		calls = append(calls,
			call{fmt.Sprintf("axpy%d", i), fmt.Sprintf("{ const x = mk(kinds[%[1]d], 64), y = mk(kinds[%[1]d], 64); for (let r = 0; r < 200; r++) axpy(x, y, 0.5, 64) }", i), 0, 0},
			call{fmt.Sprintf("dec%d", i), fmt.Sprintf("{ const x = mk(kinds[%[1]d], 64), y = mk(kinds[%[1]d], 64); for (let r = 0; r < 200; r++) dec(x, y, 1, 64) }", i), 0, 0},
			call{fmt.Sprintf("orIn%d", i), fmt.Sprintf("{ const x = mk(kinds[%[1]d], 64), y = mk(kinds[%[1]d], 64); for (let r = 0; r < 200; r++) orIn(x, y, 64) }", i), 0, 0})
	}
	calls = append(calls,
		call{"every kind", "for (const K of kinds) { const x = mk(K, 64), y = mk(K, 64); for (let r = 0; r < 100; r++) axpy(x, y, 0.5, 64) }", 1, 10},
		call{"strings", "{ const o = obj(); for (let r = 0; r < 200; r++) count(o, words, ones, 64) }", 1, 1},
		call{"symbols", "{ const o = obj(); for (let r = 0; r < 200; r++) count(o, syms, ones, 64) }", 1, 2},
		call{"strings, nullish", "{ const o = obj(); for (let r = 0; r < 200; r++) init(o, words, ones, 64) }", 1, 1},
	)
	if !regNativeDefault {
		// The Go table records no lattice: what a site meets, native code
		// learns at its exits, the code compiled again for it.
		for i := range calls {
			calls[i].guards, calls[i].reopts = calls[i].guards+2, calls[i].reopts+4
		}
	}
	for _, c := range calls {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: the collector is held.
				jitOSRAtCompileForTest(t)
				holdCollector(t)
				if marking {
					jitMarkingForTest(t)
				}
				r := newTestRuntime(t, Config{JIT: true})
				jitDefaultsForTest(r)
				if _, err := r.Run(compileForTest(t, keyOfBaseSetup+c.src)); err != nil {
					t.Fatal(err)
				}
				st := r.JITStats()
				if r.jit.guards > c.guards || st.Reoptimized > c.reopts || r.jit.topDeopts != 0 {
					t.Errorf("%d guard failures, %d compiles again, %d deoptimizations past a site's bound; want at most %d, %d and none",
						r.jit.guards, st.Reoptimized, r.jit.topDeopts, c.guards, c.reopts)
				}
				if st.Compiled == 0 || st.SSAEntries == 0 {
					t.Errorf("no native code ran: %+v", st)
				}
			})
		}
	}
}

// keyOfBaseEffects traces what each form of a member read and then written
// does, for each receiver and key: the key's conversion, once, after the
// receiver's check and before the read, the right side after it, and what
// a logical assignment that stores nothing leaves out.
const keyOfBaseEffects = `
	let log
	const say = s => { log.push(s) }, sym = Symbol('s'), y = [1.5]
	const val = k => ({toString() { say('toString'); return k}, valueOf() { say('valueOf'); return k }})
	const rhs = v => { say('rhs'); return v }
	const bases = [() => undefined, () => null, () => 5, () => 'abc', () => [1, 2, 3], () => [1, , 3], () => new Float64Array([1, 2, 3]),
		() => new BigInt64Array([1n, 2n]), () => ({a: 1, 1: 2, NaN: 3, '1.5': 4, null: 5, [sym]: 6}), () => Object.freeze([1, 2]),
		() => new Proxy({a: 1, 1: 2}, {get(t, k) { say('get ' + String(k)); return t[k] }, set(t, k, v) { say('set ' + String(k)); t[k] = v; return true }}),
		() => ({get a() { say('getter'); return 1 }, set a(v) { say('setter') }})]
	const keys = [() => 1, () => -0, () => NaN, () => 1.5, () => -1, () => 9, () => 1n, () => 'a', () => '1', () => sym, () => true, () => null,
		() => undefined, () => val('a'), () => val(1), () => ({[Symbol.toPrimitive](h) { say('prim ' + h); return sym }}),
		() => ({toString() { say('toString'); throw new Error('key') }}), () => 'length']
	const show = o => o === null || typeof o != 'object' ? String(o) : Reflect.ownKeys(o).map(k => String(k) + ':' + String(Object.getOwnPropertyDescriptor(o, k).value)).join()
	function once(f, b, k) {
		log = []
		const o = b()
		try { f(o, k(), y) } catch (e) { say(e.constructor.name) }
		return log.join(';') + '|' + show(o)
	}
	function run(fs) {
		const out = []
		for (let i = 0; i < keys.length; i++) {
			const g = fs[i % fs.length], k = keys[i]
			for (const b of bases) {
				const first = once(g, b, k)
				for (let i = 0; i < 20; i++) if (once(g, b, k) !== first) return 'changed: ' + first
				out.push(first)
			}
		}
		return out.join('\n')
	}
`

var keyOfBaseForms = []string{
	"(o, k) => { o[k] += rhs(2) }", "(o, k, y) => { o[k] += y[0] * rhs(2) }", "(o, k) => { say(String(o[k]++)) }", "(o, k) => { say(String(--o[k])) }",
	"(o, k) => { o[k] ||= rhs(2) }", "(o, k) => { o[k] &&= rhs(2) }", "(o, k) => { o[k] ??= rhs(2) }", "(o, k) => { o[k] += rhs('z') }",
	"function (o, k) { 'use strict'; o[k] -= rhs(2) }",
}

// What native code makes of a computed member read and then written is what
// the interpreter makes of it, effect for effect, for every kind of
// receiver and key, at a site that met one key and at one that met all.
// Node converts the key again at the write (V8's keyed store takes the key
// it was given), where the specification converts it once.
func TestJITKeyOfBaseEffects(t *testing.T) {
	t.Parallel()
	for i, form := range keyOfBaseForms {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			// A function for each of the 18 keys, then one for all of them.
			for _, own := range []int{18, 1} {
				src := keyOfBaseEffects + "run([" + strings.Repeat("("+form+"),", own) + "])"
				wantRt := newTestRuntime(t, Config{})
				want, err := wantRt.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				r := newTestRuntime(t, Config{JIT: true})
				got, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				g, w := strings.Split(r.strGo(got.String()), "\n"), strings.Split(wantRt.strGo(want.String()), "\n")
				if len(g) != len(w) || len(w) != 18*12 {
					t.Fatalf("%d lines, the interpreter %d: %s", len(g), len(w), g[0])
				}
				for j := range w {
					if g[j] != w[j] {
						t.Errorf("%d functions key %d of receiver %d: %s, the interpreter %s", own, j/12, j%12, g[j], w[j])
					}
				}
				if r.jit.topDeopts != 0 {
					t.Errorf("%d functions: %d deoptimizations past a site's bound", own, r.jit.topDeopts)
				}
			}
		})
	}
}

// A symbol's truth is true, told by its word: a test of one had deoptimized
// its code at each, however often it was compiled again -- Web Tooling's
// lebab 196 times past the bound at one if of values that may be symbols.
func TestJITSymbolTruth(t *testing.T) {
	// Serial: the collector is held.
	jitOSRAtCompileForTest(t)
	holdCollector(t)
	r := jitAgreesForTest(t, `
		const vs = [Symbol(), 1, '', Symbol.iterator, 0, null]
		function branch(v) { if (v) return 1; return 2 }
		function not(v) { return !v }
		function and(v) { return v && 3 }
		function turns(n) { let s = ''; for (let i = 0; i < n; i++) { const v = vs[i % 6]; s += branch(v) + String(not(v)) + (typeof and(v)) } return s }`,
		"turns(600)", "turns(600)", "turns(600)")
	if e := jitNativeForTest(t, r, "turns"); e.ssaStats.guards != 0 || r.jit.guards != 0 {
		t.Errorf("%d guard failures", r.jit.guards)
	}
}

// A read of a captured binding never initialized, its error caught each
// time, deoptimizes its code once: compiled again, the check leaves to Go,
// which throws. It had deoptimized at every read.
func TestJITDeadZoneReadLearns(t *testing.T) {
	// Serial: the collector is held.
	jitOSRAtCompileForTest(t)
	holdCollector(t)
	for _, src := range []string{
		`const gs = Array(2000).fill(good, 0, 1000).fill(bad, 1000); gs.map(g => { try { s += g() } catch (e) { s += e instanceof ReferenceError ? 1 : NaN } }); s`,
		`for (let i = 0; i < 2000; i++) { try { s += Reflect.apply(i < 1000 ? good : bad, null, []) } catch (e) { s += e instanceof ReferenceError ? 1 : NaN } } s`,
		`function f(i) { try { if (i & 1) y } catch (e) { return e instanceof ReferenceError ? 1 : NaN } let y = 3; return y } for (let i = 0; i < 2000; i++) s += f(i); s`,
	} {
		r := newTestRuntime(t, Config{JIT: true})
		jitDefaultsForTest(r)
		v, err := r.Run(compileForTest(t, `
			function mk(init) { const g = () => { let s = 0; for (let i = 0; i < 3; i++) s += x; return s }; if (!init) return g; let x = 1; return g }
			const good = mk(true), bad = mk(false); let s = 0;`+src))
		if err != nil {
			t.Fatal(err)
		}
		if v.Number() != 4000 || r.jit.guards > 1 || r.jit.topDeopts != 0 {
			t.Errorf("%s: %v, want 4000; %d guard failures, want at most 1", src, v.Number(), r.jit.guards)
		}
	}
}
