//go:build !quickjs_jit || android || ios || !((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// jitDefaultsForTest gives r the JIT's own thresholds whatever
// QJS_JIT_STRESS says (jit_test.go): nothing without the JIT.
func jitDefaultsForTest(*Runtime) {}

// jitDecidedForTest has r's compiles installed at points the program itself
// reaches (jit_test.go): nothing without the JIT.
func jitDecidedForTest(*Runtime) {}

// jitStepFlushForTest steps the clocks of r's JIT (jit_clocks_test.go): nothing without
// it.
func jitStepFlushForTest(*Runtime) func() { return func() {} }

// jitNeverShortForTest is the JIT's, without one.
func jitNeverShortForTest(*Runtime) {}

// idleClocksForTest is testClocks, without a JIT that has clocks.
func idleClocksForTest(*testing.T, *Runtime) {}
