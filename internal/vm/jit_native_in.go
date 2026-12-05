//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// The optimizing tier's calls of callees with no optimized code, by the
// register interpreter's handlers: the bridge's other way. A run Go
// entered whose code calls such a callee through Go (a call of Go, made
// where a native call's link has no entry) is given, at the first such
// call, a native context whose base frame is the run's (jitInAttach), named
// by its level's context (abi.Context's Region). From then on mir's routine
// of calls of Go goes to the handlers' jitIn (abi.Encoding's JITIn), which
// makes the callee's frame as a call handler makes it, its record's
// continuation jitBack, and runs it by the handlers, natively; the callee's
// return comes back to the level's code at jitBack, which writes the call's
// result where Go's would be and goes on where the call of Go goes on, with
// no call of Go. jitIn goes on to the call of Go where it may not: a callee
// the JIT takes, a call it does not make (a construction, a wide one, one
// from an inlined callee), no room or frame, an interrupt due.
//
// Where the callee's frames leave for Go -- an instruction a handler leaves,
// a frame's end, a throw, a level the bridge entered leaving -- the exit
// returns to the run's Go loop (jitRegStretch), which finds the level marked
// (abi.ExitNative) and runs the frames by nativeDrive (jitInRegion) until
// the callee's frame ends: its native return comes back to Go (jitOut), a
// frame Go ends at it stops there (nativeJITInEnd). Then the call goes on as
// Go's call of it would: the result the call's, a throw the level's handler's
// or the call's to finish at an exit, and the level's code entered again
// where the call of Go goes on (jit's SSACode.GoOn).

// jitInOn says the runtime's runs may call by the handlers: native
// handlers, and the JIT's feedback dispatcher, whose block jitIn is in.
func (r *Runtime) jitInOn() bool {
	return jitInAddr() != 0 && regNativeBuilt && r.runNative && nativeFeedback != nativePlain && r.nativeDispatch() == nativeFeedback
}

// jitInClosure reports whether callee is a closure's function: the only
// callees jitIn calls by the handlers or learns (jitInCallee,
// jitInLearn), so that a call of Go of a built-in -- which no handler
// runs -- asks nothing of jitIn's (jitInGoCall, jitInLearn): a call of
// JSON.stringify or a Map's method from native code paid for both at each
// call.
func jitInClosure(callee Value) bool {
	if !callee.IsObject() {
		return false
	}
	fd := callee.Object().fn()
	return fd != nil && fd.closure != nil
}

// jitInCallee reports whether callee is a function jitIn calls by the
// handlers, as jitIn checks it: a closure's, not bound nor with what only
// some functions have, of this realm, whose register code the handlers may
// enter so (regCode's jitIn), which the JIT does not take, and with no
// typed code.
func (r *Runtime) jitInCallee(callee Value) bool {
	if !callee.IsObject() {
		return false
	}
	fd := callee.Object().fn()
	if fd == nil || fd.bound || fd.extra != nil || fd.closure == nil {
		return false
	}
	cl := fd.closure
	cc := cl.closureCode
	return cl.realm == r.Realm && cc.reg != nil && cc.reg.jitIn && !cc.jitEnters && cc.regTyped == nil && cc.asmTried && cc.jitInKnown
}

// The reasons a level's call of a function the handlers may run is left
// to Go though no native context is in the way (jitInAttach), which
// JITInRefusals counts by name.
const (
	// jitInNested: the level is a native callee's, with no Go frame of
	// its own, or a call Go makes for one.
	jitInNested = iota
	// jitInBridged: the level is one the bridge entered from the
	// handlers, whose native context is the bridge's.
	jitInBridged
	// jitInGiven: the frame was given to another function's code by a
	// call in tail position.
	jitInGiven
	// jitInTyped: the level runs typed code.
	jitInTyped
	// jitInTail: the level's function has calls in tail position, which
	// may give its frame away natively.
	jitInTail
	// jitInNotTop: the level's frame is not the runtime's top frame (a
	// script's or a module's body).
	jitInNotTop
	// jitInGens: a native callee's level among whose levels below it is a
	// generator's resumption, whose frames a call of Go makes at once
	// (jitRegGoCallLevels).
	jitInGens
	// The calls jitIn left to Go of a level with its native context
	// (jitInFallbacks), by what jitIn found: jitInBusy, the native
	// context running the frames of another call already (its depth not
	// 0); jitInOperands, more operands than a window jitIn writes;
	// jitInReceiver, a method's call of a function that coerces its this
	// on a primitive; jitInFrames, the frame limit; jitInInterrupt, an
	// interrupt due; jitInBlock, a frame past the frames' block at hand;
	// jitInRoom, no room on the stack; jitInLearning, a function Go has
	// not made the call of there (jitInLearn); jitInOther, none of those.
	jitInBusy
	jitInOperands
	jitInReceiver
	jitInFrames
	jitInInterrupt
	jitInBlock
	jitInRoom
	jitInLearning
	jitInOther
	jitInReasons
)

