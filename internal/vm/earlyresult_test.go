package vm

import "testing"

// TestEarlyResult runs testdata/early_result.js: a binding given an
// expression's value has it once the expression is done, and until then,
// for the code the expression runs, for a handler of the function and for a
// closure after a throw, what it had. TestJITEarlyResult runs it in the
// JIT's tiers.
func TestEarlyResult(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "early_result", "earlyResults()")
}
