# Benchmarks

Every figure here was measured at `6d10413b` on 2026-12-20, on an AMD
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

Against C QuickJS, for the same fixed work, go-quickjs takes 0.31 times
QuickJS's time over the V8 suite, 0.42 over Octane, 0.63 over Are We Fast
Yet, 0.49 over the Web Tooling Benchmark and 0.56 for a React server
render. With the JIT in the background those are 0.17, 0.19, 0.16, 0.51
and 0.25. QuickJS's own micro-benchmarks take 0.40 times its time by the
geometric mean (0.17 with the JIT in the background), and ours, of what
they leave out, 0.47 (0.18). Against goja, the V8 suite's composite score
is 11.5 times goja's, and 45.0 times with the JIT in the background.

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
| Richards | 1,444 | 8,367 | 8,247 | 181 | 7.98x | 46.23x | 45.56x |
| DeltaBlue | 1,678 | 12,225 | 12,734 | 227 | 7.39x | 53.85x | 56.10x |
| Crypto | 2,296 | 11,912 | 12,305 | 113 | 20.32x | 105.42x | 108.89x |
| RayTrace | 3,635 | 15,346 | 15,894 | 292 | 12.45x | 52.55x | 54.43x |
| EarleyBoyer | 4,869 | 10,357 | 10,176 | 495 | 9.84x | 20.92x | 20.56x |
| RegExp | 2,721 | 10,867 | 10,990 | 229 | 11.88x | 47.45x | 47.99x |
| Splay | 6,246 | 9,046 | 9,111 | 932 | 6.70x | 9.71x | 9.78x |
| NavierStokes | 4,966 | 22,933 | 23,035 | 185 | 26.84x | 123.96x | 124.51x |
| **Composite** | **3,080** | **11,951** | **12,062** | **268** | **11.49x** | **44.59x** | **45.01x** |

The composite is the median of the three printed composites. A faster
engine does more work in score mode, so the totals below are not
equal-work figures; CPU time includes the collector's threads:

| Metric | go-quickjs | JIT | JIT background | goja | go-quickjs against goja |
|---|---:|---:|---:|---:|---:|
| Wall time | 23.5 s | 20.2 s | 20.2 s | 119.2 s | 5.08x faster |
| CPU time | 27.0 s | 28.1 s | 27.9 s | 149.9 s | 82.0% less |
| Allocated | 3.78 GiB | 8.30 GiB | 8.50 GiB | 26.46 GiB | 85.7% less |

## Compared with C QuickJS

Milliseconds for the same fixed work, the median of three fresh processes
(lower is better). The V8 suite's fixed work is each workload's setup,
runs and teardown, three times in a process:

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 7.6 ms | 11.2 ms | 12.2 ms | 11.5 ms | 0.66x | 0.97x | 1.06x |
| DeltaBlue | 12.4 ms | 23.3 ms | 19.8 ms | 24.5 ms | 0.51x | 0.95x | 0.81x |
| Crypto | 153 ms | 44.1 ms | 40.3 ms | 335 ms | 0.46x | 0.13x | 0.12x |
| RayTrace | 63.2 ms | 40.9 ms | 37.9 ms | 146 ms | 0.43x | 0.28x | 0.26x |
| EarleyBoyer | 160 ms | 99.6 ms | 91.6 ms | 397 ms | 0.40x | 0.25x | 0.23x |
| RegExp | 148 ms | 108 ms | 102 ms | 870 ms | 0.17x | 0.12x | 0.12x |
| Splay | 124 ms | 83.2 ms | 87.4 ms | 516 ms | 0.24x | 0.16x | 0.17x |
| NavierStokes | 102 ms | 33.5 ms | 29.3 ms | 188 ms | 0.54x | 0.18x | 0.16x |
| **Total** | **788 ms** | **460 ms** | **438 ms** | **2,566 ms** | **0.31x** | **0.18x** | **0.17x** |

