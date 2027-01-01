// What a built-in writes into a storage the collector has been through already, and
// whether it is there after the next collection (TestBuiltinsTellOfWhatTheyStore).
//
// Every case makes or changes something long: N elements, of which those from FROM on are
// made only after a collection of the young. So the storage is old by then, and only the
// built-in itself can have told of what it put there since. minor() is that collection; to
// a runtime it does nothing for, the same case gives the answer wanted.
"use strict";
// A short run has storages half as long, which is long enough for the heap to have cards
// of their parts, and not each remembered whole.
const N = short ? 1000 : 2000, FROM = N * 4 / 5;

// mk is an element: an object of its own with a string of its own.
const mk = (i) => ({ i, s: "s" + i });
// at is f with a collection before some of its late calls: two near the end, for a storage
// that grew since those before is young until it has been through two.
const at = (f) => {
  let calls = 0;
  return function (...args) {
    calls++;
    if (calls === N * 11 / 20 || calls === FROM || calls === N * 37 / 40 || calls === N * 19 / 20) minor();
    return f.apply(this, args);
  };
};
const aged = (v) => { minor(); minor(); return v; };
const each = (n, f) => { for (let i = 0; i < n; i++) f(i); };

// Receivers. list is all young; old is all old; mixed is old with its last fifth young, in
// whose place others were; named is one whose elements are made as they are read; tail is
// what comes young into an old one from outside.
const list = (n = N, f = mk) => { const a = []; each(n, (i) => a.push(f(i))); return a; };
const old = (n = N) => aged(list(n));
const mixed = (n = N) => { const a = old(n); each(n / 5, (i) => { a[n - 1 - i] = mk(n - 1 - i); }); return a; };
const tail = (n = 300) => list(n, (i) => mk(i + 5000));
const named = (n = N, o = []) => {
  const make = at((i) => mk(i));
  each(n, (i) => Object.defineProperty(o, i, { get() { return make(i); }, enumerable: true, configurable: true }));
  if (!Array.isArray(o)) o.length = n;
  return o;
};
const iter = (n = N, f = mk) => { const make = at(f); let i = 0; return { [Symbol.iterator]() { return this; }, next() { return i < n ? { value: make(i++), done: false } : { value: undefined, done: true }; } }; };
const gen = function* (n = N, f = mk) { const make = at(f); for (let i = 0; i < n; i++) yield make(i); };
const pairs = (n = N) => iter(n, (i) => ["k" + i, mk(i)]);
const mixedMap = () => { const m = aged(new Map(list(N, (i) => [mk(i), mk(i)]))); each(300, (i) => m.set("n" + i, mk(i))); return m; };
const mixedSet = () => { const s = aged(new Set(list())); each(300, (i) => s.add(mk(i))); return s; };
// object has N properties, its last fifth young.
const object = () => { const o = {}; each(N - 400, (i) => { o["k" + i] = mk(i); }); aged(o); each(400, (i) => { o["y" + i] = mk(i); }); return o; };
const getters = (n = N) => { const o = {}, make = at(mk); each(n, (i) => Object.defineProperty(o, "k" + i, { get: () => make(i), enumerable: true, configurable: true })); return o; };
const text = (n = N) => Array.from({ length: n }, (_, i) => "w" + i).join(" ");
const on = (v, f) => { f(v); return v; };
// down is an order in which the young come first, each comparison's answer an object's.
const down = (x, y) => y.i - x.i;

// A case is a function, or a list of them, that gives what is looked at afterwards. The
// first of a list is one in which a collection falls while the built-in fills what it gives,
// where there is one: a short run asks that one alone.
// A symbol's name follows its holder's with no dot.
const join = (prefix, k) => (k[0] === "[" ? prefix.replace(/\.$/, "") : prefix) + k;
const cases = {};
const of = (prefix, table) => { for (const k of Reflect.ownKeys(table)) cases[join(prefix, k)] = table[k]; };
const none = {};
const no = (reason, prefix, names) => { for (const k of names.split(" ")) none[join(prefix, k)] = reason; };

