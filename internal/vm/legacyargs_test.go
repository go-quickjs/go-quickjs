package vm

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// legacyArgsSetup declares the functions legacyArgsForms calls. Each leaves in
// last what its f.arguments was once it had written its parameters: the count
// and the values, an object's as {}.
const legacyArgsSetup = `
	var last
	function show(a) {
		if (!a) return String(a)
		var s = a.length + ':'
		for (var i = 0; i < a.length; i++) s += (i ? ',' : '') + (a[i] === undefined ? '' : typeof a[i] === 'object' || typeof a[i] === 'function' ? '{}' : String(a[i]))
		return s
	}
	function none() { last = show(none.arguments); return 1 }
	function two(a, b) { b = 'B'; last = show(two.arguments); return 1 }
	function first(a) { a = 'A'; last = show(first.arguments); return 1 }
	function captured(a, b) { var g = function () { return a }; b = 'B'; last = show(captured.arguments); return 1 }
	function both(a, b) { var g = function () { return a }; a = 'A'; b = 'B'; last = show(both.arguments); return 1 }
	function second(a, b, c) { var g = function () { return b }; a = 'A'; b = 'B'; c = 'C'; last = show(second.arguments); return 1 }
	function defaults(a, b = 2) { a = 'A'; last = show(defaults.arguments); return 1 }
	function rest(a, ...b) { a = 'A'; last = show(rest.arguments); return 1 }
	function uses(a, b) { a = 'A'; arguments[1] = 'Q'; last = show(uses.arguments); return 1 }
	function evals(a, b) { a = 'A'; if (!a) eval('1'); last = show(evals.arguments); return 1 }
	function named(a, a, b) { a = 'A'; b = 'B'; last = show(named.arguments); return 1 }
	function namedCaptured(a, a, b) { var g = function () { return a }; b = 'B'; last = show(namedCaptured.arguments); return 1 }
	function P(a, b) { this.a = a; b = 'B'; last = show(P.arguments); this.b = b }
	function P3(a, b, c) { this.a = a; b = 'B'; last = show(P3.arguments); this.c = c }
	function PCaptured(a, b) { var g = function () { return a }; b = 'B'; last = show(PCaptured.arguments); this.g = g }
	class Implicit extends P3 {}
	class Implicit2 extends Implicit {}
	class Fields extends P3 { x = 1 }
	class Same extends P { constructor(x) { super(x, 8); this.q = 1 } }
	class More extends P { constructor(x) { super(x, 8, 9); this.q = 1 } }
	class Fewer extends P3 { constructor(x) { super(x); this.q = 1 } }
	class Spread extends P3 { constructor(...r) { super(...r); this.q = 1 } }
	var arr = [1, 2, 3], bound = P3.bind(null, 'b0'), o = {}
	Object.defineProperty(o, 's', { set: first })
	Object.defineProperty(o, 's2', { set: two })
	Object.defineProperty(o, 'sc', { set: captured })
	Object.defineProperty(o, 'gs', { get: function () { return 4 }, set: two })
	Object.defineProperty(o, 'gsc', { get: function () { return 4 }, set: captured })
	Object.defineProperty(o, 7, { get: function () { return 4 }, set: two })
	var h = Object.create(o)
	var key = 's2', sym = Symbol(); Object.defineProperty(o, sym, { get: function () { return 4 }, set: two })
	Object.defineProperty(this, 'viaGlobal', { get: function () { return 4 }, set: two, configurable: true })
	Object.defineProperty(o, 'g', { get: none })
	Object.defineProperty(o, 'g2', { get: two })
	class Heir { static put(v) { this.s = v } up(v) { super.s = v } upKey(k, v) { super[k] = v } upAdd() { super.gs += 1 } }
	Heir.__proto__ = o; Object.setPrototypeOf(Heir.prototype, o)
	var converts = { valueOf: none }, primitive = { [Symbol.toPrimitive]: two }, asked = { [Symbol.hasInstance]: two }
	var converts2 = { valueOf: two }, texts = { toString: two }
	var steps = { [Symbol.iterator]() { var n = 0; return { next: function next(a) { if (!n) last = show(next.arguments); return { done: n++ > 0 } } } } }
	var ends = { [Symbol.iterator]() { return { next() { return {} }, return: function end(a) { last = show(end.arguments); return {} } } } }
	function deep(n, k) { if (n) { k = 'K'; return deep(n - 1, k, n) } last = show(deep.arguments); return 0 }
	function outer(n, k) { if (n) { k = 'K' + n; outer(n - 1, 5); if (n === 2) last = show(outer.arguments) } return 0 }
	function longer(f) { new f('w', 'x', 'y', 'z'); return new f(1) }
`

