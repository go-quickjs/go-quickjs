//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The bridge: a call the register interpreter's handlers make of a
// function whose optimized code may be entered from them runs that code
// with no call of Go (V8-like: V8's interpreter's Call builtin jumps to a
// function's optimized code, unchecked). The handler reads the code's
// entry word (jitRegEntry's bridgeWord), which the events of Go's per-call
// policy set -- a slow judgment, a compile due again, code parked, let go
// of or invalidated (setBridgeWord) -- and asks the runtime's state -- the
// JIT on, a context free, contexts holding another realm's or stack's
// addresses -- natively: where either says no, the call is Go's, as before
// (nativeJITCall), or the handlers' in place. Then it makes the
// callee's frame as for any call, its record returning to the caller's
// continuation, and enters the code by its call entry (the function's
// link's), in the next free context, as a native caller of the optimizing
// tier calls it. The code's return comes back to the handlers by the
// adapter the context's ReturnTo names, which pops the frame and goes on
// at the record's continuation. Where the code leaves for Go -- an exit, a
// call of Go but one that reads its operands alone (jitGoTakes) -- Go
// takes the level over as a run of its own (jitBridgeTake), at the first
// of those, and the native loop drives it
// to its end a stretch at a time (nativeJITExit, nativeLevelGoOn), a frame
// of the loop's: the handlers' frame in place where its code leaves it for
// good, ended as the handlers' frames end in Go (nativeEndFrame).

// JITBridgeOff, while set, has no call of the handlers enter optimized
// code by the bridge, every such call Go's as before it: a tool's switch
// (v8bench's -nobridge), to compare what the bridge changes.
var JITBridgeOff bool

// jitBridgeEntry is the bridge stack's entry of a level the bridge
// entered (jitState's bridges): what the level is, kept for its end
// (nativegen's levelEnd) and Go's take of it (jitBridgeTake), in place of
// words of the context it runs in, which every level of a run shares
// once the runs share one. V8-like: V8's construct and adaptor frames keep
// a call's own words while its callee runs. e is the code the bridge
// entered (its jitRegEntry), a word the collector does not scan: the
// JIT's cache holds the code (jitState's regCache) as it holds any it may
// enter (jitBridgeEnters' cached), and where Go lets go of it while the
// level runs -- a call the level made by the handlers running on below
// it, the level not taken -- the retired list holds it, its code open,
// as it holds any a context runs (regClose, regInUse) until no level
// runs it. A level that gave its frame to another function's code (below)
// runs it no more, and nothing holds it for the level: as its code is
// closed, before anything lets go of the entry itself, the word is cleared
// (jitBridgeForget). levelEnd reads it, where it is not 0, for the
// function's work (bridgeWork), and writes that to the function's state,
// which the entry holds (life). Not the level's closure: a call in tail position deep in
// the stack gives the level's frame to another function's code natively,
// as a native callee's (bridgeIn sets the context's TailFrame as a native
// caller does), after which the window's register 0, the callee, holds
// the function the level runs and no slot need hold the one the bridge
// entered, which a closure made for one call alone (a Function's, an
// evaluated program's) keeps its template's code alive. What needs the
// level's closure reads it from there, which the frame holds: levelFrame's
// frame state and, for a construction's level or one that keeps its
// arguments -- neither of which gives its frame up -- its Go frame's
// closure and parameters' count; Go reads the frame's header (the take,
// jitBridgeOwn).
//
// A deoptimization, eager or lazy, is an exit Go takes the level at, the
// entry popped before the frame is rebuilt; every exit and every call of Go
// native code makes takes the bridged levels over first (jitBridgeTakeAll,
// nativeJITExit), so that nothing of Go's gives up a bridged level's frame
// (TestBridgeTailCalls, TestBridgeStackClosureHeldTail, and the bridge
// stack's check at each take) -- but a call of an operation that reads its
// operands alone (jitGoTakes), which reads no frame nor any level's words
// and runs no script, the level's frame unmade as a native callee's of a
// run of Go's is (TestBridgeOperationsTakeNothing, and the check of each
// such call, jitBridgeUntakenCheck).
//
// edges is the clock it began at (edgeClock), toward its function's work
// (jitEntry's bridgeWork); kept one more than the arguments it keeps on
// the argument stack (keepArgs), 0 for none; ctor nonzero for a
// construction; framed nonzero where a call it made by the handlers made
// it a frame of theirs (nativegen's levelFrame); base its window's index,
// its frame record's, which names the level; nc the native context whose
// loop entered it, which its end goes on in (nativegen's contIn) and its
// calls by the handlers take (jitLevel), a word the collector need not
// scan: the native contexts are the runtime's for its life; slot the
// context slot it was entered at (jitState's ctxTop then), its identity,
// which Go's take makes its run's and its end gives back. 64 bytes, which
// the bridge's code finds an entry by (its index six bits up).
type jitBridgeEntry struct {
	e                        uintptr
	edges                    int64
	kept, ctor, framed, base uint64
	nc                       uintptr
	slot                     uint64
}

var _ [64 - unsafe.Sizeof(jitBridgeEntry{})]struct{}
var _ [unsafe.Sizeof(jitBridgeEntry{}) - 64]struct{}

// jitBridgedAt is the native context whose loop entered the level the
// bridge entered at context slot k, its bridge stack entry's (nc), nil
// where no level the bridge entered holds slot k: what Go asks where it
// asked the context's Native, which goes with the contexts of their own
// that such levels take.
func (s *jitState) jitBridgedAt(k uint64) *nativeCtx {
	for i := len(s.bridges) - 1; i >= 0; i-- {
		if e := &s.bridges[i]; e.slot == k {
			return (*nativeCtx)(nativePtr(&e.nc))
		}
	}
	return nil
}

// jitBridgedCtx is jitBridgedAt of the slot of the context c (its Level).
func (s *jitState) jitBridgedCtx(c *abi.Context) *nativeCtx {
	if s == nil || len(s.bridges) == 0 {
		return nil
	}
	return s.jitBridgedAt(jitLevelOf(c).Index())
}

// jitBridgesFirst is the bridge stack's room as a runtime's JIT state is
// made: a level the bridge entered calls by the handlers only through
// jitIn, so few nest.
const jitBridgesFirst = 8

// jitBridgesRoom grows the bridge stack where it is full, which the
// bridge's check finds and leaves the call to Go (jitBridgeLink, which
// such a call makes): its entries copied, its room doubled.
func (s *jitState) jitBridgesRoom() {
	if len(s.bridges) < cap(s.bridges) {
		return
	}
	s.bridges = append(make([]jitBridgeEntry, 0, 2*cap(s.bridges)+jitBridgesFirst), s.bridges...)
}

