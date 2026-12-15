# AGENTS.md

This file applies to the entire repository.

## Project overview

`go-quickjs` is a pure-Go JavaScript engine, with a pure-Go WebAssembly
engine beside it. It began as a reimplementation of QuickJS-NG and keeps
its name, its `qjs` command and its embedding model, but its execution is
its own design: register code, run by an interpreter whose handlers are
native code generated for each architecture (docs/register-interpreter.md),
and a JIT modeled on V8's. The stack bytecode interpreter it started with,
after QuickJS's, remains only until the other architectures and the JIT
have moved over. Keep the engines portable: production code must not
require cgo, a C engine compiled to WebAssembly, a C compiler, or
platform-specific runtime dependencies.

The main areas are:

- `quickjs.go` and other root files: the public embedding API and public
  behavior tests.
- `internal/lexer`, `internal/parser`, `internal/ast`: source processing.
- `internal/compiler`, `internal/bytecode`: compilation and VM instructions.
- `internal/ucd`: the Unicode properties and case data the language asks
  about, generated at the regexp's Unicode version. Production code asks it,
  not Go's `unicode` package, anything a script can observe.
- `internal/jsonscan`: the scan of long JSON strings, AVX2 on amd64 and NEON on
  arm64, nothing needing it on the rest.
- `internal/atomicwait`: the process's table of shared memory's waiters,
  which JavaScript's `Atomics` and WebAssembly's `memory.atomic.wait` and
  `notify` share, so that each engine's notify wakes the other's waiters.
