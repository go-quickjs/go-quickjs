package vm

import "testing"

// TestStringFacts runs testdata/string_facts.js, reads of a variable whose
// value the code just before them does not alone decide: another way leads
// there, or other code assigns it between.
func TestStringFacts(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "string_facts", "stringFacts()")
}
