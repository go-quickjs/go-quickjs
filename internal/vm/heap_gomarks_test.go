package vm

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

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

// TestDroppedGoByCleanupsAlone: where Go marks whenever the heap would look for
// dropped cells, and it never looks, Go's cleanups tell of them.
func TestDroppedGoByCleanupsAlone(t *testing.T) {
	// Serial: forces collections.
	r := newTestRuntime(t, Config{})
	asked := 0
	r.heap.GoMarks = func() bool { asked++; return true }
	before := r.heap.HostRootsLiveCount()
	const dropped = 64
	for range dropped {
		r.NewHostRoot(Obj(r.NewObject()))
	}
	left := dropped
	for end := time.Now().Add(10 * time.Second); left > 0 && time.Now().Before(end); time.Sleep(time.Millisecond) {
		runtime.GC()
		r.GC()
		left = r.heap.HostRootsLiveCount() - before
	}
	if left > 0 || asked == 0 {
		t.Errorf("%d of %d dropped roots left, %d looks refused", left, dropped, asked)
	}
}
