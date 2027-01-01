package vm

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

// TestFirstRuntimeInABubble: a host may test with synctest what makes a runtime, and that
// may be the first one of the process. What the process keeps for all of them is made
// then, and is not the bubble's: neither its test waits for a goroutine of the process's,
// nor does a runtime that is used outside it later, or before the test, end the process.
func TestFirstRuntimeInABubble(t *testing.T) {
	const child = "QUICKJS_TEST_BUBBLE"
	if os.Getenv(child) == "" {
		t.Parallel()
		for _, procs := range []string{"1", "4"} {
			t.Run("GOMAXPROCS="+procs, func(t *testing.T) {
				t.Parallel()
				cmd := exec.Command(os.Args[0], "-test.run=^TestFirstRuntimeInABubble$", "-test.count=1", "-test.v")
				cmd.Env = append(os.Environ(), child+"=1", "GOMAXPROCS="+procs)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			})
		}
		return
	}
	// Serial: the process is its own.
	product := func() *Runtime {
		r := newTestRuntime(t, Config{})
		r.BeginUse()
		r.idle.never, r.idle.after, r.idle.eager = false, nil, false
		r.EndUse()
		return r
	}
	// use compiles functions that nobody calls, whose trees go after some cycles, and
	// leaves so much garbage that cycles are asked for.
	use := func(r *Runtime) {
		src := ""
		for i := range 3000 {
			src += "function f" + string(rune('a'+i%26)) + strconv.Itoa(i) + "(a, b) { return a + b * 2 - [a, b, { a, b }].length }\n"
		}
		if _, err := entryRun(t, r, src); err != nil {
			t.Fatal(err)
		}
		for range 8 {
			if _, err := entryRun(t, r, idleTestGarbage); err != nil {
				t.Fatal(err)
			}
		}
	}
	closes := func(r *Runtime) { r.Close(); r.ReleaseClosed() }
	for range 3 {
		synctest.Test(t, func(t *testing.T) {
			r := product()
			use(r)
			time.Sleep(3 * idleAfter)
			use(r)
			closes(r)
		})
		outside, dropped := product(), product()
		use(outside)
		use(dropped)
		synctest.Test(t, func(t *testing.T) {
			use(outside)
			r := product()
			use(r)
			closes(r)
			if t.Failed() {
				return
			}
			time.Sleep(3 * idleAfter)
		})
		use(outside)
		runtime.GC()
		closes(outside)
		dropped = nil
		runtime.GC()
	}
}
