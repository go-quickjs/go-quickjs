package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestMajorsAmongMinors: where all that a script makes and drops lies on Go's heap, as
// the layouts of an object whose properties come and go, no more than every second
// collection is a major one, however small the heap is.
func TestMajorsAmongMinors(t *testing.T) {
	// Serial: the collector's percent: a cycle of Go's brings a major collection too.
	holdCollector(t)
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
	before := r.heap.MemoryStats()
	stressRun(t, r, `for (let j = 0; j < 100000; j++) {
		const o = {};
		for (let i = 0; i < 20; i++) o["k" + i] = i;
		for (let i = 0; i < 20; i++) delete o["k" + i];
	}`)
	after := r.heap.MemoryStats()
	minors, majors := after.MinorGCs-before.MinorGCs, after.MajorGCs-before.MajorGCs
	t.Logf("%d minor collections, %d major ones", minors, majors)
	if majors < 10 || majors > minors+1 {
		t.Errorf("%d major collections beside %d minor ones, want ten or more, and no more than those", majors, minors)
	}
}
