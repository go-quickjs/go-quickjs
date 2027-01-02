# go-quickjs

A JavaScript engine for Go, written in pure Go, with an interpreter of its
own design and an optional, experimental JIT that compiles hot functions to
native code, as V8's optimizing compilers do.

It began as a reimplementation of [QuickJS-NG], and keeps its name, its
`qjs` command and its small embedding model. How it runs code is its own:
functions compile to register code, run by an interpreter whose handlers
are native code generated for each architecture, as V8's Ignition runs
bytecode -- not QuickJS's stack bytecode. What scripts make lies in a heap
of the engine's own, with a garbage collector of its own, outside Go's.

No cgo, no C toolchain, and no C engine compiled to WebAssembly, the JIT
included. It cross-compiles anywhere Go does; the JIT runs on `linux/amd64`,
`windows/amd64`, `darwin/arm64` and `linux/arm64`, and elsewhere the engine
runs without it.

```go
rt := quickjs.New()
defer rt.Close()

v, err := rt.Eval(`[1, 2, 3].map(x => x * 2).join("-")`)
fmt.Println(v) // 2-4-6
```

Four things live here:

| | |
|---|---|
| `quickjs` | the engine, to embed in a Go program |
| `qjs` | a command that runs JavaScript, with the capabilities you allow |
| `wasm` | a WebAssembly engine for Go, with WASI, which scripts reach through the `WebAssembly` namespace |
| `jsregexp` | ECMAScript regular expressions for Go, which RE2 cannot express |

```
go get github.com/go-quickjs/go-quickjs
go install github.com/go-quickjs/go-quickjs/cmd/qjs@latest
```

## Status

The language is substantially complete: expressions, closures, classes with
inheritance and private members, destructuring, generators, `async`/`await`,
Promises, regular expressions, modules with top-level `await`, Proxy, typed
arrays, explicit resource management and proper tail calls all work, as does
the web-compatibility annex, and all of it is exercised against [test262], the
official ECMAScript conformance suite.

`Intl` is there too, from [go-intl], a pure-Go implementation of ECMA-402 built
to answer as ICU 78.3 does in Node 26, with CLDR 48.2 data for every locale ICU
has -- rather than linking ICU -- including the Unicode collation order, where
a text may be broken into words and sentences, how a measurement is written,
how long something took, eighteen calendars, and what every time zone is
called in every language. It is held against a full ICU build:
[7,948 of 7,949 cases match it exactly](intl_test.go), and the one that does
not is named.

