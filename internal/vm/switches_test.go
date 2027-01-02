package vm

import (
	"fmt"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// A test runs its runtimes in a mode other than the process's -- by the
// native handlers or the Go table's loop, typed code linked or not, native
// code storing as while the collector marks -- by making them so
// (Config's test), never by setting a package's variable, which every
// other runtime in the process would see: tests of different modes then
// run in parallel, each runtime as it was made.
//
// A mode is given to a runtime one of two ways. A test that makes the
// runtime itself says so in its Config (withNative, withTyped). A switch
// a test sets for the rest of it -- nativeMarking, nativeCounting,
// nativeForTest -- is the test's (setTestSwitch): every runtime the test
// and its subtests make from then on is made with it (newTestRuntime),
// whichever helper makes it, and no other test's. A runtime's switches
// are fixed when it is made: one made before the switch is set keeps
// what it was made with.

// newTestRuntime is New for a test or benchmark tb: every runtime the
// package's tests make is made by it, with the test binary's defaults
// (testDefaults) and the switches tb set (testConfigFor), and the stack it
// gives back when released checked clear (withReleaseCheck). It is released
// as tb ends (releaseAtEnd).
func newTestRuntime(tb testing.TB, cfg Config) *Runtime {
	if cfg.test == nil || cfg.test.released == nil {
		cfg = cfg.withReleaseCheck(tb, new(bool))
	}
	r := New(testConfigFor(tb, cfg))
	if r.initErr != nil && cfg.HeapHooks == nil {
		tb.Helper()
		tb.Fatalf("the test's runtime was not made: %v", r.initErr)
	}
	r.IdleClock(nil, false) // a test collects by the heap, while no call is under way
	e := testEntryOf(tb)
	e.mu.Lock()
	e.runtimes = append(e.runtimes, weak.Make(r))
	e.mu.Unlock()
	if r.heap != nil {
		r.heap.SetFreshBlocks(e.freshBlocks.Load())
	}
	releaseAtEnd(tb, r) // first, so that it runs after what else looks at r
	checkLayoutTree(tb, r)
	checkApartHeap(tb, r)
	for _, made := range testRuntimeMade {
		made(tb, r)
	}
	endLooks(tb, r) // last, so that it runs before what looks at r
	return r
}

// endLooks has r looked at no more as tb ends, whatever clock the test has given it: by
// that clock, or as a cycle of Go's ends, on another goroutine. It waits for the look that
// is under way, and one that comes later leaves the heap alone, which what tests check at
// their ends reads without taking r. It leaves alone what they leave alone. It holds r
// weakly, as they do.
func endLooks(tb testing.TB, r *Runtime) {
	w := weak.Make(r)
	tb.Cleanup(func() {
		defer func() {
			if p := recover(); p != nil {
				tb.Errorf("a look at the runtime panicked, and no call was told: %v", p)
			}
		}()
		if r := w.Value(); r != nil && !tb.Failed() && !r.heapClosed {
			r.IdleClock(nil, false)
		}
	})
}

// releaseAtEnd closes r as tb ends, where the test has not, and releases its
// heap: the runtime's Close leaves that to its caller, and a heap no one
// releases keeps its memory until a cycle of Go's collector, which knows
// nothing of its size, happens to come. It holds r weakly, as a test of what
// a runtime lets go of may be tb. A test that has failed may have left a
// goroutine running r, which must not lose the heap under it.
func releaseAtEnd(tb testing.TB, r *Runtime) {
	w := weak.Make(r)
	tb.Cleanup(func() {
		if r := w.Value(); r != nil && !tb.Failed() && !r.heapClosed {
			if err := lookAtEnd(r); err != nil {
				tb.Errorf("as the test ends: %v", err)
				return
			}
			r.Close()
			r.ReleaseClosed()
		}
	})
}

// lookAtEnd has a heap whose marks are held open for a test (heap.StepMode's
// Every) look at all it has once more: a minor collection, which opens a mark
// where none is and makes a step, and a major one, which ends the mark and
// compares it with one at a stroke. What the test did after its last
// collection nothing else has looked at, nor at what a mark still open has not
// come to. It leaves alone a runtime that something still runs in.
func lookAtEnd(r *Runtime) (err error) {
	steps := heapSteps
	if r.test != nil && r.test.heapSteps != nil {
		steps = *r.test.heapSteps
	}
	if steps.Every == 0 || r.heap == nil || r.heap.Broken() || r.left || r.frameDepth+r.entryDepth+r.hostCalls != 0 || r.heap.NoGC() != 0 {
		return nil
	}
	defer func() {
		if e := recover(); e != nil {
			err = fmt.Errorf("%v", e)
		}
	}()
	looksAtEnd.Add(1)
	r.heap.CollectMinor()
	r.heap.CollectMajor()
	return nil
}

// looksAtEnd counts lookAtEnd's looks.
var looksAtEnd = testCheckRuns("ends")

// testRuntimeMade are told of each runtime a test makes: what a build's
// tests check of every one, set by inits.
var testRuntimeMade []func(tb testing.TB, r *Runtime)

// checkApartHeap fails tb, as it ends, where an object still live in r has
// its values in a table of its own and its layout does not say so
// (shapeapart.go): code compiled for the layout would read them where they
// are not. It holds r weakly, as a test of what a runtime lets go of may be
// tb. It walks r's heap, which nothing else may use then: a test whose
// goroutines have runtimes waits for them to be done with them, closing
// included. A heap a panic left in the middle of a collection it leaves
// alone, and one of a test that has failed: that is the fault to show. A
// panic of the walk's own is an error, since one here would hide the test's.
func checkApartHeap(tb testing.TB, r *Runtime) {
	w := weak.Make(r)
	tb.Cleanup(func() {
		defer func() {
			if p := recover(); p != nil {
				tb.Errorf("the walk of the heap at the end: %v", p)
			}
		}()
		if r := w.Value(); r != nil && !tb.Failed() && r.stack != nil && !r.heapClosed && !r.heap.Broken() {
			if h := r.ApartHeap(); h.Unmarked != 0 {
				tb.Errorf("%d objects apart whose layouts do not say so; the first: %v", h.Unmarked, h.First)
			}
		}
	})
}

// checkLayoutTree fails tb, as it ends, where r's tree of layouts is not what its
// layouts make it (layoutTreeFaults). ShapeStats and the benchmarks' reports go by
// its count, and which object has a layout of its own by what each layout counts.
// It leaves the heaps alone that checkApartHeap does.
func checkLayoutTree(tb testing.TB, r *Runtime) {
	w := weak.Make(r)
	tb.Cleanup(func() {
		if r := w.Value(); r != nil && !tb.Failed() && r.shapes != nil && r.stack != nil && !r.heapClosed && !r.heap.Broken() {
			if bad := layoutTreeFaults(r); bad != "" {
				tb.Error(bad)
			}
		}
	})
}

// layoutTreeFaults says where the count of r's shared layouts (shapeTree.count)
// is not that of the layouts registered in its table -- one counted twice, not
// counted out as a collection found it dead, or counted out for a layout of one
// object, which is in no count -- where a layout's transitions lead to one that is
// dead or not to one that lives, and where what it counts of those that something
// remembers (keptOut) is not what there is. One that crowdLayouts has filled
// counts what it was given.
func layoutTreeFaults(r *Runtime) string {
	if n := countLayoutsForTest(r); n != r.shapes.count {
		return fmt.Sprintf("the tree counts %d layouts, its table has %d", r.shapes.count, n)
	}
	kept := map[*shape]int{}
	for _, s := range r.shapeTable {
		if s == nil || s.tree != r.shapes || s.unique {
			continue
		}
		if s.next != nil && (s.next.recordDead || s.moreAt(s.nextEdge().word()) != nil) {
			return fmt.Sprintf("the first transition of a layout of %d keys leads to a dead one %v, or is among the rest", s.n, s.next.recordDead)
		}
		for _, c := range s.more {
			if c.recordDead && len(r.shapes.gone) == 0 || c.parent != s {
				return fmt.Sprintf("a transition of a layout of %d keys leads to a layout that is dead %v, or grown from another %v", s.n, c.recordDead, c.parent != s)
			}
		}
		if s.side != nil && s.side.rec != nil && s.side.rec != s.more[recordEdge.word()] {
			return fmt.Sprintf("a layout of %d keys names a child by the key of a record that is not among its transitions, dead %v", s.n, s.side.rec.recordDead)
		}
		p := s.parent
		if p == nil {
			continue
		}
		if s.marks&(shapeSeen|shapeProgram) != 0 {
			kept[p]++
		}
		if p.recordDead || p.transitionTo(shapeEdge{s.key, s.flags}) != s {
			return fmt.Sprintf("a layout of %d keys is not found from its parent, which is dead %v", s.n, p.recordDead)
		}
	}
	for _, s := range r.shapeTable {
		if s != nil && s.tree == r.shapes && !s.unique && int(s.keptOut) != kept[s] && s.keptOut < maxShapeFanout {
			return fmt.Sprintf("a layout of %d keys counts %d transitions that something remembers, and has %d", s.n, s.keptOut, kept[s])
		}
	}
	return ""
}

// countLayoutsForTest is how many shared layouts r's table has.
func countLayoutsForTest(r *Runtime) int {
	n := 0
	for id, s := range r.shapeTable {
		if s != nil && s.recordID == uint32(id) && s.tree == r.shapes && !s.unique {
			n++
		}
	}
	return n
}

// testRuntimesOf is the runtimes tb has made so far: not those of the
// tests it is a subtest of, which subtests run in parallel would each
// switch and switch back at once (jitTestSwitch) -- a race the race
// detector found where TestJITRangeErrorAtInterpretersDepth's parallel
// subtests, each marking (jitMarkingForTest), switched the runtime their
// parent had made for the interpreter's answer. A test whose switch is to
// reach a runtime makes the runtime itself, or switches before making it.
func testRuntimesOf(tb testing.TB) []*Runtime {
	var rs []*Runtime
	if v, ok := testSwitches.Load(tb.Name()); ok {
		e := v.(*testSwitchEntry)
		e.mu.Lock()
		for _, w := range e.runtimes {
			if r := w.Value(); r != nil {
				rs = append(rs, r)
			}
		}
		e.mu.Unlock()
	}
	return rs
}

// testDefaults is what every runtime the package's tests make is made
// with before its test's switches: settings of the test binary's, set by
// inits before any test runs and never after.
var testDefaults []func(*testConfig)

// testSwitches is the switches tests have set for the runtimes they make,
// by the test's name, which is unique among the tests running: each
// test's own, dropped when it ends.
var testSwitches sync.Map // string -> *testSwitchEntry

// testSwitchEntry is a test's switches, the changes it made in order, and
// the runtimes it has made, held weakly: a test may watch one collected.
type testSwitchEntry struct {
	tb       testing.TB
	mu       sync.Mutex
	sets     []func(*testConfig)
	runtimes []weak.Pointer[Runtime]
	// freshBlocks has the heaps of those it makes meanwhile allocate from empty
	// blocks alone (nativePair).
	freshBlocks atomic.Bool
}

// testEntryOf is tb's entry, made at the first switch it sets or runtime
// it makes, dropped when it ends.
func testEntryOf(tb testing.TB) *testSwitchEntry {
	name := tb.Name()
	e := &testSwitchEntry{tb: tb}
	for {
		v, loaded := testSwitches.LoadOrStore(name, e)
		if !loaded {
			break
		}
		if old := v.(*testSwitchEntry); old.tb == tb {
			return old
		} else if testSwitches.CompareAndSwap(name, old, e) {
			// A test of the same name that ended, run again (-count).
			break
		}
	}
	tb.Cleanup(func() {
		testSwitches.CompareAndDelete(name, e)
		dropCleanups(tb, len(e.runtimes))
	})
	return e
}

// dropCleanups has tb, which made n runtimes, let go of the functions given
// its Cleanup since the one that calls this, all of which have run.
// Package testing takes a function that has run off the end of tb's list
// and leaves it in the list's memory, and a test that ran in parallel is
// kept by its parent until every test beside it has ended: each runtime a
// test closes in a Cleanup, as most here do, would stay with what it holds
// to the end of the package's run. Functions that do nothing are put over
// them, more than there can be for n runtimes: newTestRuntime gives four
// for each, the helpers above it and the tests a few more.
func dropCleanups(tb testing.TB, n int) {
	for range 16 * (n + 1) {
		tb.Cleanup(func() {})
	}
}

// TestEndedTestLetsRuntimeGo pins that a runtime closed in a Cleanup of a
// test that ran in parallel can be collected once that test has ended,
// though its parent has not (dropCleanups).
func TestEndedTestLetsRuntimeGo(t *testing.T) {
	// Serial: forces collections to see the runtimes go.
	var made []weak.Pointer[Runtime]
	t.Cleanup(func() {
		held := 0
		for range 10 {
			runtime.GC()
			held = 0
			for _, w := range made {
				if w.Value() != nil {
					held++
				}
			}
			if held == 0 {
				return
			}
		}
		t.Errorf("%d of %d runtimes of a test that has ended are held", held, len(made))
	})
	t.Run("made", func(t *testing.T) {
		t.Parallel()
		for range 5 {
			r := newTestRuntime(t, Config{})
			t.Cleanup(r.Close)
			made = append(made, weak.Make(r))
		}
	})
}

// setTestSwitch has the runtimes tb and its subtests make from now on
// made with set applied to tb's switches, until tb ends.
func setTestSwitch(tb testing.TB, set func(*testConfig)) {
	e := testEntryOf(tb)
	e.mu.Lock()
	e.sets = append(e.sets, set)
	e.mu.Unlock()
}

// testConfigFor is cfg with the switches tb set, and those the tests it is
// a subtest of set before them, in the order they were set, and cfg's own
// over them all. On a 32-bit system the heap of one that asks for marks in steps
// is kept from the memory limit (stepsAwayFromLimit).
func testConfigFor(tb testing.TB, cfg Config) Config {
	var chain []*testSwitchEntry
	for name := tb.Name(); ; {
		if v, ok := testSwitches.Load(name); ok {
			chain = append(chain, v.(*testSwitchEntry))
		}
		i := strings.LastIndexByte(name, '/')
		if i < 0 {
			break
		}
		name = name[:i]
	}
	var t *testConfig
	for _, set := range testDefaults {
		if t == nil {
			t = new(testConfig)
		}
		set(t)
	}
	var lanes *heap.StepMode // the process's, which no test asked for
	if t != nil {
		lanes = t.heapSteps
	}
	for i := len(chain) - 1; i >= 0; i-- {
		e := chain[i]
		e.mu.Lock()
		for _, set := range e.sets {
			if t == nil {
				t = new(testConfig)
			}
			set(t)
		}
		e.mu.Unlock()
	}
	if t == nil {
		return cfg
	}
	if cfg.test != nil {
		t.overlay(cfg.test)
	}
	if heapChecksDefault.Fences && t.heapChecks != nil && !t.heapChecks.Fences {
		// A test that names its heap's checks runs with fences where all do: a
		// hundred places had none, and nothing said so.
		checks := *t.heapChecks
		checks.Fences, checks.Leaves = true, !checks.Poison
		t.heapChecks = &checks
	}
	cfg.test = t
	if strconv.IntSize == 32 && t.heapSteps != nil && t.heapSteps != lanes && t.heapSteps.On {
		cfg.HeapHooks = stepsAwayFromLimit(cfg.HeapHooks)
	}
	return cfg
}

// stepsAwayFromLimit is hooks, with which a heap takes the process for far from the limit
// of its memory where they do not say. Near it every mark is at a stroke, and on a 32-bit
// system, where the limit is 1 GB (heavyMemoryLimit32), the tests beside one that waits for
// a mark in steps bring the process there. It is for such a system alone: on a 64-bit one a
// heap with hooks is not made on memory that an earlier one has left (newCage).
func stepsAwayFromLimit(hooks *heap.ReserveHooks) *heap.ReserveHooks {
	h := heap.ReserveHooks{}
	if hooks != nil {
		h = *hooks
	}
	if h.NearLimit == nil {
		h.NearLimit = func() bool { return false }
	}
	return &h
}

// On a 32-bit system a runtime for which a test asks for marks in steps, in its Config or
// as a switch, makes them whatever the process holds; one for which none does goes by the
// limit, and so does one whose hooks say what is near. Elsewhere none is given a hook.
func TestStepsAreAwayFromLimit(t *testing.T) {
	t.Parallel()
	near := func(cfg Config) string {
		switch hooks := testConfigFor(t, cfg).HeapHooks; {
		case hooks == nil:
			return "no hooks"
		case hooks.NearLimit == nil:
			return "hooks that do not say"
		case hooks.NearLimit():
			return "near"
		}
		return "far"
	}
	is := func(name string, cfg Config, on32, on64 string) {
		t.Helper()
		want := on64
		if strconv.IntSize == 32 {
			want = on32
		}
		if got := near(cfg); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	on := &testConfig{heapSteps: &heap.StepMode{On: true}}
	is("none asked for", Config{}, "no hooks", "no hooks")
	is("steps off", Config{test: &testConfig{heapSteps: &heap.StepMode{}}}, "no hooks", "no hooks")
	is("steps", Config{test: on}, "far", "no hooks")
	is("steps, and other hooks", Config{test: on, HeapHooks: &heap.ReserveHooks{}}, "far", "hooks that do not say")
	is("steps, and a hook of the test's", Config{test: on, HeapHooks: &heap.ReserveHooks{NearLimit: func() bool { return true }}}, "near", "near")
	setTestSwitch(t, func(c *testConfig) { c.heapSteps = &heap.StepMode{On: true} })
	is("steps by a switch", Config{}, "far", "no hooks")
}

// overlay sets t's fields to those of o that are set.
func (t *testConfig) overlay(o *testConfig) {
	overlayValue(reflect.ValueOf(t).Elem(), reflect.ValueOf(o).Elem())
}

// overlayValue sets the fields of the struct t to those of o that are set,
// a struct's field by field.
func overlayValue(t, o reflect.Value) {
	for i := range t.NumField() {
		f, d := o.Field(i), t.Field(i)
		switch {
		case f.Kind() == reflect.Struct:
			overlayValue(d, f)
		case !f.IsZero():
			reflect.NewAt(d.Type(), unsafe.Pointer(d.UnsafeAddr())).Elem().Set(reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem())
		}
	}
}

// testing is a copy of cfg's test switches, for one of the with methods
// to change.
func (cfg Config) testing() *testConfig {
	t := new(testConfig)
	if cfg.test != nil {
		*t = *cfg.test
	}
	return t
}

// withNative is cfg with its runtime's register frames run by the native
// handlers, where the build has them, or by the Go table's loop.
func (cfg Config) withNative(on bool) Config {
	t := cfg.testing()
	t.native = switchOf(on)
	cfg.test = t
	return cfg
}

// nativeModes is whether a runtime's register frames are run by the native handlers,
// for a test of both: false alone where the build has none, which runs them by the Go
// table's loop whatever a test asks.
var nativeModes = func() []bool {
	if regNativeBuilt {
		return []bool{true, false}
	}
	return []bool{false}
}()

// notBuilt reports whether cfg asks for the native handlers or for the JIT in a build
// without them, where it runs as a runtime that asks for neither: a test that has one
// of those among its modes need not run it.
func notBuilt(cfg Config) bool {
	return cfg.JIT && !jitBuilt || !regNativeBuilt && cfg.test != nil && cfg.test.native == switchOn
}

// withTyped is cfg with typed code linked or not.
func (cfg Config) withTyped(on bool) Config {
	t := cfg.testing()
	t.typed = switchOf(on)
	cfg.test = t
	return cfg
}

// nativeConfig is a Config whose runtime runs register frames by the
// native handlers or by the Go table's loop.
func nativeConfig(native bool) Config { return Config{}.withNative(native) }

// nativeForTest has the runtimes tb makes from now on run register frames
// by the native handlers, where the build has them, or by the Go table's
// loop, as QJS_NONATIVE has a process's.
func nativeForTest(tb testing.TB, on bool) {
	setTestSwitch(tb, func(c *testConfig) { c.native = switchOf(on) })
}

// typedForTest has the runtimes tb makes from now on link typed code or
// not, as QJS_NOTYPED has a process's.
func typedForTest(tb testing.TB, on bool) {
	setTestSwitch(tb, func(c *testConfig) { c.typed = switchOf(on) })
}

// TestTestSwitchesAreTheTests checks that a switch a test sets reaches
// the runtimes it and its subtests make, by name segment, and no other
// test's -- TestA's never TestAB's -- and that a runtime keeps the
// switches it was made with.
func TestTestSwitchesAreTheTests(t *testing.T) {
	t.Parallel()
	nativeForTest(t, false)
	before := newTestRuntime(t, Config{})
	defer before.Close()
	nativeForTest(t, true)
	after := newTestRuntime(t, Config{})
	defer after.Close()
	if before.runNative || after.runNative != regNativeBuilt {
		t.Errorf("runNative %v before the switch, %v after", before.runNative, after.runNative)
	}
	t.Run("sub", func(t *testing.T) {
		if c := testConfigFor(t, Config{}); c.test == nil || c.test.native != switchOn {
			t.Errorf("a subtest's runtime: %+v", c.test)
		}
		if c := testConfigFor(t, nativeConfig(false)); c.test.native != switchOff {
			t.Errorf("the Config's own switch under the test's: %+v", c.test)
		}
	})
	if c := testConfigFor(prefixTB{t, t.Name() + "B"}, Config{}); c.test != nil && c.test.native != switchDefault {
		t.Errorf("another test's runtime, by a name the test's begins: %+v", c.test)
	}
}

// prefixTB is a testing.TB of another name.
type prefixTB struct {
	testing.TB
	name string
}

func (p prefixTB) Name() string { return p.name }
