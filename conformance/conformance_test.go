package conformance_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/conformance"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/memstat"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// The test262 conformance run.
//
// The suite is large -- tens of thousands of files, most of which run twice --
// so it is not part of the ordinary `go test ./...`. Point it at a checkout:
//
//	TEST262_DIR=/path/to/test262 go test ./conformance -run TestConformance
//
// Without a checkout the run is skipped, but fails where a -conformance flag
// asks for one: go test says "ok" of a skipped test, as of one that passed. A
// script that wants the suite run and has no other flag gives
// -conformance.required.
//
// Add -v to see the first failures in each area, and -conformance.report to
// write the full list of failing paths for triage.
// Unsupported feature tags can be exercised during implementation with, for
// example, -conformance.force-feature=Temporal.

var (
	jitFlag    = flag.Bool("conformance.jit", false, "enable the optional JIT (WithJIT)")
	jitBgFlag  = flag.Bool("conformance.jitbackground", false, "with -conformance.jit, compile in the background (WithJITBackground(true)) rather than on the spot")
	noBlFlag   = flag.Bool("conformance.nobaseline", false, "with -conformance.jit, the optimizing tier alone, the baseline tier off (WithJITBaseline(false))")
	blFlag     = flag.Bool("conformance.baseline", false, "with -conformance.jit, give every function baseline code at its first run, the optimizing tier off (each runtime's SetJITBaselineFirst)")
	quirksFlag = flag.Bool("conformance.nodequirks", false, "make every runtime WithNodeQuirks, which fails the tests where V8 departs from the standard: with -conformance.compare, those are the interpreter's and the JIT's alike")
	compareTo  = flag.Bool("conformance.compare", false, "with -conformance.jit or -conformance.uncalled, run each test in the interpreter too, its functions as usual, and fail where the two outcomes differ; a test both fail alike is no error under -conformance.nodequirks")
	uncalled   = flag.String("conformance.uncalled", "", "reparse: every function lets go of its AST as soon as it is compiled, its first call parsing its text again; freeze: it is frozen too, but for evaluated code's. Both are what a function first called late in a program meets, which no test's is")
	reportPath = flag.String("conformance.report", "",
		"write the list of failing tests to this file")
	subdirFlag = flag.String("conformance.dir", "",
		"restrict the run to a comma-separated list of directories under test/")
	maxFailures = flag.Int("conformance.max-failures", 40,
		"how many failures to print before summarizing")
	workers = flag.Int("conformance.workers", 0,
		"how many tests to run at once; zero means one per core")
	allocReport = flag.Int64("conformance.alloc-report", 0,
		"log any test allocating more than this many bytes; implies one worker")
	forceFeatures = flag.String("conformance.force-feature", "",
		"run unsupported feature tags listed as comma-separated names")
	// The timeout is there to catch a test that hangs, not to hold one to a
	// speed. A few are genuine brute forces -- decodeURI walks every four-byte
	// UTF-8 sequence, better than a million of them -- and take seconds on
	// their own, so a limit close to that turns a busy machine into failures
	// that move from run to run.
	testTimeout = flag.Duration("conformance.timeout", 30*time.Second,
		"how long any one test may run before being counted as a timeout")
	// Code compiled for a debugger has an instruction at each statement
	// that no other code has, which must change nothing it does.
	debugger = flag.Bool("conformance.debugger", false,
		"run every test in a runtime made WithDebugger, its code compiled for a debugger")
)

// Any -conformance flag has a run without a checkout fail (openSuite), which is
// all this one does.
var _ = flag.Bool("conformance.required", false, "fail, rather than skip, where there is no test262 checkout")

// result is the outcome of one test.
type result uint8

const (
	resultPass result = iota
	resultFail
	resultSkip
)

// unsupportedFeatures lists the test262 feature tags for things this engine
// does not implement. A test tagged with one is skipped rather than counted as
// a failure.
var unsupportedFeatures = map[string]string{
	"decorators": "decorators are not implemented",
}

// A newly named difference permits a failure while documenting why; an
// unlisted failure and a stale entry both break the build.
var knownDifferences = map[string]string{}

