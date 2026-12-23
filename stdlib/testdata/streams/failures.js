// What each side of a stream comes to where a step of it fails, is cancelled
// or is aborted: a row for each case, of what each promise settled with.
// failures.txt is Node's output, which TestStreamFailures holds.
"use strict";
// sleep takes n turns of a timer, so that what takes fewer is over first
// however late the timers of a busy machine are.
const sleep = async (n) => { while (n-- > 0) await new Promise((r) => setTimeout(r, 15)); };
const own = new WeakSet();
const err = (m) => { const e = new Error(m); own.add(e); return e; };
const show = (v) => v instanceof Error ? (own.has(v) ? v.message : v.name)
  : v && typeof v === "object" && "done" in v ? (v.done ? "end" : "chunk " + v.value) : Array.isArray(v) ? "[" + v.map(show) + "]" : String(v);
async function outcome(all) {
  const s = {};
  for (const k in all) {
    s[k] = "pending";
    Promise.resolve(all[k]).then((v) => { s[k] = show(v); }, (e) => { s[k] = "!" + show(e); });
  }
  await sleep(4);
  return Object.keys(s).map((k) => k + " " + s[k]).join(", ");
}
const cases = {};
const ways = { throws: () => { throw err("boom"); }, rejects: async () => { throw err("boom"); }, late: async () => { await sleep(1); throw err("boom"); } };

for (const way in ways) for (const method of ["start", "transform", "flush", "cancel"]) {
  const make = () => new TransformStream({ [method]() { return ways[way](); } });
  const name = "TransformStream, " + method + " " + way + ": ";
  const sides = () => { const t = make(); return [t.readable.getReader(), t.writable.getWriter()]; };
  cases[name + "write and close"] = () => {
    const [r, w] = sides(), ready = w.ready;
    return { read: r.read(), write: w.write("a"), close: w.close(), then: r.read(), reader: r.closed, writer: w.closed, ready };
  };
  if (way === "throws" && method === "start") continue;
  cases[name + "close"] = () => { const [r, w] = sides(); return { close: w.close(), read: r.read(), reader: r.closed, writer: w.closed }; };
  cases[name + "cancel"] = async () => {
    const [r, w] = sides();
    await sleep(2);
    const cancel = r.cancel(err("why"));
    cancel.catch(() => {});
    await sleep(2);
    return { cancel, reader: r.closed, writer: w.closed, ready: w.ready, write: w.write("a"), read: r.read() };
  };
  cases[name + "abort"] = async () => {
    const [r, w] = sides();
    await sleep(2);
    const abort = w.abort(err("why"));
    abort.catch(() => {});
    await sleep(2);
    return { abort, reader: r.closed, writer: w.closed, ready: w.ready, write: w.write("a"), read: r.read() };
  };
  cases[name + "pipe"] = async () => {
    const t = make(), log = [];
    const from = new ReadableStream({ start(c) { c.enqueue(1); c.enqueue(2); c.close(); }, cancel(e) { log.push("cancel " + show(e)); } });
    const to = new WritableStream({ write(c) { log.push(c); }, close() { log.push("close"); }, abort(e) { log.push("abort " + show(e)); } });
    const into = from.pipeTo(t.writable), out = t.readable.pipeTo(to);
    await Promise.allSettled([into, out]);
    return { into, out, log, locked: [from.locked, t.writable.locked, t.readable.locked, to.locked] };
  };
  cases[name + "pipeThrough"] = async () => {
    const got = [];
    try { for await (const x of new ReadableStream({ start(c) { c.enqueue(1); c.close(); } }).pipeThrough(new TransformStream()).pipeThrough(make()).pipeThrough(new TransformStream())) got.push(x); }
    catch (e) { got.push("!" + show(e)); }
    return { got };
  };
}

// What waits, and what a controller's own error and terminate do.
for (const [name, t] of Object.entries({
  identity: {}, drops: { transform() {} }, ends: { transform(c, k) { k.enqueue(c); k.terminate(); } }, fails: { transform(c, k) { k.error(err("own")); } },
  failsFirst: { start(k) { k.error(err("own")); } }, failsLast: { flush(k) { k.error(err("own")); } }, late: { transform(c, k) { k.terminate(); k.enqueue(c); } },
})) cases["TransformStream, " + name] = async () => {
  const s = new TransformStream(t), w = s.writable.getWriter(), size = w.desiredSize, ready = w.ready, write = w.write("a"), close = w.close();
  write.catch(() => {}), close.catch(() => {});
  await sleep(1);
  const unread = await outcome({ write, close });
  const r = s.readable.getReader();
  return { size, ready, unread: "(" + unread + ")", read: r.read(), then: r.read(), write, close, writer: w.closed };
};

