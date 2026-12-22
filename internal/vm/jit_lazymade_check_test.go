//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "fmt"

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
}
