//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// A construction of a class whose parents end in a built-in makes no object
// ahead of its constructor (extendsNative, ssa.CallSite's Unmade): the
// built-in its super() comes to makes it. Which it is to be is told when
// the construction begins, and the parent read when super() runs, so that
// each form here changes a parent between the two, or between constructions.

// jitNativeParentForms is classes of built-ins, by one, two and three
// super()s, and a parent changed to a script's class and back.
const jitNativeParentForms = `
	const pn = x => { const p = Object.getPrototypeOf(x); return p === null ? 'null' : p.constructor.name }
	class M extends Map { constructor(k) { super(); this.a = k } }
	class M0 extends Map {}
	class M2 extends M { constructor(k) { super(k + 1); this.b = k } }
	class M3 extends M2 {}
	class M4 extends M3 { constructor(k) { super(k); this.c = super.size } }
	class E extends Error { constructor(k) { super('m' + k); this.a = k } }
	class E2 extends E { f = this.a; constructor(k) { super(k); this.name = new.target.name } }
	class A extends Array { constructor(k) { super(); this.push(k, k); this.a = k } }
	class A2 extends A { constructor(k) { super(k); this.length = 1 } }
	class A3 extends Array { constructor(...a) { super(...a) } }
	class O extends Object { constructor(k) { super(k); this.a = k } }
	class S extends String { constructor(k) { super('s' + k); this.a = k } }
	class Pr extends Promise { constructor(k) { super(() => {}); this.a = k } }
	class T8 extends Uint8Array { constructor(k) { super(2); this[0] = k; this.a = k } }
	class B { constructor(k) { this.a = k; this.n = new.target.name } }
	class B2 extends B { constructor(k) { super(k); this.b = 1 } }
	// W's parent is changed by the constructor, before its super().
	let next = Map
	class W extends Map { constructor(k) { Object.setPrototypeOf(W, next); super(k & 1 ? undefined : null); this.w = k } }
	class V extends B { constructor(k) { Object.setPrototypeOf(V, next); super(k & 1 ? undefined : null); this.w = k } }
	class V2 extends V { constructor(k) { super(k); this.v = pn(this) } }
	// Loops, throws and closures ahead of the super().
	class L extends Map { constructor(k) { let s = 0; for (let j = 0; j < 40; j++) s += j ^ k; super(); this.a = s } }
	class R extends Map { constructor(k) { try { super(k & 1 ? 5 : undefined); this.a = 1 } catch (e) { super(); this.a = e.name } } }
	class C extends Map { constructor(k) { const f = () => super(); if (k & 1) f(); else super(); this.a = (() => pn(this))() } }
	class N extends Map { constructor(k) { if (k % 5 === 0) return { a: 'own' }; if (k % 5 === 1) return; super() ; this.a = k } }
	class Z extends Map { constructor(k) { super(); try { super() } catch (e) { this.a = e.name } } }
	const X = new Proxy(Map, { construct(t, a, n) { return Reflect.construct(t, a, n) } })
	class PX extends X { constructor(k) { super(); this.a = pn(this) } }
	const Bound = (function (k) { this.q = k }).bind(null, 7); Bound.prototype = { constructor: Bound }
	class BD extends Bound { constructor(k) { super(k); this.a = this.q } }
	class Nl extends null { constructor(k) { super(); this.a = k } }
	const size = o => { try { return Reflect.get(Map.prototype, 'size', o) } catch (e) { return e.name } }
	const show = o => pn(o) + JSON.stringify(Object.entries(o)) + (o instanceof Array ? o.length : size(o))
	// Each from a site of its own, which native code constructs at; mk's spread is
	// Go's.
	const direct = {
		M(i) { try { return show(new M(i)) } catch (e) { return e.name } },
		M2(i) { try { return show(new M2(i)) } catch (e) { return e.name } },
		M3(i) { try { return show(new M3(i)) } catch (e) { return e.name } },
		B2(i) { try { return show(new B2(i)) } catch (e) { return e.name } },
		W(i) { try { return show(new W(i)) } catch (e) { return e.name } },
		V(i) { try { return show(new V(i)) } catch (e) { return e.name } },
		V2(i) { try { return show(new V2(i)) } catch (e) { return e.name } },
		R(i) { try { return show(new R(i)) } catch (e) { return e.name } },
		Z(i) { try { return show(new Z(i)) } catch (e) { return e.name } },
		C(i) { try { return show(new C(i)) } catch (e) { return e.name } },
		N(i) { try { return show(new N(i)) } catch (e) { return e.name } },
		PX(i) { try { return show(new PX(i)) } catch (e) { return e.name } },
		BD(i) { try { return show(new BD(i)) } catch (e) { return e.name } },
		Nl(i) { try { return show(new Nl(i)) } catch (e) { return e.name } },
	}
	const mk = (f, ...a) => { try { return show(new f(...a)) } catch (e) { return e.name } }
`

