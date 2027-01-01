package quickjs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// frames returns an error's frames, joined on one line. Each case's answer
// is V8's, from Node's vm.runInNewContext with the file named <eval>.
const frames = `function frames(e) { return e.stack.split("\n").slice(1).map(s => s.trim()).join(" | ") }
`

// TestErrorPlacedAsV8 pins where an error the engine throws is placed in
// its frame, as V8 places it: the read of a compound assignment or an
// update of a keyed property at its key, or at the member where the key is
// a literal, and a destructuring's check of its value at the pattern's
// first key. Register code has positions of its own, where the stack
// form's had placed the patterns' at the pattern, or nowhere.
func TestErrorPlacedAsV8(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{frames + "function u(t) { t[0] += 1 }\nvar e; try { u(null) } catch (x) { e = x }\nframes(e)", "at u (<eval>:2:17) | at <eval>:3:14"},
		{frames + "function u(t, k) { t[k]++ }\nvar e; try { u(null, 0) } catch (x) { e = x }\nframes(e)", "at u (<eval>:2:22) | at <eval>:3:14"},
		{frames + "function f(b) { var k = 2; b[k] += 1 }\nvar e; try { f(null) } catch (y) { e = y }\nframes(e)", "at f (<eval>:2:30) | at <eval>:3:14"},
		{frames + "function f(b) { b[0]++ }\nvar e; try { f(null) } catch (y) { e = y }\nframes(e)", "at f (<eval>:2:17) | at <eval>:3:14"},
		{frames + "function d(v) { var { a, b } = v }\nvar e; try { d(null) } catch (x) { e = x }\nframes(e)", "at d (<eval>:2:23) | at <eval>:3:14"},
		{frames + "function p({ a }) { return a }\nvar e; try { p() } catch (x) { e = x }\nframes(e)", "at p (<eval>:2:14) | at <eval>:3:14"},
		{frames + "function c() { try { throw null } catch ({ m }) {} }\nvar e; try { c() } catch (x) { e = x }\nframes(e)", "at c (<eval>:2:44) | at <eval>:3:14"},
		{frames + "function n() { var { a: { b } } = {} }\nvar e; try { n() } catch (x) { e = x }\nframes(e)", "at n (<eval>:2:27) | at <eval>:3:14"},
	})
}

// TestStackTraceFormat pins the stack V8 writes: a header, and a frame a line
// naming the function as a method, a constructor or on its own, with where it
// is to the column.
func TestStackTraceFormat(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		// The constructor's own frame is left out; top-level code has no name.
		{frames + `function f() { return new Error("x") }
f().stack`, "Error: x\n    at f (<eval>:2:23)\n    at <eval>:3:1"},
		{frames + `function Foo() { this.e = new Error() }
frames(new Foo().e)`, "at new Foo (<eval>:2:27) | at <eval>:3:8"},
		{frames + `var o = { m() { return new Error() } }
frames(o.m())`, "at Object.m (<eval>:2:24) | at <eval>:3:10"},
		{frames + `class K { static s() { return new Error() } m() { return new Error() } }
frames(K.s()) + " / " + frames(new K().m())`,
			"at K.s (<eval>:2:31) | at <eval>:3:10 / at K.m (<eval>:2:58) | at <eval>:3:40"},
		{frames + `var o = { alias: function real() { return new Error() } }
frames(o.alias())`, "at Object.real [as alias] (<eval>:2:43) | at <eval>:3:10"},
		// A built-in is named for its receiver's type and has no location.
		{frames + `var e; try { [1].map(() => { throw new Error() }) } catch (x) { e = x }
frames(e)`, "at <eval>:2:36 | at Array.map (<anonymous>) | at <eval>:2:18"},
		// The type is V8's constructor name: a namespace's Symbol.toStringTag,
		// a generator's function, an object's own tag; a constructor named
		// Object leaves the receiver Object.
		{frames + `var e; try { JSON.parse("{") } catch (x) { e = x }
frames(e)`, "at JSON.parse (<anonymous>) | at <eval>:2:19"},
		{frames + `var e; try { Math.max({ valueOf() { throw new Error() } }) } catch (x) { e = x }
frames(e)`, "at Object.valueOf (<eval>:2:43) | at Math.max (<anonymous>) | at <eval>:2:19"},
		{frames + `var t = { [Symbol.toStringTag]: "Tagged", m() { return new Error() } }
frames(t.m())`, "at Tagged.m (<eval>:2:56) | at <eval>:3:10"},
		{frames + `function* h() { throw new Error() }
var e; try { h().next() } catch (x) { e = x }
frames(e)`, "at h (<eval>:2:23) | at h.next (<anonymous>) | at <eval>:3:18"},
		{frames + `var u = { constructor: Object, n() { return new Error() } }
frames(Object.create(u).n())`, "at Object.n (<eval>:2:45) | at <eval>:3:25"},
		// An error the engine throws is placed at the property it failed on.
		{frames + `var e; try { null.x } catch (x) { e = x }
e.stack`, "TypeError: cannot read property \"x\" of null\n    at <eval>:2:19"},
		// A call is placed at its name, or at its parenthesis when it has none.
		{frames + `frames((function () { return (() => new Error())() })())`, "at <eval>:2:37 | at <eval>:2:49 | at <eval>:2:54"},
		// Function.prototype.call leaves no frame of its own.
		{frames + `function L() { return Error.call(this) }
frames(new L())`, "at new L (<eval>:2:29) | at <eval>:3:8"},
		// Eval code says where the eval was, and a Function-made function is
		// eval too.
		{frames + `frames(eval("new Error()"))`, "at eval (eval at <anonymous> (<eval>:2:8), <anonymous>:1:1) | at <eval>:2:8"},
		{frames + `function g() { return eval("(function h() { return new Error() })()") }
frames(g())`, "at h (eval at g (<eval>:2:23), <anonymous>:1:24) | at eval (eval at g (<eval>:2:23), <anonymous>:1:38) | at g (<eval>:2:23) | at <eval>:3:8"},
		{frames + `frames(new Function("return new Error()")())`, "at eval (eval at <anonymous> (<eval>:2:8), <anonymous>:3:8) | at <eval>:2:42"},
		// A column counts UTF-16 code units, so an astral character is two.
		{frames + `var s = "😀"; var e = new Error()
frames(e)`, "at <eval>:2:23"},
	})
}

