package vm

import "testing"

// TestClassCodeIsStrict runs testdata/class_strict.js: every place of a class
// in a sloppy function, its heritage and its elements' keys among them, does
// what strict code does. TestJITClassCodeIsStrict runs it in the JIT's tiers.
func TestClassCodeIsStrict(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "class_strict", "classStrict()")
}
