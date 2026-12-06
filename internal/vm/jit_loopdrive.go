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
	s := r.jit
	// As jitRegGoOnAt begins a run Go enters (jitRegRun's).
	run := s.regGoOnRun
	s.regGoOnRun, s.regGives = 0, false
	if !r.jitRegThisBound(f, wb) {
		return r.runRegFor(f, c, rpc)
	}
	if rpc != 0 || run != 0 {
		execReuseForget[struct{}](r, wb, int(c.numRegs))
	}
	if j := s.regPendingJobs[e.key]; j != nil && j.waiting {
		r.jitDrain()
	}
	cl := f.cl
	d := s.jitDriveNew()
	*d = jitDrive{f: f, c: c, e: e, wb: wb, rpc: rpc, at: -1, loop: run == 2, fixed: run != 0, polled: s.regPaused == f, gives: true, entered: true}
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
				s.loopRuns++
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

// JITLoopRuns is how many runs Go entered the native loop drove
// (jitRegRunLoop): a stretch of each entered by the loop.
func (r *Runtime) JITLoopRuns() uint64 {
	if s := r.jit; s != nil {
		return s.loopRuns
	}
	return 0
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
