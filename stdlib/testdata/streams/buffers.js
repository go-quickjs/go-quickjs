// What takes bytes makes of a buffer and of a view, by the realm it is of and
// by whether its memory is shared or gone: a row for each value and taker, the
// text it holds and the content type it gives, or how it fails. The answers in
// buffers.txt are Node's.
"use strict";
const step = async (f) => { try { return JSON.stringify(await f()); } catch (e) { return "!" + e.name; } };
const text = (b) => new TextDecoder().decode(b);
const typed = async (b) => [await b.text(), b.headers.get("content-type")];
// made is each value, made of a buffer b and a shared one s.
const made = {
  "a buffer": "b", "bytes": "new Uint8Array(b)", "a part": "new Uint8Array(b, 1)", "words": "new Uint16Array(b)", "a view": "new DataView(b, 0, 1)",
  "a shared buffer": "s", "shared bytes": "new Uint8Array(s)", "shared words": "new Uint16Array(s)", "a shared view": "new DataView(s)",
  "no buffer": "({byteLength: 2, get [Symbol.toStringTag]() { return 'ArrayBuffer'; }})", "a buffer's heir": "Object.create(ArrayBuffer.prototype)",
};
const source = "const b = new ArrayBuffer(2), s = new SharedArrayBuffer(2); for (const x of [b, s]) new Uint8Array(x).set([97, 98]); ";
const detached = () => { const b = new ArrayBuffer(2); structuredClone(b, {transfer: [b]}); return b; };

(async () => {
  const {runInNewContext} = await import("node:vm");
  const {gzipSync, gunzipSync} = await import("node:zlib");
  const through = async (stream, chunk) => {
    const w = stream.writable.getWriter();
    for (const p of [w.write(chunk), w.close()]) p.catch(() => {});
    const out = [];
    for await (const c of stream.readable) out.push(...c);
    return Uint8Array.from(out);
  };
  const packed = gzipSync("ab");
  const takers = {
    "Blob": (v) => new Blob(["<", v, ">"]).text(), "File": (v) => new File([v, v], "f").text(),
    "Response": (v) => typed(new Response(v)), "Request": (v) => typed(new Request("http://localhost/", {method: "POST", body: v})),
    "pack": async (v) => text(gunzipSync(await through(new CompressionStream("gzip"), v))),
    "gzipSync": (v) => text(gunzipSync(gzipSync(v))),
  };
  // Node's stream never settles a write of an heir's, which has no length.
  const row = async (name, make) => {
    for (const k in takers) if (k !== "pack" || !name.includes("heir")) console.log(name + ", " + k + ": " + await step(() => takers[k](make())));
  };
  for (const k in made) {
    await row(k, () => (0, eval)("(() => { " + source + "return " + made[k] + "; })()"));
    await row("another realm's, " + k, () => runInNewContext("(() => { " + source + "return " + made[k] + "; })()"));
  }
  await row("a detached buffer", detached);
  await row("another realm's, a detached buffer", () => { const b = runInNewContext("new ArrayBuffer(2)"); structuredClone(b, {transfer: [b]}); return b; });

  // A stream that unpacks, given what is packed in each kind of memory.
  for (const k of ["ArrayBuffer", "SharedArrayBuffer"]) for (const whole of [true, false]) {
    const b = new globalThis[k](packed.length), view = new Uint8Array(b);
    view.set(packed);
    console.log("unpack, " + k + (whole ? "" : "'s bytes") + ": " + await step(async () => text(await through(new DecompressionStream("gzip"), whole ? b : view))));
  }
})();
