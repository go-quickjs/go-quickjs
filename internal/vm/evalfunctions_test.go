package vm

import "testing"

// TestEvalDeclaresOverFunctions runs testdata/eval_functions.js: what a
// direct eval declares by the name of a function of its caller's, an async
// function and a generator among them.
// TestJITEvalDeclaresOverFunctions runs it in the JIT's tiers.
func TestEvalDeclaresOverFunctions(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "eval_functions", "evalFunctions()")
}
