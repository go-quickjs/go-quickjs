//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Call feedback per call site on its template (closureCode's jitCallFB),
// shared by every copy of the site -- the interpreter's, jitIn's calls,
// a loop's peeled copy, a callee's inlined in any caller, an on-stack
// replacement's, the compiles after -- V8-like: V8's feedback vector keeps
// a call site's slot across compiles and inlined copies, but holds one
// function or one feedback cell where a slot here holds four.
//
// Each slot holds:
//   - seen: the bytecode.Function addresses Go has made the site's calls
//     of for jitIn (abi.GoCallState's JITInSeen points to &slot.seen), up
//     to jitCallTargets (4), the last word abi.JITInAny once more have
//     been met.
//   - targets: up to jitCallTargets script functions the site's call
//     misses met -- the native call handlers' (nativeCallMiss, which notes
//     what Go's call path then makes, so that regCallSlow and
//     regCallThrough carry no note), a call through
//     Function.prototype.call's among them (jitNoteCallThrough) --
//     held weakly (jitWeakObj, jitWeakClosure) so that closures of
//     finished runs are not kept, a second closure of one function's code
//     turning its target into one by its code (byCode, with its template).
//     Go's calls from native code learn theirs as before (jitRegCallSeen),
//     not here; the Go table's misses note none.
//   - flags: whether the site met a function native callers never call
//     (jitFeedGeneric) or more than jitCallTargets script functions
//     (jitFeedMega), neither taken back.
//
// A site that never leaves the interpreter's one-entry cache allocates
// nothing: jitCallFB is made only when a site meets a second function, a
// generic one where the cache held another, or a compile's call state is
// wired to it.

const (
	jitFeedGeneric uint8 = 1 << iota
	jitFeedMega
	// jitFeedRan, in a view alone (jitCallFeedOf), says the site's cache
	// held a function a turn's end kept weakly (regSeen) that the
	// collector has taken since (regCallsRestored): the site ran, though
	// its cache is empty now. A site is unfed only where nothing says it
	// ran (jitCallCtx's unfed): what the JIT is compiled with does not
	// depend on when the collector ran (TestJITLearningIgnoresCollections),
	// as V8's call feedback, its target cleared, is no insufficient
	// feedback.
	jitFeedRan
	// jitFeedNew says a construction ran at the site that filled its
	// cache with nothing (regNewRan): the interpreter fills new_w's cache
	// only for a base constructor of its own register code and a derived
	// one, so that the site is fed (jitCallCtx's unfed) though its cache
	// holds no constructor.
	jitFeedNew
	// jitFeedNewMet says the construction at the site met a second
	// constructor of one function's code, a class or a function made anew
	// (regNewMet): Go's from native code, whatever it constructs with
	// (jitRegGenericNew), from the function's next compile on.
	jitFeedNewMet
	// jitFeedDeep says a call in tail position at the site ran where the
	// stack was deep, where the interpreter gives the caller's frame up
	// (regTailRan; the native handlers' jitCountDeep, read into it): such
	// a call, inlined in an inlined frame, is planned with that frame left
	// out deeper (ssa.InlineSite's TailDeep), and one no run made deep
	// deoptimizes there.
	jitFeedDeep
)

// jitCallTarget is a script function a call site's handlers met, held
// weakly so closures from finished runs are not retained.
type jitCallTarget struct {
	_      [0]func()
	obj    jitWeakObj
	cl     jitWeakClosure
	tmpl   *jitTemplate
	byCode bool
	via    bool
}

// jitCallFeed is a call site's shared feedback slot on its template
// (closureCode.jitCallFB).
type jitCallFeed struct {
	_       [0]func()
	seen    abi.JITInSeen
	targets []jitCallTarget
	flags   uint8
}

// jitFeedEntry is a resolved target from a jitCallFeed, used by callTargets
// for both live feedback and background snapshots.
type jitFeedEntry struct {
	_      [0]func()
	o      Object
	cl     *closure
	byCode bool
	via    bool
}

