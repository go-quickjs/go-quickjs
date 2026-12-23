//go:build quickjs_nativelayout && quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "reflect"

// The JIT's types the bridge reads (jit_bridge.go): a code's entry and
// state, its function's link, the runtime's contexts and what they share.
func init() {
	nativeLayoutJIT = append(nativeLayoutJIT,
		reflect.TypeFor[jitRegEntry](),
		reflect.TypeFor[jitEntry](),
		reflect.TypeFor[jitSSAStats](),
		reflect.TypeFor[jitLink](),
		reflect.TypeFor[jitState](),
		reflect.TypeFor[jitShared](),
		reflect.TypeFor[jitRegRun](),
		reflect.TypeFor[jitCmpCache](),
		reflect.TypeFor[jitCmpOperand](),
		reflect.TypeFor[dateObject](),
		reflect.TypeFor[jitBridgeEntry](),
	)
	nativeLayoutJITConsts = map[string]uint64{
		"blDueRoom":  blDueRoom,
		"blDueRetry": blDueRetry,
		// The typed pc map's word of a template whose typed code's
		// baseline code was let go of (jit_typed.go).
		"blTypedDueMap": uint64(blTypedDueMap),
		// The native Call's count of a slow code's calls toward its
		// retry (jitRegRetrySlow).
		"jitNativeRetry": jitNativeRetry,
		// A call site's count's note of a call in tail position met deep
		// in the stack (jit_freq.go).
		"jitCountDeep": jitCountDeep,
		// What an operand of a comparison or an operator converts by
		// (jitCmpWay).
		"jitCmpValueOf":     uint64(jitCmpValueOf),
		"jitCmpToPrimitive": uint64(jitCmpToPrimitive),
		"jitCmpDate":        uint64(jitCmpDate),
		"jitCmpToString":    uint64(jitCmpToString),
	}
}
