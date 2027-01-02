// Package quickjs embeds a JavaScript engine in a Go program.
//
// The engine is a pure-Go reimplementation of QuickJS: no cgo, no wasm, and no
// C toolchain. It cross-compiles anywhere Go does.
//
// # Running code
//
// A Runtime is one isolated JavaScript world. Create one, evaluate source, and
// close it when finished:
//
//	rt := quickjs.New()
//	defer rt.Close()
//
//	v, err := rt.Eval(`[1, 2, 3].map(x => x * 2).join("-")`)
//	if err != nil {
//	    return err
//	}
//	fmt.Println(v) // 2-4-6
//
// # Calling Go from JavaScript
//
// Set an ordinary Go function as a global and it becomes callable from script.
// Arguments and results are converted automatically:
//
//	rt.Set("add", func(a, b int) int { return a + b })
//	rt.Eval(`add(1, 2)`) // 3
//
// A function may return an error, which becomes a thrown JavaScript exception,
// and may take a *Runtime as its first parameter to call back into the engine.
//
// # Reading values back
//
// Decode follows the conventions of encoding/json, so a result can be read into
// an ordinary Go value:
//
//	var out struct {
//	    Name string `js:"name"`
//	    Age  int    `js:"age"`
//	}
//	v, _ := rt.Eval(`({name: "Ada", age: 36})`)
//	err := v.Decode(&out)
//
// # Untrusted code
//
// A Runtime has no I/O, no network access and no timers unless the host adds
// them, so a script cannot reach outside the engine on its own. Bound resources
// are set at construction:
//
//	rt := quickjs.New(
//	    quickjs.WithMemoryLimit(64<<20),
//	    quickjs.WithStackSize(1<<16),
//	    quickjs.WithMaxCallDepth(1000),
//	)
//
// Wall-clock bounds come from a context, which the interpreter checks as it
// runs, so an infinite loop is interrupted rather than hanging the process:
//
//	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
//	defer cancel()
//	_, err := rt.EvalContext(ctx, `while (true) {}`)
//	// err wraps context.DeadlineExceeded
//
// # Concurrency
//
// A Runtime is not safe for concurrent use. Give each goroutine its own, which
// also isolates untrusted scripts from one another. A Go function that a script
// called may have other goroutines use the Runtime, one at a time, while it waits
// for them. If it returns while a call of theirs is under way, two goroutines use
// the Runtime at once: it panics where it finds that out.
package quickjs

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime/debug"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/parser"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// Runtime is an isolated JavaScript world: its own global object, intrinsics
// and interpreter stack.
//
// A Runtime is not safe for concurrent use.
type Runtime struct {
	rt     *vm.Runtime
	closed bool
	// scopes is how many of its scopes have not ended.
	scopes int
	// broken says a panic broke the runtime, which closeBroken closed.
	broken bool
	// ctx is the runtime's lifetime, which Close ends.
	ctx    context.Context
	cancel context.CancelFunc
	// onClose is what Close runs, newest last; see OnClose.
	onClose []*func()
	// nodeQuirks is WithNodeQuirks, which the parser and compiler are told.
	nodeQuirks bool
	// moduleFetchLimit is WithModuleFetchLimit, which an AsyncModuleLoader
	// is installed with.
	moduleFetchLimit int
	// noCodeGeneration is WithoutCodeGeneration, which node:vm respects too.
	noCodeGeneration bool
	// debug is WithDebugger: everything the runtime compiles is compiled for
	// a debugger.
	debug bool
	// uncalled is what the functions the runtime compiles keep until their
	// first calls (hostaccess.SetUncalled).
	uncalled regcomp.Uncalled
	// seqs are the Go sequences script has iterators over that have not
	// ended, which Close stops; seqDropped carries the stop of one whose
	// iterator was collected to the runtime's goroutine. See seq.go.
	seqs       map[*seqIter]struct{}
	seqDropped *AsyncWork
	// abort is AbortOn's channel. unwatch ends the watch watchStop keeps
	// on it and on the context in force, whose Done is watchDone; nil
	// before the first.
	abort, watchDone, watchAbort <-chan struct{}
	unwatch                      func()
	// uncaught is OnUncaughtException's handler, or nil.
	uncaught func(err error)
	// heapSampler is WithHeapProfileRate's, nil without it.
	heapSampler *vm.HeapSampler
	// looseEquals is looseEqualsFn's function, the zero Value before its first use
	// and once the runtime is closed.
	looseEquals Value
}

// Option configures a Runtime.
type Option func(*config)

type config struct {
	jit bool
	// jitBaseline is WithJITBaseline's: 0 for none, the default (the tier
	// on with the JIT), 1 for on, -1 for off.
	jitBaseline int8
	// jitBackground is WithJITBackground's: 0 for none, the default, 1
	// for true and -1 for false.
	jitBackground    int8
	jitMemoryLimit   int64
	moduleFetchLimit int
	memoryLimit      int64
	stackSize        int
	maxCallDepth     int
	locale           string
	nodeQuirks       bool
	noCodeGeneration bool
	debug            bool
	sourceMaps       bool
	sourceMapLoader  SourceMapLoader
	// gcYield is WithGCYield's: 0 for none, the default, 1 for on, -1 for
	// off.
	gcYield      int8
	randomSeeded bool
	randomSeed   int64
	// heapHooks, which only a test sets, refuse the heap its memory.
	heapHooks *heap.ReserveHooks
	// heapProfileRate is WithHeapProfileRate's, 0 for none.
	heapProfileRate int64
}

// WithJIT enables the experimental JIT: hot functions are compiled to native
// code, and regular expressions' patterns to machine code after their first
// match over a kind of subject. It requires a build with the quickjs_jit tag
// on linux/amd64, windows/amd64, darwin/arm64 or linux/arm64.
// Unsupported builds, denied executable memory and unsupported functions run in
// the interpreter. So does a program built with a Go newer than the engine knows,
// if that Go keeps its stacks in another way: it has no JIT then, and may keep
// garbage longer. Native code is owned by this Runtime and bounded by
// WithJITMemoryLimit; WithMemoryLimit does not count it, but counts some
// of what the Runtime keeps beside each function it runs with the JIT on, so
// a script near that limit may fail with ErrMemoryLimit a little sooner than
// with the JIT off (docs/sandboxing.md; for WebAssembly, docs/wasm.md).
// Eligible functions may promote after repeated calls or sustained looping;
// native execution and speedup are not guaranteed.
// Runtimes made with WithDebugger run their code in the interpreter.
// This is independent of WithoutCodeGeneration.
//
// A memory fault inside native code, which only a bug in the engine causes,
// is returned as ErrInternal only where the address is near zero: any other
// ends the process. Run untrusted code in a process of its own, or without
// the JIT, where such a bug is less likely, not impossible.
//
// The JIT compiles in the background by default, where GOMAXPROCS is more
// than 1, the Runtime running on meanwhile, so which code runs, and how
// fast, may differ from one run to the next; WithJITBackground(false) has
// it compile on the Runtime's goroutine, the same on every run.
//
// The JIT has two tiers, as V8 has Sparkplug and TurboFan: a baseline
// tier, on by default (WithJITBaseline), and the optimizing tier.
func WithJIT() Option { return func(c *config) { c.jit = true } }

// WithJITBaseline says whether a runtime with WithJIT runs the baseline
// tier beside the optimizing one. By default it does; WithJITBaseline(false)
// turns it off, as Node's --no-sparkplug does, and the optimizing tier
// compiles alone.
//
// The baseline tier makes each function's code from its register code by
// templates, without optimizing it, once the function has run about eight
// times its length, as V8's Sparkplug compiles from its bytecode. Its code
// runs the function's instructions without the interpreter's dispatch,
// reads the property caches in line, records what the sites meet for the
// optimizing tier, and never deoptimizes: functions that run warm but not
// hot, most of a large program's, run faster sooner. The code is the
// function's, shared by every closure of it in the runtime, so a program
// run again compiles nothing anew.
//
// Its cost is its compiles and its code, paid by functions that run
// briefly: v8bench's fresh bundles, a program evaluated once, took 3% to
// 7% longer with it (EvalBundle and ProgramBundle), a React render's first
// 2% longer. Turn it off for a host that runs each program once and
// briefly, or where the memory its code takes counts more than warm-up.
// It does nothing in a build without the JIT, or a runtime without WithJIT.
func WithJITBaseline(on bool) Option {
	return func(c *config) {
		c.jitBaseline = -1
		if on {
			c.jitBaseline = 1
		}
	}
}

// WithJITBackground says where the JIT (WithJIT) compiles. By default it
// compiles in the background where GOMAXPROCS is more than 1 and on the
// spot where it is 1, decided at each compile; true compiles in the
// background whatever GOMAXPROCS is, and false always on the spot. The
// default was on the spot before, when WithJITBackground took no argument
// and meant true.
//
// In the background, compiles are made on goroutines of the process's, at
// most a quarter of GOMAXPROCS, which the process's runtimes share, while
// the Runtime goes on running: a function due to be compiled runs in the
// interpreter until its code is done, and code compiled again runs on until
// its replacement is, as V8 compiles concurrently. The workers take the
// compiles whose functions ran most while they waited first, and drop
// those whose functions went unused for 50 ms or more of the program's
// running; a
// compile no worker has begun by the time its function has run for about
// as long again as it took to become hot is made on the spot, so that a
// process whose cores are all busy -- a runtime on each -- waits for its
// code no longer than about twice what compiling on the spot costs. With
// one P a worker would run only when the Runtime's goroutine is preempted,
// which native code never is, and code came late: Octane's Typescript took
// 27% longer at GOMAXPROCS 1 in the background, the V8 suite's first runs
// 1.5 to 4.8 times as long. With cores to spare Typescript runs 13% faster
// in the background.
//
// On the spot, the Runtime waits for each compile, the time the JIT spends
// compiling spent on its goroutine, and which code runs is the same on
// every run: for tests and hosts that compare runs. The results a script
// computes are the same either way. A Runtime has at most four compiles in
// the background at once, and installs finished ones only as it runs: at a
// function's entry or a loop's check, so a Runtime that is not running
// holds its finished compiles until it runs again or is closed. What a
// compile works in is the process's, not counted by WithJITMemoryLimit. It
// does nothing in a build without the JIT, or a runtime without WithJIT.
func WithJITBackground(on bool) Option {
	return func(c *config) {
		c.jitBackground = -1
		if on {
			c.jitBackground = 1
		}
	}
}

