//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
)

// The package's tests' runtimes panic where a compile crashes (crash.Error,
// jitTestConfig's crashPanics), so that a test fails on a crash a refusal
// would have passed it by. A crash no check has met as the runtime is
// released, or as the test ends, fails the test then (jitCrashesFail).
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.crashPanics = true })
	testRuntimeMade = append(testRuntimeMade, jitCrashesFail)
}

// jitCrashesFail has tb fail, naming the first, on the crashes of r's
// compiles as r releases its JIT, those in the background it lets go
// uninstalled among them (JITCrashesAtEnd), or as tb ends, where r is not
// released. A test that crashes compiles on purpose takes them back once it
// has looked at them (jitCrashesTaken).
func jitCrashesFail(tb testing.TB, r *Runtime) {
	ask := func(r *Runtime) {
		r.jitTest.crashPanics = false // told here, not panicked with
		if n, list := r.JITCrashesAtEnd(); n != 0 {
			tb.Errorf("the JIT's compilers crashed %d times, first the %s compiling %s: %s\n%s", n, list[0].Tier, list[0].Name, list[0].Message, list[0].Stack)
			jitCrashesTaken(r)
		}
	}
	r.test.releasing = ask
	w := weak.Make(r)
	tb.Cleanup(func() {
		if r := w.Value(); r != nil {
			ask(r)
		}
	})
}

// jitCrashesTaken has r forget the crashes it noted, made on purpose.
func jitCrashesTaken(r *Runtime) { r.jit.crashes, r.jit.crashList = 0, nil }

// TestJITNoteCrash: a compile's error that is a crash is counted and
// described, once for its function, tier and message, a refusal's is not; and in a runtime with crashPanics the
// crash panics with the function and the panic's stack.
func TestJITNoteCrash(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.crashPanics = false })
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, "function f(n) { return n + 1 }")); err != nil {
		t.Fatal(err)
	}
	fn := jitGlobalClosureForTest(r, "f").fn
	// A panic of the test's, not a nil dereference: a hardware fault
	// recovered on a small stack corrupts memory on Windows
	// (golang/go#81238).
	crashed := func() (err error) {
		defer func() {
			if v := recover(); v != nil {
				err = crash.Of(v)
			}
		}()
		panic(errors.New("a crash of the compile, a test's"))
	}()
	r.jitNoteCrash("optimizing", fn, errors.New("a refusal"))
	if n, _ := r.JITCrashes(); n != 0 {
		t.Fatalf("a refusal counted as a crash: %d", n)
	}
	if got := r.jitRefusalOf(fn, crashed); !strings.Contains(got, "a crash of the compile, a test's") {
		t.Errorf("refusal %q", got)
	}
	// Each function's, tier's and message's crash once, counted.
	r.jitRefusalOf(fn, crashed)
	n, list := r.JITCrashes()
	if n != 2 || len(list) != 1 || list[0].Count != 2 || list[0].Name != "f" || list[0].Line != 1 || !strings.Contains(list[0].Stack, "TestJITNoteCrash") {
		t.Fatalf("crashes %d, %+v", n, list)
	}
	r.jitTest.crashPanics = true
	defer func() {
		v := recover()
		if s, ok := v.(string); !ok || !strings.Contains(s, "crashed compiling f") || !strings.Contains(s, "TestJITNoteCrash") {
			t.Errorf("panicked with %v", v)
		}
	}()
	defer jitCrashesTaken(r)
	r.jitNoteCrash("optimizing", fn, crashed)
	t.Error("a crash did not panic")
}

// jitSiteCrashForTest runs run in a runtime made by mk with the SSA's
// build or optimization crashing at site (jitTestConfig's ssaCrash), once
// as outside a test and once as in one: outside, the crash counted, of
// fn's compile, its message the crash's, and the run's answer the
// interpreter's, the function refused; in a test's runtime
// (crashPanics), the run panicking with it.
func jitSiteCrashForTest(t *testing.T, site int, optimize bool, fn string, mk func(t *testing.T) *Runtime, run func(t *testing.T, r *Runtime)) {
	t.Helper()
	for _, panics := range []bool{false, true} {
		t.Run(map[bool]string{false: "refused", true: "panicked"}[panics], func(t *testing.T) {
			crashed := 0
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.crashPanics = panics
				jc.ssaCrash = func(s int, opt bool) bool {
					if s == site && opt == optimize {
						crashed++
						return true
					}
					return false
				}
			})
			r := mk(t)
			defer jitCrashesTaken(r)
			if panics {
				defer func() {
					v := recover()
					if s, ok := v.(string); !ok || !strings.Contains(s, "crashed compiling "+fn) || !strings.Contains(s, "a test's") {
						t.Errorf("panicked with %v, want the crash of %s's compile", v, fn)
					}
				}()
				run(t, r)
				t.Fatalf("no panic: %d crashes at the site", crashed)
			}
			run(t, r)
			n, list := r.JITCrashes()
			if crashed == 0 || n != crashed || len(list) == 0 || list[0].Name != fn || !strings.Contains(list[0].Message, "a test's") {
				t.Fatalf("%d crashes at the site, %d counted, %+v", crashed, n, list)
			}
		})
	}
}

