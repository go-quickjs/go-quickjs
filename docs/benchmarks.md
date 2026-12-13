# Benchmarks

Every figure here was measured at `9baa6190` on 2026-12-12, on an AMD Ryzen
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
Yet, 0.65 over the Web Tooling Benchmark and 0.56 for a React server
render. With the JIT in the background those are 0.17, 0.21, 0.16, 0.86
and 0.28. QuickJS's own micro-benchmarks take 0.40 times its time by the
geometric mean (0.18 with the JIT in the background), and ours, of what
they leave out, 0.48 (0.18). Against goja, the V8 suite's composite score
is 11.7 times goja's, and 42.6 times with the JIT in the background.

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
| Richards | 1,494 | 7,523 | 7,325 | 179 | 8.35x | 42.03x | 40.92x |
| DeltaBlue | 1,717 | 12,384 | 12,208 | 226 | 7.60x | 54.80x | 54.02x |
| Crypto | 2,357 | 11,550 | 11,536 | 111 | 21.23x | 104.05x | 103.93x |
| RayTrace | 3,821 | 15,302 | 15,257 | 297 | 12.87x | 51.52x | 51.37x |
| EarleyBoyer | 4,813 | 9,905 | 10,101 | 508 | 9.47x | 19.50x | 19.88x |
| RegExp | 2,797 | 10,293 | 10,675 | 234 | 11.95x | 43.99x | 45.62x |
| Splay | 6,381 | 11,466 | 9,543 | 872 | 7.32x | 13.15x | 10.94x |
| NavierStokes | 4,844 | 18,624 | 18,882 | 188 | 25.77x | 99.06x | 100.44x |
| **Composite** | **3,136** | **11,738** | **11,421** | **268** | **11.70x** | **43.80x** | **42.62x** |

The composite is the median of the three printed composites. A faster
engine does more work in score mode, so the totals below are not
equal-work figures; CPU time includes the collector's threads:

| Metric | go-quickjs | JIT | JIT background | goja | go-quickjs against goja |
|---|---:|---:|---:|---:|---:|
| Wall time | 23.4 s | 20.2 s | 20.2 s | 116.0 s | 4.95x faster |
| CPU time | 27.4 s | 27.8 s | 28.7 s | 146.3 s | 81.3% less |
| Allocated | 3.82 GiB | 8.31 GiB | 8.29 GiB | 25.99 GiB | 85.3% less |

## Compared with C QuickJS

Milliseconds for the same fixed work, the median of three fresh processes
(lower is better). The V8 suite's fixed work is each workload's setup,
runs and teardown, three times in a process:

| Workload | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 7.5 ms | 10.9 ms | 11.0 ms | 11.8 ms | 0.64x | 0.92x | 0.93x |
| DeltaBlue | 12.8 ms | 21.4 ms | 14.4 ms | 24.3 ms | 0.53x | 0.88x | 0.59x |
| Crypto | 153 ms | 44.6 ms | 39.5 ms | 331 ms | 0.46x | 0.13x | 0.12x |
| RayTrace | 62.5 ms | 44.1 ms | 38.1 ms | 153 ms | 0.41x | 0.29x | 0.25x |
| EarleyBoyer | 159 ms | 93.6 ms | 91.4 ms | 414 ms | 0.38x | 0.23x | 0.22x |
| RegExp | 150 ms | 111 ms | 104 ms | 861 ms | 0.17x | 0.13x | 0.12x |
| Splay | 123 ms | 77.9 ms | 77.5 ms | 496 ms | 0.25x | 0.16x | 0.16x |
| NavierStokes | 103 ms | 37.1 ms | 32.6 ms | 188 ms | 0.55x | 0.20x | 0.17x |
| **Total** | **792 ms** | **463 ms** | **431 ms** | **2,516 ms** | **0.31x** | **0.18x** | **0.17x** |

By the suite's own scores, which time warm runs only, the composite is
3,158, 11,654 and 11,492 against QuickJS's 1,320: 2.39, 8.83 and 8.71
times as high.

### Octane and Are We Fast Yet

Octane 2.0 adds larger programs to the V8 suite's, zlib and Mandreel
compiled from C and C++; its fixed work is one run of each, so compiling
counts. Are We Fast Yet's benchmarks are written alike in every language.