// jitBridgePop pops the bridge stack's top entry, of the level the bridge
// entered at window base that Go takes over (jitBridgeTake), and returns
// it.
func (s *jitState) jitBridgePop(base int) jitBridgeEntry {
	n := len(s.bridges)
	if n == 0 {
		panic("vm: a level the bridge entered taken with no entry on the bridge stack")
	}
	b := s.bridges[n-1]
	if int(b.base) != base {
		panic("vm: the bridge stack's top entry is not the level taken")
	}
	s.bridges = s.bridges[:n-1]
	return b
}

// jitBridgeForget clears e, whose code is about to close, from the entries of the
// bridge stack that name it: of levels that gave their frames to another
// function's code in tail position, natively, and run e's no more. Every
// way the JIT lets go of an entry the bridge entered closes its code first
// (regCloseUnused) -- replaced in the cache or by an install, dropped for
// room, by the flush, parked and gone, its function or its realm gone, the
// JIT released -- and until then the cache, the parked code or the retired
// list holds it. Kept, the word outlived the entry, which the collector
// freed, and the level's native end (nativegen's levelEnd) read the freed
// memory and added the level's work to a word of whatever its life's place
// held by then. What the level's back edges count toward is lost with the
// code.
func (s *jitState) jitBridgeForget(e *jitRegEntry) {
	for i := range s.bridges {
		if b := &s.bridges[i]; b.e == uintptr(unsafe.Pointer(e)) {
			if jitBridgeForgetCheck != nil {
				jitBridgeForgetCheck(s, b)
			}
			b.e = 0
		}
	}
}

// jitBridgeForgetCheck, which the package's tests set
// (jit_bridgestack_check_test.go) and production code leaves nil, checks
// that the level of a bridge stack entry whose code is about to close does
// not run that code.
var jitBridgeForgetCheck func(s *jitState, b *jitBridgeEntry)

// jitBridgeLink gives cl's code, its register code rc, the link the
// handlers' bridge enters it by (jitRegEntry's in), where nothing of the
// function's needs Go at its entry: a call entry, no suspension, no
// derived constructor's this and no arguments handed on, no captured
// registers -- which the frame's end in Go closes -- and not typed code.
// Calls in tail position it may make: past tailCallDepth they give the
// frame to their callee's code, natively (bridgeIn's TailFrame) or, once
// Go took the level over, by Go (jitRegTailTo), the callee's state the
// frame's from then on (nativeGiven). Arguments kept the bridge gives the
// code, as a native call does (bridgeIn), and its return gives back as
// ret does. Asked as the code is installed for the template, and at a call
// Go makes for the handlers (nativeJITCall), once for each code: not a
// leaf, which the handlers answer in place. The bridge's entries are
// judged by nothing: they cost no round trip through Go, and what a level
// they began makes Go do -- a call of Go, an exit -- is a stretch of the
// code's, judged as any (jitBridgeTake, judgedStretches).
func (r *Runtime) jitBridgeLink(cl *closure, rc *regCode) {
	s := r.jit
	if s != nil && len(s.bridges) == cap(s.bridges) {
		// The bridge's check left the call to Go for want of room.
		s.jitBridgesRoom()
	}
	e := cl.closureCode.jitReg
	if JITBridgeOff || s == nil || e == nil || e.in != nil || e.code == nil || e.invalid || e.p == nil || e.life == nil {
		return
	}
	if e.osrAt != 0 || e.frameOnly {
		// Code for a frame's loop, which Go enters a call of the function
		// at the function's own code from (jitRegCallTier,
		// jitRegReplacedBy), not this.
		return
	}
	fn := cl.fn
	if rc.leaf != regLeafNone {
		// A leaf, whose calls the handlers answer without its code, in
		// place (the bridge's inPlaceCheck), cheaper than its code's entry:
		// given its link as its code is installed, a leaf that appends to
		// a string it captures had each call entered and taken over at its
		// call of Go.
		return
	}
	if fn.Async || fn.Generator || rc.suspends || rc.typed || rc.ncap != 0 || rc.newTarget ||
		e.p.This || e.p.Forwards || e.code.CallEntry() == 0 || cl.reg != rc {
		return
	}
	if l := s.regLinkOf(cl, rc); l.entry != 0 && l.entry == e.code.CallEntry() {
		e.in, e.inEntry = l, l.entry
		e.setBridgeWord()
	}
}

// jitBridgeEnters reports whether the handlers' bridge may enter e's code
// as far as the code's own state says: given its link (jitBridgeLink),
// with code, in the cache and not parked, valid, not for a frame's loop
// alone, and its function not judged slow at its entries, not due to be
// compiled again, nor left to Go as a callee that does not pay. It is the
// predicate the code's entry word is made by (setBridgeWord) and checked
// against in tests (jitBridgeWordsCheck); the state of the runtime -- the
// JIT on, a context free, the frames' limit, the contexts' stack and scope
// -- the bridge's check asks at each call.
func jitBridgeEnters(e *jitRegEntry) bool {
	l := e.life
	return e.in != nil && e.code != nil && e.parked == nil && !e.invalid && !e.frameOnly && e.cached &&
		l != nil && !l.entrySlow && !l.reopt && !l.notNative
}

// setBridgeWord sets e's entry word (jitRegEntry's bridgeWord) from its
// state (jitBridgeEnters): what each event that changes that state calls
// once it has, V8-like as V8's install, deoptimization and flush set the
// code a function's calls jump to, but on the code the template names
// rather than on the function, and with the runtime's state left to the
// check.
func (e *jitRegEntry) setBridgeWord() {
	if jitBridgeEnters(e) {
		e.bridgeWord = e.inEntry
	} else {
		e.bridgeWord = 0
	}
}

// jitBridgeWordOf sets, after an event that changed the function state l
// -- its slow judgment, a compile due again, a callee left to Go -- the
// entry word of the code the cache holds for it (setBridgeWord): the one
// code of the function the bridge may enter, the others out of the cache
// (jitRegEntry's cached) or with no link.
func (s *jitState) jitBridgeWordOf(l *jitEntry) {
	if l == nil || s == nil {
		return
	}
	if e := s.regCache[l.bridgeKey]; e != nil && e.life == l {
		e.setBridgeWord()
	}
}

// jitBoundsWritten has the bridge's next entry make the contexts' bounds
// (jitState's boundsKey), which Go has written.
func (s *jitState) jitBoundsWritten() { s.boundsKey = [2]int64{-1, -1} }

// jitBoundsFor is the contexts' bounds, and the level bound, an entry
// at level idx and frame depth depth makes (jitShareContexts, bridgeIn).
func (r *Runtime) jitBoundsFor(idx, depth int) (abi.Bounds, uint64) {
	s := r.jit
	levelBound := uint64(idx + max(0, r.maxFrames-depth))
	limit, tail := r.jitDepthBounds()
	return abi.Bounds{LevelLimit: min(uint64(len(s.ssaCtxs)), levelBound), TailLevel: uint64(idx + max(0, tailCallDepth-depth)),
		DepthLimit: limit, DepthTail: tail}, levelBound
}

