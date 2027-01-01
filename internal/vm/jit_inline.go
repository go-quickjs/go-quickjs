//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// Register callees inlined (jitRegFeedback's Inline, ssa's InlineSite's
// Window): an exit inside one -- or inside one inlined in it -- writes the
// caller's state at the call, a host exit there, and each inlined callee's
// window past the caller's slots, and says in the caller's level's context
// which of its code's descriptions of inlined frames (abi.Context's
// ExitInlines) are where: each one's closure, its window's first slot in
// the VM's stack (Base), the register pc it left at and how. Go makes
// each callee's frame there, as regEnterW would have -- the outermost
// first -- finishes the innermost from its exit in the interpreter, as a
// frame's code goes on from one (jitRegLeft), each other from its call
// with what its callee answered (regFinishCall), and hands the outermost's
// answer to the caller's call (regPending), as a native callee's.

// jitRegInlineLevel is an inlined callee's frame an exit wrote: its
// closure, its window at wb, the register pc it left at and how.
type jitRegInlineLevel struct {
	cl   *closure
	wb   int
	pc   int
	kind uint64
	site int64
	// construct marks a construction's callee (its caller's new_w), this
	// its receiver, its window's register 1, which every state inside it
	// holds: the construction's result where the callee returns no object.
	construct bool
	this      Value
	// callee is the function object the level runs, which its caller's call
	// called: known, the one the code inlined it for (abi.ExitInline's
	// Callee), or, where the code has none -- a closure it makes, one it
	// checked by its code -- the call's window's or the loop's callback
	// slot's. 0 where that is no function of the closure cl.
	callee, known Object
	// threw marks the innermost level whose operation Go made at its host
	// exit threw, which its function's own code would leave for just the
	// same (jitRegInlineLeft) -- as it would at a call in tail position that
	// gave its frame up, or to its callee, where that code does not make the
	// call (jitRegTailTaken) -- callMiss the one whose call met a function
	// the code's checks of it do not have.
	threw, callMiss bool
}