// trace returns the frame its argument's error is thrown from. Each case's
// answer is V8's, from Node's vm.runInThisContext with the file named <eval>.
const trace = `function top(f) { try { f() } catch (e) { return e.stack.split("\n")[1].trim() } }
`

// TestStackTraceInferredNames pins the names V8's inferrer gives functions
// and classes the language leaves anonymous: by where they are assigned, a
// path with prototype and this left out, a key no string literal names as
// <computed>, a capitalized enclosing function first, handed through
// conditionals, logical operators, commas and literals but not into calls
// or bodies. A path is written without the receiver's type, and the name
// property stays the language's.
func TestStackTraceInferredNames(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		// dot
		{trace + "var a = {}; a.b = function () { throw new Error() }; top(() => a.b())", "at a.b (<eval>:2:39)"},
		// dot2
		{trace + "var a = { b: {} }; a.b.c = function () { throw new Error() }; top(() => a.b.c())", "at a.b.c (<eval>:2:48)"},
		// proto inst
		{trace + "function Foo() {}; Foo.prototype.m = function () { throw new Error() }; top(() => new Foo().m())", "at Foo.m (<eval>:2:58)"},
		// proto direct
		{trace + "function Foo() {}; Foo.prototype.m = function () { throw new Error() }; top(() => Foo.prototype.m())", "at Foo.m (<eval>:2:58)"},
		// computed var
		{trace + "var a = {}, k = \"z\"; a[k] = function () { throw new Error() }; top(() => a.z())", "at a.<computed> [as z] (<eval>:2:49)"},
		// computed str
		{trace + "var a = {}; a[\"lit\"] = function () { throw new Error() }; top(() => a.lit())", "at a.lit (<eval>:2:44)"},
		// computed num
		{trace + "var a = {}; a[0] = function () { throw new Error() }; top(() => a[0]())", "at a.<computed> (<eval>:2:40)"},
		// this.x
		{trace + "function C() { this.x = function () { throw new Error() } }; top(() => new C().x())", "at C.x (<eval>:2:45)"},
		// a function named by a capital of Unicode 16.0, whose name a path
		// in it begins with, and one named by its small letter, whose does not
		{trace + "function \u1C89() { var o = {}; o.y = function () { throw new Error() }; return o }; top(() => \u1C89().y())", "at \u1C89.o.y (<eval>:2:54)"},
		{trace + "function \u1C8A() { var o = {}; o.y = function () { throw new Error() }; return o }; top(() => \u1C8A().y())", "at o.y (<eval>:2:54)"},
		// exports
		{trace + "var exports = {}; exports.f = function () { throw new Error() }; top(() => exports.f())", "at exports.f (<eval>:2:51)"},
		// module.exports
		{trace + "var module = { exports: {} }; module.exports.f = function () { throw new Error() }; top(() => module.exports.f())", "at module.exports.f (<eval>:2:70)"},
		// arrow
		{trace + "var a = {}; a.b = () => { throw new Error() }; top(() => a.b())", "at a.b (<eval>:2:33)"},
		// called bare
		{trace + "var a = {}; a.b = function () { throw new Error() }; var g = a.b; top(() => g())", "at a.b (<eval>:2:39)"},
		// named
		{trace + "var a = {}; a.b = function real() { throw new Error() }; top(() => a.b())", "at Object.real [as b] (<eval>:2:43)"},
		// chain assign
		{trace + "var a = {}, c = {}; a.b = c.d = function () { throw new Error() }; top(() => a.b())", "at a.b.c.d [as b] (<eval>:2:53)"},
		// ternary
		{trace + "var a = {}; a.b = true ? function () { throw new Error() } : null; top(() => a.b())", "at a.b (<eval>:2:46)"},
		// iife inner
		{trace + "var a = {}; a.b = (function () { return function () { throw new Error() } })(); top(() => a.b())", "at Object.b (<eval>:2:61)"},
		// call arg
		{trace + "function h(f) { return f } var a = {}; a.b = h(function () { throw new Error() }); top(() => a.b())", "at Object.b (<eval>:2:68)"},
		// nested obj lit
		{trace + "var o = { p: { q: function () { throw new Error() } } }; top(() => o.p.q())", "at Object.q (<eval>:2:39)"},
		// var anon later
		{trace + "var x; x = function () { throw new Error() }; top(() => x())", "at x (<eval>:2:32)"},
		// obj lit in assign
		{trace + "var a = {}; a.b = { c: function () { throw new Error() } }; top(() => a.b.c())", "at Object.c (<eval>:2:44)"},
		// obj lit computed
		{trace + "var k = \"kk\"; var o = { [k]: function () { throw new Error() } }; top(() => o.kk())", "at Object.kk (<eval>:2:50)"},
		// class expr
		{trace + "var a = {}; a.K = class { m() { throw new Error() } }; top(() => new a.K().m())", "at a.K.m (<eval>:2:39)"},
		// class ctor
		{trace + "var a = {}; a.K = class { constructor() { throw new Error() } }; top(() => new a.K())", "at new a.K (<eval>:2:49)"},
		// fn ctor
		{trace + "var a = {}; a.F = function () { throw new Error() }; top(() => new a.F())", "at new a.F (<eval>:2:39)"},
		// deep chain
		{trace + "var a = { b: { c: {} } }; a.b.c.d = function () { throw new Error() }; top(() => a.b.c.d())", "at a.b.c.d (<eval>:2:57)"},
		// call on member
		{trace + "var a = { get() { return {} } }; var t = a.get(); t.x = function () { throw new Error() }; top(() => t.x())", "at t.x (<eval>:2:77)"},
		// array elem
		{trace + "var arr = []; arr[0] = function () { throw new Error() }; top(() => arr[0]())", "at arr.<computed> (<eval>:2:44)"},
		// static assign
		{trace + "class S {}; S.m = function () { throw new Error() }; top(() => S.m())", "at S.m (<eval>:2:39)"},
		// logical assign
		{trace + "var a = {}; a.b ||= function () { throw new Error() }; top(() => a.b())", "at a.b (<eval>:2:41)"},
		// param default
		{trace + "function d(f = function () { throw new Error() }) { return f } var a = {}; a.b = d(); top(() => a.b())", "at Object.f [as b] (<eval>:2:36)"},
		// export default style
		{trace + "var o = {}; o.default = function () { throw new Error() }; top(() => o.default())", "at o.default (<eval>:2:45)"},
		// cap other
		{trace + "function Cap() { var o = {}; o.y = function () { throw new Error() }; return o }; top(() => Cap().y())", "at Cap.o.y (<eval>:2:56)"},
		// cap this
		{trace + "function Cap2() { this.w = function () { throw new Error() } }; top(() => new Cap2().w())", "at Cap2.w (<eval>:2:48)"},
		// class ctor this
		{trace + "class K { constructor() { this.v = function () { throw new Error() } } }; top(() => new K().v())", "at K.v (<eval>:2:56)"},
		// this.x moved
		{trace + "function C() { this.x = function () { throw new Error() } } var o3 = { k: new C().x }; top(() => o3.k())", "at C.x [as k] (<eval>:2:45)"},
		// other holder
		{trace + "var a = {}; a.b = function () { throw new Error() }; var o2 = { m: a.b }; top(() => o2.m())", "at a.b [as m] (<eval>:2:39)"},
		// class method
		{trace + "var m = {}; m.n = class { s() { throw new Error() } }; top(() => new m.n().s())", "at m.n.s (<eval>:2:39)"},
		// array literal
		{trace + "var arr = [function () { throw new Error() }]; top(() => arr[0]())", "at Array.arr (<eval>:2:32)"},
		// str key space
		{trace + "var u = {}; u[\"a b\"] = function () { throw new Error() }; top(() => u[\"a b\"]())", "at u.a b (<eval>:2:44)"},
		// sym key
		{trace + "var w = {}; w[Symbol.iterator] = function () { throw new Error() }; top(() => w[Symbol.iterator]())", "at w.<computed> (<eval>:2:54)"},
		// bound
		{trace + "var x1 = {}; x1.y1 = function () { throw new Error() }.bind(null); top(() => x1.y1())", "at <eval>:2:42"},
		// nested ret
		{trace + "var h = {}; h.i = function () { return function () { throw new Error() } }; top(() => h.i()())", "at <eval>:2:60"},
		// or rhs
		{trace + "var a = {}; a.b = null || function () { throw new Error() }; top(() => a.b())", "at a.b (<eval>:2:47)"},
		// comma
		{trace + "var f = {}; f.g = (0, function () { throw new Error() }); top(() => f.g())", "at f.g (<eval>:2:43)"},
		// nested assign
		{trace + "var j = {}; j.k = function () { var l = {}; l.m = function () { throw new Error() }; return l }; top(() => j.k().m())", "at l.m (<eval>:2:71)"},
		// arr in obj lit
		{trace + "var obj = { arr: [function () { throw new Error() }] }; top(() => obj.arr[0]())", "at obj.arr (<eval>:2:39)"},
		// generator
		{trace + "var g = {}; g.h = function* () { throw new Error() }; top(() => g.h().next())", "at g.h (<eval>:2:40)"},
		// name unchanged
		{trace + "var a = {}; a.b = function () {}; var c = {}; c.d = class {}; [a.b.name, c.d.name].join() + \"|\"", ",|"},
	})
}

