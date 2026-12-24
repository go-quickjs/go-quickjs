// How a stream's failure, end and cancel reach whoever waits: through tee's
// branches, a pipe, a size that ends the stream, and the promises a reader and a
// writer gave before.
(async () => {
  const turn = () => new Promise((r) => setTimeout(r, 0));
  const turns = async () => { for (let i = 0; i < 4; i++) await turn(); };
  const text = (v) => v instanceof Error ? v.name + (v.mine ? " " + v.message : "") : typeof v === "object" && v !== null && "done" in v ? JSON.stringify([v.value, v.done]) : JSON.stringify(v) ?? "undefined";
  const mine = (m) => Object.assign(new Error(m), {mine: true});
  // Of each promise what it settles with, or that it does not.
  const ends = async (what, make) => {
    let said;
    try {
      const promises = await make();
      said = promises.map(() => "waits");
      promises.forEach((p, i) => p.then((v) => { said[i] = text(v); }, (e) => { said[i] = "! " + text(e); }));
      await turns();
    } catch (e) { said = ["throws " + text(e)]; }
    console.log(what + ": " + said.join(", "));
  };
  const readable = (source = {}, strategy) => { let c; const s = new ReadableStream({start(k) { c = k; }, ...source}, strategy); return [s, c]; };
  const readers = (s) => s.tee().map((b) => b.getReader());

  // tee
  await ends("tee, the source fails while no branch reads", async () => {
    const [s, c] = readable(), [a, b] = readers(s);
    c.enqueue(1); c.enqueue(2);
    await turns();
    c.error(mine("boo"));
    return [a.closed, b.closed, a.read(), b.read()];
  });
  await ends("tee, pull throws", () => {
    const [s] = readable({start(c) { c.enqueue("a"); c.enqueue("b"); }, pull() { throw mine("boo"); }}), [a, b] = readers(s);
    return [a.read(), a.read(), b.read(), a.closed, b.closed];
  });
  await ends("tee, one is cancelled", async () => { const [s, c] = readable(), [a, b] = readers(s); const p = a.cancel(1); await turns(); return [p, a.closed, b.closed]; });
  await ends("tee, one is cancelled, then the source ends", () => { const [s, c] = readable(), [a, b] = readers(s), p = a.cancel(1); c.close(); return [p, b.read(), b.closed]; });
  await ends("tee, one is cancelled, then the source fails", () => { const [s, c] = readable(), [a, b] = readers(s), p = a.cancel(1); c.error(mine("boo")); return [p, b.read(), b.closed]; });
  for (const [how, cancel] of [["ends", (r) => {}], ["throws", () => { throw mine("boo"); }], ["waits", () => new Promise(() => {})]]) {
    await ends("tee, both are cancelled, and the source's cancel " + how, async () => {
      let given;
      const [s] = readable({cancel(r) { given = r; return cancel(r); }}), [a, b] = readers(s), p = a.cancel(1);
      await turns();
      const q = b.cancel(2);
      return [p, q, Promise.resolve(given)];
    });
  }

  // A size that ends the stream leaves its chunk unread.
  for (const how of ["close", "error"]) {
    await ends("size calls " + how, () => { const [s, c] = readable({}, {size() { c[how](mine("boo")); return 1; }}); c.enqueue("a"); const r = s.getReader(); return [r.read(), r.closed]; });
    await ends("a transform's size calls " + (how === "close" ? "terminate" : how), async () => {
      let c;
      const t = new TransformStream({start(k) { c = k; }}, undefined, {size() { how === "close" ? c.terminate() : c.error(mine("boo")); return 1; }, highWaterMark: Infinity});
      const w = t.writable.getWriter(), p = w.write("a"), r = t.readable.getReader();
      await turns();
      return [p, r.read(), w.closed];
    });
  }
  await ends("size fails the stream, then throws", () => {
    let c;
    new TransformStream({start(k) { c = k; k.enqueue(1); }}, undefined, {size() { c.error(mine("first")); throw mine("second"); }});
    return [];
  });
  await ends("what is left of 1e-16 and 1", async () => { const [s, c] = readable({}, {size: (n) => n, highWaterMark: 0}), r = s.getReader(); c.enqueue(1e-16); c.enqueue(1); await r.read(); await r.read(); return [Promise.resolve(Object.is(c.desiredSize, 0) || c.desiredSize)]; });

  // One side of a TransformStream ends before it has started.
  const transform = () => { let c; const t = new TransformStream({start(k) { c = k; }}); return [t, c]; };
  await ends("cancel, then error", () => { const [t, c] = transform(), p = t.readable.cancel(mine("cancel")); c.error(mine("boo")); return [p, t.writable.getWriter().closed]; });
  await ends("cancel, then terminate", () => { const [t, c] = transform(), p = t.readable.cancel(mine("cancel")); c.terminate(); return [p, t.writable.getWriter().closed]; });
  await ends("abort, then cancel", () => { const [t] = transform(), w = t.writable.getWriter(), p = w.abort(mine("abort")); return [p, t.readable.cancel(mine("cancel")), w.closed]; });

  // The promises a writer gave are those that settle.
  await ends("ready of a full stream that fails", async () => {
    const s = new WritableStream({write(n) { return n === 1 ? turn() : Promise.reject(mine("boo")); }}), w = s.getWriter();
    w.write(1).catch(() => {});
    const ready = w.ready;
    await w.write(2).catch(() => {});
    return [ready, Promise.resolve(ready === w.ready)];
  });
  await ends("ready of a full stream let go of", () => { const w = new WritableStream({}, {highWaterMark: 0}).getWriter(), {ready, closed} = w; w.releaseLock(); return [ready, closed, Promise.resolve(ready === w.ready && closed === w.closed)]; });
  await ends("ready of one with room let go of", () => { const w = new WritableStream().getWriter(), {ready, closed} = w; w.releaseLock(); return [ready, w.ready, closed, Promise.resolve(ready === w.ready)]; });
  await ends("closed, let go of while the abort goes on", async () => {
    let done;
    const s = new WritableStream({abort() { return new Promise((r) => { done = r; }); }}), w = s.getWriter(), {closed} = w;
    await w.ready; await turns();
    const p = w.abort(mine("abort"));
    await turns();
    w.releaseLock();
    const same = closed === w.closed;
    done();
    return [p, closed, Promise.resolve(same)];
  });

  // A pipe
  const options = (thrower) => {
    const read = [], o = {};
    for (const k of ["signal", "preventClose", "preventCancel", "preventAbort"]) Object.defineProperty(o, k, {get() { read.push(k); if (k === thrower) throw mine(k); }});
    return [o, read];
  };
  for (const thrower of ["none", "preventAbort", "preventCancel", "preventClose", "signal"]) {
    await ends("pipeTo's options, " + thrower + " throws", () => { const [o, read] = options(thrower), p = new ReadableStream().pipeTo(new WritableStream(), o); return [p, Promise.resolve(read.join(" "))]; });
    await ends("pipeThrough's options, " + thrower + " throws", () => { const [o, read] = options(thrower); new ReadableStream().pipeThrough(new TransformStream(), o); return [Promise.resolve(read.join(" "))]; });
  }
  for (const signal of [null, 0, true, "x", {}]) {
    await ends("pipeTo, the signal " + JSON.stringify(signal), () => [new ReadableStream().pipeTo(new WritableStream(), {signal})]);
    await ends("pipeThrough, the signal " + JSON.stringify(signal), () => { new ReadableStream().pipeThrough(new TransformStream(), {signal}); return []; });
  }

  // What is locked, or is no stream, is refused at once.
  const locked = (s) => { s.getReader ? s.getReader() : s.getWriter(); return s; };
  await ends("pipeThrough of a locked stream", () => { locked(new ReadableStream()).pipeThrough(new TransformStream()); return []; });
  await ends("pipeThrough to a locked one", () => { new ReadableStream().pipeThrough({readable: new ReadableStream(), writable: locked(new WritableStream())}); return []; });
  await ends("pipeThrough to no stream", () => { new ReadableStream().pipeThrough({readable: new ReadableStream(), writable: {}}); return []; });
  await ends("pipeThrough from no stream", () => { new ReadableStream().pipeThrough({readable: {}, get writable() { throw mine("read"); }}); return []; });
  await ends("pipeTo no stream", () => { const s = new ReadableStream(), p = s.pipeTo({}); return [p, Promise.resolve(s.locked)]; });
})();
