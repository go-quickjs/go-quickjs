package vm

import (
	"fmt"
	"math"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// TestHeapBridgeLifecycle verifies that every vm.Runtime initializes a live
// engine heap, keeps EntryGuard's noGC depth synchronized with heap.NoGC(), defers heap unmapping while inside nested
// entries until the outermost Exit, and unmaps the heap exactly once even if
// ReleaseClosed is invoked multiple times.
func TestHeapBridgeLifecycle(t *testing.T) {
	t.Parallel()

	r1 := newTestRuntime(t, Config{})
	r2 := newTestRuntime(t, Config{})
	if r1.Heap() == nil || r2.Heap() == nil {
		t.Fatal("expected non-nil engine heap on new Runtime")
	}
	if r1.HeapClosed() || r1.HeapUnmapCount() != 0 {
		t.Fatalf("new runtime heap closed=%v unmaps=%d, want false/0", r1.HeapClosed(), r1.HeapUnmapCount())
	}

	// Unaudited entry increments both the runtime's noGC and Heap.NoGC; audited leaves them unchanged.
	gOuter := r1.EnterEntry(false, nil)
	if r1.noGC != 1 || r1.Heap().NoGC() != 1 {
		t.Fatalf("after unaudited entry: rt.NoGC=%d heap.NoGC=%d, want 1/1", r1.noGC, r1.Heap().NoGC())
	}
	gInner := r1.EnterEntry(true, nil)
	if r1.noGC != 1 || r1.Heap().NoGC() != 1 {
		t.Fatalf("after audited entry: rt.NoGC=%d heap.NoGC=%d, want 1/1", r1.noGC, r1.Heap().NoGC())
	}

	// Closing inside an active entry defers unmapping until the outermost Exit.
	r1.Close()
	r1.ReleaseClosed()
	if r1.HeapClosed() || r1.HeapUnmapCount() != 0 {
		t.Fatalf("heap unmapped prematurely while inside entry: closed=%v unmaps=%d", r1.HeapClosed(), r1.HeapUnmapCount())
	}
	gInner.Complete()
	gInner.Exit()
	if r1.HeapClosed() || r1.HeapUnmapCount() != 0 {
		t.Fatalf("heap unmapped prematurely after inner exit: closed=%v unmaps=%d", r1.HeapClosed(), r1.HeapUnmapCount())
	}
	gOuter.Complete()
	gOuter.Exit()

	if !r1.HeapClosed() || r1.HeapUnmapCount() != 1 {
		t.Fatalf("after outermost exit: closed=%v unmaps=%d, want true/1", r1.HeapClosed(), r1.HeapUnmapCount())
	}
	if r1.noGC != 0 || r1.Heap().NoGC() != 0 {
		t.Fatalf("after outermost exit: rt.NoGC=%d heap.NoGC=%d, want 0/0", r1.noGC, r1.Heap().NoGC())
	}

	// Second ReleaseClosed must be a no-op (still exactly 1 unmap).
	r1.ReleaseClosed()
	if r1.HeapUnmapCount() != 1 {
		t.Fatalf("second ReleaseClosed unmap count = %d, want 1", r1.HeapUnmapCount())
	}

	r2.Close()
	r2.ReleaseClosed()
	if !r2.HeapClosed() || r2.HeapUnmapCount() != 1 {
		t.Fatalf("r2 after close: closed=%v unmaps=%d, want true/1", r2.HeapClosed(), r2.HeapUnmapCount())
	}
}

// TestHeapBridgeAbnormalUnwind verifies that both a Go panic and
// runtime.Goexit inside an active EntryGuard unwind noGC on both Runtime and
// Heap and end the runtime's script for good, and that its release then
// unmaps the engine heap exactly once.
func TestHeapBridgeAbnormalUnwind(t *testing.T) {
	t.Parallel()

	t.Run("Panic", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			g := r.EnterEntry(false, nil)
			defer g.Exit()
			if r.Heap().NoGC() != 1 {
				t.Fatalf("heap.NoGC inside entry = %d, want 1", r.Heap().NoGC())
			}
			panic("boom")
		}()
		if recovered != "boom" {
			t.Fatalf("recovered = %v, want boom", recovered)
		}
		if r.noGC != 0 || r.Heap().NoGC() != 0 {
			t.Fatalf("after panic: rt.NoGC=%d heap.NoGC=%d, want 0/0", r.noGC, r.Heap().NoGC())
		}
		if _, err := r.Run(compileForTest(t, "1")); err != ErrUnwound {
			t.Errorf("after panic a script ends with %v, want ErrUnwound", err)
		}
		checkCollectsNoMore(t, r)
		r.Close()
		r.ReleaseClosed()
		if !r.AbnormalClosed() || !r.HeapClosed() || r.HeapUnmapCount() != 1 {
			t.Fatalf("after panic: abnormal=%v closed=%v unmaps=%d", r.AbnormalClosed(), r.HeapClosed(), r.HeapUnmapCount())
		}
	})

	t.Run("Goexit", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			g := r.EnterEntry(false, nil)
			defer g.Exit()
			runtime.Goexit()
		}()
		<-done
		if r.noGC != 0 || r.Heap().NoGC() != 0 {
			t.Fatalf("after Goexit: rt.NoGC=%d heap.NoGC=%d, want 0/0", r.noGC, r.Heap().NoGC())
		}
		if _, err := r.Run(compileForTest(t, "1")); err != ErrUnwound {
			t.Errorf("after Goexit a script ends with %v, want ErrUnwound", err)
		}
		checkCollectsNoMore(t, r)
		r.Close()
		r.ReleaseClosed()
		if !r.AbnormalClosed() || !r.HeapClosed() || r.HeapUnmapCount() != 1 {
			t.Fatalf("after Goexit: abnormal=%v closed=%v unmaps=%d", r.AbnormalClosed(), r.HeapClosed(), r.HeapUnmapCount())
		}
	})
}