// jitDepthBounds are abi.Bounds' DepthLimit and DepthTail: the frame
// limit and tailCallDepth as depth words' depths, of no level
// (abi.DepthShift).
func (r *Runtime) jitDepthBounds() (limit, tail uint64) {
	return uint64(max(0, r.maxFrames)) << abi.DepthShift, tailCallDepth << abi.DepthShift
}

// jitBoundsCheck, which the package's tests set (jit_bridgeword_check_test.go)
// and production code leaves nil, checks the bounds a bridged level runs
// with against those its entry's level and frame depth make, where the
// bridge kept them (jitState's boundsKey): a write of Go's that left the
// key fails where Go takes the level over.
var jitBoundsCheck func(*Runtime)

// jitBridgeWordsCheck, which the package's tests set
// (jit_bridgeword_check_test.go) and production code leaves nil, checks the
// entry word of every code the cache holds or has parked against the
// code's state (jitBridgeEnters), as the runtime's turn ends, a compile
// in the background is installed and the cache is looked at: an event
// that changed the state and left the word as it was fails every test
// that reaches it. look says the cache is looked at (flush), which a loop
// asks for at every poll.
var jitBridgeWordsCheck func(s *jitState, look bool)

// jitPollCheck, which the package's tests set (jit_poll_check_test.go) and
// production code leaves nil, checks that the code of the level whose loop
// polled in ctx still holds once Go has answered the poll (ssa.GoPoll).
var jitPollCheck func(r *Runtime, ctx *abi.Context)

// jitBridgeStackCheck, which the package's tests set
// (jit_bridgestack_check_test.go) and production code leaves nil, checks
// the bridge stack (jitState's bridges) against the levels the bridge
// entered, where Go takes one (jitBridgeTakeAll), where it makes the
// frames below the callees jitIn runs (jitInMakeFrames) and as the
// runtime's turn ends (jitReturned): an entry for each and no other, in
// order, each naming its level's window; none left when the turn ends.
// It checks the chain of levels whose callees jitIn runs too: each
// level's In words its own and holding its words (abi.InWords' InLevel).
var jitBridgeStackCheck func(r *Runtime, returned bool)

// jitBridgeTakeAll takes over (jitBridgeTake) the level the bridge
// entered at or below ctx's, above the innermost run of Go's (regRunAt):
// what a call of Go from native code does first while one is not taken
// (bridged), but for an operation that reads its operands alone
// (jitGoTakes). There is one at most: the code it runs calls the handlers
// only through Go, which takes it first. Not bounded by the levels whose
// run's frame is set (regRuns' f), which a level a run has left may still
// have: the walk stopped there, the level the native callee's call of Go
// was of not taken, and the call left to an exit.
func (r *Runtime) jitBridgeTakeAll(ctx *abi.Context) {
	s := r.jit
	if jitBridgeStackCheck != nil {
		jitBridgeStackCheck(r, false)
	}
	for i := min(int(jitLevelOf(ctx).Index()), len(s.ssaCtxs)-1); i >= s.regRunAt; i-- {
		if c := s.ssaCtxs[i]; s.jitBridgedCtx(c) != nil {
			s.bridgeTakes[0]++
			// The call of Go jitIn did not make for want of the take, its
			// census's (jitInGoCall).
			s.takenFor = uintptr(unsafe.Pointer(ctx))
			if h := r.jitTest.takeOp; h != nil {
				h(ctx.GoOp)
			}
			r.jitBridgeTake(i, s.jitBridgedCtx(c))
			return
		}
	}
}

// jitBridgeFrame makes the frame of the level whose context is c, of
// closure cl, its header's (jitBridgeOwn), b its bridge stack's entry,
// which
// the handlers of native context n entered with no frame of their own
// (enterLevel), theirs, as their call handler makes one (enter): the Go
// frame at the runtime's depth, one more, its closure, function and
// window, its kind a call's, a construction's (the entry's ctor: its
// new.target its function) or an entered frame's with the arguments it
// keeps on the argument stack (the entry's kept); the native context's
// depth one more, its top frame this one (nativeSetState). A level a call
// of which by the handlers made a frame of theirs already (the entry's
// framed) has it. The entry's words are the entered function's: its kept
// and ctor the level's too, as neither a construction nor code that keeps
// its arguments gives its frame up. Code a call in tail position gave the
// frame to natively may keep arguments the entry says nothing of, its own
// call's, in the level's argument area (args), its closure's code saying
// so: the frame's from there (jitBridgeGivenArgs). So may it read
// new.target, undefined: the bridge enters no such code.
//
//go:nocheckptr
func (r *Runtime) jitBridgeFrame(n *nativeCtx, c *abi.Context, own jitBridgeLevel, b jitBridgeEntry) {
	cl := own.cl
	if b.framed != 0 {
		// A call it made by the handlers made it a frame of theirs
		// (nativegen's levelFrame): the native context's top frame. A
		// call in tail position deep in the stack may have given the
		// frame to another function's code natively since (bridgeIn's
		// TailFrame; the context's Given), after which the frame's state,
		// which levelFrame made, names the function the bridge entered: the
		// state of the one whose closure the frame holds now, cl, as Go's
		// give of a run's frame makes it (jitRegTailTo). The closure's
		// address in the state is not asked (levelFrame); where only a
		// native callee gave its frame, the state is made what it was.
		// The frame's pc is none there: the call of Go or the exit the level
		// is taken at writes it before anything reads it.
		if c.Given != 0 && b.kept == 0 && b.ctor == 0 {
			c.Given = 0
			wb := int(jitLevelOf(c).Base())
			f := (*frame)(nativePtr(&n.nf))
			r.regGive(f, r.stack[wb].Object(), cl, cl.reg, wb, n)
			f.pc = 0
			if cl.reg.args {
				// Made first, if Go has not made it (nativeMakeTop): a
				// frame that keeps arguments is not one Go makes of its
				// record.
				r.nativeMakeTop(n)
				r.jitBridgeGivenArgs(f, c, own, wb)
			} else if cl.reg.newTarget {
				// As the interpreter's give writes it (regTailTo): a call's
				// frame made without one says nothing of it.
				f.newTarget = Undefined
			}
		}
		return
	}
	wb := int(jitLevelOf(c).Base())
	rc := cl.reg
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
	f.callee = r.stack[wb].Object()
	f.base = wb
	f.pc = 0
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
	if f.thisRef != nil || f.withScopes != nil || f.evalVars != 0 || f.native != "" || f.args != nil {
		regClearFrame(f)
	}
	f.newTarget = Undefined
	f.regKind = regFrameCall
	if b.kept != 0 {
		// The arguments enter's copy kept on the argument stack (keepArgs),
		// one fewer than the entry's kept.
		k := int(b.kept) - 1
		f.regKind = regFrameEnter
		top := len(r.argStack)
		f.args = r.argStack[top-k : top : top]
		p := int(rc.params)
		f.locals = r.stack[wb+2 : wb+2+p : wb+2+p]
	}
	if b.ctor != 0 {
		f.regKind = regFrameConstruct
		f.newTarget = Obj(f.callee)
	}
	if rc.args && b.kept == 0 {
		r.jitBridgeGivenArgs(f, c, own, wb)
	}
	if n.framed == n.depth {
		n.framed++
	}
	n.depth++
	n.topOK = 0
	nativeSetState(n, uintptr(unsafe.Pointer(&r.stack[wb])), f, cl, rc)
}

