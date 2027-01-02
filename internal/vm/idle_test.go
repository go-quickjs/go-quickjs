package vm

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// idleTestClock is a clock of a test's for the looks at an idle runtime: each
// waits until the test makes it.
type idleTestClock struct {
	mu    sync.Mutex
	waits []time.Duration
	look  func()
}

// newIdleTestClock has r looked at as its test says alone. So the turns of the process,
// which the other tests' allocation makes, leave it alone too (settle): they would look at
// its heap while the test, which has not taken the runtime, does.
func newIdleTestClock(r *Runtime) *idleTestClock {
	r.idle.settles = true
	return newSettlingTestClock(r)
}

// newSettlingTestClock is newIdleTestClock for a test of what the turns do.
func newSettlingTestClock(r *Runtime) *idleTestClock {
	c := &idleTestClock{}
	r.IdleClock(func(d time.Duration, f func()) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.waits, c.look = append(c.waits, d), f
	}, false)
	return c
}

// asked returns how long the looks asked for since the last call were to wait.
func (c *idleTestClock) asked() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.waits
	c.waits = nil
	return w
}

// pass has the look that waits be made, on another goroutine, as a timer makes it.
func (c *idleTestClock) pass() {
	c.mu.Lock()
	look := c.look
	c.look = nil
	c.mu.Unlock()
	if look == nil {
		return
	}
	done := make(chan struct{})
	go func() { defer close(done); look() }()
	<-done
}

// run is a call of the host's that runs src. One look more is asked for where a cycle of
// Go's, which any test may force, ends within it (lookAtRest): that is left out.
func (c *idleTestClock) run(t *testing.T, r *Runtime, src string) {
	t.Helper()
	if _, err := entryRun(t, r, src); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waits = slices.DeleteFunc(c.waits, func(d time.Duration) bool { return d == idleDrop })
}

// idleTestGarbage lets go of some 5 MB.
const idleTestGarbage = `for (let i = 0; i < 5000; i++) globalThis.last = new Array(100).fill(i);`

// TestEntryLeftByAPanicAsksForNoLook: an entry that ends by a panic asks for no look at the
// runtime, and the heap's wish for one stands until an entry ends normally.
func TestEntryLeftByAPanicAsksForNoLook(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	c := newIdleTestClock(r)
	entry := func(panics bool) (asked int) {
		func() {
			defer func() {
				if p := recover(); (p != nil) != panics {
					t.Errorf("the entry ends with the panic %v", p)
				}
			}()
			g := r.EnterEntry(false, nil)
			defer g.Exit()
			if panics {
				panic("within it")
			}
			g.Complete()
		}()
		for _, d := range c.asked() {
			if d != idleDrop { // which a cycle of Go's, that any test may force, asks for
				asked++
			}
		}
		return asked
	}
	entry(false)
	for _, panics := range []int{0, 1, 3} {
		r.heap.WantIdle()
		for range panics {
			if n := entry(true); n != 0 {
				t.Errorf("an entry that panicked asked for %d looks", n)
			}
		}
		if n := entry(false); n != 1 {
			t.Errorf("the entry after %d that panicked asked for %d looks, want one", panics, n)
		}
		if n := entry(false); n != 0 {
			t.Errorf("the next asked for %d more", n)
		}
	}
}

type heldNothing struct{}

func (heldNothing) traceHeld(*heap.Visitor) {}

// TestEntryLeftByAPanicLeavesNothing: what an entry raised that ends by a panic is as it was
// before, whether the host entered or another entry waits; the host is told once, the
// runtime is known to have been left, and one that was closed meanwhile is released.
func TestEntryLeftByAPanicLeavesNothing(t *testing.T) {
	t.Parallel()
	type state struct {
		noGC, heapNoGC, held, vals, atoms, depth int
		below                                    uint32
		scanG                                    uintptr
		use                                      uint32
	}
	stateOf := func(r *Runtime) state {
		vals, atoms := r.heap.HandleMarks()
		return state{r.noGC, r.heap.NoGC(), len(r.held), vals, atoms, r.entryDepth, r.below, r.scanG, r.idle.use.Load()}
	}
	panics := func(t *testing.T, r *Runtime, within func()) {
		told := 0
		p := func() (p any) {
			defer func() { p = recover() }()
			var g EntryGuard
			r.EnterGuard(false, &g, func() { told++ })
			defer g.Exit()
			r.EnterNoGC()
			for range 3 {
				r.heap.PinValue(heap.Value(Null))
				r.hold(heldNothing{})
			}
			within()
			panic("within it")
		}()
		if p != "within it" || told != 1 || r.left == r.heapClosed {
			t.Errorf("the entry ends with %v, its host is told %d times, left %v", p, told, r.left)
		}
	}
	t.Run("outermost", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		r.below = belowCode
		was := stateOf(r)
		panics(t, r, func() {})
		if now := stateOf(r); now != was {
			t.Errorf("it leaves %+v, want %+v", now, was)
		}
	})
	t.Run("within another", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		g := r.EnterEntry(false, nil)
		defer g.Exit()
		vals, atoms := r.heap.HandleMarks()
		r.heap.PinValue(heap.Value(Null))
		r.hold(heldNothing{})
		r.below = belowCode
		was, entered := stateOf(r), r.entered
		panics(t, r, func() { r.entered = "another" })
		if now := stateOf(r); now != was || r.entered != entered {
			t.Errorf("it leaves %+v in %s, want %+v in %s", now, r.entered, was, entered)
		}
		r.heap.RestoreHandleMarks(vals, atoms)
		r.dropHeld(0)
		g.Complete()
	})
	t.Run("closed meanwhile", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		panics(t, r, func() {
			r.Close()
			r.ReleaseClosed()
			if r.HeapClosed() {
				t.Error("it is released within the entry")
			}
		})
		if !r.HeapClosed() || r.idle.use.Load() == useHost {
			t.Errorf("released %v, use %d", r.HeapClosed(), r.idle.use.Load())
		}
	})
}

// idleTestFunc has a script call f by name.
func idleTestFunc(r *Runtime, name string, f NativeFunc) {
	r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, f)), propDefault)
}

func idleTestModes(t *testing.T, f func(t *testing.T, r *Runtime)) {
	for name, tc := range map[string]*testConfig{
		"steps":     {heapSteps: &heap.StepMode{On: true}},
		"steps off": {heapSteps: &heap.StepMode{}},
		"no stack":  {heapSteps: &heap.StepMode{On: true}, noStackScan: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: tc, HeapHooks: &heap.ReserveHooks{KeepsWarm: func() bool { return false }}})
			if r.heap == nil {
				t.Skip("no heap")
			}
			f(t, r)
		})
	}
}

// A runtime that has allocated enough asks to be looked at, is collected once it
// has been left alone, and is not looked at again until it has allocated as much
// once more.
func TestIdleCollectedOnce(t *testing.T) {
	t.Parallel()
	idleTestModes(t, func(t *testing.T, r *Runtime) {
		c := newIdleTestClock(r)
		c.run(t, r, `{ let all = []; for (let i = 0; i < 200000; i++) all.push({ i }) }`)
		if got := c.asked(); !slices.Equal(got, []time.Duration{idleAfter}) {
			t.Fatalf("asked for looks after %v, want one after %v", got, idleAfter)
		}
		before, most := r.heap.MemoryStats(), uint64(1)
		if r.heap.MarkOpen() {
			most = 2 // what the script let go of while its mark was open is kept by that
		}
		c.pass()
		for n := 0; ; n++ { // where a step gave way to nobody it goes to the end
			if got := c.asked(); len(got) == 0 {
				break
			} else if n == 10 {
				t.Fatalf("still asks: %v", got)
			}
			c.pass()
		}
		after := r.heap.MemoryStats()
		if n := after.GivenBack - before.GivenBack; n < 1 || n > most {
			t.Errorf("memory was given back %d times, want once, or %d at most", n, most)
		}
		if after.CommittedHeapBytes >= before.CommittedHeapBytes {
			t.Errorf("%d KB committed, of %d before", after.CommittedHeapBytes>>10, before.CommittedHeapBytes>>10)
		}
		c.run(t, r, `globalThis.few = [1, 2, 3].map(x => ({ x }));`)
		// A cycle of Go's, which any test may force, may have passed the heap by within that.
		if got := c.asked(); !slices.Equal(got, []time.Duration{idleLook}) && !r.heap.IdleSoon() {
			t.Errorf("asked for looks after %v with next to nothing allocated, want one after %v", got, idleLook)
		}
		c.run(t, r, idleTestGarbage)
		if got := c.asked(); !slices.Equal(got, []time.Duration{idleAfter}) {
			t.Errorf("asked for looks after %v once more was allocated, want one after %v", got, idleAfter)
		}
		c.run(t, r, `if (few[2].x !== 3 || last[99] !== 4999) throw new Error("lost")`)
	})
}