// openSuite opens the checkout TEST262_DIR names. Without one it skips the
// test, which go test ./... runs too, or fails it where a -conformance flag
// was given: the flag's user means the suite to run.
func openSuite(t *testing.T) *conformance.Suite {
	t.Helper()
	suite, err := conformance.Open("")
	if err != nil {
		t.Fatalf("opening the suite: %v", err)
	}
	if suite == nil {
		var given []string
		flag.Visit(func(f *flag.Flag) {
			if strings.HasPrefix(f.Name, "conformance.") {
				given = append(given, "-"+f.Name)
			}
		})
		if len(given) != 0 {
			t.Fatalf("no test262 checkout found for %s: set TEST262_DIR", strings.Join(given, ", "))
		}
		t.Skip("no test262 checkout found; set TEST262_DIR to run the conformance suite")
	}
	return suite
}

func TestConformance(t *testing.T) {
	// Serial: runs the suite on every CPU itself and reports the process's
	// peak memory and collections (memstat).
	suite := openSuite(t)

	var subdirs []string
	if *subdirFlag != "" {
		subdirs = strings.Split(*subdirFlag, ",")
	} else {
		// The areas this engine targets: the language, the built-ins, the
		// internationalization API, and Annex B's web compatibility. The rest
		// of the suite covers host integration and staged proposals.
		subdirs = []string{"language", "built-ins", "intl402", "annexB"}
	}

	tests, err := suite.Load(subdirs)
	if err != nil {
		t.Fatalf("loading tests: %v", err)
	}
	if len(tests) == 0 {
		t.Fatalf("no test under %s of %s", strings.Join(subdirs, ", "), suite.Root)
	}
	t.Logf("loaded %d test variants from %s", len(tests), suite.Root)
	memstat.StartMarked()
	forcedFeatures := make(map[string]bool)
	for _, feature := range strings.Split(*forceFeatures, ",") {
		if feature = strings.TrimSpace(feature); feature != "" {
			forcedFeatures[feature] = true
		}
	}

	// The tests are independent -- each gets its own Runtime, and a Runtime
	// shares nothing with another -- so they are run on as many goroutines as
	// there are cores. Serially the suite takes over an hour, which is long
	// enough that nobody measures before committing.
	type outcome struct {
		res    result
		reason string
		jit    vm.JITStats
		// interp says how the interpreter's outcome differs, under
		// -conformance.compare.
		interp string
	}
	how, err := flagMode()
	if err != nil {
		t.Fatal(err)
	}
	if *compareTo && how == (mode{}) {
		t.Fatal("-conformance.compare compares another run's outcomes with the interpreter's: give -conformance.jit or -conformance.uncalled too")
	}
	outcomes := make([]outcome, len(tests))
	next := int64(-1)
	n := *workers
	if n <= 0 {
		n = runtime.NumCPU()
	}
	if *allocReport > 0 {
		// Attributing an allocation to a test means nothing else may be
		// running at the time.
		n = 1
	}
	var wg sync.WaitGroup
	for w := 0; w < n; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(atomic.AddInt64(&next, 1))
				if i >= len(tests) {
					return
				}
				if *allocReport > 0 {
					var before, after runtime.MemStats
					// Go's alone: what the log names is a test's use of it; the peak is the process's.
					runtime.ReadMemStats(&before)
					var jitStats vm.JITStats
					res, reason := runOne(suite, tests[i], forcedFeatures, &jitStats)
					runtime.ReadMemStats(&after)
					if d := after.TotalAlloc - before.TotalAlloc; d > uint64(*allocReport) {
						t.Logf("ALLOC %s: %d MB", tests[i].Name(), d/(1<<20))
					}
					outcomes[i] = outcome{res: res, reason: reason, jit: jitStats}
					continue
				}
				var jitStats vm.JITStats
				res, reason := runOne(suite, tests[i], forcedFeatures, &jitStats)
				outcomes[i] = outcome{res: res, reason: reason, jit: jitStats}
				if *compareTo {
					var none vm.JITStats
					ires, ireason := runWith(suite, tests[i], forcedFeatures, &none, mode{})
					outcomes[i].interp = how.differs(res, reason, ires, ireason)
				}
			}
		}()
	}
	wg.Wait()

	var (
		pass, fail, skip, differ int
		failures                 []string
		byArea                   = map[string]*areaStats{}
	)

	// The tally is done afterwards and in order, so that the report reads the
	// same however the work was divided.
	for i, tc := range tests {
		res, reason := outcomes[i].res, outcomes[i].reason
		area := areaOf(tc.Path)
		st := byArea[area]
		if st == nil {
			st = &areaStats{}
			byArea[area] = st
		}
		if js := outcomes[i].jit; js.Entries != 0 || js.Baseline != 0 {
			st.native++
			st.jit.Baseline += js.Baseline
			st.jit.Entries += js.Entries
			st.jit.Guards += js.Guards
			st.jit.Interpreted += js.Interpreted
			st.jit.SSAEntries += js.SSAEntries
			st.jit.SSARecords += js.SSARecords
		}
		st.jit.Compiled += outcomes[i].jit.Compiled
		st.jit.Unframed[0] += outcomes[i].jit.Unframed[0]
		st.jit.Unframed[1] += outcomes[i].jit.Unframed[1]

		if d := outcomes[i].interp; d != "" {
			differ++
			t.Errorf("DIFFERS %s: %s", tc.Name(), d)
		}
		switch res {
		case resultSkip:
			skip++
			st.skip++
		default:
			fail++
			st.fail++
			failures = append(failures, tc.Name()+": "+reason)
			if len(failures) <= *maxFailures {
				t.Logf("FAIL %s: %s", tc.Name(), reason)
			}
			// A failure that is not one of the named differences is a
			// regression, and is reported as one.
			_, known := knownDifferences[tc.Path]
			if !known && !(*compareTo && *quirksFlag) {
				t.Errorf("FAIL %s: %s", tc.Name(), reason)
			}
		case resultPass:
			pass++
			st.pass++
			// A difference that is no longer one is worth knowing about too,
			// since the list is meant to say where the engine stands.
			if why, known := knownDifferences[tc.Path]; known {
				t.Errorf("%s passes now: take it off the list (%s)", tc.Name(), why)
			}
		}
	}

	total := pass + fail
	rate := 0.0
	if total > 0 {
		rate = 100 * float64(pass) / float64(total)
	}
	t.Logf("test262: %d passed, %d failed, %d skipped (%.2f%% of executed)",
		pass, fail, skip, rate)
	if *compareTo {
		t.Logf("the interpreter against %s: %d of %d outcomes differ", how, differ, len(tests))
		if fail*100 > total {
			// V8 departs from the standard in far fewer.
			t.Errorf("%d of %d tests fail in both", fail, total)
		}
	}
	// The memory the run took: the most the process had resident, and the
	// collector's work over it (memstat), which a change that keeps memory
	// longer moves however the tests come out.
	runtime.GC()
	t.Logf("memory: peak RSS %.1f MB; gc: %v", float64(memstat.PeakRSS())/(1<<20), memstat.ReadGC())

	// A per-area breakdown makes it obvious where the remaining work is.
	areas := make([]string, 0, len(byArea))
	for a := range byArea {
		areas = append(areas, a)
	}
	sort.Slice(areas, func(i, j int) bool {
		return byArea[areas[i]].fail > byArea[areas[j]].fail
	})
	t.Log("failures by area:")
	for _, a := range areas {
		st := byArea[a]
		if st.fail == 0 {
			continue
		}
		t.Logf("  %-44s %5d failed / %5d run", a, st.fail, st.pass+st.fail)
	}

	if *jitFlag {
		reportJIT(t, byArea)
	}

	if *reportPath != "" {
		sort.Strings(failures)
		if err := os.WriteFile(*reportPath, []byte(strings.Join(failures, "\n")+"\n"), 0o644); err != nil {
			t.Errorf("writing the report: %v", err)
		}
		t.Logf("wrote %d failures to %s", len(failures), *reportPath)
	}
}