// TestStackTraceSubclass pins that a subclass's constructors are left out,
// and that the header is its name and message as they are when the stack is
// first read.
func TestStackTraceSubclass(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{frames + `class AppError extends Error { constructor(m) { super(m); this.name = "AppError" } }
class Deeper extends AppError {}
function make() { return new Deeper("m") }
var e = make(); e.stack.split("\n")[0] + " | " + frames(e)`, "AppError: m | at make (<eval>:4:26) | at <eval>:5:9"},
		{`var e = new Error("a"); e.message = "b"; var first = e.stack; e.message = "c"; first + "," + e.stack`,
			"Error: b\n    at <eval>:1:9,Error: b\n    at <eval>:1:9"},
		{`var e = new Error("m"); Object.defineProperty(e, "name", { get() { return "Named" } }); e.stack.split("\n")[0]`, "Named: m"},
	})
}

// TestStackTraceThrowPositions pins where a read that throws is: a derived
// constructor's this before super(), a private method called on an object
// without it, at its name, and a binding read in its dead zone, at the name,
// each the first thing its function does.
func TestStackTraceThrowPositions(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{frames + `class G extends Object { constructor() { this.x = 1; super() } }
try { new G() } catch (e) { frames(e) }`, "at new G (<eval>:2:42) | at <eval>:3:7"},
		{frames + `class P { call(o) { return o.#m() } #m() {} }
try { new P().call({}) } catch (e) { frames(e) }`, "at P.call (<eval>:2:30) | at <eval>:3:15"},
		{frames + `function c9() { class Q extends (Q, Object) {} }
try { c9() } catch (e) { frames(e) }`, "at c9 (<eval>:2:34) | at <eval>:3:7"},
		{frames + `function c11() { foo(q); let q }
function foo() {}
try { c11() } catch (e) { frames(e) }`, "at c11 (<eval>:2:22) | at <eval>:4:7"},
	})
}