// WithJITMemoryLimit bounds the memory the JIT (WithJIT) holds for the
// Runtime: its machine code and all that describes it, what it has learned
// of the functions it compiled, the programs it lowered and the contexts
// its code runs in. It is apart from WithMemoryLimit, which counts no
// native code. Zero or less keeps the default: 64 MiB, or an eighth of
// WithMemoryLimit when that is set. It does nothing in a build without the
// JIT, or a runtime without WithJIT.
//
// It bounds the native code of the Runtime's WebAssembly (the WebAssembly
// namespace, wasm/wasmjs) as well, as much again: that code has a budget
// of the same size of its own, since it is compiled, and dropped, on
// whatever goroutine runs it. Past it the WebAssembly JIT drops code not
// called for 100 ms or more, then runs newly called functions in the
// interpreter until there is room (docs/wasm.md, Memory limits).
//
// The baseline tier's code, where the runtime has one, is bounded apart,
// by a quarter of the limit, so that it never takes the optimizing tier's
// room: past it the code least recently used is dropped, then functions
// run in the interpreter until there is room.
//
// The compiler's working memory is not counted, and is not this
// Runtime's: a compile takes the memory it works in from a pool the
// process shares between its runtimes and gives it back once its code is
// placed, so a runtime holds none between its compiles. The pool keeps as
// many as compile at once, each as large as the recent compiles needed --
// usually a megabyte or two, tens of megabytes while a function of
// thousands of instructions is compiled -- and lets one go once nothing
// has compiled in it for two of Go's collections.
//
// The limit is a ceiling, not a reservation: a runtime holds what its
// program's hot code takes. Code unused for about a second of the
// program's running is dropped whatever room there is, as the runtime runs
// and as control returns to the host, as V8 flushes old code, so a
// runtime that has gone idle, or moved on to other work, gives back what
// it no longer runs. When the JIT's memory is full, it drops the code that
// has gone longest unused, once it is old -- not used within the last two
// of Go's collections or 100 ms -- to make room; while all of it is in use, a
// function newly hot is not compiled, and runs in the interpreter, until
// some is old.
//
// What the JIT learns of a function first run while its memory is full is
// kept all the same, and counted from the function's compile or from the
// JIT's next look at what it holds, within 50 ms of the program's running
// (sooner after one of Go's collections). Until then it is held on top of
// the limit: what one such stretch of running brings up, measured at up to
// 400 KB -- 224 functions' state -- with the Web Tooling benchmark's tools
// run under a 2 MB limit, and 380 KB under 8 MB.
//
// A lower limit makes the JIT slower: with less room, hot code is dropped
// and compiled again more often, or refused and interpreted, so a program
// with many hot functions loses much of what the JIT gains it. A program
// running 600 hot functions, whose code and all the JIT keeps for it come
// to 4.5 MB, took 1.1 times as long under a 4 MB limit as under the
// default, 2 times under 2 MB, 2.5 times under 1 MB, and 2.8 times under
// 512 KB, against 2.9 times without the JIT. Lower it to run many runtimes
// in one process, or where memory is tight.
//
// The default holds every program measured: Octane's Typescript, the
// TypeScript compiler compiling itself, holds at most 21 MB, the whole of
// Octane run in one runtime 44 MB, the V8 suite 8 MB, a server rendering
// React 2 MB. With too little room the JIT spends its time dropping code
// and compiling it again: under 8 MB Typescript has 907 functions' code
// dropped and 608 compiles refused in a run, and compiles 2.7 times as
// often over three. A program larger than these -- a framework, a bundle
// of thousands of functions -- may need more: time it under a larger
// limit and keep the one past which it runs no faster.
func WithJITMemoryLimit(bytes int64) Option {
	return func(c *config) { c.jitMemoryLimit = bytes }
}

// WithGCYield sets whether the Runtime waits while Go's collector marks, in
// a process whose GOMAXPROCS is 1, so that the collector marks at full
// speed: on waits whatever else the process runs, off never waits. Without
// the option a Runtime waits so only where nothing else wants the P (below).
//
// Go's collector marks what the engine and its host keep in Go's memory. A
// script's objects are not there: the Runtime collects them itself, on its
// own goroutine, whatever this option says.
//
// With one P, Go runs no dedicated mark worker: a quarter of the P marks,
// so a mark phase lasts four times its work or more. Waiting, when the
// runtime finds the collector marking -- at its interrupt checks, which come
// at least every thousand loop iterations or four thousand calls, in the
// native interpreter's and the baseline tier's code at their budgets' polls,
// and where the JIT's code returns to Go or calls it -- it sleeps until the
// marking ends, its P idle, and Go marks with the idle P at full speed.
//
// The cost is a pause: each wait lasts one mark phase, longer the more the
// process holds in Go's memory, and the script does no work meanwhile. It
// helps only while the P would be idle otherwise. Another goroutine of the
// process that wants the CPU -- a busy loop, another request's work -- takes
// the P while the runtime waits, the marking goes on at a quarter of it, and
// the runtime waits that much longer.
//
// Without the option, a Runtime waits so unless its waits find that cost,
// which Go's own accounts prove: Go marks with an idle P, or leaves it
// idle, only while no goroutine is runnable, so either while the runtime
// waited proves the P was free, and a goroutine that holds it leaves both
// at none. Once the process's waits add up to 32 ms, the P free for under
// an eighth of them found it taken, and the process's runtimes stop waiting
// for the 8 mark phases after, twice as many after each further such finding
// up to 64, then try again. The backoff is the process's, since another
// goroutine takes the process's P, so a runtime made beside one takes it up
// rather than waiting as long again. It does not wait where GODEBUG has the
// collector stop the world already. WithGCYield(true) waits regardless, for
// a process that gives its one CPU to one runtime at a time;
// WithGCYield(false) never waits.
//
// It does nothing while GOMAXPROCS is more than 1: Go then marks on other
// Ps, or on idle ones, while the script runs. The runtime reads GOMAXPROCS
// at its first check while the collector marks, after each wait and every
// 64 checks made while the collector marks, so a change from 1 is seen at
// the next mark phase and one to 1 within 64 such checks.
//
// WithGCYield(false) has the Runtime not wait, either, for a collection of Go's
// that is to find which Values the host has dropped, where much may be. That wait
// is none of what is said above: it comes between scripts and at the end of the
// host's calls, with any number of Ps (docs/embedding.md, "The collector's pace").
//
// Deprecated: the option goes in v0.52.0. The wait stays, by the rule that
// holds without the option: a Runtime waits where nothing else wants the P.
func WithGCYield(on bool) Option {
	return func(c *config) {
		c.gcYield = -1
		if on {
			c.gcYield = 1
		}
	}
}

// gcYieldModes are vm's modes of WithGCYield's -1, 0 (none) and 1.
var gcYieldModes = [3]vm.GCYieldMode{vm.GCYieldOff, vm.GCYieldAuto, vm.GCYieldOn}

// WithMemoryLimit caps the memory a script may hold, beyond what the
// runtime's built-ins take. A script that exceeds it is stopped, and the
// Eval, call or job running it returns ErrMemoryLimit: like a cancelled
// context, it is not an exception the script can catch.
//
// The measure is the runtime's own heap -- its objects, strings and buffers
// -- which it walks from its roots when the process has allocated a quarter
// of the limit since it last did, and whenever what the engine has made
// for the script since would take it over: an allocation whose size the
// script chose is charged before it is made, a join, a template, JSON text,
// a spread or an array filled from an iterator as it is written, and what
// a built-in returns once it is made.
//
// What is limited is what the script holds -- what it can still reach --
// not what it has allocated over its life, which may be any amount, nor what
// the process takes from the system. Memory the script has let go of is not
// counted, though the runtime has not yet collected it, and the runtime lets
// its heap grow past what is live before it collects. So a process running a
// script near its limit uses more than the limit: one and a half to three
// times it for most scripts, up to four where the host makes many small
// arrays and keeps some, and up to five for one that replaces arrays of some
// kilobytes at random. Size a host for that. GOMEMLIMIT
// (runtime/debug.SetMemoryLimit) is no such limit: near it the process's
// garbage is collected sooner, the runtimes' included, but what is alive may
// pass it.
//
// The functions a script has count with their code, that of scripts the host has
// this runtime evaluate as well as that of texts the script evaluates or makes
// functions of, whose texts count too. A Program's code does not, which runtimes
// share, but for what this one makes to run it.
//
// What the host holds counts too: a Value it keeps counts against the limit,
// with all that it reaches, until Go finds the host has dropped it, which the
// engine has Go look for before it stops a script.
//
// A script that is stopped leaves what it made. What its globals and its functions
// name still counts, and the next call may meet the limit at once, however little it
// asks for. A host that goes on with the runtime has the script drop what is not
// wanted, or drops it itself, or makes a new runtime.
//
// A script is to leave a 32nd of its limit free. One that does not may be
// stopped with ErrMemoryLimit though what it asks for would fit: it is once it
// has met its limit four times in a row with less than that free. Else a
// script that lives just under its limit would spend its time having its
// memory measured.
//
// It is an estimate, within 15% of the live heap for each kind of value a
// script can hold; what Go closures inside the engine capture is not counted.
// A string cut from another shares its bytes where it is at least a quarter of
// them, and is then counted with the whole of the other; a shorter one is
// copied. A runtime with a limit is a little slower to allocate.
func WithMemoryLimit(bytes int64) Option {
	return func(c *config) { c.memoryLimit = bytes }
}

// WithRandomSeed makes Math.random deterministic: a runtime made with a
// seed draws the same numbers every time, and they are the numbers Node
// draws under node --random-seed=seed, whose generator, V8's xorshift128+,
// Math.random's is, seeded as V8 seeds it. Without it each runtime starts
// from a state drawn from the process's random source.
//
// The runtime's realms share one sequence, where each of Node's contexts
// starts its own: a realm made after the first draws where the runtime's
// sequence has got to. SetRandomSource replaces the generator. A seed of 0
// is a seed like any other, where node --random-seed=0 means none.
func WithRandomSeed(seed int64) Option {
	return func(c *config) { c.randomSeeded, c.randomSeed = true, seed }
}