// legacyArgsForms are the ways a function is called, with what its f.arguments
// is under WithNodeQuirks: as many as the call passed, a parameter read as it
// is now where the function's frame alone keeps it, and as passed where a
// closure captures it, past the parameters, and where the parameter list is
// not simple or the function has arguments or a direct eval.
var legacyArgsForms = []struct{ name, src, want string }{
	{"new0", "new P()", "0:"},
	{"new1", "new P(1)", "1:1"},
	{"new2", "new P(1, 2)", "2:1,B"},
	{"new3", "new P(1, 2, 3)", "3:1,B,3"},
	{"newAsMany", "new P3(1, 2, 3)", "3:1,B,3"},
	{"newCaptured", "new PCaptured(1, 2)", "2:1,B"},
	{"newCapturedMore", "new PCaptured(1, 2, 3)", "3:1,B,3"},
	{"newAfterLonger", "longer(P)", "1:1"},
	{"newOfNew", "new P(new P(1), 2, 3)", "3:{},B,3"},
	{"newSpread", "new P(...arr)", "3:1,B,3"},
	{"newBound", "new bound(1, 2)", "3:b0,B,2"},
	{"reflectConstruct", "Reflect.construct(P, arr)", "3:1,B,3"},
	{"reflectConstructNewTarget", "Reflect.construct(P, arr, P3)", "3:1,B,3"},
	{"classImplicit", "new Implicit(1, 2)", "2:1,B"},
	{"classImplicitMore", "new Implicit(1, 2, 3, 4)", "4:1,B,3,4"},
	{"classImplicitTwice", "new Implicit2(1, 2)", "2:1,B"},
	{"classFields", "new Fields(1, 2)", "2:1,B"},
	{"superAsMany", "new Same(1)", "2:1,B"},
	{"superMore", "new More(1)", "3:1,B,9"},
	{"superFewer", "new Fewer(1)", "1:1"},
	{"superSpread", "new Spread(1, 2, 3, 4)", "4:1,B,3,4"},

	{"setter", "o.s = 1", "1:A"},
	{"setterTwo", "o.s2 = 1", "1:1"},
	{"setterCaptured", "o.sc = 1", "1:1"},
	{"setterInherited", "Heir.put(3)", "1:A"},
	{"setterSuper", "new Heir().up(3)", "1:A"},
	{"setterSuperKey", "new Heir().upKey('s2', 3)", "1:3"},
	{"setterSuperAdd", "new Heir().upAdd()", "1:5"},
	{"setterKey", "o[key] = 1", "1:1"},
	{"setterSymbol", "o[sym] = 1", "1:1"},
	{"setterIndex", "o[7] = 1", "1:1"},
	{"setterIndexOf", "for (var i = 7; i < 8; i++) o[i] = 1", "1:1"},
	{"setterAdd", "o.gs += 1", "1:5"},
	{"setterAddOne", "o.gs++", "1:5"},
	{"setterAddCaptured", "o.gsc += 1", "1:5"},
	{"setterAddOf", "o.gs += arr[0]", "1:5"},
	{"setterAddNoGetter", "o.s2 += 1", "1:NaN"},
	{"setterAddOneNoGetter", "o.s2++", "1:NaN"},
	{"setterAddCapturedNoGetter", "o.sc++", "1:NaN"},
	{"setterSubtract", "o.gs -= 1", "1:3"},
	{"setterBefore", "--o.gs", "1:3"},
	{"setterAddKey", "o[key = 'gs'] += 1; key = 's2'", "1:5"},
	{"setterAddSymbol", "o[sym]++", "1:5"},
	{"setterAddIndex", "o[7] += 1", "1:5"},
	{"setterAnd", "o.gs &&= 1", "1:1"},
	{"setterOr", "o.s2 ??= 1", "1:1"},
	{"setterPattern", "[o.s2] = [1]", "1:1"},
	{"setterPatternRest", "[...o.s2] = [1]", "1:{}"},
	{"setterPatternKey", "({ a: o[key] } = { a: 1 })", "1:1"},
	{"setterPatternDefault", "({ a: o.s2 = 6 } = {})", "1:6"},
	{"setterForOf", "for (o.s2 of [1]);", "1:1"},
	{"setterForIn", "for (o.s2 in { q: 1 });", "1:q"},
	{"setterForOfKey", "for (o[key] of [1]);", "1:1"},
	{"setterWith", "with (o) s2 = 1", "1:1"},
	{"setterGlobal", "viaGlobal = 1", "1:1"},
	{"setterGlobalAdd", "viaGlobal += 1", "1:5"},
	{"setterReflect", "Reflect.set(o, 's2', 1)", "1:1"},
	{"setterReflectReceiver", "Reflect.set(o, 's2', 1, {})", "1:1"},
	{"setterAssign", "Object.assign(o, { s2: 1 })", "1:1"},
	{"setterCalled", "Object.getOwnPropertyDescriptor(o, 's2').set.call(o, 1, 2)", "2:1,B"},
	{"setterUpSet", "h.s2 = 1", "1:1"},
	{"setterUpKey", "h[key] = 1", "1:1"},
	{"setterUpSymbol", "h[sym] = 1", "1:1"},
	{"setterUpIndex", "h[7] = 1", "1:1"},
	{"setterUpAdd", "h.gs += 1", "1:5"},
	{"setterUpAddOne", "h.gs++", "1:5"},
	{"setterUpAddOf", "h.gs += arr[0]", "1:5"},
	{"setterUpAddCaptured", "h.gsc += 1", "1:5"},
	{"setterUpAddNoGetter", "h.s2 += 1", "1:NaN"},
	{"setterUpAddOneNoGetter", "h.s2++", "1:NaN"},
	{"setterUpAddCapturedNoGetter", "h.sc++", "1:NaN"},
	{"setterUpSubtract", "h.gs -= 1", "1:3"},
	{"setterUpBefore", "--h.gs", "1:3"},
	{"setterUpAddKey", "h[key = 'gs'] += 1; key = 's2'", "1:5"},
	{"setterUpAddSymbol", "h[sym]++", "1:5"},
	{"setterUpAnd", "h.gs &&= 1", "1:1"},
	{"setterUpOr", "h.s2 ??= 1", "1:1"},
	{"setterUpPattern", "[h.s2] = [1]", "1:1"},
	{"setterUpPatternRest", "[...h.s2] = [1]", "1:{}"},
	{"setterUpPatternDefault", "({ a: h.s2 = 6 } = {})", "1:6"},
	{"setterUpForOf", "for (h.s2 of [1]);", "1:1"},
	{"setterUpForIn", "for (h.s2 in { q: 1 });", "1:q"},
	{"setterUpWith", "with (h) s2 = 1", "1:1"},
	{"setterUpReflect", "Reflect.set(h, 's2', 1)", "1:1"},
	{"getter", "o.g", "0:"},
	{"getterKey", "o[key === 's2' && 'g2']", "0:"},
	{"getterTwo", "o.g2", "0:"},

	{"conversion", "+converts", "0:"},
	{"conversionAdd", "converts + 1", "0:"},
	{"conversionHint", "primitive + 1", "1:default"},
	{"conversionValueSubtract", "converts2 - 1", "0:"},
	{"conversionValueMultiply", "2 * converts2", "0:"},
	{"conversionValueDivide", "converts2 / 2", "0:"},
	{"conversionValuePower", "converts2 ** 2", "0:"},
	{"conversionValueAnd", "converts2 & 1", "0:"},
	{"conversionValueOr", "converts2 | 0", "0:"},
	{"conversionValueShift", "converts2 << 1", "0:"},
	{"conversionValueShiftBy", "1 >>> converts2", "0:"},
	{"conversionValueNegate", "-converts2", "0:"},
	{"conversionValueNot", "~converts2", "0:"},
	{"conversionValueAddI32", "(converts2 + 1) | 0", "0:"},
	{"conversionValueAddOf", "arr[0] + converts2", "0:"},
	{"conversionValueLess", "converts2 < 1", "0:"},
	{"conversionValueNotLess", "if (!(converts2 < arr[1])) 1", "0:"},
	{"conversionValueAtLeast", "arr[0] >= converts2", "0:"},
	{"conversionValueLoop", "for (var i = 0; i < converts2; i++);", "0:"},
	{"conversionValueEqual", "converts2 == 1", "0:"},
	{"conversionValueNotEqual", "arr[0] != converts2", "0:"},
	{"conversionValueString", "'a' + converts2", "0:"},
	{"conversionValueIncrement", "var t = converts2; t++", "0:"},
	{"conversionValueDecrement", "var t = converts2; --t", "0:"},
	{"conversionValueAddTo", "var t = 1; t += converts2", "0:"},
	{"conversionValueAppend", "var t = 'a'; t += converts2", "0:"},
	{"conversionValueAddToProperty", "var t = { n: 1 }; t.n += converts2", "0:"},
	{"conversionValueAddToElement", "var t = [1]; t[0] += converts2", "0:"},
	{"conversionValueProperty", "var t = { n: converts2 }; t.n += 1", "0:"},
	{"conversionValueElement", "var t = [converts2]; t[0] -= 1", "0:"},
	{"conversionTextSubtract", "texts - 1", "0:"},
	{"conversionTextMultiply", "2 * texts", "0:"},
	{"conversionTextDivide", "texts / 2", "0:"},
	{"conversionTextPower", "texts ** 2", "0:"},
	{"conversionTextAnd", "texts & 1", "0:"},
	{"conversionTextOr", "texts | 0", "0:"},
	{"conversionTextShift", "texts << 1", "0:"},
	{"conversionTextShiftBy", "1 >>> texts", "0:"},
	{"conversionTextNegate", "-texts", "0:"},
	{"conversionTextNot", "~texts", "0:"},
	{"conversionTextAddI32", "(texts + 1) | 0", "0:"},
	{"conversionTextAddOf", "arr[0] + texts", "0:"},
	{"conversionTextLess", "texts < 1", "0:"},
	{"conversionTextNotLess", "if (!(texts < arr[1])) 1", "0:"},
	{"conversionTextAtLeast", "arr[0] >= texts", "0:"},
	{"conversionTextLoop", "for (var i = 0; i < texts; i++);", "0:"},
	{"conversionTextEqual", "texts == 1", "0:"},
	{"conversionTextNotEqual", "arr[0] != texts", "0:"},
	{"conversionTextString", "'a' + texts", "0:"},
	{"conversionTextIncrement", "var t = texts; t++", "0:"},
	{"conversionTextDecrement", "var t = texts; --t", "0:"},
	{"conversionTextAddTo", "var t = 1; t += texts", "0:"},
	{"conversionTextAppend", "var t = 'a'; t += texts", "0:"},
	{"conversionTextAddToProperty", "var t = { n: 1 }; t.n += texts", "0:"},
	{"conversionTextAddToElement", "var t = [1]; t[0] += texts", "0:"},
	{"conversionTextProperty", "var t = { n: texts }; t.n += 1", "0:"},
	{"conversionTextElement", "var t = [texts]; t[0] -= 1", "0:"},
	{"conversionHintSubtract", "primitive - 1", "1:number"},
	{"conversionHintMultiply", "2 * primitive", "1:number"},
	{"conversionHintDivide", "primitive / 2", "1:number"},
	{"conversionHintPower", "primitive ** 2", "1:number"},
	{"conversionHintAnd", "primitive & 1", "1:number"},
	{"conversionHintOr", "primitive | 0", "1:number"},
	{"conversionHintShift", "primitive << 1", "1:number"},
	{"conversionHintShiftBy", "1 >>> primitive", "1:number"},
	{"conversionHintNegate", "-primitive", "1:number"},
	{"conversionHintNot", "~primitive", "1:number"},
	{"conversionHintAddI32", "(primitive + 1) | 0", "1:default"},
	{"conversionHintAddOf", "arr[0] + primitive", "1:default"},
	{"conversionHintLess", "primitive < 1", "1:number"},
	{"conversionHintNotLess", "if (!(primitive < arr[1])) 1", "1:number"},
	{"conversionHintAtLeast", "arr[0] >= primitive", "1:number"},
	{"conversionHintLoop", "for (var i = 0; i < primitive; i++);", "1:number"},
	{"conversionHintEqual", "primitive == 1", "1:default"},
	{"conversionHintNotEqual", "arr[0] != primitive", "1:default"},
	{"conversionHintString", "'a' + primitive", "1:default"},
	{"conversionHintIncrement", "var t = primitive; t++", "1:number"},
	{"conversionHintDecrement", "var t = primitive; --t", "1:number"},
	{"conversionHintAddTo", "var t = 1; t += primitive", "1:default"},
	{"conversionHintAppend", "var t = 'a'; t += primitive", "1:default"},
	{"conversionHintAddToProperty", "var t = { n: 1 }; t.n += primitive", "1:default"},
	{"conversionHintAddToElement", "var t = [1]; t[0] += primitive", "1:default"},
	{"conversionHintProperty", "var t = { n: primitive }; t.n += 1", "1:default"},
	{"conversionHintElement", "var t = [primitive]; t[0] -= 1", "1:number"},
	{"conversionBoth", "converts2 - primitive", "1:number"},
	{"conversionBothText", "primitive < texts", "0:"},
	{"conversionArgument", "(function (a) { return a - 1 })(primitive)", "1:number"},
	{"conversionString", "`${primitive}`", "1:string"},
	{"instanceof", "7 instanceof asked", "1:7"},
	{"iteratorStep", "for (var q of steps);", "0:"},
	{"iteratorEnd", "for (var q of ends) break", "0:"},
	{"iteratorPattern", "[] = ends", "0:"},

	{"call", "two(1, 2, 3)", "3:1,B,3"},
	{"callFewer", "two(1)", "1:1"},
	{"callCaptured", "captured(1, 2, 3)", "3:1,B,3"},
	{"callCapturedFewer", "captured(1)", "1:1"},
	{"callBoth", "both(1, 2, 3)", "3:1,B,3"},
	{"callSecond", "second(1, 2, 3, 4)", "4:A,2,C,4"},
	{"callDefaults", "defaults(1, 2, 3)", "3:1,2,3"},
	{"callRest", "rest(1, 2, 3)", "3:1,2,3"},
	{"callArguments", "uses(1, 2, 3)", "3:1,2,3"},
	{"callEval", "evals(1, 2, 3)", "3:1,2,3"},
	{"callNamedTwice", "named(1, 2, 3, 4)", "4:1,A,B,4"},
	{"callNamedTwiceCaptured", "namedCaptured(1, 2, 3, 4)", "4:1,2,B,4"},
	{"callSpread", "two(...arr)", "3:1,B,3"},
	{"callMethod", "({ m: two }).m(1, 2, 3)", "3:1,B,3"},
	{"callTag", "two`a${1}b${2}`", "3:{},B,2"},
	{"callDeep", "deep(3, 1)", "3:0,K,1"},
	{"callItself", "outer(3, 1, 2)", "2:2,K2"},
}

