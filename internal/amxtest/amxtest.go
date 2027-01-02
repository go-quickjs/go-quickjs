// Package amxtest is for the tests that have the machine fault on purpose and recover it.
package amxtest

import (
	"os"
	"runtime"
	"testing"
)

// AMXEnabled reports whether a fault of the machine that is recovered may end the process: on
// Windows, with a CPU whose AMX the system has enabled. An exception's state is some 11 KB
// there, which the system writes on the stack of the goroutine that faulted, where Go leaves
// it 4 KB, and Go ends a process whose state goes past the stack's end. It says so everywhere
// with QJS_TEST_NATIVEFAULT_AMX=1.
func AMXEnabled() bool {
	return os.Getenv("QJS_TEST_NATIVEFAULT_AMX") != "" || runtime.GOOS == "windows" && enabled(state())
}

// Skip skips t, which has the machine fault and recovers it, where AMXEnabled. The skips are to
// go once the lowest Go this module builds with sizes that room by the CPU.
func Skip(t testing.TB) {
	t.Helper()
	if AMXEnabled() {
		t.Skip("the CPU has AMX, whose 11 KB of state a small stack has no room for on Windows: golang/go#81238")
	}
}

// enabled reports whether a CPU of these features (CPUID's leaf 7, EDX) has AMX, and the
// system, which saves the state components of xcr0, has enabled it.
func enabled(features uint32, xcr0 uint64) bool {
	return features&(1<<24) != 0 && xcr0>>17&3 == 3
}
