// What TestClassLink extends: each of the parents, three times by one class
// expression, so that the second and third take the layouts the first made.
// Each class tells what its prototypes are, what reading the parent's did and
// in what order, and what an instance has. Then each is the new.target of a
// class and of one that extends it, three times: whose prototype the object has
// and what reading it did.
var log = [];
function named(f, p) { Object.defineProperty(f, "prototype", { value: p, writable: true }); return f }
var parents = {
  class: () => class P { constructor(a) { this.a = a } m() { return "m" } static s() { return "s" } },
  derived: () => class P extends class Q { constructor(a) { this.q = a } } { constructor(a) { super(a); this.a = a } },
  function: () => function P(a) { this.a = a },
  functionUsed: () => { function P(a) { this.a = a } P.prototype.m = 1; return P },
  functionReplaced: () => named(function P(a) { this.a = a }, { m: 2 }),
  prototypeNull: () => named(function P(a) { this.a = a }, null),
  prototypeNumber: () => named(function P() {}, 1),
  prototypeUndefined: () => named(function P() {}, undefined),
  bound: () => (class P { constructor(a) { this.a = a } }).bind(null),
  boundGiven: () => named((class P { constructor(a) { this.a = a } }).bind(null), { m: 3 }),
  boundGetter: () => Object.defineProperty((class P { constructor(a) { this.a = a } }).bind(null), "prototype", { get() { log.push("get " + (this === parent)); return { m: 4 } } }),
  boundThrows: () => Object.defineProperty((class P {}).bind(null), "prototype", { get() { log.push("throws"); throw new RangeError("no") } }),
  boundInherits: () => Object.setPrototypeOf((class P { constructor(a) { this.a = a } }).bind(null), { get prototype() { log.push("inherited " + (this === parent)); return { m: 5 } } }),
  proxy: () => new Proxy(class P { constructor(a) { this.a = a } }, { get(t, k, r) { log.push("trap " + String(k) + " " + (r === parent)); return Reflect.get(t, k, r) }, construct(t, a, n) { log.push("construct"); return Reflect.construct(t, a, n) } }),
  map: () => Map,
  array: () => Array,
  error: () => Error,
  object: () => Object,
  null: () => null,
  arrow: () => () => 1,
  method: () => ({ m() {} }).m,
  generator: () => function* P() {},
  number: () => 1,
  largeStatic: () => { class P { constructor(a) { this.a = a } } for (var i = 0; i < 100; i++) P["k" + i] = i; return P },
  staticPrototypeLike: () => class P { static name = 1; static length = 2; constructor(a) { this.a = a } },
};
var parent;
function link(n, p) {
  parent = p; log = [];
  var out = "", D;
  try {
    D = class extends p { constructor(a) { super(a); this.b = 1 } };
  } catch (e) { return (e.name + " " + log).trimEnd() }
  out += Object.getPrototypeOf(D) === (p === null ? Function.prototype : p);
  var proto = Object.getPrototypeOf(D.prototype);
  out += " " + (proto === null ? "null" : Object.getOwnPropertyNames(proto).slice(0, 4)) + " " + log; log = [];
  try {
    var o = new D(p === Array || p === Map ? undefined : 7);
    out += " " + Object.keys(o) + " " + (o instanceof D) + " " + (o.constructor === D) + " " + (Object.getPrototypeOf(o) === D.prototype);
  } catch (e) { out += " " + e.name }
  return (out + " " + log).trimEnd();
}
var Plain = class { constructor(a) { this.a = a } }, Derived = class extends Plain {};
function target(p) {
  parent = p; log = [];
  var out = "";
  for (var C of [Plain, Derived, Object, Map]) {
    try {
      var o = Reflect.construct(C, C === Map ? [] : [7], p), proto = Object.getPrototypeOf(o);
      var own = p === Proxy ? undefined : Object.getOwnPropertyDescriptor(p, "prototype");
      out += (own && own.value === proto ? "its own" : proto === C.prototype ? "the class's" : proto === Object.prototype ? "Object's" : Object.getOwnPropertyNames(proto).join()) + " " + Object.keys(o) + " ";
    } catch (e) { out += e.name + " " }
    out += "[" + log + "] "; log = [];
  }
  return out.trimEnd();
}