// checkCollectsNoMore holds that nothing collects r's heap once a panic went
// through its script: the frames left there cannot be walked.
func checkCollectsNoMore(t *testing.T, r *Runtime) {
	t.Helper()
	before := r.Heap().MemoryStats()
	r.GC()
	r.PollGoGC()
	r.heap.RequestMajorGC()
	r.safepointGC()
	if after := r.Heap().MemoryStats(); after.MajorGCs != before.MajorGCs || after.MinorGCs != before.MinorGCs {
		t.Errorf("collections after a panic: %d major, %d minor, want none",
			after.MajorGCs-before.MajorGCs, after.MinorGCs-before.MinorGCs)
	}
}

// TestFirstCallMarksNoRealm has a cycle of Go's that is not the host's pass between the
// making of a runtime and its first call: no major collection comes of it, which would mark
// the realm alone. One comes of the next once the script has made as much as the realm is,
// and one of a cycle that the host has Go run, whatever was made. A runtime that had made
// anything as it heard of the cycle is to be looked at once it is left alone, and is collected
// then.
func TestFirstCallMarksNoRealm(t *testing.T) {
	// Serial: forces collections, and counts Go's cycles.
	release := holdCollectorNow(t) // no cycle asked for before is under way
	// None of Go's own comes beside one that is asked for here: what follows the two is
	// taken for the host's (gopace.HostCycles).
	paceCollector(t, 10000)
	runtime.GC() // one that has begun is over
	release()
	heard := func(r *Runtime, gc func()) {
		t.Helper()
		for tries := 0; ; tries++ {
			armed := r.goGCCanary
			gc()
			if r.PollGoGC(); r.goGCCanary != armed {
				return
			}
			if tries == 20 {
				t.Fatal("no poll has heard of a cycle")
			}
		}
	}
	ours := func() {
		done := make(chan struct{})
		for !gopace.Collect(runtime.GC, func() { close(done) }) {
			runtime.Gosched()
		}
		<-done
	}
	majors := func(r *Runtime) uint64 { return r.Heap().MemoryStats().MajorGCs }
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			continue
		}
		// No collection is made but what the heap asks for, whatever the process's settings.
		checks := heapChecksDefault
		checks.Stress, checks.Every = 0, 0
		cfg := Config{JIT: jit, test: &testConfig{heapChecks: &checks, heapSteps: &heap.StepMode{On: true}}}
		r := newTestRuntime(t, cfg)
		heard(r, ours)
		if n := majors(r); n != 0 {
			t.Errorf("JIT %v: %d major collections before the first call, want none", jit, n)
		}
		if _, err := r.Run(compileForTest(t, `for (let i = 0; i < 20000; i++) globalThis.last = [i, i]`)); err != nil {
			t.Fatal(err)
		}
		if n := majors(r); n != 0 {
			t.Fatalf("JIT %v: the script made %d major collections of its own, want none", jit, n)
		}
		heard(r, ours)
		if n := majors(r); n != 1 {
			t.Errorf("JIT %v: %d major collections once the script has made more than the realm is, want 1", jit, n)
		}
		r = newTestRuntime(t, cfg)
		heard(r, runtime.GC)
		if n := majors(r); n != 1 {
			t.Errorf("JIT %v: %d major collections after a cycle that the host had Go run, want 1", jit, n)
		}
		for _, made := range []bool{false, true} {
			r, want := newTestRuntime(t, cfg), idleLook
			c := newIdleTestClock(r)
			if made {
				want = idleAfter
				r.NewHostRoot(Obj(r.NewObject()))
			}
			heard(r, ours)
			c.run(t, r, `globalThis.few = [1, 2, 3].map(x => ({ x }))`)
			if got, n := c.asked(), majors(r); n != 0 || !slices.Equal(got, []time.Duration{want}) {
				t.Errorf("JIT %v, an object made before the cycle %v: the first call makes %d major collections and asks for looks after %v, want none and one after %v",
					jit, made, n, got, want)
			}
			if !made {
				continue
			}
			c.pass()
			if got, n := c.asked(), majors(r); n != 1 || len(got) != 0 {
				t.Errorf("JIT %v: the look makes %d major collections and asks for looks after %v, want 1 and none", jit, n, got)
			}
		}
	}
}

