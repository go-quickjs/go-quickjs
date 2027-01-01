package vm

import (
	"runtime"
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
//
// How much more is made while one is marked in steps goes by how much a step gets
// done, so the heap has a clock of the test's: on one a collection takes next to no
// time and is made at a stroke, on the other every step is over as it begins.
// On that one it hears of no cycle of Go's: after each a small heap is collected that
// has made as much as it had, before it has grown enough for a mark in steps to be due,
// and under the stress of collections that is at a stroke.
func TestDeadTemplatesAreCollected(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		jit   bool
		tick  time.Duration // by how much the clock is on at each look at it
		limit uint64        // of the records' bytes
	}{
		// One major collection for each 4 MB allocated, not once the records
		// alone are the 16 MB a heap may grow to before one.
		{false, time.Microsecond, 6 << 20},
		{true, time.Microsecond, 6 << 20},
		// The steps of a mark make what is left of it as the 16 MB are allocated
		// that it is given at the least (stepAllow).
		{false, 10 * time.Millisecond, (6 + 16) << 20},
		{true, 10 * time.Millisecond, (6 + 16) << 20},
	} {
		jit := c.jit
		if jit && !jitBuilt {
			continue
		}
		now := time.Duration(0)
		clock := func() time.Duration { now += c.tick; return now }
		cfg, slow := Config{JIT: jit, HeapHooks: &heap.ReserveHooks{Clock: clock}}, c.tick >= time.Millisecond
		if slow {
			cfg.HeapHooks = stepsAwayFromLimit(cfg.HeapHooks)
			cfg.test = &testConfig{heapSteps: &heap.StepMode{On: true}}
		}
		r := newTestRuntime(t, cfg)
		if slow {
			noGoCycles(t, r)
		}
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
		steps := r.heap.Steps()
		t.Logf("jit %v, tick %v: %d templates at most, %d minor and %d major collections, %d marks in steps, %d KB of records at most", jit, c.tick, most, st.MinorGCs, st.MajorGCs, steps.Opened, bytes>>10)
		if most > runs*3/2 || st.MajorGCs == 0 {
			countErrorf(t, "jit %v, tick %v: %d templates are held at once of %d made, after %d major collections", jit, c.tick, most, 3*runs, st.MajorGCs)
		}
		// The process's stress may have every collection a major one at a stroke.
		if slow && steps.Opened == 0 && heapChecksDefault.Stress != heap.StressMajor {
			t.Errorf("jit %v, tick %v: no mark is made in steps", jit, c.tick)
		}
		if bytes > c.limit {
			countErrorf(t, "jit %v, tick %v: records keep %d KB, want at most %d (%+v)", jit, c.tick, bytes>>10, c.limit>>10, steps)
		}
		// All there is to a record is given back with it.
		r.heap.CollectMajor()
		left := r.heap.MemoryStats().RecordBytes
		if left > 1<<20 {
			t.Errorf("jit %v, tick %v: %d KB of records are left with nothing running", jit, c.tick, left>>10)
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
		// What the last run left goes: forty together were 900 MB on Go's heap, which
		// keeps the addresses it has had from the tests to come where they have 32 bits.
		runtime.GC()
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
