package vm

import "testing"

// A write to a property of a primitive goes where the chain its wrapper
// would have says, and nowhere else: a setter runs with the primitive as
// its this (its wrapper in a sloppy function), a proxy's set trap is given
// the primitive as the receiver, a string's length and characters and a
// property that is read-only or has only a getter refuse, and a name nobody
// has is dropped, or a TypeError in strict code. Each write is made often
// enough to be compiled, first while the name is found nowhere, which the
// runtime remembers, and then once the chain has it.
func TestPrimitivePropertyWrites(t *testing.T) {
	t.Parallel()
	const prelude = `
		const log = []
		const prims = { number: 1, string: 'abc', boolean: true, symbol: Symbol('s'), bigint: 5n }
		function sloppy(p, v) { p.zz = v }
		function strict(p, v) { 'use strict'; p.zz = v }
		function keyed(p, k, v) { p[k] = v }
		function keyedStrict(p, k, v) { 'use strict'; p[k] = v }
		function attempt(f, ...args) {
			let last
			for (let i = 0; i < 300; i++) {
				try { f(...args); last = 'ok' } catch (e) { last = e.name + ': ' + e.message }
			}
			return last
		}
		function all(f, ...args) {
			const r = new Set()
			for (const k in prims) r.add(attempt(f, prims[k], ...args))
			return [...r].join('|')
		}
	`
	cases := []struct{ name, src, want string }{
		{"absent", `all(sloppy, 1) + ' ' + all(strict, 1)`,
			`ok TypeError: cannot create property "zz" on a primitive`},
		{"absent then set by a setter", `
			all(sloppy, 1); all(strict, 1)
			let n = 0
			Object.defineProperty(Object.prototype, 'zz', { configurable: true, set(v) {
				'use strict'; n++; log[0] = typeof this } })
			const seen = []
			for (const k in prims) { attempt(strict, prims[k], 1); seen.push(log[0]) }
			delete Object.prototype.zz
			const a = seen.join() + ' ' + n + ' ' + all(strict, 1)
			a`,
			`number,string,boolean,symbol,bigint 1500 TypeError: cannot create property "zz" on a primitive`},
		{"a sloppy setter's this", `
			Object.defineProperty(Number.prototype, 'zz', { set(v) {
				log[0] = typeof this + ' ' + (this instanceof Number) + ' ' + (this + v) } })
			attempt(strict, 41, 1); log[0]`,
			`object true 42`},
		{"a setter's value and error", `
			Object.defineProperty(String.prototype, 'zz', { set(v) { throw new RangeError(v) } })
			attempt(sloppy, 'q', 'no')`,
			`RangeError: no`},
		{"only a getter", `
			Object.defineProperty(Object.prototype, 'zz', { get() { return 1 } })
			all(sloppy, 1) + ' ' + all(strict, 1)`,
			`ok TypeError: cannot assign to "zz", which has only a getter`},
		{"read-only", `
			Object.defineProperty(Object.prototype, 'zz', { value: 1 })
			all(sloppy, 1) + ' ' + all(strict, 1)`,
			`ok TypeError: cannot assign to read-only property "zz"`},
		{"writable above", `
			Object.prototype.zz = 7
			all(sloppy, 1) + ' ' + all(strict, 1) + ' ' + Object.prototype.zz`,
			`ok TypeError: cannot create property "zz" on a primitive 7`},
		{"a proxy above", `
			let takes = true
			Object.setPrototypeOf(Number.prototype, new Proxy({}, { set(t, k, v, r) {
				log[0] = typeof r + ' ' + String(k) + ' ' + v; return takes } }))
			const a = attempt(strict, 3, 9) + ' ' + log[0]
			takes = false
			a + ' ' + attempt(sloppy, 3, 9) + ' ' + attempt(strict, 3, 9).split(':')[0]`,
			`ok number zz 9 ok TypeError`},
		{"a proxy above without a trap", `
			Object.setPrototypeOf(Number.prototype, new Proxy({}, {}))
			attempt(sloppy, 3, 9) + ' ' + attempt(strict, 3, 9).split(':')[0]`,
			`ok TypeError`},
		{"a string's own", `
			Object.defineProperty(Object.prototype, 1, { set(v) { log.push(v) } })
			Object.defineProperty(Object.prototype, 3, { set(v) { log[0] = 'set ' + typeof this } })
			const r = [attempt(keyed, 'abc', 1, 'x'), log.length, attempt(keyedStrict, 'abc', 1, 'x'),
				attempt(keyedStrict, 'abc', 'length', 1), attempt(keyedStrict, 'abc', 3, 'x'), log[0],
				attempt(keyedStrict, 'abc', 4, 'x')]
			r.join('; ')`,
			`ok; 0; TypeError: cannot assign to read-only property "1"; ` +
				`TypeError: cannot assign to read-only property "length"; ok; set object; ` +
				`TypeError: cannot create property "4" on a primitive`},
		{"nullish", `attempt(sloppy, null, 1) + '; ' + attempt(sloppy, undefined, 1)`,
			`TypeError: cannot set property "zz" of null; TypeError: cannot set property "zz" of undefined`},
	}
	for _, mode := range []struct {
		name string
		cfg  Config
	}{{"interpreter", Config{}}, {"jit", Config{JIT: true}}} {
		for _, c := range cases {
			t.Run(mode.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, mode.cfg)
				if _, err := r.Run(compileForTest(t, prelude)); err != nil {
					t.Fatal(err)
				}
				v, err := r.Run(compileForTest(t, c.src))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.toGoString(t, v); got != c.want {
					t.Errorf("got  %s\nwant %s", got, c.want)
				}
			})
		}
	}
}

// Such a write makes nothing: no wrapper, whose record outside the heap
// (its boxed value) every loop writing one made and dropped again.
func TestPrimitivePropertyWritesMakeNoWrapper(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`var prims = [1, 'abc', true, Symbol('s'), 5n]
		function write(n) { for (let i = 0; i < n; i++) for (let j = 0; j < 5; j++) prims[j].zz = i }
		write(1)`)
	before := r.heap.ExternCount()
	run(`write(100)`)
	if n := r.heap.ExternCount() - before; n > 8 {
		t.Errorf("500 writes to primitives made %d records outside the heap", n)
	}
}