// TestStackTraceAccessor pins the standard's inherited accessor and V8's own
// accessor under WithNodeQuirks.
func TestStackTraceAccessor(t *testing.T) {
	t.Parallel()
	nodeCases := []struct{ src, want string }{
		{`var a = Object.getOwnPropertyDescriptor(new Error(), "stack"), b = Object.getOwnPropertyDescriptor(new TypeError(), "stack");
[typeof a.get, typeof a.set, a.get === b.get, a.set === b.set, a.enumerable, a.configurable, a.get.name, a.get.length, a.set.length,
 Object.prototype.hasOwnProperty.call(Error.prototype, "stack")].join()`, "function,function,true,true,false,true,,0,1,false"},
		{`var e = new Error("x"); e.stack = 42; [e.stack, typeof Object.getOwnPropertyDescriptor(e, "stack").get].join()`, "42,function"},
		{`var get = Object.getOwnPropertyDescriptor(new Error(), "stack").get; [get.call({}), get.call(1)].join()`, ","},
		{`var e = new Error(); delete e.stack; [e.stack, "stack" in e].join()`, ",false"},
		{`JSON.stringify(Object.keys(new Error("x")))`, "[]"},
	}
	standardCases := []struct{ src, want string }{
		{`var d = Object.getOwnPropertyDescriptor(Error.prototype, "stack");
[d.get.name, d.get.length, d.set.name, d.set.length, d.enumerable, d.configurable,
 Object.hasOwn(new Error(), "stack"), Object.hasOwn(TypeError.prototype, "stack")].join()`,
			"get stack,0,set stack,1,false,true,false,false"},
		{`var d = Object.getOwnPropertyDescriptor(Error.prototype, "stack"), r = [];
for (var v of [undefined, null, true, 1, "", Symbol(), 1n]) {
 for (var f of [() => d.get.call(v), () => d.set.call(v, "x")]) {
  try { f(); r.push("ok") } catch (e) { r.push(e.name) }
 }
} r.join()`, strings.TrimSuffix(strings.Repeat("TypeError,", 14), ",")},
		{`var get = Object.getOwnPropertyDescriptor(Error.prototype, "stack").get;
var e = new Error("x"), p = new Proxy(e, { getOwnPropertyDescriptor() { throw 1 } });
[get.call({}), get.call(Error.prototype), get.call(Object.create(e)), get.call(p),
 typeof get.call(e), typeof e.stack, Object.hasOwn(e, "stack")].join()`, ",,,,string,string,false"},
		{`var e = new Error("x"), get = Object.getOwnPropertyDescriptor(Error.prototype, "stack").get;
var original = e.stack; e.stack = "replacement";
var d = Object.getOwnPropertyDescriptor(e, "stack");
var r = [d.value, d.writable, d.enumerable, d.configurable, get.call(e) === original];
delete e.stack; r.push(e.stack === original, Object.hasOwn(e, "stack")); r.join()`,
			"replacement,true,true,true,true,true,false"},
		{`var e = new Error(), r = [];
for (var v of [undefined, null, true, 0, {}, new String("x"), Symbol(), 1n]) {
 try { e.stack = v; r.push("ok") } catch (x) { r.push(x.name) }
} r.push(typeof e.stack, Object.hasOwn(e, "stack")); r.join()`,
			"TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,string,false"},
		{`var set = Object.getOwnPropertyDescriptor(Error.prototype, "stack").set, r = [];
var plain = Object.create(null); r.push(set.call(plain, "plain"), plain.stack);
for (var o of [Error.prototype, Object.preventExtensions({}), Object.freeze(new Error()),
 Object.defineProperty({}, "stack", { value: "old" }), Object.defineProperty({}, "stack", { get() { return "old" } })]) {
 try { set.call(o, "new"); r.push("ok") } catch (e) { r.push(e.name) }
} var seen; set.call({ set stack(v) { seen = v } }, "setter"); r.push(seen); r.join()`,
			",plain,TypeError,TypeError,TypeError,TypeError,TypeError,setter"},
		{`var set = Object.getOwnPropertyDescriptor(Error.prototype, "stack").set, log = [];
function proxy(target) { return new Proxy(target, {
 getOwnPropertyDescriptor(t, k) { log.push("own"); return Reflect.getOwnPropertyDescriptor(t, k) },
 defineProperty(t, k, d) { log.push(["define", d.value, d.writable, d.enumerable, d.configurable].join()); return Reflect.defineProperty(t, k, d) },
 set(t, k, v) { log.push("set:" + v); return Reflect.set(t, k, v) }
}) }
set.call(proxy({}), "new"); set.call(proxy({ stack: "old" }), "updated"); log.join("|")`,
			"own|define,new,true,true,true|own|set:updated"},
		{`function Foreign() {} var e = Reflect.construct(Error, ["x"], Foreign);
var get = Object.getOwnPropertyDescriptor(Error.prototype, "stack").get;
[e.stack, typeof get.call(e), Object.hasOwn(e, "stack")].join()`, ",string,false"},
		{`var e = new Error(); delete e.stack; [typeof e.stack, "stack" in e].join()`, "string,true"},
		{`var o = {}; Error.captureStackTrace(o);
var get = Object.getOwnPropertyDescriptor(Error.prototype, "stack").get;
[typeof o.stack, get.call(o)].join()`, "string,"},
	}
	for _, mode := range []struct {
		name  string
		opts  []quickjs.Option
		cases []struct{ src, want string }
	}{{"standard", nil, standardCases}, {"node", []quickjs.Option{quickjs.WithNodeQuirks()}, nodeCases}} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range mode.cases {
				rt := quickjs.New(mode.opts...)
				v, err := rt.Eval(tc.src)
				if err != nil || v.String() != tc.want {
					t.Errorf("%s = %v, %v; want %q", tc.src, v, err, tc.want)
				}
				rt.Close()
			}
		})
	}
}

