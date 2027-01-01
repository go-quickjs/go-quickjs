//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The inline sites' answers -- Inline's, ForEach's and CalledClosure's --
// of one implementation over what they are derived from (jitInlineSrc):
// the live state on the runtime's goroutine, or a snapshot's copy of it,
// which the worker derives from (jit_snapwalk.go).

// jitInlineSrc is what an inline site's answer is derived from besides the
// call's targets (jitCallCtx's callTargets, callSite) and the function's
// code.
type jitInlineSrc interface {
	// forward is the answer of a forwarding call of the frame's own
	// arguments (forwardInline), handled where the frame is a forwarded
	// callee's.
	forward(pc int) (site ssa.InlineSite, ok, handled bool)
	// callee says the feedback is an inlined callee's (root); rootFn is the
	// compile's own function.
	callee() bool
	rootFn() *bytecode.Function
	// frequency is Frequency's answer at pc.
	frequency(pc int) (float64, bool)
	// noInlined is jitNoInlined's, megaGetter jitMegaGetter's and
	// forwardsInline jitRegForwardsInline's at the inliner's depth.
	noInlined(fn *bytecode.Function) bool
	megaGetter(cl *closure) bool
	forwardsInline(cl *closure, ctor Object, argc int) bool
	// reg is cl's register code, nil for none yet (closure's reg); code
	// fn's register code, made where it has none (Function's RegCode).
	reg(cl *closure) *regCode
	code(fn *bytecode.Function) *bytecode.RegCode
	// readsArgs is jitRegReadsArguments' answer of cl, forwards
	// jitRegForwards', counted jitCountedCallee's.
	readsArgs(cl *closure) bool
	forwards(cl *closure) bool
	counted(cl *closure) bool
	// lower is cl's register code rc lowered for kind (jitRegLower).
	lower(cl *closure, rc *bytecode.RegCode, kind jitLowerKind) (*ir.Program, error)
	// inlineability is what cl's register code, reg's, alone decides of
	// its inlining (jitRegInlineabilityOf).
	inlineability(cl *closure) ir.Inlineability
	// seenInlined takes what cl's caches have seen besides their entries
	// into what its code learned (jitRegSeenInlined).
	seenInlined(cl *closure)
	// inlinedOf is how many bytes cl's code now inlines (jitRegInlinedOf),
	// which an inline site prices it with (ssa.InlineSite's Inlined).
	inlinedOf(cl *closure) int
	// calleeOf is the feedback of cl's code lowered as p, inlined where it
	// calls callee (jitFeedback's), 0 where that is not known, its
	// forwarding frame fwd where it is a forwarder inlined with its
	// call's arguments (jitRegCalleeOf); madeOf, of cl's code rc lowered
	// as p, a loop's callback or a closure the function makes, inlined, a
	// feedback of its own.
	calleeOf(cl *closure, callee Object, p *ir.Program, fwd *jitForwardFrame) ssa.Feedback
	madeOf(cl *closure, callee Object, rc *bytecode.RegCode, p *ir.Program) ssa.Feedback
	// siteAtTop is jitRegSiteAtTop's answer at register pc rpc of the
	// function's learning; loopKind jitLoopKind's of o; typedProto the
	// index of proto among the realm's typed arrays' prototypes, -1 for
	// none; cbLeft whether the loop of x, the i-th of the learning's native
	// calls, has had its callback leave native code too often (jitInline's
	// cbLeft), which an exit writes in place.
	siteAtTop(rpc int) bool
	loopKind(o Object) int
	typedProto(proto Object) int
	cbLeft(i int, x *jitInline) bool
	// global is the realm's global object, a sloppy plain call's receiver.
	global() Value
	// templateOf resolves a template constant Value to its *closure template.
	templateOf(v Value) *closure
	// kept is the call's native targets at q's program's instruction pc
	// where they were found ahead (callTargets), as found kept them --
	// put back what finding them appended to q's source's keep -- and
	// found keeps those it finds; the live state's keep none. A
	// snapshot's gather finds them by register pc, which its derivation
	// takes (jit_snapwalk.go).
	//
	// Each takes q, and found t, by value: given their addresses, an
	// interface's method would put them on the heap at every ask, the
	// rejected ones' too.
	kept(q jitCallCtx, pc int) (jitRegTargets, bool)
	found(q jitCallCtx, pc int, before jitSnapLens, t jitRegTargets)
}

// jitInlineLive is the live state of f's function (jitInlineSrc).
type jitInlineLive struct{ f *jitRegFeedback }

func (l jitInlineLive) forward(pc int) (ssa.InlineSite, bool, bool) {
	if l.f.fwd == nil {
		return ssa.InlineSite{}, false, false
	}
	site, ok := l.f.forwardInline(pc)
	return site, ok, true
}

func (l jitInlineLive) callee() bool               { return l.f.fb.root != nil }
func (l jitInlineLive) rootFn() *bytecode.Function { return l.f.fb.keep().fn }

func (l jitInlineLive) frequency(pc int) (float64, bool) { return l.f.Frequency(pc) }

func (l jitInlineLive) noInlined(fn *bytecode.Function) bool { return l.f.fb.r.jitNoInlined(fn) }
func (l jitInlineLive) megaGetter(cl *closure) bool          { return l.f.fb.r.jitMegaGetter(cl) }

func (l jitInlineLive) forwardsInline(cl *closure, ctor Object, argc int) bool {
	return l.f.fb.r.jitRegForwardsInline(cl, ctor, argc, jitInlineDepth)
}

func (l jitInlineLive) reg(cl *closure) *regCode                     { return cl.reg }
func (l jitInlineLive) code(fn *bytecode.Function) *bytecode.RegCode { return fn.RegCode() }
func (l jitInlineLive) readsArgs(cl *closure) bool                   { return jitRegReadsArguments(cl) }
func (l jitInlineLive) forwards(cl *closure) bool                    { return jitRegForwards(cl) }
func (l jitInlineLive) counted(cl *closure) bool                     { return jitCountedCallee(cl) }

