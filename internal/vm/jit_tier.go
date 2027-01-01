//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Tier-up from the register interpreter (docs/register-interpreter.md,
// "Tiering to the JIT"): a runtime that runs the JIT compiles a register
// function's code once the interpreter has spent a budget on it, and enters
// it at its calls and at its loops' headers.
//
// The budget is jitCallThreshold invocations, each the function's length
// (jitRegBudget), each counted: the feedback dispatcher's returns count a
// function's runs down from what is left of its budget, and send its next
// call to Go once none is (jitRegCallTier, jitRegArm); the feedback
// dispatcher's backward jumps count it down by their distance
// (jitRegEdges), as V8's JumpLoop does, and end the back-edge budget once
// none is left, so that the jump's check (regBackEdge, which every
// dispatcher's jump leaves to its Go slow function) spends the work they
// counted (jitRegLoop). A function's first check begins its budget, and a
// change of its caches' feedback meanwhile delays the compile
// (jitRegWarmUp), as V8's NotifyICChanged does. Code a guard of which
// failed is invalidated and compiled again on a fresh budget
// (jitRegInvalidate), the site it failed at widened (jitRegSiteDeopted);
// code that learned at its exits
// runs on, valid, and is compiled again once it has spent a budget itself
// with nothing more learned (jitRegLearnedDue).
//
// Its code is entered:
//   - by every call of it the interpreter makes, its call handlers', Go's
//     and the native one's, which calls Go for it with no exit
//     (nativeJITCall): a function's code is its closures' template's
//     (jitEnters), which every call reads;
//   - by on-stack replacement at the loop whose back edge took the sample
//     (jitRegLoop), in the dispatcher that runs the frame, which goes on
//     where the code leaves it: at the register pc of a deoptimization or
//     of an instruction with no entry after it, or, where the code
//     returned, at a return of the code's own with what it returned;
//   - at the next back edge of a frame whose valid code left it where it
//     has no entry (jitRegGoOnAt), the interpreter's check made due there
//     at once: the interpreter runs the rest of that iteration, not the
//     rest of the invocation.

// jitRegTakes reports whether cl's register code c is compiled: a plain
// function's, a method's, an arrow's, an accessor's or a class's
// constructor's code of the form's own layout, a generator's and an async
// function's among them, and top-level code's -- a script's, a module's,
// an indirect eval's. Its frame is the call path's, an arrow's this, a
// constructor's object or a derived one's uninitialized this in its
// register 1 as the interpreter has them; a suspended frame's as
// regGenRun makes it again at each resumption. A leaf's -- a body the
// interpreter's calls answer without a frame -- is compiled for the calls
// that make one, native callers' among them (regCallSite). Only what
// jitRegCalled says is entered at its start; the rest at its loops, by
// on-stack replacement, and a suspended frame's code where it resumes.
func jitRegTakes(cl *closure, c *regCode) bool {
	switch cl.fn.Kind {
	case bytecode.KindNormal, bytecode.KindMethod, bytecode.KindArrow, bytecode.KindGetter, bytecode.KindSetter,
		bytecode.KindConstructor, bytecode.KindDerivedConstructor:
	default:
		return false
	}
	return c.wide && c.rc == cl.fn.RegCode()
}

// jitRegCalled reports whether cl's register code c, which jitRegTakes,
// is entered at its start by a call: that of neither a generator nor an
// async function, whose call makes its object and whose frame the
// interpreter suspends and makes again (regGenRun), nor top-level code,
// which runs once, as V8 enters top-level code only by on-stack
// replacement. Native callers call only such code, and inline only it.
func jitRegCalled(cl *closure, c *regCode) bool {
	return jitRegTakes(cl, c) && !c.suspends && !cl.fn.TopLevel && !cl.fn.IsModule
}

// setJITReg makes e the template's code, which calls enter (jitEnters),
// nil for none: then the next run's return counts the budget again
// (jitRegArm), from where the code was let go of.
func (cc *closureCode) setJITReg(e *jitRegEntry) {
	cc.jitReg, cc.jitEnters = e, e != nil
	if e != nil && cc.recordRT != nil {
		cc.recordRT.jitCodeOfTemplate(cc)
	}
	cc.jitResumeSkip = 0
	if e == nil {
		cc.jitRegTick, cc.jitRegTickSet = 0, 0
		cc.jitRegEdges, cc.jitRegEdgesSet = 0, 0
	}
}

// regEdgeTick counts a backward jump by off of st's frame, in the Go
// table's loop, as the feedback dispatcher's jumps count one (nativegen's
// feedback.go): its distance of its function's budget's work left for back
// edges (closureCode's jitRegEdges), and, once none is, the interrupt
// budget ended, so that the jump's check spends the work counted
// (regBackEdge, jitRegLoop). Native handlers' jumps leave to the Go table's
// handlers having counted.
func regEdgeTick(st *regState, off int32) {
	if !regNativeBuilt || !st.r.runNative {
		cc := st.cl.closureCode
		if cc.jitRegEdges += int64(off); cc.jitRegEdges <= 0 {
			st.r.setBackEdges(1)
		}
		// Not the baseline tier's budget (blTick): a runtime the Go table
		// runs has no baseline code, which only the native handlers run.
	}
}

// regBackEdgeJIT is regBackEdge's for the JIT, at the end of a back edge's
// check of st's frame, jumping to target: with the JIT on, a sample of the
// back edges, the loop's function's hotness, and its native code entered at
// the loop's header (jitRegLoop); off, the Go table's jumps count the
// function's budget no more (regEdgesOff, regEdgeTick).
//
//go:noinline
func (r *Runtime) regBackEdgeJIT(st *regState, target int) int {
	if r.blDueN != 0 {
		// The templates whose baseline budget the handlers spent
		// (blDue): asked for at this stop of Go's.
		r.blDrain()
	}
	if cc := st.f.cl.closureCode; cc.blLeft < 0 && cc.jitBL == nil {
		// Spent and still waiting for its batch: asked for again at the
		// optimizing tier's check, which counts towards the batch once
		// more.
		r.blDueOf(cc)
	}
	if r.jitOn() {
		return r.jitRegLoop(st, target)
	}
	regEdgesOff(st.f.cl)
	return target
}

// regEdgesOff has the back edges of cl's function's frames count nothing
// more of its budget, in a runtime that runs no JIT, whose Go table's
// jumps count it all the same (regEdgeTick): its first back edge's check
// (regBackEdge) has them stop. A check where the JIT runs counts again
// (jitRegArmEdges).
func regEdgesOff(cl *closure) {
	if cc := cl.closureCode; cc != nil {
		cc.jitRegEdges, cc.jitRegEdgesSet = math.MaxInt64, math.MaxInt64
	}
}

// jitRegEdgeWork is the work of back edges cl's function's frames did in
// the interpreter since its count began (jitRegArmEdges), each its
// distance, as V8's JumpLoop spends it: 0 where it is not counting.
func jitRegEdgeWork(cc *closureCode) int64 {
	if set := cc.jitRegEdgesSet; set > 0 && set < math.MaxInt64 {
		return set - cc.jitRegEdges
	}
	return 0
}

// jitRegArmEdges has the back edges of cl's function's frames count its
// budget's work left (jitRegEdges), its register code c, after a check
// spent what they had counted: what is left of the budget its first
// compile, or its compile after an invalidation, waits for; or a budget,
// for a function compiled for host operations alone once a budget more is
// spent. For code that runs they count its OSR budget (jitRegOSRBudget),
// whose end is a check that raises a loop's urgency (jitRegLoopCode); or,
// for code whose calls do not pay (entrySlow), which Go leaves to the
// interpreter, with no end (jitRegCounted). What the interpreter did in
// its loops counts toward its code's work (jitRegSpent's osrWork) at every
// check, and the interrupt budget's checks look at the frame too -- for
// its loop's entry, or a retry of a loop judged slow (jitRegRetrySlow) --
// raising its urgency only past a budget of that work. A function never
// compiled counts nothing more.
func (r *Runtime) jitRegArmEdges(cl *closure, c *regCode) {
	cc := cl.closureCode
	left := int64(math.MaxInt64)
	if r.jitEnabled && !cc.jitRegRefused && jitRegTakes(cl, c) {
		life := r.jitRegLifeOf(cl)
		switch {
		case cc.jitReg != nil && !cc.jitReg.invalid && cc.jitReg.life != nil && !cc.jitReg.life.entrySlow:
			// Code native callers call: its frames in the interpreter check
			// at the end of each OSR budget of their own work
			// (jitRegOSRBudget), which raises a loop's urgency
			// (jitRegLoopCode), as V8's budget on the function's own
			// feedback cell does.
			left = r.jitRegOSRBudget(c)
		case cc.jitReg != nil && !cc.jitReg.invalid:
			left = jitRegCounted
		case life.requested && !life.invalid:
			// Asked for: what is left of the work before its urgency's next
			// raise (jitRegHot).
			left = max(life.osrBudget, 1)
		case (life.warming || life.invalid) && life.tierBudget > 0:
			left = life.tierBudget
		case life.warming || life.invalid:
			// Spent, and not compiled: waiting for room in the
			// background (jobsFull). Its back edges count a budget, the
			// interrupt budget's checks asking for the compile again
			// meanwhile, as V8's ticks do while its queue is full; armed
			// with 1, every back edge had been a call of Go.
			left = jitRegBudget(r.jitCallThreshold, c)
		default:
			left = jitRegBudget(r.jitCallThreshold, c)
		}
	}
	cc.jitRegEdges, cc.jitRegEdgesSet = left, left
}

// jitBudgetForFeedback is the work, in back edges' distances, that a
// function's loops do before its budget to be compiled begins
// (jitRegLoop). The first back-edge check of a function with no code and
// no state arms its back edges with this much, or with its whole budget
// where that is less (a runtime that compiles at once). Only once that is
// spent is the function's state made and its back edges armed with the
// budget (jitRegArmEdges), so that a loop's back-edge budget starts after
// this work and its caches hold more than one turn's feedback when it is
// compiled. A function its loops never warm this far has no state. The
// value is an older V8's budget for allocating a function's feedback
// vector; V8 14.6 counts that point as 8 invocations of the function's
// length, and the value moves to that unit with the baseline tier, whose
// compile that point starts.
const jitBudgetForFeedback = 940

// jitRegCounted is the work a function's back edges count from where its
// count has no end (jitRegArmEdges): more than any program's back edges.
const jitRegCounted = 1 << 62

// regTickRet counts a run of cc's function that returned, in the Go
// table's loop, as the feedback dispatcher's ret and ret_undef count one
// (nativegen's feedback.go): work, its return's position plus one, of the
// budget's work left, and, once none is, its next call sent to Go
// (jitRegCallTier).
func regTickRet(cc *closureCode, work int64) {
	if cc != nil {
		if cc.jitRegTick -= work; cc.jitRegTick <= 0 {
			cc.jitEnters = true
		}
	}
}

// regTickTail counts a run of cc's function that ended at a call in tail
// position, its frame given up or given to the callee in place
// (regTailCallW), as a return counts the run it ends: the budget's runs
// left (regTickRet), and, where the feedback dispatcher runs the frame,
// the function's runs its call frequencies are counted against
// (jitRegCounts' slot 0, jit_freq.go). No return ends such a run. Uncounted,
// a function whose runs end so -- a strict function's return f(...) once
// the stack is tailCallDepth deep, each of the components a React render
// calls -- never spent its budget, and native callers, which call a
// function warming up through Go until its budget is spent
// (jitRegLongWarming), called it through Go for good.
//
// The run's work, of both budgets alike, is a whole run's (regWork): a
// run the call path answers without a frame (pureCall). A run that ended
// at a call in tail position is regTickTailAt's.
func (r *Runtime) regTickTail(cc *closureCode) {
	if c := cc; c != nil && c.reg != nil {
		r.regTickTailWork(cc, regWork(c.reg))
	}
}

// regTickTailAt is regTickTail of a run that ended at the call in tail
// position at register pc at: its work the call's position plus one, as
// native code's tailTo counts it.
func (r *Runtime) regTickTailAt(cc *closureCode, at int) {
	r.regTickTailWork(cc, int64(at)+1)
}

// regTickTailWork is regTickTail of a run that did work.
func (r *Runtime) regTickTailWork(cc *closureCode, work int64) {
	if cc == nil || !r.jitCounting() {
		// A runtime that runs no JIT, whose dispatchers count no budget.
		return
	}
	if c := cc.jitRegCounts; regNativeBuilt && r.runNative && len(c) != 0 {
		c[0]++
	}
	if cc.reg != nil {
		regTickRet(cc, work)
		r.blTick(cc, work)
	}
}

// regTickTailNative is regTickTail of a run native code ended, at a call
// in tail position it gave its frame to the callee in place from: the
// budget's runs left counted, but not the runs its call frequencies are
// counted against (jitRegCounts' slot 0), since native code counts none of
// the calls it makes. Counted, each such run lowered every call frequency
// of the function -- a strict recursion's return inc(v), made natively
// deep in the stack, had its call of inc made once a hundred runs and
// never inlined again.
func (r *Runtime) regTickTailNative(cc *closureCode) {
	if cc == nil || !r.jitCounting() {
		return
	}
	if c := cc.reg; c != nil {
		n := regWork(c)
		regTickRet(cc, n)
		r.blTick(cc, n)
	}
}

// jitRegHas reports whether cl's function has native code made from its
// register code: the template's, while the cache holds it (jitRegEntry's
// cached).
func (r *Runtime) jitRegHas(cl *closure) bool {
	return cl.closureCode != nil && cl.closureCode.jitReg != nil && cl.closureCode.jitReg.cached
}

// jitRegLetGoOf reports whether e, the code of cl's template (jitReg), is
// code the cache has let go of (regLetGo, dropReg), and, if it is, has the
// template's closures have none: their calls count the budget again from
// what they had counted (jitRegArm), and their native callers' next call of
// Go compiles it again for them (jitRegNativeCalleeN). The cache cannot
// clear the template itself: it knows the function by its key, not its
// templates. Kept, the template's code had said the function had code: its
// native callers' calls of Go never compiled it again, and every call --
// 4.2 million of AWFY's Havlak's hashFn, let go of during CD -- was Go's,
// each putting off the levels below it.
func (r *Runtime) jitRegLetGoOf(cl *closure, e *jitRegEntry) bool {
	if e == nil || e.cached || e.parked != nil && r.jit.jitRegUnpark(e) {
		// Cached, or parked and put back (jitRegUnpark).
		return false
	}
	if life := e.life; life != nil {
		// Its runs counted since its last budget, which the template's
		// counts no longer hold (jitRegInvoked).
		life.invoked = jitRegInvoked(cl, life)
	}
	cl.closureCode.setJITReg(nil)
	// Its native callers learn it anew (jitRegNativeCalleeN): what was
	// settled for them went with its code, and the handlers' calls of it
	// (jitIn) would learn nothing -- a callee the cache let go of, warming
	// again, was never compiled for its native caller again
	// (TestJITRegReleasedLongCallee).
	cl.closureCode.jitInKnown = false
	return true
}

// jitRegLifeOf is the state of cl's function's register code that outlives
// its compiles (jitRegEntry's life): what it learned (regLearned), its
// budget, its deoptimizations, what its runs did.
func (r *Runtime) jitRegLifeOf(cl *closure) *jitEntry {
	if e := cl.closureCode.jitReg; e != nil && e.life != nil {
		return e.life
	}
	return r.jitState().regLearnedOf(r.jitRegKeyOf(cl))
}

// jitRegLifeIfAny is jitRegLifeOf(cl) where cl's function has that state
// already, and nil where it has none -- nor the runtime the JIT's state --
// which it makes none of.
func (r *Runtime) jitRegLifeIfAny(cl *closure) *jitEntry {
	if e := cl.closureCode.jitReg; e != nil && e.life != nil {
		return e.life
	}
	if r.jit == nil {
		return nil
	}
	return r.jit.regLearned[r.jitRegKeyOf(cl)]
}

// jitRegTailAsks reports whether a call of Go asks for cl's compile for
// its native callers. A call in tail position Go made for the stack's depth
// (jitState's tailSeen), not for want of its callee's code, asks only for a
// function that has no code and was not refused: one whose code came
// back invalid, or one compiled, it asks nothing of -- each such call had
// counted toward compiling it again, Babel's visitQueue, invalidated, asked
// 13,445 times a run. Code the cache has let go of is none, though the
// template names it still (jitRegLetGoOf): a function called so alone,
// judged slow at Go's entries, which Go's calls decline before they see it
// let go of, had each such call leave native code for as long as the
// verdict's wait. Any other call of Go asks.
func (r *Runtime) jitRegTailAsks(cl *closure) bool {
	if r.jit == nil || !r.jit.tailSeen {
		return true
	}
	cc := cl.closureCode
	return cc != nil && !cc.jitRegRefused && (cc.jitReg == nil || r.jitRegLetGoOf(cl, cc.jitReg))
}

// jitRegNativeCallee compiles cl's function's register code c for the
// native callers that call it through its link, which has none yet, once
// it has warmed up on its own budget, which Go's calls of it for them
// count down, as any function's (jitRegLongWarming) -- at once where
// caller, the closure of the native caller whose call Go made, calls it
// often (jitRegCalledOften). Code invalidated is once its calls have spent
// a fresh budget (jitRegWarmUp).
func (r *Runtime) jitRegNativeCallee(cl *closure, c *regCode, caller *closure, rpc int) {
	r.jitRegNativeCalleeN(cl, c, 1, caller, rpc)
}