// legacyArgsThroughCall are the forms that call through
// Function.prototype.call, legacyArgsThroughApply those through apply, and
// legacyArgsCallbacks a built-in's calls of its callback.
var legacyArgsThroughCall = []struct{ name, src, want string }{
	{"via", "two.call(null, 1, 2, 3)", "3:1,B,3"},
	{"viaAsMany", "two.call(null, 1, 2)", "2:1,B"},
	{"viaFewer", "two.call(null, 1)", "1:1"},
	{"viaNone", "two.call(null)", "0:"},
	{"viaNoThis", "two.call()", "0:"},
	{"viaCaptured", "captured.call(null, 1, 2, 3)", "3:1,B,3"},
	{"viaCapturedAsMany", "captured.call(null, 1, 2)", "2:1,B"},
	{"viaArguments", "uses.call(null, 1, 2, 3)", "3:1,2,3"},
	{"viaArgumentsNone", "uses.call(null)", "0:"},
	{"viaDefaults", "defaults.call(null, 1, 2, 3)", "3:1,2,3"},
	{"viaSpread", "two.call(null, ...arr)", "3:1,B,3"},
	{"viaBound", "captured.bind(null, 7)(1, 2)", "3:7,B,2"},
	{"viaBoundCall", "Function.prototype.call.bind(two)(null, 1, 2, 3)", "3:1,B,3"},
	{"viaAfterLonger", "two(1, 2, 3, 4); two.call(null, 1)", "1:1"},
	{"viaConstructor", "function K(a) { two.call(this, a) } new K(1)", "1:1"},
	{"viaDeep", "(function f(n) { if (n) f.call(null, n - 1, 'x', 'y'); else last = show(f.arguments) })(3)", "3:0,x,y"},
}

