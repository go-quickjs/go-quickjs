// What TestGetPropWalk reads: every key of an object of each maker, itself, as
// an ordinary object's prototype, and between an ordinary object and one that
// has most of the keys. A read whose receiver is not want says so.
var priv = class { #x = 1; static has(o) { return #x in o } };
var sym = Symbol("s"), log = [];
var makers = {
  plain: () => ({ a: 1 }),
  none: () => Object.create(null),
  getter: () => ({ get a() { return this === want ? "this" : "other" } }),
  setterOnly: () => ({ set a(v) {} }),
  symbol: () => ({ [sym]: "sym", a: 2 }),
  symbolGetter: () => ({ get [sym]() { return this === want } }),
  deleted: () => { var o = { a: 1, b: 2, c: 3 }; delete o.a; return o },
  deletedLast: () => { var o = { a: 1, b: 2, c: 3 }; delete o.c; return o },
  deletedAgain: () => { var o = { a: 1, b: 2, c: 3 }; delete o.a; o.a = 4; return o },
  large: () => { var o = {}; for (var i = 0; i < 100; i++) o["k" + i] = i; o.a = 5; return o },
  largeDeleted: () => { var o = {}; for (var i = 0; i < 100; i++) o["k" + i] = i; o.a = 5; delete o.a; return o },
  largeGetter: () => { var o = {}; for (var i = 0; i < 100; i++) o["k" + i] = i; Object.defineProperties(o, { a: { get() { return this === want } }, b: { set(v) {} } }); return o },
  largePrivate: () => { var o = new priv; for (var i = 0; i < 100; i++) o["k" + i] = i; o.a = 5; return o },
  privateName: () => { var o = new priv; o.a = 6; return o },
  array: () => { var o = [7, 8]; o.a = 9; return o },
  string: () => { var o = new String("str"); o.a = 10; return o },
  number: () => Object.assign(new Number(1), { a: 11 }),
  typed: () => { var o = new Uint8Array([3, 4, 5]); o.a = 12; return o },
  function: () => { var o = function name1(p, q) {}; o.a = 13; return o },
  arrow: () => (p) => p,
  bound: () => (function f2(p, q, r) {}).bind(null, 1),
  class: () => class C { static a = 14; static get b() { return this === want } },
  error: () => Object.assign(new RangeError("m"), { a: 15 }),
  date: () => Object.assign(new Date(0), { a: 16 }),
  map: () => Object.assign(new Map, { a: 17 }),
  regexp: () => /x/g,
  sloppyArgs: () => { var o = (function (p, q) { p = 20; return arguments })(18, 19); o.a = 21; return o },
  strictArgs: () => (function (p) { "use strict"; p = 1; return arguments })(22),
  proxy: () => new Proxy({ a: 23 }, { get(t, k, r) { return "trap " + String(k) + " " + (r === want) } }),
  proxyPlain: () => new Proxy({ a: 24, get b() { return this === want } }, {}),
};
var keys = ["", "a", "b", "c", "k7", "length", "name", "prototype", "caller", "constructor", "toString", "size", "0", "1", "2", "-0", "1.5", "4294967295", "#x", sym, Symbol.iterator, Symbol.toStringTag];
var ways = {
  self: o => o,
  above: o => Object.create(o),
  below: o => { Object.setPrototypeOf(o, { a: "up", b: "up", c: "up", get k7() { return this === want }, length: "up", name: "up", prototype: "up", caller: "up", 0: "up", 2: "up", "-0": "up", "1.5": "up", size: "up", [sym]: "up" }); return Object.create(o) },
};
var want;
function show(v) {
  if (typeof v === "function") return "function " + v.name;
  if (typeof v === "object" && v !== null) return "object " + Object.getOwnPropertyNames(v).join();
  return typeof v === "string" ? JSON.stringify(v) : String(v);
}
function read(get, m, w, k) {
  want = ways[w](makers[m]());
  try { return show(get(want, k)) } catch (e) { return e.name }
}