of("", {
  "Array": [() => Array(...iter()), () => new Array(...mixed())],
});
of("Array.", {
  from: [() => Array.from(iter()), () => Array.from(named(N, {})), () => Array.from(list(), at((x) => mk(x.i))), () => Array.from({ length: N }, at((_, i) => mk(i))), () => Array.from(mixedSet()), () => Array.from(mixedMap()), () => Array.from(gen()), () => Array.from(text())],
  fromAsync: [() => Array.fromAsync(iter()), () => Array.fromAsync(named(N, {})), () => Array.fromAsync(list(), at((x) => mk(x.i)))],
  of: () => Array.of(...iter()),
});
of("Array.prototype.", {
  at: () => mixed().at(-1),
  concat: [() => named().concat(tail()), () => mixed().concat(tail(), mk(1), tail()), () => [].concat(...list(N, (i) => [mk(i)]), named())],
  copyWithin: [() => mixed().copyWithin(0, N * 3 / 4), () => mixed().copyWithin(1000, 1700, 1900), () => on(old(), (a) => { a[1] = mk(7); a.copyWithin(1200, 0, 10); })],
  entries: () => [...mixed().entries()],
  every: () => on([], (out) => mixed().every(at((x) => out.push(mk(x.i))))),
  fill: [() => old().fill(mk(3)), () => old().fill(mk(4), 700, 900), () => on(old(), (a) => { a.length = 5000; a.fill(mk(5), 3000); })],
  filter: [() => named().filter((x) => x.i % 7), () => list().filter(at((x) => x.i % 7)), () => mixed().filter(at(() => true))],
  find: () => mixed().find((x) => x.i === N - 1),
  findIndex: () => [mk(1), mixed().findIndex((x) => x.i === N - 1)],
  findLast: () => mixed().findLast((x) => x.i === N - 1),
  findLastIndex: () => [mk(1), mixed().findLastIndex((x) => x.i === 5)],
  flat: [() => named().flat(), () => list(N, (i) => i % 3 ? mk(i) : [mk(i), [mk(i + 1)]]).flat(), () => [old(900), named(), tail()].flat(2)],
  flatMap: [() => list().flatMap(at((x) => [x, mk(x.i)])), () => list().flatMap(at((x) => mk(x.i))), () => named().flatMap((x) => x)],
  forEach: () => on([], (out) => mixed().forEach(at((x) => out.push(mk(x.i))))),
  includes: () => { const a = mixed(); return [a, a.includes(a[N - 1])]; },
  indexOf: () => { const a = mixed(); return [a, a.indexOf(a[N - 1])]; },
  join: () => { const l = list(N, (i) => ({ toString: () => "j" + i })); return [l.join(), named().join().length]; },
  keys: () => [...mixed().keys()],
  lastIndexOf: () => { const a = mixed(); return [a, a.lastIndexOf(a[3])]; },
  map: [() => list().map(at((x) => mk(x.i))), () => named().map((x) => x), () => list().map(at((x) => x.s + "!")), () => list().map(at((x) => 2n ** 70n + BigInt(x.i)))],
  pop: () => on(mixed(), (a) => each(200, () => a.pop())),
  push: [() => on(old(), (a) => each(900, (i) => a.push(mk(i)))), () => on(old(), (a) => a.push(...tail(900))), () => on([], (a) => each(N, at((i) => a.push(mk(i), mk(i + 1)))))],
  reduce: () => list().reduce(at((out, x) => { out.push(mk(x.i)); return out; }), []),
  reduceRight: () => list().reduceRight(at((out, x) => { out.push(mk(x.i)); return out; }), []),
  reverse: [() => mixed().reverse(), () => on(mixed(), (a) => { delete a[1]; a.reverse(); })],
  shift: [() => on(mixed(), (a) => each(200, () => a.shift())), () => on(mixed(), (a) => each(N - 300, (i) => { a.shift(); if (i % 9 === 0) a.push(mk(i)); }))],
  slice: [() => named().slice(1), () => mixed().slice(), () => mixed().slice(5), () => mixed().slice(-390)],
  some: () => on([], (out) => mixed().some(at((x) => { out.push(mk(x.i)); }))),
  sort: [() => mixed().sort(down), () => mixed().sort((x, y) => { const d = [y.i - x.i]; return d[0]; }), () => mixed().sort(at(down)), () => on(list(N, (i) => ({ i, toString: () => String(9000 - i) })), (a) => { aged(a); a[N - 1] = { i: -1, toString: () => "0" }; a.sort(); })],
  splice: [() => on(mixed(), (a) => a.splice(10, 5)), () => on(mixed(), (a) => a.splice(10, 5, ...tail())), () => on(old(), (a) => a.splice(700, 300, ...tail())), () => mixed().splice(3, N - 10), () => on(mixed(), (a) => a.splice(1, N - 300))],
  toLocaleString: () => list(N, (i) => ({ toLocaleString: at(() => "l" + i) })).toLocaleString(),
  toReversed: [() => named().toReversed(), () => mixed().toReversed()],
  toSorted: [() => named().toSorted(down), () => mixed().toSorted(down), () => named().toSorted(), () => named().toSorted(at(down)), () => named().toSorted((x, y) => { const d = [y.i - x.i]; return d[0]; })],
  toSpliced: [() => named().toSpliced(1, 2, mk(9)), () => mixed().toSpliced(10, 5, ...tail()), () => named().toSpliced(1900, 2, ...tail())],
  toString: () => list(N, (i) => ({ toString: at(() => "t" + i) })).toString(),
  unshift: [() => on(mixed(), (a) => a.unshift(...tail())), () => on(mixed(), (a) => each(300, (i) => a.unshift(mk(i))))],
  values: () => [...mixed().values()],
  with: [() => named().with(3, mk(-3)), () => mixed().with(3, mk(-3))],
});
no("gives a word of its receiver, and makes and writes nothing", "", "Array.isArray Array[Symbol.species]");

