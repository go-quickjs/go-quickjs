# Benchmarks

Every figure here was measured at `fd194b79` on 2026-12-23, on an AMD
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
QuickJS's time over the V8 suite, 0.42 over Octane, 0.62 over Are We Fast
Yet, 0.49 over the Web Tooling Benchmark and 0.56 for a React server
render. With the JIT in the background those are 0.16, 0.20, 0.16, 0.49
and 0.25. QuickJS's own micro-benchmarks take 0.39 times its time by the
geometric mean (0.16 with the JIT in the background), and ours, of what
they leave out, 0.46 (0.17). Against goja, the V8 suite's composite score
is 11.8 times goja's, and 48.1 times with the JIT in the background.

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
| Richards | 1,448 | 10,464 | 9,563 | 176 | 8.23x | 59.45x | 54.34x |
| DeltaBlue | 1,678 | 13,448 | 12,536 | 225 | 7.46x | 59.77x | 55.72x |
| Crypto | 2,306 | 12,662 | 12,810 | 111 | 20.77x | 114.07x | 115.41x |
| RayTrace | 3,663 | 16,215 | 15,878 | 286 | 12.81x | 56.70x | 55.52x |
| EarleyBoyer | 4,818 | 10,432 | 10,700 | 493 | 9.77x | 21.16x | 21.70x |
| RegExp | 2,751 | 10,557 | 10,888 | 230 | 11.96x | 45.90x | 47.34x |
| Splay | 6,316 | 9,151 | 9,027 | 862 | 7.33x | 10.62x | 10.47x |
| NavierStokes | 4,961 | 24,093 | 24,462 | 184 | 26.96x | 130.94x | 132.95x |
| **Composite** | **3,094** | **12,719** | **12,607** | **262** | **11.81x** | **48.55x** | **48.12x** |

The composite is the median of the three printed composites. A faster
engine does more work in score mode, so the totals below are not
equal-work figures; CPU time includes the collector's threads:

| Metric | go-quickjs | JIT | JIT background | goja | go-quickjs against goja |
|---|---:|---:|---:|---:|---:|
| Wall time | 23.5 s | 20.2 s | 20.2 s | 118.0 s | 5.02x faster |
| CPU time | 27.3 s | 27.9 s | 28.4 s | 149.3 s | 81.7% less |
| Allocated | 3.80 GiB | 8.52 GiB | 8.56 GiB | 25.97 GiB | 85.4% less |

## Compared with C QuickJS

Milliseconds for the same fixed work, the median of three fresh processes
(lower is better). The V8 suite's fixed work is each workload's setup,
runs and teardown, three times in a process:

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 7.7 ms | 10.9 ms | 12.2 ms | 11.5 ms | 0.67x | 0.95x | 1.06x |
| DeltaBlue | 12.3 ms | 24.0 ms | 18.5 ms | 25.1 ms | 0.49x | 0.96x | 0.74x |
| Crypto | 155 ms | 43.7 ms | 40.2 ms | 333 ms | 0.47x | 0.13x | 0.12x |
| RayTrace | 62.9 ms | 41.0 ms | 34.6 ms | 157 ms | 0.40x | 0.26x | 0.22x |
| EarleyBoyer | 159 ms | 92.6 ms | 87.0 ms | 417 ms | 0.38x | 0.22x | 0.21x |
| RegExp | 149 ms | 108 ms | 105 ms | 882 ms | 0.17x | 0.12x | 0.12x |
| Splay | 133 ms | 84.0 ms | 84.2 ms | 543 ms | 0.24x | 0.15x | 0.16x |
| NavierStokes | 101 ms | 37.0 ms | 27.6 ms | 196 ms | 0.51x | 0.19x | 0.14x |
| **Total** | **802 ms** | **455 ms** | **423 ms** | **2,612 ms** | **0.31x** | **0.17x** | **0.16x** |

