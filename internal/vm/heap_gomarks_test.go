package vm

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestDroppedGoThoughCollectedInEachMark: what the host has dropped -- values, and
// programs that ran -- is let go of though the runtime is collected again and again
// while Go's collector marks. A collection reads weak pointers to them, and one read
// while Go marks keeps what it names for that cycle: here none was ever found dead.
func TestDroppedGoThoughCollectedInEachMark(t *testing.T) {
	// Serial: forces collections.
	// No collection comes but those made here: one of the setup's would let go of some.
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
	var tree func(depth int) *[2]any
	tree = func(depth int) *[2]any {
		n := new([2]any)
		if depth > 0 {
			n[0], n[1] = tree(depth-1), tree(depth-1)
		}
		return n
	}
	marked := tree(16) // for a mark to take longer than a collection of the runtime
	const dropped = 64
	noGoCycles(t, r) // each has the next run begin with a collection
	runProgramForTest(t, r, compileForTest(t, `var o = {a: 1}`))
	roots, templates := r.heap.HostRootsLiveCount(), len(r.templateCache)
	for i := range dropped {
		r.NewHostRoot(Obj(r.NewObject()))
		runProgramForTest(t, r, compileForTest(t, fmt.Sprintf("var o = {a: %d, b: {c: 1}}; (function () { return (s => s)`x${o}` })()", i)))
	}
	if n := len(r.templateCache) - templates; n < dropped {
		t.Fatalf("%d functions with tagged templates of %d", n, dropped)
	}
	const cycles = 30
	var made atomic.Int32
	go func() {
		for range cycles {
			runtime.GC()
			made.Add(1)
		}
	}()
	inMark := 0
	for made.Load() < cycles {
		if nativeWB.enabled {
			inMark++
		}
		r.GC()
	}
	t.Logf("%d collections begun while Go marked, in %d cycles", inMark, cycles)
	r.GC()
	if n := r.heap.HostRootsLiveCount() - roots; n > 0 {
		t.Errorf("%d of %d dropped roots left after %d cycles of Go's", n, dropped, cycles)
	}
	// The last may be named by what a call left on the stack.
	if n := len(programsForTest(r).byCode); n > 3 {
		t.Errorf("%d of %d dropped programs left", n, dropped)
	}
	if n := len(r.templateCache) - templates; n > 2 {
		t.Errorf("%d of %d dropped functions' tagged templates left", n, dropped)
	}
	runtime.KeepAlive(marked)
}

// TestDroppedGoThoughLookedForInMarksAlone: what the host has dropped is let go of though
// it only ever comes by while Go's collector marks, whether it keeps some of the values
// beside it or none. No look there, or one in each mark, leaves all of it: a weak pointer
// read then keeps what it names for that cycle.
func TestDroppedGoThoughLookedForInMarksAlone(t *testing.T) {
	// Serial: forces collections.
	var tree func(depth int) *[2]any
	tree = func(depth int) *[2]any {
		n := new([2]any)
		if depth > 0 {
			n[0], n[1] = tree(depth-1), tree(depth-1)
		}
		return n
	}
	marked := tree(16) // for a mark to take a while
	const (
		cycles = 60
		turn   = 64 // values given in a turn
		// turns is how many a mark has at the most. What is kept makes the next mark longer:
		// on one CPU, where the marking and this share it, each had more turns than the last.
		turns = 500
	)
	for _, tc := range []struct {
		name string
		keep int // one in so many
		// most is after how many looks a dropped value is gone. The first look keeps it, as
		// it is in a mark. With one kept beside it another two show that the group outlives
		// a whole mark, and once that is broken up, the next keeps it by itself.
		most int
	}{{"none kept", 0, 2}, {"one in 16 kept", 16, 4}} {
		t.Run(tc.name, func(t *testing.T) {
			// Serial: forces collections.
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
			r.heap.GoMarks = func() bool { return true } // a mark may end between two lines here
			var began, stop atomic.Int32
			done := make(chan struct{})
			go func() {
				defer close(done)
				for stop.Load() == 0 {
					began.Add(1)
					runtime.GC()
				}
			}()
			defer func() { stop.Store(1); <-done }()
			before := r.heap.HostRootsLiveCount()
			var kept []*heap.RootCell
			var given []int // by the look, how many had been given and dropped by then
			n, freed, worst := 0, 0, 0
			last, had := int32(0), 0 // the cycle of the last turn, and how many it has had
			for c := began.Load(); c < cycles || len(given) < 2*tc.most && c < 20*cycles; c = began.Load() {
				if c != last {
					last, had = c, 0
				}
				if had++; had > turns {
					runtime.Gosched()
					continue
				}
				for !nativeWB.enabled {
					runtime.Gosched()
				}
				for i := range turn {
					cell := r.heap.NewHostRoot(Obj(r.NewObject()).HeapValue())
					if tc.keep != 0 && i%tc.keep == 0 {
						kept = append(kept, cell)
					} else {
						n++
					}
				}
				waits := r.heap.CycleWaits()
				freed += r.heap.SweepDroppedHostRoots()
				if waits && !r.heap.CycleWaits() { // it has looked
					given = append(given, n)
				}
				for more := true; more; { // as safepoints do, one after another
					_, more = r.heap.LookDropped()
				}
				if c := len(given) - 1 - tc.most; c >= 0 {
					worst = max(worst, r.heap.HostRootsLiveCount()-before-len(kept)-(n-given[c]))
				}
			}
			t.Logf("%d values given and dropped in the marks of %d cycles with %d looks, %d let go of, %d kept", n, began.Load(), len(given), freed, len(kept))
			if worst > 0 || freed == 0 {
				t.Errorf("%d of %d values were kept by more than %d looks, %d let go of in all", worst, n, tc.most, freed)
			}
			if len(given) < 2*tc.most {
				t.Errorf("%d looks were made in %d cycles, want %d", len(given), began.Load(), 2*tc.most)
			}
			runtime.KeepAlive(kept)
		})
	}
	runtime.KeepAlive(marked)
}