// jitCallFeedView is the resolved view of one call site's jitCallFeed,
// passed by value with no allocation.
type jitCallFeedView struct {
	_       [0]func()
	entries [jitCallTargets]jitFeedEntry
	n       uint8
	flags   uint8
}

// view resolves s's live targets into a value view.
func (s *jitCallFeed) view() jitCallFeedView {
	var v jitCallFeedView
	v.flags = s.flags
	for i := range s.targets {
		if int(v.n) >= len(v.entries) {
			break
		}
		t := &s.targets[i]
		cl := t.cl.get()
		if cl == nil && t.byCode && t.tmpl != nil {
			cl = (*closure)(t.tmpl)
		}
		if cl == nil {
			continue
		}
		o := t.obj.get()
		if o == 0 && !t.byCode {
			continue
		}
		v.entries[v.n] = jitFeedEntry{o: o, cl: cl, byCode: t.byCode, via: t.via}
		v.n++
	}
	return v
}

// byCode reports whether the handlers met two closures of cl's code at the
// site (jitCallTarget's byCode).
func (v *jitCallFeedView) byCode(cl *closure) bool {
	for i := range v.entries[:v.n] {
		if e := &v.entries[i]; e.byCode && !e.via && jitRegSameClosureCode(e.cl, cl) {
			return true
		}
	}
	return false
}

// addTarget records (o, cl) in the targets of s, a site of cc's, promoting a
// second closure of the same template to byCode and marking jitFeedMega past
// jitCallTargets. A target is weak in what it names but its template, which cc
// has from then on: the collector is told of cc.
func (s *jitCallFeed) addTarget(r *Runtime, cc *closureCode, o Object, cl *closure, via bool) {
	if s.flags&jitFeedMega != 0 || o == 0 || cl == nil {
		return
	}
	for i := range s.targets {
		t := &s.targets[i]
		if t.via != via {
			continue
		}
		if t.byCode && t.cl.sameCode(cl) {
			if t.cl.dead() {
				t.cl = jitWeakClosureOf(cl)
			}
			return
		}
		if t.obj.is(o) {
			return
		}
		if !via && t.cl.sameCode(cl) {
			// A second closure of the code -- one the caller makes anew
			// at each of its runs among them -- by its code from now on,
			// as a compile learns it (jitLearnsByCode). A target for each
			// closure had made the site megamorphic at its fifth run.
			t.byCode = true
			t.cl = jitWeakClosureOf(cl)
			t.obj = jitWeakObjOf(o)
			t.tmpl = jitTemplateOf(cl)
			r.heap.TouchRecord(heap.RecordTemplate, cc.recordID)
			return
		}
	}
	r.heap.TouchRecord(heap.RecordTemplate, cc.recordID)
	if len(s.targets) >= jitCallTargets {
		n := 0
		for i := range s.targets {
			t := &s.targets[i]
			if t.byCode && t.tmpl != nil || !t.obj.dead() && !t.cl.dead() {
				s.targets[n] = *t
				n++
			}
		}
		clear(s.targets[n:])
		s.targets = s.targets[:n]
		if len(s.targets) >= jitCallTargets {
			s.flags |= jitFeedMega
			return
		}
	}
	s.targets = append(s.targets, jitCallTarget{obj: jitWeakObjOf(o), cl: jitWeakClosureOf(cl), via: via})
}

// jitCallSeenSlot returns the stable address of site's shared JITInSeen
// array on cc, of register code of sites call sites, allocating
// cc.jitCallFB lazily if needed; nil where cc's vector was made for
// another count, which a slot of it is never replaced for: code wired
// before points into it.
func (cc *closureCode) jitCallSeenSlot(sites, site int) *abi.JITInSeen {
	if cc.jitCallFB == nil {
		cc.jitCallFB = make([]jitCallFeed, sites)
	}
	if len(cc.jitCallFB) != sites {
		return nil
	}
	return &cc.jitCallFB[site].seen
}

