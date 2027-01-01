//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Native calls between register functions (docs/register-interpreter.md,
// "Tiering to the JIT"): native code made from register code calls a
// register function's native code directly -- through the function's link
// (jitLink), which holds its code's call entry while it has code native
// callers may call, the callee's window made at the VM's stack's top past
// the caller's frame (ssa.CallSite's Window), its context the caller's
// next. No frame of the VM's is made for a native call: where Go runs while
// native callees are under way -- a call of Go one of them makes
// (jitRegGoCallNested), a callee that left native code (jitRegUnwind) -- it
// makes each level's frame as regEnterW would, and pins each level's code
// (jitRegEntry's levels), which the cache then neither drops nor compiles
// again until the level is done: the code each level runs is its function's
// in the cache for as long as it runs.

// regLinkOf is the link native callers call cl's function's register code c
// through (ssa.CallSite's Entry): its code's call entry while it has code
// they may call (regSet), none otherwise -- a call of it then Go's, from
// native code.
func (s *jitState) regLinkOf(cl *closure, c *regCode) *jitLink {
	key := s.rt.jitRegKeyOf(cl)
	if h := cl.hint(); h != 0 && int(h) < len(s.hints) {
		// Found by the slot of the hint table the template's hint names
		// (regHint), with no lookup of the map: a slot holds a link that
		// regLinks has by its key until the link is let go of, which
		// empties the slot (regDropLink), and the slot is the link's own
		// (its hint) and the template's already.
		if l := s.hints[h].link; l != nil && l.key == key {
			return l
		}
	}
	if l := s.regLinks[key]; l != nil {
		s.regHint(cl, l)
		return l
	}
	if s.regLinks == nil {
		s.regLinks = map[jitKey]*jitLink{}
	}
	l := &jitLink{key: key, params: 2 + uint64(c.params), locals: uint64(c.numRegs), frame: uint64(c.numRegs),
		flags: s.rt.jitRegLinkFlags(cl, c)}
	if e := s.regCache[key]; e != nil && e.code != nil && !e.invalid && (e.life == nil || !e.life.notNative) {
		l.regSet(s, e)
	}
	s.regLinks[key] = l
	if life := s.regLearned[key]; life != nil {
		life.regLink = l
	}
	s.regHint(cl, l)
	return l
}

// regLinkIfCached gives cl's function its link (regLinkOf), and so the
// slot of the hint table a generic call finds it by, if the cache holds
// code of it, a refusal or none. A link of a function the cache holds
// nothing for, which a generic call would leave to Go all the same, is not
// made: Go's next call of it, once it has code, gives it one. Made at every
// such call of Go, the links of a program's stream of functions called once
// outnumbered the functions the cache held.
func (s *jitState) regLinkIfCached(cl *closure) {
	if h := cl.hint(); h != 0 && int(h) < len(s.hints) {
		if l := s.hints[h].link; l != nil && l.key == s.rt.jitRegKeyOf(cl) {
			// Its link already, found by its hint (regLinkOf), with no
			// lookup of the cache's map.
			return
		}
	}
	if s.regCache[s.rt.jitRegKeyOf(cl)] != nil {
		s.regLinkOf(cl, cl.reg)
	}
}

// regLinkFor is the link native callers call e's function's code through,
// nil where none has asked for one (regLinkOf), as regLinks has it by e's
// key.
func (s *jitState) regLinkFor(e *jitRegEntry) *jitLink {
	if e.life != nil && e.life.regLink != nil {
		return e.life.regLink
	}
	return s.regLinks[e.key]
}

// jitRegLinkFlags are the flags of the link of cl's function, whose
// register code is c (abi.LinkCoerce...): what a generic call reads of a
// function it has no site for (ssa.CallSite's Generic). LinkParams counts
// the window's function and receiver. A function a generic call may not
// make (abi.LinkNotGeneric) is one native callers do not call natively at
// a call compiled for it either (jitRegCallable): a class's constructor, a
// getter's, a setter's; one whose call is not its body, a generator's or an
// async function's; one that runs a direct eval; an arrow that reads
// new.target, which its closure may have captured and no generic call checks;
// one whose frame must have the scopes it was made inside (NeedsScopes);
// top-level code; and, under WithNodeQuirks, a sloppy function, whose
// f.arguments reads arguments past its parameters a native call does not
// keep. One that keeps its arguments (abi.LinkArgs) a generic call makes
// as a call compiled for it does (ssa.CallSite's FrameArgs): given them
// and their count in its context, up to as many as it holds (jitRegTarget).
func (r *Runtime) jitRegLinkFlags(cl *closure, c *regCode) uint64 {
	fn := cl.fn
	var f uint64
	if c.coerceThis {
		f |= abi.LinkCoerce
	}
	if fn.HasTailCall {
		f |= abi.LinkTail
	}
	if fn.Kind == bytecode.KindArrow {
		f |= abi.LinkArrow
	}
	if c.args {
		f |= abi.LinkArgs
	}
	if fn.Kind != bytecode.KindNormal && fn.Kind != bytecode.KindArrow && fn.Kind != bytecode.KindMethod ||
		!jitRegCalled(cl, c) || c.newTarget && fn.Kind == bytecode.KindArrow || fn.HasDirectEval || len(fn.EvalScopes) != 0 || fn.NeedsScopes || r.nodeQuirks && !fn.Strict {
		f |= abi.LinkNotGeneric
	}
	return f
}

// regHint gives cl's template a slot of the hint table holding l, its
// function's link: what a generic call finds a function's link by (mir's
// genericCheck). A link keeps its slot until its function is gone or the
// link is let go of (regPruneLinks, regUnhint). A table full is grown once
// room is made for its growth (regHintGrowth); where there is none, the
// link has no slot for now, and a generic call of the function is Go's
// until a later one finds the room. Grown with no room asked, the table,
// doubled at a link a compile's callee was given, left the JIT holding past
// its budget whatever the compiles made room for: 262,148 bytes of 262,144
// once a realm's run was done.
func (s *jitState) regHint(cl *closure, l *jitLink) {
	if l.hint == 0 {
		g := s.regHintGrowth()
		if g != 0 {
			// The room made may leave slots (regUnhint), taken below.
			s.budget = s.rt.jitBudget()
			if !s.makeRoom(g) {
				if cl.hint() != 0 {
					cl.setHint(0)
				}
				return
			}
			g = s.regHintGrowth()
		}
		var i uint32
		if n := len(s.hintFree); n != 0 {
			i = s.hintFree[n-1]
			s.hintFree = s.hintFree[:n-1]
		} else {
			if g != 0 {
				n := cap(s.hints) + g/int(unsafe.Sizeof(jitHintSlot{}))
				s.hints = append(make([]jitHintSlot, 0, n), s.hints...)
			}
			if len(s.hints) == 0 {
				// Slot 0 is no hint.
				s.hints = append(s.hints, jitHintSlot{})
			}
			i = uint32(len(s.hints))
			s.hints = append(s.hints, jitHintSlot{})
		}
		s.hints[i] = jitHintSlot{fn: uintptr(unsafe.Pointer(cl.fn)), link: l}
		s.hintTable = abi.HintTable{Slots: unsafe.Pointer(unsafe.SliceData(s.hints)), Len: uint64(len(s.hints))}
		l.hint = i
	}
	if cl.hint() != l.hint {
		cl.setHint(l.hint)
	}
}

// regHintGrowth is what the hint table grows by for a link given no slot,
// 0 where there is a free one or room for one more. A table that is full has
// the slots left freed first, if they are a quarter of it or more
// (regForgetHints): so it grows only while the links there are take more
// than three quarters of it.
func (s *jitState) regHintGrowth() int {
	n := len(s.hints) + 1
	if len(s.hints) == 0 {
		n++
	}
	if len(s.hintFree) != 0 || n <= cap(s.hints) {
		return 0
	}
	if len(s.hintLeft) != 0 && 4*len(s.hintLeft) >= len(s.hints) {
		s.regForgetHints()
		return 0
	}
	return (max(n, 2*cap(s.hints), 16) - cap(s.hints)) * int(unsafe.Sizeof(jitHintSlot{}))
}

// regUnhint empties l's slot of the hint table, its function gone, or its
// link let go of (regPruneLinks): a generic call finds no link in it. The
// templates whose hint it was may live on -- the link's realm's, its
// function's code let go of -- and name it, so that it is no other link's,
// of another realm or of another function, before they no longer do
// (regForgetHints).
func (s *jitState) regUnhint(l *jitLink) {
	if l.hint != 0 {
		s.hints[l.hint] = jitHintSlot{}
		s.hintLeft = append(s.hintLeft, l.hint)
		l.hint = 0
	}
}

// regForgetHints has every template that names a slot of the hint table with
// no link name none, and frees the slots left (regUnhint), for a link of any
// function. A template names a slot only while it has a record (setHint).
func (s *jitState) regForgetHints() {
	for _, cl := range s.rt.templateTable {
		if cl != nil && cl.closureCode != nil {
			if h := cl.hint(); h != 0 && (int(h) >= len(s.hints) || s.hints[h].link == nil) {
				cl.setHint(0)
			}
		}
	}
	s.hintWalked += len(s.rt.templateTable)
	s.hintFree, s.hintLeft = s.hintLeft, s.hintFree[:0] // none was free (regHintGrowth)
}

// regSet has native callers call e's code through l: its call entry, and
// the room its frame takes past the VM's stack's top, which a call checks
// (abi.Encoding's LinkFrame) -- never less than any code it had took; a
// generator's steps its generator entry.
func (l *jitLink) regSet(s *jitState, e *jitRegEntry) {
	l.setCode(e.code)
	if l.entry != 0 {
		// A call in tail position goes on at the code's tail entry, which
		// makes the frame past its window as the code's call entry would
		// (mir's windowTailJump, tailEntry).
		l.body = e.code.TailEntry()
	}
	// Code that keeps its arguments lays as many as a call gives, at
	// most abi.MaxGoArgs, past its registers (mir's argsEntry): room for
	// them in its frame's, which a generic call checks (abi.LinkFrame),
	// and below every context's StackEnd.
	area := 0
	if e.p.FrameArgs {
		area = abi.MaxGoArgs
	}
	l.frame = max(l.frame, uint64(e.p.Regs+e.scratch+e.frameEnd()+area))
	s.regLevels = max(s.regLevels, e.inlineLevels)
	if room := uint64(e.scratch + e.pastWindow() + area); room > s.regRoom {
		// Room for its frame past its window below every context's
		// StackEnd before any native caller calls it.
		s.regRoom = room
		s.rt.jitStackRoom()
	}
}

// jitStackRoom writes into the runtime (stackEnd), into every context, and into what they share
// (jitShared), the end of the VM's stack native code checks a call's room
// against (abi.Context's StackEnd): its length, less the most any register
// code takes past its window (jitState's regRoom). A native call of
// register code then checks the callee's window alone, a constant -- the
// register frame's size past its window is no constant of its function, but
// its compile's: its scratch slots, its loops' slots and its objects' homes
// (mir's frameSize).
func (r *Runtime) jitStackRoom() {
	s := r.jit
	if s == nil {
		return
	}
	r.stackEnd = max(0, len(r.stack)-int(s.regRoom))
	end := r.jitStackEnd()
	if len(r.stack) < r.stackMax {
		// Go asks for more of the stack a little before native code finds too
		// little: a callee's window can have more registers in optimized code
		// than in Go's frame, and calls between the two had left native code
		// each time.
		r.stackEnd = max(0, r.stackEnd-stackSlack)
	}
	s.ssaShared.stackEnd = end
	for _, c := range s.ssaCtxs {
		c.StackEnd = end
	}
	if s.rtCtx != nil {
		s.rtCtx.StackEnd = end
	}
}

// jitStackNear asks for more of the stack where native code left it with a frame
// that ends within stackSlack of the end native code checks. What a call of Go puts
// past its frame may have had no room there, and Go, which needs none of it, would
// make the call and ask for nothing: a loop in such a frame left native code at every
// turn.
func (r *Runtime) jitStackNear() {
	if top := r.stackTop + stackSlack; len(r.stack) < r.stackMax && uint64(top) > r.jitStackEnd() {
		r.growStack(top + int(r.jit.regRoom))
	}
}

// jitStackEnd is the contexts' StackEnd (jitStackRoom).
func (r *Runtime) jitStackEnd() uint64 {
	return uint64(max(0, len(r.stack)-int(r.jit.regRoom)))
}

// regLinkUpdate sets the link of the function whose key is key, if it has
// one, to call e's code, or none where e has none or is invalid.
func (s *jitState) regLinkUpdate(key jitKey, e *jitRegEntry) {
	l := s.regLinks[key]
	if l == nil {
		return
	}
	if e == nil || e.code == nil || e.invalid || e.life != nil && e.life.notNative {
		l.clearCode()
		return
	}
	l.regSet(s, e)
}

// regCallSites are the native calls jitRegFeedback's NativeCalls answers
// for register instruction w, a call, at the program's instruction pc: of
// the function its site's cache holds, where native callers may call it,
// and of those the code learned the call makes at its calls of Go and its
// exits (jitRegCallSeen), up to jitCallTargets of them. What the cache
// holds is learned too, so that a call of it Go makes, its code not
// compiled yet, is not taken for news.
func (f *jitRegFeedback) regCallSites(pc int, w bytecode.RInstr, argc int, method bool) []ssa.CallSite {
	q := f.callCtx()
	sites, _ := q.callSites(pc, w, argc, method)
	return sites
}

// jitRegTargets is regCallTargets' answer: up to jitCallTargets native
// calls, each with its function object and closure, by index, where the
// asker keeps it, plus generic when observed call feedback included a
// callee native callers cannot specialize (refused, non-callable, or past
// jitCallTargets). Three lists grown a call at a time, and the closure
// that grew them, had been a fifth of what a register build allocated.
type jitRegTargets struct {
	n       int
	generic bool
	sites   [jitCallTargets]ssa.CallSite
	objs    [jitCallTargets]Object
	cls     [jitCallTargets]*closure
}

// regCallTargets is regCallSites with each site's function object and
// closure, in t.
func (f *jitRegFeedback) regCallTargets(t *jitRegTargets, pc int, w bytecode.RInstr, argc int, method bool) {
	q := f.callCtx()
	q.callTargets(t, pc, w, argc, method)
}

// callTargets is regCallTargets' answer, of q's source (jitCallSrc): the
// live state's, or a snapshot's copy of it.
func (q *jitCallCtx) callTargets(t *jitRegTargets, pc int, w bytecode.RInstr, argc int, method bool) {
	src := q.src
	l := src.learned()
	rpc := int32(q.rpcOf(pc))
	src.foundTargets(int(rpc))
	newW := w.Op() == bytecode.RNewW
	calls := src.calls(int(w.C()))
	// The learning's native calls at the call, found by one pass over
	// the list, which each question of them below reads (at).
	var at jitLearnedAtCall
	at.of(l, rpc)
	// A site whose cache the interpreter has not filled, or not made yet
	// (jitCallUnfilled).
	cached := jitCallCached(w.Op())
	unfilled := cached && uint(w.C()) >= uint(len(calls))
	// Targets observed by the handlers (interpreter misses and jitIn's
	// Go fallbacks) in the template's shared call feedback vector.
	var fb jitCallFeedView
	if cached {
		fb = src.callFeed(int(w.C()))
	}
	if cached && uint(w.C()) < uint(len(calls)) {
		if e := &calls[w.C()]; q.callKind(e) {
			// By its object or its code (jitLearnsByCode). Where another
			// site of the function says by its code, the closure the cache
			// holds is learned anew, by its code, and the site's entry of
			// its code is let go of at the next prune (jitLearnedLive's
			// superseded), not raised in place: raised, Web Tooling's
			// postcss ran 0.29% more instructions, its checker and
			// cloneNode compiled once more each.
			byCode, same := jitLearnsByCode(q.cl, src.consts(), l, rpc, e.callee, e.cl)
			if l != nil && jitLearnedTemplateByCode(l.nativeCalls, e.cl) {
				same = -1
			}
			// By its code too where the handlers met two closures of it,
			// from this first asking on: learned by the object the cache
			// holds, to be raised by the feedback below, it was a target
			// twice over and the code kept the object, one run's closure.
			byCode = byCode || fb.byCode(e.cl)
			if !q.addTarget(t, pc, argc, method, e.callee, e.cl, e.rc, nil, 0, byCode, false) {
				t.generic = true
			}
			switch {
			case same >= 0 && (!l.nativeCalls[same].byCode || l.nativeCalls[same].closure() == nil) && t.n != 0:
				// Learned by its object: called by its code from now on,
				// written anew, never in place (jitLearnedByCode); or by
				// its code, of a closure that died: of this one now.
				l.calledByCodeIn(same, e.cl, src.reg(e.cl), e.callee)
			case same < 0 && t.n != 0 && l != nil && !at.has(func(x *jitInline) bool { return x.byCode && x.sameCode(e.cl) || x.obj.is(e.callee) }):
				x := jitLearnIn(rpc, e.cl, src.reg(e.cl), e.callee)
				x.byCode = byCode
				l.took()
				l.nativeCalls = append(l.nativeCalls, x)
			}
		} else if e.kind&regCallThrough != 0 && method && argc >= 1 && e.cl != nil && e.rc != nil && l != nil {
			// G.call(x, ...), which the interpreter makes entering G, its
			// cache G's (regCallThrough): G called natively through call
			// (regCallSite's via), as the call's exits would teach it
			// (jitRegViaSeen) -- what a site the interpreter had made the
			// call's own (callThrough) taught.
			n := t.n
			if !q.addTarget(t, pc, argc, method, e.callee, e.cl, e.rc, nil, 0, false, true) {
				t.generic = true
			}
			if t.n > n && !at.has(func(x *jitInline) bool { return x.via && x.obj.is(e.callee) }) {
				x := jitLearnIn(rpc, e.cl, src.reg(e.cl), e.callee)
				x.via = true
				l.took()
				l.nativeCalls = append(l.nativeCalls, x)
			}
		} else {
			unfilled = e.callee == 0
		}
	}
	if cached {
		// The handlers' targets: read so the next compile knows every
		// target the handlers saw, not only the last one left in the
		// monomorphic regCalls cache.
		if fb.n != 0 {
			for k := range int(fb.n) {
				fe := &fb.entries[k]
				rc := src.reg(fe.cl)
				if rc == nil {
					t.generic = true
					continue
				}
				if fe.via {
					if method && argc >= 1 && l != nil {
						n := t.n
						if !q.addTarget(t, pc, argc, method, fe.o, fe.cl, rc, nil, 0, false, true) {
							t.generic = true
						}
						if t.n > n && !at.has(func(x *jitInline) bool { return x.via && x.obj.is(fe.o) }) {
							x := jitLearnIn(rpc, fe.cl, rc, fe.o)
							x.via = true
							l.took()
							l.nativeCalls = append(l.nativeCalls, x)
						}
					} else {
						t.generic = true
					}
					continue
				}
				// By its object or its code (jitLearnsByCode), or by its
				// code where the handlers met two closures of it (jitCallFeed's
				// byCode).
				byCode, same := jitLearnsByCode(q.cl, src.consts(), l, rpc, fe.o, fe.cl)
				if same < 0 && fe.byCode && l != nil {
					for i := range l.nativeCalls {
						if x := &l.nativeCalls[i]; x.pc == rpc && x.pool == nil && !x.via && !x.forEach && x.sameCode(fe.cl) {
							same = i
							break
						}
					}
				}
				byCode = byCode || fe.byCode || same >= 0
				n := t.n
				if !q.addTarget(t, pc, argc, method, fe.o, fe.cl, rc, nil, 0, byCode, false) {
					t.generic = true
				}
				switch {
				case same >= 0 && (!l.nativeCalls[same].byCode || l.nativeCalls[same].closure() == nil) && t.n != 0:
					l.calledByCodeIn(same, fe.cl, rc, fe.o)
				case same < 0 && t.n > n && l != nil && !at.has(func(x *jitInline) bool {
					return x.byCode && x.sameCode(fe.cl) || fe.o != 0 && x.obj.is(fe.o)
				}):
					x := jitLearnIn(rpc, fe.cl, rc, fe.o)
					x.byCode = byCode
					l.took()
					l.nativeCalls = append(l.nativeCalls, x)
				}
			}
			if t.n != 0 {
				unfilled = false
			}
		}
	}
	if q.rc != nil && q.rc.Typed {
		q.mustLive().regTableTargets(t, pc, w, rpc, argc, method)
	}
	if unfilled && method && l != nil && argc >= 1 && !at.any() {
		// G.call(x, ...) the interpreter has not made yet, G the binding the
		// method's read read -- _super.call(this, ...) of a class compiled
		// to ES5 -- called natively through Function.prototype.call from
		// the first compile (regNowTarget).
		if g, cl, rc := src.now(int(rpc), w, true); cl != nil {
			if n := t.n; rc != nil {
				q.addTarget(t, pc, argc, method, g, cl, rc, nil, 0, false, true)
				if t.n > n {
					x := jitLearnIn(rpc, cl, rc, g)
					x.via = true
					l.took()
					l.nativeCalls = append(l.nativeCalls, x)
				}
			}
		}
	}
	if unfilled && !method && l != nil && !at.any() &&
		!slices.ContainsFunc(l.inlines, func(x jitInline) bool { return x.pc == rpc }) {
		// A plain call the interpreter has not made yet, of the function
		// the binding read before it holds now -- a global's, a captured
		// one's -- called natively, or inlined, from the first compile: the
		// call checks its function (regNowTarget). Learned only at calls of
		// Go, a function compiled while its first loop ran made each call
		// of its later loops by Go, and was compiled again for each --
		// RegExp's runBlock0, whose loops each call Exec.
		if o, cl, rc := src.now(int(rpc), w, false); cl != nil {
			if n := t.n; rc != nil {
				q.addTarget(t, pc, argc, method, o, cl, rc, nil, 0, false, false)
				if t.n > n {
					l.took()
					l.nativeCalls = append(l.nativeCalls, jitLearnIn(rpc, cl, rc, o))
				}
			}
		}
	}
	if method && l != nil && q.rc != nil {
		// The other functions the call's method read has met, of the other
		// shapes its cache saw, each called natively from the first compile
		// and learned so (jitRegSeenCallees): left to the site's cache's
		// one, the code knew one function of a call of several, learned the
		// others an exit at a time and waited a budget for each compile --
		// V8's Richards' TaskControlBlock.run, compiled for its native
		// callers knowing one of its four tasks' run, left native code at
		// most of its first run's calls.
		for _, c := range src.seenCallees(int(rpc), w) {
			rc := src.reg(c.cl)
			if rc == nil {
				continue
			}
			n := t.n
			q.addTarget(t, pc, argc, method, c.o, c.cl, rc, nil, 0, false, false)
			if t.n > n && !at.has(func(x *jitInline) bool { return x.obj.is(c.o) }) {
				l.took()
				l.nativeCalls = append(l.nativeCalls, jitLearnIn(rpc, c.cl, rc, c.o))
			}
		}
	}
	if newW && l != nil && !at.has(func(x *jitInline) bool { return x.pool != nil }) {
		// A construction no call of Go has taught the code yet, of the
		// function the binding read before it holds now
		// (jitRegSeedConstruct): its objects from a pool, from the first
		// compile, the construction checking its function -- and in a
		// callee inlined, whose own code may never be compiled. Learned
		// only at calls of Go, a callee inlined from the first made each of
		// its constructions by Go until one left the code that inlined it.
		q.src.seed(int(rpc), w, argc)
	}
	if l != nil {
		at.sync()
		for k := 0; k < at.n; k++ {
			// Not one of no object: a closure the code made and called,
			// inlined where it is not made (madeInline), whose inlining
			// left native code too often (jitInlineLeft) -- made and
			// called from then on, its call's shape no longer given
			// (CallShape's notInline). Asked for a native call of a nil
			// object, the compile had panicked.
			x := at.entry(k)
			if (x.pool != nil) != newW || x.forEach || x.super {
				continue
			}
			// Each read once: one learned by its code, or that has died
			// since it was learned, is of its template (target), its object
			// none; one that cannot be is passed over, as one never learned.
			cl, o, byCode := x.target()
			parent := x.parentClass()
			if cl != nil && (o != 0 || byCode) && (parent != 0 || !x.parent.set()) {
				q.addTarget(t, pc, argc, method, o, cl, src.reg(cl), x.pool, parent, byCode && !x.via, x.via)
			}
		}
	}
}

// jitLearnedAtCall is the entries of a learning's native calls at the call of
// one register pc, by their index in the list, in its order: found by one
// pass over the list, and kept up with its appends (sync), where each
// question of them had passed over the whole list -- a call's targets, of
// a function that learned some forty native calls, passed over them five
// times, each entry copied. The first few are held in place, so that it
// stays on its asker's stack.
type jitLearnedAtCall struct {
	l       *jitEntry
	rpc     int32
	scanned int
	n       int
	first   [8]int32
	more    []int32
}

// of makes a the entries of l's native calls at register pc rpc; l may be
// nil, of none.
func (a *jitLearnedAtCall) of(l *jitEntry, rpc int32) {
	a.l, a.rpc = l, rpc
	a.sync()
}

// sync takes in the entries appended to the list since a last looked.
func (a *jitLearnedAtCall) sync() {
	if a.l == nil {
		return
	}
	list := a.l.nativeCalls
	for i := a.scanned; i < len(list); i++ {
		if list[i].pc != a.rpc {
			continue
		}
		if a.n < len(a.first) {
			a.first[a.n] = int32(i)
		} else {
			a.more = append(a.more, int32(i))
		}
		a.n++
	}
	a.scanned = len(list)
}

// entry is the k-th entry at the call.
func (a *jitLearnedAtCall) entry(k int) *jitInline {
	if k < len(a.first) {
		return &a.l.nativeCalls[a.first[k]]
	}
	return &a.l.nativeCalls[a.more[k-len(a.first)]]
}

// any reports whether the list has an entry at the call.
func (a *jitLearnedAtCall) any() bool {
	a.sync()
	return a.n != 0
}

// has reports whether the list has an entry at the call that f holds of.
func (a *jitLearnedAtCall) has(f func(x *jitInline) bool) bool {
	a.sync()
	for k := 0; k < a.n; k++ {
		if f(a.entry(k)) {
			return true
		}
	}
	return false
}

// regAddTarget adds to t the native call of o, cl's, running rc, at the
// program's instruction pc (regCallSite), unless t has it (addTarget).
func (f *jitRegFeedback) regAddTarget(t *jitRegTargets, pc, argc int, method bool, o Object, cl *closure, rc *regCode, pool *abi.ObjectPool, parent Object, byCode, via bool) {
	q := f.callCtx()
	q.addTarget(t, pc, argc, method, o, cl, rc, pool, parent, byCode, via)
}

// addTarget is regAddTarget's, of q's source: unless t has it -- the same
// object called by its object, or the same function's code called by its
// code, or one called through Function.prototype.call where the other is
// not (via). A call by code takes the place of one of an object of the
// same function. It reports whether the target is represented in t.
func (q *jitCallCtx) addTarget(t *jitRegTargets, pc, argc int, method bool, o Object, cl *closure, rc *regCode, pool *abi.ObjectPool, parent Object, byCode, via bool) bool {
	for i := 0; i < t.n; i++ {
		s := &t.sites[i]
		if (s.Via != 0) != via {
			return false
		}
		if s.ByCode != 0 && jitRegSameCode(*s, cl) || s.Callee == uintptr(o) && !byCode {
			return true
		}
		if byCode && jitRegSameClosureCode(t.cls[i], cl) {
			// The same function's -- the same object, which the site's
			// cache holds, among them -- checked by its code from here.
			copy(t.sites[i:t.n], t.sites[i+1:t.n])
			copy(t.objs[i:t.n], t.objs[i+1:t.n])
			copy(t.cls[i:t.n], t.cls[i+1:t.n])
			t.n--
			t.sites[t.n], t.objs[t.n], t.cls[t.n] = ssa.CallSite{}, 0, nil
			break
		}
	}
	if t.n < jitCallTargets {
		if site, ok := q.callSite(pc, o, cl, rc, argc, method, pool, parent, byCode, via); ok {
			t.sites[t.n], t.objs[t.n], t.cls[t.n] = site, o, cl
			t.n++
			return true
		}
	}
	return false
}

// jitRegSeenCallees are the functions the method call w at register pc rpc
// of cl's register code rc has called as its method read's cache saw them:
// the read is the get_method_w that put the method in the call's window's
// first register, the last instruction before the call to write it (its
// A), and of each shape its cache met -- its entry, those it keeps for
// other shapes (propCache.poly) and those it had before (seen) -- the
// method a prototype holds now, each a function native callers may call.
// A call whose method another instruction wrote after the last
// get_method_w of its register -- an element's read, o.table[k](o) --
// has none: that read's methods are another call's, an earlier one whose
// window began at the same register, and taken for this call they had
// Gameboy's o.LINECONTROL[line](o) call o.checkIRQMatching, read for the
// call before it, natively, and inline it behind a check its callee
// never passes. A call checks its callee, so one that turns out wrong
// costs an exit.
func (r *Runtime) jitRegSeenCallees(cl *closure, rc *bytecode.RegCode, rpc int, w bytecode.RInstr) []jitCallee {
	return r.jitRegSeenCalleesInto(cl, rc, rpc, w, nil)
}

// jitRegSeenCalleesInto is jitRegSeenCallees appended to dst, empty, whose
// array it may reuse, as the compile scratch's (jitCallLive's
// seenCallees); nil where the call has none.
func (r *Runtime) jitRegSeenCalleesInto(cl *closure, rc *bytecode.RegCode, rpc int, w bytecode.RInstr, dst []jitCallee) []jitCallee {
	if w.Op() != bytecode.RCallMW && w.Op() != bytecode.RCallMWT || rpc <= 0 || rpc > len(rc.Code) {
		return nil
	}
	fa := int(w.A())
	read := -1
	for q := rpc - 1; q >= 0 && q >= rpc-1-jitRegSeenReach; q-- {
		if x := rc.Code[q]; int(x.A()) == fa {
			if x.Op() == bytecode.RGetMethodW {
				read = q
			}
			break
		}
	}
	if read < 0 {
		return nil
	}
	return r.jitRegSeenCalleesAtInto(cl, rc, read, dst)
}

// jitRegSeenCalleesAt is jitRegSeenCallees' of read, the get_method_w
// that put the call's method in its window.
func (r *Runtime) jitRegSeenCalleesAt(cl *closure, rc *bytecode.RegCode, read int) []jitCallee {
	return r.jitRegSeenCalleesAtInto(cl, rc, read, nil)
}

// jitRegSeenCalleesAtInto is jitRegSeenCalleesAt appended to out
// (jitRegSeenCalleesInto): of the read's cache, its entry, those it keeps
// for other shapes and those it had before, each function once.
func (r *Runtime) jitRegSeenCalleesAtInto(cl *closure, rc *bytecode.RegCode, read int, out []jitCallee) []jitCallee {
	site := int(rc.Code[read].C())
	if site >= len(cl.ic) || site >= len(rc.SiteName) || int(rc.SiteName[site]) >= len(cl.names) {
		return nil
	}
	key := cl.names[rc.SiteName[site]]
	c := &cl.ic[site]
	out = r.jitRegTakeSeenCallee(cl, key, c, out)
	if p := c.poly; p != nil {
		for i := range p.entries[:p.n] {
			out = r.jitRegTakeSeenCallee(cl, key, &p.entries[i], out)
		}
	}
	if seen := c.seenOf(); seen != nil {
		for i := range seen.entries[:seen.n] {
			out = r.jitRegTakeSeenCallee(cl, key, &seen.entries[i], out)
		}
	}
	return out
}

