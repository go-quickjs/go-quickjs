//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITStringFacts is TestStringFacts in the JIT's tiers: a template's
// conversion of a string is left out only where nothing else reaches the
// code and no other code has run since.
func TestJITStringFacts(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "string_facts", "stringFacts()")
}
