package vm

import (
	_ "embed"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// framedList names the functions within which every collection reads the goroutine's
// stack, since a frame is made before one can come and gone only after the last. What
// they call may so have a reference in a variable alone, which is what rootcheck
// takes from this list.
//
//go:embed testdata/framed.txt
var framedList string

// framedNames has each of the list's functions as the runtime names it.
var framedNames = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range strings.Fields(framedList) {
		m["(*Runtime)."+strings.TrimPrefix(n, "Runtime.")] = true
	}
	return m
}()

// framedOf gives the function of framedList that the caller runs in, or nothing.
func framedOf() string {
	pcs := make([]uintptr, 64)
	for skip := 2; ; skip += len(pcs) {
		n := runtime.Callers(skip, pcs)
		if n == 0 {
			return ""
		}
		frames := runtime.CallersFrames(pcs[:n])
		for {
			f, more := frames.Next()
			if _, name, _ := strings.Cut(f.Function, "/internal/vm."); framedNames[name] {
				return name
			}
			if !more {
				break
			}
		}
		if n < len(pcs) {
			return ""
		}
	}
}

// belowAnother has the runtimes that a test calls from within another's function. Their
// collections find that one's functions on the goroutine's stack.
var belowAnother sync.Map

// calledBelowAnother has the check below leave r out until tb ends.
func calledBelowAnother(tb testing.TB, r *Runtime) {
	belowAnother.Store(r, true)
	tb.Cleanup(func() { belowAnother.Delete(r) })
}

func init() {
	// Every runtime of a test's is asked, at each collection that does not read the stack.
	testRuntimeMade = append(testRuntimeMade, func(tb testing.TB, r *Runtime) {
		if r.heap == nil || r.heap.InFrame == nil {
			return
		}
		in := r.heap.InFrame
		r.heap.InFrame = func() bool {
			if in() {
				return true
			}
			if _, ok := belowAnother.Load(r); ok {
				return false
			}
			if name := framedOf(); name != "" {
				tb.Errorf("a collection within %s does not read the goroutine's stack", name)
			}
			return false
		}
	})
}

// TestCollectionInAFunctionReadsTheStack holds that the check above sees: it names the
// function where a collection comes in one that has its frame no more, and none
// where the host lets one come between two calls.
func TestCollectionInAFunctionReadsTheStack(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	g := r.EnterEntry(true, nil)
	defer g.Exit()
	var within string
	f := r.NewFunction("f", 0, func(r *Runtime, this Value, args []Value) (Value, error) {
		within = framedOf()
		return Undefined, nil
	})
	if _, err := r.Call(f, Undefined, nil); err != nil {
		t.Fatal(err)
	}
	if within == "" {
		t.Error("a built-in runs in none of the functions listed")
	}
	if name := framedOf(); name != "" {
		t.Errorf("the test runs in %s", name)
	}
}