The suite's own scores, which time warm runs only, the median of three
(higher is better):

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 1,448 | 10,464 | 9,563 | 935 | 1.55x | 11.19x | 10.23x |
| DeltaBlue | 1,678 | 13,448 | 12,536 | 820 | 2.05x | 16.40x | 15.29x |
| Crypto | 2,306 | 12,662 | 12,810 | 1,081 | 2.13x | 11.71x | 11.85x |
| RayTrace | 3,663 | 16,215 | 15,878 | 1,549 | 2.36x | 10.47x | 10.25x |
| EarleyBoyer | 4,818 | 10,432 | 10,700 | 2,115 | 2.28x | 4.93x | 5.06x |
| RegExp | 2,751 | 10,557 | 10,888 | 427 | 6.44x | 24.72x | 25.50x |
| Splay | 6,316 | 9,151 | 9,027 | 3,317 | 1.90x | 2.76x | 2.72x |
| NavierStokes | 4,961 | 24,093 | 24,462 | 2,415 | 2.05x | 9.98x | 10.13x |
| **Composite** | **3,094** | **12,719** | **12,607** | **1,312** | **2.36x** | **9.69x** | **9.61x** |

The composite is the median of the three printed composites: 2.36, 9.69
and 9.61 times QuickJS's.

### Octane and Are We Fast Yet

Octane 2.0 adds larger programs to the V8 suite's, zlib and Mandreel
compiled from C and C++; its fixed work is one run of each, so compiling
counts. Are We Fast Yet's benchmarks are written alike in every language.

| Octane | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 3.2 ms | 5.5 ms | 6.4 ms | 4.0 ms | 0.80x | 1.38x | 1.60x |
| DeltaBlue | 5.4 ms | 9.1 ms | 6.8 ms | 8.0 ms | 0.68x | 1.14x | 0.85x |
| Crypto | 54.6 ms | 20.0 ms | 16.2 ms | 113 ms | 0.48x | 0.18x | 0.14x |
| RayTrace | 20.1 ms | 25.3 ms | 22.1 ms | 51.0 ms | 0.39x | 0.50x | 0.43x |
| EarleyBoyer | 55.5 ms | 43.2 ms | 46.1 ms | 142 ms | 0.39x | 0.30x | 0.32x |
| RegExp | 128 ms | 98.5 ms | 82.8 ms | 482 ms | 0.27x | 0.20x | 0.17x |
| Splay | 119 ms | 66.5 ms | 89.1 ms | 526 ms | 0.23x | 0.13x | 0.17x |
| NavierStokes | 41.3 ms | 19.9 ms | 14.0 ms | 67.0 ms | 0.62x | 0.30x | 0.21x |
| PdfJS | 193 ms | 189 ms | 148 ms | 380 ms | 0.51x | 0.50x | 0.39x |
| Mandreel | 2,588 ms | 640 ms | 539 ms | 3,382 ms | 0.77x | 0.19x | 0.16x |
| Gameboy | 386 ms | 237 ms | 182 ms | 465 ms | 0.83x | 0.51x | 0.39x |
| CodeLoad | 10.3 ms | 12.2 ms | 12.0 ms | 13.5 ms | 0.76x | 0.90x | 0.89x |
| Box2D | 89.4 ms | 102 ms | 85.4 ms | 156 ms | 0.57x | 0.66x | 0.55x |
| zlib | 1,596 ms | 462 ms | 445 ms | 8,469 ms | 0.19x | 0.05x | 0.05x |
| Typescript | 1,515 ms | 1,738 ms | 1,382 ms | 2,148 ms | 0.71x | 0.81x | 0.64x |
| **Total** | **7,090 ms** | **3,971 ms** | **3,349 ms** | **17,038 ms** | **0.42x** | **0.23x** | **0.20x** |

| Are We Fast Yet | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| DeltaBlue | 578 ms | 277 ms | 279 ms | 746 ms | 0.78x | 0.37x | 0.37x |
| Richards | 3,250 ms | 504 ms | 493 ms | 4,916 ms | 0.66x | 0.10x | 0.10x |
| Json | 1,036 ms | 200 ms | 194 ms | 1,351 ms | 0.77x | 0.15x | 0.14x |
| CD | 1,610 ms | 364 ms | 378 ms | 2,866 ms | 0.56x | 0.13x | 0.13x |
| Havlak | 3,398 ms | 1,011 ms | 1,026 ms | 4,502 ms | 0.75x | 0.22x | 0.23x |
| Bounce | 734 ms | 133 ms | 135 ms | 1,502 ms | 0.49x | 0.09x | 0.09x |
| List | 528 ms | 140 ms | 139 ms | 1,253 ms | 0.42x | 0.11x | 0.11x |
| Mandelbrot | 178 ms | 42.4 ms | 42.9 ms | 693 ms | 0.26x | 0.06x | 0.06x |
| NBody | 677 ms | 60.5 ms | 60.9 ms | 1,028 ms | 0.66x | 0.06x | 0.06x |
| Permute | 817 ms | 153 ms | 150 ms | 1,685 ms | 0.48x | 0.09x | 0.09x |
| Queens | 624 ms | 99.1 ms | 98.7 ms | 1,071 ms | 0.58x | 0.09x | 0.09x |
| Sieve | 546 ms | 224 ms | 230 ms | 1,230 ms | 0.44x | 0.18x | 0.19x |
| Storage | 1,497 ms | 648 ms | 677 ms | 1,695 ms | 0.88x | 0.38x | 0.40x |
| Towers | 839 ms | 151 ms | 150 ms | 1,585 ms | 0.53x | 0.10x | 0.09x |
| **Total** | **16,321 ms** | **4,084 ms** | **4,184 ms** | **26,216 ms** | **0.62x** | **0.16x** | **0.16x** |