// jitRegInlined finishes the inlined callees whose frames an exit of the
// code of owner, the entry of the function frame f runs, run in context
// idx, described there (abi.Context's ExitInlines), and returns what the
// outermost answered, or false where there are none. at is the register pc
// of the owner's call the outermost is inlined at, wb the owner's window:
// the objects and closures its code did not make, which its frame's
// registers and the callees' windows may name, are made first, once for
// both (jitRegMaterializeSpans). A callee that is a closure the owner did
// not make (ssa's calledClosures), named by its template, is the closure
// made in its place, which its caller's call's window holds.
func (r *Runtime) jitRegInlined(idx int, f *frame, owner *jitRegEntry, at, wb int) (Value, error, bool) {
	cl := f.cl
	s := r.jit
	ctx := s.ssaCtxs[idx]
	ins, first := jit.ExitInlines(ctx, owner.code.Frame())
	if len(ins) == 0 {
		return Undefined, nil, false
	}
	ctx.ExitInlines = 0
	// What the callee of a call made from the innermost frame answered,
	// where the frames are a call's (abi.ExitCalled): the call's
	// pending answer, which the frame is finished with.
	answer := s.regPending // gcroot: its values are pinned below
	held := r.openHeld()
	r.heap.PinValue(answer.v.HeapValue())
	r.heap.PinValue(answer.old.HeapValue())
	r.holdThrown(answer.err)
	var buf [4]jitRegInlineLevel
	levels := buf[:0] // gcroot: each has what it names pinned
	for i := range ins {
		c := &ins[i]
		var in *closure
		if k := owner.keep; k != nil {
			for _, x := range k.inlined {
				if uintptr(unsafe.Pointer(x)) == uintptr(c.Closure) {
					in = x
				}
			}
		}
		if in != nil && in.reg == nil {
			// A template of a closure the owner makes (madeInline), which
			// no call has run yet where the owner was compiled before the
			// closure's first call, as at QJS_JIT_STRESS's threshold: its
			// register code, as a call of it gets it.
			r.regOf(in)
		}
		if in == nil || in.reg == nil {
			panic("vm: an inlined register callee's closure is not its caller's")
		}
		lv := jitRegInlineLevel{cl: in, wb: first + int(c.Base), pc: int(c.PC), kind: c.Kind, site: c.Site}
		if c.Callee != 0 {
			// The object, which the owner's code keeps alive.
			lv.known = Object(c.Callee)
		}
		levels = append(levels, lv)
	}
	n := len(levels)
	called := levels[n-1].kind == abi.ExitCalled
	if levels[n-1].kind == abi.ExitHost && answer.set && answer.inline && answer.ctx == idx && (answer.pc == at || answer.rest && answer.pc == levels[n-1].pc) {
		// Left after a call Go made for it, which answered
		// (jitRegGoCallInlined): on with that, not the call made again;
		// or with what is left of an operator's (jitCompareLeft).
		called = true
	}
	if called && r.jitTest.breaks != nil {
		s.regPending.read = true
	}
	if idx+n == len(s.ssaCtxs)-1 && s.bounds.LevelLimit == uint64(len(s.ssaCtxs)) && levels[n-1].kind == abi.ExitHost {
		// The innermost level's state in the last context, of a level the
		// frames the VM allows leave room past: more are made, for the runs
		// Go begins there.
		r.jitGrowContexts()
	}
	if owner.frame != 0 || owner.keep != nil && len(owner.keep.made) != 0 {
		spans := make([][2]int, 0, n)
		for _, x := range levels {
			spans = append(spans, [2]int{x.wb, x.wb + int(x.cl.reg.numRegs)})
		}
		r.jitRegMaterializeSpans(f, owner, wb, spans)
	}
	for k := range levels {
		// The closure its caller's call called, the function in the call's
		// window: the one made in place of a template.
		caller, cwb, cpc := cl.reg, wb, at
		if k > 0 {
			caller, cwb, cpc = levels[k-1].cl.reg, levels[k-1].wb, levels[k-1].pc
		}
		if cpc >= len(caller.rc.Code) {
			continue
		}
		called := Undefined
		switch w := regAt(caller.code, cpc); jitRegCallOp(w.Op()) {
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RNewW:
			called = r.stack[cwb+int(w.A())]
		case bytecode.RApplyArgs:
			// f of f.apply(x, arguments), inlined with the arguments
			// (ssa.InlineSite's Forward).
			called = r.stack[cwb+int(w.B())]
		}
		if loop := r.jitHeaderWord(s.ssaCtxs[idx], abi.LevelLoop); k == 0 && loop != 0 {
			// A loop's callback inlined in it: the loop's callback slot
			// (jitRegLoopFinish's), which Go goes on calling.
			called = r.stack[jitRegSlotIndex(owner.p, wb, owner.p.Locals+int(loop&0xffffffff)-1)+1]
		}
		if o := levels[k].known; o != 0 {
			// The function object the code inlined the callee for, which
			// its call's checks found (abi.ExitInline's Callee).
			called = Obj(o)
		}
		levels[k].cl, levels[k].callee = r.jitInlineCallee(called, levels[k].cl)
		r.heap.PinValue(Obj(levels[k].known).HeapValue())
		r.heap.PinValue(Obj(levels[k].callee).HeapValue())
		// sharecheck: made has templates, and no function called has one for
		// its closure: had the call not found a made one, this says so
		// (TestJITLiteralsUpvalueAddsPushes).
		if kp := owner.keep; kp != nil && slices.Contains(kp.made, levels[k].cl) {
			panic("vm: an inlined closure the code did not make is not where its call is")
		}
	}
	s.unwound += uint64(n)
	saved := r.stackTop
	var fbuf [4]*frame
	frames := fbuf[:0]
	// A loop's callback inlined in it (abi.Context's Loop): the loop's
	// slots, its array, callback and thisArg (jitRegLoopFinish's), and
	// whether the built-in's frame was made below the callback's.
	loop, loopSlots, loopFrame := r.jitHeaderWord(s.ssaCtxs[idx], abi.LevelLoop), 0, false
	if loop != 0 {
		loopSlots = jitRegSlotIndex(owner.p, wb, owner.p.Locals+int(loop&0xffffffff)-1)
	}
	for k := range levels {
		x := &levels[k]
		rc := x.cl.reg
		if top := x.wb + int(rc.numRegs); top > r.stackTop {
			r.stackTop = top
			r.stackHigh = max(r.stackHigh, top)
		}
		r.jitRegInlineOwnedDead(x.cl, x.wb, x.pc)
		if verifyWindows || r.jitTest.poisonDead {
			r.jitPoisonInlineDead(x.cl, x.wb, x.pc)
		}
		if n := r.jitTest.inlineLeftNote; n != nil {
			n(r, x.cl, x.wb, x.pc)
		}
		pc := uint32(x.pc)
		if k < n-1 || called {
			// Past the call it makes, as the interpreter's frame is during
			// one, which a stack trace shows.
			pc++
		}
		// A construction's, where its caller's call is new_w: the owner's
		// at the call the outermost is inlined at, or the level's below.
		caller, at := cl.reg, at
		if k > 0 {
			caller, at = levels[k-1].cl.reg, levels[k-1].pc
		}
		if k == 0 && loop != 0 {
			// The loop's callback: its receiver the loop's thisArg, as
			// Go's forEach calls it (jitRegForwardReceiver), an arrow's
			// the one it captured (jitRegPlainReceiver); and the
			// built-in's frame below it (jitRegPushLoopFrame), which a
			// stack trace shows: "at Array.forEach". Neither had been made,
			// the callback named "Number.throwAt" by what its window's
			// register 1 held, and the built-in left out.
			if x.callee != 0 && r.objFn(x.callee).arrow {
				r.jitRegPlainReceiver(x.callee, x.cl, x.wb)
			} else {
				r.jitRegForwardReceiver(x.cl, x.wb, r.stack[x.wb+1])
			}
			r.jitRegPushLoopFrame(loop, r.stack[loopSlots])
			loopFrame = true
		} else if at < len(caller.rc.Code) {
			switch regAt(caller.code, at).Op() {
			case bytecode.RNewW:
				x.construct, x.this = true, r.stack[x.wb+1]
				r.heap.PinValue(x.this.HeapValue())
			case bytecode.RCallW, bytecode.RCallWT:
				// A plain call's receiver, for the frame (jitRegPlainReceiver).
				r.jitRegPlainReceiver(x.callee, x.cl, x.wb)
			case bytecode.RApplyArgs:
				// f.apply(x, arguments)'s x, which the state gave the
				// level's register 1, coerced for the frame as the
				// interpreter's apply coerces it (jitRegForwardReceiver).
				r.jitRegForwardReceiver(x.cl, x.wb, r.stack[x.wb+1])
			}
		}
		lv := jitRegLevel{cl: x.cl, c: rc, wb: x.wb, construct: x.construct, inline: true, called: x.callee}
		if rc.args {
			// Its call's arguments, which it keeps (ssa.InlineSite's
			// ReadsArguments and Arguments): its caller's call's window's,
			// or those its caller hands on.
			cwb, cargs := wb, f.args
			if k > 0 {
				cwb, cargs = levels[k-1].wb, frames[k-1].args
			}
			if loopFrame && k == 0 {
				// A loop's callback's: the operands of the loop's call of
				// it, which the state wrote where its description says
				// (abi.ExitInline's Args), not the built-in's call's.
				lv.args = jitInlineArgsAt(r.stack, x.wb, ins[0].Args)
			} else {
				lv.args = r.jitRegInlineArgs(caller, cwb, at, cargs)
			}
		}
		frames = append(frames, r.jitRegPushLevel(&lv, pc))
	}
	var v Value
	var err error
	// wanting says the innermost left at a call of a function whose
	// template had no register code (jitCodeWanting): once a template,
	// which counts against nothing.
	wanting := false
	for k := n - 1; k >= 0; k-- {
		x, f := &levels[k], frames[k] // gcroot: each has what it names pinned
		if k == n-1 && called {
			// Left at a native call it made: on with its callee's answer.
			if answer.rest {
				answer = r.jitCompareRest(x.cl.reg, x.pc, answer)
			}
			v, err = r.jitPendingAnswer(f, x.cl.reg, x.wb, x.pc, answer)
		}
		if k == n-1 && !called {
			// Told before Go runs the instruction, which may fill the pool
			// it finds empty.
			wanting = x.kind == abi.ExitHost && r.jitCodeWantingAt(owner, x.cl.reg, x.wb, x.pc)
			atSite := wanting || r.jitRegLeftAtSite(x)
			miss := r.jitRegShapeMiss(x)
			why := "inlined"
			if (x.kind == abi.ExitDeopt || miss) && r.jitTierHook() != nil {
				// What the callee's instruction failed on, before Go runs
				// it: the tier trace's.
				why += "/" + r.jitTierDeoptWhy(f, x.cl.reg, x.wb, x.pc, 0, jitSiteUnknown)
			}
			var learned bool
			v, err, learned = r.jitRegInlineLeft(f, x, owner, miss)
			l := s.regLearnedOf(r.jitRegKeyOf(cl))
			switch {
			case x.kind == abi.ExitDeopt || miss || x.callMiss:
				// A guard's failure: the owner's code invalid from here, as
				// at one of its own (jitRegLeft). So too a property site's
				// shape the code was not compiled for, which the site's
				// learning took (jitRegInlineLeft).
				r.jitRegInvalidate(cl, owner, why, jitTierSite{x.cl, x.pc, at})
			case learned:
				// The callee's feedback learned what the owner's code was
				// not compiled for: compiled again for it (jitRegReopt).
				r.jitRegReopt(cl, owner)
			case x.threw && !atSite && !owner.life.reopt && slices.ContainsFunc(l.nativeCalls, func(y jitInline) bool { return int(y.pc) == at && y.forEach && !y.cbLeft }):
				// A loop's callback that threw, inlined in the loop: counted
				// against its inlining there (jitInlineLeft's cbLeft) --
				// left inlined, a callback that throws at every call left
				// native code at each.
				r.jitInlineLeft(l, at)
				if l.inlineReopt {
					l.inlineReopt = false
					r.jitRegReopt(cl, owner)
				}
			case atSite || x.threw || owner.life.reopt || x.kind == abi.ExitPoll:
				// Left at a site of the callee's -- or by code to be
				// compiled again, which may be what it leaves for -- not
				// for being inlined; or left to throw, which the callee's
				// own code, called natively, leaves native code for just
				// the same: a read of null's property, at a site the
				// callee's own code made megamorphic deoptimizing for it
				// (jitDeoptSeenOp), had had constructs' Vs called natively
				// after 16 throws. Or at a poll, which comes as often
				// whatever the callee does: a pause, not the inlining's cost.
			default:
				// Left with nothing to learn: counted against inlining the
				// callee at the call (jitInlineLeft, jitInlineExits): past
				// it the call is a native call in the code compiled next. A
				// closure the owner makes, inlined where it calls it and
				// not made (madeInline), is counted at that call as
				// Inline's callees are: past the rule it is made and
				// called, its call's shape no longer given (CallShape's
				// notInline) -- one whose reads of its arguments past the
				// call's count are Go's had left native code at every call.
				if k := owner.keep; k != nil && !slices.ContainsFunc(l.inlines, func(y jitInline) bool { return int(y.pc) == at }) &&
					slices.ContainsFunc(k.made, func(t *closure) bool { return t.fn == levels[0].cl.fn }) {
					l.took()
					l.inlines = append(l.inlines, jitInline{pc: int32(at), cl: jitWeakClosureOf(levels[0].cl), tmpl: jitTemplateOf(levels[0].cl)})
				}
				r.jitInlineLeft(l, at)
				if l.inlineReopt {
					l.inlineReopt = false
					r.jitRegReopt(cl, owner)
					r.jitRegInlineDue(owner)
				}
			}
		} else {
			var next int
			if k == n-1 && answer.whole {
				// An operator's or a comparison's routine's answer, or
				// what its operands' conversion threw (jitInlineOperated).
				next, _, err = r.regFinishWhole(x.wb, answer)
			} else {
				next, _, err = r.regFinishCall(f, x.cl.reg, x.wb, x.pc, v, err)
			}
			if err == nil {
				v, err = r.runRegFor(f, x.cl.reg, next)
			}
		}
		if err == errRegRestart {
			// Its frame given to a callee in place by a call in tail
			// position (regRestartRun).
			v, err = r.regRestartRun(f)
		}
		r.jitRegPopLevel(f, x.wb, false)
		if k == 0 && loopFrame {
			// Its callee finished: the built-in's frame goes.
			r.frameDepth--
		}
		if err == errTailCall {
			v, err = r.regTailRest()
		}
		if x.construct && err == nil && !v.IsObject() {
			// A construction's result is its receiver, unless an object.
			v = x.this
		}
	}
	r.closeHeld(held)
	r.stackTopBack(saved)
	s.codePaused = wanting
	return v, err, true
}