var legacyArgsThroughApply = []struct{ name, src, want string }{
	{"apply", "(function () { two.apply(this, arguments) })(1, 2, 3)", "3:1,B,3"},
	{"applyFewer", "(function () { two.apply(this, arguments) })(1)", "1:1"},
	{"applyNone", "(function () { two.apply(this, arguments) })()", "0:"},
	{"applyAssigned", "(function (a, b) { a = 'Z'; two.apply(this, arguments) })(1, 2, 3)", "3:Z,B,3"},
	{"applyAssignedStrict", "(function (a, b) { 'use strict'; a = 'Z'; two.apply(this, arguments) })(1, 2, 3)", "3:1,B,3"},
	{"applyCaptured", "(function (a, b) { captured.apply(this, arguments) })(1, 2, 3)", "3:1,B,3"},
	{"applyCapturedThere", "(function (a, b) { var g = function () { return b }; b = 'Y'; captured.apply(this, arguments) })(1, 2, 3)", "3:1,B,3"},
	{"applyTwice", "function q() { two.apply(this, arguments) } (function () { q.apply(this, arguments) })(1, 2, 3)", "3:1,B,3"},
	{"applyConstructor", "function K() { two.apply(this, arguments) } new K(1, 2, 3)", "3:1,B,3"},
	{"applyArray", "captured.apply(null, arr)", "3:1,B,3"},
	{"applyArrayNone", "two.apply(null)", "0:"},
	{"reflect", "Reflect.apply(two, null, arr)", "3:1,B,3"},
}