const floats = (T = Float64Array) => T.from({ length: N }, (_, i) => i);
const bigs = () => BigInt64Array.from({ length: N }, (_, i) => 2n ** 62n + BigInt(i));
of("TypedArray.", {
  from: () => [Float64Array.from(iter(N, (i) => ({ valueOf: () => i }))), BigInt64Array.from(iter(N, (i) => 2n ** 62n + BigInt(i)))],
  of: () => Float64Array.of(...iter(N, (i) => ({ valueOf: () => i }))),
});
of("TypedArray.prototype.", {
  entries: () => [...bigs().entries()],
  every: () => on([], (out) => bigs().every(at((x) => out.push(x, mk(1))))),
  filter: () => bigs().filter(at(() => mk(1))),
  forEach: () => on([], (out) => bigs().forEach(at((x) => out.push(x, mk(1))))),
  keys: () => [...bigs().keys()],
  map: () => bigs().map(at((x) => x + 1n)),
  reduce: () => bigs().reduce(at((out, x) => { out.push(x, mk(1)); return out; }), []),
  reduceRight: () => bigs().reduceRight(at((out, x) => { out.push(x, mk(1)); return out; }), []),
  set: () => on(new Float64Array(N), (t) => t.set(list(N, (i) => ({ valueOf: at(() => i) })))),
  some: () => on([], (out) => bigs().some(at((x) => { out.push(x, mk(1)); }))),
  sort: () => bigs().sort(at((x, y) => x < y ? 1 : -1)),
  toLocaleString: () => bigs().toLocaleString(),
  toSorted: () => bigs().toSorted(at((x, y) => x < y ? 1 : -1)),
  values: () => [...bigs().values()],
});
no("a typed array's storage has no references, and no script runs while this fills one", "TypedArray.prototype.", "at copyWithin fill find findIndex findLast findLastIndex includes indexOf join lastIndexOf reverse slice subarray toReversed with buffer byteLength byteOffset length [Symbol.toStringTag]");
no("gives a word of its receiver, and makes and writes nothing", "", "TypedArray[Symbol.species] TypedArray");

of("", { Map: [() => new Map(iter(N, (i) => [mk(i), mk(-i)])), () => new Map(mixedMap()), () => new Map(named(N, []).map((x) => [x, mk(x.i)]))], Set: [() => new Set(iter()), () => new Set(mixed()), () => new Set(named()), () => new Set(mixedSet())] });
of("Map.", { groupBy: [() => Map.groupBy(list(), at((x) => x.i % 3)), () => Map.groupBy(iter(), (x) => x), () => Map.groupBy(gen(), (x) => "g" + x.i % 700)] });
of("Map.prototype.", {
  clear: () => on(mixedMap(), (m) => { m.clear(); each(N, at((i) => m.set(mk(i), mk(i)))); }),
  delete: () => on(mixedMap(), (m) => { let c = 0; for (const k of [...m.keys()]) if (c++ % 2) m.delete(k); each(900, (i) => m.set(mk(i), mk(i))); }),
  entries: () => [...mixedMap().entries()],
  forEach: () => on([], (out) => mixedMap().forEach(at((v, k) => out.push([k, v, mk(1)])))),
  get: () => { const m = mixedMap(); return [m.get("n299"), m]; },
  getOrInsert: () => on(mixedMap(), (m) => each(N, at((i) => m.getOrInsert(i % 2 ? mk(i) : "o" + i, mk(i))))),
  getOrInsertComputed: () => on(mixedMap(), (m) => each(N, (i) => m.getOrInsertComputed("o" + i, at(() => mk(i))))),
  has: () => { const m = mixedMap(); return [m, m.has("n299")]; },
  keys: () => [...mixedMap().keys()],
  set: [() => on(mixedMap(), (m) => { for (const k of [...m.keys()]) m.set(k, mk(1)); }), () => on(new Map(), (m) => each(N, at((i) => m.set(mk(i), mk(i)))))],
  values: () => [...mixedMap().values()],
});
of("Set.prototype.", {
  add: [() => on(aged(new Set(old())), (s) => each(900, (i) => s.add(mk(i)))), () => on(new Set(), (s) => each(N, at((i) => s.add(i % 2 ? mk(i) : "a" + i))))],
  clear: () => on(mixedSet(), (s) => { s.clear(); each(N, at((i) => s.add(mk(i)))); }),
  delete: () => on(mixedSet(), (s) => { let c = 0; for (const k of [...s]) if (c++ % 2) s.delete(k); each(900, (i) => s.add(mk(i))); }),
  difference: [() => mixedSet().difference(new Set([1])), () => mixedSet().difference({ size: 9, has: at(() => false), keys: () => iter(9) })],
  entries: () => [...mixedSet().entries()],
  forEach: () => on([], (out) => mixedSet().forEach(at((x) => out.push(x, mk(1))))),
  has: () => { const s = mixedSet(), x = mk(1); s.add(x); return [s, s.has(x)]; },
  intersection: [() => { const s = mixedSet(); return s.intersection(new Set(s)); }, () => mixedSet().intersection({ size: 1e9, has: at(() => true), keys: () => iter(1) })],
  symmetricDifference: [() => mixedSet().symmetricDifference({ size: N, has: () => false, keys: () => iter() }), () => mixedSet().symmetricDifference(new Set(tail()))],
  union: [() => mixedSet().union({ size: N, has: () => false, keys: () => iter() }), () => mixedSet().union(new Set(tail()))],
  values: () => [...mixedSet().values()],
});
no("gives a word of its receiver, and makes and writes nothing", "", "Map[Symbol.species] Map.prototype.size Set[Symbol.species] Set.prototype.size Set.prototype.isDisjointFrom Set.prototype.isSubsetOf Set.prototype.isSupersetOf");

