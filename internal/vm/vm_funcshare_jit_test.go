//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestJITSharedFunctions is TestSharedFunctions in the JIT's tiers.
func TestJITSharedFunctions(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "shared_functions", "sharedAnswers()")
}

// TestJITSiblingFunctions is TestSiblingFunctions in the JIT's tiers, and with
// both of them compiling when they do for a program: a place compiled at its
// first pass has seen neither function.
func TestJITSiblingFunctions(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "sibling_functions", "siblingFunctions(1000)")
	t.Run("both tiers", func(t *testing.T) {
		t.Parallel()
		r := jitRuntimeForTest(t, Config{JIT: true, JITMemoryLimit: scriptsJITMemory}.withNative(true))
		jitDefaultsForTest(r)
		scriptAnswers(t, r, "sibling_functions", "siblingFunctions(1000)", false)
		if s := r.JITStats(); s.Entries == 0 || s.Compiled == 0 {
			t.Errorf("%d programs compiled, %d entries", s.Compiled, s.Entries)
		}
	})
}

// TestJITSharedFunctionsCollected is TestSharedFunctionsCollected with the JIT.
func TestJITSharedFunctionsCollected(t *testing.T) {
	t.Parallel()
	r := sharedFunctionsCollected(t, Config{JIT: true, JITMemoryLimit: scriptsJITMemory}, heap.StressMinor)
	if s := r.JITStats(); s.Entries+s.Baseline == 0 {
		t.Error("nothing ran native code")
	}
}
