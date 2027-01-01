// Command v8bench runs the V8 version 7 benchmark suite, and QuickJS's
// micro-benchmarks, on go-quickjs, for measuring and profiling the engine;
// see package v8bench for its modes. internal/cmd/v8bench/goja runs the same
// suite, the same way, on goja.
//
//	go run ./internal/cmd/v8bench -dir /tmp/v8-v7 -fetch -mode fixed
//	go run ./internal/cmd/v8bench -mode micro -suite empty_loop,func_call
//
// V8BENCH_STACKPAD=n runs every script n frames of 64 bytes deeper in the
// goroutine's stack, which moves where the engine's frames and spill slots
// fall against the heap; V8BENCH_JITPAD=n, in a JIT build, has the JIT
// place its first code n bytes into its arena (jit.FirstOffset), and
// V8BENCH_JITSEED=s has it vary where the rest falls, each later chunk's
// start and the gaps between functions (jit.LayoutSeed): together they
// move where its code falls against the op cache's sets. Both move code by
// whole 64-byte lines; V8BENCH_JITLINE=b starts each function's code b
// bytes into its line (jit.LineOffset), which moves its loops, branches
// and 32-byte windows within their lines.
// internal/cmd/v8bench/placements varies all three from placement to
// placement.
//
// Built with the quickjs_wasm tag, it links the WebAssembly engine and
// installs the WebAssembly namespace in every runtime, as qjs does.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/parser"
	"github.com/go-quickjs/go-quickjs/internal/v8bench"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

func main() {
	v8bench.Main("go-quickjs", engine{})
	// Under QJS_JIT_STRESS's break=N, a run in which no code was broken
	// has tried nothing, and fails.
	if report, ok := vm.JITBreakReport(); report != "" {
		fmt.Println(report)
		if !ok {
			fmt.Fprintln(os.Stderr, "v8bench: QJS_JIT_STRESS's break=N broke no code, or its checks found a fault")
			os.Exit(1)
		}
	}
	if msg := crashesAtEnd(); msg != "" {
		// A crashed compile is a bug, which the results being right hide:
		// it fails the run, a -want check's and jitdiff's included.
		fmt.Fprintln(os.Stderr, "v8bench:", msg)
		os.Exit(1)
	}
}

// jitHeldHeap is what the engine's heap allocates between two collections at
// -jitheld. Its collections let go of layouts, callees and prototypes the
// feedback names, as Go's do of what it names weakly: with Go's collector
// off and its own left on, the code compiled differed from a build's whose
// objects are Go's.
const jitHeldHeap = 1 << 30

type engine struct{}

