//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) && !quickjs_nativelayout

package vm

import "unsafe"

// nativeFeedback is the dispatcher of a runtime that runs the JIT
// (nativeDispatch): its handlers record the JIT's feedback -- the calls'
// and runs' counts, the operand lattice (jit_lattice.go) -- every other
// handler plain's. Its table and its own handlers are
// generated (native_handlers_feedback_<arch>.s), in builds with the JIT
// alone, and not in the build that reads the package's layout for the
// generator (native_layout.go), which must not need them.
var nativeFeedback = newNativeTable(nativeFeedbackTableAddr())

// nativeTickAt is where a closureCode has, past ccBase, its budget's runs
// left and its counts, which a feedback context's tail calls count
// (nativeCtx's tickAt).
func nativeTickAt() (tick, counts uintptr) {
	return unsafe.Offsetof(closureCode{}.jitRegTick) - ccBase, unsafe.Offsetof(closureCode{}.jitRegCounts) - ccBase
}

// nativeFeedbackTableAddr is the feedback dispatcher's table's address.
func nativeFeedbackTableAddr() uintptr

// nativeBaselineTable is the baseline tier's table (jit_baseline.go,
// nativegen's stencil.go), generated with the feedback dispatcher's.
var nativeBaselineTable = nativeBaselineTableAddr()

// nativeBaselineTableAddr is the baseline table's address.
func nativeBaselineTableAddr() uintptr

// nativeTypedBaselineTable is the baseline tier's table of typed code
// (nativegen's typedBaselineTable), generated with the feedback
// dispatcher's.
var nativeTypedBaselineTable = nativeTypedBaselineTableAddr()

// nativeTypedBaselineTableAddr is the typed baseline table's address.
func nativeTypedBaselineTableAddr() uintptr
