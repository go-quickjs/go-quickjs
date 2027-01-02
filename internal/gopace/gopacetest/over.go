// Package gopacetest puts the process past Go's memory limit for tests of what the engine
// does there.
package gopacetest

import (
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// Limit is Go's limit under Over.
const Limit = 1 << 50

// Over has the process be over Go's limit, and a cycle be under way that was asked for and
// does not begin. holds has it hold n bytes besides what it has, and end ends the cycle, as
// the test's end does. No other test may run beside.
func Over(t testing.TB) (holds func(n uint64), end func()) {
	t.Helper()
	was := debug.SetMemoryLimit(Limit)
	other := gopace.NewHeap()
	gate, over := make(chan struct{}), make(chan struct{})
	for !other.Collect(func() { <-gate }, func() { close(over) }) {
		time.Sleep(time.Millisecond) // another's is under way
	}
	ended := false
	end = func() {
		if ended {
			return
		}
		ended = true
		close(gate)
		<-over
		for gopace.Collecting() {
			runtime.Gosched()
		}
	}
	holds = func(n uint64) {
		other.Holds(n, n)
		other.Look(0, 0, true)
	}
	t.Cleanup(func() {
		end()
		holds(0)
		other.Close()
		debug.SetMemoryLimit(was)
	})
	Try(t, func() (wrong string) {
		if holds(0); gopace.OverLimit() {
			return "the process is over the limit with nothing held"
		}
		if holds(2 * Limit); !gopace.OverLimit() {
			return "the process is not over the limit"
		}
		return ""
	})
	return holds, end
}

// Try runs step, which has the process be over Go's limit and says what was wrong then. Once
// a cycle has ended the process is over the limit by what it takes from there on alone, and
// Go begins one of its own as it likes. So a step that was wrong is run again where one ended
// meanwhile: it is to begin with what holds sets.
func Try(t testing.TB, step func() (wrong string)) {
	t.Helper()
	const tries = 100
	for range tries {
		cycles := gopace.Cycles()
		wrong := step()
		if wrong == "" {
			return
		}
		if gopace.Cycles() == cycles {
			t.Fatal(wrong)
		}
	}
	t.Fatalf("a cycle of Go's ended in each of %d tries", tries)
}
