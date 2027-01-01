// Built-ins given text a conversion has just made, which nothing else has once
// read, and what runs between its reads collects (TestViewsUnderCollection).
"use strict";
var bad = [];
function big(n) { return { toString() { return "<" + n + "-".repeat(90) + n + ">" } } }
function want(got, w, m) { if (got !== w) bad.push(m + ": " + String(got).slice(0, 120)) }
function junk() { var a = []; for (var i = 0; i < 40; i++) a.push("j" + i + "x".repeat(80) + i); return a.length }
function* it() { for (var i = 0; i < 4; i++) { junk(); yield i } }
for (var r = 0; r < 1; r++) {
  var S = String(big(r));
  if (Iterator.prototype.join) want(it().join(big(r)), [0, 1, 2, 3].join(S), "iter join");
  want([0, { toString() { junk(); return "a" } }, 2].join(big(r)), "0" + S + "a" + S + "2", "join");
  want(new Uint8Array([1, 2, 3]).join(big(r)), "1" + S + "2" + S + "3", "ta join");
  want("a1b2c".replace(/\d/g, big(r)), "a" + S + "b" + S + "c", "replace tmpl");
  want("a1b2c".replace(/(\d)/g, { toString() { return S + "$1" } }), "a" + S + "1b" + S + "2c", "replace tmpl2");
  want("a1b1c".replaceAll("1", big(r)), "a" + S + "b" + S + "c", "replaceAll");
  want("a1b1c".replaceAll({ toString() { return "1" } }, function () { junk(); return big(r) }), "a" + S + "b" + S + "c", "replaceAll fn");
  want("aéb".replace(/é/u, () => { junk(); return big(r) }), "a" + S + "b", "u fn");
  class RX extends RegExp { exec(s) { junk(); return super.exec(s) } }
  want(new RX("b", "g")[Symbol.replace](big(r), "$&$`").length > 0, true, "rx");
  want("xbybz".replace(new RX("b", "g"), big(r)), "x" + S + "y" + S + "z", "rx replace");
  want(("é" + S + "bq").replace(new RX("b", "gu"), "[$`]"), "é" + S + "[é" + S + "]q", "rx template");
  want(String(big(r) + "b1").split(new RX("b")).join("|"), S + "|1", "rx split");
  want([...(S + "bbé").matchAll(new RX("b*", "gu"))].length > 90, true, "matchAll");
  want(String.raw({ raw: [big(r), { toString() { junk(); return "m" } }, "z"] }, big(r), 2), S + S + "m2z", "raw");
  want("ab".padEnd(300, big(r)).length, 300, "pad");
  want("a".localeCompare({ toString() { junk(); return "a" } }), 0, "lc");
  want(encodeURIComponent(big(r)), encodeURIComponent(S), "uri");
  want("é".normalize({ toString() { junk(); return "NFD" } }).length, 2, "nfd");
  want(String(new Date(0)[Symbol.toPrimitive]("string")).length > 5, true, "date");
  want(JSON.stringify([JSON.rawJSON({ toString() { return "1" + "0".repeat(60) } })]), "[1" + "0".repeat(60) + "]", "raw json");
  want([1, { toLocaleString() { junk(); return big(r).toString() } }].toLocaleString(), "1," + S, "tls");
}
var result = bad.join("; ") || "pass";
