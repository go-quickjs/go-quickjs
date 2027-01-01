package stdlib

import (
	"sort"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// NodeModules installs the modules a program written for node expects to find
// that need no capability at all: events, util, assert and buffer.
//
// None of them can reach outside the process -- an EventEmitter is a list of
// functions, a Buffer is bytes, assert throws -- so they are installed with the
// rest of the pure computation rather than being asked for.
//
// Buffer is also a global, as it is in node, because a great deal of code
// assumes it is there.
func NodeModules(rt *quickjs.Runtime) error {
	if err := usable(rt); err != nil {
		return err
	}
	_, err := nodeModules(rt)
	return err
}

// nodeModules is NodeModules, returning the events module's EventEmitter,
// which a Worker is.
func nodeModules(rt *quickjs.Runtime) (quickjs.Value, error) {
	host := rt.NewObject()
	if err := host.Set("inspect", func(r *quickjs.Runtime, v quickjs.Value) string {
		return Inspect(r, v)
	}); err != nil {
		return quickjs.Value{}, err
	}
	if err := setBuffers(rt, host); err != nil {
		return quickjs.Value{}, err
	}
	api, err := evalWithHost(rt, "<node>", nodeJS, host)
	if err != nil {
		return quickjs.Value{}, err
	}

	for _, mod := range []struct {
		name   string
		member string
	}{
		{"events", "events"},
		{"util", "util"},
		{"assert", "assert"},
		{"buffer", "buffer"},
	} {
		v, err := api.Get(mod.member)
		if err != nil {
			return quickjs.Value{}, err
		}
		exports, err := moduleExports(v)
		if err != nil {
			return quickjs.Value{}, err
		}
		if err := rt.SetModuleValues(mod.name, exports); err != nil {
			return quickjs.Value{}, err
		}
		if err := rt.SetModuleValues("node:"+mod.name, exports); err != nil {
			return quickjs.Value{}, err
		}
	}

	if err := asyncHooks(rt); err != nil {
		return quickjs.Value{}, err
	}

	// Buffer is a global in node, and code that uses it rarely imports it.
	buffer, err := api.Get("buffer")
	if err != nil {
		return quickjs.Value{}, err
	}
	b, err := buffer.Get("Buffer")
	if err != nil {
		return quickjs.Value{}, err
	}
	if err := rt.Set("Buffer", b); err != nil {
		return quickjs.Value{}, err
	}
	events, err := api.Get("events")
	if err != nil {
		return quickjs.Value{}, err
	}
	return events.Get("EventEmitter")
}

// moduleExports turns an object into the exports of a module: every own
// property by name, and the object itself as the default.
func moduleExports(o quickjs.Value) (map[string]quickjs.Value, error) {
	out := map[string]quickjs.Value{"default": o}
	for _, k := range o.Keys() {
		v, err := o.Get(k)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

// setNodeModule installs one of node's modules under its name and its node:
// name, as one module: each export is made once, and a default given as a
// map is an object of the same values, so that whichever name imports it, and
// however -- by name, or the default's property -- it is the same function.
func setNodeModule(rt *quickjs.Runtime, name string, exports map[string]any) error {
	values := make(map[string]quickjs.Value, len(exports))
	for k, v := range exports {
		if k == "default" {
			continue
		}
		ev, err := rt.Encode(v)
		if err != nil {
			return err
		}
		values[k] = ev
	}
	if d, ok := exports["default"]; ok {
		def, err := nodeDefault(rt, d, values)
		if err != nil {
			return err
		}
		values["default"] = def
	}
	if err := rt.SetModuleValues(name, values); err != nil {
		return err
	}
	return rt.SetModuleValues("node:"+name, values)
}

// nodeDefault is a module's default export: a map's names given the values
// already made for the named exports of the same names.
func nodeDefault(rt *quickjs.Runtime, d any, named map[string]quickjs.Value) (quickjs.Value, error) {
	m, ok := d.(map[string]any)
	if !ok {
		return rt.Encode(d)
	}
	o := rt.NewObject()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, ok := named[k]
		if !ok {
			ev, err := rt.Encode(m[k])
			if err != nil {
				return quickjs.Value{}, err
			}
			v = ev
		}
		if err := o.Set(k, v); err != nil {
			return quickjs.Value{}, err
		}
	}
	return o, nil
}

// nodeJS is the four modules, in script.
const nodeJS = `(function (host) {
  "use strict";
` + abortErrorJS + `

  // --- events -------------------------------------------------------------

  class EventEmitter {
    constructor() {
      Object.defineProperty(this, "_events", {value: new Map(), writable: true});
      Object.defineProperty(this, "_max", {value: 10, writable: true});
    }
    on(name, fn) { return this.addListener(name, fn); }
    addListener(name, fn) {
      checkListener(fn);
      const list = this._events.get(name) || [];
      list.push({fn, once: false});
      this._events.set(name, list);
      this.emit("newListener", name, fn);
      return this;
    }
    prependListener(name, fn) {
      checkListener(fn);
      const list = this._events.get(name) || [];
      list.unshift({fn, once: false});
      this._events.set(name, list);
      return this;
    }
    once(name, fn) {
      checkListener(fn);
      const list = this._events.get(name) || [];
      list.push({fn, once: true});
      this._events.set(name, list);
      return this;
    }
    off(name, fn) { return this.removeListener(name, fn); }
    removeListener(name, fn) {
      const list = this._events.get(name);
      if (!list) return this;
      const at = list.findIndex(l => l.fn === fn);
      if (at >= 0) {
        list.splice(at, 1);
        this.emit("removeListener", name, fn);
      }
      if (list.length === 0) this._events.delete(name);
      return this;
    }
    removeAllListeners(name) {
      if (name === undefined) this._events.clear();
      else this._events.delete(name);
      return this;
    }
    emit(name, ...args) {
      const list = this._events.get(name);
      if (!list || list.length === 0) {
        // An error with nobody listening is thrown, which is what makes an
        // unheard error a failure rather than a silence.
        if (name === "error") {
          throw args[0] instanceof Error ? args[0] : new Error("Unhandled error: " + args[0]);
        }
        return false;
      }
      for (const l of list.slice()) {
        if (l.once) this.removeListener(name, l.fn);
        l.fn.apply(this, args);
      }
      return true;
    }
    listenerCount(name) { return (this._events.get(name) || []).length; }
    listeners(name) { return (this._events.get(name) || []).map(l => l.fn); }
    rawListeners(name) { return this.listeners(name); }
    eventNames() { return [...this._events.keys()]; }
    setMaxListeners(n) { this._max = n; return this; }
    getMaxListeners() { return this._max; }
  }

  function checkListener(fn) {
    if (typeof fn !== "function") {
      throw new TypeError("the listener must be a function");
    }
  }

  // once(emitter, name) waits for one event, which is how an emitter is used
  // from an async function. The emitter may be an EventTarget. Nothing listens
  // once it has settled.
  async function once(emitter, name, options = {}) {
    const signal = signalOf(options);
    if (signal?.aborted) throw abortErrorOf(signal);
    const emits = typeof emitter?.on === "function";
    if (!emits && typeof emitter?.addEventListener !== "function") {
      throw codedError(TypeError, "ERR_INVALID_ARG_TYPE",
        'The "emitter" argument must be an instance of EventEmitter.' + received(emitter));
    }
    return new Promise((resolve, reject) => {
      const over = () => {
        if (emits) {
          emitter.removeListener(name, happened);
          if (name !== "error") emitter.removeListener("error", failed);
        } else {
          emitter.removeEventListener(name, happened);
        }
        signal?.removeEventListener("abort", aborted);
      };
      const happened = (...args) => { over(); resolve(args); };
      const failed = (e) => { over(); reject(e); };
      const aborted = () => { over(); reject(abortErrorOf(signal)); };
      if (emits) {
        emitter.once(name, happened);
        if (name !== "error") emitter.once("error", failed);
      } else {
        emitter.addEventListener(name, happened, {once: true});
      }
      signal?.addEventListener("abort", aborted, {once: true});
    });
  }

  const events = {EventEmitter, once, default: EventEmitter};
  events.EventEmitter.EventEmitter = EventEmitter;

  // --- util ---------------------------------------------------------------

  function format(...args) {
    if (typeof args[0] !== "string") {
      return args.map(a => typeof a === "string" ? a : host.inspect(a)).join(" ");
    }
    let i = 1;
    const head = args[0].replace(/%([sdifjoO%])/g, (m, c) => {
      if (c === "%") return "%";
      if (i >= args.length) return m;
      const v = args[i++];
      switch (c) {
        case "s": return typeof v === "string" ? v : host.inspect(v);
        case "d": case "i": return String(Math.trunc(Number(v)));
        case "f": return String(Number(v));
        case "j": try { return JSON.stringify(v); } catch (e) { return "[Circular]"; }
        case "o": case "O": return host.inspect(v);
      }
      return m;
    });
    const rest = args.slice(i).map(a => typeof a === "string" ? a : host.inspect(a));
    return [head].concat(rest).join(" ");
  }

  // promisify turns a function whose last argument is a callback taking
  // (error, value) into one that returns a promise, which is what most of
  // node's older interfaces need to be usable with await.
  function promisify(fn) {
    if (typeof fn !== "function") throw new TypeError("a function is required");
    const out = function (...args) {
      return new Promise((resolve, reject) => {
        fn.call(this, ...args, (err, value) => {
          if (err) reject(err); else resolve(value);
        });
      });
    };
    Object.defineProperty(out, "name", {value: fn.name, configurable: true});
    return out;
  }

  function callbackify(fn) {
    if (typeof fn !== "function") throw new TypeError("a function is required");
    return function (...args) {
      const cb = args.pop();
      Promise.resolve(fn.apply(this, args)).then(
        v => cb(null, v),
        e => cb(e || new Error("rejected with a falsy value")));
    };
  }

  const types = {
    isDate: v => Object.prototype.toString.call(v) === "[object Date]",
    isRegExp: v => Object.prototype.toString.call(v) === "[object RegExp]",
    isMap: v => Object.prototype.toString.call(v) === "[object Map]",
    isSet: v => Object.prototype.toString.call(v) === "[object Set]",
    isPromise: v => Object.prototype.toString.call(v) === "[object Promise]",
    isTypedArray: v => ArrayBuffer.isView(v) && host.bufferKind(v) !== "DataView",
    isArrayBuffer: v => host.bufferKind(v) === "ArrayBuffer",
    isNativeError: v => v instanceof Error,
  };

  const util = {
    format,
    inspect: (v) => host.inspect(v),
    promisify, callbackify, types,
    isDeepStrictEqual: (a, b) => deepEqual(a, b, true),
    deprecate: (fn) => fn,
    inherits(ctor, parent) {
      Object.setPrototypeOf(ctor.prototype, parent.prototype);
      Object.setPrototypeOf(ctor, parent);
    },
  };

  // --- assert -------------------------------------------------------------

  class AssertionError extends Error {
    constructor(options) {
      super(options.message || (host.inspect(options.actual) + " " +
            options.operator + " " + host.inspect(options.expected)));
      this.name = "AssertionError";
      this.actual = options.actual;
      this.expected = options.expected;
      this.operator = options.operator;
      this.generatedMessage = !options.message;
    }
  }

  function fail(message) {
    throw new AssertionError({
      message: message === undefined ? "Failed" : message,
      operator: "fail",
    });
  }

  function assert(value, message) {
    if (!value) {
      throw new AssertionError({
        message, actual: value, expected: true, operator: "==",
      });
    }
  }

  // lengthOf is how many elements a typed array has, whatever its class says its
  // length is, and the length of anything else.
  const lengthOf = (v) => host.viewLength(v) ?? v.length;

  function deepEqual(a, b, strict, seen = new Map()) {
    if (strict ? Object.is(a, b) : a == b) return true;
    if (typeof a !== "object" || typeof b !== "object" || a === null || b === null) {
      // Two NaNs are the same value for the purposes of comparing structures,
      // which is what Object.is says and what == does not.
      return strict ? Object.is(a, b) : a == b;
    }
    if (seen.get(a) === b) return true;
    seen.set(a, b);

    const ta = Object.prototype.toString.call(a);
    const tb = Object.prototype.toString.call(b);
    if (ta !== tb) return false;
    if (strict && Object.getPrototypeOf(a) !== Object.getPrototypeOf(b)) return false;

    switch (ta) {
      case "[object Date]": return a.getTime() === b.getTime();
      case "[object RegExp]": return a.source === b.source && a.flags === b.flags;
      case "[object Error]": return a.name === b.name && a.message === b.message;
      case "[object Map]": {
        if (a.size !== b.size) return false;
        for (const [k, v] of a) {
          if (!b.has(k) || !deepEqual(v, b.get(k), strict, seen)) return false;
        }
        return true;
      }
      case "[object Set]": {
        if (a.size !== b.size) return false;
        for (const v of a) if (!b.has(v)) return false;
        return true;
      }
    }
    const kind = host.bufferKind(a);
    if (kind !== host.bufferKind(b)) return false;
    if (kind === "ArrayBuffer" || kind === "SharedArrayBuffer" || kind === "DataView") {
      // Neither shows its bytes as properties.
      if (!host.sameBytes(a, b)) return false;
    } else if (ArrayBuffer.isView(a) || Array.isArray(a)) {
      const length = lengthOf(a);
      if (length !== lengthOf(b)) return false;
      for (let i = 0; i < length; i++) {
        if (!deepEqual(a[i], b[i], strict, seen)) return false;
      }
      if (ArrayBuffer.isView(a)) return true;
    }
    const ka = Object.keys(a), kb = Object.keys(b);
    if (ka.length !== kb.length) return false;
    for (const k of ka) {
      if (!Object.prototype.hasOwnProperty.call(b, k)) return false;
      if (!deepEqual(a[k], b[k], strict, seen)) return false;
    }
    return true;
  }

  Object.assign(assert, {
    AssertionError,
    ok: assert,
    fail,
    equal(actual, expected, message) {
      if (actual != expected) {
        throw new AssertionError({message, actual, expected, operator: "=="});
      }
    },
    notEqual(actual, expected, message) {
      if (actual == expected) {
        throw new AssertionError({message, actual, expected, operator: "!="});
      }
    },
    strictEqual(actual, expected, message) {
      if (!Object.is(actual, expected)) {
        throw new AssertionError({message, actual, expected, operator: "strictEqual"});
      }
    },
    notStrictEqual(actual, expected, message) {
      if (Object.is(actual, expected)) {
        throw new AssertionError({message, actual, expected, operator: "notStrictEqual"});
      }
    },
    deepEqual(actual, expected, message) {
      if (!deepEqual(actual, expected, false)) {
        throw new AssertionError({message, actual, expected, operator: "deepEqual"});
      }
    },
    deepStrictEqual(actual, expected, message) {
      if (!deepEqual(actual, expected, true)) {
        throw new AssertionError({message, actual, expected, operator: "deepStrictEqual"});
      }
    },
    notDeepStrictEqual(actual, expected, message) {
      if (deepEqual(actual, expected, true)) {
        throw new AssertionError({message, actual, expected, operator: "notDeepStrictEqual"});
      }
    },
    match(value, pattern, message) {
      if (!pattern.test(value)) {
        throw new AssertionError({message, actual: value, expected: pattern, operator: "match"});
      }
    },
    doesNotMatch(value, pattern, message) {
      if (pattern.test(value)) {
        throw new AssertionError({
          message, actual: value, expected: pattern, operator: "doesNotMatch"});
      }
    },
    throws(fn, expected, message) {
      try { fn(); } catch (e) {
        if (expected && !matchesError(e, expected)) throw e;
        return;
      }
      throw new AssertionError({message: message || "Missing expected exception", operator: "throws"});
    },
    doesNotThrow(fn, message) {
      try { fn(); } catch (e) {
        throw new AssertionError({
          message: message || ("Got unwanted exception: " + e.message), operator: "doesNotThrow"});
      }
    },
    async rejects(p, expected, message) {
      try { await (typeof p === "function" ? p() : p); } catch (e) {
        if (expected && !matchesError(e, expected)) throw e;
        return;
      }
      throw new AssertionError({
        message: message || "Missing expected rejection", operator: "rejects"});
    },
    async doesNotReject(p, message) {
      try { await (typeof p === "function" ? p() : p); } catch (e) {
        throw new AssertionError({
          message: message || ("Got unwanted rejection: " + e.message), operator: "doesNotReject"});
      }
    },
  });
  assert.strict = assert;

  function matchesError(e, expected) {
    if (typeof expected === "function") {
      return expected.prototype !== undefined ? e instanceof expected : expected(e);
    }
    if (expected instanceof RegExp) return expected.test(String(e && e.message));
    if (typeof expected === "object" && expected !== null) {
      return Object.keys(expected).every(k => deepEqual(e[k], expected[k], true));
    }
    return true;
  }

  // --- buffer -------------------------------------------------------------

  // A Buffer is a Uint8Array with node's methods on it. Making it a subclass
  // rather than something of its own is what lets it be handed to anything
  // that takes bytes.
  class Buffer extends Uint8Array {
    static alloc(size, fill = 0) {
      const b = new Buffer(size);
      if (fill !== 0) b.fill(typeof fill === "string" ? fill.charCodeAt(0) : fill);
      return b;
    }
    static allocUnsafe(size) { return new Buffer(size); }
    static from(value, encodingOrOffset, length) {
      if (typeof value === "string") return fromString(value, encodingOrOffset || "utf8");
      if (ArrayBuffer.isView(value) || Array.isArray(value)) {
        const out = new Buffer(lengthOf(value));
        out.set(value);
        return out;
      }
      if (host.bufferKind(value)) {
        const view = new Uint8Array(value, encodingOrOffset || 0,
          length === undefined ? undefined : length);
        const out = new Buffer(view.length);
        out.set(view);
        return out;
      }
      throw new TypeError("Buffer.from needs a string, an array or a buffer");
    }
    static concat(list, total) {
      let size = total;
      if (size === undefined) {
        size = 0;
        for (const b of list) size += lengthOf(b);
      }
      const out = new Buffer(size);
      let at = 0;
      for (const b of list) {
        if (at >= size) break;
        const length = lengthOf(b), room = size - at;
        out.set(length > room ? b.subarray(0, room) : b, at);
        at += Math.min(length, room);
      }
      return out;
    }
    static isBuffer(v) { return v instanceof Buffer; }
    static byteLength(value, encoding = "utf8") {
      if (typeof value !== "string") return host.bufferKind(value) ? value.byteLength : value.length;
      return fromString(value, encoding).length;
    }
    toString(encoding = "utf8", start = 0, end = this.length) {
      const view = this.subarray(start, end);
      switch (String(encoding).toLowerCase()) {
        case "utf8": case "utf-8": return new TextDecoder().decode(view);
        case "hex": {
          let out = "";
          for (const b of view) out += b.toString(16).padStart(2, "0");
          return out;
        }
        case "base64": {
          let s = "";
          for (const b of view) s += String.fromCharCode(b);
          return btoa(s);
        }
        case "latin1": case "binary": case "ascii": {
          let out = "";
          for (const b of view) out += String.fromCharCode(encoding === "ascii" ? b & 0x7f : b);
          return out;
        }
      }
      throw new TypeError("unsupported encoding: " + encoding);
    }
    toJSON() { return {type: "Buffer", data: Array.from(this)}; }
    equals(other) {
      if (this.length !== lengthOf(other)) return false;
      for (let i = 0; i < this.length; i++) if (this[i] !== other[i]) return false;
      return true;
    }
    write(text, offset = 0, encoding = "utf8") {
      const bytes = fromString(text, encoding);
      const n = Math.min(bytes.length, this.length - offset);
      this.set(bytes.subarray(0, n), offset);
      return n;
    }
  }

  function fromString(text, encoding) {
    switch (String(encoding).toLowerCase()) {
      case "utf8": case "utf-8": {
        const bytes = new TextEncoder().encode(text);
        const out = new Buffer(bytes.length);
        out.set(bytes);
        return out;
      }
      case "hex": {
        const clean = text.length % 2 === 0 ? text : text.slice(0, -1);
        const out = new Buffer(clean.length / 2);
        for (let i = 0; i < out.length; i++) {
          out[i] = parseInt(clean.substr(i * 2, 2), 16);
        }
        return out;
      }
      case "base64": {
        const raw = atob(text);
        const out = new Buffer(raw.length);
        for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i) & 0xff;
        return out;
      }
      case "latin1": case "binary": case "ascii": {
        const out = new Buffer(text.length);
        for (let i = 0; i < text.length; i++) out[i] = text.charCodeAt(i) & 0xff;
        return out;
      }
    }
    throw new TypeError("unsupported encoding: " + encoding);
  }

  const buffer = {Buffer, atob, btoa, default: {Buffer}};

  return {events, util, assert, buffer};
})`
