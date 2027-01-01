package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Generators and async functions as register code
// (docs/register-interpreter.md, "Generators and async functions").
//
// A generator of register code keeps its frame's window in its vals,
// numRegs values and then, where the code keeps them, the arguments it
// was called with; its pc is the register pc it resumes at. A resumption
// copies the window to the top of the stack, moves the captures open on
// its registers there and runs the code, whose first instruction,
// gen_entry, goes on at the pc (rhGenEntry); a suspension hands back the
// value and its pc, and the window and the captures go back to the
// generator. What the resumption delivers -- the value sent in, a throw
// injected, a return, how a yield* is resumed -- the generator writes to
// the suspension's registers and pc before it runs (regGenResume): the
// code has a return path after each yield, and yield* is a loop of the
// code's own. The drivers above it -- next, return and throw, the async
// functions' and the async generators' steps -- are generator.go's, which
// resumeFrame hands such a generator's resumption.

// regGenOf is the register code a call of cl, callee's closure, runs as a
// generator's or an async function's body, or nil: the function has
// register code, and nothing of its surroundings is what
// that code cannot run in: a derived constructor's this the code does not
// read through its binding. The with objects and the eval's variables
// around it are the frame's (frameRare), kept across a suspension.
func (r *Runtime) regGenOf(cl *closure, callee Object) *regCode {
	c := cl.reg
	if c == nil {
		c = r.regOf(cl)
	}
	if c == nil || !c.wide || !c.suspends {
		return nil
	}
	if callee != 0 {
		if fd := r.objFn(callee); fd != nil {
			if x := fd.extra; x != nil && x.lexThisRef != nil && !c.rc.ThisRef {
				return nil
			}
		}
	}
	return c
}

// newRegGenerator is newGenerator for a function of register code c: the
// window made as a call makes it, kept in the generator, and a
// generator's parameters bound at once, up to end_params, which suspends
// it. An async function's are bound by its first resumption, which runs
// at once (runAsync), an error rejecting its promise.
func (r *Runtime) newRegGenerator(cl *closure, c *regCode, this Value, args []Value, callee Object, async bool, newTarget Value) (Object, error) {
	fn := cl.fn
	n := int(c.numRegs)
	kept := 0
	if c.args {
		kept = len(args)
	}
	room := genPlainKind
	if async {
		room = genAsyncKind
	} else if cl.genLoops {
		room = genLoopKind
	}
	// The window's registers from genFrom: the callee's and this's, which
	// a resumption makes again, kept only where the code needs them kept.
	from := int(c.genFrom)
	var fd *funcData
	fastProto := Object(0)
	if callee != 0 {
		fd = r.objFn(callee)
		if fn.Generator && !async && !fn.HasDirectEval && fd != nil && !fd.arrow &&
			c.rc != nil && len(c.rc.Code) > 1 && regAt(c.code, 1).Op() == bytecode.REndParams {
			h := r.head(callee)
			s := r.headShape(h)
			if i := s.find(int(r.refs.PropsLen(h)), atomPrototype); i >= 0 && s.keys[i].flags&(propAccessor|propPrivate|propDeleted) == 0 {
				if v := r.headVal(h, i); v.IsObject() {
					fastProto = v.Object()
				}
			}
		}
	}
	var gobj Object
	var g *generator
	var vals []Value
	if fastProto != 0 {
		gobj, g, vals = genAllocShaped(r, n-from+kept, room, r.rootFor(ClassGenerator, fastProto))
	} else {
		gobj, g, vals = genAlloc(r, n-from+kept, room)
	}
	if fd != nil && fd.arrow {
		// An arrow's this is its surroundings', its frame's as a
		// call's is: the generator's this is this's register,
		// which a resumption makes again from it (genFrom).
		this = r.arrowThis(callee)
	}
	if from == 0 {
		vals[0], vals[1] = Undefined, this
		if callee != 0 {
			vals[0] = Obj(callee)
		}
	}
	w := vals[: n-from : n-from]
	p := int(c.params)
	m := min(p, len(args))
	copy(w[2-from:2-from+m], args[:m])
	for i := 2 + m; i < 2+p+int(c.inits); i++ {
		w[i-from] = Undefined
	}
	copy(vals[n-from:], args[:kept])
	g.cl = cl
	g.this = this
	g.callee = callee
	g.vals = vals
	g.nargs = uint32(kept)
	g.async = async
	g.reg = true
	if !newTarget.IsUndefined() {
		g.rareOf().newTarget = newTarget
	}
	if async && fn.Generator {
		g.rareOf()
	}
	if fd != nil && fd.arrow && fd.extra.lexThisRef != nil {
		g.rareOf().thisRef = fd.extra.lexThisRef
	}
	// The with objects and the eval's variables around it, and a scope
	// for its own eval's, as newGenerator gives a generator's frames.
	if fd != nil && fd.extra != nil {
		if w := fd.extra.with(); len(w) > 0 {
			g.rareOf().withScopes = w[:len(w):len(w)]
		}
		if ev := fd.extra.evalVars(); ev != 0 {
			g.rareOf().evalVars = ev
		}
	}
	if fastProto != 0 {
		g.pc = 2
		return gobj, nil
	}
	if fn.HasDirectEval {
		ev := r.newObj(0, ClassObject)
		r.objAddFlags(ev, objEvalVars)
		g.rareOf().evalVars = ev
		w := g.withScopes()
		g.rareOf().withScopes = append(w[:len(w):len(w)], ev)
	}
	sc := r.heap.OpenHandleScope()
	r.heap.PinRef(heap.Ref(gobj))
	if callee != 0 {
		r.heap.PinRef(heap.Ref(callee))
	}
	if fn.Generator {
		if w := regAt(c.code, 1); w.Op() == bytecode.REndParams {
			// Parameters the window's copy has bound, end_params next to
			// gen_entry: the body starts past it.
			g.pc = 2
		} else if _, _, err := r.regGenRun(g, c, 0, -1, Undefined); err != nil {
			r.heap.CloseHandleScope(sc)
			return 0, err
		}
	}
	proto := r.proto.generator
	if async {
		proto = r.proto.asyncGenerator
	}
	if callee != 0 && fn.Generator {
		h := r.head(callee)
		s := r.headShape(h)
		if i := s.find(int(r.refs.PropsLen(h)), atomPrototype); i >= 0 && s.keys[i].flags&(propAccessor|propPrivate|propDeleted) == 0 {
			if v := r.headVal(h, i); v.IsObject() {
				proto = v.Object()
			}
		} else if custom, err := r.getValueProp(Obj(callee), atomPrototype); err == nil &&
			custom.IsObject() {
			proto = custom.Object()
		}
	}
	// Nothing has seen the object: it has no property, and a layout of no
	// prototype, which objSetProto would change so.
	r.objSetShape(gobj, r.rootFor(ClassGenerator, proto))
	r.heap.ObjectBarrier(heap.Ref(gobj))
	r.heap.CloseHandleScope(sc)
	return gobj, nil
}

