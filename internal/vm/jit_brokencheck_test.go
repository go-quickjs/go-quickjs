//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"sync/atomic"
	"testing"
)

// jitBrokenChecksLane is QJS_TEST_BROKENCHECKS=1, read once: the code the
// package's tests compile asks, after each call it makes, whether what it
// depends on has broken meanwhile (mir.Options' CheckBroken). A lane of its
// own: the question makes the code longer, which the tests of its length and
// of the compiler's work hold.
var jitBrokenChecksLane = os.Getenv("QJS_TEST_BROKENCHECKS") == "1"

// brokenCheckRuns counts the codes that ask.
var brokenCheckRuns = testCheckRuns("broken")

func init() {
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.checkBroken = jitBrokenChecksLane })
	// A test fails if any of its runtimes' code that asks went on after a
	// call that broke what it depends on.
	testRuntimeMade = append(testRuntimeMade, func(tb testing.TB, r *Runtime) {
		asked := new([]*[2]uint32)
		r.jitTest.brokenAsked = asked
		tb.Cleanup(func() {
			n := 0
			brokenCheckRuns.Add(uint64(len(*asked)))
			for _, b := range *asked {
				if atomic.LoadUint32(&b[1]) != 0 {
					n++
				}
			}
			if n != 0 {
				tb.Errorf("%d codes of %d broken went on past a call that broke what they depend on", n, len(*asked))
			}
		})
	})
}
