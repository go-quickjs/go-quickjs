//go:build quickjs_verify && quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"maps"
)

// The verifier's build checks each answer a look at all the baseline code
// takes from its one read of the stack (blOnStack) against the stack and
// the contexts as they are at the question; what a look at the register
// code found of the native calls under way (regCalledInLook) against a walk
// at each question, and of the levels Go has no views of (regLevelsInLook)
// against their chains; and a walk's lookup of a run by its window (regRunDownTo)
// against all the runs.
func init() {
	blHeldCheck = func(s *jitState, lo, hi uint64, held bool) {
		if now, _ := s.blHolds(lo, hi); now != held {
			panic(fmt.Sprintf("vm: baseline code from %#x to %#x is held: %v by the look's read of the stack, %v by the stack", lo, hi, held, now))
		}
	}
	regCallsCheck = func(s *jitState, called jitCalled) {
		if now := s.regCalledFnsWalk(); now.all != called.all || !maps.Equal(now.fns, called.fns) {
			panic(fmt.Sprintf("vm: native calls run %d functions (all: %v) by the look's walk, %d (all: %v) now", len(called.fns), called.all, len(now.fns), now.all))
		}
	}
	regLevelsCheck = func(s *jitState, e *jitRegEntry, n int) {
		now := 0
		for j := range s.lazy {
			if lz := &s.lazy[j]; !lz.made {
				now += s.regLevelsIn(e, lz.root, lz.idx)
			}
		}
		if now != n {
			panic(fmt.Sprintf("vm: %d levels run code %d by the look's walk, %d now", n, e.self, now))
		}
	}
	regRunWalkCheck = func(s *jitState) {
		prev := -1
		for i := range s.regRuns {
			if run := &s.regRuns[i]; run.f != nil {
				if run.wb <= prev {
					panic(fmt.Sprintf("vm: active regRun %d window %d not after previous %d", i, run.wb, prev))
				}
				prev = run.wb
			}
		}
		s.regCalls.runsSorted = true
	}
	regRunCheck = func(s *jitState, wb, at int, is bool) {
		if is {
			return
		}
		if s.regCalls.runsSorted {
			foundLater := false
			for k := at + 1; k < len(s.regRuns); k++ {
				if run := &s.regRuns[k]; run.f != nil {
					if run.wb > wb {
						return
					}
					foundLater = true
					break
				}
			}
			if !foundLater {
				return
			}
		}
		read := s.regCalls.read
		all := s.isRegRunWindow(wb)
		s.regCalls.read = read // not the walk's
		if all != is {
			panic(fmt.Sprintf("vm: the window at %d is a run's: %v by the runs in order, %v by all of them", wb, is, !is))
		}
	}
}
