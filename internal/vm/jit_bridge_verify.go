//go:build quickjs_verify && quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "github.com/go-quickjs/go-quickjs/internal/jit"

// The verifier's build checks the arguments of each frame made of a level
// the bridge entered (jitVerifyFrameArgs), and that no cell is open on a slot
// of a compact frame Go writes (jitCheckCompact).
func init() {
	jitFrameArgsCheck = jitVerifyFrameArgs
	jit.CompactCheck = jitCheckCompact
}
