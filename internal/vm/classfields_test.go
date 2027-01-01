package vm

import (
	"fmt"
	"testing"
)

// classFieldsSrc's cases are what a class's instance members do, in the
// order the standard gives them: a computed key's evaluation once, at the
// class; the private methods, then the fields in their order, once this is
// there; the constructor's parameters and body after them, or, in a derived
// class, before them what comes before super(). Each case is of a class
// whose constructor calls the instances' initializer, or of one whose fields
// are literals that the constructor makes itself (the compiler's
// literalFields), which nothing can tell. run gives what was seen over n
// turns, once each.
const classFieldsSrc = `var cases = {};
var log = [];
function L(x) { log.push(x); return x }
function where() { return new Error("q").stack.split("\n").slice(1).join("\n").match(/^    at (?:new )?[^ \n]+/gm).slice(1, 3).map(s => s.slice(7).replace(/^.*:.*$/, "script")).join(" < ") }
function err(f) { try { return "none " + f() } catch (e) { return e.name + ": " + e.message } }
class Empty {}
class Order {
	[L("k1")] = L("v1");
	static [L("ks")] = L("vs");
	#p = L("p");
	[L("k2")] = L("v2") + (this.#p === "p") + this.#m() + (#p in this);
	#m() { return "m" }
	get #g() { return "g" }
	last = this.#g + Object.keys(this).join();
	constructor(a = L("param" + this.k1)) { L("body") }
}
cases.order = function () { return new Order().last + new Order().k2 };
class Throws { a = L("a"); b = thrower(this); c = L("c") }
var victim = null;
function thrower(o) { victim = o; throw new TypeError("no b") }
cases.throws = function () { return err(() => new Throws()) + Object.keys(victim) };
class This { a = 1; b = this.a + 1; f = () => this.b; g = function () { return this === undefined }; h = () => () => this.a }
cases.self = function () { var o = new This(), g = o.g; return [o.f.call(null), g(), o.h()(), o.f !== new This().f] };
class Base { constructor(x) { this.x = x; return x && x.ret } }
class Twice extends Base { f = L("f"); constructor() { super(); try { super() } catch (e) { L(e.message) } } }
cases.twice = function () { return new Twice().f };
class Never extends Base { f = L("f"); constructor() {} }
cases.never = function () { return err(() => new Never()) };
class NoSuper extends Base { f = L("f"); constructor() { return { f: "own" } } }
cases.noSuper = function () { return new NoSuper().f };
class NT { t = new.target; static s = new.target; u = (() => new.target)() }
cases.newTarget = function () { var o = new NT(); return [typeof o.t, typeof NT.s, typeof o.u, Object.keys(o)] };
class Ret extends Base { a = 1; #b = 2; static has(o) { return #b in o } }
cases.returned = function (i) { var o = { tag: i & 1 }, r = new Ret({ ret: o }); return [r === o, r.a, Object.keys(o), Ret.has(o), err(() => new Ret({ ret: o }))] };
cases.returnedFrozen = function () { return err(() => new Ret({ ret: Object.freeze({}) })) };
cases.returnedProxy = function () { var seen = []; var p = new Proxy({}, { defineProperty(t, k, d) { seen.push(k, JSON.stringify(d)); return Reflect.defineProperty(t, k, d) }, set() { seen.push("set") } }); new Ret({ ret: p }); return [seen, Ret.has(p)] };
cases.construct = function () { function Other() {} Other.prototype = { tag: "other" }; var o = Reflect.construct(Lit, [5], Other), d = Reflect.construct(Ret, [], Empty); return [o.tag, o.a, o.x, o instanceof Lit, d.a, d instanceof Empty, Ret.has(d)] };
class Setter { set a(v) { L("setter") } get b() { return "getter" } }
class Defines extends Setter { a = 1; b = 2 }
cases.defines = function () { var o = new Defines(); return JSON.stringify(Object.getOwnPropertyDescriptors(o)) };
class Lit { a; b = 1; c = -1.5; "d e" = "s"; 3 = null; #p = true; #q; e = [1, , "x", [void 0]]; f = { a: 1, "b": { c: [] }, 4: 5, __proto__: null }; constructor(x) { this.x = [this.a, this.#q, this.#p, x] } }
cases.literal = function (i) { var o = new Lit(i & 1), p = new Lit(2); return [JSON.stringify(o).replace(/[01]\]/, "]"), Object.keys(o), o.e !== p.e, o.f.b !== p.f.b, 1 in o.e, Object.getPrototypeOf(o.f), "a" in o] };
cases.literalWritten = function () { var o = new Lit(1); o.e.push(1); o.f.z = 1; o.b++; delete o.a; return [new Lit(1).e.length, "z" in new Lit(1).f, new Lit(1).b, "a" in new Lit(1)] };
class LitSetter { constructor() { return 5 } a = 1 }
Object.defineProperty(LitSetter.prototype, "a", { set() { L("setter") }, configurable: true });
cases.literalDefines = function () { return JSON.stringify(Object.getOwnPropertyDescriptor(new LitSetter(), "a")) };
class LitParams { a = 1; constructor(x = this.a, { y = this.a + 1 } = {}) { this.s = x + y } }
cases.literalParams = function () { return new LitParams().s };
var shadowed = (function (undefined) { return class { a; static b } })(5);
cases.undefinedName = function () { return [typeof new shadowed().a, typeof shadowed.b] };
class LitDer extends Lit { g = 7; b = 8 }
cases.literalDerived = function () { var o = new LitDer(1); return [o.b, o.g, Object.keys(o)] };
class Late extends Base { f = L("f" + this.x); constructor(k) { var s = () => super(k); if (k) s(); else [9].forEach(k => super(k)); L(this.f) } }
cases.lateSuper = function (i) { return new Late(1).f + new Late(0).f };
class Name { f = () => {}; g = function () {}; ["h" + 1] = class {}; #p = () => {}; n() { return this.#p.name } }
cases.names = function () { var o = new Name(); return [o.f.name, o.g.name, o.h1.name, o.n()] };
class Sup { v() { return "sup" + this.t } }
class SupF extends Sup { t = 1; a = super.v(); b = () => super.v() }
cases.superProp = function () { var o = new SupF(); return o.a + o.b() };
class Strict { a = (undeclaredHere = 1) }
cases.strict = function () { return err(() => new Strict()) };
cases.caller = function () { function f() { return f.caller } class C { x = f(); static s = f() } return [new C().x, C.s] };
class Fr { x = where() }
class FrLit { a = 1; constructor() { this.x = where() } }
class FrDer extends Empty { x = where() }
class FrArrow { x = (() => where())() }
class FrStatic { static x = where(); static { this.y = where() } }
cases.frames = function () { class Local { static x = where() } return [new Fr().x, new FrLit().x, new FrDer().x, new FrArrow().x, FrStatic.x, FrStatic.y, Local.x].join("; ") };
class Grow { a = 1; b = 2; constructor(n) { for (var i = 0; i < n; i++) this["p" + i] = i } }
cases.grow = function (i) { var o = new Grow(i % 12), s = 0; for (var k in o) s += o[k]; return s === 3 + (i % 12) * (i % 12 - 1) / 2 };
class PrivM { #m() { return this.#x } #x = 3; get #g() { return this.#x + 1 } set #g(v) { this.#x = v } t() { this.#g = 5; return [this.#m(), this.#g] } w() { this.#m = 1 } }
cases.privateMethods = function () { var o = new PrivM(); return [o.t(), err(() => o.w()), err(() => PrivM.prototype.t.call({}))] };
class Args { a = typeof arguments0; constructor() { this.n = arguments.length } }
var arguments0 = "x";
cases.args = function () { return new Args(1, 2, 3).n };
class Mega0 { a = 1 } class Mega1 { a = 1; b = 2 } class Mega2 { b = L(3) } class Mega3 { #a = 1; b = L(4) } class Mega4 extends Mega0 { b = 5 } class Mega5 { constructor() { this.b = 6 } }
var megas = [Mega0, Mega1, Mega2, Mega3, Mega4, Mega5];
function mk(C) { return new C() }
cases.mega = function (i) { var s = 0; for (var j = 0; j < 6; j++) s += mk(megas[(i + j) % 6]).b || 0; log.length = 0; return s };
`