// jitRegNativeCalleeN is jitRegNativeCallee after calls calls of the
// function Go made for its native callers, caller's among them.
func (r *Runtime) jitRegNativeCalleeN(cl *closure, c *regCode, calls int64, caller *closure, rpc int) {
	if !r.jitRegTailAsks(cl) {
		return
	}
	if r.jit != nil {
		r.jit.calleeAsked = uintptr(unsafe.Pointer(cl))
	}
	cc := cl.closureCode
	if cc == nil {
		return
	}
	if cc.jitRegRefused || !r.jitEnabled {
		// Never compiled for them: theirs to call by the handlers.
		cc.jitInKnown = true
		return
	}
	if e := cc.jitReg; e != nil && !e.frameOnly && !r.jitRegLetGoOf(cl, e) {
		// Code its native callers call, but code for a frame's loop alone,
		// which a call compiles the function's code in place of.
		return
	}
	if !jitRegCalled(cl, c) {
		cc.jitInKnown = true
		return
	}
	life := r.jitRegLifeOf(cl)
	if life.invalid && c.leaf == regLeafNone {
		// Invalidated: each call of it Go makes for its native callers an
		// invocation of the fresh budget it is compiled again after, and
		// the interpreter's samples the rest. Counted once: a call made
		// with a frame is one of the runs the feedback dispatcher's returns
		// count (jitRegTicked), spent here and counted afresh from here
		// (jitRegArm), and one made without, which they do not see -- a
		// pure body's (pureCall) -- is spent as calls. Spent by both, a
		// framed call had counted twice, and plus in
		// TestJITFramelessCallsSpendTheBudget was compiled again after
		// three calls of a budget of four. Not a leaf's, which the
		// interpreter's calls answer without a frame, sampling none: it is
		// compiled again at its native callers' next ask.
		work := max(calls*regWork(c), jitRegTicked(cc))
		if !r.jitRegWarmUp(cl, c, life, work) {
			r.jitRegArm(cl, c)
			// Compiled again once its fresh budget is spent, which its
			// returns count wherever it is called from.
			cc.jitInKnown = true
			return
		}
	}
	if !life.invalid && c.leaf == regLeafNone && r.jitRegLongWarming(cl, c, life) && !jitRegFedOwn(cl, c, life) {
		// Its runs in the interpreter not past the feedback's budget yet
		// (jitBudgetForFeedback), V8's for a function's feedback vector:
		// asked again once they are. Compiled for them at the first ask
		// after its budget began, a callee had next to no feedback of its
		// own -- Typescript's ForStatement.prototype.emit at its third
		// run. Known to its native callers meanwhile (jitInKnown), its
		// calls by them are jitIn's, natively, its returns counting the
		// runs left of that budget (jitRegArmFed), whose end sends its
		// next call to Go, which asks again: turned away unknown, each
		// call of it was a call of Go -- 4,600 of Gameboy's opcodes'
		// functions' a run, its first run in the background 2.7% longer.
		// Where the handlers make no such calls (jitInOn), its calls are
		// Go's, which ask at each.
		if r.jitInOn() {
			r.jitRegArmFed(cl, c, life)
			cc.jitInKnown = true
		}
		return
	}
	often := true
	if !life.invalid && c.leaf == regLeafNone && r.jitRegLongWarming(cl, c, life) {
		var known bool
		if often, known = r.jitRegCalledOften(cl, c, life, caller, rpc); !often && !known && life.oftenAsks < jitCountsEnough {
			// Not known yet how often caller calls it: its calls Go's,
			// which ask again, until caller's counted runs say it
			// (jitCallFrequency) or jitCountsEnough of them have asked --
			// as a run's first call of it had asked at each run, before
			// jitIn kept a run's native context.
			life.oftenAsks++
			r.jit.jitInAsks++
			return
		}
	}
	if !life.invalid && c.leaf == regLeafNone && r.jitRegLongWarming(cl, c, life) && !often {
		// The callee known to its native callers (jitIn's).
		cc.jitInKnown = true
		// Warming up: compiled once its budget is
		// spent, as any function is -- the interpreter's runs of it Go
		// makes for its native callers count it down (jitRegArm) -- unless
		// the caller calls it often (jitRegCalledOften). Compiled at its
		// native callers' first call, Mandreel's set-up --
		// __mandreel_internal_init, BenchmarkDemo::initPhysics, the static
		// initializers, each run once an iteration -- was compiled at every
		// iteration after the first, 4.8 MB of code for initPhysics alone.
		// Not a leaf's, whose runs count nothing (above).
		return
	}
	e := r.jitRegForAs(cl, c, true)
	switch {
	case e == nil:
	case e.code == nil:
		cc.jitRegRefused = true
	case e.invalid:
		// Invalid at its install (jitDepsCommit).
	default:
		cc.setJITReg(e)
		r.jitBridgeLink(cl, c)
	}
}

// jitRegFedOwn reports whether cl's function, c its register code and life
// its state, has run in the interpreter past the feedback's budget
// (jitBudgetForFeedback), each run its length, as V8 allocates a
// function's feedback vector once its budget for it is spent: before it,
// a compile for its native callers (jitRegNativeCalleeN) had next to no
// feedback of its own. So too where its sites' caches were emptied since,
// until they are fed again (jitRegFedAgain).
func jitRegFedOwn(cl *closure, c *regCode, life *jitEntry) bool {
	n, w := jitRegInvoked(cl, life), regWork(c)
	return n*w >= jitBudgetForFeedback && (life.unfed == 0 || jitRegFedAgain(cl.closureCode, (n-life.unfed)*w))
}

// jitRegInlineSize is the size of c's function in the unit inlining's
// bounds count (ssa.MaxInline), as ssa's inlineSize counts its register
// program's: the bytes of V8's bytecode for it, estimated
// (jitcompile.InlineSize).
func jitRegInlineSize(c *regCode) int {
	return jitcompile.InlineSize(c.rc)
}

// jitRegInlineSizeOf is jitRegInlineSize(c), c the register code of the
// function whose state life is, measured once.
func jitRegInlineSizeOf(c *regCode, life *jitEntry) int {
	if life.inlineSize == 0 {
		life.inlineSize = int32(jitRegInlineSize(c)) + 1
	}
	return int(life.inlineSize) - 1
}

// jitRegLongWarming reports whether cl's function, c its register code and
// life its state, is warming up, its budget not spent: begun and not spent,
// or not begun -- run fewer times than its first compile takes
// (jitCallThreshold) -- and not refused for host operations alone. Every
// function is compiled by its own budget, as V8 compiles every function:
// a native caller's call of it does not compile it, whether a caller could
// inline it or not. Compiled at its native callers' first call where a
// caller could inline it, as it had been where it was within the callee's
// inlining bound, every callee within V8's bounds had been compiled so
// once the bounds were V8's -- a seventh more of Typescript's compiles --
// and a callee called seldom compiled at all.
func (r *Runtime) jitRegLongWarming(cl *closure, c *regCode, life *jitEntry) bool {
	if e := r.jit.regCache[r.jitRegKeyOf(cl)]; e != nil && e.code == nil && e.hostOnly {
		// Refused, at its budget's end, for host operations alone
		// (jitRegHot): warmed up. The budget it warms on since is Go's
		// tier-up's, for code Go enters (jitRegCompile's LowerRegHot),
		// which, spent, is refused again: counted as its native callers'
		// warm-up, it had them call it through Go for good -- CD's
		// isInVoxel, let go of once, 3.2 million calls.
		return false
	}
	if life.requested {
		// Its budget spent at a back edge's check, its code asked for:
		// compiled at its next call (jitRegHot), a native caller's too.
		return false
	}
	if life.warming {
		return life.tierBudget > 0
	}
	// Not begun: run fewer than jitCallThreshold times (jitRegInvoked).
	// Code the cache let go of had warmed up: compiled again at its native
	// callers' next call of Go.
	return int64(r.jitCallThreshold) > max(jitRegInvoked(cl, life), 1)
}

// jitRegCalledOften reports whether a function warming up
// (jitRegLongWarming), cl's, c its register code and life its state, is
// compiled at once for caller, the closure of the native caller whose call
// of it at register pc rpc of caller's code Go made, where V8 would inline
// it: with a budget begun, no longer than a function inlines in all
// (ssa.MaxInlineTotal), and called at that site at least
// jitInliningFrequency hundredths as often as caller runs -- the site's
// frequency (jitCallFrequency), from what the feedback dispatcher counted
// of caller's runs and the site's calls while caller ran without native
// code, as V8's is the site's call count over its function's invocations.
// known says the answer is the frequency's, which, per run, stays: asked
// once. Where no frequency is counted yet -- fewer of caller's runs
// counted than it is told by, or none: the Go table counts none, nor native
// code, nor is a site that is no call of a function (rpc -1: a loop's
// callback, a super(), an accessor) -- the answer is the ratio of all of
// cl's runs to all of caller's (jitRegCallerRuns), the fallback the inliner
// has too without counts, which grows as they run: asked again at the next
// call of Go (jitRegNativeCalleeN), up to jitCountsEnough times.
func (r *Runtime) jitRegCalledOften(cl *closure, c *regCode, life *jitEntry, caller *closure, rpc int) (often, known bool) {
	if caller == nil || caller.closureCode == nil || jitRegInlineSizeOf(c, life) > ssa.MaxInlineTotal {
		return false, true
	}
	if !life.warming {
		// Its budget not begun: asked again once it is.
		return false, false
	}
	if cr := caller.reg; cr != nil {
		if f, ok := jitCallFrequency(caller.closureCode.jitRegCounts, cr.rc, rpc); ok {
			return f*100 >= jitInliningFrequency, true
		}
	}
	// No frequency yet -- caller's runs not counted as often as it is told
	// by, or not counted -- the ratio of all of cl's runs to caller's, which
	// grows as they run: an answer for now, asked again (known false).
	return jitRegInvoked(cl, life)*100 >= jitInliningFrequency*max(r.jitRegCallerRuns(caller), 1), false
}

// jitRegCallerRuns is how many times caller's function has run, as
// jitRegCalledOften counts them where no frequency is counted.
func (r *Runtime) jitRegCallerRuns(caller *closure) int64 {
	l := r.jitRegLifeOf(caller)
	n := jitRegInvoked(caller, l) + int64(l.starts+l.slowCalls)
	if k := r.jit.regLinks[r.jitRegKeyOf(caller)]; k != nil {
		n += int64(k.in)
	}
	return n
}

// jitRegTicked is the work of cc's function's runs the feedback
// dispatcher's returns have counted (regTickRet) since its count was last
// armed (jitRegArm) or begun again (setJITReg): 0 where it counts nothing.
func jitRegTicked(cc *closureCode) int64 {
	if cc.jitRegTickSet == math.MaxInt64 || cc.jitRegTick >= cc.jitRegTickSet {
		return 0
	}
	return cc.jitRegTickSet - cc.jitRegTick
}

// jitRegInvoked is how many times cl's function, life its state, has run
// while it had no code: the runs its budget counted (jitRegCallTier), and
// those counted since (jitRegRunsSince).
func jitRegInvoked(cl *closure, life *jitEntry) int64 {
	n := life.invoked
	if cc := cl.closureCode; cc != nil {
		n += jitRegRunsSince(cc)
	}
	return n
}

// jitRegRunsSince is how many runs of cc's function returned since its
// budget's work left was last armed (jitRegArmTicks): its counts' runs
// since (jitRegCounts' slot 0, which the feedback dispatcher's returns
// count), where it had its counts then, or at least the work counted
// since in whole runs' work (regWork), which no run's return exceeds:
// where it has no counts -- one without call sites, the Go table's, which
// counts none -- or had none when the count was armed, its call sites'
// first caches making them since (newRegCallsCounted).
func jitRegRunsSince(cc *closureCode) int64 {
	var n int64
	if cc.jitRegTickSet > 0 && cc.jitRegTickSet != math.MaxInt64 && cc.jitRegTick < cc.jitRegTickSet {
		w := int64(1)
		if c := cc.reg; c != nil {
			w = regWork(c)
		}
		n = (cc.jitRegTickSet - max(cc.jitRegTick, 0) + w - 1) / w
	}
	if c := cc.jitRegCounts; regNativeBuilt && len(c) != 0 && c[0] >= cc.jitRegArmRuns {
		n = max(n, int64(c[0]-cc.jitRegArmRuns))
	}
	return n
}

// jitRegArmTicks arms cc's function's count of the work left of its
// budget with left, and notes its runs counted then (jitRegArmRuns).
func jitRegArmTicks(cc *closureCode, left int64) {
	cc.jitRegTick, cc.jitRegTickSet = left, left
	if c := cc.jitRegCounts; len(c) != 0 {
		cc.jitRegArmRuns = c[0]
	}
}

// jitRegCallsNatively reports whether a call cl's function's register code
// c makes would be a native call, of a callee its site's cache holds or its
// code learned (regCallSites): compiled for that alone, a function of host
// operations is worth its code. A call of a callee is native where the
// callee is cl's function itself, has no code and is not warming -- the
// native call compiles it (jitRegNativeCallee) -- is a leaf with no code,
// which the native call compiles however its runs warmed it, or has code
// that native callers call: not code they call no more (notNative), whose
// calls native code Go entered would make through Go, as the interpreter
// makes them itself -- AWFY's Json's readChar, all of whose calls are of
// read, which leaves for Go at each substring.
func (r *Runtime) jitRegCallsNatively(cl *closure, c *regCode) bool {
	native := func(callee *closure) bool {
		if callee == nil || callee.fn == cl.fn {
			return callee != nil
		}
		l := r.jit.regLearned[r.jitRegKeyOf(callee)]
		if r.jitRegHas(callee) {
			return l == nil || !l.notNative
		}
		if cc := callee.closureCode; cc != nil && cc.jitBL != nil {
			// Baseline code, which runs on the handlers, as native code
			// calls them (jitIn): native as a callee with code of the
			// optimizing tier's is, as V8's optimized code calls a
			// function with Sparkplug code without leaving it.
			return true
		}
		if c := callee.reg; c != nil && c.leaf != regLeafNone {
			// A leaf, which its native callers' first ask compiles
			// whatever it warmed (jitRegNativeCalleeN): the Go table's
			// calls of it at a polymorphic site, made with a frame,
			// warm it where the native handlers' calls do not.
			return callee.closureCode != nil && !callee.closureCode.jitRegRefused
		}
		return l == nil || !l.warming && !l.invalid
	}
	if l := r.jit.regLearned[r.jitRegKeyOf(cl)]; l != nil {
		for i := range l.nativeCalls {
			x := &l.nativeCalls[i]
			// A built-in's made natively (a push, a charCodeAt), or a
			// function's.
			if !x.cl.set() {
				return true
			}
			if cl := x.closure(); cl != nil && native(cl) {
				return true
			}
		}
	}
	calls := r.regCallsRestored(cl, -1)
	for _, w := range c.rc.Code {
		if op := w.Op(); op != bytecode.RCallW && op != bytecode.RCallMW || uint(w.C()) >= uint(len(calls)) {
			continue
		}
		if e := &calls[w.C()]; jitRegCallKind(e) && r.jitRegCallable(e.callee, e.cl, e.rc, int(w.X())) && native(e.cl) {
			return true
		}
	}
	return false
}

// jitRegCallTier is the tier-up of cl's function, its register code c, at a
// call Go makes of it while it has no code (jitRegEnter): what its runs
// since the last spent of its budget -- each its length -- counted by the
// feedback dispatcher's returns (nativegen's feedback.go, regTickRet),
// which send its next call here once they have counted the runs the budget
// had left (jitRegArm). It returns the code compiled, nil where there is
// none yet.
func (r *Runtime) jitRegCallTier(cl *closure, c *regCode) *jitRegEntry {
	cc := cl.closureCode
	work := max(cc.jitRegTickSet-cc.jitRegTick, 1)
	if life := r.jitRegLifeIfAny(cl); life != nil && life.fedArmed {
		// The runs left of the feedback's budget spent (jitRegArmFed):
		// asked again at this call, unknown to its native callers.
		life.fedArmed = false
		cc.jitInKnown = false
	}
	if r.blDueN != 0 {
		// The templates whose baseline budget the handlers spent
		// (blDue): asked for at this stop of Go's.
		r.blDrain()
	}
	if cc.blLeft < 0 && cc.jitBL == nil {
		// Spent and still waiting for its batch: asked for again at this
		// check, which counts towards the batch once more.
		r.blDueOf(cc)
	}
	if s := r.jit; s != nil && s.blOnly {
		// No other tier: nothing more counted for one.
		cc.jitRegTick, cc.jitRegTickSet = math.MaxInt64, math.MaxInt64
		cc.jitEnters = cc.jitReg != nil
		return nil
	}
	if !r.jitEnabled || cc.jitRegRefused || !jitRegCalled(cl, c) {
		// Never compiled for its calls: they count nothing more.
		cc.jitRegTick, cc.jitRegTickSet = math.MaxInt64, math.MaxInt64
		cc.jitEnters = cc.jitReg != nil
		return nil
	}
	if life := r.jitRegLifeOf(cl); cc.jitReg == nil && life.warming && !life.invalid && !life.requested && r.jitRegForwardWaits(cl, c) {
		// A forwarder whose caller warms toward a compile of its own,
		// which takes it as its callee: its budget counted again, the call
		// the interpreter's.
		if life.tierBudget -= work; life.tierBudget <= 0 {
			life.tierBudget = jitRegBudget(r.jitCallThreshold, c)
			jitRegTierMark(cl.closureCode, life, jitFeedbackMark(cl))
			r.jitMarkTaken(cl)
		}
		r.jitRegArm(cl, c)
		return nil
	}
	e := r.jitRegHot(cl, c, work)
	if e == nil {
		r.jitRegArm(cl, c)
	}
	return e
}

// jitRegForwardWaits reports whether cl's function, of register code c, is
// a forwarder -- f.apply(this, arguments), its arguments handed on
// (jitRegForwards) -- whose forwards are settled, each apply_args of its
// code learned to call one function natively (jitRegForwardSeen, which the
// interpreter feeds, jitRegApplyMet), called by a register frame whose
// function has no code yet and warms toward a compile of its own: that
// compile, by the caller's budget or at its loop by on-stack replacement,
// takes the forwarder as its callee -- inlined with its one function, or
// compiled for it as a native callee -- as V8's optimizing compile inlines
// a forwarder into its caller. Compiled on its own budget first, a
// forwarder entered from the interpreter at each call was judged slow for
// its few instructions a call, the interpreter running it until the caller's
// compile, which then compiled it again inlined: Octane's Box2D, its
// classes' constructors K.b2X.apply(this, arguments), six compiles more a
// run. Called from anywhere else -- a caller with code, Go, a built-in, a
// caller never compiled -- it is compiled on its own budget.
func (r *Runtime) jitRegForwardWaits(cl *closure, c *regCode) bool {
	i := r.frameDepth - 1
	if i >= 0 && i >= r.jitLazyTop && r.frameAt(i).cl == cl {
		// Its own frame, a call's check at its entry: the caller's is the
		// one below. The baseline tier's checks at a call that makes no
		// frame (nativeJITCall's, regConstruct's, regApplyArgs') are
		// made in the caller's, the top one; looked for below it, the
		// caller was its caller's, and the forwarder never waited.
		i--
	}
	if i < 0 || i < r.jitLazyTop || !jitRegForwards(cl) {
		return false
	}
	l := r.jit.regLearned[r.jitRegKeyOf(cl)]
	if l == nil || len(l.callSites) != len(c.rc.Code) {
		return false
	}
	for rpc, w := range c.rc.Code {
		if w.Op() == bytecode.RApplyArgs && l.callSites[rpc] != jitCallNative {
			return false
		}
	}
	g := r.frameAt(i)
	if g.cl == nil || g.cl == cl || g.cl.reg == nil || g.cl.closureCode == nil {
		return false
	}
	life, at := r.jitRegLifeOf(cl), r.jitRegLifeIfAny(g.cl)
	if at == nil || !at.warming {
		// Its runs counting toward its first sample, which begins its
		// budget (jitRegArm, jitRegHot): warming too, where its calls are
		// compiled for at all.
		if !jitRegCalled(g.cl, g.cl.reg) {
			return false
		}
		at = r.jitRegLifeOf(g.cl)
	}
	k := slices.IndexFunc(life.fwdWaited, func(w jitFwdWait) bool { return w.fn == g.cl.fn })
	if k >= 0 && life.fwdWaited[k].over {
		return false
	}
	// The caller's warm-up, live while it spends its own budget toward a
	// compile; over for good at the first of: code of its own, a refusal,
	// a compile of it queued in the background, its compile put off for
	// want of room (deferred), a deoptimization since the wait
	// began -- so that a caller whose compile keeps being delayed does not
	// keep the forwarder in the interpreter. A loop's frame whose budget
	// its back edges spent (requested) is warming still: its urgency, and
	// then its compile for the loop, come of its own budget.
	gc := g.cl.closureCode
	over := gc.jitReg != nil || gc.jitRegRefused || r.jit.regPendingJobs[r.jitRegKeyOf(g.cl)] != nil ||
		at.deferred && at.generation == r.jit.generation ||
		k >= 0 && life.fwdWaited[k].deopts != at.deopts
	switch {
	case k < 0 && over:
		life.fwdWaited = append(life.fwdWaited, jitFwdWait{fn: g.cl.fn, over: true})
		return false
	case k < 0:
		life.fwdWaited = append(life.fwdWaited, jitFwdWait{fn: g.cl.fn, deopts: at.deopts})
		return true
	case over:
		life.fwdWaited[k].over = true
		return false
	}
	return true
}

