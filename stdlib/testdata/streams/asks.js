// What the library makes of a buffer and of a view where it asks what one is, by
// the realm it is of, by whether its memory is shared or gone, and of a class
// that says something else of itself: a row for each value and taker. The
// answers in asks.txt are Node's.
"use strict";
(async () => {
  const {types, isDeepStrictEqual} = await import("node:util");
  const {runInNewContext} = await import("node:vm");
  const {default: assert} = await import("node:assert");
  const step = async (f) => { try { return String(await f()) || "nothing"; } catch (e) { return "refused"; } };

  // made is each value, made of a buffer b and a shared one s of 16 bytes.
  const made = {
    "a buffer": "b", "bytes": "new Uint8Array(b, 1, 3)", "words": "new Uint16Array(b, 2, 3)", "big words": "new BigInt64Array(b, 8)",
    "floats": "new Float64Array(b, 8)", "halves": "new Float16Array(b, 8)", "a view": "new DataView(b, 1, 3)",
    "a shared buffer": "s", "shared bytes": "new Uint8Array(s, 1, 3)", "a shared view": "new DataView(s, 1, 3)",
    "a class's bytes": "new (class extends Uint8Array { get length() { return 1; } get byteLength() { return 1; } get byteOffset() { return 0; } get buffer() { return new ArrayBuffer(4); } get [Symbol.toStringTag]() { return 'DataView'; } })(b, 1, 3)",
  };
  const source = "const b = new ArrayBuffer(16), s = new SharedArrayBuffer(16); for (const x of [b, s]) new Uint8Array(x).set([...'abcdefghijklmnop'].map((c) => c.charCodeAt())); ";
  // Left out is the class that says something else of itself where Node goes by
  // what it says.
  const ours = (k) => k.startsWith("a class's");
  const takers = {
    isArrayBuffer: types.isArrayBuffer, isTypedArray: types.isTypedArray,
    "Buffer.from": (v) => Buffer.from(v).toString("hex"), "Buffer.from of a part": (v) => ArrayBuffer.isView(v) ? "-" : Buffer.from(v, 1, 2).toString("hex"),
    "Buffer.byteLength": (v) => Buffer.byteLength(v),
    decode: (v) => new TextDecoder().decode(v),
  };
  const left = {"Buffer.from": ours, "Buffer.byteLength": ours};

  const row = async (name, k, make) => {
    for (const t in takers) if (!left[t]?.(k)) console.log(name + ", " + t + ": " + await step(() => takers[t](make())));
  };
  for (const k in made) {
    await row(k, k, () => (0, eval)("(() => { " + source + "return " + made[k] + "; })()"));
    await row("another realm's, " + k, k, () => runInNewContext("(() => { " + source + "return " + made[k] + "; })()"));
  }
  for (const [k, v] of Object.entries({"bytes": (b) => new Uint8Array(b, 1), "a view": (b) => new DataView(b, 1)})) {
    console.log("a detached buffer's, " + k + ", decode: " + await step(() => {
      const b = new ArrayBuffer(4), x = v(b);
      structuredClone(b, {transfer: [b]});
      return takers.decode(x);
    }));
  }

  // Equal are those of one kind with the same bytes.
  const things = {
    buffer: (...x) => new Uint8Array(x).buffer, view: (...x) => new DataView(new Uint8Array(x).buffer), part: (...x) => new DataView(new Uint8Array([9, ...x]).buffer, 1),
    shared: (...x) => { const s = new SharedArrayBuffer(x.length); new Uint8Array(s).set(x); return s; }, bytes: (...x) => new Uint8Array(x),
  };
  const loosely = (a, b) => { try { assert.deepEqual(a, b); return true; } catch (e) { return false; } };
  for (const p in things) for (const q in things) {
    const [f, g] = [things[p], things[q]];
    console.log(p + " and " + q + ": " + [[f(1, 2), g(1, 2)], [f(1, 2), g(1, 3)], [f(1, 2), g(1)]].map(([a, b]) => isDeepStrictEqual(a, b) + " " + loosely(a, b)).join(", "));
  }
  // A detached buffer is not an empty one, and shared memory is compared as any.
  const memory = (C, n, f) => { const b = new C(n); new Uint8Array(b).forEach((_, i, u) => { u[i] = f(i); }); return b; };
  const four = (f = (i) => i) => memory(ArrayBuffer, 4, f), lost = (make, n) => { const b = memory(ArrayBuffer, n, (i) => i), v = make(b); structuredClone(b, {transfer: [b]}); return v; };
  const same = (b) => b, view = (b) => new DataView(b), bytes = (b) => new Uint8Array(b), shared4 = (n, f = (i) => i) => memory(SharedArrayBuffer, n, f);
  for (const [k, make] of Object.entries({
    "detached, empty": () => [lost(same, 4), new ArrayBuffer(0)], "empty, detached": () => [new ArrayBuffer(0), lost(same, 4)],
    "detached, detached": () => [lost(same, 4), lost(same, 8)], "detached, four": () => [lost(same, 4), four()], "four, detached": () => [four(), lost(same, 4)],
    "detached view, empty": () => [lost(view, 4), view(new ArrayBuffer(0))], "empty view, detached": () => [view(new ArrayBuffer(0)), lost(view, 4)],
    "detached view, four": () => [lost(view, 4), view(four())], "four, detached view": () => [view(four()), lost(view, 4)],
    "detached bytes, empty": () => [lost(bytes, 4), new Uint8Array(0)], "detached bytes, detached": () => [lost(bytes, 4), lost(bytes, 8)],
    "shared, shared": () => [shared4(4), shared4(4)], "shared, others": () => [shared4(4), shared4(4, (i) => i + 1)], "shared, longer": () => [shared4(4), shared4(5)],
    "shared, none": () => [shared4(0), shared4(0)], "shared, not": () => [shared4(4), four()], "views, of shared": () => [view(shared4(4)), view(four())],
    "a view with a property": () => [Object.assign(view(four()), {a: 1}), view(four())], "views with a property": () => [Object.assign(view(four()), {a: 1}), Object.assign(view(four()), {a: 1})],
  })) {
    const says = (f) => { try { return String(f(...make())); } catch (e) { return e.name; } };
    console.log("deep, " + k + ": " + says(isDeepStrictEqual) + " " + says((a, b) => { assert.deepEqual(a, b); return "equal"; }));
  }
  for (const [k, make] of Object.entries({"bytes": (b) => b, "a buffer": (b) => b.buffer, "a view": (b) => new DataView(b.buffer)})) {
    const b = Uint8Array.of(97, 98), body = new Response(make(b)), blob = new Blob([make(b)]);
    b.fill(120);
    console.log("written to afterwards, " + k + ": " + await body.text() + " " + await blob.text());
  }
  console.log("with a property: " + isDeepStrictEqual(Object.assign(things.buffer(1), {a: 1}), things.buffer(1)));
})();