// jitBridgeGivenArgs gives f, the frame of the level whose context is c and
// whose window is at wb, own its words, the arguments its code keeps, which
// a call in tail position gave it with the frame of the function the bridge
// entered (mir's windowTailJump): copied from the level's argument area,
// which an exit lays the interpreter's registers over, to the argument
// stack's top, where the frame's end takes them from as it takes those
// regEnterW kept. Code that hands them on (ir.Program's Forwards), which
// the bridge enters none of (jitBridgeLink), reads them, its level Go's from
// here, where Go's entry puts them (mir's ownArgs): put there too.
//
// The area holds them all. Such a call stages its function, its receiver
// and its arguments in the context (abi.Context's GoArgs), one of more than
// abi.MaxGoArgs-1 operands leaving native code before it gives anything up
// (mir's tailDeep, whose calls of every kind go through it: to a function
// known or generic, through Function.prototype.call, by the VM's linkTail),
// and Go gives no frame to code that keeps its arguments (regTailGives); a
// give after a give is the same call. And a take reads the area before an
// exit lays anything over it. There is no other place to read them from: a
// level that breaks either rule panics.
func (r *Runtime) jitBridgeGivenArgs(f *frame, c *abi.Context, own jitBridgeLevel, wb int) {
	args, argc, ok := r.jitBridgeArgs(c, own, wb)
	if !ok || len(args) != argc {
		panic(fmt.Sprintf("vm: the frame of %q, given by a call in tail position: %d of its %d arguments in the level's area", own.cl.fn.Name, len(args), argc))
	}
	at := len(r.argStack)
	r.argStack = append(r.argStack, args...)
	f.args = r.argStack[at:len(r.argStack):len(r.argStack)]
	p := int(own.cl.reg.params)
	f.locals = r.stack[wb+2 : wb+2+p : wb+2+p]
	f.regKind, f.newTarget = regFrameEnter, Undefined
	if own.e.p.Forwards {
		jitForwardEntry(c, f.args)
	}
	r.jit.bridgeGivenArgs++
}

// jitBridgeArgs is the arguments in the argument area of the level own, one
// the bridge entered in context c, its window at wb (mir's argsEntry), and
// their count in its header, which is more than the area's where the bridge
// entered the code with more than abi.MaxGoArgs: found as jitArgArea finds
// them by a context, false where its code keeps none or an exit has laid
// the interpreter's frame over them.
func (r *Runtime) jitBridgeArgs(c *abi.Context, own jitBridgeLevel, wb int) (area []Value, argc int, ok bool) {
	if own.e == nil || own.e.code == nil || own.si < 0 {
		return nil, 0, false
	}
	fr := own.e.code.Frame()
	if own.ctx && jitExpanded(c, fr) {
		return nil, 0, false
	}
	count, mark := jitStackHeaderAt(r, own.si, fr, abi.LevelArgc), jitStackHeaderAt(r, own.si, fr, abi.LevelArgcRef)
	if count == nil || mark == nil || *(*unsafe.Pointer)(unsafe.Pointer(mark)) == unsafe.Pointer(&jitNoArgArea) {
		return nil, 0, false
	}
	argc = int(*count)
	at, n := wb+int(fr.CallRegs), min(argc, abi.MaxGoArgs)
	if at+n > len(r.stack) {
		return nil, argc, false
	}
	return r.stack[at : at+n : at+n], argc, true
}

// jitFrameArgsCheck, which the package's tests and the verifier's build set
// (jitVerifyFrameArgs) and production code leaves nil, checks the arguments
// of a frame made of a level the bridge entered: where Go has just taken
// the level over (jitBridgeTake), and where Go makes the frames below a
// callee the handlers run for it (jitInMakeFrames).
var jitFrameArgsCheck func(r *Runtime, f *frame, c *abi.Context, own jitBridgeLevel, wb int, where string)

// jitVerifyFrameArgs is jitFrameArgsCheck: frame f, of the level own in
// context c, its window at wb, keeps arguments exactly where the code the
// level runs does, as many as the level's header says, those in its argument
// area word for word, and code that hands them on finds them, its level
// Go's, where Go's entry puts them. A frame made with the arguments of
// another function than the one that runs in it, the one the bridge entered
// or one that gave the frame up, panics there, not at some later read of
// arguments.
func jitVerifyFrameArgs(r *Runtime, f *frame, c *abi.Context, own jitBridgeLevel, wb int, where string) {
	fail := func(why string, got, want int) {
		panic(fmt.Sprintf("vm: the frame of a bridged level of %q, %s: %s: %d arguments in the frame, %d in the level's area", own.cl.fn.Name, where, why, got, want))
	}
	if f.cl != own.cl {
		fail("another function's", len(f.args), 0)
	}
	if own.cl.reg.newTarget && f.regKind != regFrameConstruct && !f.newTarget.IsUndefined() {
		fail("a new.target no call gave", len(f.args), 0)
	}
	if !own.cl.reg.args {
		if len(f.args) != 0 {
			fail("arguments kept for code that keeps none", len(f.args), 0)
		}
		return
	}
	area, argc, ok := r.jitBridgeArgs(c, own, wb)
	if !ok {
		fail("no argument area", len(f.args), 0)
	}
	if f.regKind == regFrameCall {
		fail("a call's frame, which keeps none", len(f.args), argc)
	}
	if len(f.args) != argc {
		fail("their count differs", len(f.args), argc)
	}
	if own.e.p.Forwards && r.jit.jitBridgedCtx(c) == nil {
		in := c.Ins()
		if int(in.RootArgc) != len(f.args) {
			fail("their count for the calls it hands them on to differs", int(in.RootArgc), len(area))
		}
		var argBuf [abi.MaxGoArgs]Value
		for i, x := range jitRootArgsInto(c, argBuf[:], len(area)) {
			if x != area[i] {
				fail(fmt.Sprintf("argument %d it hands on differs", i), len(f.args), len(area))
			}
		}
	}
	for i := range area {
		if f.args[i] != area[i] {
			fail(fmt.Sprintf("argument %d differs", i), len(f.args), len(area))
		}
	}
}