// jitFwdWait is a caller of a forwarder whose warm-up the forwarder waited
// for (jitRegForwardWaits): the caller's function, how many times its code
// had been deoptimized when the wait began, and whether the wait is over,
// for good.
type jitFwdWait struct {
	fn     *bytecode.Function
	deopts uint16
	over   bool
}

// jitRegScopedTier is jitRegCallTier at a call Go makes of cl's function,
// its register code c, on a frame with a this binding its code is not
// entered with from Go (regEnterScoped): a derived constructor's, which
// super() binds, or an arrow's that shares one. Its runs spend its budget
// as any function's returns do, and it is compiled once the budget is
// spent, for its native callers, which construct or call it with the
// binding in their context; the call itself is the interpreter's. Its
// returns had counted the runs and nothing spent them: a derived
// constructor was never compiled on its own budget, and its native
// callers, waiting on that budget to call it natively
// (jitRegLongWarming), made every construction of it through Go -- AWFY's
// Json's JsonString, JsonNumber, JsonArray and JsonObject, Havlak's
// IdentitySet and IdentityDictionary.
func (r *Runtime) jitRegScopedTier(cl *closure, c *regCode) {
	if e := cl.closureCode.jitReg; e != nil && !e.frameOnly && !r.jitRegLetGoOf(cl, e) {
		// Code, which its native callers call.
		return
	}
	r.jitRegCallTier(cl, c)
}

// jitRegArm has the feedback dispatcher's returns count the runs of cl's
// function, its register code c, that are left of its budget, each its
// length, and its calls go on in their tiers until they have: then they
// send its next call to Go (jitEnters, jitRegCallTier). Where the budget
// is not counted yet -- no first call, a refusal of host operations
// alone -- the next run's return does.
func (r *Runtime) jitRegArm(cl *closure, c *regCode) {
	cc := cl.closureCode
	left := int64(1)
	life := r.jitRegLifeOf(cl)
	// The runs counted since the last, kept for the calls of it native
	// callers make while it warms (jitRegInvoked).
	life.invoked = jitRegInvoked(cl, life)
	if life.warming || life.invalid {
		left = max(life.tierBudget, 1)
	}
	jitRegArmTicks(cc, left)
	cc.jitEnters = cc.jitReg != nil || r.jit.regPendingJobs[r.jitRegKeyOf(cl)] != nil
	if cc.jitEnters && r.jitRegQueuedByJitIn(cl, false) {
		r.jitRegArmQueued(cl, life)
	}
}

// jitQueuedPeriod is how many runs of a function whose compile is queued in
// the background, run by jitIn meanwhile (jitRegArmQueued), its returns
// count between the calls of Go that look at the compile.
const jitQueuedPeriod = 16

// jitRegQueuedByJitIn reports whether cl's function, whose compile is
// queued in the background -- for its native callers (callee), or one
// they know (jitInKnown) -- is run by jitIn while it waits: one with no
// code, register code jitIn runs, in a runtime whose handlers make such
// calls (jitInOn).
func (r *Runtime) jitRegQueuedByJitIn(cl *closure, callee bool) bool {
	cc := cl.closureCode
	return cc != nil && cc.jitReg == nil && cc.reg != nil && cc.reg.jitIn && (callee || cc.jitInKnown) &&
		r.jit.regPendingJobs[r.jitRegKeyOf(cl)] != nil && r.jitInOn()
}

// jitRegArmQueued has the native callers of cl's function, life its state,
// whose compile is queued in the background (jitRegQueuedByJitIn), call it
// by jitIn while it waits, its returns counting jitQueuedPeriod runs: their
// end sends one call to Go (jitEnters), which counts their work toward the
// compile (jitRegWaited), installs it where it is done (jitDrain) and arms
// the count again where it is not. Its calls had all gone to Go while it
// was queued, about 250 ns each: 24,500 of Typescript's first run in the
// background, 6,700 of Gameboy's.
func (r *Runtime) jitRegArmQueued(cl *closure, life *jitEntry) {
	cc := cl.closureCode
	life.invoked = jitRegInvoked(cl, life)
	n := int64(1)
	if c := cl.reg; c != nil {
		n = regWork(c)
	}
	jitRegArmTicks(cc, jitQueuedPeriod*n)
	cc.jitInKnown, cc.jitEnters = true, false
}

// jitRegArmFed has the feedback dispatcher's returns count the runs of cl's
// function, its register code c and life its state, left of the
// feedback's budget (jitBudgetForFeedback, jitRegFedOwn), each its length,
// as jitRegArm counts those left of its tier's: their end sends its next
// call to Go, which makes it unknown to its native callers again
// (jitRegCallTier, life's fedArmed), so that the call's ask
// (jitRegNativeCalleeN) finds it fed.
func (r *Runtime) jitRegArmFed(cl *closure, c *regCode, life *jitEntry) {
	cc := cl.closureCode
	life.fedArmed = true
	life.invoked = jitRegInvoked(cl, life)
	n := regWork(c)
	left := jitBudgetForFeedback - life.invoked*n
	if left <= 0 {
		// Emptied since, and not fed again: asked after each run.
		left = n
	}
	jitRegArmTicks(cc, left)
	cc.jitEnters = cc.jitReg != nil || r.jit.regPendingJobs[r.jitRegKeyOf(cl)] != nil
	if cc.jitEnters && r.jitRegQueuedByJitIn(cl, false) {
		r.jitRegArmQueued(cl, life)
	}
}

// jitRegHot spends work of the budget of cl's function, its register code
// c, at a sample, and returns its code: compiled once the budget is spent
// (jitRegWarmUp), nil before and where it is not compiled. Code that
// learned what to be compiled again for is, if that is due
// (jitRegLearnedDue).
func (r *Runtime) jitRegHot(cl *closure, c *regCode, work int64) *jitRegEntry {
	if r.jit != nil && r.jit.inFlight() {
		// A check: compiles in the background that are done installed
		// (jitDrain), and the sample's work counted toward the function's
		// if one waits (jitRegWaited).
		r.jitDrain()
		r.jitRegWaited(cl, work)
	}
	cc := cl.closureCode
	if cc.jitRegRefused {
		return nil
	}
	if e := cc.jitReg; e != nil {
		if e.parked != nil {
			// Parked as the runtime returned to its host (jitRegUnpark).
			r.jit.jitRegUnpark(e)
		}
		switch {
		case !e.invalid && e.code != nil && e.cached && e.frameOnly && r.jitFrameFn != cl.fn:
			// Code for a frame's loop alone, which a call does not enter:
			// the function's code is compiled now, in its place (below).
			// Its frames' loops go on in it until then.
		case !e.invalid && e.code != nil && e.cached:
			if e.life.reopt && r.jitRegLearnedDue(cl, e) {
				if ne := r.jitRegReoptimize(cl, c, e, -1); ne != nil {
					return ne
				}
			}
			return e
		case !r.jitRegLetGoOf(cl, e):
			cc.setJITReg(nil)
		}
	}
	life := r.jitRegLifeOf(cl)
	frameOnly := false
	switch {
	case life.requested && !life.invalid && r.jitRegFrameOnlyJob(cl) != nil:
		// Asked for, and the code for a frame's loop alone being compiled
		// in the background: nothing asked meanwhile, the urgency where it
		// is, the request kept -- answered at the call after its install
		// (below). A call or a check that asked again had taken the job
		// back onto the runtime's goroutine at the second ask, and a call's
		// ask had ended the request, the function warming up a fresh budget
		// before it asked again.
		return nil
	case life.requested && !life.invalid && r.jitFrameFn != cl.fn:
		// Asked for at a back edge's check: compiled at this, its next
		// call, as V8's tiering request is at the function's next call
		// (js-function.cc's RequestOptimization sets the dispatch entry to
		// the tiering builtin).
	case life.requested && !life.invalid:
		// Asked for, and a frame still in a loop at a back edge's check:
		// each time the work since the last such raise is spent, the
		// function's OSR urgency rises (tiering-manager.cc's
		// MaybeOptimizeFrame, TryIncrementOsrUrgency); once past the
		// loop's depth, the loops it is inside of (the interpreter's
		// JumpLoop), the code compiled is the function's for that loop's
		// frames alone (frameOnly).
		if life.osrBudget -= work; life.osrBudget > 0 {
			return nil
		}
		life.osrBudget = r.jitRegOSRBudget(c)
		if life.osrUrgency < 0xff {
			life.osrUrgency++
		}
		// The budget is the function's. An inner loop can spend nearly
		// all of it and the outer loop cross its end just as the frame
		// returns. Wait one more check on a move back to an earlier
		// header. A later loop can be the next part of the work and
		// needs no delay. Keep the raise to bound the wait.
		if life.osrUrgency == 1 && life.osrRequestPC > uint32(r.jitFramePC) {
			return nil
		}
		if int(life.osrUrgency) <= regLoopDepth(c, r.jitFramePC) {
			return nil
		}
		frameOnly = true
	case life.invalid:
		// Invalidated: compiled again once a fresh budget is spent.
		if !r.jitRegWarmUp(cl, c, life, work) {
			return nil
		}
	case !life.warming:
		// Its first sample: its budget begins, and the sample's work is
		// spent of it at once -- but where every call compiles. Not spent,
		// a call's first sample lost the run it counted, as a loop's had
		// lost a full budget of back edges before its back edges were
		// counted (jitRegEdgeWork).
		life.warming = true
		life.tierBudget = jitRegBudget(r.jitCallThreshold, c)
		if cc.jitFedWas != 0 {
			// Its caches emptied before it: fed again as it is spent
			// (idleRefeed).
			life.refeed = life.tierBudget
		}
		jitRegTierMark(cl.closureCode, life, jitFeedbackMark(cl))
		r.jitMarkTaken(cl)
		if r.jitCallThreshold > 1 && !r.jitRegWarmUp(cl, c, life, work) {
			return nil
		}
	case !r.jitRegWarmUp(cl, c, life, work):
		return nil
	}
	if !frameOnly && r.jitRegHostOnlySame(cl, c) {
		// Refused for host operations alone, and nothing it was judged on
		// has changed: its budget begins again, and nothing is asked. The
		// budget an invalidation began is spent too: held invalid still,
		// the function would find that one spent at its every call.
		life.warming, life.invalid = false, false
		return nil
	}
	if !jitRegTakes(cl, c) {
		cc.jitRegRefused = true
		return nil
	}
	if !frameOnly && r.jitFrameFn == cl.fn && jitRegCalled(cl, c) && !r.jitTest.osrAtCompile {
		// Spent by a frame's back edges in a loop, which a function's
		// code has no entry at: its code asked for, compiled at its next
		// call (above), the frame going on in the interpreter -- as V8's
		// tick that decides to optimize requests the function's code and
		// returns (MaybeOptimizeFrame's Optimize). A later check's urgency
		// compiles code for the frame's loop, should it still be there.
		// Asked for after a deoptimization too, its fresh budget spent:
		// warmed up (invalid no more), as V8's tick after a deoptimization
		// requests the function's code anew.
		life.osrRequestPC = uint32(r.jitFramePC)
		life.requested, life.osrUrgency, life.osrBudget = true, 0, r.jitRegOSRBudget(c)
		life.invalid = false
		cc.jitEnters = true
		return nil
	}
	var submitted uint64
	if r.jit != nil {
		submitted = r.jit.bgSubmitted
	}
	r.jitFrameOnly = frameOnly
	e := r.jitRegFor(cl, c)
	r.jitFrameOnly = false
	switch {
	case e == nil:
		asked := life.requested && !frameOnly
		if asked {
			life.requested = false
		}
		if life.deferred && life.generation == r.jit.generation || !jitCompiles(cl.fn, r.jitBudget()) {
			// No room for it now: it warms up again, and is asked for again
			// once it has spent another budget (jitRegArmEdges, jitRegArm)
			// -- which then costs a lookup until the cache lets code go
			// (jitRegForAs). Its budget left spent, every back edge's check
			// and every call Go made for it asked again: millions of asks
			// in a run whose JIT memory was full. Code for a frame's loop
			// asked for by its urgency waits the same.
			life.tierBudget = jitRegBudget(r.jitCallThreshold, c)
			jitRegTierMark(cl.closureCode, life, jitFeedbackMark(cl))
			r.jitMarkTaken(cl)
			if frameOnly {
				life.osrBudget = life.tierBudget
			}
			return nil
		}
		if j := r.jit.regPendingJobs[r.jitRegKeyOf(cl)]; j != nil {
			if r.jit.bgSubmitted == submitted {
				// Asked for again, a budget more spent waiting: taken back,
				// made here, at the second ask if no worker has begun it.
				if j.asked++; j.asked >= jitTakeBackAsks && r.jitRegTakeBack(j) {
					if e := cc.jitReg; e != nil && !e.invalid && e.code != nil {
						return e
					}
					return nil
				}
			}
			// Compiled in the background: installed at a later check --
			// any call of it, the interrupt budget's checks of its loops,
			// any other function's -- and asked for again once it has
			// spent a budget more, as V8 begins a function's interrupt
			// budget anew while its compile is under way. Its budget left
			// spent, each of its loops' back edges had been a check, a
			// call of Go, until the code was installed: the waiting
			// slower than the interpreter.
			life.tierBudget = jitRegBudget(r.jitCallThreshold, c)
			jitRegTierMark(cl.closureCode, life, jitFeedbackMark(cl))
			r.jitMarkTaken(cl)
		} else if asked && r.jit.jobsFull() {
			// A call answered the request, but found no room in the
			// queue. Keep asking at calls. Give this frame a fresh
			// budget of back edges, as a queued compile gets: the work
			// of earlier frames must not turn the next short loop into
			// a compile for that loop alone.
			life.requested = true
			life.osrUrgency = 0
			life.osrBudget = jitRegBudget(r.jitCallThreshold, c)
			cc.jitRegEdges, cc.jitRegEdgesSet = life.osrBudget, life.osrBudget
		}
		return nil
	case e.code == nil && e.frameOnly:
		// Code for the frame's loop alone refused: the function's code
		// is still compiled at its next call (jitRegForAs), and the
		// refusal kept answers the loop's checks meanwhile.
		return nil
	case e.code == nil:
		// Refused for good, but for host operations alone, asked again once
		// a budget more is spent (jitRegCompile).
		cc.jitRegRefused = !e.hostOnly
		life.warming = false
		r.jit.regForgetTopLevel(e)
		return nil
	case e.invalid:
		// Invalid at its install (jitDepsCommit).
		return nil
	}
	cc.setJITReg(e)
	r.jitBridgeLink(cl, c)
	return e
}

// jitRegFrameOnlyJob is the compile in the background of code for a
// frame's loop alone of cl's function (jitRegEntry's frameOnly) that is
// queued or under way, nil for none.
func (r *Runtime) jitRegFrameOnlyJob(cl *closure) *jitRegJob {
	if r.jit == nil {
		return nil
	}
	if j := r.jit.regPendingJobs[r.jitRegKeyOf(cl)]; j != nil && j.e.frameOnly {
		return j
	}
	return nil
}

// jitRegBudget is the work the interpreter does with c's function before it
// is compiled, or compiled again: calls invocations, each its length
// (regWork).
func jitRegBudget(calls uint16, c *regCode) int64 {
	return int64(max(calls, 1)) * regWork(c)
}

// regWork is the work of a run of c's function that returns at its end,
// which its return counts (regTickRet): the length of the code a run can
// reach (RegCode's Reach), past which lies only the ret_undef that ends
// every body, after a ret, or the like. A budget of invocations is that
// many of it.
func regWork(c *regCode) int64 { return rcWork(c.rc) }

// rcWork is regWork of register code rc.
func rcWork(rc *bytecode.RegCode) int64 {
	if n := rc.Reach; n > 0 {
		return int64(n)
	}
	return int64(max(len(rc.Code), 1))
}

// jitRegOSRBudget is the work a requested function's frames' back edges do
// between the checks that raise its OSR urgency (jitEntry's requested):
// jitInvocationsForOSR invocations, in the proportion to the
// runtime's budget for a compile that V8's are, each its length.
func (r *Runtime) jitRegOSRBudget(c *regCode) int64 {
	calls := max(int(r.jitCallThreshold)*jitInvocationsForOSR/jitInvocationsForCompile, 1)
	return jitRegBudget(uint16(calls), c)
}

