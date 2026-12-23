//go:build quickjs_verify && quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

// The verifier's build checks the arguments of each frame made of a level
// the bridge entered (jitVerifyFrameArgs).
func init() { jitFrameArgsCheck = jitVerifyFrameArgs }