// nativeStateCheck, which the package's tests set and production code
// leaves nil, checks the state a native loop keeps of a frame of its own
// -- s, or native context n's top frame's -- where a frame given to
// another function's code in place (nativeGiven) may have left it the
// code's it was given from: at Go's take of a level the bridge entered,
// at the end of a stretch of a level the loop runs, where Go ends such a
// frame or goes on with it in place, at a give by Go (where), and as
// Go makes the frames calls of Go put off for a read of the stack
// (stackWalkCheck, jitMakeLazyFrames). Asked from the JIT's files alone:
// the build without it, which gives no frame away so, is main's code.
var nativeStateCheck func(r *Runtime, n *nativeCtx, s *regState, where string)

// stackWalkCheck, which the package's tests set, checks the state of the
// native loops' frames as Go makes the frames put off for a read of the
// stack (nativeStateCheck).
var stackWalkCheck func(r *Runtime)

// jitBridgeTake makes level idx, the bridge's entry of the code from the
// handlers of native context n, a run of Go's, as jitRegStretch makes one
// before it enters the code: the callee's frame made (it is n's top), the
// level's run and its stretch (regRuns, regBridge), the run calls of Go
// are of, its context a run's that Go entered (no ReturnTo, not a native
// call's), and the code's hold, which the stretch's end lets go of. Its
// entry is the bridge's, no round trip through Go, which counted the call
// in the function's link (LinkIn): no start of the function's again, nor
// a stretch its code is judged by (judgedStretches), as the call of Go or
// the exit it is taken over at is.
func (r *Runtime) jitBridgeTake(idx int, n *nativeCtx) {
	if jitBoundsCheck != nil {
		jitBoundsCheck(r)
	}
	s := r.jit
	c := s.ssaCtxs[idx]
	// Its own words -- its window, operands' first and code -- which its
	// context holds only where it made the call of Go itself: those of a
	// native callee of it otherwise, found by the frame records from the
	// top down (jitBridgeOwn), put in its context for the take and the
	// top's given back after it, where the call goes on reading them. No
	// view of any level is made.
	own, ok := r.jitBridgeOwn(c)
	if !ok {
		// The records do not reach the level: its views made, its context
		// its own level's words again (jitLevelViews), read from there.
		r.jitLevelViews(idx)
		own = r.jitBridgeCtxLevel(c)
	}
	if own.e == nil {
		// A breach (jitRegLevelCode). The level goes on in native code
		// after the take, and what Go makes of it from here -- its stack's
		// top, its records at an exit, its end -- is its code's: there is
		// none to go on with, and its function's code now would be a
		// guess. As where the bridge stack does not name the level
		// (jitBridgePop), the engine stops before it writes anything.
		panic("vm: a level the bridge entered names no code of its")
	}
	c.Native = 0
	s.bridged--
	// Its entry on the bridge stack, the top: what the level is, from
	// here its frame's.
	b := s.jitBridgePop(int(jitLevelOf(c).Base()))
	// The level the handlers entered with no frame of their own (their
	// call handlers' enterLevel): its frame theirs from here, made as
	// their call makes one, the native context's top frame, which ends
	// as their frames end (nativeEndFrame), its record the one the call
	// wrote.
	r.jitBridgeFrame(n, c, own, b)
	top := r.nativeTop(n.st, n)
	f, rc := top.f, top.c
	if jitFrameArgsCheck != nil {
		jitFrameArgsCheck(r, f, c, own, top.wb, "taken over by Go")
	}
	// The code the level runs, which its frame record names, or its
	// context where it is the top (jitBridgeOwn), as a native call's
	// level's is found: its function's may be other code, or none, where
	// Go invalidated or let go of it while the level was under way -- a
	// call of Go the handlers made for it (jitIn) runs any code.
	e := own.e
	e.runs++
	e.life.takes++
	// From here a stretch of Go's, but no entry of the function's: the
	// bridge's entry counted the call already, in the link (LinkIn), as a
	// native caller's -- how often the code ran, which its uses and its
	// compiles again are reckoned by -- and the stretch is judged by what
	// the level makes Go do, the call of Go or the exit it is taken over
	// at and those after, not by an entry (judgedStretches): the bridge
	// entered it at no round trip's cost. Counted as a start and an entry
	// too, every level taken had been two or three invocations of its
	// function where one ran, its compile again due that much sooner; and
	// judged as an entry, a body of a few dozen instructions the bridge
	// entered, which made a call of Go at each call, had been two stretches
	// a call, and judged slow.
	s.entries++
	s.ssaEntries++
	// The clock the level began at, its entry's.
	edges := int(b.edges)
	if idx >= len(s.goRuns) {
		s.goRuns = append(s.goRuns, make([]jitGoRun, idx+1-len(s.goRuns))...)
	}
	s.goRuns[idx] = jitGoRun{}
	if idx >= len(s.regRuns) {
		s.regRuns = append(s.regRuns, make([]jitRegRun, idx+1-len(s.regRuns))...)
	}
	run := &s.regRuns[idx]
	run.f, run.c, run.e = f, rc, e
	run.wb, run.win, run.osr, run.edges, run.rpc, run.stretch = top.wb, uintptr(unsafe.Pointer(&r.stack[top.wb])), false, edges, -1, edges
	run.leave, run.gives, run.given, run.awaited = false, true, false, 0
	run.judges = e.life.loopRetried
	run.own, run.root, run.ipc = 0, 0, 0
	if idx >= len(s.regBridge) {
		s.regBridge = append(s.regBridge, make([]jitStretch, idx+1-len(s.regBridge))...)
	}
	// The stack's top where the call entry left it, the frame's end
	// (jitLevelTop), or past it at its native callees' frames: the frame
	// the entry made with the level's parameters alone is the code's
	// still, and the handlers find the level's core below its end, its
	// native callee's window there. Raised past the registers of its
	// frame of Go's, the top had put the next native callee's window past
	// the frame's end.
	saved, raised := r.stackTop, -1
	if end := own.si + e.frameEnd(); own.si >= 0 && end > saved && end <= len(r.stack) {
		r.stackTop, r.stackHigh, raised = end, max(r.stackHigh, end), end
	}
	s.regBridge[idx] = jitStretch{f: f, c: rc, e: e, ctx: c, idx: idx, top: idx, wb: top.wb, edges: edges, saved: saved, raised: raised, before: r.jitRunBegin(idx, edges), bridged: s.bridged, inNC: s.inNC, nc: n}
	// The level's own window and operands' first, as a run's entry notes
	// them (jitViewOwn): what views of the levels above it made later put
	// back in its context (jitTopViews), not those of whatever run had the
	// context before. Taken by the records, its context holding its native
	// callee's words, it had left an earlier run's there, which a view made
	// after the take wrote into its context as its own.
	vr := s.jitViewRunOf(idx)
	vr.own, vr.locals, vr.stack = own.si >= 0, top.wb, own.si
	s.bridged = 0
	// The level's calls by the handlers made on this loop's native context
	// (jitIn), its frame the loop's top frame.
	s.inNC = jitInNCFor(n, f, rc)
	s.ssaCtx = c
	// Not regPending, which a run Go enters clears as its stretch begins:
	// the stretch Go takes over here began natively, and what a call of Go
	// its code made leaves pending (jitRegGoCallNested) the exit that
	// follows takes -- cleared, Go made the call again at that exit.
	c.ReturnTo = 0
	// No native caller now, as its code reads it (abi.LevelDepth's low
	// bit, mir's calledNatively): Go's.
	if (!own.ctx || jitLevelOf(c).Code()&abi.CodeKept == 0) && own.si >= 0 && e != nil && e.code != nil {
		if slot := e.code.Frame().Header[abi.LevelDepth]; slot >= 0 && uint(own.si+int(slot)) < uint(len(r.stack)) {
			p := &r.stack[own.si+int(slot)]
			jitSetSlotWord(p, jitSlotWord(p)|1)
		}
	} else if own.ctx {
		r.jitSetHeader(c, abi.LevelDepth, r.jitHeaderWord(c, abi.LevelDepth)|1)
	} else if own.si >= 0 && e.code != nil {
		if p := jitStackHeaderAt(r, own.si, e.code.Frame(), abi.LevelDepth); p != nil {
			*p |= 1
		}
	}
	jitLevelOf(c).SetLive(0)
	if nativeStateCheck != nil {
		nativeStateCheck(r, n, nil, "take")
	}
}