| Octane | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Richards | 2.8 ms | 5.6 ms | 6.5 ms | 4.0 ms | 0.70x | 1.40x | 1.62x |
| DeltaBlue | 4.9 ms | 8.6 ms | 6.7 ms | 7.9 ms | 0.62x | 1.09x | 0.85x |
| Crypto | 52.6 ms | 20.6 ms | 16.3 ms | 113 ms | 0.46x | 0.18x | 0.14x |
| RayTrace | 21.2 ms | 27.4 ms | 22.3 ms | 51.4 ms | 0.41x | 0.53x | 0.43x |
| EarleyBoyer | 57.4 ms | 45.4 ms | 54.9 ms | 143 ms | 0.40x | 0.32x | 0.38x |
| RegExp | 124 ms | 90.4 ms | 78.5 ms | 480 ms | 0.26x | 0.19x | 0.16x |
| Splay | 133 ms | 78.4 ms | 68.6 ms | 500 ms | 0.27x | 0.16x | 0.14x |
| NavierStokes | 40.8 ms | 21.0 ms | 16.6 ms | 68.0 ms | 0.60x | 0.31x | 0.24x |
| PdfJS | 178 ms | 191 ms | 177 ms | 382 ms | 0.47x | 0.50x | 0.46x |
| Mandreel | 2,464 ms | 577 ms | 478 ms | 3,408 ms | 0.72x | 0.17x | 0.14x |
| Gameboy | 388 ms | 228 ms | 174 ms | 464 ms | 0.84x | 0.49x | 0.37x |
| CodeLoad | 13.6 ms | 14.0 ms | 14.5 ms | 13.0 ms | 1.05x | 1.08x | 1.12x |
| Box2D | 88.9 ms | 91.4 ms | 66.8 ms | 158 ms | 0.56x | 0.58x | 0.42x |
| zlib | 1,600 ms | 488 ms | 466 ms | 8,334 ms | 0.19x | 0.06x | 0.06x |
| Typescript | 1,487 ms | 1,859 ms | 1,409 ms | 2,131 ms | 0.70x | 0.87x | 0.66x |
| **Total** | **7,078 ms** | **4,135 ms** | **3,458 ms** | **16,847 ms** | **0.42x** | **0.25x** | **0.21x** |

| Are We Fast Yet | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| DeltaBlue | 558 ms | 284 ms | 272 ms | 728 ms | 0.77x | 0.39x | 0.37x |
| Richards | 3,242 ms | 523 ms | 533 ms | 4,828 ms | 0.67x | 0.11x | 0.11x |
| Json | 1,032 ms | 208 ms | 212 ms | 1,336 ms | 0.77x | 0.16x | 0.16x |
| CD | 1,564 ms | 382 ms | 394 ms | 2,822 ms | 0.55x | 0.14x | 0.14x |
| Havlak | 3,434 ms | 979 ms | 990 ms | 4,280 ms | 0.80x | 0.23x | 0.23x |
| Bounce | 715 ms | 144 ms | 140 ms | 1,486 ms | 0.48x | 0.10x | 0.09x |
| List | 517 ms | 147 ms | 150 ms | 1,242 ms | 0.42x | 0.12x | 0.12x |
| Mandelbrot | 175 ms | 41.5 ms | 42.6 ms | 697 ms | 0.25x | 0.06x | 0.06x |
| NBody | 662 ms | 72.4 ms | 72.9 ms | 1,034 ms | 0.64x | 0.07x | 0.07x |
| Permute | 804 ms | 163 ms | 164 ms | 1,676 ms | 0.48x | 0.10x | 0.10x |
| Queens | 614 ms | 114 ms | 110 ms | 1,066 ms | 0.58x | 0.11x | 0.10x |
| Sieve | 554 ms | 274 ms | 260 ms | 1,212 ms | 0.46x | 0.23x | 0.21x |
| Storage | 1,498 ms | 685 ms | 678 ms | 1,659 ms | 0.90x | 0.41x | 0.41x |
| Towers | 834 ms | 162 ms | 159 ms | 1,552 ms | 0.54x | 0.10x | 0.10x |
| **Total** | **16,229 ms** | **4,198 ms** | **4,213 ms** | **25,746 ms** | **0.63x** | **0.16x** | **0.16x** |

### Web Tooling

V8's Web Tooling Benchmark runs eighteen tools of a web build once each:
code that is warm and seldom hot. Each tool gave the same result in every
go-quickjs column.

