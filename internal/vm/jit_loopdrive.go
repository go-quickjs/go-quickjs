//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The runs Go enters of optimized code, driven by the native loop: each
// the base frame of a run of the handlers' own, its stretches entered by
// the loop and its exits the loop's (jit_bridge.go's nativeJITExit), as
// the bridge's levels are.

// jitRegRunLoop is jitRegRun where the handlers run natively, with the
// JIT's feedback dispatcher: the run a frame of the native loop's, the base
// frame of a run of the handlers' own (nativeRun's), each of its stretches
// entered by the loop (nativeLevelGoOn) and each of its exits the loop's
// (nativeJITExit), no loop of Go's driving it; where its code leaves it
// for good, the handlers go on with it in place, and its end is the run's.
// The drive is the pool's, carried by its stretches and given back as the
// run ends.
func (r *Runtime) jitRegRunLoop(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) (Value, error) {
	return r.jitRegRunLoopAt(f, c, e, wb, rpc, -1, 0, true, jitLoopRunEntered)
}

// The kinds of runs Go enters that a native loop of their own drives
// (jitState's loopRuns), each a loop nested in Go's call, and what removes
// it: jitLoopRunEntered, a run Go enters at a call (jitRegRunLoop) -- from the
// handlers, which the calls' entry by the function's entry word makes
// their loop's own frame, or from Go, a built-in's callback or a host's
// call, which stays a loop of its own (an entry frame); jitLoopRunHeader, a
// frame entered at a loop's header from the handlers (jitRegLoopNest),
// whose instruction Go runs inside native code (nativeCallH), until the
// back edge's exit is the loop's; jitLoopRunFinished and jitLoopRunResumed, a
// level Go goes on with after it unwound its native callees -- one whose
// call's continuation Go finished (jitRegFinishLevel), one resumed at its
// call's return (jitRegUnwind's levels) -- in a stretch Go's own loop
// runs; in a stretch a native loop runs, they are frames of that loop
// (jitUnwindBegin, JITUnwoundLevels).
const (
	jitLoopRunEntered = iota
	jitLoopRunHeader
	jitLoopRunFinished
	jitLoopRunResumed
	jitLoopRunKinds
)

// jitLoopRunNames are JITLoopRunsBy's names of the kinds.
var jitLoopRunNames = [jitLoopRunKinds]string{"a run Go entered", "a loop's header", "a level Go finished", "a level Go resumed"}

// jitRegRunLoopAt is jitRegRunLoop, but where resume is not 0 begun by
// going on in e's code where a native call it made returns to, in context
// at, the frame's level of a native call Go finished the callee of
// (jitRegUnwind), the call's result in the next context's RetValue, as
// jitRegGoOnAt begins one; gives says the frame may be given to another
// function's code by a call in tail position (jitRegRun's); kind is the
// run's kind (jitLoopRunEntered...), its census's.
func (r *Runtime) jitRegRunLoopAt(f *frame, c *regCode, e *jitRegEntry, wb, rpc, at int, resume uintptr, gives bool, kind int) (Value, error) {
	s := r.jit
	// As jitRegGoOnAt begins a run.
	run := s.regGoOnRun
	due := s.regGoOnDue
	s.regGoOnRun, s.regGoOnDue, s.regGives = 0, false, false
	if resume == 0 && !r.jitRegThisBound(f, wb) {
		return r.runRegFor(f, c, rpc)
	}
	if rpc != 0 || resume != 0 || run != 0 {
		execReuseForget[struct{}](r, wb, int(c.numRegs))
	}
	if j := s.regPendingJobs[e.key]; resume == 0 && j != nil && j.waiting {
		r.jitDrain()
	}
	cl := f.cl
	d := s.jitDriveNew()
	*d = jitDrive{f: f, c: c, e: e, wb: wb, rpc: rpc, at: at, resume: resume, loop: run == 2, fixed: run != 0, polled: resume == 0 && s.regPaused == f, gives: gives, entered: true, due: due}
	st := r.regEnter(f, c)
	n := st.native
	if n == nil {
		n = r.newNativeCtx(st)
	}
	n.epoch = uintptr(unsafe.Pointer(&r.shapes.globalEpoch))
	n.depth, n.framed = 0, 0
	nativeSetTop(n, uintptr(unsafe.Pointer(st.regs)), f, c)
	n.ip = uintptr(c.code)
	n.top, n.topOK = st, 1
	for {
		ipc, pc, v, done, err, end, enter := r.jitDriveStepBegin(d)
		if enter {
			if r.nativeLevelGoOn(n, d, ipc) {
				s.loopRuns[kind]++
				break
			}
			pc, v, done, err, end = r.jitDriveRest(d, nil, Undefined, false, d.c, d.e)
		}
		if !end {
			continue
		}
		// Not entered at all: the handlers' from register pc pc, or its
		// end, as jitRegRun goes on.
		code := d.c
		s.jitDriveFree(d)
		if err == nil && !done {
			if !code.typed && f.cl.reg != code {
				code = f.cl.reg
			}
			if code.typed {
				r.nativeLeave(st, n)
				v, err = r.runRegFor(f, code, pc)
			} else {
				if code != c {
					st.c, st.cl = code, f.cl
					st.wb = f.base - int(code.locals)
					st.regs = regWindow(r.stack, st.wb)
					nativeSetTop(n, uintptr(unsafe.Pointer(st.regs)), f, code)
				}
				n.ip = uintptr(code.code) + uintptr(pc)*8
				v, err = r.nativeDrive(st, n, false)
				r.nativeLeave(st, n)
			}
		} else {
			r.nativeLeave(st, n)
		}
		return r.jitRegRunEnd(f, cl, v, err)
	}
	v, err := r.nativeDrive(st, n, false)
	r.nativeLeave(st, n)
	return r.jitRegRunEnd(f, cl, v, err)
}

