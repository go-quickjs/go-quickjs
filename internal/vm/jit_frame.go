//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"math/bits"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The calls of Go native code made from register code makes on its frame
// (ssa.GoHost, GoArgument, GoCells, GoClosure, GoClose), on the register
// frame: the run's own, which Go entered the code with (jitState's
// regRuns), or a native callee's, which has none of the VM's, its window at
// its context's Base. They read the window, by register.
//
// The cells of code whose captured registers are in cells of their own
// (ir.Program's Cells; the k-th captured register's the k-th cell, as ssa's
// cellIndex counts them) are: on the run's own frame, open on the window's
// registers -- the upvalues the frame's closures share, which the frame
// closes as it ends -- and for a native callee, closed cells holding the
// registers' values, which Go opens on its window if it makes the callee's
// frame (jitRegReopenCells).

// jitRegFrameRun is the register frame a call of Go on the frame made by
// the code running in ctx is made on: its frame, register code, code and
// window; ok false where ctx runs no register code.
func (r *Runtime) jitRegFrameRun(ctx *abi.Context) (run jitRegRun, level bool, ok bool) {
	s := r.jit
	idx := int(jitLevelOf(ctx).Index())
	if idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return jitRegRun{}, false, false
	}
	switch jitLevelOf(ctx).Live() {
	case 0:
		if idx < len(s.regRuns) && s.regRuns[idx].f != nil {
			rr := &s.regRuns[idx]
			if uint(rr.wb) >= uint(len(r.stack)) || uintptr(jitLevelOf(ctx).Locals()) != uintptr(unsafe.Pointer(&r.stack[rr.wb])) {
				if r.jitRegRunCallee(ctx) {
					// A native callee's words, which the run's context holds
					// at a call of Go made with no view of its level: the
					// level from its window, its header and its frame record.
					return r.jitRegFrameCallee(ctx, idx)
				}
			}
			// A derived constructor's frame's binding, which a super()
			// native code made bound in the context alone, as a closure
			// made on it shares it (jitBindThis).
			r.jitBindThis(rr.f, ctx)
			return *rr, false, true
		}
	case abi.LiveCall:
		if len(s.regRuns) == 0 || r.jitRegRootOf(idx) < 0 {
			return jitRegRun{}, false, false
		}
		var l jitRegLevel
		found := r.jitRegLevelAt(idx, &l)
		if !found {
			return jitRegRun{}, false, false
		}
		l.e.levels--
		return r.jitRegStandInRun(&l), true, true
	}
	return jitRegRun{}, false, false
}

// jitRegFrameCallee is jitRegFrameRun for the native callee whose words
// the run's context ctx, of the run in context root, holds at a call of Go
// made with no view of its level (jitRegRunCallee): the level its window,
// header and frame record name (jitRegRunTop), and the function its
// caller's call found it to be, by the caller's frame record (jitRegWalk).
// Not where the level is a generator's, whose view jitHostCall makes.
func (r *Runtime) jitRegFrameCallee(ctx *abi.Context, root int) (run jitRegRun, level bool, ok bool) {
	var l jitRegLevel
	if _, _, ok := r.jitRegRunTop(ctx, root, &l); !ok {
		return jitRegRun{}, false, false
	}
	if w, ok := r.jitRegWalk(l.wb); ok {
		if wi, ok := r.jitStackIndex(w.stack); ok {
			l.called = r.jitRegCalledBy(w.st, unsafe.Pointer(&r.stack[wi]), l.cl)
		}
	}
	r.jit.recordFrameOps++
	return r.jitRegStandInRun(&l), true, true
}

// jitRegStandInRun is the register frame a call of Go on native callee
// level l is made on: a stand-in for its frame, which has none of the
// VM's (standIn) -- its closure, function object and receiver, its window
// -- its code and its window.
func (r *Runtime) jitRegStandInRun(l *jitRegLevel) jitRegRun {
	f := r.jit.standIn()
	f.cl, f.base, f.this, f.newTarget = l.cl, l.wb+int(l.c.locals), r.stack[l.wb+1], Undefined
	f.callee = r.jitRegLevelCallee(l)
	if isClassConstructorKind(l.cl.fn.Kind) {
		// A class's constructor's, only ever constructed: its new.target,
		// which its construction or super() gave its entry, in its
		// header, read by the level itself (jitLevelHeader): the run's
		// context, every level's, holds the last construction's, a nested
		// one's.
		if p := r.jitLevelHeader(l, abi.LevelNewTarget); p != nil && *p != 0 {
			f.newTarget = Obj(Object(*p))
		}
	}
	return jitRegRun{f: f, c: l.c, e: l.e, wb: l.wb}
}

// standIn is the frame a native callee's context stands for while Go
// makes a call of Go on its level (calleeFrame), every field but those the
// caller sets -- its closure, base, receiver, new.target and function
// object -- zero, as a frame of its own: cleared whole only where a use
// left another set. A call of Go on a native callee's frame, at every
// read of arguments in Earley's variadic functions, had cleared all of it,
// its pointers of Go's with Go's write barrier, each time.
func (s *jitState) standIn() *frame {
	f := &s.calleeFrame
	if f.locals != nil || f.pc != 0 || f.regKind != 0 || f.args != nil || f.openUpvalues != nil || f.handlers != nil ||
		f.thisRef != nil || f.evalVars != 0 || f.withScopes != nil || f.native != "" || f.savedSP != 0 || f.paramsOnly || f.scope[0] != 0 {
		*f = frame{}
	}
	return f
}

