//go:build (amd64 || arm64) && (!quickjs_jit || android || ios || !((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) || quickjs_nativelayout)

package vm

// nativeFeedback is plain in a build without the JIT, whose binary holds
// no feedback dispatcher: no runtime runs the JIT there (nativeDispatch).
// So it is in the build that reads the layout for the generator.
var nativeFeedback = nativePlain

// nativeTickAt is none: no dispatcher counts a budget.
func nativeTickAt() (tick, counts uintptr) { return 0, 0 }

// nativeBLAt is none: no dispatcher counts a baseline budget.
func nativeBLAt() (left, poll uintptr) { return 0, 0 }

// nativeBaselineTable is 0: no baseline tier without the feedback
// dispatcher.
var nativeBaselineTable uintptr

// nativeTypedBaselineTable is 0: no baseline tier of typed code without
// the feedback dispatcher, whose block holds its resume stub.
var nativeTypedBaselineTable uintptr

// nativeEntryOf is plain's entry: no baseline tier in this build.
func nativeEntryOf(*nativeCtx) uintptr { return nativeBase }

// nativeBridgeFor is nativeBridgeNo: no bridge without the JIT.
func nativeBridgeFor(*nativeTable) (uintptr, uintptr) { return nativeBridgeNo, 0 }

// jitInAddr is 0 and nativeJITBack none: no jitIn without the feedback
// dispatcher, whose block holds it; every call of Go goes to CallGo.
func jitInAddr() uint64 { return 0 }

func jitInFastAddr() uint64 { return 0 }

// jitLinkInAddr and jitLinkTailAddr are 0 and nativeJITLinkBack none: no
// linkIn nor linkTail without the feedback dispatcher, whose block holds
// them.
func jitLinkInAddr() uint64 { return 0 }

func jitLinkTailAddr() uint64 { return 0 }

var nativeJITBack, nativeJITLinkBack uintptr

// nativeJITLevelBack is 0: no level Go unwinds is a frame of the native
// loop without the feedback dispatcher, whose block holds levelBack.
var nativeJITLevelBack uintptr

// nativeLevelEnd is 0: no level of optimized code the handlers enter
// without the feedback dispatcher, whose block holds the routine.
var nativeLevelEnd uintptr

// nativeJITCompare is 0: no native comparison's routine without the
// feedback dispatcher, whose block holds it.
var nativeJITCompare uintptr