type areaStats struct {
	pass, fail, skip int
	// native counts the tests that ran native code, and jit sums their
	// counters, under -conformance.jit.
	native int
	jit    vm.JITStats
}

// reportJIT logs, per area, how many tests ran native code. A pass under
// -conformance.jit means little for native code that never ran, so the
// coverage is reported with it, and a build with a native tier that runs no
// test natively -- the JIT silently falling back -- fails. QJS_JIT_STRESS (see
// internal/vm) compiles on the first call and drives exits and fallbacks.
func reportJIT(t *testing.T, byArea map[string]*areaStats) {
	areas := make([]string, 0, len(byArea))
	var native, compiled, entries, guards, interpreted, records, baseline uint64
	var unframed [2]uint64
	for a, st := range byArea {
		areas = append(areas, a)
		native += uint64(st.native)
		compiled += st.jit.Compiled
		entries += st.jit.Entries
		guards += st.jit.Guards
		interpreted += st.jit.Interpreted
		records += st.jit.SSARecords
		baseline += st.jit.Baseline
		unframed[0] += st.jit.Unframed[0]
		unframed[1] += st.jit.Unframed[1]
	}
	sort.Strings(areas)
	t.Logf("native code ran in %d tests: %d programs compiled, %d entries, %d guard failures, %d finished in the interpreter, %d slots left to Go at exits",
		native, compiled, entries, guards, interpreted, records)
	t.Logf("%d comparisons and operators left to Go found no frame, %d of them past an operand's method", unframed[0]+unframed[1], unframed[1])
	if *blFlag {
		t.Logf("baseline code made for %d templates", baseline)
	}
	for _, a := range areas {
		if st := byArea[a]; st.native != 0 {
			t.Logf("  %-44s %5d of %5d tests native, %d entries", a, st.native, st.pass+st.fail, st.jit.Entries)
		}
	}
	if *blFlag && jit.Supported() && baseline == 0 {
		t.Errorf("-conformance.baseline: no template was given baseline code")
	}
	if report, ok := vm.JITBreakReport(); report != "" {
		t.Log(report)
		if !ok {
			t.Errorf("QJS_JIT_STRESS's break=N broke no code, or its checks found a fault")
		}
	}
	if jit.Supported() && native == 0 {
		t.Errorf("-conformance.jit: no test ran native code; the JIT fell back everywhere")
	}
}