// notSmallHeap is a script that keeps more than the 4 MiB up to which a heap is
// collected at each cycle of Go's (heap.AfterGoCycle), and less than the 16 a
// heap collects itself at.
const notSmallHeap = `var keep = []; for (var i = 0; i < 100000; i++) keep.push([i, i]);
`

// TestGoCyclesMakeNoMajorCollection has Go's collector run between the turns
// of a script whose heap is not small and has nothing to collect for: each
// gives back the slots of what the host has dropped, and none has the engine's
// heap collected, which marked all of it on the script's thread, however large,
// at the next call into a runtime whose host allocates much. What a slot alone
// held goes with the next major collection the heap makes.
func TestGoCyclesMakeNoMajorCollection(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	r := newTestRuntime(t, Config{})
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(notSmallHeap + `var held = { a: [1, 2, 3] }, ref = new WeakRef(held)`)
	r.heap.CollectMajor()
	slots := r.heap.HostRootsLiveCount()
	root := r.heap.NewHostRoot(run(`held`).HeapValue())
	run(`held = null`)
	if got := r.heap.HostRootsLiveCount(); got != slots+1 {
		t.Fatalf("%d slots with one more value the host has, %d before", got, slots)
	}
	runtime.KeepAlive(root)
	majors := r.heap.MemoryStats().MajorGCs
	for range 3 {
		runtime.GC()
		run(`0`)
	}
	for range 100 {
		r.goGCCanary = weak.Pointer[[4]uint64]{} // as a cycle of Go's leaves it
		run(`0`)
	}
	if got := r.heap.MemoryStats().MajorGCs; got != majors {
		countErrorf(t, "%d major collections for cycles of Go's collector, want none", got-majors)
	}
	if got := r.heap.HostRootsLiveCount(); got != slots {
		t.Errorf("%d slots after the host dropped its value, want %d", got, slots)
	}
	r.GC()
	if v := run(`ref.deref()`); !v.IsUndefined() {
		t.Error("a major collection kept what only the dropped value held")
	}
}

// TestCollectedInATurnThatRunsOn has a script go on in one loop that allocates
// nothing. Its heap is collected there two minutes after the last time, as it
// would be between turns. A cycle of Go's, which has a small heap collected as
// the next turn starts, does not interrupt this one.
func TestCollectedInATurnThatRunsOn(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, tc := range []struct {
		name, heap string
		meanwhile  func(r *Runtime)
		want       uint64
	}{
		{"nothing", notSmallHeap, func(*Runtime) {}, 0},
		{"a cycle of Go's", ``, func(*Runtime) { runtime.GC() }, 0},
		{"two minutes", notSmallHeap, func(r *Runtime) { r.heap.AgeForTest(2 * time.Minute) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			r := newTestRuntime(t, Config{})
			if !r.heap.ScansStack() {
				t.Skip("no collection under a test's own function, which may hold what it likes (mayCollect)")
			}
			var at uint64
			define := func(name string, f func()) {
				r.objSetOwnRaw(r.global, r.atoms.intern(name), r.NewFunction(name, 0, func(*Runtime, Value, []Value) (Value, error) {
					f()
					return Undefined, nil
				}), propDefault)
			}
			define("meanwhile", func() {
				collectBelow(r, r.heap.CollectMajor)
				at = r.heap.MemoryStats().MajorGCs
				tc.meanwhile(r)
			})
			var got uint64
			define("majors", func() { got = r.heap.MemoryStats().MajorGCs - at })
			// A mark in steps ends within 11 of them here, and in 78 under the race
			// detector, for which alone the loop is as long.
			if _, err := r.Run(compileForTest(t, tc.heap+`
				function spin() { let n = 0; for (let i = 0; i < 3e6; i++) n += i & 3; return n; }
				meanwhile(); spin(); majors();`)); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				countErrorf(t, "%d major collections in the loop, want %d", got, tc.want)
			}
		})
	}
}

