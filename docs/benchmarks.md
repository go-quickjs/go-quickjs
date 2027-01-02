# Benchmarks

Every figure here was measured at `f5166d99` (v0.51.0) on 2027-01-02, on
an AMD Ryzen 5 3600 under Windows 10 with Go 1.27.3, against C QuickJS
2026-06-04 and goja `a177d211bf60` ([how](#how-these-were-measured)). How
the engine gets there is in [register-interpreter.md](register-interpreter.md),
[the JIT's design](../internal/jit/README.md) and [jit-design.md](jit-design.md).

**go-quickjs** is the default, the register interpreter. **JIT** is a
build with `-tags quickjs_jit` compiling on the runtime's goroutine
(`WithJITBackground(false)`); **JIT background** compiles on others, as
`WithJIT` and `qjs --jit` do by default where GOMAXPROCS is more than 1.
The JIT is optional and experimental.

## Summary

Against C QuickJS, for the same fixed work, go-quickjs takes 0.26 times
QuickJS's time over the V8 suite, 0.36 over Octane, 0.50 over Are We Fast
Yet, 0.45 over the Web Tooling Benchmark and 0.43 for a React server
render. With the JIT in the background those are 0.15, 0.19, 0.11, 0.46
and 0.20. QuickJS's own micro-benchmarks take 0.32 times its time by the
geometric mean (0.11 with the JIT in the background), and ours, of what
they leave out, 0.41 (0.15). Against goja, the V8 suite's composite score
is 14.6 times goja's, and 66.8 times with the JIT in the background.

The JIT gains least, and can lose, where code is warm rather than hot and
each function runs a few times: Web Tooling's tools, Octane's short
benchmarks and a fresh runtime's first render. A few operations are
slower than in QuickJS ([below](#micro-benchmarks)).

## V8 version 7 benchmark suite

The [V8 suite, version 7][v8-v7], as AreWeFastYet publishes it, against
[goja], another pure-Go engine: each workload's score and the composite
(higher is better), the median of three fresh processes.

| Workload | go-quickjs | JIT | JIT background | goja | go-quickjs / goja | JIT / goja | JIT background / goja |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 1,823 | 14,972 | 15,462 | 178 | 10.24x | 84.11x | 86.87x |
| DeltaBlue | 1,990 | 20,953 | 20,761 | 226 | 8.81x | 92.71x | 91.86x |
| Crypto | 2,544 | 13,793 | 13,840 | 112 | 22.71x | 123.15x | 123.57x |
| RayTrace | 6,914 | 33,743 | 35,075 | 294 | 23.52x | 114.77x | 119.30x |
| EarleyBoyer | 7,661 | 19,986 | 19,296 | 502 | 15.26x | 39.81x | 38.44x |
| RegExp | 3,043 | 11,160 | 10,946 | 232 | 13.12x | 48.10x | 47.18x |
| Splay | 6,707 | 11,507 | 11,797 | 893 | 7.51x | 12.89x | 13.21x |
| NavierStokes | 5,674 | 25,796 | 25,796 | 187 | 30.34x | 137.95x | 137.95x |
| **Composite** | **3,881** | **17,454** | **17,689** | **265** | **14.65x** | **65.86x** | **66.75x** |

The composite is the median of the three printed composites. A faster
engine does more work in score mode, so the totals below are not
equal-work figures; CPU time includes the collector's threads:

| Metric | go-quickjs | JIT | JIT background | goja | go-quickjs against goja |
|---|---:|---:|---:|---:|---:|
| Wall time | 21.4 s | 20.2 s | 20.2 s | 116.5 s | 5.46x faster |
| CPU time | 21.5 s | 20.4 s | 20.9 s | 147.1 s | 85.4% less |
| Allocated | 0.11 GiB | 0.35 GiB | 0.45 GiB | 25.97 GiB | 99.6% less |

## Compared with C QuickJS

Milliseconds for the same fixed work, the median of three fresh processes
(lower is better). The V8 suite's fixed work is each workload's setup,
runs and teardown, three times in a process:

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 6.6 ms | 9.4 ms | 12.5 ms | 11.4 ms | 0.58x | 0.82x | 1.10x |
| DeltaBlue | 12.4 ms | 24.3 ms | 17.4 ms | 24.0 ms | 0.52x | 1.01x | 0.72x |
| Crypto | 142 ms | 40.7 ms | 39.8 ms | 330 ms | 0.43x | 0.12x | 0.12x |
| RayTrace | 38.1 ms | 29.4 ms | 27.2 ms | 142 ms | 0.27x | 0.21x | 0.19x |
| EarleyBoyer | 101 ms | 60.7 ms | 56.6 ms | 398 ms | 0.25x | 0.15x | 0.14x |
| RegExp | 139 ms | 110 ms | 97.5 ms | 863 ms | 0.16x | 0.13x | 0.11x |
| Splay | 91.8 ms | 64.7 ms | 71.9 ms | 494 ms | 0.19x | 0.13x | 0.15x |
| NavierStokes | 83.3 ms | 33.7 ms | 30.4 ms | 186 ms | 0.45x | 0.18x | 0.16x |
| **Total** | **633 ms** | **394 ms** | **374 ms** | **2,477 ms** | **0.26x** | **0.16x** | **0.15x** |

The suite's own scores, which time warm runs only, the median of three
(higher is better):

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 1,823 | 14,972 | 15,462 | 936 | 1.95x | 16.00x | 16.52x |
| DeltaBlue | 1,990 | 20,953 | 20,761 | 822 | 2.42x | 25.49x | 25.26x |
| Crypto | 2,544 | 13,793 | 13,840 | 1,092 | 2.33x | 12.63x | 12.67x |
| RayTrace | 6,914 | 33,743 | 35,075 | 1,546 | 4.47x | 21.83x | 22.69x |
| EarleyBoyer | 7,661 | 19,986 | 19,296 | 2,142 | 3.58x | 9.33x | 9.01x |
| RegExp | 3,043 | 11,160 | 10,946 | 431 | 7.06x | 25.89x | 25.40x |
| Splay | 6,707 | 11,507 | 11,797 | 3,268 | 2.05x | 3.52x | 3.61x |
| NavierStokes | 5,674 | 25,796 | 25,796 | 2,419 | 2.35x | 10.66x | 10.66x |
| **Composite** | **3,881** | **17,454** | **17,689** | **1,315** | **2.95x** | **13.27x** | **13.45x** |

The composite is the median of the three printed composites: 2.95, 13.27
and 13.45 times QuickJS's.

### Octane and Are We Fast Yet

Octane 2.0 adds larger programs to the V8 suite's, zlib and Mandreel
compiled from C and C++; its fixed work is one run of each, so compiling
counts. Are We Fast Yet's benchmarks are written alike in every language.

| Octane | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 2.6 ms | 5.4 ms | 5.9 ms | 3.9 ms | 0.67x | 1.38x | 1.51x |
| DeltaBlue | 4.4 ms | 8.6 ms | 6.4 ms | 7.8 ms | 0.56x | 1.10x | 0.82x |
| Crypto | 48.4 ms | 19.3 ms | 14.8 ms | 111 ms | 0.44x | 0.17x | 0.13x |
| RayTrace | 12.7 ms | 20.0 ms | 18.3 ms | 50.7 ms | 0.25x | 0.39x | 0.36x |
| EarleyBoyer | 39.8 ms | 32.3 ms | 29.1 ms | 139 ms | 0.29x | 0.23x | 0.21x |
| RegExp | 106 ms | 85.2 ms | 79.8 ms | 478 ms | 0.22x | 0.18x | 0.17x |
| Splay | 95.2 ms | 70.2 ms | 70.2 ms | 492 ms | 0.19x | 0.14x | 0.14x |
| NavierStokes | 31.1 ms | 19.4 ms | 15.5 ms | 67.4 ms | 0.46x | 0.29x | 0.23x |
| PdfJS | 164 ms | 161 ms | 140 ms | 380 ms | 0.43x | 0.42x | 0.37x |
| Mandreel | 1,976 ms | 544 ms | 504 ms | 3,382 ms | 0.58x | 0.16x | 0.15x |
| Gameboy | 299 ms | 228 ms | 181 ms | 464 ms | 0.64x | 0.49x | 0.39x |
| CodeLoad | 10.8 ms | 14.8 ms | 12.3 ms | 12.9 ms | 0.84x | 1.15x | 0.95x |
| Box2D | 77.1 ms | 110 ms | 71.8 ms | 156 ms | 0.50x | 0.71x | 0.46x |
| zlib | 1,587 ms | 451 ms | 481 ms | 8,357 ms | 0.19x | 0.05x | 0.06x |
| Typescript | 1,376 ms | 1,641 ms | 1,275 ms | 2,137 ms | 0.64x | 0.77x | 0.60x |
| **Total** | **6,070 ms** | **3,696 ms** | **3,181 ms** | **16,825 ms** | **0.36x** | **0.22x** | **0.19x** |

| Are We Fast Yet | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| DeltaBlue | 441 ms | 207 ms | 214 ms | 752 ms | 0.59x | 0.28x | 0.28x |
| Richards | 2,570 ms | 378 ms | 374 ms | 4,806 ms | 0.53x | 0.08x | 0.08x |
| Json | 848 ms | 156 ms | 150 ms | 1,349 ms | 0.63x | 0.12x | 0.11x |
| CD | 1,282 ms | 230 ms | 241 ms | 2,826 ms | 0.45x | 0.08x | 0.09x |
| Havlak | 2,525 ms | 685 ms | 737 ms | 4,362 ms | 0.58x | 0.16x | 0.17x |
| Bounce | 612 ms | 99.0 ms | 99.9 ms | 1,479 ms | 0.41x | 0.07x | 0.07x |
| List | 439 ms | 105 ms | 109 ms | 1,238 ms | 0.35x | 0.09x | 0.09x |
| Mandelbrot | 161 ms | 41.0 ms | 41.6 ms | 687 ms | 0.23x | 0.06x | 0.06x |
| NBody | 503 ms | 54.3 ms | 56.7 ms | 1,022 ms | 0.49x | 0.05x | 0.06x |
| Permute | 704 ms | 143 ms | 142 ms | 1,685 ms | 0.42x | 0.09x | 0.08x |
| Queens | 536 ms | 88.0 ms | 86.4 ms | 1,062 ms | 0.50x | 0.08x | 0.08x |
| Sieve | 461 ms | 120 ms | 130 ms | 1,226 ms | 0.38x | 0.10x | 0.11x |
| Storage | 1,037 ms | 423 ms | 431 ms | 1,647 ms | 0.63x | 0.26x | 0.26x |
| Towers | 709 ms | 116 ms | 116 ms | 1,555 ms | 0.46x | 0.07x | 0.07x |
| **Total** | **12,815 ms** | **2,866 ms** | **2,945 ms** | **25,822 ms** | **0.50x** | **0.11x** | **0.11x** |

### Web Tooling

V8's Web Tooling Benchmark runs eighteen tools of a web build once each:
code that is warm and seldom hot. Each tool gave the same result in every
go-quickjs column.

| Tool | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `acorn` | 930 ms | 859 ms | 744 ms | 1,662 ms | 0.56x | 0.52x | 0.45x |
| `babel` | 3,332 ms | 2,066 ms | 2,070 ms | 4,857 ms | 0.69x | 0.43x | 0.43x |
| `babel-minify` | 456 ms | 701 ms | 633 ms | 516 ms | 0.89x | 1.36x | 1.23x |
| `babylon` | 564 ms | 581 ms | 518 ms | 989 ms | 0.57x | 0.59x | 0.52x |
| `buble` | 423 ms | 562 ms | 499 ms | 506 ms | 0.84x | 1.11x | 0.99x |
| `chai` | 324 ms | 361 ms | 373 ms | 337 ms | 0.96x | 1.07x | 1.11x |
| `coffeescript` | 414 ms | 1,111 ms | 702 ms | 10,938 ms | 0.04x | 0.10x | 0.06x |
| `espree` | 1,102 ms | 825 ms | 758 ms | 2,209 ms | 0.50x | 0.37x | 0.34x |
| `esprima` | 864 ms | 467 ms | 432 ms | 1,252 ms | 0.69x | 0.37x | 0.34x |
| `jshint` | 489 ms | 882 ms | 819 ms | 535 ms | 0.91x | 1.65x | 1.53x |
| `lebab` | 589 ms | 867 ms | 797 ms | 662 ms | 0.89x | 1.31x | 1.20x |
| `postcss` | 599 ms | 682 ms | 613 ms | 722 ms | 0.83x | 0.94x | 0.85x |
| `prepack` | 520 ms | 797 ms | 721 ms | 565 ms | 0.92x | 1.41x | 1.28x |
| `prettier` | 431 ms | 851 ms | 765 ms | 841 ms | 0.51x | 1.01x | 0.91x |
| `source-map` | 413 ms | 223 ms | 231 ms | 847 ms | 0.49x | 0.26x | 0.27x |
| `terser` | 202 ms | 485 ms | 437 ms | 238 ms | 0.85x | 2.04x | 1.84x |
| `typescript` | 344 ms | 1,321 ms | 1,064 ms | 397 ms | 0.87x | 3.33x | 2.68x |
| `uglify-js` | 787 ms | 1,346 ms | 1,351 ms | 830 ms | 0.95x | 1.62x | 1.63x |
| **Total** | **15,647 ms** | **17,538 ms** | **15,999 ms** | **34,982 ms** | **0.45x** | **0.50x** | **0.46x** |

goja took 97,971 ms for the same work, 6.3 times go-quickjs's time. The
interpreter takes less time than QuickJS on every tool. The JIT is ahead
of the interpreter on `acorn`, `babel`, `espree`, `esprima` and
`source-map`, and behind it on the other tools: it compiles code that
runs too few times to pay back, and some deep calls in tail position
still leave its code (jit-design.md, "Web Tooling: what the JIT loses
there"). In the background it is ahead on `babylon` too, and behind by 2%
over all the tools. The tools run one after another in a process, so each
moves with where the collector's cycles land.

### Server rendering

A shop's page rendered by React 18 on the server. Render is one runtime
rendering it again and again; FirstRender is five fresh runtimes, each
loading React and rendering once, which QuickJS's runner cannot do.

| ssr | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| FirstRender | 116 ms | 196 ms | 182 ms |  |  |  |  |
| Render | 815 ms | 385 ms | 379 ms | 1,874 ms | 0.43x | 0.21x | 0.20x |

### Micro-benchmarks

QuickJS's [`tests/microbench.js`](https://github.com/bellard/quickjs/blob/master/tests/microbench.js)
and our `microbench_extra.js`, of what it has none of, time one operation
a test: each is given the work QuickJS takes about 150 ms for, and the
figure is the fastest of three processes. By the geometric mean of each
test's time over QuickJS's:

| Tests | go-quickjs | JIT | JIT background | go-quickjs slower / faster / within 5% |
|---|---:|---:|---:|---:|
| microbench.js, 71 tests | 0.32x | 0.11x | 0.11x | 0 / 71 / 0 |
| microbench_extra.js, 562 tests | 0.41x | 0.14x | 0.15x | 40 / 501 / 21 |

`sort_bench`, which times no single operation, is left out, as is the
test QuickJS cannot run. The largest gaps either way:

| Test | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `array_read_frozen` | 76.7 ns | 30.5 ns | 30.8 ns | 27.3 ns | 2.81x | 1.12x | 1.13x |
| `math_or_function` | 145 ns | 43.5 ns | 48.6 ns | 51.8 ns | 2.79x | 0.84x | 0.94x |
| `subclass_map` | 551 ns | 843 ns | 821 ns | 277 ns | 1.99x | 3.04x | 2.96x |
| `operator_to_primitive` | 232 ns | 82.3 ns | 73.9 ns | 119 ns | 1.96x | 0.69x | 0.62x |
| `relational_to_primitive` | 223 ns | 75.1 ns | 75.7 ns | 115 ns | 1.95x | 0.65x | 0.66x |
| … | | | | | | | |
| `json_parse_long` | 1,837 ns | 1,848 ns | 1,863 ns | 86,635 ns | 0.02x | 0.02x | 0.02x |
| `async_await` | 15.5 ns | 6.29 ns | 6.31 ns | 759 ns | 0.02x | 0.01x | 0.01x |
| `array_slice_above_int32` | 0.51 ns | 0.57 ns | 0.55 ns | 27.7 ns | 0.02x | 0.02x | 0.02x |
| `array_slice` | 0.51 ns | 0.61 ns | 0.55 ns | 27.8 ns | 0.02x | 0.02x | 0.02x |
| `regexp_search_utf16` | 193 ns | 158 ns | 148 ns | 13,129 ns | 0.01x | 0.01x | 0.01x |

All of microbench.js's tests take less time than in QuickJS. The extra
tests that take more are of several kinds: a read of a frozen array's
elements, a call that is now a `Math` function and now another,
subclasses of built-ins, operators on objects whose own `valueOf` or
`toString` they call, tagged templates, and built-ins' work in Go: typed
arrays' searches and callbacks, sums of BigInts past 2^49, and one RegExp
replacement.

## Loading large bundles

Two unmodified MIT-licensed builds, each file's SHA-256 pinned:
[Three.js r160][three-bundle] (1,315,993 bytes, [license][three-license])
and [Babel standalone 7.26.10][babel-bundle] (3,014,882 bytes,
[license][babel-license]).

| Bundle | Compile | First load | Compiler MB/op | Load MB/op | Peak load RSS |
|---|---:|---:|---:|---:|---:|
| Three.js | 16.71 ms | 52.75 ms | 3.39 | 18.36 | 35.24 MiB |
| Babel | 43.75 ms | 325.62 ms | 10.13 | 72.34 | 84.34 MiB |

Compile is `BenchmarkCompileBundle`, the parsed AST compiled anew each
iteration, the median of five processes. First load is
`BenchmarkLoadBundle`, parsing, compiling and running the bundle in a new
runtime, one load in each of twenty processes a bundle. Both ran with the
JIT off, `GOMAXPROCS=1` and `TZ=UTC`, built with `CGO_ENABLED=0 -pgo=off
-trimpath`. MB/op is decimal MB allocated; peak RSS is the test process's
peak working set. The `qjs` binary, built the same way, is 49,577,472
bytes for windows/amd64, and 66,399,744 with `-tags quickjs_jit`. To
reproduce:

```sh
go run ./internal/cmd/bundlefetch -dir /tmp/quickjs-bundles
export QUICKJS_BUNDLE_DIR=/tmp/quickjs-bundles
go test . -run '^TestOpenSourceBundles$' -count=1
GOMAXPROCS=1 go test ./internal/compiler -run '^$' \
  -bench '^BenchmarkCompileBundle$' -benchmem
CGO_ENABLED=0 go test -c -pgo=off -trimpath -o /tmp/quickjs-load.test .
TZ=UTC GOMAXPROCS=1 /usr/bin/time -l /tmp/quickjs-load.test \
  -test.run '^$' -test.bench '^BenchmarkLoadBundle/Three$' \
  -test.benchtime=1x -test.benchmem
```

`time -l` gives the peak RSS on macOS, `time -v` on Linux; on Windows,
`PeakWorkingSetSize` once the process has exited.

## How these were measured

- **Fixed work.** Every engine does the same work, timed by the same
  driver. A figure is the median of three fresh processes; a
  micro-benchmark's, the fastest of three. The JIT has the runtime's
  default budget, 64 MiB.
- **Two at once.** Two processes ran at a time, each pinned to the six
  CPUs of its own level 3 cache (CPUs 0-5 and 6-11, GOMAXPROCS six), the
  groups swapped between runs; goja ran alone. The bundle processes also
  ran two at once on separate level 3 caches, 30 s between pairs.
  Three.js's first load takes about 49 ms run alone, where the table's 53
  ran beside a Babel load.
- **Fixed base, fresh copies.** Windows loads each file where it chooses,
  in steps of 64 KB, and one copy of a build can time apart from another:
  every runner was built with DYNAMICBASE cleared and each process ran
  from a fresh copy (optimizing.md, "Builds and the machine").
- **Idle.** A per-process CPU log sampled every 10 s; each run during which
  another process took over a fifth of a CPU was run again.
- **Web Tooling's results.** Two interpreter runs wrote each tool's result
  hash (`-hashes`); two runs of each JIT mode were checked against them
  (`-want`).

The tables come from `internal/cmd/v8bench/matrix`, which builds the
runners from the checkout, runs the suites and prints the tables:

```sh
go run ./internal/cmd/v8bench/matrix -engines gq,gqjit,gqjitbg,qjs,goja \
  -suites v8,octane,awfy,ssr,webtooling,micro,score \
  -goja-suites v8,score,webtooling -qjs /path/to/qjs \
  -v8 /tmp/v8-v7 -octane /tmp/octane -awfy /tmp/awfy -ssr /tmp/ssr \
  -webtooling /tmp/webtooling -fetch
```

One runner alone: `go run ./internal/cmd/v8bench -dir /tmp/v8-v7 -mode
fixed` (`-bench` another suite, `-mode micro` or `score`, `-jit` with
`-tags quickjs_jit`); `internal/cmd/v8bench/external -engine qjs -cmd
/path/to/qjs`, or `-engine node`, `-arg --jitless` passing Node an
argument; and `go run . -dir /tmp/v8-v7 -mode score` in
`internal/cmd/v8bench/goja`. [tools.md](tools.md) describes them all.

[goja]: https://github.com/dop251/goja
[v8-v7]: https://github.com/mozilla/arewefastyet/tree/master/benchmarks/v8-v7
[three-bundle]: https://unpkg.com/three@0.160.0/build/three.js
[three-license]: https://github.com/mrdoob/three.js/blob/r160/LICENSE
[babel-bundle]: https://unpkg.com/@babel/standalone@7.26.10/babel.min.js
[babel-license]: https://github.com/babel/babel/blob/v7.26.10/LICENSE
