// Which bytes crypto takes of a view and of a buffer, and which it fills: a row
// for each kind of view, of this realm and of another, and each function. The
// answers in bytes.txt are Node's.
"use strict";
(async () => {
  const {runInNewContext} = await import("node:vm");
  const {createHash, createHmac, hkdf, hkdfSync, pbkdf2, pbkdf2Sync, randomFillSync, timingSafeEqual} = await import("node:crypto");
  const {subtle} = globalThis.crypto, one = new Uint8Array([1]);
  const step = async (f) => { try { return String(await f()); } catch (e) { return "refused"; } };
  const hex = (b) => Buffer.from(new Uint8Array(b)).toString("hex").slice(0, 16);

  // Each value is of a buffer b of 40 bytes, a view of 16 of them from the 8th.
  const kinds = ["Int8Array", "Uint8Array", "Uint8ClampedArray", "Int16Array", "Uint16Array", "Int32Array", "Uint32Array",
    "Float16Array", "Float32Array", "Float64Array", "BigInt64Array", "BigUint64Array"];
  const made = Object.fromEntries(kinds.map((k) => [k, "new " + k + "(b, 8, 16 / " + k + ".BYTES_PER_ELEMENT)"]));
  Object.assign(made, {
    DataView: "new DataView(b, 8, 16)", ArrayBuffer: "b",
    "a class's": "new (class extends Uint8Array { get length() { return 1; } get byteLength() { return 1; } get byteOffset() { return 0; } get buffer() { return new ArrayBuffer(4); } })(b, 8, 16)",
  });
  const source = (memory) => "const b = new " + memory + "(40); new Uint8Array(b).forEach((x, i, a) => { a[i] = i * 7 + 1; }); ";
  const own = globalThis.eval, make = (k, run, memory = "ArrayBuffer") => run("(() => { " + source(memory) + "return " + made[k] + "; })()");
  const realms = {"": own, "another realm's ": (src) => runInNewContext(src)};

  const key = (v, name) => subtle.importKey("raw", v, name === "HMAC" ? {name, hash: "SHA-256"} : name, name === "HMAC", name === "HMAC" ? ["sign", "verify"] : ["deriveBits", "deriveKey"]);
  const called = (f, ...args) => new Promise((resolve, reject) => f(...args, (e, v) => e ? reject(e) : resolve(v)));
  // whole is whether v is a buffer, of which a hash in Node takes none.
  const whole = (v) => Object.prototype.toString.call(v) === "[object ArrayBuffer]";
  // same is the bytes of a value above, another array's.
  const same = (v) => whole(v) ? new Uint8Array(v).slice() : Uint8Array.from(Buffer.from("3940474e555c636a71787f868d949ba2", "hex"));
  const takers = {
    update: (v) => whole(v) ? "-" : hex(createHash("sha256").update(v).digest()),
    "createHmac's key": (v) => hex(createHmac("sha256", v).update("a").digest()),
    "createHmac's update": (v) => whole(v) ? "-" : hex(createHmac("sha256", "k").update(v).digest()),
    "pbkdf2Sync's password": (v) => hex(pbkdf2Sync(v, "s", 1, 8, "sha256")), "pbkdf2Sync's salt": (v) => hex(pbkdf2Sync("p", v, 1, 8, "sha256")),
    pbkdf2: async (v) => hex(await called(pbkdf2, v, v, 1, 8, "sha256")),
    "hkdfSync's key": (v) => hex(hkdfSync("sha256", v, "s", "i", 8)), "hkdfSync's salt": (v) => hex(hkdfSync("sha256", "k", v, "i", 8)),
    "hkdfSync's info": (v) => hex(hkdfSync("sha256", "k", "s", v, 8)), hkdf: async (v) => hex(await called(hkdf, "sha256", v, v, v, 8)),
    timingSafeEqual: (v) => {
      const against = same(v), other = same(v);
      other[other.length - 1] ^= 1;
      return [timingSafeEqual(v, against), timingSafeEqual(v, other), timingSafeEqual(other, v), timingSafeEqual(v, v)];
    },
    digest: async (v) => hex(await subtle.digest("SHA-256", v)),
    importKey: async (v) => Buffer.from(await subtle.exportKey("raw", await key(v, "HMAC"))).toString("hex"),
    sign: async (v) => hex(await subtle.sign("HMAC", await key(one, "HMAC"), v)),
    "verify's data": async (v) => { const k = await key(one, "HMAC"); return subtle.verify("HMAC", k, await subtle.sign("HMAC", k, same(v)), v); },
    "PBKDF2's key": async (v) => hex(await subtle.deriveBits({name: "PBKDF2", hash: "SHA-256", iterations: 1, salt: one}, await key(v, "PBKDF2"), 64)),
    "PBKDF2's salt": async (v) => hex(await subtle.deriveBits({name: "PBKDF2", hash: "SHA-256", iterations: 1, salt: v}, await key(one, "PBKDF2"), 64)),
    "HKDF's salt": async (v) => hex(await subtle.deriveBits({name: "HKDF", hash: "SHA-256", salt: v, info: one}, await key(one, "HKDF"), 64)),
    "HKDF's info": async (v) => hex(await subtle.deriveBits({name: "HKDF", hash: "SHA-256", salt: one, info: v}, await key(one, "HKDF"), 64)),
    deriveKey: async (v) => hex(await subtle.exportKey("raw", await subtle.deriveKey({name: "HKDF", hash: "SHA-256", salt: v, info: v}, await key(v, "HKDF"),
      {name: "HMAC", hash: "SHA-256", length: 256}, true, ["sign"]))),
  };
  for (const realm in realms) for (const k in made) for (const t in takers) {
    if (k === "a class's" && t === "timingSafeEqual") continue; // Node goes by the length the class gives.
    console.log(realm + k + ", " + t + ": " + await step(() => takers[t](make(k, realms[realm]))));
  }
  // node:crypto takes shared memory, and crypto.subtle does not.
  for (const k of ["Uint8Array", "Uint16Array", "DataView"]) for (const t of ["update", "createHmac's key", "pbkdf2", "hkdf", "timingSafeEqual"]) {
    console.log("shared " + k + ", " + t + ": " + await step(() => takers[t](make(k, own, "SharedArrayBuffer"))));
  }

  // The signature in each kind of view, and not the right one.
  const k = await key(one, "HMAC"), mark = await subtle.sign("HMAC", k, one);
  for (const name of [...kinds, "DataView"]) {
    const memory = new Uint8Array(48);
    memory.set(new Uint8Array(mark), 8);
    const v = new globalThis[name](memory.buffer, 8, 32 / (globalThis[name].BYTES_PER_ELEMENT ?? 1));
    const right = await subtle.verify("HMAC", k, v, one);
    memory[8] ^= 1;
    console.log("verify, " + name + ": " + right + " " + await subtle.verify("HMAC", k, v, one));
  }

  // Which of the 40 bytes each fill writes, seen by their changing in one of
  // sixteen goes. It has to answer with what it was given.
  const filled = (v, fill) => {
    const all = new Uint8Array(v instanceof ArrayBuffer || !ArrayBuffer.isView(v) ? v : v.buffer), before = Array.from(all), seen = before.map(() => 0);
    for (let i = 0; i < 16; i++) {
      if (fill(v) !== v) return "another";
      all.forEach((x, j) => { if (x !== before[j]) seen[j] = 1; });
    }
    return seen.join("");
  };
  const fills = {
    getRandomValues: (v) => globalThis.crypto.getRandomValues(v), randomFillSync: (v) => randomFillSync(v),
    "randomFillSync from 1": (v) => randomFillSync(v, 1), "randomFillSync 1 from 1": (v) => randomFillSync(v, 1, 1), "randomFillSync 0 from 2": (v) => randomFillSync(v, 2, 0),
    "randomFillSync past the end": (v) => randomFillSync(v, 0, 17), "randomFillSync from past the end": (v) => randomFillSync(v, 17), "randomFillSync from -1": (v) => randomFillSync(v, -1),
  };
  for (const realm in realms) for (const name in made) for (const f in fills) {
    if (name === "a class's" || name === "ArrayBuffer" && f.includes("past")) continue;
    console.log(realm + name + ", " + f + ": " + await step(() => filled(make(name, realms[realm]), fills[f])));
  }
  console.log("getRandomValues of 65,536 bytes: " + await step(() => globalThis.crypto.getRandomValues(new Uint16Array(32768)).length));
  console.log("getRandomValues of 65,538 bytes: " + await step(() => globalThis.crypto.getRandomValues(new Uint16Array(32769)).length));

  // What is neither text nor bytes has none.
  const none = {undefined: undefined, null: null, "a number": 3, "an object": {}, "a promise": Promise.resolve(one)};
  for (const n in none) for (const t in takers) {
    if (t === "timingSafeEqual" || t === "HKDF's info" && none[n] == null) continue; // An info left out is an empty one here, and refused in Node.
    console.log(n + ", " + t + ": " + await step(() => takers[t](none[n])));
  }
  for (const n in none) console.log(n + ", timingSafeEqual: " + await step(() => timingSafeEqual(none[n], none[n])));
  // A string is refused by these two alone here. timingSafeEqual, sign, verify's
  // data and deriveBits' salt and info take its text, and Node refuses it.
  for (const t of ["importKey", "digest"]) console.log("a string, " + t + ": " + await step(() => takers[t]("secret")));
})();
