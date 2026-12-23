package vm

import "testing"

// TestFieldWithoutValue runs testdata/bare_field.js: a class field written
// without a value holds undefined, and asks no scope for that name.
// TestJITFieldWithoutValue runs it in the JIT's tiers.
func TestFieldWithoutValue(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "bare_field", "bareFields()")
}
