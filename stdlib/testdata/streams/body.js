// What a Response's body says of itself, and gives, by what it was made of
// and what was done with it: one row a case, the answers of its steps in turn.
"use strict";
if (globalThis.process) process.on("unhandledRejection", () => {});
const failure = (m) => Object.assign(new Error(m), {own: true});
const show = (v) => v instanceof Error ? (v.own ? v.message : v.name)
  : ArrayBuffer.isView(v) ? "bytes " + new TextDecoder().decode(v)
  : v instanceof ArrayBuffer ? "buffer of " + v.byteLength
  : v instanceof Blob ? "blob of " + v.size
  : v && typeof v === "object" && "done" in v ? (v.done ? "done" : "next " + show(v.value))
  : Array.isArray(v) ? "[" + v.map(show).join(", ") + "]" : v === "" ? "nothing" : String(v);
const step = async (f) => { try { return show(await f()); } catch (e) { return "!" + show(e); } };
const bytes = (s) => new TextEncoder().encode(s);
const turns = async () => { for (let i = 0; i < 3; i++) await new Promise((r) => setTimeout(r, 0)); };
const all = async (s) => { const l = []; for await (const x of s) l.push(x); return l; };
const stream = (...parts) => new ReadableStream({
  async pull(c) {
    await 0;
    if (parts.length === 0) return c.close();
    const p = parts.shift();
    if (p instanceof Error) c.error(p); else c.enqueue(bytes(p));
  },
});
const bodies = {
  text: () => "ab", bytes: () => bytes("ab"), empty: () => "", none: () => null,
  stream: () => stream("a", "b"), fails: () => stream("a", failure("cut")),
};
const uses = {
  "text twice": (r) => [() => r.text(), () => r.bodyUsed, () => r.text()],
  "bytes, text": (r) => [() => r.arrayBuffer(), () => r.bodyUsed, () => r.text()],
  "blob": (r) => [() => r.blob(), () => r.bodyUsed],
  "json": (r) => [() => r.json(), () => r.bodyUsed],
  "body, text": (r) => [() => r.body === r.body, turns, () => r.bodyUsed, () => r.text(), () => r.bodyUsed],
  "reader": (r) => {
    let k;
    return [() => { k = r.body?.getReader(); return !!k; }, () => r.bodyUsed, () => r.text(),
      () => r.clone().bodyUsed, () => k?.read(), () => r.bodyUsed, () => k?.releaseLock(),
      () => r.text(), () => r.clone().bodyUsed];
  },
  "reader let go": (r) => [() => r.body?.getReader().releaseLock(), () => r.bodyUsed, () => r.text(), () => r.bodyUsed],
  "loop": (r) => [() => r.body && all(r.body), () => r.bodyUsed, () => r.text()],
  "cancel": (r) => [() => r.body?.cancel("x"), () => r.bodyUsed, () => r.text()],
  "clone": (r) => {
    let c;
    return [() => { c = r.clone(); return c.bodyUsed; }, () => r.text(), () => c.bodyUsed, () => c.text(), () => c.bodyUsed];
  },
  "text, clone": (r) => [() => r.text(), () => r.clone().text()],
  "tee": (r) => {
    let t;
    return [() => { t = r.body?.tee(); return !!t; }, () => t && all(t[0]), () => t && all(t[1]), () => r.bodyUsed];
  },
  "pipe": (r) => [() => r.body && all(r.body.pipeThrough(new TextDecoderStream())), () => r.bodyUsed],
};
(async () => {
  for (const b in bodies) for (const u in uses) {
    const row = [];
    for (const f of uses[u](new Response(bodies[b]()))) row.push(await step(f));
    console.log(b + ", " + u + ": " + row.join("; "));
  }
})();
