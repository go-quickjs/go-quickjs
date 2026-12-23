package vm

import "testing"

// TestParameterPatternNames runs testdata/param_names.js: the names a
// parameter list's patterns bind are parameters, to the list's defaults, the
// body's declarations, a direct eval's and the function's own name.
// TestJITParameterPatternNames runs it in the JIT's tiers.
func TestParameterPatternNames(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "param_names", "paramNames()")
}
