package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A check of how much work a run did -- native entries, compiles, exits,
// calls of Go, a cache's fills, what a site has learned, allocations, the
// units of an interrupt budget, time, or which path answered -- holds only
// where the collector runs as often as it does for a script. Under
// QJS_GC_STRESS every safepoint collects: caches are emptied, sites forget
// and code is let go of at each, and the count says nothing. A collection that
// is due besides brings the next poll about (collectSoon), which sets the count
// to the one after it anew: a test that sets interruptCounter or backEdges
// itself finds them moved. Such a check is
// made by countErrorf, countFatalf or countSkipf, which fail the test as t's
// own do but under stress only log, so that the test's answers are checked
// there. A check of an answer, of an error, of what is let go of or of the
// engine's state is never made by them.

// countsJudged reports whether the tests' runtimes collect at a script's own
// rate: no stress of the process's (heapChecksDefault), which every runtime
// has whose test does not choose its heap's checks, and no mark in steps that is
// begun again and again (heapSteps), each a major collection.
func countsJudged() bool { return heapChecksDefault.Stress == 0 && heapSteps.Every == 0 }

// countErrorf is t.Errorf for a check of a count.
func countErrorf(t testing.TB, format string, args ...any) {
	t.Helper()
	if countsJudged() {
		t.Errorf(format, args...)
		return
	}
	t.Logf("count, not judged under stress: "+format, args...)
}

// countFatalf is t.Fatalf for a check of a count. Under stress the test goes
// on.
func countFatalf(t testing.TB, format string, args ...any) {
	t.Helper()
	if countsJudged() {
		t.Fatalf(format, args...)
	}
	t.Logf("count, not judged under stress: "+format, args...)
}

// countSkipf is countFatalf where the rest of the test needs what is missing,
// such as the code of a function never compiled: under stress the test ends
// there, skipped.
func countSkipf(t testing.TB, format string, args ...any) {
	t.Helper()
	if countsJudged() {
		t.Fatalf(format, args...)
	}
	t.Skipf("count, not judged under stress; the rest of the test needs it: "+format, args...)
}

// collectWhenDue has the heaps of t's runtimes made from here on collect when
// they are due and not at every safepoint, whatever the process's stress
// (QJS_GC_STRESS); its other checks and its marks in steps are theirs too. It is
// for a test whose subject is a path of native code, which a run under stress
// does not come to: with a collection wanted at every call each call is left to
// Go. The counts of such a test are judged in every lane.
func collectWhenDue(t testing.TB) {
	t.Helper()
	setTestSwitch(t, func(c *testConfig) {
		checks := heapChecksDefault
		checks.Stress, checks.Every = heap.Stress(0), 0
		c.heapChecks = &checks
	})
}

// collectSeldom has the heaps of t's runtimes made from here on collect at each
// every-th safepoint, where the process's stress (QJS_GC_STRESS) has them collect
// at more. It is for a test that is about much at once -- levels by the thousand,
// objects by the ten thousand, a program of thousands of functions -- all of which
// each collection reads, and the checks of it besides: at each safepoint it takes
// hours. Such a lane shows nothing of the places between.
func collectSeldom(t testing.TB, every int) {
	t.Helper()
	if heapChecksDefault.Stress == 0 || heapChecksDefault.Every >= every {
		return
	}
	setTestSwitch(t, func(c *testConfig) {
		checks := heapChecksDefault
		checks.Every = every
		c.heapChecks = &checks
	})
}