// jitCrashOutcome is the outcome res, reason of a test run in rt, or a
// failure naming the first crash of a compiler of the JIT's where rt
// noted one (vm.Runtime's JITCrashesAtEnd): a compile a panic ended in is a
// refusal outside package vm's tests, which a test that passed had passed
// by, under -conformance.jit unseen. A runtime an internal error closed has
// no VM any longer: a failure, whatever error the test expects.
func jitCrashOutcome(rt *quickjs.Runtime, res result, reason string) (result, string) {
	r := hostaccess.VM(rt)
	if r == nil {
		return resultFail, strings.TrimSpace("the runtime closed itself: " + reason)
	}
	if n, list := r.JITCrashesAtEnd(); n != 0 {
		return resultFail, hostaccess.JITCrashesError(n, list)
	}
	return res, reason
}

// areaOf groups a test path into a reportable area, which is the first two
// path segments.
func areaOf(path string) string {
	parts := strings.Split(path, "/")
	if len(parts) > 2 {
		return strings.Join(parts[:2], "/")
	}
	return parts[0]
}

// mode is what sets a run of a test apart from the interpreter's ordinary
// one.
type mode struct {
	jit      bool
	uncalled regcomp.Uncalled
}

// flagMode is the mode -conformance.jit and -conformance.uncalled ask for.
func flagMode() (mode, error) {
	m := mode{jit: *jitFlag}
	switch *uncalled {
	case "":
	case "reparse":
		m.uncalled = regcomp.UncalledReparse
	case "freeze":
		m.uncalled = regcomp.UncalledFreeze
	default:
		return m, fmt.Errorf("-conformance.uncalled=%s: want reparse or freeze", *uncalled)
	}
	if m.uncalled != regcomp.UncalledAge && *debugger {
		return m, errors.New("-conformance.uncalled: a debugger's code keeps its ASTs")
	}
	return m, nil
}

// String names the mode as a report's sentence has it.
func (m mode) String() string {
	var s []string
	if m.jit {
		s = append(s, "the JIT")
	}
	switch m.uncalled {
	case regcomp.UncalledReparse:
		s = append(s, "every function parsed again")
	case regcomp.UncalledFreeze:
		s = append(s, "every function frozen")
	}
	return strings.Join(s, " and ")
}