// jitRegWarmUp spends work of the budget life holds for cl's function, its
// register code c, which has no valid code: before its first compile, or
// invalidated (jitRegInvalidate). It reports whether the budget is spent
// with the function's caches' feedback unchanged since it began, or
// changed at least jitICThreshold invocations' worth of work before: a
// change leaves that much to spend after it, counted from the change
// where a fill noted it (jitICChanged) and from the check otherwise. However
// often the function deoptimized, it is compiled again: what ends a loop of
// deoptimizations is each one's widening of the site it failed at
// (jitRegSiteDeopted).
//
// Counting the raise from the change compiles a function whose caches
// changed early in its budget sooner than a raise from the check would. In
// a large program that is less code run in the interpreter: Octane's
// Typescript compiles more in its first run, about what it saves there in
// the interpreter, and runs fewer instructions over its first six and
// twenty runs and over the twenty after them; Gameboy runs about 1% fewer
// over six. It costs programs whose functions then meet shapes their code
// was compiled without: their deoptimizations and compiles again make Web
// Tooling's coffeescript, typescript and babel-minify run 1% to 2% more
// instructions, about as much as espree, buble and others save. A
// function whose sites first fill early and settle -- source-map's
// eachMapping, its callbacks' shapes met in its first runs -- is
// compiled sooner, and the program gains little for it: under half a per
// cent of its instructions, no more than its runs vary by.
func (r *Runtime) jitRegWarmUp(cl *closure, c *regCode, life *jitEntry, work int64) bool {
	if life.tierBudget -= work; life.tierBudget > 0 {
		return false
	}
	if h := r.jitTest.markCheck; h != nil {
		h(cl)
	}
	m, refeed := jitFeedbackMark(cl), life.refeed
	if refeed != 0 {
		// Emptied since (idleRefeed).
		if !jitRegFedAgain(cl.closureCode, refeed-life.tierBudget) {
			// Asked again after a run's work more.
			more := regWork(c) - life.tierBudget
			life.tierBudget += more
			life.refeed += more
			life.tierChange += more
			return false
		}
		life.refeed = 0
		if life.tierChanged && m == life.tierChangeMark && refeed-life.tierChange <= jitBudgetForFeedback {
			// All its caches learned after was in the work that feeds them
			// again.
			jitRegTierMark(cl.closureCode, life, m)
			r.jitMarkTaken(cl)
			return true
		}
	}
	if jitRegMarkMoved(cl, life, m) && !r.jitTest.noteOnly {
		left := jitRegBudget(r.jitICThreshold, c)
		if life.tierChanged && m == life.tierChangeMark {
			// The work done since the change, tierBudget then less now.
			// A change no fill noted after it moved the mark on, and the
			// raise counts from here.
			left -= max(life.tierChange-life.tierBudget, 0)
		}
		jitRegTierMark(cl.closureCode, life, m)
		r.jitMarkTaken(cl)
		if left > 0 {
			life.tierBudget = left
			return false
		}
	}
	return true
}

// jitICChanged counts a learning of a cache of cl's function (jitLearned)
// -- a fill that learned a shape, a holder or that the site gives up,
// which regFilled saw r count, learns since the fill's caller read it --
// and puts r's count back to learns. While the function spends a budget
// before its compile (jitRegWarmUp), the work its compile waits for after
// the change is counted from here, as V8's NotifyICChanged raises a
// function's budget at the change itself.
func (r *Runtime) jitICChanged(cl *closure, learns uint32) {
	r.jitLearns = learns
	cl.jitLearned++
	if r.jit == nil {
		return
	}
	life := r.jitRegLifeIfAny(cl)
	if life == nil || !life.warming && !life.invalid {
		return
	}
	// What is left of the budget now: the runs and back edges counted
	// since the last sample, not yet spent of it (jitRegTicked,
	// jitRegEdgeWork), taken off.
	left := life.tierBudget
	if cc, c := cl.closureCode, cl.reg; cc != nil && c != nil {
		left -= jitRegTicked(cc) + jitRegEdgeWork(cc)
	}
	life.tierChange, life.tierChanged, life.tierChangeMark = left, true, jitFeedbackMark(cl)
	r.jit.icChanges++
}

// jitRegTierMark makes m, the mark of cl's caches (jitFeedbackMark,
// jitLearnedMark), life's tierMark, and cc, cl's template, the one it was
// taken from (tierMarkOf); no change of its caches is noted since.
func jitRegTierMark(cc *closureCode, life *jitEntry, m uint64) {
	life.tierMark, life.tierMarkOf, life.tierChanged = m, weak.Make(cc), false
}

// jitMarkTaken calls the test's markTaken, if any, where the tier has
// taken the mark of cl's caches (jitRegTierMark) outside a check: a check
// takes it with what markCheck saw (jitRegMarkMoved).
func (r *Runtime) jitMarkTaken(cl *closure) {
	if h := r.jitTest.markTaken; h != nil {
		h(cl)
	}
}

// jitRegMarkMoved reports whether m, the mark of cl's caches now, says they
// learned something since life's tierMark was taken: on the template the
// mark was taken from, a mark that differs. Another template's -- a later
// run of the same code, a kept Program's run again, whose caches fill anew
// from none -- says nothing of learning: it is the mark from then on, and
// the budget's verdict stands. Compared across templates, every run's
// caches refilling had raised the budget again at each check: a function
// called a few hundred times a run, its budget counted by its returns
// under native callers' calls (jitIn) and checked once spent, spent each
// raised budget past its run's end and never compiled again after its
// second deoptimization -- React DOM's renderer in the fresh suite's
// ProgramBundle.
func jitRegMarkMoved(cl *closure, life *jitEntry, m uint64) bool {
	if m == life.tierMark {
		return false
	}
	if life.tierMarkOf.Value() != cl.closureCode {
		jitRegTierMark(cl.closureCode, life, m)
		return false
	}
	return true
}

// jitRegInvalidate invalidates e, cl's function's code, after a
// deoptimization: Go enters it no more, nor do native callers call it (its
// link), and the interpreter runs the function until it has spent a fresh
// budget (jitRegWarmUp), what its caches learn meanwhile delaying the
// compile. Runs of the code under way go on in it until they next leave it.
// why is what failed, and at where, for the tier trace (JITTierEvent's
// Reason, At and PC). Code for on-stack replacement and its function's
// code, compiled from no more learning than it, are one speculation:
// where the first fails, the second would at the same site, and is
// invalidated with it, so that one change of feedback costs one
// deoptimization and the function's code compiled next has what it
// taught. A failure of the function's code inside one of its loops
// invalidates the function's code for that loop built from no more
// learning, which has the same site, as V8's deoptimizer marks the code
// for on-stack replacement of each loop that holds the exit
// (DeoptAllOsrLoopsContainingDeoptExit); its code for its other loops
// stays.
func (r *Runtime) jitRegInvalidate(cl *closure, e *jitRegEntry, why string, at jitTierSite) {
	life := e.life
	if life == nil || e.code == nil {
		return
	}
	if life.deopts < ^uint16(0) && why != jitBreakWhy {
		life.deopts++
	}
	s := r.jit
	cc := cl.closureCode
	if !e.invalid {
		e.invalid = true
		e.setBridgeWord()
		fe := e
		if e.osrAt != 0 {
			if o := s.regCache[e.key]; o != nil && o != e && !o.invalid && o.code != nil && o.learned <= e.learned {
				o.invalid = true
				o.setBridgeWord()
				fe = o
			}
		} else if c := cl.reg; c != nil {
			for _, o := range e.loopCodes() {
				if !o.invalid && o.code != nil && o.learned <= e.learned && (at.root < 0 || regLoopHolds(c, o.osrAt, at.root)) {
					o.invalid = true
				}
			}
		}
		if s.regCache[fe.key] == fe {
			s.regLinkUpdate(fe.key, nil)
		}
		s.invalidated++
		if cc != nil && cc.jitReg == fe {
			cc.setJITReg(nil)
		}
		if c := cl.reg; c != nil {
			if s.jitInvalidatesLife(fe) {
				life.invalid, life.warming, life.reopt, life.learning = true, true, false, false
				// The function's code the cache holds, where the code
				// invalidated was a loop's whose function code stays valid:
				// its word from its state now.
				r.jit.jitBridgeWordOf(life)
				// A request goes with it, as the deoptimizer resets the
				// function's tiering requests and its budget.
				life.requested = false
				life.tierBudget = jitRegBudget(r.jitCallThreshold, c)
				jitRegTierMark(cl.closureCode, life, jitFeedbackMark(cl))
				r.jitMarkTaken(cl)
			}
			if h := r.jitTierHook(); h != nil {
				r.jitTierInvalidated(h, cl, c, e, why, at, life.tierBudget)
			}
		}
	}
}

// jitInvalidatesLife reports whether invalidating fe, code of its
// function's, puts the function back to warming (jitRegInvalidate): fe is
// the code the cache holds for the function, or code for one of its loops
// (its life's osr), or the cache holds no valid code for it. Not code that
// newer code the cache holds has replaced, whose frames run on in it: that
// newer code stays valid, entered by Go and called by native callers, and
// the state its install set -- compiled again for what it learned while
// it was compiled (the background install's learned) -- stays with it.
// Reset by the old code's deoptimization, the newer code had run with
// nothing asking it to be compiled again, its learning left unused: a
// bundle's read of an export's getter Go made 300,000 times a run so.
func (s *jitState) jitInvalidatesLife(fe *jitRegEntry) bool {
	cur := s.regCache[fe.key]
	return cur == nil || cur == fe || cur.invalid || cur.code == nil || fe.osrAt != 0 && slices.Contains(fe.loopCodes(), fe)
}

// jitRegReopt marks e, cl's function's code, to be compiled again for what
// it learned at its calls of Go or its exits (jitRegCallSeen), no
// deoptimization: it stays valid, entered by Go and called by native
// callers, as V8's code runs on with feedback it was not compiled for, and
// is compiled again once it has spent a budget since with nothing learned
// meanwhile (jitRegLearnedDue) -- at a sample, or in a run, at an exit or a
// loop's poll (jitRegGoOnAt, jitRegLeft), which goes on in the new code.
func (r *Runtime) jitRegReopt(cl *closure, e *jitRegEntry) {
	if e.invalid || e.life == nil {
		return
	}
	e.life.reopt, e.life.reoptStuck = true, false
	e.life.reoptAsks++
	// Counted at the loops' polls: the next spent budget is one.
	r.edgeStamp = 0
	r.jit.jitBridgeWordOf(e.life)
}

// jitRegLearnedDue reports whether e's code, cl's function's, valid, is due
// to be compiled again for what it learned (jitRegReopt): once it has spent
// a budget since it began to learn (jitRegSpent), with nothing learned
// meanwhile (jitLearnedMark), which raises what is left. Not while a native
// call of it has not returned (regCalled), which finds its code in the
// cache (jitRegLevelAt), nor while it is compiled in the background; but
// while Go finishes levels of it, or runs it, which go on in their own
// code, as V8 installs new code while older frames are in the old.
func (r *Runtime) jitRegLearnedDue(cl *closure, e *jitRegEntry) bool {
	return r.jitRegLearnedDueWith(cl, e, len(r.jit.ssaCtxs), 0)
}

// jitRegLearnedDueWith is jitRegLearnedDue for a call of Go whose leaving
// unwinds the native calls in the contexts from limit on
// (jitRegCompileDueNow): not while a native call of e's code in one below
// limit has not returned. pending is the work the run's stretch under way
// has done natively, which its end will count (jitRegRunWork): counted at
// each call of Go, as V8's optimized code spends its function's budget at
// each JumpLoop, not only where the stretch ends -- at an exit, or at a
// poll the varied interrupt budget makes -- a loop that learned at its
// calls of Go and runs on natively was compiled again for it a budget
// after its first poll or later, wherever that came: Go made 4,237 of a
// loop's constructions of arrays at one sequence of budgets, 730 at
// another, before its code was compiled again to make them from pools.
func (r *Runtime) jitRegLearnedDueWith(cl *closure, e *jitRegEntry, limit int, pending int64) bool {
	life := e.life
	if e.invalid || e.code == nil || life == nil || !life.reopt {
		return false
	}
	c := cl.reg
	if c == nil {
		return false
	}
	if life.learning && !life.reoptNow {
		spent := r.jitRegSpent(c, e) + pending
		if spent-life.tierBase < life.tierBudget && jitLearnedCount(life) == life.tierLearned {
			return false
		}
	}
	if r.jit.regPendingJobs[e.key] != nil || r.jit.regCalledBelow(e, limit) {
		return false
	}
	if life.reoptNow {
		// No feedback to settle: due at once (jitRegInlineDue).
		life.reoptNow = false
		return true
	}
	spent := r.jitRegSpent(c, e) + pending
	if !life.learning {
		life.learning, life.tierBase = true, spent
		jitRegTierMark(cl.closureCode, life, jitLearnedMark(cl, life))
		r.jitMarkTaken(cl)
		life.tierBudget, life.tierLearned = jitRegBudget(r.jitCallThreshold, c), jitLearnedCount(life)
		return false
	}
	if n := jitLearnedCount(life); n != life.tierLearned {
		// Learned more since its budget began: what is left raised to
		// jitICThreshold invocations' worth from now, as V8's
		// NotifyICChanged raises a function's budget when its feedback
		// changes. Noticed only once the budget was spent, the raise
		// counted from then: a loop that learned its second call of Go a
		// turn after its first spent a budget, then another, before it
		// was compiled again for both.
		life.tierBudget = max(life.tierBudget-(spent-life.tierBase), jitRegBudget(r.jitICThreshold, c))
		life.tierBase, life.tierLearned = spent, n
		jitRegTierMark(cl.closureCode, life, jitLearnedMark(cl, life))
		r.jitMarkTaken(cl)
		return false
	}
	if spent-life.tierBase < life.tierBudget {
		return false
	}
	if h := r.jitTest.markCheck; h != nil {
		h(cl)
	}
	if m := jitLearnedMark(cl, life); jitRegMarkMoved(cl, life, m) {
		life.tierBudget = max(life.tierBudget-(spent-life.tierBase), jitRegBudget(r.jitICThreshold, c))
		life.tierBase, life.tierMark = spent, m
		return false
	}
	return true
}

// jitRegSpent is the work e's function has done since its code was first
// compiled: its invocations, each its length -- Go's entries at its start,
// native callers' calls through its link, the runs the interpreter went on
// with after the code left, the calls Go made without entering it
// (slowCalls) -- the work its native stretches did (jitRegStretchWork) and
// its native calls between their calls of Go (jitRegCalleeProfit's
// calleeWork), and the interpreter's in its loops before Go entered them
// (jitEntry's osrWork).
func (r *Runtime) jitRegSpent(c *regCode, e *jitRegEntry) int64 {
	return r.jitRegSpentLen(regWork(c), e)
}

// jitRegSpentLen is jitRegSpent for a function whose run that returns at
// its end does work n (regWork).
func (r *Runtime) jitRegSpentLen(n int64, e *jitRegEntry) int64 {
	life := e.life
	calls := life.starts + life.goOns + life.slowCalls
	if l := r.jit.regLinkFor(e); l != nil {
		calls += l.in
	}
	st := &life.ssaStats
	return int64(calls)*max(n, 1) + int64(st.work+st.calleeWork+life.bridgeWork) + life.osrWork
}

// jitRegAge is the work e, cl's function's code c, has done since it was
// placed (jitRegEntry's spentAt): its function's work since then
// (jitRegSpent).
func (r *Runtime) jitRegAge(c *regCode, e *jitRegEntry) int64 {
	return max(r.jitRegSpent(c, e)-e.spentAt, 0)
}

// jitRegReoptimize compiles cl's function's register code c again for what
// e, its code, learned, and returns the new code, which replaces e in the
// cache, its link and its closure's (jitRegCached): runs in e go on in it
// until they next leave it -- one Go goes on with now at register pc at,
// where at is not -1 (jitRegGoOnAt). nil where it was not compiled again:
// no room, or a compile in the background, after which it is asked again
// once a budget more is spent; or a refusal, which keeps e, not asked
// again for what it has learned so far.
func (r *Runtime) jitRegReoptimize(cl *closure, c *regCode, e *jitRegEntry, at int) *jitRegEntry {
	life := e.life
	// The frames that go on in the new code after the calls they are in,
	// at entries of it (resumed), as V8's compile for a frame is asked with
	// its bytecode offset: the code is built with no entry after a call
	// until Go has gone on there (ssa.Func's Unresumed). The one Go goes on
	// with now, at: wherever that is, as the call it went on after may be
	// one the new code makes natively, learned for it. Compiled without it,
	// it was compiled again at once with it (jitRegResumeSeen) -- zlib's
	// loop of ten thousand instructions twice, in a row, at each compile
	// for what it learned. And the runs of e's code Go is inside, after
	// their calls of Go, where e has no entry. Not a loop's header, which
	// the function's code has no entry at (ssa.Func's Unentered): a frame
	// there goes on in the code for on-stack replacement at that loop
	// (jitRegLoopCode). Nor inside a loop e's code peeled, past its header,
	// where one of those runs waits: its native code goes on after the call
	// without an entry, and an entry there would leave the loop unpeeled in
	// this compile and every one after (jitDriveStepBegin's gone).
	if life != nil && at >= 0 && !slices.Contains(life.resumed, uint32(at)) && (at == 0 || regLoopAround(c, at) != at) {
		life.resumed = append(life.resumed, uint32(at))
	}
	s := r.jit
	for k := 0; k < s.ctxTop && k < len(s.regRuns) && k < len(s.ssaCtxs); k++ {
		if run := &s.regRuns[k]; run.e == e && run.f != nil && jitLevelOf(s.ssaCtxs[k]).Live() == 0 {
			if at := int(s.ssaCtxs[k].ExitPC) + 1; !e.peeledAround(c, at) {
				e.resumeAt(at)
			}
		}
	}
	// Code for a frame's loop alone, its function's code asked for and not
	// compiled (frameOnly), is compiled again as such for the frame at the
	// loop the check or the exit is in: compiled as the function's, it was
	// never entered at its start.
	only := e.frameOnly && r.jitFrameFn == cl.fn && r.jitFramePC > 0
	r.jitFrameOnly = only
	ne := r.jitRegCompileFor(cl, c, e.key, e.callee)
	r.jitFrameOnly = false
	switch {
	case ne == nil:
		life.reopt, life.learning = true, false
		life.reoptStuck = r.jit.regPendingJobs[e.key] == nil
		r.jit.jitBridgeWordOf(life)
		return nil
	case ne.code == nil && e.inlineDue:
		// Code that leaves a callee it inlined at every call, due at once
		// for it (jitRegInlineDue), refused -- host operations alone, its
		// calls not native now: invalidated (V8-like: V8 deoptimizes such
		// code at its inlined call's first failure), rather than kept leaving
		// at every call for the rest of its life. The function warms
		// again and is compiled on the first compile's path, or refused
		// for now and asked again a budget later. The code compiled next
		// does not inline the callee at that call (jitInlineLeft's
		// notInline).
		r.jitRegInvalidate(cl, e, "inlined-refused", jitTierSite{cl, -1, -1})
		return nil
	case ne.code == nil:
		// The code it had stays (jitRegCompileFor).
		life.reopt, life.learning = false, false
		r.jit.jitBridgeWordOf(life)
		return nil
	case ne.invalid:
		// Invalid at its install (jitDepsCommit): no template's.
		return nil
	}
	if cc := cl.closureCode; cc != nil && !cc.jitRegRefused {
		cc.setJITReg(ne)
		r.jitBridgeLink(cl, c)
	}
	return ne
}

// jitRegLearnedFor is what f's function's code learned (regLearned): e's,
// the code running f, without a key made -- a weak handle and a map lookup
// at each call of Go -- where e is f's function's code of this realm.
func (r *Runtime) jitRegLearnedFor(f *frame, e *jitRegEntry) *jitEntry {
	if e != nil && e.life != nil && f.cl.reg != nil && e.rc == f.cl.reg.rc && e.key.realm == r.jitRealmKey() {
		return e.life
	}
	return r.jitState().regLearnedOf(r.jitRegKeyOf(f.cl))
}