// TestJITNativeParent holds each form against the interpreter, under the
// stress settings, idle and marking.
func TestJITNativeParent(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, body := range map[string]string{
		"map":          `show(new M(i)) + show(new M0([[i, 1]]))`,
		"chain":        `show(new M2(i)) + show(new M3(i)) + show(new M4(i))`,
		"error":        `show(new E(i)) + show(new E2(i)) + new E2(i).message + new E(i)`,
		"array":        `show(new A(i)) + show(new A2(i)) + show(new A3(i % 5)) + show(new A3(i, 2))`,
		"others":       `show(new O(i)) + show(new S(i)) + show(new Pr(i)) + show(new T8(i))`,
		"reflect":      `show(Reflect.construct(M2, [i], B)) + show(Reflect.construct(M, [i], M2)) + show(Reflect.construct(B2, [i], M))`,
		"changed":      `(next = i % 3 ? Map : B2, direct.W(i)) + (next = i % 5 ? B2 : Set, direct.V(i)) + direct.V2(i)`,
		"to a base":    `(next = i % 3 ? Map : B, direct.W(i)) + (next = i % 4 ? B : Map, direct.V(i))`,
		"changed once": `(next = i < 100 ? Map : B2, direct.W(i)) + (next = i < 60 ? B : Map, direct.V(i)) + direct.V2(i)`,
		"between":      `(i === 70 && Object.setPrototypeOf(M, B), i === 200 && Object.setPrototypeOf(M, Map), direct.M2(i)) + direct.M3(i) + direct.M(i)`,
		"other way":    `(i === 70 && Object.setPrototypeOf(B2, M), i === 200 && Object.setPrototypeOf(B2, B), direct.B2(i))`,
		"loop":         `show(new L(i))`,
		"throws":       `direct.R(i) + direct.Z(i)`,
		"arrow":        `direct.C(i)`,
		"returns":      `direct.N(i)`,
		"proxy":        `direct.PX(i) + direct.BD(i) + direct.Nl(i)`,
		"generic":      `mk([M, B2, E, A, M3, O, V2, C][i % 8], i) + mk([M2, B][i & 1], i)`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			setup := jitNativeParentForms + `
				let at = 0
				function run(n) { let s = ''; for (let e = at + n; at < e; at++) { const i = at; s += ` + body + ` + ';' } let h = 0; for (let i = 0; i < s.length; i++) h = h * 31 + s.charCodeAt(i) | 0; return s.length + ':' + h + s.slice(-120) }`
			regBothMarkingParallel(t, func(t *testing.T) {
				for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
					jitAgreesForTestWith(t, c, setup, `run(40)`, `run(120)`, `run(160)`)
				}
			})
		})
	}
}

// TestJITNativeParentUnmade holds that native code makes nothing ahead of
// the constructor of a class of a built-in: its constructions' sites are
// marked so, and one of a script's class is not.
func TestJITNativeParentUnmade(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, want := range map[string]bool{"M": true, "M2": true, "E2": true, "A": true, "B2": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, jitNativeParentForms+`function run(n) { let s = 0; for (let i = 0; i < n; i++) s += new `+name+`(i).a; return s }`)); err != nil {
				t.Fatal(err)
			}
			for range 10 {
				if _, err := r.Run(compileForTest(t, `run(1000)`)); err != nil {
					t.Fatal(err)
				}
			}
			pools := 0
			for _, l := range r.jit.regLearned {
				for i := range l.nativeCalls {
					if x := &l.nativeCalls[i]; x.pool != nil && x.obj.obj != 0 && r.objFn(x.obj.obj).name.text() == name {
						pools++
						if got := jitPoolUnmade(x.pool); got != want {
							t.Errorf("the construction of %s makes no object ahead: %t, want %t", name, got, want)
						}
					}
				}
			}
			if pools == 0 {
				t.Errorf("no construction of %s from native code", name)
			}
		})
	}
}
