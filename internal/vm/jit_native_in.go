//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// The optimizing tier's calls of callees with no optimized code, by the
// register interpreter's handlers: the bridge's other way. Every level
// that runs natively runs in a native loop (nativeLevelGoOn,
// jitRegRunLoop), and the innermost run's loop's native context is the
// one its levels' callees run on (jitState's inNC, which every context
// names through its Region). A call of Go such a level makes of a
// callee -- the run's own level's, or a native callee's below it -- goes
// to the handlers' jitIn (abi.Encoding's JITIn), which makes the callee's
// frame past the level's frame -- the loop's top frame, past the frames
// Go makes when it reads one of a native callee's level -- as a call
// handler makes it (enter, as jitIn's copy), its record's continuation
// jitBack, and runs it by the handlers, natively, the call's state kept
// in the level's context (abi.Context's In words); the callee's return
// comes back to the level's code at jitBack, which writes the call's
// result where Go's would be, puts back what jitIn raised and goes on
// where the call of Go goes on, with no call of Go. jitIn goes on to the
// call of Go where it may not: a callee the JIT takes, a call it does not
// make (a construction, a wide one, one from an inlined callee it cannot
// name), no room or frame, an interrupt due, a level the bridge entered
// that Go has not taken over, a run no native loop runs.
//
// Where the callee's frames leave for Go -- an instruction a handler
// leaves, a frame's end, a throw, a level the bridge entered leaving --
// the exit is the loop's, as any of its frames' is: the callee's frames
// are frames of the loop. A frame Go ends whose continuation is jitBack
// (nativeEndFrame) ends the call as Go's call of the callee ends
// (jitInEnd): the result the call's, a throw the level's handler's or the
// call's to finish at an exit, and the level's code entered again by the
// loop where the call of Go goes on.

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
func (r *Runtime) jitInClosure(callee Value) bool {
	if !callee.IsObject() {
		return false
	}
	fd := r.objFn(callee.Object())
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
	fd := r.objFn(callee.Object())
	if fd == nil || fd.bound || fd.extra != nil || fd.closure == nil {
		return false
	}
	cl := fd.closure
	cc := cl.closureCode
	return cl.realm == r.Realm && cc.reg != nil && cc.reg.jitIn && !cc.jitEnters && cc.regTyped == nil && cc.asmTried && cc.jitInKnown
}

// The reasons a level's call of a function the handlers may run is left
// to Go, which JITInRefusals counts by name: where jitIn may not make it
// on the level, and, where it may, by what jitIn found (jitInFallbacks).
const (
	// jitInNoLoop: no native loop runs the run (jitState's inNC 0): Go's
	// loop runs it -- the Go table's, typed code, a level Go unwound -- or
	// its code is not the frame's own (a frame given away).
	jitInNoLoop = iota
	// jitInBridged: the level is a native callee of a level the bridge
	// entered from the handlers which Go has not taken over
	// (jitBridgeTake); the bridge's level itself calls on the native
	// context that entered it (jitLevel).
	jitInBridged
	// jitInNested: a native callee's level whose context is not a native
	// call's, or below the run's.
	jitInNested
	// jitInTyped: a native callee's level runs typed code.
	jitInTyped
	// jitInFramed: the loop's top frame's Go frame not made.
	jitInFramed
	// jitInGens: a native callee's level among whose levels from the
	// run's callee's on is a generator's resumption (jitRegGensIn), whose
	// frames a call of Go makes at once (jitRegGoCallLevels).
	jitInGens
	// The calls jitIn left to Go of a level it may make them on
	// (jitInFallbacks), by what jitIn found: jitInOperands, more operands
	// than a window jitIn writes; jitInReceiver, a method's call of a
	// function that coerces its this on a primitive; jitInFrames, the
	// frame limit; jitInInterrupt, an interrupt due; jitInBlock, a frame
	// past the frames' block at hand; jitInRoom, no room on the stack;
	// jitInLearning, a function Go has not made the call of there
	// (jitInLearn); jitInOther, none of those.
	jitInOperands
	jitInReceiver
	jitInFrames
	jitInInterrupt
	jitInBlock
	jitInRoom
	jitInLearning
	jitInKeptArgs
	jitInOther
	jitInReasons
)

// The calls of Go of a function the handlers may run that jitIn did not
// reach (jitState's jitInMissed): one from an inlined callee's frame,
// which jitIn leaves to Go (jitRegGoCallInlined).
const (
	jitInMissedInlined = iota
	jitInMissedReasons
)

// jitInMissedNames are JITInRefusals' names of jitInMissed's reasons.
var jitInMissedNames = [jitInMissedReasons]string{"missed: inlined frame"}

// jitInReasonNames are JITInRefusals' names of the reasons.
var jitInReasonNames = [jitInReasons]string{"no loop", "bridged", "nested", "typed", "frame not made", "generators",
	"left: operands", "left: receiver", "left: frames", "left: interrupt", "left: frame block", "left: room", "left: learning", "left: kept arguments", "left: other"}

// jitInLoopBelow is 1 where the native callee's level in context idx is
// called by a built-in's loop, whose frame Go puts below the level's
// (jitRegNestedBegin): the context below it its caller's, and in such a
// loop (its Loop, which native code sets only at such a loop's call);
// else 0.
func (s *jitState) jitInLoopBelow(idx int) uintptr {
	if ci := s.callerCtxOf(idx); ci == idx-1 && s.rt.jitHeaderWord(s.ssaCtxs[ci], abi.LevelLoop) != 0 {
		return 1
	}
	return 0
}