// jitRegLoopNest is jitRegLoopGoOn where the handlers run natively, with
// the JIT's feedback dispatcher: the frame st runs, at the header of the
// loop at register pc target, a level of a native loop of its own, the
// base frame of a run of the handlers' (nativeRun's), its run begun as
// Go's loop begins one entered at the header (jitRegGoOnAt, regGoOnRun's),
// each of its stretches entered by the loop (nativeLevelGoOn) and each of
// its exits the loop's (nativeJITExit) -- its calls by the handlers made on
// that loop (jitIn) -- until its code leaves it, where the run gives back
// the pc it left it at (jitDrive's nest), or it ends. Given to another
// function by a call in tail position, the frame ends the loop too
// (nativeCtx's nested), and goes on in the loop st is a state of, which
// keeps a state of it of its own. It returns the pc the dispatcher goes on
// at, as jitRegLoopGoOn does.
func (r *Runtime) jitRegLoopNest(st *regState, e *jitRegEntry, target int, osr bool) int {
	s := r.jit
	f, c, wb := st.f, st.c, st.wb
	if !r.jitRegThisBound(f, wb) {
		return target
	}
	execReuseForget[struct{}](r, wb, int(c.numRegs))
	if j := s.regPendingJobs[e.key]; j != nil && j.waiting {
		r.jitDrain()
	}
	d := s.jitDriveNew()
	*d = jitDrive{f: f, c: c, e: e, wb: wb, rpc: target, at: -1, loop: osr, fixed: true, polled: s.regPaused == f, entered: true, nest: true}
	var v Value
	var err error
	for {
		ipc, pc, rv, done, rerr, end, enter := r.jitDriveStepBegin(d)
		if enter {
			ns := r.regEnter(f, c)
			n := ns.native
			if n == nil {
				n = r.newNativeCtx(ns)
			}
			n.epoch = uintptr(unsafe.Pointer(&r.shapes.globalEpoch))
			n.depth, n.framed = 0, 0
			nativeSetTop(n, uintptr(unsafe.Pointer(ns.regs)), f, c)
			n.ip = uintptr(c.code)
			n.top, n.topOK = ns, 1
			if r.nativeLevelGoOn(n, d, ipc) {
				s.loopRuns[jitLoopRunHeader]++
				s.nestLeft = false
				n.nested = true
				v, err = r.nativeDrive(ns, n, false)
				n.nested = false
				if err == errRegRestart {
					s.nestGiven++
				}
				r.nativeLeave(ns, n)
				if s.nestLeft {
					// Left for good at register pc nestPC: the
					// dispatcher's from there.
					s.nestLeft = false
					return s.nestPC
				}
				break
			}
			r.nativeLeave(ns, n)
			pc, rv, done, rerr, end = r.jitDriveRest(d, nil, Undefined, false, d.c, d.e)
		}
		if !end {
			continue
		}
		s.jitDriveFree(d)
		r.jitRegDueBack(f)
		if rerr == nil && !done {
			return pc
		}
		v, err = rv, rerr
		break
	}
	switch {
	case err != nil:
		st.err = err
		return regDone
	case v.IsUndefined() && e.retUndef >= 0:
		return e.retUndef
	case e.retPC >= 0:
		st.regs[e.retReg] = v
		return e.retPC
	}
	// Unreachable: code that returns a value has a return of one.
	panic("vm: native code returned where its register code has no return")
}

// JITLoopRuns is how many runs Go entered a native loop of their own
// drove (jitRegRunLoopAt, jitRegLoopNest): a stretch of each entered by
// the loop.
func (r *Runtime) JITLoopRuns() uint64 {
	if s := r.jit; s != nil {
		n := uint64(0)
		for _, k := range s.loopRuns {
			n += k
		}
		return n
	}
	return 0
}

// JITLoopRunsBy is JITLoopRuns by kind (jitLoopRunNames).
func (r *Runtime) JITLoopRunsBy() map[string]uint64 {
	m := map[string]uint64{}
	if s := r.jit; s != nil {
		for k, n := range s.loopRuns {
			if n != 0 {
				m[jitLoopRunNames[k]] = n
			}
		}
	}
	return m
}

// jitNeedsLoop reports whether code whose calls of Go are calls makes one
// the handlers may make on a native loop's context: a call of a function
// or a method (jitIn's, abi.GoCallMethod or plainer) or a comparison or an
// operator that may run script (jitCompare's, abi.GoCallCompare and
// GoCallOperate).
func jitNeedsLoop(calls []*abi.GoCallState) bool {
	for _, st := range calls {
		kind := st.Op >> abi.GoOpKindShift & 0xff
		if uint8(st.Op) == uint8(ssa.GoCall) && kind <= abi.GoCallMethod || kind == abi.GoCallCompare || kind == abi.GoCallOperate {
			return true
		}
	}
	return false
}