// TestCollectedPastACanaryAWaitingFrameKeeps has a host run a script that leaves garbage,
// and then wait in one frame, in which lies a word that is the address of the canary, as one
// left on the stack is that nothing has written over. Go preempts the host there as it marks,
// and takes the word for a pointer. The small heap is collected all the same, at the first
// poll with two cycles counted since the canary was made. Where only a canary's death tells
// of a cycle it is not collected at all while the host goes on so.
func TestCollectedPastACanaryAWaitingFrameKeeps(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	holdCollector(t) // no cycle but those
	// The script makes no major collection by itself, whatever the process's settings: each is
	// the one that a poll was told to make.
	checks := heapChecksDefault
	checks.Stress, checks.Every = 0, 0
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &checks, heapSteps: &heap.StepMode{On: true}}})
	r.armGoGCCanary() // it sees the cycles forced here, held or not
	garbage := compileForTest(t, `for (let i = 0; i < 20000; i++) ({ i, next: [i] }); 0`)
	run := func() (majors uint64) {
		t.Helper()
		was := r.heap.MemoryStats().MajorGCs
		if _, err := r.Run(garbage); err != nil {
			t.Fatal(err)
		}
		return r.heap.MemoryStats().MajorGCs - was
	}
	run()
	for round := range 3 {
		armed := gopace.Passed()
		for {
			canary := r.goGCCanary
			var begin, done atomic.Bool
			go func() {
				for !begin.Load() {
					runtime.Gosched()
				}
				for was := gopace.Passed(); gopace.Passed() == was; {
					runtime.GC()
					runtime.Gosched() // for the goroutine that counts it
				}
				done.Store(true)
			}()
			waitWithWord(uintptr(unsafe.Pointer(canary.Value())), &begin, &done)
			if canary.Value() == nil && !raceDetector { // whose Load is a call, where Go knows a word from a pointer
				t.Fatal("the word in the waiting frame did not keep the canary")
			}
			counted := gopace.Passed() - armed
			if majors := run(); majors != 0 {
				if majors != 1 {
					t.Errorf("round %d: %d major collections at one poll", round, majors)
				}
				break
			}
			if counted >= 2 {
				t.Fatalf("round %d: no major collection with %d cycles counted since the canary was made", round, counted)
			}
		}
	}
}

// waitWithWord waits for done in one frame that holds word, and calls nothing.
//
//go:noinline
func waitWithWord(word uintptr, begin, done *atomic.Bool) {
	words := [4]uintptr{word, word, word, word}
	begin.Store(true)
	n := 0
	for !done.Load() {
		n++
	}
	keptWord = words[n&3]
}

// keptWord has waitWithWord's words be read once it has waited.
var keptWord uintptr

// TestGoCycleIsSeenPastAKeptCanary has something keep each canary, as a word left on the
// stack of the goroutine that polls may. A cycle of Go's is told of once two are counted
// since the last that was, no later, and from then on each as it is counted; so is each once
// nothing keeps them. In all, polls are told no more often than cycles have ended: none
// twice of one, as a canary dies whose cycle was told of already.
func TestGoCycleIsSeenPastAKeptCanary(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, values := range []int{0, 1} {
		t.Run(fmt.Sprintf("values=%d", values), func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			holdCollector(t) // no cycle but those
			// Go's alone: its collector's cycles are counted.
			ended := func() int {
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				return int(m.NumGC)
			}
			began := ended()
			r := newTestRuntime(t, Config{})
			r.armGoGCCanary() // it sees the cycles forced here, held or not
			var held []*heap.RootCell
			for range values {
				held = append(held, r.heap.NewHostRoot(Undefined.HeapValue()))
			}
			var canary *[4]uint64
			keep, all, late := true, 0, 0
			// step has cycles run until one more is counted, and polls. It returns how
			// many are counted before the polls and after, and how many of those were
			// told.
			step := func() (before, after uint64, told int) {
				for was := gopace.Passed(); nativeWB.enabled || gopace.Passed() == was; {
					runtime.GC()
					runtime.Gosched() // for the goroutine that counts it
				}
				before = gopace.Passed()
				for range 5 {
					last := r.goGCCanary
					r.PollGoGC()
					if r.goGCCanary != last {
						told++
					}
					if keep {
						canary = r.goGCCanary.Value()
					}
				}
				all += told
				return before, gopace.Passed(), told
			}
			_, seen, _ := step() // that of the runtime's making
			for range 3 {
				if keep, canary = true, r.goGCCanary.Value(); canary == nil {
					t.Fatal("no canary after a poll")
				}
				for told := 0; told == 0; {
					var before uint64
					if before, _, told = step(); told == 0 {
						if late++; before >= seen+2 {
							t.Fatalf("the canary kept, no poll was told with %d cycles counted since the last that was", before-seen)
						}
					}
				}
				for i := range 6 {
					if keep = i < 3; !keep {
						runtime.KeepAlive(canary)
						canary = nil
					}
					var told int
					if _, seen, told = step(); told == 0 {
						t.Errorf("cycle %d after the first told, canaries kept %v: no poll was told", i+1, keep)
					}
				}
			}
			if n := ended() - began; all > n {
				t.Errorf("polls were told %d times of %d cycles", all, n)
			}
			if n := r.heap.HostRootsLiveCount(); n != values {
				t.Errorf("%d slots in use, want %d", n, values)
			}
			t.Logf("polls were told %d times of %d cycles, and %d times of one as the next was counted", all, ended()-began, late)
			runtime.KeepAlive(held)
		})
	}
}