// A weak collection keeps the values of the keys there are; what it has is asked by them.
const weak = (fill) => { const keys = old(), m = aged(new WeakMap()); fill(m, keys); minor(); minor(); return keys.map((k) => m.get(k)); };
of("", { WeakMap: () => { const keys = old(), m = new WeakMap(keys.values().map(at((k) => [k, mk(k.i)]))); minor(); return keys.map((k) => m.get(k)); }, WeakSet: () => { const keys = list(), s = new WeakSet(keys.values().map(at((k) => k))); minor(); return keys.map((k) => s.has(k)); } });
of("WeakMap.prototype.", {
  delete: () => weak((m, keys) => { for (const k of keys) m.set(k, mk(k.i)); minor(); for (const k of keys) if (k.i % 2) m.delete(k); for (const k of keys) if (k.i % 3 === 0) m.set(k, mk(-k.i)); }),
  get: () => weak((m, keys) => { for (const k of keys) m.set(k, mk(k.i)); m.get(keys[0]); }),
  getOrInsert: () => weak((m, keys) => keys.forEach(at((k) => m.getOrInsert(k, mk(k.i))))),
  getOrInsertComputed: () => weak((m, keys) => keys.forEach((k) => m.getOrInsertComputed(k, at(() => mk(k.i))))),
  set: () => weak((m, keys) => keys.forEach(at((k) => m.set(k, mk(k.i))))),
});
of("WeakSet.prototype.", {
  add: () => { const s = aged(new WeakSet()), keys = list(); keys.forEach(at((k) => s.add(k))); minor(); return keys.map((k) => s.has(k)); },
  delete: () => { const s = aged(new WeakSet()), keys = list(); keys.forEach(at((k) => { s.add(k); if (k.i % 2) s.delete(k); })); minor(); return keys.map((k) => s.has(k)); },
});
no("gives a word of its receiver, and makes and writes nothing", "", "WeakMap.prototype.has WeakSet.prototype.has");

of("String.prototype.", {
  match: [() => text().match(/w(\d+)/g), () => text().match(/(w1)(w)?.*/)],
  matchAll: () => [...text().matchAll(/w(?<d>\d+)/g)],
  replace: () => on([], (out) => text().replace(/w(\d+)/g, at((m, d) => { out.push([m, d, mk(1)]); return d; }))),
  replaceAll: () => on([], (out) => out.push(text().replaceAll("w", at(() => { out.push(mk(1)); return "x"; })))),
  split: [() => text().split(" "), () => text().split(""), () => text().split(/( )/), () => text().split({ [Symbol.split]: (s) => named().concat(s) })],
  "[Symbol.iterator]": () => [...text()],
});
of("String.", { raw: () => String.raw({ raw: named(N, {}) }, ...list()).length, fromCharCode: () => String.fromCharCode(...list(N, (i) => ({ valueOf: at(() => 65 + i % 26) }))) });
no("gives a string, a number or a boolean, of strings and numbers", "String.", "fromCodePoint " + "anchor at big blink bold charAt charCodeAt codePointAt concat endsWith fontcolor fontsize fixed includes indexOf isWellFormed italics lastIndexOf link localeCompare normalize padEnd padStart repeat search slice small strike sub substr substring sup startsWith toString toWellFormed trim trimStart trimEnd toLocaleLowerCase toLocaleUpperCase toLowerCase toUpperCase valueOf".replace(/(^| )/g, "$1prototype."));
no("gives a string, a number or a boolean, of strings and numbers", "", "String");