The suite's own scores, which time warm runs only, the median of three
(higher is better):

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 1,444 | 8,367 | 8,247 | 935 | 1.54x | 8.95x | 8.82x |
| DeltaBlue | 1,678 | 12,225 | 12,734 | 822 | 2.04x | 14.87x | 15.49x |
| Crypto | 2,296 | 11,912 | 12,305 | 1,088 | 2.11x | 10.95x | 11.31x |
| RayTrace | 3,635 | 15,346 | 15,894 | 1,534 | 2.37x | 10.00x | 10.36x |
| EarleyBoyer | 4,869 | 10,357 | 10,176 | 2,121 | 2.30x | 4.88x | 4.80x |
| RegExp | 2,721 | 10,867 | 10,990 | 432 | 6.30x | 25.16x | 25.44x |
| Splay | 6,246 | 9,046 | 9,111 | 3,349 | 1.87x | 2.70x | 2.72x |
| NavierStokes | 4,966 | 22,933 | 23,035 | 2,404 | 2.07x | 9.54x | 9.58x |
| **Composite** | **3,080** | **11,951** | **12,062** | **1,325** | **2.32x** | **9.02x** | **9.10x** |

The composite is the median of the three printed composites: 2.32, 9.02
and 9.10 times QuickJS's.

### Octane and Are We Fast Yet

Octane 2.0 adds larger programs to the V8 suite's, zlib and Mandreel
compiled from C and C++; its fixed work is one run of each, so compiling
counts. Are We Fast Yet's benchmarks are written alike in every language.

| Octane | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 3.1 ms | 5.4 ms | 5.8 ms | 4.0 ms | 0.78x | 1.35x | 1.45x |
| DeltaBlue | 5.0 ms | 9.5 ms | 6.2 ms | 7.9 ms | 0.63x | 1.20x | 0.78x |
| Crypto | 53.5 ms | 21.1 ms | 15.9 ms | 111 ms | 0.48x | 0.19x | 0.14x |
| RayTrace | 21.8 ms | 25.5 ms | 22.1 ms | 50.4 ms | 0.43x | 0.51x | 0.44x |
| EarleyBoyer | 56.5 ms | 41.8 ms | 39.6 ms | 138 ms | 0.41x | 0.30x | 0.29x |
| RegExp | 128 ms | 92.2 ms | 88.9 ms | 473 ms | 0.27x | 0.20x | 0.19x |
| Splay | 115 ms | 77.6 ms | 65.0 ms | 488 ms | 0.24x | 0.16x | 0.13x |
| NavierStokes | 41.6 ms | 19.8 ms | 15.3 ms | 67.4 ms | 0.62x | 0.29x | 0.23x |
| PdfJS | 183 ms | 185 ms | 152 ms | 384 ms | 0.48x | 0.48x | 0.40x |
| Mandreel | 2,515 ms | 606 ms | 528 ms | 3,389 ms | 0.74x | 0.18x | 0.16x |
| Gameboy | 388 ms | 228 ms | 176 ms | 470 ms | 0.82x | 0.48x | 0.37x |
| CodeLoad | 10.8 ms | 11.7 ms | 11.8 ms | 13.1 ms | 0.82x | 0.89x | 0.90x |
| Box2D | 90.7 ms | 114 ms | 70.6 ms | 156 ms | 0.58x | 0.73x | 0.45x |
| zlib | 1,609 ms | 457 ms | 464 ms | 8,358 ms | 0.19x | 0.05x | 0.06x |
| Typescript | 1,508 ms | 1,833 ms | 1,374 ms | 2,141 ms | 0.70x | 0.86x | 0.64x |
| **Total** | **7,067 ms** | **3,979 ms** | **3,291 ms** | **16,913 ms** | **0.42x** | **0.24x** | **0.19x** |

| Are We Fast Yet | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| DeltaBlue | 562 ms | 272 ms | 273 ms | 732 ms | 0.77x | 0.37x | 0.37x |
| Richards | 3,327 ms | 513 ms | 505 ms | 4,829 ms | 0.69x | 0.11x | 0.10x |
| Json | 1,024 ms | 194 ms | 194 ms | 1,345 ms | 0.76x | 0.14x | 0.14x |
| CD | 1,616 ms | 363 ms | 365 ms | 2,856 ms | 0.57x | 0.13x | 0.13x |
| Havlak | 3,416 ms | 1,020 ms | 1,003 ms | 4,430 ms | 0.77x | 0.23x | 0.23x |
| Bounce | 729 ms | 144 ms | 144 ms | 1,479 ms | 0.49x | 0.10x | 0.10x |
| List | 526 ms | 149 ms | 146 ms | 1,244 ms | 0.42x | 0.12x | 0.12x |
| Mandelbrot | 180 ms | 41.9 ms | 42.8 ms | 696 ms | 0.26x | 0.06x | 0.06x |
| NBody | 660 ms | 64.5 ms | 65.2 ms | 1,032 ms | 0.64x | 0.06x | 0.06x |
| Permute | 805 ms | 166 ms | 166 ms | 1,699 ms | 0.47x | 0.10x | 0.10x |
| Queens | 615 ms | 105 ms | 103 ms | 1,064 ms | 0.58x | 0.10x | 0.10x |
| Sieve | 536 ms | 238 ms | 224 ms | 1,222 ms | 0.44x | 0.19x | 0.18x |
| Storage | 1,504 ms | 661 ms | 676 ms | 1,681 ms | 0.89x | 0.39x | 0.40x |
| Towers | 833 ms | 154 ms | 152 ms | 1,561 ms | 0.53x | 0.10x | 0.10x |
| **Total** | **16,386 ms** | **4,125 ms** | **4,065 ms** | **25,931 ms** | **0.63x** | **0.16x** | **0.16x** |

