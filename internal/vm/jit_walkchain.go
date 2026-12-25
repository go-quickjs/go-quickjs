//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The levels of the native calls past a run -- which an unwinding makes
// frames of (jitRegUnwindLevels), and a call of Go's put-off frames are
// made of (jitRegMakeLazy) -- found by their frame records: down from the
// top of the run's stretch (jitRegLevelTops) through the caller each
// level's record names (jitRegWalk) to the run's own level, then from the
// outermost out. Each level's context is its caller's past the contexts of
// the frames its caller's call is made from inlined (abi.CallState's
// InlineN), as the contexts are laid (callerCtxOf).

// The questions of the levels between a run's and a level's that
// levelsCheck checks: whether a generator's resumption is among them
// (jitRegGensIn, by the level's depth word), how many run a code
// (regLevelsIn).
const (
	jitLevelsGens = iota
	jitLevelsOfCode
)

// jitChainLevel is a level of a run's native calls as its frame records
// name it: its context, its window and operands' first, the code it runs.
type jitChainLevel struct {
	ctx           int
	window, stack uintptr
	e             *jitRegEntry
	// callerSt is the state of the call that made the level, of its
	// caller's code, as its frame record names it (jitRegWalk): the state
	// of the call its caller's level makes, the run's own for the
	// outermost; nil where the record names none.
	callerSt *abi.CallState
	// callerWindow and callerStack are the caller's window and operands'
	// first, as the record names them.
	callerWindow, callerStack uintptr
}

// jitRegChain appends to dst the levels of the native calls past the run
// whose own level is in context root, the outermost first, as their frame
// records name them, and returns it: none where no stretch's walk reaches
// the run's level.
func (r *Runtime) jitRegChain(root int, dst []jitChainLevel) []jitChainLevel {
	s := r.jit
	base := len(dst)
	if k := r.jitViewsTop(root); k > root {
		// Every level's view, where the top's and its caller's alone are
		// made (jitLevelViewsWhole).
		k = r.jitLevelViewsWhole(root)
		// Go's views of them, made from the records since native code
		// left (jitLevelViews): read there. Walked again from the top of
		// every stretch of every run, a recursion that left its code
		// every few calls -- each level Go went on with a stretch of its
		// own (jitRegGoOnAt) -- had each unwinding walk every level
		// below it.
		for i := root + 1; i <= k; i++ {
			c := s.ssaCtxs[i]
			// e nil where the view's context is no native call's or names
			// no code of its (jitRegLevelCode's breach): a level Go does
			// not know, which makes no frame (jitRegLevelOfChain,
			// jitRegLevelAt).
			x := jitChainLevel{ctx: i, window: uintptr(jitLevelOf(c).Locals()), stack: uintptr(jitLevelOf(c).Stack()), e: r.jitRegLevelCode(c)}
			// The call that made it, by its record.
			if at, in := r.jitScanRecordAt(jitScanLevel{region: x.stack, window: x.window, e: x.e}); in {
				if w, ok := r.jitRegWalk(at); ok {
					x.callerSt, x.callerWindow, x.callerStack = w.st, w.window, w.stack
				}
			}
			dst = append(dst, x)
		}
		if h := r.jitTest.chainCheck; h != nil {
			h(r, root, dst[base:])
		}
		return dst
	}
	// The run's own window, as Go entered it: not its context's words,
	// which at a call of Go its native callee made with no view are the
	// callee's (jitRegGoCallFromRun).
	rootWin, ok := r.jitRunWindow(root)
	if !ok {
		rootWin = uintptr(jitLevelOf(s.ssaCtxs[root]).Locals())
	}
	walkFrom := func(t jitRegTop) bool {
		start := len(dst)
		l := jitScanLevel{region: t.region, window: t.window, e: t.e}
		for l.window != rootWin {
			at, in := r.jitScanRecordAt(l)
			if !in {
				break
			}
			w, ok := r.jitRegWalk(at)
			if !ok {
				break
			}
			dst = append(dst, jitChainLevel{window: l.window, stack: l.region, e: l.e, callerSt: w.st, callerWindow: w.window, callerStack: w.stack})
			l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
		}
		if l.window != rootWin {
			dst = dst[:start]
			return false
		}
		slices.Reverse(dst[start:])
		ctx := root
		for k := range dst[start:] {
			ctx++
			dst[start+k].ctx = ctx
		}
		return true
	}
	found := false
	if root >= 0 && root < len(s.ssaCtxs) {
		c := s.ssaCtxs[root]
		lv := jitLevelOf(c)
		if lv.Live() == 0 && root < len(s.regRuns) && s.regRuns[root].f != nil {
			if !s.nativeCalleeIn(s.calleeCtxOf(root)) {
				win := uintptr(lv.Locals())
				if win == rootWin {
					found = true
				} else {
					var te *jitRegEntry
					if id := c.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
						te = s.regSelves[id]
					}
					found = walkFrom(jitRegTop{region: uintptr(lv.Stack()), window: win, e: te})
				}
			}
		}
	}
	if !found {
		r.jitRegLevelTops(func(t jitRegTop) bool {
			if walkFrom(t) {
				found = true
				return false
			}
			return true
		})
	}
	if !found {
		dst = dst[:base]
	}
	if h := r.jitTest.chainCheck; h != nil {
		h(r, root, dst[base:])
	}
	return dst
}

func (s *jitState) jitUnwindPut(u *jitUnwind) {
	var levels []jitRegLevel
	if clear(u.levels); cap(u.levels) <= 64 {
		levels = u.levels[:0]
	}
	var frames []*frame
	if clear(u.frames); cap(u.frames) <= 64 {
		frames = u.frames[:0]
	}
	var loopFrames []bool
	if cap(u.loopFrames) <= 64 {
		loopFrames = u.loopFrames[:0]
	}
	var shown []*frame
	if clear(u.shown); cap(u.shown) <= 64 {
		shown = u.shown[:0]
	}
	var shownN []int
	if cap(u.shownN) <= 64 {
		shownN = u.shownN[:0]
	}
	var paused []*frame
	if clear(u.paused); cap(u.paused) <= 64 {
		paused = u.paused[:0]
	}
	var pausedSet []bool
	if cap(u.pausedSet) <= 64 {
		pausedSet = u.pausedSet[:0]
	}
	*u = jitUnwind{
		levels:     levels,
		frames:     frames,
		loopFrames: loopFrames,
		shown:      shown,
		shownN:     shownN,
		paused:     paused,
		pausedSet:  pausedSet,
	}
	if len(s.unwindPool) < 16 {
		s.unwindPool = append(s.unwindPool, u)
	}
}
