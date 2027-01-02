# Measuring and inspecting tools

How the benchmark runners and the inspection tools work. AGENTS.md says
which of them a change must run and when; this document says what each
does and what its flags are. [optimizing.md](optimizing.md) says how to
read their results.

## What a tool ends with

A script that takes a tool's 0 for a pass has to know what 0 says. Of the tools a
change is held to, 1 is a finding, 2 that the tool could not look, and what has looked
at nothing does not end with 0, but where the table says otherwise. `go run` ends with 1
whatever else the program it ran ended with, and prints that: build the tool to tell
them apart.

| tool | ends with 1 for | prints and ends with 0, to be read |
|---|---|---|
| `rootcheck` | a finding of the one list it was asked for (`-list`: none) | the count of calls it cannot follow; `-lost`, `-fields`, `-uncovered`, `-why`, `-held`. A gate is its test with `QUICKJS_ROOTCHECK=all` ([rootcheck](#rootcheck)) |
| `hoistcheck` | a sum moved that is not known | a known sum that is no longer moved; "nothing to check" with a Go that moves none, as all after 1.27.4 |
| `hotdiff` | a function that differs, or that one build or neither has | what a build may be without; with `-parity`, the functions it notes |
| `compilediff` | output that differs, and a compile that panics here | `dump` and `show`, which compare nothing |
| `compilediff native` | a compile that differs, or that one run alone made | how many compiles have no code, refused in both |
| `jitdiff` | a crashed compile, a run that failed or answered wrong, at either build; no benchmark compared; an error | every flag of its table |
| `placements compare` | a build off its layout, a run that failed, nothing compared; an error | whatever is slower; what `-force` lets go on |
| `v8bench` | a run that throws, a name of `-suite` there is none of, `-want`'s answers, a crashed compile | every other count of `-jitreport`; `-mode score` |
| `matrix` | a run that failed or did not come to its suite's total, an engine whose runner did not build, a suite there is none of, earlier runs in `-out`; an error | an engine the machine does not have; the micro-benchmarks that one side alone ran |
| `manyruns` | a process that failed, of v8bench with `-want` | |
| `layoutpad -check` | an anchor off its place; 4 for an equality function, 5 for both, 3 where it has no targets for the machine or the toolchain and checked nothing | |
| `opcache` | native handlers that do not begin a line, others than the generated file's, no loop seen; an error | the loops with a full set, which `-record` keeps and `TestOpCacheCounted` fails on; the benchmarks it saw no loop of |
| `faultcheck`, before each push that adds or changes tests or a `recover` | a fault recovered, but of a test that faults on purpose, which skips; 2 for a package that did not build, a run none of whose packages passed, a `go test` that ended without a package to blame, a tag in `-sets` that no file asks for | a test that failed, where another package passed |
| `testslow` | as the command it runs, and where a test did not end or the time is over `-budget` | the slowest tests; tests that skip (`skipsall`); a `-run` of no test, without `-procs` or `-shard` |

## v8bench

`internal/cmd/v8bench` runs the V8 v7 suite. `-mode fixed` does the same
work on every run, which is what compares two builds (build each to a
binary and alternate them); `-mode compile` is the parser and compiler
alone; `-mode score` runs the suite's own Benchmark.js harness, its runs a
second and its geometric mean. `-cpuprofile` and `-memprofile` write
profiles.

```sh
go run ./internal/cmd/v8bench -dir /tmp/v8-v7 -fetch -mode fixed -n 5
```

A binary to be timed is built as the layout lock is measured --
`CGO_ENABLED=0 GOAMD64=v1 go build -buildvcs=false` -- or the Go
runtime's hot data lies off the lock's targets: VCS stamping wrote the
revision and the tree's state into the data, and two builds of one commit
had writeBarrier and mheap_ 160 bytes apart. placements, jitdiff and
matrix refuse a binary built otherwise unless given `-force`
(`internal/cmd/v8bench/internal/lockbuild`); v8bench does not check
itself, as reading its own build information would link code that moves
what the lock holds.

`-bench` picks another suite, fetched the same way into a directory of
its own:

- `octane`: Octane 2.0, the V8 suite's benchmarks revised, and larger
  programs: TypeScript, pdf.js, a Game Boy emulator, Box2D, zlib,
  Mandreel.
- `awfy`: Are We Fast Yet's fourteen benchmarks, written to compare
  language implementations alike.
- `ssr`: a shop's page React 18 renders on the server
  (`internal/v8bench/ssr.js`, React's UMD builds fetched, pinned by
  SHA-256). `FirstRender` is a fresh runtime's load and first render, what
  a host making a runtime for each request pays; `Render` is the steady
  state.
- `fresh`: the same files as code run on a kept runtime
  (`internal/v8bench/fresh.go`): a bundle run again as a Program and
  evaluated anew, a request's data as a script of literals over code the
  runtime keeps, and a small script run thousands of times, each new and as
  one Program.
- `webtooling`: V8's Web Tooling Benchmark. Babel, Prettier, TypeScript,
  acorn, terser, postcss and twelve more tools, each run once over inputs of
  its own: code that is warm and seldom hot, which no other suite measures.

A run of a benchmark is one call of its tool's function. The goja and
external runners take `-bench` too; an external engine runs `Render`
alone, and `fresh` needs a runtime kept from Go. These suites reach far
more of the JIT than the V8 suite does.

The fixed mode prints, beside each benchmark's time, the CPU time the
process spent on it (`cpu`), that of Go's collector and of background
compiles on other threads included; the external runner prints its engine's
whole CPU time. The engine heap's collections run on the script's thread
and are in both. On a machine with cores to spare, the time does not show
what the other threads cost, which an embedder running a runtime on each
core pays. QuickJS has no helper threads, so `GOMAXPROCS=1` is the fair
comparison with it.

Each Go runner ends with the live heap after a collection, the runtime
still alive: one that grows with `-n` is a leak.

`-nodequirks` makes every runtime `WithNodeQuirks`, in whose sloppy functions
`caller` and `arguments` can be read from outside, state the JIT keeps in
that mode alone. Compare answers taken so (`-want`) with an interpreter's
taken so (`-hashes`), and through jitdiff with `-args -nodequirks`.
test262's runner has it as `-conformance.nodequirks`, where the tests fail
in which V8 departs from the standard: with `-conformance.jit
-conformance.compare` each test runs in the interpreter too, and only one
whose two outcomes differ, a failure's message included, fails the run. Few
of its tests read what the mode alone keeps.

A test262 test calls its functions soon after they are compiled, so an
ordinary run never sees the first call of a function that has let go of its
AST, as one first called late in a program has. `-conformance.uncalled=reparse`
has every function let go of its AST as its compile ends, and its first call
parse its text again; `=freeze` has it frozen too, but for evaluated code's.
With `-conformance.compare` each test runs in the interpreter's ordinary way
as well, and with `-conformance.jit` the first of the two runs has the JIT.
It finds a fault only in functions that some test calls: none calls what
`export default async function` makes. It does not go with
`-conformance.debugger`, whose code keeps its ASTs.

### The JIT's flags

With `-jit` (a build with `-tags quickjs_jit`):

- `-jitreport` prints after each benchmark what the JIT did: what it
  compiled, how much of each function ran natively, and what it refused
  or never tried, with why.
- `-jitmem N` sets the JIT's memory budget in MiB. By default the runner
  gives it the runtime's default, 64 MiB, what an embedder gets.
- `-jitbackground` compiles in the background, as `qjs --jit` does where
  GOMAXPROCS is more than 1 (`WithJITBackground(true)`, whatever
  GOMAXPROCS is). Without it the runners compile on the spot.
- `-jitnobaseline` turns the baseline tier off, leaving the optimizing
  tier alone.
- `-jitpadjcc` is `QJS_JIT_PADJCC`: amd64 compiles pad their hot jumps off
  32-byte boundaries.
- `-jitheld` makes a program's compiles the same from one build to the
  next (see compilediff native below).
- `-jitonce`, with `-jitheld`, leaves out the second making of each compile
  that `-jitheld` adds, which has all of them made on the spot, so that
  `-jitbackground` takes effect beside it: `jitdiff -modes` runs so. The
  two without `-jitonce` are refused.
- `-randomseed N` starts every runtime's Math.random at the state the seed
  gives (`WithRandomSeed`, node's `--random-seed`). It changes the
  program's Math.random sequence, so its results, and what the JIT makes
  of them, differ from an unseeded run's; they are the same from one run
  to the next. Without it, the default, each process draws its own.
- `-jitcode FILE` writes every function's code as it is compiled (see
  jitprof below).
- `-jitcompile N` measures the compiles (see below).

```sh
go run -tags quickjs_jit ./internal/cmd/v8bench -jit -jitreport -bench awfy -dir /tmp/awfy -fetch -mode fixed -n 1
```

`-hashes FILE` writes each run's result hash, a line a tool; `-want FILE`
fails a process one of whose runs answered otherwise than the same run in
the file, or that makes more runs than the file holds: babel's answer grows
with each run in a runtime. A file of one run serves processes of one run.
Nothing else hashes its results, so the two are refused with another suite or
mode. A run fails, too, where a name of `-suite` is no benchmark's, or in the micro
mode begins no test's, and where a micro-benchmark throws. `-mode score` is the
suites' own harness, which prints a benchmark's error among its scores and ends
with 0: it is to be read.
AGENTS.md ("Validation") gives the Web Tooling runs that use them. With
`-jit`, a compile that crashed fails the process however right its answers
(it names the first on stderr and exits 1): the crashes a runtime noted by
its close, and at the end those of the runtimes still open, the compiles
their workers began among them.

### Web Tooling, many runs a process

`go run ./internal/cmd/v8bench/manyruns -dir DIR` runs each of the 18
tools 70 times a process (`-n`), in 8 processes (`-procs`) with both
tiers and 8 with the optimizing tier alone, and holds every run's answer
to the same run of one process of the interpreter's. It prints a line a
tool and tier -- how many processes failed, a process's time, CPU time and
peak memory -- and for each that failed its error and the engine's first
frames, and exits 1 if any did; `-out DIR` keeps the outputs, `-suite`
names tools, `-bin` takes a v8bench already built. It is for the JIT
alone, whose state goes on changing from run to run: the interpreter's
runs are the ordinary ones of AGENTS.md ("Validation").

What it finds, and does not. It was written after a crash in compiled code
that prepack came to at its 52nd run. There it fails in 32 of 32
processes with both tiers, and in none of 32 with the optimizing tier
alone, though that tier has the same fault, which the fault's own test
shows in every run; at 20 runs or fewer none of 32 failed, and no other
tool did in 16 processes a tier. So a run in which nothing fails says that
these tools go well on the ways they went, not that a fault is gone: a
test of the fault shows that. How often a fault comes up hangs on small
things. With the answers hashed in the loop that runs the tool, half of
the processes missed this one, so that the loop calls one function and
nothing else (`webtoolingScript`); with a collection forced between two
runs all did, so force none.

That loop changed in all of Web Tooling's fixed runs, checked or not.
Comparing a build from before the change with one after it, in time or by
`compilediff`, put both runner commits (`-want` run by run, and the loop)
on the older side too: the script names one name fewer, and each name made
after it has another number in the code.

What it takes, on a Threadripper PRO 9985WX, each process of 4 processors
(`-cpus`): 9 to 50 s a process of 70 runs, 14 minutes one after another
for one process of each tool and tier, 19 of CPU time. A process peaks at
0.9 to 2.1 GB, coffeescript's at 7: `-p` bounds how many run at once, by
default as many as the machine has processors for.

### Pauses

`go run -tags quickjs_jit ./internal/cmd/v8bench/pauses` measures how long a
script stands still for a collection with 10, 50 and 200 MB alive (`-live`):
it times each of 200,000 turns of a small piece of work from outside (`-n`), in
five processes a size (`-procs`), and prints the medians over them of a turn's
time at the middle, at the 99th and 99.9th percentile, of the longest three,
and of how many turns took 1, 5 and 16 ms more than the middle one. What lives
hangs on one array, or with `-shape tree` on a tree. `-jit` runs it with the
JIT. A process goes on past `-n` until it has seen a full collection, ten times
as many turns at most, and a line with one that saw none gives no pauses; the
line says how many there were. It needs the machine idle.

### Building Web Tooling

Web Tooling's `cli.js` is a webpack bundle no release publishes.
`go run ./internal/cmd/v8bench/webtooling -dir DIR` builds it, as a
command of its own so that v8bench links nothing of the build: it installs
the v0.5.3 commit's lockfile with `npm ci` of the Node its `.nvmrc` names
(10, downloaded and checked against Node's SHA-256), whose npm reads that
lockfile as written, then checks the bundle against its pinned SHA-256. It
needs git, tar and the network.

### Micro-benchmarks

`-mode micro` runs QuickJS's micro-benchmarks,
`internal/v8bench/microbench.js` (QuickJS's `tests/microbench.js`, kept as
it is there), and ours, `microbench_extra.js`, written the same way. Each
test is given the same work every run -- what QuickJS takes about 150 ms
for, the work the comparison with QuickJS in benchmarks.md is made with --
`-n` times, and the fastest time of one operation is printed. It needs no
`-dir`; `-suite` names tests by the start of their names. Every runner has
it, so the four engines run the same driver.

```sh
go run ./internal/cmd/v8bench -mode micro -n 1 -suite empty_loop,func_call
```

`microbench_extra.js` covers what QuickJS's file does not:

- generators, async functions, try statements, iterators, using
  declarations;
- closures made and called anew; arguments a callee reads in a loop, its
  rest parameter's array and a strict arguments object; a function
  capturing ten locals that makes its closure on one call in eight;
  closures of seven captured locals kept until their pools run out;
- calls in tail position; method calls with a frame and without;
- loops of a few simple instructions, which time the register
  interpreter's dispatch (the Go table's with `QJS_NONATIVE=1`);
- functions' names and lengths, one function's and every kind's through
  one site; classes, arrows and methods made at each turn;
- private class members, Math.random, the `in` operator, a delete of an
  object's last property;
- constructors made as a program runs, a function's, a class's and a
  subclass's, each constructing 64 objects, several of one function's
  code alive at one site, and a mixin's applied to two classes;
- `new.target` read by functions called and constructed and by an abstract
  class, instances of classes that extend `Error`, `Array` and `Map`, and a
  `Map` made in a function called;
- an ordinary object's index keys: a table of character codes read, a read
  of its prototype's, keyed stores sparse and dense, for-in and
  `Object.keys`;
- object and array spread, object rest, computed keys and spread calls;
- Array.prototype.forEach, reduce, map, filter and some, with their
  callbacks varied: made once or anew, a function expression or an arrow,
  reading `this`, writing what they captured, called by a loop of the
  script's own;
- numbers alone at a sum that met a string: before its code was compiled,
  in code compiled for numbers, and in another runtime that ran the same
  code, which the driver compiles once for both; and at a comparison, as a
  value and as a branch, that met one string, object or BigInt, or a BigInt
  in the other runtime;
- a closure's appends to a string it captures and the worst cases of
  growing one in place: reads between them, reads that keep the string, a
  few to a new binding;
- a template's render into a local, with escaping and numbers;
- for-in loops the last cursor cannot serve; arrays past 16,384 elements;
- a typed array's callback methods and its element reads and writes over
  every element type; reads whose sites meet two element types; elements
  updated by an expression of another array's; a DataView's getters and
  setters;
- operators and comparisons of objects, by each way an object converts to a
  primitive: a valueOf that stores, Symbol.toPrimitive, toString, a Date's;
- Map's and Set's forEach; String.prototype.indexOf and
  Array.prototype.indexOf;
- Array.prototype.toSorted by a comparator, of three numbers or objects and
  of a thousand;
- Array's at, includes, indexOf, slice, copyWithin, some and reduce on five
  elements, and Object.keys of two properties, where a call of a built-in
  costs more than what it does;
- String's methods that run no script: at, codePointAt, toUpperCase, trim,
  startsWith, padStart, repeat, slice, concat, String.fromCodePoint;
- Math.imul, clz32, pow, atan2 and hypot; a template and a chain of calls
  joined;
- BigInts' division, shifts, hashing, comparisons, powers, modular
  exponentiation, digits of pi and decimal strings;
- regular expressions as programs use them: validating, tokenizing with a
  global and a sticky pattern, replacing by a template and by a function,
  splitting, matching every number, named groups, the u and i flags, a
  subject made just before;
- objects a loop carries from turn to turn and what keeping them out of
  the heap may cost: functions run once, loops left early or on most
  turns;
- JSON.parse and JSON.stringify over records, numbers, strings,
  dictionaries and layouts that vary, with a reviver, a replacer and
  toJSON;
- arrays made at each turn and an array given, read and written in one
  loop, and an Array's elements at constant indexes stored at others;
- arrays of doubles read, written, updated and copied, a grid relaxed in
  place and a matrix product (`array_f64_`): over arrays appended to,
  made by `new Array(n)` and filled upwards (`_up`), filled from the last
  element down (`_down`) and with holes left (`_holes`), what is read going
  to arithmetic, or to where a hole has to be undefined (`array_f64_copy`,
  `array_f64_keep_up`, `array_f64_defined_down`);
- arrays that hold more than numbers: objects and booleans stored, a number
  stored over an object, elements told apart by `typeof`, holes read;
- arrays of doubles a string is stored in once loops have run over them
  (`array_late_string_`): once in a run, in a fresh array each turn, and by
  a function the summing loop calls;
- integers whose sums stay within an int32, that live across a call or
  outnumber the registers, and whose quotients and products are no int32
  (`int_`).

What the first run alone pays, the fastest of several does not show.
`array_late_string_once` stores its string half way through every run, but
only in the first has its code yet to meet one: compare `-n 1` with
`-n 5`, a process each. Its work is a few milliseconds, so that a
deoptimization and a compile show in it; with the JIT, `-jittier FILE`
writes a line for each, and prints their counts. The other tests that end
in a string store one at every turn, and any run shows what it costs.

### Profiling native code: jitprof

pprof cannot say what native code spends its time on: its samples there
have no symbol. `-jitcode FILE` writes every function's code as it is
compiled, with what the backend emitted each stretch for (a value and its
operation, a block's end, an edge, a cold path, an exit). `jitprof`, in
the encoder verifier's module, joins it with a CPU profile: the native
samples by operation, by function, and the hottest functions'
instructions, disassembled (`-full` for all of them, `-listing` for their
SSA). It decodes amd64 and arm64; operation marks are amd64's only. It
needs a profile that keeps native PCs: Go on darwin/arm64 collapses them to
`runtime._ExternalCode`. Profile runs of ten seconds or more: the profiler
takes a hundred samples a second.

```sh
go run -tags quickjs_jit ./internal/cmd/v8bench -jit -bench awfy -dir /tmp/awfy -suite List -mode fixed -n 40 \
  -jitcode /tmp/list.jsonl -cpuprofile /tmp/list.cpu
(cd internal/jit/verify && go run ./cmd/jitprof -code /tmp/list.jsonl /tmp/list.cpu)
```

### Compile cost: -jitcompile and TestJITCompileWork

`-jitcompile N` runs every compile a run makes N times, each as the
program made it, and throws away all but the first. After each benchmark
the runner prints each phase's time per run of them all -- the SSA's build
and optimization, the backend's analyses, its allocation's uses,
liveness, intervals, hints and scan, the calls' saves and records, the
instruction selection and the encoding (`mir.Times`) -- each phase's
steps, the builds thrown away before the ones compiled and their values
(`ssa.Func`'s `Discarded`: in the build's time and not in its steps), and
what the repeated compiles allocated. That is the compiler's own CPU and garbage,
apart from the program's. With `-cpuprofile` or `-memprofile` the profile
is mostly the compiler's, and `pprof -focus=jitRegCompileRepeat` is
nothing else.

```sh
go run -tags quickjs_jit ./internal/cmd/v8bench -jit -bench octane -dir /tmp/octane -suite Typescript -mode fixed -n 1 -jitcompile 10
```

One such figure is of one schedule of the program's compiles, which any
change moves (optimizing.md, "Builds and the machine").
`internal/cmd/v8bench/schedules` compares builds over 20: it runs each at
compile thresholds from 390 to 409 invocations (`-jitwarmup`), and prints
for each program the compiles, the values they build, their cost, that by
value, and the first and the later runs' -- the median, the least and the
most of each build, then of each build's difference from the first at the
same threshold, and at how many it is lower. The costs are user
instructions where Linux's `perf` counts them, which other work on the
machine hardly moves, and user time elsewhere. `-suite` and `-n` choose
programs and thresholds, `-p` how many processes run at once.

```sh
go build -tags quickjs_jit -o /tmp/base ./internal/cmd/v8bench    # at the base
go build -tags quickjs_jit -o /tmp/change ./internal/cmd/v8bench  # at the change
go run ./internal/cmd/v8bench/schedules -dir /tmp/octane base=/tmp/base change=/tmp/change
```

`TestJITCompileWork` (internal/vm/jit_work_test.go) holds the compiler's
work to a record, internal/vm/testdata/jit_work.txt. Its corpus is a
function of each of `TestJITCompileLinear`'s shapes at 400 values (2,000
diamonds), `TestJITLongCode`'s function at 6,000 statements, compiled first
and again after two deoptimizations, `TestJITManySlots`' of 1,000 locals
and the micro-benchmarks' asm.js kernels. Each is compiled on any host from
the same SSA for every CPU of `jitCPUVariants` -- amd64 with SSE2 alone,
with SSE4.1, with AVX, and with AVX and the JCC erratum's padding; arm64
without and with FJCVTZS -- whatever the host has. Its measures are work,
not time: the steps of the hints' lists as the lowering asks them
(`ir.Program`'s `HintSteps`), as the VM records them and the element
lists, and of the feedback's answers to the build; the bytes the SSA's
build and Optimize allocate, the values and blocks Optimize leaves, the
builds thrown away before the one compiled and their values
(`Discarded`), and the steps of its holder sets (`HolderSteps`); and each
backend phase's steps (`mir.Times`' Steps, the loops whose length is not
the item's own) and bytes, with the collector off. A phase whose loops
count no steps shows its growth only in its bytes.

### The loops whose peeling is misjudged: TestJITPeelsWhereAGuardLeaves

internal/vm/testdata/jit_peel_residue.txt lists the loops the SSA's builder
peels, or leaves, otherwise than a build of each way shows to be right.
`TestJITPeelsWhereAGuardLeaves` holds the list to the micro-benchmarks'
functions, and `TestJITPeelsWhereAGuardLeavesInCorpora` to Octane's and Web
Tooling's, which it skips where no directory is named. Each line has a class,
the cause as the test finds it, never as a line says it: a line under another
class than its loop's fails, as one of a loop that no longer differs does.
The list names a loop by its header's PC, which an instruction more or less
before the loop moves, so a front-end change that changes register code also
runs the second, on Octane's files (`v8bench -bench octane -fetch`) and Web
Tooling's `cli.js`:

```sh
QUICKJS_JIT_CORPUS=/tmp/octane QUICKJS_JIT_CORPUS_WEBTOOLING=/tmp/webtooling \
  go test -tags quickjs_jit ./internal/vm -run '^TestJITPeelsWhereAGuardLeavesInCorpora$' -count=1 -v
```

## placements

`internal/cmd/v8bench/placements` compares two builds. One build of each
side compares where the linker put package vm's hot code as much as the
code.

- `build -label NAME` makes eight builds of the working tree, each placing
  `callObject`, the JIT's leaf calls, `runReg`, `rhCallW`, `nativeDrive`
  and the assembly (the native handlers and the JIT's leaf stubs)
  differently in a balanced design, and checks each with `go tool nm`.
  `-tags quickjs_jit` builds them with the JIT; `-k N` makes only the
  placements a `-k N` compare runs. It builds as the layout lock
  measures, with `CGO_ENABLED=0` and `-buildvcs=false`.
  The pads are code and initialized data; they add nothing to the zeroed
  data, where the Go runtime's hot variables are.
  Where the pads' `init`, one more in package vm's list of them, puts those
  variables half a line off all the same, `build` makes the initialized data
  32 bytes larger and says so.
- Both commands check the layout lock's anchors (`internal/vm/layoutlock.txt`)
  by `go tool nm`, code modulo 4 KB and the Go runtime's variables modulo
  64: `build` refuses a build with an anchor off its target, moved by the
  placement's own pads and phase and no more, and `compare` also one that
  lies elsewhere in one label than in the other, before it times anything.
  Each such anchor is named with its distance. `-force` goes on. An anchor
  apart at every placement would show as a difference at every placement.
- `compare A B` runs two labels' placements in turn and reports each
  side's mean: of a benchmark under a second, its steady time a run, the
  warm-up runs left out; of a longer one, its one run. `-steady` runs a
  long one again too and adds each benchmark's one run, first+steady,
  beside (optimizing.md, "Builds and the machine"). `-v` prints each
  placement's figure.
- On windows/amd64, `build` clears DYNAMICBASE in each build's PE header
  and checks it loads at its image base, and `compare` runs each process
  from a fresh copy of its build (`-fixedbase`, `-freshcopy`, on by
  default there, as in the matrix): Windows otherwise loads each file
  where it chooses, in steps of 64 KB the layout lock does not hold.
- `-parallel` runs both labels at once, each on a group of CPUs of its own
  -- the fastest cores', a level 3 cache's, one NUMA node's, found by
  `-cpus auto` among the CPUs the tool itself may run on (a `taskset`'s, a
  container's) or given as `-cpus "0-5;6-11"` -- the groups swapped from
  one run to the next. `-k 4` takes four of the eight placements.
- `-micro` compares the micro-benchmarks, in parallel too: each
  placement's binary in micro mode, each test's best round, beside each
  test at how many placements the second label is more than 2% slower,
  then the tests 3% or more slower at every placement, and those that one
  label has no time of. A round is a
  process with `-n 1`: its figure is each test's first run, the compiles
  that run waits for included, so that half a millisecond spent once is
  8% of a test of 7 ms. Of a test it flags, give both figures, the first
  run's and the best of five's (`v8bench -mode micro -n 5`): a difference
  in the first alone is what warming up costs, once.
- `-jit`, with builds made with `-tags quickjs_jit`, also moves the JIT's
  code at each placement: where its first code goes in its arena
  (`V8BENCH_JITPAD`), where its later chunks and functions go
  (`V8BENCH_JITSEED`), both by whole 64-byte lines, and how far into its
  line each function's code starts (`V8BENCH_JITLINE`, 0 to 56 bytes by 8;
  `-k 4` takes 0, 16, 32 and 48). That moves its loops, which the backend
  starts at a line, and its branches within their lines and 32-byte fetch
  windows. Each is 0, and production code unchanged, outside the tool.
- `compare` ends with 0 whatever is slower, which is for who reads it to
  judge, and with 1 where a build is not what it is to be, a run fails or
  nothing was compared.
- A label `NAME@VAR=VALUE` runs a label's builds with an environment
  variable set, as `tip@QJS_JIT_PADJCC=0`.

```sh
git checkout base   && go run ./internal/cmd/v8bench/placements build -label base
git checkout change && go run ./internal/cmd/v8bench/placements build -label change
go run ./internal/cmd/v8bench/placements compare -dir /tmp/v8-v7 base change
go run ./internal/cmd/v8bench/placements compare -parallel -k 4 -bench octane -dir /tmp/octane base change
go run ./internal/cmd/v8bench/placements compare -parallel -k 4 -micro base change
```

## Other engines: goja, external, matrix

`internal/cmd/v8bench/goja` runs the same suites the same way on goja. It
is a module of its own, run from its directory, so that go-quickjs never
depends on goja (`TestNoGojaDependency` fails if goja reaches go-quickjs's
`go.mod` or `go.sum`).

```sh
(cd internal/cmd/v8bench/goja && go run . -dir /tmp/v8-v7 -mode fixed -n 5)
```

`internal/cmd/v8bench/external` runs them on an engine that is a program
of its own -- QuickJS's `qjs`, or `node` -- from a driver script that does
the same work, and reports the same times without Go's allocation counts.
`-arg` passes the program an argument, once for each: `-engine node -arg
--jitless` runs Node with its JIT compilers off.

```sh
go run ./internal/cmd/v8bench/external -engine qjs -cmd /path/to/qjs -dir /tmp/v8-v7 -mode fixed -n 5
```

`internal/cmd/v8bench/matrix` makes the tables comparing the engines --
go-quickjs without and with the JIT, QuickJS, Node without and with its
JIT, goja -- from every runner above, built from the checkout: the V8
suite, Octane and Are We Fast Yet as milliseconds for the fixed work, each
the median of three fresh-process runs, with go-quickjs's time over
QuickJS's; the V8 suite's own scores; the micro-benchmarks' largest gaps.
Where the OS gives a process CPUs of its own it runs two at once, on
groups as `placements -parallel` finds them (`-parallel=false` one at a
time). It keeps every run's output, what the machine and the engines
were, and the tables, which `-report DIR` prints again without running
anything. A run that failed is in no table: its output is kept as
`*.failed.txt` and named after the tables. benchmarks.md ("How these were measured") gives the full
command.

```sh
go run ./internal/cmd/v8bench/matrix -qjs /path/to/qjs -v8 /tmp/v8-v7 -octane /tmp/octane -awfy /tmp/awfy -fetch
```

## Reading the compiled code

`internal/cmd/disasm` prints the bytecode a script or module compiles to,
each function's register code under the source lines it comes from.
`-func` picks functions by name; `-jit` says whether the JIT lowers each
function. When a micro-benchmark moves, look here first: it shows which
instructions a loop runs as.

```sh
go run ./internal/cmd/disasm -func global_read bench.js
```

`internal/cmd/regcount` counts, over directories of code, the register
code's patterns the fused instructions take and those they leave -- a
step before a compare-and-branch, `x * k`, `(x ± y) | 0` -- the evidence
an operation's value is spent on. `internal/cmd/regrefusals` counts the
register backend's refusals by reason.

`internal/cmd/hotdiff` compares the register interpreter's hot functions
in two builds, instruction by instruction, the native handlers' block
included; its package comment gives its use. It ends with 1 where one differs or
is missing, and where neither build has it, but for what a build may be without.

`internal/cmd/stepcount` counts the instructions a program runs from one
arrival at a function to the next, function by function, by stepping them
one at a time under gdb, and the 64-byte lines of code they lie on; given
several builds it prints the change from the first to the last. It counts
instructions, not time: it says where a change made more or fewer of them
run, and a timing says what they cost. It needs gdb with Python.

```sh
go run ./internal/cmd/stepcount -at newRegGenerator -bin /tmp/a,/tmp/b -- \
  -mode micro -suite generator_create -n 1
```

`opcache`, in internal/jit/verify's module, counts the entries of AMD Zen
2's op cache that each micro-benchmark's loop takes without the JIT, and
names the loops that fill one of its sets (docs/optimizing.md, "The order of
the native handlers", says when and how to run it). It reads what a
loop runs from the processor's record of taken branches; any processor that
has one will do, since only the code's addresses count, and those may be a
Windows build's (`-at`). Checked against the counters of a Ryzen 5 3600, it
tells the loops that are decoded again and again from those that are not,
but not how much one loses.

## rootcheck

`internal/cmd/rootcheck` finds references package vm's Go code holds in
memory of Go's own over a call that may collect the engine's heap, where
nothing tells the collector of them: a slice, a map, a structure, a captured
variable, a literal made for a call, an exception on its way out. It
type-checks the package with the standard library alone, asks the compiler
what of it goes to Go's heap (`-gcflags=-m`; a compiler that says nothing is
an error), follows the calls, function values included, to a safepoint, and asks
of every variable live over one whether it is rooted
(docs/engine-heap-design.md, "What Go's memory holds"). Its test holds the list
empty, plain and with the JIT.

A run ends with 1 where its list has a finding, with 2 where it could not look --
a package that does not build, a flag or a function it does not know, two lists at
once, a list of the packages around without `-outside` -- and else with 0. `-list` ends
with 0 whatever it finds, for who wants the list alone. What is beside the findings
does not count: the calls of which it does not know what they call, which each run
counts on its standard error, what `-unread` says is kept and why, the totals. `-lost`,
`-fields`, `-uncovered`, `-why` and `-held` are to be read and have no findings; of
`-made` the findings are the references made by arithmetic that no reason is known for
and the numbers of records held over a collection.

One run is one list of one build. A gate is CI's step, all the lists of every build,
which the package's tests hold empty or to their reasons:

```sh
QUICKJS_ROOTCHECK=all go test -count=1 -timeout 20m -v ./internal/cmd/rootcheck
```

All its lists go by one graph of calls (callees.go). A call of a function's value goes to
what is seen to come to the variable, the field or the parameter, by a named function type
or not, and where something may come to it unseen, to every function of that signature that
is made a value anywhere. What the host can give or set, an exported field or parameter of a
public package, may be the host's own, and so may an interface's value whose type the host
can name. One of an interface's method goes to that method of every type that
has the interface, and what another package is given to call it calls there, the texts of
errors and of what it prints among them, or in any later call of that package's where it
keeps the function. An error may be the host's in package vm too, for its context's is what
stopped the script: a call that asks one for its text or for what it wraps may run script,
unless it is an error that a package has in a variable. A call of which none of this finds anything is
*lost*: it is taken for the host's code, which may do whatever there is, so that it hides
nothing. Each run prints how many there are and `-lost` which; `TestLostCalls` holds them to
`testdata/lost.txt`, so that a new way to call something shows there. A function that
nothing sets is lost too, unless a test or a file that this build leaves out sets it: then
the call does nothing here, and each run prints how many those are. `placed` has the calls
that are known to come to nothing of the engine's, each with its reason, which the test
holds to be needed, and what is still found for such a call to come to no collection. What
package heap is given to call it calls in a collection, or where there is none
(`TestWhatTheHeapCalls`). `testdata/ways` has each way a call can come to what
it calls, and `TestPlantedIsFound` puts references into functions of package vm that call a
script and has the check find every one.

An empty list is a proof of Go's code alone, and as good as its reasons: the notes on lines,
`placed`, and the calls `vmRules` cuts (`cut`), each beside why. Of native code it says
nothing: runs under forced collections show that.

It runs go once for what it reads, in the module's root and with the flag spelled
`-m=1`: the build cache has the answer for the next run, with files' names relative
to where go first ran, so that a build of one's own with `-m`, made elsewhere, must
not be what answers. The cache can lose what was said of a package and keep the package,
which go then gives in silence: such a package is compiled once more, with a flag no build
had before. Its tests build each set of tags once between them (`built`), with
every package that one of them asks about, and read each selection of these once from that
(`loaded`).

What it reads is source for a platform and tags, and where the compiler puts things there:
the machine it runs on makes no difference. Its tests read the machine's own platform,
or what `QUICKJS_ROOTCHECK` says: another of the list `builds` (`linux/386`); `all`, every
build of that list, each platform in a process of its own, two at once, which
fails unless every test that reads the module passed on each; or `samples`, none of the
module, the packages under `testdata` alone. CI has one step that reads all, on Linux; the
job with the newest Go reads `linux/amd64`, and every other step `samples`. A new test that
reads the module calls `ofModule`, by which that step finds it. The list has a build for every file of the packages
that CI builds for any target (`TestNoFileIsLeftOut`). On a platform that the JIT has no
code for, a finding is a fault as anywhere, but no reason is asked to be needed (`allCode`).

```sh
QUICKJS_ROOTCHECK=windows/amd64 go test -count=1 ./internal/cmd/rootcheck
QUICKJS_ROOTCHECK=all go test -count=1 -v ./internal/cmd/rootcheck
```

`-outside` checks the packages that use package vm instead, read together with
it: the public package, `stdlib`, `wasm/wasmjs`, `inspector` and `cmd/qjs`. A call
of the host's code there -- a function or an interface it gave, a value printed
by its own method -- may collect, since that code may run script. A test holds
this list empty too, plain and with the JIT and WebAssembly. It has each use of
`hostaccess.Unwrap` as well, which gives a public value's reference and keeps
nothing: only a test may, and the packages have `hostaccess.Pinned`.

```sh
go run ./internal/cmd/rootcheck -tags quickjs_jit
go run ./internal/cmd/rootcheck -words=false                 # words of the goroutine's stack too
go run ./internal/cmd/rootcheck -why Runtime.toPrimitive     # by which calls it reaches a collection
go run ./internal/cmd/rootcheck -held Runtime.callObject     # over which call it holds its parameters
go run ./internal/cmd/rootcheck -lost                        # the calls of which it does not know what they call
go run ./internal/cmd/rootcheck -tags quickjs_jit,quickjs_wasm -outside .,stdlib,wasm/wasmjs,inspector,cmd/qjs
go run ./internal/cmd/rootcheck -unread -tags quickjs_jit,quickjs_wasm -outside .,stdlib,wasm/wasmjs,inspector,cmd/qjs
go run ./internal/cmd/rootcheck -above -tags quickjs_jit,quickjs_wasm -outside .,stdlib,wasm/wasmjs,inspector,cmd/qjs
go run ./internal/cmd/rootcheck -off -tags quickjs_jit,quickjs_wasm -outside .,stdlib,wasm/wasmjs,inspector,cmd/qjs
go run ./internal/cmd/rootcheck -given -tags quickjs_jit,quickjs_wasm -outside .,stdlib,wasm/wasmjs,inspector,cmd/qjs
```

With `-outside`, two more lists are to be read, not held empty: `-fields` has the
fields and variables there that hold a reference, each right only if its owner is
rooted, and `-uncovered` the functions that may have a reference while nobody has
taken the runtime, when an idle collection may come at any time. The checker cannot
see there that a caller has taken it.

What a variable alone holds is found in the goroutine's stack, but for a collection that
comes where no frame runs, no entry lies within another and nobody uses the runtime:
nothing reads the stack there. `-unread` lists what a function has in a variable alone over
such a collection. It asks from every function by which the host enters, those that hold
collections off among them (what it has of one would need a root before the entry could let
them run), by the calls that make no frame. The functions that make one are
`internal/vm/testdata/framed.txt`, and the package's tests fail where a collection within
one of these reads no stack. A test holds the list to what `keptUnread` has a reason for.

With `-outside`, `-above` lists what a function there has in a variable alone over an entry of
the public API that may be the outermost, or over code of the host's, which may enter: where
nobody has the runtime and no frame runs. A test holds it empty (`TestNothingHeldAboveAnEntry`),
so that a collection in such an entry need not read the frames above it. `calledIn` has the
exported functions that the engine calls itself, `entersNot` those from which no such entry
begins, each with its reason, and a note on a variable's line says what has its value.

With `-outside`, `-given` lists what an exported function of the public package gives the
host, or puts where the host has given it a place, that has a reference and no root of its
own: an exception as the engine throws it, above all, which has to be a `*quickjs.Error` by
then. A test holds it empty but for lines that say what has it (`// gcroot: reason`).

A heap that cannot read the goroutine's stack collects only where each function under way is
known to hold nothing (`holdsNothing` in package vm). `TestHoldsNothingIsWhole` holds that
list to the graph: none in it has a reference in a variable over such a collection, but for
those `keptListed` has a reason for, and none is missing between one of the list and a
safepoint, which would hold off every collection there without a sign.

With `-outside`, `-off` lists where a function there holds collections off, by an entry
that is not audited or itself, around what may run a script. A test holds it empty.
A call of an interface's method goes to every method of that name that the type may
have, and one of package fmt's that is given a value of the host's to that value's own, so
that one of which none runs a script, or a function of the host's that is to run none, says
why on its line (`// noscript: reason`); a note
that nothing needs fails.

A finding is mended by holding what it names (`openHeld`, `hold`,
`holdValues`, `heap.PinValue`) or by keeping it on the value stack. Where
something the check cannot see keeps it, `// gcroot: reason` at the end of
its line says what does. `vmRules` in its main.go has what it knows of the
engine's names; its `testdata/sample` has each kind of finding beside what
is like it and in order, and `testdata/outside` those of a package that uses it.

```sh
go run ./internal/cmd/rootcheck -barriers -tags quickjs_jit
go run ./internal/cmd/rootcheck -barriers -dir wasm/wasmjs -tags quickjs_wasm
```

With `-barriers` it lists instead each write of a reference, an atom, a
`TracedRef` or a pointer to a record into a payload or a record of Go's of which no barrier is told, or only after a call that may
collect, or only under a condition that the write is not under
(docs/engine-heap-design.md, "Writes into Go payloads"), but for one that says
there is something to tell of (`sure`: the value is a reference, the payload
has an owner, the record a number). The fields
are those the tracers read, `TracePayload` and `TraceRecord` with what they
call. A finding is mended by the barrier. `vmBarrierRules` in barrier.go names
the barriers, the functions whose callers tell of what they write, and the writes
that need none, each with its reason; `testdata/barriers` is its sample. An exception
names one write, by the function and the field, with `, told` where a barrier is told
but not on every way, or late, and a number from the second to one field on: another
write in the same function is found. To put a reference into a map as a key is a write,
whatever value goes with it. A write that begins at the runtime needs no barrier, as
every collection reads that whole, but for one into a field of the current realm which
its tracer visits for some collections alone (`passed`); there an entry in the realm's
list of what is new (`newRoots`) tells it as well.

```sh
go run ./internal/cmd/rootcheck -args -tags quickjs_jit,quickjs_wasm -outside .,stdlib,wasm/wasmjs,inspector,cmd/qjs
```

With `-args` it lists instead each write of a built-in into the slice of arguments it is
given, by itself or by a function it gives them to: an element set, its address taken, a
`copy`, `clear`, `append` or sort. A built-in is each function that takes what a
`NativeFunc` does, a leaf's and a constructor's too, in package vm and in those that use
it. And it lists each such write into what a `heldList`, which grows while the collector
reads it, has so far. Both lists are held empty, with no exception; `testdata/args` is
the sample. It does not see a write by a function that is called through a variable. An
embedder's own Go function is given what the arguments are converted to, not the slice.

```sh
go run ./internal/cmd/rootcheck -scopes -tags quickjs_jit,quickjs_wasm -outside .,stdlib,wasm/wasmjs,inspector,cmd/qjs
```

With `-scopes` it lists instead each function that may come back with a handle pinned or
something held that it has opened no scope for, and the calls by which: the built-ins,
what the host can call, and what nothing in Go calls, as native code does. A scope counts
from where it is opened to where it is closed in the same block, and to the block's end
where that is deferred; a `return` with one open is a finding of its own. A scope of the
handles alone is none for what is held. A call of which it is not known what it calls is
one that may hold something. The calls of which that is not so are reasons of
`vmScopeRules` in scopes.go, each with the line of the module's code it rests on, which
the test looks for, as it does for a reason that nothing needs. `testdata/scopes` is the
sample.

```sh
go run ./internal/cmd/rootcheck -names -tags quickjs_jit
```

With `-names` it lists instead each write that gives what the JIT keeps -- code, what
a function learned, a pool, a site's cache, call feedback -- the name of something a
collection may free, and of which nobody is told (docs/engine-heap-design.md, "What
the JIT keeps"). The checks are those of `-barriers`, with the calls that list such a
thing (`jitLearned.took`, `jitYoung.entry` and `pool`, `cacheTook`, `regCallsHold`)
for barriers. It names, too, a type with names in it that it does not know, a field of
`jitState` with a name that no collection reads, and a call that tells without which
it would find nothing. names.go has the types, the functions whose callers tell, and
the exceptions, each with its reason; `testdata/names` is its sample. It sees no write
through a pointer to a plain value, and nothing that native code writes: `nativePools`
lists by hand which functions of the emitters have native code store to a pool, how
often, and how the collector has what they give back, and a test compares it with the
emitters' source. A routine that gives something back to a pool goes there.

```sh
go run ./internal/cmd/rootcheck -layouts -tags quickjs_jit
```

With `-layouts` it lists instead each write of an object's layout, or of a layout's
number, into a field or a package variable, and each making of many objects by one
layout, where the layout has not come from `sharedLayout`, which gives none that is one
object's own (docs/engine-heap-design.md, "Shapes and atoms"). `vmLayoutRules` in
layouts.go names the fields that need no question, each with its reason: most are
compared with an object's layout and never given to one. The test fails, too, for a
field in that table that the package no longer has; `testdata/layouts` is the sample.
A reason that begins with "shared" says that objects share what the field has: package
vm asks that of it as the heap checks itself (`askShared`), and
`TestSharedLayoutsAreLookedAt` fails for a field of which it does not.

```sh
go run ./internal/cmd/rootcheck -shares -tags quickjs_jit
```

With `-shares` it lists instead what goes against the functions of a template
sharing their data (docs/engine-heap-design.md, "Functions"): each write into a
`funcData` or a `funcExtra` that may be shared, each comparison of two
functions' data or closures, which are the same for all of them, and each map
by such pointers. A write is in order into what the function made itself or
`ownFn` gave it. A comparison or a map that is in order says why in a remark on
its line or right above it, `// sharecheck: reason`, which covers that one
alone; a remark beside nothing that needs it is listed too. `vmShareRules` in
shares.go names older functions that may write or compare, each with its
reason: a new one gets a remark, not an entry there. `testdata/shares` is its
sample, with a fault of each kind.

```sh
go run ./internal/cmd/rootcheck -views -tags quickjs_jit
```

With `-views` it lists instead where a view of a string -- its text or code
units read where they lie, as `strFlatView` gives them -- goes to memory that
outlives the function's variables: a field behind a pointer, a map, a slice's
elements, a package variable, a channel, an interface, a closure or literal on
Go's heap, or a call that keeps it. No collection finds the string from there.
It follows views through variables, calls and results; of another package's
functions it asks the compiler ("leaking param"). A finding is mended by a
copy (`strGo`, `internCopy`). `vmViewRules` in views.go names the functions
that give a view, and what is in order all the same, each with its reason;
`testdata/views` is its sample.

```sh
go run ./internal/cmd/rootcheck -elems -tags quickjs_jit
go run ./internal/cmd/rootcheck -elems -tags quickjs_jit,quickjs_wasm -outside .,stdlib,wasm/wasmjs,inspector,cmd/qjs
```

With `-elems` it lists instead where a slice or a pointer into an object's elements or
properties, or a map's entries (`Runtime.objElems`, `objVals`), is used after a call that
may run a script, or that may give an object other storage of that kind or fewer slots. A
variable keeps the memory, so that what is read there is no freed memory, but it is not what
the object has. It has a loop over such a slice too, whose body makes the call; a write into
one of what a call gives; and a slice given to a function that uses it after a call of its
own. A slice that goes to a field, a package variable or a literal is listed, since it is
not followed there, and so is an exported function that gives one. With `-outside` it asks
of the packages around, for which any function of the host's may run a script.

A finding is mended by reading the storage again (`e = r.objElems(o)`), or by asking for an
element at a time (`ElementAt`). What is in order all the same says why at the end of the
line of the call, or of the store into a field: `// elems: reason`. The note covers that
line alone, and one that nothing needs fails the test, which holds the list empty.
`vmStorageRules` in elems.go names what gives storage, what replaces it and what runs a
script; `testdata/elems` is the sample.

A way to read elements that the check does not know would leave it blind. So the words of a
slice (`heap.SliceWords`) are storage whoever gives them; a slice of values made of an
address is listed where it is not known what lies there; and the test fails where fewer
calls than some number near today's give elements. It does not see:

- that two names are one object. New storage for an object that the function has made
  itself is in order, unless the slice is of the variable that names it;
- a length or an index kept in a variable of its own, by which the storage read again is
  indexed: Go's own check panics there;
- a slice in an interface, nor when a function literal runs that has one: it is taken to
  run where it stands;
- what native code does with an address it is given, and views of a typed array's bytes,
  which are Go's memory.

```sh
go run ./internal/cmd/rootcheck -stores -tags quickjs_jit
go run ./internal/cmd/rootcheck -stores -tags quickjs_jit,quickjs_wasm -outside .,stdlib,wasm/wasmjs,inspector,cmd/qjs
```

With `-stores` it lists instead each write by such a slice of which the collector is not
told: a minor collection looks into an old storage only where a barrier has told of it, so
that a function that puts a reference into one, or moves what is there, tells of the
storage or of its object after it, with nothing between the two that may collect. A
function that writes into a parameter may leave that to who gave it the slice, and the call
is a write of its caller's then; one that may collect after it has written cannot, and is
given a list of Go's. A write into a storage that the function has just made needs no word
until a collection may have come.

A finding is mended by the barrier (`StoreElemRange`, `ElementBarrier`, `ObjectBarrier`),
or by a list of Go's that is copied in as all is done. What is in order all the same says
why at the end of the line: `// store: reason`, after another note if need be. A note that
nothing needs fails the test, which holds the list empty, and so does a function of another
package that is given a slice of storage and that `vmStoreRules` in stores.go does not say
of whether it writes there. The test puts functions with faults at the end of a file of
package vm's and wants each found. It does not see:

- whether what is told of is the storage that was written to: a word of one is taken for
  the other;
- a store with no slice, which goes through `StoreElem` or is the business of `-barriers`,
  and native code's: marks held open and `TestBuiltinsTellOfWhatTheyStore` are for these.

## compilediff

`internal/cmd/compilediff` compares what the front end makes at two
revisions, for every `.js` file of the directories it is given, as a
script, strict, a module, for a debugger, with Node's quirks and as an
eval's code: every field of every function, its constants, its register
code an instruction a line with each instruction's position, the line
table's answers, and a rejected program's exact error. It prints the
first difference by file, mode, function and line.

- `-mutants N` adds N mutations of each file.
- `-reg` compares the register code alone, each operand as what it names
  (a name, a constant, a site by its kind and name), so that a change that
  numbers a function's tables anew compares by its code; `-nopos` without
  positions, `-noleaf` without leaf kinds.
- `-reparse` (this side alone) compiles every function that can let go of
  its AST from its text parsed again, as a function first called after
  the aging does (docs/register-interpreter.md, "Compiled at the first
  call"): compared with the same revision, the same output says the parse
  again gives the code the AST gives.
- `-freeze` (this side alone) freezes every function that can be before the
  code of any is compiled: the same output says that a frozen function's
  bytes give back all it was, and its text the code its AST gives, with the
  methods written in it left frozen.

```sh
go run ./internal/cmd/compilediff -base origin/main -mutants 8 /tmp/octane /tmp/test262/test
```

It ends with 1 where the output differs, and where a compile panics here,
though the base's does so too. What has compared nothing is an error: directories
without a `.js` file, two empty dumps, two `-jitcode` files with no compile.

The same output means the change alters nothing a program that compiles
does, nor what the JIT is given. It says nothing of programs that must be
rejected and that its directories lack, of what is made lazily (the line
table), of concurrency, of what the output keeps alive, or of time.

### compilediff native

`compilediff native` does the same for the JIT, over two builds' runs
of a suite with `-jitheld`. `-jitheld` holds the clocks the JIT's cache
ages code by, has a loop of native code that has spent its budget of back
edges decide by the back edges it ran, not by the processor's clock,
whether it gives itself another or calls Go (`abi.EdgeClockCredit`), and
turns Go's collector off, so that a program's compiles are the same from
one build to the next; it runs at a memory limit of 3 GiB, where the
collector does run, unless `GOMEMLIMIT` gives one. The engine's heap
collects after 1 GiB of allocation, not 4 MiB: what a collection finds
dead leaves the feedback too. It also makes each of the optimizing tier's
compiles a second time, for arm64 with `-jitcode` and for the machine's
own architecture without, and throws the second away: a `-jitheld` run's
time, instructions and allocations are not an ordinary run's.

Each compile's code is compared but for addresses -- the machine's, and
where a value lies on the engine's heap -- and the code's ids --
the runtime's numbers for its codes, in its call markers and where it
names itself to Go (`-jitcode`'s `Self`), which two runs that compiled
in other orders give apart -- with its marks, SSA listing, spills and
the descriptions of its calls and exits, and what arm64's backend makes
of each compile (on any machine, not run), whose call markers are
compared by the instruction they come after, the loads of addresses
before them being as long as the addresses need. The bytes past a code's
end, up to where the next may begin, `-jitcode` leaves out: nothing writes
them, and they are as the memory was.
Math.random is seeded anew for each run and a program's clock is the
machine's, so a program they steer -- Octane's Crypto and Typescript, the
micro-benchmarks -- needs `native -any`, which compares function by
function in no order, and a control of the base against itself. Both
runs given v8bench's `-randomseed N` with the same seed draw the same
numbers, so what Math.random steers compiles the same; the clock still
differs.

```sh
go build -tags quickjs_jit -o /tmp/base ./internal/cmd/v8bench    # at the base
go build -tags quickjs_jit -o /tmp/change ./internal/cmd/v8bench  # at the change
/tmp/base -jit -jitheld -jitcode /tmp/base.jsonl -bench awfy -dir /tmp/awfy -mode fixed -n 1
/tmp/change -jit -jitheld -jitcode /tmp/change.jsonl -bench awfy -dir /tmp/awfy -mode fixed -n 1
go run ./internal/cmd/compilediff native /tmp/base.jsonl /tmp/change.jsonl
```

The same code means the change alters nothing a program does with the
JIT. It says nothing of what the compile keeps alive, of the compile's
own time, or of compiling in the background. Nor does it say anything of
what the held clocks stop: no code is parked or taken back, none is let go
of for its age, and no look empties the caches of functions that idle. A
change to one of these can differ in none of a `-jitheld` run's compiles.
The poll of a loop's back edges (mir's `edgeSpare`) is not the one that
ships: it reads the count of back edges where that one reads the
processor's clock, and how often it calls Go goes by that count. A change
to the poll itself is compared without `-jitheld`, by what `-jitcode`
alone writes, and the calls of Go at polls that `-jitreport` counts are
not an ordinary run's.

## jitdiff

`go run ./internal/cmd/v8bench/jitdiff -base REV -tip REV -out DIR` runs
`-jitreport` over every suite -- the V8 suite, Octane, Are We Fast Yet,
the micro-benchmarks, ssr and Web Tooling (`-webtooling DIR`), each
benchmark in a process of its own -- at both revisions, and lists each
difference AGENTS.md ("Validation") says a JIT change accounts for; a
compile that crashed, at either revision, fails it, and so does a run that
failed, printed an error or answered wrong, and a table that compares no benchmark. The
flags fail nothing: each is for who reads the table to account for. Among
its flags are the frames calls of Go put off and then made for a read, the
native levels' and the built-ins', and the levels Go found, each grown
more than twofold: a frame read at every call makes them at every call,
which no compile or exit count shows. So are the calls of Go of a callee
the code had learned (`-jitreport`'s "had learned", and " it learned" after
the call's kind): one at every call is a site that misses what it was
compiled to call, whether or not the function has other calls of Go. A
deoptimization at a site past its
bound (`-jitreport`'s "past their bound") is flagged at the first the base
had not: it is code compiled again for nothing. The most memory held by code
the cache let go of while something ran in it is flagged where it grew more
than twofold ("let go of but in use"). A table gives, by suite,
the layouts the tip's code relied on for values inside their objects
(internal/jit/README.md, "Properties"), how many of them
broke, and the cases of properties compiled without a load of the values'
pointer.
Every run has the same seed for Math.random (v8bench's `-randomseed`), 1
unless `-randomseed N` names another or `-randomseed 0` none, and the table
names it, so a count that differs is the change's or the clock's.

### jitdiff -modes

A compile in the background builds from a snapshot of the function's
feedback, whose questions are asked before the build asks them. One asked
otherwise than the build does, or not at all, has the background inline
less than a compile on the spot does, with no wrong answer, no failure and,
on one mode's benchmarks, no difference between two builds.

```sh
go build -tags quickjs_jit -o tip.exe ./internal/cmd/v8bench
go run ./internal/cmd/v8bench/jitdiff -modes -tip tip.exe -out /tmp/jm
```

runs every suite twice on the one binary, its compiles made on the spot
(the table's base) and in the background (its tip), and lists beside
jitdiff's other flags:

- **refused in one mode only**: a reason calls were not inlined for that one
  mode alone has, with the functions. This is a fault, but where the last
  column says it is known: the walk that asks ahead has a budget of its own
  ("callee's feedback not made"), and a function that one mode alone
  compiled is refused calls in that one alone.
- **refused**: a reason both have, more than a fifth apart.
- **inlined, bytes of the last code**: a function both compiled, whose last
  code inlines more than a tenth more in one of them.
- **allocated**: the engine heap's collections, or what it took where
  nothing was collected, grown: objects an inlined callee need not make.
- **missed**: compiles that asked what their snapshot was not asked, made
  a second time on the runtime's goroutine, with each question and the
  function that was compiled.

The first table has the suites' sums. Which functions are compiled, and
when, goes with when the code of their callers is there, so read the sums of
"bytes inlined where both compiled" before those of all compiles.

How the background is scheduled decides what its counts serve, and the
table's head says which it was:

- `-stress background=1`, the default, is `QJS_JIT_STRESS=background=1`: each
  compile is installed at the check after the one that asked for it, so that
  two runs compile alike. It is for comparing the modes, not for amounts.
- `-stress none` leaves the workers their own time, as a program has it. Take
  amounts and rates -- compiles, snapshots, compiles made again -- from it.
- `QJS_JIT_STRESS=background` without a number is for neither: it installs a
  compile while it is being asked for, and a loop's is then asked for again at
  every check. Are We Fast Yet's Sieve makes 1,590 compiles so, and 7 with
  real workers and on the spot.

`-repeat` runs a benchmark twice in each mode and marks as noise what the two
runs show as well. The micro-benchmarks run until a time has passed, so what
they count goes with it.

`TestJITMicroSuiteInlinesTheSameInBackground` (internal/vm) is the small
form, which every run of the package's tests has: it builds each function of
the micro-benchmarks from its snapshot and from the live feedback, of one
state, and compares what is inlined, what is refused and why, and what was
asked. Unlike the whole runs, nothing is compiled at another time there, so
that any difference is a fault; what is known to differ it lists by name.
`QUICKJS_JIT_CORPUS=/tmp/octane` has it build Octane's functions instead.

No micro-benchmark calls two functions made by one, so
`TestJITBackgroundInlinesAsOnTheSpot` compares programs of its own that do,
in one table, `jitModePrograms`: forwarders of other counts of arguments,
accessors, methods, constructors, functions that captured other values. It
builds each program's caller from the snapshot and from the feedback, and
runs the program in both modes, comparing what they inlined, refused and
left native code for. A kind of callee that the JIT treats in its own way is
added to that table, and is compared in both modes with no more code.

## The calls without reflection: gocallgen

`go generate .` runs `internal/gocallgen`, which writes what its table `shapes` says of
the signatures of Go functions that are called without reflection:

- `gocall_calls.go`: a line for each signature, which calls a function of that type, and
  the table of those there are, which is asked as a function is made a script's;
- the list of them in embedding.md, by shapes, between the two lines that say so.

`TestGoCallsGenerated` holds both files to the table. A new signature is a change of
`shapes` alone, as long as its types have a place in gocall.go; each adds about 220 bytes
to a program. `TestGoCallsBothWays` takes signatures from the table too, one in three, and calls a
function of each without reflection and by it, which must come to the same.

## Package vm's generators

`go generate ./internal/vm` runs them in file-name order: snapgen
(`generate.go`), nativegen (`native_run.go`), baselinegen, regexpgen and
stringgen (`native_run.go`'s next three), then layoutpad
(`z_layoutpad.go`). AGENTS.md ("Generated files") says when to run them.

- **snapgen** (`internal/vm/internal/snapgen`) writes
  `jit_snapshot_gen.go`, the JIT's snapshot of a build's feedback: its
  answer to and its asker of each of `jitRegFeedback`'s methods, which it
  reads from the package's `jit.go` and `jit_*.go` files only.
- **nativegen** (`internal/vm/internal/nativegen`) writes the register
  interpreter's native handlers on each architecture with their plain
  table (`native_handlers_<arch>.s`), the typed code's table
  (`native_typed_<arch>.s`), and the feedback dispatcher's table and own
  handlers (`native_handlers_feedback_<arch>.s`, built with the JIT alone,
  sorted after the plain handlers so that a build with the JIT has the
  stubs before them where a build without does): machine code made with
  the JIT's assemblers (register-interpreter.md, "Native handlers"). It
  reads package vm's private layout -- the context, a frame, the Runtime
  fields and the constants the handlers use -- as plain numbers from
  `NativeLayout` (`native_layout.go`), which only its helper's build tag,
  `quickjs_nativelayout`, builds. It reads the layout of a build without
  tags and with `quickjs_jit`, one per variant, from the host's own
  build: any 64-bit host gives amd64's and arm64's layout, but only one
  whose build has the JIT gives the JIT's. On a host with no JIT (darwin
  amd64, say) `TestRegNativeGenerated` checks every file but the feedback
  dispatchers'. With them it writes `native_layoutcheck.go` and
  `native_layoutcheck_jit.go`, the offsets and sizes the handlers of a
  build without and with the JIT were made for: a binary built after a
  layout change but before the handlers were made again panics at its
  start ("native handlers generated for an older layout") rather than run
  handlers that read fields where they no longer are.
- **baselinegen** (`internal/vm/internal/baselinegen`) writes
  `baselineroutines/baseline_routines_{amd64,arm64}.{go,s}`, the baseline
  tier's routines built into the binary (V8's embedded builtins): machine
  code that `internal/jit/baseline`'s `BuildRoutines` lays from package
  vm's layout, read through its helper (`baselinegen/cmd/routines`, the
  `quickjs_nativelayout` tag), a file for each of the JIT's tag sets whose
  routines differ, one where they are the same. Any 64-bit host whose
  build has the JIT writes both architectures' files: the helper is built
  for the host with the other architecture's compiler by its tag
  (`quickjs_blgen_arm64` or `quickjs_blgen_amd64`; the compiler's files
  are `amd64*.go` and `arm64*.go`, the architecture first as nativegen's
  are, so that the tag, not the file name, picks them).
  `TestBaselineRoutinesLinked` fails where the binary's routines are not
  what its layout lays, and `TestBaselineRoutinesGenerated` (skipped under
  `-short`) while either architecture's files are out of date. The files
  hold a sum of the layout too (`baseline.Layout`'s `Sum`), addresses left
  out: a binary whose own is another panics at its start, as with handlers of
  an older layout.
- **regexpgen and stringgen** (`internal/vm/internal/regexpgen`,
  `stringgen`) write the JIT's routines of RegExp's built-ins -- exec and
  test, and String.prototype's replace, replaceAll, match, split and
  search of a RegExp (internal/jit/README.md, "Regular expressions") --
  and of strings ("The string routines"), in
  `regexproutines/regexp_routines_{amd64,arm64}.{go,s}` and
  `stringroutines/string_routines_*`: machine code laid from package vm's
  layout, read through their helpers (`regexpgen/cmd/layout`,
  `stringgen/cmd/layout`, the `quickjs_nativelayout` tag; `RegExpLayout`,
  `StringLayout`), a file of each of the JIT's tag sets whose routines
  differ. Any host whose build has the JIT writes both architectures'
  files; one without cannot build the helpers, so `go generate
  ./internal/vm` stops there, as at baselinegen.
  `TestRegExpRoutinesLinked` and `TestStringRoutinesLinked` fail where the
  binary's routines are not what its own layout lays, and
  `TestRegExpRoutinesGenerated` and `TestStringRoutinesGenerated` (skipped
  under `-short`) while a file is out of date. With them they write
  `native_layoutcheck_regexp.go`, `native_layoutcheck_string.go` and, for the
  one type whose fields are private to it, `internal/regexp`'s
  `native_layoutcheck.go`: checks at a binary's start, as nativegen's, made
  with it by `internal/vm/internal/layoutcheck`. A constant the routines were
  made with is not checked so, by any of them: the tests alone find that.
- **layoutpad** (`internal/cmd/layoutpad`) writes the layout lock's pads
  and the constants that size them for each configuration -- plain, with
  the JIT, with the WebAssembly engine and with both, on Windows and Linux
  amd64 -- from `layoutlock.txt`'s targets: in `internal/vm`,
  `*_layoutpad.go`, `layoutpad_*.go`, `native_a_layoutpad_*.s`,
  `native_ta_layoutpad_*.s` and `jit_l_layoutpad_*.s`; and
  `aa_layoutpad.go` and `layoutpad_*.go` in `internal/regexp`,
  `internal/bignum`, `internal/jit`, `internal/jsnum`, `internal/wtf8`,
  `internal/vm/baselineroutines`, `internal/vm/regexproutines` and
  `internal/vm/stringroutines`.
  optimizing.md ("The layout lock") describes it.

## The test harness

AGENTS.md ("Writing tests") gives the rules; this is the machinery they
use.

**The collector gate** (internal/vm's `collector_test.go`).
`holdCollector(t)` holds the collector off until the test's cleanups,
`defer holdCollectorNow(t)()` for a function's run, and
`paceCollector(t, 1)` runs it at a percent while nothing holds it. The gate
counts its holds: the first turns the collector off, the last gives it back
the percent the first found. (Tests that each saved and restored the
percent on their own could leave it off for every test after them.)
`nativeCounting`, `jitCollectorHeldForTest` and the tests that count
allocations or exits hold it. The process's memory limit still has a cycle
run, and a cycle just over may be noticed late: the runtimes of a test that
holds the collector notice none, and so make no major collection of their
own heap for one (`r.armGoGCCanary()` has a runtime notice them again, in a
test that forces cycles to see that). What a heap collects of its own accord
it still does, which is the same in two runs that allocate alike, but for
where the holes lie that a collection leaves: a word on the goroutine's stack
may keep an object by chance. `nativePair`, for runs compared marking and
not, therefore has their heaps allocate from empty blocks alone
(`SetFreshBlocks`), as a test does that counts how often native code calls Go
for room.

**Modes and switches.** `QJS_NONATIVE`, `QJS_NOTYPED`, `QJS_JIT_STRESS`,
`QJS_JIT_PADJCC` and the like are the process's defaults, read once, as the
package starts. go test does not see a variable read before its tests start,
and answers a run under such a switch from its cache with another run's
result: give the run `-count=1`. A runtime's modes and the JIT's switches are
fixed when it is made, from `vm.Config`'s unexported `test` (`testConfig`,
the JIT's `jitTestConfig`). In internal/vm's tests every runtime is made by
`newTestRuntime(t, cfg)`, which gives it what `cfg` says
(`cfg.withNative(on)`, `cfg.withTyped(on)`) over what the test has set for
the rest of it: `nativeForTest`, `typedForTest`, `nativeMarking` (whose
stores fill the registers the write barrier may lose with junk first),
`nativeCounting`, and `jitTestSwitch` for the JIT's -- `jitMarkingForTest`,
the clobber routines, the hooks (`goCallWork`, `ssaOptimized`,
`noInline`, `codeHook`, ...), mir's options and the cache's clocks. A
test's switches reach its runtimes and its subtests' and no other test's
(`TestTestSwitchesAreTheTests`); `jitTestSwitch` also changes the JIT of
the runtimes the test and its parents made before, and gives them back
what they had when the test ends. The WebAssembly engine's tests do the
same for an instance (`withNative`, `countNativeExits`) and a Code
(`testCode`, which every Code a test makes goes through, and
`codeSwitch`). Elsewhere a switch is an option of what the test makes:
mir's `CompileWith` and `CompileAMD64With`, a regexp's `compileOpts`,
`compiler.Options`' `TypedProto`, an arena's or an assembler's own fields.
Tools (internal/cmd) set the process's defaults for their runs
(`JITCodeHook`, `JITCompileRepeat`, `JITHoldClocks`, `mir.Timing`,
`jit.LayoutSeed`).

**Pools of veneers in short code.** `QJS_JIT_STRESS=pools=N` has arm64's
assembler take each branch to reach N bits less far than it does
(`mir.NarrowPools`; a runtime's own, `jitTestConfig`'s `narrowPools`), so
that pools of veneers come in code of any length, at any place they may:
with 8, about every 500 instructions, with 11 about every 60. amd64's code
has no pools and is the same.

**Filling in short code.** mir's `Options.Fill` (`jitTestConfig`'s `fill`)
lays code that nothing leads to, and that traps, after each block, exit and
cold path, each block then ending in a jump of its own, so that a function
of a few hundred statements has its jumps a megabyte apart, or fifteen; the
growing filling (`mir.FillGrowing`) puts them about a byte's displacement's
reach apart. `Code.Filled` says how far each jump of the finished code goes,
which a test holds to the distance it asked for (`TestJITLongCode`). What a
long function costs to compile is `TestJITCompileLinear`'s matter and
`TestJITCompileWork`'s.

**Code broken under its calls.** `QJS_JIT_STRESS=break=N` breaks compiled
code while levels of it wait for a call: at one in about N of the places
script may run above them (a poll, a call of Go, the rest of an operation
whose operand's method was called), the code of the innermost, of the next
or of all of them loses a dependency of the switch's own, by the way every
broken dependency takes. Each level must leave native code where its call
returns, and be answered for once. Every kind of place is counted apart, so
that a rare one is broken as often as a frequent one, and the turns come
from N and the runtime's own visits. It looks at the innermost 64 levels:
code of a level deeper than those is not broken while it waits there.
`mark=K` beside it has about one function in K come to Go at each of its
statements (regcomp's `StressMark`), for breaks under functions that would
never go to Go; the JIT compiles none of these, so that a test that reads
such a function's code fails. Two checks run with it, which panic where they
find something: that no broken code goes on past a call of its, and that an
answer Go left for an exit is taken by the frame that left there. What they
do not see only the program's answer shows, so compare that with a run
without the switch. An exit's kind left in a run's context is checked by the
walk check of internal/vm's tests alone: test262, Web Tooling and the suites
have their answers for it.

The report at the run's end -- internal/vm's tests', `-conformance.jit`'s
and v8bench's -- has the visits and breaks by place, the levels broken by
what they waited for and the entries of native code; internal/vm's has a line
a test (`break stress: TestName: E entries, V visits, B breaks`). A run that
broke nothing fails, but for one of a few tests (`-run`), and so does a test
of internal/vm whose runtimes entered no native code, unless
`testdata/break_no_native.txt` gives its reason, and one listed there that
entered some: the list only shrinks. A break changes how much is compiled
and how often native code calls Go: a test that counts those, or that asks
for code to be kept, fails under the switch and says nothing. Run a lane at
several N, with and without marks: what is broken depends on where the
breaks fall.

`break=never` makes the visits and the checks and breaks nothing: the lane to
compare one with breaks to, as the polls and the marks change counts by
themselves. `polls=own` beside either leaves the polls their ordinary pace,
where the switch makes one every 31 back edges: a test that fails at
`break=never` for that is compared so.

What a failure prints repeats it with the collector off (`GOGC=off`, under a
memory limit), since what a runtime visits also depends on when the collector
runs; where the fault needs a collection, `gc=M` runs one at every Mth visit.

A `quickjs_verify` build runs register code on the Go table, where its
checks of shapes are; with `QJS_NONATIVE=0` it runs the native handlers.

**Tests of many cases.** `QUICKJS_JIT_FULL=1` runs every case of the JIT's
largest tests in every mode, which otherwise run each case in some
(`jitFullTests`; `TestJITBreakingUses`, `TestJITCallStateLive`,
`TestJITConversionsBreakCode`, `TestJITFunctionsInScopes`,
`TestJITLazyAnswersOfCalls`).

**Heavy tests.** No memory-heavy test (`heavy`) runs while a collector
hold lasts, nor does one begin while a heavy test runs. How many heavy
tests run at once, and the package's memory limit, come from the machine:
one heavy test for two CPUs, no more than its available memory holds, and
the limit within three quarters of that memory (`heavySlotsFor`,
`heavyMemoryLimitFor`; `QUICKJS_VM_HEAVY` sets the count and
`QUICKJS_VM_MEMORY` the memory, to see a smaller machine's sizes). The
testing package keeps a finished parallel test and its cleanups until the
package's tests end, so every runtime they close stays, less what
`ReleaseClosed` lets go of.

**The JIT's clocks.** The JIT's time-based flush lets code go after about
a second of program time without use, which a slow build (checkptr, qemu)
reaches, so the vm tests hold every runtime's JIT clocks by default, each
its own (`jit_clocks_test.go`). A test about aging or flushing sets its
runtimes' clocks itself (`jitTestSwitch`'s `epochNow`, `flushNow`) or
lets a runtime's run (`jitRunClocksForTest`). `QUICKJS_TEST_FAST_CLOCKS=1`
runs the clocks it lets run fast.

**The idle collection's clock.** A runtime that no call is in is collected some seconds
later, on another goroutine
([engine-heap-design.md](engine-heap-design.md#what-a-heap-keeps-when-nobody-calls-it)). A
test that collects by the heap, or reads its figures, makes no call for that, and would do
so at the same time. So the vm tests' runtimes are never looked at (`newTestRuntime`), and
the other packages' tests take the heap from `apitest.Heap`, which stops the looks. A test
about them gives its runtime a clock (`Runtime.IdleClock`): one it moves by hand, or an
eager one, which has the runtime collected without a pause.

### Running them as CI does: testslow

CI runs internal/vm's tests through `internal/cmd/testslow`, which builds
the test binary once and runs its tests in several processes:

```sh
go run ./internal/cmd/testslow -each -procs -1 -memory 14 -times .github/vm-stress-times.txt -- \
  go test -json -tags quickjs_jit -count=1 ./internal/vm
```

Most of these tests are serial, for something that is the process's: the
collector's percent, a hook, a count. In one process they leave most of a
machine's CPUs idle; in processes of their own they run at once. A test
that takes long has a line in `.github/vm-stress-times.txt`, its seconds,
which gives it a process, begun early; the tests without one run a few to a
process, spread over the run. Two kinds of tests must have one,
with a third word: `alone`, for a test that reads time against a deadline
or sets `GOMAXPROCS` (`TestClockTestsRunAlone` finds one that is missing),
and `big`, for one of gigabytes: it has half of `-memory`, where another's
smaller share would start the collector though the test holds it off. A
process that fails is followed by the command that repeats it. The jobs with
a mark in steps held open have a second file after a comma,
`.github/vm-held-times.txt`, of the CPU seconds the tests take there, and those
where what died is left as it was have `.github/vm-left-times.txt`; the root
package's tests, which the first of the held jobs runs too, have one of their own,
`.github/root-held-times.txt`. The package comment has the rest.

`-together` has the tests that call `t.Parallel` in one process, as many at
once as `go test` runs, and gives every process all the CPUs. CI runs the
tests that compile in the background so on amd64 Linux: code runs there
beside other runtimes, compiles and the collector on every CPU, as in one
process.

`-without source,own` leaves out the tests a run's switches change nothing
in, which another run has: those of the kind `source`, of the source and the
toolchain, and those whose line ends in `own`, whose runtimes each set their
own stress and warm-up. Under `QJS_JIT_STRESS` a test called `own` fails if
one of its runtimes still has a part of that stress; another in
`internal/cmd/testslow` holds that CI's native execution lane runs each.

`-budget S` keeps the tests from growing unseen: a run that passed fails
where a test took over three times its seconds in the file and 15 more, one
that is not in the file over 30, or all of them together over S seconds of
CPU, each limit in the file's seconds, whatever the machine. A test that is not
in the file ran beside others in one process, where only the clock is its own:
one that took over 24 seconds by it is run once more by itself and judged by the
CPU that takes, and the run says so of one that comes near its 30. It names the
tests. Have the test find what it finds in less or, where the time is worth
it, write its new seconds on its line in the file, a line for a new test, or
raise the lane's budget in `.github/workflows/ci.yml`, and say why in the
commit. Give a test that comes to take much less its new seconds too: the tests
with a line say how many of its own the machine takes for one of the file's, so
that a line left as it was makes the whole run look longer.

With `TESTSLOW_EVENTS` set to a directory it writes there, a file a run,
which tests ran and which skipped, and what those said. CI's jobs that run
package vm do so, and its last job gives the files to
`internal/cmd/skipsall`, which fails for a test that skips in every one of
them: one that no job runs any more and no job fails for. A test that skips
everywhere by design is named, with why, in
`internal/cmd/skipsall/reviewed.txt`.

### The variables tests read

A test that needs what the repository does not hold, or that takes too long
for every run, reads a variable, and without it is skipped or runs a part
of its cases: a passing suite does not say so. Every variable a test reads
is listed here (`TestEnvironmentVariablesAreListed`).

**Programs from outside.** CI sets none of these but `WASM_SPEC_DIR` and
`WASM_THREADS_DIR`, so an integration runs them by hand, with
`-tags quickjs_jit`.

| Variable | What it names | Tests |
|---|---|---|
| `QUICKJS_JIT_CORPUS` | Octane's files (`v8bench -bench octane -fetch`) | internal/vm: `TestJITRegCompileCorpus`; with Octane's functions beside their own programs', `TestJITTwoRuntimesCompileAlike`, `TestJITSnapshotWalkMissesNothing`, `TestJITSnapshotAnswersAsAsked`, `TestJITLowerRegAnInstructionAPC`, `TestJITSnapshotCalleeWalk`, `TestJITSnapshotBuildsTheSame`, `TestJITSnapshotDerivesFromItsCopy`, `TestJITSnapshotOfNoProgram`; `TestJITPeelsWhereAGuardLeavesInCorpora/octane` |
| `QUICKJS_JIT_CORPUS_WEBTOOLING` | the directory of Web Tooling's `cli.js` ([Building Web Tooling](#building-web-tooling)) | internal/vm: `TestJITPeelsWhereAGuardLeavesInCorpora`'s tools, `TestJITWebToolingChecks` |
| `QUICKJS_JIT_V8_DIR` | the V8 suite's files | internal/vm: `TestJITCryptoCorpus` |
| `QUICKJS_PARK_PLAN_DIRS` | directories of Octane's and the V8 suite's files | internal/vm: `TestJITParkPlanMatchesWalk` over their benchmarks |
| `QUICKJS_OCTANE_DIR` | Octane's files | internal/compiler/asmjs: `TestValidateZlib`; internal/compiler: `TestAsmTypedZlib` |
| `QUICKJS_SCAN_CORPUS` | directories of scripts | internal/compiler: `TestScanFunctionMatchesTheWalks` over them |
| `QUICKJS_JIT_LIVE_CORPUS` | directories of scripts | internal/jit/compile: `TestLiveRegsMatchesDense` over them |
| `V8BENCH_SSR_DIR` | React's builds (`v8bench -bench ssr -fetch`) | internal/v8bench: `TestSSRReact` |
| `V8BENCH_WEBTOOLING_DIR` | the directory of Web Tooling's `cli.js` | internal/v8bench: `TestWebtoolingRuns` |
| `WASM_SPEC_DIR`, `WASM_THREADS_DIR` | the WebAssembly spec and its threads proposal | the spec's tests under wasm (docs/wasm.md) |
| `WASI_TESTSUITE_DIR` | wasi-testsuite's `tests` | wasm/wasi: `TestWASITestsuite` |

```sh
O=/tmp/octane V=/tmp/v8-v7 S=/tmp/ssr W=/tmp/webtooling
QUICKJS_JIT_CORPUS=$O QUICKJS_JIT_CORPUS_WEBTOOLING=$W QUICKJS_JIT_V8_DIR=$V QUICKJS_PARK_PLAN_DIRS=$O:$V \
  go test -tags quickjs_jit ./internal/vm -count=1 -timeout 60m -v \
  -run 'Corpus|Corpora|TwoRuntimesCompileAlike|JITSnapshot|LowerRegAnInstructionAPC|ParkPlanMatchesWalk|WebToolingChecks'
QUICKJS_OCTANE_DIR=$O QUICKJS_SCAN_CORPUS=$O:$V:$S:$W QUICKJS_JIT_LIVE_CORPUS=$O:$V:$S:$W \
  go test -tags quickjs_jit ./internal/compiler/... ./internal/jit/compile -count=1 -timeout 30m -v \
  -run 'Zlib|ScanFunctionMatchesTheWalks|LiveRegsMatchesDense'
V8BENCH_SSR_DIR=$S V8BENCH_WEBTOOLING_DIR=$W go test -tags quickjs_jit ./internal/v8bench -count=1 -timeout 30m -v \
  -run 'SSRReact|WebtoolingRuns'
```

**Node beside the engine.** `QUICKJS_COMPARE_NODE_TEMPORAL=1` turns on
`TestTemporalMatchesNodeAcrossLocalesAndTimeZones` (AGENTS.md, "Intl, dates
and test262"), whose locales, zones and shards
`QUICKJS_NODE_TEMPORAL_LOCALES`, `QUICKJS_NODE_TEMPORAL_ZONES` and
`QUICKJS_NODE_TEMPORAL_PARALLEL` set and whose Node `NODE_BINARY` names;
`QUICKJS_COMPARE_NODE_WASM=1` turns on the WebAssembly engine's comparisons
(docs/wasm.md), `QUICKJS_WASM_MUTATIONS` and `QUICKJS_WASM_SEED` the
modules changed at random among them. CI runs neither: they run for a
change to what they compare, and before a release.

**More cases and more checks.** `QUICKJS_JIT_FULL=1` runs every case of the
JIT's largest tests in every mode (above). `QJS_TEST_VIEWCHECKS=1`,
`QJS_TEST_BROKENCHECKS=1` and `QJS_TEST_WORDCHECKS=1` have internal/vm's
tests check the walk against the contexts and, at each turn's end, that
nothing lies on the stack past the high water, code against what it depends
on after each call, and the cached codes' entry words at every look and
what every parking cleared, not one parking in 16 past the first ones: CI's
JIT stress jobs set the first two, on Linux all three.
`QUICKJS_OPERATOR_SWEEP=1` has `TestJITOperatorSweep` run every operator
in every place, warmed with every kind of value, where it otherwise takes
one form in four of each place, warmed with one kind: some minutes of all
CPUs, by hand, for a change to how the JIT compiles or leaves an operator;
no CI job sets it.
`QUICKJS_TEST_FAST_CLOCKS=1` runs fast the clocks a test lets run.
`QUICKJS_ROOTCHECK` says which builds rootcheck's tests read ([rootcheck](#rootcheck)).
`QJS_ESCAPE_FIRST` and `QJS_ESCAPE_PROGRAMS` choose the programs of
`TestJITEscapeRandom` and of the other tests that generate theirs from a
seed, `QJS_STRFUZZ` the random string programs'.
`QUICKJS_CURSORMIX=FROM:COUNT` has `TestCursorMix` and `TestJITCursorMix`
run the programs of COUNT seeds from FROM on, where they otherwise take a
few from 1: a thousand take some minutes, by hand, for a change to what a
loop's or a pattern's cursor holds or to when it is given back.
`QUICKJS_GIVE_ROUNDS=N` has `TestGivenBackWhole` and `TestReadsBesideLooks`
go on N times as long, by hand, for a change to how the runtime is taken or
given back; no CI job sets it.

**The process's modes, which tests ask about.** `QJS_JIT_STRESS`
(above); `WASM_JIT`, how the WebAssembly engine compiles
(docs/wasm.md); `QUICKJS_REQUIRE_JIT=1` fails where the JIT does not
run -- the platform has no backend, or a runtime made with it has none,
which the tests of internal/vm, the root package and conformance ask at
their end --, and
`QUICKJS_EXPECT_JIT_DENIED=1` where the system lets it;
`QUICKJS_VM_HEAVY` and `QUICKJS_VM_MEMORY` size the heavy tests.
`QUICKJS_VM_DEADNAMES=1` looks through every runtime of internal/vm's tests
whose heap poisons (as every stress has it do) as its test ends, for words
in Go's memory that name what a major collection has freed (`deadNames`);
`TestNoDeadNames` does so always.
`QJS_GC_STRESS=major` or `minor` has the engine's heap collect at each call and back
edge, and in a long run at ever fewer: past 500 collections of one runtime's heap at
every second, past 1,000 at every fourth, and so on (docs/writing-vm-code.md). With
`,every=1` it stays at each. So a run of a long test with the first says little of what
comes late in it. A test that needs a collection at one place makes it there and counts
it: a function of the host's that the script calls has the heap collect (`CollectMinor`,
`CollectMajor`; `TestDecodeOfAListThatItsScriptChanges`). Under the variable the root
package's and internal/vm's tests judge every answer, but only log their checks of
how much work a run did, allocated or took in time (`countErrorf`). A test of much
at once makes less there, or has every n-th safepoint collect and no more
(internal/apitest's `Fewer` and `CollectSeldom`, internal/vm's `collectSeldom`),
since each collection reads all that is alive. CI's
"Marks held open" jobs set `minor`, with `QJS_GC_STEPS=every=N,objects=K,hold=M`,
which has major collections mark in steps and holds each mark open, and those of
the small nursery, in place of `minor`, `,nursery=64` after these: a collection
for each 64 KB a script allocates. The interpreter's runs the packages around the
engine so as well,
with `-tags quickjs_wasm`: the root package, stdlib, wasmjs, the inspector and
`qjs`, whose Go code holds references in variables where it calls into the
engine. It runs them once more with every runtime collected each few
milliseconds that its host is away (docs/writing-vm-code.md). It and one of the JIT's
also run a list of short tests with `minor,every=1` (`.github/every-safepoint-tests.txt`:
a package, a test and what it is there for; a test that is renamed is renamed there,
`TestEverySafepointTestsAreThere`). Without the variable
large heaps mark so at their own pace, and with 0 every heap marks at a stroke
(docs/engine-heap-design.md, "Marking in steps"). The "What died left as it was" jobs
set `minor` with `QJS_HEAP_POISON=0`: the heap overwrites nothing that died, as
internal/vm's tests have it do otherwise, and looks up each reference it visits. With
`QJS_HEAP_POISON=1`, by
which the heap overwrites what died, one of the root package's leaves out a
figure of memory: such a heap lists its objects, in Go's.
`QJS_HEAP_FENCES=1` has the heap make what it frees -- blocks and large objects'
memory -- unreadable, and keep it out of use until 64 MB of it wait, so that a
reference used after its object died stops the process there, on 64 bits too, where
memory given back reads as zeros. The process stops at the instruction that reads,
not where the reference should have been dropped or kept. What died beside something
alive stays readable: the fences miss a use of it, which the poison or
`QJS_HEAP_POISON=0`'s lookups may find. It goes with the poison and without;
without, nothing is overwritten, under stress either, and the collector runs the
ways it has in production. A test that names its heap's checks has fences too, and
`TestFencesStopADeadReference` fails in a run that would not stop a read of what
died, and CI runs it in one of the "What died left as it was" jobs. A fault in a
collection says when and by whom the memory was freed. For one elsewhere, native
code included, `QJS_HEAP_FENCELOG=FILE` has internal/vm's tests write each
part's history to FILE.PID, a line of 512 bytes with its addresses. The
tests of internal/heap take `QJS_HEAP_FENCES` too, and CI's portability job runs
them so; those of how much memory a heap keeps or gives back skip then, each with
its reason. No more than 16,384 parts wait in a process, by the number of mappings a
system allows; a run that left more than a tenth of what it freed readable ends with
an error that says so, whatever its tests found.
`QJS_GC_VERIFY_MINOR=1` marks all there is after a minor collection to check
it: two of internal/vm's tests, which count what a collection looks at, stand
aside then.
`QJS_TEST_CAGEBASE=1` has internal/vm's tests, in a build with the JIT on
amd64, ask at each dispatch of a native handler whether the register pinned to
the base of the engine's heap holds it, and stop the process where it does not
(docs/register-interpreter.md).
`QJS_TEST_CHECKRUNS=1` has the test programs of the root package,
internal/vm, conformance and wasm/wasmjs print as they end what they are
built of ("test program: ...": the commit, where the build sets
internal/lanetest's `Commit` with `-ldflags -X`, Go, the platform, the tags,
whether the JIT is built in and the stack scanned) and how often each of the
heap's checks ran ("checks ran: ..."): forced collections of each kind, the
poison, the minor collections' verifier and the rest, and how many pieces of
native code were placed. A run made for a check, or for the JIT, is judged
only where its count is not 0. It is set by hand, beside the variables that
turn the checks on.
`QJS_TEST_VERDICTS=FILE` has each of them add a line to FILE as it ends, those
that a test starts too: how often the heap looked for stores that no barrier
told of (docs/writing-vm-code.md), and how many it found. A program that found
one ends with code 66, whatever its tests made of it, with the variable or
without. A lane goes by the lines, and a program without one judges nothing.
It is set by hand. `QUICKJS_TEST_IDLE_PROCESS` makes the children of
internal/gopace's `TestIdleProcessGivesBack`, and `QUICKJS_TEST_GO_CYCLES` those of
`TestGoCyclesForWhatDied`, and says how many runtimes each has and how long they work.
`QUICKJS_TEST_HOST_VALUES` makes the children of the root package's
`TestHostsValuesHaveALimit`, and says how each is given its values.
`QUICKJS_TEST_GO_TOLD=1` makes the child of `TestGoIsToldWhatDied`, which has a
collector of its own.
`QUICKJS_TEST_REST_OVER` makes the children of `TestRestOverTheLimit`, and says how many
runtimes each has at rest; `QUICKJS_TEST_FINALIZER_BLOCKS=1` makes the child of
`TestFinalizerThatBlocks`, in which no finalizer runs after the first.
`QUICKJS_TEST_EVALUATED_TREES=1` makes the child of
`TestEvaluatedTreesAreCounted`, in which Go's collector does not run.
`QJS_TEST_NATIVEFAULT` makes those of internal/jit's `TestFaultInNativeCode`, and says
at which address, or how, each has native code fault; `QJS_TEST_NATIVEFAULT_AMX=1` has it, and
every other test that faults on purpose (internal/amxtest's `Skip`), skip as where Windows has
enabled a CPU's AMX.
`QUICKJS_FRESH_PAGES=1` makes the child of its `TestFreshPages`, a process in which no
other test has placed code; that test sets it.
`QUICKJS_TEST_BUBBLE=1` makes those of internal/vm's `TestFirstRuntimeInABubble`, whose
first runtime is made in a synctest bubble; that test sets it.
`QUICKJS_TEST_LOST_STORE=1` makes the child of
`TestLostStoreCannotBeHidden`, which loses one; that test sets it.
`QUICKJS_TEST_BYTES` makes the children of wasm/wasmjs's `TestBytesOfAMemory`, and says which
kind of buffer or view each reads; that test sets it.
`QJS_TEST_SEED=N` gives internal/heap's `TestStackScanRandom` the seed that a
failure named; without it each run takes one of the clock. It is set by hand.

**Measuring, by hand.** Of internal/vm: `QUICKJS_JIT_CORPUS_SUITES`,
`QUICKJS_JIT_CORPUS_RUNS`, `QUICKJS_JIT_CORPUS_OUT` and
`QUICKJS_JIT_CORPUS_WANT` (`TestJITRegCompileCorpus`'s benchmarks, runs and
files of hashes), `QUICKJS_JIT_PEEL_HOT`, `QUICKJS_BLDIFF_LIST`,
`QUICKJS_LAYOUTS`, `KEYED_STORE_DUMP`, and the operation mixes'
`QJS_NATIVE_MIX`, `QJS_NATIVE_FILES` and `QJS_NATIVE_EXPR`; of
internal/jit, `QUICKJS_STOREREF_RAW`. Of the WebAssembly engine:
`WASM_COMPILE_COST`, `WASM_COMPILE_N` and `WASM_COMPILE_HASHES`;
`WASM_OPT_CORPUS`, `WASM_OPT_REPS`, `WASM_OPT_ONLY`, `WASM_OPT_HASHES` and
`WASM_OPT_BASE`; `WASM_FIRSTRUN`, `WASM_FIRSTRUN_ARGS` and
`WASM_FIRSTRUN_ENGINE`; `QUICKJS_WASM_STREAM_TIMING`; and `WASM_SPEC_ONLY`,
the spec scripts to run.

**Writing a test's record anew.** `QUICKJS_JIT_WORK`,
`QUICKJS_JIT_PEEL_RESIDUE` and `WASM_REG_GOLDEN`, each `update`;
`QUICKJS_WASM_UPDATE_GOLDEN=1` and `QUICKJS_ESM_UPDATE=1`; and
`QJS_REGFORMS_RECORD`, the file to write.

**Set by a test for its own children.** `CPUSET_PINNED_CHILD`,
`GO_QUICKJS_HEARTBEAT`, `MATRIX_FAKE_RUNNER`, `QJS_TEST_CACHE_NUM_CHILD`,
`QJS_TEST_CACHE_NUM_NATIVE`, `QJS_TEST_DROPPED_CHILD`,
`QJS_TEST_GENLEVEL_CHILD`, `QJS_TEST_KEPT_ARGS_CHILD`,
`QJS_TEST_NATIVE_CLOBBER_CHILD`, `QJS_TEST_REHOME_CLOBBER_CHILD`,
`QJS_TEST_SMALL_STACK_CHILD`,
`QUICKJS_STOREREF_CHILD`, `QUICKJS_TEST_RELEASED_STACK`,
`QUICKJS_TEST_STRING_LENGTH`, `QUICKJS_TEST_UNWOUND_RELEASE`,
`QUICKJS_TRY_CHILD`,
`QUICKJS_WASM_COST_SIZE` and `QUICKJS_WASM_GCCHECK_CHILD`.

### Tests that skip everywhere: skipsall

A test that skips in every lane passes every lane, so that a case it no
longer meets goes unseen. `go run ./internal/cmd/skipsall LANE.json...`
reads a round's lanes' `go test -json` output, a file a lane (a lane's -v
output becomes that by `go tool test2json < lane.log > lane.json`), and
prints the tests and subtests that skipped in every lane that ran them,
each with the lanes and the first skip message. It exits 1 for one that
`internal/cmd/skipsall/reviewed.txt` does not name: that list holds the
tests that skip wherever they run by design -- a tool or a measurement a
variable or a flag asks for, a case a build cannot have -- a line each,
the name and why, and it only shrinks; an entry that ran in some lane is
printed as stale. The round's report runs it over every lane, which logs
its tests one by one; a file in which no test ran -- a lane that prints a
package's result alone, -v output not made -json -- is refused (exit 2).
With `-package PATH` the report is of that package's tests, and a file in
which only others' ran is passed over and named; where every file is, it is
refused too. The report's head says how many tests each lane ran, and names those that
began and never ended, a lane cut short, which count as run in no lane. A
test is known by its name: test2json gives no package.

## faultcheck

`go run ./internal/cmd/faultcheck` (from the repository root, on Linux or
another Unix; `-p N` on a busy machine, packages as arguments, `./...` by
default) runs the module's tests three times -- no tags, `quickjs_jit`, and
`quickjs_jit quickjs_wasm` (`-sets`) -- with a runtime that reports every
hardware fault it turns into a panic, and exits 1 if there was one. Such a
fault, recovered by the code's own recover or by `fmt`'s (which prints
`<nil>` for a nil pointer's `String`), corrupts memory on Windows where the
stack is short and the CPU has AMX (golang/go#81238), and no test fails for
it on Linux. It is run on a Linux machine before each push that adds or changes
tests or a `recover`. The runs have `QJS_TEST_NATIVEFAULT_AMX=1`, with which a
test that faults on purpose skips (internal/amxtest's `Skip`, which each such
test calls), so that what is listed is a fault nobody meant.

It gives the toolchain's `runtime/signal_unix.go`, through `-overlay`, a
report at the top of `sigpanic` (the patch is `main.go`'s `patchReport`): a
line, the faulting goroutine's traceback and the room it had below its
stack pointer. It lists the faults by package, test and faulting line, with
the least room met and one traceback, and exits 2 where a package did not
build or this Go's `sigpanic` no longer has the line the patch goes after, and
where it cannot know: no package of a run passed, `go test` was stopped, or
`-sets` has a tag that no file of the module asks for, which `go test` would
run without. A failed test is listed and not counted; the other gates fail it. `-log
FILE` keeps the runs' `go test -json` output. The patched runtime is a build
of its own, so the standard library is compiled again the first time.
