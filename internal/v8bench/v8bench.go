// Package v8bench runs benchmark suites -- the V8 suite's version 7, as
// AreWeFastYet publishes it, by default; Octane 2.0; Are We Fast Yet (see
// suites.go) -- and QuickJS's micro-benchmarks on a JavaScript engine, for
// measuring and profiling it.
//
// It knows nothing of any engine: a command gives it an Engine and calls
// Main. internal/cmd/v8bench runs the suite on go-quickjs, and
// internal/cmd/v8bench/goja, a module of its own so that go-quickjs does not
// depend on goja, runs it on goja, for comparison. Both report the same way.
//
// The suites are not part of this repository: some of their files are under
// licenses this one's is not. -fetch downloads the one -bench names, at a
// fixed revision -- the V8 suite's the figures in docs/benchmarks.md were
// measured at -- into -dir. QuickJS's
// tests/microbench.js is: microbench.js is QuickJS 2026-06-04's (92a3d4d),
// as it is there, under its MIT license, and is built into the package, as
// is microbench_extra.js, ours, written as its tests are.
// Four modes measure four things:
//
//   - score runs the suite as its own run.js does, and prints its scores
//     (the V8 suite and Octane):
//     each benchmark runs for at least a second, so the work done depends
//     on the speed, and the scores are what compare with other engines.
//   - fixed runs each benchmark -n times after its setup, and prints the
//     time and the allocations of each suite: the same work every time,
//     which is what compares one build, or one engine, with another. An
//     Are We Fast Yet benchmark's run is one of its harness's iterations,
//     its result checked.
//   - compile parses and compiles the suite's sources -n times, which is
//     the front end alone: the parser, the compiler and, for go-quickjs
//     where it runs register code, every function's register code, which
//     a runtime compiles at a function's first call.
//   - micro runs QuickJS's micro-benchmarks, and ours of generators and
//     async functions, each test -n times with the same work, and prints
//     the fastest time of one operation, in nanoseconds (see micro.go). It
//     needs no -dir; -suite names tests by the start of their names.
//
// -perrun has the fixed mode print, after each benchmark's line, the time
// of each of its runs, "NAME runs ms: T1 T2 ...": a run's first few, which
// compile and warm up, apart from the rest. internal/cmd/v8bench/placements
// takes its figure from the runs after the warm-up so.
//
// -cpuprofile and -memprofile write profiles for go tool pprof.
package v8bench

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/memstat"
)

// An Engine is what the suite runs on.
type Engine interface {
	// Compile parses and compiles a script without running it: all an
	// engine compiles of it before it runs, and what it compiles lazily,
	// at a function's first call, where it can.
	Compile(name, src string) error
	// NewRuntime makes a runtime with the host's functions as globals of
	// their names: print, load, read and now.
	NewRuntime(host Host) (Runtime, error)
}

// Host is the functions a runtime is given: print, load, read and now.
type Host struct {
	// Print writes a line.
	Print func(string)
	// Load reads one of the suite's files by its name, for load to run, and
	// for read to give as a string, as d8's read does: Octane's zlib, built
	// for d8, takes it to be there.
	Load func(name string) (string, error)
	// Now is the time in milliseconds, to the nanosecond, from a fixed
	// point: what microbench.js's clock, performance.now, reads.
	Now func() float64
}

// A Runtime runs scripts.
type Runtime interface {
	// Run runs a script, named for its stack traces.
	Run(name, src string) error
	// EvalString runs a script and returns its completion value, a string.
	EvalString(src string) (string, error)
}

// Clock is the time from some moment of the process's, as the runners time
// a run: on Windows from the performance counter, whose resolution Go's
// own clock there lacks. Commands time their own measurements by it.
func Clock() time.Duration { return clock() }

// A HeapReporter is a Runtime that says what its engine's heap did over the
// run, in a line for the end of it.
type HeapReporter interface {
	HeapReport() string
}

// A ShapeReporter is a Runtime that says what its tree of object layouts did
// over the run: above all, how many objects were given a layout of their own
// because the tree was full, which every run of a fitting program has none
// of. The runner prints it after the live heap.
type ShapeReporter interface {
	ShapeReport() string
}

// A Reporter is a Runtime with something to say of each benchmark the fixed
// mode runs, after its line: go-quickjs's what its JIT did (-jitreport).
type Reporter interface {
	Report(name string)
}