var legacyArgsCallbacks = []struct{ name, src, want string }{
	{"map", "[5].map(function f(v, i, w) { v = 'V'; last = show(f.arguments) })", "3:V,0,{}"},
	{"mapFewer", "[5].map(first)", "3:A,0,{}"},
	{"mapNone", "[5].map(none)", "3:5,0,{}"},
	{"mapCaptured", "[5].map(captured)", "3:5,B,{}"},
	{"mapMore", "[5].map(function f(v, i, w, x, y) { x = 'X'; last = show(f.arguments) })", "3:5,0,{}"},
	{"forEach", "[5].forEach(function f(v, i, w) { i = 'I'; last = show(f.arguments) })", "3:5,I,{}"},
	{"filter", "[5].filter(function f(v, i, w) { w = 'W'; last = show(f.arguments) })", "3:5,0,W"},
	{"some", "[5].some(function f(v, i, w) { last = show(f.arguments) })", "3:5,0,{}"},
	{"findIndex", "[5].findIndex(function f(v, i, w) { last = show(f.arguments) })", "3:5,0,{}"},
	{"reduce", "[5].reduce(function f(p, v, i, w) { p = 'P'; last = show(f.arguments) }, 0)", "4:P,5,0,{}"},
	{"reduceFewer", "[5].reduce(two, 0)", "4:0,B,0,{}"},
	{"sort", "[2, 1].sort(function f(a, b) { a = 'A'; last = show(f.arguments); return 0 })", "2:A,2"},
	{"replace", "'ab'.replace(/a/, two)", "3:a,B,ab"},
	{"from", "Array.from([1], two)", "2:1,B"},
	{"typed", "new Int8Array([5]).forEach(function f(v, i, w) { v = 'V'; last = show(f.arguments) })", "3:V,0,{}"},
	{"inside", "[5].map(function (v, i, w) { two.call(null, v, i, 3, 4) })", "4:5,B,3,4"},
}