| Tool | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `acorn` | 1,062 ms | 1,199 ms | 1,124 ms | 1,631 ms | 0.65x | 0.74x | 0.69x |
| `babel` | 3,833 ms | 3,230 ms | 3,526 ms | 4,851 ms | 0.79x | 0.67x | 0.73x |
| `babel-minify` | 511 ms | 1,442 ms | 851 ms | 515 ms | 0.99x | 2.80x | 1.65x |
| `babylon` | 671 ms | 1,187 ms | 760 ms | 981 ms | 0.68x | 1.21x | 0.77x |
| `buble` | 500 ms | 1,247 ms | 835 ms | 498 ms | 1.01x | 2.51x | 1.68x |
| `chai` | 413 ms | 634 ms | 554 ms | 332 ms | 1.25x | 1.91x | 1.67x |
| `coffeescript` | 1,214 ms | 2,235 ms | 1,527 ms | 11,012 ms | 0.11x | 0.20x | 0.14x |
| `espree` | 1,144 ms | 1,987 ms | 1,354 ms | 2,213 ms | 0.52x | 0.90x | 0.61x |
| `esprima` | 1,014 ms | 2,542 ms | 1,568 ms | 1,275 ms | 0.80x | 1.99x | 1.23x |
| `jshint` | 2,593 ms | 3,441 ms | 3,026 ms | 541 ms | 4.79x | 6.36x | 5.59x |
| `lebab` | 626 ms | 1,519 ms | 1,122 ms | 664 ms | 0.94x | 2.29x | 1.69x |
| `postcss` | 663 ms | 857 ms | 848 ms | 722 ms | 0.92x | 1.19x | 1.17x |
| `prepack` | 550 ms | 1,647 ms | 1,607 ms | 565 ms | 0.97x | 2.92x | 2.84x |
| `prettier` | 546 ms | 1,338 ms | 1,289 ms | 837 ms | 0.65x | 1.60x | 1.54x |
| `source-map` | 482 ms | 855 ms | 878 ms | 846 ms | 0.57x | 1.01x | 1.04x |
| `terser` | 214 ms | 623 ms | 552 ms | 238 ms | 0.90x | 2.62x | 2.31x |
| `typescript` | 456 ms | 1,786 ms | 1,436 ms | 396 ms | 1.15x | 4.50x | 3.62x |
| `uglify-js` | 922 ms | 2,442 ms | 2,317 ms | 825 ms | 1.12x | 2.96x | 2.81x |
| **Total** | **22,869 ms** | **35,530 ms** | **30,172 ms** | **35,032 ms** | **0.65x** | **1.01x** | **0.86x** |

goja took 97,562 ms for the same work, 4.3 times go-quickjs's time. The
JIT is behind the interpreter on all but `babel`: it compiles code that
runs too few times to pay back, and deep calls in tail position leave its
code (jit-design.md, "Web Tooling: what the JIT loses there").

### Server rendering

A shop's page rendered by React 18 on the server. Render is one runtime
rendering it again and again; FirstRender is five fresh runtimes, each
loading React and rendering once, which QuickJS's runner cannot do.

| ssr | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| Render | 1,059 ms | 524 ms | 530 ms | 1,907 ms | 0.56x | 0.27x | 0.28x |
| FirstRender | 149 ms | 213 ms | 185 ms | | | | |

### Micro-benchmarks

QuickJS's [`tests/microbench.js`](https://github.com/bellard/quickjs/blob/master/tests/microbench.js)
and our `microbench_extra.js`, of what it has none of, time one operation
a test: each is given the work QuickJS takes about 150 ms for, and the
figure is the fastest of three processes. By the geometric mean of each
test's time over QuickJS's:

| Tests | go-quickjs | JIT | JIT background | go-quickjs slower / faster / within 5% |
|---|---:|---:|---:|---:|
| microbench.js, 71 tests | 0.40x | 0.16x | 0.18x | 1 / 67 / 3 |
| microbench_extra.js, 413 tests | 0.48x | 0.17x | 0.18x | 49 / 340 / 24 |

`sort_bench`, which times no single operation, is left out, as is the
test QuickJS cannot run. The largest gaps either way:

| Test | go-quickjs | JIT | JIT background | QuickJS | go-quickjs / QuickJS | JIT / QuickJS | JIT background / QuickJS |
|---|---:|---:|---:|---:|---:|---:|---:|
| `regexp_replace_utf16` | 2,125 ns | 844 ns | 862 ns | 888 ns | 2.39x | 0.95x | 0.97x |
| `try_throw_callee` | 214 ns | 261 ns | 257 ns | 93.2 ns | 2.29x | 2.80x | 2.76x |
| `regexp_replace_all` | 2,221 ns | 425 ns | 451 ns | 1,222 ns | 1.82x | 0.35x | 0.37x |
| `arguments_object` | 218 ns | 114 ns | 114 ns | 123 ns | 1.78x | 0.93x | 0.93x |
| `array_literal_empty` | 68.1 ns | 1.35 ns | 1.40 ns | 39.0 ns | 1.75x | 0.03x | 0.04x |
| … | | | | | | | |
| `spread_call_64` | 80.1 ns | 75.3 ns | 72.9 ns | 2,513 ns | 0.03x | 0.03x | 0.03x |
| `regexp_search_i` | 686 ns | 491 ns | 517 ns | 21,000 ns | 0.03x | 0.02x | 0.02x |
| `json_parse_long` | 1,841 ns | 1,871 ns | 1,872 ns | 82,560 ns | 0.02x | 0.02x | 0.02x |
| `async_await` | 15.6 ns | 5.56 ns | 5.23 ns | 752 ns | 0.02x | 0.01x | 0.01x |
| `regexp_search_utf16` | 197 ns | 152 ns | 164 ns | 13,099 ns | 0.02x | 0.01x | 0.01x |

Of microbench.js's tests only `weak_map_set` is slower than in QuickJS
(1.40x): a WeakMap holds each value on its key, so that a value referring
to its key does not keep it alive. The slowest extra tests are mostly a
built-in's work in Go.

## Loading large bundles

Two unmodified MIT-licensed builds, each file's SHA-256 pinned:
[Three.js r160][three-bundle] (1,315,993 bytes, [license][three-license])
and [Babel standalone 7.26.10][babel-bundle] (3,014,882 bytes,
[license][babel-license]).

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
peak working set. The `qjs` binary, built the same way, is 45,185,024
bytes for windows/amd64, and 58,680,832 with `-tags quickjs_jit`. To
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
  groups swapped between runs. The goja rounds, the bundle processes and
  the Web Tooling checks also ran two at once on separate level 3 caches,
  30 s between pairs. Three.js's first load takes about 62 ms run alone,
  where the table's 69 ran beside a Babel load.
- **Fixed base, fresh copies.** Windows loads each file where it chooses,
  in steps of 64 KB, and one copy of a build can time apart from another:
  every runner was built with DYNAMICBASE cleared and each process ran
  from a fresh copy (optimizing.md, "Builds and the machine").
- **Idle.** A per-process CPU log sampled every 10 s; each run during which
  another process took over a fifth of a CPU was run again.
- **Web Tooling's results.** Two interpreter runs wrote each tool's result
  hash (`-hashes`); three runs of each JIT mode were checked against them
  (`-want`).

The tables come from `internal/cmd/v8bench/matrix`, which builds the
runners from the checkout, runs the suites and prints the tables:

```sh
go run ./internal/cmd/v8bench/matrix -engines gq,gqjit,gqjitbg,qjs,goja \
  -suites v8,octane,awfy,ssr,webtooling,micro,score \
  -goja-suites v8,score,webtooling -qjs /path/to/qjs \
  -v8 /tmp/v8-v7 -octane /tmp/octane -awfy /tmp/awfy -ssr /tmp/ssr \
  -webtooling /tmp/webtooling -fetch
# the goja table: two engines a run, three rounds, the pairs rotated
go run ./internal/cmd/v8bench/matrix -engines gq,gqjit -suites score -runs 1 \
  -v8 /tmp/v8-v7
```

One runner alone: `go run ./internal/cmd/v8bench -dir /tmp/v8-v7 -mode
fixed` (`-bench` another suite, `-mode micro` or `score`, `-jit` with
`-tags quickjs_jit`); `internal/cmd/v8bench/external -engine qjs -cmd
/path/to/qjs`, or `-engine node`, `-arg --jitless` passing Node an
argument; and `go run . -dir /tmp/v8-v7 -mode score` in
`internal/cmd/v8bench/goja`. AGENTS.md describes them all.

[goja]: https://github.com/dop251/goja
[v8-v7]: https://github.com/mozilla/arewefastyet/tree/master/benchmarks/v8-v7
[three-bundle]: https://unpkg.com/three@0.160.0/build/three.js
[three-license]: https://github.com/mrdoob/three.js/blob/r160/LICENSE
[babel-bundle]: https://unpkg.com/@babel/standalone@7.26.10/babel.min.js
[babel-license]: https://github.com/babel/babel/blob/v7.26.10/LICENSE
