package vm

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// reg_run_call_enter.go's after regEnterW, from a direct call's frame on
// (regDirect, regNative, regLeafRun), in a file of its own after the layout
// lock's pad LR (reg_run_call_l_layoutpad.go), so that regEnterW's test of
// the JIT's entry, with the JIT built in, moves none of it
// (docs/optimizing.md, "The layout lock").

// regDirect is callDirect's call of a function regPlan has given its
// register code of the form's own layout: its window is made at the top of
// the stack and run there. callDirect has counted the call.
func (r *Runtime) regDirect(o Object, fd *funcData, c *regCode, this Value, args []Value) (Value, error) {
	if regReportOn {
		regNoteCross(regCrossDirect, c.fn, "")
	}
	// A body answered without a frame is answered here, as callDirect
	// answers one without register code and rhCallW one a register call
	// makes: a built-in's callback is most often such a body.
	// Not at the depth limit, where the call is refused as one with a frame
	// is, and as a kept callback is (regCallback's call): one depth has one
	// answer, whichever way the callback's calls go.
	if r.frameDepth >= r.maxFrames {
		return Undefined, r.throwRangeError("maximum call stack size exceeded")
	}
	switch c.leaf {
	case regLeafArg:
		if p := int(c.leafArg); p < len(args) {
			return args[p], nil
		}
		return Undefined, nil
	case regLeafConst:
		return c.leafVal, nil
	case regLeafCode:
		// The parameters' arguments in a window at the top of the stack,
		// the rest of them unread; the body reads neither its callee's
		// register nor its this's (regLeafLen).
		m := min(int(c.params), len(args))
		if base := r.stackTop; base+2+m <= len(r.stack) {
			w := r.stack[base+2 : base+2+m : base+2+m]
			for i, a := range args[:m] {
				w[i] = a
			}
			if v, ok := r.regLeafRun(o, fd.closure, c, base, m); ok {
				return v, nil
			}
		}
	case regLeafPure:
		if fd.closure.pureMiss < pureMissLimit {
			if v, ok := r.pureCall(o, fd, this, args); ok {
				return v, nil
			}
		}
	case regLeafThis:
		if this.IsObject() {
			if v, ok := r.leafCall(fd.closure, this.Object(), args); ok {
				return v, nil
			}
		}
	}
	if fd.arrow {
		this = r.arrowThis(o)
	} else if c.coerceThis && !this.IsObject() {
		if !this.IsNullish() {
			// The this made an object as runFD makes it.
			v, err, _ := r.regRunFDHolding(fd.closure, this, args, Undefined, o, fd)
			return v, err
		}
		this = r.globalThis
	}
	base := r.stackTop
	if top := base + int(c.numRegs); (top > r.stackEnd || r.frameDepth >= r.maxFrames) && !r.frameRoom(top) {
		// Asked before the window is written, which only a frame's entry
		// raises the high water past.
		return Undefined, r.throwRangeError("maximum call stack size exceeded")
	}
	m := min(int(c.params), len(args))
	w := r.stack[base : base+2+m : base+2+m]
	w[0] = Obj(o)
	w[1] = this
	for i, a := range args[:m] {
		w[2+i] = a
	}
	if c.fn.HasTailCall {
		return r.regDirectTail(o, fd.closure, c, base, m, args)
	}
	if r.nodeQuirks {
		// f.arguments reads the arguments as the built-in passed them.
		return r.regDirectLegacy(o, fd.closure, c, base, m, args)
	}
	return r.regEnterHolding(o, fd.closure, c, base, m, args)
}

