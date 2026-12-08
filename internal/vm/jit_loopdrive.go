//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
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
	s.regGoOnRun, s.regGives = 0, false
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
	*d = jitDrive{f: f, c: c, e: e, wb: wb, rpc: rpc, at: at, resume: resume, loop: run == 2, fixed: run != 0, polled: resume == 0 && s.regPaused == f, gives: gives, entered: true}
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
// the pc it left it at (jitDrive's nest), or it ends. It returns the pc
// the dispatcher goes on at, as jitRegLoopGoOn does.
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
				v, err = r.nativeDrive(ns, n, false)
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
// or a method (jitIn's, abi.GoCallMethod or plainer) or a comparison that
// may run script (jitCompare's, abi.GoCallCompare).
func jitNeedsLoop(calls []*abi.GoCallState) bool {
	for _, st := range calls {
		kind := st.Op >> abi.GoOpKindShift & 0xff
		if uint8(st.Op) == uint8(ssa.GoCall) && kind <= abi.GoCallMethod || kind == abi.GoCallCompare {
			return true
		}
	}
	return false
}

// JITUnwoundLevels is how many levels Go unwound ran as frames of the
// native loop that ran their run's stretch (jitUnwindBegin), with no loop
// of their own: finished from where the innermost left, and resumed where
// their native call returns to.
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
		regCloseUpvalues(f)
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
	s := r.jit
	u := r.jitRegUnwindLevels(idx)
	u.n, u.cj, u.back, u.base, u.rpc, u.e = n, cj, back, base, rpc, e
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
	u.paused, u.pausedSet, u.under = make([]*frame, k), make([]bool, k), make([][2]Value, k)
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
		// The two slots below its window are its caller's frame's last --
		// past the caller's registers, scratch slots, loops' slots and
		// inlined frames, where a native call puts its callee's window --
		// which nothing reserves for a record. For a call with a window of
		// its own (call_w, call_method_w, new_w), register code puts the
		// window above every register live across the call, so those
		// slots, at or above it, are dead there. A call with none -- an
		// iterator's next, a getter or a setter, a coercion's valueOf or
		// toString -- has no such bound: a register live across it may be
		// one of them, its value or its reference's origin read again once
		// the level has ended. So what they held is kept with the level,
		// where the collector sees it, and put back as it ends. The frame
		// records native calls will write below their callees' windows,
		// reserved in the frame, replace this.
		u.under[k] = [2]Value{r.stack[l.wb-bytecode.RFrameRecRegs], r.stack[l.wb-1]}
		r.stack[l.wb-bytecode.RFrameRecRegs] = Value{num: math.Float64frombits(uint64(nativeJITLevelBack)), ref: unsafe.Pointer(ccl)}
		r.stack[l.wb-1] = Value{num: math.Float64frombits(uint64(uintptr(cc.code) + uintptr(cpc)*8)), ref: unsafe.Pointer(&r.stack[cwb])}
		if h := r.jit.unwoundRecord; h != nil {
			h(false, u.under[k], [2]Value{r.stack[l.wb-bytecode.RFrameRecRegs], r.stack[l.wb-1]})
		}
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
	k--
	u.cur = k
	l, f := &u.levels[k], u.frames[k]
	ctx := s.ssaCtxs[l.ctx]
	// Its records first, which the objects its code did not make are
	// materialized from with its inlined callees' (jitRegInlined), as
	// jitRegUnwind has them; then, the stretch's end returned, it goes on
	// from where it left (nativeJITExitEnd, jitUnwindFinish).
	r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, ctx)
	if iv, ierr, ok := r.jitRegInlined(l.ctx, f, l.e, l.pc, l.wb); ok {
		s.regPending = jitGoPending{set: true, pc: l.pc, ctx: l.ctx, v: iv, err: ierr}
	}
}

// jitUnwindFinish goes on with level k of u, the loop's top frame, from
// where its code left in its context ctx, as jitRegFinishLevel does: its
// records written, then on from the exit (jitRegLeft) -- in its code, a
// stretch the loop enters (jitUnwindDrive), or in place, the handlers'
// frame -- or ended. It reports what nativeEnd does.
func (r *Runtime) jitUnwindFinish(u *jitUnwind, k int, ctx *abi.Context) (Value, bool) {
	s := r.jit
	f, l := u.frames[k], &u.levels[k]
	if ctx.ExitKind == abi.ExitTable {
		s.ssaRecords += uint64(s.exitScratch.Apply(ctx))
	}
	r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, ctx)
	u.paused[k], u.pausedSet[k] = s.regPaused, true
	if ctx.ExitKind == abi.ExitPoll {
		// A native call a poll unwound: paused, not left (jitRegFinishLevel).
		s.regPaused = f
	}
	next, pc, v, done, err, native := r.jitRegLeft(f, l.c, l.e, l.wb, ctx, Undefined)
	if native {
		if ctx.ExitKind == abi.ExitPoll {
			s.regGoOnRun = 1
		}
		if !l.c.typed {
			return r.jitUnwindDrive(u, k, next, -1, 0, 0)
		}
		pc, v, done, err = r.jitRegGoOn(f, l.c, l.e, l.wb, next)
	}
	if err == nil && !done {
		if !l.c.typed {
			return r.jitUnwindInPlace(u.n, f, l.c, pc)
		}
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
	s.regGoOnRun, s.regGives = 0, false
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
	*d = jitDrive{f: f, c: l.c, e: l.e, wb: l.wb, rpc: rpc, at: at, resume: resume, loop: run == 2, fixed: run != 0, polled: resume == 0 && s.regPaused == f, entered: true}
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
	err := s.err
	s.err = nil
	f := s.f
	if err == errRegRestart {
		v, err = r.regRestartRun(f)
	}
	f.regKind = 0
	if len(f.openUpvalues) != 0 {
		regCloseUpvalues(f)
	}
	r.frameDepth--
	if a := f.args; a != nil {
		r.argStack = r.argStack[:len(r.argStack)-len(a)]
	}
	r.nativePop(n, s.wb)
	return r.jitLevelEnded(n, v, err)
}