// JITUnwoundLevels is how many levels Go unwound ran as frames of the
// native loop that ran their run's stretch (jitUnwindBegin,
// jitUnwindTopBegin), with no loop of their own: finished from where the
// innermost left, and resumed where their native call returns to -- the
// callers of a top Go finished alone among them, which the loop enters in
// the run's context (jitUnwindTopEnd).
func (r *Runtime) JITUnwoundLevels() (finished, resumed uint64) {
	if s := r.jit; s != nil {
		return s.unwoundLevels[0], s.unwoundLevels[1]
	}
	return 0, 0
}

// JITLoopUnneeded is how many runs Go entered with no native loop, their
// code making no call one serves (jitRegEntry's loopCalls).
func (r *Runtime) JITLoopUnneeded() uint64 {
	if s := r.jit; s != nil {
		return s.unlooped
	}
	return 0
}

// jitRegRunEnd ends a run of frame f begun with closure cl
// (jitRegRunLoop), as jitRegRun ends one: the captures of the code it was
// given to closed, and Go's return to the frames below it (jitRegDueBack).
func (r *Runtime) jitRegRunEnd(f *frame, cl *closure, v Value, err error) (Value, error) {
	if f.cl != cl && len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
	}
	r.jitRegDueBack(f)
	if err != nil {
		return Undefined, err
	}
	return v, nil
}

// The native calls Go unwinds in a stretch a native loop runs, as frames
// of that loop: when a native callee's level leaves native code in such a
// stretch (jitRegStretchEnd), each level from the run's callee's to the
// one that left becomes a frame of the loop past the run's -- its VM
// frame as jitRegUnwind makes it, its frame record's continuation the
// levelBack routine -- and the loop runs the innermost from where it left
// (jitUnwindFinish), each level that ends resuming its caller's (jitLevelEnded),
// the last the run's stretch (jitUnwindRoot): no loop of its own for any
// of them, no recursion of Go's.

// jitUnwindBegin makes the native calls past the run in context idx,
// whose stretch st the native loop of native context n runs, frames of
// that loop and begins the innermost: the run's call at register pc rpc
// calls the callee in context cj, which returns to back in code e, at base.
func (r *Runtime) jitUnwindBegin(n *nativeCtx, st *jitStretch, idx, cj int, back uintptr, base uint64, rpc int, c *regCode, e *jitRegEntry) {
	u := r.jitUnwindLevels(n, st, idx, cj, back, base, rpc, c, e, nil)
	l, f := &u.levels[u.cur], u.frames[u.cur] // gcroot: a level of an unwinding, which the runtime has
	ctx := r.jit.ssaCtxs[l.ctx]
	// Its records first, which the objects its code did not make are
	// materialized from with its inlined callees' (jitRegInlined), as
	// jitRegUnwind has them; then, the stretch's end returned, it goes on
	// from where it left (nativeJITExitEnd, jitUnwindFinish).
	r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, ctx)
	if iv, ierr, ok := r.jitRegInlined(l.ctx, f, l.e, l.pc, l.wb); ok {
		r.jit.regPending = jitGoPending{set: true, pc: l.pc, ctx: l.ctx, v: iv, err: ierr}
	}
}

func (s *jitState) jitUnwindGet() *jitUnwind {
	if n := len(s.unwindPool); n != 0 {
		u := s.unwindPool[n-1]
		s.unwindPool[n-1] = nil
		s.unwindPool = s.unwindPool[:n-1]
		return u
	}
	return new(jitUnwind)
}

func (u *jitUnwind) jitUnwindSlices(n int) (frames []*frame, loopFrames []bool, shown []*frame, shownN []int) {
	if cap(u.frames) >= n {
		frames = u.frames[:n]
	} else {
		frames = make([]*frame, n)
	}
	if cap(u.loopFrames) >= n {
		loopFrames = u.loopFrames[:n]
	} else {
		loopFrames = make([]bool, n)
	}
	shown = u.shown[:0]
	if cap(u.shownN) >= n {
		shownN = u.shownN[:n]
	} else {
		shownN = make([]int, n)
	}
	return frames, loopFrames, shown, shownN
}

func (u *jitUnwind) jitUnwindPaused(k int) {
	if cap(u.paused) >= k {
		u.paused = u.paused[:k]
	} else {
		u.paused = make([]*frame, k)
	}
	if cap(u.pausedSet) >= k {
		u.pausedSet = u.pausedSet[:k]
		clear(u.pausedSet)
	} else {
		u.pausedSet = make([]bool, k)
	}
}

func (u *jitUnwind) jitUnwindSetTop(l *jitRegLevel, f *frame) {
	if cap(u.levels) >= 1 {
		u.levels = u.levels[:1]
	} else {
		u.levels = make([]jitRegLevel, 1)
	}
	u.levels[0] = *l
	u.frames, u.loopFrames, _, u.shownN = u.jitUnwindSlices(1)
	u.frames[0] = f
	u.loopFrames[0] = false
	u.shownN[0] = 0
	u.jitUnwindPaused(1)
}

