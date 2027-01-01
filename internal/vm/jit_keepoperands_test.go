//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// What native code hands a call as bare words -- a call's operands, its
// receiver, a store's value, a built-in's arguments -- the collector does
// not scan. Each shape's body has the call run a script (drop) that drops
// the one property the operand was read from and forces a collection,
// before what the call still reads of it: the object must be alive there,
// by the frame, a cell of it, or a Go value (ssa's operandUse). Whether it
// is, a weak pointer tells, in the interpreter and in each tier, the
// callees inlined and not; what the body answers, the interpreter's answer.
func TestJITCallsKeepOperands(t *testing.T) {
	// Serial: it forces collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
var on = false, box = {}, st = { n: 0 };
function V(v) { this.v = v; }
function drop() { box.x = null; box.y = null; if (on) collect(); }
function val(o) { return o.v; }
`
	shapes := []struct{ name, setup, put, body string }{
		{"param", `function f(a) { drop(); return a.v }`, `box.x = new V(i)`, `f(box.x)`},
		{"extra", `function f(a) { drop(); return arguments[1].v }`, `box.x = new V(i)`, `f(1, box.x)`},
		{"extra2", `function f() { drop(); return arguments[2].v + arguments.length }`, `box.x = new V(i)`, `f(1, 2, box.x)`},
		{"rest", `function f(a, ...r) { drop(); return r[0].v }`, `box.x = new V(i)`, `f(1, box.x)`},
		{"restlate", `function f(a, b = drop(), ...r) { return r[0].v }`, `box.x = new V(i)`, `f(1, undefined, box.x)`},
		{"defaults", `function f(a = drop(), b = 1) { return b.v }`, `box.x = new V(i)`, `f(undefined, box.x)`},
		{"strictargs", `function f(a = drop()) { "" ; return arguments[1].v }`, `box.x = new V(i)`, `f(undefined, box.x)`},
		{"fwd", `function g(a, b) { drop(); return b.v } function f() { return g.apply(this, arguments) }`, `box.x = new V(i)`, `f(1, box.x)`},
		{"fwd3", `function g() { drop(); return arguments[3].v } function f() { return g.apply(this, arguments) }`, `box.x = new V(i)`, `f(1, 2, 3, box.x)`},
		{"fwdlate", `function g(a, b) { return b.v } function f(a = drop()) { return g.apply(this, arguments) }`, `box.x = new V(i)`, `f(undefined, box.x)`},
		{"spreadlate", `function g(a, b) { return b.v } function f(a, ...r) { drop(); return g(a, ...r) }`, `box.x = new V(i)`, `f(1, box.x)`},
		{"call", `function f(a) { drop(); return a.v + this.w }`, `box.x = new V(i)`, `f.call({w: 1}, box.x)`},
		{"callthis", `function f(a) { drop(); return this.v }`, `box.x = new V(i)`, `f.call(box.x, 1)`},
		{"applythis", `function f(a) { drop(); return this.v }`, `box.x = new V(i)`, `f.apply(box.x, [1])`},
		{"applyarr", `function f(a) { drop(); return a.v }`, `box.x = [new V(i)]; return box.x[0]`, `f.apply(null, box.x)`},
		{"bind", `function f(a) { drop(); return a.v } const bf = f.bind(null)`, `box.x = new V(i)`, `bf(box.x)`},
		{"method", `V.prototype.m = function () { drop(); return this.v }`, `box.x = new V(i)`, `box.x.m()`},
		{"methodarg", `const o = { m(a) { drop(); return a.v } }`, `box.x = new V(i)`, `o.m(box.x)`},
		{"methodfn", `V.prototype.m = 1`, `const x = new V(i); x.q = function () { drop(); return x2 }; const x2 = i; box.x = x; return x.q`, `box.x.q()`},
		{"ctor", `class K { constructor(a) { drop(); this.a = a.v } }`, `box.x = new V(i)`, `new K(box.x).a`},
		{"ctorfield", `class K { z = drop(); constructor(a) { this.a = a.v } }`, `box.x = new V(i)`, `new K(box.x).a`},
		{"derived", `class B { constructor(b) { drop(); this.b = b.v } } class K extends B { constructor(a) { super(a); this.a = a.v } }`, `box.x = new V(i)`, `new K(box.x).a`},
		{"derivedarg2", `class B { constructor(b) { drop(); this.b = 1 } } class K extends B { constructor(a, c) { super(a); this.a = c.v } }`, `box.x = new V(i)`, `new K(1, box.x).a`},
		{"implicit", `class B { constructor(b) { drop(); this.b = b.v } } class K extends B {}`, `box.x = new V(i)`, `new K(box.x).b`},
		{"implicit2", `class B { constructor(b) { drop(); this.b = arguments[1].v } } class K extends B { q = 1 }`, `box.x = new V(i)`, `new K(1, box.x).b`},
		{"implicitfield", `class B { constructor(b) { this.b = b.v } } class K extends B { z = drop() }`, `box.x = new V(i)`, `new K(box.x).b`},
		{"ctorfn", `function K(a) { drop(); this.a = a.v }`, `box.x = new V(i)`, `new K(box.x).a`},
		{"callee", ``, `const n = i; box.x = function () { drop(); return n }; return box.x`, `box.x()`},
		{"newcallee", ``, `const n = i; box.x = function () { drop(); this.n = n }; return box.x`, `new box.x().n`},
		{"newtarget", ``, `const n = i; box.x = function () { drop(); this.n = new.target === undefined ? 0 : n }; return box.x`, `new box.x().n`},
		{"setter", `const o = { set p(v) { drop(); st.n = v.v } }`, `box.x = new V(i)`, `(o.p = box.x, st.n)`},
		{"setterval", `const o = { set p(v) { drop() } }`, `box.x = new V(i)`, `(o.p = box.x).v`},
		{"setterthis", `Object.defineProperty(V.prototype, "sp", { set(v) { drop(); st.n = this.v } })`, `box.x = new V(i)`, `(box.x.sp = 1, st.n)`},
		{"getter", `Object.defineProperty(V.prototype, "gp", { get() { drop(); return this.v } })`, `box.x = new V(i)`, `box.x.gp`},
		{"getteradd", `const o = { get p() { drop(); return 1 } }`, `box.x = "abcdefghijklmnop" + i + "q"`, `box.x + o.p`},
		{"tmpl", `const o = { toString() { drop(); return "t" } }`, `box.x = "abcdefghijklmnop" + i + "q"`, "`${o}${box.y}`"},
		{"tmpl2", `const o = { toString() { drop(); return "t" } }`, `box.x = "abcdefghijklmnop" + i + "q"`, "`${box.x}${o}`"},
		{"tmpl3", `const o = { toString() { drop(); return "t" } }; V.prototype.toString = function () { return "v" + this.v }`, `box.x = new V(i)`, "((a, b) => `${a}-${b}`)(o, box.x)"},
		{"concat3", `const o = { toString() { drop(); return "t" } }`, `box.x = "abcdefghijklmnop" + i + "q"`, `"a" + box.x + o`},
		{"key", `const k = { toString() { drop(); return "v" } }`, `box.x = new V(i)`, `box.x[k]`},
		{"keyobj", `const o = { ab: 1 }; V.prototype.toString = function () { drop(); return this.v < 0 ? "x" : "ab" }`, `box.x = new V(i)`, `o[box.x]`},
		{"keyw", `const k = { toString() { drop(); return "q" } }`, `box.x = new V(i)`, `(box.x[k] = 5)`},
		{"keywval", `const k = { toString() { drop(); return "q" } }, o = {}`, `box.x = new V(i)`, `(o[k] = box.x, o.q.v)`},
		{"keywval2", `const k = { toString() { drop(); return "q" } }, o = {}`, `box.x = new V(i)`, `(o[k] = box.x).v`},
		{"in", `const k = { toString() { drop(); return "v" } }`, `box.x = new V(i)`, `(k in box.x)`},
		{"delete", `const k = { toString() { drop(); return "v" } }`, `box.x = new V(i)`, `(delete box.x[k])`},
		{"compound", `const o = { p: { valueOf() { drop(); return 1 } } }; V.prototype.valueOf = function () { return this.v }`, `box.x = new V(i)`, `((a) => { let q = o.p; q += a; return q })(box.x)`},
		{"proppl", `V.prototype.valueOf = function () { drop(); return this.v }; `, `box.x = new V(i); box.x.t = box.x`, `(box.x.t += 1)`},
		{"proppl2", `const o = { valueOf() { drop(); return 1 } }`, `box.x = new V(i)`, `(box.x.v += o)`},
		{"elempl2", `const o = { valueOf() { drop(); return 1 } }`, `box.x = [i, i]`, `(box.x[1] += o)`},
		{"propinc", `const o = { valueOf() { drop(); return 1 } }`, `box.x = new V(o)`, `(box.x.v++)`},
		{"eqobj", `V.prototype.valueOf = function () { drop(); return this.v }`, `box.x = new V(i)`, `(box.x == 5)`},
		{"eqstr", `const o = { valueOf() { drop(); return "abcdefghijklmnop" } }`, `box.x = "abcdefghijklmnop" + i + "q"`, `(o == box.x)`},
		{"instanceof", `const C = { [Symbol.hasInstance](a) { drop(); return a.v >= 0 } }`, `box.x = new V(i)`, `(box.x instanceof C)`},
		{"instanceof2", ``, `box.x = { w: i, [Symbol.hasInstance](a) { drop(); return this.w >= 0 } }`, `(5 instanceof box.x)`},
		{"map", ``, `box.x = [i, i + 1, i + 2]`, `box.x.map(e => { drop(); return e }).length`},
		{"foreach", ``, `box.x = [i, i + 1, i + 2]`, `((s) => { box.x.forEach(e => { drop(); s += e }); return s })(0)`},
		{"foreachthis", ``, `box.x = new V(i)`, `((s) => { [1, 2].forEach(function (e) { drop(); s += this.v }, box.x); return s })(0)`},
		{"foreacharr", ``, `box.x = [i, i + 1, i + 2]`, `((s) => { box.x.forEach((e, k, a) => { drop(); s += a.length }); return s })(0)`},
		{"foreachcb", ``, `const n = i; box.x = function (e) { drop(); st.n += n }; return box.x`, `(st.n = 0, [1, 2, 3].forEach(box.x), st.n)`},
		{"mapcb", ``, `const n = i; box.x = function (e) { drop(); return n }; return box.x`, `[1, 2, 3].map(box.x)[2]`},
		{"sortcb", ``, `const n = i; box.x = function (a, b) { drop(); return a - b + 0 * n }; return box.x`, `[3, 1, 2].sort(box.x)[2]`},
		{"sort", ``, `box.x = [3, 2, i, 1, 4, 5]`, `box.x.sort((a, b) => { drop(); return a - b })[0]`},
		{"sorted", ``, `box.x = [3, 2, i, 1, 4, 5]`, `box.x.toSorted((a, b) => { drop(); return a - b })[0]`},
		{"sortelem", `const cmp = (a, b) => { drop(); return a.v - b.v }`, `const v = new V(i); box.x = [new V(3), v, new V(1)]; return v`, `box.x.sort(cmp)[0].v`},
		{"reduce", ``, `box.x = [i, i + 1, i + 2]`, `box.x.reduce((s, e) => { drop(); return s + e }, 0)`},
		{"reduceinit", ``, `box.x = new V(i)`, `[1].reduce((s, e) => { drop(); return s.v }, box.x)`},
		{"filter", ``, `box.x = [i, i + 1, i + 2]`, `box.x.filter(e => { drop(); return true }).length`},
		{"some", ``, `box.x = [i, i + 1, i + 2]`, `box.x.some(e => { drop(); return false })`},
		{"find", ``, `box.x = [i, i + 1, i + 2]`, `box.x.find(e => { drop(); return false })`},
		{"flatmap", ``, `box.x = [i, i + 1, i + 2]`, `box.x.flatMap(e => { drop(); return [e] }).length`},
		{"typedeach", ``, `box.x = new Int32Array(9); box.x[0] = i`, `((s) => { box.x.forEach(e => { drop(); s += e }); return s })(0)`},
		{"mapeach", ``, `box.x = new Map([[1, i], [2, i]])`, `((s) => { box.x.forEach(e => { drop(); s += e }); return s })(0)`},
		{"forof", ``, `box.x = [i, i + 1, i + 2]`, `((s) => { for (const e of box.x) { drop(); s += e } return s })(0)`},
		{"formap", ``, `box.x = new Map([[1, i], [2, i]])`, `((s) => { for (const [k, e] of box.x) { drop(); s += e } return s })(0)`},
		{"forgen", `function* g(o) { yield 1; drop(); yield o.v }`, `box.x = new V(i)`, `((s) => { for (const e of g(box.x)) { s += e } return s })(0)`},
		{"forin", ``, `box.x = { a: i, b: 2 }`, `((s) => { for (const e in box.x) { drop(); s += e } return s })("")`},
		{"foriter", ``, `box.x = { [Symbol.iterator]() { return this }, n: 0, k: i, next() { drop(); return { done: this.n++ > 2, value: this.k } } }`, `((s) => { for (const e of box.x) { s += e } return s })(0)`},
		{"gennext", `function* g() { const a = yield 1; drop(); return a.v }`, `box.x = new V(i)`, `(() => { const it = g(); it.next(); return it.next(box.x).value })()`},
		{"genthis", `function* g() { const a = yield 1; drop(); yield 2; return 3 }`, `box.x = g()`, `(box.x.next(), box.x.next().value)`},
		{"genargs", `function* g(a, b) { drop(); yield b.v }`, `box.x = new V(i)`, `g(1, box.x).next().value`},
		{"genargs2", `function* g(a) { drop(); yield arguments[1].v }`, `box.x = new V(i)`, `g(1, box.x).next().value`},
		{"destruct", ``, `box.x = { get p() { drop(); return 1 }, q: i }`, `(({ p, q }) => p + q)(box.x)`},
		{"destruct2", ``, `box.x = { get p() { drop(); return 1 }, q: i }`, `(() => { const { p, q } = box.x; return p + q })()`},
		{"destructrest", ``, `box.x = { get p() { drop(); return 1 }, q: i }`, `(() => { const { p, ...q } = box.x; return p + q.q })()`},
		{"spreadobj", ``, `box.x = { get p() { drop(); return 1 }, q: i }`, `({ ...box.x }).q`},
		{"spreadarr", ``, `box.x = { *[Symbol.iterator]() { yield 1; drop(); yield i } }`, `[...box.x][1]`},
		{"destrarr", ``, `box.x = { *[Symbol.iterator]() { yield 1; drop(); yield i } }`, `(() => { const [a, b] = box.x; return b })()`},
		{"literal", `const o = { get p() { drop(); return 1 } }`, `box.x = new V(i)`, `[box.x, o.p][0].v`},
		{"literalobj", `const o = { get p() { drop(); return 1 } }`, `box.x = new V(i)`, `({ a: box.x, b: o.p }).a.v`},
		{"reflectc", `class K { constructor(a) { drop(); this.a = a.v } }`, `box.x = new V(i)`, `Reflect.construct(K, [box.x]).a`},
		{"reflectnt", `class K { constructor(a) { drop(); this.a = new.target.w } }`, `const n = i; box.x = function () {}; box.x.w = n`, `Reflect.construct(K, [1], box.x).a`},
		{"reflecta", `function f(a) { drop(); return a.v }`, `box.x = new V(i)`, `Reflect.apply(f, null, [box.x])`},
		{"reflecta2", `function f(a) { drop(); return this.v }`, `box.x = new V(i)`, `Reflect.apply(f, box.x, [1])`},
		{"replace", ``, `box.x = "abcabcdefghijklmnop" + i`, `box.x.replace(/b/g, () => { drop(); return "x" })`},
		{"replacecb", ``, `const n = i; box.x = () => { drop(); return n }; return box.x`, `"abcabc".replace(/b/g, box.x)`},
		{"replaceargs", `const re = { [Symbol.replace](s, r) { drop(); return s + r } }`, `box.x = "abcabcdefghijklmnop" + i`, `"q".replace(re, box.x)`},
		{"splitlimit", `const o = { valueOf() { drop(); return 5 } }`, `box.x = "ab,abc,defghijklmnop" + i`, `box.x.split(",", o).length`},
		{"slicearg", `const o = { valueOf() { drop(); return 5 } }`, `box.x = "ab,abc,defghijklmnop" + i`, `box.x.slice(o)`},
		{"indexof", `const o = { toString() { drop(); return "," } }`, `box.x = "ab,abc,defghijklmnop" + i`, `box.x.indexOf(o)`},
		{"mathmax", `const o = { valueOf() { drop(); return 5 } }; V.prototype.valueOf = function () { return this.v }`, `box.x = new V(i)`, `Math.max(o, box.x)`},
		{"joinel", `const o = { toString() { drop(); return "5" } }`, `box.x = [o, i, i]`, `box.x.join("-")`},
		{"joinsep", `const o = { toString() { drop(); return "5" } }`, `box.x = "abcabcdefghijklmnop" + i`, `[o, 1, 2].join(box.x)`},
		{"tag", `const o = { get p() { drop(); return 1 } }; function tg(s, a, b) { return a.v + b }`, `box.x = new V(i)`, "tg`a${box.x}b${o.p}`"},
		{"optional", `V.prototype.m2 = function (a) { return this.v + a }; const o = { get p() { drop(); return 1 } }`, `box.x = new V(i)`, `box.x?.m2(o.p)`},
		{"tail", `function g(a, b) { drop(); return b.v } function f(a) { return g(a, box.x) }`, `box.x = new V(i)`, `f(1)`},
		{"tailextra", `function g(a) { drop(); return arguments[1].v } function f(a) { return g(a, box.x) }`, `box.x = new V(i)`, `f(1)`},
		{"tailself", `function g(n, b) { if (n == 0) { drop(); return b.v } return g(n - 1, b) }`, `box.x = new V(i)`, `g(3, box.x)`},
		{"proxyget", ``, `box.x = new Proxy({}, { get(t, k) { drop(); return i } })`, `box.x.foo`},
		{"proxycall", `function f(a) { return a.v }`, `box.x = new V(i)`, `new Proxy(f, { apply(t, th, a) { drop(); return t(...a) } })(box.x)`},
		{"array.from", ``, `box.x = [1, 2, i]`, `Array.from(box.x, e => { drop(); return e }).length`},
		{"closure", `function f(a) { return () => { drop(); return a.v } }`, `box.x = new V(i)`, `f(box.x)()`},
		{"less", `const o = { valueOf() { drop(); return 3 } }; V.prototype.valueOf = function () { return this.v }`, `box.x = new V(i)`, `(o < box.x)`},
		{"minus", `const o = { valueOf() { drop(); return 3 } }; V.prototype.valueOf = function () { return this.v }`, `box.x = new V(i)`, `(o - box.x)`},
		{"ifless", `const o = { valueOf() { drop(); return 3 } }; V.prototype.valueOf = function () { return this.v }; function f() { if (o < box.x) return 1; return 2 }`, `box.x = new V(i)`, `f()`},
		{"pluss", `const o = { valueOf() { drop(); return 3 } }`, `box.x = "abcabcdefghijklmnop" + i`, `(o + box.x)`},
		{"eqo", `const o = { valueOf() { drop(); return "abcabcdefghijklmnop5" } }; function f() { if (o == box.x) return 1; return 2 }`, `box.x = "abcabcdefghijklmnop" + i`, `f()`},
		{"unaryk", ``, `box.x = { valueOf() { drop(); return this.w }, w: i }`, `((a) => -a)(box.x)`},
		{"loopcond", `const o = { valueOf() { drop(); return 3 } }; V.prototype.valueOf = function () { return this.v }`, `box.x = new V(i)`, `(() => { let c = 0; for (let k = o; k < box.x; k = 1e9) c++; return c })()`},
		{"unary", ``, `box.x = { valueOf() { drop(); return this.w }, w: i }`, `-box.x`},
		{"notnot", `const o = { valueOf() { drop(); return 1 } }; V.prototype.valueOf = function () { return this.v }`, `box.x = new V(i)`, `((a, b, c) => a + b + c)(1, o, box.x)`},
	}
	for _, tier := range []string{"inlined", "apart", "baseline"} {
		for _, sh := range shapes {
			t.Run(tier+"/"+sh.name, func(t *testing.T) {
				// Serial: it forces collections.
				setTestSwitch(t, func(c *testConfig) {
					switch tier {
					case "baseline":
						c.jit.baselineTier, c.jit.baselineOnly, c.jit.baselineFirst = true, true, false
					case "apart":
						c.jit.noBaseline = true
						c.jit.noInline = func(*bytecode.Function) bool { return true }
					case "inlined":
						c.jit.noBaseline = true
					}
				})
				src := setup + sh.setup + ";function put(i) { box.x = box.y = null; const r = (function () {" + sh.put + "})(); hold(r === undefined ? box.x : r); }\n" +
					"function loop(n) { let s = ''; for (let i = 0; i < n; i++) { apart(put, i); s += '|' + (" + sh.body + ") } return s }\n" +
					"function one() { return " + sh.body + " } function calls(n) { let s = ''; for (let i = 0; i < n; i++) { apart(put, i); s += '|' + one() } return s } ''"
				var held *heapWeakObj
				lost, met := 0, 0
				install := func(r *Runtime) {
					native := func(name string, f func(args []Value)) {
						r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, func(_ *Runtime, _ Value, args []Value) (Value, error) {
							f(args)
							return Undefined, nil
						})), propDefault)
					}
					native("hold", func(args []Value) { held = watchObject(r, Object(args[0].HeapValue().Ref())) })
					native("apart", func(args []Value) {
						if _, err := r.Call(args[0], Undefined, args[1:]); err != nil {
							t.Error(err)
						}
						// What the call left past the running frames, which the
						// collector scans, holds nothing.
						if r.stackHigh > r.stackTop {
							clear(r.stack[r.stackTop:r.stackHigh])
						}
					})
					native("collect", func([]Value) {
						collectBelow(r, r.heap.CollectMajor)
						if met++; !held.alive() {
							lost++
						}
					})
				}
				_, run := jitTierRuntimeWithForTest(t, jitInvocationsForFeedback, src, install)
				for _, fn := range []string{"loop", "calls"} {
					for range 7 {
						run(fn + "(24)")
					}
					// The code compiled by then: the collections, which take
					// the time.
					run("(on = true, " + fn + "(3))")
					run("on = false")
				}
				if lost != 0 || met == 0 {
					t.Errorf("%d of %d collections freed what the call was given", lost, met)
				}
			})
		}
	}
}