// A compile on the spot whose SSA's build or optimization crashes is a
// crash (jitSSABuild, jitSSAOptimize): counted and the function refused,
// or panicked with in a test's runtime -- not the end of the host's call
// it had been.
func TestJITCrashOnTheSpot(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, optimize := range []bool{false, true} {
		t.Run(map[bool]string{false: "build", true: "optimize"}[optimize], func(t *testing.T) {
			t.Parallel()
			jitSiteCrashForTest(t, jitSiteSpot, optimize, "sum", func(t *testing.T) *Runtime {
				r := jitRuntimeForTest(t, Config{JIT: true})
				if _, err := r.Run(compileForTest(t, `function sum(n){let s=0;for(let i=0;i<n;i++)s+=i;return s}`)); err != nil {
					t.Fatal(err)
				}
				return r
			}, func(t *testing.T, r *Runtime) {
				jitCallForTest(t, r, `var t = 0; for (var k = 0; k < 400; k++) t += sum(10); t`, 400*45)
			})
		})
	}
}

// A function built again with no more keep cells than the context has
// (mir.ErrKeeps, jitRegBuild) whose build again crashes is a crash: its
// first build's refusal past the context's cells, its second's crash.
func TestJITCrashBuildingAgain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var b strings.Builder
	b.WriteString("function g(x){return x+1}\nfunction f(){var c=g(0);\n")
	for i := range abi.MaxKeeps + 20 {
		fmt.Fprintf(&b, "let a%d=[%d];\n", i, i)
	}
	b.WriteString("c=g(c)")
	for i := range abi.MaxKeeps + 20 {
		fmt.Fprintf(&b, "+a%d[0]", i)
	}
	b.WriteString(";return c}\n")
	src := b.String()
	want := newTestRuntime(t, Config{})
	wv, err := want.Run(compileForTest(t, src+"var t=0;for(var k=0;k<12;k++)t+=f();t"))
	want.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, optimize := range []bool{false, true} {
		t.Run(map[bool]string{false: "build", true: "optimize"}[optimize], func(t *testing.T) {
			t.Parallel()
			jitSiteCrashForTest(t, jitSiteKeeps, optimize, "f", func(t *testing.T) *Runtime {
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				return r
			}, func(t *testing.T, r *Runtime) {
				jitCallForTest(t, r, "var t=0;for(var k=0;k<12;k++)t+=f();t", wv.Number())
			})
		})
	}
}

// A compile in the background that missed its snapshot, built anew on the
// runtime's goroutine at its install, whose build or optimization there
// crashes is a crash.
func TestJITCrashSnapshotMissBuilt(t *testing.T) {
	// Serial: the process's compile workers, which the job is handed to,
	// as TestJITBackgroundSnapshotMiss's.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, optimize := range []bool{false, true} {
		t.Run(map[bool]string{false: "build", true: "optimize"}[optimize], func(t *testing.T) {
			jitSiteCrashForTest(t, jitSiteMiss, optimize, "sum", func(t *testing.T) *Runtime {
				return jitBackgroundForTest(t, 0)
			}, func(t *testing.T, r *Runtime) {
				cl := jitGlobalClosureForTest(r, "sum")
				stress := r.jitStress
				r.jitBackground, r.jitStress = jitOnSpot, jitStressConfig{}
				// Compiled on the spot first, its site not crashing.
				site := r.jitTest.ssaCrash
				r.jitTest.ssaCrash = nil
				for range 2 {
					jitCallForTest(t, r, `sum(10)`, 45)
				}
				r.jitTest.ssaCrash = site
				r.jitBackground, r.jitStress = jitInWorkers, stress
				j := jitRegJobForTest(t, r, cl)
				// Every build asks it: missed, built on the runtime's goroutine.
				j.snap.s.a.KeepLimit = jitSnapTable[jitSnapAnsKeepLimit]{}
				r.jitRegSubmit(j)
				jitCallForTest(t, r, `sum(100)`, 4950)
			})
		})
	}
}

