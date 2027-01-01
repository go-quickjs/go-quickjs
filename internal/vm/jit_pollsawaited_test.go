//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// pollsAwaitedSrc is functions whose calls loop: of a function and of a
// generator, once (one, step), or from a loop of their own (many, steps). A
// loop's count is 0 to 1023, or any other for one without an end. begin and
// end are the test's, and waiting says refused's code is asked to be compiled
// again still, for 65,536 turns at the most.
const pollsAwaitedSrc = `
function inner(n) { let s = 0; for (let i = 0; i !== n; i = (i + 1) & 1023) s = (s + i) | 0; return s }
function long(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + i) | 0; return s }
function* gen(n) { for (;;) { let s = 0; for (let i = 0; i !== n; i = (i + 1) & 1023) s = (s + i) | 0; yield s } }
let called = inner, calledLong = long
function one(n) { begin(); const s = called(n); end(); return s }
function oneLong(n) { begin(); const s = calledLong(n); end(); return s }
function refused(n) { begin(); while (waiting()) called(10); end(); const s = calledLong(n); end(); return s }
function step(n, m) { let s = 0, k = 0; const g = gen(n); begin(); for (const v of g) { s ^= v; if (++k === 3) break } return s }
function many(n, m) { let s = 0; for (let k = 0; k !== m; k = (k + 1) & 1023) s ^= called(n); return s }
function steps(n, m) { let s = 0, k = 0; for (const v of gen(n)) { s ^= v; if ((k = (k + 1) & 1023) === m) break } return s }
`

// pollsAwaitedForTest is a runtime with pollsAwaitedSrc's functions, each of
// warm called until it has code, and begin and end as given from then on.
func pollsAwaitedForTest(t *testing.T, clock uint8, warm []string, begin, end func(r *Runtime)) (*Runtime, func(name string, args ...float64) error) {
	t.Helper()
	// Calls are made, not inlined, so that the loops are native callees'.
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(*bytecode.Function) bool { return true }
	})
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitState().enc.EdgeClock = clock
	on, turns := false, 0
	for name, f := range map[string]func(*Runtime){"begin": begin, "end": end} {
		if err := r.SetProp(Obj(r.Global()), r.Intern(name), r.NewFunction(name, 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			if on && f != nil {
				f(r)
			}
			return Undefined, nil
		})); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.SetProp(Obj(r.Global()), r.Intern("waiting"), r.NewFunction("waiting", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		e := jitRegOfForTest(r, jitGlobalClosureForTest(r, "refused"))
		turns++
		return Bool(on && e.life.reopt && turns < 1<<16), nil
	})); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, pollsAwaitedSrc)); err != nil {
		t.Fatal(err)
	}
	call := func(name string, args ...float64) error {
		vs := make([]Value, len(args))
		for i, a := range args {
			vs[i] = Float(a)
		}
		_, err := r.Call(Obj(jitGlobalForTest(r, name)), Undefined, vs)
		return err
	}
	for _, name := range warm {
		for range 40 {
			if err := call(name, 1000, 20); err != nil {
				t.Fatal(err)
			}
		}
		if !jitHasCodeOfForTest(r, jitGlobalClosureForTest(r, name)) {
			t.Fatalf("%s has no code", name)
		}
	}
	on = true
	return r, call
}

// jitGlobalForTest is the function object of r's global name.
func jitGlobalForTest(r *Runtime, name string) Object {
	return r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()
}

// runBelowForTest is the run whose native code calls Go now, of the function
// name's code.
func runBelowForTest(t *testing.T, r *Runtime, name string) *jitRegRun {
	t.Helper()
	at := r.jit.regRunAt - 1
	if at < 0 || r.jit.regRuns[at].e != jitRegOfForTest(r, jitGlobalClosureForTest(r, name)) {
		t.Fatalf("%s's code doesn't run", name)
	}
	return &r.jit.regRuns[at]
}

