# Status and conformance

## Implemented

| Area | Notes |
|---|---|
| Expressions and operators | Full precedence, `??`, `?.`, `**`, BigInt |
| Variables | `var`, `let`, `const`, temporal dead zone, closures |
| Control flow | `if`, `for`, `for-in`, `for-of`, `while`, `do`, `switch`, labelled `break`/`continue` |
| Functions | Declarations, expressions, arrows, defaults, rest parameters, `arguments`, proper tail calls in strict code |
| Classes | Constructors, methods, accessors, statics, `extends`, `super`, fields, private members, static blocks |
| Destructuring | Array and object patterns, defaults, nesting, rest elements |
| Exceptions | `throw`, `try`/`catch`/`finally`, and stack traces as V8 writes them, to the column, with `Error.captureStackTrace`, `Error.prepareStackTrace` and its `CallSite`s, and `Error.stackTraceLimit` |
| Resource management | `using` and `await using`, `DisposableStack`, `AsyncDisposableStack`, `SuppressedError` |
| Iteration | Iterator protocol, spread, generators, `yield*` |
| Asynchrony | `Promise` with correct microtask ordering, `async`/`await` |
| Regular expressions | Backtracking engine: backreferences, lookahead, lookbehind, named groups, modifier groups, Unicode property escapes at Unicode 17, the `v` flag's set notation and properties of strings |
| Legacy | `with` and all of Annex B: string methods, `escape`/`unescape`, `Date`'s `getYear` family, HTML-like comments, sloppy-mode block functions, `RegExp`'s legacy statics and `compile` |
| Modules | `import`/`export`, live bindings, cycles, namespace imports, dynamic `import()`, top-level `await`, import attributes with JSON, text and bytes modules, `import defer`, source phase imports |
| Iterator helpers | `map`, `filter`, `take`, `drop`, `flatMap`, `reduce`, `toArray` and the rest, lazily, with `includes`, `join`, `chunks`, `windows`, `Iterator.concat`, `Iterator.zip` and `Iterator.zipKeyed` |
| Unicode | Full case mappings including the final sigma, all four normalization forms, lone surrogates preserved end to end |
| Built-ins | `Object`, `Function`, `Array`, `String`, `Number`, `Boolean`, `Symbol`, `BigInt`, `Error`, `Math`, `JSON`, `Date`, `RegExp`, `Map`, `Set`, `Promise`, `Proxy`, `Reflect`, `ArrayBuffer` (resizable and immutable too), `SharedArrayBuffer`, `Atomics`, `DataView`, typed arrays |
| Temporal | `Instant`, `Duration`, `PlainDate`, `PlainTime`, `PlainDateTime`, `PlainYearMonth`, `PlainMonthDay`, `ZonedDateTime`, `Now`, non-ISO calendars, and IANA time-zone transitions |
| Internationalization | `Intl.Locale`, `NumberFormat`, `DateTimeFormat`, `Collator`, `PluralRules`, `ListFormat`, `RelativeTimeFormat`, `DisplayNames`, `Segmenter`, `DurationFormat`, from [go-intl], with CLDR data for every locale ICU has |
| Weak references | `WeakRef`, `FinalizationRegistry`, `WeakMap`, `WeakSet`, backed by Go's `weak.Pointer` and `runtime.AddCleanup`: a target really is released, a registry really is called back, and a `WeakMap` value that refers to its own key does not keep the key alive |
| Reflection | `Proxy` with every trap and its invariants, `Reflect`, property descriptors, mapped `arguments` |
| Recent additions | Set operations, `Array.fromAsync`, `Object.groupBy`, `Promise.try`, `Promise.allKeyed`, `RegExp.escape`, `Error.isError`, `Math.sumPrecise`, `Uint8Array` base64 and hex, `Map` and `WeakMap`'s `getOrInsert`, `JSON.rawJSON` and a reviver's source text, `Atomics.pause` and `Atomics.waitAsync`, `ShadowRealm` |
| Eval | Direct `eval` runs in the caller's scope — its variables, `this`, `new.target` and `super`; indirect `eval` runs in global scope |
| Go interop | Function binding, marshalling, `context.Context` cancellation |
| WebAssembly | WebAssembly 3.0 and the threads proposal, from Go (`wasm`, with WASI preview 1) and from script (the `WebAssembly` namespace, with the JS Promise Integration and the JS String Builtins), opt-in; see [WebAssembly](wasm.md) |

