package vm

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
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
	collectBelow(r, func() {
		go func() {
			clearStack()
			c.collect()
		}()
		<-done
	})
}

// collectBelow makes a collection, collect, as a function of a test's that a script may
// have called: where one may be made, as Runtime.GC asks (mayCollect). The heap's own
// asks nothing, and where no collection reads the goroutine's stack would let go of what
// a function of the engine's has in a variable. Under no script and no entry nothing of
// the engine's waits.
func collectBelow(r *Runtime, collect func()) {
	if r.heap.ScansStack() && r.heap.NoGC() != 0 {
		panic("vm: a test collects where collections are held off")
	}
	if r.frameDepth == 0 && r.entryDepth == 0 || r.mayCollect() {
		collect()
	}
}

// mostCollections is how many a test makes at the most until a mark in steps has come where
// it waits for it, more than any takes: where none is in steps after all, as near the memory
// limit, the wait has no other end.
const mostCollections = 2000

// collectUntil makes minor collections, by collect, until done, mostCollections at the most.
func collectUntil(r *Runtime, collect func(), done func() bool) error {
	majors := r.heap.MemoryStats().MajorGCs
	for n := 0; !done(); n++ {
		if n == mostCollections {
			return fmt.Errorf("what a mark in steps is to bring has not come after %d minor collections, with %d major ones: %+v", n, r.heap.MemoryStats().MajorGCs-majors, r.heap.Steps())
		}
		collect()
	}
	return nil
}

// endMark makes minor collections until a mark in steps has ended.
func endMark(r *Runtime) error {
	was := r.heap.Steps().Finished
	return collectUntil(r, r.heap.CollectMinor, func() bool { return r.heap.Steps().Finished != was })
}

// endEveryMark makes them until one has, and none is open.
func endEveryMark(r *Runtime) error {
	return collectUntil(r, r.heap.CollectMinor, func() bool {
		s := r.heap.Steps()
		return s.Finished != 0 && s.Opened == s.Finished
	})
}

// noScanModes is whether the goroutine's stack is left unread, for a test that has its
// runtimes both ways: never read where the process reads none (QJS_NOSTACKSCAN).
var noScanModes = func() []bool {
	if noStackScanDefault {
		return []bool{true}
	}
	return []bool{false, true}
}()

// TestFunctionsOfTestsAskToCollect looks for a function that a test gives a script and
// that has the heap collect without asking (collectBelow).
func TestFunctionsOfTestsAskToCollect(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`^Collect(Minor|Major|All)$`)
	natives, asked := 0, 0
	for _, name := range files {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(src, []byte(".Collect")) {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			fn, ok := n.(*ast.FuncLit)
			if !ok || fn.Type.Results == nil || len(fn.Type.Results.List) != 2 || len(fn.Type.Params.List) < 3 || types.ExprString(fn.Type.Params.List[0].Type) != "*Runtime" {
				return true
			}
			natives++
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "collectBelow" {
					asked++
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && direct.MatchString(sel.Sel.Name) {
					t.Errorf("%s: %s in a function that a script calls, want collectBelow", fset.Position(call.Pos()), types.ExprString(call))
				}
				return true
			})
			return false
		})
	}
	if natives < 50 || asked < 40 { // some fewer than there are
		t.Errorf("%d functions looked at, %d calls that ask, want 50 and 40 at least", natives, asked)
	}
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
		collectBelow(rt, rt.heap.CollectMinor)
		return Undefined, nil
	})
	majorFn := r.NewFunction("majorGC", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		collectBelow(rt, rt.heap.CollectMajor)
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
