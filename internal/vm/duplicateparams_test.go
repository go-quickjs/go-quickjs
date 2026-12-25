package vm

import "testing"

// TestDuplicateParameters runs testdata/duplicate_params.js: which functions
// may have two parameters of one name, and what an async one that has gives.
// TestJITDuplicateParameters runs it in the JIT's tiers.
func TestDuplicateParameters(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "duplicate_params", `errors().concat(log).join("\n")`)
}