// jitRegTakeSeenCallee is out with the method c, an entry of the cache of
// cl's read of key, found -- the plain data property a prototype holds
// now, a function native callers may call (jitCallableClosure) --
// appended where out has it not; out as it was otherwise.
func (r *Runtime) jitRegTakeSeenCallee(cl *closure, key Atom, c *propCache, out []jitCallee) []jitCallee {
	h := c.p1
	if c.p2 != 0 {
		h = c.p2
	}
	if c.shape == nil || c.shape == noShape || c.shape == dictShape || c.getter || h == 0 || h == absentHolder {
		return out
	}
	sh := r.objShape(h)
	if sh == nil || c.idx < 0 || int(c.idx) >= int(r.objValn(h)) || int(c.idx) >= len(sh.keys) {
		return out
	}
	pk := sh.keys[c.idx]
	val := r.objValAt(h, int(c.idx))
	if pk.key != key || pk.flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 || !val.IsObject() {
		return out
	}
	mo, mc := r.jitCallableClosure(cl, val.Object())
	if mc == nil {
		return out
	}
	for i := range out {
		if out[i].o == mo {
			return out
		}
	}
	return append(out, jitCallee{mo, mc})
}

// jitRegSeenReach is how far before a method call jitRegSeenCallees looks
// for the read of its method: past the instructions that put the call's
// arguments in its window.
const jitRegSeenReach = 32

// jitRegSameClosureCode reports whether closures a and b run the same
// function in the same environment and realm.
func jitRegSameClosureCode(a, b *closure) bool {
	return a.fn == b.fn && a.env == b.env && a.realm == b.realm
}

// jitLearnsByCode is how a call at register pc rpc, whose function's
// learning is l, learns cl, function object o: by its code (byCode,
// ssa.CallSite's ByCode), any closure of it called so, from the second
// closure of a code the site meets (jitRegSameTemplate), as V8's call
// feedback goes from the closure to its feedback cell once a site meets a
// second closure of it; or from the first where another site of the
// function learned the code so (jitLearnedTemplateByCode), or where the
// calling function, caller, makes the closure itself and more than one of
// it has been made (jitMadeAnew): the site has met the others, though the
// interpreter's call handler, which hits by the code, said nothing of
// them. same is the site's entry of that code, by its object or by its
// code, which the call raises to by its code (jitLearnedByCode), -1 for
// none. It is the one rule of every place a call's closure is learned, whoever makes the closure:
// the call's caches and the handlers' feedback a compile reads
// (callTargets, jitCallFeed's addTarget), a call of Go (jitRegCallSeenOf),
// an exit or a deoptimization at the call. A closure the caller makes and
// calls where it is made is called as that closure, with no check, however
// the site learned it (ssa's calledClosures). Learned by its object at each
// closure met, a function made at each run of its caller had been a target
// more each run, the code compiled again for each until the site held its
// four, dead ones, and missed at every call. Not a construction's, its
// objects from a pool (jitInline's pool), nor a call through call's (via)
// or a loop's (forEach), which jitRegSameTemplate passes over.
func jitLearnsByCode(caller *closure, consts []Value, l *jitEntry, rpc int32, o Object, cl *closure) (byCode bool, same int) {
	if l == nil || l.jitLearned == nil {
		return false, -1
	}
	same = jitRegSameTemplate(l.nativeCalls, rpc, o, cl)
	return same >= 0 || jitMadeAnew(caller, consts, cl) || jitLearnedTemplateByCode(l.nativeCalls, cl), same
}

// jitMadeAnew reports whether cl is a closure of one of the templates among
// consts, the constants of caller, of its realm -- one caller's code makes
// (closure_w) -- and one of several made of it: another at each of caller's
// runs, or at each turn of a loop of it. V8's feedback cell says as much of
// a function's closures (one closure, or many). One made once and kept (a
// closure made where a binding is still empty) is not.
func jitMadeAnew(caller *closure, consts []Value, cl *closure) bool {
	if caller == nil || cl == nil || cl.closureCode == nil || cl.made.Load() < 2 || cl.realm != caller.realm {
		return false
	}
	k := int(cl.constAt)
	if k >= len(consts) {
		return false
	}
	id := consts[k].templateID()
	return id != 0 && id == cl.recordID
}

// jitConstsOf is cl's constants as they are now, nil for no closure: of the
// runtime's goroutine alone, which makes them (makeTables).
func jitConstsOf(cl *closure) []Value {
	if cl == nil || cl.closureCode == nil {
		return nil
	}
	return cl.consts
}

// jitRegSameTemplate is the index in list, a function's learned native
// calls, of a call at register pc rpc of another closure of cl's
// function, of the same code, environment and realm
// (jitRegSameClosureCode), or -1 where it learned none: a function made
// anew -- a callback its maker makes at each call, a kept program's run,
// or an eval of the same code, making its functions again -- which the
// call learns by its code from then on, as V8's call feedback goes from
// the closure to its feedback cell once a site meets a second closure of
// it -- or of any closure of it, the one it learned among them, where it
// learned it by its code. Learned by their objects, each run's closures
// had been a target more, and the code compiled for them had kept each
// run's closures, and what they captured, for as long as it lived. Not a
// construction's (pool), a super()'s of a class with no constructor of its own
// (parent), a call through Function.prototype.call's (via) or a loop's
// (forEach), whose objects their code reads.
func jitRegSameTemplate(list []jitInline, rpc int32, o Object, cl *closure) int {
	if cl == nil {
		return -1
	}
	for i := range list {
		x := &list[i]
		if x.pc != rpc || x.pool != nil || x.via || x.forEach || x.parent.set() {
			continue
		}
		if (x.byCode || !x.obj.is(o)) && x.sameCode(cl) {
			return i
		}
	}
	return -1
}

// jitCodeWord is what native code knows fn by, a function it calls or
// inlines by its code (ssa.CallSite's ByCode): the address of its register
// code, which the first call of it anywhere builds, one for every runtime
// for as long as fn lives (firstReg). It is the word a template of fn holds
// once it has its code in this runtime (closureCode's reg, which regOf,
// regBindPlan and asmTwin set to it, its tables made before), nil until
// then: that native code compares it with the template's is the one rule
// that a closure it enters by its code, or whose body it runs inlined, has
// register code, its names, its constants and its caches, however its
// function came to be known -- by a closure of another run of the same
// program, among them, whose template has its own.
func jitCodeWord(fn *bytecode.Function) uintptr {
	return uintptr(atomic.LoadPointer(&fn.VMCode))
}

// jitCodeWanting reports whether o is a function e's code knows by its code
// (jitCodeWord), its own or one it holds for that (jitFeedback's fns), whose
// template has no register code yet: a closure of another run of the
// program, or of another evaluation of its text, none of whose template's
// has been called in the runtime. Native code that would have called it, or
// run its body inlined, leaves the call to Go for that alone. Asked before
// Go makes the call, which gives the template its code: the exit, or the
// call of Go, comes once a template, whatever the caller's code is, and says
// nothing of that code -- neither that the call met what it was not compiled
// for, nor that it does not pay, nor that the callee is not one to inline:
// counted, sixteen such calls, the handlers sixteen runs of a program left,
// would have the function that makes them inline the callee no more.
//
// Asked of the code, not of what its function learned (nativeCalls): an
// inlined callee's learning is let go of while the code that inlined it
// lives.
func (r *Runtime) jitCodeWanting(e *jitRegEntry, o Object) bool {
	if o == 0 {
		return false
	}
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound || fd.closure.reg != nil || e == nil || e.keep == nil {
		return false
	}
	fn := fd.closure.fn
	return slices.Contains(e.keep.fns, fn) || e.key.Pointer == weak.Make(fn)
}

// jitCodeWantingAt is jitCodeWanting of the call at register pc rpc of c,
// its frame's window at wb, before it is made: the callee in the window's
// first register, the function a forward calls in its second's.
func (r *Runtime) jitCodeWantingAt(e *jitRegEntry, c *regCode, wb, rpc int) bool {
	if rpc < 0 || rpc >= len(c.rc.Code) {
		return false
	}
	w := regAt(c.code, rpc)
	at := wb + int(w.A())
	switch jitRegCallOp(w.Op()) {
	case bytecode.RCallW, bytecode.RCallMW:
	case bytecode.RApplyArgs:
		at = wb + int(w.B())
	default:
		return false
	}
	return at < len(r.stack) && r.stack[at].IsObject() && r.jitCodeWanting(e, r.stack[at].Object())
}

// jitTakePaused reports whether the exit just gone on from was a pause for
// a template's register code (jitState's codePaused), which it takes.
func (s *jitState) jitTakePaused() bool {
	p := s.codePaused
	s.codePaused = false
	return p
}

// jitPauseLevel has the native call Go finishes in frame f, e's code's,
// which jitRegUnwound counted as it left, counted as paused where the exit
// was a pause for a template's register code (jitTakePaused): on in its
// code as the call it was, as after a poll.
func (r *Runtime) jitPauseLevel(f *frame, e *jitRegEntry) {
	s := r.jit
	if !s.jitTakePaused() {
		return
	}
	if e.life != nil && e.life.nativeOut != 0 {
		e.life.nativeOut--
	}
	s.regPaused, s.regGoOnRun = f, 1
}

// jitRegSameCode reports whether site, checked by its function's code,
// calls cl's.
func jitRegSameCode(site ssa.CallSite, cl *closure) bool {
	return site.ByCode == jitCodeWord(cl.fn) && site.Env == uintptr(cl.env) && site.Realm == uintptr(unsafe.Pointer(cl.realm))
}

// jitRegCallKind reports whether e, a call site's cache, holds a callee the
// call path enters as a frame of its own where it does (regCallEnter,
// regCallThis, regCallObjThis): a leaf's too, which its calls of the
// interpreter answer without one.
func jitRegCallKind(e *regCallCache) bool {
	var c *regCode
	if e.cl != nil {
		c = e.cl.reg
	}
	return jitRegCallKindIn(e, c)
}

// callKind is jitRegCallKind, of q's source.
func (q *jitCallCtx) callKind(e *regCallCache) bool {
	var c *regCode
	if e.kind&regCallCross != 0 && e.cl != nil {
		c = q.src.reg(e.cl)
	}
	return jitRegCallKindIn(e, c)
}

// jitRegCallKindIn is jitRegCallKind where c is the register code of e's
// closure, which only an e marked regCallCross is asked of.
func jitRegCallKindIn(e *regCallCache, c *regCode) bool {
	if e.kind&regCallCross != 0 && !jitTypedCross(e, c) {
		// Ordinary code a typed site holds, which Go enters in a code
		// entry of its own (regCallCross).
		return false
	}
	switch e.kind &^ regCallMarks {
	case regCallEnter, regCallThis, regCallObjThis:
		return e.callee != 0 && e.cl != nil
	}
	return false
}

// jitRegCallKnown reports whether l, what a function's register code
// learned, knows that its call at register pc rpc calls o.
func jitRegCallKnown(l *jitEntry, rpc int32, o Object) bool {
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if x.pc == rpc && x.obj.is(o) {
			return true
		}
	}
	return false
}

// jitRegCallSeen learns, after Go made the call at register pc rpc of c --
// a call of Go native code made (jitRegGoCall), or one a host exit left to
// it -- the function its site's cache holds now: one native callers may
// call that the call was not known to make is the next compile's to call
// natively (regCallSites), the code to be compiled again for it
// (jitRegReopt); up to jitCallTargets functions a call. It reports whether
// it learned one.
func (r *Runtime) jitRegCallSeen(f *frame, c *regCode, e *jitRegEntry, rpc int, callee Value) bool {
	if rpc < len(c.rc.Code) && regAt(c.code, rpc).Op() == bytecode.RNewW && r.jitRegNewKnown(e, rpc, callee) {
		return false
	}
	return r.jitRegCallSeenOf(f, c, e, rpc, callee, false)
}

// jitRegSharedArrow is callee, the function a call of argc arguments
// calls, and its closure, where it is an arrow that shares a derived
// constructor's this binding (funcExtra's lexThisRef), which native
// callers may call: no site's cache holds one -- what it gives as this is
// the binding's, not a value the cache keeps (regCallKind) -- and the call
// path runs it by callDirect, which counts no budget of its. A native call
// gives it the binding's value, checked bound at each call (mir's
// arrowBound), so the call learns it from the function it calls, whatever
// function the site's cache still holds; nil for any other. One that reads
// this before the binding is bound is Go's to call, which throws
// (jitRegTargetFree). A closure not called yet is given its register code
// here, as its call would give it.
func (r *Runtime) jitRegSharedArrow(callee Value, argc int) (Object, *closure) {
	if !callee.IsObject() {
		return 0, nil
	}
	o := callee.Object()
	fd := r.objFn(o)
	if fd == nil || !fd.arrow || fd.closure == nil || fd.extra == nil || fd.extra.lexThisRef == nil {
		return 0, nil
	}
	cl := fd.closure
	if cl.reg == nil && r.regOf(cl) == nil || !r.jitRegCallable(o, cl, cl.reg, argc) {
		return 0, nil
	}
	return o, cl
}

// jitRegArrowSeen learns called, the function the call at register pc rpc of
// c calls, which e's code left to Go at a host exit and Go is about to
// make, where it is an arrow no site's cache holds (jitRegSharedArrow), and
// reports whether it is one; repeats is jitRegCallRepeats' of it, asked
// before it is learned. Nothing is where unlearned (jitTestConfig's
// callUnlearned). Learned after the call from the cache, as any other
// function is (jitRegCallSeen), the exit took the last function the cache
// could hold for the one called and, knowing that one, taught nothing: the
// code left at each such call, and was judged to leave too often.
func (r *Runtime) jitRegArrowSeen(f *frame, c *regCode, e *jitRegEntry, rpc int, called Object, unlearned bool) (arrow, repeats bool) {
	if called == 0 || unlearned {
		return false, false
	}
	callee := Obj(called)
	if o, _ := r.jitRegSharedArrow(callee, int(regAt(c.code, rpc).X())); o == 0 {
		return false, false
	}
	repeats = r.jitRegCallRepeats(f, c, e, rpc, callee)
	r.jitRegCallSeen(f, c, e, rpc, callee)
	return true, repeats
}

// jitRegCallKnownTarget answers a call Go made of callee at register pc
// rpc of caller's code, whose learning is l, where the call has learned
// it already -- the same function object, or one of the closure code it
// learned by its code (jitInline's byCode) -- as jitRegCallSeenOf's search
// of what the call learned answers it (jitRegKnownCallee, its link), with
// no look at the site's cache: a call of a function with code is never
// settled (jitRegCallSettle), so Go asks at each call of it it makes --
// of a callee whose code its native callers no longer call, which Go runs
// in the interpreter at each, or one with no code yet -- and the call
// learns a function once, its later calls the answer alone. Whether native
// code may call the function is the answer's own to ask
// (jitRegNativeCalleeN). Read again at each, the site's cache and the
// callable checks had been 7% of relational_objects's calls of a closure
// made anew at each call of its maker. It reports whether it answered.
func (r *Runtime) jitRegCallKnownTarget(l *jitEntry, caller *closure, rpc int, callee Value) bool {
	if !callee.IsObject() {
		return false
	}
	o := callee.Object()
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound || fd.native != nil {
		return false
	}
	cl := fd.closure
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if int(x.pc) != rpc || x.pool != nil || x.via {
			continue
		}
		// By its code, or by its object -- whose closure, the object
		// alive, is alive too: its address alone -- the latter asking the
		// collector at a call of a function the call learned alone.
		if x.byCode && x.sameCode(cl) || x.cl.at == uintptr(unsafe.Pointer(cl)) && x.obj.is(o) {
			r.jitRegKnownCallee(o, cl, caller, rpc)
			r.jitState().regLinkIfCached(cl)
			return true
		}
	}
	return false
}

// jitRegNoTarget reports whether callee, which Go has called at a site whose
// cache holds another function, is an object no native caller ever calls: a
// built-in, a bound function, or one of jitRegNeverNative's. Such a call
// teaches the site no function to call: asked of the cache's, one the site
// called before, each had counted as a call of that one, toward a compile
// its own calls did not ask for, and searched what the site learned. Any
// other function's call wrote the cache (regCallSlow), and where a run of
// the site inside that call wrote it again, the function called there is
// learned from it.
func (r *Runtime) jitRegNoTarget(callee Value) bool {
	if !callee.IsObject() {
		return false
	}
	fd := r.objFn(callee.Object())
	return fd == nil || fd.native != nil || fd.bound || r.jitRegNeverNative(fd)
}

// jitRegNeverNative reports whether the function of data fd, nil for a
// callable object of none, which Go has called, is one native callers never
// call (jitRegTargetFree) whatever they are compiled for, and neither a
// built-in nor a bound function: a proxy, another realm's function, a
// generator or an async function, one with a direct eval or made inside a
// with, one refused. Not an arrow whose shared this is not bound yet, which
// they call once it is, nor a class's constructor, whose call throws.
func (r *Runtime) jitRegNeverNative(fd *funcData) bool {
	if fd == nil {
		return true
	}
	cl := fd.closure
	if cl == nil || fd.bound || cl.reg == nil || isClassConstructorKind(cl.fn.Kind) ||
		fd.extra != nil && fd.extra.lexThisRef != nil && !fd.extra.lexThisRef.init {
		return false
	}
	return !r.jitRegTargetFree(fd, cl, cl.reg)
}

// jitRegCallSeenOf is jitRegCallSeen, where applied says the call, an
// apply_args, was through the realm's apply, as its call of Go checked
// (jitRegForwardMade): its window's registers native code may not have
// written.
func (r *Runtime) jitRegCallSeenOf(f *frame, c *regCode, e *jitRegEntry, rpc int, callee Value, applied bool) bool {
	if rpc >= len(c.rc.Code) {
		return false
	}
	l := r.jitRegLearnedFor(f, e)
	// Made: a call no longer seldom made (InlineExit).
	l.regCallMade(len(c.rc.Code), rpc)
	if e.invalid {
		return false
	}
	w := regAt(c.code, rpc)
	switch w.Op() {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RIterNext, bytecode.RIterStep, bytecode.RForOfStart, bytecode.RIterClose:
		if r.jitRegCallKnownTarget(l, f.cl, rpc, callee) {
			return false
		}
	}
	var o, parent Object
	var cl *closure
	switch w.Op() {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT:
		calls := r.regCallsRestored(f.cl, int(w.C()))
		if uint(w.C()) >= uint(len(calls)) {
			return false
		}
		if o, cl = r.jitRegSharedArrow(callee, int(w.X())); o != 0 {
			// Not the cache's, which holds the last function it could.
			break
		}
		ce := &calls[w.C()]
		if callee.IsObject() && ce.callee != callee.Object() && r.jitRegNoTarget(callee) {
			return false
		}
		if !jitRegCallKind(ce) || ce.rc != ce.cl.reg || !r.jitRegCallable(ce.callee, ce.cl, ce.rc, int(w.X())) {
			return false
		}
		o, cl = ce.callee, ce.cl
	case bytecode.RIterNext, bytecode.RIterStep, bytecode.RForOfStart, bytecode.RIterClose:
		// A loop's step's call of its iterator's next (regStepSites), a
		// for...of's start's or a cursor's close's of its method
		// (protocolSites), of no argument, which no cache holds: callee.
		if !callee.IsObject() {
			return false
		}
		o = callee.Object()
		if fd := r.objFn(o); fd != nil && fd.closure != nil && fd.native == nil && fd.closure.reg != nil && r.jitRegCallable(o, fd.closure, fd.closure.reg, 0) {
			cl = fd.closure
		} else if o, cl = r.jitRegSharedArrow(callee, 0); o == 0 {
			return false
		}
	case bytecode.RApplyArgs, bytecode.RCallSpread:
		// The function f.apply(x, arguments) or f(...a) called, which no
		// cache holds: callee, if apply was the realm's -- learned once the
		// forwards settle (jitRegForwardSeen).
		if !callee.IsObject() || w.Op() == bytecode.RCallSpread && w.C() != 0 {
			return false
		}
		if w.Op() == bytecode.RCallSpread && r.nodeQuirks {
			// f.arguments of the function would find neither its count nor
			// its arguments: the array may be written before it is read.
			// Go's call keeps them (callSite).
			if fd := r.objFn(callee.Object()); fd != nil && fd.closure != nil && legacyKept(true, fd.closure.fn, fd.closure.reg) {
				return false
			}
		}
		if w.Op() == bytecode.RApplyArgs && (r.applyFn == 0 || !applied && (!r.stack[jitRegWindowOf(f, c)+int(w.B())+1].IsObject() ||
			r.stack[jitRegWindowOf(f, c)+int(w.B())+1].Object() != r.applyFn)) {
			return false
		}
		o = callee.Object()
		if fd := r.objFn(o); fd != nil && fd.closure != nil && r.jitRegCallable(o, fd.closure, fd.closure.reg, 0) {
			cl = fd.closure
		}
		if learned, done := r.jitRegForwardSeen(f, c, e, rpc, o, cl); done || cl == nil {
			return learned
		}
	case bytecode.RNewW:
		// A construction's function, which no cache of the call's holds:
		// the one it constructed with, callee.
		if !callee.IsObject() {
			return false
		}
		o = callee.Object()
		if o == r.proto.arrayCtor {
			// new Array() or new Array(n): made from a pool (jitRegAllocSeen).
			return r.jitRegAllocSeen(f, c, e, rpc, w, o)
		}
		// The pool the code takes its objects from, run out or made for
		// another prototype, filled again (jitRefillPoolsOf).
		r.jitRefillPoolsOf(r.jitRegLearnedFor(f, e), rpc, o)
		var ok bool
		if cl, parent, ok = r.jitRegConstructTarget(o, int(w.X())); !ok {
			return false
		}
		if learned, done := r.jitRegNewOfCode(f, e, l, rpc, w.C(), o, parent, cl); done {
			return learned
		}
	default:
		return false
	}
	if w.Op() == bytecode.RNewW {
		// A second class of one code with no constructor of its own: Go's
		// from here on.
		for i := range l.nativeCalls {
			if x := &l.nativeCalls[i]; int(x.pc) == rpc && x.pool != nil && !x.obj.is(o) {
				if p := x.object(); p != 0 && r.jitSameFunction(o, p) && jitRegGenericNew(l, rpc) {
					r.jitRegReopt(f.cl, e)
					return true
				}
			}
		}
	}
	n := 0
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		// Not a loop's entry (forEach), whose callee is the built-in and
		// whose closure is its callback's (cb): a call of the loop left to
		// Go once its callback was not inlined had panicked here.
		if int(x.pc) == rpc && x.pool == nil && !x.obj.is(o) && x.sameCode(cl) {
			// Another object of a function the call has called, a closure
			// its maker makes anew: called by its code from here
			// (ssa.CallSite's ByCode).
			if x.byCode {
				// Known by its code -- or past the functions the code calls
				// natively, which a generic call calls through its link,
				// found by its hint (regHint), given it here as for one
				// known by its object (below). Without it, a callback made
				// anew at each call of its maker, the fifth a call made --
				// AWFY's Havlak's Vector.forEach's of stepD's arrow -- was
				// made by Go at every call. Of a closure that died, of this
				// one from now on, which a compile asks.
				if x.closure() == nil {
					l.calledByCode(i, cl, o)
				}
				r.jitRegKnownCallee(o, cl, f.cl, rpc)
				if w.Op() != bytecode.RNewW {
					r.jitState().regLinkIfCached(cl)
				}
				return false
			}
			// Written anew, never in place: a snapshot's copy of the list
			// is read by a worker (TestJITLearnedListsPersist). Every
			// other call of the code that learned a closure of the same
			// code by its object too (jitLearnedByCodeAll).
			l.calledByCode(i, cl, o)
			l.took()
			l.nativeCalls = jitLearnedByCodeAll(l.nativeCalls, cl, o)
			r.jitRegReopt(f.cl, e)
			return true
		}
	}
	for i := range l.nativeCalls {
		if x := &l.nativeCalls[i]; int(x.pc) == rpc {
			if x.obj.is(o) {
				// Known: a call of it Go made for want of its code, which
				// native callers call once it has some -- or one known
				// past the functions the code calls natively, which
				// regCallTargets fills with the site's cache's first: a
				// generic call calls it through its link, which it finds
				// by its hint (regHint), given it here as below.
				r.jitRegKnownCallee(o, cl, f.cl, rpc)
				if w.Op() != bytecode.RNewW {
					r.jitState().regLinkIfCached(cl)
				}
				return false
			}
			if x.learned() {
				// One that died is none of the call's targets, but one of
				// its code's (jitInline's retirable).
				n++
			}
		}
	}
	if n >= jitCallTargets {
		if w.Op() == bytecode.RNewW && jitRegGenericNew(l, rpc) {
			// A construction past the functions it constructs natively
			// -- classes a loop makes anew at each turn, each with a
			// prototype of its own, no pool's -- is Go's from native code
			// from now on, whatever it constructs with (jitRegFeedback's
			// nativeCalls), as V8's code constructs through its generic
			// Construct builtin. Each other one had left native code, the
			// exit teaching nothing.
			r.jitRegReopt(f.cl, e)
			return true
		}
		if w.Op() != bytecode.RNewW {
			// Past the functions it calls natively, one a generic call
			// calls through its link (ssa.CallSite's Generic), which it
			// finds by its hint (regHint): given one, and code native
			// callers may call (jitRegKnownCallee). Go had made every call
			// of one no site was compiled for.
			r.jitRegKnownCallee(o, cl, f.cl, rpc)
			r.jitState().regLinkIfCached(cl)
		}
		return false
	}
	// The first closure of its code the site learns (a second was raised
	// above): by its object, or by its code where the rule says so
	// (jitLearnsByCode). A construction's by its object (its pool's).
	x := jitLearn(int32(rpc), cl, o)
	x.parent = jitWeakObjOf(parent)
	if w.Op() != bytecode.RNewW {
		x.byCode, _ = jitLearnsByCode(f.cl, jitConstsOf(f.cl), l, int32(rpc), o, cl)
	}
	if n == 0 && w.Op() != bytecode.RNewW {
		// A call that has learned no function yet: settling, the functions
		// it meets in its first jitCallsToInline calls of Go are decided
		// together, the code compiled again once for them, not once for
		// each. A construction is learned at its first, its objects made
		// from a pool from then on (jitRegCallTarget): settled, a factory's
		// two constructions a run had stayed Go's for the runs settling
		// took.
		met, settled := r.jitRegCallSettling(l, c, rpc, x)
		if !settled {
			return false
		}
		learned := r.jitRegCallTarget(l, w, x)
		for _, m := range met {
			if jitCountAt(l.nativeCalls, rpc) >= jitCallTargets {
				break
			}
			mcl := m.closure()
			if mcl == nil || m.dead() {
				// Died while the call settled: as never met.
				continue
			}
			if k := slices.IndexFunc(l.nativeCalls, func(y jitInline) bool {
				return int(y.pc) == rpc && y.pool == nil && y.sameCode(mcl)
			}); k >= 0 {
				// Another object of a function it met, called by its code
				// (ssa.CallSite's ByCode), as below: the second closure of
				// a code the call meets (jitLearnsByCode), whoever made it.
				l.calledByCode(k, mcl, m.object())
				continue
			}
			learned = r.jitRegCallTarget(l, w, m) || learned
		}
		if learned {
			r.jitRegReopt(f.cl, e)
		}
		return learned
	}
	if !r.jitRegCallTarget(l, w, x) {
		return false
	}
	r.jitRegReopt(f.cl, e)
	return true
}

// calledByCode marks l's native call i called by its code, of cl's closure,
// function object o (jitLearnedByCode): learning, where it was called by its
// object until now.
func (l *jitLearned) calledByCode(i int, cl *closure, o Object) {
	var rc *regCode
	if cl != nil {
		rc = cl.reg
	}
	l.calledByCodeIn(i, cl, rc, o)
}

// calledByCodeIn is calledByCode where cl's register code is known to be rc
// (jitLearnIn).
func (l *jitLearned) calledByCodeIn(i int, cl *closure, rc *regCode, o Object) {
	if !l.nativeCalls[i].byCode {
		l.byCodes++
	}
	l.took()
	l.nativeCalls = jitLearnedByCode(l.nativeCalls, i, cl, rc, o)
}

// jitLearnedByCode is list, a function's learned native calls, with its
// element i marked called by its code (jitInline's byCode), of cl's
// closure, register code rc, function object o, the call's latest -- a
// loop's callback, for a loop's (forEach) -- what a compile asks of its
// function: a list of its own, the one given left as it was, which a
// snapshot's copy may hold while a worker reads it (jitSnapshot's
// derivations).
func jitLearnedByCode(list []jitInline, i int, cl *closure, rc *regCode, o Object) []jitInline {
	out := slices.Clone(list)
	x := &out[i]
	x.byCode = true
	if cl != nil && o != 0 {
		if x.forEach {
			x.cb, x.cbObj = jitWeakClosureOf(cl), jitWeakObjOf(o)
		} else {
			x.cl, x.obj = jitWeakClosureOf(cl), jitWeakObjOf(o)
		}
		if x.tmpl == nil {
			// Its template once, which every compile asks after: a snapshot
			// gathered before an ask learned more finds the one it took.
			x.tmpl = jitTemplateIn(cl, rc)
		}
	}
	return out
}

// jitLearnedByCodeAll is list with every call of a function at any of its
// sites that learned a closure of cl's code, environment and realm by its
// object learned by its code (jitLearnedByCode): closures their maker
// makes anew, met at one site, are made anew for every site that calls
// them. V8-like: V8's call feedback goes from the closure to its feedback
// cell -- one for the site that makes the closures -- at each call site
// that meets a second closure, a site at a time; ours learns it at every
// site of the caller at once, so that the caller is compiled again once
// for all of them rather than once a site. Learned a site at a time,
// each a call of Go and a compile again, a loop calling the word picker
// it makes for each record at its sixteen sites had its code compiled
// again sixteen times, the rest of each invocation run in baseline
// code. It is list itself where none is learned so.
func jitLearnedByCodeAll(list []jitInline, cl *closure, o Object) []jitInline {
	if cl == nil || o == 0 {
		return list
	}
	var out []jitInline
	for i := range list {
		x := &list[i]
		if x.byCode || x.pool != nil || x.via || x.forEach || x.parent.set() || !x.sameCode(cl) {
			continue
		}
		if out == nil {
			out = slices.Clone(list)
		}
		y := &out[i]
		y.byCode = true
		y.cl, y.obj = jitWeakClosureOf(cl), jitWeakObjOf(o)
		if y.tmpl == nil {
			y.tmpl = jitTemplateOf(cl)
		}
	}
	if out == nil {
		return list
	}
	return out
}