// nativeJITExit goes on where the code of a level the native loop runs
// left for Go (retDone 3), in native context n, whose base state is st: a
// level the bridge entered, which Go takes over first (jitBridgeTake), or
// one whose stretch the loop entered (nativeLevelGoOn). Its stretch ended
// and how it left handled, as jitRegRun's driver handles it (jitDriveRest),
// the level goes on natively in its next stretch, which the loop enters
// (nativeLevelGoOn), or in place, its frame the handlers' from the register
// pc its code left it at, or it ends as the handlers' frames end in Go
// (nativeEndFrame): a frame of the loop's, the run's state kept from one
// stretch to the next (the level's stretch's drive), no loop of Go's of its
// own.
// It reports what nativeEnd does.
//
// Its functions hold what the code left (Runtime.below).
func (r *Runtime) nativeJITExit(st *regState, n *nativeCtx) (Value, bool) {
	b := r.below
	r.below = belowHolds
	v, done := r.nativeJITExited(st, n)
	r.below = b
	return v, done
}

// nativeJITExited is what nativeJITExit does.
func (r *Runtime) nativeJITExited(st *regState, n *nativeCtx) (Value, bool) {
	s := r.jit
	if s.levelRet != 0 {
		// The frame of a level Go unwound as a frame of the loop returned
		// natively, to its record's continuation (levelBack).
		s.levelRet = 0
		return r.jitLevelReturned(n)
	}
	c := (*abi.Context)(nativePtr(&n.jitCtx))
	idx := int(jitLevelOf(c).Index())
	n.jitCtx = 0
	// The entry the last callee jitIn ran on this context was made from
	// (jitE): let go of, so that the context, which the pool keeps, keeps
	// no closure past its call.
	n.jitE = regCallCache{}
	if s.jitBridgedCtx(c) != nil {
		s.bridgeTakes[1]++
		r.jitBridgeTake(idx, n)
	}
	jst := s.regBridge[idx]
	s.regBridge[idx] = jitStretch{}
	// What the stretch ended with where Go could not go on after a callee
	// jitIn ran (jitInEnd), else nothing: the code left.
	err := s.levelErr
	s.levelErr = nil
	return r.nativeJITExitEnd(n, idx, jst, err)
}

// nativeJITExitEnd is nativeJITExit's end of the stretch jst of the level
// in context idx, which its code left with err, in native context n: the
// stretch's end (jitRegStretchEnd) and the level's run from there -- and
// the same once the levels Go unwound in the stretch as frames of the loop
// have ended (jitUnwindRoot).
func (r *Runtime) nativeJITExitEnd(n *nativeCtx, idx int, jst jitStretch, err error) (Value, bool) {
	s := r.jit
	top := r.nativeTop(n.st, n)
	// The run's drive: the one its stretch carries where the loop entered
	// it (nativeLevelGoOn), else, at the level's first exit, its run begun
	// here, as the bridge's, in a drive of this exit's own, which a stretch
	// the loop enters takes into one of the pool's: most levels end at
	// their first exit, a return or a deoptimization, and keep none.
	var first jitDrive
	pooled := jst.drive
	d := pooled
	if d == nil {
		first = jitDrive{f: jst.f, c: jst.c, e: jst.e, wb: jst.wb, at: -1, gives: true}
		d = &first
	}
	jst.inLoop = true
	s.unwindNC = n
	ctx, ret, ok, nc, ne := r.jitRegStretchEnd(&jst, err)
	s.unwindNC = nil
	if s.unwindBegun {
		// Go made the native calls' levels past the stretch's frames of
		// the loop, which goes on with the innermost from where it left;
		// the stretch goes on once they have ended (jitUnwindRoot).
		s.unwindBegun = false
		u := s.unwinds[len(s.unwinds)-1]
		return r.jitUnwindFinish(u, u.cur, s.ssaCtxs[u.levels[u.cur].ctx])
	}
	if s.inFlight() && !d.entered {
		// A check, as Go's entry of a call is (jitRegEnter): compiles done
		// in the background installed now, the level going on in the code
		// that replaced its own where it may (jitDriveStepBegin). A run Go
		// entered had its check there.
		r.jitDrain()
	}
	pc, v, done, err, end := r.jitDriveRest(d, ctx, ret, ok, nc, ne)
	for !end {
		ipc, p, w, fin, ferr, stop, enter := r.jitDriveStepBegin(d)
		if !enter {
			pc, v, done, err, end = p, w, fin, ferr, stop
			continue
		}
		// The drive a stretch the loop enters carries: the pool's, the
		// first exit's copied to one (never the first exit's own, which
		// stays this call's).
		goOn := pooled
		if goOn == nil {
			goOn = s.jitDriveNew()
			*goOn = first
		}
		if r.nativeLevelGoOn(n, goOn, ipc) {
			return Undefined, false
		}
		if pooled == nil {
			s.jitDriveFree(goOn)
		}
		pc, v, done, err, end = r.jitDriveRest(d, nil, Undefined, false, d.c, d.e)
	}
	// The run is over: its state let go of, nothing of it kept past it.
	f, dc, nest := d.f, d.c, d.nest
	if pooled != nil {
		s.jitDriveFree(pooled)
	}
	r.jitRegDueBack(f)
	if nest && err == nil && !done {
		// A frame's run at a loop's header in a native loop of its own
		// (jitRegLoopNest), which gives the pc back: the loop's run over.
		s.nestLeft, s.nestPC = true, pc
		return Undefined, true
	}
	// The code of the closure the frame was given to, where native code
	// gave it to another function's (jitRegTailTo), as jitRegRun takes it.
	code := dc
	if !code.typed && f.cl.reg != code {
		code = f.cl.reg
	}
	if err == nil && !done {
		// On in place, the frame the handlers' from register pc pc of its
		// code -- the given code's where it was given -- as the
		// interpreter goes on with a frame its code leaves (jitRegRun),
		// in the template's tier: a frame of the loop's like any other,
		// whose end its callers meet as the handlers' frames' ends.
		top.c, top.cl = code, f.cl
		top.wb = f.base - int(code.locals)
		top.regs = regWindow(r.stack, top.wb)
		top.err = nil
		nativeSetTop(n, uintptr(unsafe.Pointer(top.regs)), f, code)
		n.ip = uintptr(code.code) + uintptr(pc)*8
		n.top, n.topOK = top, 1
		if nativeStateCheck != nil {
			nativeStateCheck(r, n, top, "stretch end, in place")
		}
		return Undefined, false
	}
	if code != dc && len(f.openUpvalues) != 0 {
		// Its captures closed as the frame ends, as jitRegRun closes them.
		r.regCloseUpvalues(f)
	}
	if err != nil {
		v = Undefined
	}
	top.err = err
	// A frame Go gave in place by an instruction the stretch left to it
	// (regTailTo), which ends with errRegRestart: its state the callee's
	// as the loop takes the frame back, as nativeEndFrame makes it.
	r.nativeRestartEnds(top, n)
	if nativeStateCheck != nil {
		nativeStateCheck(r, n, top, "stretch end")
	}
	return r.nativeEndFrame(top, n, v)
}

