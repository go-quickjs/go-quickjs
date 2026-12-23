// A pipe's writes beside its source's own steps, and what a reader and a writer
// are made of.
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

  const step = [];
  await ends("a pipe's write is not inside the source's enqueue", async () => {
    const [s, c] = readable({}, {highWaterMark: 0});
    s.pipeTo(new WritableStream({write(n) { step.push("write " + n); }}));
    await turns();
    for (const n of [1, 2]) { c.enqueue(n); step.push("enqueued " + n); }
    await turns();
    return [Promise.resolve(step.join(" "))];
  });
  await ends("nor inside a pull's", async () => {
    let n = 0;
    step.length = 0;
    new ReadableStream({pull(c) { if (++n > 3) { c.close(); return; } c.enqueue(n); step.push("enqueued " + n); }}, {highWaterMark: 0}).pipeTo(new WritableStream({write(n) { step.push("write " + n); }}));
    await turns();
    return [Promise.resolve(step.join(" "))];
  });
  await ends("a chunk made as the source ends is written", async () => {
    const [s, c] = readable({}, {highWaterMark: 0}), got = [], p = s.pipeTo(new WritableStream({write(n) { got.push(n); }, close() { got.push("closed"); }}));
    await turns();
    c.enqueue(1); c.close();
    await turns();
    return [p, Promise.resolve(got.join(" "))];
  });
  await ends("a chunk made as the source fails is written", async () => {
    const [s, c] = readable({}, {highWaterMark: 0}), got = [], p = s.pipeTo(new WritableStream({write(n) { got.push(n); }, abort(e) { got.push("aborted " + e.message); }}));
    p.catch(() => {});
    await turns();
    c.enqueue(1); c.error(mine("boo"));
    await turns();
    return [p, Promise.resolve(got.join(" "))];
  });

  const locked = (s) => { s.getReader ? s.getReader() : s.getWriter(); return s; };
  await ends("a reader of a locked stream", () => { new ReadableStreamDefaultReader(locked(new ReadableStream())); return []; });
  await ends("a reader of nothing", () => { new ReadableStreamDefaultReader({}); return []; });
  await ends("a writer of a locked stream", async () => {
    const s = new WritableStream(), w = s.getWriter();
    try { new WritableStreamDefaultWriter(s); return []; } catch (e) { return [Promise.resolve(e.name), w.write(1), Promise.resolve(s.locked)]; }
  });
})();