// The calls of Go of a function the handlers may run that jitIn did not
// reach (jitState's jitInMissed): one from an inlined callee's frame,
// which jitIn leaves to Go (jitRegGoCallInlined); and one of a level whose
// context names a native context given for an earlier run in it, by the
// first of what jitIn checks that differs -- the context's Code, its
// Locals, the frame depth native code runs the level at, the run.
const (
	jitInMissedInlined = iota
	jitInMissedCode
	jitInMissedLocals
	jitInMissedDepth
	jitInMissedRun
	// The attaches (jitInAttach), each a call of Go, by whether the
	// context's last level given one ran the same code, and whether the
	// level is the run's or a native callee's.
	jitInAttachSameRoot
	jitInAttachSameNested
	jitInAttachOtherRoot
	jitInAttachOtherNested
	jitInMissedReasons
)

// jitInMissedNames are JITInRefusals' names of jitInMissed's reasons.
var jitInMissedNames = [jitInMissedReasons]string{"missed: inlined frame", "missed: stale code", "missed: stale locals",
	"missed: stale depth", "missed: stale run", "attach: same code, run's level", "attach: same code, native callee's level",
	"attach: other code, run's level", "attach: other code, native callee's level"}

// jitInReasonNames are JITInRefusals' names of the reasons.
var jitInReasonNames = [jitInReasons]string{"nested", "bridged", "given", "typed", "tail", "not top", "generators",
	"left: busy", "left: operands", "left: receiver", "left: frames", "left: interrupt", "left: frame block", "left: room", "left: learning", "left: other"}

// jitInStale is a native context's jitRunAt once the stretch its level ran
// in has ended (jitInStaleFrom): no run's, which jitIn finds differs from
// the run calls of Go are of, and rebinds.
const jitInStale = ^uintptr(0)

// jitInLevelDepth is the runtime's frame depth the frame of the level in
// context level is at, for Go's calls from it, where from is the frame
// depth native code runs the run at and runAt the run calls of Go are of
// (jitState's regRunAt, its root context's index past one): the run's own
// frame's for the run's level, and for a native callee's level past one
// frame for each level from the root's on, and the built-in's frame below
// its own where loop says a built-in's loop calls it (jitInLoopBelow) --
// jitRegNestedBegin's. Native code's rebinding of a native context (jitIn)
// computes it alike, from the runtime's frame depth, the context's Level,
// regRunAt and the context below's Live and Loop.
func jitInLevelDepth(from, level, runAt, loop uintptr) uintptr {
	return from + level - (runAt - 1) + loop
}

// jitInLoopBelow is 1 where the native callee's level in context idx is
// called by a built-in's loop, whose frame Go puts below the level's
// (jitRegNestedBegin): the context below it its caller's -- not an inlined
// callee's (abi.LiveSkip), save the root's -- and in such a loop (its
// Loop, which native code sets only at such a loop's call); else 0.
func (s *jitState) jitInLoopBelow(idx int) uintptr {
	if ci := s.callerCtxOf(idx); ci == idx-1 && s.ssaCtxs[ci].Loop != 0 {
		return 1
	}
	return 0
}

// jitInLevelCheck gives a test's check (jitTestConfig's inLevel) the
// level in context ctx, of run, where its native context is its own and
// current. Out of line, so that a call of Go a test does not check costs a
// load and a branch.
//
//go:noinline
func (r *Runtime) jitInLevelCheck(ctx *abi.Context, run *jitRegRun) {
	if ctx.Region == 0 {
		return
	}
	if nc := (*nativeCtx)(nativePtr(&ctx.Region)); nc.jitCode == uintptr(ctx.Code) && nc.jitLocals == uintptr(ctx.Locals) &&
		nc.jitRunAt == uintptr(r.jit.regRunAt) && nc.jitDepth == uintptr(r.frameDepth) {
		r.jitTest.inLevel(ctx, nc, *run)
	}
}