- `internal/vm`: JavaScript runtime semantics and built-ins. `Intl`, `Date`'s
  local time and `Temporal` are bindings over
  [go-intl](https://github.com/go-quickjs/go-intl), which holds the locale
  data, the calendars and the time zones. The register interpreter
  (docs/register-interpreter.md) runs every runtime's code: on native
  handlers on amd64 and arm64, and on the Go handler table elsewhere and
  with `QJS_NONATIVE=1`; test with both. The JIT compiles register code,
  the one form a function is compiled to.
- `internal/compiler/regcomp`: the register backend, which compiles a
  function's AST to register code over what `internal/compiler`'s walk,
  which emits no code, records of its scopes;
  `internal/vm/internal/nativegen` generates the register interpreter's
  native handlers, and `internal/vm/internal/regexpgen` and
  `internal/vm/internal/stringgen` the JIT's native routines of RegExp's
  built-ins and of strings (`internal/vm/regexproutines`,
  `internal/vm/stringroutines`).
- `stdlib`: opt-in host functionality.
- `cmd/qjs`: the command-line host.
- `conformance`: the test262 runner. The test262 checkout is external.
- `wasm`: the WebAssembly engine, its Go API, WASI and the `WebAssembly`
  namespace; see [WebAssembly](#webassembly).

The module targets Go 1.25. A `Runtime` is not safe for concurrent use; callers
give each goroutine its own runtime. Process-wide immutable data and caches,
go-intl's included, must still be safe when separate runtimes use them
concurrently.

## Contributions

The project does not accept pull requests at present: the codebase is
being restructured, and its code will change a great deal in a short
time. Bug reports are welcome as GitHub issues: a script as small as shows the bug, the result
expected and the result given, and where it ran (the go-quickjs release
or commit, the Go version, the OS and architecture, and whether the JIT
was on: `-tags quickjs_jit`, `qjs --jit`). An agent that meets a pull
request does not merge or rework it; it may turn what the pull request
reports into an issue or a regression test of the project's own.

## Working rules

- Preserve existing behavior unless the task explicitly changes it. This is a
  language engine, so apparently small coercion, property-order, error-type,
  locale, or rounding changes can affect many unrelated tests.
- Prefer focused changes in the owning layer. Do not work around a parser or
  compiler bug in the VM, or a VM bug in the public wrapper.
- Keep the public API small and document exported identifiers.
- Run `gofmt` on every changed Go file.
- `internal/vm` is sensitive to code layout. Go lays out a package's
  functions in file-name order, then all its closures, each aligned to 32
  bytes, so adding, moving or renaming code there -- even code a benchmark
  never runs -- can move the V8 suite by 5 to 10%. The layout lock (below),
  not file order, keeps the hot code in place, so files are named by
  topic -- `jit.go` and `jit_*.go` for the JIT's side, `reg_*.go` for the
  register interpreter, `native_*.go` and `.s` for the native handlers --
  and a new file goes where its topic is. Do not rename or reorder files
  or move code between them without comparing builds with
  `internal/cmd/v8bench/placements` (see Validation): what lies between
  the lock's anchors still moves. Names still decide four things. The
  lock's pads sort right before their anchors (`bigi_layoutpad.go`
  before `bigint.go`, `builtin_layoutpad.go` before `builtins.go`,
  `builtins_j_layoutpad.go` before `builtins_json.go`,
  `builtins_json_e_layoutpad.go` before `builtins_json_elements.go`,
  `builtins_json_p_layoutpad.go` before `builtins_json_parse.go`,
  `builtins_json_parse_o_layoutpad.go` before
  `builtins_json_parse_object.go`,
  `builtins_ma_layoutpad.go` before `builtins_map.go`,
  `builtins_ty_layoutpad.go` before `builtins_typedarray.go`,
  `callb_layoutpad.go` before `callback.go`,
  `calls_layoutpad.go` before `callsite.go`, `generato_layoutpad.go`
  before `generator.go`, `regexp_a_layoutpad.go` before
  `regexp_abstract.go`, `strh_layoutpad.go` before `string.go`,
  `jit_bi_layoutpad.go` before `jit_bigint.go`,
  `jit_bu_layoutpad.go` before `jit_builder.go`,
  `jit_layoutpad.go` before `jit_leaffast.go`,
  `jit_leafg_layoutpad.go` before `jit_leafgo.go`,
  `jit_na_layoutpad.go` before `jit_native.go`,
  `jit_ss_layoutpad.go` before `jit_ssa.go`, `keyo_layoutpad.go`
  before `keyorder.go`, the first file after the JIT's,
  `mem_layoutpad.go` before `memory.go`, `native_r_layoutpad.go`
  before `native_run.go`, `native_run_b_layoutpad.go` before
  `native_run_builtin.go`, `native_run_n_layoutpad.go` before
  `native_run_new.go`, `reg_cal_layoutpad.go` before `reg_call.go`,
  `reg_gene_layoutpad.go` before `reg_generator.go`,
  `reg_ru_layoutpad.go` and `reg_run_a_layoutpad.go` around
  `reg_run.go`, `reg_run_call_e_layoutpad.go` before
  `reg_run_call_enter.go`, `reg_runr_layoutpad.go` before `reg_runs.go`,
  `reg_sw_layoutpad.go` before `reg_switch.go`,
  `reg_tab_layoutpad.go` before `reg_table.go`,
  `reg_table_c_layoutpad.go` before `reg_table_cold.go`,
  `valu_layoutpad.go` before `value.go`,
  `vl_layoutpad.go` before `vm.go`, `vm_b_layoutpad.go` before
  `vm_call.go`, `vm_o_layoutpad.go` before `vm_object.go`,
  `vm_p_layoutpad.go` before `vm_property.go`, `vm_s_layoutpad.go`
  before `vm_shape.go`,
  `z_layoutpad.go` after every file), and the assembly pads,
  `jit_l_layoutpad_*.s` before `jit_leaffast_<arch>.s`,
  `native_a_layoutpad_*.s`, after the JIT's assembly and before
  `native_<arch>.s`, the first of the native handlers' block, and
  `native_ta_layoutpad_*.s` before `native_typed_<arch>.s`. The
  linker lays out the packages linked before vm in the order vm's files
  first import them, which `aa_imports.go` and `aa_imports_jit.go`,
  sorted first, hold. Go runs a
  package's inits in file-name order, and the handler tables are written
  and read by several: the Go handler tables are written by
  `reg_table.go` and each `reg_table_<name>.go`, then copied by
  `reg_tables.go`'s init into the native exit table, then by
  `reg_typed.go`'s into the typed tables, an order those names keep
  (`TestHandlerTables` pins every table's entries). And go generate runs
  in file-name order: snapgen (`generate.go`), nativegen
  (`native_run.go`), baselinegen, regexpgen and stringgen
  (`native_run.go`'s next three), then layoutpad (`z_layoutpad.go`).
- The register interpreter's hot code is its loop, `runReg`, its call path,
  `rhCallW`, `regEnterW`, `regCallSlow` and `regRunFD`, the native
  dispatcher's Go side, `nativeLoop` and its loop `nativeDrive`, and the
  native handlers' block.
  `runReg` is a fixed loop over a table of handlers, the same for every
  operation (`TestRegLoopIsSmall`): an operation is a handler of its own,
  never a case added to it. A Go handler added to `reg_table.go` moves
  every handler after it, so a new operation's handlers go in a file of
  their own, `reg_table_<name>.go`, which sorts after it, and replace
  their table entries in its `init`; its value is appended before `bytecode.ROpCount`, never
  inserted, and its native handler is appended to nativegen's
  `handlerOps`, with any path its handler takes rarely laid after the last
  handler, so that no handler before it moves. A new operation lands with
  its regcomp pattern, its Go handler and slow function, its amd64 and
  arm64 native handlers and its JIT lowering (`compile.LowerReg`) in one
  change, so that it opens no refusal. What changes nothing of an
  instruction's dispatch is a mark or a flag of an operation that exists,
  not a new one (docs/register-interpreter.md, "Opcode values").
  `internal/cmd/hotdiff` shows a change leaves the hot code, the native
  handlers' block included, alone.
- What decides the speed is how much of the hot path AMD Zen 2's op cache
  holds: 64 sets of 8 entries, each set taking the code at one offset in
  every 4 KB. Hot code that a change moves onto the same sets -- even by
  moving it, its instructions unchanged -- is decoded again on every pass,
  and a loop can run a quarter slower. So keep the interpreter's hot
  functions (above, and `callObject`) as they are, and the native
  handlers, which `internal/vm/internal/nativegen` generates, the same: an
  instruction the interpreter must run is a handler of its own in both
  emitters and the Go table, and a slow path a call out of line.
- The layout lock keeps the hot code where it measured best whatever a
  change moves around it: generated pads, dead code and data, put the
  anchors of `internal/vm/layoutlock.txt` -- the built-ins, the call path,
  `runReg` and `rhCallW`, the JIT's leaf calls, the regular expression
  matcher (a pad of its own in internal/regexp), the baseline tier's
  routines (one in internal/vm/baselineroutines), the JIT's routines of
  RegExp's built-ins and of strings (one in each of
  internal/vm/regexproutines and internal/vm/stringroutines), the register
  interpreter's native handlers' block (`regNativeHandlers`, by an
  assembly pad sorted before it: package vm's assembly is laid out after
  its closures, so that any closure's growth had moved it), and the Go
  runtime's `mheap_`, `writeBarrier`, `gcController`, mallocgc's
  `mallocScanTable` and the collector's `gcphase` -- at fixed offsets modulo
  4 KB and 64 bytes in a `v8bench` build, plain, with the JIT, with the
  WebAssembly engine (`-tags quickjs_wasm`, which installs the namespace as
  qjs does) and with both. After a change to package
  vm, run `go generate ./internal/vm` (or `go run ./internal/cmd/layoutpad`)
  and commit the pads; `TestLayoutLock` (internal/vm/layoutlock_test.go,
  skipped under `-short` and with another toolchain than the targets')
  fails until then. What the lock cannot hold -- code between two of its
  positions against each other, generics added among others, closures
  against each other, read-only data -- docs/optimizing.md ("The layout
  lock") lists, with how to add an anchor or a position for code that needs
  one. A pad only grows, so a change that moves an anchor back costs up to
  4 KB of pad -- or, where the code before the anchor shrinks by more than
  its pad can grow, the pad wraps at 4 KB, and `layoutpad -pages` records
  the anchor's page as the page lower it is then on, its offsets modulo
  4 KB and 64 kept.
- The small functions the hot paths call are worth what the inliner makes
  of them: Go inlines a function of cost 80 or less, and a change that
  grows one past it -- or grows what it inlines -- turns a few instructions
  into a call in every caller, which no test fails and the benchmarks show
  as a few per cent across unrelated tests. Moving the prototype into the
  shape made `Object.proto` bigger, and `plainArray`, `chainHasProxy`,
  `protoValue` and `ctorRoot` went over; the side fields moving after the
  object did it to `arrayLike.dense` (array_reduce up to 1.5x main's).
  `TestIntendedInlining` (internal/vm/inline_test.go, skipped under
  `-short`) builds the package with `-gcflags=-m`, plain and with the JIT,
  and fails when a function of its list is no longer inlinable; add what a
  new hot path relies on. To see what a change lost, diff the sorted
  `can inline` lines of
  `go build -gcflags=github.com/go-quickjs/go-quickjs/internal/vm=-m ./internal/vm`
  between the two builds; `-m=2`, which prints each cost, runs the go
  command out of memory on this package.
- What a newer Go adds -- generic methods, in Go 1.27 -- may be offered in a
  file built only with it, `//go:build go1.27`, which gives that file the
  newer language whatever go.mod says, as long as what it offers is there for
  the older Go too: `buffers_go127.go`'s method is `NewTypedArray`'s function.
  An older gofmt cannot parse such a file, so CI formats with the newest Go
  and tests with both.
- Native code does the same work whether the collector marks or not
  (internal/jit/README.md, "The write barrier and the marking rule"): a native path stores its
  pointers through the barrier's routine while the collector marks, and never
  leaves native code or calls Go for the marking's sake, or it is not
  compiled natively. `TestJITSameWorkWhileMarking` runs the micro-benchmarks
  with native code seeing the collector idle and marking and fails on any
  difference; its list of known breaches only shrinks. Test a native path
  under `jitMarkingForTest` too; holding the collector off in a test hides a
  breach.
- docs/calls.md is the design of calls in native code -- the frame
  record, the call handlers, the frames Go makes from the records and
  what the tiers add -- which a change to any of them updates in the same
  commit, saying how calls work now.
- internal/jit/README.md is the JIT's design. A change to that design -- what
  the inliner takes, how registers are allocated and spilled, what a frame
  state or an exit holds, a new kind of native path -- updates it in the same
  commit, saying how the JIT works now rather than how it came to.
  docs/jit-design.md is the JIT project's plan: the architecture it builds
  towards and its stages. A change that lands a stage, or part of one,
  updates the stage's status there, with what it measured beside what was
  projected.
- A path the native interpreter adds to run a function's body without its
  frame -- a leaf, an initializer, a forwarder -- is native handler code
  that nativegen generates, from a plan the register compiler decides
  (regcomp's leaf classification). Go only says whether the handler may
  try, from runtime state such as the JIT, a due interrupt and the frame
  limit; it does not evaluate the body for the native handlers. Such code
  shares with the ordinary path the one implementation of what both do, as
  `appendTransition`'s bookkeeping and `regCtorThis`, rather than a copy.
  The Go table (other architectures, `QJS_NONATIVE`) keeps its existing
  leaf paths (`leafCall`, `pureCall`) and gains no new Go-side evaluator.
- internal/vm's tests run every Go handler of `regTable` after two
  checks, which a `_test` file's init puts before each
  (`stacktop_check_test.go`; production code has neither):
  `checkStackTop`, that the runtime's stack top is past the top frame's
  registers, where a call Go makes from the frame puts its window; and
  `checkTailToInvariants`, what lets the native handlers' tail call
  (nativegen's `tailTo`) skip the fields of a Go frame not yet made -- a
  call's frame has no this binding, and `with_push`, which alone sets a
  frame's with and eval scopes, runs only where Go has made every frame
  (`TestNativeMakeTopClearsFrame` holds the third: `nativeMakeTop` leaves
  none of the three on the frame it makes). A stale stack top a tail
  call left had put a getter's call over its caller's registers.
  `TestHandlerTables` pins the table as the inits made it
  (`regTableUnchecked`). A change to the frames, the calls or the native
  handlers keeps the checks, and a new invariant of the kind gets one.
- Add a regression test for every semantic bug. Prefer an exact result and
  error type over a broad smoke test.
- Do not weaken conformance expectations, add skips, or change expected
  failures merely to make a suite green. Establish the behavior in the
  applicable specification and, for compatibility work, in current engines.
- Run a file the same way in every engine you compare. `qjs file.js` loads
  a `.js` file as Node does, as a CommonJS module: its top-level `var` and
  function declarations belong to the module, not to the global object, and
  `this` is `module.exports`. C QuickJS's `qjs` runs a file as a classic
  script. So for script semantics -- globals, `globalThis` properties a
  `var` made, test262's global code, QuickJS's `microbench.js`, which finds
  its tests through `this[name]` -- run go-quickjs's `qjs` with `-s`
  (`--script`), and Node with `vm.runInThisContext`. A difference that comes
  down to a file's top-level bindings is usually this, not an engine bug:
  check it before reporting one. Go tests that call `Runtime.Eval` already
  run scripts.
- Preserve unrelated worktree changes. Do not rewrite history or use
  destructive Git commands unless explicitly requested.

## Generated files

Do not manually edit generated files or their binary companions:

- `internal/regexp/unicodetables.go` and `internal/ucd/tables.go`, the
  Unicode data, at one version: 17.0.0, the one the test262 at CI's pin
  expects. The first is the regexp's property escapes; the second is
  package ucd's identifier, space and case tables, which the lexer, the
  regexp's case folding and group names, the compiler and the string case
  conversions read in place of Go's `unicode` package, whose tables are at
  the Unicode version of the Go that builds the program (15.0 in Go 1.25).
  `internal/regexp/internal/unicodegen` writes both in one run (below): the
  property sets from test262's generated property-escape tests, the case
  mappings and foldings from the Unicode Character Database of the version
  those tests name, checked against the SHA-256 sums pinned in its `ucd.go`.
  `TestMatchesGo` (internal/ucd) compares every code point with Go's tables
  when a Go's are at the same version.
- `internal/regexp/exec_ascii.go` and `internal/regexp/exec_utf8.go`, the
  regexp matchers over an ASCII string's bytes and over UTF-8 by code point,
  made from `exec.go`'s matcher over UTF-16 code units so that they stay the
  same code; the UTF-8 one is patched where `internal/asciigen` says. After
  changing `exec.go`, run `go generate ./internal/regexp`.
  `TestASCIIMatcherGenerated` fails while either file is out of date.
- `internal/vm/jit_snapshot_gen.go`, the JIT's snapshot of a build's
  feedback -- its answer to and its asker of each of `jitRegFeedback`'s
  methods -- written by `internal/vm/internal/snapgen` from those methods,
  which it reads from the package's `jit.go` and `jit_*.go` files only.
  After changing a method of `jitRegFeedback`, run `go generate ./internal/vm`;
  `TestSnapshotGenerated` fails while the file is out of date.
- `internal/vm/native_handlers_amd64.s`, `native_handlers_arm64.s`,
  `native_typed_amd64.s`, `native_typed_arm64.s`,
  `native_handlers_feedback_amd64.s` and `native_handlers_feedback_arm64.s`,
  sorted after the plain handlers so that a build with the JIT has the
  stubs before them where a build without does, the register
  interpreter's native handlers on each architecture with their plain
  table, the typed code's table, and the feedback dispatcher's table and
  own handlers, built with the JIT alone: machine
  code made with the JIT's assemblers by `internal/vm/internal/nativegen`
  (docs/register-interpreter.md, "Native handlers"). The generator reads
  package vm's private layout -- the context, a frame, the Runtime fields
  and the constants the handlers use -- as plain numbers from
  `NativeLayout` (`native_layout.go`), which only its helper's
  build tag, `quickjs_nativelayout`, builds. After changing the emitter, or
  a layout its offsets come from, run `go generate ./internal/vm` on amd64
  or arm64 (`go run ./internal/nativegen/cmd` in `internal/vm`
  alone; a field or a constant the emitter newly reads goes in
  `NativeLayout` first). It reads
  the layout of a build without tags and with `quickjs_jit`, one per
  variant, from the host's own build: any 64-bit host gives amd64's and
  arm64's layout, but only one whose build has the JIT (linux or windows
  amd64, darwin or linux arm64) gives the JIT's. `TestRegNativeGenerated`
  fails while a file is out of date; on a host with no JIT (darwin amd64,
  say), it checks every file but the feedback dispatchers'. With them it
  writes `native_layoutcheck.go` and `native_layoutcheck_jit.go`, the
  offsets and sizes the handlers of a build without and with the JIT were
  made for: a binary built after a layout change but before the handlers
  were made again panics at its start ("native handlers generated for an
  older layout"), rather than running handlers that read fields where they
  no longer are.
- `internal/vm/baselineroutines/baseline_routines_amd64.go`,
  `baseline_routines_amd64.s`, `baseline_routines_arm64.go` and
  `baseline_routines_arm64.s`, the baseline tier's routines built into
  the binary (V8's embedded builtins): machine code that
  `internal/jit/baseline`'s `BuildRoutines` lays from package vm's
  layout, written by `internal/vm/internal/baselinegen` through its
  helper (`baselinegen/cmd/routines`, the `quickjs_nativelayout` tag), a
  file of each of the JIT's tag sets whose routines differ, one where
  they are the same. Any 64-bit host whose build has the JIT writes both
  architectures' files: the helper is built for the host with the other
  architecture's compiler by its tag (`quickjs_blgen_arm64` or
  `quickjs_blgen_amd64`; the compiler's files are `amd64*.go` and
  `arm64*.go`, the architecture first as nativegen's are, so that the
  tag, not the file name, picks them).
  After a change to the baseline's routines or to a layout they read, run
  `go generate ./internal/vm` (or `go run ./internal/baselinegen/cmd` in
  `internal/vm`). `TestBaselineRoutinesLinked` fails where the binary's
  routines are not what its layout lays, and
  `TestBaselineRoutinesGenerated` (skipped under `-short`) while either
  architecture's files are out of date.
- `internal/vm/regexproutines/regexp_routines_amd64.go`, `.s`,
  `regexp_routines_arm64.go` and `.s`, the JIT's routines of RegExp's
  built-ins -- exec and test, and String.prototype's replace, replaceAll,
  match, split and search of a RegExp (internal/jit/README.md, "Regular
  expressions") -- and `internal/vm/stringroutines/string_routines_*`,
  its routines of strings (internal/jit/README.md, "The string
  routines"): machine code laid from package vm's layout by
  `internal/vm/internal/regexpgen` and `internal/vm/internal/stringgen`,
  which read it through their helpers (`regexpgen/cmd/layout`,
  `stringgen/cmd/layout`, the `quickjs_nativelayout` tag; `RegExpLayout`,
  `StringLayout`), a file of each of the JIT's tag sets whose routines
  differ, one where they are the same. Any host whose build has the JIT
  writes both architectures' files; one without (darwin amd64, say)
  cannot build the helpers, so `go generate ./internal/vm` stops there, as
  at baselinegen. After a change to an emitter or to a layout they read,
  run `go generate ./internal/vm` (or `go run ./internal/regexpgen/cmd`
  and `go run ./internal/stringgen/cmd` in `internal/vm`).
  `TestRegExpRoutinesLinked` and `TestStringRoutinesLinked` fail where
  the binary's routines are not what its own layout lays, and
  `TestRegExpRoutinesGenerated` and `TestStringRoutinesGenerated`
  (skipped under `-short`) while a file is out of date.
- `internal/vm/*_layoutpad.go`, `internal/vm/layoutpad_*.go`,
  `internal/vm/native_a_layoutpad_*.s`, `internal/vm/native_ta_layoutpad_*.s`,
  `internal/vm/jit_l_layoutpad_*.s`,
  `internal/regexp/aa_layoutpad.go`, `internal/regexp/layoutpad_*.go`,
  `internal/bignum/aa_layoutpad.go`, `internal/bignum/layoutpad_*.go`,
  `internal/jit/aa_layoutpad.go`, `internal/jit/layoutpad_*.go`,
  `internal/vm/baselineroutines/aa_layoutpad.go`,
  `internal/vm/baselineroutines/layoutpad_*.go`,
  `internal/vm/regexproutines/aa_layoutpad.go`,
  `internal/vm/regexproutines/layoutpad_*.go`,
  `internal/vm/stringroutines/aa_layoutpad.go` and
  `internal/vm/stringroutines/layoutpad_*.go`, the layout lock's pads
  and the constants that size them for each configuration -- plain,
  with the JIT, with the WebAssembly engine and with both, on Windows and
  Linux amd64 --
  written by `internal/cmd/layoutpad` from `layoutlock.txt`'s targets.
  `go generate ./internal/vm` runs it last, after the generators above,
  since it measures what they write; `TestLayoutLock` fails while an anchor
  is off its target. `internal/vm/layouteq.txt` is its list of each
  configuration's compiler-generated equality functions (`type:.eq.*`),
  which a regeneration and `TestLayoutLock` fail on a new one of: give
  the type it compares none (no padding hole, or a non-comparable
  `_ [0]func()` field), or record the list with `layoutpad -eq` where the
  new one is meant (docs/optimizing.md, "Equality functions").
- `wasm/internal/engine/reg_num_gen.go`, the numeric operators as
  register code's operations and their handlers
  (wasm/internal/engine/README.md), and
  `wasm/internal/engine/internal/regdef/num_gen.go`, their values, written
  by `wasm/internal/engine/internal/numgen`; and
  `wasm/internal/engine/reg_simd_gen.go`, the SIMD operators without
  immediates as register code's handlers, `simd_lanes_gen.go`, their
  lane-wise functions, and `internal/regdef/simd_gen.go`, their values,
  written by `internal/simdgen` beside it; and `wasm/internal/engine/native_handlers_amd64.s` and
  `native_handlers_arm64.s`, register code's native handlers, written by
  `wasm/internal/engine/internal/nativegen`. After changing a generator,
  run `go generate ./wasm/internal/engine`; `TestNumericGenerated`,
  `TestSIMDGenerated` and `TestNativeGenerated` (skipped under `-short`)
  fail while a file is out of date.
- `wasm/internal/opcode/tables.go`, every opcode's constant, name and
  signature, written by `wasm/internal/opcode/internal/opgen` from the
  opcode lists of V8's `src/wasm/wasm-opcodes.h` (see
  [WebAssembly](#webassembly) for the checkout). No test regenerates it,
  since it needs that file; regenerate it when the V8 that Node ships
  changes:

  ```sh
  generated=$(mktemp /tmp/wasm-opcodes.XXXXXX.go)
  go run ./wasm/internal/opcode/internal/opgen /path/to/v8/src/wasm/wasm-opcodes.h > "$generated" && \
    mv "$generated" wasm/internal/opcode/tables.go
  ```

go-intl's data is generated in go-intl, and changes there; a new go-intl is
taken with `go get` and `go mod tidy`, never by copying its files here.

Run generators from the repository root. Use a temporary output file for
generators that write Go source to stdout so a failed run cannot truncate the
tracked file.

The Unicode tables require a test262 checkout, and fetch UnicodeData.txt,
CaseFolding.txt and SpecialCasing.txt of its Unicode version from
unicode.org (`-ucddata DIR` reads them from a directory instead). The
generator writes both files itself, formatted, each through a temporary
file and only once both are made. A test262 at a new Unicode version needs
that version's sums in `ucd.go` first:

```sh
go run ./internal/regexp/internal/unicodegen /path/to/test262
```

## Intl and data-loading invariants

- Ordinary runtime construction must not read Intl data. A service reads
  go-intl's data when it is first used: `Intl` is built the first time the
  global is read, and Temporal's calendars and zones are loaded when a
  Temporal value first needs them.
- go-intl's formatters are immutable and safe to share. What the engine keeps
  per runtime -- its locale, its zone, the `Date` environment, Temporal's
  data -- lives on the `Runtime`, never in package variables.
- A difference from Node is one of go-intl's named divergences, chosen in
  `intlCompat`: standards mode takes the standard's side, `WithNodeQuirks`
  Node's.
- `WithNodeQuirks` covers the language too. Where V8 departs from the
  standard, standards mode follows the standard and test262, and
  `WithNodeQuirks` follows V8, which the parser and compiler are told through
  their `NodeQuirks` options. Each such difference gets a test pinning both
  answers, as `TestNodeQuirksLanguage` does, and a line in the option's
  documentation.
- Error messages Intl and Temporal throw are V8's, word for word.
- Keep `new Date().toString()`, `new Date().toTimeString()`, and Intl time-zone
  names aligned with the selected Node/ICU data across locales, zones, seasons,
  and historical transitions.
- When Test262 disagrees with current Node and Chrome, retain a focused
  regression test documenting the observed engine behavior rather than
  silently changing the result to satisfy one stale expectation.

## WebAssembly

[docs/wasm.md](docs/wasm.md) describes the engine for its users;
[wasm/internal/jit/README.md](wasm/internal/jit/README.md) is its JIT's
design, which a change to that design updates in the same commit.

- The packages: `wasm` (the runtime, shaped like wazero's root package),
  `wasm/api`, `wasm/sys`, `wasm/wasi` (WASI preview 1), `wasm/wat` (the text
  format), `wasm/wasmjs` (the `WebAssembly` namespace), and under
  `wasm/internal` the decoder and validator (`decoder`), the module model
  (`module`), the opcodes (`opcode`), the interpreter, memories and
  instantiation (`engine`), the baseline JIT (`jit`), the text and script
  parsers (`text`, `wast`), the spec runner (`spectest`), and what a module
  is given of the system (`sysctx`, `sysfs`).
- WebAssembly is opt-in. The root package, `internal/vm` and `stdlib` never
  import a `wasm` package; `wasm/wasmjs` binds the two engines from outside,
  and `cmd/qjs` is the only host that installs it. The namespace is built
  only with the `quickjs_wasm` tag, as the JIT is with `quickjs_jit`: without
  it `wasmjs.Install` returns `ErrNotBuilt` and links nothing of the wasm
  engine, so its tests run with `-tags quickjs_wasm`. `TestEnginesApart` and
  `TestWasmBuildTag` (wasm/wasmjs, built either way) fail when the root
  package or `stdlib` depends on one, or when the tag no longer decides
  whether `qjs` links the wasm engine.
  What the bridge needs of the VM is a host hook, a package variable
  assigned a closure in the `init` of `internal/vm/host_hooks.go` --
  `host_hooks_modules.go` for WebAssembly modules in the module graph and
  for the opaque objects JSON and structured clone meet -- so that it adds
  no function among the package's (see the layout rules above);
  `HostJITEnabled` is set in `jit_hosthooks.go`, built with the JIT and
  sorted among the JIT's files, so that its init lies with their code.
  wazero is a benchmark baseline only, in a module of its own:
  `TestNoWazeroDependency` fails if it reaches `go.mod` or `go.sum`.
- What a module is told is V8's, word for word: the decoder's and the
  validator's errors, in V8's order of checks and at its offsets, the link
  errors, the trap messages, and the namespace's errors with their
  prefixes -- V8 14.6's, the V8 Node 26 ships (`node -p
  process.versions.v8`). Port a message or a check from that V8's source
  rather than from memory or another engine, and confirm it with the Node
  comparisons below. A sparse checkout of the parts the engine follows is
  32 MB:

  ```sh
  git clone --depth 1 --branch 14.6.202.34 --filter=blob:none --sparse \
    https://chromium.googlesource.com/v8/v8.git /tmp/v8
  git -C /tmp/v8 sparse-checkout set src/common src/wasm test/mjsunit/wasm
  ```

  `src/wasm/module-decoder-impl.h` and `function-body-decoder-impl.h` are
  the decoder's, `src/common/message-template.h` the traps' and
  `src/wasm/wasm-js.cc` the namespace's. A limit Node's V8 has and the
  interface does not is `V8Limits` against `JSAPILimits`, chosen by
  `WithNodeQuirks`, with both answers tested and a line in that option's
  documentation, as for the language.
- Code comments say what the code does and why, in its own terms, not by
  comparison with V8 or another engine ("as V8 does"). That V8 is the
  reference belongs in the tests that compare with Node and in
  docs/wasm.md; a test may name a known difference from Node with why. The
  decoder's BSD attribution, which V8's license requires, stays.
- The JIT's frames are the interpreter's (`engine/compile.go`): local k is
  slot k, stack position h slot `nlocals + 2h`, the results from slot 0, and
  an i32 or f32 in a slot has its upper half clear. A function the JIT runs
  from its first call has a frame of validation's bound and no body for the
  interpreter until a call runs there (`Code.boundRecord`, `Code.interp`). A call crosses between
  the tiers in either direction and a native function resumes after any
  exit, so a change to the interpreter's frames, its call path or its poll
  is a change to the JIT's too. Native code computes the interpreter's
  results bit for bit where the specification fixes them, on each
  architecture: `TestJITFloatBits` holds every float operation to it, and
  `TestJITDifferential` every spec module's exports.
- The interpreter runs register code (wasm/internal/engine/README.md):
  every validated body compiles to it. After a change to the interpreter,
  run the spec with `WASM_REG_VERIFY=1`, and the register tests, which
  hold register code to golden answers (`testdata/reg.golden`, rewritten
  from the Go table by `WASM_REG_GOLDEN=update` only where a test's calls
  change). On amd64 and arm64 native handlers run register code
  (wasm/internal/engine/README.md, "Native handlers"), `WASM_NONATIVE=1`
  the Go table; they keep the JIT's execution boundary rules, store a
  pointer only under the marking rule below, through a barrier routine of
  the engine's own (`wasmNativeStoreRef`; `TestNativeRefsMarking` runs
  them with the flag read set and clear), and a change to them runs
  `TestNativeMatchesGoTable`, `TestNativeCalls` and the spec with them on
  and off.
- Native code keeps references only in Go memory the collector sees --
  frames' reference slots, tables, globals -- never in a register across an
  exit, and stores every pointer word through the write barrier's routine
  while the collector marks, as the JavaScript JIT does
  (internal/jit/README.md, "The write barrier": `jit.StoreRef`, the flag
  at `jit.WriteBarrier`), never leaving native code for the marking's sake
  (wasm/internal/jit/README.md, "References and the collector").
  `StoreRef` is built with the JavaScript JIT. Run the spec with `WASM_JIT_BARRIER=clobber` after a change to what native code
  stores. Like the rest of
  internal/jit's native code, the wasm JIT's never moves SP, never writes
  the registers Go keeps, never executes a call instruction, and is never a
  safe point: loops and calls count toward the poll.

Validation, with the suites checked out as docs/wasm.md's Conformance says.
After a change to the engine, the interpreter or the decoder:

```sh
go test ./wasm/...
go test -tags quickjs_jit ./wasm/...
GOARCH=386 go vet ./wasm/...
WASM_SPEC_DIR=/tmp/wasm-spec WASM_THREADS_DIR=/tmp/wasm-threads \
  go test ./wasm/internal/spectest ./wasm/internal/wast -count=1 -v
GOARCH=386 WASM_SPEC_DIR=/tmp/wasm-spec WASM_THREADS_DIR=/tmp/wasm-threads \
  go test ./wasm/internal/spectest -count=1 -v
```

Every assertion passes: `TestSpec` logs `spec: 65824 of 65824 assertions
passed` at the pinned commits, and a run that does not is a regression,
never a new expectation. After a change to the JIT, or to anything native
code meets -- frames, calls, polls, memories, traps -- run the spec with every
function compiled at its first call, the differential test, and the
encoders' tests:

```sh
WASM_JIT=eager WASM_SPEC_DIR=/tmp/wasm-spec WASM_THREADS_DIR=/tmp/wasm-threads \
  go test -tags quickjs_jit ./wasm/internal/spectest ./wasm/internal/engine -count=1 -v
WASM_JIT=osr WASM_SPEC_DIR=/tmp/wasm-spec WASM_THREADS_DIR=/tmp/wasm-threads \
  go test -tags quickjs_jit ./wasm/internal/spectest ./wasm/internal/engine -count=1 -v
WASM_SPEC_DIR=/tmp/wasm-spec WASM_THREADS_DIR=/tmp/wasm-threads go test -tags quickjs_jit ./wasm/internal/spectest -run TestJITDifferential -count=1 -v
(cd internal/jit/verify && go test -tags quickjs_jit -run 'TestAMD64|TestARM64' .)
GOOS=darwin GOARCH=arm64 go vet -tags quickjs_jit ./wasm/...
GOOS=linux GOARCH=arm64 go vet -tags quickjs_jit ./wasm/...
```

The eager run logs how many functions were compiled and refused, by
reason; a refusal that was not there before is a regression too. arm64's
backend runs in CI's `wasm-spec` job on `ubuntu-24.04-arm` and `macos-15`;
before that, run it on Linux under QEMU's user-mode emulation -- in WSL,
with the Go there, the package unpacked where `sudo` is not at hand:

```sh
(cd /tmp && apt-get download qemu-user && dpkg-deb -x qemu-user_*.deb /tmp/qemu)
GOOS=linux GOARCH=arm64 go test -c -tags quickjs_jit -o /tmp/spectest.test ./wasm/internal/spectest
WASM_JIT=eager WASM_SPEC_DIR=/tmp/wasm-spec WASM_THREADS_DIR=/tmp/wasm-threads \
  /tmp/qemu/usr/bin/qemu-aarch64 /tmp/spectest.test -test.run 'TestSpec$' -test.v
WASM_SPEC_DIR=/tmp/wasm-spec /tmp/qemu/usr/bin/qemu-aarch64 /tmp/spectest.test -test.run TestJITDifferential -test.v
GOOS=linux GOARCH=arm64 go test -c -tags quickjs_jit -o /tmp/engine.test ./wasm/internal/engine
(cd wasm/internal/engine && WASM_JIT=eager /tmp/qemu/usr/bin/qemu-aarch64 /tmp/engine.test -test.short)
```

After a change to a message, a check or a limit, and to the namespace,
compare with Node 26 as `node` on `PATH`; each test fails on a difference
it does not list with why:

```sh
QUICKJS_COMPARE_NODE_WASM=1 WASM_SPEC_DIR=/tmp/wasm-spec WASM_THREADS_DIR=/tmp/wasm-threads \
  go test -tags quickjs_wasm ./wasm/internal/decoder ./wasm/internal/wast ./wasm/internal/engine ./wasm/wasmjs \
  -run 'TestCompareNode|TestNodeAcceptsCompiledModules|TestRelaxedMatchesNode' -count=1 -v
WASM_SPEC_DIR=/tmp/wasm-spec go test -tags quickjs_wasm ./wasm/wasmjs -run TestWasmSpecJSAPI -count=1 -v
```

The decoder's corpus is 24,437 modules; a change to the decoder runs it
larger too, with `QUICKJS_WASM_MUTATIONS=15000 QUICKJS_WASM_SEED=2`
(120,437 modules, about a minute and a half). `TestHandCases` checks the
hand-written cases' verdicts without Node, from `testdata/hand.golden`,
which the comparison rewrites from Node's verdicts with
`QUICKJS_WASM_UPDATE_GOLDEN=1`. A change to WASI runs wasi-testsuite on Linux,
where all 72 pass (`WASI_TESTSUITE_DIR`, docs/wasm.md).

## Validation

Start with the smallest relevant package while iterating, then run the full
suite before handing off a substantial change:

```sh
go test ./...
git diff --check
```

The long checks run once, on the final code: the full suite with and without
the JIT's tag, test262's modes and the timing across suites. A change to
the register interpreter or its JIT path also runs, on amd64 or arm64, the
suite with `QJS_NONATIVE=1`, which runs the Go handler table; and the 386
build and `TestLengthsPastAnInt32` there, where the Go table alone runs.
While a change
is iterated, test the packages it touches and time only the benchmarks it is
for, at two placements (`compare -k 2 -suite List`, `-micro -suite
bigint64_fnv1a`); `placements build -k N` makes only the placements a `-k N`
compare runs. Before timing a change that touches few functions,
`compilediff native` says which compiles changed, and a benchmark whose code
is the same need not be timed. A branch whose code is final goes to CI before
it is timed, so that the two run at once.

Time a change to package vm with its layout lock regenerated
(`go generate ./internal/vm`), so that it is compared at the base's layout
rather than at wherever it moved the hot code. The placements tool builds as
the lock measures, with `CGO_ENABLED=0` and `-buildvcs=false`, whose data
does not move with a tree's changes; build both sides with the same tool.

For concurrency or shared-cache changes:

```sh
go test -race -count=1 -run TestIntlConcurrentRuntimes .
```

For portability-sensitive changes:

```sh
GOOS=windows GOARCH=amd64 go build ./...
GOOS=windows GOARCH=arm64 go build ./...
GOARCH=386 go build ./...
GOARCH=386 go test . -run TestLengthsPastAnInt32
```

An int is 32 bits on 386 and arm: convert an index, a length or an offset
from a uint32 or an int64 only once it is known to fit.

Go 1.27's loop invariant pass moves an `unsafe.Add` sum out of the branch
that guards it, to the loop's preheader, where a nil base leaves nil+32 in
a pointer slot live across the loop's calls: a collection then throws
"invalid pointer found on stack" (golang/go#82865; once a Go release
fixes it and go.mod's Go has the fix, the check can go). Reach memory past
an object as a field's
address where the code allows it (`arrayExt`); `extAt`, `dataExtAt` and a
BigInt's words are still sums, called only where their object exists
wherever the loop is entered. For a change that adds or moves such
arithmetic, or a loop around it, run the check CI runs, with Go 1.27 (about
ten minutes, the standard library rebuilt):

```sh
go run ./internal/cmd/hoistcheck
```

A test that turns the collector off does it through internal/vm's
collector gate (`collector_test.go`): `holdCollector(t)` holds it off until
the test's cleanups, `defer holdCollectorNow(t)()` for a function's run,
and `paceCollector(t, 1)` runs it at a percent while nothing holds it. The
gate counts its holds -- the first turns the collector off, the last gives
it back the percent the first found -- where each test saving and
restoring the percent on its own could leave it off: of two overlapping
holds the first saved 100, the second -1, the first restored 100 and the
second -1, and every test after ran with no collection, the package's
process past 77 GB under `QJS_JIT_STRESS`. Before it, a cleanup of
`func() { debug.SetGCPercent(debug.SetGCPercent(-1)) }` turned the
collector off again at its end, which kept the crash above out of CI for as
long as it was there. `TestNoTestSetsTheCollectorPercent` (the root
package) fails on any other call of `debug.SetGCPercent` in a test.

How a test picks a mode: it makes its runtimes in it, never sets a
package variable, which every other runtime in the process would see.
`QJS_NONATIVE`, `QJS_NOTYPED`, `QJS_JIT_STRESS`, `QJS_JIT_PADJCC` and
the like are the process's defaults, read once; a runtime's modes and the JIT's switches
are fixed when it is made, from `vm.Config`'s unexported `test`
(`testConfig`, the JIT's `jitTestConfig`). In internal/vm's tests every
runtime is made by `newTestRuntime(t, cfg)`, which gives it what `cfg`
says (`cfg.withNative(on)`, `cfg.withTyped(on)`) over what the test has
set for the rest of it: `nativeForTest`, `typedForTest`, `nativeMarking`,
`nativeCounting`, and `jitTestSwitch` for the JIT's -- `jitMarkingForTest`,
the clobber routines, the hooks (`goCallWork`, `ssaOptimized`, `noInline`,
`codeHook`, ...), mir's options and the cache's clocks. A test's switches
reach its runtimes and its subtests' and no other test's
(`TestTestSwitchesAreTheTests`); `jitTestSwitch` also changes the JIT of
the runtimes the test and its parents made before, which it gives back
what they had when the test ends. The WebAssembly engine's tests do the
same for an instance (`withNative`, `countNativeExits`) and a Code
(`testCode`, which every Code a test makes goes through, and
`codeSwitch`). Elsewhere a switch is an option of what the test makes:
mir's `CompileWith` and
`CompileAMD64With`, a regexp's `compileOpts`, `compiler.Options`'
`TypedProto`, an arena's or an assembler's own fields. Tools
(internal/cmd) set the process's defaults for their runs (`JITCodeHook`,
`JITCompileRepeat`, `JITHoldClocks`, `mir.Timing`, `jit.LayoutSeed`).
`TestNoTestSetsAProcessSwitch` (the root package) fails where a test
assigns a package variable of the module's code outside an `init`; its
allowlist says why for each it still lets a test set.

What still keeps a test from running in parallel is what is the
process's by nature: the collector's percent (the collector gate's,
which `nativeCounting`, `jitCollectorHeldForTest` and the tests that
count allocations or exits hold off: a hold lasts until the last holder
lets go, and no memory-heavy test (`heavy`) runs while one does, nor one
begins while a heavy test runs), the Go handler tables `runReg`'s loop indexes directly
(`regTable`, which the operation-mix tests wrap), the write-barrier flag
and the CPU's features. How many heavy tests run at once, and the
package's memory limit, come from the machine: one heavy test for two
CPUs, no more than its available memory holds, and the limit within
three quarters of that memory (`heavySlotsFor`, `heavyMemoryLimitFor`;
`QUICKJS_VM_HEAVY` sets the count, `QUICKJS_VM_MEMORY` the memory, to
see a smaller machine's sizes). What a parallel test's cleanups hold
lives until the package's tests end -- the testing package keeps a
finished parallel test and its cleanups -- so every runtime they close
stays, less what `ReleaseClosed` lets go of.

So a new test runs in parallel by default. A test, and each of its
subtests whose cases are independent, calls `t.Parallel()` first,
unless it or what it calls touches one of the process's things above, or
counts something the whole process does (allocations, exits, compiles,
collections, the memory meter's walks), or reads time against a
deadline; then a comment on the line before `t.Parallel()` would go --
`// Serial: ` and which of those it touches -- says why it does not, so
that the next review need not find out again. A test changed so that it
no longer touches that thing drops its comment and runs in parallel. A
change that adds tests is reviewed for this as for any other rule here.
`TestTestsRunInParallelOrSaySerial` (the root package) fails for a test,
or a subtest given in place to `t.Run`, that does neither, but for the
tests from before the rule in `testdata/serial_unreviewed.txt`, a list
that only shrinks; and for a test that calls t.Parallel and forces
collections -- `runtime.GC` or `debug.FreeOSMemory`, in it or in a helper
of its package's tests, a host function its script calls as `collect()`
included -- since each is a cycle over the whole process's heap. A test
that needs a sweep's cue rather than a collection gives its runtime one
(`sweepCue`).

Some tests fail when they share the machine with other test processes, and
such a failure says nothing about the change. A failure is load if the test
passes alone at the same commit and at the base, and its message is about
time or about code that is missing, not a wrong answer. There are two
kinds:

- Tests that compare elapsed times or have a deadline:
  `TestJITCompileLinear/time` and the JIT's cancellation tests under
  qemu. Run them as a step of their own (`-run '^Name$' -count=3`), not
  beside other heavy tests.
- Tests that look at the JIT's cache after a run. The time-based flush lets
  code go after about a second of program time without use, which a slow
  build (checkptr, qemu) reaches. The vm tests therefore hold every
  runtime's JIT clocks by default, each its own (`jit_clocks_test.go`). A
  test about aging or flushing sets its runtimes' clocks itself
  (`jitTestSwitch`'s `epochNow`, `flushNow`) or lets a runtime's run
  (`jitRunClocksForTest`), and says why. `QUICKJS_TEST_FAST_CLOCKS=1` runs
  the clocks it lets run fast.

Under qemu, a test that runs its own binary as a child
(`TestStoreRefShades`, `TestRegNativeInDroppedRealm`) fails with
"exec format error", because the child is not started through qemu. Run
its child form directly: set the environment variable that marks the
child, and the `GODEBUG` the parent would give it.

Nor can qemu-user (10.2.1, on amd64) be trusted with native code under
load. Run beside other test processes, the vm suite with the JIT has, at a
base and at its change alike, dereferenced a nil string or met an empty
element in `TestJITRegExpNative`, and made the collector report a pointer
to a free object or a bad pointer in the Go heap. Every such test passed
alone, and 30 runs of the suite on an Apple M5 Max had none of these.
Their cause is not known. A failure that appears only under qemu says
nothing about a change until it reproduces on an arm64 machine. (A wrong
answer of the baseline micro suite's `random_shuffle`, once counted among
them, was the suite's: its runtimes drew Math.random's numbers unseeded,
and the test was compared, about once in a thousand runs on any machine,
where the interpreter's two runs had agreed by chance.)

For Intl changes, also run the exact golden tests:

```sh
go test . -run '^(TestIntlFormats|TestIntlMatchesICU)$' -count=1 -v
```

For changes to dates, zones or Temporal, or a new go-intl, compare with Node
across every locale DateTimeFormat has and every zone Node lists. It needs a
Node with Temporal, runs shards in parallel, one per CPU unless
`QUICKJS_NODE_TEMPORAL_PARALLEL` says otherwise, and takes about ten minutes:

```sh
QUICKJS_COMPARE_NODE_TEMPORAL=1 go test . \
  -run '^TestTemporalMatchesNodeAcrossLocalesAndTimeZones$' -count=1 -timeout=60m -v
```

If `/tmp/test262` is available, run the relevant conformance area. For Intl:

```sh
TEST262_DIR=/tmp/test262 go test ./conformance \
  -run TestConformance -count=1 -timeout 30m -v \
  -args -conformance.dir=intl402 -conformance.max-failures=20
```

For parser, compiler, VM, or built-in changes, use the narrowest applicable
`-conformance.dir` while iterating, then broaden coverage in proportion to the
change. A compiler change runs test262 a second time with
`-conformance.debugger`, every runtime made `WithDebugger`: code compiled for
a debugger has an instruction at each statement no other code has, and must
do exactly what other code does. A passing Go test command is not enough if
its log reports newly introduced conformance failures.

`QJS_JIT_PADJCC=1` has every amd64 compile pad its hot jumps off 32-byte
boundaries, as on the Intel cores with the JCC erratum, whatever the host
(v8bench's `-jitpadjcc`): a change to the amd64 assembler's `Finish`, to
how mir marks its hot code or to what it emits runs the vm tests, test262's
JIT mode under stress and Web Tooling's `-want` runs so too, since no CI
machine pads otherwise. `QJS_JIT_PADJCC=0` has no compile pad, on those
Intel cores too: what the padding is worth there is timed against it
(`placements compare` with a label `tip@QJS_JIT_PADJCC=0`).

`-conformance.jit -conformance.baseline` gives every function baseline
code at its first run, the optimizing tier off: a change to the baseline
tier or to what its code reaches runs test262 so, and internal/vm's
`TestBaseline*` with `QJS_BLSTRESS=3` too, which makes every third owned
instruction a miss into its handler.

`-conformance.jit` (with `-tags quickjs_jit`) runs every test with the JIT
on, and logs per area how many tests ran native code. A run in which no test
runs natively fails, by design: a pass means nothing for code that never
ran. Small areas, such as `language/global-code` or one statement's
directory, rarely run long enough to compile, so give them
`QJS_JIT_STRESS=threshold` (and CI's `threshold,budget=3,deopt=7`), which
compiles at the first call, and say how many tests ran natively.

Performance-sensitive work should compare fresh processes, not just repeated
operations in one warmed process. Report bundle size, first-use latency,
allocations, and peak RSS. Distinguish work moved from package startup to first
feature use.

An optimization follows [docs/optimizing.md](docs/optimizing.md): what it
must show before it lands -- a measured net gain, no test much slower at
every placement, totals as well as minimums -- the order of work, and how
to tell a slower test's cost from where the linker put code and data. Read
it before measuring, not after.

`internal/cmd/v8bench` runs the V8 v7 suite: `-mode fixed` does the same
work on every run, which is what compares two builds (build each to a binary
and alternate them), `-mode compile` is the parser and compiler alone, and
`-mode score` gives the suite's own scores. `-cpuprofile` and `-memprofile`
write profiles.

```sh
go run ./internal/cmd/v8bench -dir /tmp/v8-v7 -fetch -mode fixed -n 5
```

`-bench` picks another suite, fetched the same way into a directory of its
own: `octane`, Octane 2.0 -- the V8 suite's benchmarks revised, and larger
programs: TypeScript, pdf.js, a Game Boy emulator, Box2D, zlib, Mandreel --
and `awfy`, Are We Fast Yet's fourteen benchmarks, written to compare
language implementations alike -- and `ssr`, a shop's page React 18
renders on the server (`internal/v8bench/ssr.js`, React's UMD builds
fetched, pinned by SHA-256): `FirstRender` is a fresh runtime's load and
first render, what a host making a runtime for each request pays, and
`Render` the steady state -- and `fresh`, the same files as code run on a
kept runtime (`internal/v8bench/fresh.go`): a bundle run again as a Program
and evaluated anew, a request's data as a script of literals over code the
runtime keeps, and a small script run thousands of times, each new and as
one Program -- and `webtooling`, V8's Web Tooling Benchmark: Babel,
Prettier, TypeScript, acorn, terser, postcss and twelve more tools, each
once over inputs of its own, code that is warm and seldom hot, which no
other suite measures. Its `cli.js`, a webpack bundle no release
publishes, `go run ./internal/cmd/v8bench/webtooling -dir DIR` builds,
a command of its own so that v8bench links nothing of the build: the
v0.5.3 commit's lockfile installed by `npm ci` of the Node its `.nvmrc`
names (10, downloaded and checked against Node's SHA-256), whose npm
reads that lockfile as written, the bundle then checked against its
pinned SHA-256; it needs git, tar and the network. A run of a benchmark is one call of its tool's function; `-mode
score` runs the suite's own Benchmark.js harness, its runs a second and
geometric mean. The goja and external runners below take `-bench` too; an
external engine runs `Render` alone, and `fresh` needs a runtime kept from
Go. They reach far more of the JIT than the V8 suite does. With
`-jit`, `-jitreport` prints after each benchmark what the
JIT did: what it compiled, by how much each function ran natively, and what
it refused or never tried, with why. The runner gives the JIT the
runtime's default budget, 64 MiB, what an embedder gets; `-jitmem N` sets
another, in MiB. Its earlier 32 MiB was below what Web Tooling's
typescript holds (about 40 MiB), which then flushed and recompiled on
every run.

```sh
go run -tags quickjs_jit ./internal/cmd/v8bench -jit -jitreport -bench awfy -dir /tmp/awfy -fetch -mode fixed -n 1
```

What native code spends its time on, pprof cannot say: its samples there
have no symbol. `-jitcode FILE` writes every function's code as it is
compiled, with what the backend emitted each stretch of it for (a value
and its operation, a block's end, an edge, a cold path, an exit), and
`jitprof`, in the encoder verifier's module, joins it with a CPU
profile: the native samples by operation, by function, and the hottest
functions' instructions, disassembled (`-full` for all of them,
`-listing` for their SSA). It decodes amd64 and arm64; operation marks are
amd64's only. This needs a profile preserving native PCs: Go on darwin/arm64
collapses them to `runtime._ExternalCode`, losing instruction attribution.
Profile runs of ten seconds or more: the profiler takes a hundred samples
a second.

```sh
go run -tags quickjs_jit ./internal/cmd/v8bench -jit -bench awfy -dir /tmp/awfy -suite List -mode fixed -n 40 \
  -jitcode /tmp/list.jsonl -cpuprofile /tmp/list.cpu
(cd internal/jit/verify && go run ./cmd/jitprof -code /tmp/list.jsonl /tmp/list.cpu)
```

What the JIT's compiles cost, `-jitcompile N` says: every compile a run
makes is run N times, each as the program made it, the ones after the
first thrown away, and after each benchmark the runner prints each
phase's time per run of them all -- the SSA's build and optimization,
the backend's analyses, its allocation's uses, liveness, intervals,
hints and scan, the calls' saves and records, the instruction selection
and the encoding (`mir.Times`) -- and what the repeated compiles
allocated. That
is the compiler's own CPU and garbage, apart from the program's; with
`-cpuprofile` or `-memprofile` the profile is mostly the compiler's, and
`pprof -focus=jitRegCompileRepeat` is nothing else.

```sh
go run -tags quickjs_jit ./internal/cmd/v8bench -jit -bench octane -dir /tmp/octane -suite Typescript -mode fixed -n 1 -jitcompile 10
```

A change to the JIT's compile path -- the SSA's build and passes, mir,
the register allocator, the lowering -- is timed so before it lands,
base against change, over Octane's Typescript, Mandreel, zlib, PdfJS and
Gameboy, and a phase more than a tenth slower is a regression however
fast the code it makes runs, unless the project's maintainer accepts it
as the price of what it buys. Nothing else sees it. A suite's time hides
a slower compile behind what the change speeds up: ebe73f44's spill
classes made the allocator's hints phase four to six times as long,
Typescript's compiles 4% and Mandreel's 11% longer, while zlib ran 41%
faster and Octane's total fell. `compilediff native` compares the code a
compile makes, not what it took to make it, and `TestJITCompileLinear` a
compile's growth with a function's size, not a constant factor.

`TestJITCompileWork` (internal/vm/jit_work_test.go, skipped under
`-short`) holds the compiler's work to a record, so that a jump of it
fails in CI without anyone timing it. Its corpus is a function of each of
`TestJITCompileLinear`'s shapes at 400 values (2,000 diamonds), the
heavy compile tests' functions (`TestJITLongCode`'s shorter, of 6,000
statements, and `TestJITManySlots`' of 1,000 locals) and the
micro-benchmarks' asm.js kernels, each compiled on any host from the
same SSA for every CPU of `jitCPUVariants` -- amd64 with SSE2 alone, with
SSE4.1, with AVX, and with AVX and the JCC erratum's padding; arm64
without and with FJCVTZS -- whatever the host has: a test whose work
followed the host's CPU had compiled 4.5 times the statements on arm64
machines with FJCVTZS, and met two quadratic costs there that no other
machine did. Its measures are work, not time: the steps of the hints'
lists as the lowering asks them (`ir.Program`'s `HintSteps`) and as the
VM records them and the element lists, and of the feedback's answers
to the build; the bytes the SSA's build and Optimize allocate, the
values and blocks Optimize leaves and the steps of its holder sets
(`ssa.Func`'s `HolderSteps`); and each backend phase's steps
(`mir.Times`' Steps, the loops whose length is not the item's own) and
bytes, with the collector off. A count of steps,
values or blocks must be within 10% of the record either way, and one of
bytes no more than 25% above it, in the build the record is made in: one
with the verifier's tag, the race detector or checkptr's `-gcflags`
allocates as it goes, and holds the steps alone. A change that means to move them writes
the record anew, internal/vm/testdata/jit_work.txt, and says why in its
message:

```sh
QUICKJS_JIT_WORK=update go test -tags quickjs_jit ./internal/vm -run '^TestJITCompileWork$'
```

With the spill classes made for every component at the hints, as
ebe73f44 made them, it fails: the hints' bytes 1.4 times the record's,
and steps where the record has none. A phase whose loops count no steps
shows its growth only in its bytes; a loop that may grow faster than its
item counts its steps (`core.steps`).

`-mode micro` runs QuickJS's micro-benchmarks, `internal/v8bench/microbench.js`
(QuickJS's `tests/microbench.js`, kept as it is there), and ours beside it,
`microbench_extra.js`, of what it has none of -- generators, async
functions, try statements, iterators, using declarations, closures
made and called anew, arguments a callee reads in a loop, its rest
parameter's array and a strict arguments object, a function capturing ten
locals that makes its closure on one call in eight, closures of seven
captured locals kept until their pools run out, calls in tail position,
method calls with a frame
and without, loops of a few simple instructions, which time the register
interpreter's dispatch (the Go table's with `QJS_NONATIVE=1`), private class members, Math.random, the in operator, a delete of an object's last property,
object and array spread, object rest, computed keys and spread calls,
Array.prototype.forEach, reduce, map, filter and some, and their callbacks
varied -- made once or anew, a function expression or an arrow, reading
this, writing what they captured, called by a loop of the script's own --
a closure's appends to a string it captures and what growing one in place
does worst -- reads between them, reads that keep the string, a few to a new
binding -- a template's render into a local, with escaping and numbers, for-in
loops the last cursor cannot serve, arrays past 16,384 elements, a typed
array's callback methods and its element reads and writes over every element
type, reads whose sites meet two element types, a DataView's getters and setters, Map's and Set's forEach,
String.prototype.indexOf and Array.prototype.indexOf, String's methods that
run no script -- at, codePointAt, toUpperCase, trim, startsWith, padStart,
repeat, slice, concat, String.fromCodePoint -- Math.imul, clz32, pow, atan2
and hypot, a template and a chain of calls joined, BigInts' division,
shifts, hashing, comparisons, powers, modular exponentiation, digits of
pi and decimal strings, regular expressions as programs use them --
validating, tokenizing with a global and a sticky pattern, replacing by a
template and by a function, splitting, matching every number, named
groups, the u and i flags, a subject made just before, objects a loop
carries from turn to turn and what keeping them out of the heap may cost --
functions run once, loops left early or on most turns -- JSON.parse and
JSON.stringify, over records, numbers, strings, dictionaries, layouts
that vary, with a reviver, a replacer and toJSON --
arrays made at each turn and an array given, read and written in one
loop, and an Array's elements at constant indexes stored at others --
written as
its tests are: each test is given
the same work every run -- what QuickJS takes about 150 ms for, the work
the comparison with QuickJS in docs/benchmarks.md is made with -- `-n`
times, and the fastest time of one operation is printed. It needs no
`-dir`; `-suite` names tests by the start of their names. Every runner
below has it, so the four engines run the same driver.

```sh
go run ./internal/cmd/v8bench -mode micro -n 1 -suite empty_loop,func_call
```

To compare two builds, use `internal/cmd/v8bench/placements`: one build of
each side compares where the linker put package vm's hot code as much as
the code. `build` makes eight builds of the working tree, each placing
`callObject`, the JIT's leaf calls, `runReg`, `rhCallW`, `nativeDrive`
and the assembly -- the native handlers and the JIT's leaf stubs --
differently in a balanced design, and checks every one with `go tool
nm`; `-tags quickjs_jit` builds them with the JIT. `compare` runs two
labels' placements in turn and reports each side's mean: of a benchmark
under a second, its steady time a run, the runs that warm it up left out;
of a longer one, its one run, unless `-steady` runs it again too and adds
each benchmark's one run, first+steady, beside (docs/optimizing.md,
"Builds and the machine"). Build both sides in
the same checkout, and leave the machine idle while they run. On
windows/amd64 `build` clears DYNAMICBASE in each build's PE header and
checks it loads at its image base, and `compare` runs each process from a
fresh copy of its build (`-fixedbase`, `-freshcopy`, on by default there,
as in the matrix): Windows otherwise loads each file where it chooses, in
steps of 64 KB the layout lock does not hold, and two copies of one build
have timed a micro-benchmark 26 and 46 ns (docs/optimizing.md, "Builds and
the machine").

```sh
git checkout base   && go run ./internal/cmd/v8bench/placements build -label base
git checkout change && go run ./internal/cmd/v8bench/placements build -label change
go run ./internal/cmd/v8bench/placements compare -dir /tmp/v8-v7 base change
```

`-v` prints each placement's figure: a change that is slower at some
placements and level at the others is placement, not the change.

`-parallel` runs both labels at once, each on a group of CPUs of its own
-- the fastest cores', a level 3 cache's, one NUMA node's, found by
`-cpus auto` or given as `-cpus "0-5;6-11"` -- the groups swapped from one
run to the next, and `-k 4` takes four of the eight placements. Screen a
change so, in minutes, and confirm a batch of them with the eight before
pushing; compare a label with itself in parallel first on a machine new to
it, to see that its groups measure alike.

```sh
go run ./internal/cmd/v8bench/placements compare -parallel -k 4 -bench octane -dir /tmp/octane base change
```

`-micro` compares the micro-benchmarks the same way, in parallel too:
each placement's binary in micro mode, each test's best round, and beside
each test at how many placements the second label is more than 2% slower,
then the tests 3% or more slower at every placement. A micro-benchmark
moves with code placement more than a suite does; one slower at some
placements and level at others is placement.

With `-jit`, of builds made with `-tags quickjs_jit`, each placement also moves the JIT's code: where its first
code goes in its arena (`V8BENCH_JITPAD`), where its later chunks and
functions go (`V8BENCH_JITSEED`), both by whole 64-byte lines, and how far
into its line each function's code starts (`V8BENCH_JITLINE`, 0 to 56 bytes
by 8, `-k 4`'s 0, 16, 32 and 48), which moves its loops, which the backend
starts at a line, and its branches within their lines and 32-byte fetch
windows. Each is 0, and production code unchanged, outside the tool. A JIT
change that moves code within its lines is judged over those offsets: one
slower at offset 0 alone, where every placement had put each loop, is
placement. `-jitbackground` runs the code the way `qjs --jit` does where
GOMAXPROCS is more than 1, its compiles in the background (whatever
GOMAXPROCS is: `WithJITBackground(true)`); without it the runners compile
on the spot, as every figure taken with `-jit` was. A change to how a
compile is asked for is compared both ways.

```sh
go run ./internal/cmd/v8bench/placements compare -parallel -k 4 -micro base change
```

`internal/cmd/v8bench/goja` runs the same suite the same way on goja, for
comparing the two engines. It is a module of its own, run from its
directory, so that go-quickjs never depends on goja; `TestNoGojaDependency`
fails if goja reaches go-quickjs's `go.mod` or `go.sum`.

```sh
(cd internal/cmd/v8bench/goja && go run . -dir /tmp/v8-v7 -mode fixed -n 5)
```

`internal/cmd/v8bench/external` runs it on an engine that is a program of
its own -- QuickJS's `qjs`, or `node` -- from a driver script that does the
same work, and reports the same times without the allocations Go counts.

```sh
go run ./internal/cmd/v8bench/external -engine qjs -cmd /path/to/qjs -dir /tmp/v8-v7 -mode fixed -n 5
```

`-arg` passes the program an argument of its own, once for each:
`-engine node -arg --jitless` runs Node with its JIT compilers off.

`internal/cmd/v8bench/matrix` makes the tables comparing the engines --
go-quickjs without and with the JIT, QuickJS, Node without and with its
JIT, goja -- from every runner above, built from the checkout: the V8
suite, Octane and Are We Fast Yet as milliseconds for the fixed work, each
the median of three fresh-process runs, with go-quickjs's time over
QuickJS's; the V8 suite's own scores; the micro-benchmarks' largest gaps.
Where the OS gives a process CPUs of its own it runs two at once, on groups
as `placements -parallel` finds them (`-parallel=false` one at a time).
It keeps every run's output, what the machine and the engines were, and
the tables, which `-report DIR` prints again without running anything.
Use it rather than a script of one's own.

```sh
go run ./internal/cmd/v8bench/matrix -qjs /path/to/qjs -v8 /tmp/v8-v7 -octane /tmp/octane -awfy /tmp/awfy -fetch
```

Each Go runner ends with the live heap after a collection, with the runtime
still alive: one that grows with `-n` is a leak.

The fixed mode prints, beside each benchmark's time, the CPU time the
process spent on it (`cpu`), the collector's on other threads included,
and the external runner its engine's whole: on a machine with cores to
spare the time does not show what collecting costs, which an embedder
running a runtime on each core pays. A change that moves what is
allocated is compared by both, and at `GOMAXPROCS=1` too: there the
collector shares the thread, a cycle marks eight times as long, and the
script runs under the write barrier for much of it. An item worth 3.7% of a
render on 32 cores was worth 10.5% at one thread, and a literal the JIT made
in 39 ns took 95, slower than the interpreter's 69, which no run with cores
to spare showed. QuickJS has no helper threads, so one thread is the fair
comparison with it.

`internal/cmd/disasm` prints the bytecode a script or module compiles to,
each function's register code under the source lines it comes from;
`-func` picks functions by name, and `-jit` says whether the JIT lowers
each function. Look there
first when a micro-benchmark moves: it shows which instructions a loop
runs as.

```sh
go run ./internal/cmd/disasm -func global_read bench.js
```

`internal/cmd/regcount` counts, over directories of code, the register
code's patterns the fused instructions take and those they leave -- a
step before a compare-and-branch, `x * k`, `(x ± y) | 0` -- the evidence
an operation's value is spent on; `internal/cmd/regrefusals` counts the
register backend's refusals by reason.

`internal/cmd/compilediff` compares what the front end makes at two
revisions, for every `.js` file of the directories it is given, as a script,
strict, a module, for a debugger, with Node's quirks and as an eval's code:
every field of every function, its constants, its register code an
instruction a line with each instruction's position, the line table's
answers, and a rejected program's exact error. `-mutants N` adds N mutations
of each file. `-reg` compares the register code alone, each operand as what
it names -- a name, a constant, a site by its kind and name -- so that a
change that numbers a function's tables anew compares by its code
(`-nopos` without positions, `-noleaf` without leaf kinds). It prints the first difference by file, mode,
function and line. The same output means a change to the lexer, the parser or
the compiler changes nothing a program that compiles does, nor what the JIT is
given, so it needs only what the comparison cannot see, not all of the above:
the packages' tests and a plain test262 run for programs that must be rejected
and that its directories do not have, and the race detector for what is made
lazily, as the line table is. It says nothing of concurrency, of what the
output keeps alive, or of time.

```sh
go run ./internal/cmd/compilediff -base origin/main -mutants 8 /tmp/octane /tmp/test262/test
```

`compilediff native` does the same for the JIT, over two builds' runs of a
suite with `-jitheld`, which makes a program's compiles the same from one
build to the next: it holds the clocks the JIT's cache ages code by and turns
the collector off, and without it some 20 of 1,300 compiles differ between two
runs of one build. The collector off, a heap grows without bound -- Octane's
Game Boy to 6.75 GB, 159 MB of it live -- so it runs at a memory limit of 3
GiB, where the collector does run, unless `GOMEMLIMIT` gives one; two runs of
one build still make the same compiles. Each compile's code is compared but for addresses, with
its marks, SSA listing, spills and the descriptions of its calls and exits;
and what arm64's backend makes of each compile, on any machine, not run. The
same code means a change to the JIT's compile path changes nothing a program
does with the JIT, so it needs that package's tests and test262's JIT mode, not
the benchmarks; it says nothing of what the compile keeps alive, or of
compiling in the background. Math.random is seeded anew for each run and a
program's clock is the machine's, so a program they steer -- Octane's Crypto
and Typescript, the micro-benchmarks -- need `native -any`, which compares
function by function in no order, and a control of the base against itself.

```sh
go build -tags quickjs_jit -o /tmp/base ./internal/cmd/v8bench    # at the base
go build -tags quickjs_jit -o /tmp/change ./internal/cmd/v8bench  # at the change
/tmp/base -jit -jitheld -jitcode /tmp/base.jsonl -bench awfy -dir /tmp/awfy -mode fixed -n 1
/tmp/change -jit -jitheld -jitcode /tmp/change.jsonl -bench awfy -dir /tmp/awfy -mode fixed -n 1
go run ./internal/cmd/compilediff native /tmp/base.jsonl /tmp/change.jsonl
```

A change that keeps memory longer shows in neither: compare the conformance
run's peak memory as well, which is how a cache that outlived its objects was
caught.

A change to the JIT or the tiering compares what the JIT did, not only how
fast it ran: before it is timed, and again at its integration, it runs
`-jitreport` over every suite -- the V8 suite, Octane, Are We Fast Yet, the
micro-benchmarks and ssr, each benchmark in a process of its own -- at the
base and at the change, and accounts for each difference: a function compiled
at the base and refused or never compiled at the change, a kind of call of Go
from native code that grew more than twofold, more runs finished in the
interpreter or entries judged slow, and the compiles, deoptimizations and
invalidations by reason. Each is explained as the change's design or treated
as a regression.
`go run ./internal/cmd/v8bench/jitdiff -base REV -tip REV -out DIR` makes the
runs and lists each difference. Its timing covers every suite its code can
reach, Are We Fast Yet included. A change that made every function wait on its
own budget, while a derived class's constructor never spent its own, turned
each construction from native code into a call of Go -- 6 such calls in Are We
Fast Yet's Json became 276,526 -- and was timed on the V8 suite and Octane
alone: Are We Fast Yet ran 36% slower with the JIT, which `-jitreport` showed
plainly and nobody read.

A change to the JIT, the baseline tier or the native handlers runs V8's
Web Tooling Benchmark to its end before it lands: its 18 tools in 20
processes with both tiers and 20 with the optimizing tier alone, each
tool's result in each run equal to the interpreter's. `-hashes` writes
each run's result hash, a line a tool; `-want` fails a process whose
tool answered otherwise than that file says. A wrong answer may not throw:
a stack top a native tail call left stale had Prepack fail its own
invariant, and only after Babel's run in the same process. Two runs of
the interpreter give the reference, and must agree with each other.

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

## Releases

Every release is named the same way, in go-quickjs and in go-intl alike:

| | Form | Example |
|---|---|---|
| Tag | `vX.Y.Z`, annotated | `v0.9.1` |
| Tag message | `<module> vX.Y.Z` | `go-quickjs v0.9.1` |
| GitHub release title | `<module> vX.Y.Z` | `go-quickjs v0.9.1` |

`<module>` is the repository's name: `go-quickjs` or `go-intl`. Nothing else
goes in a title, such as a date, a codename or a summary; what a release
contains belongs in its notes.

```sh
git tag -a v0.9.1 -m "go-quickjs v0.9.1"
git push origin v0.9.1
gh release create v0.9.1 --repo go-quickjs/go-quickjs --verify-tag \
  --title "go-quickjs v0.9.1" --notes-file notes.md
```

Versions follow semantic versioning. Before 1.0, a new exported identifier or
a change in behavior bumps the minor version, and a release with only fixes
bumps the patch.

A go-quickjs release requires a tagged go-intl, never a pseudo-version: tag
and release go-intl first, then take it with `go get` and `go mod tidy`.

Before tagging, run the full suite and the checks in [Validation](#validation)
that apply to what changed since the last release. After publishing, confirm
that `proxy.golang.org` serves the new version.
