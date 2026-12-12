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

// The counts of levels between a run's and a level's that levelsCheck
// checks: whether a generator's resumption is among them (jitRegGensIn),
// how many run a code (regLevelsIn).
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
			x := jitChainLevel{ctx: i, window: uintptr(jitLevelOf(c).Locals()), stack: uintptr(jitLevelOf(c).Stack())}
			if x.e = r.jitRegCodeNamed(c); x.e == nil {
				if cl := r.jitCtxClosure(c); cl != nil {
					x.e = r.jitRegCodeNow(cl)
				}
			}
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
	var inl []int
	found := false
	r.jitRegLevelTops(func(t jitRegTop) bool {
		start := len(dst)
		inl = inl[:0]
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
			// The contexts between the level's and its caller's: those of
			// the frames its caller's call is made from inlined.
			inl = append(inl, int(w.st.InlineN))
			l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
		}
		if l.window != rootWin {
			dst = dst[:start]
			return true
		}
		found = true
		slices.Reverse(dst[start:])
		slices.Reverse(inl)
		ctx := root
		for k := range dst[start:] {
			ctx++
			dst[start+k].ctx = ctx
		}
		return false
	})
	if !found {
		dst = dst[:base]
	}
	if h := r.jitTest.chainCheck; h != nil {
		h(r, root, dst[base:])
	}
	return dst
}