// While a run is to leave at a poll of its own loop's, native callees' loops
// give themselves no budgets; and that ends: with nothing learned, with the
// compile put off or refused, and with jitPollsAwaited polls.
func TestJITPollsAwaited(t *testing.T) {
	t.Parallel()
	const n = 1 << 20
	for _, c := range []struct {
		name, fn string
		n        int
		// state is the run's code's, asked to be compiled again; nil for not.
		state func(e *jitEntry)
		all   bool // every budget is a poll
	}{
		{"nothing learned", "oneLong", n, nil, false},
		{"learned", "oneLong", n, func(*jitEntry) {}, true},
		{"put off", "oneLong", n, func(l *jitEntry) { l.reoptStuck = true }, false},
		{"refused", "refused", n, func(*jitEntry) {}, false},
		{"refused in the background", "refused", n, func(*jitEntry) {}, false},
		{"learned, no loop of its own", "oneLong", 24 * n, func(*jitEntry) {}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var polls, submitted uint64
			var clock, ends, refusals int
			r, call := pollsAwaitedForTest(t, abi.EdgeClockCredit, []string{"long", c.fn}, func(r *Runtime) {
				if run := runBelowForTest(t, r, c.fn); c.state != nil {
					r.jitRegReopt(run.f.cl, run.e)
					c.state(run.e.life)
				}
				if c.fn == "refused" {
					// Each compile asked from now on is refused, and counted:
					// where it is asked, or by a crash of the worker's, which
					// is waited for as the compile is handed over.
					bg := c.name == "refused in the background"
					r.SetJITBackground(bg)
					r.jitTest.compileNote, r.jitTest.noteOnly = func(*Runtime, *closure, int) { refusals++ }, !bg
					r.jitTest.bgDone, r.jitTest.crashPanics = bg, !bg
					r.jitTest.bgReplayed = func(*jitRegJob) { panic("a refusal, a test's") }
					submitted = r.jit.bgSubmitted
				}
				polls, clock = r.jit.budgets, r.edgeClock()
			}, func(r *Runtime) {
				if ends++; c.fn == "refused" && ends == 1 {
					polls, clock = r.jit.budgets, r.edgeClock()
				} else {
					polls, clock = r.jit.budgets-polls, clock-r.edgeClock()
				}
			})
			e := jitRegOfForTest(r, jitGlobalClosureForTest(r, c.fn))
			if err := call(c.fn, float64(c.n)); err != nil {
				t.Fatal(err)
			}
			if clock < c.n-1 {
				t.Fatalf("%d back edges, want %d", clock, c.n)
			}
			if c.fn == "refused" && (refusals == 0 || e.life.reopt || e.invalid) {
				t.Fatalf("%d compiles refused, asked for still %v, invalid %v", refusals, e.life.reopt, e.invalid)
			}
			if c.fn == "refused" {
				if n := r.jit.bgSubmitted - submitted; (n != 0) != r.jitTest.bgDone {
					t.Fatalf("%d compiles handed to the background, want some: %v", n, r.jitTest.bgDone)
				}
				jitCrashesTaken(r)
				r.jit.backendPanics = 0 // bgReplayed's
			}
			budgets := uint64(clock / abi.EdgeBudget)
			least, most := budgets/4, budgets*2/3
			if c.all {
				waited := min(budgets, jitPollsAwaited)
				least, most = waited*9/10+(budgets-waited)/4, waited*11/10+(budgets-waited)*2/3
			}
			if polls < least || polls > most {
				countErrorf(t, "%d polls of Go's for %d budgets, want %d to %d", polls, budgets, least, most)
			}
		})
	}
}

