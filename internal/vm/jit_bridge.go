//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The bridge: a call the register interpreter's handlers make of a
// function whose optimized code may be entered from them runs that code
// with no call of Go (V8-like: V8's interpreter's Call builtin jumps to a
// function's optimized code, unchecked). The handler checks, natively,
// that nothing of Go's per-call policy applies (jitRegEnter's: a slow
// judgment, a compile due again, code parked or let go of, no context
// free, contexts holding another realm's or stack's addresses) -- any does
// and the call is Go's, as before (nativeJITCall) -- then makes the
// callee's frame as for any call, its record returning to the caller's
// continuation, and enters the code by its call entry (the function's
// link's), in the next free context, as a native caller of the optimizing
// tier calls it. The code's return comes back to the handlers by the
// adapter the context's ReturnTo names, which pops the frame and goes on
// at the record's continuation. Where the code leaves for Go -- an exit, a
// call of Go -- Go takes the level over as a run of its own
// (jitBridgeTake), at the first of those, and runs it as it runs any
// (jitRegStretchEnd, the jitDrive loop) to its end, where the frame ends
// as the handlers' frames end in Go (nativeEndFrame).

// JITBridgeOff, while set, has no call of the handlers enter optimized
// code by the bridge, every such call Go's as before it: a tool's switch
// (v8bench's -nobridge), to compare what the bridge changes.
var JITBridgeOff bool

// jitBridgeLink gives cl's code, its register code rc, the link the
// handlers' bridge enters it by (jitRegEntry's in), where nothing of the
// function's needs Go at its entry: a call entry, no call in tail position
// that gives the frame away, no suspension, no derived constructor's this
// and no arguments handed on, no captured registers and no arguments kept
// -- those the frame's end in Go closes or gives back -- and not typed
// code. Asked at a call Go makes for the handlers (nativeJITCall), once
// for each code -- once Go has judged the function's code at its entries
// (jitRegStretchWork, jitSSAProbe of them) since its window of judgment
// began afresh (jitEntry's bridgeAt): the first window's judgment, a
// compile's and a retry's Go's, as before the bridge, every later one the
// bridge's samples' (jitBridgeSample). Judged by the samples alone, from
// its first calls, a function had to be called 8,256 times to be judged
// at all, and of Typescript's 88 functions judged slow 28 were not.
func (r *Runtime) jitBridgeLink(cl *closure, rc *regCode) {
	s := r.jit
	e := cl.closureCode.jitReg
	if JITBridgeOff || s == nil || e == nil || e.in != nil || e.code == nil || e.invalid || e.p == nil ||
		e.life == nil || e.life.ssaStats.judged <= e.life.bridgeAt || e.life.ssaStats.judged == 0 {
		return
	}
	if e.osrAt != 0 || e.frameOnly {
		// Code for a frame's loop, which Go enters a call of the function
		// at the function's own code from (jitRegCallTier,
		// jitRegReplacedBy), not this.
		return
	}
	fn := cl.fn
	if fn.HasTailCall || fn.Async || fn.Generator || rc.suspends || rc.typed || rc.ncap != 0 || rc.args || rc.newTarget ||
		e.p.This || e.p.Forwards || e.code.CallEntry() == 0 || cl.reg != rc {
		return
	}
	if l := s.regLinkOf(cl, rc); l.entry != 0 && l.entry == e.code.CallEntry() {
		e.in, e.inEntry, e.bridgeLeft = l, l.entry, jitBridgeSample
	}
}

