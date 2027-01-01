//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

// belowRuns are the ways into optimized code that calls the host's function look:
// each is run once warm, runs calls of look a run, and counts
// entries of its own kind; with no src Go calls f.
var belowRuns = []struct {
	name, setup, src string
	refused          string // a function kept from the optimizing tier, whose calls are the handlers'
	entries          func(r *Runtime) uint64
}{
	{"by Go", `function f(n) { let s = 0; for (let i = 1; i <= n * 200; i++) { s += i & 1; if (i % 200 === 0) s += look(i) } return s }`, "", "",
		func(r *Runtime) uint64 { return r.jit.goEntries[jitFromEnter] }},
	{"in its loop", `var g`, `(function () { let s = 0; for (let i = 1; i <= 4000; i++) { s += i & 1; if (i % 200 === 0) s += look(i) } return s })()`, "",
		func(r *Runtime) uint64 { return r.jit.goEntries[jitFromLoop] }},
	{"by the handlers", `function f(n) { let s = 0; for (let i = 0; i < 200; i++) s += i & n; return s + look(n) }
		function caller() { let s = 0; for (let i = 0; i < 20; i++) s += f(i); return s }`, `caller()`, "caller",
		func(r *Runtime) uint64 { return r.jit.bridgeIns }},
	{"by optimized code", `function g(n) { let s = 0; for (let i = 0; i < 200; i++) s += i & n; return s + look(n) }
		function f(n) { let s = 0; for (let i = 0; i < n; i++) s += g(i); return s }
		function caller() { return f(20) }`, `caller()`, "caller",
		func(r *Runtime) uint64 { return r.jit.bridgeIns }},
}

const warmRuns = 100

// belowRun is a run of way i of belowRuns. r runs under no stress of the JIT's: what one
// makes leave the code is run on by the interpreter, whose calls of look are others, and
// a loop's code that is left so often is not entered again.
func belowRun(t *testing.T, r *Runtime, i int) func() error {
	t.Helper()
	c := &belowRuns[i]
	if _, err := r.Run(compileForTest(t, c.setup)); err != nil {
		t.Fatal(err)
	}
	if c.refused != "" {
		jitClosureOfForTest(t, r, c.refused).closureCode.jitRegRefused = true
	}
	if c.src == "" {
		f, err := r.Run(compileForTest(t, "f"))
		if err != nil {
			t.Fatal(err)
		}
		return func() error {
			return runOpen(r, func() (Value, error) { return r.Call(f, Undefined, []Value{Int(20)}) })
		}
	}
	run := compileForTest(t, c.src)
	return func() error { return runOpen(r, func() (Value, error) { return r.Run(run) }) }
}

// runOpen is an entry of the host's that says that it holds nothing.
func runOpen(r *Runtime, run func() (Value, error)) error {
	var g EntryGuard
	r.EnterGuard(true, &g, r.OnUnwound)
	defer g.Exit()
	r.SayEntry(&g)
	_, err := run()
	g.Complete()
	return err
}

// Compiled code may have a reference in a register or in a slot of its frame alone,
// so that the host's function it calls finds the levels below closed, whoever entered
// it: a context is taken from the entry to the end, and none once all has ended.
func TestHostUnderCompiledCodeIsHeld(t *testing.T) {
	t.Parallel()
	for i, c := range belowRuns {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			r.jitStress = jitStressConfig{} // as belowRun says
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			looks, open, free := 0, 0, 0
			r.DefineValue(r.Global(), "look", r.NewHostFunction("look", 1, func(r *Runtime, _ Value, args []Value, o bool) (Value, error) {
				looks++
				if o {
					open++
				}
				if r.jit.ctxTop == 0 {
					free++
				}
				return args[0], nil
			}))
			run := belowRun(t, r, i)
			for n := range warmRuns + 6 {
				was, warm := c.entries(r), n >= warmRuns
				if warm {
					looks, open, free = 0, 0, 0
				}
				if err := run(); err != nil {
					t.Fatal(err)
				}
				if r.jit.ctxTop != 0 || r.below != belowHolds {
					t.Fatalf("run %d leaves %d contexts, below %d", n, r.jit.ctxTop, r.below)
				}
				if warm && (looks != 20 || open != 0 || free != 0 || c.entries(r) == was) {
					t.Fatalf("run %d: %d calls of the host's, %d of them open and %d with no context taken; %d entries", n, looks, open, free, c.entries(r)-was)
				}
			}
		})
	}
}

// What leaves compiled code without a return leaves nothing of it that would close the
// levels for good: the script goes on, and is found open, or the runtime runs no more.
func TestCompiledCodeLeftHoldsNoMore(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	for i, c := range belowRuns {
		for name, leave := range map[string]func(r *Runtime) error{
			"throw":  func(*Runtime) error { return boom },
			"stop":   func(r *Runtime) error { return r.stop(context.Canceled) },
			"panic":  func(*Runtime) error { panic(boom) },
			"Goexit": func(*Runtime) error { runtime.Goexit(); return nil },
		} {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				r.jitStress = jitStressConfig{} // as belowRun says
				defer r.Close()
				r.SetJITWarmUp(1, 1)
				leaves, open, took := false, false, false
				r.DefineValue(r.Global(), "look", r.NewHostFunction("look", 1, func(r *Runtime, _ Value, args []Value, o bool) (Value, error) {
					if open = o; leaves {
						took = r.jit.ctxTop != 0
						return args[0], leave(r)
					}
					return args[0], nil
				}))
				run := belowRun(t, r, i)
				for range warmRuns {
					if err := run(); err != nil {
						t.Fatal(err)
					}
				}
				leaves = true
				ended := make(chan bool)
				go func() {
					defer close(ended)
					defer func() { recover() }()
					run()
				}()
				<-ended
				leaves = false
				if !took {
					t.Fatal("the code was not optimized")
				}
				if r.below != belowHolds {
					t.Errorf("below is %d", r.below)
				}
				if name == "panic" || name == "Goexit" {
					if err := run(); err == nil {
						t.Error("the runtime runs on")
					}
					return
				}
				if r.jit.ctxTop != 0 {
					t.Errorf("%d contexts are taken", r.jit.ctxTop)
				}
				r.ClearStop()
				after := compileForTest(t, "look(1)")
				if err := runOpen(r, func() (Value, error) { return r.Run(after) }); err != nil || !open {
					t.Errorf("a call of the host's by the script after it: open %v, %v", open, err)
				}
			})
		}
	}
}
