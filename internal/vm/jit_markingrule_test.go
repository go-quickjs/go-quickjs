//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// jitMarkingWork is what one run of a test of the micro-benchmarks did that
// a breach of the marking rule changes: its calls of Go, the times native
// code left for Go, the runs the interpreter finished, and the records of
// exits Go applied (jitRegApplyRecords, jit.ApplyExit), which native code
// applies itself as it leaves (mir's recordsTail).
type jitMarkingWork struct{ calls, hosts, interpreted, records uint64 }

// TestJITSameWorkWhileMarking holds native code to internal/jit/README.md's
// rule for the write barrier: a path compiled natively does the same work
// whether the collector marks or not. Every test of the micro-benchmarks
// (internal/v8bench's microbench.js and microbench_extra.js, which between
// them reach most of what the JIT makes natively) is warmed up and then run
// once, in a runtime whose native code sees the collector idle and in one
// whose native code sees it marking throughout (jitMarkingForTest), the
// collector itself held off in both so that only the flag differs, and the
// engine heap allocating from empty blocks alone (SetFreshBlocks): native
// code that boxes a 64-bit element calls Go at the end of each hole, and two
// runs that both saw the collector idle differed by where the holes lay. Each
// test must make as many calls of Go, leave native code as often, have
// the interpreter finish as many runs and have Go apply as many records in
// the one as in the other. A test that differs names a path that leaves
// native code, or calls Go, for the marking's sake, which is to be brought
// to the rule, not listed here. Its runtimes never wait while the collector
// marks (GCYieldOff): the rule's one exception, a runtime that waits at
// one P, is what WithGCYield chooses, not a path's (internal/jit/README.md).
func TestJITSameWorkWhileMarking(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src, names := jitMarkingCorpus(t)
	jitMarkingCompare(t, src, names, nil)
}

// TestJITSameWorkWhileMarkingSeesCollections has a collection come into
// the first attempt's idle run of the stack form, before each test's
// counted run, as the process's memory limit put them into a macOS
// runner's (jitMarkingCompare): the tests whose work a collection changes
// there -- the megamorphic cache emptied, weak maps' entries cleared --
// must not be taken for breaches of the marking rule, and the runs are
// made again.
func TestJITSameWorkWhileMarkingSeesCollections(t *testing.T) {
	// Serial: holds the collector off (jitMarkingHeldForTest) and forces
	// collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src, _ := jitMarkingCorpus(t)
	names := []string{"string_indexOf", "string_prepend_read", "subclass_new", "subclass_new2", "upvalue_string_append", "weak_map_delete", "weak_map_set"}
	attempt := jitMarkingCompare(t, src, names, func(attempt int, form string, marking bool, _ *Runtime) {
		if attempt == 1 && form == "stack form" && !marking {
			for epoch := jitGCEpoch.Load(); jitGCEpoch.Load() == epoch; {
				runtime.GC()
				time.Sleep(time.Millisecond)
			}
		}
	})
	// A cycle's count that comes late has a later attempt's runs made again
	// too, as it should.
	if attempt < 2 {
		t.Errorf("compared the runs of attempt %d, which the test's collections came into", attempt)
	}
}

// TestJITSameWorkWhileMarkingSeesLateCounts has the JIT's count of the
// collector's cycles (jitGCEpoch) come into the first attempt's idle run
// of register code, before each test's counted run, with no collection:
// as a finalizer the hold's collections made due comes in late, after the
// hold has begun (jitMarkingHeldForTest). It empties the megamorphic cache
// at the run's next look (flush), and the reads and additions that found
// their entries there before call Go again, in that run alone: the runs
// are made again, not compared.
func TestJITSameWorkWhileMarkingSeesLateCounts(t *testing.T) {
	// Serial: holds the collector off (jitMarkingHeldForTest) and moves the
	// process's count of the collector's cycles.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src, _ := jitMarkingCorpus(t)
	names := []string{"mega_add", "mega_late", "mega_read"}
	attempt := jitMarkingCompare(t, src, names, func(attempt int, form string, marking bool, r *Runtime) {
		if attempt == 1 && form == "register code" && !marking {
			// The count, and the look a poll of the counted run makes.
			jitGCEpoch.Add(1)
			r.jit.flush()
		}
	})
	if attempt < 2 {
		t.Errorf("compared the runs of attempt %d, which the test's late counts came into", attempt)
	}
}