// slow is an expression whose exec is the script's own, so that what it gives is made between calls.
const slow = (re) => { const exec = at(RegExp.prototype.exec); re.exec = function (s) { return exec.call(this, s); }; return re; };
of("RegExp.prototype.", {
  exec: () => on([], (out) => { const re = /w(\d)(\d*)/g, s = text(), exec = at(() => re.exec(s)); for (let m; (m = exec());) out.push(m); }),
  "[Symbol.match]": () => slow(/w\d+/g)[Symbol.match](text()),
  "[Symbol.matchAll]": () => [...slow(/w(\d+)/g)[Symbol.matchAll](text()).map(at((m) => m))],
  "[Symbol.replace]": () => on([], (out) => slow(/w(\d+)/g)[Symbol.replace](text(), (m, d) => { out.push([m, d]); return d; })),
  "[Symbol.split]": [() => slow(/( )/)[Symbol.split](text()), () => / /[Symbol.split](text())],
});
no("gives a string, a number, a boolean or its receiver", "RegExp.prototype.", "compile test toString [Symbol.search] dotAll flags global hasIndices ignoreCase multiline source sticky unicode unicodeSets");
no("gives a string, a number, a boolean or its receiver", "RegExp", " .escape [Symbol.species] .input .$_ .lastMatch .$& .lastParen .$+ .leftContext .$` .rightContext .$' .$1 .$2 .$3 .$4 .$5 .$6 .$7 .$8 .$9");

const json = () => "[" + list(N, (i) => `{"i":${i},"s":"s${i}"}`).join() + "]";
of("JSON.", {
  parse: [() => JSON.parse(json()), () => JSON.parse(json(), at((_, v) => v)), () => JSON.parse(json(), at((_, v) => typeof v === "object" && !Array.isArray(v) ? mk(v.i) : v)), () => JSON.parse("{" + list(N, (i) => `"k${i}":[${i},"x${i}"]`).join() + "}", at((_, v) => v))],
  stringify: () => [JSON.stringify(named()), JSON.stringify(list(), at((_, v) => v)), JSON.stringify(list(N, (i) => ({ toJSON: at(() => mk(i)) })))],
  rawJSON: () => list(N, at((i) => JSON.rawJSON("1" + i))).map((x) => x.rawJSON),
});
no("gives a word of its argument, and makes and writes nothing", "JSON.", "isRawJSON");

const descriptors = (o = {}) => { const make = at(mk); each(N, (i) => Object.defineProperty(o, "k" + i, { get: () => ({ value: make(i), enumerable: true, writable: true, configurable: true }), enumerable: true })); return o; };
const arrayDescriptors = () => { const o = {}, make = at(mk); each(N, (i) => Object.defineProperty(o, i, { get: () => ({ value: make(i), enumerable: true, writable: true, configurable: true }), enumerable: true })); return o; };
of("Object.", {
  assign: [() => Object.assign({}, getters()), () => Object.assign(object(), object()), () => Object.assign([], named()), () => Object.assign(old(), { 3: mk(1), 1999: mk(2) })],
  create: () => Object.create(null, descriptors()),
  defineProperties: [() => Object.defineProperties({}, descriptors()), () => Object.defineProperties([], arrayDescriptors()), () => Object.defineProperties(old(), arrayDescriptors())],
  defineProperty: [() => on(object(), (o) => each(N, (i) => Object.defineProperty(o, "k" + i, { value: mk(i) }))), () => on(old(), (a) => each(N, (i) => Object.defineProperty(a, i, { value: mk(i) }))), () => on(aged({}), (o) => each(N, at((i) => Object.defineProperty(o, "d" + i, { value: mk(i), enumerable: true }))))],
  entries: [() => Object.entries(getters()), () => Object.entries(object()), () => Object.entries(mixed())],
  freeze: () => Object.freeze(object()),
  fromEntries: [() => Object.fromEntries(pairs()), () => Object.fromEntries(mixedMap()), () => Object.fromEntries(list(N, (i) => [i, mk(i)]))],
  getOwnPropertyDescriptor: () => Object.getOwnPropertyDescriptor(object(), "y399"),
  getOwnPropertyDescriptors: [() => Object.getOwnPropertyDescriptors(object()), () => Object.getOwnPropertyDescriptors(new Proxy(object(), { getOwnPropertyDescriptor: at(Reflect.getOwnPropertyDescriptor) }))],
  getOwnPropertyNames: () => Object.getOwnPropertyNames(object()),
  getOwnPropertySymbols: () => Object.getOwnPropertySymbols(on({}, (o) => each(N, at((i) => { o[Symbol("y" + i)] = i; })))).map(String),
  groupBy: [() => Object.groupBy(list(), at((x) => x.i % 3)), () => Object.groupBy(iter(), (x) => "g" + x.i % 700), () => Object.groupBy(gen(), (x) => "g")],
  keys: () => Object.keys(object()),
  preventExtensions: () => Object.preventExtensions(object()),
  seal: () => Object.seal(object()),
  setPrototypeOf: () => on(object(), (o) => { Object.setPrototypeOf(o, null); each(900, (i) => { o["p" + i] = mk(i); }); }),
  values: [() => Object.values(getters()), () => Object.values(object()), () => Object.values(mixed())],
});
no("gives a word of its argument, and makes and writes nothing", "Object", " .getPrototypeOf .hasOwn .is .isExtensible .isFrozen .isSealed");
of("Reflect.", {
  apply: () => Reflect.apply(Array.of, null, named(N, {})),
  construct: () => Reflect.construct(Array, named(N, {})),
  defineProperty: () => on(old(), (a) => each(N, (i) => Reflect.defineProperty(a, i, { value: mk(i) }))),
  deleteProperty: () => on(object(), (o) => { each(800, (i) => Reflect.deleteProperty(o, "k" + 2 * i)); each(800, (i) => { o["r" + i] = mk(i); }); }),
  getOwnPropertyDescriptor: () => Reflect.getOwnPropertyDescriptor(mixed(), N - 1),
  ownKeys: () => Reflect.ownKeys(new Proxy({}, { ownKeys: () => named(N, []).map((x) => x.s) })),
  set: [() => on(old(), (a) => each(N, (i) => Reflect.set(a, i, mk(i)))), () => on(aged(object()), (o) => each(N, (i) => Reflect.set(o, "k" + i, mk(i))))],
});
no("gives what was there, or a boolean, and makes and writes nothing", "Reflect.", "get getPrototypeOf has isExtensible preventExtensions setPrototypeOf");