// jitLearnedTemplateByCode reports whether list, a function's learned
// native calls, learned a closure of cl's code, environment and realm by
// its code at any of the function's sites (jitLearnedByCodeAll): a site
// that meets one of them calls it by its code too.
func jitLearnedTemplateByCode(list []jitInline, cl *closure) bool {
	for i := range list {
		if x := &list[i]; x.byCode && x.pool == nil && !x.via && !x.forEach && x.sameCode(cl) {
			return true
		}
	}
	return false
}

// jitRegGenericNew learns in l that the construction at register pc rpc,
// past the functions it constructs natively (jitCallTargets), is generic:
// Go makes it from native code, whatever it constructs with
// (jitRegFeedback's nativeCalls). It reports whether it had not known it.
func jitRegGenericNew(l *jitEntry, rpc int) bool {
	if l == nil || slices.Contains(l.genericCalls, int32(rpc)) {
		return false
	}
	l.genericCalls = append(l.genericCalls, int32(rpc))
	return true
}

// jitRegCallee is the function the call at register pc rpc of c, whose
// window starts at wb, calls, read before Go makes the call, which writes
// its result over it: call_w's and call_method_w's, nil for any other.
func (r *Runtime) jitRegCallee(c *regCode, wb, rpc int) Object {
	if rpc >= len(c.rc.Code) {
		return 0
	}
	switch w := regAt(c.code, rpc); w.Op() {
	case bytecode.RCallW, bytecode.RCallMW:
		if i := wb + int(w.A()); i < len(r.stack) && r.stack[i].IsObject() {
			return r.stack[i].Object()
		}
	}
	return 0
}

// jitRegGenericSeen learns in l, after Go made the call at register pc rpc
// that native code left to it at an exit, that the call met o, a function
// native callers never call -- a built-in, a bound function -- and reports
// whether it had not known it: the code compiled again calls any function
// none of the call's sites is through its link or, for such a one, by Go
// from native code (ssa.CallSite's Generic), as V8's code makes a call
// whose feedback met a built-in through the generic Call builtin. A call
// that learns no function to call natively there had left native code at
// each such call, the exit teaching nothing: x.toString() of objects and
// numbers, at every number. A call whose sites are none is Go's already.
func (r *Runtime) jitRegGenericSeen(l *jitEntry, rpc int, o Object) bool {
	fd := r.objFn(o)
	if l == nil || fd == nil || fd.closure != nil && !fd.bound || slices.Contains(l.genericCalls, int32(rpc)) {
		return false
	}
	l.genericCalls = append(l.genericCalls, int32(rpc))
	return true
}

// leafOfHost reports whether the leaf of op reaches a function of the
// host's -- Date.now a clock (SetClock), Math.random a random source
// (hostRandom) -- which must not run script, but is not trusted to keep to
// that: refused at every call while it is installed, the call is the
// built-in's.
func (r *Runtime) leafOfHost(op uint8) bool {
	return op == elemDateNow && r.clock != nil || op == elemRandom && r.hostRandom()
}

// jitRegLeafMissed learns in l, at an exit at register pc rpc of c, f's
// window at wb holding the state at the instruction's start, that the call
// there, compiled as the call of the leaf its site's cache held (Leaf, a
// call whose check of its function leaves at any other), met another
// built-in -- the cache holds the last the interpreter called, which Go's
// run of the instruction replaces -- or the leaf's own, refused at every
// call of a runtime with a memory meter, and reports whether it had not
// known it: compiled again, the call is Go's from native code, of whatever
// built-in it meets, as V8's code makes a call whose feedback went
// megamorphic through its Call builtin. A site of one template's closures
// that each call a built-in of their own, core-js's collections' methods'
// this._c[KEY](a, b), had left native code at nearly every call, Web
// Tooling's prepack 25,000 times a run, until its function was judged slow.
// A leaf that refused (the same built-in) is no miss, but where the refusal
// is the meter's.
func (r *Runtime) jitRegLeafMissed(f *frame, c *regCode, l *jitEntry, wb, rpc int) bool {
	if l == nil || rpc < 0 || rpc >= len(c.rc.Code) || slices.Contains(l.leafMissed, int32(rpc)) {
		return false
	}
	w := regAt(c.code, rpc)
	if op := w.Op(); op != bytecode.RCallW && op != bytecode.RCallMW || wb+int(w.A()) >= len(r.stack) {
		return false
	}
	callee := r.stack[wb+int(w.A())]
	calls := f.cl.regCalls
	if !callee.IsObject() || uint(w.C()) >= uint(len(calls)) {
		return false
	}
	o := callee.Object()
	e := &calls[w.C()]
	if e.kind&^regCallMarks != regCallNative || e.callee == 0 || o == r.callFn {
		return false
	}
	fd := r.objFn(o)
	if fd == nil || fd.native == nil || fd.bound {
		return false
	}
	if e.callee == o && (r.meter == nil || fd.elemOp < elemNativeFirst) && !r.leafOfHost(fd.elemOp) {
		// The leaf's own built-in, which refused for a reason of this
		// call's alone.
		return false
	}
	// Another built-in -- or the leaf's own, which a runtime with a memory
	// meter has refuse at every call (jitLeafOf), or a host's clock or
	// random source (leafOfHost): a metered runtime's loop calling
	// x.toUpperCase() left native code at each call, the rest of each turn
	// the interpreter's (TestJITMeteredLeafGoesToGo).
	l.leafMissed = append(l.leafMissed, int32(rpc))
	return true
}

// jitRegUnfedCallAt reports whether e's code, c's, deoptimized at
// register pc rpc at a call it was compiled with no feedback of
// (ssa.CallSite's Unfed, which the builder makes an exit of the
// function's own frame's, ssa.Func's UnfedGuards).
func (r *Runtime) jitRegUnfedCallAt(c *regCode, e *jitRegEntry, rpc int) bool {
	if rpc < 0 || rpc >= len(c.rc.Code) || !slices.Contains(e.unfedGuards, int32(rpc)) {
		return false
	}
	op := regAt(c.code, rpc).Op()
	return op == bytecode.RCallW || op == bytecode.RCallMW || op == bytecode.RNewW
}

// jitRegUnfedSeen notes the deoptimization of e's code at register pc rpc
// of c, f's, at a call it was compiled with no feedback of
// (jitRegUnfedCallAt): the code is invalidated, the interpreter running
// the function from the call's start and learning its target, which the
// function's next compile, on its own budget, calls -- V8's deoptimization
// at a call of insufficient feedback -- not a call of Go learning it from
// native code and the code compiled again for it. The call is noted
// (unfedCalls): where the interpreter learns nothing of it either -- a
// call of what is no function, which fills no cache -- the next compile
// makes it a call of Go, not a deoptimization at each compile.
func (r *Runtime) jitRegUnfedSeen(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) {
	if l := r.jitRegLearnedFor(f, e); l != nil && !slices.Contains(l.unfedCalls, int32(rpc)) {
		l.unfedCalls = append(l.unfedCalls, int32(rpc))
	}
	r.jit.shapeDeopts++
	r.jitRegSiteDeopted(f, c, e, wb, rpc, jitSiteCall)
}

// jitRegPolyMissed learns, at a deoptimization of e's code at register pc
// rpc of c, f's window at wb holding the state at the instruction's start,
// that the call there, whose functions the code inlined each behind a
// check of its function (ssa's inlinePoly), met a function none of them
// is, and reports whether it did: a call whose code knows its targets (e's
// targets), whose checks of its function are the only guards that
// deoptimize at it. A function the call has not met is learned as one of
// its targets (nativeCalls) while it has fewer than jitCallTargets, so
// that the code compiled again inlines it with the others; one past them,
// or one it had learned that the code still did not inline, makes the
// call one of more functions than the most inlined at once, made natively
// from then on (notInline), its targets checked and any other called
// through its link. Learned as any other guard's failure (jitRegDeoptSeen's
// failed), the call was built generic, Go making it at every turn.
func (r *Runtime) jitRegPolyMissed(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) bool {
	if e == nil || rpc < 0 || rpc >= len(c.rc.Code) {
		return false
	}
	w := regAt(c.code, rpc)
	if op := jitRegCallOp(w.Op()); op != bytecode.RCallW && op != bytecode.RCallMW || wb+int(w.A()) >= len(r.stack) {
		return false
	}
	callee := r.stack[wb+int(w.A())]
	at := int32(rpc)
	if !callee.IsObject() || !slices.ContainsFunc(e.targets, func(t jitTarget) bool { return t.pc == at }) {
		return false
	}
	l := r.jitRegLearnedFor(f, e)
	if l == nil {
		return false
	}
	o := callee.Object()
	var cl *closure
	if fd := r.objFn(o); fd != nil {
		cl = fd.closure
	}
	met := slices.ContainsFunc(l.nativeCalls, func(x jitInline) bool {
		return x.pc == at && (x.obj.is(o) || x.byCode && x.sameCode(cl))
	})
	_, same := jitLearnsByCode(f.cl, jitConstsOf(f.cl), l, at, o, cl)
	switch {
	case met:
		// A function it learned that the code still did not inline: the
		// call made natively from now on.
		jitHintInsert(&l.notInline, at, &l.hintSteps)
	case same >= 0:
		// Another closure of a function it learned, of its template: called
		// by its code from now on (jitRegSameTemplate), not a target more.
		l.calledByCode(same, cl, o)
	case cl != nil && cl.reg != nil && r.jitRegCallable(o, cl, cl.reg, int(w.X())):
		if jitCountAt(l.nativeCalls, rpc) < jitCallTargets {
			l.took()
			l.nativeCalls = append(l.nativeCalls, jitLearn(at, cl, o))
		} else {
			// Past jitCallTargets script targets: megamorphic, made natively
			// from now on (with Generic: true), not inlined.
			jitHintInsert(&l.notInline, at, &l.hintSteps)
		}
	case !slices.Contains(l.genericCalls, at):
		// A function native callers never call -- a built-in, one refused
		// -- at a call of several: its functions inlined still, the miss
		// made a call through the link (polyThrough's generic call).
		l.genericCalls = append(l.genericCalls, at)
	case !jitHintHas(l.notInline, at, &l.hintSteps):
		jitHintInsert(&l.notInline, at, &l.hintSteps)
	}
	return true
}

// jitRegInlinePolyMissed is jitRegPolyMissed for a guard deoptimization at a
// polymorphic call inside an inlined callee frame f (jitRegInlineLeft): learns
// a new target into the callee's nativeCalls while it knows fewer than
// jitCallTargets, or another closure of a function it learned as learned
// by its code. It reports whether it learned so; not where the callee is
// one the call's checks take -- another guard there failed -- nor past
// jitCallTargets or at a function native callers never call, which the
// caller leaves to jitRegDeoptSeen, as the copy's guard's failure: marked
// notInline or generic, the callee's own call would be so in every caller
// that inlines it, in those where it meets one function too.
func (r *Runtime) jitRegInlinePolyMissed(f *frame, c *regCode, wb, rpc int) bool {
	if f == nil || f.cl == nil || c == nil || rpc < 0 || rpc >= len(c.rc.Code) {
		return false
	}
	w := regAt(c.code, rpc)
	if op := jitRegCallOp(w.Op()); op != bytecode.RCallW && op != bytecode.RCallMW || wb+int(w.A()) >= len(r.stack) {
		return false
	}
	callee := r.stack[wb+int(w.A())]
	if !callee.IsObject() {
		return false
	}
	l := r.jit.regLearnedOf(r.jitRegKeyOf(f.cl))
	if l == nil {
		return false
	}
	at := int32(rpc)
	if jitCountAt(l.nativeCalls, rpc) < 2 && jitCallFeedOf(f.cl, int(w.C())).n < 2 {
		return false
	}
	o := callee.Object()
	var cl *closure
	if fd := r.objFn(o); fd != nil {
		cl = fd.closure
	}
	if slices.ContainsFunc(l.nativeCalls, func(x jitInline) bool {
		return x.pc == at && (x.obj.is(o) || x.byCode && x.sameCode(cl))
	}) {
		// A function the call's checks take: another of the site's
		// guards failed, which jitRegDeoptSeen learns.
		return false
	}
	_, same := jitLearnsByCode(f.cl, jitConstsOf(f.cl), l, at, o, cl)
	switch {
	case same >= 0:
		l.calledByCode(same, cl, o)
	case cl != nil && cl.reg != nil && jitCountAt(l.nativeCalls, rpc) < jitCallTargets && r.jitRegCallable(o, cl, cl.reg, int(w.X())):
		l.took()
		l.nativeCalls = append(l.nativeCalls, jitLearn(at, cl, o))
	default:
		// Past as many as the call holds, or a function native callers
		// never call: not the callee's own call's to settle for every
		// caller that inlines it -- a notInline or generic mark there is
		// the callee's code's, in callers where the call meets one
		// function too -- but its copy's guard's failure (jitRegDeoptSeen).
		return false
	}
	return true
}

// jitRegCallRepeats reports whether the call at register pc rpc of c, which
// e's code left to Go at a host exit, of callee -- Go having made it, or, of
// an arrow no site's cache holds, about to (jitRegArrowSeen) -- calls a
// target an earlier exit there taught the function (its native calls) that
// the code was not compiled for (e's targets), while the code waits to be
// compiled again for what it learned: an exit that teaches nothing, which
// the code would make at every such call until then.
func (r *Runtime) jitRegCallRepeats(f *frame, c *regCode, e *jitRegEntry, rpc int, callee Value) bool {
	if e == nil || e.life == nil || e.invalid || e.code == nil || !e.life.reopt || rpc >= len(c.rc.Code) {
		return false
	}
	var o Object
	var cl *closure
	switch w := regAt(c.code, rpc); w.Op() {
	case bytecode.RCallW, bytecode.RCallMW:
		calls := r.regCallsRestored(f.cl, int(w.C()))
		if uint(w.C()) >= uint(len(calls)) {
			return false
		}
		ce := &calls[w.C()]
		if !callee.IsObject() || ce.callee == callee.Object() {
			if !jitRegCallKind(ce) {
				return false
			}
			o, cl = ce.callee, ce.cl
			break
		}
		// The site's cache holds another than the function called, which
		// writes it only where the call path enters it (regCallSlow): a
		// proxy's or a bound function's call taken for the function the site
		// called before had valid code invalidated, as at a repeat of it.
		o = callee.Object()
		if fd := r.objFn(o); fd != nil && !fd.bound {
			cl = fd.closure
		}
	case bytecode.RNewW:
		if !callee.IsObject() {
			return false
		}
		o = callee.Object()
		if fd := r.objFn(o); fd != nil {
			cl = fd.closure
		}
	default:
		return false
	}
	if o == 0 || cl == nil {
		return false
	}
	is := func(p int32, byCode bool, obj jitWeakObj, tcl jitWeakClosure) bool {
		if int(p) != rpc {
			return false
		}
		if obj.is(o) {
			return true
		}
		return byCode && tcl.sameCode(cl)
	}
	l := r.jitRegLearnedFor(f, e)
	// Not at a call that has invalidated the code jitSiteDeopts times
	// (jitRegSiteTop): its targets met past those compiled for are Go's to
	// call, the code compiled again for them once due, valid meanwhile.
	return l != nil && !jitRegSiteAtTop(l, rpc) && slices.ContainsFunc(l.nativeCalls, func(x jitInline) bool { return is(x.pc, x.byCode, x.obj, x.cl) }) &&
		!slices.ContainsFunc(e.targets, func(t jitTarget) bool { return is(t.pc, t.byCode, t.obj, t.cl) })
}

// jitRegCallSettling counts the call of Go of x's function at register pc
// rpc of c toward its call's settling (jitLearned's callSites): one of the
// first jitCallsToInline is kept with the others the call met (settling),
// unsettled; the last settles the call (jitCallNative), and the functions
// it met before, but x's, are returned, met, to be decided with it. A call
// decided before has settled.
func (r *Runtime) jitRegCallSettling(l *jitEntry, c *regCode, rpc int, x jitInline) (met []jitInline, settled bool) {
	if len(l.callSites) != len(c.rc.Code) {
		l.callSites = make([]uint8, len(c.rc.Code))
	}
	switch n := l.callSites[rpc]; {
	case n == jitCallNative || n == jitCallDone:
		return nil, true
	case n+1 < jitCallsToInline:
		l.callSites[rpc]++
		if !slices.ContainsFunc(l.settling, func(y jitInline) bool { return int(y.pc) == rpc && y.obj == x.obj }) {
			l.took()
			l.settling = append(l.settling, x)
		}
		return nil, false
	}
	l.callSites[rpc] = jitCallNative
	for i := 0; i < len(l.settling); i++ {
		if y := l.settling[i]; int(y.pc) == rpc {
			if y.obj != x.obj {
				met = append(met, y)
			}
			l.settling = slices.Delete(slices.Clone(l.settling), i, i+1) // anew: jitPruneMark
			i--
		}
	}
	return met, true
}

// jitRegCallTarget adds x, a function the call w at x's register pc calls,
// to l's native calls (regCallSites), a construction's with the pool its
// objects are made from (ssa.CallSite's Pool). It reports whether it did:
// not a construction whose pool is empty.
func (r *Runtime) jitRegCallTarget(l *jitEntry, w bytecode.RInstr, x jitInline) bool {
	if w.Op() == bytecode.RNewW {
		o := x.object()
		if o == 0 {
			// Died while the call settled: as never met.
			return false
		}
		if x.pool = r.jitNewPool(o); x.pool.Count == 0 {
			return false
		}
	}
	l.took()
	l.nativeCalls = append(l.nativeCalls, x)
	return true
}

// regConstructorNow is the function the construction at register pc rpc,
// whose function is in register reg, constructs with if the binding read
// into reg last before it -- a global's, a captured one's -- still holds
// it: the nearest instruction before rpc that writes reg (its A) is that
// read (regDefined). nil for any other. What it finds is a guess the
// construction checks.
func (f *jitRegFeedback) regConstructorNow(rpc, reg int) Object {
	for q := rpc - 1; q >= 0 && q < len(f.rc.Code); q-- {
		if int(f.rc.Code[q].A()) == reg {
			return f.regConstructorAt(q, reg)
		}
	}
	return 0
}

// regNowTarget is the function a call at register pc rpc, w, that the
// interpreter has not made yet calls as the binding read before it holds
// it now, with its closure and register code, made where it has none
// (regOf): a method call's G of G.call(x, ...) (regViaNow), a plain call's
// function (regConstructorNow), of typed code its typed twin's
// (jitTypedCallee). cl is nil for none; rc nil where it has no register
// code.
func (f *jitRegFeedback) regNowTarget(rpc int, w bytecode.RInstr, method bool) (Object, *closure, *regCode) {
	reg := int(w.A())
	for q := rpc - 1; q >= 0 && q < len(f.rc.Code); q-- {
		if int(f.rc.Code[q].A()) == reg {
			return f.regNowTargetAt(q, w, method)
		}
	}
	return 0, nil, nil
}

// regNowTargetAt is regNowTarget's of q, the nearest instruction before
// the call that writes its window's first register.
func (f *jitRegFeedback) regNowTargetAt(q int, w bytecode.RInstr, method bool) (Object, *closure, *regCode) {
	r := f.fb.r
	if method {
		g, cl := f.regViaAt(q)
		if cl == nil {
			return 0, nil, nil
		}
		rc := cl.reg
		if rc == nil {
			rc = r.regOf(cl)
		}
		return g, cl, rc
	}
	o := f.regConstructorAt(q, int(w.A()))
	if o == 0 {
		return 0, nil, nil
	}
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound || fd.native != nil {
		return 0, nil, nil
	}
	cl := fd.closure
	rc := cl.reg
	if rc == nil {
		rc = r.regOf(cl)
	}
	if f.rc.Typed {
		// Typed code calls the module's functions' typed code, their
		// twins' (asmTwin), or Go calls them.
		cl, rc = jitTypedCallee(cl)
	}
	return o, cl, rc
}

// jitCallCached reports whether a call of op names its site's call cache
// and feedback in its C: not a construction, nor a call that hands on an
// argument list, f.apply(x, arguments) and f(...a), whose functions the
// code's calls of Go learn (jitRegForwardSeen).
func jitCallCached(op bytecode.ROp) bool {
	return op != bytecode.RNewW && op != bytecode.RApplyArgs && op != bytecode.RCallSpread
}

// jitCallUnfilled reports whether the call w's site, whose call caches
// are calls, is one the interpreter has not filled, or not made yet, as
// callTargets finds it: a method's where method says, of argc arguments,
// learned where the code learned anything.
func jitCallUnfilled(calls []regCallCache, w bytecode.RInstr, method bool, argc int, learned bool) bool {
	if !jitCallCached(w.Op()) {
		return false
	}
	if uint(w.C()) >= uint(len(calls)) {
		return true
	}
	e := &calls[w.C()]
	if jitRegCallKind(e) || e.kind&regCallThrough != 0 && method && argc >= 1 && e.cl != nil && e.rc != nil && learned {
		return false
	}
	return e.callee == 0
}

// regConstructorAt is regConstructorNow's of q, the nearest instruction
// before the call that writes reg.
func (f *jitRegFeedback) regConstructorAt(q, reg int) Object {
	v, ok := f.regDefined(q+1, reg)
	if !ok || !v.IsObject() {
		return 0
	}
	return v.Object()
}

// regViaNow is G and its closure where the method call at register pc rpc,
// its window from register win, is G.call(...): the get_method_w before it
// that fills the window read the method of G, the value its register held
// then as the binding read before it holds it now (regDefined), and the
// method G has now is the realm's Function.prototype.call -- or nil.
func (f *jitRegFeedback) regViaNow(rpc, win int) (Object, *closure) {
	if f.fb.r.callFn == 0 || f.fb.cl == nil {
		return 0, nil
	}
	for q := rpc - 1; q >= 0 && q < len(f.rc.Code); q-- {
		if int(f.rc.Code[q].A()) == win {
			return f.regViaAt(q)
		}
	}
	return 0, nil
}

// regViaAt is regViaNow's of q, the nearest instruction before the call
// that writes its window's register.
func (f *jitRegFeedback) regViaAt(q int) (Object, *closure) {
	r := f.fb.r
	cl := f.fb.cl
	w := f.rc.Code[q]
	if r.callFn == 0 || cl == nil || w.Op() != bytecode.RGetMethodW {
		return 0, nil
	}
	site := int(w.C())
	if site >= len(f.rc.SiteName) || int(f.rc.SiteName[site]) >= len(cl.names) {
		return 0, nil
	}
	v, ok := f.regDefined(q, int(w.B()))
	if !ok || !v.IsObject() {
		return 0, nil
	}
	g := v.Object()
	key := cl.names[f.rc.SiteName[site]]
	for o, depth := g, 0; o != 0 && depth < 8; o, depth = r.objProto(o), depth+1 {
		prop := r.objGetOwnVisible(o, key)
		if !prop.ok() {
			continue
		}
		if prop.flags()&propAccessor != 0 || !prop.value().IsObject() || prop.value().Object() != r.callFn {
			return 0, nil
		}
		fd := r.objFn(g)
		if fd == nil || fd.closure == nil || fd.bound || fd.native != nil {
			return 0, nil
		}
		return g, fd.closure
	}
	return 0, nil
}

// jitRegSeedConstruct has l, what a function's register code learned,
// know that its construction at register pc rpc, of argc arguments,
// constructs with o, its objects from a pool, as a call of Go there would
// teach it (jitRegCallSeen): not a function native code does not construct
// with (jitRegConstructTarget). new Array() is the arrays native code makes
// from a pool (regAllocSite), as a call of Go would teach it
// (jitRegAllocSeen): learned only at calls of Go, code compiled in a loop's
// run made each of its arrays by Go for the rest of that run, until
// compiled again for them -- 3,694 of the first call's 6,000 in
// TestJITRegArrayAlloc where the compile came early in the loop. new
// Array(n) is learned at a call of Go alone, which gives its pool the room
// of the length it met, or none past what a pool holds (jitRegAllocLength).
func (r *Runtime) jitRegSeedConstruct(l *jitEntry, rpc int32, o Object, argc int) {
	if o == r.proto.arrayCtor {
		if argc == 0 {
			l.took()
			l.nativeCalls = append(l.nativeCalls, jitInline{pc: rpc, obj: jitWeakObjOf(o), pool: r.jitNewPool(o)})
		} else if argc >= 2 && argc <= 16 {
			l.took()
			l.nativeCalls = append(l.nativeCalls, jitInline{pc: rpc, obj: jitWeakObjOf(o), pool: r.jitNewArrayPool(o, jitArrayRoom(float64(argc)))})
		}
		return
	}
	cl, parent, ok := r.jitRegConstructTarget(o, argc)
	if !ok {
		return
	}
	pool := r.jitNewPool(o)
	if pool.Count == 0 {
		return
	}
	x := jitLearn(rpc, cl, o)
	x.parent, x.pool = jitWeakObjOf(parent), pool
	l.took()
	l.nativeCalls = append(l.nativeCalls, x)
}

// jitRegForwardSeen is jitRegCallSeen's for the apply_args at register pc
// rpc of f's code, c, e's, that Go made of o, a function native callers may
// call, cl's, or one they do not, cl nil: settling, the functions it meets
// in its first jitCallsToInline calls are decided together (jitLearned's
// callSites and settling), the code compiled again once for them, not once
// for each, those native callers may call learned as its native calls, up
// to jitCallTargets. It reports, done, whether the call is settled here --
// learned saying whether it learned something -- and not, decided before as
// native, for jitRegCallSeen to learn of o as of any call. Learned one at a
// time, and guessed before any was, the first target a forwarder met had it
// inlined in its callers for that target alone (jitRegForwardTarget).
func (r *Runtime) jitRegForwardSeen(f *frame, c *regCode, e *jitRegEntry, rpc int, o Object, cl *closure) (learned, done bool) {
	l := r.jitRegLearnedFor(f, e)
	if l == nil {
		return false, true
	}
	if len(l.callSites) != len(c.rc.Code) {
		l.callSites = make([]uint8, len(c.rc.Code))
	}
	switch l.callSites[rpc] {
	case jitCallNative:
		return false, false
	case jitCallDone:
		return false, true
	}
	if n := l.callSites[rpc]; n+1 < jitCallsToInline {
		l.callSites[rpc]++
		if cl != nil && !slices.ContainsFunc(l.settling, func(x jitInline) bool { return int(x.pc) == rpc && x.obj.is(o) }) {
			l.took()
			l.settling = append(l.settling, jitLearn(int32(rpc), cl, o))
		}
		return false, true
	}
	l.callSites[rpc] = jitCallDone
	var met []jitInline
	for i := 0; i < len(l.settling); i++ {
		if x := l.settling[i]; int(x.pc) == rpc {
			if !x.obj.is(o) && !x.dead() {
				met = append(met, x)
			}
			l.settling = slices.Delete(slices.Clone(l.settling), i, i+1) // anew: jitPruneMark
			i--
		}
	}
	if cl != nil {
		l.took()
		l.nativeCalls = append(l.nativeCalls, jitLearn(int32(rpc), cl, o))
		l.callSites[rpc] = jitCallNative
	}
	for _, x := range met {
		if l.callSites[rpc] != jitCallNative || jitCountAt(l.nativeCalls, rpc) >= jitCallTargets {
			break
		}
		l.took()
		l.nativeCalls = append(l.nativeCalls, jitInline{pc: int32(rpc), cl: x.cl, obj: x.obj, tmpl: x.tmpl})
	}
	if l.callSites[rpc] != jitCallNative {
		return false, true
	}
	if e != nil {
		// Settled by the interpreter's feedback (jitRegApplyMet), e nil,
		// the function's first compile takes it.
		r.jitRegReopt(f.cl, e)
	}
	if jitCountAt(l.nativeCalls, rpc) == 1 && jitRegForwards(f.cl) {
		// Decided on one function, which a call of the forwarder may be
		// inlined with now: its callers, compiled to call it, are
		// compiled again to inline it.
		r.jitRegCallersReopt(l, jitInlineDepth)
	}
	return true, true
}

// regJoinCallers has the function whose key is key, its register code
// calling through links at plain calls (jitRegPlainLinks), join the native
// callers of each link's function (jitEntry's regCallers): not its own, nor
// one there already, nor past jitNativeCallers. What each holds is counted
// as its list grows (regAccount).
func (s *jitState) regJoinCallers(key jitKey, links []*jitLink) {
	for _, l := range links {
		if l.key == key {
			continue
		}
		ce := s.regLearned[l.key]
		if ce == nil || len(ce.regCallers) >= jitNativeCallers || slices.Contains(ce.regCallers, key) {
			continue
		}
		ce.regCallers = append(ce.regCallers, key)
		// Counted as it grows: the compile's settle makes the room.
		s.regAccount(ce)
	}
}

// jitRegPlainLinks is those of links, the links a compile asked of the
// functions its code may call, that the code compiled as f calls through
// at a plain call or a method's it makes natively: the native
// callers a settle of a callee's forward may have inline it
// (jitRegCallersReopt), its function's regCallers (regJoinCallers). Not a
// callee's the code inlines, whose link the compile asked for its
// candidates -- a callee it inlines is inlined already -- nor a
// construction's, whose forward's target is its prototype's or the guess
// of it (jitRegForwardTarget), never the settle's. Each had been a native
// caller: RayTrace's callers of Class.create's constructor, every one
// inlining it or constructing with it, were compiled again five times at
// its forward's settle, each into the code it had.
func jitRegPlainLinks(f *ssa.Func, links []*jitLink) []*jitLink {
	if len(links) == 0 {
		return nil
	}
	if len(links) <= 64 {
		// Fast path for the common small link list: avoid map allocation.
		var addrs [64]uintptr
		n := len(links)
		for i, l := range links {
			addrs[i] = uintptr(unsafe.Pointer(&l.entry))
		}
		var hit uint64
		nHit := 0
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.IC == nil {
					continue
				}
				for _, site := range v.IC.Calls {
					if site.Entry == 0 || site.Go != 0 || site.New || site.Pool != 0 {
						continue
					}
					for i := 0; i < n; i++ {
						if addrs[i] == site.Entry {
							if hit&(uint64(1)<<i) == 0 {
								hit |= uint64(1) << i
								nHit++
							}
							break
						}
					}
				}
			}
		}
		if nHit == 0 {
			return nil
		}
		out := make([]*jitLink, 0, nHit)
		for i := 0; i < n; i++ {
			if hit&(uint64(1)<<i) != 0 {
				out = append(out, links[i])
			}
		}
		return out
	}
	var called map[uintptr]bool
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.IC == nil {
				continue
			}
			for _, site := range v.IC.Calls {
				if site.Entry == 0 || site.Go != 0 || site.New || site.Pool != 0 {
					continue
				}
				if called == nil {
					called = map[uintptr]bool{}
				}
				called[site.Entry] = true
			}
		}
	}
	var out []*jitLink
	for _, l := range links {
		if at := uintptr(unsafe.Pointer(&l.entry)); called[at] {
			// Each once: the links are, where linksOnce says.
			out, called[at] = append(out, l), false
		}
	}
	return out
}