// jitRegIsFrameOp reports whether ctx, making a call of Go on the frame,
// runs register code: the call is jitRegFrameOp's.
func (r *Runtime) jitRegIsFrameOp(ctx *abi.Context) bool {
	s := r.jit
	if len(s.regRuns) == 0 {
		return false
	}
	idx := int(jitLevelOf(ctx).Index())
	switch jitLevelOf(ctx).Live() {
	case 0:
		return idx < len(s.regRuns) && s.regRuns[idx].f != nil && idx < len(s.ssaCtxs) && s.ssaCtxs[idx] == ctx
	case abi.LiveCall:
		return r.jitRegRootOf(idx) >= 0
	}
	return false
}

// jitRegFrameOp makes the call of Go on the frame ctx's register code
// makes (jitRegFrameOps), and reports whether it did: what it refuses the
// code leaves to its exit there, where Go runs the register instruction
// on the frame it makes.
func (r *Runtime) jitRegFrameOp(ctx *abi.Context) bool {
	op := ssa.GoOp(ctx.GoOp & 0xff)
	// Whatever it makes may hold the frame's cells: a closure, an
	// arguments object, the frame (jitCellsHeld). ssa.GoArgument only reads
	// an argument or its length and creates nothing.
	if op != ssa.GoArgument {
		jitCellsHeld(ctx)
	}
	run, level, ok := r.jitRegFrameRun(ctx)
	if !ok || run.e == nil || run.e.p == nil {
		return false
	}
	f, c, wb := run.f, run.c, run.wb
	keep := func(v Value) { *jitGoKept(ctx) = v }
	switch op {
	case ssa.GoHost:
		rpc := int(ctx.ExitPC)
		if rpc >= len(c.rc.Code) {
			return false
		}
		switch w := regAt(c.code, rpc); w.Op() {
		case bytecode.RNewTarget:
			keep(f.newTarget)
		case bytecode.RRestParam:
			// The frame's arguments past the parameters -- a native
			// callee's, those its call wrote to its context (ssa.CallSite's
			// FrameArgs) -- copied.
			args, ok := r.jitRegFrameArgs(ctx, f, c, level)
			if !ok {
				return false
			}
			var rest []Value
			if i := int(w.B()); i < len(args) {
				rest = args[i:]
			}
			keep(Obj(r.newArrayFrom(rest)))
		case bytecode.RArguments:
			// The arguments object, of the arguments the frame kept, or a
			// native callee's call wrote to its context, as the stack
			// form's: a mapped one's aliases no parameter, as a
			// function's code that makes one where it would is not
			// compiled (compile's argumentsOwn).
			args, ok := r.jitRegFrameArgs(ctx, f, c, level)
			if !ok || f.cl.fn.MappedArguments && f.cl.fn.ParamCount > 0 || f.cl.fn.MappedArguments && f.callee == 0 {
				return false
			}
			keep(Obj(r.newArgumentsObject(&frame{cl: f.cl, callee: f.callee, args: args})))
		default:
			return false
		}
		return true
	case ssa.GoArgument:
		// A native callee's, which its call gave it (ssa.CallSite's
		// FrameArgs).
		args, ok := r.jitRegFrameArgs(ctx, f, c, level)
		if !ok {
			return false
		}
		v, ok := r.jitArgumentOf(ctx, args, f.cl.fn)
		if ok {
			keep(v)
		}
		return ok
	case ssa.GoCells:
		if ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoClosurePool {
			r.jitRefillCells(*(**abi.ObjectPool)(unsafe.Pointer(&ctx.GoArgs[0].Ref)))
		}
		// A frame a native call entered with its parameters alone
		// (jitLevelCompact) as a native callee's: its cells closed, no
		// upvalue opened on a register it has no slot for.
		return r.jitRegMakeCells(ctx, f, run.e, wb, level || jitLevelCompact(ctx, run.e))
	case ssa.GoClosure, ssa.GoClose:
		if ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoClosurePool {
			if pool := *(**abi.ObjectPool)(unsafe.Pointer(&ctx.GoArgs[0].Ref)); pool.Cells != 0 {
				r.jitRefillCells(pool)
			} else {
				r.jitRefillPool(pool)
			}
		}
		if r.jitHeaderRef(ctx, abi.LevelCells) == nil {
			// Code whose captured registers are the frame's own slots,
			// which closures' upvalues are open on: the run's own frame's
			// closure_w or close_regs, as the interpreter makes it there;
			// on a native callee's level, a closure that captures none of
			// them.
			// So too on a frame a native call entered with its parameters
			// alone (jitLevelCompact), which has no register past them for
			// the interpreter's handler to run on.
			if level || jitLevelCompact(ctx, run.e) {
				return r.jitRegLevelClosure(ctx, f, c, wb)
			}
			return r.jitRegFrameWhole(ctx, f, c, wb)
		}
		return r.jitRegCellsClosure(ctx, f, c, run.e, wb, level, int(ctx.GoOp>>abi.GoOpIndexShift))
	}
	return false
}