// jitBridgeTakeAll takes over (jitBridgeTake) the level the bridge
// entered at or below ctx's, above the innermost run of Go's (regRunAt):
// what a call of Go from native code does first while one is not taken
// (bridged). There is one at most: the code it runs calls the handlers
// only through Go, which takes it first. Not bounded by the levels whose
// run's frame is set (regRuns' f), which a level a run has left may still
// have: the walk stopped there, the level the native callee's call of Go
// was of not taken, and the call left to an exit.
func (r *Runtime) jitBridgeTakeAll(ctx *abi.Context) {
	s := r.jit
	for i := min(int(ctx.Level), len(s.ssaCtxs)-1); i >= s.regRunAt; i-- {
		if c := s.ssaCtxs[i]; c.Native != 0 {
			s.bridgeTakes[0]++
			r.jitBridgeTake(i, (*nativeCtx)(nativePtr(&c.Native)))
			return
		}
	}
}

// jitBridgeTake makes level idx, the bridge's entry of the code from the
// handlers of native context n, a run of Go's, as jitRegStretch makes one
// before it enters the code: the callee's frame made (it is n's top), the
// level's run and its stretch (regRuns, regBridge), the run calls of Go
// are of, its context a run's that Go entered (no ReturnTo, not a native
// call's), and the code's hold, which the stretch's end lets go of; its
// entry counted as Go's.
func (r *Runtime) jitBridgeTake(idx int, n *nativeCtx) {
	s := r.jit
	c := s.ssaCtxs[idx]
	c.Native = 0
	s.bridged--
	top := r.nativeTop(n.st, n)
	f, rc := top.f, top.c
	e := f.cl.closureCode.jitReg
	e.runs++
	e.life.takes++
	// From here a stretch of Go's, judged as one Go entered
	// (jitRegStretchWork): counted as its entry and start are.
	e.life.starts++
	e.life.ssaStats.entries++
	s.entries++
	s.ssaEntries++
	edges := int(n.jitEdges) - s.pollCredit
	if idx >= len(s.goRuns) {
		s.goRuns = append(s.goRuns, make([]jitGoRun, idx+1-len(s.goRuns))...)
	}
	s.goRuns[idx] = jitGoRun{}
	if idx >= len(s.regRuns) {
		s.regRuns = append(s.regRuns, make([]jitRegRun, idx+1-len(s.regRuns))...)
	}
	run := &s.regRuns[idx]
	run.f, run.c, run.e = f, rc, e
	run.wb, run.osr, run.edges, run.rpc, run.stretch = top.wb, false, edges, -1, edges
	run.leave, run.gives, run.given = false, true, false
	run.own, run.root, run.ipc = 0, 0, 0
	if idx >= len(s.regBridge) {
		s.regBridge = append(s.regBridge, make([]jitStretch, idx+1-len(s.regBridge))...)
	}
	// The stack's top past the code's scratch slots, homes and loops'
	// slots past the window, as a run Go enters raises it (jitRegStretch):
	// mir's call entry raised it past the frame alone, and what Go runs
	// from here makes its frames at the top.
	saved, raised := r.stackTop, -1
	if need := top.wb + e.p.Regs + e.scratch + e.frame; need > saved && need <= len(r.stack) {
		r.stackTop, r.stackHigh, raised = need, max(r.stackHigh, need), need
	}
	s.regBridge[idx] = jitStretch{f: f, c: rc, e: e, ctx: c, idx: idx, top: idx, wb: top.wb, edges: edges, saved: saved, raised: raised, runAt: s.regRunAt}
	s.regRunAt = idx + 1
	s.ssaCtx = c
	// Not regPending, which a run Go enters clears as its stretch begins:
	// the stretch Go takes over here began natively, and what a call of Go
	// its code made leaves pending (jitRegGoCallNested) the exit that
	// follows takes -- cleared, Go made the call again at that exit.
	c.ReturnTo, c.Live = 0, 0
}