func (l jitInlineLive) lower(cl *closure, rc *bytecode.RegCode, kind jitLowerKind) (*ir.Program, error) {
	return l.f.fb.r.jitRegLower(cl, rc, kind)
}

func (l jitInlineLive) inlineability(cl *closure) ir.Inlineability {
	return l.f.fb.r.jitRegInlineabilityNow(cl)
}

func (l jitInlineLive) seenInlined(cl *closure) { l.f.fb.r.jitRegSeenInlined(l.f.fb.keep(), cl) }

func (l jitInlineLive) inlinedOf(cl *closure) int {
	return l.f.fb.r.jitRegInlinePrice(l.f.fb.keep().cl, cl)
}

func (l jitInlineLive) calleeOf(cl *closure, callee Object, p *ir.Program, fwd *jitForwardFrame) ssa.Feedback {
	r, k := l.f.fb.r, l.f.fb.keep()
	if fwd == nil {
		return r.jitRegCalleeOf(k, cl, callee, p)
	}
	fb := r.jitCalleeFeedback(k, cl, callee)
	if sc := k.scratch; sc != nil {
		pair := sc.newCalleePair()
		pair.fb = fb
		pair.f = jitRegFeedback{fb: &pair.fb, rc: cl.fn.RegCode(), p: p, fwd: fwd}
		return &pair.f
	}
	c := jitRegFeedbackWith(fb, cl.fn.RegCode(), p)
	c.fwd = fwd
	return c
}

func (l jitInlineLive) madeOf(cl *closure, callee Object, rc *bytecode.RegCode, p *ir.Program) ssa.Feedback {
	r, k := l.f.fb.r, l.f.fb.keep()
	fb := r.jitCalleeFeedback(k, cl, callee)
	if sc := k.scratch; sc != nil {
		pair := sc.newCalleePair()
		pair.fb = fb
		pair.f = jitRegFeedback{fb: &pair.fb, rc: rc, p: p}
		return &pair.f
	}
	return jitRegFeedbackWith(fb, rc, p)
}

func (l jitInlineLive) siteAtTop(rpc int) bool { return jitRegSiteAtTop(l.f.fb.e, rpc) }
func (l jitInlineLive) loopKind(o Object) int  { return l.f.fb.r.jitLoopKind(o) }

func (l jitInlineLive) typedProto(proto Object) int {
	return slices.Index(l.f.fb.r.typedArrayProtos[:], proto)
}

func (l jitInlineLive) cbLeft(_ int, x *jitInline) bool { return x.cbLeft }

func (l jitInlineLive) global() Value { return l.f.fb.r.globalThis }

func (l jitInlineLive) templateOf(v Value) *closure { return l.f.fb.r.templateOf(v) }

func (l jitInlineLive) kept(jitCallCtx, int) (jitRegTargets, bool) { return jitRegTargets{}, false }

func (l jitInlineLive) found(jitCallCtx, int, jitSnapLens, jitRegTargets) {}

// jitInlinePre is what Inline's answer at a call decides of its callee
// before it lowers it (jitInlinePrefix): the call's register pc, argument
// count and kind, its one native target -- its site, object and closure --
// and how the callee is lowered and given its arguments.
type jitInlinePre struct {
	// pc is the call's instruction in the program asked, or its register
	// pc where none is (jitInlinePrefix).
	pc                        int
	rpc                       int32
	argc                      int
	method, construct         bool
	site                      ssa.CallSite
	o                         Object
	cl                        *closure
	kind                      jitLowerKind
	reads, forwards, applyArg bool
}

// jitInlinePrefix is Inline's answer at the program's instruction pc of
// q's function as far as it goes before it lowers the callee: ok where it
// takes the callee it decides (pre), applyArg where the call is a
// forwarding one (forward). Where q has no program it is the answer of the
// call at register pc pc, as a snapshot's gather asks it to know which
// callees an answer may take (jit_snapwalk.go): the same decision, the
// program's instruction a call's own.
func jitInlinePrefix(q *jitCallCtx, pc int, src jitInlineSrc) (pre jitInlinePre, ok bool) {
	pre, t, ok := jitInlineCall(q, pc, src)
	if !ok || t.n != 1 || t.generic {
		return pre, false
	}
	return jitInlineTarget(q, src, pre, &t, 0)
}

