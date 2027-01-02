//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/spanclock"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Native code made from register code (docs/register-interpreter.md,
// "Tiering to the JIT"): a function's register code lowered
// (compile.LowerReg), built with its feedback (jitRegFeedback), optimized
// and compiled by the JIT's backend (jitRegFor), and run on the register
// frame's window in place (jitRegRun), its exits going on in the register
// interpreter's frame: a host exit runs the register instruction whole by
// the interpreter's slow paths (regWhole) and native code goes on at the
// next entry; a deoptimization, and an exit after which the code has no
// entry, have runReg run the rest of the invocation.

// jitRegEntry is a function's code compiled from its register code, in
// the JIT's cache (jitState's regCache), or the reason none is.
type jitRegEntry struct {
	// in is the link the register interpreter's handlers enter the code
	// by, with no call of Go (the bridge, jitBridgeLink), nil where the
	// function needs Go at its entry; inEntry is the code's own call entry,
	// which they jump to -- not the link's, which may name another code of
	// the function's by then. bridgeWord is the code's entry word, which
	// the handlers' bridge reads at a call in place of the code's state:
	// inEntry where the bridge may enter the code (jitBridgeEnters), 0
	// where not, set by each event that changes the state it is made from
	// (setBridgeWord).
	in         *jitLink
	inEntry    uintptr
	bridgeWord uintptr
	p          *ir.Program
	code       *jit.SSACode
	// took is what compiling its code took, on the runtime's goroutine
	// and a worker's: what letting the code go costs again, which parking
	// counts as its own where it does (parkCost).
	took time.Duration
	// kinds are, for typed code, the kinds of its code's slots (ssa.Func's
	// Kinds): its program's, and its inlined typed callees' past them,
	// which its native calls' records write raw (jitRegApplyRecords).
	kinds []uint8
	// keep is what the code reads by address -- the shapes, holders and
	// constants' cells its feedback answered with -- kept alive with it.
	keep *jitFeedback
	// keeps is how many keep cells the code uses; scratch how many scratch
	// slots its program has (ssa.Func's Scratch), past the window in
	// memory; frame how many slots past those its runs take (mir's
	// Code.FramePast); and values how many of them hold VM values, which
	// Go reads and writes as the code's -- the homes of the objects it
	// does not make, its loops' slots and the inlined frames its native
	// calls are made from (ssa.Func's HomesEnd, LoopsEnd, InlineCallsEnd)
	// -- the rest raw words of the code's own: its keep cells, spill slots
	// and calls' records.
	keeps, scratch, frame, values int
	// keepBase is where its keep cells begin past its operands' first
	// (mir's Code.KeepBase).
	keepBase int
	// snapshot is the slots its calls of Go that save every register take
	// past its frame's end while Go runs (mir's Code.Snapshot).
	snapshot int
	// room is how many slots past the scratch slots its exits write its
	// inlined frames and loops' slots to, and levels how many contexts past
	// its own they make them in (ssa.Func's FrameRoom, FrameLevels): its
	// code checks neither but for the contexts at its start, where its
	// native callers enter it -- the room is kept below every context's
	// StackEnd (jitStackRoom) -- and Go checks both where it enters the
	// code (pastWindow, jitRegStretch).
	room, inlineLevels int
	// inlined is how many bytes its build inlined (ssa.Func's
	// InlinedSize), which a build inlining its function prices it with.
	inlined int
	// loops are its loops' headers that it has entries at, by register
	// pc, sorted: where a frame in the register interpreter goes on in it
	// by on-stack replacement (loopEntry).
	loops []uint32
	// seen, used, flushSeen and flushAt are what the cache ages it by
	// (regAge, regFlush).
	seen, used, flushSeen, flushAt uint64
	// invalid marks code a guard of which failed (jitRegInvalidate): its
	// runs finish in the interpreter, and the function is compiled again
	// once the interpreter has spent a fresh budget (jitRegWarmUp). runs
	// counts the runs under way, which keep it from being closed; dropped
	// marks code the cache let go of while one was, closed once the last is
	// done (jitRegStretch).
	invalid bool
	runs    int
	dropped bool
	// busy marks code a compile of its function replaces while the compile
	// makes room for its own (jitRegPlace), which counts this code's room
	// as given back: the cache does not let go of it meanwhile.
	busy int
	// key is its function's key in the cache, and life the function's
	// state that outlives its compiles (jitRegLifeOf): what its code
	// learned, its budget, its deoptimizations, what its runs did.
	key  jitKey
	life *jitEntry
	// hostOnly marks a refusal of host operations alone (jitRegCompile),
	// which a later ask lowers again.
	hostOnly bool
	// callee marks code of host operations alone compiled for native
	// callers (LowerRegInline), which is compiled again so
	// (jitRegReoptimize): compiled for Go to enter, it was refused at every
	// entry, never replaced.
	callee bool
	// levels counts the native calls under way of the code that Go runs
	// beside (jitRegLevelAt): the cache neither drops it nor compiles it
	// again while any is.
	levels int
	bytes  int
	// cached says the cache holds e for its function (jitRegCached),
	// which a level finds through its closure's template (jitRegLevelAt).
	cached  bool
	refusal string
	// retPC and retUndef are where the interpreter ends a frame the code
	// returned from by on-stack replacement, retReg the register retPC's
	// ret returns, and goesOn whether it can (findReturns).
	retPC, retReg, retUndef int
	goesOn                  bool
	// serial numbers the compile (jitState's regSerial): a property site
	// that deoptimizes for a shape again in code compiled since it first
	// did is megamorphic (jitDeoptSeenOp). learned is how much its
	// function had learned at its exits when it was compiled
	// (jitLearnedCount): code for a loop built from less than a function
	// code installed since goes at that install, and code built from no
	// more than the code for a loop is one speculation with it
	// (jitRegCached, jitRegInvalidate).
	serial  uint32
	learned int
	// self is its id while it has code or is compiled (jitRegSelf), 0 for
	// none.
	self uint32
	// rc is the register code it was compiled from.
	rc *bytecode.RegCode
	// loopMean is its loops' mean length in the program's instructions,
	// at least one, which a stretch's back edges are counted by
	// (jitRegStretchWork, irLoopMean); callsNative says the code makes
	// native calls (jitRegCodeCallsNatively); loopCalls that it makes them,
	// or calls of Go the handlers may make on a native loop's context --
	// a call of a function (jitIn) or a comparison that may run script
	// (jitCompare) -- so that a run of it Go enters is the base frame of a
	// native loop of its own (jitRegEnter, jitNeedsLoop).
	loopMean    int
	callsNative bool
	loopCalls   bool
	// startLoop says a loop begins at the first instruction: an exit at
	// register pc 0 is at its header, the start having no poll of its own
	// (ssa.OpPoll).
	startLoop bool
	// unentered are the register pcs of the loops' headers the code has
	// no entry at (ssa.Func's Unentered): every header of a function's
	// code, every other one of code for on-stack replacement -- top-level
	// code's among them, at the loop it was compiled for. The code
	// compiled for frames waiting at them (jitRegLoopCode), each for one
	// header, is its function's (jitEntry's osr), and, in such code, osrAt
	// is its header; osrUrgency how many loops' checks found a frame of
	// the function at a loop with no such code (jitRegLoopCode).
	unentered  []int
	osrAt      int
	osrUrgency uint8
	// mapsArgs marks the code of a function that may give a mapped object
	// made of its arguments away: one with a parameter that reads
	// arguments[k] (RArgsIndex) or hands them on (jitArgumentsAliased).
	mapsArgs bool
	// handsOn, where it is not 0, is one past the register that keeps the
	// object made of the arguments its function hands on (RApplyArgs), in
	// the frames that have one (jitArgumentsMade).
	handsOn int32
	// osrRaised is its function's osrWork (jitEntry's) at the urgency's
	// last raise, which a check of the runtime's interrupt budget raises
	// again only past a budget more of it (jitRegLoopCode).
	osrRaised int64
	// frameOnly marks a function's code built at a loop's header for a
	// frame waiting there (ssa.Func's FrameAt), its function's code asked
	// for and not compiled yet (jitEntry's requested): entered at that
	// loop, and at others by its function's code for them, but not by a
	// call, whose check compiles the function's code in its place
	// (jitRegHot, jitRegForAs); a native caller's call of it is Go's
	// (no call entry).
	frameOnly bool
	// at is, for each register pc, the program's first instruction of its
	// lowering, -1 for none (ipc).
	at []int32
	// returns are the program's returns, by PC (retAt).
	returns []int32
	// inlineWork are the calls the code inlines, by the program's PC, each
	// with the instructions of what the calls up to it inline, summed
	// (ssa.Func's InlineWork): what workAt counts past the program's own.
	inlineWork []ssa.InlineWork
	// unresumed are the register pcs after what Go may run -- a call, a host
	// exit's instruction -- the code has no entry after, Go not having gone
	// on there (ssa.Func's Unresumed): where Go goes on at one, the code is
	// compiled again with the entry (jitRegResumeSeen).
	unresumed []int
	// unfedGuards are the register pcs of the property sites and the calls
	// the code was compiled with no feedback for, which deoptimize
	// (ssa.Func's UnfedGuards): the tier trace names a deoptimization there
	// unfed, and one at any other site by what its cache held
	// (jitTierDeoptWhy); a call's is noted as one (jitRegUnfedSeen).
	unfedGuards []int32
	// targets are the calls' targets its function had learned when the code
	// was placed (jitTargetsOf), which it is compiled for
	// (jitRegCallRepeats).
	targets []jitTarget
	// spentAt is its function's work (jitRegSpent) when the code was
	// placed, from which its age is counted (jitRegAge); tier is what it
	// was compiled for, which the tier trace says (jitTierReason).
	spentAt int64
	tier    uint8
	// parked is, for code parked as the runtime returned to its host
	// (jitRegPark), what it holds weakly meanwhile; nil for any other.
	parked *jitParked
	// learnedCalls and learnedSteps are how many native calls and
	// generators of steps its function had learned when it was compiled
	// (jitEntry's nativeCalls, genSteps): those past them it learned since,
	// which a compile again is pending for (jitRegGoLearned).
	learnedCalls, learnedSteps int
	// fed is what its function had learned when it was compiled
	// (jitRegFed): code compiled after it from no newer learning is one
	// speculation with it, and keeps the verdict its runs reached
	// (jitRegCached).
	fed uint64
	// inlineDue says its code was asked, once, to be compiled again at
	// once for an inlined callee that left native code past jitInlineExits
	// (jitInlineLeft's mark): at most once a code, so that no storm of
	// compiles follows a callee that leaves the code compiled again too.
	inlineDue bool
	// majorTraceGen records the last major engine-heap GC generation that
	// traced this compiled entry from a live template or active frame.
	majorTraceGen uint64
	// deps are what the code was compiled assuming (jit_deps.go), which
	// its install lists it on: past every field native code reads.
	deps []*jitDeps
	// resumedN is how many of the places its function's frames went on
	// at (jitEntry's resumed) its compile was asked of: one learned past
	// them is not in it (jitRegResumeSeen). Past the fields the handlers
	// read, which it would move.
	resumedN uint32
	// owned are the registers an operator gives back the BigInt of
	// (regOwnedDest): what the interpreter reads of a frame Go makes of
	// the code that no state may name (jitRegOwnedDead). Past the fields
	// the handlers read, as resumedN is.
	owned []uint16
	// pinnedGen is the jitGoRun.pinGen in which this entry's code was last
	// pinned (jitRegPinLevel). Past the fields the handlers read.
	pinnedGen uint64
	// usedAtTop is, for an entry retired (regRetired), the number of runs
	// under way (jitState.ctxTop) when a walk last found a native call
	// using its code (regCalled, regLevelsOf); 0 where none has
	// (jitRegCloseRetired). Past the fields the handlers read.
	usedAtTop int
	// pins is how many runs have the code pinned (jitState's goPinned),
	// retiredAt its place in regRetired, from 1, retiredWait what its
	// closing waits for there and waitAt its place in the list of that
	// (regDue, regUsed). Past the fields the handlers read.
	pins, retiredAt, waitAt int32
	retiredWait             retiredWait
	// peeled are the headers, register pcs, of the function's own loops
	// whose copy the code kept (ssa.Func's Peeled): where a call of Go left
	// only for a compile due inside one, Go going on there learns no entry
	// (jitDriveStepBegin). Past the fields the handlers read.
	peeled []int
	// captured are p's captured registers in their cells' order, and
	// cellAt each register's cell among them, -1 for none, made as first
	// asked (capturedRegs). Last, so that no
	// field the native code reads moves.
	captured, cellAt []int32
	// cmps are the caches of the comparisons and operators the code calls
	// for (jitCmpLearn), which hold objects and layouts for it: traced with
	// it (traceJITCmps).
	cmps []*jitCmpCache
	// young is its place in the list of what a minor collection looks at
	// (jitYoung), from 1, 0 where it is not in it.
	young int32
	// odd are the element accesses that have left the code with nothing
	// learned of what they met, one each, sorted by pc, with how often it
	// does (jitRegOddKeySeen). Past the fields the handlers read.
	odd []jitOddSite
	// clean is jitLearned's of what the code names. Past the fields the
	// handlers read.
	clean uint64
	// framePrices are the callees inlined at the loop, by closure, for
	// the compile at the function's next call (jitRegInlinePrice).
	framePrices []jitFramePrice
}

// jitFramePrice names a closure by the same word as ssa.Func.Inlined.
// It is compared alone, never turned back into a pointer.
type jitFramePrice struct {
	cl    uintptr
	price int
}

// loopEntry is the entry, an instruction of the program, of the loop
// whose header is register pc rpc, if the code has one there: the OSR
// entry map, each loop header's register pc to the build's entry at the
// first instruction of its lowering, its live registers loaded from the
// window (ir.Program's Live).
func (e *jitRegEntry) loopEntry(rpc int) (int, bool) {
	if _, ok := slices.BinarySearch(e.loops, uint32(rpc)); !ok {
		return 0, false
	}
	return e.ipc(rpc), true
}

// hasLoopEntry reports whether e's code has an entry at the header of the
// loop at register pc rpc (loopEntry).
func (e *jitRegEntry) hasLoopEntry(rpc int) bool {
	_, ok := slices.BinarySearch(e.loops, uint32(rpc))
	return ok
}

// peeledAround reports whether register pc rpc of c is inside a loop of
// the function's own whose copy e's code kept (peeled), past its header.
func (e *jitRegEntry) peeledAround(c *regCode, rpc int) bool {
	if len(e.peeled) == 0 {
		return false
	}
	h := regLoopAround(c, rpc)
	return h > 0 && h != rpc && slices.Contains(e.peeled, h)
}

// jitLeftForDue reports whether a call of Go that leaves run's native code
// with err leaves only because a compile is due (jitRegCompileDueNow): no
// error, no stop, the code valid and the run not leaving for its own sake. It
// only says where Go goes on: that this is not in code invalid by now,
// jitDriveStepBegin asks itself.
func (r *Runtime) jitLeftForDue(run *jitRegRun, err error) bool {
	return err == nil && r.stopped == nil && !run.e.invalid && !run.leave
}

// ipc is the first instruction of the program's lowering of register pc
// rpc (ir.Program's At), -1 where there is none, by a table made as the
// code is placed (at): every entry, at a call, a loop or after an exit,
// asks.
func (e *jitRegEntry) ipc(rpc int) int {
	if uint(rpc) < uint(len(e.at)) {
		return int(e.at[rpc])
	}
	return e.p.At(uint32(rpc))
}

// retAt is the return that ends the block of the program starting at its
// instruction pc, a return's exit site (abi.Context's ExitSite): the
// first of the program's returns at or after it, since a block of the
// function's own is the program's instructions from its start to its
// last; pc itself where there is none.
func (e *jitRegEntry) retAt(pc int) int {
	if i, _ := slices.BinarySearch(e.returns, int32(pc)); i < len(e.returns) {
		return int(e.returns[i])
	}
	return pc
}

// workAt is the work native code does from the program's start to its
// instruction ipc, straight through: ipc, and the instructions of what
// each call before it inlines (inlineWork). A stretch's distance is
// measured in it (jitRegStretchWork), and a loop's length (irLoopMean):
// an inlined callee's body is work the code does, as it would have been
// counted had the callee run as code of its own.
func (e *jitRegEntry) workAt(ipc int) int {
	n := 0
	for _, w := range e.inlineWork {
		if w.PC >= ipc {
			break
		}
		n = w.Instrs
	}
	return ipc + n
}

// jitRegFor is cl's register code c compiled, from the cache or anew; nil
// where the JIT has no memory for it now. An entry with no code holds the
// refusal.
func (r *Runtime) jitRegFor(cl *closure, c *regCode) *jitRegEntry {
	return r.jitRegForAs(cl, c, false)
}

// jitRegForAs is jitRegFor, for native callers where callee says
// (jitRegNativeCallee): a function of host operations alone, which a
// compile for Go to enter refuses but where its calls are native ones
// (jitRegCompile), is compiled for them (LowerRegInline). A refusal for
// that is not kept: asked again, the function is lowered again.
func (r *Runtime) jitRegForAs(cl *closure, c *regCode, callee bool) *jitRegEntry {
	s := r.jitState()
	if s.unavailable || s.blOnly {
		return nil
	}
	key := r.jitRegKeyOf(cl)
	if e := s.regParked[key]; e != nil {
		// Parked as the runtime returned to its host: back in the cache if
		// what it holds is alive, let go of if not (jitRegUnpark).
		s.jitRegUnpark(e)
	}
	if j := s.regPendingJobs[key]; j != nil {
		// Being compiled in the background (jitRegSubmit): installed at
		// a later check -- this ask one where the compile is done, as a
		// call that enters the function is, outside QJS_JIT_STRESS's
		// schedule of checks. Native callers' calls of a callee Go makes
		// ask here and enter no code of the callee's: Are We Fast Yet's
		// DeltaBlue called markUnsatisfied through Go 11,000 times with
		// its compile done, between the checks that installed it. A
		// native caller's ask is a call's work toward it (jitRegWaited).
		if callee {
			j.waited.Add(regWork(c))
		}
		if j.state.Load() != jitJobDone || r.jitScheduled() {
			return nil
		}
		r.jitDrain()
		if e := s.regCache[key]; e != nil && e.code != nil && !e.invalid && s.regPendingJobs[key] == nil {
			return e
		}
		return nil
	}
	if e := s.regCache[key]; e != nil {
		if !e.invalid && !e.hostOnly && (!e.frameOnly || r.jitFrameFn == cl.fn) {
			// Not code for a frame's loop alone, which a call's check
			// replaces with the function's (jitRegEntry's frameOnly).
			return e
		}
		if s.regUnnamedLevel() {
			// Code a native call under way may run whose context names no
			// code of its (regUnnamedLevel): compiled again once it is
			// done. Native calls that name their code find it, retired too,
			// by their contexts and frame records, which keep it while they
			// run (regInUse).
			return nil
		}
	}
	if l := s.regLearned[key]; l != nil && l.deferred && l.generation == s.generation {
		// Deferred for want of room, and the cache has let no code go since
		// (jitRegPlace): a lookup, not a compile's preparation and the
		// settling after it.
		s.refusedRoom++
		return nil
	}
	return r.jitRegCompileFor(cl, c, key, callee)
}

// jitRegCompileFor compiles cl's function's register code c anew, the
// function's key key, and replaces what the cache holds for it with the
// result: runs of the code it replaces go on in it until they next leave it
// (jitRegGoOnAt), and it is closed once the last is done. nil where there
// is no room, or the compile went to the background. A refusal replaces no
// valid code: the function keeps it. Whatever came of it, the JIT holds no
// more than its budget after (settle): the programs of the callees it
// inlined, lowered as it built, count past the room it asked for, and a
// compile refused or deferred had left them over the budget.
func (r *Runtime) jitRegCompileFor(cl *closure, c *regCode, key jitKey, callee bool) (e *jitRegEntry) {
	// The code it returns, which its caller enters, is kept (settleKeeping).
	s := r.jit
	s.settleAfter++
	defer func() {
		s.settleAfter--
		s.settleKeeping(e)
	}()
	e = r.jitRegCompile(cl, c, key, callee, 0, nil)
	if e == nil {
		return nil
	}
	if old := r.jit.regCache[key]; e.code == nil && old != nil && old.code != nil && !old.invalid {
		return e
	}
	r.jitRegCached(cl, key, e)
	return e
}

// jitRegCached keeps e, the code of the function whose key is key, cl's
// function's, in the cache, its link the code's, in place of what the
// cache held for it, which is let go of; and counts the compile, the
// function's first or again (JITStats' Compiled and Reoptimized,
// JITReport's Reopts).
func (r *Runtime) jitRegCached(cl *closure, key jitKey, e *jitRegEntry) {
	s := r.jit
	if s.regCache == nil {
		s.regCache = map[jitKey]*jitRegEntry{}
	}
	old := s.regCache[key]
	// Code for a frame's loop alone that the function's code replaces,
	// which ran as the function's (jitRegEntry's frameOnly).
	afterFrame := old != nil && old.frameOnly && old.code != nil && !e.frameOnly
	if old != nil && old != e {
		s.dropRegFor(key, old, e)
	}
	s.regCache[key] = e
	s.unitMade(key, unitCode)
	e.cached = true
	s.regHeld += e.bytes
	s.regPoolsTaken(e)
	if life := e.life; life != nil && e.code != nil && !e.frameOnly {
		// The function's code, asked for at a back edge's check (requested)
		// or not: asked no more, its urgency begun afresh -- and its
		// frames' back edges, which the request armed with the work
		// between its urgency's raises (jitRegArmEdges), count as those of
		// a function with code do (jitRegCounted), as the install of the
		// code a request asked for resets the function's OSR urgency and
		// its tiering request and sets its interrupt budget for the code's
		// tier. Left armed, the interpreter's frames of a function with
		// valid code -- its calls judged not to pay (entrySlow), which Go
		// leaves to the interpreter -- raised the urgency of a request no
		// longer there at every such stretch of work, and had code for a
		// loop compiled that nothing asked for.
		if cc := cl.closureCode; life.requested && cc != nil && cl.reg != nil {
			cc.jitRegEdges, cc.jitRegEdgesSet = jitRegCounted, jitRegCounted
		}
		life.requested, life.osrUrgency = false, 0
	}
	// The function's code compiled from what its code for a frame's loop
	// alone was compiled from, and nothing newer: one speculation, which
	// keeps the verdict that code's runs reached (below), as a
	// deoptimization of either invalidates both (jitRegInvalidate).
	sameFed := afterFrame && old.fed == e.fed
	if life := e.life; life != nil && e.code != nil && (life.ssaSerial != 0 || afterFrame) {
		// Compiled again, or in place of code for a frame's loop alone
		// (frameOnly), whose runs, all begun at the loop, judged it: what
		// it leaves on is counted afresh, and it is judged afresh -- it
		// may have left on what it is compiled for now -- so Go enters it
		// and native callers call it until the new code is found not to
		// pay in turn; its backoffs stay.
		if l := s.regLinks[key]; l != nil {
			life.calledIn += l.in
			l.in = 0
		}
		slow, loopSlow, retried := life.entrySlow, life.loopSlow, life.loopRetried
		life.nativeOut, life.notNative, life.nativeRetry, life.entrySlow = 0, false, 0, false
		// Judged by what it does from now on (its ssaStats begun afresh),
		// at its loops too (loopSlow); what it did stays counted for its
		// report. Judged at its loops by the code before, a loop whose
		// first code left at each turn in a callee it inlined -- the
		// inlining given up for it (jitInlineLeft), at 16 such exits,
		// while the stretches they ended found the loop slow at 64 -- ran
		// in the interpreter for the rest of its invocation, though the
		// code compiled without the inlining left no more: microbench's
		// args_read, 1,048,576 turns at a call, ran 996,348 of them so.
		st := &life.ssaStats
		st.judged = life.judgedStretches()
		st.workBase, st.stretchBase = life.judgedWork(), st.judged
		st.runGoCalls, st.runWork, st.osrStretches, st.osrWork = 0, 0, 0, 0
		life.loopSlow, life.loopRetried = false, false
		// Its calls of Go as a native callee too, against its native
		// callers' calls counted afresh (its link's in, above): counted
		// over its compiles while those were not, code compiled again was
		// judged at once by calls its native callers' were never counted
		// against -- CD's putIntoMap, AWFY's Json's callbacks, judged not
		// to pay on their first look. Reset with the link's in.
		st.calleeGoCalls, st.calleeWork = 0, 0
		if sameFed {
			// Judged afresh, a function whose loop's code was found not to
			// pay at its calls of Go had its code compiled at its next call,
			// entered at its start and never judged in that run: the
			// micro-benchmark json_parse_small's helper, judged slow in
			// json_parse_records' loop, made all of its 262,208 calls of
			// JSON.parse from native code, each dearer than the
			// interpreter's. Code from newer learning is judged afresh.
			life.entrySlow, life.loopSlow, life.loopRetried = slow, loopSlow, retried
		}
	}
	s.regLinkUpdate(key, e)
	if e.code != nil && e.keep != nil {
		s.regJoinCallers(key, e.keep.plainLinks)
	}
	if e.code != nil && !r.jitDepsCommit(cl, e) {
		// A dependency the code was compiled with broke meanwhile: invalid
		// at its install, as V8's Commit refuses such code.
		s.depRefused++
		r.jitRegInvalidate(cl, e, "dependency", jitTierSite{nil, -1, -1})
	}
	if life := e.life; life != nil && e.code != nil {
		if life.regFlushed {
			// Compiled again once hot again, its code let go of before
			// (regLetGo).
			life.regFlushed = false
			s.recompiled++
		}
		switch {
		case e.frameOnly:
			// Code for a frame's loop, counted with a function's code for
			// its loops (regKeepOSR), not as the function's
			// compile, which its next call makes.
			s.osrLearned++
		case life.ssaSerial == 0:
			life.ssaSerial++
			s.compiled++
		default:
			life.ssaSerial++
			s.reoptimized++
			if life.reopts < ^uint8(0) {
				life.reopts++
			}
		}
		// Valid code: no budget to spend before the next compile, nothing
		// learned pending.
		life.invalid, life.warming, life.reopt, life.learning = false, false, false, false
		// Its age counted from here, past the counts begun afresh above.
		e.spentAt = r.jitRegSpentLen(rcWork(e.rc), e)
		if life.genLearned {
			// Its loops' steps over generators resume them natively now,
			// which each had been a call of Go: the loops it was judged
			// slow for are judged afresh.
			life.genLearned, life.loopSlow = false, false
		}
	}
	// What the function learned for this compile, counted.
	s.regAccount(e.life)
	// Its entry word from its state as cached, and its function's: the
	// function's state, which a compile for a loop of its begins afresh
	// too, is the word of the code the cache holds for it.
	e.setBridgeWord()
	s.jitBridgeWordOf(e.life)
}

// jitRegCompile is jitRegFor's compile: LowerReg, the SSA build with
// jitRegFeedback, Optimize, the backend, the code placed in the JIT's
// arena. A refusal is an entry with no code; nil is no room, or a compile
// handed to the background (jitRegSubmit), installed at a later check
// (jitRegInstall).
//
// frameAt, where not 0, is the register pc of a loop's header whose entry
// a frame waits at (ssa.Func's FrameAt, which escape analysis keeps): code
// for on-stack replacement there (jitRegLoopCode), entered there alone,
// compiled in the background where the function's code is, as V8's OSR
// compiles are concurrent: the frame goes on in the interpreter until it
// is installed (jitRegInstall). Where it is 0, the function's code is
// entered at its start alone -- but top-level code's, which nothing calls,
// at the loop a frame of it waits at for this compile (jitRegFrameAt).
//
// beside is, for code for a loop, the function's code it is compiled
// beside, nil for the function's own: held by the compile
// from the ask on, as a compile job holds its function from its making --
// kept from the cache's reclaiming (busy) while the compile makes room
// and is placed or handed over, and the job's to be installed beside
// (jitRegJob's osrBeside). Looked up in the cache once the room was made,
// it had been let go of to make the room for the very code to be kept
// beside it: a job then had nothing to be installed beside, and code
// compiled on the spot was kept, and counted, beside code the cache no
// longer held. Code no longer the cache's, or invalid, has none compiled
// beside it: frames in its loops are the code compiled in its place's to
// learn of.
//
// The compile runs in cl's realm, whichever asks for it: what the code is
// made with -- the pools of its literals and of the closures it makes, the
// prototypes, the global object and the built-ins it holds, which of its
// callees it may inline -- is read of the current realm (r.Realm), and the
// code runs in cl's. A native caller of another realm asks for its callee's
// compile once the callee has returned (jitRegKnownCallee).
func (r *Runtime) jitRegCompile(cl *closure, c *regCode, key jitKey, callee bool, frameAt int, beside *jitRegEntry) (made *jitRegEntry) {
	if re := cl.realm; re != nil && re != r.Realm {
		defer r.popRealm(r.pushRealm(re))
	}
	s := r.jit
	defer s.jitHintsOnce()()
	if clock := r.jitCompileClock(); clock != nil && !s.timingGoroutine {
		// The runtime goroutine's part of it, for the tier trace
		// (JITGoroutineTimes): a compile within it is part of it, and a
		// refusal of its lowering no compile.
		s.timingGoroutine = true
		from, submitted, hooks := clock(), s.bgSubmitted, s.hookTime
		defer func() {
			s.timingGoroutine = false
			t := &s.goroutineTimes
			switch d := clock() - from - (s.hookTime - hooks); {
			case s.bgSubmitted != submitted:
				t.Prepared += d
				t.Prepares++
			case made != nil && made.p != nil:
				t.Spot += d
				t.Spots++
			}
		}()
	}
	osrAt := frameAt
	if beside != nil {
		if s.regCache[key] != beside || beside.invalid || beside.code == nil {
			return nil
		}
		beside.busy++
		defer func() { beside.busy-- }()
	}
	if frameAt == 0 && (!jitRegCalled(cl, c) || r.jitFrameOnly) && !c.suspends {
		frameAt = r.jitRegFrameAt(cl)
	}
	if !jitCompiles(cl.fn, r.jitBudget()) {
		// Too large for the JIT's memory (jitCompiles): no room, at every
		// ask.
		return nil
	}
	background := r.jitInBackground(cl.fn)
	if background && (s.jobsFull() || osrAt == 0 && s.regPendingJobs[key] != nil) {
		// As many compiles in the background as there may be, or one of
		// the function's under way or waiting to be installed
		// (jitRegInstallWaits): asked again at a later sample.
		return nil
	}
	// Young from its compile on (jitCodeAge): made unused since epoch 0,
	// code compiled when the budget was full was the first that the next
	// compile's room let go of, and the compiles that filled it dropped
	// each other's code.
	life := s.regLearnedOf(key)
	if life.deferred && life.generation == s.generation {
		// No room for it at its last compile, and the cache has let no
		// code go since (jitRegPlace).
		s.refusedRoom++
		return nil
	}
	// The calls learned whose targets died go before the compile reads
	// them, and before the entry counts them (learnedCalls).
	life.pruneTargets(s)
	r.jitRegNewsMet(cl, c, life)
	e := &jitRegEntry{key: key, life: life, used: s.epoch(), osrAt: osrAt, frameOnly: osrAt == 0 && frameAt != 0 && jitRegCalled(cl, c),
		learnedCalls: len(life.nativeCalls), learnedSteps: jitGenStepsCount(life.genSteps), fed: jitRegFed(life)}
	// Its id (jitRegSelf), taken for its compile, given back where the
	// compile made no code -- a refusal, no room -- unless a compile in the
	// background has it, whose install gives it back so (jitRegInstall).
	handed := false
	defer func() {
		if !handed && e.code == nil {
			s.regSelfFree(e)
		}
	}()
	e.tier = jitTierReason(life, callee, osrAt != 0 || e.frameOnly)
	// Its state kept while the compile fills and counts it: the room made
	// for the code would otherwise let go of the state of the very function
	// it is made for (regLifeSpare), whose build then filled a state the
	// cache no longer counted -- top-level code's 206 KB of closure pools
	// on arm64, counted only later, past the budget -- and a function short
	// of room let go of its state at every attempt and was never compiled.
	life.busy++
	defer func() { life.busy-- }()
	s.budget = r.jitBudget()
	if !s.jitRegRoomAhead(cl, e.life, s.jitRegReplaced(key, osrAt)) {
		// None, all the cache holds young or in use, and it is not
		// compiled -- deferred as one refused room for its code
		// (jitRegPlace) -- rather than compiled and thrown away.
		e.life.deferred, e.life.generation = true, s.generation
		return nil
	}
	if background && !c.rc.Typed && r.jitRegHandOver(cl, c, key, e, callee, frameAt, osrAt, beside) {
		// Handed to the workers, its program lowered there (jit_bgroot.go).
		handed = true
		return nil
	}
	p, err := r.jitRegLower(cl, c.rc, jitLowerSSA)
	if l := s.regLowered[key]; l != nil {
		// Its programs kept while the compile uses them: the room made for
		// the code, or for a callee's compiled meanwhile, would let go of
		// the program the code is compiled from, which the code then held
		// uncounted (regLoweringSpare).
		l.busy++
		defer func() { l.busy-- }()
	}
	if err != nil && jitcompile.HostOnly(err) { // noscript: the compile's own
		// Host operations alone, no loop, no element's work: compiled for
		// its native callers (LowerRegInline), or, hot, where a call it
		// makes is native (LowerRegHot); refused for now otherwise. Its
		// native callers' are asked by one (callee), or, for a function
		// known to them (jitInKnown), by its budget's end: the compile a
		// native caller's call of it while it warmed up was put off to
		// (jitRegNativeCalleeN).
		switch {
		case callee:
			p, err = r.jitRegLower(cl, c.rc, jitLowerInline)
			e.callee = true
		case r.jitRegCallsNatively(cl, c):
			p, err = r.jitRegLower(cl, c.rc, jitLowerHot)
		case cl.closureCode != nil && cl.closureCode.jitInKnown && jitRegCalled(cl, c):
			p, err = r.jitRegLower(cl, c.rc, jitLowerInline)
			e.callee = true
		default:
			e.hostOnly = true
			s.hostRefusals++
		}
	}
	if err != nil {
		r.jitNoteCrash("optimizing", cl.fn, err)
		e.refusal = err.Error() // noscript: the compile's own
		return e
	}
	e.p = p
	s.regSerial++
	e.serial, e.learned = s.regSerial, jitLearnedCount(e.life)
	if e.life != nil {
		e.resumedN = uint32(len(e.life.resumed))
	}
	if n := r.jitTest.compileNote; n != nil {
		n(r, cl, osrAt)
		if r.jitTest.noteOnly {
			e.refusal = "noted alone, by a test"
			return e
		}
	}
	r.jitRegSeenFeedback(cl, c)
	rf := r.jitRegFeedbackFor(cl, p)
	// The links its feedback asks for, which no code holds until it is
	// placed, are let go of by none meanwhile (regUnlink).
	defer s.regBuilding(&rf)()
	if background {
		// Asked ahead here, built on a worker (jit_bg.go).
		snap, err := r.jitRegSnapshotGuarded(rf, p)
		if err != nil {
			// A crash of its gather, noted.
			r.jitNoteCrash("optimizing", cl.fn, err)
		}
		if err == nil && !snap.s.bad {
			j := r.jitRegJobOf(cl, c, key, e, rf, snap, callee, frameAt, osrAt)
			j.p = p
			r.jitRegSubmit(j)
			handed = true
			return nil
		}
		// A crash of its gather, or a question whose lists shrank, whose
		// effects the snapshot cannot take back (jitSnapshot's bad):
		// built here on the spot from feedback asked anew, as a
		// snapshot's miss is (jitRegInstall's), not from rf, which keeps
		// the answers its questions gave (askedOf) -- Inline's,
		// NativeCalls', InlineTargets' -- without the effects they took
		// back: built from them, the code's keep had lacked the closures
		// it inlines, the objects and cells it reads, the links it calls
		// through.
		rf = r.jitRegFeedbackFor(cl, p)
	}
	// What its feedback asks made in the runtime's compile scratch, where
	// no other compile holds it (jitCompileScratch): given back as soon as
	// the compile is done with it, or by the defer however it ends.
	sc := s.acquireFeedbackScratch(r)
	if sc != nil {
		rf.attachScratch(sc)
		defer func() {
			if sc != nil {
				sc.release()
			}
		}()
	}
	w := jit.GetWorkspace()
	defer func() {
		if w != nil {
			jit.PutWorkspace(w)
		}
	}()
	s.compileBegin()
	defer s.compileEnd()
	from := spanclock.Now()
	defer func() { e.took += spanclock.Now() - from }()
	if t := mir.Timing; t != nil {
		t.Start()
	}
	f, err := r.jitSSABuild(jitSiteSpot, &w.SSA, p, rf, frameAt)
	if err != nil {
		e.refusal = r.jitRefusalOf(cl.fn, err)
		return e
	}
	f.CheckPasses, f.KeepLimit = r.jitTest.ssaChecked, r.jitTest.keepLimit
	f.Self, f.RegCode = s.regSelfTake(e), uintptr(c.code)
	looped := jitRegShape(f, p, cl, c)
	jitRegLap(mir.PhaseBuild)
	if err := r.jitSSAOptimize(jitSiteSpot, f); err != nil {
		e.refusal = r.jitRefusalOf(cl.fn, err)
		return e
	}
	jitRegLap(mir.PhaseOptimize)
	if o := r.jitTest.ssaOptimized; o != nil {
		o(cl.fn, f)
	}
	rf.fb.fillShapeIDs(f)
	mc, err := mir.CompileWith(&w.MIR, f, r.jit.enc, r.jit.opts)
	if err != nil {
		if errors.Is(err, mir.ErrLayout) && r.jitTest.layoutStrict { // noscript: the compile's own
			panic(fmt.Sprintf("vm: %v", err)) // noscript: the compile's own
		}
		r.jitNoEntryRefused(err)
		e.refusal = r.jitRefusalOf(cl.fn, err)
		return e
	}
	if !r.jitRegPlace(e, c, rf, f, mc, looped, s.jitRegReplaced(key, osrAt)) {
		return nil
	}
	if sc != nil {
		sc.release()
		sc = nil
	}
	if h := r.jitTierHook(); h != nil {
		r.jitTierPlaced(h, cl, c, e)
	}
	if r.jitCompileRepeat() > 0 {
		// In the workspace the compile used, given back: in another, of its
		// own, they had measured a workspace whose recent compiles were the
		// repeats alone.
		jit.PutWorkspace(w)
		w = nil
		r.jitRegCompileRepeat(cl, c, p, frameAt)
	}
	return e
}

// jitRegJobOf is the job of cl's function's compile in the background, its
// register code c, its key key, its entry e, its feedback rf asked ahead
// as snap, its program the job's to be given (jitRegJob's p, or lowerRoot);
// for code for the loop at osrAt, where not 0.
func (r *Runtime) jitRegJobOf(cl *closure, c *regCode, key jitKey, e *jitRegEntry, rf *jitRegFeedback, snap *jitRegSnapshot, callee bool, frameAt, osrAt int) *jitRegJob {
	s := r.jit
	j := &jitRegJob{cl: cl, c: c, key: key, realm: r.Realm, callee: callee, e: e, self: s.regSelfTake(e), rf: rf, snap: snap, deopts: e.life.deopts, asks: e.life.reoptAsks, frameAt: frameAt, refusals: s.reporting,
		enc: s.enc, opts: s.opts, checked: r.jitTest.ssaChecked, miss: r.jitStress.miss, arena: s.arena, backHook: r.jitTest.workspaceBack, replayHook: r.jitTest.bgReplayed,
		links: slices.Clone(rf.fb.keep().links)}
	if r.jitTest.placeAtInstall {
		// Placed by the install, from the backend's code in the
		// workspace, as where the worker cannot place it.
		j.arena = nil
	}
	if osrAt != 0 {
		// The code kept for a loop (jitRegLoopCode), the function's at
		// the install if nothing newer has replaced what it learned.
		j.osrAt = osrAt
	}
	return j
}

// jitRegLap ends phase ph of a register compile the host times
// (mir.Timing).
func jitRegLap(ph mir.Phase) {
	if t := mir.Timing; t != nil {
		t.Lap(ph)
	}
}

// jitRegCompileRepeat is JITCompileRepeat's compiles of c's register code
// lowered as p: p built again that many times with fresh feedback,
// optimized and compiled -- for arm64
// where JITCrossHook is set -- all each made thrown away, and what they
// allocated counted in mir.Timing.
func (r *Runtime) jitRegCompileRepeat(cl *closure, c *regCode, p *ir.Program, frameAt int) {
	c0 := jitGCCycles()
	bytes0, objects0 := jitAllocated()
	cross := r.jitCrossHook()
	learned := r.jitState().regLearnedOf(r.jitRegKeyOf(cl))
	rc := cl.fn.RegCode()
	for range r.jitCompileRepeat() {
		r.jitRegCompileOnce(cl, c, p, rc, learned, cross, frameAt)
	}
	jitRepeatCycles.Add(jitGCCycles() - c0)
	if t := mir.Timing; t != nil {
		bytes1, objects1 := jitAllocated()
		t.Bytes += int64(bytes1 - bytes0)
		t.Objects += int64(objects1 - objects0)
	}
}

// jitRegCompileOnce is one of jitRegCompileRepeat's compiles, in a
// workspace of its own and, where no compile holds it, with its root
// feedback made in the runtime's compile scratch (jitCompileScratch's
// rootFB and rootRF), as jitRegCompile's feedback draws from it;
// both given back however the compile ends.
func (r *Runtime) jitRegCompileOnce(cl *closure, c *regCode, p *ir.Program, rc *bytecode.RegCode, learned *jitEntry, cross func(JITFunction, *mir.Code, error), frameAt int) {
	w := jit.GetWorkspace()
	defer jit.PutWorkspace(w)
	sc := r.jit.acquireFeedbackScratch(r)
	if sc != nil {
		defer sc.release()
	}
	if t := mir.Timing; t != nil {
		t.Start()
	}
	var rf *jitRegFeedback
	if sc != nil {
		sc.rootFB = jitFeedback{r: r, fn: cl.fn, cl: cl, e: learned}
		sc.rootRF = jitRegFeedback{fb: &sc.rootFB, rc: rc, p: p}
		rf = &sc.rootRF
		rf.attachScratch(sc)
	} else {
		rf = r.jitRegFeedbackFor(cl, p)
	}
	w.SSA.RecordRefusals = r.jit.reporting
	w.SSA.CheckLearned = r.jitTest.ssaChecked
	f, err := ssa.BuildInAt(&w.SSA, p, rf, frameAt)
	if err != nil {
		return
	}
	f.CheckPasses = r.jitTest.ssaChecked
	jitRegShape(f, p, cl, c)
	jitRegLap(mir.PhaseBuild)
	built := f.NumValues()
	ssa.Optimize(f)
	jitRegLap(mir.PhaseOptimize)
	// The values built, and those numbered by the optimizations' end: the
	// work the two phases' times are for, the same of every build of the
	// same compiles, which -jitcompile's runs of two revisions may not be.
	if t := mir.Timing; t != nil {
		t.Steps[mir.PhaseBuild] += int64(built)
		t.Steps[mir.PhaseOptimize] += int64(f.NumValues())
		t.Discarded += int64(f.Discarded)
		t.DiscardedValues += int64(f.DiscardedValues)
	}
	rf.fb.fillShapeIDs(f)
	if cross != nil {
		code, err := mir.CompileARM64(f, r.jit.enc)
		cross(jitFunctionOf(c.fn), code, err)
	} else {
		mir.CompileWith(&w.MIR, f, r.jit.enc, r.jit.opts)
	}
}

// jitRegFrameAt is the register pc of the loop's header a frame of cl's
// function waits at for this compile (ssa.Func's FrameAt), or 0: there is
// none, or the compile is of another function.
func (r *Runtime) jitRegFrameAt(cl *closure) int {
	if r.jitFrameFn != cl.fn {
		return 0
	}
	return r.jitFramePC
}

// regLoopDepth is how many of c's loops the loop whose header is register
// pc h is inside of: the headers before h with a back edge from h or
// after it, each counted once.
func regLoopDepth(c *regCode, h int) int {
	bl := c.rc.BackLive
	n, last := 0, -1
	for i := 0; i+1 < len(bl); i += 2 {
		q := int(bl[i])
		t := q + 1 + int(regJumpOff(regAt(c.code, q)))
		if t >= h || q < h || t == last {
			continue
		}
		dup := false
		for j := 0; j < i; j += 2 {
			p := int(bl[j])
			if p >= h && p+1+int(regJumpOff(regAt(c.code, p))) == t {
				dup = true
				break
			}
		}
		if !dup {
			n++
		}
		last = t
	}
	return n
}

// regLoopAround is the register pc of the header of the innermost loop of
// c's around register pc rpc, 0 for none: the target of the first backward
// jump from rpc on that goes to rpc or before it.
func regLoopAround(c *regCode, rpc int) int {
	bl := c.rc.BackLive
	for i := 0; i+1 < len(bl); i += 2 {
		q := int(bl[i])
		if q < rpc {
			continue
		}
		if t := q + 1 + int(regJumpOff(regAt(c.code, q))); t <= rpc {
			return t
		}
	}
	return 0
}

// jitRegRoomAhead makes the room a compile of cl's function, life its
// state, asks for before it lowers anything, and reports whether there is
// that room: a first compile, room for as much as its code is likely to
// hold (perInstr); a compile again in place of old, its function's code,
// only the room its last compile was short of (reoptRoom), old's own
// counted as given back. Asked of the cache's mean, the room asked for code
// far larger than the mean's -- 1,250 bytes an instruction against 500 --
// was short of what it then took. A first compile of a runtime that has
// no contexts yet asks for the room of their first chunk too
// (jitGrowContexts), without which its code never runs: a budget too
// small for both had compiled code that every call and every loop's
// budget then asked the contexts for in vain, at each a look at the
// cache, where a compile refused room is deferred until the cache lets
// code go (jitEntry's deferred, generation).
func (s *jitState) jitRegRoomAhead(cl *closure, life *jitEntry, old *jitRegEntry) bool {
	if !life.regCounted {
		// Its state, kept with no room for it (regLearnedOf), counted from
		// now on, in the room made for it first.
		if !s.makeRoom(jitEntryFixed + life.learnedBytes()) {
			return false
		}
		life.regCounted = true
		s.regAccount(life)
	}
	if old == nil {
		n := 0
		if c := cl.reg; c != nil {
			n = len(c.rc.Code)
		}
		need := n * s.perInstr
		if len(s.ssaCtxs) == 0 {
			need += jitContexts * jitContextShare
		}
		return s.makeRoom(need)
	}
	if life.reoptRoom == 0 {
		return true
	}
	return s.regRoomFor(old, s.regReplaced(old)+life.reoptRoom)
}

// jitRegReplaced is the code a compile of the function whose key is key
// replaces once placed: the cache's code for it, valid or not (dropReg);
// or, for a compile of code for the loop whose header is frameAt, not 0,
// the function's code for that loop (jitRegLoopCode). nil where there is
// none.
func (s *jitState) jitRegReplaced(key jitKey, frameAt int) *jitRegEntry {
	old := s.regCache[key]
	if old != nil && frameAt != 0 {
		old = old.osrFor(frameAt)
	}
	if old == nil || old.code == nil {
		return nil
	}
	return old
}

// regReplaced is what the JIT holds for old, code a compile replaces: its
// bytes and those of its function's code for its loops that the install
// lets go of (regOSRAtInstall), built from less than the function has
// learned now, which the compile is built from.
func (s *jitState) regReplaced(old *jitRegEntry) int {
	n := old.bytes
	if l := old.life; l != nil {
		learned := jitLearnedCount(l)
		for _, o := range l.osr {
			if o.learned < learned {
				n += o.bytes
			}
		}
	}
	return n
}

// regRoomFor makes room for a compile's code, need bytes, in place of old,
// the code it replaces once placed, nil for none, and reports whether there
// is the room: what old holds counts as given back, and old is not let go
// of meanwhile (busy). Asked of the budget with old's room counted twice, a
// function compiled again with code as large as half the budget -- an
// asm.js program's loop of ten thousand instructions -- had its finished
// compile thrown away.
func (s *jitState) regRoomFor(old *jitRegEntry, need int) bool {
	if old == nil {
		return s.makeRoom(need)
	}
	old.busy++
	ok := s.makeRoom(need - s.regReplaced(old))
	old.busy--
	return ok
}

// jitRegPlace places mc, e's code, the backend's of f, built from c's
// register code lowered with its feedback rf, in the JIT's arena, and
// fills e from what the build found; it reports false where the JIT has
// no room for it now, or the host places no code. old, where not nil, is
// the code e replaces once placed (jitRegReplaced).
func (r *Runtime) jitRegPlace(e *jitRegEntry, c *regCode, rf *jitRegFeedback, f *ssa.Func, mc *mir.Code, looped map[uint32]bool, old *jitRegEntry) bool {
	return r.jitRegPlaceWith(e, c, rf, f, mc, looped, old, nil, nil)
}

// jitRegShaped is what an entry's code describes of itself that the code,
// its build and its program decide, and nothing of the runtime's
// (jitRegShapeOf): made where the code is placed, on its worker for a
// compile in the background (jitRegJob's shaped), and taken into the entry
// as it is installed (jitRegPlaceWith). need is the code's footprint,
// hostsLeft the register pcs of the calls it leaves -- to Go (ssa.Func's
// HostsLeft), or, a construction, to the interpreter by a deoptimization
// for want of feedback (its UnfedGuards') -- and e an entry
// holding the rest (takeShape).
type jitRegShaped struct {
	e         jitRegEntry
	need      int
	hostsLeft []int32
}

// jitRegShapeOf is the shape (jitRegShaped) of code, the backend's mc of
// f, built from c's register code lowered as p, with entries at the loops'
// headers looped. Made at the install of a compile in the background, its
// scans of the register code and its table of the register code's length
// had been part of the runtime goroutine's time.
func jitRegShapeOf(c *regCode, p *ir.Program, f *ssa.Func, mc *mir.Code, code *jit.SSACode, looped map[uint32]bool) *jitRegShaped {
	sh := &jitRegShaped{need: jit.CodeFootprint(mc)}
	e := &sh.e
	e.p = p
	e.scratch = f.Scratch
	e.keeps, e.keepBase = f.Keeps, mc.KeepBase()
	e.room, e.inlineLevels = f.FrameRoom, f.FrameLevels
	e.inlined = f.InlinedSize
	// Past its operands' first: its operands, loops' slots, homes, the
	// inlined frames native calls are made from, and its native calls'
	// records' two slots, as the code lays them (mir's Code.FramePast).
	e.frame = mc.FramePast
	// Of those, the slots that hold values (jitRegMadeIn).
	if f.HomesEnd != 0 {
		e.values = f.HomesEnd - p.Locals
	}
	if f.Loops {
		e.values = max(e.values, f.LoopsEnd-p.Locals)
	}
	if f.InlineCallsEnd != 0 {
		e.values = max(e.values, f.InlineCallsEnd-p.Locals)
	}
	// The register snapshot its calls of Go push past its frame's end
	// (mir's Code.Snapshot), room as its frame is.
	e.room = max(e.room, e.frameEnd()+mc.Snapshot)
	e.snapshot = mc.Snapshot
	if len(looped) > 0 {
		e.loops = make([]uint32, 0, len(looped))
		for rpc := range looped {
			if code.HasEntry(p.At(rpc)) {
				e.loops = append(e.loops, rpc)
			}
		}
		slices.Sort(e.loops)
	}
	e.findReturns(c.rc)
	e.rc = c.rc
	if p.Origin != nil && p.Starts != nil && len(p.Starts)-1 >= len(c.rc.Code) {
		e.at = p.Starts[:len(c.rc.Code)]
	} else {
		e.at = make([]int32, len(c.rc.Code))
		for rpc := range e.at {
			e.at[rpc] = int32(p.At(uint32(rpc)))
		}
	}
	var returnsBuf [8]int32
	returns := returnsBuf[:0]
	for pc, in := range p.Code {
		switch in.Op {
		case ir.Return:
			returns = append(returns, int32(pc))
		case ir.Jump, ir.Branch:
			e.startLoop = e.startLoop || in.Target == 0
		}
	}
	if len(returns) > 0 {
		e.returns = slices.Clone(returns)
	}
	e.inlineWork = slices.Clone(f.InlineWork)
	for i := 1; i < len(e.inlineWork); i++ {
		e.inlineWork[i].Instrs += e.inlineWork[i-1].Instrs
	}
	e.loopMean = e.irLoopMean(c)
	e.callsNative = len(mc.Calls) != 0
	e.loopCalls = e.callsNative || jitNeedsLoop(mc.GoCalls)
	// Register pcs both: a header's PC is its register pc (ssa.Header's PC,
	// which LowerReg's maps give).
	e.unresumed = slices.Clone(f.Unresumed)
	e.peeled = slices.Clone(f.Peeled)
	if len(f.HostsLeft) > 0 {
		sh.hostsLeft = make([]int32, 0, len(f.HostsLeft))
		for _, pc := range f.HostsLeft {
			if pc >= 0 && pc < len(p.Origin) {
				sh.hostsLeft = append(sh.hostsLeft, int32(p.Origin[pc]))
			}
		}
	}
	if len(f.UnfedGuards) > 0 {
		e.unfedGuards = make([]int32, 0, len(f.UnfedGuards))
		for _, pc := range f.UnfedGuards {
			if pc >= 0 && pc < len(p.Origin) {
				rpc := int32(p.Origin[pc])
				e.unfedGuards = append(e.unfedGuards, rpc)
				if int(rpc) < len(c.rc.Code) && regAt(c.code, int(rpc)).Op() == bytecode.RNewW {
					// A construction no run has made, which the code leaves
					// by a deoptimization as it had left it to Go: seldom
					// made where inlined too (InlineExit), as before it
					// came under the check. Left out, a callee's
					// construction on a path that throws -- prepack's
					// invariant's new Error -- had kept the callee from
					// being inlined at all, its call there not made.
					sh.hostsLeft = append(sh.hostsLeft, rpc)
				}
			}
		}
	}
	e.unentered = slices.Clone(f.Unentered)
	var ownedBuf [8]uint16
	owned := ownedBuf[:0]
	mapped := c.fn.MappedArguments && c.fn.ParamCount != 0
	for _, w := range c.rc.Code {
		switch w.Op() {
		case bytecode.RApplyArgs:
			e.handsOn, e.mapsArgs = int32(w.C())+1, mapped
		case bytecode.RArgsIndex:
			e.mapsArgs = mapped
		}
		if reg, ok := regOwnedDest(w); ok && !slices.Contains(owned, uint16(reg)) {
			owned = append(owned, uint16(reg))
		}
	}
	if len(owned) > 0 {
		e.owned = slices.Clone(owned)
	}
	e.kinds = f.Kinds
	return sh
}

// pastWindow is how many slots past its scratch slots e's code may write
// in a run: its frame's, and the inlined frames' and loops' its exits
// write (room).
func (e *jitRegEntry) pastWindow() int { return max(e.frameEnd(), e.room) }

// frameEnd is how many slots past its scratch slots e's frame takes (mir's
// Code.FramePast): where a native callee's window starts.
func (e *jitRegEntry) frameEnd() int { return e.frame }

// takeShape gives e what sh's entry holds of its code's shape
// (jitRegShapeOf).
func (e *jitRegEntry) takeShape(sh *jitRegShaped) {
	x := &sh.e
	e.scratch, e.keeps, e.frame, e.values = x.scratch, x.keeps, x.frame, x.values
	e.keepBase, e.snapshot = x.keepBase, x.snapshot
	e.room, e.inlineLevels, e.inlined = x.room, x.inlineLevels, x.inlined
	e.loops = x.loops
	e.retPC, e.retReg, e.retUndef, e.goesOn = x.retPC, x.retReg, x.retUndef, x.goesOn
	e.rc, e.at, e.returns, e.loopMean, e.callsNative, e.loopCalls, e.startLoop = x.rc, x.at, x.returns, x.loopMean, x.callsNative, x.loopCalls, x.startLoop
	e.inlineWork = x.inlineWork
	e.unresumed, e.unentered, e.kinds, e.peeled, e.mapsArgs, e.handsOn = x.unresumed, x.unentered, x.kinds, x.peeled, x.mapsArgs, x.handsOn
	e.unfedGuards, e.owned = x.unfedGuards, x.owned
}

// jitRegPlaceWith is jitRegPlace of code a compile in the background
// placed already, if placed is not nil (jitRegJob's placed): taken as it
// is, or closed where there is no room for it; sh, with it, is the shape
// its worker made of it (jitRegShapeOf).
func (r *Runtime) jitRegPlaceWith(e *jitRegEntry, c *regCode, rf *jitRegFeedback, f *ssa.Func, mc *mir.Code, looped map[uint32]bool, old *jitRegEntry, placed *jit.SSACode, sh *jitRegShaped) bool {
	s := r.jit
	p := e.p
	if placed == nil {
		// Its shape made of the code placed here.
		sh = nil
	}
	need := 0
	if sh != nil {
		need = sh.need
	} else {
		need = jit.CodeFootprint(mc)
	}
	if e.frameOnly {
		need += len(f.Inlined) * int(unsafe.Sizeof(jitFramePrice{}))
	}
	// And what the compile had its function's state hold besides -- the
	// pools of the literals, closures and constructions it makes, filled
	// as it was built -- which regAccount counts once it is placed. Asked
	// for the code alone, top-level code declaring forty functions, its
	// closures' pools 206 KB, was placed with 106 KB of code at a budget of
	// 256 KB, which the two then held past while it ran, neither one the
	// cache's to reclaim.
	grown := 0
	if l := e.life; l != nil && l.regCounted {
		grown = max(jitEntryFixed+l.learnedBytes()-l.bytes, 0)
	}
	s.budget = r.jitBudget()
	if !s.regRoomFor(old, need+grown) {
		// No room, all the cache holds young or in use: not compiled again
		// for want of it until the cache has let some code go (generation);
		// and, the function's code compiled again, not until there is the
		// room it was short of (reoptRoom).
		e.life.deferred, e.life.generation = true, s.generation
		if old != nil {
			e.life.reoptRoom = max(need+grown-s.regReplaced(old), 1)
		}
		// Nor its programs, which the compile asks for again: they would
		// take the room it is remembered in.
		if l := s.regLowered[e.key]; l != nil {
			s.dropRegLowering(e.key, l)
		}
		if placed != nil {
			placed.Close()
		}
		return false
	}
	e.life.deferred, e.life.reoptRoom = false, 0
	code, err := placed, error(nil)
	if code == nil {
		code, err = jit.NewSSACode(s.arena, mc)
	}
	if err != nil {
		// The host places no code (jit.ErrUnavailable), which is the
		// only failure: code of any length is placed.
		s.unavailable = true
		return false
	}
	s.inlined += uint64(len(f.Inlined))
	s.inlinedCode += uint64(f.InlinedCode)
	if len(f.InlineRefusals) != 0 {
		r.jitNoteInlineRefusals(e, f.InlineRefusals)
	}
	e.code, e.bytes = code, need
	if e.frameOnly && len(f.Inlined) != 0 {
		e.framePrices = make([]jitFramePrice, len(f.Inlined))
		for i, cl := range f.Inlined {
			e.framePrices[i] = jitFramePrice{cl, f.FramePrices[i]}
		}
		sort.Slice(e.framePrices, func(i, j int) bool { return e.framePrices[i].cl < e.framePrices[j].cl })
	}
	r.jitWireInSeen(rf.fb.cl, c, code)
	e.setBridgeWord()
	s.regCodeAdd(e)
	// What the entry and its program hold, by the function's instructions:
	// the room the next compile asks for first.
	s.learn(len(c.rc.Code), need+p.Footprint())
	e.targets = jitTargetsOf(e.life)
	s.ssaKeeps = max(s.ssaKeeps, f.Keeps)
	if sh == nil {
		sh = jitRegShapeOf(c, p, f, mc, code, looped)
	}
	e.takeShape(sh)
	if life := e.life; life != nil {
		// The register pcs of the calls it leaves to Go (ssa.Func's
		// HostsLeft), one of which its code has never made is seldom made
		// (InlineExit): made anew with the shape (jitRegShapeOf), the list
		// it replaces left as it was for a snapshot that holds it
		// (ssaHostsLeft).
		life.ssaHostsLeft = sh.hostsLeft
		if f.CallbackSeen && life.jitLearned != nil {
			life.callbackSeen = true
		}
	}
	// The pools' roots and prototypes escape analysis took, which the
	// objects it does not make are made with at an exit.
	rf.fb.keepVirtuals(f.VirtualAsked)
	// The closures it makes that it only calls (ssa.Func's Called), and its
	// loops' callbacks, those it does not make among them.
	rf.fb.called = f.Called
	rf.fb.callbacks, rf.fb.unmade = f.Callbacks, f.Unmade
	// What the code reads by address, its feedback's keep; the closure
	// and the function the feedback asked are not, nor its inlined
	// callees' feedback (regCallees), the compile's, each of the closure
	// it was asked of: kept, a callee inlined by its code (ssa.InlineSite's
	// ByCode) had kept the closure it was learned from, and what that
	// captured, for as long as the code lived.
	// Its lists drawn from the compile's scratch are copied out first, the
	// scratch's to the next compile (detachScratch); nor is found kept,
	// the compile's marks of the calls whose targets it found.
	e.keep = rf.fb.keep()
	e.keep.detachScratch()
	e.keep.names = e.keep.cl.names
	e.keep.learned = r.jitNamesIn(f)
	if r.heap.Poisons() {
		var baked []codeName
		f.Names(func(key uint32) { baked = r.codeNamed(baked, Atom(key)) })
		e.keep.baked = baked
	}
	e.keep.cl, e.keep.fn, e.keep.prog, e.keep.regSeen, e.keep.regCallees, e.keep.found, e.keep.self = nil, nil, nil, nil, nil, nil, nil
	e.keep.plainLinks = jitRegPlainLinks(f, e.keep.links)
	s.young.entry(e)
	// Its code calls through its links from now on, until it is closed
	// (regClose).
	s.regHoldLinks(e.keep, 1)
	s.holdNames(e.keep.names)
	s.holdNames(e.keep.learned)
	if h := r.jitCodeHook(); h != nil {
		// -jitcode's record of the code.
		h(jitFunctionOf(c.fn), code.Text(), mc)
	}
	if e.life != nil {
		e.spentAt = r.jitRegSpent(c, e)
	}
	return true
}

// Register code in the JIT's cache is held, aged, reclaimed and flushed by
// the cache's looks (makeRoom, flush): its bytes count in what the JIT
// holds (held, regHeld), against the one budget; makeRoom reclaims refusals
// first, then code unused this epoch and the one before, the least recently
// used first (regVictims); and flush drops code unused between two of its
// looks (regFlush). What the code learned is the function's (regLearned),
// and outlives it: compiled again once hot again, it is compiled with all
// of it. Before, register code had half the budget, counted by a scan of
// the cache at every compile, and was never let go of but with its
// function.

// regUses is how often e's code was used: Go's entries at its function's
// start and into its loops, the runs Go went on in it after it left, and
// native callers' calls through its link (jitEntry's uses).
func (s *jitState) regUses(e *jitRegEntry) uint64 {
	l := e.life
	if l == nil {
		return 0
	}
	n := l.starts + l.ssaStats.entries + l.goOns
	if k := s.regLinkFor(e); k != nil {
		n += k.in
	}
	return n
}

// regInUse reports whether e's code runs, or may go on, below Go now: a run
// of it, a native call of it, or a compile of its function in the
// background, which replaces it.
//
// A native call of it under way is one Go has the level of (regLevelsOf),
// or one whose context says it runs e's function (regCalled), as the stack
// form's inUse finds its entries' (called): code a native callee's level
// runs stays while the call does, Go having found its level or not -- the
// flush, at a back-edge budget Go gave a native callee's loop, had let
// such code go and closed it under the call, whose level Go then found no
// code for (jitRegLevelAt). Before, every function native callers call
// counted as in use while any native code ran, and the flush, which runs
// under native code, and the cache's room, which compiles asked for from
// calls of Go made, let none of them go: Octane's Mandreel kept its
// functions' code, and the budget, full for the benchmarks after it,
// refused zlib's and Typescript's compiles millions of times.
func (s *jitState) regInUse(e *jitRegEntry) bool {
	return s.regRunning(e) || s.regCalled(e)
}

// regRunning reports whether e's code runs below Go now as Go knows it: a
// run of it, a level of a native call of it Go found (regLevelsOf), or a
// compile of its function in the background -- regInUse but for the
// native calls only their contexts say are under way (regCalled).
func (s *jitState) regRunning(e *jitRegEntry) bool {
	return e.runs != 0 || e.busy != 0 || e.levels != 0 || s.regPendingJobs[e.key] != nil || s.regLevelsOf(e) != 0
}

// regCalledFns is the functions native calls under way run (regCalled),
// found once for a look at all the cache holds; none while no run's native
// code is.
func (s *jitState) regCalledFns() jitCalled {
	if s.regCalls.under {
		return s.regCalledInLook()
	}
	if s.ctxTop == 0 {
		return jitCalled{}
	}
	fns := s.regCalledFnsWalk()
	if h := s.rt.jitTest.scanCheck; h != nil {
		h(s.rt, jitScan{kind: jitScanCalledFns, fns: fns})
	}
	return fns
}

// regInUseOf is regInUse for a look at all the cache holds, the functions
// native calls under way run found once (regCalledFns).
func (s *jitState) regInUseOf(e *jitRegEntry, called jitCalled) bool {
	return s.regRunning(e) || called.has(e.key.Value())
}

// regLoopRuns reports whether code e's function has for a loop runs, which is
// counted on that code (regRunning): who lets go of the function's code lets go
// of what it learned as well, and of its loops' code, kept only until the run
// leaves it.
func (s *jitState) regLoopRuns(e *jitRegEntry) bool {
	return slices.ContainsFunc(e.loopCodes(), s.regRunning)
}

// regDropGone lets go of what belonged to functions that are gone, whose
// weak keys are empty (or whose realm is): their code, but where a run or
// a native call is in it still (regInUse), their kept state and their
// lowerings, the cells their typed arrays' sites learned into (lowered) among
// them. No call reaches a gone function's code again: a frame running
// it, a context or a closure would have kept the function. It runs at
// each look (regAge) and once a collector's cycle, as the cache first
// looks after it (flush), since a cycle is what collects a function.
func (s *jitState) regDropGone() {
	defer s.regLookEnd(s.regLookBegin())
	for key, e := range s.regCache {
		if key.gone() && !s.regInUse(e) {
			s.dropReg(key, e)
		}
	}
	for key, l := range s.regLearned {
		if key.gone() {
			s.regDropLife(key, l)
		}
	}
	for key, l := range s.regLowered {
		if key.gone() {
			s.dropRegLowering(key, l)
		}
	}
	for key, l := range s.lowered {
		if key.Value() == nil {
			s.dropLowering(key, l)
		}
	}
}

// regAge notes, at epoch now, which register code was used since the last
// look (jitRegEntry's used), and which functions' kept state
// (regLearned) was, and counts again what each function's state holds
// (regAccount); and lets go of what belonged to functions that are gone
// (regDropGone), of retired code only pins hold (regUnpinLeft), and of the
// links no code calls through of functions the cache holds nothing for
// (regPruneLinks).
func (s *jitState) regAge(now uint64) {
	s.regDropGone()
	s.regUnpinLeft()
	for key, e := range s.regCache {
		if key.gone() {
			continue
		}
		if u := s.regUses(e); u != e.seen {
			e.seen, e.used = u, now
		}
	}
	for key, l := range s.regLearned {
		if key.gone() {
			continue
		}
		if u := regLifeUses(l); u != l.seen {
			l.seen, l.used = u, now
		}
		if !l.regCounted {
			// One kept with no room for it (regLearnedOf) counted from now
			// on, the room made among it (makeRoom): what may be reclaimed
			// has grown, past the floor noted before.
			l.regCounted = true
			s.floorAt = 0
		}
		s.regAccount(l)
	}
	s.regPruneLinks()
}

// regAccount counts what l, a function's state (regLearned), holds now
// in what the JIT holds (regHeld), if the JIT keeps it (regCounted): its
// entry and what it learned, the object pools' objects among it
// (learnedBytes). Not its code, which its function's entry in regCache
// counts.
func (s *jitState) regAccount(l *jitEntry) {
	if l == nil || !l.regCounted {
		return
	}
	n := jitEntryFixed + l.learnedBytes()
	if n < l.bytes {
		s.floorAt = 0
	}
	s.regHeld += n - l.bytes
	l.bytes = n
}

// regDropLife lets go of l, the state the JIT kept for the function whose
// key is key (regLearned): what it learned, the objects its pools and its
// calls' targets hold among it. Learning again, the function makes a new
// one.
func (s *jitState) regDropLife(key jitKey, l *jitEntry) {
	if s.regLearned[key] == l {
		delete(s.regLearned, key)
	}
	// What names the state yet, code let go of, finds it with no object, nor
	// the code of the functions its calls learned, and their realm's with it.
	regForget(l)
	if l.regCounted {
		s.regHeld -= l.bytes
		l.bytes, l.regCounted = 0, false
		s.floorAt = 0
	}
}

// regLifeUses is how often the function whose state l is ran: its runs
// while it had no code (invoked, which its samples bring up to date,
// jitRegArm), and its code's uses (regUses).
func regLifeUses(l *jitEntry) uint64 {
	n := uint64(l.invoked) + l.starts + l.ssaStats.entries + l.goOns + l.slowCalls
	if k := l.regLink; k != nil {
		n += k.in
	}
	return n
}

// regLifeSpare reports whether l, the state of the function whose key is
// key, is one the cache may let go of whole (regVictims, regFlush): its
// function has no code in the cache -- code's state goes with it
// (regLetGo) -- none is being compiled for it or a loop of its (osrJob),
// and no code let go of still runs it (regRetired).
func (s *jitState) regLifeSpare(key jitKey, l *jitEntry, called jitCalled) bool {
	if e := s.regCache[key]; e != nil && (e.code != nil || s.regInUseOf(e, called)) {
		return false
	}
	if l.busy != 0 || l.osrJob != nil || s.regPendingJobs[key] != nil {
		return false
	}
	for _, e := range s.regRetired {
		if e.key == key || e.life == l {
			return false
		}
	}
	return true
}

// regLetGoLife lets go of the state of the function whose key is key,
// l, with what the cache holds for it -- an entry with no code, a
// refusal -- and its programs (regLifeSpare).
func (s *jitState) regLetGoLife(key jitKey, l *jitEntry) {
	if e := s.regCache[key]; e != nil {
		s.dropReg(key, e)
	}
	s.regDropLife(key, l)
	if lw := s.regLowered[key]; lw != nil {
		s.regTrimLowering(key, lw)
	}
}

// regPruneLinks lets go of the links (regLinks) of functions gone, and of
// those no code calls through of functions the cache holds nothing for
// (regUnlink).
func (s *jitState) regPruneLinks() {
	for key, l := range s.regLinks {
		if key.gone() {
			s.regDropLink(l)
			continue
		}
		s.regUnlink(l)
	}
}

// regUnlink lets go of l, a register link, once nothing calls through it:
// its function has nothing in the cache (regCache), no code holds it
// (refs, regHoldLinks), and no compile under way may -- one on the
// runtime's goroutine (regBuilds), or in the background, whose
// feedback has asked for it. A link is made at a call Go
// makes for a native caller, for a generic call to find the function by
// (regHint), and by every compile that calls a function natively: kept
// for good, a program streaming functions through the cache kept one for
// each it had ever called.
func (s *jitState) regUnlink(l *jitLink) {
	if l.refs != 0 || s.regLinks[l.key] != l || s.regCache[l.key] != nil {
		return
	}
	for _, rf := range s.regBuilds {
		if *rf != nil && slices.Contains((*rf).fb.keep().links, l) {
			return
		}
	}
	for _, j := range s.regJobs {
		if j.holdsLink(l) {
			return
		}
	}
	s.regDropLink(l)
}

// holdsLink reports whether j, a compile in the background, may call
// through l once installed: its feedback asked for l, which its keep held
// as it was handed over (jitRegJob's links) or its snapshot's questions
// took back, to be put back by its worker (jitSnapshot's effects, replay).
// Not its keep's links as they are, which the worker appends to meanwhile.
func (j *jitRegJob) holdsLink(l *jitLink) bool {
	if slices.Contains(j.links, l) {
		return true
	}
	if j.snap == nil {
		return false
	}
	// What every question's effect took back, the root's and its
	// callees' snapshots' alike.
	return slices.Contains(j.snap.s.gained.links, l)
}

// regBuilding notes *rf, the feedback of a register compile under way,
// whose links are let go of by none (regUnlink) until the function it
// returns is called, as the compile ends.
func (s *jitState) regBuilding(rf **jitRegFeedback) func() {
	s.regBuilds = append(s.regBuilds, rf)
	return func() { // gcroot: regBuilds has it, which traceJITRoots visits
		if i := slices.Index(s.regBuilds, rf); i >= 0 {
			s.regBuilds = slices.Delete(s.regBuilds, i, i+1)
		}
	}
}

// linksOnly makes fb's links each once, in the order of their first
// (jitLinksOnce), if they are not.
func (fb *jitFeedback) linksOnly() {
	if !fb.linksOnce {
		fb.links, fb.linksOnce = jitLinksOnce(fb.links), true
	}
}

// jitLinksOnce is links with each once, in the order of its first, made in
// place: by a scan of those before it for a few, by a set for more. A
// keep holds a link for each of its calls of the function natively, a
// callee inlined in a loop for each of its sites -- 25 a compile on
// Octane's Typescript, 626 at most -- and a scan of those before each had
// been some 196,000 comparisons for the code holding the most, at its
// placing and again at its closing.
func jitLinksOnce(links []*jitLink) []*jitLink {
	n := 0
	if len(links) <= 16 {
		for _, l := range links {
			if !slices.Contains(links[:n], l) {
				links[n] = l
				n++
			}
		}
	} else {
		seen := make(map[*jitLink]struct{}, len(links))
		for _, l := range links {
			if _, ok := seen[l]; !ok {
				seen[l] = struct{}{}
				links[n] = l
				n++
			}
		}
	}
	clear(links[n:])
	return links[:n]
}

// regDropLink takes l out of regLinks: native callers no longer call
// code through it, and its slot of the hint table is freed (regUnhint),
// where a call finds no link, and Go makes it.
func (s *jitState) regDropLink(l *jitLink) {
	l.clearCode()
	s.regUnhint(l)
	if s.regLinks[l.key] == l {
		delete(s.regLinks, l.key)
		if life := s.regLearned[l.key]; life != nil {
			life.calledIn += l.in
		}
	}
	if life := s.regLearned[l.key]; life != nil && life.regLink == l {
		life.regLink = nil
	}
}

// regHoldLinks counts code whose keep is fb calling through each of its
// links once (jitLink's refs), by d: 1 as the code is placed, -1 as it is
// closed, when a link no code calls through any longer is let go of
// (regUnlink). Its links are made each once first (jitLinksOnce), where
// the worker that placed the code has not.
func (s *jitState) regHoldLinks(fb *jitFeedback, d int) {
	if fb == nil {
		return
	}
	fb.linksOnly()
	for _, l := range fb.links {
		l.refs += d
		if d < 0 && l.refs <= 0 {
			l.refs = 0
			s.regUnlink(l)
		}
	}
}

// regVictims appends to v what of the register code makeRoom may reclaim at
// epoch now (listVictims): the programs lowered for functions
// (regLoweringSpare), refusals, and code not used this epoch or the one
// before (jitCodeAge), none in use, each with the program its code was
// compiled from, which goes with it (regReclaim).
//
// A program kept is the cheapest to reclaim, whatever its function's
// entry: the next compile that asks for it lowers it again, at a few
// percent of a compile's cost. Before, a function's programs went only
// with its entry, and the inlining kind -- a callee's, which its callers'
// compiles asked for -- stayed with a callee whose code was young or in
// use: of the 38.5 MB Octane's programs held at its end, 71% were callees'
// kept for inlining, and the budget, full, refused compiles for them.
func (s *jitState) regVictims(v []jitVictim, now uint64) []jitVictim {
	for key, l := range s.regLowered {
		if n := s.regLoweringSpare(key, l); n > 0 {
			serial, _ := s.regVictimSerial(key, l.made)
			v = append(v, jitVictim{key: key, l: l, reg: true, class: jitVictimLowering, used: l.used, serial: serial, bytes: n})
		}
	}
	called := s.regCalledFns()
	for key, e := range s.regCache {
		if s.regInUseOf(e, called) || s.regLoopRuns(e) {
			continue
		}
		class := uint8(jitVictimRefusal)
		if e.code != nil {
			if e.used+jitCodeAge > now && !s.settling {
				continue
			}
			class = jitVictimCode
		}
		n := e.bytes
		if l := s.regLowered[key]; l != nil {
			n += l.bytes - s.regLoweringSpare(key, l)
		}
		if l := e.life; l != nil && l.regCounted {
			// What it learned that holds objects goes with it (regForget),
			// and a refusal's state with it whole (regLetGoLife).
			if e.code == nil {
				n += l.bytes
			} else {
				n += max(l.bytes-jitEntryFixed, 0) / 2
			}
		}
		serial, compiled := uint64(e.serial), true
		if class == jitVictimRefusal {
			serial, compiled = s.regVictimSerial(key, serial)
		}
		v = append(v, jitVictim{key: key, re: e, reg: true, compiled: compiled, class: class, used: e.used, serial: serial, bytes: n})
	}
	// The state kept of functions the cache holds nothing for -- warming
	// up, or their code let go of -- reclaimed with the refusals.
	for key, l := range s.regLearned {
		if s.regCache[key] != nil || s.regParked[key] != nil || !l.regCounted || !s.regLifeSpare(key, l, called) {
			continue
		}
		v = append(v, jitVictim{key: key, e: l, reg: true, class: jitVictimRefusal, used: l.used, serial: l.serial, bytes: l.bytes})
	}
	return v
}

// regVictimSerial is the serial makeRoom orders a victim of the function
// whose key is key by, among those of its class and epoch: its state's
// (regLearned), numbered as the states are made, with refusals and
// lowerings, which share their classes with the states and with each
// other; or, with none, or, the cache's own, its own. Ties had been broken
// by the order the cache's maps gave them, which is the process's, and
// which of two programs or two warming states went first had a full
// budget's compiles differ from one run to the next. It reports whether
// the serial is its own (own), which a refusal's is where its function
// has no state: a compile's (jitState's regSerial), whose numbers are not
// the states' (jitVictim's compiled).
func (s *jitState) regVictimSerial(key jitKey, own uint64) (uint64, bool) {
	if l := s.regLearned[key]; l != nil && l.serial != 0 {
		return l.serial, false
	}
	return own, true
}

// regLoweringHeld is the kind of l's program that the code the cache holds
// for its function, whose key is key, was compiled from (jitRegEntry's p),
// or -1 for none: that program goes on being held, by the code, whatever
// l does, and goes with it (regReclaim).
func (s *jitState) regLoweringHeld(key jitKey, l *jitLowering) int {
	if e := s.regCache[key]; e != nil && e.code != nil && e.p != nil {
		for k, p := range l.progs {
			if p == e.p {
				return k
			}
		}
	}
	return -1
}

// regLoweringSpare is what of l, the register lowering of the function
// whose key is key, makeRoom and the flush may reclaim (regTrimLowering):
// its programs but the one its function's code holds (regLoweringHeld) --
// all of it, with no such program -- or nothing while a compile of the
// function uses them (jitLowering's busy, a compile in the background).
func (s *jitState) regLoweringSpare(key jitKey, l *jitLowering) int {
	if l.busy != 0 || s.regPendingJobs[key] != nil {
		return 0
	}
	held := s.regLoweringHeld(key, l)
	if held < 0 {
		return l.bytes
	}
	return l.bytes - jitLoweringFixed - l.progs[held].Footprint()
}

// regTrimLowering lets go of what of l, the register lowering of the
// function whose key is key, is spare (regLoweringSpare): its programs but
// the one its function's code holds, or, with none, l itself. A compile
// that asks for one lowers it again (jitRegLower); what failed to lower
// stays known, holding nothing.
func (s *jitState) regTrimLowering(key jitKey, l *jitLowering) {
	if l.busy != 0 || s.regPendingJobs[key] != nil || s.regLowered[key] != l {
		return
	}
	held := s.regLoweringHeld(key, l)
	if held < 0 {
		s.dropRegLowering(key, l)
		return
	}
	n := l.footprint()
	for k, p := range l.progs {
		if k == held || p == nil || p == l.progs[held] {
			// Its own, or the one it shares with the kinds whose program the
			// code holds (jitRegLowerKinds), which frees nothing.
			continue
		}
		l.done[k], l.progs[k], l.errs[k] = false, nil, nil
	}
	n -= l.footprint()
	l.bytes -= n
	s.lowerBytes -= n
	s.floorAt = 0
}

// regReclaim drops x, register code makeRoom listed, if it still is a
// victim at epoch now (reclaim).
func (s *jitState) regReclaim(x *jitVictim, now uint64) {
	e := x.re
	if e == nil {
		// A function's state alone (regVictims).
		if l := x.e; s.regLearned[x.key] == l && s.regCache[x.key] == nil && s.regLifeSpare(x.key, l, s.regCalledFns()) {
			// Reclaimable when listed, it was not of the floor (listVictims),
			// which stays: reset, a stream of functions each taking the room
			// of another's state had the next compile refused room list all
			// the cache holds again, at every function.
			floorAt := s.floorAt
			s.regLetGoLife(x.key, l)
			s.floorAt = floorAt
			s.evicted++
		}
		return
	}
	if s.regCache[x.key] != e || s.regInUse(e) || s.regLoopRuns(e) || (e.code != nil) != (x.class == jitVictimCode) || e.code != nil && e.used+jitCodeAge > now && !s.settling {
		return
	}
	if e.code == nil && e.life != nil && s.regLearned[x.key] == e.life && s.regLifeSpare(x.key, e.life, s.regCalledFns()) {
		// A refusal, with what its function learned (regVictims).
		s.regLetGoLife(x.key, e.life)
	} else {
		s.regLetGo(x.key, e)
	}
	if l := s.regLowered[x.key]; l != nil {
		s.dropRegLowering(x.key, l)
	}
	s.evicted++
}

// regFlush drops, at the flush's tick, the register code unused since the
// flush's last look, not young, not in use (flush): used are the code that
// ran, by its uses, and the callees of code used -- inlined there, or
// called natively -- whose own uses do not count what runs of them there,
// and whose state what the caller compiles again learns from. It lets go of
// the programs no compile asked for since its last look (regTrimLowering),
// as the flush ages code: a callee's program for inlining, which no caller
// is compiled with any longer, had been kept for as long as the callee's
// code, the callee warm or not. And it lets go of all the JIT keeps for the
// functions of a realm none of whose code was used and none of whose
// functions ran since its last look, but their code, which goes as any code
// does: what they learned, their entries with no code, their programs. A
// realm a host dropped is reachable from them, what its functions learned
// holding its objects, and only so let go of.
func (s *jitState) regFlush(tick, now uint64) {
	called := s.regCalledFns()
	cur := s.rt.jitRealmKey()
	live := map[weak.Pointer[Realm]]bool{cur: true}
	used, ran := map[jitKey]bool{}, map[jitKey]bool{}
	var work []jitKey
	for key, e := range s.regCache {
		if key.realm != cur {
			s.manyRealms = true
		}
		if e.code == nil {
			continue
		}
		// Code running all the while counts no use: its loop's callees,
		// inlined there, are used by it all the same. So are those of a run
		// in the function's code for a loop, which is counted on that code.
		if u := s.regUses(e); u != e.flushSeen || e.flushAt == 0 || s.regInUseOf(e, called) || s.regLoopRuns(e) {
			e.flushSeen, e.flushAt = u, tick+1
			used[key] = true
			work = append(work, key)
		}
	}
	for key, l := range s.regLearned {
		if key.realm != cur {
			s.manyRealms = true
		}
		if u := regLifeUses(l); u != l.flushSeen {
			l.flushSeen = u
			live[key.realm] = true
			if l.codeLost || l.holds() {
				ran[key] = true
			}
		}
	}
	mark := func(key jitKey) {
		if !used[key] {
			used[key] = true
			work = append(work, key)
		}
	}
	markClosure := func(cl *closure) {
		if cl != nil {
			mark(s.regKeyOfClosure(cl))
		}
	}
	markFeedback := func(fb *jitFeedback) {
		if fb == nil {
			return
		}
		for _, cl := range fb.inlined {
			markClosure(cl)
		}
		for _, l := range fb.links {
			mark(l.key)
		}
	}
	// Code let go of or compiled again under a run is among the retired until the
	// run leaves it, and uses what it inlines as long.
	for _, e := range s.regRetired {
		if s.regInUseOf(e, called) {
			mark(e.key)
			markFeedback(e.keep)
		}
	}
	for len(work) != 0 {
		key := work[len(work)-1]
		work = work[:len(work)-1]
		live[key.realm] = true
		if e := s.regCache[key]; e != nil {
			markFeedback(e.keep)
			for _, o := range e.loopCodes() {
				markFeedback(o.keep)
			}
		}
		if l := s.regLearned[key]; l != nil {
			for _, calls := range [2][]jitInline{l.inlines, l.nativeCalls} {
				for i := range calls {
					markClosure(calls[i].closure())
				}
			}
		}
	}
	for key, e := range s.regCache {
		if e.code == nil || used[key] {
			continue
		}
		if e.used+jitCodeAge > now || s.regInUseOf(e, called) {
			continue
		}
		s.regLetGo(key, e)
		if l := s.regLowered[key]; l != nil {
			s.dropRegLowering(key, l)
		}
		s.flushed++
	}
	// Code parked goes once a flush age has gone by since (regAgeParked), and
	// back into the cache at its next use: what the functions it inlines
	// learned is let go of after it.
	for _, e := range s.regParked {
		for _, key := range e.parked.inlined {
			ran[key] = true
		}
	}
	// What the functions with no code learned, as where the code had gone
	// here (regLetGo). A collection let go of the code of some; others never
	// had any: a caller's compile inlined them, or asked what they learned
	// and was handed over, or theirs was refused. Two functions that call
	// each other each name the other's code, and a program run once left
	// them for good.
	for key, l := range s.regLearned {
		if !l.codeLost && !l.holds() || used[key] || ran[key] || l.used+jitCodeAge > now || s.regParked[key] != nil {
			continue
		}
		if e := s.regCache[key]; e != nil && e.code != nil {
			l.codeLost = false
			continue
		}
		if !s.regLifeSpare(key, l, called) {
			continue
		}
		// Compiled later, it is compiled again only where it had code.
		l.regFlushed = l.regFlushed || l.codeLost
		l.codeLost = false
		regForget(l)
		s.regAccount(l)
	}
	// The realms none of whose functions ran: what the JIT keeps of their
	// functions with no code.
	for key, l := range s.regLearned {
		if live[key.realm] || l.used+jitCodeAge > now || s.regParked[key] != nil || !s.regLifeSpare(key, l, called) {
			continue
		}
		s.regLetGoLife(key, l)
	}
	for key, e := range s.regCache {
		if live[key.realm] || e.code != nil || e.life != nil || s.regInUseOf(e, called) {
			continue
		}
		s.dropReg(key, e)
	}
	s.regUnpinLeft()
	// Programs asked for since the last look were found used then
	// (jitLowering's used, the cache's age at the ask, regLowering).
	last := s.regLowerLook
	s.regLowerLook = s.agedAt
	if last == 0 {
		return
	}
	for key, l := range s.regLowered {
		if l.used < last {
			s.regTrimLowering(key, l)
		}
	}
}

// regKeyOfClosure is the key of cl's function's code in cl's realm, the
// current one's where it has none: the key its code is cached by.
func (s *jitState) regKeyOfClosure(cl *closure) jitKey {
	if cc := cl.closureCode; cc != nil && cc.jitRegKey.Pointer != (weak.Pointer[bytecode.Function]{}) {
		return cc.jitRegKey
	}
	re := cl.realm
	if re == nil {
		return s.rt.jitKeyOf(cl.fn)
	}
	if re.jitSelf == (weak.Pointer[Realm]{}) {
		re.jitSelf = weak.Make(re)
	}
	return jitKey{weak.Make(cl.fn), re.jitSelf}
}

// regLetGo drops e, the code of the function whose key is key, from the
// cache for room or for going unused: the function warms up anew, and
// compiled again once it is hot is compiled with what it had learned of its
// sites -- what holds no object (regForget).
func (s *jitState) regLetGo(key jitKey, e *jitRegEntry) {
	had := e.code != nil
	s.dropReg(key, e)
	if l := e.life; l != nil {
		l.invalid, l.warming, l.reopt, l.learning, l.requested = false, false, false, false, false
		s.jitBridgeWordOf(l)
		regForget(l)
		l.regFlushed = l.regFlushed || had
		s.regAccount(l)
	}
}

// regForget has l, what a function's register code learned (regLearned),
// keep only what holds no object, once the cache let its code go: the sites
// whose speculation failed, the reads and the arithmetic it met others at,
// where Go went on, its lowerings' hints, and which sites deoptimized how
// often and are at the top of their ladder for it (regForgotten). The rest
// -- the callees its calls met, the closures it inlined, the pools its
// constructions and literals took their objects from, the generators its
// loops met -- holds the objects its code was compiled for, and the pools
// every object they handed out, the program's: kept with the function,
// whose bytecode outlives them, they had kept a benchmark's whole heap
// alive after it ended, which every later collection marked again -- AWFY
// DeltaBlue's 35 MB through Havlak, whose collections took half as long
// again. The function relearns them once it runs again. Its link stays:
// native callers call the function through it whatever code it has,
// regLinks keeps it by the function's key, and it holds no object of the
// program.
func regForget(l *jitEntry) {
	if o := l.jitLearned; o != nil {
		o.dropped()
		l.jitLearned = regForgotten(o)
	}
}

// dropReg closes e's code, or, while a run or a native call is in it, has
// the last of them close it (dropped), and takes it out of the cache, its
// function's code for its loops with it.
func (s *jitState) dropReg(key jitKey, e *jitRegEntry) {
	s.dropRegFor(key, e, nil)
}

// dropRegFor is dropReg of e, the function's code by replaces where by is
// not nil (jitRegCached): the function's code for its loops then stays but
// what the install lets go of (regOSRAtInstall).
func (s *jitState) dropRegFor(key jitKey, e, by *jitRegEntry) {
	if s.regCache[key] == e {
		delete(s.regCache, key)
		s.regLinkUpdate(key, nil)
		if l := s.regLinks[key]; l != nil {
			// Its function's link, if no code calls through it.
			defer s.regUnlink(l)
		}
		s.regHeld -= e.bytes
		if by == nil {
			// Let go of with nothing in its place: its function's code
			// for on-stack replacement goes with it.
			s.regDropOSR(e)
		} else {
			s.regOSRAtInstall(e.life, by)
		}
		if e.code != nil {
			// Room made: compiles deferred for want of it are asked again
			// (jitRegPlace).
			s.generation++
		}
		// What the floor noted as held for good has gone, and its
		// function's state, which its code had kept, is the cache's to
		// reclaim now (regLifeSpare): looked for again. Kept, the floor had
		// a full budget refuse room with a hundred kilobytes of such states
		// reclaimable, the JIT holding past its budget until the epoch's
		// end.
		s.floorAt = 0
	}
	e.dropped, e.cached = true, false
	e.setBridgeWord()
	s.regClose(e)
}

// regClose closes the code of e, which the cache let go of (dropped), once
// no run and no native call is in it.
func (s *jitState) regClose(e *jitRegEntry) {
	if !e.dropped || e.code == nil {
		return
	}
	if e.pins != 0 || s.regInUse(e) {
		// In use: kept where a level running it finds it (jitRegLevelAt)
		// -- a native call of it under way, which a call of Go from its
		// level returned to (jitRegPinLevel), say -- and closed once the
		// last use is done (jitRegCloseRetired).
		if e.retiredAt == 0 {
			e.usedAtTop = 0
			s.regRetired = append(s.regRetired, e)
			e.retiredAt = int32(len(s.regRetired))
			s.regRetiredBytes += e.bytes
			s.regRetiredMost = max(s.regRetiredMost, s.regRetiredBytes)
			s.regRetiredDue(e)
		}
		return
	}
	s.regCloseUnused(e)
}

// regCloseUnused is regClose of e, dropped and with code, which nothing
// pins or uses.
func (s *jitState) regCloseUnused(e *jitRegEntry) {
	if len(s.bridges) != 0 {
		s.jitBridgeForget(e)
	}
	s.regCodeDrop(e)
	s.jitForgetCalls(e.code)
	_ = e.code.Close()
	if jitClosedCheck != nil {
		jitClosedCheck(s, e.code)
	}
	s.regHoldLinks(e.keep, -1)
	if e.keep != nil {
		s.letGoNames(e.keep.names)
		s.letGoNames(e.keep.learned)
	}
	// What the code read by address, and the calls' targets it was
	// compiled for, go with it: the entry stays where its function's
	// template names it until a call finds it let go of (jitRegLetGoOf),
	// and a function not called again had kept them -- holders, pools,
	// closures -- for good.
	e.code, e.keep, e.targets = nil, nil, nil
	if s.regGoOnFrom == e {
		s.regGoOnFrom = nil
	}
	s.young.closed(e)
	e.setBridgeWord()
	// No context names it now: none runs the code (regInUse).
	s.regSelfFree(e)
	if i := e.retiredAt; i != 0 {
		// Its place goes to the last, and the list its closing waits on
		// lets go of it, whose realm it holds.
		last := len(s.regRetired) - 1
		s.regRetired[i-1] = s.regRetired[last]
		s.regRetired[i-1].retiredAt = i
		s.regRetired[last] = nil
		s.regRetired = s.regRetired[:last]
		// Room made (makeRoom's floor).
		s.regRetiredBytes -= e.bytes
		s.floorAt = 0
		switch at := e.waitAt; {
		case e.retiredWait == retiredDue && int(at) < len(s.regDue) && s.regDue[at] == e:
			s.regDue[at] = nil
			for n := len(s.regDue); n != 0 && s.regDue[n-1] == nil; n-- {
				s.regDue = s.regDue[:n-1]
			}
		case e.retiredWait == retiredUsed:
			s.regUsed[at].e = nil
			for n := len(s.regUsed); n != 0 && s.regUsed[n-1].e == nil; n-- {
				s.regUsed = s.regUsed[:n-1]
			}
		}
		e.retiredAt, e.retiredWait = 0, retiredHeld
	}
}

// jitClosedCheck, which the package's tests set, is given each code of the
// optimizing tier as it has been closed (regCloseUnused).
var jitClosedCheck func(s *jitState, code *jit.SSACode)

// jitCallName is a word of a context, or of its In words, that names a call's
// description, and the description's address (jitState's callNames).
type jitCallName struct {
	at   uintptr
	word *uintptr
}

// jitForgetCalls has no context name a call of code, which is about to be
// closed: the words that name the description of a native call (an
// abi.CallState) or of a call of Go (an abi.GoCallState) hold its address
// alone, and the code alone keeps it. A call that is over stays named until
// another is made in the context: by CallState and GoState, which native code
// writes at the call, by FrameMap, CallLast and GoLast, and by the copies the
// In words keep of a level whose callee the handlers run, which are written
// back as the callee returns (abi.InWords' InLevel). None of a call under way
// is meant: its code is in use, and is not closed (regInUse).
//
// The addresses are compared with those of the code's own descriptions, while
// it holds them: none of them can be another's.
func (s *jitState) jitForgetCalls(code *jit.SSACode) {
	if !s.regCalls.under || !s.regCalls.callsNamed {
		s.callNames = s.jitCallNames(s.callNames[:0])
		s.regCalls.callsNamed = s.regCalls.under
	}
	names := s.callNames
	if len(names) != 0 {
		for _, st := range code.CallStates() {
			forgetCallNames(names, uintptr(unsafe.Pointer(st)))
		}
		for _, st := range code.GoCallStates() {
			forgetCallNames(names, uintptr(unsafe.Pointer(st)))
		}
	}
	if !s.regCalls.under {
		s.callNames = letGoCallNames(names)
	}
}

// jitCallNames adds to names the words of every context that name a call's
// description, sorted by what they name.
func (s *jitState) jitCallNames(names []jitCallName) []jitCallName {
	add := func(word *uintptr) {
		if *word != 0 {
			names = append(names, jitCallName{*word, word})
		}
	}
	context := func(c *abi.Context) {
		add(&c.CallState)
		add(&c.CallLast)
		add(&c.GoState)
		add(&c.GoLast)
		add(&c.FrameMap)
		if c.In != 0 {
			in := c.Ins()
			add(&in.InLevel[abi.InLevelGoState])
			add(&in.InLevel[abi.InLevelCallState])
			add(&in.InCmpSt)
		}
	}
	for _, c := range s.ssaCtxs {
		context(c)
	}
	if s.rtCtx != nil {
		context(s.rtCtx)
	}
	slices.SortFunc(names, func(a, b jitCallName) int { return cmp.Compare(a.at, b.at) })
	return names
}

// forgetCallNames clears those of names, sorted, that name at.
func forgetCallNames(names []jitCallName, at uintptr) {
	i, _ := slices.BinarySearchFunc(names, at, func(n jitCallName, at uintptr) int { return cmp.Compare(n.at, at) })
	for ; i < len(names) && names[i].at == at; i++ {
		*names[i].word = 0
	}
}

// letGoCallNames empties names, whose room keeps no context.
func letGoCallNames(names []jitCallName) []jitCallName {
	clear(names)
	return names[:0]
}

// retiredWait is what the closing of a retired entry (regRetired) waits for.
type retiredWait uint8

const (
	// retiredHeld is an entry a run has pinned, which its unpinning
	// (jitGoUnpin) makes due; or one not retired.
	retiredHeld retiredWait = iota
	// retiredDue is one on regDue, looked at at the next jitRegCloseRetired.
	retiredDue
	// retiredUsed is one on regUsed, due once fewer runs are under way.
	retiredUsed
)

// regRetiredDue has the next jitRegCloseRetired look at e, retired.
func (s *jitState) regRetiredDue(e *jitRegEntry) {
	if e.retiredWait == retiredUsed {
		s.regUsed[e.waitAt].e = nil
	}
	if e.retiredWait != retiredDue {
		e.retiredWait, e.waitAt = retiredDue, int32(len(s.regDue))
		s.regDue = append(s.regDue, e)
	}
}

// jitRegPinLevel pins e's code, a native callee's that a call of Go from
// its level is made in, to the run in context root (goPinned), until the
// run's native code leaves (jitGoUnpin): once the call is done, its level
// goes on in that code, natively, and a drop of its entry meanwhile -- the
// cache's, for room, or for code compiled again -- had closed the code
// there (regClose) and left the level with no code to be unwound by.
func (r *Runtime) jitRegPinLevel(root int, e *jitRegEntry) {
	s := r.jit
	if root >= len(s.goRuns) || e.code == nil {
		return
	}
	run := &s.goRuns[root]
	if !run.pinned {
		s.pinGen++
		run.pinned, run.pinnedAt, run.pinGen = true, len(s.goPinned), s.pinGen
	} else if e.pinnedGen == run.pinGen {
		return
	} else if e.pins != 0 && slices.Contains(s.goPinned[run.pinnedAt:], e) {
		// Pinned by this run already, its stamp since a nested run's: the
		// list holds each code once, whatever runs pin it in turn.
		e.pinnedGen = run.pinGen
		return
	}
	e.pinnedGen = run.pinGen
	s.goPinned = append(s.goPinned, e)
	e.pins++
	if h := r.jitTest.pinsCheck; h != nil {
		h(r)
	}
}

// jitRegLevelRelease ends a call of Go's hold on e, the code of the native
// callee's level the call was made from (e.levels): the code pinned to the
// run in context root (jitRegPinLevel) and, where its entry was dropped
// meanwhile, closed or retired (regClose). Where jitRegLevelKept says the
// run pinned the code already and the entry was not dropped, the caller
// only counts the hold off, in line.
func (r *Runtime) jitRegLevelRelease(root int, e *jitRegEntry) {
	r.jitRegPinLevel(root, e)
	e.levels--
	r.jit.regClose(e)
}

// jitRegLevelKept reports whether the run in context root pinned e's code
// already (jitRegPinLevel's stamp) and e was not dropped: where the end of
// a call of Go's hold on it (jitRegLevelRelease) has nothing to do but
// count it off.
func (r *Runtime) jitRegLevelKept(root int, e *jitRegEntry) bool {
	runs := r.jit.goRuns
	return uint(root) < uint(len(runs)) && runs[root].pinned && e.pinnedGen == runs[root].pinGen && !e.dropped
}

// jitRegCloseRetired closes the entries dropped while their code was in use
// (regRetired) that no run pins any longer, nor uses (regInUse). It looks at
// those that may have come free alone (regDue), so that what it does goes by
// the entries that wait on it and not by all that are retired: one a run has
// pinned is due once the run unpins it (jitGoUnpin), and one a run is in, or
// a walk finds a native call using (regCalled, regLevelsOf), a call under a
// run, once fewer runs are under way (usedAtTop, regUsed) -- a run it was
// found among has ended. Only an entry held by a call of Go or a compile
// under way, or by a run whose native code has left for Go, stays due, of
// which there are as many as those. Looked at at each run's or call's end,
// each searched for in the list of the pins, a loop of native code that had
// called some thousands of functions, compiled again meanwhile, spent most
// of its time here.
func (s *jitState) jitRegCloseRetired() {
	for n := len(s.regUsed); n != 0 && s.regUsed[n-1].top > s.ctxTop; n-- {
		// Those found used under more runs than there are now, which are
		// the last: each was put there with as many runs under way as any
		// before it or more.
		e := s.regUsed[n-1].e
		s.regUsed[n-1].e = nil
		s.regUsed = s.regUsed[:n-1]
		if e != nil {
			e.retiredWait = retiredHeld
			s.regRetiredDue(e)
		}
	}
	if len(s.regDue) == 0 {
		return
	}
	defer s.regLookEnd(s.regLookBegin())
	// Closing one may retire others, which are due next time.
	due := s.regDue
	s.regDue, s.regDueSpare = s.regDueSpare[:0], nil
	for i, e := range due {
		due[i] = nil
		if e == nil || e.retiredAt == 0 {
			// Closed meanwhile.
			continue
		}
		s.regRetiredLooks++
		e.retiredWait = retiredHeld
		switch {
		case e.pins != 0:
		case e.busy != 0 || e.levels != 0 || e.runs != 0 && s.ctxTop == 0 || s.regPendingJobs[e.key] != nil:
			s.regRetiredDue(e)
		case e.runs != 0 || s.regLevelsOf(e) != 0 || s.regCalled(e):
			e.usedAtTop, e.retiredWait, e.waitAt = s.ctxTop, retiredUsed, int32(len(s.regUsed))
			s.regUsed = append(s.regUsed, retiredUse{e, s.ctxTop})
		default:
			s.regCloseUnused(e)
		}
	}
	s.regDueSpare = due[:0]
}

// regUnpinLeft closes the retired code only pins hold: no native call of
// its function is under way any longer, nor anything else in it (regInUse).
// A pin is the run's until its native code leaves (jitRegPinLevel), which
// need not be soon: a level that goes on natively after its call of Go
// returns without telling Go. The code a flush let go of under a loop that
// stays in native code, of functions the loop had not called for a while,
// had been kept until the loop ended, one more for each flush and compile.
// It runs where the cache looks (regAge), the flush has let code go
// (regFlush) and room is made (makeRoom): V8-like, as V8's collector frees
// code by a visit of the stack's frames, but by the function a level runs
// and not by its code: old code of a function that runs stays until a later
// look.
//
// What may still go into e's code, each by an address of it, and where it
// is seen:
//   - a native call's level, which its callee or a call of Go returns into:
//     every one is walked (regCalledFns, jitScanLevels), from the top of
//     each stretch of levels by their frame records. A level the handlers'
//     bridge entered, or the handlers called for one (jitIn), is the root of
//     a stretch of its own (nativeCalleeIn);
//   - a level of a call of Go under way, that Go has found or taken over, or
//     whose frame it put off: levels (regLevelsOf), and runs once taken over
//     (jitBridgeTake);
//   - a run Go entered, an entry at a loop's header among them: runs, from
//     before the entry (jitRegStretch) until its exit has been read by the
//     code's description (jitDriveStepBegin); a tail call's caller, until
//     the stretch ends (regGiveHeld);
//   - code just compiled, which its caller is about to enter: the cache
//     holds it, and it is not retired; let go of to settle the budget, it is
//     busy (settleKeeping);
//   - a compile on a worker: it is asked for by the function's key, whose
//     entries stay while it is under way (regPendingJobs), and what it makes
//     names other code by its links;
//   - other code, and the handlers: they call through the link and the entry
//     word, which are cleared as the cache lets the code go (regLinkUpdate,
//     setBridgeWord), before it is retired; a site that knows its callee by
//     its code (ssa.CallSite's ByCode) knows the function, not the machine
//     code;
//   - a suspended generator or async function: it keeps a register pc
//     (Place), and is resumed in the code its function has then. One that
//     runs is a level, or a run.
func (s *jitState) regUnpinLeft() {
	if len(s.goPinned) == 0 || len(s.regRetired) == 0 {
		return
	}
	called, left := s.regCalledFns(), false
	for _, e := range s.regRetired {
		if e.pins != 0 && !s.regInUseOf(e, called) {
			// Its stamp too: a call of Go from a level of it would pin it
			// again.
			e.pins, e.pinnedGen, left = 0, 0, true
			s.regRetiredDue(e)
		}
	}
	if !left {
		return
	}
	// The list's order and the runs' marks in it stay (jitGoRun).
	kept, at := s.goPinned[:0], 0
	keep := func(to int) {
		for ; at < to; at++ {
			if e := s.goPinned[at]; e.pins != 0 {
				kept = append(kept, e)
			}
		}
	}
	for i := range s.goRuns {
		if run := &s.goRuns[i]; run.pinned {
			keep(run.pinnedAt)
			run.pinnedAt = len(kept)
		}
	}
	keep(len(s.goPinned))
	clear(s.goPinned[len(kept):])
	s.goPinned = kept
	if h := s.rt.jitTest.pinsCheck; h != nil {
		h(s.rt)
	}
	s.jitRegCloseRetired()
}

// retiredUse is an entry of regUsed: a retired entry a walk found a native
// call using with top runs under way.
type retiredUse struct {
	e   *jitRegEntry
	top int
}

// dropRegCode drops every entry of the register code's cache, as the
// runtime releases its JIT.
func (s *jitState) dropRegCode() {
	defer s.regLookEnd(s.regLookBegin())
	for key, e := range s.regParked {
		s.regUnparkFailed(key, e)
	}
	for key, e := range s.regCache {
		s.dropReg(key, e)
	}
}

// jitRegSlot is the value slot i of p names in f's register frame, its
// window at wb: a register, a captured binding in its cell, or a slot past
// the window, where mir puts them -- a scratch slot first, then what is
// past the program's Locals, an object's home, a loop's slot.
func (r *Runtime) jitRegSlot(f *frame, p *ir.Program, wb, i int) *Value {
	scratch := p.Locals - jitRegScratchBase(p)
	switch {
	case i < p.Regs:
		return &r.stack[wb+i]
	case i >= p.UpvalueBase && i < p.UpvalueBase+p.Upvalues:
		return r.upvalSlotPtr(r.captures(f.callee)[i-p.UpvalueBase])
	case i >= p.Locals:
		return &r.stack[wb+p.Regs+scratch+i-p.Locals]
	}
	return &r.stack[wb+p.Regs+i-(p.Locals-scratch)]
}

// jitRegApplyRecords writes the slots ctx's records name into f's register
// frame, each its Word (abi.Record): an exit's own records
// native code applies itself as it leaves, so these are a native call's
// caller's state. kinds are the code's slots' kinds (jitRegEntry's): a
// typed slot's word is written raw, the inlined typed callees' past the
// program's slots among them.
func (r *Runtime) jitRegApplyRecords(f *frame, p *ir.Program, kinds []uint8, wb int, ctx *abi.Context) {
	n := int(ctx.Records)
	if n == 0 {
		return
	}
	r.jit.ssaRecords += uint64(n)
	const flags = abi.RecordScalar | abi.RecordDirect | abi.RecordVirtual | abi.RecordBigI64 | abi.RecordBigU64
	var buf [8]Value
	src := buf[:0]
	if n > len(buf) {
		src = make([]Value, 0, n)
	}
	src = src[:n]
	records := ctx.CallRecords()
	for i := range n {
		switch rec := &records[i]; {
		case rec.Slot&abi.RecordBigI64 != 0:
			src[i] = r.shortBig(int64(rec.Word))
		case rec.Slot&abi.RecordBigU64 != 0:
			src[i] = r.shortBigMag(false, rec.Word)
		default:
			src[i] = Value(rec.Word)
		}
	}
	for i, rec := range records {
		slot := int(rec.Slot &^ flags)
		if slot < len(kinds) && kinds[slot] != abi.SlotValue {
			// Typed code's raw slot, written raw (abi.RawWord).
			src[i] = Value(abi.RawWord(kinds[slot], uint64(src[i])))
		} else if rec.Slot&abi.RecordVirtual != 0 {
			// An object its description names unmade: one Go makes
			// (jitRegMaterialize).
			n := &r.jit.exitNotes
			n.Virtual = append(n.Virtual, unsafe.Pointer(r.jitRegSlot(f, p, wb, slot)))
		} else if isVirtualWord(&src[i]) {
			r.jit.exitNotes.Unnamed++
		}
		*r.jitRegSlot(f, p, wb, slot) = src[i] // store: a register: no record names a captured variable
	}
	ctx.Records = 0
}

// jitRegOwnedDead writes undefined to each register of the frame at wb, of
// e's code, that an operator gives back the BigInt of (e's owned) and that
// is dead where the interpreter goes on, register pc rpc: the interpreter
// reads the register's old value there all the same, to give its BigInt
// back (regBigRelease), and no state names a dead register, so the slot
// holds what it held -- the value the interpreter last wrote, which native
// code may have replaced since, or, in a frame a native call entered with
// its parameters alone, whatever the stack held. Undefined gives nothing
// back, as V8's deoptimizer writes every register of the frame it makes,
// the dead ones as optimized out. A few registers, found at install.
func (r *Runtime) jitRegOwnedDead(e *jitRegEntry, wb, rpc int) {
	if len(e.owned) == 0 || e.p == nil {
		return
	}
	ipc := e.ipc(rpc)
	if ipc < 0 {
		return
	}
	for _, reg := range e.owned {
		if i := wb + int(reg); i < len(r.stack) && !e.p.LiveAt(ipc, int(reg)) {
			r.stack[i] = Undefined
		}
	}
}

// jitRegInlineOwnedDead is jitRegOwnedDead for the frame Go makes of an
// inlined callee's level, of closure cl, its window at wb, that goes on at
// register pc rpc: the state wrote the registers live there, and the
// others hold what the stack held. The code that inlined it says nothing of
// its registers, so its lowering's liveness is asked, and only where a
// register holds a BigInt's tag, which is all the interpreter gives back
// (regBigRelease): a number's or an object's costs a look at each register.
func (r *Runtime) jitRegInlineOwnedDead(cl *closure, wb, rpc int) {
	c := cl.reg
	var p *ir.Program
	ipc := -1
	for i := range min(int(c.numRegs), len(r.stack)-wb) {
		if !r.stack[wb+i].isHeapBig() || !slices.ContainsFunc(c.rc.Code, func(w bytecode.RInstr) bool {
			reg, ok := regOwnedDest(w)
			return ok && reg == i
		}) {
			continue
		}
		if p == nil {
			var err error
			if p, err = r.jitRegLower(cl, c.rc, jitLowerInline); err != nil {
				panic("vm: an inlined callee's code has no lowering: " + err.Error()) // noscript: the compile's own
			}
			ipc = p.At(uint32(rpc))
		}
		if ipc >= 0 && !p.LiveAt(ipc, i) {
			r.stack[wb+i] = Undefined
		}
	}
}

// regOwnedDest is the register an operator w gives back the old BigInt of
// once it has made its result, its destination where marked
// bytecode.RArithOwnA (regBigRelease), and whether it has one.
func regOwnedDest(w bytecode.RInstr) (int, bool) {
	return int(w.A()), w.ArithMarks()&bytecode.RArithOwnA != 0
}

// checkCompactSlots panics, in a build with the tag quickjs_verify, if the
// slots from at on, those past the parameters of a compact frame
// (jitLevelCompact), no longer hold the bits they held, kept, when Go began
// to make ready the instruction at register pc rpc of c, which runs on a
// window of its own (jitRegWhole): native code keeps its own values there.
func (r *Runtime) checkCompactSlots(c *regCode, rpc, at int, kept [][2]uint64) {
	for i, b := range slotBits(r.stack[at : at+len(kept)]) {
		if b != kept[i] {
			panic(fmt.Sprintf("vm: %v at %d wrote slot %d of native code's own", regAt(c.code, rpc).Op(), rpc, at+i))
		}
	}
}

// checkWholeSlots panics, in a build with the tag quickjs_verify, if a
// register of the frame at wb, of e's code c, does not hold the bits it
// held, kept, before Go ran the instruction at register pc rpc on the frame
// for native code (jitRegWhole). A captured one of the run's own frame (own)
// is the binding itself, which the instruction, or what it calls, may
// assign.
func (r *Runtime) checkWholeSlots(c *regCode, e *jitRegEntry, rpc, wb int, own bool, kept [][2]uint64) {
	for i, b := range slotBits(r.stack[wb : wb+len(kept)]) {
		if b != kept[i] && !(own && e.p.IsCaptured(i)) {
			panic(fmt.Sprintf("vm: %v at %d left register %d of its frame written", regAt(c.code, rpc).Op(), rpc, i))
		}
	}
}

// checkCompactCells panics if a cell of one of the VM's frames is open on a
// slot from from up to end, those past the parameters of a compact frame
// (jitLevelCompact): native code keeps its own values there, and an exit
// clears them.
func (r *Runtime) checkCompactCells(from, end unsafe.Pointer) {
	// The frames made: one put off has opened none (jitLazyTop).
	for i := r.jitLazyTop; i < r.frameDepth; i++ {
		for _, u := range r.frameAt(i).openUpvalues {
			if r.upvalIsOpen(u) {
				if p := uintptr(unsafe.Pointer(r.upvalSlotPtr(u))); p >= uintptr(from) && p < uintptr(end) {
					panic("vm: a cell open on a register a compact frame has not")
				}
			}
		}
	}
}

// jitCheckCompact is jit.CompactCheck for the package's tests and the
// verifier's build.
func jitCheckCompact(ctx *abi.Context, from, end unsafe.Pointer) {
	if r := (*Runtime)(ctx.Host); r != nil {
		r.checkCompactCells(from, end)
	}
}

// slotBits is the bits of the slots, which may be raw values of native code.
func slotBits(slots []Value) [][2]uint64 {
	bits := make([][2]uint64, len(slots))
	for i := range slots {
		bits[i] = [2]uint64{uint64(slots[i]), 0}
	}
	return bits
}

// jitRegMaterialize makes, in f's register frame, the objects e's code did
// not make (ssa's escape.go): a register that holds the word of one gets
// the object, made of its home past the window, one for each home, the
// homes cleared after. The slots it makes objects for are those the exit
// or the call state Go applied wrote with such a word as its description
// names it (jitState's virtual), never a slot whose bits merely look like
// one's: a raw double -- a Float64Array's element, which typed code keeps
// raw in its slots -- left where the frame's homes lie had been made an
// object of garbage.
func (r *Runtime) jitRegMaterialize(f *frame, e *jitRegEntry, wb int) {
	r.jitRegMaterializeSpans(f, e, wb, nil)
}

// jitRegMaterializeSpans is jitRegMaterialize, the windows of the callees
// e's code inlined that an exit inside them wrote too -- spans, each its
// first slot and its end in the VM's stack -- whose registers name the
// same objects as the frame's: one made for each home, which every slot
// naming it, the frame's and the callees', is given.
func (r *Runtime) jitRegMaterializeSpans(f *frame, e *jitRegEntry, wb int, spans [][2]int) {
	if k := e.keep; k != nil && len(k.made) != 0 && f != nil {
		r.jitRegMadeIn(f, e, wb, spans)
	}
	notes := &r.jit.exitNotes
	named := notes.Virtual
	if h := r.jitTest.unmadeCheck; h != nil {
		h(r, e, notes)
	}
	defer func() {
		clear(notes.Virtual)
		clear(notes.BigInts)
		notes.Virtual, notes.BigInts, notes.Unnamed = notes.Virtual[:0], notes.BigInts[:0], 0
	}()
	if len(notes.BigInts) == 0 && (e.values == 0 || len(named) == 0) {
		return
	}
	r.EnterNoGC()
	defer r.LeaveNoGC()
	for _, eb := range notes.BigInts {
		var v Value
		if eb.Unsigned {
			v = r.shortBigMag(false, eb.Bits)
		} else if s := int64(eb.Bits); s < 0 {
			v = r.shortBigMag(true, uint64(-s))
		} else {
			v = r.shortBigMag(false, eb.Bits)
		}
		*(*Value)(eb.At) = v // store: a register of the frame (jitRegSlot): what is to be made of it is made below
	}
	if e.values == 0 || len(named) == 0 {
		return
	}
	p := e.p
	end := min(len(r.stack), wb+p.Regs+e.scratch+e.values)
	// in reports whether a slot is in the frame or a span: what the exit
	// wrote.
	in := func(at unsafe.Pointer) bool {
		i, ok := r.jitStackSlot(at)
		if !ok {
			return false
		}
		if i >= wb && i < end {
			return true
		}
		for _, sp := range spans {
			if i >= sp[0] && i < sp[1] {
				return true
			}
		}
		return false
	}
	type made struct {
		home, fields int
		o            Object
	}
	var objs []made
	at := func(slot int) *Value { return r.jitRegSlot(f, p, wb, slot) }
	var get func(w uint64) Object
	// fix makes the object v names, if from, the slot v was read from, is
	// one the exit named.
	fix := func(v *Value, from *Value) {
		if isVirtualWord(v) && slices.Contains(named, unsafe.Pointer(from)) {
			*v = Obj(get(uint64(*v)))
		}
	}
	get = func(w uint64) Object {
		home, fields, _ := abi.IsVirtualWord(w)
		for _, m := range objs {
			if m.home == home {
				return m.o
			}
		}
		sw := uint64(*at(home))
		sh := *(**shape)(unsafe.Pointer(&sw))
		if abi.IsVirtualArray(w) {
			o := r.newArrObj(sh.proto, fields)
			r.objSetShape(o, sh)
			objs = append(objs, made{home, fields, o})
			for k := range fields {
				from := at(home + abi.VirtualFields + k)
				v := *from
				fix(&v, from)
				if v == uninitialized {
					v = Value(tagHole)
				}
				r.storeElem(o, uint32(k), v)
			}
			return o
		}
		o := r.newShapedLiteral(sh, ClassObject, fields)
		objs = append(objs, made{home, fields, o})
		for k := range fields {
			from := at(home + abi.VirtualFields + k)
			v := *from
			fix(&v, from)
			r.objAppendVal(o, v)
		}
		return o
	}
	for _, at := range named {
		if in(at) {
			v := (*Value)(at)
			fix(v, v)
		}
	}
	for _, m := range objs {
		for k := range abi.VirtualFields + m.fields {
			*at(m.home + k) = Undefined
		}
	}
	r.jit.materialized += uint64(len(objs))
}

// jitRegMadeIn makes, in the registers of f's window at wb, its scratch
// slots and frame, and the windows of the callees e's code inlined that an
// exit inside them wrote (spans), the closures e's code did not make (ssa's
// calledClosures): one for each template, on f, as closure_w makes it
// (regClosure) -- its captured registers' cells open on the frame by now
// (jitRegReopenCells) -- and every slot holding the template given it.
func (r *Runtime) jitRegMadeIn(f *frame, e *jitRegEntry, wb int, spans [][2]int) {
	made := e.keep.made
	c := f.cl.reg
	objs := make([]Object, len(made))
	fix := func(v *Value) {
		t := r.templateOf(*v)
		if t == nil {
			return
		}
		// sharecheck: the slot holds the template itself, and the code leaves
		// one closure of each unmade at a time (ssa's calledClosures;
		// TestJITStoredAnswers).
		i := slices.Index(made, t)
		if i < 0 {
			return
		}
		if objs[i] == 0 {
			// The frame's own template of the function: code of a function
			// is the code of each of its closures, and e's names the
			// templates of the closure it was compiled for, each closure's
			// its own (regExtend).
			k := slices.IndexFunc(f.cl.consts, func(x Value) bool { u := r.templateOf(x); return u != nil && u.fn == t.fn })
			if c == nil || k < 0 || k >= len(c.rc.Caps) {
				panic("vm: an unmade closure's template is not its maker's")
			}
			objs[i] = r.regClosure(f, c, bytecode.MakeRBC(bytecode.RClosureW, 0, 0, uint32(k)), wb)
			r.jit.materialized++
		}
		*v = Obj(objs[i])
	}
	// The slots that hold values alone (values): past them, the code's
	// keep cells, spill slots and records are raw words, read as values
	// once a word matched a template's tag and its other a pointer to no
	// closure.
	end := min(len(r.stack), wb+e.p.Regs+e.scratch+e.values)
	for i := wb; i < end; i++ {
		fix(&r.stack[i])
	}
	for _, sp := range spans {
		for i := sp[0]; i < min(sp[1], len(r.stack)); i++ {
			fix(&r.stack[i])
		}
	}
}

// jitRegRun runs f, running c with its window at wb, in e's code from
// register pc rpc, an entry's, until it returns, and goes on in the
// register interpreter where the code leaves for good.
func (r *Runtime) jitRegRun(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) (Value, error) {
	if !c.typed && r.jitInOn() {
		return r.jitRegRunLoop(f, c, e, wb, rpc)
	}
	return r.jitRegRunGo(f, c, e, wb, rpc)
}

// jitRegRunGo is jitRegRun driven by Go's loop (jitRegGoOn): each
// stretch of the run entered by Go, each exit Go's, with no native loop.
func (r *Runtime) jitRegRunGo(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) (Value, error) {
	r.jit.regGives = true
	cl := f.cl
	pc, v, done, err := r.jitRegGoOn(f, c, e, wb, rpc)
	given := f.cl != cl
	if given {
		// The frame given to another function's code (jitRegTailTo): the
		// interpreter goes on in its register code, as after the
		// interpreter's own call in tail position (regRestartRun). The
		// frame says whose: a global the run wrote after each stretch was
		// the last any run wrote, and a run Go made meanwhile -- the call
		// an exit of the given code left for Go (jitRegLeft's regWhole) --
		// had left it nil, so that Acorn's parseIfStatement, given the
		// frame of parseStatement, went on as parseStatement from its pc
		// 2, its sites read by parseIfStatement's numbers ("value is not a
		// function").
		c = f.cl.reg
	}
	if err == nil && !done {
		v, err = r.runRegFor(f, c, pc)
	}
	if given && len(f.openUpvalues) != 0 {
		// The captures of the code the frame was given, open on its
		// registers, closed as the frame ends -- returned, thrown, or
		// given up to a call in tail position Go makes after it -- as
		// regRestartRun closes them: the frame's caller closes them only
		// where the code it entered the frame with captures any (the
		// call handlers' rc.ncap), and a frame given to code that does
		// went on with its cells open on registers the stack's next
		// frames took. Babel's get calls this._getKey(key) in tail
		// position deep in the stack; _getKey's container.map(callback)
		// left the frame for Go, which gave it up to the built-in's call,
		// and the callback, whose cell for container was still open on
		// the frame's register, read the next frame's value there: a
		// function, "cannot read property of undefined".
		r.regCloseUpvalues(f)
	}
	r.jitRegDueBack(f)
	if err != nil {
		return Undefined, err
	}
	return v, nil
}

// jitRegDueBack is Go's return from frame f, whose run of native code it
// drove (jitRegRun, nativeJITExit), to the frames below it: where a check
// is due at once for one of them (jitRegLeaveTo), which its next back edge
// takes (jitRegLoop), the budget is 1 again. f's code polls took whole
// budgets, as they take where nothing is due, so that a long loop of f's
// polls no more often for a frame waiting below it -- a budget of 1 kept
// through its polls had its 200,000 turns poll at each -- and the check
// is not spent by f: given back whole there, a frame whose turn called
// code the bridge entered ran the rest of its loop in the interpreter, of
// 6,000 frames that left such a loop 247 going on natively. The frames
// between, the interpreter's, take it at their back edges, as a callee's
// back edge in the interpreter does (jitRegLoop). The JIT may have been
// released meanwhile (releaseJIT), by a host function the interpreter's
// run of the rest of f called: nothing is due then.
func (r *Runtime) jitRegDueBack(f *frame) {
	if s := r.jit; s != nil && s.regForced && s.regGoOn != nil && s.regGoOn != f && r.frameDepth > s.regGoOnDepth {
		r.setBackEdges(1)
	}
}

// jitRegGoOn runs f, running c with its window at wb, in e's code from
// register pc rpc, an entry's, until it returns -- done, with what it
// returns -- or throws what no handler of the frame's takes, err, or
// leaves the frame to the register interpreter, which goes on with it at
// register pc pc: after a deoptimization, at a register pc the code has no
// entry at, or where the code is not to run. A frame the interpreter runs
// goes on so in its own loop (jitRegLoop); a call's, in runReg.
func (r *Runtime) jitRegGoOn(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) (pc int, v Value, done bool, err error) {
	return r.jitRegGoOnAt(f, c, e, wb, rpc, -1, 0)
}

// jitRegGoOnAt is jitRegGoOn, but where resume is not 0 begun by going on
// in e's code where a native call it made returns to, in context at, the
// frame's level of a native call Go finished the callee of (jitRegUnwind),
// the call's result in the next context's RetValue.
func (r *Runtime) jitRegGoOnAt(f *frame, c *regCode, e *jitRegEntry, wb, rpc, at int, resume uintptr) (pc int, v Value, done bool, err error) {
	run, gives, due := r.jit.regGoOnRun, r.jit.regGives, r.jit.regGoOnDue
	r.jit.regGoOnRun, r.jit.regGives, r.jit.regGoOnDue = 0, false, false
	if resume == 0 && !r.jitRegThisBound(f, wb) {
		return rpc, Undefined, false, nil
	}
	// A resumed frame may hold an exec array in a native register, beyond
	// what its slots say. A fresh call has no live locals from the previous
	// invocation and can keep the arrays owned by the same stack window.
	if rpc != 0 || resume != 0 || run != 0 {
		execReuseForget[struct{}](r, wb, int(c.numRegs))
	}
	// Whether the run began at a loop's header: its stretches after host
	// exits are judged as on-stack replacement's (jitRegStretchWork). A run
	// going on with a frame another run of the code left (jitRegLoop's
	// regGoOnRun) is judged as that run, whose on-stack replacement or not
	// it was begun by. Judged as begun at the loop, a function whose calls
	// each leave at a turn of their loop, gone on with at its header for
	// the turns after, had its code found slow for the loop (loopSlow) at
	// once, the rest of each call the interpreter's.
	loop, fixed := run == 2, run != 0
	if j := r.jit.regPendingJobs[e.key]; resume == 0 && j != nil && j.waiting {
		// A compile of this function waiting for the run that left
		// (jitRegCompileDueNow): installed now, a check, and gone on in
		// below.
		r.jitDrain()
	}
	// polled says the last stretch ended at a poll, or at a call whose
	// function's template had no register code (codePaused) -- or, for a
	// native call either paused (regPaused), the call -- which the run goes
	// on after as the stretch it paused: no new one, nor one begun at the
	// loop it polled at.
	polled := resume == 0 && r.jit.regPaused == f
	// held is the code of the stretch before, which the run holds (its
	// runs) until the next stretch has taken its own hold, or the run
	// ends: code the cache let go of while the frame ran in it stays open
	// for the frame to go on in, never closed, flushed or its arena's room
	// used again between two of its stretches.
	d := &jitDrive{f: f, c: c, e: e, wb: wb, rpc: rpc, at: at, resume: resume, loop: loop, fixed: fixed, polled: polled, gives: gives, due: due}
	for {
		if pc, v, done, err, end := r.jitDriveStep(d); end {
			return pc, v, done, err
		}
	}
}

// jitDrive is the state of a run of a frame in the optimizing tier's code
// (jitRegGoOnAt), from one stretch to the next (jitDriveStep): the frame,
// its register code and the code it runs, its window, the register pc it
// goes on at, a resumption's context and address, how its stretches are
// judged (loop, fixed, polled), the code the stretch before held, and
// whether it may give its frame away.
type jitDrive struct {
	f                          *frame
	c                          *regCode
	e, held                    *jitRegEntry
	wb, rpc, at                int
	resume                     uintptr
	loop, fixed, polled, gives bool
	// entered says Go entered the run (jitRegRunLoop, jitRegLoopNest): its
	// exits are no checks of Go's entry of a call, as the bridge's level's
	// are (nativeJITExit). nest says the run is a frame's at a loop's
	// header in a native loop of its own (jitRegLoopNest), which gives back
	// the register pc its code leaves the frame at rather than going on
	// with the frame in place.
	entered, nest bool
	// due says the frame goes on at rpc after a call of Go that left only
	// for a compile due (jitGoPending's due).
	due bool
}

// jitDriveStep runs one stretch of d's frame and handles how it left
// (jitRegStretch, jitRegLeft). It reports end where the run is over, with
// what jitRegGoOnAt returns; else d holds where it goes on.
func (r *Runtime) jitDriveStep(d *jitDrive) (pc int, v Value, done bool, err error, end bool) {
	ipc, pc, v, done, err, end, enter := r.jitDriveStepBegin(d)
	if !enter {
		return pc, v, done, err, end
	}
	ctx, ret, ok, nc, ne := r.jitRegStretch(d.f, d.c, d.e, d.wb, ipc, d.at, d.resume, d.loop, d.gives)
	return r.jitDriveRest(d, ctx, ret, ok, nc, ne)
}

// jitDriveStepBegin is jitDriveStep before its stretch: the code the frame
// goes on in chosen -- newer code that replaced d's, code compiled again
// for what it learned, code for the loop it is in -- and where it cannot go
// on natively, the run's end, end set with what jitRegGoOnAt returns.
// enter says the stretch is to be run, from instruction ipc of d's code;
// neither says d holds where it goes on and the step is to be begun again.
func (r *Runtime) jitDriveStepBegin(d *jitDrive) (ipc, pc int, v Value, done bool, err error, end, enter bool) {
	ipc = 0
	if d.resume == 0 && r.jitArgumentsAliased(d.e, d.f) {
		return r.jitDriveArgumentsMade(d)
	}
	// gone: Go goes on inside a loop d's code peeled, after a call of Go
	// that left only for a compile due (jitGoPending's due). An entry
	// there, learned, would leave the loop unpeeled in every compile after
	// (ssa.Func's Peeled): none is learned, and the frame goes on in the
	// interpreter to the loop's back edge, whose check enters the loop's
	// code at its header -- the rest of a turn for each such compile.
	gone := d.due && d.e.peeledAround(d.c, d.rpc)
	d.due = false
	if d.resume == 0 && d.f.cl.reg == d.c {
		if ne := r.jitRegReplacedBy(d.f, d.c, d.e); ne != nil {
			// Replaced meanwhile (jitRegReplacedBy): the frame goes on
			// in its code, valid, where that has an entry; at a loop's
			// header, in the new code's code for the loop, compiled now
			// if it is not there, as it enters newer code by on-stack
			// replacement there. Code that cannot go on here -- no
			// entry, no room on the stack -- the frame leaves for the
			// new code, as before.
			if d.rpc > 0 && regLoopAround(d.c, d.rpc) == d.rpc {
				if o := r.jitRegLoopCode(d.f, d.c, ne, d.rpc, ne); o != nil && o != d.e {
					d.e = o
				} else if !r.jitRegEntersAt(d.e, d.wb, d.rpc) {
					d.e = ne
				}
			} else if !r.jitRegEntersAt(d.e, d.wb, d.rpc) {
				d.e = ne
			}
		} else if d.e.life != nil && d.e.life.reopt && r.jitRegLearnedDue(d.f.cl, d.e) {
			// Due to be compiled again for what it learned: compiled
			// now, at the exit, and gone on in that code -- code for
			// on-stack replacement for its loop again, and top-level
			// code at the loop around where the frame goes on
			// (jitRegFrameAt).
			h := regLoopAround(d.c, d.rpc)
			r.jitFrameFn, r.jitFramePC = d.f.cl.fn, h
			at := d.rpc
			if gone {
				at = -1
			}
			r.runsSome(d.f)
			ne := r.jitRegReoptimize(d.f.cl, d.c, d.e, at)
			r.jitFrameFn = nil
			if ne != nil {
				d.e = ne
				if ipc := ne.ipc(d.rpc); h > 0 && (ipc < 0 || ne.code == nil || !ne.code.HasEntry(ipc)) {
					// In a loop the function's code has no entry in:
					// on in the code for the loop, compiled now, which
					// has an entry where the frame goes on, learned
					// as resumed (jitRegReoptimize), rather than in
					// the interpreter to the loop's header.
					if o := r.jitRegLoopCode(d.f, d.c, ne, h, ne); o != nil {
						d.e = o
					}
				}
			}
		}
	}
	if d.resume == 0 {
		ipc = d.e.ipc(d.rpc)
		if d.e.invalid || d.e.code == nil || ipc < 0 || !d.e.code.HasEntry(ipc) || !r.stackRoom(d.wb+d.e.p.Regs+d.e.scratch+d.e.pastWindow()) {
			if fe := r.jit.regFunction(d.e); fe != nil && !fe.invalid && fe.code != nil && d.f.cl.reg == d.c && d.rpc > 0 && regLoopAround(d.c, d.rpc) == d.rpc {
				// A loop's header, which the code left at -- a poll
				// that counted its work, a call Go finished there --
				// and has no entry at: on in the code for the loop,
				// compiled now for the frame its code left in it
				// (jitRegLoopCode), not in the interpreter to its next
				// back edge.
				if o := r.jitRegLoopCode(d.f, d.c, fe, d.rpc, fe); o != nil && o != d.e {
					d.e = o
					return 0, 0, Undefined, false, nil, false, false
				}
			}
			var wait bool
			if !gone {
				var o *jitRegEntry
				o, wait = r.jitRegLoopResume(d.f, d.c, d.e, d.wb, d.rpc)
				if o != nil {
					// The code for the loop the frame is in, which has
					// the entry: gone on in from here.
					d.e = o
					return 0, 0, Undefined, false, nil, false, false
				}
				if !wait && (r.jitTest.noResumeCompile == nil || !r.jitTest.noResumeCompile()) {
					if ne := r.jitRegResumeSeen(d.f, d.c, d.e, d.rpc); ne != nil {
						// Compiled again with the entry, gone on in from
						// here.
						d.e = ne
						return 0, 0, Undefined, false, nil, false, false
					}
				}
			}
			if r.jit.reporting {
				r.jit.regEndWhy = jitRegNoEntryWhy(d.f, d.c, d.e, d.wb, ipc)
				switch {
				case gone:
					r.jit.regEndWhy = "left for a compile, in a peeled loop"
				case wait:
					r.jit.regEndWhy = "loop's code entered at its header"
				}
			}
			pc := r.jitRegLeaveTo(d.f, d.c, d.e, d.rpc, d.loop)
			r.jit.regUnhold(d.held)
			return 0, pc, Undefined, false, nil, true, false
		}
	}
	if !d.fixed && !d.polled && d.resume == 0 && ipc < len(d.e.p.Origin) && d.e.isLoop(int(d.e.p.Origin[ipc])) {
		d.loop = true
	}
	if d.resume == 0 && ipc != 0 {
		r.jitRegClearDead(d.c, d.e, d.wb, ipc)
	}
	if d.resume == 0 && d.e.handsOn != 0 && r.jitArgumentsMade(d.e, d.wb, ipc) {
		return r.jitDriveArgumentsMade(d)
	}
	return ipc, 0, Undefined, false, nil, false, true
}

// jitDriveArgumentsMade ends d's run where its frame's arguments object
// keeps it from its code (jitArgumentsAliased, jitArgumentsMade), as
// jitDriveStepBegin ends one: the interpreter goes on with it.
func (r *Runtime) jitDriveArgumentsMade(d *jitDrive) (ipc, pc int, v Value, done bool, err error, end, enter bool) {
	if r.jit.reporting {
		r.jit.regEndWhy = "arguments object made"
	}
	pc = r.jitRegLeaveTo(d.f, d.c, d.e, d.rpc, d.loop)
	r.jit.regUnhold(d.held)
	return 0, pc, Undefined, false, nil, true, false
}

// jitDriveRest is jitDriveStep past its stretch, which left with ctx
// (jitRegStretch's answers): how the code left handled, and where the run
// goes on.
func (r *Runtime) jitDriveRest(d *jitDrive, ctx *abi.Context, ret Value, ok bool, nc *regCode, ne *jitRegEntry) (pc int, v Value, done bool, err error, end bool) {
	d.at, d.resume, d.due = -1, 0, false
	entered := d.e
	if ne != d.e && ne != nil {
		// The frame given to another function's code meanwhile
		// (jitRegTailTo), the stretch's hold on it.
		d.c, d.e = nc, ne
	}
	if !ok {
		pc := r.jitRegLeaveTo(d.f, d.c, d.e, d.rpc, d.loop)
		r.jit.regUnhold(d.held)
		return pc, Undefined, false, nil, true
	}
	r.jit.regUnhold(d.held)
	d.held = nil
	if d.polled {
		// The stretch went on with one a poll paused: the entry of the
		// code it began in (jitRegStretchBegin), not of the code its
		// frame was given to since.
		entered.life.ssaStats.resumed++
	}
	due := r.jit.regPending.set && r.jit.regPending.due
	next, pc, v, done, err, native := r.jitRegLeft(d.f, d.c, d.e, d.wb, ctx, ret)
	paused := r.jit.jitTakePaused()
	if s := r.jit; s.regPaused == d.f && ctx.ExitKind != abi.ExitPoll && ctx.ExitKind != abi.ExitReturn && !paused && !jitRegTailLeave(d.e, ctx) {
		// A native call a poll paused (jitRegFinishLevel), left now.
		s.regPaused = nil
		r.jitRegUnwound(d.e)
	}
	d.polled = ctx.ExitKind == abi.ExitPoll || paused
	// The run's hold on e (jitRegStretch): let go of where the frame
	// leaves native code -- code the cache let go of while it was in
	// it closed now if no other run is -- and kept for its next
	// stretch otherwise (held).
	if !native {
		d.e.runs--
		r.jit.regClose(d.e)
		if !done && err == nil {
			pc = r.jitRegLeaveTo(d.f, d.c, d.e, pc, d.loop)
		}
		return pc, v, done, err, true
	}
	d.held = d.e
	if ctx.ExitKind == abi.ExitHost && d.e.life != nil && (d.loop && d.e.life.loopSlow || !d.loop && d.e.life.entrySlow) {
		// Code that leaves at its turns, judged not to pay for its
		// exits -- a run begun at a loop's header, the loop's
		// (loopSlow), or at the code's start, its entries' (entrySlow),
		// which Go no longer enters: the interpreter goes on with it
		// after the instruction Go ran, as it would have from the
		// start, and enters the code again at a loop's header
		// (jitRegLoop) where the loop's own runs pay. array_fill_down's
		// stores to a sparse array, which native code leaves to Go, had
		// left and gone on natively at each turn: 6,144 of a call begun
		// at the start once its code was judged slow.
		if r.jit.reporting {
			if d.loop {
				r.jit.regEndWhy = "slow loop"
			} else {
				r.jit.regEndWhy = "slow code"
			}
		}
		pc := r.jitRegLeaveTo(d.f, d.c, d.e, next, d.loop)
		r.jit.regUnhold(d.held)
		return pc, Undefined, false, nil, true
	}
	// Gone on after the call of Go whose answer the exit took
	// (jitRegLeft): its pending answer no longer set.
	d.rpc, d.due = next, due && !r.jit.regPending.set
	return 0, Undefined, false, nil, false
}

// regUnhold lets go of a run's hold on e, its code's of the stretch before
// (jitRegGoOnAt's held): e closed now where the cache let go of it and
// nothing else is in it. Nothing for nil.
func (s *jitState) regUnhold(e *jitRegEntry) {
	if e != nil {
		e.runs--
		s.regClose(e)
	}
}

// jitRegEntersAt reports whether e's code can be entered at register pc
// rpc on a window at wb: valid, with an entry there, and room on the
// stack for its frame.
func (r *Runtime) jitRegEntersAt(e *jitRegEntry, wb, rpc int) bool {
	if e.invalid || e.code == nil {
		return false
	}
	ipc := e.ipc(rpc)
	return ipc >= 0 && e.code.HasEntry(ipc) && r.stackRoom(wb+e.p.Regs+e.scratch+e.frameEnd())
}

// jitRegThisBound reports whether native code may run f, its window at wb:
// not an arrow's frame that shares a derived constructor's this binding
// (funcExtra's lexThisRef) not bound yet, which the interpreter runs. One
// bound has its register 1 made the value bound, which its maker's lexThis,
// taken before super() bound it, may not be: the arrows its code makes from
// their pools capture this from there (ssa.ClosureSite's LexThisReg), and
// the binding, once bound, is fixed.
func (r *Runtime) jitRegThisBound(f *frame, wb int) bool {
	if f.thisRef == nil || f.cl.fn.Kind != bytecode.KindArrow {
		return true
	}
	if !f.thisRef.init {
		return false
	}
	r.stack[wb+1] = f.thisRef.value
	return true
}

// jitArgumentsAliased reports whether a mapped arguments object of f's has
// been given away (letArgumentsOut): the interpreter alone runs such a frame
// from there on. A function that forwards its arguments, or reads them by
// index, has code (compile's argumentsOwn) though an apply that is not the
// built-in, or a getter on Object.prototype, is given the object, and may
// keep it: a write through it is to the parameter it aliases, in the frame,
// and native code holds the parameters as values. Every way into the code
// from Go but the return to a native call it made asks (jitDriveStepBegin);
// such a call was made with the object not given away, its code entered so,
// and code gives none away itself. e, the frame's code, says whether its
// function can: another's frames are asked nothing more.
func (r *Runtime) jitArgumentsAliased(e *jitRegEntry, f *frame) bool {
	return e.mapsArgs && r.argumentsAreOut(f)
}

// jitArgumentsMade reports whether the frame whose window is at wb has had
// an object made of its arguments, given to an apply that is not the
// built-in, and may hand them on again from ipc of e's program on. e's code
// hands on the arguments as they were passed (ssa.CallSite's Forward); the
// object may have been changed since, and the interpreter, which hands on
// what it holds (regApplyArgs), runs the frame for as long as it may. Code
// makes no such object itself: a frame entered without one has none until
// it leaves. e's handsOn is not 0.
func (r *Runtime) jitArgumentsMade(e *jitRegEntry, wb, ipc int) bool {
	return r.stack[wb+int(e.handsOn)-1].IsObject() && (e.p.Live == nil || e.p.Live.Has(ipc, int(e.handsOn)-1))
}

// jitRegLeaveTo leaves f, whose run of e's code left it, to the interpreter
// at register pc rpc, and returns rpc. Valid code the frame goes on in at
// the next back edge of the interpreter's, whose check is made due at once
// (jitRegLoop): an iteration that left, as V8's code deoptimizes, leaves
// the rest of that iteration to the interpreter, not the rest of the
// invocation. Before, the interpreter ran it all, native code entered again
// only at a sample a full back-edge budget later. Code invalidated, a guard
// of which failed, leaves the interpreter the rest of the invocation, as a
// deoptimized invocation is run. osr says whether the run was begun at a
// loop's header: the frame goes on in a run judged as it was (regGoOnOSR),
// so that one begun at the function's start is no loop's that its code is
// found slow for (loopSlow), but slow only where its entries do not pay
// (entrySlow).
func (r *Runtime) jitRegLeaveTo(f *frame, c *regCode, e *jitRegEntry, rpc int, osr bool) int {
	s := r.jit
	s.interpreted++
	if cc := f.cl.closureCode; cc != nil && cc.jitBLMap != 0 {
		s.inBaseline++
	}
	if s.reporting {
		s.noteRegEnded(c, rpc)
	}
	if life := e.life; life != nil {
		life.goOns++
		life.ssaStats.ended++
	}
	if cc := f.cl.closureCode; !e.invalid && cc != nil && cc.jitReg != nil && cc.jitReg.code != nil && !cc.jitReg.invalid &&
		(len(cc.jitReg.loops) != 0 || len(cc.jitReg.unentered) != 0) && !jitRunSlow(cc.jitReg.life, osr) && !regEndsFrame(f.cl.reg, rpc) &&
		!r.jitArgumentsAliased(cc.jitReg, f) && (cc.jitReg.handsOn == 0 || !r.jitArgumentsMade(cc.jitReg, f.base-int(c.locals), cc.jitReg.ipc(rpc))) {
		// Code with a loop to go on at -- an entry it has, or none
		// (unentered), whose frames go on in the code kept for them
		// (jitRegLoopCode). One with no loop, the frame's
		// invocation ends in the interpreter, and the check made due at
		// once would be its caller's loop's, for nothing -- each of AWFY
		// Richards' runTask's 13 million exits had paid one. Asked of loops
		// alone, a loop whose object stayed unmade had every call that left
		// it finish in the interpreter: carried_exit_500 ran at the
		// interpreter's speed.
		s.regGoOn, s.regGoOnFrom, s.regForced, s.regGoOnOSR, s.regGoOnDepth = f, e, true, osr, r.frameDepth
		r.setBackEdges(1)
	} else if !osr {
		// The rest of the invocation the interpreter's, until a loop's
		// check enters code for the frame (jitRegLoop): a run judged as
		// this one, begun at the start. A deoptimization at a call no run
		// had made had the frame's loop found slow for its calls of Go in
		// the run on-stack replacement began, which a run begun at the
		// start does not judge.
		s.regLeftStart, s.regLeftDepth = f, r.frameDepth
	} else if s.regLeftStart == f {
		s.regLeftStart = nil
	}
	return rpc
}

// regEndsFrame reports whether register pc rpc of c is an instruction at
// which its frame's run in the interpreter ends or suspends -- a return, a
// yield, an await -- so that no back edge of the frame's comes after it in
// that run: a check made due at once for the frame (jitRegLeaveTo) would be
// the next frame's, its caller's or the generator's consumer's, whose
// budget it spends for no sample (jitRegLoop). A generator's code leaving
// at each yield had made every back edge of its for...of loop's such a
// check, the loop's function never sampled, never compiled.
func regEndsFrame(c *regCode, rpc int) bool {
	if c == nil || rpc < 0 || rpc >= len(c.rc.Code) {
		return false
	}
	switch regAt(c.code, rpc).Op() {
	case bytecode.RRet, bytecode.RRetUndef, bytecode.RYield, bytecode.RYieldStar, bytecode.RAwait:
		return true
	}
	return false
}

// jitRegLeft is what Go makes of the way e's code, run on f's window at wb,
// left in ctx, ret what a return returned: native code goes on at register
// pc next, native; or the frame is done, with v; or it threw err, which no
// handler of the frame's takes; or the interpreter goes on with it at
// register pc pc. Every way Go goes on with a frame native code left --
// a stretch's end, a level finished (jitRegFinishLevel) after an unwind,
// a lazy exit, a failed join or a call Go finished, a poll's unwound level
// (jitUnwindFinish) -- comes here once the state is written, which makes
// the frame whole for the interpreter (jitRegOwnedDead), and the copy of
// the level's header its exit kept goes (jitHeaderGone).
func (r *Runtime) jitRegLeft(f *frame, c *regCode, e *jitRegEntry, wb int, ctx *abi.Context, ret Value) (next, pc int, v Value, done bool, err error, native bool) {
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkExit)
	}
	if ctx.ExitKind == abi.ExitReturn {
		ctx.GoLast = 0
		if jitLevelOf(ctx).Code()&abi.CodeKept != 0 || (ctx.In != 0 && ctx.Ins().Kept.Valid != 0) {
			jitHeaderGone(ctx)
		}
		return 0, 0, ret, true, nil, false
	}
	next, pc, v, done, err, native = r.jitRegLeftOn(f, c, e, wb, ctx, ret)
	ctx.GoLast = 0
	// The header its exit kept, read here up to the frame's being whole
	// for the interpreter, gone with the stretch: Go's next entry of the
	// code makes the header anew. Not deferred: a panic's way out finds the
	// contexts of the runs it ends as they are, which the tests move aside
	// (jitMoveRuns), and a fault there hid the panic.
	jitHeaderGone(ctx)
	return next, pc, v, done, err, native
}

// jitRegLeftOn is jitRegLeft where e's code left at an exit.
func (r *Runtime) jitRegLeftOn(f *frame, c *regCode, e *jitRegEntry, wb int, ctx *abi.Context, ret Value) (next, pc int, v Value, done bool, err error, native bool) {
	if verifyWindows {
		r.jitCellsOnRegisters(e, wb, ctx)
	}
	s := r.jit
	exitPC := int(ctx.ExitPC)
	r.jitStackNear()
	if (verifyWindows || r.jitTest.poisonDead) && ctx.ExitKind != abi.ExitReturn && e.p != nil && e.p.Kinds == nil {
		r.jitPoisonDead(e.p, c, wb, e.ipc(exitPC))
	}
	// The frame as the interpreter may read it from here, its state
	// written (jitRegOwnedDead).
	r.jitRegOwnedDead(e, wb, exitPC)
	if r.jitTest.poisonKeeps {
		r.jitPoisonKeeps(ctx, e, wb)
	}
	if n := r.jitTest.leftNote; n != nil {
		n(r, e, wb, exitPC)
	}
	if r.jitHeaderWord(ctx, abi.LevelLoop) != 0 && exitPC < len(c.rc.Code) && regAt(c.code, exitPC).Op() == bytecode.RCallMW {
		// Inside a loop of a built-in's call: Go goes on with it.
		s.regEndWhy = "built-in's loop left"
		return r.jitRegLoopLeft(f, c, e, wb, ctx)
	}
	switch ctx.ExitKind {
	case abi.ExitReturn:
		return 0, 0, ret, true, nil, false
	case abi.ExitDeopt:
		// A guard failed before its instruction committed anything: the
		// frame holds the state at its start, which the interpreter runs
		// the rest of the invocation from, and the code is invalidated,
		// compiled again from what the interpreter learns once it has
		// spent a fresh budget (jitRegInvalidate).
		s.guards++
		e.life.ssaStats.guards++
		r.jitRegMaterialize(f, e, wb)
		if int64(ctx.ExitSite) >= 0 && r.jitCodeWantingAt(e, c, wb, exitPC) {
			// The check of the functions a call's code inlined, which took
			// the callee but for its template's register code: the
			// interpreter makes the call, which gives it, and the code
			// stands.
			s.regEndWhy = "callee's template without register code"
			return 0, exitPC, Undefined, false, nil, false
		}
		why := "guard"
		if r.jitTierHook() != nil {
			// What its cache held before the failure taught it the shape.
			at := jitSiteFed
			if slices.Contains(e.unfedGuards, int32(exitPC)) {
				at = jitSiteUnfed
			}
			why = r.jitTierDeoptWhy(f, c, wb, exitPC, int64(ctx.ExitSite), at)
		}
		if int64(ctx.ExitSite) >= 0 && r.jitRegUnfedCallAt(c, e, exitPC) {
			// A call the code was compiled with no feedback of
			// (ssa.CallSite's Unfed): the interpreter makes it and learns
			// its target.
			r.jitRegUnfedSeen(f, c, e, wb, exitPC)
		} else if int64(ctx.ExitSite) < 0 {
			// An entry's speculation, at a loop's header or the start: the
			// entry's (EntryGeneric).
			r.jitRegSiteDeopted(f, c, e, wb, exitPC, jitSiteEntry)
			r.jitRegEntrySeen(f, exitPC)
		} else if r.jitRegSiteDeopted(f, c, e, wb, exitPC, jitSiteGuard); r.jitRegPolyMissed(f, c, e, wb, exitPC) {
			// A call of functions inlined behind checks, which met another:
			// learned as the call's target, not built generic.
		} else if !r.jitRegBigIntSeen(f, e, wb, int(int64(ctx.ExitSite))) {
			// An operator of BigInts it learned is not generic: the code
			// compiled again makes it of them (jitBigIntNote).
			r.jitRegDeoptSeen(f, c, e, wb, exitPC)
		}
		r.jitRegInvalidate(f.cl, e, why, jitTierSite{nil, exitPC, exitPC})
		s.regEndWhy = "guard failed"
		return 0, exitPC, Undefined, false, nil, false
	case abi.ExitHost:
		// Go runs the register instruction whole, then native code goes
		// on at the next entry.
		s.hosts++
		e.life.ssaStats.hosts++
		r.jitRegMaterialize(f, e, wb)
		// The frame is whole, and what Go runs from here may have native
		// code run in this context, the next free one: the header goes
		// first, which would answer for that code's level, its cells those
		// of another function (traceJITKeptHeader), and the exit's words
		// are read before.
		jitHeaderGone(ctx)
		site := int(int64(ctx.ExitSite))
		f.pc = uint32(exitPC) + 1
		var ran bool
		if p := s.regPending; p.set && p.pc == exitPC && p.ctx == int(jitLevelOf(ctx).Index()) { // gcroot: jitCompareRest pins the operands it goes on with
			// A call Go made from native code, which left after it
			// (jitRegGoCall), or a native call whose callee Go finished
			// (jitRegUnwind): what it answered goes to the frame, as the
			// call's register instruction would have it.
			s.regPending = jitGoPending{}
			if p.rest {
				p = r.jitCompareRest(c, exitPC, p)
			}
			p.v, p.err = r.jitPendingAnswer(f, c, wb, exitPC, p)
			if p.whole {
				next, ran, err = r.regFinishWhole(wb, p)
			} else {
				next, ran, err = r.regFinishCall(f, c, wb, exitPC, p.v, p.err)
			}
		} else {
			s.noteRegHost(c, exitPC)
			r.jitRegViaLinkAt(c, wb, exitPC)
			if r.jitLatticeWiden(f.cl, c, wb, exitPC) {
				// An operator whose operands met what the code was not
				// compiled for -- nothing, at a site left to Go for it
				// (ssa.OperandFeedback) -- learned in its lattice before
				// Go makes it: compiled again for it, no deoptimization.
				r.jitRegReopt(f.cl, e)
			}
			if r.jitRegStringAddSeen(r.jitRegLearnedFor(f, e), c, wb, exitPC) {
				// An addition that met a string, Go's from the next
				// lowering on.
				r.jitRegReopt(f.cl, e)
			}
			if l := r.jitRegLearnedFor(f, e); r.jitRegObjectArithSeen(l, c, wb, exitPC) || r.jitRegCompareSeen(l, c, wb, exitPC) {
				// An operator that met an object, run whole by Go from the
				// next lowering on.
				r.jitRegReopt(f.cl, e)
			}
			seen := r.jitRegHostSeen(f, c, wb, exitPC)
			seen.elem = seen.elem || r.jitRegOddKeySeen(f, c, e, wb, exitPC)
			wanting := r.jitCodeWantingAt(e, c, wb, exitPC)
			r.jitRegPrivateSeen(f, c, e, wb, exitPC)
			unlearned := r.jitTest.callUnlearned != nil && r.jitTest.callUnlearned()
			if !unlearned {
				r.jitRegCallMissed(f, c, e, wb, exitPC)
			}
			if r.jitRegBigIntExit(f, e, wb, site) {
				// A generic operator that met BigInts, which the code
				// compiled again calls Go for (ssa.GoArith).
				r.jitRegReopt(f.cl, e)
			}
			var callee Value
			w := regAt(c.code, exitPC)
			if w.Op() == bytecode.RNewW && wb+int(w.A()) < len(r.stack) {
				callee = r.stack[wb+int(w.A())]
			} else if w.Op() == bytecode.RApplyArgs && wb+int(w.B())+2 < len(r.stack) {
				// The function it forwards to, before its register is
				// written.
				callee = r.stack[wb+int(w.B())]
			} else if w.Op() == bytecode.RCallSpread && w.C() == 0 && wb+int(w.A())+2 < len(r.stack) {
				// Its array one native code handed on: Go makes the call of
				// any other (mir's spreadArgs, before the function's checks).
				callee = r.stack[wb+int(w.A())]
			}
			// A method call's operands, which may be a loop's built-in's
			// (jitRegForEachSeen), read before Go runs it.
			var mcallee, mrecv, mcb Value
			if w.Op() == bytecode.RCallMW && w.X() >= 1 && wb+int(w.A())+2 < len(r.stack) {
				mcallee, mrecv, mcb = r.stack[wb+int(w.A())], r.stack[wb+int(w.A())+1], r.stack[wb+int(w.A())+2]
			}
			var tailCallee, tailRecv Value
			if regWholeTail(w) && wb+int(w.A()) < len(r.stack) {
				tailCallee = r.stack[wb+int(w.A())]
				if w.Op() == bytecode.RCallMWT && wb+int(w.A())+1 < len(r.stack) {
					tailRecv = r.stack[wb+int(w.A())+1]
				}
			}
			origCL := f.cl
			called := r.jitRegCallee(c, wb, exitPC)
			if !unlearned && r.jitRegLeafMissed(f, c, r.jitRegLearnedFor(f, e), wb, exitPC) {
				// A leaf's call that met another built-in, asked before Go's
				// run replaces the site's cache: Go's from the next lowering
				// on.
				r.jitRegReopt(f.cl, e)
			}
			arrow, repeats := r.jitRegArrowSeen(f, c, e, exitPC, called, unlearned)
			// The method a for...of's start or a cursor's close calls, found
			// before Go runs it.
			var protocol Value
			switch w.Op() {
			case bytecode.RForOfStart:
				protocol = r.jitIterMethod(r.stack[wb+int(w.B())])
			case bytecode.RIterClose:
				protocol = r.jitIterReturn(r.stack[wb+int(w.B())])
			}
			next, ran, err = r.regWhole(f, c, wb, exitPC)
			s.codePaused = wanting
			if w.Op() == bytecode.RForOfStart && ran && !e.invalid && protocol.IsObject() && !unlearned {
				// A start whose method is none of those the code calls:
				// called by its code from the next compile on where it is
				// another closure of one it learned.
				r.jitRegCallSeen(f, c, e, exitPC, protocol)
			}
			if w.Op() == bytecode.RIterClose && ran && !e.invalid {
				// A close native code left for Go to make: made by a call of
				// Go from the next compile on (ssa's whole), or natively, the
				// iterator's return method the script's (iterClose).
				if protocol.IsObject() && !unlearned {
					r.jitRegCallSeen(f, c, e, exitPC, protocol)
				}
				if l := r.jitRegLearnedFor(f, e); !jitHintHas(l.failed, int32(exitPC), &l.hintSteps) {
					jitHintInsert(&l.failed, int32(exitPC), &l.hintSteps)
					r.jitRegReopt(f.cl, e)
				}
			}
			if err != nil && mcallee.IsObject() && !e.invalid {
				// A loop's built-in's call whose callback threw: learned
				// all the same -- a loop whose callback throws at every
				// call was never made.
				r.jitRegForEachSeen(f, e, exitPC, mcallee, mrecv, mcb, int(w.X()))
			}
			if (err == errTailCall || err == errRegRestart) && ran && !unlearned {
				r.jitRegTailExitSeen(origCL, c, e, exitPC, tailCallee, tailRecv, called)
			}
			if seen.write && err == nil && ran {
				r.jitRegWriteSeen(f, c, e, exitPC, seen)
			}
			if seen.elem {
				// An element's kind learned: compiled again for it, no
				// deoptimization.
				r.jitRegReopt(f.cl, e)
			}
			if err == nil && ran && !unlearned {
				// A call native code did not make, which it may once
				// compiled again -- a loop's built-in's too, whose checks
				// failed: a callback made anew at each call of its maker,
				// called by its code from here, as at a call of Go; and a
				// super()'s parent.
				if called != 0 {
					callee = Obj(called)
				}
				repeats = repeats || !arrow && r.jitRegCallRepeats(f, c, e, exitPC, callee)
				if !arrow && !r.jitRegCallSeen(f, c, e, exitPC, callee) && called != 0 && !e.invalid && r.jitRegGenericSeen(r.jitRegLearnedFor(f, e), exitPC, called) {
					r.jitRegReopt(f.cl, e)
				}
				if repeats {
					// What it learned there, it learned at an earlier exit:
					// invalidated, as V8's code deoptimizes at a call of a
					// target it was not compiled for, the interpreter
					// running the function until it is compiled again with
					// it, rather than leaving at each such call -- a call
					// of eight functions, four learned one at a time, had
					// left at every other turn until its loop was judged
					// slow for it.
					r.jitRegSiteDeopted(f, c, e, wb, exitPC, jitSiteCall)
					r.jitRegInvalidate(f.cl, e, "call", jitTierSite{nil, exitPC, exitPC})
				}
				r.jitRegSuperSeen(f, c, e, exitPC)
				if !e.invalid && r.jitRegLiteralSeen(f, e, site) {
					// A literal's field defined by Go along a transition the
					// code was compiled before: planned once compiled again.
					r.jitRegReopt(f.cl, e)
				}
				if mcallee.IsObject() {
					r.jitRegViaSeen(f, e, exitPC, mcallee, mrecv, int(w.X()))
					r.jitRegForEachSeen(f, e, exitPC, mcallee, mrecv, mcb, int(w.X()))
				}
			}
			if l := e.life; l.polyReopt {
				// The site met what the code was not compiled for and its
				// cache cannot hold: compiled again for it once that is
				// due, its code valid meanwhile.
				l.polyReopt = false
				r.jitRegReopt(f.cl, e)
			}
		}
		if !ran {
			if sig := r.jitRegSuspend(f, c, wb, exitPC); sig != nil {
				// A yield, a yield* or an await: the frame suspended here.
				return 0, 0, Undefined, false, sig, false
			}
			s.regEndWhy = "host exit Go does not run whole"
			return 0, exitPC, Undefined, false, nil, false
		}
		if err != nil {
			return 0, 0, Undefined, false, err, false
		}
		if r.stopped != nil {
			return 0, 0, Undefined, false, r.stopped, false
		}
		return next, 0, Undefined, false, nil, true
	case abi.ExitPoll:
		// The interpreter's back-edge check, at a loop's header, the
		// stretch's work counted (jitRegStretchWork). Code due to be
		// compiled again for what it learned is, and the loop goes on in
		// that code (jitRegGoOnAt); before, it went on in the interpreter
		// until a sample a budget later.
		s.budgets++
		e.life.ssaStats.polls++
		r.fillEdges(s.backEdgeBudget())
		if err := r.checkInterruptPoll(); err != nil {
			return 0, 0, Undefined, false, err, false
		}
		// The objects and the closures the code did not make, which the
		// frame names by their homes and templates: made before anything
		// else reads the frame -- the interpreter, where the code has no
		// entry at the header, escape analysis having dropped it for them
		// (ssa.Func's Unentered), or where a stress deoptimization
		// finishes the invocation there; or code compiled for a frame
		// waiting there -- as at any other exit. Left unmade, the
		// interpreter read a home's word as the object, a null, and a
		// closure only called inlined was its template, "not a function".
		r.jitRegMaterialize(f, e, wb)
		r.safepointGC()
		if exitPC == 0 && !e.startLoop {
			// The poll at the code's start (ssa.OpPoll), which the run
			// going on there passes again: counted once. Under a stress
			// budget of one back edge, a function entered at its start had
			// polled and left there for ever. After the collection, as a
			// heap that collects at each safepoint asks for its next while
			// it makes one, which brings the budget down to one again
			// (collectSoon): counted before, the run polled and left there
			// again and again, nothing run between. Not where a loop begins
			// at the first instruction: the code goes on past its poll. No
			// credit: the clock counts it once too.
			r.backEdges++
		}
		if r.jitStressDeopt(s) {
			s.regEndWhy = "stress"
			return 0, exitPC, Undefined, false, nil, false
		}
		return exitPC, 0, Undefined, false, nil, true
	}
	// No other way out of register code's native code yet: what it left,
	// the interpreter goes on with from its start.
	r.jitRegMaterialize(f, e, wb)
	s.regEndWhy = fmt.Sprintf("exit kind %d", ctx.ExitKind)
	return 0, exitPC, Undefined, false, nil, false
}

// jitRegNoEntryWhy is why a run of e's code, which f running c with its
// window at wb was to go on in at the program's instruction ipc, did not:
// the reason the -jitreport counts runs ended in the interpreter by
// (noteRegEnded).
func jitRegNoEntryWhy(f *frame, c *regCode, e *jitRegEntry, wb, ipc int) string {
	switch {
	case e.invalid:
		return "invalid code"
	case e.code == nil:
		return "code closed"
	case ipc < 0:
		return "no lowering"
	case !e.code.HasEntry(ipc):
		return "no entry"
	}
	return "no stack"
}

// jitRegStretch runs e's code once, from its entry at instruction ipc, on
// f's window at wb, in the next context -- or, resume not 0, going on where
// a native call it made returns to (jitRegGoOnAt), in context at -- and
// returns that context with the exit's kind, register pc and the frame
// written -- an exit that left its frame to Go (abi.ExitTable) applied here
// -- and, for a return, the value returned, read before what the run kept
// is let go. A native call whose callee left native code Go finishes
// (jitRegUnwind), and the code goes on after it where it can, as V8's lazy
// deoptimization leaves the caller's frame alone; where it cannot -- code
// a guard of which failed meanwhile, a throw -- the call's state is
// written to the frame, its exit a host exit at the call, which Go
// finishes with the callee's answer (regPending). ok is false where it did
// not run: no context, or the code closed. Where ok, the run still holds e
// (its runs), which its caller lets go of once it has made of the exit what
// it needs (jitRegGoOnAt): an exit's frame names what e's code did not make
// -- the closures of its feedback's made, the objects whose homes its frame
// slots are -- which jitRegLeft makes from e. Let go of here, code the
// cache had dropped during the run was closed before it, its feedback gone,
// and a callback it had not made was handed to the call Go ran as its
// template: TypedArray.prototype.map threw that it was no function.
//
// gives says the frame may be given to another function's code by a call
// in tail position (jitRegTailTo), and nc and ne are the register code and
// the code it runs as the stretch ends: c and e, or the last function's it
// was given to, which the stretch holds instead.
func (r *Runtime) jitRegStretch(f *frame, c *regCode, e *jitRegEntry, wb, ipc, at int, resume uintptr, loop, gives bool) (ctx *abi.Context, ret Value, ok bool, nc *regCode, ne *jitRegEntry) {
	st, began := r.jitRegStretchBegin(f, c, e, wb, ipc, at, resume, loop, gives)
	if !began {
		return nil, Undefined, false, c, e
	}
	var err error
	if resume != 0 {
		r.jit.jitWaitOver(st.idx)
		err = e.code.Resume(resume, r.jitResumeIn(st.ctx, r.jit.ssaCtxs[r.jit.calleeCtxOf(st.idx)]))
	} else {
		err = e.code.Run(ipc, st.ctx)
	}
	return r.jitRegStretchEnd(&st, err)
}

// jitRegStretchBegin is jitRegStretch's work before it enters the code:
// the context the stretch runs in, its run and its hold of e, the stack's
// top raised past the code's frame, the run calls of Go are of -- what
// jitRegStretchEnd ends, given the stretch it returns. It reports false,
// with nothing begun, where there is no context for it.
func (r *Runtime) jitRegStretchBegin(f *frame, c *regCode, e *jitRegEntry, wb, ipc, at int, resume uintptr, loop, gives bool) (jitStretch, bool) {
	s := r.jit
	idx := s.ctxTop
	if at >= 0 {
		idx = at
	}
	if s.viewRunsUp != 0 && idx < len(s.ssaCtxs) {
		// Views a run in the context left past its end, which no level's
		// are now (jitLevelViews).
		r.jitViewsGone(s.ssaCtxs[idx])
	}
	if h := r.jitTest.walkCheck; h != nil {
		if d := r.frameDepth; idx >= d && !r.jitTest.topMoved {
			// More contexts in use below it than frames (jitUnwindContexts):
			// what the package's tests' runtimes ask at each run's start,
			// but those whose test moves ctxTop itself.
			panic(fmt.Sprintf("vm: a run begins in context %d, %d frames deep", idx, d))
		}
		h(r, jitWalkEnter)
	}
	if verifyWindows && resume != 0 {
		r.jitResumeDepth(idx, e)
	}
	// The context, and one past it, made where two chunks make them
	// (jitRunContexts). A level Go goes on with has its context (at): the one
	// past it is made, by however many chunks.
	fits := true
	if idx+1 >= s.runCtxs {
		if at >= 0 {
			r.jitContextsFor(idx + 1)
		} else {
			fits = r.jitRunContexts(idx)
		}
	}
	if !fits || !r.jitRegLevelsFit(idx, e) {
		if resume != 0 {
			// The code is half run: the interpreter, which the frame is
			// given to where a run does not begin, would run what it did
			// again. Its start had the room this asks for (jitContextsMost).
			panic("vm: no room to go on with a native level its code began with room for")
		}
		s.regEndWhy = "no context"
		s.noContext++
		return jitStretch{}, false
	}
	if r.jitTest.moveRuns {
		r.jitMoveRuns(idx)
	}
	top := s.ctxTop
	s.ctxTop = idx + 1
	e.runs++
	ctx := s.ssaCtxs[idx]
	s.ssaCtx = ctx
	ctx.ReturnTo = 0
	jitLevelOf(ctx).SetLive(0)
	ctx.TailReturn = 0
	// No inlined frames a stretch before left described and Go did not
	// read, an error having ended it (abi.Context's ExitInlines).
	ctx.ExitInlines = 0
	cleared := false
	if resume == 0 {
		// What calls that have returned left past the registers, before the
		// header is laid there and the stack's top rises past it: else the
		// objects it names lived as long as this frame does. Zero names none,
		// and is what most of the header's words begin as.
		from, at := max(r.stackTop, wb+e.p.Regs), wb+e.p.Regs+e.scratch
		if end := min(at+e.frameEnd(), len(r.stack)); from < end {
			clear(r.stack[from:end])
			cleared = from <= at
		}
	}
	si := r.jitRegContextFor(ctx, idx, f, c, e, wb, resume, cleared)
	// The run's own level's words, which Go's views of its native calls'
	// levels give back to its context (jitTopViews).
	r.jitViewOwnAt(idx, wb, si)
	p := e.p
	// No frame in goRuns (jitGoRun) for Go's calls from the code to read:
	// they leave what needs one to an exit.
	if idx >= len(s.goRuns) {
		s.goRuns = append(s.goRuns, make([]jitGoRun, idx+1-len(s.goRuns))...)
	}
	s.goRuns[idx] = jitGoRun{}
	// The register frame its calls of Go make theirs on (jitRegGoCall).
	if idx >= len(s.regRuns) {
		s.regRuns = append(s.regRuns, make([]jitRegRun, idx+1-len(s.regRuns))...)
	}
	// A run begun at a loop's header, by on-stack replacement, whose calls
	// of Go are judged as they come (jitRegRunGoProfit) -- or going on
	// after a host exit of one: loop, as jitRegGoOnAt judges it.
	osr := loop
	// Written field by field: a composite literal is built on the stack
	// and copied, its pointers through the barrier's bulk move, at every
	// entry. Only its pointers are cleared when the stretch ends, which is
	// what tells a run at idx from none (f).
	run, at := &s.regRuns[idx], r.edgeClock()
	run.f, run.c, run.e = f, c, e
	run.wb, run.win, run.osr, run.edges, run.rpc, run.stretch = wb, uintptr(unsafe.Pointer(&r.stack[wb])), osr, at, -1, at
	run.leave, run.gives, run.given, run.awaited = false, gives && resume == 0, false, 0
	run.judges = osr || e.life.loopRetried
	run.own, run.root, run.ipc = 0, 0, ipc
	s.regPending = jitGoPending{}
	s.entries++
	s.ssaEntries++
	// Each stretch, an entry or one after an exit or a poll
	// (jitRegStretchWork).
	e.life.ssaStats.entries++
	// What the stretch's end puts back covers the frame's registers: Go
	// runs the frame from there. Where a native callee's frame ended
	// (jitLevelEnded) the top is the callee's window, which a frame a
	// native call entered with its parameters alone (jitLevelCompact) had
	// put past them, inside the registers the frame has now.
	saved, raised := max(r.stackTop, min(wb+p.Regs, len(r.stack))), -1
	if end := si + e.frameEnd(); si >= 0 && end != r.stackTop && end <= len(r.stack) {
		// While the code runs the stack's top is its frame's end -- past
		// its scratch slots, homes and loops' slots, its header and its
		// native calls' records -- as a native call's entry leaves it
		// (jitLevelTop): not past it, where a frame a native call entered
		// with its parameters alone, resumed here, has the registers of
		// its frame of Go's.
		r.stackTop, r.stackHigh, raised = end, max(r.stackHigh, end), end
	}
	edges := r.edgeClock()
	// The run calls of Go from its native callees' code are of
	// (jitRegRootOf), until it leaves.
	before, inNC, bridged := r.jitRunBegin(idx, edges), s.inNC, s.bridged
	// No native loop's native context for the level's calls by the
	// handlers (jitIn) until the loop that enters the stretch names its
	// own (nativeLevelGoOn): Go's loop runs it else. No level the bridge
	// entered above the run's: those below it are the runs' before it.
	s.inNC, s.bridged = 0, 0
	return jitStretch{f: f, c: c, e: e, ctx: ctx, idx: idx, top: top, wb: wb, ipc: ipc, edges: edges, saved: saved, raised: raised, before: before, bridged: bridged, inNC: inNC, osr: osr}, true
}

// jitStretch is a stretch of native code a level runs, from its entry to
// where it leaves (jitRegStretch), as its end needs it (jitRegStretchEnd):
// its frame, register code, code and context, the context's index and
// the one before it, its window, its entry, the budget it began with, the
// stack's top as it found it and as it raised it, the run calls of Go
// were of before, and whether it was begun at a loop's header.
type jitStretch struct {
	f                                       *frame
	c                                       *regCode
	e                                       *jitRegEntry
	ctx                                     *abi.Context
	idx, top, wb, ipc, edges, saved, raised int
	before                                  jitRunMark
	// bridged is the count of the levels the bridge entered that Go has
	// not taken over (jitState's bridged) before the stretch, which counts
	// its own from none, and its end puts back.
	bridged int
	// inNC is the native context the levels' calls by the handlers were
	// made on before the stretch (jitState's inNC), which its end puts
	// back.
	inNC uintptr
	// drive is the run's drive of a level the native loop enters this
	// stretch of (nativeLevelGoOn), which its exit goes on with
	// (nativeJITExit): the level's, given back as its run ends.
	drive *jitDrive
	// nc is the native context whose loop runs the stretch's frame as a
	// frame of its own (jitBridgeTake, nativeLevelGoOn), nil for a run
	// Go's loop runs: where the frame's state is, which a give of the frame
	// to another function's code makes the callee's (nativeGiven).
	nc *nativeCtx
	// osr says the stretch was begun at a loop's header; inLoop that the
	// native loop runs it (nativeJITExit), whose frames the native calls'
	// levels Go unwinds at its end are (jitUnwindBegin).
	osr, inLoop bool
}

// jitRegStretchEnd is jitRegStretch's end, its code having left with err:
// the native calls Go finishes and goes on after, then what the stretch
// leaves -- the exit's records applied, its work judged, its result -- and
// what it held let go of.
func (r *Runtime) jitRegStretchEnd(st *jitStretch, err error) (ctx *abi.Context, ret Value, ok bool, nc *regCode, ne *jitRegEntry) {
	s := r.jit
	f, c, e, ctx := st.f, st.c, st.e, st.ctx
	idx, top, wb, ipc, edges := st.idx, st.top, st.wb, st.ipc, st.edges
	saved, raised, osr := st.saved, st.raised, st.osr
	// No loop's native context for the levels' calls by the handlers while
	// Go finishes the stretch: the code it goes on in natively here
	// (Resume) is Go's entry, not the loop's. Put back as it ends.
	s.inNC = 0
	p := e.p
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	var left *jitInLeft // gcroot: its operator is made, and what is left of it runs nothing
	if len(s.inLeft) != 0 {
		// It may have left at the refusal of a call a broken dependency
		// sent there, which has been answered (jitInLeave).
		left = r.jitInAnswered()
	}
	for err == nil {
		if run := &s.regRuns[idx]; run.given {
			// Given to another function's code meanwhile (jitRegTailTo):
			// the stretch is that code's from the call on.
			c, e, p, ipc, edges = run.c, run.e, run.e.p, run.ipc, run.stretch
		}
		// The levels of the native calls past the run's, Go's views of them
		// (jitLevelViews), whose top left native code. Fast-path a root-level
		// exit with no views standing.
		if s.viewRunsUp == 0 && s.jitBridgedCtx(ctx) == nil && uint(wb) < uint(len(r.stack)) &&
			uintptr(jitLevelOf(ctx).Locals()) == uintptr(unsafe.Pointer(&r.stack[wb])) {
			if left != nil {
				s.regPending = left.pending(r, idx, c)
			}
			break
		}
		top := r.jitLevelViews(idx)
		if left != nil {
			lc := c
			if cl := r.jitCtxClosure(s.ssaCtxs[top]); cl != nil {
				lc = cl.reg
			}
			s.regPending, left = left.pending(r, top, lc), nil
		}
		if top == idx {
			break
		}
		cj := s.calleeCtxOf(idx)
		// A native call's callee left native code: Go finishes it, and
		// every native call between, then the code goes on where the
		// call returns to, its state as it left it, the call's result in
		// the callee's context (RetValue), which the code stores to the
		// call's keep cell, a plain store (mir's resumeCall). Not into
		// code that is invalid now, or closed: what Go ran may have run
		// the function again and found its code wanting.
		back, base := r.jitViewCallee(idx)
		rpc, _ := jit.CallPC(ctx)
		f.pc = uint32(rpc) + 1
		if st.inLoop {
			// A stretch a native loop runs: the native calls' levels Go
			// makes frames of that loop, which goes on with the innermost
			// (jitUnwindBegin), and the stretch goes on with what the
			// outermost answers once it ends (jitUnwindRoot) -- or the top
			// alone, past the run's callee, its caller going on natively
			// once it ends (jitUnwindTopBegin).
			if k := r.jitViewsTop(idx); k <= cj || !r.jitUnwindTopBegin(s.unwindNC, st, idx, k, cj, back, base, int(rpc), c, e) {
				r.jitUnwindBegin(s.unwindNC, st, idx, cj, back, base, int(rpc), c, e)
			}
			s.unwindBegun = true
			return ctx, Undefined, true, c, e
		}
		var v Value
		var uerr error
		var gen, handled bool
		if k := r.jitViewsTop(idx); k > cj {
			// Its top past the run's own callee: the top's frame alone,
			// and its caller on natively (jitRegTopExit).
			var resumed bool
			var rerr error
			if handled, resumed, rerr, v, uerr, gen = r.jitRegTopExit(idx, k); resumed {
				err = rerr
				if r.gcYield.on && r.gcMarking() {
					r.gcYieldNow()
				}
				continue
			}
		}
		if !handled {
			v, uerr, gen = r.jitRegUnwind(idx)
		}
		// Every level's view made, by the unwinding (jitRegChain).
		callee := s.ssaCtxs[cj]
		if uerr == nil && r.stopped == nil && back != 0 && !e.invalid && e.code != nil && e.code.Contains(back) {
			jitLevelOf(callee).SetBase(base)
			jitLevelOf(callee).SetLive(0)
			callee.ReturnTo = 0
			*(*Value)(unsafe.Pointer(&callee.RetValue)) = v
			r.jitResumed()
			s.regPending = jitGoPending{}
			jitHeaderBack(ctx, e.code.Frame())
			r.stackTop = r.jitLevelTop(ctx, e)
			s.jitWaitOver(idx)
			err = e.code.Resume(back, r.jitResumeIn(ctx, callee))
			if r.gcYield.on && r.gcMarking() {
				r.gcYieldNow()
			}
			continue
		}
		// The call's state written to the frame below, the call's exit a
		// host exit at it, which Go finishes with what the callee answered
		// (jitRegLeft).
		jit.ExpandCall(ctx)
		s.jitWaitOver(idx)
		s.regPending = jitGoPending{set: true, pc: int(rpc), ctx: idx, v: v, err: uerr, step: !gen}
		break
	}
	if err == nil && (ctx.ExitKind == abi.ExitLazy || ctx.ExitKind == abi.ExitJoinLeft) {
		// A native call that returned into the code once a dependency of
		// its broke (jitLazyFrames), or whose deep path's check failed: a
		// host exit at the call, which the callee answered (jitLazyLeft).
		// The call's state is found by where its return went (jitTopCall),
		// as a view's is: the context's CallState is the last any level
		// of the run wrote, its callee's own native call's where the callee
		// made one. Read so, the frame was written from the callee's
		// state, and Go went on in the run's function at the callee's pc:
		// a call in tail position made with its inlined frame left out,
		// which always returns to the lazy exit (ssa's LazyReturn), went
		// on past the end of the function's code.
		st := jitTopCall(ctx, e)
		if st == 0 {
			panic("vm: a return to a lazy exit at no call of the code")
		}
		ctx.CallState = st
		r.jitLazyLeft(idx, ctx)
	}
	if run := &s.regRuns[idx]; run.given {
		c, e, p, ipc, edges = run.c, run.e, run.e.p, run.ipc, run.stretch
	}
	for _, g := range s.regGiveHeld {
		// The code of each function the frame was given away from, which
		// the stretch held until it ended (jitRegTailTo).
		g.runs--
		s.regClose(g)
	}
	clear(s.regGiveHeld)
	s.regGiveHeld = s.regGiveHeld[:0]
	r.jitRunSet(st.before)
	if st.before.at > 0 && jitRunAwaitsPoll[struct{}](r) {
		// The run below, which goes on next, is to come to a poll of its
		// own: the polls made in this one, entered by Go, give it none.
		r.edgeStamp = 0
	}
	s.inNC, s.bridged = st.inNC, st.bridged
	if r.stackTop == raised {
		r.stackTopBack(saved)
	}
	if p.This {
		// A super() native code made bound the context's This, which no
		// exit writes: the frame's binding is it.
		r.jitBindThis(f, ctx)
	}
	if len(s.builders) != 0 {
		r.jitFreezeBuilders()
	}
	if s.goRuns[idx].pinned {
		r.jitGoUnpin(idx)
		if len(s.regRetired) != 0 {
			s.jitRegCloseRetired()
		}
	}
	if err == nil && ctx.ExitKind == abi.ExitTable {
		s.ssaRecords += uint64(s.exitScratch.Apply(ctx, &s.exitNotes))
	}
	if err == nil {
		// The code whose entry began the stretch, where the frame was
		// given to e's since (jitRegTailTo).
		by := e
		if run := &s.regRuns[idx]; run.given && run.by != nil {
			by = run.by
		}
		r.jitRegStretchWork(by, e, ctx, ipc, edges, osr)
		r.jitRegApplyRecords(f, p, e.kinds, wb, ctx)
		if ctx.ExitKind == abi.ExitReturn {
			ret = Value(ctx.Ret)
			ctx.Ret = 0
		}
	}
	if err == nil && ctx.ExitKind != abi.ExitReturn {
		// Written whole, for Go to run.
		r.jitRegExpanded(ctx, e, wb)
	}
	if err == nil && ctx.ExitKind != abi.ExitReturn && r.jitHeaderRef(ctx, abi.LevelCells) != nil {
		// Its cells, as the frame has them, for whatever runs it now: once
		// the exit has written the frame, whose operands a frame a native
		// call entered keeps where the window's registers past its
		// parameters are (jitLevelCompact). A frame that returned is run
		// no more, its header past the stack's top.
		r.jitRegReopenCells(f, e, wb, ctx, true)
	}
	if err == nil && ctx.ExitKind == abi.ExitHost {
		// An exit inside a callee the code inlined at the call it left at:
		// Go finishes the callee, and the call goes on with what it
		// answered, as a native callee's (regPending).
		rpc := int(ctx.ExitPC)
		f.pc = uint32(rpc) + 1
		if v, uerr, ok := r.jitRegInlined(idx, f, e, rpc, wb); ok {
			s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: uerr}
		}
	}
	// What the run kept, and what its native calls' callees ran with in the
	// contexts past it -- closure, records, result -- each a frame gone once
	// it returned, up to the first context no call ran in. The keep cells
	// are the frames' slots, stale past the stack's top as any frame's are.
	ctx.This, ctx.Instance = abi.Slot{}, abi.Slot{}
	ctx.FrameThis = nil
	ctx.LongRecords = nil
	// The views of its native callees' levels gone with the run
	// (jitLevelViews): no scan finds them past it.
	if s.viewRunsUp != 0 {
		r.jitViewsGone(ctx)
	}
	for i := idx + 1; i < len(s.ssaCtxs); i++ {
		c := s.ssaCtxs[i]
		if jitLevelOf(c).Code() == 0 {
			// No call ran in it since the last clearing: the header
			// words a level keeps are its frame's, stale past the stack's
			// top as any frame's slots are.
			break
		}
		c.LongRecords = nil
		jitLevelOf(c).SetCode(0)
		c.ExitInlines = 0
		c.Ret = 0
		c.This, c.RetValue, c.Instance = abi.Slot{}, abi.Slot{}, abi.Slot{}
	}
	s.goRuns[idx] = jitGoRun{}
	// Indexed again: a run past it may have grown the slice.
	ended := &s.regRuns[idx]
	ended.f, ended.c, ended.e, ended.by, ended.win = nil, nil, nil, nil, 0
	s.ctxTop = top
	if len(s.movedRuns) != 0 {
		r.jitMoveBack(idx)
	}
	if top == 0 && s.calleeFrame.cl != nil {
		// No native code runs now, nor a call of Go it made: the stand-in
		// frame such a call of a callee's was made on (jitRegFrameRun),
		// its closure and receiver a frame gone too. Every use gives it
		// its closure first, so one with none is clear already.
		s.calleeFrame = frame{}
	}
	if top == 0 && len(s.regRetired) != 0 {
		// No native code runs now: what the cache let go of while it did
		// is closed, if nothing else uses it (regClose).
		s.jitRegCloseRetired()
	}
	if closed := e.code == nil; closed || err != nil {
		// Code the cache let go of while this run was in it, closed now if
		// no other is.
		e.runs--
		s.regClose(e)
		if s.reporting {
			s.regEndWhy = "code closed"
			if err != nil {
				s.regEndWhy = r.errText(err)
			}
		}
		return nil, Undefined, false, c, e
	}
	return ctx, ret, true, c, e
}

// irLoopMean is the mean length of the loops of c's register code, in the
// program's instructions -- from each backward jump's target to it, as
// lowered -- at least one: every loop's, in the units jitSSAMinWork counts
// work in, which a stretch's back edges are counted by (jitRegStretchWork,
// jitRegCalleeProfit). Before, it was the mean of the loops the code has
// entries at alone, in register instructions.
func (e *jitRegEntry) irLoopMean(c *regCode) int {
	bl := c.rc.BackLive
	total, loops := 0, 0
	for i := 0; i+1 < len(bl); i += 2 {
		q := int(bl[i])
		t := q + 1 + int(regJumpOff(regAt(c.code, q)))
		if t < 0 || t > q || q >= len(e.at) {
			continue
		}
		end := len(e.p.Code)
		if q+1 < len(e.at) && e.at[q+1] >= 0 {
			end = int(e.at[q+1])
		}
		if from := int(e.at[t]); from >= 0 && end > from {
			total += e.workAt(end) - e.workAt(from)
			loops++
		}
	}
	if loops == 0 {
		return 1
	}
	return max(total/loops, 1)
}

// isLoop reports whether register pc rpc is the header of a loop e's code
// has an entry at.
func (e *jitRegEntry) isLoop(rpc int) bool {
	_, ok := slices.BinarySearch(e.loops, uint32(rpc))
	return ok
}

// jitRegStretchWork counts the work of a stretch of e's code, begun at
// instruction ipc with the clock of back edges (Runtime's edgeClock) at
// edges, and left as ctx says: the back edges run from its start to its
// end, each its loops' mean length, and the instructions from its start to
// where it left. The back edges are the code's own and those of all that
// ran beneath it, in whatever tier and called whichever way: a stretch
// holds the stretches begun in it, each of which holds its own part too,
// so that an edge counts once to each level it ran beneath.
// The code spends it toward its next compile (jitRegSpent): a loop that
// leaves at the same exit each turn, for what it learned there, had spent
// nothing between its function's calls, and was compiled again only at the
// next one.
//
// The stretch judges the code (jitRegJudge): each stretch -- an entry, a
// call of Go -- costs what an exit and an entry would (jitSSAMinWork);
// every jitSSAProbe of them, code whose work does not make up for them Go
// no longer enters (entrySlow), at its start nor at its loops' headers,
// its native callers calling it still, until it is retried
// (jitRegRetrySlow); and stretches begun by on-stack replacement are
// judged apart (loopSlow), Go no longer entering the code at its loops.
//
// A stretch Go began at an entry of other code, by, which gave e's code
// the frame by a call in tail position (jitRegTailTo), judges by too, by
// the work it did in e's code (gaveWork) beside by's own: the one crossing
// by's entry cost bought it all, and only declining by's entry declines
// it -- e's judgment does not, its code given the frame whether Go enters
// it or not. Judged by the instructions before the call alone, a body of a
// few that ends in such a call was judged slow at the first stretch that
// ended in its own code, if one did: prepack's isReservedWord, 10
// instructions to its call of the reserved words' test, at its one host
// exit in 362 entries. e's judgment is as before: the work in its code,
// its own stretches and calls of Go.
func (r *Runtime) jitRegStretchWork(by, e *jitRegEntry, ctx *abi.Context, ipc, edges int, osr bool) {
	life := e.life
	if life.typed {
		return
	}
	st := &life.ssaStats
	work := r.jitRegStretchDid(e, ctx, ipc, edges)
	st.work += work
	gave := by != e && !by.life.typed
	if gave {
		by.life.gaveWork += work
	}
	if ctx.ExitKind == abi.ExitPoll {
		// The interrupt budget's poll, which the code goes on after at
		// once: its work is the stretch's that goes on, and it judges
		// nothing. How often a poll comes is the runtime's budget, the
		// interpreter's checks as much as the code's: counted as stretches,
		// a budget of three back edges (QJS_JIT_STRESS's budget=3) had
		// made forEach's code a stretch of three turns, judged slow, never
		// entered again.
		if osr {
			st.osrWork += work
		}
		return
	}
	if osr {
		st.osrStretches++
		st.osrWork += work
		if st.osrStretches%jitSSAProbe == 0 && st.osrWork < st.osrStretches*jitSSAMinWork {
			r.jit.jitNoteSlow(life, 0)
			life.entrySlow, life.loopSlow = true, true
			r.jit.jitBridgeWordOf(life)
		}
	}
	r.jitRegJudge(life)
	if gave {
		r.jitRegJudge(by.life)
	}
}

// jitRegJudge judges l's code by its stretches (jitRegStretchWork), every
// jitSSAProbe of them: code whose work (judgedWork) does not make up for
// what they cost Go no longer enters (entrySlow).
func (r *Runtime) jitRegJudge(l *jitEntry) {
	st := &l.ssaStats
	stretches := l.judgedStretches()
	if stretches-st.judged < jitSSAProbe {
		return
	}
	st.judged = stretches
	if l.judgedWork()-st.workBase < (stretches-st.stretchBase)*jitSSAMinWork {
		r.jit.jitNoteSlow(l, 0)
		l.entrySlow = true
		r.jit.jitBridgeWordOf(l)
	}
}

// goCall counts a call of Go the code made in a run whose own is own
// (jitRegRun's): a native callee's, own -1, among nestedGoCalls too.
func (st *jitSSAStats) goCall(own int) {
	st.goCalls++
	if own == -1 {
		st.nestedGoCalls++
	}
}

// stretches is how many stretches the code's profit is judged by
// (jitRegStretchWork): its entries and the calls of Go made in the
// stretches they began, but for the entries that went on after a poll
// (resumed), each the stretch the poll paused, and the calls whose throw
// native code took at the frame's handler (caught), whose cost is the
// throw's, which the interpreter pays alike. The calls of Go the code made
// as a native callee (nestedGoCalls) are not among them: the work done
// before them is not the stretches' (work) but calleeWork, by which
// jitRegCalleeProfit judges them. Counted here against the entries' work
// alone, they had judged a function run mostly as a native callee slow at
// whichever of Go's few entries of it came after jitSSAProbe of them:
// Typescript's IfStatement and VarDecl emit after their second.
func (st *jitSSAStats) stretches() uint64 {
	return st.entries - st.resumed + st.goCalls - st.nestedGoCalls - (st.caught - st.nestedCaught)
}

// judgedStretches are the stretches l's code is judged by
// (jitRegStretchWork): its stretches. A level the handlers' bridge entered
// that Go took over (jitBridgeTake, takes) adds no entry: the bridge's
// entry costs no round trip through Go, and its link counted the call;
// what such a level makes Go do -- the call of Go or the exit it was taken
// over at, and every one after -- is a stretch as any is.
func (l *jitEntry) judgedStretches() uint64 {
	return l.ssaStats.stretches()
}

// jitRegRunWork is the work run's stretch has done natively so far, as
// its end will count it (jitRegStretchWork): the back edges it has taken,
// each its code's loops' mean length.
func (r *Runtime) jitRegRunWork(run *jitRegRun) int64 {
	if back := run.stretch - r.edgeClock(); back > 0 && run.e != nil {
		return int64(back) * int64(run.e.loopMean)
	}
	return 0
}

// jitRegRunGoProfit judges a call of Go e's code makes at register pc rpc
// in run, a run begun at a loop's header, or anywhere while code found slow
// for its loops and tried again is not judged yet (loopRetried): each costs
// native code what an exit and an entry would (jitSSAMinWork), against the
// work done natively since the call before -- the back edges taken, at the
// loops' mean length, or the distance from it -- and every jitSSAProbe such
// calls, code whose calls do not pay Go no longer enters (entrySlow,
// loopSlow), unless it calls functions natively (jitRegLoopCallsNatively),
// whose work the back edges count only in part. It reports whether the code
// is judged so, for the run to leave once the call is made (jitRegRun's
// leave).
func (r *Runtime) jitRegRunGoProfit(e *jitRegEntry, run *jitRegRun, rpc int) bool {
	life := e.life
	if life.typed {
		return false
	}
	st := &life.ssaStats
	r.jitRegRunDid(e, run, rpc)
	st.runGoCalls++
	if st.runGoCalls%jitSSAProbe == 0 {
		life.loopRetried = false
		if st.runWork < st.runGoCalls*jitSSAMinWork && !e.jitRegLoopCallsNatively(rpc) {
			life.entrySlow, life.loopSlow = true, true
			r.jit.jitBridgeWordOf(life)
		}
	}
	return life.loopSlow
}

// jitRegSuperseded reports whether e, code the cache has let go of, went
// for code another compile of its function made, which a run still in e
// goes on in from its next poll. The run's calls of Go are not judged
// (jitRegRunGoProfit): the verdict is the function's, and what the old code
// leaves to Go the new one may do natively. Judged, the turns between the
// install of code compiled in the background and that poll had the loop
// slow, until it was retried, for what its code no longer did.
func (r *Runtime) jitRegSuperseded(e *jitRegEntry) bool {
	now := r.jit.regCache[e.key]
	return now != nil && now != e && now.code != nil && !now.invalid
}

// jitRegRunDid counts in runWork what run, a run of e's code whose calls of
// Go are judged (jitRegRun's judges), did since it began or its own code
// last went on from a call of Go, at a call of Go it makes at register pc
// rpc: every such call, judged (jitRegRunGoProfit) or not, so that what an
// unjudged call ran is not counted as the run's at the next.
func (r *Runtime) jitRegRunDid(e *jitRegEntry, run *jitRegRun, rpc int) {
	st, edges := &e.life.ssaStats, r.edgeClock()
	if back := run.edges - edges; back > 0 {
		st.runWork += uint64(back) * uint64(e.loopMean)
	} else if run.rpc >= 0 && rpc > run.rpc {
		st.runWork += uint64(e.workAt(e.ipc(rpc)) - e.workAt(e.ipc(run.rpc)))
	}
	run.edges, run.rpc = edges, rpc
}

// jitRegRunOn notes that the native code of the run in context idx goes on
// after Go ran for it: what its next call of Go is judged against starts
// here, since what Go ran the interpreter would run alike. The run is the
// one calls of Go are of (jitState's regRunAt). judges says the run's calls
// of Go are judged (jitRegRun's judges) and its own code goes on, from a
// call of Go at register pc rpc, rather than a native callee's.
func (r *Runtime) jitRegRunOn(idx int, judges bool, rpc int) {
	if verifyWindows && idx+1 != r.jit.regRunAt {
		panic("vm: native code goes on in a run other than the one calls of Go are of")
	}
	r.jitRunOn()
	if judges {
		run := &r.jit.regRuns[idx]
		run.edges, run.rpc = r.edgeOn, rpc
	}
}

// jitRunMark is the run calls of Go from native callees' code are of, one
// past its context (jitState's regRunAt), 0 for none, and the clock of back
// edges when native code of its last went on (Runtime's edgeOn): as its
// stretch began, or from a call of Go of any of its levels, or where a
// native callee Go finished had returned to, or at the entry of the
// function its frame was given to. A call of Go of a native callee's counts
// its work from that clock (jitRegCalleeProfit). The two are one state: a
// stretch sets both as it begins (jitRunBegin) and puts both back as it
// ends (jitRunSet), whatever ended it. A panic that unwinds a stretch puts
// neither back, as nothing else of the runtime's, which runs no more script
// (Unwound). Nothing else writes regRunAt, and edgeOn but jitRunOn
// (TestJITRunMarkWrites).
type jitRunMark struct{ at, on int }

// jitRunBegin has calls of Go be of the run in context idx, whose native
// code goes on at on of the clock, and returns what jitRunSet puts back as
// its stretch ends.
func (r *Runtime) jitRunBegin(idx, on int) (before jitRunMark) {
	before = jitRunMark{at: r.jit.regRunAt, on: r.edgeOn}
	r.jitRunSet(jitRunMark{at: idx + 1, on: on})
	return before
}

// jitRunSet has calls of Go be of m's run, its native code gone on at m's
// clock.
func (r *Runtime) jitRunSet(m jitRunMark) { r.jit.regRunAt, r.edgeOn = m.at, m.on }

// jitRunOn notes that native code of the run calls of Go are of goes on now.
func (r *Runtime) jitRunOn() { r.edgeOn = r.edgeClock() }

// jitRegLoopCallsNatively excludes setup calls before the loop. Leaving a
// frame also gives up its native work after the loop, so later calls count.
func (e *jitRegEntry) jitRegLoopCallsNatively(rpc int) bool {
	if e.callsNative || len(e.life.nativeCalls) == 0 {
		return e.callsNative
	}
	for i := 0; i+1 < len(e.rc.BackLive); i += 2 {
		end := int(e.rc.BackLive[i])
		start := end + 1 + int(regJumpOff(e.rc.Code[end]))
		if start <= rpc && rpc <= end {
			for i := range e.life.nativeCalls {
				if start <= int(e.life.nativeCalls[i].pc) {
					return true
				}
			}
		}
	}
	return false
}

// jitRegCodeCallsNatively reports whether e's code calls functions
// natively: callees it learned it calls (nativeCalls), or native calls it
// was compiled with (callsNative).
func (e *jitRegEntry) jitRegCodeCallsNatively() bool {
	return e.callsNative || len(e.life.nativeCalls) != 0
}

// jitRegGoMark is the last call of Go a native callee's register code made
// (jitState's regGoMark): its code, by the number of its compile, the
// stretch it was made in (jitState's entries then) and its register pc,
// which the next one's distance is counted from. The entry itself would be
// held until the next such call, and with it what its feedback names, a
// realm the host has dropped among them.
type jitRegGoMark struct {
	serial  uint64
	stretch uint64
	// room keeps the fields after the mark in jitState where they are, whose
	// offsets the generated routines hold; named, since a blank field would
	// give the type an equality function of its own.
	room int
	rpc  int
}

// jitRegCalleeProfit accounts for a call of Go e's code makes at register
// pc rpc as a native callee, and every jitSSAProbe such calls decides
// whether its native code pays: each costs what an exit and an entry would
// (jitSSAMinWork), against the work done since the run's native code last
// went on from Go (Runtime's edgeOn) -- the back edges since, at e's loops'
// mean length, and the distance from the last call, at a later pc in the
// same stretch -- beyond what its native callers' calls (its link's in)
// would cost through Go, the callee declined: jitDeclinedNum /
// jitDeclinedDen calls of Go each. The edges are the run's, not e's alone, as nothing counts a
// native call's: another level's of the run, or of a function the handlers
// ran for one (jitIn), counts, but none Go ran, before the run's stretch or
// in a call of Go. Code that does not pay Go no longer enters and native
// callers no longer call (notNative) until retried (jitRegRetryNative) --
// unless it calls functions natively (jitRegCodeCallsNatively), whose work
// the back edges count only in part, as a run's calls of Go are judged
// (jitRegRunGoProfit). Judged by its calls of Go alone, a loop over its
// callback's calls -- AWFY DeltaBlue's Vector.forEach, its callbacks called
// natively but through Go while each warmed up after a deoptimization --
// was judged not to pay at each such spell, and its native callers called
// it through Go, the interpreter running it, for 9,000 calls on the spot
// and up to 54,000 in the background.
func (r *Runtime) jitRegCalleeProfit(e *jitRegEntry, rpc int) {
	r.jitRegCalleeProfitOf(e, rpc, false)
}

// jitRegCalleeProfitOf is jitRegCalleeProfit, where learned says the call
// is one the code learned to make natively, its compile pending
// (jitRegGoLearned): the work done natively since the last call still
// counted toward the code's budget (jitRegSpent's calleeWork), which that
// compile is due by, but the call neither counted nor judged.
func (r *Runtime) jitRegCalleeProfitOf(e *jitRegEntry, rpc int, learned bool) {
	s := r.jit
	life := e.life
	if life == nil || e.invalid || e.code == nil || life.typed {
		return
	}
	st := &life.ssaStats
	m := &s.regGoMark
	if back := r.edgeOn - r.edgeClock(); s.regRunAt > 0 && back > 0 {
		st.calleeWork += uint64(back) * uint64(e.loopMean)
	}
	if m.serial == uint64(e.serial) && m.stretch == s.entries && rpc > m.rpc {
		st.calleeWork += uint64(max(e.workAt(e.ipc(rpc))-e.workAt(e.ipc(m.rpc)), 0))
	}
	if learned {
		return
	}
	st.calleeGoCalls++
	if st.calleeGoCalls%jitSSAProbe != 0 {
		return
	}
	// A judgment due: the calls in through the link, whose price declined
	// the calls of Go must outnumber, asked only then.
	l := s.regLinkFor(e)
	in := uint64(0)
	if l != nil {
		in = l.in
	}
	calls, saved := st.calleeGoCalls*jitDeclinedDen, in*jitDeclinedNum
	if calls <= saved {
		return
	}
	if st.calleeWork*jitDeclinedDen < (calls-saved)*jitSSAMinWork && !e.jitRegCodeCallsNatively() {
		s.jitNoteSlow(life, 1)
		life.entrySlow = true
		life.notNative, life.nativeRetry, life.nativeFrom = true, 0, life.slowCalls
		s.jitBridgeWordOf(life)
		if l != nil {
			l.clearCode()
		}
		life.nativeBackoff = min(life.nativeBackoff+1, jitNativeBackoffs)
	}
}

// jitRegDeclines counts n calls of e's function -- calls, resumptions,
// awaits gone on past, a loop's check -- that Go makes in the interpreter
// for its code's verdict (entrySlow, loopSlow), and reports whether e's
// code is declined still: not where the last of them comes to its retry
// (jitRegRetrySlow). Every way Go declines code asks here, having found it
// judged slow; the handlers count the calls they make in place themselves
// (the bridge's inPlaceCheck). Inlined, so that a call declined pays for
// the count alone (TestIntendedInlining).
func (r *Runtime) jitRegDeclines(e *jitRegEntry, n uint64) bool {
	l := e.life
	l.slowCalls += n
	return l.slowCalls < l.slowFrom+jitNativeRetry || r.jitRegRetrySlow(e, n)
}

// jitCallbackDeclined is jitRegDeclines for a call of cb, whose function's
// code is judged slow: where it is declined, so are cb's next calls, short
// of the one that comes to the retry, jitSSAProbe with this one at most. cb
// makes those without a look at the code (regCallback's declines), and they
// are counted once made, at the next look or as cb ends (jitDeclinesMade):
// a call that declines the function in another way meanwhile finds the
// count that much short, never past what was made.
//
//go:noinline
func (r *Runtime) jitCallbackDeclined(cb *regCallback) bool {
	cb.jitDeclinesMade()
	e := jitRegCode(cb.cl)
	if !r.jitRegDeclines(e, 1) {
		return false
	}
	l := e.life
	// None past the retry, where the count of code for native callers alone
	// stays (jitRegRetrySlow).
	n, next := uint64(0), l.slowCalls+1
	if due := l.slowFrom + jitNativeRetry; next < due {
		n = min(due-next, jitSSAProbe-1)
	}
	cb.declines, cb.batch, cb.declined = uint8(n), uint8(n), l
	return true
}

// jitDeclinesMade counts the calls cb has made of the batch
// jitCallbackDeclined gave it, in the state it gave it for, and ends the
// batch.
func (cb *regCallback) jitDeclinesMade() {
	if l := cb.declined; l != nil {
		l.slowCalls += uint64(cb.batch - cb.declines)
		cb.declines, cb.batch, cb.declined = 0, 0, nil
	}
}

// jitRegRetrySlow has Go enter e's code, judged slow, again, at the last of
// the n calls counted (jitRegDeclines) that it was to decline: judged
// afresh, the next wait twice as long, up to jitNativeBackoffs times. Code
// judged on its first stretches, its calls not yet decided, may pay once it
// has learned. It reports whether the calls are declined: only those of
// code for native callers alone (callee), which Go does not enter.
//
// Native callers kept from the code (notNative) call it again too once the
// calls declined since are as many as jitRegRetryNative asks of Go's: the
// handlers make a declined call in place, where Go does not count it.
// Counted by Go's calls alone, two functions keep each other's code out,
// the waits doubling: one that calls the other in tail position leaves its
// code there at each entry, for want of the other's link, and is judged slow
// for it; its calls of the other, made in place from then on, bring the link
// no nearer.
func (r *Runtime) jitRegRetrySlow(e *jitRegEntry, n uint64) bool {
	life := e.life
	if e.callee && e.code != nil {
		// Code for native callers alone, which Go does not enter.
		life.slowCalls -= n
		return true
	}
	// An entry whose code the cache has let go of is counted alike: once
	// its wait is out the template gives the entry up and the function
	// warms up anew, the wait doubled each time so that a function whose
	// code does not pay is not compiled again at every flush.
	st := &life.ssaStats
	// Its loops, found slow, are judged by the next jitSSAProbe calls of Go
	// of whichever runs make them (loopRetried). Judged in runs begun at a
	// loop's header alone, a retry at the code's start, or one whose loop
	// ended before so many calls, left the next invocation, begun at the
	// start, to make every call of its loop natively, at the price the code
	// was found slow for: a loop of array spreads, 1.5 times the
	// interpreter's time however long it ran.
	life.loopRetried = life.loopRetried || life.loopSlow
	life.entrySlow, life.loopSlow = false, false
	if life.notNative && life.slowCalls-life.nativeFrom >= jitNativeRetry<<(life.nativeBackoff-1) {
		r.jitRegCallNatively(e)
	}
	r.jit.jitBridgeWordOf(life)
	life.slowBackoff = min(life.slowBackoff+1, jitNativeBackoffs)
	life.slowFrom = life.slowCalls + jitNativeRetry<<life.slowBackoff - jitNativeRetry
	st.judged = life.judgedStretches()
	st.workBase, st.stretchBase = life.judgedWork(), st.judged
	st.runGoCalls, st.runWork, st.osrStretches, st.osrWork = 0, 0, 0, 0
	return false
}

// jitRegDerivedContext gives the header of the level native code runs f
// in, a derived constructor's frame, whose words hdr finds, what a native
// construction's entry takes into it (ssa.CallSite's Derived, mir's
// derivedEntry): its this binding, the uninitialized value until its
// super() binds it (abi.LevelThisNum, the code's this slot), its instance
// -- undefined where super() is to make it (constructUnmade), which a
// super() native code makes looks at (mir's superParent) -- new.target and
// function, which its super() reads. Each is a value, written plainly: the
// frame needs no barrier.
func jitRegDerivedContext(r *Runtime, si int, fr *abi.ExitFrame, f *frame) {
	if f.thisRef == nil || f.callee == 0 || !f.newTarget.IsObject() || f.cl.fn.Kind != bytecode.KindDerivedConstructor || si < 0 {
		return
	}
	this := uninitialized
	if f.thisRef.init {
		this = f.thisRef.value
	}
	st := r.stack
	if ns := fr.Header[abi.LevelThisNum]; ns >= 0 {
		if kn := si + int(ns); uint(kn) < uint(len(st)) {
			st[kn] = this
		}
	}
	if ns := fr.Header[abi.LevelInstanceNum]; ns >= 0 {
		if kn := si + int(ns); uint(kn) < uint(len(st)) {
			st[kn] = f.thisRef.value
		}
	}
	if slot := fr.Header[abi.LevelNewTarget]; slot >= 0 {
		if k := si + int(slot); uint(k) < uint(len(st)) {
			st[k] = Value(f.newTarget.Object())
		}
	}
	if slot := fr.Header[abi.LevelFunction]; slot >= 0 {
		if k := si + int(slot); uint(k) < uint(len(st)) {
			st[k] = Value(f.callee)
		}
	}
}

// jitRegRun is a register frame native code runs on, in a context
// (jitState's regRuns): f, running c, its window at wb, in e's code.
type jitRegRun struct {
	// Nothing compares them: comparable, with padding holes, the type had a
	// compiler-made equality function among the package's code.
	_ [0]func()
	f *frame
	c *regCode
	e *jitRegEntry
	// by is the code whose entry began the run's stretch, where the frame
	// was given to e's (given): the code the stretch judges beside e's
	// (jitRegStretchWork).
	by  *jitRegEntry
	wb  int
	win uintptr
	// osr marks a run begun at a loop's header; edges is the clock of back
	// edges (Runtime's edgeClock) when it began or its own code last went
	// on from a call of Go, and rpc the register pc of that call, -1 for
	// none (jitRegRunGoProfit); leave says the call of Go being made has
	// the code judged slow, which the run leaves once it is made.
	osr bool
	// judges says the run's calls of Go are judged as they come
	// (jitRegRunGoProfit): a run begun at a loop's header, or any of code
	// found slow for its loops and tried again (jitEntry's loopRetried).
	judges bool
	edges  int
	rpc    int
	// stretch is the clock when the run's stretch began, which its end
	// counts the work of (jitRegStretchWork), and a call of Go during it
	// the work so far (jitRegRunWork).
	stretch int
	// own counts the levels of the call's own that run e's code, which
	// leaving unwinds (jitRegCompileDueNow): none for the run's own, and,
	// -1, counted when asked for a call of Go from a native callee's code
	// (jitRegGoCallNested), whose run is in context root.
	//
	// gives says the frame may be given to another function's code by a
	// call in tail position (jitRegTailTo): a run jitRegRun began or went
	// on with at an entry, none other's; given says it was, the run's c
	// and e that code's from then on, its stretch begun at ipc.
	//
	// awaited counts, while the run is to leave at a poll of its own, the
	// polls its native callees made and the runs Go entered for it that
	// ended (jitRunAwaitsPoll).
	leave, gives, given bool
	awaited             uint16
	own                 int
	root                int
	ipc                 int
}

// jitRegGoCall is a call of Go (ssa.GoCall) native code made from register
// code makes at a typeof, which runs nothing, an instanceof, or a call,
// call_w's, call_method_w's or new_w's, on the register frame of the run in
// context idx, as the interpreter's slow path makes it (regCallSlow,
// regConstruct), not leaving native code: the function, the receiver and
// the arguments the code passed (abi.Context's GoArgs) put in a window of
// their own past the VM's stack's top -- not in the frame's, whose
// registers the code keeps values in as it found them -- the frame's pc
// past the call meanwhile, as rhCallW sets it, which a stack trace shows.
// Its result goes to the call's keep cell. A call that threw, or that the
// runtime stopped in, or after which the code was found invalid, Go
// finishes at the exit native code then takes (regPending, regFinishCall),
// the call not made again. A call in tail position, which the interpreter
// makes in constant space, is no call of Go (jitRegFeedback's NativeCalls).
func (r *Runtime) jitRegGoCall(ctx *abi.Context, idx int) bool {
	run := &r.jit.regRuns[idx]
	// A derived constructor's frame's binding, which a super() native
	// code made bound in the context alone (jitRegDerivedContext): bound
	// in the frame too before Go reads it, as for a call of Go on a level
	// (jitRegPushLevel) and an operation on the frame (jitRegFrameRun).
	// A super.m read Go made after a native super() had found it unbound.
	r.jitBindThis(run.f, ctx)
	if r.jitRegPlainWhole(ctx, run.f.cl, run.c) {
		return true
	}
	rpc := int(ctx.ExitPC)
	began := run.judges && run.e != nil && run.e.life != nil
	judged := began && !(run.e.dropped && r.jitRegSuperseded(run.e)) && r.jitRegGoSettled(ctx, run.c, rpc) && !r.jitRegGoLearned(run.e, run.c, ctx, rpc)
	run.leave = judged && r.jitRegRunGoProfit(run.e, run, rpc)
	if began && !judged {
		r.jitRegRunDid(run.e, run, rpc)
	}
	snapshot := *run
	ok := r.jitRegGoCallOn(ctx, idx, &snapshot)
	if judged && !ok && ctx.GoStatus == abi.GoCaught {
		// What it threw native code takes at the frame's handler
		// (jitRegCaughtValue): what it cost is the throw's, which the
		// interpreter pays alike, not a call of Go the run's work is
		// judged against (jitRegRunGoProfit). Counted, a loop whose every
		// turn's read threw and was caught was judged slow, and run by the
		// interpreter from then on.
		run.e.life.ssaStats.runGoCalls--
	}
	r.jitRegRunOn(idx, r.jit.regRuns[idx].judges, rpc)
	return ok
}

// jitRegPlainWhole makes the call of Go ctx makes of register code c's
// instruction run whole (abi.GoCallWhole) without a frame where that runs
// nothing and throws nothing (jitRegFrameless), as jitGoCallPlain makes the
// operations it takes: ahead of the judgment of a run's calls of Go and
// their count, which such a call, a native operation's cost, is not.
func (r *Runtime) jitRegPlainWhole(ctx *abi.Context, cl *closure, c *regCode) bool {
	rpc := int(ctx.ExitPC)
	return ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoCallWhole && c != nil && rpc < len(c.rc.Code) &&
		r.jitRegFrameless(ctx, cl, c, rpc, regAt(c.code, rpc).Op())
}

// jitRegGoSettled reports whether the call of Go ctx makes at register pc
// rpc of c is one Go makes for good, which jitRegRunGoProfit judges: not
// a call of a function, which the code may make natively once it has
// learned the call (jitRegCallSeen), but for an async function's.
func (r *Runtime) jitRegGoSettled(ctx *abi.Context, c *regCode, rpc int) bool {
	if rpc >= len(c.rc.Code) {
		return false
	}
	w := regAt(c.code, rpc)
	switch op := w.Op(); op {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RNewW, bytecode.RCallWT, bytecode.RCallMWT:
		// Which operand the function is, the call's own word says: a call an
		// inlined callee makes is at its caller's instruction, a call of
		// another kind, or it is no call at all.
		at := 0
		switch ctx.GoOp >> abi.GoOpKindShift & 0xff {
		case 0, abi.GoCallNew:
		case abi.GoCallMethod:
			at = 1
		default:
			return true
		}
		var callee Value
		if jitRegWideCall(ctx.GoOp) {
			// In the callee's window (jitRegGoCallOn).
			callee = r.stack[r.stackTop]
		} else {
			callee = jitGoArg(ctx, at)
		}
		if !callee.IsObject() {
			return true
		}
		fd := r.objFn(callee.Object())
		if fd == nil || fd.native != nil {
			return true
		}
		// An async function's or an async generator function's call, which
		// makes its promise or its generator by Go and which native code
		// never makes natively -- neither is entered by calls
		// (jitRegCalled), nor made from a pool (jitRegGenMakeable) -- is
		// settled too. Judged as a call of script, which code compiled
		// again might make natively, an async function's loop calling
		// another at each turn, its awaits gone on past in place, ran
		// natively at the cost of a call of Go a turn (async_call, 1.8
		// times the interpreter's time).
		cl := fd.closure
		return cl != nil && cl.fn != nil && cl.fn.Async
	}
	return true
}

// jitRegWideCall reports whether the call of Go native code makes, of
// word op (abi.Context's GoOp), has its operands in the callee's window
// past the VM's stack's top (abi.GoOpWindow, mir's goCallWindow), not in
// the context's: more than it holds (abi.MaxGoArgs), or a built-in's call
// Go makes otherwise than on the window in place, whose operands it read
// back to the context first (jitGoWindowArgs). Native code and Go agree
// by the word's bit, not by the count.
func jitRegWideCall(op uint64) bool {
	return op&abi.GoOpWindow != 0
}

// jitGoWindowArgs reads back to the context's GoArgs the operands of the
// call of Go ctx makes that native code wrote to the callee's window past
// the VM's stack's top (abi.GoOpWindow), where GoArgs holds them, and
// clears the word's bit: a built-in's call (ssa.CallSite's GoWindow) Go
// makes other than on the window in place -- its function not the
// built-in, an inlined frame's, a level of views, the collector marking
// -- which every other way of calling reads from the context, as it
// would have had the call written them there. A call of more operands
// than GoArgs holds keeps its window and its bit (jitRegWideCall).
func (r *Runtime) jitGoWindowArgs(ctx *abi.Context) {
	op := ctx.GoOp
	kind := op >> abi.GoOpKindShift & 0xff
	argc := int(op >> abi.GoOpArgcShift & 0xff)
	top := r.stackTop
	if abi.GoCallOperands(op) > abi.MaxGoArgs || top+2+argc > len(r.stack) {
		return
	}
	// As words a collection does not visit of such a call (jitGoArgsHeld):
	// the window still holds each operand.
	win := r.stack[top : top+2+argc]
	at := 0
	if kind == abi.GoCallMethod {
		ctx.GoArgs[0] = abi.GoArg{Num: uint64(win[1])}
		at = 1
	}
	ctx.GoArgs[at] = abi.GoArg{Num: uint64(win[0])}
	for i := range argc {
		ctx.GoArgs[at+1+i] = abi.GoArg{Num: uint64(win[2+i])}
	}
	ctx.GoOp = op &^ abi.GoOpWindow
}

// jitRegGoCallOn is jitRegGoCall on run's frame, the run's own or a level's
// of its native calls (jitRegGoCallNested).
func (r *Runtime) jitRegGoCallOn(ctx *abi.Context, idx int, run *jitRegRun) bool {
	return r.jitRegGoCallOnOf(ctx, idx, run, false, false)
}

// jitRegGoCallOnLearned is jitRegGoCallOn where the caller already asked
// jitRegGoLearned for this call.
func (r *Runtime) jitRegGoCallOnLearned(ctx *abi.Context, idx int, run *jitRegRun, learned bool) bool {
	return r.jitRegGoCallOnOf(ctx, idx, run, true, learned)
}

func (r *Runtime) jitRegGoCallOnOf(ctx *abi.Context, idx int, run *jitRegRun, hasLearned, learned bool) bool {
	// Go's call for native code, whose frame holds its locals where its
	// slots cannot say: exec's leaf is told nothing (reuseCallRest).
	r.reuseQuiet++
	ok := r.jitRegGoCallMadeOf(ctx, idx, run, hasLearned, learned)
	r.reuseQuiet--
	return ok
}

// jitRegGoCallMadeOf is jitRegGoCallOnOf's call.
func (r *Runtime) jitRegGoCallMadeOf(ctx *abi.Context, idx int, run *jitRegRun, hasLearned, learned bool) bool {
	s := r.jit
	if jitGoInline(ctx) {
		// A call of a function made from an inlined frame (jitGoFrameCall).
		return r.jitRegGoCallInlined(ctx, idx, *run)
	}
	f, c := run.f, run.c
	rpc := int(ctx.ExitPC)
	if rpc >= len(c.rc.Code) {
		return false
	}
	if run.e != nil && run.e.life != nil {
		if !hasLearned {
			learned = r.jitRegGoLearned(run.e, c, ctx, rpc)
		}
		if !learned {
			run.e.life.ssaStats.goCall(run.own)
		}
	}
	w := regAt(c.code, rpc)
	op := w.Op()
	argc := int(w.X())
	kind := ctx.GoOp >> abi.GoOpKindShift & 0xff
	if kind == abi.GoCallGet || kind == abi.GoCallSet {
		goto made // a property's, which none of those up to it takes
	}
	if (op == bytecode.RForOfStart || op == bytecode.RIterClose) && (kind == abi.GoCallIter || kind == abi.GoCallMethod) {
		// A for...of's start or a cursor's close that calls its method
		// natively (protocolSites): a part Go makes on the frame.
		return r.jitRegIterCallMade(ctx, idx, *run, rpc, kind)
	}
	if (op == bytecode.RIterNext || op == bytecode.RIterStep) && (kind == abi.GoCallStepResult || kind == abi.GoCallMethod) {
		// A loop's step that calls its iterator's next natively
		// (regStepSites): the call of Go of its answer, or of the next.
		return r.jitRegStepCallMade(ctx, idx, *run, rpc, kind)
	}
	if kind == abi.GoCallStep && op == bytecode.RIterNext {
		// A loop's step over a generator native code may resume once
		// compiled again (jitRegGenStepSeen), its cursor the step's operand.
		r.jitRegGenStepSeen(f, run.e, rpc, jitGoArg(ctx, 0))
		if st := r.cursorOf(jitGoArg(ctx, 0)); st != nil && !st.done && st.arr == 0 && !st.forIn &&
			(r.genNextFn == 0 || !st.next.isObjPtr(r.genNextFn)) {
			return r.jitRegStepMade(ctx, idx, *run, rpc, st)
		}
	}
	if op == bytecode.RIterStep && kind == abi.GoCallFill || op == bytecode.RIterRest && kind == abi.GoCallRest {
		// A destructuring's step that native code had none of its own for,
		// or its rest element: made here.
		return r.jitRegIterMade(ctx, idx, *run, rpc, w)
	}
	if kind == abi.GoCallWhole && op == bytecode.RCallSpread && w.C() == 0 {
		return r.jitRegSpreadCall(ctx, idx, *run, rpc, w)
	}
	if kind == abi.GoCallCompare {
		// A branch's comparison of its operands (jitCompareGo).
		return r.jitRegCompareMade(ctx, idx, *run, rpc, w)
	}
	if kind == abi.GoCallOperate {
		// An operator that met an object, of its operands (jitCompareGo).
		return r.jitRegOperatorMade(ctx, idx, *run, rpc, w)
	}
	if kind == abi.GoCallWhole && (op == bytecode.RNewClass || op == bytecode.RCopyDataProps || op == bytecode.RIterClose) {
		// These operations take the operands the code passed.
		return r.jitRegOpMade(ctx, idx, run, rpc, w)
	}
	if kind == abi.GoCallWhole || kind == abi.GoCallStep && op == bytecode.RIterNext || kind == abi.GoCallForIn && op == bytecode.RForInStart {
		return r.jitRegWhole(ctx, idx, run, rpc)
	}
	if op == bytecode.RSuperCall && kind == abi.GoCallSuper {
		return r.jitRegSuperMade(ctx, idx, *run, rpc, w)
	}
	if op == bytecode.RApplyArgs && kind == abi.GoCallForward {
		return r.jitRegForwardMade(ctx, idx, *run, rpc)
	}
	if op == bytecode.RTypeof && kind == abi.GoCallTypeOf {
		// typeof's name, as rhTypeof makes it, which runs nothing.
		*jitGoKept(ctx) = Str(r.typeofString(jitGoArg(ctx, 0)))
		return true
	}
made:
	switch {
	case op == bytecode.RCallW && kind == 0, op == bytecode.RCallMW && kind == abi.GoCallMethod, op == bytecode.RNewW && kind == abi.GoCallNew:
	case op == bytecode.RCallWT && kind == 0, op == bytecode.RCallMWT && kind == abi.GoCallMethod:
		// A call in tail position native code makes while the stack is
		// shallow, as rhCallWT makes the ordinary call there.
		if r.frameDepth >= tailCallDepth {
			return false
		}
	case op == bytecode.RLit && kind == abi.GoCallMethod && w.X()&bytecode.RLitCall != 0:
		// regexp_lit's call, of the method its expansion read, on its
		// literal's RegExp, of its one argument (compile's regexpLit).
		argc = 1
	case (op == bytecode.RGetProp || op == bytecode.RGetPropNext) && kind == abi.GoCallGet, op == bytecode.RSetProp && kind == abi.GoCallSet,
		(op == bytecode.RGetMethod || op == bytecode.RGetMethodW) && kind == abi.GoCallGet:
		// get_method's and get_method_w's too, a megamorphic site's miss
		// (ssa's megamorphic read): its value the expansion's, which puts it
		// and the receiver in their registers after the call.
		// A property's read or write whose site found an accessor the code
		// does not inline nor call natively (ssa.AccessorSite's call of
		// Go): made as the interpreter makes it, through the site's cache,
		// the getter or the setter called on the frame.
		f.pc = uint32(rpc) + 1
		last, shared := s.ssaCtx, s.ssaSharedGen
		s.goCalls++
		r.noteRegGoCall(run.e, rpc, w, false, Value(0))
		recv := jitGoArg(ctx, 0)
		var before *shape
		if op == bytecode.RSetProp && recv.IsObject() {
			before = r.objShape(recv.Object())
		}
		key := Atom(ctx.GoOp >> abi.GoOpIndexShift)
		v, err := r.jitRegPropertyMade(f, w, key, recv, jitGoArg(ctx, 1))
		s.ssaCtx = last
		if err == nil && op != bytecode.RSetProp {
			// A read native code did not find, learned as at an exit
			// (jitRegReadSeen).
			r.jitRegReadSeen(f, c, *run, rpc, recv)
		} else if err == nil && op == bytecode.RSetProp && before != nil && !run.e.invalid && int(w.C()) < len(f.cl.ic) && f.cl.ic[w.C()].getter && f.cl.ic[w.C()].p1 == 0 {
			l := r.jitRegLearnedFor(f, run.e)
			if !r.jitRegSiteMegamorphic(f.cl, c, l, rpc) {
				if a, ok := r.jitOwnAccessorCaseOf(recv.Object(), before, key, true); ok {
					if r.jitAddAccessorCase(jitPolySiteAt(l, rpc), a) {
						r.jitRegReopt(f.cl, run.e)
					}
				}
			}
		}
		if err == nil && !run.e.invalid && int(w.C()) < len(f.cl.ic) && f.cl.ic[w.C()].getter {
			// A site whose cache holds an accessor, asked before the call:
			// made at every read and write Go makes for native code, a
			// number's o.a = 1 at most turns of carried_every_2's loop,
			// the call cost those loops 4 to 6%.
			r.jitRegAccessorSeen(f, &f.cl.ic[w.C()], recv, key, op == bytecode.RSetProp)
		}
		if s.ssaSharedGen != shared {
			r.jitShareContexts(idx, f)
		}
		if err != nil && r.jitRegCaught(ctx, run, idx, rpc, err) {
			return false
		}
		if err != nil || r.stopped != nil || run.e.invalid || run.leave ||
			run.e.life != nil && (run.e.life.reopt || len(s.regPendingJobs) != 0) &&
				r.jitRegCompileDueNow(run, idx) && (run.own >= 0 || !s.regCodeBelowIn(run.e, run.root, idx)) {
			// Leaving, too, once what the reads and writes learned above
			// is due (jitRegCompileDueNow), as the other calls of Go
			// leave: code only native callers call is compiled again
			// only so. A native callee's level leaves only where no level
			// of its code below it in the run is under way
			// (regCodeBelowIn): a recursion's outer levels go on natively in
			// the code, which keeps it from being compiled again until
			// they return, so that leaving at each inner level's read or
			// write had finished each in the interpreter and compiled
			// nothing. jitRegCompileDueNow is asked only where it can
			// answer yes or do anything: it answers yes only for code
			// whose life asks to be compiled again (reopt), and its one
			// other effect, installing a compile done in the background,
			// needs a pending job; where neither holds it returns false
			// and does nothing, which most reads and writes made here
			// meet.
			s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(run, err)}
			return false
		}
		*jitGoKept(ctx) = v
		return true
	case op == bytecode.RGetIndex && kind == abi.GoCallGet:
		// An element read whose key is the string of the one key its site
		// met a getter by (ssa's keyed accessor read), the getter not
		// called natively: read by that key's atom, as the interpreter
		// reads the element, the getter called on the frame.
		f.pc = uint32(rpc) + 1
		last, shared := s.ssaCtx, s.ssaSharedGen
		s.goCalls++
		r.noteRegGoCall(run.e, rpc, w, false, Value(0))
		v, err := r.getValueProp(jitGoArg(ctx, 0), Atom(ctx.GoOp>>abi.GoOpIndexShift))
		s.ssaCtx = last
		if err == nil && !run.e.invalid {
			// Its getter's code for native callers, as a named read's
			// (jitRegAccessorSeen): the site's own case.
			if p := jitPolyAt(r.jitRegLearnedFor(f, run.e).poly, rpc); p != nil && p.key != nil && len(p.accessors) != 0 {
				if fn := p.accessors[0].fn; fn != 0 {
					r.jitRegKnownAccessor(f, fn)
				} else if key, ok := r.siteKey(p.key); ok {
					// Called by its code: this receiver's own.
					r.jitRegAccessorSeen(f, &propCache{shape: noShape}, jitGoArg(ctx, 0), key, false)
				}
			}
		}
		if s.ssaSharedGen != shared {
			r.jitShareContexts(idx, f)
		}
		if err != nil && r.jitRegCaught(ctx, run, idx, rpc, err) {
			return false
		}
		if err != nil || r.stopped != nil || run.e.invalid || run.leave {
			s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err}
			return false
		}
		*jitGoKept(ctx) = v
		return true
	case (op == bytecode.RDefineField || op == bytecode.RDefinePrivate) && kind == abi.GoCallSet:
		return r.jitRegDefineMade(ctx, idx, run, rpc, w)
	case op == bytecode.RGetPrivate && kind == abi.GoCallGet, op == bytecode.RSetPrivate && kind == abi.GoCallSet:
		// A private accessor's read or write whose function has no code a
		// native call enters yet: made as the interpreter makes it, of the
		// key the code checked, the function called on the frame.
		f.pc = uint32(rpc) + 1
		last, shared := s.ssaCtx, s.ssaSharedGen
		s.goCalls++
		r.noteRegGoCall(run.e, rpc, w, false, 0)
		recv, key := jitGoArg(ctx, 0).Object(), Atom(ctx.GoOp>>abi.GoOpIndexShift)
		name := regName(f.cl, c, rpc, uint16(c.rc.Aux[rpc]))
		v, err := Undefined, error(nil)
		if op == bytecode.RSetPrivate {
			err = r.setPrivate(recv, key, name, jitGoArg(ctx, 1))
		} else {
			v, err = r.getPrivate(recv, key, name)
		}
		s.ssaCtx = last
		if err == nil && !run.e.invalid {
			// Its code for native callers, as an ordinary accessor's
			// (jitRegAccessorSeen).
			if site := int(c.rc.Aux[rpc] >> 16); site < len(f.cl.ic) {
				if a, ok := r.jitCacheAccessor(&f.cl.ic[site], op == bytecode.RSetPrivate); ok {
					r.jitRegKnownAccessor(f, a.fn)
				}
			}
		}
		if s.ssaSharedGen != shared {
			r.jitShareContexts(idx, f)
		}
		if err != nil && r.jitRegCaught(ctx, run, idx, rpc, err) {
			return false
		}
		if err != nil || r.stopped != nil || run.e.invalid || run.leave {
			s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err}
			return false
		}
		*jitGoKept(ctx) = v
		return true
	case op == bytecode.RForOfStart && kind == abi.GoCallForOf:
		// A for...of's cursor native code did not take from a generator's
		// room (regWholeSite's ForOf) and Go could not make without a frame
		// (jitForOfPlain): an iterable whose Symbol.iterator is the script's,
		// called on the frame, of the operand the code passed.
		f.pc = uint32(rpc) + 1
		last, shared := s.ssaCtx, s.ssaSharedGen
		s.goCalls++
		method := r.jitIterMethod(jitGoArg(ctx, 0))
		r.noteRegGoCall(run.e, rpc, w, false, method)
		v, err := r.startForOf(jitGoArg(ctx, 0))
		if err == nil && method.IsObject() && !run.e.invalid {
			// Which the code calls natively once compiled again
			// (protocolSites).
			r.jitRegCallSeen(f, c, run.e, rpc, method)
		}
		s.ssaCtx = last
		if s.ssaSharedGen != shared {
			r.jitShareContexts(idx, f)
		}
		if err != nil && r.jitRegCaught(ctx, run, idx, rpc, err) {
			return false
		}
		if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(run, idx) {
			s.wholeLeft++
			s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(run, err)}
			return false
		}
		*jitGoKept(ctx) = v
		return true
	case (op == bytecode.RInstanceOf || op == bytecode.RInstanceOfNext) && kind == abi.GoCallInstanceOf:
		// As rsInstanceOf makes it, by the site's cache: it may run code.
		aux := int(c.rc.Aux[rpc])
		if aux >= len(f.cl.ic) {
			return false
		}
		f.pc = uint32(rpc) + 1
		last, shared := s.ssaCtx, s.ssaSharedGen
		s.goCalls++
		ic := &f.cl.ic[aux]
		learns := r.jitLearnsNow()
		yes, err := r.instanceOfAt(ic, jitGoArg(ctx, 0), jitGoArg(ctx, 1))
		learned := r.jitLearnsNow() != learns
		r.regFilled(f.cl, learns)
		if learned && err == nil && !run.e.invalid && r.jitInstanceOfLearned(f, run.e, ic, rpc) {
			// A constructor's layout the code answers for natively once
			// compiled again.
			r.jitRegReopt(f.cl, run.e)
		}
		s.ssaCtx = last
		if s.ssaSharedGen != shared {
			r.jitShareContexts(idx, f)
		}
		if err != nil && r.jitRegCaught(ctx, run, idx, rpc, err) {
			return false
		}
		if err != nil || r.stopped != nil || run.e.invalid || run.leave {
			s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: Bool(yes), err: err}
			return false
		}
		*jitGoKept(ctx) = Bool(yes)
		return true
	default:
		return false
	}
	if int(ctx.GoOp>>abi.GoOpArgcShift&0xff) != argc {
		return false
	}
	if idx == len(s.ssaCtxs)-1 && s.bounds.LevelLimit == uint64(len(s.ssaCtxs)) {
		// A call of Go from the last context: more of them, for the runs
		// Go begins beneath it.
		r.jitGrowContexts()
	}
	if (op == bytecode.RCallW || op == bytecode.RCallMW || op == bytecode.RCallWT || op == bytecode.RCallMWT) &&
		(rpc >= len(c.rc.Marks) || c.rc.Marks[rpc] == 0) && !jitRegCallUnsettled(run.e, rpc, op) {
		// A built-in's call at a site that learns nothing more: made
		// directly (jitRegBuiltinMade), on the callee's window in place
		// where the operands are there.
		var fn Value
		if jitRegWideCall(ctx.GoOp) {
			fn = r.stack[r.stackTop]
		} else {
			fn = jitGoArg(ctx, int(kind))
		}
		if o, fd := r.jitRegBuiltin(f.cl, c, w, rpc, fn); fd != nil {
			f.pc = uint32(rpc) + 1
			return r.jitRegBuiltinMade(ctx, idx, run, f.cl, rpc, w, kind == abi.GoCallMethod, o, fd)
		}
	}
	if (op == bytecode.RCallW || op == bytecode.RCallMW) && !jitRegWideCall(ctx.GoOp) && r.jitInClosure(jitGoArg(ctx, int(kind))) {
		// The calls of the callee after it the handlers' (jitIn), its
		// level given a native context for them.
		r.jitInGoCall(ctx, idx, run, jitGoArg(ctx, int(kind)))
	}
	top := r.stackTop
	end := top + 2 + argc
	if end > r.stackEnd && !r.growStack(end) {
		return false
	}
	at := 0
	this := Undefined
	var callee, first Value
	// A method call's operands begin with its receiver (abi.GoCallMethod):
	// call_method_w's, and regexp_lit's, the literal's RegExp, the method
	// its expansion read the function (compile's regexpLit). Read as a
	// plain call's, by op.MethodCall(), a regexp_lit's call that was no
	// leaf's -- RegExp.prototype's exec or test replaced, or the leaf
	// refused -- called the RegExp, a TypeError.
	method := kind == abi.GoCallMethod
	if jitRegWideCall(ctx.GoOp) {
		// More operands than the context holds: native code wrote them to
		// the callee's window past the stack's top (mir's windowGoCall),
		// the frame the call is made of.
		if method {
			this = r.stack[top+1]
		}
		callee, first = r.stack[top], r.stack[top+2]
		r.stack[top+1] = this
	} else {
		if method {
			this, at = jitGoArg(ctx, 0), 1
		}
		callee = jitGoArg(ctx, at)
		if argc != 0 {
			first = jitGoArg(ctx, at+1)
		}
		r.stack[top] = callee
		r.stack[top+1] = this
		for i := range argc {
			r.stack[top+2+i] = jitGoArg(ctx, at+1+i)
		}
	}
	r.noteRegGoCall(run.e, rpc, w, false, callee)
	r.stackTop, r.stackHigh = end, max(r.stackHigh, end)
	s.goCalls++
	f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	var v Value
	var err error
	// The call counts once toward its native callers calling the callee
	// again: at Go's entry of it (jitRegEnter), or, not entered, at the
	// call's learning (jitRegKnownCallee).
	goCallee, goEntered := s.regGoCallee, s.regGoEntered
	s.regGoCallee, s.regGoEntered = nil, nil
	if callee.IsObject() {
		if fd := r.objFn(callee.Object()); fd != nil {
			s.regGoCallee = fd.closure
		}
	}
	if op == bytecode.RNewW {
		v, err = r.regConstruct(nil, 0, r.stack[top], top, argc)
		// Ran, for every compile of the function's code (regNewRan).
		r.regNewRan(f.cl, c, w.C())
	} else if op == bytecode.RLit {
		// As regLit calls it: the RegExp given back where the built-in
		// called keeps nothing of it (RMarkLitRecv).
		m := uint8(bytecode.RMarkLitRecv)
		if w.X()&bytecode.RLitDead != 0 {
			m |= bytecode.RMarkDead
		}
		v, err = r.regMarkedCall(f, c, top, 1, rpc, m, uint32(w.C()))
	} else if op == bytecode.RCallMW && rpc < len(c.rc.Marks) && c.rc.Marks[rpc]&bytecode.RMarkLitArg != 0 {
		// A call that makes its first argument a RegExp literal's
		// (RMarkLitArg), which native code made from the literal's pool:
		// called with it, and the RegExp given back to the pool where the
		// built-in called keeps nothing of it (jitRegExpLitDone) -- not the
		// literal made again in Go (regMarkedCall).
		v, err = r.jitRegLitArgMade(f, run.e, rpc, c.rc.Marks[rpc], callee, this, r.stack[top+2:end])
	} else if o, fd := r.jitRegBuiltin(f.cl, c, w, rpc, callee); fd != nil {
		// A built-in of this realm, called directly, as rhCallW's site
		// calls its own (regNative): regCallSlow's search of the site's
		// cache, its marks, the closures' and the generic call's, had been
		// most of what such a call cost -- JSON.parse's, Object.create's.
		v, err = r.jitRegNativeMade(o, fd, this, r.stack[top+2:end])
	} else {
		v, err = r.regCallSlow(f, c, w, top, rpc)
		if err == errRegRestart {
			// The callee's frame, entered by regEnterW, given to a callee
			// in place by a call in tail position (regTailTo): run again,
			// the frame past the top as regEnterW left it, as regMissEnd
			// runs it. Left as an error, it unwound every frame to the
			// first that runs one again, which ran the callee's code on
			// its own registers.
			u := uint(r.frameDepth)
			v, err = r.regRerun(&r.frames[u/frameBlockSize][u%frameBlockSize], regFrameEnter, r.stackTop)
		}
		if err == errTailCall {
			// The callee's frame ended in a tail call.
			v, err = r.regTailRest()
		}
	}
	s.regGoCallee = nil
	if err == nil && (op == bytecode.RCallW || op == bytecode.RCallMW) && r.jitInClosure(callee) {
		// Its target learned below, the calls after of the same function
		// the handlers' (jitIn).
		r.jitInLearn(ctx, callee)
	}
	jitClearArgs(r.stack, top, end)
	r.stackTop = top
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	s.calleeAsked = 0
	// Pin v, callee, this, and first across post-call learning and pool
	// refills (e.g. jitRegGenMakeSeen -> jitRefillPool -> jitFillGens), which
	// can trigger a collection before v is published into *jitGoKept(ctx).
	// The scope is closed by hand at each return: a function of so many
	// has Go keep its defers in a list, which took 50 instructions a call.
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(v.HeapValue())
	r.heap.PinValue(callee.HeapValue())
	r.heap.PinValue(this.HeapValue())
	r.heap.PinValue(first.HeapValue())
	if err == nil && r.jitRegViaCall(op, callee, this) {
		// G.call(x, ...): G given its link, by which a generic call through
		// call finds its code (mir's genericVia), where no call of G itself
		// may have given it one.
		s.regLinkIfCached(r.objFn(this.Object()).closure)
	}
	if err == nil && r.stopped == nil && jitRegCallUnsettled(run.e, rpc, op) {
		// What the call called, which the code may call natively once
		// compiled again (jitRegCallSeen), or make a loop of its own
		// (jitRegForEachSeen): asked while the call is unsettled
		// (jitRegCallSettle).
		if !r.jitRegViaCall(op, callee, this) {
			// G.call(x, ...) of a script function G keeps the call
			// unsettled, as a call of a function with code does: its G
			// called natively once compiled (jitRegViaSeen), which a call
			// settled as the built-in's never learned -- a parent whose
			// compile was put off, called by Go at every construction.
			r.jitRegCallSettle(run.e, c, rpc, callee)
		}
		if op == bytecode.RNewW && callee.IsObject() && callee.Object() == r.proto.arrayCtor {
			// new Array(n), its length the call's operand (jitRegAllocLength).
			n := Undefined
			if argc == 1 {
				n = first
			}
			r.jitRegAllocLength(f, run.e, rpc, w, callee.Object(), n)
		} else {
			r.jitRegCallSeen(f, c, run.e, rpc, callee)
			if op == bytecode.RCallW || op == bytecode.RCallMW {
				// A generator function's, whose generators the code may make
				// (jitRegGenMakeSeen).
				r.jitRegGenMakeSeen(f, run.e, rpc, callee)
			}
		}
		if op == bytecode.RCallMW {
			// G.call(x, ...), G native callers may call (jitRegViaSeen).
			r.jitRegViaSeen(f, run.e, rpc, callee, this, argc)
			r.jitRegForEachSeen(f, run.e, rpc, callee, this, first, argc)
			// A generator's next, which the code may call natively
			// (jitRegGenCallSeen).
			r.jitRegGenCallSeen(f, run.e, rpc, this, callee, argc)
		}
	}
	if err == nil && r.stopped == nil && op != bytecode.RNewW {
		// Its callee counted toward its compile for its native callers,
		// whatever the site's cache holds (jitRegCalleeAsk).
		r.jitRegCalleeAsk(callee, f.cl, rpc)
	}
	// The outer call's, if this one is made inside its callee.
	s.regGoCallee, s.regGoEntered = goCallee, goEntered
	if err != nil && r.stopped == nil && op == bytecode.RCallMW && !run.e.invalid && jitRegCallUnsettled(run.e, rpc, op) {
		// A loop's built-in's call whose callback threw, learned all the
		// same.
		r.jitRegForEachSeen(f, run.e, rpc, callee, this, first, argc)
	}
	if err != nil && r.jitRegCaught(ctx, run, idx, rpc, err) {
		r.heap.CloseHandleScope(sc)
		return false
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(run, idx) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(run, err)}
		r.heap.CloseHandleScope(sc)
		return false
	}
	*jitGoKept(ctx) = v
	r.heap.CloseHandleScope(sc)
	return true
}

// jitRegLitArgMade makes, for native code of e, the call at register pc
// rpc of f's register code, marked m, of callee on this, which makes its
// first argument, args[0], the RegExp of its literal (RMarkLitArg) --
// native code took it from the literal's pool (lowerreg's literal before
// the call) -- as regMarkedCall makes it once it has the literal: a dead
// replace's told so (regDeadCall); the RegExp given back to the pool where
// the call was the realm's replace, split or match searching with it
// directly (regexpArgCall), which keeps nothing of it.
func (r *Runtime) jitRegLitArgMade(f *frame, e *jitRegEntry, rpc int, m uint8, callee, this Value, args []Value) (Value, error) {
	if !callee.IsObject() {
		return r.regCall(callee, this, args)
	}
	o := callee.Object()
	var lit *jitLiteral
	if len(args) != 0 && e != nil && e.life != nil && r.regexpArgCall(o, this, args) {
		for i := range e.life.literals {
			if l := &e.life.literals[i]; int(l.pc) == rpc && l.lit != nil && l.pool != nil {
				lit = l
				break
			}
		}
	}
	var rx Value
	if lit != nil {
		rx = args[0]
	}
	var v Value
	var err error
	if m&bytecode.RMarkDead != 0 && o == r.strReplaceFn {
		v, err = r.regDeadCall(o, this, args)
	} else {
		v, err = r.regMarkedRest(o, this, args)
	}
	if err == nil && lit != nil {
		r.jitRegExpLitDone(lit, rx)
	}
	return v, err
}

// jitRegBuiltin is the built-in a call of Go of register instruction w at
// register pc rpc of c, closure cl's, calls, callee, which
// jitRegNativeMade calls directly: one of the runtime's realm with a
// native body, neither bound, nor Function.prototype.call, nor one of
// Math's, which mathCall answers, nor one the call's marks have
// regMarkedCall make (regMarked). The site's cache learns it as
// regCallSlow has it learn one (regCallNative), for the interpreter's
// calls. Otherwise nil.
func (r *Runtime) jitRegBuiltin(cl *closure, c *regCode, w bytecode.RInstr, rpc int, callee Value) (Object, *funcData) {
	switch w.Op() {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT:
	default:
		return 0, nil
	}
	if !callee.IsObject() {
		return 0, nil
	}
	o := callee.Object()
	fd := r.objFn(o)
	if fd == nil || fd.native == nil || fd.mathOp != 0 || fd.bound || o == r.callFn || fd.realm != nil && fd.realm != r.Realm {
		return 0, nil
	}
	if w.Op().MethodCall() && rpc < len(c.rc.Marks) {
		if m := c.rc.Marks[rpc]; m != 0 && r.regMarked(c, o, rpc, m) {
			return 0, nil
		}
	}
	jitRegBuiltinLearn(r, cl, w, o)
	return o, fd
}

// jitRegBuiltinLearn has the cache of the site of register call w, closure
// cl's, learn the built-in o it calls, as regCallSlow has it learn one
// (regCallNative), for the interpreter's calls.
func jitRegBuiltinLearn(r *Runtime, cl *closure, w bytecode.RInstr, o Object) {
	if calls := cl.regCalls; uint(w.C()) < uint(len(calls)) {
		if e := &calls[w.C()]; e.callee != o || e.kind != regCallNative {
			if !cl.regCallsYoung {
				r.regCallsHold(cl.closureCode)
			}
			*e = regCallCache{callee: o, kind: regCallNative}
		}
	}
}

// jitRegNativeMade calls fd, o's native body, on this with args, the
// window of its call at the VM's stack's top -- o, this, the arguments --
// the interrupt checked, its result charged to the meter: in a frame of its
// own whose making is put off until a frame at or below it is read
// (jitLazyNative), as nativeFrame would make it.
func (r *Runtime) jitRegNativeMade(o Object, fd *funcData, this Value, args []Value) (Value, error) {
	if err := r.tick(); err != nil {
		return Undefined, err
	}
	d := r.frameDepth
	if d >= r.maxFrames {
		return Undefined, r.throwRangeError("maximum call stack size exceeded")
	}
	// pushFrame's room, the record written in place, what the call's end
	// reads of it kept in it rather than across the call: a frame's push,
	// the record's literal and the values held across the built-in had
	// cost what the frame's making saves.
	if uint(d-r.frameBase) >= uint(len(r.cur)) {
		r.seekFrameBlock()
	}
	r.frameDepth = d + 1
	r.frameHigh = max(r.frameHigh, d+1)
	s := r.jit
	n := len(s.lazyNative)
	if n == cap(s.lazyNative) {
		s.lazyNative = append(s.lazyNative, jitLazyNative{})
	} else {
		s.lazyNative = s.lazyNative[:n+1]
	}
	ln := &s.lazyNative[n]
	ln.depth, ln.top, ln.argc, ln.made, ln.lazyTop = d, r.stackTop-2-len(args), len(args), false, r.jitLazyTop
	s.lazyNativeCalls++
	r.jitLazyTop = max(r.jitLazyTop, d+1)
	v, err := r.callNative(fd, this, args)
	s = r.jit
	n = len(s.lazyNative) - 1
	if ln := &s.lazyNative[n]; !ln.made {
		// Nothing read a frame below it: the depth as it was.
		r.jitLazyTop = ln.lazyTop
		s.lazyNative = s.lazyNative[:n]
	} else {
		s.lazyNative = s.lazyNative[:n]
		r.jitLazyTop = r.jitLazyTopNow()
	}
	r.frameDepth--
	if r.meter != nil && err == nil {
		err = r.chargeResult(v)
	}
	return v, err
}

// jitRegStepMade makes, for native code, the for...of loop's step at
// register pc rpc of run's code -- its cursor st, of an iterator whose next
// is no generator's, which the step calls: the step itself (regStepNext, as
// iter_next steps such a cursor), the next called as register code calls
// it, and its value, or, the cursor done, the uninitialized value, to the
// call's keep cell, which the code takes for the loop's end. Run whole
// (jitRegWhole) instead, as the interpreter's instruction on the frame, its
// registers saved and put back around it, each step had cost a third more
// than the call of next it made: a for...of over an iterator written in
// script, microbench_extra's iterator_for_of.
func (r *Runtime) jitRegStepMade(ctx *abi.Context, idx int, run jitRegRun, rpc int, st *iterState) bool {
	s := r.jit
	f, c := run.f, run.c
	w := regAt(c.code, rpc)
	s.goCalls++
	f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	var v Value
	var more bool
	var err error
	next := Undefined
	if r.jitScriptNext(st) {
		next = st.next
	}
	r.noteRegGoCall(run.e, rpc, w, false, next)
	if next.IsObject() {
		// A next written in script, which the code calls natively once
		// compiled again (jitRegStepNextSeen), and its result's layout.
		res, cerr := r.regCall(st.next, st.iter, nil)
		if cerr == nil && r.stopped == nil {
			r.jitRegStepNextSeen(f, run.c, run.e, rpc, st, res)
		}
		v, more, err = r.regStepOf(st, res, cerr)
	} else {
		v, more, err = r.regStepNext(st)
	}
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	if err == nil && !more {
		// Done: the loop's end (regFinishCall's).
		v = uninitialized
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(&run, idx) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(&run, err)}
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitScriptNext reports whether st's iterator's next, which a loop's step
// calls (regStepNext), is written in script.
func (r *Runtime) jitScriptNext(st *iterState) bool {
	if !st.next.IsObject() {
		return false
	}
	fd := r.objFn(st.next.Object())
	return fd != nil && fd.closure != nil && fd.native == nil
}

// jitStepResult is a layout of the results of the iterators' next of a
// loop's step at register pc pc (jitLearned's stepResults): its shape, and
// where its own data properties done and value are in it, value -1 where it
// has none.
type jitStepResult struct {
	pc          int32
	shape       *shape
	done, value int32
}

// jitRegStepNextSeen notes the step at register pc rpc of f's code e, c,
// which Go made of st, whose iterator's next is written in script and
// returned res: the next, which the code calls natively once compiled
// again (regStepSites), learned as any call learns its callee
// (jitRegCallSeen) -- by its code once the step has met two closures of
// one function, as the iterators a function makes have, each its own --
// and the layout of res where its done and value are its own data
// properties, which the code reads natively (ssa.CallSite's StepResult).
func (r *Runtime) jitRegStepNextSeen(f *frame, c *regCode, e *jitRegEntry, rpc int, st *iterState, res Value) {
	if e == nil || e.invalid {
		return
	}
	l := r.jitRegLearnedFor(f, e)
	if l == nil {
		return
	}
	layout := r.stepResultSeen(l, rpc, res)
	if !r.jitRegCallSeen(f, c, e, rpc, st.next) && layout && jitCountAt(l.nativeCalls, rpc) != 0 {
		// Of a next the code calls natively already.
		r.jitRegReopt(f.cl, e)
	}
}

// jitStepLayouts is how many layouts of results a loop's step reads
// natively (jitLearned's stepResults).
const jitStepLayouts = 4

// stepResultSeen notes in l the layout of res, a result the loop's step at
// register pc rpc was given, where its done and value are its own data
// properties, or it has a done alone, as an iterator's end may answer, and
// the step has room for one more, and reports whether it is a new one.
func (r *Runtime) stepResultSeen(l *jitEntry, rpc int, res Value) bool {
	if !res.IsObject() {
		return false
	}
	p := res.Object()
	s := r.objShape(p)
	if s == nil || r.objClass(p) != ClassObject {
		return false
	}
	done, value := r.objFindOwn(p, atomDone), r.objFindOwn(p, atomValue)
	if done < 0 || s.keys[done].flags&propAccessor != 0 || value >= 0 && s.keys[value].flags&propAccessor != 0 {
		return false
	}
	n := 0
	for _, x := range l.stepResults {
		if int(x.pc) == rpc {
			if n++; x.shape == s || n == jitStepLayouts {
				return false
			}
		}
	}
	if s.loose && s.unique && !r.shapes.building {
		// A result of a layout of its own that changes in place, its done
		// and value among what may move: given one that does not, once a
		// step, at the first result it learns, so that a result every step
		// returns is read natively, and results made one a step keep theirs.
		if n != 0 {
			return false
		}
		keptShape[struct{}](r, p)
	}
	l.took()
	l.stepResults = append(l.stepResults, jitStepResult{pc: int32(rpc), shape: r.rememberObj(p), done: done, value: value})
	return true
}

// regStepSites are what NativeCalls answers for a loop's step at the
// program's instruction pc, iter_next's, that has met an iterator written
// in script (jitRegStepNextSeen): a native call of its next, of the
// iterator and no argument, as a method call's is made (regCallSite), and
// the call of Go of the step's answer (ssa.CallSite's StepResult), which
// native code makes itself of a result of the layout the step learned --
// or none, where the step has met none, or the next is no longer one
// native callers call. A step that has met several nexts calls each of the
// first jitCallTargets natively, and any more through its link (Generic),
// as a call's sites do.
func (f *jitRegFeedback) regStepSites(pc int) []ssa.CallSite {
	q := f.callCtx()
	return q.stepSites(pc)
}

// stepSites is regStepSites', of q's source.
func (q *jitCallCtx) stepSites(pc int) []ssa.CallSite {
	sites := q.protocolSites(pc)
	if len(sites) == 0 {
		return nil
	}
	src := q.src
	l, rpc := src.learned(), int32(q.p.Origin[pc])
	res := ssa.CallSite{Go: ssa.GoCall, StepResult: true, ThisSlot: -1}
	for _, x := range l.stepResults {
		if x.pc == rpc {
			res.Results = append(res.Results, ssa.ResultLayout{Shape: uintptr(unsafe.Pointer(x.shape)), DoneAt: int(x.done), ValueAt: int(x.value)})
			k := src.keep()
			k.shapes = append(k.shapes, x.shape)
		}
	}
	return append(sites, res)
}

// protocolSites are the native calls the iterator protocol's instruction
// at the program's pc makes of the methods it learned (jitLearned's
// nativeCalls) -- a loop's step of its iterator's next, a for...of's start
// of its iterable's Symbol.iterator, a cursor's close of its iterator's
// return -- each of the object alone, no argument.
func (q *jitCallCtx) protocolSites(pc int) []ssa.CallSite {
	src := q.src
	l := src.learned()
	if l == nil {
		return nil
	}
	rpc := int32(q.p.Origin[pc])
	var sites []ssa.CallSite
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if x.pc != rpc || x.pool != nil || !x.learned() || len(sites) == jitCallTargets {
			continue
		}
		cl, o, byCode := x.target()
		if cl == nil || o == 0 && !byCode {
			continue
		}
		rc := src.reg(cl)
		if rc == nil {
			continue
		}
		if site, ok := q.callSite(pc, o, cl, rc, 0, true, nil, 0, byCode, false); ok {
			sites = append(sites, site)
		}
	}
	if len(sites) == 0 {
		return nil
	}
	if q.cl != nil && !q.rc.Typed {
		sites[0].GenericEnv, sites[0].GenericRealm = uintptr(q.cl.env), uintptr(unsafe.Pointer(q.cl.realm))
		sites[0].Generic = jitCountAt(l.nativeCalls, int(rpc)) >= jitCallTargets
	}
	return sites
}

// jitRegStepCallMade makes, for native code, what a loop's step at
// register pc rpc of run's code, iter_next's, that calls its iterator's
// next natively (regStepSites) leaves to Go: the call of the next, of the
// operands' receiver and function, where native code did not make it (a
// context past the deepest, a receiver to coerce), its result the call's
// keep cell's (kind abi.GoCallMethod); or the iterator protocol on the
// result it made, of the operands' cursor and result (abi.GoCallStepResult,
// regStepOf), the step's value the keep cell's. Either goes on in native
// code; what leaves -- a throw, the runtime stopped, the code found
// invalid -- leaves with the step's answer pending (regPending, a next's
// result made the answer once the frame is written, jitRegStepCalled), for
// regFinishCall to finish the step with, the next never called again.
func (r *Runtime) jitRegStepCallMade(ctx *abi.Context, idx int, run jitRegRun, rpc int, kind uint64) bool {
	s := r.jit
	f, c := run.f, run.c
	w := regAt(c.code, rpc)
	var st *iterState
	if kind == abi.GoCallStepResult {
		if st = r.cursorOf(jitGoArg(ctx, 0)); st == nil {
			return false
		}
	}
	callee := Undefined
	if st == nil {
		callee = jitGoArg(ctx, 1)
	}
	r.noteRegGoCall(run.e, rpc, w, false, callee)
	s.goCalls++
	f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	var v Value
	var err error
	if st == nil {
		v, err = r.regCall(callee, jitGoArg(ctx, 0), nil)
		if fd := r.jitFnOf(callee); err == nil && fd != nil && fd.closure != nil && fd.closure.reg != nil {
			// A next with no code native callers call, compiled for them
			// as a call's known callee is, or one the step has not
			// learned.
			r.jitRegCallSeen(f, c, run.e, rpc, callee)
		}
	} else {
		res := jitGoArg(ctx, 1)
		if l := r.jitRegLearnedFor(f, run.e); l != nil && !run.e.invalid && r.stepResultSeen(l, rpc, res) {
			// Of a layout the code does not read.
			r.jitRegReopt(f.cl, run.e)
		}
		v, err = r.jitRegStepAnswer(w.Op(), st, res, nil)
	}
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(&run, idx) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(&run, err), step: st == nil}
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitFnOf is the function data of v, a function object, or nil.
func (r *Runtime) jitFnOf(v Value) *funcData {
	if !v.IsObject() {
		return nil
	}
	return r.objFn(v.Object())
}

// jitRegStepAnswer is the value a loop's step of st answers, or what it
// throws, of res, what its iterator's next native code called returned,
// or err, what it threw (regStepOf): the uninitialized value once done,
// which regFinishCall takes for the loop's end, or undefined, a
// destructuring's (op iter_step).
func (r *Runtime) jitRegStepAnswer(op bytecode.ROp, st *iterState, res Value, err error) (Value, error) {
	v, more, err := r.regStepOf(st, res, err)
	if err == nil && !more && op == bytecode.RIterNext {
		v = uninitialized
	}
	return v, err
}

// jitRegStepCalled is v and err, what a native call made at register pc
// rpc of c, on the frame whose window is at wb, written, returned or
// threw, as the call's instruction takes it (jitGoPending's step): for a
// loop's step whose next native code called (regStepSites), the step's
// answer (jitRegStepAnswer) -- Go finished the next, which left native
// code, or made it, and finishes the step from it, the iterator's next
// called no more -- and for a for...of's start or a cursor's close, whose
// method native code called (protocolSites), theirs.
func (r *Runtime) jitRegStepCalled(f *frame, c *regCode, wb, rpc int, v Value, err error) (Value, error) {
	if rpc >= len(c.rc.Code) {
		return v, err
	}
	w := regAt(c.code, rpc)
	switch w.Op() {
	case bytecode.RIterNext, bytecode.RIterStep:
	case bytecode.RForOfStart:
		// Its iterable's Symbol.iterator: the cursor of what it returned.
		if err != nil {
			return v, err
		}
		return r.openIterator(v)
	case bytecode.RIterClose:
		// Its iterator's return.
		if st := r.cursorOf(r.stack[wb+int(w.B())]); st != nil {
			st.done = true
		}
		if err == nil && !v.IsObject() {
			err = r.throwReturnResult()
		}
		return Undefined, err
	default:
		return v, err
	}
	st := r.cursorOf(r.stack[wb+int(w.B())])
	if st == nil {
		return v, err
	}
	return r.jitRegStepAnswer(w.Op(), st, v, err)
}

// jitAnswerCheck, which the package's tests set (jit_lazyanswer_test.go) and
// production code leaves nil, checks the answer p that Go finishes the call
// at register pc rpc of c with (jitPendingAnswer): a construction's is an
// object.
var jitAnswerCheck func(r *Runtime, c *regCode, rpc int, p jitGoPending)

// jitLazyCheck, the tests' too, is given the context of each level that left
// at its code's lazy exit (jitLazyLeft), before its frame is written.
var jitLazyCheck func(r *Runtime, ctx *abi.Context)

// jitPendingAnswer is what the call at register pc rpc of c, on f, its
// window at wb, written, answers its instruction with, of p, what its
// callee answered.
//
// The answer of a native call that returned to its lazy prefix (lazy) is
// the callee's return, of which the code past the call would have made the
// call's:
//
//   - A generator's, resumed natively (ssa.CallSite's Gens): the realm's
//     generators' next is what the step's cursor or the method call calls,
//     which no native call calls otherwise. A step's is the step's already --
//     the value yielded, or the uninitialized value at the end -- with no
//     result object made. A call of next's is the value alone, for the result
//     object: done where the body has returned, which the generator's level
//     tells by the context's GenObject, unless Go ended the level and made it.
//   - A construction's that is no object: the receiver (lazyRecv). A derived
//     constructor's always is one.
//
// Any other step's is what its iterator's next, called, returned
// (jitRegStepCalled).
func (r *Runtime) jitPendingAnswer(f *frame, c *regCode, wb, rpc int, p jitGoPending) (Value, error) {
	recv := r.jit.lazyRecv
	r.jit.lazyRecv = 0
	if p.lazy != jitNotLazy && rpc < len(c.rc.Code) {
		next := r.genNextFn
		switch w := regAt(c.code, rpc); w.Op() {
		case bytecode.RIterNext:
			if st := r.cursorOf(r.stack[wb+int(w.B())]); st != nil && next != 0 && st.next.isObjPtr(next) {
				return p.v, p.err
			}
		case bytecode.RCallMW, bytecode.RCallMWT:
			if next != 0 && r.stack[wb+int(w.A())].isObjPtr(next) && p.err == nil && p.lazy != jitLazyMade {
				return Obj(r.iterResult(p.v, p.lazy == jitLazyDone)), nil
			}
		case bytecode.RNewW:
			if p.err == nil && !p.v.IsObject() {
				p.v = recv
			}
		}
	}
	if jitAnswerCheck != nil {
		jitAnswerCheck(r, c, rpc, p)
	}
	if p.step {
		return r.jitRegStepCalled(f, c, wb, rpc, p.v, p.err)
	}
	return p.v, p.err
}

// jitRegViaCall reports whether a call op of callee on this is G.call(x,
// ...) through the realm's Function.prototype.call of G, this, a function
// written in script.
func (r *Runtime) jitRegViaCall(op bytecode.ROp, callee, this Value) bool {
	if op != bytecode.RCallMW || r.callFn == 0 || !callee.IsObject() || callee.Object() != r.callFn || !this.IsObject() {
		return false
	}
	fd := r.objFn(this.Object())
	return fd != nil && fd.closure != nil && fd.native == nil
}

// jitRegViaLinkAt gives G its link at a host exit at G.call(x, ...), the
// call at register pc rpc of c's code whose window is at wb, as a call of
// Go through call does (jitRegViaCall): a generic call through call finds
// G's code by its link's hint (mir's genericVia), and a G called only so
// had none -- every such call of it in tail position deep in the stack had
// left native code.
func (r *Runtime) jitRegViaLinkAt(c *regCode, wb, rpc int) {
	if r.callFn == 0 || rpc < 0 || rpc >= len(c.rc.Code) {
		return
	}
	w := regAt(c.code, rpc)
	if op := w.Op(); op != bytecode.RCallMW && op != bytecode.RCallMWT {
		return
	}
	at := wb + int(w.A())
	if at < 0 || at+1 >= len(r.stack) {
		return
	}
	if callee, this := r.stack[at], r.stack[at+1]; r.jitRegViaCall(bytecode.RCallMW, callee, this) {
		r.jitState().regLinkIfCached(r.objFn(this.Object()).closure)
	}
}

// jitRegCallUnsettled reports whether the learning of a call of Go
// (jitRegCallSeen and the rest) has anything to note of the call op at
// register pc rpc of e's code: not once the call is settled as one Go makes
// (jitCallDone, jitRegCallSettle), unless it constructs -- a pool to fill,
// but for a construction Go makes whatever it constructs with
// (jitRegGenericNew), which has neither pool nor target to learn: a class a
// loop makes at each turn had had its every construction learned of.
// Most calls of Go are such, a built-in's: asked here, they cost no
// learning.
func jitRegCallUnsettled(e *jitRegEntry, rpc int, op bytecode.ROp) bool {
	if e == nil || e.life == nil {
		return true
	}
	if op == bytecode.RNewW {
		return !slices.Contains(e.life.genericCalls, int32(rpc))
	}
	sites := e.life.callSites
	return uint(rpc) >= uint(len(sites)) || sites[rpc] != jitCallDone
}

// jitRegCallSettle counts a call of Go of callee at register pc rpc of c,
// e's code, toward its settling as one Go makes (jitCallDone): after
// jitCallsToInline calls of built-ins, which the learning has seen each of,
// it is settled. A call of a function with code keeps it unsettled: the
// code calls it natively once it has learned it (jitRegCallSeen), and
// refills its generators' pool there (jitRegGenMakeSeen).
func (r *Runtime) jitRegCallSettle(e *jitRegEntry, c *regCode, rpc int, callee Value) {
	if e == nil || e.life == nil || rpc >= len(c.rc.Code) || !callee.IsObject() {
		return
	}
	if fd := r.objFn(callee.Object()); fd != nil && fd.native == nil {
		return
	}
	l := e.life
	if len(l.callSites) != len(c.rc.Code) {
		l.callSites = make([]uint8, len(c.rc.Code))
	}
	if l.callSites[rpc] == jitCallNative {
		// Settled on the functions it calls natively (jitRegCallSettling),
		// whose learning goes on.
		return
	}
	if l.callSites[rpc]++; l.callSites[rpc] >= jitCallsToInline {
		l.callSites[rpc] = jitCallDone
	}
}

// jitRegSpreadCall makes, for native code, f(...a), the call_spread at
// register pc rpc of run's frame, w, its own or a native callee's: of the
// operands the code passed, as any call of Go is made of its operands, no
// register read or written, as regCallSpread makes it of the registers'. A
// function called with the elements of an array native code can hand on
// itself (mir's spreadArgs), whose iteration gives them (jitDenseElems,
// spreadElems), the code learns, to call natively once compiled again
// (jitRegCallSeen); a call that met anything else is Go's from then on
// (jitRegSpreadIterated). An iteration or a callee that throws, or that
// invalidates the caller, has already run when regFinishCall delivers its
// result at the exit.
func (r *Runtime) jitRegSpreadCall(ctx *abi.Context, idx int, run jitRegRun, rpc int, w bytecode.RInstr) bool {
	if run.e == nil || run.e.p == nil || int(ctx.GoOp>>abi.GoOpArgcShift&0xff) != 3 {
		return r.jitRegWhole(ctx, idx, &run, rpc)
	}
	target, this, args := jitGoArg(ctx, 0), jitGoArg(ctx, 1), jitGoArg(ctx, 2)
	run.f.pc = uint32(rpc) + 1
	s := r.jit
	s.goCalls++
	r.noteRegGoCall(run.e, rpc, w, false, target)
	last, shared := s.ssaCtx, s.ssaSharedGen
	var v Value
	var err error
	var elems []Value // gcroot: the array has them, an operand of the call, held by the scope where the callee is given its storage
	iterable := w.X() == bytecode.RCallSpreadIterable
	handed, holey := true, false
	if iterable {
		if elems, handed = r.jitDenseElems(args); !handed {
			if elems, holey, handed = r.spreadElems(args); !handed {
				r.jitRegSpreadIterated(run.f, run.c, run.e, rpc)
			}
		}
		handed = handed && r.meter == nil
	} else if args.IsObject() {
		elems = r.objElems(args.Object())
	}
	few := len(elems) <= abi.MaxGoArgs
	if iterable && handed && !holey {
		v, err = r.callSpreadArgs(target, this, args.Object(), elems) // elems: as callArgumentList
	} else {
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(target.HeapValue())
		r.heap.PinValue(this.HeapValue())
		r.heap.PinValue(args.HeapValue())
		if iterable {
			list := r.newArrayFrom(nil)
			r.heap.PinValue(Obj(list).HeapValue())
			if err = r.spreadInto(list, args); err == nil {
				v, err = r.call(target, this, r.objElems(list)) // elems: no script has list
			}
		} else {
			v, err = r.call(target, this, elems) // elems: no script has the array that a call with several arguments makes of them
		}
		r.heap.CloseHandleScope(sc)
	}
	s.ssaCtx = last
	if shared != s.ssaSharedGen {
		r.jitShareContexts(idx, run.f)
	}
	if handed && few && err == nil && r.stopped == nil {
		r.jitRegCallSeen(run.f, run.c, run.e, rpc, target)
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(&run, idx) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(&run, err)}
		s.wholeLeft++
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitRegSpreadIterated settles the call_spread at register pc rpc of f's
// code, c, e's, that met what is no array whose elements native code could
// hand on (jitDenseElems, spreadElems) -- a Set, a string, a generator, an
// array whose iterator was replaced -- as one Go makes, for good
// (jitCallDone): its functions learned so far are let go, and code compiled
// to call them natively is compiled again, at most once, the state being
// final. The function's code for its loops (jitEntry's osr) is let go of
// then too, as code that learned less (jitLearned's letGo). A call that
// meets both, left native, would keep its loop compiled for the calls that
// are native, not judged slow, while each other pays a call of Go besides
// the iteration: about 1,000 instructions more than the interpreter's call.
func (r *Runtime) jitRegSpreadIterated(f *frame, c *regCode, e *jitRegEntry, rpc int) {
	l := r.jitRegLearnedFor(f, e)
	if l == nil {
		return
	}
	if len(l.callSites) != len(c.rc.Code) {
		l.callSites = make([]uint8, len(c.rc.Code))
	}
	if l.callSites[rpc] == jitCallDone {
		return
	}
	l.callSites[rpc] = jitCallDone
	at := func(x jitInline) bool { return int(x.pc) == rpc }
	// Lists of their own: a compile's snapshot and jitPruneMark hold the old.
	if slices.ContainsFunc(l.settling, at) {
		l.settling = slices.DeleteFunc(slices.Clone(l.settling), at)
	}
	if slices.ContainsFunc(l.nativeCalls, at) {
		had := len(l.nativeCalls)
		l.nativeCalls = slices.DeleteFunc(slices.Clone(l.nativeCalls), at)
		l.letGo += uint32(had - len(l.nativeCalls) + 1)
		if e != nil {
			r.jitRegReopt(f.cl, e)
		}
	}
}

// jitRegWhole runs, for native code, register code's instruction at
// register pc rpc whole on run's frame (abi.GoCallWhole, ir's Whole), as
// an exit there would have Go run it (regWhole), not leaving native code:
// the registers it reads given the values the code passed (abi.Context's
// GoArgs), its result, the register it writes, to the call's keep cell.
// The code keeps values in the frame's registers as it found them, so
// what the call wrote there is put back -- but a captured register of the
// run's own frame, which is where its cell holds it. What does not go on
// at the next instruction -- a throw, a handler that took one, the
// runtime stopped, the code found invalid -- Go finishes at the exit the
// code then takes (regPending, regFinishWhole): the register the
// instruction wrote, or the handler's, written over the exit's records,
// the instruction not run again. On a native callee's frame (a level),
// what reads the frame's this is left to the exit.
func (r *Runtime) jitRegWhole(ctx *abi.Context, idx int, run *jitRegRun, rpc int) bool {
	s := r.jit
	f, c, e := run.f, run.c, run.e
	if e == nil || e.p == nil {
		return false
	}
	ipc := e.ipc(rpc)
	if ipc >= 0 && ipc+1 < len(e.p.Code) && e.p.Code[ipc].Op == ir.UpvalueRead && e.p.Origin[ipc+1] == e.p.Origin[ipc] {
		// The bound of a branch compared whole, read from its cell first
		// (ir's WholeAlone): the branch's.
		ipc++
	}
	if ipc < 0 || ipc+1 >= len(e.p.Code) || !e.p.WholeAlone(ipc) {
		return false
	}
	ops, argc, dest, ok := e.p.Code[ipc].WholeOperands(e.p.Regs)
	whole := ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoCallWhole
	// A for...of's or a for...in's step (iter_next, ir's IterStep): its
	// cursor's register read, its value's written, as the interpreter's
	// step makes it -- the uninitialized value once done, where it jumps to
	// the loop's end. Left to an exit, Bounce's for...of left native code
	// at its steps.
	step := false
	if in := &e.p.Code[ipc]; !ok && !whole && in.Op == ir.IterStep && !in.When && !in.Rest &&
		in.Left.Slot >= 0 && in.Left.Slot < e.p.Regs && in.Dest >= 0 && in.Dest < e.p.Regs {
		ops[0], argc, dest, ok, step = in.Left.Slot, 1, in.Dest, true, true
	}
	if !ok || whole && int(ctx.GoOp>>abi.GoOpArgcShift&0xff) != argc || run.wb+e.p.Regs > len(r.stack) {
		return false
	}
	// A branch compared whole (ir's Whole on a Branch), a loose
	// equality's or a relational comparison's: it goes on after it or at
	// its target, its result the comparison's.
	in := &e.p.Code[ipc]
	branch, target := in.Op == ir.Branch, -1
	if branch {
		if in.Target < 0 || in.Target >= len(e.p.Origin) {
			return false
		}
		target = int(e.p.Origin[in.Target])
	}
	own := jitRegOwnLevel(ctx, idx)
	switch op := regAt(c.code, rpc).Op(); {
	case !own && (op == bytecode.RLoadThis || op == bytecode.RThis || op == bytecode.RDerivedRet):
		// What reads a this binding, which a native callee's stand-in
		// frame has none of.
		return false
	}
	after := int(e.p.Origin[ipc+1])
	h := c.rc.HandlerAt(rpc)
	if h != nil && (int(h.To) == after || int(h.To) == target) {
		// A handler at the next instruction, or at the branch's target,
		// where what threw and what did not would go on alike.
		return false
	}
	// win is the window the instruction runs on, and every register read or
	// written here is one of it: the frame's own, or, for a frame a native
	// call entered with its parameters alone (jitLevelCompact), which has no
	// registers past them -- what native code keeps of its own is there, its
	// frame records too -- a scratch window past the VM's stack's top. That
	// one gets the frame's parameters copied and the registers it reads
	// given the values the code passed, and its result is read from the
	// register it writes, as a call of the runtime takes its operands, not a
	// frame; a callee it calls is made past it.
	compact := jitLevelCompact(ctx, e)
	win, top := run.wb, r.stackTop
	var kept [][2]uint64 // the bits of the frame's own slots, in a verifying build
	if compact {
		wb := run.wb
		win = top
		if win+e.p.Regs+bytecode.RFrameRecRegs > len(r.stack) {
			return false
		}
		params := e.p.ParamBase + e.p.Params
		copy(r.stack[win:win+params], r.stack[wb:wb+params])
		if verifyWindows {
			// Up to the window, which starts where the frame ends.
			kept = slotBits(r.stack[wb+params : max(wb+params, min(wb+e.p.Regs, win))])
		}
		// The registers between, which the instruction does not read (its
		// operands are given it below, compile.RegAccess): cleared, as the
		// slots hold what native frames popped since left there, spills and
		// halves of values among it, and what walks the stack below its top
		// -- the meter, the sweep -- takes each for a value. Zero, not
		// undefined, written slot by slot: a function of 40 classes has
		// 340 at each such instruction.
		clear(r.stack[win+params : win+e.p.Regs])
		// Past the high water too, where every slot is clear until a
		// frame raises it (Runtime's stackHigh): the turn's end clears
		// below it, and what the window held is let go of then.
		r.stackTop = win + e.p.Regs
		r.stackHigh = max(r.stackHigh, r.stackTop)
	}
	if own && !compact && (e.code == nil || e.code.Frame().Header[abi.LevelCells] >= 0) && r.jitHeaderRef(ctx, abi.LevelCells) != nil {
		// Code whose captured registers are in cells of their own: a cell
		// native code gave a register at a scope's end (mir's cellsClose)
		// is open on no register, which holds what the register held at
		// the scope's start, not what the cell holds now. The instruction
		// reads and writes the frame's registers, as the interpreter's
		// does: the cells open on them again first, holding what they
		// hold, as Go has them before it runs the frame at an exit
		// (jitRegReopenCells) -- read from the register, a let of a loop's
		// turn had been the one the frame held when native code entered.
		r.jitRegReopenCells(f, e, win, ctx, true)
	}
	if verifyWindows && !compact {
		kept = slotBits(r.stack[win : win+e.p.Regs])
	}
	// The registers it reads, up to four, the one it writes, and the one
	// the handler in force is given what it throws in.
	var regs [6]int
	var saved [6]Value
	n := 0
	for i := 0; i <= argc+1; i++ {
		reg := dest
		switch {
		case i < argc:
			reg = ops[i]
		case i > argc:
			if h == nil {
				continue
			}
			reg = int(h.Reg)
		}
		if reg < 0 || compact || own && e.p.IsCaptured(reg) || slices.Contains(regs[:n], reg) {
			continue
		}
		regs[n], saved[n] = reg, r.stack[win+reg]
		n++
	}
	// They go back to the window below, whatever they are, past the
	// collections of what the instruction runs, which find them on the
	// goroutine's stack: a handle would be wrong, since a slot the frame has
	// not written may hold the bits of a number, no reference though they have
	// one's tag (traceActiveStack).
	for i := range argc {
		if reg := ops[i]; compact || !own || !e.p.IsCaptured(reg) {
			r.stack[win+reg] = jitGoArg(ctx, i)
		}
	}
	if reg, ok := regOwnedDest(regAt(c.code, rpc)); ok && reg == dest && !slices.Contains(ops[:argc], reg) {
		// An operator that gives back the BigInt its destination held
		// (regOwnedDest), which native code keeps where the frame does
		// not show it: given nothing, as a frame Go makes at an exit
		// (jitRegOwnedDead).
		r.stack[win+reg] = Undefined
	}
	s.goCalls++
	r.noteRegGoCall(run.e, rpc, regAt(c.code, rpc), true, Value(0))
	last, shared := s.ssaCtx, s.ssaSharedGen
	base := f.base
	if compact {
		// The frame's window the scratch window while the instruction
		// runs (regWhole runs it on the frame's).
		f.base = win + int(c.locals)
	}
	if verifyWindows && compact {
		r.checkCompactSlots(c, rpc, run.wb+e.p.ParamBase+e.p.Params, kept)
		r.checkCompactCells(unsafe.Pointer(&r.stack[run.wb+e.p.ParamBase+e.p.Params]), unsafe.Pointer(&r.stack[win]))
	}
	next, _, err := r.regWhole(f, c, win, rpc)
	if compact {
		f.base = base
		r.stackTop = top
	}
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	var v, thrown Value
	if dest >= 0 {
		v = r.stack[win+dest]
	}
	if h != nil {
		thrown = r.stack[win+int(h.Reg)]
	}
	// The registers as the code found them, whether it goes on or leaves:
	// it reads a value it was entered with again from the register that
	// held it, for a copy of the value too, and so do an exit's records
	// and what the handler's continuation writes. What the instruction
	// wrote goes on in v and thrown.
	for i := range n {
		r.stack[win+regs[i]] = saved[i]
	}
	if verifyWindows && !compact {
		r.checkWholeSlots(c, e, rpc, win, own, kept)
	}
	done := false
	if w := regAt(c.code, rpc); step && err == nil && next != after && next == rpc+1+int(w.SC()) {
		// Done: the loop's end is next, its register as it was.
		v, done = uninitialized, true
	}
	if branch && err == nil && (next == after || next == target) {
		// Taken where the comparison holds for == and <, where it does
		// not for != and a negated one (the branch's When).
		v, done = Bool((next == target) == in.When), next == target
	}
	if err == nil && h != nil && next == int(h.To) && !done && r.jitRegCaughtValue(ctx, run, idx, rpc, thrown) {
		// Caught by the frame's handler, which native code goes on at
		// (jitRegCaughtValue).
		return false
	}
	if err != nil || next != after && !done || r.stopped != nil || e.invalid || run.leave {
		// Left at the call's exit, whose records write the frame as it was
		// before the instruction: then the register it wrote, or the
		// handler's that took what it threw.
		p := jitGoPending{set: true, pc: rpc, ctx: idx, whole: true, next: next, err: err, reg: -1}
		switch {
		case err != nil:
		case h != nil && next == int(h.To):
			p.reg, p.v = int(h.Reg), thrown
		case done, branch:
			// The loop's end, or a branch's target or the instruction
			// after it, nothing written.
		default:
			p.reg, p.v = dest, v
		}
		s.regPending = p
		s.wholeLeft++
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitSweepNote tells a test that asked (jitTestConfig's sweepNote) where a
// sweep of the stack's stale slots begins to clear (sweepStaleSlots).
func (r *Runtime) jitSweepNote(sp int) {
	if n := r.jitTest.sweepNote; n != nil {
		n(r, sp)
	}
}

// jitRegCompareMade makes, for native code, the comparison of a branch Go
// compares whole (abi.GoCallCompare, jitCompareGo) at register pc rpc of
// run's frame, w, of its two operands in ctx's GoArgs, by its operator
// (ssa.CallSite's Operator): with the frame, its pc past the branch, as
// the interpreter's slow function compares (rsCompare), an operand's
// conversion -- its valueOf, its toString -- run as any call's, and the
// boolean to the call's keep cell. The registers are not read nor written,
// nor the cells opened on them, as jitRegWhole's running of the register
// instruction needs: what runs reads a captured binding from its cell as
// any callee does, and the code reads its own back after the call
// (ssa's reloadAfterCall). A throw the frame's handler takes goes there as
// regCatch sends it, natively where the call has a continuation for it
// (jitRegCaughtValue). What does not go on -- a throw, the runtime
// stopped, the code found invalid -- Go finishes at the exit the code then
// takes (regPending, regFinishWhole): the error thrown or the handler's
// register given it, or the branch's target or the instruction after it,
// the comparison not made again.
//
// Where the native routine began the comparison (jitCompare) and left it to
// Go after an operand's valueOf (jitState's cmpResume), it goes on with
// that answer in place of the operand's conversion (jitCmpApply). Else, of
// an object operand, it learns first what the routine's comparisons after
// it need (jitCmpLearn).
func (r *Runtime) jitRegCompareMade(ctx *abi.Context, idx int, run jitRegRun, rpc int, w bytecode.RInstr) bool {
	s := r.jit
	f := run.f
	a, b := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
	op := jitCompareOp(ir.Operator(ctx.GoOp >> abi.GoOpIndexShift))
	after := -1
	if p := s.jitCmpTaken(); p.set {
		a, b, after = jitCmpApply(a, b, p)
	} else if a.IsObject() || b.IsObject() {
		r.jitCmpLearn(ctx, idx, &run, op, a, b)
	}
	s.goCalls++
	r.noteRegGoCall(run.e, rpc, w, true, Value(0))
	f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	res, err := r.jitCompareOps(op, a, b, after)
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	return r.jitRegCompareDone(ctx, idx, run, rpc, w, a, b, res, err)
}

// jitRegCompareDone is the end of a comparison Go made for native code of
// a and b, at register pc rpc of run's frame, w, with its answer res or
// what it threw, err (jitRegCompareMade, jitInCompared): the boolean to
// the call's keep cell, or a throw to the frame's handler, or what does
// not go on left to the exit the code then takes.
func (r *Runtime) jitRegCompareDone(ctx *abi.Context, idx int, run jitRegRun, rpc int, w bytecode.RInstr, a, b Value, res bool, err error) bool {
	s := r.jit
	c := run.c
	if err == nil && r.jitOn() && b.IsBigInt() {
		// A comparison's, of the operands, as rsCompare marks it.
		r.regBigOf(c, rpc, a, b, a)
	}
	if th, ok := err.(*Thrown); ok {
		if h := c.rc.HandlerAt(rpc); h != nil {
			// Thrown to the frame's handler, as regCatch gives it: native
			// code goes on at the handler itself where it can
			// (jitRegCaughtValue), the exit there otherwise, the value in
			// the handler's register.
			if r.jitRegCaughtValue(ctx, &run, idx, rpc, th.Value) {
				return false
			}
			s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, whole: true, next: int(h.To), reg: int(h.Reg), v: th.Value}
			s.wholeLeft++
			return false
		}
	}
	if err != nil || r.stopped != nil || run.e == nil || run.e.invalid || run.leave {
		// Left at the call's exit: the error, or where the branch goes on.
		s.regPending = jitComparePending(w, rpc, idx, res, err)
		s.wholeLeft++
		return false
	}
	*jitGoKept(ctx) = Bool(res)
	return true
}

// jitComparePending is what the exit of a comparison native code called Go
// or the handlers for, w at register pc rpc of the level in context idx,
// finishes it with: err, or where the branch goes on for its answer res --
// its target where its register instruction jumps, which is where the
// comparison does not hold for a negated one (regJumpCmp).
func jitComparePending(w bytecode.RInstr, rpc, idx int, res bool, err error) jitGoPending {
	next := rpc + 1
	if err == nil && res != regJumpCmp[w.Op()].not {
		next = rpc + 1 + int(w.SC())
	}
	return jitGoPending{set: true, pc: rpc, ctx: idx, whole: true, next: next, err: err, reg: -1}
}

// jitRegCaught reports whether err, which the call of Go ctx makes at
// register pc rpc of run's frame threw, goes to the frame's handler in
// native code (jitRegCaughtValue): a throw the handler in force there
// takes, as regCatch takes it.
func (r *Runtime) jitRegCaught(ctx *abi.Context, run *jitRegRun, idx, rpc int, err error) bool {
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkThrow)
	}
	th, ok := err.(*Thrown)
	if ok && rpc < len(run.c.rc.Code) && run.c.rc.HandlerAt(rpc) != nil && r.jitRegCaughtValue(ctx, run, idx, rpc, th.Value) {
		r.releaseCaught(th)
		return true
	}
	return false
}

// jitRegCaughtValue reports whether native code takes v, what the call of
// Go ctx makes at register pc rpc of run's frame threw, at the frame's
// handler in force there itself, never leaving (abi.GoCallState's Catch):
// where the call has a continuation there (mir's catchStub) and nothing
// else has the code leave -- the runtime stopped, the code found invalid,
// the run judged to leave, a compile due at the call, a debugger. Then v
// is the call's keep cell's and ctx's status abi.GoCaught: the
// continuation writes the frame as it was at the call, gives the handler's
// register v, as regCatch gives it, and goes on at the handler's entry, as
// V8's optimized code goes on at the handler its handler table names. The
// call then reports that Go did not make it (its callers return false), so
// that the status is looked at only where Go did nothing (jitGoDirect,
// jitStubDone, jit's goCall): a call Go makes pays nothing for the
// continuation -- asked at every call's return, it had cost
// string_build1x's appends 6%. A throw from a call of Go had left native
// code, Go catching it at the exit and entering the code again at the
// handler; such runs, short, were judged slow, and the interpreter ran the
// function from then on.
func (r *Runtime) jitRegCaughtValue(ctx *abi.Context, run *jitRegRun, idx, rpc int, v Value) bool {
	if ctx.GoLast == 0 || r.stopped != nil || r.debug != nil || run.e == nil || run.e.invalid || run.leave {
		return false
	}
	st := (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&ctx.GoLast)))
	if st.Catch == 0 || st.Inline != 0 || r.jitRegCompileDueNow(run, idx) {
		return false
	}
	*jitGoKept(ctx) = v
	ctx.GoStatus = abi.GoCaught
	if life := run.e.life; life != nil {
		life.ssaStats.caught++
		if run.own == -1 {
			life.ssaStats.nestedCaught++
		}
	}
	return true
}

// jitRegOpMade makes, for native code, register code's instruction w at
// register pc rpc on its operands, the values the code passed
// (abi.Context's GoArgs), with run's frame: new_class's link of a class to
// its parent, which throws for one that is not a constructor, and
// copy_data_props's spread that jitRegFrameless did not make, which may run
// a getter, and iter_close's close of a cursor whose iterator's return
// method is the script's. An unmarked addition takes the same operands and records
// next instruction Go finishes at the exit native code then takes
// (regPending): a throw as a call's is (regFinishCall), to the frame's
// handler; past the instruction where the runtime stopped or the code was
// found invalid.
func (r *Runtime) jitRegOpMade(ctx *abi.Context, idx int, run *jitRegRun, rpc int, w bytecode.RInstr) bool {
	s := r.jit
	f := run.f
	argc := 2
	if w.Op() == bytecode.RIterClose {
		argc = 1
	}
	if run.e == nil || int(ctx.GoOp>>abi.GoOpArgcShift&0xff) != argc {
		return false
	}
	a, b := jitGoArg(ctx, 0), Undefined
	if argc == 2 {
		b = jitGoArg(ctx, 1)
	}
	f.pc = uint32(rpc) + 1
	s.goCalls++
	r.noteRegGoCall(run.e, rpc, w, true, Value(0))
	last, shared := s.ssaCtx, s.ssaSharedGen
	var err error
	if w.Op() == bytecode.RNewClass {
		err = r.linkClass(a, b)
	} else if w.Op() == bytecode.RIterClose {
		method := r.jitIterReturn(a)
		err = r.closeCursor(a, r.cursorOf(a))
		if err == nil && method.IsObject() && !run.e.invalid {
			r.jitRegCallSeen(f, run.c, run.e, rpc, method)
		}
	} else if a.IsObject() && !b.IsNullish() {
		t := a.Object()
		from, n := r.objShape(t), int(r.objValn(t))
		if err = r.copyDataProps(t, b); err == nil && b.IsObject() && r.objClass(t) == ClassObject && r.jitCopyPlain(b.Object()) {
			// One refused for the code it would have broken
			// (jitApartBreaks), made without a frame from the next on.
			r.jitCopyLearn(t, b.Object(), from, n)
		}
	}
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	if err != nil {
		// Thrown: to the frame's handler, as a call's throw goes
		// (regFinishCall's regCatch).
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, err: err}
		return false
	}
	if r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(run, idx) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, whole: true, next: rpc + 1, reg: -1, v: Undefined, due: r.jitLeftForDue(run, nil)}
		s.wholeLeft++
		return false
	}
	*jitGoKept(ctx) = Undefined
	return true
}

// jitRegDefineMade defines a class's field, or a private one, for native
// code whose site has no layout for the object, as the interpreter does
// (siteDefine). A site whose cache takes a layout the code lacks has the
// code compiled again for it, and left once that is due, as a read's or a
// write's Go makes is.
func (r *Runtime) jitRegDefineMade(ctx *abi.Context, idx int, run *jitRegRun, rpc int, w bytecode.RInstr) bool {
	s, f := r.jit, run.f
	f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	s.goCalls++
	r.noteRegGoCall(run.e, rpc, w, false, Undefined)
	x := regKeyedSite(run.c, f.cl, rpc)
	fills := x.fills
	err := r.regDefineClassField(f.cl, x, Atom(ctx.GoOp>>abi.GoOpIndexShift), jitGoArg(ctx, 0), jitGoArg(ctx, 1), w.Op() == bytecode.RDefinePrivate)
	if x.fills != fills && !jitCacheMegamorphic(x) && !run.e.invalid {
		r.jitRegReopt(f.cl, run.e)
	}
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	if err != nil && r.jitRegCaught(ctx, run, idx, rpc, err) {
		return false
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave ||
		run.e.life != nil && (run.e.life.reopt || len(s.regPendingJobs) != 0) &&
			r.jitRegCompileDueNow(run, idx) && (run.own >= 0 || !s.regCodeBelowIn(run.e, run.root, idx)) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, err: err, due: r.jitLeftForDue(run, err)}
		return false
	}
	*jitGoKept(ctx) = Undefined
	return true
}

// jitRegSuperMade is the call of Go native code made from a derived
// constructor's register code makes at its super_call, w, at register pc
// rpc (ssa.CallSite's Super, GoCall), on run's frame -- the run's own, or a
// level's Go made (jitRegPushLevel): its operands the this slot, the
// binding, and the arguments; the parent constructed by superCall, which
// binds the frame's this, the this it bound the result, and the context's
// This, which a native super() binds. The parent it constructed with is
// learned (jitRegSuperSeen). What a super() that found this bound threw
// goes to the frame's handler in native code (jitRegCaught): this is as it
// was. What another threw, for which no this was bound, what no handler
// takes there, and that after which the code is invalid, Go finishes at
// the exit native code then takes (regPending).
func (r *Runtime) jitRegSuperMade(ctx *abi.Context, idx int, run jitRegRun, rpc int, w bytecode.RInstr) bool {
	s := r.jit
	f, c := run.f, run.c
	argc := int(w.B())
	if int(ctx.GoOp>>abi.GoOpArgcShift&0xff) != argc || f.thisRef == nil || f.callee == 0 || f.cl.fn.Kind != bytecode.KindDerivedConstructor {
		return false
	}
	r.jitBindThis(f, ctx)
	if this := jitGoArg(ctx, 0); !this.IsUninitialized() && !f.thisRef.init {
		// Bound by a super() native code made, which this one finds bound.
		f.this, f.thisRef.value, f.thisRef.init = this, this, true
	}
	bound := f.thisRef.init
	r.jitRegSuperSeen(f, c, run.e, rpc)
	// The arguments past the frame's registers, where a call of the
	// interpreter's has them in them: no callee keeps the slice it is given.
	top := r.stackTop
	end := top + argc
	if !r.stackRoom(end) {
		return false
	}
	for i := range argc {
		r.stack[top+i] = jitGoArg(ctx, 1+i)
	}
	r.stackTop, r.stackHigh = end, max(r.stackHigh, end)
	f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	s.goCalls++
	r.noteRegGoCall(run.e, rpc, w, false, Value(0))
	err := r.jitSuperCall(f, r.stack[top:end:end])
	jitClearArgs(r.stack, top, end)
	r.stackTop = top
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	if err != nil && bound && r.jitRegCaught(ctx, &run, idx, rpc, err) {
		return false
	}
	v := f.this
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(&run, idx) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(&run, err)}
		return false
	}
	r.jitSetHeaderValue(ctx, abi.LevelThisNum, v)
	*jitGoKept(ctx) = v
	return true
}

// regFinishWhole finishes, on the registers of a window at wb, an
// instruction Go ran whole for native code (jitRegWhole) that did not go
// on natively, as p says: the register it wrote written over what the
// exit's records wrote, or its exception, which no handler of the frame's
// took, thrown. It reports as regWhole does.
func (r *Runtime) regFinishWhole(wb int, p jitGoPending) (next int, ok bool, _ error) {
	if p.err != nil {
		return 0, true, p.err
	}
	if p.post {
		r.stack[wb+p.oldReg] = p.old
	}
	if p.reg >= 0 {
		r.stack[wb+p.reg] = p.v
	}
	return p.next, true, nil
}

// jitRegPropertyMade makes, for native code, the property read or write w
// of f's register code, of key, on obj -- of val, a write -- as the
// interpreter makes it, through the site's cache: a getter or a setter is
// called, with obj as its this. A write's result is undefined.
//
// A fill of the site's cache is noted (regFilled) after each of the three
// calls given the cache, which alone fill it -- setPropCached, cachedProp
// and cachedGet -- whether they return or throw. plainOwn, setValueProp
// and getValueProp are given no cache: what a getter or setter they call
// fills, running this code again, is for the code that fills it to note.
func (r *Runtime) jitRegPropertyMade(f *frame, w bytecode.RInstr, key Atom, obj, val Value) (Value, error) {
	var c *propCache
	if site := int(w.C()); site < len(f.cl.ic) {
		c = &f.cl.ic[site]
	}
	if w.Op() == bytecode.RSetProp {
		if obj.IsObject() && c != nil {
			learns := r.jitLearnsNow()
			err := r.setPropCached(c, obj.Object(), key, val, f.cl.fn.Strict)
			r.regFilled(f.cl, learns)
			return Undefined, err
		}
		return Undefined, r.setValueProp(obj, key, val, f.cl.fn.Strict)
	}
	if obj.IsObject() && c != nil {
		o := obj.Object()
		if v, ok := r.plainOwn(o, key); ok {
			return v, nil
		}
		if op := w.Op(); op == bytecode.RGetMethod || op == bytecode.RGetMethodW {
			// A method's read, as the interpreter's (regGetMethod), by
			// cachedProp, whose entries are data: cachedGet fills the cache
			// with a getter's entry, which the interpreter's get_method_w
			// then took for the method itself -- the getter's pair, called:
			// "object is not a function".
			learns := r.jitLearnsNow()
			v, ok := r.cachedProp(c, o, key)
			r.regFilled(f.cl, learns)
			if ok {
				return v, nil
			}
		} else {
			learns := r.jitLearnsNow()
			v, ok, err := r.cachedGet(c, o, key)
			r.regFilled(f.cl, learns)
			if ok {
				return v, err
			}
		}
	}
	return r.getValueProp(obj, key)
}

// jitRegAccessorSeen asks, after Go made for f's native code the read or the
// write of recv's key, for code native callers may call of its getter or
// setter, written in script (jitRegKnownCallee) -- recv's own, which its
// site's cache c names where a prototype holds it and c is of recv's shape,
// and which is looked up otherwise: c holds one of those a site has met -- as
// a call's callee is asked for: the read's native call of it
// (ssa.AccessorSite's Call) is Go's while its link has no code, and its runs
// by Go, which run it in the interpreter, count no native caller's. Only one
// a native call was compiled for, which made its link: a megamorphic site's
// misses, which Go reads, call no accessor natively.
func (r *Runtime) jitRegAccessorSeen(f *frame, c *propCache, recv Value, key Atom, write bool) {
	if !recv.IsObject() || key.IsIndex() {
		return
	}
	o := recv.Object()
	if c.shape != noShape && r.objShape(o) == c.shape {
		if fn := r.jitCacheAccessorUp(c, write); fn != 0 {
			r.jitRegKnownAccessor(f, fn)
			return
		}
	}
	for range jitAddDepth + 1 {
		if !shapeClass(r.objClass(o)) || r.objSynthesizes(o, key) {
			return
		}
		if i := r.objFindOwn(o, key); i >= 0 {
			if int(i) >= int(r.objValn(o)) {
				return
			}
			pair := r.objVals(o)[i].accessorPair()
			if pair == 0 {
				return
			}
			fn := r.accessorGetter(pair)
			if write {
				fn = r.accessorSetter(pair)
			}
			if fn != 0 {
				r.jitRegKnownAccessor(f, fn)
			}
			return
		}
		if o = r.objProto(o); o == 0 {
			return
		}
	}
}

// jitRegKnownAccessor asks for code native callers may call of fn, a
// getter or setter written in script that f's code calls natively (its
// link made by the native call compiled for it), as a call's callee is
// asked for (jitRegKnownCallee).
func (r *Runtime) jitRegKnownAccessor(f *frame, fn Object) {
	if fd := r.objFn(fn); fd != nil && fd.closure != nil && fd.closure.reg != nil && fd.native == nil && r.jit.regLinks[r.jitRegKeyOf(fd.closure)] != nil {
		r.jitRegKnownCallee(fn, fd.closure, f.cl, -1)
		r.jitState().regLinkIfCached(fd.closure)
	}
}

// jitRegIterMade makes a destructuring's step or rest element, at register
// pc rpc of run's frame, of the cursor native code passed, as the
// interpreter's iter_step and iter_rest do (regIterStep, regIterRest): the
// cursor's next value, undefined once it is done, or the array of what it
// has left, to the call's keep cell. It had run the instruction whole
// (jitRegWhole), its registers saved and put back, and a step of a cursor
// native code makes none of (abi.GoCallFill) had left native code. What the
// iterator's next throws, and what else does not go on after the call, Go
// finishes at the call's exit (regPending, regFinishCall), as a getter's.
func (r *Runtime) jitRegIterMade(ctx *abi.Context, idx int, run jitRegRun, rpc int, w bytecode.RInstr) bool {
	s := r.jit
	f := run.f
	f.pc = uint32(rpc) + 1
	last, shared := s.ssaCtx, s.ssaSharedGen
	s.goCalls++
	r.noteRegGoCall(run.e, rpc, w, false, Value(0))
	var v Value
	var err error
	if w.Op() == bytecode.RIterRest {
		v, err = r.iterRest(jitGoArg(ctx, 0))
	} else {
		// A step's over a generator native code may resume once compiled
		// again, as a loop's is (jitRegGenStepSeen).
		r.jitRegGenStepSeen(f, run.e, rpc, jitGoArg(ctx, 0))
		if st := r.cursorOf(jitGoArg(ctx, 0)); st != nil && !st.done && st.arr == 0 && !st.forIn && r.jitScriptNext(st) {
			// As a loop's step (jitRegStepMade): its next learned.
			res, cerr := r.regCall(st.next, st.iter, nil)
			if cerr == nil && r.stopped == nil {
				r.jitRegStepNextSeen(f, run.c, run.e, rpc, st, res)
			}
			v, err = r.jitRegStepAnswer(w.Op(), st, res, cerr)
		} else {
			v, err = r.iterStep(jitGoArg(ctx, 0))
		}
	}
	s.ssaCtx = last
	if s.ssaSharedGen != shared {
		r.jitShareContexts(idx, f)
	}
	if err != nil || r.stopped != nil || run.e.invalid || run.leave || r.jitRegCompileDueNow(&run, idx) {
		s.regPending = jitGoPending{set: true, pc: rpc, ctx: idx, v: v, err: err, due: r.jitLeftForDue(&run, err)}
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// regFinishCall finishes, on f's registers, a window at wb, the call at
// register pc rpc of c that Go made for native code (jitRegGoCall) with v
// or err as its answer, as rhCallW finishes one: its value to its register,
// its exception to the frame's handlers (regCatch). It reports as regWhole
// does. Each operation whose call may be pending is named in its switch, by
// the register its value goes to (TestJITFinishCallOps).
func (r *Runtime) regFinishCall(f *frame, c *regCode, wb, rpc int, v Value, err error) (next int, ok bool, _ error) {
	w := regAt(c.code, rpc)
	k := regKept{pc: rpc + 1}
	if err == nil {
		dest := int(w.B())
		switch w.Op() {
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RNewW, bytecode.RCallSpread, bytecode.RLit:
			// R[B]'s: a call's, whose R[A] is its window. regexp_lit's
			// is its method's call's.
		case bytecode.RInstanceOf, bytecode.RInstanceOfNext, bytecode.RTypeof, bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetPrivate, bytecode.RApplyArgs,
			bytecode.RGetIndex, bytecode.RIterStep, bytecode.RIterRest, bytecode.RForOfStart:
			// R[A]'s: a getter's, called for get_prop (an accessor
			// inlined, jitRegInlined) or for get_index by the key its
			// site met (jitKeyedAccessorSeen), whose R[B] is the object it
			// read; typeof's and instanceof's; a destructuring's
			// step's and rest's (jitRegIterMade); and a for...of's cursor.
			dest = int(w.A())
		case bytecode.RGetMethodW:
			// R[A]'s, and the receiver to R[A+1], as get_method_w puts
			// them.
			dest = int(w.A())
			r.stack[wb+dest+1] = r.stack[wb+int(w.B())]
		case bytecode.RSetProp, bytecode.RSetPrivate, bytecode.RAddProp, bytecode.RAddPropI, bytecode.RDefineField, bytecode.RDefinePrivate,
			bytecode.RIterClose:
			// A setter's result, or a return method's, dropped; a field
			// defined has none.
			return k.pc, true, nil
		case bytecode.RIterNext:
			// A loop's step whose generator Go finished (jitRegGenDone):
			// done, the uninitialized value, to the loop's end, as
			// regIterNext goes there; its value to R[A] otherwise.
			if v.IsUninitialized() {
				return rpc + 1 + int(w.SC()), true, nil
			}
			dest = int(w.A())
		case bytecode.RSuperCall:
			// The parent a super() native code made returned what Go
			// finished it with (jitRegUnwind): the frame's this bound to
			// it if an object, else to the instance (jitSuperBound) --
			// bound already where Go made the super() -- R[A]'s, and a
			// derived constructor's register 1's, as super_call writes
			// them.
			v = jitSuperBound(f, v)
			dest = int(w.A())
			if f.cl.fn.Kind == bytecode.KindDerivedConstructor {
				r.stack[wb+1] = v
			}
		default:
			if verifyShapes {
				panic(fmt.Sprintf("vm: %v's pending answer has no register", w.Op()))
			}
		}
		r.stack[wb+dest] = v
		return k.pc, true, nil
	}
	h := r.regCatch(f, c, &k, regWindow(r.stack, wb), err)
	if h < 0 {
		return 0, true, err
	}
	return h, true, nil
}

// RegNativeResult is how a call's native run went (RegNativeCall).
type RegNativeResult struct {
	// Value and Err are what the call answered.
	Value Value
	Err   error
	// Skipped says why the call was made as an ordinary call: no register
	// frame, a refusal, no memory for the code.
	Skipped string
	// Compiled says the code was compiled for this call; Entered, at
	// which register pc native code was first entered, -1 for none;
	// OSR that it was a loop's header the evaluator had reached.
	Compiled bool
	Entered  int
	OSR      bool
}

// RegNativeStats are the runtime's counts of what native code made from
// register code did, for tests: its exits by kind, the invocations the
// interpreter finished, the records Go applied, the objects it made.
type RegNativeStats struct {
	Entries, Hosts, Guards, Polls, Interpreted, Records, Materialized uint64
	// GoCalls counts the calls of Go native code made that ran script, a
	// call's on the register frame among them (jitRegGoCall).
	GoCalls uint64
	// Unwound counts the native calls' callees Go finished after one of
	// them left native code (jitRegUnwind), and Resumed the native callers
	// that went on natively after such a callee.
	Unwound, Resumed uint64
	// HostOps is Hosts by the register instruction Go ran whole.
	HostOps map[string]uint64
	// GoCallOps is the calls of Go native code made that may run script,
	// by the register instruction and what it called -- a built-in by its
	// name, a function as "function" or, where it had code native callers
	// may call, "function with code" -- counted while the runtime reports
	// (SetJITReport); " it learned" follows where the code was compiled with
	// a callee of the same function's code at that instruction and called
	// Go all the same (jitRegCompiledWith), and LearnedGoCalls is their sum.
	GoCallOps      map[string]uint64
	LearnedGoCalls uint64
	// WholeLeft counts the instructions Go ran whole for native code,
	// called from it, that it finished at an exit (jitRegWhole).
	WholeLeft uint64
	// TailsGiven counts the frames Go entered code with that native code
	// gave to another function's code by a call in tail position.
	TailsGiven uint64
	// NestedGoCalls counts the calls of Go from native callees' code
	// (jitRegGoCallNested); Levels the levels of native calls whose code
	// Go found and pinned (jitRegLevelAt) -- a call's calling level, and
	// every level it unwinds -- and LevelsMade the times Go made the
	// frames of levels a call of Go had put off, one of them read
	// (jitRegMakeLazy), of LevelsPutOff the calls put off in all.
	NestedGoCalls, Levels, LevelsMade, LevelsPutOff uint64
	// Ended is Interpreted by why the run ended in the interpreter, the
	// register instruction it left at and its function, counted while
	// the runtime reports (SetJITReport).
	Ended map[string]uint64
	// PlainWrites counts the property writes Go made for native code
	// without a frame (jitGoCallPlain): a megamorphic site's misses.
	PlainWrites uint64
	// InlineRefused counts the calls the code placed asked to inline and
	// did not, by why (ssa.InlineRefusal), and InlineRefusedIn by why and
	// the function compiled, "why\tscript:line name", counted while the
	// runtime reports (SetJITReport).
	InlineRefused, InlineRefusedIn map[string]uint64
	// LearnedPrunes counts the prunes of what functions' calls learned of
	// targets that died or were learned again by their code (jitEntry's
	// pruneTargets), and LearnedPruneSteps the entries the prunes walked:
	// one prune a cycle of the collector, or a change of what was learned.
	LearnedPrunes, LearnedPruneSteps uint64
	// BuiltinFramesPutOff counts the built-ins' frames calls of Go from
	// native code put off (jitLazyNative), and BuiltinFramesMade those of
	// them made because a frame at or below them was read.
	BuiltinFramesPutOff, BuiltinFramesMade uint64
	// ElementsUnlearned counts the exits of element accesses that left a
	// function's second code, or a later one, often and were asked for
	// what to learn with nothing learned: what leaves for good
	// (jitRegOddKeySeen).
	ElementsUnlearned uint64
}

// RegNativeStats reports r's counts (RegNativeStats); zero before any.
func (r *Runtime) RegNativeStats() RegNativeStats {
	s := r.jit
	if s == nil {
		return RegNativeStats{}
	}
	return RegNativeStats{LearnedGoCalls: s.regLearnedCalls, Entries: s.ssaEntries, Hosts: s.hosts, Guards: s.guards, Polls: s.budgets,
		Interpreted: s.interpreted, Records: s.ssaRecords, Materialized: s.materialized, GoCalls: s.goCalls,
		Unwound: s.unwound, Resumed: s.resumed, HostOps: s.regHostCounts(), WholeLeft: s.wholeLeft,
		TailsGiven: s.tailsGiven, GoCallOps: s.regGoOpsByName(), NestedGoCalls: s.regNestedCalls, Levels: s.regLevelsFound, LevelsMade: s.regLazyMade, LevelsPutOff: s.regLazyLevelsPut,
		Ended: maps.Clone(s.regEnded), PlainWrites: s.plainWrites,
		InlineRefused: maps.Clone(s.inlineRefused), InlineRefusedIn: maps.Clone(s.inlineRefusedIn),
		LearnedPrunes: s.learnedPrunes, LearnedPruneSteps: s.learnedPruneSteps,
		BuiltinFramesPutOff: s.lazyNativeCalls, BuiltinFramesMade: s.lazyNativeMade,
		ElementsUnlearned: s.elemsUnlearned}
}

// jitRegGoKey is what a call of Go register code made made
// (RegNativeStats' GoCallOps): the register instruction and, for a call,
// what it called.
type jitRegGoKey struct {
	op     bytecode.ROp
	whole  bool
	callee string
}

// noteRegGoCall counts, while s reports, a call of Go of register
// instruction w, at register pc rpc of e's code, that made what k says,
// callee the function a call called.
func (r *Runtime) noteRegGoCall(e *jitRegEntry, rpc int, w bytecode.RInstr, whole bool, callee Value) {
	s := r.jit
	if !s.reporting {
		return
	}
	k := jitRegGoKey{op: w.Op(), whole: whole}
	if callee.IsObject() {
		switch fd := r.objFn(callee.Object()); {
		case fd == nil:
			k.callee = "object"
		case fd.native != nil:
			k.callee = fd.name.text()
			if k.callee == "" {
				k.callee = "built-in"
			}
		case fd.closure != nil && !fd.bound && r.jitRegHas(fd.closure):
			k.callee = "function with code"
		case fd.closure != nil && !fd.bound:
			k.callee = "function"
		default:
			k.callee = "bound"
		}
		if r.jitRegCompiledWith(e, rpc, callee.Object()) {
			// The code was compiled with a callee of the same function's
			// code at the instruction, and called Go all the same.
			s.regLearnedCalls++
			k.callee += " it learned"
		}
	}
	if s.regGoOps == nil {
		s.regGoOps = map[jitRegGoKey]uint64{}
	}
	s.regGoOps[k]++
}

// regGoOpsByName is regGoOps by a name of each key.
func (s *jitState) regGoOpsByName() map[string]uint64 {
	if len(s.regGoOps) == 0 {
		return nil
	}
	m := make(map[string]uint64, len(s.regGoOps))
	for k, n := range s.regGoOps {
		name := k.op.String()
		if k.whole {
			name = "whole " + name
		}
		if k.callee != "" {
			name += "->" + k.callee
		}
		m[name] += n
	}
	return m
}

// jitRegCompiledWith reports whether e's code was compiled with a callee
// learned at register pc rpc of function o's code, whatever closure of it
// was learned. A call of Go of one is a call the learning was to make
// native: a few are a callee with no code yet, or arguments the site does
// not take; one at every call is a site that misses what it learned, as a
// for...of's step did that knew its iterator's next by the first closure it
// met, each iterator having its own.
func (r *Runtime) jitRegCompiledWith(e *jitRegEntry, rpc int, o Object) bool {
	fd := r.objFn(o)
	if e == nil || e.life == nil || fd == nil || fd.closure == nil {
		return false
	}
	calls := e.life.nativeCalls
	for i := range calls[:min(e.learnedCalls, len(calls))] {
		if x := &calls[i]; int(x.pc) == rpc && x.cl.fn == uintptr(unsafe.Pointer(fd.closure.fn)) {
			return true
		}
	}
	return false
}

// noteRegHost counts a host exit at register pc rpc of c by its register
// instruction (RegNativeStats' HostOps).
func (s *jitState) noteRegHost(c *regCode, rpc int) {
	if rpc < 0 || rpc >= len(c.rc.Code) {
		return
	}
	if op := regAt(c.code, rpc).Op(); op < bytecode.ROpCount {
		s.regHostOps[op]++
	}
}

// regHostCounts are the host exits noteRegHost counted, by the register
// instruction's name.
func (s *jitState) regHostCounts() map[string]uint64 {
	m := map[string]uint64{}
	for op, n := range s.regHostOps {
		if n != 0 {
			m[bytecode.ROp(op).String()] += n
		}
	}
	return m
}

// noteRegEnded counts, while s reports, a run of register code c that
// ended in the interpreter at register pc rpc, for why regEndWhy says.
func (s *jitState) noteRegEnded(c *regCode, rpc int) {
	why := s.regEndWhy
	s.regEndWhy = ""
	if why == "" {
		why = "left"
	}
	op := "?"
	if rpc >= 0 && rpc < len(c.rc.Code) {
		op = regAt(c.code, rpc).Op().String()
	}
	k := why + " at " + op + " in " + jitFunctionOf(c.fn).Name
	if s.regEnded == nil {
		s.regEnded = map[string]uint64{}
	}
	s.regEnded[k]++
}

// RegNativeCall calls fn, a function of r's, with args, as a call from Go
// does, its frame run by native code compiled from its register code at
// its first call (jitRegFor) -- from its start, or, if osr, by on-stack
// replacement at the first loop header the evaluator reaches a second
// time, the frame run by the evaluator with the VM until then, as
// RegLowerCall runs it -- its exits going on in the register frame
// (jitRegRun). For tests, which compare it with an ordinary call.
func (r *Runtime) RegNativeCall(fnv Value, args []Value, osr bool) RegNativeResult {
	defer r.hostLeave(r.hostEnter())
	var o Object
	var fd *funcData
	if fnv.IsObject() {
		o = fnv.Object()
		fd = r.objFn(o)
	}
	var c *regCode
	if fd != nil && fd.closure != nil && !fd.bound && fd.extra == nil && fd.closure.realm == r.Realm {
		if c = fd.closure.reg; c == nil {
			c = r.regOf(fd.closure)
		}
	}
	plain := func(why string) RegNativeResult {
		v, err := r.Call(fnv, Undefined, args)
		return RegNativeResult{Value: v, Err: err, Skipped: why, Entered: -1}
	}
	if !r.jitEnabled {
		return plain("no JIT")
	}
	if c == nil || !c.wide || c.suspends || fd.arrow || c.leaf != 0 {
		return plain("no register frame")
	}
	cl := fd.closure
	var compiled bool
	if r.jit == nil || r.jit.regCache[r.jitRegKeyOf(cl)] == nil || r.jit.regCache[r.jitRegKeyOf(cl)].invalid {
		compiled = true
	}
	// Compiled here, on the spot: the call runs the code it asks for,
	// whatever the runtime's compiles in the background.
	bg, stressBg := r.jitBackground, r.jitStress.background
	r.jitBackground, r.jitStress.background = jitOnSpot, false
	e := r.jitRegFor(cl, c)
	r.jitBackground, r.jitStress.background = bg, stressBg
	switch {
	case e == nil:
		return plain("no room")
	case e.code == nil:
		return plain("refused: " + e.refusal)
	}
	this := Undefined
	if c.coerceThis {
		this = r.globalThis
	}
	base := r.stackTop
	if !r.stackRoom(base + int(c.numRegs) + e.scratch + e.pastWindow()) {
		return plain("no room")
	}
	m := min(int(c.params), len(args))
	window := r.stack[base : base+2+m : base+2+m]
	window[0] = Obj(o)
	window[1] = this
	copy(window[2:], args[:m])
	res := RegNativeResult{Compiled: compiled, Entered: -1}
	res.Value, res.Err = r.regLowerEnter(o, cl, c, base, m, args, func(f *frame) (Value, error) {
		if !osr || len(e.loops) == 0 && len(e.unentered) == 0 {
			res.Entered = 0
			return r.jitRegRun(f, c, e, base, 0)
		}
		// The code entered at a loop's header: e's, or the code for
		// on-stack replacement there, compiled on the spot if it has none.
		loopCode := func(at int) *jitRegEntry {
			if _, ok := e.loopEntry(at); ok {
				return e
			}
			if !slices.Contains(e.unentered, at) {
				return nil
			}
			if o := e.osrFor(at); o != nil {
				if o.code == nil {
					return nil
				}
				return o
			}
			bg, stressBg := r.jitBackground, r.jitStress.background
			r.jitBackground, r.jitStress.background = jitOnSpot, false
			o := r.jitRegCompile(cl, c, e.key, false, at, e)
			r.jitBackground, r.jitStress.background = bg, stressBg
			if o == nil {
				return nil
			}
			r.jit.regKeepOSR(cl, o)
			if _, ok := o.loopEntry(at); !ok || o.code == nil {
				return nil
			}
			return o
		}
		// The evaluator, the VM making what it does not, up to a loop
		// header the frame reaches a second time.
		p := e.p
		x := &regRunner{r: r, f: f, c: c, p: p, wb: base} // gcroot: what it names are the window's, and are taken from there again after each instruction
		slots := make([]ir.Value, p.Locals)
		x.load(slots)
		seen := map[uint32]bool{}
		pc := 0
		for {
			exit, err := p.EvaluateHost(slots, nil, x, pc, 1)
			switch {
			case err == errRegThrown:
				return Undefined, x.thrown
			case err != nil:
				return Undefined, err
			case exit.Kind == ir.Returned:
				return x.fromIR(exit.Value), nil
			}
			at := exit.State.PC
			x.store(slots)
			if exit.Kind != ir.BudgetExit {
				// Left for good: runReg from its pc.
				return r.runRegFor(f, c, int(at))
			}
			if _, ok := e.loopEntry(int(at)); ok || slices.Contains(e.unentered, int(at)) {
				if seen[at] {
					if oe := loopCode(int(at)); oe != nil {
						res.Entered, res.OSR = int(at), true
						r.jit.regGoOnRun = 2
						return r.jitRegRun(f, c, oe, base, int(at))
					}
				}
				seen[at] = true
			}
			pc = p.At(at)
			x.handles = x.handles[:0]
			x.load(slots)
		}
	})
	return res
}

// jitRegSelf is the word e's code names itself by in the context of a
// native call that runs it (ssa.Func's Self, abi.Context's Code): e's id,
// its index in the JIT's table of the entries that have code or are
// compiled (regSelves), taken for the compile (regSelfTake) and given back
// once its code is closed or the compile made none (regSelfFree). A small
// number, which every entry stores as an immediate in one instruction on
// amd64 -- an entry's address had been a load from the code's constants
// and a store at every native call -- and which the collector need not
// know of: the table holds the entry. What keeps the entry's code while a
// context names it, its Live abi.LiveCall: the cache (regCache), until it
// lets it go; then, the call under way, regRetired, where regClose keeps
// code dropped while its function has a native call under way (regInUse,
// regCalled: any context LiveCall of its function), until
// jitRegCloseRetired finds none. A context whose Live is not LiveCall may
// name an id given back, or taken again since: nothing reads its Code then
// (jitRegCodeNamed).
func jitRegSelf(e *jitRegEntry) uintptr {
	return uintptr(e.self)
}

// regSelfTake gives e an id, if it has none, for the compile of its code:
// one given back before, or the table's next (regSelves). The table is as
// long as the most entries that had code at once, a word each.
func (s *jitState) regSelfTake(e *jitRegEntry) uintptr {
	if e.self != 0 {
		return uintptr(e.self)
	}
	if len(s.regSelves) == 0 {
		// Id 0 is no code's (abi.Context's Code where Go runs the callee).
		s.regSelves = append(s.regSelves, nil)
	}
	if n := len(s.regSelfIdle); n != 0 {
		e.self = s.regSelfIdle[n-1]
		s.regSelfIdle = s.regSelfIdle[:n-1]
	} else {
		e.self = uint32(len(s.regSelves))
		s.regSelves = append(s.regSelves, nil)
	}
	s.regSelves[e.self] = e
	return uintptr(e.self)
}

// regSelfFree gives e's id back (regSelfTake), once no context running
// its code can name it: its code closed (regClose), or none made. Given
// back to s's table only if s's table holds it: code a released JIT left
// running (releaseJIT, from a call of Go under it) is closed by the
// runtime's next JIT state, whose table is another.
func (s *jitState) regSelfFree(e *jitRegEntry) {
	if e.self == 0 {
		return
	}
	if int(e.self) < len(s.regSelves) && s.regSelves[e.self] == e {
		s.regSelves[e.self] = nil
		s.regSelfIdle = append(s.regSelfIdle, e.self)
	}
	e.self = 0
}

// jitCallBack is the address of the word that says where the native call
// whose callee runs in context c returns to: the continuation of its
// caller's frame record, below where the level's frame begins (its Base):
// below the callee's window (mir's frameRecord), or, a generator's level a
// step resumed, whose registers are the generator's own values, below the
// room past the step's frame (mir's genFrame).
func (r *Runtime) jitCallBack(c *abi.Context) *uintptr {
	return r.jitRecordBack(jitLevelOf(c).Base())
}

// jitRecordBack is the address of the continuation of the frame record
// below the window at wb in the VM's stack.
func (r *Runtime) jitRecordBack(wb uint64) *uintptr {
	const vs = unsafe.Sizeof(Value(0))
	return (*uintptr)(unsafe.Add(unsafe.Pointer(&r.stack[0]), uintptr(wb)*vs-bytecode.RFrameRecRegs*vs))
}

// jitNoEntryRefused counts a compile refused for a native call whose
// callee may have no call entry at a call that may not call Go
// (mir.ErrNoCallEntry), err its refusal or another's: no register code
// makes such a call, and the package's tests panic at one (layoutStrict).
func (r *Runtime) jitNoEntryRefused(err error) {
	if !errors.Is(err, mir.ErrNoCallEntry) { // noscript: the compile's own
		return
	}
	r.jit.noEntryRefusals++
	if r.jitTest.layoutStrict {
		panic(fmt.Sprintf("vm: %v", err)) // noscript: the compile's own
	}
}

// jitRegCodeNamed is the code the native call in context c runs, as its
// entry named it (abi.Context's Code), or nil for none: nil too where c runs
// no native call (abi.LiveCall), whose Code nothing keeps: who asks of a
// level, which only a native call's context holds, asks jitRegLevelCode,
// to which that is a breach. A native call's
// context always names its code: every entry that makes a native call's
// frame stores its id (ssa.Func's Self, never 0), and an id names its entry
// until no context can name it (jitRegSelf). A context that names none --
// Code 0, an id given back, another function's -- is a breach of that rule,
// in which Go knows neither the level's function nor its code: counted
// (regUnnamed, reported beside the compiles), a panic in the package's
// tests (jitTestConfig's selfStrict), and answered with care elsewhere --
// every function called while it stands (jitRegLevelTops), every install
// waiting (regUnnamedLevel), a walk that gives frames ending there as at a
// level it does not know.
func (r *Runtime) jitRegCodeNamed(c *abi.Context) *jitRegEntry {
	if jitLevelOf(c).Live() != abi.LiveCall {
		return nil
	}
	id := c.CodeID()
	s := r.jit
	if id != 0 && id < uint64(len(s.regSelves)) {
		// The entry, if the closure its code keeps in the level's header is
		// its function's.
		if e := s.regSelves[id]; e != nil && e.code != nil {
			if p := jitHeaderIn(c, e.code.Frame(), abi.LevelClosure); p != nil {
				if cl := *(**closure)(unsafe.Pointer(p)); cl != nil && jitKeyIsFn(e.key, cl) {
					return e
				}
			}
		}
	}
	s.regUnnamed++
	if r.jitTest.selfStrict {
		panic(fmt.Sprintf("vm: a native call's context names code %d, which is no entry of its function's", id))
	}
	return nil
}

// jitRegLevelCode is jitRegCodeNamed of a context that holds a level of a
// run's native calls, as who asks knows it to: one not marked a native
// call's (abi.LiveCall) is a breach too, counted and answered as one whose
// Code names no entry, where jitRegCodeNamed, asked of any context, says
// nil and no more.
func (r *Runtime) jitRegLevelCode(c *abi.Context) *jitRegEntry {
	if live := jitLevelOf(c).Live(); live != abi.LiveCall {
		r.jit.regUnnamed++
		if r.jitTest.selfStrict {
			panic(fmt.Sprintf("vm: a level's context is marked %d, no native call's", live))
		}
		return nil
	}
	return r.jitRegCodeNamed(c)
}

// jitKeyIsFn reports whether k is a key of cl's function: by the weak
// pointer cl's template keeps of it (closureCode's jitRegKey), where it
// has made one, which is k's if, and only if, the two were made of one
// function, as weak pointers compare; by the function k's names
// otherwise. A weak pointer's Value takes the sweeper's count, which the
// threads of a process running many runtimes at once contend for: asked
// at every level a walk or a call of Go reads (jitCodeOf), it was a
// tenth of the JIT stress job's time in its largest tests.
func jitKeyIsFn(k jitKey, cl *closure) bool {
	if cc := cl.closureCode; cc != nil && cc.jitRegKey.Pointer != (weak.Pointer[bytecode.Function]{}) {
		return cc.jitRegKey.Pointer == k.Pointer
	}
	return k.Value() == cl.fn
}

// jitRegInlinedOf is how many bytes the code of cl's function now inlines
// (ssa.Func's InlinedSize), 0 where it has none: what a build inlining it
// prices it with besides its own size (ssa.InlineSite's Inlined).
func (r *Runtime) jitRegInlinedOf(cl *closure) int {
	if e := r.jitRegCodeNow(cl); e != nil && e.code != nil {
		return e.inlined
	}
	return 0
}

// jitRegInlinePrice caps the estimate of cl's nested calls at what
// admitted it in the code for root's loop. While that code was being
// built, cl may itself have compiled and inlined enough to rule it out
// of the function altogether. The new plan still charges each body it
// admits and asks for the calls in it of today's feedback.
func (r *Runtime) jitRegInlinePrice(root, cl *closure) int {
	n := r.jitRegInlinedOf(cl)
	if n != 0 && root != nil {
		if e := r.jitRegCodeNow(root); e != nil && e.frameOnly && !e.invalid && e.code != nil {
			word := uintptr(unsafe.Pointer(cl))
			i := sort.Search(len(e.framePrices), func(i int) bool { return e.framePrices[i].cl >= word })
			if i < len(e.framePrices) && e.framePrices[i].cl == word {
				return min(n, e.framePrices[i].price)
			}
		}
	}
	return n
}

// jitRegCodeNow is the code of cl's function now, for this realm, or nil:
// what a compile prices an inlining with (jitRegInlinedOf), never the code
// a level runs, which its context names (jitRegCodeNamed).
func (r *Runtime) jitRegCodeNow(cl *closure) *jitRegEntry {
	if cc := cl.closureCode; cc != nil {
		if e := cc.jitReg; e != nil && e.cached && e.key.realm == r.jitRealmKey() {
			return e
		}
	}
	return r.jit.regCache[r.jitRegKeyOf(cl)]
}

// jitRegLevelsFit reports whether e's code, entered in context idx, has
// the contexts its inlined frames take past it.
func (r *Runtime) jitRegLevelsFit(idx int, e *jitRegEntry) bool {
	if e.inlineLevels == 0 {
		return true
	}
	// The contexts its exits make its inlined frames in, which its
	// code checks at its start alone (ssa.Func's FrameLevels): more of
	// them where the frames the VM allows leave room for the inlined ones,
	// or the interpreter goes on.
	if e.inlineLevels >= r.maxFrames-r.frameDepth {
		return false
	}
	r.jitContextsFor(idx + e.inlineLevels)
	return true
}

// jitResumeDepth checks, in the build with the checks (verifyWindows), that
// the level in context idx, which Go goes on with in e's code, is at the
// frame depth its code began at (abi.LevelDepth): the one its start's check
// of the frames its inlined callees take counted from, on whose word
// jitRegStretchBegin has the level go on.
func (r *Runtime) jitResumeDepth(idx int, e *jitRegEntry) {
	if d := int(abi.DepthOf(r.jitHeaderWord(r.jit.ssaCtxs[idx], abi.LevelDepth))); d != r.frameDepth {
		panic(fmt.Sprintf("vm: a native level goes on at depth %d, begun at %d", r.frameDepth, d))
	}
	if h := r.jit.resumedAt; h != nil {
		h(r, e)
	}
}

// jitRegContextFor writes what context ctx, at idx, needs of f's frame,
// running c with its window at wb, in e's code -- or, resume not 0, going
// on where a native call it made returns to -- for the code to run there,
// the run's entry (jitRegStretch): the context's words (jitRegContextWords)
// and the level's header in its frame (jitRegHeaderFor). Its operands'
// first, where the header is laid from. cleared says the frame past its
// registers is zero.
func (r *Runtime) jitRegContextFor(ctx *abi.Context, idx int, f *frame, c *regCode, e *jitRegEntry, wb int, resume uintptr, cleared bool) int {
	si, compact := r.jitRegContextWords(ctx, idx, f, c, e, wb, resume)
	r.jitRegHeaderFor(ctx, si, f, e, resume != 0 || cleared, compact)
	return si
}

// jitRegContextWords writes the context's words jitRegContextFor writes:
// those a frame Go entered given to another function's code by a call in
// tail position (jitRegTailTo) needs too, whose callee's tail entry lays
// its own header (mir's tailEntry), past its call's registers, where this
// would have laid it past all of them, words no code read. Its operands'
// first, by the code's whole frame, and whether the frame is one a native
// call entered with its parameters alone (jitLevelCompact), which the code
// goes on in.
func (r *Runtime) jitRegContextWords(ctx *abi.Context, idx int, f *frame, c *regCode, e *jitRegEntry, wb int, resume uintptr) (si int, compact bool) {
	r.jitShareContexts(idx, f)
	p := e.p
	// The window's base, which a call in tail position checks the room
	// past for its callee's window (mir's windowTailJump), as a native
	// callee's context has it.
	// A frame a native call entered with its parameters alone
	// (jitLevelCompact) keeps its operands where its code has them when the
	// code goes on in it (resume): only an entry lays the frame anew.
	compact = resume != 0 && jitLevelOf(ctx).Locals() == unsafe.Pointer(&r.stack[wb]) && jitLevelCompact(ctx, e)
	jitLevelOf(ctx).SetBase(uint64(wb))
	jitLevelOf(ctx).SetLocals(unsafe.Pointer(&r.stack[wb]))
	si = wb + p.Regs + e.scratch
	if !compact {
		jitLevelOf(ctx).SetStack(unsafe.Pointer(&r.stack[si]))
	} else {
		si = r.jitStackAt(jitLevelOf(ctx).Stack())
	}
	fr := e.code.Frame()
	// The code the level runs, which Go reads its header through
	// (jitCodeOf), as a call in tail position names the code it gives
	// the frame to (mir's tailEntry).
	// Its header in its frame again, if the copy is this code's, the
	// words the entry makes written over it after (jitRegHeaderFor).
	code := jitLevelOf(ctx).Code()
	jitLevelOf(ctx).SetCode(uint64(e.self) | code&abi.CodeKept)
	if code&abi.CodeKept != 0 || (ctx.In != 0 && ctx.Ins().Kept.Valid != 0) {
		jitHeaderBack(ctx, fr)
	}
	if f.cl.fn.HasTailCall {
		// Its calls of itself in tail position, deep in the stack, give
		// the frame to the call in place natively where the interpreter
		// would (ssa.OpTailSelf, regTailTo): its closure, and whether it
		// would -- a call's frame, or regEnterW's of no construction, that
		// shares no derived constructor's this and keeps no arguments --
		// and its receiver's home, which a call with another rewrites.
		ctx.TailFrame, ctx.FrameThis = 0, unsafe.Pointer(&f.this)
		if (f.regKind == regFrameCall || f.regKind == regFrameEnter && f.newTarget.IsUndefined()) && f.thisRef == nil &&
			f.args == nil && f.withScopes == nil && f.evalVars == 0 && !c.suspends {
			ctx.TailFrame = 1
		}
	}
	if e.p.This && resume != 0 {
		// A derived constructor's: code going on where a native call
		// returns to finds the binding a super() it made natively bound in
		// the context, which the frame is given first.
		r.jitBindThis(f, ctx)
	}
	if e.p.Forwards {
		// Its f.apply(x, arguments) hands the frame's arguments on natively
		// (ssa.CallSite's Forward), from its context (jitForwardEntry).
		jitForwardEntry(ctx, f.args)
	}
	return si, compact
}

// jitRegHeaderFor lays, for jitRegContextFor, the level's header in f's
// frame, its operands' first at si, where e's code lays it: its closure,
// its captured bindings, no cells and no built-in's loop where it starts,
// what closures captured of its locals, its depth, and what its entry
// would take from the context (jitRegContextWords); compact is
// jitRegContextWords' answer, and begun says that the words that begin as
// zero are what they are to be: zero, or a level's that goes on.
func (r *Runtime) jitRegHeaderFor(ctx *abi.Context, si int, f *frame, e *jitRegEntry, begun, compact bool) {
	fr := e.code.Frame()
	st := r.stack
	st[si+int(fr.Header[abi.LevelClosure])] = Value(uintptr(unsafe.Pointer(f.cl)))
	st[si+int(fr.Header[abi.LevelUpvalues])] = Value(uintptr(r.capturesAt(f.callee)))
	if !begun {
		for _, w := range [5]abi.LevelWord{
			abi.LevelCallCallee,
			abi.LevelNewTarget,
			abi.LevelFunction,
			abi.LevelGenObject,
			abi.LevelGenCursor,
		} {
			if slot := fr.Header[w]; slot >= 0 {
				if k := si + int(slot); uint(k) < uint(len(st)) {
					st[k] = 0
				}
			}
		}
		if slot := fr.Header[abi.LevelCells]; slot >= 0 {
			if k := si + int(slot); uint(k) < uint(len(st)) {
				st[k] = 0
			}
		}
		if slot := fr.Header[abi.LevelLoop]; slot >= 0 {
			if k := si + int(slot); uint(k) < uint(len(st)) {
				st[k] = 0
			}
		}
	}
	st[si+int(fr.Header[abi.LevelOpen])] = Value(len(f.openUpvalues))
	// Its depth, the core's depth word (abi.LevelDepth): the frame Go
	// entered the code with, the runtime's count's, marked Go's.
	st[si+int(fr.Header[abi.LevelDepth])] = Value(abi.DepthWord(uint64(r.frameDepth), 0, true))
	if fn := f.cl.fn; fn.Async && !fn.Generator {
		// An async function's awaits go on in place natively where its
		// await's job resumed the frame (ssa.OpAwaitReady, jitAwaitJob).
		if slot := fr.Header[abi.LevelAwaitJob]; slot >= 0 {
			if k := si + int(slot); uint(k) < uint(len(st)) {
				st[k] = Value(jitAwaitJob(f))
			}
		}
	}
	if f.cl.fn.HasTailCall {
		// Whether its calls of itself in tail position give the frame up,
		// and its receiver's home, in its header, where its code keeps them
		// (abi.LevelTailFrame).
		if slot := fr.Header[abi.LevelTailFrame]; slot >= 0 {
			if k := si + int(slot); uint(k) < uint(len(st)) {
				st[k] = Value(ctx.TailFrame)
			}
		}
		if slot := fr.Header[abi.LevelFrameThis]; slot >= 0 {
			if k := si + int(slot); uint(k) < uint(len(st)) {
				st[k] = Value(uintptr(ctx.FrameThis))
			}
		}
	}
	if e.p.This {
		// A derived constructor's: its this binding -- its this slot --
		// and what its super() natively needs, as a native construction's
		// context has them (ssa.CallSite's Super).
		jitRegDerivedContext(r, si, fr, f)
	} else if slot := fr.Header[abi.LevelNewTarget]; slot >= 0 {
		// Its new.target, of code that reads it (ssa.Func's NewTarget),
		// none for a call's.
		if k := si + int(slot); uint(k) < uint(len(st)) {
			st[k] = 0
			if f.newTarget.IsObject() {
				st[k] = Value(f.newTarget.Object())
			}
		}
	}
	if slot := fr.Header[abi.LevelArgc]; slot >= 0 && !compact {
		// Code that keeps its arguments: its frame here has no argument
		// area (jitNoArgArea), its count of them in its header for its
		// forwards (ssa.CallSite's Forward). A frame a native call entered
		// keeps the count and the area its entry laid: marked as having
		// none it would be one with every register to jitLevelCompact,
		// and Go would open its captured registers on the slots the code
		// keeps its operands and spills in.
		if k := si + int(slot); uint(k) < uint(len(st)) {
			st[k] = Value(len(f.args))
		}
		if rs := fr.Header[abi.LevelArgcRef]; rs >= 0 && rs != slot {
			if k := si + int(rs); uint(k) < uint(len(st)) {
				st[k] = Value(uintptr(unsafe.Pointer(&jitNoArgArea)))
			}
		}
	}
}

// jitRegTailTo is ssa.GoTailTo: a call in tail position, deep in the
// stack, of another function's code, by native code running in the run's
// own frame, the one Go entered the code with in context ctx. Go gives the
// frame to the callee as the interpreter's call does (regTailTo): its
// captured registers closed, its function, receiver and code the callee's
// -- the frame's record, which Go reads at every call of Go the code
// makes, at its exits and in a stack trace -- and, a frame of a native
// loop's, its state there (nativeGiven), the run's code the callee's
// (jitRegRun's given), which the stretch holds, and the context the
// callee's code's (jitRegContextFor); native code then writes the window
// and jumps to that code in place. The frame's function's run is counted
// as ended at the call (regTickTailNative), the stretch to it as its code's
// (jitRegStretchWork), and the callee's as an entry of its code, as Go's
// own entry counts one. It refuses -- the call leaving for Go at its exit,
// which makes it as before -- wherever Go's call would not enter the
// callee's code at once (jitRegEnter): code not cached or invalid, due to
// be compiled again, not called natively, in the background to install,
// or no context for it -- but not code judged slow at its entries, which
// a native jump enters no more than a native caller's call does; a frame
// or a callee regTailTo does not give; a run Go did not begin at an entry
// of the code jitRegRun goes on with, or begun at a loop's header; and a
// call due to check the runtime's interrupt, which Go's makes.
func (r *Runtime) jitRegTailTo(ctx *abi.Context) bool {
	s := r.jit
	idx := int(jitLevelOf(ctx).Index())
	if jitLevelOf(ctx).Live() != 0 || idx >= len(s.regRuns) || idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx || s.inFlight() || r.interruptCounter <= 1 ||
		r.jitRegRunCallee(ctx) {
		// The run's own frame alone: not a native callee's, whose words
		// the run's context holds at a call of Go (jitRegRunCallee).
		return false
	}
	run := &s.regRuns[idx]
	f, from := run.f, run.e
	if f == nil || from == nil || !run.gives || run.osr {
		return false
	}
	callee := jitGoArg(ctx, 0)
	if !callee.IsObject() {
		return false
	}
	o := callee.Object()
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound || fd.native != nil || fd.closure.realm != r.Realm {
		return false
	}
	cl := fd.closure
	rc := cl.reg
	if rc == nil || isClassConstructorKind(cl.fn.Kind) || !cl.jitEnters || !r.regTailGives(f, cl, rc) {
		return false
	}
	this := Undefined
	if ctx.GoOp>>abi.GoOpIndexShift&1 == 0 {
		this = jitGoArg(ctx, 1)
	}
	if x := fd.extra; x != nil {
		if !fd.arrow || x.lexThisRef != nil || x.rare != nil {
			return false
		}
		this = r.arrowThis(o)
	} else if rc.coerceThis && !this.IsObject() {
		return false
	}
	e := cl.closureCode.jitReg
	// Code judged slow at its entries (entrySlow) is given the frame all
	// the same: that judgment prices Go's entering the code from the
	// interpreter, and native code that jumps to its callee in place
	// enters nothing -- the frame goes on natively, as a native caller's
	// call of such code does. Refused there, two functions calling each
	// other in tail position, each judged slow while the other had no
	// code, left native code at every call for good.
	if e == nil || e.frameOnly || e.invalid || e.code == nil || !e.cached || !r.jitEnabled || e.life == nil ||
		e.life.notNative || s.regPendingJobs[e.key] != nil || e.life.reopt && r.jitRegLearnedDue(cl, e) {
		return false
	}
	l := s.regLinkFor(e)
	if l == nil || l.body == 0 || l.body != e.code.TailEntry() || !r.jitRegContextFree() || !r.jitRegLevelsFit(idx, e) {
		return false
	}
	// The work to the call, its code's, as at an exit there: no stretch of
	// its own, nor of the callee's, as no exit and no entry ends or begins
	// one -- the run's stretch goes on in the callee's code, and its end
	// counts the callee's work from the call (jitRegStretchWork). The
	// code whose entry began the stretch (by) is judged by it too, where
	// the frame was given to from's code before (gaveWork).
	by := from
	if run.given && run.by != nil {
		by = run.by
	}
	kind, pc := ctx.ExitKind, ctx.ExitPC
	ctx.ExitKind, ctx.ExitPC = abi.ExitHost, ctx.GoOp>>(abi.GoOpIndexShift+1)
	if !from.life.typed {
		w := r.jitRegStretchDid(from, ctx, run.ipc, run.stretch)
		from.life.ssaStats.work += w
		if by != from && !by.life.typed {
			by.life.gaveWork += w
		}
	}
	ctx.ExitKind, ctx.ExitPC = kind, pc
	if len(f.openUpvalues) != 0 {
		r.regCloseUpvalues(f)
		f.openUpvalues = f.openUpvalues[:0]
	}
	r.regTickTailNative(f.cl.closureCode)
	r.interruptCounter--
	// A frame of a native loop's (the bridge's level Go took over, or one
	// whose stretch the loop entered): its state there the callee's too.
	var nc *nativeCtx
	if idx < len(s.regBridge) {
		if b := &s.regBridge[idx]; b.f == f && b.nc != nil && b.nc.nf == uintptr(unsafe.Pointer(f)) {
			nc = b.nc
		}
	}
	r.regGive(f, o, cl, rc, run.wb, nc)
	if nc != nil && nativeStateCheck != nil {
		nativeStateCheck(r, nc, nil, "give")
	}
	f.this, f.pc = this, 0
	if rc.newTarget {
		f.newTarget = Undefined
	}
	// The code given away from, which native code is in until it jumps,
	// held until the stretch ends; the callee's held from now.
	held := slices.Contains(s.regGiveHeld, from)
	if held {
		from.runs--
	} else {
		s.regGiveHeld = append(s.regGiveHeld, from)
	}
	e.runs++
	wb := run.wb
	r.jitRunOn()
	edges := r.edgeOn
	*run = jitRegRun{f: f, c: rc, e: e, by: by, wb: wb, win: uintptr(unsafe.Pointer(&r.stack[wb])), edges: edges, rpc: -1, stretch: edges, judges: e.life.loopRetried, gives: true, given: true}
	// No calls by the handlers on the loop's top frame for the rest of
	// the stretch (jitIn), which named it for the code given away from
	// (jitInNCFor): the next stretch names it for the callee's.
	s.inNC = 0
	s.regPending = jitGoPending{}
	si, _ := r.jitRegContextWords(ctx, idx, f, rc, e, wb, 0)
	if fr := e.code.Frame(); fr != nil {
		// tailEntry lays the callee's frame at CallRegs + scratch (plus its
		// argument area for FrameArgs callees), not at full Regs.
		si = wb + int(fr.CallRegs) + e.scratch
		if e.p.FrameArgs {
			if st := jitGoCallState(ctx); st != nil {
				si += min(int(st.Depth), abi.MaxGoArgs)
			}
		}
	}
	r.jitViewOwnAt(idx, wb, si)
	// The callee's closure and link, which a generic jump made past its
	// checks goes on with (mir's genericWindowTailJump), as they found them:
	// integers, as the checks write them.
	ctx.CallClosure, ctx.CallLink = uintptr(unsafe.Pointer(cl)), uintptr(unsafe.Pointer(l))
	s.tailsGiven++
	return true
}

// jitRegStretchDid is the work of a stretch of e's code, begun at
// instruction ipc with the clock of back edges at edges, and left as ctx
// says (jitRegStretchWork).
func (r *Runtime) jitRegStretchDid(e *jitRegEntry, ctx *abi.Context, ipc, edges int) uint64 {
	work := uint64(0)
	if back := edges - r.edgeClock(); back > 0 {
		work = uint64(back) * uint64(e.loopMean)
	}
	if ctx.ExitKind == abi.ExitHost || ctx.ExitKind == abi.ExitDeopt {
		if x := e.ipc(int(ctx.ExitPC)); x > ipc {
			work += uint64(e.workAt(x) - e.workAt(ipc))
		}
	} else if ctx.ExitKind == abi.ExitReturn {
		// A return writes no exit PC, but its block's instruction, as
		// ExitSite: the exit PC is the last call of Go's, or an earlier
		// exit's, of whatever code ran in the context before. The stretch
		// went as far as the return that block ends at (retAt): taken at
		// the block's start, a function of no branch, whose one block
		// starts at its first instruction, was judged to have done no work
		// at all -- Octane's Gameboy's generateGBCTileLineBank1, 134
		// instructions a call, slow.
		if x := e.retAt(int(int64(ctx.ExitSite))); x > ipc {
			work += uint64(e.workAt(x) - e.workAt(ipc))
		}
	}
	return work
}

// jitRegGoCallee is the function the call of Go ctx describes, a call's or a
// construction's, calls: its first operand, or, a method call's, the one
// past its receiver; the first of the window past the stack's top where the
// operands are more than the context holds (jitRegGoCallMade).
func (r *Runtime) jitRegGoCallee(ctx *abi.Context) Value {
	if jitRegWideCall(ctx.GoOp) {
		return r.stack[r.stackTop]
	}
	if ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoCallMethod {
		return jitGoArg(ctx, 1)
	}
	return jitGoArg(ctx, 0)
}

// jitRegGoLearned reports whether the call of Go at register pc rpc of e's
// code, c's, as ctx describes it, is one e's code has learned to make
// natively -- its function among the calls it learned (nativeCalls), or
// the generator a step resumes among the steps it learned (genSteps) --
// while the compile for it is pending: e valid, compiled again once its
// learning's budget is spent (jitRegReopt), the compile not refused (reopt
// cleared), not invalidated, the learning not cleared, nor put off for
// want of room with no compile queued (reoptStuck) -- and learned since the
// code was compiled (jitRegEntry's learnedCalls). Such a call is the
// learning's price, which that compile removes: the judgments of e's code
// (jitRegStretchWork's stretches, jitRegRunGoProfit, jitRegCalleeProfit)
// leave it out, as V8 starts a function's interrupt budget anew when its
// feedback changes (tiering-manager.cc's NotifyICChanged), judging its code
// by what it learned once compiled for it. From a refusal, an abandoned
// compile or an invalidation on, the calls count again.
//
// Asked at every call of Go of an optimized frame's, it answers here for
// most of them: with no compile asked for, only a call of a function may
// be one the code makes natively but for the function's template.
func (r *Runtime) jitRegGoLearned(e *jitRegEntry, c *regCode, ctx *abi.Context, rpc int) bool {
	if l := e.life; l == nil || !l.reopt && !jitGoCallsFunction(ctx.GoOp) {
		return false
	}
	return r.jitRegGoLearnedAt(e, c, ctx, rpc)
}

// jitGoCallsFunction reports whether op, the word of a call of Go, may be
// that of a call of the function among its operands.
func jitGoCallsFunction(op uint64) bool {
	kind := op >> abi.GoOpKindShift & 0xff
	return kind <= abi.GoCallMethod || kind == abi.GoCallWhole
}

// jitRegGoLearnedAt is jitRegGoLearned past what the call's word answers.
func (r *Runtime) jitRegGoLearnedAt(e *jitRegEntry, c *regCode, ctx *abi.Context, rpc int) bool {
	l := e.life
	if l == nil || e.invalid || e.code == nil || c == nil || uint(rpc) >= uint(len(c.rc.Code)) {
		return false
	}
	switch regAt(c.code, rpc).Op() {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT:
		// Or one the code makes natively but for its function's template,
		// which has no register code yet: once a template. Their kinds of
		// call are jitGoCallsFunction's: another instruction's here is
		// one more there.
		if fn := r.jitRegGoCallee(ctx); fn.IsObject() && r.jitCodeWanting(e, fn.Object()) {
			return true
		}
	}
	if !l.reopt || l.reoptStuck {
		return false
	}
	// Only what was learned since the code was compiled: what it learned
	// before, it was compiled with, and a call of Go of it is the code's.
	switch w := regAt(c.code, rpc); w.Op() {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RNewW:
		// The function, past a method call's receiver, or in the window
		// past the stack's top where the operands are more than the
		// context holds (jitRegGoCallMade).
		return jitRegLearnedSince(r, e, rpc, r.jitRegGoCallee(ctx))
	case bytecode.RForOfStart, bytecode.RIterClose:
		switch ctx.GoOp >> abi.GoOpKindShift & 0xff {
		case abi.GoCallMethod:
			return jitRegLearnedSince(r, e, rpc, jitGoArg(ctx, 1))
		case abi.GoCallForOf:
			return jitRegLearnedSince(r, e, rpc, r.jitIterMethod(jitGoArg(ctx, 0)))
		case abi.GoCallWhole:
			return jitRegLearnedSince(r, e, rpc, r.jitIterReturn(jitGoArg(ctx, 0)))
		}
		return false
	case bytecode.RIterNext, bytecode.RIterStep:
		switch ctx.GoOp >> abi.GoOpKindShift & 0xff {
		case abi.GoCallMethod:
			return jitRegLearnedSince(r, e, rpc, jitGoArg(ctx, 1))
		case abi.GoCallStepResult:
			return false
		}
		st := r.cursorOf(jitGoArg(ctx, 0))
		if st == nil || !st.iter.IsObject() {
			return false
		}
		if r.jitScriptNext(st) {
			return jitRegLearnedSince(r, e, rpc, st.next)
		}
		if r.objClass(st.iter.Object()) != ClassGenerator {
			return false
		}
		g := r.genOf(st.iter.Object())
		if g == nil || g.cl == nil {
			return false
		}
		if jitGenStepsCount(l.genSteps) <= e.learnedSteps {
			return false
		}
		for _, gs := range l.genSteps {
			if int(gs.pc) == rpc && slices.ContainsFunc(gs.cls, func(x *closure) bool { return x.fn == g.cl.fn }) {
				return true
			}
		}
	}
	return false
}

// jitRegLearnedSince reports whether fn is a function e's code's call at
// register pc rpc learned since the code was compiled (jitRegGoLearned):
// the function object it learned, or a closure of the code it learned.
func jitRegLearnedSince(r *Runtime, e *jitRegEntry, rpc int, fn Value) bool {
	l := e.life
	if !fn.IsObject() || e.learnedCalls >= len(l.nativeCalls) {
		return false
	}
	o := fn.Object()
	fd := r.objFn(o)
	calls := l.nativeCalls[e.learnedCalls:]
	for i := range calls {
		x := &calls[i]
		if int(x.pc) != rpc {
			continue
		}
		if x.obj.is(o) {
			return true
		}
		if x.byCode && fd != nil && fd.closure != nil {
			if xcl := x.closure(); xcl != nil && jitRegSameClosureCode(xcl, fd.closure) {
				return true
			}
		}
	}
	return false
}

// jitGenStepsCount is how many generators the steps learned resume, all
// told (jitRegEntry's learnedSteps).
func jitGenStepsCount(steps []jitGenStep) int {
	n := 0
	for _, gs := range steps {
		n += len(gs.cls)
	}
	return n
}

// jitRegFed is what a function, life its state, has learned for its
// compiles from its code: what that learned at its exits (jitLearnedCount)
// and its deoptimizations -- not what the interpreter's caches filled
// meanwhile, which a frame's run of the rest of its invocation in the
// interpreter does past the loop, as invalidation's one speculation
// (jitRegInvalidate) does not ask. Two compiles of the same fed are of one
// speculation.
func jitRegFed(life *jitEntry) uint64 {
	return uint64(jitLearnedCount(life)) + uint64(life.deopts)<<32
}

// jitPoisonKeeps writes, for the package's tests (jitTestConfig's
// poisonKeeps), the keep cells of e's code in the frame ctx's level left,
// its window at wb, that lie past the interpreter's registers: an
// object's tag with reference 0, which a read of one as a value or a
// source fails on.
func (r *Runtime) jitPoisonKeeps(ctx *abi.Context, e *jitRegEntry, wb int) {
	if e == nil || e.code == nil || jitLevelOf(ctx).Stack() == nil {
		return
	}
	stack := r.jitStackAt(jitLevelOf(ctx).Stack())
	if stack < 0 {
		return
	}
	live := wb + int(e.p.Regs)
	for k := 0; k < e.keeps; k++ {
		i := stack + e.keepBase + k
		if i < live || i >= len(r.stack) {
			continue
		}
		jitSetSlotWord(&r.stack[i], objectBits)
		// Past the frame Go has made, maybe past the high water: raised
		// past the cell, so that the turn's end clears it.
		r.stackWritten(i + 1)
	}
}

// deadNumber and deadObject are the poisons of a dead register
// (jitPoisonDead): a number no script computes, which arithmetic goes on
// with, and an object at reference 0, which any use as one fails on.
const (
	deadNumber = Value(0x5042deadbeefdead)
	deadObject = Value(objectBits)
)

// jitPoisonDead writes a poison to each register of the window at wb, a
// frame of c's code, that p's liveness calls dead at its instruction ipc,
// where the interpreter goes on: no state names a dead register, whose slot
// holds what native code, an earlier call or the interpreter left there, and
// an instruction that reads one all the same computes with it, rightly most
// of the time by luck. The poison is a number at one exit and an object at
// the next (deadNumber, deadObject): a handler's path for numbers takes the
// one, and its slow path, which may read another register, the other. Go's
// handlers stop at an operand that holds either, in the package's tests and
// the verifier's build (checkDeadRead).
//
// The function and the receiver, registers 0 and 1, are left as they are:
// the frame has both besides. So are the parameters of code that reads its
// arguments as passed: the arguments lie there, where native code leaves what
// the call wrote, dead or not (jitRegClearDead).
func (r *Runtime) jitPoisonDead(p *ir.Program, c *regCode, wb, ipc int) {
	if p.Live == nil || ipc < 0 {
		return
	}
	s := r.jit
	poison := deadNumber
	if s.deadPoisons++; s.deadPoisons&1 == 0 {
		poison = deadObject
	}
	first := 2
	if rc := c.rc; rc.UsesArguments || rc.ForwardsArguments || rc.KeepsArgs {
		first += rc.Params
	}
	end := min(int(c.numRegs), p.Regs, p.Live.N, len(r.stack)-wb)
	for i := first; i < end; i++ {
		if !p.LiveAt(ipc, i) {
			jitSetSlotWord(&r.stack[wb+i], uint64(poison))
		}
	}
	r.stackWritten(wb + end)
}

// checkDeadRead panics where a register that the instruction w at pc, which
// Go is about to run for st, reads (bytecode.RegCode.Regs) holds a poison:
// an exit left out of its state a register the interpreter reads.
func checkDeadRead(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) {
	if st == nil || st.c == nil || st.c.rc.Typed {
		return
	}
	if s := st.r.jit; s == nil || s.deadPoisons == 0 {
		return // no frame of the runtime's has had one
	}
	if st.pend != nil && st.pendPC == pc {
		// A throw met during the call, which only looks for its handler.
		return
	}
	rc := st.c.rc
	rc.Regs(pc, func(reg int) {
		if v := regs[reg]; v != deadNumber && v != deadObject {
			return
		}
		if own, ok := regOwnedDest(w); ok && own == reg && int(w.B()) != reg && int(w.C()) != reg {
			// Read only to give back a BigInt, which it is not.
			return
		}
		panic(fmt.Sprintf("vm: %s at %d of %q reads register %d, which native code that left called dead", w.Op(), pc, st.cl.fn.Name, reg))
	}, func(int) {})
}

// jitPoisonInlineDead is jitPoisonDead for the frame Go makes of an inlined
// callee's level, of closure cl, its window at wb, that goes on at register
// pc rpc, by the liveness its code is inlined with. The program is lowered
// for this alone, once a function, so that what the JIT counts of its own
// lowerings stays what it is.
func (r *Runtime) jitPoisonInlineDead(cl *closure, wb, rpc int) {
	s := r.jit
	rc := cl.reg.rc
	p := s.deadLowered[rc]
	if p == nil {
		var err error
		if p, err = jitRegLowerWith(rc, cl.fn, jitLowerInline, jitcompile.Hints{KeepParams: r.nodeQuirks && !cl.fn.Strict}); err != nil {
			panic("vm: an inlined callee's code has no lowering: " + err.Error()) // noscript: the compile's own
		}
		if s.deadLowered == nil {
			s.deadLowered = map[*bytecode.RegCode]*ir.Program{}
		}
		s.deadLowered[rc] = p
	}
	r.jitPoisonDead(p, cl.reg, wb, p.At(uint32(rpc)))
}

// jitRegOwnLevel reports whether a call of Go native code makes in ctx, of
// the level in context idx, is its run's own level's: not a native
// callee's, whose context is its view (Live), nor one made from the run's
// context with no view of the callee, in the context its view would take
// (jitRegGoCallFromRun).
func jitRegOwnLevel(ctx *abi.Context, idx int) bool {
	return jitLevelOf(ctx).Live() == 0 && int(jitLevelOf(ctx).Index()) == idx
}
