# AGENTS.md

This file applies to the entire repository. [docs/tools.md](docs/tools.md)
describes the measuring, inspecting and generating tools;
[docs/optimizing.md](docs/optimizing.md) says how to measure and land an
optimization; [docs/writing-vm-code.md](docs/writing-vm-code.md)
states the rooting, barrier, and verification rules for writing VM and JIT
code against the engine heap.

## Project overview

`go-quickjs` is a pure-Go JavaScript engine, with a pure-Go WebAssembly
engine beside it. It began as a reimplementation of QuickJS-NG and keeps its
name, `qjs` command and embedding model, but runs register code on an
interpreter whose handlers are native code generated per architecture
(docs/register-interpreter.md), with a JIT modeled on V8's. The stack
bytecode interpreter it started with remains only until the other
architectures and the JIT have moved over. Production code must not require
cgo, a C engine compiled to WebAssembly, a C compiler, or platform-specific
runtime dependencies.

- Root files (`quickjs.go`, ...): the public embedding API and its tests.
  `stdlib`: opt-in host functionality. `cmd/qjs`: the command-line host.
  `conformance`: the test262 runner (the checkout is external). `wasm`: the
  WebAssembly engine ([WebAssembly](#webassembly)).
- `internal/lexer`, `parser`, `ast`: source processing; `internal/compiler`,
  `bytecode`: compilation; `internal/compiler/regcomp`: register code from a
  function's AST, over the scopes the compiler's walk (no code) records.
- `internal/ucd`: Unicode properties and case data at the regexp's version;
  production code asks it, not Go's `unicode`, anything a script can
  observe. `internal/jsonscan`: long JSON strings' scan (AVX2, NEON).
  `internal/atomicwait`: the process's shared-memory waiters, shared by
  `Atomics` and wasm's `memory.atomic.wait`/`notify` so each engine's notify
  wakes the other's waiters.
- `internal/heap`: the engine's own heap, outside Go's, which has a script's
  objects, strings, cells and long BigInts, and its collector;
  [docs/engine-heap-design.md](docs/engine-heap-design.md) says how it works.
  A value is eight bytes, an object a 32-bit reference that Go's collector
  does not see. `internal/gopace` paces Go's collector beside such heaps.
- `internal/vm`: runtime semantics and built-ins; `Intl`, `Date`'s local time
  and `Temporal` bind [go-intl](https://github.com/go-quickjs/go-intl). The
  register interpreter runs all code, on native handlers on amd64 and arm64
  and on the Go handler table elsewhere and with `QJS_NONATIVE=1`: test with
  both. The JIT compiles register code, a function's one compiled form.
  `internal/vm/internal/nativegen` generates the native handlers, `regexpgen`
  and `stringgen` the JIT's RegExp and string routines.

The module targets Go 1.25. A `Runtime` is not safe for concurrent use: give
each goroutine its own. Process-wide immutable data and caches, go-intl's
included, must be safe for separate runtimes to use concurrently.

## Contributions

The project accepts no pull requests at present: the code is being
restructured. Bug reports are welcome as GitHub issues: the smallest script
that shows the bug, the expected and actual results, and where it ran
(release or commit, Go version, OS and architecture, JIT on or off:
`-tags quickjs_jit`, `qjs --jit`). An agent that meets a pull request does
not merge or rework it; it may turn what it reports into an issue or a
regression test of the project's own.

## Working rules

- Preserve existing behavior unless the task changes it: small coercion,
  property-order, error-type, locale or rounding changes break unrelated
  tests. Fix a bug in the layer that owns it, not a parser or compiler bug in
  the VM nor a VM bug in the public wrapper.
- Keep the public API small; document exported identifiers. `gofmt` every
  changed Go file.
- Add a regression test for every semantic bug, with an exact result and
  error type rather than a smoke test. Never weaken conformance expectations,
  add skips or change expected failures to make a suite green: establish the
  behavior from the specification and, for compatibility, current engines.
- Run a file the same way in every engine you compare. `qjs file.js` loads a
  `.js` file as a CommonJS module, as Node does (top-level `var` and
  functions belong to the module, `this` is `module.exports`); C QuickJS's
  `qjs` runs a classic script. For script semantics (globals, `globalThis`
  properties a `var` made, test262's global code, QuickJS's `microbench.js`,
  which finds tests through `this[name]`) run go-quickjs's `qjs -s`
  (`--script`) and Node's `vm.runInThisContext`.
  Rule this out before reporting a top-level binding difference as an engine
  bug. Go tests calling `Runtime.Eval` already run scripts.
- Preserve unrelated worktree changes. Do not rewrite history or use
  destructive Git commands unless asked.
- goja's benchmark runner (`internal/cmd/v8bench/goja`) is a module of its
  own: goja stays out of go-quickjs's `go.mod` and `go.sum`
  (`TestNoGojaDependency`).
- A newer Go's feature (generic methods, Go 1.27) may be offered in a file
  built only with it (`//go:build go1.27` gives it the newer language) if
  what it offers exists for the older Go too (`buffers_go127.go`'s method is
  `NewTypedArray`'s function). CI formats with the newest Go, since an older
  gofmt cannot parse such a file, and tests with both.

### Package vm's code layout

AMD Zen 2's op cache holds the code at one offset of every 4 KB in 64 sets of
8 entries: hot code moved onto the same sets, even unchanged, is decoded again
on every pass. Go lays out a package's functions in file-name order, then its
closures, each 32-byte aligned, so adding, moving or renaming any code in
`internal/vm`, even code no benchmark runs, can move the V8 suite by 5 to 10%.

- Name files by topic and put a new file where its topic is (`jit.go`,
  `jit_*.go`: the JIT; `reg_*.go`: the register interpreter; `native_*.go`
  and `.s`: the native handlers). Do not rename or reorder files or move code
  between them without comparing builds with `placements`: code between the
  lock's anchors still moves.
- Names still decide four things (full list: docs/optimizing.md, "Files whose
  names matter"). Each layout pad sorts right before its anchor
  (`<prefix>_layoutpad.go`, `z_layoutpad.go` last, and the assembly pads
  `jit_l_layoutpad_*.s`, `native_a_layoutpad_*.s`,
  `native_ta_layoutpad_*.s`). `aa_imports.go` and `aa_imports_jit.go`,
  sorted first, fix the order vm first imports packages, which is the order
  the linker lays them out before vm; vm imports no package of the compiler,
  whose growth would move it against the runtime (`TestCompilerApart`):
  what it needs of one is a variable the compiler sets (`bytecode.Refusal`).
  Inits run in file-name order:
  `reg_table.go` and each `reg_table_<name>.go` write the Go handler tables,
  then `reg_tables.go`'s init copies them into the native exit table and
  `reg_typed.go`'s into the typed tables (`TestHandlerTables` pins every
  entry). go generate runs in file-name order
  ([Generated files](#generated-files)).
- The layout lock puts the anchors of `internal/vm/layoutlock.txt` (the
  built-ins, the call path, `runReg`, `rhCallW`, the JIT's leaf calls and
  routines, the regexp matcher, the native handlers' block, the Go runtime's
  hot variables) at fixed offsets modulo 4 KB and 64 bytes in a `v8bench`
  build -- plain, with the JIT, with the WebAssembly engine
  (`-tags quickjs_wasm`) and with both -- by generated pads of dead code and
  data. After a change to package vm, run `go generate ./internal/vm` (or
  `go run ./internal/cmd/layoutpad`) and commit the pads; `TestLayoutLock`
  (skipped under `-short` and with another toolchain than the targets')
  fails until then. docs/optimizing.md ("The layout lock") lists the anchors,
  what the lock cannot hold and how to add an anchor or a position. A pad
  only grows, so moving an anchor back costs up to 4 KB of pad; if the code
  before it shrinks more than the pad can grow, the pad wraps at 4 KB and
  `layoutpad -pages` records the anchor on the page below, offsets kept.
- What the WebAssembly bridge needs of the VM is a host hook: a package
  variable assigned a closure in the `init` of `internal/vm/host_hooks.go`
  (`host_hooks_modules.go` for wasm modules in the module graph and the
  opaque objects JSON and structured clone meet), so that it adds no
  function. `HostJITEnabled` is set in `jit_hosthooks.go`, built with the JIT
  and sorted among its files so that its init lies with their code.

### The hot code

- The hot code is the loop `runReg`; the call path `rhCallW`, `regEnterW`,
  `regCallSlow`, `regRunFD`; `callObject`; the native dispatcher's Go side
  `nativeLoop` and its loop `nativeDrive`; and the native handlers' block.
  Keep it as it is; `internal/cmd/hotdiff` shows a change leaves it alone.
- `runReg` is a fixed loop over a handler table (`TestRegLoopIsSmall`). An
  instruction is a handler of its own, in both of nativegen's emitters and
  the Go table, never a case added to the loop; a slow path is a call out of
  line.
- A new operation's Go handlers go in their own `reg_table_<name>.go`
  (sorting after `reg_table.go`, where an addition moves every later
  handler), which replaces their table entries in its `init`. Its value is
  appended before `bytecode.ROpCount`, never inserted; its native handler is
  appended to nativegen's `handlerOps`, any rare path laid after the last
  handler. It lands in one change with its regcomp pattern, Go handler and
  slow function, amd64 and arm64 native handlers and JIT lowering
  (`compile.LowerReg`), opening no refusal. What leaves dispatch unchanged is
  a mark or flag of an existing operation, not a new one
  (docs/register-interpreter.md, "Opcode values").
- A path the native interpreter adds to run a body without its frame (a
  leaf, an initializer, a forwarder) is native handler code nativegen
  generates from a plan of regcomp's leaf classification. Go only says
  whether the handler may try (the JIT, a due interrupt, the frame limit) and
  never evaluates the body for it. Such code shares one implementation with
  the ordinary path (`appendTransition`'s bookkeeping, `regCtorThis`), not a
  copy. The Go table (other architectures, `QJS_NONATIVE`) keeps its leaf
  paths (`leafCall`, `pureCall`) and gains no new Go-side evaluator.
- Go inlines a function of cost 80 or less; growing a hot helper, or what it
  inlines, past that makes it a call in every caller, which no test fails.
  `TestIntendedInlining` (skipped under `-short`) fails when a listed
  function, plain or with the JIT, stops inlining; add what a new hot path
  relies on. To see what a change lost, diff the sorted `can inline` lines of
  `go build -gcflags=github.com/go-quickjs/go-quickjs/internal/vm=-m ./internal/vm`
  between the builds (`-m=2` runs out of memory on this package).
- internal/vm's tests run every Go handler an instruction reaches -- by
  `regTable`, by typed code's table, or called by native code through its
  exit table or for a call its site has not cached -- after the checks test
  inits add (`stacktop_check_test.go`, `stacktop_check_native_test.go`),
  among them `checkStackTop` (the stack top
  is past the top frame's registers) and `checkTailToInvariants` (what lets
  nativegen's `tailTo` skip fields of a Go frame not yet made: a call's frame
  has no this binding, and `with_push`, which alone sets a frame's with and
  eval scopes, runs only where Go has made every frame;
  `TestNativeMakeTopClearsFrame` holds that `nativeMakeTop` sets none of the
  three). `TestHandlerTables` pins the table as the inits made it
  (`regTableUnchecked` and the like). A change to frames, calls or native handlers keeps
  these checks, and a new invariant of the kind gets one.

### Native code and design documents

- Native code does the same work whether the collector marks or not
  (internal/jit/README.md, "The write barrier and the marking rule"): it
  stores pointers through the barrier's routine while the collector marks and
  never leaves native code or calls Go for the marking's sake, or it is not
  compiled natively. `TestJITSameWorkWhileMarking` fails on any difference;
  its list of known breaches only shrinks. Test a native path under
  `jitMarkingForTest` too: holding the collector off hides a breach.
- A design change updates its document in the same commit, saying how things
  work now, not how they came to: docs/calls.md (the frame record, the call
  handlers, the frames Go makes from records, what the tiers add) and
  internal/jit/README.md (what the inliner takes, register allocation and
  spills, what a frame state or exit holds, a new kind of native path). A
  change that lands a stage of docs/jit-design.md, the JIT's plan, or part of
  one, updates its status there with what it measured beside what was
  projected.

## Generated files

Never edit these or their binary companions by hand. Run generators from the
repository root; one that writes Go to stdout writes to a temporary file
first, so that a failed run cannot truncate the tracked file.

- **Unicode**, at 17.0.0 (what CI's pinned test262 expects):
  `internal/regexp/unicodetables.go` and `internal/ucd/tables.go`, read in
  place of Go's `unicode` (15.0 in Go 1.25). `go run
  ./internal/regexp/internal/unicodegen /path/to/test262` writes both, only
  once both are made, from test262's property-escape tests and that
  version's UnicodeData.txt, CaseFolding.txt and SpecialCasing.txt (fetched
  from unicode.org, or `-ucddata DIR`), checked against the SHA-256 sums in
  its `ucd.go`: add a new version's sums there first. `TestMatchesGo`
  compares every code point with Go's tables when at the same version.
- **Regexp matchers** `internal/regexp/exec_ascii.go` and `exec_utf8.go`,
  made from `exec.go` (the UTF-8 one patched where `internal/asciigen`
  says): after changing `exec.go`, `go generate ./internal/regexp`
  (`TestASCIIMatcherGenerated`).
- **Package vm's**, written by `go generate ./internal/vm` in this order
  (docs/tools.md, "Package vm's generators"; each also runs alone as shown,
  in `internal/vm`). Run it on an amd64 or arm64 host; only one whose build
  has the JIT (linux or windows amd64, darwin or linux arm64) writes every
  file.
  - snapgen: `jit_snapshot_gen.go`, after changing a method of
    `jitRegFeedback` (`TestSnapshotGenerated`).
  - nativegen (`go run ./internal/nativegen/cmd`): `native_handlers_*.s`,
    `native_typed_*.s`, `native_handlers_feedback_*.s` and
    `native_layoutcheck{,_jit}.go`, after changing the emitter or a layout it
    reads. A field or constant the emitter newly reads goes in `NativeLayout`
    (`native_layout.go`, built only with the tag `quickjs_nativelayout`)
    first. `TestRegNativeGenerated`. A binary built after a layout change but
    before regeneration, of these or of the routines below, panics at start.
  - baselinegen (`go run ./internal/baselinegen/cmd`):
    `baselineroutines/baseline_routines_*`, after changing the baseline
    routines or a layout they read (`TestBaselineRoutinesLinked`,
    `TestBaselineRoutinesGenerated`). Its helper is built for the other
    architecture by the tags `quickjs_blgen_arm64` and `quickjs_blgen_amd64`.
  - regexpgen and stringgen (`go run ./internal/regexpgen/cmd`, `go run
    ./internal/stringgen/cmd`): `regexproutines/regexp_routines_*` and
    `stringroutines/string_routines_*`, after changing an emitter or a
    layout they read (`Test{RegExp,String}Routines{Linked,Generated}`), with
    `native_layoutcheck_{regexp,string}.go` and
    `internal/regexp/native_layoutcheck.go`.
  - layoutpad, last, since it measures what the others write: the lock's
    pads and sizing constants per configuration -- `*_layoutpad.go`,
    `layoutpad_*.go` and `*_layoutpad_*.s` in `internal/vm`, and
    `aa_layoutpad.go` and `layoutpad_*.go` in `internal/regexp`, `bignum`,
    `jit` and vm's `baselineroutines`, `regexproutines`, `stringroutines`.
    `TestLayoutLock` fails while an anchor is off target, or on a
    compiler-generated equality function (`type:.eq.*`) that
    `internal/vm/layouteq.txt` does not list: make its type need none (no
    padding hole, or a `_ [0]func()` field) or, if it is meant, record the
    list with `layoutpad -eq` (docs/optimizing.md, "Equality functions").
- **WebAssembly's** register code and opcode tables: see
  [wasm/AGENTS.md](wasm/AGENTS.md).
- go-intl's data is generated in go-intl. Take a new go-intl with `go get`
  and `go mod tidy`, never by copying its files.

## Intl and data-loading invariants

- Ordinary runtime construction must not read Intl data. `Intl` is built the
  first time the global is read; Temporal's calendars and zones load when a
  Temporal value first needs them.
- go-intl's formatters are immutable and shared. What the engine keeps per
  runtime (locale, zone, the `Date` environment, Temporal's data) lives on
  the `Runtime`, never in package variables.
- A difference from Node is one of go-intl's named divergences, chosen in
  `intlCompat`: standards mode takes the standard's side, `WithNodeQuirks`
  Node's. `WithNodeQuirks` covers the language too: where V8 departs from the
  standard, standards mode follows the standard and test262 and
  `WithNodeQuirks` V8 (the parser's and compiler's `NodeQuirks` options).
  Each such difference gets a test pinning both answers (as
  `TestNodeQuirksLanguage`) and a line in the option's documentation.
- Error messages Intl and Temporal throw are V8's, word for word.
- Keep `new Date().toString()`, `toTimeString()` and Intl time-zone names
  aligned with the selected Node/ICU data across locales, zones, seasons and
  historical transitions.
- When test262 disagrees with current Node and Chrome, keep a focused
  regression test of the engine's behavior rather than silently changing the
  result to satisfy one stale expectation.

## WebAssembly

- The WebAssembly engine is opt-in. The root package, `internal/vm` and
  `stdlib` never import a `wasm` package; `wasm/wasmjs` binds the engines
  from outside, and `cmd/qjs` alone installs it (`TestEnginesApart`,
  `TestWasmBuildTag`).
- The `WebAssembly` namespace is built only with `-tags quickjs_wasm`:
  without it `wasmjs.Install` returns `ErrNotBuilt` and links nothing of
  the engine, so its tests run with that tag.
- What the bridge needs of the VM goes only through host hooks
  ([Package vm's code layout](#package-vms-code-layout)).
- wazero is a benchmark baseline only, in a module of its own: it stays out
  of `go.mod` and `go.sum` (`TestNoWazeroDependency`).
- Everything else about the engine -- its rules, generated files and checks
  -- is in [wasm/AGENTS.md](wasm/AGENTS.md).

## Validation

Test the smallest relevant package while iterating; run `go test ./...` and
`git diff --check` before handing off a substantial change. The long checks
run once, on the final code: the full suite with and without
`-tags quickjs_jit`, test262's modes, and timing. A change to the register
interpreter or its JIT path also runs the suite with `QJS_NONATIVE=1` on
amd64 or arm64, and the 386 build and `TestLengthsPastAnInt32` (386 runs the
Go table alone). A change to `internal/heap`, or to code that holds or stores
references, also runs `internal/heap`, `internal/vm` with
`QJS_GC_STRESS=minor` and with `QJS_GC_STEPS=0`, and `internal/cmd/rootcheck`.
A change to tests or to a `recover` also runs `internal/cmd/faultcheck` on Linux.
A branch whose code is final goes to CI before it is timed.

```sh
go test -race -count=1 -run TestIntlConcurrentRuntimes .   # concurrency, shared caches
GOOS=windows GOARCH=amd64 go build ./...                     # portability
GOOS=windows GOARCH=arm64 go build ./...
GOARCH=386 go build ./... && GOARCH=386 go test . -run TestLengthsPastAnInt32
```

An int is 32 bits on 386 and arm: convert an index, length or offset from a
uint32 or int64 only once it is known to fit.

Go 1.27 can hoist an `unsafe.Add` sum out of the branch that guards it to
the loop's preheader, where a nil base leaves nil+32 in a pointer slot live
across the loop's calls and a collection throws "invalid pointer found on
stack" (golang/go#82865; drop the check once go.mod's Go has the fix). Reach
memory past an object as a field's address where possible (`arrayExt`);
`extAt`, `dataExtAt` and a BigInt's words are still sums, called only where
their object exists wherever the loop is entered. For a change that adds or
moves such arithmetic or a loop around it, run CI's check with Go 1.27
(about ten minutes): `go run ./internal/cmd/hoistcheck`.

### Writing tests

docs/tools.md ("The test harness") describes the helpers named here.

- A test that faults on purpose calls `amxtest.Skip` (golang/go#81238); any
  other failure it needs is an explicit panic.
- Turn the collector off only through internal/vm's collector gate
  (`holdCollector(t)`, `holdCollectorNow(t)`, `paceCollector(t, 1)`).
  `TestNoTestSetsTheCollectorPercent` fails on any other
  `debug.SetGCPercent` in a test.
- **How a test picks a mode**: it makes its runtimes in that mode and never
  sets a package variable, which every runtime in the process would see.
  `QJS_NONATIVE`, `QJS_NOTYPED`, `QJS_JIT_STRESS`, `QJS_JIT_PADJCC` and the
  like are process defaults, read once, which only tools (internal/cmd)
  set. In internal/vm, make every runtime with `newTestRuntime(t, cfg)` and
  set the JIT's switches with `jitTestSwitch`; in the WebAssembly engine,
  per instance (`withNative`) and per Code (`testCode`, `codeSwitch`);
  elsewhere, as options of what the test makes. `TestNoTestSetsAProcessSwitch`
  fails where a test assigns a module package variable outside an `init`;
  its allowlist says why for each exception.
- A new test, and each subtest with independent cases, calls `t.Parallel()`
  first, unless it touches what is the process's by nature -- the
  collector's percent (the gate's holds), the Go handler tables `runReg`
  indexes (`regTable`, which the operation-mix tests wrap), the
  write-barrier flag, the CPU's features -- or counts something
  process-wide (allocations, exits, compiles, collections, the memory
  meter's walks), or reads time against a deadline. Then `// Serial:
  <which>` stands where `t.Parallel()` would. A test that stops touching
  such a thing drops the comment and runs in parallel; review added tests
  for this. `TestTestsRunInParallelOrSaySerial` fails for a test, or a
  subtest given in place to `t.Run`, that does neither (but those in
  `testdata/serial_unreviewed.txt`, a list that only shrinks), and for a
  parallel test that forces collections (`runtime.GC`,
  `debug.FreeOSMemory`, in it or a helper of its package's tests, a
  script's `collect()` included). A test that needs a sweep's cue gives its
  runtime one (`sweepCue`).
- The vm tests hold every runtime's JIT clocks. A test about aging or
  flushing sets its runtimes' clocks or lets them run, and says why;
  `QUICKJS_TEST_FAST_CLOCKS=1` runs the clocks it lets run fast.
- Memory-heavy tests (`heavy`) and collector holds exclude each other. The
  machine sizes the heavy tests' slots and the package's memory limit;
  `QUICKJS_VM_HEAVY` sets the slots and `QUICKJS_VM_MEMORY` the memory, to
  see a smaller machine's sizes.

### Failures that say nothing about a change

A failure is load if the test passes alone at the same commit and at the
base, and its message is about time or missing code, not a wrong answer.
Run tests that compare elapsed times or have deadlines
(`TestJITCompileLinear/time`, the JIT's cancellation tests under qemu) as a
step of their own (`-run '^Name$' -count=3`). Under qemu a test that runs
its own binary as a child (`TestStoreRefShades`,
`TestRegNativeInDroppedRealm`) fails with "exec format error": run the
child form directly, with the variable that marks the child and the
parent's `GODEBUG`. qemu-user (10.2.1 on amd64) is not trustworthy with
native code under load: a failure seen only under qemu says nothing until
it reproduces on an arm64 machine.

### Intl, dates and test262

```sh
go test . -run '^(TestIntlFormats|TestIntlMatchesICU)$' -count=1 -v      # Intl changes
TEST262_DIR=/tmp/test262 go test ./conformance -run TestConformance -count=1 -timeout 30m -v \
  -args -conformance.dir=intl402 -conformance.max-failures=20          # Intl, if test262 is there
```

Changes to dates, zones or Temporal, and a new go-intl, compare with Node
(one with Temporal) across every DateTimeFormat locale and every zone Node
lists, a shard per CPU unless `QUICKJS_NODE_TEMPORAL_PARALLEL` says
otherwise, about ten minutes:

```sh
QUICKJS_COMPARE_NODE_TEMPORAL=1 go test . \
  -run '^TestTemporalMatchesNodeAcrossLocalesAndTimeZones$' -count=1 -timeout=60m -v
```

- For parser, compiler, VM or built-in changes, iterate on the narrowest
  `-conformance.dir`, then broaden in proportion to the change. A passing Go
  test command is not enough if its log reports new conformance failures.
- A compiler change also runs test262 with `-conformance.debugger` (every
  runtime `WithDebugger`): debugger code has an instruction at each
  statement and must do exactly what other code does.
- `-conformance.jit` (with `-tags quickjs_jit`) runs every test with the JIT
  and logs per area how many ran native code; a run where none did fails.
  Small areas (`language/global-code`, one statement's directory) need
  `QJS_JIT_STRESS=threshold` (CI: `threshold,budget=3,deopt=7`), which
  compiles at the first call; say how many tests ran natively.
- `-conformance.jit -conformance.baseline` gives every function baseline code
  at its first run, the optimizing tier off. A change to the baseline tier
  or what its code reaches runs test262 so, and internal/vm's `TestBaseline*`
  with `QJS_BLSTRESS=3` (every third owned instruction misses into its
  handler).
- `QJS_JIT_PADJCC=1` (v8bench `-jitpadjcc`) pads every amd64 compile's hot
  jumps off 32-byte boundaries, as on Intel's JCC-erratum cores, on any
  host; no CI machine pads otherwise. A change to the amd64 assembler's
  `Finish`, to how mir marks hot code or to what it emits runs the vm tests,
  test262's JIT mode under stress and Web Tooling's `-want` runs with it.
  `QJS_JIT_PADJCC=0` disables padding even there; time the padding against
  it (`placements compare` label `tip@QJS_JIT_PADJCC=0`).

### Performance

An optimization follows [docs/optimizing.md](docs/optimizing.md): what it
must show (a measured net gain, no test much slower at every placement,
totals as well as minimums), the order of work, and how to tell a slower
test's cost from where the linker put code and data. Read it before
measuring. [docs/tools.md](docs/tools.md) describes every tool named here.

- Compare fresh processes, not only repeats in one warm process. Report
  bundle size, first-use latency, allocations and peak RSS; separate work
  moved from package startup to first use.
- Compare builds with `internal/cmd/v8bench/placements`, both sides built
  by it in the same checkout, the machine idle. On windows/amd64 time a
  build only at its image base and from a fresh copy (its defaults). A
  change slower at some placements and level at others is placement; with
  `-jit`, so is one slower only at line offset 0.
- While iterating, test the packages touched and time only the benchmarks
  the change is for, at two placements (`compare -k 2 -suite List`, `-micro
  -suite bigint64_fnv1a`). Final and landing figures use four placements:
  `compare -parallel -cpus auto -k 4`, each label pinned to its own group of
  CPUs. Web Tooling runs one label at a time (no `-parallel`), since
  concurrent runs skew its per-tool figures. On a machine new to
  `-parallel`, first compare a label with itself.
- Time a change to package vm with its layout lock regenerated.
- Before timing a change that touches few functions, `compilediff native`
  says which compiles changed; a benchmark whose code is the same need not
  be timed. A change to how a compile is requested is compared with and
  without `-jitbackground`.
- A change to what is allocated is compared by time and CPU time (the fixed
  mode's `cpu`), and at `GOMAXPROCS=1` too.
- A front-end change whose `compilediff` output is the same needs only the
  packages' tests, a plain test262 run (for programs that must be rejected)
  and the race detector for what is made lazily. A compile-path change whose
  `compilediff native` output is the same needs the package's tests and
  test262's JIT mode, not the benchmarks. A change that may keep memory
  longer compares the conformance run's peak memory.
- Make engine tables with `internal/cmd/v8bench/matrix`, not a script of
  one's own. When a micro-benchmark moves, look at `internal/cmd/disasm`
  first.

A change to the JIT's compile path (SSA build and passes, mir, the register
allocator, the lowering) is timed with `-jitcompile` before it lands, base
against change, over Octane's Typescript, Mandreel, zlib, PdfJS and
Gameboy. A phase more than a tenth slower is a regression however fast its
code runs, unless the maintainer accepts it for what it buys.
`TestJITCompileWork` (not under `-short`) holds the compiler's work to
internal/vm/testdata/jit_work.txt: counts of steps, values and blocks within
10% either way, bytes at most 25% above, in the build the record is made in
(the verifier's tag, the race detector or checkptr hold the steps alone, less
the feedback's, which the verifier asks more of). A loop that may grow faster
than its item counts its steps (`core.steps`). A change that means to move
them rewrites the record and says why: `QUICKJS_JIT_WORK=update go test -tags
quickjs_jit ./internal/vm -run '^TestJITCompileWork$'`.

A change to the JIT or the tiering, before it is timed and again at
integration, compares what the JIT did: `-jitreport` over every suite (V8,
Octane, Are We Fast Yet, the micro-benchmarks, ssr; each benchmark in its
own process) at base and change, via `go run ./internal/cmd/v8bench/jitdiff
-base REV -tip REV -out DIR`. Each difference -- a function compiled at the
base and refused or never compiled at the change, a kind of Go call from
native code grown more than twofold, more runs finished in the interpreter
or entries judged slow, compiles, deoptimizations and invalidations by
reason -- is the change's design or a regression. Its timing covers every
suite its code can reach, Are We Fast Yet included.

A change to the JIT, the baseline tier or the native handlers runs Web
Tooling to its end before it lands: 18 tools in 20 processes with both tiers
and 20 with the optimizing tier alone, every result equal to the
interpreter's (a wrong answer may not throw). Two interpreter runs, which
must agree, give the reference:

```sh
go run ./internal/cmd/v8bench/webtooling -dir /tmp/webtooling
go build -tags quickjs_jit -o /tmp/v8bench ./internal/cmd/v8bench
/tmp/v8bench -bench webtooling -dir /tmp/webtooling -mode fixed -n 1 -hashes /tmp/wt-ref.txt
/tmp/v8bench -bench webtooling -dir /tmp/webtooling -mode fixed -n 1 -want /tmp/wt-ref.txt
for i in $(seq 20); do
  /tmp/v8bench -jit -bench webtooling -dir /tmp/webtooling -mode fixed -n 1 -want /tmp/wt-ref.txt || echo FAIL
  /tmp/v8bench -jit -jitnobaseline -bench webtooling -dir /tmp/webtooling -mode fixed -n 1 -want /tmp/wt-ref.txt || echo FAIL
done
```

It also runs each tool 70 times a process, which finds what only code
compiled, left and entered again for tens of runs comes to, with the JIT
alone (docs/tools.md, "Web Tooling, many runs a process"). Nothing failing
there does not show a rare fault mended: its own test does.

```sh
go run ./internal/cmd/v8bench/manyruns -dir /tmp/webtooling
```

## Releases

Tags are annotated `vX.Y.Z`; the tag message and the GitHub release title
are both `<module> vX.Y.Z`, `<module>` being the repository's name
(`go-quickjs` or `go-intl`), in both alike. Nothing else goes in a title
(no date, codename or summary); contents belong in the notes.

```sh
git tag -a v0.9.1 -m "go-quickjs v0.9.1"
git push origin v0.9.1
gh release create v0.9.1 --repo go-quickjs/go-quickjs --verify-tag \
  --title "go-quickjs v0.9.1" --notes-file notes.md
```

Versions follow semantic versioning; before 1.0 a new exported identifier or
a behavior change bumps the minor version, a release of fixes only the
patch. A go-quickjs release requires a tagged go-intl, never a
pseudo-version: release go-intl first, then take it with `go get` and
`go mod tidy`. Before tagging, run the full suite and the
[Validation](#validation) checks that apply to what changed since the last
release. After publishing, confirm that `proxy.golang.org` serves the new
version.