// jitMarkingAttempts is how many times jitMarkingCompare makes its four
// runs before it gives up on runs that no collection entered.
const jitMarkingAttempts = 3

// jitMarkingGroup is how many tests a hold of jitMarkingCompare's runs
// holds. A hold costs a collection and a wait for its count, a few
// milliseconds: one a test made the comparison take three times as long.
const jitMarkingGroup = 16

// jitMarkingCompare runs the tests names of src as TestJITSameWorkWhileMarking
// does, in its four runs -- the stack form and register code, each with
// native code seeing the collector idle and marking -- and compares what
// each test did in them. disturb, if not nil, is called in each run between
// a test's warm-ups and its counted run, with the attempt (from 1), the
// run's form and whether it is the marking run: a test's way of putting a
// collection where the process's memory limit may. It returns the attempt
// whose runs were compared.
//
// The runs hold the collector's count and the cache's clocks, in a JIT
// memory that holds all they compile (jitMarkingHeldForTest,
// jitMarkingBudget), so that the cache keeps, flushes and reclaims alike
// whether native code sees the collector marking or not: each group of
// jitMarkingGroup tests in a hold of its own (jitMarkingHeld), so that
// what a hold lets the heap grow by is a few tests' allocations, not the
// corpus'. The process's memory limit (heavyMemoryLimitFor) still has the
// collector run where the heap reaches it, held or not, and a collection
// in one run and not the other moves the collector's count (jitGCEpoch),
// which empties the megamorphic cache, and clears weak maps' entries,
// there alone. When each run held the collector over the whole corpus,
// about 1 GB of allocations, a macOS runner of 7 GB -- whose memory
// available, as vm_stat counts it, is small while the checkptr lane runs
// beside this one -- had subclass_new make 771 calls of Go in one run and
// 259 in the other, and weak_map_set none and 256,526; at a limit of 1.5
// GB (QUICKJS_VM_MEMORY=2GiB) any machine does the same, with native code
// seeing the collector idle in both runs. So runs into whose holds a
// collection came are not compared: the four are made again, and a
// collection in every attempt fails the test for what it is, not as a
// breach of the rule.
func jitMarkingCompare(t *testing.T, src string, names []string, disturb func(attempt int, form string, marking bool, r *Runtime)) int {
	t.Helper()
	if heapChecksDefault.Stress != 0 {
		t.Skip("no result: a collection is forced at every safepoint, and comes into every run")
	}
	var plain, marking, regPlain, regMarking map[string]jitMarkingWork
	var plainCache, markingCache, regPlainCache, regMarkingCache jitMarkingCache
	attempt := 1
	for ; ; attempt++ {
		hook := func(form string, marking bool) func(*Runtime) {
			if disturb == nil {
				return nil
			}
			return func(r *Runtime) { disturb(attempt, form, marking, r) }
		}
		var c [4]int
		plain, plainCache, c[0] = jitMarkingRun(t, src, names, false, hook("stack form", false))
		marking, markingCache, c[1] = jitMarkingRun(t, src, names, true, hook("stack form", true))
		// And each run by native code made from its register code
		// (jitRegRun), named "reg:" and the test's name.
		regPlain, regPlainCache, c[2] = jitMarkingRegRun(t, src, names, false, hook("register code", false))
		regMarking, regMarkingCache, c[3] = jitMarkingRegRun(t, src, names, true, hook("register code", true))
		if c == [4]int{} {
			break
		}
		if attempt == jitMarkingAttempts {
			t.Fatalf("no result: collections, or their counts, came into the runs' holds in each of %d attempts, the memory limit %d MB (stack form, idle and marking; register code, idle and marking: %v holds): their work cannot be compared", attempt, debug.SetMemoryLimit(-1)>>20, c)
		}
		t.Logf("attempt %d: collections, or their counts, came into the runs' holds (stack form, idle and marking; register code, idle and marking: %v holds), the memory limit %d MB; running them again", attempt, c, debug.SetMemoryLimit(-1)>>20)
	}
	for _, c := range [][2]jitMarkingCache{{plainCache, markingCache}, {regPlainCache, regMarkingCache}} {
		switch p, m := c[0], c[1]; {
		case p.evicted != m.evicted || p.refused != m.refused || p.flushed != m.flushed:
			t.Errorf("the JIT's cache differs from run to run (%s): %+v, and while marking %+v: a run's work depends on more than the marking", p.form, p, m)
		case p.evicted != 0 || p.refused != 0:
			t.Errorf("the JIT's cache ran out of room (%s): %+v; jitMarkingBudget is to hold all the runs compile", p.form, p)
		default:
			t.Logf("the JIT's cache, %s: %+v, and while marking %+v", p.form, p, m)
		}
	}
	all := append([]string(nil), names...)
	for _, name := range names {
		all = append(all, "reg:"+name)
		plain["reg:"+name], marking["reg:"+name] = regPlain[name], regMarking[name]
	}
	differ := 0
	for _, name := range all {
		p, m := plain[name], marking[name]
		why, known := jitMarkingBreaches[name]
		switch {
		case p != m && !known:
			differ++
			t.Errorf("%s: %d calls of Go, %d exits, %d finished in the interpreter, %d records Go applied; while marking %d, %d, %d, %d: a path leaves native code or calls Go for the marking's sake (internal/jit/README.md, the write barrier's rule)",
				name, p.calls, p.hosts, p.interpreted, p.records, m.calls, m.hosts, m.interpreted, m.records)
		case p != m:
			differ++
			t.Logf("%s, a known breach (%s): %d calls of Go, %d exits; while marking %d, %d", name, why, p.calls, p.hosts, m.calls, m.hosts)
		case known:
			t.Errorf("%s does the same work while marking now: take it out of jitMarkingBreaches", name)
		}
	}
	t.Logf("%d tests of the micro-benchmarks, in both forms, %d differ while marking, %d of them known", len(names), differ, len(jitMarkingBreaches))
	return attempt
}

