package vm

import "testing"

// TestConstructorPrototypeOrder has built-in constructors read
// new.target.prototype once, and where the specification does against what
// they read of their arguments: an error's, a RegExp's and an array's after
// nothing a script sees, a typed array's after a length and before a source;
// a proxy's never.
func TestConstructorPrototypeOrder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, new, want string }{
		{"Error", "Error, [m, opts]", "prototype,msg,cause,true"},
		{"RangeError", "RangeError, [m, opts]", "prototype,msg,cause,true"},
		{"AggregateError", "AggregateError, [[], m, opts]", "prototype,msg,cause,true"},
		{"SuppressedError", "SuppressedError, [1, 2, m]", "prototype,msg,true"},
		{"Array", "Array, [3]", "prototype,true"},
		{"Array, no length", "Array, [-1]", "prototype,RangeError"},
		{"RegExp", "RegExp, [m, { toString() { log.push('flags'); return 'g' } }]", "prototype,msg,flags,true"},
		{"RegExp, no pattern", "RegExp, [m, { toString() { log.push('flags'); return 'no' } }]", "prototype,msg,flags,SyntaxError"},
		{"RegExp, of one", "RegExp, [/a/g, m]", "prototype,msg,SyntaxError"},
		{"RegExp, of one like it", "RegExp, [{ [Symbol.match]: 1, get source() { log.push('source'); return m }, get flags() { log.push('flags') } }]", "source,flags,prototype,msg,true"},
		{"Uint8Array", "Uint8Array, [3]", "prototype,true"},
		{"Uint8Array, none", "Uint8Array, []", "prototype,true"},
		{"BigInt64Array, of a buffer", "BigInt64Array, [new ArrayBuffer(8), { valueOf() { log.push('offset'); return 0 } }]", "prototype,offset,true"},
		{"Int32Array, of its kind", "Int32Array, [new Int32Array(2)]", "prototype,true"},
		{"Proxy", "Proxy, [{}, {}]", "false"},
		// Where Node reads it in another place than the specification has,
		// which these hold to. TypedArray(...args) makes a first argument
		// that is no object an index (ToIndex) before AllocateTypedArray
		// reads the prototype; Node reads it first.
		{"Uint8Array, no length", "Uint8Array, [-1]", "RangeError"},
		// It allocates the view, reading the prototype, before it looks at
		// an object's iterator or length; Node reads it after the values of
		// an iterable, and between an array-like's length and its elements.
		{"Float64Array, of an iterable", "Float64Array, [{ get [Symbol.iterator]() { log.push('iterator'); return function* () { yield 1 } } }]", "prototype,iterator,true"},
		{"Float64Array, of an array-like", "Float64Array, [{ get length() { log.push('length'); return 1 }, get 0() { log.push('0'); return 1 } }]", "prototype,length,0,true"},
		// AllocateArrayBuffer refuses a length past maxByteLength before it
		// makes the buffer; Node reads the prototype first.
		{"ArrayBuffer, past its maximum", "ArrayBuffer, [16, { get maxByteLength() { log.push('max'); return 8 } }]", "max,RangeError"},
		// What a constructor runs may itself construct.
		{"String, of a Map's maker", "String, [{ toString() { new Map; new Uint8Array(1); Reflect.construct(RegExp, ['x'], Date); return 'x' } }]", "prototype,true"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			defer r.Close()
			v, err := r.Run(compileForTest(t, `
				const log = [], T = function () {}
				const nt = new Proxy(T, { get(t, k, r) { log.push(String(k)); return Reflect.get(t, k, r) } })
				const m = { toString() { log.push('msg'); return 'x' } }, opts = { get cause() { log.push('cause'); return 1 } }
				const make = (C, args) => { try { return Object.getPrototypeOf(Reflect.construct(C, args, nt)) === T.prototype } catch (e) { return e.name } }
				log.push(make(`+c.new+`))
				log.join()`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != c.want {
				t.Errorf("got %s, want %s", got, c.want)
			}
		})
	}
}

// TestConstructorPrototypeThrows has a prototype that cannot be read throw
// before a constructor does what it had done first, and a proxy made with no
// regard for it.
func TestConstructorPrototypeThrows(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const log = []
		const m = { toString() { log.push('msg'); return 'x' } }
		const bad = Object.defineProperty(function () {}.bind(), 'prototype', { get() { throw new TypeError('read') } })
		for (const [C, ...args] of [[Error, m], [RegExp, m], [Array, -1], [Uint8Array, 1], [Proxy, {}, {}]])
			try { Reflect.construct(C, args, bad); log.push('made') } catch (e) { log.push(e.message) }
		// A subclass's, and the source a RegExp's stand-in has none of.
		class R extends RegExp {}
		log.push(new R('a', 'g') instanceof R, new RegExp({ [Symbol.match]: 1 }).source)
		log.join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "read,read,read,read,made,true,(?:)"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