// jitInRegion is what every context's Region is where the runtime's runs
// may call by the handlers (jitInOn): the runtime's JIT state, whose
// words jitIn reads -- the loop's native context (inNC), where it goes
// where it does not make the call -- or 0.
func (r *Runtime) jitInRegion() uintptr {
	if !r.jitInOn() {
		return 0
	}
	s := r.jit
	if s.inFail == 0 {
		s.inFail, s.inGoFast = uintptr(jit.CallGo()), jitCallStubAddr()
		s.inCmpAt, s.inCmpGo = nativeJITCompare, jitCompareRestStubAddr()
	}
	return uintptr(unsafe.Pointer(s))
}

// jitInGoCall is, at a call of Go the level in context ctx, of run idx,
// makes of callee (jitRegGoCallMade), what the call means for jitIn's:
// why jitIn left it to Go, counted. Go sees the calls of a callee jitIn
// makes where its own count of its runs says a compile may be due, as it
// sees an interpreted caller's: its returns count them (the feedback
// dispatcher's ret) and leave its next call to Go once they are spent
// (jitEnters), which jitIn does not make; for its native callers, the
// count ends where they call it often enough to compile it for them
// (jitRegNativeCalleeN).
func (r *Runtime) jitInGoCall(ctx *abi.Context, idx int, run *jitRegRun, callee Value) {
	r.jit.jitInAsked++
	if !r.jitInOn() {
		return
	}
	known := r.jitInCallee(callee)
	if o := callee.Object(); callee.IsObject() {
		if fd := r.objFn(o); fd != nil && fd.closure != nil {
			if cc := fd.closure.closureCode; cc != nil && cc.jitRegRefused {
				// One the JIT never compiles, which Go never learns as its
				// native callers' callee (jitRegTargetFree): nothing to learn.
				cc.jitInKnown = true
			}
		}
	}
	if !known {
		return
	}
	s := r.jit
	taken := s.takenFor == uintptr(unsafe.Pointer(ctx))
	s.takenFor = 0
	if taken {
		// A level the bridge entered, or a native callee's of one, which
		// this call of Go took over first: jitIn's refusal.
		s.jitInRefused[jitInBridged]++
		return
	}
	if why := r.jitInWhyNot(ctx, idx); why >= 0 {
		s.jitInRefused[why]++
		return
	}
	s.jitInFallbacks++
	s.jitInRefused[r.jitInWhyLeft(ctx, idx, callee)]++
}

// jitInWhyNot is why jitIn may not make a call of Go the level in context
// ctx, of context idx, makes, as jitIn checks it before the call -- one of
// the jitInNoLoop..jitInGens reasons -- or -1 where it may.
func (r *Runtime) jitInWhyNot(ctx *abi.Context, idx int) int {
	s := r.jit
	switch {
	case s.jitBridgedCtx(ctx) != nil:
		// A level the bridge entered: its frame its native context's top.
		if nc := s.jitBridgedCtx(ctx); nc.framed < nc.depth-1 {
			return jitInFramed
		}
		return -1
	case s.inNC == 0:
		return jitInNoLoop
	case s.bridged != 0:
		return jitInBridged
	}
	root := s.regRunAt - 1
	if idx != root {
		cl := r.jitCtxClosure(ctx)
		switch {
		case idx < root || jitLevelOf(ctx).Live() != abi.LiveCall:
			return jitInNested
		case r.jitRegGensIn(root, idx, r.jitHeaderWord(ctx, abi.LevelDepth)):
			return jitInGens
		case cl == nil || cl.closureCode.reg == nil || cl.closureCode.reg.typed:
			return jitInTyped
		}
	}
	if nc := (*nativeCtx)(nativePtr(&s.inNC)); nc.framed != nc.depth {
		return jitInFramed
	}
	return -1
}