// WithStackSize sets the number of value slots shared by all call frames.
//
// This bounds recursion depth: exhausting it raises "maximum call stack size
// exceeded" in the script, exactly as a browser engine does, rather than
// overflowing the goroutine stack. The slots are asked of the system as calls
// come to need them. Where they end a recursion before WithMaxCallDepth does,
// the depth it ends at can differ with the JIT, whose frames have sizes of
// their own.
func WithStackSize(slots int) Option {
	return func(c *config) { c.stackSize = slots }
}

// WithMaxCallDepth bounds recursion independently of the stack size, so that a
// function with very few locals still cannot recurse without bound.
func WithMaxCallDepth(frames int) Option {
	return func(c *config) { c.maxCallDepth = frames }
}

// WithModuleFetchLimit bounds how many modules an AsyncModuleLoader is asked
// for at once: across every import the runtime is loading, not for each
// graph. A request beyond the limit waits its turn, in the order it was made,
// and goes out when a call comes back. It is 8 unless set, and a limit below
// 1 is 1 -- one module at a time. A ModuleLoader answers one request at a
// time, and is not bounded.
func WithModuleFetchLimit(n int) Option {
	return func(c *config) { c.moduleFetchLimit = max(n, 1) }
}

// defaultModuleFetchLimit is WithModuleFetchLimit's limit unless set.
const defaultModuleFetchLimit = 8

// WithLocale sets the language a script means when it formats something
// without saying which language to format it in: what Intl answers with when
// it is given no locale, and what Date's toString and toLocaleString methods
// write in.
//
// The tag is written the way a tag is written -- "de-DE", "zh-Hant-TW". Left
// unset, the runtime takes the language the machine is set to: the user's
// locale on Windows, LC_ALL, LC_MESSAGES or LANG on Unix, and English where
// none of them says. That is what every other engine does, so that a program
// run twice in the same environment is not given two different answers.
//
// It is ICU's default locale too, as V8's is, whose data ICU reads where a
// locale's own leaves something out: the collations Intl.Locale lists for a
// locale ICU has no collation data for are the default locale's.
func WithLocale(tag string) Option {
	return func(c *config) { c.locale = tag }
}

// WithNodeQuirks enables observable Node.js behavior where it intentionally or
// temporarily differs from the JavaScript and internationalization standards.
//
// In Intl and Temporal it reproduces Node 26's proleptic Islamic era names,
// Japanese h12 preference, and Temporal locale-formatting behavior for
// standalone era and hour-cycle options, among go-intl's named divergences;
// and Intl.NumberFormat refuses, as ICU does, a numeric string whose first
// digit is more than 999,999,999 places below the point, which the standard
// formats as the number it is. In the language it follows V8: strict code may assign to a call, which
// throws a ReferenceError when it runs; and Annex B hoists a function declared
// in a block over the arguments object, and over a function an enclosing
// block declares with the same name; and a script's global functions and vars
// are created in the order they are written, where the standard creates the
// functions first; and strict code assigning to a global name asks a proxy on
// the global object's chain nothing first, taking it to have the name, where
// the standard asks its has trap; and Iterator.prototype.take and drop take a
// finite count past 2^53 - 1, which the standard refuses; and a sloppy
// function's caller and arguments say what called it and with what, through
// accessors on Function.prototype, as V8's do, where standards mode keeps
// the standard's %ThrowTypeError% there and gives a sloppy ordinary function
// an own caller accessor instead, which the standard permits, and no
// arguments; and Date.prototype.setYear reads the date's time value after
// converting the year, where the standard reads it first; and a var
// statement's initializer, and Annex B's of a for-in head, for (var a = 0
// in o), resolve the name after the value is made, so that inside a with
// statement an initializer that deletes the object's property writes the
// var, where the standard resolves the name first and writes the object;
// and a class evaluates its computed keys before it checks that what it
// extends is a constructor and reads its prototype, where the standard does
// so first.
// Error instances have an own stack accessor accepting any assigned value,
// where the standard inherits Error.prototype.stack and its setter requires
// a string and creates an own data property.
// Intl.DateTimeFormat
// refuses, with V8's RangeError, a Temporal plain date whose midnight, or a
// plain date-time, is past the instants a Date can hold, which the standard
// formats; and Intl.Locale answers a Unicode extension keyword with no value
// -- a calendar, collation, hour cycle, numbering system or first day of the
// week -- as "true", and its getCalendars and the like as ICU's "yes", where
// the standard answers ""; Intl.Locale's getTextInfo answers "ltr" where
// the direction is unknown -- a script of none, like Common or Braille, one
// unregistered or private use, or a language whose script cannot be found
// -- where the standard has no direction; and Intl.Locale's maximize keeps a
// locale that names a language, a script and a region as it is, as ICU
// does, though the script is "Zzzz" or the region "ZZ", which the standard
// fills in: "en-Zzzz-US" rather than "en-Latn-US". Intl.DisplayNames' of
// keeps the case of a region, a script, a currency or a calendar code, as
// V8 does, so that it names no region, script or calendar not written in
// ICU's own case and writes the code back as it came: calendar "ISLAMIC" is
// "ISLAMIC" where the standard, which canonicalizes the code first, answers
// "Hijri Calendar".
//
// Under it, as ICU does, Intl.NumberFormat writes an accounting amount with
// signDisplay "never" by the plain currency pattern, Norwegian -1 euro
// "1,00 €" where the standard writes "€ 1,00"; writes a currency in the
// format of the currency of the locale's region where that has one of its
// own, US dollars in en-DE "-US$1,234.50" rather than "-1.234,50 US$";
// and rounds a number to an increment other than 1 or 5 from ICU's fast
// reading of the double, which past about sixteen digits is not the double's
// own decimal -- though not a numeric string, which was never a double, nor
// formatRange's ends, which ICU's range formatter reads accurately; and
// writes a range whose ends are the same double but not the same number, a
// BigInt or a numeric string past an int64 among them, as the first marked
// approximate, "~0.1" where the standard writes "0.1–0.10000000000000000001".
// Intl.RelativeTimeFormat with numeric "auto" names in words any
// offset within 0.005 of a whole one from -2 to 2, 1.004 days "tomorrow"
// where the standard writes "in 1.004 days". Intl.ListFormat's formatToParts
// leaves an empty item out, joining the literals either side of it.
// Intl.DateTimeFormat makes a time style in a locale's -u-hc cycle even where
// hour12 overrode it, "02:12:47 PM" rather than "2:12:47 PM". Intl.Collator
// compares two strings from after the prefix they share, as ICU's does, so
// that with numeric Arabic-Indic 15 sorts after 100. And the host's zone, where
// nothing names it, is ICU's guess from the C library's abbreviations, or
// Etc/Unknown on Windows, where the standard takes the host's offset.
// Intl.DateTimeFormat's resolvedOptions reports no year where the pattern it
// chose writes the week-based one, as Telugu's month and year does, where the
// standard reports the year it writes. And Date's getTimezoneOffset counts
// whole minutes, truncated: 16 for Abidjan's local mean time in 1900, 16
// minutes and 8 seconds, where the standard answers 16.133333333333333.
// Temporal reads a string's annotations a character ahead, as ixdtf before
// 0.6.7 does: it refuses [a=b] and [u-ca=x], whose key and value are of one
// character, and takes [aa=-b] and [Asia/Calcutta/], which the grammar does
// not. It clamps the year of an ISO PlainMonthDay to an int32 as it does any
// date's: {year: 1000000000000004, monthCode: "M02", day: 29} is 02-28 where
// the standard, which uses that year only to apply overflow, answers 02-29.
// And DataView's byteLength and byteOffset throw for a view out of bounds of
// its buffer, where the standard answers 0. A Promise subclass's resolve
// that throws when a then's reaction settles the subclass's promise is
// followed by its reject, given the exception, where the standard hands
// the exception to the host (OnUncaughtException). A regular expression's
// class under the i and v flags folds two of its operands as V8 does:
// \p{ASCII} without the Kelvin sign and the long s, which fold into it, and
// a \q{...} string of one character to its folding alone, so that
// /\p{ASCII}/iv does not match "K" and /[\q{C}]/iv does not match "C",
// where the standard matches both.
// The WebAssembly namespace wasm/wasmjs installs validates modules against
// V8's limits rather than the WebAssembly JavaScript interface's: a memory64
// may declare at most 262,144 pages, where the interface allows 2^37-1, and a
// module may have up to 100,000 memories, where the interface allows 100.
// A growable SharedArrayBuffer of a shared WebAssembly memory -- its
// toResizableBuffer() -- cannot be deserialized, structuredClone throwing an
// Error and a worker it is posted to hearing a messageerror, where the
// standard clones it as it clones any growable SharedArrayBuffer.
//
// It is useful for hosts that prioritize Node compatibility over conformance.
func WithNodeQuirks() Option {
	return func(c *config) { c.nodeQuirks = true }
}

