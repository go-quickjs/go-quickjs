//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"
	"math"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// The VM side of register code's exits, as the slot IR's evaluator runs a
// program LowerReg made: what the evaluator does not make -- a host
// operation, a guard that failed, a Generic instruction's slow path -- the
// VM makes, the whole register instruction run on the frame's real
// registers by the interpreter's own handlers (regTable), as a host exit of
// native code is (regWhole); and where the evaluator leaves for good,
// runReg goes on with the frame from that register pc, as a deoptimization
// does. Only tests run it (TestRegLowerEvaluate, by RegLowerDiff).

// regRunner is ir.Runner over a register frame: f, running c, its window
// at wb, and the program p evaluated for it. handles are the values the
// evaluator's slots name by handle: whatever is no number, boolean, null,
// undefined or the dead zone's marker.
type regRunner struct {
	r       *Runtime
	f       *frame
	c       *regCode
	p       *ir.Program
	wb      int
	handles []Value
	// thrown is the exception the frame threw and no handler of its own
	// took; steps how many register instructions the VM ran whole.
	thrown error
	steps  int
}

// errRegThrown is what Run reports where the frame's own handlers do not
// take the exception an instruction threw (regRunner.thrown).
var errRegThrown = errors.New("vm: register frame threw")

// toIR is v as a slot of the evaluator's.
func (x *regRunner) toIR(v Value) ir.Value {
	switch {
	case v.IsNumber():
		return ir.Float(v.Number())
	case v.IsUndefined():
		return ir.Value{Kind: ir.Undefined}
	case v.IsNull():
		return ir.Value{Kind: ir.Null}
	case v.IsUninitialized():
		return ir.Value{Kind: ir.Uninitialized}
	case v.sameBits(True):
		return ir.Bool(true)
	case v.sameBits(False):
		return ir.Bool(false)
	}
	x.handles = append(x.handles, v)
	return ir.Value{Kind: ir.Opaque, Bits: uint64(len(x.handles) - 1)}
}

// fromIR is slot v as a value of the VM's.
func (x *regRunner) fromIR(v ir.Value) Value {
	switch v.Kind {
	case ir.Number:
		return regNum(math.Float64frombits(v.Bits))
	case ir.Boolean:
		return Bool(v.Bits != 0)
	case ir.Null:
		return Null
	case ir.Uninitialized:
		return uninitialized
	case ir.Opaque, ir.String:
		return x.handles[v.Bits]
	}
	return Undefined
}

// load and store copy the frame's registers into the evaluator's slots,
// and back.
func (x *regRunner) load(slots []ir.Value) {
	for i := range x.p.Regs {
		slots[i] = x.toIR(x.r.stack[x.wb+i])
	}
}

func (x *regRunner) store(slots []ir.Value) {
	for i := range x.p.Regs {
		x.r.stack[x.wb+i] = x.fromIR(slots[i])
	}
}

// Run is ir.Runner's: it runs the register instruction of p's instruction
// pc whole on the frame, as the interpreter does, and goes on at the
// instruction the interpreter would. Inside an expansion it does so only
// where nothing of it has committed, so that the registers are what the
// instruction starts from. A return, and what the frame suspends at, it
// leaves to runReg (RegLowerCall).
func (x *regRunner) Run(p *ir.Program, pc int, in *ir.Instruction, slots []ir.Value) (int, bool, error) {
	rpc := int(p.Origin[pc])
	for q := pc - 1; q >= 0 && p.Origin[q] == p.Origin[pc]; q-- {
		if p.CommitsAt(q) {
			return 0, false, nil
		}
	}
	if !regWholeRuns(regAt(x.c.code, rpc)) {
		return 0, false, nil
	}
	x.store(slots)
	next, ok, err := x.r.regWhole(x.f, x.c, x.wb, rpc)
	if !ok {
		return 0, false, nil
	}
	x.steps++
	for err == nil && next >= 0 && next < len(x.c.rc.Code) && regLoweredAway(p, regAt(x.c.code, next), next) {
		// The program does nothing at next because an instruction before
		// it did next's work: a comparison's value, boolBranch's Binary,
		// stands for the compare-and-branch and the load the branch goes
		// to, the load and the jump past the other one Nops. Run whole,
		// the compare-and-branch wrote no register, so the interpreter
		// goes on with the load, and the jump, as runReg would, to where
		// the program does its own instruction's work: the Nops had gone
		// on past them with the register as it was -- lits()'s k[0] ===
		// k[1] the lastIndex the register held before, tof's typeof x ===
		// t the typeof that register held.
		at := next
		var ok bool
		next, ok, err = x.r.regWhole(x.f, x.c, x.wb, at)
		if !ok {
			return 0, false, fmt.Errorf("vm: register pc %d, lowered away, not run whole", at)
		}
		x.steps++
	}
	if err != nil {
		x.thrown = err
		return 0, false, errRegThrown
	}
	x.load(slots)
	n := p.At(uint32(next))
	if n < 0 {
		return 0, false, nil
	}
	return n, true, nil
}

