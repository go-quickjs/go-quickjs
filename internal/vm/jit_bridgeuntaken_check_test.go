//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Every test of the package checks each call of Go that takes no level the
// handlers' bridge entered (jitGoTakes, jitBridgeUntakenCheck): the bridge
// stack as at a take (jitBridgeStackCheck), and the level the call passes
// over -- the innermost the bridge entered at or below the calling
// context, above the innermost run of Go's, as jitBridgeTakeAll finds it
// -- claimed by no run: its slot holds no stretch of Go's (regBridge) and
// no run's views reach past it (viewRuns' top), so that nothing Go reads
// by the slot while the level runs untaken is another run's; and its frame
// ends below the stack's top.
func init() {
	jitBridgeUntakenCheck = func(r *Runtime, ctx *abi.Context) {
		s := r.jit
		if jitBridgeStackCheck != nil {
			jitBridgeStackCheck(r, false)
		}
		for i := min(int(jitLevelOf(ctx).Index()), len(s.ssaCtxs)-1); i >= s.regRunAt; i-- {
			if s.jitBridgedCtx(s.ssaCtxs[i]) == nil {
				continue
			}
			if i < len(s.regBridge) && (s.regBridge[i].f != nil || s.regBridge[i].ctx != nil) {
				panic(fmt.Sprintf("vm: a call of Go passed over the level the bridge entered in context %d, whose slot holds a stretch of Go's", i))
			}
			if i < len(s.viewRuns) && s.viewRuns[i].top > i {
				panic(fmt.Sprintf("vm: a call of Go passed over the level the bridge entered in context %d, past which a run's views reach (to %d)", i, s.viewRuns[i].top))
			}
			// Its frame below the stack's top, which the memory meter's walk
			// reads the stack to (memoryMeter.walk): what the level holds is
			// counted with the frames below it, its own not made.
			if own, ok := r.jitBridgeOwn(s.ssaCtxs[i]); ok && own.si >= 0 && own.e != nil && own.e.code != nil {
				if end := own.si + own.e.frameEnd(); end > r.stackTop {
					panic(fmt.Sprintf("vm: a call of Go passed over the level the bridge entered in context %d, whose frame ends at %d past the stack's top %d", i, end, r.stackTop))
				}
			}
			return
		}
	}
}
