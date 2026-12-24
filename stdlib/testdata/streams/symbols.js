// What the interfaces make of a symbol where they take a string: it has none, and
// they throw a TypeError. The answers in symbols.txt are Node's.
"use strict";
const y = Symbol("s"), step = async (f) => { try { await f(); return "takes it"; } catch (e) { return e.name; } };
const src = {
  "encode": () => new TextEncoder().encode(y), "encodeInto": () => new TextEncoder().encodeInto(y, new Uint8Array(9)),
  "encodeInto, no destination": () => new TextEncoder().encodeInto(y),
  "TextDecoder": () => new TextDecoder(y), "TextDecoderStream": () => new TextDecoderStream(y),
  "atob": () => atob(y), "btoa": () => btoa(y),
  "Blob part": () => new Blob([y]), "Blob type": () => new Blob([], {type: y}), "Blob slice type": () => new Blob([]).slice(0, 0, y), "File name": () => new File([], y),
  "FormData append name": () => new FormData().append(y, "a"), "FormData append value": () => new FormData().append("a", y), "FormData append filename": () => new FormData().append("a", new Blob([]), y),
  "FormData set name": () => new FormData().set(y, "a"), "FormData set value": () => new FormData().set("a", y),
  "FormData get": () => new FormData().get(y), "FormData getAll": () => new FormData().getAll(y), "FormData has": () => new FormData().has(y), "FormData delete": () => new FormData().delete(y),
  "URL": () => new URL(y), "URL base": () => new URL("a", y), "URL.canParse": () => URL.canParse(y), "URL.canParse base": () => URL.canParse("a", y), "URL.parse": () => URL.parse(y),
  "URLSearchParams": () => new URLSearchParams(y), "URLSearchParams pair name": () => new URLSearchParams([[y, "a"]]), "URLSearchParams pair value": () => new URLSearchParams([["a", y]]),
  "URLSearchParams record key": () => new URLSearchParams({[y]: "a"}), "URLSearchParams record value": () => new URLSearchParams({a: y}),
  "Headers name": () => new Headers([[y, "a"]]), "Headers value": () => new Headers([["a", y]]), "Headers record value": () => new Headers({a: y}),
  "Request": () => new Request(y), "Request method": () => new Request("http://a/", {method: y}), "Request body": () => new Request("http://a/", {method: "POST", body: y}),
  "Response body": () => new Response(y), "Response statusText": () => new Response("", {statusText: y}), "Response.redirect": () => Response.redirect(y),
  "CompressionStream": () => new CompressionStream(y), "DecompressionStream": () => new DecompressionStream(y),
  "Event": () => new Event(y), "MessageEvent": () => new MessageEvent(y), "DOMException message": () => new DOMException(y), "DOMException name": () => new DOMException("", y),
  "addEventListener": () => new EventTarget().addEventListener(y, () => {}), "removeEventListener": () => new EventTarget().removeEventListener(y, () => {}),
  "BroadcastChannel": () => new BroadcastChannel(y).close(),
  "URLPattern": () => new URLPattern(y), "URLPattern base": () => new URLPattern("a", y), "URLPattern test": () => new URLPattern({}).test(y),
  "digest": () => crypto.subtle.digest(y, new Uint8Array(1)), "digest name": () => crypto.subtle.digest({name: y}, new Uint8Array(1)),
  "importKey format": () => crypto.subtle.importKey(y, new Uint8Array(1), {name: "HMAC", hash: "SHA-256"}, true, ["sign"]),
};
for (const m of ["get", "getAll", "has", "delete", "append", "set"]) src["URLSearchParams " + m] = () => new URLSearchParams()[m](y, "a");
for (const m of ["append value", "set value"]) src["URLSearchParams " + m] = () => new URLSearchParams()[m.split(" ")[0]]("a", y);
for (const m of ["has value", "delete value"]) src["URLSearchParams " + m] = () => new URLSearchParams("a=b")[m.split(" ")[0]]("a", y);
for (const m of ["get", "has", "delete", "append", "set"]) src["Headers " + m] = () => new Headers()[m](y, "a");
for (const m of ["append value", "set value"]) src["Headers " + m] = () => new Headers()[m.split(" ")[0]]("a", y);
for (const p of ["href", "protocol", "username", "password", "host", "hostname", "port", "pathname", "search", "hash"]) src["URL " + p] = () => { new URL("http://a/")[p] = y; };
(async () => {
  for (const k in src) console.log(k + ": " + await step(src[k]));
  for (const v of [null, 5, true, "a=b", () => {}]) console.log("URLSearchParams of " + String(v) + ": " + JSON.stringify(String(new URLSearchParams(v))));
})();