// regLoweredAway reports whether p's lowering of w, register code's
// instruction at rpc, is a lone Nop, w no nop: what it does, an
// instruction before it did (compile's boolBranch).
func regLoweredAway(p *ir.Program, w bytecode.RInstr, rpc int) bool {
	if w.Op() == bytecode.RNop || rpc+1 >= len(p.Starts) {
		return false
	}
	s := int(p.Starts[rpc])
	return int(p.Starts[rpc+1]) == s+1 && s < len(p.Code) && p.Code[s].Op == ir.Nop
}

// regWholeRuns reports whether regWhole may run w: not a return, a
// suspension or a call in tail position, which runReg's loop alone makes.
func regWholeRuns(w bytecode.RInstr) bool {
	switch w.Op() {
	case bytecode.RRet, bytecode.RRetUndef, bytecode.RYield, bytecode.RCallWT, bytecode.RCallMWT,
		bytecode.RAwait, bytecode.RYieldStar, bytecode.REndParams, bytecode.RGenEntry, bytecode.RIterResume:
		// RAwait, RYieldStar, REndParams and RIterResume may suspend the
		// frame, which only the interpreter does, and RGenEntry reads
		// how it resumed.
		return false
	}
	return true
}

// regAwaitsInPlace reports whether w, at native code's host exit in f, its
// window at wb, is an await the interpreter's await (regSuspend) goes on
// from in place, which regWhole then runs, native code going on after it at
// its next entry: the frame's resumption is its await's job, the queue's
// last, and the value awaited settled, so that the queue's next job would
// resume the frame with what it settled to. Any other await suspends the
// frame, which only the interpreter does. Left to the interpreter, a
// settled await had it run the rest of the frame from there, a loop's every
// turn to its next await that suspends: an async function's busy loop,
// awaiting a value each 256 turns, ran natively in one resumption of four.
// The interpreter goes on in place, so native code goes on in place too.
func (r *Runtime) regAwaitsInPlace(f *frame, w bytecode.RInstr, wb int) bool {
	if w.Op() != bytecode.RAwait || f.regKind != regFrameAwaitJob || r.HasPendingJobs() || wb+int(w.B()) >= len(r.stack) {
		return false
	}
	_, ok := r.regSettled(r.stack[wb+int(w.B())])
	return ok
}

// regWholeTail reports whether w is a call in tail position, which regWhole
// runs for native code's host exit as the interpreter's tail_call runs it
// (rhCallWT): while the stack is shallow, the ordinary call, whose callee
// the code learns (jitRegCallSeen) -- where the exit had left the rest of
// the invocation to the interpreter, which learned nothing, a call that
// missed missed at every call after it (AWFY's Richards, a task's function
// made anew by each run, 6.5 million exits a run); deeper, the frame given
// to the callee in place or given up (regTailCallW), the frame ending in
// errRegRestart or errTailCall, which whatever runs it makes the call of,
// as after runReg's own.
func regWholeTail(w bytecode.RInstr) bool {
	op := w.Op()
	return op == bytecode.RCallWT || op == bytecode.RCallMWT
}

