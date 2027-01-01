//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Register code's operations native code makes from what its feedback
// (jitRegFeedback) answers of them, by register pc.

// regDefined is the value the register instruction just before register pc
// rpc leaves in register reg, where that instruction reads a binding -- a
// global's (get_global), a captured one's (get_upval, get_upval_check) --
// or a data property of an object a read just before it gives so
// (get_prop), as it holds it now: what the code compiled for it checks it
// still reads. A namespace's constructor, new Flog.RayTracer.Vector(...),
// is three reads, each of the register the one before it wrote; seeded from
// the global alone, every construction of RayTrace's had been learned at a
// call of Go, one compile at a time.
func (f *jitRegFeedback) regDefined(rpc, reg int) (Value, bool) {
	if c := f.captured; c != nil && !slices.Contains(*c, int32(rpc)) &&
		rpc >= 1 && rpc <= len(f.rc.Code) && int(f.rc.Code[rpc-1].A()) == reg && jitRegReadsCapture(f.rc, rpc) {
		*c = append(*c, int32(rpc))
	}
	return f.regChainValue(rpc, reg, jitChainReads)
}

// regChainValue is regDefined's, following at most n reads in all.
func (f *jitRegFeedback) regChainValue(rpc, reg, n int) (Value, bool) {
	cl := f.fb.cl
	if cl == nil || n <= 0 || rpc < 1 || rpc > len(f.rc.Code) {
		return Undefined, false
	}
	w := f.rc.Code[rpc-1]
	if int(w.A()) != reg {
		return Undefined, false
	}
	switch w.Op() {
	case bytecode.RGetProp, bytecode.RGetPropNext:
		// A property of the object the read just before it left in the
		// register this one reads, its own data property's value now.
		site := int(w.C())
		if site >= len(f.rc.SiteName) || int(f.rc.SiteName[site]) >= len(cl.names) {
			return Undefined, false
		}
		recv, ok := f.regChainValue(rpc-1, int(w.B()), n-1)
		if !ok || !recv.IsObject() {
			return Undefined, false
		}
		prop := f.fb.r.objGetOwnVisible(recv.Object(), cl.names[f.rc.SiteName[site]])
		if !prop.ok() || prop.flags()&propAccessor != 0 {
			return Undefined, false
		}
		return prop.value(), true
	case bytecode.RGetGlobal, bytecode.RGetGlobalInstanceOf:
		name, ok := f.name(rpc-1, w.B())
		if !ok {
			return Undefined, false
		}
		return f.fb.r.jitGlobalValue(cl, name)
	case bytecode.RGetUpval, bytecode.RGetUpvalCheck:
		k := int(w.BC())
		caps := f.fb.r.jitCaptures(cl, f.fb.callee)
		if k >= len(caps) || caps[k] == 0 {
			return Undefined, false
		}
		if v := f.fb.r.getUpval(caps[k]); !v.IsUninitialized() {
			return v, true
		}
	}
	return Undefined, false
}

// jitRegReadsCapture reports whether the value regDefined finds at register
// pc rpc of rc comes of a captured binding: the first of the reads before it
// that follow one another reads one.
func jitRegReadsCapture(rc *bytecode.RegCode, rpc int) bool {
	for n := 1; n <= jitChainReads && rpc-n >= 0; n++ {
		switch rc.Code[rpc-n].Op() {
		case bytecode.RGetProp, bytecode.RGetPropNext:
			continue
		case bytecode.RGetUpval, bytecode.RGetUpvalCheck:
			return true
		}
		break
	}
	return false
}

// InstanceOf is ssa.InstanceOfFeedback's: the instanceof at the program's
// instruction pc (instanceof's Window Host), of the constructor the
// register instruction before it reads (regDefined) -- a captured binding's
// only where every function that may run the code captures the same
// (jitApart): is(K), function (o) { return o instanceof K }, made for two
// constructors and compiled for one of them left native code at each call of
// the other -- or, where that is none, of the layouts of the constructors
// its site has met (instanceOfLayouts), made natively along the value's
// prototypes: checked to have that constructor, or one of those layouts, its
// Symbol.hasInstance the realm's.
func (f *jitRegFeedback) InstanceOf(pc int) (ssa.InstanceOfSite, bool) {
	w, op, ok := f.at(pc)
	if !ok || op != ir.Host {
		return ssa.InstanceOfSite{}, false
	}
	return f.instanceOfAt(int(f.p.Origin[pc]), w)
}

// instanceOfAt is InstanceOf's answer for the register instruction w at
// register pc rpc, an instanceof's, of the register code alone: the
// snapshot asks it so, by register pc (jit_snapinstanceof.go).
func (f *jitRegFeedback) instanceOfAt(rpc int, w bytecode.RInstr) (ssa.InstanceOfSite, bool) {
	if w.Op() != bytecode.RInstanceOf && w.Op() != bytecode.RInstanceOfNext || f.fb.r.hasInstanceFn == 0 {
		return ssa.InstanceOfSite{}, false
	}
	cl := f.fb.cl
	if v, ok := f.regDefined(rpc, int(w.C())); ok && v.IsObject() &&
		(f.fb.callee != 0 || !jitApart(cl) || !jitRegReadsCapture(f.rc, rpc)) {
		return f.fb.instanceOfSite(v.Object())
	}
	if cl == nil || rpc >= len(f.rc.Aux) || int(f.rc.Aux[rpc]) >= len(cl.ic) {
		return ssa.InstanceOfSite{}, false
	}
	var p *jitPolySite
	if e := f.fb.e; e != nil {
		p = jitPolyAt(e.poly, rpc)
	}
	return f.fb.instanceOfLayouts(&cl.ic[f.rc.Aux[rpc]], p)
}

// IndexOf is ssa.IndexOfFeedback's: the search -- String.prototype's or
// Array.prototype's indexOf, lastIndexOf or includes, the realm's
// (jitSearchKind) -- the method call at the program's instruction pc last
// called, as its site's cache holds it (methodCall), and its kind. Go makes
// it from native code (ssa.GoIndexOf), and leaves what would run script to
// the call after an exit.
func (f *jitRegFeedback) IndexOf(pc int) (uintptr, int, bool) {
	return f.callsData().indexOf(pc, f.fb.keep())
}

// ParseInt is ssa.ParseIntFeedback's: the realm's parseInt, which the plain
// call of one argument at the program's instruction pc last called
// (methodCall), made of a number natively.
func (f *jitRegFeedback) ParseInt(pc int) (uintptr, bool) {
	return f.callsData().parseInt(pc, f.native(), f.fb.keep())
}

// BigString is ssa.BigStringFeedback's: BigInt.prototype.toString, the
// realm's own, which the method call at the program's instruction pc last
// called (methodCall), Go's from native code.
func (f *jitRegFeedback) BigString(pc int) (uintptr, bool) {
	return f.callsData().bigString(pc, f.fb.keep())
}

