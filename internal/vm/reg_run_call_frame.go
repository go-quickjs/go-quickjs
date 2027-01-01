package vm

// reg_run_call_enter.go's after regEnterW: a direct call's frame, regDirect,
// in a file of its own after the layout lock's pad LD
// (reg_run_call_f_layoutpad.go), so that neither regEnterW before it nor
// regNative after it, which the pad LR lies before, moves it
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