// Layouts that have died and are among their parent's transitions still, as a mark in
// steps leaves them where many others live, go with the first look at a runtime that is
// left alone, which comes as soon as after a call that allocated much.
func TestIdleTakesDeadLayouts(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{HeapHooks: stepsAwayFromLimit(nil), test: &testConfig{
		heapChecks: &heap.Checks{Poison: true}, // a minor collection at each safepoint would let them go before the look
		heapSteps:  &heap.StepMode{On: true, Small: true},
	}})
	noGoCycles(t, r) // the major collection of one lets all go at once
	c := newIdleTestClock(r)
	c.run(t, r, fmt.Sprintf(`
		// Made as long as it gets, and emptied before it is dropped: a word of the stack that
		// looks like a place among its elements, as where a word has 32 bits an address of
		// the program's code does, would else keep them all.
		var others = [], all = new Array(%d).fill(0)
		for (var i = 0; i < %d; i++) others.push({['o' + i]: 1})
		function made() { return {root: 1} }
		var kept = made()
		for (var i = 0; i < all.length; i++) { var o = made(); o['k' + i] = 1; all[i] = o }
		o = 0`, 4*letGoAtOnce, letGoAtOnce))
	c.alone(t)
	c.run(t, r, `all.fill(0); all = 0`)
	r.turnCachesAway()
	for i := 0; len(r.shapes.gone) == 0; i++ { // one opens a mark, the next ends it, and a first ends one that was open
		if i == 6 {
			t.Fatalf("no mark leaves dead layouts to go, of %d there are: %+v", r.shapes.count, r.heap.Steps())
		}
		r.heap.RequestMark()
		c.run(t, r, `0`)
	}
	if n := len(r.shapes.gone); n < 2*letGoAtOnce {
		t.Fatalf("the mark leaves %d layouts to go, want most", n)
	}
	if got := c.asked(); len(got) == 0 || got[len(got)-1] != idleAfter {
		t.Errorf("asked for looks after %v, want the last after %v", got, idleAfter)
	}
	c.pass()
	if n := len(r.shapes.gone); n != 0 {
		t.Errorf("the first look leaves %d layouts to go", n)
	}
	c.alone(t)
}

// alone has the looks be made that a runtime left alone asks for, until it asks for
// none, and returns when each was to come.
func (c *idleTestClock) alone(t *testing.T) (waits []time.Duration) {
	t.Helper()
	for {
		got := c.asked()
		if len(got) == 0 {
			return waits
		}
		if waits = append(waits, got...); len(waits) == 100 {
			t.Fatalf("still asks for looks: %v", waits)
		}
		c.pass()
	}
}

// A look asked for because the host dropped values, by who found them as a look or a call
// ended and asked for another, is older than that one and does not take its place: nobody
// would look at the runtime again.
func TestIdleLateLookReplacesNone(t *testing.T) {
	t.Parallel()
	// The first look is to leave the runtime to a later one. One that finds a mark open as
	// the call has ended, which a small nursery or a collection at each safepoint leaves
	// so, goes on with it and is the collection that the test counts.
	collectWhenDue(t)
	r := newTestRuntime(t, Config{test: &testConfig{heapSteps: &heap.StepMode{}}})
	noGoCycles(t, r)
	c := newIdleTestClock(r)
	r.idle.listed = true // the test finds the values
	c.run(t, r, `globalThis.n = 0`)
	late := r.idle.rest.Swap(nil) // as droppedAtRest has it, which calls it next
	had := r.heap.MemoryStats().GivenBack
	c.pass()
	if n := r.heap.MemoryStats().GivenBack - had; n != 0 {
		t.Fatalf("the first look collects %d times, and leaves the test none to wait for", n)
	}
	(*late)()
	c.alone(t)
	if n := r.heap.MemoryStats().GivenBack - had; n != 1 {
		t.Errorf("%d collections of a runtime left alone, want one", n)
	}
}

// A call that allocates next to nothing may let go of much. What it let go of goes in
// one collection, once nobody has called for two minutes, and none follows it until
// the next call. A host that calls more often has none for that.
func TestIdleAfterLittle(t *testing.T) {
	t.Parallel()
	idleTestModes(t, func(t *testing.T, r *Runtime) {
		noGoCycles(t, r) // one that finds what the tests beside this made asks for a collection
		c := newIdleTestClock(r)
		r.idle.listed = true // nor does one have the runtime looked at sooner
		c.run(t, r, `globalThis.big = new Array(1500000).fill(1); globalThis.n = 0;`)
		c.alone(t)
		large := func() uint64 { return r.heap.MemoryStats().LargeObjectBytes }
		given := func() uint64 { return r.heap.MemoryStats().GivenBack }
		if large() < 11<<20 {
			t.Fatalf("%d bytes of large objects, want the array", large())
		}

		// A call each time before a look: a second apart or thirty, it is not alone.
		had := given()
		for range 50 {
			c.run(t, r, `n++;`)
			c.pass()
		}
		if n := given() - had; n != 0 {
			countErrorf(t, "%d collections of a runtime that is called and does little, want none", n)
		}
		c.alone(t)

		had = given()
		r.heap.AgeForTest(-time.Hour) // no time is there for a collection at the call's end
		c.run(t, r, `big = null;`)
		if large() < 11<<20 {
			countErrorf(t, "the array went with the call, which leaves the test nothing")
		}
		waits, sum := c.alone(t), time.Duration(0)
		for _, w := range waits {
			if w != idleAgain {
				sum += w
			}
		}
		if sum < 2*time.Minute || sum > 150*time.Second {
			t.Errorf("collected %v after the last call, by looks after %v, want 2 to 2.5 minutes", sum, waits)
		}
		if large() >= 1<<20 {
			t.Errorf("%d KB of large objects are left", large()>>10)
		}
		if n := given() - had; n != 1 {
			countErrorf(t, "%d collections, want one", n)
		}

		// One call each three minutes is left alone after each.
		had = given()
		for range 5 {
			c.run(t, r, `n++;`)
			c.alone(t)
		}
		if n := given() - had; n != 5 {
			countErrorf(t, "%d collections for five calls minutes apart, want five", n)
		}
	})
}

// A closed runtime leaves no timer: a host may make and close thousands in the time
// that one would wait.
func TestIdleTimerStopsAtTheEnd(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	r.BeginUse()
	r.idle.after = nil // the time's own
	r.EndUse()
	c := &idleTestClock{}
	c.run(t, r, `0`)
	timer := r.idle.timer.Load()
	if timer == nil {
		t.Fatal("the first call set no timer")
	}
	clock := r.idle.clock
	r.BeginClose()
	r.Close()
	r.ReleaseClosed()
	r.EndUse()
	lookAgain(weak.Make(r), nil, idleDrop, clock) // as who finds what the host dropped asks, late
	if r.idle.timer.Load() != nil || timer.Stop() {
		t.Error("the timer of a closed runtime still runs")
	}
}