// jitRegCallMissed learns from a host exit of e's code at register pc
// rpc of c, its frame's window at wb, before Go runs the instruction: a
// replace's leaf met operands its check never takes (below) -- built
// generic, a call of Go, from the next compile on (jitNumberMissed),
// compiled again from here (jitRegReopt). A call of parseInt, the
// realm's, that native code makes of a number (ParseInt) needs nothing
// learned: it calls Go for anything else and goes on (ssa's
// parseIntCall).
func (r *Runtime) jitRegCallMissed(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) {
	if rpc < 0 || rpc >= len(c.rc.Code) {
		return
	}
	w := c.rc.Code[rpc]
	op := jitRegCallOp(w.Op())
	if op != bytecode.RCallW && op != bytecode.RCallMW || wb+int(w.A())+2+int(w.X()) > len(r.stack) {
		return
	}
	callee := r.stack[wb+int(w.A())]
	switch a := wb + int(w.A()) + 2; {
	case !callee.IsObject():
		return
	case op == bytecode.RCallMW && w.X() == 2 && r.strReplaceFn != 0 && callee.Object() == r.strReplaceFn:
		// The replace leaf's (Leaf), of a pattern that is no RegExp or a
		// template that is no string -- s.replace('b', f) -- which its
		// check never takes: left so, the call left native code at every
		// call.
		if pat, tmpl := r.stack[a], r.stack[a+1]; pat.IsObject() && r.objClass(pat.Object()) == ClassRegExp && tmpl.IsString() {
			return
		}
	default:
		return
	}
	l := r.jitRegLearnedFor(f, e)
	if jitHintHas(l.failed, int32(rpc), &l.hintSteps) {
		return
	}
	jitNumberMissed(l, rpc)
	r.jitRegReopt(f.cl, e)
}

var (
	_ ssa.InstanceOfFeedback = (*jitRegFeedback)(nil)
	_ ssa.IndexOfFeedback    = (*jitRegFeedback)(nil)
	_ ssa.ParseIntFeedback   = (*jitRegFeedback)(nil)
	_ ssa.BigStringFeedback  = (*jitRegFeedback)(nil)
	_ ssa.ClosureFeedback    = (*jitRegFeedback)(nil)
	_ ssa.CellsFeedback      = (*jitRegFeedback)(nil)
	_ ssa.PureBodyFeedback   = (*jitRegFeedback)(nil)
	_ ssa.ViaLeafFeedback    = (*jitRegFeedback)(nil)
)

// jitRegCodeIn reports whether the code making the call of Go in ctx, in
// context idx, is register code: a run of it (jitState's regRuns), or a
// native callee of one -- which calls only register code natively. Its exit
// PC is then a register pc.
func (r *Runtime) jitRegCodeIn(ctx *abi.Context, idx int) bool {
	s := r.jit
	switch jitLevelOf(ctx).Live() {
	case 0:
		return idx < len(s.regRuns) && s.regRuns[idx].f != nil
	case abi.LiveCall:
		return r.jitRegRootOf(idx) >= 0
	}
	return false
}

// jitRunOwnTop reports whether ctx, run idx's context, holds the run's
// own level's words: no native callee of it on top, whose words the run's
// context holds at a call of Go made with no view of the level
// (jitStubCall, jitHostCall).
func (r *Runtime) jitRunOwnTop(ctx *abi.Context, idx int) bool {
	root, ok := r.jitRunWindow(idx)
	return ok && uintptr(jitLevelOf(ctx).Locals()) == root
}

// jitRegRunCallee reports whether ctx is the context of the run in its
// own place among the levels, holding, at a call of Go, a native callee's
// words rather than the run's own level's: the level that made the call,
// its window not the run's (jitRunWindow), of which no view was made. Go
// reads that level from its window, its header and its frame record
// (jitRegRunTop), never as the run's own.
func (r *Runtime) jitRegRunCallee(ctx *abi.Context) bool {
	s := r.jit
	idx := int(jitLevelOf(ctx).Index())
	if jitLevelOf(ctx).Live() != 0 || ctx.ViewOf != 0 || idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx || jitLevelOf(ctx).Locals() == nil {
		return false
	}
	root, ok := r.jitRunWindow(idx)
	return ok && uintptr(jitLevelOf(ctx).Locals()) != root
}

// jitRegPlainSet is, for a call of Go register code makes in ctx, in
// context idx (reg), a set_prop's write or a get_prop's read
// jitGoCallPlain may make without a frame (jitPlainWrite, jitPlainRead):
// the code's closure -- the run's, or a native callee's -- and the write
// or the read, its site's name and its cache, of the register instruction
// at its register pc, an inlined callee's its own; a nil closure where it
// is none.
func (r *Runtime) jitRegPlainSet(ctx *abi.Context, idx int, st *abi.GoCallState) (*closure, jitInstr, bool) {
	s := r.jit
	live := jitLevelOf(ctx).Live()
	if live == 0 {
		if idx >= len(s.regRuns) || s.regRuns[idx].f == nil {
			return nil, jitInstr{}, false
		}
	} else if live != abi.LiveCall || len(s.regRuns) == 0 || r.jitRegRootOf(idx) < 0 {
		return nil, jitInstr{}, false
	}
	var cl *closure
	var c *regCode
	var owner *jitRegEntry
	bridged := s.jitBridgedCtx(ctx) != nil
	if live == 0 && (!bridged && s.regRuns[idx].win != 0 && uintptr(jitLevelOf(ctx).Locals()) == s.regRuns[idx].win ||
		(bridged || s.regRuns[idx].win == 0) && r.jitRunOwnTop(ctx, idx)) {
		run := &s.regRuns[idx]
		cl, c, owner = run.f.cl, run.c, run.e
	} else {
		// A native callee's: its view's, or the run's context, which holds
		// the top level's window at a call of Go made with no view, its
		// closure in the level's header (jitCtxClosure).
		if jitLevelOf(ctx).Code()&abi.CodeKept == 0 && st != nil && st.Frame != nil {
			if sp := uintptr(jitLevelOf(ctx).Stack()); sp != 0 {
				if slot := st.Frame.Header[abi.LevelClosure]; slot >= 0 && len(r.stack) != 0 {
					base := uintptr(unsafe.Pointer(unsafe.SliceData(r.stack)))
					const vs = unsafe.Sizeof(Value(0))
					if sp >= base {
						if off := sp - base; off < uintptr(len(r.stack))*vs && off&(vs-1) == 0 {
							if si := int(off/vs) + int(slot); si < len(r.stack) {
								cl = *(**closure)(unsafe.Pointer(&r.stack[si]))
							}
						}
					}
				}
			}
		}
		if cl == nil {
			cl = r.jitCtxClosure(ctx)
		}
		if cl != nil {
			c = cl.reg
			if (st != nil && st.Inline != 0) || r.jitTest.noViewRead != nil {
				if cc := cl.closureCode; cc != nil {
					owner = cc.jitReg
				}
			}
		}
		if h := r.jitTest.noViewRead; h != nil && live == 0 {
			h(r, ctx, owner)
		}
	}
	rpc := int(ctx.ExitPC)
	if st != nil && st.Inline != 0 {
		// An inlined callee's write: its own closure's site and name, at
		// its register pc (InlinePC), the closure among those the code
		// inlines -- refused, the write left native code, and a callee
		// inlined in a loop whose site went megamorphic finished in the
		// interpreter at every call until it was inlined no more.
		var in *closure
		if owner != nil && owner.keep != nil {
			for _, x := range owner.keep.inlined {
				if uintptr(unsafe.Pointer(x)) == st.Inline {
					in = x
				}
			}
		}
		if in == nil || in.reg == nil {
			return nil, jitInstr{}, true
		}
		cl, c, rpc = in, in.reg, int(st.InlinePC)
	}
	if cl == nil || c == nil || rpc >= len(c.rc.Code) {
		return nil, jitInstr{}, true
	}
	w := c.rc.Code[rpc]
	op := bytecode.OpSetProp
	switch w.Op() {
	case bytecode.RSetProp:
	case bytecode.RGetProp, bytecode.RGetMethod, bytecode.RGetMethodW:
		// A read (jitPlainRead): get_method's and get_method_w's value is
		// the method read, which the expansion puts in its registers.
		op = bytecode.OpGetProp
	case bytecode.RDefineField, bytecode.RDefinePrivate:
		// A class's field, or a private one: its site, and whether it is
		// private; its key is the call's (jitPlainDefine).
		if rpc >= len(c.rc.Aux) || c.rc.Aux[rpc] == 0 {
			return nil, jitInstr{}, true
		}
		return cl, jitInstr{Op: bytecode.OpDefineField, A: uint32(jitB2i(w.Op() == bytecode.RDefinePrivate)), B: c.rc.Aux[rpc]}, true
	default:
		return nil, jitInstr{}, true
	}
	if int(w.C()) >= len(c.rc.SiteName) {
		return nil, jitInstr{}, true
	}
	return cl, jitInstr{Op: op, A: c.rc.SiteName[w.C()], B: uint32(w.C())}, true
}