// nativeLevelGoOn begins the next stretch of the level whose run the loop
// drives as d, from instruction ipc of its code or where d resumes, and has
// the loop enter it: its stretch kept as the bridge's level's is
// (regBridge), carrying the run's drive, d, one of the pool's (jitDriveNew) -- native context n's
// next entry its code's (jitLevelEnter, through enterAt) in the context the
// code is entered with, retDone 3 so that whatever the code leaves for
// comes back as the level's (nativeJITExit). It reports false where the
// stretch is not begun: no context, or no entry where the code goes on,
// the code closed.
func (r *Runtime) nativeLevelGoOn(n *nativeCtx, d *jitDrive, ipc int) bool {
	s := r.jit
	st, ok := r.jitRegStretchBegin(d.f, d.c, d.e, d.wb, ipc, d.at, d.resume, d.loop, d.gives)
	if !ok {
		return false
	}
	ctx, at := st.ctx, uintptr(0)
	if d.resume != 0 {
		s.jitWaitOver(st.idx)
		ctx = r.jitResumeIn(st.ctx, s.ssaCtxs[s.calleeCtxOf(st.idx)])
		at = d.e.code.ResumeAddress(d.resume, ctx)
	} else {
		at = d.e.code.EntryAddress(ipc)
		// The homes the entry reads, which its code does not copy
		// (jit's CopyHomes).
		d.e.code.CopyHomes(ipc, ctx)
	}
	if at == 0 {
		// The code closed under the frame, which Run and Resume refuse:
		// the stretch ended with that, as jitRegStretch ends it.
		r.jitRegStretchEnd(&st, jit.ErrClosed)
		return false
	}
	if st.idx >= len(s.regBridge) {
		s.regBridge = append(s.regBridge, make([]jitStretch, st.idx+1-len(s.regBridge))...)
	}
	st.drive, st.nc = d, n
	s.regBridge[st.idx] = st
	// The level's calls by the handlers made on this loop's native context
	// (jitIn), its frame the loop's top frame.
	s.inNC = jitInNCFor(n, d.f, d.c)
	st.ctx.LevelAt, st.ctx.Ins().LevelArg = at, uintptr(unsafe.Pointer(ctx))
	n.jitCtx = uintptr(unsafe.Pointer(st.ctx))
	n.enterAt = jitLevelEnterAddr()
	n.retDone = 3
	return true
}

// jitInNCFor is the native context the calls a level makes by the
// handlers are made on (jitState's inNC, jitIn's) while the native loop of
// native context n runs it, its frame f running c: n, its top frame f's
// state's for c, the frame's own code -- not one given away by a call in
// tail position, which its frame's state does not describe -- or 0, none:
// every call of Go a call of Go. A run's level of a function with calls in
// tail position, which may give its frame away natively, makes none of its
// own calls by the handlers (jitIn checks), but its native callees do.
func jitInNCFor(n *nativeCtx, f *frame, c *regCode) uintptr {
	if f.cl.reg != c || c.typed || n.rc != uintptr(unsafe.Pointer(c)) || n.nf != uintptr(unsafe.Pointer(f)) {
		return 0
	}
	return uintptr(unsafe.Pointer(n))
}

// jitLevelEnter is where the native loop enters a level's code
// (nativeLevelGoOn): the code at the native context's jitAt, its
// jitArg in the code's context register. Never called from Go.
func jitLevelEnter()

// jitLevelEnterAddr is jitLevelEnter's address.
func jitLevelEnterAddr() uintptr

// jitCtxStub is the first context's Prev (jitGrowContexts): an
// abi.Context as far as its Next, which is the first context, its frame
// addresses (Locals, Stack) nil.
type jitCtxStub struct {
	_    [unsafe.Offsetof(abi.Context{}.Next)]byte
	next unsafe.Pointer
	// Never compared: no equality function made for it (layouteq.txt).
	_ [0]func()
}

// JITBridgeCounts is how many calls the register interpreter's handlers
// made of optimized code by the bridge, how many they left to Go for want
// of a context free, and how many runs Go did not enter for the same want
// (the context limit's cliff, which a tool's report shows).
func (r *Runtime) JITBridgeCounts() (ins, noContext, goNoContext uint64) {
	if s := r.jit; s != nil {
		return s.bridgeIns, s.bridgeNoCtx, s.noContext
	}
	return 0, 0, 0
}

// JITBridgeNewToGo is how many constructions baseline code's handlers made
// the object of and then left to Go, the bridge's check refusing the
// constructor's code (jitState's bridgeNewToGo).
func (r *Runtime) JITBridgeNewToGo() uint64 {
	if s := r.jit; s != nil {
		return s.bridgeNewToGo
	}
	return 0
}