Of the 100,319 test262 variants in the areas the engine claims -- the language,
the built-ins, `Intl` and Annex B -- 100,277 pass, none fail, and the other 42
are skipped because decorators are not implemented, on
test262 commit [`e4fbf577`](https://github.com/tc39/test262/commit/e4fbf57745c6aae3d1f12f181ecef78b1665d812). See [Conformance](docs/status.md#conformance) for the
measurement and [Not implemented](docs/status.md#not-implemented) for what is missing.

## Performance

Functions run in the register interpreter ([its
design](docs/register-interpreter.md)), whose handlers are native code
generated for it on amd64 and arm64, and a table of Go functions on other
architectures. The JIT, which is optional and experimental, compiles hot
functions from their register code to native code on `linux/amd64`,
`windows/amd64`, `darwin/arm64` and `linux/arm64`. It follows V8's
optimizing compilers: it speculates on what the inline caches have seen,
inlines calls, and falls back to the interpreter when a speculation fails.
It needs both a build with `-tags quickjs_jit` and a runtime made with
`quickjs.WithJIT()` (or `qjs --jit`); anything else runs exactly as before:

```go
// go build -tags quickjs_jit
rt := quickjs.New(quickjs.WithJIT())
```

It compiles in the background where GOMAXPROCS is more than 1, the
runtime running on meanwhile, and on the runtime's goroutine where it is 1;
`WithJITBackground(false)` always compiles there, which code runs then the
same from one run to the next.

What the JIT holds is bounded by `WithJITMemoryLimit` -- by default 64 MiB,
or an eighth of `WithMemoryLimit` when that is set, and as much again for
the runtime's WebAssembly code -- and never counts against
`WithMemoryLimit`. A function it cannot compile, a runtime made
`WithDebugger`, or a process denied executable memory runs in the
interpreter as before. Neither native execution nor a speedup is
guaranteed: a few operations that are mostly a built-in's work run slower
with it, so measure a workload with it on and off. See
[its design notes](internal/jit/README.md).

Its V8 version 7 composite score is 14.65 times goja's with the JIT off,
65.86 times with synchronous JIT compilation, and 66.75 times with background
JIT compilation, on an AMD Ryzen 5 3600 with Go 1.27.3. This older
workload suite does not represent every application; see the
[goja comparison](docs/benchmarks.md#v8-version-7-benchmark-suite) for the
individual scores and measurement details.

Measured at `f5166d99`, on the register interpreter, on the V8 benchmark
suite as a whole it is well ahead of C QuickJS: it takes 0.26 times
QuickJS's time over the suite and has 2.95 times its composite score, and
with the experimental JIT, compiling in the background, 0.15 times its
time and a composite score 13.5 times as high. On the larger programs of
Octane and Are We Fast Yet it takes 0.36 and 0.50 times QuickJS's time,
and 0.19 and 0.11 times with the JIT; Octane's zlib, an asm.js module run
as typed code, takes 0.19 times, and 0.06 with the JIT. V8's Web Tooling
Benchmark, tools run once over code that is seldom hot, takes 0.45 times,
and 0.46 with the JIT. A page React 18 renders on the server takes
0.43 times, and 0.20 with the JIT. Single operations cost well under half
as much: QuickJS's own micro-benchmarks take 0.32 times as long on
average, and 0.11 times with the JIT, though a few of ours take the
interpreter up to 2.8 times as long.
See [Compared with C QuickJS](docs/benchmarks.md#compared-with-c-quickjs).

## Memory

Each runtime has a heap of its own, in pure Go like the rest ([its
design](docs/engine-heap-design.md)). The objects, arrays, strings, closures
and long BigInts that a script makes lie there, in memory the engine maps from
the system, and Go's garbage collector does not walk them. A value takes 8
bytes, and most allocations are an addition and a compare. The bytes of an
`ArrayBuffer` stay on Go's heap, so that a host can share them.

The engine's collector is generational: small collections go through what was
made lately, full ones through everything, and a large heap is marked in small
steps between which the script runs on. It works on the goroutine that runs the
script, and no other runtime waits for it. Beside 200 MB of live objects the
longest pause was 6 ms on a Ryzen 9 9950X3D2; with the objects on Go's heap, as
up to v0.50.1, it was 117 ms with one CPU, 32 ms with four, and 1 ms with 32
that had nothing else to do. A runtime that nobody calls is collected too,
eight to sixteen seconds after its last call.

What a host should know:

- **Close a runtime when you are done with it.** Its memory goes back then, and
  the next runtime may take it over. Take what you need of a `Value` first:
  [once the runtime is closed](docs/embedding.md#before-the-runtime-is-closed)
  it cannot be read.
- **Read many values in a `Scope`**, or with `Decode`. A `Value` keeps its
  object alive until the host is known to have dropped it, which
  [costs a read more](docs/embedding.md#what-a-read-costs) outside of one.
- **`WithMemoryLimit` bounds what a script holds**, and `GOMEMLIMIT` counts
  the runtimes' heaps beside Go's memory; see
  [Sandboxing](docs/sandboxing.md).
- Small runtimes made and closed by many goroutines at once are slower in
  v0.51.0 than they were in v0.50.1:
  [KI-124](docs/known-issues.md#ki-124-small-runtimes-made-and-closed-by-many-goroutines-are-slower-than-in-v0501).

## WebAssembly

The `wasm` package runs WebAssembly from Go, with an API shaped like
wazero's, and `wasm/wasi` gives modules WASI preview 1, sandboxed: nothing
of the process reaches a module unless the host configures it. Scripts reach
the same engine through the `WebAssembly` namespace, which a host installs
with `wasm/wasmjs`. The namespace is built only with `-tags quickjs_wasm`, as
the JIT is with `quickjs_jit`; `qjs` built so installs it as Node has it.
Both are opt-in: the JavaScript engine does not import the wasm engine.

```go
r := wasm.NewRuntime(ctx)
defer r.Close(ctx)

mod, err := r.Instantiate(ctx, binary)
results, err := mod.ExportedFunction("add").Call(ctx, api.EncodeI32(40), api.EncodeI32(2))
```

It implements WebAssembly 3.0 -- GC, exceptions, typed function references,
tail calls, memory64, multiple memories, SIMD and relaxed SIMD -- and the
threads proposal, and passes all 65,824 assertions of the spec's tests and
the threads proposal's, at pinned commits. Invalid modules, failed links and
traps are reported with V8's messages: validation matches Node 26 over
345,311 modules with no difference. Functions run in a register
interpreter, its handlers native code on amd64 and arm64; a baseline JIT
compiles hot ones on amd64 (Linux and Windows)
and arm64 (macOS and Linux), with `-tags quickjs_jit` and
`wasm.NewRuntimeConfigCompiler()` or a runtime made `WithJIT`. See
[WebAssembly](docs/wasm.md).

## Documentation

| | |
|---|---|
| [Status and conformance](docs/status.md) | what is implemented and what is not, and how test262 is run against it |
| [Known issues](docs/known-issues.md) | the issues a review of the engine found, by severity, and what became of each |
| [The qjs command](docs/qjs.md) | running JavaScript from the command line, with only the capabilities you allow |
| [Embedding the engine](docs/embedding.md) | calling Go from JavaScript and JavaScript from Go, compiled programs, realms, modules |
| [Building a host](docs/hosting.md) | work that finishes on other goroutines, async context, closing a runtime, moving values between runtimes |
| [The standard library](docs/stdlib.md) | the console, timers, fetch, the filesystem, workers and the node modules, each a capability of its own |
| [WebAssembly](docs/wasm.md) | the wasm engine, from Go and from JavaScript: WASI, limits, error texts, the JIT, conformance |
| [Sandboxing](docs/sandboxing.md) | what a script can reach, and how its time and memory are bounded |
| [Debugging](docs/debugging.md) | Chrome's DevTools and VS Code attached to a runtime, from qjs --inspect or a host; what a script's memory holds, and which functions allocate it |
| [Design notes](docs/design.md) | how the engine is built, for reading the source |
| [The engine heap](docs/engine-heap-design.md) | where scripts' objects lie, how they are collected, and how Go code refers to them |
| [Benchmarks](docs/benchmarks.md) | Go benchmarks, and the V8 suite and micro-benchmarks against goja and C QuickJS, with the JIT and without |
| [The JIT](internal/jit/README.md) | the experimental native tier: how it compiles, speculates and deoptimizes, and the contracts its code keeps |
| [Performance plan](docs/performance-plan.md) | the optimizations still to make, how each is measured, and what was tried and rejected |
| [Optimizing](docs/optimizing.md) | what an optimization must show before it lands, and how to tell its cost from where code and data were placed |
| [jsregexp](jsregexp/README.md) | the engine's regular expressions as a Go package, against Go's `regexp` |

## Contributing

Pull requests are not accepted at present, while the codebase is being
restructured and its code changes a great deal in a short time; bug
reports are welcome as issues. [CONTRIBUTING.md](CONTRIBUTING.md) says
what a report should include.

## License

go-quickjs is licensed under the [MIT license](LICENSE).

| Component | Derived from | License | Notice |
|---|---|---|---|
| `internal/fdlibm/fdlibm.go`: `Math`'s functions | [fdlibm], by way of [V8]'s `src/base/ieee754.cc` | SunPro, BSD-3-Clause | [internal/fdlibm/LICENSE](internal/fdlibm/LICENSE) |
| `internal/fdlibm/pow.go`, `powdata.go`: `Math.pow` | [Arm Optimized Routines][arm-aor] | MIT | [internal/fdlibm/LICENSE](internal/fdlibm/LICENSE) |
| `wasm/internal/decoder`, `wasm/internal/opcode`: the decoder's checks and messages, the opcode tables; the messages of traps and of `WebAssembly`'s, `Intl`'s and `Temporal`'s errors | [V8] | BSD-3-Clause | [wasm/internal/decoder/V8_LICENSE](wasm/internal/decoder/V8_LICENSE) |
| `internal/ucd`, `internal/regexp`: the generated Unicode tables | [Unicode Character Database][ucd] | Unicode-3.0 | [internal/ucd/UNICODE_LICENSE](internal/ucd/UNICODE_LICENSE) |
| the same tables' property sets | [test262] | BSD-3-Clause | [NOTICE](NOTICE) |
| `internal/jsnum/short.go`: Eisel-Lemire parsing | [Go]'s `strconv` | BSD-3-Clause | [internal/jsnum/GO_LICENSE](internal/jsnum/GO_LICENSE) |
| `stdlib/path.go`: the `path` module | [Node.js]'s `lib/path.js` | MIT | [stdlib/NODE_LICENSE](stdlib/NODE_LICENSE) |
| `internal/v8bench/microbench.js` | [QuickJS]'s `tests/microbench.js` | MIT | [the file's header](internal/v8bench/microbench.js) |

The full license texts are in [NOTICE](NOTICE) and the files it names.

[QuickJS-NG]: https://github.com/quickjs-ng/quickjs
[test262]: https://github.com/tc39/test262
[go-intl]: https://github.com/go-quickjs/go-intl
[arm-aor]: https://github.com/ARM-software/optimized-routines
[fdlibm]: https://www.netlib.org/fdlibm/
[V8]: https://v8.dev
[ucd]: https://www.unicode.org/ucd/
[Go]: https://go.dev
[Node.js]: https://github.com/nodejs/node
[QuickJS]: https://github.com/bellard/quickjs