// A runtime that goes on allocating is not idle; one with a timer that does little
// is.
func TestIdleIsNotBusy(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	c := newIdleTestClock(r)
	before := r.heap.MemoryStats()
	// A look goes by what was allocated since it was asked for. The first call asks for
	// one, and so does one at whose end a cycle of Go's has passed the heap by
	// (AfterGoCycle), whose look has to wait anew: the call that keeps the runtime busy
	// is the one after.
	busy := func() {
		for range 50 {
			c.asked()
			c.run(t, r, idleTestGarbage)
			if len(c.asked()) == 0 {
				return
			}
		}
		t.Fatal("each call asked for a look")
	}
	for range 5 {
		busy()
		c.pass()
		if got := c.asked(); len(got) == 0 || got[len(got)-1] != idleAfter {
			t.Fatalf("a busy runtime asked for looks after %v, want %v last", got, idleAfter)
		}
	}
	if n := r.heap.MemoryStats().GivenBack - before.GivenBack; n != 0 {
		t.Errorf("a busy runtime gave memory back %d times", n)
	}
	c.run(t, r, `globalThis.little = new Array(100).fill(0);`)
	c.pass()
	if n := r.heap.MemoryStats().GivenBack - before.GivenBack; n != 1 {
		t.Errorf("a runtime that did little gave memory back %d times, want once", n)
	}
}

// Nothing is collected while a call is in the runtime, however long it takes and
// wherever it waits: in a function of the host's that a script called, by the
// interpreter or by native code, or that waits for a call back from another
// goroutine; in one that a job called; or in a use that runs no script. Compiled
// code relies on it: what it calls that makes no collection may hold references
// the collector knows nothing of.
func TestIdleNotWithinACall(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		r := newTestRuntime(t, Config{JIT: jit})
		c := newIdleTestClock(r)
		looks := 0
		look := func(where string) {
			// The script's own collections may have left a mark open.
			had, open, steps := r.heap.MemoryStats(), r.heap.MarkOpen(), r.heap.Steps()
			c.asked()
			c.pass()
			if got := r.heap.MemoryStats(); got.MajorGCs != had.MajorGCs || got.MinorGCs != had.MinorGCs || r.heap.MarkOpen() != open || r.heap.Steps() != steps {
				t.Errorf("JIT %v: collected %s", jit, where)
			}
			if got := c.asked(); !slices.Equal(got, []time.Duration{idleAfter}) {
				t.Errorf("JIT %v: %s the next look is after %v, want %v", jit, where, got, idleAfter)
			}
			looks++
		}
		where := "within a host's function"
		idleTestFunc(r, "wait", func(r *Runtime, _ Value, _ []Value) (Value, error) {
			look(where)
			return Undefined, nil
		})
		idleTestFunc(r, "back", func(r *Runtime, _ Value, _ []Value) (Value, error) {
			done := make(chan struct{})
			go func() { // the function waits for a call that comes from elsewhere
				defer close(done)
				g := r.EnterEntry(true, nil)
				defer g.Exit()
				look("within a call back")
				g.Complete()
			}()
			<-done
			look("after a call back")
			return Undefined, nil
		})
		c.run(t, r, idleTestGarbage) // asks for the first look
		c.run(t, r, `wait(); back();`)
		where = "within a function called in a loop"
		c.run(t, r, `
			function hot(n) { let a = []; for (let i = 0; i < n; i++) { a = [a.length, i]; if (i % 1000 === 999) wait() } return a }
			hot(20000);`)
		where = "within a job"
		c.run(t, r, `Promise.resolve().then(() => wait());`)
		g := r.EnterEntry(true, nil)
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
		g.Complete()
		g.Exit()
		r.BeginUse()
		look("within a use")
		r.EndUse()
		if want := 3 + 20 + 1 + 1; looks != want {
			t.Errorf("JIT %v: %d looks, want %d", jit, looks, want)
		}
		had := r.heap.MemoryStats().GivenBack
		c.pass()
		c.pass()
		if n := r.heap.MemoryStats().GivenBack - had; n != 1 {
			t.Errorf("JIT %v: once all calls have ended memory was given back %d times, want once", jit, n)
		}
	}
}

// A call that comes while the runtime is being collected waits for the step it is
// in, and the rest is made later.
func TestIdleGivesWay(t *testing.T) {
	// Serial: no steps are made where a stroke is thought to take less than 3 ms
	// (stepsWorth), which goes by what collections took, so that the heap has many
	// objects and no test runs beside it. Nor are any near the process's memory limit,
	// which what earlier tests have left may come to: the heap is told that it is far.
	//
	// By the look's steps alone: neither the script's nor a stress's.
	r := newTestRuntime(t, Config{HeapHooks: stepsAwayFromLimit(nil), test: &testConfig{heapSteps: &heap.StepMode{}, heapChecks: &heap.Checks{}}})
	c := newIdleTestClock(r)
	c.run(t, r, `globalThis.kept = []; for (let i = 0; i < 800000; i++) kept.push({ i });`+idleTestGarbage)
	had := r.heap.MemoryStats()
	c.asked()
	r.idle.wanted.Store(true) // as a call has it that waits
	c.pass()
	if got := c.asked(); !slices.Equal(got, []time.Duration{idleAgain}) {
		t.Fatalf("after a step the next look is after %v, want %v", got, idleAgain)
	}
	if !r.heap.MarkOpen() || r.heap.MemoryStats().GivenBack != had.GivenBack {
		t.Fatalf("the mark is open: %v, memory given back %d times; want an open mark and none", r.heap.MarkOpen(), r.heap.MemoryStats().GivenBack-had.GivenBack)
	}
	r.idle.wanted.Store(false)
	c.run(t, r, `kept[4] = null; kept[5].next = { i: "new" };`)
	c.pass()
	if r.heap.MarkOpen() || r.heap.MemoryStats().GivenBack != had.GivenBack+1 {
		t.Errorf("the mark is open: %v, memory given back %d times; want none, and once", r.heap.MarkOpen(), r.heap.MemoryStats().GivenBack-had.GivenBack)
	}
	c.run(t, r, `if (kept[5].next.i !== "new" || kept[9999].i !== 9999) throw new Error("lost");`)

	// Where a call comes to the mark's end first, the next look has nothing to do.
	c.run(t, r, idleTestGarbage)
	c.asked()
	r.idle.wanted.Store(true)
	c.pass()
	if got := c.asked(); !slices.Equal(got, []time.Duration{idleAgain}) || !r.heap.MarkOpen() {
		t.Fatalf("after a step the next look is after %v, want %v; the mark is open: %v", got, idleAgain, r.heap.MarkOpen())
	}
	r.idle.wanted.Store(false)
	var opened uint64
	r.heap.CollectAll()
	had, opened = r.heap.MemoryStats(), r.heap.Steps().Opened
	c.pass()
	if got := c.asked(); len(got) != 0 || r.heap.Steps().Opened != opened || r.heap.MemoryStats().MajorGCs != had.MajorGCs {
		t.Errorf("the next look is after %v, %d marks were opened, %d collections made; want none", got, r.heap.Steps().Opened-opened, r.heap.MemoryStats().MajorGCs-had.MajorGCs)
	}

	// And a call that does wait.
	c.run(t, r, idleTestGarbage)
	d := &r.idle
	d.mu.Lock()
	d.use.Store(useIdle)
	called := make(chan struct{})
	go func() { defer close(called); c.run(t, r, `kept.length = 1;`) }()
	for !d.wanted.Load() {
		runtime.Gosched()
	}
	select {
	case <-called:
		t.Error("a call did not wait for the collection's step")
	default:
	}
	d.use.Store(useNone)
	d.mu.Unlock()
	<-called
}