// regLearnedOf is what the code of the function whose key is key learned
// at its exits (regLearned), made if it has learned nothing yet.
func (s *jitState) regLearnedOf(key jitKey) *jitEntry {
	if l := s.regLearned[key]; l != nil {
		return l
	}
	if s.regLearned == nil {
		s.regLearned = map[jitKey]*jitEntry{}
	}
	// Kept in the room for it, the cache letting go of what it may
	// (makeRoom), other functions' state among it. Where there is none --
	// all the cache holds young code, say -- it is kept all the same,
	// counted once its function is compiled, which asks for its room, or at
	// the cache's next look (regAge), whose room it is then made among: it
	// is made at the function's first sample, after its first run, and a
	// loop driving a program's phases had none made for it, and so no code,
	// once the first phase had filled the budget.
	return s.regLearnedAdopt(key, &jitEntry{jitLearned: &jitLearned{reg: true}})
}

// jitLearnedScratch is an entry of what the code of the function whose key
// is key learned, made apart from the runtime's (regLearned): a snapshot's
// gather's, of a callee that has learned nothing yet (jit_snapwalk.go),
// which its finish adopts as the function's (regLearnedAdopt) where the
// compile takes the callee.
func (s *jitState) jitLearnedScratch(key jitKey) *jitEntry {
	// Two allocations, never one: once its code is let go of, the entry,
	// adopted as the function's, outlives what it learned, which regForget
	// replaces with a copy that holds no object. Made in one allocation,
	// the entry kept the learned state it replaced alive, and with it the
	// closures, shapes and objects of a realm let go of.
	return &jitEntry{jitLearned: &jitLearned{reg: true, regLink: s.regLinks[key]}}
}

// regLearnedAdopt keeps l, made apart (jitLearnedScratch) or anew, as what
// the code of the function whose key is key, which has none, learned
// (regLearned), as regLearnedOf makes it.
func (s *jitState) regLearnedAdopt(key jitKey, l *jitEntry) *jitEntry {
	if s.regLearned == nil {
		s.regLearned = map[jitKey]*jitEntry{}
	}
	s.budget = s.rt.jitBudget()
	room := s.makeRoom(jitEntryFixed)
	// Numbered (serial), which makeRoom takes the least recently made of
	// first among those of an epoch.
	s.serial++
	l.regLink, l.used, l.serial, l.regCounted = s.regLinks[key], s.epoch(), s.serial, room
	l.lists = &s.young
	l.took()
	l.bridgeKey = key
	s.regLearned[key] = l
	s.unitMade(key, unitLearned)
	s.regAccount(l)
	return l
}

// jitRegPropOp is the named property operation of the register instruction
// at rpc of c, on the frame whose window is at wb, as the JIT's learning
// sees it (jitPropOp): get_prop's, get_method's and get_method_w's reads,
// set_prop's write, add_prop's read and store, which share the store's
// site, and a class field's define_field; false for any other instruction.
func (r *Runtime) jitRegPropOp(f *frame, c *regCode, wb, rpc int) (jitPropOp, bool) {
	if rpc < 0 || rpc >= len(c.rc.Code) {
		return jitPropOp{}, false
	}
	w := c.rc.Code[rpc]
	recv := int(w.B())
	op := jitPropOp{}
	switch w.Op() {
	case bytecode.RGetProp, bytecode.RGetPropNext:
	case bytecode.RGetMethod, bytecode.RGetMethodW:
		op.method = true
	case bytecode.RSetProp:
		op.write, recv = true, int(w.A())
	case bytecode.RAddProp, bytecode.RAddPropI:
		op.update, recv = true, int(w.A())
	case bytecode.RDefineField:
		// A class's field, defined through a site of its own.
		x := regKeyedSite(c, f.cl, rpc)
		key, ok := jitRegNameOf(c.rc, f.cl.names, rpc, w.C())
		if x == nil || !ok || wb+int(w.A()) >= len(r.stack) {
			return jitPropOp{}, false
		}
		return jitPropOp{key: key, recv: r.stack[wb+int(w.A())], c: x, write: true, define: true, caught: c.rc.HandlerAt(rpc) != nil}, true
	default:
		return jitPropOp{}, false
	}
	site := int(w.C())
	if site >= len(c.rc.SiteName) || int(c.rc.SiteName[site]) >= len(f.cl.names) || wb+recv >= len(r.stack) {
		return jitPropOp{}, false
	}
	op.key, op.recv = f.cl.names[c.rc.SiteName[site]], r.stack[wb+recv]
	if site < len(f.cl.ic) {
		op.c = &f.cl.ic[site]
	}
	op.caught = c.rc.HandlerAt(rpc) != nil
	return op, true
}

// jitRegInstanceOp is the read of Symbol.hasInstance the instanceof at
// register pc rpc of c makes of its constructor, on the frame whose window
// is at wb, as the JIT's learning sees a property's read (jitRegPropOp): its
// site's cache is the operator's, and the layouts it met what the operator
// is compiled for (jitFeedback's instanceOfLayouts). False for any other
// instruction, and for a constructor that is no function or is bound, which
// the operator's code answers for by no layout.
func (r *Runtime) jitRegInstanceOp(f *frame, c *regCode, wb, rpc int) (jitPropOp, bool) {
	if rpc < 0 || rpc >= len(c.rc.Code) || rpc >= len(c.rc.Aux) {
		return jitPropOp{}, false
	}
	w := c.rc.Code[rpc]
	site, ctor := int(c.rc.Aux[rpc]), wb+int(w.C())
	if w.Op() != bytecode.RInstanceOf && w.Op() != bytecode.RInstanceOfNext || site >= len(f.cl.ic) || ctor >= len(r.stack) || !r.stack[ctor].IsObject() {
		return jitPropOp{}, false
	}
	if fd := r.objFn(r.stack[ctor].Object()); fd == nil || fd.bound {
		return jitPropOp{}, false
	}
	// What is learned is the layout the operator itself notes, that of a
	// function that owes no prototype (instanceOfAt).
	r.materializeFunctionProto(r.stack[ctor].Object())
	return jitPropOp{operator: true, key: r.hasInstanceAtom, recv: r.stack[ctor], c: &f.cl.ic[site], caught: c.rc.HandlerAt(rpc) != nil}, true
}

// jitRegSeenFeedback adds to what cl's register code c learned (regLearned)
// what its property sites' caches have seen besides their entries, at each
// compile: the shapes the interpreter met at each, which the code is
// compiled for from the first, not learned one exit and one compile at a
// time.
func (r *Runtime) jitRegSeenFeedback(cl *closure, c *regCode) {
	l := r.jitState().regLearnedOf(r.jitRegKeyOf(cl))
	jitSeenFeedbackInto(l, c.rc, cl.ic, cl.names, r.jitDeepAddFrom)
}

// jitSeenFeedbackInto is jitRegSeenFeedback's, into l, of register code
// rc whose closure's caches are ic and names names -- the live ones, or a
// snapshot's copy of them -- the additions along chains deeper than a
// cache holds made by deep as jitDeepAddFrom does.
func jitSeenFeedbackInto(l *jitEntry, rc *bytecode.RegCode, ic []propCache, names []Atom, deep func(from, next *shape, proto Object, key Atom) (jitDeepAdd, bool)) {
	if len(ic) == 0 {
		return
	}
	hasPoly := false
	for i := range ic {
		if ic[i].poly != nil {
			hasPoly = true
			break
		}
	}
	if !hasPoly {
		return
	}
	for rpc, w := range rc.Code {
		write := false
		switch w.Op() {
		case bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetMethodW:
		case bytecode.RSetProp:
			write = true
		case bytecode.RDefineField:
			// A class's field: what its site has met, its key its own, and
			// no chain asked.
			if rpc < len(rc.Aux) && rc.Aux[rpc] != 0 && int(rc.Aux[rpc]) < len(ic) {
				jitSeenSite(l, rpc, &ic[rc.Aux[rpc]], true, 0, false, deep)
			}
			continue
		default:
			// add_prop's site is its store's, not its read's.
			continue
		}
		site := int(w.C())
		if site >= len(ic) || ic[site].poly == nil || site >= len(rc.SiteName) || int(rc.SiteName[site]) >= len(names) {
			continue
		}
		jitSeenSite(l, rpc, &ic[site], write, names[rc.SiteName[site]], true, deep)
	}
}

// jitRegSeenInlined is jitRegSeenFeedback for cl, a callee a compile asks
// to inline, k the compile's root feedback: once a compile, as no script
// runs while it builds, which asks an inlined callee's sites at each of
// its calls and at each of its asks of a call (ssa's plan, inlineSiteAt).
// Asked again at each, the scans of its code had been a ninth of a
// register build's time. A parked callee is brought back before its caches
// are read (jitCalleeLearned).
func (r *Runtime) jitRegSeenInlined(k *jitFeedback, cl *closure) {
	// sharecheck: what the caches have seen is the template's, taken once for
	// all its functions; asked again it would be merged again, to the same,
	// and never asked it is missed (TestJITSSANativeCallTargets).
	if slices.Contains(k.regSeen, cl) {
		return
	}
	k.regSeen = append(k.regSeen, cl)
	r.jitCalleeLearned(cl)
	r.jitRegSeenFeedback(cl, cl.reg)
}

// jitRegDeoptSeen learns from a deoptimization of e, code made from c, at
// register pc rpc, the frame's window at wb holding the state at its
// instruction's start, before the interpreter runs it: a property site's
// receiver of a shape its cases do not have, or that its cache cannot hold
// (jitDeoptSeenOp) -- the site's cache learning the shape as the
// interpreter makes the operation, the code compiled again with its cases
// -- and any other guard's failure as a register pc the next compiles build
// generic.
func (r *Runtime) jitRegDeoptSeen(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) {
	r.jitRegDeoptLearn(f, c, e, wb, rpc, true)
}

// jitRegDeoptLearn is jitRegDeoptSeen, the failure of a guard that is no
// property site's built generic where generic says: not for an operator
// whose operands met nothing (jitLatticeUnseen), whose deoptimization
// was for want of feedback, which its lattice learns.
func (r *Runtime) jitRegDeoptLearn(f *frame, c *regCode, e *jitRegEntry, wb, rpc int, generic bool) {
	if r.jit.siteStale {
		// Code compiled no later than the site's last deoptimization
		// (jitRegSiteDeopted): what it met, that taught already. A
		// property site's is a shape's deoptimization all the same. A
		// length's cases may have been let go of since (deoptsKept):
		// learned again here, not at another deoptimization.
		r.jit.siteStale = false
		r.jitRegLengthSeen(r.jitRegLearnedFor(f, e), c, e, wb, rpc)
		_, ok := r.jitRegPropOp(f, c, wb, rpc)
		if !ok {
			_, ok = r.jitRegInstanceOp(f, c, wb, rpc)
		}
		if ok {
			r.jit.shapeDeopts++
		}
		return
	}
	l := r.jitRegLearnedFor(f, e)
	big, bigGeneric := r.jitRegUpdateMet(f, c, l, wb, rpc)
	if big && bigGeneric {
		jitHintInsert(&l.failed, int32(rpc), &l.hintSteps)
	}
	// An element read made as a number that met what is none, or an
	// addition that met a string (jitRegElemSeen, jitRegStringAddSeen):
	// read as they are, or Go's, from the next lowering on -- and generic
	// too.
	r.jitRegElemSeen(l, c, wb, rpc, false)
	if r.jitRegTypedReadSeen(l, c, wb, rpc) {
		// A read compiled for Arrays alone that met a typed array: made of
		// either from here, not generic.
		return
	}
	r.jitRegStringAddSeen(l, c, wb, rpc)
	r.jitRegObjectArithSeen(l, c, wb, rpc)
	r.jitRegCompareSeen(l, c, wb, rpc)
	op, ok := r.jitRegPropOp(f, c, wb, rpc)
	if !ok {
		op, ok = r.jitRegInstanceOp(f, c, wb, rpc)
	}
	if ok {
		r.jit.shapeDeopts++
		// The site's cache, f's, learning the shape is a change of f's
		// feedback, as the interpreter's fill is (regFilled).
		learns := r.jitLearnsNow()
		r.jitDeoptSeenOp(l, rpc, op, e.serial)
		r.regFilled(f.cl, learns)
		return
	}
	if r.jitRegLengthSeen(l, c, e, wb, rpc) {
		// An arguments object's length, a plain object's or a function's,
		// read natively from here, not generic.
		return
	}
	if generic && !big {
		jitHintInsert(&l.failed, int32(rpc), &l.hintSteps)
	}
}

// jitUpdateDeopts is how many deoptimizations an update's site of BigInts has
// at the most before it is generic: the read of a number that met the first, a
// new range, a shape or two.
const jitUpdateDeopts = 4

// jitRegUpdateMet looks at the update, o.k += v or o[i]++, that the register
// instruction at rpc of c is, on f's frame whose window is at wb, as its guard
// has failed. big says that BigInts are what it met, now or before, and generic
// that it is to be built generic. For any other instruction, or an update of
// anything else, big is false.
//
// The read and the operator of an update are of one register instruction, so
// that built generic for the read's sake the addition is a call of Go for good.
// But the interpreter, which makes the instruction now, marks it (regBigOf) as
// one of BigInts, or of BigInts past the int64 range, and the next compile is
// for those. What no mark makes better is generic: a site that has met BigInts
// and something else, or numbers of both a sign and past the int64 range, and
// one that goes on failing.
func (r *Runtime) jitRegUpdateMet(f *frame, c *regCode, l *jitEntry, wb, rpc int) (big, generic bool) {
	w := c.rc.Code[rpc]
	v, b, down := Undefined, Undefined, false
	switch op := w.Op(); op {
	case bytecode.RAddProp, bytecode.RAddPropI:
		p, ok := r.jitRegPropOp(f, c, wb, rpc)
		if !ok || !p.recv.IsObject() {
			return false, false
		}
		o := p.recv.Object()
		i, sh := r.objFindOwn(o, p.key), r.objShape(o)
		if i < 0 || sh == nil || int(i) >= int(sh.n) || sh.keys[i].flags&propAccessor != 0 || int(i) >= int(r.objValn(o)) {
			return false, false
		}
		v = r.objVals(o)[i]
		if op == bytecode.RAddProp {
			b = r.stack[wb+int(w.B())]
		}
	case bytecode.RAddIndex, bytecode.RAddIndexI, bytecode.RAddIndexK:
		o, k, ok := r.jitRegElemRead(c, wb, rpc)
		if !ok {
			return false, false
		}
		v, _ = r.jitKeyedRead(o, k)
		switch op {
		case bytecode.RAddIndex:
			b = r.stack[wb+int(w.C())]
		case bytecode.RAddIndexK:
			b = r.stack[wb+int(w.B())]
		}
	default:
		return false, false
	}
	marked, wide, _ := regBigSeen(f.cl, c.rc, rpc)
	if !v.IsBigInt() {
		return marked, marked
	}
	if step := bytecode.UpdateStep(w); step != 0 {
		b, down = v, step < 0
	}
	if !marked {
		return true, false
	}
	if wide {
		x, ok := r.bigUint64Val(v)
		_, bok := r.bigUint64Val(b)
		if !ok || !bok || down && x == 0 {
			return true, true
		}
	}
	d := jitSiteDeoptsAt(l, int32(rpc))
	return true, d != nil && d.n >= jitUpdateDeopts
}

// jitRegEntrySeen learns that an entry's speculation of f's function's code
// failed at register pc rpc -- a loop's header or the start, the registers
// it loads not of the kinds the code was compiled for -- which the next
// compiles enter generic there (jitRegFeedback's EntryGeneric, from
// failedEntries), the instructions there not made generic for it.
func (r *Runtime) jitRegEntrySeen(f *frame, rpc int) {
	l := r.jit.regLearnedOf(r.jitRegKeyOf(f.cl))
	if !slices.Contains(l.failedEntries, uint32(rpc)) {
		l.failedEntries = append(l.failedEntries, uint32(rpc))
	}
}

// jitSiteDeopts is how many times one site of a function -- an instruction,
// by its register pc, or an entry, at a loop's header or the start --
// deoptimizes the function's code before the site is built at the top of
// its ladder, generic, from then on (jitRegSiteTop), as V8's deoptimizer
// disallows a site's speculation. Each deoptimization widens what it failed
// on, and each site's widening ends: a property site's shapes, one more
// than its cases hold (jitMissedShapes), then megamorphic; an operator's
// BigInts, then generic; a call's targets (jitCallTargets); an entry's
// speculation and any other guard's, generic at the first. The bound is
// past each of those ladders, so it decides only for a site that goes on
// failing past its widening -- what a site learned forgotten while its
// code was parked (regForget), say -- and it makes a function's
// deoptimizations at most jitSiteDeopts times its sites, those of the
// callees inlined in it among them: with no limit on a function's own,
// as V8 sets none, it is what ends a loop of deoptimizations.
const jitSiteDeopts = 8

// jitSiteDeopt is a site's count of the deoptimizations of its function's
// code (jitLearned's siteDeopts): at is an instruction's register pc, or
// the complement of an entry's, and mark the last compile's serial when the
// count last grew (jitState's regSerial).
type jitSiteDeopt struct {
	// Nothing compares two: comparable, the type had an equality function
	// laid out among package vm's code.
	_    [0]func()
	at   int32
	n    uint8
	mark uint32
}

// The kinds of site a deoptimization counts at (jitRegSiteDeopted): an
// instruction whose guard failed, an entry whose speculation did, and a
// call that met a target the code was not compiled for (jitRegCallRepeats).
const (
	jitSiteGuard = iota
	jitSiteEntry
	jitSiteCall
)

// jitSiteDeoptsAt is l's count at site at, nil where it has none.
func jitSiteDeoptsAt(l *jitEntry, at int32) *jitSiteDeopt {
	for i := range l.siteDeopts {
		if l.siteDeopts[i].at == at {
			return &l.siteDeopts[i]
		}
	}
	return nil
}

// jitRegSiteAtTop reports whether l's instruction at register pc rpc has
// deoptimized jitSiteDeopts times, built at the top of its ladder.
func jitRegSiteAtTop(l *jitEntry, rpc int) bool {
	d := jitSiteDeoptsAt(l, int32(rpc))
	return d != nil && d.n >= jitSiteDeopts
}