// jitRegLeftAtSite reports whether the innermost inlined level x left, at a
// host exit, for a site of its own rather than for being inlined: a
// property's read or write whose site is not megamorphic -- a shape its
// cases lack, a receiver whose read throws -- or a construction whose pool
// ran out, which Go fills again. Neither counts against inlining the callee
// (jitInlineLeft): a callee reading a property of the null its caller
// passes now and then, a TypeError the caller catches, had been called
// natively after 16 of them.
func (r *Runtime) jitRegLeftAtSite(x *jitRegInlineLevel) bool {
	rc := x.cl.reg.rc
	if x.kind != abi.ExitHost || x.pc < 0 || x.pc >= len(rc.Code) {
		return false
	}
	w := rc.Code[x.pc]
	l := r.jit.regLearnedOf(r.jitRegKeyOf(x.cl))
	switch w.Op() {
	case bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetMethodW, bytecode.RSetProp, bytecode.RAddProp, bytecode.RAddPropI,
		bytecode.RInstanceOf, bytecode.RInstanceOfNext, bytecode.RDefineField:
		return r.jitRegShapeMiss(x)
	case bytecode.RNewW:
		for _, t := range jitTargets(l) {
			if int(t.pc) == x.pc && t.pool != nil && !t.byCode && t.pool.Count == 0 {
				return true
			}
		}
	}
	return false
}

// jitRegShapeMiss reports whether the innermost inlined level x left at a
// host exit at a property's read or write whose site is not megamorphic: a
// shape its cases lack, a site that knew none, a receiver whose read
// throws; or at an instanceof whose constructor is of such a shape. It is a
// map check's failure, as a guard at a site of the code's own is
// (jitRegDeoptSeen), learned as one, the code that inlined the callee
// invalidated, compiled again with the site's cases once the interpreter
// has spent a budget. Taken for the callee's site alone, not the owner's
// code's, AWFY's Dictionary.at, compiled while DeltaBlue ran
// with hashFn inlined for its keys' customHash, left at its read for
// Havlak's keys at every call, never compiled again; its native callers
// stopped calling it (jitRegUnwound), and the interpreter ran it, two
// million calls a run.
func (r *Runtime) jitRegShapeMiss(x *jitRegInlineLevel) bool {
	rc := x.cl.reg.rc
	if x.kind != abi.ExitHost || x.pc < 0 || x.pc >= len(rc.Code) {
		return false
	}
	w := rc.Code[x.pc]
	switch w.Op() {
	case bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetMethodW, bytecode.RSetProp, bytecode.RAddProp, bytecode.RAddPropI:
	case bytecode.RInstanceOf, bytecode.RInstanceOfNext:
		// Its read of its constructor's Symbol.hasInstance
		// (jitRegInstanceOp).
	case bytecode.RDefineField:
		if regKeyedSite(x.cl.reg, x.cl, x.pc) == nil {
			return false
		}
	default:
		return false
	}
	if jitRegSiteGaveUp(x.cl, x.cl.reg, x.pc) {
		return false
	}
	l := r.jit.regLearnedOf(r.jitRegKeyOf(x.cl))
	if p := jitPolyAt(l.poly, x.pc); p != nil {
		if p.mega {
			return false
		}
		if len(p.accessors) != 0 {
			// An inlined caller that could not inline the getter emits an
			// intentional ExitHost here even when the receiver already matches
			// p.accessors: do not treat that as a shape miss or poison p.mega.
			if op, ok := r.jitRegPropOp(&frame{cl: x.cl}, x.cl.reg, x.wb, x.pc); ok && op.recv.IsObject() {
				o := op.recv.Object()
				if a, ok := r.jitAccessorCaseOf(o, r.objShape(o), op.key, op.write); ok &&
					slices.ContainsFunc(p.accessors, func(k jitAccessorCase) bool { return k.set == a.set && k.shape == a.shape }) && r.jitAccessorKnown(p, a.fn, a.set) {
					return false
				}
			}
		}
	}
	return true
}

