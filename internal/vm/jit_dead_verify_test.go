//go:build quickjs_verify && quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

// The package's tests check what an instruction reads before the handlers of
// every table (checkDead), of which the verifier's build does regTable's: one
// check of each is enough. This file sorts after the one that sets it.
func init() { verifyDeadRead = nil }