// TestStackTraceLimit pins Error.stackTraceLimit: how many frames are kept,
// none for zero or less or a non-number. V8 returns undefined for a non-number;
// the standard getter still returns a string.
func TestStackTraceLimit(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{`JSON.stringify(Object.getOwnPropertyDescriptor(Error, "stackTraceLimit"))`,
			`{"value":10,"writable":true,"enumerable":true,"configurable":true}`},
		{`function deep(n) { return n ? deep(n - 1) : new Error() } String(deep(30).stack.split("\n").length - 1)`, "10"},
		{`Error.stackTraceLimit = 2.9; function deep(n) { return n ? deep(n - 1) : new Error() } String(deep(30).stack.split("\n").length - 1)`, "2"},
		{`Error.stackTraceLimit = -1; new Error("z").stack`, "Error: z"},
		{`Error.stackTraceLimit = "3"; var e = new Error("x"); [typeof e.stack, e.stack, "stack" in e].join()`, "string,,true"},
		{`delete Error.stackTraceLimit; JSON.stringify(new Error("x").stack)`, `""`},
		{`Error.stackTraceLimit = Infinity; function deep(n) { return n ? deep(n - 1) : new Error() } String(deep(30).stack.split("\n").length - 1)`, "32"},
	})
	rt := quickjs.New(quickjs.WithNodeQuirks())
	defer rt.Close()
	if v, err := rt.Eval(`Error.stackTraceLimit = "3"; var e = new Error(); [typeof e.stack, "stack" in e].join()`); err != nil || v.String() != "undefined,true" {
		t.Errorf("Node non-number limit = %v, %v; want undefined,true", v, err)
	}
	if v, err := rt.Eval(`delete Error.stackTraceLimit; typeof new Error().stack`); err != nil || v.String() != "undefined" {
		t.Errorf("Node missing limit = %v, %v; want undefined", v, err)
	}
}

func TestStackTraceAccessorRealms(t *testing.T) {
	t.Parallel()
	realmCases(t, []struct{ src, want string }{
		{`var a = Object.getOwnPropertyDescriptor(Error.prototype, "stack"),
b = Object.getOwnPropertyDescriptor(other.Error.prototype, "stack");
var e = new other.Error("foreign");
a.set.call(e, "assigned");
[a.get === b.get, a.set === b.set, typeof a.get.call(e), e.stack,
 typeof b.get.call(new Error()), a.get.call(other.Error.prototype)].join()`,
			"false,false,string,assigned,string,"},
		{`var a = Object.getOwnPropertyDescriptor(Error.prototype, "stack"), r = [];
try { a.set.call(other.Error.prototype, "x") } catch (e) { r.push(e instanceof other.TypeError, e instanceof TypeError) }
try { a.set.call(Error.prototype, "x") } catch (e) { r.push(e instanceof TypeError, e instanceof other.TypeError) }
r.join()`, "true,false,true,false"},
	})
}

// TestPrepareStackTrace pins Error.prepareStackTrace: asked for the stack when
// it is first read, with the error and its frames, and its answer kept.
func TestPrepareStackTrace(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{`var args, self; Error.prepareStackTrace = function (e, cs) { args = [e, cs]; self = this; return { n: cs.length } };
var e = new Error(); var s = e.stack;
[typeof s, args[0] === e, Array.isArray(args[1]), self === Error, s === e.stack, Object.isFrozen(args[1])].join()`,
			"object,true,true,true,true,false"},
		// It is consulted when the stack is read, not when the error is made.
		{`var e = new Error(); Error.prepareStackTrace = () => "late"; e.stack`, "late"},
		// What it throws is thrown by the read, and nothing is kept.
		{`Error.prepareStackTrace = () => { throw new RangeError("boom") }; var e = new Error(), r = [];
try { e.stack } catch (x) { r.push(x.name) } Error.prepareStackTrace = undefined; r.push(e.stack.split("\n")[0]); r.join()`,
			"RangeError,Error"},
		// An error made while it runs gets an ordinary stack.
		{`Error.prepareStackTrace = () => typeof new Error("inner").stack; new Error().stack`, "string"},
	})
}