// jitRegAllocSeen learns, after Go made new_w w at register pc rpc of f's
// code e, a construction with o, the realm's Array, of no argument or of a
// length native code makes (jitArrayRoom), which needs nothing run: the
// next compile takes its arrays from a pool (regAllocSite), the code stale
// from here. It reports whether it learned it.
func (r *Runtime) jitRegAllocSeen(f *frame, c *regCode, e *jitRegEntry, rpc int, w bytecode.RInstr, o Object) bool {
	// The length, in the window's register past the receiver's, the call
	// having written its result elsewhere: the frame's as an exit wrote it.
	n := Undefined
	if a := f.base - int(c.locals) + int(w.A()) + 2; w.X() == 1 && int(w.B()) != int(w.A())+2 && a >= 0 && a < len(r.stack) {
		n = r.stack[a]
	}
	return r.jitRegAllocLength(f, e, rpc, w, o, n)
}

// jitRegAllocLength is jitRegAllocSeen of the length n the construction was
// given: at a call of Go native code made, its operand, which the frame's
// register may not hold, native code keeping values in the frame's
// registers as it found them.
func (r *Runtime) jitRegAllocLength(f *frame, e *jitRegEntry, rpc int, w bytecode.RInstr, o Object, n Value) bool {
	argc := int(w.X())
	if argc > 16 {
		return false
	}
	room := 0
	if argc == 1 {
		if !n.IsNumber() || n.Number() < 0 || n.Number() != math.Trunc(n.Number()) {
			return false
		}
		if room = jitArrayRoom(n.Number()); room == 0 {
			return false
		}
	} else if argc >= 2 {
		room = jitArrayRoom(float64(argc))
	}
	l := r.jit.regLearnedOf(r.jitRegKeyOf(f.cl))
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if int(x.pc) == rpc && !x.cl.set() && !x.forEach && x.pool != nil {
			return false
		}
	}
	pool := r.jitNewPool(o)
	if argc >= 1 {
		pool = r.jitNewArrayPool(o, room)
	}
	l.took()
	l.nativeCalls = append(l.nativeCalls, jitInline{pc: int32(rpc), obj: jitWeakObjOf(o), pool: pool})
	r.jitRegReopt(f.cl, e)
	return true
}

// regAllocSite is the construction new_w w makes with the realm's Array
// natively from a pool (jitRegAllocSeen, ssa.CallSite's Alloc): new
// Array(), new Array(n) of a length its pool's arrays have room for, or
// new Array(a, b, ...) of up to 16 elements, its arguments, where they
// have room for them; any other, and any other function, Go's after an
// exit.
func (f *jitRegFeedback) regAllocSite(rpc int, w bytecode.RInstr, argc int) (ssa.CallSite, bool) {
	q := f.callCtx()
	return q.allocSite(rpc, w, argc)
}

// allocSite is regAllocSite's, of q's source.
func (q *jitCallCtx) allocSite(rpc int, w bytecode.RInstr, argc int) (ssa.CallSite, bool) {
	src := q.src
	l := src.learned()
	if w.Op() != bytecode.RNewW || argc > 16 || l == nil {
		return ssa.CallSite{}, false
	}
	arrayCtor := src.realm().arrayCtor
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if int(x.pc) != rpc || x.cl.set() || x.forEach || x.pool == nil || !x.obj.is(arrayCtor) || src.allocHidden(i, x) {
			continue
		}
		if argc == 1 && src.poolRoom(x.pool) == 0 || argc >= 2 && src.poolRoom(x.pool) < uint64(argc) {
			return ssa.CallSite{}, false
		}
		k := src.keep()
		k.holders, k.pools = append(k.holders, arrayCtor), append(k.pools, x.pool)
		return ssa.CallSite{Callee: uintptr(arrayCtor), ThisSlot: -1,
			Pool: uintptr(unsafe.Pointer(x.pool)), Alloc: true, Array: true,
			PoolRoom: uint8(min(src.poolRoom(x.pool), 255)), Argc: argc}, true
	}
	return ssa.CallSite{}, false
}

