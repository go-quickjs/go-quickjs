package vm

import (
	"math/bits"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// Every mapping a heap makes in the package's tests is made under no lock: a cycle of Go's
// may have to be run for it (heap's newMapping), for which all who want the lock would
// wait. What a runtime may have locked is looked at as well as what is the process's.
func init() {
	gopace.CheckLocks(time.Minute)
	testRuntimeMade = append(testRuntimeMade, func(_ testing.TB, r *Runtime) {
		if r.heap != nil {
			r.heap.AlsoUnlocked(func() { heapUnlocked(r) })
		}
	})
}

// jitUnlocked looks at the JIT's, where it is built.
var jitUnlocked = func() {}

func heapUnlocked(r *Runtime) {
	jitUnlocked()
	gopace.Unlocked("the list of resting runtimes", &resting.mu)
	gopace.Unlocked("the waits' verdict", &gcYieldProcess.mu)
	gopace.Unlocked("the host's jobs", &r.hostJobs.mu)
	gopace.Unlocked("the runtime at rest", &r.idle.mu)
	gopace.Unlocked("the asynchronous waits", &r.asyncWaits.mu)
	if r.debug != nil {
		gopace.Unlocked("the debugger's work", &r.debug.posted.mu)
	}
	if f := r.modfetch; f != nil {
		gopace.Unlocked("the fetches' work", &f.workMu)
		if f.limiter != nil {
			gopace.Unlocked("the fetches' limit", &f.limiter.mu)
		}
	}
}

// TestHeapUnlocked: the look is made as a runtime's heap maps memory.
func TestHeapUnlocked(t *testing.T) {
	// Serial: how long is waited for a lock is the process's.
	r := newTestRuntime(t, Config{})
	defer gopace.CheckLocks(gopace.CheckLocks(time.Millisecond))
	r.hostJobs.mu.Lock()
	defer r.hostJobs.mu.Unlock()
	defer func() {
		if s, _ := recover().(string); s == "" {
			t.Error("nothing was said of a lock that was locked")
		}
	}()
	if bits.UintSize == 32 {
		r.heap.NewValueStack(8) // a mapping of its own
	} else {
		heapUnlocked(r)
	}
}