// What a collection finds dead has its callback run by the host's loop, which is
// woken, on the goroutine that runs the runtime's jobs.
func TestIdleCallbacksOnTheHostsGoroutine(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	c := newIdleTestClock(r)
	var on uintptr
	idleTestFunc(r, "gone", func(r *Runtime, _ Value, args []Value) (Value, error) {
		on = heap.Goroutine()
		return Undefined, nil
	})
	c.run(t, r, `globalThis.reg = new FinalizationRegistry(gone); (() => { for (let i = 0; i < 100; i++) reg.register({ i }, i) })();`)
	c.run(t, r, idleTestGarbage)
	select {
	case <-r.HostJobsReady():
		t.Fatal("jobs wait before the collection")
	default:
	}
	c.pass()
	c.pass()
	if on != 0 {
		t.Fatal("a callback ran in the collection")
	}
	select {
	case <-r.HostJobsReady():
	default:
		t.Fatal("the loop is not woken")
	}
	g := r.EnterEntry(true, nil)
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	g.Complete()
	g.Exit()
	if on != heap.Goroutine() {
		t.Errorf("the callbacks ran on goroutine %#x, want this one, %#x", on, heap.Goroutine())
	}
}

// A look at a runtime that has closed, or whose clock was set anew, does nothing,
// and one that waits keeps no runtime alive.
func TestIdleLooksKeepNothing(t *testing.T) {
	// Serial: forces collections.
	r := newTestRuntime(t, Config{})
	c := newIdleTestClock(r)
	c.run(t, r, idleTestGarbage)
	c.asked()
	r.Close()
	r.ReleaseClosed()
	c.pass()
	if got := c.asked(); len(got) != 0 {
		t.Errorf("a closed runtime asks for looks after %v", got)
	}

	r = newTestRuntime(t, Config{})
	c = newIdleTestClock(r)
	c.run(t, r, idleTestGarbage)
	had := r.heap.MemoryStats()
	r.IdleClock(nil, false)
	c.pass()
	if got := r.heap.MemoryStats(); got.GivenBack != had.GivenBack || len(c.asked()) != 1 {
		t.Error("a look of a clock that was replaced collected or asked for another")
	}

	c, w := func() (*idleTestClock, weak.Pointer[Runtime]) {
		r := newTestRuntime(t, Config{})
		c := newIdleTestClock(r)
		c.run(t, r, idleTestGarbage)
		return c, weak.Make(r)
	}()
	for n := 0; w.Value() != nil; n++ {
		if n == 20 {
			t.Fatal("a look that waits keeps the runtime alive")
		}
		runtime.GC()
	}
	c.asked()
	c.pass()
	if got := c.asked(); len(got) != 0 {
		t.Errorf("a runtime that is gone asks for looks after %v", got)
	}
}

// With the clock a runtime has by itself: it is collected some seconds after its
// last call, no timer or goroutine of it is left then, and a runtime that does
// little is looked at until it has been left alone for two minutes.
func TestIdleByTheClock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newTestRuntime(t, Config{})
		r.IdleClock(func(d time.Duration, f func()) {
			if d != 0 { // which is by what other tests allocate (TestSettledByTheTurns)
				time.AfterFunc(d, f)
			}
		}, false)
		c := &idleTestClock{}
		c.run(t, r, idleTestGarbage)
		had := r.heap.MemoryStats().GivenBack
		stats := func() uint64 {
			r.BeginUse()
			defer r.EndUse()
			return r.heap.MemoryStats().GivenBack - had
		}
		time.Sleep(idleAfter - time.Millisecond)
		synctest.Wait()
		if n := stats(); n != 0 {
			t.Errorf("memory given back %d times too early", n)
		}
		time.Sleep(2*idleAfter + 2*time.Millisecond)
		synctest.Wait()
		if n := stats(); n != 1 {
			t.Errorf("memory given back %d times, want once", n)
		}
		buf := make([]byte, 1<<20)
		all := strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n")
		_, own, _ := strings.Cut(all[0][:strings.IndexByte(all[0], '\n')], "synctest bubble ")
		for _, g := range all {
			if strings.Contains(g, "synctest bubble "+own) && (strings.Contains(g, "lookIdle") || strings.Contains(g, "gopace")) {
				t.Errorf("a goroutine is left:\n%s", g)
			}
		}
		time.Sleep(time.Hour)
		if n := stats(); n != 1 {
			t.Errorf("memory given back %d times in an hour, want once", n)
		}
		r.Close()
		r.ReleaseClosed()
	})
}

// A host that tests with synctest beside other runtimes, or with one that it has made
// before: Go ends the process where a bubble's timer is stopped, or a channel made in a
// bubble is sent on, from another place. So the process's looks at its runtimes are not
// made by a bubble's goroutines, and a runtime that is made in a bubble is looked at by
// that bubble's alone.
func TestIdleBesideABubble(t *testing.T) {
	t.Parallel()
	product := func() *Runtime {
		r := newTestRuntime(t, Config{})
		r.BeginUse()
		r.idle.never, r.idle.after, r.idle.eager = false, nil, false
		r.EndUse()
		return r
	}
	run := func(r *Runtime, src string) {
		if _, err := entryRun(t, r, src); err != nil {
			t.Fatal(err)
		}
	}
	const little = `globalThis.few = 1`
	before, other := product(), product()
	run(before, little)
	run(other, idleTestGarbage)
	if before.idle.timer.Load() == nil || other.idle.timer.Load() == nil {
		t.Error("no timer is known that the runtime's end is to stop")
	}
	synctest.Test(t, func(t *testing.T) {
		run(before, little)
		run(before, idleTestGarbage)
		if turnOver() {
			t.Error("the process's runtimes are looked at by a goroutine of a bubble")
		}
		for _, src := range []string{little, idleTestGarbage} {
			within := product()
			run(within, src)
			resting.mu.Lock()
			if within.idle.listed || within.idle.settles {
				t.Error("a runtime made in a bubble is looked at from elsewhere")
			}
			resting.mu.Unlock()
			within.BeginUse() // the look at it has it in use, from a goroutine of its own
			had := within.heap.MemoryStats().GivenBack
			within.EndUse()
			time.Sleep(2 * idleAfter)
			synctest.Wait()
			within.BeginUse()
			if n := within.heap.MemoryStats().GivenBack - had; n != 1 && src != little {
				t.Errorf("a runtime made in a bubble gives memory back %d times by the bubble's clock, want once", n)
			}
			within.EndUse()
			within.Close()
			within.ReleaseClosed()
		}
	})
	if !turnOver() {
		t.Error("the process's runtimes are not looked at after a turn")
	}
	for _, r := range []*Runtime{before, other} {
		r.Close()
		r.ReleaseClosed()
	}
}

// An entry made within a use of the runtime's, as those that serve a debugger's
// client are, collects as one that is not, also where no stack is read.
func TestEntryWithinAUse(t *testing.T) {
	t.Parallel()
	for _, noScan := range noScanModes {
		t.Run(fmt.Sprintf("noScan=%v", noScan), func(t *testing.T) {
			t.Parallel()
			setTestSwitch(t, func(tc *testConfig) { tc.noStackScan = noScan })
			r := newTestRuntime(t, Config{})
			enter := func() {
				g := r.EnterEntry(true, nil)
				defer g.Exit()
				r.GC()
				g.Complete()
			}
			before := r.heap.MemoryStats().MajorGCs
			enter()
			alone := r.heap.MemoryStats().MajorGCs - before
			r.BeginUse()
			enter()
			r.EndUse()
			// A collection asked for while a mark in steps is open ends that
			// one first: there are more then than were asked for.
			if within := r.heap.MemoryStats().MajorGCs - before - alone; alone == 0 || within == 0 {
				t.Errorf("%d collections within a use, %d in an entry alone", within, alone)
			}
		})
	}
}