// jitInMakeFrames makes, for each level whose callee jitIn runs
// (jitState's jitInL, then each one's In words' InPrevL) that is a native callee's level of
// its run, the frames below the callee jitIn runs for it: the levels'
// between its run's and its own, and its own -- what a call of Go from the
// level makes (jitRegNestedBegin), at the depths jitIn made the callee's
// frame past -- where Go reads one (frameAt, past the Runtime's jitLazyTop
// jitIn raised): a call of Go the handlers make of their own -- a slow
// path's, a getter's, a host function's, an exit's instruction -- runs
// past them. The frames stay where they are
// made, which nothing writes but another such making, until the level's
// call is done; their code stays as the level's calls do, the contexts
// naming them (regInUse). A level whose call is made from callees its code inlined
// has their frames made past its own too (jitInInlineFrames), the run's
// own level's among them.
func (r *Runtime) jitInMakeFrames() {
	s := r.jit
	if s == nil || s.jitInL == 0 {
		return
	}
	if jitBridgeStackCheck != nil {
		jitBridgeStackCheck(r, false)
	}
	saved, top, ctxTop := r.frameDepth, r.stackTop, s.ctxTop
	for at := s.jitInL; at != 0; {
		ctx := s.jitInCtx(at)
		at = ctx.Ins().InPrevL
		root, idx := int(ctx.Ins().InRunAt)-1, int(jitLevelOf(ctx).Index())
		if s.jitBridgedCtx(ctx) != nil {
			// A level the bridge entered, whose frame is its native
			// context's top frame: its Go frame made where Go has not made
			// it (jitLevel's InFramed), as Go makes a call's from its
			// record (nativeMakeCall), at the call jitIn makes, and the
			// frames of the callees its code inlined that the call is made
			// from past it.
			if ctx.GoState == 0 {
				continue
			}
			gs := (*abi.GoCallState)(nativePtr(&ctx.GoState))
			cl := r.jitCtxClosure(ctx)
			u := uint(ctx.Ins().InDepth - 1)
			f := &r.frames[u/frameBlockSize][u%frameBlockSize]
			if ctx.Ins().InFramed != 0 {
				r.nativeMakeCall(f, cl, int((uintptr(jitLevelOf(ctx).Locals())-uintptr(unsafe.Pointer(&r.stack[0])))/unsafe.Sizeof(Value(0))))
			}
			if jitFrameArgsCheck != nil {
				if own, ok := r.jitBridgeOwn(ctx); ok {
					jitFrameArgsCheck(r, f, ctx, own, int(jitLevelOf(ctx).Base()), "made for a call the handlers run")
				}
			}
			f.pc = gs.PC + 1
			if gs.Inline != 0 {
				r.jitInInlineFrames(ctx, int(ctx.Ins().InDepth), idx, cl.reg)
			}
			continue
		}
		if root < 0 || root >= len(s.regRuns) || s.regRuns[root].f == nil || ctx.GoState == 0 {
			continue
		}
		gs := (*abi.GoCallState)(nativePtr(&ctx.GoState))
		if !r.jitInCalleeLevel(ctx, root) {
			if gs.Inline != 0 {
				// The run's own level, a call from callees its code inlined:
				// their frames past its own (jitIn's jitInline).
				s.regRuns[root].f.pc = gs.PC + 1
				r.jitInInlineFrames(ctx, int(ctx.Ins().InDepth), idx, s.regRuns[root].c)
			}
			continue
		}
		// A native callee's level of the run, on top while its call is
		// under way: Go's view of it (jitLevelViews), the run's context as
		// native code left it put back once its frames are made -- the
		// level goes on from the call natively, which reads its words
		// there.
		runSaved, keptSaved := *ctx, ctx.Ins().Kept
		lv := s.ssaCtxs[r.jitLevelViews(root)]
		idx = int(jitLevelOf(lv).Index())
		r.frameDepth = int(ctx.Ins().InDepth0)
		var n jitNestedCall
		if idx == root || !r.jitRegNestedBegin(idx, root, &n) {
			r.jitViewsGone(ctx)
			*ctx = runSaved
			ctx.Ins().Kept = keptSaved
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
		if r.frameDepth = levelDepth; levelDepth != int(ctx.Ins().InDepth) {
			s.jitInDepthOff++
		}
		// Ended as a call of Go ends them -- the next free context, the
		// depth and the stack's top put back, their levels' counts
		// lowered -- without pinning the outer run's levels on goPinned
		// (an inner run may already have pins past it, which its
		// unpinning would clear, leaving this run's pinnedAt past
		// goPinned's end). Their frames are left made, register frames
		// still, whose receivers are their windows' (regFrameThis).
		kinds := make([]uint8, len(made))
		for k, f := range made {
			kinds[k] = f.regKind
		}
		r.jitRegNestedEndPin(&n, root, false)
		s.jitInMadeLevels++
		for k, f := range made {
			f.regKind = kinds[k]
		}
		if gs.Inline != 0 {
			r.jitInInlineFrames(lv, int(ctx.Ins().InDepth), idx, c)
		}
		r.jitViewsGone(ctx)
		*ctx = runSaved
		ctx.Ins().Kept = keptSaved
	}
	r.frameDepth, r.stackTop, s.ctxTop = saved, top, ctxTop
	// Made, all of them: none past them to make at a read.
	r.jitLazyTop = 0
}

// jitLevelsRecord reports whether ret, a frame record's continuation, is
// one a level of optimized code's call goes on at (jitBack, linkBack): the
// record's closure and window are the level's run's, its call the start of
// that frame's code (nativegen's record).
func jitLevelsRecord(ret uintptr) bool {
	return ret == nativeJITBack || ret == nativeJITLinkBack
}

// jitInCalleeLevel reports whether the level jitIn made a call for in
// the context ctx of run root, a run of Go's (not the bridge's), is a
// native callee's level of the run, on top while the call is under way,
// rather than the run's own: its window, which its call of Go's routine
// wrote (mir's frameOut), not the run's.
func (r *Runtime) jitInCalleeLevel(ctx *abi.Context, root int) bool {
	if r.jit.jitBridgedCtx(ctx) != nil {
		return false
	}
	if s := r.jit; root >= 0 && root < len(s.regRuns) && s.regRuns[root].win != 0 {
		return uintptr(jitLevelOf(ctx).Locals()) != s.regRuns[root].win
	}
	w, ok := r.jitRunWindow(root)
	return ok && uintptr(jitLevelOf(ctx).Locals()) != w
}

// jitInInlineFrames makes, past the frame of the level in context ctx, of
// context idx, running c, the frames of the callees
// its code inlined that the call jitIn makes is made from (jitIn's
// jitInline), from depth on, the depth jitIn made its callee's frame at
// (the run context's InDepth, its In words jitIn's transit words), left
// made: the frames jitRegCallFrames shows a call of Go from them with.
// ctx may be Go's view of a native callee's level, whose In words are its
// own context's, left by whatever jitIn last ran there: the frames laid
// at that depth went over the live frames of the calls above.
func (r *Runtime) jitInInlineFrames(ctx *abi.Context, depth, idx int, c *regCode) {
	r.frameDepth = depth
	r.jitRegCallFrames(idx, c, nil)
	if r.frameDepth != depth+jitInInlineN(ctx) {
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

// jitInCtx is the context of the level whose callee jitIn runs whose In
// words are at in, an entry of jitState's jitInL chain: the context of
// the slot whose In words they are (inBlocks, a chunk for each chunk of
// ssaCtxs).
func (s *jitState) jitInCtx(in uintptr) *abi.Context {
	at := 0
	for _, b := range s.inBlocks {
		if from := uintptr(unsafe.Pointer(&b[0])); in >= from && in < from+uintptr(len(b))*unsafe.Sizeof(b[0]) {
			return s.ssaCtxs[at+int((in-from)/unsafe.Sizeof(b[0]))]
		}
		at += len(b)
	}
	panic("vm: jitIn's chain names In words of no context")
}

// jitInLazyTop is the depth below which the levels whose callees jitIn
// runs that are native callees' levels have frames Go makes when it reads one
// (jitInMakeFrames): the deepest such level's frame's, past one. So has a
// level the bridge entered whose Go frame is not made (InFramed), at the
// depth Go found it at: what jitIn raises the Runtime's jitLazyTop for
// (nativegen's jitSetUp), the test the same here.
func (r *Runtime) jitInLazyTop() int {
	s := r.jit
	top := 0
	for at := s.jitInL; at != 0; {
		ctx := s.jitInCtx(at)
		at = ctx.Ins().InPrevL
		if n := jitInInlineN(ctx); ctx.Ins().InDepth != ctx.Ins().InDepth0 || ctx.Ins().InFramed != 0 || n != 0 {
			top = max(top, int(ctx.Ins().InDepth)+n)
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
	if st == nil || st.JITInSeen == nil || !callee.IsObject() {
		return
	}
	fd := r.objFn(callee.Object())
	if fd == nil || fd.closure == nil || fd.closure.fn == nil {
		return
	}
	at := uintptr(unsafe.Pointer(fd.closure.fn))
	seen := st.JITInSeen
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

var _ [len(abi.JITInSeen{}) - jitCallTargets]struct{}
var _ [jitCallTargets - len(abi.JITInSeen{})]struct{}

// jitInSeen reports whether Go has made the call of callee's function at
// the call of Go ctx's code makes (jitInLearn).
func (r *Runtime) jitInSeen(ctx *abi.Context, callee Value) bool {
	st := jitGoCallState(ctx)
	if st == nil || st.JITInSeen == nil {
		return false
	}
	at := uintptr(unsafe.Pointer(r.objFn(callee.Object()).closure.fn))
	for _, x := range st.JITInSeen {
		if x == at || x == abi.JITInAny {
			return true
		}
	}
	return false
}

// jitInWhyLeft is why jitIn left to Go the call of callee the level in
// context ctx, of context idx, makes, where it may make it (jitInGoCall),
// as jitIn checks: one of the jitInOperands..jitInOther reasons.
func (r *Runtime) jitInWhyLeft(ctx *abi.Context, idx int, callee Value) int {
	kind := ctx.GoOp >> abi.GoOpKindShift & 0xff
	argc := int(ctx.GoOp >> abi.GoOpArgcShift & 0xff)
	c := r.objFn(callee.Object()).closure.reg
	s := r.jit
	root := s.regRunAt - 1
	depth := r.frameDepth
	if r.jit.jitBridgedCtx(ctx) == nil && idx > root && root >= 0 {
		// jitRegNestedBegin has already raised r.frameDepth to this level's
		// depth (its depth word's, abi.LevelDepth).
		depth = r.frameDepth
	}
	if st := jitGoCallStateOf(ctx); st != nil && st.Inline != 0 {
		ins, _ := jit.CallInlines(ctx)
		depth += len(ins)
	}
	switch {
	case argc+2 > abi.MaxGoArgs:
		return jitInOperands
	case kind == abi.GoCallMethod && c.coerceThis && !jitGoArg(ctx, 0).IsObject():
		return jitInReceiver
	case depth >= r.maxFrames:
		return jitInFrames
	case r.interruptCounter <= 1:
		return jitInInterrupt
	case depth/frameBlockSize >= len(r.frames):
		return jitInBlock
	case !r.stackRoom(r.stackTop + 2 + int(c.numRegs)):
		return jitInRoom
	case !r.jitInSeen(ctx, callee):
		return jitInLearning
	case r.nodeQuirks && argc > int(c.keep):
		return jitInKeptArgs
	}
	return jitInOther
}

// jitInEnd ends, as nativeEndFrame ends a frame, s, the frame nf, of kind
// kind, that jitIn made for the level in native context n's jitL, Go
// having ended it -- returned v, or thrown s's error; a frame given to a
// callee in place run again, a call in tail position made, as regMissEnd
// and regCallWEnd make them -- popped, the stack's top saved: what jitIn
// raised put back as jitBack puts it back, the level's frame the context's
// top frame again, and the call gone on with as Go's call of the callee
// goes on (jitRegGoCallMade, jit's goCall): its result in the call's keep
// cell, or what it threw the handler's of the level's frame
// (jitRegCaught), or the call's to finish at the exit its refusal goes to
// (regPending); and the level's code entered again by the loop where the
// call of Go goes on (jitLevelEnter). It reports what nativeEnd does. The
// stack's top the frame's pop gives (its fifth argument) is not the one
// it goes on from: jitInEnd takes the level's (InBaseTop).
func (r *Runtime) jitInEnd(s *regState, n *nativeCtx, nf *frame, kind uint8, _ int, v Value) (Value, bool) {
	ctx := (*abi.Context)(nativePtr(&n.jitL))
	if ctx.Ins().InLinkRet != 0 {
		// A native call's, linkIn's (its record's continuation linkBack).
		return r.jitLinkInEnd(s, n, nf, kind, v)
	}
	// The frame's pop gave the stack's top of the frame its record names,
	// the native loop's, which lies below the calling level's scratch
	// slots and homes and below its native callees' windows. The level's
	// own top, where the callee's frame began, is put back first: a frame
	// run again, or a call in tail position the callee ended in, is made
	// past it, not over the level's live registers.
	baseTop := int(ctx.Ins().InBaseTop)
	r.stackTop = baseTop
	err := s.err // gcroot: a sentinel where anything is run for it
	s.err = nil
	if err != nil {
		if err == errRegRestart || err == errTailCall {
			if err == errRegRestart && kind == regFrameEnter {
				u := uint(r.frameDepth)
				nf = &r.frames[u/frameBlockSize][u%frameBlockSize]
			}
			v, err = r.jitGoesOn(n, nf, kind, baseTop, v, err)
		}
		if err != nil {
			v = Undefined
		}
	}
	js := r.jit
	js.jitInEnds++
	// Put back what jitIn raised, as jitBack puts it back: the level's
	// words its In words kept (abi.Context's LevelBack), the stack's top
	// the level's, the frame depth, the next free context, the depth
	// below which Go makes frames, the levels whose callees jitIn runs,
	// the native context's level of its loop and its own of the calls.
	ctx.LevelBack()
	if len(js.inLeft) != 0 {
		r.jitInUnleave(ctx)
	}
	ctx.ExitKind = 0
	r.stackTop = baseTop
	r.frameDepth = int(ctx.Ins().InDepth0)
	js.ctxTop = int(ctx.Ins().InTop0)
	r.jitLazyTop = int(ctx.Ins().InLazy0)
	js.jitInL = ctx.Ins().InPrevL
	n.jitL = ctx.Ins().InPrevNL
	n.retDone, n.jitCtx = 3, ctx.Ins().InJitCtx
	r.reuseQuiet--
	// The level's frame -- the run's for a native callee's level -- the
	// context's top frame, the record's caller, at the frame depth jitIn
	// found: the pop read the frame below the callee's, which for a
	// native callee's level, or a call from callees the level's code
	// inlined, is not it.
	n.nf = uintptr(unsafe.Pointer(r.frameAt(r.frameDepth - 1)))
	n.topOK = 0
	if ctx.Ins().InFramed != 0 {
		// The level's frame, one the bridge entered, counted made while
		// the call was under way (jitLevel): made where Go needs it.
		n.framed = n.depth - 1
	}
	root, idx := int(ctx.Ins().InRunAt)-1, int(jitLevelOf(ctx).Index())
	if js.jitBridgedCtx(ctx) != nil {
		// A level the bridge entered: a run of Go's from here, as at its
		// first call of Go, which Go goes on with (its run's root).
		js.bridgeTakes[0]++
		r.jitBridgeTake(idx, n)
	}
	// The context Go reads the call from, lc: the run's, where the level
	// is the run's own; a native callee's level's view (jitLevelViews),
	// whose words go back into the run's context before the level goes on
	// (jitViewBack), the context its code runs in.
	lv := ctx
	if r.jitInCalleeLevel(ctx, root) {
		lv = js.ssaCtxs[r.jitLevelViews(root)]
		idx = int(jitLevelOf(lv).Index())
	}
	run := &js.regRuns[root]
	e := run.e
	// Only a native callee needs the nested call record. Leave its
	// clearing to that path when the run resumes in its own frame.
	var nest *jitNestedCall
	if idx != root {
		nest = &jitNestedCall{}
		// A native callee's level of the run: what a call of Go from it
		// makes of the levels below it (jitRegNestedBegin) -- their depths,
		// its frame at its own -- for the call's end, as for the call it
		// made.
		if !r.jitRegNestedBegin(idx, root, nest) {
			// Its caller's call or its code not found: the level goes on in
			// the code its context names.
			if e = r.jitRegCodeNamed(lv); e == nil {
				jitViewBack(lv)
				return r.jitInEndClosed(n)
			}
		} else {
			if r.frameDepth != int(ctx.Ins().InDepth) {
				// The level's frame made at another depth than jitIn made
				// its callee's frame past (its depth word's).
				js.jitInDepthOff++
			}
			run = &jitRegRun{f: nest.f, c: nest.l.c, e: nest.l.e, wb: nest.l.wb, own: -1, root: root}
			e = nest.l.e
		}
	} else if ctx.Ins().InDepth != ctx.Ins().InDepth0 {
		js.jitInDepthOff++
	}
	// A call made from callees the level's code inlined (jitIn's
	// jitInline): a throw the callee's frames do not catch is the inlined
	// frames' to catch, at the exit the call's refusal goes to, which makes
	// them (regPending's inline).
	inline := lv.GoState != 0 && (*abi.GoCallState)(nativePtr(&lv.GoState)).Inline != 0
	// The native comparison's or operator's call of an operand's valueOf
	// (jitCompare): it goes on in Go with its answer, on the level's frame.
	// Most calls are none, and such an end asks this and no more: what one
	// needs stands in jitInStagedMade and jitInStagedDone.
	staged := ctx.Ins().InCmpStage != 0
	if staged {
		r.jitInStagedMade(ctx, lv, run, nest, e, idx, inline, v, err)
	}
	if nest != nil && nest.f != nil {
		r.jitRegNestedEnd(nest, nest.root)
	}
	r.frameDepth = int(ctx.Ins().InDepth0)
	if uint64(ctx.Ins().InShared) != js.ssaSharedGen {
		r.jitShareContexts(root, run.f)
	}
	live := ctx.Ins().InLive != 0
	lv.ExitKind = 0
	// The callee has returned or thrown. Only the continuation needs
	// the call description, and none of it reads the arguments.
	var fail int32
	if st := jit.ResumeGoCall(lv); st != nil {
		fail = st.Fail
	}
	lv.GoStatus = 1
	rpc := int(lv.ExitPC)
	ok := false
	switch {
	case staged:
		ok = r.jitInStagedDone(lv, idx, rpc, inline)
	case err != nil && !inline && r.jitRegCaught(lv, run, idx, rpc, err):
	case err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(run, idx):
		js.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, inline: inline, step: true, due: r.jitLeftForDue(run, err)}
	default:
		*jitGoKept(lv) = v
		ok = true
	}
	switch {
	case ok:
		lv.GoStatus, lv.GoLast = 0, 0
	case lv.GoStatus == abi.GoCaught && lv.GoLast != 0:
		// The frame's handler's: on at the call's continuation there.
		gs := (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&lv.GoLast)))
		lv.GoSite += uintptr(int64(gs.Catch))
		lv.GoStatus, lv.GoLast = 0, 0
	case fail != 0:
		lv.GoSite += uintptr(int64(fail))
	}
	if live {
		// A call that came by jitInFast goes on at GoSite itself, as
		// GoFast's goes on where jitGoDirect says.
		lv.GoResume = lv.GoSite
	}
	if e.code == nil || !e.code.Contains(lv.GoResume) {
		jitViewBack(lv)
		return r.jitInEndClosed(n)
	}
	// The level's code entered again by the loop where the call goes on,
	// its context in the code's context register -- the run's, where a
	// native callee's level's words go back from its view (jitViewBack):
	// the loop's level's context (jitCtx), the run's or the bridge's,
	// holds where.
	lc := (*abi.Context)(nativePtr(&n.jitCtx))
	if jitLevelOf(lv).Code()&abi.CodeKept != 0 || lv.In != 0 && lv.Ins().Kept.Valid != 0 {
		jitHeaderBack(lv, e.code.Frame())
	}
	resume := lv.GoResume
	if lv.ViewOf != 0 {
		jitViewBack(lv)
	}
	lc.LevelAt, lc.Ins().LevelArg = resume, uintptr(unsafe.Pointer(ctx))
	n.enterAt = jitLevelEnterAddr()
	return Undefined, false
}

// jitInStaged is what jitInStagedMade made of a comparison or an operator
// an operand's method was called for, until jitInStagedDone ends it: what
// was made of it, on what run, or, left set, what the call's exit finishes
// it with where the level has no frame for the rest of it to run on. No
// script runs between the two.
type jitInStaged struct {
	made jitInlineOperated
	run  jitRegRun
	left jitGoPending
}

// jitInStagedMade goes on with the native comparison or operator (jitCompare)
// of the level at idx, whose call of an operand's method jitInEnd ends with v
// or err: on the level's frame, or, where it has none, at the call's exit.
// It keeps the answer for jitInStagedDone (jitState's inStaged), since the
// frames made for the call end in between.
func (r *Runtime) jitInStagedMade(ctx, lv *abi.Context, run *jitRegRun, nest *jitNestedCall, e *jitRegEntry, idx int, inline bool, v Value, err error) {
	p := jitCmpStaged(ctx, v)
	x := &r.jit.inStaged // gcroot: nothing it holds is there before the operator is made
	if err == nil && !r.jitInFramed(lv, nest == nil || nest.f != nil, inline) {
		x.left = r.jitCompareLeft(lv, jitGoCallStateOf(lv), p)
		return
	}
	// The run kept across the comparison, which can call script.
	x.left.set = false
	saved := *run
	if nest != nil && nest.f == nil {
		// The level's frame not made (jitRegNestedBegin), of the code its
		// context names: an operand's method threw, and nothing more runs.
		saved = jitRegRun{c: r.jitCtxClosure(lv).reg, e: e}
	}
	if inline {
		x.made = r.jitOperateInlined(lv, idx, saved, p, err)
	} else {
		x.made.jitInCompare = r.jitInCompared(lv, &saved, idx, p, err)
	}
	x.run = saved
}

// jitInStagedDone ends the call of the level at idx, at register pc rpc, that
// jitInStagedMade went on with, and reports whether the level goes on past it
// with its answer.
func (r *Runtime) jitInStagedDone(lv *abi.Context, idx, rpc int, inline bool) bool {
	x := &r.jit.inStaged
	if x.left.set {
		r.jit.regPending, x.left = x.left, jitGoPending{}
		return false
	}
	made, ok := &x.made, false
	switch {
	case inline:
		ok = r.jitInlineOperatedDone(lv, idx, &x.run, *made)
	case made.operate:
		ok = r.jitRegOperatorDone(lv, idx, x.run, rpc, made.w, made.v, made.err)
	default:
		ok = r.jitRegCompareDone(lv, idx, x.run, rpc, made.w, made.a, made.b, made.res, made.err)
	}
	x.made, x.run = jitInlineOperated{}, jitRegRun{}
	return ok
}

// jitInFramed reports whether Go has the frame a comparison or an operator
// of lv's level is gone on with on (jitInEnd): the level's own, framed, and,
// for a call from a callee its code inlined, that callee's, which the
// call's state names.
func (r *Runtime) jitInFramed(lv *abi.Context, framed, inline bool) bool {
	if jitNoFrameTest != nil && jitNoFrameTest(r) {
		return false
	}
	return framed && (!inline || jitStateInlined(lv, jitGoCallStateOf(lv)))
}

// jitGoesOn makes what frame f, which native context n's loop has ended with
// v or err, left to be run in its place: f's own frame again, where a call
// in tail position gave it to another function (errRegRestart), of kind kind
// and popped, the stack's top saved then -- or of kind 0, a frame of the
// loop's still open, whose own such call its caller makes once it has popped
// it -- and the call in tail position the frame ended in (errTailCall). It
// is the one way an end of a loop's frame outside nativeEndFrame, which pops
// the frame first, runs either.
//
// The loop names no frame meanwhile (nativeCtx's nf 0): what its context
// keeps of its top frame is the giver's, or the function's that made the
// call, and the frame, given on as often as its functions call in tail
// position, is another's. Its caller makes the loop's top frame again, and
// its state with it, as it goes on.
func (r *Runtime) jitGoesOn(n *nativeCtx, f *frame, kind uint8, saved int, v Value, err error) (Value, error) {
	if err != errRegRestart && err != errTailCall {
		return v, err
	}
	n.nf, n.topOK = 0, 0
	if kind != 0 {
		r.jit.jitInEndRuns++
	}
	if err == errRegRestart {
		if kind == 0 {
			r.jit.levelGivenRuns++
			return r.regRestartRun(f)
		}
		v, err = r.regRerun(f, kind, saved)
	}
	if err == errTailCall {
		if kind == 0 {
			r.jit.levelTailCalls++
		}
		v, err = r.regTailRest()
	}
	return v, err
}

// jitLinkInEnd ends, as jitInEnd ends the frame of a call jitIn made, nf,
// the frame linkIn made for a native call of the level in native context
// n's jitL -- of kind kind, popped, Go having ended it: returned v, or
// thrown s's error -- and the call goes on as the callee's native return
// would have it go on (linkBack): what linkIn raised put back, the level's
// frame the context's top frame again, and the level's code entered again
// by the loop at the call's continuation (InLinkRet) through its resume
// routine (mir's resumeCall), the answer in the context's RetValue, the
// stack's top the callee's window's start (ResumeBase), as Go goes on in a
// caller's code after a native callee it finished (jitUnwindRoot). A throw,
// a run stopped, or code made invalid since sends the level to the call's
// lazy prefix instead, its exit's (jitLazyLeft), which finishes the call's
// instruction in the interpreter with the answer, or the throw (jitState's
// linkThrow). It reports what nativeEnd does.
func (r *Runtime) jitLinkInEnd(s *regState, n *nativeCtx, nf *frame, kind uint8, v Value) (Value, bool) {
	ctx := (*abi.Context)(nativePtr(&n.jitL))
	baseTop := int(ctx.Ins().InBaseTop)
	r.stackTop = baseTop
	err := s.err
	s.err = nil
	js := r.jit
	if err == errRegRestart && kind == regFrameEnter {
		u := uint(r.frameDepth)
		nf = &r.frames[u/frameBlockSize][u%frameBlockSize]
	}
	v, err = r.jitGoesOn(n, nf, kind, baseTop, v, err)
	if err != nil {
		v = Undefined
	}
	js.linkEnds++
	// Put back what linkIn raised, as linkBack puts it back (jitInEnd).
	ctx.LevelBack()
	ctx.ExitKind = 0
	r.stackTop = baseTop
	r.frameDepth = int(ctx.Ins().InDepth0)
	js.ctxTop = int(ctx.Ins().InTop0)
	r.jitLazyTop = int(ctx.Ins().InLazy0)
	js.jitInL = ctx.Ins().InPrevL
	n.jitL = ctx.Ins().InPrevNL
	n.retDone, n.jitCtx = 3, ctx.Ins().InJitCtx
	r.reuseQuiet--
	n.nf = uintptr(unsafe.Pointer(r.frameAt(r.frameDepth - 1)))
	n.topOK = 0
	back := ctx.Ins().InLinkRet
	ctx.Ins().InLinkRet = 0
	ctx.GoState, ctx.GoLast, ctx.GoStatus, ctx.FrameMap = 0, 0, 0, 0
	if root := int(ctx.Ins().InRunAt) - 1; uint64(ctx.Ins().InShared) != js.ssaSharedGen && root >= 0 && root < len(js.regRuns) {
		r.jitShareContexts(root, js.regRuns[root].f)
	}
	e := js.regCodeAt(back)
	if e == nil || e.code == nil {
		return r.jitInEndClosed(n)
	}
	if err != nil || r.stopped != nil || e.invalid {
		// The call finished in the interpreter, from its lazy prefix: the
		// level's frame written from the call's state there, the answer --
		// or the throw -- the call's (jitLazyLeft). Where a dependency of
		// the code broke, back is there already: jitLazyFrames, which
		// nothing else that makes code invalid calls, put it there.
		if st := e.code.CallAt(back); st != nil {
			back = e.code.Start() + uintptr(st.Lazy)
		} else {
			back = e.code.LazyExit()
		}
		js.linkThrow = err
	}
	if jitLevelOf(ctx).Code()&abi.CodeKept != 0 || ctx.Ins().Kept.Valid != 0 {
		jitHeaderBack(ctx, e.code.Frame())
	}
	ctx.ResumeBase = uint64(baseTop)
	*(*Value)(unsafe.Pointer(&ctx.RetValue)) = v
	at := e.code.ResumeAddress(back, ctx)
	if at == 0 {
		js.linkThrow = nil
		return r.jitInEndClosed(n)
	}
	lc := (*abi.Context)(nativePtr(&n.jitCtx))
	lc.LevelAt, lc.Ins().LevelArg = at, uintptr(unsafe.Pointer(ctx))
	n.enterAt = jitLevelEnterAddr()
	return Undefined, false
}

// jitInEndClosed ends the stretch of the level whose loop's native context
// n is, its code closed under it where jitInEnd would go on in it, as a
// stretch whose code closed ends (jitRegStretchEnd, jit.ErrClosed).
func (r *Runtime) jitInEndClosed(n *nativeCtx) (Value, bool) {
	r.jit.levelErr = jit.ErrClosed
	return r.nativeJITExit(n.st, n)
}

// jitInCompare is what jitInCompared made of a comparison: its operands,
// its register instruction, its answer or what it threw; or of an operator
// (operate), whose answer is a value, v.
type jitInCompare struct {
	// Nothing compares two, nor two jitInlineOperated, which embeds it:
	// no equality function made for either (layouteq.txt).
	_            [0]func()
	a, b, v      Value
	w            bytecode.RInstr
	res, operate bool
	err          error
}

// jitInCompared goes on with the comparison or the operator the native
// routine made on run's frame (jitCompare), whose call of an operand's
// method the handlers' frames ran to its end in Go (jitInEnd), with what it
// answered, p, or threw, err: the rest of it made on the frame, as Go
// makes one (jitCompareOps, jitOperate), which jitInEnd ends
// (jitRegCompareDone, jitRegOperatorDone).
func (r *Runtime) jitInCompared(ctx *abi.Context, run *jitRegRun, idx int, p jitCmpResume, err error) jitInCompare {
	s := r.jit
	rpc := int(jitGoCallStateOf(ctx).PC)
	word := jitGoCallStateOf(ctx).Op
	x := jitInCompare{w: regAt(run.c.code, rpc), err: err, operate: jitGoOperates(word)}
	if err != nil {
		return x
	}
	a, b, after := jitCmpApply(jitGoArg(ctx, 0), jitGoArg(ctx, 1), p)
	s.goCalls++
	run.f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	op := ir.Operator(word >> abi.GoOpIndexShift)
	x.a, x.b = a, b
	if x.operate {
		x.v, x.err = r.jitOperate(jitOperateSite{run.c, rpc, jitGoArg(ctx, 0), jitGoArg(ctx, 1)}, word, a, b, after)
	} else {
		x.res, x.err = r.jitCompareOps(jitCompareOp(op), a, b, after)
	}
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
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
// may run the optimizing tier's code left to Go: where jitIn may not make
// them, by why, by what jitIn found where it may, and the ones jitIn did
// not reach (jitInMissed).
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

// JITInRebinds is how many times jitIn rebound a native context to a level
// -- none: every level's calls by the handlers are made on its loop's -- and
// how many levels' frame depths jitIn made a callee's frame past otherwise
// than Go makes them (none).
func (r *Runtime) JITInRebinds() (rebinds, depthOff uint64) {
	s := r.jit
	if s == nil {
		return 0, 0
	}
	return 0, s.jitInDepthOff
}

// JITLinkCounts is how many native calls of callees with no optimized code
// the optimizing tier's code made by the handlers (linkIn), how many calls
// in tail position of such callees it made so, giving its frame up
// (linkTail), and how many of the callees' frames Go ended (jitLinkInEnd).
func (r *Runtime) JITLinkCounts() (ins, tails, ends uint64) {
	s := r.jit
	if s == nil {
		return 0, 0, 0
	}
	return s.linkIns, s.linkTails, s.linkEnds
}

// JITTailGiven is how many calls in tail position deep in the stack Go
// made for native code of a built-in, the native callee's level's frame
// given up as the interpreter gives it up (jitRegBuiltinPutOff).
func (r *Runtime) JITTailGiven() uint64 {
	if r.jit == nil {
		return 0
	}
	return r.jit.tailGiven
}

// JITInCounts is how many calls of callees with no optimized code the
// optimizing tier's code made by the handlers (jitIn), how many it made
// by Go where jitIn could have made them, how many runs were given a
// native context for them -- none: every level's are made on its loop's
// -- and how many of the callees' frames Go ended (jitInEnd).
func (r *Runtime) JITInCounts() (ins, fallbacks, attaches, ends uint64) {
	s := r.jit
	if s == nil {
		return 0, 0, 0, 0
	}
	return s.jitIns, s.jitInFallbacks, 0, s.jitInEnds
}
