package vm

import (
	"math"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The register interpreter (docs/register-interpreter.md): every function
// runs as its register code.
//
// A frame's registers are a window of the runtime's value stack -- the
// function, this, the parameters, the bindings, then the temporaries
// (bytecode's register form) -- so that a closure captures a register in
// place and the frame is pushed and popped as ever. The loop indexes the window with 16-bit register
// numbers through a pointer to an array of 65,536 values, which needs no
// bounds check: the register backend's verifier (regcomp.Verify)
// proves every register an instruction names is below the frame's count,
// and a frame is given that many slots before it runs. The code is read the
// same way, every jump proven to land in it.

// regsBuilt counts the functions given register code.
var regsBuilt atomic.Int64

// regCode is a function's register code as the VM runs it.
type regCode struct {
	// code is the first instruction, read with no bounds check.
	code unsafe.Pointer
	// siteName is each property site's name, by its cache's number.
	siteName []uint32
	// numRegs is how many registers a frame uses; locals and params are
	// the function's counts.
	numRegs, locals, params int32
	coerceThis              bool
	// wide marks code of the register form's own frame layout: register 0
	// the function, 1 its this, the parameters from 2, and inits bindings
	// after them that a call makes undefined. Only call_w enters it.
	wide bool
	// keep is the first parameter whose argument f.arguments reads as
	// the call passed it, which the call keeps if the frame may overwrite
	// it (regKeepWindow): params, but in a sloppy function whose
	// parameter list is not plain (0) or one of whose parameters a
	// closure captures (the first such), and the greatest there is,
	// math.MaxUint16, in one that has no f.arguments (legacyCode) or
	// whose frame keeps its arguments (args). It fills the padding after
	// wide.
	keep  uint16
	inits int32
	// ncap is how many of the function's stack slots a closure captures,
	// the cells a closure it makes is given (regClosure).
	ncap int32
	// newTarget says the function reads new.target, which its frame keeps.
	newTarget bool
	// args says a frame keeps its arguments as passed, for RArguments.
	args bool
	// suspends marks a generator's or an async function's code, which
	// only a generator's resumption runs (reg_generator.go).
	suspends bool
	// cellThis marks a derived constructor whose this binding is the
	// runtime's cell for its frame's depth (thisCells): its body makes no
	// closure, no direct eval and no debugger's stop, the things that can
	// keep a binding past its frame.
	cellThis bool
	// leaf is what a call may answer without a frame: a pure body that
	// calls nothing, or one that only reads or writes its this's
	// properties; read here rather than in the function, a line away.
	leaf uint8
	// tailTo says a call in tail position may give its frame to this code
	// in place once the stack is deep (regTailTo's facts of the callee:
	// strict, of the form's own layout, keeping no arguments, not
	// suspending, not a class's constructor), which the native handler
	// reads; it fills the padding after leaf.
	tailTo bool
	// typed marks typed code (bytecode.RegCode.Typed), which the typed
	// table runs (runRegTyped): a regTypedCode, what only typed code has
	// past the regCode (typedExt). In the padding after tailTo, so that
	// regCode keeps its size and no field the native code reads moves.
	typed bool
	// jitIn says a level of the optimizing tier's code may call this
	// code by the handlers (jitIn): not a class's constructor, keeping no
	// arguments, reading no new.target, not suspending, with no direct
	// eval, not a leaf -- a frame a call handler makes as it is, its this
	// the call's, or the global object for a plain call where it coerces
	// its this. In the padding after typed.
	jitIn bool
	// applyFast says the native handler of f.apply may enter this code at
	// once, without nativeApply: not suspending, not a class's constructor,
	// with no direct eval, of a function that has no typed code to link.
	// Settled as the code is made, as all here that native code reads: the
	// code is every runtime's that runs the program.
	applyFast bool
	// leafArg is the parameter a regLeafArg body returns, and leafVal the
	// value a regLeafConst body does.
	leafArg int32
	// leafUp is one past the upvalue a regLeafCode body returns first
	// thing, which the native call handler reads, or 0.
	leafUp  int32
	leafVal Value
	// leafOps is a regLeafCode body's code as regLeafRun runs it.
	leafOps []regLeafOp
	// switches is each switch instruction's table, made from the code's.
	switches []*regSwitchTable
	rc       *bytecode.RegCode
	fn       *bytecode.Function
	// reuse is the sites of the code's calls of exec marked RMarkReuse
	// whose arrays may be made again, by call site (regReuseSites).
	reuse []*execReuseSite
	// genFrom is the first register a generator's or an async function's
	// vals keep (newRegGenerator): 2 where nothing captures the callee's
	// register or this's and nothing reads a local by its register
	// (LocalReg), which a resumption makes again from the generator; 0
	// otherwise, and for a generator a loop's step may resume natively
	// (regGenNative), whose values are its native code's registers.
	genFrom int32
	// aux is the first of rc.Aux, read with no bounds check where the
	// native code reads an instruction's Aux (get_private's cache site),
	// or nil where the code has none.
	aux unsafe.Pointer
	// bigSeen is the operators that met BigInts, by register pc, as the
	// code's (bigSeenMarks), which the slow paths mark where the runtime
	// runs the JIT (regBigOf); nil until one has.
	bigSeen atomic.Pointer[bigSeenMarks]
	// leafNative describes a numeric binary leaf, a this getter, or a
	// typeof predicate for the native call handler.
	leafNative uint64
	// initPlan is the code's Stores as the native handlers read them, one
	// word a store: its site<<16, its parameter<<1, and 1 where a falsy
	// parameter is stored as 0 (regInitPlan); nil for any other code.
	initPlan []uint32
	// fwdKind is the code's Forward for the native construction:
	// fwdApply, fwdCall, or 0 for none; fwdSites its method's site and,
	// past 16 bits, its apply's or call's; fwdArgs a call's arguments
	// after this (regForwardPlan).
	fwdKind  uint32
	fwdSites uint32
	fwdArgs  []fwdArg
	// initNew is 1 where initPlan is a base class's constructor's, which
	// only a construction runs: a forwarder's method or an apply_args's
	// target with it is called, and a class called throws.
	initNew uint32
	// callIn says a native Call from optimized code -- a builtin's, as a
	// comparison's calls valueOf (jitCompare) -- may make a frame of this
	// code by the handlers: what jitIn says, but for a leaf too, whose
	// marking is an optimization of a call's, not another body. In the
	// padding after initNew, so that regCode keeps its size.
	callIn bool
	// stringAdds marks additions that met a string in a runtime
	// running the JIT. Shared code keeps only atomic speculation hints.
	stringAdds atomic.Pointer[[]atomic.Uint32]
}

// runReg runs frame f as register code c, from instruction start, and
// returns what it returns. Only a generator's resumption, and a frame that
// native code leaves, start past the first instruction.
//
// The loop is the same few instructions for every operation: the
// instruction read, its handler called through regTable, and the pc it
// returns gone on at (reg_table.go). A handler's ^pc runs the
// operation's slow function from regSlowTable; regDone leaves: with the
// state's error, or with what the return it ended at returns, which the
// loop reads itself, so that ret's handler stores nothing. Nothing of the
// loop is kept across a handler but the registers, the code and the
// state, which the call saves.
func (r *Runtime) runReg(f *frame, c *regCode, start int) (Value, error) {
	if r.stopped != nil {
		return Undefined, r.stopped
	}
	if regNativeBuilt && r.runNative {
		// the native handlers, which leave to this table's handlers
		// what they do not do (native_run.go).
		return r.nativeRun(f, c, start)
	}
	st := r.regEnter(f, c)
	regs, code, pc := st.regs, c.code, start
	var w bytecode.RInstr
	for {
		w = regAt(code, pc)
		if pc = regTable[w.Op()](regs, w, pc, st); pc < 0 {
			if pc == regDone {
				break
			}
			pc = ^pc
			w = regAt(code, pc)
			if pc = regSlowTable[w.Op()](regs, w, pc, st); pc < 0 {
				break
			}
		}
	}
	err := st.err
	r.regLeave(st)
	if err != nil {
		return Undefined, err
	}
	if w.Op() == bytecode.RRet {
		return regs[w.A()], nil
	}
	return Undefined, nil
}

// regDone is the pc a handler returns once its frame has returned, by ret
// or ret_undef, or has thrown what none of its handlers catches, the
// state's err.
const regDone = math.MinInt

// regState is what a register frame's handlers are given besides its
// registers: the frame, its code, and what the frame ends with. A frame
// takes one from the runtime's list as it starts and gives it back as it
// ends (regEnter, regLeave). A frame that a panic leaves keeps its own, whose
// window is cleared as the runtime closes (forgetStates).
type regState struct {
	r    *Runtime
	f    *frame
	c    *regCode
	cl   *closure
	regs *[1 << 16]Value
	// wb is where the frame's window starts in the runtime's stack.
	wb int
	// kept is the pc past the instruction that calls out, kept across the
	// call: what regCatch finds the instruction that threw by, and what a
	// call that goes on elsewhere -- a switch, an iterator's step, a
	// generator's resumption -- sets.
	kept regKept
	err  error
	next *regState
	// native is the native handlers' context of the frames this state
	// runs (native_run.go), made at its first native run and
	// kept with the state.
	native *nativeCtx
	// pend is what a comparison baseline code had Go make threw
	// (nativeBLCompare), which the instruction's exit throws
	// (rsCompare) rather than compare again; pendJump says it was a
	// backward branch taken whose budget is Go's to spend, at the
	// exit; pendPC is the instruction's.
	pend     error
	pendJump bool
	pendPC   int
}

// regEnter is a state for frame f running c.
func (r *Runtime) regEnter(f *frame, c *regCode) *regState {
	st := r.regFree
	if st == nil {
		st = &regState{r: r}
	} else {
		r.regFree = st.next
	}
	st.f, st.c, st.cl = f, c, f.cl
	st.wb = f.base - int(c.locals)
	st.regs = regWindow(r.stack, st.wb)
	return st
}

// regLeave gives st back, holding nothing of its frame's that the
// collector would keep: its registers' window is the runtime's stack.
func (r *Runtime) regLeave(st *regState) {
	st.f, st.c, st.cl, st.err = nil, nil, nil, nil
	st.next = r.regFree
	r.regFree = st
}

// at sets the frame's pc past the instruction at pc, which a stack trace or
// an error's position reads (RegCode.Lines), and keeps that pc, for
// an instruction that may throw or run code; it returns the frame.
func (st *regState) at(pc int) *frame {
	st.kept.pc = pc + 1
	f := st.f
	f.pc = uint32(pc) + 1
	return f
}

// done goes on at the kept pc, or fails with err.
func (st *regState) done(err error) int {
	if err != nil {
		return st.fail(err)
	}
	return st.kept.pc
}

// put stores v in R[A] and goes on past the instruction, or fails with err.
// takePend is what baseline code had Go make threw (pend), taken.
//
//go:noinline
func (st *regState) takePend() error {
	err := st.pend
	st.pend = nil
	return err
}

func (st *regState) put(regs *[1 << 16]Value, w bytecode.RInstr, v Value, err error) int {
	if err != nil {
		return st.fail(err)
	}
	regs[w.A()] = v
	return st.kept.pc
}

// fail is the fail tail: the instruction at st.kept.pc-1 threw err, which
// a handler of the frame's may catch (regCatch); where none does, the
// frame ends with it.
//
//go:noinline
func (st *regState) fail(err error) int {
	if pc := st.r.regCatch(st.f, st.c, &st.kept, st.regs, err); pc >= 0 {
		return pc
	}
	st.err = err
	return regDone
}
