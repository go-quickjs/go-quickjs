# Optimizing go-quickjs

This is how an optimization is measured, judged and landed. It is written
from the object-layout work that made an `Object` 56 bytes to 32: the
first version kept 20% fewer bytes and was faster on every suite, yet
took four rounds to land, because a dozen micro-benchmarks were 5 to 30%
slower than main. Most of those regressions were not in the code the
change was about. They came from the inliner, from where the linker put
code and data, from the Go runtime, and from the JIT's feedback meeting a
new kind of object. Each rule below is one of them, written down so that
the next change finds it in hours, not days.

[tools.md](tools.md) describes the tools, and AGENTS.md's Validation
section which a change must run. This document says when to use which
and what their results mean.

## What a change must show

- **A net gain, measured.** Suites, the micro-benchmarks' geometric mean,
  bytes and allocations, and CPU time with the collector's included. A
  change that is merely no slower does not land: it costs code, review
  and future layout noise for nothing. If the gain is eaten by the
  change's own cost -- a JIT pass's compile time, say, which
  `v8bench -jitcompile N` measures by phase -- make that cost smaller
  before deciding the idea does not pay.
- **No large regression anywhere.** A geometric mean that improves does
  not pay for one pattern that got 15% slower: a program that is all that
  pattern sees only the 15%. A test 3% or more slower at every placement,
  plain or with the JIT, is a regression until its cause is fixed or
  proven not to be the change (see "Proving a cause" below), or the
  maintainer accepts it.
- **Totals as well as minimums.** The micro mode reports the fastest run
  of each test. `prop_in` with the JIT looked 1.1x main's by its fastest
  run and was 5.5x by its total: most runs left native code every
  iteration, and one reached the good code. A test whose minimum is level
  and whose total is not has a warm-up or deoptimization problem.
- **The same answers.** test262 plain and with `-conformance.jit` under
  JIT stress, and a regression test for each mechanism the change adds or
  fixes. The tests that pin a mechanism -- a count of shapes after 40,000
  iterations, a count of Go calls, a function compiled within so many
  runs -- are what keep the next change from breaking it silently.

## Order of work

1. **Write the benchmarks first.** For the pattern the change targets and
   for the ones it may hurt. The object-layout change was judged at first
   by the suites, which have few objects on fresh prototypes; the eight
   micro-benchmarks written for it afterwards (`object_create_fresh`,
   `class_factory`, `scope_chain`, ...) showed it 1.3 to 1.6x main's on
   exactly that.
2. **Profile both sides before guessing.** A merged CPU profile of the
   base and the change, diffed; for native code, `jitprof` over
   `-jitcode`. Most wrong turns in this work were hypotheses made before
   a profile.
3. **Screen fast.** One build a side, only the tests the change touches,
   `-n 3`. It tells the direction, not the verdict: a single build swings
   5 to 25% from code placement alone.
4. **Judge over placements.** `placements compare -parallel -k 4 -micro`,
   plain and `-jit`, then the suites the same way. The final figures
   before a batch lands are four placements too, `-parallel -cpus auto
   -k 4`, with Web Tooling one label at a time.
5. **Fix, then measure only what the fix touches.** A full run after
   every fix costs hours; a full run at the end of a round is enough.

## Reading a slower test

Go down this list in order. After the layout lock, the first five are
about the code, the rest about where it and its data are.

- **Is the layout lock current?** A change compared without its pads
  regenerated (`go generate ./internal/vm`, see "The layout lock" below)
  is compared at wherever it moved the hot code. With the lock current,
  what is left of the list below is what the lock does not pin.
- **Is it the code?** The profile says where the extra time is. If every
  function of the test got uniformly slower, suspect placement; if one
  did, read it.
- **Inlining.** Go inlines a function of cost 80 or less. A change that
  grows a small function past it, or grows what it inlines, turns a few
  instructions into a call in every caller. No test fails, and the
  benchmarks show it as a few per cent scattered across unrelated tests.
  Moving the prototype into the shape made `Object.proto` bigger, and
  `plainArray`, `chainHasProxy`, `protoValue` and `ctorRoot` went over;
  the side fields moving after the object did it to `arrayLike.dense`
  (array_reduce up to 1.5x main's). `TestIntendedInlining` guards the hot
  helpers; add what a new hot path relies on. To see what a change lost,
  diff the sorted `can inline` lines of `-gcflags=<pkg>=-m` between the
  two builds. Keep a growth path (the call that grows a table) out of an
  inlined fast path: split it into an out-of-line "make room" and an
  inlined store.
- **A hot path's rare calls and its place.** Neither shows in a count
  of instructions or at any placement; the share of macro-ops from the
  legacy decoder rather than the op cache shows both. On a Ryzen 9
  9950X3D2 the decoder kept up to some 250 to 300 macro-ops per 1,000
  instructions, and past that each cost time. Count it on both sides
  before calling a gap with level instructions a placement's. Two
  things raised it, each alone part of the way:
  - *A rare case's call inline.* Values the call needs kept are spilled
    where the compiler finds room, which may be ahead of the rare case's
    test and so on every pass, and the caller's frame holds spill space
    for its largest callee's register arguments, so a call of ten or
    eleven words grows a frame whose other callees take six, moving
    every stack slot. A rare call goes in a function of its own, with
    few arguments, marked `//go:noinline`, out of the hot function's
    body.
  - *A hot function left free between anchors.* The placements shift
    whole groups of code, so a function between two anchors that a
    change moves against the anchored functions it runs with keeps its
    new offset at every placement. A hot path's functions are anchored
    together.

  `json_stringify_unique` has no index keys; its macro-ops from the
  decoder per 1,000 instructions (two counts each) and cycles per 1,000:

  | Build | Decoder | Cycles |
  |---|---|---|
  | `00630fc4d`, before the index keys' record | 28 | 319 |
  | `842e9288d`, the record's cases inline in `jsonLayoutOf` and `writeLayout`, pads made again | 255, 258 | 331 |
  | the same, `jsonLayoutOf`'s case out of line | 211, 220 | |
  | the same, `writeLayout`'s case out of line | 251, 261 | |
  | the same, `writeLayout` alone moved 384 bytes, no instruction changed | 200, 204 | 337 |
  | the same, both cases out of line, which moves `writeLayout` those 384 bytes | 34, 35 | 335 |
  | `ecef0aad7`, a third case grown in `writeLayout` | 343, 347 | 355-358 |
  | the same, both cases out of line | 247, 243 | 335-342 |
  | the same, and `writeLayout` 256 bytes on, where JW first held it | 32, 31 | 335-337 |

  The out-of-line cases' frames are what the change shows: `jsonLayoutOf`
  ran 32 instructions a call with its case inline and 26 without, and
  `writeLayout`'s frame was 0x118, then 0x120, against 0x100. To find
  such a function, trace the test's run (qemu's exec log) and compare,
  per hot function, its frame (`SUBQ $n, SP`), its executed 64-byte lines
  and its offset modulo 4 KB on both sides.

  An offset that suits one core may not suit another. The Ryzen 9's
  best place for `writeLayout` above doubled the L2 corrections of a
  Ryzen 5 3600's branch target buffer in the stringify tests (4.9 to
  10.7 per 1,000 instructions in `json_stringify_unique`) and made them
  3.5 to 5.1% slower there with the JIT, so JW holds it 416 bytes
  before, at 59758bb37's offset; `(*jsonEncoder).apply`, which they run
  for every value, 64 bytes off its own cost them 1.2 to 9.0% more, and
  AP holds it. An anchor's offset is chosen on the Ryzen 5 3600, the
  reference, and counted on the other cores.