// jitRegCallersReopt has the register code of l's function's native callers
// (jitEntry's regCallers), depth levels of them, compiled again once it has
// spent a budget (jitRegReopt), to inline the function now that a call of
// its is decided -- a forwarder's forward settled on one target
// (jitRegForwardSeen), which jitRegForwardTarget inlines it with -- each no
// more than jitInlineReoptimizations times for it: a caller compiled before
// its callee's calls were decided called it natively, not inlined, for
// good.
func (r *Runtime) jitRegCallersReopt(l *jitEntry, depth int) {
	if depth == 0 || l == nil {
		return
	}
	s := r.jit
	for _, key := range l.regCallers {
		ce := s.regCache[key]
		if ce == nil || ce.code == nil || ce.invalid || ce.life == nil {
			continue
		}
		if ce.life.upgradeReopts < jitInlineReoptimizations {
			ce.life.upgradeReopts++
			ce.life.reopt, r.edgeStamp = true, 0
			ce.life.reoptAsks++
			ce.setBridgeWord()
		}
		r.jitRegCallersReopt(ce.life, depth-1)
	}
}

// jitRegKnownCallee answers a call Go made of cl's function for a native
// caller that calls it natively -- one it was compiled to call, or calls
// through its link: one whose code native callers no longer call
// (notNative) counts toward their calling it again (jitRegRetryNative); one
// with no code is compiled for them (jitRegNativeCalleeN), unless it is
// long and its call seldom made (jitRegCalledOften). Counted only where Go
// entered the callee (jitRegEnter), a callee judged slow as well, which Go
// does not enter, was never called natively again: CD's Vector, Havlak's
// Dictionary.at, their native callers' calls made by Go, a million of them,
// each run by the interpreter.
func (r *Runtime) jitRegKnownCallee(o Object, cl, caller *closure, rpc int) {
	if cc := cl.closureCode; cc != nil {
		if e := cc.jitReg; e != nil && e.life != nil && e.life.notNative && !e.invalid && e.code != nil && e.cached {
			if r.jit.regGoEntered != cl {
				// Not entered by Go for this call, which counted it then
				// (jitRegEnter): counted here, once.
				r.jitRegRetryNative(e)
			}
			return
		}
		if cl.upvalues == nil {
			r.setSome(cc, o)
		}
	}
	r.jitRegNativeCallee(cl, cl.reg, caller, rpc)
}

// jitRegCalleeAsk counts the callee of a call of Go native code made at
// register pc rpc of caller's code toward its compile for its native
// callers (jitRegKnownCallee) where the call's learning did not count it
// (jitState's calleeAsked): a function of the script's with no code,
// whatever the site's cache holds. The learning asks of the function the cache holds,
// the last the interpreter's run of the site met, which at a megamorphic
// site is often another; so that whether a callee's calls counted had
// hung on whether a native context's handlers made them, whose calls ask
// at every one -- Typescript's ForStatement.prototype.emit, called by the
// emitter's ast.emit, was compiled for its native callers or never, by
// which calls of Go its callers' code made elsewhere. V8 counts every
// invocation of a function toward its tier-up, on its own feedback cell,
// whoever calls it.
func (r *Runtime) jitRegCalleeAsk(callee Value, caller *closure, rpc int) {
	if r.jit == nil || !callee.IsObject() {
		return
	}
	fd := r.objFn(callee.Object())
	if fd == nil || fd.closure == nil || fd.bound || fd.native != nil || fd.closure.reg == nil ||
		r.jit.calleeAsked == uintptr(unsafe.Pointer(fd.closure)) {
		return
	}
	if cc := fd.closure.closureCode; cc == nil || cc.jitInKnown && !cc.jitEnters {
		// Known to its native callers, its runs since counted short of its
		// budget's end: asked where the handlers' calls would ask, when
		// they leave a call to Go (jitIn's jitEnters).
		return
	}
	if e := fd.closure.closureCode.jitReg; e != nil && e.code != nil && !e.invalid {
		// Code it has: the call's learning is what counts its calls --
		// counted here too, the calls of code native callers no longer
		// call (notNative) had them compiled again to call it natively,
		// found it did not pay and back, at every few runs: React's
		// renderer and the server rendering's data, Render 5.7% slower.
		return
	}
	r.jitRegKnownCallee(callee.Object(), fd.closure, caller, rpc)
}

// jitRegViaSeen learns, after Go made the method call at register pc rpc of
// f's code -- a call of Go, or one an exit left to it -- of callee on recv
// with argc arguments, a call through the realm's Function.prototype.call,
// G.call(x, ...) -- TypeScript's _super.call(this, ...) -- of G, recv, a
// function native callers may call: the next compile's to call natively
// (regCallSite's via). It reports whether it learned one.
func (r *Runtime) jitRegViaSeen(f *frame, e *jitRegEntry, rpc int, callee, recv Value, argc int) bool {
	if e == nil || e.invalid || r.callFn == 0 || argc < 1 || !callee.IsObject() || callee.Object() != r.callFn || !recv.IsObject() {
		return false
	}
	o := recv.Object()
	fd := r.objFn(o)
	if !r.jitNativeTargetOf(fd, f.cl, false) {
		return false
	}
	cl := fd.closure
	if cl.reg == nil || !r.jitRegCallable(o, cl, cl.reg, argc-1) {
		return false
	}
	l := r.jitRegLearnedFor(f, e)
	n := 0
	for i := range l.nativeCalls {
		if x := &l.nativeCalls[i]; int(x.pc) == rpc {
			if x.via && x.obj.is(o) {
				r.jitRegNativeCallee(cl, cl.reg, f.cl, -1)
				return false
			}
			if x.learned() {
				n++
			}
		}
	}
	if n >= jitCallTargets {
		return false
	}
	x := jitLearn(int32(rpc), cl, o)
	x.via = true
	l.took()
	l.nativeCalls = append(l.nativeCalls, x)
	r.jitRegNativeCallee(cl, cl.reg, f.cl, -1)
	r.jitRegReopt(f.cl, e)
	return true
}

// jitRegConstructable reports whether native callers may construct with o
// natively, of argc arguments, its own code running (regCallSite's pool): a
// base constructor -- a plain function's object, or a class's of no field
// to initialize -- or a derived class's own constructor, its instance from
// the pool, its super() native or Go's, which gives the class's fields --
// of register code native callers may call, that does not read new.target
// -- one that hands its arguments on, this.initialize.apply(this,
// arguments), among them, whose forwarding call its code makes natively
// (ssa.CallSite's Forward) -- its prototype its own property, as
// regConstruct runs a construction in a register frame. A class's had been
// constructed by Go at every construction, AWFY's CD, Json and Havlak
// hundreds of thousands of times a run, and a derived class's at every
// construction until now: AWFY's Json and DeltaBlue.
//
// A class without a constructor of its own is not constructed with its own
// code where native code constructs the class it extends, which is then
// constructed with in its place (jitRegDerivedBase). So each such class up
// the chain turns the answer of the next round, and one loop goes up to
// the first that its own code decides.
func (r *Runtime) jitRegConstructable(o Object, argc int) bool {
	for own := true; ; own = !own {
		if !r.jitRegConstructsOwn(o, argc) {
			return !own
		}
		if o = r.jitRegExtends(o); o == 0 {
			return own
		}
	}
}

// jitRegConstructsOwn is jitRegConstructable of o alone, whatever native
// code does with the class it extends.
func (r *Runtime) jitRegConstructsOwn(o Object, argc int) bool {
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound || fd.extra != nil || r.proxyOf(o) != nil {
		return false
	}
	cl := fd.closure
	switch fd.ctorKind {
	case ctorBase:
		if cl.fn.Kind != bytecode.KindNormal && cl.fn.Kind != bytecode.KindConstructor {
			return false
		}
	case ctorDerived:
		if cl.fn.Kind != bytecode.KindDerivedConstructor || fd.superCtor() != o || r.objClass(o) != ClassFunction {
			return false
		}
	default:
		return false
	}
	if cl.reg == nil || r.objFindOwn(o, atomPrototype) < 0 {
		return false
	}
	return r.jitRegTarget(o, cl, cl.reg, argc)
}

// jitRegConstructTarget is the closure native code constructs o with, of
// argc arguments: o's own (jitRegConstructable), or, where o's
// constructor is the one a class without one has, the closure of the
// class it extends, parent (jitRegDerivedBase); ok false for a
// construction Go makes.
func (r *Runtime) jitRegConstructTarget(o Object, argc int) (cl *closure, parent Object, ok bool) {
	if r.jitRegConstructable(o, argc) {
		return r.objFn(o).closure, 0, true
	}
	if p := r.jitRegDerivedBase(o, argc); p != 0 {
		return r.objFn(p).closure, p, true
	}
	return nil, 0, false
}

// jitRegDerivedBase is the class a class o extends, if o's constructor is
// the one a class without one has, constructor(...args) { super(...args) }
// (jitRegForwardsSuper) and nothing else, as one that gives its instances
// fields does (regcomp's instanceInit), and native code constructs with that
// class (jitRegConstructable); or nil. new o(...)
// then does what a construction with that class does, its object made as o
// makes one -- o's prototype, o's root shape and room, as
// constructWithTarget makes it for super() to hand on -- and its result
// o's, as V8 skips a default derived constructor
// (FindNonDefaultConstructorOrConstruct). AWFY's Havlak constructs a
// DictIdEntry, a DictEntry's subclass, for each entry of its dictionaries,
// and DeltaBlue an EditConstraint, a UnaryConstraint's.
func (r *Runtime) jitRegDerivedBase(o Object, argc int) Object {
	if p := r.jitRegExtends(o); p != 0 && r.jitRegConstructable(p, argc) {
		return p
	}
	return 0
}

// jitRegExtends is what the class o extends, if o's constructor is the one
// a class without one has, which jitRegDerivedBase may skip; or nil.
func (r *Runtime) jitRegExtends(o Object) Object {
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.native != nil || fd.bound || fd.ctorKind != ctorDerived ||
		fd.closure.realm != r.Realm || r.objClass(o) != ClassFunction || r.objFindOwn(o, atomPrototype) < 0 || !jitRegForwardsSuper(fd.closure.reg) {
		return 0
	}
	return r.objProto(o)
}

// jitRegForwardsSuper reports whether c is the register code of the
// constructor a derived class without one has: super(...args), then the
// this it bound returned.
func jitRegForwardsSuper(c *regCode) bool {
	if c == nil || len(c.rc.Code) == 0 || c.rc.Code[0].Op() != bytecode.RSuperForward {
		return false
	}
	for _, w := range c.rc.Code[1:] {
		switch w.Op() {
		case bytecode.RLoadUndef, bytecode.RMove, bytecode.RDerivedRet, bytecode.RRet, bytecode.RNop:
		default:
			return false
		}
	}
	return true
}

// jitRegCallable reports whether native callers may call o, cl's function
// object, whose register code is rc, with argc arguments (regCallSite): a
// function a call does not throw for, which a class's constructor is.
func (r *Runtime) jitRegCallable(o Object, cl *closure, rc *regCode, argc int) bool {
	return !isClassConstructorKind(cl.fn.Kind) && r.jitRegTarget(o, cl, rc, argc)
}

// jitRegTarget reports whether native callers may call or construct with
// o, cl's function object, whose register code is rc, with argc arguments
// (jitRegCallable, jitRegConstructable).
func (r *Runtime) jitRegTarget(o Object, cl *closure, rc *regCode, argc int) bool {
	fd := r.objFn(o)
	return fd != nil && r.jitRegTargetGiven(fd, cl, rc, argc)
}

// jitRegTargetGiven is jitRegTarget of a function of data fd
// (jitRegTargetFree).
func (r *Runtime) jitRegTargetGiven(fd *funcData, cl *closure, rc *regCode, argc int) bool {
	if !r.jitRegTargetFree(fd, cl, rc) {
		return false
	}
	if rc.args && argc > abi.MaxGoArgs {
		// One that keeps its arguments is given them in its context
		// (ssa.CallSite's FrameArgs), as many as it holds: a sloppy one's
		// arguments object that aliases its parameters among them, which
		// its code makes only where nothing sees the aliasing (compile's
		// argumentsOwn).
		return false
	}
	return !r.nodeQuirks || argc <= int(rc.keep)
}

// jitRegTargetFree is jitRegTarget's checks that no argument count
// decides, of fd, o's function data (jitCallFacts' ok) -- or fd made of the
// closure alone, for a function known by its code with no object of it left:
// what its objects keep that its code needs is asked of the code too
// (bytecode.Function's NeedsScopes).
func (r *Runtime) jitRegTargetFree(fd *funcData, cl *closure, rc *regCode) bool {
	if fd.closure != cl && !jitTypedTwinOf(fd.closure, cl) || fd.bound || cl.realm != r.Realm || rc == nil || rc != cl.reg || !jitRegCalled(cl, rc) ||
		cl.fn.HasDirectEval || cl.fn.NeedsScopes {
		return false
	}
	if cc := cl.closureCode; cc == nil || cc.jitRegRefused {
		return false
	}
	if x := fd.extra; x != nil && (!fd.arrow || x.rare != nil || x.lexThisRef != nil && cl.fn.UsesThis && !x.lexThisRef.init) {
		// An arrow's this is the one it captured, or the one the derived
		// constructor's binding it shares holds once bound, which each
		// call checks (mir's arrowThis): one sharing a binding not bound
		// yet Go calls. An arrow that reads no this is any function's call.
		return false
	}
	return true
}

// regCallSite is jitRegFeedback's native call of o, cl's function object,
// whose register code is rc, at the call of the program's instruction pc,
// of argc arguments, a method's where method says (NativeCalls): through
// its link, its window made from the call's (ssa.CallSite's Window) -- or
// false for one Go makes: a callee of another realm, of a frame the call
// path makes otherwise (one that keeps its arguments, a leaf's, a class's
// constructor's, an arrow's sharing a derived constructor's this), one the
// JIT does not compile, or past the arguments a sloppy callee's frame keeps
// for f.arguments.
func (f *jitRegFeedback) regCallSite(pc int, o Object, cl *closure, rc *regCode, argc int, method bool, pool *abi.ObjectPool, parent Object, byCode, via bool) (ssa.CallSite, bool) {
	q := f.callCtx()
	return q.callSite(pc, o, cl, rc, argc, method, pool, parent, byCode, via)
}

// rpcOf is the register pc of q's program's instruction pc; of pc itself,
// a register pc, where q has no program (jitCallCtx's p): a gather's
// question of a call by its register instruction (jit_snapwalk.go).
func (q *jitCallCtx) rpcOf(pc int) int {
	if q.p == nil {
		return pc
	}
	return int(q.p.Origin[pc])
}

// instr is the register instruction of q's program's instruction pc, or of
// register pc pc where q has no program.
func (q *jitCallCtx) instr(pc int) (bytecode.RInstr, bool) {
	if q.p == nil {
		if pc < 0 || pc >= len(q.rc.Code) {
			return 0, false
		}
		return q.rc.Code[pc], true
	}
	w, _, ok := jitRegAt(q.p, q.rc, pc)
	return w, ok
}

// window is the first register of the window of the call at q's program's
// instruction pc past its function's (ssa.CallSite's Window); where q has
// no program, of the call at register pc pc, its window as the lowering
// makes it of a call's own registers (the call's A) -- not of a call it
// gives a literal's copy (RMarkLitArg), whose window is its own.
func (q *jitCallCtx) window(pc int) int {
	if q.p == nil {
		return int(q.rc.Code[pc].A()) + 1
	}
	return q.p.Code[pc].Left.Slot + 1
}

// callSite is regCallSite's, of q's source.
func (q *jitCallCtx) callSite(pc int, o Object, cl *closure, rc *regCode, argc int, method bool, pool *abi.ObjectPool, parent Object, byCode, via bool) (ssa.CallSite, bool) {
	src := q.src
	realm := src.realm()
	if via {
		// G.call(x, ...) through the realm's Function.prototype.call, a
		// method call's (ssa.CallSite's Via): G called natively with x its
		// receiver and the rest its arguments -- one that keeps its
		// arguments given them past the receiver in its context (FrameArgs,
		// mir's windowArgs) -- not an arrow reading its this, nor a
		// construction.
		if !method || argc < 1 || pool != nil || byCode || realm.callFn == 0 {
			return ssa.CallSite{}, false
		}
		facts := src.target(o, cl, rc)
		if facts.arrow && cl.fn.UsesThis || !facts.callable(cl, rc, argc-1, realm.quirks) {
			return ssa.CallSite{}, false
		}
		l := src.link(cl, rc)
		k := src.keep()
		k.links = append(k.links, l)
		k.holders = append(k.holders, o, realm.callFn)
		site := ssa.CallSite{
			Callee: uintptr(o), Closure: uintptr(unsafe.Pointer(cl)),
			Entry: uintptr(unsafe.Pointer(&l.entry)), Count: uintptr(unsafe.Pointer(&l.in)),
			Argc: argc, Method: true, Params: 2 + int(rc.params), LocalCount: int(rc.numRegs), ThisSlot: -1,
			Window: q.window(pc), Via: uintptr(realm.callFn),
			// x may be a primitive, which a sloppy G's this is coerced
			// from by Go.
			Coerce:    rc.coerceThis,
			FrameArgs: rc.args,
		}
		if cl.fn.HasTailCall {
			site.Tail, site.TailFrame = true, true
		}
		return site, true
	}
	forward, spread, iterates := false, false, false
	if w, ok := q.instr(pc); ok && (w.Op() == bytecode.RApplyArgs || w.Op() == bytecode.RCallSpread) {
		// f.apply(x, arguments) (ssa.CallSite's Forward): f's receiver x,
		// as a method call's; its arguments the frame's, as many as its
		// context holds (mir's checks), none known here -- or those of the
		// array f(...a) spreads (Spread).
		forward, method, argc = true, true, 0
		spread, iterates = w.Op() == bytecode.RCallSpread, w.X() == bytecode.RCallSpreadIterable
		if spread && legacyKept(realm.quirks, cl.fn, rc) {
			// Go's, which keeps the arguments for f.arguments
			// (regDirectLegacy): the instruction does not say them, and the
			// array may be written before they are asked for.
			return ssa.CallSite{}, false
		}
	}
	var facts jitCallFacts
	protoIndex, protoShape, rooms := -1, (*shape)(nil), (*jitRoomPools)(nil)
	if pool == nil {
		if facts = src.target(o, cl, rc); !facts.callable(cl, rc, argc, realm.quirks) {
			return ssa.CallSite{}, false
		}
	} else {
		// Its pool empty or not: run out, the code has Go fill it again
		// (ssa's GoRefill): the site is given its pool whatever it holds.
		// Refused a site for a pool its callers had just run out, a
		// construction was compiled as a call of Go, which fills no pool,
		// for good: RayTrace's IntersectionInfo's, by the hundred thousand
		// in a run, at random runs.
		c := src.construct(o, cl, pool, argc)
		if !c.ok || c.cl != cl || c.parent != parent || rc != src.reg(cl) {
			return ssa.CallSite{}, false
		}
		if !byCode {
			facts = src.target(o, cl, rc)
		}
		protoIndex, protoShape, rooms = c.protoIndex, c.protoShape, c.rooms
	}
	arrow, this := facts.arrow, cl.fn.UsesThis
	l := src.link(cl, rc)
	k := src.keep()
	k.links = append(k.links, l)
	if !byCode {
		k.holders = append(k.holders, o)
	}
	site := ssa.CallSite{
		Callee: uintptr(o), Closure: uintptr(unsafe.Pointer(cl)),
		Entry: uintptr(unsafe.Pointer(&l.entry)), Count: uintptr(unsafe.Pointer(&l.in)),
		Argc: argc, Method: method, Params: 2 + int(rc.params), LocalCount: int(rc.numRegs), ThisSlot: -1,
		Window: q.window(pc),
		// A callee that keeps its arguments -- reads arguments, has a rest
		// parameter -- is given all of them and their count in its context
		// (abi.Context's Args), which the frames Go makes of its level have
		// (jitRegPushLevel) and its arguments' reads answer from
		// (jitRegFrameOp's GoArgument).
		FrameArgs: rc.args,
		// Its function in its window's register 0 only for one that reads
		// it (jitFrameCallee); Go finds it for the frames it makes of
		// another's level (jitRegLevelCallee).
		ReadsFunction: true, // its captures lie in it
	}
	if byCode {
		// Checked by its code, its environment and its realm, not its
		// object: the closure is the callee's at run time (mir's byCode).
		// Nothing of the closure the call was learned from is the code's:
		// neither it nor its object is read, and the keep holds neither --
		// held, a function a run made had kept that run's state, through
		// what it captured, for as long as the code lived. Its register
		// code, whose address the code compares, is its function's for good
		// (jitCodeWord), which the code holds itself from its install
		// (holdFns, which says why its environment and its realm need no
		// hold).
		site.ByCode, site.Env, site.Realm = jitCodeWord(cl.fn), uintptr(cl.env), uintptr(unsafe.Pointer(cl.realm))
		site.Callee, site.Closure = 0, 0
		// One made in a construction captured its new.target
		// (jitRegTargetFree refuses it by its object).
		site.MakersNewTarget = arrow && cl.fn.UsesNewTarget
	}
	switch {
	case spread:
		site.Argc, site.Forward, site.Spread = 2, true, true
		if iterates {
			site.ArrayIter = realm.arrayIter
			if p := src.arrayProtos(); p.ok {
				// An array's holes read as undefined under the realm's
				// no-elements protector.
				site.Protos[0].Object = uintptr(p.ap)
				k.holders = append(k.holders, p.ap)
			}
		}
	case forward:
		site.Argc, site.Forward, site.Apply = 2, true, uintptr(realm.applyFn)
		k.holders = append(k.holders, realm.applyFn)
	}
	if cl.fn.HasTailCall {
		// Whether its calls of itself in tail position may give its frame
		// up (ssa.OpTailSelf), which the call writes to its context at
		// every call (abi.Context's TailFrame): a call's frame, not a
		// construction's, as the interpreter gives up one (regTailTo) -- an
		// arrow's sharing a derived constructor's this is no callee of a
		// native call (jitRegTarget).
		site.Tail, site.TailFrame = true, pool == nil && (!facts.arrow || !facts.sharesThis)
	}
	if pool != nil {
		// A construction: its receiver from the pool, made as regConstruct
		// makes one, while the function's prototype is still the object
		// the pool's are of (mir's constructGuards).
		k.pools = append(k.pools, pool)
		site.Pool, site.ProtoIndex, site.ProtoKey = uintptr(unsafe.Pointer(pool)), protoIndex, uint32(atomPrototype)
		site.Rooms = uintptr(unsafe.Pointer(rooms))
		if protoShape != nil {
			site.ProtoShape = atomic.LoadUint32(&protoShape.recordID)
			k.shapes = append(k.shapes, protoShape)
		}
		// A derived constructor's code: the pool's object its instance, its
		// this unbound until its super() binds it (ssa.CallSite's Derived);
		// a class's with no constructor of its own, run with its parent's
		// code, while o's prototype is still that parent (Parent).
		// One of a built-in makes no object, its super() the one to.
		site.Derived = cl.fn.Kind == bytecode.KindDerivedConstructor
		site.Unmade = site.Derived && !byCode && src.poolUnmade(pool)
		site.NewTarget = site.Derived || cl.fn.UsesNewTarget
		if parent != 0 {
			site.Parent = uintptr(parent)
			k.holders = append(k.holders, parent)
		}
		return site, true
	}
	// A receiver, for a callee that reads one, as the call path gives it --
	// the window's register 1 is undefined otherwise, but for a method
	// call's (mir's windowSetup).
	switch {
	case !this:
	case arrow:
		// The this it captured (regCallThis).
		site.ArrowThis = true
	case !method:
		// Undefined, or, sloppy, the global object (regCallSlow).
		site.PlainThis = true
		if rc.coerceThis {
			g := realm.global
			if g == 0 {
				return ssa.CallSite{}, false
			}
			site.Global = uintptr(g)
			k.holders = append(k.holders, g)
		}
	case rc.coerceThis:
		// A receiver to coerce is Go's (regCallObjThis).
		site.Coerce = true
	}
	if forward {
		// Its receiver the third operand (mir's windowForward), no
		// method call's.
		site.Method = false
	}
	return site, true
}

// regSuperSites are the calls jitRegFeedback's NativeCalls answers for
// register instruction w, super_call's of B arguments, at the program's
// instruction pc, of a derived constructor's code: a native call of the
// parent its code learned the super() constructs with (jitRegSuperSeen) --
// (ssa.CallSite's Super), its window made past the frame's, the instance
// its receiver -- or Go's call (ssa.GoCall's Super), on the frame, which
// binds its this, of a class that may make an arrow before a super()
// (jitRegArrowBeforeSuper), whose binding the arrow shares, or of a parent
// it learned none of.
func (f *jitRegFeedback) regSuperSites(pc int, w bytecode.RInstr) []ssa.CallSite {
	q := f.callCtx()
	return q.superSites(pc, w)
}

// superSites is regSuperSites', of q's source.
func (q *jitCallCtx) superSites(pc int, w bytecode.RInstr) []ssa.CallSite {
	argc := int(w.B())
	if q.fn.Kind != bytecode.KindDerivedConstructor || !q.p.This {
		return nil
	}
	if l, rpc := q.src.learned(), int32(q.p.Origin[pc]); l != nil && !jitRegArrowBeforeSuper(q.rc, q.fn) {
		var sites []ssa.CallSite
		for i := range l.nativeCalls {
			x := &l.nativeCalls[i]
			if x.pc != rpc || !x.super || len(sites) == jitCallTargets {
				continue
			}
			if site, ok := q.superSite(pc, x, argc); ok {
				sites = append(sites, site)
			}
		}
		if len(sites) != 0 {
			return sites
		}
	}
	if argc+1 > abi.MaxGoArgs {
		return nil
	}
	return []ssa.CallSite{{Go: ssa.GoCall, Super: true, Argc: argc, ThisSlot: -1}}
}

// superSite is the native super() at the program's instruction pc of x,
// a parent the code learned it constructs with (jitRegSuperSeen), of argc
// arguments: the parent's code -- x.obj's, checked by that object, or by
// its code where the super() met two closures of it, or, x.obj a class with
// no constructor of its own, x.parent's -- called through its link; or
// false where that code is no longer one native callers construct with.
func (q *jitCallCtx) superSite(pc int, x *jitInline, argc int) (ssa.CallSite, bool) {
	src := q.src
	// Each read once: died since it was learned, as never learned.
	xcl, obj, byCode := x.target()
	parent := x.parentClass()
	if xcl == nil || obj == 0 && !byCode || parent == 0 && x.parent.set() {
		return ssa.CallSite{}, false
	}
	skip, cl := src.superTarget(obj, xcl, argc)
	if skip != parent || cl != xcl {
		return ssa.CallSite{}, false
	}
	rc := src.reg(cl)
	l := src.link(cl, rc)
	k := src.keep()
	k.links = append(k.links, l)
	site := ssa.CallSite{
		Entry: uintptr(unsafe.Pointer(&l.entry)), Count: uintptr(unsafe.Pointer(&l.in)),
		Argc: argc, Params: 2 + int(rc.params), LocalCount: int(rc.numRegs), ThisSlot: -1,
		Window: q.p.Code[pc].Left.Slot + 1,
		Super:  true, Derived: cl.fn.Kind == bytecode.KindDerivedConstructor,
		NewTarget: cl.fn.UsesNewTarget || cl.fn.Kind == bytecode.KindDerivedConstructor,
		// A parent that keeps its arguments is given them in its context,
		// as any native callee (FrameArgs).
		FrameArgs: rc.args,
	}
	if byCode {
		// As a call's (callSite): nothing of the closure is the code's.
		site.ByCode, site.Env, site.Realm = jitCodeWord(cl.fn), uintptr(cl.env), uintptr(unsafe.Pointer(cl.realm))
		return site, true
	}
	site.Callee, site.Closure = uintptr(obj), uintptr(unsafe.Pointer(cl))
	k.holders = append(k.holders, obj)
	if parent != 0 {
		site.Parent = uintptr(parent)
		k.holders = append(k.holders, parent)
	}
	return site, true
}

// jitRegSuperTarget is the closure whose code a super() of argc arguments
// runs natively that finds its parent p (ssa.CallSite's Super), cl p's
// closure: a constructor native callers construct with -- a base one, or a
// derived one's own -- or, p a class with no constructor of its own, the
// closure of the class it extends, skip, as V8 skips a default derived
// constructor. With no p, it is of any parent whose closure is of cl's
// code: cl. nil where there is none.
func (r *Runtime) jitRegSuperTarget(p Object, cl *closure, argc int) (skip Object, _ *closure) {
	if p == 0 {
		if r.jitRegConstructorCode(cl, argc) {
			return 0, cl
		}
		return 0, nil
	}
	fd := r.objFn(p)
	if fd == nil || fd.native != nil || fd.closure == nil || r.objClass(p) != ClassFunction {
		return 0, nil
	}
	if r.jitRegConstructable(p, argc) {
		return 0, fd.closure
	}
	if q := r.jitRegDerivedBase(p, argc); q != 0 {
		return q, r.objFn(q).closure
	}
	return 0, nil
}

// jitRegConstructorCode reports whether native callers may construct with
// any closure of cl's code, environment and realm, of argc arguments, as
// jitRegConstructable says of a function's object: what it asks of the code.
func (r *Runtime) jitRegConstructorCode(cl *closure, argc int) bool {
	switch cl.fn.Kind {
	case bytecode.KindNormal, bytecode.KindConstructor, bytecode.KindDerivedConstructor:
	default:
		return false
	}
	rc, cc := cl.reg, cl.closureCode
	return cl.realm == r.Realm && rc != nil && cc != nil && !cc.jitRegRefused && jitRegCalled(cl, rc) &&
		!cl.fn.HasDirectEval && !cl.fn.NeedsScopes && (!rc.args || argc <= abi.MaxGoArgs) && (!r.nodeQuirks || argc <= int(rc.keep))
}

// jitRegArrowBeforeSuper reports whether fn, a derived constructor whose
// register code is rc, may make an arrow before a super() of its runs: an
// arrow shares the constructor's this binding, which a super() native code
// makes binds in the context (its This), not in a binding of the VM's an
// arrow made before shares. No arrow at a pc before a super()'s, and no
// jump back from one to a super(): every arrow fn makes is made once any
// super() it runs has run, Go making it then on a binding bound
// (jitBindThis), or, on a native callee's level, of the this its context
// holds (jitRegFrameOp).
func jitRegArrowBeforeSuper(rc *bytecode.RegCode, fn *bytecode.Function) bool {
	lastSuper, firstArrow := -1, len(rc.Code)
	consts := fn.Constants
	if rc.Constants != nil {
		consts = rc.Constants
	}
	for pc, w := range rc.Code {
		switch w.Op() {
		case bytecode.RSuperCall, bytecode.RSuperForward, bytecode.RSuperSpread:
			lastSuper = pc
		case bytecode.RClosureW:
			if k := int(w.BC()); k < len(consts) {
				if c := consts[k]; c.Kind == bytecode.ConstFunction && c.Fn != nil && c.Fn.Kind == bytecode.KindArrow {
					firstArrow = min(firstArrow, pc)
				}
			}
		}
	}
	if firstArrow == len(rc.Code) || lastSuper < 0 {
		return false
	}
	if firstArrow < lastSuper {
		return true
	}
	for pc, w := range rc.Code {
		for _, t := range jitcompile.RegSuccessors(rc, pc, w) {
			if pc >= firstArrow && t <= lastSuper {
				return true
			}
		}
	}
	return false
}