// jitUnwindLevels is jitUnwindBegin's making of the levels, frames of the
// loop of native context n, past those the stretch st's run has there,
// each with its frame record: of the levels below top's, where top is
// not nil (jitRegUnwindLevelsTo), the newest unwinding, its level running
// the last.
func (r *Runtime) jitUnwindLevels(n *nativeCtx, st *jitStretch, idx, cj int, back uintptr, base uint64, rpc int, c *regCode, e *jitRegEntry, top *jitTopAnswer) *jitUnwind {
	s := r.jit
	u := r.jitRegUnwindLevelsTo(idx, top)
	u.n, u.cj, u.back, u.base, u.rpc, u.e = n, cj, back, base, rpc, e
	if top != nil {
		u.below = &top.l
	}
	if st.drive == nil {
		// The stretch's run's drive, which the stretch goes on with once
		// the levels have ended: one of the pool's, as the stretches the
		// loop enters carry (nativeJITExitEnd's first).
		d := s.jitDriveNew()
		*d = jitDrive{f: st.f, c: st.c, e: st.e, wb: st.wb, at: -1, gives: true}
		st.drive = d
	}
	u.jst = *st
	k := len(u.levels)
	u.jitUnwindPaused(k)
	// The loop's top frame, the run's, made where Go has not made it: the
	// levels' frames go past it.
	if n.framed < n.depth {
		r.nativeMake(n)
	}
	for k := range u.levels {
		l, f := &u.levels[k], u.frames[k]
		// Its frame record: its continuation levelBack, its caller's
		// closure, call and window -- the run's, or the level's before.
		ccl, cc, cwb, cpc := st.f.cl, c, st.wb, rpc
		if k > 0 {
			x := &u.levels[k-1]
			ccl, cc, cwb, cpc = x.cl, x.c, x.wb, x.pc
		}
		// The two slots below its window are where its caller's native
		// call wrote the call's own frame record -- its frame's last four
		// (abi.RecordRoom) -- which this record, its continuation
		// levelBack, writes over.
		r.stack[l.wb-bytecode.RFrameRecRegs] = Value(nativeJITLevelBack)
		r.stack[l.wb-3] = Value(uintptr(unsafe.Pointer(ccl)))
		r.stack[l.wb-2] = Value(uintptr(cc.code) + uintptr(cpc)*8)
		r.stack[l.wb-1] = Value(uintptr(unsafe.Pointer(&r.stack[cwb])))
		if a := f.args; a != nil {
			// Its arguments on the argument stack, the last there, as
			// regEnterW keeps a call's, which its frame's end gives back.
			ka := len(r.argStack)
			r.argStack = append(r.argStack, a...)
			f.args = r.argStack[ka:len(r.argStack):len(r.argStack)]
		}
		n.depth++
		n.framed = n.depth
		nativeSetTop(n, uintptr(unsafe.Pointer(&r.stack[l.wb])), f, l.c)
	}
	n.top, n.topOK = nil, 0
	s.unwinds = append(s.unwinds, u)
	u.cur = k - 1
	return u
}

// jitUnwindTopBegin is jitUnwindBegin where the level that left is the top
// of the native calls, in context k, past the run's callee's in context
// cj, and may be finished alone (jitRegTopFits), as jitRegTopExit
// finishes it, as a frame of the loop: its frame made as jitRegTopBegin
// makes it, the levels below put off, and its frame record the loop's,
// its continuation levelBack, its caller's closure, call and window, as
// jitUnwindBegin makes each level's. When it ends (jitLevelEnded), its
// caller goes on in its code where the call returns to, in the run's
// context, the loop entering it (jitUnwindTopEnd): the levels below never
// left native code. It reports false, nothing made, where it may not.
func (r *Runtime) jitUnwindTopBegin(n *nativeCtx, st *jitStretch, idx, k, cj int, back uintptr, base uint64, rpc int, c *regCode, e *jitRegEntry) bool {
	s := r.jit
	ce, ok := r.jitRegTopFits(idx, k)
	if !ok {
		return false
	}
	u := s.jitUnwindGet()
	u.idx, u.n, u.cj, u.back, u.base, u.rpc, u.e, u.top, u.ce = idx, n, cj, back, base, rpc, e, true, ce
	if !r.jitRegTopBegin(idx, k, &u.nested) {
		s.jitUnwindPut(u)
		return false
	}
	l, f := &u.nested.l, u.nested.f // gcroot: a level of an unwinding, which the runtime has
	u.waits = len(s.waits)
	r.jitWaitAt(k-1, l.back)
	cc := s.ssaCtxs[k-1]
	cpc, _ := jit.CallPC(cc)
	cwb := int(jitLevelOf(cc).Base())
	if st.drive == nil {
		// The stretch's run's drive, as jitUnwindBegin makes it.
		d := s.jitDriveNew()
		*d = jitDrive{f: st.f, c: st.c, e: st.e, wb: st.wb, at: -1, gives: true}
		st.drive = d
	}
	u.jst = *st
	u.jitUnwindSetTop(l, f)
	u.ctxTop = s.ctxTop
	if n.framed < n.depth {
		r.nativeMake(n)
	}
	// Its frame record, which its caller's native call wrote, kept for
	// the caller to go on from, and the loop's over it.
	u.rec = [bytecode.RFrameRecRegs]Value{
		r.stack[l.wb-bytecode.RFrameRecRegs],
		r.stack[l.wb-3],
		r.stack[l.wb-2],
		r.stack[l.wb-1],
	}
	ccl := r.jitCtxClosure(cc)
	r.stack[l.wb-bytecode.RFrameRecRegs] = Value(nativeJITLevelBack)
	r.stack[l.wb-3] = Value(uintptr(unsafe.Pointer(ccl)))
	r.stack[l.wb-2] = Value(uintptr(ccl.reg.code) + uintptr(cpc)*8)
	r.stack[l.wb-1] = Value(uintptr(unsafe.Pointer(&r.stack[cwb])))
	if a := f.args; a != nil {
		ka := len(r.argStack)
		r.argStack = append(r.argStack, a...)
		f.args = r.argStack[ka:len(r.argStack):len(r.argStack)]
	}
	n.depth++
	n.framed = n.depth
	nativeSetTop(n, uintptr(unsafe.Pointer(&r.stack[l.wb])), f, l.c)
	n.top, n.topOK = nil, 0
	s.unwinds = append(s.unwinds, u)
	u.cur = 0
	u.genObject = r.jitLevelFree(k)
	// Its records first, and the callee its code inlined it left in, as
	// jitUnwindBegin's innermost.
	t := s.ssaCtxs[k]
	r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, t)
	if iv, ierr, ok := r.jitRegInlined(k, f, l.e, l.pc, l.wb); ok {
		s.regPending = jitGoPending{set: true, pc: l.pc, ctx: k, v: iv, err: ierr}
	}
	return true
}