// TestCallSite pins what a CallSite says about its frame.
func TestCallSite(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{`Error.prepareStackTrace = (e, cs) => cs;
function Bar() { this.s = new Error().stack[0] }
var c = new Bar().s;
[c.getFunctionName(), c.getMethodName(), c.getTypeName(), c.isToplevel(), c.isConstructor(), c.isNative(), c.isEval(),
 c.getFileName(), c.getLineNumber(), c.getColumnNumber(), c.getEnclosingLineNumber(), c.getEnclosingColumnNumber(), c.getPosition(),
 typeof c.getThis(), c.getFunction() === Bar, c.getEvalOrigin(), c.isAsync(), c.isPromiseAll(), c.getPromiseIndex(), String(c)].join("/")`,
			"Bar///false/true/false/false/<eval>/2/27/2/1/67/object/true//false/false//new Bar (<eval>:2:27)"},
		{`Error.prepareStackTrace = (e, cs) => cs;
var o = { go() { return new Error().stack[0] } }; var c = o.go();
[c.getFunctionName(), c.getMethodName(), c.getTypeName(), c.isToplevel(), String(c)].join("/")`,
			"go/go/Object/false/Object.go (<eval>:2:25)"},
		// A strict frame, and a built-in's, keep their receiver and function
		// to themselves.
		{`Error.prepareStackTrace = (e, cs) => cs;
var c = (function () { "use strict"; return new Error().stack[0] })();
[c.isToplevel(), typeof c.getThis(), typeof c.getFunction(), String(c)].join("/")`, "true/undefined/undefined/<eval>:2:45"},
		{`Error.prepareStackTrace = (e, cs) => cs; var c;
try { [1].forEach(() => { throw new Error() }) } catch (e) { c = e.stack[1] }
[c.getFunctionName(), c.getTypeName(), c.getFileName(), c.getLineNumber(), typeof c.getThis(), String(c)].join("/")`,
			"forEach/Array///undefined/Array.forEach (<anonymous>)"},
		{`Error.prepareStackTrace = (e, cs) => cs; var c = eval("new Error().stack[0]");
[c.getFunctionName(), c.isEval(), c.getFileName(), c.getEvalOrigin()].join("/")`, "eval/true//eval at <anonymous> (<eval>:1:50)"},
		{`Error.prepareStackTrace = (e, cs) => cs; var c = new Error().stack[0], proto = Object.getPrototypeOf(c), r = [];
r.push(Object.keys(c).length, proto.constructor.name, typeof globalThis.CallSite);
try { proto.getLineNumber.call({}) } catch (x) { r.push(x.message) }
try { new proto.constructor() } catch (x) { r.push(x.name) }
r.join()`, "0,CallSite,undefined,CallSite method getLineNumber expects CallSite as receiver,TypeError"},
	})
}

// TestCaptureStackTrace pins Error.captureStackTrace.
func TestCaptureStackTrace(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{frames + `function f() { var o = {}; Error.captureStackTrace(o); return o }
var o = f(); [o.stack.split("\n")[0], frames(o), typeof Object.getOwnPropertyDescriptor(o, "stack").get].join(" / ")`,
			"Error / at f (<eval>:2:34) | at <eval>:3:9 / function"},
		{`var o = { name: "N", message: "M" }; Error.captureStackTrace(o); o.stack.split("\n")[0]`, "N: M"},
		// Frames up to and including the function given are left out.
		{frames + `function outer() { return inner() }
function inner() { var o = {}; Error.captureStackTrace(o, inner); return o }
frames(outer())`, "at outer (<eval>:2:27) | at <eval>:4:8"},
		{`function notCalled() {} var o = {}; Error.captureStackTrace(o, notCalled); JSON.stringify(o.stack)`, `"Error"`},
		// The usual way a subclass keeps its constructor out of its trace.
		{frames + `function MyError(m) { this.message = m; Error.captureStackTrace(this, MyError) }
function make() { return new MyError("m") }
frames(make())`, "at make (<eval>:3:26) | at <eval>:4:8"},
		{`var r = [];
for (var v of [1, "s", Object.freeze({}), Object.preventExtensions({}), new Proxy({}, {})]) {
	try { Error.captureStackTrace(v); r.push("ok") } catch (e) { r.push(e.message) }
}
var o = {}; Object.defineProperty(o, "stack", { value: 1 });
try { Error.captureStackTrace(o) } catch (e) { r.push(e.message) }
r.push(Error.captureStackTrace({}), Error.captureStackTrace.length);
r.join(" | ")`, "invalid_argument | invalid_argument | Cannot define property stack, object is not extensible | " +
			"Cannot define property stack, object is not extensible | invalid_argument | Cannot redefine property: stack |  | 2"},
		// Capturing again replaces the trace.
		{frames + `var e = new Error("x"); function again() { Error.captureStackTrace(e) } again(); frames(e)`,
			"at again (<eval>:2:50) | at <eval>:2:73"},
	})
}

// TestThrownValueStackHasColumns pins the trace a Go host gets for a thrown
// value that is not an error, which the engine records itself.
func TestThrownValueStackHasColumns(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	_, err := rt.EvalFile("main.js", "function f() {\n  throw 'plain'\n}\nf()")
	var jsErr *quickjs.Error
	if err == nil || !errors.As(err, &jsErr) {
		t.Fatalf("err = %v, want a *quickjs.Error", err)
	}
	if got, want := jsErr.Stack(), "at f (main.js:2:3)"; !strings.Contains(got, want) {
		t.Errorf("Stack() = %q, want it to contain %q", got, want)
	}
}

