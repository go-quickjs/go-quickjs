// What the text and the compression streams make of the chunks written to
// them: a row for each, the chunks read, or how the reading fails, and how
// the writes do. The answers in codecs.txt are Node's.
"use strict";
const bytes = (s) => new TextEncoder().encode(s);
const hex = (b) => Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
const show = (v) => typeof v === "string" ? JSON.stringify(v) : hex(v);
const settle = async (p) => { try { return await p; } catch (e) { return "!" + e.name; } };

// through is what stream makes of chunks, its reading and its writing apart.
async function through(stream, chunks, read = show) {
  const w = stream.writable.getWriter();
  const written = Promise.all([...chunks.map((c) => w.write(c)), w.close()]).then(() => "written");
  written.catch(() => {});
  const got = settle((async () => {
    const out = [];
    for await (const chunk of stream.readable) out.push(read(chunk));
    return out.join(" ") || "nothing";
  })());
  return await got + " | " + await settle(written);
}
// joined is through for bytes that may come in any pieces: all the text, or
// the failure alone, for what came before it may be more or less.
const joined = async (stream, chunks) => {
  let all = "";
  const row = await through(stream, chunks, (c) => { all += new TextDecoder().decode(c); return ""; });
  return row.startsWith("!") ? row : JSON.stringify(all) + " | " + row.split(" | ")[1];
};

const shared = new Uint8Array(new SharedArrayBuffer(2));
shared.set([0x61, 0x62]);
// others are buffers and views of another realm's, told as made here.
const others = {
  "a buffer": "b", "bytes": "new Uint8Array(b)", "words": "new Uint16Array(b)", "a view": "new DataView(b)",
  "a shared buffer": "s", "shared bytes": "new Uint8Array(s)",
};
const theirs = "const b = new ArrayBuffer(2), s = new SharedArrayBuffer(2); for (const x of [b, s]) new Uint8Array(x).set([97, 98]); ";
const detached = () => { const b = new ArrayBuffer(2); structuredClone(b, {transfer: [b]}); return b; };
const decode = (v) => { try { return show(new TextDecoder().decode(v)); } catch (e) { return "!" + e.name; } };

const texts = {
  "a pair in two": ["\ud83d", "\ude00"], "a pair in two, among others": ["a\ud83d", "\ude00b"], "a pair around nothing": ["\ud83d", "", "\ude00"],
  "a first half last": ["a\ud83d"], "a first half alone": ["\ud83d"], "a first half, then another": ["\ud83d", "\ud83d", "\ude00"],
  "a first half, then a letter": ["\ud83d", "a"], "a second half first": ["\ude00", "a"], "halves the wrong way": ["\ude00\ud83d"], "a pair in one": ["\ud83d\ude00"],
  "nothing": [], "an empty text": [""], "empty texts among others": ["", "a", "", "b", ""], "no texts": [5, null, undefined, true, {}],
  "an object of a half": [{toString: () => "\ud83d"}, "\ude00"], "a text that throws": ["a", {toString() { throw new RangeError("no text"); }}],
};
const inputs = {
  "a number": [5], "a zero": [0], "a text": ["ab"], "null": [null], "undefined": [undefined], "an array": [[97, 98]], "an object": [{}],
  "a number after bytes": [bytes("a"), 5, bytes("b")], "a view": [new DataView(bytes("xaby").buffer, 1, 2)], "a buffer": [bytes("ab").buffer],
  "words": [new Uint16Array([0x6261])], "shared bytes": [shared], "a character in two": [bytes("é").slice(0, 1), bytes("é").slice(1)], "a cut character": [bytes("aé").slice(0, 2)],
};
const packed = {
  "gzip": "1f8b080000000000000acb48cdc9c9d751c8005100ffc5ccf30c000000",
  "deflate": "789ccb48cdc9c9d751c80051001cda0475",
  "deflate-raw": "cb48cdc9c9d751c8005100",
};
const unhex = (s) => Uint8Array.from(s.match(/../g) || [], (x) => parseInt(x, 16));

(async () => {
  for (const k in texts) console.log("encoded, " + k + ": " + await through(new TextEncoderStream(), texts[k]));
  for (const k in inputs) for (const fatal of [false, true])
    console.log("decoded" + (fatal ? " fatal" : "") + ", " + k + ": " + await through(new TextDecoderStream("utf-8", {fatal}), inputs[k]));
  for (const v of [5, 0, "ab", null, [97], {}, true]) console.log("decode(" + JSON.stringify(v) + "): " + decode(v));
  const {runInNewContext} = await import("node:vm");
  for (const k in others) {
    const make = () => runInNewContext(theirs + others[k]);
    let row = make() instanceof Object ? "of this realm" : decode(make()) + ", " + await through(new TextDecoderStream(), [make()]);
    if (!k.includes("shared")) {
      const pack = new CompressionStream("gzip");
      const packing = {writable: pack.writable, readable: pack.readable.pipeThrough(new DecompressionStream("gzip"))};
      row += ", packed " + await joined(packing, [make()]);
    }
    console.log("another realm's, " + k + ": " + row);
  }
  console.log("detached: " + decode(detached()) + ", " + await through(new TextDecoderStream(), [detached()]));
  for (const c of [ArrayBuffer, SharedArrayBuffer, Uint8Array, DataView]) console.log("made on " + c.name + ".prototype: " + decode(Object.create(c.prototype)));
  for (const f in packed) {
    const all = unhex(packed[f]), n = all.length, more = (...x) => Uint8Array.from([...all, ...x]);
    const cases = {
      "whole": [all], "a byte at a time": Array.from(all, (x) => Uint8Array.of(x)), "cut in the data": [all.slice(0, n >> 1)], "cut by a byte": [all.slice(0, n - 1)],
      "a byte more": [more(1)], "a zero more": [more(0)], "a byte more, apart": [all, Uint8Array.of(1)], "nothing more, apart": [all, new Uint8Array(0)],
      "twice": [all, all], "garbage": [bytes("not packed at all")], "nothing": [], "a number": [5], "null": [null],
    };
    for (const k in cases) console.log(f + ", " + k + ": " + await joined(new DecompressionStream(f), cases[k]));
  }
})();
