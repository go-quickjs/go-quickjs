//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "fmt"

// regCallsLook is what a look at the register code the cache holds or let
// go of -- the flush, the room made, the state's release, the closing of
// retired code -- knows of the native calls under way (regCalled): under
// says one is under way, known that it has walked their levels, and called
// is what it found; levelsKnown that it has counted the levels Go has yet
// to make views of (regLevelsOf), and levels how many run each code, by
// its id (jitRegEntry's self).
//
// Each code let go of is closed only if no native call runs it or its
// function (regClose), and a walk reads every level there is: asked anew
// for each, a flush of thousands of codes at the bottom of a recursion
// thousands of levels deep read tens of millions.
//
// What the look's walks found stays right to its end: a look lets go of
// code, on the runtime's goroutine, and runs no script and enters no
// native code, so no call begins or ends under it. (One that had ended
// would keep a code until the next look, and never close one in use.)
type regCallsLook struct {
	under, known bool
	levelsKnown  bool
	runsSorted   bool
	// callsNamed says that the look has found the words in the contexts
	// that name calls' descriptions (jitState's callNames).
	callsNamed bool
	called     jitCalled
	// gapAt and gapEnd are the gap checkRunFound last went over: no run is
	// under way in the contexts between the two, and one is in gapEnd, or
	// gapEnd is the runs' number. gapAt is -2 where it has been over none.
	gapAt, gapEnd int32
	levels        map[uint64]int
	// read counts the levels walked and the runs asked for their windows,
	// in and out of looks, for the package's tests.
	read uint64
}

// regCallsCheck, set in the verifier's build, panics unless called is what
// a walk now finds; regLevelsCheck, unless n is how many levels of those
// regLevelsOf counts by their chains run e's code now.
var (
	regCallsCheck  func(s *jitState, called jitCalled)
	regLevelsCheck func(s *jitState, e *jitRegEntry, n int)
)

// regRunWalkCheck, checkRunsInOrder in the verifier's build and the package's
// tests, panics unless the windows of the runs under way go up the stack in the
// order the runs began, which regRunDownTo goes by: once as a walk of the
// stretches begins, which sets runsSorted for what it looks up and puts it back
// after. regRunCheck, checkRunFound there, panics unless is says whether any run
// under way has its window at wb, where the search came to at.
var (
	regRunWalkCheck func(s *jitState)
	regRunCheck     func(s *jitState, wb, at int, is bool)
)

func checkRunsInOrder(s *jitState) {
	prev := -1
	for i := range s.regRuns {
		if run := &s.regRuns[i]; run.f != nil {
			if run.wb <= prev {
				panic(fmt.Sprintf("vm: active regRun %d window %d not after previous %d", i, run.wb, prev))
			}
			prev = run.wb
		}
	}
	s.regCalls.runsSorted, s.regCalls.gapAt = true, -2
}

// checkRunFound asks the next run past at where the runs are known to be in
// order: with that one's window past wb too, no run has it. The levels of a
// stretch above one run all come to that run, and the contexts past it are the
// levels' own, with no run in them: gone over for each level, those of a
// recursion made the walk of its stack quadratic, so that they are gone over
// for the first (gapAt). Elsewhere it asks all the runs.
func checkRunFound(s *jitState, wb, at int, is bool) {
	if is {
		return
	}
	k := &s.regCalls
	if k.runsSorted {
		if k.gapAt != int32(at) {
			next := at + 1
			for next < len(s.regRuns) && s.regRuns[next].f == nil {
				next++
			}
			k.gapAt, k.gapEnd = int32(at), int32(next)
		}
		if int(k.gapEnd) >= len(s.regRuns) || s.regRuns[k.gapEnd].wb > wb {
			return
		}
	}
	read := k.read
	all := s.isRegRunWindow(wb)
	k.read = read // not the walk's
	if all != is {
		panic(fmt.Sprintf("vm: the window at %d is a run's: %v by the runs in order, %v by all of them", wb, is, !is))
	}
}

// regLookBegin begins a look, which regLookEnd ends however the look does,
// given what this answers: false under another look, which ends itself.
func (s *jitState) regLookBegin() bool {
	if s.regCalls.under {
		return false
	}
	s.regCalls.under = true
	return true
}

// regLookEnd ends the look own says regLookBegin began, and drops what it
// found.
func (s *jitState) regLookEnd(own bool) {
	if own {
		s.regCalls = regCallsLook{read: s.regCalls.read}
		s.callNames = letGoCallNames(s.callNames)
	}
}

// regCalledInLook is regCalledFns under a look: walked for at its first
// question.
func (s *jitState) regCalledInLook() jitCalled {
	if s.ctxTop == 0 {
		return jitCalled{}
	}
	k := &s.regCalls
	if !k.known {
		k.called, k.known = s.regCalledFnsWalk(), true
	}
	if regCallsCheck != nil {
		regCallsCheck(s, k.called)
	}
	if h := s.rt.jitTest.scanCheck; h != nil {
		h(s.rt, jitScan{kind: jitScanCalledFns, fns: k.called})
	}
	return k.called
}

// regCalledFnInLook is regCalled under a look.
func (s *jitState) regCalledFnInLook(e *jitRegEntry) bool {
	fn := e.key.Value()
	return fn != nil && s.regCalledInLook().has(fn)
}

// regLevelsInLook is what regLevelsOf counts by the levels' chains
// (regLevelsIn), under a look: all the levels' codes counted at its first
// question.
func (s *jitState) regLevelsInLook(e *jitRegEntry) int {
	k := &s.regCalls
	if !k.levelsKnown {
		k.levelsKnown = true
		for j := range s.lazy {
			lz := &s.lazy[j]
			if lz.made {
				continue
			}
			s.chainScratch = s.rt.jitRegChain(lz.root, s.chainScratch[:0])
			k.read += uint64(len(s.chainScratch))
			for _, x := range s.chainScratch {
				if x.ctx >= lz.idx {
					break
				}
				if k.levels == nil {
					k.levels = map[uint64]int{}
				}
				k.levels[s.ssaCtxs[x.ctx].CodeID()]++
			}
			clear(s.chainScratch)
		}
	}
	n := 0
	if e.self != 0 {
		n = k.levels[uint64(e.self)]
	}
	if regLevelsCheck != nil {
		regLevelsCheck(s, e, n)
	}
	return n
}

// regRunDownTo looks for a run whose window is at index wb of the VM's
// stack among those in context at and below, from the innermost out, and
// reports whether there is one and where the search goes on for a level
// further out. A run's window lies in the stack past those of the runs
// under way as it began, so that the search ends at the first run at wb or
// before it: a walk of a stretch, whose levels' windows go down the stack,
// passes each run once.
func (s *jitState) regRunDownTo(wb, at int) (bool, int) {
	for at = min(at, len(s.regRuns)-1); at >= 0; at-- {
		s.regCalls.read++
		if run := &s.regRuns[at]; run.f != nil && run.wb <= wb {
			if regRunCheck != nil {
				regRunCheck(s, wb, at, run.wb == wb)
			}
			return run.wb == wb, at
		}
	}
	if regRunCheck != nil {
		regRunCheck(s, wb, -1, false)
	}
	return false, at
}