// jitInAttach gives the level in context ctx, of run idx -- a run Go
// entered, whose frame is its own and the runtime's top -- a native
// context whose base frame is the run's (abi.Context's Region), at a call
// of Go of callee, a function the handlers may run (jitInCallee): its calls
// of such callees from then on go by jitIn, natively. Asked at a call of
// Go of a function, so that a run that never calls one makes no native
// context. A level it may not give one is counted by why
// (JITInRefusals).
func (r *Runtime) jitInAttach(ctx *abi.Context, idx int, run *jitRegRun, count bool) {
	s := r.jit
	why := -1
	switch {
	case run.own != 0 && run.own != -1, run.own == 0 && ctx.ReturnTo != 0:
		why = jitInNested
	case run.own == -1 && s.regGens && r.jitRegGensIn(run.root, idx):
		why = jitInGens
	case ctx.Native != 0:
		// The bridge's level, running natively, which Go has not taken
		// over (jitBridgeTake).
		why = jitInBridged
	case run.given || run.f.cl.reg != run.c:
		why = jitInGiven
	case run.c.typed:
		why = jitInTyped
	case run.f.cl.fn.HasTailCall:
		why = jitInTail
	case r.frameDepth == 0 || run.f != &r.frames[uint(r.frameDepth-1)/frameBlockSize][uint(r.frameDepth-1)%frameBlockSize]:
		// The handlers make the callee's frame past the runtime's top
		// frame, which must be the level's own.
		why = jitInNotTop
	}
	if why >= 0 {
		if count {
			s.jitInRefused[why]++
		}
		return
	}
	st := r.regEnter(run.f, run.c)
	nc := st.native
	if nc == nil {
		nc = r.newNativeCtx(st)
	}
	nc.epoch = uintptr(unsafe.Pointer(&r.shapes.globalEpoch))
	nc.depth, nc.framed = 0, 0
	nativeSetTop(nc, uintptr(unsafe.Pointer(st.regs)), run.f, run.c)
	// The feedback dispatcher's table, whose handlers jitIn's copy of
	// enter is; jitIn sets the context's table at each call by the
	// callee's tier (nativegen's jitEnter): the baseline table where its
	// template has baseline code, entered at its entry word, this one
	// where not. Returns count a callee's runs in either alike
	// (TestBaselineReturnsCountRuns). Left as a return's dispatch made it
	// (blCaller), the table had been the calling level's template's tier,
	// whatever the callee's.
	nc.table = nc.disp.addr
	nc.top, nc.topOK = st, 1
	nc.jitFail, nc.jitGoFast = uintptr(jit.CallGo()), jitGoFastAddr()
	// The native comparison's routine, and its way to Go (jitCompareRestGo).
	nc.jitCmpAt, nc.jitCmpGo = nativeJITCompare, jitCompareRestStubAddr()
	// What jitIn checks the level still has, and the depth its callees'
	// frames are made past: the level's frame's, the runtime's top -- a
	// native callee's made for the call of Go (jitRegGoCallNested), past
	// the depths kept for the levels below it.
	nc.jitCode, nc.jitLocals, nc.jitDepth = uintptr(ctx.Code), uintptr(ctx.Locals), uintptr(r.frameDepth)
	// The frame depth native code runs the level at: its run's frame's,
	// below the depths Go keeps for a native callee's levels and frame.
	nc.jitFrom, nc.jitRunAt = uintptr(r.frameDepth), uintptr(s.regRunAt)
	var loop uintptr
	if run.own == -1 {
		loop = s.jitInLoopBelow(idx)
		nc.jitFrom -= uintptr(idx-run.root) + loop
	}
	if jitInLevelDepth(nc.jitFrom, uintptr(ctx.Level), nc.jitRunAt, loop) != nc.jitDepth {
		s.jitInDepthOff++
	}
	if idx >= len(s.regIns) {
		s.regIns = append(s.regIns, make([]*regState, idx+1-len(s.regIns))...)
	}
	s.regIns[idx] = st
	ctx.Region = uintptr(unsafe.Pointer(nc))
	if !count {
		s.jitCmpGiven++
		return
	}
	s.jitInAttaches++
	if idx >= len(s.jitInLastCode) {
		s.jitInLastCode = append(s.jitInLastCode, make([]uintptr, idx+1-len(s.jitInLastCode))...)
	}
	why = jitInAttachOtherRoot
	if s.jitInLastCode[idx] == uintptr(ctx.Code) {
		why = jitInAttachSameRoot
	}
	if run.own == -1 {
		why++
	}
	s.jitInMissed[why]++
	s.jitInLastCode[idx] = uintptr(ctx.Code)
}

// jitInGoCall is, at a call of Go the level in context ctx, of run idx,
// makes of callee (jitRegGoCallMade), what the call means for jitIn's: a
// level with no native context is given one (jitInAttach), and a call
// jitIn left to Go is counted. Go sees the calls of a callee jitIn makes
// where its own count of its runs says a compile may be due, as it sees an
// interpreted caller's: its returns count them (the feedback dispatcher's
// ret) and leave its next call to Go once they are spent (jitEnters),
// which jitIn does not make; for its native callers, the count ends where
// they call it often enough to compile it for them (jitRegNativeCalleeN).
func (r *Runtime) jitInGoCall(ctx *abi.Context, idx int, run *jitRegRun, callee Value) {
	r.jit.jitInAsked++
	if !r.jitInOn() {
		return
	}
	if r.jitTest.inLevel != nil {
		r.jitInLevelCheck(ctx, run)
	}
	if o := callee.Object(); callee.IsObject() && o.fn() != nil && o.fn().closure != nil {
		if cc := o.fn().closure.closureCode; cc != nil && cc.jitRegRefused {
			// One the JIT never compiles, which Go never learns as its
			// native callers' callee (jitRegTargetFree): nothing to learn.
			cc.jitInKnown = true
		}
	}
	if !r.jitInCallee(callee) {
		return
	}
	if ctx.Region != 0 {
		if nc := (*nativeCtx)(nativePtr(&ctx.Region)); nc.jitCode == uintptr(ctx.Code) && nc.jitLocals == uintptr(ctx.Locals) &&
			nc.jitRunAt == uintptr(r.jit.regRunAt) && nc.jitDepth == uintptr(r.frameDepth) {
			r.jit.jitInFallbacks++
			r.jit.jitInRefused[r.jitInWhyLeft(ctx, nc, callee)]++
			return
		}
	}
	r.jitInGive(ctx, idx, run, true)
}

