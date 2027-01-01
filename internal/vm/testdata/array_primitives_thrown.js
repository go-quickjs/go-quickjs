// Every method of Array.prototype that takes its receiver for an array-like, on a primitive
// where something throws half way: the getter of an index on the primitive's prototype, or,
// for a string, whose indices are its own, the callback or the argument. held says what the
// runtime holds.
(function () {
  const none = ["concat", "keys", "values", "entries", "toString", "constructor", "length"];
  const names = Object.getOwnPropertyNames(Array.prototype).filter((n) => !none.includes(n)).sort();
  const out = {}, left = [];
  const thrower = () => { throw new RangeError("half way") };
  const bad = { toString: thrower, valueOf: thrower };
  for (const v of ["cab", 5, true, Symbol("s"), 7n]) {
    const P = Object.getPrototypeOf(v), all = [];
    if (typeof v !== "string") {
      Object.defineProperty(P, "length", { configurable: true, get() { return 3 } });
      for (const i of [0, 1, 2])
        Object.defineProperty(P, i, { configurable: true, get() { if (i === 1) { if (globalThis.collect) collect(); thrower() } return "a" }, set() {} });
    }
    for (const n of names) {
      const m = Array.prototype[n], was = held();
      const args = typeof v === "string" ? (/^(sort|toSorted|every|filter|find|flatMap|forEach|map|some|reduce)/.test(n) ? [thrower] : [bad, bad, bad])
        : n === "at" || n === "with" ? [1, 1] : n === "fill" ? [0] : n === "sort" || n === "toSorted" ? [] : n === "push" ? [] : /^(every|filter|find|flatMap|forEach|map|some|reduce)/.test(n) ? [() => /^(every|filter)/.test(n)] : n === "slice" || n === "splice" ? [0, 3] : n === "copyWithin" ? [0, 1] : n === "unshift" ? [1] : n === "toSpliced" ? [0, 0] : n === "flat" || n === "join" ? [] : ["none"];
      let said = "-";
      for (let turn = 0; turn < 12; turn++) {
        try { m.apply(v, args) } catch (e) { said = e.message === "half way" ? "half way" : e.name }
        if (held() !== was) left.push(n + " of " + typeof v);
      }
      (out[said] ||= []).push(n);
    }
    if (typeof v !== "string") { delete P.length; for (const i of [0, 1, 2]) delete P[i] }
  }
  return Object.entries(out).map(([k, v]) => k + ": " + [...new Set(v)].join(" ") + " " + v.length).join("\n") + (left.length ? "\nleft: " + left : "");
})()
