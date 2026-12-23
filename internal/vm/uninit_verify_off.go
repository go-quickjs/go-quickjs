//go:build !quickjs_verify

package vm

// verifyNoMarkerArgs is the verifier's build's (uninit_verify.go).
func verifyNoMarkerArgs(*funcData, Value, []Value) {}