const acts = { write: (w) => w.write("a"), close: (w) => w.close(), abort: (w) => w.abort(err("why")), again: (w) => w.abort(err("again")), wait: () => sleep(1), release: (w) => w.releaseLock() };
for (const [method, order] of [["none", "write close"], ["none", "write abort"], ["none", "write write abort again"], ["none", "write release"], ["none", "close close"], ["start", "write close"], ["start", "abort write"],
  ["write", "write write close"], ["write", "write wait close"], ["write", "write abort"], ["close", "write close"], ["close", "close abort"], ["close", "close wait abort"], ["abort", "write abort again"], ["abort", "wait abort close"]]) {
  cases["WritableStream, " + method + " rejects: " + order] = async () => {
    const log = [], sink = { write(c) { log.push(c); }, close() { log.push("close"); }, abort(e) { log.push("abort " + show(e)); } }, was = sink[method];
    let signal;
    sink.start = (c) => { signal = c.signal; };
    if (method !== "none") { const start = sink.start; sink[method] = (...a) => { (method === "start" ? start : was)(...a); return ways.late(); }; }
    const w = new WritableStream(sink).getWriter(), out = { ready: w.ready, closed: w.closed };
    let n = 0;
    for (const a of order.split(" ")) {
      const p = acts[a](w);
      if (a === "wait") await p;
      else if (p) { p.catch(() => {}); out[a + ++n] = p; }
    }
    await sleep(3);
    return { ...out, now: w.ready, log, aborted: signal.aborted };
  };
}

const sources = { ends: (c) => { c.enqueue(1); c.enqueue(2); c.close(); }, fails: (c) => { c.enqueue(1); sleep(1).then(() => c.error(err("source"))); }, waits: (c) => { c.enqueue(1); } };
const sinks = { takes: {}, slow: { write: () => sleep(1) }, fails: { write() { throw err("sink"); } }, failsLast: { close() { throw err("sink"); } } };
for (const from in sources) for (const to in sinks) for (const how of ["", "keep", "signal"]) {
  if (from === "waits" && to !== "fails" && how !== "signal") continue;
  cases["pipeTo, " + from + " into " + to + " " + how] = async () => {
    const log = [], sink = {}, ac = new AbortController();
    for (const m of ["write", "close", "abort"]) sink[m] = (x) => { log.push(m === "write" ? x : m === "abort" ? "abort " + show(x) : m); return sinks[to][m] ? sinks[to][m](x) : undefined; };
    const a = new ReadableStream({ start: sources[from], cancel(e) { log.push("cancel " + show(e)); } }), b = new WritableStream(sink);
    if (how === "signal") from === "waits" ? sleep(3).then(() => ac.abort(err("signal"))) : ac.abort(err("signal"));
    const pipe = a.pipeTo(b, how === "keep" ? { preventClose: true, preventAbort: true, preventCancel: true } : { signal: ac.signal });
    pipe.catch(() => {});
    await sleep(6);
    return { pipe, log, locked: [a.locked, b.locked], from: a.locked || a.getReader().closed, to: b.locked || b.getWriter().closed };
  };
}

const chunk = { "throws": () => { throw err("size"); }, NaN: () => NaN, "-1": () => -1 };
for (const size in chunk) cases["a size that is " + size] = () => {
  const w = new WritableStream({}, { size: chunk[size] }).getWriter(), t = new TransformStream({}, {}, { size: chunk[size], highWaterMark: 1 }), tw = t.writable.getWriter();
  const write = tw.write("a");
  return { write: w.write("a"), closed: w.closed, through: write, reader: sleep(1).then(() => t.readable.getReader().closed) };
};
cases["start throws"] = () => { try { new ReadableStream({ start() { throw err("boom"); } }); } catch (e) { return { threw: show(e) }; } };
cases["a reader let go of"] = () => {
  const s = new ReadableStream(), r = s.getReader(), read = r.read(), closed = r.closed;
  r.releaseLock();
  return { read, closed, then: r.read(), locked: s.locked };
};

(async () => {
  const rows = await Promise.all(Object.keys(cases).map(async (n) => {
    try { return n + " | " + await outcome(await cases[n]()); } catch (e) { return n + " | threw " + show(e); }
  }));
  console.log(rows.join("\n"));
})();