// regGenResume is resumeFrame for a generator of register code that has
// not finished and is not running: what the resumption delivers is
// written to the suspension's registers, and the code run from the pc
// that goes on with it -- a yield's next instruction for a return, the
// one after the jump past that for a next, the yield itself, negated, for
// a throw, which gen_entry throws there.
func (r *Runtime) regGenResume(g *generator, sent Value, mode resumeMode) (resumeResult, error) {
	c := g.cl.reg
	if c == nil {
		// Taken back while it was suspended (idleLook).
		c = r.regOf(g.cl)
	}
	start, at := int(g.pc), -1
	if start > 0 {
		w := regAt(c.code, start-1)
		if w.Op() == bytecode.RYield {
			at = int(w.A())
			switch mode {
			case resumeThrow:
				start = -start
			case resumeReturn:
				start++
			default:
				start += 1 + int(regJumpOff(regAt(c.code, start)))
			}
		} else {
			switch w.Op() {
			case bytecode.RAwait:
				at = int(w.A())
				if mode == resumeThrow {
					start = -start
				}
			case bytecode.RYieldStar:
				at = int(w.A())
				// vals keeps the window's registers from genFrom, and this
				// one, a temporary, no closure captures.
				g.vals[at+1-int(c.genFrom)] = Int(int(mode))
				// The delegation's next turn: its iter_resume, which
				// regGenRun makes, past the jump back to it.
				if j := regAt(c.code, start); j.Op() == bytecode.RJmp {
					start += 1 + int(regJumpOff(j))
				}
			}
		}
	}
	g.state = genExecuting
	v, sig, err := r.regGenRun(g, c, start, at, sent)
	if sig != nil {
		g.delegating = sig.delegate
		g.state = genSuspendedYield
		g.started = true
		res := resumeResult{value: sig.value, how: suspendHow(sig)}
		if sig.delegate && !sig.raw && !g.async {
			// A value a delegate stepped directly gave (regDelegateNext),
			// whose result object is of the delegate's next's realm, this
			// one, as resumeFrame's.
			res.realm = g.cl.realm
		}
		// The suspension is the runtime's one, which is not to keep the
		// value alive.
		sig.value = Undefined
		return res, nil
	}
	g.state = genCompleted
	if err != nil {
		return resumeResult{value: Undefined, how: resumeDone}, err
	}
	return resumeResult{value: v, how: resumeDone}, nil
}

