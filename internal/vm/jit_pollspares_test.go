//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The package's runtimes give native code budgets by its counts, not by time, so
// that a test finds it polling at the same places in every run. TestJITPollSpares
// takes the processor's clock.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.edgeClock = abi.EdgeClockCredit })
}

// pollSparesSrc is a loop, or a recursion, of each way native code counts what
// it runs: in a register, by its induction variable, in memory for its turn's
// one chain or for the calls it makes, the calls' entries, and a loop whose
// turn is long. Each function makes n counts, but for the last, 1000 a turn.
const pollSparesSrc = `
function register(n) { let s = 0; for (let i = 0; i < n; i++) { try { s = (s + i) | 0 } finally { s ^= 1 } } return s }
function induction(n) { let s = 0; for (let i = 0; i < n; i++) s = s * 0.5 + i; return s }
const ring = {}; { let o = ring; for (let i = 0; i < 31; i++) o = o.next = {}; o.next = ring }
function chain(n) { let o = ring; while (n-- > 0) o = o.next; return o === ring }
function callee(x) { let s = x; for (let i = 0; i < 3; i++) s = (s ^ i) | 0; return s }
let called = callee
function calls(n) { let s = 0; for (let i = 0; i < n / 5; i++) s = (s + called(i)) | 0; return s }
function fib(k) { return k < 2 ? k : fib(k - 1) + fib(k - 2) }
function entries(n) { let s = 0; for (let i = 0; i < n / 250; i++) s += fib(10); return s }
function forever() { let s = 0; for (;;) s = (s + 1) | 0 }
function foreverCalled() { let s = 0; for (;;) s = (s + called(s)) | 0 }
`

// Native code whose budget is spent gives itself another for a while after a
// poll (abi.EdgeTicks): it calls Go far less often than once a budget, and
// still does; the clock of back edges falls as where each budget is a poll of
// Go's; and the answers are the same. By a counter that stands still, or one of
// steps longer than the while, every budget is a poll.
func TestJITPollSpares(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	n, stressed := 1<<18, jitStressDefault.budget != 0 || newTestRuntime(t, Config{}).heap.Forced()
	if stressed {
		n = 1 << 15 // each budget is of a few turns, and leaves native code
	}
	run := func(t *testing.T, name string, by uint8) (v Value, polls uint64, clock int, took time.Duration) {
		r := newTestRuntime(t, Config{JIT: true})
		t.Cleanup(r.Close)
		if r.heap.Forced() {
			// An exit at each so many budgets (QJS_JIT_STRESS's deopt) has
			// the interpreter count the rest of the run, by its own edges, so
			// that the clock depends on which budgets those are. Where the
			// heap is collected besides, a cycle of Go's own collector, whose
			// calls' caches are then filled anew, moves them: two runs of one
			// clock differ.
			r.jitStress.deopt = 0
		}
		r.jitState().enc.EdgeClock = by
		if _, err := r.Run(compileForTest(t, pollSparesSrc)); err != nil {
			t.Fatal(err)
		}
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		if !fn.IsObject() {
			t.Fatalf("no function %s", name)
		}
		for range 6 {
			before, at, start := uint64(r.jitState().budgets), r.edgeClock(), time.Now()
			got, err := r.Call(fn, Undefined, []Value{Float(float64(n))})
			if err != nil {
				t.Fatal(err)
			}
			v, polls, clock, took = got, uint64(r.jitState().budgets)-before, at-r.edgeClock(), time.Since(start)
		}
		return v, polls, clock, took
	}
	for _, name := range []string{"register", "induction", "chain", "calls", "entries"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want, all, clock, _ := run(t, name, abi.EdgeClockNone)
			budgets := uint64(clock / abi.EdgeBudget)
			if all < budgets/2 {
				t.Errorf("%d polls of Go's for %d budgets", all, budgets)
			}
			for _, by := range []uint8{abi.EdgeClockCounter, abi.EdgeClockStopped, abi.EdgeClockCoarse, abi.EdgeClockCredit} {
				got, polls, fell, took := run(t, name, by)
				if got != want {
					t.Errorf("clock %d: %v, want %v", by, got, want)
				}
				if fell != clock {
					t.Errorf("clock %d: the edges' clock fell by %d, by %d with a poll of Go's at each budget", by, fell, clock)
				}
				switch {
				case stressed:
					// The JIT's stress has each of its own budgets a poll.
					if polls < all*3/4 {
						t.Errorf("clock %d: %d polls of Go's for %d under stress", by, polls, all)
					}
				case by == abi.EdgeClockCredit:
					if polls > budgets*2/3 || polls < budgets/4 {
						t.Errorf("clock %d: %d polls of Go's for %d budgets", by, polls, budgets)
					}
				case by != abi.EdgeClockCounter && polls < all*3/4:
					t.Errorf("clock %d: %d polls of Go's for %d budgets", by, polls, budgets)
				case by == abi.EdgeClockCounter && polls == 0:
					t.Errorf("no poll of Go's for %d budgets", budgets)
				case by == abi.EdgeClockCounter && polls > budgets/3 && took < time.Duration(budgets)*5*time.Microsecond:
					// Under an emulator a budget may take the while alone.
					countErrorf(t, "%d polls of Go's for %d budgets", polls, budgets)
				}
			}
		})
	}
}

