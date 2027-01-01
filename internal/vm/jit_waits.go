//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// While Go finishes a level that left native code -- the top of a run's
// native calls (jitRegTopExit, jitUnwindTopBegin) or each of them in turn
// (jitRegUnwindLevelsTo) -- the levels below it wait at their calls, their
// spills, keeps and headers where their code left them. Their code goes on
// from those, or Go from the call's state, which it reads there. No frame
// record leads a walk of the levels to them: the level above, whose record
// did, has ended or runs as a frame of Go's, a loop's record over its own.
// So each is written down as it begins to wait, and what scans the levels
// for the heap finds it here, with the call it waits at, whose maps say what
// it holds. Not found, a string its code held in a spill as a plain
// reference was freed while the level above ran.

// jitWait is a level waiting: its context's index, the code it runs and its
// call's state.
type jitWait struct {
	ctx int
	e   *jitRegEntry
	st  *abi.CallState
}

// jitWaitAt writes down that the level in context ctx waits at the call that
// returns to back.
func (r *Runtime) jitWaitAt(ctx int, back uintptr) {
	e, st := r.jitCallAt(back)
	if st == nil {
		// Unreachable: a level's return goes to a call of its caller's code,
		// or to that call's lazy prefix, both with the call's marker.
		panic(fmt.Sprintf("vm: the level in context %d waits at no call of native code", ctx))
	}
	s := r.jit
	s.waits = append(s.waits, jitWait{ctx: ctx, e: e, st: st})
}

// jitWaitLevels writes down the waiting levels of an unwinding: the run in
// context idx and each of levels but the innermost, which Go finishes
// first -- or that one too, below top, which Go has finished.
func (r *Runtime) jitWaitLevels(idx int, levels []jitRegLevel, top *jitTopAnswer) {
	ctx := idx
	for k := range levels {
		r.jitWaitAt(ctx, levels[k].back)
		ctx = levels[k].ctx
	}
	if top != nil {
		r.jitWaitAt(ctx, top.l.back)
	}
}

// jitWaitsTo forgets the waiting levels past the first n: they have gone on
// or ended.
func (s *jitState) jitWaitsTo(n int) {
	if n < len(s.waits) {
		clear(s.waits[n:])
		s.waits = s.waits[:n]
	}
}

// jitWaitOver forgets the wait of the level in context ctx, the newest,
// which goes on now: its spills are its code's to write again, or its call's
// state is written to its frame.
func (s *jitState) jitWaitOver(ctx int) {
	if n := len(s.waits); n != 0 && s.waits[n-1].ctx == ctx {
		s.jitWaitsTo(n - 1)
	}
}

// jitWaiting gives visit each waiting level, as the walk of the levels gives
// those it finds (jitScanLevels), and the state of the call it waits at. It
// is given as a root: the record below its window may be a loop's by now,
// and its caller, where that waits too, is in the list itself.
func (r *Runtime) jitWaiting(visit func(l jitScanLevel, st *abi.CallState)) {
	s := r.jit
	for i := range s.waits {
		w := &s.waits[i]
		lv := jitLevelOf(s.ssaCtxs[w.ctx])
		visit(jitScanLevel{region: uintptr(lv.Stack()), window: uintptr(lv.Locals()), e: w.e, root: true}, w.st)
	}
}