// jitRegFrameArgs is the arguments of the frame f, of register code c, a
// call of Go on which ctx makes: its own, or, for a native callee's level,
// those its call wrote to its context (ssa.CallSite's FrameArgs) -- false
// for one whose call keeps none.
func (r *Runtime) jitRegFrameArgs(ctx *abi.Context, f *frame, c *regCode, level bool) ([]Value, bool) {
	if !level {
		return f.args, true
	}
	if !c.args {
		return nil, false
	}
	if jitLevelOf(ctx).Live() == 0 {
		// The run's context, holding the callee's words with no view of
		// its level (jitRegRunCallee): its frame's argument area alone
		// (jitArgArea). The context's Args are those of whatever call
		// wrote them last, any level's.
		return r.jitArgArea(ctx)
	}
	if ctx.Argc > uint64(len(ctx.Args)) {
		return nil, false
	}
	return r.jitContextArgs(ctx), true
}

// jitRegFrameWhole makes closure_w or close_regs at ctx's register pc on
// f's registers, a window at wb, by the interpreter's handler (regWhole),
// for native code whose captured registers are the frame's slots: a
// closure captures the upvalues open on them, and a scope's end closes
// them, the values staying in the slots native code reads. The closure,
// which the handler writes to its register, goes to the call's keep cell,
// the register put back: native code keeps values in the frame's
// registers as it found them. Neither throws.
func (r *Runtime) jitRegFrameWhole(ctx *abi.Context, f *frame, c *regCode, wb int) bool {
	rpc := int(ctx.ExitPC)
	if rpc >= len(c.rc.Code) {
		return false
	}
	w := regAt(c.code, rpc)
	switch w.Op() {
	case bytecode.RClosureW:
		a := wb + int(w.A())
		saved := r.stack[a]
		// Whatever the slot held goes back to it, past a collection too.
		sc := r.heap.OpenHandleScope()
		defer r.heap.CloseHandleScope(sc)
		r.heap.PinValue(saved.HeapValue())
		if _, _, err := r.regWhole(f, c, wb, rpc); err != nil {
			return false
		}
		keepClosure(ctx, r.stack[a])
		r.stack[a] = saved
		r.jitSetHeader(ctx, abi.LevelOpen, uint64(len(f.openUpvalues)))
		return true
	case bytecode.RCloseRegs:
		if _, _, err := r.regWhole(f, c, wb, rpc); err != nil {
			return false
		}
		r.jitSetHeader(ctx, abi.LevelOpen, uint64(len(f.openUpvalues)))
		return true
	}
	return false
}

// jitRegLevelClosure is closure_w at ctx's register pc on a native callee's
// level, f its stand-in and wb its window, for code whose captured
// registers are the window's slots, where native code makes none -- its
// pool run out, or none given: a closure that captures none of them -- its
// upvalues its maker's own, or none, as an arrow a callback is made of so
// often has -- which Go makes as the interpreter does. It shares no
// register, so that no upvalue is opened on a window no frame of the VM's
// closes. One that captures a register, or reads what the stand-in has
// not of its maker (jitNeedsMaker), or a derived constructor's arrow made
// before super() bound its this, is left to the exit, where Go makes the
// level's frame.
func (r *Runtime) jitRegLevelClosure(ctx *abi.Context, f *frame, c *regCode, wb int) bool {
	rpc := int(ctx.ExitPC)
	if ssa.GoOp(ctx.GoOp&0xff) != ssa.GoClosure || rpc >= len(c.rc.Code) {
		return false
	}
	w := regAt(c.code, rpc)
	if w.Op() != bytecode.RClosureW || int(w.BC()) >= len(f.cl.consts) {
		return false
	}
	tmpl := f.cl.consts[w.BC()]
	t := r.templateOf(tmpl)
	if t == nil || r.jitNeedsMaker(tmpl) {
		return false
	}
	for _, u := range t.fn.Upvalues {
		if u.FromParent {
			return false
		}
	}
	f.this = r.stack[wb+1]
	if f.cl.fn.Kind == bytecode.KindDerivedConstructor && t.fn.Kind == bytecode.KindArrow {
		this, _ := r.jitHeaderValue(ctx, abi.LevelThisNum)
		if this.IsUninitialized() {
			return false
		}
		f.this = this
	}
	keepClosure(ctx, Obj(r.regMadeClosure(r.newClosureIn(f, tmpl, nil))))
	return true
}

// jitRegCapturedRegsInto appends the registers of p closures capture
// (ir.Program's Captured) to dst, in the order of their cells.
func jitRegCapturedRegsInto(p []bool, dst []int) []int {
	for reg, c := range p {
		if c {
			dst = append(dst, reg)
		}
	}
	return dst
}

