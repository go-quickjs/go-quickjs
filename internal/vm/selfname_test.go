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

// TestSelfNameInParameters runs testdata/self_name_params.js: a closure or a
// direct eval of the parameter list sees a function expression's own name
// where the body declares that name for itself. TestJITSelfNameInParameters
// runs it in the JIT's tiers.
func TestSelfNameInParameters(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "self_name_params", "ownNames()")
}