// jitMarkingSteps is how the runs' heaps mark where the process's mark in steps
// (heapSteps): a mark is opened by the first minor collection of each group and
// held open over all of it. Left to the clock, as a script's are, the steps and
// the last one fell elsewhere in each run, and with them the minor collections,
// at which native code asks Go for room: a sixth of the tests made a few calls
// more or fewer, in two runs that both saw Go's collector idle as well. The
// look at all that is old after each step is left out: what it allocates, for
// every one of the tests, came to more than theirs may (jitMarkingAllocLimit).
func jitMarkingSteps() *testConfig {
	if !heapSteps.On {
		return nil
	}
	checks := heapChecksDefault
	checks.Poison = false
	return &testConfig{heapChecks: &checks, heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 20_000, Hold: 1 << 20}}
}

// jitMarkingClean has r's heap swept, all of it, and where marks are to be held
// open (jitMarkingSteps) one opened, which the minor collection does: left to the
// first that a group's tests make for what they allocate, a group that allocates
// less than a nursery had none. A cycle of Go's that has run since is heard of
// first: at the group's first test it had the heap collected once more, in one of
// two runs, and the mark opened anew.
func jitMarkingClean(r *Runtime) {
	r.PollGoGC()
	r.heap.CollectMajor()
	if jitMarkingSteps() != nil {
		r.heap.CollectMinor()
	}
}

// jitMarkingStepped fails t where r was to have marks held open
// (jitMarkingSteps) and had none in one of the groups of names.
func jitMarkingStepped(t *testing.T, r *Runtime, names []string) {
	t.Helper()
	groups := (len(names) + jitMarkingGroup - 1) / jitMarkingGroup
	if s := r.heap.Steps(); jitMarkingSteps() != nil && (s.Opened < uint64(groups) || !r.heap.MarkOpen()) {
		t.Errorf("%d marks in steps were opened over %d groups of tests, the last still open: %v; want one in each: %+v", s.Opened, groups, r.heap.MarkOpen(), s)
	}
}

// jitMarkingBreaches are the tests of the micro-benchmarks whose paths still
// leave native code, or call Go, while the collector marks, each with what
// does. The list only shrinks: a path brought to the rule is taken out of it
// (the test fails while it is listed and keeps the rule), and no path is
// added to it -- a new native path keeps the rule or is not compiled
// natively.
var jitMarkingBreaches = map[string]string{}

// jitMarkingMore are tests of paths with stores of their own that no
// micro-benchmark takes: a for...in over an object with index keys and names
// (mir's forInStartRecord).
const jitMarkingMore = `
function more_for_in_record(n) {
	var o = { b: 1, 3: 2, 1: 3, a: 4 }, c = 0;
	for (var j = 0; j < n; j++)
		for (var k in o)
			c += k.length;
	return n;
}
`