// Closure is ssa.ClosureFeedback's: closure_w's closure at the program's
// instruction pc made natively from a pool of closures of its template: its
// captured registers' cells those of the code's (ir.Program's Cells), by
// their place among the captured registers (jitRegCapturedRegs), its
// maker's captured bindings' from the closure's own; an arrow's this its
// maker's register 1. Not one that reads its maker's new.target or super;
// nor in a derived constructor's code, nor an inlined callee's.
func (f *jitRegFeedback) Closure(pc int) (ssa.ClosureSite, bool) {
	fb := f.fb
	w, op, ok := f.at(pc)
	if !ok || op != ir.Closure || !jitClosureAsked(fb, w) {
		return ssa.ClosureSite{}, false
	}
	return jitClosureOf(f.p, f.rc, fb.cl.consts, pc, func(rpc, k int) *closure {
		return fb.r.templateOf(fb.cl.consts[k])
	}, func(rpc, k int) (*abi.ObjectPool, bool) {
		l := fb.r.jitRegClosureLiteral(fb.e, fb.cl, rpc, k)
		if l == nil {
			return nil, false
		}
		fb.keep().pools = append(fb.keep().pools, l.pool)
		return l.pool, true
	})
}

// jitClosureAsked reports whether Closure may answer for closure_w, w, of
// fb's function: its own code's, learned, not a derived constructor's,
// the closure's template one that reads nothing of its maker.
func jitClosureAsked(fb *jitFeedback, w bytecode.RInstr) bool {
	if w.Op() != bytecode.RClosureW || fb.e == nil || fb.root != nil || fb.cl == nil || fb.fn.Kind == bytecode.KindDerivedConstructor {
		return false
	}
	k := int(w.BC())
	return k < len(fb.cl.consts) && !fb.r.jitNeedsMaker(fb.cl.consts[k]) && fb.r.templateOf(fb.cl.consts[k]) != nil
}

// jitClosureOf is Closure's answer at the program's instruction pc of p,
// rc's lowering, its closure's constants consts, the template's literal
// and pool made by literal (jitRegClosureLiteral), of the register pc and
// the constant: of the live state, or a snapshot's gather's, which made it
// by register pc.
func jitClosureOf(p *ir.Program, rc *bytecode.RegCode, consts []Value, pc int, tplOf func(rpc, k int) *closure, literal func(rpc, k int) (*abi.ObjectPool, bool)) (ssa.ClosureSite, bool) {
	w := rc.Code[p.Origin[pc]]
	k := int(w.BC())
	if k >= len(consts) || k >= len(rc.Caps) {
		return ssa.ClosureSite{}, false
	}
	t := tplOf(int(p.Origin[pc]), k)
	if t == nil {
		return ssa.ClosureSite{}, false
	}
	var regsBuf [16]int
	regs := jitRegCapturedRegsInto(p.Captured, regsBuf[:0])
	caps := make([]int32, len(t.fn.Upvalues))
	for i, desc := range t.fn.Upvalues {
		if !desc.FromParent {
			caps[i] = int32(desc.Index) << 1
			continue
		}
		if i >= len(rc.Caps[k]) {
			return ssa.ClosureSite{}, false
		}
		at := slices.Index(regs, int(rc.Caps[k][i]))
		if at < 0 {
			return ssa.ClosureSite{}, false
		}
		caps[i] = int32(at)<<1 | 1
	}
	pool, ok := literal(int(p.Origin[pc]), k)
	if !ok {
		return ssa.ClosureSite{}, false
	}
	// An arrow's this is the maker's register 1, as closure_w takes it
	// (regClosure), not the context's This, which register code's frame
	// does not hold (ssa.ClosureSite's LexThisReg). An arrow an arrow makes
	// too: where the maker shares a derived constructor's binding
	// (funcExtra's lexThisRef), its code runs only once the binding is
	// bound, which is then fixed -- a second super() throws -- and its
	// register 1 the value bound (jitRegThisBound), so that capturing the
	// value is exact.
	arrow := t.fn.Kind == bytecode.KindArrow
	return ssa.ClosureSite{Pool: uintptr(unsafe.Pointer(pool)), Captures: caps, LexThis: arrow, LexThisReg: arrow,
		LexThisAt: int32(heap.ArrowThisAt(len(caps)))}, true
}

// jitRegClosureLiteral is the pool of closures of cl's constant k, its
// template, closure_w's at register pc rpc of cl's register code, in e,
// made if e has none.
func (r *Runtime) jitRegClosureLiteral(e *jitEntry, cl *closure, rpc, k int) *jitLiteral {
	for i := range e.literals {
		if int(e.literals[i].pc) == rpc && e.literals[i].fn == cl.fn {
			return &e.literals[i]
		}
	}
	tmpl := cl.consts[k]
	// A pool holds closures of it by the several.
	r.templateOf(tmpl).made.Store(2)
	e.took()
	e.literals = append(e.literals, jitLiteral{pc: int32(rpc), pool: new(abi.ObjectPool), fn: cl.fn, tmpl: tmpl, env: cl.env})
	l := &e.literals[len(e.literals)-1]
	l.pool.Source = unsafe.Pointer(&jitPoolSource{tmpl: tmpl, fn: cl.fn, env: cl.env})
	r.jitFillLiteral(l)
	return l
}

// CellsPool is ssa.CellsFeedback's: the pool the code takes its captured
// registers' cells from (ir.Program's Cells), at its entries and scopes'
// ends: the captured registers in their cells' order, each one's cell made
// holding the register's value at the entry -- an argument, or undefined
// past them.
func (f *jitRegFeedback) CellsPool() (uintptr, []int32, bool) {
	fb := f.fb
	var pool **abi.ObjectPool
	if fb.e != nil && fb.root == nil && fb.cl != nil {
		pool = &fb.e.cellsPool
	}
	addr, cells, ok := jitCellsPoolOf(f.p, pool, fb.keep())
	if ok && pool != nil && *pool != nil && (*pool).Count == 0 {
		fb.r.jitFillCells(*pool)
	}
	return addr, cells, ok
}

// jitCellsPoolOf is CellsPool's answer of the program p, of the pool *pool
// of the function's learning (nil for none: a callee's, or a feedback of
// no closure or learning), made where it is nil, kept by k: one
// implementation, a snapshot's derivation the same of its copy of the
// learning's pool (jit_snapcells.go).
func jitCellsPoolOf(p *ir.Program, pool **abi.ObjectPool, k *jitFeedback) (uintptr, []int32, bool) {
	if pool == nil || !p.Cells {
		return 0, nil, false
	}
	var regsBuf [16]int
	regs := jitRegCapturedRegsInto(p.Captured, regsBuf[:0])
	if n := len(regs); n == 0 || n > jitCellsMax {
		return 0, nil, false
	}
	cells := make([]int32, len(regs))
	for i, reg := range regs {
		cells[i] = int32(reg)<<1 | 1
	}
	if *pool == nil {
		*pool = &abi.ObjectPool{Size: abi.PoolSize, Cells: uint64(len(regs))}
	}
	k.pools = append(k.pools, *pool)
	return uintptr(unsafe.Pointer(*pool)), cells, true
}