// jitUnwindTopEnd goes on with u's run, its top level, which Go finished
// alone (jitUnwindTopBegin), having answered v or err: the loop's top
// frame the run's again, the top's caller goes on in its code where the
// call returns to, the loop entering it, as jitUnwindRoot has the run's
// code go on -- or, where it may not (jitRegTopBack), the levels below
// the top are unwound with what it answered, as frames of the loop
// (jitUnwindLevels), its caller's first (jitUnwindCaller). It reports what
// nativeEnd does.
func (r *Runtime) jitUnwindTopEnd(u *jitUnwind, v Value, err error) (Value, bool) {
	s := r.jit
	n, jst, idx := u.n, u.jst, u.idx
	s.unwinds[len(s.unwinds)-1] = nil
	s.unwinds = s.unwinds[:len(s.unwinds)-1]
	lVal, waits := u.levels[0], u.waits
	ce, cj, uback, ubase, urpc, ue := u.ce, u.cj, u.back, u.base, u.rpc, u.e
	r.stack[lVal.wb-bytecode.RFrameRecRegs] = u.rec[0]
	r.stack[lVal.wb-3] = u.rec[1]
	r.stack[lVal.wb-2] = u.rec[2]
	r.stack[lVal.wb-1] = u.rec[3]
	r.jitRegTopEnd(&u.nested, &lVal, u.genObject)
	s.jitUnwindPut(u)
	run := &s.regRuns[idx]
	if n.depth == 0 {
		st := n.st
		nativeSetState(n, uintptr(unsafe.Pointer(st.regs)), st.f, st.f.cl, st.c)
	} else {
		nativeSetState(n, uintptr(unsafe.Pointer(&r.stack[jst.wb])), jst.f, jst.f.cl, run.c)
	}
	n.top, n.topOK = nil, 0
	r.stackTop = max(r.stackTop, jst.wb+int(run.c.numRegs))
	if back := r.jitRegTopBack(&lVal, ce, err); back != 0 {
		ctx := r.jitRegTopResume(idx, lVal.ctx, &lVal, ce, v)
		s.jitWaitsTo(waits)
		if at := ce.code.ResumeAddress(back, ctx); at != 0 {
			// The loop goes on in the caller's code where the call
			// returns to, the stretch the run's, as jitUnwindRoot has
			// the loop go on in the run's.
			s.regBridge[idx] = jst
			jst.ctx.LevelAt, jst.ctx.Ins().LevelArg = at, uintptr(unsafe.Pointer(ctx))
			n.jitCtx = uintptr(unsafe.Pointer(jst.ctx))
			n.enterAt = jitLevelEnterAddr()
			n.retDone = 3
			s.inNC = jitInNCFor(n, jst.f, jst.c)
			s.unwoundLevels[1]++
			return Undefined, false
		}
		return r.nativeJITExitEnd(n, idx, jst, ce.code.Resume(back, ctx))
	}
	b := r.jitUnwindLevels(n, &jst, idx, cj, uback, ubase, urpc, run.c, ue, &jitTopAnswer{l: lVal, v: v, err: err}) // gcroot: an unwinding, which the runtime has
	if len(b.levels) == 0 {
		// Unreachable: the top's caller is a level past the run's callee.
		panic("vm: no level below a native call's top Go finished alone")
	}
	return r.jitUnwindCaller(b, b.cur, v, err)
}

// jitUnwindFinish goes on with level k of u, the loop's top frame, from
// where its code left in its context ctx, as jitRegFinishLevel does: its
// records written, then on from the exit (jitRegLeft) -- in its code, a
// stretch the loop enters (jitUnwindDrive), or in place, the handlers'
// frame -- or ended. It reports what nativeEnd does.
func (r *Runtime) jitUnwindFinish(u *jitUnwind, k int, ctx *abi.Context) (Value, bool) {
	s := r.jit
	f, l := u.frames[k], &u.levels[k] // gcroot: a level of an unwinding, which the runtime has
	// A stretch of its code runs in its own context (jitRegFinishLevel).
	u.genObject = r.jitLevelFree(l.ctx)
	if ctx.ExitKind == abi.ExitTable {
		s.ssaRecords += uint64(s.exitScratch.Apply(ctx, &s.exitNotes))
	}
	r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, ctx)
	r.jitRegExpanded(ctx, l.e, l.wb)
	u.paused[k], u.pausedSet[k] = s.regPaused, true
	if ctx.ExitKind == abi.ExitPoll {
		// A native call a poll unwound: paused, not left (jitRegFinishLevel).
		s.regPaused = f
	}
	s.walkLevel = l.ctx + 1
	due := s.regPending.set && s.regPending.due
	s.jitLevelOut(l.ctx)
	// Read before: what Go runs whole may run in the level's context.
	polled := ctx.ExitKind == abi.ExitPoll
	next, pc, v, done, err, native := r.jitRegLeft(f, l.c, l.e, l.wb, ctx, Undefined)
	s.walkLevel = 0
	if native {
		s.regGoOnDue = due && !s.regPending.set
		if polled {
			s.regGoOnRun = 1
		}
		r.jitPauseLevel(f, l.e)
		if !l.c.typed {
			return r.jitUnwindDrive(u, k, next, l.ctx, 0, 0)
		}
		pc, v, done, err = r.jitRegGoOnAt(f, l.c, l.e, l.wb, next, l.ctx, 0)
	}
	if err == nil && !done {
		if !l.c.typed {
			return r.jitUnwindInPlace(u.n, f, l.c, pc)
		}
		r.stackTop = l.wb + int(l.c.numRegs)
		v, err = r.runRegFor(f, l.c, pc)
	}
	return r.jitUnwindEnd(u.n, v, err)
}