### Web Tooling

V8's Web Tooling Benchmark runs eighteen tools of a web build once each:
code that is warm and seldom hot. Each tool gave the same result in every
go-quickjs column.

| Tool | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `acorn` | 1,025 ms | 970 ms | 884 ms | 1,669 ms | 0.61x | 0.58x | 0.53x |
| `babel` | 3,690 ms | 2,314 ms | 2,250 ms | 4,998 ms | 0.74x | 0.46x | 0.45x |
| `babel-minify` | 499 ms | 739 ms | 616 ms | 519 ms | 0.96x | 1.43x | 1.19x |
| `babylon` | 650 ms | 841 ms | 506 ms | 999 ms | 0.65x | 0.84x | 0.51x |
| `buble` | 489 ms | 621 ms | 593 ms | 511 ms | 0.96x | 1.22x | 1.16x |
| `chai` | 346 ms | 413 ms | 358 ms | 336 ms | 1.03x | 1.23x | 1.06x |
| `coffeescript` | 574 ms | 1,335 ms | 894 ms | 11,095 ms | 0.05x | 0.12x | 0.08x |
| `espree` | 1,134 ms | 1,120 ms | 1,007 ms | 2,205 ms | 0.51x | 0.51x | 0.46x |
| `esprima` | 897 ms | 373 ms | 396 ms | 1,278 ms | 0.70x | 0.29x | 0.31x |
| `jshint` | 588 ms | 915 ms | 782 ms | 543 ms | 1.08x | 1.69x | 1.44x |
| `lebab` | 659 ms | 1,022 ms | 908 ms | 669 ms | 0.98x | 1.53x | 1.36x |
| `postcss` | 700 ms | 798 ms | 738 ms | 733 ms | 0.95x | 1.09x | 1.01x |
| `prepack` | 582 ms | 944 ms | 831 ms | 573 ms | 1.02x | 1.65x | 1.45x |
| `prettier` | 528 ms | 737 ms | 589 ms | 850 ms | 0.62x | 0.87x | 0.69x |
| `source-map` | 426 ms | 251 ms | 257 ms | 859 ms | 0.50x | 0.29x | 0.30x |
| `terser` | 207 ms | 537 ms | 436 ms | 240 ms | 0.86x | 2.23x | 1.81x |
| `typescript` | 464 ms | 1,391 ms | 1,034 ms | 406 ms | 1.14x | 3.43x | 2.55x |
| `uglify-js` | 873 ms | 1,736 ms | 1,663 ms | 834 ms | 1.05x | 2.08x | 1.99x |
| **Total** | **17,426 ms** | **19,788 ms** | **17,364 ms** | **35,602 ms** | **0.49x** | **0.56x** | **0.49x** |