// jitInGive gives the level in context ctx, of run idx, a native context
// for its calls by the handlers: none where it has one for the level
// already; where its context's is another level's, which ran in the
// context before, that one taken back first (jitInDetach) and a new one
// given (jitInAttach). count says the call is a call of a function's
// (jitInGoCall), whose misses and refusals JITInRefusals counts; a
// comparison's (jitCmpLearn) counts only the contexts it gives
// (JITCompareCounts).
func (r *Runtime) jitInGive(ctx *abi.Context, idx int, run *jitRegRun, count bool) {
	if ctx.Region != 0 {
		nc := (*nativeCtx)(nativePtr(&ctx.Region))
		if nc.jitCode == uintptr(ctx.Code) && nc.jitLocals == uintptr(ctx.Locals) &&
			nc.jitRunAt == uintptr(r.jit.regRunAt) && nc.jitDepth == uintptr(r.frameDepth) {
			return
		}
		// Another level's, which ran in the context before.
		if count {
			why := jitInMissedRun
			switch {
			case nc.jitCode != uintptr(ctx.Code):
				why = jitInMissedCode
			case nc.jitLocals != uintptr(ctx.Locals):
				why = jitInMissedLocals
			case nc.jitDepth != uintptr(r.frameDepth):
				why = jitInMissedDepth
			}
			r.jit.jitInMissed[why]++
		}
		r.jitInDetach(ctx, idx)
	}
	r.jitInAttach(ctx, idx, run, count)
}

// jitInMakeFrames makes, for each level in a region (jitState's jitInL,
// then each native context's jitPrevL) that is a native callee's level of
// its run, the frames below the callee jitIn runs for it: the levels'
// between its run's and its own, and its own -- what a call of Go from the
// level makes (jitRegNestedBegin), at the depths jitIn made the callee's
// frame past -- where Go reads one (frameAt, past the Runtime's jitLazyTop
// jitIn raised): a call of Go the handlers make of their own -- a slow
// path's, a getter's, a host function's -- runs with no region, whose
// frames Go made, between it and the run's. The frames stay where they are
// made, which nothing writes but another such making, until the level's
// call is done; their code stays as the level's calls do, the contexts
// naming them (regInUse), none closed while a level is in a region
// (closeSSA). A level whose call is made from callees its code inlined
// has their frames made past its own too (jitInInlineFrames), the run's
// own level's among them. A level in a region of Go's own (jitInRegion)
// has its frames made by it, and is past the chain, which the region took
// it off.
func (r *Runtime) jitInMakeFrames() {
	s := r.jit
	if s == nil || s.jitInL == 0 {
		return
	}
	saved, top, ctxTop := r.frameDepth, r.stackTop, s.ctxTop
	for at := s.jitInL; at != 0; {
		ctx := (*abi.Context)(nativePtr(&at))
		if ctx.Region == 0 {
			break
		}
		nc := (*nativeCtx)(nativePtr(&ctx.Region))
		at = nc.jitPrevL
		root, idx := int(nc.jitRunAt)-1, int(ctx.Level)
		if root < 0 || root >= len(s.regRuns) || s.regRuns[root].f == nil || ctx.GoState == 0 {
			continue
		}
		gs := (*abi.GoCallState)(nativePtr(&ctx.GoState))
		if idx == root {
			if gs.Inline != 0 {
				// The run's own level, a call from callees its code inlined:
				// their frames past its own (jitIn's jitInline).
				s.regRuns[root].f.pc = gs.PC + 1
				r.jitInInlineFrames(ctx, idx, nc, s.regRuns[root].c)
			}
			continue
		}
		r.frameDepth = int(nc.jitDepth0)
		var n jitNestedCall
		if !r.jitRegNestedBegin(idx, root, &n) {
			continue
		}
		// The level's frame at the call jitIn makes, as a call of Go
		// from it would leave it (abi.GoCallState's PC), at the depth Go
		// made it -- past the levels' below and a built-in loop's frame
		// (jitRegNestedBegin) -- which jitIn made the callee's frame past.
		n.f.pc = gs.PC + 1
		c := n.l.c
		levelDepth := r.frameDepth
		made := []*frame{n.f}
		if n.lazy != 0 {
			lz := &s.lazy[len(s.lazy)-1]
			lz.made = true
			r.frameDepth = lz.depth
			r.jitRegMakeLazy(lz)
			made = append(made, s.regLazyFrames[lz.from:]...)
		}
		if r.frameDepth = levelDepth; levelDepth != int(nc.jitDepth) {
			s.jitInDepthOff++
		}
		// Ended as a call of Go ends them -- the next free context, the
		// depth, the stack's top and the levels' pins put back -- their
		// frames left made, register frames still, whose receivers are
		// their windows' (regFrameThis).
		kinds := make([]uint8, len(made))
		for k, f := range made {
			kinds[k] = f.regKind
		}
		r.jitRegNestedEnd(&n, root)
		for k, f := range made {
			f.regKind = kinds[k]
		}
		if gs.Inline != 0 {
			r.jitInInlineFrames(ctx, idx, nc, c)
		}
	}
	r.frameDepth, r.stackTop, s.ctxTop = saved, top, ctxTop
	// Made, all of them: none past them to make at a read.
	r.jitLazyTop = 0
}