// legacyArgsForTest runs form src n times in r, each in a function of its own,
// and returns what its f.arguments was, every other answer it gave after the
// first.
func legacyArgsForTest(t *testing.T, r *Runtime, src string, n int) string {
	t.Helper()
	fn := "function form() { " + src + " }\nfunction loop(n) { for (var i = 0; i < n; i++) form() }\n"
	if _, err := r.Run(compileForTest(t, legacyArgsSetup+fn)); err != nil {
		t.Fatal(err)
	}
	var got []string
	seen := map[string]bool{}
	for range n {
		v, err := r.Run(compileForTest(t, "last = '-'; loop(2); last"))
		if err != nil {
			t.Fatal(err)
		}
		if s := r.strGo(v.String()); !seen[s] {
			seen[s] = true
			got = append(got, s)
		}
	}
	return strings.Join(got, " then ")
}

// TestLegacyArgumentsForms pins f.arguments of every form of call, on the
// native handlers and on the Go table.
func TestLegacyArgumentsForms(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		for _, c := range slices.Concat(legacyArgsForms, legacyArgsThroughCall, legacyArgsThroughApply, legacyArgsCallbacks) {
			r := newTestRuntime(t, Config{NodeQuirks: true, test: &testConfig{native: switchOf(native)}})
			if got := legacyArgsForTest(t, r, c.src, 4); got != c.want {
				t.Errorf("native %v, %s: %s\ngot  %s\nwant %s", native, c.name, c.src, got, c.want)
			}
			r.Close()
		}
	}
}