// jitRegSuperSeen notes the super() at register pc rpc of f's code, e's,
// that Go makes -- at a host exit, or a call of Go native code made -- the
// parent it constructs with, which native code calls from the next compile
// on (regSuperSites): by its object, or, the second closure of one code the
// super() met, by its code, as a call's function is (jitRegCallSeenOf), up
// to jitCallTargets of them. One past those, Go goes on constructing with,
// called from native code, and the super() learns no more (jitLearned's
// genericCalls) and asks nothing of a parent no super() has learned
// (closureCode's superKnown), as it is Go's at every call.
func (r *Runtime) jitRegSuperSeen(f *frame, c *regCode, e *jitRegEntry, rpc int) {
	if e == nil || e.invalid || f.callee == 0 || rpc >= len(c.rc.Code) || regAt(c.code, rpc).Op() != bytecode.RSuperCall {
		return
	}
	p := r.objProto(f.callee)
	if p == 0 {
		return
	}
	fd := r.objFn(p)
	if fd == nil || fd.closure == nil {
		return
	}
	l := e.life
	generic := l != nil && slices.Contains(l.genericCalls, int32(rpc))
	if cc := fd.closure.closureCode; generic && cc != nil && !cc.superKnown {
		return
	}
	if !generic {
		l = r.jit.regLearnedOf(r.jitRegKeyOf(f.cl))
		l.pruneTargets(r.jit)
	}
	n := 0
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if int(x.pc) != rpc || !x.super {
			continue
		}
		if x.obj.is(p) || x.byCode && x.sameCode(fd.closure) {
			// Known: a super() Go made for want of the parent's code,
			// which native callers call once it has some.
			if cl := x.closure(); cl != nil {
				r.jitRegNativeCallee(cl, cl.reg, f.cl, -1)
			}
			return
		}
		if x.learned() {
			n++
		}
	}
	if generic {
		return
	}
	skip, cl := r.jitRegSuperTarget(p, fd.closure, int(regAt(c.code, rpc).B()))
	if cl == nil || cl.reg == nil {
		return
	}
	byCode, at := false, -1
	if skip == 0 {
		byCode, at = jitLearnsByCode(f.cl, jitConstsOf(f.cl), l, int32(rpc), p, cl)
	}
	if at < 0 && n >= jitCallTargets {
		// Learned here, which asks nothing more of the next: the code, whose
		// misses are Go's calls already, is as it was.
		jitRegGenericNew(l, rpc)
		return
	}
	r.jitRegNativeCallee(cl, cl.reg, f.cl, -1)
	l.took()
	if at >= 0 {
		// Written anew, never in place, as a snapshot may hold the list.
		l.nativeCalls = jitLearnedByCode(l.nativeCalls, at, cl, cl.reg, p)
	} else {
		x := jitLearn(int32(rpc), cl, p)
		x.parent, x.super, x.byCode = jitWeakObjOf(skip), true, byCode && x.tmpl != nil
		l.nativeCalls = append(l.nativeCalls, x)
	}
	if cc := fd.closure.closureCode; cc != nil {
		cc.superKnown = true
	}
	r.jitRegReopt(f.cl, e)
}

// jitRegLevel is a native call under way whose callee runs register code,
// in context ctx: its closure cl, the callee's register code c and its
// code's entry e, its window at wb; pc the register pc it is at -- the
// call it makes, or, the innermost, where it left -- and back where it
// returns to in its caller's code, base its context's Base.
type jitRegLevel struct {
	ctx  int
	cl   *closure
	c    *regCode
	e    *jitRegEntry
	wb   int
	pc   int
	back uintptr
	base uint64
	// window and stack are its window's first slot and its operands'
	// first, as its callee's frame record names them (jitRegChain): with
	// e, its code, the level apart from its context.
	window, stack uintptr
	// this is a construction callee's receiver (construct), which the
	// construction's result is if not an object -- a derived
	// constructor's, an object always (jitDerivedResult).
	this Value
	// gen is, for the resumption of a generator a loop's step or a call of
	// next made natively, the generator, and cursor the step's, nil for a
	// call of next's (jitRegGenLevel).
	gen    *generator
	cursor *iterState
	// args are an inlined callee's call's arguments (inline), for one that
	// keeps them.
	args []Value
	// called, for a level made from its frame record (jitRegLevelOfChain,
	// jitRegNestedBeginRun), is the function its caller's call found it to
	// be, by the caller's call's state and header (jit.CalledFunctionOf),
	// or nil; class the class it constructs with, where that has no
	// constructor of its own and called is the one it extends
	// (jit.ConstructedOf). Of an inlined callee's level, called is the
	// function its caller's call called (jitInlineCallee), or 0.
	called, class Object
	// construct marks a construction's callee; inline marks an inlined
	// callee's level; records marks a level made from its frame record.
	construct, inline, records bool
	// through marks, WithNodeQuirks, the level of a function called through
	// Function.prototype.call whose f.arguments is to count one argument
	// less than the call's instruction (regFrameThrough).
	through bool
}

// jitRegConstructs marks l, the level whose caller's code c makes the call
// at register pc rpc, a construction's where that is new_w or super_call:
// its receiver the one the call wrote to its window's register 1 (mir's
// call setup and windowSuper), as an inlined construction's is -- not the
// context's This, the run's, every level's, which a construction the level
// made natively since writes over: read there, the frame Go made of the
// level at an exit after one had the nested construction's instance as
// its result.
// A plain call's level has its function written to its window's register 0
// (jitRegLevelCallee). Its receiver, register 1, is the one native code
// wrote there, which Go leaves as it is: the plain call's -- undefined, the
// global object, an arrow's captured this (mir's windowSetup and
// genWindowSetup write it for every callee) -- or, deep in the stack, the one
// a call in tail position gave the frame since (mir's tailSelf and
// windowTailJump), a method's receiver. Written over with the plain call's,
// as an inlined callee's is (jitRegPlainReceiver), the frame Go made of the
// level at an exit after such a call had lost the method's receiver: in
// Babel's parser, the closure allowInAnd calls plainly calls
// r.parseExpressionBase(t) in tail position, and parseExpressionBase, its
// code left at a call, went on in the interpreter with this undefined.
//
// One called through Function.prototype.call, as the state of the call says
// (abi.CallState's Through), whose f.arguments reads the call's count is
// marked too (jitRegLevel's through).
func (r *Runtime) jitRegConstructs(l *jitRegLevel, c *regCode, rpc int, through bool) {
	l.through = through && legacyKept(r.nodeQuirks, l.cl.fn, l.c)
	if rpc >= len(c.rc.Code) {
		return
	}
	switch regAt(c.code, rpc).Op() {
	case bytecode.RNewW, bytecode.RSuperCall:
		l.construct = true
		if l.wb+1 < len(r.stack) {
			l.this = r.stack[l.wb+1]
		}
	}
}

// jitRegLevelCallee is the function object of l's level, a native call's
// callee, which it writes to its window's register 0 where the call left it
// out (ssa.CallSite's ReadsFunction): the function its call's checks found
// (jitCalledObject), if its closure is the one running -- not where the
// callee's own call in tail position gave its frame to another, whose call
// wrote it. Otherwise, or for a generator's resumption, the window's. An
// inlined callee's is the one its caller's call called (jitInlineCallee),
// and none where that is not known: its window's register 0, which inlined
// code writes only where the callee reads it, may hold another function or
// a value left there.
func (r *Runtime) jitRegLevelCallee(l *jitRegLevel) Object {
	if l.inline {
		if l.called != 0 {
			r.stack[l.wb] = Obj(l.called)
		}
		return l.called
	}
	// The window's register 0 has it, whichever of its template's functions it
	// is: the callee's entry found its captured bindings by it (mir's
	// functionAt), its caller's call or the one in tail position since having
	// written it.
	var callee Object
	if v := r.stack[l.wb]; v.IsObject() && r.runsClosure(v.Object(), l.cl) {
		callee = v.Object()
	}
	if o := l.called; o != 0 && callee == 0 && l.gen == nil && r.runsClosure(o, l.cl) {
		r.stack[l.wb] = Obj(o)
		return o
	}
	if l.gen == nil && !l.records && l.ctx > 0 && l.ctx-1 < len(r.jit.ssaCtxs) {
		c := r.jit.ssaCtxs[r.jit.callerCtxOf(l.ctx)]
		held, word := jit.CalledFunction(c)
		if o := r.jitCalledObject(held, word, l.cl); o != 0 && (callee == 0 || o == callee) {
			l.class = Object(jit.Constructed(c))
			r.stack[l.wb] = Obj(o)
			return o
		}
	}
	if v := r.stack[l.wb]; v.IsObject() {
		return v.Object()
	}
	return 0
}

// jitRegPlainReceiver writes to register 1 of the window at wb, a frame of
// closure cl that callee, its function object, is called by a plain call
// in, the receiver the interpreter's call gives it (regCallKind):
// undefined, the global object for a sloppy callee, an arrow's captured
// this. A callee inlined holds it only where the callee reads it
// (ssa.InlineSite's ThisCell), and the frame Go makes of the level reads it
// for a stack trace: left as the window held it, the trace named the frame
// a method of whatever was there, "String.boom". A native callee's level
// has the one its call wrote (jitRegConstructs).
func (r *Runtime) jitRegPlainReceiver(callee Object, cl *closure, wb int) {
	if callee == 0 || cl == nil || cl.reg == nil {
		return
	}
	fd := r.objFn(callee)
	if fd == nil || fd.closure != cl {
		return
	}
	this := Undefined
	if fd.arrow {
		x := fd.extra
		if x == nil || x.lexThisRef != nil {
			return
		}
		this = r.arrowThis(callee)
	} else if cl.reg.coerceThis {
		this = r.globalThis
	}
	r.stack[wb+1] = this
}

// jitRegForwardReceiver writes to register 1 of the window at wb, a frame
// of closure cl that f.apply(x, arguments) calls with its caller's
// arguments (ssa.InlineSite's Forward), the receiver the interpreter's
// apply gives it: x, or, for a sloppy callee, the global object for null
// or undefined and x's wrapper for a primitive. Inlined, the callee's
// register 1 is written only where it reads it, as for a plain call's
// (jitRegPlainReceiver): left as the window held it, the frame Go made
// of the level at an exit inside it was named in a stack trace as a
// method of whatever was there, "Number.tThrow".
func (r *Runtime) jitRegForwardReceiver(cl *closure, wb int, this Value) {
	if cl == nil || cl.reg == nil {
		return
	}
	if cl.reg.coerceThis && !this.IsObject() {
		if this.IsNullish() {
			this = r.globalThis
		} else if o, err := r.toObject(this); err == nil {
			this = Obj(o)
		}
	}
	r.stack[wb+1] = this
}

// jitRegLevelAt fills l from the native call running in context i,
// its code pinned (jitRegEntry's levels), or false where it is none of
// register code's. Its code is the one its context names (abi.Context's
// Code, jitRegCodeNamed), which the code's entry stored as the call made
// its frame: found in one load, exactly the code the level runs, as V8's
// frame says what runs in it -- not its function's code now, asked of its
// template, the realm and the cache, and, for code the cache had let go of
// while the call ran it, guessed among the retired by where its callee
// returns. A context that is no native call's, or names no code of its, is
// a breach (jitRegLevelCode), a level Go does not know: none is found, and
// what asked ends there, never with a frame of a guessed code.
func (r *Runtime) jitRegLevelAt(i int, l *jitRegLevel) bool {
	s := r.jit
	c := s.ssaCtxs[i]
	e := r.jitRegLevelCode(c)
	if e == nil || e.code == nil || e.p == nil {
		return false
	}
	cl := r.jitCtxClosure(c)
	if cl == nil || cl.reg == nil {
		return false
	}
	if h := r.jitTest.levelFound; h != nil {
		h(r, i, e)
	}
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkLevel)
	}
	e.levels++
	s.regLevelsFound++
	*l = jitRegLevel{ctx: i, cl: cl, c: cl.reg, e: e, wb: int(jitLevelOf(c).Base()), back: *r.jitCallBack(c), base: jitLevelOf(c).Base(),
		window: uintptr(jitLevelOf(c).Locals()), stack: uintptr(jitLevelOf(c).Stack())}
	if cl.fn.Generator {
		r.jitRegGenLevel(l, c)
	}
	return true
}

// jitRegLevelOfChain fills l with the level x, as its callee's frame
// record names it (jitRegChain), with no context of its own: its code the
// record's, its window and operands' first the record's, its closure its
// header's (jitLevelHeader), the function its caller's call found it to be
// by that call's state at the caller's operands' first, callerStack
// (jit.CalledFunctionOf). A generator's resumption is found by its
// context still (jitRegLevelAt). False where the record names no code Go
// runs a frame of.
func (r *Runtime) jitRegLevelOfChain(x *jitChainLevel, callerStack uintptr, l *jitRegLevel) bool {
	s := r.jit
	e := x.e
	if e == nil || e.code == nil || e.p == nil {
		return false
	}
	wb, ok := r.jitStackIndex(x.window)
	if !ok || wb < bytecode.RFrameRecRegs {
		return false
	}
	*l = jitRegLevel{ctx: x.ctx, e: e, wb: wb, base: uint64(wb), back: uintptr(jitSlotWord(&r.stack[wb-bytecode.RFrameRecRegs])), window: x.window, stack: x.stack, records: true}
	p := r.jitLevelHeader(l, abi.LevelClosure)
	if p == nil {
		return false
	}
	cl := *(**closure)(unsafe.Pointer(p))
	if cl == nil || cl.reg == nil {
		return false
	}
	if cl.fn.Generator {
		return r.jitRegLevelAt(x.ctx, l)
	}
	l.cl, l.c = cl, cl.reg
	if ci, ok := r.jitStackIndex(callerStack); ok && x.callerSt != nil {
		held, word := jit.CalledFunctionOf(x.callerSt, unsafe.Pointer(&r.stack[ci]))
		l.called = r.jitCalledObject(held, word, cl)
		l.class = Object(jit.ConstructedOf(x.callerSt, unsafe.Pointer(&r.stack[ci])))
	}
	if h := r.jitTest.levelFound; h != nil {
		h(r, x.ctx, e)
	}
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkLevel)
	}
	e.levels++
	s.regLevelsFound++
	return true
}

// jitRegPushLevel makes the VM's frame of a level, as regEnterW makes a
// call's: its function, its window, its pc, its new.target undefined.
func (r *Runtime) jitRegPushLevel(l *jitRegLevel, pc uint32) *frame {
	if l.gen != nil {
		// A generator's resumption: the frame of the realm's next that
		// resumed it below its own, as regGenStep makes them.
		r.jitPushGenNext(l.gen)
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
	f.cl = l.cl
	f.callee = r.jitRegLevelCallee(l)
	if o := f.callee; o != 0 {
		if fd := r.objFn(o); fd != nil && fd.arrow && fd.extra != nil && fd.extra.lexThisRef == nil {
			// An arrow's receiver is the this it captured, as the
			// interpreter's call gives it (regCallThis): an arrow that
			// reads none, called natively by Function.prototype.call
			// (ssa.CallSite's Via) or as an accessor (accessorOf), had
			// the call's receiver in its
			// register 1, which no code of its reads -- a stack trace's
			// CallSite's getThis does, of a sloppy one. One that reads
			// its this has it there already.
			r.stack[l.wb+1] = r.arrowThis(o)
		}
	}
	f.base = l.wb + int(l.c.locals)
	f.pc = pc
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
	if f.thisRef != nil || f.withScopes != nil || f.evalVars != 0 || f.native != "" || f.args != nil {
		regClearFrame(f)
	}
	f.newTarget = Undefined
	if l.construct {
		// Its new.target, which the construction wrote to its context --
		// a super()'s, the one it was given (mir's windowSuper) -- and a
		// derived constructor's frame as runFD makes it: its function,
		// its instance and its this binding, bound if its super() bound
		// it (jitDerivedFrame).
		if l.inline {
			// Inlined at its construction, of the function in its window.
			if f.callee != 0 {
				f.newTarget = Obj(f.callee)
			}
		} else {
			// Read by the level itself (jitLevelHeader): its code's
			// frame layout at its operands' first.
			h := r.jitLevelHeaders(l)
			if p := h.at(r, abi.LevelNewTarget); p != nil && *p != 0 {
				f.newTarget = Obj(Object(*p))
			} else if l.class != 0 {
				f.newTarget = Obj(l.class)
			} else if f.callee != 0 {
				f.newTarget = Obj(f.callee)
			}
			if l.cl.fn.Kind == bytecode.KindDerivedConstructor {
				r.jitDerivedFrame(f, l, h)
			}
		}
	}
	if l.c.args {
		// The arguments its native call gave its context (ssa.CallSite's
		// FrameArgs), as regEnterW keeps a call's.
		if l.inline {
			f.args = l.args
		} else if args, ok := r.jitLevelArgs(l); ok {
			// Its frame's argument area, found by the level itself.
			f.args = append([]Value(nil), args...)
		} else {
			f.args = r.jitCtxArgs(r.jit.ssaCtxs[l.ctx])
		}
		p := int(l.c.params)
		f.locals = r.stack[l.wb+2 : l.wb+2+p : l.wb+2+p]
	}
	f.regKind = regFrameEnter
	if l.through {
		f.regKind = regFrameThrough
	}
	if l.gen != nil {
		// Its this, function and arguments the generator's, as regGenRun
		// makes a resumption's frame.
		r.jitRegGenFill(f, l)
	}
	if h := r.jitTest.levelFrame; h != nil {
		h(f, l.construct)
	}
	if h := r.jitTest.levelReadCheck; h != nil && !l.inline {
		h(r, *l)
	}
	return f
}

// jitCtxArgs is a copy of the arguments of the level in context c, which
// a native call of a function that keeps its arguments gave it
// (jitContextArgs).
func (r *Runtime) jitCtxArgs(c *abi.Context) []Value {
	return append([]Value(nil), r.jitContextArgs(c)...)
}

// jitRegPopLevel ends a level's frame f, as regEnterW ends a call's: what
// closures captured of it closed, the VM's stack's top back at its window
// -- a generator's resumption's, the frame of the next below it too.
func (r *Runtime) jitRegPopLevel(f *frame, wb int, gen bool) {
	f.regKind = 0
	if len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
	}
	if f.thisRef != nil && f.cl.reg != nil {
		regEndThisRef(f, f.cl.reg)
	}
	r.frameDepth--
	if gen {
		r.frameDepth--
	}
	r.stackTop = wb
}

// jitRegRootOf is the context of the run of register code whose native
// calls run in the contexts up to idx, or -1 where there is none: the run
// whose native code runs now (jitState's regRunAt), as calls of Go come
// only from it, its native callees' levels between -- asked at each call
// of Go from a native callee's code, it walks none of them.
func (r *Runtime) jitRegRootOf(idx int) int {
	s := r.jit
	root := s.regRunAt - 1
	if root < 0 || root >= idx || idx >= len(s.ssaCtxs) || jitLevelOf(s.ssaCtxs[root]).Live() != 0 || r.jitViewsTop(root) <= root || root >= len(s.regRuns) || s.regRuns[root].f == nil {
		return -1
	}
	return root
}

// jitRegGoCallNested is jitRegGoCall for a native callee's code, in context
// idx, of the run in context root: the calling level is given the VM's
// frame while the call runs -- its function, its window, past the call it
// makes -- and the call is made on it, its code pinned meanwhile; the
// levels between the run's and it have no frames of the VM's until one of
// them is read (jitLazyLevels): a stack trace, a function's caller. Room is
// left for them below the calling level's, so that the depth of calls is
// what it would be, and their code is held by the contexts they run in,
// which the cache asks before it compiles any again or closes it
// (regLevelsOf). Making and pinning every level's frame at each call had
// cost a call of Go from deep in a recursion of native calls work for each
// level: EarleyBoyer's, two dozen levels deep, about a fifth of its time.
// Levels a generator's resumption is among, which has two frames, are given
// theirs now (jitRegGoCallLevels). A call that threw, or after
// which the level's code is invalid, Go finishes at the exit native code
// then takes (regPending), once the callee levels have left native code
// (jitRegUnwind).
func (r *Runtime) jitRegGoCallNested(ctx *abi.Context, idx, root int) bool {
	s := r.jit
	if idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return false
	}
	s.regNestedCalls++
	depth := r.jitHeaderWord(ctx, abi.LevelDepth)
	if r.jitRegGensIn(root, idx, depth) {
		return r.jitRegGoCallLevels(ctx, idx, root)
	}
	var n jitNestedCall
	if !r.jitRegNestedBeginAt(idx, root, depth, &n) {
		return false
	}
	l, f := &n.l, n.f // gcroot: only its code is read after the call
	// A native callee's call of Go, judged (jitRegCalleeProfit), the next
	// one's work counted from it.
	cpc := int(ctx.ExitPC)
	if r.jitRegDeepTail(ctx, l.c, cpc) {
		r.jitRegNestedEnd(&n, root)
		return false
	}
	learned := r.jitRegGoLearned(l.e, l.c, ctx, cpc)
	r.jitRegCalleeProfitOf(l.e, cpc, learned)
	ok := r.jitRegGoCallOnLearned(ctx, idx, &jitRegRun{f: f, c: l.c, e: l.e, wb: l.wb, own: -1, root: root}, learned)
	s.regGoMark = jitRegGoMark{serial: uint64(l.e.serial), stretch: s.entries, rpc: cpc}
	r.jitRegRunOn(root, false, cpc)
	r.jitRegNestedEnd(&n, root)
	return ok
}

// jitNestedCall is what a call of Go from a native callee's code made of
// the levels below it for the call (jitRegNestedBegin): the calling level
// and its frame, the frame depth before, the levels put off past it, and
// the next free context and the stack's top before, which its end puts
// back (jitRegNestedEnd).
type jitNestedCall struct {
	l                                    jitRegLevel
	f                                    *frame
	root, depthBefore, lazy, ctxTop, top int
}

// jitRegNestedBegin is the start of jitRegGoCallNested, for the level in
// context idx of the run in context root, at the runtime's frame depth:
// the level's caller's call read for a construction's, the room of the
// levels between the run's and it left at the depths past (jitLazyLevels),
// its frame made at its own, its code pinned, the next free context past
// it -- or false, nothing made, where its caller's call or its code is not
// found. The frames the handlers run for its call by them (jitIn) are
// made past the same depth, which Go's end of such a call makes its frame
// at too (jitInEnd).
func (r *Runtime) jitRegNestedBegin(idx, root int, n *jitNestedCall) bool {
	return r.jitRegNestedBeginAt(idx, root, r.jitHeaderWord(r.jit.ssaCtxs[idx], abi.LevelDepth), n)
}

// jitRegNestedBeginAt is jitRegNestedBegin where the level's depth word is
// known, depth.
func (r *Runtime) jitRegNestedBeginAt(idx, root int, depth uint64, n *jitNestedCall) bool {
	s := r.jit
	run := &s.regRuns[root]
	rpc, _ := jit.CallPC(s.ssaCtxs[root])
	// Its caller's call, which says whether it is a construction's: its
	// code's, or, made from a callee it inlined, the innermost inlined
	// frame's (jitRegCallSite).
	ci := s.callerCtxOf(idx)
	caller, at := r.jitRegCallSite(root, run.c)
	if ci > root {
		cc := s.ssaCtxs[ci]
		cl := r.jitCtxClosure(cc)
		if cl == nil || cl.reg == nil {
			return false
		}
		caller, at = r.jitRegCallSite(ci, cl.reg)
	}
	if caller == nil {
		return false
	}
	if !r.jitRegLevelAt(idx, &n.l) {
		return false
	}
	run.f.pc = uint32(rpc) + 1
	r.jitRegConstructs(&n.l, caller, at, jit.CalledThrough(s.ssaCtxs[ci]))
	loop, arr := uint64(0), Undefined
	if s.jitInLoopBelow(idx) != 0 {
		loop = r.jitHeaderWord(s.ssaCtxs[ci], abi.LevelLoop)
		arr = r.jitRegLoopArrayIn(ci, loop)
	}
	r.jitRegNestedEnter(idx, root, n, depth, loop, arr)
	return true
}

// jitRegNestedEnter is the rest of jitRegNestedBegin, of the level n.l in
// context idx -- its view's, or, at a call of Go made with no view of it,
// the one its view would take (jitRegNestedBeginRun) -- whose depth word
// is depth, and, its caller a built-in loop's callback, loop that loop's
// header word and arr its array (jitRegLoopArray), else 0.
func (r *Runtime) jitRegNestedEnter(idx, root int, n *jitNestedCall, depth, loop uint64, arr Value) {
	s := r.jit
	depthBefore := r.frameDepth
	below := 0
	if loop != 0 {
		below = 1
	}
	// The levels between the run's and this one, put off, and the frames
	// they make: each level's, and those of the inlined frames its call is
	// made from -- this level's depth (abi.LevelDepth) past the run's,
	// less its own frame and a built-in loop's below it.
	lazy, frames := idx-root-1, idx-root-1
	if depth != 0 {
		frames = int(abi.DepthOf(depth)) - depthBefore - 1 - below
	}
	if frames != 0 {
		r.jitFrameBlocks(depthBefore + frames)
		r.frameDepth = depthBefore + frames
	}
	// A loop's callback calling Go, its caller the run's frame or a
	// level whose frame is put off: the built-in's frame below its own,
	// as at an exit (jitRegLoopCallee) -- a stack trace a callback called
	// natively took had left "at Array.forEach" out. It goes with the
	// depth below, which jitIn's native rebinding counts it in by the same
	// test (jitInLoopBelow), which the level's depth word counts too.
	if loop != 0 {
		r.jitRegPushLoopFrame(loop, arr)
	}
	f := r.jitRegPushLevel(&n.l, 0)
	if frames != 0 {
		// Put off: the levels' frames and those of the inlined frames
		// their calls are made from -- the run's own call's among them,
		// with no level past it but this one's (jitRegMakeLazy).
		s.jitPushLazy(jitLazyLevels{root: root, idx: idx, depth: depthBefore, end: depthBefore + frames})
		r.jitLazyTop = depthBefore + frames
		s.lazyCalls++
		s.regLazyLevelsPut += uint64(lazy)
	}
	n.f, n.root, n.depthBefore, n.lazy = f, root, depthBefore, frames
	n.ctxTop, n.top = s.ctxTop, r.stackTop
	s.ctxTop = max(n.ctxTop, idx+1)
}

// jitRegNestedEnd is the end of jitRegGoCallNested, as the call made from
// the level n began (jitRegNestedBegin) is done: the next free context
// and the frame depth put back, the level's frame ended and the levels
// put off with it, its code let go of -- gone on in natively, or unwound
// by Go at the exit it leaves at.
func (r *Runtime) jitRegNestedEnd(n *jitNestedCall, root int) {
	r.jitRegNestedEndPin(n, root, true)
}

// jitRegNestedEndPin is jitRegNestedEnd, the levels' code pinned to the
// run in context root and the entries retired meanwhile closed only where
// pin says the call ends. jitInMakeFrames ends a call it began only to
// make Go's frames of a jitIn call under way, which may be an outer run's
// while an inner run has pinned code of its own past it on goPinned:
// pinned there, the outer run's code would lie past the inner run's, and
// the inner run's unpinning, which cuts goPinned back to where its own
// began, would leave the outer run's mark past goPinned's end. Its levels
// stay in use until the call ends as long as the call is under way
// (regCalled), and the call's end pins them in the order the
// runs end (jitRegGoCallNested, jitInEnd).
func (r *Runtime) jitRegNestedEndPin(n *jitNestedCall, root int, pin bool) {
	s := r.jit
	s.ctxTop = n.ctxTop
	r.jitRegPopLevel(n.f, n.l.wb, false)
	if n.lazy != 0 {
		r.jitRegLazyDonePin(pin)
	}
	r.frameDepth = n.depthBefore
	r.stackTop = n.top
	if n.top > r.stackHigh {
		r.stackHigh = n.top
	}
	if !pin || r.jitRegLevelKept(root, n.l.e) {
		n.l.e.levels--
	} else {
		r.jitRegLevelRelease(root, n.l.e)
	}
}

// jitRegGensIn reports whether a level of the native calls past the run
// in context root, up to the level in context idx, is a generator's
// resumption (jitRegGenLevel), which has a frame of its next's below its
// own and its registers, and so where its record lies, elsewhere than its
// window: as the level's own depth word, depth, says (abi.DepthGens), which
// native code made from its caller's, with no walk of the levels. The
// verifier's build holds the word to the kind of the level's function and
// its caller's word (verifyGens).
func (r *Runtime) jitRegGensIn(root, idx int, depth uint64) bool {
	if verifyWindows {
		r.verifyGens(root, idx, depth)
	}
	if r.jitTest.levelsCheck != nil {
		r.jitRegGensTold(root, idx, depth)
	}
	return depth&abi.DepthGens != 0
}

// jitRegGensTold tells the tests' levelsCheck what jitRegGensIn answers,
// out of line: asked at every call of Go of a native callee's.
//
//go:noinline
func (r *Runtime) jitRegGensTold(root, idx int, depth uint64) {
	r.jitTest.levelsCheck(r, jitLevelsGens, root, idx, nil, jitBoolCount(depth&abi.DepthGens != 0))
}

// jitBoolCount is b as a count, 1 or 0, for levelsCheck.
func jitBoolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