// jitRegInlineLeft finishes f, the innermost inlined callee's frame, from
// where it left (x), in the interpreter, learning from it as from an exit
// of its own code (jitRegLeft), what it learns its function's own: a
// guard's failure; a property site's shape the code was not compiled for
// (miss, jitRegShapeMiss), learned as a guard's; the cases of a property
// site Go ran a host operation at; a loop's poll. learned says it learned
// what the code inlining it, owner, is to be compiled again for.
func (r *Runtime) jitRegInlineLeft(f *frame, x *jitRegInlineLevel, owner *jitRegEntry, miss bool) (v Value, err error, learned bool) {
	s := r.jit
	c := x.cl.reg
	pc := x.pc
	switch x.kind {
	case abi.ExitDeopt:
		s.guards++
		if x.site < 0 {
			r.jitRegSiteDeopted(f, c, owner, x.wb, pc, jitSiteEntry)
			r.jitRegEntrySeen(f, pc)
		} else {
			// An operator whose operands met nothing, which deoptimizes for
			// it (ssa's unseen): what it meets the lattice learns
			// (jitRegSiteDeopted), the site not built generic for it.
			unseen := jitLatticeUnseen(x.cl, c, pc)
			// A call in tail position no run had made deep, arrived at
			// deep (ssa's tailUnmarked): noted, the code compiled again
			// with the frame left out there, the call inlined as before.
			deep := r.frameDepth >= tailCallDepth && jitRegTailCallAt(c, pc)
			if deep {
				r.regTailRan(x.cl, c, regAt(c.code, pc))
			}
			r.jitRegSiteDeopted(f, c, owner, x.wb, pc, jitSiteGuard)
			if !r.jitRegInlinePolyMissed(f, c, x.wb, pc) {
				r.jitRegDeoptLearn(f, c, owner, x.wb, pc, !unseen && !deep)
			}
		}
		learned = true
	case abi.ExitHost:
		// Counted once, where the run left (jitRegLeft): counted here
		// too, each such exit had been two.
		f.pc = uint32(pc) + 1
		s.noteRegHost(c, pc)
		if miss {
			// Learned as a guard's failure at the site, before Go makes the
			// read or the write, which fills its cache.
			s.shapeHosts++
			r.jitRegSiteDeopted(f, c, owner, x.wb, pc, jitSiteGuard)
			r.jitRegDeoptSeen(f, c, owner, x.wb, pc)
		}
		l := s.regLearnedOf(r.jitRegKeyOf(x.cl))
		before, failed := l.polyReopt, len(l.failed)
		// An addition that met a string, learned as at the callee's own
		// host exit (jitRegStringAddSeen): Go's from the next lowering on.
		// Not learned, a closure's s += x inlined had left native code at
		// each call until the call was no longer inlined.
		str := r.jitRegStringAddSeen(l, c, x.wb, pc)
		// A loose equality of an object and a primitive, or a relational
		// comparison of an object, learned as at the callee's own host exit
		// (jitRegCompareSeen): from the next lowering on its routine
		// compares it, called from the inlined frame (ssa's wholeAt).
		// Not learned, isEOF(x)'s x == EOF inlined had left native code at
		// each call.
		str = r.jitRegCompareSeen(l, c, x.wb, pc) || str
		// An operator that met an object, whose conversion may run script.
		str = r.jitRegObjectArithSeen(l, c, x.wb, pc) || str
		// An operator whose operands met what the callee's lattice had not
		// (ssa.OperandFeedback), learned before Go makes it.
		widened := r.jitLatticeWiden(x.cl, c, x.wb, pc)
		seen := r.jitRegHostSeen(f, c, x.wb, pc)
		// The function a forward calls, f of f.apply(x, arguments), before
		// Go writes its register (jitRegLeft's).
		var callee Value
		forward := false
		if w := regAt(c.code, pc); w.Op() == bytecode.RApplyArgs && x.wb+int(w.B())+2 < len(r.stack) {
			callee, forward = r.stack[x.wb+int(w.B())], true
		}
		fn := r.jitRegCallee(c, x.wb, pc)
		// A call whose functions the callee's code learned, which the
		// owner's code checks for, that met another: a check's failure,
		// the owner's code invalid, as a guard of its own call's makes it
		// (jitRegInlined), the callee's own code learning the function
		// where it meets it. Counted against inlining the callee instead,
		// a recursion's levels whose code inlined it left at each call of
		// it -- a walker's walk inlined in the function its visitor's
		// kind calls, met by a new visitor, at most of a tree's nodes.
		// Taught the callee's learning here, its own code, meeting the
		// function next, took it for one it was taught at an exit and was
		// invalidated too.
		switch w := regAt(c.code, pc); w.Op() {
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RNewW:
			if x.wb+int(w.A()) < len(r.stack) {
				t := r.stack[x.wb+int(w.A())]
				miss := false
				for i := range l.nativeCalls {
					y := &l.nativeCalls[i]
					if int(y.pc) != pc || y.forEach || y.via {
						continue
					}
					miss = true
					if t.IsObject() && (y.obj.is(t.Object()) || y.byCode && r.objFn(t.Object()) != nil &&
						r.objFn(t.Object()).closure != nil && y.cl.fn == uintptr(unsafe.Pointer(r.objFn(t.Object()).closure.fn))) {
						miss = false
						break
					}
				}
				// Only one native callers may call: any other -- a
				// built-in, a bound function -- Go calls, as the root's
				// call's (jitRegGenericSeen). A non-object -- a number, a
				// string, null -- is none either: Go's call throws its
				// TypeError.
				if miss {
					var fd *funcData
					o := t.Object()
					if o != 0 {
						fd = r.objFn(o)
					}
					miss = fd != nil && fd.closure != nil && fd.closure.reg != nil && r.jitRegCallable(o, fd.closure, fd.closure.reg, int(w.X()))
				}
				x.callMiss = miss
			}
		}
		// Asked before Go makes the call, whose callee may take the window.
		tailTaken := jitRegTailCallAt(c, pc) && r.jitRegTailTaken(x, l)
		next, ran, err := r.regWhole(f, c, x.wb, pc)
		if !ran {
			break
		}
		if at := regAt(c.code, pc); jitRegCallExits(c.rc, pc, at) {
			// Made: no more a call seldom made (InlineExit), as at the
			// callee's own exit (jitRegCallSeenOf). Unmarked, the first
			// invocation of a caller to reach it at n sites was compiled
			// again at each to go on after it, each time with an exit at
			// every other.
			l.regCallMade(len(c.rc.Code), pc)
		}
		if seen.write && err == nil {
			r.jitRegWriteSeen(f, c, owner, pc, seen)
		}
		// A forward to a function the inlined code was not compiled for,
		// which Go made: its target learned for the callee, the owner
		// compiled again for it (jitRegCallSeen), as at a forward of the
		// owner's own. Not learned, a forwarding constructor inlined, its
		// initialize replaced, left at each construction until the call was
		// no longer inlined. Other calls are not: one an inlined callee
		// leaves to Go -- throw new Error(...)'s, a call never seen made
		// (InlineExit) -- is left so by design, and counts as it did.
		called := forward && err == nil && r.jitRegCallSeen(f, c, owner, pc, callee)
		// A call of a function native callers never call, which Go calls
		// from native code once the owner is compiled again
		// (jitRegGenericSeen): it had left at each.
		called = called || err == nil && fn != 0 && r.jitRegGenericSeen(l, pc, fn)
		// The site met what the code inlining it was not compiled for --
		// its own code's to be compiled again for too (polyReopt) -- or
		// a value not a number at a read the code takes for a number's
		// (jitNumberMissed), which a guard of the callee's own code
		// deoptimizes for but one inlined leaves to Go at, the read
		// generic once compiled again: str's in callsGo, of a string, had
		// left at each. A change of its caches alone is not: the stack
		// form's code is compiled again for none (its mark only delays a
		// compile, jitLearnedMark), and counted so, each exit had the
		// code inlining it compiled again for what the interpreter's run
		// of the callee filled.
		learned = !before && l.polyReopt || len(l.failed) != failed || seen.elem || str || called || widened
		if err != nil {
			// A call in tail position that gave its frame to its callee, or
			// gave it up, is no throw: it counts as any other exit does,
			// where the function's own code, called natively, makes the call.
			x.threw = !tailTaken || err != errRegRestart && err != errTailCall
			return Undefined, err, learned
		}
		if r.stopped != nil {
			return Undefined, r.stopped, learned
		}
		pc = next
	case abi.ExitPoll:
		s.budgets++
		r.fillEdges(s.backEdgeBudget())
		if err := r.checkInterruptPoll(); err != nil {
			return Undefined, err, false
		}
	}
	s.interpreted++
	if cc := f.cl.closureCode; cc != nil && cc.jitBLMap != 0 {
		s.inBaseline++
	}
	if s.reporting {
		s.regEndWhy = "inlined callee left"
		s.noteRegEnded(c, pc)
	}
	v, err = r.runRegFor(f, c, pc)
	return v, err, learned
}

