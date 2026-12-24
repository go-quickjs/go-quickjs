package vm

import "testing"

// TestTryValue runs testdata/try_value.js: the completion value of a try
// statement whose block throws is its catch clause's.
// TestJITTryValue runs it in the JIT's tiers.
func TestTryValue(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "try_value", "tryValues()")
}