// regNewRan notes that the construction at call site site of caller's
// register code c ran and filled the site's cache with nothing -- a
// built-in's, a class's with fields, a proxy's, a bound function's
// (regConstruct) -- on the template's feedback (jitFeedNew): such a site
// is fed, as V8's construction feedback of a target it does not inline
// is, and only a construction no run has made is compiled as a
// deoptimization for insufficient feedback (jitCallCtx's unfed). Noted on
// every path that makes a construction and fills no cache: the
// construction's slow path (rsNewW), where the Go table, the native
// handlers' new_w and the baseline tier's owned new_w make all such
// constructions, and Go's for native code (jitRegGoCall,
// jitRegGoCallInlined), whose learning of the site (jitRegGenericNew) is
// the one entry's, where this is every compile's of the template; and a
// construction whose cache a turn's end let go of, which the JIT's read of
// the caches does not fill again (regCallsRestored).
func (r *Runtime) regNewRan(caller *closure, c *regCode, site uint16) {
	if !r.jitEnabled || caller == nil || c == nil || c.typed || int(site) >= c.rc.CallSites {
		return
	}
	if uint(site) < uint(len(caller.regCalls)) && caller.regCalls[site].callee != 0 {
		return
	}
	cc := caller.closureCode
	if cc.jitCallFB == nil {
		cc.jitCallFB = make([]jitCallFeed, c.rc.CallSites)
	}
	if int(site) < len(cc.jitCallFB) {
		cc.jitCallFB[site].flags |= jitFeedNew
	}
}

// regNewMet notes that the construction at call site site of caller's
// register code c, whose cache held prev, constructed with another
// constructor of the same function's code (jitFeedNewMet): a class or a
// function made anew, as V8's construction feedback goes megamorphic at a
// site's second constructor -- where the site holds constructors of codes
// apart, as many as it constructs natively (jitCallTargets). It is the rule
// of a call that meets a second closure of a code (jitLearnsByCode), but
// that a construction by its code is Go's: its objects are of each
// constructor's own prototype.
func (r *Runtime) regNewMet(caller *closure, c *regCode, site uint16, prev Object) {
	if prev == 0 || !r.jitEnabled || caller == nil || c == nil || c.typed || uint(site) >= uint(len(caller.regCalls)) {
		return
	}
	cc := caller.closureCode
	if int(site) < len(cc.jitCallFB) && cc.jitCallFB[site].flags&jitFeedNewMet != 0 {
		return
	}
	if o := caller.regCalls[site].callee; o == 0 || o == prev || !r.jitSameFunction(o, prev) {
		return
	}
	if cc.jitCallFB == nil {
		cc.jitCallFB = make([]jitCallFeed, c.rc.CallSites)
	}
	if int(site) < len(cc.jitCallFB) {
		cc.jitCallFB[site].flags |= jitFeedNewMet
	}
}

// jitSameFunction reports whether a and b are closures of one function's
// code, of one environment and realm -- of a derived class with no
// constructor of its own, whose construction is its base's, the class's own.
func (r *Runtime) jitSameFunction(a, b Object) bool {
	x, y := r.objFn(a), r.objFn(b)
	return x != nil && y != nil && x.closure != nil && y.closure != nil && jitRegSameClosureCode(x.closure, y.closure)
}

// jitRegNewsMet has the constructions of c, cl's register code, that met a
// second constructor of one code in the interpreter (jitFeedNewMet) Go's in
// the code compiled next (jitRegGenericNew).
func jitRegNewsMet(cl *closure, c *regCode, l *jitEntry) {
	if !slices.ContainsFunc(cl.jitCallFB, func(s jitCallFeed) bool { return s.flags&jitFeedNewMet != 0 }) {
		return
	}
	for rpc := range c.rc.Code {
		if w := regAt(c.code, rpc); w.Op() == bytecode.RNewW && int(w.C()) < len(cl.jitCallFB) && cl.jitCallFB[w.C()].flags&jitFeedNewMet != 0 {
			jitRegGenericNew(l, rpc)
		}
	}
}

