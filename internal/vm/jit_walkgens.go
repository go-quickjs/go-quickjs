//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// verifyGens is the verifier's build's check of what jitRegGensIn answers
// from a level's depth word (jitGensCheck); the package's tests check it in
// every build (jitLevelsCheck).
func (r *Runtime) verifyGens(root, idx int, depth uint64) {
	if err := jitGensCheck(r, root, idx, depth&abi.DepthGens != 0); err != nil {
		panic("vm: " + err.Error()) // noscript: jitGensCheck made it
	}
}

// jitGensCheck checks what jitRegGensIn answered, got, against the level
// asked of and its caller alone, whatever the depth: a generator's code's
// level, or one whose caller's word says a generator is among its levels.
// The words of the levels below are checked where the whole walk is
// (jitWalkCheckRunN).
func jitGensCheck(r *Runtime, root, idx int, got bool) error {
	rootWin, ok := r.jitRunWindow(root)
	if !ok {
		return nil
	}
	l := jitGensWalkTop(r, root, idx)
	if l.window == rootWin || l.e == nil {
		return nil
	}
	fn := l.e.key.Value()
	if fn == nil {
		return nil
	}
	want := fn.Generator
	if !want {
		at, in := r.jitScanRecordAt(l)
		if !in {
			return nil
		}
		w, ok := r.jitRegWalk(at)
		if !ok {
			return nil
		}
		if w.window != rootWin {
			si, ok := r.jitStackIndex(w.stack)
			if !ok {
				return nil
			}
			p := jitStackHeaderAt(r, si, w.e.code.Frame(), abi.LevelDepth)
			want = p != nil && *p&abi.DepthGens != 0
		}
	}
	if got != want {
		return fmt.Errorf("a generator's resumption among the levels between contexts %d and %d (%s): the depth word says %v, its code and its caller's word %v", root, idx, fn.Name, got, want)
	}
	return nil
}

// jitGensWalkTop is the level jitRegGensIn is asked of: the one in context
// idx of the run in context root, or, where the run's context holds a native
// callee's words and Go has no view of it (jitViewless), that callee.
func jitGensWalkTop(r *Runtime, root, idx int) jitScanLevel {
	s := r.jit
	c := s.ssaCtxs[root]
	if !jitViewless(r, root) {
		c = s.ssaCtxs[idx]
	}
	l := jitScanLevel{region: uintptr(jitLevelOf(c).Stack()), window: uintptr(jitLevelOf(c).Locals())}
	if id := c.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
		l.e = s.regSelves[id]
	}
	return l
}

// jitViewless reports whether run root is in a call of Go a native
// callee made from the run's context, with no view of any level
// (jitRegGoCallFromRun): its context holds the callee's words, and no
// view stands.
func jitViewless(r *Runtime, root int) bool {
	w, ok := r.jitRunWindow(root)
	return ok && r.jitViewsTop(root) == root && uintptr(jitLevelOf(r.jit.ssaCtxs[root]).Locals()) != w
}
