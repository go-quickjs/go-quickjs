// Every method of Array.prototype that takes its receiver for an array-like, come to on
// each primitive in every way that a built-in is called: a line for each way, which says
// of how many calls the result or the error, and what was read, were those of a call by
// apply with the same arguments.
(function () {
  const show = (v) => v === null ? "null" : typeof v === "string" ? JSON.stringify(v)
    : typeof v === "object" ? Object.prototype.toString.call(v).slice(8, -1) + (Array.isArray(v) ? "[" + Array.from(v, show) + "]" : ":" + String(v.length)) : String(v);
  const log = [];
  const told = (f) => {
    log.length = 0;
    let s;
    try { s = show(f()) } catch (e) { s = "!" + e.name + ": " + e.message }
    return s + " | " + log.join(" ");
  };
  const none = ["concat", "keys", "values", "entries", "toString", "constructor", "length"];
  const names = Object.getOwnPropertyNames(Array.prototype).filter((n) => !none.includes(n)).sort();
  const cb = function () {
    log.push("call:" + Array.from(arguments, (x) => typeof x === "object" && x !== null ? typeof x : show(x)));
    if (globalThis.collect) collect();
    return true;
  };
  const first = (n) => n === "sort" || n === "toSorted" ? undefined : ["at", "copyWithin", "fill", "flat", "indexOf", "includes", "join", "lastIndexOf", "push",
    "slice", "splice", "toSpliced", "unshift", "with"].includes(n) ? 1 : cb;
  const ways = {
    // The arguments that the way gives, and the call.
    "a callback of map, as its this": [(a) => [a, 0, [a]], (m, v, a) => [a].map(m, v)[0]],
    "a callback of Array.from": [(a) => [a, 0], (m, v, a) => Array.from([a], m, v)[0]],
    "a callback of a Map's forEach": [(a) => [1, a, new Map([[a, 1]])], (m, v, a) => { let r; new Map([[a, 1]]).forEach(function (...args) { r = Reflect.apply(m, this, args) }, v); return r }],
    "bound": [(a) => [a, 1], (m, v, a) => m.bind(v, a)(1)],
    "bound, a callback": [(a) => [a, 0, [a]], (m, v, a) => [a].map(m.bind(v))[0]],
    "bound, of a replace": [() => ["x", 1, "axb"], (m, v) => "axb".replace("x", m.bind(v)), (r) => "a" + String(r) + "b"],
    "Reflect.apply": [(a) => [a, 1], (m, v, a) => Reflect.apply(m, v, [a, 1])],
    "call, by call": [(a) => [a, 1], (m, v, a) => Function.prototype.call.call(m, v, a, 1)],
    "a getter": [() => [], (m, v) => { const P = Object.getPrototypeOf(v); Object.defineProperty(P, "got", { configurable: true, get: m }); try { return v.got } finally { delete P.got } }],
    "a setter": [(a) => [a], (m, v, a) => { const P = Object.getPrototypeOf(v); Object.defineProperty(P, "put", { configurable: true, set: m }); try { v.put = a } finally { delete P.put } }, () => undefined],
    "a proxy's target": [(a) => [a, 1], (m, v, a) => Reflect.apply(new Proxy(m, {}), v, [a, 1])],
    "Go": [(a) => [a, 1], (m, v, a) => goCalls(m, v, a, 1)],
  };
  const out = [];
  const setUp = (v) => {
    const P = Object.getPrototypeOf(v), has = ["x", "y", "b"];
    if (typeof v === "string") return () => {};
    Object.defineProperty(P, "length", { configurable: true, get() { log.push("length"); return 3 } });
    for (const i of [0, 1, 2])
      Object.defineProperty(P, i, { configurable: true, get() { log.push(i); return has[i] }, set(w) { log.push("set" + i + "=" + show(w)) } });
    return () => { delete P.length; for (const i of [0, 1, 2]) delete P[i] };
  };
  const primitives = ["cab", 5, true, Symbol("s"), 7n].slice(0, of);
  const each = (way, f) => {
    let calls = 0, wrong = [];
    for (const n of names) for (const v of primitives) {
      const done = setUp(v);
      const [want, got] = f(Array.prototype[n], v, first(n));
      calls++;
      if (got !== want) wrong.push(n + " of " + show(v) + ": " + got + ", by apply " + want);
      done();
    }
    out.push(way + ": " + calls + " calls" + (wrong.length ? ", " + wrong.length + " wrong, the first " + wrong[0] : ""));
  };
  for (const way in ways) {
    const [args, call, of] = ways[way];
    each(way, (m, v, a) => [told(() => { const r = m.apply(v, args(a)); return of ? of(r) : r }), told(() => call(m, v, a))]);
  }
  // One place for all calls of a method on a primitive, hot: made is an eval of its own.
  each("call in a loop", (m, v, a) => {
    const want = told(() => m.apply(v, [a, 1]));
    const f = made("(function (m, v, a) { return m.call(v, a, 1) })");
    for (let i = 0; i < turns; i++) { const got = told(() => f(m, v, a)); if (got !== want) return [want, "turn " + i + ": " + got] }
    return [want, want];
  });
  each("its own method in a loop, arrays between", (m, v, a) => {
    const P = Object.getPrototypeOf(v), own = Object.getOwnPropertyDescriptor(P, "own");
    Object.defineProperty(P, "own", { configurable: true, value: m });
    Object.defineProperty(Array.prototype, "own", { configurable: true, value: m });
    const want = told(() => m.apply(v, [a, 1])), f = made("(function (o, a) { return o.own(a, 1) })");
    let got = want;
    for (let i = 0; i < turns && got === want; i++) { try { f([1, 2, 3], a) } catch { } got = told(() => f(v, a)) }
    delete P.own; delete Array.prototype.own;
    return [want, got];
  });
  // The job of a then, whose this is undefined but for a bound function; one after another.
  globalThis.jobs = { calls: 0, wrong: [] };
  let before = Promise.resolve();
  for (const n of names) for (const v of primitives) {
    before = before.then(() => {
      const done = setUp(v), m = Array.prototype[n], want = told(() => m.call(v, first(n)));
      const end = (s) => { const got = s + " | " + log.join(" "); jobs.calls++; if (got !== want) jobs.wrong.push(n + " of " + show(v) + ": " + got + ", by apply " + want); done() };
      log.length = 0;
      return Promise.resolve(first(n)).then(m.bind(v)).then((r) => end(show(r)), (e) => end("!" + e.name + ": " + e.message));
    });
  }
  return out.join("\n");
})()
