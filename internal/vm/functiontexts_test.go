package vm

import "testing"

// TestFunctionTexts runs testdata/function_texts.js: what Function and the
// constructors of generators and async functions make of parameters and
// bodies given as strings, those that would end what they are put in among
// them. TestJITFunctionTexts runs it in the JIT's tiers.
func TestFunctionTexts(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "function_texts", "functionTexts()")
}