// jitRegSiteDeopted counts a deoptimization of e's code at register pc rpc
// of c, f's function's register code -- e's own, or a callee's inlined in
// it -- the site's kind kind, f's window at wb holding the state at the
// instruction's start for a guard's or an entry's, before the interpreter
// runs it. An operator's operand lattice learns what its operands are
// (jitLatticeWiden), whether or not the deoptimization invalidates e; one
// that does counts at the site, in what f's function learned, and at the
// jitSiteDeopts'th the site is built at the top of its ladder from then on
// (jitRegSiteTop). One past that, at a site already at its top, which
// widened nothing, counts in topDeopts. A deoptimization of code compiled
// no later than the site's last one counted -- the function's code and its
// code for a loop, compiled from the same feedback, each failing where the
// other did -- neither widens nor counts: the code compiled next is
// compiled for what the first taught.
func (r *Runtime) jitRegSiteDeopted(f *frame, c *regCode, e *jitRegEntry, wb, rpc, kind int) {
	var d *jitSiteDeopt
	var l *jitEntry
	stale := false
	if e != nil && !e.invalid && rpc >= 0 && rpc < len(c.rc.Code) {
		l = r.jitRegLearnedFor(f, e)
		at := int32(rpc)
		if kind == jitSiteEntry {
			at = ^at
		}
		if d = jitSiteDeoptsAt(l, at); d == nil {
			l.siteDeopts = append(l.siteDeopts, jitSiteDeopt{at: at})
			d = &l.siteDeopts[len(l.siteDeopts)-1]
		}
		stale = (d.n != 0 || d.mark != 0) && e.serial <= d.mark
	}
	r.jit.siteStale = stale
	if kind == jitSiteGuard && !stale {
		r.jitLatticeWiden(f.cl, c, wb, rpc)
	}
	if d == nil {
		return
	}
	if kind == jitSiteGuard && !stale && d.n != 0 && (verifyShapes || r.jitTest.boundStrict) && r.jitStress.deopt == 0 && !r.Realm.warmContext {
		// A global's read fails once at most: built generic, a site that
		// may change leaves to Go, and a fixed one's check of its binding's
		// place fails at nothing a realm's code or host can do
		// (ssa's fixedRefails).
		if _, write, check, ok := jitGlobalAt(c.rc.Code[rpc]); ok && !write && !check {
			panic(fmt.Sprintf("vm: the global read at register pc %d, %v, deoptimizes again: its site built generic still fails", rpc, c.rc.Code[rpc].Op()))
		}
	}
	r.jit.siteTop = d.n >= jitSiteDeopts && !stale
	switch {
	case r.jit.siteTop:
		r.jit.topDeopts++
		if r.jitTest.boundStrict && r.jitStress.deopt == 0 {
			panic(fmt.Sprintf("vm: the site at register pc %d, %v, deoptimizes past its bound: its code has a guard that nothing it learned leaves out", rpc, c.rc.Code[rpc].Op()))
		}
	case stale:
	default:
		d.n++
		d.mark = r.jit.regSerial
	}
	if d.n >= jitSiteDeopts {
		r.jitRegSiteTop(f, c, l, wb, rpc, kind)
	}
}

// jitRegSiteTop builds the site of kind kind at register pc rpc of c, f's
// function's register code, its window at wb, generic in the code compiled
// from what l, the function's, learned: an entry loads its registers as
// they are (EntryGeneric); an instruction is built generic (Generic), a
// property site megamorphic besides (jitPolySite's mega), its misses Go's
// from native code, and a loop of a built-in's call is Go's call (ForEach);
// a call's targets met past those the code was compiled for no longer
// invalidate it (jitRegCallRepeats), as V8's megamorphic call feedback
// calls through the generic Call builtin.
func (r *Runtime) jitRegSiteTop(f *frame, c *regCode, l *jitEntry, wb, rpc, kind int) {
	switch kind {
	case jitSiteEntry:
		if !slices.Contains(l.failedEntries, uint32(rpc)) {
			l.failedEntries = append(l.failedEntries, uint32(rpc))
		}
		return
	case jitSiteCall:
		return
	}
	jitHintInsert(&l.failed, int32(rpc), &l.hintSteps)
	if _, ok := r.jitRegPropOp(f, c, wb, rpc); ok {
		jitPolySiteAt(l, rpc).mega = true
	}
}

// resumeAt learns that a frame goes on in the function's code at register
// pc rpc, where e's code, built with no entry after the call before it,
// has none (unresumed): the function's next code is built with the entry
// (jitRegFeedback's Resumed).
func (e *jitRegEntry) resumeAt(rpc int) {
	if l := e.life; l != nil && rpc >= 0 && slices.Contains(e.unresumed, rpc) && !slices.Contains(l.resumed, uint32(rpc)) {
		l.resumed = append(l.resumed, uint32(rpc))
	}
}

// jitRegResumeSeen learns that Go goes on at register pc rpc of e's code,
// valid, which has no entry there: where that is after what Go ran -- a
// call, an instruction a host exit left to it -- the code was built with no
// entry after (jitRegEntry's unresumed), the function is
// compiled again now with the entry (jitRegFeedback's Resumed), and the
// frame goes on in that code from here: it is returned, nil where there is
// none -- a native call in the code, a compile in the background, which the
// function's next code has the entry from.
func (r *Runtime) jitRegResumeSeen(f *frame, c *regCode, e *jitRegEntry, rpc int) *jitRegEntry {
	if e.invalid || e.code == nil || e.life == nil || f.cl.reg != c || !slices.Contains(e.unresumed, rpc) {
		return nil
	}
	l := e.life
	if i := slices.Index(l.resumed, uint32(rpc)); i >= 0 && i < int(e.resumedN) {
		// Learned before the code was compiled, which could make no
		// entry there: compiled again for it, it would make none again.
		return nil
	} else if i < 0 {
		l.resumed = append(l.resumed, uint32(rpc))
	}
	// Learned since -- or now: a place learned where a frame went on in
	// a loop's code (jitRegLoopResume's wait), which compiled nothing,
	// is compiled for at the next call that leaves there. Found learned
	// and compiled for no more, the function's code left there at every
	// later call: Mandreel's setAabb, the loop's code made for frames
	// that went on at its header, at 8,319 calls.
	if r.jit.regPendingJobs[e.key] != nil || r.jit.regCalled(e) {
		r.jitRegReopt(f.cl, e)
		return nil
	}
	r.runsSome(f)
	ne := r.jitRegReoptimize(f.cl, c, e, -1)
	if ne == nil {
		return nil
	}
	if ipc := ne.ipc(rpc); ipc < 0 || !ne.code.HasEntry(ipc) {
		return nil
	}
	return ne
}

// jitRegLoopResume is where f, running c with its window at wb, goes on
// at register pc rpc of e's code, valid, which has no entry there after
// what Go ran (unresumed), inside a loop -- as V8's frame left inside a
// loop goes on in the interpreter and enters the code cached for the loop
// at its next JumpLoop, compiling such code anew only once it is
// deoptimized:
//
//   - in the loop's own code, valid -- e itself, compiled for a frame at
//     that loop, or its function's code for that loop (osrFor)
//     -- where that has an entry at rpc: it is returned, the frame going
//     on in it now;
//   - where the exit taught nothing (no reopt) and Go has not gone on at
//     rpc before, in the interpreter to the loop's back edge, whose check
//     enters that code at its header (jitRegLeaveTo): wait, the entry
//     learned for the next compile (jitRegFeedback's Resumed). Compiled
//     again at once with the entry, as the function's code, it had been a
//     compile for an entry no call used: Octane's Richards' schedule,
//     called once, its loop left once;
//   - where e is code for a frame at a loop (frameOnly, or its function's
//     for that loop) and the exit taught what it is to be compiled again for,
//     or Go has gone on at rpc before -- an exit its loop takes again --
//     in e compiled again, as such code, with the entry: returned, nil and
//     wait where it was not (a compile in the background, no room).
//
// nil and not wait for any other: the function's code is compiled again
// with the entry (jitRegResumeSeen).
func (r *Runtime) jitRegLoopResume(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) (o *jitRegEntry, wait bool) {
	if e.invalid || e.code == nil || e.life == nil || f.cl.reg != c || !slices.Contains(e.unresumed, rpc) {
		return nil, false
	}
	h := regLoopAround(c, rpc)
	fe := r.jit.regFunction(e)
	if h <= 0 || fe == nil || fe.invalid || fe.code == nil {
		return nil, false
	}
	var loop *jitRegEntry
	switch {
	case e.hasLoopEntry(h):
		loop = e
	case fe.hasLoopEntry(h):
		loop = fe
	default:
		if x := fe.osrFor(h); x != nil && !x.invalid && x.code != nil && x.hasLoopEntry(h) {
			loop = x
		}
	}
	if loop != nil && loop != e && r.jitRegEntersAt(loop, wb, rpc) {
		return loop, false
	}
	apart := e.osrAt != 0 || e.frameOnly
	l := e.life
	seen := slices.Contains(l.resumed, uint32(rpc))
	if loop != nil && !l.reopt && !seen {
		l.resumed = append(l.resumed, uint32(rpc))
		return nil, true
	}
	if !apart {
		return nil, false
	}
	if !seen {
		l.resumed = append(l.resumed, uint32(rpc))
	}
	if r.jit.regPendingJobs[e.key] != nil || r.jit.regCalled(fe) {
		r.jitRegReopt(f.cl, fe)
		return nil, true
	}
	r.runsSome(f)
	var ne *jitRegEntry
	if e.osrAt == 0 {
		// The function's code for a frame at its loop: compiled again as
		// such, at that loop (jitRegReoptimize's frameOnly).
		if len(e.loops) == 0 {
			return nil, true
		}
		r.jitFrameFn, r.jitFramePC = f.cl.fn, int(e.loops[0])
		ne = r.jitRegReoptimize(f.cl, c, e, -1)
		r.jitFrameFn = nil
	} else {
		// The function's code for the loop: compiled again, in its place
		// (regKeepOSR).
		s := r.jit
		s.settleAfter++
		ne = r.jitRegCompile(f.cl, c, fe.key, false, e.osrAt, fe)
		func() {
			defer func() {
				s.settleAfter--
				s.settleKeeping(ne, fe)
			}()
			if ne != nil {
				s.regKeepOSR(f.cl, ne)
			}
		}()
	}
	if ne == nil || !r.jitRegEntersAt(ne, wb, rpc) {
		return nil, true
	}
	return ne, false
}

// jitRegHostSeen learns from a host exit at register pc rpc of c, before Go
// runs its instruction: a property read native code left to Go -- a
// megamorphic site's receiver that neither its table nor the megamorphic
// cache had, a primitive's (jitPolySeenOp). A write's it learns after Go
// made it (jitRegWriteSeen), from what it returns: its operation, the
// object written and its shape before.
func (r *Runtime) jitRegHostSeen(f *frame, c *regCode, wb, rpc int) jitRegWrite {
	op, ok := r.jitRegPropOp(f, c, wb, rpc)
	if !ok {
		// An element's read or write native code left to Go: what it met,
		// read or stored natively, or by Go from native code, once
		// compiled again (jitRegElemSeen).
		l := r.jit.regLearnedOf(r.jitRegKeyOf(f.cl))
		jitRegBigReadLatticed(l, f.cl, rpc)
		return jitRegWrite{elem: r.jitRegElemSeen(l, c, wb, rpc, true)}
	}
	if op.write {
		x := jitRegWrite{op: op, write: true}
		if op.recv.IsObject() {
			x.o = op.recv.Object()
			x.before = r.objShape(x.o)
		} else if !op.recv.IsNullish() && !r.jitStress.primLeave {
			// A write of a primitive's property -- a number's, a
			// string's, a boolean's -- which the code compiled again
			// leaves to Go from native code (jitPolySite's prim), as a
			// read of one: it had left native code at every such write,
			// with no entry after it, the interpreter running the rest of
			// the invocation.
			e := r.jit.regLearnedOf(r.jitRegKeyOf(f.cl))
			if p := jitPolySiteAt(e, rpc); !p.prim {
				p.prim, p.mega = true, true
				e.polyReopt = true
			}
		}
		return x
	}
	l := r.jit.regLearnedOf(r.jitRegKeyOf(f.cl))
	if r.jitRegSiteMegamorphic(f.cl, c, l, rpc) && (op.recv.IsObject() || r.jitRegSitePrimitives(l, rpc)) && r.jitMegaFilled(op.recv, op.key) {
		// The megamorphic cache's miss, filled, which teaches nothing
		// (jitRegMegaMiss).
		return jitRegWrite{}
	}
	r.jitPolySeenOp(l, rpc, op)
	return jitRegWrite{}
}

// jitRegPrivateSeen learns from a host exit of e's code at get_private,
// register pc rpc of c, before Go runs it: a member that is its object's
// own data but no number -- a private method's function -- the read met,
// which the code compiled again reads as a value (jitNumberMissed),
// compiled again from here (jitRegReopt). The shapes the read meets the
// interpreter's run of it adds to its site's cache, which the code compiled
// again is compiled for. A private_in of an object leaves for its key
// alone, another evaluation's of the class than the site's shapes have: it
// is Go's to answer, called from the code compiled again (ssa's privateIn).
// An accessor's read or write leaves for a shape its site has not met,
// which Go's run adds to the site for the code compiled again; or for a
// key or a shape the site cannot hold, which makes it Go's.
func (r *Runtime) jitRegPrivateSeen(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) {
	if rpc < 0 || rpc >= len(c.rc.Code) {
		return
	}
	w := c.rc.Code[rpc]
	recv, write := int(w.B()), w.Op() == bytecode.RSetPrivate
	if write {
		recv = int(w.A())
	}
	if w.Op() != bytecode.RGetPrivate && !write && w.Op() != bytecode.RPrivateIn || wb+recv >= len(r.stack) || wb+int(w.C()) >= len(r.stack) {
		return
	}
	o, k := r.stack[wb+recv], r.stack[wb+int(w.C())]
	if !o.IsObject() {
		return
	}
	if site := int(c.rc.Aux[rpc] >> 16); w.Op() != bytecode.RPrivateIn && site != 0 && site < len(f.cl.ic) && f.cl.ic[site].getter {
		e0, ob, key := &f.cl.ic[site], o.Object(), regPrivateKey(f, k)
		h := r.head(ob)
		s := r.headShape(h)
		if i := s.find(int(r.refs.PropsLen(h)), key); i < 0 || !s.keys[i].isAccessor() {
			// Without the member: it throws.
			return
		}
		if cases, atom := r.jitPrivateAccessorCases(e0, write); key == atom {
			if slices.ContainsFunc(cases, func(a jitAccessorCase) bool { return a.shape == s }) {
				return
			}
			if len(cases) < jitPropertyCases && e0.fills < maxCacheFills && !s.loose {
				r.jitRegReopt(f.cl, e)
				return
			}
		}
	} else if write {
		return
	} else if w.Op() == bytecode.RGetPrivate {
		h := r.head(o.Object())
		s := r.headShape(h)
		i := s.find(int(r.refs.PropsLen(h)), regPrivateKey(f, k))
		if i < 0 || s.keys[i].isAccessor() || r.headVal(h, i).IsNumber() {
			return
		}
	}
	l := r.jit.regLearnedOf(r.jitRegKeyOf(f.cl))
	if jitHintHas(l.failed, int32(rpc), &l.hintSteps) {
		return
	}
	jitNumberMissed(l, rpc)
	r.jitRegReopt(f.cl, e)
}

// jitRegWrite is a property write a host exit is about to have Go make
// (jitRegHostSeen): its operation, and the object it writes, of shape
// before then.
type jitRegWrite struct {
	op     jitPropOp
	write  bool
	o      Object
	before *shape
	// elem says an element's access learned what the code is to be
	// compiled again for (jitRegElemSeen).
	elem bool
}

// jitRegWriteSeen learns from the property write x at register pc rpc,
// which Go made at a host exit: the cases its cache now knows
// (jitPolyWriteSeenOp).
func (r *Runtime) jitRegWriteSeen(f *frame, c *regCode, e *jitRegEntry, rpc int, x jitRegWrite) {
	if x.op.c == nil {
		return
	}
	r.jitPolyWriteSeenOp(r.jitRegLearnedFor(f, e), rpc, x.op.c, x.op.key, !x.op.define, x.o, x.before)
}

// jitRegEnter runs f, the frame regEnterW made for a call of cl, its
// register code c and its window at base, in cl's function's native code
// from register pc start -- its start, or, for the frame of a generator or
// an async function regGenRun made again, where it resumes -- and in the
// interpreter where the code leaves it, or has no entry there.
func (r *Runtime) jitRegEnter(f *frame, cl *closure, c *regCode, base, start int) (Value, error) {
	e := cl.closureCode.jitReg
	if r.jit != nil && r.jit.inFlight() {
		// A call is a check: compiles in the background that are done
		// installed now -- its first, or one replacing the code it has,
		// which goes on running until then -- and entered from this call
		// on.
		r.jitDrain()
		e = cl.closureCode.jitReg
	}
	resume := start != 0 || c.suspends
	if resume {
		cc := cl.closureCode
		if jitResumeSkipped(cl) {
			// One of the resumptions counted at the last look (below).
			return r.runRegFor(f, c, start)
		}
		if e != nil && e.life.entrySlow && !e.invalid && !e.life.reopt && r.jitResumeSlow(cc, e) {
			return r.runRegFor(f, c, start)
		}
	}
	if fo := e != nil && e.frameOnly; (e == nil || fo) && start == 0 {
		// Its calls' runs have spent what was left of its budget: compiled
		// now if it is spent, counted on otherwise (jitRegCallTier). Code
		// for a frame's loop alone is not the function's: its call compiles
		// the function's code (jitRegHot).
		r.runsSome(f)
		if e = r.jitRegCallTier(cl, c); fo && e == nil || e != nil && e.frameOnly {
			// Not compiled now -- in the background, or no room: the call
			// is the interpreter's, and its frame's first back edge a
			// check, which enters the code for the loop where it is that
			// loop's, as at a frame's every back edge V8's JumpLoop enters
			// the code its OSR cache holds for the loop. Left to the
			// interrupt budget's checks, a call of a thousand turns had
			// run them all in the interpreter, the code for them there.
			cc := cl.closureCode
			cc.jitRegEdges, cc.jitRegEdgesSet = 1, 1
			return r.runRegFor(f, c, start)
		}
	}
	if !resume && e != nil && e.life.entrySlow && !e.life.reopt && r.jitRegDeclines(e, 1) {
		// Code that does not pay (jitRegStretchWork): the interpreter runs
		// the call, until it is retried. Not code that learned what to be
		// compiled again for, which, never entered, would never be compiled
		// for it (below). Asked of e, not of the function's code as it is
		// now (jitRegSlowEntered): the check above may have installed code
		// for a frame's loop alone, judged by the same life, which it does
		// not answer.
		return r.runRegFor(f, c, start)
	}
	if (e == nil || e.invalid || e.code == nil || !e.cached || !r.jitEnabled) &&
		(e == nil || e.parked == nil || !r.jitEnabled || !r.jit.jitRegUnpark(e) || e.invalid) {
		// Not entered, but where it was parked and is put back
		// (jitRegUnpark), at its first call after.
		if e != nil && !r.jitRegLetGoOf(cl, e) && e.code == nil {
			// Let go of by the cache (jitRegLetGoOf) -- code kept for a run
			// or a native call still in it (regClose) among it, which this
			// call is not -- or no code.
			cl.closureCode.setJITReg(nil)
		}
		return r.runRegFor(f, c, start)
	}
	if !r.jitRegContextFree() {
		// As deep in native code, through Go, as there are contexts: the
		// interpreter runs the frame, the code neither entered nor judged
		// for it.
		return r.runRegFor(f, c, start)
	}
	// native says a native caller's call of Go made the call (the census's,
	// jitEntryFrom).
	native := false
	if start == 0 {
		e.life.starts++
		if g := r.jit.regGoCallee; g == cl {
			native = true
			// A native caller's call of Go, entered: counted here, and
			// not again at its learning (jitRegKnownCallee).
			r.jit.regGoCallee, r.jit.regGoEntered = nil, cl
		}
		if e.life.notNative {
			r.jitRegRetryNative(e)
		}
		// Code that learned what to be compiled again for is, once it has
		// spent a budget (jitRegLearnedDue), at a call as at a sample or an
		// exit: a function called rarely, whose code runs its loop natively
		// and leaves it nowhere, had never been compiled for the callbacks
		// it learned at its calls of Go.
		if e.life.reopt && r.jitRegLearnedDue(cl, e) {
			r.runsSome(f)
			if ne := r.jitRegReoptimize(cl, c, e, -1); ne != nil {
				e = ne
			}
		}
		if e.life.entrySlow && r.jitRegDeclines(e, 1) {
			// Judged slow, its compile again not due yet: the
			// interpreter's, as above.
			return r.runRegFor(f, c, start)
		}
	} else if ipc := e.ipc(start); e.code != nil && ipc >= 0 && e.code.HasEntry(ipc) {
		r.jit.regResumes++
	}
	// Where the call came from, counted now Go enters the code: a call Go
	// declines costs nothing of it.
	from := r.jit.jitEntryFrom(f, cl, c, start, native)
	r.jit.goEntries[from]++
	if !e.loopCalls {
		// A run of code that makes no call a native loop serves: entered
		// with none, its stretches Go's (jitRegRunGo).
		r.jit.unlooped++
		return r.jitRegRunHolding(f, c, e, start, true)
	}
	return r.jitRegRunHolding(f, c, e, start, false)
}

