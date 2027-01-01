//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitPollSweep is the sweep of the stale slots (sweepStaleSlots) at a
// loop's or an entry's poll that native code goes on after (ssa.GoPoll), v
// the context of the level that polls: what the interpreter's back edges
// do once each time the collector has run, for the loops native code runs,
// which come to none of them. Without it a run that loops natively to the
// program's end kept what every call it made had left in the stack, in
// the frames and in the contexts: the closures, the receivers and the
// arguments of calls long returned, and all they reach.
//
// The poll calls Go for its budget whether or not the collector has run or
// runs, and native code does the same after it either way: the sweep is
// Go's alone (internal/jit/README.md, "The write barrier and the marking
// rule").
//
// The slots it clears are those from the stack's top on, which native code
// keeps at the end of what the level that calls Go has there: its frame's
// end, or, at a call that saves the registers, their snapshot's, past it
// (mir's callEntry and savingCall). It is where the handlers find the
// level's core and the level its next callee's window, so that a top too
// low would break the next call, not the sweep alone. All that the level
// goes on with, or an exit of it names, lies below: no slot of a frame that
// runs is cleared, one the code has done with among them. The package's
// tests sweep at every poll, check the top against the level's code's frame,
// and leave in each slot a value that nothing reads and lives
// (jitTestConfig's pollSwept).
//
// A recursion that never loops comes to a poll at its entries alone, once
// its budget of calls is spent; interpreted, to none (sweepStaleSlots).
func (r *Runtime) jitPollSweep(v *abi.Context) {
	s, e := r.jit, gcEpoch.Load()
	he := uint64(0)
	if r.heap != nil {
		he = r.heap.GCCycles()
	}
	hook := r.jitTest.pollSwept
	if e == s.pollEpoch && he == s.pollHeapEpoch && hook == nil {
		return
	}
	// The sweep for this cycle is native code's own: one an interpreted
	// callee's loop made for it began at that loop's depth, and let go of
	// no context.
	s.pollEpoch, r.sweptEpoch = e, e-1
	s.pollHeapEpoch, r.sweptHeapEpoch = he, he-1
	high := r.stackHigh
	r.sweepStaleSlots(r.stackTop)
	s.pollSweeps++
	from := max(int(jitLevelOf(v).Index())+1, s.ctxTop)
	r.jitContextsEnded(from)
	if hook != nil {
		hook(r, v, high, from)
	}
}

// jitContextsEnded lets go of what the native levels that ended left in
// the contexts from from on, which no level that runs has: receivers,
// results, instances and records. It looks at each of them, where a
// stretch's end stops at the first that no level named its code in
// (jitRegStretchEnd): a level whose words its run's context held left its
// own context's code unset, and beside it what the level's code wrote there.
func (r *Runtime) jitContextsEnded(from int) {
	s := r.jit
	for i := from; i < len(s.ssaCtxs); i++ {
		c := s.ssaCtxs[i]
		c.LongRecords = nil
		if c.In != 0 && c.Ins().Kept.Valid != 0 {
			// A header an expansion kept, read no more (jitHeaderGone).
			jitHeaderGone(c)
		}
		c.FrameMap, c.GoState, c.CallState = 0, 0, 0
		c.Ret = 0
		c.This, c.RetValue, c.Instance = abi.Slot{}, abi.Slot{}, abi.Slot{}
		c.GenSent = abi.GoArg{}
		c.NewTarget, c.Function = 0, 0
		c.FrameThis = nil
	}
}