goja took 99,306 ms for the same work, 5.7 times go-quickjs's time. The
JIT is ahead of the interpreter on `acorn`, `babel`, `esprima` and
`source-map`, level with it on `espree`, and behind it on the other
tools: it compiles code that runs too few times to pay back, and some
deep calls in tail position still leave its code (jit-design.md, "Web
Tooling: what the JIT loses there"). In the background it is ahead on
`babylon` and `espree` too, and level with the interpreter over all the
tools. The tools run one after another in a process, so each moves with
where the collector's cycles land.

### Server rendering

A shop's page rendered by React 18 on the server. Render is one runtime
rendering it again and again; FirstRender is five fresh runtimes, each
loading React and rendering once, which QuickJS's runner cannot do.

| ssr | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| FirstRender | 141 ms | 205 ms | 187 ms |  |  |  |  |
| Render | 1,066 ms | 510 ms | 486 ms | 1,907 ms | 0.56x | 0.27x | 0.25x |

### Micro-benchmarks

QuickJS's [`tests/microbench.js`](https://github.com/bellard/quickjs/blob/master/tests/microbench.js)
and our `microbench_extra.js`, of what it has none of, time one operation
a test: each is given the work QuickJS takes about 150 ms for, and the
figure is the fastest of three processes. By the geometric mean of each
test's time over QuickJS's:

| Tests | go-quickjs | JIT | JIT background | go-quickjs slower / faster / within 5% |
|---|---:|---:|---:|---:|
| microbench.js, 71 tests | 0.39x | 0.15x | 0.16x | 1 / 69 / 1 |
| microbench_extra.js, 424 tests | 0.46x | 0.16x | 0.17x | 36 / 367 / 21 |

`sort_bench`, which times no single operation, is left out, as is the
test QuickJS cannot run. The largest gaps either way:

| Test | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `array_literal_empty` | 67.4 ns | 1.39 ns | 1.56 ns | 40.4 ns | 1.67x | 0.03x | 0.04x |
| `scope_chain` | 568 ns | 224 ns | 216 ns | 358 ns | 1.59x | 0.62x | 0.60x |
| `regexp_replace_utf16` | 1,392 ns | 550 ns | 572 ns | 895 ns | 1.56x | 0.61x | 0.64x |
| `typed_u8_find` | 42.0 ns | 7.24 ns | 8.47 ns | 28.8 ns | 1.46x | 0.25x | 0.29x |
| `arguments_object` | 191 ns | 82.0 ns | 85.2 ns | 133 ns | 1.44x | 0.62x | 0.64x |
| … | | | | | | | |
| `spread_call_64_helper` | 78.8 ns | 68.0 ns | 66.3 ns | 2,558 ns | 0.03x | 0.03x | 0.03x |
| `spread_call_64` | 76.9 ns | 68.5 ns | 65.5 ns | 2,566 ns | 0.03x | 0.03x | 0.03x |
| `json_parse_long` | 1,853 ns | 1,916 ns | 1,930 ns | 84,168 ns | 0.02x | 0.02x | 0.02x |
| `async_await` | 15.5 ns | 5.34 ns | 5.59 ns | 759 ns | 0.02x | 0.01x | 0.01x |
| `regexp_search_utf16` | 196 ns | 157 ns | 159 ns | 13,167 ns | 0.01x | 0.01x | 0.01x |

Of microbench.js's tests `weak_map_set` is slower than in QuickJS
(1.08x): a WeakMap holds each value on its key, so that a value referring
to its key does not keep it alive; `bigint256_arith` takes 1.03 times its
time. Most of the extra tests slower than in QuickJS are a built-in's
work in Go -- typed arrays' searches and callbacks, DataView, BigInt,
RegExp and JSON -- but two of the six slowest are the interpreter's own:
an empty array literal and an arguments object.

## Loading large bundles

Two unmodified MIT-licensed builds, each file's SHA-256 pinned:
[Three.js r160][three-bundle] (1,315,993 bytes, [license][three-license])
and [Babel standalone 7.26.10][babel-bundle] (3,014,882 bytes,
[license][babel-license]).

| Bundle | Compile | First load | Compiler MB/op | Load MB/op | Peak load RSS |
|---|---:|---:|---:|---:|---:|
| Three.js | 16.79 ms | 54.37 ms | 3.39 | 17.83 | 35.60 MiB |
| Babel | 45.02 ms | 331.86 ms | 10.13 | 77.02 | 87.65 MiB |

Compile is `BenchmarkCompileBundle`, the parsed AST compiled anew each
iteration, the median of five processes. First load is
`BenchmarkLoadBundle`, parsing, compiling and running the bundle in a new
runtime, one load in each of twenty processes a bundle. Both ran with the
JIT off, `GOMAXPROCS=1` and `TZ=UTC`, built with `CGO_ENABLED=0 -pgo=off
-trimpath`. MB/op is decimal MB allocated; peak RSS is the test process's
peak working set. The `qjs` binary, built the same way, is 46,125,568
bytes for windows/amd64, and 60,967,424 with `-tags quickjs_jit`. To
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
  Three.js's first load takes about 53 ms run alone, where the table's 54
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