// Of the runtimes that rest those are looked at soon whose hosts have dropped values, as
// a cycle of Go's ends, and one that somebody has just then; the others stay as they are,
// and none is kept alive by it.
func TestRestingRuntimesAreLookedThrough(t *testing.T) {
	// Serial: forces collections.
	// No cycle of Go's own ends while they are made: one that a runtime is passed by has it
	// looked at sooner (TestFirstCallMarksNoRealm).
	release := holdCollectorNow(t)
	const n = 24
	var rs [n]*Runtime
	var clocks [n]*idleTestClock
	var kept []*heap.RootCell
	for i := range rs {
		r := newTestRuntime(t, Config{})
		rs[i], clocks[i] = r, newIdleTestClock(r)
		kept = append(kept, r.NewHostRoot(Obj(r.NewObject())))
		if i%3 == 0 {
			r.NewHostRoot(Obj(r.NewObject()))
		}
		clocks[i].run(t, r, `globalThis.few = [1, 2, 3].map(x => ({ x }));`)
		if got := clocks[i].asked(); !slices.Equal(got, []time.Duration{idleLook}) {
			t.Fatalf("asked for looks after %v, want one after %v", got, idleLook)
		}
	}
	release()
	rs[1].BeginUse()
	var asked [n][]time.Duration
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		runtime.GC()
		all := true
		for i := range rs {
			asked[i] = append(asked[i], clocks[i].asked()...)
			all = all && (len(asked[i]) != 0 || i%3 != 0 && i != 1)
		}
		if all || time.Now().After(end) {
			break
		}
	}
	rs[1].EndUse()
	for i, got := range asked {
		var want []time.Duration
		if i%3 == 0 || i == 1 {
			want = []time.Duration{idleDrop}
		}
		if !slices.Equal(got, want) {
			t.Errorf("runtime %d asked for looks after %v, want %v", i, got, want)
		}
	}
	for i, r := range rs {
		if live := r.heap.HostRootsLiveCount(); i != 1 && live != 1 {
			t.Errorf("runtime %d has %d values, want 1", i, live)
		}
	}
	runtime.KeepAlive(kept)

	w := func() weak.Pointer[Runtime] {
		r := newTestRuntime(t, Config{})
		newIdleTestClock(r).run(t, r, `globalThis.few = 1`)
		return weak.Make(r)
	}()
	for n := 0; w.Value() != nil; n++ {
		if n == 20 {
			t.Fatal("a runtime that rests is kept alive")
		}
		runtime.GC()
	}
}

var turnSink []byte

// goTurn has the process allocate until it has had one more turn (gopace.Turns), and waits
// until the runtimes that settle have been looked at for it. use is called at each MB: a
// turn takes 4 at least, so that no two are had without a call between them, though one be
// due as soon as a cycle has found less alive than the last.
func goTurn(t *testing.T, use func()) {
	t.Helper()
	for before := turnsLookedAt(t); gopace.Turns() == before; {
		use()
		turnSink = make([]byte, 1<<20)
	}
	turnSink = nil
	turnsLookedAt(t)
}

// turnsLookedAt counts the turn that is due, if one is, and waits until the runtimes that
// settle have been looked at for it. It returns how many turns there have been.
func turnsLookedAt(t *testing.T) uint64 {
	t.Helper()
	turns := gopace.Turns()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		runtime.GC() // whose end has them looked at
		resting.mu.Lock()
		done := (resting.settling.turns >= turns || len(resting.settling.of) == 0) && !resting.going
		resting.mu.Unlock()
		if done {
			return turns
		}
		if time.Now().After(end) {
			t.Fatal("the runtimes that settle are not looked at")
		}
	}
}

// A runtime that has made garbage is collected once nobody has used it for a whole turn of
// the process's, though idleAfter has not gone by, and not before; one that is used in each
// turn, or that somebody has at each look, is not; and one that is dropped is not kept.
func TestSettledByTheTurns(t *testing.T) {
	// Serial: forces collections, and counts what the process allocates.
	const garbage = `globalThis.last = Array.from({ length: 30000 }, (_, i) => ({ i })); last = 0`
	settles := func() (*Runtime, *idleTestClock) {
		r := newTestRuntime(t, Config{})
		c := newSettlingTestClock(r)
		c.run(t, r, garbage)
		if got := c.asked(); !slices.Equal(got, []time.Duration{idleAfter}) {
			t.Fatalf("asked for looks after %v, want one after %v", got, idleAfter)
		}
		return r, c
	}
	had, hadClock := settles()
	had.BeginUse()
	used, usedClock := settles()
	use := func() { usedClock.run(t, used, `last = {}`) }
	// turn has each runtime that settles looked at for one more turn, or two where one is
	// due already, as after some garbage: used is used before each.
	turn := func() {
		use()
		goTurn(t, use)
		use()
	}
	turns := turnsLookedAt(t) // which looks at the two, so that this turn is no more looked at
	use()
	left, leftClock := settles()
	for range 5 {
		turn()
		if got := leftClock.asked(); len(got) != 0 {
			if n := gopace.Turns() - turns; n < 2 || !slices.Equal(got, []time.Duration{0}) {
				t.Errorf("asked for looks after %v in turn %d, want one at once after a whole turn", got, n)
			}
			break
		}
	}
	made, before := left.heap.TotalAllocatedBytes(), left.heap.MemoryStats()
	leftClock.pass()
	leftClock.alone(t) // where it is in steps
	if s := left.heap.MemoryStats(); s.MajorGCs == before.MajorGCs || s.CommittedHeapBytes >= before.CommittedHeapBytes {
		t.Errorf("%d major collections, %d KB committed after them, of %d; want one that gives back what is dead",
			s.MajorGCs-before.MajorGCs, s.CommittedHeapBytes>>10, before.CommittedHeapBytes>>10)
	}
	if n := left.heap.TotalAllocatedBytes() - made; n != 0 {
		t.Errorf("the collection allocated %d bytes: it would bring the next turn nearer", n)
	}
	for range 3 {
		turn()
	}
	for name, c := range map[string]*idleTestClock{"used in each turn": usedClock, "somebody has": hadClock, "was collected": leftClock} {
		for _, d := range c.asked() {
			if d == 0 {
				t.Errorf("the runtime that %s is to be collected", name)
			}
		}
	}
	had.EndUse()
	for range 3 {
		goTurn(t, func() {})
	}
	if got := hadClock.asked(); !slices.Contains(got, 0) {
		t.Errorf("asked for looks after %v once nobody had the runtime for a turn, want one at once", got)
	}
	runtime.KeepAlive(used)
	runtime.KeepAlive(had)

	w := func() weak.Pointer[Runtime] {
		r, _ := settles()
		return weak.Make(r)
	}()
	for n := 0; w.Value() != nil; n++ {
		if n == 20 {
			t.Fatal("a runtime that settles is kept alive")
		}
		goTurn(t, func() {})
	}
}

// settlers are n runtimes that settle, each with its clock, and a list of them that the test
// alone looks at, in turns of its own.
func settlers(t *testing.T, n int) (rs []*Runtime, clocks []*idleTestClock, l *settlingList) {
	l = &settlingList{}
	for range n {
		r := newTestRuntime(t, Config{})
		c := newIdleTestClock(r)
		c.run(t, r, `globalThis.last = Array.from({ length: 30000 }, (_, i) => ({ i })); last = 0`)
		c.asked()
		rs, clocks = append(rs, r), append(clocks, c)
		l.of = append(l.of, settling{r: weak.Make(r), made: inUse})
	}
	return rs, clocks, l
}

// looked is how many of l's have been looked at in the turn.
func (l *settlingList) looked(turn uint64) (n int) {
	for _, s := range l.of {
		if s.turn == turn {
			n++
		}
	}
	return n
}