// jitRegGoCallLevels is jitRegGoCallNested where a generator's resumption
// is among the levels: each level from the run's on is given the VM's
// frame while the call runs, a generator's its next's below it, as the
// interpreter's frames are during a call, and every level's code is pinned
// meanwhile.
func (r *Runtime) jitRegGoCallLevels(ctx *abi.Context, idx, root int) bool {
	s := r.jit
	// Its levels and their frames on the state's stacks of them, past an
	// enclosing call's: a call of Go deep in a recursion of native calls,
	// past eight levels, had allocated both.
	lbase, fbase := len(s.regNestLevels), len(s.regNestFrames)
	ok := true
	if h := r.jitTest.walkCheck; h != nil {
		// The whole walk, once: each level's own below (walkLevel).
		h(r, jitWalkLevel)
	}
	for i := s.calleeCtxOf(root); i <= idx; i = s.calleeCtxOf(i) {
		var l jitRegLevel
		s.walkLevel = i + 1
		found := r.jitRegLevelAt(i, &l)
		s.walkLevel = 0
		if !found {
			ok = false
			break
		}
		s.regNestLevels = append(s.regNestLevels, l)
	}
	levels := s.regNestLevels[lbase:]
	if ok {
		run := s.regRuns[root]
		rpc, _ := jit.CallPC(s.ssaCtxs[root])
		run.f.pc = uint32(rpc) + 1
		// Each level's caller's call: its code's, or the innermost inlined
		// frame's it is made from (jitRegCallSite).
		caller, at := r.jitRegCallSite(root, run.c)
		through := jit.CalledThrough(s.ssaCtxs[root])
		for k := range levels {
			l := &levels[k]
			if caller != nil {
				r.jitRegConstructs(l, caller, at, through)
			}
			if k < len(levels)-1 {
				caller, at = r.jitRegCallSite(l.ctx, l.c)
				through = jit.CalledThrough(s.ssaCtxs[l.ctx])
			}
		}
		// The frames of the inlined frames each level's call is made from,
		// below it (jitRegCallFrames), or of the built-in whose loop calls
		// it, shownN[k] of them below level k's.
		var shown []*frame
		shownN := make([]int, len(levels))
		for k := range levels {
			l := &levels[k]
			before := len(shown)
			if k == 0 {
				shown = r.jitRegCallFrames(root, run.c, shown)
			} else {
				shown = r.jitRegCallFrames(levels[k-1].ctx, levels[k-1].c, shown)
			}
			// A built-in loop's callback, called from no inlined frame: the
			// built-in's frame below the level's, as native code counted it
			// in the depths of the levels past it (abi.LevelDepth).
			if ci := s.callerCtxOf(l.ctx); s.jitInLoopBelow(l.ctx) != 0 {
				loop := r.jitHeaderWord(s.ssaCtxs[ci], abi.LevelLoop)
				shown = append(shown, r.jitRegPushLoopFrame(loop, r.jitRegLoopArrayIn(ci, loop)))
			}
			shownN[k] = len(shown) - before
			pc := uint32(0)
			if k < len(levels)-1 {
				rpc, _ := jit.CallPC(s.ssaCtxs[l.ctx])
				pc = uint32(rpc) + 1
			}
			s.regNestFrames = append(s.regNestFrames, r.jitRegPushLevel(l, pc))
		}
		if jitLevelsMadeCheck != nil {
			jitLevelsMadeCheck(r, idx, root)
		}
		frames := s.regNestFrames[fbase:]
		ctxTop := s.ctxTop
		s.ctxTop = max(ctxTop, idx+1)
		last := &levels[len(levels)-1]
		top := r.stackTop
		// A native callee's call of Go, judged (jitRegCalleeProfit), the
		// next one's work counted from it.
		cpc := int(ctx.ExitPC)
		learned := r.jitRegGoLearned(last.e, last.c, ctx, cpc)
		r.jitRegCalleeProfitOf(last.e, cpc, learned)
		ok = r.jitRegGoCallOn(ctx, idx, &jitRegRun{f: frames[len(frames)-1], c: last.c, e: last.e, wb: last.wb, own: -1, root: root})
		s.regGoMark = jitRegGoMark{serial: uint64(last.e.serial), stretch: s.entries, rpc: cpc}
		r.jitRegRunOn(root, false, cpc)
		s.ctxTop = ctxTop
		for k := len(frames) - 1; k >= 0; k-- {
			r.jitRegPopLevel(frames[k], levels[k].wb, levels[k].gen != nil)
			shown = r.jitRegPopShown(shown, shownN[k])
		}
		r.stackTop = top
		if top > r.stackHigh {
			r.stackHigh = top
		}
	}
	for k := range levels {
		// Gone on in natively once the call is done, or unwound by Go at
		// the exit it leaves at.
		if e := levels[k].e; r.jitRegLevelKept(root, e) {
			e.levels--
		} else {
			r.jitRegLevelRelease(root, e)
		}
	}
	clear(s.regNestLevels[lbase:])
	clear(s.regNestFrames[fbase:])
	s.regNestLevels, s.regNestFrames = s.regNestLevels[:lbase], s.regNestFrames[:fbase]
	return ok
}

// jitRegMakeLazy makes the frames of the levels lz, a call of Go from a
// native callee's code, put off (jitLazyLevels), at the depth it left room
// at, as jitRegGoCallLevels would have made them: each level's code found
// in the realm the call was made in and pinned, until the call is done
// (jitRegLazyDone). A level whose code Go does not find -- which the cache
// keeps while the contexts hold it (regLevelsOf) -- is the room of a frame
// of no function's, which a stack trace passes over.
func (r *Runtime) jitRegMakeLazy(lz *jitLazyLevels) {
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkTrace)
	}
	s := r.jit
	ctxs := s.ssaCtxs
	lz.from = len(s.regLazyLevels)
	s.regLazyMade++
	realm := r.Realm
	r.Realm = r.jitLazyRealm(lz)
	run := s.regRuns[lz.root]
	i, c := lz.root, run.c
	// The levels by their frame records (jitRegChain), each one's context
	// its caller's next but for the inlined frames' between: each level,
	// the call it makes, and the inlined frames that call is made from,
	// read from the records -- its code, window and operands' first, and
	// the state its callee's record names (callerSt) -- with no context of
	// its own.
	chain := r.jitRegChain(lz.root, s.chainScratch[:0])
	// The scratch is this chain's while its levels are made: a count of
	// levels they make meanwhile (regLevelsIn) takes one of its own rather
	// than writing over the chain read here.
	s.chainScratch = nil
	var held func(jitHeldDone)
	if h := jitHeldSlots; h != nil {
		held = h(r, lz.root, chain)
	}
	// The call level i makes: the state its callee's record names, made
	// at i's window and operands' first.
	var st *abi.CallState
	var win, stk uintptr
	if len(chain) != 0 {
		st, win, stk = chain[0].callerSt, chain[0].callerWindow, chain[0].callerStack
	}
	runCtx := ctxs[lz.root]
	// The code of level i's, the run's first.
	ce := run.e
	for k := 0; ; k++ {
		// The inlined frames i's call is made from, one in each context
		// between it and its callee's: frames of no level's code of their
		// own, kept with the levels'.
		n := len(s.regLazyFrames)
		var caller *regCode
		at, through := 0, false
		if st != nil {
			through = st.Through
			s.regLazyFrames = r.jitRegCallFramesOf(runCtx, st, win, stk, c, s.regLazyFrames)
			if c != nil {
				caller, at = r.jitRegCallSiteOf(st, stk, c)
			}
		} else {
			through = jit.CalledThrough(ctxs[i])
			s.regLazyFrames = r.jitRegCallFrames(i, c, s.regLazyFrames)
			if c != nil {
				caller, at = r.jitRegCallSite(i, c)
			}
		}
		j := lz.idx
		var x *jitChainLevel
		if k < len(chain) {
			x = &chain[k]
			j = x.ctx
		}
		if r.jitTest.chainCheck != nil && min(s.calleeCtxOf(i), lz.idx) != min(j, lz.idx) {
			panic("vm: a put-off level's frames: the records and the contexts name another callee")
		}
		for len(s.regLazyFrames)-n < min(j, lz.idx)-i-1 {
			f := r.pushFrame()
			*f = frame{openUpvalues: f.openUpvalues[:0], handlers: f.handlers[:0]}
			s.regLazyFrames = append(s.regLazyFrames, f)
		}
		for len(s.regLazyLevels) < len(s.regLazyFrames) {
			s.regLazyLevels = append(s.regLazyLevels, jitRegLevel{})
		}
		if j >= lz.idx {
			if lz.top {
				r.jitRegMakeTop(lz)
			}
			break
		}
		// The state of the call j makes, which its callee's record names:
		// the next level's, or the top's (lz.idx), the last of the chain.
		var next *abi.CallState
		if k+1 < len(chain) {
			next = chain[k+1].callerSt
		}
		var l jitRegLevel
		s.walkLevel = j + 1
		found := r.jitRegLevelOfChain(x, stk, &l)
		s.walkLevel = 0
		var p uint64
		if next != nil {
			p = uint64(next.PC)
		} else {
			p, _ = jit.CallPC(ctxs[j])
		}
		if h := r.jitTest.lazyLevelCheck; h != nil {
			h(r, j, l, found, p)
		}
		if !found {
			f := r.pushFrame()
			*f = frame{openUpvalues: f.openUpvalues[:0], handlers: f.handlers[:0]}
			i, c, ce = j, nil, nil
			st, win, stk = next, x.window, x.stack
			continue
		}
		if caller != nil {
			r.jitRegConstructs(&l, caller, at, through)
		}
		// A built-in loop's callback, called by i's code from no inlined
		// frame: the built-in's frame below the level's, as the call of Go
		// that put them off counted it in the depth it left room to
		// (jitRegNestedEnter, jitInLoopBelow) and as an exit makes it
		// (jitRegLoopCallee).
		if loop := r.jitRegCallerLoop(ce, st, stk, i, j); loop != 0 {
			arr := Undefined
			if st != nil {
				arr = r.jitRegLoopArray(runCtx, st, win, stk, loop)
			} else {
				arr = r.jitRegLoopArrayIn(i, loop)
			}
			s.regLazyLevels = append(s.regLazyLevels, jitRegLevel{})
			s.regLazyFrames = append(s.regLazyFrames, r.jitRegPushLoopFrame(loop, arr))
		}
		f := r.jitRegPushLevel(&l, uint32(p)+1)
		s.regLazyLevels = append(s.regLazyLevels, l)
		s.regLazyFrames = append(s.regLazyFrames, f)
		i, c, ce = j, l.c, l.e
		st, win, stk = next, x.window, x.stack
	}
	r.Realm = realm
	if held != nil {
		held(jitHeldDone{})
	}
	// Back to the scratch, holding no level's entry or state.
	clear(chain)
	s.chainScratch = chain[:0]
	if jitLazyMadeCheck != nil {
		jitLazyMadeCheck(r, lz)
	}
}

// jitLazyMadeCheck, which internal/vm's tests set
// (jit_lazymade_check_test.go) and production code leaves nil, is told
// of each set of levels whose frames jitRegMakeLazy made, the depth then
// past the frames made: what the call of Go that put them off counted
// (jitRegNestedEnter, jitRegBuiltinPutOffMade) and what was made differ
// -- a frame left out or one too many, each frame above it one place off
// -- fails every test that reaches it.
var jitLazyMadeCheck func(r *Runtime, lz *jitLazyLevels)

// jitHeldSlots, which internal/vm's tests set (jit_heldslots_test.go) and
// production code leaves nil, is given a run's context and the levels of its
// native calls Go is about to make frames of while the code below each runs
// still (jitRegUnwindLevelsTo, jitRegMakeLazy), and its answer is called
// once they are made: no frame is made of a slot whose value that code keeps
// elsewhere (jit.CallSlotsOf).
var jitHeldSlots func(r *Runtime, root int, chain []jitChainLevel) func(jitHeldDone)

// jitHeldDone is what jitHeldSlots' answer takes: a type of its own, by which
// internal/cmd/rootcheck, which goes by the types of func values, does not
// take a call of it for one of any func() of the program, script's among
// them.
type jitHeldDone struct{}

// jitLevelsMadeCheck is jitLazyMadeCheck of the frames a call of Go from
// the level in context idx, of the run in context root, makes at once,
// where a generator's resumption is among the levels (jitRegGoCallLevels):
// told as they are made.
var jitLevelsMadeCheck func(r *Runtime, idx, root int)

// jitRegCallerLoop is the loop word (abi.LevelLoop) of the level in
// context i, which runs e's code, where it calls the level in context j
// from a built-in's loop and no inlined frame -- the loop whose frame Go
// puts below its callback's -- else 0. It reads the caller's header where
// the callee's frame record says, the call's state st and the caller's
// operands' first stk, and where there is no record, as the call of Go
// did, the contexts (jitInLoopBelow): a context of a level below a call
// of Go may hold another's words by the time its frames are made.
func (r *Runtime) jitRegCallerLoop(e *jitRegEntry, st *abi.CallState, stk uintptr, i, j int) uint64 {
	if st == nil {
		if r.jit.jitInLoopBelow(j) == 0 {
			return 0
		}
		return r.jitHeaderWord(r.jit.ssaCtxs[i], abi.LevelLoop)
	}
	if st.InlineN != 0 || e == nil || e.code == nil {
		return 0
	}
	si, ok := r.jitStackIndex(stk)
	if !ok {
		return 0
	}
	if p := jitStackHeaderAt(r, si, e.code.Frame(), abi.LevelLoop); p != nil {
		return *p
	}
	return 0
}

// jitRegMakeTop makes the frame of lz's calling level, a built-in's call's
// that put it off too (jitRegBuiltinPutOff), past the levels' below it:
// the level read from the run's context (jitRegRunTopAt), its caller's
// call read from its frame record now (jitRegNestedCaller), as a call
// that made the frame at once reads it -- the function it found, whether
// it is a construction's, the run's frame's pc past its own call -- the
// frame of the built-in loop whose callback it is below it, and its pc
// past the call it makes. Its code is counted in use and pinned with the
// others' (jitRegLazyDone).
func (r *Runtime) jitRegMakeTop(lz *jitLazyLevels) {
	s := r.jit
	var l jitRegLevel
	if _, ok := r.jitRegRunTopAt(s.ssaCtxs[lz.root], lz.root, lz.rootWin, &l); !ok || l.ctx != lz.idx {
		// Not the level the call was made from: the room of a frame of no
		// function's, as for a level whose code is not found.
		f := r.pushFrame()
		*f = frame{openUpvalues: f.openUpvalues[:0], handlers: f.handlers[:0]}
		return
	}
	loop, arr := uint64(0), Undefined
	if rr := &s.regRuns[lz.root]; rr.e != nil && rr.e.code != nil && rr.c != nil {
		loop, arr, _ = r.jitRegNestedCaller(lz.root, lz.rootWin, &l)
	}
	if loop != 0 {
		r.jitRegPushLoopFrame(loop, arr)
	}
	l.e.levels++
	f := r.jitRegPushLevel(&l, uint32(lz.pc)+1)
	s.regLazyLevels = append(s.regLazyLevels, l)
	s.regLazyFrames = append(s.regLazyFrames, f)
}

// jitRegLazyDone ends the innermost call of Go's put-off levels
// (jitLazyDone), as the call returns: the frames made of them, if any
// were, ended, and their code let go.
func (r *Runtime) jitRegLazyDone() {
	r.jitRegLazyDonePin(true)
}

// jitRegLazyDonePin is jitRegLazyDone, the levels' code pinned and the
// entries retired meanwhile closed only where pin says the call ends
// (jitRegNestedEndPin).
func (r *Runtime) jitRegLazyDonePin(pin bool) {
	s := r.jit
	from := len(s.regLazyLevels)
	lz := &s.lazy[len(s.lazy)-1]
	if lz.made {
		from = lz.from
	}
	root := lz.root
	r.jitLazyDone()
	for k := from; k < len(s.regLazyLevels); k++ {
		f := s.regLazyFrames[k]
		f.regKind = 0
		if len(f.openUpvalues) != 0 {
			r.regCloseUpvalues(f)
		}
		if f.thisRef != nil && f.cl.reg != nil {
			regEndThisRef(f, f.cl.reg)
		}
		e := s.regLazyLevels[k].e
		if e == nil {
			// An inlined frame's, shown (jitRegCallFrames).
			continue
		}
		// Gone on in natively once the call is done.
		if !pin || r.jitRegLevelKept(root, e) {
			e.levels--
		} else {
			r.jitRegLevelRelease(root, e)
		}
	}
	clear(s.regLazyLevels[from:])
	clear(s.regLazyFrames[from:])
	s.regLazyLevels, s.regLazyFrames = s.regLazyLevels[:from], s.regLazyFrames[:from]
	if pin && len(s.regRetired) != 0 {
		// Code the levels put off ran, let go of meanwhile (regClose).
		s.jitRegCloseRetired()
	}
}

// regLevelsOf is how many native calls under way run e's code that Go
// runs beside: those whose levels Go found it for (jitRegEntry's levels),
// and those below calls of Go that put their levels off (jitLazyLevels),
// whose contexts say what they run -- where a level's callee returns to --
// counted only when asked: the cache asks before it compiles e's function
// again or lets go of e's code.
func (s *jitState) regLevelsOf(e *jitRegEntry) int {
	n := e.levels
	if len(s.lazy) == 0 || e.code == nil {
		return n
	}
	if s.regCalls.under {
		return n + s.regLevelsInLook(e)
	}
	for j := range s.lazy {
		if lz := &s.lazy[j]; !lz.made {
			n += s.regLevelsIn(e, lz.root, lz.idx)
		}
	}
	return n
}

// regCalled reports whether a native call of e's function has not returned:
// a level of a native call, not a run's own, that runs it, as the walk of
// the levels finds them (regCalledBelowWalk, jitScanLevels) -- down from
// the top of each stretch by the frame records the call entries write,
// native code marking no context -- a callee that called Go, or called a
// function that did, those whose levels a call of Go put off
// (jitLazyLevels) among them. None is while no run's native code is
// (ctxTop). Go finds the code of such a call by its function's
// (jitRegLevelAt), which is the code it runs only while the function is not
// compiled again: the cache compiles it again once none is
// (jitRegLearnedDueWith), and keeps its code meanwhile (regInUse). A level
// Go unwinds is no such call -- its context is cleared as Go takes it
// (jitRegUnwind), and it goes on in the code it holds, which is kept until
// it is done -- nor is a run Go entered, which goes on in its own code.
// Counted as levels instead, every level of a recursion Go was finishing
// kept its function from being compiled again: Octane Typescript's
// AstWalker.walk left its code at the visitors it had learned of some
// 285,000 times a run, never compiled for them. A level whose context names
// no code of its (jitRegCodeNamed's breach) may be any function's: every
// entry is called while it stands, nothing closed, the answer the walk's
// own look at the context gives, no look added.
func (s *jitState) regCalled(e *jitRegEntry) bool {
	if s.regCalls.under {
		return s.regCalledFnInLook(e)
	}
	return s.regCalledBelow(e, len(s.ssaCtxs))
}

// regCalledBelow is regCalled for the native calls in the contexts below
// limit: those a call of Go whose leaving unwinds the contexts from limit
// on does not unwind (jitRegCompileDueNow).
func (s *jitState) regCalledBelow(e *jitRegEntry, limit int) bool {
	if s.ctxTop == 0 {
		return false
	}
	fn := e.key.Value()
	if fn == nil {
		return false
	}
	limit = min(limit, len(s.ssaCtxs))
	called := s.regCalledBelowWalk(fn, limit)
	if h := s.rt.jitTest.scanCheck; h != nil {
		h(s.rt, jitScan{kind: jitScanCalledBelow, e: e, limit: limit, called: called})
	}
	return called
}

// regLevelsIn counts the levels of the native calls past the run in
// context root, below the level in context idx, that run e's code: those
// whose context names it (abi.Context's Code), the levels as their frame
// records name them (jitRegChain).
func (s *jitState) regLevelsIn(e *jitRegEntry, root, idx int) int {
	r := s.rt
	n := 0
	if e.self != 0 {
		s.chainScratch = r.jitRegChain(root, s.chainScratch[:0])
		s.regCalls.read += uint64(len(s.chainScratch))
		for _, x := range s.chainScratch {
			if x.ctx >= idx {
				break
			}
			if s.ssaCtxs[x.ctx].CodeID() == uint64(e.self) {
				n++
			}
		}
		clear(s.chainScratch)
	}
	if h := r.jitTest.levelsCheck; h != nil {
		h(r, jitLevelsOfCode, root, idx, e, n)
	}
	return n
}

// regCodeBelowIn reports whether a level of the native calls past the run
// in context root, below the level in context idx, runs e's code, as the
// levels' frame records name them (jitRegChain): a recursion's outer
// levels, which go on natively in the code when the level in idx leaves.
func (s *jitState) regCodeBelowIn(e *jitRegEntry, root, idx int) bool {
	s.chainScratch = s.rt.jitRegChain(root, s.chainScratch[:0])
	found := false
	for _, x := range s.chainScratch {
		if x.ctx >= idx {
			break
		}
		if x.e == e {
			found = true
			break
		}
	}
	clear(s.chainScratch)
	return found
}

// jitRegUnwound counts a native call of e's code that left native code
// (jitEntry's nativeOut): code that leaves on more than one in
// jitUnwindShare of its native callers' calls is compiled again, if it is
// learning, up to jitUnwindReopts times, its native callers calling it
// still; past that, or learning nothing, native callers no longer call it
// (notNative) -- they call Go at the call, which makes it -- until Go has
// made jitNativeRetry calls of it, more each time (jitRegRetryNative).
// Before, a callee that left at every call was unwound at every call, its
// callers' levels finished by Go each time: AWFY Havlak's size, at and
// hashFn, a million times each.
func (r *Runtime) jitRegUnwound(e *jitRegEntry) {
	r.jit.callsLeft++
	life := e.life
	if life == nil || e.invalid {
		return
	}
	l := r.jit.regLinkFor(e)
	if l == nil {
		return
	}
	if life.nativeOut++; life.nativeOut%jitUnwindProbe != 0 || life.nativeOut*jitUnwindShare <= l.in {
		return
	}
	if life.unwindReopts < jitUnwindReopts && jitLearning(life) {
		life.unwindReopts++
		life.calledIn += l.in
		l.in, life.nativeOut = 0, 0
		life.ssaStats.calleeGoCalls, life.ssaStats.calleeWork = 0, 0
		return
	}
	life.notNative, life.nativeRetry, life.nativeFrom = true, 0, life.slowCalls
	r.jit.jitBridgeWordOf(life)
	l.clearCode()
	life.nativeBackoff = min(life.nativeBackoff+1, jitNativeBackoffs)
}

// jitRegRetryNative counts a call Go makes of e's code, which native
// callers no longer call (notNative), and has them call it again after
// jitNativeRetry such calls, doubled for each time it was found to leave
// too often, its leaving counted afresh. The calls the interpreter makes of
// code judged slow without coming to Go are counted apart
// (jitRegRetrySlow).
func (r *Runtime) jitRegRetryNative(e *jitRegEntry) {
	life := e.life
	if life.nativeRetry++; life.nativeRetry < jitNativeRetry<<(life.nativeBackoff-1) {
		return
	}
	r.jitRegCallNatively(e)
}

// jitRegCallNatively has native callers call e's code, which they no longer
// called (notNative), again.
func (r *Runtime) jitRegCallNatively(e *jitRegEntry) {
	life := e.life
	life.notNative, life.nativeOut = false, 0
	r.jit.jitBridgeWordOf(life)
	// The code's age (jitRegAge) kept past the counts begun afresh.
	e.spentAt -= int64(life.ssaStats.calleeWork)
	life.ssaStats.calleeGoCalls, life.ssaStats.calleeWork = 0, 0
	if l := r.jit.regLinkFor(e); l != nil {
		if e.rc != nil {
			e.spentAt -= int64(l.in) * rcWork(e.rc)
		}
		life.calledIn += l.in
		l.in = 0
		if r.jit.regCache[e.key] == e && e.code != nil && !e.invalid {
			l.regSet(r.jit, e)
		}
	}
}

// jitUnwind is the native calls under way past a run's context, idx, Go
// unwinds when the innermost leaves native code (jitRegUnwindLevels):
// their levels from the run's callee's out, each given the VM's frame,
// the frames of the built-ins' loops and the inlined frames their calls
// are made from below them, and the contexts' top Go raised past the
// levels', which it puts back as the last ends. Where a native loop runs
// the run's stretch, its levels are frames of that loop (jitUnwindBegin):
// n that loop's native context, jst the stretch, which goes on once the
// outermost has ended, the run's call's callee in context cj, which
// returns to back in the run's code, rpc, e the code the run runs, and cur
// the level running now, paused what the poll's pause was before each
// level finished from where it left (jitUnwindFinish).
type jitUnwind struct {
	idx        int
	levels     []jitRegLevel
	frames     []*frame
	loopFrames []bool
	shown      []*frame
	shownN     []int
	ctxTop     int
	// waits is how many levels waited (jitState's waits) before these.
	waits int

	n         *nativeCtx
	jst       jitStretch
	cj, rpc   int
	back      uintptr
	base      uint64
	e         *jitRegEntry
	cur       int
	paused    []*frame
	pausedSet []bool
	// under is, by level, what its caller's frame held in the two slots
	// below its window, which its frame record lies over while it is
	// unwound (jitUnwindBegin), put back as it ends (jitLevelEnded).
	under [][2]Value

	// top marks the unwinding of the top level alone (jitUnwindTopBegin):
	// its one level the top, made as jitRegTopBegin makes it (nested),
	// its caller's code ce, its frame record rec, which the loop's record
	// lies over while it runs. below is, for the unwinding of the levels below a top Go
	// finished, which the top's caller could not go on natively after
	// (jitUnwindTopEnd), the top's level: the callee of its last.
	top       bool
	nested    jitNestedCall
	ce        *jitRegEntry
	genObject uint64 // the level running's generator word (jitLevelFree)
	rec       [bytecode.RFrameRecRegs]Value
	below     *jitRegLevel
}

// calleeOf is the level past u's level k: its callee, the top's below the
// last where u's levels are those below a top Go finished.
func (u *jitUnwind) calleeOf(k int) *jitRegLevel {
	if k+1 < len(u.levels) || u.below == nil {
		return &u.levels[k+1]
	}
	return u.below
}

// jitRegUnwindLevels is jitRegUnwind's making of the levels of the native
// calls past context idx and their VM frames, from the outermost, as
// regEnterW would have made them, each level's code pinned (jitRegLevelAt).
func (r *Runtime) jitRegUnwindLevels(idx int) *jitUnwind {
	return r.jitRegUnwindLevelsTo(idx, nil)
}

// jitTopAnswer is what the top level of a run's native calls answered,
// which Go finished alone (jitRegTopExit): its level, its frame ended,
// and its value or its throw, for its caller, which an unwinding of the
// levels below it then finishes from its call.
type jitTopAnswer struct {
	l   jitRegLevel
	v   Value
	err error
}

// jitRegUnwindLevelsTo is jitRegUnwindLevels, of the levels below the one
// top answered for, where top is not nil: the innermost of them made at
// its call, which top's level answered, rather than at an exit.
func (r *Runtime) jitRegUnwindLevelsTo(idx int, top *jitTopAnswer) *jitUnwind {
	s := r.jit
	u := s.jitUnwindGet()
	levels := u.levels[:0]
	if h := r.jitTest.walkCheck; h != nil {
		// The whole walk, once: each level's own below (walkLevel).
		h(r, jitWalkLevel)
	}
	chain := r.jitRegChain(idx, s.chainScratch[:0])
	// The scratch is this chain's while its levels are read (as
	// jitRegMakeLazy's), and back to it after, holding nothing.
	s.chainScratch = nil
	for _, x := range chain {
		if top != nil && x.ctx >= top.l.ctx {
			break
		}
		var l jitRegLevel
		s.walkLevel = x.ctx + 1
		ok := r.jitRegLevelAt(x.ctx, &l)
		s.walkLevel = 0
		if !ok {
			// Native code calls only register code natively from register
			// code, and its levels' code stays in the cache while they run.
			s.jitUnwindPut(u)
			panic("vm: a native call of register code whose callee has no code")
		}
		levels = append(levels, l)
	}
	var held func(jitHeldDone)
	if h := jitHeldSlots; h != nil {
		held = h(r, idx, chain)
	}
	clear(chain)
	s.chainScratch = chain[:0]
	n := len(levels)
	if top != nil {
		// Its caller's wait, made with the others' below.
		s.jitWaitsTo(len(s.waits) - 1)
	}
	u.waits = len(s.waits)
	r.jitWaitLevels(idx, levels, top)
	for k := range levels {
		l := &levels[k]
		c := s.ssaCtxs[l.ctx]
		if k < n-1 || top != nil {
			rpc, _ := jit.CallPC(c)
			l.pc = int(rpc)
		} else {
			if c.ExitKind == abi.ExitTable {
				// An exit that left its frame and its fields to Go, which
				// writes them before they are read.
				s.ssaRecords += uint64(s.exitScratch.Apply(c, &s.exitNotes))
			}
			if c.ExitKind == abi.ExitLazy || c.ExitKind == abi.ExitJoinLeft {
				// Its native call returned into its code once a dependency
				// of the code's broke (jitLazyFrames), or its deep call's
				// path's check failed: a host exit at the call, which the
				// callee answered (jitLazyLeft). The call's state is read
				// where the code keeps it, from the operands' first it ran
				// with -- a frame a native call entered with its parameters
				// alone has it inside the registers Go's frame has
				// (jitLevelCompact) -- before the frame is readied for Go.
				r.jitLazyLeft(l.ctx, c)
			}
			// Written whole, by Go or by the exit's code (mir's
			// recordsToGo), for Go to run.
			r.jitRegExpanded(c, l.e, l.wb)
			l.pc = int(c.ExitPC)
		}
		jitLevelOf(c).SetLive(0)
		c.ReturnTo = 0
	}
	if n != 0 {
		// Each level's caller's call: its code's, or, made from a callee
		// it inlined, the innermost inlined frame's (jitRegCallSite).
		caller, at := r.jitRegCallSite(idx, s.regRuns[idx].c)
		through := jit.CalledThrough(s.ssaCtxs[idx])
		for k := range levels {
			if caller != nil {
				r.jitRegConstructs(&levels[k], caller, at, through)
			}
			if k < n-1 {
				caller, at = r.jitRegCallSite(levels[k].ctx, levels[k].c)
				through = jit.CalledThrough(s.ssaCtxs[levels[k].ctx])
			}
		}
	}
	s.unwound += uint64(n)
	if n != 0 && top == nil {
		// The innermost left native code: counted against its native
		// callers' calling it (jitRegUnwound) -- but not at a poll, which
		// comes as often whatever the callee does: a pause, after which Go
		// goes on with it in its code, and counted only if it leaves there
		// (jitRegFinishLevel). Counted at the poll, QJS_JIT_STRESS's budget
		// of three back edges had native callers call none of forEach's
		// callbacks, each called through Go.
		if c := s.ssaCtxs[levels[n-1].ctx]; c.ExitKind != abi.ExitPoll && !jitRegTailLeave(levels[n-1].e, c) {
			r.jitRegUnwound(levels[n-1].e)
		}
		// A call from the last context, or a start whose inlined frames'
		// contexts were past it (ssa.Func's FrameLevels), of a level the
		// frames the VM allows leave room past: more of them, for the runs
		// Go begins there.
		if l := &levels[n-1]; (l.ctx == len(s.ssaCtxs)-1 || l.e.inlineLevels != 0 && l.ctx+l.e.inlineLevels >= len(s.ssaCtxs)) &&
			s.bounds.LevelLimit == uint64(len(s.ssaCtxs)) && s.ssaCtxs[l.ctx].ExitKind == abi.ExitHost {
			r.jitGrowContexts()
		}
	}
	// What Go runs to finish a level runs in contexts past that level's own,
	// which hold nothing once the levels past it have ended
	// (jitUnwindContexts): past them all for the innermost.
	ctxTop := s.ctxTop
	if n != 0 {
		s.ctxTop = max(ctxTop, levels[n-1].ctx+1)
	} else {
		s.ctxTop = max(ctxTop, idx+1)
	}
	frames, loopFrames, shown, shownN := u.jitUnwindSlices(n)
	for k := range levels {
		l := &levels[k]
		before := len(shown)
		if k == 0 {
			shown = r.jitRegCallFrames(idx, s.regRuns[idx].c, shown)
		} else {
			shown = r.jitRegCallFrames(levels[k-1].ctx, levels[k-1].c, shown)
		}
		shownN[k] = len(shown) - before
		loopFrames[k] = r.jitRegLoopCallee(idx, levels, k)
		pc := uint32(l.pc)
		if k < n-1 || top != nil || s.ssaCtxs[l.ctx].ExitInlines&0xFFFF != 0 {
			// Past the call it makes, as the interpreter's frame is during
			// one, which a stack trace shows: a native callee's, or the
			// innermost's where it left inside a callee its code inlined
			// at the call (jitRegInlined), as the run's own frame is
			// then -- the innermost's frame had been at the instruction
			// before the call, a trace through it naming the line before.
			pc++
		}
		frames[k] = r.jitRegPushLevel(l, pc)
		// Its captured registers' cells, closed while it ran natively, open
		// on its window as the interpreter's are -- but a frame a native
		// call entered with its parameters alone, whose registers past
		// them its callee's frame lies over, keeps them closed until its
		// call's state is written to its window (jitRegExpandLevel).
		if c := s.ssaCtxs[l.ctx]; !jitLevelCompact(c, l.e) {
			r.jitRegReopenCells(frames[k], l.e, l.wb, c, false)
		}
	}
	if held != nil {
		held(jitHeldDone{})
	}
	u.idx, u.levels, u.frames, u.loopFrames, u.shown, u.shownN, u.ctxTop = idx, levels, frames, loopFrames, shown, shownN, ctxTop
	return u
}

