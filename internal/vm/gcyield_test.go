package vm

import (
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

// gcYieldSrc allocates objects, strings and arrays, a few of which it
// keeps, so that a run makes the collector run cycles; its answer is exact:
// churn(n) is n and how many objects it kept.
const gcYieldSrc = `function churn(n) {
	let keep = [], sum = 0;
	for (let i = 0; i < n; i++) {
		const o = {i, s: "x" + i, a: [i, i + 1]};
		if (i % 64 == 0) keep.push(o);
		sum += o.a[1] - o.i;
	}
	return sum + ":" + keep.length;
}`

const gcYieldN, gcYieldWant = 300000, "300000:4688"

// gcYieldRun calls churn on r at GOMAXPROCS procs and reports its answer,
// the waits Config.GCYieldMode had r take meanwhile and the collector's cycles
// that ended meanwhile.
func gcYieldRun(t *testing.T, r *Runtime, procs int) (string, int, int) {
	t.Helper()
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
	fn, err := r.GetProp(Obj(r.Global()), r.Intern("churn"))
	if err != nil {
		t.Fatal(err)
	}
	p0, _, _ := r.GCYieldStats()
	var m0, m1 runtime.MemStats
	// Go's alone: its collector's cycles are counted.
	runtime.ReadMemStats(&m0)
	v, err := r.Call(fn, Undefined, []Value{Float(gcYieldN)})
	runtime.ReadMemStats(&m1)
	if err != nil {
		t.Fatal(err)
	}
	s, err := r.toString(v)
	if err != nil {
		t.Fatal(err)
	}
	p1, _, _ := r.GCYieldStats()
	return r.strGo(s), p1 - p0, int(m1.NumGC - m0.NumGC)
}

func gcYieldRuntime(t *testing.T, cfg Config) *Runtime {
	t.Helper()
	r := newTestRuntime(t, cfg)
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	// A mark phase of the collector's own met here would be a check, or a wait,
	// that the test did not ask for.
	r.SetGCMarkingForTest(func() bool { return false })
	if _, err := r.Run(compileForTest(t, gcYieldSrc)); err != nil {
		t.Fatal(err)
	}
	r.SetGCMarkingForTest(nil)
	return r
}

// gcMarkingFor is a marking that a test gives the runtime
// (SetGCMarkingForTest): the collector marks for its first n questions and
// not after them, and asked counts the questions.
func gcMarkingFor(n int) (marking func() bool, asked *int) {
	asked = new(int)
	return func() bool {
		*asked++
		return *asked <= n
	}, asked
}

// GCYieldOff never waits: the runtime never asks whether the collector
// marks.
func TestGCYieldOff(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	r := gcYieldRuntime(t, Config{GCYieldMode: GCYieldOff})
	if r.gcYield.on {
		t.Fatal("GCYieldOff on")
	}
	marking, asked := gcMarkingFor(1 << 30)
	r.SetGCMarkingForTest(marking)
	got, pauses, _ := gcYieldRun(t, r, 1)
	if got != gcYieldWant || pauses != 0 || *asked != 0 {
		t.Fatalf("churn = %q with %d waits, %d questions, want %q with none", got, pauses, *asked, gcYieldWant)
	}
}

// gcYieldSeamsForTest gives the runtimes t makes GCYieldAuto's seams and a
// backoff of their own that judges at window. Each reading of the
// collector's cycles reads a new one, so that the readings count the mark
// phases a runtime has seen, and a wait's last reading is its phase's end.
// Each poll's sleep takes slept by the runtime's clock, and the P is free
// -- the collector marking with it idle, or it idle -- for idle(phase,
// slept) of it; phases records the phase of each sleep.
func gcYieldSeamsForTest(t *testing.T, window, slept time.Duration, idle func(phase int, slept time.Duration) time.Duration) (reads, sleeps *int, phases *[]int, shared *gcYieldShared) {
	reads, sleeps, phases = new(int), new(int), new([]int)
	shared = newGCYieldShared(window)
	var clock, marked time.Duration
	setTestSwitch(t, func(c *testConfig) {
		c.gcYieldShared = shared
		c.gcYieldRead = func() (uint64, time.Duration) {
			*reads++
			return uint64(*reads), marked
		}
		c.gcYieldSleep = func(time.Duration) {
			*sleeps++
			*phases = append(*phases, *reads)
			clock += slept
			marked += idle(*reads, slept)
		}
		c.gcYieldClock = func() time.Duration { return clock }
	})
	return reads, sleeps, phases, shared
}

// gcMarkingSleeps is a marking that a test gives the runtime
// (SetGCMarkingForTest): the collector marks until the runtime has slept n
// times since it last did not, so that each wait is n sleeps long.
func gcMarkingSleeps(sleeps *int, n int) func() bool {
	last := 0
	return func() bool {
		if *sleeps-last >= n {
			last = *sleeps
			return false
		}
		return true
	}
}

// idleNone is a P another goroutine holds throughout: it is never free.
// idleAll is a P nothing else wants.
func idleNone(int, time.Duration) time.Duration        { return 0 }
func idleAll(_ int, slept time.Duration) time.Duration { return slept }

// gcYieldWaits runs churn on r until the runtime has read the collector's
// cycles past phase, and reports the phases it waited in, a wait's being
// its first sleep's.
func gcYieldWaits(t *testing.T, r *Runtime, reads *int, phases *[]int, phase int) []int {
	t.Helper()
	for *reads < phase {
		if got, _, _ := gcYieldRun(t, r, 1); got != gcYieldWant {
			t.Fatalf("churn = %q, want %q", got, gcYieldWant)
		}
	}
	var waits []int
	for i, ph := range *phases {
		if i == 0 || ph != (*phases)[i-1] {
			waits = append(waits, ph)
		}
	}
	return waits
}

// The backoff is the process's: a runtime made after one whose waits found
// the P taken skips the backoff's phases left, rather than trying at once.
func TestGCYieldAutoBackoffCarries(t *testing.T) {
	// Serial: sets GOMAXPROCS, which every runtime made reads.
	_, sleeps, _, _ := gcYieldSeamsForTest(t, 10*time.Millisecond, 10*time.Millisecond, idleNone)
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	first := gcYieldRuntime(t, Config{})
	first.SetGCMarkingForTest(gcMarkingSleeps(sleeps, 1))
	first.gcYieldNow()
	if *sleeps != 1 {
		t.Fatalf("the first runtime's wait slept %d times, want 1", *sleeps)
	}
	second := gcYieldRuntime(t, Config{})
	second.SetGCMarkingForTest(func() bool { return true })
	for range gcYieldBackoff {
		second.gcYieldNow()
		second.gcYield.checks = 0
	}
	if *sleeps != 1 {
		t.Fatalf("the second runtime waited within the first's backoff: %d sleeps", *sleeps)
	}
}

// The process's backoff is read and written by the runtimes of separate
// goroutines (go test -race).
func TestGCYieldSharedConcurrent(t *testing.T) {
	t.Parallel()
	g := newGCYieldShared(gcYieldVerdict)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range uint64(1000) {
				if !g.skipping(c) {
					idle := time.Duration(0)
					if (c+uint64(i))%7 == 0 {
						idle = time.Millisecond
					}
					g.judge(time.Millisecond, idle)
				}
			}
		}()
	}
	wg.Wait()
	if next := g.back.Load() >> 32; next < gcYieldBackoff || next > gcYieldBackoffMax {
		t.Fatalf("backoff %d out of [%d, %d]", next, gcYieldBackoff, gcYieldBackoffMax)
	}
}