// Runtimes that settle are not looked at while Go marks. Those that a mark comes before are in
// the same turn, once it has ended, and they alone; and none is lost that came meanwhile.
func TestSettlingWaitForTheMark(t *testing.T) {
	// Serial: holds the collector, for a look may be in a mark once two cycles have ended.
	defer holdCollectorNow(t)()
	const n = 5
	rs, clocks, l := settlers(t, n)
	never, always := func() bool { return false }, func() bool { return true }
	// order is the runtimes by their places.
	order := func() (at []int) {
		for _, s := range l.of {
			at = append(at, slices.Index(rs, s.r.Value()))
		}
		return at
	}
	l.look(1, always)
	if got := l.looked(1); got != 0 || l.turns != 0 {
		t.Errorf("%d runtimes were looked at while Go marks, and the turn is taken for done: %v", got, l.turns == 1)
	}
	// A mark begins after two looks, and one more runtime comes to settle then.
	more, _, _ := settlers(t, 1)
	looks := 0
	l.look(1, func() bool {
		if looks++; looks == 3 {
			l.of = append(l.of, settling{r: weak.Make(more[0]), made: inUse})
		}
		return looks > 2
	})
	rs = append(rs, more[0])
	if got := l.looked(1); got != 2 || l.turns != 0 {
		t.Errorf("%d runtimes were looked at before the mark, want 2; the turn is taken for done: %v", got, l.turns == 1)
	}
	if got := order(); !slices.Equal(got, []int{0, 1, 2, 3, 4, 5}) {
		t.Errorf("the list has the runtimes %v, want each once", got)
	}
	// One that is looked at twice in a turn would be found at rest.
	looks = 0
	l.look(1, func() bool { looks++; return false })
	if got := l.looked(1); looks != n-1 || got != n+1 || l.turns != 1 {
		t.Errorf("%d looks once the mark has ended, want %d; %d runtimes looked at in all, want %d; the turn is done: %v",
			looks, n-1, got, n+1, l.turns == 1)
	}
	l.look(1, func() bool { t.Error("looked at again in the turn"); return false })
	for i, c := range clocks {
		if got := c.asked(); len(got) != 0 {
			t.Errorf("runtime %d asked for looks after %v in its first turn", i, got)
		}
	}
	l.look(2, never)
	for i, c := range clocks {
		if got := c.asked(); !slices.Equal(got, []time.Duration{0}) {
			t.Errorf("runtime %d asked for looks after %v once a turn has gone by without a use, want one at once", i, got)
		}
	}
	if len(l.of) != 0 {
		t.Errorf("%d runtimes settle that are at rest", len(l.of))
	}
	runtime.KeepAlive(rs)
}

// A look that panics takes none with it but the runtime it was at.
func TestSettlingPastAPanic(t *testing.T) {
	t.Parallel()
	rs, clocks, l := settlers(t, 4)
	l.look(1, func() bool { return false })
	rs[1].idle.after = func(time.Duration, func()) { panic("a look's") }
	func() {
		defer func() {
			if p := recover(); p != "a look's" {
				t.Errorf("the panic is %v", p)
			}
		}()
		l.look(2, func() bool { return false })
	}()
	if len(l.of) != 2 || l.of[0].r.Value() != rs[2] || l.of[1].r.Value() != rs[3] || l.turns == 2 {
		t.Fatalf("%d runtimes are left to be looked at, want the two after it; the turn is taken for done: %v", len(l.of), l.turns == 2)
	}
	l.look(2, func() bool { return false })
	for i, want := range []int{1, 0, 1, 1} {
		if got := clocks[i].asked(); len(got) != want {
			t.Errorf("runtime %d asked for looks after %v, want %d", i, got, want)
		}
	}
	if len(l.of) != 0 || l.turns != 2 {
		t.Errorf("%d runtimes settle yet; the turn is done: %v", len(l.of), l.turns == 2)
	}
	runtime.KeepAlive(rs)
}

// A runtime that is closed settles no more, though its host has it still.
func TestSettlingNotOnceClosed(t *testing.T) {
	t.Parallel()
	rs, clocks, l := settlers(t, 2)
	rs[0].Close()
	rs[0].ReleaseClosed()
	l.look(1, func() bool { return false })
	if len(l.of) != 1 || l.of[0].r.Value() != rs[1] {
		t.Errorf("%d runtimes settle, want the one that is not closed", len(l.of))
	}
	if got := clocks[0].asked(); len(got) != 0 {
		t.Errorf("a closed runtime asked for looks after %v", got)
	}
	runtime.KeepAlive(rs)
}

// goTree is a tree of Go's, by which a mark takes its time.
type goTree struct{ a, b *goTree }

func newGoTree(depth int) *goTree {
	if depth == 0 {
		return &goTree{}
	}
	return &goTree{newGoTree(depth - 1), newGoTree(depth - 1)}
}

// inAMark has Go run a cycle and calls f as it marks. It reports whether it marked still as
// that returned.
func inAMark(f func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.GC()
	}()
	for !gopace.Marks() {
		select {
		case <-done:
			return false
		default:
			runtime.Gosched()
		}
	}
	f()
	marked := gopace.Marks()
	<-done
	return marked
}

// Runtimes that their host has dropped go with Go's next cycle, though a turn ends just as
// that begins to mark and has those that settle looked at.
func TestDroppedGoThoughATurnEnds(t *testing.T) {
	// Serial: forces collections, and holds the collector.
	defer holdCollectorNow(t)()
	own := newGoTree(20)
	const n, rounds = 8, 3
	for done, tries := 0, 0; done < rounds; tries++ {
		if tries == 100*rounds {
			t.Fatalf("%d looks of %d came while Go marked, want %d: the test sees nothing", done, tries, rounds)
		}
		var freed atomic.Int32
		l := func() *settlingList {
			rs, _, l := settlers(t, n)
			for _, r := range rs {
				runtime.AddCleanup(r, func(int) { freed.Add(1) }, 0)
			}
			return l
		}()
		turn, marked := uint64(0), false
		func() {
			beginLook(t)
			var giveBack func()
			turn, giveBack = settleAlone(l)
			defer giveBack()
			marked = inAMark(func() {
				cycleOver() // it is to look once more, and so nobody else begins to
				lookAtRestingOnce()
			})
			l = &settlingList{of: resting.settling.of, turns: turn - 1}
		}()
		if !marked {
			continue
		}
		done++
		// What is found dead Go tells of after the cycle.
		for end := time.Now().Add(20 * time.Second); freed.Load() < n-1 && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		if got := freed.Load(); got < n-1 { // the stack may name one
			t.Fatalf("%d of %d dropped runtimes went with the cycle", got, n)
		}
		l.look(turn, func() bool { return false })
		if len(l.of) > 1 {
			t.Errorf("%d of %d settle yet", len(l.of), n)
		}
	}
	runtime.KeepAlive(own)
}

// Where Go always marks as the runtimes that settle are to be looked at, one that is at rest
// is collected all the same, one that was dropped goes, and neither waits for the others: of
// some of them a look may come between two marks each time.
func TestSettlingWhereGoAlwaysMarks(t *testing.T) {
	// Serial: forces collections, and holds the collector.
	defer holdCollectorNow(t)()
	rs, clocks, l := settlers(t, 3)
	w := func() settling {
		rs, _, l := settlers(t, 1)
		_ = rs
		return l.of[0]
	}()
	l.of = append(l.of, w)
	used := rs[0] // the one that a look comes to between two marks
	passed := func() {
		for had := gopace.Passed(); gopace.Passed() == had; {
			runtime.GC()
			runtime.Gosched()
		}
	}
	const most = 8 // two looks, before each of which two cycles are to be counted, and one may be in the count
	left, firstAt := most+1, uint64(0)
	for cycle := range most {
		clocks[0].run(t, used, `last = {}`)
		looks := 0
		l.look(uint64(cycle+1), func() bool { looks++; return looks > 1 })
		if len(l.of) == 1 {
			left = cycle
			break
		}
		if firstAt == 0 && l.looked(uint64(cycle+1)) > 1 {
			firstAt = gopace.Passed()
		}
		passed()
	}
	if left > most {
		t.Fatalf("%d runtimes settle yet after %d cycles, each of which marked as they were to be looked at", len(l.of), most)
	}
	t.Logf("at rest after %d cycles", left)
	if n := gopace.Passed() - firstAt; n < 2 { // one that had been dropped since would be kept by each
		t.Errorf("looked at again in a mark after %d cycles, want 2", n)
	}
	for i, c := range clocks {
		want := []time.Duration{0}
		if i == 0 {
			want = nil
		}
		got := slices.DeleteFunc(c.asked(), func(d time.Duration) bool { return d != 0 })
		if !slices.Equal(got, want) {
			t.Errorf("runtime %d asked for looks after %v, want %v", i, got, want)
		}
	}
	runtime.KeepAlive(rs)
	for n := 0; w.r.Value() != nil; n++ {
		if n == 20 {
			t.Fatal("a dropped runtime is kept alive")
		}
		runtime.GC()
	}
}