// jitMarkingCorpus is the micro-benchmarks' source, without microbench.js's
// own driver, with jitMarkingMore, and the names of their tests: each
// function of one argument, n, but the async ones, whose work runs in jobs
// after their call returns, and those that compile functions anew, with the
// Function constructor this package leaves to its host: carried_short's loop
// is the code they run.
func jitMarkingCorpus(t *testing.T) (string, []string) {
	t.Helper()
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Skipf("no micro-benchmarks: %v", err)
		}
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	bench := read("../v8bench/microbench.js")
	if end := strings.LastIndex(bench, "\nif (typeof scriptArgs === \"undefined\")"); end > 0 {
		bench = bench[:end+1]
	}
	src := bench + read("../v8bench/microbench_extra.js") + jitMarkingMore
	seen := map[string]bool{}
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^function (\w+)\s*\(n\)`).FindAllStringSubmatch(src, -1) {
		if name := m[1]; !seen[name] && !strings.HasPrefix(name, "async_") && !strings.HasPrefix(name, "carried_fresh") {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) < 100 {
		t.Fatalf("only %d tests found in the micro-benchmarks", len(names))
	}
	return src, names
}

// jitMarkingRun warms each test up and counts what its next run does, in a
// fresh runtime, native code seeing the collector marking if marking,
// calling disturb, if not nil, between the two. It returns the work and the
// cache, and in how many of its holds a collection ran all the same
// (jitMarkingHeld): the runtime's making and the corpus' run, and each
// group of jitMarkingGroup tests'. Under checkptr (CI's native boundary) it runs each test as long
// as jitMarkingRegRun does, as two runs of 32 and one of 96 rather than
// three of 64 and one of 256: the code is compiled at its first call
// either way, and runs through the same paths, marking and not, for
// fewer turns of its loops, which took 18 s of the lane there.
func jitMarkingRun(t *testing.T, src string, names []string, marking bool, disturb func(*Runtime)) (map[string]jitMarkingWork, jitMarkingCache, int) {
	t.Helper()
	if marking {
		jitMarkingForTest(t)
	}
	var r *Runtime
	collected := jitMarkingHeld(func() {
		r = jitRuntimeForTest(t, Config{JIT: true, JITMemoryLimit: jitMarkingBudget, GCYieldMode: GCYieldOff, test: jitMarkingSteps()})
		r.heap.SetFreshBlocks(true)
		noGoCycles(t, r)
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	})
	calls := uint64(0)
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
	defer jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = nil })
	before := figuresOf(r)
	work := map[string]jitMarkingWork{}
	warms, warm, counted := 3, "(64)", "(256)"
	if !allocsOrdinary() {
		warms, warm, counted = 2, "(32)", "(96)"
	}
	for group := range slices.Chunk(names, jitMarkingGroup) {
		collected += jitMarkingHeld(func() {
			// Start each group from a clean, swept engine heap so a Go-GC
			// timing difference in an earlier group cannot shift a minor-GC
			// boundary into the middle of a counted run and drain JIT alloc
			// pools in one run alone.
			jitMarkingClean(r)
			for _, name := range group {
				for range warms {
					if _, err := r.Run(compileForTest(t, name+warm)); err != nil {
						t.Fatalf("%s: %v", name, err)
					}
				}
				if disturb != nil {
					disturb(r)
				}
				calls0, hosts0, interpreted0, records0 := calls, uint64(0), uint64(0), uint64(0)
				if r.jit != nil {
					hosts0, interpreted0, records0 = r.jit.hosts, r.jit.interpreted, r.jit.ssaRecords
				}
				if _, err := r.Run(compileForTest(t, name+counted)); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				w := jitMarkingWork{calls: calls - calls0}
				if r.jit != nil {
					w.hosts, w.interpreted, w.records = r.jit.hosts-hosts0, r.jit.interpreted-interpreted0, r.jit.ssaRecords-records0
				}
				work[name] = w
			}
		})
	}
	// What the tests allocate is what their holds let the heap grow by: a
	// test whose n is not a count of operations, each of which takes
	// little, had the corpus at 24 GB, and a runner of CI's has 16.
	after := before.since(t, r, jitMarkingAllocLimit)
	if n := after.bytes; n > jitMarkingAllocLimit {
		// A walk that verifies a collection allocates on Go's heap too.
		t.Errorf("the micro-benchmarks allocated %d MB: a test's n should be small work", n>>20)
	}
	jitMarkingStepped(t, r, names)
	return work, jitMarkingCacheOf(r, "stack form"), collected
}

// jitMarkingRegRun is jitMarkingRun for native code made from register
// code: the corpus compiled in register form, each test's function called
// natively (RegNativeCall) three times from its first call, from its start,
// and then once more counted.
func jitMarkingRegRun(t *testing.T, src string, names []string, marking bool, disturb func(*Runtime)) (map[string]jitMarkingWork, jitMarkingCache, int) {
	t.Helper()
	if marking {
		jitMarkingForTest(t)
	}
	var r *Runtime
	collected := jitMarkingHeld(func() {
		prog := compileForTest(t, src)
		r = jitRuntimeForTest(t, Config{JIT: true, JITMemoryLimit: jitMarkingBudget, GCYieldMode: GCYieldOff, test: jitMarkingSteps()})
		r.heap.SetFreshBlocks(true)
		noGoCycles(t, r)
		if _, err := r.Run(prog); err != nil {
			t.Fatal(err)
		}
	})
	calls := uint64(0)
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
	defer jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = nil })
	work := map[string]jitMarkingWork{}
	for group := range slices.Chunk(names, jitMarkingGroup) {
		collected += jitMarkingHeld(func() {
			// Start each group from a clean, swept engine heap so a Go-GC
			// timing difference in an earlier group cannot shift a minor-GC
			// boundary into the middle of a counted run and drain JIT alloc
			// pools in one run alone.
			jitMarkingClean(r)
			for _, name := range group {
				fn, err := r.GetProp(Obj(r.Global()), r.Intern(name))
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				// Less work than the full runs: runs marking and not, under
				// checkptr, take CI's job past its time.
				for range 2 {
					if res := r.RegNativeCall(fn, []Value{Float(32)}, false); res.Err != nil {
						t.Fatalf("%s: %v", name, res.Err)
					}
				}
				if disturb != nil {
					disturb(r)
				}
				calls0, st0 := calls, r.RegNativeStats()
				if res := r.RegNativeCall(fn, []Value{Float(96)}, false); res.Err != nil {
					t.Fatalf("%s: %v", name, res.Err)
				}
				st := r.RegNativeStats()
				work[name] = jitMarkingWork{calls: calls - calls0, hosts: st.Hosts - st0.Hosts + st.Guards - st0.Guards,
					interpreted: st.Interpreted - st0.Interpreted, records: st.Records - st0.Records}
			}
		})
	}
	if st := r.RegNativeStats(); st.Entries == 0 {
		t.Error("no test ran natively from its register code")
	} else {
		t.Logf("register code, marking %v: %d entries, %d host exits, %d deoptimizations, %d polls", marking, st.Entries, st.Hosts, st.Guards, st.Polls)
	}
	jitMarkingStepped(t, r, names)
	if jitMarkingSteps() != nil {
		t.Logf("the heap's marks: %+v", r.heap.Steps())
	}
	return work, jitMarkingCacheOf(r, "register code"), collected
}

// jitMarkingHeld runs f in a hold of jitMarkingHeldForTest's and returns 1
// if a collection ran in it all the same -- the process's memory limit
// (heavyMemoryLimitFor) has the collector run where the heap reaches it,
// held off or not -- or a cycle's count came into it, and 0 if neither
// did. Each count is a finalizer's, made some time after its cycle, which
// may have ended before the hold: the interpreter's (gcEpoch) lets the
// call caches go mid-turn (releaseRegCallsAtCycle), whose sites then miss
// once each, and the JIT's (jitGCEpoch) empties the megamorphic cache at
// the next poll (flush), whose reads then call Go until it is filled
// again, in the run it came into alone: mega_late made 19 calls of Go in
// a run the JIT's count came into, unseen, and none in the other
// (TestJITSameWorkWhileMarkingSeesLateCounts).
func jitMarkingHeld(f func()) int {
	defer jitMarkingHeldForTest()()
	n, e, je := jitGCCycles(), gcEpoch.Load(), jitGCEpoch.Load()
	f()
	if jitGCCycles() != n || gcEpoch.Load() != e || jitGCEpoch.Load() != je {
		return 1
	}
	return 0
}

// jitMarkingAllocLimit is how much jitMarkingRun's tests may allocate: about
// 1 GB is usual, and 5.7 GB under checkptr, which CI runs them with and which
// keeps far less on the stack.
const jitMarkingAllocLimit = 8 << 30

// jitMarkingHeldForTest holds what else than its program decides a run's
// work, so that jitMarkingRun's two runs differ in the marking alone, until
// the restore it returns is called: the collector off once its cycles'
// counts (jitGCEpoch, and the interpreter's gcEpoch) have settled -- a
// finalizer counts a cycle at some time after it, and a count landing in
// one run emptied the megamorphic cache there (flush), or let its call
// caches go mid-turn (releaseRegCallsAtCycle) -- and the clocks the JIT's cache ages and flushes code by
// held, as every test runtime's are (jit_clocks_test.go), which otherwise
// run on the program's time, and the
// marking runs' calls of the barrier lengthen it: code flushed, or
// reclaimed for room, in one run and not the other was compiled again in
// that run alone. Run so on arm64 under emulation, two rounds of the
// register runs differed, in the first in carried_exit_500 and
// carried_exit_mixed by a call of Go, in the second in nothing; CI's
// arm64 runner under checkptr had typed_sort make 372 calls of Go while
// marking against 371, every other count the same; a flush forced into
// typed_sort's warm-up in one run makes it 374. With the clocks held no
// code ages, and the runtimes' JIT memory (jitMarkingBudget) holds all the
// tests compile: at 8 MiB, the default then, the cache, full, refused compiles
// from the middle of the run on, typed_sort's among them.
//
// The counts settle after one collection, waited for with no other. Each
// is one finalizer that sets itself again as it runs (jitArmEpoch,
// countCycle): a collection leaves it due, and its count's moving says
// it has run and set the next, which only a later collection makes due.
// Collecting again until both had moved would make due again the one
// that had moved first: its count would come after the hold had begun.
// Where a count does not move -- its finalizer ran as the first
// was read, and set the next while the collection marked, which kept it
// -- a second collection is made, and a count it puts into the hold is
// seen (jitMarkingHeld).
func jitMarkingHeldForTest() (restore func()) {
	jitEpochOnce.Do(func() { jitArmEpoch(&jitEpochMark{}) })
	release := holdCollectorNow(nil)
	epoch, e := jitGCEpoch.Load(), gcEpoch.Load()
	runtime.GC()
	for since := time.Now(); jitGCEpoch.Load() == epoch || gcEpoch.Load() == e; {
		if time.Since(since) > time.Second {
			runtime.GC()
			since = time.Now()
		}
		time.Sleep(time.Millisecond)
	}
	return release
}

// jitMarkingBudget is the JIT's memory for jitMarkingRun's runtimes. The
// corpus fills the default budget -- register code's state is counted in
// it (regAccount), the top-level code's literal pools among it -- and
// which code makes room for a compile, or whether there is room, then
// depends on the clocks; with them held none is old, and a compile
// refused room in one run and not the other is no path's work while
// marking. So each run's cache must not run out (jitMarkingCacheOf).
const jitMarkingBudget = 256 << 20

// jitMarkingCache is what a run's JIT cache did that decides what it
// compiled: the code it reclaimed for room and the compiles it found none
// for, and the code it flushed. Two runs that differ in it do not differ
// in the marking alone. What it held at the end is noted, not compared:
// jitMarkingForTest has native code read a flag on the heap in place of
// the runtime's, in its static data, and an address's encoding depends on
// its value: amd64 makes one below 4 GB an immediate and one above a
// constant of the code's pool, and arm64 takes an instruction for each
// 16 bits that are not zero. Where the binary's data lies low -- Linux,
// Go 1.24's Windows binaries -- the stack form's code held 2,880 bytes
// less while marking, and on arm64 either form's differed by tens of
// bytes, the work the same in every test.
type jitMarkingCache struct {
	form                      string
	held                      int64
	evicted, refused, flushed uint64
}

// jitMarkingCacheOf is r's jitMarkingCache.
func jitMarkingCacheOf(r *Runtime, form string) jitMarkingCache {
	c := jitMarkingCache{form: form}
	if s := r.jit; s != nil {
		c.held, c.evicted, c.refused, c.flushed = int64(s.held()), s.evicted, s.refusedRoom, s.flushed
	}
	return c
}