var (
	jitFlag       = flag.Bool("jit", false, "enable the optional JIT (WithJIT)")
	jitReportFlag = flag.Bool("jitreport", false, "after each benchmark, print what the JIT compiled, refused and skipped (fixed and micro modes, with -jit)")
	jitBgFlag     = flag.Bool("jitbackground", false, "with -jit, compile in the background (WithJITBackground(true)) whatever GOMAXPROCS is, rather than on the spot; qjs --jit does so where GOMAXPROCS is more than 1; compiles timed by -jitcompile stay on the runtime's goroutine")
	jitMemFlag    = flag.Int("jitmem", 0, "the JIT's memory budget in MiB, with -jit; 0, the default, for the runtime's own (64 MiB)")
	jitPadFlag    = flag.Bool("jitpadjcc", false, "with -jit, pad the hot jumps of amd64's compiled code off 32-byte boundaries as on CPUs with Intel's JCC erratum, whatever the host (QJS_JIT_PADJCC=1)")
	jitHeldFlag   = flag.Bool("jitheld", false, "with -jitcode: hold the JIT's clocks, have loops poll by their back edges, not by the time, and turn the collector off, but at a memory limit of 3 GiB where GOMEMLIMIT sets none, so that two builds' runs make the same compiles, for compilediff native")
	jitOnceFlag   = flag.Bool("jitonce", false, "with -jitheld: make no compile a second time, which has every one made on the spot, whatever -jitbackground says: for jitdiff -modes")
	jitCodeFlag   = flag.String("jitcode", "", "write each function's native code to this file as it is compiled, as JSON lines, for internal/jit/verify's jitprof (with -jit)")
	jitTierFlag   = flag.String("jittier", "", "write the JIT's tier trace to this file, a line for each compile and each deoptimization that invalidates code, and print each benchmark's counts of them (with -jit)")
	jitTimeFlag   = flag.Int("jitcompile", 0, "time the JIT's compiles phase by phase, each compile run this many times, and print the times per run after each benchmark (fixed and micro modes, with -jit)")
	blFlag        = flag.Bool("jitbaseline", false, "with -jit, give every function baseline code at its first run (the baseline tier, internal/jit/README.md)")
	blOnlyFlag    = flag.Bool("jitbaselineonly", false, "with -jit, give each function baseline code once it has run 8 times its length (the baseline tier's budget) and compile nothing with the optimizing tier: the interpreter's and the baseline tier's code alone")
	warmUpFlag    = flag.Int("jitwarmup", 0, "with -jit, compile a function with the optimizing tier once this many invocations' worth of its budget are spent (V8's 400), the wait after a cache's change scaled with it (V8's 500); 0 keeps V8's")
	afterICFlag   = flag.Int("jitafteric", 0, "with -jit, the invocations' worth of budget a change of a function's caches leaves its compile to wait (V8's 500); 0 keeps it, or -jitwarmup's scaled")
	blTierFlag    = flag.Bool("jitbaselinetier", false, "with -jit, the baseline tier beside the optimizing one: the default now (WithJITBaseline), kept for scripts that pass it")
	noBlFlag      = flag.Bool("jitnobaseline", false, "with -jit, the optimizing tier alone, the baseline tier off (WithJITBaseline(false))")
	noOptFlag     = flag.Bool("jitnoopt", false, "with -jit, compile nothing with the optimizing tier: the feedback dispatcher's interpreter alone, or with -jitbaseline the baseline tier's code")
	blCodeFlag    = flag.String("jitbaselinecode", "", "write each template's baseline code's address, size, cold part and instructions' operations and offsets to this file, a JSON line each, for joining a profile with it")
	noBridgeFlag  = flag.Bool("nobridge", false, "with -jit, have the interpreter's calls of optimized code go through Go rather than the bridge (vm.JITBridgeOff), as before it")
	blCountFlag   = flag.Bool("jitbaselinecount", false, "with -jitbaseline or -jitbaselineonly and -jitreport, count the baseline code's misses into its handlers and the runs of instructions their handlers run, by operation")
	gcYieldFlag   = flag.Bool("gcyield", false, "make each runtime with WithGCYield(true), which waits while the collector marks when GOMAXPROCS is 1 whatever else runs")
	noGCYieldFlag = flag.Bool("nogcyield", false, "make each runtime with WithGCYield(false), which never waits while the collector marks; without either flag a runtime waits at GOMAXPROCS 1 unless Go's accounts of the P's time over its waits find another goroutine holding the P")
	randomSeed    = flag.Int64("randomseed", 0, "start each runtime's Math.random at the state this seed gives (WithRandomSeed), as node's --random-seed does: the program's numbers differ from an unseeded run's but are the same from one run to the next; 0, the default, for none")
	quirksFlag    = flag.Bool("nodequirks", false, "make each runtime WithNodeQuirks, whose sloppy functions have caller and arguments to be read from outside: answers taken so (-hashes) are compared with others taken so (-want)")
	spinFlag      = flag.Int("spin", 0, "run this many goroutines that spin while the benchmarks run, as another goroutine of a host that wants the CPU")
)

// installWasm installs the WebAssembly namespace in a runtime; it is set in
// a build with the quickjs_wasm tag (wasm.go) and nil in any other.
var installWasm func(rt *quickjs.Runtime) error