// TestCountedCycleLeavesAMarkOpen has the canaries kept, so that each cycle of Go's is told
// of by the count. The first a poll hears of has a mark in steps opened for what the host
// dropped, and the next, heard of while that is open, leaves it open: the poll makes a step
// of it, and neither ends it nor begins another.
func TestCountedCycleLeavesAMarkOpen(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	holdCollector(t) // no cycle but those
	var now time.Duration
	// By this clock a step's time is up after the least it scans, a small part of the heap.
	clock := func() time.Duration { now += time.Millisecond; return now }
	r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{Clock: clock}, test: &testConfig{
		heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{On: true, Small: true}}})
	if _, err := r.Run(compileForTest(t, `var kept = []; for (let i = 0; i < 40000; i++) kept.push([i])`)); err != nil {
		t.Fatal(err)
	}
	r.heap.CollectMajor()
	was := r.heap.Steps()
	r.armGoGCCanary() // it sees the cycles forced here, held or not
	for i, mark := range []string{"no mark open", "one open"} {
		canary := r.goGCCanary.Value()
		if canary == nil {
			t.Fatal("no canary")
		}
		steps, polls := r.heap.Steps().Steps, 0
		for heard := false; !heard; polls++ {
			if polls == 3 {
				t.Fatalf("%s: no poll has heard of %d cycles", mark, polls)
			}
			for had := gopace.Passed(); gopace.Passed() == had; {
				runtime.GC()
				runtime.Gosched() // for the goroutine that counts it
			}
			armed := r.goGCCanary
			r.PollGoGC()
			heard = r.goGCCanary != armed
		}
		runtime.KeepAlive(canary)
		s := r.heap.Steps()
		if s.Opened-was.Opened != 1 || s.Finished != was.Finished || !r.heap.MarkOpen() {
			t.Fatalf("%s: once a poll has heard of a cycle %d marks are opened and %d finished, and one is open: %v; want 1, none and true",
				mark, s.Opened-was.Opened, s.Finished-was.Finished, r.heap.MarkOpen())
		}
		if i == 1 && s.Steps == steps {
			t.Errorf("%s: the poll that heard of a cycle has made no step", mark)
		}
	}
}

