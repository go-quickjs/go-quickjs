# Benchmarks

Every figure below was measured at `2c364272`, after v0.45.2, on an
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
go-quickjs `2c364272` gives these per-metric medians, measured on
2026-11-29. Compiler figures use five fresh processes, each running both
bundles with 500 ms per benchmark. Load figures use twenty fresh processes
per bundle, one load per process. One process runs at a time, with
30-second pauses between the five compiler rounds and between the twenty
load rounds. Each load round runs both bundles in separate processes,
alternating their order. No builds or tests ran beside them; a per-process
CPU log ran throughout; another process took more than a fifth of a CPU in
the ten seconds around the first load round, which was run again. All
other samples are included, including the first. The previous figures, at
`d735c460` on the same machine, were 21.10 and 53.26 ms to compile, 62.43
and 399.73 ms to load first, 5.04 and 13.27 compiler MB/op, 19.24 and
86.19 load MB/op and 36.79 and 103.94 MiB at the peak. The compiler's
figures are its five processes' median, which moves with them: Babel's
took 53.7 to 59.9 ms here, 52.0 to 55.3 at `d735c460`.

| Bundle | Compile | First load |
|---|---:|---:|
| Three.js | 20.89 ms | 63.21 ms |
| Babel | 56.88 ms | 407.05 ms |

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
| Three.js | 5.04 | 19.24 | 37.36 |
| Babel | 13.27 | 86.49 | 103.96 |

The `qjs` binary built without the JIT, using `CGO_ENABLED=0 go build
-pgo=off -trimpath ./cmd/qjs`, is 44,958,208 bytes for windows/amd64. The
load test binary is 43,868,160 bytes, and the compiler test binary is
10,230,272 bytes. The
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
[goja]. All three go-quickjs columns use revision `2c364272`, measured alongside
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
| Richards | 1,425 | 6,679 | 6,852 | 182 | 7.83x | 36.70x | 37.65x |
| DeltaBlue | 1,514 | 10,334 | 10,386 | 228 | 6.64x | 45.32x | 45.55x |
| Crypto | 2,366 | 9,895 | 9,914 | 113 | 20.94x | 87.57x | 87.73x |
| RayTrace | 3,941 | 14,239 | 14,273 | 274 | 14.38x | 51.97x | 52.09x |
| EarleyBoyer | 4,446 | 9,290 | 9,372 | 473 | 9.40x | 19.64x | 19.81x |
| RegExp | 2,810 | 3,941 | 4,079 | 220 | 12.77x | 17.91x | 18.54x |
| Splay | 6,845 | 9,908 | 9,779 | 962 | 7.12x | 10.30x | 10.17x |
| NavierStokes | 4,897 | 19,158 | 19,344 | 183 | 26.76x | 104.69x | 105.70x |
| **Composite score** | **3,099** | **9,539** | **9,624** | **263** | **11.78x** | **36.27x** | **36.59x** |

The runner's timed suite interval includes runtime construction, parsing,
compilation, the suite's warmups and its measured iterations, but excludes
reading the source files and the final forced garbage collection. CPU time
includes work on other threads, including the collector. These are the
go-quickjs and goja runs:

| Metric | go-quickjs JIT off | go-quickjs JIT on | go-quickjs JIT background | goja | JIT off relative to goja |
|---|---:|---:|---:|---:|---:|
| Suite wall time | 23.41 s | 20.23 s | 20.27 s | 119.36 s | 5.10x faster |
| Suite CPU time | 28.15 s | 28.64 s | 29.32 s | 160.91 s | 82.5% less |
| Total allocation | 3.74 GiB | 7.71 GiB | 7.88 GiB | 26.48 GiB | 85.9% less |

Score mode does different amounts of work as throughput changes, so the CPU
and allocation totals are not equal-work efficiency measurements. The
composite is the median of the three printed composite scores, not a
composite calculated from the workload medians.

The suite warms every workload for at least one second, then measures for at
least another second and continues until it has 32 measured iterations. All
engines evaluated the same benchmark sources and validation code.
The measured revisions were go-quickjs `2c364272`, goja `a177d211bf60`, and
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
than a fifth of a CPU during a sample. JIT on's second sample was run
again, 30 seconds after the last: another process had taken a third of a
CPU as it began. Each engine's three binaries were
byte-identical; both JIT modes used the same binary. The engine source
matched the revision above throughout measurement.

The composite samples were:

| Mode | Run 1 | Run 2 | Run 3 |
|---|---:|---:|---:|
| JIT off | 3,099 | 3,091 | 3,099 |
| JIT on | 9,539 | 9,561 | 9,449 |
| JIT background | 9,550 | 9,624 | 9,634 |
| goja | 266 | 263 | 262 |

All samples were included. The table takes the median of each workload and
of the printed composite scores independently. Background compilation's
composite was 0.89% higher than synchronous compilation's; this run does
not establish an overall throughput advantage for either compilation mode.
The previous table, at `d735c460` on the same machine, had composites of
3,109, 9,451 and 9,577 against goja's 261 (11.91x, 36.21x and 36.69x),
wall time 22.42 s against 121.68 (5.43x faster), CPU time 83.2% less and
allocation 85.9% less. Between the two the JIT is what changed, and
every workload's score is within 4% of its figure there but JIT on's
Splay, 9,908 where it scored 9,469, and JIT background's Splay, 9,779
where it scored 9,323.

## Compared with C QuickJS

