package vm

import (
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// heapWeakObj tracks whether an engine-heap Object or String has been
// reclaimed by Runtime.heap's collector, replacing Go weak.Pointer[Object]
// in engine-heap tests.
type heapWeakObj struct {
	collected bool
	not       heap.Ref // the complement of its reference (Heap.OnStack)
}

// watchObject registers an engine-heap finalizer on o so tests can observe
// whether o is reclaimed by CollectMajor.
func watchObject(r *Runtime, o Object) *heapWeakObj {
	w := &heapWeakObj{not: ^heap.Ref(o)}
	r.OnObjectCollected(o, func() { w.collected = true })
	return w
}

// alive reports whether the watched object has not yet been reclaimed.
func (w *heapWeakObj) alive() bool { return !w.collected }

// Every runtime the tests make overwrites what its collector finds dead, so
// that a value no root held is no value where it is used. That hides a reference to
// what has died from a tracer that asks an object's kind first and passes over one
// overwritten: with QJS_HEAP_POISON=0 (heap.Checks' Leaves) they overwrite nothing,
// for a run by QJS_GC_STRESS or QJS_GC_VERIFY_MINOR, whose heaps look up each
// reference they visit (heap.Heap.CheckRef). A runtime a test makes with checks of
// its own has those.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		if c.heapChecks == nil {
			checks := heapChecksDefault
			checks.Poison = !checks.Leaves
			c.heapChecks = &checks
		}
	})
}

// TestProcessLeavesTheDead is for the lane that overwrites nothing
// (QJS_HEAP_POISON=0): a runtime made as the other tests' does, leaves an object that
// died as it was, and knows a reference to it for a dead one. A lane of that name
// whose runtimes poisoned all the same would show nothing.
func TestProcessLeavesTheDead(t *testing.T) {
	t.Parallel()
	if !heapChecksDefault.Leaves {
		t.Skip("this process overwrites what dies")
	}
	if heapChecksDefault.Fences && heapChecksDefault.Stress == 0 {
		t.Skip("a process with fences overwrites nothing either, and needs no stress (TestFencesStopADeadReference)")
	}
	r := newTestRuntime(t, Config{})
	if r.heap.Poisons() {
		t.Fatal("the runtime overwrites what dies")
	}
	if !r.heap.Stressed() {
		t.Error("the lane does not collect at every safepoint")
	}
	// Two strings on one line of the heap, of which one lives.
	kept, err := r.heap.AllocFlatASCIIString("abcdefghijkl")
	if err != nil {
		t.Fatal(err)
	}
	dead, err := r.heap.AllocFlatASCIIString("mnopqrstuvwx")
	if err != nil {
		t.Fatal(err)
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("kept"), Str(String(kept)), propDefault)
	not := ^dead // the goroutine's stack is read for references
	dead = 0
	collectApart(r)
	if err := r.heap.CheckRef(^not); err == nil {
		t.Error("a reference to what died is taken for sound")
	}
	if got, want := r.heap.Header(^not).Kind, r.heap.Header(kept).Kind; got != want {
		t.Errorf("what died is of kind %v now, was of %v", got, want)
	}
}

// collectApart makes a full collection of r's heap for a test of what is let
// go of. The collection reads the stack of the goroutine it runs on, and on
// that of the frames under way is what calls that are over left there, any of
// which may be the object the test drops: a word of the kind is chance, and
// no hold of the engine's. So it is made on a goroutine of its own, whose
// stack, which Go may have taken from another, is cleared first. A test that
// collects inside a built-in of the engine's may not: what the built-in
// has in variables is found on its stack alone.
//
// The goroutine's own function, whose frame is not cleared, takes no argument
// and calls nothing with one: an argument has a home in its caller's frame
// that nothing writes while it stays in its register, and what another
// goroutine had there kept an object now and then. InFrame is also suppressed
// for the collection so the helper goroutine's own frames are not scanned
// conservatively when collectApart is called from a JS collect() hook.
func collectApart(r *Runtime) { collectApartBy(r, (*heap.Heap).CollectMajor) }

// collectApartBy is collectApart by a collection of the caller's choice: a minor one,
// for a test of what dies young.
func collectApartBy(r *Runtime, collect func(*heap.Heap)) {
	done := make(chan struct{})
	c := &struct{ collect func() }{func() {
		defer close(done)
		inFrame := r.heap.InFrame
		r.heap.InFrame = nil
		defer func() { r.heap.InFrame = inFrame }()
		collect(r.heap)
	}}
	go func() {
		clearStack()
		c.collect()
	}()
	<-done
}

// clearStack clears the 4 KB of the goroutine's stack below its caller.
//
//go:noinline
func clearStack() {
	var words [512]uint64
	runtime.KeepAlive(&words)
}

// installHeapGC installs minorGC() and majorGC() globals on r for tests that
// exercise engine-heap collections directly.
func installHeapGC(t *testing.T, r *Runtime) {
	t.Helper()
	minorFn := r.NewFunction("minorGC", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		rt.heap.CollectMinor()
		return Undefined, nil
	})
	majorFn := r.NewFunction("majorGC", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		rt.heap.CollectMajor()
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("minorGC"), minorFn); err != nil {
		t.Fatalf("install minorGC: %v", err)
	}
	if err := r.SetProp(Obj(r.Global()), r.Intern("majorGC"), majorFn); err != nil {
		t.Fatalf("install majorGC: %v", err)
	}
}

// keepValue is v, kept alive by a root of the host's until t ends: a test
// that holds a value of the engine's heap in a Go variable while scripts run
// keeps it so, which Go's collector does not. The root's cell is held for as
// long, since a cell Go's collector finds dropped gives its root back.
func keepValue(t testing.TB, r *Runtime, v Value) Value {
	t.Helper()
	cell := r.NewHostRoot(v)
	t.Cleanup(func() { runtime.KeepAlive(cell) })
	return v
}

// rootedRealm is a realm made in r and what drops it: until that is called
// its root keeps it, for a test of what outlives a realm.
func rootedRealm(r *Runtime) (re *Realm, drop func()) {
	re = r.NewRealm()
	cell := r.NewRealmRoot(re)
	return re, func() { r.ReleaseHostRoot(cell) }
}

// keepRealm is a realm made in r, kept as keepValue keeps a value.
func keepRealm(t testing.TB, r *Runtime) *Realm {
	t.Helper()
	re := r.NewRealm()
	cell := r.NewRealmRoot(re)
	t.Cleanup(func() { runtime.KeepAlive(cell) })
	return re
}
