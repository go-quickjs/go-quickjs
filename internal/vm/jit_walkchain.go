//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "slices"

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
}

// jitRegChain appends to dst the levels of the native calls past the run
// whose own level is in context root, the outermost first, as their frame
// records name them, and returns it: none where no stretch's walk reaches
// the run's level.
func (r *Runtime) jitRegChain(root int, dst []jitChainLevel) []jitChainLevel {
	s := r.jit
	base := len(dst)
	rootWin := uintptr(jitLevelOf(s.ssaCtxs[root]).Locals())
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
			dst = append(dst, jitChainLevel{window: l.window, stack: l.region, e: l.e})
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
			ctx += 1 + inl[k]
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