// jitRegTailTaken reports whether the code of x's function itself, called
// natively, makes the call in tail position at x's exit, deep in the stack:
// l is what the function learned. An exit that code would make too is not
// the inlining's cost.
//
// The code makes no such call where it does not give up its own frame
// (jitcompile.GivesFrame), as of a function that reads arguments: called
// natively from then on, one inlined at a call run deep for a while left
// native code there all the same, and its calls where the stack is shallow
// took five times the instructions.
//
// Where it does, it jumps to a function it was compiled to call (mir's
// windowTailJump), and to any other through its link
// (genericWindowTailJump), unless the link's flags forbid it
// (abi.LinkNoTail): a call of several arrows, whose inlined code calls each
// natively once it has code, was made natively and left at most of them
// from then on. So too where the call has met more functions than its code
// calls by their sites (jitCallTargets) and one of those known is of such
// flags: the next may be another such, whichever this exit's is.
//
// Nor is the exit at a function that has no code yet (jitRegCodeToCome) the
// inlining's cost: the inlined code calls it natively as soon as it has
// code, and counted, exits that end so would end the inlining for good.
func (r *Runtime) jitRegTailTaken(x *jitRegInlineLevel, l *jitEntry) bool {
	if !jitcompile.GivesFrame(x.cl.fn) {
		return false
	}
	w := regAt(x.cl.reg.code, x.pc)
	at := x.wb + int(w.A())
	if at+1 >= len(r.stack) || !r.stack[at].IsObject() {
		return false
	}
	o := r.stack[at].Object()
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.closure.reg == nil || fd.closure.closureCode == nil {
		return false
	}
	if life, ok := r.jitRegCodeToCome(fd.closure); ok {
		r.jitRegExitCredited(fd.closure, life)
		return false
	}
	if !r.jitRegCallable(o, fd.closure, fd.closure.reg, int(w.X())) {
		return false
	}
	n, known, forbids := 0, false, false
	for i := range l.nativeCalls {
		y := &l.nativeCalls[i]
		if int(y.pc) != x.pc || y.forEach || y.via || !y.learned() {
			continue
		}
		n++
		known = known || y.obj.is(o) || y.byCode && y.sameCode(fd.closure)
		if cl := y.closure(); cl != nil && cl.reg != nil && r.jitRegLinkFlags(cl, cl.reg)&abi.LinkNoTail != 0 {
			forbids = true
		}
	}
	if n < jitCallTargets && jitCallFeedOf(x.cl, int(w.C())).flags&jitFeedMega == 0 {
		if known {
			return true
		}
	} else if forbids {
		return false
	}
	flags := r.jitRegLinkFlags(fd.closure, fd.closure.reg)
	return flags&abi.LinkNoTail == 0 && (flags&abi.LinkCoerce == 0 || w.Op().MethodCall() && r.stack[at+1].IsObject())
}

// jitRegCodeToCome reports whether cl's function, which has no code its
// callers could call, will have it once it has run often enough:
//
//   - never compiled, or let go of by the cache and seen so by a call, which
//     cleared the template (jitRegLetGoOf): its returns count its budget down
//     and send its next call to Go (regTickRet, jitRegCallTier);
//   - parked, or let go of, its template naming the code still: its next call
//     is Go's, which puts the code back (jitRegUnpark) or sees that it was
//     let go of (jitRegEnter);
//   - invalidated: as one never compiled, on the fresh budget
//     jitRegInvalidate gave it;
//   - with code for a frame's loop alone (frameOnly): a call compiles the
//     function's in its place (jitRegEnter, jitRegHot).
//
// A compile thrown away in the background leaves it one of these, its budget
// begun anew. But nothing brings the code of one the JIT's memory has no
// room for, until the cache lets some code go (jitEntry's deferred), or ever
// (jitCompiles); nor of one whose template names code still that is judged
// slow, parked or let go of, which Go's calls decline before they look
// (jitRegDeclines), or that is invalid, for another of the function's
// templates cleared: its returns count nothing. One with code its native
// callers no longer call (notNative) has code, and one refused for its host
// operations alone (hostOnly) waits for none. One refused outright is
// jitRegCallable's to say: this is asked first, at every exit until the
// callee has code. life is the function's state, nil for none.
func (r *Runtime) jitRegCodeToCome(cl *closure) (life *jitEntry, ok bool) {
	switch e := cl.closureCode.jitReg; {
	case e == nil:
		// None by this template: another's of the function's, or a refusal.
		if e = r.jit.regCache[r.jitRegKeyOf(cl)]; e != nil && !e.invalid && !e.frameOnly {
			return nil, false
		}
	case !e.frameOnly && (e.cached || e.life.entrySlow && !e.life.reopt):
		return nil, false
	}
	life = r.jitRegLifeIfAny(cl)
	return life, (life == nil || !life.deferred || life.generation != r.jit.generation) && jitCompiles(cl.fn, r.jitBudget())
}

