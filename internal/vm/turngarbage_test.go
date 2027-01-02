package vm

import (
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// turnGarbage is a runtime whose collections are each found to take what the test
// says, whatever the machine does besides, and that is not near the process's memory
// limit, whatever other tests have in use: where it is, no mark is made in steps.
type turnGarbage struct {
	*Runtime
	t     *testing.T
	takes time.Duration // what goes by between two looks at the clock
}

func newTurnGarbage(t *testing.T, takes time.Duration, steps bool) *turnGarbage {
	now, g := time.Duration(0), &turnGarbage{t: t, takes: takes}
	g.Runtime = newTestRuntime(t, Config{
		HeapHooks: &heap.ReserveHooks{
			Clock:     func() time.Duration { now += g.takes; return now },
			NearLimit: func() bool { return false },
		},
		test: &testConfig{heapSteps: &heap.StepMode{On: steps}},
	})
	return g
}

// call is a call of the host's, at whose end the turn ends.
func (r *turnGarbage) call(src string) {
	r.t.Helper()
	if _, err := entryRun(r.t, r.Runtime, src); err != nil {
		r.t.Fatal(err)
	}
	r.DrainJobs()
}

func (r *turnGarbage) large() uint64 { return r.heap.MemoryStats().LargeObjectBytes }

func (r *turnGarbage) inUse() uint64 {
	s := r.heap.MemoryStats()
	return s.LargeObjectBytes + s.OccupiedLineBytes + s.GoExternalBytes + s.RecordBytes
}

// eachTurnGarbage calls f for a script's collections at a stroke and in steps.
func eachTurnGarbage(t *testing.T, f func(t *testing.T, steps bool)) {
	for name, steps := range map[string]bool{"stroke": false, "steps": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f(t, steps)
		})
	}
}

// growsAnArray leaves a dead array of 12 MB, and what it grew through.
const growsAnArray = `(() => { const a = []; for (let i = 0; i < 1500000; i++) a.push(i); return a.length })()`

// TestTurnLeavesNoLargeGarbage: what an array grew through, and the array, are
// gone as the call ends in which they died. A host may not call again.
func TestTurnLeavesNoLargeGarbage(t *testing.T) {
	t.Parallel()
	eachTurnGarbage(t, func(t *testing.T, steps bool) {
		r := newTurnGarbage(t, 0, steps)
		r.call(growsAnArray)
		if left := r.large(); left >= 8<<20 {
			countErrorf(t, "%d MB of large objects are in use after the call", left>>20)
		}
	})
}

// TestTurnMeasuresAnew: a collection that took far too long by chance, as on a busy
// machine, has no later turn leave its garbage: what a collection takes is learned
// from those that the script's own growth makes.
func TestTurnMeasuresAnew(t *testing.T) {
	t.Parallel()
	eachTurnGarbage(t, func(t *testing.T, steps bool) {
		r := newTurnGarbage(t, 0, steps)
		r.call(growsAnArray)
		r.takes = 20 * time.Millisecond
		r.heap.CollectMajor()
		r.takes = 0
		for i := range 5 {
			r.heap.AgeForTest(time.Minute)
			r.call(growsAnArray)
			if left := r.large(); left >= 8<<20 {
				countErrorf(t, "%d MB of large objects are in use after call %d", left>>20, i)
			}
		}
	})
}

// TestTurnRefusesALongCollection: where a collection takes longer than a turn's end
// may, the garbage stays for then, and goes once the runtime is left alone, also
// where a mark was open already as it died.
func TestTurnRefusesALongCollection(t *testing.T) {
	t.Parallel()
	eachTurnGarbage(t, func(t *testing.T, steps bool) {
		r := newTurnGarbage(t, 15*time.Millisecond, steps)
		// A cycle of Go's that finds twice as much alive as the last, which other
		// tests' data may be, has the end of a turn collect, or open a mark, that
		// RequestMark below would then end.
		noGoCycles(t, r.Runtime)
		c := newIdleTestClock(r.Runtime)
		// So much lives that no collection is due for the garbage.
		r.call(`var live = [0, 1, 2, 3, 4, 5, 6, 7].map(i => new Array(1000000).fill(i)), last; 0`)
		r.heap.CollectMajor() // from which it knows what one takes
		live, majors := r.large(), r.heap.MemoryStats().MajorGCs
		r.call(`last = new Array(1500000).fill(1); 0`)
		if steps {
			r.heap.RequestMark()
			for range 40 { // the first of which opens it, and the others reach the array
				r.heap.Safepoint()
			}
			if !r.heap.MarkOpen() {
				countErrorf(t, "no mark is open")
				return
			}
		}
		// There is time enough to spend, and not so much that the heap is due a collection
		// for having had none for long, which each 16th poll looks for (Heap.Polled).
		r.heap.AgeForTest(time.Minute)
		r.call(`last = null`)
		if got := r.heap.MemoryStats().MajorGCs; got != majors {
			countErrorf(t, "%d collections as turns ended, want none", got-majors)
		}
		if left := r.large() - live; left < 8<<20 {
			countErrorf(t, "%d MB of the garbage are left, want 11 and more", left>>20)
		}
		r.takes = 0 // for the steps to be few
		for n := 0; len(c.asked()) != 0; n++ {
			if n == 100 {
				t.Fatal("the collection of the runtime left alone does not end")
			}
			c.pass()
		}
		if left := r.large() - live; left >= 1<<20 {
			t.Errorf("%d KB of the garbage are left once the runtime was left alone", left>>10)
		}
	})
}

// TestRefusedGarbageIsBounded: a script that leaves large garbage in each turn, on a
// machine so slow that no turn's end collects and that marks in steps are outrun, is
// collected by its heap's growth: what is in use settles. It grew without end where
// what died behind a mark was taken for alive (diedBehind).
func TestRefusedGarbageIsBounded(t *testing.T) {
	t.Parallel()
	eachTurnGarbage(t, func(t *testing.T, steps bool) {
		r := newTurnGarbage(t, 15*time.Millisecond, steps)
		r.call(`var last, live = []; for (let i = 0; i < 200000; i++) live.push({ i, a: [i, i] })`)
		r.heap.CollectMajor()
		live, most := r.inUse(), uint64(0)
		for range 200 {
			r.call(`last = new Array(1500000).fill(1); 0`)
			most = max(most, r.inUse())
		}
		// 54 and 89 MB. A mark that a cycle of Go's opens may find that nothing died
		// yet, and puts the next one off once: 215. It was 489, and grew.
		if want := uint64(320 << 20); most > want {
			countErrorf(t, "%d MB in use with %d MB alive, want %d at most", most>>20, live>>20, want>>20)
		}
	})
}