// regNative is call_w's call of the built-in o a site has cached, made as
// callDirect makes one: Math's functions, push and pop and the native
// leaves answered without a frame where their checks pass, anything else
// with the built-in's frame. Its value goes to R[B].
func (r *Runtime) regNative(o Object, w bytecode.RInstr, wb int) error {
	base := wb + int(w.A())
	args := r.stack[base+2 : base+2+int(w.X())]
	this := Undefined
	if w.Op().MethodCall() {
		this = r.stack[base+1]
	}
	fd := r.objFn(o)
	v, ok := Undefined, false
	if fd.mathOp != 0 {
		v, ok = r.mathCall(fd.mathOp, args)
	} else if op := fd.elemOp; op >= elemNativeFirst {
		if r.meter == nil && leafChecks[op](r, this, args) {
			var err error
			v, err = r.callNative(fd, this, args)
			ok = err == nil
		}
	} else if op != 0 {
		v, ok = r.pureElemOp(op, this, args, true)
	}
	if !ok {
		if r.interruptCounter--; r.interruptCounter <= 0 {
			if err := r.checkInterruptCall(o, this, args, Undefined); err != nil {
				return err
			}
		}
		if err := r.nativeFrame(o, fd, this, args, Undefined); err != nil {
			return err
		}
		b := r.below
		if fd.planned {
			r.sayHost(o)
		}
		var err error
		v, err = r.callNative(fd, this, args)
		r.below = b // as regHost
		r.frameDepth--
		if r.meter != nil && err == nil {
			err = r.chargeResult(v)
		}
		if err != nil {
			return err
		}
	}
	r.stack[wb+int(w.B())] = v
	return nil
}

// regLeafRun runs the function o's register code c, cl's, a regLeafCode body, in the window
// at base, where the callee, its this and argc arguments are, without a
// frame: an arithmetic operation of what is no number gives up, before any
// store, and the call is then made with one. It is the frameless evaluator
// of a pure body (pureCallAt) for the register form, whose instructions
// are fewer, dispatched by a switch of their own (regLeafOp).
func (r *Runtime) regLeafRun(o Object, cl *closure, c *regCode, base, argc int) (Value, bool) {
	if cl.pureMiss >= pureMissLimit || r.checkDue(c) {
		return Undefined, false
	}
	top := base + int(c.numRegs)
	if top > len(r.stack) {
		// The call is then made with a frame, which has the stack grown
		// (frameRoom). This does not: the loop below calls nothing it comes
		// back from (TestRegLeafRunKeepsRegisters), and a call here had it
		// keep in memory what it has in registers.
		return Undefined, false
	}
	if top > r.stackHigh {
		r.stackHigh = top
	}
	regs := regWindow(r.stack, base)
	for i := argc; i < int(c.params+c.inits); i++ {
		regs[2+i] = Undefined
	}
	// The stores to upvalues, made when the body returns.
	var held [regLeafStores]regHeld
	n := 0
	for i := range c.leafOps {
		op := &c.leafOps[i]
		switch op.op {
		case rlMove:
			regs[op.a] = regs[op.b]
		case rlLoad:
			regs[op.a] = op.k
		case rlGetUp:
			regs[op.a] = r.getUpval(r.upvalAt(o, uint32(op.b)))
		case rlSetUp:
			held[n] = regHeld{u: r.upvalAt(o, uint32(op.b)), v: regs[op.a]}
			n++
		case rlAdd:
			a, b := regs[op.b], regs[op.c]
			if !a.IsNumber() || !b.IsNumber() {
				return r.regLeafBig(o, cl, c, regs, i, &held, n)
			}
			regs[op.a] = regNum(a.Number() + b.Number())
		case rlSub:
			a, b := regs[op.b], regs[op.c]
			if !a.IsNumber() || !b.IsNumber() {
				return r.regLeafBig(o, cl, c, regs, i, &held, n)
			}
			regs[op.a] = regNum(a.Number() - b.Number())
		case rlMul:
			a, b := regs[op.b], regs[op.c]
			if !a.IsNumber() || !b.IsNumber() {
				return r.regLeafBig(o, cl, c, regs, i, &held, n)
			}
			regs[op.a] = regNum(a.Number() * b.Number())
		case rlAddK:
			a := regs[op.b]
			if !a.IsNumber() {
				cl.pureMiss++
				return Undefined, false
			}
			regs[op.a] = regNum(a.Number() + op.k.Number())
		case rlMulK:
			a := regs[op.b]
			if !a.IsNumber() {
				cl.pureMiss++
				return Undefined, false
			}
			regs[op.a] = regNum(a.Number() * op.k.Number())
		case rlRet:
			r.regLeafStore(held[:n])
			return regs[op.a], true
		case rlRetUndef:
			r.regLeafStore(held[:n])
			return Undefined, true
		}
	}
	return Undefined, true
}