// jitInlineCall is what jitInlinePrefix decides of the call at q's
// program's instruction pc before it looks at its targets, and the
// targets, t: ok where the call may inline what it calls.
func jitInlineCall(q *jitCallCtx, pc int, src jitInlineSrc) (pre jitInlinePre, t jitRegTargets, ok bool) {
	var w bytecode.RInstr
	if q.p == nil {
		if pc < 0 || pc >= len(q.rc.Code) {
			return pre, t, false
		}
		w = q.rc.Code[pc]
	} else {
		if pc < 0 || pc >= len(q.p.Code) || int(q.p.Origin[pc]) >= len(q.rc.Code) {
			return pre, t, false
		}
		var op ir.Op
		w, op = q.rc.Code[q.p.Origin[pc]], q.p.Code[pc].Op
		if op != ir.Host || !q.p.Code[pc].Window {
			return pre, t, false
		}
	}
	if w.Op() == bytecode.RApplyArgs {
		// A forwarding call of the frame's own arguments: inlined where the
		// frame is an inlined callee's given its call's (fwd), called
		// natively otherwise.
		pre.applyArg = true
		return pre, t, false
	}
	// A call in tail position (tail_call_w, tail_call_method_w) is inlined
	// as the ordinary call (jitRegCallOp): the builder guards first that
	// the stack is shallow, where the interpreter makes it as the ordinary
	// call too (ssa.OpTailSelf, OpTailRoom), and leaves for it to give the
	// frame up otherwise.
	call := jitRegCallOp(w.Op())
	method, construct := call == bytecode.RCallMW, call == bytecode.RNewW
	if call != bytecode.RCallW && !method && !construct {
		return pre, t, false
	}
	rpc := int32(q.rpcOf(pc))
	if int(rpc) < len(q.rc.Marks) && q.rc.Marks[rpc]&bytecode.RMarkTail != 0 {
		return pre, t, false
	}
	l := q.src.learned()
	flags := uint8(0)
	if !construct {
		flags = q.src.callFeed(int(w.C())).flags
	}
	if l != nil && jitListHas(l.notInline, rpc) {
		// Do not inline a call that left inlining too often (notInline):
		// compiled as a native call with Generic: true. A call whose
		// feedback is megamorphic (jitFeedMega) is inlined still, of the
		// functions its compile knows: the template's site is every
		// closure's and every inlined copy's, of which each may call one
		// function of its own -- a method each closure made in a loop
		// calls on what it captured -- and a call of several inlined makes
		// its miss the generic call (polyThrough, GenericMet).
		return pre, t, false
	}
	gen := l != nil && slices.Contains(l.genericCalls, rpc) || flags&jitFeedGeneric != 0
	if construct && gen {
		// A construction that met a generic target is never inlined.
		return pre, t, false
	}
	argc := int(w.X())
	t, kept := src.kept(*q, pc)
	if !kept {
		before := jitSnapLensOf(q.src.keep())
		q.callTargets(&t, pc, w, argc, method)
		src.found(*q, pc, before, t)
	}
	if gen {
		// A monomorphic call that met a generic/megamorphic target is not
		// inlined (jitInlinePrefix checks t.generic); a polymorphic call
		// still inlines its hot targets and handles misses via polyThrough's
		// generic Call.
		t.generic = true
	}
	pre.pc, pre.rpc, pre.argc, pre.method, pre.construct = pc, rpc, argc, method, construct
	return pre, t, true
}

// jitInlineTarget is jitInlinePrefix's decision of the call's k-th
// target of t, pre what jitInlineCall decided of the call.
func jitInlineTarget(q *jitCallCtx, src jitInlineSrc, pre jitInlinePre, t *jitRegTargets, k int) (jitInlinePre, bool) {
	rpc, argc, construct := pre.rpc, pre.argc, pre.construct
	site, o, cl := t.sites[k], t.objs[k], t.cls[k]
	pc := pre.pc
	l := q.src.learned()
	if site.ArrowThis || site.Via != 0 || cl == nil || site.Pool != 0 && site.ByCode != 0 {
		// One through Function.prototype.call, G.call(x, ...), is called
		// natively, never inlined; so is a construction known by its
		// function's code, whose receiver's layout is each function's own.
		return pre, false
	}
	if site.ByCode != 0 && (q.rc.Typed || !jitByCodeInlinable(cl.fn)) {
		// One learned by its code is inlined behind a check of its code,
		// its closure the callee's at run time (ssa.InlineSite's ByCode):
		// its captured bindings read from that closure's cells. Not where
		// the body reads more of its closure than those -- its home
		// object, its arguments, closures it makes, a class's private
		// names -- nor typed code's, whose frames Go makes otherwise.
		return pre, false
	}
	if cl.fn == q.fn || src.noInlined(cl.fn) {
		// Direct recursion, f() -> f(), is not inlined; an indirect one,
		// f() -> g() -> f(), the compile's own function among them, is, as
		// deep as the build inlines.
		return pre, false
	}
	if jitRegCallColdOf(src, l, pc, rpc, cl) {
		// One made too seldom to be inlined is called natively, whatever
		// its size, as V8's Turbofan decides it.
		return pre, false
	}
	if src.megaGetter(cl) {
		// One whose read at a megamorphic site has met a getter on its
		// receivers' prototypes is called natively, its own code making
		// the read on its frame: inlined, the read has no frame for Go to
		// call the getter on, and leaves native code, the interpreter
		// finishing the caller's invocation, at every receiver of the
		// getter.
		return pre, false
	}
	if site.Parent != 0 {
		// A construction with a class that has no constructor of its own,
		// run with its parent's code while the class's prototype is still
		// that parent, which the native call checks (ssa.CallSite's
		// Parent, mir's constructGuards) and an inlined frame does not:
		// inlined, a class given another parent by Object.setPrototypeOf
		// went on constructing with the old one's code, its objects given
		// h for q.
		return pre, false
	}
	kind, reads, forwards := jitLowerInline, false, false
	if site.FrameArgs {
		// A callee that keeps its arguments (ssa.CallSite's FrameArgs),
		// inlined: one that only reads them, its reads the call's arguments
		// (ReadsArguments); one that hands them on, with them, its
		// forwarding calls inlined with them in turn (Arguments,
		// forwardInline). Any other is called.
		var ctor Object
		if construct {
			ctor = o
		}
		switch {
		case !construct && src.readsArgs(cl):
			reads = true
		case src.forwards(cl) && src.forwardsInline(cl, ctor, argc):
			kind, forwards = jitLowerForward, true
		default:
			return pre, false
		}
	}
	pre.site, pre.o, pre.cl, pre.kind, pre.reads, pre.forwards = site, o, cl, kind, reads, forwards
	return pre, true
}