// regWhole runs the register instruction at rpc whole on f's registers, a
// window at wb, as runReg runs it: its handler from regTable, and its slow
// function from regSlowTable where the handler leaves it that -- on amd64
// too, as the native handlers' exit stub runs an instruction it leaves
// to Go. It reports the register pc the frame goes on at: the next
// instruction's, a jump's target, or the handler that took what the
// instruction threw. ok is false where it does not run it -- a return, a
// suspension, a call in tail position -- and then it has changed nothing.
// err is what the instruction threw that no handler of the frame's took.
// It is a host exit's VM side: the evaluator's (regRunner), and native
// code's (jitRegRun). A call in tail position, native code's, it runs as
// the interpreter does (regWholeTail).
func (r *Runtime) regWhole(f *frame, c *regCode, wb, rpc int) (next int, ok bool, err error) {
	w := regAt(c.code, rpc)
	if c.typed {
		// Typed code's, by the typed table (asmTwin), whose values of
		// the cold range are its own operations.
		return r.regWholeTyped(f, c, wb, rpc, w)
	}
	if !regWholeRuns(w) && !regWholeTail(w) && !r.regAwaitsInPlace(f, w, wb) {
		return 0, false, nil
	}
	st := r.regEnter(f, c)
	if st.wb != wb {
		panic("vm: register frame's window moved")
	}
	// The frame's function's, before a call in tail position gives the
	// frame to its callee.
	cc := f.cl.closureCode
	// Run for native code, whose frame holds its locals where its slots
	// cannot say: exec's leaf is told nothing (reuseCallRest).
	r.reuseQuiet++
	next = regTable[w.Op()](st.regs, w, rpc, st)
	if next < 0 && next != regDone {
		next = regSlowTable[w.Op()](st.regs, w, ^next, st)
	}
	r.reuseQuiet--
	err = st.err
	r.regLeave(st)
	if err == errTailCall || err == errRegRestart {
		// A call in tail position that ended the run (regTailCallW).
		r.jitRegUnrun(cc)
	}
	if next < 0 {
		if err == nil {
			// No return reaches here (regWholeRuns).
			panic("vm: register instruction ended its frame without an error")
		}
		return 0, true, err
	}
	return next, true, nil
}

// regLowerEnter is regEnterW, the frame of a call of o made, but run by
// run rather than runReg: the window at base holds the function, this and
// the argc arguments.
func (r *Runtime) regLowerEnter(o Object, cl *closure, rc *regCode, base, argc int, args []Value, run func(f *frame) (Value, error)) (Value, error) {
	top := base + int(rc.numRegs)
	if (top > r.stackEnd || r.frameDepth >= r.maxFrames) && !r.frameRoom(top) {
		return Undefined, r.throwRangeError("maximum call stack size exceeded")
	}
	saved := r.stackTop
	if top > saved {
		r.stackTop = top
		if top > r.stackHigh {
			r.stackHigh = top
		}
	}
	var kept []Value
	if rc.args {
		ka := len(r.argStack)
		r.argStack = append(r.argStack, args...)
		kept = r.argStack[ka:len(r.argStack):len(r.argStack)]
	}
	for i := base + 2 + min(argc, int(rc.params)); i < base+2+int(rc.params)+int(rc.inits); i++ {
		r.stack[i] = Undefined
	}
	off := r.frameDepth - r.frameBase
	if uint(off) >= uint(len(r.cur)) {
		r.seekFrameBlock()
		off = r.frameDepth - r.frameBase
	}
	r.frameDepth++
	if r.frameDepth > r.frameHigh {
		r.frameHigh = r.frameDepth
	}
	f := &r.cur[off]
	f.cl = cl
	f.callee = o
	f.base = base
	f.pc = 0
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
	if f.thisRef != nil || f.withScopes != nil || f.evalVars != 0 || f.native != "" || f.args != nil {
		regClearFrame(f)
	}
	f.newTarget = Undefined
	f.regKind = regFrameEnter
	if rc.args {
		f.args = kept
		p := int(rc.params)
		f.locals = r.stack[base+2 : base+2+p : base+2+p]
	}
	v, err := run(f)
	if err == errRegRestart {
		v, err = r.regRestartRun(f)
	}
	f.regKind = 0
	if len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
	}
	r.frameDepth--
	r.stackTop = saved
	if a := f.args; a != nil {
		r.argStack = r.argStack[:len(r.argStack)-len(a)]
	}
	return v, err
}

