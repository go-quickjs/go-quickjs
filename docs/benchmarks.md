# Benchmarks

Every figure here was measured at `7b731a18` (v0.50.0) on 2026-12-26, on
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

Against C QuickJS, for the same fixed work, go-quickjs takes 0.31 times
QuickJS's time over the V8 suite, 0.40 over Octane, 0.62 over Are We Fast
Yet, 0.49 over the Web Tooling Benchmark and 0.56 for a React server
render. With the JIT in the background those are 0.16, 0.19, 0.15, 0.47
and 0.26. QuickJS's own micro-benchmarks take 0.40 times its time by the
geometric mean (0.17 with the JIT in the background), and ours, of what
they leave out, 0.49 (0.18). Against goja, the V8 suite's composite score
is 11.7 times goja's, and 49.0 times with the JIT in the background.

The JIT gains least, and can lose, where code is warm rather than hot and
each function runs a few times: Web Tooling's tools, Octane's short
benchmarks and a fresh runtime's first render. A few operations are slower
than in QuickJS, most of them a built-in's work in Go
([below](#micro-benchmarks)).

## V8 version 7 benchmark suite

The [V8 suite, version 7][v8-v7], as AreWeFastYet publishes it, against
[goja], another pure-Go engine: each workload's score and the composite
(higher is better), the median of three fresh processes.

| Workload | go-quickjs | JIT | JIT background | goja | go-quickjs / goja | JIT / goja | JIT background / goja |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 1,467 | 9,930 | 9,677 | 180 | 8.15x | 55.17x | 53.76x |
| DeltaBlue | 1,693 | 13,515 | 13,508 | 227 | 7.46x | 59.54x | 59.51x |
| Crypto | 2,334 | 12,720 | 12,713 | 112 | 20.84x | 113.57x | 113.51x |
| RayTrace | 3,663 | 16,641 | 16,657 | 291 | 12.59x | 57.19x | 57.24x |
| EarleyBoyer | 4,577 | 10,422 | 10,746 | 498 | 9.19x | 20.93x | 21.58x |
| RegExp | 2,761 | 9,910 | 10,910 | 227 | 12.16x | 43.66x | 48.06x |
| Splay | 6,212 | 9,330 | 9,966 | 887 | 7.00x | 10.52x | 11.24x |
| NavierStokes | 4,878 | 24,660 | 24,486 | 184 | 26.51x | 134.02x | 133.08x |
| **Composite** | **3,078** | **12,653** | **12,941** | **264** | **11.66x** | **47.93x** | **49.02x** |

The composite is the median of the three printed composites. A faster
engine does more work in score mode, so the totals below are not
equal-work figures; CPU time includes the collector's threads:

| Metric | go-quickjs | JIT | JIT background | goja | go-quickjs against goja |
|---|---:|---:|---:|---:|---:|
| Wall time | 23.5 s | 20.2 s | 20.2 s | 117.5 s | 5.01x faster |
| CPU time | 27.1 s | 27.6 s | 28.4 s | 148.4 s | 81.8% less |
| Allocated | 3.70 GiB | 8.34 GiB | 8.83 GiB | 25.99 GiB | 85.8% less |

## Compared with C QuickJS

Milliseconds for the same fixed work, the median of three fresh processes
(lower is better). The V8 suite's fixed work is each workload's setup,
runs and teardown, three times in a process:

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 7.6 ms | 11.1 ms | 12.5 ms | 11.5 ms | 0.66x | 0.97x | 1.09x |
| DeltaBlue | 12.4 ms | 23.6 ms | 18.0 ms | 23.8 ms | 0.52x | 0.99x | 0.76x |
| Crypto | 155 ms | 42.8 ms | 40.2 ms | 333 ms | 0.46x | 0.13x | 0.12x |
| RayTrace | 63.2 ms | 40.0 ms | 35.3 ms | 144 ms | 0.44x | 0.28x | 0.25x |
| EarleyBoyer | 160 ms | 89.8 ms | 84.7 ms | 410 ms | 0.39x | 0.22x | 0.21x |
| RegExp | 146 ms | 109 ms | 99.8 ms | 867 ms | 0.17x | 0.13x | 0.12x |
| Splay | 128 ms | 82.9 ms | 79.3 ms | 529 ms | 0.24x | 0.16x | 0.15x |
| NavierStokes | 102 ms | 32.1 ms | 27.0 ms | 192 ms | 0.53x | 0.17x | 0.14x |
| **Total** | **790 ms** | **451 ms** | **419 ms** | **2,568 ms** | **0.31x** | **0.18x** | **0.16x** |

The suite's own scores, which time warm runs only, the median of three
(higher is better):

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 1,467 | 9,930 | 9,677 | 935 | 1.57x | 10.62x | 10.35x |
| DeltaBlue | 1,693 | 13,515 | 13,508 | 813 | 2.08x | 16.62x | 16.62x |
| Crypto | 2,334 | 12,720 | 12,713 | 1,084 | 2.15x | 11.73x | 11.73x |
| RayTrace | 3,663 | 16,641 | 16,657 | 1,539 | 2.38x | 10.81x | 10.82x |
| EarleyBoyer | 4,577 | 10,422 | 10,746 | 2,113 | 2.17x | 4.93x | 5.09x |
| RegExp | 2,761 | 9,910 | 10,910 | 420 | 6.57x | 23.60x | 25.98x |
| Splay | 6,212 | 9,330 | 9,966 | 3,292 | 1.89x | 2.83x | 3.03x |
| NavierStokes | 4,878 | 24,660 | 24,486 | 2,350 | 2.08x | 10.49x | 10.42x |
| **Composite** | **3,078** | **12,653** | **12,941** | **1,304** | **2.36x** | **9.70x** | **9.92x** |

The composite is the median of the three printed composites: 2.36, 9.70
and 9.92 times QuickJS's.

### Octane and Are We Fast Yet

Octane 2.0 adds larger programs to the V8 suite's, zlib and Mandreel
compiled from C and C++; its fixed work is one run of each, so compiling
counts. Are We Fast Yet's benchmarks are written alike in every language.

| Octane | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 3.0 ms | 5.5 ms | 5.9 ms | 3.9 ms | 0.77x | 1.41x | 1.51x |
| DeltaBlue | 5.0 ms | 9.5 ms | 6.9 ms | 7.9 ms | 0.63x | 1.20x | 0.87x |
| Crypto | 52.5 ms | 21.8 ms | 15.6 ms | 110 ms | 0.48x | 0.20x | 0.14x |
| RayTrace | 20.3 ms | 26.8 ms | 20.4 ms | 56.9 ms | 0.36x | 0.47x | 0.36x |
| EarleyBoyer | 54.1 ms | 40.9 ms | 38.5 ms | 140 ms | 0.39x | 0.29x | 0.27x |
| RegExp | 115 ms | 90.6 ms | 90.8 ms | 474 ms | 0.24x | 0.19x | 0.19x |
| Splay | 125 ms | 68.8 ms | 69.0 ms | 520 ms | 0.24x | 0.13x | 0.13x |
| NavierStokes | 41.8 ms | 19.3 ms | 14.5 ms | 65.0 ms | 0.64x | 0.30x | 0.22x |
| PdfJS | 182 ms | 176 ms | 137 ms | 407 ms | 0.45x | 0.43x | 0.34x |
| Mandreel | 2,487 ms | 601 ms | 517 ms | 3,398 ms | 0.73x | 0.18x | 0.15x |
| Gameboy | 380 ms | 232 ms | 179 ms | 462 ms | 0.82x | 0.50x | 0.39x |
| CodeLoad | 10.3 ms | 11.1 ms | 13.0 ms | 12.9 ms | 0.80x | 0.86x | 1.01x |
| Box2D | 90.7 ms | 100 ms | 86.1 ms | 156 ms | 0.58x | 0.64x | 0.55x |
| zlib | 1,548 ms | 465 ms | 473 ms | 8,385 ms | 0.18x | 0.06x | 0.06x |
| Typescript | 1,526 ms | 1,721 ms | 1,353 ms | 2,144 ms | 0.71x | 0.80x | 0.63x |
| **Total** | **6,904 ms** | **3,867 ms** | **3,272 ms** | **17,053 ms** | **0.40x** | **0.23x** | **0.19x** |

| Are We Fast Yet | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| DeltaBlue | 544 ms | 264 ms | 265 ms | 728 ms | 0.75x | 0.36x | 0.36x |
| Richards | 3,251 ms | 489 ms | 485 ms | 4,849 ms | 0.67x | 0.10x | 0.10x |
| Json | 1,021 ms | 190 ms | 192 ms | 1,363 ms | 0.75x | 0.14x | 0.14x |
| CD | 1,585 ms | 352 ms | 362 ms | 2,886 ms | 0.55x | 0.12x | 0.13x |
| Havlak | 3,482 ms | 994 ms | 987 ms | 4,341 ms | 0.80x | 0.23x | 0.23x |
| Bounce | 730 ms | 135 ms | 132 ms | 1,510 ms | 0.48x | 0.09x | 0.09x |
| List | 527 ms | 140 ms | 138 ms | 1,257 ms | 0.42x | 0.11x | 0.11x |
| Mandelbrot | 177 ms | 42.0 ms | 42.6 ms | 686 ms | 0.26x | 0.06x | 0.06x |
| NBody | 653 ms | 60.2 ms | 60.6 ms | 1,027 ms | 0.64x | 0.06x | 0.06x |
| Permute | 804 ms | 150 ms | 150 ms | 1,701 ms | 0.47x | 0.09x | 0.09x |
| Queens | 618 ms | 100 ms | 98.5 ms | 1,072 ms | 0.58x | 0.09x | 0.09x |
| Sieve | 536 ms | 221 ms | 225 ms | 1,240 ms | 0.43x | 0.18x | 0.18x |
| Storage | 1,476 ms | 656 ms | 665 ms | 1,655 ms | 0.89x | 0.40x | 0.40x |
| Towers | 846 ms | 148 ms | 146 ms | 1,583 ms | 0.53x | 0.09x | 0.09x |
| **Total** | **16,232 ms** | **3,966 ms** | **3,952 ms** | **25,994 ms** | **0.62x** | **0.15x** | **0.15x** |

### Web Tooling

V8's Web Tooling Benchmark runs eighteen tools of a web build once each:
code that is warm and seldom hot. Each tool gave the same result in every
go-quickjs column.

| Tool | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `acorn` | 1,032 ms | 986 ms | 865 ms | 1,718 ms | 0.60x | 0.57x | 0.50x |
| `babel` | 3,754 ms | 2,346 ms | 2,271 ms | 4,907 ms | 0.77x | 0.48x | 0.46x |
| `babel-minify` | 515 ms | 727 ms | 660 ms | 540 ms | 0.95x | 1.35x | 1.22x |
| `babylon` | 662 ms | 596 ms | 576 ms | 983 ms | 0.67x | 0.61x | 0.59x |
| `buble` | 492 ms | 613 ms | 545 ms | 507 ms | 0.97x | 1.21x | 1.08x |
| `chai` | 363 ms | 390 ms | 372 ms | 334 ms | 1.09x | 1.17x | 1.11x |
| `coffeescript` | 556 ms | 1,271 ms | 862 ms | 11,173 ms | 0.05x | 0.11x | 0.08x |
| `espree` | 1,184 ms | 861 ms | 775 ms | 2,252 ms | 0.53x | 0.38x | 0.34x |
| `esprima` | 914 ms | 439 ms | 400 ms | 1,267 ms | 0.72x | 0.35x | 0.32x |
| `jshint` | 597 ms | 923 ms | 786 ms | 541 ms | 1.10x | 1.71x | 1.45x |
| `lebab` | 675 ms | 965 ms | 851 ms | 669 ms | 1.01x | 1.44x | 1.27x |
| `postcss` | 683 ms | 750 ms | 707 ms | 732 ms | 0.93x | 1.02x | 0.96x |
| `prepack` | 595 ms | 811 ms | 746 ms | 568 ms | 1.05x | 1.43x | 1.31x |
| `prettier` | 509 ms | 754 ms | 645 ms | 850 ms | 0.60x | 0.89x | 0.76x |
| `source-map` | 408 ms | 303 ms | 268 ms | 853 ms | 0.48x | 0.36x | 0.31x |
| `terser` | 200 ms | 476 ms | 443 ms | 245 ms | 0.82x | 1.94x | 1.81x |
| `typescript` | 434 ms | 1,377 ms | 1,020 ms | 405 ms | 1.07x | 3.40x | 2.52x |
| `uglify-js` | 840 ms | 1,495 ms | 1,464 ms | 828 ms | 1.01x | 1.80x | 1.77x |
| **Total** | **17,522 ms** | **18,662 ms** | **16,801 ms** | **35,912 ms** | **0.49x** | **0.52x** | **0.47x** |

goja took 99,131 ms for the same work, 5.7 times go-quickjs's time. The
JIT is ahead of the interpreter on `acorn`, `babel`, `babylon`, `espree`,
`esprima` and `source-map`, and behind it on the other tools: it compiles
code that runs too few times to pay back, and some deep calls in tail
position still leave its code (jit-design.md, "Web Tooling: what the JIT
loses there"). In the background it is ahead on the same six, and by 4%
over all the tools. The tools run one after another in a process, so each
moves with where the collector's cycles land.

### Server rendering

A shop's page rendered by React 18 on the server. Render is one runtime
rendering it again and again; FirstRender is five fresh runtimes, each
loading React and rendering once, which QuickJS's runner cannot do.

| ssr | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| FirstRender | 145 ms | 208 ms | 193 ms |  |  |  |  |
| Render | 1,073 ms | 509 ms | 488 ms | 1,912 ms | 0.56x | 0.27x | 0.26x |

### Micro-benchmarks

QuickJS's [`tests/microbench.js`](https://github.com/bellard/quickjs/blob/master/tests/microbench.js)
and our `microbench_extra.js`, of what it has none of, time one operation
a test: each is given the work QuickJS takes about 150 ms for, and the
figure is the fastest of three processes. By the geometric mean of each
test's time over QuickJS's:

| Tests | go-quickjs | JIT | JIT background | go-quickjs slower / faster / within 5% |
|---|---:|---:|---:|---:|
| microbench.js, 71 tests | 0.40x | 0.15x | 0.17x | 2 / 66 / 3 |
| microbench_extra.js, 494 tests | 0.49x | 0.17x | 0.18x | 53 / 422 / 19 |

`sort_bench`, which times no single operation, is left out, as is the
test QuickJS cannot run. The largest gaps either way:

| Test | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `func_length_inherited` | 48.6 ns | 52.0 ns | 51.6 ns | 17.1 ns | 2.84x | 3.03x | 3.01x |
| `relational_to_primitive` | 276 ns | 87.3 ns | 88.8 ns | 115 ns | 2.41x | 0.76x | 0.78x |
| `operator_to_primitive` | 259 ns | 91.2 ns | 85.5 ns | 121 ns | 2.14x | 0.75x | 0.71x |
| `operator_valueof_stores` | 197 ns | 88.4 ns | 89.2 ns | 102 ns | 1.92x | 0.86x | 0.87x |
| `set_proto_fresh` | 394 ns | 420 ns | 414 ns | 214 ns | 1.84x | 1.97x | 1.94x |
| … | | | | | | | |
| `spread_call_64_helper` | 75.3 ns | 67.1 ns | 64.6 ns | 2,525 ns | 0.03x | 0.03x | 0.03x |
| `spread_call_64` | 75.4 ns | 66.9 ns | 64.5 ns | 2,548 ns | 0.03x | 0.03x | 0.03x |
| `json_parse_long` | 1,850 ns | 1,912 ns | 1,940 ns | 84,786 ns | 0.02x | 0.02x | 0.02x |
| `async_await` | 15.8 ns | 5.42 ns | 5.70 ns | 768 ns | 0.02x | 0.01x | 0.01x |
| `regexp_search_utf16` | 200 ns | 154 ns | 148 ns | 13,241 ns | 0.02x | 0.01x | 0.01x |

Of microbench.js's tests `weak_map_delete` and `weak_map_set` are slower
than in QuickJS (1.26x and 1.40x): a WeakMap holds each value on its key,
so that a value referring to its key does not keep it alive;
`bigint256_arith` takes 1.04 times its time. Many of the extra tests
slower than in QuickJS are a built-in's work in Go -- typed arrays'
searches and callbacks, BigInt, RegExp and JSON -- but the six slowest
are not: the `length` a function inherits, operators on objects whose own
`valueOf` or `toString` they call, an object given a new prototype and an
empty array literal.

## Loading large bundles

Two unmodified MIT-licensed builds, each file's SHA-256 pinned:
[Three.js r160][three-bundle] (1,315,993 bytes, [license][three-license])
and [Babel standalone 7.26.10][babel-bundle] (3,014,882 bytes,
[license][babel-license]).

| Bundle | Compile | First load | Compiler MB/op | Load MB/op | Peak load RSS |
|---|---:|---:|---:|---:|---:|
| Three.js | 17.86 ms | 55.08 ms | 3.39 | 17.84 | 35.90 MiB |
| Babel | 45.38 ms | 326.48 ms | 10.11 | 77.02 | 88.68 MiB |

Compile is `BenchmarkCompileBundle`, the parsed AST compiled anew each
iteration, the median of five processes. First load is
`BenchmarkLoadBundle`, parsing, compiling and running the bundle in a new
runtime, one load in each of twenty processes a bundle. Both ran with the
JIT off, `GOMAXPROCS=1` and `TZ=UTC`, built with `CGO_ENABLED=0 -pgo=off
-trimpath`. MB/op is decimal MB allocated; peak RSS is the test process's
peak working set. The `qjs` binary, built the same way, is 46,394,880
bytes for windows/amd64, and 61,966,848 with `-tags quickjs_jit`. To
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
  Three.js's first load takes about 52 ms run alone, where the table's 55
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
