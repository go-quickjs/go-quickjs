//go:build (amd64 || arm64) && (!quickjs_jit || android || ios || !((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)))

package vm

// nativeJITExit is never asked for: no bridge enters optimized code where
// there is none (jit_bridge.go).
func (r *Runtime) nativeJITExit(*regState, *nativeCtx) (Value, bool) {
	panic("vm: a bridge's exit with no JIT")
}