// jitInInlineFrames makes, past the frame of the level in context ctx, of
// context idx, its native context nc, running c, the frames of the callees
// its code inlined that the call jitIn makes is made from (jitIn's
// jitInline), at the depths jitIn left them, left made: the frames
// jitRegCallFrames shows a call of Go from them with.
func (r *Runtime) jitInInlineFrames(ctx *abi.Context, idx int, nc *nativeCtx, c *regCode) {
	r.frameDepth = int(nc.jitDepth)
	r.jitRegCallFrames(idx, c, nil)
	if r.frameDepth != int(nc.jitDepth)+jitInInlineN(ctx) {
		r.jit.jitInDepthOff++
	}
}

// jitInInlineN is how many frames of callees its code inlined the call of
// Go the level in context ctx makes is made from, jitIn made the callee's
// frame past (jitIn's jitInline): none for a call of its own code's.
func jitInInlineN(ctx *abi.Context) int {
	if ctx.GoState == 0 || (*abi.GoCallState)(nativePtr(&ctx.GoState)).Inline == 0 {
		return 0
	}
	ins, _ := jit.CallInlines(ctx)
	return len(ins)
}

// jitInLazyTop is the depth below which jitIn's levels in a region that
// are native callees' levels have frames Go makes when it reads one
// (jitInMakeFrames): the deepest such level's frame's, past one.
func (r *Runtime) jitInLazyTop() int {
	s := r.jit
	top := 0
	for at := s.jitInL; at != 0; {
		ctx := (*abi.Context)(nativePtr(&at))
		if ctx.Region == 0 {
			break
		}
		nc := (*nativeCtx)(nativePtr(&ctx.Region))
		at = nc.jitPrevL
		if n := jitInInlineN(ctx); nc.jitDepth != nc.jitFrom || n != 0 {
			top = max(top, int(nc.jitDepth)+n)
		}
	}
	return top
}

// jitInLearn notes, at a call of Go of callee the code in context ctx made,
// callee's function among those Go has made the call of
// (abi.GoCallState's JITInSeen), so that jitIn makes its calls there
// from now on: a call of a function Go has not made from there is Go's,
// which learns its target (jitRegCallSeen) as a run's first call of Go
// had, a polymorphic site's each target in turn. Without it, a site jitIn
// called for every run learned its first target alone, and the code that
// inlined its function exited at each other (Typescript's walker
// callback in walkListChildren).
func (r *Runtime) jitInLearn(ctx *abi.Context, callee Value) {
	r.jit.jitInAsked++
	st := jitGoCallState(ctx)
	if st == nil || !callee.IsObject() {
		return
	}
	fd := callee.Object().fn()
	if fd == nil || fd.closure == nil || fd.closure.fn == nil {
		return
	}
	at := uintptr(unsafe.Pointer(fd.closure.fn))
	seen := &st.JITInSeen
	for i, x := range seen {
		switch x {
		case at, abi.JITInAny:
			return
		case 0:
			seen[i] = at
			return
		}
	}
	// Past what the site learns (jitCallTargets), a generic call's: every
	// function's calls the handlers'.
	seen[len(seen)-1] = abi.JITInAny
}

var _ [len(abi.GoCallState{}.JITInSeen) - jitCallTargets]struct{}
var _ [jitCallTargets - len(abi.GoCallState{}.JITInSeen)]struct{}

// jitInSeen reports whether Go has made the call of callee's function at
// the call of Go ctx's code makes (jitInLearn).
func jitInSeen(ctx *abi.Context, callee Value) bool {
	st := jitGoCallState(ctx)
	if st == nil {
		return false
	}
	at := uintptr(unsafe.Pointer(callee.Object().fn().closure.fn))
	for _, x := range st.JITInSeen {
		if x == at || x == abi.JITInAny {
			return true
		}
	}
	return false
}

