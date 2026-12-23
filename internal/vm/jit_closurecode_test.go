//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITClosuresOfOneCode has calls, tail calls and built-ins' loops that
// check their function by its code (ssa.CallSite's ByCode), and inline it
// so, meet closures of one code that differ in what a closure carries
// beside its code, its environment and its captured bindings: the this an
// arrow captured, or the derived constructor's binding of it, bound or
// not; the new.target it captured; the home object super reads through;
// its maker's arguments; a function's own name and arguments.callee; a
// class's private names; a constructor's prototype and parent; a
// generator's prototype. Each case is run in runtimes of its own, so that
// its calls learn its code alone, on closures of its first kind and then
// of the others, in turn, against the interpreter.
func TestJITClosuresOfOneCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const users = `
		const users = {
			call(g, a) { return g(a) },
			tail(g, a) { 'use strict'; return g(a) },
			map(g, a) { return [a].map(g)[0] },
			own(g, a) { let s = ''; for (let i = 0; i < 3; i++) s += g(a); return s },
			method(o, a) { return o.m(a) },
			get(o) { return o.p },
			set(o, v) { o.p = v; return o.q },
			construct(C, a) { const o = new C(a); return o.v() + o.a + (o instanceof C) },
			gen(g, a) { const it = g(a); let s = it.tag; for (const v of it) s += v; return s },
		}
		function run(user, k, n) {
			const use = users[user]
			let c = {}, s = ''
			for (let i = 0; i < n; i++) {
				let v
				try { v = '' + use(make(k), i & 1) } catch (e) { v = e.name }
				if (c[v] === undefined) { c[v] = 0; s += v + ' ' }
				c[v]++
			}
			for (const v in c) s += c[v] + ' '
			return s
		}
		`
	const home = `
		const bases = [0, 1, 2].map(i => ({ m(a) { return 'b' + i + this.id + a }, get p() { return 'g' + i + this.id }, w: 'w' + i }))
		const made = k => ({ __proto__: bases[k], id: 'i' + k, m(a) { return super.m(a) + super.w }, get p() { return super.p + super.w },
			set p(v) { this.q = super.w + v }, arrow() { return a => super.m(a) + super.w } })
		`
	const private = `
		const made = k => class P { #x = 'p' + k; m(a) { return this.#x + (#x in this) + a } get p() { return this.#x } static of(o) { return a => o.#x + a } }
		const other = new (made(0))
		`
	calls := []string{"call", "tail", "map", "own"}
	for _, tc := range []struct {
		name, src string
		users     []string
	}{
		{"this", `function T(k) { this.k = 'xyz'[k]; this.f = a => this.k + a }
			const make = k => new T(k).f`, calls},
		{"primitive this", `const make = k => (function () { 'use strict'; return a => typeof this + a }).call([1, 's', undefined][k])`, calls},
		{"new.target", `function F(k) { const f = a => (new.target === undefined ? 'u' : new.target.name) + a; if (k === 0) return f; this.f = f }
			function NT() {}
			const make = k => k === 0 ? F(0) : k === 1 ? new F(1).f : Reflect.construct(F, [2], NT).f`, calls},
		{"home object of methods", home + `const make = made`, []string{"method", "get", "set"}},
		{"home object of arrows", home + `const make = k => made(k).arrow()`, calls},
		{"arguments", `function A() { return a => arguments.length + ':' + arguments[0] + a }
			const make = k => A.apply(null, [['p', 'q'], ['s'], []][k])`, calls},
		{"mapped arguments", `function A(x) { const f = a => arguments[0] + a; x = 'n' + x; return f }
			const make = k => A(k)`, calls},
		{"derived this", `class B { constructor(k) { this.k = k } }
			class D extends B { constructor(k) { const f = a => this.k + a; if (k === 1) { let s; try { s = f(0) } catch (e) { s = e.name } super(s) } else super(k); this.f = f } }
			const make = k => new D(k).f`, calls},
		{"derived new.target", `class B { constructor(k) { this.k = k } }
			class D extends B { constructor(k) { const s = () => super(k); if (k < 2) s(); else super(k + 'r'); this.f = a => this.k + a + new.target.name } }
			class E extends D {}
			const make = k => k === 1 ? new E(k).f : new D(k).f`, calls},
		{"unbound this", `let leak
			class B { constructor(k) { this.k = k } }
			class D extends B { constructor(k) { leak = a => this.k + a; if (k !== 1) super(k); return {} } }
			const make = k => { new D(k); return leak }`, calls},
		{"own name", `const make = k => { const f = function me(a) { return me.tag + a }; f.tag = 't' + k; return f }`, calls},
		{"callee", `const make = k => { const f = function (a) { return arguments.callee.tag + a }; f.tag = 't' + k; return f }`, calls},
		{"private names of methods", private + `const make = k => new (made(k))`, []string{"method", "get"}},
		{"private names of arrows", private + `const make = k => { const P = made(k); return P.of(k === 2 ? other : new P) }`, calls},
		{"parents", `const make = k => {
				const B = [class { v() { return 'A' } }, class { constructor() { this.t = new.target.tag } v() { return 'B' + this.t } }, function () { return { v() { return 'R' } } }][k]
				class C extends B { constructor(a) { super(a); this.a = a } }
				C.tag = 'g' + k
				return C
			}`, []string{"construct"}},
		{"prototypes", `const make = k => { function F(a) { this.a = a + (new.target === F ? 'y' : 'n') } F.prototype.v = () => 'k' + k; return F }`, []string{"construct"}},
		{"generators", `const make = k => { function* g(a) { yield k + a } g.prototype.tag = 'G' + k; return g }`, []string{"gen"}},
	} {
		for _, user := range tc.users {
			t.Run(tc.name+"/"+user, func(t *testing.T) {
				t.Parallel()
				var rounds []string
				for _, k := range []string{"0", "1", "0", "2", "1"} {
					rounds = append(rounds, `run('`+user+`', `+k+`, 400)`)
				}
				for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
					jitAgreesForTestIn(t, Config{StackSize: collectingStack}, c, users+tc.src, rounds...)
				}
			})
		}
	}
}