// jitRegRunHolding runs f in e's code, by Go's loop alone (byGo) or a native one.
// Go's functions round the code, those that go on where it left among them, may
// hold references (Runtime.below).
func (r *Runtime) jitRegRunHolding(f *frame, c *regCode, e *jitRegEntry, start int, byGo bool) (v Value, err error) {
	b := r.below
	r.below = belowHolds
	if wb := f.base - int(c.locals); byGo {
		v, err = r.jitRegRunGo(f, c, e, wb, start)
	} else {
		v, err = r.jitRegRun(f, c, e, wb, start)
	}
	r.below = b
	return v, err
}

// jitRegEnterHolding is jitRegEnter for a caller that may hold a reference
// (runRegHolding).
func (r *Runtime) jitRegEnterHolding(f *frame, cl *closure, c *regCode, base, start int) (Value, error) {
	b := r.below
	r.below = belowHolds
	v, err := r.jitRegEnter(f, cl, c, base, start)
	r.below = b
	return v, err
}

// compiledBelow reports whether compiled code is under way: a run of it, by Go
// or by the handlers' bridge, has the next free context past its own until it
// ends.
func (r *Runtime) compiledBelow() bool { return r.jit != nil && r.jit.ctxTop != 0 }

// jitRegLoop is the back edge to register pc target's sample, in the frame
// st runs (regBackEdge): its function's hotness, and its code entered at
// the loop's header where it has an entry there. It returns the pc the
// dispatcher goes on at: target where the code is not entered; where the
// code left the frame to it; a return of the code's own where the code
// returned, its register given the value (jitRegEntry's returns); regDone
// where the code threw what none of the frame's handlers takes, the error
// in st.
//
// The check jitRegGoOnAt made due at once, after native code left a frame
// where it has no entry (jitState's regGoOn), is no sample: no budget the
// interpreter spent, whatever frame's back edge it is. The frame Go goes on
// in enters its code at the loop's header -- the code of the run that left
// it, or the code that replaced it.
func (r *Runtime) jitRegLoop(st *regState, target int) int {
	s := r.jit
	if s != nil && s.regForced && s.regGoOn != nil && s.regGoOn != st.f && r.frameDepth > s.regGoOnDepth {
		// The check made due at once is for a frame below this one, which
		// left native code with the rest of its turn to the interpreter
		// (jitRegLeaveTo), and calls this one: this back edge is a sample of
		// this frame's own, and the check stays due for that frame's next.
		// Taken by a callee's loop, the frame had run the rest of its loop
		// in the interpreter, its code entered again only a full budget
		// later: a loop whose turns called a function with a loop of its
		// own, interpreted, went on natively no more after one exit.
		pending := s.regGoOn
		s.regForced = false
		pc := r.jitRegLoop(st, target)
		if s.regGoOn == pending {
			s.regForced = true
			r.setBackEdges(1)
		}
		return pc
	}
	r.fillEdges(s.backEdgeBudget())
	forced := false
	if s != nil && s.regForced {
		forced, s.regForced = true, false
	}
	f, c := st.f, st.c
	cl := f.cl
	var from *jitRegEntry
	if forced {
		if r.jitEnabled {
			// The compiles in the background that are done are installed, as
			// at every check, before anything is read of the code the frame
			// goes on in, which an install may replace or let go of. A frame
			// that leaves its code at each turn of a loop comes to no other
			// check: no sample, whose budget of back edges this one made
			// whole again, and no poll. The code compiled for it -- for the
			// outer loop, where the inner's code leaves at each of its turns,
			// or its function's again, for what the exits taught -- had
			// waited, done, for the call's end, each turn left to the
			// interpreter and entered again.
			r.jitDrain()
		}
		from = s.regGoOnFrom
		s.regGoOnFrom = nil
	}
	if !r.jitEnabled || cl == nil || cl.closureCode == nil || cl.reg != c {
		if forced {
			s.regGoOn = nil
		}
		switch {
		case cl == nil || cl.closureCode == nil:
		case !r.jitEnabled:
			regEdgesOff(cl)
		default:
			// Not compiled from this code: its back edges count a budget
			// before they look again.
			left := jitRegBudget(r.jitCallThreshold, c)
			cl.closureCode.jitRegEdges, cl.closureCode.jitRegEdgesSet = left, left
		}
		return target
	}
	r.runsSome(f)
	var e *jitRegEntry
	// The run the frame goes on in is judged as the run that left it
	// (regGoOnOSR, jitRegGoOnAt's regGoOnRun); a sample's, as begun at the
	// loop. shared marks the interrupt budget's check (jitLoopShared).
	osr, shared := true, false
	if forced {
		if s.regGoOn == f {
			e = cl.closureCode.jitReg
			osr = s.regGoOnOSR
		} else {
			from = nil
		}
		s.regGoOn = nil
		if e == nil || e.invalid || e.code == nil {
			return target
		}
		if from != nil && (from == e || from.keptLoopCode() && from.life == e.life) && !from.invalid && from.code != nil && from.goesOn && !jitRunSlow(from.life, osr) {
			if _, ok := from.loopEntry(target); ok && r.jitRegContextFree() {
				// The code whose run left the frame, which has an entry at
				// the loop: gone on in, nothing looked up again.
				s.wentOn++
				return r.jitRegLoopGoOn(st, from, target, osr)
			}
		}
	} else {
		// The work its frames' back edges did since the last check, each
		// its distance (jitRegEdgeWork): counted, not sampled, so that
		// when a loop is compiled does not hang on where the interrupt
		// budget ends. Sampled -- a full budget of back edges times the
		// loop's length where it ended in the loop -- a loop whose turns
		// call functions with loops of their own, Crypto's bnModPow, was
		// sampled a few times a run, or none, each sample worth a third of
		// its budget or more: whether it was compiled in its third run or
		// its sixth hung on which samples landed. The check is where the
		// count ran out, its function's budget spent, or where the
		// interrupt budget did.
		cc := cl.closureCode
		work := jitRegEdgeWork(cc)
		if life := r.jitRegLifeIfAny(cl); (life == nil || !life.regFed && !life.warming && !life.invalid) && cc.jitReg == nil {
			// Its loops' first work, before its budget begins: V8's
			// interrupt budget for feedback allocation, whose end makes a
			// function's feedback vector, which holds its budget. Begun at
			// its first back edge, a function compiled at once (a test's
			// warm-up of one invocation) was compiled after a turn of its
			// loop, its caches' feedback that one turn's.
			if cc.jitRegEdgesSet == 0 {
				// No more than its budget, for a runtime that compiles a
				// function at once.
				left := min(int64(jitBudgetForFeedback), jitRegBudget(r.jitCallThreshold, c))
				cc.jitRegEdges, cc.jitRegEdgesSet = left, left
				return target
			}
			if cc.jitRegEdges > 0 {
				// The interrupt budget's check, before the feedback's work
				// is done.
				return target
			}
			if life == nil {
				// Its feedback's work done: its state made now -- a runtime
				// whose loops had done less, a cold one, has none.
				life = r.jitRegLifeOf(cl)
			}
			life.regFed, work = true, 0
		}
		// A compile this check asks for keeps the entry of the loop the
		// frame waits at (jitRegFrameAt).
		r.jitFrameFn, r.jitFramePC = cl.fn, target
		before := cc.jitReg
		// Not the end of the OSR budget of the frames of a function with
		// code (jitRegArmEdges): the interrupt budget's check.
		shared = before != nil && !before.invalid && before.code != nil && cc.jitRegEdges > 0
		e = r.jitRegHot(cl, c, work)
		r.jitFrameFn = nil
		compiled := e != nil && e != before && e.code != nil
		r.jitRegArmEdges(cl, c)
		if e != nil {
			// The interpreter's work in the loop, which Go enters, counted
			// toward what the code spends (jitRegSpent).
			e.life.osrWork += work
		}
		if compiled && !e.hasLoopEntry(target) {
			// Compiled now, at the check of the frame that spent the budget
			// in this loop -- the function's code asked for here is
			// compiled at its next call (jitRegHot's requested) but for a
			// test's (osrAtCompile), or code compiled again for what it
			// learned: the function's code, which its next calls enter at
			// its start. The frame goes on in the interpreter; code for
			// the loop is compiled for it only where a later check finds
			// it still in the loop (jitRegLoopCode's urgency). Compiled at
			// once, the loop's code was entered once in most cases, by
			// this frame alone, about to leave the loop: 30 of Octane's
			// Mandreel's 33 compiles of such code, 61 of Gameboy's 64, 57
			// of Typescript's 63, which doubled Mandreel's compiles'
			// liveness work.
			if !r.jitTest.osrAtCompile {
				return target
			}
			from = e
		}
	}
	// The frame a run begun at the start left for the rest of its
	// invocation (jitRegLeaveTo): its code, entered here as at any loop
	// where its loops pay (loopSlow), runs judged as that run.
	left := !forced && s != nil && s.regLeftStart == f && r.frameDepth == s.regLeftDepth
	if e != nil && e.life.loopSlow && !forced {
		// Code whose runs begun at a loop do not pay (loopSlow): the
		// interpreter runs the loop, and Go enters it again once retried
		// (jitRegRetrySlow), its check counted.
		r.jitRegDeclines(e, 1)
	}
	if e == nil || !e.goesOn || jitRunSlow(e.life, osr) || r.jitArgumentsAliased(e, f) ||
		e.handsOn != 0 && r.jitArgumentsMade(e, st.wb, e.ipc(target)) {
		return target
	}
	r.jitLoopShared = shared
	e = r.jitRegLoopCode(f, c, e, target, from)
	r.jitLoopShared = false
	if e == nil || !r.jitRegContextFree() {
		// Or as deep in native code as there are contexts
		// (jitRegContextFree).
		return target
	}
	if forced {
		s.wentOn++
	} else {
		// Entered by on-stack replacement (the state made since s was
		// read).
		r.jit.osrs++
	}
	if left {
		r.jit.regLeftStart, osr = nil, false
	}
	return r.jitRegLoopGoOn(st, e, target, osr)
}

// jitRunSlow reports whether code, what its function's code learned being
// life, does not pay for a run judged as begun at a loop's header (osr) --
// found slow for its loops (loopSlow) -- or as begun at its start, where
// its entries do not pay (entrySlow).
func jitRunSlow(life *jitEntry, osr bool) bool {
	if osr {
		return life.loopSlow
	}
	return life.entrySlow
}

// jitRegLoopGoOn goes on in e's code, at the header of the loop at
// register pc target, with the frame st runs, in a run judged as begun at
// the loop (osr) or not, and returns the pc the dispatcher goes on at, as
// jitRegLoop does.
func (r *Runtime) jitRegLoopGoOn(st *regState, e *jitRegEntry, target int, osr bool) int {
	b := r.below
	r.below = belowHolds // as jitRegRunHolding
	pc := r.jitRegLoopRun(st, e, target, osr)
	r.below = b
	return pc
}

// jitRegLoopRun is what jitRegLoopGoOn does.
func (r *Runtime) jitRegLoopRun(st *regState, e *jitRegEntry, target int, osr bool) int {
	r.jit.goEntries[jitFromLoop]++
	if !st.c.typed && r.jitInOn() {
		// The frame a level of a native loop of its own (jitRegLoopNest).
		return r.jitRegLoopNest(st, e, target, osr)
	}
	r.jit.regGoOnRun = 1
	if osr {
		r.jit.regGoOnRun = 2
	}
	pc, v, done, err := r.jitRegGoOn(st.f, st.c, e, st.wb, target)
	switch {
	case err != nil:
		st.err = err
		return regDone
	case !done:
		return pc
	case v.IsUndefined() && e.retUndef >= 0:
		return e.retUndef
	case e.retPC >= 0:
		st.regs[e.retReg] = v
		return e.retPC
	}
	// Unreachable: code that returns a value has a return of one.
	panic("vm: native code returned where its register code has no return")
}

// jitRegLoopCode is the code f, running c, goes on in at the header of its
// loop at register pc target, e being its function's: e where it has an
// entry there -- top-level code's, at the loop it was compiled for -- or
// the code compiled for frames waiting at that loop (on-stack
// replacement), its function's (jitEntry's osr): the function's code is
// entered at its start alone (ssa.Func's Unentered). A frame found at the header with no
// such code has it compiled -- at once where e's run left the frame to the
// interpreter in the loop, from being the code whose run left it, the check
// made due at once for it (jitRegLeaveTo); otherwise once e's urgency -- one more at each check that finds a frame
// of its function in a loop it has no such code for, none for code
// compiled anew -- is past the loop's depth, the loops it is inside of:
// at the first check for an outermost loop, at a later one for a loop
// inside another, which a frame that leaves the inner loop meanwhile has
// the outer one's code compiled for, the more of the function's run -- and
// goes on in it. nil where there is none.
func (r *Runtime) jitRegLoopCode(f *frame, c *regCode, e *jitRegEntry, target int, from *jitRegEntry) *jitRegEntry {
	if _, ok := e.loopEntry(target); ok {
		return e
	}
	if o := e.osrFor(target); o != nil && !o.invalid && o.code != nil {
		if _, ok := o.loopEntry(target); ok {
			return o
		}
	}
	if e.invalid || target <= 0 || !slices.Contains(e.unentered, target) || e.life != nil && e.life.osrJob != nil {
		// No loop of its own to compile code for; or code for one being
		// compiled in the background, which the frame waits out in the
		// interpreter (jitRegInstall).
		return nil
	}
	if from == nil && r.jit.regPendingJobs[e.key] != nil {
		// The function's code being compiled in the background -- in
		// place of code for a frame's loop alone (frameOnly), or again:
		// the frame goes on in the interpreter, its urgency where it is,
		// and enters what the install brings, or has code for the loop
		// compiled at a later check. Code compiled for the loop now,
		// beside e, was thrown away at that install, which had learned
		// more: NavierStokes' first run in the background compiled four
		// such a run, beside its solver's code for its frames' loops
		// alone, while the solver's second calls waited for the
		// function's code.
		return nil
	}
	if o := e.osrFor(target); o != nil && o.code == nil {
		// Refused: not asked again until the function's code is compiled
		// again, which lets it go (regDropOSR).
		return nil
	}
	if life := e.life; life != nil && life.invalid {
		// The code for a loop of the function's deoptimized
		// (jitRegInvalidate): the interpreter runs the function until it
		// has spent a fresh budget, and its code compiled again then has
		// the loop's code compiled for its frame.
		return nil
	}
	if from == nil {
		// Raised where the function's own frames spent their OSR budget
		// in the interpreter (jitRegArmEdges): at the check that budget's
		// end makes, or at a check of the runtime's interrupt budget once
		// a budget of that work is done since the last raise (jitEntry's
		// osrWork), as V8 raises a loop's urgency where the budget on the
		// function's own feedback cell is spent. Raised at every check of
		// the interrupt budget that found a frame of it in a loop, which
		// one had hung on where other code's work left that budget's end:
		// React's Za, in the server rendering, had its loop compiled at
		// every render or never.
		if life := e.life; life != nil {
			if r.jitLoopShared && life.osrWork-e.osrRaised < r.jitRegOSRBudget(c) {
				return nil
			}
			e.osrRaised = life.osrWork
		}
		if e.osrUrgency < 0xff {
			e.osrUrgency++
		}
		if int(e.osrUrgency) <= regLoopDepth(c, target) {
			return nil
		}
	}
	// The JIT holds no more than its budget after, as after any compile,
	// the code the frame enters kept, with the function's code it goes
	// with (jitRegCompileFor, regKeepOSR).
	s := r.jit
	s.settleAfter++
	o := r.jitRegCompile(f.cl, c, e.key, false, target, e)
	defer func() {
		s.settleAfter--
		s.settleKeeping(o, e)
	}()
	if o == nil {
		// No room, or compiled in the background.
		return nil
	}
	// A refusal is kept too, so that the loop asks no more.
	r.jit.regKeepOSR(f.cl, o)
	if _, ok := o.loopEntry(target); ok && o.code != nil {
		return o
	}
	return nil
}

// regFunction is the function's code e is: e, or, for code compiled for
// on-stack replacement, which is its function's (jitEntry's osr), the
// cache's code for that function, nil for none.
func (s *jitState) regFunction(e *jitRegEntry) *jitRegEntry {
	if e.osrAt == 0 {
		return e
	}
	return s.regCache[e.key]
}

// osrFor is e's function's code for on-stack replacement at the loop
// whose header is register pc rpc, nil for none.
func (e *jitRegEntry) osrFor(rpc int) *jitRegEntry {
	for _, o := range e.loopCodes() {
		if o.osrAt == rpc {
			return o
		}
	}
	return nil
}

// keptLoopCode reports whether e is code for on-stack replacement that its
// function keeps for its loop (jitEntry's osr).
func (e *jitRegEntry) keptLoopCode() bool {
	return e.osrAt != 0 && !e.dropped && e.osrFor(e.osrAt) == e
}