// next of an iterator that is told what to give.
of("Iterator.", {
  concat: () => [...Iterator.concat(iter(), list(5), gen())],
  from: () => [...Iterator.from({ next: ((it) => () => it.next())(iter()) })],
  zip: () => [...Iterator.zip([iter(), list()])],
  zipKeyed: () => [...Iterator.zipKeyed({ a: iter(), b: list() })],
});
of("Iterator.prototype.", {
  chunks: [() => [...gen().chunks(3)], () => [...gen().chunks(N)]],
  drop: () => [...gen().drop(2)],
  every: () => on([], (out) => gen().every((x) => out.push(mk(x.i)))),
  filter: () => [...gen().filter((x) => x.i % 7)],
  find: () => gen().find((x) => x.i === N - 1),
  flatMap: () => [...gen().flatMap((x) => [x, mk(x.i)])],
  forEach: () => on([], (out) => gen().forEach((x) => out.push(x))),
  join: () => gen(N, (i) => "j" + i).join(),
  map: () => [...gen().map((x) => mk(x.i))],
  reduce: () => gen().reduce((out, x) => { out.push(x); return out; }, []),
  some: () => on([], (out) => gen().some((x) => { out.push(x); })),
  take: () => [...gen().take(N - 1)],
  toArray: [() => gen().toArray(), () => mixed().values().toArray(), () => mixedSet().values().toArray()],
  windows: () => [...gen(900).windows(3), ...gen(1700).windows(1650)],
});
no("gives a boolean, a string or its receiver", "Iterator", " .prototype.includes .prototype[Symbol.iterator] .prototype[Symbol.toStringTag] .prototype[Symbol.dispose]");

// What a promise's built-ins gather comes later, one job each.
const later = (n = N) => { const make = at(mk); return list(n, (i) => Promise.resolve(i).then(() => make(i))); };
const failing = () => later().map((p) => p.then((x) => { throw x; }));
const keyed = () => Object.fromEntries(later().map((p, i) => ["k" + i, p]));
of("Promise.", {
  all: [() => Promise.all(later()), () => Promise.all(iter(N, (i) => Promise.resolve(mk(i))))],
  allSettled: () => Promise.allSettled([...later(), ...failing()]),
  allKeyed: () => Promise.allKeyed(keyed()),
  allSettledKeyed: () => Promise.allSettledKeyed(keyed()),
  any: () => Promise.any(failing()).catch((e) => e.errors),
  race: () => Promise.race(later()),
});
of("Promise.prototype.", {
  catch: () => { const p = Promise.reject(mk(0)), out = aged([]); each(N, at((i) => p.catch((x) => { out.push(x, mk(i)); }))); return p.catch(() => out); },
  finally: () => { const p = aged(new Promise((ok) => queue(() => ok(mk(0))))), out = []; each(N, at((i) => p.finally(() => { out.push(mk(i)); }))); return p.then(() => out); },
  then: () => { let ok; const p = aged(new Promise((f) => { ok = f; })), out = []; each(N, at((i) => p.then((x) => { out.push(x, mk(i)); }))); ok(mk(0)); return p.then(() => out); },
});
const queue = (f) => Promise.resolve().then(f);
no("gives one promise, which has one value", "Promise", " .resolve .reject .withResolvers .try [Symbol.species]");