// jitTailExitWork is the work of an exit made for want of a callee's code, in
// the unit budgets count, instructions of register code: an exit takes some
// 10,800 instructions of amd64's where nothing else follows it, and one of
// register code some 65 in the interpreter, the median of six programs whose
// own are 36 to 101. So it is known to a factor of two. Higher, callees are
// compiled earlier, for a price where they then are not called much:
// at 600, Web Tooling's postcss takes 0.1% more instructions.
const jitTailExitWork = 170

// jitRegExitCredited spends jitTailExitWork of the budget of cl's function,
// life its state, for an exit made for want of its code (jitRegCodeToCome):
// work done for the function, which its runs' own (regTickRet) say nothing
// of. A function that returns early, 13 instructions into 60, is called 1,840
// times before its runs have spent its budget, each call an exit. The budget
// ends by it as by the function's runs: its next call is sent to Go, which
// compiles it (jitRegCallTier). It counts as no run (jitRegInvoked), nor
// toward feeding the function's caches again (life's refeed). A budget not
// begun, and that of a function with code, refused, or whose compile waits
// in the background, is left alone.
func (r *Runtime) jitRegExitCredited(cl *closure, life *jitEntry) {
	cc := cl.closureCode
	if life == nil || !life.warming && !life.invalid || cc.jitReg != nil || cc.jitRegRefused || cc.jitRegTickSet == math.MaxInt64 ||
		r.jit.inFlight() && r.jit.regPendingJobs[r.jitRegKeyOf(cl)] != nil {
		return
	}
	// The runs counted since the count was armed spent first, and the count
	// armed again with what is left.
	left := cc.jitRegTick
	if !life.fedArmed {
		// Not where it counts the feedback's budget (jitRegArmFed).
		left -= jitTailExitWork
	}
	life.invoked, life.tierBudget = jitRegInvoked(cl, life), life.tierBudget-jitRegTicked(cc)-jitTailExitWork
	if life.refeed != 0 {
		life.refeed -= jitTailExitWork
	}
	jitRegArmTicks(cc, max(min(left, life.tierBudget), 1))
	if life.tierBudget <= 0 {
		cc.jitEnters = true
	}
}

// calleeCtxOf is the context the callee of the native call the code in
// context i makes runs in: the next, a call made from inlined frames' too
// (its depth counts them, its state describes them).
func (s *jitState) calleeCtxOf(i int) int {
	return i + 1
}

// callerCtxOf is the context of the code whose native call runs in
// context i: the level its frame record names (callerByRecord), or, for a
// level whose record names none -- the handlers' callee, Go's --
// callerCtxByIndex's.
func (s *jitState) callerCtxOf(i int) int {
	if j, ok := s.callerByRecord(i); ok {
		return j
	}
	return s.callerCtxByIndex(i)
}

// callerByRecord is the context of the level whose native call made the
// level in context i, by i's frame record (jitRegWalk): the one before,
// whose window the record names; false where the record names no caller
// in optimized code, or no such context.
func (s *jitState) callerByRecord(i int) (int, bool) {
	if i <= 0 || i >= len(s.ssaCtxs) {
		return 0, false
	}
	c := s.ssaCtxs[i]
	if jitLevelOf(c).Live() != abi.LiveCall {
		return 0, false
	}
	// Its record below where its frame begins: a generator's level's
	// below the room past its step's frame (mir's genFrame).
	w, ok := s.rt.jitRegWalk(int(jitLevelOf(c).Base()))
	if !ok {
		return 0, false
	}
	j := i - 1
	if j < 0 || uintptr(jitLevelOf(s.ssaCtxs[j]).Locals()) != w.window {
		return 0, false
	}
	return j, true
}

// callerCtxByIndex is callerCtxOf by the contexts' order: the one before
// i.
func (s *jitState) callerCtxByIndex(i int) int {
	return i - 1
}

// jitRegCallSite is the register code and pc of the call the code in
// context i, c, makes natively: c's at its call, or, for a call made from
// a callee c inlined, the innermost inlined frame's (jit.CallInlines).
func (r *Runtime) jitRegCallSite(i int, c *regCode) (*regCode, int) {
	ctx := r.jit.ssaCtxs[i]
	rpc, _ := jit.CallPC(ctx)
	ins, _ := jit.CallInlines(ctx)
	if len(ins) == 0 {
		return c, int(rpc)
	}
	in := &ins[len(ins)-1]
	if cl := jitInlineClosure(in); cl != nil && cl.reg != nil {
		return cl.reg, int(in.PC)
	}
	return nil, 0
}

// jitRegCallSiteOf is jitRegCallSite of the call whose state is st, made by
// the code c of a level whose operands' first is stack, as the frame
// record of the call's callee names them (jitRegChain), with no context.
func (r *Runtime) jitRegCallSiteOf(st *abi.CallState, stack uintptr, c *regCode) (*regCode, int) {
	if st == nil {
		return nil, 0
	}
	ins, _ := jit.CallInlinesOf(st, stack, uintptr(unsafe.Pointer(unsafe.SliceData(r.stack))))
	if len(ins) == 0 {
		return c, int(st.PC)
	}
	in := &ins[len(ins)-1]
	if cl := jitInlineClosure(in); cl != nil && cl.reg != nil {
		return cl.reg, int(in.PC)
	}
	return nil, 0
}

// jitRegInlineDue has owner's code, to be compiled again (jitRegReopt) for a
// callee inlined in it that left native code past jitInlineExits with nothing
// to learn -- the call made natively in the code compiled next
// (jitInlineLeft) -- compiled again at once, not after the budget the
// feedback it learned settles over (jitRegLearnedDue): code that leaves at
// every call of the callee (V8-like: V8's code at a call with no feedback
// deoptimizes at the first such call). Once a code (jitRegEntry's inlineDue),
// and the code compiled next does not inline the callee at the call
// (jitInlineLeft's notInline). Waiting on the budget, Typescript's
// walkListChildren, with AstWalker's walk inlined, left native code at walk's
// call of its pre callback at every call for ten thousand of its runs.
func (r *Runtime) jitRegInlineDue(owner *jitRegEntry) {
	if owner == nil || owner.inlineDue || owner.life == nil || !owner.life.reopt {
		return
	}
	owner.inlineDue = true
	owner.life.reoptNow = true
	r.jit.inlineDueNow++
}

// JITInlineDueNow is how many compiles again were asked for at once for an
// inlined callee that left native code at every call (jitRegInlineDue).
func (r *Runtime) JITInlineDueNow() uint64 {
	if r.jit == nil {
		return 0
	}
	return r.jit.inlineDueNow
}

// jitInlineClosure is the closure of inlined frame in, which the code that
// inlined it keeps alive.
func jitInlineClosure(in *abi.ExitInline) *closure {
	return *(**closure)(unsafe.Pointer(&in.Closure))
}