### Web Tooling

V8's Web Tooling Benchmark runs eighteen tools of a web build once each:
code that is warm and seldom hot. Each tool gave the same result in every
go-quickjs column.

| Tool | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `acorn` | 1,040 ms | 967 ms | 851 ms | 1,646 ms | 0.63x | 0.59x | 0.52x |
| `babel` | 3,665 ms | 2,474 ms | 2,429 ms | 4,901 ms | 0.75x | 0.50x | 0.50x |
| `babel-minify` | 500 ms | 790 ms | 648 ms | 521 ms | 0.96x | 1.52x | 1.24x |
| `babylon` | 676 ms | 947 ms | 847 ms | 988 ms | 0.68x | 0.96x | 0.86x |
| `buble` | 520 ms | 627 ms | 589 ms | 519 ms | 1.00x | 1.21x | 1.14x |
| `chai` | 361 ms | 439 ms | 372 ms | 335 ms | 1.08x | 1.31x | 1.11x |
| `coffeescript` | 562 ms | 1,352 ms | 840 ms | 11,338 ms | 0.05x | 0.12x | 0.07x |
| `espree` | 1,168 ms | 1,183 ms | 982 ms | 2,202 ms | 0.53x | 0.54x | 0.45x |
| `esprima` | 909 ms | 385 ms | 420 ms | 1,291 ms | 0.70x | 0.30x | 0.33x |
| `jshint` | 594 ms | 918 ms | 776 ms | 545 ms | 1.09x | 1.69x | 1.42x |
| `lebab` | 677 ms | 912 ms | 878 ms | 676 ms | 1.00x | 1.35x | 1.30x |
| `postcss` | 653 ms | 818 ms | 766 ms | 756 ms | 0.86x | 1.08x | 1.01x |
| `prepack` | 587 ms | 896 ms | 788 ms | 562 ms | 1.05x | 1.60x | 1.40x |
| `prettier` | 487 ms | 759 ms | 740 ms | 846 ms | 0.58x | 0.90x | 0.87x |
| `source-map` | 403 ms | 293 ms | 264 ms | 854 ms | 0.47x | 0.34x | 0.31x |
| `terser` | 198 ms | 456 ms | 387 ms | 239 ms | 0.83x | 1.91x | 1.62x |
| `typescript` | 390 ms | 1,404 ms | 1,158 ms | 399 ms | 0.98x | 3.52x | 2.90x |
| `uglify-js` | 831 ms | 1,685 ms | 1,582 ms | 817 ms | 1.02x | 2.06x | 1.94x |
| **Total** | **17,502 ms** | **20,308 ms** | **18,038 ms** | **35,542 ms** | **0.49x** | **0.57x** | **0.51x** |