// jitBridgeClean clears, as the runtime's turn ends with no frame running
// (jitReturned), what the levels the bridge entered since the last look
// left in the contexts they ran in -- their closures, captured bindings,
// cells, keeps, receivers, results and records, which a run Go entered
// clears at its stretch's end (jitRegStretchEnd) and a level that
// returned natively never does -- so that the contexts keep no function
// or object alive past its use.
func (s *jitState) jitBridgeClean() {
	if s.bridgeIns == s.bridgeCleaned || s.ctxTop != 0 {
		return
	}
	s.bridgeCleaned = s.bridgeIns
	for _, c := range s.ssaCtxs {
		if jitLevelOf(c).Code() == 0 && c.FrameThis == nil && c.LongRecords == nil && c.LevelCellsKeep == nil && (c.In == 0 || c.Ins().Kept.Valid == 0) {
			// Nothing ran in it since the last clearing: a level's header
			// words are its frame's, stale past the stack's top as any
			// frame's slots are.
			continue
		}
		c.LongRecords = nil
		jitLevelOf(c).SetCode(0)
		c.FrameThis, c.LevelCellsKeep = nil, nil
		if c.In != 0 {
			// A header an expansion kept, read no more: nothing runs.
			c.Ins().Kept = abi.HeaderKept{}
		}
		c.Ret = 0
		c.This, c.RetValue, c.Instance = abi.Slot{}, abi.Slot{}, abi.Slot{}
	}
}

// jitEntriesClean lets go of, as the runtime's turn ends with no frame
// running (jitReturned), the cache entry each native context the runtime
// keeps for its next run made its last callee's frame from (nativeCtx's
// jitE): the callee's closure and register code, which jitIn and the
// native Call write there at each call they make and an exit clears
// (nativeJITExit), but a call that returned natively left. A pooled
// context had kept a closure of a realm the host dropped, and the realm
// with it, for as long as no exit came on it.
func (r *Runtime) jitEntriesClean() {
	for _, st := range [...]*regState{r.regFree, r.regFreeTyped} {
		for ; st != nil; st = st.next {
			if n := st.native; n != nil && n.jitE.cl != nil {
				n.jitE = regCallCache{}
			}
		}
	}
}

// jitDriveNew is a drive for a level's run the native loop enters a
// stretch of (nativeLevelGoOn), from the pool where it has one.
func (s *jitState) jitDriveNew() *jitDrive {
	if n := len(s.drivesFree); n != 0 {
		d := s.drivesFree[n-1]
		s.drivesFree = s.drivesFree[:n-1]
		return d
	}
	return new(jitDrive)
}

// jitDriveFree gives d, a drive of the pool's (jitDriveNew), back, its
// run over: cleared, so that it keeps nothing of the run.
func (s *jitState) jitDriveFree(d *jitDrive) {
	*d = jitDrive{}
	s.drivesFree = append(s.drivesFree, d)
}

// The offsets of a level's context's words jitLevelEnter reads: its
// LevelAt and In, and its In words' LevelArg.
const (
	jitLevelAtOff  = unsafe.Offsetof(abi.Context{}.LevelAt)
	jitLevelInOff  = unsafe.Offsetof(abi.Context{}.In)
	jitLevelArgOff = unsafe.Offsetof(abi.InWords{}.LevelArg)
)

// jitBridgeLevel is the words of a level the handlers' bridge entered,
// as the take reads them (jitBridgeOwn): its operands' first, by its
// index in the VM's stack (-1 for none), its code, the state of the call
// it makes, if it makes one, and its closure, its header's.
type jitBridgeLevel struct {
	si int
	e  *jitRegEntry
	st *abi.CallState
	cl *closure
	// ctx says the words are its context's, the level the top: its header
	// read through the context, which holds the copy an exit kept of an
	// expanded frame's (jitHeaderIn).
	ctx bool
}

// jitBridgeOwn is the words of the level whose context is c, which the
// handlers' bridge entered, found with no write of any context: c's own
// where the level made the call of Go itself, else by the frame records
// from the top level c names down to the level's window, its Base, which
// the record of the level just above it names -- its operands' first, its
// code, its call's state. Its closure is its header's at its operands'
// first. False where the records do not reach it. Its words travel with
// the take as arguments (jitBridgeFrame, the stack's top, the header's
// depth bit): written into the run's context, which holds the top's while
// the call goes on in it, a span of the take had had the context name
// another level.
func (r *Runtime) jitBridgeOwn(c *abi.Context) (jitBridgeLevel, bool) {
	s := r.jit
	lv := jitLevelOf(c)
	wb := int(lv.Base())
	if wb < bytecode.RFrameRecRegs || wb >= len(r.stack) {
		return jitBridgeLevel{}, false
	}
	win := uintptr(unsafe.Pointer(&r.stack[wb]))
	var e *jitRegEntry
	if id := c.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
		e = s.regSelves[id]
	}
	if uintptr(lv.Locals()) == win {
		if lv.Code()&abi.CodeKept == 0 && e != nil && e.code != nil {
			if si, ok := r.jitStackIndex(uintptr(lv.Stack())); ok {
				if slot := e.code.Frame().Header[abi.LevelClosure]; slot >= 0 && uint(si+int(slot)) < uint(len(r.stack)) {
					if cl := (*closure)(jitSlotPtr(&r.stack[si+int(slot)])); cl != nil {
						return jitBridgeLevel{si: si, e: e, cl: cl, ctx: true}, true
					}
				}
			}
		}
		return r.jitBridgeCtxLevel(c), true
	}
	l := jitScanLevel{region: uintptr(lv.Stack()), window: uintptr(lv.Locals()), e: e}
	for range len(r.stack) {
		at, in := r.jitScanRecordAt(l)
		if !in {
			return jitBridgeLevel{}, false
		}
		w, ok := r.jitRegWalk(at)
		if !ok {
			return jitBridgeLevel{}, false
		}
		if w.window == win {
			si, ok := r.jitStackIndex(w.stack)
			if !ok || w.e == nil || w.e.code == nil {
				return jitBridgeLevel{}, false
			}
			slot := w.e.code.Frame().Header[abi.LevelClosure]
			if slot < 0 || uint(si+int(slot)) >= uint(len(r.stack)) {
				return jitBridgeLevel{}, false
			}
			cl := (*closure)(jitSlotPtr(&r.stack[si+int(slot)]))
			if cl == nil || cl.reg == nil {
				return jitBridgeLevel{}, false
			}
			s.takesOwnByRecords++
			return jitBridgeLevel{si: si, e: w.e, st: w.st, cl: cl}, true
		}
		l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
	}
	return jitBridgeLevel{}, false
}

// jitBridgeCtxLevel is the words of the level c holds as its own: its
// operands' first, the code it names -- nil a breach (jitRegLevelCode) --
// and its closure.
func (r *Runtime) jitBridgeCtxLevel(c *abi.Context) jitBridgeLevel {
	own := jitBridgeLevel{si: -1, e: r.jitRegLevelCode(c), cl: r.jitCtxClosure(c), ctx: true}
	if si, ok := r.jitStackIndex(uintptr(jitLevelOf(c).Stack())); ok {
		own.si = si
	}
	return own
}