// jitUnwindDrive runs level k of u, the loop's top frame, in its code, as
// jitRegRunLoopAt runs a level in a loop of its own: from register pc rpc
// in a context of its own, or, where resume is not 0, going on where the
// native call it made in context at returns to; the loop enters each of
// its stretches (nativeLevelGoOn) and takes each of its exits
// (nativeJITExit). how is how it goes on, its census's (unwoundLevels): 0
// finished from where it left, 1 resumed. It reports what nativeEnd does.
func (r *Runtime) jitUnwindDrive(u *jitUnwind, k, rpc, at int, resume uintptr, how int) (Value, bool) {
	s := r.jit
	f, l, n := u.frames[k], &u.levels[k], u.n
	run := s.regGoOnRun
	due := s.regGoOnDue
	s.regGoOnRun, s.regGoOnDue, s.regGives = 0, false, false
	if resume == 0 && !r.jitRegThisBound(f, l.wb) {
		return r.jitUnwindInPlace(n, f, l.c, rpc)
	}
	if rpc != 0 || resume != 0 || run != 0 {
		execReuseForget[struct{}](r, l.wb, int(l.c.numRegs))
	}
	if j := s.regPendingJobs[l.e.key]; resume == 0 && j != nil && j.waiting {
		r.jitDrain()
	}
	d := s.jitDriveNew()
	*d = jitDrive{f: f, c: l.c, e: l.e, wb: l.wb, rpc: rpc, at: at, resume: resume, loop: run == 2, fixed: run != 0, polled: resume == 0 && s.regPaused == f, entered: true, due: due}
	for {
		ipc, pc, v, done, err, end, enter := r.jitDriveStepBegin(d)
		if enter {
			if r.nativeLevelGoOn(n, d, ipc) {
				s.unwoundLevels[how]++
				return Undefined, false
			}
			pc, v, done, err, end = r.jitDriveRest(d, nil, Undefined, false, d.c, d.e)
		}
		if !end {
			continue
		}
		code := d.c
		s.jitDriveFree(d)
		r.jitRegDueBack(f)
		if err == nil && !done {
			if !code.typed && f.cl.reg != code {
				code = f.cl.reg
			}
			if !code.typed {
				return r.jitUnwindInPlace(n, f, code, pc)
			}
			v, err = r.runRegFor(f, code, pc)
		}
		return r.jitUnwindEnd(n, v, err)
	}
}

// jitUnwindInPlace goes on with f, the loop's top frame, from register pc
// pc of code, the handlers', as nativeJITExitEnd goes on with a level its
// code leaves: a frame of the loop's like any other, whose return goes to
// its record's continuation. It reports what nativeEnd does.
func (r *Runtime) jitUnwindInPlace(n *nativeCtx, f *frame, code *regCode, pc int) (Value, bool) {
	top := r.nativeTop(n.st, n)
	top.c, top.cl = code, f.cl
	top.wb = f.base - int(code.locals)
	top.regs = regWindow(r.stack, top.wb)
	top.err = nil
	nativeSetTop(n, uintptr(unsafe.Pointer(top.regs)), f, code)
	n.ip = uintptr(code.code) + uintptr(pc)*8
	n.top, n.topOK = top, 1
	// The stack's top past its registers, as a return's continuation
	// leaves a caller's.
	r.stackTop = top.wb + int(code.numRegs)
	return Undefined, false
}

// jitUnwindEnd ends the loop's top frame, a level Go unwound, with v, or
// with err, as the loop ends a frame (nativeEndFrame), which goes on in
// its caller's (jitLevelEnded). It reports what nativeEnd does.
func (r *Runtime) jitUnwindEnd(n *nativeCtx, v Value, err error) (Value, bool) {
	top := r.nativeTop(n.st, n)
	top.err = err
	if err != nil {
		v = Undefined
	}
	return r.nativeEndFrame(top, n, v)
}