// jitUnwindContexts makes the contexts past level l's own free for what Go
// runs to finish it, the levels past it having ended: each let go of its
// context as it ended (jitHeaderGone, jitViewEnded), and what its callee
// answered is in regPending or, where l's code goes on natively, written to
// the callee's context as the code is entered, with nothing run between.
// ctxTop is the next free context before the unwinding, past the run's own,
// which the end of the last level puts back. l's own context stays l's until
// its state is written to its frame, or its code goes on (jitLevelOut).
//
// So a frame holds one context: the stretches of its own code that Go has go
// on with it, once it took it over, run in the level's own (jitLevelFree).
// With the contexts of levels that have ended kept to the unwinding's end, a
// run begun meanwhile would run past the contexts of frames that are gone.
func (s *jitState) jitUnwindContexts(l *jitRegLevel, ctxTop int) {
	s.ctxTop = max(ctxTop, l.ctx+1)
}

// jitLevelOut makes context k, the own of a level Go goes on with, the next
// free one once the level's state is written to its frame, as a run's own is
// once a stretch of it has ended: the frame is one like any other from here
// on. Each stretch of the level's code takes the context while it runs, and
// between two and after the last so does a run begun in the frame by what
// goes on with it: the interpreter's, at a loop's
// header (jitRegLoopNest), that of the code a call in tail position gave the
// frame to (regRestartRun), and that of the callee of the call it ended in,
// made in its place (regTailRest). Begun past it, they had a recursion whose
// levels each went on so take two contexts a frame. It is a view no more: a
// level whose code goes on was one until here.
func (s *jitState) jitLevelOut(k int) {
	s.ssaCtxs[k].ViewOf = 0
	s.ctxTop = min(s.ctxTop, k)
}

// jitRegExpandLevel writes the state of the native call level l's code
// made, whose callee has ended, to l's window, frame f (jit.ExpandCall):
// for Go to finish the call. A frame a native call entered with its
// parameters alone (jitLevelCompact) gets the cells of its captured
// registers open on its window now, as jitRegUnwindLevels gives every other
// level's as it makes its frame: the state's values are read into its
// records first.
func (r *Runtime) jitRegExpandLevel(f *frame, l *jitRegLevel, c *abi.Context) {
	compact := jitLevelCompact(c, l.e)
	jit.ExpandCall(c)
	s := r.jit
	s.jitWaitOver(l.ctx)
	r.jitRegExpanded(c, l.e, l.wb)
	if compact && r.jitHeaderRef(c, abi.LevelCells) != nil {
		r.jitRegReopenCells(f, l.e, l.wb, c, false)
	}
}

// jitRegUnwind finishes the native calls the code running in context idx
// made, the innermost of which left native code, and returns what the
// outermost returned or threw: each level is given the VM's frame, as
// regEnterW would have made it, from the outermost; the innermost is
// finished from where it left, as the run of a frame's code is
// (jitRegLeft); then each level from the call it made, with what its callee
// answered: in its native code, where the call returns to, if its code is
// still its function's and valid -- its context, spills and keeps as it
// left them -- or, its call's state written to its window (jit.ExpandCall),
// by Go, the answer to the call's register or the exception to the level's
// handlers (regPending), and on from there. Each level's code is pinned
// until the level is done. gen says the outermost was a generator's
// resumption, whose answer is its step's (jitRegGenDone).
func (r *Runtime) jitRegUnwind(idx int) (_ Value, _ error, gen bool) {
	return r.jitRegUnwindFrom(idx, nil)
}

// jitRegUnwindFrom is jitRegUnwind, of the levels below the one top
// answered for, where top is not nil (jitRegTopExit): the innermost of
// them finished from its call with top's answer, as each level below a
// callee Go finished is.
func (r *Runtime) jitRegUnwindFrom(idx int, top *jitTopAnswer) (_ Value, _ error, gen bool) {
	s := r.jit
	u := r.jitRegUnwindLevelsTo(idx, top)
	held := r.openHeld()
	r.hold(u)
	levels, frames, loopFrames, shown, shownN, n, ctxTop := u.levels, u.frames, u.loopFrames, u.shown, u.shownN, len(u.levels), u.ctxTop // gcroot: the levels of u, which is held
	var v Value
	var err error
	if top != nil {
		v, err = top.v, top.err
	}
	// next is the level past level k: its callee, top's past the last.
	next := func(k int) *jitRegLevel {
		if k+1 < n {
			return &levels[k+1]
		}
		return &top.l
	}
	for k := n - 1; k >= 0; k-- {
		l, f := &levels[k], frames[k] // gcroot: a level of u, which is held
		c := s.ssaCtxs[l.ctx]
		if k != n-1 || top != nil {
			s.jitWaitsTo(u.waits + k + 2)
		}
		s.jitUnwindContexts(l, ctxTop)
		switch {
		case k == n-1 && top == nil:
			// Its records first, which the objects its code did not make
			// are materialized from with its inlined callees' (jitRegInlined);
			// applied, none is left for jitRegFinishLevel.
			r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, c)
			if iv, ierr, ok := r.jitRegInlined(l.ctx, f, l.e, l.pc, l.wb); ok {
				// It left inside a callee its code inlined, at the call
				// it is inlined at: Go finishes the callee, and the call
				// goes on with what it answered (regPending).
				s.regPending = jitGoPending{set: true, pc: l.pc, ctx: l.ctx, v: iv, err: ierr}
			}
			v, err = r.jitRegFinishLevel(f, l, c)
		case err == nil && r.stopped == nil && !l.e.invalid && l.e.code != nil && next(k).back != 0 && l.e.code.Contains(next(k).back):
			// On in its native code where the call returns to.
			callee := s.ssaCtxs[next(k).ctx]
			jitLevelOf(callee).SetBase(next(k).base)
			jitLevelOf(callee).SetLive(0)
			callee.ReturnTo = 0
			*(*Value)(unsafe.Pointer(&callee.RetValue)) = v
			r.jitResumed()
			s.resumedLevels++
			s.jitLevelOut(l.ctx)
			if !l.c.typed && r.jitInOn() {
				// Its run a frame of a native loop of its own, as a run Go
				// enters is (jitRegRunLoop).
				v, err = r.jitRegRunLoopAt(f, l.c, l.e, l.wb, 0, l.ctx, next(k).back, false, jitLoopRunResumed)
				break
			}
			var pc int
			var done bool
			pc, v, done, err = r.jitRegGoOnAt(f, l.c, l.e, l.wb, 0, l.ctx, next(k).back)
			if err == nil && !done {
				r.stackTop = l.wb + int(l.c.numRegs)
				v, err = r.runRegFor(f, l.c, pc)
			}
		default:
			r.jitRegExpandLevel(f, l, c)
			// The callee's answer, its step's where a loop's step called
			// its iterator's next (jitRegStepCalled), not a generator's,
			// whose answer is its step's already.
			s.regPending = jitGoPending{set: true, pc: l.pc, ctx: l.ctx, v: v, err: err, step: next(k).gen == nil}
			if ins, _ := jit.CallInlines(c); len(ins) != 0 {
				// Made from a callee its code inlined: Go finishes the
				// inlined frames, the innermost with the callee's answer
				// (jitRegInlined), and the call goes on with the
				// outermost's.
				r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, c)
				iv, ierr, _ := r.jitRegInlined(l.ctx, f, l.e, l.pc, l.wb)
				s.regPending = jitGoPending{set: true, pc: l.pc, ctx: l.ctx, v: iv, err: ierr}
			}
			v, err = r.jitRegFinishLevel(f, l, c)
		}
		if err == errRegRestart {
			// Its frame given to a callee in place by a call in tail
			// position (regRestartRun).
			v, err = r.regRestartRun(f)
		}
		if l.gen != nil {
			// A generator's resumption: its suspension or its end saved,
			// and the step's result (jitRegGenDone).
			v, err = r.jitRegGenDone(f, l, v, err)
		}
		r.jitRegPopLevel(f, l.wb, l.gen != nil)
		// Ended: its kept header with it, and its view (jitViewEnded).
		jitHeaderGone(s.ssaCtxs[l.ctx])
		jitViewEnded(s.ssaCtxs[l.ctx])
		if loopFrames[k] {
			// Its callee finished: the built-in's frame goes.
			r.frameDepth--
		}
		// And the inlined frames its caller's call is made from, which
		// Go finishes, if it does, from the call's state (jitRegInlined).
		shown = r.jitRegPopShown(shown, shownN[k])
		l.e.levels--
		s.regClose(l.e)
		if l.e.life != nil && l.e.life.reopt && l.cl.reg == l.c && r.jitRegLearnedDue(l.cl, l.e) {
			// Due to be compiled again for what it learned -- a call of Go
			// left for it (jitRegCompileDueNow) -- now that no native call
			// of it under way finds its code by its function's (regCalled):
			// compiled here. The levels of it Go is finishing, a
			// recursion's, go on in the code they hold.
			r.jitRegReoptimize(l.cl, l.c, l.e, -1)
		}
		if err == errTailCall {
			// Ended in a call in tail position, its frame given up: the
			// call made here, in the level's context (jitLevelOut), which is
			// left as a level's end leaves it.
			v, err = r.regTailRest()
			jitViewEnded(s.ssaCtxs[l.ctx])
		}
		switch {
		case l.construct && l.cl.fn.Kind == bytecode.KindDerivedConstructor:
			// A derived construction's: an object, or what it throws
			// (jitDerivedResult).
			v, err = r.jitDerivedResult(v, err)
		case l.construct && err == nil && !v.IsObject():
			// A construction's result is its receiver, unless an object.
			v = l.this
		}
	}
	s.ctxTop = ctxTop
	if n != 0 {
		// The run's own wait, which it ends as it goes on.
		s.jitWaitsTo(u.waits + 1)
	}
	gen = n != 0 && levels[0].gen != nil
	u.shown = shown
	r.closeHeld(held)
	s.jitUnwindPut(u)
	return v, err, gen
}

// jitRegTopExit is the stretch's end of run idx where the level that left
// native code is the top of its native calls, in context k, past the run's
// own callee's: an exit deoptimizes its own frame, and its caller goes on
// natively. Go makes the top's frame alone, the levels below it put off as
// for a call of Go from it (jitRegTopBegin): made only if a stack trace
// reads them while it runs. It finishes the top from where it left
// (jitRegFinishLevel), then has its caller's code go on where the top's
// call returns to, in the run's context, with what the top answered
// (jitRegTopResume): the levels below the caller never left native code,
// their frames their records, and the work is the top's whatever the
// depth -- unwinding every level, Go had made each one's frame and gone on
// with each in a stretch of its own, nested on Go's stack, at every exit
// of a deep recursion.
//
// It reports handled false, nothing done, where the top may not be
// finished alone (jitRegTopFits); the stretch then unwinds every level.
// Once the top is finished, where its caller cannot go on natively -- it
// threw, an interrupt stops the run, the caller's code was let go -- the
// levels below it are unwound with what it answered (jitRegUnwindFrom),
// whose outermost's answer v, uerr and gen say. Where the caller went on
// natively, resumed is set, and rerr is what its code's run returned.
func (r *Runtime) jitRegTopExit(idx, k int) (handled, resumed bool, rerr error, v Value, uerr error, gen bool) {
	s := r.jit
	ce, ok := r.jitRegTopFits(idx, k)
	if !ok {
		return
	}
	var n jitNestedCall
	if !r.jitRegTopBegin(idx, k, &n) {
		return
	}
	t := s.ssaCtxs[k]
	l, f := &n.l, n.f // gcroot: jitPinLevel pins the level's
	held := r.openHeld()
	r.jitPinLevel(l)
	waits := len(s.waits)
	r.jitWaitAt(k-1, l.back)
	genObject := r.jitLevelFree(k)
	// Its records, then the callee its code inlined it left in, if it
	// did, then the level, from where it left (jitRegUnwind's top).
	r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, t)
	if iv, ierr, ok := r.jitRegInlined(k, f, l.e, l.pc, l.wb); ok {
		s.regPending = jitGoPending{set: true, pc: l.pc, ctx: k, v: iv, err: ierr}
	}
	v, uerr = r.jitRegFinishLevel(f, l, t)
	if uerr == errRegRestart {
		v, uerr = r.regRestartRun(f)
	}
	// Its frame ended (jitRegUnwind's level's end).
	r.jitRegPopLevel(f, l.wb, false)
	jitHeaderGone(t)
	jitViewEnded(t)
	l.e.levels--
	s.regClose(l.e)
	if l.e.life != nil && l.e.life.reopt && l.cl.reg == l.c && r.jitRegLearnedDue(l.cl, l.e) {
		r.jitRegReoptimize(l.cl, l.c, l.e, -1)
	}
	if uerr == errTailCall {
		// Ended in a call in tail position, its frame given up: the call
		// made where the frame was, past the levels put off below it --
		// at its depth, its window and in its context, past those of the
		// native levels below, which still run (jitRegTopEnd puts them back
		// after), and which is left as a level's end leaves it.
		v, uerr = r.regTailRest()
		jitViewEnded(t)
	}
	switch {
	case l.construct && l.cl.fn.Kind == bytecode.KindDerivedConstructor:
		v, uerr = r.jitDerivedResult(v, uerr)
	case l.construct && uerr == nil && !v.IsObject():
		v = l.this
	}
	r.closeHeld(held)
	r.jitRegTopEnd(&n, l, genObject)
	if back := r.jitRegTopBack(l, ce, uerr); back != 0 {
		ctx := r.jitRegTopResume(idx, k, l, ce, v)
		s.jitWaitsTo(waits)
		rerr = ce.code.Resume(back, ctx)
		return true, true, rerr, Undefined, nil, false
	}
	// Its caller and the levels below it, from its call, with what it
	// answered.
	v, uerr, gen = r.jitRegUnwindFrom(idx, &jitTopAnswer{l: *l, v: v, err: uerr})
	return true, false, nil, v, uerr, gen
}

// jitPinLevel pins what l names itself, while Go goes on with it.
func (r *Runtime) jitPinLevel(l *jitRegLevel) {
	r.heap.PinValue(l.this.HeapValue())
	r.heap.PinValue(Obj(l.called).HeapValue())
	r.heap.PinValue(Obj(l.class).HeapValue())
}

// jitRegTopFits reports whether the top level of run idx's native calls,
// in context k past the run's own callee's, which left native code, may be
// finished alone (jitRegTopExit), and the code its caller runs: an exit of
// a level of register code, not one the handlers ran (abi.ExitNative),
// whose caller's code is open, no interrupt stopping the run, and no
// generator's resumption among the levels, whose frames are two, made with
// every level's (jitRegGoCallLevels).
func (r *Runtime) jitRegTopFits(idx, k int) (*jitRegEntry, bool) {
	s := r.jit
	t := s.ssaCtxs[k]
	switch t.ExitKind {
	case abi.ExitDeopt, abi.ExitHost, abi.ExitPoll, abi.ExitTable, abi.ExitLazy, abi.ExitJoinLeft:
	default:
		return nil, false
	}
	cc := s.ssaCtxs[k-1]
	ce := r.jitRegCodeNamed(cc)
	tcl, ccl := r.jitCtxClosure(t), r.jitCtxClosure(cc)
	if ce == nil || ce.code == nil || r.stopped != nil || tcl == nil || ccl == nil || tcl.fn.Generator || ccl.fn.Generator {
		return nil, false
	}
	if r.jitRegGensIn(idx, k, r.jitHeaderWord(t, abi.LevelDepth)) {
		return nil, false
	}
	return ce, true
}

// jitRegTopBegin makes the frame of the top level of run idx's native
// calls, in context k, that left native code, n's (jitRegNestedBegin): the
// levels between the run's and it put off, its frame at the exit, its
// exit read as jitRegUnwindLevels reads the innermost's. It reports
// false, nothing made, where the level's caller's call or its code is not
// found.
func (r *Runtime) jitRegTopBegin(idx, k int, n *jitNestedCall) bool {
	s := r.jit
	t := s.ssaCtxs[k]
	s.walkLevel = k + 1
	begun := r.jitRegNestedBegin(k, idx, n)
	s.walkLevel = 0
	if !begun {
		return false
	}
	l, f := &n.l, n.f
	if t.ExitKind == abi.ExitTable {
		// An exit that left its frame and its fields to Go, which writes
		// them before they are read.
		s.ssaRecords += uint64(s.exitScratch.Apply(t, &s.exitNotes))
	}
	if t.ExitKind == abi.ExitLazy || t.ExitKind == abi.ExitJoinLeft {
		// Its native call returned into its code once a dependency of the
		// code's broke, or its deep call's path's check failed: a host
		// exit at the call, which the callee answered (jitLazyLeft).
		r.jitLazyLeft(k, t)
	}
	r.jitRegExpanded(t, l.e, l.wb)
	l.pc = int(t.ExitPC)
	jitLevelOf(t).SetLive(0)
	t.ReturnTo = 0
	s.unwound++
	if t.ExitKind != abi.ExitPoll && !jitRegTailLeave(l.e, t) {
		// Counted against its native callers' calling it, but not at a
		// poll, nor at a call in tail position deep in the stack
		// (jitRegUnwindLevels, jitRegTailLeave).
		r.jitRegUnwound(l.e)
	}
	if (k == len(s.ssaCtxs)-1 || l.e.inlineLevels != 0 && k+l.e.inlineLevels >= len(s.ssaCtxs)) &&
		s.bounds.LevelLimit == uint64(len(s.ssaCtxs)) && t.ExitKind == abi.ExitHost {
		r.jitGrowContexts()
	}
	f.pc = uint32(l.pc)
	if t.ExitInlines&0xFFFF != 0 {
		// Past the call, where it left inside a callee its code inlined
		// at it (jitRegUnwindLevels).
		f.pc++
	}
	if !jitLevelCompact(t, l.e) {
		r.jitRegReopenCells(f, l.e, l.wb, t, false)
	}
	return true
}

// jitLevelFree makes the context of the level in context k, whose view Go
// has read, a view no more, and returns its generator word (abi.Context's
// GenObject), which the level's end puts back: a stretch of its code that
// goes on with its frame runs there (jitRegFinishLevel, jitUnwindFinish),
// rather than past it -- each level one context, the frames' count of them
// enough (jitContextsMost). Two for each, every exit of a deep recursion
// going on in a stretch of its own, they ran out short of the frames, and
// the views of the levels past the last could not be made.
func (r *Runtime) jitLevelFree(k int) uint64 {
	t := r.jit.ssaCtxs[k]
	t.ViewOf = 0
	return t.GenObject
}

// jitRegTopEnd ends the call n made of the top level l (jitRegTopBegin),
// whose frame has ended: the levels put off with it, which go on
// natively, their code pinned to the run, the frame depth, the stack's
// top and the next free context as they were (jitRegNestedEnd), and the
// level's words its caller goes on from (jitResumeIn) in its context
// again, genObject its generator word.
func (r *Runtime) jitRegTopEnd(n *jitNestedCall, l *jitRegLevel, genObject uint64) {
	s := r.jit
	if n.lazy != 0 {
		r.jitRegLazyDone()
	}
	r.frameDepth = n.depthBefore
	r.stackTop = n.top
	if n.top > r.stackHigh {
		r.stackHigh = n.top
	}
	s.ctxTop = n.ctxTop
	t := s.ssaCtxs[l.ctx]
	jitLevelOf(t).SetBase(l.base)
	jitLevelOf(t).SetLive(0)
	t.ReturnTo, t.GenObject = 0, genObject
}

// jitRegTopBack is where the code ce of the caller of the top level l
// goes on once Go has finished l with err -- where l's call returns to,
// or, the code invalid now, the call's lazy prefix, where a dependency of
// the code's that broke while the level ran would have sent its return
// had the level still been native code (jitLazyFrames) -- or 0 where it
// does not go on natively: err set, an interrupt stopping the run, the
// code let go of.
func (r *Runtime) jitRegTopBack(l *jitRegLevel, ce *jitRegEntry, err error) uintptr {
	back := l.back
	if err != nil || r.stopped != nil || ce.code == nil || back == 0 || !ce.code.Contains(back) {
		return 0
	}
	if ce.invalid {
		st := ce.code.CallAt(back)
		if st == nil {
			return 0
		}
		back = ce.code.Start() + uintptr(st.Lazy)
	}
	return back
}

// jitResumed counts a native call whose callee Go finished, its caller's
// code going on natively with the answer in RetValue (jitState's
// resumed), and tells the tests (jitTestConfig's resumed). What Go ran is no
// work of the run's (jitRegRunOn).
func (r *Runtime) jitResumed() {
	r.jit.resumed++
	r.jitRegRunOn(r.jit.regRunAt-1, false, 0)
	if h := r.jitTest.resumed; h != nil {
		h(r)
	}
}

// jitRegTopResume readies run idx's context for the code ce of the caller
// of the top level l, in context k, to go on where l's call returns to,
// with v, what l answered, and returns the context, for the code's resume
// routine (jitResumeIn): v in l's context's RetValue, which resumeCall
// reads into the call's keep cell; the caller's header
// in its frame; the stack's top past the caller's frame, where its next
// native callee's window starts, which the resume routine puts where l's
// frame began (its Base, mir's returnTailTo) -- past the caller's
// registers either way.
func (r *Runtime) jitRegTopResume(idx, k int, l *jitRegLevel, ce *jitRegEntry, v Value) *abi.Context {
	s := r.jit
	t, cc := s.ssaCtxs[k], s.ssaCtxs[k-1]
	*(*Value)(unsafe.Pointer(&t.RetValue)) = v
	r.jitResumed()
	s.resumedTops++
	s.regPending = jitGoPending{}
	jitHeaderBack(cc, ce.code.Frame())
	r.stackTop = r.jitLevelTop(cc, ce)
	if r.stackTop > r.stackHigh {
		r.stackHigh = r.stackTop
	}
	return r.jitResumeIn(s.ssaCtxs[idx], t)
}

// jitRegLoopCallee pushes, below the frame of level k of levels, the
// native calls under way past the run in context idx, where its caller
// makes a loop of a built-in's call (abi.Context's Loop) whose callback it
// is, the built-in's frame, as Go's forEach has one while its callback
// runs: a stack trace shows it, "at Array.forEach", which
// had been left out. The callback's receiver is its window's register 1,
// which its native call wrote. It reports whether it pushed a frame.
func (r *Runtime) jitRegLoopCallee(idx int, levels []jitRegLevel, k int) bool {
	s := r.jit
	if levels[k].gen != nil {
		return false
	}
	caller := idx
	if k > 0 {
		caller = levels[k-1].ctx
	}
	if ins, _ := jit.CallInlines(s.ssaCtxs[caller]); len(ins) != 0 {
		// Called from a callee its caller inlined, which no loop's
		// callback makes a call from (ssa's frame noCalls).
		return false
	}
	if k == 0 {
		if idx >= len(s.regRuns) || s.regRuns[idx].e == nil {
			return false
		}
		run := &s.regRuns[idx]
		rpc, _ := jit.CallPC(s.ssaCtxs[idx])
		return r.jitRegLoopCalleeOf(idx, run.c, int(rpc))
	}
	x := &levels[k-1]
	return r.jitRegLoopCalleeOf(x.ctx, x.c, x.pc)
}

// jitRegLoopCalleeOf pushes the frame of the built-in whose loop register
// code c makes at register pc at, in context ctx, if it makes one there
// (jitRegLoopCallee): its receiver the loop's array (jitRegLoopArrayIn),
// which a stack trace names the frame by. It reports whether it pushed one.
func (r *Runtime) jitRegLoopCalleeOf(ctx int, c *regCode, at int) bool {
	loop := r.jitHeaderWord(r.jit.ssaCtxs[ctx], abi.LevelLoop)
	if loop == 0 || c == nil || at >= len(c.rc.Code) || regAt(c.code, at).Op() != bytecode.RCallMW {
		return false
	}
	r.jitRegPushLoopFrame(loop, r.jitRegLoopArrayIn(ctx, loop))
	return true
}

// jitRegFinishLevel finishes level l, whose frame is f, from where its code
// left in its context c: its records written, then on as a run of the
// frame's code goes on from an exit (jitRegLeft) -- in native code, at the
// next entry, or in the interpreter -- to its end. A stretch of its code
// runs in c, the level's view read (jitLevelFree).
func (r *Runtime) jitRegFinishLevel(f *frame, l *jitRegLevel, c *abi.Context) (Value, error) {
	s := r.jit
	genObject := r.jitLevelFree(l.ctx)
	if c.ExitKind == abi.ExitTable {
		s.ssaRecords += uint64(s.exitScratch.Apply(c, &s.exitNotes))
	}
	r.jitRegApplyRecords(f, l.e.p, l.e.kinds, l.wb, c)
	r.jitRegExpanded(c, l.e, l.wb)
	paused := s.regPaused
	if c.ExitKind == abi.ExitPoll {
		// A native call a poll unwound: paused, not left. Go goes on with it
		// in its code as the call it was, judged as begun at its start
		// (regGoOnRun), and it leaves its native callers at the first exit
		// after the poll that is no poll nor its return (regPaused).
		// Uncounted there, a callee that left at every call was never found
		// to under QJS_JIT_STRESS's budget of three back edges, which, with
		// its two-turn loop and its caller's one, polled at the start of
		// every call: its host exits all came after the pause.
		s.regPaused = f
	}
	s.walkLevel = l.ctx + 1
	due := s.regPending.set && s.regPending.due
	s.jitLevelOut(l.ctx)
	// Read before: what Go runs whole may run in the level's context.
	polled := c.ExitKind == abi.ExitPoll
	next, pc, v, done, err, native := r.jitRegLeft(f, l.c, l.e, l.wb, c, Undefined)
	s.walkLevel = 0
	if native {
		s.regGoOnDue = due && !s.regPending.set
		if polled {
			s.regGoOnRun = 1
		}
		r.jitPauseLevel(f, l.e)
		if !l.c.typed && r.jitInOn() {
			// Its run a frame of a native loop of its own, as a run Go
			// enters is (jitRegRunLoop).
			v, err = r.jitRegRunLoopAt(f, l.c, l.e, l.wb, next, l.ctx, 0, false, jitLoopRunFinished)
			done = true
		} else {
			pc, v, done, err = r.jitRegGoOnAt(f, l.c, l.e, l.wb, next, l.ctx, 0)
		}
	}
	s.regPaused = paused
	if err == nil && !done {
		r.stackTop = l.wb + int(l.c.numRegs)
		v, err = r.runRegFor(f, l.c, pc)
	}
	// Its kept header, read up to its finishing (jitExpanded), gone with
	// it.
	c.GenObject = genObject
	jitHeaderGone(c)
	return v, err
}

// InlineExit is ssa.InlineExitFeedback's: of an inlined callee's feedback,
// whether native code may leave the inlined frame at the program's
// instruction pc: a throw, which leaves its frame anyway, and the call, or
// the construction, whose result it throws -- throw new Error(...) -- as
// seldom run as the throw, as V8's code inlines a function whose cold paths
// call the runtime to throw. One taken after all counts toward the call's
// inlining's exits (jitInlineLeft), which stop it, the callee then called
// natively; a callee with such a path had been called natively, never
// inlined.
func (f *jitRegFeedback) InlineExit(pc int) bool {
	return f.native().inlineExit(pc)
}

// regCallMade marks register pc rpc of e's register code, n instructions
// long, a call made (regCallsMade): the set made anew, with its bit, at the
// pc's first call, and for code of another length; the set it replaces
// left as it was.
func (e *jitEntry) regCallMade(n, rpc int) {
	if rpc < 0 || rpc >= n {
		return
	}
	if e.regCallsMadeOf != n {
		e.regCallsMade, e.regCallsMadeOf = nil, n
	}
	if jitRegCallMadeIn(e.regCallsMade, rpc) {
		return
	}
	set := make([]uint64, (n+63)/64)
	copy(set, e.regCallsMade)
	set[rpc>>6] |= 1 << (rpc & 63)
	e.regCallsMade = set
}

// jitRegCallMadeIn reports whether set, a jitEntry's regCallsMade, marks
// register pc rpc.
func jitRegCallMadeIn(set []uint64, rpc int) bool {
	return rpc >= 0 && rpc>>6 < len(set) && set[rpc>>6]&(1<<(rpc&63)) != 0
}

// jitRegCodeRan reports whether cl's function's register code, whose
// learning is l, has run often enough -- entered by Go or called natively,
// jitRunsSeen times -- for a call it has not made to be one seldom made.
func (r *Runtime) jitRegCodeRan(cl *closure, l *jitEntry) bool {
	calls := l.starts + l.goOns
	if k := r.jit.regLinks[r.jitRegKeyOf(cl)]; k != nil {
		calls += k.in
	}
	return calls >= jitRunsSeen
}

// jitRegWindowOf is where the window of f, running c, is in the VM's stack.
func jitRegWindowOf(f *frame, c *regCode) int { return f.base - int(c.locals) }

// jitRegTailLeave reports whether the level of e's code left native code,
// in context c, at a call in tail position deep in the stack: a host exit
// at tail_call_w or tail_call_method_w, which native code makes past the
// frames tailCallDepth allows only where it can give its frame up
// (tailDeep). Such a leave says the callers' recursion is deep, not that
// the callee does not pay natively: counted against its native callers'
// calling it (jitRegUnwound), it had them call it through Go (notNative).
func jitRegTailLeave(e *jitRegEntry, c *abi.Context) bool {
	if e == nil || e.rc == nil || c.ExitKind != abi.ExitHost || c.ExitInlines != 0 {
		return false
	}
	pc := int(c.ExitPC)
	if pc < 0 || pc >= len(e.rc.Code) {
		return false
	}
	switch e.rc.Code[pc].Op() {
	case bytecode.RCallWT, bytecode.RCallMWT:
		return true
	}
	return false
}