// A loop whose turns run a generator's loop comes to a poll of its own, where
// it leaves to be compiled again with the step it learned, as soon as where
// every budget is a poll: Go makes no more of the steps.
func TestJITPollsAwaitedByLoops(t *testing.T) {
	t.Parallel()
	steps := func(t *testing.T, clock uint8, every int) (whole uint64) {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.jitState().enc.EdgeClock, r.jitState().reporting = clock, true
		if _, err := r.Run(compileForTest(t, `
function* gen(n, every) { var i, s = 0; for (i = 0; i < n; i++) { s = (s + i * 3) | 0; if (i % every == 0) yield s } return s }
function busy(n, every) { var v, sum = 0; for (v of gen(n, every)) sum ^= v; return sum }`)); err != nil {
			t.Fatal(err)
		}
		fn := Obj(jitGlobalForTest(r, "busy"))
		for range 2 {
			if _, err := r.Call(fn, Undefined, []Value{Float(float64(every * 20000)), Float(float64(every))}); err != nil {
				t.Fatal(err)
			}
		}
		return r.RegNativeStats().GoCallOps["whole iter_next"]
	}
	var all, by uint64
	for every := 241; every < 273; every += 4 {
		a, b := steps(t, abi.EdgeClockNone, every), steps(t, abi.EdgeClockCounter, every)
		t.Logf("a step in %d turns: Go made %d, %d with a poll at every budget", every, b, a)
		all, by = all+a, by+b
	}
	if by > 2*all {
		countErrorf(t, "Go made %d steps, %d where every budget is a poll", by, all)
	}
}

// A run is stopped as soon in a callee's loop, a function's and a generator's,
// while the loop below waits to leave at a poll of its own as after: by a
// context cancelled or past its deadline, and by a stop that writes the
// counter. It runs a few budgets more, by the clock of back edges.
func TestJITPollsAwaitedStop(t *testing.T) {
	t.Parallel()
	const endless = 2000
	for _, c := range []struct {
		name, fn string
		n, m     float64
		waits    bool
		after    int // budgets run before the stop
	}{
		{"function, waiting", "one", endless, 0, true, 64},
		{"generator, waiting", "step", endless, 0, true, 64},
		{"function, after", "many", 300, endless, false, 1 << 13},
		{"generator, after", "steps", 300, endless, false, 1 << 13},
	} {
		for _, by := range []string{"cancel", "deadline", "stop"} {
			t.Run(c.name+", "+by, func(t *testing.T) {
				t.Parallel()
				began := make(chan int, 1)
				r, call := pollsAwaitedForTest(t, abi.EdgeClockCredit, []string{"inner", c.fn}, func(r *Runtime) {
					run := runBelowForTest(t, r, c.fn)
					r.jitRegReopt(run.f.cl, run.e)
					began <- r.edgeClock()
				}, nil)
				ctx, cancel := context.WithCancel(context.Background())
				want := context.Canceled
				if by == "deadline" {
					ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
					want = context.DeadlineExceeded
				}
				defer cancel()
				r.SetContext(ctx)
				if !c.waits {
					began <- r.edgeClock()
				}
				at, ended := make(chan int, 1), make(chan struct{})
				go func() {
					if by != "deadline" {
						select {
						case from := <-began:
							for from-peekEdgeClock(r) < c.after*abi.EdgeBudget && !isClosed(ended) {
								runtime.Gosched()
							}
						case <-ended: // early, for another reason
						}
						cancel()
						if by == "stop" {
							pokeStop(r)
						}
					}
					<-ctx.Done()
					at <- peekEdgeClock(r)
				}()
				err := call(c.fn, c.n, c.m)
				close(ended)
				if !errors.Is(err, want) {
					t.Errorf("ended with %v, want %v", err, want)
				}
				// The clock was read while the run went on, its two words one
				// after the other and up to a budget behind.
				if ran := <-at - r.edgeClock(); ran > 8*abi.EdgeBudget {
					t.Errorf("%d back edges after the stop", ran)
				}
			})
		}
	}
}

// isClosed reports whether c is closed.
func isClosed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// peekEdgeClock is r's clock of back edges (edgeClock), read from another
// goroutine than its run's.
//
//go:norace
//go:noinline
func peekEdgeClock(r *Runtime) int { return r.backEdges - r.edgeCredit }