// jitInlineOf is Inline's answer at the program's instruction pc of q's
// function, from what src and q's source have: a plain call, a method's or
// a construction of a base constructor of one function, the one its site's
// cache holds and its code learned it calls (callTargets), no other, that
// runs register code native callers may call -- see Inline.
func jitInlineOf(q *jitCallCtx, pc int, src jitInlineSrc) (ssa.InlineSite, bool) {
	pre, ok := jitInlinePrefix(q, pc, src)
	if pre.applyArg {
		site, ok, _ := src.forward(pc)
		return site, ok
	}
	if !ok {
		return ssa.InlineSite{}, false
	}
	return jitInlineSiteOf(q, src, pre)
}

// jitInlineTargetsOf is InlineTargets' answer at the program's instruction
// pc of q's function, from what src and q's source have: at a plain call
// or a method's of from two to four functions, in the order of the call's
// targets, the InlineSite of each that Inline would inline were it the
// only one (jitInlineTarget), and for each other a site of no program,
// which the call makes as it would; nil where none may be inlined, or it
// is a construction.
func jitInlineTargetsOf(q *jitCallCtx, pc int, src jitInlineSrc, sc *jitCompileScratch) []ssa.InlineSite {
	pres, n, ok := jitInlinePolyPrefixes(q, pc, src)
	if !ok {
		return nil
	}
	var buf [jitCallTargets]ssa.InlineSite
	any := false
	for i, pre := range pres[:n] {
		if pre.cl != nil {
			if site, ok := jitInlineSiteOf(q, src, pre); ok {
				buf[i], any = site, true
			}
		}
	}
	if !any {
		return nil
	}
	var sites []ssa.InlineSite
	if sc != nil {
		sites = sc.newInlineSites(n)
	} else {
		sites = make([]ssa.InlineSite, n)
	}
	copy(sites, buf[:n])
	return sites
}

// jitInlinePolyPrefixes is what InlineTargets' answer at the program's
// instruction pc of q's function decides of each of the call's targets
// before it lowers them (jitInlineTarget): ok where any may be inlined,
// those that may not of no closure.
func jitInlinePolyPrefixes(q *jitCallCtx, pc int, src jitInlineSrc) (pres [jitCallTargets]jitInlinePre, n int, ok bool) {
	pre, t, ok := jitInlineCall(q, pc, src)
	return jitInlinePolyOf(q, src, pre, &t, ok)
}

// jitInlinePolyOf is jitInlinePolyPrefixes of a call jitInlineCall
// decided, pre, its targets t, ok where it may inline any: the first n of
// pres, by value, so that a call refused allocates nothing, each target's
// judged alone, as V8 judges each of a call's functions
// (js-inlining-heuristic.cc 227-283, can_inline_function), one that may
// not be inlined of no closure.
func jitInlinePolyOf(q *jitCallCtx, src jitInlineSrc, pre jitInlinePre, t *jitRegTargets, ok bool) (pres [jitCallTargets]jitInlinePre, n int, _ bool) {
	if !ok || t.n < 2 || t.n > jitCallTargets || pre.construct {
		return pres, 0, false
	}
	any := false
	for k := range t.n {
		p, ok := jitInlineTarget(q, src, pre, t, k)
		if ok && !p.reads && !p.forwards && p.site.Callee != 0 {
			pres[k], any = p, true
		}
	}
	return pres, t.n, any
}

// jitInlineSiteOf is the InlineSite of the target pre decided
// (jitInlineTarget): its program lowered, what it reads by address kept,
// its feedback made where the build inlines it (jitLateCallee).
// jitTailRanDeep reports whether the call in tail position at register pc
// rpc of q's function ran where the stack was deep (jitFeedDeep): false for
// any other instruction.
func jitTailRanDeep(q *jitCallCtx, rpc int) bool {
	if rpc < 0 || rpc >= len(q.rc.Code) {
		return false
	}
	w := q.rc.Code[rpc]
	if op := w.Op(); op != bytecode.RCallWT && op != bytecode.RCallMWT {
		return false
	}
	return q.src.callFeed(int(w.C())).flags&jitFeedDeep != 0
}