// RegLowerResult is how a call's evaluation went (RegLowerDiff).
type RegLowerResult struct {
	// Value and Err are what the call answered.
	Value Value
	Err   error
	// Skipped says why the call was made as an ordinary call, not
	// evaluated: no register code, a program LowerReg refused.
	Skipped string
	// Resumed is the register instruction the evaluator left the frame at
	// for good, which runReg went on from; "" where it ran to the end.
	Resumed string
	// Steps is how many register instructions the VM ran whole for it.
	Steps int
}

// RegLowerCall calls fn, a function of r's, with args, as a call from Go
// does, but its frame run by the slot IR's evaluator over the program
// LowerReg makes of its register code, the VM making what the evaluator
// does not (regRunner), and runReg going on where the evaluator leaves for
// good. For tests: the differential test of the register lowering
// (TestRegLowerEvaluate) compares it with an ordinary call.
func (r *Runtime) RegLowerCall(fnv Value, args []Value, budget uint64) RegLowerResult {
	defer r.hostLeave(r.hostEnter())
	var o Object
	var fd *funcData
	if fnv.IsObject() {
		o = fnv.Object()
		fd = r.objFn(o)
	}
	var c *regCode
	if fd != nil && fd.closure != nil && !fd.bound && fd.extra == nil && fd.closure.realm == r.Realm {
		if c = fd.closure.reg; c == nil {
			c = r.regOf(fd.closure)
		}
	}
	plain := func(why string) RegLowerResult {
		v, err := r.Call(fnv, Undefined, args)
		return RegLowerResult{Value: v, Err: err, Skipped: why}
	}
	if c == nil || !c.wide || c.suspends || fd.arrow || c.leaf != 0 {
		return plain("no register frame")
	}
	cl := fd.closure
	p, err := jitcompile.LowerRegInline(c.rc, cl.fn)
	if err != nil {
		return plain("refused: " + err.Error()) // noscript: the compile's own
	}
	this := Undefined
	if c.coerceThis {
		this = r.globalThis
	}
	base := r.stackTop
	if top := base + int(c.numRegs); top > r.stackEnd && !r.growStack(top) {
		return plain("no room")
	}
	m := min(int(c.params), len(args))
	window := r.stack[base : base+2+m : base+2+m]
	window[0] = Obj(o)
	window[1] = this
	copy(window[2:], args[:m])
	var res RegLowerResult
	res.Value, res.Err = r.regLowerEnter(o, cl, c, base, m, args, func(f *frame) (Value, error) {
		x := &regRunner{r: r, f: f, c: c, p: p, wb: base} // gcroot: what it names are the window's, and are taken from there again after each instruction
		slots := make([]ir.Value, p.Locals)
		x.load(slots)
		exit, err := p.EvaluateHost(slots, nil, x, 0, budget)
		res.Steps = x.steps
		switch {
		case err == errRegThrown:
			return Undefined, x.thrown
		case err != nil:
			return Undefined, err
		case exit.Kind == ir.Returned:
			return x.fromIR(exit.Value), nil
		}
		// Left for good: the frame as the state has it, runReg from its pc.
		w := regAt(c.code, int(exit.State.PC))
		res.Resumed = w.Op().String()
		if exit.Kind == ir.BudgetExit {
			res.Resumed = "budget"
		}
		x.store(slots)
		return r.runRegFor(f, c, int(exit.State.PC))
	})
	return res
}