of("Function.prototype.", {
  apply: [() => Array.of.apply(null, named(N, {})), () => (function () { return [...arguments]; }).apply(null, mixed())],
  bind: () => Array.of.bind(null, ...iter())(mk(1), ...tail()),
  call: () => Array.of.call(Array, ...iter()),
});
no("gives a boolean, a string or what was there", "Function", " .prototype.toString .prototype[Symbol.hasInstance] .prototype.arguments .prototype.caller");

// What a stack of resources has is asked by letting it dispose of them.
const disposed = (S, add) => { const out = [], s = new S(); each(N, at((i) => add(s, i, out))); minor(); const moved = s.move(); each(300, (i) => add(moved, i, out)); minor(); const end = moved.disposeAsync ? moved.disposeAsync() : moved.dispose(); return end ? end.then(() => out) : out; };
for (const [name, S, key] of [["DisposableStack", DisposableStack, Symbol.dispose], ["AsyncDisposableStack", AsyncDisposableStack, Symbol.asyncDispose]]) {
  const use = () => disposed(S, (s, i, out) => s.use({ i, [key]() { out.push(mk(this.i)); } }));
  of(name + ".prototype.", {
    adopt: () => disposed(S, (s, i, out) => s.adopt(mk(i), (x) => { out.push(x); })),
    defer: () => disposed(S, (s, i, out) => { const x = mk(i); s.defer(() => { out.push(x); }); }),
    use, move: use, [key === Symbol.dispose ? "dispose" : "disposeAsync"]: use,
  });
  no("gives an empty stack, or a boolean", name, " .prototype.disposed");
}
of("FinalizationRegistry.prototype.", {
  register: () => on(new FinalizationRegistry(() => {}), (f) => each(N, at((i) => f.register(mk(i), mk(-i), mk(1))))) && mk(1),
  unregister: () => { const f = new FinalizationRegistry(() => {}), keys = list(); keys.forEach(at((k) => f.register(mk(1), mk(-1), k))); minor(); return keys.map((k) => f.unregister(k)); },
});
no("keeps nothing", "FinalizationRegistry", "");

