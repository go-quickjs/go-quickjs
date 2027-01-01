package stdlib

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// WebAPIs installs the things a browser has that the language does not, as far
// as they are pure computation: URL and URLSearchParams, TextEncoder and
// TextDecoder, atob and btoa, structuredClone, performance, AbortController,
// Blob, File and FormData, URLPattern, DOMException, MessageChannel, and the
// parts of crypto that need nothing but entropy.
//
// None of them can reach outside the process. random is where getRandomValues
// draws from, and nil means the system source. A MessagePort's messages are
// dispatched by the runtime's Loop if it has one, and otherwise when it next
// runs its jobs; installed by Install, a port that is listening keeps the
// Loop running, as node's does, until it is closed or unref'd.
//
// As Config.Random, which is this reader, random answers with bytes and does
// nothing else: it must never run script or call into the runtime in any other
// way. The engine calls it in the middle of a built-in and promises nothing
// about script run from it.
func WebAPIs(rt *quickjs.Runtime, random io.Reader) error {
	if err := hostaccess.Usable(rt); err != nil {
		return err
	}
	_, err := webAPIs(rt, random, nil)
	return err
}

// webAPIs is WebAPIs, with the loop a listening MessagePort keeps running. It
// returns the runtime's messaging, which its workers talk through.
func webAPIs(rt *quickjs.Runtime, random io.Reader, loop *Loop) (*messaging, error) {
	if random == nil {
		random = rand.Reader
	}
	started := time.Now()
	buffers, err := buffersOf(rt)
	if err != nil {
		return nil, err
	}

	host := rt.NewObject()
	if err := setAll(host, map[string]any{
		"now": func() float64 {
			return float64(time.Since(started).Nanoseconds()) / 1e6
		},
		"timeOrigin": float64(started.UnixNano()) / 1e6,
		"randomBytes": func(r *quickjs.Runtime, n int) (quickjs.Value, error) {
			b := make([]byte, n)
			if _, err := io.ReadFull(random, b); err != nil {
				return quickjs.Value{}, err
			}
			return r.NewBytes(b), nil
		},
		"getRandomValues": func(view quickjs.Value) error {
			kind, err := buffers.name(view)
			if err != nil {
				return err
			}
			if !strings.Contains(strings.ToLower(kind), "int") {
				return rt.Throw(rt.NewError("TypeError", "an integer typed array is required"))
			}
			v := hostaccess.Unwrap(view)
			b, err := buffers.writable(v)
			if err != nil {
				return err
			}
			if len(b) > 65536 {
				return rt.Throw(rt.NewError("QuotaExceededError",
					"getRandomValues may not be asked for more than 65536 bytes"))
			}
			return buffers.fill(v, 0, len(b), random)
		},
		// joinBytes is one Uint8Array of the bytes of buffers and views, in order.
		"joinBytes": func(parts quickjs.Value) (quickjs.Value, error) {
			pieces, total := make([][]byte, parts.Len()), 0
			for i := range pieces {
				part, err := parts.Index(i)
				if err != nil {
					return quickjs.Value{}, err
				}
				b, ok := part.Bytes()
				if !ok {
					return quickjs.Value{}, rt.Throw(rt.NewError("TypeError", goneBuffer))
				}
				pieces[i] = b
				if total += len(b); total < 0 {
					return quickjs.Value{}, rt.Throw(rt.NewError("RangeError", "the parts are too long"))
				}
			}
			if err := vm.HostChargeMemory(hostaccess.VM(rt), int64(total)); err != nil {
				return quickjs.Value{}, err
			}
			r := hostaccess.VM(rt)
			joined, err := r.NewTypedArrayOf("Uint8Array", r.NewArrayBufferOf(bytes.Join(pieces, nil), false, false))
			return hostaccess.Wrap(rt, joined).(quickjs.Value), err
		},
		// after calls fn in ms milliseconds without keeping the loop running
		// for it. A host with no loop may have a setTimeout of its own.
		"after": func(ms float64, fn quickjs.Value) error {
			if loop != nil {
				loop.arm(fn, ms, timerIdle, nil)
				return nil
			}
			if set, err := rt.Get("setTimeout"); err == nil && set.IsFunction() {
				_, err := set.Call(fn, ms)
				return err
			}
			return nil
		},
		"btoa": func(s string) (string, error) {
			// btoa works on bytes, spelled as a string of code units below 256.
			b := make([]byte, 0, len(s))
			for _, r := range []rune(s) {
				if r > 0xFF {
					return "", errors.New(
						"the string contains a character outside the byte range")
				}
				b = append(b, byte(r))
			}
			return base64.StdEncoding.EncodeToString(b), nil
		},
		"atob": func(s string) (string, error) {
			b, err := decodeBase64Loosely(s)
			if err != nil {
				return "", err
			}
			out := make([]rune, len(b))
			for i, c := range b {
				out[i] = rune(c)
			}
			return string(out), nil
		},
		"digest": func(r *quickjs.Runtime, name string, data quickjs.Value) (quickjs.Value, error) {
			b, ok := data.Bytes()
			if !ok {
				return quickjs.Value{}, rt.Throw(rt.NewError("TypeError",
					"the data must be a typed array or an ArrayBuffer"))
			}
			sum, err := digest(name, b)
			if err != nil {
				return quickjs.Value{}, err
			}
			return r.NewBytes(sum), nil
		},
	}); err != nil {
		return nil, err
	}
	text, err := textHost(rt)
	if err != nil {
		return nil, err
	}
	if err := setAll(host, text); err != nil {
		return nil, err
	}
	if err := setBuffers(rt, host); err != nil {
		return nil, err
	}
	m := &messaging{rt: rt, loop: loop, ports: map[int]*portEnd{}}
	if err := setAll(host, m.host()); err != nil {
		return nil, err
	}

	api, err := evalWithHost(rt, "<webapis>", webAPIsJS, host)
	if err != nil {
		return nil, err
	}
	// Each name goes on the global object, which is where a program written for
	// a browser looks for it.
	for _, name := range []string{
		"URL", "URLSearchParams", "TextEncoder", "TextDecoder",
		"atob", "btoa", "structuredClone", "performance", "crypto",
		"AbortController", "AbortSignal", "Event", "EventTarget",
		"Blob", "File", "FormData", "URLPattern",
		"DOMException", "MessageChannel", "MessagePort", "MessageEvent", "BroadcastChannel",
	} {
		v, err := api.Get(name)
		if err != nil {
			return nil, err
		}
		if err := rt.Set(name, v); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// decodeBase64Loosely decodes what atob accepts: padding is optional, and
// whitespace anywhere is ignored.
func decodeBase64Loosely(s string) ([]byte, error) {
	clean := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case ' ', '\t', '\n', '\r', '\f':
		default:
			clean = append(clean, c)
		}
	}
	for len(clean)%4 != 0 {
		clean = append(clean, '=')
	}
	b, err := base64.StdEncoding.DecodeString(string(clean))
	if err != nil {
		return nil, errors.New("the string is not correctly encoded")
	}
	return b, nil
}

// digest is the one-shot hash behind crypto.subtle.digest.
func digest(name string, data []byte) ([]byte, error) {
	switch name {
	case "SHA-1":
		sum := sha1.Sum(data)
		return sum[:], nil
	case "SHA-256":
		sum := sha256.Sum256(data)
		return sum[:], nil
	case "SHA-384":
		sum := sha512.Sum384(data)
		return sum[:], nil
	case "SHA-512":
		sum := sha512.Sum512(data)
		return sum[:], nil
	}
	return nil, errors.New("unsupported digest algorithm: " + name)
}