// regLoopHolds reports whether register pc pc of c is inside the loop whose
// header is register pc h: from h to one of its back edges, as V8 finds a
// deoptimization's exit inside a loop (DeoptAllOsrLoopsContainingDeoptExit).
func regLoopHolds(c *regCode, h, pc int) bool {
	if pc < h {
		return false
	}
	bl := c.rc.BackLive
	for i := 0; i+1 < len(bl); i += 2 {
		q := int(bl[i])
		if q >= pc && q+1+int(regJumpOff(regAt(c.code, q))) == h {
			return true
		}
	}
	return false
}

// loopCodes is e's function's code for on-stack replacement at its loops,
// and the refusals there (jitEntry's osr).
func (e *jitRegEntry) loopCodes() []*jitRegEntry {
	if e.life == nil {
		return nil
	}
	return e.life.osr
}

// regKeepOSR keeps o, code compiled for frames waiting at the loop whose
// header is register pc o.osrAt of its function, cl's (jitRegLoopCode), or
// a refusal there, as the function's, in place of what it kept for that
// loop before. Its install commits its dependencies as the function's
// code's does (jitRegCached, jitDepsCommit): listed on each, which
// invalidates it when one breaks, or invalid at once where one broke while
// it was compiled -- kept so, which no frame enters.
//
// Of a refusal nothing is kept but its loop and why: it was never placed, so
// that it has no keep, targets or dependencies (jitRegPlaceWith, jitDepsCommit),
// and the program it was refused in goes, which nobody reads and no account of
// the JIT's counts.
func (s *jitState) regKeepOSR(cl *closure, o *jitRegEntry) {
	if o.code == nil {
		o.p = nil
	} else if !s.rt.jitDepsCommit(cl, o) {
		s.depRefused++
		s.rt.jitRegInvalidate(cl, o, "dependency", jitTierSite{nil, -1, -1})
	}
	l, at := o.life, o.osrAt
	for i, old := range l.osr {
		if old.osrAt == at {
			l.osr = slices.Delete(l.osr, i, i+1)
			s.regDropLoopCode(old)
			break
		}
	}
	s.young.entry(o)
	l.osr = append(l.osr, o)
	s.regHeld += o.bytes
	s.osrLearned++
	s.regPoolsTaken(o)
}

// regDropOSR lets go of e's function's code for on-stack replacement,
// which goes with e where e is let go of with no code in its place
// (dropReg, regParkEntry).
func (s *jitState) regDropOSR(e *jitRegEntry) {
	l := e.life
	if l == nil {
		return
	}
	for _, o := range l.osr {
		s.regDropLoopCode(o)
	}
	clear(l.osr)
	l.osr = l.osr[:0]
}

// regOSRAtInstall lets go of what l's function's code for on-stack
// replacement the install of by, the function's code compiled again, makes
// stale: code built from less than by learned at its exits, which leaves
// where by does not; refusals, asked again of the new code; and all of it
// where by is a refusal. The rest stays the function's, entered at its
// loops as before, as V8's code for on-stack replacement stays in its
// function's feedback vector whatever code the function is given
// (FeedbackVector::SetOptimizedOsrCode).
func (s *jitState) regOSRAtInstall(l *jitEntry, by *jitRegEntry) {
	if l == nil {
		return
	}
	kept := l.osr[:0]
	for _, o := range l.osr {
		if by.code == nil || o.code == nil || o.invalid || o.learned < by.learned {
			s.regDropLoopCode(o)
			continue
		}
		kept = append(kept, o)
	}
	clear(l.osr[len(kept):])
	l.osr = kept
}

// regDropLoopCode lets go of o, code its function kept for a loop.
func (s *jitState) regDropLoopCode(o *jitRegEntry) {
	s.regHeld -= o.bytes
	o.dropped = true
	s.regClose(o)
}

// jitRegContextFree reports whether a run Go begins now has a context to
// run in, the JIT's contexts grown if it needs more and may have them: past
// the last, the interpreter runs the frame, which is no run of the code's
// -- no entry counted, nothing judged, nothing to go on in at its next back
// edge.
func (r *Runtime) jitRegContextFree() bool {
	s := r.jit
	return s.ctxTop+1 < s.runCtxs || r.jitRunContexts(s.ctxTop)
}

// jitRunContexts makes the contexts a run Go begins at context idx needs,
// idx and one past it (jitContextsMost), where at most jitRunChunks chunks
// make them, and reports whether they are there; where more would, or idx is
// past the frames' limit, it makes none and reports false, and the
// interpreter runs the frame. Its callers, on every entry of native code,
// test first whether idx+1 is below runCtxs and call it only where it is not.
//
// idx may lie past the contexts made by any number of chunks: a call native
// code makes into the handlers moves ctxTop past its run's levels and past
// as many more as the frames from the run's to the level's (the native
// jitSetUp), for Go's views of the levels while the call is under way
// (jitLevelViews), which grow the contexts as they make them; a run Go
// begins beneath the call, where its callee gives the frame to another's
// code in a tail call (regRestartRun), begins at that ctxTop. The frames
// counted are the run's native levels', the frames their code inlined with
// them, and no others: the handlers count each frame of theirs in the
// runtime's frame depth as they make it, the bridge the level it enters
// before that level calls them, so the depth the count begins at is the
// run's own level's, whether Go has made that level's frame and those below
// it or not. So the spans of the runs under way do not overlap; past a
// native recursion thousands of levels deep the count is thousands, and as
// many contexts would be made -- abi.Context's size and its In words', with
// a pointer in each slice kept by context, each -- for a run that needs one.
func (r *Runtime) jitRunContexts(idx int) bool {
	s := r.jit
	if idx+1 < s.runCtxs {
		return true
	}
	// The contexts jitRunChunks chunks make (jitGrowContexts' add).
	most, n := r.jitContextsMost(), len(s.ssaCtxs)
	for range jitRunChunks {
		n += max(0, min(max(n, jitContexts), most-n))
	}
	if idx >= n-1 {
		return false
	}
	for idx+1 >= s.runCtxs {
		if !r.jitGrowContexts() {
			return false
		}
	}
	return true
}

// jitRunChunks is how many chunks of contexts a run Go begins may have
// made for it (jitRunContexts): two, as many as the entry's check
// (jitRegContextFree) and the stretch's had made between them, each one.
const jitRunChunks = 2

// findReturns finds the returns of e's register code rc that a frame the
// code returned from goes on at in the interpreter (jitRegLoop): a
// ret_undef, and a ret whose register no closure captures, which the
// value is written to -- the frame ends there, and nothing reads it after.
// Each is -1 where the code has none. goesOn says the interpreter can end
// every frame the code returns from so: the code has such a ret where it
// has a ret at all.
func (e *jitRegEntry) findReturns(rc *bytecode.RegCode) {
	e.retPC, e.retUndef = -1, -1
	rets := false
	for pc, w := range rc.Code {
		switch w.Op() {
		case bytecode.RRetUndef:
			if e.retUndef < 0 {
				e.retUndef = pc
			}
		case bytecode.RRet:
			rets = true
			if a := int(w.A()); e.retPC < 0 && (a >= len(e.p.Captured) || !e.p.Captured[a]) {
				e.retPC, e.retReg = pc, a
			}
		}
	}
	e.goesOn = e.retPC >= 0 || !rets && e.retUndef >= 0
}

// jitRegCompileDueNow reports whether a call of Go that run's code made is
// to leave the code for it to be compiled again: due for what it learned
// (jitRegLearnedDueWith), and compiled again once the run has left -- at
// its exit, or its caller's after the unwinding (jitRegGoOnAt) -- not while
// a native call of it in an outer run, which its leaving does not end, runs
// it. Code that only native callers call, and that learned at its calls of
// Go -- a derived constructor's super()'s parent -- had otherwise never
// been compiled again: neither sampled nor entered by Go, nor leaving.
func (r *Runtime) jitRegCompileDueNow(run *jitRegRun, idx int) bool {
	e := run.e
	if e == nil || e.life == nil {
		return false
	}
	if s := r.jit; len(s.regPendingJobs) != 0 && !r.jitScheduled() {
		if j := s.regPendingJobs[e.key]; j != nil && !j.waiting && j.state.Load() == jitJobDone {
			// Compiled again in the background, and done: installed now,
			// a check, as a native caller's ask for a callee's code is
			// (jitRegForAs) -- outside QJS_JIT_STRESS's schedule of checks
			// -- waiting where the run's code is under way (below). Its
			// install had waited for a check the run's calls of Go made
			// none of: AWFY DeltaBlue's Vector made 7,000 arrays through Go
			// with its compile for them done, its code called natively
			// from a loop.
			r.jitDrain()
		}
	}
	if !e.life.reopt {
		return false
	}
	limit, pending := idx, r.jitRegRunWork(run)
	if run.own < 0 {
		// A native callee's: the calling level, and those below it of the
		// call's, from the run's context on, which its leaving unwinds.
		limit, pending = run.root, 0
	}
	// Code replaced meanwhile -- a compile in the background installed at a
	// check while this run went on in the code it replaced, or one waiting
	// for the native calls of this code under way (jitRegInstallWaits) --
	// is no reason to leave: the run goes on in its code, valid, the new
	// code entered at the next call or at a loop's header (jitRegGoOnAt,
	// jitRegPollOSR). What leaves is what the code learned at its own calls
	// of Go, once due: an exit of its own for what it was not compiled for,
	// as a site's missing feedback has the code deoptimize, its exit
	// compiling it again and going on in that code: the one way code only
	// native callers call, a derived constructor's super()'s parent, is
	// compiled again. Not code replaced meanwhile, whose learning is its
	// replacement's to act on.
	if r.jitRegReplacedBy(run.f, run.c, e) != nil {
		return false
	}
	return r.jitRegLearnedDueWith(run.f.cl, e, limit, pending)
}

// jitRegCompileDueMaybe reports whether jitRegCompileDueNow may answer yes
// for run: its code due to be compiled again, or a compile in the
// background pending. Asked first, inline, at a call of a built-in, which
// had paid the call of the full question every time.
func (r *Runtime) jitRegCompileDueMaybe(run *jitRegRun) bool {
	e := run.e
	return e != nil && e.life != nil && (e.life.reopt || len(r.jit.regPendingJobs) != 0)
}

// jitRegReplacedBy is the code that replaced e, which a run of f's code c
// is in, as its function's: the closure's code, another and valid -- not
// the function's code that e, code kept for a loop, was compiled beside
// (jitRegLoopCode) -- nil where e is still its function's. The run goes
// on in e, valid, at its exits and calls of Go, as a frame in code that
// newer code replaced goes on in it until it returns or deoptimizes; the
// newer code is entered at the next call, or at a loop's header, by its
// code for that loop (jitRegGoOnAt, jitRegPollOSR). Before, the run left
// at its next call of Go for the newer code, which mostly had no entry
// there -- none inside a loop, none after a call of Go not yet gone on
// past (jitRegResumeSeen) -- and its function was compiled again with one
// or the frame finished in the interpreter: NavierStokes' project, run in
// code for its loop's frame alone, at its call of lin_solve, when its
// function's code was installed during that call, in 19 of 20 first runs
// in the background.
func (r *Runtime) jitRegReplacedBy(f *frame, c *regCode, e *jitRegEntry) *jitRegEntry {
	if f == nil || f.cl == nil || f.cl.reg != c || f.cl.closureCode == nil {
		return nil
	}
	ne := f.cl.closureCode.jitReg
	if ne == nil || ne == e || e.keptLoopCode() && e.life == ne.life || ne.invalid || ne.code == nil {
		return nil
	}
	return ne
}

// jitRegPollOSR reports whether the poll at a loop's header that run's
// code, which ne replaced (jitRegReplacedBy), made in ctx is to leave
// there for the frame to go on in ne's code for that loop, as a frame in
// older code enters newer code by on-stack replacement at a loop: where ne
// has that code, or it is compiled at once at the exit (jitRegGoOnAt). In
// the background it is asked for now, and the frame goes on natively in
// its own code, entering the new code's at a poll after the install. Not
// where ne has no code to make for the loop -- refused, being compiled,
// or the function deoptimized -- nor at a poll of an inlined callee's
// loop, of typed code's or of a generator's.
func (r *Runtime) jitRegPollOSR(run *jitRegRun, ne *jitRegEntry, ctx *abi.Context) bool {
	st := jitGoCallState(ctx)
	if st == nil {
		return false
	}
	// The header the poll's exit goes on at (mir's pollState).
	h, c := int(st.PC), run.c
	if h <= 0 || h >= len(c.rc.Code) || regLoopAround(c, h) != h {
		return false
	}
	if ne.hasLoopEntry(h) {
		return true
	}
	if o := ne.osrFor(h); o != nil {
		return !o.invalid && o.code != nil && o.hasLoopEntry(h)
	}
	if ne.life != nil && ne.life.osrJob != nil || !slices.Contains(ne.unentered, h) || ne.life == nil || ne.life.invalid {
		return false
	}
	if !r.jitInBackground(run.f.cl.fn) {
		return true
	}
	r.jitRegLoopCode(run.f, c, ne, h, ne)
	return false
}

// regForgetTopLevel lets go of e, a refusal the cache holds, where its
// function is top-level code. A refusal of top-level code is its
// closure's (closureCode's jitRegRefused), not the cache's: a script's top
// level runs once, and a loop evaluating thousands of scripts, as
// test262's BMP tests do, had left as many entries with no code, each
// scanned by every compile's room-making once the budget was full.
func (s *jitState) regForgetTopLevel(e *jitRegEntry) {
	if fn := e.key.Value(); fn != nil && fn.TopLevel && e.code == nil && s.regCache[e.key] == e {
		s.dropReg(e.key, e)
	}
}

// jitResumeSlow is a resumption of a generator's or an async function's code
// e, of template cc, judged slow (jitRegStretchWork), which Go does not
// enter until it retries it (jitRegDeclines): this one and the next
// jitSSAProbe, counted now, run in the interpreter, those without a look at
// the code (jitResumeSkipped). It reports whether Go is not to enter it.
// Before, every resumption entered the code, which left at once at its
// yield or await.
func (r *Runtime) jitResumeSlow(cc *closureCode, e *jitRegEntry) bool {
	cc.jitResumeSkip = jitSSAProbe
	r.jit.slowResumes++
	return r.jitRegDeclines(e, jitSSAProbe+1)
}

// jitResumeSkipped reports whether a resumption of cl's generator or async
// function is one of those the JIT was counted at once for (jitResumeSkip):
// the interpreter's, with no look at the function's code. What resumes one
// asks it first: regGenRun, regAsyncRun's first run, an await gone on past
// in place (rhAwait).
func jitResumeSkipped(cl *closure) bool {
	cc := cl.closureCode
	if cc.jitResumeSkip == 0 {
		return false
	}
	cc.jitResumeSkip--
	return true
}

// runRegFor runs frame f's code c from start by the table of its kind:
// typed code's or the ordinary code's -- for what goes on in the
// interpreter after native code, which runs both (asmTwin).
func (r *Runtime) runRegFor(f *frame, c *regCode, start int) (Value, error) {
	if c.typed {
		return r.runRegTyped(f, c, start)
	}
	return r.runReg(f, c, start)
}

// jitRegSlowEntered reports whether cl's function's code is judged slow at
// its entries (entrySlow), learning nothing it is to be compiled again for:
// Go would not enter it (jitRegEnter). It counts no call: who runs one in
// the interpreter for it counts it (jitRegDeclines).
func jitRegSlowEntered(cl *closure) bool {
	e := cl.closureCode.jitReg
	return e != nil && e.life != nil && e.life.entrySlow && !e.life.reopt
}

// jitRegCode is cl's function's code, or nil.
func jitRegCode(cl *closure) *jitRegEntry { return cl.closureCode.jitReg }

// jitRegHostOnlySame reports whether cl's function, c its register code,
// has a refusal for host operations alone (jitRegCompile's hostOnly) that
// would be made again: no call it makes is native now
// (jitRegCallsNatively) -- a callee compiled, or one learned, since --
// and its lowering for an entry is still the one kept, with the hints it
// was made with (jitRegLowering). Asked again at every budget's end
// regardless, such a function was refused there each time, a new entry
// made and cached each time: microbench's using_scope's dispose method,
// which Go calls at every turn, 20,971 times in a run, the code of none.
// As V8 stops optimizing a function whose optimization failed, but
// lifted by a change: a refused function whose call is native now is
// compiled at its next budget's end (LowerRegHot), and native callers'
// calls compile it for them as before (LowerRegInline).
func (r *Runtime) jitRegHostOnlySame(cl *closure, c *regCode) bool {
	s := r.jit
	if s == nil {
		return false
	}
	if e := s.regCache[r.jitRegKeyOf(cl)]; e == nil || e.code != nil || !e.hostOnly || e.invalid {
		return false
	}
	if r.jitRegCallsNatively(cl, c) {
		return false
	}
	_, l, _ := r.jitRegLowering(cl, c.rc)
	return l != nil && l.done[jitLowerSSA]
}

// jitAwaitResume is the register pc the interpreter goes on at after an
// await of st's frame it went on past in place (regSuspend): a resumption
// of the frame, as the job the await would have queued, the queue's next,
// would make it -- which goes on in the function's code where that has an
// entry after the await, as regGenRun's resumption enters it (jitRegEnter),
// and in the interpreter otherwise. Left to the interpreter, an async
// function whose loop awaits a settled value at every turn never resumed
// through regGenRun: compiled at its loop's check, its code was entered by
// no resumption, the frame running the whole invocation in the interpreter
// until a later check's urgency compiled code for its loop apart, a second
// compile (jitRegLoopCode), as V8, whose every await suspends, never makes:
// its resumption enters the function's code at the await's resume point.
func (r *Runtime) jitAwaitResume(st *regState) int {
	pc := st.kept.pc
	f, c := st.f, st.c
	cl := f.cl
	if !r.jitOn() || cl == nil || cl.reg != c || !r.jitRegHas(cl) {
		return pc
	}
	e := cl.closureCode.jitReg
	if e.invalid || e.code == nil || e.frameOnly || e.life == nil || !e.goesOn || e.life.entrySlow && (e.life.reopt || r.jitResumeSlow(cl.closureCode, e)) || !r.jitRegContextFree() {
		// Not entered where a resumption Go makes would not enter it: code
		// for a frame's loop alone, whose one entry is its loop's header,
		// and code judged slow, this await counted toward its retry.
		return pc
	}
	if ipc := e.ipc(pc); ipc < 0 || !e.code.HasEntry(ipc) {
		return pc
	}
	// Inside a loop, the run is begun inside it, as on-stack replacement's
	// are, and judged as they are (jitRegRunGoProfit): judged as begun at
	// the code's start, an async function's loop that calls another at
	// each turn, its awaits gone on past in place, ran natively at the cost
	// of a call of Go a turn (async_call, 1.7 times the interpreter's time).
	return r.jitRegLoopGoOn(st, e, pc, regLoopAround(c, pc) > 0)
}
