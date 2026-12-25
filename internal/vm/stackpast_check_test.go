//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "fmt"

// Under QJS_TEST_VIEWCHECKS (jitViewChecksLane) every turn's end of the
// package's tests looks at the whole stack once endTurn has cleared it to
// the high water: a slot that holds anything was written past the stack's
// top by what left without raising the high water past it, and stays for
// as long as nothing is written over it. ReleaseClosed's stacks are looked
// at in every run (withReleaseCheck).
func init() {
	lowered := jitStackHighLowered
	if !jitViewChecksLane || lowered == nil {
		return
	}
	jitStackHighLowered = func(r *Runtime) {
		lowered(r)
		if i := stackPast(r.stack, r.stackTop); i >= 0 {
			panic(fmt.Sprintf("vm: the turn's end left slot %d of the stack, %d past its top, holding %v: written past the high water", i, i-r.stackTop, r.stack[i]))
		}
	}
}
