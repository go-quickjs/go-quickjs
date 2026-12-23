package vm

import "testing"

// TestSelfNameBehindWithAndEval runs testdata/self_name.js: a function
// expression's own name is a binding outside its body, which a with object of
// the body or a direct eval's var hides. TestJITSelfNameBehindWithAndEval
// runs it in the JIT's tiers.
func TestSelfNameBehindWithAndEval(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "self_name", "selfNames()")
}