func jitInlineSiteOf(q *jitCallCtx, src jitInlineSrc, pre jitInlinePre) (ssa.InlineSite, bool) {
	rpc, argc, method, construct := pre.rpc, pre.argc, pre.method, pre.construct
	site, o, cl, kind, reads, forwards := pre.site, pre.o, pre.cl, pre.kind, pre.reads, pre.forwards
	l := q.src.learned()
	reg := src.reg(cl)
	p, err := src.lower(cl, reg.rc, kind)
	if err != nil {
		return ssa.InlineSite{}, false
	}
	// What its sites' caches have seen besides their entries, as its own
	// compiles take it (jitRegSeenFeedback).
	src.seenInlined(cl)
	k := q.src.keep()
	sc := k.scratch
	var fwd *jitForwardFrame
	if forwards {
		if sc != nil {
			fwd = sc.newForwardFrame()
			*fwd = jitForwardFrame{argc: argc}
		} else {
			fwd = &jitForwardFrame{argc: argc}
		}
		if construct {
			fwd.ctor = o
		}
	}
	of := o
	if site.ByCode != 0 {
		// Whichever function of its code the call finds.
		of = 0
	}
	var late *jitLateCallee
	if sc != nil {
		late = sc.newLateCallee()
		*late = jitLateCallee{src: src, cl: cl, callee: of, p: p, fwd: fwd}
	} else {
		late = &jitLateCallee{src: src, cl: cl, callee: of, p: p, fwd: fwd}
	}
	in := ssa.InlineSite{
		Program: p, Size: p.Size, Inlined: src.inlinedOf(cl), Late: late, Callee: site.Callee, Closure: site.Closure,
		Argc: argc, Method: method, Params: 2 + int(reg.params), ThisSlot: -1, Window: true,
		Coerce: site.Coerce, Upvalues: jitUpvalueCells(o, cl), ReadsArguments: reads, Arguments: forwards,
		Inlineability: src.inlineability(cl),
		TailDeep:      jitTailRanDeep(q, int(rpc)),
	}
	var stand *closure
	if site.ByCode != 0 {
		// Learned by its code: checked so (ssa.InlineSite's ByCode), the
		// closure and its captured bindings the callee's at run time. What
		// the exits name the level by, and Go finds among the code's
		// inlined closures, is a closure of the template with none of a
		// closure's own (jitTemplateClosure): kept, the closure the call was
		// learned from had kept what it captured -- a run's state -- for as
		// long as the code lived. Go makes the level's frame of the closure
		// called, its window's register 0 (jitRegInlined).
		stand = jitTemplateClosure(cl)
		in.ByCode, in.Env, in.Realm = site.ByCode, site.Env, site.Realm
		in.Callee, in.Closure, in.Upvalues = 0, uintptr(unsafe.Pointer(stand)), 0
	}
	if construct {
		// A construction's (new_w's) of a base constructor, its receiver
		// from the pool of the objects its code learned it makes
		// (regCallSites, ssa.CallSite's Pool).
		in.Construct, in.Coerce = true, false
		in.Pool, in.ProtoIndex, in.ProtoKey, in.ProtoShape = site.Pool, site.ProtoIndex, site.ProtoKey, site.ProtoShape
	}
	if site.PlainThis {
		// A plain call's receiver, which the callee reads: the global
		// object a sloppy one's is, or undefined.
		cell := new(Value)
		*cell = Undefined
		if site.Global != 0 {
			*cell = src.global()
		}
		k.cells = append(k.cells, cell)
		in.ThisCell = uintptr(unsafe.Pointer(cell))
	}
	if stand != nil {
		k.inlined = append(k.inlined, stand)
		if l != nil {
			have := false
			for i := range l.inlines {
				x := &l.inlines[i]
				if x.pc == rpc && x.byCode && x.sameCode(cl) {
					have = true
					break
				}
			}
			if !have {
				// Where its exits are counted (jitInlineLeft); the call's
				// learning of a closure of it by its object goes at the next
				// compile's start (jitLearnedLive). A compile's derivations
				// append, and its finish writes only what they appended
				// (jitTargetsFinish): a call's entry callTargets learns by
				// its code in place (jitLearnedByCode) stays as it was in
				// the function's learning, learned by its code again at
				// the next call of Go there or derived again.
				x := jitLearnIn(rpc, cl, reg, o)
				x.byCode = true
				l.took()
				l.inlines = append(l.inlines, x)
			}
		}
		return in, true
	}
	k.holders = append(k.holders, o)
	k.inlined = append(k.inlined, cl)
	if l != nil {
		have := false
		for i := range l.inlines {
			if x := &l.inlines[i]; x.pc == rpc && x.obj.is(o) {
				have = true
				break
			}
		}
		if !have {
			// Where its exits are counted (jitInlineLeft).
			l.took()
			l.inlines = append(l.inlines, jitLearnIn(rpc, cl, reg, o))
		}
	}
	return in, true
}

// jitLateCallee is an inline site's callee whose feedback is made once
// the build inlines it (ssa.InlineSite's Late), of src, the source the
// site's answer was found of: cl's program p, callee the function the
// call checks it calls, 0 for any of cl's code, its forwarding frame fwd
// where it is a forwarder inlined with its call's arguments. A build
// orders every call it may inline by its callee's size and frequency and
// inlines what its budget admits; the feedback of every callee it was
// offered, made as each was answered, had been most of what its asking
// did -- and, for a compile in the background, every callee's snapshot
// derived on the worker, whether the build inlined it or not. One is made
// in the compile scratch where the compile has one (newLateCallee), and
// lasts as long as the compile.
type jitLateCallee struct {
	// Nothing compares one: no equality function is made for it.
	_      [0]func()
	src    jitInlineSrc
	cl     *closure
	callee Object
	p      *ir.Program
	fwd    *jitForwardFrame
	fb     ssa.Feedback
}

// Resolve is ssa.LateSite's: the callee's feedback, made at the first
// ask (calleeOf).
func (c *jitLateCallee) Resolve() (ssa.Feedback, bool) {
	if c.fb == nil {
		c.fb = c.src.calleeOf(c.cl, c.callee, c.p, c.fwd)
	}
	// None where a snapshot's walk did not gather the callee: not inlined
	// (jitInlineSnap's take).
	return c.fb, c.fb != nil
}

// jitByCodeInlinable reports whether fn's body may be inlined at a call
// that checks its function by its code (ssa.InlineSite's ByCode), its
// closure the callee's at run time: one whose operations that read its
// closure natively are its captured bindings' reads and writes, which the
// inlined code makes in the callee's cells -- what else reads it, a
// closure it makes, its arguments, leaves native code, Go making the frame
// of the closure the call called (jitRegInlined) -- not a generator's or
// an async function's, nor one that evaluates code, nor an arrow that
// reads new.target, which its closure may have captured, nor one that
// reads or writes through super or a class's private names, or declares
// what its template's environment binds.
func jitByCodeInlinable(fn *bytecode.Function) bool {
	if fn.Async || fn.Generator || fn.HasDirectEval || fn.UsesNewTarget && fn.Kind == bytecode.KindArrow {
		return false
	}
	rc := fn.RegCode()
	if rc == nil {
		return false
	}
	for _, w := range rc.Code {
		switch w.Op() {
		case bytecode.RAddPrivateGetter, bytecode.RAddPrivateMethod, bytecode.RAddPrivateSetter,
			bytecode.RAwait, bytecode.RCheckGlobalLex, bytecode.RClassGetter, bytecode.RClassGetterIndex, bytecode.RClassIndex,
			bytecode.RClassSetter, bytecode.RClassSetterIndex, bytecode.RDeclareGlobalLex,
			bytecode.RDeclareModuleLex, bytecode.RDefineGlobalFunc, bytecode.RDefinePrivate, bytecode.RDefinePrivateGetter,
			bytecode.RDefinePrivateMethod, bytecode.RDefinePrivateSetter, bytecode.RDeleteSuper, bytecode.RDirectEval,
			bytecode.RForAwaitOfStart, bytecode.RGenEntry, bytecode.RGetPrivate,
			bytecode.RInitGlobalLex, bytecode.RInitModuleLex, bytecode.RInstallPrivateMethods, bytecode.RNewClass,
			bytecode.RNewPrivateMethods, bytecode.RPrivateIn, bytecode.RPrivateName,
			bytecode.RSetFuncName, bytecode.RSetHomeObject, bytecode.RSetPrivate, bytecode.RSuperBase, bytecode.RSuperCall,
			bytecode.RSuperForward, bytecode.RSuperGet, bytecode.RSuperGetIndex, bytecode.RSuperSet, bytecode.RSuperSetIndex,
			bytecode.RSuperSpread, bytecode.RYield, bytecode.RYieldStar:
			return false
		}
	}
	return true
}

