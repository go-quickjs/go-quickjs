package vm

import "testing"

// TestFinallyScope runs testdata/finally_scope.js: a finally clause's names
// are what they are where the clause stands, whichever way the code comes to
// it, and none is a binding of the block it leaves. TestJITFinallyScope runs
// it in the JIT's tiers.
func TestFinallyScope(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "finally_scope", "finallyScopes()")
}
