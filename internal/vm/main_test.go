package vm

import (
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/lanetest"
)

// testMainEnds are what is done once the package's tests have run: each is
// given the exit code so far, and returns the one to end with.
var testMainEnds []func(rc int) int

// testChecks are the checks of the package's tests' own that a lane may name,
// with how often each did its work in the process.
var testChecks []testCheck

type testCheck struct {
	name string
	runs *atomic.Uint64
}

// testCheckRuns is the counter of the check name, to be printed at the end.
func testCheckRuns(name string) *atomic.Uint64 {
	c := testCheck{name, new(atomic.Uint64)}
	testChecks = append(testChecks, c)
	return c.runs
}

// jitRequired fails a lane that is there for native code (QUICKJS_REQUIRE_JIT)
// and whose runtimes have no JIT: its tests pass in the interpreter, or skip.
// A runtime has none where the platform has no backend, and where the heap does
// not scan the goroutine's stack (heap.CheckGo), as a build's flags or a new
// Go may have it.
func jitRequired(rc int) int {
	if os.Getenv("QUICKJS_REQUIRE_JIT") == "" {
		return rc
	}
	r := New(Config{JIT: true})
	defer r.Close()
	if !r.JITBaselineEnabled() {
		fmt.Printf("QUICKJS_REQUIRE_JIT: a runtime made with the JIT has none (backend %v, the stack's scan: %v)\n", jit.Supported(), heap.CheckGo())
		return max(rc, 1)
	}
	return rc
}

// TestMain prints, last, what the program is built of and how often each check
// ran (heap.Ran and testChecks'), where the environment asks for it
// (lanetest.Report).
func TestMain(m *testing.M) {
	if name := os.Getenv("QJS_HEAP_FENCELOG"); name != "" {
		if err := heap.LogFences(name); err != nil {
			panic(err)
		}
	}
	rc := jitRequired(m.Run())
	for _, end := range testMainEnds {
		rc = end(rc)
	}
	var own []string
	for _, c := range testChecks {
		own = append(own, fmt.Sprintf("%s %d", c.name, c.runs.Load()))
	}
	os.Exit(lanetest.Report(rc, own...))
}
