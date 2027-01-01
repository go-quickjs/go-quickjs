package vm

import (
	"strings"
	"testing"
	"unsafe"
)

// A delete of a primitive's property deletes from its wrapper, as ToObject
// makes it: a string's length and its indices are the String object's own,
// non-configurable -- false in sloppy code, a TypeError in strict code --
// and anything else is absent from the wrapper -- true -- as Node answers.
// Every property of a primitive had been deleted, true. Each in a loop.
func TestDeletePrimitiveProperty(t *testing.T) {
	t.Parallel()
	const src = `
		var r = []
		r.push(delete 'ab'.length, delete 'ab'[0], delete 'ab'[1], delete 'ab'[5], delete 'ab'.x,
			delete (5).x, delete true.toString, delete Symbol().description, delete 10n.x)
		var k = 'length'
		r.push(delete 'xyz'[k])
		function strict(f) { try { return f() } catch (e) { return e.name } }
		r.push(strict(function () { 'use strict'; return delete 'ab'.length }),
			strict(function () { 'use strict'; return delete 'ab'[0] }),
			strict(function () { 'use strict'; return delete 'ab'[7] }),
			strict(function () { 'use strict'; return delete (1).x }))
		function loop(s) { var out = ''; for (var i = 0; i < 50; i++) out = String(delete s.length) + String(delete s[i & 3]); return out }
		function loopStrict(s) { 'use strict'; try { for (var i = 0; i < 50; i++) delete s[i & 3 | 8]; delete s[1] } catch (e) { return e.name } }
		for (var j = 0; j < 30; j++) { loop('ab'); loopStrict('ab') }
		r.push(loop('ab'), loopStrict('ab'))
		r.join()`
	const want = "false,false,false,true,true,true,true,true,true,false,TypeError,TypeError,true,true,falsefalse,TypeError"
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, src))
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// Deleting the key last added to an ordinary object's layout is done at
// once by native code's call of Go (jitDelete's dropLast), and the long way
// by the interpreter. What must not take the short way, or must tell those
// who read through the object, answers alike in every mode: a prototype's
// key, which readers' code and caches find through it; the key of an object
// with a layout of its own; the global object's; a key that cannot be
// deleted; an accessor's; and the place of a deleted value, which the key
// added next takes and which holds nothing until then.
func TestDeleteLastKey(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, src, want string }{
		{"a prototype's", `
			function P() { this.own = 1 } P.prototype.k = 1
			const child = new P, plain = { __proto__: { k: 1 } }, bare = {}
			function read(o) { return o.last }
			function f(o, p, i) { p.last = i; const a = read(o); const d = delete p.last; return a + "," + d + "," + read(o) + "," + ("last" in o) + "," + read(bare) }
			let out
			for (let i = 0; i < 300; i++) out = f(child, P.prototype, i) + ";" + f(plain, Object.getPrototypeOf(plain), i)
			out`, "299,true,undefined,false,undefined;299,true,undefined,false,undefined"},
		{"of an object that becomes a prototype", `
			function read(o) { return o.last }
			function f(i) { const p = { a: 1 }; p.last = i; const o = Object.create(p); const a = read(o); const d = delete p.last; return a + "," + d + "," + read(o) + "," + o.a }
			let out
			for (let i = 0; i < 300; i++) out = f(i)
			out`, "299,true,undefined,1"},
		{"shadowing a prototype's", `
			const p = { last: "p" }, o = { __proto__: p, a: 1 }
			function f(i) { o.last = i; const a = o.last; const d = delete o.last; return a + "," + d + "," + o.last + "," + delete o.last + "," + p.last }
			let out
			for (let i = 0; i < 300; i++) out = f(i)
			out`, "299,true,p,true,p"},
		{"of a dictionary", `
			function f(o, i) { o.last = i; const d = delete o.last; return d + "," + o.last + "," + Object.keys(o).join("") }
			const holed = { a: 1, b: 2, c: 3 }; delete holed.b
			const named = {}; for (let i = 0; i < 40; i++) named["k" + i] = i
			for (let i = 0; i < 40; i++) if (i != 7) delete named["k" + i]
			let out
			for (let i = 0; i < 300; i++) out = f(holed, i) + ";" + f(named, i)
			out`, "true,undefined,ac;true,undefined,k7"},
		{"of the global object", `
			const g = globalThis
			function read() { try { return last } catch (e) { return e.name } }
			function f(i) { g.last = i; const a = read(); const d = delete g.last; return a + "," + d + "," + read() + "," + typeof last }
			let out
			for (let i = 0; i < 300; i++) out = f(i)
			out`, "299,true,ReferenceError,undefined"},
		{"that cannot be deleted", `
			function make() { const o = { a: 1 }; Object.defineProperty(o, "last", { value: 2, configurable: false, writable: true, enumerable: true }); return o }
			function sloppy(o) { return delete o.last }
			function strict(o) { "use strict"; try { return delete o.last } catch (e) { return e.name } }
			let out
			for (let i = 0; i < 300; i++) { const o = make(); out = sloppy(o) + "," + strict(o) + "," + o.last + "," + strict(Object.freeze({ last: 3 })) }
			out`, "false,TypeError,2,TypeError"},
		{"an accessor", `
			let calls = 0
			function f(i) {
				const o = { a: i, get last() { calls++; return i } }
				const q = { a: i }; Object.defineProperty(q, "last", { set(v) { calls++ }, configurable: true })
				const d = delete o.last, e = delete q.last
				q.last = 5
				return d + "," + e + "," + o.last + "," + q.last + "," + Object.keys(q).join("")
			}
			let out
			for (let i = 0; i < 300; i++) out = f(i)
			out + "," + calls`, "true,true,undefined,5,alast,0"},
		{"then added again", `
			function same(o, i) { delete o.last; const u = o.last; o.last = i; return u + "," + o.last + "," + Object.keys(o).join("") }
			function other(o, i) { delete o.last; o.next = i; const s = o.last + "," + o.next + "," + Object.keys(o).join(""); delete o.next; o.last = 0; return s }
			const near = { a: 1, last: 0 }, far = { a: 1 }
			for (let i = 0; i < 12; i++) far["k" + i] = i
			for (let i = 11; i >= 0; i--) delete far["k" + i]
			far.last = 0
			let out
			for (let i = 0; i < 300; i++) out = same(near, i) + ";" + other(near, i) + ";" + same(far, i) + ";" + other(far, i)
			out`, strings.TrimSuffix(strings.Repeat("undefined,299,alast;undefined,299,anext;", 2), ";")},
		{"an index and a symbol", `
			const k = Symbol("k")
			function f(i) { const o = { a: 1 }; o[k] = i; o[7] = i; const d = delete o[7], e = delete o[k]; return d + "," + e + "," + o[7] + "," + o[k] + "," + Reflect.ownKeys(o).join() }
			let out
			for (let i = 0; i < 300; i++) out = f(i)
			out`, "true,true,undefined,undefined,a"},
	}
	modes := []struct {
		name string
		cfg  Config
	}{
		{"native", Config{}.withNative(true)},
		{"go", Config{}.withNative(false)},
	}
	if jitBuilt {
		modes = append(modes, struct {
			name string
			cfg  Config
		}{"jit", Config{JIT: true}.withNative(true)})
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			made := func(t *testing.T) *Runtime {
				r := newTestRuntime(t, m.cfg)
				if m.cfg.JIT {
					r.SetJITWarmUp(8, 8)
					r.SetJITBackground(false)
				}
				return r
			}
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()
					r := made(t)
					v, err := r.Run(compileForTest(t, c.src))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != c.want {
						t.Errorf("got %s, want %s", got, c.want)
					}
				})
			}
			// The place a deleted value had holds nothing: neither the
			// value nor what it held is kept alive by it, whether the
			// object's values are in its allocation or in a table.
			t.Run("its value let go", func(t *testing.T) {
				t.Parallel()
				r := made(t)
				if _, err := r.Run(compileForTest(t, `
					function drop(o, v) { o.last = v; return delete o.last }
					var near = { a: 1, last: 0 }, far = { a: 1 }
					for (let i = 0; i < 12; i++) far["k" + i] = i
					for (let i = 11; i >= 0; i--) delete far["k" + i]
					for (let i = 0; i < 300; i++) { drop(near, { i }); drop(far, { i }) }`)); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"near", "far"} {
					o := globalObject(r, name)
					if r.objValn(o) != 1 || r.objValc(o) < 2 || r.objShape(o).unique {
						t.Fatalf("%s: %d values of room %d, its own layout %v; want 1 of a shared one, and room", name, r.objValn(o), r.objValc(o), r.objShape(o).unique)
					}
					for i, v := range unsafe.Slice(unsafe.SliceData(r.objVals(o)), r.objValc(o))[1:] {
						if v != Undefined && v != 0 {
							t.Errorf("%s: %v left in place %d", name, v, i+1)
						}
					}
				}
			})
		})
	}
}
