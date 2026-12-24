// What an abort says, and to whom: the signal's reason, its event, and what each
// wait that takes a signal rejects with; a signal of several, and one of a time.
(async () => {
  const events = await import("events"), timers = await import("timers/promises");
  const say = (e) => e instanceof Error
    ? [e.constructor.name, e.name, e.code, JSON.stringify(e.message), e instanceof DOMException, "cause" in e ? "cause: " + say(e.cause) : "no cause"].join(" ")
    : e === null ? "null" : typeof e === "undefined" ? "undefined" : typeof e + " " + JSON.stringify(e);
  const row = (what, said) => console.log(what + ": " + said);
  const caught = (f) => { try { return "gives " + say(f()); } catch (e) { return "throws " + say(e); } };
  const settled = (make) => {
    let p, id;
    try { p = make(); } catch (e) { return "throws " + say(e); }
    const waits = new Promise((r) => { id = setTimeout(r, 2000, "waits"); });
    return Promise.race([p.then((v) => "gives " + say(v), (e) => "! " + say(e)), waits]).finally(() => clearTimeout(id));
  };
  const aborted = (signal) => new Promise((r) => {
    const id = setTimeout(r, 2000);
    signal.addEventListener("abort", () => { clearTimeout(id); r(); });
  });
  const emitter = () => new events.EventEmitter();

  const reasons = {none: [], undefined: [undefined], null: [null], 0: [0], "\"\"": [""], error: [new RangeError("mine")], text: ["why"]};
  for (const name in reasons) {
    const c = new AbortController(), {signal} = c, given = [];
    signal.addEventListener("abort", (e) => given.push([e.type, e.isTrusted, e.target === signal, signal.aborted].join()));
    signal.onabort = () => given.push("on");
    if (name === "none") row("before", signal.aborted + ", " + say(signal.reason) + ", " + caught(() => signal.throwIfAborted()));
    c.abort(...reasons[name]);
    const {reason} = signal;
    c.abort("again");
    row(name + ", reason", say(reason) + ", kept " + (reason === signal.reason) + ", " + given.join(" "));
    let thrown;
    try { signal.throwIfAborted(); thrown = "none"; } catch (e) { thrown = e; }
    row(name + ", throwIfAborted throws it", thrown === reason);
    const s = AbortSignal.abort(...reasons[name]);
    row(name + ", AbortSignal.abort", s.aborted + " " + say(s.reason));
    const waits = {
      "setTimeout": (signal) => timers.setTimeout(3000, 1, {signal}),
      "setImmediate": (signal) => timers.setImmediate(1, {signal}),
      "scheduler.wait": (signal) => timers.scheduler.wait(3000, {signal}),
      "setInterval": async (signal) => { for await (const _ of timers.setInterval(3000, 1, {signal})); },
      "once": (signal) => events.once(emitter(), "x", {signal}),
      "once, of a target": (signal) => events.once(new EventTarget(), "x", {signal}),
      "fetch": (signal) => fetch("http://127.0.0.1:1/", {signal}),
      "fetch of a request": (signal) => fetch(new Request("http://127.0.0.1:1/", {signal})),
      "pipeTo": (signal) => new ReadableStream().pipeTo(new WritableStream(), {signal}),
    };
    for (const wait in waits) {
      const early = settled(() => waits[wait](s)), c = new AbortController(), late = settled(() => waits[wait](c.signal));
      c.abort(...reasons[name]);
      const said = await early;
      row(name + ", " + wait, said + (said === await late ? "" : ", during " + await late));
    }
  }
  {
    const s = AbortSignal.abort(), e = await fetch("http://127.0.0.1:1/", {signal: s}).catch((e) => e);
    row("fetch rejects with the reason itself", e === s.reason);
    row("printed", String(s.reason));
  }

  // The writer's own signal.
  for (const why of [[], ["why"]]) {
    let signal;
    const w = new WritableStream({start(c) { signal = c.signal; }}).getWriter();
    w.closed.catch(() => {});
    w.abort(...why);
    row("a sink's signal", signal.aborted + " " + say(signal.reason));
  }

  // A tick's own abort, and one before the first.
  {
    const c = new AbortController();
    let n = 0;
    row("setInterval, aborted in its loop", await settled(async () => { for await (const v of timers.setInterval(1, 7, {signal: c.signal})) { n += v; if (n === 14) c.abort(); } }) + " after " + n);
    row("setInterval, aborted and never begun", JSON.stringify(await timers.setInterval(1, 7, {signal: c.signal}).return(3)));
  }

  // Nothing listens after once has settled.
  {
    const left = (e) => e.listenerCount("x") + " " + e.listenerCount("error");
    const a = emitter(), b = emitter(), d = emitter(), c = new AbortController();
    const one = events.once(a, "x"); a.emit("x", 1, 2);
    row("once", JSON.stringify(await one) + ", listeners " + left(a));
    const two = settled(() => events.once(b, "x")); b.emit("error", new RangeError("mine"));
    row("once, an error", await two + ", listeners " + left(b));
    const three = settled(() => events.once(d, "x", {signal: c.signal})); c.abort();
    row("once, aborted", await three + ", listeners " + left(d));
    const four = events.once(d, "error"); d.emit("error", 5);
    row("once of error", JSON.stringify(await four) + ", listeners " + left(d));
    const target = new EventTarget(), five = events.once(target, "x"); target.dispatchEvent(new Event("x"));
    row("once of a target", (await five)[0].type);
  }

  // What is no signal, and what are no options.
  for (const bad of [null, 1, "x", {}]) {
    for (const [name, wait] of Object.entries({
      "setTimeout": (o) => timers.setTimeout(1, 1, o),
      "setImmediate": (o) => timers.setImmediate(1, o),
      "setInterval": async (o) => { for await (const _ of timers.setInterval(1, 1, o)) return 1; },
      "once": (o) => events.once(emitter(), "x", o),
    })) {
      row(name + ", the signal " + JSON.stringify(bad), await settled(() => wait({signal: bad})));
      if (bad === null || typeof bad !== "object") row(name + ", the options " + JSON.stringify(bad), await settled(() => wait(bad)));
    }
  }
  for (const bad of [1, "x"]) row("fetch, the signal " + bad, (await settled(() => fetch("http://127.0.0.1:1/", {signal: bad}))).slice(0, 20));
  row("a null signal over a request's", (await settled(() => fetch(new Request("http://127.0.0.1:1/", {signal: AbortSignal.abort(4)}), {signal: null}))).slice(0, 37));

  // AbortSignal.timeout
  {
    const t = AbortSignal.timeout(1), given = [];
    row("timeout, before", t.aborted + " " + say(t.reason));
    t.onabort = (e) => given.push(e.type, e.isTrusted);
    await aborted(t);
    row("timeout", t.aborted + " " + say(t.reason) + " " + given);
    const s = AbortSignal.timeout(5);
    row("timeout, a wait", await settled(() => timers.setTimeout(3000, 1, {signal: s})));
    const p = AbortSignal.timeout(5);
    row("timeout, a pipe", await settled(() => new ReadableStream().pipeTo(new WritableStream(), {signal: p})));
    for (const bad of [undefined, null, "5", -1, 1.5, NaN, Infinity, 4294967296]) {
      let said;
      try { AbortSignal.timeout(bad); said = "made"; } catch (e) { said = e.name + " " + e.code; }
      row("timeout of " + bad, said);
    }
  }

  // AbortSignal.any
  {
    const a = new AbortController(), b = new AbortController(), s = AbortSignal.any([a.signal, b.signal]), order = [];
    a.signal.addEventListener("abort", () => order.push("a"));
    s.addEventListener("abort", (e) => order.push("any " + e.isTrusted + " " + (e.target === s)));
    b.signal.addEventListener("abort", () => order.push("b, and any is aborted: " + s.aborted));
    row("any, before", s.aborted + " " + say(s.reason) + " " + (s instanceof AbortSignal));
    b.abort();
    a.abort("late");
    row("any", s.aborted + " " + say(s.reason) + ", its source's " + (s.reason === b.signal.reason) + ", " + order.join(", "));
    row("any, one aborted already", say(AbortSignal.any([new AbortController().signal, AbortSignal.abort("x"), AbortSignal.abort("y")]).reason));
    row("any of none", AbortSignal.any([]).aborted);
    row("any of a set", say(AbortSignal.any(new Set([AbortSignal.abort(3)])).reason));
    const c = new AbortController(), nested = AbortSignal.any([AbortSignal.any([c.signal]), AbortSignal.any([c.signal]), c.signal]);
    let n = 0;
    nested.onabort = () => n++;
    c.abort(null);
    row("any of any", nested.aborted + " " + say(nested.reason) + ", events " + n);
    const t = AbortSignal.any([new AbortController().signal, AbortSignal.timeout(5)]);
    await aborted(t);
    row("any with a timeout", say(t.reason));
    const d = new AbortController(), of = AbortSignal.any([d.signal]), p = settled(() => fetch("http://127.0.0.1:1/", {signal: of}));
    d.abort("stop");
    row("any, a fetch", await p);
    for (const bad of [undefined, null, 1, "ab", {}, [1], [null], [{}]]) {
      let said;
      try { AbortSignal.any(bad); said = "made"; } catch (e) { said = e.name + " " + e.code; }
      row("any of " + JSON.stringify(bad), said);
    }
  }

  // An abort inside an abort's own event is none.
  {
    const c = new AbortController();
    c.signal.addEventListener("abort", () => c.abort("inner"));
    c.abort("outer");
    row("abort inside its event", say(c.signal.reason));
  }
})();