// jitTemplateClosure is a closure of cl's template -- its function, its
// prepared state and its realm -- with no captured bindings: what code
// that inlines a callee learned by its code names the callee's level by
// (jitInlineSiteOf), whose register code, names and caches are its
// template's, the bindings the closure called at run time has.
func jitTemplateClosure(cl *closure) *closure {
	return &closure{fn: cl.fn, closureCode: cl.closureCode, realm: cl.realm}
}

// jitRegCallColdOf reports whether the call at the program's instruction pc,
// register pc rpc, of cl's function, which the interpreter counts every
// call of, is made too seldom for each invocation of the frame's function
// to be inlined (ssa.MinInliningFrequency), as V8's Turbofan asks the
// frequency before it forces a small function in -- not where the code
// learned a call there it does not count; nor a call inside a callee
// inlined, which is inlined however seldom it is made, as V8 inlines the
// callee and leaves such a call a call, which an inlined frame does not
// make: of src, and l, what the code learned.
func jitRegCallColdOf(src jitInlineSrc, l *jitEntry, pc int, rpc int32, cl *closure) bool {
	if cl == nil || src.callee() || !src.counted(cl) {
		return false
	}
	if l != nil {
		for _, list := range [...][]jitInline{l.inlines, l.nativeCalls} {
			for i := range list {
				x := &list[i]
				// Not framed (jitFramed): no counted callee. One that died
				// is as never learned.
				if x.pc != rpc || x.dead() {
					continue
				}
				if xcl := x.closure(); xcl == nil || !src.counted(xcl) {
					return false
				}
			}
		}
	}
	fr, ok := src.frequency(pc)
	return ssa.TooSeldom(fr, ok)
}

// jitForEachOf is ForEach's answer at the program's instruction pc of q's
// function, from what src and q's source have -- see jitRegFeedback's
// ForEach.
func jitForEachOf(q *jitCallCtx, pc int, src jitInlineSrc) (ssa.ForEachSite, bool) {
	w, op, ok := jitRegAt(q.p, q.rc, pc)
	l := q.src.learned()
	if !ok || op != ir.Host || !q.p.Code[pc].Window || w.Op() != bytecode.RCallMW || l == nil {
		return ssa.ForEachSite{}, false
	}
	rpc := int32(q.p.Origin[pc])
	if src.siteAtTop(int(rpc)) {
		// A loop whose checks kept failing, at the top of its ladder
		// (jitRegSiteTop): Go's call.
		return ssa.ForEachSite{}, false
	}
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if x.pc != rpc || !x.forEach || !x.cb.set() {
			continue
		}
		// Each read once: a callback that died since it was learned is
		// known by its code (target), and a loop whose built-in or typed
		// arrays' prototype died is as never learned.
		cb, cbObj, byCode := x.target()
		obj, typed := x.object(), x.typedProto()
		if cb == nil || cbObj == 0 && x.cbObj.set() && !byCode || obj == 0 || typed == 0 && x.proto.set() {
			continue
		}
		kind := src.loopKind(obj)
		if kind == 0 {
			return ssa.ForEachSite{}, false
		}
		var proto uintptr
		k := q.src.keep()
		if kind&abi.LoopTyped != 0 {
			// A typed array's, of the type its prototype is.
			t := src.typedProto(typed)
			if typed == 0 || t < 0 {
				return ssa.ForEachSite{}, false
			}
			kind |= t << abi.LoopTypedShift
			proto = uintptr(typed)
			k.holders = append(k.holders, typed)
		}
		reg := src.reg(cb)
		argc := jitLoopArgc(kind)
		if kind&abi.LoopKindMask == abi.LoopSort && !jitRegSortComparator(cb.fn, reg.rc) {
			// Native code sorts only with a comparator it may call again at
			// will.
			return ssa.ForEachSite{}, false
		}
		site, ok := q.callSite(pc, cbObj, cb, reg, argc, true, nil, 0, byCode, false)
		if !ok {
			return ssa.ForEachSite{}, false
		}
		k.holders = append(k.holders, obj)
		fe := ssa.ForEachSite{Fn: uintptr(obj), Kind: kind, Proto: proto, Callback: site}
		if in, ok := q.callbackInline(src, i, x, cb, cbObj, byCode, site, argc); ok {
			fe.Inline = &in
			if fe.Made = q.madeCallback(pc, cb, src); fe.Made != nil && l.callbackSeen {
				fe.Made.Seen = true
			}
		}
		return fe, true
	}
	return ssa.ForEachSite{}, false
}

