package vm

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// TestProgramKeepsItsTemplates runs a Program again and again: from its second
// run on its runs make no template, whose tables were most of what a run of a
// small one allocated and which only a major collection frees.
func TestProgramKeepsItsTemplates(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			continue
		}
		for _, s := range rerunScripts {
			r := newTestRuntime(t, Config{JIT: jit})
			noGoCycles(t, r)
			fn := compileForTest(t, s.src)
			want := ""
			count := 0
			for run := 1; run <= 300; run++ {
				v := runProgramForTest(t, r, fn)
				if got := r.strGo(mustString(t, r, v)); want == "" {
					want = got
				} else if got != want {
					t.Fatalf("%s, jit %v: run %d is %s, the first %s", s.name, jit, run, got, want)
				}
				if run == 2 {
					r.heap.CollectMajor()
					count = r.heap.RecordCount(heap.RecordTemplate)
				}
			}
			r.heap.CollectMajor()
			if got := r.heap.RecordCount(heap.RecordTemplate); got > count {
				countErrorf(t, "%s, jit %v: %d templates after 300 runs, %d after 2", s.name, jit, got, count)
			}
			p := programsForTest(r).byCode[weak.Make(fn)]
			if p == nil || p.kept == 0 {
				countErrorf(t, "%s, jit %v: the program's template is not kept", s.name, jit)
				continue
			}
			kept := r.templateTable[p.kept]
			runProgramForTest(t, r, fn)
			if p.kept == 0 || r.templateTable[p.kept] != kept {
				t.Errorf("%s, jit %v: a run took another template than the one kept", s.name, jit)
			}
		}
	}
}

// noGoCycles has r hear of no cycle of Go's collector until the test ends: each,
// which any test beside it may bring on, has the next turn make a major
// collection of a small heap, and two of them within a run are two it has not
// run between. It would hear by its canary, or by the count of the cycles.
func noGoCycles(t testing.TB, r *Runtime) {
	canary := new([4]uint64)
	r.goGCCanary = weak.Make(canary)
	r.heap.HoldCycles()
	t.Cleanup(func() { runtime.KeepAlive(canary) })
}

// TestNoGoCyclesHearsOfNone has a runtime under noGoCycles leave garbage at each
// of its turns and cycles of Go's be counted between them, more than it takes to
// hear by the count: no poll hears of one, and no major collection is made. The
// same runtime makes one once its canary is dropped.
func TestNoGoCyclesHearsOfNone(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	holdCollector(t) // no cycle but those
	// The script makes no major collection by itself, whatever the process's settings.
	checks := heapChecksDefault
	checks.Stress, checks.Every = 0, 0
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &checks, heapSteps: &heap.StepMode{On: true}}})
	garbage := compileForTest(t, `for (let i = 0; i < 20000; i++) ({ i, next: [i] }); 0`)
	turn := func() (majors uint64) {
		t.Helper()
		for was := gopace.Passed(); gopace.Passed() == was; {
			runtime.GC()
			runtime.Gosched() // for the goroutine that counts it
		}
		before := r.heap.MemoryStats().MajorGCs
		if _, err := r.Run(garbage); err != nil {
			t.Fatal(err)
		}
		return r.heap.MemoryStats().MajorGCs - before
	}
	turn()
	noGoCycles(t, r)
	canary := r.goGCCanary
	for i := range 6 {
		if n := turn(); n != 0 || r.goGCCanary != canary {
			t.Fatalf("%d major collections at the turn after cycle %d, another canary %v; want none, and the same", n, i+1, r.goGCCanary != canary)
		}
	}
	r.goGCCanary = weak.Pointer[[4]uint64]{} // as a cycle of Go's leaves it
	if turn() == 0 {
		t.Error("no major collection once the canary is gone: the turns had nothing to hear of")
	}
}

func mustString(t *testing.T, r *Runtime, v Value) String {
	t.Helper()
	s, err := r.ToString(v)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestProgramLetsGoOfItsTemplates has a Program stop running: the first run
// keeps no template, and those kept later go at the major collection that
// finds no run since the one before, with the code they name, which the
// realm's table must not hold for a program the host has dropped. Run again, the
// program answers as before, on templates made anew.
func TestProgramLetsGoOfItsTemplates(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	noGoCycles(t, r)
	fn := compileForTest(t, `var o = {a: 1, b: 2}, e = {}; e.x = o.a; (function (p) { return p.a + p.b + e.x })(o)`)
	run := func() {
		t.Helper()
		if v := runProgramForTest(t, r, fn); v.Number() != 4 {
			t.Fatalf("the program returns %v, want 4", v.Number())
		}
	}
	site := func() *programSites { return programsForTest(r).byCode[weak.Make(fn)] }
	r.heap.CollectMajor()
	before := r.heap.RecordCount(heap.RecordTemplate)
	run()
	if site().kept != 0 {
		t.Error("a program run once keeps its template")
	}
	run()
	run()
	if site().kept == 0 {
		countSkipf(t, "a program run again keeps no template")
	}
	r.heap.CollectMajor()
	if site().kept == 0 {
		// Under stress another came since the run.
		countErrorf(t, "a major collection let go of the template of a program that ran since the last")
	}
	r.heap.CollectMajor()
	if site().kept != 0 {
		t.Error("the template of a program that has not run between two major collections is kept")
	}
	if got := r.heap.RecordCount(heap.RecordTemplate); got > before {
		t.Errorf("%d templates are left of the program, %d before it ran", got, before)
	}
	for range 5 {
		run()
	}
}

// TestProgramRunsInItself runs a Program from a function it calls, on the
// templates its outer run is on.
func TestProgramRunsInItself(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			continue
		}
		r := newTestRuntime(t, Config{JIT: jit})
		fn := compileForTest(t, `
			var depth = (globalThis.depth || 0) + 1;
			function at(o) { return o.d * 10 + o.r }
			var mine = {d: depth, r: depth < 4 ? again() : 0};
			depth--;
			at(mine)`)
		again := r.NewFunction("again", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			return RunProgram[struct{}](r, fn)
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("again"), again); err != nil {
			t.Fatal(err)
		}
		for i := range 200 {
			if v := runProgramForTest(t, r, fn); v.Number() != 10+20+30+40 {
				t.Fatalf("jit %v, run %d: the program returns %v, want 100", jit, i, v.Number())
			}
		}
	}
}

// TestStressedReruns makes TestStressedPrograms's checks of Programs run again: what a run finds in
// the caches the one before left is alive, wherever collections came between.
func TestStressedReruns(t *testing.T) {
	t.Parallel()
	for _, s := range rerunScripts {
		for _, m := range stressModes {
			for _, stress := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
				t.Run(fmt.Sprintf("%s/%s/%d", s.name, m.name, stress), func(t *testing.T) {
					t.Parallel()
					r := newTestRuntime(t, m.cfg(Config{}))
					if m.made != nil {
						m.made(r)
					}
					r.heap.SetChecks(heap.Checks{Stress: stress, VerifyHeap: true})
					r.atoms.keepDead = true
					fn := compileForTest(t, s.src)
					want := ""
					for run := 1; run <= 6; run++ {
						if got := r.strGo(mustString(t, r, runProgramForTest(t, r, fn))); want == "" {
							want = got
						} else if got != want {
							t.Fatalf("run %d is %s, the first %s", run, got, want)
						}
						if run == 4 {
							// Not run between two: prepared anew.
							r.heap.CollectMajor()
							r.heap.CollectMajor()
						}
					}
					r.ApartHeap()
				})
			}
		}
	}
}
