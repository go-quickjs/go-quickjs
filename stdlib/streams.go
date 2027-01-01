package stdlib

import (
	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// Streams installs the web's streams: ReadableStream, WritableStream,
// TransformStream, the two queuing strategies, and the text streams.
//
// A stream is how a program handles something larger than memory, or something
// that arrives over time: bytes from a file, a response from a server, a
// transformation applied as the data goes past.
//
//	const upper = new TransformStream({
//	    transform(chunk, controller) { controller.enqueue(chunk.toUpperCase()) },
//	})
//	await source.pipeThrough(upper).pipeTo(sink)
//
//	for await (const chunk of response.body) { ... }
//
// All of it is script over promises and arrays -- a stream reaches nothing by
// itself, only what is plugged into either end -- so it needs no capability and
// is installed with the rest of the pure computation.
//
// What is here is the default reader, which is what nearly everything uses.
// There is no BYOB reader: it exists to let a reader supply the buffer a read
// fills, and nothing in this runtime can avoid the copy that saves.
func Streams(rt *quickjs.Runtime) error {
	if err := hostaccess.Usable(rt); err != nil {
		return err
	}
	api, err := evalWithHost(rt, "<streams>", streamsJS, quickjs.Value{})
	if err != nil {
		return err
	}
	names := []string{
		"ReadableStream", "ReadableStreamDefaultReader", "ReadableStreamDefaultController",
		"WritableStream", "WritableStreamDefaultWriter", "TransformStream",
		"ByteLengthQueuingStrategy", "CountQueuingStrategy",
		"TextEncoderStream", "TextDecoderStream",
	}
	exports := map[string]quickjs.Value{}
	for _, name := range names {
		v, err := api.Get(name)
		if err != nil {
			return err
		}
		if err := rt.Set(name, v); err != nil {
			return err
		}
		exports[name] = v
	}
	exports["default"] = api
	// node keeps them in a module as well, under the name the web gave them.
	if err := rt.SetModuleValues("stream/web", exports); err != nil {
		return err
	}
	return rt.SetModuleValues("node:stream/web", exports)
}

// streamsJS is the whole of it. Streams are promises and queues, and saying
// that in script is both shorter and closer to the standard than saying it in
// Go and handing the pieces over.
const streamsJS = `(function (host) {
  "use strict";
` + toTextJS + `
  const noop = () => {};

  // A promise with its settling functions kept: how a stream hands a value to
  // whoever asked for it before it had one.
  const deferred = () => Promise.withResolvers();

  // refuse rejects a deferred's promise that nobody need have asked for: its
  // rejection is no unhandled one.
  const refuse = (d, e) => { d.promise.catch(noop); d.reject(e); };
  const refused = (e) => { const d = deferred(); refuse(d, e); return d; };
  const granted = () => { const d = deferred(); d.resolve(undefined); return d; };

  // promised is a new promise of what a method gave, as the standard makes one:
  // it follows a promise of the program's two jobs later than that settles.
  const promised = (result) => { const d = deferred(); d.resolve(result); return d.promise; };

  const call = (fn, self, ...args) => {
    // A method the stream calls may be missing, may throw, or may return a
    // promise; all three become a promise here so the callers need not care.
    if (typeof fn !== "function") return Promise.resolve(undefined);
    try { return promised(fn.apply(self, args)); }
    catch (e) { return Promise.reject(e); }
  };
  const settled = Promise.resolve(undefined);

  // How much a strategy lets wait, by its highWaterMark, and what it counts a
  // chunk as, by its size: 1, where sizerOf gives nothing. What a constructor
  // is given it reads once, in the order Node does.
  const highWaterOf = (highWaterMark, otherwise) => {
    if (highWaterMark === undefined) return otherwise;
    const n = Number(highWaterMark);
    if (!(n >= 0)) throw new RangeError("a high water mark is a number of 0 or more");
    return n;
  };
  const sizerOf = (size) => typeof size === "function" ? (chunk) => Number(size(chunk)) : null;
  const checkSize = (n) => {
    if (!(n >= 0) || n === Infinity) throw new RangeError("a chunk's size is a finite number of 0 or more");
  };

  const asyncIteratorPrototype = Object.getPrototypeOf(Object.getPrototypeOf(async function* () {}).prototype);

  // --- ReadableStream -------------------------------------------------------

  // pipeOptions reads a pipe's options, each once, in the standard's order.
  const pipeOptions = (options) => {
    const {preventAbort, preventCancel, preventClose, signal} = options || {};
    if (signal !== undefined && (signal === null || typeof signal !== "object" || !("aborted" in signal))) {
      throw new TypeError("a pipe's signal is an AbortSignal");
    }
    return {preventAbort, preventCancel, preventClose, signal};
  };

  class ReadableStreamDefaultController {
    constructor(stream, source, strategy) {
      const {size, highWaterMark} = strategy || {};
      this._stream = stream;
      this._source = source;
      this._queue = [];
      this._queued = 0;
      this._hwm = highWaterOf(highWaterMark, 1);
      this._sizeOf = sizerOf(size);
      const {start, pull, cancel} = source;
      this._start = start;
      this._pull = pull;
      this._cancel = cancel;
      this._closeRequested = false;
      this._pulling = false;
      this._pullAgain = false;
      this._started = false;
      this._pulled = () => {
        this._pulling = false;
        if (this._pullAgain) {
          this._pullAgain = false;
          this._pullIfNeeded();
        }
      };
      this._pullFailed = (e) => { this._pulling = false; this.error(e); };
    }

    get desiredSize() {
      const state = this._stream._state;
      if (state === "errored") return null;
      if (state === "closed") return 0;
      return this._hwm - this._queued;
    }

    enqueue(chunk) {
      if (this._closeRequested) throw new TypeError("this stream is already closing");
      if (this._stream._state !== "readable") {
        throw new TypeError("this stream is not readable");
      }
      if (this._stream._reads.length > 0) {
        // Somebody is already waiting, so the chunk never joins the queue.
        this._stream._reads.shift().chunk(chunk);
      } else {
        let size = 1;
        if (this._sizeOf) {
          try { size = this._sizeOf(chunk); checkSize(size); }
          catch (e) { this.error(e); throw e; }
        }
        this._queue.push({chunk, size});
        this._queued += size;
      }
      this._pullIfNeeded();
    }

    close() {
      if (this._closeRequested) throw new TypeError("this stream is already closing");
      if (this._stream._state !== "readable") {
        throw new TypeError("this stream is not readable");
      }
      this._closeRequested = true;
      if (this._queue.length === 0) this._stream._close();
    }

    error(reason) { this._stream._error(reason); }

    _open() { return !this._closeRequested && this._stream._state === "readable"; }

    _shouldPull() {
      if (this._stream._state !== "readable" || this._closeRequested) return false;
      if (!this._started) return false;
      if (this._stream._reads.length > 0) return true;
      return this.desiredSize > 0;
    }

    _pullIfNeeded() {
      if (!this._shouldPull()) return;
      if (this._pulling) { this._pullAgain = true; return; }
      this._pulling = true;
      let p = settled;
      if (typeof this._pull === "function") {
        try { p = Promise.resolve(this._pull.call(this._source, this)); }
        catch (e) { p = Promise.reject(e); }
      }
      p.then(this._pulled, this._pullFailed);
    }

    _take() {
      const entry = this._queue.shift();
      this._queued -= entry.size;
      if (this._queued < 0) this._queued = 0;
      if (this._queue.length === 0 && this._closeRequested) this._stream._close();
      else this._pullIfNeeded();
      return entry.chunk;
    }
  }

  class ReadableStream {
    constructor(source = {}, strategy = {}) {
      host.cloneAs(this, "transfer");
      this._state = "readable";
      this._storedError = undefined;
      this._disturbed = false; // whether it has been read or cancelled
      this._reader = null;
      this._reads = [];
      this._controller = new ReadableStreamDefaultController(this, source || {}, strategy);

      // What start throws is the constructor's to throw; what it rejects
      // with is the stream's error.
      const controller = this._controller, {_start: start} = controller;
      promised(typeof start === "function" ? start.call(controller._source, controller) : undefined).then(() => {
        controller._started = true;
        controller._pullIfNeeded();
      }, (e) => this._error(e));
    }

    get locked() { return this._reader !== null; }

    getReader(options = {}) {
      if (options && options.mode === "byob") {
        throw new TypeError("this runtime has no byob reader; read without a mode");
      }
      return new ReadableStreamDefaultReader(this);
    }

    cancel(reason) {
      if (this._reader) {
        return Promise.reject(new TypeError("this stream is locked to a reader"));
      }
      return this._cancel(reason);
    }

    _cancel(reason) {
      this._disturbed = true;
      if (this._state === "closed") return Promise.resolve(undefined);
      if (this._state === "errored") return Promise.reject(this._storedError);
      this._controller._queue = [];
      this._controller._queued = 0;
      this._close();
      return call(this._controller._cancel, this._controller._source, reason).then(() => undefined);
    }

    _close() {
      if (this._state !== "readable") return;
      this._state = "closed";
      if (this._reader) this._reader._closedD.resolve(undefined);
      for (const r of this._reads.splice(0)) r.end();
    }

    _error(reason) {
      if (this._state !== "readable") return;
      this._state = "errored";
      this._storedError = reason;
      this._controller._queue = [];
      this._controller._queued = 0;
      if (this._reader) refuse(this._reader._closedD, reason);
      for (const r of this._reads.splice(0)) r.fail(reason);
    }

    // _read answers request, now or once there is something to answer with: by
    // its chunk, its end or its fail.
    _read(request) {
      this._disturbed = true;
      // A chunk whose size ended the stream is in the queue, and never read.
      if (this._state === "closed") request.end();
      else if (this._state === "errored") request.fail(this._storedError);
      else if (this._controller._queue.length > 0) request.chunk(this._controller._take());
      else {
        this._reads.push(request);
        this._controller._pullIfNeeded();
      }
    }

    // tee gives two streams that see the same chunks. A chunk is not copied,
    // so two branches that both write into what they are given will see each
    // other's changes; that is what the standard says too.
    tee() {
      const reader = this.getReader();
      const controllers = [];
      const cancelled = [false, false];
      const reasons = [undefined, undefined];
      let reading = false;
      // Both branches' cancels end together: as this stream's does, which only
      // the second one asks for, or once the stream has ended by itself.
      const over = deferred();
      const ended = () => { if (!cancelled[0] || !cancelled[1]) over.resolve(undefined); };

      const pull = () => {
        if (reading || controllers.length < 2) return undefined;
        reading = true;
        return reader.read().then(({value, done}) => {
          reading = false;
          if (done) {
            for (let i = 0; i < 2; i++) {
              if (!cancelled[i]) { try { controllers[i].close(); } catch (e) {} }
            }
            ended();
            return;
          }
          for (let i = 0; i < 2; i++) {
            if (!cancelled[i]) { try { controllers[i].enqueue(value); } catch (e) {} }
          }
        }, noop);
      };

      const branch = (i) => new ReadableStream({
        start: (c) => { controllers[i] = c; },
        pull,
        cancel: (reason) => {
          cancelled[i] = true;
          reasons[i] = reason;
          if (cancelled[0] && cancelled[1]) reader.cancel(reasons).then(over.resolve, over.reject);
          return over.promise;
        },
      });
      const one = branch(0), two = branch(1);
      // An error is both branches' at once, whether or not they are read.
      reader.closed.catch((e) => {
        controllers[0].error(e);
        controllers[1].error(e);
        ended();
      });
      return [one, two];
    }

    pipeThrough(transform, options = {}) {
      const {readable} = transform;
      if (!(readable instanceof ReadableStream)) throw new TypeError("a transform needs a ReadableStream as its readable side");
      const {writable} = transform;
      if (!(writable instanceof WritableStream)) throw new TypeError("a transform needs a WritableStream as its writable side");
      const how = pipeOptions(options);
      // The promise is not returned: piping through is about the readable end,
      // and a failure shows up there.
      this._pipe(writable, how).catch(noop);
      return readable;
    }

    async pipeTo(destination, options = {}) { return this._pipe(destination, pipeOptions(options)); }

    // _pipe ends with whichever side ends first: this stream's error aborts
    // the destination, the destination's error or end cancels this stream,
    // and this stream's end closes the destination, each once what was read
    // is written. It throws where either is locked.
    _pipe(destination, {preventClose, preventAbort, preventCancel, signal}) {
      if (!(destination instanceof WritableStream)) throw new TypeError("a pipe's destination is a WritableStream");
      if (this.locked) throw new TypeError("this stream is already locked to a reader");
      if (destination.locked) throw new TypeError("the destination is already locked to a writer");
      const source = this;
      const reader = source.getReader(), writer = destination.getWriter();
      let onAbort = null;
      return new Promise((resolve, reject) => {
        // unwritten counts what was read and is not yet written, or refused;
        // last is what waits for there to be none.
        let ending = false, unwritten = 0, last = null;
        const over = (finish) => {
          if (onAbort) signal.removeEventListener("abort", onAbort);
          writer.releaseLock();
          reader.releaseLock();
          finish();
        };
        // end does action, if there is one, and settles the pipe: with what
        // action fails with, or as finish does.
        const end = (action, finish) => {
          if (ending) return;
          ending = true;
          const act = () => {
            last = null;
            if (!action) over(finish);
            else action().then(() => over(finish), (e) => over(() => reject(e)));
          };
          if (destination._state !== "writable" || destination._closing()) act();
          else if (unwritten > 0) last = act;
          else settled.then(act);
        };
        const abort = (e) => destination._abort(e), cancel = (e) => source._cancel(e);

        if (signal) {
          onAbort = () => {
            const e = signal.reason;
            end(() => Promise.all([
              !preventAbort && destination._state === "writable" ? abort(e) : undefined,
              !preventCancel && source._state === "readable" ? cancel(e) : undefined,
            ]), () => reject(e));
          };
          if (signal.aborted) { onAbort(); return; }
          signal.addEventListener("abort", onAbort);
        }

        const sourceFailed = (e) => end(preventAbort ? null : () => abort(e), () => reject(e));
        const destinationFailed = (e) => end(preventCancel ? null : () => cancel(e), () => reject(e));
        const sourceEnded = () => end(preventClose ? null : () => writer._finish(), resolve);
        if (source._state === "errored") sourceFailed(source._storedError);
        else reader.closed.catch(sourceFailed);
        if (destination._state === "errored") destinationFailed(destination._storedError);
        else writer.closed.catch(destinationFailed);
        if (source._state === "closed") sourceEnded();
        else reader.closed.then(sourceEnded, noop);
        if (destination._closing() || destination._state === "closed") {
          destinationFailed(new TypeError("the destination is closed"));
        }

        // A chunk is written as it is taken from the queue, and one the source
        // hands over as it makes it in a job of its own, so that the sink does
        // not run inside the source's enqueue. It counts as unwritten from
        // the first, and the pipe does not end without it.
        let queued = false, made;
        const wrote = () => { if (--unwritten === 0 && last) last(); };
        const write = {resolve: wrote, reject: wrote};
        const next = () => { writer.ready.then(step, noop); };
        const put = (chunk) => {
          destination._write(chunk, writer, write);
          next();
        };
        const putMade = () => {
          const chunk = made;
          made = undefined;
          put(chunk);
        };
        const read = {
          chunk: (chunk) => {
            unwritten++;
            if (queued) { put(chunk); return; }
            made = chunk;
            settled.then(putMade);
          },
          end: noop,
          fail: noop,
        };
        const step = () => {
          if (ending) return;
          queued = source._controller._queue.length > 0;
          source._read(read);
        };
        next();
      });
    }

    // values gives the stream's chunks one after another, each asked for once
    // the call before has been answered, and lets go of the stream where they
    // end, by its own end or error or the loop's: return cancels the stream,
    // unless preventCancel, and fails as the cancel does.
    values(options = {}) {
      const reader = this.getReader(), preventCancel = !!(options && options.preventCancel);
      // last is the call a new one waits for, if any: the latest, until a read
      // is answered -- and where others of the calls made (unanswered counts
      // them) are still to be, until the jobs queued before that answer have
      // run, so that a call made in the turn of the answer goes behind them.
      // With none it asks at once, where the standard has that job run first,
      // which would cost every turn of a loop (KI-109).
      let over = false, last = null, unanswered = 0, answered = false;
      const forget = () => { last = null; };
      const answer = () => {
        answered = --unanswered === 0;
        if (answered) last = null; else settled.then(forget);
      };
      const finish = () => { answer(); over = true; reader.releaseLock(); };
      const next = () => {
        if (over) {
          unanswered--;
          return Promise.resolve({value: undefined, done: true});
        }
        const {promise, resolve, reject} = deferred();
        this._read({
          chunk: (value) => { answer(); resolve({value, done: false}); },
          end: () => { finish(); resolve({value: undefined, done: true}); },
          fail: (e) => { finish(); reject(e); },
        });
        return promise;
      };
      const end = async (value) => {
        if (!over) {
          over = true;
          const cancelled = preventCancel ? undefined : reader.cancel(value);
          reader.releaseLock();
          await cancelled;
        }
        return {value, done: true};
      };
      return {
        __proto__: asyncIteratorPrototype,
        next() {
          unanswered++;
          if (last) return last = last.then(next, next);
          answered = false;
          const promise = next();
          if (!answered) last = promise;
          return promise;
        },
        return(value) {
          if (!last) return last = end(value);
          unanswered++;
          const step = () => { unanswered--; return end(value); };
          return last = last.then(step, step);
        },
      };
    }

    // from turns anything that can be iterated -- an array, a generator, an
    // async generator -- into a stream, pulling one value at a time so that an
    // endless source stays endless rather than being drained into memory.
    static from(iterable) {
      const async = iterable[Symbol.asyncIterator];
      const iterator = async ? async.call(iterable) : iterable[Symbol.iterator]();
      return new ReadableStream({
        async pull(controller) {
          const {value, done} = await iterator.next();
          if (done) controller.close();
          else controller.enqueue(value);
        },
        async cancel(reason) {
          if (typeof iterator.return === "function") await iterator.return(reason);
        },
      });
    }
  }

  ReadableStream.prototype[Symbol.asyncIterator] = ReadableStream.prototype.values;

  class ReadableStreamDefaultReader {
    constructor(stream) {
      if (!(stream instanceof ReadableStream)) throw new TypeError("a reader is made of a ReadableStream");
      if (stream._reader) throw new TypeError("this stream is already locked to a reader");
      this._stream = stream;
      stream._reader = this;
      this._closedD = deferred();
      if (stream._state === "closed") this._closedD.resolve(undefined);
      else if (stream._state === "errored") refuse(this._closedD, stream._storedError);
    }

    get closed() { return this._closedD.promise; }

    read() {
      if (!this._stream) return Promise.reject(new TypeError("this reader has been released"));
      const {promise, resolve, reject} = deferred();
      this._stream._read({
        chunk: (value) => resolve({value, done: false}),
        end: () => resolve({value: undefined, done: true}),
        fail: reject,
      });
      return promise;
    }

    cancel(reason) {
      if (!this._stream) return Promise.reject(new TypeError("this reader has been released"));
      return this._stream._cancel(reason);
    }

    releaseLock() {
      const stream = this._stream;
      if (!stream) return;
      const e = new TypeError("this reader has been released");
      if (stream._state === "readable") refuse(this._closedD, e);
      else this._closedD = refused(e);
      stream._reader = null;
      this._stream = null;
      for (const r of stream._reads.splice(0)) r.fail(e);
    }
  }

  // --- WritableStream -------------------------------------------------------

  // The states are the standard's: a stream that fails is "erroring" until the
  // sink has finished what it is doing, and "errored" after; its writes, its
  // close and its writer's closed are rejected then, and its writer's ready at
  // once.

  const closeSentinel = {};

  class WritableStreamDefaultController {
    constructor(stream, sink, strategy) {
      const {size, highWaterMark} = strategy || {};
      this._hwm = highWaterOf(highWaterMark, 1);
      this._sizeOf = sizerOf(size);
      this._stream = stream;
      this._sink = sink;
      const {start, write, close, abort} = sink;
      this._start = start;
      this._write = write;
      this._close = close;
      this._abort = abort;
      this._queue = [];
      this._queued = 0;
      this._started = false;
      this._aborter = typeof AbortController !== "undefined" ? new AbortController() : null;
      this._wrote = () => {
        const {_stream: stream, _queue: queue} = this;
        stream._writing.resolve(undefined);
        stream._writing = null;
        this._queued = Math.max(0, this._queued - queue.shift().size);
        if (stream._state === "writable" && !stream._closing()) stream._hold(this._desired <= 0);
        if (queue.length > 0 || stream._state === "erroring") this._advance();
      };
      this._writeFailed = (e) => {
        const {_stream: stream} = this;
        stream._writing.reject(e);
        stream._writing = null;
        this._queue.shift();
        stream._deal(e);
      };
    }

    get signal() { return this._aborter ? this._aborter.signal : undefined; }

    error(reason) {
      if (this._stream._state === "writable") this._stream._startErroring(reason);
    }

    get _desired() { return this._hwm - this._queued; }

    _begin() {
      const stream = this._stream;
      stream._hold(this._desired <= 0);
      const first = typeof this._start === "function" ? this._start.call(this._sink, this) : undefined;
      promised(first).then(() => {
        this._started = true;
        this._advance();
      }, (e) => {
        this._started = true;
        stream._deal(e);
      });
    }

    // _sizeFor is what the strategy says of chunk; 1 where it throws, which
    // fails the stream.
    _sizeFor(chunk) {
      try { return this._sizeOf(chunk); }
      catch (e) { this.error(e); return 1; }
    }

    // _add puts entry in the queue, a chunk with what settles its write or the
    // close. A size that is none fails the stream, and the write with it.
    _add(entry) {
      const stream = this._stream;
      if (this._sizeOf && entry.chunk !== closeSentinel) {
        try { checkSize(entry.size); }
        catch (e) {
          entry.size = 0;
          this._queue.push(entry);
          this.error(e);
          return;
        }
      }
      this._queue.push(entry);
      if (entry.chunk !== closeSentinel) {
        this._queued += entry.size;
        if (stream._state === "writable") stream._hold(this._desired <= 0);
      }
      if (this._started && !stream._writing) this._advance();
    }

    // _advance has the sink take what is next, one thing at a time and none
    // before the last is finished.
    _advance() {
      const stream = this._stream;
      if (!this._started || stream._writing) return;
      if (stream._state === "erroring") { stream._finishErroring(); return; }
      if (stream._state !== "writable" || this._queue.length === 0) return;
      const entry = this._queue[0];
      if (entry.chunk === closeSentinel) {
        stream._closingNow = stream._closeRequest;
        stream._closeRequest = null;
        this._queue.shift();
        call(this._close, this._sink).then(() => stream._closed(), (e) => stream._closeFailed(e));
        return;
      }
      // It stays in the queue, and counts, until the sink has taken it.
      stream._writing = entry;
      let p = settled;
      if (typeof this._write === "function") {
        try { p = Promise.resolve(this._write.call(this._sink, entry.chunk, this)); }
        catch (e) { p = Promise.reject(e); }
      }
      p.then(this._wrote, this._writeFailed);
    }
  }

  class WritableStream {
    constructor(sink = {}, strategy = {}) {
      host.cloneAs(this, "transfer");
      this._state = "writable";
      this._storedError = undefined;
      this._writer = null;
      // The write the sink is at, a close asked for and the one it is at, and
      // an abort that waits for it.
      this._writing = null;
      this._closeRequest = null;
      this._closingNow = null;
      this._aborting = null;
      this._held = false;
      this._controller = new WritableStreamDefaultController(this, sink || {}, strategy);
      this._controller._begin();
    }

    get locked() { return this._writer !== null; }

    getWriter() {
      return new WritableStreamDefaultWriter(this);
    }

    close() {
      if (this._writer) {
        return Promise.reject(new TypeError("this stream is locked to a writer"));
      }
      return this._close();
    }

    abort(reason) {
      if (this._writer) {
        return Promise.reject(new TypeError("this stream is locked to a writer"));
      }
      return this._abort(reason);
    }

    // _closing is whether a close has been asked for and is not done.
    _closing() { return this._closeRequest !== null || this._closingNow !== null; }

    // _hold sets whether a writer is to wait before it writes more.
    _hold(held) {
      if (held === this._held) return;
      this._held = held;
      const writer = this._writer;
      if (!writer) return;
      if (held) writer._readyD = deferred();
      else writer._readyD.resolve(undefined);
      writer._waits = held;
    }

    // _write writes chunk for writer, and settles request as the write does.
    _write(chunk, writer, request) {
      const controller = this._controller;
      const size = controller._sizeOf ? controller._sizeFor(chunk) : 1;
      let e;
      if (writer._stream !== this) e = new TypeError("this writer has been released");
      else if (this._state === "errored") e = this._storedError;
      else if (this._closing() || this._state === "closed") e = new TypeError("this stream is closed or closing");
      else if (this._state === "erroring") e = this._storedError;
      else {
        controller._add({chunk, size, resolve: request.resolve, reject: request.reject});
        return;
      }
      request.reject(e);
    }

    _close() {
      if (this._closing() || this._state === "closed" || this._state === "errored") {
        return Promise.reject(new TypeError("this stream is closed, closing or has failed"));
      }
      return new Promise((resolve, reject) => {
        this._closeRequest = {resolve, reject};
        if (this._writer && this._held && this._state === "writable") {
          this._writer._readyD.resolve(undefined);
          this._writer._waits = false;
        }
        this._controller._add({chunk: closeSentinel, size: 0});
      });
    }

    _abort(reason) {
      const over = () => this._state === "closed" || this._state === "errored";
      if (over()) return Promise.resolve(undefined);
      // The signal's listeners may do anything to the stream.
      if (this._controller._aborter) this._controller._aborter.abort(reason);
      if (over()) return Promise.resolve(undefined);
      if (this._aborting) return this._aborting.promise;
      const late = this._state === "erroring";
      let resolve, reject;
      const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
      this._aborting = {promise, resolve, reject, reason, late};
      if (!late) this._startErroring(reason);
      return promise;
    }

    _startErroring(reason) {
      this._state = "erroring";
      this._storedError = reason;
      if (this._writer) this._writer._failReady(reason);
      if (!this._writing && !this._closingNow && this._controller._started) this._finishErroring();
    }

    // _deal takes a failure of the sink's.
    _deal(reason) {
      if (this._state === "writable") this._startErroring(reason);
      else if (this._state === "erroring") this._finishErroring();
    }

    _finishErroring() {
      this._state = "errored";
      const queue = this._controller._queue;
      this._controller._queue = [];
      this._controller._queued = 0;
      for (const w of queue) if (w.chunk !== closeSentinel) w.reject(this._storedError);
      const aborting = this._aborting;
      this._aborting = null;
      if (!aborting || aborting.late) {
        if (aborting) aborting.reject(this._storedError);
        this._failClosed();
        return;
      }
      call(this._controller._abort, this._controller._sink, aborting.reason).then(() => {
        aborting.resolve(undefined);
        this._failClosed();
      }, (e) => {
        aborting.reject(e);
        this._failClosed();
      });
    }

    _failClosed() {
      if (this._closeRequest) {
        this._closeRequest.reject(this._storedError);
        this._closeRequest = null;
      }
      if (this._writer && this._writer._open) this._writer._failClosed(this._storedError);
    }

    // _closed and _closeFailed take what the sink's close came to. One that
    // succeeded has closed the stream, whatever failed as it ran.
    _closed() {
      this._closingNow.resolve(undefined);
      this._closingNow = null;
      if (this._state === "erroring") {
        this._storedError = undefined;
        if (this._aborting) this._aborting.resolve(undefined);
        this._aborting = null;
      }
      this._state = "closed";
      if (this._writer) {
        this._writer._closedD.resolve(undefined);
        this._writer._open = false;
      }
    }

    _closeFailed(e) {
      this._closingNow.reject(e);
      this._closingNow = null;
      if (this._aborting) this._aborting.reject(e);
      this._aborting = null;
      this._deal(e);
    }
  }

  class WritableStreamDefaultWriter {
    constructor(stream) {
      if (!(stream instanceof WritableStream)) throw new TypeError("a writer is made of a WritableStream");
      if (stream._writer) throw new TypeError("this stream is already locked to a writer");
      this._stream = stream;
      stream._writer = this;
      const state = stream._state;
      // Whether ready and closed are still to be settled.
      this._waits = false;
      this._open = false;
      if (state === "erroring" || state === "errored") this._readyD = refused(stream._storedError);
      else if (state === "closed" || stream._closing() || !stream._held) this._readyD = granted();
      else {
        this._readyD = deferred();
        this._waits = true;
      }
      if (state === "closed") this._closedD = granted();
      else if (state === "errored") this._closedD = refused(stream._storedError);
      else {
        this._closedD = deferred();
        this._open = true;
      }
    }

    get closed() { return this._closedD.promise; }
    get desiredSize() {
      const stream = this._stream;
      if (!stream) throw new TypeError("this writer has been released");
      if (stream._state === "errored" || stream._state === "erroring") return null;
      return stream._state === "closed" ? 0 : stream._controller._desired;
    }
    get ready() { return this._readyD.promise; }

    write(chunk) {
      if (!this._stream) return Promise.reject(new TypeError("this writer has been released"));
      const write = deferred();
      this._stream._write(chunk, this, write);
      return write.promise;
    }
    close() {
      if (!this._stream) return Promise.reject(new TypeError("this writer has been released"));
      return this._stream._close();
    }
    abort(reason) {
      if (!this._stream) return Promise.reject(new TypeError("this writer has been released"));
      return this._stream._abort(reason);
    }
    releaseLock() {
      const stream = this._stream;
      if (!stream) return;
      const e = new TypeError("this writer has been released");
      this._failReady(e);
      this._failClosed(e);
      stream._writer = null;
      this._stream = null;
    }

    // _failReady and _failClosed reject ready and closed: the promise a caller
    // waits on, or a new one where that is settled.
    _failReady(e) {
      if (this._waits) refuse(this._readyD, e);
      else this._readyD = refused(e);
      this._waits = false;
    }
    _failClosed(e) {
      if (this._open) refuse(this._closedD, e);
      else this._closedD = refused(e);
      this._open = false;
    }

    // _finish closes the stream for a pipe, whose destination may have closed
    // or failed by itself.
    _finish() {
      const stream = this._stream;
      if (stream._closing() || stream._state === "closed") return Promise.resolve(undefined);
      if (stream._state === "errored") return Promise.reject(stream._storedError);
      return stream._close();
    }
  }

  // --- TransformStream ------------------------------------------------------

  // The two sides fail together: what start, transform, flush or cancel throws
  // or rejects with is the error of both, and an abort or a cancel of one side
  // ends the other.
  class TransformStream {
    constructor(transformer = {}, writableStrategy = {}, readableStrategy = {}) {
      host.cloneAs(this, "transfer");
      transformer = transformer || {};
      const {start} = transformer;
      const {highWaterMark: readableMark, size: readableSize} = readableStrategy || {};
      const {highWaterMark: writableMark, size: writableSize} = writableStrategy || {};
      const readableRoom = {highWaterMark: highWaterOf(readableMark, 0), size: readableSize};
      const writableRoom = {highWaterMark: highWaterOf(writableMark, 1), size: writableSize};
      const {transform, flush, cancel} = transformer;
      const started = deferred();

      // The writable side waits while held, until the readable side wants more:
      // changed is a promise of when held is next set, made where it is asked
      // for.
      let held = true, turn = null;
      const hold = (now) => {
        held = now;
        if (turn) { turn.resolve(undefined); turn = null; }
      };
      const changed = () => (turn || (turn = deferred())).promise;
      const failWritable = (e) => {
        writable._controller.error(e);
        if (held) hold(false);
      };
      const fail = (e) => { readable._controller.error(e); failWritable(e); };

      const controller = {
        get desiredSize() { return readable._controller.desiredSize; },
        enqueue: (chunk) => {
          const side = readable._controller, open = side._open();
          try { side.enqueue(chunk); }
          catch (e) {
            // A size that throws has failed the readable side.
            if (!open) throw e;
            failWritable(e);
            throw readable._storedError;
          }
          if (!held && !side._shouldPull()) hold(true);
        },
        error: fail,
        terminate: () => {
          if (readable._controller._open()) readable._controller.close();
          failWritable(new TypeError("this stream has been terminated"));
        },
      };
      const failed = (e) => { fail(e); throw e; };
      const perform = (chunk) => {
        let p = settled;
        try {
          if (typeof transform === "function") p = Promise.resolve(transform.call(transformer, chunk, controller));
          else controller.enqueue(chunk);
        } catch (e) { p = Promise.reject(e); }
        return p.then(noop, failed);
      };
      const waited = () => {
        if (writable._state === "erroring") throw writable._storedError;
        return perform(writable._writing.chunk);
      };

      // finish runs the last of transformer's methods, flush or cancel, of
      // which only one ever runs: whoever ends the stream after it has its
      // answer.
      let finishing = null;
      const finish = (method, arg, done, failed) => {
        if (finishing) return finishing.promise;
        const d = finishing = deferred();
        d.promise.catch(noop);
        call(method, transformer, arg).then(() => {
          try { done(); d.resolve(undefined); } catch (e) { d.reject(e); }
        }, (e) => { failed(e); d.reject(e); });
        return d.promise;
      };
      const failReadable = (e) => readable._controller.error(e);
      const unlessErrored = (side, then) => () => {
        if (side()._state === "errored") throw side()._storedError;
        then();
      };

      const writable = new WritableStream({
        start: () => started.promise,
        write: (chunk) => held ? changed().then(waited) : perform(chunk),
        close: () => finish(flush, controller, unlessErrored(() => readable, () => {
          if (readable._controller._open()) readable._controller.close();
        }), failReadable),
        abort: (reason) => finish(cancel, reason, unlessErrored(() => readable, () => failReadable(reason)), failReadable),
      }, writableRoom);

      const readable = new ReadableStream({
        start: () => started.promise,
        pull: () => { hold(false); return changed(); },
        cancel: (reason) => finish(cancel, reason, unlessErrored(() => writable, () => failWritable(reason)), failWritable),
      }, readableRoom);

      this.readable = readable;
      this.writable = writable;
      started.resolve(typeof start === "function" ? start.call(transformer, controller) : undefined);
    }
  }

  // --- strategies -----------------------------------------------------------

  class CountQueuingStrategy {
    constructor({highWaterMark} = {highWaterMark: 1}) { this.highWaterMark = highWaterMark; }
    get size() { return () => 1; }
  }

  class ByteLengthQueuingStrategy {
    constructor({highWaterMark} = {highWaterMark: 1}) { this.highWaterMark = highWaterMark; }
    get size() { return (chunk) => chunk.byteLength; }
  }

  // --- text streams ---------------------------------------------------------

  class TextEncoderStream {
    constructor() {
      const encoder = new TextEncoder();
      // A chunk can end in the middle of a character here too: the first half
      // of a surrogate pair waits for the next chunk's text, and is a
      // replacement where that does not start with the other.
      let half = "";
      const inner = new TransformStream({
        transform(chunk, controller) {
          let text = half + toText(chunk);
          half = "";
          const last = text.charCodeAt(text.length - 1);
          if (last >= 0xd800 && last <= 0xdbff) {
            half = text.slice(-1);
            text = text.slice(0, -1);
          }
          if (text !== "") controller.enqueue(encoder.encode(text));
        },
        flush(controller) {
          if (half !== "") controller.enqueue(encoder.encode(half));
        },
      });
      this.readable = inner.readable;
      this.writable = inner.writable;
    }
    get encoding() { return "utf-8"; }
  }

  class TextDecoderStream {
    constructor(label = "utf-8", options = {}) {
      const decoder = new TextDecoder(label, options);
      const inner = new TransformStream({
        // A chunk can end in the middle of a character, so what is left over
        // waits for the next one rather than becoming a replacement.
        transform(chunk, controller) {
          if (chunk === undefined) throw new TypeError("a decoder takes an ArrayBuffer or a view of one");
          const text = decoder.decode(chunk, {stream: true});
          if (text) controller.enqueue(text);
        },
        flush(controller) {
          const rest = decoder.decode();
          if (rest) controller.enqueue(rest);
        },
      });
      this.readable = inner.readable;
      this.writable = inner.writable;
    }
    get encoding() { return "utf-8"; }
  }

  return {
    ReadableStream, ReadableStreamDefaultReader, ReadableStreamDefaultController,
    WritableStream, WritableStreamDefaultWriter, TransformStream,
    ByteLengthQueuingStrategy, CountQueuingStrategy,
    TextEncoderStream, TextDecoderStream,
  };
})`