// webAPIsJS is everything above that is better said in script: the interfaces,
// their getters and setters, and the parsing.
const webAPIsJS = `(function (host) {
  "use strict";
` + toTextJS + `
  // --- Text ---------------------------------------------------------------

  const {apply, getOwnPropertyDescriptor, getPrototypeOf} = Reflect;
  const {fill} = Uint8Array.prototype;
  const byteLength = getOwnPropertyDescriptor(getPrototypeOf(Uint8Array.prototype), "byteLength").get;

  // The encoder produces well-formed UTF-8, which means an unpaired surrogate
  // becomes U+FFFD: that is what the standard says, and what makes the result
  // safe to hand to anything expecting UTF-8.
  class TextEncoder {
    constructor() { host.cloneAs(this, "opaque"); }
    get encoding() { return "utf-8"; }
    encode(input = "") { return host.encode(toText(input)); }
    encodeInto(source, dest) {
      const s = toText(source);
      if (host.bufferKind(dest) !== "Uint8Array") {
        throw new TypeError('The "dest" argument must be an instance of Uint8Array');
      }
      if (apply(byteLength, dest, []) === 0) return {read: 0, written: 0};
      // Filling none of it throws for an immutable buffer, as writing would.
      apply(fill, dest, [0, 0, 0]);
      return host.encodeInto(s, dest);
    }
  }

  class TextDecoder {
    constructor(label = "utf-8", options = {}) {
      host.cloneAs(this, "opaque");
      const enc = toText(label).toLowerCase();
      if (enc !== "utf-8" && enc !== "utf8" && enc !== "unicode-1-1-utf-8") {
        throw new RangeError("only utf-8 is supported, not " + label);
      }
      this._fatal = !!options.fatal;
      this._bom = !options.ignoreBOM;
      // What a chunk ended in the middle of, kept for the next one.
      this._pending = null;
      // Whether the stream has given a character yet: only its first can be
      // a byte order mark.
      this._started = false;
      // Whether the last call was a stream's, whose state the next continues.
      this._streaming = false;
    }
    get encoding() { return "utf-8"; }
    get fatal() { return this._fatal; }
    get ignoreBOM() { return !this._bom; }
    decode(input, options = {}) {
      if (input !== undefined && !host.bufferKind(input)) throw new TypeError("a decoder takes an ArrayBuffer or a view of one");
      const streaming = !!options.stream;
      if (!this._streaming) {
        // A call after a whole decode, or the first, starts a stream anew.
        this._pending = null;
        this._started = false;
      }
      this._streaming = streaming;
      const pending = this._pending;
      this._pending = null;
      // The host leaves what the chunk ends in the middle of in _pending.
      let out = host.decode(this, input, pending, streaming, this._fatal);
      if (out.length > 0 && !this._started) {
        this._started = true;
        if (this._bom && out.charCodeAt(0) === 0xfeff) out = out.slice(1);
      }
      return out;
    }
  }

  // --- URLPattern -----------------------------------------------------------

  // A pattern is compiled to a regular expression with named groups, which is
  // what the syntax is a shorthand for: ":id" is a segment, "*" is anything,
  // and what is written in parentheses is a matcher of your own.
  //
  // The parts of a URL a pattern does not mention match anything, so
  // new URLPattern({pathname: "/books/:id"}) is about the path alone.
  const patternParts = [
    "protocol", "username", "password", "hostname", "port",
    "pathname", "search", "hash",
  ];

  function compilePart(pattern, part) {
    // A part nobody constrained matches whatever is there.
    if (pattern === undefined || pattern === "*") {
      return {source: "^.*$", names: [], wild: true};
    }
    const names = [];
    const segment = part === "pathname";
    // What one :name may match: a path stops at a separator, everything else
    // does not.
    const one = segment ? "[^/]+?" : "[^]+?";
    let out = "^";
    let i = 0;
    let unnamed = 0;
    while (i < pattern.length) {
      const c = pattern[i];
      if (c === ":") {
        let j = i + 1;
        while (j < pattern.length && /[\w$]/.test(pattern[j])) j++;
        if (j === i + 1) throw new TypeError("a : must be followed by a name");
        const name = pattern.slice(i + 1, j);
        names.push(name);
        i = j;
        // A name may be followed by its own matcher, and then by how many of
        // it there may be.
        let body = one;
        if (pattern[i] === "(") {
          const end = matchingParen(pattern, i);
          body = pattern.slice(i + 1, end);
          i = end + 1;
        }
        const mod = modifierAt(pattern, i);
        i += mod.length;
        // An optional segment takes the separator before it with it, so that
        // /items/:id? matches /items as well as /items/7 -- and does not ask
        // for /items// in between.
        if (segment && (mod === "?" || mod === "*") && out.endsWith("\\/")) {
          out = out.slice(0, -2);
        }
        out += group(name, body, mod, segment);
        continue;
      }
      if (c === "*") {
        const name = String(unnamed++);
        names.push(name);
        out += "(?<" + safeName(name) + ">.*)";
        i++;
        continue;
      }
      if (c === "(") {
        const end = matchingParen(pattern, i);
        const name = String(unnamed++);
        names.push(name);
        out += "(?<" + safeName(name) + ">" + pattern.slice(i + 1, end) + ")";
        i = end + 1;
        continue;
      }
      if (c === "{") {
        // A braced group is a piece that may repeat or be left out; what is
        // inside it is a pattern of its own.
        const end = matchingBrace(pattern, i);
        const inner = compilePart(pattern.slice(i + 1, end), part);
        i = end + 1;
        const mod = modifierAt(pattern, i);
        i += mod.length;
        names.push(...inner.names);
        out += "(?:" + inner.source.slice(1, -1) + ")" + (mod || "");
        continue;
      }
      out += escapeRe(c);
      i++;
    }
    return {source: out + "$", names, wild: false};
  }

  function group(name, body, mod, segment) {
    const named = "(?<" + safeName(name) + ">" + body + ")";
    switch (mod) {
      case "?": return segment ? "(?:\\/" + named + ")?" : named + "?";
      case "*": return segment ? "(?:\\/" + starred(name, body) + ")?" : named + "*";
      case "+": return segment ? starred(name, body) : named + "+";
    }
    return named;
  }

  // A repeated segment is itself and everything after it, separators and all.
  const starred = (name, body) =>
    "(?<" + safeName(name) + ">" + body + "(?:\\/" + body + ")*)";

  function modifierAt(pattern, i) {
    const c = pattern[i];
    return c === "?" || c === "*" || c === "+" ? c : "";
  }

  // A group name has to be an identifier, and a wildcard's name is a number.
  const safeName = (name) => /^[A-Za-z_$]/.test(name) ? name : "_" + name;

  function matchingParen(s, at) {
    let depth = 0;
    for (let i = at; i < s.length; i++) {
      if (s[i] === "\\") { i++; continue; }
      if (s[i] === "(") depth++;
      else if (s[i] === ")" && --depth === 0) return i;
    }
    throw new TypeError("a ( in a pattern was never closed");
  }

  function matchingBrace(s, at) {
    let depth = 0;
    for (let i = at; i < s.length; i++) {
      if (s[i] === "\\") { i++; continue; }
      if (s[i] === "{") depth++;
      else if (s[i] === "}" && --depth === 0) return i;
    }
    throw new TypeError("a { in a pattern was never closed");
  }

  const escapeRe = (c) => /[\\^$.*+?()[\]{}|\/]/.test(c) ? "\\" + c : c;

  class URLPattern {
    constructor(input = {}, baseURL) {
      let init = input;
      if (typeof input === "string" || typeof input === "symbol") {
        // A whole URL as a pattern: its parts are taken apart the way a URL's
        // are, which is why a base is allowed here too.
        init = patternFromString(input, baseURL);
      } else if (baseURL !== undefined) {
        init = {...patternFromString("", baseURL), ...input};
      }
      const parts = {};
      for (const part of patternParts) {
        const source = init[part];
        const compiled = compilePart(source, part);
        parts[part] = compiled;
        this[part] = source === undefined ? "*" : source;
        Object.defineProperty(this, "_" + part, {
          value: {re: new RegExp(compiled.source, part === "protocol" ? "i" : ""),
                  names: compiled.names, wild: compiled.wild},
        });
      }
      Object.defineProperty(this, "_parts", {value: parts});
    }

    test(input, baseURL) { return this.exec(input, baseURL) !== null; }

    exec(input, baseURL) {
      if (typeof input === "symbol") toText(input);
      let url;
      try {
        url = typeof input === "string" ? new URL(input, baseURL)
          : new URL(input.href !== undefined ? input.href : toText(input), baseURL);
      } catch (e) {
        return null;
      }
      const values = {
        protocol: url.protocol.replace(/:$/, ""),
        username: url.username,
        password: url.password,
        hostname: url.hostname,
        port: url.port,
        pathname: url.pathname,
        search: url.search.replace(/^[?]/, ""),
        hash: url.hash.replace(/^#/, ""),
      };
      const out = {inputs: baseURL === undefined ? [input] : [input, baseURL]};
      for (const part of patternParts) {
        const compiled = this["_" + part];
        const found = compiled.re.exec(values[part]);
        if (found === null) return null;
        const groups = {};
        for (const name of compiled.names) {
          groups[name] = found.groups ? found.groups[safeName(name)] : undefined;
        }
        out[part] = {input: values[part], groups};
      }
      return out;
    }
  }

  // patternFromString takes a pattern written as a whole URL apart. The parts
  // are split on the characters that separate them rather than parsed, since
  // what is between them is a pattern and not a URL.
  function patternFromString(text, baseURL) {
    const init = {};
    let rest = toText(text);
    if (baseURL !== undefined) {
      const base = new URL(baseURL);
      init.protocol = base.protocol.replace(/:$/, "");
      init.hostname = base.hostname;
      if (base.port) init.port = base.port;
    }
    const scheme = /^([\w+.-]+):\/\//.exec(rest);
    if (scheme) {
      init.protocol = scheme[1];
      rest = rest.slice(scheme[0].length);
      const slash = rest.indexOf("/");
      const authority = slash < 0 ? rest : rest.slice(0, slash);
      rest = slash < 0 ? "" : rest.slice(slash);
      const colon = authority.lastIndexOf(":");
      if (colon > 0 && !authority.slice(colon).includes("}")) {
        init.hostname = authority.slice(0, colon);
        init.port = authority.slice(colon + 1);
      } else {
        init.hostname = authority;
      }
    }
    // Where the query and the fragment begin cannot be found by looking for
    // the characters that start them: the ? of "/items/:id?" is a modifier,
    // not a query. What tells them apart is what comes before.
    const {query, hash} = separators(rest);
    if (hash >= 0) {
      init.hash = rest.slice(hash + 1);
      rest = rest.slice(0, hash);
    }
    if (query >= 0) {
      init.search = rest.slice(query + 1);
      rest = rest.slice(0, query);
    }
    if (rest !== "") init.pathname = rest;
    return init;
  }

  // separators walks a pattern and reports where the query and the fragment
  // begin, skipping what belongs to a name, a group or a matcher.
  function separators(pattern) {
    let query = -1, hash = -1;
    // modifiable is true just after something a ? or a + could apply to.
    let modifiable = false;
    for (let i = 0; i < pattern.length; i++) {
      const c = pattern[i];
      if (c === "\\") { i++; modifiable = false; continue; }
      if (c === ":") {
        let j = i + 1;
        while (j < pattern.length && /[\w$]/.test(pattern[j])) j++;
        i = j - 1;
        modifiable = true;
        continue;
      }
      if (c === "(") { i = matchingParen(pattern, i); modifiable = true; continue; }
      if (c === "{") { i = matchingBrace(pattern, i); modifiable = true; continue; }
      if (c === "*") { modifiable = true; continue; }
      if (c === "?" && modifiable) { modifiable = false; continue; }
      if (c === "+" && modifiable) { modifiable = false; continue; }
      if (c === "?" && query < 0 && hash < 0) { query = i; modifiable = false; continue; }
      if (c === "#" && hash < 0) { hash = i; modifiable = false; continue; }
      modifiable = false;
    }
    return {query, hash};
  }

  // --- Blob and FormData ---------------------------------------------------

  // blobs are the Blobs this runtime made, which clone as Blobs.
  const blobs = new WeakSet();

  // A Blob is bytes with a type. It is not a file on a disk and never becomes
  // one: what is here is the part of it a program uses to move bytes around --
  // building them out of pieces, cutting them up, and handing them to a
  // request or a response.
  class Blob {
    constructor(parts = [], options = {}) {
      host.cloneAs(this, "host");
      blobs.add(this);
      const pieces = [];
      for (const part of parts) {
        pieces.push(part instanceof Blob ? part._bytes : host.bufferKind(part) ? part : new TextEncoder().encode(toText(part)));
      }
      Object.defineProperty(this, "_bytes", {value: host.joinBytes(pieces)});
      Object.defineProperty(this, "_type", {value: toText((options && options.type) || "").toLowerCase()});
    }
    // What a Blob is lives in it, not in properties of its own, as in Node:
    // Object.keys and a clone see none.
    get type() { return this._type; }
    get [Symbol.toStringTag]() { return "Blob"; }
    get size() { return this._bytes.length; }
    async text() { return new TextDecoder().decode(this._bytes); }
    async bytes() { return this._bytes.slice(); }
    async arrayBuffer() {
      const b = this._bytes;
      return b.buffer.slice(b.byteOffset, b.byteOffset + b.byteLength);
    }
    slice(start = 0, end = this.size, type = "") {
      return new Blob([this._bytes.slice(start, end)], {type});
    }
    stream() {
      if (typeof ReadableStream === "undefined") {
        throw new TypeError("this runtime has no streams");
      }
      return ReadableStream.from([this._bytes.slice()]);
    }
  }

  // A File is a Blob with a name, which is what a form sends and what a
  // program reading one asks for.
  class File extends Blob {
    constructor(parts, name, options = {}) {
      super(parts, options);
      Object.defineProperty(this, "_name", {value: toText(name)});
      Object.defineProperty(this, "_lastModified", {value: options && options.lastModified !== undefined
        ? Number(options.lastModified) : Date.now()});
    }
    get name() { return this._name; }
    get lastModified() { return this._lastModified; }
    get [Symbol.toStringTag]() { return "File"; }
  }

  // FormData keeps its entries in order and allows a name more than once,
  // which is the whole reason it is not an object.
  class FormData {
    constructor() {
      host.cloneAs(this, "unsupported");
      Object.defineProperty(this, "_entries", {value: [], writable: true});
    }
    append(name, value, filename) {
      this._entries.push([toText(name), wrapEntry(value, filename)]);
    }
    set(name, value, filename) {
      const key = toText(name);
      const at = this._entries.findIndex(e => e[0] === key);
      const entry = [key, wrapEntry(value, filename)];
      if (at < 0) this._entries.push(entry);
      else {
        this._entries[at] = entry;
        this._entries = this._entries.filter((e, i) => i <= at || e[0] !== key);
      }
    }
    get(name) {
      const key = toText(name);
      const found = this._entries.find(e => e[0] === key);
      return found ? found[1] : null;
    }
    getAll(name) {
      const key = toText(name);
      return this._entries.filter(e => e[0] === key).map(e => e[1]);
    }
    has(name) {
      const key = toText(name);
      return this._entries.some(e => e[0] === key);
    }
    delete(name) {
      const key = toText(name);
      this._entries = this._entries.filter(e => e[0] !== key);
    }
    *entries() { for (const e of this._entries) yield [e[0], e[1]]; }
    *keys() { for (const e of this._entries) yield e[0]; }
    *values() { for (const e of this._entries) yield e[1]; }
    [Symbol.iterator]() { return this.entries(); }
    forEach(fn, thisArg) {
      for (const [k, v] of this._entries) fn.call(thisArg, v, k, this);
    }
  }

  // A value that is not a Blob is text; one that is, and is given a name,
  // becomes a File, since that is what the other end will see.
  function wrapEntry(value, filename) {
    if (value instanceof Blob) {
      if (filename === undefined) {
        return value instanceof File ? value : new File([value], "blob", {type: value.type});
      }
      return new File([value], toText(filename), {type: value.type});
    }
    return toText(value);
  }

  // --- URL ----------------------------------------------------------------

  const specialPorts = {"http:": "80", "https:": "443", "ws:": "80", "wss:": "443", "ftp:": "21"};
  const isSpecial = (scheme) => Object.prototype.hasOwnProperty.call(specialPorts, scheme) || scheme === "file:";

  function encodeSet(s, extra) {
    let out = "";
    for (const ch of s) {
      const code = ch.codePointAt(0);
      if (code <= 0x20 || code >= 0x7f || extra.includes(ch)) {
        for (const b of new TextEncoder().encode(ch)) {
          out += "%" + b.toString(16).toUpperCase().padStart(2, "0");
        }
      } else {
        out += ch;
      }
    }
    return out;
  }

  // normalizePath takes a path's segments as the URL standard's path state
  // does, which is what makes a/b/../c into a/c: a dot segment ("." or
  // "%2e") is dropped, a double-dot one (".." in any spelling with %2e) drops
  // the segment before it -- but for a file URL's drive, which stays -- and
  // either, last, leaves the path ending in a slash; an empty segment is a
  // segment and stays.
  function normalizePath(path, file) {
    const parts = path.split("/");
    const segments = [];
    for (let i = path.startsWith("/") ? 1 : 0; i < parts.length; i++) {
      const p = parts[i], lower = p.toLowerCase(), last = i === parts.length - 1;
      if (lower === ".." || lower === ".%2e" || lower === "%2e." || lower === "%2e%2e") {
        if (segments.length > 0 && !(file && segments.length === 1 && /^[A-Za-z]:$/.test(segments[0]))) {
          segments.pop();
        }
        if (last) segments.push("");
      } else if (lower === "." || lower === "%2e") {
        if (last) segments.push("");
      } else {
        segments.push(p);
      }
    }
    return "/" + segments.join("/");
  }

  // invalidURL is the error a URL that does not parse throws, with the code
  // and the input node's has.
  function invalidURL(input) {
    const e = new TypeError("Invalid URL");
    e.code = "ERR_INVALID_URL";
    e.input = toText(input);
    return e;
  }

  function parseURL(input, base) {
    let rest = toText(input).trim().replace(/[\t\n\r]/g, "");
    // authority says the URL has one, "//" and a host, empty or not, which
    // only a special scheme's URL always has.
    const url = {scheme: "", username: "", password: "", host: "", port: "",
                 path: "", query: null, fragment: null, authority: false};

    const schemeMatch = /^([A-Za-z][A-Za-z0-9+\-.]*):/.exec(rest);
    if (schemeMatch) {
      url.scheme = schemeMatch[1].toLowerCase() + ":";
      rest = rest.slice(schemeMatch[0].length);
    } else if (base) {
      // A relative reference takes everything up to the part it replaces.
      return resolveRelative(rest, base);
    } else {
      throw invalidURL(input);
    }

    if (isSpecial(url.scheme)) rest = rest.replace(/^[\\/]{2}/, "//");
    if (rest.startsWith("//")) {
      url.authority = true;
      rest = rest.slice(2);
      let authority = rest;
      const end = authority.search(/[/?#]/);
      if (end >= 0) { authority = authority.slice(0, end); rest = rest.slice(end); }
      else rest = "";
      const at = authority.lastIndexOf("@");
      if (at >= 0) {
        const creds = authority.slice(0, at);
        authority = authority.slice(at + 1);
        const colon = creds.indexOf(":");
        url.username = colon < 0 ? creds : creds.slice(0, colon);
        url.password = colon < 0 ? "" : creds.slice(colon + 1);
      }
      if (authority.startsWith("[")) {
        const close = authority.indexOf("]");
        url.host = authority.slice(0, close + 1).toLowerCase();
        const after = authority.slice(close + 1);
        if (after.startsWith(":")) url.port = after.slice(1);
      } else {
        const colon = authority.lastIndexOf(":");
        if (colon >= 0) {
          url.host = authority.slice(0, colon).toLowerCase();
          url.port = authority.slice(colon + 1);
        } else {
          url.host = authority.toLowerCase();
        }
      }
      if (url.port !== "" && !/^\d*$/.test(url.port)) {
        throw invalidURL(input);
      }
      if (url.port === specialPorts[url.scheme]) url.port = "";
      // A file URL's host localhost is the local machine, which is no host.
      if (url.scheme === "file:" && url.host === "localhost") url.host = "";
      if (isSpecial(url.scheme) && url.host === "" && url.scheme !== "file:") {
        throw invalidURL(input);
      }
    } else if (isSpecial(url.scheme) && url.scheme !== "file:") {
      throw invalidURL(input);
    }

    const hash = rest.indexOf("#");
    if (hash >= 0) { url.fragment = rest.slice(hash + 1); rest = rest.slice(0, hash); }
    const q = rest.indexOf("?");
    if (q >= 0) { url.query = rest.slice(q + 1); rest = rest.slice(0, q); }
    url.path = rest;
    // A file URL's drive may be written C| for C:.
    if (url.scheme === "file:") url.path = url.path.replace(/^\/([A-Za-z])\|(?=[/\\?#]|$)/, "/$1:");
    // A special scheme's path is segments, and an empty one is "/"; another
    // scheme's is segments where it starts from the root, and otherwise
    // empty (foo://h) or opaque (mailto:x).
    if (isSpecial(url.scheme) || url.path.startsWith("/")) {
      url.path = normalizePath(url.path, url.scheme === "file:");
    }
    return url;
  }

  // A relative reference is resolved against a base, which is RFC 3986's merge.
  function resolveRelative(ref, base) {
    const url = {scheme: base.scheme, username: base.username, password: base.password,
                 host: base.host, port: base.port, path: base.path,
                 query: base.query, fragment: null, authority: base.authority};
    if (ref === "") { url.query = base.query; return url; }
    if (ref.startsWith("#")) { url.fragment = ref.slice(1); url.query = base.query; return url; }
    if (ref.startsWith("//")) return parseURL(base.scheme + ref);

    let rest = ref;
    const hash = rest.indexOf("#");
    if (hash >= 0) { url.fragment = rest.slice(hash + 1); rest = rest.slice(0, hash); }
    const q = rest.indexOf("?");
    if (q >= 0) { url.query = rest.slice(q + 1); rest = rest.slice(0, q); }
    else url.query = rest === "" ? base.query : null;

    if (rest === "") { url.path = base.path; return url; }
    if (url.scheme === "file:") {
      // A file URL's drive: a reference that starts with one is a path of
      // its own, and a path from the root keeps the base's drive.
      const drive = /^\/?([A-Za-z])[:|](?=\/|$)/;
      const own = drive.exec(rest);
      if (own) {
        url.path = normalizePath("/" + own[1] + ":" + rest.slice(own[0].length), true);
        return url;
      }
      const baseDrive = /^\/[A-Za-z]:(?=\/|$)/.exec(base.path);
      if (rest.startsWith("/") && baseDrive) {
        url.path = normalizePath(baseDrive[0] + rest, true);
        return url;
      }
    }
    if (rest.startsWith("/")) url.path = normalizePath(rest, url.scheme === "file:");
    else {
      const dir = base.path.slice(0, base.path.lastIndexOf("/") + 1);
      url.path = normalizePath(dir + rest, url.scheme === "file:");
    }
    return url;
  }

  function serialize(u, excludeFragment) {
    let out = u.scheme;
    if (u.host !== "" || u.scheme === "file:" || u.authority) {
      out += "//";
      if (u.username !== "" || u.password !== "") {
        out += u.username;
        if (u.password !== "") out += ":" + u.password;
        out += "@";
      }
      out += u.host;
      if (u.port !== "") out += ":" + u.port;
    }
    out += u.path;
    if (u.query !== null) out += "?" + u.query;
    if (!excludeFragment && u.fragment !== null) out += "#" + u.fragment;
    return out;
  }

  const internal = new WeakMap();

  class URLSearchParams {
    constructor(init = "") {
      host.cloneAs(this, "unsupported");
      let pairs = [];
      if (typeof init === "string") {
        pairs = parseQuery(init);
      } else if (init instanceof URLSearchParams) {
        pairs = internal.get(init).pairs.map(p => p.slice());
      } else if (Array.isArray(init)) {
        pairs = init.map(p => [toText(p[0]), toText(p[1])]);
      } else if (init && (typeof init === "object" || typeof init === "function")) {
        for (const k of Reflect.ownKeys(init)) {
          if (getOwnPropertyDescriptor(init, k)?.enumerable) pairs.push([toText(k), toText(init[k])]);
        }
      } else {
        pairs = parseQuery(toText(init));
      }
      internal.set(this, {pairs, url: null});
    }
    get size() { return internal.get(this).pairs.length; }
    append(name, value) {
      internal.get(this).pairs.push([toText(name), toText(value)]);
      update(this);
    }
    delete(name, value) {
      const state = internal.get(this);
      const n = toText(name), of = value === undefined ? value : toText(value);
      state.pairs = state.pairs.filter(([k, v]) => k !== n || (of !== undefined && v !== of));
      update(this);
    }
    get(name) {
      const n = toText(name);
      const hit = internal.get(this).pairs.find(([k]) => k === n);
      return hit === undefined ? null : hit[1];
    }
    getAll(name) {
      const n = toText(name);
      return internal.get(this).pairs.filter(([k]) => k === n).map(([, v]) => v);
    }
    has(name, value) {
      const n = toText(name), of = value === undefined ? value : toText(value);
      return internal.get(this).pairs.some(
        ([k, v]) => k === n && (of === undefined || v === of));
    }
    set(name, value) {
      const state = internal.get(this);
      const n = toText(name);
      const at = state.pairs.findIndex(([k]) => k === n);
      if (at < 0) state.pairs.push([n, toText(value)]);
      else {
        state.pairs[at] = [n, toText(value)];
        state.pairs = state.pairs.filter(([k], i) => k !== n || i === at);
      }
      update(this);
    }
    sort() {
      const state = internal.get(this);
      state.pairs.sort((a, b) => a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : 0);
      update(this);
    }
    forEach(fn, thisArg) {
      for (const [k, v] of internal.get(this).pairs.slice()) fn.call(thisArg, v, k, this);
    }
    *entries() { for (const p of internal.get(this).pairs.slice()) yield [p[0], p[1]]; }
    *keys() { for (const [k] of internal.get(this).pairs.slice()) yield k; }
    *values() { for (const [, v] of internal.get(this).pairs.slice()) yield v; }
    [Symbol.iterator]() { return this.entries(); }
    toString() {
      return internal.get(this).pairs
        .map(([k, v]) => encodeQuery(k) + "=" + encodeQuery(v)).join("&");
    }
  }

  function parseQuery(s) {
    const out = [];
    for (const part of toText(s).replace(/^\?/, "").split("&")) {
      if (part === "") continue;
      const eq = part.indexOf("=");
      const k = eq < 0 ? part : part.slice(0, eq);
      const v = eq < 0 ? "" : part.slice(eq + 1);
      out.push([decodeQuery(k), decodeQuery(v)]);
    }
    return out;
  }

  function decodeQuery(s) {
    try { return decodeURIComponent(s.replace(/\+/g, " ")); }
    catch (e) { return s.replace(/\+/g, " "); }
  }

  function encodeQuery(s) {
    return encodeURIComponent(s).replace(/%20/g, "+").replace(/[!'()~]/g,
      c => "%" + c.charCodeAt(0).toString(16).toUpperCase());
  }

  // Writing to the parameters rewrites the query of the URL they came from.
  function update(params) {
    const state = internal.get(params);
    if (state.url === null) return;
    const text = params.toString();
    internal.get(state.url).url.query = text === "" ? null : text;
  }

  class URL {
    constructor(input, base) {
      host.cloneAs(this, "unsupported");
      let parsedBase = null;
      if (base !== undefined) {
        parsedBase = base instanceof URL ? internal.get(base).url : parseURL(toText(base));
      }
      const url = parseURL(toText(input), parsedBase);
      const params = new URLSearchParams(url.query === null ? "" : url.query);
      internal.set(this, {url, params});
      internal.get(params).url = this;
    }
    get href() { return serialize(internal.get(this).url); }
    set href(v) {
      const url = parseURL(toText(v));
      const state = internal.get(this);
      state.url = url;
      const params = new URLSearchParams(url.query === null ? "" : url.query);
      internal.get(params).url = this;
      state.params = params;
    }
    get protocol() { return internal.get(this).url.scheme; }
    set protocol(v) {
      const s = toText(v).replace(/:*$/, "") + ":";
      if (/^[A-Za-z][A-Za-z0-9+\-.]*:$/.test(s)) internal.get(this).url.scheme = s.toLowerCase();
    }
    get username() { return internal.get(this).url.username; }
    set username(v) { internal.get(this).url.username = encodeSet(toText(v), ":@/?#"); }
    get password() { return internal.get(this).url.password; }
    set password(v) { internal.get(this).url.password = encodeSet(toText(v), ":@/?#"); }
    get host() {
      const u = internal.get(this).url;
      return u.port === "" ? u.host : u.host + ":" + u.port;
    }
    set host(v) {
      const s = toText(v);
      const colon = s.lastIndexOf(":");
      const u = internal.get(this).url;
      if (colon > 0 && !s.endsWith("]")) {
        u.host = s.slice(0, colon).toLowerCase();
        u.port = s.slice(colon + 1) === specialPorts[u.scheme] ? "" : s.slice(colon + 1);
      } else {
        u.host = s.toLowerCase();
      }
    }
    get hostname() { return internal.get(this).url.host; }
    set hostname(v) { internal.get(this).url.host = toText(v).toLowerCase(); }
    get port() { return internal.get(this).url.port; }
    set port(v) {
      const u = internal.get(this).url;
      const s = toText(v);
      if (s === "") { u.port = ""; return; }
      if (/^\d+$/.test(s)) u.port = s === specialPorts[u.scheme] ? "" : s;
    }
    get pathname() { return internal.get(this).url.path; }
    set pathname(v) {
      const u = internal.get(this).url;
      u.path = normalizePath(encodeSet(toText(v), "?#"), u.scheme === "file:");
    }
    get search() {
      const q = internal.get(this).url.query;
      return q === null || q === "" ? "" : "?" + q;
    }
    set search(v) {
      const s = toText(v).replace(/^\?/, "");
      const state = internal.get(this);
      state.url.query = s === "" ? null : encodeSet(s, "#");
      const params = new URLSearchParams(s);
      internal.get(params).url = this;
      state.params = params;
    }
    get searchParams() { return internal.get(this).params; }
    get hash() {
      const f = internal.get(this).url.fragment;
      return f === null || f === "" ? "" : "#" + f;
    }
    set hash(v) {
      const s = toText(v).replace(/^#/, "");
      internal.get(this).url.fragment = s === "" ? null : encodeSet(s, "");
    }
    get origin() {
      const u = internal.get(this).url;
      if (!isSpecial(u.scheme) || u.scheme === "file:") return "null";
      return u.scheme + "//" + u.host + (u.port === "" ? "" : ":" + u.port);
    }
    toString() { return this.href; }
    toJSON() { return this.href; }
    static canParse(input, base) { return parsed(input, base) !== null; }
    static parse(input, base) { return parsed(input, base); }
  }

  // parsed is the URL of the two, or null; what is no text throws all the same.
  function parsed(input, base) {
    const text = toText(input), from = base === undefined ? base : toText(base);
    try { return new URL(text, from); } catch (e) { return null; }
  }

  // --- Events and abortion -------------------------------------------------

  // trusted holds the events dispatched here rather than by a script.
  const trusted = new WeakSet();

  class Event {
    constructor(type, init = {}) {
      host.cloneAs(this, "opaque");
      this.type = toText(type);
      this.defaultPrevented = false;
      this.cancelable = !!init.cancelable;
      this.target = null;
    }
    get isTrusted() { return trusted.has(this); }
    preventDefault() { if (this.cancelable) this.defaultPrevented = true; }
    stopPropagation() {}
    stopImmediatePropagation() {}
  }

  class EventTarget {
    constructor() {
      host.cloneAs(this, "opaque");
      Object.defineProperty(this, "_listeners", {value: new Map()});
    }
    addEventListener(type, fn, options = {}) {
      const key = toText(type);
      if (typeof fn !== "function" && (!fn || typeof fn.handleEvent !== "function")) return;
      if (!this._listeners.has(key)) this._listeners.set(key, []);
      this._listeners.get(key).push({fn, once: !!options.once});
    }
    removeEventListener(type, fn) {
      const list = this._listeners.get(toText(type));
      if (!list) return;
      const at = list.findIndex(l => l.fn === fn);
      if (at >= 0) list.splice(at, 1);
    }
    dispatchEvent(event) {
      event.target = this;
      const list = (this._listeners.get(event.type) || []).slice();
      for (const l of list) {
        if (l.once) this.removeEventListener(event.type, l.fn);
        // A listener that throws does not stop the others: what it threw is
        // reported afterwards, uncaught, as Node reports it.
        try {
          if (typeof l.fn === "function") l.fn.call(this, event);
          else l.fn.handleEvent(event);
        } catch (e) {
          queueMicrotask(() => { throw e; });
        }
      }
      // A handler set through a property that is a plain one, which it is
      // for some, runs after the listeners; the ones setHandler keeps are
      // among them, where they were set.
      if (!(eventHandlers.get(this) || new Map()).has(event.type)) {
        const on = this["on" + event.type];
        if (typeof on === "function") {
          try { on.call(this, event); } catch (e) { queueMicrotask(() => { throw e; }); }
        }
      }
      return !event.defaultPrevented;
    }
  }
  const addListener = EventTarget.prototype.addEventListener;
  const removeListener = EventTarget.prototype.removeEventListener;
  const dispatch = EventTarget.prototype.dispatchEvent;

  // An event handler -- onmessage and the like -- is a listener that runs
  // where it was first set among the others, calling whatever the handler is
  // then, as the DOM has it; setting null takes it out.
  const eventHandlers = new WeakMap();
  function getHandler(target, type) {
    const h = (eventHandlers.get(target) || new Map()).get(type);
    return h ? h.fn : null;
  }
  function setHandler(target, type, fn) {
    let handlers = eventHandlers.get(target);
    if (!handlers) eventHandlers.set(target, handlers = new Map());
    let h = handlers.get(type);
    if (typeof fn !== "function") {
      if (h) {
        removeListener.call(target, type, h.listener);
        handlers.delete(type);
      }
      return;
    }
    if (h) {
      h.fn = fn;
      return;
    }
    h = {fn, listener: null};
    h.listener = function (event) { return h.fn.call(this, event); };
    handlers.set(type, h);
    addListener.call(target, type, h.listener);
  }

  // A signal any made follows the ones it was made of: sourcesOf has the
  // signals of a controller or a timeout behind it, and followersOf, for one of
  // those, what follows it. A source does not keep a follower alive (weak),
  // until something listens to it for the abort (held); weak is swept of those
  // that went each time it has grown to twice what the last sweep left.
  const sourcesOf = new WeakMap(), followersOf = new WeakMap();

  function follow(source, signal) {
    let f = followersOf.get(source);
    if (f === undefined) followersOf.set(source, f = {weak: [], held: new Set(), full: 16});
    if (f.weak.length >= f.full) {
      f.weak = f.weak.filter((r) => r.deref() !== undefined);
      f.full = Math.max(16, 2 * f.weak.length);
    }
    f.weak.push(new WeakRef(signal));
  }

  // hold keeps a follower alive while it has a listener for its abort.
  function hold(signal) {
    const sources = sourcesOf.get(signal);
    if (sources === undefined) return;
    const heard = (signal._listeners.get("abort") || []).length > 0;
    for (const source of sources) {
      const {held} = followersOf.get(source);
      if (heard) held.add(signal); else held.delete(signal);
    }
  }

  // abortSignal aborts a signal and those that follow it: all have their reason
  // before the first event is dispatched.
  function abortSignal(signal, reason) {
    if (signal.aborted) return;
    if (reason === undefined) reason = new DOMException("This operation was aborted", "AbortError");
    const aborted = [signal], f = followersOf.get(signal);
    if (f !== undefined) {
      followersOf.delete(signal);
      for (const r of f.weak) {
        const s = r.deref();
        if (s !== undefined && !s.aborted) aborted.push(s);
      }
    }
    for (const s of aborted) {
      s.aborted = true;
      s.reason = reason;
      for (const source of sourcesOf.get(s) || []) followersOf.get(source)?.held.delete(s);
      sourcesOf.delete(s);
    }
    for (const s of aborted) {
      const event = new Event("abort");
      trusted.add(event);
      dispatch.call(s, event);
    }
  }

  function badArgument(Ctor, code, message) {
    const e = new Ctor(message);
    e.code = code;
    return e;
  }

  class AbortSignal extends EventTarget {
    constructor() {
      super();
      this.aborted = false;
      this.reason = undefined;
    }
    get onabort() { return getHandler(this, "abort"); }
    set onabort(fn) { setHandler(this, "abort", fn); hold(this); }
    addEventListener(type, fn, options) { super.addEventListener(type, fn, options); hold(this); }
    removeEventListener(type, fn) { super.removeEventListener(type, fn); hold(this); }
    throwIfAborted() { if (this.aborted) throw this.reason; }
    static abort(reason) {
      const s = new AbortSignal();
      abortSignal(s, reason);
      return s;
    }
    // The wait does not keep a program running.
    static timeout(delay) {
      if (typeof delay !== "number") {
        throw badArgument(TypeError, "ERR_INVALID_ARG_TYPE", 'The "delay" argument must be of type number');
      }
      if (!Number.isInteger(delay) || delay < 0 || delay > 4294967295) {
        throw badArgument(RangeError, "ERR_OUT_OF_RANGE", 'The value of "delay" is out of range. It must be ' +
          (Number.isInteger(delay) ? ">= 0 && <= 4294967295" : "an integer") + ". Received " + delay);
      }
      const s = new AbortSignal();
      host.after(delay, () => {
        abortSignal(s, new DOMException("The operation was aborted due to timeout", "TimeoutError"));
      });
      return s;
    }
    static any(signals) {
      if (signals === null || typeof signals !== "object" || typeof signals[Symbol.iterator] !== "function") {
        throw badArgument(TypeError, "ERR_INVALID_ARG_TYPE", 'The "signals" argument must be an iterable of AbortSignals');
      }
      const all = [...signals], s = new AbortSignal();
      for (const from of all) {
        if (!(from instanceof AbortSignal)) {
          throw badArgument(TypeError, "ERR_INVALID_ARG_TYPE", 'The "signals" argument must hold only instances of AbortSignal');
        }
      }
      const first = all.find((from) => from.aborted);
      if (first !== undefined) {
        abortSignal(s, first.reason);
        return s;
      }
      const sources = new Set();
      for (const from of all) for (const source of sourcesOf.get(from) || [from]) sources.add(source);
      sourcesOf.set(s, sources);
      for (const source of sources) follow(source, s);
      return s;
    }
  }

  class AbortController {
    constructor() { host.cloneAs(this, "opaque"); this.signal = new AbortSignal(); }
    abort(reason) { abortSignal(this.signal, reason); }
  }

  // --- DOMException --------------------------------------------------------

  // The names a DOMException has a legacy code for, and the constants the
  // interface has for the codes.
  const domExceptionCodes = {
    IndexSizeError: 1, HierarchyRequestError: 3, WrongDocumentError: 4,
    InvalidCharacterError: 5, NoModificationAllowedError: 7, NotFoundError: 8,
    NotSupportedError: 9, InUseAttributeError: 10, InvalidStateError: 11,
    SyntaxError: 12, InvalidModificationError: 13, NamespaceError: 14,
    InvalidAccessError: 15, TypeMismatchError: 17, SecurityError: 18,
    NetworkError: 19, AbortError: 20, URLMismatchError: 21,
    QuotaExceededError: 22, TimeoutError: 23, InvalidNodeTypeError: 24,
    DataCloneError: 25,
  };
  const domExceptionConstants = [
    "INDEX_SIZE_ERR", "DOMSTRING_SIZE_ERR", "HIERARCHY_REQUEST_ERR",
    "WRONG_DOCUMENT_ERR", "INVALID_CHARACTER_ERR", "NO_DATA_ALLOWED_ERR",
    "NO_MODIFICATION_ALLOWED_ERR", "NOT_FOUND_ERR", "NOT_SUPPORTED_ERR",
    "INUSE_ATTRIBUTE_ERR", "INVALID_STATE_ERR", "SYNTAX_ERR",
    "INVALID_MODIFICATION_ERR", "NAMESPACE_ERR", "INVALID_ACCESS_ERR",
    "VALIDATION_ERR", "TYPE_MISMATCH_ERR", "SECURITY_ERR", "NETWORK_ERR",
    "ABORT_ERR", "URL_MISMATCH_ERR", "QUOTA_EXCEEDED_ERR", "TIMEOUT_ERR",
    "INVALID_NODE_TYPE_ERR", "DATA_CLONE_ERR",
  ];

  const domState = new WeakMap();
  function domOf(e) {
    const d = domState.get(e);
    if (d === undefined) throw new TypeError('Value of "this" must be of DOMException');
    return d;
  }

  class DOMException extends Error {
    constructor(message = "", options = "Error") {
      super();
      let name = "Error";
      if (options !== null && typeof options === "object") {
        if (options.name !== undefined) name = toText(options.name);
        if ("cause" in options) {
          Object.defineProperty(this, "cause", {value: options.cause, writable: true, configurable: true});
        }
      } else {
        name = toText(options);
      }
      domState.set(this, {name, message: toText(message)});
    }
    get name() { return domOf(this).name; }
    get message() { return domOf(this).message; }
    get code() { return domExceptionCodes[domOf(this).name] || 0; }
  }
  for (const key of ["name", "message", "code"]) {
    Object.defineProperty(DOMException.prototype, key, {enumerable: true});
  }
  Object.defineProperty(DOMException.prototype, Symbol.toStringTag, {value: "DOMException", configurable: true});
  domExceptionConstants.forEach((name, i) => {
    const d = {value: i + 1, enumerable: true};
    Object.defineProperty(DOMException, name, d);
    Object.defineProperty(DOMException.prototype, name, d);
  });

  // newDOMException is a DOMException Go makes: a clone's, whose stack is the
  // original's, or the DataCloneError a clone throws.
  function newDOMException(message, name, stack) {
    const e = new DOMException(message, name);
    if (stack !== undefined) {
      Object.defineProperty(e, "stack", {value: stack, writable: true, configurable: true});
    }
    return e;
  }

  // --- Messaging -----------------------------------------------------------

  const messageEventState = new WeakMap();
  function messageEventOf(e) {
    const d = messageEventState.get(e);
    if (d === undefined) throw new TypeError('Value of "this" must be of type MessageEvent');
    return d;
  }

  class MessageEvent extends Event {
    constructor(type, init = {}) {
      super(type, init);
      host.cloneAs(this, "unsupported");
      const {data = null, origin = "", lastEventId = "", source = null, ports = []} = init || {};
      messageEventState.set(this, {
        data, origin: toText(origin), lastEventId: toText(lastEventId), source,
        ports: Object.freeze(messagePorts(ports)),
      });
    }
    get data() { return messageEventOf(this).data; }
    get origin() { return messageEventOf(this).origin; }
    get lastEventId() { return messageEventOf(this).lastEventId; }
    get source() { return messageEventOf(this).source; }
    get ports() { return messageEventOf(this).ports; }
  }

  // messagePorts checks a MessageEvent's ports, which have to be ports, with
  // Node's messages.
  function messagePorts(ports) {
    const show = (v) => typeof v === "string" ? JSON.stringify(v)
      : v !== null && typeof v === "object"
        ? (Array.isArray(v) ? (v.length ? "[...]" : "[]") : (Object.keys(v).length ? "{...}" : "{}"))
        : String(v);
    if (ports === null || typeof ports !== "object") {
      throw new TypeError("MessageEvent constructor: eventInitDict.ports (" + show(ports) + ") is not iterable.");
    }
    if (typeof ports[Symbol.iterator] !== "function") {
      throw new TypeError("MessageEvent constructor: eventInitDict.ports is not iterable.");
    }
    const list = [...ports];
    list.forEach((p, i) => {
      if (!portIds.has(p)) {
        throw new TypeError("MessageEvent constructor: Expected eventInitDict.ports[" + i + "] (\"" + show(p) +
          "\") to be an instance of MessagePort.");
      }
    });
    return list;
  }

  // A port's id is what Go knows it by.
  const portIds = new WeakMap();
  const makingPort = Symbol("makingPort");
  function portIdOf(port) {
    const id = portIds.get(port);
    if (id === undefined) throw new TypeError('Value of "this" must be of type MessagePort');
    return id;
  }

  // transferList reads postMessage's second argument: a list, or an object
  // with one as its transfer.
  function transferList(options) {
    if (options === undefined || options === null) return [];
    if (typeof options === "object" && typeof options[Symbol.iterator] !== "function") {
      options = options.transfer;
      if (options === undefined) return [];
    }
    if (options === null || typeof options !== "object" || typeof options[Symbol.iterator] !== "function") {
      const e = new TypeError("Optional transferList argument must be an iterable");
      e.code = "ERR_INVALID_ARG_TYPE";
      throw e;
    }
    return [...options];
  }

  class MessagePort extends EventTarget {
    constructor(token, id) {
      if (token !== makingPort) {
        const e = new TypeError("Constructor cannot be called");
        e.code = "ERR_CONSTRUCT_CALL_INVALID";
        throw e;
      }
      super();
      host.cloneAs(this, "host");
      portIds.set(this, id);
    }
    postMessage(message, transfer = undefined) {
      host.portPost(portIdOf(this), message, transferList(transfer));
    }
    start() { host.portStart(portIdOf(this)); }
    close() { host.portClose(portIdOf(this)); }
    ref() { host.portRef(portIdOf(this), true); return this; }
    unref() { host.portRef(portIdOf(this), false); return this; }
    hasRef() { return host.portHasRef(portIdOf(this)); }
    get onmessage() { portIdOf(this); return getHandler(this, "message"); }
    set onmessage(fn) {
      portIdOf(this);
      // Setting the handler starts the port, as start() would.
      setHandler(this, "message", fn);
      if (typeof fn === "function") this.start();
    }
    get onmessageerror() { portIdOf(this); return getHandler(this, "messageerror"); }
    set onmessageerror(fn) {
      portIdOf(this);
      setHandler(this, "messageerror", fn);
    }

    // Node's ports are its event emitters too, whose listeners are given a
    // message's data rather than its event -- which is how parentPort is
    // listened to -- and a message listener starts the port.
    on(type, fn) { return this.addListener(type, fn); }
    addListener(type, fn) { nodeListen(this, type, fn, false); return this; }
    once(type, fn) { nodeListen(this, type, fn, true); return this; }
    off(type, fn) { return this.removeListener(type, fn); }
    removeListener(type, fn) {
      const list = nodeListeners.get(this) || [];
      const at = list.findIndex((l) => l.type === String(type) && l.fn === fn);
      if (at >= 0) {
        this.removeEventListener(list[at].type, list[at].listener);
        list.splice(at, 1);
      }
      return this;
    }
    removeAllListeners(type) {
      const list = nodeListeners.get(this) || [];
      for (const l of list.slice()) {
        if (type === undefined || l.type === String(type)) this.removeListener(l.type, l.fn);
      }
      return this;
    }
  }
  Object.defineProperty(MessagePort.prototype, Symbol.toStringTag, {value: "MessagePort", configurable: true});

  const nodeListeners = new WeakMap();
  function nodeListen(port, type, fn, once) {
    type = String(type);
    const call = type === "message" || type === "messageerror" ? (e) => fn.call(port, e.data)
      : type === "close" ? () => fn.call(port) : (e) => fn.call(port, e);
    const listener = once ? (e) => { port.removeListener(type, fn); call(e); } : call;
    let list = nodeListeners.get(port);
    if (!list) nodeListeners.set(port, list = []);
    list.push({type, fn, listener});
    port.addEventListener(type, listener);
    if (type === "message") port.start();
  }

  class MessageChannel {
    constructor() {
      const [port1, port2] = host.channel();
      Object.defineProperty(this, "port1", {value: port1, enumerable: true});
      Object.defineProperty(this, "port2", {value: port2, enumerable: true});
    }
  }

  // hostKind says what Go needs to know of an object it clones: whether it is
  // a port, which has to be transferred, or a DOMException, which clones as
  // one.
  function hostKind(v) {
    const id = portIds.get(v);
    if (id !== undefined) return ["port", id];
    if (blobs.has(v)) {
      // A File is a Blob with a name and a date, which it keeps.
      const file = v instanceof File;
      return ["blob", v._bytes, v.type, file, file ? v.name : "", file ? v.lastModified : 0];
    }
    const d = domState.get(v);
    if (d !== undefined) {
      const stack = v.stack;
      return ["dom", d.name, d.message, typeof stack === "string" ? stack : ""];
    }
    return undefined;
  }

  // deliver dispatches what arrived for a port. An exception a listener
  // throws is uncaught, as one from a timer is.
  function deliver(port, type, data, ports) {
    // A message is dispatched as the port's own, not through a dispatchEvent
    // the script may have put on it; its close is, as in Node.
    if (type === "close") port.dispatchEvent(new Event("close"));
    else dispatch.call(port, new MessageEvent(type, {data, ports}));
  }

  // receiveMessageOnPort takes the next message waiting on a port, if there
  // is one, as node's worker_threads does.
  function receiveMessageOnPort(port) {
    const id = portIds.get(port);
    if (id === undefined) {
      const e = new TypeError('The "port" argument must be a MessagePort instance');
      e.code = "ERR_INVALID_ARG_TYPE";
      throw e;
    }
    const got = host.portReceive(id);
    return got === null ? undefined : {message: got[0]};
  }

  // makeBlob makes the Blob, or the File, that one cloned from another stands
  // for.
  function makeBlob(bytes, type, file, name, lastModified) {
    return file ? new File([bytes], name, {type, lastModified}) : new Blob([bytes], {type});
  }

  host.bindMessaging((id) => new MessagePort(makingPort, id), newDOMException, hostKind, deliver,
    receiveMessageOnPort, makeBlob);

  // --- BroadcastChannel ----------------------------------------------------

  const broadcastState = new WeakMap();
  function broadcastOf(bc) {
    const s = broadcastState.get(bc);
    if (s === undefined) throw new TypeError('Value of "this" must be of type BroadcastChannel');
    return s;
  }

  // A BroadcastChannel hears what the others of its name -- in this runtime
  // and in its workers -- post.
  class BroadcastChannel extends EventTarget {
    constructor(name) {
      if (arguments.length === 0) {
        const e = new TypeError('The "name" argument must be specified');
        e.code = "ERR_MISSING_ARGS";
        throw e;
      }
      super();
      const s = {name: toText(name)};
      broadcastState.set(this, s);
      s.id = host.broadcastOpen(s.name, this);
    }
    get name() { return broadcastOf(this).name; }
    postMessage(message) {
      const s = broadcastOf(this);
      if (arguments.length === 0) {
        const e = new TypeError('The "message" argument must be specified');
        e.code = "ERR_MISSING_ARGS";
        throw e;
      }
      host.broadcastPost(s.id, message);
    }
    close() { host.portClose(broadcastOf(this).id); }
    ref() { host.portRef(broadcastOf(this).id, true); return this; }
    unref() { host.portRef(broadcastOf(this).id, false); return this; }
    get onmessage() { broadcastOf(this); return getHandler(this, "message"); }
    set onmessage(fn) { broadcastOf(this); setHandler(this, "message", fn); }
    get onmessageerror() { broadcastOf(this); return getHandler(this, "messageerror"); }
    set onmessageerror(fn) { broadcastOf(this); setHandler(this, "messageerror", fn); }
  }
  Object.defineProperty(BroadcastChannel.prototype, Symbol.toStringTag, {value: "BroadcastChannel", configurable: true});

  // --- Cloning -------------------------------------------------------------

  function structuredClone(value, options) {
    if (arguments.length === 0) {
      const e = new TypeError('The "value" argument must be specified');
      e.code = "ERR_MISSING_ARGS";
      throw e;
    }
    let transfer = [];
    if (options !== undefined && options !== null) {
      if (typeof options !== "object") {
        const e = new TypeError("Failed to execute 'structuredClone': Options cannot be converted to a dictionary");
        e.code = "ERR_INVALID_ARG_TYPE";
        throw e;
      }
      const list = options.transfer;
      if (list !== undefined) {
        if (list === null || typeof list !== "object" || typeof list[Symbol.iterator] !== "function") {
          const e = new TypeError("Failed to execute 'structuredClone': transfer in Options cannot be converted to sequence.");
          e.code = "ERR_INVALID_ARG_TYPE";
          throw e;
        }
        transfer = [...list];
      }
    }
    return host.clone(value, transfer);
  }

  // --- The rest ------------------------------------------------------------

  const performance = {
    now: () => host.now(),
    timeOrigin: host.timeOrigin,
    mark() {}, measure() {}, clearMarks() {}, clearMeasures() {},
  };

  const crypto = {
    getRandomValues(view) {
      host.getRandomValues(view);
      return view;
    },
    randomUUID() {
      const b = host.randomBytes(16);
      b[6] = (b[6] & 0x0f) | 0x40;
      b[8] = (b[8] & 0x3f) | 0x80;
      const hex = [];
      for (const x of b) hex.push(x.toString(16).padStart(2, "0"));
      const s = hex.join("");
      return s.slice(0, 8) + "-" + s.slice(8, 12) + "-" + s.slice(12, 16) + "-" +
             s.slice(16, 20) + "-" + s.slice(20);
    },
    subtle: {
      digest(algorithm, data) {
        return new Promise((resolve, reject) => {
          try {
            const name = algorithm && typeof algorithm === "object" ? algorithm.name : algorithm;
            resolve(host.digest(toText(name).toUpperCase(), Array.isArray(data) ? new Uint8Array(data) : data).buffer);
          } catch (e) { reject(e); }
        });
      },
    },
  };
  // Both clone as the empty objects they are in Node.
  host.cloneAs(performance, "opaque");
  host.cloneAs(crypto, "opaque");
  host.cloneAs(crypto.subtle, "opaque");

  return {
    URL, URLSearchParams, TextEncoder, TextDecoder,
    atob: (s) => host.atob(toText(s)),
    btoa: (s) => host.btoa(toText(s)),
    structuredClone, performance, crypto,
    AbortController, AbortSignal, Event, EventTarget,
    Blob, File, FormData, URLPattern,
    DOMException, MessageChannel, MessagePort, MessageEvent, BroadcastChannel,
  };
})`
