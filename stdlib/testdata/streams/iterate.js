// What each way out of a loop over a stream leaves: a row for each. The
// answers in iterate.txt are Node's.
"use strict";
const err = (m) => new Error(m), show = (v) => v instanceof Error ? (v.name === "Error" ? v.message : v.name) : v && typeof v === "object" && "done" in v ? (v.done ? "done " : "next ") + v.value : String(v);
const cancels = { none: undefined, takes() {}, throws() { throw err("cancel"); }, rejects: async () => { throw err("cancel"); } };
const make = (cancel, log, end) => new ReadableStream({
  start(c) { c.enqueue(1); c.enqueue(2); c.enqueue(3); if (end === "close") c.close(); },
  pull(c) { if (end === "error") c.error(err("source")); },
  ...(cancels[cancel] ? { cancel(e) { log.push("cancel " + show(e)); return cancels[cancel](e); } } : {}),
});
const loops = {
  end: async (it) => { for await (const x of it); },
  break: async (it) => { for await (const x of it) if (x === 2) break; },
  throw: async (it) => { for await (const x of it) if (x === 2) throw err("loop"); },
  return: async (it) => { for await (const x of it) if (x === 2) return "returned"; },
};
const settle = async (p) => { try { return show(await p); } catch (e) { return "!" + show(e); } };
async function after(s) {
  if (s.locked) return "locked";
  const r = s.getReader();
  return "free, read " + await settle(Promise.race([r.read(), new Promise((r) => setTimeout(r, 30, "pending"))]));
}
(async () => {
  const rows = [];
  for (const loop in loops) for (const cancel in cancels) for (const end of ["close", "error"]) for (const how of ["", "preventCancel"]) {
    const log = [], s = make(cancel, log, end), out = await settle(loops[loop](how ? s.values({ preventCancel: true }) : s));
    rows.push(`${loop}, cancel ${cancel}, ${end} ${how} | ${out}, ${log}, ${await after(s)}`);
  }
  const orders = { "next x5": (i) => [i.next(), i.next(), i.next(), i.next(), i.next()], "return first": (i) => [i.return("r"), i.next(), i.return("s")], "next, return": (i) => [i.next(), i.return("r"), i.next(), i.return("s")],
    "return after the end": (i) => [i.next(), i.next(), i.next(), i.next(), i.return("r")] };
  for (const o in orders) for (const cancel of ["takes", "throws"]) for (const end of ["close", "error"]) {
    const log = [], s = make(cancel, log, end), got = await Promise.all(orders[o](s.values()).map(settle));
    rows.push(`${o}, cancel ${cancel}, ${end} | ${got.join("; ")}, ${log}, ${await after(s)}`);
  }
  {
    let c;
    const log = [], s = new ReadableStream({ start(k) { c = k; }, cancel(e) { log.push("cancel " + show(e)); } }), it = s.values();
    const got = [it.next(), it.next(), it.return("r"), it.next()].map(settle);
    c.enqueue(1);
    await 0;
    log.push("locked " + s.locked);
    c.enqueue(2);
    rows.push(`waiting | ${(await Promise.all(got)).join("; ")}, ${log}, ${await after(s)}`);
  }
  const overlaps = {
    "a next from the first's reaction": (i, note) => { const a = i.next(); note("a", a); a.then(() => note("d", i.next())); note("b", i.next()); note("c", i.next()); },
    "calls while a return's cancel runs": (i, note) => { note("return", i.return("r")); note("next", i.next()); note("return 2", i.return("s")); },
  };
  for (const o in overlaps) {
    const log = [], turn = () => new Promise((r) => setTimeout(r, 0));
    let n = 0;
    const s = new ReadableStream({ pull(c) { c.enqueue(++n); }, async cancel(e) { log.push("cancel " + e); await turn(); await turn(); log.push("cancelled"); } }, { highWaterMark: 0 });
    overlaps[o](s.values(), (name, p) => settle(p).then((r) => log.push(name + " " + r)));
    for (let i = 0; i < 8; i++) await turn();
    rows.push(`${o} | ${log}, ${s.locked ? "locked" : "free"}`);
  }
  const it = new ReadableStream().values();
  rows.push([it[Symbol.asyncIterator]() === it, Object.getPrototypeOf(async function* () {}.prototype.__proto__).isPrototypeOf(it)].join());
  try { const s = new ReadableStream(); s.getReader(); s.values(); } catch (e) { rows.push(e.name); }
  console.log(rows.join("\n"));
})();
