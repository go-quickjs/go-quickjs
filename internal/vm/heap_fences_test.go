package vm

import (
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/amxtest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestFencesStopADeadReference: in a process whose heaps fence what they free
// (QJS_HEAP_FENCES), a runtime made as every test makes one stops whoever reads
// what died, at once, and overwrites nothing. A run with fences that this does not
// pass in sees nothing, however green the rest is.
func TestFencesStopADeadReference(t *testing.T) {
	// Serial: faults, made, on this goroutine.
	if !heapChecksDefault.Fences {
		t.Skip("without QJS_HEAP_FENCES")
	}
	amxtest.Skip(t)
	r := newTestRuntime(t, Config{})
	run := func(src string) Value {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// In the middle of blocks of which nothing lives.
	dead := heap.Ref(run(`var a = []; for (var i = 0; i < 20000; i++) a.push({i: i}); a[10000]`).Object())
	run(`a = null`)
	collectApart(r)
	if !r.heap.Fenced(dead) {
		t.Fatal("what died can be read")
	}
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if err, ok := recover().(runtime.Error); !ok {
			t.Errorf("reading the header of what died: %v, want a fault", err)
		}
	}()
	t.Errorf("read of what died: kind %v", r.heap.Header(dead).Kind)
}