// regLeafBig is the rest of regLeafRun from the operator at, whose operands are
// not both numbers: with BigInts (pureBigArith), for regLeafRun to make no call it
// comes back from, across which its loop would keep all it has in memory. Those
// past 50 bits it leaves to a frame where the native handlers run it, without the
// JIT.
//
//go:noinline
func (r *Runtime) regLeafBig(o Object, cl *closure, c *regCode, regs *[1 << 16]Value, at int, held *[regLeafStores]regHeld, n int) (Value, bool) {
	for i := at; i < len(c.leafOps); i++ {
		op := &c.leafOps[i]
		var of bytecode.Op
		b := op.k
		switch op.op {
		case rlMove:
			regs[op.a] = regs[op.b]
			continue
		case rlLoad:
			regs[op.a] = op.k
			continue
		case rlGetUp:
			regs[op.a] = r.getUpval(r.upvalAt(o, uint32(op.b)))
			continue
		case rlSetUp:
			held[n] = regHeld{u: r.upvalAt(o, uint32(op.b)), v: regs[op.a]}
			n++
			continue
		case rlRet:
			r.regLeafStore(held[:n])
			return regs[op.a], true
		case rlRetUndef:
			r.regLeafStore(held[:n])
			return Undefined, true
		case rlAdd:
			of, b = bytecode.OpAdd, regs[op.c]
		case rlSub:
			of, b = bytecode.OpSub, regs[op.c]
		case rlMul:
			of, b = bytecode.OpMul, regs[op.c]
		case rlAddK:
			of = bytecode.OpAdd
		case rlMulK:
			of = bytecode.OpMul
		}
		a := regs[op.b]
		if a.isShortBig() && b.isShortBig() && of != bytecode.OpMul {
			// Of 50 bits each, as most are: no int64 overflows.
			x, y := a.int64Big(), b.int64Big()
			if of == bytecode.OpSub {
				y = -y
			}
			if v, ok := tryShortBig(x + y); ok {
				regs[op.a] = v
				continue
			}
		}
		if (a.isHeapBig() || b.isHeapBig()) && regNativeBuilt && r.runNative && !r.jitOn() {
			// The native handlers' frame costs less than this does with
			// such a one.
			cl.pureMiss++
			return Undefined, false
		}
		v, ok := pureBigArith[struct{}](r, of, a, b)
		if !ok {
			v, ok = pureArith(of, a, b)
		}
		if !ok {
			cl.pureMiss++
			return Undefined, false
		}
		regs[op.a] = v
	}
	return Undefined, true
}

// regCloseUpvalues closes the upvalues a frame's closures left open on its
// registers.
//
//go:noinline
func (r *Runtime) regCloseUpvalues(f *frame) {
	for _, u := range f.openUpvalues {
		r.closeUpval(u)
	}
}

// regHost is nativeBuiltin's call of the host's function o, made as regNative
// makes one, without what regNative asks of a built-in.
func (r *Runtime) regHost(o Object, fd *funcData, w bytecode.RInstr, wb int) error {
	base := wb + int(w.A())
	args := r.stack[base+2 : base+2+int(w.X())]
	this := Undefined
	if w.Op().MethodCall() {
		this = r.stack[base+1]
	}
	if r.interruptCounter--; r.interruptCounter <= 0 {
		if err := r.checkInterruptCall(o, this, args, Undefined); err != nil {
			return err
		}
	}
	if err := r.nativeFrame(o, fd, this, args, Undefined); err != nil {
		return err
	}
	b := r.below
	r.sayHost(o)
	v, err := r.callNative(fd, this, args)
	r.below = b // which a function of the engine's own, made as the host's are, leaves
	r.frameDepth--
	if r.meter != nil && err == nil {
		err = r.chargeResult(v)
	}
	if err != nil {
		return err
	}
	r.stack[wb+int(w.B())] = v
	return nil
}