// New creates a Runtime with the standard globals installed.
//
// It returns one though the system has no memory for it: no address space for
// its heap, or no memory for the globals. Such a Runtime runs nothing. Each of
// its methods that returns an error returns the one that says why, which is
// ErrMemoryLimit to errors.Is and wraps the system's error, if there is one;
// but those that only read source (CheckSyntax, CheckModuleSyntax, Compile) do
// their work, and Close returns nil. Its other methods do nothing or return a
// zero value. So the first Eval tells. A limit of WithMemoryLimit is never why,
// however low: it is on what a script holds beyond the globals.
func New(opts ...Option) *Runtime {
	var c config
	for _, o := range opts {
		o(&c)
	}
	r := &Runtime{rt: vm.New(vm.Config{
		JIT:            c.jit,
		JITNoBaseline:  c.jitBaseline < 0,
		JITMemoryLimit: c.jitMemoryLimit,
		MemoryLimit:    c.memoryLimit,
		StackSize:      c.stackSize,
		MaxCallDepth:   c.maxCallDepth,
		Locale:         c.locale,
		NodeQuirks:     c.nodeQuirks,
		Debug:          c.debug,
		GCYieldMode:    gcYieldModes[c.gcYield+1],
		RandomSeeded:   c.randomSeeded,
		RandomSeed:     c.randomSeed,
		HeapHooks:      c.heapHooks,
	}), nodeQuirks: c.nodeQuirks, noCodeGeneration: c.noCodeGeneration,
		moduleFetchLimit: c.moduleFetchLimit, debug: c.debug}
	switch c.jitBackground {
	case 0:
		r.rt.SetJITBackgroundAuto()
	case 1:
		r.rt.SetJITBackground(true)
	}
	if c.moduleFetchLimit == 0 {
		r.moduleFetchLimit = defaultModuleFetchLimit
	}
	r.rt.Host = r
	// A panic that unwound the engine's frames, whoever recovers it: the
	// runtime runs no more script (vm.Unwound).
	r.rt.OnUnwound = r.closeBroken
	r.ctx, r.cancel = context.WithCancel(context.Background())
	if r.rt.InitErr() != nil {
		return r
	}
	if c.heapProfileRate > 0 {
		r.heapSampler = r.rt.SampleHeap(vm.HeapSamplerConfig{Rate: uint64(c.heapProfileRate)})
	}
	if !c.noCodeGeneration {
		r.installCodeGeneration()
	}
	if c.debug {
		// A debugger evaluates code in a paused frame whether or not the
		// script may generate code from strings.
		r.rt.SetDebugEvaluator(r.compileEval)
	}
	if c.sourceMaps {
		r.installSourceMaps(c.sourceMapLoader)
	}
	return r
}

// Close releases the runtime. Using a Runtime after Close returns ErrClosed
// from every method, and so does each method of its Values and Promises that
// returns an error. Its Values cannot be read any more, and those of their
// methods that return no error say so as they can: String is "<closed>" (Value
// has the rest). Take what you need of a Value before Close; an *Error can be
// read after it.
//
//	v, _ := rt.Eval("'a'")
//	s := v.String() // "a"
//	rt.Close()
//	v.String() // "<closed>"
//
// It may be called from inside the runtime's own script -- by a Go function
// the script called, as process.exit is -- and then stops that script: it
// runs no further than its next call or loop iteration, nothing it has can
// catch that, and the call that ran it returns ErrClosed. Like every other
// method, Close is for the runtime's own goroutine; a host that must end a
// runtime from another cancels the context it runs under.
//
// Where addresses have 32 bits a host may close so many runtimes, one after
// another, that the addresses they had are short until Go's collector has run
// once more: a Close waits for that then, a tenth of a second at the most. Where
// they have 64 it never waits.
func (r *Runtime) Close() error {
	rt, was := r.rt, false
	if rt != nil {
		// To the end, though a hook of the host's panics: what an idle collection
		// tells of would run here, on its goroutine, once the jobs are closed.
		rt.BeginClose()
		defer rt.EndUse()
		defer func() {
			rt.ReleaseClosed()
			r.rt, r.heapSampler, r.looseEquals = nil, nil, Value{}
		}()
		was = rt.HostRuns() // the hooks
	}
	r.closed = true
	if r.unwatch != nil {
		r.unwatch()
		r.unwatch = nil
	}
	if rt != nil {
		if rt.Running() {
			rt.Halt(ErrClosed)
		}
		if h := hostaccess.Closing; h != nil {
			h(r)
		}
		rt.Close()
		// What was posted to an AsyncWork and has not run is told now.
		rt.CloseHostJobs()
	}
	// The runtime's work stops, and then what the host holds is released,
	// as a node worker's handles are closed and its cleanup hooks run.
	if r.cancel != nil {
		r.cancel()
	}
	hooks := r.onClose
	r.onClose = nil
	for i := len(hooks) - 1; i >= 0; i-- {
		if hooks[i] != nil {
			(*hooks[i])()
		}
	}
	if rt != nil {
		rt.HostRan(was)
	}
	return nil
}

// GC runs a major garbage collection on the runtime's JavaScript heap,
// reclaiming unreachable JavaScript objects, strings, BigInts, shapes, and what
// the Values held that the host has released, and gives the memory they lay in
// back to the system.
// It takes a few milliseconds for what is alive and for what is given back, and
// does not wait for Go's collector, but has it run on a goroutine of its own if
// what the runtime let go of was much of Go's heap.
//
// A runtime collects as its scripts run, and keeps memory for what they are to
// allocate next. One that is left alone, or called for next to nothing, is
// collected by itself within some seconds, and gives that memory back. A host
// calls GC where it wants that sooner, or between two requests, so that fewer
// collections fall into one.
//
// What a Value held that the host has dropped, and not released, goes once Go's
// collector has found that one dropped. To have it all go now, call runtime.GC and
// then GC, both, three times in a row; once, where the host does so now and then.
// Values given one after another are told of together at first, so that one dropped
// beside others that are kept is found by the third time. Without either call it
// goes as the host goes on, or once the runtime is left alone.
//
// A Go function that a script called may call it too. The functions that wait for
// that one may hold objects, which are found by reading the goroutine's stack, where a
// word that an earlier call left may keep an object or two that nothing has any
// more, until a later collection. Where none can be made -- on another goroutine than
// the script's, whose stack is not read -- it is made at the next safepoint instead.
//
// Calling GC on a nil or closed runtime is a no-op. Like every Runtime
// method, GC must be called on the runtime's goroutine.
func (r *Runtime) GC() {
	if r == nil || r.closed || r.rt == nil {
		return
	}
	var g vm.EntryGuard
	ok := r.enterHost(true, &g)
	if !ok {
		return
	}
	defer g.Exit()
	r.rt.GC()
	g.Complete()
}