// TestThrownValueStackThroughNative pins the trace a Go host gets for a
// value thrown from a callback of a built-in, every frame of which is made
// a line only when the trace is asked for: the callback's, the built-in's,
// its caller's and the script's.
func TestThrownValueStackThroughNative(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	_, err := rt.EvalFile("main.js", "function g() {\n  [1].forEach(function h() {\n    throw 7\n  })\n}\ng()")
	var jsErr *quickjs.Error
	if err == nil || !errors.As(err, &jsErr) {
		t.Fatalf("err = %v, want a *quickjs.Error", err)
	}
	want := "7\n    at h (main.js:3:5)\n    at forEach (native:0)\n    at g (main.js:2:7)\n    at <main> (main.js:6:1)"
	if got := jsErr.Stack(); got != want {
		t.Errorf("Stack() = %q, want %q", got, want)
	}
}

// TestEvalFileContext pins that a script run with a name is called that in
// its stack, and still stops when its context is done.
func TestEvalFileContext(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.EvalFileContext(context.Background(), "app.js", "function f() { return new Error() }\nf().stack")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.String(), "Error\n    at f (app.js:1:23)\n    at app.js:2:1"; got != want {
		t.Errorf("stack = %q, want %q", got, want)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := rt.EvalFileContext(ctx, "loop.js", "for (;;) {}"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled run: err = %v, want context.Canceled", err)
	}
}

// An error's own keys follow the standard's construction order. WithNodeQuirks
// adds V8's own stack accessor before the message and the rest.
func TestErrorOwnKeysOrder(t *testing.T) {
	t.Parallel()
	for _, node := range []bool{false, true} {
		var opts []quickjs.Option
		if node {
			opts = append(opts, quickjs.WithNodeQuirks())
		}
		rt := quickjs.New(opts...)
		for _, tc := range []struct{ src, standard, node string }{
			{`Object.getOwnPropertyNames(new Error("x")).join()`, "message", "stack,message"},
			{`Object.getOwnPropertyNames(new TypeError("x")).join()`, "message", "stack,message"},
			{`Object.getOwnPropertyNames(new Error()).join()`, "", "stack"},
			{`Reflect.ownKeys(new Error("x", { cause: 1 })).join()`, "message,cause", "stack,message,cause"},
			{`Object.getOwnPropertyNames(new AggregateError([], "x")).join()`, "message,errors", "stack,message,errors"},
			{`(() => { try { null.x } catch (e) { return Object.getOwnPropertyNames(e).join() } })()`, "message", "stack,message"},
			{`class MyErr extends Error { constructor(m) { super(m); this.extra = 1 } }
		  Object.getOwnPropertyNames(new MyErr("q")).join()`, "message,extra", "stack,message,extra"},
		} {
			want := tc.standard
			if node {
				want = tc.node
			}
			v, err := rt.Eval(tc.src)
			if err != nil || v.String() != want {
				t.Errorf("node=%v: %s = %v, %v; want %q", node, tc.src, v, err, want)
			}
		}
		rt.Close()
	}
}

// TestStackPositionOfANullishMember pins where a trace places the error of
// a member of null or undefined that is updated or written by an operator,
// as V8 does: an update at the member, a computed key's conversion at the
// key. Unplaced, each had the position of whatever was compiled before it.
func TestStackPositionOfANullishMember(t *testing.T) {
	t.Parallel()
	checkEval(t, `function o() { return { toString() { return "k" } } }
function upd(t) { t.x++ }
function updLoop(t) { for (var i = 0; i < 2; i++) t.x++ }
function bad(b) { var k = o(); b[k] += 1 }
function bad2(b) { var k = o(); b[k]++ }
var r = []
for (var f of [upd, updLoop, bad, bad2]) for (var i = 0; i < 3; i++) try { f(null) } catch (e) { r.push(e.stack.split(String.fromCharCode(10))[1].trim()) }
r.filter((s, i) => i % 3 == 2).join(" | ")`,
		"at upd (<eval>:2:19) | at updLoop (<eval>:3:51) | at bad (<eval>:4:34) | at bad2 (<eval>:5:35)")
}

// TestStackPositionInAnOptionalChain pins where a trace places the error of
// a read inside an optional chain past its link -- o?.a.b where a is null,
// o.n?.() where o is null -- at the property, as outside a chain. Unplaced,
// each had the position of whatever was compiled before it, or none.
func TestStackPositionInAnOptionalChain(t *testing.T) {
	t.Parallel()
	checkEval(t, `function get(o) { return o?.a.b }
function call(o) { return o.n?.() }
function idx(o) { return o?.a[0] }
function meth(o) { return o?.a.m() }
var r = []
for (var [f, v] of [[get, { a: null }], [call, null], [idx, { a: null }], [meth, { a: null }]]) try { f(v) } catch (e) { r.push(e.stack.split(String.fromCharCode(10))[1].trim()) }
r.join(" | ")`,
		"at get (<eval>:1:31) | at call (<eval>:2:29) | at idx (<eval>:3:31) | at meth (<eval>:4:32)")
}

// TestStackPositionOfADeadZoneStore pins where a trace places the
// ReferenceError of an assignment to a let in its dead zone: at the name,
// as a read's. Unplaced, it had the position of whatever was compiled
// before it -- a call, another case's return -- or none.
func TestStackPositionOfADeadZoneStore(t *testing.T) {
	t.Parallel()
	checkEval(t, `function first() { x = 5; let x }
function sw(v) { switch (v) { case 1: let x = 10; return x; case 2: x = 5; return x } }
function bl() { { f(); x = 5 } let x; function f() {} }
function pa() { [x] = [1]; let x }
var r = []
for (var [f, v] of [[first], [sw, 2], [bl], [pa]]) try { f(v) } catch (e) { r.push(e.stack.split(String.fromCharCode(10))[1].trim()) }
r.join(" | ")`,
		"at first (<eval>:1:20) | at sw (<eval>:2:69) | at bl (<eval>:3:24) | at pa (<eval>:4:18)")
}

// TestStackLinesEndAtEveryLineTerminator pins a stack's line and column
// after each line terminator -- LF, CR, CR LF as one, U+2028, U+2029 -- in
// code, a comment, a string or template literal and after two of them, in
// a script and in an indirect eval's code. Each answer is Node's, from
// vm.runInThisContext and (0, eval). Counting LF alone, a position after
// any other was on the line before.
func TestStackLinesEndAtEveryLineTerminator(t *testing.T) {
	t.Parallel()
	terms := []struct{ name, text string }{
		{"LF", "\n"}, {"CR", "\r"}, {"CRLF", "\r\n"}, {"LS", "\u2028"}, {"PS", "\u2029"},
	}
	places := []struct {
		name, src, want string
		// separatorsOnly is a place where a raw LF or CR is a syntax error.
		separatorsOnly bool
	}{
		{"code", `var x = 1;%[1]svar e = new Error("m");`, "2:9", false},
		{"comment", `/*%[1]s*/ var e = new Error("m");`, "2:12", false},
		{"string", `var s = "a%[1]sb"; var e = new Error("m");`, "2:13", true},
		{"template", "var s = `a%[1]sb`; var e = new Error(\"m\");", "2:13", false},
		{"twice", `var x = 1;%[1]s%[1]svar e = new Error("m");`, "3:9", false},
	}
	for _, p := range places {
		for _, tm := range terms {
			if p.separatorsOnly && (tm.name == "LF" || tm.name == "CR" || tm.name == "CRLF") {
				continue
			}
			src := fmt.Sprintf(p.src, tm.text)
			quoted, err := json.Marshal(src + " e.stack")
			if err != nil {
				t.Fatal(err)
			}
			rt := quickjs.New()
			script, err := rt.Eval(src + ` /<eval>:(\d+:\d+)$/.exec(e.stack.split("\n")[1])[1]`)
			if err != nil {
				t.Errorf("%s %s, script: %v", p.name, tm.name, err)
			} else if got := script.String(); got != p.want {
				t.Errorf("%s %s, script: at %s, want %s", p.name, tm.name, got, p.want)
			}
			eval, err := rt.Eval(`/, <anonymous>:(\d+:\d+)\)$/.exec((0, eval)(` + string(quoted) + `).split("\n")[1])[1]`)
			if err != nil {
				t.Errorf("%s %s, eval: %v", p.name, tm.name, err)
			} else if got := eval.String(); got != p.want {
				t.Errorf("%s %s, eval: at %s, want %s", p.name, tm.name, got, p.want)
			}
			rt.Close()
		}
	}
}

// A receiver is named by its own Symbol.toStringTag, but not by a
// constructor property of its own, which says nothing of what made it: the
// names are Node 26's.
func TestStackTraceReceiverNames(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval(`
		class Mine {}
		class Sub extends Array {}
		class C {}
		class D extends C {}
		function go() { throw new Error("x") }
		C.prototype.go = go;
		function own(o) { o.constructor = Mine; if (!o.go) o.go = go; return o }
		function name(o) {
			try { o.go() } catch (e) { return e.stack.split("\n")[1].trim().split(" ")[1] }
		}
		function each(o) {
			try { o.forEach(go) } catch (e) { return /at (\S+\.forEach)/.exec(e.stack)[1] }
		}`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ expr, want string }{
		{"each(own([1]))", "Array.forEach"},
		{"each(own(Sub.from([1])))", "Sub.forEach"},
		{"each(own(new Int32Array(1)))", "Int32Array.forEach"},
		{"each(own(new Map([[1, 1]])))", "Map.forEach"},
		{"each(own(new Set([1])))", "Set.forEach"},
		{"each(Object.setPrototypeOf([1], {forEach: [].forEach}))", "Array.forEach"},
		{"name({go, constructor: Mine})", "Object.go"},
		{"name({go, [Symbol.toStringTag]: 'T'})", "T.go"},
		{"name(Object.create({go, constructor: Mine}))", "Mine.go"},
		{"name(own(new C))", "C.go"},
		{"name(own(Object.create(C.prototype)))", "C.go"},
		{"name(own(new D))", "D.go"},
		{"name(C.prototype)", "Object.go"},
		{"name(D.prototype)", "C.go"},
		{"name(own(new TypeError))", "TypeError.go"},
		{"name(own(new Date))", "Date.go"},
		{"name(own(new String('a')))", "String.go"},
		{"name(Object.assign(Array.prototype, {go}))", "Array.go"},
	} {
		v, err := rt.Eval(c.expr)
		if err != nil {
			t.Errorf("%s: %v", c.expr, err)
		} else if v.String() != c.want {
			t.Errorf("%s: %s, want %s", c.expr, v, c.want)
		}
	}
}