goja took 98,247 ms for the same work, 5.6 times go-quickjs's time. The
JIT is ahead of the interpreter on `acorn`, `babel`, `esprima` and
`source-map`, level with it on `espree`, and behind it on the other
tools: it compiles code that runs too few times to pay back, and some
deep calls in tail position still leave its code (jit-design.md, "Web
Tooling: what the JIT loses there"). The tools run one after another in
a process, so each moves with where the collector's cycles land.

### Server rendering

A shop's page rendered by React 18 on the server. Render is one runtime
rendering it again and again; FirstRender is five fresh runtimes, each
loading React and rendering once, which QuickJS's runner cannot do.

| ssr | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| FirstRender | 143 ms | 209 ms | 188 ms |  |  |  |  |
| Render | 1,064 ms | 501 ms | 476 ms | 1,888 ms | 0.56x | 0.27x | 0.25x |

### Micro-benchmarks

QuickJS's [`tests/microbench.js`](https://github.com/bellard/quickjs/blob/master/tests/microbench.js)
and our `microbench_extra.js`, of what it has none of, time one operation
a test: each is given the work QuickJS takes about 150 ms for, and the
figure is the fastest of three processes. By the geometric mean of each
test's time over QuickJS's:

| Tests | go-quickjs | JIT | JIT background | go-quickjs slower / faster / within 5% |
|---|---:|---:|---:|---:|
| microbench.js, 71 tests | 0.40x | 0.16x | 0.17x | 1 / 68 / 2 |
| microbench_extra.js, 422 tests | 0.47x | 0.17x | 0.18x | 43 / 359 / 20 |

`sort_bench`, which times no single operation, is left out, as is the
test QuickJS cannot run. The largest gaps either way:

| Test | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `index_proto_read` | 87.7 ns | 49.9 ns | 47.3 ns | 33.3 ns | 2.64x | 1.50x | 1.42x |
| `array_literal_empty` | 66.4 ns | 1.40 ns | 1.47 ns | 39.6 ns | 1.68x | 0.04x | 0.04x |
| `regexp_replace_utf16` | 1,429 ns | 778 ns | 751 ns | 883 ns | 1.62x | 0.88x | 0.85x |
| `arguments_object` | 193 ns | 84.9 ns | 81.1 ns | 126 ns | 1.54x | 0.68x | 0.65x |
| `typed_u8_find` | 42.0 ns | 7.08 ns | 8.19 ns | 28.3 ns | 1.48x | 0.25x | 0.29x |
| … | | | | | | | |
| `spread_call_64` | 75.4 ns | 68.2 ns | 65.5 ns | 2,519 ns | 0.03x | 0.03x | 0.03x |
| `spread_call_64_helper` | 75.0 ns | 68.2 ns | 65.7 ns | 2,542 ns | 0.03x | 0.03x | 0.03x |
| `json_parse_long` | 1,860 ns | 1,907 ns | 1,873 ns | 84,924 ns | 0.02x | 0.02x | 0.02x |
| `async_await` | 15.5 ns | 4.60 ns | 5.05 ns | 746 ns | 0.02x | 0.01x | 0.01x |
| `regexp_search_utf16` | 197 ns | 162 ns | 152 ns | 13,088 ns | 0.02x | 0.01x | 0.01x |

Of microbench.js's tests `weak_map_set` is slower than in QuickJS
(1.48x): a WeakMap holds each value on its key, so that a value referring
to its key does not keep it alive; `bigint256_arith` takes 1.02 times its
time. Most of the extra tests slower than in QuickJS are a built-in's
work in Go -- typed arrays' searches and callbacks, DataView, BigInt,
RegExp and JSON -- but four of the six slowest are the interpreter's
own: an index read that falls through to a prototype, an empty array
literal, an arguments object, and a plain object given index keys by
keyed stores.

## Loading large bundles

Two unmodified MIT-licensed builds, each file's SHA-256 pinned:
[Three.js r160][three-bundle] (1,315,993 bytes, [license][three-license])
and [Babel standalone 7.26.10][babel-bundle] (3,014,882 bytes,
[license][babel-license]).

| Bundle | Compile | First load | Compiler MB/op | Load MB/op | Peak load RSS |
|---|---:|---:|---:|---:|---:|
| Three.js | 17.95 ms | 67.28 ms | 3.65 | 25.98 | 44.54 MiB |
| Babel | 43.68 ms | 326.16 ms | 10.24 | 78.62 | 96.24 MiB |

Compile is `BenchmarkCompileBundle`, the parsed AST compiled anew each
iteration, the median of five processes. First load is
`BenchmarkLoadBundle`, parsing, compiling and running the bundle in a new
runtime, one load in each of twenty processes a bundle. Both ran with the
JIT off, `GOMAXPROCS=1` and `TZ=UTC`, built with `CGO_ENABLED=0 -pgo=off
-trimpath`. MB/op is decimal MB allocated; peak RSS is the test process's
peak working set. The `qjs` binary, built the same way, is 45,914,624
bytes for windows/amd64, and 60,433,920 with `-tags quickjs_jit`. To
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
  Three.js's first load takes about 66 ms run alone, where the table's 67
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
