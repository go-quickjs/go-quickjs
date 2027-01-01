//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Every test of the package runs with the frames made of put-off levels
// checked (jitLazyMadeCheck): jitRegMakeLazy, which makes them from the
// depth the call of Go left room at (jitLazyLevels' depth), ends at the
// depth past the room (its end), as the call counted it -- the levels'
// frames, those of the inlined frames their calls are made from, a
// built-in loop's below a callback's and the calling level's own. A frame
// left out, or one too many, panics where it is made.
func init() {
	jitLazyMadeCheck = func(r *Runtime, lz *jitLazyLevels) {
		if r.frameDepth != lz.end {
			panic(fmt.Sprintf("vm: the frames of levels put off end at depth %d, the room left for them at %d: root %d, level %d, from depth %d, top %v",
				r.frameDepth, lz.end, lz.root, lz.idx, lz.depth, lz.top))
		}
	}
	// And the frames made at once where a generator's resumption is among
	// the levels: they end at the depth native code counted (the calling
	// level's abi.LevelDepth), its own frame the last.
	jitLevelsMadeCheck = func(r *Runtime, idx, root int) {
		if want := int(abi.DepthOf(r.jitHeaderWord(r.jit.ssaCtxs[idx], abi.LevelDepth))); r.frameDepth != want {
			panic(fmt.Sprintf("vm: the frames of levels with a generator's among them end at depth %d, native code counted %d: root %d, level %d",
				r.frameDepth, want, root, idx))
		}
	}
}