// capturedRegs are the registers of e's program closures capture, in the
// order of their cells, and each register's cell among them, -1 for one
// none captures; nil where they capture none. Kept: asked at each closure
// and each scope's end Go makes for the code and at each instruction it
// runs whole on the frame, found again in the program's registers each
// time, making a class had cost more in a function of many.
func (e *jitRegEntry) capturedRegs() (regs, cellAt []int32) {
	if e.captured == nil && len(e.p.Captured) != 0 {
		e.cellAt = make([]int32, len(e.p.Captured))
		for reg, c := range e.p.Captured {
			e.cellAt[reg] = -1
			if c {
				e.cellAt[reg] = int32(len(e.captured))
				e.captured = append(e.captured, int32(reg))
			}
		}
	}
	return e.captured, e.cellAt
}

// jitLevelCompact reports whether the frame of the level ctx runs, of e's
// code, is one a native call entered with its window's parameters alone
// (mir's callEntry, ssa.Func's ParamsOnly): its registers past them have
// no slot, its operands past the parameters and the scratch slots
// (abi.Context's Stack) rather than past every register. A frame Go
// entered has every register; so has a generator's, its own values.
func jitLevelCompact(ctx *abi.Context, e *jitRegEntry) bool {
	compact := jitLevelCompactOf(ctx, e)
	if verifyWindows && !compact && e != nil && e.p != nil && e.code != nil &&
		jit.Compact(e.code.Frame(), jitLevelOf(ctx).Locals(), jitLevelOf(ctx).Stack()) {
		// An exit goes by where the operands are, and would lay every
		// register over what the code keeps there.
		panic("vm: a compact frame taken for one with every register")
	}
	return compact
}

// jitLevelCompactOf is jitLevelCompact's answer, which that checks against
// the exits' (jit.Compact) in the verifier's build. The place of the
// operands alone does not tell: a call that gave as many arguments as the
// code has registers past its parameters has its operands where a frame
// with every register has them, and the header's mark says which it is.
func jitLevelCompactOf(ctx *abi.Context, e *jitRegEntry) bool {
	if e == nil || e.p == nil {
		return false
	}
	params := e.p.ParamBase + e.p.Params
	if e.p.FrameArgs && e.code != nil {
		// Code that keeps its arguments lays as many as the call gave,
		// abi.MaxGoArgs at most, past the registers a native call
		// entered it with (mir's argsEntry; abi.ExitFrame's CallRegs),
		// its operands' first past them, their count in its header: a
		// native call's frame whose operands are there, but for one with
		// every register and no area, which Go's entry lays too.
		fr := e.code.Frame()
		if fr == nil {
			return false
		}
		// Its operands' first where an area of a arguments puts it -- no
		// pointer made of a place not yet known to be the frame's, the
		// stack's end maybe past it (an expanded frame's, or Go's) -- then
		// its header's mark (jitHeaderIn: or the copy an expansion kept),
		// within the VM's stack, to say which it is, the place checked
		// against the header's count in the verifier's build.
		vs := unsafe.Sizeof(Value(0))
		locals, stack := uintptr(jitLevelOf(ctx).Locals()), uintptr(jitLevelOf(ctx).Stack())
		regs := int(fr.CallRegs)
		if stack < locals+uintptr(regs+e.scratch)*vs || (stack-locals)%vs != 0 {
			return false
		}
		a := int((stack-locals)/vs) - regs - e.scratch
		if a > abi.MaxGoArgs || regs == e.p.Regs && a == 0 {
			return false
		}
		r := (*Runtime)(ctx.Host)
		if r == nil || len(r.stack) == 0 {
			return false
		}
		lo, hi := uintptr(unsafe.Pointer(&r.stack[0])), uintptr(unsafe.Pointer(&r.stack[len(r.stack)-1]))
		for _, w := range [2]abi.LevelWord{abi.LevelArgc, abi.LevelArgcRef} {
			if slot := fr.Header[w]; slot < 0 || !jitExpanded(ctx, fr) && (stack+uintptr(slot)*vs < lo || stack+uintptr(slot)*vs > hi) {
				return false
			}
		}
		n, mark := jitHeaderIn(ctx, fr, abi.LevelArgc), jitHeaderIn(ctx, fr, abi.LevelArgcRef)
		if n == nil || mark == nil {
			return false
		}
		// The mark says which: nil where a native call entered the code
		// (mir's argsEntry), jitNoArgArea where Go laid the frame whole
		// (jitRegContextFor) or expanded it (jitRegExpanded). The count
		// alone does not: a call that gave as many arguments as the code
		// has registers past its parameters has its operands where a frame
		// with every register has them.
		compact := *(*unsafe.Pointer)(unsafe.Pointer(mark)) != unsafe.Pointer(&jitNoArgArea)
		if verifyWindows && compact && min(int(*n), abi.MaxGoArgs) != a {
			panic("vm: a frame a native call entered has its operands past another count of arguments")
		}
		if verifyWindows && !compact && a != e.p.Regs-regs {
			panic("vm: a frame Go laid whole has its operands short of its registers")
		}
		return compact
	}
	return params < e.p.Regs && uintptr(jitLevelOf(ctx).Stack()) == uintptr(jitLevelOf(ctx).Locals())+uintptr(params+e.scratch)*unsafe.Sizeof(Value(0))
}

