//go:build !quickjs_jit || android || ios || !((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

// jitDefaultsForTest gives r the JIT's own thresholds whatever
// QJS_JIT_STRESS says (jit_test.go): nothing without the JIT.
func jitDefaultsForTest(*Runtime) {}