// jitLevelReturned is a level's frame's native return to its record's
// continuation (levelBack), the frame popped by its return (retPop): its
// value in the context's scratch, the budget the code counted.
func (r *Runtime) jitLevelReturned(n *nativeCtx) (Value, bool) {
	v := Value{num: math.Float64frombits(n.scratch[sV0]), ref: *(*unsafe.Pointer)(unsafe.Pointer(&n.scratch[sV1]))}
	n.scratch[sV1] = 0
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
	// Its caller's slots its frame record lay over, put back (jitUnwindBegin).
	under := &u.under[k]
	r.stack[l.wb-bytecode.RFrameRecRegs], r.stack[l.wb-1] = under[0], under[1]
	if h := r.jit.unwoundRecord; h != nil {
		h(true, *under, [2]Value{r.stack[l.wb-bytecode.RFrameRecRegs], r.stack[l.wb-1]})
	}
	*under = [2]Value{}
	if u.pausedSet[k] {
		s.regPaused = u.paused[k]
	}
	if l.gen != nil {
		// A generator's resumption: its suspension or its end saved, and
		// the step's result, and the frame of next below its own gone.
		v, err = r.jitRegGenDone(f, l, v, err)
		r.frameDepth--
	}
	f.regKind = 0
	r.stackTop = l.wb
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
		v, err = r.regTailRest()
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
	return r.jitUnwindRoot(u, v, err)
}

// jitUnwindCaller goes on with level k of u, whose callee answered v or
// err, the loop's top frame again: in its code where its call returns
// to, if that is still its function's and valid, or else its call's
// state written to its window (jit.ExpandCall), from the call, by Go, as
// jitRegUnwind goes on with it.
func (r *Runtime) jitUnwindCaller(u *jitUnwind, k int, v Value, err error) (Value, bool) {
	s := r.jit
	l, f, n := &u.levels[k], u.frames[k], u.n
	callee := &u.levels[k+1]
	nativeSetState(n, uintptr(unsafe.Pointer(&r.stack[l.wb])), f, l.cl, l.c)
	n.top, n.topOK = nil, 0
	// The stack's top past its registers, as a return's continuation
	// leaves a caller's: its callee's window, where the call's operands
	// were, may lie among them.
	r.stackTop = l.wb + int(l.c.numRegs)
	ctx := s.ssaCtxs[l.ctx]
	if err == nil && r.stopped == nil && !l.e.invalid && l.e.code != nil && callee.back != 0 && l.e.code.Contains(callee.back) {
		cc := s.ssaCtxs[callee.ctx]
		cc.Base, cc.Live, cc.ReturnTo = callee.base, 0, 0
		*(*Value)(unsafe.Pointer(&cc.RetValue)) = v
		s.resumed++
		s.resumedLevels++
		if !l.c.typed {
			return r.jitUnwindDrive(u, k, 0, l.ctx, callee.back, 1)
		}
		pc, v, done, err := r.jitRegGoOnAt(f, l.c, l.e, l.wb, 0, l.ctx, callee.back)
		if err == nil && !done {
			v, err = r.runRegFor(f, l.c, pc)
		}
		return r.jitUnwindEnd(n, v, err)
	}
	jit.ExpandCall(ctx)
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
	s.unwinds[len(s.unwinds)-1] = nil
	s.unwinds = s.unwinds[:len(s.unwinds)-1]
	s.ctxTop = u.ctxTop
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
	ctx, e := s.ssaCtxs[idx], u.e
	callee := s.ssaCtxs[u.cj]
	gen := u.levels[0].gen != nil
	if err == nil && r.stopped == nil && u.back != 0 && !e.invalid && e.code != nil && e.code.Contains(u.back) {
		callee.Base, callee.Live, callee.ReturnTo = u.base, 0, 0
		*(*Value)(unsafe.Pointer(&callee.RetValue)) = v
		s.resumed++
		s.regPending = jitGoPending{}
		if at := e.code.ResumeAddress(u.back, callee); at != 0 {
			// The loop goes on in the code where the call returns to,
			// the stretch the same, not Go's entry of it.
			s.regBridge[idx] = jst
			jst.ctx.LevelAt, jst.ctx.In.LevelArg = at, uintptr(unsafe.Pointer(callee))
			n.jitCtx = uintptr(unsafe.Pointer(jst.ctx))
			n.enterAt = jitLevelEnterAddr()
			n.retDone = 3
			s.inNC = jitInNCFor(n, jst.f, jst.c)
			return Undefined, false
		}
		return r.nativeJITExitEnd(n, idx, jst, e.code.Resume(u.back, callee))
	}
	// The call's state written to the run's window, the call's exit a host
	// exit at it, which the stretch's end finishes with what the callee
	// answered (jitRegLeft).
	jit.ExpandCall(ctx)
	s.regPending = jitGoPending{set: true, pc: u.rpc, ctx: idx, v: v, err: err, step: !gen}
	return r.nativeJITExitEnd(n, idx, jst, nil)
}