// jitInWhyLeft is why jitIn left to Go the call of callee the level in
// context ctx makes, its native context nc valid for it (jitInGoCall), as
// jitIn checks: one of the jitInBusy..jitInOther reasons.
func (r *Runtime) jitInWhyLeft(ctx *abi.Context, nc *nativeCtx, callee Value) int {
	kind := ctx.GoOp >> abi.GoOpKindShift & 0xff
	argc := int(ctx.GoOp >> abi.GoOpArgcShift & 0xff)
	c := callee.Object().fn().closure.reg
	depth := int(nc.jitDepth)
	switch {
	case nc.depth != 0:
		return jitInBusy
	case argc+2 > abi.MaxGoArgs:
		return jitInOperands
	case kind == abi.GoCallMethod && c.coerceThis && !jitGoArg(ctx, 0).IsObject():
		return jitInReceiver
	case depth >= r.maxFrames:
		return jitInFrames
	case r.interruptCounter <= 1:
		return jitInInterrupt
	case depth-r.frameBase >= len(r.cur):
		return jitInBlock
	case r.stackTop+2+int(c.numRegs) > len(r.stack):
		return jitInRoom
	case !jitInSeen(ctx, callee):
		return jitInLearning
	}
	return jitInOther
}

// jitInStaleFrom marks the native contexts of the levels in the contexts
// from idx on stale, as a run's stretch in context idx ends: its own and
// its native callees', whose levels are done. Each stays its context's,
// for the next level of the same code there, which jitIn rebinds it to
// natively (nativeCtx's jitRebinds), its first call no call of Go; what it
// held of the levels done let go of: the handlers' states (nativeReset),
// the callee's entry, the base state's frame and closure, which a rebinding
// writes anew. A level of other code is given its own by Go
// (jitInGoCall).
func (r *Runtime) jitInStaleFrom(idx int) {
	s := r.jit
	for j := idx; j < len(s.regIns) && j < len(s.ssaCtxs); j++ {
		st := s.regIns[j]
		if st == nil || s.ssaCtxs[j] == nil || s.ssaCtxs[j].Region == 0 {
			continue
		}
		nc := (*nativeCtx)(nativePtr(&s.ssaCtxs[j].Region))
		if nc.jitRunAt == jitInStale {
			// Stale since a stretch before, bound to no level since:
			// nothing to let go of.
			continue
		}
		s.jitIns += nc.jitIns
		s.jitCmps += nc.jitCmps
		s.jitCmpCalls += nc.jitCmpCalls
		nc.jitIns, nc.jitCmps, nc.jitCmpCalls = 0, 0, 0
		nativeReset(nc)
		nc.top, nc.topOK = st, 1
		nc.jitE = regCallCache{}
		nc.jitL, nc.jitRunAt = 0, jitInStale
		st.f, st.cl = nil, nil
	}
}

// jitInDetach takes back the native context jitInAttach gave the level in
// context ctx, of run idx, as the run's stretch ends or its frame is given
// to another function's code (jitRegTailTo): its count of calls the
// runtime's, and what it held let go of, as nativeRun lets go of its own.
func (r *Runtime) jitInDetach(ctx *abi.Context, idx int) {
	s := r.jit
	nc := (*nativeCtx)(nativePtr(&ctx.Region))
	ctx.Region = 0
	s.jitIns += nc.jitIns
	s.jitCmps += nc.jitCmps
	s.jitCmpCalls += nc.jitCmpCalls
	nc.jitIns, nc.jitL, nc.jitFail = 0, 0, 0
	nc.jitCmps, nc.jitCmpCalls = 0, 0
	nc.jitE = regCallCache{}
	st := s.regIns[idx]
	s.regIns[idx] = nil
	r.nativeLeave(st, nc)
}