// jitLevelEnd is nativeEndFrame's end of s, the loop's top frame, a level
// Go unwound (its record's continuation levelBack), done with v or s's
// error: what a call in tail position gave its frame run there, as
// jitRegUnwind runs it (regRestartRun), the frame popped as nativeEndFrame
// pops an entered one -- its captures closed, its arguments given back,
// the loop's top frame its caller's -- and the level's end
// (jitLevelEnded). It reports what nativeEnd does.
func (r *Runtime) jitLevelEnd(s *regState, n *nativeCtx, v Value) (Value, bool) {
	b := r.below
	r.below = belowHolds // as jitRegRunHolding
	err := s.err
	s.err = nil
	f, wb := s.f, s.wb
	if err == errRegRestart {
		v, err = r.jitGoesOn(n, f, 0, 0, v, err)
	}
	f.regKind = 0
	if len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
	}
	r.frameDepth--
	if a := f.args; a != nil {
		r.argStack = r.argStack[:len(r.argStack)-len(a)]
	}
	if k := len(r.jit.unwinds); k != 0 && r.jit.unwinds[k-1].top {
		// The top Go finished alone (jitUnwindTopBegin): its caller is a
		// level of native code, whose frame is put off, not a frame of
		// the loop's, which the loop's top frame is the run's again as the
		// top ends (jitUnwindTopEnd). Made the loop's top frame, its frame
		// had been made, and the put-off frames below with it, at every
		// such end.
		n.depth--
		n.framed = min(n.framed, n.depth)
		n.topOK = 0
	} else {
		r.nativePop(n, wb)
	}
	v, done := r.jitLevelEnded(n, v, err)
	r.below = b
	return v, done
}

// jitLevelReturned is a level's frame's native return to its record's
// continuation (levelBack), the frame popped by its return (retPop): its
// value in the context's scratch, the budget the code counted.
func (r *Runtime) jitLevelReturned(n *nativeCtx) (Value, bool) {
	v := Value(n.scratch[sV0])
	n.scratch[sV0], n.scratch[sV1] = 0, 0
	r.backEdges = int(n.budget)
	n.topOK = 0
	return r.jitLevelEnded(n, v, nil)
}

// jitLevelEnded goes on where the innermost level of the newest unwinding
// (jitState's unwinds) ended with v, or err, its frame popped from native
// context n: what jitRegUnwind does after each level -- a generator's
// step's result, the frames below it its own and its call's inlined ones
// popped, its code let go of, compiled again where due, a call in tail
// position made, a construction's result -- and then its caller goes on:
// the level before, in its code where its call returns to or from its
// call by Go (jitUnwindCaller), or, the last, the run's stretch
// (jitUnwindRoot). It reports what nativeEnd does.
func (r *Runtime) jitLevelEnded(n *nativeCtx, v Value, err error) (Value, bool) {
	s := r.jit
	u := s.unwinds[len(s.unwinds)-1]
	k := u.cur
	l, f := &u.levels[k], u.frames[k]
	if u.n != n {
		// Unreachable: a level's frame ends in the loop it is a frame of.
		panic("vm: an unwound level's frame ended in another native loop")
	}
	if u.pausedSet[k] {
		s.regPaused = u.paused[k]
	}
	s.ssaCtxs[l.ctx].GenObject = u.genObject
	if l.gen != nil {
		// A generator's resumption: its suspension or its end saved, and
		// the step's result, and the frame of next below its own gone.
		v, err = r.jitRegGenDone(f, l, v, err)
		r.frameDepth--
	}
	f.regKind = 0
	if f.thisRef != nil && f.cl.reg != nil {
		regEndThisRef(f, f.cl.reg)
	}
	r.stackTop = l.wb
	// Ended: its kept header with it, and its view (jitViewEnded).
	jitHeaderGone(s.ssaCtxs[l.ctx])
	jitViewEnded(s.ssaCtxs[l.ctx])
	if u.loopFrames[k] {
		// Its callee finished: the built-in's frame goes.
		r.frameDepth--
	}
	u.shown = r.jitRegPopShown(u.shown, u.shownN[k])
	l.e.levels--
	s.regClose(l.e)
	if l.e.life != nil && l.e.life.reopt && l.cl.reg == l.c && r.jitRegLearnedDue(l.cl, l.e) {
		r.jitRegReoptimize(l.cl, l.c, l.e, -1)
	}
	if err == errTailCall {
		// Made in the level's context (jitLevelOut), which is left as a
		// level's end leaves it.
		v, err = r.jitGoesOn(n, nil, 0, 0, v, err)
		jitViewEnded(s.ssaCtxs[l.ctx])
	}
	switch {
	case l.construct && l.cl.fn.Kind == bytecode.KindDerivedConstructor:
		v, err = r.jitDerivedResult(v, err)
	case l.construct && err == nil && !v.IsObject():
		v = l.this
	}
	if k > 0 {
		u.cur = k - 1
		return r.jitUnwindCaller(u, k-1, v, err)
	}
	if u.top {
		return r.jitUnwindTopEnd(u, v, err)
	}
	return r.jitUnwindRoot(u, v, err)
}

