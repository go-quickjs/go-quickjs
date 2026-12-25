package vm

import "testing"

// TestTypedOwnLength reads the length of typed arrays given a property of
// their own named length, on which nothing else about them depends: the
// answers are those of testdata/typed_own_length.js in Node.
func TestTypedOwnLength(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "typed_own_length", "typedOwnLength()")
}