// GCYieldAuto, the default, waits as GCYieldOn does while the P is free:
// nothing else wants it.
func TestGCYieldAutoWaits(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	reads, sleeps, phases, _ := gcYieldSeamsForTest(t, 30*time.Millisecond, 10*time.Millisecond, idleAll)
	r := gcYieldRuntime(t, Config{})
	if !r.gcYield.on || !r.gcYieldAuto.on {
		t.Fatal("GCYieldAuto off by default")
	}
	r.SetGCMarkingForTest(gcMarkingSleeps(sleeps, 2))
	if waits := gcYieldWaits(t, r, reads, phases, 20); !slices.Equal(waits[:5], []int{1, 3, 5, 7, 9}) {
		t.Fatalf("waits at phases %v, want one at each", waits)
	}
}

// GCYieldAuto waits a mark phase out however long its polls take: a
// poll's sleep returns only when the collector's idle worker stops, which
// may be at the marking's end.
func TestGCYieldAutoWaitsThePhaseOut(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	_, sleeps, _, _ := gcYieldSeamsForTest(t, gcYieldVerdict, 30*time.Millisecond, idleNone)
	r := gcYieldRuntime(t, Config{})
	marking, _ := gcMarkingFor(200)
	r.SetGCMarkingForTest(marking)
	if got, pauses, _ := gcYieldRun(t, r, 1); got != gcYieldWant || pauses != 1 || *sleeps != 199 {
		t.Fatalf("churn = %q with %d waits of %d sleeps, want %q with 1 of 199", got, pauses, *sleeps, gcYieldWant)
	}
}