// nativeJITExit goes on where the code of a level the bridge entered left
// for Go (retDone 3), in native context n, whose base state is st: the
// level Go's (jitBridgeTake), its stretch ended and its run driven to its
// end as jitRegRun drives one, in the interpreter past where the code
// leaves it for good; then the frame ends as the handlers' frames end in
// Go (nativeEndFrame). It reports what nativeEnd does.
func (r *Runtime) nativeJITExit(st *regState, n *nativeCtx) (Value, bool) {
	s := r.jit
	c := (*abi.Context)(nativePtr(&n.jitCtx))
	idx := int(c.Level)
	n.jitCtx = 0
	if c.Native != 0 {
		s.bridgeTakes[1]++
		r.jitBridgeTake(idx, n)
	}
	jst := s.regBridge[idx]
	s.regBridge[idx] = jitStretch{}
	top := r.nativeTop(st, n)
	ctx, ret, ok, nc, ne := r.jitRegStretchEnd(&jst, nil)
	if s.inFlight() {
		// A check, as Go's entry of a call is (jitRegEnter): compiles done
		// in the background installed now, the level going on in the code
		// that replaced its own where it may (jitDriveStep).
		r.jitDrain()
	}
	d := &jitDrive{f: jst.f, c: jst.c, e: jst.e, wb: jst.wb, at: -1, gives: true}
	pc, v, done, err, end := r.jitDriveRest(d, ctx, ret, ok, nc, ne)
	for !end {
		pc, v, done, err, end = r.jitDriveStep(d)
	}
	// The code of the closure the frame was given to, where native code
	// gave it to another function's (jitRegTailTo), as jitRegRun takes it.
	code := jst.c
	given := !code.typed && jst.f.cl.reg != code
	if given {
		code = jst.f.cl.reg
	}
	if err == nil && !done {
		v, err = r.runRegFor(jst.f, code, pc)
	}
	if given && len(jst.f.openUpvalues) != 0 {
		// Its captures closed as the frame ends, as jitRegRun closes them.
		regCloseUpvalues(jst.f)
	}
	if err != nil {
		v = Undefined
	}
	top.err = err
	r.jitRegDueBack(jst.f)
	return r.nativeEndFrame(top, n, v)
}

// jitCtxStub is the first context's Prev (jitGrowContexts): an
// abi.Context as far as its Next, which is the first context, its frame
// addresses (Locals, Stack) nil.
type jitCtxStub struct {
	_    [unsafe.Offsetof(abi.Context{}.Next)]byte
	next unsafe.Pointer
	// Never compared: no equality function made for it (layouteq.txt).
	_ [0]func()
}

// JITBridgeCounts is how many calls the register interpreter's handlers
// made of optimized code by the bridge, how many they left to Go for want
// of a context free, and how many runs Go did not enter for the same want
// (the context limit's cliff, which a tool's report shows).
func (r *Runtime) JITBridgeCounts() (ins, noContext, goNoContext uint64) {
	if s := r.jit; s != nil {
		return s.bridgeIns, s.bridgeNoCtx, s.noContext
	}
	return 0, 0, 0
}

// jitBridgeClean clears, as the runtime's turn ends with no frame running
// (jitReturned), what the levels the bridge entered since the last look
// left in the contexts they ran in -- their closures, captured bindings,
// cells, keeps, receivers, results and records, which a run Go entered
// clears at its stretch's end (jitRegStretchEnd) and a level that
// returned natively never does -- so that the contexts keep no function
// or object alive past its use.
func (s *jitState) jitBridgeClean() {
	if s.bridgeIns == s.bridgeCleaned || s.ctxTop != 0 {
		return
	}
	s.bridgeCleaned = s.bridgeIns
	for _, c := range s.ssaCtxs {
		if c.Closure == nil && c.Upvalues == nil && c.Cells == nil {
			continue
		}
		if n := max(c.RecordHigh, s.callRefs); n != 0 {
			clear(c.RecordRef[:n])
			c.RecordHigh = 0
		}
		clear(c.Keep[:s.ssaKeeps])
		c.Closure, c.Upvalues, c.Cells, c.FrameThis = nil, nil, nil, nil
		c.This, c.RetValue, c.Instance = abi.Slot{}, abi.Slot{}, abi.Slot{}
	}
}