// regTailRan notes that the call in tail position w, at a call site of
// caller's register code c, ran where the stack was deep, where the
// interpreter gives the caller's frame up (regTailCallW), or arrived there
// in code that inlined the caller and deoptimized for it
// (jitRegInlineLeft), on the template's feedback (jitFeedDeep). The native
// handlers note it on the site's call count (jitCountDeep), which
// jitCallFeedOf reads as the same.
func (r *Runtime) regTailRan(caller *closure, c *regCode, w bytecode.RInstr) {
	site := w.C()
	if !r.jitEnabled || caller == nil || c == nil || c.typed || int(site) >= c.rc.CallSites {
		return
	}
	cc := caller.closureCode
	if cc.jitCallFB == nil {
		cc.jitCallFB = make([]jitCallFeed, c.rc.CallSites)
	}
	if int(site) < len(cc.jitCallFB) {
		cc.jitCallFB[site].flags |= jitFeedDeep
	}
}

// jitRegTailCallAt reports whether register pc pc of c is a call in tail
// position, tail_call_w's or tail_call_method_w's.
func jitRegTailCallAt(c *regCode, pc int) bool {
	if pc < 0 || pc >= len(c.rc.Code) {
		return false
	}
	op := regAt(c.code, pc).Op()
	return op == bytecode.RCallWT || op == bytecode.RCallMWT
}

// jitNoteCallFeed records a callee met by a call's miss (jitNoteCallMet,
// jitNoteCallKind, jitNoteCallThrough) at call site site of caller's register
// code c, before prev (if non-nil), the site's cache, is overwritten.
func (r *Runtime) jitNoteCallFeed(caller *closure, c *regCode, site int, prev *regCallCache, o Object, cl *closure, via, generic bool) {
	if !r.jitEnabled || caller == nil || c == nil || c.typed || site < 0 || site >= c.rc.CallSites {
		return
	}
	cc := caller.closureCode
	if !cc.regCallsYoung {
		if len(cc.regCalls) != 0 {
			r.regCallsHold(cc)
		} else {
			r.callsListed(cc)
		}
	}
	// Fast path: monomorphic first fill with nothing in jitCallFB.
	var prevObj Object
	if prev != nil {
		prevObj = prev.callee
	}
	if cc.jitCallFB == nil {
		if prevObj == 0 || prevObj == o {
			if !generic || prev != nil {
				return
			}
		}
		cc.jitCallFB = make([]jitCallFeed, c.rc.CallSites)
	}
	if site >= len(cc.jitCallFB) {
		return
	}
	slot := &cc.jitCallFB[site]
	// Seed from the cache entry about to be overwritten when the slot has
	// recorded nothing yet.
	if len(slot.targets) == 0 && slot.flags&^(jitFeedNew|jitFeedDeep) == 0 && prev != nil && prev.callee != 0 && prev.callee != o {
		switch {
		case jitRegCallKind(prev):
			slot.addTarget(r, cc, prev.callee, prev.cl, false)
		case prev.kind&regCallThrough != 0 && prev.cl != nil:
			slot.addTarget(r, cc, prev.callee, prev.cl, true)
		default:
			slot.flags |= jitFeedGeneric
		}
	}
	if generic {
		slot.flags |= jitFeedGeneric
		return
	}
	slot.addTarget(r, cc, o, cl, via)
}