// jitCellsOnRegisters panics, in the verifier's build, where a captured
// register of e's code, its frame on the window at wb left to the
// interpreter in ctx, has a cell in the level's header that is not open on
// the register: the interpreter would write the register and the closures
// made before the exit read the cell.
func (r *Runtime) jitCellsOnRegisters(e *jitRegEntry, wb int, ctx *abi.Context) {
	if e == nil || e.p == nil {
		return
	}
	regs := jitRegCapturedRegsInto(e.p.Captured, nil)
	if len(regs) == 0 {
		return
	}
	p := r.jitHeaderRef(ctx, abi.LevelCells)
	if p == nil {
		return
	}
	cells := unsafe.Slice((*upvalue)(p), len(regs))
	for k, reg := range regs {
		if wb+reg < len(r.stack) && cells[k] != 0 && r.upvalSlotPtr(cells[k]) != &r.stack[wb+reg] {
			panic("vm: a frame left to the interpreter with a captured register's cell not on it")
		}
	}
}

// jitNoArgArea is what abi.LevelArgcRef holds, its address, in the header
// of a frame Go entered: that frame has no argument area, every register
// in its place, whatever its count says (jitLevelCompact). A native call's
// entry writes 0 there.
var jitNoArgArea byte

// jitRegExpanded readies the frame of the level ctx runs, of e's code, its
// window at wb, for Go to run once Go has written it (jit.ApplyExit,
// jit.ExpandCall): a frame a native call entered with its parameters alone
// (jitLevelCompact) made a frame with every register -- its operands' first
// where a frame Go enters has them (abi.Context's Stack) -- and the VM's
// stack's top past its registers, scratch slots and the rest, as Go's entry
// puts it.
func (r *Runtime) jitRegExpanded(ctx *abi.Context, e *jitRegEntry, wb int) {
	p := e.p
	if !jitLevelCompact(ctx, e) {
		return
	}
	if jitExpandHook != nil {
		jitExpandHook(ctx)
	}
	if at := wb + p.Regs + e.scratch; at < len(r.stack) {
		jitLevelOf(ctx).SetStack(unsafe.Pointer(&r.stack[at]))
	}
	if need := wb + p.Regs + e.scratch + e.frameEnd(); need > r.stackTop && need <= len(r.stack) {
		r.stackTop, r.stackHigh = need, max(r.stackHigh, need)
	}
	if fr := e.code.Frame(); fr != nil && fr.Header[abi.LevelArgcRef] >= 0 && jitExpanded(ctx, fr) {
		// Code that keeps its arguments: its header, the copy the
		// expansion kept (which jitHeaderIn reads while jitExpanded),
		// marked as a frame Go entered marks it, with every register and
		// no argument area (jitNoArgArea), which every reader of the
		// area (jitArgArea, jitLevelArgs, jitBridgeArgs, the forwards)
		// refuses past an expansion anyway.
		// Where the call gave as many arguments as the code has
		// registers past its parameters, the operands of a compact frame
		// are where a full one has them, and the count and the mark the
		// native call's entry wrote would read compact
		// (jitLevelCompactOf): Go would keep the cells of the frame's
		// captured registers closed (jitRegUnwindLevelsTo,
		// jitRegTopBegin) on a frame whose every register it has
		// written.
		ctx.Ins().Kept.Refs[abi.LevelArgcRef] = unsafe.Pointer(&jitNoArgArea)
	}
	if verifyWindows && jitLevelCompactOf(ctx, e) {
		// Made a frame with every register, it is read as one: by its
		// operands' place, and where that cannot tell, by its header.
		panic("vm: a frame Go expanded taken for a compact one")
	}
}

// jitExpandHook, which the package's tests set, is told of each frame
// jitRegExpanded moves the operands of: its header must have been kept
// (abi.HeaderKept) before the interpreter's frame was laid over it.
var jitExpandHook func(ctx *abi.Context)

// jitRegMakeCells makes, at an entry of e's code, whose captured registers
// are in cells of their own, those cells (abi.Context's Cells): on the
// run's own frame f, open on the window's registers at wb, those its
// closures opened before among them; for a native callee's, level, closed,
// each holding its register's value.
func (r *Runtime) jitRegMakeCells(ctx *abi.Context, f *frame, e *jitRegEntry, wb int, level bool) bool {
	regs, _ := e.capturedRegs()
	if len(regs) == 0 || wb+e.p.Regs > len(r.stack) {
		return false
	}
	cells := make([]upvalue, len(regs))
	r.jitPinCellsSlab(cells, nil)
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	params := e.p.ParamBase + e.p.Params
	for k, reg := range regs {
		reg := int(reg)
		slotIdx := wb + reg
		if level {
			// At the level's start: a register past its parameters is
			// undefined, which the frame a native call entered has no slot
			// for (jitLevelCompact).
			v := Undefined
			if reg < params || !jitLevelCompact(ctx, e) {
				v = r.stack[slotIdx]
			}
			u := r.newClosedUpval(v)
			r.heap.PinRef(heap.Ref(u))
			cells[k] = u
			continue
		}
		u := r.openOn(f, &r.stack[slotIdx])
		if u == 0 {
			u = r.newOpenUpval(slotIdx)
			f.openUpvalues = append(f.openUpvalues, u)
		}
		r.heap.PinRef(heap.Ref(u))
		cells[k] = u
	}
	r.jitSetHeaderRef(ctx, abi.LevelCells, unsafe.Pointer(unsafe.SliceData(cells)))
	jitCellsHeld(ctx)
	if !level {
		r.jitSetHeader(ctx, abi.LevelOpen, uint64(len(f.openUpvalues)))
	}
	return true
}

