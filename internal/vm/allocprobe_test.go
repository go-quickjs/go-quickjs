package vm

import (
	"testing"
	"unsafe"
)

// allocsOrdinary reports whether the build allocates as an ordinary one
// does, which the tests that count allocations pin. -d=checkptr=2 moves to
// the heap every variable whose address becomes an unsafe.Pointer, so that
// its checks can find the variable's bounds, and the engine makes such
// pointers throughout: those tests' counts, there, are the instrumentation's,
// not the engine's. escapeProbe allocates nothing but there. Nor does a process
// whose heaps fence what they free, which notes each stretch. It is
// asked once, as the test binary starts: AllocsPerRun panics in a test
// running in parallel, and the first to ask may be one.
var allocsOrdinary = func() func() bool {
	ordinary := !builtWithCheckptr() && !heapChecksDefault.Fences
	return func() bool { return ordinary }
}()

// builtWithCheckptr reports whether the build is one of -d=checkptr=2,
// where a test may run fewer settings (underCheckptr). A process whose
// heaps fence what they free runs them all: it looks for what is used once
// freed, which any of them may do.
var builtWithCheckptr = func() func() bool {
	checked := testing.AllocsPerRun(10, escapeProbe) != 0
	return func() bool { return checked }
}()

var escapeProbeSink uint64

//go:noinline
func escapeProbe() {
	var x [2]uint64
	escapeProbeSink = *(*uint64)(unsafe.Pointer(&x))
}

// skipUnlessAllocsOrdinary skips the rest of a test, its counting of
// allocations, where the build does not allocate as an ordinary one does.
// What the test checked before it is still reported.
func skipUnlessAllocsOrdinary(t *testing.T) {
	t.Helper()
	if !allocsOrdinary() {
		t.Skip("allocations are counted only in an ordinary build, checkptr=2 moving variables to the heap, and without fences")
	}
}