// ReserveMemory asks for room for n bytes that the host is about to make for the
// script, before they are made: the contents of a file, an answer's body, a
// result whose size the script chose. Where they would take the script past the
// runtime's limit (WithMemoryLimit), counted anew if need be, it returns
// ErrMemoryLimit, and the script that is running is stopped, as by an allocation
// of its own: it cannot catch it, whatever the Go function it called returns.
// Where no script is running nothing is stopped, and the error is all there is.
//
// The n bytes count until the script's memory is next measured, and no longer:
// from then on what the host has given the script counts, and nothing for what
// it has not, so that there is nothing to give back. Memory that the host keeps
// for itself is not the limit's to count.
//
// It returns nil in a runtime without a limit, and where n is 0 or less, for
// which nothing is counted. In any case it returns ErrClosed once the runtime is
// closed, and what New had no memory for where there is no runtime to use, so that
// ReserveMemory(0) asks whether there is one.
func (r *Runtime) ReserveMemory(n int64) (err error) {
	var g vm.EntryGuard
	ok := r.enterHost(false, &g)
	if !ok {
		return r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	was := r.rt.Stopped()
	err = vm.HostChargeMemory(r.rt, n)
	if err != nil && !r.rt.Running() {
		r.rt.SetStopped(was)
	}
	g.Complete()
	return err
}

// OnClose has fn run when the runtime is closed, which is where a host
// releases what it holds for the script: a file, a connection, a goroutine
// to wait for. Close runs the hooks on its own goroutine before it returns,
// the newest first, after the script has stopped, what was posted to an
// AsyncWork has been told, and the runtime's Context has been cancelled -- as
// a node worker runs its cleanup hooks when it ends, process.exit included.
// The runtime is closed when they run: they touch nothing of it.
//
// It returns what removes the hook, for a resource released before then. On
// a closed runtime, fn runs at once. Both are called on the runtime's
// goroutine, as every Runtime method is.
func (r *Runtime) OnClose(fn func()) (remove func()) {
	if r.closed {
		fn()
		return func() {}
	}
	p := &fn
	r.onClose = append(r.onClose, p)
	return func() {
		for i, h := range r.onClose {
			if h == p {
				r.onClose[i] = nil
				return
			}
		}
	}
}

// Context is the runtime's lifetime: it is cancelled when the runtime is
// closed. A host function that starts work for the script -- a request, a
// program, anything that settles a Promise later -- starts it with this
// context, so that closing the runtime stops the work rather than leaving it
// to finish for no one. It is safe to call from any goroutine.
func (r *Runtime) Context() context.Context {
	if r.ctx == nil {
		return context.Background()
	}
	return r.ctx
}

// ErrMemoryLimit is returned when a script has exceeded the memory limit
// WithMemoryLimit set, or filled the engine's heap where no limit is set: 32
// GiB at most, 1 GiB on a system of 32 bits, 2 on WebAssembly, and less where
// the process's address space is small. The error then says how much the heap
// may have, and for an array, a Map or a Set longer than any may be how many it
// may have. Where it was the system that refused the heap more memory, or a
// Runtime that New makes any, the error says so and wraps the system's:
// errors.Is finds both. Where no memory at all is left for what the engine was
// doing, the runtime is closed too, and its other methods return ErrClosed.
var ErrMemoryLimit = vm.ErrMemoryLimit

// ErrClosed is returned by a Runtime that has been closed, and by a Value that was
// released or whose Scope has ended, whose error says so and wraps this one.
var ErrClosed = errors.New("quickjs: runtime is closed")

// ErrModuleExists is why EvalModule refuses a specifier: the runtime has a
// module under that name already -- evaluated, failed, imported, or set by
// SetModule. A module's name is fixed once the runtime has it, as a module
// map's entries are; to load changed source, use a new name or a new Runtime.
var ErrModuleExists = errors.New("quickjs: a module of that name exists already")

// ErrForeignValue is returned when a Value of one Runtime is handed to
// another: to Set, Encode or NewArray, as a call's argument or receiver, to
// Equal, SetModuleValues, Throw, DetachArrayBuffer or Serialize, or as what a
// Go function returns, which the script calling it then throws. A runtime's
// objects are read with its own shapes and atoms, and its functions run its
// own closures on its own goroutine, so no other runtime may hold them: a
// value moves between runtimes by being cloned, with Serialize and
// Deserialize. The zero Value belongs to no runtime and is taken by any.
var ErrForeignValue = errors.New("quickjs: a value of another runtime cannot be used here")

// ErrInternal reports a bug in the engine itself, reached by running a script.
//
// A host embedding this package to run untrusted code must not be taken down by
// the code it is sandboxing, so a panic inside the engine under the calls
// that run code -- the Runtime's and a Realm's Eval methods, EvalModule,
// RunProgram, RequireModule, RunJobs and RunJobsContext, and the jobs a
// Value's Await runs -- is caught there and returned as an error instead. It
// is deliberately not a JavaScript exception: a script cannot catch one,
// because after an internal failure the runtime's invariants are no longer
// known to hold. The boundary is the outermost such call: one that a Go
// function the script called makes, and a WebAssembly call between, let the
// panic go on to it as it came, since the script would run on in frames the
// panic unwound. A Go function called by script that calls back in sees the
// panic itself, not ErrInternal. The other calls into the runtime -- a
// Value's Call, New, Get, Set, String and the like -- have no boundary: the
// panic reaches their caller with its own value, who may recover it. Try is a
// boundary around any of them, and returns the error instead.
//
// Whichever call it was, one that ran script and did not end normally closes
// the runtime as it ends, since the frames it left are not restored: for a
// panic of a Go function the script called, of a host's callback such as a
// module loader, or of the engine's own, and for its goroutine's exit
// (runtime.Goexit, as testing's FailNow does). A host that recovers the
// panic finds the runtime closed (ErrClosed). So does a Go function that
// returns to the script after recovering a panic of its own call into the
// runtime: the panic goes on from its return. It is so for the rest of the
// host's code that a script waits for: a Go sequence, the clock, the random
// source, a module loader, what OnImportMeta fills in, a source map's
// loader, a CloneCodec.
//
// This does not hold for every memory fault inside the code the JIT makes
// (WithJIT). Go makes a panic, which can be returned as an error, only of a
// fault at an address near zero: any other ends the process. A host that
// runs untrusted code should run it in a process of its own, or without the
// JIT, where such a bug is less likely, not impossible.
//
// Seeing one is always a bug worth reporting.
var ErrInternal = errors.New("quickjs: internal error")

// guard converts a panic inside the engine into an error.
//
// The runtime is marked closed, since continuing to use one whose invariants
// may have been broken is worse than refusing to. nested says the call it
// guards was made while the runtime ran -- by a Go function the script
// called -- whose script would go on in frames the panic unwound: the
// panic goes on as it came, and the outermost call makes the error of the
// first panic's value and stack, which the engine recorded (vm.Unwound).
//
// A goroutine's exit under the call (runtime.Goexit, as testing's FailNow
// does), which no recover sees, closes the runtime as a panic does. It is
// told by ended, which the call sets as what it runs returns: an exit in a
// job of the host's, or in a callback made between jobs, leaves no frames.
// It is told by the frame depth too, which was depth as the call began and
// is that again where the call ends normally.
//
// What ends abnormally may do so outside every entry, as a function of Try's
// does between its calls: the runtime is taken for what is written here.
// Where it finds that a collection has panicked meanwhile, that panic was the
// first, and p is named after it.
func (r *Runtime) guard(err *error, nested bool, depth int, ended *bool) {
	p := recover()
	if p == nil && *ended && (r.rt == nil || r.rt.FrameDepth() == depth) {
		return
	}
	if rt := r.rt; rt != nil {
		rt.BeginClose()
		defer rt.EndUse()
	}
	if p == nil {
		if r.rt != nil {
			vm.HostUnwound(r.rt, "quickjs: the goroutine exited under a call into the runtime")
		}
		r.closeBroken()
		return
	}
	if r.rt == nil {
		r.closeBroken()
		*err = fmt.Errorf("%w: %v\n%s", ErrInternal, p, debug.Stack())
		return
	}
	u := vm.HostUnwound(r.rt, p)
	if nested {
		panic(p)
	}
	if u.Value == any(ErrMemoryLimit) {
		// The engine's heap had no memory at all for an allocation.
		*err = r.rt.SpentError()
		r.closeBroken()
		return
	}
	r.closeBroken()
	*err = fmt.Errorf("%w: %v\n%s", ErrInternal, u.Value, u.Stack)
	if last := fmt.Sprint(p); last != fmt.Sprint(u.Value) {
		*err = fmt.Errorf("%w\nthen a panic of: %s", *err, last)
	}
}

// guarded is what run returns, a call that runs code, guarded.
func (r *Runtime) guarded(run func() (Value, error)) (v Value, err error) {
	ended := false
	defer r.guard(&err, r.rt.Running(), r.rt.FrameDepth(), &ended)
	v, err = run()
	ended = true
	return v, err
}

// hostReturned is asked where Go code of the host's returns to the engine in
// the middle of what a script does -- a Go function, a sequence, a clock --
// with the frame depth the code was called at. A call into the runtime that
// ended abnormally under the code, its panic recovered by it, left its
// frames, and the script would go on in them: the panic goes on in the
// script's place. The tests' hostCode names every way for the host to give
// the runtime code, and why those that do not ask need not.
func hostReturned(rt *vm.Runtime, depth int) {
	if rt.LeftSince(depth) {
		vm.HostUnwoundCheck(rt, depth)
	}
}

// Try runs fn and returns its error. A panic inside fn, or in anything fn
// calls, becomes an error wrapping ErrInternal, with the first panic's value
// and stack, and closes the runtime: throw it away and make a new one. Where
// fn ends by another panic than the first, which may have been the engine's
// as it collected between two calls, the error's text ends with that one's
// value. Try is for the calls that have no boundary of their own (ErrInternal
// says which), one Try around as many of them as belong together. Exceptions
// the script throws are ordinary errors, as they are without Try.
//
//   - A panic of your own Go code in fn counts too, even where fn has called
//     no script: Try cannot tell whose panic it is safe to go on after.
//   - Inside a Go function that script called, Try does not stop the panic:
//     that script cannot go on either. The panic passes through to the
//     outermost Eval or Try, which returns the error.
//   - runtime.Goexit (testing's t.FailNow and t.Fatal call it) ends the
//     goroutine, so Try does not return. If script was running, the runtime
//     is closed.
//   - On a closed runtime, Try returns ErrClosed and does not run fn.
//   - fn may close the runtime. Its later calls get ErrClosed, and Try
//     returns whatever fn returns.
//   - What Go itself cannot recover still ends the process: a Go stack
//     overflow, running out of memory, concurrent map writes, os.Exit, a
//     panic on another goroutine, such as one that fn starts, and a memory
//     fault, unless its address is near zero.
//
// Try sets no time limit: use CallContext for that. Call it on the runtime's
// own goroutine, and keep no result of a failed fn.
func (r *Runtime) Try(fn func() error) (err error) {
	if err := r.closedOrInitErr(); err != nil {
		return err
	}
	// An exit of fn's own is none of the runtime's: only frames left tell.
	ended := true
	defer r.guard(&err, r.rt.Running(), r.rt.FrameDepth(), &ended)
	return fn() // gcroot: what is deferred collects after a panic alone, when fn has given nothing
}

// closeBroken closes the runtime once a panic has broken it, whoever
// recovers the panic (the engine's OnUnwound, the guard): it runs no more
// script, its Context is cancelled, and what was posted to an AsyncWork
// and has not run -- behind the function that panicked, perhaps -- is
// told the runtime is closed. The rest of Close waits for the outermost
// call to end.
func (r *Runtime) closeBroken() {
	if r.broken {
		return
	}
	r.broken = true
	r.closed = true
	if r.cancel != nil {
		r.cancel()
	}
	if r.rt != nil {
		// What would run script of it stops at its first call.
		r.rt.Halt(ErrClosed)
		r.rt.CloseHostJobs()
	}
}

// Eval compiles and runs src, returning its completion value.
func (r *Runtime) Eval(src string) (Value, error) {
	return r.EvalContext(context.Background(), src)
}

// EvalContext is Eval with cancellation.
//
// The interpreter checks ctx periodically, so a script that loops forever stops
// when the context is cancelled or its deadline passes. The returned error
// wraps ctx.Err() in that case, so errors.Is(err, context.DeadlineExceeded)
// identifies a timeout.
func (r *Runtime) EvalContext(ctx context.Context, src string) (Value, error) {
	return r.EvalFileContext(ctx, "<eval>", src)
}

// EvalFile compiles and runs src, using name in stack traces.
func (r *Runtime) EvalFile(name, src string) (Value, error) {
	return r.EvalFileContext(context.Background(), name, src)
}

// EvalFileContext is EvalFile with cancellation, as EvalContext is Eval with
// it: the script is called name in stack traces, and stops when ctx is done.
func (r *Runtime) EvalFileContext(ctx context.Context, name, src string) (Value, error) {
	return r.evalIn(ctx, nil, name, src)
}

func (r *Runtime) closedOrInitErr() error {
	if r == nil || r.closed || r.rt == nil {
		return ErrClosed
	}
	if err := r.rt.InitErr(); err != nil {
		return err
	}
	return nil
}

// evalInternal evaluates a script of this module's own -- the standard
// library's, qjs's -- compiled as though the runtime had no debugger, so
// that one neither lists it nor stops in it.
func (r *Runtime) evalInternal(name, src string) (Value, error) {
	if err := r.closedOrInitErr(); err != nil {
		return Value{}, err
	}
	return r.guarded(func() (Value, error) {
		fn, err := compileScript(src, name, compileConfig{uncalled: r.uncalled}, r.nodeQuirks, false)
		if err != nil {
			return Value{}, err
		}
		return r.runIn(context.Background(), nil, fn)
	})
}

func init() {
	hostaccess.VM = func(rt any) *vm.Runtime { return rt.(*Runtime).rt }
	hostaccess.Usable = func(rt any) error { return rt.(*Runtime).closedOrInitErr() }
	hostaccess.Wrap = func(rt any, v vm.Value) any { return wrapValue(rt.(*Runtime).rt, v) }
	hostaccess.Held = func(rt any, err error) error { return heldThrown(rt.(*Runtime).rt, err) }
	hostaccess.Unwrap = func(v any) vm.Value {
		val := v.(Value)
		if val.closed() {
			return vm.Undefined
		}
		return val.v
	}
	hostaccess.Pinned = func(v any) vm.Value {
		val := v.(Value)
		if val.closed() {
			return vm.Undefined
		}
		if val.rt != nil {
			if !val.rt.InUse() {
				panic("hostaccess.Pinned: nobody has the value's runtime")
			}
			val.rt.HoldValue(val.v)
			val.keep()
		}
		return val.v
	}
	hostaccess.ValueVM = func(v any) *vm.Runtime { return v.(Value).rt }
	hostaccess.SetUncalled = func(rt any, u regcomp.Uncalled) { rt.(*Runtime).uncalled = u }
	hostaccess.EvalInternal = func(rt any, name, src string) (any, error) {
		return rt.(*Runtime).evalInternal(name, src)
	}
	hostaccess.FunctionBody = func(paramsEnd int) any {
		return CompileOption(func(c *compileConfig) { c.functionBody, c.paramsEnd = true, paramsEnd })
	}
	hostaccess.ScriptsText = func() any {
		return CompileOption(func(c *compileConfig) { c.own, c.scriptsText = true, true })
	}
}

// evalIn runs a script in a realm, or in the runtime's own when re is nil, and
// then the jobs it queued.
func (r *Runtime) evalIn(ctx context.Context, re *vm.Realm, name, src string) (Value, error) {
	if err := r.closedOrInitErr(); err != nil {
		return Value{}, err
	}
	return r.guarded(func() (Value, error) {
		fn, err := r.compile(src, name)
		if err != nil {
			return Value{}, err
		}
		return r.runIn(ctx, re, fn)
	})
}

// runIn runs compiled code in a realm, or in the runtime's own when re is
// nil, and then the jobs it queued.
func (r *Runtime) runIn(ctx context.Context, re *vm.Realm, fn *bytecodeFunc) (result Value, err error) {
	return r.runCode(ctx, re, fn, false)
}

// runCode is runIn for fn, as a program a host may run again, if program. Not
// inlined: its closure is known by its name (vm's holdsNothing).
//
//go:noinline
func (r *Runtime) runCode(ctx context.Context, re *vm.Realm, fn *bytecodeFunc, program bool) (result Value, err error) {
	if err := r.closedOrInitErr(); err != nil {
		return Value{}, err
	}
	var g vm.EntryGuard
	ok := r.enterHost(true, &g)
	if !ok {
		return Value{}, r.closedOrInitErr()
	}
	defer g.ExitTo(&err)

	rt := r.rt
	rt.PollGoGC()
	nested, ctxL := r.enter(ctx)
	defer ctxL.leave(&err)

	var v vm.Value
	rt.SayEntry(&g)
	switch {
	case program && re == nil:
		v, err = vm.RunProgram[struct{}](rt, fn)
	case program:
		rt.InRealm(re, func() { v, err = vm.RunProgram[struct{}](rt, fn) })
	case re == nil:
		v, err = rt.Run(fn)
	default:
		v, err = rt.RunIn(re, fn)
	}
	if r.closed {
		// A Go function the script called closed the Runtime, which has
		// nothing left to run and nothing to hand back. Its stack, which the
		// script was still running on when it was closed, is free now.
		if !nested {
			rt.ReleaseClosed()
		}
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		g.Complete()
		return Value{}, r.wrapError(err)
	}
	// Pin v across DrainJobs (which may collect) until wrapValue installs its HostRoot.
	sc := rt.Heap().OpenHandleScope()
	rt.Heap().PinValue(v.HeapValue())
	// Promise reactions are queued rather than run synchronously, so the queue
	// is drained before returning; otherwise a then callback registered by the
	// script would never run. From inside a running script it is left for
	// that script's turn to drain, as its own reactions are.
	if !nested {
		rt.SayEntry(&g)
		if err := rt.DrainJobs(); err != nil {
			if !r.closed && !rt.HeapClosed() {
				rt.Heap().CloseHandleScope(sc)
			}
			g.Complete()
			return Value{}, r.wrapError(err)
		}
	}
	if r.closed || rt.HeapClosed() {
		g.Complete()
		return Value{}, ErrClosed
	}
	out := wrapValue(rt, v)
	rt.Heap().CloseHandleScope(sc)
	g.Complete()
	return out, nil
}

// ctxLeave restores a Runtime's execution context and async context without
// allocating an escaping closure holding a raw vm.Value.
type ctxLeave struct {
	r  *Runtime
	rt *vm.Runtime
	// nested is a call from inside a running script, whose async context
	// is its script's.
	nested bool
	// part is a call that is part of a run which goes on after it, a
	// script's or the queue's: own is the context it was given, prev the
	// run's.
	part      bool
	own       context.Context
	prev      context.Context
	prevAsync vm.Value
	// root keeps prevAsync while script runs.
	root   *heap.RootCell
	cancel func()
}

// leave puts back what enter found, and ends the stop of a call its own
// context stopped, which is the call's alone. Where the run the call is part of
// is over, the call's error is that: what the call ran under said no more than
// that one of the two had ended (within).
func (l ctxLeave) leave(err *error) {
	l.rt.BeginUse()
	defer l.rt.EndUse()
	was := l.rt.HostRuns() // the contexts' methods
	if l.cancel != nil {
		l.cancel()
	}
	l.rt.SetContext(l.prev)
	l.r.watchStop()
	if l.part && !l.r.closed && l.rt.Stopped() != nil && (over(l.own) || over(l.prev)) {
		if l.rt.EndOwnStop() && *err != nil {
			*err = l.r.wrapError(l.rt.Stopped())
		}
	}
	l.rt.HostRan(was)
	if l.nested {
		return
	}
	l.rt.SetAsyncContext(l.prevAsync)
	if l.root != nil {
		l.rt.ReleaseHostRoot(l.root)
	}
}

// over reports whether ctx, which may be nil, has ended.
func over(ctx context.Context) bool { return ctx != nil && ctx.Err() != nil }

// enter sets the context a call runs under, and returns whether the call is
// made from inside a running script and what restores things after it.
//
// A stop belongs to who set it. A call from inside a script -- a host
// function evaluating more -- or from a job, a posted function or a handler
// while the queue is run is part of that run: it runs under the run's context
// as well as its own, so the run's deadline still bounds it, and the run's is
// what is in force again after it. Its own stops the call alone, and the
// script or the queue goes on (EndOwnStop).
func (r *Runtime) enter(ctx context.Context) (nested bool, leave ctxLeave) {
	// The engine is held here rather than read again on the way out: a Go
	// function the script called may have closed the Runtime, which lets go
	// of it.
	rt := r.rt
	rt.BeginUse()
	defer rt.EndUse()
	nested = rt.Running()
	l := ctxLeave{r: r, rt: rt, nested: nested, prev: rt.Context()}
	if !nested {
		// Whatever was in force before -- a loop's, between its tasks -- is
		// again after, and so is the async context: a script that set one
		// for the rest of its turn leaves it there.
		l.prevAsync = rt.AsyncContext()
	}
	run, was := ctx, rt.HostRuns() // the contexts' methods
	if nested || rt.Draining() {
		l.part, l.own = true, ctx
		run, l.cancel = within(l.prev, ctx)
	}
	rt.SetContext(run)
	r.watchStop()
	rt.HostRan(was)
	if !nested && l.prevAsync.NeedsHostRoot() {
		l.root = rt.NewHostRoot(l.prevAsync)
	}
	return nested, l
}

// within is the context a call given ctx runs under as part of a run under
// outer, which ends when either does, and what lets go of it, if anything:
// where one of the two never ends, it is the other.
func within(outer, ctx context.Context) (run context.Context, cancel func()) {
	switch {
	case outer == nil || outer.Done() == nil:
		return ctx, nil
	case ctx == nil || ctx.Done() == nil:
		return outer, nil
	}
	run, end := context.WithCancel(ctx)
	stop := context.AfterFunc(outer, end)
	return run, func() { stop(); end() }
}

// compile parses and compiles source text.
func (r *Runtime) compile(src, name string) (*bytecodeFunc, error) {
	return r.compileAt(src, name, 0, 0)
}

// compileAt is compile for source placed within a larger file, whose first
// line is lineOffset lines down and columnOffset columns in.
func (r *Runtime) compileAt(src, name string, lineOffset, columnOffset int) (*bytecodeFunc, error) {
	return compileScript(src, name, compileConfig{line: lineOffset, column: columnOffset, own: true, uncalled: r.uncalled}, r.nodeQuirks, r.debug)
}

// compileScript parses and compiles a script as c has it, and as V8 has it
// where it departs from the standard if nodeQuirks is set.
// It depends on no runtime: what it returns any runtime may run, but for
// code compiled for a debugger, which only the runtime it is for may.
func compileScript(src, name string, c compileConfig, nodeQuirks, debug bool) (*bytecodeFunc, error) {
	prog, err := parser.Parse(src, parser.Options{
		Strict: c.strict, NodeQuirks: nodeQuirks,
		FunctionBody: c.functionBody, ParamsEnd: c.paramsEnd,
	})
	if err != nil {
		return nil, newSyntaxError(err, name, c.line, c.column)
	}
	fn, err := compiler.Compile(prog, compiler.Options{
		Source: name, Text: src, NodeQuirks: nodeQuirks, Debug: debug,
		LineOffset: c.line, ColumnOffset: c.column, Own: c.own, HostText: c.own && !c.scriptsText, Uncalled: c.uncalled,
	})
	if err != nil {
		return nil, newSyntaxError(err, name, c.line, c.column)
	}
	return fn, nil
}

// Global returns the global object.
func (r *Runtime) Global() Value {
	if r.closedOrInitErr() != nil {
		return Value{}
	}
	r.rt.BeginUse()
	defer r.rt.EndUse()
	v := wrapValue(r.rt, vmObj(r.rt.Global()))
	r.rt.UseDone()
	return v
}

// Get reads a global by name.
func (r *Runtime) Get(name string) (Value, error) {
	if err := r.closedOrInitErr(); err != nil {
		return Value{}, err
	}
	got, root, how := r.rt.ReadProp(vmObj(r.rt.Global()), nil, name)
	if how == vm.ReadMade {
		return Value{v: got, root: root, rt: r.rt}, nil
	}
	if how == vm.ReadGetter {
		return r.getFound(got)
	}
	return r.getEntered(name)
}

// getFound is Get by an entry where the read has handed on the getter it found
// (vm.Runtime.ReadProp).
func (r *Runtime) getFound(getter vm.Value) (_ Value, err error) {
	rt := r.rt
	var g vm.EntryGuard
	rt.EnterFound(&g, rt.OnUnwound)
	defer g.ExitTo(&err)
	v, err := rt.GetFound(getter, vmObj(rt.Global()))
	if r.closed {
		rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		g.Complete()
		return Value{}, r.wrapError(err)
	}
	g.Complete()
	return wrapValue(rt, v), nil
}

// getEntered is Get by an entry.
func (r *Runtime) getEntered(name string) (_ Value, err error) {
	var g vm.EntryGuard
	ok := r.enterHost(true, &g)
	if !ok {
		return Value{}, r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	rt := r.rt
	v, err := rt.GetProp(vmObj(rt.Global()), rt.Intern(name))
	if r.closed {
		rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		g.Complete()
		return Value{}, r.wrapError(err)
	}
	g.Complete()
	return wrapValue(rt, v), nil
}

// Set defines a global.
//
// The value is converted with the same rules as Encode, so an ordinary Go
// function, map, slice or struct can be handed to script directly.
func (r *Runtime) Set(name string, v any) (err error) {
	if err := r.closedOrInitErr(); err != nil {
		return err
	}
	if val, ok := encodeScalar(v); ok && r.rt.WriteProp(vmObj(r.rt.Global()), name, val, true) {
		return nil
	}
	var g vm.EntryGuard
	ok := r.enterHost(true, &g)
	if !ok {
		return r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	rt := r.rt
	val, err := r.encode(v)
	if err != nil {
		g.Complete()
		return err
	}
	err = rt.DefineProp(rt.Global(), rt.Intern(name), val)
	if r.closed {
		rt.ReleaseClosed()
		g.Complete()
		return ErrClosed
	}
	g.Complete()
	return r.wrapError(err)
}

// DetachArrayBuffer releases an ArrayBuffer's storage, as transferring it to
// another owner does.
//
// Every view over the buffer then throws on access, which is what makes the
// transfer safe: the previous owner cannot keep reading through a view it made
// earlier. A host implementing structured cloning needs exactly this.
func (r *Runtime) DetachArrayBuffer(v Value) (err error) {
	if err := r.closedOrInitErr(); err != nil {
		return err
	}
	var g vm.EntryGuard
	ok := r.enterHost(false, &g)
	if !ok {
		return r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	if err := v.checkIncoming(r.rt); err != nil {
		g.Complete()
		return err
	}
	err = wrapThrown(r.rt, r.rt.DetachArrayBuffer(v.v))
	g.Complete()
	return err
}

// AbstractModuleSource returns %AbstractModuleSource%, the abstract
// constructor that module source objects inherit from. It is not a property
// of the global object, so a host that defines a kind of module with a source
// -- WebAssembly, say -- reaches it here to extend it. JavaScript modules have
// no source: importing one's is a SyntaxError.
func (r *Runtime) AbstractModuleSource() Value {
	if r.closedOrInitErr() != nil {
		return Value{}
	}
	r.rt.BeginUse()
	defer r.rt.EndUse()
	return wrapValue(r.rt, vmObj(r.rt.AbstractModuleSource()))
}

// wrapError converts an engine error into the public form.
func (r *Runtime) wrapError(err error) error {
	if err == nil {
		return nil
	}
	// A cancelled context surfaces as itself so that errors.Is works.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("quickjs: execution interrupted: %w", err)
	}
	return wrapThrown(r.rt, err)
}

// SetClock installs the source of the current time that Date and Date.now read.
//
// A sandboxed runtime should not be able to read the wall clock unless the host
// allows it, and a test should be able to pin time, so the clock is injectable.
// Passing nil restores the process clock.
//
// fn is host code that answers with a time and does nothing else: it must
// never run script or call into the runtime in any other way. The engine calls
// it in the middle of a built-in and promises nothing about script run from it.
func (r *Runtime) SetClock(fn func() time.Time) {
	if r.closedOrInitErr() != nil {
		return
	}
	r.rt.BeginUse()
	defer r.rt.EndUse()
	if fn == nil {
		r.rt.SetClock(nil)
		return
	}
	rt := r.rt
	rt.SetClock(func() time.Time {
		depth := rt.FrameDepth()
		rt.EnterNoGC() // what asked for the time expects no collection
		now := fn()    // noscript: SetClock says that it must run none
		rt.LeaveNoGC()
		hostReturned(rt, depth)
		return now
	})
}

// SetRandomSource installs the source for Math.random across the runtime's
// realms. Each call draws one value as rand.New(src).Float64 would. Passing
// nil restores the default generator.
//
// src is host code that answers with a number and does nothing else: it must
// never run script or call into the runtime in any other way. The engine calls
// it in the middle of a built-in and promises nothing about script run from it.
func (r *Runtime) SetRandomSource(src rand.Source) {
	if r.closedOrInitErr() != nil {
		return
	}
	r.rt.BeginUse()
	defer r.rt.EndUse()
	if src != nil {
		src = &hostSource{src, r.rt}
	}
	r.rt.SetRandomSource(src)
}

// hostSource is a host's random source as the engine draws from it.
type hostSource struct {
	src rand.Source
	rt  *vm.Runtime
}

func (s *hostSource) Uint64() uint64 {
	depth := s.rt.FrameDepth()
	s.rt.EnterNoGC()    // as in SetClock
	n := s.src.Uint64() // noscript: SetRandomSource says that it must run none
	s.rt.LeaveNoGC()
	hostReturned(s.rt, depth)
	return n
}

// SetTimeZone installs the zone that local-time Date methods use. A location
// is taken by its name from the time zone data bundled with Intl, rather
// than from the host's possibly different copy, and one whose name that data
// does not know by its offset. Passing nil restores the host's zone.
func (r *Runtime) SetTimeZone(loc *time.Location) {
	if r.closedOrInitErr() != nil {
		return
	}
	r.rt.BeginUse()
	defer r.rt.EndUse()
	r.rt.SetTimeZone(loc)
}

// SetLocale installs the language a script means when it formats something
// without saying which, as WithLocale does. Passing an empty tag restores the
// language the machine is set to.
func (r *Runtime) SetLocale(tag string) {
	if r.closedOrInitErr() != nil {
		return
	}
	r.rt.BeginUse()
	defer r.rt.EndUse()
	r.rt.SetLocale(tag)
}

// Locale reports the language this runtime formats in when a script does not
// say which.
func (r *Runtime) Locale() string {
	if r.closedOrInitErr() != nil {
		return ""
	}
	return r.rt.Locale()
}

// ModuleLoader resolves a module specifier to its source.
//
// specifier is the text of the import, and referrer is the module or script
// the import is written in, for a static import and an import() alike: the
// name a module was loaded under, the name a script was compiled under
// (EvalFile, Compile), or empty for code that has none (Eval). An import() in
// code an eval or the Function constructor compiled has the referrer of the
// code that called them. The returned name is what the module is cached under,
// so a loader that resolves two specifiers to the same module must return the
// same name for both.
//
// A loader's error is what the import throws, if it is one a Go function
// would throw: what Throw, ThrowError and the like return -- an error with a
// code of node's, say -- or a *Error or *SyntaxError the loader passes on. Any
// other error is a TypeError saying the module cannot be resolved, through
// which errors.Is and errors.As find the loader's error.
//
// A runtime with no loader rejects every import. That is the default, because
// the engine has no filesystem access of its own and should not acquire any
// implicitly.
type ModuleLoader func(specifier, referrer string) (source string, resolved string, err error)

// SetModuleLoader installs the loader used to resolve imports.
func (r *Runtime) SetModuleLoader(fn ModuleLoader) {
	if r.closedOrInitErr() != nil {
		return
	}
	r.rt.BeginUse()
	defer r.rt.EndUse()
	r.rt.SetModuleLoader(vm.ModuleLoader(fn))
	r.installModuleHooks()
}

// ModuleRequest is what an AsyncModuleLoader is asked for.
type ModuleRequest struct {
	// Specifier is the text of the import.
	Specifier string
	// Referrer is the name of the module or script the import is written in,
	// as a ModuleLoader's referrer is: empty for code that has none.
	Referrer string
}

// LoadedModule is what an AsyncModuleLoader answers with.
type LoadedModule struct {
	// Source is the module's source: JavaScript, or the text of a module of
	// a type -- JSON, say -- that the import's attributes asked for. It is
	// ignored for a name a module is defined under already, a synthetic one
	// the loader defined, say.
	Source string
	// Resolved is the name the module is cached under, and what imports in
	// it are resolved against: a loader that resolves two requests to the
	// same module answers with the same name for both.
	Resolved string
}

// AsyncModuleLoader is a ModuleLoader that need not answer before it returns:
// it calls done once -- from any goroutine, then or later -- with the module,
// or an error, and a second call does nothing. Its request and its answer
// are structs, so that what a loader is told and may say can grow without
// changing what it is. It is called on the
// runtime's goroutine, so what it does with the runtime -- define a synthetic
// module, say -- it does before it returns; done must not wait for the
// runtime, which may be waiting for it.
//
// ctx ends when the module is no longer wanted: the runtime has closed,
// another module of the graph failed to load, or the call waiting for the
// graph -- EvalModuleContext, RequireModule -- gave up as its context ended. A
// loader that stops then need not call done; its place under
// WithModuleFetchLimit is given back either way. An import() outlives the
// call that ran it, and so does its fetch: ctx is cut from the runtime's
// lifetime, not from that call's context.
//
// Its error is what a ModuleLoader's is. One made for script -- by Throw,
// ThrowError and the like -- is made on the runtime's goroutine too, before
// the loader returns, and may be handed to done later; a Go error may come
// from anywhere.
type AsyncModuleLoader func(ctx context.Context, req ModuleRequest, done func(LoadedModule, error))

// SetAsyncModuleLoader installs an asynchronous loader, in place of any
// loader. The modules a graph needs are asked for at once -- as many at a
// time as WithModuleFetchLimit allows -- and each one's imports as it
// arrives. An import() fetches without holding up the runtime: the script,
// its jobs and the host's work run on, and the import goes on when the last of
// its graph has arrived. EvalModule and RequireModule return their module,
// and so wait for its graph, running nothing else meanwhile, as they do while
// a ModuleLoader reads; so does linking a graph whose modules have not been
// fetched. A nil loader removes it.
func (r *Runtime) SetAsyncModuleLoader(fn AsyncModuleLoader) {
	if r.closedOrInitErr() != nil {
		return
	}
	r.rt.BeginUse()
	defer r.rt.EndUse()
	var loader vm.AsyncModuleLoader
	if fn != nil {
		loader = func(ctx context.Context, specifier, referrer string, done func(source, resolved string, err error)) {
			fn(ctx, ModuleRequest{Specifier: specifier, Referrer: referrer}, func(m LoadedModule, err error) {
				done(m.Source, m.Resolved, err) // gcroot: it is what the host's loader gave
			})
		}
	}
	r.rt.SetAsyncModuleLoader(loader, r.moduleFetchLimit, r.Context())
	r.installModuleHooks()
}

// installModuleHooks gives the engine what a loader needs of this package:
// the compiler, which lives outside the vm package, and what makes a loader's
// error the exception it stands for.
func (r *Runtime) installModuleHooks() {
	r.rt.SetModuleCompiler(func(specifier, source string) (*vm.Module, error) {
		return r.compileAndRegisterModule(specifier, source)
	})
	rt := r.rt
	rt.SetLoaderErrorHook(func(err error) error {
		// An exception the loader passes on -- from script it ran, or a
		// SyntaxError from source it compiled -- is thrown as it is.
		var jsErr *Error
		var synErr *SyntaxError
		if errors.As(err, &jsErr) || errors.As(err, &synErr) {
			return thrownGoError(rt, err)
		}
		return err
	})
}

// compileAndRegisterModule parses, compiles and registers module source.
func (r *Runtime) compileAndRegisterModule(specifier, source string) (*vm.Module, error) {
	if r.closed {
		// A loader closed the runtime as it was asked for a module.
		return nil, ErrClosed
	}
	prog, err := parser.Parse(source, parser.Options{Module: true, NodeQuirks: r.nodeQuirks})
	if err != nil {
		return nil, newSyntaxError(err, specifier, 0, 0)
	}
	fn, info, err := compiler.CompileModule(prog, compiler.Options{
		Source: specifier, Text: source, NodeQuirks: r.nodeQuirks, Debug: r.debug,
		Own: true, Uncalled: r.uncalled,
	})
	if err != nil {
		return nil, newSyntaxError(err, specifier, 0, 0)
	}
	reqs := make([]vm.ModuleImportRequest, len(info.Imports))
	for i, imp := range info.Imports {
		reqs[i] = vm.ModuleImportRequest{
			Specifier: imp.Specifier,
			Local:     imp.Local,
			Imported:  imp.Imported,
			Namespace: imp.Namespace,
			IsDefault: imp.IsDefault,
		}
	}
	r.rt.BeginUse()
	defer r.rt.EndUse()
	return r.rt.LoadModule(specifier, vm.ModuleShape{
		Body:        fn,
		Init:        info.Init,
		Imports:     reqs,
		Exports:     info.Exports,
		StarExports: info.StarExports,
		Requests:    info.Requests,
	})
}

// EvalModule compiles and runs source as an ECMAScript module.
//
// Imports are resolved through the loader installed with SetModuleLoader; a
// runtime without one rejects any import. The returned value is the module's
// namespace, through which its exports can be read.
//
// specifier names the module, as a loader's resolved name does, and a
// module's name is fixed once the runtime has it, as a module map's entries
// are: imports of it that have been resolved keep it, as the language
// requires. A specifier the runtime has a module under already -- evaluated,
// failed, imported, or set by SetModule -- is an error wrapping
// ErrModuleExists, and source is neither parsed nor compiled, the module the
// name has unchanged. To load changed source, use a new name or a new
// Runtime.
func (r *Runtime) EvalModule(specifier, source string) (Value, error) {
	return r.EvalModuleContext(context.Background(), specifier, source)
}

// EvalModuleContext is EvalModule with cancellation.
//
// A module can loop forever just as a script can, so a host running untrusted
// modules needs the same bound EvalContext gives it.
func (r *Runtime) EvalModuleContext(ctx context.Context, specifier, source string) (Value, error) {
	if err := r.closedOrInitErr(); err != nil {
		return Value{}, err
	}
	return r.guarded(func() (Value, error) { return r.evalModule(ctx, specifier, source) })
}

// evalModule is EvalModuleContext, unguarded.
func (r *Runtime) evalModule(ctx context.Context, specifier, source string) (v Value, err error) {
	var g vm.EntryGuard
	ok := r.enterHost(true, &g)
	if !ok {
		return Value{}, r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	_, ctxL := r.enter(ctx)
	defer ctxL.leave(&err)

	// The compiler callback is needed even without a loader, so that the entry
	// point itself can be compiled.
	r.rt.SetModuleCompiler(func(spec, src string) (*vm.Module, error) {
		return r.compileAndRegisterModule(spec, src)
	})

	// The engine is held here: a loader, or a module, may close the Runtime,
	// which lets go of it.
	rt := r.rt
	if rt.HasModule(specifier) {
		g.Complete()
		return Value{}, fmt.Errorf("%w: %q", ErrModuleExists, specifier)
	}
	mod, err := r.compileAndRegisterModule(specifier, source)
	if err != nil {
		g.Complete()
		return Value{}, err
	}
	err = rt.Link(mod)
	if r.closed {
		// A loader closed the Runtime, which halted the linking.
		rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		g.Complete()
		return Value{}, r.wrapError(err)
	}
	// Evaluation hands back a promise for the graph. The jobs are drained
	// here, which is what makes a module that awaits something already settled
	// finish before this returns; one waiting on the host stays pending, and
	// its failure -- if any -- surfaces as a rejection rather than being lost.
	// A failure while this waits is its error, and so not an unhandled
	// rejection too: the host would hear of it twice.
	rt.SayEntry(&g)
	done, err := rt.EvaluateModule(mod)
	if r.closed {
		// The module closed the Runtime, which stopped it; the stack it ran
		// on is free now.
		rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		g.Complete()
		return Value{}, r.wrapError(err)
	}
	hold := rt.HoldModuleResult(done)
	rt.SayEntry(&g)
	err = rt.DrainJobs()
	hold.Release()
	if r.closed {
		rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		g.Complete()
		return Value{}, r.wrapError(err)
	}
	if err := r.rt.ModuleResult(done); err != nil {
		g.Complete()
		return Value{}, r.wrapError(err)
	}
	ns, err := r.rt.ModuleNamespace(mod)
	if err != nil {
		g.Complete()
		return Value{}, r.wrapError(err)
	}
	g.Complete()
	return wrapValue(r.rt, vmObj(ns)), nil
}

// WithoutCodeGeneration disables eval and the Function constructor.
//
// Neither grants a script any capability it does not already have — code it
// could eval, it could also write inline — but both defeat review of the source
// a host is about to run, which matters when the source is audited before use.
func WithoutCodeGeneration() Option {
	return func(c *config) { c.noCodeGeneration = true }
}

// WithDebugger makes a runtime a debugger can attach to. Everything it
// compiles -- scripts, modules, a Program it runs, the code of an eval or a
// Function call -- is compiled for one: each statement is a place the code
// can stop, at a breakpoint or a step, and records the bindings in scope
// there, which a debugger shows and evaluates code against. A debugger
// statement stops there too, once a debugger is attached. As in V8, the
// bindings in scope where a function stops are its own and those of the
// enclosing functions it uses: one it does not use is not available there.
//
// It is for development. The runtime runs its code in the interpreter, and
// a statement costs a test even with no debugger attached; and a debugger can
// read and change anything the code can. A runtime made without it compiles
// none of this, and pays nothing for it.
func WithDebugger() Option {
	return func(c *config) { c.debug = true }
}

// installCodeGeneration gives the runtime eval and the Function constructor.
//
// They live here rather than in the vm package because they need the parser and
// compiler, which that package deliberately does not import.
func (r *Runtime) installCodeGeneration() {
	r.rt.SetEvaluator(r.compileEval)
}

// compileEval compiles the code of an eval or a Function call, or code a
// debugger evaluates in a frame.
func (r *Runtime) compileEval(source string, req vm.EvalRequest) (*bytecode.Function, error) {
	popts := parser.Options{NodeQuirks: r.nodeQuirks, Eval: true, ParamsEnd: req.ParamsEnd}
	copts := compiler.Options{
		Source: "<eval>", Text: source, NodeQuirks: r.nodeQuirks, Debug: r.debug,
		// Whatever eval declares on the global object is configurable,
		// unlike what a script declares: the evaluated code could have
		// declared it anywhere, so nothing should be able to rely on it.
		EvalConfigurable: true,
		EvalOwnVarScope:  true,
		Uncalled:         r.uncalled,
	}
	if req.Direct {
		// A direct eval is inside its caller: it inherits the strictness,
		// may use the caller's `super` and `new.target`, and resolves the
		// caller's bindings.
		popts.Strict = req.Scope.Strict
		popts.AllowSuperProp = req.Scope.AllowSuperProp
		popts.AllowSuperCall = req.Scope.AllowSuperCall
		popts.AllowNewTarget = req.Scope.AllowNewTarget
		copts.EvalScope = req.Scope.Bindings
		copts.EvalWithDepth = req.Scope.WithDepth
		copts.PrivateNames = req.Scope.PrivateNames
		for _, pn := range req.Scope.PrivateNames {
			popts.PrivateNames = append(popts.PrivateNames, pn.Name)
		}
		copts.ArgumentNames = req.Scope.ArgumentNames
		copts.InFieldInit = req.Scope.InFieldInit
		copts.AllowSuperProp = req.Scope.AllowSuperProp
		copts.AllowSuperCall = req.Scope.AllowSuperCall
		copts.AllowNewTarget = req.Scope.AllowNewTarget
		copts.SuperInit = req.Scope.SuperInit
		copts.EvalVarScopeIsGlobal = req.Scope.VarScopeIsGlobal
	}
	prog, err := parser.Parse(source, popts)
	if err != nil {
		return nil, newSyntaxError(err, "", 0, 0)
	}
	fn, err := compiler.Compile(prog, copts)
	if err != nil {
		return nil, newSyntaxError(err, "", 0, 0)
	}
	return fn, nil
}
