package vm

import (
	"math/bits"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/amxtest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestCutShortKeepsNoCage: the memory of a runtime that a panic or its goroutine's end cut
// short, wherever that came, is no other runtime's after it. That of each here would be as it
// is closed if it had ended as it should, which the first shows.
func TestCutShortKeepsNoCage(t *testing.T) {
	// Serial: the process's kept cages.
	holdCollector(t) // at each of whose cycles the store and what waits for the system change
	if bits.UintSize == 32 || heap.StackInGo {
		t.Skip("no cage is kept for another")
	}
	const fault = "a fault"
	// called has a script call f, a function of Go's.
	called := func(t *testing.T, r *Runtime, f func()) {
		fn := r.NewFunction("f", 0, func(*Runtime, Value, []Value) (Value, error) { f(); return Undefined, nil })
		if err := r.SetProp(Obj(r.Global()), r.Intern("f"), fn); err != nil {
			t.Fatal(err)
		}
		_, _ = entryRun(t, r, `[1].forEach(() => f())`)
	}
	sweeps := func(r *Runtime, f func()) {
		r.heap.RegisterWeakSweeper(func(bool, func(heap.Ref) bool) { f() })
	}
	for _, c := range []struct {
		name   string
		ends   func(t *testing.T, r *Runtime)
		kept   bool
		goes   bool // the panic comes out with the value it had
		open   bool // its heap is not closed at all
		faults bool // the panic is a fault of the machine
	}{
		{name: "one that ends as it should", kept: true, ends: func(t *testing.T, r *Runtime) { called(t, r, func() {}) }},
		{name: "a panic of a function of Go's", ends: func(t *testing.T, r *Runtime) { called(t, r, func() { panic(fault) }) }},
		{name: "a panic of an entry that runs no script", goes: true, ends: func(t *testing.T, r *Runtime) {
			var g EntryGuard
			r.EnterGuard(true, &g, nil)
			defer g.Exit()
			panic(fault)
		}},
		{name: "a panic of a use", goes: true, ends: func(t *testing.T, r *Runtime) {
			r.BeginUse()
			defer r.EndUse()
			panic(fault)
		}},
		{name: "a use that says its work is done", kept: true, ends: func(_ *testing.T, r *Runtime) {
			r.BeginUse()
			defer r.EndUse()
			r.UseDone()
		}},
		{name: "a panic of a use, past one within it that said its work was done", goes: true, ends: func(_ *testing.T, r *Runtime) {
			r.BeginUse()
			defer r.EndUse()
			func() {
				r.BeginUse()
				defer r.EndUse()
				r.UseDone()
			}()
			panic(fault)
		}},
		{name: "a panic of a use that a function of Go's recovers", ends: func(t *testing.T, r *Runtime) {
			called(t, r, func() {
				defer func() { _ = recover() }()
				r.BeginUse()
				defer r.EndUse()
				panic(fault)
			})
			if r.unwound != nil {
				t.Error("the runtime runs no more script")
			}
		}},
		{name: "a panic of the use that closes it", goes: true, ends: func(t *testing.T, r *Runtime) {
			r.BeginClose()
			defer r.EndUse()
			defer r.ReleaseClosed()
			panic(fault)
		}},
		{name: "a panic of a use that nobody ends", goes: true, open: true, ends: func(_ *testing.T, r *Runtime) {
			r.BeginUse()
			panic(fault)
		}},
		{name: "a goroutine that exits in a use, in code of the host's", ends: func(_ *testing.T, r *Runtime) {
			r.BeginUse()
			defer r.EndUse()
			was := r.HostRuns()
			runtime.Goexit()
			r.HostRan(was)
		}},
		{name: "one within another that has returned", ends: func(_ *testing.T, r *Runtime) {
			r.BeginUse()
			defer r.EndUse()
			was := r.HostRuns()
			r.HostRan(r.HostRuns())
			runtime.Goexit()
			r.HostRan(was)
		}},
		{name: "a use of the host's code that returns", kept: true, ends: func(_ *testing.T, r *Runtime) {
			r.BeginUse()
			defer r.EndUse()
			r.HostRan(r.HostRuns())
		}},
		{name: "a panic in a collection", ends: func(t *testing.T, r *Runtime) {
			sweeps(r, func() { panic(fault) })
			called(t, r, func() { collectBelow(r, r.heap.CollectMajor) })
		}},
		{name: "a panic in an idle collection", ends: func(t *testing.T, r *Runtime) {
			sweeps(r, func() { panic(fault) })
			r.idle.never = false
			for range 2 * idleLooks {
				if next, _ := r.lookIdle(r.idle.clock, func(uint32) func() { return func() {} }); next == 0 {
					break
				}
			}
			if r.idle.use.Load() != useBroken {
				t.Error("no idle collection panicked")
			}
		}},
		{name: "a read that panics", ends: func(t *testing.T, r *Runtime) {
			read := false
			r.take()
			r.entryDepth++
			defer r.endRead(&read)
			panic(fault)
		}},
		{name: "a goroutine that exits", ends: func(t *testing.T, r *Runtime) { called(t, r, runtime.Goexit) }},
		{name: "no memory for an allocation", ends: func(t *testing.T, r *Runtime) { called(t, r, func() { r.heap.OnExhausted() }) }},
		{name: "a failed check", ends: func(t *testing.T, r *Runtime) {
			called(t, r, func() { r.heap.Unremembered() }) // of a heap that is not asked to list its objects
		}},
		{name: "globals that were not made", faults: true, ends: func(t *testing.T, r *Runtime) {
			r.shapes = nil
			r.makeMainRealm()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: as the test.
			if c.faults {
				amxtest.Skip(t)
			}
			fresh := func() *Runtime {
				return newTestRuntime(t, Config{test: &testConfig{heapChecks: new(heap.Checks)}})
			}
			// The addresses of one whose memory went back to the system serve again too, once they
			// are empty, and those that went first do so first: another's go before r's.
			other, r := fresh(), fresh()
			other.unwoundBy(fault)
			other.ReleaseClosed()
			base := r.heap.Base()
			done := make(chan any)
			go func() { // of its own, which may exit
				defer func() { done <- recover() }()
				c.ends(t, r)
			}()
			p := <-done
			t.Logf("ended by %v, in the middle of a change of the heap's: %v", p, r.heap.Broken())
			if c.goes && p != any(fault) {
				t.Errorf("it panicked with %v, want %v", p, fault)
			}
			if c.open {
				if v, err := entryRun(t, r, `[20, 22].reduce((a, b) => a + b)`); err != nil || v != Int(42) {
					t.Errorf("a script run after it: %v, %v, want 42", v, err)
				}
			}
			r.ReleaseClosed()
			if r.heapClosed == c.open {
				t.Fatalf("its heap is closed: %v, want %v", r.heapClosed, !c.open)
			}
			keeps := c.kept && !heapChecksDefault.Fences // a heap that fences what it frees keeps none
			if kept := fresh().heap.Base() == base; kept != keeps {
				t.Errorf("its cage is the next runtime's: %v, want %v", kept, keeps)
			}
		})
	}
}