// differs says how a test's outcome in mode m differs from the
// interpreter's, or nothing.
func (m mode) differs(res result, reason string, ires result, ireason string) string {
	if res == ires && reason == ireason {
		return ""
	}
	say := func(res result, reason string) string {
		if res == resultPass {
			return "passes"
		}
		return "fails or is skipped: " + reason
	}
	return "with " + m.String() + " it " + say(res, reason) + "; in the interpreter it " + say(ires, ireason)
}

// runOne executes a single test in the mode the flags ask for, and classifies
// the outcome. It sets *jitStats to what the JIT did in the test.
func runOne(suite *conformance.Suite, tc *conformance.Test,
	forcedFeatures map[string]bool, jitStats *vm.JITStats) (result, string) {
	how, err := flagMode()
	if err != nil {
		return resultFail, err.Error()
	}
	return runWith(suite, tc, forcedFeatures, jitStats, how)
}

// runWith is runOne in mode how.
func runWith(suite *conformance.Suite, tc *conformance.Test, forcedFeatures map[string]bool,
	jitStats *vm.JITStats, how mode) (res result, reason string) {
	for _, f := range tc.Meta.Features {
		if reason, unsupported := unsupportedFeatures[f]; unsupported &&
			reason != "" && !forcedFeatures[f] {
			return resultSkip, reason
		}
	}
	prelude, err := suite.Prelude(tc)
	if err != nil {
		return resultSkip, err.Error()
	}

	// The stack is sized to what 400 frames can actually reach rather than to
	// the default, because the runner has one Runtime per core in flight and
	// allocates a fresh one per test: the default six megabytes of slots is
	// more than the depth limit permits anyone to use, and churning it eighty
	// thousand times over is what it takes to run the machine out of memory.
	//
	// The language is pinned as well. A program that does not say which
	// language it means is answered with the one the machine is set to, and a
	// suite whose answers depend on whose machine is running it is no test at
	// all.
	newRuntime := func() *quickjs.Runtime {
		opts := []quickjs.Option{
			quickjs.WithMaxCallDepth(400),
			quickjs.WithStackSize(64 * 1024),
			quickjs.WithLocale("en-US"),
		}
		if *debugger {
			opts = append(opts, quickjs.WithDebugger())
		}
		if *quirksFlag {
			opts = append(opts, quickjs.WithNodeQuirks())
		}
		if how.jit {
			opts = append(opts, quickjs.WithJIT())
			// On the spot unless told otherwise, as before.
			opts = append(opts, quickjs.WithJITBackground(*jitBgFlag))
			if *noBlFlag {
				opts = append(opts, quickjs.WithJITBaseline(false))
			}
		}
		rt := quickjs.New(opts...)
		if *blFlag && how.jit {
			// Every template's code the baseline tier's from its first
			// run, before the runtime runs any code.
			hostaccess.VM(rt).SetJITBaselineFirst(true)
		}
		hostaccess.SetUncalled(rt, how.uncalled)
		return rt
	}
	rt := newRuntime()
	defer rt.Close()
	defer func() { res, reason = jitCrashOutcome(rt, res, reason) }()
	if tc.Meta.Flags["CanBlockIsFalse"] {
		rt.SetCanBlock(false)
	}
	defer func() {
		if r := hostaccess.VM(rt); r != nil {
			*jitStats = r.JITStats()
		}
	}()
	// Agents are runtimes of their own, stopped when the test is over.
	agents := newAgentPool(newRuntime)
	defer agents.stop()
	if err := agents.install(rt); err != nil {
		return resultSkip, "could not install $262.agent: " + err.Error()
	}

	// The suite's async tests report completion through print.
	var printed []string
	rt.Set("print", func(s string) { printed = append(printed, s) })

	// $262 is the host object test262 expects. Only the parts this engine can
	// honestly provide are defined.
	rt.Set("detachArrayBuffer", func(rt *quickjs.Runtime, v quickjs.Value) error {
		return rt.DetachArrayBuffer(v)
	})
	rt.Set("evalScript", func(rt *quickjs.Runtime, src string) (quickjs.Value, error) {
		return rt.Eval(src)
	})
	rt.Set("abstractModuleSource", rt.AbstractModuleSource())
	if slices.Contains(tc.Meta.Features, "source-phase-imports-module-source") {
		if err := installModuleSource(rt); err != nil {
			return resultFail, "could not install <module source>: " + err.Error()
		}
	}
	// IsHTMLDDA stands for document.all. The suite's interpreting guide asks
	// that a call with nothing or with "" answer null; any other call answers
	// undefined.
	null, _ := rt.Eval("null")
	undefined, _ := rt.Eval("undefined")
	htmldda, err := rt.NewHTMLDDA(func(args ...quickjs.Value) quickjs.Value {
		if len(args) == 0 || (args[0].IsString() && args[0].String() == "") {
			return null
		}
		return undefined
	})
	if err != nil {
		return resultSkip, "could not make IsHTMLDDA: " + err.Error()
	}
	rt.Set("isHTMLDDA", htmldda)
	// createRealm makes a realm with a $262 of its own. Its functions are
	// made in it, so what they throw is its errors.
	var createRealm func() (quickjs.Value, error)
	createRealm = func() (quickjs.Value, error) {
		re, err := rt.NewRealm()
		if err != nil {
			return quickjs.Value{}, err
		}
		eval := re.Eval
		for _, g := range []struct {
			name string
			v    any
		}{
			{"evalScript", eval},
			{"createRealm", createRealm},
			{"detachArrayBuffer", func(rt *quickjs.Runtime, v quickjs.Value) error { return rt.DetachArrayBuffer(v) }},
		} {
			if err := re.Set(g.name, g.v); err != nil {
				return quickjs.Value{}, err
			}
		}
		return eval(`var $262 = {
			global: globalThis,
			evalScript: evalScript,
			createRealm: createRealm,
			detachArrayBuffer: detachArrayBuffer,
			gc: function () { throw new Error("gc is not supported"); },
		}; $262`)
	}
	rt.Set("createRealm", createRealm)
	// The tests of shared memory wait for agents with timers, which a host
	// with an event loop would have and this one keeps for them: a timer
	// calls back on the runtime's goroutine, when the runner next runs its
	// jobs. Without one, atomicsHelper.js makes its own of promise reactions,
	// which spin through the job queue for as long as the wait lasts.
	waitsOnHost := slices.Contains(tc.Meta.Includes, "atomicsHelper.js")
	if waitsOnHost {
		rt.Set("setTimeout", func(cb quickjs.Value, delay float64) {
			w := rt.StartAsyncWork()
			time.AfterFunc(time.Duration(delay*float64(time.Millisecond)), func() {
				w.Complete(func(err error) {
					if err == nil {
						cb.Call()
					}
				})
			})
		})
	}
	if _, err := rt.Eval(`
		var $262 = {
			global: globalThis,
			detachArrayBuffer: detachArrayBuffer,
			evalScript: evalScript,
			AbstractModuleSource: abstractModuleSource,
			IsHTMLDDA: isHTMLDDA,
			createRealm: createRealm,
			agent: ` + agentMain + `,
			gc: function () { throw new Error("gc is not supported"); },
		};
	`); err != nil {
		return resultSkip, "could not install $262: " + err.Error()
	}

	// Several tests import a fixture file sitting beside them, so the loader
	// resolves relative to the test's own directory.
	dir := path.Dir(tc.Path)
	rt.SetModuleLoader(func(specifier, referrer string) (string, string, error) {
		if specifier == "<module source>" {
			return "", specifier, nil
		}
		base := dir
		if referrer != "" {
			base = path.Dir(referrer)
		}
		resolved := path.Join(base, specifier)
		b, err := os.ReadFile(filepath.Join(suite.Root, "test", filepath.FromSlash(resolved)))
		if err != nil {
			return "", "", err
		}
		return string(b), resolved, nil
	})

	// Some tests loop for a very long time, and a few loop forever. The
	// context bounds every one of them, which is the same mechanism a host
	// would use and exercises it thoroughly as a side effect.
	ctx, cancel := context.WithTimeout(context.Background(), *testTimeout)
	defer cancel()

	// The harness is prepended to the test rather than evaluated separately,
	// which is what test262's own interpreting guide asks for: a harness file
	// declares its helpers with const, and a top-level const belongs to the
	// script it appears in.
	source := prelude + tc.Body()
	if prelude != "" && tc.Strict {
		// The strict directive has to stay at the very top of the combined
		// script for it to be a directive at all.
		source = "\"use strict\";\n" + prelude + tc.Source
	}

	// A module test goes through EvalModule so that import and export are in
	// scope; the harness has already run as a script, and its globals are
	// visible because a module's environment inherits from the global object.
	var runErr error
	if tc.Meta.Flags["module"] {
		// A module cannot have a script prepended to it, so the harness is
		// evaluated on its own; a module's bindings live in an environment
		// that inherits from the global object, so it still sees them.
		if prelude != "" {
			if _, err := rt.EvalContext(ctx, prelude); err != nil {
				return resultFail, "harness failed: " + summarize(err)
			}
		}
		_, runErr = rt.EvalModuleContext(ctx, tc.Path, tc.Body())
	} else {
		_, runErr = rt.EvalContext(ctx, source)
	}
	// An async test that waits on the host goes on running what the host
	// finishes for it -- a timer, a waitAsync another agent settled -- until
	// it says it is done, or its time is up.
	if runErr == nil && waitsOnHost && tc.Meta.Flags["async"] {
	wait:
		for !asyncFinished(printed) {
			select {
			case <-rt.Wake():
				if _, runErr = rt.EvalContext(ctx, "undefined"); runErr != nil {
					break wait
				}
			case <-ctx.Done():
				runErr = ctx.Err()
				break wait
			}
		}
	}
	// An agent that threw fails the test, though the main agent was not
	// waiting on it to find out.
	if err := agents.err(); err != nil {
		return resultFail, summarize(err)
	}
	if runErr != nil && errors.Is(runErr, context.DeadlineExceeded) {
		return resultFail, "timed out"
	}

	if neg := tc.Meta.Negative; neg != nil {
		if runErr == nil {
			return resultFail, fmt.Sprintf("expected a %s %s but the test passed", neg.Phase, neg.Type)
		}
		if !matchesNegative(runErr, neg) {
			return resultFail, fmt.Sprintf("expected %s, got: %s", neg.Type, summarize(runErr))
		}
		return resultPass, ""
	}

	if runErr != nil {
		return resultFail, summarize(runErr)
	}

	// An async test has not passed until it prints the completion marker.
	if tc.Meta.Flags["async"] {
		for _, line := range printed {
			if line == "Test262:AsyncTestComplete" {
				return resultPass, ""
			}
			if strings.HasPrefix(line, "Test262:AsyncTestFailure") {
				return resultFail, line
			}
		}
		return resultFail, "the async test did not complete"
	}
	return resultPass, ""
}

