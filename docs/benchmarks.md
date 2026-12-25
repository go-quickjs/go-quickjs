# Benchmarks

Every figure here was measured at `ec17301e` on 2026-12-25, on an AMD
Ryzen 5 3600 under Windows 10 with Go 1.27.3, against C QuickJS 2026-06-04
and goja `a177d211bf60` ([how](#how-these-were-measured)). How the engine
gets there is in [register-interpreter.md](register-interpreter.md),
[the JIT's design](../internal/jit/README.md) and [jit-design.md](jit-design.md).

**go-quickjs** is the default, the register interpreter. **JIT** is a
build with `-tags quickjs_jit` compiling on the runtime's goroutine
(`WithJITBackground(false)`); **JIT background** compiles on others, as
`WithJIT` and `qjs --jit` do by default where GOMAXPROCS is more than 1.
The JIT is optional and experimental.

## Summary

Against C QuickJS, for the same fixed work, go-quickjs takes 0.32 times
QuickJS's time over the V8 suite, 0.42 over Octane, 0.62 over Are We Fast
Yet, 0.49 over the Web Tooling Benchmark and 0.58 for a React server
render. With the JIT in the background those are 0.17, 0.20, 0.16, 0.49
and 0.27. QuickJS's own micro-benchmarks take 0.40 times its time by the
geometric mean (0.17 with the JIT in the background), and ours, of what
they leave out, 0.47 (0.18). Against goja, the V8 suite's composite score
is 11.7 times goja's, and 48.1 times with the JIT in the background.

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
| Richards | 1,432 | 9,807 | 9,539 | 180 | 7.96x | 54.48x | 52.99x |
| DeltaBlue | 1,699 | 13,475 | 13,561 | 226 | 7.52x | 59.62x | 60.00x |
| Crypto | 2,360 | 12,888 | 12,538 | 113 | 20.88x | 114.05x | 110.96x |
| RayTrace | 3,733 | 16,633 | 16,116 | 293 | 12.74x | 56.77x | 55.00x |
| EarleyBoyer | 4,752 | 10,321 | 10,865 | 499 | 9.52x | 20.68x | 21.77x |
| RegExp | 2,861 | 10,424 | 11,037 | 230 | 12.44x | 45.32x | 47.99x |
| Splay | 6,195 | 9,640 | 9,354 | 848 | 7.31x | 11.37x | 11.03x |
| NavierStokes | 4,942 | 24,486 | 24,536 | 186 | 26.57x | 131.65x | 131.91x |
| **Composite** | **3,104** | **12,771** | **12,799** | **266** | **11.67x** | **48.01x** | **48.12x** |

The composite is the median of the three printed composites. A faster
engine does more work in score mode, so the totals below are not
equal-work figures; CPU time includes the collector's threads:

| Metric | go-quickjs | JIT | JIT background | goja | go-quickjs against goja |
|---|---:|---:|---:|---:|---:|
| Wall time | 22.4 s | 20.2 s | 20.2 s | 116.6 s | 5.19x faster |
| CPU time | 26.1 s | 27.7 s | 28.6 s | 147.7 s | 82.3% less |
| Allocated | 3.73 GiB | 8.59 GiB | 8.88 GiB | 25.99 GiB | 85.6% less |

## Compared with C QuickJS

Milliseconds for the same fixed work, the median of three fresh processes
(lower is better). The V8 suite's fixed work is each workload's setup,
runs and teardown, three times in a process:

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 7.7 ms | 11.5 ms | 11.9 ms | 11.3 ms | 0.68x | 1.02x | 1.05x |
| DeltaBlue | 12.5 ms | 25.0 ms | 17.8 ms | 24.2 ms | 0.52x | 1.03x | 0.74x |
| Crypto | 156 ms | 43.5 ms | 41.1 ms | 335 ms | 0.47x | 0.13x | 0.12x |
| RayTrace | 65.3 ms | 40.1 ms | 34.6 ms | 145 ms | 0.45x | 0.28x | 0.24x |
| EarleyBoyer | 160 ms | 88.9 ms | 87.6 ms | 401 ms | 0.40x | 0.22x | 0.22x |
| RegExp | 146 ms | 106 ms | 99.7 ms | 864 ms | 0.17x | 0.12x | 0.12x |
| Splay | 129 ms | 77.5 ms | 79.3 ms | 498 ms | 0.26x | 0.16x | 0.16x |
| NavierStokes | 101 ms | 32.6 ms | 27.1 ms | 188 ms | 0.54x | 0.17x | 0.14x |
| **Total** | **795 ms** | **447 ms** | **417 ms** | **2,509 ms** | **0.32x** | **0.18x** | **0.17x** |

The suite's own scores, which time warm runs only, the median of three
(higher is better):

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 1,432 | 9,807 | 9,539 | 928 | 1.54x | 10.57x | 10.28x |
| DeltaBlue | 1,699 | 13,475 | 13,561 | 824 | 2.06x | 16.35x | 16.46x |
| Crypto | 2,360 | 12,888 | 12,538 | 1,081 | 2.18x | 11.92x | 11.60x |
| RayTrace | 3,733 | 16,633 | 16,116 | 1,526 | 2.45x | 10.90x | 10.56x |
| EarleyBoyer | 4,752 | 10,321 | 10,865 | 2,093 | 2.27x | 4.93x | 5.19x |
| RegExp | 2,861 | 10,424 | 11,037 | 431 | 6.64x | 24.19x | 25.61x |
| Splay | 6,195 | 9,640 | 9,354 | 3,178 | 1.95x | 3.03x | 2.94x |
| NavierStokes | 4,942 | 24,486 | 24,536 | 2,421 | 2.04x | 10.11x | 10.13x |
| **Composite** | **3,104** | **12,771** | **12,799** | **1,309** | **2.37x** | **9.76x** | **9.78x** |

The composite is the median of the three printed composites: 2.37, 9.76
and 9.78 times QuickJS's.

### Octane and Are We Fast Yet

Octane 2.0 adds larger programs to the V8 suite's, zlib and Mandreel
compiled from C and C++; its fixed work is one run of each, so compiling
counts. Are We Fast Yet's benchmarks are written alike in every language.

| Octane | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 3.0 ms | 5.9 ms | 6.2 ms | 4.1 ms | 0.73x | 1.44x | 1.51x |
| DeltaBlue | 5.1 ms | 9.5 ms | 7.2 ms | 7.9 ms | 0.65x | 1.20x | 0.91x |
| Crypto | 53.5 ms | 21.4 ms | 16.0 ms | 111 ms | 0.48x | 0.19x | 0.14x |
| RayTrace | 21.9 ms | 28.7 ms | 23.5 ms | 52.2 ms | 0.42x | 0.55x | 0.45x |
| EarleyBoyer | 56.4 ms | 44.4 ms | 52.0 ms | 143 ms | 0.39x | 0.31x | 0.36x |
| RegExp | 128 ms | 99.3 ms | 77.4 ms | 508 ms | 0.25x | 0.20x | 0.15x |
| Splay | 129 ms | 72.4 ms | 85.5 ms | 528 ms | 0.24x | 0.14x | 0.16x |
| NavierStokes | 41.9 ms | 19.1 ms | 14.7 ms | 67.5 ms | 0.62x | 0.28x | 0.22x |
| PdfJS | 190 ms | 179 ms | 153 ms | 380 ms | 0.50x | 0.47x | 0.40x |
| Mandreel | 2,568 ms | 592 ms | 535 ms | 3,416 ms | 0.75x | 0.17x | 0.16x |
| Gameboy | 385 ms | 226 ms | 186 ms | 469 ms | 0.82x | 0.48x | 0.40x |
| CodeLoad | 10.4 ms | 13.0 ms | 11.6 ms | 13.0 ms | 0.80x | 1.00x | 0.89x |
| Box2D | 90.1 ms | 106 ms | 71.0 ms | 159 ms | 0.57x | 0.67x | 0.45x |
| zlib | 1,590 ms | 488 ms | 481 ms | 8,444 ms | 0.19x | 0.06x | 0.06x |
| Typescript | 1,544 ms | 1,702 ms | 1,371 ms | 2,157 ms | 0.72x | 0.79x | 0.64x |
| **Total** | **7,115 ms** | **3,844 ms** | **3,358 ms** | **17,050 ms** | **0.42x** | **0.23x** | **0.20x** |

| Are We Fast Yet | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| DeltaBlue | 557 ms | 273 ms | 271 ms | 742 ms | 0.75x | 0.37x | 0.37x |
| Richards | 3,239 ms | 494 ms | 498 ms | 4,934 ms | 0.66x | 0.10x | 0.10x |
| Json | 1,023 ms | 195 ms | 197 ms | 1,355 ms | 0.76x | 0.14x | 0.15x |
| CD | 1,620 ms | 359 ms | 371 ms | 2,841 ms | 0.57x | 0.13x | 0.13x |
| Havlak | 3,376 ms | 993 ms | 1,051 ms | 4,404 ms | 0.77x | 0.23x | 0.24x |
| Bounce | 727 ms | 133 ms | 134 ms | 1,504 ms | 0.48x | 0.09x | 0.09x |
| List | 521 ms | 139 ms | 139 ms | 1,264 ms | 0.41x | 0.11x | 0.11x |
| Mandelbrot | 175 ms | 41.8 ms | 43.0 ms | 689 ms | 0.25x | 0.06x | 0.06x |
| NBody | 655 ms | 60.4 ms | 62.1 ms | 1,036 ms | 0.63x | 0.06x | 0.06x |
| Permute | 806 ms | 150 ms | 153 ms | 1,697 ms | 0.47x | 0.09x | 0.09x |
| Queens | 619 ms | 99.5 ms | 100 ms | 1,067 ms | 0.58x | 0.09x | 0.09x |
| Sieve | 534 ms | 222 ms | 231 ms | 1,236 ms | 0.43x | 0.18x | 0.19x |
| Storage | 1,481 ms | 646 ms | 679 ms | 1,651 ms | 0.90x | 0.39x | 0.41x |
| Towers | 834 ms | 150 ms | 149 ms | 1,569 ms | 0.53x | 0.10x | 0.10x |
| **Total** | **16,125 ms** | **3,957 ms** | **4,089 ms** | **26,078 ms** | **0.62x** | **0.15x** | **0.16x** |

### Web Tooling

V8's Web Tooling Benchmark runs eighteen tools of a web build once each:
code that is warm and seldom hot. Each tool gave the same result in every
go-quickjs column.

| Tool | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `acorn` | 1,033 ms | 965 ms | 862 ms | 1,649 ms | 0.63x | 0.59x | 0.52x |
| `babel` | 3,751 ms | 2,376 ms | 2,207 ms | 4,894 ms | 0.77x | 0.49x | 0.45x |
| `babel-minify` | 496 ms | 751 ms | 598 ms | 516 ms | 0.96x | 1.45x | 1.16x |
| `babylon` | 643 ms | 861 ms | 767 ms | 1,001 ms | 0.64x | 0.86x | 0.77x |
| `buble` | 463 ms | 660 ms | 584 ms | 512 ms | 0.90x | 1.29x | 1.14x |
| `chai` | 368 ms | 411 ms | 373 ms | 339 ms | 1.09x | 1.21x | 1.10x |
| `coffeescript` | 527 ms | 1,303 ms | 861 ms | 10,984 ms | 0.05x | 0.12x | 0.08x |
| `espree` | 1,140 ms | 1,110 ms | 1,033 ms | 2,214 ms | 0.51x | 0.50x | 0.47x |
| `esprima` | 895 ms | 408 ms | 365 ms | 1,274 ms | 0.70x | 0.32x | 0.29x |
| `jshint` | 575 ms | 906 ms | 824 ms | 538 ms | 1.07x | 1.69x | 1.53x |
| `lebab` | 668 ms | 976 ms | 879 ms | 665 ms | 1.00x | 1.47x | 1.32x |
| `postcss` | 669 ms | 757 ms | 727 ms | 736 ms | 0.91x | 1.03x | 0.99x |
| `prepack` | 556 ms | 903 ms | 833 ms | 571 ms | 0.97x | 1.58x | 1.46x |
| `prettier` | 516 ms | 727 ms | 588 ms | 840 ms | 0.61x | 0.87x | 0.70x |
| `source-map` | 405 ms | 248 ms | 266 ms | 854 ms | 0.47x | 0.29x | 0.31x |
| `terser` | 200 ms | 499 ms | 442 ms | 240 ms | 0.83x | 2.08x | 1.84x |
| `typescript` | 434 ms | 1,339 ms | 996 ms | 402 ms | 1.08x | 3.33x | 2.48x |
| `uglify-js` | 860 ms | 1,734 ms | 1,656 ms | 826 ms | 1.04x | 2.10x | 2.00x |
| **Total** | **17,219 ms** | **19,577 ms** | **17,294 ms** | **35,212 ms** | **0.49x** | **0.56x** | **0.49x** |

goja took 98,251 ms for the same work, 5.7 times go-quickjs's time. The
JIT is ahead of the interpreter on `acorn`, `babel`, `esprima` and
`source-map`, level with it on `espree`, and behind it on the other
tools: it compiles code that runs too few times to pay back, and some
deep calls in tail position still leave its code (jit-design.md, "Web
Tooling: what the JIT loses there"). In the background it is ahead on
`espree` too, and level with the interpreter over all the tools. The
tools run one after another in a process, so each moves with where the
collector's cycles land.

### Server rendering

A shop's page rendered by React 18 on the server. Render is one runtime
rendering it again and again; FirstRender is five fresh runtimes, each
loading React and rendering once, which QuickJS's runner cannot do.

| ssr | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| FirstRender | 141 ms | 208 ms | 188 ms |  |  |  |  |
| Render | 1,096 ms | 518 ms | 502 ms | 1,894 ms | 0.58x | 0.27x | 0.27x |

### Micro-benchmarks

QuickJS's [`tests/microbench.js`](https://github.com/bellard/quickjs/blob/master/tests/microbench.js)
and our `microbench_extra.js`, of what it has none of, time one operation
a test: each is given the work QuickJS takes about 150 ms for, and the
figure is the fastest of three processes. By the geometric mean of each
test's time over QuickJS's:

| Tests | go-quickjs | JIT | JIT background | go-quickjs slower / faster / within 5% |
|---|---:|---:|---:|---:|
| microbench.js, 71 tests | 0.40x | 0.15x | 0.17x | 2 / 68 / 1 |
| microbench_extra.js, 473 tests | 0.47x | 0.16x | 0.18x | 43 / 411 / 19 |

`sort_bench`, which times no single operation, is left out, as is the
test QuickJS cannot run. The largest gaps either way:

| Test | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `set_proto_fresh` | 391 ns | 422 ns | 420 ns | 220 ns | 1.78x | 1.92x | 1.91x |
| `array_literal_empty` | 68.1 ns | 1.38 ns | 1.53 ns | 39.2 ns | 1.73x | 0.04x | 0.04x |
| `subclass_fresh` | 1,149 ns | 1,406 ns | 1,397 ns | 697 ns | 1.65x | 2.02x | 2.00x |
| `typed_u8_find` | 41.6 ns | 7.25 ns | 8.61 ns | 27.1 ns | 1.53x | 0.27x | 0.32x |
| `typed_find` | 45.3 ns | 7.23 ns | 8.93 ns | 30.3 ns | 1.49x | 0.24x | 0.29x |
| … | | | | | | | |
| `spread_call_64_helper` | 75.8 ns | 66.3 ns | 64.8 ns | 2,525 ns | 0.03x | 0.03x | 0.03x |
| `spread_call_64` | 75.7 ns | 65.7 ns | 65.1 ns | 2,539 ns | 0.03x | 0.03x | 0.03x |
| `json_parse_long` | 1,847 ns | 1,853 ns | 1,890 ns | 83,942 ns | 0.02x | 0.02x | 0.02x |
| `async_await` | 15.8 ns | 4.69 ns | 5.41 ns | 757 ns | 0.02x | 0.01x | 0.01x |
| `regexp_search_utf16` | 187 ns | 154 ns | 148 ns | 13,139 ns | 0.01x | 0.01x | 0.01x |

Of microbench.js's tests `weak_map_delete` and `weak_map_set` are slower
than in QuickJS (1.29x and 1.13x): a WeakMap holds each value on its key,
so that a value referring to its key does not keep it alive;
`bigint256_arith` takes 1.04 times its time. Most of the extra tests
slower than in QuickJS are a built-in's work in Go -- typed arrays'
searches and callbacks, BigInt, RegExp and JSON -- but three of the six
slowest are not: an object given a new prototype, an empty array literal
and a subclass made at each turn.

## Loading large bundles

Two unmodified MIT-licensed builds, each file's SHA-256 pinned:
[Three.js r160][three-bundle] (1,315,993 bytes, [license][three-license])
and [Babel standalone 7.26.10][babel-bundle] (3,014,882 bytes,
[license][babel-license]).

| Bundle | Compile | First load | Compiler MB/op | Load MB/op | Peak load RSS |
|---|---:|---:|---:|---:|---:|
| Three.js | 17.62 ms | 53.43 ms | 3.39 | 17.83 | 35.94 MiB |
| Babel | 46.57 ms | 323.95 ms | 10.10 | 77.02 | 90.86 MiB |

Compile is `BenchmarkCompileBundle`, the parsed AST compiled anew each
iteration, the median of five processes. First load is
`BenchmarkLoadBundle`, parsing, compiling and running the bundle in a new
runtime, one load in each of twenty processes a bundle. Both ran with the
JIT off, `GOMAXPROCS=1` and `TZ=UTC`, built with `CGO_ENABLED=0 -pgo=off
-trimpath`. MB/op is decimal MB allocated; peak RSS is the test process's
peak working set. The `qjs` binary, built the same way, is 46,244,864
bytes for windows/amd64, and 61,231,616 with `-tags quickjs_jit`. To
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
  Three.js's first load takes about 52 ms run alone, where the table's 53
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