// Waits over which the P is never free found it held by another
// goroutine: once they add up to the window, GCYieldAuto
// waits in none of the backoff's phases after them, gcYieldBackoff, then
// twice as many at each such verdict after, up to gcYieldBackoffMax. Each
// wait is 20 ms against a window of 32, so two make a verdict, and each
// takes two readings: its phase's and its end's.
func TestGCYieldAutoBacksOff(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	reads, sleeps, phases, _ := gcYieldSeamsForTest(t, 32*time.Millisecond, 10*time.Millisecond, idleNone)
	r := gcYieldRuntime(t, Config{})
	r.SetGCMarkingForTest(gcMarkingSleeps(sleeps, 2))
	want := []int{1, 3, 13, 15, 33, 35, 69, 71, 137, 139, 205}
	if waits := gcYieldWaits(t, r, reads, phases, 210); len(waits) < len(want) || !slices.Equal(waits[:len(want)], want) {
		t.Fatalf("waits at phases %v, want %v first", waits, want)
	}
}

// On a coarse clock, a wait alone can read no free time: Go counted the
// P's time by a clock that had not moved. Such a wait
// decides nothing on its own: with the next, which reads one step of a
// 15.6 ms clock, the waits found the P free, and GCYieldAuto waits on.
func TestGCYieldAutoCoarseClock(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	step := func(phase int, _ time.Duration) time.Duration {
		if phase == 1 {
			return 0
		}
		return 15600 * time.Microsecond / 2
	}
	reads, sleeps, phases, shared := gcYieldSeamsForTest(t, gcYieldVerdict, 10*time.Millisecond, step)
	r := gcYieldRuntime(t, Config{})
	r.SetGCMarkingForTest(gcMarkingSleeps(sleeps, 2))
	if waits := gcYieldWaits(t, r, reads, phases, 12); !slices.Equal(waits[:5], []int{1, 3, 5, 7, 9}) {
		t.Fatalf("waits at phases %v, want one at each", waits)
	}
	if back := shared.back.Load(); back != gcYieldBackoff<<32 {
		t.Fatalf("backoff %#x after waits that found the P free, want %#x", back, uint64(gcYieldBackoff)<<32)
	}
}

// A verdict that finds the P free puts the backoff back at
// gcYieldBackoff: after a verdict that found it taken, one that found it
// free, then one that found it taken, the phases skipped are 8 again, not
// 16.
func TestGCYieldAutoCleanVerdictResets(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	idle := func(phase int, slept time.Duration) time.Duration {
		if phase == 13 || phase == 15 {
			return slept
		}
		return 0
	}
	reads, sleeps, phases, _ := gcYieldSeamsForTest(t, 32*time.Millisecond, 10*time.Millisecond, idle)
	r := gcYieldRuntime(t, Config{})
	r.SetGCMarkingForTest(gcMarkingSleeps(sleeps, 2))
	want := []int{1, 3, 13, 15, 17, 19, 29}
	if waits := gcYieldWaits(t, r, reads, phases, 40); len(waits) < len(want) || !slices.Equal(waits[:len(want)], want) {
		t.Fatalf("waits at phases %v, want %v first", waits, want)
	}
}

// GCYieldOn waits through the whole marking whatever the verdicts, which
// GCYieldAuto would back off from; GCYieldOff never waits.
func TestGCYieldExplicitIgnoresBackoff(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	t.Run("on", func(t *testing.T) {
		reads, sleeps, phases, _ := gcYieldSeamsForTest(t, time.Millisecond, 10*time.Millisecond, idleNone)
		r := gcYieldRuntime(t, Config{GCYieldMode: GCYieldOn})
		r.SetGCMarkingForTest(gcMarkingSleeps(sleeps, 2))
		for range 5 {
			if got, pauses, _ := gcYieldRun(t, r, 1); got != gcYieldWant || pauses == 0 {
				t.Fatalf("churn = %q with %d waits, want %q with some", got, pauses, gcYieldWant)
			}
		}
		if *reads != 0 || len(*phases) != *sleeps || *sleeps < 10 {
			t.Fatalf("%d readings and %d sleeps, want none and every wait's", *reads, *sleeps)
		}
	})
	t.Run("off", func(t *testing.T) {
		_, sleeps, _, _ := gcYieldSeamsForTest(t, time.Millisecond, 10*time.Millisecond, idleNone)
		r := gcYieldRuntime(t, Config{GCYieldMode: GCYieldOff})
		marking, asked := gcMarkingFor(1 << 30)
		r.SetGCMarkingForTest(marking)
		if got, pauses, _ := gcYieldRun(t, r, 1); got != gcYieldWant || pauses != 0 || *sleeps != 0 || *asked != 0 {
			t.Fatalf("churn = %q with %d waits, %d questions, want %q with none", got, pauses, *asked, gcYieldWant)
		}
	})
}

// GODEBUG's gcstoptheworld turns GCYieldAuto off: the world stops for
// every mark phase already.
func TestGCStopsTheWorld(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{"": false, "gcstoptheworld=1": true, "x=1,gcstoptheworld=2": true, "gcstoptheworld=0": false, "gctrace=1": false} {
		if got := gcStopsTheWorld(in); got != want {
			t.Errorf("gcStopsTheWorld(%q) = %v, want %v", in, got, want)
		}
	}
}

