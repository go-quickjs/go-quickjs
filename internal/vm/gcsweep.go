package vm

import (
	"runtime"
	"sync/atomic"
)

// Stale stack slots and the collectors: the engine heap's, which finds what
// the slots' values name, and Go's, which finds what a frame's own record
// does.
//
// A value popped off the operand stack, or left in the window of a frame that
// has returned, stays in its slot until something writes over it: clearing
// every slot as it is vacated costs a store each. endTurn clears what is
// left once a turn is
// over. But a turn can last as long as the program -- a benchmark suite, a
// server's loop -- and a stale slot keeps what it holds reachable, and what
// that reaches: one node of a linked structure that was removed from it can
// keep every node removed after it, a collection's worth at a time.
//
// A frame that has returned is left as it was too, for the next call at its
// depth to reuse, and holds its call's receiver and closure the same way.
//
// So the stale slots a loop's back edge can see are cleared once each time
// either collector has run: the slots above the running frame's operands, the
// windows of the frames that have returned, and what those frames hold. What
// a stale slot keeps alive is then collectable one cycle later, rather than
// at the end of the turn, and the clearing costs once a cycle rather than
// once a pop. The interpreter does so where a back edge's budget runs out
// (regBackEdge), native code where its own does, at a loop's or an entry's
// poll (jitPollSweep), which lets go of the contexts its ended calls ran in
// too. A turn that comes to neither -- interpreted, a recursion that never
// loops -- keeps its stale slots to its end.
//
// docs/calls.md, "What a returned call leaves", lists what there is.

// gcEpoch counts the cycles of Go's collector, as far as a finalizer can see
// them; the engine heap's are its own to count (heap.Heap's GCCycles).
var gcEpoch atomic.Uint32

// gcSentinel is an object that is garbage as soon as it is made: its
// finalizer runs after the next collection, counts it, and is set on the
// same object again. It makes nothing: over its memory limit Go begins a
// cycle for what a cycle's end makes.
type gcSentinel struct{ _ *int }

func init() { countCycle(&gcSentinel{}) }

func countCycle(s *gcSentinel) { runtime.SetFinalizer(s, cycleCounted) }

func cycleCounted(s *gcSentinel) {
	gcEpoch.Add(1)
	countCycle(s)
}

// sweepStaleSlots lets go of what a turn leaves (turnLeftovers), and clears the
// stack's stale slots when either collector has run since it last did: those
// above sp, the running frame's operand stack pointer, whose window ends at
// stackTop, and the windows of the frames that have returned, up to the
// highest the stack has reached. Native code's sp is the stack's top itself:
// what its frame has done with below it stays (jitPollSweep).
//
// It leaves the high water where it is. The frames below the running one
// go on past its top: a caller's registers past a callee's frame -- a
// call's window of more arguments than its callee has parameters, whose
// frame starts at the window -- which it writes again once the callee
// returns and its top is put back, with no raise of the high water, as
// what is below its top. Lowered to the running frame's top, the high
// water had been below them, and what they held then stayed past what the
// turn's end clears, and went back to the pool with a closed runtime's
// stack: TestJITManySlots' 40-argument call left six arguments so. Only
// endTurn, where nothing runs, lowers it.
func (r *Runtime) sweepStaleSlots(sp int) {
	turnLeftovers[struct{}](r)
	e := gcEpoch.Load()
	he := uint64(0)
	if r.heap != nil {
		he = r.heap.GCCycles()
	}
	if e == r.sweptEpoch && he == r.sweptHeapEpoch {
		return
	}
	r.sweptEpoch = e
	r.sweptHeapEpoch = he
	// The call caches and the realms' go once a cycle too
	// (releaseRegCallsAtCycle).
	r.releaseRegCallsAtCycle()
	if jitBuilt {
		r.jitSweepNote(sp)
	}
	if sp < r.stackTop {
		for i := sp; i < r.stackTop; i++ {
			r.stack[i] = Undefined
		}
	}
	if r.stackHigh > r.stackTop {
		for i := r.stackTop; i < r.stackHigh; i++ {
			r.stack[i] = Undefined
		}
	}
	r.clearReturnedFrames()
	// A frame that runs has its record from calls that have returned, and
	// past the captures open in it those they closed. The record is read as
	// it lies: frameAt would make those native code has put off. Here and
	// not where a turn ends, which an eval's does under every frame that
	// runs.
	for i := range uint(r.frameDepth) {
		if u := r.frames[i/frameBlockSize][i%frameBlockSize].openUpvalues; len(u) < cap(u) {
			clear(u[len(u):cap(u)])
		}
	}
	r.endedStatesLetGo()
}

// endedStatesLetGo lets go of the states the running native contexts made
// for Go (nativeTop) at depths they have returned from. One is made where
// a frame leaves an instruction to Go, and holds the frame's closure, and
// so all it captured, until the next is made at its depth or the base frame
// ends (nativeReset): a recursion whose every level left one held a closure
// a level for as long as its caller ran. A state is written whole when its
// depth is reached again, by Go or by the exit's handler.
func (r *Runtime) endedStatesLetGo() {
	for _, n := range r.nativeCtxs {
		for d := n.depth; d < n.used; d++ {
			if s := n.states[d]; s != nil {
				s.f, s.c, s.cl = nil, nil, nil
			}
		}
		n.used = min(n.used, n.depth)
	}
}

// jitStackHighLowered, in a build with the JIT, has native code's contexts
// forget the high water they last found (abi.Context's HighSeen), which
// must never be above it, where Go has lowered it.
var jitStackHighLowered func(r *Runtime)

// jitReturnedToHost, in a build with the JIT, is what the JIT does as a
// turn ends with no frame running, control back with the host
// (jitReturned).
var jitReturnedToHost func(r *Runtime)

// clearReturnedFrames lets go of what the frames of the calls that have
// returned still hold. A frame is left as it was when its call returns, so
// that the next call at its depth reuses its slices, and so it still holds
// the call's receiver, callee, closure and captured bindings -- a method's
// receiver, a whole data structure, for as long as nothing calls that deep
// again. The slices keep their room; only what they point to goes. The last
// for...in's cursor goes too, and what it walked (forInCursor).
func (r *Runtime) clearReturnedFrames() {
	for i := r.frameDepth; i < r.frameHigh; i++ {
		f := r.frameAt(i)
		f.cl, f.locals, f.args, f.callee, f.thisRef = nil, nil, nil, 0, nil
		f.this, f.newTarget = Undefined, Undefined
		f.regKind = 0
		f.evalVars, f.withScopes = 0, nil
		f.scope[0] = 0
		clear(f.openUpvalues[:cap(f.openUpvalues)])
		f.openUpvalues = f.openUpvalues[:0]
	}
	r.frameHigh = r.frameDepth
	// Returned calls leave their saved arguments beyond the live prefix.
	clear(r.argStack[len(r.argStack):cap(r.argStack)])
	arraySamplesLetGo[struct{}](r)
	if r.siteSamples != nil {
		siteSamplesLetGo[struct{}](r)
	}
	r.regExtrasLetGo()
}