// jitInRegion goes on where the frames the handlers run for the level in
// context ctx left for Go (abi.ExitNative): nativeDrive runs
// them from there, the frame jitIn made returning to Go (jitOut) rather
// than to the level's code, until it has returned or thrown; then the
// call goes on as Go's call of the callee goes on (jitRegGoCallMade, jit's
// goCall): its result in the call's keep cell, or what it threw the
// handler's of the level's frame (jitRegCaught), or the call's to finish
// at the exit its refusal goes to (regPending); and the level's code
// entered again where the call of Go goes on.
func (r *Runtime) jitInRegion(ctx *abi.Context) error {
	s := r.jit
	nc := (*nativeCtx)(nativePtr(&ctx.Region))
	st := nc.st
	ctx.ExitKind = 0
	s.jitInRegions++
	// The level in a region the one before it (jitIn's kept), as jitBack
	// gives it back.
	s.jitInL = nc.jitPrevL
	// The run the level is of: the one calls of Go were of when it was
	// given its native context (nativeCtx's jitRunAt), which jitIn checked
	// it still is -- not necessarily the stretch whose Go loop the exit
	// came back to: a level the bridge entered from frames the handlers
	// run for a level of that stretch, which Go took over (jitBridgeTake),
	// runs on in that stretch's native code, its native callees with it.
	root, idx := int(nc.jitRunAt)-1, int(ctx.Level)
	run := &s.regRuns[root]
	e := run.e
	var nest jitNestedCall
	if nested := idx != root; nested {
		// A native callee's level of the run: what a call of Go from it
		// makes of the levels below it (jitRegNestedBegin) -- their depths,
		// its frame at its own -- for the callee's frames Go runs, as for
		// the call it made.
		depth := r.frameDepth
		r.frameDepth = int(nc.jitDepth0)
		if !r.jitRegNestedBegin(idx, root, &nest) {
			// Its caller's call or its code not found: the callee's frames
			// run with the levels' room as it was, and the level goes on in
			// the code its context names.
			r.frameDepth = depth
			if e = r.jitRegCodeNamed(ctx); e == nil {
				return jit.ErrClosed
			}
		} else {
			if r.frameDepth != int(nc.jitDepth) {
				// The level's frame made at another depth than jitIn made
				// its callee's frame past (jitInLevelDepth).
				s.jitInDepthOff++
			}
			r.frameDepth = depth
			run = &jitRegRun{f: nest.f, c: nest.l.c, e: nest.l.e, wb: nest.l.wb, own: -1, root: root}
			e = nest.l.e
		}
	} else if nc.jitDepth != nc.jitFrom {
		s.jitInDepthOff++
	}
	if r.jitTest.inLevel != nil {
		r.jitTest.inLevel(ctx, nc, *run)
	}
	// A call made from callees the level's code inlined (jitIn's
	// jitInline): their frames, at the depths jitIn left them past the
	// level's frame, shown while Go runs the callee's frames, as
	// jitRegGoCallInlined shows them for its call -- a stack trace, a
	// frame count, a throw's search; a throw the callee's frames do not
	// catch is the inlined frames' to catch, at the exit the call's
	// refusal goes to, which makes them (regPending's inline).
	var shown []*frame
	// The call's state, which the call of Go's expansion moves to GoLast
	// once the frames are done (jit.ExpandGoCall, below).
	inline := ctx.GoState != 0 && (*abi.GoCallState)(nativePtr(&ctx.GoState)).Inline != 0
	if inline {
		depth := r.frameDepth
		rpc, _ := jit.CallPC(ctx)
		run.f.pc = uint32(rpc) + 1
		c := run.c
		if idx != root && nest.f == nil {
			c = nil
		}
		r.frameDepth = int(nc.jitDepth)
		shown = r.jitRegCallFrames(idx, c, nil)
		if ins, _ := jit.CallInlines(ctx); len(shown) != len(ins) || r.frameDepth != int(nc.jitDepth)+len(ins) {
			s.jitInDepthOff++
		}
		r.frameDepth = depth
	}
	if nc.retDone != 3 {
		// The budget the handlers counted, the runtime's, as nativeDrive
		// takes it after each entry.
		r.backEdges = int(nc.budget)
	}
	// The frame jitIn made, at the base's stack top, returns to Go.
	r.stack[int(nc.baseTop)].num = math.Float64frombits(uint64(nativeJITOut))
	last, shared := s.ssaCtx, s.ssaSharedGen
	r.reuseQuiet++
	v, err := r.nativeDrive(st, nc, true)
	r.reuseQuiet--
	st.err = nil
	// The native comparison's call of an operand's valueOf (jitCompare):
	// the comparison goes on in Go with its answer, on the level's frame,
	// which is the top one still.
	stage := nc.jitCmpStage
	nc.jitCmpStage = 0
	var cmp jitInCompare
	crun := *run
	if stage != 0 {
		if idx != root && nest.f == nil {
			// The level's frame not made (jitRegNestedBegin): the
			// comparison made on none, of the code its context names.
			crun = jitRegRun{c: (*closure)(ctx.Closure).reg, e: e}
		}
		cmp = r.jitInCompared(ctx, crun, idx, int(stage-1), v, err)
	}
	if shown != nil {
		r.frameDepth = int(nc.jitDepth) + len(shown)
		r.jitRegPopShown(shown, len(shown))
	}
	if nest.f != nil {
		r.jitRegNestedEnd(&nest, nest.root)
	}
	// The stack's top the level's again, which a native return leaves
	// where the callee's frames raised it (jitOut), and what jitIn raised
	// put back, as jitBack puts it back.
	r.stackTop = int(nc.baseTop)
	r.frameDepth = int(nc.jitDepth0)
	s.ctxTop = int(nc.jitTop0)
	// The depth below which Go makes the frames below jitIn's callees, as
	// jitIn found it, as jitBack puts it back.
	r.jitLazyTop = int(nc.jitLazy0)
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, run.f)
	}
	live := nc.jitLive != 0
	fail := jit.ExpandGoCall(ctx)
	ctx.GoStatus = 1
	rpc := int(ctx.ExitPC)
	ok := false
	switch {
	case stage != 0:
		ok = r.jitRegCompareDone(ctx, idx, crun, rpc, cmp.w, cmp.a, cmp.b, cmp.res, cmp.err)
	case err != nil && !inline && r.jitRegCaught(ctx, run, idx, rpc, err):
	case err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(run, idx):
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, inline: inline}
	default:
		*(*Value)(unsafe.Pointer(&ctx.Keep[ctx.GoKeep])) = v
		ok = true
	}
	switch {
	case ok:
		ctx.GoStatus = 0
	case ctx.GoStatus == abi.GoCaught && ctx.GoLast != 0:
		// The frame's handler's: on at the call's continuation there.
		gs := (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&ctx.GoLast)))
		ctx.GoSite += uintptr(int64(gs.Catch))
		ctx.GoStatus = 0
	case fail != 0:
		ctx.GoSite += uintptr(int64(fail))
	}
	if live {
		// A call that came by jitInFast goes on at GoSite itself, as
		// GoFast's goes on where jitGoDirect says.
		ctx.GoResume = ctx.GoSite
	}
	return e.code.GoOn(ctx)
}