- **The branch target buffer's corrections.** Where the instructions and
  the decoder's share are level and the cycles are not, compare these next,
  the first and the second level's, per 1,000 instructions. Corrections
  that rose with no function at another offset in its page point at the
  distance between packages, which the layout lock does not hold ("What the
  lock does not hold", below).
- **A profile's split by function.** A loop that runs the same instructions
  each turn falls into step with a sampling period of a constant count: the
  samples come back to the same few places, and `perf`'s shares are of
  those. In `using_scope`, of some 1,200 instructions a turn, one function
  had from 6 to 14% of the samples by the period alone, and another from 6
  to 34%, IBS's precise ones as the others. The totals are sound. A split
  is only a pointer: take it over many periods, and prove what it says by
  taking the code out and counting the instructions (`perf stat`), with
  Go's collector off (`GOGC=off`) where the two sides allocate
  differently. `internal/cmd/stepcount` gives an exact split, by stepping a
  few turns under gdb: of instructions, not of time (docs/tools.md,
  "Reading the compiled code").
- **The hot functions.** `hotdiff` and `go tool nm` on the register
  interpreter's hot set: the loop, `runReg`; the calls, `rhCallW`,
  `regEnterW`, `regCallSlow`, `regRunFD` and `callObject`; the native
  dispatcher's Go side, `nativeRun`, `nativeLoop`, `nativeDrive` and
  `nativeCallbackRun`; and its assembly,
  `nativeEnter`, `nativeCallH`, `nativeStoreRef` and the handler blocks
  (`regNativeHandlers`, `regNativeFeedbackHandlers`). Their sizes and
  addresses must match the base. A displacement that changes in an
  instruction of the same length is fine. A call that appears where code was inlined is not: `runFD` called
  `newObject` once `newObject` stopped inlining, and every instruction
  after the call moved.
- **Representation checks.** When a change moves a fact into the shape,
  a guard on the shape implies it. Code that still loads and compares it
  does work for nothing: native code loaded each holder's prototype after
  checking holders' shapes, three dependent loads and a branch a holder,
  where the VM's own cache checked shapes alone.
- **The JIT's feedback.** A new kind of object meets every cache-fill
  path. One that counts a fill but remembers nothing makes the JIT treat
  the site as unfed and deoptimize at each run. A Go fallback from native
  code that does less than the interpreter's slow path leaves the object
  where native code's probe never matches. A heuristic that guesses a
  usage pattern must recognize the opposite pattern early: one that
  treated each class's first object as a singleton reset RayTrace's
  tier-up budgets and compiled 12 functions in its first run where main
  compiled 20. `-jitreport`, Go-call counts (`jitCountGoCalls`), the SSA
  listing's exits and the warm-up trace find these.
- **The Go runtime.** Smaller objects change size classes and how many
  share a span. The runtime's list of a span's weak pointers is walked
  from the start for each one added, so many weak pointers to small
  objects, made in increasing address order, cost far more than to
  larger objects handed out highest address first.
- **The closure block.** Package vm's closures are laid out after all its
  functions, as one block, and the placements move that block whole: they
  never vary the distance between two closures. A test whose hot code is
  a closure late in the block is slower or faster at every placement
  because of what other closures did. `Math.clz32` was 1.22 to 1.31x
  main's for that reason; as a named function it is 0.92x. Hot code goes
  in named functions, where the placements vary it.
- **Alignment within a placement group.** The placements shift six groups
  of code by multiples of 32 bytes, starting at `callObject`, `jitLeafGo`,
  `runReg`, `rhCallW`, `nativeDrive` and the assembly after the closures,
  each at 0 and at 32 mod 64 in half of the eight (the placements tool's
  package documentation has the design), so a function that a change moved
  by an odd multiple of 32 relative to its group has its 64-byte
  alignment flipped at every placement. Compare the test's hot functions'
  addresses mod 64 on both sides before calling it a cost.
- **The handlers' layout.** The register interpreter's loop has no
  cases to move: its Go handlers are functions laid out one after
  another, and the native handlers a block in `handlerOps`' order. The
  placements move the block whole, after the closures, and do not vary
  the layout inside it; a handler added, or one that grows, moves those
  after it in its file or the block, which is why new ones are appended
  (docs/register-interpreter.md, "Code layout"). A loop of few handlers that
  is slower on Zen 2 at both placements, with level instructions, may have
  more of them in one set of the op cache than it holds: count it with
  `opcache` ("The order of the native handlers").
- **Native code's layout inside a function.** Moving a whole native
  function by lines changes little; moving code within its lines, or
  changing distances inside it, does. The JIT's placements move code by
  whole lines (`JITPAD`, seeds) and start each function's code at an
  offset into its line (`V8BENCH_JITLINE`, 0 to 56 bytes by 8), which
  moves its loops -- each at a line's start within its function -- and
  branches within their lines and 32-byte fetch windows: a test slower at
  some of those offsets and faster at others is placement, judged by its
  mean over them. A change that makes a function's native code longer
  moves its blocks against each other, which no offset varies. To tell
  that from a cost, perturb the other side's code -- a few bytes inside the
  function -- and see whether it moves to the same figure: main with one
  `xorpd` before each `cvtsi2sd` went from 7.65 to 8.6 ns on
  `typed_u8c_forEach`, the branch's 8.4.
- **Package data.** A new package variable, or one moved from initialized
  data to bss by being built by a function, moves the Go runtime's hot
  variables (`runtime.writeBarrier`, `gcController`) within their cache
  lines: 1 to 2% on allocation-heavy tests. Compare their addresses mod 64,
  then diff the data and bss symbols in address order to see where the
  offset changes. Prefer literals to initializer functions, and fold a
  new `sync.Once` into an existing one. The placements give the data a
  phase of 0 or 32 bytes, so that each label's builds take both.
- **Read-only data.** The type descriptors `mallocgc` reads on every
  allocation live in rodata, which no placement varies yet. Two builds
  with identical code and type descriptors 32 bytes apart took 211 and
  192 ms on `string_template`. When identical instructions run at
  different speeds, diff the rodata symbols' starts.
- **A degraded base.** A test faster on the base in a full run than when
  run alone hints at a cache or budget filling up on the base and
  switching it into a cheaper, worse mode; the change that never fills it
  then looks slower there for being right.

## Proving a cause

"It is layout" is a claim like any other and needs evidence:

- **A pad-only proof.** Pad the change's build so that the code the test
  runs sits at the base's addresses again, without changing an
  instruction, and show the test goes level. Or the reverse: pad the base
  to the change's addresses and show it goes slower.
- **Ranges, not single points.** "It moved between 78.7 and 86 ns across
  pads" proves nothing when the base's range is 73 to 78.5: the change is
  above the base at every pad.
- **Collector pacing** needs collector numbers: GC counts and cycle times
  per test from `GODEBUG=gctrace=1`, on both sides.
- **Data placement** needs the data's addresses on both sides and a build
  that restores them.
- **When nothing moves a gap**, list what was ruled out, with numbers, and
  say so. It is not layout until an experiment makes it level.

## The layout lock

Most of the "slower at every placement" findings above were where the
linker put code and data, not the code. The layout lock takes that out of
a comparison: generated padding, dead code and data, puts package vm's hot
code at fixed addresses modulo 4 KB (the op cache's sets) and the Go
runtime's hot variables at fixed offsets in their cache lines, whatever a
change does around them. `internal/vm/layoutlock.txt` names each anchor
and its target for each configuration -- windows/amd64 and linux/amd64,
plain, with the JIT, with the WebAssembly engine and with both, for the
toolchain the targets were recorded with -- and `internal/cmd/layoutpad`,
which `go generate ./internal/vm` runs,
builds `internal/cmd/v8bench` as the targets were recorded and sizes the
pads until every anchor is at its target. It solves the configurations at
once, each with its own builds (`-j`, by default as many as the free
memory holds at 2 GB a build), and writes the same files as it does one
after another (`-j 1`): a configuration's builds read its own constants
alone. `TestLayoutLock` fails when one has drifted.

The present targets were recorded from the tree as the stack interpreter
and the tree tier were removed, where the code was then, not chosen by
measurement: the timing of the register interpreter across placements
decides them, and a target it shows to be a bad one is recorded anew.

What it pins, and how. Each lever is a constant of
`layoutpad_GOOS_GOARCH.go`, `layoutpad_jit_GOOS_GOARCH.go`,
`layoutpad_wasm_GOOS_GOARCH.go` or `layoutpad_jit_wasm_GOOS_GOARCH.go`; every pad is
byte stores, 7 bytes of code each, so that it fills any whole number of
32-byte slots.

| Lever | The pad | Moves | Pins |
|---|---|---|---|
| A I E T JP C D F L B J JL N P | `layoutPadX`, a function in a file sorted where the gap opens | every function after it in file order, then the closures and the generics | `joinSize` (the built-ins), `bigParts` (`bigint.go`, the BigInts' arithmetic), `firstElem` (`builtins*.go`), the JSON encoder's `encode` (`builtins_json.go`, T), JSON.parse's parser, `parseJSON` (`builtins_json_parse.go`, JP), `asciiCaseMemo` (`callsite.go` and `casetables.go`), `descriptorObject` (`define.go` on), `iterResult` (`generator.go`), `add` (`vm.go`'s arithmetic, `arith`), `callObject` (with `callDirect` and `runFD` after it), with the JIT the calls of Go, `jitGoDirect` (J), and the leaf calls, `jitLeafGo` (JL, `jit_leafgo.go`), `nativeRun` (`native_run.go`: `nativeApply`, `nativeNew`, `nativeBuiltin`), and `regCall` (P: the register calls' entries, `regCallSlow` and `regRunFD`) |
| BM TA CB JB JU JG JN JS VT VA PR SH | the same, positions the hot-function rule (below) asked for | every function after it to the next position | a Map's and a Set's lookups, `(*jsMap).find` (`builtins_map.go`, BM), a typed array's element reads, `(*typedArrayData).getElem` (`builtins_typedarray.go`, TA), the array methods' calls of their callbacks, `(*regCallback).call` (`callback.go`, CB), with the JIT its BigInt leaves, `jitBigLeafMake` (`jit_bigint.go` on, JB), a string builder's appends, `jitAppend` (`jit_builder.go`, JU), native code's calls of Go by their stubs, `jitAppendGo` (`jit_gostub.go`, JG), native code's entries and its framed calls of Go, `jitRegWhole` and `jitRegGoCall` (`jit_native.go`, JN), and its calls of host functions, `jitHostCall` (`jit_ssa.go`, JS), the register handlers in Go, `rsAdd` (`reg_table.go`, VT), a value's tests and accessors where they are not inlined (`value.go`, VA), a property's read, `getProp` (`vm_property.go`, PR), and a shape's root, `rootFor` (`vm_shape.go`, SH) |
| AP | `layoutPadAP`, the same, before `builtins_json_ap.go`, a file of its own for its place | every function after it to JE | JSON.stringify's toJSON and replacer step, `(*jsonEncoder).apply`, at 59758bb37's offsets: in `builtins_json.go` it lay between T's pad and `encode`, where no pad could set it, 64 bytes off them, and `json_stringify_deep`, `_unique` and `_instances` were 2.7 to 9.0% slower with the JIT on a Ryzen 5 3600 |
| JE JO | `layoutPadX`, the same, after a JSON function that changes grow or shrink | every function after it to the next position | the JSON encoder after `encodeObject`, `(*jsonEncoder).encodeElements` first, with `encodeProps`, `writeKeys` and the layouts after it (`builtins_json_elements.go`, JE), and the parser after `parseValueAt`, `(*jsonParser).parseObject` first, with `parseArray` after it (`builtins_json_parse_object.go`, JO), at `c906a894`'s layout: a first form of KI-89's nesting count, 96 bytes more of `parseValueAt` and 64 less of `encodeObject`, moved the code after them, and a build that moved only that code was 10% slower on `json_stringify_unicode` and 4% on `json_parse_decimals` at every placement |
| HO | `layoutPadHO`, the same, before `hasownleaf.go` | every function after it to IN | Object.prototype.hasOwnProperty, `objectHasOwnProperty`, and its leaf's check after it, `leafHasOwnProperty`, against the native handlers and `iterResult` (F), at an offset chosen on a Ryzen 5 3600: as a closure of `initObjectBuiltins` and a generic's method they were held by nothing, and 192 bytes more in the closure of Function.prototype.bind moved them so that the calls of hasOwnProperty were decoded anew each time, 7 to 10% slower |
| PE | `layoutPadPE`, the same, before `builtins_json_parse_object_e.go`, a file of its own for its place | every function after it to PS | JSON.parse's objects past their layouts and its arrays, `(*jsonParser).parseEntries` first, `parseArray` after it, at `59758bb37`'s offsets against `parseObject` (JO) and `jsonPlainEnd` (PS), which the parse of objects with index keys had moved by up to 1,856 bytes, the code the same: `json_parse_unicode`'s macro-ops from the legacy decoder went from 37 per 1,000 with the JIT to 302 at `ecef0aad7` |
| JW | `layoutPadJW`, the same, before `builtins_json_elements_w.go`, a file of its own for its place | every function after it to JQ | JSON.stringify's writing of an object by its layout's text, `(*jsonEncoder).writeLayout`, `lacksToJSON` before it, against `encode`, `encodeObject` and `jsonLayoutOf`, which T and JE hold, at 59758bb37's offsets, chosen on a Ryzen 5 3600: `writeLayout` 416 bytes on, where a Ryzen 9 9950X3D2's legacy decoder took the fewest of `json_stringify_unique`'s macro-ops, doubled the stringify tests' L2 branch target buffer corrections on the Ryzen 5 3600 and made them 3.5 to 5.1% slower with the JIT (see "A hot path's rare calls and its place" above) |
| PV PS PN AN JQ | `layoutPadX`, the same, before the JSON parser's and encoder's hot functions, each moved to a file of its own for its place | every function after it to the next position | JSON.parse's values, `(*jsonParser).parseValueAt` (`builtins_json_parse_at.go`, PV), its strings, `jsonPlainEnd` first (`builtins_json_parse_str.go`, PS), its numbers, `parseNumber` (`builtins_json_parse_tnum.go`, PN), a key's test against a name, `(*atomTable).names` (`atom_names.go`, AN), and JSON.stringify's quoting, `appendJSONString` first, with `growJSON` and the escapers `jsonEscapeASCII` and `jsonEscapeWide` after it (`builtins_json_escape.go`, JQ), at `59758bb37`'s layout. JSON.parse's object loop, rewritten so that it asks nothing about index keys, moved the parser's functions 64 to 352 bytes, and the index keys' record grew the encoder's layouts and moved its quoting 96, the code of both the same: on a Ryzen 5 3600 at four placements, `json_parse_dict` was 20.5% slower without the JIT and 20.3% with it, `json_stringify_unicode` 25.4% and 27.6%, and `json_stringify_escapes` 9.4% and 5.8%, all within 2% of `59758bb37` with the functions held |
| KO CC BU CN WE | `layoutPadX`, the same, after the JIT's files (`keyo_layoutpad.go`, before `keyorder.go`), before `memory.go` (`mem_layoutpad.go`), and in the files the native dispatcher's Go side and the call path were split into for them (`native_run_b_layoutpad.go` before `native_run_builtin.go`, `native_run_n_layoutpad.go` before `native_run_new.go`, `reg_run_call_e_layoutpad.go` before `reg_run_call_enter.go`) | every function after it to the next position | what follows the JIT's files, `reserveFunctionProtoKeys` first; a string's concatenation, `concat`, past the memory meter's walk of the frames; the native dispatcher's calls of built-ins, `nativeBuiltin`, and its constructions, `nativeNew`; the frames `rhCallW` enters, `regEnterW` and `regLeafRun`: at the offsets of a build without the JIT in every configuration, so that the JIT's files and the code its hooks add before them move none of it (docs/jit-design.md, "The JIT built in and off: parity held by test") |
| AY CS IT PC | `layoutPadX`, the same, before `iterate.go` (`itera_layoutpad.go`) and in the files `native_run_new.go`, `reg_pattern.go` and `vm_leaf_pure.go` were split into for them (`native_run_new_a_layoutpad.go` before `native_run_new_apply.go`, `reg_pattern_s_layoutpad.go` before `reg_pattern_spread.go`, `vm_leaf_pure_a_layoutpad.go` before `vm_leaf_pure_at.go`) | every function after it to the next position | the native dispatcher's applies, `nativeApply` first, with `regNextFrameClear` after it (AY); a spread call's entry, `regCallSpread` (CS); the iteration of a for-in, a for-of and a spread, `newForInObject` first, with `plainDenseElems`, `usesIntrinsicArrayIterator` and `intrinsicSlot` (IT); and a pure body's evaluation, `pureCallAt` (PC); at `ec17301e8`'s offsets without the JIT, which the builds with it take. Code grown before them in the round -- `nativeSuper` by 704 bytes, the generators' resumption and delegation, the function names' lookups -- had moved them onto the op cache's sets of the native handlers, their code the same: the macro-operations decoded again went from 84 to 597 per 1,000 instructions on `forward_loop` and from 14 to 369 on `spread_call` at one placement, and `forward_loop` was 14.6% slower without the JIT, `spread_call` and `apply_call_64` 5.5 to 5.7%. Their pads put one to five more pages under the anchors after them without the JIT and one to three with it, as each new pad does: a pad only grows |
| LD CD | `layoutPadX`, the same, in the files `reg_run_call_leaf.go` and `vm_call.go` were split into for them (`reg_run_call_f_layoutpad.go` before `reg_run_call_frame.go`, `vm_call_d_layoutpad.go` before `vm_call_direct.go`) | every function after it to the next position | a direct call's frame, `regDirect` (LD), which what `regNative` after it grew by had moved 32 bytes, LR holding `regLeafRun` after both; and the engine's own calls, `callDirect` with `nativeFrame` before it (CD), which `callNative` before them, inlined everywhere, had moved 256 bytes: the two a spread call runs through, at `fa99ed895`'s offsets |
| Q W U V | `layoutPadX`, the same, in the register interpreter's files | every function after it to the next position | the register interpreter's loop, `runReg` (Q), the call path after it, `rhCallW` (W), its operations in Go, `regBinImm` and `regBinary` (`reg_runs.go`, U), and its handlers, `newRegSwitchTable` (`reg_switch.go` and `reg_table*.go`, V, at `2f05d3fc`'s layout) |
| Y K | `layoutPadX`, the same, in the register interpreter's files | every function after it to the next position | the generators and async functions, `regGenOf` (`reg_generator.go`, Y: `regAsyncStart`, `regAsyncRun`), and the cold handlers, `regColdInit` (`reg_table_cold.go`, K: await's `rhAwait`), at `16f8b5e9`'s layout |
| O | `layoutPadO`, before `vm_object.go` | `vm_object.go` and every function after it | what follows the literal constructors, `newErrorObject`, and with it the property definitions after it (`setOwnRaw`, `appendProp`, `setArrayLength`, `vm_property.go`, `vm_shape.go`), at `16f8b5e9`'s layout; the functions before the constructors in `vm_object.go` (`newObject`) move with the pad |
| WM | `layoutPadWM`, the same, before `weakleaf.go` | every function after it to Z | `leafWeakMapSet`, the last of the weak collections' leaves (`weakleaf.go`), with their code after it (`weakmap.go`, `weakset.go`): what a WeakMap's set runs lies in one stretch of less than 4 KB from there. It lay in four places nothing held -- `weakmap.go` at the end of SH's range, the leaves closures past Z, the holder's lookup before the constructors, which O's pad moves, the insertion a generic -- which a change to none of it had moved by 448, 256, 160 and 32 bytes: `weak_map_set` was 3.6% slower without the JIT on a Ryzen 5 3600, its macro-ops from the legacy decoder 528 per 1,000 instructions where they had been 111. With `weakmap.go` put back alone it was 4.0% slower, with the closures too 2.7% (359), with the lookup too 0.8% (297). Its place is one of four tried without the JIT, 1 KB apart, at 0x4a0: 36 of 1,000 there, 38 at 0xca0, 251 at 0x8a0 and 341 at 0x0a0, where `weak_map_set` took 114, 115, 115 and 118 ns; the deletions were level |
| R S | `layoutPadX`, the same, after the register interpreter's files | every function after it to the next position | a replace's loop, `regExpReplaceIn` with its templates after it (`regexp_abstract.go`, R), and the string builder, `partsBuilder` (`string.go`, S) |
| Z | `layoutPadZ`, after every file | the closures, and the generics the last files call | the closures of the named functions, `init.func1` first, at `41a137be`'s layout |
| G*x* M*x* CZ | a generic a position's pad, or a method at it, calls; a closure in a generic the last file calls | the generics plain functions or methods meet first, from that file back; the closures of generics and every generic after them | CZ: the generics after the native handlers' block, `appendGrown` (an array's growth by push, which the engine heap has removed) first, at `41a137be`'s layout; GK: the string appends, `strAppendOp` and `strAppend`, after `typeofKind`; MVT: the regular expression leaves, `(*regexpLeaf).match` and the match results before it, after `rootOfKeys`; MT: the DataView leaves, `dataViewLeaves` with the accessors' `put` and `get` after it, and ME: the method values they are called through, past the generics, `(*dataViewLeaf).get-fm` first, both at `657583215`'s layout without the JIT; the other G and M: nothing at present |
| DH DW DG | 8-byte pointer variables, 8- and 32-byte variables without | the zeroed data after them, which the linker sorts by size | `runtime.mheap_`, `runtime.writeBarrier`, `runtime.gcController` |
| DD DF | initialized variables with pointers, 8 or 16 bytes each (DD); zeroed bytes (DF) | the initialized data with pointers after them, which the linker sorts by size (DD); the runtime's small zeroed variables after them, 4-byte aligned (DF) | mallocgc's tables, `runtime.mallocScanTable` (DD), and the collector's flags with gomaxprocs, `runtime.gcphase` (DF): an init's task, 16 bytes of initialized data, and a flag of a byte had moved them, and `array_slice_to_object` ran 11.7% faster with the JIT on a Ryzen 5 3600 with them put back |
| X | `layoutPadX`, a function in `internal/regexp/aa_layoutpad.go`, its constant in that package's own configuration files | every function of package regexp, and what follows it up to vm, whose levers absorb it | the matcher, `(*matcherASCII).run`, and with it its `search` and the searches for a unit (`indexUnit`, `skipUnitsASCII`) |
| XN | `layoutPadXN`, a function in `internal/bignum/aa_layoutpad.go`, its constant in that package's own configuration files | every function of package bignum, and what follows it up to regexp, whose pad absorbs it | the BigInt arithmetic, `Mul` (with `Norm` in it), `Add` and their word loops, at `51ed92ab7`'s layout without the JIT, which every configuration takes: the packages linked before it, from `jsnum` on, move it |
| XA | `layoutPadXA`, a function in `internal/wtf8/wtf8_a_layoutpad.go`, a file of its own sorted between `wtf8.go` and `wtf8_ascii.go`, which `wtf8.go` was split into at `ASCIIPrefix` for it, its constant in that package's own configuration files | `ASCIIPrefix` and the rest of package wtf8, and what follows it up to bignum, whose pad absorbs it | `ASCIIPrefix`, the ASCII prefix JSON.stringify's strings ask, at `d864f05cb`'s offset in the build with the JIT, which every configuration takes: `DecodeUTF16`'s move after `Scan` and `encoding/binary.Varint`'s leaving had put it 768 bytes back, and `json_stringify_allow` with the JIT was 4.3% slower at three placements of four on a Ryzen 9 9950X3D2, and level with it held; `Scan`, before the pad, is XU's |
| XF | `layoutPadXF`, a function in `internal/jsnum/aa_layoutpad.go`, its constant in that package's own configuration files, kept by the package's `FormatRadix` with no init, so that it brings no data but its stores' page | every function of package jsnum, and what follows it up to wtf8, whose pad absorbs it | a number's text: `ParseShort`, which JSON.parse reads numbers with, and `IntDigits` and `AppendFloat` before it, where the build without the JIT has them, which every configuration takes. What is linked before the package had moved it with the JIT as it grew, `ParseShort` to 0xc20, 0x560 and 0x580 on Windows, its code the same: held at 0x9a0, `json_parse_decimals` with the JIT ran 8.2% faster on a Ryzen 5 3600 and `json_parse_exponents` 4.0% |
| XU | `layoutPadXU`, a function in `internal/wtf8/aa_layoutpad.go`, its constant in that package's own configuration files, kept by the package's `Canonical` with no init | `wtf8.go`'s functions, up to XA | `Scan`, the count of the code units of a string that is not ASCII, at an offset chosen by the count of the op cache's sets ("The order of the native handlers" below): at 0x360, with or without the JIT, `json_parse_unicode` takes at most 7 entries of a set on Windows and 6 on Linux, where it took 11 without the JIT at 0x6a0, in the set of `jsonPlainEnd`, `AllocFlatUTF8Bytes`, `UnpairedEnds` and `memmove`, and it ran 28.9% faster without the JIT on a Ryzen 5 3600 |
| XH XO XP | `layoutPadX`, functions in `internal/heap`: `aa_layoutpad.go`, `bar_layoutpad.go` before `barrier.go` and `vm_a_layoutpad.go` before `vm_helpers.go`, their constants in that package's own configuration files, kept by the package's `New` with no init, so that they bring no data but their stores' page | every function of package heap after it to the next of the three, and after XP what follows the package up to the next outer pad, which absorbs it | the engine heap's hot code at `fa99ed895`'s offsets without the JIT, which every configuration takes: the allocation, `AllocValueArray` with `AllocObject`, `AllocArrayWithFlags` and `AllocExotic` after it (XH), the barriers, `ObjectBarrier` with `StoreElem` after it (XO), and the properties' append and the elements, `ObjAppendPropInRoom` with `ObjAppendProp`, `ObjSetElems` and `ObjEnsureElemsCap` after it (XP). The collector's code before and between them, which changes most, moved them by 1,664 to 1,984 bytes in the page, with what is linked before the package, and nothing took that back |
| XJ | `layoutPadXJ`, a function in `internal/jit/aa_layoutpad.go`, its constant in that package's own configuration files | every function of package jit, and what follows it up to vm, whose levers absorb it | native code's calls of Go, `ExpandGoCall`, at `8097c77b`'s layout, in the builds with the JIT |
| XB | `layoutPadXB`, a function in `internal/vm/baselineroutines/aa_layoutpad.go`, its constant in that package's own configuration files | the package's Go code and its assembly after it, and what follows it up to vm, whose levers absorb it | the baseline tier's routines, `code` (the TEXT symbol baselinegen writes), in the builds with the JIT |
| XR XS | `layoutPadXR` and `layoutPadXS`, functions in `internal/vm/regexproutines/aa_layoutpad.go` and `internal/vm/stringroutines/aa_layoutpad.go`, their constants in those packages' own configuration files, kept by each package's `Code` with no init, so that they bring no data but their stores' page | each package's Go code and its assembly after it, and what follows it up to vm | the JIT's routines of RegExp's built-ins and of strings, each package's `code` (the TEXT symbol regexpgen and stringgen write), in the builds with the JIT: they took a loop's `s += x`, a string's `+` and a RegExp's built-ins from the JIT's leaf stubs, which HJ holds, and would otherwise move with every package linked before them |
| H | `layoutPadH`, an assembly function of whole 32-byte slots of int3 bytes in `native_a_layoutpad_*.s`, one file a configuration, sorted after the JIT's assembly and before `native_<arch>.s` | the native handlers' block, and vm's `init` and the closures of generics after it, which CZ absorbs | `regNativeHandlers`, and with it `nativeEnter` and `nativeCallH` before it, at the same distance in every build: the feedback handlers, in a build with the JIT, come after it (`native_handlers_feedback_<arch>.s`) |
| HJ | `layoutPadHJ`, the same in `jit_l_layoutpad_*.s`, sorted after the JIT's BigInt leaves' assembly and before `jit_leaffast_<arch>.s`, in the builds with the JIT | the JIT's leaf stubs and the assembly after them up to H | `jitLeafFast` and `jitGoFast`, native code's leaf and Go call stubs, which every closure added had moved |
| HT | `layoutPadHT`, the same in `native_ta_layoutpad_*.s`, sorted after `native_handlers_<arch>.s` and, with the JIT, `native_handlers_feedback_<arch>.s`, and before `native_typed_<arch>.s` | the typed code's handlers and what follows them up to CZ | `regNativeTypedHandlers`, which lay 98 KB past H, after the whole native handlers' block |

What each lever cannot move:

- **Function pads** move a whole range of files: between two positions the
  code keeps its own layout, and a change inside a range moves what follows
  it there. A position is a file name sorted where the gap must open
  (`defg_layoutpad.go` between `deferred.go` and `define.go`), and every one
  costs its pad. The built-ins before `define.go` were one range, pinned
  at its start only, and no placement pad lies before them, so the
  placements never vary them: when the files were renamed to plain names,
  the files that came to sort among them moved the built-ins' hot loops
  2 KB and made `array_indexOf` 23%, `json_round_trip` 10% and
  `string_upper` 7% slower at every placement. E (`builtin_layoutpad.go`,
  before `builtins.go`) and C (`calls_layoutpad.go`, before `callsite.go`)
  hold those loops at their earlier offsets. R (`regexp_a_layoutpad.go`,
  before `regexp_abstract.go`) and S (`strh_layoutpad.go`, before
  `string.go`) do the same for a replace's code, which the renames had
  put after files new to its place: `regexp_replace_dollar` was 4 to 8%
  slower at every placement, where the base with the same code shifted
  by 32 to 96 bytes was not. I, F, L, N, P and U hold at `3ecb8200`'s
  offsets the code the renames and those positions moved (`bigint.go`,
  `generator.go`, `vm.go` from `add`, `native_run.go`, `reg_call.go`,
  `reg_runs.go`):
  `forward_construct` was 18%, `generator_next` 14%, `bigint64_divmod`
  13%, `bigint256_arith` 9% and `string_upper` 8% slower there. P holds
  `regCall`, after `native_run.go`, in every configuration: with the JIT
  it had been in N's range, 74 KB past `nativeRun`.
  V holds `reg_switch.go` and `reg_table*.go` where `2f05d3fc` had them,
  not `3ecb8200` (see Generics below). The positions trade some rows for
  others, as the code between them moves: over four placements against
  `2f05d3fc`, the micro-benchmarks' geometric mean is 0.996, and
  `async_call` is 9% slower at every placement (its promises,
  `promise.go`, lie in N's range; 221 ns at `3ecb8200`, 190 at
  `2f05d3fc`, 207 now), `array_spread` 4.6%, `spread_call` 4.2%,
  `asm_table` 7.4% and `int_to_string` 2.6% slower at most of them.
  T (`builtins_j_layoutpad.go`, before `builtins_json.go`) holds the
  JSON encoder at `5ef0d50b`'s offsets: the WebAssembly engine's merge
  grew `builtins_atomics.go` and `builtins_intl.go` by 160 bytes, which
  moved it, and `json_round_trip` was 7% slower with the JIT at every
  placement. One position holds one stretch: `encodeObject` grew by 96
  bytes in the same merge, with the check for a host's opaque proxies,
  and moved what follows it -- `encodeElements`, the string writers,
  the parser and the built-ins up to C -- 96 bytes past `5ef0d50b`'s
  offsets, which made `json_stringify_escapes` 15% and
  `json_stringify_unicode` 38% slower with the JIT. T with those at
  their offsets, the encoder 96 bytes early, had given
  `json_round_trip` back but left `json_stringify_records` and
  `json_stringify_small` slower; the fix was in the code:
  `encodeObject`'s BigInt wrapper case, which always throws, went out
  of line, and the function is as long as it was. That put the parser
  and the built-ins after it back at `5ef0d50b`'s offsets too, where
  `json_parse_decimals` was 6%, `json_parse_exponents` 4% and
  `typed_f64_reduce` 5% slower at every placement than 96 bytes on: JP
  (`builtins_json_p_layoutpad.go`, before `builtins_json_parse.go`, the
  parser moved out of `builtins_json.go` for it) holds them at
  `a2126155`'s, 96 bytes past. `json_stringify_unique` is held by
  neither: its `encodeProps` and `writeKeys` lie between
  `encodeElements` and `appendJSONString`, in the stretch whose
  offsets `json_stringify_escapes` and `json_stringify_unicode` want,
  and it is 7% slower with the JIT than 96 bytes on, as at `5ef0d50b`.
  Y, K and O hold at `16f8b5e9`'s offsets code that changes around it
  moved where no position was: the literal constructors' rewrite moved
  `vm_object.go`'s code after them 608 bytes back, and
  `array_hole_length_decr` (`setArrayLength`) and `object_computed`
  (`appendProp`, `shapeAdded`, `defineOwnProp`), their code unchanged,
  were 5 to 7% slower at every placement or nearly; changes to the
  register calls' entries moved `reg_generator.go` and to the handlers
  before it `reg_table_cold.go`, and `async_call` was 9% slower. A pad
  must sit between files, so O, before `vm_object.go`, moves the
  functions before the constructors (`newObject`) with it.
- **Closures** come after every function, in the compiler's order: the
  named functions' closures roughly in file order, then the init
  functions' in descending init order, then a group in reverse file order.
  Z holds them at their start, `init.func1`, against the functions before
  them: CZ's pad, which the last file's init calls, had moved them 32
  bytes. Closures against each other are not pinned, nor can a position
  pin them: a closure pad put in a position's file is laid out with the
  closures of the other pads, not before those of the file after it (a
  trial with one at every position put them all together, by
  `initTemporalPlainMonthDay`'s closures). Hot code in a closure is held by
  nothing, so it goes in a named function the closure calls: the typed
  arrays' callback methods, 0.5% and 0.2% of the plain build's samples,
  lay 82 KB past Z as `defineTypedArrayMethods.func17` and `func18`, any
  closure before them moving them, and are `typedArrayCallback` and
  `typedArrayReduce` in TA's range now, after `setElem`;
  Object.prototype.hasOwnProperty is `objectHasOwnProperty` (HO). The
  leaves of the built-ins (`reg_leaf.go`) are closures too: one closure
  added to `vm_shape.go` moved them all 256 bytes, the WeakMap's among
  them, which WM holds as named functions since. The package's
  assembly -- the native handlers' block, its entry and exit stubs, the
  JIT's leaf stubs -- is laid out after the closures, so a closure added
  moves it, which H takes up.
- **Generics** come last, by when Go first instantiates them: it reads the
  bodies of a package's functions last first, then its methods', and
  instantiates a generic where a body first meets it, then what that
  generic's body meets. A pad a file's function calls is laid out between
  the generics the files after it meet first and those of the files before
  it, so the G and M levers pin a group at a time. A generic added inside a
  group moves what follows it there (`sortIndexed`, `densify` and
  `spreadShaped` in the round the lock was made for), and the generics
  package-level variables' initializers or other types' methods meet first
  are groups no lever reaches (shape budgets' `setRoot` and `firstRoot`,
  `newPolyObject`). CZ, whose pad is among the generics' closures, which come first, moves
  every generic after it, and holds them against the native handlers'
  block before them, whose growth had moved them: the fused branches'
  handlers grew it 967 bytes, moved the growth of an array 960, and made
  `array_push_args5_single` 7% slower with the JIT at every placement.
  GK and MVT hold two groups against the generics before them: a G or
  M pad lands where the compiler's order puts it, not where its file
  sorts, so `layoutpad -show -all -generics` writes one at every
  position and shows where each lands, and a group gets the pad that
  lands right before it. Other generics are not held against each
  other, and so a function
  pinned at an older offset is not held against the generics it calls,
  nor the native handlers' block's time, which depends on where the Go
  handlers sit against the generics: code against code, which no single
  anchor covers. V put at `3ecb8200`'s offset `rsAdd` (`reg_table.go`), with the
  generic string appends it calls (`strAppend`, `strAppendOp`, laid out
  after the assembly) left at `2f05d3fc`'s, made `upvalue_string_append`
  29% slower than either; with no V, where U's pad left them,
  `forward_construct` was 30% slower than `3ecb8200`, its Go functions
  all at their offsets; so V holds them at `2f05d3fc`'s.
- **Data**: the levers place the zeroed data. The initialized data and the
  read-only data, among it the type descriptors `mallocgc` reads, are not
  pinned. A build's data depends on its build information as well -- VCS
  stamping, which a tree with changes makes longer, and cgo's settings --
  so the targets are of `CGO_ENABLED=0 go build -buildvcs=false` builds,
  and the placements tool builds so too. Built otherwise, the code is where
  the lock puts it and the data off: a VCS-stamped build of a tree with
  changes had the runtime's hot variables 160 bytes past an unstamped
  one's, off their targets modulo 64. The timing tools refuse such a
  build (docs/tools.md, "v8bench").
  Holds move data the levers do not place. Between a9f450aed and
  bdb779c38 (XA, MO and nativeCallH's start on Windows), 1,513 of 5,071
  data symbols changed their offset mod 64 while every sampled hot Go
  function of three JIT rows stayed where it was, and those rows read 4.8
  to 5.7% slower at every placement on a Ryzen 9 9950X3D2
  (`has_own_method_hit`, `array_push_args3_single`, `forward_array`), with
  their instructions level. The next hold (MJB) left them level again.
  Open: a split of the data misses (`perf c2c`, `perf mem`) on
  `has_own_method_hit` would name the line.
- **Other packages and programs.** The lock pins package vm against the
  runtime in `v8bench`, and the regular expression matcher by X: a package
  is laid out where the packages linked before it end, so a change that
  grows one of those moves it -- `internal/bytecode`'s new operations moved
  the matcher 3,520 bytes and made the V8 suite's RegExp 3.5% slower at
  every placement -- and vm's pads, after it, cannot reach it. A pad in
  another package is an outer lever of `layoutpad` (its `outers`): a
  function pad in the file that sorts first there, or in a file of its own
  sorted where the gap must open between two of the package's files, as a
  position of vm's is (XA, between `wtf8.go` and `wtf8_ascii.go`), and the
  package's own constants, in one configuration file however many pads it
  has; the package's first pad declares the variables they all store to.
  The regexp generics vm instantiates are vm's and move with its
  generics' levers. The placements' own pads are in package vm alone: no
  placement moves `internal/heap`, `regexp` or another package linked
  before it, whose pads put its hot code at one offset in every build of
  both labels. What such a package's place costs, a comparison shows at
  every placement alike, as a cost of the change. The other packages
  before vm -- go-intl, the JIT's compiler -- are not pinned, and the
  placements do not vary them either.
  `internal/jsnum` and `wtf8`, linked before those, are held by XF and XU:
  when `encoding/binary.Varint`, linked before jsnum, left the build,
  `jsnum.IntDigits` moved 192 bytes back, and `int_to_string` without
  the JIT was 8.6% slower at three placements of four on a Ryzen 9
  9950X3D2, `json_stringify_allow` with the JIT, through `AppendFloat`,
  4.4% at four, where a pad that held `IntDigits` left them 3.9% slower at
  one placement and 2.0% at two.
  Their order follows the order in which vm's files, in file-name order,
  first import them: renaming vm's files put `internal/bignum` and
  `internal/bytecode` before go-intl, moved the matcher 14 KB, which X
  took back, and `bignum`'s `writeSmall` 3 KB, which made
  `bigint_toString` 6% slower at every placement. `aa_imports.go` and
  `aa_imports_jit.go`, which sort before every other file and hold no
  code, import vm's packages in the order its files did before the
  renames, which keeps that order on Windows and Linux amd64; a package
  vm newly imports comes after them. What any of them grows by moves vm
  as much further from the runtime, which the pads round to whole pages
  and cannot take back. So package vm imports none of the compiler's
  packages, which are linked after it (`TestCompilerApart`), and what it
  needs of them is a variable they set, as `bytecode.Refusal` is: with
  `internal/compiler/regcomp` linked before vm, 13 pages more of it made
  Are We Fast Yet's List without the JIT 3.9 to 4.7% slower at every
  placement on a Ryzen 5 3600, and so did 13 pages of dead code there
  (4.9%), where regcomp laid after vm left it level. Its instructions
  were the same; its level 1 branch target buffer corrections went from
  60 to 83 per 1,000 instructions. The functions that fill vm's long
  map literals (`map.init.N`) are laid out before A's pad too, with the
  code no pad of vm's moves: `jitSnapOps`, a map of 4,352 bytes of such
  code in the builds with the JIT, is an array for that, and the room it
  gave back put A's range on its page again after `internal/jit/compile`
  had grown past A's pad. In another
  program (`qjs`, an embedder's) vm starts elsewhere and only its layout
  against itself holds.
- **The WebAssembly engine.** A build with it is laid out anew: the
  functions only the bridge reaches (`wasm/wasmjs`'s calls of vm) are
  linked there, which moves vm's code against itself, and the runtime's
  code and data move too, by different amounts (`memmove` 192 bytes,
  `growslice` 96, a 16-byte variable more before `writeBarrier`). So
  the lock has a configuration for `v8bench` built with `quickjs_wasm`,
  and with `quickjs_jit,quickjs_wasm` (`internal/cmd/v8bench/wasm.go`
  installs the namespace in every runtime, as qjs does), whose anchors
  in vm have the targets of the build without the engine: vm's hot code
  is where it is without it, and only the runtime around it differs.
  Without them, `json_stringify_unicode` with the JIT took 50 ns in the
  WebAssembly build where it took 37 without, the same code at other
  offsets. A data target such a build cannot reach is the nearest one
  that holds (`layoutlock.txt` says which).
- **The JIT.** The configurations with the JIT take plain's targets the
  same way, every code anchor plain has and, for jit, its data anchors
  (`TestJITConfigsAtPlainTargets`), and add their own for the JIT's code
  (J, JB, JU, JG, JN, JS, XJ, HJ): a build with the JIT runs the interpreter,
  the JIT off, on the sets a build without it does. With targets of their
  own, string appends and BigInts were 7 to 16% and generators 4 to 9%
  slower with the JIT built in and off, at every placement. What the JIT
  adds is kept out of the interpreter's ranges: its files sort together,
  KO holds what follows them, a function only the JIT calls lives in its
  files (`bigRelease`, the marking forms of the slow paths' additions) or
  where a range ends, and a hook is a test and a call, not a body inlined.
  `hotdiff -parity` checks the result.
- **Assembly** is laid out after the closures of the named functions and
  before vm's `init` and the generics' closures, in file order. The
  register interpreter's native handlers are one assembly block
  (`native_handlers_<arch>.s`, nativegen's), so that any closure
  added or grown anywhere in the package moved all of them: one round's
  closures moved the block 672 bytes (608 in one of its branches, which
  made Octane's RegExp and the generator tests slower). H pins
  `regNativeHandlers`; between it and its pad are only `nativeEnter` and
  `nativeCallH`, which every exit to Go runs. The feedback handlers, which
  a build with the JIT alone has, sort after the plain handlers, in HT's
  range: before them, they had put the two stubs 4.6 KB further from the
  handlers with the JIT built in than without, on other sets of the op
  cache. The pad is a whole number of slots, at least
  one, so a target the block is already at costs 4 KB of pad. It is
  written for amd64 alone, as the targets are.
- **Generated routines** are one symbol each, which XB, XR and XS hold at
  its start: code a change lays within one moves every point after it.
  regexpgen lays each RegExp routine's hot code in one run and every
  block the emitter marks rare after all of them (`emitter.rare`): a call
  of Go (a pool's refill, a large result, a subject to flatten), a kind of
  pattern or subject the routines meet seldom, a stop, the way to Go. A
  rare block's growth then moves no hot code, and what a match runs lies
  on as few of the op cache's lines as it can. Each loop head of the hot
  code is laid at a multiple of 64 bytes from the code's start
  (`emitter.loop`): where the code starts a line, on arm64 (`PCALIGN
  $64`), each starts one; amd64's code starts where XR holds it.
  A new path the routines seldom take is emitted in `e.rare`, ending in a
  jump back to the hot code or out of the routine; a new loop's head is
  bound by `e.loop`.
- **Native code**, which the JIT lays out at run time, is not affected; its
  placements are the JIT's own (`V8BENCH_JITPAD`, `V8BENCH_JITLINE`).
- **Another toolchain or platform** lays the runtime out anew: the targets
  are one Go release's, the tool refuses another (and the test skips), and
  other platforms build no pads (`layoutpad_other.go`). New targets are
  recorded with `layoutpad -record -targets FILE` at the base chosen as the
  layout to keep, the tool built beforehand.

The register interpreter is a small loop over a table of handlers, a
function an operation (docs/register-interpreter.md, "The loop"): Q pins
the loop, `runReg`, and W the call path after it, `rhCallW`. A handler
is a function of its own, so an edit to one moves no other's code but
those after it in its file; there is no switch whose cases a lock would
hold, and so no golden file of case offsets and no lever inside the
loop. The native handlers' block is anchored by H (above); inside it the
handlers are laid out in `handlerOps`' order, those used most first and new
handlers last (below), and arm64's block is not tuned beyond that.

The pads are never called and their variables never read: one init calls
them behind a variable that is never true, which keeps the linker from
dropping them, and every variable is the same size whatever the levers are
but the data levers' own. They cost their size and only grow: an anchor a
change moves back by 32 bytes takes a pad 4,064 bytes longer, and a pad's
own function moves what follows it, so a position whose target is where its
code was takes a pad of 4 KB. A pad that goes so past a page moves
everything after it 4 KB against everything before it: the same offsets
modulo 4 KB, and a page further from the packages linked before vm and
from the runtime, which Zen 2 still tells apart. Function.prototype's
key reservation (`8b5d6339`) took E from 32 stores to none, three
`keyOrder` calls (`c7c7830a`) took `firstElem` 96 bytes past that, and
E went to 4,011 bytes: `json_stringify_decimals` was 39%,
`json_stringify_records` 15% and `json_stringify_indent` 11% slower at
every placement than with E short, their code and its offsets
unchanged. With the
reservation in `keyorder.go`, after T, E is 20 stores and the three are
back. A pad near none is worth a look before a change grows the code
before its anchor. The targets file records each code anchor's address
too (`@ADDR`), and a build that has an anchor on another page -- its
address over 4,096 -- fails the regeneration and `TestLayoutLock`, which
name the first anchor that moved, its pad and its size, and the anchor
before it that did not: the code in that pad's range grew past what the
pad had, or the pad wrapped. Move what grew there out of the range, after
the anchor, as `b5df63ea` did. A move that is meant -- code that grew by a
page or more, where nothing can be moved back -- is recorded with
`go run ./internal/cmd/layoutpad -pages`, which pads as `go generate`
does and writes the new addresses; say so in the commit. A regeneration
puts each anchor on its recorded address while its pad can take up the
change, past a page if need be, so an anchor only moves a
page when the code before it grows past its pad's room. Where `-pages`
records a lost page anew, it records the one that leaves the pad its
reserve, 2 KB, and 8 KB for XJ and CZ, whose ranges -- the JIT's
compiler, the native handlers' block -- grow in most rounds, and moves
the anchors after it as far: the next such move is that much growth
away. `-reserve XJ,CZ` gives the pads named their reserve where they
have not lost a page.

The lock as first made, against `db306c0e`'s layout and with the tree
tier's anchors, was 49 KB of pads, 60 KB of binary.

The lock and the placements: a placement build adds its own pads to the
locked tree and so varies what it varies around the locked layout, both
labels by the same amounts as long as both are locked or one is the base
the targets were recorded at.

**Files whose names matter.** The layout lock, not file order, keeps the
hot code in place, so package vm's files are named by topic. Names still
decide four things, which AGENTS.md ("Working rules") states as rules:

- Each pad sorts right before its anchor: `bigi_layoutpad.go` before
  `bigint.go`, `builtin_layoutpad.go` before `builtins.go`,
  `builtins_j_layoutpad.go` before `builtins_json.go`,
  `builtins_json_e_layoutpad.go` before `builtins_json_elements.go`,
  `builtins_json_p_layoutpad.go` before `builtins_json_parse.go`,
  `builtins_json_parse_o_layoutpad.go` before
  `builtins_json_parse_object.go`, `builtins_ma_layoutpad.go` before
  `builtins_map.go`, `builtins_ty_layoutpad.go` before
  `builtins_typedarray.go`, `callb_layoutpad.go` before `callback.go`,
  `calls_layoutpad.go` before `callsite.go`, `generato_layoutpad.go`
  before `generator.go`, `regexp_a_layoutpad.go` before
  `regexp_abstract.go`, `strh_layoutpad.go` before `string.go`,
  `jit_bi_layoutpad.go` before `jit_bigint.go`, `jit_bu_layoutpad.go`
  before `jit_builder.go`, `jit_layoutpad.go` before `jit_leaffast.go`,
  `jit_leafg_layoutpad.go` before `jit_leafgo.go`, `jit_na_layoutpad.go`
  before `jit_native.go`, `jit_ss_layoutpad.go` before `jit_ssa.go`,
  `keyo_layoutpad.go` before `keyorder.go` (the first file after the
  JIT's), `mem_layoutpad.go` before `memory.go`, `native_r_layoutpad.go`
  before `native_run.go`, `native_run_b_layoutpad.go` before
  `native_run_builtin.go`, `native_run_n_layoutpad.go` before
  `native_run_new.go`, `reg_cal_layoutpad.go` before `reg_call.go`,
  `reg_gene_layoutpad.go` before `reg_generator.go`,
  `reg_ru_layoutpad.go` and `reg_run_a_layoutpad.go` around `reg_run.go`,
  `reg_run_call_e_layoutpad.go` before `reg_run_call_enter.go`,
  `reg_runr_layoutpad.go` before `reg_runs.go`, `reg_sw_layoutpad.go`
  before `reg_switch.go`, `reg_tab_layoutpad.go` before `reg_table.go`,
  `reg_table_c_layoutpad.go` before `reg_table_cold.go`,
  `valu_layoutpad.go` before `value.go`, `vl_layoutpad.go` before
  `vm.go`, `vm_b_layoutpad.go` before `vm_call.go`, `vm_o_layoutpad.go`
  before `vm_object.go`, `vm_p_layoutpad.go` before `vm_property.go`,
  `vm_s_layoutpad.go` before `vm_shape.go`, and `z_layoutpad.go` after
  every file. The assembly pads: `jit_l_layoutpad_*.s` before
  `jit_leaffast_<arch>.s`; `native_a_layoutpad_*.s` after the JIT's
  assembly and before `native_<arch>.s`, the first of the native
  handlers' block; `native_ta_layoutpad_*.s` before
  `native_typed_<arch>.s`.
- The linker lays out the packages linked before vm in the order vm's
  files first import them, which `aa_imports.go` and `aa_imports_jit.go`,
  sorted first, hold. The compiler's packages are not among them
  (`TestCompilerApart`), and follow vm because the root package's files
  import vm first (`asyncwork.go`): a file sorted before it that imported
  the compiler would put them before vm again, which the anchors'
  recorded pages show. In internal/cmd/v8bench, whose `main.go` imports
  internal/v8bench, and with it encoding/json, before vm,
  `main_crashes.go`, which imports vm, sorts after `main.go`: named
  `crashes.go`, before it, it laid encoding/json after vm and every
  anchor of the builds with the JIT some 59 pages toward the text's
  start, which only the anchors' recorded pages showed.
- Go runs a package's inits in file-name order. The Go handler tables are
  written by `reg_table.go` and each `reg_table_<name>.go`, then copied by
  `reg_tables.go`'s init into the native exit table, then by
  `reg_typed.go`'s into the typed tables (`TestHandlerTables` pins every
  table's entries).
- go generate runs in file-name order: snapgen (`generate.go`), nativegen
  (`native_run.go`), baselinegen, regexpgen and stringgen
  (`native_run.go`'s next three), then layoutpad (`z_layoutpad.go`).

**Adding a position.** The rule: no function with 0.2% or more of a
configuration's CPU samples over the micro-benchmarks lies more than
8 KB past the anchor of the range it is in. Code between a range's
anchor and the next pad keeps its own layout and moves with every change
before it there, so a hot function far into a range moves with them: at
1d08a62d `jitHostCall` lay 251 KB past J, the JIT's leaf stubs 485 KB
past Z, every closure moving them, and the array methods' callbacks
140 KB past JP. `go run ./internal/cmd/layoutpad -hot` lists what breaks
the rule for this machine's configurations (`-config` picks them): it
builds each as the targets are measured, runs its micro-benchmarks under
the CPU profiler (`-hotruns`, 10), and names each hot function over
`-hotdist` (8,192) bytes past its anchor, with its range, exiting 1 if
there is one. A profile of a build of one's own does as well: `go tool
pprof -top` of it beside `go tool nm` of the same binary. Such a function
wants a position: a file in `positions` (`internal/cmd/layoutpad`)
sorted right before the function's file, and an anchor on the function
written in `layoutlock.txt` as `anchor LEVER new SYMBOL` in each
configuration it is hot in. The next regeneration records the new
anchor where its pad, at its least, leaves it, so that the position
holds the layout from there: the code between the new pad and the next
one moves by the pad's 32 bytes, once, and is compared then. A new pad
has no room, so a position added before another new one moves that
one's anchor too: write it as new again (TA and CB were, for BM). The
WebAssembly configurations take the targets of the configuration
without the engine, as their other anchors do, written as numbers; then
`-pages -config` those configurations records their addresses.

**Equality functions.** The compiler makes an equality function
(`type:.eq.*`) for a struct or array type that a comparison, a map key or
an interface's `==` needs and that memequal cannot compare -- a padding
hole, a float, a string or an interface among its fields -- and lays it
out with the code of the package that first needs it: a new one moves
every function after it up to the next pad. Three moved hot code in two
days, each found by timing (`testConfig`, `strAppend` 64 bytes;
`[64]primAbsentEntry`, `strAppend` and `strAppendOp` 128 bytes and
`upvalue_string_append` 12.6% slower; regcomp's `tjump`, `wtf8.Scan` and
the code after it up to regexp's pad 64 bytes). `internal/vm/layouteq.txt`
lists each configuration's, and a regeneration and
`TestNoNewEqualityFunctions` fail on one it does not list, naming where it
is laid out and the functions whose code calls it (none: a map's key or an
interface's comparison needs it). New pads do not mend it. Make the type need none -- no padding hole, or a
non-comparable `_ [0]func()` field where nothing should compare it --
or, where the new one is meant, record the lists with
`go run ./internal/cmd/layoutpad -eq`, beside `-pages`, and say so in
the commit.

**What the lock does not hold: vm's distance from the runtime.** The lock
holds offsets modulo 4 KB. How many pages lie between package vm and the
Go runtime is what the packages linked between them come to; it records
vm's pages, so that a change of them is seen, and cannot take one back. A
move of whole pages leaves every hot function at its offset and can still
cost a test time. On a Ryzen 5 3600, linking the compiler after vm brought vm
127 pages nearer the runtime:

| `json_stringify_varied`, no JIT | before | after | after, 127 pages of dead code before vm |
|---|---:|---:|---:|
| least time, 8 processes in turn | 110.2 ns | 114.7 ns | 110.4 ns |
| cycles per 1,000 instructions | 373-388 | 383-398 | 371-379 |
| second-level target corrections | 3.8 | 8.0 | 3.8 |

First-level corrections, the decoder's share, mispredictions and the
collector's work were level. `json_stringify_last_differs` without the JIT
went the same way: 129.7, 134.6 and 130.4 ns, with 4.1 to 4.5, 6.9 and 4.1
to 4.2 second-level corrections. That branches of vm's and the runtime's
share entries of the predictor at one distance and not at the other is a
reading of the counter, not something measured. The signs of such a row: its
instructions, decoder share and hot functions' page offsets are those of
the base, one level's target corrections are not, and dead code of whole
pages before vm that restores the distance makes both level. It is
accepted as placement on that proof, without the dead code: the distance
that suits one test costs another (Are We Fast Yet's List was 4.9% slower
13 pages further away).

When a change lands, run `go generate ./internal/vm`. If it says that the
native handlers have moved since their loops were last counted, count them
again before the next release, with the pads made ("The order of the native
handlers"). A change that adds hot code where no lever reaches it should add
a position or an anchor
(`layoutlock.txt`), its target recorded at the base it is compared with.
What the lock leaves free, with the measurement of the lock against the
layout it pinned, is in `docs/performance-plan.md` ("Measurement and
tooling").

### The order of the native handlers

Zen 2's op cache has 64 sets of 8 entries, and the address's bits 6 to 11
say which set a line of code is in. An entry is of one line and at most 8
instructions, and a line that is jumped into at two places has entries for
both. So a loop of a dozen handlers that lie anywhere in a block of 115 KB
can fill one set though the cache is a tenth full, and is then decoded again
on every turn: all of it, not the code of that set alone. `opcache`
(docs/tools.md) counts the entries, and a set is full where it counts 8. On a
Ryzen 5 3600, of the loops with 8 or more in a set `upvalue_sum` had 3 % of
its instructions from the op cache, `array_forEach_user` 4 %, `args_read` 4 %
and `method_forEach` 12 %; with at most 7 `call_mutual` had 77 % and
`tail_self` 83 %. Two lines of nops, 128 bytes that nothing runs, that left
`upvalue_sum` at most 5 in a set gave it 88 % and 26.5 ns for 34.5, and
`array_forEach_user` 33.2 for 40.9.

So `handlerOps` names first the operations programs spend their time in, by
their share of the native handlers' instructions, in which Web Tooling
counts half and the V8 suite, Octane and Are We Fast Yet a sixth each:
handlers that run together then lie within a few KB. That makes a full set
rarer; it does not rule it out. nativegen's `linesBefore` has the nops that
do, and `internal/vm/opcache.txt` the last count, of the micro-benchmarks'
loops, with a sum of where the handlers began. `TestOpCacheCounted`
(internal/cmd/layoutpad) fails where the handlers have moved since or a loop
of theirs has a full set. Once a change to the handlers is final:

```sh
go run ./internal/cmd/layoutpad
go build -o /tmp/v8bench ./internal/cmd/v8bench
GOOS=windows go build -o /tmp/v8bench.exe ./internal/cmd/v8bench
(cd internal/jit/verify && go run ./cmd/opcache -native -at /tmp/v8bench.exe /tmp/v8bench)
```

It needs Linux, `perf` and a processor that records its taken branches,
which CI's machines do not give. The layout pads come first, before every
count: where a handler lies in its 64-byte line decides its entries too, and
`opcache` refuses a build whose handlers do not begin a line. Where it names
a loop, empty `linesBefore`, generate the handlers and the pads, build again
and run it with `-pads 8` added: it says which lines of nops before which
handlers leave no set full, for `linesBefore` to have. What little Go code
such a loop runs is not counted, for the reason below. `-jitter` says how
likely the next change is to fill a set, and `-sets` what lies in the fullest.
Then make the layout pads, build once more and run it with `-record` in place
of `-native`.

The nops are for Zen 2 -- Ryzen 3000 and 4000, EPYC 7002. Zen 3's op cache is
of the same size, and was not measured; Zen 4's and later ones are larger, and
Intel's are laid out otherwise. Nothing runs the nops there either: what they
may cost is the space they take.

What no pad gives a user is a loop that runs Go functions too. The handlers
are one function, whose inside is the same in every program, so that their
nops reach all; between two functions the distance is the linker's, which
keeps others in each program. From `regLeafRun`, modulo 4 KB, on
windows/amd64 at one commit:

| program | `regCallback.call` | `storeUpval` | the handlers | `nativeBuiltin` |
|---|---:|---:|---:|---:|
| v8bench, by the lock | 3264 | 1088 | 1856 | 256 |
| qjs | 2240 | 3712 | 1952 | 2592 |
| a server that embeds the engine | 3520 | 2176 | 96 | 2816 |

Such a loop can suffer as much: `typed_f64_forEach`, whose callback goes
through all three functions, had 41 % of its instructions from the op cache
at one placement and 1.5 % at the other, 30 % slower, where the three had a
line each in one set. A program that embeds the engine has such a loop or
not by its own layout, and what helps it is less code, or a loop that stays
in the handlers, not an anchor moved. The record names the loops with Go code
that have a full set at the lock's addresses only as a help to read a timing:
a full set there says that the placement may be why the row is slow. It is
no more than a hint, since the parts of a loop may run one after the other:
`string_trim` had 12 % from the op cache, `json_parse_escapes`, with 10
entries in a set, 70 %. Ask for a loop by name (`-rows`) at the addresses of
the files that were timed: the placements move the lock's anchors against
each other.

## Builds and the machine

- **Build both sides in the same checkout.** A base built in another
  directory differs in its data: paths in the binary, build information.
  `construct_new_target` measured 575 against 500 ns that way and 0.85 to
  0.98 of main's built in the same checkout. The placements tool builds
  each label in the checkout it is run in.
- **One copy of a build is one draw too.** On Windows two copies of the
  same bytes have timed `json_stringify_ints` 26 and 46 ns, each the same
  every run. Most of it was where Windows loads each file, in steps of
  64 KB the lock does not hold: the placements tool and the matrix clear
  DYNAMICBASE and HIGH_ENTROPY_VA in their windows/amd64 builds' PE
  headers and check that each loads at its image base, 0x140000000, as a
  Linux build loads at its link address (`-fixedbase`, package
  `internal/cmd/v8bench/internal/fixedbase`). A copy at that base can
  still keep a speed of its own -- one of eight took 48 ns on
  `json_stringify_decimals` where seven took 35, until copied again --
  most likely for where its file lies in memory, so they also run each
  process from a fresh copy (`-freshcopy`). A row that moved by a tenth
  between two single builds is timed again from fresh copies before it is
  believed.
- **On Linux too, a copy keeps a speed of its own.** Every run of a file
  has the same pages of memory while the system caches them. One build's
  file timed `class_make_name` at 142 ns on a Zen 5, run after run, with
  26 million misses of the L1 instruction cache for 3 million, at level
  instructions; copied, the same bytes took 120 ns, as the build it was
  compared with did, and none of eight copies more than 122. Linux loads
  a build at its link address, so nothing else tells the files apart, but
  the tools' `-freshcopy` is off there: give it, or copy the file before
  each process, before a row of single builds is believed.
- **Alternated rounds do not average a file's draw out.** Windows gives
  an image its base once for its file, and every run of that file loads
  there until the system lets the image go, so two builds run directly in
  alternated rounds compare two load addresses as many times over. Two
  files of one program, their code and data the same bytes, timed
  Octane's Typescript in the interpreter at 1,541 and 1,522 ms, medians
  of six such rounds on a Ryzen 5 3600, and looked like a regression of
  the commits between them. Four fresh copies of the slower file took
  1,502 to 1,516 ms, and both files at the image base, each process from
  a fresh copy, 1,520 and 1,519. On Windows a build is timed only that
  way, at its image base and from a fresh copy -- the placements tool's
  and the matrix's `-fixedbase` and `-freshcopy` -- never as the go
  command made it.
- **Single builds are for profiles, not verdicts.**
- **What a placement's figure is.** `placements compare` runs a suite
  once, then each benchmark whose run took under a second again, in a
  process of its own, r times -- 3, 10, 30, 100 or 300, the fewest that
  fill a second, decided by the first run that times it and kept for both
  labels and every placement. That process prints each run's time
  (`v8bench -perrun`), and the figure is the benchmark's steady time a
  run: the mean of its runs after the first half of them, which leaves out
  the compiles and first runs that warm it up. The figure had been the
  process's total over its r runs, warm-up and all, so it depended on r:
  Octane's Box2D with the JIT, which compiles over its first ten runs or
  so, takes about 100 ms in its first run, 43 ms a run over 10 and 28.5
  over 30, and slot after slot it was 28 or 40 ms, both labels alike,
  as its first run fell under 100 ms (r 30) or over (r 10). `-v` prints
  each benchmark's r, which runs the figure is the mean of, and each
  placement's first run and mean of all its runs; `-reps NAME=N` pins r,
  so that two comparisons run a benchmark alike. A benchmark of a second
  or more is figured by its one run, its compiles in it. `-steady` runs it
  again too, twice, and its figure is its second run; it then also
  reports every benchmark's one run in the suite's process, as
  first+steady: what a program that runs it once pays, compiles, warm-up
  and the run's own work together. A build of v8bench from before
  `-perrun` prints no runs' times, and compare then figures both labels
  by the process's total a run, as before, and says so: rebuild the base
  to compare steady times. `-micro` has no r: each test does the same
  work in one process, whatever the machine's speed, and once, so that
  its figure is the first run's, compiles included; a flagged test is
  given with its best of five runs too (docs/tools.md, `-micro`).
- **Allocation counts to the unit.** Two processes of one build make the
  same compiles, but not quite the same number of allocations: Octane's
  PdfJS, with Math.random and Date.now fixed and the collector off, made
  438,646 to 438,725 with several Ps, and 438,609 to 438,616 at
  GOMAXPROCS=1. The parser's, the compiler's, the register compiler's and
  the lowering's scratch buffers come from process-wide `sync.Pool`s, which
  hand out per P, so which buffer a compile gets, grown to what capacity,
  depends on the P its goroutine runs on. The collector empties the pools
  too. The few left at one P are Go maps' per-map random seeds. So compare
  allocation counts at GOMAXPROCS=1 when they must match to the unit, and
  read a difference of tens with more Ps as noise.
- **One schedule of compiles is one draw.** A build compiles a program the
  same in every process, whatever Math.random's seed: Octane's Typescript
  made 553 compiles at each of 20 seeds, their cost within 0.04%. So more
  runs, or seeds, repeat one figure. What moves it is when each function is
  compiled: one compiled a little later has met other layouts, leaves its
  code once less for one it had not, and is compiled once less for that.
  Any change that moves a compile moves the rest after it, and three
  compiles fewer, one of them Typescript's largest function's, were 1.9% of
  the cost of them all. At compile
  thresholds from 390 to 409 invocations the same build's compiles cost
  from 2.6% less to 4.6% more than the median, and a change that looked
  2.2% cheaper at one threshold was from 7.2% cheaper to 6.8% dearer,
  0.3% cheaper at the median. `schedules` (docs/tools.md) runs each build
  at 20 thresholds, pairs the builds threshold by threshold, and gives the
  median with the least and the most; quote all three. Any row compared at a
  boundary, a release or an integration, is taken over the 20 thresholds,
  run as well as compile, since a program can have separate states by
  threshold alone: Are We Fast Yet's DeltaBlue stands at one of three, up to
  4.3% apart over eight runs, on one and the same build. `schedules` gives
  the first run and the mean of the five after it beside the compiles
  (`-bench awfy -suite DeltaBlue`). Two questions, two measures:
  - *Is the compiler dearer for the same work?* The table's cost by value
    built, and `TestJITCompileWork`, whose functions are compiled from the
    same feedback whatever the change.
  - *Does the program compile more?* The table's compiles and values: a
    change of what is inlined, learned or thrown away. What that buys is in
    the later run's column, and the first run's says whether one run pays
    for it.
- **An idle machine.** Check per-process CPU before a comparison, and run
  nothing else during one. `-parallel` gives each label its own level-3
  group; compare a label with itself first on a machine new to it.
- **Room for the build.** A full `go test ./...` in parallel can hit
  Windows' commit limit (`VirtualAlloc ... errno=1455`, `fatal error: out
  of memory`) with little free on the paging file's drive: run it with
  `-p 4`, and clear the Go build cache when the drive fills -- between
  builds, not during them.
- **No elevated tools** (hardware counters, kernel profilers) without the
  maintainer's approval.

## Landing

- **Bug fixes found along the way land first, by themselves**, each with
  its test: they are fixes to main, not part of the optimization, and an
  optimization that is held back should not hold them back. A part that
  belongs to another layer -- a compiler analysis a VM change needs --
  goes in a commit of its own.
- **Tool fixes land by themselves too**, so that both sides of every later
  comparison measure the same way. That includes the benchmarks' own
  sources: a base without a change's new micro-benchmarks runs different
  code. Their extra globals changed a constant in every loop's global-cell
  code, two bytes longer, and made `array_some` and others look 16% slower
  on the change's side.
- **Rebase when main moves**, and measure against the base the change will
  land on.
- **Fold fix-ups into the commits they fix** before the merge; each commit
  that remains says what it does, why, how it was checked, and what it
  measured.
- **Record what was tried and failed**, with its numbers, in the commit
  body or `docs/performance-plan.md`, so that nobody spends a day on it
  again.