// callbackInline is the InlineSite of x's callback, cl, of function object
// o, or known by its code (byCode), as x's one read gave them (target): x
// the i-th of the learning's native calls, a loop's (ForEach), of src, for
// native code to inline in the loop, under the rules a register callee's
// inlining follows (jitRegFeedback's Inline): the one closure the loop has
// been given, which the loop checks it is given, its window the loop's
// call's operands -- or, one made anew at each call of
// its maker (byCode), no object, for the builder to inline where the
// caller makes it just before the call (madeCallback, ssa's madeAt) -- not
// an arrow that reads its this, which may come from any frame, nor a
// sloppy function that reads its this, which the loop's call coerces --
// the global object for the undefined a loop without a thisArg gives it
// (ssa's Coerce with a ThisSlot): inlined, its this was the loop's
// undefined, this === globalThis false. Nor one whose inlining in the loop
// left native code too often (jitInlineLeft's cbLeft, counted on the
// loop's own entry), called natively since: kept among the call's
// inlines, its leaving had made the loop's call a native call of the
// callback, and the loop was built no more.
func (q *jitCallCtx) callbackInline(src jitInlineSrc, i int, x *jitInline, cl *closure, o Object, byCode bool, site ssa.CallSite, argc int) (ssa.InlineSite, bool) {
	if site.ArrowThis || cl.fn == q.fn || src.noInlined(cl.fn) ||
		cl.fn.CoerceThis && cl.fn.UsesThis && cl.fn.Kind != bytecode.KindArrow || src.cbLeft(i, x) {
		return ssa.InlineSite{}, false
	}
	reg := src.reg(cl)
	// One that keeps its arguments only to read them by index and count
	// them (jitRegReadsArguments) reads the loop's call's (InlineSite's
	// ReadsArguments), as Inline's callees do; any other that keeps them
	// is called. Turned away, a map's callback reading arguments[1] was a
	// native call at every element, its frame's entry ten times the body.
	reads := reg.args
	if reads && !src.readsArgs(cl) {
		return ssa.InlineSite{}, false
	}
	p, err := src.lower(cl, reg.rc, jitLowerInline)
	if err != nil {
		return ssa.InlineSite{}, false
	}
	src.seenInlined(cl)
	k := q.src.keep()
	of := o
	if byCode {
		of = 0
	}
	in := ssa.InlineSite{
		Program: p, Feedback: src.madeOf(cl, of, src.code(cl.fn), p), Inlined: src.inlinedOf(cl), Callee: site.Callee, Closure: site.Closure,
		Argc: argc, Method: true, Params: 2 + int(reg.params), ThisSlot: -1, Window: true,
		Coerce: site.Coerce, Upvalues: jitUpvalueCells(o, cl), ReadsArguments: reads,
	}
	if byCode {
		// No object, the closure the caller makes: its captured bindings
		// the caller's own slots (ssa.InlineSite's Captured), the builder's.
		in.Callee, in.Closure, in.Upvalues = 0, uintptr(unsafe.Pointer(cl)), 0
		k.inlined = append(k.inlined, cl)
		return in, true
	}
	k.holders = append(k.holders, o)
	k.inlined = append(k.inlined, cl)
	return in, true
}

// madeCallback is the closure the method call at the program's instruction
// pc is given, if its code makes it just before the call -- a closure of
// cl's function, closure_w writing the call's first argument's register,
// one or two register instructions before it -- which native code inlining
// the call need not make (ssa.MadeCallback): its template, which the code
// keeps, as the inlined frame's closure an exit names, and what it
// captures. Not an arrow that reads its maker's new.target or super
// (jitNeedsMaker). Nothing between its making and the call closes what it
// captures (ssa's madeAt).
func (q *jitCallCtx) madeCallback(pc int, cl *closure, src jitInlineSrc) *ssa.MadeCallback {
	call := q.p.Code[pc]
	if q.cl == nil || !call.Window {
		return nil
	}
	rpc := q.p.Origin[pc]
	for at := pc - 1; at >= 0 && rpc-q.p.Origin[at] <= 2; at-- {
		in := q.p.Code[at]
		if in.Op != ir.Closure || in.Dest != call.Left.Slot+2 {
			continue
		}
		k, consts := int(in.Key), q.src.consts()
		if k >= len(consts) || k >= len(q.rc.Caps) {
			return nil
		}
		kp := q.src.keep()
		c := jitTemplateCell[struct{}](kp, &consts[k])
		t := src.templateOf(*c)
		if t == nil || t.fn != cl.fn || t.fn.ReadsMaker {
			return nil
		}
		caps, ok := jitMadeCaptures(q.rc, t, k)
		if !ok {
			return nil
		}
		kp.inlined = append(kp.inlined, t)
		kp.made = append(kp.made, t)
		return &ssa.MadeCallback{PC: at, Template: uintptr(unsafe.Pointer(c)), Closure: uintptr(unsafe.Pointer(t)), Captures: caps, Seen: jitFrameCallee(t.fn)}
	}
	return nil
}

// jitMadeCaptures are what t, the template of the maker's constant k, of
// the maker's register code rc, captures (ssa.MadeCallback's Captures): a
// register of the maker's, by its code's Caps, index<<1|1, or one of the
// maker's own captured bindings, index<<1.
func jitMadeCaptures(rc *bytecode.RegCode, t *closure, k int) ([]int32, bool) {
	caps := make([]int32, len(t.fn.Upvalues))
	for i, desc := range t.fn.Upvalues {
		if !desc.FromParent {
			caps[i] = int32(desc.Index) << 1
			continue
		}
		if k >= len(rc.Caps) || i >= len(rc.Caps[k]) {
			return nil, false
		}
		caps[i] = int32(rc.Caps[k][i])<<1 | 1
	}
	return caps, true
}

