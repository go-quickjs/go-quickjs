// What Promise.all, allSettled, race and any answer, what a then, a resolve or a species
// that a script replaced sees of them, and in what order: a line a case, in result.
// promise_combinators.txt is Node 26's (node -e with console.log(result) once it has settled).
var log = [], out = [];
function say(s) { log.push(String(s)); }
function show(v) { try { return typeof v === "function" ? "fn" : v instanceof AggregateError ? "AE[" + v.errors.map(show) + "]" : v instanceof Error ? v.name : Array.isArray(v) ? "[" + v.map(show) + "]" : v && typeof v === "object" ? (v.status ? "{" + Object.keys(v).map(k => k + ":" + show(v[k])) + "}" : "obj") : String(v) } catch (e) { return "?" } }
const kinds = ["all", "allSettled", "race", "any"];
const cases = {
  primitives: C => [1, "s", null, undefined, true, 2n],
  empty: C => [],
  promises: C => [Promise.resolve(1), Promise.resolve(2)],
  rejected: C => [Promise.reject(1), Promise.reject(2)],
  mixed: C => [1, Promise.reject("r"), new Promise(() => {}), Promise.resolve(3)],
  later: C => { let a, b; const l = [new Promise(r => a = r), new Promise((_, r) => b = r)]; queueMicrotask(() => { b("late"); a("a") }); return l },
  thenable: C => [{ then(f, r) { say("then" + f.length + r.length + "|" + f.name + r.name); f("t"); f("again"); r("no") } }, 2],
  thenableRejects: C => [{ then(f, r) { r("tr"); f("no") } }, { then(f, r) { r("tr2") } }],
  thenGetter: C => { let n = 0; return [{ get then() { say("get" + ++n); return undefined } }, 1] },
  thenGetterThrows: C => [{ get then() { throw new RangeError } }, 1],
  thenOwn: C => { const p = Promise.resolve(5); p.then = function (f, r) { say("own then"); return Promise.prototype.then.call(this, f, r) }; return [p, 6] },
  ownCtor: C => { const p = Promise.resolve(5); Object.defineProperty(p, "constructor", { get() { say("ctor read"); return Promise } }); return [p, 6] },
  ownCtorOther: C => { const p = Promise.resolve(5); p.constructor = Object; return [p, 6] },
  subItem: C => { class S extends Promise {} return [S.resolve(4), S.reject(5)] },
  iterThrows: C => (function* () { yield 1; throw new SyntaxError })(),
  notIterable: C => 5,
};
async function each(name, C, tag) {
  for (const k of kinds) for (const c in cases) {
    log = [];
    let r, timer = 0;
    try { r = C[k](cases[c](C)) } catch (e) { say("sync " + show(e)); r = null }
    if (r) {
      say(r instanceof C && r.constructor === C);
      Promise.prototype.then.call(r, v => say("ok " + show(v)), e => say("no " + show(e)));
      for (let i = 0; i < 9; i++) Promise.resolve().then(() => 0), await 0, say(i);
    }
    out.push(tag + " " + k + " " + c + ": " + log.join(" "));
  }
}
const realThen = Promise.prototype.then, realResolve = Promise.resolve, realSpecies = Object.getOwnPropertyDescriptor(Promise, Symbol.species);
(async () => {
  await each("intrinsic", Promise, "Promise");
  class Sub extends Promise { }
  await each("sub", Sub, "Sub");
  class Loud extends Promise { static resolve(v) { say("R"); return super.resolve(v) } static get [Symbol.species]() { say("S"); return Promise } then(f, r) { say("T"); return super.then(f, r) } }
  await each("loud", Loud, "Loud");
  // Replaced built-ins see every element, with what they are given.
  let kept = [];
  Promise.prototype.then = function (f, r) { kept.push([f, r]); return realThen.call(this, f, r) };
  for (const k of kinds) {
    kept = []; Promise[k]([1, Promise.resolve(2), 3]);
    const [a, b, c] = kept;
    out.push("then replaced " + k + " n" + kept.length + " fulfil same " + (a[0] === b[0]) + " reject same " + (a[1] === b[1]) + " " + [a[0].name, a[1].name, a[0].length, a[1].length, typeof a[0].prototype, a[1] instanceof Function, String(a[1]).replace(/\s+/g, " "), Reflect.ownKeys(a[1]), Reflect.ownKeys(a[0])].join());
    log = [];
    const p = Promise[k]([new Promise(() => {}), new Promise(() => {})]); const mine = kept.slice(-2);
    realThen.call(p, v => say("ok " + show(v)), e => say("no " + show(e)));
    say(mine[1][1]("x")); say(mine[0][1]("y")); say(mine[0][0]("z")); say(mine[1][0]("w")); say(mine[1][0]("w2"));
    for (let i = 0; i < 6; i++) await 0;
    out.push("then kept " + k + ": " + log.join(" "));
  }
  Promise.prototype.then = realThen;
  let seen = [];
  Promise.resolve = function (v) { seen.push(show(v) + (this === Promise)); return realResolve.call(this, v) };
  for (const k of kinds) { seen = []; await Promise[k]([1, 2]).catch(() => 0); out.push("resolve replaced " + k + " " + seen); }
  Promise.resolve = function (v) { if (v === 2) Promise.resolve = realResolve; return realResolve.call(this, v) };
  out.push("replaced midway " + show(await Promise.all([1, 2, 3])));
  Promise.resolve = realResolve;
  // species, constructor of the prototype
  let n = 0;
  Object.defineProperty(Promise, Symbol.species, { get() { n++; return this }, configurable: true });
  await Promise.all([1, 2, 3]); out.push("species read " + n);
  Object.defineProperty(Promise, Symbol.species, realSpecies);
  n = 0;
  Object.defineProperty(Promise.prototype, "constructor", { get() { n++; return Promise }, configurable: true });
  const x = Promise.all([1, Promise.resolve(2)]); out.push("constructor read " + n);
  Object.defineProperty(Promise.prototype, "constructor", { value: Promise, writable: true, configurable: true });
  await x;
  // What an element replaces as it is read, those after it meet; resolve was read before all.
  for (const k of kinds) {
    log = []; seen = [];
    const step = f => ({ get then() { f(); return undefined } });
    const all = Promise[k]([1, step(() => { Promise.prototype.then = function (f, r) { say("late then"); return realThen.call(this, f, r) } }), 2,
      step(() => { Promise.prototype.then = realThen; Promise.resolve = () => { say("never") } }), 3,
      step(() => { Promise.resolve = realResolve; Object.defineProperty(Promise, Symbol.species, { get() { say("late species"); return this }, configurable: true }) }), 4,
      step(() => { Object.defineProperty(Promise, Symbol.species, realSpecies); Object.defineProperty(Promise.prototype, "constructor", { get() { say("late ctor"); return Promise }, configurable: true }) }), 5,
      step(() => { Object.defineProperty(Promise.prototype, "constructor", { value: Promise, writable: true, configurable: true }) }), 6]);
    await all.catch(() => 0);
    out.push("replaced by an element " + k + ": " + log.join(" "));
  }
  // An array that is a thenable: the answer is adopted, and what comes after does nothing.
  log = [];
  Array.prototype.then = function (f, r) { delete Array.prototype.then; say("array then " + this.length); f("adopted") };
  let rej; const q = Promise.all([1]); q.then(v => say("ok " + show(v)), e => say("no " + show(e)));
  for (let i = 0; i < 8; i++) await 0;
  out.push("array adopted: " + log.join(" "));
  // One whose thenable has not answered yet is spoken for all the same: a reject does nothing.
  log = [];
  let answer, late;
  Array.prototype.then = function (f, r) { delete Array.prototype.then; answer = f };
  const one = Promise.resolve(1);
  one.then = function (f, r) { late = r; return realThen.call(this, f, r) };
  Promise.all([one]).then(v => say("ok " + show(v)), e => say("no " + show(e)));
  for (let i = 0; i < 8; i++) await 0;
  say(typeof answer); late("late"); await 0; await 0; answer("adopted"); for (let i = 0; i < 4; i++) await 0;
  out.push("spoken for: " + log.join(" "));
  // Promise.resolve and reject
  log = [];
  const t = { get then() { say("G"); return (f, r) => { say("called " + f.length + r.length); f(1); r(2); f(3) } } };
  Promise.resolve(t).then(v => say("v" + v)); Promise.reject(t).catch(v => say(v === t));
  const pr = Promise.resolve(7); say(Promise.resolve(pr) === pr); say(Sub.resolve(pr) === pr); say(Sub.resolve(pr) instanceof Sub);
  for (let i = 0; i < 6; i++) await 0, say(i);
  out.push("resolve: " + log.join(" "));
  for (const bad of [undefined, 5, {}, Object, function () {}]) for (const m of ["resolve", "reject", "all", "race"]) { try { const r = Promise[m].call(bad, []); out.push(m + " on " + typeof bad + " " + show(r)) } catch (e) { out.push(m + " on " + typeof bad + " " + e.name) } }
  // order against other jobs
  log = [];
  Promise.all([1, 2]).then(() => say("all")); Promise.allSettled([1]).then(() => say("settled")); Promise.race([1]).then(() => say("race")); Promise.any([1]).then(() => say("any"));
  (async () => { for (let i = 0; i < 6; i++) { await 0; say("t" + i) } })();
  for (let i = 0; i < 12; i++) await 0;
  out.push("order: " + log.join(" "));
  out.push("try " + show(await Promise.try(() => { throw new TypeError }).catch(e => e)));
  globalThis.result = out.join("\n") + "\n";
})();
