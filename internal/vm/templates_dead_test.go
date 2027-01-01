package vm

import (
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestDeadTemplatesAreCollected runs a small script's code many times as
// Eval runs it, whose templates nothing keeps for the next run (a Program's
// are, TestProgramKeepsItsTemplates): each run makes templates of the code,
// whose tables are Go's memory and which only a major collection of the
// engine heap frees. The heap counts them, or a script that allocates next to
// nothing else has it wait for one for good: 150,000 runs held 734 MB.
func TestDeadTemplatesAreCollected(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			continue
		}
		r := newTestRuntime(t, Config{JIT: jit})
		fn := compileForTest(t, `
			var o = {a: 1, b: 2};
			function f(p) { return p.a + p.b + o.a }
			function g(p) { return f(p) + o.b }
			var s = 0;
			for (var i = 0; i < 3; i++) s += g(o);
			s`)
		const runs = 20000
		most, bytes := 0, uint64(0)
		for range runs {
			v, err := r.Run(fn)
			if err != nil {
				t.Fatal(err)
			}
			if v.Number() != 18 {
				t.Fatalf("the program returns %v, want 18", v.Number())
			}
			most = max(most, r.heap.RecordCount(heap.RecordTemplate))
			bytes = max(bytes, r.heap.MemoryStats().RecordBytes)
		}
		st := r.heap.MemoryStats()
		t.Logf("jit %v: %d templates at most, %d minor and %d major collections, %d KB of records at most", jit, most, st.MinorGCs, st.MajorGCs, bytes>>10)
		if most > runs*3/2 || st.MajorGCs == 0 {
			countErrorf(t, "jit %v: %d templates are held at once of %d made, after %d major collections", jit, most, 3*runs, st.MajorGCs)
		}
		// One major collection for each 4 MB allocated, not once the records
		// alone are the 16 MB a heap may grow to before one.
		// While one is marked in steps, more are made.
		limit := uint64(6 << 20)
		if r.heap.Steps().Opened != 0 {
			limit = 8 << 20
		}
		if bytes > limit {
			countErrorf(t, "jit %v: records keep %d KB, want at most %d", jit, bytes>>10, limit>>10)
		}
		// All there is to a record is given back with it.
		r.heap.CollectMajor()
		left := r.heap.MemoryStats().RecordBytes
		if left > 1<<20 {
			t.Errorf("jit %v: %d KB of records are left with nothing running", jit, left>>10)
		}
	}
}

// TestDeadTemplatesWithoutGosCycles is the same where Go's collector makes no cycle,
// for whose sake a heap is collected as well: its own growth has to be enough. It
// was not where a step was cut short and the mark then thought to have kept more than
// it had left in use (noteLeft).
func TestDeadTemplatesWithoutGosCycles(t *testing.T) {
	// Serial: holds the collector off.
	holdCollector(t)
	for i := range 40 {
		// The machine has other work now and then, by which a step is cut short.
		now, reads := time.Duration(0), 0
		clock := func() time.Duration {
			if now += time.Microsecond; reads%(7+i) == 0 {
				now += 4 * time.Millisecond
			}
			reads++
			return now
		}
		r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{Clock: clock}, test: &testConfig{
			heapSteps:  &heap.StepMode{On: i%8 != 0},
			heapChecks: &heap.Checks{Poison: i%8 < 6},
		}})
		fn := compileForTest(t, `
			var o = {a: 1, b: 2};
			function f(p) { return p.a + p.b + o.a }
			function g(p) { return f(p) + o.b }
			var s = 0;
			for (var i = 0; i < 3; i++) s += g(o);
			s`)
		bytes := uint64(0)
		for range 8000 {
			if _, err := r.Run(fn); err != nil {
				t.Fatal(err)
			}
			bytes = max(bytes, r.heap.MemoryStats().RecordBytes)
		}
		if bytes > 8<<20 {
			t.Fatalf("run %d: records keep %d KB, want 8192 at most: %+v", i, bytes>>10, r.heap.Steps())
		}
		r.BeginClose()
		r.Close()
		r.ReleaseClosed()
		r.EndUse()
	}
}