// jitInCompare is what jitInCompared made of a comparison: its operands,
// its register instruction, its answer or what it threw.
type jitInCompare struct {
	a, b Value
	w    bytecode.RInstr
	res  bool
	err  error
}

// jitInCompared goes on with the comparison the native routine made on
// run's frame (jitCompare), whose call of operand i's valueOf the
// handlers' frames ran to its end in Go (jitInRegion), with what it
// answered, v, or threw, err: the rest of the comparison made on the
// frame, as Go makes one (jitCompareOps), which jitInRegion ends
// (jitRegCompareDone).
func (r *Runtime) jitInCompared(ctx *abi.Context, run jitRegRun, idx, i int, v Value, err error) jitInCompare {
	s := r.jit
	rpc := int(jitGoCallStateOf(ctx).PC)
	x := jitInCompare{w: regAt(run.c.code, rpc), err: err}
	if err != nil {
		return x
	}
	a, b, after := jitCmpApply(jitGoArg(ctx, 0), jitGoArg(ctx, 1), jitCmpResume{set: true, i: i, v: v})
	s.goCalls++
	if run.f != nil {
		run.f.pc = uint32(rpc) + 1
	}
	last, shared := s.ssaCtx, s.ssaSharedGen
	op := jitCompareOp(ir.Operator(jitGoCallStateOf(ctx).Op >> abi.GoOpIndexShift))
	x.a, x.b = a, b
	x.res, x.err = r.jitCompareOps(op, a, b, after)
	s.ssaCtx = last
	if s.ssaSharedGen != shared && run.f != nil {
		r.jitShareContexts(idx, run.f)
	}
	return x
}

// jitGoCallStateOf is the description of the call of Go ctx is making
// (GoState), or, once expanded, made (GoLast).
func jitGoCallStateOf(ctx *abi.Context) *abi.GoCallState {
	if ctx.GoState != 0 {
		return (*abi.GoCallState)(nativePtr(&ctx.GoState))
	}
	return jitGoCallState(ctx)
}

// JITInRefusals is, by reason, how many calls of functions the handlers
// may run the optimizing tier's code left to Go: for want of a native
// context its level could not be given (jitInAttach), by what jitIn found
// where it had one, and the ones jitIn did not reach (jitInMissed).
func (r *Runtime) JITInRefusals() map[string]uint64 {
	m := map[string]uint64{}
	if s := r.jit; s != nil {
		for i, n := range s.jitInRefused {
			if n != 0 {
				m[jitInReasonNames[i]] = n
			}
		}
		for i, n := range s.jitInMissed {
			if n != 0 {
				m[jitInMissedNames[i]] = n
			}
		}
		if s.jitInAsks != 0 {
			m["asked again: caller's frequency not known yet"] = s.jitInAsks
		}
	}
	return m
}

// JITInRebinds is how many times jitIn rebound a native context natively to
// a later run of its level's code (jitRebind), and how many levels' frame
// depths jitInLevelDepth gave otherwise than Go made them (none).
func (r *Runtime) JITInRebinds() (rebinds, depthOff uint64) {
	s := r.jit
	if s == nil {
		return 0, 0
	}
	return s.jitInRebinds, s.jitInDepthOff
}

// JITInCounts is how many calls of callees with no optimized code the
// optimizing tier's code made by the handlers (jitIn), how many it made
// by Go where a level could have (its native context's calls jitIn did not
// make), how many runs were given a native context for them, and how many
// times Go ran the callees' frames where they left native code.
func (r *Runtime) JITInCounts() (ins, fallbacks, attaches, regions uint64) {
	s := r.jit
	if s == nil {
		return 0, 0, 0, 0
	}
	ins = s.jitIns
	for i, st := range s.regIns {
		if st != nil && i < len(s.ssaCtxs) && s.ssaCtxs[i].Region != 0 {
			ins += st.native.jitIns
		}
	}
	return ins, s.jitInFallbacks, s.jitInAttaches, s.jitInRegions
}