// jitUnwindCaller goes on with level k of u, whose callee answered v or
// err, the loop's top frame again: in its code where its call returns
// to, if that is still its function's and valid, or else its call's
// state written to its window (jit.ExpandCall), from the call, by Go, as
// jitRegUnwind goes on with it.
func (r *Runtime) jitUnwindCaller(u *jitUnwind, k int, v Value, err error) (Value, bool) {
	s := r.jit
	l, f, n := &u.levels[k], u.frames[k], u.n // gcroot: a level of an unwinding, which the runtime has
	s.jitWaitsTo(u.waits + k + 2)
	callee := u.calleeOf(k)
	s.jitUnwindContexts(l, u.ctxTop)
	nativeSetState(n, uintptr(unsafe.Pointer(&r.stack[l.wb])), f, l.cl, l.c)
	n.top, n.topOK = nil, 0
	// The stack's top past its registers, as a return's continuation
	// leaves a caller's: its callee's window, where the call's operands
	// were, may lie among them.
	r.stackTop = l.wb + int(l.c.numRegs)
	// The contexts of the levels that ended free again (jitRegUnwindFrom).
	s.ctxTop = max(u.ctxTop, l.ctx+1)
	ctx := s.ssaCtxs[l.ctx]
	u.genObject = ctx.GenObject
	if err == nil && r.stopped == nil && !l.e.invalid && l.e.code != nil && callee.back != 0 && l.e.code.Contains(callee.back) {
		cc := s.ssaCtxs[callee.ctx]
		jitLevelOf(cc).SetBase(callee.base)
		jitLevelOf(cc).SetLive(0)
		cc.ReturnTo = 0
		*(*Value)(unsafe.Pointer(&cc.RetValue)) = v
		r.jitResumed()
		s.resumedLevels++
		s.jitLevelOut(l.ctx)
		if !l.c.typed {
			return r.jitUnwindDrive(u, k, 0, l.ctx, callee.back, 1)
		}
		pc, v, done, err := r.jitRegGoOnAt(f, l.c, l.e, l.wb, 0, l.ctx, callee.back)
		if err == nil && !done {
			r.stackTop = l.wb + int(l.c.numRegs)
			v, err = r.runRegFor(f, l.c, pc)
		}
		return r.jitUnwindEnd(n, v, err)
	}
	r.jitRegExpandLevel(f, l, ctx)
	// The callee's answer, its step's where a loop's step called its
	// iterator's next (jitRegStepCalled), not a generator's.
	s.regPending = jitGoPending{set: true, pc: l.pc, ctx: l.ctx, v: v, err: err, step: callee.gen == nil}
	if ins, _ := jit.CallInlines(ctx); len(ins) != 0 {
		// Made from a callee its code inlined: Go finishes the inlined
		// frames (jitRegInlined), the call going on with the outermost's.
		r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, ctx)
		iv, ierr, _ := r.jitRegInlined(l.ctx, f, l.e, l.pc, l.wb)
		s.regPending = jitGoPending{set: true, pc: l.pc, ctx: l.ctx, v: iv, err: ierr}
	}
	return r.jitUnwindFinish(u, k, ctx)
}

// jitUnwindRoot goes on with u's run, its outermost level having answered
// v or err, the loop's top frame the run's again: the unwinding over, its
// stretch goes on where the run's call returns to, as jitRegStretchEnd
// goes on after jitRegUnwind -- entered by the loop where it may, or
// ended as jitRegStretchEnd ends it, the call's answer pending
// (nativeJITExitEnd).
func (r *Runtime) jitUnwindRoot(u *jitUnwind, v Value, err error) (Value, bool) {
	s := r.jit
	n, jst, idx := u.n, u.jst, u.idx
	s.jitWaitsTo(u.waits + 1)
	ctxTop, e, cj, back, base, rpc := u.ctxTop, u.e, u.cj, u.back, u.base, u.rpc
	gen := u.levels[0].gen != nil
	s.unwinds[len(s.unwinds)-1] = nil
	s.unwinds = s.unwinds[:len(s.unwinds)-1]
	s.jitUnwindPut(u)
	s.ctxTop = ctxTop
	run := &s.regRuns[idx]
	if n.depth == 0 {
		st := n.st
		nativeSetState(n, uintptr(unsafe.Pointer(st.regs)), st.f, st.f.cl, st.c)
	} else {
		nativeSetState(n, uintptr(unsafe.Pointer(&r.stack[jst.wb])), jst.f, jst.f.cl, run.c)
	}
	n.top, n.topOK = nil, 0
	// The stack's top past the run's registers, as jitUnwindCaller leaves
	// a level's.
	r.stackTop = max(r.stackTop, jst.wb+int(run.c.numRegs))
	ctx := s.ssaCtxs[idx]
	callee := s.ssaCtxs[cj]
	if err == nil && r.stopped == nil && back != 0 && !e.invalid && e.code != nil && e.code.Contains(back) {
		jitLevelOf(callee).SetBase(base)
		jitLevelOf(callee).SetLive(0)
		callee.ReturnTo = 0
		*(*Value)(unsafe.Pointer(&callee.RetValue)) = v
		r.jitResumed()
		s.regPending = jitGoPending{}
		jitHeaderBack(ctx, e.code.Frame())
		r.stackTop = r.jitLevelTop(ctx, e)
		s.jitWaitOver(idx)
		if at := e.code.ResumeAddress(back, r.jitResumeIn(ctx, callee)); at != 0 {
			// The loop goes on in the code where the call returns to,
			// the stretch the same, not Go's entry of it.
			s.regBridge[idx] = jst
			jst.ctx.LevelAt, jst.ctx.Ins().LevelArg = at, uintptr(unsafe.Pointer(ctx))
			n.jitCtx = uintptr(unsafe.Pointer(jst.ctx))
			n.enterAt = jitLevelEnterAddr()
			n.retDone = 3
			s.inNC = jitInNCFor(n, jst.f, jst.c)
			return Undefined, false
		}
		return r.nativeJITExitEnd(n, idx, jst, e.code.Resume(back, r.jitResumeIn(ctx, callee)))
	}
	// The call's state written to the run's window, the call's exit a host
	// exit at it, which the stretch's end finishes with what the callee
	// answered (jitRegLeft).
	jit.ExpandCall(ctx)
	s.jitWaitOver(idx)
	s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, step: !gen}
	return r.nativeJITExitEnd(n, idx, jst, nil)
}