// jitNoteCallMet notes, at the call w's site, a callee o the native call
// handler's cache e did not hold, as the call's miss meets it
// (nativeCallMiss), where Go's call (regCallSlow), which the miss may go
// on to, makes it without the site's cache taking it as a target: a call
// its marks make (regMarkedCall), a built-in, a bound function, a function
// of no closure -- generic (jitFeedGeneric). Noted here, before the call,
// so that the interpreter's call path, which the JIT built in must leave
// as it is without it, carries none of the JIT's notes. A call through
// Function.prototype.call is jitNoteCallThrough's to note.
func (r *Runtime) jitNoteCallMet(f *frame, c *regCode, w bytecode.RInstr, pc int, e *regCallCache, o Object) {
	if o == r.callFn || c.typed {
		return
	}
	if w.Op().MethodCall() && pc < len(c.rc.Marks) {
		if m := c.rc.Marks[pc]; m != 0 && r.regMarked(c, o, pc, m) {
			r.jitNoteCallFeed(f.cl, c, int(w.C()), e, o, nil, false, true)
			return
		}
	}
	if fd := r.objFn(o); fd != nil && (fd.native != nil || fd.bound || fd.closure == nil) {
		r.jitNoteCallFeed(f.cl, c, int(w.C()), e, o, nil, false, true)
	}
}

// jitNoteCallThrough makes the call w at pc of Function.prototype.call, which
// the native call handler's cache e did not hold, by the Go handler, as the
// miss would, and notes at its site what the call through it met where its
// cache took that (regCallThrough): the function called, with the call's
// via mark -- a script function's closure a target, a built-in generic.
// Noted from what the cache holds after, so that regCallThrough carries
// no note of the JIT's.
func (r *Runtime) jitNoteCallThrough(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState, e *regCallCache) int {
	f, c, prev := st.f, st.c, *e
	next := regTable[w.Op()](regs, w, pc, st)
	if e.callee != 0 && e.callee != prev.callee && e.kind&regCallThrough != 0 {
		if e.kind&regCallNative != 0 {
			r.jitNoteCallFeed(f.cl, c, int(w.C()), &prev, e.callee, nil, true, true)
		} else if e.cl != nil {
			r.jitNoteCallFeed(f.cl, c, int(w.C()), &prev, e.callee, e.cl, true, false)
		}
	}
	return next
}

// jitNoteCallKind notes, at site of caller's register code c, the closure
// cl of o, which the native call handler's miss found the call's kind of
// (regCallKind): a target where the call enters it (kind), as the cache
// takes it, there or in Go's call; generic for a generator or an async
// function of this realm, whose object the call makes (regCallGen).
func (r *Runtime) jitNoteCallKind(caller *closure, c *regCode, site int, e *regCallCache, o Object, cl *closure, kind uint8, enter bool) {
	switch {
	case kind != 0:
		r.jitNoteCallFeed(caller, c, site, e, o, cl, false, false)
	case !enter && cl.fn.Generator != cl.fn.Async && r.objFn(o).extra == nil && cl.realm == r.Realm:
		r.jitNoteCallFeed(caller, c, site, e, o, nil, false, true)
	}
}

// jitCallFBCopy resolves cl's call feedback slots on the runtime's
// goroutine for a background compile's closure copy (jitClosureCopy).
func jitCallFBCopy(cl *closure) []jitCallFeedView {
	if cl == nil {
		return nil
	}
	if !slices.ContainsFunc(cl.jitCallFB, func(s jitCallFeed) bool { return len(s.targets) != 0 || s.flags != 0 }) && !jitCallsDied(cl) && !jitCountsDeep(cl) {
		// Slots made for jitIn's learned functions alone (seen), which no
		// compile reads, or none, and no site whose function died:
		// nothing to copy.
		return nil
	}
	out := make([]jitCallFeedView, max(len(cl.jitCallFB), len(cl.regCalls), len(cl.jitRegCounts)-1))
	for i := range out {
		out[i] = jitCallFeedOf(cl, i)
	}
	return out
}

// jitCallsDied reports whether a site of cl's call caches ran a function
// that died since a turn's end kept it (jitCallDied).
func jitCallsDied(cl *closure) bool {
	if cl == nil || cl.callsSeen() == nil {
		return false
	}
	for i := range cl.regCalls {
		if jitCallDied(cl, i) {
			return true
		}
	}
	return false
}