// With Config.GCYieldMode and one P, the runtime waits while the collector
// marks, from the check that finds it marking to the look that finds it
// done: the collector marking for the first three questions -- the check's
// and the wait's first two looks, a sleep after each -- is one wait, at
// least two sleeps long, and the answer is the same.
func TestGCYieldWaitsWhileMarking(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	r := gcYieldRuntime(t, Config{GCYieldMode: GCYieldOn})
	marking, asked := gcMarkingFor(3)
	r.SetGCMarkingForTest(marking)
	got, pauses, _ := gcYieldRun(t, r, 1)
	if got != gcYieldWant || pauses != 1 {
		t.Fatalf("churn = %q with %d waits, want %q with 1", got, pauses, gcYieldWant)
	}
	if *asked <= 4 {
		t.Fatalf("asked %d times, want the checks after the wait to ask too", *asked)
	}
	if _, waited, worst := r.GCYieldStats(); worst < 2*gcYieldPoll || waited != worst {
		t.Fatalf("waited %v, longest %v, want one wait of at least %v", waited, worst, 2*gcYieldPoll)
	}
}

// Config.GCYieldMode waits only while the collector marks: never when it does
// not, though the checks ask.
func TestGCYieldOnlyWhileMarking(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	r := gcYieldRuntime(t, Config{GCYieldMode: GCYieldOn})
	marking, asked := gcMarkingFor(0)
	r.SetGCMarkingForTest(marking)
	got, pauses, _ := gcYieldRun(t, r, 1)
	if got != gcYieldWant || pauses != 0 || *asked == 0 {
		t.Fatalf("churn = %q with %d waits, %d questions, want %q with none and questions", got, pauses, *asked, gcYieldWant)
	}
}

// With more than one P, Config.GCYieldMode does nothing, the collector marking
// throughout.
func TestGCYieldNotAtTwoP(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	r := gcYieldRuntime(t, Config{GCYieldMode: GCYieldOn})
	marking, asked := gcMarkingFor(1 << 30)
	r.SetGCMarkingForTest(marking)
	got, pauses, _ := gcYieldRun(t, r, 2)
	if got != gcYieldWant || pauses != 0 || *asked == 0 {
		t.Fatalf("churn = %q with %d waits, %d questions at 2 Ps, want %q with none and questions", got, pauses, *asked, gcYieldWant)
	}
}

// A runtime reads GOMAXPROCS at its first check while the collector marks,
// every gcYieldRecheck checks after, and after each wait: a change to one P
// is seen within gcYieldRecheck checks, and one from it at the next check
// after a wait.
func TestGCYieldReadsGOMAXPROCS(t *testing.T) {
	// Serial: sets GOMAXPROCS and checks what the runtime reads of it.
	r := gcYieldRuntime(t, Config{GCYieldMode: GCYieldOn})
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	marking, _ := gcMarkingFor(0)
	r.SetGCMarkingForTest(marking)
	for range gcYieldRecheck {
		r.gcYieldNow()
	}
	runtime.GOMAXPROCS(1)
	// The next check reads it again, finds one P, and waits while the
	// collector marks: one question asked, the wait's first look.
	marking, asked := gcMarkingFor(1)
	r.SetGCMarkingForTest(marking)
	r.gcYieldNow()
	if pauses, _, _ := r.GCYieldStats(); pauses != 1 || *asked != 2 {
		t.Fatalf("%d waits, %d questions after GOMAXPROCS went to 1, want 1 and 2", pauses, *asked)
	}
	// After the wait, the next check reads it again.
	runtime.GOMAXPROCS(2)
	marking, asked = gcMarkingFor(1 << 30)
	r.SetGCMarkingForTest(marking)
	r.gcYieldNow()
	if pauses, _, _ := r.GCYieldStats(); pauses != 1 || *asked != 0 {
		t.Fatalf("%d waits, %d questions after GOMAXPROCS went to 2, want 1 and 0", pauses, *asked)
	}
}

// With the collector's own marking, a wait lasts to the end of a cycle's
// marking, so a run waits no more times than cycles end in it, whatever
// the cycles' timing, and computes the same.
func TestGCYieldWithTheCollector(t *testing.T) {
	// Serial: sets GOMAXPROCS and reads the process's memory statistics
	// (gcYieldRun).
	r := gcYieldRuntime(t, Config{GCYieldMode: GCYieldOn})
	got, pauses, cycles := gcYieldRun(t, r, 1)
	if got != gcYieldWant || pauses > cycles {
		t.Fatalf("churn = %q with %d waits over %d cycles, want %q with at most as many waits as cycles", got, pauses, cycles, gcYieldWant)
	}
}
