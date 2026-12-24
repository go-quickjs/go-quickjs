package vm

import "testing"

// TestBindingCopies runs testdata/binding_copies.js: a local that took a
// binding's value, or a field's or an element's, keeps it when that is
// written before the local is used, whatever writes it and wherever the
// paths of the function meet between. TestJITBindingCopies runs it in the
// JIT's tiers.
func TestBindingCopies(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "binding_copies", "bindingCopies()")
}
