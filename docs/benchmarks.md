# Benchmarks

Every figure here was measured at `ac326dd8` on 2026-12-13, but for the
large bundles' (`9baa6190`, [below](#loading-large-bundles)), on an AMD Ryzen
5 3600 under Windows 10 with Go 1.27.3, against C QuickJS 2026-06-04 and
goja `a177d211bf60` ([how](#how-these-were-measured)). How the engine gets
there is in [register-interpreter.md](register-interpreter.md),
[the JIT's design](../internal/jit/README.md) and [jit-design.md](jit-design.md).

**go-quickjs** is the default, the register interpreter. **JIT** is a
build with `-tags quickjs_jit` compiling on the runtime's goroutine
(`WithJITBackground(false)`); **JIT background** compiles on others, as
`WithJIT` and `qjs --jit` do by default where GOMAXPROCS is more than 1.
The JIT is optional and experimental.

## Summary

Against C QuickJS, for the same fixed work, go-quickjs takes 0.31 times
QuickJS's time over the V8 suite, 0.42 over Octane, 0.63 over Are We Fast
Yet, 0.58 over the Web Tooling Benchmark and 0.55 for a React server
render. With the JIT in the background those are 0.17, 0.20, 0.16, 0.72
and 0.26. QuickJS's own micro-benchmarks take 0.40 times its time by the
geometric mean (0.18 with the JIT in the background), and ours, of what
they leave out, 0.48 (0.18). Against goja, the V8 suite's composite score
is 11.7 times goja's, and 43.1 times with the JIT in the background.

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
| Richards | 1,467 | 7,610 | 7,335 | 177 | 8.29x | 42.99x | 41.44x |
| DeltaBlue | 1,696 | 12,470 | 12,424 | 226 | 7.50x | 55.18x | 54.97x |
| Crypto | 2,338 | 11,444 | 11,340 | 112 | 20.88x | 102.18x | 101.25x |
| RayTrace | 3,707 | 15,213 | 15,524 | 290 | 12.78x | 52.46x | 53.53x |
| EarleyBoyer | 4,756 | 9,914 | 10,131 | 499 | 9.53x | 19.87x | 20.30x |
| RegExp | 2,777 | 10,243 | 10,536 | 233 | 11.92x | 43.96x | 45.22x |
| Splay | 6,324 | 9,673 | 9,452 | 926 | 6.83x | 10.45x | 10.21x |
| NavierStokes | 4,923 | 18,882 | 18,938 | 187 | 26.33x | 100.97x | 101.27x |
| **Composite** | **3,111** | **11,401** | **11,520** | **267** | **11.65x** | **42.70x** | **43.15x** |

The composite is the median of the three printed composites. A faster
engine does more work in score mode, so the totals below are not
equal-work figures; CPU time includes the collector's threads:

| Metric | go-quickjs | JIT | JIT background | goja | go-quickjs against goja |
|---|---:|---:|---:|---:|---:|
| Wall time | 23.5 s | 20.2 s | 20.2 s | 116.5 s | 4.96x faster |
| CPU time | 27.4 s | 28.0 s | 28.4 s | 147.0 s | 81.4% less |
| Allocated | 3.77 GiB | 8.14 GiB | 8.41 GiB | 25.98 GiB | 85.5% less |

## Compared with C QuickJS

Milliseconds for the same fixed work, the median of three fresh processes
(lower is better). The V8 suite's fixed work is each workload's setup,
runs and teardown, three times in a process:

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 7.6 ms | 11.1 ms | 11.3 ms | 11.3 ms | 0.67x | 0.98x | 1.00x |
| DeltaBlue | 12.4 ms | 21.4 ms | 15.7 ms | 23.9 ms | 0.52x | 0.90x | 0.66x |
| Crypto | 153 ms | 44.4 ms | 38.6 ms | 331 ms | 0.46x | 0.13x | 0.12x |
| RayTrace | 62.4 ms | 44.2 ms | 36.3 ms | 145 ms | 0.43x | 0.31x | 0.25x |
| EarleyBoyer | 159 ms | 94.0 ms | 89.9 ms | 396 ms | 0.40x | 0.24x | 0.23x |
| RegExp | 151 ms | 114 ms | 102 ms | 959 ms | 0.16x | 0.12x | 0.11x |
| Splay | 122 ms | 79.3 ms | 80.3 ms | 490 ms | 0.25x | 0.16x | 0.16x |
| NavierStokes | 100 ms | 37.9 ms | 32.0 ms | 188 ms | 0.53x | 0.20x | 0.17x |
| **Total** | **790 ms** | **470 ms** | **430 ms** | **2,585 ms** | **0.31x** | **0.18x** | **0.17x** |

The suite's own scores, which time warm runs only, the median of three
(higher is better):

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 1,467 | 7,610 | 7,335 | 937 | 1.57x | 8.12x | 7.83x |
| DeltaBlue | 1,696 | 12,470 | 12,424 | 817 | 2.08x | 15.26x | 15.21x |
| Crypto | 2,338 | 11,444 | 11,340 | 1,087 | 2.15x | 10.53x | 10.43x |
| RayTrace | 3,707 | 15,213 | 15,524 | 1,542 | 2.40x | 9.87x | 10.07x |
| EarleyBoyer | 4,756 | 9,914 | 10,131 | 2,113 | 2.25x | 4.69x | 4.79x |
| RegExp | 2,777 | 10,243 | 10,536 | 392 | 7.08x | 26.13x | 26.88x |
| Splay | 6,324 | 9,673 | 9,452 | 3,289 | 1.92x | 2.94x | 2.87x |
| NavierStokes | 4,923 | 18,882 | 18,938 | 2,378 | 2.07x | 7.94x | 7.96x |
| **Composite** | **3,111** | **11,401** | **11,520** | **1,303** | **2.39x** | **8.75x** | **8.84x** |

The composite is the median of the three printed composites: 2.39, 8.75
and 8.84 times QuickJS's.

### Octane and Are We Fast Yet

Octane 2.0 adds larger programs to the V8 suite's, zlib and Mandreel
compiled from C and C++; its fixed work is one run of each, so compiling
counts. Are We Fast Yet's benchmarks are written alike in every language.

| Octane | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 2.9 ms | 5.4 ms | 6.5 ms | 3.9 ms | 0.74x | 1.38x | 1.67x |
| DeltaBlue | 4.7 ms | 8.3 ms | 6.5 ms | 7.9 ms | 0.59x | 1.05x | 0.82x |
| Crypto | 52.1 ms | 20.5 ms | 16.6 ms | 111 ms | 0.47x | 0.19x | 0.15x |
| RayTrace | 20.8 ms | 28.0 ms | 21.9 ms | 51.6 ms | 0.40x | 0.54x | 0.42x |
| EarleyBoyer | 54.5 ms | 41.1 ms | 38.8 ms | 139 ms | 0.39x | 0.30x | 0.28x |
| RegExp | 123 ms | 86.9 ms | 93.4 ms | 518 ms | 0.24x | 0.17x | 0.18x |
| Splay | 109 ms | 81.0 ms | 65.4 ms | 478 ms | 0.23x | 0.17x | 0.14x |
| NavierStokes | 40.7 ms | 19.5 ms | 16.9 ms | 68.3 ms | 0.60x | 0.29x | 0.25x |
| PdfJS | 191 ms | 172 ms | 167 ms | 376 ms | 0.51x | 0.46x | 0.44x |
| Mandreel | 2,408 ms | 562 ms | 483 ms | 3,376 ms | 0.71x | 0.17x | 0.14x |
| Gameboy | 394 ms | 222 ms | 164 ms | 460 ms | 0.86x | 0.48x | 0.36x |
| CodeLoad | 13.3 ms | 13.7 ms | 13.9 ms | 12.9 ms | 1.03x | 1.06x | 1.08x |
| Box2D | 88.9 ms | 89.4 ms | 66.1 ms | 153 ms | 0.58x | 0.58x | 0.43x |
| zlib | 1,614 ms | 482 ms | 460 ms | 8,263 ms | 0.20x | 0.06x | 0.06x |
| Typescript | 1,472 ms | 1,751 ms | 1,386 ms | 2,116 ms | 0.70x | 0.83x | 0.66x |
| **Total** | **6,974 ms** | **3,957 ms** | **3,387 ms** | **16,746 ms** | **0.42x** | **0.24x** | **0.20x** |

| Are We Fast Yet | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| DeltaBlue | 559 ms | 284 ms | 279 ms | 729 ms | 0.77x | 0.39x | 0.38x |
| Richards | 3,231 ms | 521 ms | 527 ms | 4,818 ms | 0.67x | 0.11x | 0.11x |
| Json | 1,032 ms | 207 ms | 204 ms | 1,346 ms | 0.77x | 0.15x | 0.15x |
| CD | 1,574 ms | 382 ms | 388 ms | 2,836 ms | 0.56x | 0.13x | 0.14x |
| Havlak | 3,421 ms | 988 ms | 998 ms | 4,311 ms | 0.79x | 0.23x | 0.23x |
| Bounce | 722 ms | 143 ms | 143 ms | 1,485 ms | 0.49x | 0.10x | 0.10x |
| List | 517 ms | 148 ms | 149 ms | 1,241 ms | 0.42x | 0.12x | 0.12x |
| Mandelbrot | 176 ms | 41.7 ms | 42.2 ms | 688 ms | 0.26x | 0.06x | 0.06x |
| NBody | 668 ms | 72.6 ms | 71.9 ms | 1,025 ms | 0.65x | 0.07x | 0.07x |
| Permute | 805 ms | 165 ms | 165 ms | 1,680 ms | 0.48x | 0.10x | 0.10x |
| Queens | 612 ms | 111 ms | 109 ms | 1,056 ms | 0.58x | 0.10x | 0.10x |
| Sieve | 559 ms | 296 ms | 266 ms | 1,215 ms | 0.46x | 0.24x | 0.22x |
| Storage | 1,476 ms | 661 ms | 655 ms | 1,645 ms | 0.90x | 0.40x | 0.40x |
| Towers | 831 ms | 162 ms | 159 ms | 1,552 ms | 0.54x | 0.10x | 0.10x |
| **Total** | **16,170 ms** | **4,191 ms** | **4,188 ms** | **25,690 ms** | **0.63x** | **0.16x** | **0.16x** |

### Web Tooling

V8's Web Tooling Benchmark runs eighteen tools of a web build once each:
code that is warm and seldom hot. Each tool gave the same result in every
go-quickjs column.

| Tool | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `acorn` | 999 ms | 990 ms | 896 ms | 1,676 ms | 0.60x | 0.59x | 0.53x |
| `babel` | 3,830 ms | 6,591 ms | 2,620 ms | 4,809 ms | 0.80x | 1.37x | 0.54x |
| `babel-minify` | 494 ms | 1,390 ms | 1,176 ms | 513 ms | 0.96x | 2.71x | 2.29x |
| `babylon` | 675 ms | 1,206 ms | 922 ms | 974 ms | 0.69x | 1.24x | 0.95x |
| `buble` | 504 ms | 1,086 ms | 1,014 ms | 498 ms | 1.01x | 2.18x | 2.03x |
| `chai` | 338 ms | 488 ms | 493 ms | 334 ms | 1.01x | 1.46x | 1.48x |
| `coffeescript` | 1,333 ms | 2,189 ms | 2,025 ms | 11,982 ms | 0.11x | 0.18x | 0.17x |
| `espree` | 1,503 ms | 1,508 ms | 1,402 ms | 2,324 ms | 0.65x | 0.65x | 0.60x |
| `esprima` | 1,557 ms | 2,474 ms | 2,314 ms | 1,254 ms | 1.24x | 1.97x | 1.85x |
| `jshint` | 832 ms | 1,392 ms | 1,330 ms | 537 ms | 1.55x | 2.59x | 2.48x |
| `lebab` | 830 ms | 1,240 ms | 1,194 ms | 663 ms | 1.25x | 1.87x | 1.80x |
| `postcss` | 677 ms | 915 ms | 898 ms | 713 ms | 0.95x | 1.28x | 1.26x |
| `prepack` | 693 ms | 1,392 ms | 1,237 ms | 554 ms | 1.25x | 2.51x | 2.23x |
| `prettier` | 724 ms | 1,278 ms | 1,191 ms | 834 ms | 0.87x | 1.53x | 1.43x |
| `source-map` | 741 ms | 746 ms | 772 ms | 841 ms | 0.88x | 0.89x | 0.92x |
| `terser` | 239 ms | 576 ms | 490 ms | 236 ms | 1.01x | 2.44x | 2.07x |
| `typescript` | 464 ms | 1,549 ms | 1,241 ms | 397 ms | 1.17x | 3.91x | 3.13x |
| `uglify-js` | 939 ms | 2,015 ms | 1,836 ms | 812 ms | 1.16x | 2.48x | 2.26x |
| **Total** | **20,866 ms** | **32,286 ms** | **25,904 ms** | **35,875 ms** | **0.58x** | **0.90x** | **0.72x** |

goja took 97,115 ms for the same work, 4.7 times go-quickjs's time. The
JIT is level with the interpreter on `acorn`, `espree` and `source-map`
and behind it on most other tools: it compiles code that runs too few
times to pay back, and some deep calls in tail position still leave its
code (jit-design.md, "Web Tooling: what the JIT loses there"). The tools
run one after another in a process, so each moves with where the
collector's cycles land; `babel` took about 2.6 s in two of the three
background processes and 6.5 s in the third and in every on-the-spot one.

### Server rendering

A shop's page rendered by React 18 on the server. Render is one runtime
rendering it again and again; FirstRender is five fresh runtimes, each
loading React and rendering once, which QuickJS's runner cannot do.

| ssr | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| FirstRender | 145 ms | 204 ms | 181 ms |  |  |  |  |
| Render | 1,041 ms | 492 ms | 491 ms | 1,887 ms | 0.55x | 0.26x | 0.26x |

### Micro-benchmarks

QuickJS's [`tests/microbench.js`](https://github.com/bellard/quickjs/blob/master/tests/microbench.js)
and our `microbench_extra.js`, of what it has none of, time one operation
a test: each is given the work QuickJS takes about 150 ms for, and the
figure is the fastest of three processes. By the geometric mean of each
test's time over QuickJS's:

| Tests | go-quickjs | JIT | JIT background | go-quickjs slower / faster / within 5% |
|---|---:|---:|---:|---:|
| microbench.js, 71 tests | 0.40x | 0.16x | 0.18x | 2 / 69 / 0 |
| microbench_extra.js, 413 tests | 0.48x | 0.17x | 0.18x | 49 / 343 / 21 |

`sort_bench`, which times no single operation, is left out, as is the
test QuickJS cannot run. The largest gaps either way:

| Test | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `try_throw_callee` | 216 ns | 259 ns | 258 ns | 93.2 ns | 2.32x | 2.78x | 2.77x |
| `regexp_replace_utf16` | 1,948 ns | 858 ns | 864 ns | 900 ns | 2.16x | 0.95x | 0.96x |
| `arguments_object` | 217 ns | 117 ns | 114 ns | 122 ns | 1.77x | 0.95x | 0.93x |
| `array_literal_empty` | 66.0 ns | 1.37 ns | 1.46 ns | 38.8 ns | 1.70x | 0.04x | 0.04x |
| `typed_u8_find` | 47.5 ns | 7.72 ns | 9.12 ns | 28.5 ns | 1.67x | 0.27x | 0.32x |
| … | | | | | | | |
| `spread_call_64` | 80.1 ns | 75.5 ns | 74.0 ns | 2,541 ns | 0.03x | 0.03x | 0.03x |
| `regexp_search_i` | 685 ns | 505 ns | 534 ns | 20,991 ns | 0.03x | 0.02x | 0.03x |
| `json_parse_long` | 1,830 ns | 1,866 ns | 1,871 ns | 82,667 ns | 0.02x | 0.02x | 0.02x |
| `async_await` | 15.5 ns | 4.91 ns | 5.40 ns | 774 ns | 0.02x | 0.01x | 0.01x |
| `regexp_search_utf16` | 204 ns | 153 ns | 152 ns | 13,380 ns | 0.02x | 0.01x | 0.01x |

Of microbench.js's tests `weak_map_set` is slower than in QuickJS
(1.53x): a WeakMap holds each value on its key, so that a value referring
to its key does not keep it alive; `bigint256_arith` takes 1.06 times its
time. The slowest extra tests are mostly a built-in's work in Go.

## Loading large bundles

Two unmodified MIT-licensed builds, each file's SHA-256 pinned:
[Three.js r160][three-bundle] (1,315,993 bytes, [license][three-license])
and [Babel standalone 7.26.10][babel-bundle] (3,014,882 bytes,
[license][babel-license]). These were measured at `9baa6190`; the
parser and the compiler have not changed since.

| Bundle | Compile | First load | Compiler MB/op | Load MB/op | Peak load RSS |
|---|---:|---:|---:|---:|---:|
| Three.js | 21.01 ms | 68.92 ms | 5.04 | 19.26 | 36.69 MiB |
| Babel | 55.68 ms | 401.68 ms | 13.28 | 86.17 | 103.66 MiB |

Compile is `BenchmarkCompileBundle`, the parsed AST compiled anew each
iteration, the median of five processes. First load is
`BenchmarkLoadBundle`, parsing, compiling and running the bundle in a new
runtime, one load in each of twenty processes a bundle. Both ran with the
JIT off, `GOMAXPROCS=1` and `TZ=UTC`, built with `CGO_ENABLED=0 -pgo=off
-trimpath`. MB/op is decimal MB allocated; peak RSS is the test process's
peak working set. The `qjs` binary, built the same way at `ac326dd8`, is
45,192,704 bytes for windows/amd64, and 58,834,944 with `-tags
quickjs_jit`. To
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
  Three.js's first load takes about 62 ms run alone, where the table's 69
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