// The language's own ways to fill something.
const code = (src) => (0, eval)(src);
of("language: ", {
  "a literal of elements": () => on([], (out) => { const e = at(mk); out.push(code("(e) => [" + list(N, (i) => "e(" + i + ")").join() + "]")(e)); }),
  "a literal of properties": () => code("(e) => ({" + list(N, (i) => "k" + i + ":e(" + i + ")").join() + "})")(at(mk)),
  "an element given": [() => on(old(), (a) => each(N, (i) => { a[i] = mk(i); })), () => on([], (a) => each(N, at((i) => { a[i] = mk(i); }))), () => on([], (a) => { a[5000] = 1; each(N, at((i) => { a[i * 2] = mk(i); })); })],
  "a property given": [() => on(object(), (o) => each(N, (i) => { o["k" + i] = mk(i); })), () => on({}, (o) => each(N, at((i) => { o["k" + i] = mk(i); })))],
  "a length given": () => on(mixed(), (a) => { a.length = 700; each(900, (i) => a.push(mk(i))); }),
  "spread": [() => [...iter()], () => [mk(1), ...mixed(), ...gen(), ...tail()], () => [...mixedMap(), ...mixedSet()]],
  "spread in a call": () => ((...rest) => rest)(...iter(), ...mixed(), mk(1)),
  "spread of properties": [() => ({ ...getters() }), () => ({ a: mk(1), ...object(), ...mixed() })],
  "rest": [() => { const [a, ...rest] = iter(); return [a, rest]; }, () => { const [, , ...rest] = mixed(); return rest; }],
  "rest of properties": [() => { const { k1, ...rest } = getters(); return [k1, rest]; }, () => { const { k1, ...rest } = object(); return [k1, rest]; }],
  "arguments": [() => (function () { const a = arguments; minor(); for (let i = 0; i < a.length; i++) a[i] = mk(i); return a; })(...list()), () => (function () { const a = arguments; minor(); a[1999] = mk(-1); a[3] = mk(-2); return [...a]; })(...mixed())],
  "a tagged template": () => on([], (out) => { const tag = (s, ...v) => { out.push(...v, s.length); }; code("(tag, e) => tag`" + list(N, (i) => "a${e(" + i + ")}").join("") + "`")(tag, at(mk)); }),
  "a generator's variables": () => { const make = at(mk), g = list(N, (i) => (function* () { const a = make(i); yield 1; const b = make(-i); yield [a, b]; })()); minor(); g.forEach((x) => x.next()); minor(); return g.map((x) => x.next().value); },
  "closures' variables": () => { const f = []; for (let i = 0; i < N; i++) { let v = mk(i); f.push((w) => w ? (v = w) : v); } minor(); f.forEach((g) => g(mk(g().i + 1))); minor(); return f.map((g) => g()); },
  "private fields": () => { class C { #a = 1; #b; static set(c, v) { c.#a = v; c.#b = [v]; } static get(c) { return [c.#a, c.#b]; } } const l = aged(list(N, () => new C())); l.forEach((c, i) => C.set(c, mk(i))); minor(); return l.map(C.get); },
});
of("", { structuredClone: [() => structuredClone(mixed()), () => structuredClone(named()), () => structuredClone(mixedMap()), () => structuredClone(mixedSet()), () => structuredClone(getters())] });

// unlisted are the functions of the realm among these holders' that have no case and no
// reason, and the names of both that the realm has not.
const TypedArray = Object.getPrototypeOf(Uint8Array);
const unlisted = () => {
  const have = new Set(), same = new Map(), missing = [];
  const walk = (o, prefix) => {
    for (const k of Reflect.ownKeys(o)) {
      if (k === "constructor" || k === "prototype") continue;
      const d = Object.getOwnPropertyDescriptor(o, k), name = prefix + (typeof k === "symbol" ? "[" + k.description + "]" : "." + k);
      for (const f of [d.value, d.get, d.set]) {
        if (typeof f !== "function") continue;
        have.add(name);
        if (name in cases || name in none) same.set(f, name);
        else if (!same.has(f)) missing.push([name, f]);
      }
    }
  };
  const holders = { Array, TypedArray, Map, Set, WeakMap, WeakSet, String, RegExp, JSON, Object, Reflect, Iterator, Promise, Function, DisposableStack, AsyncDisposableStack, FinalizationRegistry };
  for (const name in holders) {
    have.add(name);
    if (typeof holders[name] === "function" && !(name in cases) && !(name in none)) missing.push([name]);
    walk(holders[name], name);
    if (holders[name].prototype && name !== "Object") walk(holders[name].prototype, name + ".prototype");
  }
  // Another name of a function that has one of these is that function.
  const out = missing.filter(([, f]) => !same.has(f)).map(([name]) => "no case for " + name);
  for (const name of [...Object.keys(cases), ...Object.keys(none)]) if (!have.has(name) && !name.startsWith("language: ") && name !== "structuredClone") out.push("no built-in " + name);
  for (const name in none) if (name in cases) out.push("both a case and a reason: " + name);
  return out.join("\n");
};

// shown is all there is to read of v. Of every case it takes longer than the built-in does,
// so that it goes by loops and calls nothing back.
const shown = (v) => {
  const seen = new Map();
  const show = (v) => {
    switch (typeof v) {
      case "string": return JSON.stringify(v);
      case "bigint": return v + "n";
      case "symbol": case "function": return typeof v;
      case "object": if (v !== null) break;
      default: return Object.is(v, -0) ? "-0" : String(v);
    }
    if (seen.has(v)) return "#" + seen.get(v);
    seen.set(v, seen.size);
    let out;
    if (v instanceof Map) {
      out = "Map(";
      for (const [k, x] of v) out += show(k) + "=>" + show(x) + ",";
    } else if (v instanceof Set) {
      out = "Set(";
      for (const x of v) out += show(x) + ",";
    } else {
      out = Array.isArray(v) ? "[" : "{";
      for (const k of Reflect.ownKeys(v)) if (k !== "callee") out += (typeof k === "symbol" ? String(k) : k) + ":" + show(v[k]) + ",";
    }
    return out + "}";
  };
  return show(v);
};

// names is every case's, a built-in's second one with its number.
const table = new Map();
for (const name in cases) [cases[name]].flat().forEach((f, i) => table.set(i ? name + " " + (i + 1) : name, f));
const names = () => [...table.keys()].filter((name) => !short || !/ \d+$/.test(name)).join("\n");

// start begins the case; once its jobs have run, finish collects, makes others in the place
// of whatever was let go, collects, and gives all of what the case gave.
let result, failed;
const start = (name) => { result = failed = undefined; Promise.resolve().then(table.get(name)).then((v) => { result = v; }, (e) => { failed = e; }); };
const finish = () => {
  minor();
  const others = list(3 * N, (i) => ({ i: -7, s: "other" + i }));
  minor();
  if (failed !== undefined) throw failed;
  return shown(result) + others.length;
};
