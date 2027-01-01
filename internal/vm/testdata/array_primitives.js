// Every method of Array.prototype that takes its receiver for an array-like, on each
// primitive: the result or the error, what is read and converted and in which order, and
// what the callback is given, one and the same object in every turn ("another" if not).
(function () {
  const out = [];
  const show = (v) => v === null ? "null" : typeof v === "string" ? JSON.stringify(v)
    : typeof v === "object" ? Object.prototype.toString.call(v).slice(8, -1) + (Array.isArray(v) ? "[" + Array.from(v, show) + "]" : ":" + String(v.length)) : String(v);
  const told = (r, e, log) => (e ? "!" + e.name + ": " + e.message : show(r)) + " | " + (log || "nothing");
  const args = {
    at: [1], concat: null, copyWithin: [0, 1], fill: ["z", 1, 2], lastIndexOf: ["b"], indexOf: ["b"], includes: ["b"], join: ["-"], push: ["p"], unshift: ["u"],
    slice: [1], splice: [1, 1, "s"], toSpliced: [1, 1, "s"], with: [1, "w"], flat: [], pop: [], shift: [], reverse: [], toReversed: [], sort: [], toSorted: [],
    toLocaleString: [], keys: null, values: null, entries: null, toString: null, constructor: null,
  };
  const names = Object.getOwnPropertyNames(Array.prototype).filter((n) => args[n] !== null && n !== "length").sort();
  for (const n of names) {
    for (const what of ["string", "number", "boolean", "symbol", "bigint"]) {
      const log = [], seen = [];
      const P = { string: String, number: Number, boolean: Boolean, symbol: Symbol, bigint: BigInt }[what].prototype;
      const v = { string: "cab", number: 5, boolean: true, symbol: Symbol("s"), bigint: 7n }[what];
      if (what !== "string") {
        const has = ["x", "y", "b"];
        Object.defineProperty(P, "length", { configurable: true, get() { log.push("length"); return 3 } });
        for (const i of [0, 1, 2])
          Object.defineProperty(P, i, { configurable: true, get() { log.push(i); return has[i] }, set(w) { log.push("set" + i + "=" + show(w)) } });
      }
      const conv = (name, x) => ({ valueOf() { log.push(name); return x } });
      let a = args[n];
      if (a === undefined) {
        let acc;
        const f = function () {
          const arr = arguments[arguments.length - 1];
          seen.push(arr);
          if (seen[0] !== arr || typeof arr !== "object") log.push("another");
          log.push("call:" + Array.from(arguments).slice(0, -1).map(show));
          if (globalThis.collect) collect();
          return n === "every" || n === "filter" || n === "map" || n === "flatMap";
        };
        a = n.startsWith("reduce") ? [function () { f.apply(undefined, arguments); return arguments[1] }] : [f];
      } else if (["at", "copyWithin", "slice", "splice", "toSpliced"].includes(n)) {
        a = a.map((x, i) => typeof x === "number" ? conv("arg" + i, x) : x);
      } else if (n === "sort" || n === "toSorted") {
        a = [(x, y) => { log.push("cmp"); if (globalThis.collect) collect(); return x < y ? -1 : x > y ? 1 : 0 }];
      } else if (n === "join") {
        a = [{ toString() { log.push("sep"); if (globalThis.collect) collect(); return "-" } }];
      }
      const once = () => {
        log.length = seen.length = 0;
        let r, e;
        try { r = Array.prototype[n].apply(v, a) } catch (x) { e = x }
        return told(r, e, log.join(" "));
      };
      const first = once();
      out.push(n + " " + what + ": " + first);
      // The same as the primitive's own method, called at one place again and again; but
      // toLocaleString is what it calls of each element itself.
      if (n !== "toLocaleString") {
        const own = Object.getOwnPropertyDescriptor(P, n), turns = [];
        Object.defineProperty(P, n, { configurable: true, writable: true, value: Array.prototype[n] });
        const [x, y, z] = a, direct = a.length === 0 ? () => v[n]() : a.length === 1 ? () => v[n](x) : a.length === 2 ? () => v[n](x, y) : () => v[n](x, y, z);
        for (let turn = 0; turn < 12; turn++) {
          log.length = seen.length = 0;
          let r, e;
          try { r = direct() } catch (x) { e = x }
          turns.push([r, e, log.join(" ")]);
        }
        if (own) Object.defineProperty(P, n, own); else delete P[n];
        turns.forEach(([r, e, l], i) => {
          const got = told(r, e, l);
          if (got !== first) out.push("turn " + i + ": " + got);
        });
      }
      if (what !== "string") { delete P.length; for (const i of [0, 1, 2]) delete P[i] }
    }
    for (const v of [undefined, null]) {
      let r;
      try { r = show(Array.prototype[n].apply(v, args[n] || [() => 1])) } catch (e) { r = "!" + e.name + ": " + e.message }
      out.push(n + " " + v + ": " + r);
    }
  }
  return out.join("\n");
})()
