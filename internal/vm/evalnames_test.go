package vm

import "testing"

// TestEvalDeclaresBesideBindings runs testdata/eval_names.js: what a direct
// eval's declarations of a name are where the name is bound already, by a
// catch clause, a with object, the function or an eval around it.
// TestJITEvalDeclaresBesideBindings runs it in the JIT's tiers.
func TestEvalDeclaresBesideBindings(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "eval_names", "evalNames()")
}
