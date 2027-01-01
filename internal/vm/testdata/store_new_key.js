// What TestStoreNewKey stores: every key to an object of each maker, itself,
// and to one and two objects made on it, fresh for each store, at a site that
// has met more layouts than it remembers, at one that has not, and by
// Reflect.set. Each store tells what came of it: whether it was done or what it
// threw, what a setter saw, how many keys of its own the object has and the
// key's attributes and value, and the prototype's where they changed; or a dot
// for a new property of the object, writable, enumerable and configurable.
var saw;
var priv = class { #x = 1; static has(o) { return #x in o } };
var sym = Symbol("s");
function big(n) { var o = {}; for (var i = 0; i < n; i++) o["k" + i] = i; return o }
var makers = {
  empty: () => ({}),
  none: () => Object.create(null),
  plain: () => ({ a: 1, b: 2 }),
  eight: () => big(8),
  nine: () => big(9),
  setter: () => ({ set a(v) { saw = [this === object, v] } }),
  getterOnly: () => ({ get a() { return 1 } }),
  readonly: () => Object.defineProperty({ b: 1 }, "a", { value: 1, configurable: true }),
  readonlyLast: () => Object.defineProperty({ b: 1, c: 2, d: 3 }, "a", { value: 1 }),
  deleted: () => { var o = { a: 1, b: 2, c: 3 }; delete o.a; return o },
  deletedReadonly: () => { var o = { b: 1 }; Object.defineProperty(o, "a", { value: 1, configurable: true }); o.c = 1; delete o.a; return o },
  deletedAgain: () => { var o = { a: 1, b: 2, c: 3 }; delete o.a; Object.defineProperty(o, "a", { value: 4 }); return o },
  large: () => big(100),
  largeSetter: () => Object.defineProperty(big(100), "a", { set(v) { saw = [this === object, v] } }),
  largeReadonly: () => Object.defineProperty(big(100), "a", { value: 1, configurable: true }),
  largeDeleted: () => { var o = Object.defineProperty(big(100), "a", { value: 1, configurable: true }); delete o.a; return o },
  privateName: () => new priv,
  frozen: () => Object.freeze({ b: 1 }),
  sealed: () => Object.seal({ a: 1 }),
  closed: () => Object.preventExtensions({ b: 1 }),
  indexFrozen: () => Object.freeze({ 0: 1 }),
  indexSetter: () => Object.defineProperty({}, "0", { set(v) { saw = [this === object, v] } }),
  array: () => [7, 8],
  arrayReadonly: () => Object.defineProperty([7, 8], "a", { value: 1 }),
  string: () => new String("str"),
  typed: () => new Uint8Array([3, 4, 5]),
  function: () => function f(p, q) { "use strict" },
  class: () => class C { static set a(v) { saw = [this === object, v] } },
  map: () => new Map,
  proxy: () => new Proxy({ a: 23 }, { set(t, k, v, r) { saw = ["trap", String(k), v, r === object]; return Reflect.set(t, k, v, r) } }),
  proxyPlain: () => new Proxy({ b: 24, set a(v) { saw = [this === object, v] } }, {}),
};
var keys = ["", "a", "b", "z", "k7", "length", "name", "prototype", "0", "-0", "4294967295", "__proto__", sym];
var ways = {
  self: o => o,
  on: o => Object.create(o),
  onTwo: o => { var p = Object.create(o); p.own = 1; return Object.create(p) },
  onMade: o => { var p = Object.create(o); Object.create(p); Object.create(p).x = 1; return Object.create(p) },
  grown: o => { var p = Object.create(o); for (var i = 0; i < 7; i++) p["g" + i] = i; return p },
  onOwn: o => Object.defineProperties(Object.create(o), { a: { value: 1 }, b: { set(v) { saw = [this === object, v] } }, z: { value: 2, configurable: true } }),
  closed: o => Object.preventExtensions(Object.create(o)),
  given: o => { var p = { b: 5 }; Object.setPrototypeOf(p, o); return p },
  classMade: o => { var B = class { constructor() { this.own = 1 } }; Object.setPrototypeOf(B.prototype, o); return new (class extends B {}) },
};
var object;
function show(o, k) {
  if (o === null) return "null";
  var d = Reflect.getOwnPropertyDescriptor(o, k);
  return Reflect.ownKeys(o).length + (d ? (d.writable ? "w" : "") + (d.enumerable ? "e" : "") + (d.configurable ? "c" : "") + (d.set ? "set" : d.get ? "get" : "=" + d.value) : "");
}
function store(put, m, w, k) {
  var base = makers[m](), had, before;
  object = ways[w](base);
  had = Reflect.ownKeys(object).length;
  before = show(base, k);
  saw = "";
  var did;
  try { did = String(put(object, k, "new")) } catch (e) { did = e.name }
  did += "|" + saw + "|" + show(object, k);
  if (object !== base && show(base, k) !== before) did += "|" + before + ">" + show(base, k);
  return did === "true||" + (had + 1) + "wec=new" ? "." : did;
}