// jitRegCellsClosure is GoClosure and GoClose for register code whose
// captured registers are in cells of their own: closure_w's closure of
// constant i, capturing the cells, as regClosure makes it; or close_regs of
// its B registers from register i, whose captured registers take fresh
// cells holding what they hold -- open on the window's registers on the
// run's own frame, the old ones closed -- as mir's cellsClose takes them
// natively.
func (r *Runtime) jitRegCellsClosure(ctx *abi.Context, f *frame, c *regCode, e *jitRegEntry, wb int, level bool, i int) bool {
	jitCellsHeld(ctx)
	regs, cellAt := e.capturedRegs()
	cells := unsafe.Slice((*upvalue)(r.jitHeaderRef(ctx, abi.LevelCells)), len(regs))
	if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoClose {
		// A frame a native call entered with its parameters alone, which
		// Go has made the run's own since, has no register to open a cell
		// on: its cells are closed ones, as a level's are.
		closed := level || jitLevelCompact(ctx, e)
		// Its registers, close_regs's: no other is closed.
		rpc := int(ctx.ExitPC)
		if rpc >= len(c.rc.Code) {
			return false
		}
		w := regAt(c.code, rpc)
		end := i + int(w.B())
		if w.Op() != bytecode.RCloseRegs || int(w.A()) != i || end > e.p.Regs {
			return false
		}
		if !closed && len(f.openUpvalues) != 0 {
			r.regCloseRegs(f, regWindow(r.stack, wb), i, end-i)
		}
		for reg := i; reg < min(end, len(cellAt)); reg++ {
			k := cellAt[reg]
			if k < 0 {
				continue
			}
			v := r.getUpval(cells[k])
			if closed {
				cells[k] = r.newClosedUpval(v)
				continue
			}
			r.stack[wb+reg] = v
			u := r.newOpenUpval(wb + reg)
			f.openUpvalues = append(f.openUpvalues, u)
			cells[k] = u
		}
		if !level {
			r.jitSetHeader(ctx, abi.LevelOpen, uint64(len(f.openUpvalues)))
		}
		return true
	}
	rpc := int(ctx.ExitPC)
	if rpc >= len(c.rc.Code) || i >= len(f.cl.consts) || i >= len(c.rc.Caps) {
		return false
	}
	tmpl := f.cl.consts[i]
	t := r.templateOf(tmpl)
	if t == nil {
		return false
	}
	// What an arrow captures of this is the window's register 1, as
	// regClosure has it -- but on a native callee's level of a derived
	// constructor, whose stand-in frame has no binding to share, its
	// context's This, which a super() bound, an arrow made before one, or
	// one that reads what its maker's frame has of its own (new.target,
	// super), left to the frame Go makes of the level at the exit.
	f.this = r.stack[wb+1]
	if level && f.cl.fn.Kind == bytecode.KindDerivedConstructor && t.fn.Kind == bytecode.KindArrow {
		this, _ := r.jitHeaderValue(ctx, abi.LevelThisNum)
		if this.IsUninitialized() || r.jitNeedsMaker(tmpl) {
			return false
		}
		f.this = this
	}
	caps := c.rc.Caps[i]
	if level && r.jitNeedsMaker(tmpl) {
		// What it reads of its maker's frame -- new.target, the arguments
		// -- the stand-in has not: left to the frame Go makes at the exit.
		return false
	}
	// The closure takes the context's cells, those its by-value captures'
	// values are in too: what it takes by value is never assigned once it
	// is made (bytecode's UpvalueDesc's ByValue), so the cell it shares
	// holds its value as a copy would. The window's registers, which the
	// code does not keep -- a cell native code took at a scope's end (mir's
	// cellsClose) is open on none until the exit -- are not read: left to
	// an exit, AWFY NBody's advance, a native callee, left native code at
	// its forEach's arrow at every call. On the run's own frame, a closure
	// made by value from them, its other captures given upvalues opened on
	// the window's registers, had not shared the cells native code went on
	// assigning, and an upvalue left open on a register a later entry took
	// for the register's cell (jitRegMakeCells): two iterations' closures
	// shared a let.
	ups := t.fn.Upvalues
	for k, u := range ups {
		if u.FromParent && (k >= len(caps) || int(caps[k]) >= len(cellAt) || cellAt[caps[k]] < 0) {
			return false
		}
	}
	o, fd, captured := r.newFunction(f, t)
	for k, u := range ups {
		if u.FromParent {
			captured[k] = cells[cellAt[caps[k]]]
		} else {
			captured[k] = r.captures(f.callee)[u.Index]
		}
	}
	keepClosure(ctx, Obj(r.regMadeClosure(r.finishClosure(f, t, o, fd))))
	if !level {
		r.jitSetHeader(ctx, abi.LevelOpen, uint64(len(f.openUpvalues)))
	}
	return true
}