// legacyArgsTailSetup has strict functions call a sloppy one in tail
// position, as given, with more and fewer arguments than its parameters and
// their own, and through Function.prototype.call; legacyArgsTails are run deep
// in a recursion that is no tail call's, where a call in tail position gives
// its frame to a strict callee.
const legacyArgsTailSetup = `
	function given(a, b) { b = 'B'; return show(given.arguments) }
	function more(x) { 'use strict'; return given(1, 2, 3) }
	function fewer(x, y, z) { 'use strict'; return given(7) }
	function through(x) { 'use strict'; return given.call(null, 1, 2, 3, 4) }
	function twice(x) { 'use strict'; return more(x) }
	function down(n, f) { if (n > 0) { var r = down(n - 1, f); return r } return f(5) + '|' }
`

var legacyArgsTails = []struct{ name, want string }{
	{"more", "3:1,B,3|"}, {"fewer", "1:7|"}, {"through", "4:1,B,3,4|"}, {"twice", "3:1,B,3|"},
}

// legacyArgsTailsForTest runs each of legacyArgsTails n times in r at depths
// on both sides of tailCallDepth.
func legacyArgsTailsForTest(t *testing.T, r *Runtime, n int) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, legacyArgsSetup+legacyArgsTailSetup)); err != nil {
		t.Fatal(err)
	}
	for _, depth := range []int{1, tailCallDepth - 4, tailCallDepth + 4, 4 * tailCallDepth} {
		for _, c := range legacyArgsTails {
			for range n {
				v, err := r.Run(compileForTest(t, "down("+strconv.Itoa(depth)+", "+c.name+")"))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != c.want {
					t.Errorf("%s, %d deep: %s, want %s", c.name, depth, got, c.want)
					break
				}
			}
		}
	}
}

// TestLegacyArgumentsTailCalled holds f.arguments of a sloppy function called
// in tail position, and what it rests on: a sloppy function has no call in
// tail position itself, and is given no frame by one (regCode's tailTo), so
// that the instruction before its caller's pc is the call that made its frame.
func TestLegacyArgumentsTailCalled(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{NodeQuirks: true, test: &testConfig{native: switchOf(native)}})
		defer r.Close()
		legacyArgsTailsForTest(t, r, 3)
		for _, f := range []struct {
			src    string
			strict bool
		}{
			{"(function (a) { return given(a) })", false},
			{"(function (a) { return given.call(null, a) })", false},
			{"(function (a) { 'use strict'; return given(a) })", true},
			{"(function (a) { 'use strict'; return given.call(null, a) })", true},
		} {
			v, err := r.Run(compileForTest(t, f.src))
			if err != nil {
				t.Fatal(err)
			}
			cl := r.objFn(v.Object()).closure
			if cl.reg == nil {
				r.regOf(cl)
			}
			if cl.fn.HasTailCall != f.strict || cl.reg.tailTo != f.strict {
				t.Errorf("%s: has a call in tail position %v, is given a frame %v; want both %v", f.src, cl.fn.HasTailCall, cl.reg.tailTo, f.strict)
			}
		}
	}
}

