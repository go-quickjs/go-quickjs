//go:build quickjs_verify && quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "fmt"

// The verifier's build checks each answer a look at all the baseline code
// takes from its one read of the stack (blOnStack) against the stack and
// the contexts as they are at the question.
func init() {
	blHeldCheck = func(s *jitState, lo, hi uint64, held bool) {
		if now, _ := s.blHolds(lo, hi); now != held {
			panic(fmt.Sprintf("vm: baseline code from %#x to %#x is held: %v by the look's read of the stack, %v by the stack", lo, hi, held, now))
		}
	}
}