// keepClosure writes v, a closure made for native code, to the call's keep
// cell.
func keepClosure(ctx *abi.Context, v Value) {
	*jitGoKept(ctx) = v
}

// jitRegReopenCells gives f, the frame of a register function whose
// captured registers are in cells of their own (abi.Context's Cells), its
// window at wb, those cells: each register's value in the window, its cell
// open on it, the frame's to close as it ends; and, the run's own frame's
// (run), the upvalues it kept open that are no longer on its window's
// registers -- cells native code closed at a scope's end -- the frame's no
// more.
func (r *Runtime) jitRegReopenCells(f *frame, e *jitRegEntry, wb int, ctx *abi.Context, run bool) {
	jitCellsHeld(ctx)
	if r.jitHeaderRef(ctx, abi.LevelCells) == nil || e == nil || e.p == nil || wb+e.p.Regs > len(r.stack) {
		return
	}
	if run {
		kept := f.openUpvalues[:0]
		for _, u := range f.openUpvalues {
			if !r.upvalIsOpen(u) {
				continue
			}
			if idx, ok := r.stackSlotIndex(r.upvalSlotPtr(u)); ok && idx >= wb && idx < wb+e.p.Regs {
				kept = append(kept, u)
			}
		}
		clear(f.openUpvalues[len(kept):])
		f.openUpvalues = kept
	}
	regs, _ := e.capturedRegs()
	cells := unsafe.Slice((*upvalue)(r.jitHeaderRef(ctx, abi.LevelCells)), len(regs))
	for k, reg := range regs {
		slotIdx := wb + int(reg)
		if u := cells[k]; !r.upvalPointsToSlot(u, slotIdx) {
			r.stack[slotIdx] = r.getUpval(u)
			ch := r.heap.CellHeader(heap.Ref(u))
			ch.Aux16 |= heap.CellOpen
			ch.Aux32 = uint32(r.heapStack.SlotRef(uint32(slotIdx)))
			ch.Value = heap.Undefined
			f.openUpvalues = append(f.openUpvalues, u)
		}
	}
	r.jitSetHeader(ctx, abi.LevelOpen, uint64(len(f.openUpvalues)))
}

// jitArgumentOf is GoArgument's answer of args, the arguments of a frame
// of fn: their count, or the argument the call's key names, or undefined
// for an index past them that nothing up the object's chain has, where no
// arguments object is made and no parameter a mapped one would alias is in
// play; where the object is made, what the interpreter's read of it reads
// with nothing run (jitArgumentMade) -- or false.
func (r *Runtime) jitArgumentOf(ctx *abi.Context, args []Value, fn *bytecode.Function) (Value, bool) {
	if ctx.GoOp>>abi.GoOpArgcShift&0xff == 1 {
		if o := jitGoArg(ctx, 0); o.IsObject() {
			return r.jitArgumentMade(o, Undefined, true)
		}
		return Int(len(args)), true
	}
	k := jitGoArg(ctx, 0)
	if o := jitGoArg(ctx, 1); o.IsObject() {
		return r.jitArgumentMade(o, k, false)
	}
	if !k.IsNumber() {
		return Undefined, false
	}
	kn := k.Number()
	if i := uint32(kn); float64(i) == kn && uint(i) < uint(len(args)) {
		if n := int(ctx.GoOp>>abi.GoOpArgcShift&0xff) - 2; uint(i) < uint(n) && mapsArgument(fn, int(i)) {
			// The parameter the mapped object would alias, as the code has
			// it now (ir.Program's ArgumentParams): one it, or a closure,
			// assigned. A parameter neither assigns is its argument as
			// passed.
			return jitGoArg(ctx, 2+int(i)), true
		}
		return args[i], true
	} else if float64(i) == kn && i != math.MaxUint32 && r.jitElemAbsent(r.proto.object, kn) {
		// Past the arguments: the object, made, would have no element
		// there, and nothing up its chain -- the realm's Object.prototype,
		// the object's until one is made and given another -- has one,
		// asked at each read, so that an element put on the prototype
		// later is found. As V8 loads an index past an object's elements
		// as undefined under its NoElementsProtector, the receiver's
		// prototype the initial Object.prototype (ic.cc's
		// AllowConvertHoleElementToUndefined, KeyedAccessLoadMode's
		// kHandleOOB). Refused, such a read had left native code at each
		// call, the interpreter making the object to read it.
		return Undefined, true
	}
	return Undefined, false
}