Standards mode inherits the `stack` accessor from `Error.prototype`. Its
setter accepts only strings and creates an own data property. With
`WithNodeQuirks`, each error instead has V8's own accessor, which accepts
any assigned value. Both modes format the captured trace when it is first
read and support V8's stack-trace APIs.

## Internationalization

Every `Intl` API and its locale data are built in, from [go-intl], and so is
`Date`'s local time, from its `date` package, which is V8's `Date`: the offset
cache, the strings `Date` writes and `Date.parse`. Time-zone names, including
generic and historical names, are written in the requested language.
`new Date().toString()` likewise ends with the localized zone name -- for
example, `(Mitteleuropäische Normalzeit)` in winter and
`(Mitteleuropäische Sommerzeit)` in summer when using a German locale and a
Central European time zone. Zone arithmetic uses the same bundled tz release
as those names, so results do not depend on whether the host operating system
has installed newer or older zone rules. The host's zone is found as ICU finds
it, and `TZ` names it where Node reads it, on Windows too.

`Temporal` is go-intl's as well: its `temporal` package is a port of the
temporal_rs 0.2.3 that Node 26 builds Temporal from, with ICU4X's calendars,
and the engine reads property bags and options as V8 does before it calls
temporal_rs, with V8's messages. go-intl holds it to Node's recorded answers
for every type's methods and all sixteen calendars.

Sorting follows the Unicode algorithm with each language's tailoring,
including Chinese pinyin, stroke and zhuyin order, Japanese kana and Han
order, Korean order, and the named Unihan and search-jamo collations.
`Intl.Segmenter` carries ICU's word dictionaries for Chinese, Japanese, Thai,
Lao, Khmer and Burmese. Non-Gregorian calendars carry their own localized
date layouts, month contexts and era placement rather than borrowing the
Gregorian layout.

## Not implemented

Decorators.

Profiling through the DevTools protocol -- CPU profiles and heap snapshots -- is
out of scope for now: go-quickjs is first an engine to embed, and a host
profiles with Go's own tools. Debugging is supported; see
[Debugging](debugging.md).

A runtime can hold more than one realm, each with its own global object and
intrinsics, and a function runs in the realm it was made in whoever calls it;
test262's cross-realm tests run against it, and `ShadowRealm` and node's `vm`
are built on it. A `SharedArrayBuffer`'s memory can be shared between
runtimes running on different goroutines, each an agent of its own: `Atomics`
operations on it are atomic in fact, and `Atomics.wait` in one agent is woken
by `Atomics.notify` in another -- or, for `Atomics.waitAsync`, has its promise
settled on its own goroutine, by the host's event loop when it has one.
test262's multi-agent tests run that way; a host has no API to share memory
yet.

In standards mode a sloppy ordinary function has an own `caller` accessor,
which the standard permits, answering what called it as V8 does, and null
for a strict caller; its `arguments` is `Function.prototype`'s, which keeps
the standard's throwing `caller` and `arguments`. `WithNodeQuirks` has no
own `caller` and answers both from accessors on `Function.prototype`, as
V8 does.

In WebAssembly: importing a `.wasm` file as a module, `postMessage` of a
`Module` or a shared `Memory` between workers, and type reflection, which
Node does not ship either; [WebAssembly](wasm.md#known-gaps) lists the
rest.

In the standard library: node's own streams (the web's are here instead, and
everything that takes a stream takes those), brotli, and BYOB readers. A
decompression stream gathers its input rather than being pulled through, since
nothing here can pull it without taking the runtime onto another goroutine.

Known semantic gap, covered by a test that documents it:

- A `WeakMap` value that refers to the map itself keeps the map alive for as
  long as its key lives. A value that refers to its own key does not keep the
  key alive: the value is held by the key rather than by the map. But letting
  the map go while only its own value reaches it needs ephemeron marking,
  which Go's collector does not offer.

## Conformance

The engine is tested against test262. The suite is not vendored; point the
runner at a checkout -- of the commit the counts below were measured at, to
reproduce them. CI pins this same revision; check an existing checkout's
revision before comparing its results with these counts:

```
git clone https://github.com/tc39/test262 /tmp/test262
git -C /tmp/test262 checkout e4fbf57745c6aae3d1f12f181ecef78b1665d812
TEST262_DIR=/tmp/test262 go test ./conformance -timeout 120m
```

Without `TEST262_DIR` the run is skipped, which `go test` reports as `ok`; one
given a `-conformance` flag fails instead, as does one that finds no test.

The runner honours each test's frontmatter: the harness files to include, the
strict and sloppy variants, the expected-failure phase and type, and the feature
tags. A test tagged with a feature the engine does not implement is skipped
rather than counted against it.

Tests tagged `caller` run in standards mode, including legacy caller access.

Tests tagged `source-phase-imports-module-source` receive test262's special
`"<module source>"` host module. Its source object inherits from
`%AbstractModuleSource%.prototype`, and every import resolves to the same
module, including imports from different referrers.

Tests marked `CanBlockIsFalse` run with the main agent unable to suspend in
`Atomics.wait`; other tests and the worker agents retain blocking waits.

By default it runs `language`, `built-ins`, `intl402` and `annexB`; `staging`
holds proposals too early to claim, and `harness` tests the suite's own helpers.

Measured coverage, as of the most recent run, on test262 commit
[`e4fbf57745c6aae3d1f12f181ecef78b1665d812`](https://github.com/tc39/test262/commit/e4fbf57745c6aae3d1f12f181ecef78b1665d812)
of November 6, 2026: 100,277 variants pass and none fail. The other 42 are
skipped because decorators are not implemented.

Where test262 and current engines disagree, the engine follows the standard
and a test records the difference. Two of Annex B's block-function rules are
examples: a block-level function named `arguments` does not replace the
arguments object, and one nested in a block that already declares a function
of that name stays in its block. V8 does both, and so does the engine under
`WithNodeQuirks`.

Useful flags:

```
-conformance.dir=language/expressions   # restrict to one area
-conformance.report=/tmp/failures.txt   # write every failure for triage
-conformance.timeout=2s                 # bound any one test
-conformance.workers=4                  # how many to run at once
-conformance.force-feature=proposal     # run a normally skipped feature
```

The suite runs on every core, which takes a few minutes rather than well over an
hour.

### WebAssembly

The wasm engine is held to the WebAssembly specification's own suites, which
CI's `wasm-spec` job checks out at pinned commits, WebAssembly/spec
[`f3268fa9`](https://github.com/WebAssembly/spec/commit/f3268fa9dcb7d3a60d09546e743e7281e75cddb0)
and WebAssembly/threads
[`cc535ada`](https://github.com/WebAssembly/threads/commit/cc535ada1aa21cfaa3cabf3ac73b89acef78a0a0):

| Suite | Result |
|---|---|
| The spec's `test/core` and `test/legacy` scripts, and the threads proposal's `test/core/threads` | 65,824 of 65,824 assertions, interpreted and with every function compiled by the JIT at its first call, on amd64 and arm64; 65,824 interpreted on 386 |
| The JavaScript API tests, `test/js-api` | 1,205 of 1,223 subtests; the 18 others fail in Node 26 too, with the same messages |
| Validation against Node 26 (V8 14.6), verdict and message | no difference over 345,311 modules: hand-written cases, seeds and their mutations |
| [wasi-testsuite](https://github.com/WebAssembly/wasi-testsuite), `prod/testsuite-base`, `wasm32-wasip1` | 72 of 72 on Linux; 67 on Windows, the 5 that make symbolic links skipped without the privilege to |

```
git clone https://github.com/WebAssembly/spec /tmp/wasm-spec
git -C /tmp/wasm-spec checkout f3268fa9dcb7d3a60d09546e743e7281e75cddb0
git clone https://github.com/WebAssembly/threads /tmp/wasm-threads
git -C /tmp/wasm-threads checkout cc535ada1aa21cfaa3cabf3ac73b89acef78a0a0
WASM_SPEC_DIR=/tmp/wasm-spec WASM_THREADS_DIR=/tmp/wasm-threads go test ./wasm/internal/spectest -count=1 -v
```

[WebAssembly](wasm.md#conformance) has the other suites' commands, the
JIT's runs and the comparisons with Node.

[go-intl]: https://github.com/go-quickjs/go-intl
