# Benchmarks

Every figure below was measured at `d735c460`, after v0.45.2, on an
AMD Ryzen 5 3600 under Windows with Go 1.27.3, on 2026-11-29: the bundle
timings, the V8 comparison with goja, and the comparison with C QuickJS,
under [Compared with C QuickJS](#compared-with-c-quickjs), on the register
interpreter and the JIT that compiles its register code. Where a section
quotes an earlier figure, it names the revision it was measured at.

## Loading large bundles

The optional open-source corpus uses two unmodified MIT-licensed upstream
builds: [Three.js r160][three-bundle] (1,315,993 bytes, [license][three-license])
and [Babel standalone 7.26.10][babel-bundle] (3,014,882 bytes,
[license][babel-license]). Three.js exercises a large unminified library;
Babel adds a larger minified bundle with many nested functions. The
tests pin each file's SHA-256 and run without a network connection. Download
the corpus once, outside the checkout, as with the V8 suites:

```sh
go run ./internal/cmd/bundlefetch -dir /tmp/quickjs-bundles
export QUICKJS_BUNDLE_DIR=/tmp/quickjs-bundles

go test . -run '^TestOpenSourceBundles$' -count=1
GOMAXPROCS=1 go test ./internal/compiler -run '^$' \
  -bench '^BenchmarkCompileBundle$' -benchmem
```

`BenchmarkCompileBundle` parses once outside the measured interval and
compiles the AST anew each iteration, reporting compiler allocations.
`BenchmarkLoadBundle` measures parsing, compilation and execution in a new
runtime each iteration. Runtime construction, file reads, host setup and
checks are outside its interval. Both bundles run as classic scripts, as
`Runtime.EvalFile` does; the host supplies a console stub. The checks exercise
Three.js vector operations and use Babel to transform an arrow function,
with exact expected results. Without `QUICKJS_BUNDLE_DIR` the optional tests
and benchmarks skip; with it, missing files or checksum mismatches fail.

For first-use latency, build once and run one operation in each fresh
process, alternating the two builds being compared:

```sh
CGO_ENABLED=0 go test -c -pgo=off -trimpath -o /tmp/quickjs-load.test .
TZ=UTC GOMAXPROCS=1 /usr/bin/time -l /tmp/quickjs-load.test \
  -test.run '^$' -test.bench '^BenchmarkLoadBundle/Three$' \
  -test.benchtime=1x -test.benchmem
```

Choose `Babel` separately so that each fresh process loads just one bundle.
On macOS, `time -l` reports peak process RSS; Linux's equivalent is `time -v`.
Windows has neither: there the peak is the process's peak working set,
`PeakWorkingSetSize` of `GetProcessMemoryInfo`, read from the process's
handle once it has exited.

On an AMD Ryzen 5 3600, windows/amd64, Go 1.27.3, `GOMAXPROCS=1`,
`TZ=UTC`, with `CGO_ENABLED=0 -pgo=off -trimpath` and JIT disabled,
go-quickjs `d735c460` gives these per-metric medians, measured on
2026-11-29. Compiler figures use five fresh processes, each running both
bundles with 500 ms per benchmark. Load figures use twenty fresh processes
per bundle, one load per process. One process runs at a time, with
30-second pauses between the five compiler rounds and between the twenty
load rounds. Each load round runs both bundles in separate processes,
alternating their order. No builds or tests ran beside them; a per-process
CPU log ran throughout; another process took more than half a CPU in the
ten seconds around the sixteenth load round, which was run again. All
other samples are included, including the first. The previous figures, at
`f596215b` on the same machine, were 20.81 and 54.90 ms to compile, 64.47
and 405.68 ms to load first, 5.04 and 13.28 compiler MB/op, 19.24 and
86.31 load MB/op and 36.50 and 103.90 MiB at the peak.

| Bundle | Compile | First load |
|---|---:|---:|
| Three.js | 21.10 ms | 62.43 ms |
| Babel | 53.26 ms | 399.73 ms |

The first-load interval includes parsing, compilation and execution. It
excludes runtime construction, source reads, host setup and the functional
checks. The compiler-only interval starts after parsing and measures
compilation of the existing AST; it does not include work deferred to
executing the bundle.

Memory figures for the same runs are below. Allocations are total bytes
allocated per operation, in decimal MB. Peak load RSS is the whole test
process's peak working set, including its untimed setup and functional
checks, in MiB. Each metric is the median of its own samples:

| Bundle | Compiler MB/op | Load MB/op | Peak load RSS MiB |
|---|---:|---:|---:|
| Three.js | 5.04 | 19.24 | 36.79 |
| Babel | 13.27 | 86.19 | 103.94 |

The `qjs` binary built without the JIT, using `CGO_ENABLED=0 go build
-pgo=off -trimpath ./cmd/qjs`, is 44,955,648 bytes for windows/amd64. The
load test binary is 43,866,112 bytes, and the compiler test binary is
10,226,176 bytes. The
bundle sizes and SHA-256 checks are the pinned upstream files above.

[three-bundle]: https://unpkg.com/three@0.160.0/build/three.js
[three-license]: https://github.com/mrdoob/three.js/blob/r160/LICENSE
[babel-bundle]: https://unpkg.com/@babel/standalone@7.26.10/babel.min.js
[babel-license]: https://github.com/babel/babel/blob/v7.26.10/LICENSE

## V8 version 7 benchmark suite

`go run ./internal/cmd/v8bench -dir /tmp/v8-v7 -fetch -mode score` runs the
suite on go-quickjs; see that command for its other modes. Run from
`internal/cmd/v8bench/goja`, `go run . -dir /tmp/v8-v7 -mode score` runs it
the same way on goja. That runner is a Go module of its own, so go-quickjs
does not depend on goja. `go run ./internal/cmd/v8bench/external -engine qjs
-cmd /path/to/qjs -dir /tmp/v8-v7 -mode score` runs it on QuickJS itself, or
with `-engine node` on Node. `-arg` passes the program an argument, once for
each: `-engine node -arg --jitless` runs Node without its JIT compilers.

For a comparison with another pure-Go JavaScript engine, the Mozilla
[AreWeFastYet V8 version 7 suite][v8-v7] was run against go-quickjs and
[goja]. All three go-quickjs columns use revision `d735c460`, measured alongside
goja on 2026-11-29. Each column is the median of three fresh-process runs
on an AMD Ryzen 5 3600 under Windows with Go 1.27.3, with 30 seconds
between runs. One engine ran at a time, on every CPU, with the order
rotated each round. Each runner was built with DYNAMICBASE cleared, so
that Windows loads it at its image base, and each process ran from a
fresh copy of it, as under [Compared with C
QuickJS](#compared-with-c-quickjs). JIT off was built without the
`quickjs_jit` tag. JIT on compiles
synchronously; JIT background enables the JIT and compiles in the background
with `-jit -jitbackground`. The runners keep these meanings now that `WithJIT`
and `qjs --jit` compile in the background by default where GOMAXPROCS is more
than 1: `-jit` alone compiles on the spot (`WithJITBackground(false)`), and
`-jitbackground` in the background whatever GOMAXPROCS is. Both use the same binary built with
`-tags quickjs_jit` and the runner's 32 MiB JIT budget rather than the
runtime's default, 64 MiB. This revision uses the register interpreter and
register JIT by default.
Higher suite scores are better; the relative columns divide each
go-quickjs score by goja's.

| Workload | go-quickjs JIT off | go-quickjs JIT on | go-quickjs JIT background | goja | JIT off / goja | JIT on / goja | JIT background / goja |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 1,423 | 6,817 | 6,866 | 181 | 7.86x | 37.66x | 37.93x |
| DeltaBlue | 1,528 | 10,416 | 10,414 | 225 | 6.79x | 46.29x | 46.28x |
| Crypto | 2,390 | 9,937 | 9,912 | 111 | 21.53x | 89.52x | 89.30x |
| RayTrace | 3,976 | 14,653 | 14,092 | 274 | 14.51x | 53.48x | 51.43x |
| EarleyBoyer | 4,412 | 9,223 | 9,314 | 467 | 9.45x | 19.75x | 19.94x |
| RegExp | 2,841 | 3,818 | 4,095 | 218 | 13.03x | 17.51x | 18.78x |
| Splay | 6,764 | 9,469 | 9,323 | 971 | 6.97x | 9.75x | 9.60x |
| NavierStokes | 4,942 | 19,120 | 19,029 | 181 | 27.30x | 105.64x | 105.13x |
| **Composite score** | **3,109** | **9,451** | **9,577** | **261** | **11.91x** | **36.21x** | **36.69x** |

The runner's timed suite interval includes runtime construction, parsing,
compilation, the suite's warmups and its measured iterations, but excludes
reading the source files and the final forced garbage collection. CPU time
includes work on other threads, including the collector. These are the
go-quickjs and goja runs:

| Metric | go-quickjs JIT off | go-quickjs JIT on | go-quickjs JIT background | goja | JIT off relative to goja |
|---|---:|---:|---:|---:|---:|
| Suite wall time | 22.42 s | 20.24 s | 20.23 s | 121.68 s | 5.43x faster |
| Suite CPU time | 27.25 s | 28.65 s | 29.02 s | 162.45 s | 83.2% less |
| Total allocation | 3.71 GiB | 7.66 GiB | 7.71 GiB | 26.41 GiB | 85.9% less |

Score mode does different amounts of work as throughput changes, so the CPU
and allocation totals are not equal-work efficiency measurements. The
composite is the median of the three printed composite scores, not a
composite calculated from the workload medians.

The suite warms every workload for at least one second, then measures for at
least another second and continues until it has 32 measured iterations. All
engines evaluated the same benchmark sources and validation code.
The measured revisions were go-quickjs `d735c460`, goja `a177d211bf60`, and
AreWeFastYet `0e21608`. The isolated goja runner pins
`v0.0.0-20261102223426-a177d211bf60` for this comparison. These results
characterize this older workload suite rather than every application;
go-quickjs leads all eight of its workloads in this comparison.

The comparison used `internal/cmd/v8bench/matrix`, selecting `gq`,
`gqjit`, `gqjitbg` and `goja` in separate invocations with `-suites score
-runs 1 -parallel=false -v8 SUITE_DIR` and a separate `-out` directory for
each sample, with 30-second pauses. The engine orders were
`gq,gqjit,gqjitbg,goja`, `gqjit,gqjitbg,goja,gq` and
`gqjitbg,goja,gq,gqjit`. The tables are the medians of the saved outputs.
A per-process CPU log ran beside the runs; no other process took more
than a fifth of a CPU during a sample. JIT off's second sample and JIT
background's third were run again, 30 seconds apart after the last:
other work had run beside them. Each engine's three binaries were
byte-identical; both JIT modes used the same binary. The engine source
matched the revision above throughout measurement.

The composite samples were:

| Mode | Run 1 | Run 2 | Run 3 |
|---|---:|---:|---:|
| JIT off | 3,110 | 3,109 | 3,077 |
| JIT on | 9,414 | 9,451 | 9,587 |
| JIT background | 9,428 | 9,577 | 9,584 |
| goja | 257 | 261 | 265 |

All samples were included. The table takes the median of each workload and
of the printed composite scores independently. Background compilation's
composite was 1.33% higher than synchronous compilation's; this run does
not establish an overall throughput advantage for either compilation mode.
The previous table, at `f596215b` on the same machine, had composites of
3,070, 8,248 and 8,259 against goja's 260 (11.81x, 31.72x and 31.77x).
With the JIT DeltaBlue scores 10,416 and 10,414 where it scored 6,329 and
6,276, Richards 6,817 and 6,866 where it scored 5,772 and 5,730, and
NavierStokes 19,120 and 19,029 where it scored 16,621 and 16,769: the
fourth stage's inlining of calls of several functions and the facts' walk
([below](#compared-with-c-quickjs)).

## Compared with C QuickJS

Over the V8 suite as a whole, go-quickjs is well ahead of QuickJS. Its
interpreter takes 0.32 times QuickJS's time and has 2.28 times its
composite score, ahead on all eight workloads. With its JIT it takes 0.21
times QuickJS's time and scores 7.1 times as much. On the larger programs
of Octane and Are We Fast Yet the interpreter takes 0.42 and 0.63 times
QuickJS's time, and the JIT 0.26 and 0.17 times
([below](#octane-and-are-we-fast-yet)); a page React 18 renders on the
server takes 0.56 times, and 0.46 with the JIT
([below](#server-rendering)). Single operations cost about half as much,
0.49 times QuickJS's time by the geometric mean of its micro-benchmarks,
and 0.21 times with the JIT, as [the micro-benchmarks](#micro-benchmarks)
below show; the slowest of them takes 1.5 times as long.

At `d735c460`, the revision measured here, after v0.45.2, go-quickjs
compiles every function to register code -- three-address instructions
that name the frame's registers as their operands, as V8's Ignition and
Lua's VM do -- and nothing else: the stack bytecode is gone from the front
end too (`d6ac45be`). It runs that code on the register interpreter
(docs/register-interpreter.md): on amd64 and arm64 by native threaded
handlers, machine code that `internal/vm/internal/nativegen` generates,
and elsewhere by a table of Go handlers. A function of a validated asm.js
module -- code compiled from C, as Octane's zlib is -- is also compiled to
typed code, whose registers each hold a raw int32 or float64 or a Value
for the whole function, as the validator proved, and which runs by a typed
table of its own, natively too (register-interpreter.md, "Typed code";
`d8cbc918`). The JIT, which is experimental and optional, compiles a hot
function's register code to native code that runs on the interpreter's own
frame, and an asm.js module's typed code at its link, with no speculation
(see its [design notes](../internal/jit/README.md); `5ae2317e`). The
page's previous figures, at `f596215b`, where the JIT project's third
stage had landed, were of the same design before its fourth, inlining,
loops and redundancy (docs/jit-design.md, "Stage 4"), whose changes are
the JIT's. A callee is inlined by its estimated size in V8's bytecode, at
Turbofan's bounds, and a compile takes its callees from one queue, the
small ones at once and the rest by frequency over size, at every depth
(`441d4a35`, `aa93c1f4`); every function is compiled by its own budget
(`afb58187`). A call of two to four functions inlines each behind a check
of its function, one it has not met leaving the code and learned as a
target (`645ecb8c`, `f8f01e02`), and an inlined frame calls built-ins and
functions natively, 50 frames deep, recursion refused only where it is
direct (`b1451ad7`, `5338a9b7`). A walk of the facts each block knows,
met at merges and kept round loops with their effects, finds a load again
and forwards a store to its read, global bindings' cells and reads
through prototypes among them, and numbers pure values (`f185fdae`,
`9c8f9b57`, `28fa304a`, `b80182db`, `83d9d572`). Innermost loops are
peeled, leaf loops after inlining by TurboFan's rule, and loop-invariant
pure values computed before their loops (`32eb4cfe`, `4aa776ee`,
`ddd0512c`). Code for a loop entered by on-stack replacement is compiled
apart from the function's code, which is entered at the function's start
(`dccf0c15`). An exit is made a resume entry only where Go has gone on
there, the rest learned and compiled again for, as V8's soft
deoptimizations are (`5b416034`); element reads' and writes' kinds and
typed arrays' types are recorded by the interpreter's feedback handlers
for the first compile, and a method call's targets are learned from its
own read (`b521f8e3`, `933da843`, `63303162`, `5c9a933a`); and an
arguments object's length and elements are read natively (`0b2a9475`).
The same suites ran on an AMD Ryzen 5 3600 under Windows, with Go 1.27.3
and QuickJS 2026-06-04, go-quickjs `d735c460` for all three columns, in
one run of the matrix. Two runs went at once, each on the six
CPUs of a level 3 cache of its own, the JIT's beside the plain build's.
The JIT's column is a build with `-tags quickjs_jit` run with `-jit`,
which compiles on the spot, as `WithJITBackground(false)` does. Each
runner was built with DYNAMICBASE cleared, so that Windows loads it at its
image base, and each process ran from a fresh copy of it (`-fixedbase`,
`-freshcopy`, `a9c5e457`), as for the previous figures (see where a
program is loaded, below). The figures are milliseconds for the same fixed
work, the median of three fresh-process runs (lower is better):

| Workload | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| Richards | 8.5 ms | 11.6 ms | 11.3 ms | 0.75x | 1.03x |
| DeltaBlue | 14.2 ms | 21.1 ms | 24.2 ms | 0.59x | 0.87x |
| Crypto | 154 ms | 53.0 ms | 330 ms | 0.47x | 0.16x |
| RayTrace | 63.3 ms | 49.2 ms | 144 ms | 0.44x | 0.34x |
| EarleyBoyer | 173 ms | 115 ms | 407 ms | 0.43x | 0.28x |
| RegExp | 151 ms | 130 ms | 862 ms | 0.18x | 0.15x |
| Splay | 119 ms | 93.9 ms | 503 ms | 0.24x | 0.19x |
| NavierStokes | 102 ms | 38.4 ms | 193 ms | 0.53x | 0.20x |
| **Total** | **803 ms** | **529 ms** | **2,540 ms** | **0.32x** | **0.21x** |

The suite's own scores, the median of three (higher is better):

| Workload | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| Richards | 1,422 | 6,755 | 945 | 1.50x | 7.15x |
| DeltaBlue | 1,494 | 10,529 | 832 | 1.80x | 12.66x |
| Crypto | 2,350 | 9,786 | 1,104 | 2.13x | 8.86x |
| RayTrace | 3,704 | 14,225 | 1,571 | 2.36x | 9.05x |
| EarleyBoyer | 4,317 | 9,109 | 2,134 | 2.02x | 4.27x |
| RegExp | 2,791 | 4,055 | 434 | 6.43x | 9.34x |
| Splay | 6,617 | 8,997 | 3,338 | 1.98x | 2.70x |
| NavierStokes | 4,956 | 18,863 | 2,384 | 2.08x | 7.91x |
| **Composite** | **3,039** | **9,408** | **1,331** | **2.28x** | **7.07x** |

At `f596215b` the interpreter took 0.31 times QuickJS's time over the
suite and had 2.27 times its composite score, and the JIT 0.20 and 6.12
times. The interpreter's total is 803 ms where it was 815, and its
composite level, 3,039 against 3,040; QuickJS's total is 2,540 ms where
it was 2,589, its composite 1,331 where it was 1,340, so the higher
ratio is QuickJS's shorter time. With the JIT the composite is 14.8%
higher, 9,408 against 8,195: DeltaBlue scores 10,529 where it scored
6,368, Richards 6,755 where it scored 5,641, Crypto 9,786 where it scored
8,243, NavierStokes 18,863 where it scored 16,522 and RayTrace 14,225
where it scored 12,764. DeltaBlue's `c.execute()`, Richards'
`task.run(packet)` and RayTrace's `shape.intersect` are calls of two to
four functions, which native code called at every turn and now inlines,
each behind a check (`645ecb8c`); DeltaBlue's `Direction.FORWARD`, read
again and compared twice in each `EqualityConstraint`, is found again
(`28fa304a`, `83d9d572`); and Crypto's `am3` reads an element once where
it read it twice (`9c8f9b57`), its peeled first turn taking the element
checks made at every turn out of the loop, as NavierStokes' `lin_solve`'s
(`32eb4cfe`). The fixed total with the JIT is 529 ms where it was 522,
for the first runs, which pay for the compiles. DeltaBlue takes 21.1 ms
where it took 17.1, its runs 21.0 to 22.4: the second and third of its
process's three pay for compiles that inline four times the instructions,
then the facts' walk and the peeling, 10.6 ms of compiling a run where
there were 4.75, while its warm runs take 38% less time than at the
stage's start. Richards takes 11.6 ms where it took 10.8, its runs 11.3
to 12.0: its loop's code is compiled apart from its function's, so a run
of a few milliseconds pays for two optimizing compiles, each inlining
more, where its warm runs are faster (`dccf0c15`). EarleyBoyer takes 115
ms where it took 107, inlining's compile cost in its first run, its
recursion inlined 50 deep, and NavierStokes 38.4 where it took 36.1,
peeling's; Crypto takes 53.0 ms where it took 56.1, and Splay 93.9 where
it took 97.3.

On amd64 and arm64 a call of a body that only stores its parameters in
`this` (an initializer), of a constructor that only forwards to one with
`this.initialize.apply(this, arguments)`, as RayTrace's do, of a getter of
`this.k`, `this.k.length` or `this.k[p]`, as DeltaBlue's methods are, of a
sum, difference or product of its parameters or captured values, or of a
`typeof` test, is answered by the native call and construction handlers
without a frame (`cf1bbfda`, `d54099e3`, `09409332`, `746d9438`,
`bdab5ba4`). Since v0.39.0 the initializer gives the object its final
layout once, after every value is in place (`4799c889`), and remembers the
layouts its plan proved -- the object's before and after its stores, each
store's slot, the prototype chain as it checked it -- so that a
construction of an object of the same layout tests that layout and the
chain once and writes its values, as V8's initial map lets it
(`8505335a`); a base class's constructor has such a plan too (`de0a728b`).
`instanceof` keeps the constructor's prototype slot at its site, where the
native handler reads it rather than looking the property up (`32036a73`).
Those are the plain interpreter's handlers: a runtime with the JIT calls
through its own, which keep the frames.
v0.38.0 (`440db6bd`), the last release of the stack interpreter, measured
in `913095f4`'s session, took 0.51 and 0.23 times QuickJS's time.

The two kinds of figure time different things, which is why they do not
agree on how far ahead go-quickjs is:

- A fixed run times each workload's setup, its runs and its teardown. The
  scored run times only the runs, after a second of warming up.
- The total adds milliseconds, so the longest workloads, RegExp and Splay,
  make much of the lead. The composite score is the geometric mean of the
  workloads' scores, so each counts the same: Richards weighs as much as
  RegExp. By that mean the interpreter takes 0.41 times QuickJS's time,
  and the JIT 0.31 times, where their scores are 2.28 and 7.07 times as
  high.
- The JIT's lead is much larger in the scores than in fixed time. A fixed
  run of Richards or DeltaBlue lasts a few milliseconds, and a function
  runs in the interpreter until it is hot enough to compile, so much of
  that run is spent before the JIT's code takes over: with the JIT,
  Richards takes 1.36 times the interpreter's fixed time and DeltaBlue
  1.49 (Richards' three runs with it took 11.3, 11.6 and 12.0 ms). The
  scores time warm runs, where Richards, DeltaBlue, Crypto, RayTrace and
  NavierStokes score 3.8 to 7.0 times what the interpreter does.
- Splay's lead is largest in its fixed time. That is almost all setup and
  teardown: building a tree of 8,000 nodes and dropping it, which QuickJS
  frees by counting references where Go's collector frees it later. A warm
  run, which is what the score times, is splay-tree operations, calls and
  property reads, and a new node for each insertion. Each node's payload
  holds array literals of constants, which share their elements with the
  literal until one is written, as V8's copy-on-write arrays do
  (`a2d9f12e`); its score is 1.98 times QuickJS's.
- The JIT changes least where the time is spent in Go code it calls
  rather than in the script's own: the allocation-heavy Splay, 1.36 times
  the interpreter's score, and RegExp, 1.45 times, though a runtime with
  the JIT compiles its patterns to machine code as V8's Irregexp does
  (`2be0068`). EarleyBoyer, which allocates as heavily, was 1.31 times
  the interpreter's score at `976e5cc1` and is 2.11 times, since the
  closures, cells and argument reads of its native callees are native
  code's own (`a3bc83cd`, `359c571f`).

Figures move by a few percent between builds from where the linker places
the code, and a single benchmark by up to a tenth. The layout lock holds
the interpreter's hot code -- the Go table's loop, the call path and the
native handlers' block -- at the offsets it measured best
(register-interpreter.md, "Code layout"), so that a change elsewhere does
not move it; what lies between its anchors still moves, and so does
everything after a pad that grows past a page (`b5df63ea`; see
docs/optimizing.md, "The layout lock"). On Windows one copy of a build
can also time apart from another copy of the same bytes, each at one speed
every time it runs: two copies of one build of `91f885a1` took 26 and 46
ns on `json_stringify_ints`, and of twelve copies ten took 49 ns on
`json_stringify_decimals` and two 35, where every copy of `b8c2c45f`'s
took 33. Most of that is where Windows loads each file, in steps of 64 KB
that the lock does not hold, and a copy at a fixed base can still sit
apart, for where its file lies in memory. The figures here are of builds
loaded at their image base, as a Linux build loads at its link address,
each process from a fresh copy (`-fixedbase`, `-freshcopy`;
docs/optimizing.md, "Builds and the machine"), as the previous figures
were. To reproduce these figures, the suites below and
the micro-benchmarks, run `go run ./internal/cmd/v8bench/matrix -engines
gq,gqjit,qjs -qjs /path/to/qjs -v8 /tmp/v8-v7 -octane /tmp/octane -awfy
/tmp/awfy -ssr /tmp/ssr -fetch`.

### Octane and Are We Fast Yet

Octane 2.0 is the V8 suite's benchmarks revised, with larger programs
added: TypeScript's compiler, pdf.js, a Game Boy emulator, Box2D, zlib
and Mandreel, the last two compiled from C and C++. Are We Fast Yet's
fourteen benchmarks are written to compare language implementations
alike, each in the same style in every language. Both reach far more of
the language and of the JIT than the V8 suite does. They ran in the same
matrix, the same way: milliseconds for the fixed work, the median of
three fresh-process runs (lower is better), in the same run of the
matrix, during which no other process took more than a fifth of a CPU.

| Octane | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| Richards | 3.0 ms | 5.5 ms | 4.0 ms | 0.75x | 1.38x |
| DeltaBlue | 5.2 ms | 6.6 ms | 7.7 ms | 0.68x | 0.86x |
| Crypto | 52.3 ms | 22.9 ms | 109 ms | 0.48x | 0.21x |
| RayTrace | 20.9 ms | 30.5 ms | 57.1 ms | 0.37x | 0.53x |
| EarleyBoyer | 58.2 ms | 48.9 ms | 137 ms | 0.42x | 0.36x |
| RegExp | 117 ms | 139 ms | 467 ms | 0.25x | 0.30x |
| Splay | 116 ms | 78.8 ms | 462 ms | 0.25x | 0.17x |
| NavierStokes | 41.5 ms | 20.9 ms | 66.6 ms | 0.62x | 0.31x |
| PdfJS | 186 ms | 231 ms | 375 ms | 0.50x | 0.62x |
| Mandreel | 2,490 ms | 589 ms | 3,353 ms | 0.74x | 0.18x |
| Gameboy | 402 ms | 246 ms | 462 ms | 0.87x | 0.53x |
| CodeLoad | 12.8 ms | 13.3 ms | 12.7 ms | 1.01x | 1.05x |
| Box2D | 88.9 ms | 107 ms | 154 ms | 0.58x | 0.69x |
| zlib | 1,606 ms | 510 ms | 8,318 ms | 0.19x | 0.06x |
| Typescript | 1,500 ms | 1,954 ms | 2,129 ms | 0.70x | 0.92x |
| **Total** | **7,090 ms** | **4,393 ms** | **16,727 ms** | **0.42x** | **0.26x** |

| Are We Fast Yet | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| DeltaBlue | 565 ms | 315 ms | 726 ms | 0.78x | 0.43x |
| Richards | 3,235 ms | 576 ms | 4,807 ms | 0.67x | 0.12x |
| Json | 994 ms | 230 ms | 1,345 ms | 0.74x | 0.17x |
| CD | 1,614 ms | 420 ms | 2,854 ms | 0.57x | 0.15x |
| Havlak | 3,406 ms | 1,060 ms | 4,408 ms | 0.77x | 0.24x |
| Bounce | 763 ms | 177 ms | 1,510 ms | 0.51x | 0.12x |
| List | 547 ms | 151 ms | 1,247 ms | 0.44x | 0.12x |
| Mandelbrot | 175 ms | 41.3 ms | 698 ms | 0.25x | 0.06x |
| NBody | 663 ms | 100 ms | 1,029 ms | 0.64x | 0.10x |
| Permute | 873 ms | 181 ms | 1,683 ms | 0.52x | 0.11x |
| Queens | 662 ms | 115 ms | 1,064 ms | 0.62x | 0.11x |
| Sieve | 575 ms | 306 ms | 1,217 ms | 0.47x | 0.25x |
| Storage | 1,520 ms | 664 ms | 1,694 ms | 0.90x | 0.39x |
| Towers | 886 ms | 169 ms | 1,553 ms | 0.57x | 0.11x |
| **Total** | **16,475 ms** | **4,530 ms** | **26,068 ms** | **0.63x** | **0.17x** |

- Octane's zlib takes 0.19 times QuickJS's time, 1,606 ms, and 0.06 times
  with the JIT, 510 ms (1,603 and 590 at `f596215b`). zlib
  is an asm.js module, compiled from C by Emscripten, and its 51 functions
  pass the validator (`b920ca25`): each runs as typed code (`047ee156`,
  `d8cbc918`), whose int32 and float64 registers hold raw words, so its `|
  0` arithmetic, its compares and its heap's loads and stores convert
  nothing and check no kind; as ordinary register code, before v0.39.0, it
  took 5,675 ms, converting each element read and each `| 0` through a
  float. With the JIT the typed code is compiled at the module's link, as
  V8 compiled validated asm.js at its instantiation, with no guard on any
  kind (`bc00f894`, `5ae2317e`). A phi and its arguments share a spill
  slot wherever no two of them are live at once, not only where their
  intervals do not meet, as V8's allocator merges spill ranges
  (`ebe73f44`): zlib's largest function, 47 loops entered by on-stack
  replacement with some 240 values live through each, had copied its phis
  slot to slot at every edge, and its code went from 1.80 MB to 439 KB.
  Made for every pair before the allocator's scan, the classes had made
  its phase of hints four to six times as long; they are made only for the
  pairs of a component one of whose values spills, when the scan first
  spills it (`4eff9cf3`). Since `329ee166` a phi and an input it takes on
  many edges are paired once, at the first (`4b780683`: zlib's largest
  function had 77,199 pairs, of which 57,793 are distinct), and a
  component no two of whose values are live at once is one class, found by
  one walk of the dominator tree for all of them (`7c5dbfd7`). A run of
  all of a suite's compiles, timed with `-jitcompile`, now spends 11 to
  18% longer on the hints and the scan together than with no classes,
  where `329ee166`'s code spent 15 to 36% longer (`7c5dbfd7`'s message has
  the figures). The heap's base and length are loaded once outside a loop
  that calls nothing, kept round a loop entered from an entry, and live in
  their spill slot, read in place by each access, taking no register
  (`47f6294a`, `6956a938`, `948a2cb1`, `6fb4805f`); a call through a
  function table of more than four functions is made by index
  (`6fbcf73b`); and a branch too far for 16 bits makes only itself far,
  where it made the whole function's jumps far, or left the function
  without typed code (`5d69103e`). Since `f596215b` an address of the
  heap's base and a constant, and the other pure values a loop does not
  change, are computed before the loop, and its innermost loops are
  peeled (`ddd0512c`, `32eb4cfe`). The JIT also inlines a typed callee
  into typed code, an exit inside it writing its raw slots raw
  (`4ae95d8b`, `de072cfa`), and takes a module function's result as the
  number its type says, unchecked (`a4bfc824`): `asm_call_leaf`, a call of
  a small function a turn, takes 1.49 ns with the JIT, where it took 5.74
  at `f596215b` and 13.3 in v0.39.0. The stack JIT of v0.38.0 took 2,027
  ms, measured in `913095f4`'s session.
- Mandreel, compiled from C++ too, is not asm.js and runs as ordinary
  register code: 2,490 ms, 0.74 times QuickJS's time, and 589 with the
  JIT (2,473 and 771 at `f596215b`). Its largest function is
  compiled at its first call, within the timed run (`d6ac45be`). Its `| 0`
  arithmetic runs as int32 instructions (`add_i32`, `add_imm_i32`, the
  bitwise operators with an immediate) and its typed arrays' elements are
  read and written by native handlers, but each element read and each `|
  0` still converts through a float: raw registers outside asm.js are
  designed and not built (register-interpreter.md, "Known limits and open
  work"). With the JIT it takes 24% less time than at `f596215b`: it reads
  its globals at every branch, 1,219 reads of a global binding's cell in
  its innermost loops, which the facts' walk now finds again where nothing
  between could have changed them (`28fa304a`), and its loops' addresses
  of a heap base and a constant are computed before them (`ddd0512c`).
- Without the JIT, go-quickjs is ahead on every benchmark of both suites
  but Octane's CodeLoad, which is mostly compiling: it takes 1.01 times
  QuickJS's time, 12.8 ms, and 1.05 times with the JIT, where it took
  1.00 and 1.03 at `f596215b` and 1.22 and 1.37 at `258b4e96`,
  before the front end compiled to register code alone (`d6ac45be`). On
  Are We Fast Yet the interpreter is 22% ahead on DeltaBlue and 23% on
  Havlak, a third on Richards, 38% on Queens and 43% on Towers. A call's
  window of registers is the callee's frame, so nothing is copied, a frame
  record is written only where a reader needs it, and on amd64 and arm64
  a call, a construction and a return are native handlers that never
  enter Go ([Calls](#where-the-time-goes) below). The programs that
  allocate most are the least ahead: Storage 10%, Havlak 23%. Since
  `f596215b` the interpreter's totals are level, Octane's 7,104 to 7,090
  ms and Are We Fast Yet's 16,340 to 16,475; stage 4 changed the JIT, and
  over four placements of the stage's tip and of its base (`47c56870`)
  the interpreter's totals are within 0.4%. Octane's PdfJS
  took 186 ms where it took 202, its three runs 180 to 205 ms, and
  EarleyBoyer 58.2 where it took 66.8; Are We Fast Yet's Storage took
  1,520 ms where it took 1,473, its runs 1,493 to 1,541, level over the
  placements with the stage's base.
- Octane's total with the JIT is 4.2% shorter, 4,393 ms where it was
  4,584, and Are We Fast Yet's 10.8% shorter, 4,530 where it was 5,077.
  Over four placements of the stage's tip and of its base their
  warm runs are 4.3% and 10.2% shorter, and the V8 suite's 5.5%. On
  Octane, Mandreel takes 589 ms where it took 771 and zlib 510 where it
  took 590 (above), EarleyBoyer 48.9 where it took 55.5, Splay 78.8 where
  it took 90.5, RayTrace 30.5 where it took 34.0 and DeltaBlue 6.6 where
  it took 8.6. RegExp takes 139 ms where it took 111, its runs 120 to
  141: a stretch that returns is measured to its return's site
  (`7feabbcd`), which judges 51,000 more of its stretches worth entering
  natively, and its first run pays for peeling's compiles, 4.0 to 7.4 ms
  a run of its compiles, its warm runs level. NavierStokes takes 20.9 ms
  where it took 18.1, peeling's compile cost too, its warm runs a tenth
  shorter. Typescript takes 1,954 ms where it took 1,879, its runs 1,946 to 1,960:
  its one warm run is 3.2% longer than at the stage's base, at every
  placement, the walkers its passes call judged slow again, while its run
  as a whole is 5.1% shorter than the base's. On Are We Fast Yet,
  Richards takes 576 ms where it took 687, Bounce 177 where it took 245,
  Permute 181 where it took 230, Towers 169 where it took 205, NBody 100
  where it took 123, Json 230 where it took 262 and CD 420 where it took
  472.
- With the JIT, Are We Fast Yet takes 0.06 to 0.43 times QuickJS's time,
  its loops of arithmetic the least, its programs that allocate most --
  DeltaBlue, Storage -- the most. Richards' three runs with the JIT took
  575 to 580 ms, where at `f596215b` they took 676, 687 and 734.
- When the stack JIT was removed, its timing had the register JIT slower
  than the stack JIT just before it on Octane's RayTrace (+7.6%) and
  CodeLoad (+25%) and on Are We Fast Yet's Json (+8.2%), Permute (+7.0%)
  and Queens (+6.3%) (docs/performance-plan.md, "The register JIT's
  remaining gaps"). Against the stack JIT's figures at `acffb1aa` (270,
  227 and 119 ms), Json is 15% shorter, 230 ms, Permute 20% shorter, 181,
  and Queens 3% shorter, 115 ms, its runs 114 to 118; CodeLoad took 14.2
  ms then and takes 13.3. RayTrace takes 30.5 ms, its runs with the JIT
  30.2 to 31.4 ms, where they took 33.7 to 34.3 at `f596215b`.
- On eight of Octane's fifteen the JIT is behind the interpreter:
  Richards (83% behind), RayTrace (46%), Typescript (30%), DeltaBlue
  (27%), PdfJS (24%), Box2D (20%), RegExp (19%) and CodeLoad (4%); RegExp
  was 6% ahead at `f596215b` (above). Octane's fixed work is one run of
  each benchmark, so compiling counts, and the code runs in the
  interpreter until it is hot; a runtime with the JIT keeps the frames the
  plain interpreter's calls and constructions do without. The JIT's
  figures at `f596215b` were Richards 5.4 ms, DeltaBlue 8.6, RayTrace
  34.0, Typescript 1,879 and PdfJS 237.

### Server rendering

The ssr suite renders a page with React 18's own builds, as a host behind
a web server does for each request: Render is one runtime rendering the
page again and again, FirstRender five fresh runtimes, each loading React
and rendering once. The same matrix, the median of three fresh-process
runs (lower is better):

| ssr | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| Render | 1,089 ms | 883 ms | 1,930 ms | 0.56x | 0.46x |
| FirstRender | 153 ms | 246 ms | | | |

Render took 0.59 and 0.48 times QuickJS's time at `f596215b`, 1,090 and
884 ms, and FirstRender 152 and 270 ms. Render took 1,089 ms here, its
three runs 1,079 to 1,091 ms, and 883 with the JIT, its runs 879 to 893;
QuickJS took 1,930 ms where it took 1,852, so the lower ratios are
QuickJS's longer run. FirstRender is 153 and 246 ms: with the JIT 9%
shorter, and over four placements of the stage's tip and of its base the
render's first run 8.1% shorter. A run that ends at a call in tail
position now spends its function's budget (`75194102`): React's
components -- Price, Tags, Reviews, Nav -- end their runs in `return
f(...)`, never began their budgets, and were called through Go by their
native callers at every call.
A props object's key that some of a site's objects lack is cached beside
the shapes that have it, and so is a function's `prototype` once made
(`6521aac5`), which took the render's reads that exit to Go from 106,527
to 35,402, its first render's from 10,596 to 3,724. Most of the rest
were `defaultProps`, which a render reads of every element's type: a
tag's name is a string, whose prototypes have no such key, and the read
walked String.prototype's table and Object.prototype's each time. A key
a primitive's prototypes lack is remembered with the chain's cell, which
a change to any of them invalidates (`18acbcb9`).
A render helper's `return element(...)` is a callback that
returns a call in tail position, which a built-in enters directly
(`400fc19c`). v0.38.0, the stack design, took 0.85 and 0.58 times, and
FirstRender 197 and 366 ms, in `913095f4`'s session. React writes a page
as thousands of short
chunks appended to a string a closure holds, and an append grows that
string where it is, when nothing else can see it (`00ce03b5`). An empty
literal learns the room its arrays grow to (`c62a9bb0`), and a for-in
takes the last loop's cursor once that loop has finished (`5326a3f8`).

QuickJS's runner loads a script once, so it has no FirstRender. A fresh
runtime's render is where the JIT costs most: these compiles are made on
the runtime's goroutine, which waits for each, as a runtime made
`WithJITBackground(false)` does; `qjs --jit`, as `WithJIT` by default,
compiles in the background where GOMAXPROCS is more than 1. Since
v0.39.0 a compile made in the background is installed once the native
calls of the code it replaces are done, where it was thrown away
(`7812928f`), a native caller's ask installs a callee's finished compile
(`f1a05866`), a compile's snapshot asks nothing of callees no site could
inline (`39bdcec8`), and an asm.js module's link compiles on the spot what
the background has no room for (`5307e6a0`), and a compile in the
background asks ahead all its compile asks, so that it makes the code a
compile on the spot makes, and is run as soon as it is installed, a run of
the code it replaced leaving at its next call of Go (`0cf4b86d`); since
`976e5cc1` such a compile's snapshot is gathered on the runtime's
goroutine and answered, lowered and placed on its worker (`98ec0fae`,
`2423d93e`, `04f96131`); and since `f596215b` a callee's feedback is
made only once the build admits it, a snapshot's node holds only what a
build reads, and code for a loop goes first in the background's queue
(`5ece95ba`, `cca9e3bb`, `c19b79d4`). The figures here are of compiles
made on the spot, which none of these changes.

### Micro-benchmarks

QuickJS's own micro-benchmarks, [`tests/microbench.js`](https://github.com/bellard/quickjs/blob/master/tests/microbench.js),
time one operation each, in nanoseconds. Each test was given the work QuickJS
takes about 150 ms for, all three ran that same work in fresh processes,
all three at `d735c460`, and the figure is the fastest of three runs. The
runners' micro mode does this, from a copy of the file kept in `internal/v8bench`, and
the matrix above runs it. `sort_bench` is left out: it reports a run's time
over its fastest sort, not the time of an operation. Over the other 71 tests
go-quickjs takes 0.49 times QuickJS's time by the geometric mean, as it
did at `f596215b`, and v0.38.0, the stack design, 0.79 in `913095f4`'s
session: it is slower on 6, faster on 63, and within 5% on the other
two. With the JIT it takes 0.21 times QuickJS's time, where it took 0.24
at `f596215b`, slower on 2, faster on 66 and within 5% on 3.
The table has the interpreter's largest gaps either way:

| Test | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| `weak_map_delete` | 380 ns | 431 ns | 248 ns | 1.53x | 1.74x |
| `weak_map_set` | 133 ns | 93.6 ns | 92.0 ns | 1.44x | 1.02x |
| `bigint256_arith` | 180 ns | 120 ns | 126 ns | 1.43x | 0.95x |
| `int_to_string` | 56.9 ns | 40.9 ns | 48.6 ns | 1.17x | 0.84x |
| `date_parse` | 975 ns | 1000 ns | 841 ns | 1.16x | 1.19x |
| `func_closure_call` | 35.9 ns | 2.04 ns | 31.8 ns | 1.13x | 0.06x |
| `regexp_utf16` | 256 ns | 255 ns | 255 ns | 1.00x | 1.00x |
| `array_prop_create` | 14.2 ns | 10.4 ns | 14.9 ns | 0.95x | 0.70x |
| `float_toFixed` | 147 ns | 115 ns | 162 ns | 0.90x | 0.71x |
| `map_delete` | 257 ns | 192 ns | 286 ns | 0.90x | 0.67x |
| `global_func_call` | 8.10 ns | 0.84 ns | 32.7 ns | 0.25x | 0.03x |
| `prop_update` | 2.83 ns | 1.82 ns | 11.7 ns | 0.24x | 0.15x |
| `func_call` | 6.79 ns | 0.80 ns | 31.0 ns | 0.22x | 0.03x |
| `array_length_decr` | 12.6 ns | 9.96 ns | 59.0 ns | 0.21x | 0.17x |
| `array_for_in` | 15.5 ns | 12.1 ns | 75.7 ns | 0.20x | 0.16x |
| `string_build2c` | 26.0 ns | 25.1 ns | 142 ns | 0.18x | 0.18x |
| `array_hole_length_decr` | 12.7 ns | 9.94 ns | 70.3 ns | 0.18x | 0.14x |
| `array_for_of` | 7.25 ns | 4.93 ns | 46.0 ns | 0.16x | 0.11x |
| `array_slice` | 4.24 ns | 4.32 ns | 27.1 ns | 0.16x | 0.16x |
| `prop_clone` | 9.76 ns | 9.70 ns | 78.6 ns | 0.12x | 0.12x |

Of the gaps the stack design had, the largest are gone: in v0.38.0,
measured in `913095f4`'s session, `array_prop_create` took 2.25 times
QuickJS's time and takes 0.95, `global_read` 1.79 and 0.86, `array_read`
1.41 and 0.87, `empty_do_loop` 1.34 and 0.53.

The JIT does the most for a test that is a loop of arithmetic, locals,
property reads and writes, array elements and calls: `prop_read` takes
0.77 ns with it, `func_call` 0.80 ns, a fifth of the interpreter's time
or less. A test whose time is a built-in function's work runs much as it
does in the interpreter: regular expressions, `array_slice`, and the
conversions between numbers and strings. An object a function makes and
drops need not be made at all, even where it crosses a merge or goes round
a loop, as in `sum = sum.add(v)`: it is made only where it escapes, by
partial escape analysis, as in Graal (`41575a42`). `escape_accumulate`
and `carried_short` take 0.04 and 0.02 times QuickJS's time with the JIT,
and 0.45 and 0.48 without it. Code that keeps its objects gains nothing
from this, and the suites above hardly move for it.

The interpreter has gained more than the JIT, so some tests run slower
with the JIT than without it. In the run made for this page, 2 of these
71 took 7% or more longer with the JIT, both of them among the three at
`f596215b`: `weak_map_delete` and `string_build_large1`, no longer
`global_destruct_strict`. Of the extra tests below that QuickJS runs, 21
did, where 20 had at `f596215b`: two of the async tests and
`generator_delegate`, a spread call and an object rest, four sorts of
typed arrays, a global `match`, `Object.create` of a fresh object, a
literal on a fresh prototype, a scope chain built as objects, a class and
a subclass made per call, a construction that reads `new.target`, an
array filled downward, a `map` callback's call in tail position with its
arguments, and three JSON tests: of small objects, new layouts and
getters; no longer the two tests of an arguments object read and made,
`async_chain`, an object spread, a case-insensitive search,
`Object.setPrototypeOf` to a fresh object, nor JSON's duplicate keys,
dates, a replacer's list of keys and a prototype changed between calls.

Since `f596215b` the gains are the JIT's. Over the 423 tests both builds
ran, by the geometric mean, the interpreter's figures are 1.002 times
theirs at `f596215b`, and the JIT's 0.909 times. An arguments object's
length and elements are read natively (`0b2a9475`): with the JIT
`args_read` takes 125 ns where it took 532, now faster than the
interpreter's 197, and `arguments_object` 114 where it took 277, against
the interpreter's 212. Inlined frames call functions natively, recursion
inlined 50 deep, and a stretch counts the work of the callees its code
inlines (`5338a9b7`, `d51516d0`): `call_mutual` takes 4.17 ns with the
JIT where it took 12.7. Of the other largest gains with the JIT,
`method_call_leaf` takes 0.97 ns where it took 2.67, `class_new` 2.48
where it took 5.15, `asm_call_leaf` 1.49 where it took 5.74, `call_cross`
1.14 where it took 5.78, `forward_call2` 2.94 where it took 7.92,
`carried_fresh_long` 3.35 where it took 48.5 and `string_to_int` 1.05
where it took 7.17. Of the tests new since,
`typed_read_mixed`, whose sites read two typed arrays' element types,
takes 3.82 ns with the JIT against the interpreter's 8.40;
`array_const_index`, an array's elements at constant indexes, 8.59
against 31.2; and `array_fresh_pair` and `array_fresh_param`, arrays made
at each turn, 139 and 75.9 against 206 and 111.

Some of these tests depend on where the linker places the code more than
on the code. The layout lock keeps the interpreter's hot code where it
measured best, but the code between its anchors, the Go handlers after the
loop and the closures still move with every change to the package, and a
change of a few per cent in one of these tests is not by itself a change in
the engine. A pad that grows past a page moves everything after it 4 KB,
every offset modulo 4 KB the same (docs/optimizing.md, "The layout
lock"). Each round's changes are followed by the lock's pads written
anew, as this one's were (`141df022`).

The rows 7% or more slower than at `f596215b` in the matrix's run are
those the stage's own timing traced, over four placements of its tip and
of its base, `47c56870`, loaded at a fixed base, and at the commits
between `f596215b` and the tip; none was bisected again for this page.
With the JIT:

- `scope_chain` takes 1,130 ns where it took 683, `object_create_fresh`
  493 where it took 356 and `proto_literal_fresh` 288 where it took 234:
  a megamorphic read's miss of the realm's cache fills the cache and goes
  on (`afe356f8`), and each fill allocates the entry before the walk of
  the prototypes decides, an entry these tests, whose prototypes are new
  at every turn, never meet again. The fill is to be made without an
  allocation.
- `set_proto_fresh` takes 429 ns where it took 393, and 434 in the
  interpreter where it took 361: `{}` takes the realm's literal root,
  with room for four values (`48e7e84a`), and the room a site learns
  (`a45c375f`) does not survive `Object.setPrototypeOf`. `{}`'s room
  across `setPrototypeOf` is to be weighed against V8's slack tracking.
- `tail_mutual` takes 15.0 ns where it took 8.50: a run begun at the
  start of code judged slow now ends at its next exit (`f3561d38`), and
  the mutual tail calls' function, judged slow in the first round, runs
  131,000 of its entries in the interpreter. A frame Go entered is to give
  itself to its tail callee natively.
- `upvalue_sum` takes 4.52 ns where it took 3.54: its loop runs in the
  code for that loop, compiled apart from its function's (`dccf0c15`),
  which reads and writes the captured variable through its cell at every
  use. `async_await` takes 6.25 ns where it took 4.63, `bigint_toString`
  426 where it took 387, and the callbacks' tests -- `typed_some`,
  `typed_find`, `typed_findIndex`, `typed_every`, the typed arrays'
  `forEach` and `reduce` of several element types, `typed_u8_filter`,
  `array_some`, `array_every_upvalue`, `array_sort` -- 7 to 17% longer:
  the first round pays for code for the loop compiled apart, the queue's
  larger compiles and the peeling, the later rounds level. Stage 5's
  baseline tier is what keeps a first run from paying for optimizing
  compiles.
- `generator_busy` takes 6.04 ns where it took 5.23, its function newly
  judged slow and some 80 more exits at its yields;
  `array_map_tail_args` 267 where it took 246, its callback run natively
  at every call where most of its calls had been left to the
  interpreter; and `json_parse_small` 508 where it took 444, the JIT's
  work the same as at the stage's base. None is traced further.
- `array_pop` takes 12.0 ns where it took 10.6, and `string_at_local`
  6.95 where it took 6.18; over the placements both are level with the
  stage's base.

In the interpreter, `object_spread_large` takes 196 ns where it took 180,
`has_own_method_hit` 82.2 where it took 76.0, `string_repeat` 84.4 where
it took 78.6 and `string_indexOf` 99.3 where it took 92.8; stage 4
changed the JIT, and over the placements each is within 4.3% of the
stage's base and none slower at every placement. The suites' rows slower
than at `f596215b` are the first runs with the JIT, which pay for the
compiles: the V8 suite's DeltaBlue, Richards, EarleyBoyer and
NavierStokes and Octane's RegExp, NavierStokes and Typescript (above).

The rows `f596215b`'s page left slower or open, with its figures and
`976e5cc1`'s in brackets:

- with the JIT `typed_i64_sort` takes 383 ns (424, 371), and
  `string_repeat` 63.9 (65.6, 59.6);
- with the JIT `class_factory` takes 1,279 ns (1,283, 1,285),
  `array_push_args5` 42.6 (41.8, 40.0), `array_push_args5_single` 53.7
  (53.7, 54.3) and `json_parse_duplicates` 456 (529, 487);
- `weak_map_set` takes 133 ns (130, 144), `dataview_read` 56.2 (65.7,
  63.8) and `dataview_write` 64.7 (66.5, 67.2), and with the JIT
  `object_spread_large` 180 (218, 195);
- `async_chain` takes 1,525 ns (1,463, 1,522) and `async_generator` 707
  (699, 718), and with the JIT `async_chain` 1,618 (1,633, 1,571);
- `int_to_string` takes 56.9 ns (56.8, 57.7) and `bigint256_arith` 180
  (180, 177); with the JIT `append_pair_read` 30.4 (32.4, 33.2) and
  `html_escape_plain` 90.1 (109, 107);
- with the JIT `string_indexOf` and `string_concat` take 69.8 and 102 ns
  (67.0 and 98.5, 82.8 and 119), `array_some` 9.88 (9.14, 9.64), above,
  and `has_own_call_for_in` 61.4 (59.5, 59.3); `string_trim` 63.4 (60.5,
  56.6), and 78.2 without the JIT (74.6, 75.0);
- `json_stringify_decimals` takes 35.0 ns (34.7, 35.2),
  `json_stringify_ints` 25.0 (25.1, 25.3), and with the JIT
  `json_stringify_unique` 117 (116, 124);
- `string_indexOf` takes 99.3 ns (92.8, 88.4), above, `forward_construct`
  73.6 (71.8, 73.7), `array_indexOf` 100 (105, 109),
  `json_stringify_strings` 30.1 (30.5, 29.8), and with the JIT
  `array_indexOf` 90.9 (98.4, 95.6);
- `json_stringify_dict` takes 79.0 ns (80.2, 79.8) and
  `string_starts_with` 67.4 (67.9, 68.3); with the JIT `string_template`
  161 (170, 155), `string_code_point_at` 5.28 (5.22, 5.32),
  `has_own_call_miss` 52.1 (54.0, 52.7) and `string_from_code_point` 75.4
  (73.2, 79.2);
- `generator_next` takes 104 ns (101, 102), and 59.8 with the JIT (62.6,
  57.8), and `array_literal_empty` 70.5 (71.4, 70.0);
- Are We Fast Yet's Storage takes 1,520 ms (1,473, 1,506), and 664 with
  the JIT (702, 690).

The runners also run `microbench_extra.js`, tests of what microbench.js has
none of, written as its tests are: generators and async functions, try
statements, iterators, using declarations, closures made and called anew,
calls in tail position, method calls with a frame and without, loops of a
few simple instructions, private class members, `Math.random`, the `in`
operator, `delete`, the array methods that take a callback, `indexOf`,
String's methods that run no script, Math's imul, clz32, pow, atan2 and
hypot, a template and a long chain of calls joined, for-in over an object
and over a dictionary, what classes do -- a list walked, small methods
moving objects between arrays, a method called for each element, callbacks
made in a method -- BigInts' division, shifts, hashing, powers and decimal
strings, and regular expressions as programs use them: validating,
tokenizing, replacing, splitting, named groups and the u flag -- and
since v0.31.1 switch statements of strings and numbers and `typeof`'s
tests, typed arrays of every element type and DataViews, calls of a
borrowed `hasOwnProperty`, pushes of several values, object literals and
strings appended to a captured binding -- and since v0.32.0 objects made
on prototypes made and dropped, classes made per call, and objects a
function's own code alone sees -- and since v0.35.0 strings grown in
place, arrays past 16,384 elements, objects a loop carries, and 49 tests
of `JSON.parse` and `JSON.stringify` -- and since v0.39.0 Crypto's `am3`,
classes constructed and tested with `instanceof`, the kernels of an asm.js
module -- its loops over its heap of bytes, words and doubles, its calls,
a switch and a function table -- and a call from plain code into typed
code -- and since then the calls React's render helpers make: fresh
closures of two templates called in turn by one site, a `map` callback
that returns a call in tail position, and `charCodeAt` called where its
method is read before its argument -- and since v0.40.0 `codePointAt`,
`at` and `charAt` called as methods -- and since v0.41.0 reads and
additions at sites that meet a new layout at every call -- and since
v0.45.1 a callee's arguments read in a loop and an arguments object made,
a rest parameter's array, a function capturing ten of its locals, and
closures that keep their cells -- and since v0.45.2 typed read sites that
meet two element types, and arrays an element store tells apart: two made
at each turn, one given and one made, and an array's elements at constant
indexes. Over the 355 QuickJS can run (it has no using declarations)
go-quickjs takes 0.51 times its time, and 0.20 times with the JIT (0.506
and 0.199); over the 351 of `f596215b`'s page 0.504 and 0.198, where it
took 0.503 and 0.216 then, and v0.38.0 0.70 and 0.30 over its 313;
leaving out the JSON tests, 0.55 and 0.19. The asm.js
kernels' loops (`asm_adler`, `asm_crc32`, `asm_copy`, `asm_fnv`,
`asm_dot`, `asm_switch`) take 0.12 to 0.28 times QuickJS's time as typed
code, and 0.02 to 0.07 with the JIT, which compiles them at the module's
link; their recursion and calls (`asm_fib`, `asm_call_leaf`) 0.82 and
0.54, 0.22 and 0.02 with the JIT, which inlines a typed callee
(`4ae95d8b`) and calls typed code natively from the ordinary code that
drives it (`d14b7cea`), and a call through a function table 1.02, 0.08
with the JIT, which inlines its four functions behind checks of the
function (`645ecb8c`). A switch on strings past its first few cases
takes 0.05 to 0.16 times QuickJS's time, its literal cases one lookup
(`100eb7f`). An await costs a fiftieth of QuickJS's time (`async_await`
15.6 against 744 ns), and a hundred-and-twentieth with the JIT (6.25 ns):
an async function resumed by its await's job goes on in place at an
await of a value that needs no job of its own, and so does native code
since `f2dac6e0`. A generator resumed from for-of is level
(`generator_for_of` 1.02), where v0.38.0 took 1.44 times, and a for-in
over a dictionary takes 0.24 times,
where it took 1.41: its keys are made once for the dictionary's layout and
handed out by the native handlers. Calls in tail position take 0.54 to
0.60 times QuickJS's time, and a `map` callback that returns a call in
tail position 0.46, about level with one that returns an ordinary call,
0.45: such a
callback is entered directly, as any other is (`400fc19c`). A call of
`charCodeAt` whose method is read before its argument, as in
`s.charCodeAt(++i)`, is answered by the call handler from its target, as
V8's call feedback does (`b90b70c4`): `string_charcode_update` takes 0.34
times QuickJS's time. A site that calls fresh closures of two templates in
turn misses its cache at each call and retries the leaves the native call
handler answers (`ab16fd73`), and since v0.43.0 a closure's capture list
is filled directly (`648d7d30`); `closure_leaf_miss` takes 0.97 times,
where it took 1.14 in v0.42.0. A global `exec` still takes 1.30 times, as
it makes a result and a String for each match, and a sticky one 1.04;
their times and QuickJS's are within 4% of those at `f596215b`. The largest
gaps either way:

| Test | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| `set_proto_fresh` | 434 ns | 429 ns | 213 ns | 2.04x | 2.02x |
| `scope_chain` | 654 ns | 1,130 ns | 373 ns | 1.75x | 3.03x |
| `array_literal_empty` | 70.5 ns | 66.1 ns | 40.7 ns | 1.73x | 1.63x |
| `arguments_object` | 212 ns | 114 ns | 126 ns | 1.69x | 0.91x |
| `typed_u8_find` | 44.9 ns | 7.62 ns | 27.1 ns | 1.66x | 0.28x |
| `subclass_fresh` | 1,137 ns | 1,255 ns | 695 ns | 1.64x | 1.81x |
| `array_fill_down` | 136 ns | 151 ns | 85.5 ns | 1.58x | 1.77x |
| `typed_find` | 47.3 ns | 8.18 ns | 30.6 ns | 1.55x | 0.27x |
| `typed_findIndex` | 47.0 ns | 7.89 ns | 30.5 ns | 1.54x | 0.26x |
| `typed_u64_reduce` | 116 ns | 114 ns | 75.4 ns | 1.54x | 1.51x |
| `asm_fnv` | 6.71 ns | 1.31 ns | 55.4 ns | 0.12x | 0.02x |
| `json_stringify_decimals` | 35.0 ns | 36.7 ns | 330 ns | 0.11x | 0.11x |
| `string_switch_last` | 27.4 ns | 13.0 ns | 263 ns | 0.10x | 0.05x |
| `string_switch_large` | 29.3 ns | 22.0 ns | 409 ns | 0.07x | 0.05x |
| `string_switch_miss` | 17.8 ns | 12.5 ns | 265 ns | 0.07x | 0.05x |
| `regexp_search_utf16` | 690 ns | 715 ns | 13,076 ns | 0.05x | 0.05x |
| `string_switch_nonstring` | 12.3 ns | 7.31 ns | 264 ns | 0.05x | 0.03x |
| `regexp_search_i` | 671 ns | 698 ns | 21,004 ns | 0.03x | 0.03x |
| `json_parse_long` | 1,839 ns | 1,886 ns | 83,317 ns | 0.02x | 0.02x |
| `async_await` | 15.6 ns | 6.25 ns | 744 ns | 0.02x | 0.01x |

A BigInt in the int64 range is held in the value itself (`9746906`), as
QuickJS holds one that fits in a word, and so is one below 2^64 in
magnitude (`f8c3229`); a larger one is a block of no pointers, made by the
engine's own arithmetic (`f1bf681`). Short BigInts' `+`, `-`, `*` and
comparisons are native handlers: `bigint64_arith` takes 0.36 times
QuickJS's time. A larger one is made by the engine's arithmetic in Go:
`bigint256_arith` takes 1.43 times, and the extra BigInt tests 0.43 to
1.22 times, `bigint_pidigits`, `bigint_modpow`, `bigint64_xorshift` and
`bigint_toString` the slowest. The JIT makes BigInts of 64 bits natively: `bigint64_arith`
takes 0.07 times QuickJS's time with it, `bigint64_xorshift` 0.03.

The largest gaps now are:

- objects made on a prototype that is itself new -- `Object.create` of a
  fresh object, `Object.setPrototypeOf` to one, a scope chain built as
  objects, a subclass made per call and its instance -- 1.52 to 2.04
  times QuickJS's time, and with the JIT up to 3.03 times (above);
- an arguments object made and returned at each call
  (`arguments_object`), 1.69 times in the interpreter; with the JIT,
  which makes it natively and reads its length and elements natively too
  (`75459d89`, `0b2a9475`), 0.91 times;
- arrays made empty or grown downward from past their end
  (`array_literal_empty`, `array_fill_down`);
- the typed arrays' `find` and `findIndex` in the interpreter, and the
  64-bit typed arrays' reads and callbacks, whose elements are BigInts;
- the weak collections. A WeakMap holds each value on its key rather than
  in a table of its own (`2bc1620`), so that a value which refers to its
  key does not keep the key alive, as the specification requires; adding
  an entry costs more for it;
- a global `exec`, which makes a result and a String for each match, and
  a `replace` by a template with `$` (1.30 and 1.38 times).

The suite as a whole does better than the operations it is made of
because of the places go-quickjs leads by most: strings and regular
expressions over whole texts, which Go's runtime and the engine's matcher
do well, and Splay's allocation-heavy setup.

#### Where the time goes

- **Dispatching instructions.** Register code names its operands in the
  instruction, so an expression is one instruction rather than the pushes
  and pops of a stack machine: Crypto's `am3` runs 25 register
  instructions a turn where the stack form ran 34. On amd64 and arm64
  each instruction is run by a native handler that ends in a dispatch of
  its own -- the next instruction read, its handler's address loaded from
  the table, an indirect jump: four instructions -- with the interpreter's
  state pinned in machine registers across it, which Go cannot do: in Go
  every handler returns to a loop and is called again, its state stored
  and reloaded around the call. 134 of the 245 operations have a native
  handler; the rest, and every fast path that misses, go to their Go
  handler through an exit that calls it in Go's convention
  (register-interpreter.md, "Native handlers"). The six loops of simple
  instructions -- `empty_loop` and the extra tests `loop_sum`,
  `loop_arith`, `loop_locals`, `loop_elements` and `loop_props` -- take
  0.21 to 0.68 times QuickJS's time, 0.43 by their geometric mean, where
  v0.38.0, its stack interpreter and its tree tier, took 0.45 to 1.15 and
  0.75 by the mean. `int_arith` takes 0.47 times QuickJS's time and
  `float_arith` 0.36.
- **Calls.** A call's window of registers is the callee's frame: the
  caller writes the callee, the receiver and the arguments there, and
  nothing is copied. A callee the call site's cache knows is entered with
  no question asked again, and only the fields of the frame record a
  reader needs are written. Natively, a call, a construction and a return
  are handlers of their own that keep the caller's state on a native
  frame stack and never enter Go (register-interpreter.md, "Frames and
  calls"). A method call whose body needs a frame takes 34.1 ns against
  69.1 in QuickJS (`method_call`), one that only returns its argument
  12.5 against 42.7 (`method_call_leaf`), an empty function 6.79 against
  31.0 (`func_call`); with the JIT they take 10.5, 0.97 and 0.80 ns. A
  recursive call is level: `call_fib` and `call_mutual` take 0.93 and
  0.94 times QuickJS's time. A body that only returns a parameter or a
  constant, or a short pure one of numbers and upvalues, is answered at
  the call site without a frame; natively, so are a getter of `this.k`,
  `this.k.length` or `this.k[p]`, a `typeof` test, an initializer that
  stores its parameters in `this`, and a constructor that only forwards
  to one (`d54099e3`, `09409332`, `bdab5ba4`); the initializer writes its
  values at the slots, and gives the final layout, that it remembers from
  the last construction of the same layout (`8505335a`): `class_new`
  takes 0.42 times QuickJS's time. `Object.create` of a prototype alone
  is a leaf too, which the interpreter and native code call without a
  frame (`ffb23541`).
- **Property access.** Objects built the same way share a shape, as in
  QuickJS and V8, and each property read and write, global variable read
  and write, call and `instanceof` remembers where it last found what it
  looked for; a site that meets a second shape keeps up to four, natively
  for a write too (`defbf92d`), and one that keeps meeting new shapes
  reads through the realm's shared cache, as V8's megamorphic stub cache
  does, in sets of four ways (`46370076`), and the native handlers probe
  that cache and the realm's cache of additions themselves (`5916704b`),
  finding an own property of an object whose keys have an index as Go's
  lookup does (`a8c984b4`); a key some of a site's objects lack is kept
  beside the shapes that have it, and a key a chain lacks is remembered by
  the chain's cell (`6521aac5`, `18acbcb9`); a write site that keeps
  several shapes adds to each of them natively (`d44da58c`); an
  `instanceof` site keeps the constructor's prototype slot too
  (`32036a73`), and a branch on its result is the same instruction
  (`1dcf124c`), with the read of a global constructor before it too
  (`03dadba8`). A keyed access converts its key through the runtime's
  table of key strings, also in sets of four ways (`6deb2e51`), and a
  keyed store remembers the shapes and keys its site met (`f04364dd`). Two
  adjacent reads of properties share one native dispatch (`4d5d636d`). The
  native handlers check the cache where the instruction runs: `prop_read`
  takes 0.48 times QuickJS's time, `prop_write` 0.33, `global_read` 0.86,
  `global_write` 0.39, `instanceof_class` 0.25, and `mega_read` and
  `mega_add`, at sites that meet a new layout at every call, 0.74 and
  0.72. With the JIT, a read whose cache has met a fifth shape is compiled
  megamorphic, reading through the shared cache natively (`0d6e1eaa`). An
  object holds only its values, its keys in its shape, as a QuickJS object
  does (`944e2e8`).
- **Memory management.** QuickJS counts references: an object is freed the
  moment the last reference to it goes, and a cycle collector handles the
  rest. go-quickjs relies on Go's garbage collector. It traces the live heap
  concurrently and needs a write barrier on every pointer stored. The
  native handlers store a number without one, and a pointer through the
  barrier's routine only while the collector marks; an initializer's short
  run of stores checks once whether it marks (`45057224`), and native code
  keeps that flag in a register between its calls of Go (`dc7ddd31`). A
  small object's header is written in its allocation (`7890878f`), and a
  literal of two properties writes its values in place (`f10dbb36`). The
  collector does most of its work on other cores, so with cores to spare
  it costs less wall-clock time than CPU time. A program that allocates
  heavily still pays for it in CPU time: Storage and Havlak, which
  allocate most, are the least ahead. In a process of one P, where a mark
  phase lasts four times its work and the script runs under the barrier
  all that while, a runtime made with `WithGCYield` waits while the
  collector marks (`ec1bdc6e`); the figures here, with cores to spare, are
  of runtimes made without it.
- **Numbers as Values.** Outside asm.js's typed code every register holds
  a Value, so an element read and a `| 0` convert through a float where an
  int32 would do; raw registers for other code are designed and not
  built.

Where go-quickjs is ahead by most:

- **Crypto.** Its arithmetic is register code whose bitwise operators have
  forms with an immediate, and `(x + y) | 0` is one instruction, all
  native handlers:
  `crypto_am3` takes 0.71 times QuickJS's time, 0.17 with the JIT, and
  Crypto 0.47.
- **Code compiled from C to asm.js.** A validated asm.js module runs as
  typed code, its int32s and float64s raw in their registers, its heap's
  loads and stores natively, and with the JIT is compiled at its link with
  no speculation (`d8cbc918`, `5ae2317e`): Octane's zlib takes 0.19 times
  QuickJS's time, 0.06 with the JIT, and the asm.js kernels' loops 0.12 to
  0.28, 0.02 to 0.07 with it.
- **RegExp.** A pattern that contains a run of plain text every match must
  have, near where the match begins, is searched for that text first, and
  tried only where it could have been reached from -- what V8's regexp
  compiler gets from its lookahead analysis, and most of the lead here. With
  an unmodified RegExp, `replace` and `split` find their matches without
  building the arrays `exec` would return, a `replace` template without a
  `$` makes no strings of what matched, and `split` searches for each
  separator instead of trying every position. The matcher passes over
  positions where no match can begin in a loop of their own, reads a code
  unit that is a whole character without a call, and takes a greedy run of
  one character in a single step. A match whose result nothing reads makes
  no array, and a `replace` whose string is only measured makes its length
  alone. In a runtime with the JIT, a pattern is compiled to machine code
  at its second match, on amd64 and arm64, as V8's Irregexp compiles it
  (`2be0068`), and `exec`, `test` and `replace` are called from native
  code without a frame.
- **Strings built by appending.** A closure's `s += x` and a local's
  `out += esc(x)` grow the string in place, in storage with room to spare,
  rather than making a rope (`00ce03b5`): `string_build2c` takes 0.18 times
  QuickJS's time, `local_append_keep` 0.31 and `template_list` 0.35, and
  0.18 times with the JIT on the first of these, where it took 0.29 in
  v0.42.0.
- **JSON.** The 49 `json_` tests take 0.30 times QuickJS's time, and 0.31
  with the JIT, as the work is a built-in's. `JSON.parse` walks the shape
  tree as it reads, expecting the keys of the last object parsed in the same
  place, and makes each object once, at its last key. `JSON.stringify` keeps
  a layout's keys and slots from the second time it meets it (`097d71ec`).
  Numbers are read and written without strconv's general path (`baafd8e3`),
  and long strings are scanned with AVX2 or NEON where the machine has them:
  `json_parse_records` takes 0.32 times QuickJS's time,
  `json_stringify_records` 0.15 and `json_parse_long` 0.02.
- **Splay.** Its fixed work is mostly building the tree and dropping
  it. Go's allocator makes many small objects cheaply, a short string or an
  array of up to sixteen elements is one allocation with its contents, and
  dropping the tree costs nothing until the collector runs. An array
  literal of constants is not copied at all until it is written: its
  arrays share the literal's elements (`a2d9f12e`, and natively
  `15a29721`).
- **Array elements updated, walked and skipped.** `a[k] += y` and `a[k]++`
  are one instruction, `add_index`, the element updated where it is, with
  the array and the key checked once (`array_update`, 0.28 times QuickJS's
  time). A for-in over an array whose keys are its elements walks them by
  index rather than copying them into a list first (`array_for_in`, 0.20),
  and the array methods pass over a hole without looking its index up,
  where nothing up the prototype chain could have it; a write of a
  shorter length is a native handler's (`88feca00`;
  `array_hole_length_decr`, 0.18). A typed array's elements are read and
  written by native handlers for every element type but Float16
  (`typed_array_write`, 0.42, and 0.11 with the JIT).
- **`apply(this, arguments)`.** In a function whose only use of
  `arguments` is passing it to `apply` (a common way to write a class
  constructor), the arguments object is never made: the call hands on the
  frame's arguments as they were passed (`apply_args`). A constructor
  whose whole body is `this.initialize.apply(this, arguments)`, as
  RayTrace's are, is constructed by its call site as a forwarder, and
  natively, where the target is an initializer, without entering either
  frame (`746d9438`, `bdab5ba4`): `forward_construct` takes 0.20 times
  QuickJS's time, and 0.02 with the JIT. It took 0.54 at `258b4e96`, 0.23
  at `913095f4`, 0.32 at `2f05d3fc`, 0.25 at `c2dae008`, 0.24 at
  `b8c2c45f` and `b5df63ea`, 0.20 at `7f8205ec`, 0.19 at `2c758a33`, 0.21
  at `0c0bac44`, 0.20 at `976e5cc1` and 0.19 at `f596215b`, level over
  four placements of each build since `976e5cc1`.

What remains in the interpreter is mostly in Go: the operations with no
native handler and the fast paths that miss, which exit to their Go
handlers, the built-ins and the object model -- the gaps above are in
them -- and the collector. The JIT is the way past the rest: a hot
function compiled to native code dispatches nothing, which is why, with
it, the loops and calls above take from a third of the interpreter's
time down to a tenth.

[goja]: https://github.com/dop251/goja
[v8-v7]: https://github.com/mozilla/arewefastyet/tree/master/benchmarks/v8-v7