// jitRegFrameless makes register instruction op, whole, for native code
// in ctx without its frame where that runs nothing and throws nothing, each
// as jitOpFrameless makes its operation: an object's spread
// -- learning the layouts' copy native code makes next (jitCopyLearn) -- an
// array's spread of a dense array's elements, an element appended, an
// object pattern's rest, a computed key converted or defined, a literal's
// __proto__, a class's private methods installed. Its operands are the instruction's registers (compile's
// RegAccess), in their order, the stack instruction's; its result goes
// to the call's keep cell, which the code reads where the instruction
// writes a register. A class's or a literal's member made -- a method's
// home object set, a method defined, a literal's or a class's getter or
// setter defined, a function named after its key -- it makes of cl's names, c its register code. It
// reports whether it made it; what it does not make, Go makes on the
// frame (jitRegOpMade, jitRegWhole).
func (r *Runtime) jitRegFrameless(ctx *abi.Context, cl *closure, c *regCode, rpc int, op bytecode.ROp) bool {
	var in jitInstr
	n := int(ctx.GoOp >> abi.GoOpArgcShift & 0xff)
	switch op {
	case bytecode.RIterClose:
		// A cursor's close that runs no script.
		if n != 1 || !r.jitIterClose(ctx) {
			return false
		}
		*jitGoKept(ctx) = Undefined
		return true
	case bytecode.RSetHomeObject, bytecode.RDefineMethod, bytecode.RDefineGetter, bytecode.RDefineSetter,
		bytecode.RClassGetter, bytecode.RClassSetter, bytecode.RSetFuncName:
		if n != 2 || cl == nil {
			return false
		}
		a, b := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
		if a.IsObject() && r.objClass(a.Object()) == ClassObject && r.jitGrowBreaks(a.Object(), 1) {
			return false
		}
		switch op {
		case bytecode.RDefineGetter, bytecode.RDefineSetter, bytecode.RClassGetter, bytecode.RClassSetter:
			// An accessor's half, a literal's or a class's, as
			// regDefineAccessor and regClassAccessor define it.
			if a.IsObject() && b.IsObject() {
				getter := op == bytecode.RDefineGetter || op == bytecode.RClassGetter
				flags := memberFlags(0)
				if op == bytecode.RClassGetter || op == bytecode.RClassSetter {
					flags = memberFlags(1)
				}
				r.defineHalfAccessor(a.Object(), regName(cl, c, rpc, regAt(c.code, rpc).C()), b.Object(), getter, flags)
			}
		case bytecode.RSetFuncName:
			if a.IsObject() {
				if fd := r.ownFn(a.Object()); fd != nil {
					fd.name = nameOf(r.functionNameFromKey(b, uint32(regAt(c.code, rpc).C())))
					r.heap.ObjectBarrier(heap.Ref(a.Object()))
				}
			}
		case bytecode.RSetHomeObject:
			if a.IsObject() && b.IsObject() {
				r.setHome(a.Object(), b.Object())
			}
		default:
			if a.IsObject() {
				key := regName(cl, c, rpc, regAt(c.code, rpc).C())
				r.materializeFunctionProp(a.Object(), key)
				r.objSetOwnRaw(a.Object(), key, b, propWritable|propConfigurable)
			}
		}
		*jitGoKept(ctx) = Undefined
		return true
	case bytecode.RInstallPrivateMethods:
		// The class's private members given to an instance with none of
		// them, which takes them: throws nothing.
		if n != 2 || !r.jitInstallPrivate(jitGoArg(ctx, 1), jitGoArg(ctx, 0)) {
			return false
		}
		*jitGoKept(ctx) = Undefined
		return true
	case bytecode.RGetLength:
		if n != 1 {
			return false
		}
		v := jitGoArg(ctx, 0)
		if v.IsString() {
			*jitGoKept(ctx) = Int(r.strLen(v.String()))
			return true
		}
		if v.IsObject() {
			o := v.Object()
			cls := r.objClass(o)
			if cls == ClassArray {
				*jitGoKept(ctx) = Uint32(r.objArrayLength(o))
				return true
			}
			if cls == ClassObject {
				if idx := r.objFindOwn(o, atomLength); idx >= 0 {
					if r.objShape(o).keys[idx].flags&propAccessor == 0 {
						*jitGoKept(ctx) = r.objValAt(o, int(idx))
						return true
					}
					return false
				}
			}
			if cls == ClassFunction {
				// One whose length was deleted, most often: a prototype's,
				// which no code here reads through the megamorphic cache. That
				// cache's fill, which cannot hold a length that a function
				// answers itself, would have made it a property (settleOwnNames),
				// found by a search of its table at every read after.
				res, past, ok := r.funcLengthOf(o)
				if !ok && past != 0 {
					res, ok = r.jitTableRead(past, atomLength)
				}
				if ok {
					*jitGoKept(ctx) = res
					return true
				}
			}
			if r.jitMegaFilled(v, atomLength) {
				if res, err := r.getValueProp(v, atomLength); err == nil {
					*jitGoKept(ctx) = res
					return true
				}
			}
		}
		return false
	case bytecode.RCallSpread:
		// f(...a) of one of Math's functions (jitSpreadMath), asked for
		// first by f's own mark: most calls that come here are of others,
		// and are made on the frame. Not by f's reference, as a call's is
		// (jitPlainSet): the filter takes about one function in six for
		// one of its own, by where it was allocated, and jitSpreadMath
		// would be called to refuse each call of it.
		f := jitGoArg(ctx, 0)
		if !f.IsObject() {
			return false
		}
		if fd := r.objFn(f.Object()); fd == nil || fd.mathOp == 0 {
			return false
		}
		w := regAt(c.code, rpc)
		return n == 3 && w.X() == bytecode.RCallSpreadIterable && w.C() == 0 && r.jitSpreadMath(ctx)
	case bytecode.RCopyDataProps:
		in.Op = bytecode.OpCopyDataProps
	case bytecode.RArraySpread:
		in.Op = bytecode.OpArraySpread
	case bytecode.RArrayPush:
		in.Op = bytecode.OpArrayPush
	case bytecode.RSetProtoOf:
		in.Op = bytecode.OpSetProtoOf
	case bytecode.RObjectRest:
		// The source, then the keys it leaves out.
		in.Op, in.A = bytecode.OpObjectRest, uint32(n-1)
	case bytecode.RDefineIndex:
		// Its attributes are a literal's, memberFlags(0), as
		// regDefineIndex defines it.
		in.Op = bytecode.OpDefineIndex
	case bytecode.RToPropertyKey:
		in.Op = bytecode.OpToPropertyKey
	case bytecode.RDefineField:
		// A literal's field its transition did not answer natively
		// (DefineNext): its key the instruction's name.
		if cl == nil {
			return false
		}
		in.Op, in.A = bytecode.OpDefineField, uint32(regName(cl, c, rpc, regAt(c.code, rpc).C()))
	default:
		return false
	}
	if n < 1 || n != jitcompile.GoOperands(in.Op, in.A) {
		return false
	}
	var argBuf [abi.MaxGoArgs]Value
	args := jitGoArgsInto(ctx, argBuf[:], 0, n)
	v, ok := r.jitOpFrameless(nil, in, args)
	if !ok {
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitInstallPrivate gives this the private members of list, a class's
// (installPrivateMethods), for native code without its frame, or reports
// that Go must on it: where the instance has them, or takes no property,
// which throws, or where code relies on its layout. The members are
// installed together, so that an instance without the first has none.
func (r *Runtime) jitInstallPrivate(this, list Value) bool {
	m := r.privateMethodsOf(list)
	if m == nil || len(m.entries) == 0 || !this.IsObject() {
		return false
	}
	o := this.Object()
	if r.objClass(o) != ClassObject || !r.objIsExtensible(o) || r.jitGrowBreaks(o, len(m.entries)) || r.objFindOwn(o, m.entries[0].key) >= 0 {
		return false
	}
	return r.installPrivateMethods(this, list) == nil
}

// regWholeSite is the call of Go a register instruction run whole makes
// (ssa.CallSite's Whole), with what native code makes of it itself first: a
// for...of's cursor taken from a generator's room (ForOf), a for...in's
// made without a frame (ForIn), an array spread by its elements
// (ArrayIter), an element appended (Append), an object spread by the
// layouts Go has copied (Copies), an object pattern's rest by its source's
// layout (ObjectRest), a literal's field defined along its shape's transition
// (DefineNext), a computed key that is a string its own (StringSelf).
func (f *jitRegFeedback) regWholeSite(pc int, w bytecode.RInstr) []ssa.CallSite {
	q := f.callCtx()
	return q.wholeSite(pc, w)
}

// wholeSite is regWholeSite's, of q's source.
func (q *jitCallCtx) wholeSite(pc int, w bytecode.RInstr) []ssa.CallSite {
	_, argc, _, ok := q.p.Code[pc].WholeOperands(q.p.Regs)
	if !ok {
		return nil
	}
	site := ssa.CallSite{Go: ssa.GoCall, Whole: true, Argc: argc, ThisSlot: -1}
	realm := q.src.realm()
	switch op := w.Op(); {
	case argc == 3 && op == bytecode.RCallSpread && w.C() == 0:
		// f(...a): a native call of the functions the code's calls of Go
		// learned (ssa.CallSite's Spread), Go's of any other.
		return q.forwardSites(pc, w)
	case argc == 1 && op == bytecode.RForOfStart:
		// A for...of's cursor, of the iterable: one over a generator with
		// room for it native code takes from the generator, by the
		// runtime's cache of how generators iterate (mir's genForOf); Go
		// makes any other, an array's, a Map's and a Set's without a
		// frame (jitForOfPlain).
		site.ForOf = true
		if realm.genNextFn != 0 && realm.genIterFn != 0 {
			site.GenIter, site.GenIterFn, site.GenNext = realm.genIteration, uintptr(realm.genIterFn), uintptr(realm.genNextFn)
		}
	case argc == 1 && op == bytecode.RForInStart:
		// A for...in's cursor, of the object, which Go makes without a
		// frame where that runs nothing (abi.GoCallForIn, jitForInPlain);
		// its steps native code makes over the keys of its object's layout
		// (mir's forInStep).
		site.ForIn = true
	case argc == 1 && op == bytecode.RToPropertyKey:
		// A computed key: a string is its own, which native code tells
		// (StringSelf).
		site.StringSelf = true
	case argc >= 1 && argc <= 1+restKeys && op == bytecode.RObjectRest:
		// An object pattern's rest, of the source and the keys left out,
		// by the source's layout (restshape.go). The realm's Object.prototype
		// is what it was made with: a compile in the background may read it.
		site.ObjectRest = uintptr(realm.realm.proto.object)
	case argc != 2:
		return nil
	case op == bytecode.RDefineField:
		// A literal's field along its shape's first transition by the key
		// (DefineNext).
		key, ok := jitRegNameOf(q.rc, q.cl, int(q.p.Origin[pc]), w.C())
		if !ok || key >= 1<<24 {
			return nil
		}
		site.Key, site.DefineNext = uint32(key), true
	case op == bytecode.RArraySpread:
		site.ArrayIter = realm.arrayIter
	case op == bytecode.RArrayPush:
		site.Append = true
	case op == bytecode.RCopyDataProps:
		site.Copies = q.src.copies()
	default:
		return nil
	}
	return []ssa.CallSite{site}
}

// jitRegReadSeen learns, after Go made a property's read native code did
// not find -- a megamorphic site's miss, an accessor's read Go makes -- at
// register pc rpc of run's code, of receiver recv, what the read met: at a
// site that is megamorphic (jitRegSiteMegamorphic), as at an exit
// (jitPolySeenOp): the megamorphic cache filled for the receiver's shape, a
// case its cache cannot hold (a typed array's method, found past the two
// prototypes its cache holds, or on objects no cache holds), which the code
// compiled again reads natively, stale from here; at any other, a plain
// read's megamorphic cache filled for the receiver, which the next such
// read finds natively, and nothing else: a read of a getter's that Go calls
// at each turn had learned the whole site's cases there, a map lookup and a
// cache filled at every read. Its receiver is the call's operand: the
// frame's register need not hold it, native code keeping values in the
// frame's registers as it found them.
func (r *Runtime) jitRegReadSeen(f *frame, c *regCode, run jitRegRun, rpc int, recv Value) {
	op, ok := r.jitRegPropOp(f, c, run.wb, rpc)
	if !ok || op.write || run.e == nil || run.e.invalid {
		return
	}
	op.recv = recv
	if own, learned := r.jitOwnNameSeen(&op); own {
		if learned {
			r.jitRegReopt(f.cl, run.e)
		}
		return
	}
	l := r.jitRegLearnedFor(f, run.e)
	if !r.jitRegSiteMegamorphic(f.cl, c, l, rpc) {
		if (op.plain() || op.method) && recv.IsObject() {
			o := recv.Object()
			if a, ok := r.jitOwnAccessorCaseOf(o, r.objShape(o), op.key, false); ok {
				if r.jitAddAccessorCase(jitPolySiteAt(l, rpc), a) {
					r.jitRegReopt(f.cl, run.e)
				}
				return
			}
		}
		if op.plain() && recv.IsObject() {
			// Its prototype's too, for a key the receiver lacks: register
			// code's pattern reads are plain reads, each absent key -- an
			// option's default -- a call of Go at every read.
			r.jit.megaFill(recv.Object(), op.key)
			r.jitMegaFillProto(recv.Object(), op.key)
		} else if op.plain() || op.method {
			r.jitMegaFillPrim(recv, op.key)
		}
		return
	}
	r.jitPolySeenOp(l, rpc, op)
	if l.polyReopt {
		l.polyReopt = false
		r.jitRegReopt(f.cl, run.e)
	}
}

// jitMegaMissMade makes, for native code, a call of Go that is a property
// read's miss of the megamorphic cache (abi.MegaCache), at any level: the
// cache, filled for the receiver's shape here, answers the read
// (jitMegaFilled) -- a data property the receiver or its prototypes have,
// or none -- as it never answers an accessor's, the one other read native
// code calls Go for. Whether the cache had the entry before depends on what else its set
// holds, which the shapes' addresses choose, and so differs from one
// process to the next: such a miss is filled, read and gone on from as a hit
// is, and teaches nothing -- no case, no compile again, no call of Go
// counted in the code's profit, no frame. It reports whether the call was
// one.
func (r *Runtime) jitMegaMissMade(ctx *abi.Context) bool {
	if ctx.GoOp>>abi.GoOpKindShift&0xff != abi.GoCallGet {
		return false
	}
	recv, key := jitGoArg(ctx, 0), Atom(ctx.GoOp>>abi.GoOpIndexShift)
	if key == atomName && recv.IsObject() && r.objSynthesizes(recv.Object(), key) {
		// A function's own name, made at its first read, which native code
		// finds from then on; one made already is read by code that does
		// not look there yet, which learns to (jitOwnNameSeen).
		if fd := r.objFn(recv.Object()); fd != nil && !fd.name.made() {
			*jitGoKept(ctx) = r.nameValue(recv.Object(), fd)
			return true
		}
		return false
	}
	slot, ok := r.jitMegaFillRead(recv, key)
	if slot != nil {
		*jitGoKept(ctx) = *slot
		return true
	}
	if !ok {
		// A non-index, non-length property absent on a ClassArray and its
		// prototype chain runs no script and teaches jitRegReadSeen /
		// jitPolySeenOp nothing; return undefined without building a frame.
		if recv.IsObject() {
			if o := recv.Object(); r.objClass(o) == ClassArray && !key.IsIndex() && key != atomLength {
				for p := o; p != 0; p = r.objProto(p) {
					if !shapeClass(r.objClass(p)) || r.objSynthesizes(p, key) || r.objFindOwn(p, key) >= 0 {
						return false
					}
				}
				*jitGoKept(ctx) = Undefined
				return true
			}
		}
		return false
	}
	v, err := r.getValueProp(recv, key)
	if err != nil {
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitMegaFilled fills the megamorphic cache for a read of key from recv and
// reports whether it answers the read now as native code would
// (megaAnswers): a data property, or none, that reading runs no script
// for. An entry along a chain whose prototype has since changed -- an
// accessor defined on it -- answers nothing.
func (r *Runtime) jitMegaFilled(recv Value, key Atom) bool {
	_, ok := r.jitMegaFillRead(recv, key)
	return ok
}

// jitMegaFillRead also returns the slot found while filling a prototype
// entry. No script runs between the walk and the load, so the caller can
// read it without checking the chain again and looking the key up anew.
func (r *Runtime) jitMegaFillRead(recv Value, key Atom) (*Value, bool) {
	if !recv.IsObject() {
		proto := r.jitPrimProto(recv, key)
		if proto == 0 {
			return nil, false
		}
		r.jitMegaFillPrim(recv, key)
		return nil, r.jit.megaAnswers(proto, key)
	}
	o := recv.Object()
	cls := r.objClass(o)
	if cls != ClassObject && cls != ClassFunction {
		return nil, false
	}
	r.jit.megaFill(o, key)
	if slot, absent := r.jitMegaProtoSlot(o, key); slot != nil {
		return slot, true
	} else if absent {
		return &jitUndefinedCell, true
	}
	return nil, r.jit.megaAnswers(o, key)
}

// jitRegSitePrimitives reports whether the property site at rpc has already
// learned primitive receivers (p.prim).
func (r *Runtime) jitRegSitePrimitives(l *jitEntry, rpc int) bool {
	for i := range l.poly {
		if p := &l.poly[i]; int(p.pc) == rpc && p.prim {
			return true
		}
	}
	return false
}

// jitRegSiteMegamorphic reports whether the property site of the register
// instruction at rpc of c, cl's code, l what it learned, is megamorphic:
// its cache met more shapes than a polymorphic site holds
// (jitCacheMegamorphic), or the code met more than its cases hold.
func (r *Runtime) jitRegSiteMegamorphic(cl *closure, c *regCode, l *jitEntry, rpc int) bool {
	if jitRegSiteGaveUp(cl, c, rpc) {
		return true
	}
	for i := range l.poly {
		if p := &l.poly[i]; int(p.pc) == rpc && p.mega {
			return true
		}
	}
	return false
}

// jitRegSiteGaveUp reports whether the cache of the property site at rpc of
// cl's code c has given up: an instanceof's its read of
// Symbol.hasInstance's, a class field's define_field's its Aux's, any
// other's the instruction's C.
func jitRegSiteGaveUp(cl *closure, c *regCode, rpc int) bool {
	w := c.rc.Code[rpc]
	site := int(w.C())
	switch w.Op() {
	case bytecode.RDefineField:
		x := regKeyedSite(c, cl, rpc)
		return x != nil && jitCacheMegamorphic(x)
	case bytecode.RInstanceOf, bytecode.RInstanceOfNext:
		site = int(c.rc.Aux[rpc])
	}
	return site < len(cl.ic) && jitCacheMegamorphic(&cl.ic[site])
}

// PureBody is ssa.PureBodyFeedback's: the function is a pure body
// (bytecode.LeafPure, which the compiler finds of its code), whose
// operators' sites register code learns only at its exits: an operand
// native code already holds as a BigInt makes the operator one of BigInts
// there.
func (f *jitRegFeedback) PureBody() bool {
	return f.native().pureBody()
}

// jitRegGenMakeable reports whether register code of cl's may make the
// generators of o natively, as a call of it makes one (newRegGenerator): a
// synchronous generator function of register code, of cl's realm and scope,
// unbound, whose window binds its parameters with nothing run -- end_params
// right after gen_entry -- and keeps no arguments; no arguments object, no
// direct eval, no receiver coerced that its body reads, no rare part; its
// prototype its own data property holding an object.
func (r *Runtime) jitRegGenMakeable(o Object, cl *closure) bool {
	fd := r.objFn(o)
	if fd == nil || fd.native != nil || fd.bound || fd.arrow || fd.closure == nil || fd.closure.realm != r.Realm || cl == nil ||
		fd.closure.scope() != cl.scope() || r.debug != nil {
		return false
	}
	c := r.regGenOf(fd.closure, o)
	fn := fd.closure.fn
	if c == nil || c.args || len(c.rc.Code) < 2 || regAt(c.code, 1).Op() != bytecode.REndParams ||
		!fn.Generator || fn.Async || fn.UsesArguments || fn.HasDirectEval || fn.UsesThis && fn.CoerceThis {
		return false
	}
	if x := fd.extra; x != nil && (len(x.with()) != 0 || x.lexThisRef != nil || x.evalVars() != 0) {
		return false
	}
	p := r.objGetOwn(o, atomPrototype)
	return p.ok() && p.flags()&(propAccessor|propPrivate|propDeleted) == 0 && p.value().IsObject()
}

// jitRegGenMakeSeen learns, after Go made the call at register pc rpc of
// f's code e of callee, a generator function register code may make the
// generators of (jitRegGenMakeable), which the next compile makes from a
// pool (regGenMakeSite); or one it makes so already, whose pool ran out,
// which it fills again.
func (r *Runtime) jitRegGenMakeSeen(f *frame, e *jitRegEntry, rpc int, callee Value) {
	if !callee.IsObject() || e == nil || e.invalid {
		return
	}
	o := callee.Object()
	if fd := r.objFn(o); fd == nil || fd.closure == nil || !fd.closure.fn.Generator {
		return
	}
	l := r.jit.regLearnedOf(r.jitRegKeyOf(f.cl))
	for _, x := range l.genMakes {
		if int(x.pc) == rpc {
			if x.obj == o && x.pool != nil && x.pool.Count == 0 {
				r.jitRefillPool(x.pool)
			}
			return
		}
	}
	if r.jitRegGenMakeable(o, f.cl) {
		l.took()
		l.genMakes = append(l.genMakes, jitGenMake{pc: int32(rpc), obj: o})
		r.jitRegGenLearned(f.cl, e)
	}
}

// regGenMakeSite gives site, the call of Go of call_w or call_method_w at
// register pc rpc, the generators of the function it learned it calls
// (jitRegGenMakeSeen), from their pool (ssa.CallSite's GenMake): their
// arguments written to the generator's registers from the window's register
// 2 (GenArgAt), a method's receiver to its register 1 too (GenThisAt),
// where its window keeps it.
func (f *jitRegFeedback) regGenMakeSite(rpc int, site *ssa.CallSite) {
	q := f.callCtx()
	q.genMakeSite(rpc, site)
}

// genMakeSite is regGenMakeSite's, of q's source.
func (q *jitCallCtx) genMakeSite(rpc int, site *ssa.CallSite) {
	src := q.src
	l := src.learned()
	if l == nil || site.New {
		return
	}
	for i := range l.genMakes {
		// Its pc and function alone: its pool is made in place at its first
		// ask (jitGenMakePool), on the runtime's goroutine.
		x := &l.genMakes[i]
		if int(x.pc) != rpc {
			continue
		}
		o := x.obj
		m := src.genMake(rpc, o)
		if !m.ok {
			continue
		}
		k := src.keep()
		k.pools, k.holders = append(k.pools, m.pool), append(k.holders, o)
		c := m.c
		from := int(c.genFrom)
		site.GenMake, site.Pool, site.ProtoIndex, site.ProtoKey = uintptr(o), uintptr(unsafe.Pointer(m.pool)), m.protoIndex, uint32(atomPrototype)
		site.Params, site.LocalCount, site.GenArgAt = int(c.params), int(c.numRegs)-from, 2-from
		if from == 0 {
			site.GenThisAt = 2
		}
		return
	}
}

// regGenMakeOf is what a call at register pc rpc of o, a generator function
// the code learned it calls there, makes natively (jitGenMakeFact): its
// generators' pool, made at its first ask, where o is one native code may
// make generators of.
func (f *jitRegFeedback) regGenMakeOf(rpc int, o Object) jitGenMakeFact {
	fb := f.fb
	if !fb.r.jitRegGenMakeable(o, fb.cl) {
		return jitGenMakeFact{}
	}
	pool := fb.r.jitGenMakePool(fb.e, rpc, o)
	i := fb.r.objFindOwn(o, atomPrototype)
	c := fb.r.regGenOf(fb.r.objFn(o).closure, o)
	if pool == nil || i < 0 || c == nil {
		return jitGenMakeFact{}
	}
	return jitGenMakeFact{pool: pool, protoIndex: int(i), c: c, ok: true}
}

// jitRegExpLeafGive gives pool back recv, the RegExp of its literal, a
// regexp_lit's leaf's call of exec or test -- of test where test is set --
// on which, given args, has just returned (abi.GoCallState's Give), as the
// call of Go the leaf stands for gives the literal its RegExp back
// (regMarkedCall) and a call of Go native code made gives it its pool's
// (jitRegExpLitDone): the call ran nothing of the script's and keeps
// nothing of the RegExp, which only ever was its receiver, where reading
// the method off it found the built-in and ran nothing -- RegExp.prototype
// as the realm made it (regexpLitMethod, its layout the realm's) -- and the
// argument is no object. lastIndex is 0 again, as the pool's RegExps are
// made (jitFillLiteral). Given back to its pool rather than to the
// literal's spare (regexpLiteralDone), which a pool's refill takes one of:
// a loop's /x/.exec(s), the leaf's call each time round, had a RegExp made
// by every pool's refill of all of its RegExps.
func (r *Runtime) jitRegExpLeafGive(pool *abi.ObjectPool, test bool, recv Value, args []Value) {
	if len(args) > 0 && args[0].IsObject() || r.regexpLitMethod(false) == 0 || test && r.regexpLitMethod(true) == 0 {
		return
	}
	r.jitRegExpPoolGive(pool, recv)
}

// jitRegExpPoolGive gives pool, a RegExp literal's, back recv, a RegExp
// nothing but the call that was given it reaches -- the receiver of exec or
// test (jitRegExpLeafGive), or the first argument of a replace's leaf the
// call made from the pool (RMarkLitArg, jitLeafForm's giveArg), as
// jitRegExpLitDone gives a literal its RegExp back -- lastIndex 0 again, as
// the pool's are made: one of the literal's own, the realm's, with nothing
// added, RegExp.prototype as the realm built it; the pool not full.
func (r *Runtime) jitRegExpPoolGive(pool *abi.ObjectPool, recv Value) {
	if !recv.IsObject() || pool.Count >= pool.Size || pool.Count >= abi.PoolCapacity ||
		r.regexpProtoShape == nil || r.objShape(r.proto.regexp) != r.regexpProtoShape {
		return
	}
	src := (*jitPoolSource)(pool.Source)
	o := recv.Object()
	if src == nil || src.lit == nil || r.objProto(o) != Object(pool.ProtoRef) || r.objClass(o) != ClassRegExp || int(r.objValn(o)) != 1 {
		return
	}
	rd, ok := r.objData(o).(*regexpData)
	if !ok || rd == nil || rd.re != &rd.inlineRe || rd.realm != r.Realm || rd.re.Source() != src.lit.Str {
		return
	}
	r.storeProp(o, 0, Int(0))
	pool.Refs[pool.Count] = uint32(o)
	pool.Count++
	r.jit.young.pool(pool)
}