// jitInlineCallee is the closure an inlined level runs and its function
// object: of the value its caller's call called, a function of the template
// cl's code -- cl itself, or the closure made in its place. A value that is
// not has the frame made with cl and no function object, and is a fault,
// which a test's runtime panics at.
//
// The function's template has register code, always: the check that took the
// call into the inlined body compared it (jitCodeWord), or the function
// itself, which had it as the code was compiled for it. One without is a
// fault as any other value is.
func (r *Runtime) jitInlineCallee(called Value, cl *closure) (*closure, Object) {
	if called.IsObject() && called.Object() != 0 {
		o := called.Object()
		if fd := r.objFn(o); fd != nil && fd.closure != nil && fd.closure.fn == cl.fn && fd.closure.reg != nil {
			cl = fd.closure
		}
		if r.runsClosure(o, cl) {
			return cl, o
		}
	}
	if r.test != nil {
		panic("vm: an inlined callee's function is not where its call is")
	}
	return cl, 0
}

// jitRegCallFrames pushes, past the frames below, the VM's frames of the
// inlined frames the native call the code in context i makes is made from
// (jit.CallInlines), the outermost first, as the interpreter's frames are
// while the call runs, each past the call it makes: its window written
// from the call's state (jit.CallSlots) -- slots of the frame past the
// code's own window, which nothing else writes while the call is under
// way -- its function the one the code inlined it for and its receiver as
// an exit's frames have them (jitRegInlined). c is the code's register
// code, whose call the outermost is inlined at. It appends the frames to
// frames: none for a call of the code's own frame.
func (r *Runtime) jitRegCallFrames(i int, c *regCode, frames []*frame) []*frame {
	ctx := r.jit.ssaCtxs[i]
	ins, first := jit.CallInlines(ctx)
	if len(ins) == 0 {
		return frames
	}
	r.jit.showing++
	defer r.jit.shown()
	jit.CallSlots(ctx, int(ins[0].Base), func(slot int, word, big uint64) {
		if k := first + slot; k >= 0 && k < len(r.stack) {
			r.jitCheckRecorded(slot, word, big)
			r.stack[k] = r.jitRecordValue(word, big)
		}
	})
	rpc, _ := jit.CallPC(ctx)
	return r.jitRegInlinedFrames(ins, first, c, int(rpc), frames)
}

// shown is the end of what showing was raised for, by a panic too.
func (s *jitState) shown() { s.showing-- }

// jitCheckRecorded panics, in a test's runtime, where word, which a call's state
// has a frame's register slot be, is what the tests' compiles write to a spill
// slot before the call has saved a register there (mir's spendSaves): the code
// came to the call of Go by a way that saves none, and the frame's register
// would be an earlier call's word.
func (r *Runtime) jitCheckRecorded(slot int, word, big uint64) {
	if r.test != nil && big == 0 && mir.IsSpillPoison(word) {
		panic(fmt.Sprintf("vm: a call's state has register %d in a spill slot that holds %#x, which nothing has been saved to", slot, word))
	}
}

// jitRecordValue is the value a native call's description has of word: the
// value itself, or, big saying it is an unboxed BigInt's bits
// (abi.RecordBigI64, RecordBigU64), the BigInt.
func (r *Runtime) jitRecordValue(word, big uint64) Value {
	switch big {
	case abi.RecordBigI64:
		return r.shortBig(int64(word))
	case abi.RecordBigU64:
		return r.shortBigMag(false, word)
	}
	return Value(word)
}

// jitRegCallFramesOf is jitRegCallFrames of the call whose state is st,
// made by the code c of a level whose window is window and whose
// operands' first is stack, as the frame record of the call's callee
// names them (jitRegChain): the call's state read with no context of the
// level's, the run's, run, for the words every level shares.
func (r *Runtime) jitRegCallFramesOf(run *abi.Context, st *abi.CallState, window, stack uintptr, c *regCode, frames []*frame) []*frame {
	if st == nil {
		return frames
	}
	ins, first := jit.CallInlinesOf(st, stack, uintptr(unsafe.Pointer(unsafe.SliceData(r.stack))))
	if len(ins) == 0 {
		return frames
	}
	wi, ok1 := r.jitStackIndex(window)
	si, ok2 := r.jitStackIndex(stack)
	if !ok1 || !ok2 {
		return frames
	}
	r.jit.showing++
	defer r.jit.shown()
	jit.CallSlotsOf(run, st, unsafe.Pointer(&r.stack[wi]), unsafe.Pointer(&r.stack[si]), int(ins[0].Base), func(slot int, word, big uint64) {
		if k := first + slot; k >= 0 && k < len(r.stack) {
			r.jitCheckRecorded(slot, word, big)
			r.stack[k] = r.jitRecordValue(word, big)
		}
	})
	return r.jitRegInlinedFrames(ins, first, c, int(st.PC), frames)
}

// jitRegInlinedFrames pushes the frames of the inlined frames ins, their
// slots from first on in the VM's stack, of a call code c makes at its
// register pc rpc (jitRegCallFrames). A frame's function is the one its call
// checked (Callee) or, of a call that checked its code alone (ByCode), its
// slot 0, which every state inside such a frame names. A callback the caller
// makes itself has neither, its slot 0 whatever was there: it is given its
// function where an exit's frames are made (jitRegInlined, from the loop's
// operand), and never comes here, as no call is made natively from it, nor
// from a frame inlined in it (ssa's noCalls;
// TestJITCallFramesNameTheirFunction).
func (r *Runtime) jitRegInlinedFrames(ins []abi.ExitInline, first int, c *regCode, rpc int, frames []*frame) []*frame {
	caller, at := c, rpc
	for k := range ins {
		in := &ins[k]
		cl := jitInlineClosure(in)
		if cl == nil || cl.reg == nil {
			// None the code inlined a call made for: no frame's room.
			f := r.pushFrame()
			*f = frame{openUpvalues: f.openUpvalues[:0], handlers: f.handlers[:0]}
			frames = append(frames, f)
			caller = nil
			continue
		}
		wb := first + int(in.Base)
		called := r.stack[wb]
		if in.Callee != 0 {
			called = Obj(Object(in.Callee))
		}
		cl, callee := r.jitInlineCallee(called, cl)
		lv := jitRegLevel{cl: cl, c: cl.reg, wb: wb, inline: true, called: callee}
		if caller != nil && at < len(caller.rc.Code) {
			switch regAt(caller.code, at).Op() {
			case bytecode.RNewW:
				lv.construct, lv.this = true, r.stack[wb+1]
			case bytecode.RCallW, bytecode.RCallWT:
				r.jitRegPlainReceiver(callee, cl, wb)
			}
		}
		frames = append(frames, r.jitRegPushLevel(&lv, uint32(in.PC)+1))
		caller, at = cl.reg, int(in.PC)
	}
	return frames
}

// jitRegPopShown ends the frames jitRegCallFrames pushed, the last n of
// frames, which only show the levels: the VM's stack's top stays where the
// code's frame below has it.
func (r *Runtime) jitRegPopShown(frames []*frame, n int) []*frame {
	for k := len(frames) - 1; k >= len(frames)-n; k-- {
		frames[k].regKind = 0
		frames[k] = nil
		r.frameDepth--
	}
	return frames[:len(frames)-n]
}