// TestGoCycleIsSeenBesideCalls has a host call in, again and again, while Go
// marks. Each call looks whether a cycle of Go's is over; looking at a weak
// pointer for it while Go marks keeps what that names for another cycle, so
// that a host that calls in often enough missed most of them, and what it
// had dropped stayed.
func TestGoCycleIsSeenBesideCalls(t *testing.T) {
	// Serial: forces collections (runtime.GC) and lifts Go's memory limit.
	if runtime.GOARCH == "wasm" {
		t.Skip("this waits for a cycle beside its loop, which has the one thread there is to itself")
	}
	// Under a limit the process is near to, Go begins the next cycle as one
	// ends, and there is no look between two.
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(math.MaxInt64))
	r := newTestRuntime(t, Config{})
	// Enough for Go to mark that calls fall into the marking.
	ballast := make([]*[4]*int, 1<<20)
	for i := range ballast {
		ballast[i] = new([4]*int)
	}
	// poll is PollGoGC, noting what it came upon. A round whose cycle is not seen
	// prints that.
	polls := make([]goPoll, 0, 64)
	poll := func() {
		canary := r.goGCCanary
		p := goPoll{flag: nativeWB.enabled, passed: gopace.Passed(), at: heap.LookInMarkForTest(r.heap)}
		r.PollGoGC()
		p.flagAfter, p.passedAfter, p.atAfter = nativeWB.enabled, gopace.Passed(), heap.LookInMarkForTest(r.heap)
		p.canary, p.live = r.goGCCanary != canary, r.heap.HostRootsLiveCount()
		if n := len(polls); n != 0 && polls[n-1].alike(p) {
			polls[n-1].times++
		} else if n < cap(polls) {
			polls = append(polls, p)
		}
	}
	// A round is judged if calls came in while Go marked, no cycle began within
	// the last look, which waits until Go does not mark, and no more than one was
	// counted since the look before the round: once two are, a look may be made
	// while Go marks (heap.Looks), and that keeps what was dropped. What runs
	// beside may begin a cycle at any time.
	const rounds, most = 20, 200
	judged, seen, n := 0, 0, 0
	for ; judged < rounds && n < most; n++ {
		had := gopace.Passed()
		for nativeWB.enabled || gopace.Passed() == had {
			runtime.GC()
			runtime.Gosched() // for the goroutine that counts it
		}
		had = gopace.Passed()
		polls = polls[:0]
		cycles := goCycles()
		poll()
		// The poll has left the canary's address on the stack below, where it made or read
		// it. Go would take that for a pointer if it preempted this goroutine in a frame laid
		// there, and the cycle below be told of only where it is counted in time.
		clearStack()
		slots := r.heap.HostRootsLiveCount()
		// Who gives the value and drops it has the cycle run, and so is in Go's
		// runtime while that marks. A goroutine preempted in other code then, as the
		// one of the loop below is, has every word of its frame and its registers
		// taken for a pointer: the value's address would stay there, though nothing
		// refers to it, and what it names would live for that cycle.
		var done atomic.Bool
		given := make(chan uint32)
		go func() {
			given <- heap.RootSlotForTest(r.heap.NewHostRoot(Undefined.HeapValue()))
			runtime.GC()
			done.Store(true)
		}()
		root := heap.RootStateForTest(r.heap, <-given)
		looks := 0
		for !done.Load() {
			// Only while Go is seen to mark: a look as the marking begins may
			// read the pointer after it has, about one cycle in ten.
			if nativeWB.enabled {
				poll()
				looks++
			} else {
				runtime.Gosched()
			}
		}
		for nativeWB.enabled {
			runtime.Gosched()
		}
		poll()
		marks, passed := nativeWB.enabled, gopace.Passed()
		if looks != 0 && !marks && passed-had <= 1 {
			judged++
			// By the value's own slot: how many are in use tells of those that a
			// round before has left as well.
			if now := heap.RootStateForTest(r.heap, root.Slot); !now.InUse || now.Gen != root.Gen {
				seen++
				continue
			}
			ran := goCycles()
			t.Logf("round %d missed its cycle: %d polls while Go marked, %d slots in use before; cycles counted %d before and %d after; ended, forced and Go's own, %v before and %v after",
				n, looks, slots, had, passed, cycles, ran)
			for _, p := range polls {
				t.Logf("  %+v", p)
			}
			t.Logf("  the value as it was dropped: %+v", root)
			t.Logf("  and as the round ended:      %+v", heap.RootStateForTest(r.heap, root.Slot))
			runtime.GC()
			for nativeWB.enabled {
				runtime.Gosched()
			}
			poll()
			t.Logf("  and after one more cycle:    %+v, cycles counted %d, ended %v",
				heap.RootStateForTest(r.heap, root.Slot), gopace.Passed(), goCycles())
		}
	}
	runtime.KeepAlive(ballast)
	t.Logf("%d of %d cycles seen, in %d rounds", seen, judged, n)
	if judged < rounds {
		t.Fatalf("%d rounds of %d had calls while Go marked and no other cycle, want %d", judged, n, rounds)
	}
	// Without the look at the flag some are missed, where there is more than one
	// processor.
	if seen != judged {
		t.Errorf("%d of %d cycles of Go's collector were seen", seen, judged)
	}
}

// goPoll is what a PollGoGC came upon: whether Go marked, how many of its cycles were
// counted and for how many there may be a look in a mark (heap.Looks), each before and
// after; whether it found the canary dead, and how many slots were in use then. A poll
// while Go marks has looked at the slots if at has changed.
type goPoll struct {
	flag, flagAfter     bool
	passed, passedAfter uint64
	at, atAfter         uint64
	canary              bool
	live                int
	times               int // how many more there were like it, one after another
}

func (p goPoll) alike(q goPoll) bool {
	p.times = q.times
	return p == q
}

// goCycles is how many of Go's cycles have ended, those that a caller of runtime.GC had
// run and those that Go began by itself.
func goCycles() [2]uint64 {
	s := []metrics.Sample{{Name: "/gc/cycles/forced:gc-cycles"}, {Name: "/gc/cycles/automatic:gc-cycles"}}
	metrics.Read(s)
	return [2]uint64{s[0].Value.Uint64(), s[1].Value.Uint64()}
}