// A heap that is collected at each so many back edges (heap.Checks' Stress) is
// collected as often whether or not native code could give itself budgets.
func TestJITPollSparesNoneOfStress(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n, every = 1 << 16, 200
	var made [2]uint64
	for i, by := range []uint8{abi.EdgeClockNone, abi.EdgeClockCredit} {
		r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Stress: heap.StressMinor, Every: every}}})
		r.jitState().enc.EdgeClock = by
		if _, err := r.Run(compileForTest(t, pollSparesSrc+"; induction(1e5); induction(1e5)")); err != nil {
			t.Fatal(err)
		}
		fn := compileForTest(t, fmt.Sprintf("induction(%d)", n))
		before := r.heap.MemoryStats().MinorGCs
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
		made[i] = uint64(r.heap.MemoryStats().MinorGCs - before)
	}
	if want := uint64(n / every); made[0] < want*9/10 || made[1] < made[0]*9/10 {
		t.Errorf("%d and %d collections in %d turns, want one to %d", made[0], made[1], n, every)
	}
}

// Whatever makes a check due has the next spent budget be a poll, and loops
// that give themselves budgets end soon after a host's context is cancelled,
// though nothing writes the counter, and after a stop that does.
func TestJITPollSparesStop(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	for name, due := range map[string]func(){
		"a check made due": func() { r.setBackEdges(1) },
		"a context":        func() { r.SetContext(context.Background()) },
		"a channel":        func() { r.SetAbort(nil) },
		"a host's function": func() {
			r.Call(r.NewFunction("", 0, func(*Runtime, Value, []Value) (Value, error) { return Undefined, nil }), Undefined, nil)
		},
	} {
		r.edgeStamp = 1
		if due(); r.edgeStamp != 0 {
			t.Errorf("%s left the polls' stamp", name)
		}
	}
	if _, err := r.Run(compileForTest(t, pollSparesSrc)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"forever", "foreverCalled"} {
		for _, poke := range []bool{false, true} {
			ctx, cancel := context.WithCancel(context.Background())
			r.SetContext(ctx)
			var at time.Time
			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(30 * time.Millisecond)
				at = time.Now()
				cancel()
				if poke {
					pokeStop(r)
				}
			}()
			_, err := r.Run(compileForTest(t, name+"()"))
			end := time.Now()
			<-done
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s ended with %v", name, err)
			}
			if d := end.Sub(at); d > 2*time.Second {
				t.Errorf("%s ended %v after its context was cancelled", name, d)
			}
			r.ClearStop()
		}
	}
}

// pokeStop writes a running runtime's counter as a host's stop does (the public
// package's pokeEngine), from another goroutine.
//
//go:norace
//go:noinline
func pokeStop(r *Runtime) { r.backEdges = 0 }
