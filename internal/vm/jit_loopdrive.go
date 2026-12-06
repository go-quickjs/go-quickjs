//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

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
// call's return (jitRegUnwind's levels) -- which the unwound levels as
// frames of the loop make its own.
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