// legacyManyArgs calls functions with n arguments, 0 to n-1, each way that
// can pass so many, and gives the answers that are wrong.
const legacyManyArgs = `
	function strict(p) { 'use strict'; var l = 1, m = 2; for (var i = 0; i < 1; i++) l += m; return p + ':' + l }
	function strictUses(p) { 'use strict'; var l = 3; p = 'P'; return arguments.length + ':' + arguments[0] + ',' + arguments[arguments.length - 1] + p + l }
	function uses(p) { p = 'P'; return arguments.length + ':' + arguments[0] + ',' + arguments[arguments.length - 1] }
	function sloppy(p) { var l = 3; p = 'P'; if (!quirks) return 'n'; var a = sloppy.arguments; return a.length + ':' + a[0] + ',' + a[a.length - 1] + l }
	function captured(p, q) { var c = () => q; if (!quirks) return 'n'; var a = captured.arguments; return a.length + ':' + a[1] + ',' + a[a.length - 1] + c() }
	var arrow = p => { var l = 1, m = 2; for (var i = 0; i < 1; i++) l += m; return p + ':' + l }
	var box = { m(p) { var l = 3; return p + ':' + l } }
	function S(p) { 'use strict'; this.r = arguments.length + ':' + arguments[arguments.length - 1] }
	class K { constructor(p, ...r) { this.r = p + ':' + r.length + ',' + r[r.length - 1] } }
	class D extends K {}
	function many(n) {
		var a = [], wrong = ''
		for (var i = 0; i < n; i++) a.push(i)
		var last = n - 1
		for (var x of [[strict, '0:3'], [strictUses, n + ':0,' + last + 'P3'], [uses, n + ':P,' + last], [sloppy, quirks ? n + ':P,' + last + '3' : 'n'],
			[captured, quirks ? n + ':1,' + last + '1' : 'n'], [arrow, '0:3'], [box.m, '0:3']]) {
			let f = x[0]
			let forwards = function () { return f.apply(this, arguments) }, forwardsStrict = function () { 'use strict'; return f.apply(null, arguments) }
			var got = [f(...a), f.apply(null, a), f.call(null, ...a), Reflect.apply(f, null, a), forwards(...a), forwardsStrict(...a)]
			for (var i = 0; i < got.length; i++) if (got[i] !== x[1]) wrong += n + ' ' + f.name + ' way ' + i + ': ' + got[i] + ', want ' + x[1] + ';'
		}
		for (var y of [[S, n + ':' + last], [K, '0:' + (n - 1) + ',' + last], [D, '0:' + (n - 1) + ',' + last]]) {
			var made = [new y[0](...a).r, Reflect.construct(y[0], a).r]
			for (var i = 0; i < 2; i++) if (made[i] !== y[1]) wrong += n + ' new ' + y[0].name + ' way ' + i + ': ' + made[i] + ', want ' + y[1] + ';'
		}
		return wrong
	}`

// legacyManyArgsForTest runs legacyManyArgs in r with counts of arguments
// about the greatest a regCode's keep holds, and past it. What it holds at
// once is small, at most 7.0 MB live under WithNodeQuirks and 3.1 MB
// without, but it makes about 2 GB of garbage a runtime, which a run with a
// memory limit counts until it is collected.
func legacyManyArgsForTest(t *testing.T, r *Runtime) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, fmt.Sprintf("var quirks = %v\n%s", r.nodeQuirks, legacyManyArgs))); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{math.MaxUint16 - 1, math.MaxUint16, math.MaxUint16 + 1, 70000} {
		for range 3 {
			v, err := r.Run(compileForTest(t, fmt.Sprintf("many(%d)", n)))
			if err != nil {
				t.Fatal(err)
			}
			if s := r.strGo(v.String()); s != "" {
				t.Errorf("quirks %v: %s", r.nodeQuirks, s)
			}
		}
	}
}

// TestManyArgumentsPastKeep holds that a call has its arguments however many
// it passes: at the count regCode's keep has for a function whose surplus
// arguments no f.arguments reads, below it and above.
func TestManyArgumentsPastKeep(t *testing.T) {
	t.Parallel()
	for _, quirks := range []bool{false, true} {
		legacyManyArgsForTest(t, newTestRuntime(t, Config{NodeQuirks: quirks}))
	}
}