// TestDroppedGoThoughCyclesMeet: a cycle that began to mark as Go told of the one before is
// told of as it ends. A host drops what it had of a runtime that is at rest and has Go run a
// cycle, with another goroutine's just before; no other comes, and no clock has the runtime
// looked at before some are found, as where its host has left it alone for minutes. And no
// cycle is counted twice.
func TestDroppedGoThoughCyclesMeet(t *testing.T) {
	// Serial: forces collections, and holds the collector.
	defer holdCollectorNow(t)()
	cycles := func() uint64 { n, _, _ := gopace.Now(); return n }
	began := cycles()
	first := gopace.Passed()
	rounds, apart := 300, []time.Duration{0, 50 * time.Microsecond, 200 * time.Microsecond, time.Millisecond, 2 * time.Millisecond}
	if testing.Short() {
		rounds = 60
	}
	left, long, clocked := 0, 0, 0
	for i := range rounds {
		r := newTestRuntime(t, Config{}) // one that has been looked at waits for its clock
		var clocks atomic.Int32
		r.IdleClock(func(d time.Duration, f func()) {
			if d == idleDrop { // some have been found, and the rest are for this look
				clocks.Add(1)
				go func() { f(); clocks.Add(-1) }()
			}
		}, false)
		// held is how many the heap has, once nobody looks.
		held := func() int {
			for ; ; time.Sleep(50 * time.Microsecond) {
				resting.mu.Lock()
				if !resting.going && clocks.Load() == 0 {
					defer resting.mu.Unlock()
					return r.heap.HostRootsLiveCount()
				}
				resting.mu.Unlock()
			}
		}
		if _, err := entryRun(t, r, `globalThis.few = 1`); err != nil {
			t.Fatal(err)
		}
		live := held()
		func() {
			r.BeginUse()
			defer r.EndUse()
			for range 2000 {
				r.NewHostRoot(Obj(r.NewPlainObject()))
			}
		}()
		if r.idle.rest.Load() == nil {
			clocked++ // it is to be collected once its clock says so, which here never does
			r.Close()
			r.ReleaseClosed()
			continue
		}
		other := make(chan struct{})
		go func() {
			defer close(other)
			runtime.GC()
		}()
		time.Sleep(apart[i%len(apart)])
		runtime.GC()
		<-other
		start := time.Now()
		for held() > live+20 && time.Since(start) < 2*time.Second {
			time.Sleep(50 * time.Microsecond)
		}
		if n := held() - live; n > 20 { // the stack may name some
			left++
			long = n
		}
		r.Close()
		r.ReleaseClosed()
		// One that had ended before may have been counted since.
		if n, most := gopace.Passed()-first, cycles()-began+1; n > most {
			t.Fatalf("%d cycles counted of %d", n, most)
		}
		if left == 3 {
			t.Fatalf("%d of 2000 dropped values are left two seconds after the host's cycle in 3 of %d rounds", long, i+1)
		}
	}
	if clocked > rounds/10 {
		t.Errorf("%d of %d runtimes were not at rest", clocked, rounds)
	}
	if left != 0 {
		t.Errorf("%d of 2000 dropped values are left two seconds after the host's cycle in %d of %d rounds", long, left, rounds)
	}
}

// TestRestWakesForNoMark: what looks for the end of a mark wakes the process no more once
// that is over, whether its runtimes are at rest or closed meanwhile, and not at all for a
// cycle by itself.
func TestRestWakesForNoMark(t *testing.T) {
	// Serial: forces collections, and counts the process's looks.
	defer holdCollectorNow(t)()
	still := func(when string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); ; {
			was := gopace.MissedLooks()
			time.Sleep(100 * time.Millisecond)
			if gopace.MissedLooks() == was {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("%s: the process wakes without end", when)
			}
		}
		was := gopace.MissedLooks()
		time.Sleep(500 * time.Millisecond)
		if n := gopace.MissedLooks() - was; n != 0 {
			t.Errorf("%s: the process woke %d times at rest", when, n)
		}
	}
	still("before")
	var rs []*Runtime
	for range 20 {
		r := newTestRuntime(t, Config{})
		r.IdleClock(func(time.Duration, func()) {}, false)
		if _, err := entryRun(t, r, `globalThis.few = 1`); err != nil {
			t.Fatal(err)
		}
		rs = append(rs, r)
	}
	was := gopace.MissedLooks()
	for range 20 {
		had := gopace.Passed()
		for runtime.GC(); gopace.Passed() == had; {
			runtime.Gosched()
		}
		time.Sleep(5 * time.Millisecond) // who counts it makes the next one's object yet
	}
	if n := gopace.MissedLooks() - was; n > 5 { // a busy machine may bring two together
		t.Errorf("the process woke %d times for 20 cycles one after another", n)
	}
	for range 100 {
		other := make(chan struct{})
		go func() {
			defer close(other)
			runtime.GC()
		}()
		time.Sleep(200 * time.Microsecond)
		runtime.GC()
		<-other
	}
	n := gopace.MissedLooks() - was
	if t.Logf("%d looks for 100 pairs of cycles", n); n == 0 {
		t.Error("no cycle began to mark as another was told of: the test sees nothing")
	}
	still("with the runtimes at rest")
	go runtime.GC()
	time.Sleep(200 * time.Microsecond)
	runtime.GC()
	for _, r := range rs {
		r.Close()
		r.ReleaseClosed()
	}
	still("with the runtimes closed")
}

// droppedObject makes an object, lets go of it, and returns how many cycles were counted then.
//
//go:noinline
func droppedObject() (w weak.Pointer[[4]uint64], passed uint64) {
	w = weak.Make(new([4]uint64))
	return w, gopace.Passed()
}

// readAgain reads the object, which keeps it for a mark that is under way, lets go of it,
// and returns how many cycles were counted then.
//
//go:noinline
func readAgain(w weak.Pointer[[4]uint64]) (passed uint64) {
	sinkWord = w.Value() != nil
	return gopace.Passed()
}

var sinkWord bool