// jitCalledTemplate is the template closure_w w, of the maker's register
// code rc whose closure is cl, makes, which CalledClosure may answer
// with, nil for none: a template that reads nothing of its maker's frame
// a native callee's lacks (jitNeedsMaker), whose captures the maker's code
// names (jitMadeCaptures).
func jitCalledTemplate(r *Runtime, rc *bytecode.RegCode, cl *closure, w bytecode.RInstr) (t *closure, k int) {
	if w.Op() != bytecode.RClosureW || cl == nil {
		return nil, 0
	}
	k = int(w.BC())
	if k >= len(cl.consts) || k >= len(rc.Caps) {
		return nil, 0
	}
	c := cl.consts[k]
	t = r.templateOf(c)
	if t == nil || t.fn.ReadsMaker {
		return nil, 0
	}
	if _, ok := jitMadeCaptures(rc, t, k); !ok {
		return nil, 0
	}
	return t, k
}

// jitCalledClosureOf is CalledClosure's answer at the program's
// instruction pc of q's function, from what src and q's source have -- see
// jitRegFeedback's CalledClosure.
func jitCalledClosureOf(q *jitCallCtx, pc int, src jitInlineSrc) (ssa.MadeCallback, ssa.InlineSite, bool) {
	w, op, ok := jitRegAt(q.p, q.rc, pc)
	if !ok || op != ir.Closure || w.Op() != bytecode.RClosureW || q.src.learned() == nil || src.callee() || q.cl == nil {
		return ssa.MadeCallback{}, ssa.InlineSite{}, false
	}
	k, consts := int(w.BC()), q.src.consts()
	if k >= len(consts) || k >= len(q.rc.Caps) {
		return ssa.MadeCallback{}, ssa.InlineSite{}, false
	}
	kp := q.src.keep()
	c := jitTemplateCell[struct{}](kp, &consts[k])
	t := src.templateOf(*c)
	if t == nil || t.fn.ReadsMaker {
		return ssa.MadeCallback{}, ssa.InlineSite{}, false
	}
	caps, ok := jitMadeCaptures(q.rc, t, k)
	if !ok {
		return ssa.MadeCallback{}, ssa.InlineSite{}, false
	}
	site, ok := q.madeInline(src, t)
	if !ok {
		return ssa.MadeCallback{}, ssa.InlineSite{}, false
	}
	// sharecheck: t is a template of the code's own, not a function's closure.
	// Listed twice it would be walked twice, and found at its first place:
	// nothing a script or a compile tells apart.
	if !slices.Contains(kp.made, t) {
		kp.inlined = append(kp.inlined, t)
		kp.made = append(kp.made, t)
	}
	return ssa.MadeCallback{PC: pc, Template: uintptr(unsafe.Pointer(c)), Closure: uintptr(unsafe.Pointer(t)), Captures: caps}, site, true
}

// madeInline is the InlineSite of t's function, a closure the function
// makes (CalledClosure), of src, to inline as a plain call of it, under
// the rules a register callee's inlining follows (Inline): register code
// of the form's own layout a call enters, its arguments kept only to be
// read (ReadsArguments), not the function's own; its window the call's --
// the function, a plain call's receiver, which a callee reading it is
// given (InlineSite's ThisCell), the arguments -- and no closure object:
// the builder's to know. An arrow that reads its this reads the maker's,
// its register 1, as closure_w gives it the frame's register 1
// (InlineSite's LexThis), as V8's inlined arrow reads a context slot of
// its maker's -- not in a derived constructor, whose this may not be
// bound yet.
func (q *jitCallCtx) madeInline(src jitInlineSrc, t *closure) (ssa.InlineSite, bool) {
	fn := t.fn
	rc := src.code(fn)
	switch fn.Kind {
	case bytecode.KindNormal, bytecode.KindArrow, bytecode.KindMethod:
	default:
		return ssa.InlineSite{}, false
	}
	if rc == nil || !rc.Wide || fn.Async || fn.Generator || fn.HasDirectEval ||
		fn == q.fn || src.noInlined(fn) {
		return ssa.InlineSite{}, false
	}
	// One that keeps its arguments only to read them by index and count
	// them (jitRegReadsArguments) reads the call's (InlineSite's
	// ReadsArguments), as Inline's callees do; any other that keeps them is
	// called.
	reads := false
	if rc.UsesArguments || rc.ForwardsArguments || rc.KeepsArgs {
		if !src.readsArgs(t) {
			return ssa.InlineSite{}, false
		}
		reads = true
	}
	lexThis := fn.Kind == bytecode.KindArrow && fn.UsesThis
	if lexThis && q.fn.Kind == bytecode.KindDerivedConstructor {
		return ssa.InlineSite{}, false
	}
	p, err := src.lower(t, rc, jitLowerInline)
	if err != nil {
		return ssa.InlineSite{}, false
	}
	if reg := src.reg(t); reg != nil && reg.rc == rc {
		// What its sites' caches have seen besides their entries, as an
		// inlined callee's (Inline).
		src.seenInlined(t)
	}
	k := q.src.keep()
	in := ssa.InlineSite{
		Program: p, Feedback: src.madeOf(t, 0, rc, p),
		Closure: uintptr(unsafe.Pointer(t)), Params: 2 + rc.Params, ThisSlot: -1, Window: true, ReadsArguments: reads,
	}
	switch {
	case lexThis:
		in.LexThis, in.LexThisSlot = true, 1
	case fn.UsesThis && fn.Kind != bytecode.KindArrow:
		// A plain call's receiver: the global object a sloppy callee's is,
		// or undefined.
		cell := new(Value)
		*cell = Undefined
		if fn.CoerceThis {
			*cell = src.global()
		}
		k.cells = append(k.cells, cell)
		in.ThisCell = uintptr(unsafe.Pointer(cell))
	}
	return in, true
}