// asyncFinished reports whether an async test has printed that it is done.
func asyncFinished(printed []string) bool {
	for _, line := range printed {
		if line == "Test262:AsyncTestComplete" || strings.HasPrefix(line, "Test262:AsyncTestFailure") {
			return true
		}
	}
	return false
}

// matchesNegative reports whether an error is the failure the test expected.
func matchesNegative(err error, neg *Negative) bool {
	var syntaxErr *quickjs.SyntaxError
	isParseError := errors.As(err, &syntaxErr)

	if neg.Phase == "parse" {
		// A test expecting a parse error has not passed if the engine accepted
		// the source and failed later.
		if !isParseError {
			return false
		}
		return neg.Type == "SyntaxError"
	}
	if neg.Phase == "resolution" {
		// Linking a module graph happens after every module in it has parsed,
		// and what it reports is a thrown error rather than a parse failure --
		// so either shape counts, as long as it is the right kind.
		if isParseError {
			return neg.Type == "SyntaxError"
		}
	}
	if isParseError {
		// Conversely, rejecting at parse time what should have failed at
		// runtime is also wrong.
		return false
	}

	var jsErr *quickjs.Error
	if !errors.As(err, &jsErr) {
		return false
	}
	if name, nerr := jsErr.Value().Get("name"); nerr == nil && !name.IsUndefined() {
		return name.String() == neg.Type
	}
	// The harness's own Test262Error has no name property, so the constructor
	// is what identifies it.
	ctor, nerr := jsErr.Value().Get("constructor")
	if nerr != nil {
		return false
	}
	name, nerr := ctor.Get("name")
	if nerr != nil {
		return false
	}
	return name.String() == neg.Type
}

// Negative is aliased so the helper above reads naturally.
type Negative = conformance.Negative

// summarize shortens an error for a one-line report.
func summarize(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:157] + "..."
	}
	return s
}