// TestGoGrowthMakesAMajorCollection runs scripts of a long text, each dropped,
// whose templates' records are all that keeps them. The text lies on Go's heap
// and the engine's counts none of it, so that it is far from its own trigger,
// and only what Go's cycles find live shows that a collection would free much.
// A mark in steps comes to its end by those cycles, with little allocated and
// little time gone by: by a step after each, or, where marking is slow, as under
// the race detector, once they find 32 MB more alive than as it was opened
// (goGrew), which 42 texts are. It is opened once they are as much as was alive before, some
// 17 of them, or more where the process has much else.
func TestGoGrowthMakesAMajorCollection(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	//
	// No cycle but those: one that marks as a run begins is not looked at
	// (PollGoGC), and what the first seen finds live is what growth is from.
	holdCollector(t)
	for _, steps := range []bool{false, true} {
		t.Run(fmt.Sprintf("steps=%v", steps), func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			r := newTestRuntime(t, Config{test: &testConfig{heapSteps: &heap.StepMode{On: steps, Small: true}}})
			r.armGoGCCanary() // it sees the cycles forced here, held or not
			if _, err := r.Run(compileForTest(t, notSmallHeap)); err != nil {
				t.Fatal(err)
			}
			r.heap.CollectMajor()
			runtime.GC()
			low := gopace.Live()
			src := "function f() { /* " + strings.Repeat("a long text ", 1<<16) + " */ }\n"
			var fns []weak.Pointer[bytecode.Function]
			most := uint64(0)
			majors := r.heap.MemoryStats().MajorGCs
			for i := range 90 {
				if i >= 40 && r.heap.MemoryStats().MajorGCs != majors {
					break
				}
				fn := compileForTest(t, fmt.Sprintf("%s%d", src, i))
				fns = append(fns, weak.Make(fn))
				if _, err := r.Run(fn); err != nil {
					t.Fatal(err)
				}
				runtime.GC()
				most = max(most, gopace.Live())
			}
			made := r.heap.MemoryStats().MajorGCs - majors
			alive := 0
			for _, fn := range fns {
				if fn.Value() != nil {
					alive++
				}
			}
			t.Logf("%d major collections, %d of %d programs alive, Go's heap %d to %d KB, the engine's %d KB", made, alive, len(fns), low>>10, most>>10, r.heap.MemoryStats().OccupiedLineBytes>>10)
			if made == 0 || alive > len(fns)*3/4 {
				t.Errorf("%d major collections, and %d of %d dropped programs alive", made, alive, len(fns))
			}
		})
	}
}

// TestHeapBridgeHundredRuntimes verifies that 100 runtimes can be created
// concurrently, hold live engine heaps simultaneously, and each close and
// unmap cleanly without error.
func TestHeapBridgeHundredRuntimes(t *testing.T) {
	t.Parallel()

	const n = 100
	rts := make([]*Runtime, n)
	for i := range rts {
		rts[i] = newTestRuntime(t, Config{})
		if rts[i].Heap() == nil || rts[i].HeapClosed() {
			t.Fatalf("runtime %d failed to initialize live engine heap", i)
		}
	}
	for i, r := range rts {
		r.Close()
		r.ReleaseClosed()
		if !r.HeapClosed() || r.HeapUnmapCount() != 1 {
			t.Fatalf("runtime %d close failed: closed=%v unmaps=%d", i, r.HeapClosed(), r.HeapUnmapCount())
		}
	}
}

// TestHeapNativeReturnRaisesStackHigh verifies that returning from a native
// callee with a smaller register window back to a caller with a larger
// register window raises Runtime.stackHigh alongside Runtime.stackTop.
// Without raising stackHigh on return, a minor GC in the smaller callee
// lowers stackHigh below the caller's upper temporary slots; after the caller
// writes young objects into those upper slots and calls the smaller callee
// again, the next minor GC neither clears nor traces those upper slots,
// leaving dangling Refs that fault or trip heap poisoning on the next GC.
func TestHeapNativeReturnRaisesStackHigh(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	// Expose a JS-callable minor GC helper on globalThis.
	gcFn := r.NewFunction("minorGC", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		if rt.stackHigh < rt.stackTop {
			t.Errorf("stackHigh (%d) < stackTop (%d) before minorGC", rt.stackHigh, rt.stackTop)
		}
		collectBelow(rt, rt.Heap().CollectMinor)
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("minorGC"), gcFn); err != nil {
		t.Fatal(err)
	}
	src := `
		var side = 0;
		function leaf() {
			side++;
			return 1;
		}
		function mid() {
			var x = leaf();
			minorGC();
			return x;
		}
		function outer() {
			var s = mid();
			// Populate outer's upper temporary register slots with young objects
			// WITHOUT calling a deeper function (so enter() does not raise stackHigh).
			var o = [
				{v:1}, {v:2}, {v:3}, {v:4}, {v:5}, {v:6},
				{v:7}, {v:8}, {v:9}, {v:10}, {v:11}, {v:12},
				{v:13}, {v:14}, {v:15}, {v:16}, {v:17}, {v:18},
				{v:19}, {v:20}, {v:21}, {v:22}, {v:23}, {v:24}
			];
			s += o[0].v + o[23].v;
			o = null;
			// Call mid() again: leaf()'s return lowers stackTop to mid's smaller
			// window; minorGC must clear outer's upper slots before reclaiming them.
			s += mid();
			// Trigger GC back in outer while outer's full window [0..stackTop) is traced.
			minorGC();
			return s;
		}
		function driver() {
			var total = 0;
			for (var i = 0; i < 40; i++) {
				total += outer();
			}
			return total;
		}
		driver();
	`
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if got := int(v.Number()); got != 40*27 {
		t.Fatalf("total = %d, want %d", got, 40*27)
	}
}