// jitCallDied reports whether site of cl's call caches is empty but ran a
// function a turn's end kept weakly (regSeen), which the collector has
// taken since -- tagged so (regSeenDied) where the caches were made again
// (regCallsRestored): the site ran (jitFeedRan).
func jitCallDied(cl *closure, site int) bool {
	seen := cl.callsSeen()
	if site < 0 || site >= len(seen) || site >= len(cl.regCalls) || cl.regCalls[site].callee != 0 {
		return false
	}
	x := &seen[site]
	return x.kind&regSeenDied != 0 || x.kind != 0 && x.callee == 0
}

// jitCallFeedOf returns site's resolved call feedback view on cl, or zero
// if none was recorded.
func jitCallFeedOf(cl *closure, site int) jitCallFeedView {
	if cl == nil || site < 0 {
		return jitCallFeedView{}
	}
	var v jitCallFeedView
	if site < len(cl.jitCallFB) {
		v = cl.jitCallFB[site].view()
	}
	if cl.callsSeen() != nil && jitCallDied(cl, site) {
		v.flags |= jitFeedRan
	}
	if c := cl.jitRegCounts; 1+site < len(c) && c[1+site]&jitCountDeep != 0 {
		// A call in tail position the native handlers met deep.
		v.flags |= jitFeedDeep
	}
	return v
}

// jitCountsDeep reports whether a site of cl's counts notes a call in tail
// position the native handlers met deep in the stack (jitCountDeep).
func jitCountsDeep(cl *closure) bool {
	for _, n := range cl.jitRegCounts[min(1, len(cl.jitRegCounts)):] {
		if n&jitCountDeep != 0 {
			return true
		}
	}
	return false
}

// jitWireInSeen wires each function-call GoCallState in code to its call
// site's shared JITInSeen slot on the owning function template (the root's
// for a call of the code's own, or the innermost inlined callee's for a
// call inside an inlined frame), so that targets learned by jitIn are
// shared across peeled copies, inlined copies, OSR, and recompiles. A
// state no template's site is found for gets a table of its own, which
// its code's calls alone learn in, so that jitIn makes its calls once
// Go has learned their targets there.
func (r *Runtime) jitWireInSeen(cl *closure, c *regCode, code *jit.SSACode) {
	if code == nil {
		return
	}
	for _, st := range code.GoCallStates() {
		if ssa.GoOp(st.Op&0xff) != ssa.GoCall {
			continue
		}
		kind := st.Op >> abi.GoOpKindShift & 0xff
		if kind != 0 && kind != abi.GoCallMethod {
			continue
		}
		st.JITInSeen = jitInSeenSlot(cl, c, st)
		if st.JITInSeen == nil {
			st.JITInSeen = new(abi.JITInSeen)
		}
	}
}

// jitInSeenSlot is the shared JITInSeen slot of st's call site
// (jitWireInSeen), nil where it has none.
func jitInSeenSlot(cl *closure, c *regCode, st *abi.GoCallState) *abi.JITInSeen {
	var cc *closureCode
	var rc *bytecode.RegCode
	var rpc int
	if st.Inline != 0 {
		in := (*closure)(nativePtr(&st.Inline))
		if in == nil || in.closureCode == nil || in.reg == nil {
			return nil
		}
		cc, rc, rpc = in.closureCode, in.reg.rc, int(st.InlinePC)
	} else {
		if cl == nil || cl.closureCode == nil || c == nil {
			return nil
		}
		cc, rc, rpc = cl.closureCode, c.rc, int(st.PC)
	}
	if rpc < 0 || rpc >= len(rc.Code) {
		return nil
	}
	w := rc.Code[rpc]
	switch w.Op() {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT:
		if site := int(w.C()); site < rc.CallSites {
			return cc.jitCallSeenSlot(rc.CallSites, site)
		}
	}
	return nil
}