// jitArgumentMade is arguments[k], or with length arguments.length, of o,
// the arguments object the frame has made, as the interpreter's
// args_index and args_len read it (getIndexed, getValueProp) where that
// runs nothing: an unmapped object's element there, dense and no hole --
// one frozen, sealed or given attributes for its elements has them in its
// table, none dense (jitArgsElemReadable) -- or its own length, a data
// property; false for any other, which Go reads after an exit. A mapped
// object's elements alias the frame's parameters, which the registers
// hold. Refused whenever the object was made, such a read had left
// native code at each call: a strict function storing into its arguments
// and reading them back, found slow at its entries.
func (r *Runtime) jitArgumentMade(o, k Value, length bool) (Value, bool) {
	obj := o.Object()
	if r.objClass(obj) != ClassArguments {
		return Undefined, false
	}
	if !length {
		if !r.jitArgsElemReadable(o, k) {
			return Undefined, false
		}
		return r.objElems(obj)[uint32(k.Number())], true
	}
	i := r.objFindOwn(obj, atomLength)
	if i < 0 || r.objShape(obj).keys[i].flags&(propAccessor|propDeleted|propPrivate|propUninit) != 0 {
		return Undefined, false
	}
	return r.objValAt(obj, int(i)), true
}

// jitRegClearDead writes undefined to the registers of the window at wb
// that are dead at the program's instruction ipc, where Go enters e's code
// on c's frame -- not the function's or the receiver's, nor a parameter,
// which an arguments object may alias and legacy reflection reads, nor
// one a closure captures, nor any of a suspending function's, whose
// generator keeps its own copy of the frame -- before native code runs
// there. Native code loads the registers live at its entry and writes the
// frame again only at its exits, whose records write the registers live
// there; a dead one's slot is no value of the frame's any more, but the
// collector scans the VM's stack whole: what the interpreter had left in
// it -- a call's window, a temporary -- stayed reachable for as long as
// native code ran, a loop's 16 MB array that its push had made through a
// call window kept alive past every growth after it. Native code never
// reads such a slot -- it loads none it was not entered with -- and the
// interpreter writes one before it reads it, as liveness says. Typed
// code's raw slots are left as they are.
func (r *Runtime) jitRegClearDead(c *regCode, e *jitRegEntry, wb, ipc int) {
	p := e.p
	if c.suspends || p.Live == nil || p.Kinds != nil || wb < 0 {
		return
	}
	end := min(p.Regs, p.Live.N, len(r.stack)-wb)
	// The liveness asked once for the 64 registers of a word, not for each:
	// in a large frame each asking goes down the set's tree (ir.Liveness).
	first := 2 + int(c.params)
	for w := first >> 6; w<<6 < end; w++ {
		dead := ^p.Live.Word(ipc, w)
		if w == first>>6 {
			dead &= ^uint64(0) << (first & 63)
		}
		for ; dead != 0; dead &= dead - 1 {
			reg := w<<6 + bits.TrailingZeros64(dead)
			if reg >= end {
				return
			}
			if v := &r.stack[wb+reg]; !v.IsUndefined() && !p.IsCaptured(reg) {
				*v = Undefined
			}
		}
	}
}

// jitRegRehome brings the frame of ctx's code up to date at a poll of a
// loop's back edge that it goes on after, where the code described what
// Go may write there (abi.Rehome, jit.Rehome): each register given the
// value the loop's header has in it, where native code reads nothing of
// what it held. Native code writes the frame only at its exits, and keeps
// a reference in the slot that held it at its entry: a loop that
// reassigns a register -- array_push_1m's a = [] -- kept the entry's
// object there, unreachable from anything the loop reads, until the loop
// ended, its 16 MB array alive past the next one's every growth. The
// run's own frame only, not a native callee's, nor a suspending
// function's, whose generator keeps its own copy of the frame.
//
// At every jitRehomeEvery'th of the runtime's polls that may: a poll
// comes every thousand back edges or so, and a frame brought up to date
// at each cost a loop of a few nanoseconds a turn -- forEach's callback
// loop, array_for_of -- a twelfth of its time; one at every sixteenth
// leaves a stale reference in the frame for at most sixteen budgets'
// run, tens of microseconds in a tight loop, far less than the
// collector's cycles, which allocation, not polls, paces.
func (r *Runtime) jitRegRehome(ctx *abi.Context) {
	s := r.jit
	st := jitGoCallState(ctx)
	h := (*abi.Rehome)(nil)
	if st != nil {
		h = st.Rehome
	}
	if h != nil && s.rehomeDue > 0 {
		s.rehomeDue--
	} else if h != nil && !r.jitTest.noRehome && jitLevelOf(ctx).Live() == 0 {
		s.rehomeDue = jitRehomeEvery - 1
		if r.jitTest.rehomeEvery != 0 {
			s.rehomeDue = r.jitTest.rehomeEvery - 1
		}
		if idx := int(jitLevelOf(ctx).Index()); idx < len(s.regRuns) && s.regRuns[idx].f != nil && s.ssaCtxs[idx] == ctx && s.regRuns[idx].c != nil && !s.regRuns[idx].c.suspends &&
			!r.jitRegRunCallee(ctx) && !jitLevelCompact(ctx, s.regRuns[idx].e) {
			// The run's own level, not a native callee whose words its
			// context holds (jitRegRunCallee); not a frame a native call
			// entered, which, as a native callee's, is brought up to date
			// by no poll.
			s.rehomed += uint64(jit.Rehome(ctx, h))
		}
	}
	if hook := r.jitTest.pollMade; hook != nil {
		hook(h != nil)
	}
}

// jitRehomeEvery is how many of a runtime's polls that may bring a frame
// up to date make one that does (jitRegRehome).
const jitRehomeEvery = 16
