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

// nativeBLAt is where a closureCode has, past ccBase, its baseline
// budget's count, and the Runtime, past rtBase, the poll a spent budget
// cuts the interrupt budget to, which a feedback context's tail calls
// count and read (nativeCtx's blAt).
func nativeBLAt() (left, poll uintptr) {
	return unsafe.Offsetof(closureCode{}.blLeft) - ccBase, unsafe.Offsetof(Runtime{}.blDuePoll) - rtBase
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

// nativeBridgeTableAddr is the bridge's table's address: its check and its
// entry of the code (jit_bridge.go), generated with the feedback
// dispatcher's.
func nativeBridgeTableAddr() uintptr

// nativeBridgeCheck and nativeBridgeIn are the bridge's routines,
// nativeJITIn and nativeJITBack the optimizing tier's entry of the
// handlers and its callee's frame record's continuation
// (jit_native_in.go), nativeJITCompare the native comparison's routine
// (jit_gostub.go's jitCmpCache), and nativeJITLevelBack the continuation
// of the frame record of a level Go unwound as a frame of the native loop
// (jit_loopdrive.go's jitUnwindBegin), and nativeLevelEnd the routine a
// continuation of the handlers' goes to where a level of optimized code
// they entered with no frame of their own has ended (nativeCtx's
// levelEnd); nativeJITLinkIn and nativeJITLinkBack the optimizing tier's
// native call of a function with no optimized code by the handlers and its
// callee's frame record's continuation (jit_native_in.go's linkIn), and
// nativeJITLinkTail its call in tail position of one, which gives its frame
// up first.
var nativeBridgeCheck, nativeBridgeIn, nativeJITIn, nativeJITBack, nativeJITInFast, nativeJITCompare, nativeJITLevelBack, nativeLevelEnd, nativeJITLinkIn, nativeJITLinkBack, nativeJITLinkTail = func() (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) {
	addr := nativeBridgeTableAddr()
	t := (*[11]uintptr)(nativePtr(&addr))
	return t[0], t[1], t[2], t[3], t[4], t[5], t[6], t[7], t[8], t[9], t[10]
}()

// jitInAddr is abi.Encoding's JITIn: nativeJITIn, the feedback
// dispatcher's.
func jitInAddr() uint64 { return uint64(nativeJITIn) }

// jitInFastAddr is abi.Encoding's JITInFast, as jitInAddr is its JITIn.
func jitInFastAddr() uint64 { return uint64(nativeJITInFast) }

// jitLinkInAddr is abi.Encoding's LinkInRoutine: nativeJITLinkIn, the feedback
// dispatcher's.
func jitLinkInAddr() uint64 { return uint64(nativeJITLinkIn) }

// jitLinkTailAddr is abi.Encoding's LinkTailRoutine: nativeJITLinkTail, the
// feedback dispatcher's.
func jitLinkTailAddr() uint64 { return uint64(nativeJITLinkTail) }

// nativeBridgeFor is the bridge's routines a context of dispatcher d
// jumps to (nativeCtx's bridge, bridgeIn): the feedback dispatcher's,
// whose runtime runs the JIT; nativeBridgeNo, every call Go's, for
// another.
func nativeBridgeFor(d *nativeTable) (uintptr, uintptr) {
	if d == nativeFeedback {
		return nativeBridgeCheck, nativeBridgeIn
	}
	return nativeBridgeNo, 0
}