// jitGoFrameCall reports whether the call of Go ctx's code makes inside an
// inlined callee (abi.GoCallState's Inline) is a call of a function the
// code makes from the inlined frame (ssa's frameCall), at a callee with no
// code native callers call or none of the call's functions: a plain call,
// a method's, a construction; or of an operator's or a comparison's
// routine, whose operands' conversions may call one (ssa's operates) --
// whose state the call wrote (abi.Context's
// CallState), describing the frames it is made from, the innermost the
// callee's. It compares the innermost frame alone, which another call of
// the same code may have too, below other frames: the state has to be the
// call's own (jitTopCall).
func jitGoFrameCall(ctx *abi.Context) bool {
	st := jitGoCallState(ctx)
	if st == nil || st.Inline == 0 || ctx.CallState == 0 {
		return false
	}
	switch ctx.GoOp >> abi.GoOpKindShift & 0xff {
	case 0, abi.GoCallMethod, abi.GoCallNew, abi.GoCallOperate, abi.GoCallCompare:
	default:
		return false
	}
	return jitStateInlined(ctx, st)
}

// jitStateInlined reports whether the state of the call ctx's code makes
// describes frames of inlined callees, the innermost the one st says the
// call is from.
func jitStateInlined(ctx *abi.Context, st *abi.GoCallState) bool {
	ins, _ := jit.CallInlines(ctx)
	if len(ins) == 0 {
		return false
	}
	in := &ins[len(ins)-1]
	return uintptr(in.Closure) == st.Inline && uint32(in.PC) == st.InlinePC
}

// jitRegGoCallInlined is jitRegGoCallMade for a call of a function native
// code makes from a callee its code inlined (jitGoFrameCall): made as the
// interpreter's slow path makes it, on the frames of the inlined callees
// it is made from, which Go makes of the call's state below the call
// (jitRegCallFrames), the innermost's register code and caches the
// call's, run's frame past its own call meanwhile -- as a stack trace
// shows them and the frames' depth counts them. A call that threw, or
// after which the code is invalid or due to be compiled again, or the
// runtime stopped, is left to the exit native code then takes, which makes
// the frames and goes on in the innermost with the answer (jitRegInlined),
// not the call made again.
func (r *Runtime) jitRegGoCallInlined(ctx *abi.Context, idx int, run jitRegRun) bool {
	s := r.jit
	st := jitGoCallState(ctx)
	if jitGoStaged(ctx.GoOp) {
		return r.jitRegOperatedInlined(ctx, idx, run)
	}
	ins, _ := jit.CallInlines(ctx)
	in := jitInlineClosure(&ins[len(ins)-1])
	if in == nil || in.reg == nil {
		return false
	}
	c, ipc := in.reg, int(st.InlinePC)
	if ipc >= len(c.rc.Code) {
		return false
	}
	w := regAt(c.code, ipc)
	op, argc, kind := w.Op(), int(w.X()), ctx.GoOp>>abi.GoOpKindShift&0xff
	switch {
	case op == bytecode.RCallW && kind == 0, op == bytecode.RCallMW && kind == abi.GoCallMethod, op == bytecode.RNewW && kind == abi.GoCallNew:
	case op == bytecode.RCallWT && kind == 0, op == bytecode.RCallMWT && kind == abi.GoCallMethod:
		// A call in tail position native code makes from the inlined frame
		// while the stack is shallow (ssa's missCalls), as rhCallWT makes
		// the ordinary call there: the frame's depth counts the inlined
		// ones.
		if r.frameDepth+len(ins) >= tailCallDepth {
			return false
		}
	default:
		return false
	}
	if jitRegWideCall(ctx.GoOp) || int(ctx.GoOp>>abi.GoOpArgcShift&0xff) != argc {
		return false
	}
	if (op == bytecode.RCallW || op == bytecode.RCallMW) && r.jitInClosure(jitGoArg(ctx, int(kind))) {
		// The calls of the callee after it the handlers' (jitIn), its
		// level given a native context for them, as for a call of its own
		// code's -- before the inlined frames are shown past the level's.
		r.jitInGoCall(ctx, idx, &run, jitGoArg(ctx, int(kind)))
	}
	top := r.stackTop
	end := top + 2 + argc
	if end > r.stackEnd && !r.growStack(end) {
		return false
	}
	if run.e != nil && run.e.life != nil {
		run.e.life.ssaStats.goCall(run.own)
	}
	rpc, _ := jit.CallPC(ctx)
	run.f.pc = uint32(rpc) + 1
	shown := r.jitRegCallFrames(idx, run.c, nil)
	f := shown[len(shown)-1]
	if f.cl == nil || f.cl.fn != in.fn {
		r.jitRegPopShown(shown, len(shown))
		return false
	}
	at := 0
	this := Undefined
	if kind == abi.GoCallMethod {
		this, at = jitGoArg(ctx, 0), 1
	}
	callee := jitGoArg(ctx, at)
	r.stack[top] = callee
	r.stack[top+1] = this
	for i := range argc {
		r.stack[top+2+i] = jitGoArg(ctx, at+1+i)
	}
	// With no entry: what an inlined site learned is not at the call's pc.
	r.noteRegGoCall(nil, 0, w, false, callee)
	r.stackTop, r.stackHigh = end, max(r.stackHigh, end)
	s.goCalls++
	last, shared := s.ssaCtx, s.ssaSharedGen
	var v Value
	var err error
	if op == bytecode.RNewW {
		v, err = r.regConstruct(nil, 0, r.stack[top], top, argc)
		// Ran, for every compile of the callee's code (regNewRan).
		r.regNewRan(f.cl, c, w.C())
	} else {
		v, err = r.regCallSlow(f, c, w, top, ipc)
		if err == errRegRestart {
			u := uint(r.frameDepth)
			v, err = r.regRerun(&r.frames[u/frameBlockSize][u%frameBlockSize], regFrameEnter, r.stackTop)
		}
		if err == errTailCall {
			v, err = r.regTailRest()
		}
	}
	if err == nil && op != bytecode.RNewW && r.jitInClosure(callee) {
		r.jitInLearn(ctx, callee)
	}
	if err == nil && r.stopped == nil {
		// One of the call's functions, which had no code for native
		// callers: compiled for them, as a call Go makes from the root's
		// frame has its known callee compiled (jitRegKnownCallee).
		// Without it, Richards' callees called from inlined frames were
		// called by Go for their whole warm-up, 2,800 calls a run.
		r.jitRegCallSeen(f, c, run.e, ipc, callee)
	}
	jitClearArgs(r.stack, top, end)
	r.stackTop = top
	r.jitRegPopShown(shown, len(shown))
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, run.f)
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(&run, idx) {
		s.regPending = jitGoPending{set: true, pc: int(rpc), ctx: idx, v: v, err: err, inline: true}
		return false
	}
	*jitGoKept(ctx) = v
	return true
}