// Main parses the command line and runs the suite on the engine, named in
// what it prints.
func Main(name string, e Engine) {
	dir := flag.String("dir", "", "the directory the suite is in")
	which := flag.String("bench", "v8", "the suite: v8, octane, awfy, ssr, fresh or webtooling")
	fetch := flag.Bool("fetch", false, "download the suite into -dir first")
	mode := flag.String("mode", "fixed", "score, fixed, compile (the front end alone: parser, compiler and every function's register code) or micro")
	n := flag.Int("n", 5, "runs of each benchmark (fixed, micro), or compiles of the suite (compile)")
	only := flag.String("suite", "", "comma-separated suites to run, all by default (fixed); tests by the start of their names, or a whole name ending in $ (micro)")
	cpu := flag.String("cpuprofile", "", "write a CPU profile to this file")
	mem := flag.String("memprofile", "", "write an allocation profile to this file")
	flag.BoolVar(&perRun, "perrun", false, "fixed mode: after each benchmark's line, print each of its runs' time, \"NAME runs ms: T1 T2 ...\"")
	flag.StringVar(&wtHashes, "hashes", "", "fixed mode, -bench webtooling: write each run's result hash, a line a tool, \"NAME H1 H2 ...\", to this file")
	flag.StringVar(&wtWant, "want", "", "fixed mode, -bench webtooling: fail where a run's result hash differs from the same run's in this file (-hashes of a reference process of as many runs or more)")
	flag.Parse()
	s := suiteNamed(*which)
	if err := checkHashing(s, *mode, *n, wtHashes != "" || wtWant != ""); err != nil {
		fail(err)
	}
	if *mode == "micro" {
		if err := checkMicroNames(*only); err != nil {
			fail(err)
		}
	}
	src := map[string]string{}
	if *mode != "micro" {
		if *dir == "" {
			fail(fmt.Errorf("-dir is required"))
		}
		if *fetch {
			if err := download(s, *dir); err != nil {
				fail(err)
			}
		}
		for _, f := range append(s.files, s.extra...) {
			b, err := os.ReadFile(filepath.Join(*dir, f))
			if err != nil {
				fail(fmt.Errorf("%w (run with -fetch to download the suite)", err))
			}
			if err := checkPin(s, f, b); err != nil {
				fail(err)
			}
			src[f] = string(b)
		}
	}
	// A binary that can write a memory profile samples allocations from its
	// start, each sample walking the stack, the interpreter's deep one here:
	// a 65 KB string stringified had paid 3.5 of its 10.5 microseconds for
	// that, which no program that embeds the engine does. Only -memprofile
	// asks for them.
	runtime.MemProfileRate = 0
	if *mem != "" {
		runtime.MemProfileRate = 64 * 1024
	}
	if *cpu != "" {
		f, err := os.Create(*cpu)
		if err != nil {
			fail(err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			fail(err)
		}
		defer pprof.StopCPUProfile()
	}

	if *mode == "micro" || s.name == "v8" {
		fmt.Printf("%s, %s\n", name, *mode)
	} else {
		fmt.Printf("%s, %s, %s\n", name, s.name, *mode)
	}
	// The runtime the suite ran in is kept to the end, so that what is live
	// after the run is measured with it: a leak is what a live runtime keeps.
	var rt Runtime
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	memstat.StartMarked()
	gc0 := memstat.ReadGC()
	// The CPU time is read first: its first reading measures the rate
	// it is counted at (cycleRate, about 15 ms on Windows), which the
	// wall time is not to include.
	cpu0, start := processCPU(), clock()
	switch *mode {
	case "compile":
		for i := 0; i < *n; i++ {
			for _, f := range s.files {
				if err := e.Compile(f, src[f]); err != nil {
					fail(fmt.Errorf("%s: %w", f, err))
				}
			}
		}
	case "score":
		if s.awfy || s.ssr || s.fresh {
			fail(fmt.Errorf("%s has no scores: run it in the fixed mode", s.name))
		}
		if s.webtooling {
			rt = webtoolingScore(e, src)
			break
		}
		rt = newRuntime(e, src)
		if err := rt.Run("run.js", src["run.js"]); err != nil {
			fail(err)
		}
	case "fixed":
		switch {
		case s.ssr:
			rt = runSSR(e, s, src, *n, *only)
		case s.fresh:
			rt = runFresh(e, s, src, *n, *only)
		case s.awfy:
			rt = runAWFY(e, s, src, *n, *only)
		case s.webtooling:
			rt = runWebtooling(e, s, src, *n, *only)
		default:
			rt = runFixed(e, s, src, *n, *only)
		}
	case "micro":
		rt = runMicro(e, *n, *only)
		// What the JIT did over every test run, one report for them all:
		// -suite picks the test it is of.
		if r, ok := rt.(Reporter); ok {
			r.Report("micro")
		}
	default:
		fail(fmt.Errorf("unknown mode %q", *mode))
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	report("TOTAL", clock()-start, processCPU()-cpu0, &before, &after)
	// What is live once a collection has run: after a suite's teardown,
	// anything a run left behind that grows with the runs is a leak. The
	// allocation profile's in-use figures are as of this collection too.
	runtime.GC()
	var settled runtime.MemStats
	runtime.ReadMemStats(&settled)
	fmt.Printf("peak heap %.1f MB, live after GC %.1f MB\n",
		float64(after.HeapSys)/(1<<20), float64(settled.HeapAlloc)/(1<<20))
	if s, ok := rt.(ShapeReporter); ok {
		fmt.Printf("shapes: %s\n", s.ShapeReport())
	}
	if h, ok := rt.(HeapReporter); ok {
		fmt.Printf("heap: %s\n", h.HeapReport())
	}
	// The collector's work over the run, the settling collection's
	// included, and the most the process has had resident: what a change
	// that keeps memory longer moves, which neither the time nor the live
	// heap need show.
	fmt.Printf("gc: %v\n", memstat.ReadGC().Sub(gc0))
	fmt.Printf("peak RSS %.1f MB\n", float64(memstat.PeakRSS())/(1<<20))
	runtime.KeepAlive(rt)

	if *mem != "" {
		f, err := os.Create(*mem)
		if err != nil {
			fail(err)
		}
		defer f.Close()
		if err := pprof.Lookup("allocs").WriteTo(f, 0); err != nil {
			fail(err)
		}
	}
	if *mode == "fixed" {
		if err := checkNames(*only, reported); err != nil {
			fail(err)
		}
	}
}

// reported are the benchmarks that report has printed a line of.
var reported = map[string]bool{}

// checkNames is an error where only, the fixed mode's -suite, has a name that is not in
// ran: a run that was asked for one and made none has shown nothing of it.
// jitdiff knows a benchmark that a build does not have by what this says.
func checkNames(only string, ran map[string]bool) error {
	for _, name := range strings.Split(only, ",") {
		if name != "" && !ran[name] {
			return fmt.Errorf("-suite: no benchmark %q", name)
		}
	}
	return nil
}

// runFixed loads the suite and runs each benchmark n times, reporting each
// suite as it finishes, and returns the runtime it ran them in.
func runFixed(e Engine, s *suite, src map[string]string, n int, only string) Runtime {
	rt := newRuntime(e, src)
	for _, f := range s.files {
		if err := rt.Run(f, src[f]); err != nil {
			fail(fmt.Errorf("%s: %w", f, err))
		}
	}
	list, err := rt.EvalString(`BenchmarkSuite.suites.map(s => s.name).join()`)
	if err != nil {
		fail(err)
	}
	for _, name := range strings.Split(list, ",") {
		if only != "" && !strings.Contains(","+only+",", ","+name+",") {
			continue
		}
		script := fmt.Sprintf(`(() => {
			const s = BenchmarkSuite.suites.find(s => s.name === %q);
			// Octane's Math.random, seeded again for each suite as its
			// harness does, which its checksums assume.
			if (BenchmarkSuite.ResetRNG) BenchmarkSuite.ResetRNG();
			for (const b of s.benchmarks) {
				b.Setup();
				for (let i = 0; i < %d; i++) b.run();
				b.TearDown();
			}
			return "";
		})()`, name, n)
		if perRun {
			// Each run timed: the i-th run of each of the suite's
			// benchmarks, together, is the suite's i-th run.
			script = fmt.Sprintf(`(() => {
			const s = BenchmarkSuite.suites.find(s => s.name === %q);
			if (BenchmarkSuite.ResetRNG) BenchmarkSuite.ResetRNG();
			const t = new Array(%d).fill(0);
			for (const b of s.benchmarks) {
				b.Setup();
				for (let i = 0; i < t.length; i++) {
					const t0 = now();
					b.run();
					t[i] += now() - t0;
				}
				b.TearDown();
			}
			return t.join(" ");
		})()`, name, n)
		}
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		c0, t0 := processCPU(), clock()
		var err error
		var times string
		pprof.Do(context.Background(), pprof.Labels("bench", name), func(context.Context) {
			times, err = rt.EvalString(script)
		})
		d, c := clock()-t0, processCPU()-c0
		runtime.ReadMemStats(&m1)
		if err != nil {
			fail(fmt.Errorf("%s: %w", name, err))
		}
		report(name, d, c, &m0, &m1)
		printRunsOf(name, times)
		if r, ok := rt.(Reporter); ok {
			r.Report(name)
		}
	}
	return rt
}

// runAWFY loads Are We Fast Yet and runs each of its benchmarks n times,
// reporting each as it finishes, and returns the runtime it ran them in.
func runAWFY(e Engine, s *suite, src map[string]string, n int, only string) Runtime {
	rt := newRuntime(e, src)
	if err := rt.Run("awfy.js", awfyModules(s, src)); err != nil {
		fail(fmt.Errorf("awfy.js: %w", err))
	}
	for _, w := range awfyWork {
		if only != "" && !strings.Contains(","+only+",", ","+w.name+",") {
			continue
		}
		script := awfyRun(w.module, w.inner, n)
		if perRun {
			script = awfyRunTimed(w.module, w.inner, n)
		}
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		c0, t0 := processCPU(), clock()
		var err error
		var times string
		pprof.Do(context.Background(), pprof.Labels("bench", w.name), func(context.Context) {
			times, err = rt.EvalString(script)
		})
		d, c := clock()-t0, processCPU()-c0
		runtime.ReadMemStats(&m1)
		if err != nil {
			fail(fmt.Errorf("%s: %w", w.name, err))
		}
		report(w.name, d, c, &m0, &m1)
		printRunsOf(w.name, times)
		if r, ok := rt.(Reporter); ok {
			r.Report(w.name)
		}
	}
	return rt
}

// report prints a benchmark's time, the CPU time the process spent on it --
// the collector's on other threads included, which the time does not show
// on a machine with cores to spare -- and what it allocated.
func report(name string, d, cpu time.Duration, m0, m1 *runtime.MemStats) {
	reported[name] = true
	fmt.Printf("%-13s %9.1f ms %9.1f cpu %10.1f MB %11d allocs\n", name,
		float64(d.Microseconds())/1000, float64(cpu.Microseconds())/1000,
		float64(m1.TotalAlloc-m0.TotalAlloc)/(1<<20), m1.Mallocs-m0.Mallocs)
}

// perRun is -perrun: the fixed mode prints each benchmark's runs' times.
var perRun bool

// laps collects each run's time of a benchmark the fixed mode runs from Go,
// for -perrun.
type laps []float64

// run runs f as one run and records its time.
func (l *laps) run(f func() error) error {
	t0 := clock()
	err := f()
	*l = append(*l, float64((clock()-t0).Nanoseconds())/1e6)
	return err
}

// printRuns prints, with -perrun, each of a benchmark's runs' time, in
// milliseconds: "NAME runs ms: T1 T2 ...".
func printRuns(name string, ms []float64) {
	if !perRun {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s runs ms:", name)
	for _, v := range ms {
		fmt.Fprintf(&b, " %.3f", v)
	}
	fmt.Println(b.String())
}

// printRunsOf prints, with -perrun, the runs' times a script returned, in
// milliseconds separated by spaces.
func printRunsOf(name, times string) {
	if !perRun {
		return
	}
	var ms []float64
	for _, f := range strings.Fields(times) {
		v, err := strconv.ParseFloat(f, 64)
		if err != nil {
			fail(fmt.Errorf("%s: a run's time %q: %w", name, f, err))
		}
		ms = append(ms, v)
	}
	printRuns(name, ms)
}

// newRuntime is a runtime with the print, load and now the suite expects.
func newRuntime(e Engine, src map[string]string) Runtime {
	rt, err := e.NewRuntime(Host{
		Print: func(s string) { fmt.Println(s) },
		Load: func(name string) (string, error) {
			s, ok := src[name]
			if !ok {
				return "", fmt.Errorf("no such file %q", name)
			}
			return s, nil
		},
		Now: func() float64 { return float64(clock().Nanoseconds()) / 1e6 },
	})
	if err != nil {
		fail(err)
	}
	return rt
}

// download fetches the suite's sources into dir. The Web Tooling
// Benchmark's cli.js is built, by internal/cmd/v8bench/webtooling
// (BuildWebtooling), not fetched.
func download(s *suite, dir string) error {
	if s.webtooling {
		return fmt.Errorf("webtooling: build cli.js into %s with go run ./internal/cmd/v8bench/webtooling -dir %s", dir, dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, f := range append(s.files, s.extra...) {
		url := s.url + f
		if p, ok := s.pins[f]; ok {
			url = p.url
		}
		resp, err := http.Get(url)
		if err != nil {
			return err
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("fetching %s: %s", f, resp.Status)
		}
		if err := checkPin(s, f, b); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "v8bench:", err)
	os.Exit(1)
}