// TestHostRealmIsOld makes realms for the host beside scripts that allocate,
// in a heap whose minor collections are checked against a full look for what
// lives. Each realm is old as it is made, so that the next minor collection
// marks next to nothing of it, and its built-ins work after it, those a script
// has written to too.
func TestHostRealmIsOld(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		t.Run(fmt.Sprintf("jit=%v", jit), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: jit, test: &testConfig{heapChecks: &heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true}}})
			const use = `var kept = kept || []; Array.prototype.mine = { at: [kept.length] };
				Object.defineProperty(Map.prototype, "own", { get() { return new Map([[1, this]]) }, configurable: true });
				for (var i = 0; i < 2000; i++) kept[i % 50] = { i: i, s: "s" + i };
				[3, 1, 2].sort().map(String).join() + [].mine.at.length + new Map().own.size + /a(b)/.exec("xab")[1] + JSON.stringify(kept[49]) + new Date(0).toISOString()`
			const want = `1,2,311b{"i":1999,"s":"s1999"}1970-01-01T00:00:00.000Z`
			var realms []*Realm
			var roots []*heap.RootCell
			for range 6 {
				before := r.heap.MemoryStats().MinorSurvivorBytes
				open := r.heap.MarkOpen()
				re, root := r.NewHostRealm()
				realms, roots = append(realms, re), append(roots, root)
				r.heap.CollectMinor()
				// EndBuilt intentionally skips tenuring while a stepped major mark is open.
				if n := r.heap.MemoryStats().MinorSurvivorBytes - before; !open && len(realms) > 1 && n > 8<<10 {
					t.Errorf("the minor collection after realm %d was made marked %d bytes", len(realms), n)
				}
				for _, re := range realms {
					v, err := r.RunIn(re, compileForTest(t, use))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != want {
						t.Fatalf("a realm's script gives %q, want %q", got, want)
					}
					r.heap.CollectMinor()
				}
			}
			r.heap.CollectMajor()
			runtime.KeepAlive(roots)
		})
	}
}

// Major collections mark in steps unless a process is asked to have them mark at a
// stroke, and small heaps do so only where that is asked for.
func TestHeapStepsByDefault(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]heap.StepMode{
		"": {On: true}, "1": {On: true}, "0": {}, "small": {On: true, Small: true},
		"every=2,objects=3,hold=4": {On: true, Every: 2, Objects: 3, Hold: 4},
	} {
		if got := heapStepsOf(s); got != want {
			t.Errorf("QJS_GC_STEPS=%q: %+v, want %+v", s, got, want)
		}
	}
}

// TestHeapStepsOfNurseryBounds verifies that heapStepsOf accepts valid
// nursery sizes and panics cleanly instead of narrowing past math.MaxInt32.
func TestHeapStepsOfNurseryBounds(t *testing.T) {
	t.Parallel()
	if got := heapStepsOf("every=2,objects=3,hold=4,nursery=64"); got.Nursery != 64 || !got.On {
		t.Fatalf("heapStepsOf valid = %+v, want On=true Nursery=64", got)
	}
	var panicked bool
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		heapStepsOf("nursery=2147483648")
	}()
	if !panicked {
		t.Fatal("heapStepsOf did not panic for nursery=2147483648")
	}
}

// TestClosedHeapKeepsErrorsAlone: once a runtime is closed the cell of a value has nothing of
// it, however long the string or large the BigInt was; but that of an error of Go's its text,
// each its own.
func TestClosedHeapKeepsErrorsAlone(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	type cells struct {
		src, text               string // what an error of Go's has for it, "" nothing
		given, released, thrown *heap.RootCell
	}
	all := []cells{
		{src: `'x'.repeat(1 << 20)`, text: strings.Repeat("x", 1<<20)},
		{src: `10n ** 90n`, text: "1" + strings.Repeat("0", 90)},
		{src: `new Error("e")`, text: "Error: e"},
		{src: `[1]`}, {src: `() => 1`}, {src: `Symbol("s")`},
	}
	for i := range all {
		c := &all[i]
		v, err := r.Run(compileForTest(t, c.src))
		if err != nil {
			t.Fatal(err)
		}
		c.given, c.released, c.thrown = r.NewHostRoot(v), r.NewHostRoot(v), r.NewThrownRoot(v)
		r.ReleaseHostValue(c.released, v)
	}
	r.Close()
	r.ReleaseClosed()
	for _, c := range all {
		if c.given.Closed() != nil || c.released.Closed() != nil {
			t.Errorf("%s: a value has %+v, one that was released %+v", c.src, c.given.Closed(), c.released.Closed())
		}
		if e := c.thrown.Closed(); (e != nil) != (c.text != "") || e != nil && (e.Text != c.text || !e.HasText) {
			t.Errorf("%s: an error of it has a record %t, want %t with its text", c.src, e != nil, c.text != "")
		}
	}
}
