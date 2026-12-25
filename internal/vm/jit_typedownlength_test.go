//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITTypedOwnLength is TestTypedOwnLength in the JIT's tiers, with the
// collector idle and as while it marks.
func TestJITTypedOwnLength(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "typed_own_length", "typedOwnLength()")
	t.Run("marking", func(t *testing.T) {
		t.Parallel()
		jitMarkingForTest(t)
		jitScriptAnswers(t, "typed_own_length", "typedOwnLength()")
	})
}

// TestJITTypedIterate is TestTypedIterate in the JIT's tiers.
func TestJITTypedIterate(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "typed_iterate", "typedIterate()")
}