// Compile is the whole front end: the parser and the compiler, as
// quickjs.Compile runs them, and then the register code of every function,
// which a runtime compiles at a function's first call (Function.RegCode),
// where the process runs register code.
func (engine) Compile(name, src string) error {
	prog, err := parser.Parse(src, parser.Options{NodeQuirks: *quirksFlag})
	if err != nil {
		return err
	}
	fn, err := compiler.Compile(prog, compiler.Options{Source: name, Text: src, NodeQuirks: *quirksFlag})
	if err != nil {
		return err
	}
	compileReg(fn)
	return nil
}

// compileReg compiles the register code of fn and of the functions it
// holds.
func compileReg(fn *bytecode.Function) {
	fn.RegCode()
	for _, c := range fn.Constants {
		if c.Fn != nil {
			compileReg(c.Fn)
		}
	}
}

// heldInBackground is what is wrong with -jitheld and -jitbackground together,
// but with -jitonce: -jitheld makes each compile a second time, for which every one
// is made on the spot, so that the run would say it compiled in the background and
// have done nothing there.
func heldInBackground(held, background, once bool) error {
	if held && background && !once {
		return errors.New("-jitheld makes each compile a second time and so all of them on the spot, whatever -jitbackground says: give -jitonce too, or leave -jitheld out")
	}
	return nil
}

func (engine) NewRuntime(host v8bench.Host) (v8bench.Runtime, error) {
	if *jitFlag && !jit.Supported() {
		return nil, errors.New("JIT benchmarking requires a supported build with -tags quickjs_jit")
	}
	if err := heldInBackground(*jitHeldFlag, *jitBgFlag, *jitOnceFlag); err != nil {
		return nil, err
	}
	if *jitHeldFlag {
		vm.HoldCollections(jitHeldHeap)
	}
	var opts []quickjs.Option
	if *jitFlag && os.Getenv("V8BENCH_NOJIT") == "" {
		// V8BENCH_NOJIT turns -jit off for one label of a placements
		// compare (NAME@V8BENCH_NOJIT=1): the JIT's build running its
		// interpreter alone, against the same build with the JIT.
		opts = append(opts, quickjs.WithJIT())
		if *noBlFlag || os.Getenv("V8BENCH_NOBASELINE") != "" {
			// V8BENCH_NOBASELINE turns -jitnobaseline on for one label
			// of a placements compare (NAME@V8BENCH_NOBASELINE=1): the
			// same build with the optimizing tier alone, against it with
			// both tiers, as V8BENCH_NOJIT turns -jit off.
			opts = append(opts, quickjs.WithJITBaseline(false))
		}
		// On the spot unless -jitbackground says otherwise, which code
		// runs the same from one run to the next, as every figure taken
		// with -jit was; -jitbackground compiles in the background
		// whatever GOMAXPROCS is, as it always has. Neither is WithJIT's
		// default, which compiles on the spot at GOMAXPROCS 1.
		opts = append(opts, quickjs.WithJITBackground(*jitBgFlag))
		if *jitMemFlag > 0 {
			opts = append(opts, quickjs.WithJITMemoryLimit(int64(*jitMemFlag)<<20))
		}
	}
	if *quirksFlag {
		opts = append(opts, quickjs.WithNodeQuirks())
	}
	if *randomSeed != 0 {
		opts = append(opts, quickjs.WithRandomSeed(*randomSeed))
	}
	if *gcYieldFlag || *noGCYieldFlag {
		opts = append(opts, quickjs.WithGCYield(*gcYieldFlag))
	}
	spinOnce.Do(func() {
		for range *spinFlag {
			go spin()
		}
	})
	vm.NativeCountExits = *blCountFlag
	vm.JITBridgeOff = *noBridgeFlag
	baselineSwitches()
	rt := quickjs.New(opts...)
	if installWasm != nil {
		if err := installWasm(rt); err != nil {
			rt.Close()
			return nil, err
		}
	}
	if err := rt.Set("print", host.Print); err != nil {
		return nil, err
	}
	if err := rt.Set("now", host.Now); err != nil {
		return nil, err
	}
	if err := rt.Set("read", host.Load); err != nil {
		return nil, err
	}
	err := rt.Set("load", func(r *quickjs.Runtime, name string) error {
		src, err := host.Load(name)
		if err != nil {
			return err
		}
		_, err = r.EvalFile(name, src)
		return err
	})
	reportStart(runtimeOf{rt})
	crashesWatch(rt)
	return runtimeOf{rt}, err
}