// A compile that crashes in the background is a crash of its runtime's
// wherever it ends: installed, its refusal notes it
// (TestJITBackgroundWorkerPanic); thrown away at its install, for the
// function's loop or for the function deoptimized since, the install does;
// and not installed as the runtime closes, JITCrashesAtEnd does, which
// waits for a worker still at it. Each had gone unseen but the first.
func TestJITCrashInBackgroundNoted(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	noted := func(t *testing.T, r *Runtime, n int, list []JITCrash, tier, name string) {
		t.Helper()
		r.jit.abandonJobs()
		jitCrashesTaken(r)
		if n != 1 || len(list) != 1 || list[0].Tier != tier || list[0].Name != name || !strings.Contains(list[0].Message, "a test's") {
			t.Fatalf("%d crashes, %+v; want one of the %s tier's, of %q", n, list, tier, name)
		}
	}
	// A crash as outside a test, counted rather than panicked with.
	background := func(t *testing.T, checks uint16) (*Runtime, *jitRegJob) {
		jitTestSwitch(t, func(jc *jitTestConfig) { jc.crashPanics = false })
		r := jitBackgroundForTest(t, checks)
		return r, jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "sum"))
	}
	for _, loop := range []bool{false, true} {
		t.Run(map[bool]string{false: "thrown away/function", true: "thrown away/loop"}[loop], func(t *testing.T) {
			t.Parallel()
			r, j := background(t, 1)
			j.replayHook = func(*jitRegJob) { panic("a crash of a worker's compile, a test's") }
			if loop {
				// For a loop of a function that has no code of its own.
				j.osrAt = 1
			}
			r.jitRegSubmit(j)
			if !loop {
				j.e.life.deopts++
			}
			jitCallForTest(t, r, `sum(10)`, 45)
			if r.jit.bgDiscarded != 1 {
				t.Fatalf("%d compiles thrown away, want 1", r.jit.bgDiscarded)
			}
			n, list := r.JITCrashes()
			noted(t, r, n, list, "optimizing", "sum")
		})
	}
	t.Run("not installed", func(t *testing.T) {
		t.Parallel()
		r, j := background(t, 100)
		begun, goOn := make(chan struct{}), make(chan struct{})
		j.replayHook = func(*jitRegJob) {
			close(begun)
			<-goOn
			panic("a crash of a worker's compile, a test's")
		}
		r.jitRegSubmit(j)
		<-begun
		if n, _ := r.JITCrashes(); n != 0 {
			t.Fatalf("%d crashes before one", n)
		}
		close(goOn)
		n, list := r.JITCrashesAtEnd()
		noted(t, r, n, list, "optimizing", "sum")
	})
	t.Run("baseline not installed", func(t *testing.T) {
		t.Parallel()
		r, _ := background(t, 100)
		j := &blJob{crashed: []error{crash.Of("a crash of a batch's compile, a test's")}, done: make(chan struct{})}
		j.state.Store(blJobDone)
		close(j.done)
		r.jit.blJobs = append(r.jit.blJobs, j)
		n, list := r.JITCrashesAtEnd()
		noted(t, r, n, list, "baseline", "")
	})
}

// errorsForTest is a test whose errors are kept, not its failure.
type errorsForTest struct {
	testing.TB
	errs []string
}

func (e *errorsForTest) Errorf(format string, args ...any) {
	e.errs = append(e.errs, fmt.Sprintf(format, args...))
}

// A runtime released before a compile's install fails its test where the
// worker crashed, the function named (jitCrashesFail). Outside a test the
// release waits for no worker, which gives back what it holds itself.
func TestJITReleasedWhileCompiling(t *testing.T) {
	t.Parallel()
	for _, asked := range []bool{true, false} {
		r := jitBackgroundForTest(t, 100)
		e := &errorsForTest{TB: t}
		jitCrashesFail(e, r)
		j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "sum"))
		begun, goOn := make(chan struct{}), make(chan struct{})
		j.replayHook = func(*jitRegJob) { close(begun); <-goOn; panic("a test's") }
		r.jitRegSubmit(j)
		<-begun
		if asked {
			close(goOn)
		} else {
			r.test.releasing = nil
		}
		r.ReleaseClosed()
		if !asked {
			close(goOn)
		}
		<-j.done
		if asked != (len(e.errs) == 1 && strings.Contains(e.errs[0], "optimizing compiling sum: a test's")) || asked != (j.state.Load() == jitJobDone) || j.w != nil {
			t.Fatalf("asked %v: errors %q, state %d, workspace held %v", asked, e.errs, j.state.Load(), j.w != nil)
		}
	}
}