// jitRegGoCallFromRun makes a call of Go -- of any kind but a forwarding
// call's (abi.GoCallForward), whose arguments jitForwardPlain reads first
// -- that a native callee of run root makes, from the run's
// context, which holds the callee's words at a call of Go (its window,
// operands' first and code, mir's frameOut), with no view of any level:
// the callee's level from its window and header (jitRegNestedBeginRun),
// its caller's call from the frame record below it, and the context its
// view would take reserved past the call's own runs (jitRegNestedEnter),
// for what reads the levels while it runs -- an exit, a throw's unwinding,
// a stack trace -- from their records (jitRegMakeLazy). It reports whether
// it made the call, and handled, false where the call is one it leaves to
// the view's way (jitGoCall): a forwarding call, a run the handlers'
// bridge entered or with a generator's level, or a call from an inlined
// frame.
func (r *Runtime) jitRegGoCallFromRun(run *abi.Context) (ok, handled bool) {
	s := r.jit
	kind := run.GoOp >> abi.GoOpKindShift & 0xff
	switch kind {
	case 0, abi.GoCallMethod, abi.GoCallGet, abi.GoCallSet, abi.GoCallInstanceOf,
		abi.GoCallNew, abi.GoCallStep, abi.GoCallFill, abi.GoCallForOf,
		abi.GoCallTypeOf, abi.GoCallSuper, abi.GoCallRest, abi.GoCallOp,
		abi.GoCallForIn, abi.GoCallWhole, abi.GoCallStepResult, abi.GoCallCompare, abi.GoCallOperate, abi.GoCallIter:
		// Made on the level's frame from its records, with no view: every
		// GoCall kind except GoCallForward, whose fallback reads ctx.Argc
		// (Array.apply(null, arguments) is handled viewlessly by
		// jitForwardPlain before jitGoCall).
	default:
		return false, false
	}
	if ssa.GoOp(run.GoOp&0xff) != ssa.GoCall || s.bridged != 0 || jitGoInline(run) || r.jitTest.levelFound != nil {
		return false, false
	}
	root := int(jitLevelOf(run).Index())
	if root >= len(s.ssaCtxs) || s.ssaCtxs[root] != run || s.jitBridgedCtx(run) != nil || run.ViewOf != 0 || jitLevelOf(run).Live() != 0 ||
		root >= len(s.regRuns) || s.regRuns[root].f == nil || root >= len(s.viewRuns) || !s.viewRuns[root].own ||
		s.viewRunsUp != 0 && r.jitViewsTop(root) > root {
		return false, false
	}
	rootWin := s.regRuns[root].win
	if rootWin == 0 || uintptr(jitLevelOf(run).Locals()) == rootWin {
		// The run's own level's call: its own way, its frame Go's.
		return false, false
	}
	if kind == abi.GoCallGet && r.jitMegaMissMade(run) {
		// A read's miss of the megamorphic cache, which reads its
		// operands alone.
		return true, true
	}
	var n jitNestedCall
	depth, ok := r.jitRegRunTopAt(run, root, rootWin, &n.l)
	if !ok {
		return false, false
	}
	if kind == abi.GoCallWhole && r.jitRegPlainWhole(run, n.l.cl, n.l.c) {
		// An instruction run whole that runs no script: made frameless from
		// the level's header closure already read above.
		return true, true
	}
	if ok, handled := r.jitRegBuiltinPutOff(run, kind, root, rootWin, depth, &n.l); handled {
		return ok, true
	}
	if !r.jitRegNestedBeginRunAt(run, root, rootWin, depth, &n) {
		return false, false
	}
	s.regNestedCalls++
	s.viewlessCalls++
	l, f, idx := &n.l, n.f, n.l.ctx // gcroot: only its code is read after the call
	cpc := int(run.ExitPC)
	if r.jitRegDeepTail(run, l.c, cpc) {
		r.jitRegNestedEnd(&n, root)
		return false, true
	}
	learned := r.jitRegGoLearned(l.e, l.c, run, cpc)
	r.jitRegCalleeProfitOf(l.e, cpc, learned)
	ok = r.jitRegGoCallOnLearned(run, idx, &jitRegRun{f: f, c: l.c, e: l.e, wb: l.wb, own: -1, root: root}, learned)
	s.regGoMark = jitRegGoMark{serial: uint64(l.e.serial), stretch: s.entries, rpc: cpc}
	r.jitRegRunOn(root, false, cpc)
	r.jitRegNestedEnd(&n, root)
	return ok, true
}

// jitRegBuiltinPutOff makes, for native code, the call of Go a native
// callee's level l, of the run in context root, makes of a built-in of the
// realm with a native body (jitRegBuiltin) -- a plain call's or a method
// call's, in tail position too where the stack is shallow, as
// jitRegGoCallMadeOf makes those, and deeper, where the interpreter gives
// the frame up, with the level's frame given up too (jitRegGivesUp), the
// built-in's frame where the level's was, else refused: native code makes
// that call of Go where it finds nothing to jump to (mir's tailDeep,
// ssa.TailGo) -- its operands in the context, at a site whose learning is
// done (jitRegCallUnsettled), with no marks -- with the calling level's frame
// put off with those below it (jitLazyLevels' top), as V8's code calls a
// builtin with no frame of its caller's made: its caller's call, its
// frame and its depths are made only where something reads a frame below
// the built-in's own (frameAt) -- a stack trace, a function's caller --
// and the built-in's frame is pushed at the depth the level's frame would
// have, past its room, which its depth word names (abi.LevelDepth). The
// contexts past the level's are reserved for what the built-in runs
// natively, as for any call of Go from the level. It reports whether it
// made the call, and handled, false where it is no such call, which the
// level's frame is made for (jitRegNestedBeginRunAt), true where it refuses
// a deep call in tail position, which leaves at its exit. Finding the caller's
// call and making the level's frame at every such call had been a third of
// what a call of Array.prototype.shift from a native callee cost: Web
// Tooling's esprima makes 150,000 of them a run.
func (r *Runtime) jitRegBuiltinPutOff(run *abi.Context, kind uint64, root int, rootWin uintptr, depth uint64, l *jitRegLevel) (ok, handled bool) {
	c := l.c
	rpc := int(run.ExitPC)
	method := kind == abi.GoCallMethod
	if kind != 0 && !method || rpc >= len(c.rc.Code) || rpc < len(c.rc.Marks) && c.rc.Marks[rpc] != 0 {
		return false, false
	}
	w := regAt(c.code, rpc)
	op := w.Op()
	tail := op == bytecode.RCallWT || op == bytecode.RCallMWT
	if op != bytecode.RCallW && op != bytecode.RCallMW && !tail || op.MethodCall() != method || jitRegWideCall(run.GoOp) ||
		int(run.GoOp>>abi.GoOpArgcShift&0xff) != int(w.X()) || jitRegCallUnsettled(l.e, rpc, op) {
		return false, false
	}
	at := 0
	if method {
		at = 1
	}
	o, fd := r.jitRegBuiltin(l.cl, c, w, rpc, jitGoArg(run, at))
	if fd == nil {
		// Deep in the stack in tail position, no call of Go either: refused
		// before any frame is made for it, the call leaving.
		return false, tail && int(abi.DepthOf(depth)) >= tailCallDepth
	}
	return r.jitRegBuiltinPutOffMade(run, root, rootWin, depth, l, rpc, w, method, tail, o, fd)
}

// jitRegBuiltinFromRun is jitRegGoCallFromRun's call of a built-in from a
// native callee's level of the run in context root, whose own window
// rootWin jitCallBuiltinGo found, at the site st describes, made by the
// built-in's routine (jitCallBuiltinCallee) with what the code fixed when
// it was compiled
// (ssa.CallSite's Builtin, GoCallState's Leaf): the built-in o, its
// function data fd, of the realm (the routine asked), a plain call's or a
// method call's of the register instruction's count and no marks
// (builtinTarget) -- asking only what each call's state says, as
// jitCallBuiltinGo asks it at the run's own level: the level, the site's
// learning, a call in tail position's depth (jitRegBuiltinPutOffMade).
// Its operands are where native code wrote them, in the callee's window
// where the word says (abi.GoOpWindow), the built-in called on them in
// place. It reports whether it made the call, and handled, false where
// it leaves the call to jitCallGo's way.
func (r *Runtime) jitRegBuiltinFromRun(run *abi.Context, st *abi.GoCallState, root int, rootWin uintptr, o Object, fd *funcData) (ok, handled bool) {
	s := r.jit
	// The run's context, its own level's run, with no view standing and
	// no level of the bridge's (jitCallBuiltinGo): the callee's level,
	// from the context's words.
	kind := run.GoOp >> abi.GoOpKindShift & 0xff
	if kind != 0 && kind != abi.GoCallMethod || st.Inline != 0 || r.jitTest.levelFound != nil ||
		root >= len(s.viewRuns) || !s.viewRuns[root].own {
		return false, false
	}
	var l jitRegLevel
	depth, ok := r.jitRegRunTopAt(run, root, rootWin, &l)
	if !ok {
		return false, false
	}
	c := l.c
	rpc := int(st.PC)
	if rpc >= len(c.rc.Code) {
		return false, false
	}
	w := regAt(c.code, rpc)
	if st.Fixed&abi.GoFixedSettled == 0 {
		// The site's first calls: its learning, its tail position and the
		// interpreter's cache found and kept, as the run's own level's
		// (jitCallBuiltinGo), which no call of the built-in changes.
		op := w.Op()
		if jitRegCallUnsettled(l.e, rpc, op) {
			return false, false
		}
		jitRegBuiltinLearn(r, l.cl, w, o)
		fixed := uint8(abi.GoFixedSettled)
		if op == bytecode.RCallWT || op == bytecode.RCallMWT {
			fixed |= abi.GoFixedTail
		}
		st.Fixed = fixed
	}
	return r.jitRegBuiltinPutOffMade(run, root, rootWin, depth, &l, rpc, w, kind == abi.GoCallMethod, st.Fixed&abi.GoFixedTail != 0, o, fd)
}

// jitRegBuiltinPutOffMade is jitRegBuiltinPutOff's call of the built-in o
// it found, its function data fd, at register pc rpc, instruction w.
func (r *Runtime) jitRegBuiltinPutOffMade(run *abi.Context, root int, rootWin uintptr, depth uint64, l *jitRegLevel, rpc int, w bytecode.RInstr, method, tail bool, o Object, fd *funcData) (ok, handled bool) {
	s := r.jit
	c := l.c
	d := int(abi.DepthOf(depth))
	rr := &s.regRuns[root]
	idx := l.ctx
	if rr.e == nil || rr.e.code == nil || rr.c == nil || d <= r.frameDepth || r.jitRegGensIn(root, idx, depth) {
		return false, false
	}
	// A call in tail position past the depth at which the interpreter
	// gives the frame up (regTail): made with the level's frame given up,
	// as the interpreter's (jitRegGivesUp), else no call of Go, the call
	// leaving.
	given := tail && d >= tailCallDepth
	if given && !r.jitRegGivesUp(root, rootWin, l) {
		return false, true
	}
	r.jitContextsFor(idx)
	s.regNestedCalls++
	s.viewlessCalls++
	e := l.e
	// What the call is learned as, asked only of code due to be compiled
	// again (jitRegGoLearned answers false of any other).
	learned := e.life != nil && e.life.reopt && r.jitRegGoLearned(e, c, run, rpc)
	r.jitRegCalleeProfitOf(e, rpc, learned)
	if !learned && e.life != nil {
		e.life.ssaStats.goCall(-1)
	}
	// The levels from the run's to the calling one, put off: the room of
	// their frames and of the inlined frames their calls are made from, the
	// level's own last -- but where the call gives the level's frame up,
	// which has none, the built-in's frame then at the depth the level's
	// had, as the interpreter's tail_call makes its callee's.
	depthBefore, ctxTop, lazyTop := r.frameDepth, s.ctxTop, r.jitLazyTop
	var lazyAt jitLazyAt
	if jitCheckLazyTop {
		lazyAt = s.jitLazyNow()
	}
	end := d
	if given {
		end--
		s.tailGiven++
	}
	r.jitFrameBlocks(d)
	r.frameDepth = end
	s.jitPushLazy(jitLazyLevels{root: root, idx: idx, depth: depthBefore, end: end, top: !given, pc: rpc, rootWin: rootWin})
	r.jitLazyTop = end
	s.lazyCalls++
	s.regLazyLevelsPut += uint64(idx - root)
	s.ctxTop = max(ctxTop, idx+1)
	e.levels++
	ok = r.jitRegBuiltinMade(run, idx, &jitRegRun{c: c, e: e, wb: l.wb, own: -1, root: root}, l.cl, rpc, w, method, o, fd)
	s.regGoMark = jitRegGoMark{serial: uint64(e.serial), stretch: s.entries, rpc: rpc}
	r.jitRegRunOn(root, false, rpc)
	// The call's end, as jitRegNestedEnd's: the frames made of the levels
	// ended, the depths and the next free context put back, the level's
	// code pinned to the run, as it goes on in it.
	s.ctxTop = ctxTop
	if n := len(s.lazy) - 1; !s.lazy[n].made {
		// No frame was read below the built-in's: none was made of the
		// levels, and none of any call under way (frameAt makes them all,
		// jitMakeLazyFrames), so the record goes and the depth below which
		// Go makes frames is as it was before it, as jitIn's end puts its
		// own back.
		if jitCheckLazyTop {
			r.jitCheckLazyDone(lazyAt)
		}
		s.lazy = s.lazy[:n]
		r.jitLazyTop = lazyTop
		if len(s.regRetired) != 0 {
			s.jitRegCloseRetired()
		}
	} else {
		r.jitRegLazyDonePin(true)
	}
	r.frameDepth = depthBefore
	if r.jitRegLevelKept(root, e) {
		e.levels--
	} else {
		r.jitRegLevelRelease(root, e)
	}
	return ok, true
}

// jitRegDeepTail reports whether the call of Go ctx makes from the frame
// of register code c just made for it (jitRegNestedBegin), at register pc
// rpc, is a call in tail position where the interpreter gives the frame
// up, which Go's call from the frame does not make (jitRegGoCallMadeOf):
// refused before it is judged against the level's work
// (jitRegCalleeProfitOf) or anything is learned of it, the call leaving
// at its exit, which learns as it did. Native code makes such a call of
// Go deep in the stack for a built-in it learned (ssa.TailGo), which Go
// makes with the frame given up where it can (jitRegBuiltinPutOff) and
// refuses otherwise, here where the level's frame was made for it.
func (r *Runtime) jitRegDeepTail(ctx *abi.Context, c *regCode, rpc int) bool {
	if r.frameDepth < tailCallDepth || rpc >= len(c.rc.Code) || jitGoInline(ctx) || ssa.GoOp(ctx.GoOp&0xff) != ssa.GoCall {
		return false
	}
	op := regAt(c.code, rpc).Op()
	return op == bytecode.RCallWT || op == bytecode.RCallMWT
}

// jitRegGivesUp reports whether the native callee's level l of the run in
// context root, whose own window is rootWin, has a frame the interpreter
// gives up at a call in tail position deep in the stack (regTail): a
// call's, not a construction's, whose this is no derived constructor's
// binding, its caller's call read from its frame record
// (jitRegNestedCaller) -- not a built-in loop's callback, whose loop's
// frame Go puts below it, which the interpreter's frame given up leaves
// otherwise. A deep call in tail position of a built-in, Go's call of it
// made with the frame given up (jitRegBuiltinPutOff), had left native
// code at each call: the prelude's Container index,
// this.nodes.indexOf(child), 10,400 times in every Web Tooling tool's
// process, Babel's newFn's fn.apply(this, arguments) 24,700 times a run.
func (r *Runtime) jitRegGivesUp(root int, rootWin uintptr, l *jitRegLevel) bool {
	if fn := l.cl.fn; fn.Kind == bytecode.KindDerivedConstructor || fn.Kind == bytecode.KindArrow && fn.UsesThis {
		return false
	}
	loop, _, ok := r.jitRegNestedCaller(root, rootWin, l)
	return ok && loop == 0 && !l.construct
}

// jitRegBuiltinMade makes, for native code, the call of Go ctx makes at
// register pc rpc of run's code, of closure cl -- register call w, a method
// call's where method says -- of o, a built-in of the realm with a native
// body, fd (jitRegBuiltin), at a site whose learning is done: as
// jitRegGoCallMadeOf makes such a call, the window past the VM's stack's
// top, the built-in called directly (jitRegNativeMade), without the
// questions of every other kind of call. Where native code wrote the
// operands to that window (abi.GoOpWindow), the built-in is called on
// them in place; otherwise they are copied there from the context's
// GoArgs, and cleared after the call. What the call throws, or a call
// after which the runtime stopped or the code is invalid or due to be
// compiled again, Go finishes at the exit native code then takes
// (regPending).
func (r *Runtime) jitRegBuiltinMade(ctx *abi.Context, idx int, run *jitRegRun, cl *closure, rpc int, w bytecode.RInstr, method bool, o Object, fd *funcData) bool {
	s := r.jit
	argc := int(w.X())
	top := r.stackTop
	end := top + 2 + argc
	if end > r.stackEnd && !r.growStack(end) {
		return false
	}
	this := Undefined
	var callee Value
	window := ctx.GoOp&abi.GoOpWindow != 0
	if window {
		// Native code wrote the operands to the callee's window here, in
		// memory a collection visits, the room checked first and the high
		// water raised past it (mir's goCallWindow): the built-in is called
		// on them in place, and the turn's end clears them, as it clears a
		// native callee's window.
		if method {
			this = r.stack[top+1]
		} else {
			r.stack[top+1] = this
		}
		callee = r.stack[top]
		s.goWindow++
	} else {
		at := 0
		if method {
			this, at = jitGoArg(ctx, 0), 1
		}
		callee = jitGoArg(ctx, at)
		r.stack[top] = callee
		r.stack[top+1] = this
		for i := range argc {
			r.stack[top+2+i] = jitGoArg(ctx, at+1+i)
		}
	}
	if s.reporting {
		// Asked here, not by the call: a call of it that returned at once
		// had been a tenth of what this function's own glue cost.
		r.noteRegGoCall(run.e, rpc, w, false, callee)
	}
	r.stackTop, r.stackHigh = end, max(r.stackHigh, end)
	s.goCalls++
	last, shared := s.ssaCtx, s.ssaSharedGen
	// No function of script's called: none counted toward its native
	// callers' calls of it (regGoCallee), the outer call's kept.
	goCallee, goEntered := s.regGoCallee, s.regGoEntered
	s.regGoCallee, s.regGoEntered = nil, nil
	v, err := r.jitRegNativeMade(o, fd, this, r.stack[top+2:end])
	s.regGoCallee, s.regGoEntered = goCallee, goEntered
	if !window {
		jitClearArgs(r.stack, top, end)
	}
	r.stackTop = top
	if top > r.stackHigh {
		r.stackHigh = top
	}
	s.ssaCtx = last
	if s.ssaSharedGen != shared || run.f == nil && run.e != nil && run.e.life != nil && run.e.life.reopt {
		// What reads the level's frame for its closure alone: a stand-in
		// where its frame is put off.
		if run.f == nil {
			run.f = r.jitClosureStandIn(cl)
		}
		if s.ssaSharedGen != shared {
			r.jitShareContexts(idx, run.f)
		}
	}
	if err != nil && r.jitRegCaught(ctx, run, idx, rpc, err) {
		return false
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueMaybe(run) && r.jitRegCompileDueNow(run, idx) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(run, err)}
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitClosureStandIn is a frame of closure cl alone, for what reads a level's
// frame only for its closure where the level's frame is put off
// (jitRegBuiltinMade): the JIT state's stand-in of a callee's frame
// (jitCalleeFrame), which no call of Go under way holds.
func (r *Runtime) jitClosureStandIn(cl *closure) *frame {
	f := &r.jit.calleeFrame
	*f = frame{}
	f.cl = cl
	return f
}

// jitRegNestedBeginRunAt is jitRegNestedBegin from the run's context run, in
// context root, whose top level n.l and depth word depth were already read by
// jitRegRunTopAt: its caller's call from its frame record (jitRegWalk) -- its
// code, the state of its call, its window and operands' first, its header --
// and the run's own call from its callee's record, past the run's frame.
func (r *Runtime) jitRegNestedBeginRunAt(run *abi.Context, root int, rootWin uintptr, depth uint64, n *jitNestedCall) bool {
	s := r.jit
	rr := &s.regRuns[root]
	if rr.e == nil || rr.e.code == nil || rr.c == nil {
		return false
	}
	l := &n.l
	e, idx := l.e, l.ctx
	r.jitContextsFor(idx)
	if r.jitRegGensIn(root, idx, depth) {
		// A generator's level among those between, which its own way
		// makes (jitRegGoCallLevels).
		return false
	}
	loop, arr, ok := r.jitRegNestedCaller(root, rootWin, l)
	if !ok {
		return false
	}
	e.levels++
	s.regLevelsFound++
	r.jitRegNestedEnter(idx, root, n, depth, loop, arr)
	return true
}

// jitRegNestedCaller reads, for the native callee's level l of the run in
// context root, whose own window is rootWin, its caller's call from its
// frame record (jitRegWalk) -- its code, the state of its call, its window
// and operands' first, its header -- and the run's own call from its
// callee's record, past the run's frame: the function the call found
// (l.called), whether it is a construction's (jitRegConstructs), the run's
// frame's pc past its own call, and, where the level is a built-in loop's
// callback, the loop's header word, which it returns with the loop's array
// (jitRegLoopArray), else 0. False where a record names no call of code Go
// knows.
func (r *Runtime) jitRegNestedCaller(root int, rootWin uintptr, l *jitRegLevel) (uint64, Value, bool) {
	s := r.jit
	rr := &s.regRuns[root]
	vr := &s.viewRuns[root]
	wb, cl := l.wb, l.cl
	k := l.ctx - root
	// Its caller's call, from its frame record. For a direct callee of the
	// root run (k == 1), check the root code's own marker directly using
	// l.back (already read by jitRegRunTopAt) before falling back to
	// jitRegWalk (which queries arena.CodeWord).
	var we *jitRegEntry
	var wst *abi.CallState
	var wwin, wstk uintptr
	var ok bool
	if k == 1 {
		if st, id := rr.e.code.CallMarkedAt(l.back); st != nil && id == rr.e.self {
			we, wst, wwin, wstk, ok = rr.e, st, uintptr(jitSlotWord(&r.stack[wb-1])), uintptr(jitSlotWord(&r.stack[wb-2])), true
			if h := r.jitTest.markerCheck; h != nil {
				// The test's check of what the walk would have found.
				h(r, l.back, we, wst)
			}
		}
	}
	if !ok {
		var w jitWalked
		w, ok = r.jitRegWalk(wb)
		we, wst, wwin, wstk = w.e, w.st, w.window, w.stack
	}
	if !ok || we == nil || we.code == nil {
		return 0, Undefined, false
	}
	// The run's own call, from its callee's record past its frame: the
	// same record as the level's where the level is the run's callee.
	cwSt, cwWin := wst, wwin
	if cb := vr.stack + rr.e.frameEnd(); cb != wb {
		var cw jitWalked
		cw, ok = r.jitRegWalk(cb)
		cwSt, cwWin = cw.st, cw.window
	}
	if !ok || cwWin != rootWin {
		return 0, Undefined, false
	}
	var wi int
	var caller *regCode
	callerAt := 0
	if wwin == rootWin {
		if uint(vr.stack) < uint(len(r.stack)) && wstk == uintptr(unsafe.Pointer(&r.stack[vr.stack])) {
			wi = vr.stack
		} else if wi, ok = r.jitStackIndex(wstk); !ok {
			return 0, Undefined, false
		}
		caller = rr.c
	} else {
		if wi, ok = r.jitStackIndex(wstk); !ok {
			return 0, Undefined, false
		}
		slot := we.code.Frame().Header[abi.LevelClosure]
		if slot < 0 || uint(wi+int(slot)) >= uint(len(r.stack)) {
			return 0, Undefined, false
		}
		ccl := (*closure)(jitSlotPtr(&r.stack[wi+int(slot)]))
		if ccl == nil || ccl.reg == nil {
			return 0, Undefined, false
		}
		caller = ccl.reg
		if slot := we.code.Frame().Header[abi.LevelDepth]; slot >= 0 && uint(wi+int(slot)) < uint(len(r.stack)) {
			if dw := jitSlotWord(&r.stack[wi+int(slot)]); dw&1 == 0 {
				callerAt = int(abi.LevelIndexOf(dw))
			} else {
				callerAt = -1
			}
		} else {
			callerAt = -1
		}
	}
	cstack := unsafe.Pointer(&r.stack[wi])
	var at int
	if wst.InlineN == 0 {
		at = int(wst.PC)
	} else {
		caller, at = r.jitRegCallSiteOf(wst, wstk, caller)
	}
	if caller == nil || at >= len(caller.rc.Code) {
		return 0, Undefined, false
	}
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkLevel)
	}
	if l.called = r.jitRegCalledBy(wst, cstack, cl); l.called != 0 {
		l.class = Object(jit.ConstructedOf(wst, cstack))
	}
	rr.f.pc = uint32(cwSt.PC) + 1
	r.jitRegConstructs(l, caller, at, wst.Through)
	// A built-in loop's callback, its caller the level just below it, as
	// jitInLoopBelow reads it: the caller's index in the run one less than
	// its own, and a loop's header word in the caller's header.
	loop, arr := uint64(0), Undefined
	if callerAt == k-1 {
		if slot := we.code.Frame().Header[abi.LevelLoop]; slot >= 0 && uint(wi+int(slot)) < uint(len(r.stack)) {
			if loop = jitSlotWord(&r.stack[wi+int(slot)]); loop != 0 {
				arr = r.jitRegLoopArray(s.ssaCtxs[root], wst, wwin, wstk, loop)
			}
		}
	}
	return loop, arr, true
}

// jitRegRunTop fills l with the native callee whose words the run's
// context run, of the run in context root, holds at a call of Go made
// with no view of any level (jitRegRunCallee): its code by its id, its
// window and operands' first, its frame record's continuation, its closure
// from its header (jitLevelHeader), and its context the one its view would
// take, past the run's by the place its depth word names (abi.LevelDepth).
// It returns that word and the run's own window. Nothing is written, and
// l's code is not counted as a level's (jitRegEntry's levels). False where
// run holds the run's own level's words, the level is a generator's, or
// its words name no code Go runs a frame of.
func (r *Runtime) jitRegRunTop(run *abi.Context, root int, l *jitRegLevel) (uint64, uintptr, bool) {
	rootWin, ok := r.jitRunWindow(root)
	if !ok {
		return 0, 0, false
	}
	depth, ok := r.jitRegRunTopAt(run, root, rootWin, l)
	return depth, rootWin, ok
}

// jitRegRunTopAt is jitRegRunTop of the run whose own window is rootWin
// (jitRunWindow), which its caller found.
func (r *Runtime) jitRegRunTopAt(run *abi.Context, root int, rootWin uintptr, l *jitRegLevel) (uint64, bool) {
	s := r.jit
	lv := jitLevelOf(run)
	win := uintptr(lv.Locals())
	if win == rootWin || win == 0 {
		return 0, false
	}
	id := run.CodeID()
	if id == 0 || id >= uint64(len(s.regSelves)) {
		return 0, false
	}
	e := s.regSelves[id]
	if e == nil || e.code == nil || e.p == nil {
		return 0, false
	}
	stackLen := len(r.stack)
	if stackLen == 0 {
		return 0, false
	}
	const vs = unsafe.Sizeof(Value(0))
	base := uintptr(unsafe.Pointer(unsafe.SliceData(r.stack)))
	limit := uintptr(stackLen) * vs
	winOff := win - base
	if win < base || winOff >= limit || winOff%vs != 0 {
		return 0, false
	}
	wb := int(winOff / vs)
	if wb < bytecode.RFrameRecRegs {
		return 0, false
	}
	// No context yet: its header read in its frame, not in a context's
	// copy (jitLevelHeader), from its operands' first found once.
	f := e.code.Frame()
	stk := uintptr(lv.Stack())
	stkOff := stk - base
	if f == nil || stk < base || stkOff >= limit || stkOff%vs != 0 {
		return 0, false
	}
	si := int(stkOff / vs)
	cSlot, dSlot := f.Header[abi.LevelClosure], f.Header[abi.LevelDepth]
	if cSlot < 0 || dSlot < 0 || uint(si+int(cSlot)) >= uint(stackLen) || uint(si+int(dSlot)) >= uint(stackLen) {
		return 0, false
	}
	cl := (*closure)(jitSlotPtr(&r.stack[si+int(cSlot)]))
	// The closure's function the code's: the same register code, which
	// each holds strongly (jitRegEntry's rc, regCode's rc) -- no deref of
	// the code's weak key at every call of Go. Register code made anew for
	// the function is another, and the level goes the view's way.
	if cl == nil || cl.reg == nil || cl.fn.Generator || cl.reg.rc != e.rc {
		return 0, false
	}
	depth := jitSlotWord(&r.stack[si+int(dSlot)])
	k := int(abi.LevelIndexOf(depth))
	if depth&1 != 0 || k < 1 {
		return 0, false
	}
	l.ctx = root + k
	l.e = e
	l.wb = wb
	l.back = uintptr(jitSlotWord(&r.stack[wb-bytecode.RFrameRecRegs]))
	l.base = uint64(wb)
	l.window = win
	l.stack = stk
	l.records = true
	l.cl = cl
	l.c = cl.reg
	return depth, true
}

// jitRegCalledBy is the function the call whose state is st, made by the
// level whose operands' first is stack, found its callee to be
// (jit.CalledFunctionOf), where that callee runs closure cl, or nil.
func (r *Runtime) jitRegCalledBy(st *abi.CallState, stack unsafe.Pointer, cl *closure) Object {
	if st == nil || len(st.Callees) == 0 {
		return 0
	}
	if !st.Which && st.Callees[0] != 0 && st.Callees[0]&abi.CalleePair == 0 {
		return r.jitCalledObject(nil, st.Callees[0], cl)
	}
	held, word := jit.CalledFunctionOf(st, stack)
	return r.jitCalledObject(held, word, cl)
}

// jitCalledObject is the function object a native call found its callee to
// be, as jit.CalledFunctionOf has it -- held, or the ref word alone --
// where that function is the one closure cl, which the callee's level runs,
// is of, and 0 otherwise: the callee gave its frame to another function
// by a call in tail position, whose object is in the window's register 0
// where it is needed.
// isCalleeOf reports whether o is a function object in memory that is there whose
// closure, or its linked asm.js twin, is cl. It does not say that the function
// lives, nor which of those of one template it is, which have one closure
// (sharedFunc): a caller's word of a function that died is taken away by the
// collection that finds it dead (sweepJITWeak).
func (r *Runtime) isCalleeOf(o Object, cl *closure) bool {
	c, twin := r.calleeClosures(o)
	return cl != nil && (c == cl || twin == cl)
}

// calleeClosures is the closure of o, a function's object as isCalleeOf says,
// and its linked asm.js twin; nil for what there is not.
func (r *Runtime) calleeClosures(o Object) (cl, twin *closure) {
	if o == 0 || r.heap == nil {
		return nil, nil
	}
	ref := heap.Ref(o)
	if !r.heap.IsCommittedImmix(ref) {
		return nil, nil
	}
	hdr := r.heap.Header(ref)
	if hdr.Kind != heap.KindFunction {
		return nil, nil
	}
	fd, ok := r.heap.OwnedFuncExtern(ref).(*funcData)
	if !ok || fd == nil || fd.closure == nil {
		return nil, nil
	}
	if t := fd.closure.regTyped; t != nil {
		twin = t.typedExt().twin
	}
	return fd.closure, twin
}

func (r *Runtime) jitCalledObject(held unsafe.Pointer, word uintptr, cl *closure) Object {
	ref := uintptr(held)
	if ref == 0 {
		ref = word
	}
	if ref == 0 {
		return 0
	}
	o := Object(ref)
	if !r.isCalleeOf(o, cl) {
		return 0
	}
	return o
}