type runtimeOf struct{ rt *quickjs.Runtime }

// Close closes the runtime, as the ssr suite's FirstRender closes each
// run's.
func (r runtimeOf) Close() {
	crashesClosing(r.rt)
	r.rt.Close()
}

func (r runtimeOf) Run(name, src string) error {
	return padded(stackPad, func() error {
		_, err := r.rt.EvalFile(name, src)
		return err
	})
}

// Program compiles src once, for run to run it on the runtime as often as it
// is called.
func (r runtimeOf) Program(name, src string) (run func() (string, error), err error) {
	p, err := r.rt.Compile(name, src)
	if err != nil {
		return nil, err
	}
	return func() (string, error) {
		var v quickjs.Value
		err := padded(stackPad, func() error {
			var err error
			v, err = r.rt.RunProgram(p)
			return err
		})
		if err != nil {
			return "", err
		}
		return v.String(), nil
	}, nil
}

// RunShared runs src, compiled once, in other and then in r: the code
// other has run is the code r runs.
func (r runtimeOf) RunShared(other v8bench.Runtime, name, src string) error {
	p, err := r.rt.Compile(name, src)
	if err != nil {
		return err
	}
	for _, rt := range []*quickjs.Runtime{other.(runtimeOf).rt, r.rt} {
		if err := padded(stackPad, func() error {
			_, err := rt.RunProgram(p)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// HeapReport is what the last runtime's engine heap did.
func (r runtimeOf) HeapReport() string { return hostaccess.VM(r.rt).HeapReport() }

// ShapeReport is what the runtime's tree of object layouts did over the
// run, and what of it is alive (vm.ShapeStats).
func (r runtimeOf) ShapeReport() string {
	v := hostaccess.VM(r.rt)
	g := v.EnterEntry(true, nil) // for all of it: between two of them it might be collected
	defer g.Exit()
	stats := v.LiveShapes()
	held, layouts := v.ShapeModel()
	g.Complete()
	return fmt.Sprintf("%v; held %d of %d layouts by prototype and named keys", stats, held, layouts)
}

func (r runtimeOf) EvalString(src string) (string, error) {
	var v quickjs.Value
	err := padded(stackPad, func() error {
		var err error
		v, err = r.rt.Eval(src)
		return err
	})
	if err != nil {
		return "", err
	}
	return v.String(), nil
}

// stackPad is V8BENCH_STACKPAD, the frames padded calls f under.
var stackPad, _ = strconv.Atoi(os.Getenv("V8BENCH_STACKPAD"))

var padSink byte

// padded calls f n frames deeper, each with 64 bytes of its own.
//
//go:noinline
func padded(n int, f func() error) error {
	var pad [64]byte
	if n > 0 {
		pad[n%64] = byte(n)
		err := padded(n-1, f)
		padSink += pad[n%64]
		return err
	}
	return f()
}

// spinOnce starts -spin's goroutines, once, with the first runtime.
var spinOnce sync.Once

// spinSink is what spin writes, so that its loop is not one the compiler
// drops.
var spinSink atomic.Uint64

// spin runs for the process's life, wanting the CPU all the while: another
// goroutine of a host beside the runtimes, which takes the P whenever the
// scheduler gives it.
func spin() {
	for n := uint64(0); ; n++ {
		if n&0xFFFFF == 0 {
			spinSink.Store(n)
		}
	}
}
