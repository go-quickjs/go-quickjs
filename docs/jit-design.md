# The JIT project

This is the plan of the JIT's next project: the architecture the engine
builds towards, the staged path to it, and the decisions taken on the way.
It is not how the JIT works today; that is
[internal/jit/README.md](../internal/jit/README.md)'s, which a stage's
parts move into as they land, while this document keeps what is ahead.
The items of [performance-plan.md](performance-plan.md) marked *(JIT
project)* are taken up by the stages below, each linked to the stage that
takes it, and not apart from them. Estimates of what has not been built
are marked *estimate*; every other figure was measured, and says how.

## Contents

- [The goals](#the-goals)
- [The evidence](#the-evidence)
- [Where the time goes](#where-the-time-goes)
- [The architecture](#the-architecture)
- [The stages](#the-stages)
- [The projection](#the-projection)
- [The decisions](#the-decisions)
- [The risks](#the-risks)
- [How this document is kept](#how-this-document-is-kept)

## The goals

The figures the goals start from, at `976e5cc1` (v0.45.1's code):

| | JIT | JIT off | Node | Node jitless |
|---|---:|---:|---:|---:|
| V8 composite, Ryzen 5 3600 | 7,883 | 3,109 | 39,779 | 2,342 |
| V8 composite, Apple M5 Max | 20,395 | 8,103 | 111,044 | 6,324 |
| Typescript, one run, ms | 1,968 on the spot, 1,713 in the background | 1,565 | 460 | 1,525 |
| Typescript's compiles in a run | 627, 466 ms, 0.74 ms each | | 544 Maglev and 65 TurboFan jobs, 446 ms on helper threads | |

The Ryzen's go-quickjs composites were benchmarks.md's when the goals
were set (the page has been measured again since), the median of three
fresh-process runs of `v8bench/matrix -suites score`; Node's are
`v8bench/external -engine node`, with `-arg --jitless` for jitless, on the
same machine. The M5 Max's are the maintainer's runs of the same score
mode on that machine (arm64). Typescript is Octane's, `v8bench -bench
octane -suite Typescript -mode fixed -n 1` with the runner's 32 MiB JIT
budget, and its compiles are `-jitreport`'s and Node's own traces.

1. **The V8 composite at least doubled:** 7,883 to 15,800 on the Ryzen,
   20,395 to 40,800 on the M5 Max. The composite is the geometric mean of
   eight suites, so the goal is a product of per-suite speedups of 256.
   It is an optimizing-tier goal: V8's own baseline, Sparkplug, measures
   1.38x Ignition on this suite, less than the JIT already has, and Maglev
   10.2x. In V8's terms 15,800 is about 5.2x Ignition, half of what
   Maglev alone gives. At `8c1b756bc` (2026-12-10, `-mode score -n 3`,
   three processes each on the Ryzen): 11,690 to 11,737 with the JIT,
   11,554 to 11,617 compiling in the background, 3,217 to 3,232
   interpreted -- 74% of the way to the goal.
2. **Typescript faster with the JIT than without** (1,968 ms and 1,713
   against 1,565). It is a tiering and latency goal: background compiles,
   a runtime goroutine that waits for almost nothing, deopts that land in
   native code, and fewer recompiles.
3. **Both tiers fast, and no interpreter regression.** The interpreter is
   1.33x jitless Node on the Ryzen and 1.28x on the M5 Max, but 0.82x on
   EarleyBoyer. Nothing here may make it slower: what the JIT adds to the
   interpreter goes in the feedback dispatcher, which a runtime without
   the JIT never runs, and every stage is gated on `placements` with the
   JIT off.
4. **A JIT-built binary with the JIT off no slower than the plain build.**
   It is level on the suites (the V8 suite -0.5%, Octane -0.7%, Are We
   Fast Yet +0.2%) but 0.7% slower on the micro-benchmarks' geometric
   mean, with string appends and BigInts 7 to 16% and generators 4 to 9%
   slower at both placements (`placements -micro`, plain against a
   `quickjs_jit` build run without `WithJIT`, Ryzen 5 3600).
5. **The JIT memory default relaxed** so that real programs run as they
   should with no option set. The 8 MiB default churns Typescript: 907
   functions' code dropped and 608 compiles refused in one run, and 2.7
   times the compiles over three runs. Every published figure is already
   measured at 32 MiB.
6. **Compile speed, per tier**, against V8 and the WebAssembly engine's
   optimizer
   ([wasm/internal/jit/opt/README.md](../wasm/internal/jit/opt/README.md),
   "The compile's cost"):

| Tier | Today | V8 | Target |
|---|---|---|---|
| baseline | none | Sparkplug 8.2 µs a function, Typescript's 692 in 5.7 ms | at most 0.25 µs a register instruction, about 10 µs for Typescript's mean function of 38; 0.5 µs is the kill gate (as measured: below) |
| optimizing, a Typescript compile | 0.69 to 0.74 ms | Maglev 0.33 ms a job, on a worker | at most 0.40 ms, all phases |
| optimizing, the runtime goroutine's share in the background | about 0.3 ms a compile | Maglev 6 µs, TurboFan 15 µs | at most 30 µs |
| Typescript's compile CPU in a run | 466 ms, 156 of 627 compiles after deopts | 446 ms over 609 jobs | at most 250 ms, recompiles after deopts at most 10% of compiles |
| a run's compiles' garbage, Typescript | 77 MB, 287,000 objects | | at most 20 MB; the wasm optimizer makes 5 objects a warm compile |

A stage that buys run time with compile time states the trade and makes
its case; AGENTS.md's rule applies, that a phase more than a tenth slower
is a regression unless the maintainer accepts it.

## The evidence

The figures come from six bodies of measurement, made at v0.45.1 in
November 2026. Each figure below names what it measured; this list says
how.

- **Profiles of the engine,** on a Ryzen 5 3600 under Windows, over the
  V8 suite, Octane, Are We Fast Yet and ssr, with the JIT and without:
  CPU profiles (`v8bench -cpuprofile`) joined with the JIT's code
  (`-jitcode`, `jitprof`) for native code's time by what each stretch was
  emitted for; `-jitreport` and the tier trace (`-jittier`) for compiles,
  deopts and exits; Typescript's interpreted instructions split by why
  they ran interpreted; the live heap and RSS at JIT budgets of 8, 32, 64
  MiB and none. A time in this document is this machine's unless it
  comes from the studies on the Ryzen 9 9950X3D2 below, whose figures
  are mostly shares and ratios.
- **V8's tiers:** Node 26 (V8 14.6) over the same suites with its tiers
  turned off one at a time by V8's flags, its compile and deopt traces,
  and V8 14.6's source for its thresholds and bounds; ratios measured on
  a Ryzen 9 9950X3D2.
- **Code quality against V8:** the hot path of each V8-suite benchmark,
  ours and TurboFan's, for the same work, counted in instructions and
  timed an iteration or a call, on amd64; each of our sampled
  instructions assigned to the optimization that would remove it.
- **Our compiler and tiers:** `-jitcompile` per phase on Typescript and
  the other Octane programs, the native handlers' code read for what a
  baseline would keep, the budgets and the memory flush tried at other
  settings, on the Ryzen 9 9950X3D2.
- **The memory model:** a prototype of an engine-managed heap in pure Go
  (NaN-boxed values, objects in mapped memory, a bump nursery and a
  copying collector), micro-benchmarks of a property chain's loads and of
  reference stores in both heaps, and the pools' refills profiled, on the
  Ryzen 9 9950X3D2.
- **Other engines' designs:** the published designs and measurements of
  JavaScriptCore, SpiderMonkey, HotSpot, CPython and copy-and-patch
  compilation, and this repository's WebAssembly engine, whose tiers
  (wasm/internal/jit/README.md, "Tiers") already compile in the
  background and reach 0.97x Node in steady state and on first runs.

## Where the time goes

**The steady state** of the V8 suite is native code and Go. Native code is
98% of Richards, Crypto and NavierStokes, 84% of DeltaBlue, 61% of
RayTrace and EarleyBoyer, 32% of Splay and 18% of RegExp; the interpreter
is 0.2 to 2% (RegExp 10%), and compiling under 1%. Inside native code,
property access is 30 to 55% of the samples on five suites and calls 15
to 30%, and Crypto spends 46% converting between int32 and double. Beside
it, the pools' refills take 9 to 34% of DeltaBlue, RayTrace, EarleyBoyer
and Splay; Go making closures and cells takes 52% of Earley; Go's side of
the regular expression leaves takes 66% of RegExp, and string
concatenation 20% of Splay. With cores to spare, 89 to 100% of each
suite's distance to Node is the design, not Go.

**Typescript's one run** loses to compiling (29%, 466 ms, 156 of its 627
compiles after deopts); to the interpreter while code exists or existed
(65% of its interpreted instructions: 192 deopts, and 2,098 runs left with
no entry to go on at, 1,274 of them at `load_undef`); to the interpreter
while it warms up (29%); and to Go's work for native code (11%). In the
background the runtime's goroutine still spends 11% of the run lowering,
snapshotting feedback and installing, about 0.3 ms a compile, where V8's
main thread spends 6 to 15 µs. A synchronous V8 loses 45% of its
Typescript score, and Sparkplug alone gives V8 1.75x Ignition on it.

**The code against TurboFan's,** for the same hot paths and the same work:

| Benchmark | hot path | ours | V8 | instructions | time |
|---|---|---:|---:|---:|---:|
| Richards | `schedule`'s held path, an iteration | ~200, 77 memory | 27, 9 | 7.4x | 8.4x |
| DeltaBlue | the plan loop, one EqualityConstraint | ~620, ~140 guards | 22, 6 | 28x | 18x |
| Crypto | `am3`'s inner loop, an iteration | 227 | 64 (peeled) | 3.5x | 5.6x |
| RayTrace | a `Vector.subtract` call | ~490 | ~130 | 3.8x | 3.6x |
| EarleyBoyer | a `one_way_unify1` call | ~770 | ~155 | ~5x | 3.9x |
| Splay | a `splay_` iteration | ~191 | ~85 | 2.2x | 1.8x, memory-bound on both |
| NavierStokes | `lin_solve`'s inner loop, an iteration | 181 | 43 | 4.2x | 2.3x, latency-bound |

The differences fall into classes. Each class's gain to the composite
alone, closing 60%, 75% or 90% of its measured gap (low, middle, high):

| Class | composite | where it is |
|---|---|---|
| int32 and float64 in registers, from operand feedback | +8.7 / +13.5 / +20.6% | Crypto 55-68% of native time, NavierStokes 30-38% (mostly double indices), Richards 7-10% |
| constants and guards through dependencies | +3.3 / +5.0 / +7.1% | RayTrace 20-26%, DeltaBlue 14-19%, Richards 12-17%, EarleyBoyer 12-15% |
| property access: values out of the object, the cell, 16-byte Values | +1.9 / +3.0 / +4.4% | Richards 11-16% |
| calls V8 inlines and we call | +1.9 / +2.8 / +3.8% | DeltaBlue 19-21%, Richards 6-7%, others 1-4% |
| the call sequence (~115 instructions against 40 to 60) | +1.7 / +2.5 / +3.5% | EarleyBoyer 10-13%, RayTrace 7-10%, Splay 8-11% |
| loop-invariant checks and loads, OSR phis | +1.4 / +2.0 / +2.8% | DeltaBlue 14-16% once inlined |
| allocation's native part: pool takes, property adds | +1.2 / +1.7 / +2.3% | RayTrace 13-17%, Splay 11-14%, EarleyBoyer 9-11% |
| elements kinds | +0.9 / +1.5 / +2.3% | NavierStokes 6-9% |
| redundant guards across the CFG | +0.7 / +1.2 / +2.0% | Splay 5-7% |
| branches, booleans, constants, copies | +0.5 / +0.9 / +1.3% | Richards 2-4% |
| barrier tests, keep and kept | +0.5 / +0.7 / +1.1% | Splay 8-9% |
| numbers as doubles in fields | +0.4 / +0.7 / +1.0% | Richards 5-8% |
| spills and moves | +0.3 / +0.5 / +0.7% | amd64 only |

Together the classes remove 45 to 87% of each suite's native samples,
under the time ratio to V8 everywhere but the latency-bound loops. Four
findings cut across them:

- **Several entries in one compile defeat invariance.** `this`, Crypto's
  arrays and NavierStokes' `x` and `x0` are phis of the start's value and
  the OSR entries' frame loads, so no pass can know them invariant.
- **Facts die at every merge, loop header and poll.** `knownShapes` keeps
  shapes only along a block's single-predecessor chain, and ssa has no
  load elimination, store forwarding, loop-invariant code motion or
  peeling.
- **Seven general registers on amd64,** against V8's about twelve.
- **A call is three ladders, nine frame-record stores, two checks and an
  exit flag.**

No class is large alone. The largest, int32 code from operand feedback,
is stage 7's; the rest are a wave of smaller changes, W1 to W9, which the
stages below place.

## The architecture

Three tiers share one frame, the register window, and one feedback:

- the **interpreter**, the native handlers, plain in runtimes without the
  JIT and feedback in runtimes with it (the Go table elsewhere);
- a **baseline** tier made from the same handlers' code, copied and
  patched per function, which never deoptimizes;
- the **optimizing** tier, ssa, mir and the lowering, as now.

The optimizing tier compiles in the background by default, as the
WebAssembly engine's does. It speculates on operand types as well as on
the caches, folds constants through shape and field dependencies, inlines
polymorphic calls, compiles OSR entries apart and peels loops, and carries
facts and loads across the CFG. It reaches what it does not inline
through a middle level of machine-code routines before Go, and makes
closures, cells and objects natively from pools, objects with their final
shapes. Its deopts resume in baseline code. Object values sit in the
object, and arrays of numbers are stored as numbers. An engine-managed
heap is the one part that stays a decision, made on a spike's numbers.
Nothing in today's design is held fixed: each part is kept or changed on
the evidence.

### Tiers, and how code moves between them

| Tier | What it is | Entered at | Leaves for |
|---|---|---|---|
| interpreter | the native handlers, feedback variant in JIT runtimes | a function's first calls | baseline, at 8 invocations of its length |
| baseline | per function: the feedback variant's fast paths copied from stencils, operands patched in, dispatch removed; slow paths shared routines and Go, as the handlers' are | 8 x length, V8's point of feedback allocation | optimizing, at 400 x length |
| optimizing | ssa, mir, speculating | 400 x length (`jitInvocationsForCompile`, V8's Maglev point) | baseline, at a deopt |

- **Counting** stays as it is (internal/jit/README.md, "Tier-up and
  on-stack replacement"): returns spend a function's length, back edges
  their distance. Baseline code counts the same way, inline, and leaves
  to tier up as the WebAssembly baseline does (`ExitTierUp`), at its entry
  and at its poll. `jitBudgetForFeedback`'s 940 becomes V8 14.6's unit, 8
  invocations of the function's length, with the baseline tier (stage 5)
  and not before: in V8 that point starts a cheap baseline compile, and
  without one it would only start the optimizing tier's on-stack compiles
  sooner, synchronously, which the earlier trial of V8's budgets without
  its tiers showed loses time.
- **Deopts resume in baseline code.** Baseline code has an entry at every
  register pc, through a pc map of 4 bytes an instruction, as V8's offset
  table is. A deopt writes the window as today, and Go goes on in baseline
  code at the exit's pc, not in the interpreter for the rest of the
  invocation. A host exit at a pc where optimized code has no entry goes
  on in baseline code too, not in the interpreter to the next back edge,
  which removes Typescript's 2,098 runs with no entry at their root.
  Inlined frames an exit materializes each resume in their function's
  baseline code where it has some.
- **OSR.** The interpreter's and the baseline's frames are the same, so
  OSR between them is a jump, as JavaScriptCore's LLInt and Baseline share
  an ABI at every instruction. Into the optimizing tier, **an OSR entry is
  a compile of its own**, entered at its loop header with the frame's
  values as parameters, as V8 compiles OSR apart; a function's start code
  then has one entry, and the phis of the start's values and the entries'
  loads go. Today's multi-entry form stays only where an OSR compile is
  refused. The cost is extra compiles: V8 makes 4 of Richards' 52 compiles
  for OSR, and 2 of Typescript's 609.
- **Sharing.** Baseline code is per template (`closureCode`), shared by
  every closure and every realm: it is position-independent and reads
  everything from the context, as the handlers do. V8 compiles per
  SharedFunctionInfo and JavaScriptCore compiles unlinked baseline code
  alike.
- **The WebAssembly engine's tiering, reused:** the tier-up exit with the
  countdown set to the maximum once queued; its workers, queue and one-P
  policy (below, "Background compilation as the default"); placement
  apart (`PlaceRawApart`), on pages no code ran from; publishing through
  the function's link; replaced code kept for the frames begun in it; the
  budget pass that drops code by epochs. What differs is that a JS compile
  reads feedback from the runtime's heap, which the snapshot answers.
- **The debugger, `with` and direct eval** stay interpreted, as now.
  Hardened darwin processes, refused the JIT's executable memory, run no
  baseline code, as they run no JIT.

**Why.** A baseline starts code natively and cheaply, and gives deopts and
code not yet optimized somewhere to run other than the interpreter. What
it would take of the interpreter's time is 34 to 98% of a suite's
interpreted time while code warms up, and 0 to 88% after deopts and exits;
on Typescript a baseline 1.5 to 2x the interpreter's speed recovers 150
to 230 ms of a 1,713 ms run. Over an assembly interpreter like ours,
SpiderMonkey's Baseline Compiler is 1.5x and 1.75x its Baseline
Interpreter with the same caches and frames, JavaScriptCore's Baseline
2.3x its LLInt a bytecode, and Sparkplug 1.75x Ignition on Typescript.
The handlers spend about half of `add`'s 28 instructions on dispatch and
decoding, and an estimated 15 to 30% of a property read's or a call's.

**Rejected:**

- *No baseline, only a later optimizing tier.* It made ssr's first
  renders slower when tried (performance-plan.md, Rejected, "A later
  tier-up").
- *A second, cheaper optimizing configuration.* Removing the optimizer's
  rounds saved 0 to 13% of compile time and grew code 15 to 30%; it would
  be a second compiler to keep correct, and the baseline covers the cheap
  end.
- *A TurboFan-class tier above.* TurboFan adds 1.3x over Maglev on the V8
  suite and nothing on Typescript. The optimizing tier is Maglev-shaped
  already; its gap is code quality, not a missing tier.
- *A tracing tier.* It is bimodal on branchy code, which is why
  SpiderMonkey removed its tracing JIT.
- *A baseline made by an assembler linked into package vm.* Stencils
  compile faster, keep the JIT's assemblers out of vm's text and the
  layout lock, and come from the emitter that writes the handlers.

With a baseline under it the optimizing tier's threshold is free to rise:
JavaScriptCore, SpiderMonkey and HotSpot keep their optimizers 10 to 25
times above their baselines. It starts at V8's 400, which V8 keeps for
Maglev with Sparkplug below, and moves only on measurement (D4).

### Feedback

The caches stay the feedback, and three things join them, kept in the
feedback variant and in baseline code alone:

1. **Operand-type feedback.** Each arithmetic, comparison and bitwise site
   gets a byte, a lattice its feedback handler ORs into: none,
   signed-int32, number, number-or-oddball, BigInt64, BigInt, string, any,
   V8's BinaryOp and CompareOp hints. It lives in the function's feedback
   slots, reached through the register already reserved for them (`fv`,
   R14 on amd64, R15 on arm64; internal/jit/README.md, "Feedback"). The
   builder speculates exactly what was seen; a site that saw nothing is
   left to Go, with no invalidation, V8's soft deopt; a site that saw
   everything is built generic. This replaces learning strings, BigInts
   and objects by exits (`StringAdd`, `regBigOf`'s marks, `Generic`), so
   that the first compile is right by construction.
2. **Deopt memory on the template:** a delay bit, V8's kDelayMaglev, and
   a count of deopts that backs the budget off -- with the baseline tier
   (stage 5), not before (below).
3. **Allocation-site survival:** a count a pool's refill keeps, which
   sizes the next refill, pretenuring's counterpart.

**Why.** V8's few deopts are not a low count: it deopts as often as we do
on Typescript, 183 against 192. They come from first compiles that
speculate only what was seen, and from deopts that cost little. Crypto's
46% in int32 and double conversions is code compiled without knowing its
operands are int32s. The plain handlers stay byte-identical
(`TestRegNativePlainSameWithJIT`), and the byte costs only a JIT
runtime's warm-up.

**Rejected:** operand feedback in the plain handlers, which would slow
every runtime without the JIT; feedback from the Go table, which counts
nothing for the JIT (on other architectures and under `QJS_NONATIVE` the
JIT speculates numbers as now). CacheIR-style feedback, every cache case
one data form all tiers run, and trial inlining's per-site feedback are
worth having but are the next project's (D12): CacheIR is a
re-architecture of the caches, and trial inlining needs the baseline
first. The snapshot takes CacheIR's cheap half, a copy of the caches'
data.

### Deoptimization discipline

`jitMaxDeopts`'s refusal after 64 deopts goes; V8 has none for JavaScript
(D5). In its place:

- **Per site:** the `Generic` mark, V8's disallowed speculation; the
  operand lattice widening; property cases widening to megamorphic.
  JavaScriptCore's exit flags are the same idea.
- **Per function, until the baseline tier:** a deopt resets the budget,
  as now. The cap's work of ending a deopt loop is done by the per-site
  marks: each deopt widens what it failed on, so a function's deopts are
  bounded by its sites.
- **Per function, with the baseline tier (stage 5):** V8's and
  JavaScriptCore's tier-up policy. A deopt of code younger than 600
  invocations sets the template's delay bit, and its next compile waits
  for 1,100 invocations' worth, as V8's does; each further deopt doubles
  the wait, as JavaScriptCore's 2^R does, up to 2^6. A cache's change
  during warm-up raises what is left to 500 x length from the first runs
  on, which keeps RayTrace's `testIntersection` from compiling at its
  166th invocation on feedback still changing (performance-plan.md, "The
  tier-up's budgets"); and the feedback point becomes 8 x length.
- **Why that waits for a good baseline.** Each of those delays an
  optimizing compile, and V8 can afford them because the code waits in
  Sparkplug, natively. Here it would wait in the interpreter, and the
  trial of V8's budgets without its tiers lost time (RayTrace 1.066,
  Octane -n 20 0.986). So they switch on only once the baseline passes
  its gate below -- its compile speed, and its code at least 1.5x the
  interpreter's on the first runs -- each timed against the policy
  before it.
- With the baseline, a deopt costs a frame conversion and the function
  runs on natively; only the recompile remains, in the background.
- Refusal is for bailouts alone: a compiler panic, `abi.MaxSlot`, the
  debugger.

Half of Typescript's compile time is recompiles after deopts, at 1.0 ms
each against 0.25 for a first compile. Operand feedback, the delay and
back-off, resuming in baseline code and the background together cut
them; the target is 10% of compiles or fewer, from 25%. Measured on the
Ryzen 9 9950X3D2: V8's delay bit alone cut 5 to 7% of compile time, and a
budget of 3,000 halved the deopt churn.

### The baseline compiler: copy and patch

Offline, nativegen emits each handler's fast path a second time, as a
**stencil**: machine code with holes.

- Operand decoding becomes a hole for the window's displacement;
  constants become immediate holes; branch targets rel32 holes, or on
  arm64 imm19 and imm26 fields. arm64 has stencil variants for window
  offsets past imm12's scaled 32 KB.
- The dispatch, four instructions and an indirect jump, becomes a fall
  through.
- Rare paths become jumps to shared routines in Go's text (below), which
  keeps a stencil under 70 bytes an instruction.

A compile copies the stencils in order, patches the holes, writes the pc
map and places the result in the JIT's arena in batches, as V8 batches 4
KB of estimated code and `PlaceRawApart` places a batch. The emitter is
written once for three uses, plain, feedback and baseline; the stencils
are generated files beside `native_handlers_*.s`, kept current by the
same staleness test. The baseline's call and return need a frame record
that knows the caller's tier, so they are a variant
(`nativegen/variant.go`), and plain's call and return stay byte-identical.

**Why.** Compile speed: copy-and-patch beats V8's Liftoff 4.9 to 6.5x in
its published measurements, and a published stencil baseline for Lua
compiles 19 million bytecodes a second. The target of 0.25 µs an
instruction, about V8's 8 µs a function, is half the kill gate; all of
Typescript would compile in about 17 ms against the optimizing tier's 444
(*estimate*). Package vm links no assembler for it, so the layout lock
sees only data.

**Rejected:** an emitter run inside vm, slower to compile and linking
internal/jit into vm's hot range; CPython's micro-op traces, finer units
than the interpreter's that exited often and took three releases to beat
CPython's own interpreter.

### Calls: a middle level, Go called directly, the call convention

V8 has three levels: inline code, machine-code builtins and the C++
runtime. We have two, inline code and Go. The design adds the middle:
**routines** nativegen generates into Go's text, each the native
handlers' fast path for an operation with a register descriptor of its
own:

- the property probe, monomorphic, polymorphic and the megamorphic cache;
- keyed and element access;
- string comparison and short concatenation;
- a call's set-up for an interpreted or baseline callee;
- the pool's take and refill swap;
- `instanceof`, `in`, `typeof`.

Native code and baseline code jump to them with the return address in a
register, as native code calls everything now; a routine reaches Go only
on its miss, as a builtin reaches CEntry. The fixed registers that
performance-plan.md's item on `abi.GoStub`'s operands asks for become the
routines' descriptors, which we define, not a constraint on Go's stubs,
where they were measured at well under 0.5%.

**Go called in the direct form.** The JIT's stubs call a function's
ABIInternal entry through a func value, as `nativeCallH` does (on amd64
the arguments in AX, BX, CX and DI, g in R14, X15 zeroed), removing the
ABI0 wrapper and every argument's round trip through the stack.
`TestRegNativeCallHConvention` keeps it honest under the Go that go.mod
names and the newest Go.

**The native call convention (W4).** A call is about 115 instructions
against V8's 40 to 60: three ladders (the method's shape, the function's
identity storing a case index, the link by that index), two words an
argument, about nine frame-record stores, a depth check and a frame-room
check, and an exit flag tested after every return. It becomes one
dispatch a polymorphic call, the shape ladder yielding the link;
one-word arguments where the type is known; a frame record of two or
three stores; an exit reported by returning to a second address; and the
frame-room check once at entry for the largest inlined window. It shares
the baseline's frame record, one design with a variant for the baseline.
It cannot fix the indirect return's mispredictions, the price of never
executing CALL and RET.

**Native calls of baseline and interpreted callees,** without Go. They
make callees on a budget of their own affordable, which was tried and
made Are We Fast Yet 15% slower because those calls go through Go; the
native generic construction (performance-plan.md, "A construction Go
makes from native code") and calls of typed leaves belong here.

**Why.** The crossing into Go is 0.1 to 3% of the suites; what costs is
the work behind it that V8 does in generated code: a script call through
Go at about 120 ns (`jitRegGoCall`), Typescript's 5% in script calls Go
makes for native code and 3% in keyed reads and writes, a fresh class's
construction at about 90 ns. The routines also shrink compiles: the 65
kinds of cold code inlined at each site, about 23% of the code, become
jumps to shared routines.

**Rejected:** registering JIT code with Go's runtime through its module
data, which works only through linknamed runtime internals; a native
stack with real CALL and RET, worth 0.9 to 1.5 ns a return at the price
of switching stacks at every call of Go, rejected before with nothing new
for it.

### Closures and cells made natively

Native code makes every closure, captured cell and arguments object that
its frame or an inlined frame creates, from the pools `ClosureSite` and
`CellsPool` already use, and reads `arguments[k]` and `arguments.length`
from its context, where its caller wrote them. The code a native callee
runs is named in its context (`abi.Context`'s `Code`), which Go reads a
level's code from in one load, rather than asking the function for its
code now (`jitRegLevelAt`).

**Why.** Earley spends 52% in `jitGoFast` and `jitRegFrameOp`: Go finds
the native callee's level, through its function's template, the realm
and the cache, and builds a stand-in frame, at every call of Go on a
native callee's frame -- 19.7k a run of Earley, one constant-time find
each, not a walk (of an earlier count, "7,854,694 levels for 987 calls",
the 987 were the calls of Go nested below native callees, not what the
levels were found for). 87% of those calls are Scheme's variadic
functions reading `arguments[k]` and `arguments.length` (2.6M in 200
runs), 12.5% cells Go makes. They are why the JIT runs Earley slower
than the interpreter (5.11 ms a run against 4.45; Node 0.21). It
is EarleyBoyer's 12x gap to Node, the widest after DeltaBlue's, and V8
makes the closure and its context inline. A faster find alone would not
do: `jitRegLevelAt` is 5.8% of Earley's samples, and Go would still read
the arguments and make the objects.

### Allocation in the Go heap

1. **Folded takes.** A block's k allocations test their pools' counts
   once and take k objects, V8's allocation folding mapped onto pools.
2. **Bare blocks by size class, the header written at the take.** A pool
   holds zeroed blocks of a size class, not one site's made objects;
   native code writes the shape, the prototype and the fields as it
   takes, under the marking rule. One pool serves every site of its size,
   so refills come less often, each mallocgc alone.
3. **Refill ahead** (*estimate*, not prototyped). A helper goroutine fills
   a size class's next buffer while native code drains the current one,
   and the refill is a pointer swap, so mallocgc and its assists run on
   another P. At GOMAXPROCS 1, or with no P idle, the refill is made on
   the spot, under the background compiles' policy. It is a spike, landed
   only if it wins (D8).
4. **Refill size by survival:** a site whose objects survive gets larger
   refills, pretenuring's place.
5. **Allocation with the final shape (W8).** A constructor's or a
   literal's site allocates with the shape it ends with, as V8's slack
   tracking and initial map do: after a few constructions the construct
   path records the final shape, `this.x = ...` in an initializer is a
   store rather than a property add of 37 to 45 instructions, and the
   take writes the final shape. A `new Vector` in RayTrace is a pool take
   and three adds, about 156 instructions, against V8's one folded bump;
   its property adds are 11.6% of its analysed samples.
6. Escape analysis also removes the temporaries an inlined callee
   consumes.

**Why.** Refills are 9 to 34% of the four allocating suites, and 62 to
82% of a refill is mallocgc itself, which folding and stubs cannot go
below on the runtime's thread: hence the helper, and why the engine heap
is the only design that removes mallocgc. Item 2's ceiling is the rest of
a refill, 18 to 38%: Splay about 7%, RayTrace 5%, EarleyBoyer 7%. The
helper is worth up to the 17 to 24% inside mallocgc on Splay, EarleyBoyer
and RayTrace, with cores to spare only.

**Rejected:** slabs, where one survivor keeps its 63 neighbours, 4 to 6
times the memory; a nursery inside the Go heap, which moves objects, the
hardest part of the engine heap for part of its payoff.

The slabs were prototyped and measured after all (December 2026), as a
bound on what they could recover: a construction's and a `new Array()`'s
pool filled from one allocation of the site's layout per refill rather
than one per object, its objects' headers set by Go, the native take
unchanged, and survival fed back per site -- a weak pointer on each
slab's base, alive while any of its objects is, judged a collection
after the slab was used up, three of a site's last four alive sending
it back to an object at a time. Measured by memory alone, on an AMD
Ryzen 9 9950X3D2, against main (TestJITRetention; v8bench's and
test262's memory lines, which count the bytes the collector marks):

| | main | slabs |
|---|---|---|
| retention test, 1 kept of 16, graphs of dropped objects collected | 3,840 of 3,840 | 498 of 3,840 |
| the same, heap live after it | +0.8 MB | +217 MB |
| retention test, 1 kept of 4, graphs collected | 3,072 of 3,072 | 370 of 3,072 |
| EarleyBoyer, live after a collection at its end | 17 MB | 640 MB |
| EarleyBoyer, peak resident set (one thread) | 72 MB | 830 to 856 MB |
| EarleyBoyer, bytes marked over 50 runs (one thread) | 1,051 to 1,086 MB | 1,776 to 1,986 MB |
| DeltaBlue, live after a collection | 12 MB | 81 MB |
| Splay, live after a collection | 13 MB | 83 MB |

Two reasons, each enough. Retention is transitive: a live object keeps
its slab, whose dead objects keep their referents in other slabs, which
their own objects keep in turn, back through the program's history --
objects, unlike short strings, point at each other, so the waste is the
graph behind an object, not a multiple of its size. And survival can be
judged only a collection after a slab is used up, so a cycle's worth of
slabs is made, and kept for as long as its survivors live, before any is
judged: EarleyBoyer made 103,631 slabs and judged 6, and no site fell
back, not even one whose objects all live. Without a moving collector,
slabs do not fit in Go's heap. The allocation items above, which keep an
allocation for each object, are what is left of a refill's cost below
mallocgc's: 18 to 38% of a refill, 2.5 to 5% of a warm DeltaBlue run.

The retention that killed the slabs is Go's, not allocation in bulk's:
Go marks an allocation whole, so a slab one object keeps is traced whole,
its dead objects' referents with it. The engine heap of stage 10 ("the
engine heap, a spike and a decision") marks per object and reclaims by
line, as Immix does: a dead neighbour in a live line is not traced, and
what it points to is not kept. Bump allocation belongs there, if the
heap is built, and stage 10's spike can measure its retention with this
gate: TestJITRetention, the live heap after a collection, the bytes the
collector marks and the peak resident set.

### Values and the object model

| Step | What | Decision | Evidence |
|---|---|---|---|
| c1 | in-object values: a shape promises that its objects' values sit in their own allocation, so a shape guard implies the address; a dependency of the code, broken where an object outgrows its room, not a layout with a second store as V8's | build (stage 7, B; D14) | a dependent load fewer a read: 1.43 to 0.72 ns a hop in L1, 3.6 to 2.5 in L2 (the prototype's micro-benchmark); List -11% and DeltaBlue -8% of their cycles, prototyped |
| deps | shape and global-cell dependencies: code compiled against a stable shape (a prototype's, a constructor's, a global object's) registers on it, a transition invalidates the code at once, and the guard is not emitted. Its first users are the checks that stand for a dependency today: prototype validity (the prototype's validity cell, which native code reads only in for-in's walk), the lexNames bit (a global's cell where no epoch holds, and module code's shadowable bindings), and a script's lexical declaration of a name the global object has. That moves the global epoch, the only invalidation of the global object's cell of the name (as JSGlobalObject::InvalidatePropertyCell does nothing where the global object has no property of the name); a declaration of any other name changes no cell. A read's check of the epoch or of the cell deoptimizes (GuardExit) at its first read after the change, and the code is compiled again from the interpreter's caches, the lexical binding's slot among them; a read whose guard has failed is generic, Go's where it fails again, and checks its own binding rather than the epoch. With deps, code compiled against the cell registers on it, the declaration invalidates it at once, and the read's guard goes for code with the dependency, once a frame under way can be deoptimized when its code is (until then the check stays, for a run that called a host that ran the declaring script) | build | V8's compilation dependencies and stable maps; shapes live long, so code holding them strongly meets no weak-reference cap. Nothing records code's dependents today: jitRegInvalidate's callers are all exits. A registry costs a map of a name to its entries, one append per distinct global a compile reads natively (about 8 bytes an entry and name, 50 a name), a list for the epoch, which is runtime-wide, a check at a background compile's install that the epoch it read is the epoch now (V8's CompilationDependencies::Commit), and entries the cache lets go of pruned at a change or the flush. Before the declaration's fix, code compiled before any script's let, const or class left native code at every global read for good: 270 exits over 200 calls of a two-read loop, the guard a host exit with nothing at its exit to learn from |
| W1 | constants through dependencies: fields written once, the shapes a field holds, constant globals, constant call targets; `Direction.FORWARD`, `sc_Pair.prototype`, `this.initialize` become constants, `instanceof` walks against a constant, and the identity check before an inlined call goes. Watched slots stay out of the caches' fast entries, so a store to one goes the slow way and invalidates, and the interpreter's store fast path is unchanged | build, with deps | RayTrace 20-26% of native time, DeltaBlue 14-19%, EarleyBoyer 12-15%; +1.7 / +2.8 / +4.6%; compiles 0-2% cheaper |
| c2 | elements' numbers: the class test told once, then a promise that an array's every element is a number, over today's `[]Value`; and int32s chosen by use, indices and arithmetic in registers. Storage as int32 or double words the collector does not scan waits for evidence | build, gated on the interpreter's array micro-benchmarks (stage 7, A, D and E; D6, D14) | bounded at 33% of Crypto's cycles and 23% of NavierStokes' together; a full collection over 256 MiB of numbers 30 ms as Values, 1.3 ms as noscan words, but numbers are 1.3 of the 187 to 224 MB the collector scans in Web Tooling |
| W9 | int32 fields, a shape's field representation, which needs a Value with an int32 form | with the engine heap's decision | Richards' `state`, `count`, DeltaBlue's `mark`, `value`; +0.6 / +1.3 / +3.0% |
| c3 | bare pools, the header at the take | build (above) | |
| c4-c6 | slabs, a Go-heap nursery, an off-heap shape store | no | |
| engine heap | 8-byte NaN-boxed values; objects, arrays and cells in mapped memory; a bump nursery and a generational barrier inline; our own non-moving collector; collection deferred while an unaudited Go frame is on the stack | a decision after a spike (stage 10, D1) | +13-15% of the composite with cores to spare, about +40% at GOMAXPROCS 1, 0-3% on Typescript; 9 to 18 months (*estimate*) |

None of it changes a Value. The tagged-int experiment put ints in every
Value and traded Crypto for floats; this keeps Values as they are, the int32s
in registers alone. The promise of numbers is kept by every store, so c2's
gate is the interpreter's array micro-benchmarks, none slower.

### The engine heap and its collector

**Why it is a decision, not a step.** The memory prototype shows an
engine heap is sound in pure Go; it helps the interpreter as much as the
JIT, and is the only design that removes the memory model's caps:
mallocgc, no nursery, the barrier's call while Go marks, and 16-byte
Values. But its payoff with cores to spare is about an eighth of the
composite, it touches every layer, and it brings use-after-free as a new
class of bug. The path does everything that pays in the Go heap first and
decides on a spike over Splay, EarleyBoyer, RayTrace and Havlak with the
JIT, once the projection shows how far the composite goal still is.

**The collector: StickyImmix,** the Immix family's generational
mark-region form, non-moving by default, stopping the world per runtime.
Three facts about this engine decide it:

1. *Our collector cannot scan Go's stacks.* A built-in written in Go
   holds JavaScript references in Go locals, and Go moves its stacks and
   lets nothing read them. So either every built-in takes handle scopes,
   as V8's C++ does -- a rewrite of most of package vm's built-ins -- or
   collection happens only at safepoints with no unaudited Go frame on
   the stack: the interpreter's and the JIT's polls and allocation slow
   paths. A built-in that allocates mid-call grows the heap until it
   returns; built-ins converted to handles later may let collection
   happen inside them. A missed root then costs memory, never corruption.
   That needs a collector that tolerates roots it cannot update, which
   rules out one that must move every object.
2. *A runtime is single-threaded and owns its heap.* Stopping the world
   is stopping one goroutine, and a pause scales with one runtime's heap,
   not the process's. It needs no concurrent marking against a running
   mutator, the hardest part of V8's and JavaScriptCore's collectors.
   Incremental marking can come later if large heaps' pauses matter, as
   for server rendering.
3. *The JIT wants bump allocation and a cheap barrier.* Immix bumps a
   pointer through a block's free lines, as fast as a nursery, without
   copying. Sticky mark bits make it generational without moving: a young
   collection marks from the roots and the remembered set only, leaving
   old objects' marks set, and sweeps young objects' lines. The barrier is
   a check and a store on an old object's first write, a log bit, about
   the 0.66 ns a store the prototype's card mark took against Go's 1.5 to
   4.3 ns while marking. Fragmentation is met by evacuating
   opportunistically what nothing holds conservatively; objects with
   uncertain roots, cached `uintptr` addresses or handles stay pinned.

| Collector | Why not |
|---|---|
| generational copying, a semi-space nursery and a compacting old space, as V8's | the best throughput for short-lived objects, and the prototype was one; but every root must be precise, Go's built-ins included: handle scopes everywhere. StickyImmix keeps most of its allocation speed and young-collection gain without that |
| non-generational mark-sweep | about what Go's collector does now: every collection marks the whole heap, where Splay, EarleyBoyer and RayTrace lose their time |
| reference counting with a cycle collector | a barrier on every store, reads and writes dearer, and cycles are common in JavaScript |
| JavaScriptCore's Riptide | the closest proven design -- non-moving, sticky mark bits, conservative stack scanning -- but concurrent, which one mutator a heap does not need |

Its shape:

- **Spaces:** blocks of 32 KB in lines of 256 bytes, size-classed; a
  space of its own for large objects; a process-wide read-only space for
  shared immutable data, such as built-in templates and atoms.
- **Roots:** precise for the interpreter's register frames; conservative
  for native frames at first, precise maps if evacuation needs them;
  handles for Go objects; collection deferred while an unaudited Go frame
  is on the stack.
- **Barrier:** log-on-first-write for old objects, inline in native code
  and in the native handlers.
- **Weak semantics:** ephemeron marking for WeakMap and WeakSet; WeakRefs
  cleared at a collection's end; FinalizationRegistry callbacks queued as
  jobs.
- **Accounting:** external bytes count in the trigger and against
  `WithMemoryLimit`.
- **Marking:** single-threaded per runtime at first, parallel helpers
  later for large heaps.

Stage 10's spike builds this collector and measures its young
collections' cost and its fragmentation against the copying prototype's.

**Shared with the WebAssembly engine.** The WebAssembly engine is on a
par with Node on its programs and kernels except where it allocates GC
objects: docs/wasm.md's `gc` and `arrays` run at 10x and 8x Node's
time, and what is left there is Go's -- each object's allocation, the
collector's marking, the barrier while it marks -- though native code
takes its objects from pools and an allocation stub. The collector is
built to serve both engines:

- **A package of its own** (`internal/heap`), imported by package vm and
  by the WebAssembly engine, as `internal/atomicwait` is; the engines
  stay apart (`TestEnginesApart`).
- **Typed layouts as an object kind.** A WebAssembly struct or array has
  a layout fixed at validation, every field's kind known; the collector
  traces it from its type, with no shape to read.
- **Exact roots.** The WebAssembly engine's frames hold references only
  in their reference slots, and its tables and globals are known, so its
  roots are precise; its JIT already stores references only through a
  barrier routine of its own (`wasmNativeStoreRef`) and keeps none in a
  register across an exit, so moving it to the card mark is contained.
- **One mutator per heap.** A JavaScript runtime has one; a store's heap
  needs its calls serialized, or a safepoint handshake across the
  goroutines that may call into it. What the WebAssembly API promises is
  checked before the store's heap is designed.
- **Interop:** a WebAssembly struct seen from JavaScript and a JavaScript
  object passed as `externref` are references in one heap, not handles
  between two.

The JavaScript engine adopts it first, and the WebAssembly engine after
(D13): the heap matters far more to JavaScript, and little real-world
WebAssembly depends on the GC proposal yet. The collector is designed for
both from the start, so that the WebAssembly engine's adoption is a
follow-up, not a redesign.

**External arrays under the engine heap.** An ArrayBuffer's object lives
in the engine heap; its bytes stay where they are -- the host's shared
slice, a Go slice, a WebAssembly memory's store -- reached through a
handle whose data address is cached as a `uintptr`. The collector
releases the handle when it frees the object, and `Value.Bytes()` keeps
its aliasing promise. Detach, transfer, resize and `memory.grow` refresh
the cache. A SharedArrayBuffer has one store and a handle per runtime.
External bytes count in the trigger and against `WithMemoryLimit`, as V8
counts external memory.

**What the JIT loses and takes on,** on one condition: no Go pointer is
left in anything native code touches.

- *Gone,* since our collector runs only at our safepoints and never while
  native code runs: the marking rule whole (internal/jit/README.md, "The
  write barrier and the marking rule") -- `storeRef`'s call into Go while
  Go marks, the shading cases, `byMarking`'s second copy of a path and
  `genMakeMarking`, `TestJITSameWorkWhileMarking`'s breach list; the keep
  cells as the collector's view, and with a non-moving heap the reloads of
  references after calls; every Go pointer in native code, Go objects
  being reached by handle. In mir that is about 200 references to the
  marking machinery and 350 to keeps, in 13 files, and ssa's keep pass
  goes with them.
- *Added:* a barrier of our own, generational, always on and inline, a
  few instructions at every reference store; root maps at safepoints,
  conservative scanning covering only values held in registers across one
  under a non-moving heap, precise maps at every exit, call of Go and
  allocation slow path under a moving one; and everything native code
  reaches moved too, strings and every heap value, or the marking rule
  and the keep cells stay for what is left. String *bytes* may stay
  outside behind handles, as an ArrayBuffer's do.
- *Size* (*estimate*): code 3 to 8% smaller, the barrier's slow paths,
  shading paths, second copies and per-iteration keep copies gone against
  1 to 2% for the card marks; compiles 2 to 6% cheaper; a moving
  collector's precise maps take about half of that back.

### Background compilation as the default

`WithJITBackground` becomes the default, `WithJITBackground(false)` the
opt-out (D3); built in stage 1, with the measurements in its status.

- **The one-P policy, the WebAssembly engine's**
  (wasm/internal/jit/opt/README.md, "In the background"): at GOMAXPROCS 1
  a compile is made on the spot, decided at each tier-up. Above that, a
  job no worker has started by the function's second check after it was
  queued is taken back and compiled on the spot (*estimate* at two
  checks), which bounds the worst case at today's synchronous behaviour
  for a host running one runtime per core with every core busy.
- **Workers:** at most a quarter of GOMAXPROCS, started on demand; the
  queue served most-called first, with HotSpot's stale-task drop, a job
  whose function went unused for an epoch dropped.
- **The runtime's goroutine** does 30 µs a compile, from about 0.3 ms:
  lowering moves to the worker (register code is immutable, and the hints
  are copied with it); the feedback snapshot becomes a copy of the
  caches' data by register pc, for the function and the callees it may
  inline, not answers to the builder's questions, so it cannot miss and
  the rebuild at install for `jitSnapMiss` goes, as SpiderMonkey's Warp
  works from a snapshot; placement happens apart, on the worker, batched;
  installation is a link store at the next check.
- **Validity at install:** a compile is thrown away if its function
  deoptimized meanwhile (`jitRegJob`'s count, as now) or a shape
  dependency broke, as V8's finalization commits dependencies or retries.
- **Determinism** is the tests' and the tools', not the default's: every
  engine offers a synchronous switch rather than deterministic installs.
  Tests keep spot compiles through `testConfig`; `QJS_JIT_STRESS`'s
  `background=K` installs at the Kth check; `compilediff native`,
  `-jitheld`, `-jitcompile` and `mir.Timing` force the spot;
  `placements -jitbackground` compares both modes, as now.

**Why.** Typescript runs 13% faster in the background today, and V8
loses 45% of its Typescript score without concurrent compiles; the steady
state does not care. What holds the default back today is one P: warm-up
1.5 to 4.8 times as long and Typescript 27% slower at GOMAXPROCS 1, which
the WebAssembly engine solved by compiling on the spot there. With the
baseline, a function waits in baseline code, not the interpreter.

**Rejected:** background compiles only once a baseline exists, since
Typescript gains now; compiles that yield, since Go cannot preempt native
code and a cooperative compile on the runtime's goroutine is a spot
compile in pieces, adding nothing over the take-back.

### The JIT's memory budget

A default of **64 MiB**, or an eighth of `WithMemoryLimit` where that is
smaller, as now (D2):

1. **What programs need.** When the default was chosen, before the
   baseline tier, every workload measured fit 32 MiB but Octane run whole
   in one runtime, which peaked at 43.6 MiB and at 32 MiB was held by the
   flush with nothing dropped, at under 1%; Typescript alone needed 20.7
   to 24.5 MiB, and a framework-sized application is several of those.
   With both tiers Web Tooling's typescript needs nearly all of the
   default: after 13 runs in a runtime it holds 60.2 MiB, nothing dropped
   to make room, and at 32 MiB the same runs, the load included, retire
   78.8 G instructions against 55.5 G (68e0be234, a Threadripper PRO
   9985WX, a run each).
2. **The baseline adds code:** 4.7 to 10 MB for all of Typescript's
   functions (*estimate*), half of it warm, taking Typescript to 25 to 30
   MiB.
3. **It costs only what a program uses:** RSS is the same at 32, 64 and
   unlimited for every workload needing less than 32.
4. **One default for both engines:** the WebAssembly runtime's JIT budget
   is 64 MiB already (wasm/internal/jit/README.md, "Concurrency and
   memory").
5. **V8 has no budget,** only a code range of 64 to 512 MB and the heap's
   limit, with bytecode flushed after six collections unused.

The case for 32 MiB is many idle runtimes, each keeping its high water:
100 at 64 MiB is 6.4 GiB. The answer is that idle runtimes give memory
back, not a low ceiling:

- **Lowered programs,** 19 to 78% of what is held, are dropped after a
  compile unless the function is likely to compile again (warming after a
  deopt, or a learned recompile pending); every measured figure would
  about halve.
- **The idle runtime,** which flushes nothing today, looks to flush when
  `Eval`, a call or a job's run returns to the host, dropping what has
  gone unused for the flush age, at no API cost. A process-wide sweeper
  flushing runtimes idle for 30 seconds is left until hosts with pooled
  runtimes need it (D9).
- **The JIT's live heap outside the budget,** 384 MB against the
  interpreter's 110 after Octane, is found and bounded (stage 0).

Past the budget, as now, `makeRoom` drops lowerings, refusals, then code
unused for two epochs, least recently used first, and a compile with no
room is deferred; with the baseline beneath it, a refused optimizing
compile leaves the function in baseline code.

### The JIT built in and off: parity held by test

Stage 0's (d) built these; what each stage adds keeps them.

1. **The slow paths' hooks tested before the call.** Each is an inline
   test of the runtime's `jitOn` and a call behind it, never the JIT's
   body inlined: the additions' marks (`addMark`, `stringMark`,
   `addImmMark`, `addPropMark`, which no longer test the JIT themselves),
   the BigInt operators' `regBigOf` (a method, no longer a closure called
   on every BigInt result), `regSetProp`'s `jitNotePrimWrite`,
   `regColdWrap`'s `regColdWrapJIT`, a back edge's `regBackEdgeJIT`, a
   first call's `newRegCallsCounted`, a resumption's count, the native
   frame stack's `nativeGrowUncount`. A note that is the JIT's alone moves
   into the feedback dispatcher's handlers with the operand lattice
   (stage 1).
2. **What only the JIT calls lives in its files,** or where a range ends,
   so that it moves none of the interpreter's code: `bigRelease`, which
   had been 1,376 bytes among the BigInt operators, the marking forms,
   `regGenCaught`, `runRegFor`, `makeClosure`, `typedWrite`, the host
   hooks' init (`jit_hosthooks.go`), and the feedback dispatcher's
   handlers, after plain's (`native_handlers_feedback_<arch>.s`), not
   between them and the stubs every exit runs. `frameAt` and `topFrame`
   inline with the JIT built in as without it.
3. **`closureCode`'s hot fields first.** `jitCodeFields` is second to
   last, so that `rhCallW`, `regCallSlow`, `regRunFD` and `nativeLoop`
   read the call path's fields at plain's offsets (`reg` had been at 0xd0,
   not 0x70); `TestJITFieldLayout` holds it.
4. **Plain's layout-lock targets for the JIT's configurations,** as the
   WebAssembly configurations have (`TestJITConfigsAtPlainTargets`), with
   positions where the JIT's code before them had moved the interpreter's:
   KO after the JIT's files, IN after `New`, CC at `concat`, BU and CN in
   the native dispatcher's Go side, WE and LR in the call path.
5. **The gate.** `hotdiff -parity` between an untagged and a tagged build
   compares the hot set's instructions (but for the JIT's entry from a
   call), its and the parity rows' Go functions' offsets modulo 4 KB, and
   the slow functions that carry hooks within 96 instructions;
   `placements -micro`, plain against tagged with the JIT off, runs at
   each stage's end and each release, no micro-benchmark 3% or more slower
   at both placements.

What the lock holds no position for still differs: the closures after the
JIT's files' closures, the groups of generics the JIT's code instantiates
first, and the Go table's handlers after `rsAdd`, each hook in them a
test and a call longer.

### Inlining, loops and redundancy

- **Polymorphic inlining,** up to four targets a site, dispatched by a
  target check, as TurboFan takes four and Maglev inlines polymorphic
  calls. Today a site inlines only the one function its cache holds and
  its code learned it calls (internal/jit/README.md, "Inlining").
- **Sizes** calibrated to V8's bytecode (performance-plan.md, "Inlining
  sizes calibrated to V8's bytecode"), with TurboFan's bounds, 460 a
  callee and 920 cumulative, and the call frequency at 0.05: with one
  optimizing tier it takes TurboFan's bounds, not Maglev's tighter
  100-byte, 0.95-frequency ones.
- **The call sequence:** the frame-room check moves to the entry, one
  check for the largest callee window, `frameroom` being 3.6 to 4.0% of
  native samples on Richards and DeltaBlue.
- **Loops (W2):** OSR compiled apart, then the innermost loops peeled once
  under Maglev's 400-byte bound, with a loop-effects summary (the slots
  and shapes it writes, whether it calls) that lets the peeled
  iteration's checks and loads leave the body -- array checks, invariant
  objects' shape guards, upvalue loads, DeltaBlue's `this.v.elms` and its
  length -- and the WebAssembly optimizer's `licm` for the pure values
  left.
- **Redundancy across the CFG (W3):** `knownShapes`' facts meet at merges
  by intersection and survive loop headers for objects the loop's effects
  do not touch; the poll is shape-safe, since it runs no script; a
  transition forgets only its own object, and a fresh allocation is
  distinct from every other; stable shapes survive calls through W1's
  dependencies; the same facts cover `objectof`, kind bytes and `typeis`;
  field loads are eliminated and stores forwarded through a cache of
  (object, slot) to value that a maybe-aliasing store or a call kills;
  `keep`, `kept` and `propwrite`'s alias checks are trimmed where
  liveness allows. It is one forward walk of the dominator tree, linear
  in the function as `TestJITCompileLinear` requires.

**Why.** V8 measures Maglev's inlining at 1.37x the suite, 2.9x on
DeltaBlue, 2.4x on RayTrace and 1.7x on Richards, but most of it is what
comes after inlining. The calls V8 inlines and we call are 19 to 21% of
DeltaBlue's native time, 6 to 7% of Richards' and 1 to 4% of RayTrace's
and EarleyBoyer's; polymorphic inlining alone is +2.5 to 5% of the
composite. DeltaBlue's plan loop re-walks `this.size()` and
`this.constraintAt(i)`, about 230 instructions an iteration, because
`c.execute()` is an opaque call; they are hoisted only once `c.execute`
is inlined *and* `this` is not an OSR phi. With W2 and W3 the whole is
+5 / +8 / +11%. Trial inlining, which the baseline makes possible, is the
next project's (D12).

**Compile cost.** Inlining drives the build and emit phases; raising
HotSpot C1's inline size from 35 to 50 bytes cost it 24% compile time for
nothing. Peeling adds 3 to 8% on loop-heavy compiles (zlib, Mandreel) and
about 1% on Typescript, and OSR compiles are extra compiles; W3 is net
plus or minus 2% (+2 to 4% in build and optimize, -1 to 3% after). This
part makes its own case per phase on Typescript, Mandreel, zlib, PdfJS and
Gameboy, with W3's and W1's savings beside the inlining's cost, within
stage 2's gain (D7).

### Regular expressions and strings

The matcher compiles to machine code already (internal/jit/README.md,
"Regular expressions"); what is left in Go is the glue and the results,
which move to routines: the leaf's `exec` glue (`lastIndex`, the
captures' substrings); `replace`'s template expansion and its result's
building (`jitReplaceLeaf`); short concatenation, Splay's `joinParts`
through `jitConcatStub`, made natively into pooled noscan bytes; and for
longer strings the string parts V8's cons strings are, which
`partsBuilder` already is in the interpreter. Patterns the code refuses
(lookarounds, leftward reads, backreferences under `i` over UTF-16) stay
the matcher's.

RegExp is the suite closest to Node (2.2x); 66% of it is the leaves,
`regexpLeaf.match` 20% and `jitReplaceLeaf` 25%, and Splay's
concatenation is 20%. Halving the glue would give RegExp about 1.2 to
1.4x and Splay 1.1 to 1.2x (*estimate*), +3 to 7% of the composite, and
these are the gaps that widen on the M5 Max (RegExp's by 14%, Splay's by
10%).

### The backend

- **Branches and constants (W5).** A comparison feeding a branch is fused
  with it, never materialized; boolean phis (`||`, `&&`) are threaded
  into the branch that tests them, by the WebAssembly optimizer's
  `thread`; a `truth` of a known boolean or number folds; constants are
  immediates or stay in loop registers; two-address copies go. Richards'
  `(this.state & STATE_HELD) != 0 || ...` takes 63 instructions today --
  a materialized `ucomisd`, `setz`, `setnp`, a phi of boxed booleans and a
  `truth` -- against V8's 6, 37.7% of `schedule`'s samples.
- **Registers (W6).** DX (`Stack`) and a scratch register are freed, for
  nine allocatable general registers on amd64 against seven now; cell
  addresses are rematerialized rather than spilled to the context; the
  int32 phi budgets (`intPhiBudgets`, five now) follow the registers
  left. Stage 7's int32 work needs it on amd64: NavierStokes' inner loop
  has five int32 candidates besides bases and lengths. arm64 has the
  registers already.
- **Cell-free property access (W7).** Both words are read through the
  slot's address, `[table+off]`, after c1 `[obj+off]`, and the cell's
  address is never materialized, kept live or spilled; Richards spills
  three such addresses an iteration.
- **Allocation, lsra's strengths in mir (W8).** mir keeps its own scan:
  its single-span intervals and hints are cheap, it needs no function
  built for it, its spill classes spill least on four of the five
  programs the lsra shadow measures, and it takes a function of any
  size, which lsra's dense liveness would bound and so need mir behind
  it. What lsra does better is taken into mir one part at a time
  (stage 2's lsra bullet has the figures): its phi coalescing, webs of a
  phi and its arguments joined where they do not interfere, at mir's
  hints and groups, with the spill classes kept, which leaves 78 to 96%
  fewer weighted edge moves on four programs while zlib keeps the
  classes' sharing of the phis' slots; slots coloured by liveness with
  holes, which uses 50 to 70% fewer slots (Typescript 10,962 against
  27,318); and its liveness, 64 registers at once, cheaper than mir's
  on all five programs. Each part is judged first by the
  shadow's own measures on the same input -- spill cost, edge cost,
  slots, against both mir's and lsra's -- and then as code runs. A named
  case among them, rematerialization: a value cheap to make again from
  an operand that stays live -- a `toi32` of a double that stays live,
  which stage 4's value numbering keeps across blocks as an int32
  beside the double, where each block had made it again -- is made again
  where it is used rather than spilled (the numbering added 48 spills
  over Gameboy's compiles and 25 over Typescript's). Another: a guard's
  pointer whose root is an entry's slot load is read again from its
  slot rather than spilled. Of the pointers from outside an innermost
  loop that its body uses while the loop's header's state holds their
  tagged value too, most have such a root (87 of 114 over the V8 suite,
  261 of 448 over Octane); every such guard reading its pointer again,
  in a build for counting with W2's peeling, took the spills' accesses
  inside loops 6.3% lower over the V8 suite and 0.7% over Octane, the
  code 0.3 to 0.4% larger. The rest -- kept copies,
  loads from cells, phis: 27 values over the V8 suite, 187 over Octane
  -- a frame state that held the guard's pointer, re-tagged at the exit,
  would free, a change of the states' representation taken here rather
  than in stage 4, its design and costs in the design note on pointers
  in exit states.

W5 to W7 together are +1.6 / +3.3 / +6.8% of the composite,
compile-neutral or cheaper, changes in ssa and mir alone that touch
nothing the interpreter runs. W8 is not projected: what fewer edge moves
and slots buy as run time is what its first part measures.

### Compile speed

Typescript's compiles today, 643 at 0.69 ms each (`-jitcompile`, on the
Ryzen 9 9950X3D2):

| Phase | Share | What drives it |
|---|---:|---|
| build | 37% (164 ms) | the feedback's answers, 15% of a compile; the callees inlined, lowered and built |
| optimize | 18% (79 ms) | its rounds, which make the backend's input small |
| allocation | 20% (88 ms) | mir's linear scan: prepare, uses, liveness, intervals, hints, scan, saves |
| emit | 20% (89 ms) | instruction selection, edges, exits, 65 kinds of cold code (about 23% of the code) |
| encode | 5% (24 ms) | of it loop alignment 3 to 10% |

Outside the phases are the lowering, cached per function, the snapshot
and the placing, with two protection changes a compile; beside them, 77 MB
of garbage a run, and half of all compile time spent recompiling after
deopts.

What each part does to these phases is its stage's compile-time line
below. In sum (*estimate*): recompiles after deopts, half of today's
total, fall from 25% of compiles to 10% or fewer; the snapshot as a copy
of the caches' data, made once a function and reused by the callers that
inline it, takes the build 15 to 25% down; the WebAssembly optimizer's
workspace discipline (chunks, arenas, stamped tables) takes the garbage
from 77 MB a run to 20 and the time 5 to 15%; cold code as jumps to shared
routines takes emit 10 to 20%; `internal/jit/lsra`, the WebAssembly
optimizer's allocator, which takes 58 of its 168 µs a function, may take
allocation 20 to 40% down if it carries over, decided on `-jitcompile`.
Polymorphic inlining (+5 to 15%) and elements kinds (+2 to 5%) are what
must make their case; the wave as a whole moves a Typescript compile -1 to
+4%, every phase within +10%.

Of the WebAssembly optimizer, the backend is shared already (the
assemblers, the arena). Its allocator, its workspace discipline and three
passes carry over -- `bce`, bounds from values, once indices are int32s;
`thread`; GVN's stamped tables -- and `licm` serves W2. Its IR does not:
JavaScript needs guards, frame states and exits, which typed code has no
use for.

### Both architectures

Every part lands on amd64 and arm64 together, as the backends always
have. nativegen emits both architectures' stencils and routines; arm64's
stencils patch imm12, imm19 and imm26 fields and carry large-offset
variants; jumps from the arena into Go's text use `BR Xn`, since arm64
has no 128 MB guarantee; each placed batch flushes the instruction cache
once. Each stage's arm64 code runs under qemu's linux/arm64, and the
integration in CI's `ubuntu-24.04-arm`. Timing stays on the Ryzen 5 3600,
and the maintainer checks each stage's per-suite ratios on the M5 Max
(D11), where the Go-bound suites (DeltaBlue, Splay, RegExp) are wider, so
stages 7 to 9 weigh more there. Hardened darwin processes stay
interpreted; a path through libSystem's JIT write-protect toggle without
cgo is to be verified, not assumed.

### Open items

What the work found that the architecture above does not yet place.

- **Native await.** Done. Stage 1's operand lattice found it:
  `async_await` +4.9% with the JIT at every placement, the feedback
  handlers' recording in a loop that stayed interpreted because each
  `await` left native code. An async function's await that the
  interpreter goes on past in place -- the frame resumed by its await's
  job, no job queued, the value settled -- native code goes on past in
  place too, with no exit (ssa's `OpAwaitReady`, `GoAwait`;
  internal/jit/README.md, "What is entered where"), and an async
  function's call is a settled call of Go to the profit model. A
  suspension that waits still returns to Go's job queue, whose promise
  side stays Go's. Measured with the JIT at `-k 2`: `async_await` 20.35
  to 4.70 ns (-76.9%), `async_busy` 5.94 to 4.33 (-27.1%), the other
  async and generator rows level, the micro set's geomean 0.998, Octane
  +0.2% and ssr +0.1% (none awaits), compiles unchanged. Projected:
  `async_await` -71 to -83%, `async_busy` -16 to -18%, `async_call` -7
  to -13%, which measured level, its loop judged slow for its calls of
  the async callee. Suspensions made by Go at once, and for await's and
  yield*'s steps as calls of Go, measured within 1.3% and were left out.
- **A loop's compile decided by a bridged level's take.** Closed. A call
  of Go from levels the handlers' bridge entered has Go take those
  levels (`jitBridgeTakeAll`), and each take forces a back-edge check on
  the interpreter's frame below; where a loop compiles for its frame is
  then decided by which calls of Go happened to be made, not by its
  own work. Native number-to-string conversion took 33 such calls a
  render out of ssr's renders, and the shared budget, no longer forced
  on an `aa` frame, ran out in an interpreted `Za`'s loop, which
  compiled for it: one compile more a render, about 0.7 ms, FirstRender
  +0.9%, steady Render level. A take should not force the check that
  decides when a loop compiles. A second instance, with short string
  sums made natively: Typescript's ForStatement.prototype.emit lost its
  callee compile, which its caller's megamorphic `ast.emit` had asked
  for from a level with a native context (`jitRegCalledOften`); with
  fewer calls of Go taking the bridge's levels, the call reached the
  code-less callee from a level with none, a call of Go that runs it in
  the interpreter and asks nothing, and its 234 runs a run stayed under
  its own first compile's 399. A function's tier-up should count every
  invocation whatever its caller's level, as V8's interrupt budget on
  the function's own FeedbackCell does.

  Closed by three rules (internal/jit/README.md). A call of Go from
  native code of a callee with no code asks the callee rule as the
  handlers' calls do (`jitRegCalleeAsk`), whatever the site's cache and
  the caller's level. A callee is compiled for its native callers only
  once its own runs, each its work, are past V8's budget for feedback
  allocation (`jitBudgetForFeedback`, `jitRegFedOwn`), on every route,
  run by jitIn meanwhile (`jitInKnown`, `jitRegArmFed`). And a
  function with code raises a loop's urgency where its own frames spent
  their OSR budget (`jitRegArmEdges`), a check of the runtime's
  interrupt budget only once that much of its own work is done since
  the last raise. Projected: the base's callee compiles back,
  ForStatement.emit's among them, loops compiled by their own work, and
  a small change in the number of compiles. Measured: ForStatement.emit
  compiled for its callers at its 12th run, whichever level calls it,
  where the base compiled it at its third (and its tests: a callee
  compiled at the same run from a level with a native context and
  without); Za's loop compiled once in the server rendering, at its
  own budget, every run. The feedback minimum leaves callees that run
  fewer times than it uncompiled: 89 compiles fewer over Octane's first
  runs (1416 to 1327), 2345 over the micro-benchmarks' (12293 to 9948,
  their file's load in each), most of them functions run under a
  hundred times -- Gameboy's rarely run opcode handlers, PdfJS's font
  set-up, the micro-benchmarks' set-up lambdas -- and deoptimizations
  fall with them, Octane's 337 to 323, the micro-benchmarks' 1506 to
  1036. The compiles' time, each phase over Typescript, Mandreel, zlib,
  PdfJS and Gameboy, fell 2.2% in all, Typescript's 2.9%. Run by jitIn
  while unfed, such a callee's calls cost no call of Go: Gameboy's first
  run in the background, 2.7% longer with each a call of Go, is the
  base's again.
- **Optimized code's calls of a callee's baseline code.** Closed. A call
  optimized code makes of a function with no optimized code is jitIn's,
  by the feedback table's handlers, or a call of Go, which enters the
  callee's baseline code at its entry word; never the baseline code
  from the optimized code, as TurboFan's and Maglev's calls enter
  Sparkplug's code through the function's code entry. jitIn runs the
  handlers because baseline code's returns count no runs, so a callee
  run by it was never compiled (Gameboy's opcodes' functions). In
  Gameboy's first run in the background, 20,776 calls by jitIn ran
  their callees by the handlers, and 6,952 calls of Go entered a
  callee's baseline code. The change: baseline code's returns count the
  runs as the feedback dispatcher's do (`regTickRet`'s count and
  `jitEnters`), on both architectures, and jitIn dispatches to the
  callee's entry word (`jitBLEntry`) where it has one, as the owned
  variant's calls do.

  Closed: baseline code's returns already counted the runs -- they are
  the feedback dispatcher's handlers (`TestBaselineReturnsCountRuns`)
  -- and jitIn had run the feedback table because the context's table,
  as a return's dispatch left it, was the calling level's tier. jitIn
  now sets the table at each call by the callee's tier and enters its
  baseline code at its entry word (nativegen's `jitEnter`). It takes
  the callees it took before, no more: what changes is what runs for
  them. Projected: 30-50 ns a call of a short body, Gameboy 0.3-0.8%,
  Typescript 0.15%. Measured on the Ryzen 5 3600 with the queued
  callees' change beside it (placements, k = 4): the micro-benchmarks'
  geomean 1.000 with the JIT and without; the V8 suite 75.7 to 75.4 ms
  steady, Octane's first runs RayTrace -8.1%, PdfJS -3.3%, Box2D -3.1%
  (with the baseline negation's lattice, which the entry's runs of
  baseline code exposed), Octane's total steady 1837.5 to 1853.6 ms,
  Typescript +1.9% (faster at one placement), AWFY and ssr level; the
  interpreter's hot code the same, the feedback handlers 30 instructions
  longer.
- **jitIn for callees whose compile is queued.** Closed. A function whose
  compile is under way in the background has `jitEnters` set until its
  code is installed, and jitIn takes no such callee: each of its native
  callers' calls is a call of Go for the whole of the queue's wait,
  about 250 ns of it a call. Gameboy's first run in the background
  makes 5,000 to 7,000 such calls, at the base as at the change (5,254
  and 7,323 in two runs). jitIn could take a callee whose only reason
  for `jitEnters` is its queued compile, its runs counted as before,
  and leave its calls to Go again at the install.

  Closed: a callee with no code whose compile for its native callers is
  queued, or one they know, stays jitIn's while it waits
  (`jitRegQueuedByJitIn`, `jitRegArmQueued`); its returns count
  `jitQueuedPeriod` (16) runs between the calls of Go that look at the
  compile, count the period's work toward it, and install it once done.
  Projected: Typescript's first run in the background about 0.5% less,
  Gameboy's about 1.3%, Box2D's about 0.4%. Measured on the Ryzen 5 3600
  with direct entry beside it, Octane's Typescript, PdfJS, Gameboy and
  Box2D with compiles in the background: 1145.4 to 1116.2 ms steady
  (-2.6%), 2154.1 to 2118.0 first and steady (-1.7%); Gameboy's first
  run 183.1 to 173.3 (-5.3%, faster at every placement), Typescript's
  steady run 964.4 to 933.7 (-3.2%), its first 1678.9 to 1652.0 --
  more than projected, the queue's waits longer on six cores than the
  Threadripper's counts were taken on.
- **Functions left invalid after a deoptimization at an inlined copy.**
  Closed, with no change: its premise was wrong. Typescript's
  walk*Children functions inline the walker's walk, and a guard of that
  inlined copy failing invalidates their own code, as any of its guards
  would; they are not compiled again because they are barely called
  after it -- walkBoundDeclChildren 50 times, walkForStatementChildren
  8, walkTrinaryExpressionChildren 9 -- their callers' code inlining
  them, which runs their work natively. Typescript's scanner,
  Scanner.prototype.innerScan, deoptimizes 14 times, each at a site of
  its own not fed before (method/unfed, read/unfed) as the scan meets
  new cases, and is compiled again after each, the last near the run's
  end. A function invalidated so is compiled again once a fresh budget
  is spent on every route that calls it: the calls of Go native callers
  make (jitRegGoCallMade, regEnterW, jitRegEnter, jitRegCallTier)
  count it. The budget's raises (jitRegWarmUp: 388 in Typescript's
  run, against 7,785 budgets spent) are each an inline cache's change
  since the budget began -- a site first filled, a polymorphic one's new
  shape, one giving up to megamorphic -- as V8's NotifyICChanged raises
  the budget at each such change; a megamorphic site, once it has given
  up, moves no mark (jitFeedbackMark, the count of the caches'
  learnings). A function whose sites keep
  changing every few hundred invocations -- a type check's switch
  meeting new node kinds -- waits for them to settle, as in V8.

  The raise counted from the change is V8's rule: NotifyICChanged raises
  what is left of a function's budget to 500 invocations' worth wherever
  ShouldOptimize would optimize it, which tests no hotness -- the budget
  does that -- but only whether the tier is allowed for the function, so
  every change of an ordinary function's caches raises it, never lowering
  it (src/execution/tiering-manager.cc). Three other rules were counted
  against it and not taken. Raising a first compile's budget from the
  check, a recompile's from the change (counted on a Threadripper PRO
  9985WX, each Web Tooling tool alone, six runs, instructions: 0.29%
  fewer over the 18 tools, coffeescript 0.7% and typescript 2.2% fewer)
  timed on a Ryzen 5 3600 1.6% faster over Web Tooling's first runs
  (uglify-js -9.3%, typescript -6.0%) and 0.4% slower steady, babylon
  +8.4% and uglify-js +3.2%, Octane +0.8%: a function whose caches change
  once in each budget is never compiled under it (355 of Web Tooling's
  that V8's rule compiles), and its compiled callers leave to Go at each
  call of it -- uglify-js's `_clone` left its code 38,808 times in six
  runs, 633 under V8's rule, at tail calls of methods Go made -- and
  ssr's FirstRender ran 108 runs of React's `createElement` to their end
  in the interpreter, 2 under V8's rule. Not raising at a change before the
  budget is spent counted 3.6% more instructions over Web Tooling
  (prettier +22.7%, coffeescript +10.8%) and Octane 1.8% more. Counting
  every raise from the check, as before 0b462d923, was 1.4% faster over
  first runs and 2.3% slower steady, buble +32%.
- **jitIn's levels.** Open in part (its last paragraph). jitIn took a
  callee only from a level whose native context was its own and current
  (`jitInAttach`, `jitIn`'s checks). In Typescript's first run in the
  background about 54,000 calls of Go were of callees jitIn takes,
  refused at the level: its
  native context stale (missed: stale code, 38,525 calls in the
  foreground run's counts), the call made from an inlined frame (13,688),
  or attached to another code's level (26,460). Each is about 250 ns, a
  few per cent of the run. Rebinding a stale context natively, as
  `jitRebind` does for a later run of the same code, and calls from
  inlined frames are the two to look at first.

  Measured since, jitRebind's checks replayed in Go at each of the
  foreground run's misses: of the same code's (stale run and stale
  locals), 13,300 are not refusals at all -- every check passes; the
  call reached Go for another reason, its callee not jitIn's yet, and
  became so at the call's own ask (`jitInGoCall` runs after the call),
  Go attaching the level then -- and 9,400 are refused because the
  run's frame is not the runtime's top frame. So rebinding the same code
  at another window or run, as first projected for about 33,000 calls,
  has about 9,400 to win. The lever is the top-frame check: 36,400 calls
  across the kinds, 27,100 of them a level of other code, where Go has
  made the frames of native callees' levels past the run's
  (`jitRegNestedBegin`, `jitInMakeFrames`); 11,300 more are a level of
  other code whose closure's register code is not the state's.

  Measured again at the frame depth native code runs the level at (the
  replay above had run inside Go's call, past the frames Go makes for
  it): no miss fails the top-frame check; 39,161 were levels of other
  code, which jitIn then rebound natively (`jitRebind`, gone since), and 23,254 the
  same code's whose checks all pass. With the rebinding, Typescript's
  misses of other code fall from 39,093 to 21,333 and its attaches from
  62,523 to 43,140. What is left, counted natively: 24,464 of jitIn's
  entries are refused at their first check, the level one the bridge
  entered from the handlers' frames (abi.Context's Native), which Go
  takes over (`jitBridgeTake`) before it gives it a native context --
  stage 6's one loop removes that; and about 18,500 misses, of either
  code, whose calls reached Go without entering jitIn, not classified
  yet. Calls from inlined frames (16,754) are still Go's.

  The rebinding of other code: projected, about 39,000 calls of Go
  fewer, Typescript -0.4% to -0.7%. Measured on the Ryzen 5 3600
  (placements, k = 4), 17,700 of them recovered: Typescript's run 2010.9
  to 1991.5 ms first and steady (-1.0%, its first run faster at every
  placement), 1047.2 to 1041.0 steady; with compiles in the background
  1646.1 to 1629.1 (-1.0%), 975.1 to 962.1 steady (-1.3%); at
  GOMAXPROCS=1 its steady run -1.5%. The micro-benchmarks' geomean
  1.000, the V8 suite, Octane's total, Are We Fast Yet and ssr level,
  the compiles' time 0.9% less. Open still: the bridged levels and the
  misses that do not enter jitIn, above.

  Closed in part by stage 6's one loop ("One loop", below): every level's
  calls by the handlers are made on its loop's native context, so that
  no level is attached or rebound and none misses a stale context, and a
  level the bridge entered makes them too. In Typescript's run on the
  spot, the calls of Go of callees jitIn takes that are left to Go are
  now those made from an inlined frame (9,026), from a native callee of
  a level the bridge entered (29,327), and those jitIn finds it may not
  make there (11,586 "left: other", 739 for want of a frame block).
- **Unmade objects at exits that write the frame themselves.** Open.
  Go makes the objects escape analysis left unmade of the slots the
  exits' descriptions and the call states' records name so
  (`jitRegMaterialize`, `abi.RecordVirtual`), no longer of every slot
  whose bits look like such an object's word: a double read from a
  Float64Array, which typed code keeps raw, left where a frame's homes
  lay, had been made an object of garbage. An exit that writes the frame
  itself -- where a description cannot say where a value is, or that
  goes on natively, a yield's or a catch's -- names its objects to no
  one, so the compile of one to a state that names an unmade object is
  refused (mir's `noUnmadeAt`, `-jitreport`'s "unmade object at a native
  exit"), not marked. None did in the VM's tests or in any suite. The
  marking, should a program reach one: its records' flag
  (`abi.RecordVirtual` in the immediate the exit's code stores) and
  `exitDeferred` refusing a VirtualWord constant, so that it is a record.
- **Hardened darwin processes.** Refused (internal/jit/README.md,
  "Darwin policy"): with `com.apple.security.cs.allow-jit` a hardened
  process may map one `MAP_JIT` region, and the tier maps one for each
  arena. Running them natively would take one process-wide `MAP_JIT`
  reservation that every arena's chunks come from: reserved once, at the
  first arena's placing and for every runtime's budget together, with no
  range added as one fills, its chunks taken and given back by arenas
  under a lock of the process's, and `CodeWord` finding a chunk's arena
  by the chunk. It needs a Mac to test: a test binary signed with the
  hardened runtime and the entitlement (`codesign --options runtime
  --entitlements`), as `TestDarwinHardenedRuntimeRefused` signs one
  without it.
- **Megamorphic named reads and writes in Go.** Open, sized only. A
  property read or write that native code leaves to Go -- a megamorphic
  site's miss (ssa's megamorphic read), or an accessor the code does not
  inline nor call natively -- is a call of Go at each run (`get_prop`,
  `set_prop` among `-jitreport`'s register calls of Go). One run of Web
  Tooling's 18 tools, a process each: 465,687 `get_prop` and 140,084
  `set_prop`; Octane's 15 benchmarks: 69 `get_prop`. Which of the two
  each is, and how many a native path would keep, is not yet counted.
- **Valid code's holds within a long turn.** Open. Code the cache keeps
  holds strongly what its guards compare with and what it inlined, while
  it may run (internal/jit/README.md, "The code cache, budgets and
  memory"); only a return to the host parks it (its holds made weak), and
  a turn may last as long as the program. coffeescript run 70 times in
  one turn (v8bench's fixed mode runs a tool's runs in one turn, six
  returns to the host a process) holds 56.2 MB of earlier runs' objects
  through valid entries mid-run, of 612 MB live (heap dumps, every object
  sampled, after the call caches' and the learned state's holds were
  bounded). Letting go of them inside a turn needs a safe point at which
  no frame, context or inlined level runs the code, and a choice of the
  code the rest of the turn will not enter again: a prototype that parked
  all code no run used at back-edge checks made coffeescript worse,
  6,783 unparkings and live at its end 790 to 3,020 MB. Parking all such code at the first return after each of the
  collector's cycles, rather than as the running pays for it, was
  measured and set aside: with a collected function's code let go of at
  its cycle (`regDropGone`) it saved about 10 MB at Web Tooling's end and
  nothing measurable elsewhere, and cost ssr's Render 0.4% of its
  instructions, its code taking Go's property paths after unparkings and
  compiles again of code whose inlined closures and holders, a turn's,
  had died.
- **Slow verdicts that outlive their cause.** Measured, not built. Four
  verdicts take a function's code away until a count of calls has passed:
  Go stops entering code whose stretches' work does not pay for its
  entries (`jitRegJudge`, the loops' and runs' checks; lifted after
  `jitNativeRetry<<slowBackoff` of the interpreter's calls,
  `jitRegRetrySlow`), and native callers stop calling code whose own
  calls of Go cost more than its work as a callee, or that leaves too
  often (`notNative`, lifted after `jitNativeRetry<<(nativeBackoff-1)` of
  Go's calls, `jitRegRetryNative`, or as many declined ones). Neither retry asks whether the cause
  is still there, and each relapse doubles the wait. A verdict earned by
  calls of Go that learning has since removed would be stale; V8 keeps no
  such verdict (a feedback change re-triggers optimization; only too many
  deoptimizations disable it). Counted on Web Tooling, one iteration, with
  property calls of Go leaving when due and own getters taken from the
  cache: 595 verdicts, 550 by stretches, 29 by leaving too often, 16 by
  a callee's calls of Go, none by a run's. 353 functions had
  stretch verdicts alone, 1.06 million calls served under them, 968,000
  of those in the 93 that re-earned the verdict after a lift: their
  cause, entering, is not one learning removes. 19 functions had only verdicts earned by calls of Go,
  14,300 calls under them, at most about 0.05e9 instructions; 9 had both
  kinds, 106,000 calls, relapsing through their stretch verdicts. Octane:
  16 verdicts, all by stretches. A rule lifting a verdict earned by calls
  of Go once the code learns or is compiled again would buy about 0.04e9,
  and was dropped. The getter that motivated it (Web Tooling's
  `get: function () { return _definitions[key]; }`, cli.js:2367, behind
  34,800 reads of Go's a run) is judged by its stretches and judged
  rightly: its keyed read of another own getter is Go's by design, so each
  entry ends at a call of Go. That keyed read is the next item.
  A stated cost, not a regression: the stretch verdict pays and is kept.
  Counted in instructions (medians of 3, `-n 3` with the JIT, on a
  Threadripper PRO 9985WX) with the verdict turned off, Web Tooling's
  prepack runs 2.82% more, babel-minify 4.27%, babel 2.46%, prettier 1.42%
  and terser 1.34%, the other tools -0.45% to +0.99%, the V8 suite, Octane
  and Are We Fast Yet within 0.24%. A relapse, the verdict earned again
  after a retry, costs at most the retry's 64 entries at under 20 units of
  work each: 10 on Octane, 7 on Are We Fast Yet, 92 on the
  micro-benchmarks and 263 on Web Tooling (prepack 43), under 0.001% of
  any suite's instructions. The retry is the check of whether the cause
  holds: the cause is the work an entry does, which only entering
  measures. Prepack's relapses once property calls of Go began to leave
  when a compile is due (cli.js:914, babel's `isX` wrapper, 3 to 5
  verdicts; `is`, 1 to 4) are this rule working: those functions do about
  8 units of work an entry, and more of their callers now call them from
  the interpreter, where running them in place costs less than entering.
  A verdict a callee's own verdict caused -- a caller's window mostly calls
  of Go to code judged slow or not native -- was 1 of 2,496 across every
  suite (jshint's cli.js:370352), too rare for a rule.
- **A keyed read of one name's own getter.** Done. An element read whose
  key is a string naming one atom, at a site whose receivers have a getter
  by that name -- a bundle's re-export of a re-export, babel's
  `get: function () { return _definitions[key]; }` (cli.js:2367), `key` the
  closure's -- was Go's from native code by a stub (`jitGoIndex`), which
  cannot run a getter, so the read left there. Called natively by its
  readers (a named read of its own getter), the re-export getter left at
  every call; after 64 such calls it was not native (`jitRegUnwound`), its
  readers' reads went to Go, and it ran in the interpreter. The site now
  learns the key's atom with the getter's case (`jitKeyedAccessorSeen`)
  and is compiled as a named read's accessor site behind a test that the
  key is the atom's string (`OpKeyIs`), as V8 reduces a keyed load whose
  feedback names one property to a named access behind a name check
  (compiler/js-native-context-specialization.cc, `BuildCheckEqualsName`);
  any other key is read as before. Counted on Web Tooling's babel-minify,
  the one tool with such a site, one iteration: named reads left to Go
  that the re-export getter answered, 36,312 to 237; its 41,000 calls run
  by the interpreter as slow, 40,204 to 2,325; not-native verdicts, 6 to
  0. Not yet: the getter inlined at the keyed site (it is called), a site
  of more than one key.
- **Object.keys from native code.** Open, small. Native code calls Go for
  `Object.keys`, which answers most receivers from their shape's cached
  keys (`shapeKeys`) and copies them into a new array. Counted on one Web
  Tooling iteration: about 109,000 calls, 90,000 of them native code's
  calls of Go; 104,000 answered from the shape's keys, nearly all of 1 to
  8 keys; Octane, ssr, AWFY and V8 make almost none. A call costs about
  1,850 instructions from a native loop (four keys), of which allocating
  and filling the array natively would take about 840: about 1,000 a call
  is the call of Go, about 0.10e9 an iteration (0.08% of Web Tooling).
  V8's `Object.keys` is a builtin (builtins-object-gen.cc, `ObjectKeys`)
  that copies a fast receiver's enum cache into a new array without the
  runtime; the shape's keys are that cache here. Built, it is a native
  routine for an ordinary object whose shape has its keys cached, Go for
  any other.
  Counted by kind of call in one run of the 18 tools, a process each:
  68,445 as a method's call (`call_method_w`) and 57,106 as a plain
  call (`call_w`). A function whose work is the call and a loop over
  its result -- the harness's `extend`,
  `Object.keys(from).forEach(...)`, entered from the interpreter -- is
  judged slow by its stretches when it has code: its one call of Go and
  the crossing at each entry outweigh what it does natively.
- **Array iteration built-ins called through Go.** Counted, not big. One
  Web Tooling iteration makes about 14,000 calls of Go of `map`, `filter`,
  `forEach` and `reduce` from native code (10,400 of them `map` in tail
  position, `tail_call_method_w`), the built-in's loop then calling the
  callback from Go; over all callers these built-ins walked 860,000
  elements in 61,000 calls, about 15 a call. At some hundreds of
  instructions a callback called from Go, about 0.1 to 0.2e9 an
  iteration. Octane, ssr and AWFY make fewer than 100 such calls. The
  tail-position `map` calls are where to look first.
  `forEach` alone, from native code that does not run its native loop:
  4,469 calls of Go in one run of the 18 tools, 32 a run in `extend`'s
  code; whether these are the calls made before the callback has code
  is not yet shown.
- **One failure of TestJITSameWorkWhileMarking.** Cause found; the
  learning counter closes it. A CI run on Windows (an AMD EPYC 9V74) at
  bdb779c38 had three of the register form's tests differ by one or two
  calls of Go while marking -- prop_create 963 against 962,
  random_shuffle 26 against 27, regexp_replace 96,093 against 96,095 --
  with their exits, entries and deoptimizations equal. The warm-up asks
  whether a function's caches learned while it spent its budget
  (jitRegWarmUp) by a mark, jitFeedbackMark: a linear sum of each cache
  entry's shape, holder and chain addresses, each times a prime, weighted
  by its cache's index plus one. Where a run allocates its shapes at one
  stride -- a shape for each prototype, 0x150 bytes apart, in
  `mega_add`, the first test of its group -- the entries a fill drops and
  those it adds can sum the same: shapes at low bits 0xd650, 0xd7a0 and
  0xc930 left a cache and shapes at 0xd3b0, 0xd110 and 0xd260 entered
  it, 161,568 either way. The mark did not move, the warm-up compiled at
  once where it raises the budget, the test's loop entered native code
  six iterations early, and the counts of the tests after it differed
  from that. Whether shapes line up so follows where the heap puts them.
  On a Ryzen 9 9950X3D2, in batches run beside a load of other tests, it
  failed in 2 of 20, about 4 of 40 and 8 of 98, then in 0 to 2 of 80
  from one build to another, and in 0 of 160 once the logging build
  formatted its records after each run, which changes the heap the next
  run starts from; 20 runs without the load failed in none, and an
  earlier 388 repeats at bdb779c38, a9f450aed and d150b23aa, 200 of them
  four processes at once, in none. The race detector was clean in 8 runs
  under load on an AMD Ryzen Threadripper PRO 9985WX, and the
  cancellation above was seen with the cache entries logged. The
  learning counter -- a count of a
  function's caches' learnings, bumped where a fill learns -- replaces
  the sum, and the warm-up decides by no address. The test's holds also
  wait for the JIT's own count of cycles (jitGCEpoch), which a finalizer
  makes some time after its cycle: in one hold of 1,280, the runtime's
  count had moved and the JIT's not yet.
- **Octane Typescript's later iterations after a return's charge.**
  Closed, a stated price. c3a0a0b07 charges a return its position plus
  one, not its function's whole reach, so a function that mostly returns
  early spends its budget more slowly and is compiled later. On
  Typescript two such functions, typescript-compiler.js:17630 and
  :17475, are first compiled in iterations 4 to 6 rather than in the
  first three, and their compiles again as their sites learn come with
  them: 67 compiles in iterations 4 to 6 against 49 to 51 before, 723 by
  the sixth iteration against 751. Instructions an iteration on an AMD
  Ryzen Threadripper PRO 9985WX, against the commit before it: the first
  iteration -4.7%, the second and third +4.6%, the fourth to sixth +2.4%.
  With the JIT's clocks held, the fourth to sixth were +1.2% (the
  compiler's work +103M an iteration, the compiled code level), the
  totals level by the twelfth (+0.07%), and the 13th to 24th -0.4%, with
  30 compiles against 30 and the compiled code level. Native code's
  calls of Go grew by about 50M instructions an iteration there, offset
  in the same iterations by the compiled code and the collector. Timed
  over a run on a Ryzen 5 3600, 78acd1742 was -1.2%.
- **Web Tooling's coffeescript after the memory work.** A stated cost of
  the AST let-go and the memory work, measured at 78acd1742: Web
  Tooling's coffeescript with the JIT is 7% slower on a Ryzen 5 3600 in
  its steady runs (2.8% on a Ryzen 9 9950X3D2). Its live heap is 38%
  smaller and its peak 29% smaller, so the collector's goal, twice the
  live heap, is reached 30–40% more often. With GOGC=150, which matches
  the collection count, the difference is within the noise on the
  9950X3D2 and 2.3% on the 3600. With the collector off, 25 more
  compiles (+2.6%) land in the first six runs, and the time is level by
  the eleventh.

  Counted since on a Threadripper PRO 9985WX, coffeescript's six runs
  with the JIT at GOGC=100 and 150 (17 and 11 collections): the six
  collections more cost Go's marking alone (tryDeferToSpanScan,
  greyobject, scanSpan, scanObject by symbol), about 262 MB marked a
  collection, the live heap, so that the run marks 4.46 GB in all, less
  than the base's larger live heap over its 12 to 13 collections would.
  The engine's own work at a collection is the megamorphic cache's
  refill after its flush, about 350 fills a collection (15,844 fills in
  a run of one collection, 21,911 in one of 18), some 0.1 ms. What a
  Ryzen 5 3600 pays a collection beyond that would be its caches warmed
  again after each marking, which instructions do not show; it needs the
  CPU's counters there. Open, not for now. The compiles are the tiering
  rule's (a cache's change raises the budget counted from the change):
  counted with the raise from the check instead, coffeescript's six runs
  make 45 compiles and 15 deoptimizations fewer, over 60 functions --
  cli.js:354722 (an anonymous function of 3,368 instructions, deoptimized
  at method/unfed sites first met far apart) 9 compiles, detectEnd
  (cli.js:353747) 7, compileNode (cli.js:357680) 4, processComment
  (cli.js:116050) 3 -- and run 3.4% fewer instructions; typescript 1.6%,
  babel-minify 1.1% and prettier 0.6% fewer. The rule is V8's; the
  three counted against it, and why none is taken, are in the entry
  on functions left invalid after a deoptimization at an inlined copy.
- **Web Tooling's first runs after the AST let-go.** A stated cost of
  0ea3b47e9 (a function not called lets go of its AST, parsed again at its
  first call). Web Tooling loads its 18 tools with one file, and the one
  process placements times first runs in runs them in turn, so a tool's
  functions are first called many collections after the load, once their
  ASTs have gone, and are parsed again then: typescript parses 1,961
  functions again, 1.9 MB of text lexed (4.26 MB spanned, 2.35 MB of it
  bodies of functions inside them, skipped by a seek). The lexing and the
  parse cost what the load's parse of the same text does, about 40 to 60
  instructions a byte. Counted on a Threadripper PRO 9985WX, the
  instructions of each tool's one run, the collector on, runs with no
  collection inside the run, 78acd1742 against the same build with the
  ASTs kept: without the JIT typescript +4.3% (2.2135e9 to 2.3086e9),
  terser +2.4%, babel-minify +2.4%, chai +0.65%; with the JIT typescript
  about +2.5%. Against it, the whole process (load and all 18 runs):
  instructions -3.3% without the JIT (144.1-144.5e9 to 139.4-139.7e9) and
  -6% with it, the live heap after its collections 447 to 314 MB (with the
  JIT 551-561 to 427), peak RSS 891-935 to 673-693 MB. On a Ryzen 5 3600,
  four placements, the first runs of 78acd1742 against d150b23aa were
  typescript +9.1% (this cost and the next item's), terser +4.3%.
- **The first shape sweep's weak pointers.** Open, an optimization. A
  process's first sweep of the shape tree (sweepShapes, at firstSweep's
  49,152 shapes) makes a weak pointer for every transition it keeps, and
  weak.Make's locks and span specials are most of its cost: about 80 M
  instructions in Web Tooling, 4% of typescript's first run. Since
  644d43cdd (a prototype's change gives a shared layout the shared layout
  of the new prototype) buble's objects grow the tree, and the sweep moved
  from uglify-js's first run to typescript's: typescript +79.5 M
  instructions with the collector off, uglify-js -79.3 M, no other tool
  over 2 M but buble's own gain. A placement of a one-time cost, by count
  and by moving it back: with firstSweep at 51,200 typescript counts
  2.1267e9 against the base's 2.128e9, and uglify-js takes the sweep
  again. One sweep a process at both. Cheaper weak transitions would take
  it off whichever run it lands in.
- **Web Tooling's jshint, first run, without the JIT.** Open,
  unexplained. 5.3% slower at four placements on a Ryzen 5 3600 at
  78acd1742 against d150b23aa (521.7 to 549.5 ms), with its run's
  instructions level by count (+0.3%) and no collection inside the run at
  either; one run each on a Ryzen 9 9950X3D2 showed it 2% faster.
- **A shape's number and its size.** Open options, not taken. The number
  the caches hash a shape by (internal/jit/README.md, "What the caches
  hash") took the last of the shape's room: 112 bytes with no hole, 120
  with the number, in the 128-byte size class, which
  json_parse_new_layout, a layout for each object parsed, pays as 5%
  more live heap (81.8 MB against 77.8) and Web Tooling within its
  noise. Packing the shape's five bools (unique, loose, generic,
  borrowed, pristine) into a byte of bits would bring it back to 112,
  some 207 Go sites and 23 of native code reading or writing them as
  bits, each read natively still one instruction. Numbering a shape at
  its first hash in Go rather than at its making (native code finding no
  entry for a shape not numbered yet, Go numbering it as it fills one)
  kept the making of a shape, inlined into paths every construction or
  keyed read runs, at its old length, but put the numbering's branch
  into the hashers instead. Timed at four placements of placements' own builds on a Ryzen 5 3600,
  the numbers as made are level with the base, no row slower at every
  placement, so neither was taken.
- **Allocation timing that changes from run to run.** Open, small. Two
  of the JIT's goroutines allocate on the Go heap while the runtime's
  goroutine runs, at times the scheduler picks: the zone pool's prefill
  (internal/jit/zone's Prefill, started ahead of a runtime's first
  compile) and the code arena's spare-chunk refill (internal/jit's
  arenaMem.refill). At one CPU a goroutine runs when another blocks or is
  preempted, every 10 ms of wall time, so their allocations fall among
  the runtime's at different points in each process, and the heap's
  layout after them differs: with the collector held, one CPU, the JIT's
  clocks held and Go's heap base fixed, the 57th shape a run makes was 8
  KB apart in two runs. They are not the only cause of addresses that
  change from one process to the next: Go randomizes the heap's base per
  process, the kernel the mappings', and Go's per-map hash seeds change
  how much a map of the same keys allocates. But they are the cause that
  is the engine's. Options: start both before the runtime makes anything
  whose address matters, have them allocate nothing on the Go heap (spare
  lists of a fixed room made with the pool), or do their work in line
  where a run is to be repeatable (a test's switch). A test that compares
  two runs' allocation counts or addresses needs one of them first.
- **The Go stubs' table is nearly full.** Open, a design item before the
  next stub. `abi.Encoding`'s `GoStubs` has room for 32 routines
  (`abi.MaxGoStubs`) so that one added changes neither the encoding's
  size nor the compiler's comparison of it; `GoStubSubstring` took the
  31st, and one is left. How the table grows past it -- a larger fixed
  room, a second table, or one routine per family dispatching on its
  op's high half as `GoStubSubstring` does on its method -- and what each
  costs the stubs' dispatch, a load and a jump at each call of a routine
  today, is to be counted and chosen before another routine is needed,
  not worked around.
- **String cuts of strings not ASCII, and in inlined code.** Counted,
  not built. With `RoutineSubstring`, 1.89 of a Web Tooling run's 2.05
  million calls of slice, substring and substr are made natively. Of the
  rest, 84,600 are the routine's calls of a flat string not ASCII, which
  it leaves to Go (acorn 26,300, postcss 15,300, coffeescript 14,200,
  esprima 12,300, espree 11,100), 6,000 more such strings' calls from
  native code elsewhere, 35,000 an ASCII string's calls from native code
  that the routine does not make -- an inlined function's, whose calls
  the builder makes only at the compile's root, or a site's left
  generic -- and 35,000 the interpreter's. A string not ASCII cut natively
  would follow Go's rule, sharing the bytes only where `shareableStart`
  says and copying otherwise.
- **A native callee's calls of Go, priced.** In part. The native
  callee's judgment (`jitRegCalleeProfit`) charges a call of Go the code
  makes an exit and an entry, 20 units of work, and credits each native
  call in with what it would cost through Go, two and a half calls of Go
  (`jitDeclinedNum` / `jitDeclinedDen`, where the prices of 15 kinds
  stand). Declining a call costs 1,760 to 2,520 instructions; a built-in's
  call made with the caller's frame put off costs 520 to 690 more from
  native code than from the interpreter (push and shift 470), so that a
  call in is worth 2.6 to 4.2 of them. Web Tooling's instructions, 20 runs
  a tool, the mean over eight compile budgets, against those of the
  judgment that credited stretches with work of others: 0.34% more with
  the work credited right and a call in worth one call of Go, 0.03% more
  worth 2.5; lebab's 3.46% and 0.14%. The price is on no slope: at 2, 2.5
  and 3 the total is 0.02, 0.05 and 0.03% and lebab 0.16, 0.12 and 0.19%.
  Prices by kind, read at the call, ran no fewer instructions than the
  one.
- **A native callee's calls of Go on its own frame.** Open, measured. A
  call of Go for which the level's frame is made -- a getter's, a proxy's
  trap, a construction, a bound function's, an operator's conversion --
  costs 3,320 to 4,490 instructions from native code and 610 to 2,250 from
  the interpreter, two to six times as many, and a call in is worth 0.6 to
  1.2 of them. A callee of one or two such calls and little else stays
  native at a loss of up to some 4,500 instructions a call: what the frame
  made for the call costs is to be cut, not priced.
- **Go's give of a frame to a call in tail position.** Open, measured.
  A call in tail position deep in the stack that optimized code makes in
  a frame Go entered is made by a call of Go that gives the frame to the
  callee (`jitRegTailTo`). In a loop of two strict functions calling each
  other so (perf's instructions:u a call, a Threadripper PRO 9985WX), the
  JIT runs 2,950 to 3,250 instructions a call where the interpreter, its
  own give included, runs 1,520 to 1,740; `jitRegTailTo` alone is some
  1,900 of them. Where the frame is a taken level's of the bridge, the
  give also makes the loop's state of it the callee's (`nativeGiven`),
  about 200 more, 130 of them that call's. What the give does a call --
  the stretch's work counted, the run rewritten, the context made the
  callee's, the code given away from held -- is to be profiled and cut;
  a give native code makes itself, as in a native callee's frame, is the
  larger option.
- **The stack walked at each call of Go while a function is due again.**
  Open, sized only. Code due to be compiled again waits while a native
  call of it has not returned (`regCalledBelow`), and that is asked at
  every call of Go made meanwhile (`jitRegLearnedDueWith`), a walk of the
  native levels each time. Over ten runs of a tool, Web Tooling's
  typescript was so refused 2,920 times, buble 293 and postcss never. To
  be asked once a budget instead.
- **A large function compiled again for what its calls learned.** Open,
  sized only. Web Tooling's uglify-js compiles `collapse` (185 register
  instructions, one of the tool's largest compiles for what it inlines)
  5 times in four runs, 2 of them because its calls had learned more
  since ("learned" in the tier's trace). With the JIT's clocks held
  (`v8bench -jitheld`) and a first compile that comes later, the same
  build compiles it 11 times, 8 of them for "learned", four of those one
  after another: runs 2 to 4 take 6% more instructions, those from run 5
  on the same. Such a compile waits for a budget by the function's size,
  raised as its calls learn more (`jitRegLearnedDueWith`); that may be too
  little for a function whose feedback arrives over so many calls. To be
  looked at: what spends the budget there, and what each of the compiles
  had learned that the one before it had not.
- **Levels the bridge entered, taken at Go's calls.** In part. A call of
  Go a level the handlers' bridge entered makes took the level over
  (`jitBridgeTake`), some 2,000 instructions: 2,418,704 takes over Web
  Tooling's 18 tools, each one process. An operation that reads its
  operands alone takes nothing now (`jitGoOperandsOnly`: 1,583,174 of
  those calls, keyed reads and searches most), which left 1,045,014
  takes and cut Web Tooling's instructions 0.60% (Octane's 0.85%,
  Typescript's 1.2%). Of the calls still taking: script functions'
  about 30%, built-ins' 29% (`Function.prototype.call` about half),
  instanceof 19%, property sets and gets through Go 11%, the poll 6%;
  72% of them a native callee's of the level. The next steps were built
  and measured and are superseded, not landed: the structure that
  replaces the bridge -- the entry word naming a function's best code,
  Go's entries through an entry frame, one context, levels read from
  the record chain -- removes takes altogether. Counted against the base
  (Web Tooling's 18 tools, runs 1 | 2-4 | 5-10 | 11-20, instructions): a
  level's work counted with the poll's credit +0.00 | +0.17 | +0.14 |
  +0.15%; its own calls of Go made with it untaken +0.02 | +0.30 | +0.07 |
  +0.07%; its native callees' calls made so, jitIn making theirs, +0.09 |
  +0.76 | +0.47 | +0.33% (jshint's runs 2 to 4 +5.8%). In jshint the
  last cut takes at a call of Go from 168,471 to 38,191 in 20 runs while
  making at least 500,000 calls bridged in the first four, 104,000 levels
  framed for them; IBS put the ops it added in the bridged call's start
  and end and finding the level again (`jitBridgeCallBegin` +0.52% of
  the ops, `jitBridgeCallEnd` +0.22, `jitHeaderIn` +0.20,
  `jitBridgeCallable` +0.18, `jitInWhyNot`'s census +0.15,
  `jitBridgeCallMade` +0.14, `jitBridgeCalleeCallable` +0.12,
  `jitRegCodeNamed` +0.10) against the takes' and stretches' (-0.9 in
  all): some 560 instructions a bridged call, at four to five such calls
  for each take saved, a take settling the level for the rest of its
  invocation. (The account does not close: 500,000 calls at 560 and
  130,000 takes at 2,000 are counted over different runs against runs 2
  to 4's 5.8%.) Where a call is made with its level left as it is, what
  it needs of the level -- which, its callee, whether it may -- is to be
  settled per call site at compile time, the call storing at most what a
  stack walk reads, as V8's code calls a builtin from an inlined caller;
  jitIn's census of its refusals belongs to a counting build, not the
  call.
- **Built-ins called from native callees, through a stub.** Open,
  measured. A native callee's call of a built-in made in place costs some
  1,840 instructions a turn of a native loop calling a callee g that
  calls Object.keys and little else, against some 350 for the
  interpreter's call of the same built-in; IBS put about 640 ops in the
  Go side's glue (the call's put-off record, the level read from the
  context's words, the arguments' window and the contexts put away, the
  built-in's own frame put off, the entry, the callee's judgment). Fusing
  those functions in Go saves at most 99 a call, as a second copy of
  their semantics, 21 with one record and shared helpers. The way under
  the interpreter's is V8-like: native code writes the call's record and
  calls the built-in through a thin stub, Go reading the record only where
  a frame is asked for. Measured so, the interpreter running the loop and
  g alike is cheaper than native code calling g natively for
  JSON.stringify at any count of calls (1,935 against 2,046 a turn at
  one) and for Object.keys from two on, which no callee judgment can see.
- **Calls of interpreted functions from native code.** Open, measured.
  Native code's call of a function that runs in the interpreter -- one
  still warming, one the JIT refuses, one judged not to pay as a native
  callee -- is made through Go (`jitGoCall`, `jitRegGoCallMadeOf`,
  `regCallSlow`, `regEnterW`): some 2,700 instructions more than the
  interpreter's own call of it, 3,080 to 3,420 more than the native call
  of the function compiled (a callee of one JSON.stringify: 4,711 a turn,
  the interpreter's 1,935; one refused for its direct eval, 1,960 more).
  IBS's ops a call: `jitRegGoCallMadeOf` 589, the callee's handlers 408,
  `regEnterW` 146, `regCallSlow` 120, `regNative` 117, `jitRegGoCall` 95,
  `jitRegCallKnownTarget` 92, `jitInGoCall` 72, `jitGoCall` 66, the
  site's learning of its callee again (a site calling a script function
  never settles) some 300, of which about 100 learns nothing. V8's code
  calls such a function through its `Call` builtin straight into the
  interpreter's entry.
- **Inlined callees named by a number, not held.** Open, on paper; a
  prototype that names them by their weak handle's address was measured.
  Code that inlines a function holds its closure, and with it all the
  closure captured, for as long as the code lives: some 60 MB of Octane
  Typescript's heap at one point of its run. Named by the weak handle,
  Typescript's live heap went from 116.7 to 105.9 MB in the mean and from
  326 to 252 at its peak, DeltaBlue's from 35.4 to 29.1, Web Tooling's by
  1% or less, for -1.2 to +1.6% more instructions in steady state. That
  handle is the inside of `weak.Pointer`, which Go does not document. A
  number of the engine's own does the same without it:
  - *The word.* A 64-bit number on the closure, 0 until compiled code
    first inlines it, then from a counter of the runtime's, never used
    again. A dead closure's number is no other's, and code compares it
    with a constant: it holds no reference and needs no barrier. The
    counter needs no lock, a closure being one runtime's; a compile in
    the background takes the number with its snapshot, on the runtime's
    goroutine.
  - *Its place.* `closure` is 48 bytes with no hole. The capacity of its
    `upvalues` is one: the slice is made at its length and never grows.
    As a pointer, a length and the number the closure keeps its size, the
    offsets native code reads stay, and no function moves to a larger
    size class. A new word instead would move 4 of the 10 forms a
    function is allocated in (`TestClosureSizes`): plain functions of 0
    and 2 captures and an arrow of 0 by 16 bytes, an arrow of 2 by 32.
  - *The check.* Not one load, as the prototype's, which compares the
    object's address with a word at a fixed one. The object in hand must
    be known for a function first (a number at that place in another kind
    of object is no name), as `codeIs` finds it: its flags, its data's
    type, its data, then the closure and the number, five loads and three
    comparisons and the closure's for nil. It is `codeIs` less the loads
    and comparisons of the function, the environment and the realm, which
    the number implies. A handle object the closure points to and the
    code holds costs the same loads. What it costs beside the prototype's
    is to be counted.
  - *Constructions.* A class's constructor is a closure and is named the
    same way. What such code also holds is not: the prototype it checks,
    the layout it gives the finished object, and the objects made ahead
    in its pools, whose layout leads to the prototype and so back to the
    class. Those must be reached from the constructor in hand (its root
    layout, `ctorRoot`, is on its function data) and the finished layout
    kept there too, a load or two more; the pools let go of by a sweep
    that asks a documented weak pointer whether the class lives. This is
    where the rest of coffeescript's and prettier's held heap is.
  - *Records and realms.* The number is the closure's, not its
    template's: what makes a function's records one block, or frozen,
    does not touch it. A closure's realm is fixed when it is made, and
    the same code in another realm is another closure with a number of
    its own.
- **Functions' states displacing each other at a full budget.** Open.
  What the JIT learns of a function is made at its first sample
  (`regLearnedOf`), in room `makeRoom` makes for it. Once the budget is
  full of code too young to drop, what it may reclaim is the states of
  functions with no code and the lowerings compiles leave, the least
  recently made first: a new state takes the room of the state made just
  before it, whose function runs again, makes a new state and takes the
  next one's. The runtime churns through its functions' states, each
  losing what it learned, and every look lists all the cache holds to
  find the one or two victims made since the last. Web Tooling's tools in
  one process under a 2 MiB budget (`WithMemoryLimit` of 16 MiB gives the
  JIT 2) reclaim 114,000 to 149,000 victims in 39,000 to 54,000 listings
  of 130 to 150 entries each: in one such run `makeRoom` is 6.3% of the
  instructions, its listing 4.8%, against 10.4% for the compiles; under
  8 MiB, 30,000 to 33,000 reclaimed, `makeRoom` 1.4%. With the clocks held, as in the vm tests, a
  run of `TestJITBindingCopies`' deopt case makes 210,000 states for
  2,400 functions and lets 208,000 go. The question to answer first:
  whether a new state should displace one of the same age at all, or
  stay unmade, its function run as it is, until something has aged, as
  young code is never dropped for another function's.

## The stages

Each stage is a round of its own: one integration, one CI run, its own
commits, and internal/jit/README.md updated in the commit that changes
the design it describes. Durations and sizes are *estimates* for one
agent's work with its reviews. Every stage's gate includes:

- **The interpreter no slower:** `placements build -k 2` plain at the base
  against plain at the change, `compare -micro` and the V8 and Octane
  suites with the JIT off; no micro-benchmark 3% or more slower at both
  placements, and the suites level within placement noise.
- **The JIT built in and off no slower:** the tagged build with the JIT
  off against plain, by the parity gate above.
- `hotdiff` or the layout lock regenerated, `TestIntendedInlining`, and
  the compile gates: `-jitcompile 10` per phase on Typescript, Mandreel,
  zlib, PdfJS and Gameboy, and `TestJITCompileWork` within its bounds or
  rewritten with the reason in the commit.

The projected composites are the Ryzen 5 3600's, cumulative; the model
is under [The projection](#the-projection).

### Stage 0: correctness and hygiene

1 to 2 weeks, about 2,000 lines, low risk.

| | What | Gate |
|---|---|---|
| a | Babel's lost method receiver: `this` undefined in `parseExpressionBase` on its second transform of the V8 suite's crypto.js | a regression test with the exact error; the bundle corpus with the JIT |
| b | ssr's background exit storm: 348,344 `get_prop` host exits at `-n 10`, not at `-n 3`; some site compiled from a snapshot leaves at every call | ssr's Render in the background under `QJS_JIT_STRESS` `background=K` with its exits bounded; the snapshot's answers checked against a spot compile's |
| c | `-jitreport`'s host-exit counters going negative across benchmarks in the background | a report test over two benchmarks in the background |
| d | the parity items 1 to 3 and their gate | micro-benchmarks plain against tagged and off: string appends, BigInts and generators within 2% |
| e | the JIT's live heap, 384 MB against the interpreter's 110 after Octane | the live heap after Octane at most the interpreter's plus 64 MiB; Typescript's collector CPU measured before and after |
| f | the budget: 64 MiB by default, `WithJITMemoryLimit`'s documentation (its 3,750 ms at 8 MiB is out of date), the flush when control returns to the host | the memory table again at the default; the RSS of 100 idle runtimes |
| g | `jitBudgetForFeedback`'s comment: it cites a V8 flag 14.6 no longer has; it says what the constant does here, when a loop's back-edge budget starts, and keeps 940 (its value moves with the baseline tier, stage 5) | the comment; no change of behaviour |

- **Gain:** the composite 0. Typescript nothing at 32 MiB, but at the
  default it stops losing 1% (one run) to 34% (three runs). Goals 4 and
  5 met.
- **Compile time:** none per phase; less garbage if (e) is in what the
  compiles keep.
- **Takes up:** performance-plan.md's "The default room for code" (f)
  and "The JIT's Go side past JN" (d).
- **Status:** done but (d)'s residue, which is open. (a) is fixed by
  `0905382a`, Go leaving a native level's receiver as native code left
  it, with its regression test, its pads in `379a60ad`. (b) is fixed by
  the install of a compile in the background leaving its function marked
  to be compiled again for what the code it replaces learned meanwhile
  (`jitRegJob`'s `asks`): the snapshot was right -- a build from it the
  same as one on the spot at each of more than 2,100 compiles in the
  background of ssr, Are We Fast Yet and Octane -- but React's
  createElement met "div" at `a.defaultProps` while it was compiled, and
  the install cleared the mark. ssr's Render at `-n 10` in the
  background, five runs: 41,238 to 43,770 exits to Go, 662 to 2,700
  finished in the interpreter, at most 88 `get_prop` host exits (two runs
  of three had made 437,000 to 450,000, 357,000 and 348,000; the
  foreground makes 41,139, 686 and none). Under `QJS_JIT_STRESS`
  `background=K` at `-n 5`, K = 1, 32 and 512 had made 172,431 `get_prop`
  host exits; now none at K from 1 to 512. On a Ryzen 5 3600 Render in
  the background runs 1,670 to 1,738 ms, five runs, where the storm had
  made it 2,213 to 2,246 in four of five; on the spot 1,704 to 1,742.
  (c) is fixed in the report and in what it reads: a benchmark in a
  runtime of its own, as ssr's and fresh's are, is counted from nothing,
  not from the last one's runtime; functions are told apart by their
  column, a line's "(anonymous)" ones each measured against another's
  counts before; and a function's native callers' calls are counted over
  its compiles, its link's count begun afresh at each (`jitEntry`'s
  `calledIn`). No count is negative over Octane, the V8 suite, Are We
  Fast Yet, ssr and fresh at `-n 3`, on the spot and in the background
  (5 in Octane and 18 in fresh before). (d) is built (the parity items,
  "The JIT built in and off: parity held by test"), its gate `hotdiff
  -parity` passing; plain against tagged and off, `placements -micro -k
  2` on the Ryzen 5 3600: the geometric mean 1.003 (1.007 before), 18
  tests 3% or more slower at both placements (35 before). String appends
  are all within 2% (7 to 16% before); BigInts within 2.2% but
  `bigint64_divmod` +4.6% and `bigint1024_arith` +7.1% (`xorshift`
  +1.9%, `fnv1a` +2.2%, from +16% and +10%); `forward_call2` and `6` -4
  to -5% (+11%). The plain build against the base: 0.999, `asm_table`
  +7.8% and `object_create_fresh` +3.5% at both placements. (e): what
  kept the heap was the runtime's asm.js heaps (zlib's 128 MB buffer),
  the idle compile workspaces (32 MB) and the code cache, whose code and
  feedback held the objects their code was compiled against; asm.js
  heaps are held weakly, the workspaces no compile used in a turn go as
  the runtime returns to its host, and code is parked then, once the
  program's running since the last parking has paid 200 times for it,
  its objects held weakly and checked alive at its next use
  (internal/jit/README.md, "Parking"). The interpreter's call caches let
  go of their callees at each collection, mid-turn, not only as the
  runtime returns to its host (docs/register-interpreter.md); and the
  pages of a chunk that released code leaves empty are given back to the
  system at the flush's look, so that Web Tooling with the JIT ends with
  21.7 MB of its executable mappings resident, from 42.8.
  The live heap after Octane fixed
  -n 1 with the JIT is 149 to 151 MB in every run, three on Windows and
  three on Linux (Ryzen 9 9950X3D2), against the interpreter's 107 to
  108, from 357 to 390; projected, the interpreter's plus 64 MiB. Parked
  once a flush age of the program's running instead, it had been 156 to
  161 MB only in the runs whose one parking fell after Typescript, every
  run on Windows but four in fifteen on Linux, and 350 MB in the others.
  At the default budget (Ryzen 5 3600, -n 3, one runtime): Octane
  10,618 to 8,681 ms, live 422 to 152 MB, peak RSS 839 to 618 MB; Typescript 5,438 to 4,183 ms, live 288 to 148 MB, its
  collector's CPU 1,469 to 1,138 ms; 30 idle runtimes that ran the V8
  suite 697 MB live and a 922 MB working set, from 792 and 999. Active
  code's speed, -k 2 with the JIT against 806bfca5, parking paced by its
  cost: micro-benchmarks' geometric mean 0.998, Octane +0.0%, ssr +0.7%,
  fresh +1.3%; against parking once a flush age, fresh +0.1%, ssr +1.1%. (f): the
  default is 64 MiB, `WithJITMemoryLimit`'s documentation and the docs
  that cited 8 MiB say so with today's figures, and the cache looks to
  flush as the runtime returns to its host; its memory table and the RSS
  of idle runtimes are measured with (e). (g): `jitBudgetForFeedback`'s
  comment says what the constant does and when a loop's back-edge budget
  starts, 940 kept.
- **Open:** (d)'s residue, tagged and off against plain at both
  placements: generators +5 to +10% (`generator_objects` +10.4%,
  `generator_create` +6.1%, `generator_for_of` +5.4%), `dataview_read`
  +16.6%, `array_reduce_upvalue` +14.7% and `has_own_method_hit` +9.6%,
  whose Go code is at plain's offsets. What moves them is what the layout
  lock holds no position for: the closures after the JIT's files'
  closures, the groups of generics the JIT's code instantiates first, and
  the read-only data. With the JIT on, the three changes together against
  806bfca5 had 10 micro-benchmarks 3% or more slower at both of
  `placements -micro -jit -k 2`'s placements; at `-k 4`, base against
  change at each placement in ns, none is 3% or more slower at all four:
  `map_set_bigint` 111.41/117.34, 110.10/113.80, 112.19/117.12,
  112.42/114.88; `string_trim` 54.83/61.30, 56.81/64.95, 67.96/59.72,
  55.41/70.72; `array_every_upvalue` 7.75/8.20, 8.03/8.04, 7.82/8.21,
  7.78/8.26; `regexp_property` 262.05/274.69, 268.68/276.43,
  256.98/253.56, 250.21/263.25; `array_some` 9.24/9.71, 9.58/9.67,
  9.01/9.65, 9.49/9.61; `map_set_int` 111.31/118.01, 110.45/117.55,
  115.31/114.50, 120.35/114.56; `array_indexOf` 90.47/106.96,
  89.50/99.09, 93.52/90.69, 111.10/90.36; `dataview_write` 52.48/57.20,
  52.06/52.77, 53.30/53.28, 52.71/50.48; `json_stringify_strings`
  30.27/30.67, 31.61/31.99, 30.78/31.28, 30.47/30.90; `asm_adler`
  1.81/1.76, 1.66/1.66, 1.84/1.80, 1.86/1.82. All but `map_set_bigint`
  are level at some placement: placement. `map_set_bigint`, more than 2%
  slower at all four (+2.2 to +5.3%), is layout: the JIT does the same
  work in both builds (`-jitreport`'s exits and the allocations the
  same), and the Go code it runs is the same code moved to plain's
  offsets modulo 4 KB, as goal 4 asks of the JIT's configurations --
  `jsMap`'s `set`, `find`, `add`, `lookup` and `rebuild` each 0x780 on
  (`set` 0x880 to 0x100, `find` 0xe60 to 0x6e0), where the plain build
  has them; `trimString` 0x5c0 to 0xea0 (plain's 0xe80) and
  `arrayIndexOf` 0x540 to 0xd40 (plain's) the same.

### Stage 1: tiering and background compiles

4 to 6 weeks, 4,000 to 6,000 lines, medium risk. Depends on stage 0.

- **Builds:** the operand-type lattice in the feedback variant on both
  architectures and the builder speculating on it; the deopt discipline's
  first half, the cap removed and the per-site marks ending deopt loops
  (the delay bit, the back-off and the raise wait for the baseline tier,
  stage 5); the background default with the one-P
  policy, the most-called-first queue with its stale drop, placement
  apart and the take-back.
- **Gain:** the composite +0 to 2% (EarleyBoyer's 29 deopts and Earley's
  86 runs finished in the interpreter fall); Typescript in the background
  1,713 to 1,600-1,680 ms, and at GOMAXPROCS 1 back to the synchronous
  2,573 ms from 3,278. It is the prerequisite of stage 7's int32 work.
- **Compile time:** recompiles after deopts -10 to 25% (an estimate:
  the lattice's right first compiles and the per-site marks); the build +1
  to 3% for the lattice's questions.
- **Gate:** Typescript's compiles, deopts and recompiles from the tier
  trace; the warm-up at GOMAXPROCS 1 back to synchronous; Are We Fast Yet
  and ssr no slower in the background (today +2% and Render +14%);
  differential fuzzing with background installs.
- **Status:** done but the residue under Open. The operand lattice
  is built (internal/jit/README.md, "Feedback"): the feedback dispatcher
  ORs each arithmetic, comparison and bitwise site's operand kinds into
  its byte on both architectures, and the builder speculates on it -- a
  string or an object generic and Go's from the first compile, a site
  that met nothing left to Go at a host exit that invalidates nothing,
  BigInts by their marks, which know the results; a guard's failure at
  such a site widens its byte before the interpreter runs it. Oddballs
  beside numbers are speculated on as a number or an oddball, each
  converted natively, as V8's kNumberOrOddball hint (the builder's
  `oddballSite`): speculated on numbers alone, as they had been, the
  oddball the byte already held failed the guard at
  every compile, widening nothing, until the site's deoptimizations
  built it generic, its addition Go's whole add. A
  site that met nothing counts only once the interpreter has run its
  function to a return 8 times before any compile, V8's feedback point.
  A handler tests the byte before it stores, as V8's feedback update
  does (a stable site's compare-and-branch of two int32s 26
  instructions, not 12, no store). Measured with the JIT against 9d14b87b: Octane -1.0%
  (Mandreel -1.8%, EarleyBoyer -1.3%, PdfJS -1.2%, Typescript -1.0%;
  Ryzen 5 3600, -k 2); the micro-benchmarks' geometric mean +0.2%.
  Deopts (the tier trace): Octane 344 to 338, its compiles after deopts
  263 to 256 (projected -10 to 25%), PdfJS 37 to 31 and its compiles 142
  to 131; Are We Fast Yet 78 to 74; the V8 suite 9 and EarleyBoyer 4,
  unchanged; Typescript 193 to 194, its deopts property sites', which
  the per-site marks and stage 5 are for. The build (`-jitcompile 10`):
  -3.3 to -4.7% on Typescript, Mandreel, PdfJS and Gameboy, zlib level
  (projected +1 to 3%), no phase 10% slower.
  The deoptimization discipline's first half: `jitMaxDeopts` removed, no
  function refused for its deoptimizations; each site's deoptimizations
  counted, and at the eighth (`jitSiteDeopts`), past every site's
  ladder, the site built at its top, so that a function's are at most
  eight times its sites (`TestJITDeoptsBoundedBySites`: 96
  deoptimizations of one function at 24 sites, which the cap had refused
  at 65). Measured, -n 5 with the JIT on the Ryzen 9 9950X3D2: no
  function of the V8 suite, Octane, Are We Fast Yet or ssr was near the
  cap -- the most 14 of one function, Typescript's, 3 at one site -- and
  none reaches the bound after; Typescript's compiles 768 (201 after a
  deoptimization) and its deoptimizations 214, against 768 (202) and 215
  before: as projected, the cap's removal costs nothing, and the
  recompiles' fall is the lattice's.
  The background default: `WithJIT` compiles in the background where
  GOMAXPROCS is more than 1 and on the spot where it is 1, decided at
  each compile, `WithJITBackground(false)` the opt-out and `true` the
  background at any GOMAXPROCS; `qjs --jit` takes the default,
  `--no-jit-background` the spot; v8bench, placements and the
  conformance runner keep the spot unless `-jitbackground`. A function
  waiting for its compile counts a budget between its asks, where each
  of its back edges had been a call of Go; the queue serves the job
  whose function did most work waiting, and a job unbegun whose function
  did none from one flush tick to the next is dropped; a job no worker
  began by its function's second ask is taken back (the *estimate* kept
  at two asks, each a budget); the workers place their code apart
  (`NewSSACodeApart`), the install a store. `QJS_JIT_STRESS`'s
  `takeback` gives no compile to a worker, each taken back, which the
  differential tests run among their settings. Ryzen 5 3600, medians of
  five fresh processes: Typescript in the background 1,715 to 1,642 ms
  (projected 1,600 to 1,680), on the spot 1,927 and 1,932; at GOMAXPROCS
  1 the default is the spot's 2,459 ms (2,475 at the base) where the
  background took 3,239 (projected back to 2,573 from 3,278), and the
  background forced there takes 2,914 with the take-back. The V8 suite's
  five runs at GOMAXPROCS 1: 1,330 ms in the background at the base, 935
  by default now (899 on the spot at the base), 1,072 in the background
  forced. `placements -k 2 -jit`, in the background, base to change: Are
  We Fast Yet 4,954 to 4,914 ms, on the spot 4,917 to 4,887 (the
  background +0.6%, from +0.8% at the base and +2% when this plan was
  made; DeltaBlue +2.7%, Sieve +2.0% the most); ssr's Render 170.4 to
  170.5 ms against 174.4 on the spot, FirstRender 48.7 against 54.9.
  The three together, with the JIT against 984acb8a (Ryzen 5 3600):
  Octane -0.3% at -k 4 (Mandreel -1.9%, Typescript -0.1%; -0.0% at -k 2,
  and -0.7% for the lattice alone there, against the -1.0% it measured
  on 9d14b87b: within the runs' spread); the micro-benchmarks' geometric
  mean 1.002 at -k 2, and of its seven tests 3% or more slower at both
  placements none 3% or more slower at all four of -k 4's;
  `typed_i64_map` is slower at all four (+2.1 to +9.2%), but its JIT
  work is the same in both builds (the report's compiles, exits and
  calls of Go) and it is level, +0.6%, in the lock's own builds:
  placement. The interpreter: plain against plain 1.000 at -k 2; the JIT
  built in and off against plain 1.003, 1.004 at the base. The build
  (`-jitcompile 10`, two runs each, a run's total): Typescript -1.0%,
  Mandreel -3.2%, zlib -3.6%, PdfJS -3.8%, Gameboy -3.3%; no phase 10%
  slower a compile -- Mandreel's build is +10.7% a run over 84 compiles
  where the base makes 78, the lattice's compiles for what its host
  exits taught (11 against 4), +2.8% a compile.
- **Closed since:** `async_await` +4.9% with the JIT at all four of
  `-k 4`'s placements (+5.7% integrated, slower at three): the lattice's
  recording, the feedback handlers' test of each site's byte, in a loop
  that stayed interpreted because each await left native code. Native
  await (the architecture's open items) runs that loop natively: 20.35 to
  4.70 ns. `typed_i64_sort` 5.6% slower with the JIT at all four: its
  comparator, which Go's sort calls, runs interpreted, and each compare
  of two BigInts classified both operands out of line and loaded them
  again for the BigInt marks (77 instructions, the marks' alone 42).
  The handlers now test numbers once for both operands and BigInts of
  the int64 range by their words ANDed, the marks taking the words
  loaded (54): 408.7 to 390.5 ns, -4.4% at -k 4, the micro-benchmarks'
  geometric mean 0.999.

### Stage 2: compile speed

3 to 5 weeks, 3,000 to 5,000 lines, low risk. Depends on stage 1.

- **Builds:** the snapshot as a copy of the caches' data; lowering on the
  worker; the WebAssembly optimizer's workspace discipline in ssa and
  mir; lsra tried for mir, landing only if it wins per phase.
- **Gain:** Typescript in the background about 1,640 to 1,470-1,600 ms,
  mostly the runtime goroutine's 11% shrinking, which may meet goal 2 at
  its middle; the composite 0.
- **Compile time:** a compile 0.74 ms to 0.50-0.60; garbage 77 MB to 20
  to 40; the goroutine's share 0.3 ms to 30 to 60 µs.
- **Gate:** `-jitcompile 10` per phase on the five Octane programs, no
  phase slower; `TestJITCompileWork` rewritten downwards; `compilediff
  native` the same code for every compile, since the stage changes how
  code is made, not what.
- **Status:** landed as it stands: the snapshot as a copy of the caches'
  data, derived on the worker, the lowering on the worker, and the
  workspace discipline in ssa and mir (below: compiles 1.2 to 3.2%
  faster, their garbage 40 to 85% less); lsra tried and not landed
  (below). The next step is the floor's design (*Next*, below).
  *Measured* at the stage's end against its base (Ryzen 5 3600, each
  build alternated with the other). `-jitcompile 10`, three rounds, ms a
  run of all compiles: Typescript 385.7 to 385.1 and, in a second set,
  384.4 to 387.1; Mandreel 80.7 to 79.2, zlib 128.8 to 124.6, PdfJS 77.7
  to 77.3, Gameboy 76.6 to 75.9, no phase more than a tenth slower. The
  build is the most slower, Typescript +4.6 and +5.9% in the two sets,
  PdfJS +4.1%, Gameboy +6.4% (zlib -5.7%), since it now derives the
  snapshot's answers where it asks them; the emit is 4 to 6% shorter and
  the saves 2 to 8%. The heap a run: Typescript 60.3 to 38.2 MB,
  Mandreel 12.9 to 6.6, zlib 19.7 to 3.2, PdfJS 11.0 to 8.3, Gameboy
  11.3 to 9.0. Of fewer bytes, Typescript's compiles make 42 to 45% more
  objects (240,000 to 340,000-347,000 a run; Gameboy +21%), not yet
  traced to what makes them: a note for later, since the objects, not
  the bytes, are what the collector marks. Typescript in the background,
  eight runs each: 1,654-1,659 ms at the median to 1,519-1,520 (-8.1 to
  -8.4%), projected 1,470 to 1,600; its compiles 620 to 685, sooner
  (below); the goroutine's part a compile (QPC, the median of the runs'
  medians and the mean of their means), preparation 110-116 µs and
  256-259 to 50 and 97-98, install 26-27 and 64-65 to 7.2 and 16,
  projected 30 to 60 µs in all. The rest of this item is the stage's
  record, step by step. The goroutine's part of a compile in the
  background is measured now (`JITCompileClock`, `-jittier`'s line):
  on Octane's Typescript, 620 compiles, 256 µs each prepared and 76
  installed at the base (Ryzen 5 3600, medians of three to four runs),
  of the preparation about 27 µs the lowering, 195 the snapshot (145
  the function's questions, 25 of them its callees' lowerings, 48 its
  callees'), 5 the hand-over. Two steps so far: the workspace taken
  and given back on the workers, its rewind off the goroutine, an
  install 76 to 40 µs; and the snapshot's answers kept as their
  methods' results in tables by argument, their effects as spans of one
  list, no map, no boxing, no table grown an answer at a time, the
  snapshot's allocation 172 to 79 KB and the preparation 256 to 214 µs.
  So 332 µs a compile to 254, projected 30 to 60; Typescript in the
  background 1,643 to 1,598 ms at `-k 2` (-2.7%), projected 1,470 to
  1,600 for the stage. What is left is the feedback's own work, which
  runs on the goroutine because it reads the live heap and writes the
  runtime's state: of a snapshot's 111 µs, made again warm, `Inline`
  43% (its callees' questions 27), the property sites' 23%,
  `NativeCalls` 15%, the rest small methods and allocation. The
  snapshot as a copy of the caches' data, the methods split into what
  they read, copied ahead, and what they derive, on the worker, their
  writes deferred to the install, is the next step, method by method in
  that order, then the lowering on the worker (*estimate*: 4 to 6
  weeks, 3,000 to 5,000 lines). What each must copy rather than read
  on the worker: the caches, which the interpreter writes; what the
  code learned, which the goroutine writes at exits; the fields of the
  shapes the answers name -- a unique shape is changed in place until a
  cache or a compile remembers it, and a shape's index is built when
  first needed -- and what the methods write besides their lists
  (`remember`, the learned lists, the literals' and known reads' caches,
  atoms, a callee's register code, cells and pools), deferred to the
  install or made ahead. The methods that answer from what the code
  learned and the interpreter's marks are derived on the worker: 16 of
  them, about 240,000 of the 597,000 questions a snapshot asks over
  Octane's functions (`Generic` alone, asked at every PC, 118,000), and
  about an eighth of a snapshot's time in a profile of it made twenty
  times over (projected 15 to 25 µs of the goroutine's part); the
  goroutine copies their lists' headers and the interpreter's marks once
  a snapshot. *Measured*: with the stage's next steps. So are the seven
  methods that compare a call's cached callee with the realm's built-ins
  (`CharCode`, `Substring`, `IndexOf` and the like, 71,000 questions, a
  few hundred answered), from the closures' call caches copied whole
  once a compile, which `NativeCalls` and `Inline` read next.
  `NativeCalls` is derived on the worker from those copies, with
  `Resumed`, `EntryGeneric` and `ViaLeaf`, which read what it learns:
  about 49,000 questions over Octane's functions, 18% of the
  snapshot's time in the profile made twenty times over (projected 15
  to 30 µs of the goroutine's part). The goroutine asks it only where
  it reads the heap or makes what the runtime keeps -- a construction
  it learned no pool at, `super()`, `apply`, typed code, a built-in's
  checks -- and takes the
  facts of the targets the copies name and their links, and of each
  call site, once a closure, in one pass over its code (a binding's
  function now, a method's seen callees). Over Typescript's 600
  compiles in the background, 45,749 of the PCs NativeCalls is asked
  at are derived; of the 3,700 asked on the goroutine, 2,723 were
  calls the interpreter had not made, now read in the pass, and 765
  constructions, now derived where the code has learned their pools. What the answer learns, the appends to the learned
  calls, the finish writes once the compile is done with, as V8's
  concurrent compiles write no feedback. *Measured*: with the gate's
  `compilediff` and the goroutine's part, to come.
  The goroutine's times leave out the host's hooks (the tier trace's
  line and its flush, `-jitcode`'s record), which had been part of each
  install. Lowering ahead, on a worker: a compile in the background
  whose function's program is not lowered for its hints hands the
  lowering, and its callees' that the call sites' caches name, to the
  workers and is asked for again a quarter of a budget later, taking the
  workers' programs, the same ones, at its next ask (since retired,
  the root lowered by its own compile's worker: below); projected 50 µs a compile off the goroutine (27
  the root's, 25 the callees', of which a scan of the caches finds about
  80%). One lowering a function: an entry's, a hot function's and a
  callee's programs differ only in what they refuse, so a function is
  lowered once for the three (`LowerRegKindsWith`) and the kinds share
  the program, its bytes counted once; of the lowerings Typescript made
  in the background, about half had been a second kind of a function
  lowered before (86 of the compiles' own, 154 of the callees'). The
  feedback's lists put back on the worker (`replay`), not at the
  install; projected 12 µs of the install. *Measured* (Ryzen 5 3600,
  Typescript in the background, hooks left out on both sides, µs a
  compile, median and mean of 620): the four on the snapshot's
  scaffolding alone, preparation 101 and 207 to 77 and 174, with about
  5 µs a compile of asks waiting for a lowering ahead beside it; install
  13.1 and 29 to 10.8 and 16; Typescript 1,618 to 1,579 ms. With the
  property sites', the learned methods' and the built-in calls'
  derivations (the stack, three runs each): preparation 101 and 207 to
  60 and 130, install 13.1 and 29 to 10.5 and 15.8, Typescript 1,618 to
  1,561 ms (-3.5%), ssr's FirstRender 235.5 to 230.3 ms (-2.2%). The
  goal is preparation 15 and 30, install 10 median. Then the install:
  the workspace given back unrewound, rewound by the worker that takes
  it next (3.6 µs of the install to 0.4); the code's description made
  on its worker (the table of the register code's length, its loops'
  and returns' scans); a keep's links made each once on the worker,
  their hold counting each with no search (keeps of 25 links on
  average, 626 at most, two thirds of them repeats); each function's
  hints taken once a compile. The install, by phase timers on the
  stack: 14.5 µs a compile to 9.0-9.5, against the base's 30.8 (the
  `-jittier` line's mean). What is left is the cache's bookkeeping,
  which reads and writes the runtime's tables (the code it replaces let
  go of, its link, its callers joined), about 4.7 µs, of which the
  measures of a function's learned state (`learnedBytes`, a walk of its
  lists at each account) are the most; kept current as the lists grow,
  rather than walked, they would be a later option. The hand-over of a
  lowering ahead costs 10 µs, 4.0 its callees' scan and 3.5 the
  workers' queue and a worker started; once the snapshot's gathers need
  no program, a compile hands over once and its worker lowers the root
  and its callees as it derives, keeping them at the install
  (`regKeepLoweredAt`, the hints copied by `jitRegHintsCopy`), and the
  lowering ahead goes. A worker that waits a moment for its next task,
  woken by the hand-over rather than started anew, was tried: the
  hand-over 4.0 to 3.7 µs, within the runs' noise -- waking the
  worker's thread is the cost, whether it waits or is started -- and
  dropped.
  The snapshot is keyed by register pc: its gathers read the register
  code and the copies, never the program, which is bound to it after
  (`bindProgram`, `jitSnapBinders`), so that a callee's state may be
  gathered before anything lowers it. The callees a compile may inline
  were walked before it asked anything (a walk since replaced, below): every
  closure the function's state names as one it calls or makes, to the
  snapshot's depth, of register code short enough to inline
  (`ssa.MayInlineSize`, one size bound with the inliner's); over
  Octane's functions it finds every callee the snapshot asks (1,226 of
  2,071 walked, so 1.7 times as many copied). A function never called
  has no register code, and names nothing until the asking makes it;
  the walk makes the register code of the targets its calls' bindings
  name, as the asking does, 14 functions over Typescript's run beyond
  the base's, 0.3 µs a compile. The constants, the captured typed
  arrays and `RawMath` are derived on the worker too. Where a
  snapshot's time on the goroutine goes now (QPC, exclusive, Typescript
  in the background, µs a snapshot at the mean, 3.8 callees each):
  `Inline` about 45, with its callees' lowerings on the goroutine 9,
  their call targets 10, their seen feedback 5; the gathers 44, the
  calls' two 28 of it and the property sites' 12; the no-argument
  questions 7.5; the rest of the asking (the program bound, the PCs'
  loop) 13; every other method still asked at the PCs under 10 in all.
  So the methods left are small, and `Inline` and the gathers are what
  remains, both of which go with the callees' snapshots gathered from
  the walk and the targets gathered of the register code. Tried and
  dropped: `Inline` asked at calls alone (192 host operations over the
  corpus were no calls); the copies taken of chunks a compile allocates
  (18 MB more garbage over Typescript than the 5.5 they saved, the run
  2 to 5% slower; sized to their first ask, 8.4 against 5.5); the
  no-argument questions asked once a compile, of which 6 of 13 are the
  compile's whole (about 2 µs, a later option).
  The calls' targets' share of the goroutine (`NativeCalls`' gather and
  the call sites' pass), about 5.6 µs a compile at the median and 15 at
  the mean, is first touches of the heap, not computing: warm, it is 0.8.
  Of it (QPC, Typescript in the background, µs a compile, timers' own
  cost in each figure) the targets' facts are 0.4 and 1.2, deciding
  their links 0.2 and 0.5, finding the links 0.7 and 1.6, the call
  sites' pass 2.3 and 7.1. Tried on these numbers and dropped: the
  facts' fixed parts (the function's flags, its register code's) read
  on the worker, the gather taking only what changes -- the gather must
  decide each target's link, which the code embeds before the install,
  and the decision reads those parts, so the most it saves is 0.3 and
  1.2; and the link decided on the worker and made at the install,
  which needs the code relocated there and moves the link's making onto
  the install rather than removing it. A link found by the hint slot
  its template names, before the map of links: the targets' gather
  4.1 and 10.2 to 3.6 and 9.1 (three runs each). The call sites' pass
  making its lists at once and keeping its table by register in the
  runtime: 2.5 and 5.9 to 1.7 and 4.6.
  The inline sites (`Inline`, `ForEach`, `CalledClosure`) are derived on
  the worker now, the callees they may take decided on the goroutine by
  `Inline`'s own decision before it lowers (`jitInlinePrefix`), asked by
  register pc of the gathers' copies, its calls' targets kept for the
  derivation; each callee taken a node gathered of its register code
  alone, lowered on the worker of its hints copied, kept at the install.
  The walk it replaced named 2.7 times the callees taken (Typescript:
  ~5,600 walked a run, ~2,040 taken), each gathered whole, and made the
  goroutine's part slower than the base's (prep 73 µs median against
  61); taken by the prefix, 97% of the callees gathered are taken
  (~2,340 and ~2,270), none missed over Octane's functions. *Measured*
  (Ryzen 5 3600, Typescript in the background, 4 runs each alternated,
  QPC): prep 60.3 µs median, 125 mean at the base to 60.1 and 116;
  install 5.7 and 14.9 to 6.6 and 16.9, the callees' entries and
  lowerings kept there; the run 1,552-1,598 ms to 1,549-1,569. The
  compile's own function may be gathered of no program too
  (`jitRegSnapshotOf` of none, `program` binding it on the worker,
  `CellsPool` derived there): over Octane's functions 733 of 738 are, the
  other 5 taking a forwarder. Of what stays on the goroutine, a question
  costs about 0.2 µs of the asking itself, whatever the method: the
  seven of no argument whose answer is the runtime's are asked of the
  root alone and its nodes answer from its table, the questions of no
  argument 4.5 µs a compile at the median and 7.0 at the mean to 3.0 and
  3.9 (three runs each). The root lowered on its compile's worker: the
  compile is handed over once, its hints copied, and the worker lowers
  it first (`lowerRoot`, `jit_bgroot.go`), binding the snapshot to its
  program; the install keeps the programs in the function's lowering
  (`regKeepLoweredAt`). The lowering ahead, its jobs, its callees' scan
  and its deferral of a quarter budget, is retired. A function whose
  lowering is known refused is refused on the spot, one of host
  operations alone where neither its native callers nor a native call it
  makes compile it, as the base decided before its feedback was asked;
  gathered all the same, 512 of Typescript's 1,141 roots handed over
  were refused on the worker, nearly all a function asked again. A
  host-only function's first ask still gathers and then refuses (54 of 683
  roots on Typescript, 1.3 of 43 ms of the preparation, 66 over the rest
  of Octane): the base lowered it on the goroutine, about 27 µs, where
  its gather now takes about as long (28 KB and 27 µs on average over
  Octane's host-only functions) and makes what it gathers live; deciding
  it before the gather would need `regHostOnly` of the register code,
  not of the program. The retirement's compiles come sooner: the lowering ahead's
  deferral, a quarter budget before a compile whose program was not
  lowered, had been warm-up too. *Measured* (Ryzen 5 3600, Typescript
  in the background, 8 runs each alternated, QPC): prep 59.8 µs median
  to 52; install 6.6 to 7.2; the hand-over 4.0 to 4.4; the run ~1,535
  to ~1,568 ms (+2%), the first compiles at 0.926 of the base's
  invocations, ~593 compiles a run to ~622, method/unfed and read/poly
  deopts 21 and 53 to 24 and 57. The quarter budget's wait put back
  before the hand-over took the run from ~1,574 to ~1,541 ms, the
  compiles at the base's invocations (stage 5's tier-up policy, below):
  part of what the lowering ahead had been credited with was that
  warm-up. The wait is not kept: the line before the lowering ahead
  (06bc939f) had none, its first compiles at 0.870 of the base's
  invocations and its run 1,608 ms. On the line after the callee nodes' single
  allocation (8 runs each alternated): prep 58.0 µs median, 110 mean,
  to 51.6 and 101 (the change's mean counting ~54 host-only first asks
  refused on the worker); install 6.8 and 16 to 7.2 and 16.4; the
  hand-over 4.1 to 4.3; the run 1,519-1,601 ms, median 1,558, against
  1,532-1,638, median 1,564. Compiled sooner, a compile's timing moves
  its feedback more: compilediff native of background compiles at
  `-jitmem 512` found 43 of Octane's compiles different between two runs
  of the change, against 10 and 27 between two of the base. The learned
  property sites are held by the snapshot, not copied, the exits making
  the list anew at their next write while one holds it: the property
  sites' gather 3.8 and 11.8 µs a compile to 3.3 and 10.5, about 0.7 µs
  a compile moved onto the exits (some 770 lists made anew a run, 0.55 µs
  each), so a net 0.45 µs of the goroutine's.
- **Next: the floor, and the design to reach it.** *Measured* (Ryzen 5
  3600, Typescript in the background, QPC, µs a compile, median and mean,
  two runs each way): the goroutine's unavoidable work is the copies of
  what changes in place and the makes of what the runtime keeps. The
  copies alone -- a plain copy of each gathered closure's caches, their
  earlier entries, its call caches and its learning's header, run first
  so that it pays the cold misses -- are 0.7 and 1.7; the makes alone
  (links, register code, the constructions' seeds, the literals' and
  generators' pools) 0.5 and 2.7; the rest of the snapshot about 45 and
  98, of 46 and 102, over about 4.5 closures a compile (the function and
  3.5 callees' nodes). The tier line's preparation is 111 µs a compile
  at the mean, 10 to 15 of it past the snapshot (the hand-over). So the
  preparation is some 40 times its floor at the median and 23 at the
  mean, and the copy is not what it costs: the caches' first touches are
  0.7 and 1.7 of the closures' copies' 4.5 and 12. What it costs is the
  gathers' own work on the goroutine: the inline sites' prefix, which
  decides the callees a compile takes (`discover`: 22 and 57, with the
  nodes it gathers), the questions that read the heap (the property
  sites', 3.3 and 10.5; the calls' targets', 3.0 and 7.9; the literals',
  the globals', the typed kinds'), their allocation, and their first
  touches of the heap behind the caches -- function objects, closures,
  register code, shapes, prototypes, bindings.
  The design that reaches about 5 and 10 has the goroutine copy and make,
  and nothing else; every decision is the worker's, over the copies and
  over what does not change once made, which it reads as it reads
  register code. What each family reads is of three kinds:
  - *Immutable once made*, read on the worker as it is: register code
    and its `bytecode.Function` (package vm writes none of its fields); a
    `regCode`'s fields, set before it is published; a closure's `fn`,
    `closureCode`, `realm` and upvalues' pointers; a template's `env`;
    a function object's data (`closure`, `bound`, `arrow`, `extra`, its
    `rare` and the realm a built-in is of), but for `ctorKind`, which a
    class's `extends` sets after it is made; a typed array's kind; the
    names' and constants' tables, made anew rather than written; the
    realm's built-ins, set at its making.
  - *Published by the hand-over*, held by header: the learning's lists,
    which only grow, appended past any header taken, or are made anew
    (`TestJITLearnedListsPersist`), and the learned property sites,
    made anew at their next write once taken
    (`TestJITLearnedPolyPersists`); and the caches the gather copies.
  - *Mutable*, and so copied, or answered as a fact at the gather: the
    property and call caches (the interpreter's hot path writes them,
    `fillPropCache`, `rhCallW`); a closure's register code (`regOf`, nil
    to code) and its refusal (an install); the dispatcher's counts, its
    operands' lattice and the BigInt marks (the native handlers); a
    binding's value, the global object's and a prototype's properties and
    shapes, a unique shape until it is remembered, an upvalue's slot (the
    program, as it runs); a link and a hint (the cache's bookkeeping); a
    pool's room (native code, Go's refills).
  The work is then: the prefix's decisions and the heap-reading questions
  moved to the worker, each reading what of the first kind it needs and
  what the gather copied of the third, with a gather that copies, takes
  headers and makes the links, register code and pools an answer must
  find made; a test of each family that its derivation answers as the
  asking does (as `TestJITSnapshotAnswersAsAsked`) and that nothing it
  reads on the worker is written after it is made.
  The other lever is deciding the builder's inlining plan before the
  gather. Over Octane's functions 1,212 of 1,623 callees' snapshots are
  derived, but a build asks anything of some 400 to 650: about 60% of
  the callees `Inline` takes are declined by the builder after, each
  one's gather paid on the goroutine for nothing. The refusals of a
  program of its own (`ssa.Uninlinable`: its size, handlers, captures,
  reachable calls and closures; 517 of 2,070 programs), skipped where the
  lowering is cached, measured level; what declines them is the caller's
  side -- the inlining budget against the running total, which is order
  dependent, typed inlining, the plan's call frequencies inside callees,
  the depth with the plan's choices -- none known before the plan runs
  over the lowered programs. Two ways: the plan decided on the goroutine
  before the gather, gathering only what it inlines, which needs the
  plan answerable from register code and cached lowerings -- ssa's plan
  split into a register-level part and the rest, with a test that they
  agree, as `Uninlinable` is; or callees gathered lazily on the worker
  as the plan takes them, which cannot work while a gather reads state
  written in place and makes the runtime's objects, until every family's
  gathered state is persistent or immutable. The first, scoped as a
  register-level plan with `Uninlinable` its first piece and measured by
  how many derived but unasked callees it removes before it is timed, is
  the one to build.
- **lsra for mir:** tried, and it does not land. `internal/jit/lsra`
  was run beside mir's scan on every compile, given the same function: an
  instruction for each value and the block's end, the frame states' uses
  as mir's use walk finds them (each value's last in each block), the
  phis, the hints, and no clobbering calls, since mir's saves keep what
  lives across a call. Its result was thrown away, and its time was a
  phase of its own. The table gives ms per run of all compiles, measured
  with `-jitcompile 2` or `3` on the Ryzen 5 3600 while another job ran
  (rough). mir is its liveness, intervals, hints and scan, the phases
  lsra would replace; lsra is its own phases, and in brackets with
  building its function:

  | Program | mir | lsra |
  |---|---:|---:|
  | Typescript | 45.5 | 63.6 (76.5) |
  | zlib | 28.8 | 82.3 (91.7) |
  | Mandreel | 8.0 | 12.1 (14.8) |
  | PdfJS | 10.7 | 13.1 (15.5) |
  | Gameboy | 7.6 | 15.5 (19.2) |

  Those measurements predate a50f9b71d..62806404e, which took out the
  quadratic parts blamed below -- one range for a register live through
  blocks one after another, the slots' scan passing over slots that
  certainly meet a web, and what a web lives across found from its uses
  and ranges, not call by call -- and fdc28202d..7a5c04b77, which cut
  its walks. Measured again at 7a5c04b77, the same way on an idle
  machine (`-jitcompile 3`, the median of three rounds):

  | Program | mir | lsra |
  |---|---:|---:|
  | Typescript | 40.4 | 49.0 (61.0) |
  | zlib | 25.9 | 48.7 (57.1) |
  | Mandreel | 7.62 | 9.61 (12.3) |
  | PdfJS | 10.5 | 11.5 (14.0) |
  | Gameboy | 6.67 | 9.97 (12.4) |

  lsra's own phases are still 1.09 to 1.88 times mir's, 1.33 to 2.20
  with building its function, and the verdict stands. What remains is
  its ranges and webs, 3.5 to 6.3 times mir's intervals and hints on
  every program (Typescript 21.0 against 4.7 ms, zlib 19.6 against
  3.1); zlib's slot scan is down from 21.6 to 6.1 ms, and lsra's
  liveness and scan now beat mir's by more (Typescript 10.65 against
  16.16, 12.28 against 19.50), but on zlib its liveness and on Gameboy
  its scan are still longer. Its allocation is unchanged: the spills
  and edge moves below are the same counts. The edge figures below are
  sums over the runs measured, three for Typescript and two for the
  rest; per run, Mandreel's is 5.28M to 185K.

  Measured again at bc9f3d797, after the seventeen commits d27473bda to
  fe32d451a -- the scan reading its waiting lists only where an entry
  may have changed, a large function's liveness explored 64 registers at
  once, most overlaps answered by a test without a walk -- the same way
  on an idle machine (`-jitcompile 3`, the median of three rounds):

  | Program | mir | lsra |
  |---|---:|---:|
  | Typescript | 39.9 | 42.3 (53.8) |
  | zlib | 26.9 | 27.0 (36.0) |
  | Mandreel | 7.63 | 8.20 (10.8) |
  | PdfJS | 10.7 | 10.4 (12.9) |
  | Gameboy | 6.78 | 8.32 (10.7) |

  lsra's own phases are now 0.97 to 1.23 times mir's, and 1.21 to 1.58
  with building its function, which mir's scan does not need. Gameboy is
  the furthest, its ranges and scan; PdfJS's are below mir's. Its
  allocation is unchanged: spill cost against mir's is +0.7% on
  Typescript, +3.4% on zlib, +32% on Mandreel and +19% on PdfJS, -28% on
  Gameboy, and the edge cost is 78 to 96% lower but on zlib, 3.5 times
  higher. The compile cost no longer decides it; what lsra's code runs
  like in mir's place, spills and edges together, does, and that is a
  trial of stage 7b's.

  The paragraph below describes the first measurement.

  That is 1.45 to 3.2 times as long, before its locations are mapped
  back, with mir's uses and saves still needed. Projected: allocation
  20 to 40% down. lsra's liveness and scan are cheaper than mir's
  (Typescript 11.8 against 18.6 ms, 16.8 against 21.7). Its range lists
  and its webs' coalescing are not: each register gets a range a block
  it is live in, built from dense live-out sets, and each web is
  checked against another's lists. Together they take 28 ms where
  mir's single-span intervals and hints take 5.2. On zlib, its slot scan
  with holes alone takes 21.6 ms. Its liveness sets are dense, blocks
  times registers live across a boundary, which the WebAssembly
  optimizer bounds by refusing past `MaxLiveBytes`. The JIT refuses no
  function for its size, so mir's scan would have to stay behind it as
  a fallback. In code, weighing each spilled value by mir's cost in a
  slot, lsra without splitting spills about as much on Typescript
  (+0.8%), more on PdfJS (+19%), Mandreel (+32%) and zlib (+3%), and
  less on Gameboy (-28%).
- **Lead, for stage 7b:** in the same comparison, lsra's phi
  coalescing leaves 78 to 96% fewer weighted edge moves than mir's
  hints and groups: an edge whose phi and argument differ in location,
  weighed as the edge runs. That holds on Typescript (2.40M to 0.53M),
  Mandreel (10.6M to 0.37M), PdfJS (0.40M to 0.07M) and Gameboy (82K to
  5K), but not on zlib (0.64M to 2.24M), where mir's spill classes share
  the phis' slots. The lead is mir's own coalescing, as part of the
  backend's work, not lsra.
- **Workspace discipline in ssa and mir:** landed. Measured compiles
  1.2 to 3.2% faster, against the 5 to 15% projected, and garbage down by
  40 to 85% (`-jitcompile 10`, three alternated rounds, Ryzen 5 3600):

  | Program | ms per run | heap per run, MB |
  |---|---:|---:|
  | Typescript | 390.8 -> 384.9 | 60.3 -> 35.6 |
  | Mandreel | 82.2 -> 79.6 | 12.7 -> 7.6 |
  | zlib | 131.3 -> 127.2 | 19.7 -> 3.2 |
  | PdfJS | 78.8 -> 77.7 | 11.3 -> 8.2 |
  | Gameboy | 77.9 -> 76.9 | 11.4 -> 8.6 |

  No phase is slower. Most of the garbage was the workspaces making their
  tables again. A trim counted by jobs gave back a big compile's chunks as
  it ended, and the next compile as big made them again. The arenas and
  mir's scratch tables now keep what the compiles of the collector's
  current and last cycle needed, as `sync.Pool` does. A pooled workspace
  still goes whole when idle. A workspace also counts a cycle of its own
  once its compiles have used as much as it keeps (its work clock), so
  that a big compile's tables go after the compiles that follow it and
  not only at the collector's cycles: Octane's live heap after a run
  with the JIT, 306 to 337 MB, became 293 to 295, for 3% more
  allocation. Typescript's plain run allocates 611-659 ->
  512-529 MB, one collector cycle fewer; its wall time is level. What was
  saved was mostly bytes, which cost the collector more than the compile
  does; that is why the time gain is smaller than projected. Beside that:
  the builder's guards are a method rather than a closure, so their
  arguments stay off the heap, and a compile's lists are in its
  workspace. TestJITCompileWork measures each compile in warm workspaces
  too. What is left of Typescript's garbage is the code's own
  descriptions (about 12 MB of `-jitcompile 3`'s 34.5), the feedback's
  answers (about 8 MB and 64k objects, the snapshot's to remove), and
  mir's cold code as closures (about 50k objects, for stage 6's shared
  routines). `compilediff native` gives the same code for every compile
  (V8 suite, AWFY; Octane with `-any`, within a base-against-base
  control).
- **The compile's garbage, a second pass** (after stage 6): landed. What
  the workspace discipline left -- the feedback's answers, mir's cold code
  as closures, the builder's and escape analysis's maps and lists, the
  `Func` itself -- is now kept from one compile to the next: the `Func`
  and its lists in the SSA workspace's arenas, mir's cold paths as typed
  items in its workspace, the synchronous compile's feedback in a
  runtime's scratch, and the baseline tier's longer templates recorded
  once and stamped (internal/jit/README.md, "What a compile allocates").
  The code made is the same: `compilediff native` over the micro suite,
  the V8 suite, AWFY, SSR and Octane's benchmarks one a process (Crypto,
  which Math.random steers, with it seeded), and the baseline tier's dumps
  on amd64 and, for the micro and V8 suites, on arm64 under emulation. The
  code's footprint counts the exact arrays it holds: at v8bench's 32 MiB
  no compile, refusal or flush differs from the base; at a tight 8 MiB
  Typescript's compiles are refused for room 1,140 to 9,937 times a run
  where the base's were 15,352 to 20,728. *Measured*, main against the
  change, on the Threadripper PRO 9985WX (linux/amd64) and the Apple M5
  Max (darwin/arm64):

  | | Threadripper | M5 Max |
  |---|---:|---:|
  | V8 suite, `-jitcompile 100` (103 compiles a run): compile ms a run | 22.64 -> 19.85 (-12.3%) | 11.59 -> 9.71 (-16.2%) |
  | heap a run, MB | 4.19 -> 1.34 (-68%) | 4.22 -> 1.34 (-68%) |
  | objects a run | 24,918 -> 3,858 (-84.5%) | 25,112 -> 3,873 (-84.6%) |
  | wall / CPU, ms | 2,494 / 3,166 -> 2,222 / 2,566 | 1,309 / 1,538 -> 1,107 / 1,224 |
  | GC time (cycles) | 961 ms (29) -> 536 (14) | 264 ms (33) -> 148 (16) |
  | Typescript, `-jitcompile 5` (577 compiles a run): compile ms a run | 362.9 -> 331.6 (-8.6%) | 189.4 -> 170.1 (-10.2%) |
  | heap a run, MB | 48.7 -> 14.5 (-70%) | 47.8 -> 14.5 (-70%) |
  | objects a run | 242,968 -> 33,711 (-86%) | 226,357 -> 32,808 (-85.5%) |
  | wall / CPU, ms | 2,852 / 3,454 -> 2,706 / 3,124 | 1,518 / 1,760 -> 1,423 / 1,618 |
  | peak RSS, MB | 383 -> 334 | 393 -> 360 |
  | V8 suite, baseline tier (`QJS_BLREPEAT=500`): wall / CPU, ms | 1,242 / 1,458 -> 944 / 1,122 (-24%) | 844 / 918 -> 625 / 704 (-26%) |
  | Typescript, baseline tier (`QJS_BLREPEAT=50`): wall / CPU, ms | 1,526 / 1,807 -> 1,383 / 1,674 (-9.3%) | 853 / 983 -> 750 / 802 (-12%) |

  On the Ryzen 5 3600, main against the change, alternated: the compile
  gate (`-jitcompile 10`, ms a run of all compiles, two runs each)
  Typescript 62.9 -> 56.3 (-10%), Mandreel 91.3 -> 84.6 (-7%), zlib
  94.4 -> 86.3 (-9%), PdfJS 72.2 -> 67.9 (-6%), Gameboy 482 -> 432
  (-10%); their heap a run 78 -> 27 MB (-65%) and
  objects 404,000 -> 65,000 (-84%). The V8 suite's compiles
  (`-jitcompile 100`) 7 to 17% shorter by benchmark, their objects a run
  about 900 -> 100. The baseline tier alone, the V8 suite
  (`QJS_BLREPEAT=500`) 2,245 -> 1,752 ms (-22%) and Typescript
  (`QJS_BLREPEAT=50`) 2,434 -> 2,269 ms (-7%). Run time is level (four
  placements, steady and first run): the micro suite's geometric mean
  0.999, no test 3% slower at every placement; Octane +0.5% and -2.2%,
  in the background -1.3% and -0.8%; the V8 suite +0.4% and -1.9%; AWFY
  +0.2% and -0.3%; ssr -1.3% and -0.6%.

  A runtime's compile scratch keeps what it has made for the runtime's
  life, every chunk and the largest of each list: 0.12 MB after the micro
  suite or the fresh suite's small scripts, 0.15 MB after the V8 suite,
  0.39 MB after zlib and 0.62 MB after Typescript, the most of a whole
  Octane run (its slices' backing arrays, Threadripper PRO 9985WX). A
  follow-up: give it back where the JIT lets go of its idle state, as
  the workspaces are, if a host with many runtimes shows it.

### Stage 3: closures and cells natively

2 to 4 weeks, 2,000 to 3,000 lines, low to medium risk. Depends on stage
0.

- **Builds:** closures, cells and arguments objects made natively, and
  the level in the context.
- **Gain:** Earley 1.7 to 2.1x, EarleyBoyer 1.3 to 1.45x, the composite
  +3.3 to 4.7%, and the JIT faster than the interpreter on Earley;
  Typescript about 0.
- **Compile time:** emit +1 to 2% for the pool takes.
- **Gate:** no `jitRegFrameOp` in Earley's profile; a test that the JIT
  is not slower than the interpreter on Earley; the marking rule's tests
  for the new stores (`jitMarkingForTest`, `TestJITSameWorkWhileMarking`).
- **Status:** landed. Native code reads a native callee's own arguments,
  takes the cells of functions capturing up to sixteen locals and the
  closures from their pools, gives a call's entry cells back where no
  closure took them, makes rest parameters' arrays and unmapped arguments
  objects from pools, and finds a native callee's level in one load from
  the code its context names. Measured on a Ryzen 5 3600 against the
  stage's base (fresh processes, medians), beside the projection: Earley
  with the JIT 126.1 to 66.6 ms, 1.89x (projected 1.7 to 2.1x; compiling
  in the background 117.2 to 61.7, 1.90x); the gate met, `jitRegFrameOp`'s
  calls on Earley 588,835 to 416 in 30 warm runs and the JIT 26% faster
  than the interpreter on Earley (66.6 ms against 90.2; the interpreter
  level, 90.8 at the base); EarleyBoyer's fixed work 628.7 to 578.9 ms,
  1.09x, below the projected 1.3 to 1.45x, while its score rose 1.58x
  (5,750 to 9,098) and the V8 suite's composite +6.6% (7,775 to 8,287),
  past the projected +3.3 to 4.7%; the suite's fixed work -1.7% (705.6 to
  693.5 ms), the interpreter's composite level (3,096 to 3,089).
  Micro-benchmarks with the JIT: `closure_cells_ten` 368 to 41.8 ns,
  `args_read` 466 to 133, `closure_make` 64.4 to 26.5,
  `closure_many_locals` 71.0 to 32.8, `rest_param` 176 to 93.9,
  `closure_kept_cells` 479 to 260, `arguments_object` 373 to 260;
  generators, methods and calls level or faster. Those two were not
  what a single run of each gives: `args_read`'s 133 was of a round
  after the first, whose loop's first code left at its inlined callee's
  object literal at every turn, was found slow at its loop, and ran
  996,348 of its 1,048,576 turns in the interpreter, 532 ns in the full
  micro run against the interpreter's 196; and `arguments_object`'s
  length and element reads of the object were calls of Go, slower than
  the interpreter's 211. An inlined callee's literal now defines its
  fields natively, code compiled again is judged afresh at its loops,
  and an arguments object's length and an unmapped one's elements are
  read natively where a site has met them: at four placements on the
  Ryzen 5 3600, `args_read` 549 to 125 ns and `arguments_object` 273 to
  114, both faster than the interpreter; the V8 suite, AWFY's CD,
  Richards, DeltaBlue and Json level, Octane's Typescript -1.2%,
  RayTrace -3.1%, Box2D -1.5%, Gameboy and PdfJS level. The price, the store of
  the code's id at each native call's entry: `call_mutual` +2.1% and
  `tail_mutual` +1.7%, each slower at 2 of 4 placements, none 3% slower at
  all four.
- **Status, the level in the context:** done: every native entry names its
  code in the context (`abi.Context`'s `Code`: the call entry, the tail
  entry, a generator's resumption, an id stored as an immediate; none
  where Go runs the callee), and `jitRegLevelAt` reads it in one load --
  its search of the function's code now (template, realm, cache, the
  retired code by where its callee returns), `regLevelsIn`'s
  return-address test and the stand-in frame's clearing at each call of Go
  gone. Measured on the Ryzen 5 3600, at four placements against the cells
  and arguments made natively: no gain on Earley after those steps; a
  simplification, the level found exactly in one load; the tail-call
  entry's one store costs tail_mutual +2.5% at 2 of 4 placements, the call
  micros' geometric mean 1.001, the V8 suite +0.6%, within its range.
  Follow-up, after this stage: with the context naming its code, a
  function may be compiled again while native calls of it run its old
  code, as V8 installs new code under older frames, the old kept until no
  context names it, which retires `regCalled`'s look at every context by
  the function.
- **Status, closures, cells and arguments:** what native code makes was
  counted first: closures and cells were taken from their pools already,
  and Earley's calls of Go on a native frame were 86% reads of a native
  callee's own arguments (`sc_list`, `sc_append`), 12% the entry cells of
  `deriv_trees`, which captures ten locals where the pool took four, and
  the rest refills. The arguments are now read natively (`mir`'s
  `argRead`), the cells of functions capturing up to sixteen locals taken
  from their pools natively, and a pool run out filled again by a call of
  Go that finds no frame (`poolRefill`): Earley's operations on a frame
  (`jitRegFrameOp`), in 30 runs once warm, fell from 588,835 to 75,985
  with the arguments, and to 416 with the cells and refills. Timed on a
  Ryzen 5 3600 (5 rounds, fresh processes): Earley with the JIT 76.6 ms
  at the base, 63.6 with the arguments, 51.9 with the cells (1.48x; the
  projection was 1.7-2.1x), against the interpreter's 49.1; EarleyBoyer
  -6.3%, the V8 suite's total -4.0%. What was left was allocation: the
  JIT made 26% more objects than the interpreter on Earley, its entries'
  cells, taken whether or not a closure took them. They now go back to
  their pool where none did (`ssa.Func`'s `CellsKept`): 2% more, and a
  pool's closures are made without looking up what they capture. A rest
  parameter's array and an unmapped arguments object are made natively
  from pools too (`frameMade`), which no suite's native code makes: the
  family closed for general code (`rest_param`, `arguments_object`).

### Stage 4: inlining, loops and redundancy

7 to 10 weeks, 6,000 to 9,000 lines, medium risk. Depends on stage 2's
compile headroom.

- **Builds:** polymorphic inlining with the calibrated sizes, the frame
  room checked once at entry; W2, OSR compiled apart, then peeling with a
  loop-effects summary and `licm`; W3, facts across the CFG, load
  elimination and store forwarding. Missing from the plan and added to
  it, P4: calls made natively from inlined frames -- built-ins first,
  then functions -- the depth bounded as V8's nesting is rather than at
  three, and recursion refused only where it is direct. A callee had
  been inlined only where every call in it was inlined too, which kept
  DeltaBlue's `OrderedCollection` methods and Richards' and RayTrace's
  targets out of their callers; both steps, the built-ins and the
  functions, have landed.
- **Gain:** the composite +5 / +8 / +11%; at the middle DeltaBlue 1.33x,
  EarleyBoyer 1.44x with stage 3, Richards 1.12x, NavierStokes and Crypto
  1.07x. Polymorphic inlining alone is +2.5 to 5%; the rest is the loops
  and the redundancy. Typescript plus or minus 3%.
- **Compile time:** inlining +5 to 15% in build and emit on
  inlining-heavy code; peeling +3 to 8% on loop-heavy compiles, +1% on
  Typescript; W3 plus or minus 2%, offset by W1's later savings. This is
  the stage that must make its case, within stage 2's gain (D7).
- **Gate:** DeltaBlue, Richards, RayTrace, Crypto and NavierStokes at two
  placements and four JIT offsets (`V8BENCH_JITPAD`, `V8BENCH_JITSEED`,
  `V8BENCH_JITLINE`); `TestJITCompileLinear` for W3's walk; `-jitcompile
  10` per phase, a phase over +10% put to the maintainer;
  `TestJITCompileWork` with the reason recorded; test262 with
  `-conformance.jit`, every function entered by OSR under
  `QJS_JIT_STRESS`.
- **Takes up:** performance-plan.md's "Inlining sizes calibrated to V8's
  bytecode".
- **Status:** landed, b2a17e331 (2026-11-29). Measured on a Ryzen 5 3600
  under Windows, Go 1.27.3, the stage's tip against its base 47c56870d at
  four placements each, the fixed work's median: with the JIT, steady
  state the V8 suite -5.5%, Octane -4.3%, Are We Fast Yet -10.2%, the
  server render -1.4%, each faster at every placement; first runs
  included, +0.9%, -7.9%, -10.2% and -8.1%; without the JIT level (-0.4%,
  +0.1%, 0.0%); the micro-benchmarks with the JIT 0.914 of the base's by
  the geometric mean. Against the projection's middle (the composite +8%,
  DeltaBlue 1.33x, Richards 1.12x, NavierStokes and Crypto 1.07x): the
  V8 suite's DeltaBlue 1.61x and RayTrace 1.11x faster in steady state,
  Octane's Richards 1.19x in steady state and the V8 suite's Richards
  +4.9% in its first run (OSR's code compiled apart), and the
  composite at the stage's integration before its last fixes 9,335
  against stage 3's 8,248 (+13%). Typescript, projected level, is 5.1%
  faster in its first run and 3.2% slower in steady state, which the
  follow-up that judges a stretch by the calls it makes natively is for.
  The compile cost (D7), the maintainer's to review at the stage's end:
  per run of a benchmark's compiles, Box2D 15.6 to 24.2 ms (the sizes +3,
  the peeling and the facts' walk +5), EarleyBoyer 3.6 to 6.0 (recursion
  inlined 50 deep), V8 DeltaBlue 4.75 to 10.6 (paid in its later runs,
  its steady state 38% faster), NavierStokes +34% and RegExp 4.0 to 7.4
  (peeling), against +5 to 15% projected for inlining and +3 to 8% for
  peeling. The follow-ups, landed through 31b34a6b7 (2026-11-29): a
  learned call of Go left out of the judgment while its compile is
  pending, and counted once toward calling a notNative callee again; a
  built-in's callback entering its function's code and spending its
  budget; a frame Go entered giving itself to its tail callee natively;
  the arguments object read past its count, read when made, and written
  natively, and callees that keep their arguments inlined in loops and
  tail-jumped to; a sparse array's store made by Go from native code; a
  built-in's loop peeled with its callback inlined, and the string
  builder begun by a peeled addition; a parameter's own slot as its
  spill operand; the megamorphic cache's fill made without an
  allocation and `{}`'s room across setPrototypeOf; a big compile's
  memory no longer kept a cycle past it; a host-only refusal asked
  again only once what it was judged on changed. The stretch judged by
  the calls it makes natively was measured and left to stage 5: a
  native round trip from the interpreter costs about 215 ns against an
  interpreted call's 75 ns and 3 ns an instruction, so jitSSAMinWork's
  20 instructions stay until the baseline tier changes what a crossing
  costs. Measured at 983989351 on a Ryzen 5 3600 under Windows, Go
  1.27.3, against 47c56870d at four placements each: with the JIT,
  steady state the V8 suite -5.8%, Octane -5.3%, Are We Fast Yet -9.8%,
  the server render -15.7%, first runs included -0.5%, -8.6%, -10.4%
  and -18.8%; without the JIT level; the micro-benchmarks 0.909 of the
  base's by the geometric mean. Still slower at every placement: first
  runs of NavierStokes (+22%), Box2D (+12%), EarleyBoyer, RegExp and
  Richards (+6% each), whose compiles grew most; Typescript's steady
  state +2.2%; and 29 micro rows by 3% or more, among them tail_mutual
  +79%, upvalue_sum +35% (stage 5's OSR warm-up), async_await +22%,
  array_map_tail_args +17% and the callback rows (+3 to 8%). The
  compiles' cost per run against the same base: Typescript 406.8 to
  466.4 ms (+14.7%), Gameboy 79.0 to 100.2 (+27%), Box2D 28.1 to 44.3
  (+57%), EarleyBoyer 5.9 to 8.9, RegExp 4.2 to 7.6 and NavierStokes 3.3
  to 7.1 (with 12 compiles against 8 and 21 against 11, OSR's code
  compiled apart), Mandreel +4.5%, PdfJS -9.9%, zlib -40%, DeltaBlue
  -19%; the SSA's build and Optimize carry nearly all of it, the
  allocator's hints and scan 13 to 85% cheaper. Profiled, the compile
  has no function above 4.7% of it: its growth is the code it compiles
  -- inlined bytes 4.6 to 18 times the base's, peeling 9 to 54% more
  values -- each as V8 decides it, and no cut that leaves the code the
  same was found above about 2%. Then, at b16684136: a loop's code
  owned by its function and keyed by its header, as V8's OSR cache in
  the feedback vector, so that a learned recompile of the function
  keeps loop code built from no less learning and drops only stale
  code (loop code compiled, dropped and compiled again 26 times a run
  across the suites, now 18, the rest stale; PdfJS's compiles 186 to
  180 and 5.7% less compile time a run, the suites level); a callee
  judged slow at its entries tail-jumped to natively all the same,
  since a native jump makes no crossing (tail_mutual 15.1 to 8.8 ns,
  the base's); an await the interpreter goes on past in place
  resuming the frame in the function's code, as V8's every await
  resumes there (async_await's second compile gone, 5.3 to 5.1 ns);
  and the function's code compiled from the same learning as its
  loop's code keeping that code's verdict on its calls of Go, the two
  being one speculation (json_parse_small 533 to 445 ns, the base's
  448). After v0.46.0, of the parked follow-ups, the runtime's,
  memory's, compile cost's and size's (Ryzen 9 9950X3D2, two
  placements): a sparse array made dense again by a V8-like memory
  rule as an element is added, of ShouldConvertToFastElements' kind
  (dense storage at most twice the memory it holds) but with our
  storage's sizes, 16 bytes a dense element and 40 a table entry, so
  the threshold is ours, not V8's figure -- an array filled from its
  end down dense at its 821st store of 4,096, where V8 converts at
  about its 342nd, not its 3,073rd as before (array_fill_down -45% without the JIT, -40% with it); a shape's
  transitions past its first kept by their edges' words, a map's fast
  path (json_parse_varied -7 and -10%, set_proto_fresh -9% without the
  JIT); the liveness across stores reading a state's candidates by its
  nodes, once a node (Optimize 0.6 to 1.5% faster, the code the same);
  and a snapshot's tables sorted by one order, the binary with the JIT
  616 KB smaller. Counted and left as they are: a big compile's arenas
  regrowing after their trim, 7.5 MB of the 1,018 MB Octane allocates
  a run; the notNative retry, a mark or none a benchmark and 417 calls
  of Go over every suite, which stage 5's deopts into baseline code and
  stage 6's native calls of interpreted callees remove the reason for;
  regCallback's budget, spent and its code entered since 641d97a56;
  and the compile record's two other cuts, no cut there leaving the
  code the same. What follows is the stage's record as
  it was built.
  Landed during the stage: the sizes, a callee's estimated bytes of
  V8's bytecode at Turbofan's bounds (460, 920, 30 small and counted
  apart, the budget's fifth to spare, candidates by frequency over
  size); the frame's room checked once, at register code's start, its
  slots kept below the stack's end native calls check against and its
  contexts one check; and every function compiled by its own budget, a
  native caller's call of it compiling none. Measured on a Ryzen 5 3600
  at four placements and JIT offsets, against the projection's middle:
  Richards -2.9%, DeltaBlue -4.9%, RayTrace -1.6%, Crypto +0.4%,
  NavierStokes level (projected, for the whole stage, -11%, -25%, -5%,
  -7%, -7%; polymorphic inlining alone +2.5 to 5% of the composite);
  Typescript's compiles 630 to 549 and its compile time +4.4% (build
  +6.4%, liveness +7.7%, scan +6.2%, against the +5 to 15% projected in
  build and emit), Gameboy's 355 to 336 and -2.2%, its run level.
  Built, to be timed: polymorphic sites, a call of two to four
  functions inlining each behind a check of its function, one it has
  not met deoptimizing the code and learned as its target, past four
  the call made natively from then on (internal/jit/README.md,
  "Inlining"); the asm.js table kernel's four table functions are
  inlined so. Built, to be timed: calls made natively from inlined
  frames, of frameless built-ins and of functions, a function's callee
  run as many contexts further on as the frame is inlined deep, the
  frames it is made from described by the call's state for Go to make
  (internal/jit/README.md, "Inlining", "Calls from inlined frames"); the
  depth at V8's nesting bound, 50 frames, not three; recursion refused
  only where it is direct; a callee priced by its own size and its
  code's inlined bytes, as V8's candidate is, charged its own size, its
  calls planned after it against the budget left; such a call past its
  sites' functions a generic call through the link, as a root's is, Go
  calling one the generic check does not take on the frames its state
  describes -- without it, each function past the sites invalidated the
  owner: Typescript's compiles 653 to 663, against 534 without calls from
  inlined frames, and 555 with it. Measured with them on a Ryzen 5 3600,
  Typescript's steady state is 7% slower and its compiles 14% longer a
  run; counted, its inlined bytes are 96% more. The steady state's loss is
  an exit, not the
  code: AstWalker.walk inlined in its recursive walkers, its pre call
  inlined for one pass's function, left at that check some 3,000 times a
  run in later passes, the miss not learned (to be fixed with B1, an exit
  in an inlined frame learned as V8's eager deopt). Built, to be timed:
  the plan takes its calls from one queue, the root's and its callees' at
  every depth, small ones at once, the rest by frequency over own and
  inlined size, a callee's call's frequency its own times its callee's
  call's, as V8's JSInliningHeuristic keeps one set of candidates; and a
  polymorphic call judges each function alone, inlining those that may
  be and calling the others natively past their checks (B2), where any
  one not inlinable had kept all from being inlined; and, as V8's
  Finalize does, it is first judged whole, its functions' sizes and
  their code's inlined bytes together against the budget with the
  reserve, and turned away whole where they do not fit (polyFits). Counted, not timed:
  Typescript's inlined bytes are level at depth 50 and depth 3 (172 to
  178 KB a run, 176 to 181 KB), as they were with the calls from inlined
  frames alone, because the 920-byte budget binds in only 26 to 32 of its
  some 1,100 compiles: the order decides what those few compiles take,
  not the total. At depth 50 its frames reach ten deep. Its inlined bytes
  a run are 169 to 171 KB, against 176 KB before the queue, and its SSA
  values a compile level (446 to 449 built, 392 to 394 optimized, against
  450 and 393). Its compiles ask Inline 40% less, each call once.
  Richards' schedule inlines two of task.run's four targets in its
  inlined TCB.run, where it inlined none. Of the other two, IdleTask.run
  makes a call it has never made, which an inlined frame cannot make as a
  call of Go; it is to be an exit there, as V8's call with no feedback is a
  soft deoptimization. WorkerTask.run has a loop and calls outside it,
  which the loop rule (maxInlineLoop) refuses.
  Kept as an interim: a callee its native caller calls often, at least
  0.05 of the caller's invocations, is compiled at once for it
  (`jitRegCalledOften`), not by its own budget. It is kept for the shape
  of V8's tiers, not for a gain measured: without it, the callees
  Octane's Box2D calls from native code were compiled at 899 invocations,
  against 104 to 245 with it, and ran in the interpreter meanwhile, Go
  making 11,027 calls of functions with no code over 30 runs, against 4,517. The rule covers
  two gaps. The tier: V8's callee warms up on baseline code, ours in the
  interpreter, which stage 5's baseline tier closes. The call: our
  native code's call of a function with no code goes through Go, where
  V8's optimized code calls an interpreted or baseline function by the
  ordinary calling convention, with no runtime transition -- the middle
  level's call set-up for such a callee, stage 6's. The rule goes once
  both have landed.
  Open, to be fixed in this stage after the calls from inlined frames
  and measured then: a compile in the background snapshots, on the
  runtime's goroutine, every callee a build may inline, by depth and
  function, whatever the inlining budget; polymorphic sites took every
  target's callees in, Typescript's first run gathering 3,403 callees
  where it had gathered 2,403, its snapshots 75 MB of allocation where
  they had been 46, for 5% fewer compiles. The walk is to spend the
  budget in the builder's order, the callees a build then needs and the
  walk did not gather counted. Its first half has landed: a build makes
  a callee's feedback only once its budget admits the callee, so that a
  callee turned away has no feedback made, nor its snapshot derived on
  the worker. Counted (not timed), Typescript's first run in the background
  derives 2,227 callees' snapshots where it derived 3,749, its sampled
  derivation allocation 76 MB where it was 86; on the spot Box2D makes
  162 callees' feedback where it made 180. The walk itself, which
  gathers on the goroutine, is unchanged so far: 3,838 callees, 80 MB.
  The walk's second half waits for the calls from inlined frames: a
  build admits a callee by its size and may refuse it after, for a call
  in it it can neither make nor inline, giving its budget back, so a
  walk counting what the build may keep can miss a callee a build then
  takes (8 of Octane's 733 functions did); with those calls made
  natively the refusal is gone.
  The sizes' compile cost (D7), measured on a Ryzen 5 3600 against the
  stage's base: Typescript's build +18% and its compiles' total +10%
  (-jitcompile 10), Box2D's +11%; Box2D's first run +4.5% on the spot
  and +8% in the background; Typescript's first run in the background
  +3%. Accepted for now by the maintainer, pending three items before
  the stage lands: the plan's asks made cheaper (they rose 22% as more
  callees fit, 314 to 384 a run on Box2D), a snapshot node holding only
  what a build reads (some 20 KB a node now), and the walk's second
  half. The first is done: a call made too seldom to inline
  (min_inlining_frequency) is no longer asked what it would
  inline, now that an answer no longer depends on which question came
  first; Typescript's on-the-spot run asks Inline 6,101 times rather
  than 12,674 and InlineTargets 1,510 rather than 6,327, with the same
  code. The second has landed: a node's tables of answers are made at
  their first answers, a call keeps as many targets as it found, and
  what a compile's snapshots keep once is the root's alone, the node's
  snapshot and feedback 3,296 bytes where they were 5,896 and a call's
  kept targets about 600 where they were 2,448. Counted (not timed),
  the snapshots' sampled allocation on the runtime's goroutine in the
  background's first runs: Typescript 66 MB where it was 111 (5,359
  callees gathered against 5,186), Box2D 4.4 MB where it was 7.1,
  Gameboy 11.9 MB where it was 19.2; their allocations' count level.
  The redundancy work's optimize savings are counted beside these at
  the stage's end.
  The walk's second half has landed otherwise than planned: not a
  count of the budget, which counted (not timed) would have missed a
  callee in 10 to 12% of Octane's compiles, the build giving budget back
  on refusals the walk cannot see, but the refusals the callee's register
  code decides -- size, handlers, a derived constructor, a loop in code
  over 62 bytes -- made one predicate (`compile.InlineabilityOf`, V8's
  GetInlineability on the bytecode) that the build applies first, before
  it resolves a callee, and the walk applies to gather nothing of a
  callee it refuses, nor of what that callee calls. Counted in the
  background, one run each: Octane's full snapshots 6,453 to 5,341 and
  the worker's derivations 3,615 to 3,175, AWFY's 2,075 to 1,603 and
  1,210 to 1,102, the V8 suite's 325 to 253; no miss; the build's
  verdicts the same (each refusal by the code is one InlineCalls makes
  of the program), its code the same (compilediff native). The loop
  rule (maxInlineLoop) is ours, not V8's, and is to be removed after E
  and W3 as a timed commit, which with one predicate changes the build
  and the walk together.
  The exits' work, before W2 and W3: what native code left to Go
  at exits that the stage's loops would meet: a resume entry after what
  Go ran is made only where Go has gone on there (`ssa.Func`'s
  `Unresumed`), the rest learned and compiled again for; element reads'
  and writes' kinds and types recorded by the interpreter's feedback
  handlers and known to the first compile; a rope and a string not of
  ASCII given to native code by Go; a loose equality of an object and a
  primitive a continuing call of Go that may run script. At integration
  the rope and the string not of ASCII are given by the base's plain
  call of Go for a code unit (`ssa.GoCharCode`), which does the same and
  replaced this work's own mechanism; the figures below are as measured
  with this work's. Element reads
  had not been in any of the stage's plans: their exits were most of
  Gameboy's, Typescript's and PdfJS's (get_index 1,612, 1,634 and 2,269
  in a run; none now). Measured on a Ryzen 5 3600 against the base, four
  placements, these commits to the element writes' types: the
  interpreter's 181 micro-benchmarks level (geomean 1.000, none 3%
  slower at every placement); the gate's five level (-0.1% on the spot
  and in the background; Richards -1.5% and -2.3%); in steady state
  PdfJS -6.0%, Gameboy -1.9%, Typescript -1.5% on the spot (-3.2%, -1.4%,
  -1.8% in the background), Are We Fast Yet's Richards -2.7% and -4.4%;
  first runs in fresh processes Gameboy -10.9%, PdfJS -12.9%, DeltaBlue
  -9.4% on the spot (Gameboy -6.6%, PdfJS -5.1% in the background);
  `-jitcompile 10` Typescript -9.3%, Mandreel -5.7%, zlib -0.3%, PdfJS
  -30.1% (136 compiles to 117), Gameboy -9.2%, no phase over +10%. The
  entries' change alone was PdfJS -3.1%, Gameboy -1.7%, Typescript
  +0.2%. Then element reads' typed array types, in a lattice byte of
  their own the first compile reads: over the 69 micro-benchmarks of
  typed arrays and DataViews, steady state 0.989 of the base by the
  geomean (none 3% slower at every placement), their first rounds in
  fresh processes 0.991 (typed_i64_write -14.2%, typed_u64_write -16.5%,
  reads -0.1% to -2.6%); the interpreter level over 111 tests (1.000);
  the gate's five's first runs in the background Richards -1.3%,
  DeltaBlue +3.3%, Crypto +1.4%, RayTrace -0.2%, NavierStokes +2.2%. Their
  gain is mainly in what no longer leaves: Gameboy's native type
  learnings 99 to 2 a run, PdfJS's 14 to none. Then W2's first part, OSR
  compiled apart: a function's code is entered at its start alone, and a
  frame in a loop goes on in code compiled for that loop, entered at its
  header alone, one for each header a frame waited at; the two codes, from
  one feedback, deoptimize as one. Counted over the gate's five (`-mode
  fixed -n 3`, every compile, the code for a loop counted apart), the
  phis at loop headers fell from 38 to 11 on DeltaBlue, 25 to 21 on
  Richards, 34 to 21 on RayTrace, 191 to 85 on NavierStokes and 150 to 46
  on Crypto, the entries a compile from 1.24-3.25 to 1.00-1.12, for 4, 1,
  1, 10 and 9 more compiles. Measured on a Ryzen 5 3600, four placements,
  with the JIT: in steady state the gate's five -1.7% on the spot and
  -2.0% in the background against the base (NavierStokes -3.6% and
  -3.8%, Richards -1.9% and -3.5%), E2's own part -1.9% and -2.0%
  (DeltaBlue -5.5% in the background); Are We Fast Yet's Richards -3.7%
  and -5.3%; Octane's Typescript +4.0%, Gameboy +4.0% and PdfJS +2.1% on
  the spot, slower at every placement, -1.0%, +1.1% and 0.0% in the
  background. First runs, fresh processes, medians of 20, on the spot:
  Richards +13.6%, DeltaBlue +9.5%, NavierStokes +9.4%, Crypto +6.2%,
  Typescript +2.0%, Gameboy -1.6%, PdfJS -6.1%; in the background
  NavierStokes +9.4%, the others level to -3.7%. `-jitcompile 10`:
  Mandreel's compiles 85 to 120, its compile work +54% (liveness +104%),
  Gameboy's 355 to 408 (+24%), Typescript's 628 to 696 (+14%), PdfJS
  -7%, zlib -52%. The extra compiles were code for a loop compiled at the
  check that compiled its function's code, for a frame about to leave the
  loop: of Mandreel's 33 such codes 30, of Gameboy's 64 61, of
  Typescript's 63 57, and 85-97% of them entered once, while every later
  call entered the function's code at its start; Mandreel's liveness work
  for them equalled all its function codes'. That check now compiles the
  function's code alone, and code for the loop only where a later check
  finds the frame still there, as V8 raises its OSR urgency only once
  the function is already to tier up (`TieringManager::MaybeOptimizeFrame`):
  Mandreel's codes for loops 33 to 15 and their liveness work a third,
  Gameboy's 64 to 56, Typescript's 63 to 9, DeltaBlue's 3 and Crypto's 7
  to none, NavierStokes' 9 to 8. Not yet timed. Then `parseInt` of what is no number a call
  of Go that goes on, not a guard's exit: Typescript's host exits at
  call_w 218 to 7 a run on the spot, 204 to 4 in the background (`-mode
  fixed -n 3`), its exits to Go 451 to 244. Not yet timed.
  W3's first part: `knownShapes` made one walk of the dominator tree, its
  facts met at merges by intersection and kept through a loop's header for
  what the loop's effects summary (`ssa/loops.go`) does not kill, a
  transition forgetting its own shape's objects alone; counted over one
  run each, shape checks known DeltaBlue 47 to 63 of 201, Richards 155 to
  180 of 287, RayTrace 133 to 161 of 449, Crypto 42 to 51 of 105, Box2D
  1,511 to 1,792 of 3,577. Then load elimination and store forwarding in
  the same walk, of properties, elements and lengths, through the places'
  cells and values. Then the kinds a value may be, met by union at merges
  and kept through loops, and an object's facts made its value's, not its
  guard's pointer's: counted over one run each, guards of what a value is
  that check nothing Richards 21 of 222, RayTrace 7 of 491, Crypto 6 of
  180, NavierStokes 3 of 199, Box2D 685 of 2,636 (one of them known by a
  merge alone, seven by an Array's guard implying another), and with
  them shape checks known Richards 180 to 195, RayTrace 161 to 167,
  Box2D 1,806 to 2,421, loads found again Box2D 832 to 1,011. Then an
  element store's kills no coarser than V8's load elimination's: an
  allocation's array apart from other allocations, constants and the
  values the function was entered with, an Array's constant indexes apart,
  lengths killed only by a store that may grow the array and by writes by
  a key, and allocations killing nothing: loads found again RayTrace 54
  to 57, Box2D 1,011 to 1,021, shape checks known RayTrace 167 to 171,
  Box2D 2,421 to 2,430, the rest level, as the element reads of the
  gate's suites have no fact a store had killed; not yet timed. The
  walk's compile cost, measured with `-jitcompile 10` on the AMD Ryzen 5
  3600: the optimize phase +32% on Typescript, +35% on Gameboy, +29% on
  Box2D, +17% on PdfJS, +11% on Mandreel over the base, the compiles'
  totals +2 to +6%, the later phases 0 to 8 us a compile faster; no part
  of it superlinear, the cost Go's inlined map accesses, a pass of the
  kills over every value, and rewriteChain's second pass over the values
  and states. Its tables of its own, kills asked only of what kills, the
  replacements made as the walk goes and removeDead's live ops by a
  table took the optimize phase to +22%, +29%, +20%, +15% and +8%,
  still over D7's 10% on four of them. Against it, the gate's five
  2.7% faster on the spot and 3.8% in the background, Crypto 6%, Box2D
  6.3%, and the code 1.3 to 7% smaller. Under D7: accepted for now by
  the maintainer, pending a further cut of the walk, and reviewed again
  at the stage's end with D7's other items (optimize phase +21.6% on
  Typescript, +29.0% on Gameboy, +19.6% on Box2D, +15.1% on PdfJS,
  +8.3% on Mandreel; the compiles' totals +2 to +6%). Then reads through
  prototypes:
  a holder's shape known by its address and its cell as a place, a read
  whose object and holders are known checking nothing or found again;
  counted over one run each, shape checks known DeltaBlue 47 to 75,
  Richards 195 to 223, RayTrace 171 to 176, Box2D 1,677 to 1,728, holder
  reads known DeltaBlue 6, Richards 8, RayTrace 6, Box2D 46. The first
  read in an activation still checks its object and holders -- 35 such
  checks over DeltaBlue's 14 compiles, 144 over Box2D's 68 -- until
  stage 7's dependencies (W1). Then global bindings' cells as places, a
  global object's of the cell's class of its own shape: counted over one
  run each, cells found again DeltaBlue 6, RayTrace 36, Crypto 5,
  NavierStokes 7, Box2D 7, Mandreel 4,004, and with them loads found again
  DeltaBlue 4 to 16, RayTrace 60 to 167, NavierStokes 0 to 6, Mandreel 3
  to 3,895, shape checks known RayTrace 176 to 269, DeltaBlue 75 to 81;
  code 1.7% smaller over the V8 suite, 9.7% on Mandreel. Then reads of
  several shapes: an object known to be of one of a read's cases, a read
  of the same cases finding the cell and the value again; counted over
  one run each, Box2D 29 such reads, loads found again 751 to 782, Crypto
  and RayTrace one each, DeltaBlue none (its EqualityConstraint's second
  `this.direction`, `Direction` and `FORWARD` are found again already, by
  shapes and global cells; its second compare is the same `eqtagged`,
  GVN's). Then identity guards (`OpSameObject`) known of a value: a
  dominated one of the same value and function goes; counted over one
  run each, Box2D 13, RayTrace 10, DeltaBlue 1. Then values numbered in
  the walk, as Maglev's builder keeps its available expressions: an
  arithmetic, a conversion, a comparison or an equality of the same
  operands as one that dominates it is that one, a comparison its block's
  branch tests left to the branch, a box left alone (an exit makes it);
  counted over one run each, Box2D 91, NavierStokes 21, Crypto 17 (am3's
  three `toi32` pairs), Richards 2, DeltaBlue 1 (EqualityConstraint's
  second `eqtagged`, whose code went from 3,456 bytes to 2,688 and its
  spills from 6 to 3), RayTrace none. The code is 0.2 to 0.7% smaller
  over the V8 suite, Box2D, Gameboy and Typescript; am3's loop is 853
  bytes, from 912, with no spill in it either way. The spills grow by 10
  over the V8 suite's compiles, 16 over Box2D's, 25 over Typescript's and
  48 over Gameboy's, where a `toi32` of a double that stays live is kept
  across the blocks rather than made again in each: an int32 live
  beside the double, which the allocator does not make again (stage 7,
  W8). TestJITCompileWork's record moved: the optimize phase's bytes 9
  to 24% up on the 400-value shapes and 13 to 27% (2 to 3 KB) on the
  asm.js kernels, from the table and the sweep after the walk, which
  their replacements now ask for; spill400's saves 15% fewer, its
  allocator's prepare and scan 7 to 8%. Pointer guards across a loop's
  header, which peeling multiplies: a body's guard of a value a guard
  before the header found is replaced by that guard's pointer, as now
  and as TurboFan's redundancy elimination does. Counted on W2's peeling and
  licm merged with W3 and its extensions, a build for counting only, one
  run each: the guards of an operand from outside an innermost loop left
  in it are, over the V8 suite, arrayof 11, unbox 7, indexedof 5 and
  objectof 4; over Octane objectof 412, unbox 100, indexedof 20 and
  arrayof 11; over the asm.js micro-benchmarks objectof 1. The pointers
  from outside an innermost loop that its body uses number 206 over the
  V8 suite, 114 of them with their tagged value in the header's state
  too, two values live for one object; 674 and 448 over Octane, 15 and
  15 over the asm.js micro-benchmarks. am3 has 5 spills there, none of
  them read or written in its loop, which before peeling reloads one a
  turn. With those guards made `Known` instead, one value live for each
  object, the spills' accesses inside loops (counted in the code, by
  each polled back edge's range) go from 2,020 to 1,893 over the V8
  suite, 42,244 to 41,945 over Octane's compiles both builds make, and
  153 to 125 over the asm.js micro-benchmarks, the V8 suite's and
  Octane's code 0.3 to 0.4% larger for the pointers found again. A
  frame state that held the pointer itself, re-tagged at the exit, is a
  change of representation, not of redundancy: it goes to stage 7b,
  with W8 (above).
- **For the stage's review:** RayTrace's testIntersection, stage 5's
  named case. With B1 its call of the two intersects inlines both, as V8
  without Maglev does, and the vector helpers in them go out of line:
  18% more allocations and RayTrace 10% slower steady (counted and timed
  with B1's commits). V8 turns the call away whole only because Maglev
  gave both targets code first; the whole-candidate gate (`polyFits`) is
  in place for when ours have code. Sphere.intersect's own compile is
  refused for host operations alone at its budget's end, while every
  callee it would inline is still warming (`jitRegCallsNatively`), where
  V8 compiles it. Two answers were timed at integration (Ryzen 5 3600,
  placements -k 4, steady state and first runs with steady state). A
  forward's settle recompiling only its plain native callers, in the
  stage: RayTrace -4.7% steady in the V8 suite, about -10 to -20% in
  Octane's, -13.4% and -13.5% with the first runs, its `-jitcompile 10`
  15.4 to 10.6 ms (23 compiles to 16); the totals -0.4% steady and -1.1%
  with the first runs on the V8 suite, +0.1% and -0.5% on Octane. A
  function of host operations compiled for the calls it would inline,
  held for this stage's review: RayTrace's steady loss gone (+0.2% in
  the V8 suite, -1.3% in Octane's; -3.9% and -1.6% with the first runs),
  but compiles grow (`-jitcompile 10`: Typescript 458.8 to 468.8 ms,
  Gameboy 92.2 to 94.5).
- **The compile's own cost, after the stage (D7):** what a compile
  allocates and walks for nothing, cut without changing any code it
  makes: a call's inlining answers kept on its candidate, the plan's
  only table by PC the loop nesting, of no pointer; a peeled callee's
  copy asking its property answers of its original; an operation's size
  estimate read from a table by opcode; planning reading a property
  answer where the frame keeps it; an exit's inlined frames written up
  the state's parents; and the values Optimize leaves numbered densely
  in their order (`compactValues`), so that the backend's tables and
  liveness' sets are as long as the values, a third to two thirds of
  the IDs made being gone by then. compilediff native (`-renumber` for
  the last) finds the same code in every compile of the five suites.
  TestJITCompileWork: the SSA build's bytes 0.80 to 0.93 of the stage's,
  the allocator's uses, liveness and intervals 0.30 to 0.83, Optimize's
  0.1 to 0.2% more (the ranks' table), no step count moved. On the
  Ryzen 5 3600 under Windows, Go 1.27.3, `-jitcompile 10`, two
  placements, best per side, ms a run of the program's compiles:

  | | stage 4 | after | change |
  |---|---:|---:|---:|
  | Typescript | 467.1 | 458.0 | -2.0% |
  | Gameboy | 101.7 | 97.4 | -4.2% |
  | Mandreel | 84.4 | 83.6 | -1.0% |
  | zlib | 75.5 | 72.6 | -3.8% |
  | PdfJS | 73.5 | 73.0 | -0.7% |
  | Box2D | 38.0 | 36.7 | -3.3% |
  | EarleyBoyer | 8.60 | 8.78 | +2.1% |
  | RegExp | 7.33 | 7.34 | 0.0% |
  | NavierStokes | 6.96 | 6.94 | -0.3% |
  | DeltaBlue | 2.14 | 2.09 | -2.3% |

  By phase: liveness 11 to 25% faster everywhere, the intervals 24 to
  45%, the saves 4 to 40%, the build 1 to 6% (EarleyBoyer's +3%, within
  its noise); optimization level (0 to +2%), the emitter level. No phase
  is a tenth slower but EarleyBoyer's hints, 0.06 to 0.07 ms, a step of
  the clock's rounding. This does not take back the stage's growth over
  stage 2 that D7 holds for review. The series these come from also
  gave the callee profitability test
  (TestJITCalleeCallingNativelyIsNotJudgedByItsCallsOfGo) a wait for
  every background compile; that change is left out: it no longer
  caught the bug the test was written for (with that fix reverted its
  background run passed, where it fails three times in five without the
  wait), and the failure it was to cure did not recur here under any
  load tried.

### Stage 5: the baseline tier

10 to 14 weeks, 12,000 to 18,000 lines, high risk. Depends on stages 1
and 2.

- **Builds:** first its design, in internal/jit/README.md's style; then
  the stencils and routines from nativegen for both architectures, the
  compiler, the pc map, the baseline's call and return variant on a frame
  record designed once for both tiers, which stage 6's call convention
  uses; deopts and host exits resuming in baseline code; OSR from the
  interpreter to the baseline; the budget and the flush counting baseline
  code; then, once the baseline passes its gate, V8's tier-up policy:
  `jitBudgetForFeedback`'s 940 made 8 x length, the baseline's entry
  point, as V8's feedback allocation starts Sparkplug, the delay bit, the
  back-off and the raise at a cache's change. Stage 4's interim rule, a
  callee its native caller calls often compiled at once
  (`jitRegCalledOften`), goes once this tier and stage 6's call of an
  interpreted or baseline callee have both landed, its callees then
  warming up on baseline code and called without Go, as V8's are. The
  estimate is wide for the exits' correctness at every pc Go
  returns to, and for generators.
- **Gain:** Typescript about 1,530 to 1,330 ms (1,220 to 1,450): the
  interpreted share's 150 to 230 ms recovered at 1.5 to 2x, and runs after
  deopts and exits continuing natively, which meets goal 2 with margin.
  ssr's first render at or below the interpreter's 35.5 ms, from 65;
  Octane's Box2D, PdfJS and RayTrace 6 to 22% faster on their first runs;
  the composite +0.5 to 1% (RegExp's 10% interpreted).
- **Compile time:** baseline compiles at 0.25 µs an instruction or less,
  about 15 to 25 ms over Typescript's warm functions; optimizing compiles
  unchanged unless D4's experiment raises the threshold.
- **Gate:** the baseline's compile speed against the kill gate of 0.5 µs
  -- *for the owner to confirm:* a register instruction's share of the
  baseline tier's time on the runtime's goroutine and its workers -- the
  compile, the batch's placing and the install -- over the first runs of
  Typescript, Box2D, PdfJS, RayTrace and FirstRender, with
  `-jit -jitbaselineonly`, on a Ryzen 5 3600, median of three at two
  padded placements; the code's bytes an instruction reported beside;
  `TestRegNativePlainSameWithJIT`; a differential test running every
  register operation in baseline code against the handlers, on both
  architectures; test262 with `-conformance.jit`, every function
  baseline-compiled at its first call; Typescript's, ssr's and Octane's
  first runs; the interpreter no slower. The baseline's code at least
  1.5x the interpreter's on those first runs before the tier-up policy
  switches on; then each of its parts -- 8 x length, the delay, the
  back-off, the raise -- timed against what was before it on the first
  runs and the suites, and kept only where it gains; with
  `jitRegCalledOften` removed, Box2D's callees called from native code
  (RemoveLeaf, ComputeTOI, ShouldCollide, AddPair) compiled by their own
  budget, their compile points and Go's calls of functions with no code
  from native code counted against the rule's (104 to 245 invocations,
  4,517 calls over 30 runs), and Box2D no slower than with the rule.
- **Takes up:** performance-plan.md's "The tier-up's budgets".
- **Evidence for the policy:** stage 2's lowering ahead held a compile in
  the background a quarter of its budget while its program was lowered,
  and so compiled later; retired, Typescript's compiles came at 0.926 of
  the invocations and its run went from ~1,541 to ~1,574 ms with the
  wait and without it (Ryzen 5 3600, in the background, 6 runs each):
  ~602 compiles a run to ~615, more deopts of method/unfed and
  read/poly. A later compile on more feedback paid on Typescript even
  waiting in the interpreter; the policy's delays are to be timed
  against that, and elsewhere, where waiting costs interpreter time.
- **A named case, RayTrace's testIntersection:** a callee's existing
  code's inlined bytes price it at its callers' compiles (stage 4's
  sizes, V8's total_size), and only a middle tier gives a callee code
  before its callers. V8 compiles RayTrace's leaves first and both
  intersects to Maglev (inlining 110 bytes each) before testIntersection's
  Turbofan compile, whose call shape.intersect(ray), 328+110 and 360+110,
  Finalize then turns away whole (908 x 1.2 > 920): testIntersection
  inlines its two Class.create wrappers and two initializers and calls
  the intersects' own code, which inlines the vector helpers. With
  `--no-maglev` V8's order is the same but for the middle tier: dot, the
  initializers, subtract, magnitude, normalize first, Sphere.intersect's
  Turbofan code 16th, testIntersection 21st, Plane.intersect 23rd; and
  its testIntersection inlines both intersects, its budget at 910/920,
  as ours does once Plane.intersect may be inlined (B1). Ours compiles
  testIntersection first and Plane.intersect second; the helpers, and
  Sphere.intersect at its first budget's end, are refused for host
  operations alone (`jitRegCallsNatively` false while every callee is
  still warming). Counted, Sphere.intersect compiled there inlines the
  same nine callees as V8's Turbofan code (355 bytes), and
  testIntersection's call is then turned away whole and inlines four
  callees, 97 bytes, as V8's. The gate: with the baseline tier,
  RayTrace's compile order and testIntersection's inlining counted
  against V8's `--trace-opt` and `--trace-turbo-inlining`, with Maglev
  and without.
- **Status:** built, as a template compiler rather than copy and patch
  (internal/jit/README.md, "The baseline tier"): stencils copied from the
  handlers cost up to 205 bytes an instruction and missed the kill gate's
  first measurement; templates that do less than the handlers -- the
  fast path of the kinds the feedback says, a miss into the handler for
  the rest -- compile at 0.3 to 0.45 us an instruction in 83 to 124 bytes.
  The tier's whole time on a first run, an instruction, on a Ryzen 5 3600
  (`-jit -jitbaselineonly`, four padded placements): Typescript 0.481
  us, Box2D 0.567, PdfJS 0.538, RayTrace 0.519, FirstRender 0.487 --
  three over the kill gate, a follow-up; an Apple M5 Max at GOMAXPROCS=1
  0.17 to 0.24.
  A compiler for each architecture, amd64's and arm64's, from one list
  of templates. Calls and returns are the code's own, by the owned
  handlers and the entry word (docs/calls.md, "Calls baseline code
  makes").
  - *The gate, split by the owner:* (i) the baseline beats the
    interpreter on every target's first run and its ten runs -- with
    background compiles, Typescript 7,172 to 6,309 ms over ten runs,
    Box2D 373 to 295, PdfJS 645 to 567: met; RayTrace (9.3 to 9.9 ms first
    run, 88.2 to 90.7 ten) and FirstRender (14.8 to 15.6, 123 to 125) are
    calls and returns, the handlers' in both, and wait for stage 6; (ii)
    the owned operations at 1.5x their handlers on register-code time,
    calls left out: Typescript 1.40x (1.54x with the interpreter's
    out-of-line paths counted on its side), Box2D 1.57x, PdfJS 1.34x,
    RayTrace 1.29x. The 1.5x over all register code moves to after stage
    6's call convention.
  - *The micro suite* (427 tests, baseline only against the
    interpreter): geomean 0.843, 225 tests 5% or more faster, 44 slower
    -- the call path's (call_mutual 1.5x, forwarders, literal sites),
    callbacks from built-ins, misses the handlers too exit to Go on (fresh
    prototypes, keyed string stores, for-in cursors), BigInt arithmetic
    by the handlers.
  - *Typed code:* given baseline code at its module's link; baseline
    only, zlib's first run 787 to 245 ms, Mandreel's 1,075 to 819. With the
    optimizing tier its link compile installs first, and typed code's
    tier-up stays the link.
  - *One code per function:* the code is the function's register
    code's, one per runtime, which every template of it runs, as
    Sparkplug's is its SharedFunctionInfo's (internal/jit/README.md, "One
    code for every template"). A program run again compiles nothing, and
    a program kept keeps its code until it ages. Diagnostic, on an AMD
    Ryzen Threadripper PRO 9985WX:
    - ProgramBundle with both tiers 8.5% faster at one thread and 7.6% at
      the default. The tier's cost there against the optimizing tier
      alone falls from +16.2% and +9.2% to +5.0% and +0.7%, and in the
      background to +1.0%.
    - EvalBundle, FirstRender and Typescript level.
    - Peak heap +8 MB at one thread for the kept code.
    - The micro rows level. Reading the global sites' epochs through the
      closure code at each site had cost global_read 16%; a block now
      finds them once.
  - *Where the batches compile:* in the background where the runtime
    compiles there (`jitBackgroundNow`, the optimizing tier's own test).
    The library's default, `SetJITBackgroundAuto` (WithJITBackground
    unset), does that wherever GOMAXPROCS is more than 1; v8bench's
    figures without `-jitbackground` were taken compiling on the spot.
    The budget stays 8 runs of the function's length: at 16, 32 and 64,
    EvalBundle was up to 25% slower at one thread. The budget is a
    word of the template's own (`blLeft`), armed so that the add that
    spends it overflows: the feedback dispatcher's returns and calls in
    tail position add the run's work, its back edges their distances,
    and the Go table's returns and `regTickTail` the same. The add that
    overflows notes the template in the runtime's ring (`blDue`, 32
    templates; a template a full ring turns away comes due again a
    little later), and Go asks for its code at its next stop
    (`blDrain`): an interrupt poll, a check of the optimizing tier's, a
    return to the host. With the tier alone the interrupt budget is cut
    so that the next poll comes at once, and a call in tail position,
    which has no ring of its own to write, sends the function's next
    call to Go. So the tier arms no check of the optimizing tier's and
    sends no call through Go beside it: that tier's warm-up and budget
    are as without it. A check the baseline's budget had armed in that
    tier's place had ended its warm-up early, and EvalBundle compiled
    4,600 optimizing tier functions with the tier against 4,400 without.
    Both tiers against the optimizing tier alone, diagnostic, on an AMD
    Ryzen Threadripper PRO 9985WX:

    | Workload | On the spot, 1 thread | On the spot, default | Background |
    |---|---|---|---|
    | EvalBundle | +4.0% | +4.8% | +3.0% |
    | ProgramBundle | +4.3% | +0.5% | +2.1% |
    | FirstRender | | +1.7% | |
    | Typescript first+steady | | +0.9% | +1.0% |
  - *The tier-up policy, timed:* baseline code beside the optimizing
    tier at 8 x length: mixed (Box2D and PdfJS gain, Typescript, RayTrace
    and FirstRender lose a little), not the default. Now: its sites feed
    the optimizing tier as the handlers' do (Typescript's optimizing
    compiles and deoptimizations those of the optimizing tier alone, 561
    and 200 against 560 and 201, from 680 and 324), its budget 8 runs
    counted beside the optimizing tier's, its code bounded apart (a
    quarter of the JIT's budget: Typescript's evictions of optimized code
    in one Octane process 0, from 1,725). Both tiers against the
    optimizing tier alone, on a Ryzen 5 3600 at two padded placements:
    the V8 suite's composite level (9,488 against main's 9,490); the
    heavy suites level steady, Octane's first runs 1.0 to 1.7% slower;
    v8bench's fresh workloads -- code kept on a runtime 2 to 7% faster,
    but bundles run anew 30% (ProgramBundle) and 9% (EvalBundle) slower
    compiling on the spot and at one thread, where each function the
    bundle runs a few times is given baseline code on the goroutine;
    Typescript's first+steady 2.2% slower compiling in the background,
    3.2 to 4.5% on the spot. So the tier stayed opt-in until its first
    landing (below); its compile's cost on the goroutine, and whether a
    function a bundle runs a handful of times should earn baseline code
    at all, are still its first follow-ups. D4's 2x and 4x
    thresholds worse on every target but PdfJS, 400 stays; the back-off
    (a deopt doubling the next budget) 4 to 9% worse, dropped; the raise
    mixed, 500 stays; the delay bit not tried, no count of a compiled
    code's runs telling young code.
  - *Correctness:* test262 with every function given baseline code at its
    first run: 100,277 passed, 0 failed; the micro suite against the
    interpreter under a stress that makes every owned instruction a miss
    and with both tiers under the JIT's stress; arm64 under qemu.
  - *Carried to stage 6:* from stage 4's follow-ups, the judgment of a
    stretch entered from the interpreter, which prices the crossing; the
    callbacks' and generators' first rounds; `upvalue_sum`'s reloaded
    cell. And RayTrace's and FirstRender's rows of (i).
  - *The first landing:* the tier is on wherever the JIT is, by the
    owner's decision on the figures above; `WithJITBaseline(false)`,
    `qjs --no-baseline` and v8bench's `-jitnobaseline` run the optimizing
    tier alone, which is what every figure above with the optimizing tier
    alone measured. Landed with it, from stage 6: the optimizing tier's
    calls by the handlers (`jitIn`), the comparisons Go makes whole by a
    routine of their own and the reoptimization of an inlined callee that
    leaves at every call (stage 6's status).
  - *Against the projection,* this landing's head on a Ryzen 5 3600,
    both tiers against the optimizing tier alone where not said:

    | | Projected | Measured |
    |---|---|---|
    | Compile, an instruction | 0.25 us or less | 0.46 us (Typescript's first run, 514 compiles of 33,436 instructions); Box2D 0.58, PdfJS 0.54, RayTrace 0.75, FirstRender 0.84, DeltaBlue 0.74 |
    | Typescript | 1,530 to 1,330 ms, both tiers | against main: steady +0.1 to 2.0%, first run and steady +3.5% on the spot, +2.1% in the background, +3.5% at one thread |
    | ssr's first render | at or below the interpreter's 35.5 ms, from 65 | -0.3% (default), 0.0% (background), +0.4% (one thread); against main -2.3% steady, -1.6% first run; the interpreter's 28.3 ms steady and 33.8 ms first run against the JIT's 44.1 and 55.9 ms, at main and here |
    | Box2D, PdfJS, RayTrace first runs | 6 to 22% faster | first run and steady, both tiers against main: Box2D -5.6%, PdfJS -0.4%, RayTrace -1.2% |
    | The V8 suite's composite | +0.5 to 1% | against main, 4 placements of 3 rounds: both tiers 9,558 to 9,687 (+1.3%), the optimizing tier alone 9,627 to 9,683 (+0.6%), the interpreter 3,095 to 3,175 (+2.6%) |

    The projection counted the interpreted share recovered at 1.5 to 2x
    and runs after deopts and exits continuing natively; the owned
    operations reached 1.29 to 1.57x their handlers (the gate's (ii)
    above), with the calls still the handlers'.
  - *Open, landed as a listed cost:* compile speed on large functions and
    on first runs. Octane's Mandreel, whose functions are long, compiles
    its 114 templates' 26,757 instructions at 0.6 us an instruction, past
    the kill gate's 0.5, 16 ms on the runtime's goroutine of its first
    run: its first run and steady, both tiers, 6.1% slower than before
    this landing, against 1.5% faster with the optimizing tier alone --
    the tier's 7.7%. The V8 suite's DeltaBlue compiles its templates in
    its first run, on the runtime's goroutine where compiles are on the
    spot: its first run, both tiers, 23.6% (the V8 suite) to 26.4%
    (Octane) slower than before this landing, 25 to 27% at one thread;
    and 2.4 to 9.4% slower, across runs, where they go to the background.
    Follow-ups of the tier.

    *Measured again* at `8c1b756bc` (2026-12-10, a Ryzen 5 3600,
    `-jit -jitbaselineonly -jitreport`, Mandreel's first run, four
    padded placements pinned to one core): 131 templates of 37,352
    instructions in 36 to 39 ms on the runtime's goroutine, 0.97 to
    1.03 us an instruction (the compile 0.91 to 0.95 of it), 215 bytes
    of code an instruction -- the cost is still open, and the
    optimizing tier's compile-time work since (its saves, scratch and
    known reads, the allocator's) has not reached it; `1818aa37a` and
    `e8995b576` measure the same. The V8 suite's DeltaBlue first run,
    on the spot (`-mode fixed -n 1`, three runs each): 9.7 to 10.2 ms
    with both tiers, 8.5 to 9.3 with the optimizing tier alone, 4.5
    to 4.6 interpreted -- the baseline tier about 12% over the
    optimizing tier alone, and the JIT about twice the interpreter on
    this first run. Measured the same way along the tier's history:
    0.55 to 0.57 us an instruction at `93d6cd6d2` (the tier's compile),
    0.60 to 0.61 at `d957d1dcc`, then 1.05 to 1.09 at `de4b2d8e7`
    (baseline code its function's, shared by templates: the compile step
    0.58 to 1.02 us an instruction while the code fell from 173 to 131
    bytes an instruction), 1.02 at `3ac94be03`, and 0.94 to 1.00 after
    the stamped templates of `bb89ae72a`, whose 24 to 26% was measured
    on compiles repeated warm (`QJS_BLREPEAT`). The compile step's
    doubling at `de4b2d8e7` is the cost to profile and remove.

    *The compile's own work cut* (internal/jit/README.md, "The baseline
    tier's compile" and "Stamps"): stamps for the templates that were
    still emitted call by call -- shared code's global reads and writes,
    owned calls, a value's truth, a constant's load, an element's write,
    a typed array's element, an equality of two registers -- fused
    encoders for the short sequences, a jump to a label behind written at
    once, the cache's masks and its write-back descriptor kept as it
    changes, an entry's loader a chain of one load a step, labels
    numbered from the pc, smaller cold items and stubs, a block's epochs
    let go of past its last global site, and a batch compiled on one
    compiler with a compile past its reservation kept rather than made
    again. Mandreel's first run, `-jit -jitbaselineonly`, on a Ryzen 5
    3600: Mandreel 0.976 to 0.414 us an instruction (215.3 to 188.3
    bytes an instruction), Typescript 0.412 to 0.356, PdfJS 0.590 to
    0.497, one core, five runs, medians: under the kill gate of 0.5,
    above the goal of 0.25.
    Diagnostic, on an AMD Ryzen 9 9950X3D2 at one core: Mandreel 0.482
    to 0.205 us an instruction (215.8 to 188.8 bytes), Typescript 0.204
    to 0.179, PdfJS 0.321 to 0.267; the optimizing tier's compile level.
    What is left of a warm compile of Mandreel's (`QJS_BLREPEAT`, amd64):
    the instructions' templates half of it (element writes 11%, element
    reads 9%, global reads 9%, arithmetic 7%), the cold code 22%, the
    entries 9%, the stubs 8%, the cold items' appends 7%, labels bound
    5%, the assembler's finish 5% and the entries' loaders 5%.

### Stage 6: the call path

6 to 8 weeks, 6,000 to 8,000 lines, medium risk. Depends on stage 5's
frame record.

- **Builds:** the routines, reused from the baseline, for the optimizing
  tier; the stubs' ABIInternal form; native calls of baseline and
  interpreted callees, callees on a budget of their own, the native
  generic construction and calls of typed leaves; W4, the call
  convention. The call of an interpreted or baseline callee by the
  ordinary convention, no call of Go, is one of the two gaps stage 4's
  interim `jitRegCalledOften` covers (stage 4's status); with stage 5's
  tier, it lets the rule go.
- **Gain:** the composite +2 / +5 / +8%, the middle level's +1 to 5%
  (*estimate*: Go's work and the crossing are 1 to 14% of the suites) and
  W4's +1.3 / +2.0 / +2.9%; Typescript -3 to 5%.
- **Compile time:** emit and encode -10 to 20% as cold code becomes
  routine jumps; W4 emit -1 to 3%.
- **Gate:** Are We Fast Yet no slower with callees on their own budgets
  (it was 15% slower); `TestRegNativeCallHConvention`; the marking rule's
  tests for every routine that stores.
- **Takes up:** performance-plan.md's "A construction Go makes from native
  code" and the fixed registers for `abi.GoStub`'s operands, under "Calls
  of Go".
- **Status:** started, from the baseline tier's frame record and owned
  calls (stage 5). Landed: the optimizing tier's driver made resumable,
  a stretch at a time (`jitDriveStep`), for one native run of every tier;
  exceptional completion: every continuation a frame record names has
  its second address 16 bytes before it, a jump to its handler search,
  where Go has a throw its callee ended with meet the caller
  (docs/calls.md, "Throws") -- the handlers' and the baseline's
  continuations now, the optimizing tier's with its native calls of
  interpreted and baseline callees. What it measured, against the base on a Ryzen
  5 3600 at two placements: the call, try and callback micro rows level,
  in the interpreter and with baseline code; a throw caught one frame up
  +7% (220 to 236 ns) and four frames up +6% (424 to 449), the price of
  the handler search run from the continuation rather than by Go, whose
  frames with no handler Go still drops itself. Then the bridge: the
  interpreter's handlers enter a callee's optimized code by its call
  entry with no call of Go, each of Go's per-call policies a flag its
  event sets, the slow judgment Go's first and then a sample of one
  call in 129 (docs/calls.md, "The bridge" and "Judging code the bridge enters"). Measured on a
  Ryzen 5 3600 at two placements: the call and callback rows with the
  JIT geomean 0.991 (array_forEach_this +10.1%, its JIT work the same),
  the interpreter's 1.004; Typescript -4.6% first run and -1.5% over
  ten, Box2D and PdfJS level, RayTrace and FirstRender +0.5 to +6.2%
  over ten -- short of the stage's projected gain, which needs the
  baseline tier's calls of optimized code and the optimizing tier's
  frames on the value stack too.
  Then, with the baseline tier's first landing: optimized code calls a
  callee it does not compile by the handlers, from native code, its level
  given a native context the handlers run on (`jitIn`; docs/calls.md,
  "Optimized code's calls by the handlers"), from inlined frames and
  native callees' levels too, a site's targets learned there; a callee its
  native callers call often judged by their sites' call frequency, V8's
  form (`jitRegCalledOften`), its own budget counted until then; a
  branch's comparison that may run script through a routine of its own
  (below); and an inlined callee that leaves at every call compiled for
  again at once, the compile's refusal invalidating the code. What that
  leaves to Go, and what it costs, in Typescript and relational_objects:
  "One loop" and "A comparison that runs script from optimized code",
  below.
  - *Landed as listed costs,* on a Ryzen 5 3600 at every placement:
    carried_exit_loops with the JIT, +4.6%, the frame records' slot
    bound (`abi.MaxRecords`) raised to 320 letting a large function
    inline more than its size budget would (the follow-ups, below); and
    args_read in the interpreter, +7.4%, a cost of the frame records for
    a callee that keeps its arguments: its call writes the record's two
    words in the value stack, tests at its entry whether its arguments
    are kept, puts them on the argument stack out of line (`keepArgs`, a
    jump there and back), and writes its whole Go frame, as before the
    records, with none of a lazy frame's saving; Are We Fast Yet's Json
    in the interpreter, 3.3 to 3.9% slower, with 1 to 4% more
    instructions retired, the same work of the call path; and Octane's
    Typescript, whose compiles the call-frequency rule
    (`jitRegCalledOften`) makes 11% more of -- 613 against 551 a run,
    620 with the optimizing tier alone -- each compile's phases level
    with the base's: 36 to 52 ms more compile work a run, and 1 to 4%
    more run time, as the compiles are made on the spot or in the
    background.
  - *Planned:* the optimizing tier's levels on the value stack beside
    the records, rather than in the array of contexts, which removes the
    context limit and the bridge's fallback for want of a context (4
    calls over every suite). (The bridge's re-judgment and the entry
    word, planned here too, landed with stage 6: below.) What it would
    save of a call, measured: the handlers' entry of a one-line callee's
    optimized code by the bridge costs some 8 ns more than the callee's
    baseline code entered by its entry word (closure_tiny_call from
    baseline code, 150 against 134 ns a turn of two calls, on a
    Threadripper at one placement) -- about 165 instructions on the
    bridge's path (amd64) that baseline code's entry has none of: the
    check (some 48, after its entry word), the bridge's entry of the
    level (some 45: the context taken, the level's state, its bounds),
    the code's call entry (some 25), which makes again in the context's
    terms the frame the handlers' call made, and the adapter and the
    pop (some 45). The check's realm and the bounds kept for a level and
    a frame depth cut some 20 of them with stage 6; the rest is the
    context a level is, which a level on the value stack would not
    need.
  - *Landed:* the optimizing tier's levels on the value stack. Every
    level of a run runs in the run's one context; a level's words are
    in its frame -- its header (closure, upvalues, depth word, a derived
    constructor's this, instance, new.target and function), its spill
    slots, keep cells and argument area, its register snapshot past its
    end while it calls Go -- and its frame record names its caller's
    level by the call marker before the continuation (docs/calls.md, "The
    frame record"). Go reads a native level from those words where it
    needs it -- an exit, a throw, a stack trace, the frames it makes
    lazily, a call of Go a native callee makes -- and makes a view of a
    level, a context past the run's, only where the records do not reach
    it: a generator's resumption, a call made from an inlined frame. A
    recursion 10,000 deep runs in the four contexts a runtime makes at
    first, where the views had grown them to the frames' limit, 12,002.
    The accepted price, against the base, measured: Zen 2 (a Ryzen 5
    3600, every placement), the server-side React render 4 to 5% and
    Typescript about 4% slower; Zen 5 1 to 3%; the micro rows within the
    bar (none 3% slower at every placement, method_call 9 to 11%
    faster). Peak memory 15% lower on Typescript (the views' contexts
    gone). By hardware counts on Zen 5 (the React render, 40 renders):
    about 90% of the 6% more instructions retired are in native code --
    the frame records, the header's and the call-of-Go routine's stores
    -- and cost almost no time, the instructions per cycle rising; the
    time left is Go's work at a call of Go from a native callee: finding
    the level at the top from its records (its code by id, its window,
    header and depth word, its caller by the record's call marker),
    pushing and pinning its frame for the call, and the call's dispatch,
    about 0.4G cycles over the 40 renders.
  - *Tried and dropped:* the caller's code id in each frame record, so
    that the walk reads no call marker from code memory: a record has no
    free word -- its first slot's pointer word is the caller's closure,
    which the handlers read at every return and which the handlers' own
    calls into optimized code write before they enter by the same call
    entry, and its call word is the operands' first, read at every
    native return and not derivable from the window for code that keeps
    its arguments -- so it needs a third slot or a frame layout change,
    for at most the walk's share, some 0.7K of the call path's samples.
    And a memo of the level's derivation, one entry per context index
    keyed by the exact frame words: it removed the walk (99.5% of calls
    of Go answered on the React render) and moved neither the render's
    time nor its retired instructions beyond noise -- the walk was a
    small part of the call path.
  - *Tuned with it:* the landing's later commits take back what the
    model had cost and more. A call of Go from a native callee reads
    its level in place, from its records, with no view and no
    allocation, and finds its description in the context; a callee of
    no parameters is given its arguments in place; a spill slot's
    pointer word is cleared where it is stored rather than at each
    entry; calls in tail position deep in the stack of leaves,
    Function.prototype.call and generic targets are made natively; a
    callee learned that way is asked for its compile only while it has
    no code. Measured against the base on Zen 2 (a Ryzen 5 3600, every
    placement), with the JIT: the V8 suite 2.2%, Octane 3.7%, Are We
    Fast Yet 1.7%, the server-side render 6.2% and Web Tooling 9.1%
    faster (3.0% with its compiles in the background); without it,
    level; the micro-benchmarks' geometric mean 0.994, then 0.985 with
    the last two commits' stores, int32 operations, typed loops and
    pool takes.
  - *Follow-ups:* a frame of a native level kept standing across its
    consecutive calls of Go, which needs a test of when native code has
    left the level; the argument area copied only past the parameter
    registers where the code does not write them; the deep tail calls
    Go still makes (65.5k in a run of Web Tooling's typescript, where
    the base made 112.6k) made natively, which asking each callee's
    compile only once does not do: a callee compiled too early is then
    never compiled again; the learning order that leaves a
    few of Web Tooling's functions judged slow once more than the base
    (Babel's reassign, TypeScript's isExpressionKind) and calls of Go in
    Babel's scope crawl; a record of inline refusals (done, 470d82a1c:
    `-jitreport`'s "inline refusals", internal/jit/README.md's "What is
    refused, reported"); esprima's slow-judged state (not met at
    `d864f05cb`: twelve processes of five runs each retired 42.3 to 44.5
    billion instructions on a Threadripper PRO 9985WX, none in a slow
    mode; the slow mode was the base's, at some of its placements); two
    micro-benchmarks about 6% slower than the base's at every placement
    on Zen 2 (a Ryzen 5 3600, with the JIT), `array_slice` and
    `loop_int32`, the second by its budget poll, whose store to the
    stack is forwarded to the next turn's load (since done: the budget
    kept in a register, item 8 of "What is left after the one loop");
    Web Tooling's chai about 7% slower with the JIT and source-map
    about 4% on the spot, steady by F3's work at each call of Go a native callee makes (the records'
    walk and the code word it reads); and `TestJITCharCodeStub`, whose
    check counted every kind of Go stub's calls (jitState's `goStub`)
    rather than charCodeAt's, so that it would pass with the stub gone
    while another stub runs (done, db90d3225: it counts charCodeAt's
    stub's calls alone).
  - *Done since:* a native call's records decided once, after the
    saves and the keep cells (mir's `decideRecords`), in slots of their
    own past the keep cells -- the ref records' first, then the
    number-only records' -- which the emitter takes as decided, where
    the saves' loop had sized each call's records to take its free
    slots and the emitter had decided them again: the records' work
    1.02% to 0.58% of a Typescript compile in a profile (Threadripper
    PRO 9985WX). The descriptions' walk is a phase of its own
    (`records`), out of emit's. On the Ryzen 5 3600 (`-jitcompile 10`,
    six alternated rounds, medians), saves, records and emit together
    84.9 to 82.2 ms a run of Typescript's (-3.2%), a compile level
    within the rounds' noise (Typescript 462.5 to 458.2 ms, Mandreel
    79.3 to 77.0, zlib 68.1 to 67.6, PdfJS 57.9 to 56.5, Gameboy 89.8
    to 90.6), no phase a tenth slower. A frame whose calls write records
    keeps their slots whether or not a save slot was free. The calls'
    descriptions share their nodes as the exits' do where a state has
    more than `abi.MaxRecords` slots (`ExitFrame`'s `CallTree`); a
    shorter state's records are its call's own. And the allocator's linear scan in a function of its own
    (mir's `scan`), its state in the core rather than on allocate's
    frame, which was past 8 KB: three of its stack slots 4,096 bytes
    apart had aliased on Zen 5, the scan phase 21% to 55% longer in one
    build and nothing in the next. The scan's frame is 3.3 KB on amd64
    and 3.1 KB on arm64 (`TestScanFrame` holds it under 4 KB),
    allocate's 5.5 KB; the code made is the same.
  A further step, separable on today's
  generic call: a call site that learned no target compiled as the
  generic call through the callee's link (calls and method calls;
  constructions with the native generic construction), Go called only
  where the link has no code. Then no caller need be compiled again only
  to call a callee it has learned, as in V8, where new code comes from a
  deopt or the function's own budget: without those recompiles stage 4's
  tip makes 34% fewer compiles (11,763 to 7,819 over the five suites),
  but its target-less sites then make millions of calls of Go to
  functions with code (Richards 6.6 million method calls, Havlak 1.2
  million, Json 277 thousand super calls), where with them they make
  few (Octane 505, Are We Fast Yet 74). The same design replaces the
  learned recompile's budget, which counts a native callee's own
  invocations not at all (Are We Fast Yet's Storage: 247 constructions
  made by Go before its learned compile, against 107 while the callee
  was judged slow).

#### One loop

The call path's next step. Its first part has landed: the native Call
(docs/calls.md, "The native Call"), by which a builtin optimized code runs
calls script as a frame pushed on the native frame stack, past the
level's, into whatever code the callee has -- its register code by the
handlers, its optimized code by the bridge, or in place where Go would
decline that code -- never through Go's entry of a function; the
comparison that runs script from optimized code is its first user
(below). The rest is planned, its own item: what a comparison needed of
it, it has. Scope:

- `nativeDrive` becomes the only loop. An optimized level is a frame of
  the native frame stack: a state of its own, its context and its
  driver's state (`jitDrive`). `enterSSA` enters it where the top frame
  is one, and `jitDriveStep` takes its exits from the loop.
- `jitRegEnter`, called inside a native run, pushes such a frame and
  returns to the loop. From Go outside a run (a callback, a host's
  call) it starts one.
- An optimized level's interpreted callee goes on the same stack, its
  return resuming the level. The handlers' calls of a callee with code
  push the optimized frame rather than nesting a run.
- What it touches: the driver's three functions and their callers
  (`jitRegEnter`, `jitRegUnwind`, `jitRegFinishLevel`, `regFinishCall`),
  `nativeDrive`, `nativeEnd` and `nativeTop`, and the frame bookkeeping
  between them. That is the interpreter's hot code, held by the layout
  lock and timed at every placement, and the baseline tier's driver
  meets it.
- What it removes:
  - each run's attach of a native context for the handlers' calls
    (`jitIn`);
  - the limit that lets a kept native context be rebound natively only
    to a later run of the same code. In Typescript, 39,000 of the
    handlers' calls are still left to Go to attach a level of other
    code, and 39,000 more find their native context bound to other code;
  - the calling level's frame that a call of Go from a native callee
    pushes, pins and pops whenever it may run script.
- What stage 5/6's first landing shows of these limits, against stage
  4's tip, in Typescript:
  - `IfStatement.prototype.emit` (typescript-compiler.js:2494) is
    newly judged slow. It ran 846 times natively at stage 4's tip, with
    no call of Go.
    - Its method call at register pc 32 calls a callee that the call
      frequency rule (`jitRegCalledOften`) no longer compiles for its
      callers, so the handlers make that call (`jitIn`).
    - Where `emit` runs as a native callee, its level's native context
      is mostly bound to other code. 120 of its 159 calls of Go are such
      misses ("missed: code"), 7 more miss on another stale field, and
      the rest are left to Go for other reasons.
    - Counted as stretches, those calls judged `emit` slow after 2
      entries.
    - With one loop the call is the handlers' with no native context to
      attach, and `emit` makes none.
  - `StringHashTable.prototype.lookup` (typescript-compiler.js:569) is
    newly judged slow with no call of Go: 64 entries doing 506 units of
    work, under the stretches' minimum. It is entered by Go from callers
    that the frequency rule now leaves interpreted, in stretches too
    short to pay.
    - What it runs is nearly the same: 354 native and 3,072 not entered
      at stage 4's tip, against 384 and 3,249.
    - One loop makes such an entry a frame push, not Go's entry, whose
      cost that minimum stands for, so one loop sets the judgment again.
  - With the baseline tier on, two more are newly judged slow.
    - `VarDecl.prototype.emit` (typescript-compiler.js:1796) is judged
      as `IfStatement`'s `emit` is. It forwards to the emitter's
      `emitJavascriptVarDecl`, a call the handlers make (`jitIn`) where
      `emit` runs as `emitJavascript`'s native callee, whose level's
      native context is mostly bound to other code: of its 1,161 calls
      of Go, 775 miss on the code, 203 on the locals and 167 on the run.
      Stage 4's tip made 1,052, each a run's attach, but Go entered it 5
      times, all before the first 64 of them, and never judged it. Here
      Go's second entry came after 748, and counted as stretches against
      its entries' 12 units of work, they judged it slow. It runs
      natively more than before, 2,857 times against 2,485, its native
      callers calling it still. With one loop its call has no native
      context to attach or miss.
    - `Type.prototype.mergeOrdered` (typescript-compiler.js:22122) is
      judged slow at both, by its first 64 entries: Go's, from
      `TypeChecker.prototype.findBestCommonType` (17440) running without
      code, 567 units of work where 64 stretches must do 1,280. Stage 4's
      tip retried it as its run ended, the 1,024 calls Go made without
      entering it just spent; here they were spent sooner, and the 64
      entries after the retry, 576 units, judged it slow again: 1,407
      calls without an entry against 1,024. `findBestCommonType`'s code
      called it 129 times, against 527. That code is placed at its 509th
      invocation rather than its 472nd and recompiled for what it learned
      twice rather than seven times, the last code invalidated after 7
      invocations' work either way, at a call of a target it was not
      compiled for (`getLength`). Its first 8 entries at stage 4's tip did
      49,500 units, 35,000 of them in one long call from
      `typeCheckArrayLit`; here its 4 entries did 186, the long call
      running without code. What judges `mergeOrdered` is `lookup`'s case, Go's entries
      from callers running without code, which one loop makes frame
      pushes.
- What it does not remove: the frames of inlined callees, which Go makes
  from the exit state (`jitRegCallFrames`), a slot reserved for each. A
  walker that read the deoptimization data, as V8's stack walk reads an
  optimized frame's, would need none.

Landed since, in steps, each timed on a Ryzen 5 3600 at four placements
against its base (steady run, then first run):

- *A level the bridge enters is a frame of the loop.* The native loop
  drives such a level a stretch at a time (`nativeLevelGoOn`,
  `nativeJITExit`, its code entered by `jitLevelEnter`): Go's taking it
  over is no entry of Go's and runs no driver of its own. A census of
  Go's crossings by origin came with it (`JITGoEntries`,
  `JITBridgeTakes`, `JITLoopRunsBy`, `-jitreport`). Projected for the
  take-overs: Typescript's first run -1.5 to -3%. Measured: the
  micro-benchmarks' geomean 1.000; Octane +0.2% and +0.1% with its
  compiles on the spot, +1.3% and -0.2% in the background; Typescript's
  first run's cost of the take-overs gone; the compile gate -2.0%.
- *Every level's calls by the handlers are made on its loop's native
  context.* Baseline code's calls through call, its constructions and
  its calls of callees that keep their arguments enter optimized code by
  the bridge; a run Go enters whose code makes a call the handlers serve
  is the base frame of a loop of its own (`jitRegRunLoop`); and `jitIn`
  pushes its callee on the native context of the loop that runs the
  level (`jitState`'s `inNC`, which every context names through its
  `Region`), so that no level is given a native context and none goes
  stale. The attaches, the native rebinding (`jitRebind`), the stale
  context's checks and `jitInRegion`'s nested loop went: Typescript's
  attaches and stale misses, about 43,000 calls of Go a run, are none.
  Projected for them: Typescript's first run -2 to -5%, the stage's
  whole -4 to -9%, its steady run about half. Measured: the
  micro-benchmarks' geomean 1.001, none 3% slower at every placement
  (relational_objects +4.8% at three of four: the comparison's call
  state, in the level's `In` words, one dependent load further); Octane
  -3.0% and -2.9% on the spot (Typescript -5.5% and -6.2%), -2.8% and
  -2.7% in the background (Typescript -5.0% and -6.0%); the V8 suite
  +0.0% and +0.9%, Are We Fast Yet +0.3% and -1.2%, ssr +0.7% and +0.4%;
  the compile gate level, each phase within 3%.
- *A level the bridge entered calls by the handlers on the loop that
  entered it*, its Go frame made only where Go reads one. In
  Typescript's run on the spot the handlers make 85,724 calls for
  optimized code against 71,823, the levels taken over at a call of Go
  are 180,539 against 194,813, and the calls left to Go as a bridged
  level's 29,327 against 42,854: those left are a native callee's of a
  level the bridge entered. Measured: the micro-benchmarks' geomean
  1.000, none 3% slower at every placement; Octane -1.3% and -0.1% on
  the spot (Typescript -3.1% and -0.0%), +0.4% and -0.3% in the
  background (Typescript -0.0% and -0.4%); the V8 suite +0.2% and
  +0.3%, Are We Fast Yet -0.2% and -0.3%, ssr +0.2% and -0.2%; the
  compile gate level. Typescript's first run gains little: a forwarder
  its levels call (`parseComments`) is now called by the handlers and
  judged slow at the bridge's entries, which count a crossing against a
  forwarder's little work, the judgment the entry word changes.

- *The levels Go unwinds are frames of the loop.* Where a native
  callee's level leaves native code in a stretch a native loop runs, each
  level between the run's and it becomes a frame of that loop, its record's
  continuation the `levelBack` routine, finished and resumed as the loop's
  frames end (`jitUnwindBegin`, `jitLevelEnded`), where each had been a
  native loop of its own nested in Go's recursion (`jitRegRunLoopAt`; in
  Typescript about 250 a run). Every suite's finished and resumed levels
  now run as the loop's frames, none as a loop of its own. Measured, a
  step for the design's sake rather than for time: the micro-benchmarks'
  geomean 1.000, none 3% slower at every placement; Octane -0.2% and
  +0.1% on the spot, -0.6% and +0.4% in the background; the V8 suite
  -0.2% and +1.0%, Are We Fast Yet +0.0% and -0.0%, ssr +0.5% and
  -0.9%; the compile gate level.
- *The bridge's entries are judged by nothing.* They cost no round trip
  through Go: the bridge enters code at every call its check lets it,
  from its link on, where it had left Go each window of judgment begun
  afresh -- a function's first, a compile's, a retry's -- and one call in
  129 after it, each a Go entry judged as any. What a level the bridge
  entered makes Go do judges it: the call of Go or the exit Go takes it
  over at, a stretch, its entry not (`judgedStretches`), and every one
  after. A forwarder Typescript's levels call (`parseComments`), judged
  slow by the samples' crossings against its little work, is judged so
  no more. Its closures a caller makes anew are learned by their code at
  every site of the caller at once (`jitLearnedByCodeAll`), as a caller
  entered natively from its first calls had learned them a site at a
  time, each a compile again. Measured: the micro-benchmarks' geomean
  0.999, none 3% slower at every placement; Octane -1.3% and -0.5% on
  the spot (Typescript -2.3% and -1.2%), -1.0% and -0.4% in the
  background (Typescript -1.7% and -1.3%); the V8 suite -0.1% and -1.5%,
  Are We Fast Yet -0.4% and -0.2%, ssr -0.5% and -1.0%; the compile gate
  level but Typescript's compiles, 72 ms to 62.
- *The entry word for optimized code.* The bridge's check reads the
  code's entry word (`jitRegEntry.bridgeWord`), set by each event that
  changes whether the bridge may enter the code -- its install and link,
  given as the code is installed, an invalidation, a park and an unpark,
  a flush, a slow judgment and its retry, a compile due again, a callee
  left to Go -- in place of the code's state, asked at every call; the
  runtime's state, which no event of one code's owns, it asks still.
  Every kind of call the bridge makes reads it: calls, calls through
  `Function.prototype.call`, constructions and callees that keep their
  arguments. A leaf is given no link, its calls the handlers' in place.
  With it, the bridge's check asks a script function's scope by its
  realm, and its entry makes the contexts' bounds only where the level
  or the frame depth changed. Measured, the three together: the
  micro-benchmarks' geomean 0.999, none 3% slower at every placement;
  Octane -0.2% and +0.1% on the spot, -0.2% and -0.4% in the background;
  the V8 suite -0.1% and +0.4%, Are We Fast Yet +0.8% and -0.4%, ssr
  +0.0% and -0.5%; the compile gate level. On the micro-benchmark of a
  one-line closure called from code the optimizing tier does not run
  (closure_tiny_call), 156 ns a turn to 130 from interpreted code, and
  150 level from baseline code, on a Threadripper at one placement, a
  direction only.

Not landed yet: the levels Go unwinds in a stretch Go's own loop runs,
still a loop of their own each.

Follow-ups, each separable:

- **Call feedback from the callee's interpreter caches**, **an inlined
  polymorphic call's miss as a generic call** and **learned targets
  shared across a call site's copies**: landed together, as the open
  items' item 7 (below). A call site's handlers -- the interpreter's call
  misses and `jitIn`'s calls of Go -- keep what they meet in a slot of
  the site's template that every compile reads (`closureCode`'s
  `jitCallFB`), up to four functions, generic and megamorphic marks; a
  call of several whose functions are all inlined makes its miss a call
  with no known target once its feedback is generic, and a call of
  several of which some are inlined calls only the others past the
  checks; and each copy of a site points to the site's one table of what
  Go has learned for `jitIn` (`abi.GoCallState`'s `JITInSeen`), where it
  had four words of its own. internal/jit/README.md ("Calls of several
  functions", "Call feedback") is the design.
- **A call from an inlined frame to a known target with no code.**
  Typescript's AstWalker's `walk`, inlined in `walkListChildren`, calls
  its `this.pre` callback through a call that is not a frame call: the
  call made from an inlined frame (ssa's `frameCall`, which Go makes with
  the frames it builds) is compiled only for a target with code, and a
  learned target compiled later is reached through an exit. It would be
  a call of Go from the inlined frame in that case too.
- **One code called from two realms in turn.** The bridge's check asks a
  callee's scope by the realm the contexts share; a script whose code is
  called alternately from two realms finds the other realm's at each
  call, and Go shares the contexts again each time. Keeping the realm a
  context was shared for per level, or a context per realm, would let
  both enter natively.
- **Functions the bridge's judgment now finds slow.** With the bridge
  entering code from its link on and a level judged by its own calls of
  Go and exits, a few functions are judged slow that were not:
  Typescript's `Token` and `ValueLocation` and Are We Fast Yet Havlak's
  `UnionFindNode`, each by the calls of Go it makes from its own code
  (constructions and method calls Go serves). Each such call kind served
  natively removes the judgment's reason, which is the fix, not the
  judgment's threshold.
- **Retired code waits for the pins of every run** (*done*): code let
  go of under a run is closed at the cache's next look at which no level
  runs its function (`regUnpinLeft`), and at once where none does,
  though calls of Go or the handlers' callees are under way. What
  retired code holds counts against the budget.
- **A check of the pins' order in test builds** (*done*): the package's
  tests check at each pin and unpin (`pinsCheck`, `jitPinsCheck`) that
  every pinned run's mark (`pinnedAt`) lies within the list and after
  the marks of the runs it is inside, which would have caught a
  frame-making path that pinned an outer run's levels after an inner
  run's at once, where Web Tooling's tools met it only as a panic much
  later.
- **A pool of literals shared by a function's sites** (*accepted, after
  this series*). Every array or object literal's site keeps a pool of its
  own of what its native code makes next, so that a function of hundreds
  of sites, each run a few times a turn, touches as many cold pools: the
  misses, not the instructions, are its cost. Measured with one pool for
  a function's array literals of one length, in a function of N of them,
  millions of cycles on an AMD Ryzen Threadripper PRO 9985WX:

  | array literals | a pool a site | one pool |
  |---:|---:|---:|
  | 200 | 3,920 | 3,520 |
  | 400 | 9,917 | 8,203 |
  | 800 | 15,422 | 12,969 |

  At 400 the instructions rose by 4% and the misses fell from 90 to 34
  million; the suites were within 0.1% either way. To be settled as it is
  built: a pool learns from its site how much room an array comes to need,
  which sites that share a pool would mix. Its micro-benchmark rows are
  `literal_sites_branch`, `literal_sites_read` and `literal_sites_spill`;
  `array_literal_empty` and `object_literal_fixed`, whose one site has its
  pool warm already, are not to be slower.
- **Whether code need be pinned at all** (*a question*). A call of Go
  from a native callee's level pins the level's code to the run
  (`jitRegPinLevel`), so that code let go of meanwhile is not closed
  under it. Since what is closed is decided by a walk of the levels
  (`regUnpinLeft`), and code no level runs is closed at once whatever
  call is under way, the walk may do alone. The experiment that settles
  it: a build with no pins, in which `regClose` asks the walk only, run
  as the walk was proved -- a cached code let go of at every chance,
  closed code filled with trapping instructions at once and not used
  again, over the package's tests each in a process of its own, the
  suites with and without the baseline tier, and the generated
  operators' scripts, on both architectures. A fault says what the walk
  does not see, and the pins stay for that alone. If there is none, the
  cost decides: a walk at each end of a run with retired code against
  the pins' own work at each call of Go, by instruction counts over Web
  Tooling (esprima, whose looks at retired code were once 9% of its
  time), Typescript and the micro-benchmarks' calls of Go.
- **A background compile's timing in a test under emulation.**
  `TestJITCalleeCallingNativelyIsNotJudgedByItsCallsOfGo`'s background
  case counts the calls made through Go before the background compile
  installs its code (at most a few in 80,000 natively); under qemu's
  arm64 emulation the compile finishes later, and one full run of the
  package counted 191. The count should be bounded by the compile's
  arrival, not by a constant a slow machine can pass.

#### Web Tooling: what the JIT loses there

V8's Web Tooling Benchmark runs eighteen tools once each over inputs of
their own: code that is warm and seldom hot. With stage 6 landed every
tool gives the interpreter's answer with the JIT, both tiers and the
optimizing tier alone, but the JIT loses time on it: one run of the
eighteen took 13.4 to 14.0 s interpreted and 21.1 to 23.0 s with the JIT
(Threadripper PRO 9985WX), the tools from 1.3 to 7.4 times the
interpreter's time, the typescript tool the worst (167 ms against
1,241). Run three times in one process, the typescript tool takes 478 ms
interpreted, 467 ms with the baseline tier alone and 1,685 ms with both
tiers (Ryzen 9 9950X3D2), each run 375 to 480 ms against the
interpreter's 150: it never pays back. It was so before stage 6 too
(2,481 ms at the stage's start against 2,224 after, on the
Threadripper). What it loses, by cost:

- **Deep calls in tail position leave native code.** A strict `return
  f(...)` compiles to a call in tail position, which native code gives
  up to Go once the stack is `tailCallDepth` (32) frames deep: its room
  guard exits, and only a function's call of itself and, in a native
  callee's own frame, a target known when it was compiled stay native.
  The typescript tool makes 314,000 such exits in three runs, all strict
  and deep: from its own frame to a callee without optimized code
  102,000, to one with code 92,000, from an inlined frame to one with
  code 105,000. Their callees are then judged to leave too often or not
  to pay, lose their link, and are called through Go and run in the
  interpreter -- the 340,000 calls of Go to functions with code the
  report lists. acorn makes 555,000 such exits, prettier 208,000,
  babylon 133,000. Measured by making every deep call in tail position
  an ordinary call (not the fix: a deep mutual tail recursion must keep
  constant space): ten runs 4,711 to 3,151 ms, the tenth 412 to 220,
  exits 1.30 million to 237,000. Inlined frames alone, which keep
  constant space: three runs 1,732 to 1,510 ms. V8 has no proper tail
  calls, so its call is an ordinary call. The fix: in an inlined frame,
  an ordinary native call, the inlined frame left out of the stack as
  the interpreter leaves its frame; in a function's own frame, the frame
  given up natively -- a jump through the callee's link where it has
  code, found at the call rather than when compiling, and the frame
  handed to the native loop in place where it has none.
  *Status:* the inlined frames' part landed first (step 0 of the frame
  layout's steps): where the stack is deep, a call in tail position in
  an inlined frame of a call's is made natively with the frame left out,
  its callee's level where the frame's would have been, and a function's
  own call in tail position of a callee it inlines jumps to that
  callee's code (internal/jit/README.md, "The inlined frame"). Counted
  over three runs of the four tools (a Threadripper PRO 9985WX): the
  exits at calls in tail position, acorn 546,000 to 201,000, typescript
  315,000 to 212,000, prettier 207,000 to 196,000, babylon 132,000 to
  110,000; typescript's calls of Go to functions with code 222,000 to
  176,000. Projected: the experiment's 1,732 to 1,510 ms over three
  runs of the typescript tool. Measured (a Ryzen 5 3600, four
  placements): Web Tooling 2.7% faster in all, typescript 6.7%, acorn
  17.7%, babel 8.2%; Are We Fast Yet's CD 1.4% slower, its deep calls'
  paths keeping nothing where the stack is shallow (OpJoinCheck), the
  other suites level. What is left -- a function's own frame
  calling a callee without code, or one not known when compiling -- is
  step 5, on the frames of the value stack.
- **Compiling on the runtime's goroutine.** 710 ms of the typescript
  tool's 1,756 (three runs), about 450 us a compile, recompiles 55% of
  it: the interim rule that compiles a callee its native callers call
  often (`jitRegCalledOften`) makes 283 of its 892 compiles, and a
  closure made anew and learned by its code (`jitRegCallSeenOf`) 186 of
  its 314 recompiles. With the baseline tier holding warm code, the
  optimizing tier can wait for a budget nearer TurboFan's (3,000
  invocations instead of 400 cut the first run's compiles from 376 to
  161 ms), the interim rule can go, and a first compile can call a
  site's target by its code once the interpreter's call cache has seen
  two closures of one function, as V8's feedback cell does.
- **The runner's code budget.** The typescript tool holds about 40 MiB
  of code, past v8bench's 32 MiB (`-jitmem`): 4,100 codes are dropped to
  make room and each run compiles about 90 functions again. The
  runtime's default is 64 MiB. Code size after inlining is the cause (a
  26-instruction function compiled to 38 KB).
- **Background compiles' preparation.** Compiling in the background, as
  `qjs --jit` does where GOMAXPROCS is more than 1, the typescript tool
  takes 3.3 to 4.3 s: each compile's preparation on the goroutine takes
  1.0 to 1.3 ms, more than a compile made on the spot, gathering the
  callees down to the inlining depth (`jit_snapwalk.go`'s walk: 295,000
  gathered, 4% of them used) and allocating 4.3 GB. V8's broker reads
  the heap from the background thread. The walk should be bounded by the
  inliner's own budget in its order, or the worker ask for the callees
  it misses.
- **Megamorphic method reads far up the prototype chain.** A megamorphic
  read whose holder is more than `abi.MegaDepth` (6) prototypes up calls
  Go: babylon makes 3.59 million such calls (7 up), prettier the same
  reads 9 up. With the depth raised to 12, babylon took 1,383 ms instead
  of 3,982 (interpreted 905) and prettier 1,572 instead of 2,228. V8's
  megamorphic entries check one validity cell of the prototype chain
  whatever its depth; ours should keep the holder and the chain's cell
  (`protoCell`, which the interpreter's caches already use) and drop the
  limit.
- **Keyed reads Go refused.** Go's keyed read for native code
  (`jitKeyedRead`) refused a dictionary's table (`jitTableRead` asked for
  a layout a cache may keep, which a loose one is not) and every
  primitive receiver, and each such read left native code at a host
  exit: three runs of source-map 121,601 times (`aChunk[isSourceNode]` on
  strings), chai 25,811 (its null-prototype flags), lebab 22,158, jshint
  16,108. *Done*, both answered now: 611, 2,817, 1,785 and 849; source-map
  31.5% faster, lebab 8.3%, chai 4.3% (a Threadripper PRO 9985WX, three
  runs a tool). Left: an Array's read at a negative index (uglify-js's
  `stack[stack.length - 2 - n]`, some 2,500 a run).
- **Reads on primitives.** prettier reads `.type` on strings 921,000
  times through Go. A string has a map in V8, which its megamorphic
  cache serves; ours should probe the cache by the primitive's
  prototype's shape.

`-jitreport`'s counts for a suite's first benchmark include loading the
suite: the Web Tooling bundle's load is all of the 518,000 method reads
through Go and about 570 of the compiles the typescript tool's report
lists.

#### What is left after the one loop, and in what order

Every item still open in stages 5 and 6 and in the follow-ups after the
baseline tier's first landing, checked at the one loop's end (the code
of `657583215`), with where each goes. The structural change comes
first: the items it reshapes are measured again on the new code before
any is worked on, since some will have changed or closed.

What the one loop's end measured, on a Ryzen 5 3600 (fixed work, the
median of three fresh-process runs): the V8 suite 802 ms interpreted,
527 with the JIT, 493 compiling in the background; Octane 7,056, 4,169
and 3,596; Are We Fast Yet 16,547, 4,383 and 4,469; ssr's Render 1,107,
708 and 694. The JIT is slower than the interpreter on short first
runs: the V8 suite's DeltaBlue 21.8 ms against 12.7 (76.9 against 12.8
at one thread) and Richards 12.0 against 7.8, Octane's Richards,
RayTrace, RegExp, PdfJS, CodeLoad and Box2D, ssr's FirstRender 229
against 153; and on 34 micro-benchmarks by more than 5%
(`stale_site_objects` 2.25 times, `local_append_read` 1.61,
`scope_chain` 1.57, `json_stringify_proto_changes` 1.26,
`object_create_fresh` 1.23, `try_throw_callee` 1.17). Typescript's one
run with the JIT, 2,059 ms when the stage began, is 1,832 (1,448 in the
background, against 1,480 interpreted).

Closed by the time of this list: int32 loop counters (`e38ee9f16`), a
number's string made natively (`ffc6e491f`, `f364d5de8`), and baseline
code's calls of optimized code, which the bridge, the entry word and
entries no longer judged now make without Go (what is left of them is
the bridge's own cost, below).

1. **The structural change: one frame layout and calling convention.**
   The optimizing tier's levels on the value stack beside the records,
   as V8's interpreted, baseline and optimized frames share one layout,
   designed as one change to the call path with:
   - calls in tail position given up natively, from a function's own
     frame (a jump through the callee's link where it has code, the
     frame handed to the native loop where it has none) and from an
     inlined frame (an ordinary native call);
   - the generic call through the callee's link for a site that learned
     no target;
   - the levels Go unwinds in a stretch Go's own loop runs, if the frame
     model makes them the loop's frames;
   - what it closes of stage 5's 1.5x over all register code, the cost
     of a native call and of the bridge (about 165 instructions, some
     8 ns a call), the call of a callee that keeps its arguments
     (`args_read` +7.4% and Are We Fast Yet's Json 3 to 4% in the
     interpreter) and the frame records' slot bound
     (`carried_exit_loops` +4.6%).
   Designed first, with the layout, each tier's entry and return,
   deoptimization, exits, frame states, stack walks, the debugger and
   the marking rule on it, and approved before it is built. Approved
   first: the inlined frame's call in tail position; a profile by
   mechanism, so that each step's projection is a measured share. The
   rest was re-split in V8's frame -- the levels' blocks appended to
   their windows, measured, made a level's frame 37 to 80 slots at the
   median against the 32 a frame the stack holds at the frame limit --
   as one design landed in these steps, each its own landing:
   - exits that translate, then write: every exit, Go's and a native
     stub's, reads the whole frame state into a buffer of the runtime's
     before it writes the interpreter's frame and its inlined frames,
     and a call's entry checks the room for its code's largest
     expansion; no layout change;
   - one return and one entry: records for optimized calls, the return
     through the continuation, lazy deoptimization by rewriting the
     continuation a frame returns to (the same translation), throws
     through the continuation's second address, a level expanded only
     where it is the stack's top, the entry word naming optimized code,
     the bridge gone;
   - the optimized frame in V8's shape: the record, the window's
     parameter part the caller writes, and a region the code sizes -- a
     header of the level's few words, spill slots, keep cells, loops'
     slots, the windows of the inlined frames native calls are made
     from, and the homes of the interpreter's registers the code reads
     from memory -- the registers past the parameters not reserved where
     a native call entered; one context for the runtime, the array of
     contexts, its limit and its 17 KB a level gone; a call of Go from
     an operation's slow path saving the code's registers on the stack
     past the frame's end, with a link word to it (Maglev's register
     snapshot around a runtime call from deferred code), where the
     context had held them -- the root form, should per-site liveness
     of these calls ever matter, being V8's: slow paths as deferred
     blocks in the IR the allocator sees, their calls of Go ordinary
     call sites;
   - the generic call, jitIn gone;
   - a frame's own call in tail position given up natively;
   - the docs and the census.
   Measured for the frame before it is built (every code one run of
   each suite compiles, on a Threadripper PRO 9985WX): without its
   header it is the interpreter's frame at the median, 3 slots smaller
   to 7 larger across the V8 suite, Octane's Typescript, Are We Fast
   Yet, the micro-benchmarks and ssr, since the allocator's spill slots
   are about as many as a function's registers; the gain is the
   contexts, not a smaller frame. Typed code and the Go handler table
   keep Go's own loop.
   The profile by mechanism, taken on the first step's build (an AMD
   Ryzen 9 9950X3D2, 11 to 35 s of samples a run, flat shares of all the
   CPU, the collector's workers among it), puts the Go-side work each
   later step removes at, as an upper bound: the levels' contexts 0.5%
   at most; one return and one entry -- the takes, the stretches, Go's
   entries, the unwinding and the levels' frames Go makes for a native
   callee's call of Go -- about 6 and 7% of Web Tooling's acorn and
   babylon, 4% of prettier's, 3.7% of typescript's, 4% of ssr's Render,
   3% of PdfJS, 1 to 1.4% of Octane's Typescript, under 0.5% of Box2D,
   RayTrace and Are We Fast Yet; the generic call, part of the calls of
   Go -- 1.6 to 7.9% of the Web Tooling tools in all, 4.9% of Render,
   5.3% of PdfJS, their callees' work included -- and jitIn's Go side,
   0.9% at most. What the runs spend most on is elsewhere: the collector
   and allocation, 14 to 57% (over 44% in RayTrace, DeltaBlue, Havlak
   and PdfJS); compiles on the runtime's goroutine, 12.5% of the
   typescript tool and 24% of ssr's FirstRender (items 3 and 4, below);
   and the interpreter and built-ins, 2 to 19%.
   *Status:* exits that translate, then write, landed (`41b668bb6`).
   Of one return and one entry, the records and the return landed:
   every optimized level's call entry writes its frame record -- the
   continuation and the caller's window, number words both -- below its
   window, as V8's prologue writes its frame's linkage, and optimized
   callees of optimized code return through it, not through their
   contexts. Measured against the commit before them (a Ryzen 5 3600,
   four placements): the micro-benchmarks' geomean 1.000, Are We Fast
   Yet, the V8 suite, Octane and ssr level, Web Tooling 0.9% faster --
   of the profile's upper bound for one return and one entry together
   (6 to 7% of acorn and babylon, 3.7% of typescript, 4% of ssr's
   Render), what the entry, the lazy rewrite of a continuation, the
   throws through it and the bridge's going, still to come, take away
   is most. Known cost, accepted until the optimized frame in V8's shape
   removes the contexts: fib-shaped recursion on a Zen 2, asm_fib 5.7%
   and call_fib 4.8% slower -- per call, one store-to-load forward more
   (the return's read of the caller's window from the record its entry
   wrote) and the return's other loads, the native-caller test and the
   record's continuation, about 3.5% at every placement of the value
   stack (reading the window from the caller's context instead
   recovered 0.5 to 1.5 points of it); and where the stack's base
   falls, about 2% more on asm_fib, whose stores to the stack and loads
   of its contexts' fields share their addresses' low 12 bits at some
   depths, the contexts' array stepping 0x198 bytes a page a level.
   Then one return and the entry: every tier's return is one return --
   the record in the handlers' shape (the continuation, the call, the
   caller's window as its pointer word), the value in two registers, the
   continuation reading what it needs of the record -- and the handlers
   enter optimized code with no frame of their own, as V8's `Call`
   builtin jumps to optimized code with the frame's linkage alone: the
   bridge's adapter, its swapped continuation and the half-made frame
   gone, a continuation's one test of a level ended (R9, the ended
   level's context) sending it to the level's end, which lets the level
   go and reloads the registers the handlers keep. A level gets a frame
   of the handlers' where it calls them (made natively) or Go takes it
   over (made by Go). A level that keeps its arguments or is a
   construction makes its frame whole, its pointers stored through the
   barrier's routine, where every frame below it is made (item 5); Go's
   own entries returning through a record (the JSEntry routine) follow.
   Measured
   on a Ryzen 5 3600 against the code before (placements, four a side;
   steady and first+steady): the micro-benchmarks' geomean 1.000 with
   the JIT and without; the call rows asm_fib -3.6%, closure_tiny_call
   -3.5%, method_call +1.1%, call_fib +0.9%, call_mutual -0.1%,
   func_call -0.2%; regexp_test +8.6% at every placement with its loop
   the same code (placement) and subclass_new2 +4.7%, of which the
   per-call cost below explains about 1.5%. Are We Fast Yet with the
   JIT +0.6% / +0.7%, without +0.1% / +0.2%; the V8 suite with the JIT
   -0.3% / +0.8% (Splay -4.5%), without 0.0% / +0.5%; Octane with the
   JIT -1.0% / 0.0% (Splay -8.5%, RegExp -4.0%); ssr +0.7% / +0.5%;
   Web Tooling without the JIT -0.2%, with it level (20 processes a
   side: prepack +0.8%, lebab +0.2%, babylon +0.2%, uglify-js +0.4%).
   What an optimized call pays for it, on amd64: an xor of RBX at the
   site, a compare and a branch at the entry, and two moves at the
   return.
   Then the generic call and a frame's own call in tail position (F4,
   F5), designed together and approved by the project's owner: every
   link given an entry -- the callee's optimized code, or the handlers
   entered natively (`linkIn`, `linkBack`, jitIn's work reached by the
   call itself) -- a site that learned no target compiled as the generic
   call through the callee's link, a site the interpreter never ran a
   soft deoptimization, as V8's Maglev and TurboFan compile a call of
   insufficient feedback, the learned recompile and the callee compiles
   at a native caller's call of Go gone; and a deep call in tail position
   made natively whatever its callee's code. In steps:
   - *A deep call in tail position of a function with code, through its
     link.* Past the functions the site learned, or at a site that
     learned none, the callee's frame takes this one's place through its
     link (`genericWindowTailJump`), where Go had made the call at a host
     exit. Counted (Web Tooling, one run): esprima's exits at calls in
     tail position 98,389 to 558. What stays an exit: a callee with no
     optimized code (the handlers' entry, next), `F.call` and `F.apply`,
     and a caller whose registers a closure captures.
   - *A native callee's frame given up whose registers closures capture
     in cells of their own* (`ssa.TailCells`): its cells closed, no slot
     shared, its start making them anew -- but where a build that
     inlines the closures the root gives its callees inlines the call's
     callee, whose plan the jump would break (AWFY's Havlak 16% slower
     so). Counted (Web Tooling, one run, exits at calls in tail position,
     the base's first): prepack 52,014 to 20,666, uglify-js 67,950 to
     47,658, prettier 39,151 to 27,930.
   Measured, the two steps (a Ryzen 9 9950X3D2, with the JIT, steady
   runs, two placements): Web Tooling's prepack -11.3%, prettier -11.3%,
   terser -18.1%, uglify-js -8.4%, esprima, babylon, acorn and
   typescript -0.5% to +2.0%, the eight tools -5.3%; Are We Fast Yet
   level (5,283 ms against 5,288, the median of three runs); Octane
   -0.3% (before the given builds' exception); the call and tail micro
   rows 1.001, none 3% slower at every placement.
   - *A call through call of a function its site did not settle on*
     (F4.2's `F.call` half): `G.call(x, ...)` at a site that met more
     than one `G` made through `G`'s link (`mir`'s `genericVia`), the
     callee checked to be the realm's `call`, a sloppy `G` given an
     object alone and Go's call otherwise, which coerces as `call`
     does. Before, such a site was a call of Go at every call. Counted
     (Web Tooling, one run): calls of Go through `call`, acorn 154,792
     to 14,637, esprima 173,627 to 14,563, espree 133,636 to 10,646;
     lebab's 258,186 and coffeescript's 175,175 to 158,760 and 100,670,
     the rest sloppy receivers and `G`s with no code (linkIn's, next).
   - *Deep calls in tail position through call, and in frames Go
     entered* (F5(3), and the generic jump in a frame Go entered): the
     generic jump of a `G.call(x, ...)` site, its operands staged one
     down; in a frame Go entered, the generic jump and a call through
     call of a learned `G` have Go give the frame to the callee first
     (`ssa.GoTailTo`), where one exit had sent a chain into such a
     frame, which left at each of its calls after; and a `G` called
     only through `call` given its link at a call of Go and a host exit
     there (`jitRegViaLinkAt`). Counted (Web Tooling, one run, with the
     step before, -jitheld): exits to Go fewer in every tool but
     babylon, espree's 47,016 to 34,263; babylon's 53,263 to 95,742,
     new exits at `new_object_lit` (25,231) and at calls in tail
     position (20,272) in and of `parseSubscripts`, compiled now at a
     point where its object literal leaves at every run, its code then
     left to Go -- a compile order -jitheld's held clocks give, not the
     default run's, where babylon's exits are the base's. LinkIn's tail
     form would make the tail calls of it natively; the literal's exits
     are its own. (Found since: its code planned the literal from the
     root its first compile had kept, which the site had left after a
     sweep of the shape tree; a compile now plans it from the site's
     root, `literalRootMoved`, and Web Tooling has no such exit left.)
   Measured, the two steps (a Ryzen 9 9950X3D2, with the JIT, steady
   runs, two placements, the layout lock's pads regenerated): Web
   Tooling -6.9%, esprima -42.8%, acorn -26.2%, lebab -23.9%, espree
   -20.7%, buble -19.4%, babylon -12.4%, terser -10.3%, uglify-js
   -5.5%, the others -4.2% to +1.0% (typescript +1.0%, source-map
   +0.6%, chai +0.4%); Are We Fast Yet +0.1%; Octane -0.3%; the call
   and tail micro rows 1.000, none 3% slower at every placement.
   - *A leaf's call that meets another built-in* (F4.2's built-in
     half): a call compiled as the call of the leaf its site's cache
     held, whose check of its function met another built-in at an exit
     (the VM's `jitRegLeafMissed`), is Go's from native code once
     compiled again, of whatever it calls, as V8's code calls through
     its `Call` builtin once a site's feedback is megamorphic: core-js's
     collections' methods, `this._c[KEY](a, b)` of one template's
     closures, had left native code at nearly every call. So is a
     leaf's own built-in that a runtime's memory meter refuses at every
     call (`jitLeafOf`), which had left at each. Counted (Web
     Tooling, one run): prepack's exits at `call_method_w` 25,520 to
     436, its native callers' calls of Go 46,891 to 4,623. Measured (a
     Ryzen 9 9950X3D2, with the JIT, steady runs, the layout lock's pads
     regenerated): prepack -10.9% at two placements and -11.7% at four,
     every placement faster; the other tools -1.7% to +4.9% at two
     placements, which four placements put at -0.9% to +1.2% (jshint
     +0.4%, babylon +1.2%, esprima -0.9%, prettier -0.5%) -- uglify-js
     aside, whose base ran one of the four placements at 267 ms, the
     rest and every placement of the change at 436 to 454; Web Tooling
     +0.5% at two placements.
   - *The handlers entered by the native call itself* (`linkIn`,
     `linkBack`; docs/calls.md, "A native call by the handlers"): a
     native call of a function, plain or a method's, whose link has no
     entry jumps to the handlers' `linkIn` with its window as it wrote
     it, rather than to its call of Go, which ran the callee through
     `jitIn`; the callee's frame record returns to `linkBack`, which
     returns as a native callee does. Counted (`-jitreport`, every
     suite, one run a benchmark, against the step before): the calls
     the handlers make for native code stay the same in number, moved
     from `jitIn` to `linkIn` -- Web Tooling 732,043 to 185,722 by
     `jitIn` and 546,278 by `linkIn`, Octane 215,709 to 83,640 and
     132,188, Are We Fast Yet 13,639 to 3,767 and 9,872, the V8 suite
     1,035 to 231 and 804, ssr 2,676 to 214 and 2,462; the
     micro-benchmarks' all `jitIn`'s still (callbacks'); no count of
     any benchmark grew twofold.
   - *Its tail form* (`linkTail`; docs/calls.md, "A call in tail
     position by the handlers"): a deep call in tail position, in a
     native callee's level, of a function the code cannot jump to gives
     the level's frame up and has the handlers make the call in the
     place of the call that made the level, whose continuation's call
     marker carries the call's description (`abi.CallMarkerLinked`).
     Counted (Web Tooling, one run a tool): babel 914 such calls,
     prepack 593, typescript 148, the exits at `tail_call_w` fewer by
     as many. It reaches few: of the 14,000 calls in tail position a
     babel run sends to it, 10,300 are of a built-in (the prelude's
     `indexOf`), which the handlers do not run, and 1,000 are made from
     a level whose function has calls in tail position itself, which
     `jitLevel` refuses. The rest of the exits at calls in tail
     position, 43,000 to 95,000 a tool, are not of a callee with no
     code (counted at each of tailDeep's ways to its exit: its
     leftovers, the frames Go entered, the calls Go gives the frame
     for, all under 2,000). Of a frame's own calls, 25,000 to 73,000 a
     tool: calls native code makes as calls below it, which leave once
     the stack is deep (`OpTailRoom`) -- of a built-in (the prelude's
     `index`, 10,447 in every tool), through `apply` (babel's `newFn`,
     33,248), and a few functions' each (babel's `checkPath` 7,914,
     prettier's `genericPrint` 9,035). Of inlined callees', 18,000 to
     36,000 a tool, which an inlined frame cannot give up: `normalize`
     inlined in `checker` 13,796 in every tool, `up` in `reduceSpaces`
     3,264, typescript's `isExpression` in `bindWorker` 5,782 and
     `tryScan` in `speculationHelper` 2,559, babel's `_getIndent` in
     `word` 3,181.
   - *A call no run has made, a deoptimization* (F4's third step, its
     first half; internal/jit/README.md, "Which calls"): a call whose
     site's cache, shared feedback and learning hold nothing is
     compiled in the function's own frame as a deoptimization
     (`ssa.CallSite`'s `Unfed`), V8's soft deoptimization at a call of
     insufficient feedback, not a call of Go that learned the target and
     had the code compiled again; a site whose function the collector
     took since ran all the same (`regSeenDied`). Constructions are not
     among them: the interpreter fills `new_w`'s cache only for a base
     constructor of its own register code and a derived one, so a
     construction of a built-in that ran looks unfed (every function
     with `new Array(n)` deoptimized once, Array's pools were never
     learned). Counted (`-jitreport`, every suite, against the step
     before, with a control of the base against itself): 2 to 14 such
     deoptimizations a Web Tooling tool, one each in Are We Fast Yet's
     DeltaBlue and CD, compiles by reason within a few; the functions a
     native caller's call of Go there had compiled as its callee are
     compiled on their own budget or inlined (postcss's `decl`, inlined
     in `stringify` and `body`).
   - *A frame a run begun at the start left, judged as that run at its
     loop* (`jitState`'s `regLeftStart`; internal/jit/README.md, the
     judgment of calls of Go): a frame left for the rest of its
     invocation -- the code invalidated -- had been entered again at a
     loop's check in a run judged as on-stack replacement's, whose
     calls of Go are judged as they come; a loop a run begun at the
     start kept native was so found slow at once after a deoptimization
     in it. It is entered where its loops pay, as at any check, in a run
     judged as the one that left it.
   Measured (a Ryzen 9 9950X3D2, with the JIT, two placements, the layout
   lock's pads regenerated, against the step before): the first step, Are
   We Fast Yet -0.2%, Octane -0.7% (DeltaBlue +17% at 0.3 ms a run, its
   `-jitreport` counts the same at both), the V8 suite +0.4%, the
   micro-benchmarks 0.999 by the geomean, none 3% slower at every one of
   four placements on a rerun of the eleven that were at two. Web
   Tooling, the two steps, one label at a time, eight rounds: each tool's
   one run in its process -2.0% (typescript -5.0%, terser -3.0%), the
   steady runs level but for uglify-js, +4.4% at each of four placements,
   whose compiles go another way from its first deoptimizations on ("Left
   open" below).
   What is left of F4 and F5, measured at this point (Web Tooling, one
   run a tool, by the callee): calls in tail position deep in the stack
   in native callees' frames of functions native callers do not call
   natively -- baseline code, the interpreter's, code they no longer
   call -- 16,000 to 67,000 exits a tool (linkIn's tail form); calls of
   Go of script functions from native callers, from `jitIn`'s refusals
   (a level the bridge entered, one with no native loop, nested, a
   function with calls in tail position) and from callees native callers
   no longer call -- not from sites that learned no target, of which a
   compile makes a native call of whatever function the caches hold.
   The cost of a call of Go itself, measured before the rest of F4
   (a Threadripper PRO 9985WX, a loop making one call a turn, the
   embedding's runtime): a built-in's call from a native callee's level
   cost 108-133 ns a turn against the interpreter's 72, a third of it
   finding the level's caller and making its frame; from the run's own
   level about 32 ns more than the interpreter's call of it, which the
   run judgment's charge of 20 instructions a call of Go (2.5 ns saved
   an instruction) is near, so that such loops run in baseline code.
   Done: a built-in's call from a native callee puts the calling level's
   frame off with those below it, read from the records only where a
   frame is read (`jitRegBuiltinPutOff`, internal/jit/README.md), 78-82 ns
   a turn; esprima's levels found 350,000 to 175,000 a run. Done too: a
   call of a function goes through a routine of its own
   (`abi.GoStubCall`, the VM's `jitCallGo`), which makes a built-in's
   call at the run's own level directly, past the questions of every
   kind of call of Go: a loop's call of String.prototype.slice 52-57 ns
   to 46 more than the loop alone, Object.keys's 77-90 to 72, JSON.parse's
   104-112 to 88 (the interpreter's 29, 57 and 72; the baseline tier's
   21, 46 and 60). The run judgment's charge stays 20: against the
   baseline tier's code, which runs in judged-slow code's place, the call
   still costs some 25 ns more, and a loop's instructions save 1 to 2 ns
   each there -- a charge of 11, tried, ran loops of some ten
   instructions a call in optimized code at 1.4 to 1.6 times the
   baseline tier's time. jitIn now checks a call and its callee before it
   weighs the level, so that a call of a built-in, most of those it does
   not make, no longer takes a level and puts it back, about 3 ns.
   Done too, the rest of that glue V8's code does not have: a built-in's
   call from optimized code hands its operands over in the callee's
   window past the VM's stack's top, memory the collector scans, and Go
   calls the built-in on them in place, with no copy to the stack and no
   clear (`abi.GoOpWindow`); and a site whose cache learned a built-in
   compares the call's function with it and goes to a routine of its own
   (`abi.GoStubBuiltin`, the VM's `jitCallBuiltinGo`), which asks only
   what each call's state says, not what the code fixed when it was
   compiled (internal/jit/README.md, "Calls of Go"). Measured on a
   Ryzen 9 9950X3D2 (the micro-benchmarks with the JIT, four placements
   a side, the layout lock regenerated in each build):
   `builtin_call_args1` 52.6 to 45.1 ns a turn and `builtin_call_args3`
   55.9 to 47.0, the window 7.2% and 9.2% of it and the compiled target
   7.6% and 6.8%, against the 6 to 8 ns a call projected;
   `json_stringify_built` 226 to 204 ns; the micro-benchmarks 0.998 by
   the geometric mean, none 3% or more slower at every placement; Octane
   +0.7%, Are We Fast Yet +0.5% and Web Tooling's steady runs +0.1% (two
   placements a side), and no difference in what the JIT did over any
   suite (`jitdiff`). Left: what Go still asks and does at each call,
   about 29 ns of `builtin_call_args1`'s 45 between the call's routine
   and the built-in's body (a CPU profile on a Threadripper PRO 9985WX):
   `jitRegBuiltinMade`'s own work -- the frame's pc and bookkeeping, the
   stack's top and high water -- about 7 ns, the built-in's frame
   (`nativeFrame`) 4, `jitCallBuiltin`'s judgment of the run and its
   checks after the call 3, the routine's own 3, the level and its run
   (`jitCallLevel`) 2, the call's end (`jitStubDoneViews`) 2, the site
   cache's write (`jitRegBuiltinLearn`), the interrupt's tick and the
   compile due about 1.3 each; V8's code makes only the builtin's exit
   frame at each call. A call at a site whose cache learned no built-in
   still writes its operands to the context's `GoArgs` and goes
   `jitCallGo`'s way, and one from an inlined callee's frame
   `jitGoDirect`'s, which reads a window's operands back to `GoArgs`
   first (`jitGoWindowArgs`).
   Done since, for a built-in's call from a native callee's level, in
   instructions a call (a call four native levels down, less the same
   loop without it, at the root 2,136, 1,650 and 1,064 for
   `String.prototype.big`, `Object.keys` and a push with a shift):
   3,489, 3,013 and 2,196 before, 3,112, 2,587 and 1,818 now, against a
   projection of 270 to 510 fewer. The record of the put-off levels holds
   no pointer and is written in place (16 fewer); a call none of whose
   levels was made drops it and puts the depth back as it found it, with
   no walk (106 fewer, against a line of about 185 for the record whole:
   the push itself stays); the level's code is pinned and let go of in
   line where the run pinned it already (26 fewer, against 46: the hold's
   count stays); the built-in's routine makes the call itself with the
   built-in the code fixed and the operands on the window in place,
   past `jitRegGoCallFromRun`'s questions, the instruction's decode,
   `jitRegBuiltin` and `jitGoWindowArgs` (229 to 283 fewer, against a
   line of 266 to 310: the decode and `jitRegBuiltin` 153, the window
   113 to 157). Web Tooling, one process, six runs a tool: 0.48% fewer
   instructions. Not taken: a cache of the level on the run, keyed by
   the level's window, operands' first, code, and its header's closure
   and depth words -- what `jitRegRunTopAt` derives its answer from --
   measured 17 fewer a call (projected 70 to 120; a line of 118 for
   `jitRegRunTopAt` skipped whole): its key's compares and the header's
   reads cost nearly what the validation they replace costs, too little
   for a cache of pointers to keep coherent.
   The rest, in eight steps, the owner's decision of 2026-12-20, each
   landed alone with its gates and timing, R1 and R6 first: R1 the
   inlined frames' deep calls in tail position; R2 the entry word naming
   a function's best code, the bridge and Go's entries gone (V8's
   JSEntry), with R4 one context for the runtime; R3 `jitIn` gone, a
   callback a call through the entry word; R5 a frame's own deep calls in
   tail position whatever the callee -- through `call` and `apply`, a
   bound function unwrapped natively as V8's Call builtin unwraps a
   JSBoundFunction, a built-in by Go with the frame given up; R6 the call
   of Go's glue, native code writing the level's exit frame and the
   site's fixed answers, the built-in's frame made only for one flagged
   as reading its caller's; R7 the levels found and put off, read from
   the record chain once R2 to R4 make every level a frame of the loop;
   R8 the docs and the census. Counted before them (one run of every Web
   Tooling tool, a process each, at `1568f7bb0`): 264,000 host exits at
   calls in tail position over the 18 tools -- 93,100 from inlined
   frames, 92,100 of a frame's own call of a function with no code,
   30,300 of one with code the frame does not jump to, 32,400 through
   `call` or `apply`, 13,100 of other built-ins, 3,000 of bound
   functions -- and the call path's Go side 2 to 6% of a tool's CPU, 3 to
   5% of ssr's Render and Octane's PdfJS, under 1% elsewhere.
   *R1, first step, done:* a left-out call of more functions than its
   site holds (`ssa.CallSite`'s `Generic`) calls one past them through
   its link (internal/jit/README.md, the frame's `tailDeep`), where it
   had left at each: Prefixes' `normalize` inlined in autoprefixer's
   checker, 11,700 of the inlined frames' 43,500 exits over eight tools
   (`TestJITTailCallOfManyLeavesInlinedFrameOut`): 1,310 fewer exits to
   Go a run in every tool. *R1, second step, done:* the build that
   inlines a closure the root gives a callee (autoprefixer's `up` in
   `reduceSpaces`, 25,900 of the 43,500) plans the path left out too.
   The approved design had the left-out call take that closure "as an
   operand as any other": it could not, for in that build the closure is
   not made -- its value is its template, which Go makes the closure
   from at an exit (`calledClosures`, `unmadeAlone`) -- and made on the
   deep path alone it would be a second object at a later exit or deep
   turn, where the interpreter has one. It is made where the left-out
   call takes it, natively from its pool or else the call leaves at its
   state (`leftOutMakes`, `CallSite`'s `Deep`), and the made closure
   takes the template's place in the call's operands, its state and the
   slots past it (`TestJITLeftOutCallMakesGivenClosure`); a template
   merged with a made closure, which a second such call or a loop's
   would meet, is refused as a closure seen. Counted: 3,234 fewer exits
   to Go a run in every tool (esprima 7,022 to 3,788, acorn 11,900 to
   8,665), nothing else changed in any suite (`jitdiff`); a repro of
   `reduceSpaces` called 41 frames deep ran 72 ms a round, its code
   judged slow by its exits, and runs 2.3 ms now, 1.8 shallow (a Ryzen 5
   3600).
   The second step adds work only to a build that inlines a closure the
   root gives: the compiles' steps of Octane's Mandreel, zlib and PdfJS
   (`-jitcompile 10`) are the same at both sides of it.
   *R6, first step:* a built-in's call from native code keeps its site's
   fixed answers in its description (`GoCallState`'s `Fixed`) and puts
   the built-in's frame off until a frame is read (`jitLazyNative`):
   1,419 to about 1,300 instructions a call of `copyWithin` (perf's
   count of a fixed loop on a Threadripper PRO 9985WX; 1,232 with no
   frame at all, 1,144 in the interpreter). The frame put off keeps 68 of
   the 96 its making had cost: what an exit frame alone, the pc and stack
   top written, would leave needs the call's depth and window found where
   nothing records them, so the record stays, the shape an exact exit
   frame would have not reached. Native code writing the pc and the stack
   top itself is left out: the routine has both at its entry, and the
   record's depth and window are what cost. The run's judgment of its
   calls of Go stays at each call (40 instructions): such a call costs
   more than the interpreter's, and a loop of them is to leave for the
   interpreter as before, the tiers deciding alike. A built-in's
   question of its own `new.target` is answered by the record
   (`jitTopPutOff`), and a read above every level put off makes the
   built-ins' frames alone: Web Tooling's 18 tools run within 0.5% of
   their instructions before the step, where making the callers' levels
   at each call of `Object` had cost lebab 9 to 17%.
   *R2 and R4, first steps:* a context slot keeps its index for a
   level's life; a level the bridge entered keeps its own words -- the
   native context that entered it, its slot, closure, budget and window
   -- on a bridge stack (`jitState.bridges`), not in its context, and
   native code and Go tell a bridged level by that stack's top entry;
   a context's In words are an address, a block per call into the
   handlers, which keeps the level words a call of Go overwrites
   (docs/calls.md). Counted: 10 more instructions a bridged call, 38 a
   call into the handlers (`jitIn`); timed level (four placements on the
   Ryzen 5 3600, every suite within 0.6% plain and with the JIT).
   R4's one context is not taken at this stage. Built to the plan --
   the bridge entering the context of the run whose native loop calls,
   the words it writes kept in its stack's entry, Go reading a slot's
   words through the entries above it -- it cost 47 instructions more a
   bridged call where none were to go until the entry word, and the run
   it chose was wrong: named by Go's innermost stretch (`regRunAt`), it
   was a suspended outer run's wherever a run's stretch had ended for a
   call of Go, whose level words the bridged level then overwrote. The
   contexts stay one for each run Go enters and each level the bridge
   enters until the entry word (R2) and the levels read from the record
   chain (R7); sharing waits for an exact definition of the run a native
   loop serves, which JSEntry's entry frame is to give. The levels'
   views stay contexts Go makes, which native code resumes in, until R7.
   The handlers' bridge stays a check before the entry for now: the plain
   handlers, which make the interpreter's calls with the JIT built in or
   not, reach it through their native context, and with their call's entry
   left as it is the check would lose some 20 of its instructions, not
   the 35 to 45 a jump through the entry word in place of the entry's
   test removes. That jump is a change of the interpreter's call path,
   compared and timed on its own after JSEntry.
   What the call path's next steps go after, counted over Web Tooling's
   18 tools (one run each, a process each) with the bridge entering code
   with calls in tail position: 2.29 million takes of a bridged level at
   its call of Go, each about 2,070 instructions (a level that calls
   `Object.keys` costs 4,577 a call bridged and taken, 4,480 entered by
   Go, 2,624 in the interpreter), some 4.7 billion instructions, the
   largest single cost of the path in sight; then Go's entries of
   optimized code, 2.13 million, about 1,970 more each than a bridged
   call, 1,760 more than Go's call of the interpreter for a built-in's
   callback. What removes the take at a bridged level's call of Go comes
   first (JSEntry with R7's levels read from the record chain), then Go's
   entries.
2. **Megamorphic reads.** *Done.* A read more than `abi.MegaDepth`
   prototypes up is served by its holder and the validity cell of the
   receiver's chain (an entry marked `abi.MegaCell`), as V8's handlers
   past a map's own properties check the chain's cell; a read on a
   string, a number or a boolean probes the megamorphic cache by the
   realm's prototype for it, its own data property or one past it by
   the chain's cell (V8-like: V8's stub cache is probed by the
   primitive's map, which no object has here; the prototype's layout
   stands in for it, a string's length and indexes its own). Projected:
   PdfJS's 69,000 property reads through Go, almost all `charAt` on
   strings. Counted with `-jitreport` on an AMD Ryzen Threadripper PRO
   9985WX: PdfJS's calls of Go at `get_prop` from 21,832 to 0, ssr
   `Render`'s from 46,479 to 11,985; PdfJS 8.5% faster there (42.0 to
   38.4 ms, four placements). Timed as it landed, with items 5 and 10,
   on the project's Ryzen 5 3600: item 10's *Done*.
3. **When to compile.** The interim called-often rule dropped; a first
   compile calling a site's target by its code once the interpreter's
   call cache saw two closures of one function; the optimizing tier's
   budget (400 invocations, against TurboFan's 3,000, measured both ways
   and decided by the project's owner). With it: whether a function a
   bundle runs a handful of times earns baseline code, a budget's
   restart at the caches' change rather than when it is spent, a kept
   Program's counted runs lost with each template, the JIT's fixed cost
   on a short first run, and Typescript's 11% more compiles.
   *Measured* at a05282ade, before the called-often rule and the
   learned recompile go (the call path's F4, which changes the
   compiles' counts), each variant by v8bench's flags alone: on the
   Ryzen 5 3600, each process on six of its logical CPUs, medians of
   three; compiles and the runtime goroutine's compile time from
   `-jitreport -jittier` on the Threadripper PRO 9985WX over the same
   runs. In ms, the sums of the benchmarks' first runs and of their
   later runs' medians, or a suite's whole:

   | | V8 first / later | Octane first / later | AWFY | ssr FirstRender / Render | Web Tooling |
   |---|---:|---:|---:|---:|---:|
   | interpreter | 205 / 192 | 5,438 / 5,374 | 51,622 | 34.0 / 215 | 37,978 |
   | budget 400, on the spot | 138 / 73 | 3,246 / 1,727 | 12,481 | 46.5 / 137 | 52,879 |
   | budget 3,000, on the spot | 154 / 95 | 3,108 / 1,989 | 12,478 | 42.5 / 147 | 45,810 |
   | budget 400, background | 126 / 72 | 2,637 / 1,645 | 12,371 | 42.3 / 126 | 51,181 |
   | budget 3,000, background | 147 / 91 | 2,807 / 1,972 | 12,799 | 39.8 / 160 | 45,398 |
   | no baseline tier | | 3,224 / 1,717 | | 46.7 / 136 | 51,838 |
   | no restart at a cache's change | | 3,429 / 1,667 | | | 54,333 |

   Compiles, budget 400 to 3,000 on the spot: the V8 suite 150 to 95,
   Octane 1,679 to 1,084, AWFY 344 to 286, ssr 191 to 80, Web Tooling
   7,825 to 4,331, and the goroutine's compile time on Web Tooling 5.5
   to 2.6 s (in the background 2.8 to 0.8 s). The fresh suite's first
   runs, interpreted, budget 400 and 3,000: a kept Program 101, 77 and
   101 ms, its render 113, 93 and 114; a bundle evaluated anew 206, 327
   and 233, small scripts evaluated 329, 378 and 351, each template's
   counted runs beginning again at zero. The JIT's fixed cost on a short
   first run: DeltaBlue's 4.7 ms interpreted, 7.3 with the JIT, 6.2 at
   3,000 or in the background; FirstRender 34.0 against 39.8 to 46.5.
   *Decided* by the project's owner: the budget stays at 400 for now --
   there is no middle tier, and the optimizing tier is not yet strong
   enough for 3,000's later compiles (the V8 suite 14% and Octane 5%
   slower at it, Web Tooling 13% faster). Baseline code for a bundle's
   few-times functions earns nothing measured (level on ssr and Octane,
   Web Tooling 2% faster without the tier) and the budget's restart at a
   cache's change pays (without it Octane 3.5% and Web Tooling 2.7%
   slower, with 9 to 22% more compiles): neither is changed. What a
   bundle evaluated anew loses -- each evaluation's templates start their
   counted runs from zero -- V8's compilation cache would keep (a script
   evaluated again from the same source reusing its compiled templates,
   with their feedback and counted runs); it is not built at this stage,
   since it helps only code evaluated again from the same source, not
   the JIT's own work, and a host can keep a Program instead.
4. **Background compiles' preparation,** bounded by the inliner's own
   budget in its order. *Done.* The walk that gathers a background
   compile's callees takes them in the inliner's order (`ssa.InlineRank`)
   while the inliner's bounds admit them (`jitWalkBudget`), offering no
   call the inliner finds too seldom (`ssa.TooSeldom`) nor a callee the
   build refuses for a program the walk has (`refusedByProgram`); a
   callee past the budget is prepared, not gathered, and the build does
   not inline it ("not inlined: not gathered"). Counted with `-jitreport -jitbackground`
   (three runs of Web Tooling's typescript): callees gathered 126,115 to
   158,259 before, 10,263 to 10,814 after; taken 6,477 to 7,837 before,
   5,828 to 6,068 after; 409 to 510 not inlined for want of a gather, no
   compile missing a callee; Octane's suite 91 not inlined. V8-like:
   TurboFan's serializer for concurrent compiles gathered what its
   inlining would need and the inliner inlined nothing it lacked; here
   the walk gathers by the inliner's own order and bounds, which the
   callees the build turns away for their programs spend too, so that it
   may stop short of one the build would inline. The goroutine's time
   preparing and the compiles' cost are to be measured as it lands.
   Open: some 8% of typescript's background inlines not made for want
   of a gather (409 to 510 of some 6,000), which the walk could reach
   only by deciding as the build does, of the build's own program of
   each callee and the site's resolved answer -- the runtime's programs
   lowered for inlining are not the build's, and judged by them the walk
   refused 343 callees the builds took. Left: item 13.
5. **Calls native code still leaves to Go:** *Done.* The plain
   handlers' `new_w` enters an optimized base constructor by the bridge,
   its object made first, as the owned handlers' does; a construction's
   level, and one that keeps its arguments, makes its frame of the
   handlers' whole where it calls them (`levelFrame`); a call with more
   arguments than its callee keeps stays native but under
   `WithNodeQuirks`, where `f.arguments` reads them ("left: kept
   arguments"); jitIn's frame may be in any block Go has made; and a
   call from an inlined callee's frame, which jitIn makes, is no longer
   counted as missed. Projected, counted at 821b5e111 with `-jitreport`:
   of Go's entries of optimized code, 3,910 of Havlak's 4,897 and 2,366
   of Typescript's 9,414 constructions; "missed: inlined frame" 9,011 in
   a run of Typescript, 107 of Havlak; jitIn's "left: other" 10,851 in a
   run of Typescript. Counted after it, on an AMD Ryzen Threadripper PRO
   9985WX: Havlak's Go entries of optimized code 4,897 to 1,268
   (constructions 3,910 to 207), "missed: inlined frame" 107 to 0,
   "left: other" 1 to 0; Typescript's Go entries 9,375 to 6,973
   (constructions 2,443 to 294), "missed: inlined frame" 9,017 to 0,
   "left: frame block" 712 to 0, "left: other" 11,019 to 0,
   `call_method_w->function` calls of Go 46,290 to 33,132, code judged
   slow 15 to 12; ssr `Render`'s "left: other" 37 to 0 and "left: frame
   block" 20 to 0. Left, as follow-ups: an object literal made natively
   inside a construction the code now runs natively, which leaves for Go
   at its `new_object_lit` (Web Tooling's babylon, 14,611 such exits a run
   to 29,214; since none, the literal planned from its site's root --
   `literalRootMoved`); and host-only callees -- lodash's createCtor and
   createHybrid (`Vr`, `Jr`, 190 and 126 entries a run), Babel's
   `reference`, lebab's `leave`, terser's `push_uniq` -- which native
   callers now reach through jitIn rather than by a call of Go that
   compiled them as callees, so that they are refused as host-only, to be
   reached through jitIn natively rather than refused (counted with
   `-jitreport -jitheld` on an AMD Ryzen Threadripper PRO 9985WX).
   Timed as it landed, with items 2 and 10, on the project's Ryzen 5
   3600: item 10's *Done*.
6. **Hygiene:** retired code closed where its last level ends, a
   test-build check of the pins' order, the background test's count
   bounded by its compile's arrival, the realm kept per level for one
   code called from two realms, a baseline compile's work counted,
   leaf calls made without a frame counted; and whether background
   baseline installs should make room through the optimizing tier's
   routine where on-the-spot batches use the baseline tier's (to be
   checked, and fixed on its own if wrong). Typed baseline code
   flushed when unused: closed in 4591ffc63. The background installs:
   checked, already made room within the baseline tier's own bound
   (b6913ad5e). The pins' order: checked in the tests at every pin and
   unpin (`pinsCheck`). The retired register entries' cost: walked for
   once a run they were found used among has ended (`usedAtTop`), where
   every end of a run had walked for each -- Web Tooling's esprima 9% of
   its CPU in `jitRegCloseRetired` with the JIT, now below pprof's
   threshold (Threadripper PRO 9985WX). Retired code closed once no
   level is in it, not with the run (`regUnpinLeft`). Left: the realm
   kept per level, and the leaf calls' count, a choice for
   timing. Done since: the background test bounded by its compiles'
   arrival, and the baseline compile's steps counted (`Stats.Steps`).
7. **Call feedback** (*closed*): what the handlers meet at a call read
   by the next compile (`closureCode`'s `jitCallFB`), V8-like but four
   functions a site where V8's call feedback holds one; an inlined
   polymorphic call's miss made as a generic call where its feedback is
   generic (`polyThrough`); learned targets shared across a site's copies
   (`abi.GoCallState`'s `JITInSeen`, a pointer into the site's slot).
   Timed with the round that landed it, against main on the project's
   Ryzen 5 3600 at four placements: with the JIT, the micro-benchmarks
   1.001 by the geometric mean, the V8 suite 0.0%, Octane +0.4%, Are We
   Fast Yet -0.2%, Web Tooling -0.9% steady and -0.1% first; without it,
   1.002, +0.1%, +0.8%, +0.1%, -0.3% and +0.1%.
8. **The micro-benchmarks the JIT runs slower than the interpreter,**
   each profiled and grouped by cause. *Counted again* over the 496
   micro-benchmarks, each in fresh processes, in time and in user
   instructions (the JIT's over the interpreter's, a Threadripper PRO
   9985WX): 0.33 and 0.31 by the geometric mean. The JSON rows, whose
   work is Go's in both builds and within 1% in instructions, run up to
   1.27 in time as the linker places that code: `json_parse_strings` is
   0.99 in one build of the JIT and 1.20 in the next.
   - *Closed since the last map:*
     - an object pattern's rest, made by its source's layout in native
       code (mir's `restMake`): `object_rest` 1.14 to 0.81,
       1,903 instructions to 525, and 1,741 to 985 in the interpreter;
     - BigInt operators of two values and of results kept, by the BigInt
       leaf: `typed_i64_read` 6,123 instructions to 5,342 against the
       interpreter's 5,718, `stale_site_bigints` 1,527 to 1,293 against
       1,798, `bigint64_pow` 746 to 594 against 1,247;
     - a generator's delegation and its slow resumptions kept in one run
       (`regWholeRuns`): `generator_delegate` 1.24 to 1.03, 297,672
       instructions to 240,405, and 266,148 to 229,688 in the
       interpreter; `async_call` 1.23 to 0.92;
     - an operator on an object, and a comparison of any kind of object, by
       the comparison's native routine (docs/calls.md, "The native Call"),
       which finds the method and calls it natively, as V8's Add builtin
       (`NonPrimitiveToPrimitive_Default`) does. Instructions an operation,
       the interpreter's, before and after: a `valueOf` that stores 1,876,
       3,502 and 884; a class's 2,097, 1,925 and 423; a
       `Symbol.toPrimitive` 2,695, 4,411 and 260; a string's addition of a
       `toString` 2,286, 3,634 and 959; the difference of two Dates 4,813,
       7,311 and 373; `-x` 1,764, 4,583 and 888; `x++` 1,895, 4,664 and 897;
       `stale_site_objects` 1,225, 1,372 and 280;
     - numbers at an operator's site that met an object before, which went
       to the operator's routine for every pair, by the comparisons' test for
       two numbers before the call (ssa's `operateNumbers`;
       `stale_numbers_objects`);
     - by other work, found level when profiled:
       `map_from_entries_permuted`, `prop_delete_last`,
       `weak_map_delete`, `json_stringify_getters`,
       `local_append_read`, `typed_u64_read`, `set_proto_fresh`.
   - *Slower in a process's first run alone,* the compile's cost, and
     faster from then on: `string_pad_surrogate_joins` 1.72, then 0.92,
     `string_pad_unicode_prefix` 1.11, then 0.71,
     `array_map_tail_args` 1.37, then 0.77.
   - *Still open, by cause* (time, instructions):
     - a throw from a callee jitIn entered, ending in Go (`jitInEnd`):
       `try_throw_callee` 1.42, 1.30;
     - an object added to a property or an element (`o.t += x`,
       `a[i] += x`): one register instruction reads, adds and writes, and
       its operator is not yet its routine's: 5,129 and 5,384 instructions
       against the interpreter's 2,374 and 2,607;
     - an operator on objects that convert to BigInts: Go's once both are
       converted, 3,940 instructions against 1,995; and one whose method
       answers a string of digits, whose conversion to a number is Go's;
     - a callee's object literal with a computed method and a getter, 1.4
       times the interpreter's time, and its class expression, 1.3, which
       no row counts by themselves either: not profiled yet;
     - the per-call work of a call of Go from native code (`jitGoDirect`,
       `jitRegGoCallMadeOf`, the levels' walk), F3's follow-ups:
       `subclass_fresh` 1.13, 1.14; `construct_new_target` 1.04, 0.99;
     - what is left of the async rows' awaits: `async_generator` 1.07,
       1.04, `async_chain` 0.90, 1.05;
     - a generator that a built-in steps from Go, each step's frame
       copied and set as native code's top (`nativeSetTop`):
       `typed_from_iterable` 1.09, 1.06;
     - the tier's checks at Go's calls of a comparator:
       `typed_i64_sort` 1.07, 1.04. Of the 17 operations more a
       comparison takes, its entry from Go is 28 and the feedback
       dispatcher's `ret`, which counts the run and its work against
       the tiers' budgets, 13, the comparator's own body 25 fewer;
     - more instructions in no more time, and left as they are:
       `string_switch_large` 0.36, 1.11, `string_build_large1` 0.99,
       1.12.
9. **The comparison's residue:** `relational_objects` about 5% over
   the one loop's base, from the `In` words' extra load. *Stale:* the
   JIT now takes 97 ns, below the 107 ns it was measured at.

10. **The optimizing tier's code against Maglev's** (DeltaBlue's list,
    "Follow-ups after the baseline tier's first landing"): values stored
    for exits and loaded again, where V8's frame states are the
    deoptimization data's metadata and nothing is stored at an exit;
    property reads made again though nothing between could change them,
    which TurboFan's load elimination and Maglev's known node aspects
    reuse; an inlined `push`; a prototype given a layout of its own as
    it becomes one (V8's `JSObject::OptimizeAsPrototype`), so that its
    chain takes a validity cell; and arrays as escape analysis's
    candidates, as V8's escape analysis takes them: an array of a size
    known when compiling (`new Array()`, `new Array(n)` for a constant n
    up to 16, `new Array(a, b, ...)`, a literal), left unmade while each
    of its uses is an element's load or store at a constant index, a
    load of an array of one or two elements at any index, a map's check
    or a frame state, made at the exits that need it; a pushed or
    popped array, as DeltaBlue's `elms`, is made, as in V8. Built
    because general code makes such arrays -- pairs, small tuples,
    destructured results -- whatever a suite shows; the suites measure
    its cost, not whether it is built. Landed, part by part:
    - *A prototype's layout of its own:* an object becoming a prototype
      of a second object, and each object on its chain, takes a layout of
      its own (`optimizeAsPrototype`), so that a compile takes the chain's
      cell with no layout changed (`jitStableCell`); one used once takes
      none. V8-like: V8's
      `JSObject::OptimizeAsPrototype` gives the object a prototype map of
      its own, and also normalizes one it expects methods added to into
      dictionary mode, which `MakePrototypesFast` undoes at an inline
      cache's first use of the chain; here a loose layout stays loose
      until a cell is first taken for its chain (`chainCell`), which makes
      it fast then, an object with no layout is given one then, and a
      prototype used once is left as it is, the first object made on it
      keeping it in its table: V8 copies the map of a fresh literal
      `Object.create` is given at every turn, which here had made
      `scope_chain` 14% slower.
    - *Loads found again, and an inlined `push`:* a read of several
      shapes whose object's shape is known is that shape's read; a
      property addition along one transition keeps what was known of the
      other properties and knows the value it stored; a number a load
      finds is its unboxing; a megamorphic read is the one before where
      no write or call is between, as TurboFan's load elimination keeps
      what Maglev's known node aspects keep; an inlined `push` or `pop`
      kills its receiver's elements and length alone, and a later one
      checks no receiver known to be an Array, stores a number with no
      pointer word, and makes no result nothing reads.
    - *A call's state as metadata:* a native call's description names
      where each value of its state is after the call -- a spill or
      save, a constant, the slot an unwritten value was loaded from, a
      keep cell of the context -- and the call stores a record only of
      what is nowhere else, as V8's frame states are deoptimization
      data and nothing is stored for them; a keep cell's address is
      read from the context, in no register. V8-like: V8's safepoint
      tables and deoptimization data describe registers and stack
      slots of one frame; here the frame's values are in the VM's
      stack, the context's spills and its keep cells, which the
      description names instead.
    - *Arrays in escape analysis:* an array of a length known when
      compiling, as above, left unmade while its uses are reads and
      stores at constant indexes within its length, its length, reads
      of an array of one or two elements at any index, and frame states;
      a hole read as undefined under the no-elements protector; made at
      the exits that need it, holes included, and where it escapes,
      partly where it escapes on a path alone.

    *Done.* Measured with items 2 and 5, on an AMD Ryzen Threadripper
    PRO 9985WX (placements, `-k 4 -parallel`, against 94d399805): the
    V8 suite with the JIT 3.2% faster (DeltaBlue 8.7%, EarleyBoyer
    7.1%, Splay 4.1%, Richards 3.2%), without it 0.6%; Octane with the
    JIT 1.2% (DeltaBlue 8.8%, PdfJS 8.5%, Richards 5.9%, EarleyBoyer
    5.7%, Gameboy 3.5%, Box2D 2.7%, Typescript 2.0%); Are We Fast Yet
    with the JIT 1.7% (Json 5.2%, Bounce 4.8%, Towers 3.3%, CD 2.5%,
    Havlak 2.4%, List 2.3%); ssr with the JIT 14.6% (`Render` 19.2%,
    `FirstRender` 2.6%); Web Tooling with the JIT 8.5% (babylon 62.3%,
    prettier 22.8%, source-map 12.5%, uglify-js 10.1%), without it
    1.1%; the micro-benchmarks' geomean 0.971 (`array_fresh_pair` 77.4
    to 1.7 ns, `array_fresh_param` 38.8 to 0.9 ns; the arrays' own
    `escape_array_*` rows 1.0 to 1.6 ns with the JIT, 62 to 266 ns
    without); compiles (`-jitcompile 30`) PdfJS 0.4% and Mandreel 1.3%
    and Gameboy 1.1% longer, zlib 5.8% shorter. Timed as it landed,
    with items 2 and 5, on the project's Ryzen 5 3600 (placements,
    against 8a5d6708d): with the JIT, Web Tooling 3.9% faster (babylon
    about 51% in the first slot), ssr 13.5%, the V8 suite 1.3%, Are We
    Fast Yet 0.7%, Octane 0.6%; without it, the suites level; the
    micro-benchmarks' geomean 0.974 with the JIT and 0.998 without,
    none 3% slower at every placement but `int_to_string_uncached`
    with the JIT, about 3% (item 11), a listed cost of the landing.

11. **A register held across a loop's calls for a value the loop
    never reads:** *Done.* The scan gave a free register to such a
    value, and the loop's calls of Go saved and restored it at every
    turn, where a value spilled whole, a parameter at its own slot,
    costs nothing there: `int_to_string_uncached` was about 3% slower
    with the JIT once a call's keep cell took no register (a call's
    state as metadata, item 10), freeing the one its parameter's load
    then held through the loop. The scan now weighs, as it places an
    interval in a free register, the saves at the calls it lives
    across -- a store and a load at each, weighed as the call's block,
    a load alone where a native call reads back what the frame holds,
    and only of calls that run on every turn of their innermost loop
    (`everyTurn`) -- against its cost in a slot, and spills it whole
    where the saves cost more (`callSaves`). A call on a branch some
    turns take -- a megamorphic cache's miss, Go's read on a branch of
    its own -- is not counted, its frequency not known: counted at its
    loop's weight, `mega_late`'s four such calls had sent the values
    every turn reads to their slots (its loop's spill-slot loads 58 to
    78, 5.4% slower with the JIT on a Ryzen 5 3600). Weighing such
    calls by a frequency -- a cache's miss marked seldom run
    (`ssa.Block`'s `Deferred`), or a call's counted frequency -- is
    open. V8-like: V8's allocator splits a live
    range at each call, where every register is the call's, and
    spills it there, a parameter to its incoming stack slot; here the
    calls save the registers live across them, and an interval whose
    saves cost more than its slot is spilled whole. Counted over the
    suites' compiles (amd64, the stretches but cold paths and exits):
    the spill slots' stores in the code fewer in every suite (Octane
    58,056 to 53,860, Web Tooling 153,589 to 131,661, the
    micro-benchmarks 14,362 to 10,344, ssr 2,278 to 1,983, Are We Fast
    Yet 5,052 to 4,671, the V8 suite 2,407 to 2,397), their loads 0.5%
    fewer in Octane and 8.5% in the micro-benchmarks, 1 to 3.4% more in
    Web Tooling, Are We Fast Yet, the V8 suite and ssr. Its compile
    cost, accepted with the compiles' totals level, is item 12.
12. **The allocator's scan after item 11:** a listed cost. On the
    project's Ryzen 5 3600 (`-jitcompile 10`, Octane's Typescript,
    Mandreel, zlib, PdfJS and Gameboy, against the code before item
    11, before calls were judged by their loops' turns) the scan takes
    1.4 to 17.4% longer (PdfJS 11.7%, Gameboy 17.4%), the saves 2.9
    to 8.9% shorter, the uses phase level (-0.9 to +2.5%), the
    compiles' totals -0.3% to +2.6%; accepted by the project's owner
    with the totals level. The scan's steps are fewer
    (`mir.Times`' Steps); its added time is the intervals the rule
    spills taking the slot path (315 a run of Gameboy's compiles,
    1,742 of PdfJS's) and the saves' test of each interval placed in a
    free register, inlined (`callSaves`' `across`). Before that test
    was inlined, and while the weighing sat in `allocate`'s body, the
    scan took up to 37% longer and the uses phase up to 12%, its steps
    the same: `allocate`, some 1,800 lines, sits near the compiler's
    size for a large function, past which none of its calls of more
    than a few nodes is inlined (`TestAllocateInlinesItsCalls` now
    holds them inlined), and the compiler's code for it moves with any
    statement added to it -- an unused call before the scan alone
    changes the uses loop's code in 51 of its 241 lines. If its phases
    are to be kept apart from each other's changes, the root fix is the
    uses walk split out of `allocate`, its closures (`use`, `spend`,
    `laterState`, `member`, `useState`) made a state's methods.
13. **A snapshot's questions six callees deep:** *Done.* A background
    compile's snapshot missed a question its build asked of a callee six
    callees deep -- Intrinsic(4) in Box2D's MakeNewWorld, Intrinsic(15) in
    RayTrace's renderScene, Accessor(1) in one of Typescript's functions,
    3 of Octane's 738 (`TestJITSnapshotOfNoProgram` with
    `QUICKJS_JIT_CORPUS`) -- and the compile was built on the runtime's
    goroutine. The snapshot asked callees to a fixed depth of 6
    (`jitSnapDepth`), set when the builder inlined five deep, which stayed
    when the builder came to inline fifty (V8's kMaxDepthForInlining); it
    now asks one past `ssa.InlineDepth`, what it asks still bounded by the
    gather's walk in the inliner's order and budget (item 4). Counted
    after it: Octane's misses 3 to 0
    (`TestJITBackgroundSnapshotAsksAsDeepAsInlined` pins a chain of eight
    callees); on a Threadripper PRO 9985WX, the runtime goroutine's time
    preparing background compiles level (Octane 131 to 132 ms a run, Web
    Tooling's typescript 241 to 238), its time installing them lower
    (typescript 58-67 to 28-30 ms, babel 55-59 to 25).
14. **The loop passes' cost per value:** the loops' changes (rotation, the
    peeling decision, the boxes sunk past a loop's header) made
    Mandreel's compiles' optimization 9.4 to 11% longer than at
    a7e053458, its build 8% (`-jitcompile 10` on a Ryzen 5 3600, two
    sessions; at the round's end, on a Ryzen 9 9950X3D2, 9.7% and 7.1%,
    the whole compile 6.5%), against 4.8% more
    values Optimize leaves, 6.0% more blocks, 5.5% more values over its
    rounds (2.35 rounds a compile either way), and of mir's steps
    liveness 12.8% and the saves 26% more. By commit, on a Threadripper
    PRO 9985WX: rotation took Optimize 15% longer for 13% more values
    over its rounds, in step with its code; the peeling decision left it
    8.6% over the base for 5.5% more values, some 3 points past the
    work; the boxes sunk past the header 2.3% more with no value more.
    A CPU profile of a
    thousand repeats of each compile (`pprof -focus=jitRegCompileRepeat`)
    puts the rest where a pass walks frame states and blocks rather
    than values: rewriteChain 38% longer, Optimize's own walk 33%,
    sinkLoopBoxes twice as long (its uses' classing and markedLoops'
    walks), keepAcrossStores' liveAcross 13%, shadowMerges 31%,
    compactValues 37%; knownFacts, intPhis and removeDead in step with
    the values. Testing a value's op before sinkLoopBoxes' candidate
    lookup changed nothing measurable. Counted by value below, the rest is
    the code the rotated loops add and what single commits cost.

    *Measured per value* (`-jitcompile 200`, which now counts the values
    each build made: two revisions' runs of a program compile different
    functions and values, Mandreel 100 compiles and 78,737 values at
    a7e053458, 103 and 86,863 at the branch's base; a Threadripper PRO
    9985WX), the optimizations' microseconds per thousand values built,
    at a7e053458, the peeling decision's parent (872f2aa19^), the peeling
    decision (872f2aa19), the sinking past the header's parent
    (90c2976d2^), the sinking (90c2976d2) and the branch's base:

    | program | a7e053458 | 872f2aa19^ | 872f2aa19 | 90c2976d2^ | 90c2976d2 | base | over a7e053458 |
    |---|---|---|---|---|---|---|---|
    | Typescript | 242.9 | 256.9 | 254.9 | 254.7 | 259.5 | 261.5 | +7.7% |
    | Mandreel | 148.0 | 158.9 | 158.2 | 156.5 | 163.8 | 164.1 | +10.9% |
    | zlib | 152.3 | 158.2 | 157.1 | 154.3 | 159.3 | 159.6 | +4.8% |
    | PdfJS | 322.2 | 337.3 | 341.1 | 344.6 | 352.0 | 354.6 | +10.0% |
    | Gameboy | 162.9 | 155.6 | 159.6 | 160.3 | 164.9 | 166.9 | +2.5% |

    The peeling decision is neutral per value: it makes 6% (Mandreel) to
    18% (zlib) fewer values at the same time each. The sinking past the
    header adds 1.9 to 4.6% a value on every program (`sinkLoopBoxes`
    and `markedLoops`, some 3% of the optimizations' time at the base).
    The rest, 3 to 7% a value, came before the peeling decision, spread
    over many passes (`simplify`, `unboxPhis`, `rewriteChain`,
    `intPhiUses`, `knownFacts`, `truncInts`, `removeDead`), each some
    percent.

    *By instructions,* counted in the process around `ssa.Optimize`
    alone (a scratch build reading the thread's counter before and after
    it, `GOGC=off`, `GOMAXPROCS=1`; two runs agree to 0.01%), a value
    built:

    | program | a7e053458 | 872f2aa19^ | 872f2aa19 | 90c2976d2 | 7152fa5f4^ | 7152fa5f4 | base | over a7e053458 |
    |---|---|---|---|---|---|---|---|---|
    | Mandreel | 1,435.6 | 1,475.7 | 1,473.6 | 1,491.6 | 1,492.7 | 1,527.2 | 1,527.2 | +6.4% |
    | PdfJS | 2,447.9 | 2,446.8 | 2,467.0 | 2,502.7 | 2,505.6 | 2,526.6 | 2,532.0 | +3.4% |
    | Typescript | 2,510.0 | 2,533.3 | 2,521.0 | 2,545.0 | 2,546.6 | 2,602.9 | 2,604.5 | +3.8% |
    | zlib | 1,218.2 | 1,218.2 | 1,256.5 | 1,258.2 | | | 1,262.5 | +3.6% |
    | Gameboy | 1,646.6 | 1,639.7 | 1,639.9 | 1,680.2 | | | 1,682.8 | +2.2% |

    Past the sinking, of the commits to the SSA passes only 7152fa5f4 (a
    leave for a compile keeps a peeled loop peeled) moves the count:
    Mandreel 2.3% and Typescript 2.2% a value more, over 3.7 to 6.6% more
    values, for the loops it keeps peeled -- Mandreel's run 1,627.7 to
    1,335.6 ms (-18%), PdfJS's 8% fewer cycles, Typescript's 1% -- a
    cost accepted for what it buys; without it Mandreel is 4.0% over
    a7e053458. Every program is so within 5% by instructions. The
    sinking's walk of each header's loop folded into `markedLoops`'
    walks saves 0.3 to 0.8% a value but changes code (`compilediff
    native`, 29 of Octane's compiles): where a loop is entered past its
    header, the loops' nesting `markedLoops` records is not each walk's
    blocks, and more boxes sink into loops. The walk kept exact, its
    blocks stamped and listed rather than a table cleared and every
    block looked at for each header, saves under 0.1%. Neither landed.

    The time a value grew about twice as much as the instructions. By
    the thread's counters around `ssa.Optimize` (none multiplexed),
    a7e053458 against the base: Mandreel 646 to 704 cycles a value
    (+9.0%) for 1,437 to 1,528 instructions (+6.4%), 9.3 to 10.4
    mispredicted branches (+12%), 3.3 to 3.7 L2 data misses (+12 to 19%
    over two runs), L1 misses +6.5%; PdfJS 1,408 to 1,511 cycles (+7.3%)
    for 2,451 to 2,535 instructions (+3.4%), 24.3 to 26.5 mispredicted
    branches (+8.8%), the L1 and L2 misses the same. At some 18 cycles a
    misprediction the instructions and the branches account for the
    cycles, with Mandreel's L2 misses. Sampled by L2 miss, Mandreel's
    growth is spread over the passes (`removeDead`, `liveBits`,
    `truncInts`, `rewriteChain`, `unboxBigPhis`, the sinking's walks,
    each a few percent of it), none a structure grown or a table that
    replaced a slice. Diffuse.

    On the Ryzen 5 3600 (`-jitcompile 10`, three rounds, medians,
    a7e053458 with the value counts against the base's tip of this
    round), a value built: the optimizations +6.3% on Mandreel, +6.0% on
    PdfJS, +5.6% on Typescript, +4.4% on zlib, +3.1% on Gameboy, each
    within a tenth; the build +3.3%, +7.2%, +12.1%, +6.7% and +4.7% --
    Typescript's build past a tenth, outside this item's passes, an
    item of its own; the backend's phases -0.4% to +14.2% (zlib's, for
    18% fewer values); the whole compile +2.5% to +7.7%. The item is
    closed: its passes' cost within 5% by instructions but for
    7152fa5f4's accepted one, within a tenth by time.

    *Counted again* after stage 7's steps B and C, the same way but a value
    counted as `Optimize` is given it, over a7e053458:

    | program | a3b5ff3bf | with step B | with step C | the loops looked for when asked |
    |---|---|---|---|---|
    | Mandreel | +10.5% | +10.5% | +3.6% | +1.2% |
    | PdfJS | +6.2% | +6.0% | +6.7% | +4.3% |
    | Typescript | +5.5% | +5.0% | +5.1% | +3.6% |
    | zlib | +5.0% | +5.1% | +5.1% | +3.2% |
    | Gameboy | +5.7% | +5.7% | +5.8% | +2.9% |

    Of the twelve commits to the SSA passes since 7152fa5f4^, one had
    grown them: item 17's (B'), 4d1800d69, 1.5 to 2.9% a value on every
    program for code it left as it was. `unboxPhis` listed the unboxings
    of phis and found the loops they are in at every round, for a
    question few rounds ask. It now looks at the first candidate that has
    no other reason, and makes the same code (`compilediff native`, the
    V8 suite, Are We Fast Yet, ssr and the micro-benchmarks compile for
    compile, Octane but for the one compile the base's two runs differ
    in). Of the others 08b33c83e (item 15) adds 0.5%, the rest within
    0.3% each.

    *Typescript's build, a stated cost* (the owner's decision of
    2026-12-20). The build's own instructions a value built, counted in
    the process around it (the feedback's setup, `ssa.BuildInAt`,
    `jitRegShape`), are 4,279 at a7e053458 and 4,750 at the round's tip
    (+11.0%; 887M to 988M a run, for 207,314 and 207,908 values), Mandreel
    +4.2%, PdfJS +3.1%, zlib +7.5%, Gameboy +4.0%. By bisection over the
    286 commits: the peeling decision (872f2aa19) +3.8% a value but fewer
    instructions a run, for 6% fewer values; the builder's cost a value
    flat on a given mix of compiles (4,440 at 872f2aa19, 4,446 some 150
    commits later); the tiering budget's rules -- a cache's change of
    state raising the budget counted from it (0b462d923, 4,446 to 4,570)
    and a return charging its position plus one (c3a0a0b07, to 4,675) --
    compiling later, with more feedback, and inlining more (3,031 to
    3,233 callees, 113,667 to 121,000 instructions of them), an inlined
    callee's build dearer a value; and the native call of a keyed read's
    getter (c38d59647, +1.6% a value, +1.0% a run), which Web Tooling's
    re-exports' getters run on. Typescript's own run gains nothing from
    c3a0a0b07 (+0.6% instructions). The owner accepts the build's 12% a
    value as the price of those rules and that path.
15. **A loop's counter typed from its start, step and bound:** an
    int32 step (`OpAddI32Ov`, `OpSubI32Ov`) exits where it overflows
    even where the loop's test proves it cannot -- `for (i = n1; i >= 0;
    i -= 1)` keeps i in [-1, n1]. TurboFan types such a phi from its
    initial type, its increment and the bounds the loop's conditions
    give (`Typer::TypeInductionVariablePhi`, turbofan-typer.cc, with
    `LoopVariableOptimizer`), and a phi of a Signed32 range then needs
    no overflow check. Ours types the phi from its arguments' forms
    (`intPhis`) and keeps the check. *Done* (`inductionSteps`, after
    the facts' walk; internal/jit/README.md): a step by a constant whose
    operand a comparison on an edge dominating the step bounds -- a loop
    tested at its header -- or whose header phi every value of which is
    bounded on its edge in, by a constant or a comparison -- a loop tested
    at its end -- exits nowhere, a comparison of doubles of the counter's
    number counting as the int32's. Asked at the step, not typed on the
    phi as TurboFan does. A counter code for on-stack replacement takes
    in from the interpreter is bounded by nothing, and keeps the check;
    so does a step made before its loop's test (`j-- > 0`, whose `j` may
    come in as -2**31) and one a bound by any int32 leaves no room for
    (`i += 2` by `i < n`). It changed 220 of Octane's 2,518 compiles, 10
    of Are We Fast Yet's 618 and 232 of the micro-benchmarks' 1,976
    (`compilediff native`); `jitdiff` over every suite flags nothing but
    Crypto's `bnCompareTo`, whose state flips between two runs of one
    build. Timed on the Ryzen 5 3600 (four placements, with the JIT): the
    micro-benchmarks 0.997 by the geometric mean, `try_finally` -15.1%,
    `math_clz32` -12.6%, `loop_elements` -12.5%, `array_for` -11.6%,
    `string_charcode_custom` -10.9%, none slower at every placement but
    `append_keep_each` (+5.8%, its compiles unchanged and its
    instructions the same: placement); the V8 suite +1.0%, all of it
    Splay's 0.7 ms (its instructions and cycles the same), Octane +0.6%,
    Are We Fast Yet -0.1%, DeltaBlue -2.1 and -3.2%; the compiles
    (`-jitcompile 10`) a value built -1.0% to +2.8%, the optimizations
    -0.7% to +2.5%.
16. **A loop's accumulator moved at its back edge:** the allocator's
    pairs of a phi and an input (`allocate`'s join) are checked with
    closed intervals, so a header's phi and the value computed from it
    at its last use always overlap (the value starts where the phi
    ends) and never group. Where the value also feeds a loop's exit
    phi -- a rotated loop's sum, asm_dot's -- it joins the exit phi's
    group instead, and the back edge carries a move (`movapd` and the
    three-operand `vaddsd` in asm_dot's loop; its time unchanged on
    average over the JIT's code placements). V8 bundles a phi with the
    inputs whose half-open use intervals do not meet
    (`BundleBuilder::BuildBundles`, `LiveRangeBundle::TryAddRange`,
    register-allocator.cc), an input used at start ending where the
    instruction's output begins; x64's AVX float operations do not mark
    their left input used at start (`VisitFloatBinop`), so V8 would
    not bundle this case either. Before an at-start rule for such pairs,
    each emitter is to be checked for a result written before every
    operand is read (lowerings of more than one instruction), which
    must keep the closed rule. *Done:* a phi and an input made of it
    at its last use join one group where they meet at that position
    alone and the input's operation may take the dying operand's
    register (mir's `reusableOperands`, the list the scan frees a dying
    operand's register at the result's start by, and the checker
    allows): `allocate`'s `touches`. TestJITAccumulatorOps runs every
    such operation as a loop's accumulator, either operand, its answers
    the interpreter's; TestMirAccumulatorsShareRegisters holds those
    loops to no move on their edges. asm_dot's loop has no move in the
    current code (amd64's SSE `addsd` in place, arm64 alike). Moves on
    the edges inside loops, of the compiles' code: the micro-benchmarks'
    542 to 458, Are We Fast Yet's 91 to 83, Octane's 2,239 to 2,202,
    V8's 122 to 119, spills unchanged. Worse: try_throw's entry edge,
    run once an entry, a swap of three moves (its loop's moves 3 to 2:
    two phis take the counter's value, the caught e's joined the sum's
    group); box2d.js:288's two branches into a merge of two doubles,
    two moves each, whose group's register a joined group took. The
    group pool grows once, by four times the members, at its first
    overflow: a sum carried through 400 loops in a row is one group of
    1,424, its hints phase 381 KB where it was 283 KB (733 KB with
    Go's growth). On a Ryzen 5 3600 (JIT, four placements, over item
    17): micro 0.999 by the geometric mean, none 3% slower at every
    placement, try_throw -12.2%, async_busy -10.4%, closure_make -5.0%;
    V8 -0.3%, Octane -0.1%, Are We Fast Yet +0.1%, Web Tooling +0.1%
    steady and -0.3% first; `-jitcompile` per value -1.5 to +1.5%, the
    hints phase +2.3 to +4.8%.
17. **A loop's invariants loaded at an entry into the loop:** a loop
    entered at more than its header -- a function compiled with an
    entry after a call in the loop's body -- merges each value it does
    not change with the entry's load of its slot, a tagged phi, and
    unboxes it at every use: Permute's n1, an element's key at each
    swap, 1.8% of its time after its counter became an int32 (478.7 ms
    with the copy of the first turn peeling had made, 497.6 without, on
    a Threadripper PRO 9985WX), and the unboxings of the loaded
    invariants that made peeling Mandreel's loops cost compile time.
    *Done (B'):* an unboxing inside a loop that leaves to Go is a reason
    to unbox a phi that merges an entry's slot, where every other way
    brings numbers -- through the loop's phis, cycles included -- until
    an entry of the function has failed its speculation
    (`unboxPhis`, `Func.entryFailed`). The slot is then checked once at
    the entry and stays a double across the loop. (A) would count such
    an unboxing only where its site's feedback says it met numbers, but
    no element site records its keys' kinds. (B) would speculate every
    entry's slot to be what the code's own way into the loop made of it,
    without asking for any use: guards with no evidence. (B') is (B)
    narrowed to phis a loop's unboxing uses, with no change to the hot
    handlers, and a failure takes the existing path: the entry is made
    generic. A compile entered only at resumptions makes no number of
    the value itself (Permute's: n1 is its two entries' slots), so the
    other ways are required to bring numbers, not to bring at least one
    number the code made. A failed guard costs one
    deoptimization at each entry of the code that speculated (one in
    `TestJITEntryNumbersFail`), and later compiles do not speculate this
    way. Over every suite, no deoptimization rose; Web Tooling's
    source-map lost one (doQuickSort's first code no longer fails at its
    inlined comparator's subtraction), and the comparator, no longer
    compiled on its own after that failure, is refused for the calls it
    gets outside the sort (host operations, no loop). Alone it had
    slowed Permute 1.9% at every placement on a Ryzen 5 3600: n1's
    double phis merged into the counter's (i = n1), and the box of n1
    the loop's call takes counted against the group's int32
    (`intPhiUses`), so the counter was a double. With that box counted
    neither way (V8 tags a Word32 at a call), measured beside it:
    Permute -1.1% at every placement, Are We Fast Yet +0.1%, micro
    0.999, V8 -0.2%, Octane +0.3%, Web Tooling +0.7% steady and +0.4%
    first, `-jitcompile` per value -0.6 to +0.7%; the fix alone, micro
    1.000, escape_array_rare -23.3%.
    *Open (A'):* a key's kind recorded at each element site, as V8's
    keyed feedback records whether a site's keys were names or elements
    (`FeedbackNexus::GetKeyType`). It would replace the loop-use evidence
    with the site's own. The design, to be built once, as stage 7's step D
    begins:

    - *What is recorded today.* A read's lattice byte has a bit for a key
      that was a string (`abi.ElemSeenKeyString`), set by the feedback
      dispatcher's handler; the JIT takes it for how the read is made,
      not for the key. A key of any other kind that is no number, a
      number that is no index, and every key of a write are not recorded.
    - *What to record.* Two facts for each site, reads and writes alike: a
      key was no number, and a key was a number but no int32 index. That
      a site met indexes alone is then its byte met and neither bit set.
      A read's byte has the room: the string's bit widened to any key
      that is no number, and 0x40, free where no typed array's type is
      recorded, which such a key clears as a string's does now. A write's
      has 0x10 and 0x20 free. A write into an Array records nothing, so
      that its site met is, as now (`KeyedWriteFeedback`), its function
      run to its end.
    - *What it costs the hot code.* Nothing on the path of an index. The
      read's feedback handler tests the key for a number already, and
      only what is none goes on to the string's test, which goes. A
      number that is no index, and a write's key, miss into Go, and Go's
      slow path sets the bit. The plain handlers do not change. The
      feedback handlers of both architectures, the baseline's templates
      and the layout's pads are made again.
    - *What it replaces.* An unboxing of a key at a site that met indexes
      alone speculates, as arithmetic's does: it is a reason for a phi
      that merges an entry's slot, wherever it is. The loop-use rule, its
      walk of the loops and `Func.entryFailed` go. A key that fails the
      entry's guard is recorded at its own site, so that one bad entry
      no longer ends the speculation for the whole function.
    - *Why with step D.* D chooses a value's representation by its uses,
      and an element's key is the use that most often asks for an int32:
      it needs the same two facts at the same sites, and changes the same
      handlers and lattices for a result that was no int32. Step E
      records what arrays hold, not their keys, and shares nothing with
      this.
    - *What it can bring before D.* Counted in instructions, 10 runs a
      tool: with (B') off Permute runs 6.0% more, Gameboy 0.2% and
      nothing else over 0.05%; with (B') speculating even where an entry
      had failed, which is more than (A') would, nothing runs over 0.25%
      fewer. So (B') has what today's code can take, and what is left is
      the evidence's exactness: a function whose one entry failed unboxes
      its keys at every turn, up to Permute's 6% of such a loop.
    - *Gate.* A test each for a key that is a string, undefined, a
      fraction and a negative number, at a read and at a write, in every
      tier; a function with one failed entry whose loop still unboxes its
      key once; Permute level with (B') gone; no deoptimization more in
      `jitdiff` over every suite; the element rows of the
      micro-benchmarks level in the interpreter.
18. **Shapes the caches and code hold strongly:** a property cache, the
    code compiled for a shape and a megamorphic entry held their shapes
    for as long as their functions lived, where V8's feedback holds its
    maps weakly. *Measured* (Threadripper PRO 9985WX): at the end of a
    whole-suite Web Tooling process of eight runs a tool, whose every
    tool's code lives in one bundle, the shape tree has 34,357 shapes
    with the JIT and 33,007 without; with every cache emptied, 22,455
    and 19,213, and the live heap 454 MB instead of 474 and 326 instead
    of 334. The caches hold 19,658 shapes in some 141,000 entries, the
    code nothing past what they do. A process sweeps the tree once, with
    41,000 to 43,000 shapes alive, in 5 to 23 ms. The program's own
    shapes are most of the rest, and what the caches cost is small.
    *What did grow:* the realm's caches for the sites that have given up
    their own, and the JIT's megamorphic cache while its runtime is idle.
    A library function called with an object of a class made for each
    request -- its methods holding the request's data -- kept 971 of
    1,000 finished requests alive without the JIT and 684 to 690 with it,
    whatever the program did after, and keeps 4 now. V8 empties its stub
    caches at every full collection. *Done:* here they are emptied once each of the
    collector's cycles and let go of, but for a weak pointer, as a turn
    ends (docs/register-interpreter.md, "Inline caches and feedback";
    `internal/vm/realm_caches.go`): 4 requests stay without the JIT, the
    shapes each site's own entries hold, and 5 or 6 with it, one or two
    more in the code. A refill costs 800 to 1,000 instructions. With the
    JIT at one thread, by pairs of processes run in turn, the server
    rendering's instructions change by -0.3% (first render, standard error
    0.1) and +0.2% (0.1), refills included, and those of Web Tooling's 18
    tools, 20 runs a process, by -0.1% together (0.1), none up by more
    than its spread. Emptied alone, the caches had cost espree 0.5%: each
    refill of the realm's by a computed key's read, a word looked up in the
    table of keywords, put an entry in the megamorphic cache as well, where
    no site looks for one, and a site's went. Such a read fills nothing
    there now (`fillCacheOf`), which takes 0.8% of espree's instructions
    off. A turn that uses the caches takes 380 to 460 instructions more,
    some 15 ns, to take them back and let them go, and one that does not 30
    to 40. Holding them strongly between turns, for a cleanup after a
    collection to take by one atomic exchange, cost as much. *Not taken:*
    entries that hold their shapes weakly. A weak pointer's read at each
    hit costs the interpreter 0.9% of Richards' instructions and 0.6% of
    DeltaBlue's, and making one 180 ns and 16 bytes. An address compared
    alone, with a check as a shape is made that no cache names it, costs
    each shape made a lookup. What a site's own entries hold, the last
    four shapes it met before it gave up, goes once its function no longer
    runs: a look once each of the collector's cycles empties the caches of
    the functions that did not run since the look before
    (`internal/vm/realm_idle.go`; with the JIT looks are a minute or more
    apart, and a function's code is flushed first). 200 library functions that each served one request in 200
    and then stopped held 804 requests without the JIT and some 960 with
    it, and hold none; 200 that each serve every request hold 4 and 8
    while they run (docs/known-issues.md, KI-107). *To open it
    again:* a program whose caches hold more than a few entries a site, or
    whose sweeps find most of its shapes held by caches alone.

Parked, with why:

- *DeltaBlue slower with cores to spare than at one thread* (7.72 s at
  twelve threads against 7.12 at one): a finding to study, not a plan,
  until what of it is the write barrier, the allocation while marking
  and the caches shared with the marking workers is measured apart.
- *The pools' refills:* measured; bare blocks would save at most about
  2% of DeltaBlue at one thread and 6% at twelve against 27 take sites
  in each emitter, and refilling on a helper goroutine moves the CPU to
  another core rather than removing it. What removes it is an
  allocation the engine owns, stage 10.
- *A fast mode of the optimizing compiler:* not pursued; making the one
  compiler faster is the compile-speed work instead.
- *The learned recompile and the callee compiles at a native caller's
  call of Go gone* (item 1's F4, its third step's second half; the soft
  deoptimization at a call no run has made landed, item 1). Considered a
  third time and not taken, by the project owner's decision: the learned
  recompile stays, as do the callee compiles. The third design kept the
  callee compiles and deoptimized at a learned target, the code compiled
  again an IC change's budget after (V8's `NotifyICChanged`,
  tiering-manager.cc) rather than a whole budget; it removed a mechanism
  that measures well for one that trades it for deoptimizations. Its
  first step, a construction that ran noted on the site's feedback so
  that constructions come under the deoptimization at a call no run has
  made, landed ("Constructions no run has made", below). Tried twice,
  counted with `-jitreport` over every suite against a control of the
  base against itself, and stopped. Removing the recompile alone -- a
  call of Go learning its target for the next compile, a host exit that
  learns one deoptimizing -- left the loops whose call is a call of Go
  learning (a built-in's callback, `forEach` and the typed arrays' 45
  micro-benchmarks; a construction) calling Go until judged slow, and a
  Gameboy function compiled before as a callee (gbemu-part2.js's line
  3676) never compiled. Deoptimizing at a call of Go that learns too, as
  at a host exit, kept the micro-benchmarks native but not Gameboy (that
  one never compiled, four functions invalid at the run's end, their call
  deoptimizations 4 to 23), made `class_factory`'s construction, at the
  top of its deoptimizations, 125,605 calls of Go, and Web Tooling's call
  deoptimizations two to four times as many (typescript 80 to 138,
  prepack 12 to 55). What it needs first: (a) the interpreter's note that
  a construction it fills no cache for ran -- a built-in's, a class's
  with fields -- on the construction's cold path, so that constructions
  take the soft deoptimization and no construction site ends a generic
  call of Go; (b) the callee compiles kept, or the refusal for host
  operations alone made per kind first, a function its native callers
  call through its link compiled as a callee on its own budget: many
  functions only a learning call of Go had compiled are refused or never
  compiled without them (the micro-benchmarks' prelude callee in all 485
  tests); (c) a function whose code a learned target invalidated compiled
  again sooner than a whole budget after, or not invalidated late in its
  run: Gameboy's opcodes deoptimize late and wait out their budget in the
  interpreter.
- *uglify-js's steady runs 4.4% slower with the soft deoptimization at a
  call no run has made* (item 1): its first deoptimizations come at the
  calls of `check` and another function rather than at the method reads
  before them, so the interpreter's caches, the compiles after and their
  order differ from there -- the same way in each of twelve processes a
  side (`-jitheld` off). `AST_Node.print` then inlines `add_source_map`,
  leaves once at its call of the generator and is compiled again, and
  ends native rather than judged slow by its runs, leaving at the calls
  in tail position its inlined `doit` makes (item 1's calls in tail
  position deep in the stack that still leave): 64,200 such exits a run
  against 59,500. Taken back by the deep calls in tail position from
  inlined frames and of built-ins (below): uglify-js's steady runs 13.9%
  faster than at `d59451634`, at every placement.

#### Timed together at fe206661b

What landed together, on `a05282ade`: item 3's records decided once and
the scan in a function of its own; item 8's budget weighed against the
values made before its loop, number-or-oddball speculation, Go's keyed
read of a dictionary's table and of a primitive, and indexOf and
includes as a string routine; item 6's retired code walked once fewer
runs are under way, with shift, unshift, TypedArray set, replaceAll and
a UTF-16 replace made direct in the interpreter; item 1's deep calls in
tail position through a link, a callee's frame given up whose captures
are in cells, the generic call through `call` and deep calls in tail
position through `call` and in frames Go entered; and a record of the
inliner's refusals in `-jitreport`.

Timed on a Ryzen 5 3600 against `a05282ade` (placements, four a side,
both labels at once on a level 3 cache each, means of their runs; the
plain builds' code is the tip's, every change after them being the
JIT's alone):

| | plain | with the JIT | the JIT compiling in the background |
|---|---:|---:|---:|
| micro-benchmarks, 485, geomean | 0.998 | 0.996 | |
| the V8 suite | -0.2% | +0.0% | |
| Octane | +0.1% | -0.5% (zlib +0.2%) | -0.4% |
| Are We Fast Yet | +0.0% | +1.1% (Richards +2.7%) | +0.2% (Richards +0.0%) |
| ssr | +0.1% (Render +0.2%) | -2.0% (Render -3.4%) | |
| Web Tooling, one label at a time | -6.6% | -6.4% | |
| Web Tooling, both at once | -4.2% | -7.2% | -8.4% |

No micro-benchmark 3% or more slower at every placement, with the JIT
or without. With it: `loop_int32` -26.6% (1.99 to 1.46 ns), and
`string_indexOf` -45.9% (72.9 to 39.4); without: `regexp_replace_all`
-39.2%, `regexp_replace_utf16` -11.0%, the typed arrays' sorts 8 to 14%
faster. `carried_fresh` with the JIT, +6.8% at every placement in one
run and -0.2% in the next, is placement: its native code is the same at
both builds, its compiles' phases the same (44.9 and 44.5 ms a run
under `-jitcompile 10`), and single builds of either take 30.6 to 32.7
ns.

Web Tooling's jshint takes a fifth of its time without the JIT (2,635
to 565 ms), its array shifts made at once. Its other tools' one runs in
the suite's process move by where the collector's cycles land, not by
their own cost: TypedArray set by bytes takes the runner's load of
cli.js from 3.55 s and 3,652 MB allocated to 2.16 s and 1,387 MB (a
Threadripper PRO 9985WX), and the suite then makes 15 collections where
it made 22 or 23, marking 6.6 GB against 9.0 and spending 2.1 to 2.2 s
of CPU in them against 2.9 to 3.0, one of them now during espree
(espree +21% in the table's run, its CPU time above its wall time only
at the tip). With the collector off, espree, chai and coffeescript take
what they did, each within 0.5% (16 runs each, one process at a time).
Two runs at once put each build's tools beside the other's different
work once one build's load is shorter; a control of the base against
itself so moves each tool by -1.8% to +3.3%.

The optimizing tier's compiles (`-jitcompile 10`, three rounds each,
medians, ms a run, base to tip): Typescript 449.8 to 462.2, Mandreel
80.7 to 80.6, zlib 67.6 to 67.4, PdfJS 59.0 to 58.1, Gameboy 86.7 to
88.1; no phase a tenth slower but those under 0.4 ms (zlib's hints
0.32 to 0.35). The saves phase is 15% to 64% shorter for the records
phase split from it; the two and the emitter together, where the work
moved: Typescript 82.9 to 83.1, Mandreel 16.6 to 16.7, zlib 5.2 to
4.8, PdfJS 12.7 to 12.4, Gameboy 18.5 to 18.9.

The budget's first weighing, against every interval, had given the
budget the registers of Octane zlib's header phis: zlib with the JIT
5.8% slower at every placement (1,393 to 1,461 ms in single builds),
its largest function's code 191,936 to 200,187 bytes. Weighed against
the values made before its loop alone, zlib is level (+0.2%) and
`loop_int32` keeps its gain.

What `-jitreport` counted (`jitdiff`, every suite, each benchmark in a
process of its own, `-jitheld`, against controls of each build against
itself): no flag outside Web Tooling but Octane's Crypto's
`bnCompareTo`, whose state flips between two runs of one build. Web
Tooling's flags fall by step: the keyed reads and the oddball
speculation (functions compiled at other points, judged slow once, or
inlined where they had been compiled alone; calls of Go where host
exits were: chai's `flag`, TypeScript's `hasModifier`); the
interpreter's array shifts, which count the interrupt checks once a
walk where they had counted each element (Babel's and prepack's
functions compiled at other points); the deep calls in tail position
(functions whose exits moved deeper, judged slow: TypeScript's
`emitNodeWithSourceMap`, uglify-js's `_walk`); and the calls through
`call`, whose targets now run as native callees and leave at their own
calls in tail position (acorn's, Babel's `map`, prepack's `endsWith`
and `getOwnBinding` judged slow) and whose calls of Go from native
callees count in every tool's load of cli.js. Web Tooling's answers are
the interpreter's in 20 processes with both tiers and 20 with the
optimizing tier alone.

Left open, in order:

- *Calls in tail position deep in the stack that still leave* (see
  "Deep calls in tail position: inlined frames' and built-ins'" below,
  which took 52% to 78% of them, and what it leaves): 8,600 to 35,900 a
  Web Tooling tool, most of them a native callee's own calls of
  functions with no code that `linkTail` does not take. The largest
  part, 140,000 of the 18 tools' 226,000, never reached `linkTail`: a
  callee the call's site learned whose link has no body left at the
  jump's guard (mir's `windowTailJump`); and `jitLevel` refused a level
  whose function makes calls in tail position -- linkTail's caller, and
  jitIn's and linkIn's level (54,800 calls left to Go a run). Both taken
  (see "Calls in tail position of learned callees with no code" below):
  the native callees' own exits there 229,900 to 99,600 (`-jitheld`).
  What is left of them: a caller's call no description serves (made
  from a left-out path, through `call` or `apply`, a construction),
  21,000; a level the bridge entered, 11,000; jitLevel's other refusals,
  6,200; the inlined frames' calls, 88,000.
- *A left-out path planned only where the frame can go deep:* the deep
  path of an inlined frame's call in tail position, its join with the
  shallow path, changes the register allocation of code that never goes
  deep -- Octane's Gameboy 1.5% slower (below). Landed: the path is
  planned only at a call a run has made deep (the site's `jitFeedDeep`,
  `ssa.InlineSite`'s `TailDeep`); elsewhere the code deoptimizes at the
  first deep arrival and is compiled again with the path. Measured:
  Gameboy's compiles 6.3% fewer saves, 5.1% less scan, 3.0% fewer uses
  (steps, `-jitcompile 10`), the other four Octane programs the same;
  over every suite, one deoptimization a site that went deep, in Web
  Tooling's prepack (1), typescript (3) and uglify-js (1), and no
  change in the host exits at calls in tail position.
- *Item 8's rows still open:* the megamorphic stores to layouts no other
  object has (`object_create_fresh`, `scope_chain`), an object's
  arithmetic (`stale_site_objects`), a throw from a callee jitIn entered
  (`try_throw_callee`), a generator's delegation, and the per-call cost
  of a call of Go (F3's follow-ups); and an Array's read at a negative
  index, uglify-js's 2,500 a run.
- *Stage 0's (d) residue,* the tagged build with the JIT off against the
  plain build: the generators' rows, `has_own_method_hit`,
  `array_reduce_upvalue` and `bigint64_divmod` 5% to 8% slower at both
  of two placements at this landing's tip. *Stale:* there is no tagged
  build any more.

#### Timed together at 3f4a90871

What landed together, on `1b781302f`: item 1's cheaper calls of Go from
optimized code -- a leaf's call that meets another built-in made by Go,
a built-in's call of Go from a native callee that puts its level off
rather than making the frames, and a call of a function through a
routine of its own, which calls a built-in with a native body at the
run's own level directly.

Timed on a Ryzen 5 3600 against `1b781302f` (placements, four a side,
both labels at once on a level 3 cache each; the plain builds' code is
the same at both, so their column is a control):

| | plain | with the JIT |
|---|---:|---:|
| micro-benchmarks, 485, geomean | 1.001 | 0.999 |
| the V8 suite | +0.4% | +0.6% (Splay -5.9%) |
| Octane | +0.0% | +0.2% (PdfJS -6.8%) |
| Are We Fast Yet | +0.0% | -0.7% (Queens -5.0%, Storage -3.8%) |
| ssr | +0.5% | +0.0% |
| Web Tooling, one label at a time, steady runs | | -3.4% |

No micro-benchmark 3% or more slower at every placement after reruns:
`array_new_fill_down` with the JIT (+6.7% at all four in one run, +5.6%
at three and -2.6% at none in two more) compiles to the same code at
both builds, and `array_slice_fractional` moved 14.6% in the plain
column, whose code is the same. The V8 suite's runs overlap (62.3 to
63.0 a side). Web Tooling's steady runs, ten tools rerun with each
process's first run apart: prepack 12.2%, chai 9.0%, lebab 4.4% and
jshint 3.6% faster at every placement, acorn 1.5% slower, the rest
within 1%; each tool's one run in the suite's process is bimodal at both
builds alike, some processes 1.3 to 1.7 times slower, so the suite's
one-run total (-2.9%) moves with which placements drew a slow process.

Per call, beyond its loop's own work (a Threadripper PRO 9985WX, ns,
before to after; the interpreter's and the baseline tier's beside):
`String.prototype.slice` 52-57 to 46 (29, 21), `Object.keys` 77-90 to 72
(57, 46), `Array.prototype.slice` 77-87 to 67-72 (54, 38), `JSON.parse`
104-112 to 88 (72, 60). The run judgment's charge for a framed call of
Go stays 20: at 11, loops of about ten instructions a call stayed in
optimized code at 1.4 to 1.6 times the baseline tier's time.

What `-jitreport` counted (`jitdiff`, every suite, `-jitheld`, against
a control of the base against itself): the levels found fall in every
suite -- Are We Fast Yet's Queens 37,120 to 0, Json 17,066 to 1,096,
Havlak 5,383 to 325; Octane's PdfJS 3,300 to 1,511; each
micro-benchmark 927 to 6, its driver's own calls. Its flags are
uglify-js's compile-order kinds and prepack's, both in the control,
and one function of prepack's judged slow at both builds whose state at
the report differs, its learned compile sooner now that its callers no
longer exit 25,000 times a run. The optimizing tier's compiles
(`-jitcompile 10`) are level: Gameboy +1.9%, the rest within 0.5%, no
phase a tenth slower. Web Tooling's answers are the interpreter's in 20
processes with both tiers and 20 with the optimizing tier alone.

Left open from this step, besides the handlers' entry above:

- `jitIn` weighs the level before it finds a built-in callee it then
  refuses, about 3 ns of each such call;
- the site's questions asked again at every call, and the operands
  copied to the VM's stack and cleared for each call: the work to remove
  from a call of a built-in from optimized code (`jitCallGo`,
  `jitCallOwn`, `jitRegBuiltinMade`), as V8's code calls a builtin with
  its descriptor fixed at compile time and its operands in registers and
  frame slots the collector's maps cover. Measured by a CPU profile of
  `json_stringify_built` (a Threadripper PRO 9985WX, 52 million calls of
  394 ns): the glue between the call's routine and the built-in 48 ns a
  call; `jitCallOwn`'s questions 9.5 ns, of which about 3 ns are answers
  fixed for the site -- the instruction's kind, its marks, its argument
  count, decoded again in `jitCallBuiltin` -- which belong in the
  compiled site or its stub, the rest per call (the level and the run,
  the callee, the site's learning, the cache's callee); the operands'
  copy to the VM's stack and their clear about 5 ns, there because a
  context's `GoArgs` are words the collector does not scan while the
  built-in may allocate and run script, which operands handed over in
  memory the collector scans would remove. Calls of script functions
  are native calls and do not take this path. The micro-benchmarks
  `builtin_call_args1` and `builtin_call_args3` measure the path alone:
  `Array.prototype.copyWithin` of one argument and of three, its own work
  one element copied, from a loop optimized code runs, every call through
  `jitCallGo` and `jitCallBuiltin` (a CPU profile on a Threadripper PRO
  9985WX: 56 and 69 ns a turn, the path between the call's routine and
  the built-in's frame about 23 and 27 ns of it, `jitRegBuiltinMade`'s
  own time, the copy and the clear among it, 6 and 8 ns). Done since:
  the operands handed over in the callee's window and the built-in
  compiled in as the call's target, with what they measured and what is
  left (item 1 of "What is left after the one loop");
- source-map's `doQuickSort`, whose inlined comparator's `sub` leaves
  native code at every call in some runs, at the base too: landed, below
  ("Operators inlined that met nothing").

#### Timed together at 02b9b8ae8 and d59451634

Two landings, each timed on a Ryzen 5 3600 against the one before it
(placements, four a side, both labels at once on a level 3 cache each).

`02b9b8ae8`, on `c4ed40150`: item 1's handlers' entry, a native call of
a function with no optimized code made by the handlers (`linkIn`,
`linkBack`), and its tail form (`linkTail`). The calls the handlers make
move from `jitIn` to `linkIn` one for one -- Web Tooling 731,666 to
185,792 and 548,118, Octane 215,764 to 83,549 and 132,125, Are We Fast
Yet 13,639 to 3,767 and 9,872 -- and no call of Go grows anywhere;
`linkTail` makes 1,896 calls a Web Tooling run. Code grows 1.2% to 1.9%
for the cold path and the call's description each call site gains, and
the optimizing tier's compiles 1.1% to 2.6% (`-jitcompile 10`), all of
it in emitting that code; no phase a tenth slower.

`d59451634`, on `02b9b8ae8`: a release of the JIT while a run Go drives
is under way; a leaf whose own built-in a memory meter refuses learned
as missed; the soft deoptimization at a call no run has made; a frame a
run begun at its start left judged as that run at its loop; and a lazy
exit at the run's own level that finds its call by its return, where it
had read the call state the callee's last native call wrote -- a state
corruption in deep calls in tail position from inlined frames since
`da1ba481a` (a panic of the native handlers on an instruction past the
function's code, or a wrong answer), which no benchmark had met. The
optimizing tier's compiles are level or shorter: Typescript -3.3%, PdfJS
-3.5%, zlib +1.8%.

| | `02b9b8ae8`, plain | with the JIT | `d59451634`, plain | with the JIT |
|---|---:|---:|---:|---:|
| micro-benchmarks, 485, geomean | 0.999 | 1.000 | 1.001 | 0.999 |
| the V8 suite | +0.0% | +0.2% | -0.4% | -0.2% |
| Octane | -0.0% | -0.5% | +0.1% | -0.4% |
| Are We Fast Yet | -0.2% | -0.5% | -0.1% | -0.3% |
| ssr | +0.0% | +0.6% | -0.4% | -0.5% |
| Web Tooling, one label at a time, steady runs | | level | | level but uglify-js |

No micro-benchmark 3% or more slower at every placement once rerun
(`regexp_match_g` +7.8% once and 2% to 3% at half the placements after,
its compile the same length at both builds). Web Tooling's tools move by
which placements draw a process in a slow mode, at both builds alike;
rerun one label at a time, every tool is within about 2% but uglify-js
at `d59451634`, 4.0% slower in steady runs at every placement and level
with each process's first run: the soft deoptimization moves its compile
order, `AST_Node.print` then ends native rather than judged slow, and
leaves at the calls in tail position its inlined callee makes -- the
tail calls still left below. Web Tooling's answers are the
interpreter's in 20 processes with both tiers and 20 with the optimizing
tier alone at each landing.

#### Deep calls in tail position: inlined frames' and built-ins'

Item 1 on `d59451634`. In a run of each Web Tooling tool (`-jit`, one
process a tool, counted at Go's host exit), the exits at calls in tail
position deep in the stack -- every one strict, nearly all in native
callees' levels -- were 38,000 to 95,000 a tool; Are We Fast Yet,
Octane and the V8 suite have none (Octane one).

- *Inlined frames' calls in tail position left out more often* (`ssa`'s
  `planInlined`, `leavesOut`, `framelessTail`): a call of several
  functions inlined behind checks branches on the depth before its
  checks, deep made natively with the frame left out; a frame inlined at
  a call of the other form than its own call in tail position is left
  out too; a push or a pop native code makes itself is made at any
  depth. Inlined frames' exits 18,161 to 5,417 in most tools, typescript
  35,533 to 8,757, uglify-js 37,808 to 7,071: autoprefixer's
  `normalize` in its checker (13,800 in every tool), typescript's
  `isExpression` and `getNodePos` inlined at method calls (9,300) and
  uglify-js's `pop_node` (17,900). No inlining is refused: the callee
  stays inlined where the stack is shallow. Without the same form asked
  of the frame's call, before `d59451634`, typescript's answers were
  wrong in 8 of 12 runs: a lazy exit at the run's own level read the
  callee's call state, which the form had made rarer, not impossible;
  with that fixed they are the interpreter's in 20 processes with both
  tiers and 20 with the optimizing tier alone.
- *A deep call in tail position of a learned built-in made by Go, the
  frame given up* (`ssa.TailGo`, `CallSite`'s `TailBuiltin`; the VM's
  `jitRegBuiltinPutOff`, `jitRegGivesUp`): where a native callee's frame
  finds no code to jump to, a call whose site learned a built-in goes on
  to its call of Go, which Go makes with the level's frame given up as
  the interpreter's `regTail` gives it up. Own frames' exits chai 13,472
  to 3,168, babel 66,751 to 30,155 (26,292 calls given: `newFn`'s
  `fn.apply(this, arguments)`), typescript 34,916 to 24,530, uglify-js
  36,598 to 23,734; the prelude's `Container` index's
  `this.nodes.indexOf(child)` (10,400 in every tool) is answered by Go
  without a frame of the level.

Together, the tail exits a tool fell by 52% to 78%: acorn 50,655 to
17,492, babel 95,429 to 35,874, chai 38,133 to 8,585, prepack 57,445 to
27,531, prettier 56,997 to 27,447, typescript 77,962 to 33,287,
uglify-js 80,450 to 30,805. What is left, summed over the 18 tools:

- a native callee's own call of a function with no code that `linkTail`
  does not take, 138,000 (2,800 to 21,700 a tool: typescript's
  `bindWorker` and `computeTransformFlagsForNode`, the parsers'
  `parseStatement`, `readToken` and `parseExprAtom`, Babel's
  `checkPath`): `linkTail` makes the call only where the level's caller
  called it through `linkIn`, from its own frame, and neither takes a
  caller whose function makes calls in tail position itself (`jitLevel`'s
  "tail", above) -- in these recursive descents, nearly every caller;
- inlined frames' calls, 105,000, 5,400 of them in every tool's
  prelude: autoprefixer's `up` inlined in `reduceSpaces` (3,200), in a
  build that inlines a closure the root gives, which leaves no frame
  out, and calls left out that leave at the deep call itself, `normalize`
  in `unprefixed` (1,250) and typescript's `tryScan` (1,760);
- a native callee's own call of a function with code its frame does not
  jump to, 34,000 (prettier's `genericPrint` 8,400, uglify-js's
  `_clone` 6,000 and `do_list` 4,000);
- `Function.prototype.call` in tail position, 27,000 (Babel's `newFn`'s
  `fn.call` 8,500, prettier's and espree's 3,200 to 3,800 each), which
  Go makes through call's own way, not as a built-in; prepack's
  `newFn`'s `apply` (4,500), which Go does not give the frame up for;
  a concat (5,200), a bound function (jshint's `token`, 2,900) and a
  few hundred others.

Timed on a Ryzen 9 9950X3D2 against `d59451634` (placements, `-jit`;
Web Tooling one label at a time, its steady runs, two placements and
then the tools that moved at four; the micro-benchmarks, Are We Fast Yet
and Octane both labels at once on a level 3 cache each, two placements
and then the rows that moved at four):

| | with the JIT |
|---|---:|
| Web Tooling, steady runs | -4.5% (typescript -20.0%, terser -13.3%, uglify-js -13.9% at four placements) |
| Web Tooling, each tool's one run in the suite's process, four placements | -1.3% (uglify-js -5.4%) |
| micro-benchmarks, 485, geomean | 0.998 |
| Are We Fast Yet | +0.5% |
| Octane | +0.2% (Gameboy +1.5% at four placements) |

No micro-benchmark 3% or more slower at every placement at four
(`list_walk`, `array_push_1m` and `string_build_large1`, slower at both
of two, compile to the same code at both builds). Gameboy, slower at
all four placements by 0.9% to 2.9%, is strict code whose poly calls in
tail position -- `memoryHighRead`'s
`this.memoryHighReader[address](this, address)`, the opcode functions'
-- are now left out deep: it never goes deep, and the deep path's join,
a check and a phi of one more input, changes the register allocation of
23 of its compiles. The optimizing tier's compiles (`-jitcompile 10`, a
Threadripper PRO 9985WX, medians of three rounds): Typescript +2.3%,
every phase 1% to 4% (more inlined), Mandreel -1.2%, zlib -4.1%, PdfJS
-1.2%, Gameboy level in total but its saves and records phases 12% and
15% longer (0.52 to 0.58 ms, 0.16 to 0.19), the allocation's move above.
What `-jitreport` counted (`jitdiff`, every suite, against a control of
the base against itself): outside Web Tooling only the control's
`bnCompareTo`; in Web Tooling the calls of Go of `apply`, `map` and
`concat` made with the frame given up where they had been exits (Babel's
`newFn` 1,452 to 25,905), functions that ran natively longer before
being judged slow by what is left (Babel's `checkPath`, the prelude's
callback at `cli.js:399345` in every tool), typescript's `tryScan`,
`lookAhead` and `isExpression` inlined where they had been compiled
alone, and the control's compile-order kinds. Web Tooling's answers are
the interpreter's in 20 processes with both tiers and 20 with the
optimizing tier alone.

#### Calls in tail position of learned callees with no code

Counted at `e71f19553`, one process a Web Tooling tool with the JIT: the
native callees' own exits at calls in tail position deep in the stack
were 226,000 in the 18 tools, 140,000 of them calls of functions with no
code, which linkTail did not make; with the clocks held (`-jitheld`),
229,900. Two causes, two steps:

- *A learned callee whose link has no body goes to linkTail* (mir's
  `windowTailJump`): where the site learned the callee, the jump to it
  had left at its guard when the callee's link had no body -- not
  compiled yet, or let go of by the cache -- never reaching `tailLink`.
  Exits 229,900 to 167,100, linkTail's calls in tail position 1,900 to
  18,500; its refusals of what it now met were the callers jitLevel
  refused, 65,800.
- *jitLevel takes a level whose function makes calls in tail position*
  (nativegen's `jitLevel`, the VM's `jitInWhyNot`): its frame given to
  another function's code natively has that function's header, which
  the closure is read from, and a run's own frame Go gives away has no
  native context after (docs/calls.md). Exits 167,100 to 99,600,
  linkTail's calls 48,900; jitIn's refusals "tail", 54,800 calls of Go a
  run, gone (typescript: jitIn's calls 21,000 to 24,500, linkIn's 30,700
  to 41,200, its "nested" refusals 6,600 to 21).

Linking every native call's marker for linkTail, not the generic calls'
alone, was tried and dropped: its "caller's call not linked" refusals
stayed at 21,100 against 21,400. Web Tooling's answers are the
interpreter's in 20 processes with both tiers and 20 with the optimizing
tier alone. Timed together with jitIn's checks of a call made before it
weighs the level, on an AMD Ryzen 9 9950X3D2 at two placements and its
movers at four: Web Tooling's one run in a process 4.0% shorter in all
(typescript's 9.8%, terser's 5.4%, prettier's 4.2%), its runs after the
warm-up 0.4% to 0.7%; Octane and Are We Fast Yet level (-0.1%, +0.3%);
the micro-benchmarks 1.000 by the geometric mean, none 3% slower at four
placements.

#### Stretches that give their frame away

Since native code gives the frame Go entered it with to another
function's code at a call in tail position deep in the stack
(`jitRegTailTo`), a stretch Go began at one function's entry can end in
another's code. Its work was split by where it was done: the giver had
the few instructions before its call, the code it gave the frame to the
rest -- and the giver was judged only at a stretch that ended in its own
code, by its own instructions over all its entries. Counted at
`a7e053458` over Web Tooling, one process a tool, `-jitheld`: 1,648
judgments of slow code, 301 of them of functions that give their frame
away. prepack's `isReservedWord`, 10 instructions to its call of the
reserved words' test, gave its frame 361 times in 362 entries and was
judged slow at the one host exit that ended a stretch in its own code;
at `e71f19553`, where no stretch ended there, it was never judged at all.

The stretch now judges the code whose entry began it by everything it
did (`jitRegStretchWork`, the run's `by`, `jitEntry`'s `gaveWork`): the
one crossing its entry cost bought it all, and only declining that entry
declines the stretch -- the code given the frame is given it whether Go
enters it or not. The code given the frame is judged as before, by the
work done in its own code. Not taken: charging the stretch's calls of Go
to the giver too and taking the given work from the receiver's judgment,
which turned 51 functions newly slow (a receiver's own entries doing two
instructions, Flex's `normalize`, a giver charged its callee's call of Go).

What `-jitreport` counted (`jitdiff`, every suite, `-jitheld`): no flag
outside Web Tooling but Octane's Crypto's `bnCompareTo`, the control's.
Web Tooling's judgments of slow code by stretches 1,649 to 1,462;
prepack's `isReservedWord` and `is`, espree's two functions at
`cli.js:59402` and `:137362` and prettier's at `:488539` native where
they had been judged slow; 110 judgments of givers remain, each of a
stretch whose whole work is under the charge. Newly slow: functions that
give their frame away judged for the first time, with their callee's
work still under it (prepack's `isKeyword$$1`, 3 instructions before its
call), and functions that code now running natively calls by Go where
the interpreter had called them (Flex's `normalize`, `return 'flex'`, in
every tool). Of the rows once taken for this, typescript's `emitList`,
Babel's `finishNodeAt` and `getOuterBindingIdentifiers` and uglify-js's
`warn` end no stretch at a call in tail position: bodies of a few
instructions Go enters, or the bridge's levels Go takes over at each
call, judged slow by their own work.

#### Operators inlined that met nothing

An operator whose operands met nothing in the interpreter (ssa's
`unseen`) is a host exit at which Go makes it and native code goes on
after it. In a callee inlined there is no entry to go on at: Go
finishes the inlined frames and the caller's invocation in the
interpreter. Code compiled before the site ran thus ended its run there at
every arrival until it was compiled again on the learning's budget:
source-map's `compareByOriginalPositions`, inlined in `doQuickSort`,
subtracts later fields only where the earlier are equal, and its
subtractions of int32s left 847 times in a run of the tool, 843 runs
finished in the interpreter. V8 14.6 deoptimizes eagerly for
insufficient feedback (js-type-hint-lowering.cc's
`BuildDeoptIfFeedbackIsInsufficient`), and an eager deoptimization
invalidates the code (deoptimizer.cc). Such a site in a callee inlined
now deoptimizes; its lattice learns what the interpreter meets there and
the site is not built generic for it (`jitLatticeUnseen`); the code is
compiled again for it. At the root the host exit stays, native code
going on after it.

What `-jitreport` counted (`jitdiff`, every suite, `-jitheld`, on the
stretches' change above): source-map's `sub` exits 847 to 2, runs
finished in the interpreter 1,933 to 1,089, one deoptimization more
(`inlined/sub`), and `compareByOriginalPositions` and `strcmp` no longer
compiled alone, being inlined in code compiled again; Are We Fast Yet's
CD one deoptimization more where it had a host exit, `forEach`'s calls
of Go of the callbacks 189 to 588 while the code that deoptimized runs
in the interpreter for its budget; Octane's Crypto's `bnCompareTo`, the
control's.

#### Constructions no run has made

The soft deoptimization at a call no run has made (item 1) left
constructions out: the interpreter fills `new_w`'s cache only for a base
constructor of its own register code and a derived one, so that a
construction of a built-in or of a class with fields that ran looked as
unfed as one that never had -- taken in, every first compile of code that
constructs a `Map` deoptimized at it. Such a construction is now noted on
the site's shared feedback wherever it is made (`regNewRan`,
`jitFeedNew`): on the construction's slow path, where the Go table, the
native handlers and the baseline tier's owned `new_w` make every
construction that fills no cache, and in Go's construction for optimized
code, its own and an inlined callee's. A construction no run has made
deoptimizes as such a call does (`jitRegUnfedCallAt`), the interpreter
making it and noting it, and the function is compiled again on its own
budget, as V8 deoptimizes at a construction of insufficient feedback
(`kInsufficientTypeFeedbackForConstruct`, js-call-reducer.cc and
maglev-graph-builder.cc).

Its first build crashed Octane's NavierStokes in native code: `queryUI`'s
code, entered at its loop's header, reads its closure's cells after the
loop through the frame's header, and the header's word was 0. The fault
was mir's, and on main before the step: a keep no value writes -- here
the construction's, compiled as the deoptimization -- was given cell 0
(`colorKeeps`), which a poll's rehome then emptied as a dead keep's
cell, and with no cells given cell 0 is the header's word. 95 to 158 of
each Web Tooling tool's compiles and 9 of Octane's had such a keep and a
rehome; none had crashed, their header's word not read after the poll.
A keep no value writes is now given no cell and empties none
(`TestColorKeepsUnwrittenKeepHasNoCell`,
`TestJITUnfedConstructionAfterLoop`).

A construction no run has made in a callee's own code is a
deoptimization there, no host operation, and so had fallen out of what
its code leaves (the entry's `hostsLeft`), which tells the inliner that
a call in the callee's frame is seldom made and may be left to an exit
there (`InlineExit`): prepack's `invariant`, whose `new Error` on its
throwing path no run makes, was no longer inlined, its caller's stretches
counted the less work and `OrdinaryDefineOwnProperty` was judged slow.
The code's unfed constructions are among what it leaves, as they were
as Go's (`jitRegShapeOf`, `TestJITUnfedConstructionCalleeInlined`). A
call of a function no run has made has deoptimized since before and is
not: counted as left too, it moved the inlining across Web Tooling, which
is a change of its own to weigh.

What `-jitreport` counted (`jitdiff`, every suite, `-jitheld`, against
the code before the step): no failed run; deoptimizations at a
construction in five functions, each at a construction no run had made
when the code was compiled, one each: NavierStokes's `queryUI` (in the V8
suite and in Octane), Gameboy's `getTypedArray` at a typed array's
construction of a case not yet met, CD's one, and DeltaBlue's
`Vector.append` at its storage's growth and `chainTest` twice, at the
first construction past each loop its code was entered at -- each
compiled at a loop's header before the constructions after it ran.
DeltaBlue compiled 91 times for 87, the functions a native caller's
construction by Go had compiled as callees now compiled on their own
budgets.

#### A comparison that runs script from optimized code

What V8 does: TurboFan compiles `<` whose feedback is any as a call of
the `LessThan` builtin, native code that neither calls the runtime nor
deoptimizes. Its `ToPrimitive` calls `valueOf` through the `Call` builtin
on the same stack, into whatever code `valueOf` has. The optimized
frames under it are read from the deoptimization data only if something
walks the stack. With stable maps the `valueOf` call can be specialized
or inlined.

What we do: native code jumps to its routine (`abi.GoStubCompare`),
which calls Go. Without a frame, Go compares two primitives. With one,
it compares an object through `jitRegCompareMade`: the native registers
saved, the level's frame state set (for a native callee, its frame pushed,
pinned and popped around the call, `jitRegGoCallNested`), and Go's call
path into `valueOf` (`callObject`, `regRunFD`, the JIT's entry checks),
then back.

What it costs: relational_objects, Ryzen 5 3600, ns per operation, at
4 placements:

| | relational_objects |
|---|---|
| main (2eae4dcf6), -jit | 1,069 |
| the interpreter alone | 892 at main, 909 here |
| this landing, compares Go makes whole through the routine, -jit | 1,451, 35.7% slower than main at all 4 placements |

Putting off a native callee's own frame for such a call, as the levels
below it are put off, measured 447 at one placement. It is not taken: one
loop removes the frame setup as a whole, and the step would only stand in for
it.

Stage 4's tip was fast only by accident: its loop finished in the
interpreter after each run's first exit at an inlined callee, which the
reoptimization due at once (`jitRegInlineDue`) now compiles for. The
regression is listed with stage 5/6's first landing and is the first
target of the round after it.

The fix, in order:

1. One loop (above), so that a call of script from native code is a frame
   push, not Go's call path and its setup.
2. The comparison's slow path as native routines that call `valueOf` and
   `toString` natively, not through Go: `GoStubCompare`'s routine made a
   V8-style builtin.
3. Later, `valueOf` calls specialized by shape, and inlined.

The gate: relational_objects within 3% of the interpreter's time or
better, so that the JIT no longer loses to our own interpreter on it.

- **Status:** 1 and 2 landed, 1 as one loop's first part, the native
  Call alone (One loop, above), whose frame push, continuation and
  callee's tiers a comparison needs; the rest of one loop is not on its
  path. 2 as the feedback block's comparison builtin (`jitCompare`,
  docs/calls.md, "The native Call"): an object operand's `valueOf` found
  by the comparison's caches and called natively, two numbers compared,
  what it does not make Go's from where it stood. Measured on a Ryzen 5
  3600 at four placements, against c02a047bf: relational_objects with the
  JIT 107 ns against 1,435, 8.5 times the interpreter's speed (905 ns)
  where it had been 1.6 times slower -- the gate met, and 3, `valueOf`
  specialized and inlined, not needed for it; the JIT's micro-benchmarks
  none slower at every placement (geomean 0.995), the interpreter's level
  (1.000); with the JIT, steady [first and steady], the V8 suite +0.1%
  [+0.4%], Octane +0.6% [+0.5%], Are We Fast Yet -0.1% [-0.3%], ssr +1.3%
  [+0.1%], fresh -0.4% [-0.6%]; the interpreter's V8 suite +0.0% [+0.4%].

### Follow-ups after the baseline tier's first landing

What stage 5 and 6's first landing leaves open, each with what it is, the
evidence for it and, where it has one, V8's mechanism. The first group's
two items are worked on at the same time; the groups after it are listed
as they stand.

#### To be removed: the stencils

The tier's first design, copy and patch ("The baseline compiler: copy and
patch"), is still in the tree and no runtime uses it: the template
compiler, `internal/jit/baseline`, makes all baseline code. Only v8bench's
`-jitbaselinestencils` copies the stencils, on amd64; arm64 has none. They
are 59 KB of each amd64 binary built with the JIT. To go:

- `JITBaselineStencils` and the flag, and the part of `jitBLCompile` past
  its call of `jitBLCompileTC`, with what only that part uses;
- `blStencilCode`, `blStencilHoles` and `blStencils` in
  `jit_stencils_<arch>.go`, and nativegen's stencil mode that writes them
  (`stencil.go`, `amd64_stencil.go`).

What stays: `blHandlerBase`, `blTypedHandlerBase` and `blUnfused`, which
the same files hold and the template compiler's layout reads, and the
handlers' table. `-jitreport`'s share of "stencils" counts the
instructions the template compiler owns, and is to be named so.

#### Next: two items worked on at the same time

Neither waits for the other.

- *relational_objects.* Done: a comparison that may run script, made
  from optimized code, went through Go's call path, and the JIT was
  slower on it than our own interpreter; it is now made by a builtin that
  calls `valueOf` natively, as V8's `LessThan` and `ToPrimitive` call it
  through the `Call` builtin on the same stack, and the JIT is 8.5 times
  the interpreter's speed there. The fix and its measure: "A comparison
  that runs script from optimized code", above.
- *The optimizing tier's code against Maglev's on DeltaBlue.* With Maglev
  alone, Node 26 runs a steady DeltaBlue run in 0.19 ms; the optimizing
  tier, in 0.79 ms (Ryzen 5 3600). On DeltaBlue its compiles cost about
  what Maglev's do for the same amount of code, and the warm runs are
  native code throughout: the functions it refuses cost nothing, the 8
  it refuses being inlined where they run. The gap is the code it makes.
  The profile's ranked list (shares from a Ryzen 9 9950X3D2):
  1. Allocation of objects and `new Array()` natively: the pools' refills
     are 14% of the run. V8 allocates inline in the young generation, a
     bump of the allocation top in the optimized code itself. Slabs,
     Go's nearest form of that bump, were measured and do not fit
     ("Allocation in the Go heap"); what is left is the non-slab items
     there, bounded by a refill's non-mallocgc share, 18 to 38% of a
     refill, 2.5 to 5% of a warm DeltaBlue run.
  2. Field representations kept in the shape, so that a field read needs
     no check of what it holds. V8's maps record each field's
     representation (Smi, double, heap object) and its field type.
     Measured first as a bound: optimized code that took every value
     loaded from a property field as an object, with no check of its tag
     or its pointer word -- the most a representation could save at such
     reads, unsound in general, exact for type-stable code -- removed 42%
     of DeltaBlue's object-check code and changed nothing measurable on
     a Ryzen 5 3600 (DeltaBlue steady -2.6%, first run +0.3%; Richards
     +1.9% and -1.8%; the V8 suite's totals -0.4%; 25 micro-benchmarks
     that read object fields, geometric mean 0.999, none faster at every
     placement). The check's samples are the field load's latency, which
     the pointer's load keeps under any representation. Representations
     are for later stages -- int32 fields (W9) and 8-byte values -- not
     for reads today, and rank below 3 and 4.
  3. Dependencies on stable prototypes and protector cells, in place of
     checks in the code. V8's optimized code registers dependencies on
     stable maps and on protectors, and is deoptimized when one breaks.
     Built so far: the registry, the commit at install, the eager and
     the lazy invalidation (internal/jit/README.md, "Dependencies"), and
     the first dependency, the realm's no-elements protector, in place of
     the prototype checks of pushes, appends, stores into holes and the
     in operator, then stable prototype chains (chain validity cells) in
     place of the holder compares of reads, adds and unmade receivers'
     chains of up to two prototypes. Projected from the bound (every
     prototype check left out): the push rows 11% to 16% faster,
     class_new 11%, DeltaBlue 7%. Measured, the protector: the push rows
     7% to 14% faster, array_in 20%, DeltaBlue 1.4% (the V8 suite); the
     chains: class_new 15%, DeltaBlue 2.7% (the V8 suite) and 3.3%
     (Octane), steady -- about 3 of the bound's 7 points.
     Constant methods, measured and parked (a branch, not main): a
     prototype's property no one has written watched, its function
     folded and the call's identity check left out (V8's
     DependOnFieldConstness). It folded 50 of DeltaBlue's 58 such checks
     (the V8 suite and Octane; 285 of 363 in Are We Fast Yet's), Richards'
     29 of 29, RayTrace's 60 of 103 (the 43 others of prototypes made as
     literals, on shared layouts), and measured nothing: V8 +0.0%,
     DeltaBlue -0.7%, Octane +0.5%, Are We Fast Yet +0.1%, the method_*
     micro-benchmarks within 1%. A monomorphic identity check is a
     compare with a constant and a branch the predictor never misses.
     The bound left out its five kinds of checks at once, and the shares
     the pieces were projected from were read off that one build: it is
     not a sum of each check's cost. Measured again on the main of the
     chains and the protector, every prototype check left out -- a
     read's holders, the chains, an addition's chain, an array's
     prototype, the identity of a method read from a prototype, a
     polymorphic read's too -- DeltaBlue gains about 2.4% (the V8 suite),
     2% (Octane) and nothing (Are We Fast Yet's), most of it the chains
     the cells do not take (a megamorphic site's, those past two
     prototypes); one check left out at a time, each a fraction of it
     (exploratory, one build, a Ryzen 9 9950X3D2). The checks are not
     where DeltaBlue's time is. Its profile (the V8 suite's): native code
     72% of the run, of which Plan.prototype.execute's loop 41%, a sixth
     of that loop's samples the conversion of its counter, a double, to
     the elements' index -- item 4, the int32 counter, which the int32
     phis' gates refuse it -- and Go refilling the native allocation's
     pools 14% (step 1's), the collector's marking another 29% of the CPU
     on cores of its own. Next: those two. Then the chains past two
     prototypes, which a megamorphic site compares. A
     compile takes a chain's cell only where every prototype on it has a
     layout of its own already (taking one changes no layout); the rest
     keep their compares. Counted over every suite: 34 chains so, all of
     shared layouts -- Box2D's 6, Are We Fast Yet's List 22, Bounce 2,
     Sieve 4 -- none of DeltaBlue's (45 taken in the V8 suite, 704 in Are
     We Fast Yet's), Richards', RayTrace's or the micro-benchmarks'.
     Giving an object a layout of its own as it becomes a prototype, as
     V8's JSObject::OptimizeAsPrototype does at SetPrototype and at a
     constructor's first instantiation, would take those too: a
     follow-up, which DeltaBlue's gain does not need.
  4. Loop counters as int32. Maglev keeps a loop phi in an int32
     representation where its feedback and range allow. The int32 phis
     took none: a counter's phi merges 0 and a double's sum, no int32's
     conversion among them, and its element keys counted as a double's
     uses -- every one of DeltaBlue's 57 loop phis of doubles, 3,823 of
     the micro-benchmarks' 3,958, among them Plan.prototype.execute's,
     whose loop is 41% of DeltaBlue's native time, a sixth of it the
     counter's conversion to the elements' key. Built: a step whose
     site's operands met int32s alone (the lattice, or a step-and-
     branch's partner's) an int32 add or subtract exiting where it
     overflows, the element keys int32 uses (internal/jit/README.md,
     "Integers"); measured with the timing of the change.
  5. The cost of a native call and of an inlined `push`. Maglev calls a
     function of known arity directly and inlines `Array.prototype.push`.
  6. Values stored for exits and loaded again. V8's frame states are
     metadata of the deoptimization data: the values stay in their
     registers and stack slots, and nothing is stored at an exit's point.
  7. Property reads made again, in part or in whole, though nothing
     between could change them. TurboFan's load elimination, and
     Maglev's known node aspects, reuse a loaded property.
  8. Int-to-string concatenation done natively. V8's `NumberToString`
     builtin, with its cache, and `StringAdd`.

#### First runs

- *The optimizing tier's compile speed.* Each compile is the cost of
  everything the tier decides to compile, and the call-frequency rule
  has made that 11% more of Typescript's functions (stage 6's listed
  costs): 613 compiles a run, 36 to 52 ms more compile work, the phases
  each level with the base's. Node compiles the same program's functions
  as Octane's own harness runs it, repeating the benchmark for about a
  second (Node 26, Ryzen 5 3600): at one thread, 669 Maglev compiles in
  291 ms, about 0.43 ms each, and 169 TurboFan compiles in 429 ms, about
  2.5 ms each; by default 729 Maglev compiles in 450 ms and 365 TurboFan
  compiles in 549 ms, mostly on background threads. Ours are 613 in 513 ms
  a run, about 0.84 ms each, on the runtime's goroutine where they
  are made on the spot: about twice Maglev's a compile. The harnesses
  differ -- Octane's repeats the benchmark, ours times one run's
  compiles -- so the totals compare roughly, the figures a compile more
  closely.

  *Measured.* Profiled with `-jitcompile 30` over Octane's Typescript,
  Mandreel, zlib, PdfJS and Gameboy, a compile is the build 36%, the
  optimization 22%, emission 17%, register allocation 16%, encoding 5%,
  and the workspace's rewind 3%. The profile is flat: no function but
  the assembler's final pass has more than 3.5% of its own, and 89% of
  the time is the compiler's own code, not allocation or copying. A
  Typescript compile builds 460 values and keeps 307, in 68 blocks, with
  135 frame states, 90 deoptimization exits and 26 KB of code.
  - The VM's answers to the builder were a tenth of the time and about a
    third of the garbage. Made without an allocation each (a source
    passed by its address, inline sites from chunks, a callee's two
    feedback records in one), Typescript's compiles allocate 248,000
    objects a run against 436,000, the time level or faster: 536.5 ms
    against 562.9, its build 7% faster (Ryzen 5 3600, `-jitcompile
    10`).
  - Nothing else is worth more than 1% without changing the code. The
    assembler's final pass is three linear walks of a compile's 1,722
    jumps and 3.3 rounds over its 510 that may shorten; tightening the
    rounds saved 3% of it. Elsewhere -- the frame states' walks, the
    states' build, removeDead's sweeps (2.2 a compile, a fifth removing
    nothing), the facts' walk, the allocator's liveness -- the time is
    the work each value asks, not overhead around it.
  - *Code size.* Deoptimization exits are already V8's form: a guard
    branches to a stub that names its description and jumps to the
    code's one exit routine, which saves the registers for Go to write
    the frame from the description, as `CallForDeoptimization` calls
    the `DeoptimizationEntry` builtin; the stub is 15 bytes against
    V8's 4, as native code makes no call. The bytes are in slow paths
    that run routinely: equality's string comparison and call of Go
    inline at each site (17% of the bytes, 27% of the jumps), the
    operands a call of Go writes, two words and 33 bytes each, and the
    native call's sequence, 339 bytes a site, where V8 calls
    `StringEqual` and `Call` builtins. Shared routines for them would
    take about 40% of the bytes, but emission and encoding are a fifth of
    a compile: 7 to 9% of it, by that measure. Two were built and
    measured: exits named by an index into a table the code keeps (10
    bytes a stub, 7 near), and the strings' units compared by one
    routine a code. Together they cut 2 to 4% of the code's bytes and 3%
    of its jumps, but compile time stayed level (Typescript 509.2 ms
    against 509.3, -jitcompile 10 on a Ryzen 5 3600) and run time did not
    clearly hold, so they were not kept. A call of Go's operands read
    from a per-site description, and the native call's sequence through
    a shared routine, repeat what cd8374966 measured and gave up: reading
    the operands and saving every register cost about 8 ns a call of Go,
    Octane 7.9% slower.
  - *Frame states.* Maglev gives every eager deopt its latest
    checkpointed frame until a side effect or a merge drops it, and the
    interpreter runs again the bytecodes after it. Counted over the V8
    suite, Octane, Are We Fast Yet, ssr and the micro-benchmarks, that
    form would remove 6 to 22% of our states (31% on Octane with every
    doubtful op taken as pure; 34% of Typescript's), since most serve
    exits that are not deoptimizations -- calls, inlined callees'
    guards, which exit to Go, the root's exits to Go, polls, blocks'
    states -- and a third only where an inlined callee's guard
    deoptimized as V8's does (37 to 44% on Octane, the V8 suite and Are
    We Fast Yet; 14 and 20% on ssr and the micro-benchmarks). That is
    about 3.5% of a Typescript compile, 7.5% at the most.

  So a compile's cost here follows what the tier handles -- the values,
  the frame states and the exits -- and the compiler spends it with
  little to spare. Maglev's cost a compile would take a change in what
  the tier does: fewer routine exits from its code, and guards that
  deoptimize rather than leave to Go; not a faster compiler of what it
  does now.
  - *A compile's garbage.* Typescript's compiles leave 51 MB of garbage
    a run, 251,000 objects: the VM's answers to the builder 19.6 MB, the
    builder's own 10.8, emission's closures 3.8, what the code keeps
    14.3, emission's other 2.2 (PdfJS 8.7 MB, Gameboy 12.3, Mandreel 9.9,
    FirstRender 1.4; a Threadripper PRO 9985WX). At one thread, at about
    0.7 ms of marking a megabyte a run allocates, the groups cost the
    collector about 18, 11 and 6 ms a run. Typescript's first run has one
    cycle more with the tier than without it, which comes from the run's
    allocation as a whole (102 MB more, 36 of it the compiles' garbage):
    moving the compiles' garbage into zones freed whole, as V8's
    compilers allocate, would not remove it, and the largest group's 18
    ms is the measure's own bar. Not pursued.
  - *The run state code keeps.* After one run, code that checks a callee
    it met once by its object keeps that run's state until it is
    compiled again: about 60 MB of Typescript's, in the live heap until
    then. V8 holds such objects weakly in optimized code and deoptimizes
    the code in the collector's atomic pause, before the slot can be
    reused. Go's collector gives no such pause, and a check against a
    dead object's address passes for whatever is allocated in its slot
    next. It would be sound only by comparing with a weak.Pointer's
    handle word, which the sweep zeroes before the slot is reused -- two
    private facts of Go's runtime on every check by object, for a cost
    that shows only in a kept program's next run. A known cost, recorded,
    not a plan.
- *The JIT's fixed cost.* DeltaBlue's first run takes 8.9 ms with every
  compile in the background, against 5.1 ms interpreted, and allocates
  2.2 MB against 0.5 MB (Ryzen 5 3600). What makes up the difference is
  to be measured before anything is fixed.
- *When to compile.* Our interpreter runs close to Sparkplug's speed, and
  V8's budgets, which are set for Ignition, compile earlier than pays
  here. The thresholds are to be decided by measured cost and benefit,
  not by taking V8's. V8's are the interrupt budget and the invocation
  counts for Sparkplug, Maglev and TurboFan.
- *The baseline tier's compile speed.* 0.6 to 0.7 us an instruction, 90%
  of it in the stencils, and the background batches. This closes the two
  listed costs in stage 5's status: Mandreel's and DeltaBlue's first
  runs. V8 compiles Sparkplug code in batches. The compile's own work is
  cut since (stage 5's status, "The compile's own work cut"): Mandreel
  0.976 to 0.414 us an instruction on a Ryzen 5 3600, against the goal
  of 0.25.
- *A baseline compile's work, counted* (*done*). The baseline compiler
  counts its passes over a function (`Stats.Passes`), the bytes it
  emits, and the steps of its loops whose length is not the item's own
  (`Stats.Steps`): the scans of a loop's block for its head (`loops`,
  `prologue`) and amd64's assembler's rounds of shortening jumps
  (`Asm.Steps`), arm64's Finish walking its fixups once.
  `TestBaselineCompileLinear` judges a compile eight times the size by
  all three, no more than twice the steps an instruction: a pass that
  grows faster than its function no longer shows only in time. Each
  shape of the test takes a constant number an instruction, 0 to 1.33,
  at both sizes.
- *A function whose loops are a built-in's compiles late* (*open, a
  regression to be fixed*). A callback a built-in keeps counts each call
  once towards its budget, where it had counted two. With the JIT, Web
  Tooling's source-map takes 12% longer over runs 61 to 80 of 80 than
  with two: 143.0 ms (142.2 to 144.6) against 127.4 (126.9 to 128.6), one
  placement, medians of 4 processes a side, Ryzen 9 9950X3D2; runs 6 to
  10 are level, 142.9 against 143.6. `eachMapping`, called 8 times a run,
  is not compiled then. Its `map` and `forEach` are loops in Go that
  enter the callbacks' optimized code once for each element, about
  107,000 times a run. At run 101 the callback it runs under, which is
  given each of source-map's files, is compiled and takes it along as a
  callee, and the loops are native; counted twice, that came at about run
  50, and hid it. It does not compile on its own for two reasons:
  - a change of feedback is looked at only once the first budget is
    spent, and gives 500 calls more from there, however early it came
    (`jitRegWarmUp`);
  - a function of host operations alone is refused, and a call of `map`
    or `forEach`, which the compiler makes a native loop, is not counted
    as a loop (`regHostOnly`).

  With both lifted in a trial, `eachMapping` compiled at run 63 and those
  entries ended there; either alone changed nothing. The trial was
  counted, not timed: that the entries are the whole 12% is not shown.
  16 of Web Tooling's 18 tools give each input to such a callback; only
  source-map is timed for it.

  It is fixed next, by two changes:
  1. The budget is raised when the feedback changes, not when the first
     budget is spent, and `jitRegWarmUp`'s comment, which claims that
     already, is corrected with it. This moves when many functions
     compile, so it is checked with jitdiff and timed over every suite.
     *Done*: a fill of a cache of a function spending its budget that
     learns something -- a new entry, a holder, a site given up, never a
     hit nor a fill with what the cache held -- notes the change
     (`regFilled`, `jitICChanged`), with what is left of the
     budget then -- the runs and back edges counted since the last
     sample taken off -- and the caches' mark, the count of their
     learnings (`jitLearned`); once the budget is spent
     with the mark moved, what is left is jitICThreshold invocations'
     worth less the work done since that change, and from the check
     where a change no fill noted moved the mark since. As V8's
     NotifyICChanged raises the interrupt budget to
     minimum_invocations_after_ic_update times the bytecode's length at
     the change (src/execution/tiering-manager.cc, 476-478), the
     changing call's return then charging it. Counted: `eachMapping`
     first compiled at its 500th invocation, run 62.5, where it was at
     its 801st, run 100; over every suite, against the second change
     alone, Octane's compiles 1,823 to 1,924 and deoptimizations 528 to
     591, Web Tooling's 14,215 to 15,177 and 4,120 to 4,420 -- reads of
     a shape met after the compile, and sites not yet run, the
     interpreter's 500 invocations being whole lengths each where V8's
     return charges its offset, to be charged so next.
  3. A return charges its position plus one, as V8's
     UpdateInterruptBudgetOnReturn charges the return's offset
     (src/interpreter/interpreter-assembler.cc, 1449-1471). *Done*: the
     feedback dispatcher's returns and tail calls, baseline code's and
     the Go table's take the return's or call's position plus one off
     the work left (`regTickRet`), with the same instruction count per
     return. A budget is invocations of the code's reachable length
     (`RegCode`'s `Reach`): every body ends in a `ret_undef` that no run
     reaches after a `ret`, which V8's bytecode generator never emits, so
     a function that returns at its end charges exactly its budget's
     unit. The baseline tier's budget is counted in the same work. The
     runs a function made, for its feedback's budget and its native
     callers' frequencies, are its counts' runs since the arm or the work
     over a whole run's; counts are made with its call sites' caches, as
     before, not at the first arm. Counted with the JIT on a Threadripper PRO 9985WX:
     with no tier-up the call-heavy rows' instructions are the same as
     before; Web Tooling's, -n 10, 0.6% fewer; over every suite, against
     the first change, Web Tooling's compiles 15,178 to 14,612 and
     deoptimizations 4,421 to 4,226 (read/poly 705 to 633, method/unfed
     434 to 381), Octane's 1,309 to 1,269 and 351 to 326; functions that
     return early compile later (`call_fib_rec` at its 674th invocation,
     not its 399th). A tail call made 32 frames deep, where the baseline
     budget is not counted, runs 4 instructions more.
  2. The host-only rule counts a call of a built-in that the compiler
     makes a native loop (`map`, `forEach` and the like) as a loop.
     Dropping the rule whole is not the fix: `ArraySet.toArray`, compiled
     without it, is judged slow. *Done*: a method call whose cache has
     held such a built-in is one of the lowering's hints (`Hints`'
     `LoopCalls`), which the rule counts as a loop
     (`TestJITHostOnlyLoopCall`); timed with the first change.
- *A function's baseline code waits for its batch* (*open*). A function due
  its baseline code waits until its batch holds 1,024 instructions, 4 to
  12 runs in source-map. Beside the optimizing tier it counts towards the
  batch again only at that tier's checks, 400 to 500 calls apart. Open:
  whether the wait is to be shortened, and how, is decided from counts of
  the batches, their sizes and the waits over every suite.
- *A row that goes with placement*: `regexp_named` without the JIT, over eight
  placements -5 to +4% and +1.8% on average on a Ryzen 9 9950X3D2 and -2.4%
  over four on a Ryzen 5 3600, its instructions and allocations those of
  before and its hardware
  counters the same as the base's at two of them, within 3%. `forward_call0`:
  docs/known-issues.md, KI-66.
- *Open: one-object layouts* (`json_parse_new_layout`,
  `json_stringify_new_layout`): +5 to 12% over the same code with a
  layout's transitions bounded at 64, by instruction counts, after the
  sweep's drops took the weak pointer each such layout had: the shape held
  until a sweep and its parent's `more` entry. The two ways are in
  docs/known-issues.md, KI-66.
- *Open: `regexp_replace` with the JIT*, 16% slower on a Ryzen 5 3600. The
  round rewrote the code it runs: a global literal is now replaced in the
  string's own bytes, and captures and matches are collected in batches. Its
  time is to be taken apart by instruction counts, by function and by
  routine block, against `59758bb37`.
- *Open, not yet taken apart*: the rows at least 3% slower than at
  `59758bb37` at every one of four placements on a Ryzen 5 3600,
  besides those KI-66 and the items above account for (the rows of new
  layouts and of index keys, `prop_create`, `prop_clone`,
  `regexp_replace`):
  - with the JIT: `json_stringify_instances` +6.8%,
    `json_stringify_unique` +6.7%, `closure_many_locals` +4.9%,
    `string_code_point_at` +4.8%, `json_stringify_indent` +4.3%;
  - without it: `typed_i64_map` +7.9%, `json_stringify_indent` +4.6%;
  - and Web Tooling's chai with the JIT, steady, +4.7% over the four
    placements together (438.8 to 459.6 ms; +0.9% without). Not more
    work: twenty runs a process retired 88.5 billion instructions at
    `d864f05cb` against 88.9 at `59758bb37` with its runner's two changes
    and 88.4 at `1376c0a4a` (a Threadripper PRO 9985WX, medians of three
    processes).

  Rows of 3 to 9% move between runs on that machine: `array_fresh_pair`
  with the JIT read +6.4%, -0.5% and +9.1% in three runs of the same code
  (its code is the same but for one load's displacement). And
  `json_parse_last_differs`, `rest_param`, `float_toString` and
  `for_in_nested` were on earlier runs' lists and are not on this one.
- *Open, next: recovered hardware faults on Windows* (golang/go#81238, a
  Go 1.27 backport in golang/go#82978). Windows puts a hardware
  exception's frame on the faulting goroutine's own stack: about 11.7 KB
  on a CPU with AMX, where Go keeps 4 KB in reserve. A nil dereference
  recovered on a small stack therefore writes below the stack's bottom.
  Go 1.27.5 throws at once ("exception dispatched below goroutine stack
  bottom"); before, the heap was corrupted, found later as a pointer to a
  free object. CI's `TestJITBackgroundWorkerPanic` met it on a Xeon 8573C:
  the test dereferences nil on purpose. Two Go changes: CL 824724 throws
  where the frame would land below the stack, in 1.27.5 by the backport;
  CL 828724 sizes the stack's reserve by the host, the fix, not released.
  - The tests that recovered a deliberate fault panic explicitly, and
    `ssa.(*Value).String` checks for nil, which `fmt` had recovered about
    18,700 times in a run of the tests with the JIT. `faultcheck`
    (docs/tools.md) runs the tests under a runtime that reports each fault
    it makes a panic, and fails for one: none is left.
  - Considered, and not done: running the recovers that can meet a real
    fault with more stack in hand. Twelve of the engine's recovers can
    swallow one: the compile worker's, jit/crash's build and optimization,
    the lowerings', the backend's, the baseline's, the public guard
    (`Runtime.guard`), and in the WebAssembly engine a host function's
    call, the streaming decoder's and both tiers' compiles. A helper that
    grows a compile's stack by some 64 KB at its start would cost a clear
    per compile and still leave a compile deeper than that, or one whose
    stack a collection shrinks, exposed; it would guard only a compiler
    bug, on Windows, with AMX and the JIT on. The public guard runs on the
    host's goroutine, at every `Eval` and `RunJobs`, below frames of any
    depth: no headroom covers it cheaply. With Go 1.27.5 such a fault ends
    the process instead of corrupting it, and the cure is the runtime's.
- *Open, to be fixed next: the marking rule's test on arm64*.
  `TestJITSameWorkWhileMarking` failed once in CI's arm64 job of native
  code, at this round's tip. Under qemu it failed in 1 run of 8 at
  `59758bb37` and in none of 8 at the tip; on amd64 it failed in none of 60
  at either, its polls always the same.
  - The idle runtime's and the marking one's register code ran the same
    entries (9,668), host exits and deoptimizations.
  - They made 24,230 polls against 24,228.
  - Three tests' calls of Go differed by one or two: `prop_create` 962
    against 963, `random_shuffle` 27 against 26, `regexp_replace` 96,095
    against 96,093.
  - Their caches held 15,205,040 bytes of code against 15,205,104. arm64's
    code is as long as the heap addresses it builds need: one MOVZ, and a
    MOVK for each other 16-bit chunk that is not zero.

  The suspicion, not yet shown, is that a compile decides by such a byte
  count. 64 runs under qemu, each compile logged, did not fail. The fix
  comes with a test that a compile decides the same for two placements of
  the heap.

  At the round after, under qemu, it passed 56 runs of 56, 48 alone and 8
  in the package's whole run; the code held differed between idle and
  marking runs that did the same work, by 64 bytes to 3 KB, so the byte
  count alone fails nothing. What did make runs differ there: a cycle's
  count (`gcEpoch`), which a finalizer makes some time after its cycle,
  landing inside one run of a pair lets that run's call caches go mid-turn
  (`releaseRegCallsAtCycle`), and its call sites miss once each --
  `TestRegNativePolyStores` once met "call_w: 73 exits, 76 while
  marking", and one count forced into the marking run makes exactly those
  three. The comparisons now settle the count as they hold the collector
  and make a pair again when it moved (`nativeStill`, and
  `jitMarkingHeld` for this test). Whether the failure at `59758bb37` was
  of that kind is not shown. The native tests whose runs check counts of
  their own each run (`TestRegNativeMulImmInt32`, `TestRegNativeSteps`,
  `TestRegNativeMore5`'s property chain) need no retry: they count
  nothing a mid-run cycle moves -- a call cache let go of still enters
  native code once, through `regCallSlow`, and only counts of call
  exits see it, as `TestRegNativePolyStores`'s do. A cycle's count forced
  inside their runs while marking, at the first exit to Go there and at
  every seventh, left each passing at `d864f05cb`, plain and with the
  JIT. Closed.
- *What the round came to*, against `59758bb37` with the two changes of
  Web Tooling's runner that came with it (the loop that runs a tool hands
  each answer to one function, where it named the hashing itself), so
  that both sides run one loop. The tip's time over the base's, JIT and no
  JIT: on a Ryzen 9 9950X3D2 at two placements, before the round's two
  last fixes (`fillArray`'s loop and `JSON.parse`'s questions about index
  keys) and the JSON functions' anchors; on a Ryzen 5 3600 at four
  placements, at the tip.

  | Suite | Ryzen 9 9950X3D2, JIT | no JIT | Ryzen 5 3600, JIT | no JIT |
  |---|---|---|---|---|
  | V8 | 1.001 | 0.999 | 0.996 | 0.996 |
  | Octane | 1.002 | 0.989 | 0.992 | 1.004 |
  | Are We Fast Yet | 1.006 | 0.997 | 0.987 | 1.003 |
  | ssr | 1.009 | 0.989 | 1.017 | 1.016 |
  | Web Tooling, steady | 0.898 | 1.000 | 0.750 | 0.954 |
  | Web Tooling, first and steady | 0.840 | 0.894 | 0.768 | 0.847 |
  | 488 micro-benchmarks, geometric mean | 0.965 | 0.981 | 0.964 | 0.979 |

  On the Ryzen 5 3600, no benchmark of the suites is 3% slower. With the
  JIT, PdfJS is 4.6% faster, DeltaBlue 3.5%, Sieve 7.8% and Bounce 4.0%;
  without it, Sieve is 4.2% faster. With the two last fixes, at two
  placements on the Ryzen 9 9950X3D2 against the same base:

  | Suite | JIT | no JIT |
  |---|---|---|
  | Octane | 0.985 | 0.996 |
  | Are We Fast Yet | 1.002 | 0.995 |
  | Micro-benchmarks, geometric mean | 0.966 | 0.980 |

  Web Tooling's gain with the JIT is partly the base's slow mode, which
  the tip did not show: babel-minify took 212 ms at one placement of the
  base and 485 at the other, 207 at both of the tip's. On the Ryzen 5 3600
  much of it is that mode, met at two of the base's four placements: esprima
  took 260.7, 286.5, 2,219 and 2,213 ms there against the tip's 265 to 271,
  and espree 746, 759, 1,947 and 1,929 against 691 to 744; jshint, lebab,
  prepack, prettier, uglify-js and typescript went so too. In its steady
  runs only two tools are 3% slower there: source-map, below, and chai
  with the JIT. amd64's code over all suites is 3.7% smaller, nearly all by
  the loops' changes; Mandreel's is 4.3% larger and EarleyBoyer's 2.4%,
  their times level.
- *What the round after it came to*, against `1376c0a4a`, on a Ryzen 5
  3600 at four placements, Web Tooling one label at a time; the tip's
  time over the base's:

  | Suite | JIT | no JIT |
  |---|---|---|
  | Web Tooling, steady (the tools' sum) | 0.939 (11,779.4 to 11,059.8 ms) | 0.936 (11,045.4 to 10,337.4) |
  | Web Tooling, one run in its own process | 0.968 (17,816.4 to 17,250.4) | 0.953 (14,210.9 to 13,542.7) |
  | Octane | 1.007 | 0.999 |
  | Are We Fast Yet | 1.002 | 1.001 |
  | 494 micro-benchmarks, geometric mean | 0.997 | 0.993 |

  No Octane benchmark is 2% slower at every placement. The rows the round
  mends, with the JIT and without: `json_parse_index_keys` 23.7% and 24.3%
  faster, `json_stringify_new_layout` 21.5% and 19.2%,
  `json_stringify_index_keys` 7.8% and 10.7%, `index_for_in` 44.2% and
  3.1%; with the JIT `prop_create` 11.0%, `regexp_replace` 3.3% and
  `for_in_nested` 2.8%. What the JIT keeps and what a cut keeps are under
  the heap's item and KI-77.
  - *Left out, the slice rows*: `array_slice`, `array_slice_to_object`
    and `array_slice_objects` read 8 to 10% slower in the whole suite's
    run with the labels side by side, and are level by instructions, by
    the decoder's share and timed one label at a time. The decoder's
    share is 53 to 84 per 1,000 instructions and the cycles 370 to 408
    per 1,000 instructions in every build -- `59758bb37`, `1376c0a4a` and
    the tip, with the JIT and without, at two placements. Alone,
    `array_slice_objects` with the JIT took 3.27, 3.27 and 3.28 ns and
    4.03, 4.04 and 4.07 ns in the three builds, its collections and bytes
    the same. One label at a time, at four placements, the three rows
    read +1.2, +2.2 and +3.0%, each slower at two placements of four; side
    by side with the labels reversed, -0.6, -0.1 and +0.5%. They allocate
    heavily and collect thousands of times, and side by side the other
    label runs other rows beside them: the memory system both share is
    the difference.
  - *Open, unexplained*: slower by 3% or more at every placement in this
    run, though not in an earlier one: with the JIT `typed_i64_every`
    5.2% and `json_stringify_last_differs` 4.6%; without it
    `int_to_string_cached` 6.5% and `json_parse_exponents` 3.1%. And at
    some placements:
    `json_parse_new_layout` 2.4% with the JIT and 1.4% without,
    `prop_delete` 4.4% with the JIT and `int_to_string_uncached` 3.5%
    without at three of four. `int_to_string_uncached` runs the
    instructions it ran at the base, counted under qemu.
  - *Closed, not reproduced by count*: Octane's Typescript with the JIT,
    timed 0.8% to 1.5% slower at `d864f05cb` than at `1376c0a4a`. With
    the lock's toolchain (go1.27.3) and `-jitheld`, a steady run retires
    4.0881 billion instructions at `d864f05cb` against 4.0880 at
    `1376c0a4a`, first runs level (a Threadripper PRO 9985WX, medians of
    three processes); built with go1.27.5, 4.1054 against 4.0779, within
    the 0.85% its own processes spread.
  - *Open, for the call caches' work*: a run that a call answers without
    a frame does not always count toward its function's tier-up. In the
    Go table (other architectures, `QJS_NONATIVE`) a pure body's runs
    (`pureCall`) and a body of its this's property alone (`leafCall`)
    count none, hit or miss. The native handlers count a pure body's
    runs -- a cached call runs its frame, and a miss answered without one
    counts as that frame would (`regTickTail`, in `regCallSlow`) -- and
    no run of a body of its this's property, which they answer without a
    frame too. So the Go table and the native handlers differ on a pure
    body: 0 runs counted of a turn's 50 against 50.

#### The baseline tier and calls

- *Baseline code calls optimized code through Go.* Sparkplug code calls a
  function through the `Call` builtin, which jumps to whatever code the
  function has. Ours goes through Go, whose round trip the judgment of
  the callee's entries counts: Octane's Game Boy's `graphicsJIT`
  (gbemu-part2.js:7298) is judged slow for its baseline callers'
  crossings, not for its own code.
- *Typed baseline code is never flushed or reclaimed.* Closed in
  4591ffc63: the tier's looks flush and reclaim typed baseline code as
  they do ordinary code, keeping what a frame record points into, and
  code let go of while its module lives is made again at its next
  call (internal/jit/README.md).
- *A budget's restart reads the caches' mark when the budget is spent.*
  A change since the budget began restarts it at the check, when the
  budget is spent, not at the change. V8 raises the budget when an IC
  changes (`NotifyICChanged`). Since this landing the mark is compared
  only on the template it was taken from (`jitRegMarkMoved`). Compared
  across a kept Program's runs, it had kept React DOM's renderer out of
  optimized code for good in the fresh suite's ProgramBundle.
- *A kept Program's counted runs, lost with each template.* Not yet
  checked before this landing. In a Program run again, a function
  called fewer times a run than its budget's armed count loses the runs
  counted on each run's template when the next run makes a new one. In
  a test program whose function is called 300 times a run, the function
  was never compiled in 100 runs. Like the restart above, it comes from
  a budget kept per template rather than per function. The follow-up
  starts by checking whether the code before this landing shares it.
- *A target learned by its code is called, not inlined.* Done, both
  steps at once. A call learns its target by its code at the second
  closure of one function it meets, of any template instance, the caller's
  own among them (`jitLearnsByCode`), and inlines it behind a check of the code
  (`ssa.OpSameCode`, `OpCodeIs` among a polymorphic call's), its captured
  bindings read from the cells of the function the call calls
  (`OpUpvalueCell`'s Aux 3), as V8's TurboFan inlines a target its
  feedback cell names: a body that reads nothing of its closure but its
  captured bindings (`jitByCodeInlinable`). Projected: `la`'s 27 callees
  inlined again. Measured on ProgramBundle (on a Threadripper PRO
  9985WX): callees inlined in a run 22 -> 46 (366 -> 896 instructions),
  49 -> 76 over 200 runs; its calls of Go of functions over 200 runs
  534,298 -> 534,475, nearly all of them of functions with code, which
  jitIn leaves to Go (the follow-up below), so that the inlining did not
  move them. The same change ends a leak: code compiled for a callee by
  its object, and the learning, had held the closures a kept program's
  runs made, and through what they captured each run's state, for as
  long as the code lived (Typescript's live heap after 3 runs 364 MB
  against 158 now); the learning holds its targets weakly, and code that
  checks a callee by its code keeps none.
- *Calls of React's components left to Go by jitIn.* In ProgramBundle,
  about 28,000 calls a 40-iteration run (Price, Tags, Reviews, Rating and
  Product) are left to Go for a reason jitIn's classification of its
  refusals does not name ("left: other"). The check that refuses them is
  to be named first.
- *Leaf calls without a frame from native code.* These are counted
  nowhere, as before this landing. Whether to count them is a choice to
  make by timing.
- *The frame records' slot bound decides how much a large function
  inlines.* The bound on a frame's record slots (`abi.MaxRecords`, 320
  since the baseline tier's compile, 256 before) stops a large
  function's inlining before the inliner's own size budget does.
  `extra_carried_loops` in the micro-benchmarks' carried_exit_loops, a
  function of 85 registers, inlines 44 callees against 38 before this
  landing -- 36 with the frame records at 256 slots, which take two
  registers of each call window: the `s.add(d)` sites of its loops 3 to
  6 fit only under the larger bound, which costs 8.7 KB of code (139.7
  against 131.0 KB) and 48 more exits (486 against 438), and the row is
  4.6% slower on a Ryzen 5 3600 -- a listed cost of this landing. The
  bound was raised for small frames: at 256 call_mutual inlined 60
  callees against 76 at 320, and was 39% slower. V8 decides how much to
  inline by its inlining budgets -- the inlined bytecode's cumulative
  size and each callee's -- the frame's layout only a hard ceiling. The
  follow-up has the inliner's own size budget decide, the slot bound a
  ceiling alone.
  The loop rule (`maxInlineLoop`, stage 4) is the other bound of ours
  that decides before the budgets do, and DeltaBlue's planner shows what
  it costs. `Planner.prototype.addPropagate` gives its worklist, `todo`,
  a new `OrderedCollection`, to `addConstraintsConsumingTo` at each turn
  of its loop. That callee has a loop and is 79 bytes by the estimate of
  V8's bytecode, over the 62 a callee with a loop may be, so it is
  called, and escape analysis has `todo` made where it is taken: the
  call makes it on the loop's paths, the entry's path has it unmade, and
  the loop's header merges the two. Counted, not timed, over forty runs
  of DeltaBlue with the JIT, those objects are 29% of what native code
  takes from pools (19,312 of 65,600). V8 has no such rule: TurboFan
  inlines by the cumulative bytecode budget and each callee's, with the
  call's frequency (`min_inlining_frequency`), and this callee is within
  them. So the rule is to give way to the budgets with the frequency,
  not to be raised, in stage 4's timed commit, with Crypto's `am3`, the
  case the rule was made for, held by the timing. `todo` left unmade
  still has its array made: `add` pushes to it (Allocation, below).
- *The call of a callee that keeps its arguments.* Since the frame
  records, such a callee's entry tests whether its arguments are kept,
  keeps them out of line (`keepArgs`) and writes its whole Go frame,
  with the record's two words besides: args_read, whose callee reads
  `arguments` in a loop, is 7.4% slower in the interpreter on a Ryzen 5
  3600, and Are We Fast Yet's Json 3.3 to 3.9% slower with 1 to 4% more
  instructions retired, listed costs of stage 6. V8 has one frame layout
  for every interpreted and baseline frame: the caller pushes the actual
  arguments and the frame holds their count, with no frame of its own
  for an argument count that differs from the parameters' (the arguments
  adaptor frame is gone); a function that uses `arguments` makes the
  object in its own prologue, by bytecode (`CreateMappedArguments`,
  `CreateUnmappedArguments`), from the arguments already on the stack;
  and TurboFan's escape analysis removes the object where only its
  length and indexed reads use it and no parameter is mapped to it,
  reading them from the frame. So the follow-up does not trim the
  heavier entry: a callee that keeps its arguments takes the same lazy
  entry as any other, and its argument reads (`args_len`, `args_index`)
  and the object's making read the arguments where the caller's call
  window already holds them. To be judged by its own measurement on that
  machine.
- *The bridged entry's own cost.* A call the interpreter's handlers make
  of optimized code by the bridge costs about 20 ns more than their call
  of the same tiny body (34 ns against 14, Threadripper PRO 9985WX): the
  bridge's check, the frame the handler makes, the entry of the code in
  a context of its own, and the adapter back -- two calling conventions
  met at each call. Native code pays for it from about 16 turns of a
  loop's body on, and the entry judgment's charge (`jitSSAMinWork`)
  prices it. V8 has no such cost: interpreted, baseline and optimized
  frames are one layout with one calling convention, and the
  interpreter's `Call` builtin jumps to optimized code as to any code.
  Stage 6's one frame and calling convention would remove it, and the
  judgment's charge for such an entry with it.
- *The judgment's charge for a round trip through Go.* A stretch is
  charged `jitSSAMinWork`, 20 instructions' work, for an entry or a call
  of Go, which prices an entry by the bridge about right but a round trip
  through Go -- 600 to 900 ns in Typescript's first run, the glue of an
  entry or of a call of Go and the call -- far under: code whose calls of
  Go cost more than its work is judged to pay. Charging each crossing by
  what it costs is a change of its own, to be measured by itself.

#### Allocation

- *Arrays as escape analysis's candidates.* Escape analysis takes object
  literals and the receivers of constructions it inlines, no array.
  Counted, not timed, over forty runs of DeltaBlue with the JIT, the
  largest pool native code takes from is `OrderedCollection`'s
  `this.elms = new Array()`, 41% of the takes (26,736 of 65,600); of the
  objects, all but `todo` above and about 1% escape into the constraint
  graph, made in any engine. V8 14.6's TurboFan takes an array as it
  takes any allocation. Its escape analysis (escape-analysis.cc) tracks
  every `Allocate` of a constant size while a graph's tracked objects
  total under 1,300 bytes (`kTrackingBudget`), and keeps one unmade while
  each of its uses is one it knows: a field's load or store at a known
  offset; an element's load or store at an index typed as one
  non-negative integer (`OffsetOfElementsAccess`), a load at any index
  of an array of one or two elements becoming that element or a select
  of the two; a map's check or comparison; a reference comparison; and a
  frame state, from which the deoptimizer makes it. Any other use has it
  made. JSCreateLowering makes an array of constant size in four forms:
  `new Array()`, the array and a backing store of four holes
  (`kPreallocatedArrayElements`); `new Array(n)` with n typed as one
  integer from 0 to 16 (`kElementLoopUnrollLimit`), n holes; `new
  Array(a, b, ...)`, its values; and a literal with an allocation site,
  copied from its boilerplate up to 3 deep (`kMaxFastLiteralDepth`), its
  elements shared rather than copied where they are empty (`[]`) or
  copy-on-write. Any other `new Array(n)` allocates a backing store of a
  variable size, which escape analysis cannot track. `push` and `pop`
  are lowered to code that may grow the store (`MaybeGrowFastElements`,
  a use escape analysis does not know) and reads or writes it at the
  length, a variable index, so the array and its store are made. So
  DeltaBlue's `elms`, which `add` pushes to and `removeFirst` pops, is
  made in V8 too. Arrays as candidates would leave unmade the arrays a
  function makes of a fixed size and reads at constant indices -- pairs,
  small tuples, `new Array(3)` filled at 0, 1 and 2 -- not a worklist:
  to be counted over the suites before it is built. DeltaBlue's 41% is
  for the pools' refill to make cheaper.
- *DeltaBlue is slower with cores to spare than at one thread.* 20,000
  runs with the JIT take 7.72 s at GOMAXPROCS=12 against 7.12 s at 1
  (Threadripper PRO 9985WX; 3.7 s against 3.2, +15%, for 10,000 runs in
  an A/B pinned to as many CPUs). At one thread the runtime yields
  to the collector while it marks (Config.GCYield): the marking runs in
  what is the script's time, and the script never runs while it marks.
  With cores to spare the marking runs beside the script, which then
  runs under the write barrier and allocates black for longer: the
  marking's CPU is 2.75 s against 1.21, and the pools' refills, the same
  objects, take 1.29 s of the script's thread against 0.83 s, their
  mallocgc 0.78 s against 0.64. A finding to study, not a
  plan: what of the difference is the barrier, what the allocation while
  marking and what the machine's caches shared with the marking workers.
- *The pools' refills, measured and parked.* DeltaBlue's refills, a call
  of Go when a pool runs out, are 11.6% of its run at one thread (0.83 s
  of 7.12 s) and 1.29 s of the script's thread at 12 (16.7% of the
  wall): about 18 ns an object, 14 of them mallocgc and 4 the header Go
  writes (rootFor, setRoom, embedArrayExt, ensureShape). Two levers were
  measured and parked. Bare blocks, the header written by native code at
  the take, would save the refill's share that is not mallocgc, 23% of it
  at one thread and 40% at 12: at most about 2% of DeltaBlue's run at one
  thread and 6% at 12, the takes' own stores less, against 27 take sites
  in each emitter. Refilling ahead on a helper goroutine moves a refill's
  CPU to another core rather than removing it: an embedder running a
  runtime on each core pays it whole, as it pays a background compile.
  What removes the cost is an allocation the engine owns, a bump in a
  heap of its own: stage 10. Slabs carved from one Go allocation, the
  middle way, failed on retention ("Allocation in the Go heap").

#### Older items

- An inlined walker's call of `this.pre` that cannot be made as a frame
  call (Typescript's `walkListChildren`, `AstWalker`'s walk inlined in
  it).
- An epoch in the inline cache's entry for the handlers' reads of
  globals. V8's global loads depend on the property cell, which is
  invalidated when the global changes.
- The memory of the test suite on 386.
- The baseline tier's stress test's failures, seen only under qemu-user
  under load (AGENTS.md, Validation). They need a native reproduction
  before anyone chases them.

#### Not pursued, with why

- *A fast mode of the optimizing compiler:* a second, cheaper pipeline
  beside it. On DeltaBlue its compiles cost about what Maglev's do for
  the same code; on Typescript about twice Maglev's a compile. Making the
  one compiler faster is the follow-up above (First runs), not a second
  mode.

### Stage 7: the object model, dependencies and numbers

18 to 23 weeks in all (*estimate*), in steps that land alone; medium risk,
the last steps' high. Depends on stage 1's lattice. Planned as one landing
of 10,000 to 14,000 lines with a layout change at its center, it was
measured again before it began (2026-12-22, at 68e0be234), and is smaller
and cut differently for it.

- **What of it exists.** The dependency registry, its commit at an install
  and its eager and lazy invalidation, the no-elements protector and the
  chains' validity cells (internal/jit/README.md, "Dependencies"), landed
  with stage 6's follow-ups; constant methods, built, measured nothing and
  parked. Of int32s, truncated arithmetic, int32 keys, a loop's int32 phis
  and their bounded steps. Of c1, the storage: an object's values sit in its
  own allocation, up to eight of them, but no shape says so, and every read
  loads the table's address. Not at all: the global object's cells as
  dependencies, constant globals and fields, elements kinds, int32 fields.
- **What is there to gain.** Instructions of the whole process, the
  collector's threads included, sampled with the JIT over every benchmark
  (AMD Ryzen Threadripper PRO 9985WX), the mean of each suite:

  | | V8 | Octane | Are We Fast Yet | Web Tooling | most |
  |---|---:|---:|---:|---:|---|
  | int32 and double conversions | 3.8% | 2.6% | 0.2% | 0.0% | Crypto 24% |
  | elements: class, key, bounds, tag, hole and flag checks | 10.8% | 5.6% | 7.3% | 0.7% | NavierStokes 54% |
  | global cells | 2.0% | 0.9% | 0.4% | 0.0% | Richards 6% |
  | the values' table's address | 1.4% | 0.7% | 2.2% | 0.5% | NBody 6% |
  | shapes of receivers | 2.4% | 1.2% | 2.8% | 1.0% | List 9% |
  | prototypes' holders | 0.7% | 0.4% | 1.0% | 0.3% | List 3% |

  A share is no gain: the table's address is a dependent load, 1 to 6% of
  the instructions and up to 11% of the cycles, where the identity checks'
  0.6% were worth nothing. So each part was bounded by an experiment, its
  checks left out of the code or its int32s written into the program,
  cycles on the same machine, not idle:

  | | NavierStokes | Crypto |
  |---|---:|---:|
  | elements' class tests left out | -2% | 0% |
  | elements' tag, flag and NaN checks left out | -6% | 0% |
  | both | -9% | -3% |
  | the program's int32s written as such | -10 to -13% | -21 to -23% |
  | all three | -23% | -33% |

- **The steps,** in this order (D14), each with its gate; D and E wait until
  A and B2 are timed on the Ryzen 5 3600:

  | | Step | Gate, besides the usual |
  |---|---|---|
  | A | **An element's class told once.** An element read or write tests its receiver's class again to tell an Array from a typed array, though its guard has just looked: at a site whose lattice met Arrays alone, a guard of an Array, which the facts, the numbering and the peeling already carry, and an access that tests none | fewer instructions on NavierStokes, Queens, Sieve and Crypto, no deoptimization more |
  | B1 | **c1 as a dependency: the promise.** A shape says whether every object of it has its values in its own allocation: a mark for "some may not", which a child shape inherits and which marks the shape's whole subtree. With it a checker, over the live heap, that no object breaks a promise its shape makes, and the counts | the checker clean over the package's tests, test262 with the JIT and Web Tooling before any code relies on a promise; the interpreter level |
  | B2 | **Reads, writes and adds by it**, the value at the object's address and an offset, the code listed on the shape, and invalidated, eagerly and lazily, as the mark is set | List, DeltaBlue, Richards and Bounce 4% faster or more; each way a promise breaks tested with a frame live across it |
  | B3 | **Rooms**: a constructor's first seven objects made with room to spare, trimmed after by a tracking like V8's slack tracking, and an object of up to 78 values one allocation | the share of accesses it serves; Typescript's peak memory within 2% |
  | C | **The global object's bindings as V8's property cells**: constant until a second write, folded or read with no check of the epoch, their code listed on the binding. A constant one stays out of the write caches, so its second write goes to Go, which invalidates | Richards and EarleyBoyer |
  | D | **int32 as a representation chosen by use** (below) | Crypto 15% and NavierStokes 8% faster; no compile phase a tenth slower |
  | E | **"Every element is a number"**, a promise over today's storage: a byte beside the class, kept by every store, going one way as V8's kinds do. A broken one reads a wrong number, never wrong memory, since a number's word always holds a double | the interpreter's array rows level |

- **c1 is a promise, not V8's split.** V8 fixes a map's in-object
  properties and puts those past them in a store of their own, so that its
  fact cannot break. Here an object that outgrows its room moves all its
  values, and the fact is one the code depends on. The interpreter and
  Go's 240 uses of a table, which a split would have ask "in the object or
  in the store", are unchanged. Prototyped, with B3's rooms in a crude form
  on both sides, cycles: List -11%, DeltaBlue -8%, EarleyBoyer -6%, Richards
  and Bounce -5%, Splay -3%, CD +1%, Towers 0%. Over three runs of each
  benchmark no promise code relied on broke in the V8 suite, Octane or Are
  We Fast Yet, and 12 did in Web Tooling's tools; with the crude rooms 140 of
  3,314, 4%. A break is real all the same: the prototype invalidated
  nothing, and RayTrace's one break, in a longer run, drew a wrong picture.
  The split is looked at again if more than 5% of the shapes relied on break
  in any suite, a share each B step reports. What limits it is how many
  accesses qualify: all of Richards', half of DeltaBlue's, 3 to 19% in Web
  Tooling, 15 to 60% there with the crude rooms, which cost Typescript 11%
  of its peak memory.
- **C: what makes a global binding constant.** The bindings are the
  properties of a realm's global object and its script-level let, const and
  class. One is constant from its first value on -- undefined, which a var
  has before its initializer runs, and the mark of the dead zone are none --
  until something ends it, and it then varies for good. Compiled code has a
  constant binding's value in it, tests nothing, and is listed on the
  binding's cell, whose end invalidates it before the change is made. What
  ends one:

  | | Ours | V8's property cell |
  |---|---|---|
  | another value assigned, by any path: a name, a property of the global object, a key, a built-in, the host, another realm | varies | constant type while the kind stays, a small integer or a stable map; then mutable |
  | the same value assigned (`var NS = NS \|\| {}` in a second script) | stays; compared bit for bit, objects and strings by identity | stays; compared as tagged values, a heap number by its address |
  | a function declared again, a `var` run again with a new value | varies, as an assignment | as an assignment |
  | `defineProperty`: a value, a getter, an attribute; `Object.freeze` | varies | a getter replaces the cell; read-only deoptimizes once |
  | read-only and not configurable, from then on | folded, no dependency | folded, no dependency |
  | `delete` | varies, under that name if it broke code | the cell goes; one added later is new and constant |
  | a script's let, const or class of the name, which shadows the global object's | varies | mutable (`InvalidatePropertyCell`) |
  | a realm made a context (`Contextify`) | every binding of its global object varies | contexts read through interceptors |
  | sloppy direct `eval`, `with` | none: names their code looks up are compiled as no global's | none |
  | `eval` in global code | its `var` is a configurable property, deleted or assigned as any | the same |

  V8's is read from `PropertyCell::UpdatedType`, `PrepareForAndSetValue` and
  `JSNativeContextSpecialization::ReduceGlobalAccess` (main, December 2026);
  its script-level let and class are slots of a context, with cells of their
  own kind. Ours differs in four ways. Undefined is no constant, where V8
  folds it until the first assignment. There is no constant type: a binding
  that varies is read and written in its slot as today, its value's kind
  tested. A name that varied never becomes constant again. And no cache holds
  a store to a constant binding: Go makes one of another value, and ends the
  constancy; the writes after it take the caches' way.

  **What a break costs.** The code listed on the binding is compiled again,
  after the 400 runs any invalidated code waits. A name ends once for a
  realm, so a program breaks its code at most once for each global that code
  reads; V8's bound is one for each change of the cell's type, and none for
  a name deleted and added again. A program that writes a global often pays
  once for it, most often before any code has read it, and then runs as it
  does today. Prototyped: over ten runs of each of Web Tooling's tools and
  two to twenty of the V8 suite, Octane and Are We Fast Yet, 67 of 5,869
  invalidations were a constant's end, every one in Octane. At its worst --
  a function that reads 100 globals, compiled again before each of them is
  written in turn -- the program takes 43 ms for 19, 0.24 ms a break, and
  then runs as before.

  **What must hold.** (1) An assignment of the value a binding has leaves it
  constant however often it is made: the handlers and the code compare the
  value and store nothing. Left to Go eight times and then taken to vary, a
  loop of them had its code compiled again, 0.5 ms once. (2) The names that varied are kept only where that bounds
  the breaks, once code was broken for them: a program that uses the global
  object as a table, adding and deleting names, must not grow a table of
  ours. (3) A build with the verifier's tag compares every constant's cell
  with the slot at each change of the object's layout. (4) Each row of the
  table is a test, those of a write with a frame of the code live across it:
  in its own frame, in a callee and in one it inlined.
- **int32s are not a rewrite of each site.** Prototyped so, an int32
  operation wherever a site's operands had met int32s alone, Crypto's
  instructions rose 5 to 25% and NavierStokes gained 4% at most: an int32
  made of a double costs its check, and is worth it only where its uses want
  one. V8 chooses by use too (Maglev's phi representation selector,
  TurboFan's simplified lowering). So D is a pass over the uses in place of
  ssa/ints.go's rewrites; a site's deoptimizations gain a rung, from int32
  to number before generic, without which an overflow made NavierStokes'
  index sums calls of Go; the lattice gains a bit for a result that was no
  int32, as V8 tells kSignedSmall from kSignedSmallInputs; and an int32's
  spill is one word, not a Value's two, am3 wanting more than the seven
  registers amd64 has for it.
- **The tests that watch D.** `loop_arith` leaves the int32s on its
  thirteenth turn and ends at -Infinity, and `int_arith` is one sum of one
  product. So there are five micro-benchmarks more, each for one part of the
  pass. `int_sums_bounded`: values made by sums, a difference and
  a product that nothing truncates, whose uses are more of the same and
  comparisons, chosen as int32s together, their phis too.
  `int_across_call`: two such values live across a call nothing inlines,
  their saves a word each and no conversion on either side of it.
  `int_spilled`: twelve in one loop, more than amd64's registers, so that
  the one-word spill is seen apart from am3's other work.
  `int_div_fraction`: a site whose operands are int32s and whose result is
  none, which the lattice's new bit has to keep a double from its first
  compile. `int_mul_negative_zero`: a product that is -0 one time in four
  and is kept, which takes the site down the new rung, to number, once, and
  not to generic nor again; its result shows a -0 lost. D is to make the
  first three faster, and the last two no slower and with no
  deoptimization more than the one the rung costs.
- **Not taken now:** elements stored as int32s and doubles in memory the
  collector does not scan. It buys the cache and the marking, and of what
  the collector scans in Web Tooling, 187 to 224 MB, arrays of int32s are
  1.3; most of the rest is the programs' own compile and code records, a
  subject of its own. Every reader of an element would change with it, and
  a store missed would be memory unsafe. It waits for a program that needs
  it. An int32 kind over today's storage is not worth its check at each
  store, and int32 fields (W9) stay with the engine heap's decision.
- **Gain:** the composite **+6 to +11%** (*estimate*, from the bounds
  above), where the plan had +16 / +28 / +49%. That figure divided what the
  code then cost over V8's by what stage 7 would close; much of the
  difference has since gone to stages 4, 6 and 7b, or is registers and
  allocation. Typescript and Web Tooling, 23% of whose instructions are in
  optimized code, gain little but from B.
- **Interpreter:** A, B's reads and D change no plain handler; C costs a
  written global one miss; E's store trades the old element's hole test for
  the byte's.
- **Gate:** the interpreter's property and array micro-benchmarks, none 3%
  slower at every placement; test262 whole; `TestIntendedInlining`; and
  jitdiff over every suite, with each step's own counts in `-jitreport`.
- **Status:** A landed. An element's class told once: the instructions of
  NavierStokes -11.1% (bounded at -12.6%), Crypto -6.3%, Permute -5.1%,
  Queens -1.4% and Towers -1.3%, the rest level (the whole process, AMD
  Ryzen Threadripper PRO 9985WX), and no compile or deoptimization more in
  any suite. A site that turns from Arrays to typed arrays deoptimizes
  once, where it had been compiled again without. In time, on a Ryzen 5
  3600 at four placements: the V8 suite -0.9% (NavierStokes -4.6%, Crypto
  -2.0%), Octane, Are We Fast Yet and ssr level (Permute -4.0%, Queens
  -1.4%), Web Tooling +0.4% steady and +0.1% first run, the
  micro-benchmarks 0.997 by the geometric mean.

  Beside the steps: native polls sweep what returned calls left, as the
  interpreter's back edges do, and either sweep lets go of the native
  loop's states (docs/calls.md, "What a returned call leaves"). Are We
  Fast Yet's DeltaBlue keeps 35.3 MB live where it kept 40.7, Havlak 36.6
  where 40.5; every other program is level. What code still holds
  strongly of what a program made is the larger part of that subject:
  the closures its inlined calls were compiled for, 62 MB of Typescript's
  live heap.

  B landed: a layout says whether its objects hold their values, code
  relies on it, and a constructor's first objects have room to spare
  (internal/jit/README.md, "Values inside the object"). The promise broke
  for 44 of the 9,064 layouts relied on in Web Tooling (0.5%) and 3 of 493
  in Octane's PdfJS and Typescript (0.6%), over ten runs each, and in one
  run for none in the V8 suite, Are We Fast Yet, ssr and the
  micro-benchmarks. Of the cases compiled, those that load no table's
  address are 98% in Are We Fast Yet, 90% in the V8 suite, 54% in Web
  Tooling and 35% in Octane. Instructions: Bounce -4.4%, List -2.8%,
  Richards -1.3%, DeltaBlue -0.9%, babylon -11%. Peak memory: Typescript
  456 MB before, 462 after (the median of 40 runs a side, +1.2%), and from
  -2.1 to +1.9% on Web Tooling's tools (10 runs a side).

  Left open: a property site that has met more than four layouts keeps
  filling, sixteen times at most, and each fill counts as a change its
  function's compile waits after, where V8 changes such a site once, to
  megamorphic. Objects of many properties now share layouts where each had
  its own, so prepack has functions that wait so (defineNativeMethod, 3,140
  runs in the interpreter over ten of the tool's), at a cost under 0.01% of
  its instructions.

  C landed: a global binding assigned once is a constant of the code that
  reads it (internal/jit/README.md, "Constant globals"). Instructions
  against B, the whole process: the V8 suite's Richards -12.1%, EarleyBoyer
  -5.4%, DeltaBlue -3.3%, Crypto -1.1%, RayTrace -1.0% and Splay -1.0%;
  Octane's Mandreel -8.0%, PdfJS -0.7% and Box2D -0.7%; Are We Fast Yet's
  Bounce -1.4%, NBody -1.2% and Storage -0.9%; the rest level; the
  micro-benchmarks 0.995 by the geometric mean. A loop's counter that starts
  as a step of a step is an int32 with it: from 28 to 24 instructions a turn
  of a loop from n - 1 down.

  Left open: a write of a global that varies still kills every binding's
  and every property's cell the analyses hold, a constant one's aside.

### Stage 7b: the backend

3 to 5 weeks, 2,000 to 4,000 lines, low risk. Needs nothing of stage 7
and may go before it; the projection counts it after.

- **Builds:** W5, W6 and W7 (above), and W8, lsra's coalescing, slot
  colouring and liveness taken into mir, a part at a time.
- **Gain:** the composite +1.6 / +3.3 / +6.8%, more of W6 once stage 7's
  int32 phis want registers; Typescript small. W8's is measured, not
  projected.
- **Compile time:** neutral: optimize +3 to 5% for `thread`, emit -2 to
  3%. W8's coalescing adds to the hints phase what its webs cost, which
  the lsra shadow puts at 1.0 to 5.7 ms a run against the hints' 0.8 to
  3.4 (Typescript 4.9 against 3.4); its liveness costs less than mir's
  on all five programs (Typescript 11.5 against 16.2 ms).
- **Gate:** `compilediff native` showing only the intended instructions;
  `internal/jit/verify`'s encoders; Richards, Crypto and NavierStokes at
  the JIT offsets; `-jitcompile 10` per phase. For W8, the lsra shadow's
  spill cost, edge cost and slots no worse than mir's on any of
  Typescript, zlib, Mandreel, PdfJS and Gameboy, and the edge cost
  approaching lsra's, before anything is timed.
- **Status:** landed, W5 to W8 (internal/jit/README.md, "The backend":
  live-range holes, coalescing, spill slots, the host's CPU, jumps off
  32-byte boundaries).
  - **W5.** A merge that only tests its boolean phi is threaded to its
    targets; a branch tests an unboxed double, or takes the flags of the
    comparison that made its boolean; a single-use branch condition sinks
    into its branch; a loop's header keeps two double constants, shared
    by their bits; floating-point arithmetic reuses a dying operand's
    register, three-operand on AVX hosts, either operand's on arm64.
  - **W6.** On amd64 short runs of integer arithmetic borrow R11 and DX;
    arm64 converts to int32 in its allocated register, by FJCVTZS where
    FEAT_JSCVT is (Richards' `schedule` 24,860 to 23,460 bytes on an
    Apple M5 Max).
  - **W7.** Monomorphic own properties are read and written at their
    displacement from the property table; an exit names the table and
    the slot.
  - **W8.** Dense block liveness; registers first and spill slots after
    the scan, spill classes for phi pairs that both spill, slot colouring
    of disjoint ranges; register-pair exchange and local phi coalescing
    after the scan; live-range holes in the scan and the calls' saves;
    call-crossing intervals split before their first saving call. Held
    compiles (`jitquality`), base against now: Octane's edge moves 6,858
    to 3,272 and its spilled values 31,611 to 29,370 over 2,482 compiles,
    its code 57.2 to 55.5 MB; Are We Fast Yet's edge moves 448 to 265.
    Each of W8's later passes taken out alone (two placements, Ryzen 9
    9950X3D2): the holes buy Are We Fast Yet 0.8%, Octane 0.3% and the V8
    suite 0.2% (Octane's edge moves 5,242 to 3,272), the exchange and the
    local phis each a few hundred of Octane's moves, the colouring 0.6%
    of its code; none moves a suite by more than its spread.
  - **Measured against the projection** (1.02 to 1.07 on the composite).
    Two placements with the JIT, Ryzen 9 9950X3D2, base e71f19553 against
    the stage: the V8 suite's fixed work 2.4% less (Richards 10%, Crypto
    5%, NavierStokes 11%), Octane 0.4%, Are We Fast Yet 3.1%, Web
    Tooling's steady runs 4.1%; the micro-benchmarks' geometric mean 1.6%
    lower. Four placements on a Ryzen 5 3600: the V8 suite 4.1% less
    (NavierStokes 18%, Richards 10%, Crypto 8%), Octane 0.3%, Are We
    Fast Yet 2.1%, the micro-benchmarks' geometric mean 1.6% lower, Web
    Tooling's steady runs 2.2% and 7.7% less in two runs of the whole
    suite, whose single-process rows changed sign from one run to the
    next (typescript +18% and -10%) and were level each in a process of
    its own. The low end of the projection.
    Rows slower at every placement are explained. On Zen 5, 2-cycle
    float loops whose constant operand is now held in a register rather
    than reloaded (`empty_do_loop`, `forward_call2`, `array_fresh_pair`:
    5 to 10%, the same loops in isolation 11%, at any alignment). On
    Zen 2, with each loop moved by 0 to 56 bytes: `asm_switch` and
    `array_in` follow where their loops fall (the stage faster at half
    the offsets, level best against best); `typed_read_mixed`'s
    out-of-line typed reads joined through a block of their own, a
    second taken jump on every read, which the stage's last commit of
    code removes (the row then 3% below the base); `private_method`'s
    loop, three instructions shorter, takes 0.75 cycles a turn more
    (4.7%), all of them dispatch waiting on retire tokens, the retire
    queue full (PMCx0AF's RetireTokenStall: 12.7 cycles a turn against
    11.4 with one NOP more; no scheduler, ALU, AGU, load or store queue
    token short), the front end ruled out -- every op from the op cache,
    no BTB correction or redirect, the same store forwarding, the same
    time at 16 offsets -- while one more op of any kind, a 1-byte NOP
    that no scheduler sees included, takes it back: why retirement
    falls behind at that op count is not resolved (level on Zen 5;
    under the 10% a new tier may carry). And the JIT's Go-call path
    moved with no anchor of the layout lock: `stale_site_objects` 15 to
    18% on Zen 5, the same instructions (5% faster on Zen 2), and Are We
    Fast Yet's `Bounce` 7% on Zen 2, its native code as fast and the
    time in the unchanged Go of the for-of's start and the object pools
    (10% faster on Zen 5).
  - **Compile time** (`-jitcompile 10`, five runs each alternated on one
    pinned core, medians, Threadripper PRO 9985WX), base against the
    stage, ms a run:

    | Phase | Typescript | Mandreel | zlib | PdfJS | Gameboy |
    | --- | ---: | ---: | ---: | ---: | ---: |
    | build | 107.3 → 106.3 (-1%) | 14.20 → 13.83 (-3%) | 17.42 → 17.25 (-1%) | 11.86 → 11.34 (-4%) | 17.97 → 17.46 (-3%) |
    | optimize | 67.7 → 71.0 (+5%) | 10.72 → 10.95 (+2%) | 12.68 → 12.47 (-2%) | 9.97 → 10.22 (+3%) | 11.39 → 11.65 (+2%) |
    | uses | 13.98 → 15.40 (+10%) | 2.11 → 2.23 (+6%) | 1.89 → 2.03 (+7%) | 1.78 → 1.93 (+8%) | 2.52 → 2.75 (+9%) |
    | liveness | 8.32 → 4.51 (-46%) | 1.05 → 0.64 (-39%) | 1.83 → 1.65 (-10%) | 1.08 → 0.59 (-45%) | 1.17 → 0.74 (-37%) |
    | hints | 1.25 → 3.02 (+142%) | 0.14 → 0.31 (+121%) | 0.21 → 0.34 (+62%) | 0.24 → 0.46 (+92%) | 0.21 → 0.43 (+105%) |
    | scan | 11.07 → 15.34 (+39%) | 1.41 → 2.10 (+49%) | 1.88 → 2.07 (+10%) | 1.70 → 2.23 (+31%) | 1.64 → 2.23 (+36%) |
    | saves | 3.72 → 3.96 (+6%) | 0.20 → 0.22 (+10%) | 0.12 → 0.13 (+8%) | 0.60 → 0.63 (+5%) | 0.49 → 0.48 (-2%) |
    | records | 1.97 → 2.14 (+9%) | 0.14 → 0.16 (+14%) | 0.28 → 0.29 (+4%) | 0.24 → 0.26 (+8%) | 0.14 → 0.16 (+14%) |
    | emit | 45.0 → 46.5 (+3%) | 8.26 → 8.46 (+2%) | 2.43 → 2.45 (+1%) | 7.05 → 7.14 (+1%) | 10.15 → 10.64 (+5%) |
    | total | 280.5 → 288.8 (+3%) | 41.7 → 42.6 (+2%) | 40.1 → 40.0 (-0%) | 37.4 → 37.6 (+0%) | 50.1 → 51.1 (+2%) |

    The build, optimize and emit phases stay within 5%; zlib's build,
    12% slower in the median of three runs taken beside other work, is
    level here and in a profile of its compiles (`ssa.build` the same
    share). The uses phase grows 6 to 10% (Typescript's 10.2%) for the
    same work as the base's (Open, below). The records grow 4 to 14% (a
    hundredth of a millisecond on the small programs). Typescript's
    compiles' objects fell from 35,291 to 15,155.

    Each of W8's later passes taken out alone -- its cost on Typescript,
    ms a run and against the base's phase above -- and
    what it buys (held compiles, `jitquality`; two placements with the
    JIT, Ryzen 9 9950X3D2, the stage against the stage without it):

    | Pass | Its cost | Octane's edge moves | Are We Fast Yet | Octane | V8 suite |
    | --- | ---: | ---: | ---: | ---: | ---: |
    | live-range holes | hints 1.66 (+133%) | 5,242 → 3,272; spilled values 30,482 → 29,370 | -0.8% | -0.3% | -0.2% |
    | spill-slot colouring | scan 2.10 (+19%) | level; code 55.8 → 55.5 MB | -0.2% | +0.3% | -0.1% |
    | register-pair exchange | scan 1.75 (+16%) | 3,579 → 3,272 | -0.4% | +0.5% | -0.5% |
    | local phi coalescing | scan 1.56 (+14%) | 3,590 → 3,272 | -0.3% | -0.5% | +0.1% |

    The liveness' fall is the dense sets. The hints' and the scan's
    growth, past AGENTS.md's tenth, is these four passes', which the
    owner accepted for what they buy, with their cost to be cut (Open).
  - **Intel's JCC erratum.** On Intel's Skylake-derived cores, hot jumps
    are laid off 32-byte boundaries (`abi.CPU`'s `PadJCC`). Intel's table
    of the affected cores lists 06_9EH (Kaby and Coffee Lake H and S) at
    steppings 9, A, B and D; detection adds stepping C, the Core i9-9900K's
    P0, which Red Hat's table of Intel's November 2019 microcode lists
    with the JCC erratum among its fixes (microcode 0xC6 on). On that
    Core i9-9900K, padded against the same code unpadded: the
    micro-benchmarks' geometric mean 0.6% lower, the rows whose jumps had
    come onto the boundaries 5 to 19% faster, the suites level. No AMD or
    arm64 host pads; `QJS_JIT_PADJCC=1` runs padded code anywhere.
  - **Open.**
    - The hints' and the scan's new work, made cheaper with the code the
      same (`compilediff native` with `-jitheld`: amd64's code of Are We
      Fast Yet's 297 compiles, the V8 suite's 100 and the
      micro-benchmarks' 978 the same, arm64's spills the same): the
      holes' ranges read each block's live-in and made rows alone, a
      range ending or beginning only where a value's run of blocks does,
      and the dense liveness marks only the values with two ranges or
      more; the exchange looks only at the intervals the scan gave a
      chosen register; the colouring marks a value's run of blocks
      crossed at once, as the run ends; the passes over the phis walk the
      blocks that have them. `-jitcompile 10`, five runs alternated,
      medians, Threadripper PRO 9985WX, the stage against now, ms a run:
      hints Typescript 3.06 → 2.56, Mandreel 0.31 → 0.27, zlib 0.35 →
      0.32, PdfJS 0.46 → 0.41, Gameboy 0.43 → 0.36; scan 14.97 → 14.02,
      2.12 → 1.97, 2.10 → 2.02, 2.14 → 2.04, 2.16 → 2.04; the scan's
      steps 18 to 23% fewer (11% on zlib). What remains against the base
      before the stage is the passes' own work. Typescript's hints, 1.24
      → 2.53: the ranges about 0.8 ms of it, the groups' joins that check
      them about 0.5. Its scan, 11.04 → 13.85: the colouring about 1.9
      ms, the exchange with its edges 1.3, the local phis 0.7, the scan
      and the slots' assignment together 0.9 below the scan that had
      assigned them. The dense rows took its liveness 8.17 → 4.39, so
      that the allocator's phases from the liveness to the scan take
      20.45 → 20.77 ms (+1.6%), and 2 to 7% more on the other four. The
      uses walk does the same work as before the stage -- the same calls
      of its closures, over the same values -- and takes 2 to 8% longer
      for each: about half the spill homes' checks of each value (W6),
      their call now behind `pointerGuard`, the rest within what code
      layout moves the walk, ±3% between builds of the same walk.
    - A layout-lock anchor for the JIT's Go-call path
      (`jitRegGoCallFromRun`, `jitRegPinLevel`, `jitRegRunTopAt`,
      `jitRegNestedCaller`, `jitRegNestedBeginRunAt`, `addMark`): the
      compile path's allocations moved them 224 bytes with no change to
      their code, and `stale_site_objects` ran 15 to 18% slower on Zen 5
      (5% faster on Zen 2), its native code the same.
    - On Zen 5 a 2-cycle floating-point loop whose constant operand is
      held in a register runs about 11% slower than one that reloads it
      or copies it each turn (hand-made loops, any alignment): the cause
      of `empty_do_loop`'s, `forward_call2`'s and `array_fresh_pair`'s
      5 to 10%.
    - The edge cost against lsra's; W6's int32 phis wait on stage 7.
    - arm64's compiles are laid out apart from run to run with
      `-jitheld`, as at e71f19553: an address's load takes as many moves
      as the address needs, which moves the calls' markers after it.
      `compilediff native` compares the markers by the instruction they
      follow, and both runs' code ids, which two runs number apart once
      their compiles' orders part, as ids.
    - A question of the code's, answered: in a loop of 3n calls of Go a
      turn (`TestJITCompileLinear`'s hints shape, n statements of two
      string additions each), the loop's phis had been in their slots
      across the calls at n = 1,000 and in registers at n = 8,000, each
      then saved and restored at every call. Not the number of calls:
      the loop's shape. At 8,000 the register compiler's step-and-branch
      cannot reach the body's start, so the body falls into the loop's
      test, which jumps back through a jump of its own and is entered
      from before the loop; the builder, marking headers by PC
      (`markBackedges`), marks the body's first block, which the test
      dominates, and the saves' weighing (`everyTurn`) found no call of
      the body running on every turn, weighing all 24,000 at nothing.
      `everyTurn` now takes such a loop's entry by dominance, the loop's
      block first in the dominator tree's walk, and its latches as the
      entry's predecessors in the loop: the phis are in their slots at
      both sizes, as V8's allocator keeps in its slot any value live
      across a call (a call clobbers every allocatable register, its
      range split and spilled, the spill hoisted to the loop's header:
      register-allocator.cc's `FindOptimalSplitPos`,
      `FindOptimalSpillingPos`). The same entry is taken for every loop
      its marked header does not dominate: a loop entered at a test laid
      after its body -- a condition the step-and-branch does not take,
      as well as a body past its reach -- and the loops of a compile
      entered in their middle as well as at their start (an on-stack
      entry at an inner loop, a generator's resumption), whose calls had
      been weighed at nothing too. The code of 2 of the V8 suite's 100
      compiles, 23 of the micro-benchmarks' 978 and some 60 of Octane's
      1,240 changed with it (43 of those 60 compiles of more than one
      entry), Are We Fast Yet's 297 the same.
    - A phi split from its partner, charged: in for_in_break's compile,
      entered at two blocks of its outer loop, the loop's object had its
      phi at the marked header in its slot for the calls by a margin of
      one (63 against 64) and its partner around the back edge in a
      register, the back edge going through an edge's stub at every
      turn, 3.7% slower than the base at both placements. The weighing
      now charges a phi or a phi's argument the calls would send to its
      slot the jump of each stub its edges in a loop to a partner
      already in a register take (mir's edgeStubs), and the pair stays
      in registers. Deciding a phi group's slot as a whole, the members'
      costs less their shared edges' moves against their saves summed --
      V8's shared spill range -- sent for_in_break's loop counters to
      memory too, 20 spills where there had been 4, and ran 6% slower: a
      counter carried in its slot pays the store's forward to the next
      turn's load on the turn's chain, which the saves at calls, off
      that chain, do not. Charging a loop-carried phi in its slot that
      forward, as a budget's register is weighed, is open.
    - The builder's loop headers for loops entered elsewhere, answered
      for loops entered at their test. A header marked by PC that does
      not dominate its loop (above) left every pass that takes a header
      as the loop's entry with the wrong block -- LICM, the string
      builders (`stringBuilders`), `everyTurn`, peeling, escape
      analysis -- and loopForest, which finds loops by dominance, saw
      none. The mark is V8's rule (`BytecodeAnalysis` takes a
      `JumpLoop`'s target as the header); what differed is the loop:
      V8's bytecode generator lays every loop with its header the only
      way in (`LoopBuilder::LoopHeader`), and ours tests at the end,
      entered by a jump to the test. The lowering already copied the
      test in place of that jump (`compile`'s `loopTest`), but only for
      a test ending in a branch back to the body: not a far branch (a
      body past 16 bits of offset, as the hints shape's at 8,000
      statements), a loop with no test (`while (true)`, `for (;;)`), a
      test with an `||`, whose copy had stopped at its first branch to
      the body, nor typed code's loops. It now takes all of them, and
      no loop of the V8 suite, Octane, Are We Fast Yet, the
      micro-benchmarks, ssr or Web Tooling is entered at its test (the
      builder's headers checked against the dominator tree in every
      compile of a run: some 130 of Octane's compiled loops had been,
      240 to 250 of Web Tooling's, 13 of the micro-benchmarks', 5 of the
      V8 suite's and 2 of Are We Fast Yet's). At 8,000 statements the hints shape's 16,000
      additions are a string builder's appends, as at 1,000, and every
      phase of its compile grows eight times for eight times the
      statements (its encoding 7.99 times, 15.2 before).
    - Loops entered in their middle by an entry block. A resume entry,
      where Go goes on after an instruction it ran, a handler's and a
      generator's, inside a loop's body, enter it past its header, which
      then dominates none of the loop: in a run's compiles, 431 of Web
      Tooling's loops, 78 of Octane's, 62 of the micro-benchmarks', 19
      of Are We Fast Yet's, 4 of the V8 suite's and 4 of ssr's, no loop
      pass seeing any. V8's
      code has no such entries: it deoptimizes, routes a generator's
      resumption through its loops' headers
      (`ResumeJumpTarget::AtLoopHeader`) and enters code for on-stack
      replacement at a loop's header, the outer loops peeled
      (`AdvanceToOsrEntryAndPeelLoops`), as ours does for a frame
      waiting at a loop (Func's FrameAt). Open: a design of its own.
    - Which loops are peeled, decided on Optimize's facts. A loop is
      built peeled only where a guard of an invariant is on its every
      turn for the peeled iteration to take out, decided once the
      loop's own blocks are built (ssa's `decidePeel`; V8-like:
      TurboFan's `LoopPeeler` peels every innermost loop up to
      `kMaxPeeledNodes`, ours only where a guard leaves, LICM hoisting
      the rest). The builder decides on what it knows as it builds, and
      `TestJITPeelsWhereAGuardLeaves` holds it to a build of each loop
      peeled against one of none, with the loops that differ listed by
      cause (internal/vm's `testdata/jit_peel_residue.txt`, which only
      shrinks): 9 of the micro-benchmarks' 692 loops, 31 of Octane's 671
      and 30 of Web Tooling's 1,514, most of them an unboxing of a phi
      of numbers that Optimize finds once the loops around are built.
      Open: the loops whose guards lie behind a branch that the first turn
      knows (the list's first-turn, three of Octane's and three of Web
      Tooling's), as `if (sh == 0)` of a sh that is 0 before the loop:
      peeled, the copy goes the one way and takes the guard on it out, but
      the builder chooses before it builds the copy. The conditions known
      on the loop's entry edge would have to be asked first. An
      outer loop's phi whose slot
      no instruction of the outer loop may write is decided as the
      value on the way into that loop (ssa's `beforeLoops`), a phi of
      one value but itself as that value, an unboxing of a phi of
      numbers as one Optimize folds. What a loop kills is load
      elimination's own account (facts.go's cellKills, cellReads): a
      store to an object's property of one shape kills that cell alone,
      and DeltaBlue's Plan.execute and addConstraintsConsumingTo, whose
      loops store an element's value and read methods of an invariant
      receiver, are peeled, their methods' loads and checks out of the
      loop (they had been, as a write counted as killing every cell,
      DeltaBlue 6.8% slower). A guard of a load of a cell of invariant
      operands, in a loop that kills nothing of it, is one (the
      micro-benchmark math_min's Math and min), through guards of one
      operand (an objectof of a property's load); so is a property's
      cell of an invariant object whose shapes the loop kills nothing
      of; not the guard that an object escape analysis takes up is one,
      nor of its shape (madeBefore, its own poolTake and
      objectCandidate) -- what its properties hold is judged as any
      load, but for a prototype's cell of an object left unmade, which
      stays in the loop either way (holderStays) --, nor one a check
      before the loop makes, in a block every way to the loop comes
      through, past the joins between, a header's phi compared by its
      value before the loop.
      A new Array(...) escape analysis may leave
      unmade, of an invariant constructor, is one too (ssa's
      takeChecked): left unmade it is a check of its constructor's
      identity, as escape_array_new's global Array (not a
      construction's receiver, whose prototype's check reads memory and
      stays in the loop peeled or not). A
      loop entered past its header, by a resume entry or a handler's, is
      not peeled, but for the resume entry after such a take, which
      escape analysis drops with the object (resumeOfTake):
      escape_array_new's loop had been missed for both, and kept its
      global Array's load and check at every turn. A try in a loop had
      its catch's binding live at the loop's header, the register
      liveness counting a handler's register live where the throw that
      writes it guards (compile's liveTransfer; V8's kills the
      accumulator, the exception's register, on a handler's edge): the
      loop unpeeled merged the binding there for the frame states alone
      and boxed it at every turn, try_throw 11% slower than its peeled
      build; the throw's register is now dead on the handler's edge.
      Four micro-benchmarks that had been slower with the JIT on a Ryzen
      5 3600, method_call_leaf with the same code, are not on a Ryzen 9
      9950X3D2 at two placements: method_call_leaf and append_read_each
      are level, append_pair_read is faster, append_keep_each goes both
      ways. On the Ryzen 5 3600 at the round's end, four placements, none
      is slower at every placement: -4.5 to +0.5% with the JIT.
      Are We Fast Yet's Sieve had taken 3 to 5% longer with the JIT, at
      every place of the JIT's code: in Go, not in native code. Its
      `Array.prototype.fill` of a new Array(5000) took 3,180 ms of 300 runs
      in `fillArray` against 2,470, the loop within it moved where three
      NOPs padded each turn. The loop is a function of its own now
      (`fillValues`, `TestHotCodeIsPlain`), its interrupt ticks counted a
      batch at a time: 9 instructions an element where it took 24, and
      Sieve 5.5% faster than at `59758bb37` with the JIT, 1.3% without (eight
      placements, Ryzen 9 9950X3D2), and 7.8% and 4.2% on a Ryzen 5 3600
      (four placements).
      Open: a keyed store's receiver is not in the interpreter's
      feedback, whose element lattice has the kinds a read met and, of a
      write, the typed arrays alone (`ElemLattice`, `ElemWriteLattice`).
      A store to an ordinary object no native code has run yet is so
      compiled as an array's, and its array check fails at every turn
      until the first exit teaches the site (`jitRegElemSeen`'s
      `keyedWrites`): the 10-turn loops filling prop_clone's and
      prop_delete's object are peeled for that check.
      Open, to be fixed: the guards a loop keeps at every turn that its
      copy took out while every leaf loop had one, each a regression of
      this decision. A guard that reads memory and is no property's
      cell, none of which the builder peels for: a string's length (the
      micro-benchmark string_length, its time level), a function's
      (func_length, the same loop over a function), elements' reads
      (typed_i64_read_bounded, +2 to 5%), a number property's read
      (Typescript's getIndent), and a property's cell at a site that has
      met many shapes (Box2D's function at line 257). A guard of a constant,
      which the builder takes to fold: Optimize folds no truth of false
      (in Web Tooling, uglify-js's read_name and jshint's
      scanNumericLiteral). The fix is a pass that cuts a branch on a
      constant: its dead edge, the phi arguments that came by it, the
      blocks nothing then reaches, and the loops whose header or back
      edge is among them. To fold the guard alone is not enough: the
      truth of a number in its place takes the guard out of read_name's
      loop and leaves it, the condition staying with its branch (licm),
      a constant to compare and a branch at every turn, where the copy
      had left a boolean worked out before the loop to test. A guard of
      an object made before the loop that a call keeps made (Crypto's
      pkcs1pad2). A guard in a callee inlined of an argument
      (DeltaBlue's projectionTest). And, the check gone, the finding of
      a property's cell whose object's shape is known at the loop
      (PdfJS's decodeCharString; in Web Tooling skipLineComment, three
      copies, jshint's Lexer and an anonymous function at line 170346).
      Open too, of loops peeled in no build before: the comparison of
      two invariants, x === y being a guard of two operands where the
      builder looks for those of one (Box2D's FindMaxSeparation), and
      the same reads of memory (Mandreel's addCollisionObject, the
      isType of Web Tooling). The list judges guards alone: a loop that
      does more at a turn than its copy left it to do, but for no guard,
      is not on it.
      A pass over the built SSA, after
      Optimize's first rounds, would decide on the facts the residue
      lacks -- an allocation escape analysis makes free, an outer
      header's constant, a kind a guard of another op proves, what
      load elimination makes invariant, a callee's argument -- but
      peels after the build, copying values rather than instructions:
      a design of its own.
    - The emission's and the encoding's lists -- mir's cold paths, the
      assemblers' fixups, labels and code -- grow by append, some five
      times a list's final length allocated once it grows by a quarter:
      sized ahead from the function's values they would cost a
      process's first large compile less, the pooled workspaces keeping
      them for every compile after (`TestJITCompileLinear`, which
      measures without a workspace, holds those two phases' bytes to 20
      times for eight times the values, not 16). Measured and left as
      they are: room made by doubling every 16 values -- 4 KB of code
      and 256 of each list -- had the first compile of 233,000 to
      240,000 values in a fresh workspace 2 to 9% faster and 24 to 90 MB
      lighter, but doubled a small function's emission bytes outside a
      workspace and inside one; 64 bytes and one of each list a value
      kept the memory (70 to 90 MB less in three of four) and lost the
      time (1 to 4%, within the runs' spread), while the emission of
      Octane's five compile-heavy programs, workspaces pooled, ran 0.8
      to 2% longer in all five: the count each value pays costs every
      compile what a process's first large one saves.
    - The encoding's rounds, answered: `TestJITCompileLinear` had held
      the encoding to 48 times the steps for eight times the values,
      every other phase to 24, its hints shape's encoding at 8,000
      statements 37.3 times that at 1,000. Not the code's size: its
      shape. At 8,000 the string builders missed the loop (above), and
      each of its 16,000 additions tested its operands with conditional
      jumps a few bytes apart to its one call (`stringAddCall`), the
      farther fitting a byte only once the nearer are shortened: three
      of amd64 `Finish`'s rounds, each a walk of all 616,080 jumps
      shortened and open, where 1,000 statements take one. The rounds
      after the first now walk only the jumps still open and those the
      round before shortened, each open jump's displacement kept: 15.2
      times the steps for 12.1 times the jumps, the code the same
      (`compilediff native`, held: amd64's 297 compiles of Are We Fast
      Yet, the V8 suite's 100, the micro-benchmarks' 978 and every
      compile of Octane's programs that two runs of one build make
      alike), and every phase is held to 24 times. Octane's five
      compile-heavy programs' encoding takes 45 to 57% fewer steps,
      its time within the runs' spread (`-jitcompile 10`, Threadripper
      PRO 9985WX). No compile of the suites, Web Tooling's included,
      takes more than 5 rounds. V8's x64 assembler takes none: it
      assembles twice and shortens what fit a byte with every jump
      long (`FinalizeJumpOptimizationInfo`), and leaves the chains'
      farther jumps long.

### Stage 7c: back edges that poll without a store

2 to 3 weeks, 600 to 1,200 lines, low risk. Needs nothing of stages 7
and 7b.

A loop's back edge that does not count its budget in a register
decrements the counter in memory (`mov r11,[rdi+BackEdges]; dec qword
[r11]; jle`): each turn's load waits for the store the turn before made,
forwarded, about six cycles on Zen 2 (`counterChain`). Where nothing
else in the loop is as long, that chain is the loop's bound:
microbench's `async_busy`, whose await's call keeps its loop from a
register budget and whose seven general registers are all held, took
1.848 ns a turn on a Ryzen 5 3600 at 78acd1742, and 1.026 ns with the
poll removed (-44%; -5.7% on a Ryzen 9 9950X3D2). Over the V8 suite,
Octane, Are We Fast Yet, SSR, Web Tooling and the micro-benchmarks
(`415622ca0`, counted on a Threadripper PRO 9985WX), 530 M of 1,237 M
native back edges, 42.8%, poll so: 28.2% in loops with a call (79% of
them calls of Go alone), 10.1% in loops whose own chain is as long as
the counter's, 3.2% in outer or open loops, 1.2% with the budget's
register spilled.

A stated cost of 93a9f839f (a loop's unread phi webs in their slot),
measured at 78acd1742 against d150b23aa: async_busy, a loop with an
await, is 12% slower on a Ryzen 5 3600 (1.68 to 1.88 ns an operation at
four placements) and 20% faster on a Ryzen 9 9950X3D2 (0.955 to 0.766
ns), with 21.6% fewer instructions. With the spills gone, the loop's
critical path on Zen 2 is the back edge's poll, a read-modify-write of
one memory word each turn. The same build with that poll removed runs at
1.03 ns, against 1.85 with it, timed together. Stage 7c removes the
poll's store from such loops.

The design is V8-like in its aim -- no store on a turn of an optimized
loop -- by another mechanism. V8's optimizing tier counts nothing on a
back edge: TurboFan's loop check is a load of an isolate word and a
compare (`JSStackCheck`, lowered in Turboshaft's
`stack-check-lowering-reducer.h`), and what it is for -- an interrupt,
a termination, a GC's request -- sets the word from outside; the budget
is counted by Ignition and by Maglev, whose back edge subtracts from its
feedback cell in memory (`maglev-ir-x64.cc`,
`GenerateReduceInterruptBudget`), as ours does now. Here the count stays
exact on every turn of every tier: the optimizing tier's back edges feed
tier-up, reoptimization and OSR into replaced code, the work by which
native code is judged slow (`jitRegStretchDid`, `calleeWork`,
`runWork`), and the duties a poll carries (the GC yield and the
collector's stack scan of a goroutine in native code, the memory meter,
the cycle's flush), some of which have no event that could set a word.
Counted, a build in which native back edges and entry polls only
compared the counter judged code slow by its stretches 45 to 90% more
often (Web Tooling 530 against 778), and left loops of up to 134 M
turns with no Go-side event; one that only compared at entries judged
Web Tooling 34% more often slow, and let a recursion of 8 M calls run
with no poll. So the entries keep counting, and a back edge counts
without the store:

- **Builds:**
  - **C2, the induction variable's poll.** A loop that calls no
    function -- an await's call aside, whose suspension leaves the loop
    and whose resumption enters it again -- whose budget is not in a
    register, and whose header has an int32 phi `i` that the back edge
    gives `i+1` -- directly, or through a phi of the body that merges it
    with what an await's resumption reloads -- in a register there, polls
    by comparing `i` with a due turn the context keeps (`cmp i,
    [ctx+C2Due]; je`; arm64 a load, `cmp`, `b.eq`): no store, no register
    of its own. The context keeps the turn the loop's count was last
    charged at (`C2Base`) and the due turn: the turn the memory poll
    would find the count spent at, or 2^20 turns on, whichever comes
    first, never past the last turn an int32 holds. At the due turn the
    cold path charges the turns since the base, makes the turn the base,
    and polls if the count is spent -- at the same back edge and with
    the same header state as the memory poll -- or sets the next due
    turn. A loop's entry, an OSR entry and a resumption among them, sets
    the base and the due turn; an edge out of the loop and an exit to Go
    (a deoptimization, a host instruction, a poll) charge `i - base`
    first, through a routine the loop's ways out share (each exit stub's
    wrapper laid just before the stub); a call of Go made in it leaves
    `i` in the context with a mark, and Go charges `i - base` and makes
    `i` the base before it reads the counter, and sets the due turn from
    the count it leaves as it goes back into the code
    (`abi.Context.C2Take`, `C2Give`). So Go reads at every call, and the
    loop polls at every turn, what the memory poll gives, turn for turn;
    contexts are a level's, so a C2 loop that a call of Go runs, or one a
    recursion reaches through it, keeps its own base and due turn. A
    shape whose paths the emission check (mir's `c2Check`) cannot prove
    charge exactly is emitted again polling through memory: the count is
    never approximated. The 75.8 M of 530 M turns (14.3%) counted at
    `415622ca0` were for loops with calls too; C2 as built takes the
    loops without one, the await's excepted.
  - **The register where one is free,** a commit of its own: loops
    whose calls are all of Go (276 M turns), the register stored back
    before each call and read again at the next back edge, as now around
    a call of Go any operation makes, and a nest of outer or open loops
    counting in one register. A loop with a native call keeps polling in
    memory: its callee's entry poll decrements the same word, and the
    chain forms again through the call. Under pressure the budget's
    register is still given up first.
  - C2 where it fits, then the register, then memory.
  - **Status of the register's extension:** loops whose calls are all
    of Go count in a register since 2026-12-19 (`goCallOnly`; the hooks
    every call of Go goes through store the register before it and empty
    it after), but a loop C2 takes, whose calls are awaits, and a loop
    that calls Go on every turn (`goEachCall`, `everyTurn`), whose every
    turn would store the register back: given the register, such loops
    had run 1.5 to 2.5% slower (`int_to_string`, `float_toString`).
    Measured over the six suites (amd64, native back edges): in memory
    732.6 M before, 670.6 M after (-8.5%), 61.9 M now in a register with
    calls of Go (micro 56.1 M, Web Tooling 5.4 M); a projection of every
    loop of Go calls had said 186 M, 127 M of them loops calling Go on
    every turn. The nest of outer or open loops counting in one register
    is not built.
- **Gain:** the loops bound by the counter's chain run at their own
  chain's pace: on Zen 2, `async_busy` up to the -44% the poll's removal
  measured. Elsewhere, as many turns as polled in memory less those whose
  own chain hid the counter; the projection does not count it.
- **Compile time:** neutral: one check of the header's phis at a back
  edge that polls in memory.
- **Gate:** for C2, a test by count for each way a loop is left -- a
  deoptimization, an exception unwinding through it, OSR entry and exit,
  a generator's and an await's suspension and resumption, a tail call
  out of its body, a call of Go in it -- and for loops of fewer than,
  exactly and more than 1024 turns, a negative start, and with the
  collector marking (`jitMarkingForTest`): the counter charged exactly
  the turns run. An interrupt lands where the memory poll's would.
  `-jitheld` runs compile alike; `jitdiff` over every suite against the
  base, judged slow and compile sets by reason; `TestJITCompileWork`;
  the layout lock regenerated (mir alone changes: nativegen and
  baselinegen are untouched, and the counter's stores are integers, so
  the marking rule holds); arm64 by its tests under qemu; and the Ryzen
  5 3600's timing at four placements, `async_busy` and the loops of each
  class against the base.
- **Status:** C2 built on amd64 and arm64 (2026-12-19); the register for
  loops whose calls are all of Go not started. `TestJITC2CountsExactly`
  compares, for loops of every way out (an end, an exit to the
  interpreter, a throw, a break, a return from the body), awaits every
  turn and rarely, calls of Go every turn, on some and only past the
  loop, counts Go leaves of every size (spent, short, past 2^20, past
  any loop), a C2 loop run by a call of Go from another, a recursion
  through one and a loop in a loop, marking and not, the reads and final
  count with the same code polling in memory; 18 mutations of the
  arithmetic on amd64 and 12 on arm64 fail it. `TestJITRegLoopTierCounted`
  holds unchanged; no compile in the six suites refuses a C2 loop. On a
  Ryzen 5 3600 `async_busy` ran 1.837 ns an operation with the memory
  poll and 1.099 with the due turn's prototype (-40%; 1.03 with no poll
  at all). A variant that stored the turn's `i` in the context each turn,
  so that calls of Go needed no code and exits no wrapper, was timed
  against it at placement 0: `async_busy` 1.134 against 1.118 ns (+1.4%,
  slower in every repetition), a tight C2 loop with no await 1.101
  against 1.098: the store costs a tight loop on Zen 2, and the due turn
  with its per-call store and exit wrappers was kept (times of one
  placement, of builds stamped with their VCS state, whose data lay off
  the layout lock's targets: to be timed again). Code of C2
  compiles is 3.8% (Octane) to 6.3% (the micro-benchmarks) larger than
  without C2, a 2.2 KB function at worst +12.6% (the routines a compile
  shares, about 120 bytes); a fresh compile of a loop of some 2,450
  slow-path calls of Go and 802 exit stubs (TestJITCompileWork's
  elemlists400) allocates 1.54 times its bytes without C2 in its emission
  on amd64, the per-exit wrappers' labels and fixups and the check's
  marks, and 1.65 times on arm64, whose assembler notes every branch for
  the check (warm, in a workspace, nothing more). Compile time on the
  Ryzen 5 3600 (`-jitcompile`, five Octane programs, medians of three
  against the base): totals +0.4% (Typescript), -0.4% (Mandreel), +0.5%
  (zlib), +1.6% (PdfJS), +1.4% (Gameboy); emission +3.9%, -0.7%, +6.8%,
  +4.9%, +5.6%, the cost of the C2 compiles' own code (Gameboy's 14,
  their code 4.8% larger): a compile with no C2 loop does no more work,
  Typescript's run executing 0.02% more instructions in all.
  The register budget is exact since (2026-12-19): every call of Go goes
  through one pair of hooks that store the register back and empty it
  after, a loop's blocks that return or exit store it, the cold paths a
  loop's cold path adds go on in the context they were made in, the
  routines its paths share outside every loop; the emission check, where
  `mir.CheckBudgets` is set (the tests, the `quickjs_verify` build,
  `QJS_JIT_STRESS`'s check), takes the register's loops as states of
  their own and panics at a way in or out of their code that does not
  keep the count.
  `TestJITBudgetInRegisterCounted` compares the work Go counts, what it
  reads at every call of Go and the counter after with the same code
  counting in memory, exactly, where it had accepted 90% of the work;
  mutations of the stores, loads and hooks fail it (12 of 13 on amd64, 8
  of 9 on arm64) but two equivalent ones: a refusal sent through the
  budget's store (in such a loop only the saving routine's calls can be
  refused, and it restores the register to the value the call stored),
  and a loop's exit without the store (only a loop of its header alone,
  entered by edges that empty the register, exits from its own block).
  Checked in every compile of the six suites, no register's loop leaves
  its count, and the code is the same size. A first build checked them in
  every compile: emission was 11.8% slower than the base on Gameboy and
  7.9% on Mandreel, which has no C2 loop (Ryzen 5 3600), so the check
  became a check mode, which costs a compile with no C2 loop nothing; it
  walks only the jumps of a loop's code, noted as the code is emitted.
  As a check mode it fails a test where the refusals had hidden three
  ways in tests' compiles: routines emitted in a loop's context, a cold
  path's cold paths given its loop after it had left it, and an edge into
  a header entered by its back edge alone storing the budget after the
  header's poll.
  arm64's check had walked no jump (its branch log was cleared before it
  was read); it does now, and refuses no C2 loop of the six suites under
  qemu.

### Stage 8: allocation and final shapes

6 to 8 weeks for bare pools, folding and W8, and a spike of 2 weeks for
the refill-ahead helper; medium risk. Depends on stage 7's layout and
shapes.

- **Builds:** the Go-heap allocation above, with W8's final shapes at the
  take.
- **Gain:** with cores to spare, the composite **+7 / +15 / +30%**; at the
  middle, cumulative, RayTrace 2.04x, EarleyBoyer 2.49x, Splay 1.48x,
  DeltaBlue 2.04x. The low end is bare pools, folding and W8 alone; the
  high end needs the helper. At GOMAXPROCS 1, bare pools with c1 alone
  +6 to 9%. Typescript -1 to 2%.
- **Compile time:** neutral, W8's adds no longer built against its
  bookkeeping.
- **Gate:** the four allocating suites at 12 threads and at GOMAXPROCS 1,
  CPU and wall time; RSS no higher than the buffers' bound; the helper's
  threads under the one-P policy.
- **Status:** not started.

### Stage 9: strings and regular expressions

3 to 5 weeks, 3,000 to 4,000 lines, medium risk. Depends on stage 6's
routines.

- **Builds:** the regular expression glue, `replace`'s results and short
  concatenation as routines, longer strings as parts.
- **Gain:** RegExp 1.15 to 1.4x, Splay 1.08 to 1.2x (*estimate*); the
  composite +2.7 to 6.7%, more on the M5 Max. Typescript small.
- **Compile time:** small; routines in place of inline glue.
- **Gate:** the regular expression and string micro-benchmarks in both
  tiers; the matcher's step-budget tests.
- **Status:** started with a number's conversion to a string, V8's
  NumberToString: native code converts an int32 at `x + ""`, `String(x)`,
  `x.toString()`, a template of one part and an append, taking the
  runtime's string of it or making it in a blank string of the runtime's
  pool, a call of Go for anything else (internal/jit/README.md,
  "Feedback"). Projected: a miss about 8 to 10 ns under the call of Go
  it had been, `int_to_string_distinct` about 15% faster, a hit a few
  nanoseconds. Measured, exploratory, on the Threadripper, ns an
  operation: `int_to_string` 20.3 to 14.7, `_cached` 10.3 to 2.8,
  `_uncached` 11.4 to 2.8, `_distinct` 38.7 to 35.5 (8%: the allocation
  moved into the pool's refill, the collector's marking of it stays),
  `template_numbers`, an append's, 25.2 to 16.4, `string_chain` 206 to
  172. Then a short string's addition, V8's StringAdd: two flat strings,
  or a string and an int32, whose sum fits the pool's blank string, made
  natively into one, the int32's digits written without a string of its
  own; anything else Go's. Projected: `"v" + i` and `int_concat_affix`
  from 34 to 42 ns to about 20, DeltaBlue 1 to 1.5% at one thread, ssr's
  sums under 0.5%. Measured, exploratory, on the Threadripper, ns an
  operation: `int_concat_affix` 40.7 to 35.6 (its numbers past 1023, whose
  digits are written each time), `stale_site_strings` 36.0 to 26.9,
  `html_escape_mixed` 132 to 130, the append and prepend rows level.
  Then the glue around a match, V8's RegExp builtins: RegExp.prototype's
  exec and test, and String.prototype's replace, replaceAll, match, split
  and search of a RegExp, made by routines of their own that regexpgen
  lays from package vm's layout (internal/jit/README.md, "Regular
  expressions"): lastIndex, the legacy statics, the scans and the
  pattern's code, the result arrays and strings from the realm's pools, a
  global call's every match with a poll of Go between them, a template's
  expansion, ASCII and UTF-16 subjects alike. And the routines of a
  string's + and of Array.prototype.join, V8's StringAdd and its builders'
  (README, "The string routines"): a template's and a + chain's
  concatenation, a + of two, a loop builder's append -- every loop builder
  a string with a tail of its own -- and join, a leaf. Projected: RegExp
  1.15 to 1.4x and Splay 1.08 to 1.2x with the JIT (the V8 suite's RegExp
  133 ms against Node's 62.8, Octane's 125 against 46.1), the `regexp_*`
  rows about twice as fast, `string_template` and `string_chain` 30 to 45%
  faster. Measured on a Ryzen 5 3600 (placements -parallel -k 4, steady
  and first+steady), with the JIT: the V8 suite's TOTAL 14.9% and 7.3%
  faster, its RegExp 47.6% and 10.0%, Splay 14.7% and 12.9%; Octane's
  TOTAL 0.4% and 1.3%, its RegExp 42.4% and 17.8%, Splay 15.3% and 14.7%,
  DeltaBlue 4.5% and PdfJS 3.7% steady; ssr's TOTAL 6.0% and 3.9%, Render
  7.3% and 4.6%; Web Tooling's TOTAL 0.5%, source-map 24.7%, typescript
  5.7%, uglify-js 2.2%; Are We Fast Yet level. The micro-benchmarks'
  geometric mean 0.951: the `regexp_*` rows 30 to 80% faster,
  `html_escape_*` 17 to 64%, `string_template` 50%, `string_chain` 47%,
  `local_append_read` 42%, `array_join_strings` 33%, `template_row` 20%.
  Slower at every placement: `string_build1` 8.1%, `string_build2` 7.9%,
  `string_build2c` 5.1%, `float_to_string` 6.9%, `template_numbers` 3.8%
  and `json_stringify_built` 9.5%, the append's and the +'s routines doing
  more than the stubs before them, which the changes after them address
  (an ASCII append's short way, a float's + sent to Go first, the routines
  held by the layout lock); `typed_u8_filter`, `typed_u64_forEach` and
  `stale_site_bigints`, their code the same, placement. Without the JIT
  the suites are level and the micro-benchmarks' geometric mean 1.000,
  `string_template` 8.1% slower, which a change after them addresses (a
  join's end flags found in the loop that joins it). Three of what was
  left after them followed. The routines run where the runtime can be
  interrupted, as qjs's always can: a match past an entry's steps goes to
  Go, whose matcher asks the check, the global loops tick between their
  matches, and a stop they find leaves lastIndex and the statics as Go's
  loops leave them (README, "The routines' poll"); the work of the check
  is laid out of line, and the routines' hot points are pinned where
  the base had them modulo 4 KB (optimizing.md, "The layout lock"). A
  short builder's tail holds its first buffer, one allocation rather than
  two. And the interpreter's native handlers answer startsWith, endsWith,
  indexOf, includes, search, test, a literal's test and the join of none
  or one element themselves (register-interpreter.md). Measured on a
  Ryzen 5 3600 (placements -parallel -k 4, steady and first+steady):
  qjs --jit, its context cancellable, warmed with 4,000 calls and 4,000
  timed, the median of five runs: a global replace 65% faster (78 ms against 224), a split 40%
  (86 against 143), a global match and a replace with a function level.
  The micro-benchmarks' geometric mean 0.999 with the JIT and 0.997
  without, none 3% slower at every placement: `string_indexOf` 40.4% and
  `regexp_search` 9.7% faster without the JIT, `json_stringify_built`
  9.0% and `string_build1` 7.3% faster with it (2.4% without). The
  suites with the JIT: the V8 suite level and 2.0% faster first+steady,
  Octane 0.2% and 0.4% faster, Are We Fast Yet 0.3% faster and 0.3%
  slower, ssr level, Web Tooling 0.7% slower, its tools that moved
  (typescript, prettier, prepack, lebab) each in its slow one of its two
  modes, as the base is at some placements. Without the JIT: the V8
  suite and Are We Fast Yet level, Octane 0.4% faster, ssr 2.5% and 1.9%
  faster, Web Tooling level; babylon sat in its slower mode (about 710
  ms against 670) at every placement of the change and at one of the
  base's, a mode to watch. What is left: Web Tooling's code compiles otherwise where
  autoprefixer's calls are native now (a sort's comparator and a callback
  native, `up` and `checker` judged slow); and whether the stage is done
  is the owner's call.
- **Closed, the walk that finds a cut's bytes in wide text**, which had
  taken a character at a time. A cut finds its ends by counting units
  rather than decoding them (string_units.go): a byte begins a unit unless
  it continues a sequence, and a four-byte lead begins two. An end more
  than eight units on from where its walk starts is reached a word of
  eight bytes at a time, the units that begin in a word counted by masks
  summed with a multiplication, and the units left, eight at most, are
  stepped over one sequence at a time from their leads; an end within
  eight units is stepped to directly (`substringNear`), with no word
  counted, and the regexp's incremental cut takes that path for a match
  that ends eight units or fewer past the last. Each end is counted from
  the nearer known position: the text's start or end, or the cut's start
  for its end. Web Tooling's source-map, which cuts a long text to pieces
  from its front, had walked 300 MB of pieces in two runs, 1,655M
  instructions at `59758bb37` and 2,256M at `1376c0a4a`; with words, 4.9M.
  Instructions an operation under qemu, before, with words for every end,
  and now:

  | Row | before | words for every end | now |
  |---|---|---|---|
  | `string_pad_unicode_prefix`, JIT | 1,459.3 | 1,604.5 | 1,451.8 |
  | `regexp_match_utf16` | 9,203.1 | 9,750.6 | 9,194.5 |
  | `regexp_utf16` | 2,424.3 | 2,297.7 | 2,286.7 |

  Words for every end counted the word an end lay in, threw the count away
  and walked the word again, for each end: a cut of two or three units
  near the start paid for both. A file of cuts, words for every end
  against now: short cuts near the start 1,270.4 and 1,247.5, far from the
  start 1,284.7 and 1,284.2, long pieces 4,592.7 and 4,439.1, text
  alternating ASCII and other characters 3,352.9 and 3,312.8, cuts across
  pairs 1,764.1 and 1,764.3, a rest sliced from the front 1,121.3 and
  1,090.2. The round's timing is in its table above (*What the round
  after it came to*).

### Stage 10: the engine heap, a spike and a decision

The spike 4 to 6 weeks; the project, if taken, 9 to 18 months
(*estimate*). Depends on stage 8.

- **Builds:** plain objects, arrays and closure cells in a non-moving heap
  of our own, StickyImmix as above, every other kind in Go behind
  handles, collection deferred while an unaudited Go frame is on the
  stack. It measures Splay, EarleyBoyer, RayTrace and Havlak with the JIT,
  at 12 threads and at GOMAXPROCS 1; what the handles and the `base +
  offset` arithmetic cost the interpreter; and the young collections' cost
  and fragmentation against the copying prototype's. The decision covers
  int32 fields (W9) and the property-access and barrier shares that only
  8-byte Values and an inline barrier remove. Its memory is held to the
  gate the slabs failed ("Allocation in the Go heap"): TestJITRetention,
  the live heap after a collection, the bytes marked and the peak
  resident set, against main.
- **Gain,** if taken, over stage 9: the composite +7 / +10 / +17% with
  cores to spare (the heap's +13 to 15% less what stage 8 took, plus W9's
  +0.6 to 3.0% and those shares, *estimate*); about +30% at GOMAXPROCS 1;
  8-byte Values throughout; the interpreter 10 to 15% faster on
  allocation-heavy code.
- **Compile time:** 2 to 6% cheaper (*estimate*), the keep pass and the
  marking paths gone against root maps' metadata.
- **Gate:** the maintainer's go or no-go on the spike's numbers (D1).
- **Status:** not started.

### Order

| Stage | Depends on | Serves most | A good place to stop |
|---|---|---|---|
| 0 | | goals 4, 5 | yes: correctness, parity, the budget |
| 1 | 0 | 2, 6 | yes: background by default, deopts disciplined |
| 2 | 1 | 6, 2 | yes: goal 2 likely met at its middle |
| 3 | 0 | 1 (Earley) | |
| 4 | 2 | 1 | |
| 5 | 1, 2 | 2, 3, start-up | yes: goal 2 met with margin, every first run faster |
| 6 | 5 | 1, 2 | |
| 7 | 1 | 1 | yes, after any of its steps |
| 7b | | 1 | |
| 7c | | 1 | |
| 8 | 7 | 1 with threads, 3 | yes: the composite about 1.8x at the middle |
| 9 | 6 | 1, the M5 Max | |
| 10 | 8 | 1, one-P hosts | the decision |

Stages 3 and 4 may go before stage 2 if the composite is wanted first;
stage 4 before stage 2 only with its compile cost accepted meanwhile.
Stage 7b may go before stage 7. The baseline comes after the first
composite stages because goal 2 may be met at stage 2, and because it is
the largest risk; if stage 2 leaves goal 2 unmet, the baseline moves up
to follow it (D10).

## The projection

Each class's share of native time, times native code's share of the
wall, times an efficiency -- the share of its measured gap a real
implementation closes, 0.6 low, 0.75 middle, 0.9 high -- is taken off a
suite's time, the classes split between the stages as above. Stages 1, 3,
5, 9, 10, stage 6's middle level and stage 8's refill factors keep their
own estimates. A suite is the geometric mean of its benchmarks, and no
benchmark passes 90% of the way to V8. Every figure here is an
*estimate*.

**Made again for stage 7** (2026-12-22, *estimate*). The table below is the
plan's, and its row for stage 7 no longer stands: measured on the code of
the day, the stage is worth 1.06 to 1.11 on the composite, not 1.16 to 1.49
(stage 7). The rows after it are multiples of it and fall with it, at the
middle to about 12,900 after stage 9 and 14,200 after stage 10, by the later
stages' own factors, which have not been measured again. Against that, the
composite is ahead of the table: 11,690 to 11,737 at `8c1b756bc`, where the
row for stage 6 has 9,443 at the middle and 10,226 at the high end. From
there stage 7 makes it about 12,400 to 13,000. The later stages are to be
bounded by experiment in the same way before each begins, and the table made
anew then; the confidence figures under it rest on the old row.

**The V8 composite, Ryzen 5 3600** (7,883; the goal 15,800). The suites'
columns are the middle's speedups, cumulative: Richards, DeltaBlue,
Crypto, RayTrace, EarleyBoyer, RegExp, Splay, NavierStokes.

| After stage | factor | low | middle | high | the middle by suite |
|---|---|---:|---:|---:|---|
| today | | 7,883 | 7,883 | 7,883 | |
| 0, 2 | 1.00 | | | | |
| 1 | 1.00-1.02 | 7,883 | 7,962 | 8,041 | |
| 3 | 1.03-1.05 | 8,149 | 8,288 | 8,422 | EB 1.39 |
| 4 | 1.05-1.11 | 8,550 | 8,925 | 9,372 | 1.12, 1.33, 1.07, 1.05, 1.44, 1.01, 1.04, 1.07 |
| 5 | 1.005-1.01 | 8,593 | 8,992 | 9,466 | |
| 6 | 1.02-1.08 | 8,788 | 9,443 | 10,226 | 1.21, 1.40, 1.11, 1.12, 1.55, 1.06, 1.10, 1.11 |
| 7 | 1.16-1.49 | 10,199 | 12,053 | 15,257 | 1.64, 1.79, 2.27, 1.32, 1.70, 1.09, 1.12, 1.63 |
| 7b | 1.02-1.07 | 10,361 | 12,446 | 16,302 | 1.79, 1.84, 2.37, 1.35, 1.75, 1.09, 1.14, 1.69 |
| 8 | 1.07-1.30 | 11,051 | 14,343 | 21,182 | 1.79, 2.04, 2.37, 2.04, 2.49, 1.09, 1.48, 1.69 |
| 9 | 1.03-1.09 | 11,385 | **15,172** | 23,129 | 1.79, 2.04, 2.37, 2.04, 2.49, 1.41, 1.80, 1.69 |
| 10, if taken | 1.07-1.17 | 12,156 | **16,721** | 26,963 | 2.20, 2.25, 2.52, 2.24, 2.74, 1.51, 1.97, 1.80 |

Without the wave (W1 to W9), the same model's middle is 12,811 after
stage 9 and 13,882 after stage 10.

**Sensitivity to the efficiency,** at the middle:

| Efficiency | after stage 9 | after stage 10 |
|---:|---:|---:|
| 0.65 | 14,100 | 15,400 |
| 0.75 | 15,200 | 16,700 |
| 0.85 | 16,500 | 18,300 |
| 1.0 | 19,000 | 21,500 |

**The confidence that the composite doubles,** from the spread: under 20%
by the end of stage 7, 35 to 40% by stage 9, about 50% by stage 10.

**The M5 Max** (20,395; the goal 40,800), by the same factors: about
39,300 at the middle after stage 9 and 43,300 after stage 10, the range
after stage 9 about 29,500 to 59,800. The M5 Max's Go-bound suites gain
more from stages 8 and 9 than the factors credit. The classes are
IR-level and carry to arm64, but for the registers, which arm64 has, and
instruction selection; arm64 was not measured.

**Typescript, one run, ms** (Ryzen 5 3600; the interpreter 1,565, Node
460; goal 2 is met below the interpreter):

| After stage | low (best) | middle | high (worst) | goal 2 |
|---|---:|---:|---:|---|
| today, background | 1,713 | 1,713 | 1,713 | no |
| 0 | 1,713 | 1,713 | 1,713 | no at 32 MiB, better at the default |
| 1 | 1,600 | 1,640 | 1,680 | no |
| 2 | 1,470 | 1,530 | 1,600 | at the middle |
| 3, 4 | 1,450 | 1,530 | 1,640 | at the middle |
| 5 | 1,220 | 1,330 | 1,450 | yes, 0.78 to 0.93x the interpreter |
| 6 | 1,170 | 1,280 | 1,410 | yes |
| 7 to 9 | 1,110 | 1,230 | 1,370 | yes |

Typescript's compile CPU at the end: 466 ms to 230-320, a compile 0.40 to
0.55 ms, the runtime goroutine's share 30 to 60 µs, which meets goal 6 at
the low end.

**Plainly:**

- Goal 2 is met by stage 5 with margin, and probably at stage 2's
  middle: it is a tiering problem, and the design meets it head on.
- Goal 1 needs the wave, and probably the engine heap. Without the wave
  the middle is 12,800 to 13,900; with it, 15,200 (1.92x) after stage 9
  and 16,700 (2.12x) after stage 10, so the middle crosses 2x only in
  stage 10. It crosses earlier if the classes close 80% of their gaps or
  more, and at the high end in stage 7b. The largest steps are stage 7
  (+28% at the middle) and stage 8 (+15%); stage 4 is +8%, most of it the
  loops and the redundancy, not the inlining. By stage 7's new estimate the
  middle stays short of the goal, and what the composite lacks is stage 8's
  allocation and the engine heap's.
- At GOMAXPROCS 1, what a host running a runtime per core sees, goal 1 is
  further off without the engine heap, which is worth about +40% there.
- On the M5 Max, 39,300 at the middle after stage 9 against 40,800, and
  43,300 with the engine heap.
- Time (*estimate*, the stages' weeks summed): goal 2 at its middle after
  stage 2, 2 to 3 months in, and with margin after stage 5, 6 to 10
  months in; stage 9 ends 13 to 19 months in; goal 1 at the middle then
  needs the engine heap's spike and 9 to 18 months of its own.

## The decisions

The maintainer took these on 2026-11-26.

| | Decision | Why |
|---|---|---|
| D1 | Doubling the composite needs the wave and probably the engine heap (about 50% by stage 10's end, 35 to 40% without it). Stage 10's spike is funded when stage 8 ends, and the heap is decided on its numbers, not begun before stages 4 to 8 show where the goal stands. Its collector is StickyImmix, non-moving by default, stopping the world per runtime, collection deferred while an unaudited Go frame is on the stack | the heap is the one design that removes mallocgc and 16-byte Values and lets the marking rule and keep cells go, but it is the largest and riskiest step and the others pay without it |
| D2 | The JIT budget's default is 64 MiB, with lowered programs dropped and the flush when control returns to the host | every measured program fits, the baseline adds code, RSS follows use, and the WebAssembly engine's default is the same |
| D3 | Background compilation is the default, with the one-P policy and `WithJITBackground(false)`, after stage 1's gate | Typescript is 13% faster in the background now, and the one-P policy removes the case that held it back |
| D4 | The optimizing threshold stays at V8's 400 x length when the baseline lands; 2x and 4x are then tried on Typescript, ssr and Octane's first runs, and the winner kept | V8 keeps Maglev at 400 over Sparkplug, and other engines' higher ratios are a measurement to make, not a premise |
| D5 | The 64-deopt cap is removed for the deopt discipline | V8 has none; the per-site and per-function discipline is what keeps a function from thrashing |
| D6 | Elements kinds, int32 and double, for elements only and never for Values, gated on the interpreter's array micro-benchmarks | the tagged-int experiment's cost was in Values; arrays of numbers stored as numbers are V8's Smi and double elements |
| D7 | Stage 4's compile cost is accepted up to stage 2's gain, a phase at most 10% over stage 2's figures with W3's and W1's savings counted beside it; beyond that, case by case | inlining's gain is real, but compile cost is the one regression no suite shows |
| D8 | The refill-ahead helper is a spike in stage 8, landed only if it wins wall time at 12 threads and costs nothing at GOMAXPROCS 1 | it is threads a host did not ask for, worth only with cores to spare |
| D9 | No process-wide sweeper at first: the flush when control returns to the host; a sweeper if hosts with pooled runtimes need it | the flush costs no API and covers the runtimes that run |
| D10 | The order as listed, the baseline moved up to follow stage 2 if stage 2 leaves goal 2 unmet | goal 2 may be met by stage 2, and the baseline is the largest risk |
| D11 | The maintainer runs the V8 suite on the M5 Max at each composite stage's end, the per-suite ratios against the table under The goals | timing stays on the Ryzen, and the M5 Max's Go-bound suites weigh differently |
| D12 | CacheIR-style feedback and trial inlining are the next project's | the snapshot as data takes CacheIR's cheap half now, and trial inlining needs the baseline first |
| D13 | The JavaScript engine adopts the collector first; the WebAssembly engine's GC objects follow, after this project | the heap matters far more to JavaScript, and little real-world WebAssembly depends on the GC proposal yet; the collector is designed for both, so the follow-up needs no redesign |
| D14 | (2026-12-22) Stage 7 lands in steps: A, B, C, then D and E, those two once A and B2 are timed. c1 is a promise the code depends on, not V8's split, looked at again if more than 5% of the shapes relied on break in any suite. The first objects' spare room lands only if Typescript's peak memory stays within 2%. Elements stored as numbers wait for a program that needs them | measured on the code of the day, the steps gain alone, and the promise broke for none of the shapes relied on in three suites over short runs; the split would cost the interpreter a branch a read |

## The risks

| Risk | Stage | Mitigation |
|---|---|---|
| The gains are estimates past the measured shares; stages 7 and 8 carry most of the projection, and each class's efficiency decides goal 1 (0.65 to 0.85 moves the end from 15,400 to 18,300) | 7, 8 | each stage measured before the next begins; the projection made again after stages 4 and 7 |
| The classes' shares come from sampled instructions with skid; RegExp's and Earley's native classes are estimates, DeltaBlue's figures scaled from 80.7% coverage | the projection | the time ratios bound the totals; profiles again after stage 4 |
| Dependencies and constant fields invalidate code on a store; a site that keeps storing could thrash | 7 | a watched slot leaves the caches' fast entries after one invalidation, as V8's field constness generalizes |
| OSR compiled apart adds compiles and a second code for each function OSR enters | 4 | V8 makes few (2 of Typescript's 609); counted by `-jitcompile` and the budget |
| The baseline is a third consumer of every operation, and call and return are the hottest handlers | 5 | stencils from the same emitter; a variant for call and return, plain byte-identical; the differential test over every operation |
| More native code, whose faults in the arena kill the process | 5, 6, 7 | the encoders' verification, differential fuzzing, test262 with every function compiled at its first call |
| Arena code is not under the layout lock, and the stencils' and routines' op-cache placement varies | 5, 6 | JITPAD, SEED and LINE placements in every timing; routines in Go's text under an anchor |
| The background default brings nondeterminism to hosts, helper threads, and CPU when cores are busy | 1 | the one-P policy and the take-back; tests and tools pinned to the spot; the opt-out |
| A promise broken unseen, a shape's of its values' place or an array's of its numbers, reads a wrong value | 7 | a checker over the live heap before any code relies on a promise; each way one breaks tested with a frame live across it; one-way transitions, the fuzzer, test262 |
| Compile cost creeps back, as with `ebe73f44`'s spill classes | every stage | the compile gates per stage |
| 64 MiB times many idle runtimes | 0 | the flush on return; the sweeper (D9); an eighth of `WithMemoryLimit` |
| A Go release changes what is done by hand: the ABIInternal convention, Go 1.27's loop-invariant hoist | 6, 7 | `TestRegNativeCallHConvention`, `hoistcheck` |
| The engine heap: 9 to 18 months, use-after-free as a new class of bug | 10 | the spike first; the deferral that turns a missed root into memory growth; a heap verifier and stress modes |

## How this document is kept

- **A stage's landing updates its status,** with the measured gain
  beside the projected one -- the composite, Typescript, the compile
  phases -- the tool, the suite and the machine by CPU model, and the
  commits. A part of a stage that lands updates the stage's status the
  same way.
- **What lands moves into internal/jit/README.md,** which says how the JIT
  works; this document keeps what is ahead, and a landed stage keeps here
  only its status line and its measured figures.
- **A change of direction** -- a decision taken again, a stage reordered,
  a part rejected on its numbers -- updates this document in the same
  commit, with why.
- **The projection is made again** after stages 4 and 7 with what was
  measured, and the confidence with it.
- An item of performance-plan.md that belongs to a stage is marked
  *(JIT project)* and links to it.
