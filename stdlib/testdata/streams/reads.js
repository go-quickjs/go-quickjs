// What a stream's constructors read of what they are given, and when: each
// property once, in Node's order, and the methods no more once it is made.
(async () => {
  const log = [];
  const seen = (name, props) => {
    const o = {};
    for (const k in props) Object.defineProperty(o, k, {enumerable: true, get() { log.push(name + "." + k); return props[k]; }});
    return o;
  };
  const f = (name) => () => { log.push(name + "()"); };
  const strategy = (name) => seen(name, {
    highWaterMark: {valueOf() { log.push(name + ".highWaterMark as a number"); return 2; }},
    size: () => { log.push(name + ".size()"); return 1; },
  });
  const source = (pull = f("pull")) => seen("source", {start: f("start"), pull, cancel: f("cancel")});
  const sink = () => seen("sink", {start: f("start"), write: f("write"), close: f("close"), abort: f("abort")});
  const transformer = () => seen("transformer", {start: f("start"), transform: f("transform"), flush: f("flush"), cancel: f("cancel")});
  const turn = () => new Promise((r) => setTimeout(r, 0));
  const say = async (what, step) => {
    log.length = 0;
    let made;
    try { made = await step(); } catch (e) { log.push(e.name); }
    await turn();
    console.log(what + ": " + (log.join(", ") || "nothing"));
    return made;
  };

  const r = await say("a ReadableStream", () => ({s: new ReadableStream(source((c) => { log.push("pull()"); c.enqueue(1); }), strategy("strategy"))}));
  const reader = r.s.getReader();
  await say("two reads", async () => { await reader.read(); await reader.read(); });
  await say("its cancel", () => reader.cancel());
  await say("a ReadableStream, no strategy", () => ({s: new ReadableStream(source())}));
  await say("a ReadableStream, null for one", () => ({s: new ReadableStream(source(), null)}));

  const w = await say("a WritableStream", () => ({s: new WritableStream(sink(), strategy("strategy"))}));
  const writer = w.s.getWriter();
  await say("two writes", async () => { await writer.write(1); await writer.write(2); });
  await say("its close", () => writer.close());
  const a = await say("another", () => ({s: new WritableStream(sink())}));
  await say("its abort", () => a.s.abort());

  const t = await say("a TransformStream", () => ({s: new TransformStream(transformer(), strategy("writable"), strategy("readable"))}));
  const side = t.s.writable.getWriter();
  t.s.readable.getReader().read();
  await say("a write to it", () => side.write(1));
  await say("its close", () => side.close());

  await say("marks below 0", async () => { log.push((() => { try { new ReadableStream({}, {highWaterMark: -1}); } catch (e) { return e.name; } })(), (() => { try { new WritableStream({}, {highWaterMark: NaN}); } catch (e) { return e.name; } })()); });
})();
