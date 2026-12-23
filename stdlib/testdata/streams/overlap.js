// The calls of a stream's iterator made one over another: a row for each
// sequence of calls, chunks, ends and turns, what each call was answered,
// then what the source was told, and whether the stream is let go of. The
// answers in overlap.txt are those of the standard's steps, written out in
// standard, over Node's streams; "standard" as an argument has the script
// print them.
"use strict";
const byTheBook = globalThis.process && process.argv.includes("standard");

// standard is Web IDL's asynchronous iterator with the streams standard's
// steps: a call waits for the one before it unless that one has been
// answered, which a job of its own finds.
function standard(stream, preventCancel) {
  const reader = stream.getReader();
  let ongoing = null, finished = false;
  const finish = () => { finished = true; reader.releaseLock(); };
  const nextSteps = () => finished ? Promise.resolve({value: undefined, done: true}) : reader.read().then(
    ({value, done}) => { ongoing = null; if (done) finish(); return {value, done}; },
    (e) => { ongoing = null; finish(); throw e; });
  const returnSteps = (value) => {
    if (finished) return Promise.resolve({value, done: true});
    const cancelled = preventCancel ? Promise.resolve() : reader.cancel(value);
    finish();
    return cancelled.then(() => ({value, done: true}));
  };
  const after = (steps) => ongoing = ongoing ? ongoing.then(steps, steps) : steps();
  return {next: () => after(nextSteps), return: (value) => after(() => returnSteps(value))};
}

const turn = () => new Promise((r) => globalThis.setImmediate ? setImmediate(r) : setTimeout(r, 0));
const show = (r) => (r.done ? "done " : "") + r.value;

// run is the row of ops: n is next, r return, w a turn's end; a chunk, a
// close and an error are +, x and !, and a refused one "refused". An N is a
// next whose answer calls next again.
async function run(ops, preventCancel) {
  const log = [], answers = [];
  let controller, chunks = 0;
  const stream = new ReadableStream({start(c) { controller = c; }, cancel(e) { log.push("cancel " + e); }});
  const it = byTheBook ? standard(stream, preventCancel) : stream.values({preventCancel});
  const note = (promise) => {
    const call = answers.push("waits") - 1;
    promise.then((r) => { answers[call] = show(r); }, (e) => { answers[call] = "!" + (e.name === "Error" ? e.message : e.name); });
    return promise;
  };
  for (const op of ops) {
    try {
      switch (op) {
        case "n": note(it.next()); break;
        case "N": note(it.next()).then(() => { note(it.next()); }, () => {}); break;
        case "r": note(it.return("R" + answers.length)); break;
        case "+": controller.enqueue("abcdefghijklmnopqrstuvwxyz"[chunks++]); break;
        case "x": controller.close(); break;
        case "!": controller.error(new Error("E")); break;
        case "w": await turn(); break;
      }
    } catch { log.push("refused"); }
  }
  await turn(); await turn();
  return `${ops}${preventCancel ? " kept" : ""} | ${answers.join(", ")} | ${log.concat(stream.locked ? "locked" : "free").join(", ")}`;
}

// What was wrong once, and each kind of end with a next and a return behind
// it.
const fixed = ["nn+nw++", "nn+rw+", "nn++nw+", "+nwnn+nw++", "+nwnn+rw+", "nnxn", "nnxr", "nn!n", "nn!r", "nrn", "nrr", "nnrnw+", "nnrw+n+", "Nnn+w+w+w+",
  "++nn", "+nnw+", "n+n+", "n+nw+rw+", "+nrw"];

// ops is a random sequence. By the standard a call made in the turn an
// earlier one was answered in waits for that one, for a job of its own; a
// stream here has it wait where other calls do, and otherwise ask at once,
// for the job would cost every turn of a loop. So a next then has the
// source's chunk where an error in the same turn would have dropped it, and
// one before a next the answer's reaction makes; and a return cancels
// before the source's next chunk, which is refused. No random sequence has
// such a call: the turn ends before it. Nor has one an end in the turn of an
// answer whose reaction asks again: two reads then meet the end, the second
// of a reader let go of, which the standard takes not to happen. To know
// both, ops follows the calls waiting, the chunks not yet read and the calls
// the answers make again.
let seed = 20261223;
const random = (n) => (seed = Math.imul(seed, 1103515245) + 12345 >>> 0, (seed >>> 16) % n);
function ops() {
  let s = "", waiting = [], chunks = 0, over = false, answered = false, again = 0;
  const answer = (op) => { answered = true; if (op === "N") again++; };
  const ask = (op) => { if (over) answer(op); else if (chunks > 0) { chunks--; answer(op); } else waiting.push(op); };
  const end = () => { over = true; waiting.splice(0).forEach(answer); };
  const ends = () => { if (waiting[0] === "r") end(); }; // a return whose turn it is
  const turns = () => {
    s += "w";
    while (again > 0) { again--; ask("n"); }
    answered = false;
  };
  for (let i = 4 + random(9); i > 0; i--) {
    const op = "nnnnnNrr++++++wwwwx!"[random(20)];
    if ("nNr".includes(op) && waiting.length === 0 && answered) turns();
    if ("x!".includes(op) && again > 0) turns();
    if (op === "w") { turns(); continue; }
    s += op;
    if (op === "n" || op === "N") ask(op);
    else if (op === "r") { waiting.push(op); ends(); }
    else if (op !== "+") end();
    else if (!over) { if (waiting.length > 0) { answer(waiting.shift()); ends(); } else chunks++; }
  }
  return s;
}
(async () => {
  for (const s of fixed) for (const kept of [false, true]) console.log(await run(s, kept));
  for (let i = 0; i < 400; i++) console.log(await run(ops(), random(4) === 0));
})();