Over the V8 suite as a whole, go-quickjs is well ahead of QuickJS. Its
interpreter takes 0.32 times QuickJS's time and has 2.30 times its
composite score, ahead on all eight workloads. With its JIT it takes 0.21
times QuickJS's time and scores 7.2 times as much. On the larger programs
of Octane and Are We Fast Yet the interpreter takes 0.42 and 0.64 times
QuickJS's time, and the JIT 0.26 and 0.17 times
([below](#octane-and-are-we-fast-yet)); a page React 18 renders on the
server takes 0.58 times, and 0.40 with the JIT
([below](#server-rendering)). Single operations cost about half as much,
0.48 times QuickJS's time by the geometric mean of its micro-benchmarks,
and 0.20 times with the JIT, as [the micro-benchmarks](#micro-benchmarks)
below show; the slowest of them takes 1.5 times as long.

At `2c364272`, the revision measured here, after v0.45.2, go-quickjs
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
(see its [design notes](../internal/jit/README.md); `5ae2317e`). Its
fourth stage, inlining, loops and redundancy (docs/jit-design.md, "Stage
4"), had landed at `d735c460`, where the page's previous figures were
measured. A callee is inlined by its estimated size in V8's bytecode, at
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
Since `d735c460` the stage's follow-ups have landed, the JIT's but for
two changes to the object model and a ret the register compiler adds
past the end of a function whose loop returns captured registers
(`dfb5574f`). The code for a loop is its
function's, kept by the loop's header, and the function's code compiled
from what that code had learned keeps its verdict (`4b02ab46`,
`b1668413`). A frame Go entered gives itself natively to its callee in
tail position, a callee judged slow at its entries among them
(`02fc233d`, `74f8604e`); an await gone on past in place resumes the
frame in its function's code (`9331d6e1`); a callee that keeps its
arguments is inlined in loops and jumped to in tail position
(`6dfd8f72`); a built-in's callback enters its function's code and
spends its budget, and a built-in's loop is peeled with its callback
inlined (`641d97a5`, `9553eb79`). An unmapped arguments object's
elements are written natively, an index past a call's arguments is read
natively as undefined (`367d79b0`, `d7baf16c`), and the function an
`apply(this, arguments)` calls is recorded as its site's call feedback
(`381730d7`). In the compile, a call's inlining answers are kept on its
candidate, an operation's size estimate is read from a table, and the
values Optimize leaves are numbered densely (`b605faca`, `426ee360`,
`60d81a89`). In the object model, the megamorphic
cache's fills write their chains in place, and `{}` given a prototype
takes the shape tree's layouts of such objects (`cc46e43a`,
`9fd71efa`).
The same suites ran on an AMD Ryzen 5 3600 under Windows, with Go 1.27.3
and QuickJS 2026-06-04, go-quickjs `2c364272` for all three columns, in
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
| Richards | 8.1 ms | 11.9 ms | 11.4 ms | 0.71x | 1.04x |
| DeltaBlue | 14.5 ms | 20.9 ms | 24.0 ms | 0.60x | 0.87x |
| Crypto | 155 ms | 52.0 ms | 329 ms | 0.47x | 0.16x |
| RayTrace | 64.5 ms | 50.8 ms | 142 ms | 0.46x | 0.36x |
| EarleyBoyer | 169 ms | 118 ms | 410 ms | 0.41x | 0.29x |
| RegExp | 152 ms | 131 ms | 955 ms | 0.16x | 0.14x |
| Splay | 129 ms | 87.8 ms | 500 ms | 0.26x | 0.18x |
| NavierStokes | 102 ms | 38.1 ms | 192 ms | 0.53x | 0.20x |
| **Total** | **819 ms** | **531 ms** | **2,588 ms** | **0.32x** | **0.21x** |

The suite's own scores, the median of three (higher is better):

| Workload | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| Richards | 1,406 | 6,800 | 953 | 1.48x | 7.14x |
| DeltaBlue | 1,486 | 10,433 | 836 | 1.78x | 12.48x |
| Crypto | 2,346 | 9,777 | 1,110 | 2.11x | 8.81x |
| RayTrace | 3,806 | 14,460 | 1,584 | 2.40x | 9.13x |
| EarleyBoyer | 4,472 | 9,211 | 2,164 | 2.07x | 4.26x |
| RegExp | 2,803 | 4,031 | 394 | 7.11x | 10.23x |
| Splay | 6,593 | 9,590 | 3,309 | 1.99x | 2.90x |
| NavierStokes | 4,923 | 18,957 | 2,381 | 2.07x | 7.96x |
| **Composite** | **3,041** | **9,504** | **1,321** | **2.30x** | **7.19x** |

At `d735c460` the interpreter took 0.32 times QuickJS's time over the
suite and had 2.28 times its composite score, and the JIT 0.21 and 7.07
times. The interpreter's total is 819 ms where it was 803 and its
composite level, 3,041 against 3,039: Splay takes 129 ms where it took
119, its three runs 121 to 135 where they were 116 to 121, a workload
whose fixed time is mostly the collector's and moves with it, level over
four placements of the follow-ups' tip and of the stage's base
(`47c56870`). QuickJS's total is 2,588 ms where it was 2,540, its RegExp
955 where it was 862, and its composite 1,321 where it was 1,331, so the
higher composite ratio is QuickJS's lower score. With the JIT the
composite is 1.0% higher, 9,504 against 9,408, Splay scoring 9,590 where
it scored 8,997, and the other workloads within 1.7% of their scores at
`d735c460`; the fixed total is 531 ms where it was 529. The first runs
still pay for the stage's compiles: DeltaBlue takes 20.9 ms, its runs
20.8 to 21.6, where the interpreter takes 14.5, and Richards 11.9, its
runs 11.7 to 12.6, where it took 11.6. Splay takes 87.8 ms where it took
93.9, Crypto 52.0 where it took 53.0, NavierStokes 38.1 where it took
38.4 and EarleyBoyer 118 where it took 115.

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
  and the JIT 0.30 times, where their scores are 2.30 and 7.19 times as
  high.
- The JIT's lead is much larger in the scores than in fixed time. A fixed
  run of Richards or DeltaBlue lasts a few milliseconds, and a function
  runs in the interpreter until it is hot enough to compile, so much of
  that run is spent before the JIT's code takes over: with the JIT,
  Richards takes 1.47 times the interpreter's fixed time and DeltaBlue
  1.44 (Richards' three runs with it took 12.6, 11.9 and 11.7 ms). The
  scores time warm runs, where Richards, DeltaBlue, Crypto, RayTrace and
  NavierStokes score 3.8 to 7.0 times what the interpreter does.
- Splay's lead is largest in its fixed time. That is almost all setup and
  teardown: building a tree of 8,000 nodes and dropping it, which QuickJS
  frees by counting references where Go's collector frees it later. A warm
  run, which is what the score times, is splay-tree operations, calls and
  property reads, and a new node for each insertion. Each node's payload
  holds array literals of constants, which share their elements with the
  literal until one is written, as V8's copy-on-write arrays do
  (`a2d9f12e`); its score is 1.99 times QuickJS's.
- The JIT changes least where the time is spent in Go code it calls
  rather than in the script's own: the allocation-heavy Splay, 1.45 times
  the interpreter's score, and RegExp, 1.44 times, though a runtime with
  the JIT compiles its patterns to machine code as V8's Irregexp does
  (`2be0068`). EarleyBoyer, which allocates as heavily, was 1.31 times
  the interpreter's score at `976e5cc1` and is 2.06 times, since the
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
/tmp/awfy -ssr /tmp/ssr -fetch`. The matrix also runs V8's Web Tooling
Benchmark (`-webtooling /tmp/webtooling`, `-suites webtooling`): the
tools a web developer's build runs, Babel, Prettier, TypeScript and
fifteen more, each once over inputs of its own -- warm code, seldom hot --
whose bundle `internal/cmd/v8bench/webtooling` builds at a pinned commit
and checks against its SHA-256 (AGENTS.md), as the matrix's `-fetch`
does.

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
| Richards | 3.1 ms | 5.5 ms | 4.0 ms | 0.78x | 1.38x |
| DeltaBlue | 5.2 ms | 6.7 ms | 7.8 ms | 0.67x | 0.86x |
| Crypto | 52.4 ms | 23.5 ms | 109 ms | 0.48x | 0.22x |
| RayTrace | 21.0 ms | 30.5 ms | 49.3 ms | 0.43x | 0.62x |
| EarleyBoyer | 58.9 ms | 48.0 ms | 136 ms | 0.43x | 0.35x |
| RegExp | 118 ms | 131 ms | 511 ms | 0.23x | 0.26x |
| Splay | 128 ms | 97.5 ms | 460 ms | 0.28x | 0.21x |
| NavierStokes | 41.9 ms | 20.1 ms | 68.0 ms | 0.62x | 0.30x |
| PdfJS | 184 ms | 217 ms | 378 ms | 0.49x | 0.57x |
| Mandreel | 2,506 ms | 599 ms | 3,380 ms | 0.74x | 0.18x |
| Gameboy | 395 ms | 244 ms | 463 ms | 0.85x | 0.53x |
| CodeLoad | 12.8 ms | 13.6 ms | 13.5 ms | 0.95x | 1.01x |
| Box2D | 89.0 ms | 109 ms | 153 ms | 0.58x | 0.71x |
| zlib | 1,610 ms | 514 ms | 8,363 ms | 0.19x | 0.06x |
| Typescript | 1,489 ms | 1,949 ms | 2,147 ms | 0.69x | 0.91x |
| **Total** | **7,112 ms** | **4,411 ms** | **16,810 ms** | **0.42x** | **0.26x** |

| Are We Fast Yet | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| DeltaBlue | 562 ms | 302 ms | 727 ms | 0.77x | 0.42x |
| Richards | 3,236 ms | 575 ms | 4,767 ms | 0.68x | 0.12x |
| Json | 998 ms | 230 ms | 1,362 ms | 0.73x | 0.17x |
| CD | 1,601 ms | 421 ms | 2,836 ms | 0.56x | 0.15x |
| Havlak | 3,404 ms | 1,070 ms | 4,483 ms | 0.76x | 0.24x |
| Bounce | 765 ms | 178 ms | 1,486 ms | 0.52x | 0.12x |
| List | 552 ms | 152 ms | 1,258 ms | 0.44x | 0.12x |
| Mandelbrot | 177 ms | 41.2 ms | 698 ms | 0.25x | 0.06x |
| NBody | 667 ms | 99.8 ms | 1,025 ms | 0.65x | 0.10x |
| Permute | 868 ms | 184 ms | 1,693 ms | 0.51x | 0.11x |
| Queens | 659 ms | 114 ms | 1,060 ms | 0.62x | 0.11x |
| Sieve | 567 ms | 265 ms | 1,217 ms | 0.47x | 0.22x |
| Storage | 1,509 ms | 677 ms | 1,674 ms | 0.90x | 0.40x |
| Towers | 891 ms | 168 ms | 1,565 ms | 0.57x | 0.11x |
| **Total** | **16,493 ms** | **4,487 ms** | **25,875 ms** | **0.64x** | **0.17x** |

- Octane's zlib takes 0.19 times QuickJS's time, 1,610 ms, and 0.06 times
  with the JIT, 514 ms (1,606 and 510 at `d735c460`). zlib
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
  without typed code (`5d69103e`). Since stage 4 an address of the
  heap's base and a constant, and the other pure values a loop does not
  change, are computed before the loop, and its innermost loops are
  peeled (`ddd0512c`, `32eb4cfe`). The JIT also inlines a typed callee
  into typed code, an exit inside it writing its raw slots raw
  (`4ae95d8b`, `de072cfa`), and takes a module function's result as the
  number its type says, unchecked (`a4bfc824`): `asm_call_leaf`, a call of
  a small function a turn, takes 1.52 ns with the JIT, where it took 1.49
  at `d735c460`, 5.74 at `f596215b` and 13.3 in v0.39.0. The stack JIT
  of v0.38.0 took 2,027 ms, measured in `913095f4`'s session.
- Mandreel, compiled from C++ too, is not asm.js and runs as ordinary
  register code: 2,506 ms, 0.74 times QuickJS's time, and 599 with the
  JIT (2,490 and 589 at `d735c460`). Its largest function is
  compiled at its first call, within the timed run (`d6ac45be`). Its `| 0`
  arithmetic runs as int32 instructions (`add_i32`, `add_imm_i32`, the
  bitwise operators with an immediate) and its typed arrays' elements are
  read and written by native handlers, but each element read and each `|
  0` still converts through a float: raw registers outside asm.js are
  designed and not built (register-interpreter.md, "Known limits and open
  work"). With the JIT it takes 22% less time than at `f596215b`, where
  it took 771 ms, before stage 4: it reads its globals at every branch,
  1,219 reads of a global binding's cell in its innermost loops, which
  the facts' walk now finds again where nothing between could have
  changed them (`28fa304a`), and its loops' addresses of a heap base and
  a constant are computed before them (`ddd0512c`).
- Without the JIT, go-quickjs is ahead on every benchmark of both suites,
  least on Octane's CodeLoad, which is mostly compiling: it takes 0.95
  times QuickJS's time, 12.8 ms, and 1.01 times with the JIT, where it
  took 1.01 and 1.05 at `d735c460`, QuickJS's run taking 13.5 ms where it
  took 12.7, and 1.22 and 1.37 at `258b4e96`, before the front end
  compiled to register code alone (`d6ac45be`). On Are We Fast Yet the
  interpreter is 23% ahead on DeltaBlue and 24% on Havlak, a third on
  Richards, 38% on Queens and 43% on Towers. A call's window of registers
  is the callee's frame, so nothing is copied, a frame record is written
  only where a reader needs it, and on amd64 and arm64 a call, a
  construction and a return are native handlers that never enter Go
  ([Calls](#where-the-time-goes) below). The programs that allocate most
  are the least ahead: Storage 10%, Havlak 24%. Since `d735c460` the
  interpreter's totals are level, Octane's 7,090 to 7,112 ms and Are We
  Fast Yet's 16,475 to 16,493; the follow-ups changed the JIT, and over
  four placements of their tip (`98398935`) and of the stage's base
  (`47c56870`) the interpreter's totals are within 0.3%. Octane's Splay
  took 128 ms where it took 116, its three runs 117 to 132 where they were
  104 to 133, level over the placements.
- Octane's total with the JIT is 4,411 ms where it was 4,393, and Are We
  Fast Yet's 4,487 where it was 4,530. Over four placements of the
  follow-ups' tip and of the stage's base, warm runs are 5.3% shorter on
  Octane, 9.8% on Are We Fast Yet and 5.8% on the V8 suite, where the
  stage's tip had them 4.3%, 10.2% and 5.5% shorter, and Octane's first
  and warm runs together 8.6% shorter, where they were 7.9%. On Octane,
  PdfJS takes 217 ms where it took 231, RegExp 131 where it took 139, its
  runs 129 to 143, and NavierStokes 20.1 where it took 20.9; Splay takes
  97.5 ms where it took 78.8, its runs 74.2 to 111, level over the
  placements with the stage's base, and Typescript 1,949 where it took
  1,954, its one warm run 2.2% longer than at the stage's base, at every
  placement, where it was 3.2%. On Are We Fast Yet, DeltaBlue takes 302
  ms where it took 315 and Sieve 265 where it took 306, its runs 262 to 282: Sieve's time
  with the JIT moves with where the linker places the code, 305 ms at one
  placement and 264 at another in the follow-ups' own timing
  (`6dfd8f72`), and the previous figure was the first's.
- With the JIT, Are We Fast Yet takes 0.06 to 0.42 times QuickJS's time,
  its loops of arithmetic the least, its programs that allocate most --
  DeltaBlue, Storage -- the most. Richards' three runs with the JIT took
  571 to 577 ms, where at `f596215b` they took 676, 687 and 734.
- When the stack JIT was removed, its timing had the register JIT slower
  than the stack JIT just before it on Octane's RayTrace (+7.6%) and
  CodeLoad (+25%) and on Are We Fast Yet's Json (+8.2%), Permute (+7.0%)
  and Queens (+6.3%) (docs/performance-plan.md, "The register JIT's
  remaining gaps"). Against the stack JIT's figures at `acffb1aa` (270,
  227 and 119 ms), Json is 15% shorter, 230 ms, Permute 19% shorter, 184,
  and Queens 4% shorter, 114 ms, its runs 112 to 118; CodeLoad took 14.2
  ms then and takes 13.6. RayTrace takes 30.5 ms, its runs with the JIT
  30.4 to 30.7 ms, where they took 33.7 to 34.3 at `f596215b`.
- On eight of Octane's fifteen the JIT is behind the interpreter:
  Richards (77% behind), RayTrace (45%), Typescript (31%), DeltaBlue
  (29%), Box2D (22%), PdfJS (18%), RegExp (11%) and CodeLoad (6%).
  Octane's fixed work is one run of each benchmark, so compiling counts,
  and the code runs in the interpreter until it is hot; a runtime with the
  JIT keeps the frames the plain interpreter's calls and constructions do
  without. The JIT's figures at `d735c460` were Richards 5.5 ms, DeltaBlue
  6.6, RayTrace 30.5, Typescript 1,954, PdfJS 231 and RegExp 139.

### Server rendering

The ssr suite renders a page with React 18's own builds, as a host behind
a web server does for each request: Render is one runtime rendering the
page again and again, FirstRender five fresh runtimes, each loading React
and rendering once. The same matrix, the median of three fresh-process
runs (lower is better):

| ssr | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| Render | 1,094 ms | 748 ms | 1,871 ms | 0.58x | 0.40x |
| FirstRender | 155 ms | 242 ms | | | |

Render took 0.56 and 0.46 times QuickJS's time at `d735c460`, 1,089 and
883 ms, and FirstRender 153 and 246 ms. Render took 1,094 ms here, its
three runs 1,093 to 1,096 ms, and 748 with the JIT, its runs 740 to 753;
QuickJS took 1,871 ms where it took 1,930. With the JIT Render is 15%
shorter, and over four placements of the follow-ups' tip and of the
stage's base its warm runs 15.7% shorter, where the stage's tip had them
1.4% shorter. A callee that keeps its arguments is now inlined in loops
and jumped to in tail position (`6dfd8f72`): the render's exits at its
calls in tail position went from 4,492 a run to 186, its exits to Go from
4,838 to 311;
and a callback a built-in calls from Go enters its function's code where
the interpreter ran it at every call, 6,332 such calls a run
(`641d97a5`). FirstRender is 155 and 242 ms. Since `f596215b` a run that
ends at a call in tail position spends its function's budget
(`75194102`): React's components -- Price, Tags, Reviews, Nav -- end
their runs in `return f(...)`, never began their budgets, and were called
through Go by their native callers at every call.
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
all three at `2c364272`, and the figure is the fastest of three runs. The
runners' micro mode does this, from a copy of the file kept in `internal/v8bench`, and
the matrix above runs it. `sort_bench` is left out: it reports a run's time
over its fastest sort, not the time of an operation. Over the other 71 tests
go-quickjs takes 0.48 times QuickJS's time by the geometric mean, where it
took 0.49 at `d735c460` (0.484 and 0.485), and v0.38.0, the stack design,
0.79 in `913095f4`'s session: it is slower on 6, faster on 64, and within
5% on the other one. With the JIT it takes 0.20 times QuickJS's time,
where it took 0.21 at `d735c460` (0.205 both), slower on 2, faster on 66
and within 5% on 3.
The table has the interpreter's largest gaps either way:

| Test | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| `weak_map_delete` | 373 ns | 422 ns | 250 ns | 1.49x | 1.69x |
| `bigint256_arith` | 182 ns | 120 ns | 125 ns | 1.45x | 0.95x |
| `weak_map_set` | 132 ns | 94.5 ns | 92.6 ns | 1.43x | 1.02x |
| `int_to_string` | 57.3 ns | 42.7 ns | 48.8 ns | 1.18x | 0.88x |
| `date_parse` | 979 ns | 990 ns | 835 ns | 1.17x | 1.18x |
| `func_closure_call` | 35.8 ns | 2.04 ns | 32.0 ns | 1.12x | 0.06x |
| `regexp_utf16` | 257 ns | 255 ns | 259 ns | 0.99x | 0.98x |
| `array_prop_create` | 14.1 ns | 10.4 ns | 15.3 ns | 0.92x | 0.68x |
| `map_delete` | 259 ns | 195 ns | 286 ns | 0.91x | 0.68x |
| `float_toFixed` | 146 ns | 116 ns | 163 ns | 0.90x | 0.71x |
| `global_func_call` | 8.08 ns | 0.84 ns | 32.5 ns | 0.25x | 0.03x |
| `prop_update` | 2.81 ns | 1.78 ns | 11.6 ns | 0.24x | 0.15x |
| `array_length_decr` | 13.1 ns | 9.72 ns | 59.7 ns | 0.22x | 0.16x |
| `func_call` | 6.74 ns | 0.81 ns | 30.9 ns | 0.22x | 0.03x |
| `array_for_in` | 15.3 ns | 11.5 ns | 76.4 ns | 0.20x | 0.15x |
| `string_build2c` | 26.2 ns | 25.3 ns | 143 ns | 0.18x | 0.18x |
| `array_hole_length_decr` | 12.7 ns | 9.94 ns | 70.5 ns | 0.18x | 0.14x |
| `array_for_of` | 7.26 ns | 4.67 ns | 45.9 ns | 0.16x | 0.10x |
| `array_slice` | 4.16 ns | 4.39 ns | 27.2 ns | 0.15x | 0.16x |
| `prop_clone` | 9.74 ns | 9.95 ns | 78.0 ns | 0.12x | 0.13x |

Of the gaps the stack design had, the largest are gone: in v0.38.0,
measured in `913095f4`'s session, `array_prop_create` took 2.25 times
QuickJS's time and takes 0.92, `global_read` 1.79 and 0.85, `array_read`
1.41 and 0.87, `empty_do_loop` 1.34 and 0.51.

The JIT does the most for a test that is a loop of arithmetic, locals,
property reads and writes, array elements and calls: `prop_read` takes
0.78 ns with it, `func_call` 0.81 ns, a fifth of the interpreter's time
or less. A test whose time is a built-in function's work runs much as it
does in the interpreter: regular expressions, `array_slice`, and the
conversions between numbers and strings. An object a function makes and
drops need not be made at all, even where it crosses a merge or goes round
a loop, as in `sum = sum.add(v)`: it is made only where it escapes, by
partial escape analysis, as in Graal (`41575a42`). `escape_accumulate`
and `carried_short` take 0.04 and 0.02 times QuickJS's time with the JIT,
and 0.49 and 0.48 without it. Code that keeps its objects gains nothing
from this, and the suites above hardly move for it.

The interpreter has gained more than the JIT, so some tests run slower
with the JIT than without it. In the run made for this page, 2 of these
71 took 7% or more longer with the JIT, the two of `d735c460`'s run:
`weak_map_delete` and `string_build_large1`. Of the extra tests below
that QuickJS runs, 21 did, as at `d735c460`: two of the async tests and
`generator_delegate`, a spread call, an object rest and a large object's
spread, four sorts of typed arrays, a global `match`, `Object.create` of
a fresh object, a literal on a fresh prototype, a scope chain built as
objects, a class and a subclass made per call, a construction that reads
`new.target`, and four JSON tests: of new layouts parsed and stringified,
getters and a prototype changed between calls; no longer an array filled
downward, a `map` callback's call in tail position with its arguments,
nor JSON's small objects.

Since `d735c460` the gains are the JIT's. Over the 427 tests both builds
ran, by the geometric mean, the interpreter's figures are 1.002 times
theirs at `d735c460`, and the JIT's 0.999 times. A frame Go entered gives
itself natively to a callee in tail position judged slow at its entries
(`74f8604e`): with the JIT `tail_mutual` takes 9.01 ns where it took
15.0. The function an `apply(this, arguments)` calls is its site's call
feedback (`381730d7`): `forward_call0`, `forward_call2` and
`forward_call6` take 2.19, 1.92 and 2.48 ns where they took 2.84, 2.94
and 3.56, their forwarders inlined into the loops' code. A sparse array's
element is stored by Go from native code, which left at each such store
(`20a79f74`): `array_fill_down` takes 94.3 ns where it took 151. An await
gone on past in place resumes its frame in its function's code
(`9331d6e1`): `async_await` takes 4.84 ns where it took 6.25. The
function's code keeps the verdict its loop's code reached (`b1668413`):
`json_parse_small` takes 445 ns where it took 508, its calls of
`JSON.parse` the interpreter's again. And the megamorphic cache's fills
write their chains in place (`cc46e43a`): `scope_chain` takes 982 ns
where it took 1,130, `object_create_fresh` 418 where it took 493 and
`proto_literal_fresh` 248 where it took 288.

Some of these tests depend on where the linker places the code more than
on the code. The layout lock keeps the interpreter's hot code where it
measured best, but the code between its anchors, the Go handlers after the
loop and the closures still move with every change to the package, and a
change of a few per cent in one of these tests is not by itself a change in
the engine. A pad that grows past a page moves everything after it 4 KB,
every offset modulo 4 KB the same (docs/optimizing.md, "The layout
lock"). Each round's changes are followed by the lock's pads written
anew, as this one's were (`31b34a6b`).

The rows 7% or more slower than at `d735c460` in the matrix's run are
all the JIT's; none is the interpreter's. The follow-ups' own timing,
over four placements of their tip (`98398935`) and of the stage's base
(`47c56870`) at a fixed base, and the commits since, give what is known
of each; none was bisected for this page:

- `typed_u16_reduce` takes 5.76 ns where it took 5.25: one of the
  callbacks' tests whose first round now reaches the code for its loop a
  check later, a fifth to a quarter later into the round, 6.2% slower
  than the stage's base at every placement. Stage 5's baseline tier is
  what keeps a first run from waiting for optimizing compiles.
- `json_stringify_proto_changes` takes 907 ns where it took 832, 2.0%
  slower than the stage's base at every placement. Not traced.
- `set_proto_fresh` takes 462 ns where it took 429. `{}` given a
  prototype now takes the shape tree's layouts of such objects
  (`9fd71efa`), which takes the test alone from 442 to 398 ns; run after
  the tests before it, as here, it is level, 460 against 463.
- `object_spread_large` takes 210 ns where it took 180,
  `html_escape_plain` 103 where it took 90.1, `upvalue_short_append` 70.5
  where it took 62.0, `string_slice` 69.1 where it took 62.5,
  `append_keep_each` 54.1 where it took 49.0, `append_keep_pair` 55.0
  where it took 50.4, `array_push_args3` 28.3 where it took 25.9,
  `string_concat` 110 where it took 102, `for_in_nested` 16.0 where it
  took 14.8, `bigint1024_arith` 142 where it took 132 and `call_cross`
  1.24 where it took 1.14. Over the placements each is level with the
  stage's base or faster, none slower at every placement;
  `upvalue_short_append`, slower at every placement in the timing of the
  commit that showed it (`cc46e43a`), was level timed alone, and
  `append_keep_pair`'s counts were the same at the commit that showed it
  (`b1668413`). These are where the linker put the code, not the code.

The suites' rows slower than at `d735c460` are Splay's, which spends
most of its fixed time in the collector: in the V8 suite 129 ms where it
took 119, in Octane 128 where it took 116, and with the JIT in Octane
97.5 where it took 78.8, its three runs 74.2 to 111. Each is level over
the placements with the stage's base.

The rows `d735c460`'s page left slower, with its figures in brackets:

- with the JIT `scope_chain` takes 982 ns (1,130), `object_create_fresh`
  418 (493) and `proto_literal_fresh` 248 (288), above, the fill now made
  in place; and `set_proto_fresh` 462 (429), and 439 in the interpreter
  (434), above;
- with the JIT `tail_mutual` takes 9.01 ns (15.0), `async_await` 4.84
  (6.25) and `json_parse_small` 445 (508), above; `generator_busy` 5.55
  (6.04), `array_map_tail_args` 262 (267) and `bigint_toString` 405
  (426);
- with the JIT `upvalue_sum` takes 4.51 ns (4.52), its loop's code
  reading and writing the captured variable through its cell at every
  use; and the callbacks' tests are where they were, `typed_some` 7.78
  (8.40), `typed_find` 8.24 (8.18), `typed_findIndex` 7.68 (7.89),
  `typed_every` 6.25 (6.28), `typed_u8_filter` 36.0 (35.4), `array_some`
  9.81 (9.88), `array_every_upvalue` 9.17 (9.14) and `array_sort` 263
  (256), their first round waiting for the code for their loop: stage 5;
- with the JIT `array_pop` takes 10.5 ns (12.0) and `string_at_local`
  7.01 (6.95); in the interpreter `object_spread_large` 183 (196),
  `has_own_method_hit` 82.3 (82.2), `string_repeat` 84.4 (84.4) and
  `string_indexOf` 98.9 (99.3).

The rows earlier pages left slower or open, with `d735c460`'s figures and
`f596215b`'s in brackets:

- with the JIT `typed_i64_sort` takes 401 ns (383, 424), and
  `string_repeat` 66.9 (63.9, 65.6);
- with the JIT `class_factory` takes 1,220 ns (1,279, 1,283),
  `array_push_args5` 42.2 (42.6, 41.8), `array_push_args5_single` 55.1
  (53.7, 53.7) and `json_parse_duplicates` 449 (456, 529);
- `weak_map_set` takes 132 ns (133, 130), `dataview_read` 55.5 (56.2,
  65.7) and `dataview_write` 64.1 (64.7, 66.5), and with the JIT
  `object_spread_large` 210 (180, 218), above;
- `async_chain` takes 1,540 ns (1,525, 1,463) and `async_generator` 704
  (707, 699), and with the JIT `async_chain` 1,617 (1,618, 1,633);
- `int_to_string` takes 57.3 ns (56.9, 56.8) and `bigint256_arith` 182
  (180, 180); with the JIT `append_pair_read` 30.2 (30.4, 32.4) and
  `html_escape_plain` 103 (90.1, 109), above;
- with the JIT `string_indexOf` and `string_concat` take 67.1 and 110 ns
  (69.8 and 102, 67.0 and 98.5), `array_some` 9.81 (9.88, 9.14), and
  `has_own_call_for_in` 63.2 (61.4, 59.5); `string_trim` 63.1 (63.4,
  60.5), and 80.3 without the JIT (78.2, 74.6);
- `json_stringify_decimals` takes 35.2 ns (35.0, 34.7),
  `json_stringify_ints` 25.4 (25.0, 25.1), and with the JIT
  `json_stringify_unique` 117 (117, 116);
- `string_indexOf` takes 98.9 ns (99.3, 92.8), `forward_construct` 74.6
  (73.6, 71.8), `array_indexOf` 98.9 (100, 105), `json_stringify_strings`
  30.0 (30.1, 30.5), and with the JIT `array_indexOf` 95.7 (90.9, 98.4);
- `json_stringify_dict` takes 79.5 ns (79.0, 80.2) and
  `string_starts_with` 67.2 (67.4, 67.9); with the JIT `string_template`
  164 (161, 170), `string_code_point_at` 5.41 (5.28, 5.22),
  `has_own_call_miss` 52.5 (52.1, 54.0) and `string_from_code_point`
  75.0 (75.4, 73.2);
- `generator_next` takes 103 ns (104, 101), and 60.1 with the JIT (59.8,
  62.6), and `array_literal_empty` 72.9 (70.5, 71.4);
- Are We Fast Yet's Storage takes 1,509 ms (1,520, 1,473), and 677 with
  the JIT (664, 702).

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
go-quickjs takes 0.51 times its time, and 0.20 times with the JIT (0.508
and 0.199), where it took 0.506 and 0.199 at `d735c460`, and v0.38.0
0.70 and 0.30 over its 313; leaving out the JSON tests, 0.55 and 0.19,
as at `d735c460`. The asm.js
kernels' loops (`asm_adler`, `asm_crc32`, `asm_copy`, `asm_fnv`,
`asm_dot`, `asm_switch`) take 0.12 to 0.28 times QuickJS's time as typed
code, and 0.02 to 0.07 with the JIT, which compiles them at the module's
link; their recursion and calls (`asm_fib`, `asm_call_leaf`) 0.80 and
0.54, 0.22 and 0.02 with the JIT, which inlines a typed callee
(`4ae95d8b`) and calls typed code natively from the ordinary code that
drives it (`d14b7cea`), and a call through a function table 1.02, 0.08
with the JIT, which inlines its four functions behind checks of the
function (`645ecb8c`). A switch on strings past its first few cases
takes 0.05 to 0.16 times QuickJS's time, its literal cases one lookup
(`100eb7f`). An await costs a fiftieth of QuickJS's time (`async_await`
15.4 against 749 ns), and a hundred-and-fiftieth with the JIT (4.84 ns):
an async function resumed by its await's job goes on in place at an
await of a value that needs no job of its own, and so does native code
since `f2dac6e0`, which since `9331d6e1` the JIT takes for a resumption,
the frame going on in its function's code. A generator resumed from
for-of is level (`generator_for_of` 1.02), where v0.38.0 took 1.44 times,
and a for-in over a dictionary takes 0.23 times, where it took 1.41: its
keys are made once for the dictionary's layout and handed out by the
native handlers. Calls in tail position take 0.55 to
0.61 times QuickJS's time, and a `map` callback that returns a call in
tail position 0.46, level with one that returns an ordinary call,
0.46: such a
callback is entered directly, as any other is (`400fc19c`). A call of
`charCodeAt` whose method is read before its argument, as in
`s.charCodeAt(++i)`, is answered by the call handler from its target, as
V8's call feedback does (`b90b70c4`): `string_charcode_update` takes 0.34
times QuickJS's time. A site that calls fresh closures of two templates in
turn misses its cache at each call and retries the leaves the native call
handler answers (`ab16fd73`), and since v0.43.0 a closure's capture list
is filled directly (`648d7d30`); `closure_leaf_miss` takes 0.97 times,
where it took 1.14 in v0.42.0. A global `exec` still takes 1.31 times, as
it makes a result and a String for each match, and a sticky one 1.01;
their times and QuickJS's are within 3% of those at `d735c460`. The
largest gaps either way:

| Test | go-quickjs | go-quickjs JIT | QuickJS | go-quickjs / QuickJS | JIT / QuickJS |
|---|---:|---:|---:|---:|---:|
| `set_proto_fresh` | 439 ns | 462 ns | 213 ns | 2.06x | 2.17x |
| `array_literal_empty` | 72.9 ns | 66.0 ns | 40.4 ns | 1.80x | 1.64x |
| `scope_chain` | 656 ns | 982 ns | 375 ns | 1.75x | 2.62x |
| `arguments_object` | 213 ns | 117 ns | 124 ns | 1.71x | 0.94x |
| `typed_u8_find` | 45.6 ns | 7.74 ns | 27.1 ns | 1.68x | 0.29x |
| `subclass_fresh` | 1,147 ns | 1,262 ns | 686 ns | 1.67x | 1.84x |
| `array_fill_down` | 136 ns | 94.3 ns | 87.2 ns | 1.56x | 1.08x |
| `typed_find` | 47.6 ns | 8.24 ns | 31.0 ns | 1.53x | 0.27x |
| `typed_u64_reduce` | 115 ns | 106 ns | 75.5 ns | 1.52x | 1.41x |
| `object_create_fresh` | 343 ns | 418 ns | 226 ns | 1.52x | 1.85x |
| `asm_fnv` | 6.67 ns | 1.33 ns | 54.8 ns | 0.12x | 0.02x |
| `string_switch_last` | 27.4 ns | 13.2 ns | 262 ns | 0.10x | 0.05x |
| `json_stringify_decimals` | 35.2 ns | 36.8 ns | 336 ns | 0.10x | 0.11x |
| `string_switch_large` | 29.3 ns | 22.2 ns | 404 ns | 0.07x | 0.06x |
| `string_switch_miss` | 17.5 ns | 12.5 ns | 265 ns | 0.07x | 0.05x |
| `regexp_search_utf16` | 684 ns | 721 ns | 13,328 ns | 0.05x | 0.05x |
| `string_switch_nonstring` | 12.2 ns | 7.49 ns | 266 ns | 0.05x | 0.03x |
| `regexp_search_i` | 677 ns | 720 ns | 21,205 ns | 0.03x | 0.03x |
| `json_parse_long` | 1,845 ns | 1,917 ns | 83,975 ns | 0.02x | 0.02x |
| `async_await` | 15.4 ns | 4.84 ns | 749 ns | 0.02x | 0.01x |

A BigInt in the int64 range is held in the value itself (`9746906`), as
QuickJS holds one that fits in a word, and so is one below 2^64 in
magnitude (`f8c3229`); a larger one is a block of no pointers, made by the
engine's own arithmetic (`f1bf681`). Short BigInts' `+`, `-`, `*` and
comparisons are native handlers: `bigint64_arith` takes 0.36 times
QuickJS's time. A larger one is made by the engine's arithmetic in Go:
`bigint256_arith` takes 1.45 times, and the extra BigInt tests 0.43 to
1.22 times, `bigint_pidigits`, `bigint_modpow`, `bigint64_xorshift` and
`bigint_toString` the slowest. The JIT makes BigInts of 64 bits natively: `bigint64_arith`
takes 0.07 times QuickJS's time with it, `bigint64_xorshift` 0.03.

The largest gaps now are:

- objects made on a prototype that is itself new -- `Object.create` of a
  fresh object, `Object.setPrototypeOf` to one, a scope chain built as
  objects, a subclass made per call and its instance -- 1.52 to 2.06
  times QuickJS's time, and with the JIT up to 2.62 times, where it was
  3.03 at `d735c460` (above);
- an arguments object made and returned at each call
  (`arguments_object`), 1.71 times in the interpreter; with the JIT,
  which makes it natively and reads its length and elements natively too
  (`75459d89`, `0b2a9475`), 0.94 times;
- arrays made empty or grown downward from past their end
  (`array_literal_empty`, `array_fill_down`), 1.80 and 1.56 times; with
  the JIT `array_fill_down` takes 1.08 times, where it took 1.77 at
  `d735c460` (above);
- the typed arrays' `find` and `findIndex` in the interpreter, and the
  64-bit typed arrays' reads and callbacks, whose elements are BigInts;
- the weak collections. A WeakMap holds each value on its key rather than
  in a table of its own (`2bc1620`), so that a value which refers to its
  key does not keep the key alive, as the specification requires; adding
  an entry costs more for it;
- a global `exec`, which makes a result and a String for each match, and
  a `replace` by a template with `$` (1.31 and 1.38 times).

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
  0.21 to 0.67 times QuickJS's time, 0.42 by their geometric mean, where
  v0.38.0, its stack interpreter and its tree tier, took 0.45 to 1.15 and
  0.75 by the mean. `int_arith` takes 0.47 times QuickJS's time and
  `float_arith` 0.35.
- **Calls.** A call's window of registers is the callee's frame: the
  caller writes the callee, the receiver and the arguments there, and
  nothing is copied. A callee the call site's cache knows is entered with
  no question asked again, and only the fields of the frame record a
  reader needs are written. Natively, a call, a construction and a return
  are handlers of their own that keep the caller's state on a native
  frame stack and never enter Go (register-interpreter.md, "Frames and
  calls"). A method call whose body needs a frame takes 34.1 ns against
  69.7 in QuickJS (`method_call`), one that only returns its argument
  12.3 against 42.7 (`method_call_leaf`), an empty function 6.74 against
  30.9 (`func_call`); with the JIT they take 10.5, 0.97 and 0.81 ns. A
  recursive call is level: `call_fib` and `call_mutual` take 0.94 and
  0.93 times QuickJS's time. A body that only returns a parameter or a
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
  takes 0.48 times QuickJS's time, `prop_write` 0.34, `global_read` 0.85,
  `global_write` 0.39, `instanceof_class` 0.26, and `mega_read` and
  `mega_add`, at sites that meet a new layout at every call, 0.73 and
  0.73. With the JIT, a read whose cache has met a fifth shape is compiled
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
  all that while, a runtime waits while the collector marks
  (`WithGCYield(true)`, and by default unless its waits find another
  goroutine wanting the CPU); the figures here, with cores to spare, are of
  runtimes that never wait.
- **Numbers as Values.** Outside asm.js's typed code every register holds
  a Value, so an element read and a `| 0` convert through a float where an
  int32 would do; raw registers for other code are designed and not
  built.

Where go-quickjs is ahead by most:

- **Crypto.** Its arithmetic is register code whose bitwise operators have
  forms with an immediate, and `(x + y) | 0` is one instruction, all
  native handlers:
  `crypto_am3` takes 0.70 times QuickJS's time, 0.16 with the JIT, and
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
  `json_parse_records` takes 0.33 times QuickJS's time,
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
  (`typed_array_write`, 0.41, and 0.10 with the JIT).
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
  at `0c0bac44`, 0.20 at `976e5cc1`, 0.19 at `f596215b` and 0.20 at
  `d735c460`, level over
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