const classFieldsRun = `function run(k, n) {
	var f = cases[k], seen = [];
	for (var i = 0; i < n; i++) { log.length = 0; var v = JSON.stringify(f(i)) + " " + log.join(); if (seen.indexOf(v) < 0) seen.push(v) }
	return seen.join(" // ");
}
`

// classFieldsWant is what each case gives: Node 24's answers, but for the
// wording of some errors.
var classFieldsWant = [][2]string{
	{"order", `"gk1,k2v2truemtrue" v1,p,v2,paramv1,body,v1,p,v2,paramv1,body`},
	{"throws", `"TypeError: no ba" a`},
	{"self", `[2,true,1,true] `},
	{"twice", `"f" f,super() has already been called`},
	{"never", `"ReferenceError: a derived constructor must call super() before returning" `},
	{"noSuper", `"own" `},
	{"newTarget", `["undefined","undefined","undefined",["t","u"]] `},
	{"returned", `[true,1,["tag","a"],true,"TypeError: Symbol(#b) is already present on this object"] `},
	{"returnedFrozen", `"TypeError: cannot define property \"a\"" `},
	{"returnedProxy", `[["a","{\"value\":1,\"writable\":true,\"enumerable\":true,\"configurable\":true}"],true] `},
	{"construct", `["other",null,[null,null,true,5],false,1,true,true] `},
	{"defines", `"{\"a\":{\"value\":1,\"writable\":true,\"enumerable\":true,\"configurable\":true},\"b\":{\"value\":2,\"writable\":true,\"enumerable\":true,\"configurable\":true}}" `},
	{"literal", `["{\"3\":null,\"b\":1,\"c\":-1.5,\"d e\":\"s\",\"e\":[1,null,\"x\",[null]],\"f\":{\"4\":5,\"a\":1,\"b\":{\"c\":[]}},\"x\":[null,null,true,]}",["3","a","b","c","d e","e","f","x"],true,true,false,null,true] `},
	{"literalWritten", `[4,false,1,true] `},
	{"literalDefines", `"{\"value\":1,\"writable\":true,\"enumerable\":true,\"configurable\":true}" `},
	{"literalParams", `3 `},
	{"undefinedName", `["undefined","undefined"] `},
	{"literalDerived", `[8,7,["3","a","b","c","d e","e","f","x","g"]] `},
	{"lateSuper", `"f1f9" f1,f1,f9,f9`},
	{"names", `["f","g","h1","#p"] `},
	{"superProp", `"sup1sup1" `},
	{"strict", `"ReferenceError: undeclaredHere is not defined" `},
	{"caller", `[null,null] `},
	{"frames", `"<instance_members_initializer> < new Fr; new FrLit < cases.frames; <instance_members_initializer> < new FrDer; script < <instance_members_initializer>; <static_initializer> < script; <static_initializer> < script; <static_initializer> < cases.frames" `},
	{"grow", `true `},
	{"privateMethods", `[[5,6],"TypeError: private method #m is read-only","TypeError: private member #g is not present on this object"] `},
	{"args", `3 `},
	{"mega", `20 `},
}

// TestClassFields pins what class fields and private methods do, with the
// native handlers and with the Go table.
func TestClassFields(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{}.withNative(native))
			defer r.Close()
			classFieldsCheck(t, r, 24)
		})
	}
}

// classFieldsCheck runs every case n turns in r and compares what it saw
// with classFieldsWant.
func classFieldsCheck(t *testing.T, r *Runtime, n int) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, classFieldsSrc+classFieldsRun)); err != nil {
		t.Fatal(err)
	}
	for _, c := range classFieldsWant {
		v, err := r.Run(compileForTest(t, fmt.Sprintf("run(%q, %d)", c[0], n)))
		if err != nil {
			t.Errorf("%s: %v", c[0], err)
		} else if got := r.strGo(v.String()); got != c[1] {
			t.Errorf("%s:\n\t%s, want\n\t%s", c[0], got, c[1])
		}
	}
}