// TestTwoCountsHoldAMark: what was let go of, or last read by its weak pointer, as n cycles
// were counted is dead once two more are, those among them that are counted as they end and
// not as their object is found dead: what heap.Looks goes by. Cycles come in pairs, so that
// one marks as the other is told of. It runs in a process of its own in which Go stops a
// goroutine at its calls alone. Where one is stopped anywhere, Go takes each word of its
// last frame for a pointer, those that an earlier call left there too, and what such a word
// names lives for one cycle more, here once in some hundred thousand objects: that is the
// stopped frame's doing, and says nothing of the count.
func TestTwoCountsHoldAMark(t *testing.T) {
	// Serial: forces collections.
	least := uint64(200)
	switch os.Getenv(droppedChild) {
	case "":
		child := "long"
		if testing.Short() {
			child = "short"
		}
		runAlone(t, t.Name(), child, "GODEBUG="+strings.TrimPrefix(os.Getenv("GODEBUG")+",asyncpreemptoff=1", ","))
		return
	case "short":
		least = 100
	}
	defer holdCollectorNow(t)()
	r := newTestRuntime(t, Config{}) // whose heap has every cycle told of
	stop, wg := make(chan struct{}), sync.WaitGroup{}
	for g := range 2 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					runtime.GC()
					time.Sleep(time.Duration((i*(3+4*g))%7) * 100 * time.Microsecond)
				}
			}
		})
	}
	type object struct {
		w      weak.Pointer[[4]uint64]
		passed uint64
		again  bool
	}
	var held []object
	seen, was := 0, gopace.MissedLooks()
	for end := time.Now().Add(20 * time.Second); gopace.MissedLooks()-was < least && time.Now().Before(end); runtime.Gosched() {
		if len(held) < 5000 {
			w, passed := droppedObject()
			held = append(held, object{w, passed, false})
		}
		now, left := gopace.Passed(), held[:0]
		for _, o := range held {
			switch {
			case now >= o.passed+2:
				if seen++; o.w.Value() != nil {
					t.Errorf("an object lives that was let go of (read again: %v) as %d cycles were counted, and now %d are", o.again, o.passed, now)
				}
			case now == o.passed+1 && !o.again && len(left)%2 == 0:
				left = append(left, object{o.w, readAgain(o.w), true})
			default:
				left = append(left, o)
			}
		}
		held = left
	}
	close(stop)
	wg.Wait()
	if n := gopace.MissedLooks() - was; n == 0 || seen == 0 {
		t.Errorf("%d looks for a mark's end, %d objects: the test sees nothing", n, seen)
	} else {
		t.Logf("%d looks for a mark's end, %d objects", n, seen)
	}
	runtime.KeepAlive(r)
}

// TestToldTwiceAtOnce: who is told of cycles is told of two at once, by a timer's goroutine
// beside Go's for cleanups, as runtimes come to rest, are dropped and are closed.
func TestToldTwiceAtOnce(t *testing.T) {
	// Serial: forces collections, and has the process's looks begin.
	defer holdCollectorNow(t)()
	stop, wg := make(chan struct{}), sync.WaitGroup{}
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					cycleOver()
					time.Sleep(50 * time.Microsecond)
				}
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					runtime.GC()
					time.Sleep(200 * time.Microsecond)
				}
			}
		})
	}
	for i := range 30 {
		r := newTestRuntime(t, Config{})
		if _, err := entryRun(t, r, `globalThis.few = Array.from({ length: 50 }, (_, i) => ({ i }))`); err != nil {
			t.Error(err)
		}
		time.Sleep(time.Millisecond)
		if i%3 != 0 {
			r.Close()
			r.ReleaseClosed()
		}
	}
	close(stop)
	wg.Wait()
}

// TestCycleAmidALook: a cycle that ends while the resting runtimes are looked through for the
// one before, which may have stopped as this one began to mark, has them looked through once
// more.
func TestCycleAmidALook(t *testing.T) {
	// Serial: has the process's look as it is amid one.
	defer holdCollectorNow(t)()
	r := newTestRuntime(t, Config{})
	r.IdleClock(func(time.Duration, func()) {}, false)
	if _, err := entryRun(t, r, `globalThis.few = 1`); err != nil {
		t.Fatal(err)
	}
	beginLook(t)
	if !cycleOver() {
		t.Error("no runtime is at rest")
	}
	if !lookAtRestingOnce() {
		t.Error("the look ends though another cycle has")
	}
	if lookAtRestingOnce() {
		t.Error("the look goes on though no other cycle has ended")
	}
	runtime.KeepAlive(r)
}

// beginLook begins the process's look for the test to go on with, once there is none.
func beginLook(t *testing.T) {
	for free := false; !free; runtime.Gosched() {
		resting.mu.Lock()
		if free = !resting.going; free && !looksBegin() {
			t.Error("a look is to begin amid none")
		}
		resting.mu.Unlock()
	}
}

// endLook has the process's look that the test has begun end, and returns how many it was
// to have follow.
func endLook(t *testing.T) (looks int) {
	for lookAtRestingOnce() {
		if looks++; looks == 3 { // the last cycle before the hold may be told of only now
			t.Fatal("the look goes on for ever")
		}
	}
	return looks
}

// settleAlone has the runtimes of l, as if none had been looked at in the process's turn, be
// all that its looks have, until the test gives it back its lists. That also ends the look,
// which the test has begun, where the test has not. The test holds the collector, so that no
// turn ends.
func settleAlone(l *settlingList) (turn uint64, giveBack func()) {
	turn = gopace.Turns()
	for i := range l.of {
		l.of[i].turn = turn - 1
	}
	resting.mu.Lock()
	defer resting.mu.Unlock()
	list, settling := resting.list, resting.settling
	resting.list, resting.settling = nil, settlingList{of: l.of, turns: turn - 1}
	return turn, func() {
		resting.mu.Lock()
		defer resting.mu.Unlock()
		resting.settling.of = nil
		for resting.going {
			resting.mu.Unlock()
			lookAtRestingOnce()
			resting.mu.Lock()
		}
		resting.list, resting.settling = append(list, resting.list...), settling
	}
}

// TestCycleAmidTheSettling: a cycle that ends while the runtimes that settle are looked
// through, which the look has taken off their list, is not lost where no other runtime is at
// rest. One that the cycle's mark came before has nothing else to wait for in the turn.
func TestCycleAmidTheSettling(t *testing.T) {
	// Serial: has the process's look as it is amid one, and its lists.
	defer holdCollectorNow(t)() // and no turn ends
	rs, _, l := settlers(t, 1)
	beginLook(t)
	turn, giveBack := settleAlone(l)
	defer giveBack()
	resting.settling.look(turn, func() bool {
		if !cycleOver() {
			t.Error("nobody waits for a cycle that ends amid the look")
		}
		return true
	})
	if got := resting.settling.looked(turn); got != 0 {
		t.Error("the runtime was looked at while Go marks")
	}
	if !lookAtRestingOnce() {
		t.Error("the look ends though a cycle has")
	}
	if got := resting.settling.looked(turn); got != 1 || resting.settling.turns != turn {
		t.Errorf("%d runtimes were looked at once the mark had ended, want 1; the turn is done: %v", got, resting.settling.turns == turn)
	}
	// One that ends amid a look at nobody has one more follow, and the next is told to nobody.
	resting.mu.Lock()
	resting.settling.of = nil
	resting.mu.Unlock()
	if !cycleOver() {
		t.Error("a cycle that ends amid a look is told to nobody")
	}
	if endLook(t) == 0 {
		t.Error("the look ends though a cycle has amid it")
	}
	if cycleOver() {
		t.Error("with no runtime at rest the next cycle is to be told of")
	}
	runtime.KeepAlive(rs)
}

// TestNeverLookedAt: a runtime that is not to be looked at is left alone as Go's cycles end
// too, for a test that collects by its heap to be the only one there.
func TestNeverLookedAt(t *testing.T) {
	// Serial: forces collections.
	// No cycle of Go's ends but the test's own: the host's next value tells of one amid them.
	defer holdCollectorNow(t)()
	r := newTestRuntime(t, Config{})
	r.IdleClock(nil, false)
	if _, err := entryRun(t, r, `1`); err != nil {
		t.Fatal(err)
	}
	const n = 100
	live := r.heap.HostRootsLiveCount()
	for range n {
		r.NewHostRoot(Obj(r.NewObject()))
	}
	for range 4 {
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if got := r.heap.HostRootsLiveCount() - live; got != n {
		t.Errorf("%d of %d dropped values are left, though nobody has looked for them", got, n)
	}
}

// A look whose time comes once the runtime is never to be looked at any more changes
// nothing of the heap, which a test collects by then without having the runtime.
func TestLateLookLeavesTheHeapAlone(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	r.idle.shuts = true
	c := newIdleTestClock(r)
	c.run(t, r, `globalThis.few = 1`)
	r.IdleClock(nil, false)
	r.heap.Open() // as the test's own work leaves it
	c.pass()
	if r.idle.use.Load() != useShut {
		t.Error("the look has kept the runtime")
	}
	r.NewPlainObject() // panics in a heap that is shut
	r.takeToClose()
	r.idle.shuts = false
	r.giveUp()
}