// regGenStep is iter_next of a for-of's cursor over g, a generator of
// register code stepped by its realm's next: next's frame, as stepIter
// writes it out, and the body resumed from its suspension
// (regGenResume), without the general resumption's answers for a
// generator running, finished or of another realm,
// which stepIter steps. The cursor is done once it is, or once a step
// fails.
func (r *Runtime) regGenStep(st *iterState, g *generator) (Value, bool, error) {
	if g.state > genSuspendedYield || g.cl.realm != nil && g.cl.realm != r.Realm {
		v, ok, err := r.stepIter(st.iter, st.next)
		if !ok {
			st.done = true
		}
		return v, ok, err
	}
	if err := r.tick(); err != nil {
		st.done = true
		return Undefined, false, err
	}
	if r.frameDepth >= r.maxFrames {
		st.done = true
		return Undefined, false, r.throwRangeError("maximum call stack size exceeded")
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
	gn := r.genNextFn
	f := &r.cur[off]
	f.cl = nil
	f.native = r.objFn(gn).name.text()
	f.this = st.iter
	f.newTarget = Undefined
	f.callee = gn
	f.args = nil
	if len(f.handlers) != 0 {
		f.handlers = f.handlers[:0]
	}
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
	got, err := r.regGenNext(g)
	r.frameDepth--
	if err != nil {
		st.done = true
		return Undefined, false, err
	}
	if !got.raw() || !got.value.IsObject() {
		if got.done() {
			st.done = true
			return Undefined, false, nil
		}
		return got.value, true, nil
	}
	// A delegate's own result, which a yield* hands out as it is.
	res := got.value
	done, err := r.getValueProp(res, atomDone)
	if err != nil {
		st.done = true
		return Undefined, false, err
	}
	if r.Truthy(done) {
		st.done = true
		return Undefined, false, nil
	}
	v, err := r.getValueProp(res, atomValue)
	if err != nil {
		st.done = true
		return Undefined, false, err
	}
	return v, true, nil
}

// regGenRun runs g's frame, of register code c, from start (see
// regGenResume): its window copied to the top of the stack and the
// captures open on it moved there, and back to the generator where it
// suspends again, which it reports; closed where it ends. Where at is no
// less than 0, the register at has sent, what the resumption gives: written
// into the window on the stack, which takes no barrier, and not into the
// generator, whose copy nothing reads until it is written whole again.
//
// Whoever resumes g has its object, for the collector: next's frame as its
// this, a job as the generator it resumes, and newRegGenerator and runAsync a
// handle.
func (r *Runtime) regGenRun(g *generator, c *regCode, start, at int, sent Value) (Value, *suspendSignal, error) {
	if r.frameDepth >= r.maxFrames {
		return Undefined, nil, r.throwRangeError("maximum call stack size exceeded")
	}
	n := int(c.numRegs)
	base := r.stackTop
	top := base + n
	if top > r.stackEnd && !r.growStack(top) {
		return Undefined, nil, r.throwRangeError("maximum call stack size exceeded")
	}
	skip := jitResumeSkipped(g.cl)
	has := jitBuilt && !skip && r.jitRegHas(g.cl)
	if !has && !skip && r.jitOn() {
		// A resumption Go makes of code that has none native, where the
		// JIT runs: counted towards compiling it, one of no loop among
		// them (jitRegResumed).
		r.jitRegResumed(g.cl, c)
		has = jitBuilt && r.jitRegHas(g.cl)
	}
	r.stackTop = top
	r.stackWritten(top)
	w := r.stack[base:top:top]
	from := int(c.genFrom)
	saved := g.vals[: n-from : n-from]
	kept := w[from:]
	regCopyWindow(kept, saved)
	if from != 0 {
		// The callee's register and this's, which the generator keeps.
		w[0], w[1] = Undefined, g.this
		if cal := g.callee; cal != 0 {
			w[0] = Obj(cal)
		}
	}
	var ups []upvalue
	if g.saved != nil {
		ups = r.resumeGenUpvalues(g, kept, base+from)
	}
	if at >= 0 {
		w[at] = sent
	}
	f := r.pushFrame()
	f.cl = g.cl
	f.locals = nil
	if c.args {
		// A mapped arguments object's aliases are captures of the
		// parameters' registers (newArgumentsObject), which move with
		// the window.
		p := int(c.params)
		f.locals = w[2 : 2+p : 2+p]
	}
	f.base = base
	f.pc = 0
	f.this = g.this
	f.callee = g.callee
	f.args = g.vals[n-from:]
	f.handlers, f.openUpvalues = nil, ups
	if g.rare == nil {
		// frameRare's, of a generator with none of it, in place.
		f.newTarget, f.thisRef, f.evalVars, f.withScopes = Undefined, nil, 0, nil
	} else {
		g.frameRare(r, f)
	}
	f.native = ""
	// A resumption that goes on runs from its pc; one that throws runs
	// gen_entry, which throws at the suspension.
	f.savedSP = 0
	if start < 0 {
		f.savedSP, start = start, 0
	}
	f.paramsOnly = false
	f.regKind = 0
	if g.awaitJob {
		g.awaitJob = false
		f.regKind = regFrameAwaitJob
	}
	if has && f.savedSP < 0 && r.debug == nil {
		start = r.regGenCaught(f, c)
	}
	open := g.level
	g.level = false
	var v Value
	var err error
	switch {
	case g.delegating && start > 0 && r.debug == nil && regAt(c.code, start).Op() == bytecode.RIterResume:
		v, err = r.regGenDelegate(f, c, start, has)
	case has && start >= 0 && f.savedSP == 0 && (start > 0 || regAt(c.code, 0).Op() == bytecode.RGenEntry):
		// Native code made from its register code, entered where the
		// frame resumes (jitRegEnter); a first run past gen_entry, which
		// does nothing there.
		if start = max(start, 1); open {
			v, err = r.jitRegEnter(f, g.cl, c, base, start)
		} else {
			v, err = r.jitRegEnterHolding(f, g.cl, c, base, start)
		}
	case open:
		v, err = r.runReg(f, c, start)
	default:
		v, err = r.runRegHolding(f, c, start)
	}
	var sig *suspendSignal
	if s, ok := err.(*suspendSignal); ok {
		sig, err = s, nil
		g.pc = uint32(f.savedSP)
		// The with objects it is inside, for its next resumption.
		g.saveWith(f.withScopes)
		regCopyWindow(saved, kept)
		if ups := f.openUpvalues; len(ups) != 0 || g.saved != nil {
			r.suspendGenUpvalues(g, ups, kept)
		}
		if o := heap.Ref(g.self); r.heap.Header(o).Flags&heap.FlagLogged == 0 {
			// ObjectBarrier's test, in place, of an object every generator
			// has from the start (genAlloc): a young one, or one told of since
			// the last collection, is told of no more.
			r.heap.RememberOwner(o)
		}
	} else {
		for _, u := range f.openUpvalues {
			r.closeUpval(u)
		}
		g.saved = nil
	}
	f.savedSP = 0
	f.args = nil
	f.detachSuspended()
	r.frameDepth--
	r.stackTop = base
	return v, sig, err
}

// regCopyWindow copies the registers of src, those of a frame's window on the
// runtime's stack or those a suspended frame keeps of one, its generator's
// own (genAlloc), to dst, which is the other. A window is a few registers,
// copied at every suspension and resumption: up to 16 are copied as two
// blocks of a fixed size, from the start and up to the end, which overlap
// where the length is none of theirs. The compiler makes each block moves in
// place, the values being words with no pointer, where copy calls memmove.
// Both sides being n long, neither block
// goes past either; the two sides are never one allocation, as the blocks'
// copies require.
func regCopyWindow(dst, src []Value) {
	n := len(src)
	if n > 16 || n < 2 || len(dst) != n {
		copy(dst, src)
		return
	}
	d, q := unsafe.Pointer(&dst[0]), unsafe.Pointer(&src[0])
	const size = unsafe.Sizeof(Value(0))
	switch at := uintptr(n) * size; {
	case n >= 8:
		*(*regBlock8)(d) = *(*regBlock8)(q)
		*(*regBlock8)(unsafe.Add(d, at-8*size)) = *(*regBlock8)(unsafe.Add(q, at-8*size))
	case n >= 4:
		*(*regBlock4)(d) = *(*regBlock4)(q)
		*(*regBlock4)(unsafe.Add(d, at-4*size)) = *(*regBlock4)(unsafe.Add(q, at-4*size))
	default:
		*(*regBlock2)(d) = *(*regBlock2)(q)
		*(*regBlock2)(unsafe.Add(d, at-2*size)) = *(*regBlock2)(unsafe.Add(q, at-2*size))
	}
}

// regBlock2, regBlock4 and regBlock8 are that many registers: structs, since
// the compiler takes the two sides of an array's copy through pointers for
// overlapping, and calls typedmemmove for it. None is compared, so that the
// compiler makes them no equality functions.
type (
	regBlock2 struct {
		_    [0]func()
		a, b Value
	}
	regBlock4 struct{ a, b regBlock2 }
	regBlock8 struct{ a, b regBlock4 }
)

// regCapsFrame reports whether a closure rc makes captures the callee's
// register or this's, which a generator's vals then keep (genFrom).
func regCapsFrame(rc *bytecode.RegCode) bool {
	for _, caps := range rc.Caps {
		for _, r := range caps {
			if r < 2 {
				return true
			}
		}
	}
	return false
}

// regYield is yield's suspension of frame f with v, to go on at pc, the
// instruction after it (regGenResume).
func (r *Runtime) regYield(f *frame, v Value, pc int) error {
	f.savedSP = pc
	sig := &r.treeSig
	*sig = suspendSignal{value: v}
	return sig
}

// regDelegate is the generator a synchronous yield*'s cursor st steps by
// its realm's intrinsic next, or nil: the delegation steps it directly
// (regDelegateNext).
func (r *Runtime) regDelegate(st *iterState) *generator {
	if st.forIn || st.arr != 0 || !st.iter.IsObject() || !st.next.IsObject() {
		return nil
	}
	n, it := st.next.Object(), st.iter.Object()
	if fd := r.objFn(n); fd == nil || fd.iterNext != iterNextGenerator || fd.realm != nil && fd.realm != r.Realm ||
		r.objClass(it) != ClassGenerator {
		return nil
	}
	return r.genOf(it)
}

// regDelegateNext is iter_resume of a synchronous yield* whose delegate,
// g, is a generator its realm's next steps, resumed by next: g is
// stepped directly, as a for-of steps one, in next's frame, and neither
// next's result nor its arguments are made. What g yields the delegation
// yields on as a value, the frame suspended as at the yield_star after
// iter_unpack_delegate (the verifier checks it is there), which the
// consumer's next puts in a result object or a for-of reads as it is; g's
// return value ends the delegation, the jump after iter_resume taken
// with it; a result object g hands over as it is, a delegation of its
// own to another iterator, goes to iter_unpack_delegate as any result
// does.
func (r *Runtime) regDelegateNext(f *frame, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value, st *iterState, g *generator) error {
	st.delegation = true
	if err := r.tick(); err != nil {
		return err
	}
	n := st.next.Object()
	if err := r.nativeFrame(n, r.objFn(n), st.iter, nil, Undefined); err != nil {
		return err
	}
	got, err := r.resumeFull(g, regs[w.C()], resumeNext)
	r.frameDepth--
	if err != nil {
		return err
	}
	switch {
	case got.raw() && got.value.IsObject():
		regs[w.A()] = got.value
		k.pc++
	case got.done():
		st.done = true
		regs[w.A()] = got.value
	default:
		f.savedSP = k.pc + 4
		sig := &r.treeSig
		*sig = suspendSignal{value: got.value, delegate: true}
		return sig
	}
	return nil
}

// regGenDelegate runs frame f, a generator's of register code c resumed at
// start, a yield*'s iter_resume, as regGenRun does the others: it makes that
// instruction, and runs the rest of the frame, natively where has says it
// has code, only where that ends the delegation or throws to a handler of
// the frame's. Where the delegate gives another value the frame is
// suspended again with it. The interpreter was entered for the one
// instruction, and before that native code, which leaves at an iter_resume
// at once, at every value a delegate gives.
func (r *Runtime) regGenDelegate(f *frame, c *regCode, start int, has bool) (Value, error) {
	if r.stopped != nil {
		return Undefined, r.stopped
	}
	k := regKept{pc: start + 1}
	f.pc = uint32(start) + 1
	regs := regWindow(r.stack, f.base-int(c.locals))
	if err := r.regIterResume(f, c, &k, regAt(c.code, start), regs); err != nil { // gcroot: what a pause for it runs, it is held over (debugThrow)
		if k.pc = r.regCatch(f, c, &k, regs, err); k.pc < 0 {
			return Undefined, err
		}
	}
	if has {
		return r.jitRegEnterHolding(f, f.cl, c, f.base, k.pc)
	}
	return r.runRegHolding(f, c, k.pc)
}

// suspendGenUpvalues closes every open cell pointing into kept and records
// its register index on g.saved so that suspended generators hold zero open
// cells and inner closures can read/write through the closed cell safely.
func (r *Runtime) suspendGenUpvalues(g *generator, ups []upvalue, kept []Value) {
	if len(ups) == 0 {
		g.keep(nil)
		return
	}
	lo := uintptr(unsafe.Pointer(unsafe.SliceData(kept)))
	size := unsafe.Sizeof(Value(0))
	saved := make([]genUpval, 0, len(ups))
	for _, u := range ups {
		if r.isArgumentsOutCell(u) {
			saved = append(saved, genUpval{u: u, idx: ^uint32(0)})
			continue
		}
		if r.upvalIsOpen(u) {
			p := uintptr(unsafe.Pointer(r.upvalSlotPtr(u)))
			if i := (p - lo) / size; i < uintptr(len(kept)) {
				r.closeUpval(u)
				saved = append(saved, genUpval{u: u, idx: uint32(i)})
				continue
			}
		}
	}
	g.keep(saved)
}

// resumeGenUpvalues reopens g's saved cells onto the ValueStack starting at
// stackBase and copies any values mutated while suspended back into kept.
func (r *Runtime) resumeGenUpvalues(g *generator, kept []Value, stackBase int) []upvalue {
	saved := g.savedUpvalues()
	if len(saved) == 0 {
		return nil
	}
	ups := make([]upvalue, len(saved))
	for i, su := range saved {
		if su.idx == ^uint32(0) {
			ups[i] = su.u
			continue
		}
		kept[su.idx] = r.upvalRead(su.u)
		r.heap.ReopenCell(heap.Ref(su.u), r.heapStack.SlotRef(uint32(stackBase+int(su.idx))))
		ups[i] = su.u
	}
	return ups
}

// regGenEntry is gen_entry.
func (r *Runtime) regGenEntry(f *frame, c *regCode, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value) error {
	// Run only by a frame's first run and by a throw injected: a
	// resumption that goes on starts past it (regGenRun).
	pc := f.savedSP
	f.savedSP = 0
	if pc < 0 {
		// A throw injected at the suspension at -pc-1, its value in
		// the suspension's register.
		k.pc = -pc
		f.pc = uint32(-pc-1) + 1
		return r.throw(regs[regAt(c.code, -pc-1).A()])
	}
	return nil
}

// regSuspend is end_params, await, yield_star.
func (r *Runtime) regSuspend(f *frame, c *regCode, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value) error {
	op := w.Op()
	if op == bytecode.RAwait && f.regKind == regFrameAwaitJob && !r.HasPendingJobs() {
		// An await's job, the queue's last, would resume the frame
		// with what a settled value settled to as the queue's next
		// job: it goes on in place.
		if v, ok := r.regSettled(regs[w.B()]); ok {
			if err := r.checkInterrupt(); err != nil {
				return err
			}
			regs[w.A()] = v
			return nil
		}
	}
	f.savedSP = k.pc
	sig := &r.treeSig
	*sig = suspendSignal{
		value:    Undefined,
		await:    op == bytecode.RAwait,
		delegate: op == bytecode.RYieldStar,
		raw:      op == bytecode.RYieldStar && !c.fn.Async,
	}
	if op != bytecode.REndParams {
		sig.value = regs[w.B()]
	}
	return sig
}

// regIterResume is iter_resume.
func (r *Runtime) regIterResume(f *frame, c *regCode, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value) error {
	if cur := regs[w.B()]; !c.fn.Async && resumeMode(regs[w.C()+1].Number()) == resumeNext && cur.IsObject() {
		if it := r.iterCursor(cur.Object()); it != nil && it.st.idx != goneCursor {
			if g := r.regDelegate(&it.st); g != nil {
				return r.regDelegateNext(f, k, w, regs, &it.st, g)
			}
		}
	}
	res, done, err := r.iterResume(regs[w.B()], regs[w.C()], resumeMode(regs[w.C()+1].Number()), c.fn.Async)
	if err != nil {
		return err
	}
	regs[w.A()] = res
	if !done {
		k.pc++
	}
	return nil
}

// regIterUnpackDelegate is iter_unpack_delegate.
func (r *Runtime) regIterUnpackDelegate(f *frame, c *regCode, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value) error {
	res := regs[w.B()]
	if !res.IsObject() {
		return r.throwTypeError("an iterator result must be an object")
	}
	done, err := r.getValueProp(res, atomDone)
	if err != nil {
		return err
	}
	if r.Truthy(done) || c.fn.Async {
		v, err := r.getValueProp(res, atomValue)
		if err != nil {
			return err
		}
		res = v
	}
	regs[w.A()] = res
	if !r.Truthy(done) {
		k.pc++
	}
	return nil
}

// regAsyncStart is for_await_of_start, async_iter_next.
func (r *Runtime) regAsyncStart(f *frame, c *regCode, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value) error {
	op := w.Op()
	start := (*Runtime).startForAwaitOf
	if op == bytecode.RAsyncIterNext {
		start = (*Runtime).asyncIterNext
	}
	v, err := start(r, regs[w.B()])
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regIterResult is iter_result.
func (r *Runtime) regIterResult(f *frame, c *regCode, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value) error {
	res := regs[w.B()]
	if !res.IsObject() {
		return r.throwTypeError("an iterator result must be an object")
	}
	done, err := r.getValueProp(res, atomDone)
	if err != nil || r.Truthy(done) {
		return err
	}
	v, err := r.getValueProp(res, atomValue)
	if err != nil {
		return err
	}
	regs[w.A()] = v
	k.pc++
	return nil
}

// regAsyncIterClose is async_iter_close.
func (r *Runtime) regAsyncIterClose(f *frame, c *regCode, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value) error {
	v, ok, err := asyncIterClose(r, regs[w.B()], 0)
	if ok {
		regs[w.A()] = v
		k.pc++
	}
	return err
}

// regAsyncIterCheck is async_iter_check.
func (r *Runtime) regAsyncIterCheck(f *frame, c *regCode, k *regKept, w bytecode.RInstr, regs *[1 << 16]Value) error {
	_, _, err := asyncIterClose(r, regs[w.A()], 1)
	return err
}

// regSettled is what an await of v resumes with as its job's next, where
// that is known without a step of the queue's or code of the program's: a
// value that is not an object, or a fulfilled promise of the realm's own
// constructor, found as toPromiseErr finds it.
func (r *Runtime) regSettled(v Value) (Value, bool) {
	if !v.IsObject() {
		return v, true
	}
	o := v.Object()
	h, p := r.head(o), r.proto.promise
	if headClass(h) != ClassPromise || r.headProto(h, r.headShape(h)) != p || r.refs.PropsLen(h) != 0 && r.objGetOwn(o, atomConstructor).ok() {
		return Undefined, false
	}
	ph := r.head(p)
	ps := r.headShape(ph)
	if i := ps.find(int(r.refs.PropsLen(ph)), atomConstructor); i < 0 || ps.keys[i].flags&(propAccessor|propPrivate) != 0 ||
		r.headVal(ph, i) != Obj(r.promiseCtor) {
		return Undefined, false
	}
	if d, ok := r.refs.Payload(h).(*promiseData); ok && d.state == promiseFulfilled {
		return d.value, true
	}
	return Undefined, false
}

// regGenNext is regGenResume of next with undefined, a for-of's step
// (regGenStep): a yield's, a loop's every step but its first, run past the
// jump after it without regGenResume's other resumptions' switch. It is
// last in the file, so that what comes before it, regDelegateNext's
// steps among them, stays where it was.
func (r *Runtime) regGenNext(g *generator) (resumeResult, error) {
	c := g.cl.reg
	if c == nil {
		// Taken back while it was suspended (idleLook).
		c = r.regOf(g.cl)
	}
	pc := int(g.pc)
	if pc <= 0 {
		return r.regGenResume(g, Undefined, resumeNext)
	}
	w := regAt(c.code, pc-1)
	if w.Op() != bytecode.RYield {
		return r.regGenResume(g, Undefined, resumeNext)
	}
	g.state = genExecuting
	v, sig, err := r.regGenRun(g, c, pc+1+int(regJumpOff(regAt(c.code, pc))), int(w.A()), Undefined)
	if sig != nil {
		g.delegating = sig.delegate
		g.state = genSuspendedYield
		res := resumeResult{value: sig.value, how: suspendHow(sig)}
		sig.value = Undefined
		return res, nil
	}
	g.state = genCompleted
	return resumeResult{value: v, how: resumeDone}, err
}

// regAsyncRun is regGenCall's call of o, an async function of register
// code c with closure cl, whose window is at base with its argc arguments:
// its first run made in the window, as a call runs a callee, and its
// generator made only where it suspends -- at its first await -- from the
// window as it is then, the promise of its result given to it. A call
// that returns or throws before it awaits makes no generator, no copy of
// its window and no second frame: the promise settled with what it
// returned or threw, as stepAsync settles it. What runs, and in what
// order, is runAsync's: the body's first run at the call, the await's
// job queued as awaitValue queues it, the promise settled after the run.
//
// The function keeps no arguments (regCode.args), has no direct eval and
// nothing of its surroundings (funcData.extra): no with objects, eval
// variables, lexical this or new.target to keep.
func (r *Runtime) regAsyncRun(o Object, cl *closure, c *regCode, this Value, base, argc int) Value {
	p := r.newPromise()
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Obj(p).HeapValue())
	n := int(c.numRegs)
	top := base + n
	if (top > r.stackEnd || r.frameDepth >= r.maxFrames) && !r.frameRoom(top) {
		r.rejectPromise(p, r.thrownValue(r.throwRangeError("maximum call stack size exceeded")))
		r.heap.CloseHandleScope(sc)
		return Obj(p)
	}
	skip := jitResumeSkipped(cl)
	has := jitBuilt && !skip && r.jitRegHas(cl)
	if !has && !skip && r.jitOn() {
		// A run Go makes of code that has none native, as regGenRun's.
		r.jitRegResumed(cl, c)
		has = jitBuilt && r.jitRegHas(cl)
	}
	saved := r.stackTop
	if top > saved {
		r.stackTop = top
		if top > r.stackHigh {
			r.stackHigh = top
		}
	}
	w := r.stack[base:top:top]
	w[0], w[1] = Obj(o), this
	params := int(c.params)
	for i := 2 + min(argc, params); i < 2+params+int(c.inits); i++ {
		w[i] = Undefined
	}
	f := r.pushFrame()
	f.cl = cl
	f.locals = nil
	f.base = base
	f.pc = 0
	f.this = this
	f.callee = o
	f.args = nil
	if len(f.handlers) != 0 {
		f.handlers = f.handlers[:0]
	}
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
	f.newTarget, f.thisRef, f.evalVars, f.withScopes = Undefined, nil, 0, nil
	f.native = ""
	f.savedSP = 0
	f.paramsOnly = false
	f.regKind = 0
	var v Value
	var err error
	if has && regAt(c.code, 0).Op() == bytecode.RGenEntry {
		// Native code made from its register code, entered past
		// gen_entry, as regGenRun enters a first run.
		v, err = r.jitRegEnter(f, cl, c, base, 1)
	} else {
		v, err = r.runReg(f, c, 0)
	}
	if s, ok := err.(*suspendSignal); ok {
		// The generator, made as newRegGenerator makes it, its window
		// the frame's from genFrom and its captures moved there, as
		// regGenRun suspends one.
		from := int(c.genFrom)
		gobj, g, vals := genAlloc(r, n-from, genAsyncKind)
		g.cl = cl
		g.this = this
		g.callee = o
		g.vals = vals
		g.async = true
		g.reg = true
		r.objSetShape(gobj, r.rootFor(ClassGenerator, r.proto.asyncGenerator)) // as newRegGenerator
		*g.promiseOf() = p
		g.pc = uint32(f.savedSP)
		g.saveWith(f.withScopes)
		kept := w[from:]
		regCopyWindow(vals[:n-from], kept)
		if ups := f.openUpvalues; len(ups) != 0 {
			r.suspendGenUpvalues(g, ups, kept)
		}
		r.heap.ObjectBarrier(heap.Ref(gobj))
		g.state = genSuspendedYield
		g.started = true
		g.delegating = s.delegate
		sent := s.value
		s.value = Undefined
		f.savedSP = 0
		f.detachSuspended()
		r.frameDepth--
		r.stackTop = saved
		r.heap.PinValue(Obj(gobj).HeapValue())
		r.heap.PinValue(sent.HeapValue())
		r.awaitValue(sent, g, awaitAsync)
		r.heap.CloseHandleScope(sc)
		return Obj(p)
	}
	if len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
	}
	f.savedSP = 0
	r.frameDepth--
	r.stackTop = saved
	if err != nil {
		r.rejectPromise(p, r.thrownValue(err))
	} else {
		r.resolvePromise(p, v)
	}
	r.heap.CloseHandleScope(sc)
	return Obj(p)
}
