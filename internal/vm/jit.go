//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/jit/zone"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
	"github.com/go-quickjs/go-quickjs/internal/spanclock"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// jitCacheBytes is the JIT's budget (jitBudget) in a runtime without a
// memory limit, and maxJITBudget the most a JIT memory limit gives it,
// which no sum of what it holds overflows. 64 MiB holds every program
// measured -- Octane's Typescript peaks at 21 MiB, Octane run whole in one
// runtime at 44 -- with room for larger ones, and is the WebAssembly
// engine's default too (wasm.DefaultJITMemoryLimit). It is a ceiling, not
// a reservation: a runtime holds what its program's code takes, and the
// flush gives back what has gone unused, as the runtime runs and as it
// returns to its host (jitReturned).
const (
	jitCacheBytes = 64 << 20
	maxJITBudget  = 1 << 50
)

// The tiering budgets are V8's (src/flags/flag-definitions.h), counted
// as its TieringManager counts them: invocations of a function, each its
// bytecode's length, the interpreter's back edges spending it too, each
// its loop's length (jitRegEdges). Our
// one optimizing tier compiles at the budgets of V8's first optimizing
// tier, Maglev's flags: TurboFan's invocation_count_for_turbofan (3000)
// has no counterpart here.
const (
	// jitInvocationsForFeedback is invocation_count_for_feedback_allocation,
	// the baseline tier's budget (jitBLRuns). A function's entry, which holds
	// its optimizing budget and its caches' mark, is made before that, at its
	// second call (jitRegCallTier); one run once has none.
	jitInvocationsForFeedback = 8
	// jitInvocationsForCompile is V8's invocation_count_for_maglev, the
	// budget of its first optimizing tier: a function is
	// compiled once the interpreter has spent so many invocations' worth
	// of its budget, and compiled again so after an eager deoptimization
	// invalidated its code (jitRegInvalidate) or after its code learned at
	// its exits (jitRegLearnedDue).
	jitInvocationsForCompile = 400
	// jitInvocationsAfterICUpdate is minimum_invocations_after_ic_update:
	// a change of the function's caches' feedback raises what is left of
	// its budget to so many invocations' worth, never lowering it, as
	// TieringManager::NotifyICChanged does.
	jitInvocationsAfterICUpdate = 500
	// jitInvocationsForOSR is V8's invocation_count_for_maglev_osr: once
	// a function's code is asked for at a back edge's check (jitEntry's
	// requested), the work its frames' back edges do before each later
	// check, which a frame still in its loop raises the function's OSR
	// urgency at (tiering-manager.cc's InterruptBudgetFor, for a function
	// whose optimized code V8 has requested).
	jitInvocationsForOSR = 100
)

// jitBuilt guards the JIT's hooks in the interpreter; see jit_disabled.go.
const jitBuilt = true

type jitFields struct {
	jitEnabled bool
	// jitFeed says the runtime's frames give the optimizing tier its
	// feedback (jitOn): the JIT on and its optimizing tier not off
	// (JITBaselineOnly), where the baseline tier's budget alone is
	// counted and the interpreter's paths that run a body without its
	// frame are taken as with the JIT off.
	jitFeed bool
	// jitBackground is SetJITBackground's and SetJITBackgroundAuto's:
	// whether compiles are made on the process's workers (jitRegSubmit),
	// as under QJS_JIT_STRESS's background (jitInBackground) --
	// jitOnSpot, jitInWorkers or jitInWorkersAuto.
	jitBackground uint8
	// jitCallThreshold is how many invocations' worth of a function's
	// budget the interpreter spends before it is compiled, or compiled
	// again (jitInvocationsForCompile), and jitICThreshold what a change of
	// its caches' feedback raises the rest to (jitInvocationsAfterICUpdate):
	// 1 each under QJS_JIT_STRESS's threshold and in the tests that compile
	// at once.
	jitCallThreshold uint16
	jitICThreshold   uint16
	jit              *jitState
	// jitFrameFn and jitFramePC are the function and the loop's header a
	// back edge's check is under way at, whose frame waits there for what
	// the check compiles (jitRegLoop, jitRegFrameAt): top-level code's is
	// entered there.
	jitFrameFn *bytecode.Function
	jitFramePC int
	// jitFrameOnly says the compile a back edge's check asks for is of a
	// function's code for the frame at jitFramePC alone, the function's
	// code asked for and not compiled (jitEntry's requested, jitRegEntry's
	// frameOnly).
	jitFrameOnly bool
	// jitLoopShared says the back edge's check under way is the runtime's
	// interrupt budget's, wherever its end landed, not the end of the
	// budget of the frame's function's own back edges (jitRegLoopCode).
	jitLoopShared bool
	// jitLearns counts what caches of functions' sites have learned
	// (jitCacheLearned) and no site's fill has yet told its function
	// (regFilled): a fill's caller reads it before the fill and hands it
	// to regFilled after, which counts a learning since as its function's
	// (jitLearned) and puts it back, so that what a getter or a setter
	// called meanwhile learned is its own function's alone. In the padding
	// before jitMemoryLimit.
	jitLearns uint32
	// jitMemoryLimit is Config's JITMemoryLimit: the JIT's budget, if more
	// than 0 (jitBudget).
	jitMemoryLimit int64
	// jitStress is QJS_JIT_STRESS's budget and deoptimization period, or
	// zero; see jitStressConfig.
	jitStress jitStressConfig
	// jitLazyTop is the depth below which the native levels whose frames
	// calls of Go put off are (jitState's lazy), 0 for none: the
	// Runtime's, not the JIT state's, so that frameAt's test of it is one
	// load and frameAt stays small enough to inline.
	jitLazyTop int
	// jitBaseline is whether the runtime runs the baseline tier beside the
	// optimizing one (Config.JITNoBaseline's opposite, with the JIT on):
	// past every field native code reads before it.
	jitBaseline bool
	// blDue are the templates whose baseline budget the handlers spent
	// since Go's last stop (blTick), blDueN how many: Go asks for their
	// code at its next stop (blDrain) -- a check of the optimizing tier,
	// an interrupt poll, a return to the host -- as V8's tick enqueues a
	// function for the batch compiler, Go never entered for it. A full
	// ring leaves the template to come due again soon.
	blDue  [blDueRoom]*closureCode
	blDueN int
	// blDuePoll is what the interrupt budget is cut to where a template
	// comes due (blDueAdd, the handlers' routine): 1 with the baseline
	// tier alone, so that Go's next poll asks for its code, and asks again
	// while it waits for its batch, as V8's budget interrupt does; with no
	// end beside the optimizing tier, whose checks ask (jitRegCallTier,
	// regBackEdgeJIT) and whose code's polls stay as they were.
	blDuePoll int64
	// jitNumbers is the runtime's pool of blank strings native code makes
	// a number's string in (abi.Encoding's HostNumberPool, mir's
	// numberStringCall), made with the JIT's state where no meter counts
	// what the runtime makes, and filled by a call of Go when it runs out
	// (jitFillNumbers), as an object pool is.
	jitNumbers *abi.ObjectPool
	// jitTest is what a test made the runtime's JIT with (testConfig's
	// jit), which the test may change while the runtime lives: zero but in
	// a test's runtime. It is past what the native handlers read; the
	// RegExp routines read two of its fields and Runtime.ctxDone after it,
	// so that a switch added here changes the generated routines.
	jitTest jitTestConfig
}

// jitTestConfig is what a test makes a runtime's JIT with, and may change
// on the runtime while it lives, in place of what the process's compiles
// are made with (jitEncoding, mir.Settings) and its tools' hooks
// (JITCompileRepeat, JITCodeHook, JITCrossHook). The encoding's and the
// options' are read when the runtime's JIT state is made, and changed on
// it after by jitSetEncoding; the rest where they are used.
type jitTestConfig struct {
	// poisonKeeps has Go, where it makes a frame native code left whole
	// for the interpreter (jitRegLeft), write every keep cell of the
	// code's past the interpreter's registers with an object's tag and
	// reference 0: a word an exit's description named by a keep cell and
	// read after that point fails as no object -- the package's tests'
	// runtimes'.
	poisonKeeps bool
	// boundStrict panics at a deoptimization of a site already at its top
	// (jitSiteDeopts), which none should have (topDeopts), but where
	// QJS_JIT_STRESS makes exits deoptimize: the package's tests' runtimes'.
	boundStrict bool
	// baselineFirst and baselineOnly are the runtime's JITBaselineFirst
	// and JITBaselineOnly.
	baselineFirst, baselineOnly, baselineTier bool
	// noBaseline turns the baseline tier off in the test's runtimes, as
	// Config.JITNoBaseline does: for a test of the optimizing tier's own
	// counts, whose runtimes the test's helpers make.
	noBaseline bool
	// topMoved says the test moves the next free context (ctxTop) itself,
	// so that the package's tests' check of how many are in use for each
	// frame asks nothing of the runtime.
	topMoved bool
	// poisonDead has Go, where it makes a frame native code left whole for
	// the interpreter, write a poison to each of the frame's registers that
	// is dead there (jitPoisonDead): the package's tests' runtimes', and
	// every runtime's in the verifier's build.
	poisonDead bool
	// blStress is the runtime's QJS_BLSTRESS (baseline.Template's
	// Stress): 0 for the process's default, -1 for none.
	blStress int32
	// blInputs, if set, is given the input of each baseline compile the
	// runtime asks for, on its goroutine.
	blInputs func(blInput)
	// blCheckStamps has each baseline compile checked against one made
	// without stamps (baseline.Template's CheckStamps).
	blCheckStamps bool
	// blCount is the runtime's JITBaselineCount.
	blCount bool
	// blBatch, where not 0, is the runtime's baseline batch, in
	// instructions, in place of jitBLBatch's (QJS_BLBATCH).
	blBatch int
	// blRoom, where not 0, is the bytes a baseline batch reserves for
	// its code in the arena (blBatchCompile), in place of its room for
	// the batch's instructions.
	blRoom int
	// marking, if set, is the flag the runtime's compiles read for Go's
	// collector's (abi.Encoding's WriteBarrier), and storeRef and callGo
	// the routines its code stores pointers of Go's and calls Go through
	// (StoreRef, CallGo).
	marking          *uint8
	storeRef, callGo uint64
	// round, where set, is whether the compiles round in one instruction
	// (Round); padJCC whether amd64's code pads its hot jumps off 32-byte
	// boundaries, as on a CPU with Intel's JCC erratum (PadJCC), whatever
	// the host is; and avx, set off, has amd64's compiles use SSE2's
	// two-operand arithmetic on a host with AVX (AVX), which no switch
	// turns on where the host has none.
	round, padJCC, avx testSwitch
	// annotate, checkAllocations, tableExits, noC2 and noBudgetRegs,
	// where set, are the compiles' mir.Options (NoC2 for noC2).
	annotate, checkAllocations, tableExits, noC2, noBudgetRegs testSwitch
	// goCallWork, if set, is called at each of native code's calls of Go
	// but a leaf's, which it sends through jitHostCall's dispatch.
	goCallWork func()
	// stubWork says the calls of Go of the routines and of their stubs have
	// work of a test's to do (jitStubRare): goCallWork's, or breaks's. It
	// follows them (jitStubWorks). goCallWork alone has the native
	// routines leave to Go what they make themselves otherwise.
	stubWork bool
	// checkBroken has the code count each call it goes on after once a
	// dependency of it has broken (mir.Options' CheckBroken), which it
	// never may.
	checkBroken bool
	// narrowPools has arm64's code have pools of veneers in functions of any
	// length (mir.Options' NarrowPools).
	narrowPools uint8
	// plainStores has the optimizing tier's code tell the engine heap of no
	// store (abi.Encoding's PlainStores).
	plainStores bool
	// edgeClock, if not 0, is the clock native code gives itself budgets by
	// (abi.EdgeClockCounter and the like).
	edgeClock uint8
	// brokenAsked, with it, is given the words those codes ask that have
	// broken (mir's Code.Broken).
	brokenAsked *[]*[2]uint32
	// rxStop is testConfig's regexpStop for the RegExp routines, which
	// read it at the entry of a global loop where the runtime can be
	// interrupted (regexpgen's emitInterruptSetup) and set the interrupt
	// counter by it, whose run out the routine's tick stops the runtime at
	// (jitRegExpRefill's jitRxRefillTick).
	rxStop int64
	// noRopeRefill, set, has the string routines' refill of their pool of
	// rope nodes (jitStrRefillRope) make none, for the tests of a
	// routine's call that then leaves its work to Go.
	noRopeRefill bool
	// fill has the optimizing tier's code spread over a length of a test's
	// choice (mir.Options' Fill). Here it moves no field that native routines
	// read.
	fill mir.Filling
	// callUnlearned, if set, is asked at each host exit (jitRegLeft),
	// before Go runs its instruction: true has Go run it learning nothing
	// of a call there -- not its function, not that it left again -- for
	// the tests of a frame left after what Go ran, where the code has
	// no entry, by an exit that taught nothing.
	callUnlearned func() bool
	// noResumeCompile, if set, is asked where a run's code has no entry
	// where its frame goes on, before the code is compiled again with one
	// (jitRegResumeSeen): true leaves the frame to the interpreter there,
	// as where that compile is in the background and not yet installed,
	// for the tests of a frame left so.
	noResumeCompile func() bool
	// levelFound, if set, is called at each level of a native call Go
	// finds (jitRegLevelAt), with its context's index and the code it
	// found the level running.
	levelFound func(r *Runtime, i int, e *jitRegEntry)
	// resumed, if set, is called at each native call whose callee Go
	// finished, as its caller's code goes on natively (jitResumed).
	resumed func(r *Runtime)
	// unmadeCheck, if set, is called as Go makes the objects the exits and
	// call states it applied named (jitRegMaterialize), with what it was
	// told of the slots they wrote (jit.ExitNotes): to check that no slot of
	// values was written with an unmade object's word no description named
	// so, a way of writing one Go is not told of: the package's tests'
	// runtimes'.
	unmadeCheck func(r *Runtime, e *jitRegEntry, notes *jit.ExitNotes)
	// crashPanics has a compile that crashed (crash.Error) panic, as it is
	// noted (jitNoteCrash), rather than end in a refusal: the package's
	// tests' runtimes', so that a test fails on it.
	crashPanics bool
	// ssaCrash, if set, is asked at each build (optimize false) and
	// optimization of the SSA on the runtime's goroutine, at site
	// (jitSiteSpot, ...), and has it panic where it answers true: for the
	// tests of a crash there (jitSSABuild).
	ssaCrash func(site int, optimize bool) bool
	// walkCheck, if set, is called where Go reads the levels of native
	// calls -- each call of Go, exit, throw taken, level found, stack
	// trace's levels, run entered and lazy prefixes patched -- to check
	// that the frame records
	// name each level as the contexts do (jitRegWalk): the package's
	// tests' runtimes'. at says where (jitWalkGoCall, ...).
	walkCheck func(r *Runtime, at int)
	// noForcedViews says the walk's and the top's checks (walkCheck,
	// topCheck) make no view of the calling level at a call of Go
	// (jitHostCall): the calls of Go then run as production makes them,
	// with no view but where the operation asks one.
	noForcedViews bool
	// levelFrame, if set, is given each frame Go makes of a level of a
	// native call (jitRegPushLevel), with whether the level is a
	// construction's: the tests read its new.target.
	levelFrame func(f *frame, construct bool)
	// levelReadCheck, if set, is given each level Go makes a frame of
	// (jitRegPushLevel): the package's tests check that what Go reads of
	// it by the level itself (jitLevelHeader, jitLevelArgs) is what its
	// context names (jitHeader, jitContextArgs). It is given a copy: a
	// pointer passed to a function value escapes, and the level with it,
	// with the call of Go that holds it -- a jitNestedCall on the heap at
	// every call of Go from a native callee.
	levelReadCheck func(r *Runtime, l jitRegLevel)
	// viewTopSet, if set, is told each setting of a run's views' range
	// (setViewTop): where, the run's index and the range's top.
	viewTopSet func(site jitViewSite, idx, top int)
	// lazyLevelCheck, if set, is given each level of a call of Go whose
	// frames were put off as Go makes them from the frame records
	// (jitRegMakeLazy): its context index, the level, whether its code
	// was found, and its call's register pc. The package's tests check
	// them against what its context names (jitRegLevelAt, jit.CallPC).
	// It is given a copy of the level, as levelReadCheck is.
	lazyLevelCheck func(r *Runtime, j int, l jitRegLevel, found bool, pc uint64)
	// noViewRead, if set, is given each read of the top level's code from
	// a run's context (jitRegCtxEntry), which a call of Go native code
	// makes with no view of the level that made it (jitStubCall,
	// jitHostCall), and the entry it read.
	noViewRead func(r *Runtime, ctx *abi.Context, e *jitRegEntry)
	// markerCheck, if set, is given each frame record's continuation the
	// walk read the call marker of (jitRegWalk), with the entry and call
	// it found, nil where it refused: the package's tests check them
	// against the searches the marker replaces (regCodeAt, CallAt).
	markerCheck func(r *Runtime, ret uintptr, e *jitRegEntry, st *abi.CallState)
	// walkVisits counts the levels' contexts walkCheck checked, of which
	// an unwinding checks each of its levels once and the whole walk at
	// its start (jitState's walkLevel): the tests' measure of its work.
	walkVisits int
	// wordLooks counts the cache's looks (flush) at which the entry words'
	// check was asked for (jitBridgeWordsCheck).
	wordLooks int
	// breaks is QJS_JIT_STRESS's break=N at work in the runtime, or nil:
	// a test sets its n for the runtimes it makes (jitBreakStart).
	breaks *jitBreaks
	// topCheck, if set, is called as native code calls Go (jitHostCall),
	// with the calling level's context: to check that its frame ends at
	// the stack's top, where the handlers find its core: the package's
	// tests' runtimes'.
	topCheck func(r *Runtime, ctx *abi.Context)
	// resumeCheck, if set, is called as a level goes on natively in its
	// run's context after its native callee, whose context was callee,
	// ended (jitResumeIn): to check that the operands' first it goes on
	// with lies in its own frame, and that callee is left no view: the
	// package's tests' runtimes'.
	resumeCheck func(r *Runtime, run, callee *abi.Context)
	// scanCheck, if set, is given each answer of the scans of the levels
	// of native calls the walk makes (regCalledBelow, regCalledFns,
	// jitLazyFrames: jit_walkscan.go), before it is acted on, to check it
	// against the levels' contexts: the package's tests' runtimes'.
	scanCheck func(r *Runtime, scan jitScan)
	// chainCheck, if set, is given the levels of the native calls past the
	// run in context root its frame records name (jitRegChain), which an
	// unwinding and a call of Go's put-off frames make frames of, to check
	// them against the contexts': the package's tests' runtimes'.
	chainCheck func(r *Runtime, root int, chain []jitChainLevel)
	// levelsCheck, if set, is given what a question of the levels between
	// a run's and a level's answered -- by the level's depth word
	// (jitRegGensIn), by their frame records (regLevelsIn): what,
	// jitLevelsGens, ... --, to check it against the levels: the package's
	// tests' runtimes'.
	levelsCheck func(r *Runtime, what, root, idx int, e *jitRegEntry, got int)
	// pinsCheck, if set, is called after each pin of a run's levels' code
	// (jitRegPinLevel) and each unpin (jitGoUnpin), to check the order of
	// the pins (goPinned) against the runs': the package's tests'
	// runtimes'.
	pinsCheck func(r *Runtime)
	// deps, if set, is a dependency of a test's that code installed for a
	// closure it names has (jitDepsCommit), nil for none.
	deps func(*closure) *jitDeps
	// osrAtCompile makes code for the loop at the check that compiles a
	// function's code, for the frame at that check, which goes on in it
	// at once: for tests that need one invocation's loop to run natively.
	// Without it the frame goes on in the interpreter, and code for its
	// loop is compiled at a later check that finds it still there
	// (jitRegLoop).
	osrAtCompile bool
	// layoutStrict has a compile refused for a word its frame's layout did
	// not lay (mir.ErrLayout), or for a native call whose callee may have
	// no call entry (mir.ErrNoCallEntry), panic: the package's tests'
	// runtimes'.
	layoutStrict bool
	// selfStrict has a native call's context whose Code names no entry of
	// its function's, Code 0 among them, panic (jitRegCodeNamed): the
	// package's tests' runtimes'.
	selfStrict bool
	// moveRuns has Go, at each run it begins past another, move the
	// contexts of the runs under way below it aside until the run ends:
	// each slot given a copy of its context, the context itself poisoned
	// and checked unwritten at the end (jitMoveRuns). Native code will run
	// every run in one context, an outer run's words in Go's copy while
	// another runs; what holds a run's context across a run past it and
	// reads or writes it there reads another run's words. The package's
	// tests' runtimes.
	moveRuns bool
	// gcAtTake has the bridge stack's check (jitBridgeStackCheck) run a
	// collection at each take of a level the bridge entered, before the
	// take reads the level's entry: a test's runtime's.
	gcAtTake bool
	// takeOp, where set, is told the operation of each call of Go at which
	// Go takes a level the bridge entered over (jitBridgeTakeAll): a test's
	// runtime's.
	takeOp func(op uint64)
	// ssaChecked has each compile's SSA checked after each of Optimize's
	// passes (ssa.Func's CheckPasses): the package's tests' runtimes'.
	ssaChecked bool
	// keepLimit is ssa.Func's KeepLimit for each compile on the spot.
	keepLimit int
	// noRehome: see pollMade.
	noRehome bool
	// ssaOptimized, if set, is given each compile's SSA once optimized,
	// and has the runtime compile on the spot.
	ssaOptimized func(fn *bytecode.Function, f *ssa.Func)
	// noInline, if set, says which functions the compiles inline nowhere.
	noInline func(fn *bytecode.Function) bool
	// wholeBranches, if set, says of which functions every relational
	// comparison's branch is hinted as one that met an object (Hints'
	// WholeOps), which the lowering has Go compare whole on the frame --
	// what jitRegCompareSeen learns at an exit -- from the first compile on.
	wholeBranches func(fn *bytecode.Function) bool
	// sweepNote, if set, is told where each sweep of the stack's stale
	// slots begins to clear (sweepStaleSlots, jitSweepNote).
	sweepNote func(r *Runtime, sp int)
	// pollSwept, if set, has every poll native code goes on after sweep
	// (jitPollSweep), whether the collector has run or not, and is given
	// each such sweep: the polling level's context, the stack's high water,
	// up to which its slots from the top on were cleared, and the first of
	// the contexts let go of. The package's tests' runtimes' checks the top
	// and leaves in what was cleared what no reader gets by with.
	pollSwept func(r *Runtime, v *abi.Context, high, from int)
	// leftNote, if set, is told of each frame native code left that Go
	// goes on with (jitRegLeft), once its state is written: e's code, its
	// window at wb, register pc pc where it goes on.
	leftNote func(r *Runtime, e *jitRegEntry, wb, pc int)
	// inlineLeftNote is leftNote for the frame of an inlined callee's
	// level, of closure cl (jitRegInlined).
	inlineLeftNote func(r *Runtime, cl *closure, wb, pc int)
	// compileNote, if set, is called at each compile the runtime asks, of
	// code for the loop whose header is osrAt or, where it is 0, of the
	// function's code.
	compileNote func(r *Runtime, cl *closure, osrAt int)
	// noteOnly has the runtime refuse each compile it asks once compileNote
	// has been called, and ask for one once a function's budget is spent,
	// whatever its caches learned meanwhile (jitRegWarmUp): it runs in the
	// interpreter alone, and asks for the same functions in every run, which
	// neither native code decides nor what a cache by address let go of.
	noteOnly bool
	// markCheck, where set, is called at each of the tier's checks of the
	// mark of a function's caches (jitFeedbackMark), with the function,
	// before the check reads it: the test that the mark moves wherever the
	// caches learned something.
	markCheck func(cl *closure)
	// markTaken, where set, is called where the tier takes the mark of a
	// function's caches that its next check compares with
	// (jitRegTierMark), with the function, after it has.
	markTaken func(cl *closure)
	// typedViewMade, if set, is called at each view's copy jitTypedView
	// makes.
	typedViewMade func()
	// pollMade, if set, is called at each of loops' polls Go gives a
	// new budget and native code goes on after, once Go has brought the
	// frame up to date there (jitRegRehome), with whether it had a
	// description to do so by; noRehome has it bring none up to date.
	pollMade func(described bool)
	// rehomeEvery, if not 0, is the runtime's jitRehomeEvery.
	rehomeEvery int
	// epochNow and flushNow, if set, stand in for the cache's clocks
	// (epoch, flushNow); clocks, if set, for both where it says so --
	// every test runtime's held but those a test lets run
	// (jit_clocks_test.go) -- and clocksHeld says it holds them, which
	// has the JIT count the collected patterns' code as held too
	// (seesCollections).
	epochNow, flushNow func() uint64
	clocks             func(s *jitState) (uint64, bool)
	clocksHeld         bool
	// parkNow, if set, stands in for parking's clock (parkClock).
	parkNow func() time.Duration
	// flushAge, if not 0, is the runtime's jitFlushAge.
	flushAge uint64
	// compileRepeat, codeHook and crossHook, where set, are the runtime's
	// JITCompileRepeat, JITCodeHook and JITCrossHook.
	compileRepeat int
	codeHook      func(f JITFunction, text []byte, code *mir.Code)
	crossHook     func(f JITFunction, code *mir.Code, err error)
	// tierHook, where set, is the runtime's JITTierHook, and compileClock
	// its JITCompileClock.
	tierHook     func(JITTierEvent)
	compileClock func() time.Duration
	// bgDone has each compile handed to the workers waited for as it is
	// handed over (jitRegSubmit): done at once, it is installed at the
	// checks after, as any is, however long the workers would have taken.
	bgDone bool
	// bgUnstarted keeps each compile handed to the background from the
	// workers (jitRegSubmit): queued, no worker begins it, as where every
	// worker is busy.
	bgUnstarted bool
	// workspaceBack, where set, is called with each compile in the
	// background as its install hands its workspace back (letGoApart);
	// placeAtInstall has each placed by its install, not its worker.
	workspaceBack  func(*jitRegJob)
	placeAtInstall bool
	// bgReplayed, where set, is called by the worker with each compile in
	// the background once it has put back what its snapshot's questions
	// took back (workRecovering's replay).
	bgReplayed func(*jitRegJob)
	// snapAsked, where set, is called with each question a snapshot asks
	// ahead (jitRegSnapshotOf), its results as the feedback gave them, and
	// whether they answer something.
	snapAsked func(s *jitSnapshot, m jitSnapMethod, arg int64, answered bool, results []any)
	// snapWalked, where set, is called by a snapshot's walk on the
	// runtime's goroutine before it asks the copies of each call of s's
	// register code at register pc rpc (discover).
	snapWalked func(s *jitSnapshot, rpc int)
	// snapBad, where set, is asked of each snapshot jitRegSnapshotOf
	// gathers whether to take it for one whose questions' effects it
	// cannot take back (jitSnapshot's bad), which no question makes it
	// now.
	snapBad func(s *jitSnapshot) bool
	// snapKeepsFeedback has a snapshot keep the register feedback it was
	// asked of (jitSnapshot's rf) past its asking, for a test to ask it
	// again.
	snapKeepsFeedback bool
	// procs, if not 0, stands in for GOMAXPROCS where the runtime's mode
	// asks it (jitBackgroundNow).
	procs int
	// builderMade, if set, is called at each loop string builder jitAppend
	// makes. Last, past the fields native routines read (rxStop), so that
	// it moves none of their offsets.
	builderMade func()
}

// jitSetEncoding sets s's encoding and options as its runtime's test
// config says: the process's (jitEncoding, mir.Settings), but what the
// test set. Compiles from then on are made so.
func (s *jitState) jitSetEncoding() {
	t := &s.rt.jitTest
	s.enc = jitEncoding
	if t.marking != nil {
		s.enc.WriteBarrier = uint64(uintptr(unsafe.Pointer(t.marking)))
	}
	if t.storeRef != 0 {
		s.enc.StoreRef = t.storeRef
	}
	if t.callGo != 0 {
		s.enc.CallGo = t.callGo
	}
	s.enc.Round = t.round.or(s.enc.Round)
	s.enc.PadJCC = t.padJCC.or(jitPadJCCDefault.or(s.enc.PadJCC))
	s.enc.AVX = s.enc.AVX && t.avx.or(true)
	if t.edgeClock != 0 {
		s.enc.EdgeClock = t.edgeClock
	}
	s.enc.CheckRefs = s.rt.heap.Checked()
	if s.enc.CheckRefs {
		s.young.knowPools()
	}
	s.enc.PlainStores = t.plainStores
	s.enc.CageBase = uint64(s.rt.heap.Base())
	s.opts = mir.Settings()
	s.opts.Annotate = t.annotate.or(s.opts.Annotate)
	s.opts.CheckAllocations = t.checkAllocations.or(s.opts.CheckAllocations)
	s.opts.TableExits = t.tableExits.or(s.opts.TableExits)
	s.opts.NoC2 = t.noC2.or(s.opts.NoC2)
	s.opts.CheckBroken = t.checkBroken
	s.opts.NarrowPools = max(s.opts.NarrowPools, t.narrowPools)
	s.opts.Fill = t.fill
	s.opts.NoBudgetRegs = t.noBudgetRegs.or(s.opts.NoBudgetRegs)
}

// jitNoInlined reports whether the runtime's compiles inline fn nowhere
// (jitTestConfig's noInline).
func (r *Runtime) jitNoInlined(fn *bytecode.Function) bool {
	n := r.jitTest.noInline
	return n != nil && n(fn)
}

// jitCompileRepeat, jitCodeHook and jitCrossHook are the runtime's
// JITCompileRepeat, JITCodeHook and JITCrossHook: the host's, or what a
// test made the runtime with.
func (r *Runtime) jitCompileRepeat() int {
	if n := r.jitTest.compileRepeat; n != 0 {
		return n
	}
	return JITCompileRepeat
}

func (r *Runtime) jitCodeHook() func(f JITFunction, text []byte, code *mir.Code) {
	h := r.jitTest.codeHook
	if h == nil {
		h = JITCodeHook
	}
	if h == nil || r.jit == nil || !r.jit.timingGoroutine {
		return h
	}
	// The host's, timed apart from the compile it is called in
	// (jitHookTimed).
	s := r.jit
	return func(f JITFunction, text []byte, code *mir.Code) {
		defer s.jitHookTimed(r.jitCompileClock())()
		h(f, text, code)
	}
}

func (r *Runtime) jitCrossHook() func(f JITFunction, code *mir.Code, err error) {
	if h := r.jitTest.crossHook; h != nil {
		return h
	}
	return JITCrossHook
}

// jitStubWorks sets stubWork by what it follows.
func (c *jitTestConfig) jitStubWorks() { c.stubWork = c.goCallWork != nil || c.breaks != nil }

// jitStressConfig drives the JIT harder than ordinary use, so that tests and
// test262 reach the paths ordinary thresholds rarely do. QJS_JIT_STRESS holds
// a comma-separated list:
//
//	threshold  compile on a function's first framed call
//	budget=N   give loops a budget of N back edges, at the end of which
//	           native code leaves for Go -- not calling Go for another, as it
//	           otherwise does (ssa.GoPoll) -- so that every exit, record and
//	           re-entry is taken
//	deopt=N    finish the invocation in the interpreter at every Nth such
//	           exit, from wherever native code had got to
//	check      have every compile check its register allocation and its
//	           budget registers' ways, and panic where either is wrong
//	           (mir.CheckAllocations, mir.CheckBudgets)
//	background=K
//	           compile in the background (jitRegSubmit), WithJITBackground or
//	           not, and install each compile exactly K checks after it was
//	           handed over (jitDrain), waiting for it if need be: 0 at once
//	miss       with background, have every register compile's worker leave
//	           its build, as one that asked what its snapshot was not asked
//	           (jitSnapMiss), for the runtime's goroutine to build at its
//	           install, so that the path a miss takes is taken by every one
//	takeback   with background, give no compile to a worker, in place of
//	           its schedule: each is taken back at its function's second
//	           ask and made on the spot (jitRegTakeBack), or dropped once
//	           its function goes unused (jitRegDropStale), so that the path
//	           a compile takes where every worker is busy is taken by every
//	           one
//	park       park the code as the runtime returns to its host every time,
//	           not once its running has paid for it (jitReturned), and let
//	           go of the code still parked then, so that code is unparked,
//	           or let go of for an object that died or for going unused,
//	           at the first use after every host's call
//	looks=N    let go of what the JIT keeps of the functions that have no
//	           code and do not run, at a poll every N of the interrupt's
//	           counts, as a script about to pass its memory limit has it
//	           (jitLimitLook)
//	pools=N    arm64's: take each branch to reach N bits less far than it
//	           does (mir.NarrowPools), so that code of every length has
//	           pools of veneers, at 8 one about every 500 instructions
//	break=N    break the code of levels waiting in native code, at about
//	           every Nth place script may run above them, as what the code
//	           depends on breaks it, and check that they leave where their
//	           calls return, each answered for once (jitBreaks). It is not
//	           part of this config, which every runtime copies
//	           (never: at none, for a run to compare with)
//	gc=M       with break, run a collection at every Mth such place
//	mark=K     with break, have about one function in K run by the handlers
//	           and come to Go at each of its statements (regcomp's
//	           StressMark), a place to break its callers' code at
//	polls=own  with break, leave the polls the pace they have without it,
//	           for tests whose counts more of them change
//
// It is read once, as QJS_NONATIVE is, and each runtime takes a copy.
type jitStressConfig struct {
	threshold  bool
	background bool
	budget     uint16
	deopt      uint16
	// checks is background's K.
	checks uint16
	miss   bool
	// primLeave, for tests, has a write of a primitive's property leave
	// native code at a host exit, its site never learning the primitive
	// (jitPolySite's prim): the tests of what an exit with no entry after
	// it does -- on-stack replacement, objects carried unmade -- make one
	// so.
	primLeave bool
	// park is QJS_JIT_STRESS's park.
	park bool
	// takeBack is QJS_JIT_STRESS's takeback.
	takeBack bool
	// looks is QJS_JIT_STRESS's looks' N.
	looks uint16
}

var jitStressDefault = parseJITStress(os.Getenv("QJS_JIT_STRESS"))

// jitPadJCCDefault is QJS_JIT_PADJCC's, read once, or a tool's
// (JITPadJCC). With 1 every runtime's amd64 compiles pad their hot jumps
// off 32-byte boundaries (abi.CPU's PadJCC), as on the cores with Intel's
// JCC erratum, whatever the host, so that the padded code is checked on
// any machine; with 0 none do, on those cores too, so that what the
// padding is worth there is measured against the same code unpadded.
// Unset, the host decides (abi.HostCPU). A test that wants either sets
// its runtimes' jitTestConfig.padJCC.
var jitPadJCCDefault = map[string]testSwitch{"1": switchOn, "0": switchOff}[os.Getenv("QJS_JIT_PADJCC")]

func parseJITStress(spec string) jitStressConfig {
	var c jitStressConfig
	for _, item := range strings.Split(spec, ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(item), "=")
		n, _ := strconv.ParseUint(value, 10, 16)
		switch name {
		case "threshold", "1":
			c.threshold = true
		case "budget":
			c.budget = uint16(n)
		case "deopt":
			c.deopt = uint16(n)
		case "background":
			c.background, c.checks = true, uint16(n)
		case "check":
			mir.CheckAllocations, mir.CheckBudgets = true, true
		case "pools":
			mir.NarrowPools = uint8(n)
		case "miss":
			c.miss = true
		case "park":
			c.park = true
		case "takeback":
			c.takeBack = true
		case "looks":
			c.looks = uint16(n)
		}
	}
	return c
}

// JITStats reports what the JIT has done in this runtime so far.
func (r *Runtime) JITStats() JITStats {
	s := r.jit
	if s == nil {
		if r.jitEnabled {
			return JITStats{Budget: int64(r.jitBudget()), Pooled: jit.PooledWorkspaceBytes()}
		}
		return JITStats{}
	}
	return JITStats{Compiled: s.compiled, Entries: s.entries, Guards: s.guards,
		Hosts: s.hosts, Budgets: s.budgets, Interpreted: s.interpreted, InBaseline: s.inBaseline, SSAEntries: s.ssaEntries, SSARecords: s.ssaRecords, Unframed: s.unframed,
		Held: int64(s.held()), Budget: int64(r.jitBudget()), Evicted: s.evicted, Refused: s.refusedRoom,
		Reoptimized: s.reoptimized, Inlined: s.inlined, InlinedCode: s.inlinedCode,
		Pooled: jit.PooledWorkspaceBytes(), Retired: len(s.regRetired), RetiredHeld: int64(s.regRetiredBytes), RetiredMost: int64(s.regRetiredMost), Contexts: len(s.ssaCtxs), ContextsMost: s.ctxMost, ContextsShrunk: s.ctxShrunk,
		Parkings: s.parkings, Parked: s.parkedCount, Unparked: s.unparked, Baseline: uint64(s.blCompiles), WentOn: s.wentOn}
}

// The runtime's modes of compiling (jitBackground): on the spot, the
// runtime's goroutine waiting for each compile; on the process's workers;
// and on the workers where the process has more than one P, on the spot
// where it has one (jitBackgroundNow).
const (
	jitOnSpot uint8 = iota
	jitInWorkers
	jitInWorkersAuto
)

// SetJITBackground has the JIT compile on the process's workers, the
// runtime's goroutine running on meanwhile, and install the code once it is
// done, whatever GOMAXPROCS is; or, off, the runtime wait for each compile,
// which is the default of a Runtime New makes. It is set before the
// runtime runs anything. It is not a field of Config: a field more there
// changes New's code, and package vm's every function after it moves.
func (r *Runtime) SetJITBackground(on bool) {
	r.jitBackground = jitOnSpot
	if on {
		r.jitBackground = jitInWorkers
	}
}

// SetJITBackgroundAuto has the JIT compile on the process's workers where
// GOMAXPROCS is more than 1, and on the spot where it is 1, as decided at
// each compile (jitBackgroundNow).
func (r *Runtime) SetJITBackgroundAuto() { r.jitBackground = jitInWorkersAuto }

// jitBackgroundNow reports whether the runtime's mode has its compiles made
// on the workers now. With one P, a worker runs only when the runtime's
// goroutine is preempted, which native code never is, so that a compile
// handed over waits for a time slice, the function running in the
// interpreter meanwhile: at GOMAXPROCS 1 the V8 suite's first runs took 1.5
// to 4.8 times as long as on the spot, Octane's Typescript 27% longer. The
// WebAssembly engine's optimizing tier decides so too.
func (r *Runtime) jitBackgroundNow() bool {
	switch r.jitBackground {
	case jitInWorkers:
		return true
	case jitInWorkersAuto:
		if n := r.jitTest.procs; n != 0 {
			return n > 1
		}
		return runtime.GOMAXPROCS(0) > 1
	}
	return false
}

// JITBackground reports whether this runtime runs the JIT and compiles in
// the background now (SetJITBackground, SetJITBackgroundAuto,
// QJS_JIT_STRESS's background).
func (r *Runtime) JITBackground() bool {
	return r.jitEnabled && (r.jitBackgroundNow() || r.jitStress.background)
}

// jitScheduled reports whether QJS_JIT_STRESS's background schedules the
// installs, each at its Kth check: not with takeback, whose compiles no
// worker begins.
func (r *Runtime) jitScheduled() bool {
	return r.jitStress.background && !r.jitStress.takeBack
}

// JITCacheCounts reports what the JIT's cache dropped in this runtime: the
// code it flushed for going unused (flush).
func (r *Runtime) JITCacheCounts() (flushed uint64) {
	if s := r.jit; s != nil {
		return s.flushed
	}
	return 0
}

// jitStressDeopt reports whether this budget exit should finish the
// invocation in the interpreter (jitStressConfig.deopt).
func (r *Runtime) jitStressDeopt(s *jitState) bool {
	if r.jitStress.deopt == 0 {
		return false
	}
	s.stressExits++
	return s.stressExits%uint64(r.jitStress.deopt) == 0
}

type jitRealmFields struct {
	_ [0]func() // nothing compares two
	// jitSelf is the realm's half of its code's keys in the cache (jitKey),
	// made once: weak.Make searches its span's specials at each call.
	jitSelf                        weak.Pointer[Realm]
	jitCharCodeAt, jitFromCharCode Value
	// jitSubstring, jitSlice, jitSubstr and jitCharAt are
	// String.prototype's substring, slice, substr and charAt, whose
	// one-character results native code makes itself
	// (ssa.OpSubstringChar).
	jitSubstring, jitSlice, jitSubstr, jitCharAt Value
	// jitLoops are Array.prototype's methods native code makes loops of
	// (ssa.ForEachSite), by their kind (abi.LoopForEach and those after
	// it); nil for none. jitTypedLoops are %TypedArray%.prototype's of the
	// same names, whose loops native code makes of a typed array's calls
	// (abi.LoopTyped): map's and filter's results typed arrays Go makes
	// where the species is the type's own (jitNewTypedResult).
	jitLoops, jitTypedLoops [abi.LoopKinds]Object
	// jitTypedSpecies is %TypedArray%[Symbol.species]'s getter as the
	// realm made it (jitPlainTypedSpecies).
	jitTypedSpecies Object
	// jitParseInt is the global parseInt, Number.parseInt too, whose call
	// of a number native code makes itself (ssa.ParseIntFeedback).
	jitParseInt Object
	// jitBigToString is BigInt.prototype.toString, whose call on a BigInt
	// native code makes by a call of Go of its own (ssa.GoBigString).
	jitBigToString Object
	// jitSearches are String.prototype's and Array.prototype's indexOf,
	// lastIndexOf and includes, by their kind (jitSearchNames), whose calls
	// on strings and arrays native code makes by a call of Go of their own
	// (ssa.GoIndexOf).
	jitSearches [jitSearchKinds]Object
	// jitPlainSet is a filter of the refs of the leaves whose calls
	// jitGoCallPlain makes without a frame (jitLeafOp, of the runtime's
	// leafFns), and of Math's functions, whose calls of numbers it makes
	// so (jitPlainMath), which a call of Go is asked to be of before
	// anything else of it is looked at: a bit for each ref's hash
	// (jitPlainSlot), set for each of theirs -- where Date.now's calls had
	// spent 7% of their time on a walk of eight -- and of a few others',
	// which jitPlainCall then refuses. A table of them, of 64,
	// took 32 of them: the String methods' made 34, and two, by the order
	// a map gave them, were called with frames.
	jitPlainSet [8]uint64
	// jitMapNexts are %MapIteratorPrototype%.next and
	// %SetIteratorPrototype%.next, whose iterators a for...of's step
	// native code makes walks itself (ssa.MapStepFeedback).
	jitMapNexts [2]Object
	// rx holds the realm's native RegExp glue state (jit_regexpglue.go),
	// nil until the first JIT RegExp leaf call in this realm.
	rx *jitRegExpRealm
	// objectValueOfFn is Object.prototype.valueOf as the realm made it,
	// which tells an object that converts by no method of its own
	// (chainConvertsPlain, jitCmpLearnOperand).
	objectValueOfFn Object
}

func (r *Runtime) jitRecordObjectValueOf(o Object) { r.objectValueOfFn = o }

// jitPlainSlot is an object ref's bit in jitPlainSet.
func jitPlainSlot(p uintptr) uint64 { return uint64(p) * 0x9e3779b97f4a7c15 >> 55 }

// The kinds of jitSearches: String.prototype's first, then Array's.
const (
	jitSearchStrings = 0
	jitSearchArrays  = 3
	jitSearchKinds   = 6
)

// jitSearchNames are jitSearches' names, by kind, within each prototype.
var jitSearchNames = [3]string{"indexOf", "lastIndexOf", "includes"}

// jitLoopNames are the methods of jitLoops, by kind.
var jitLoopNames = [abi.LoopKinds]string{
	abi.LoopForEach: "forEach", abi.LoopReduce: "reduce", abi.LoopMap: "map", abi.LoopFilter: "filter",
	abi.LoopSome: "some", abi.LoopEvery: "every", abi.LoopFind: "find", abi.LoopFindIndex: "findIndex",
	abi.LoopSort: "sort",
}

// recordJITStringIntrinsic notes the realm's String.prototype.charCodeAt and
// String.fromCharCode, of String, ctor, which native code makes itself.
func (r *Runtime) recordJITStringIntrinsic(ctor Object) {
	r.jitCharCodeAt = r.objGetOwn(r.proto.str, r.atoms.intern("charCodeAt")).value()
	r.jitFromCharCode = r.objGetOwn(ctor, r.atoms.intern("fromCharCode")).value()
}

// recordJITSubstrings notes the realm's String.prototype substring, slice,
// substr and charAt, once the realm has them all, before any script runs,
// whose one-character results native code makes itself,
// Array.prototype's forEach, reduce and the others whose calls it makes
// loops of (jitLoops), and the leaves it calls without a frame
// (jitPlainSet): once every built-in is made (initGlobals' last step).
func (r *Runtime) recordJITSubstrings() {
	own := func(name string) Value {
		if m := r.objGetOwn(r.proto.str, r.atoms.intern(name)); m.ok() {
			return m.value()
		}
		return Undefined
	}
	r.jitSubstring, r.jitSlice, r.jitSubstr, r.jitCharAt = own("substring"), own("slice"), own("substr"), own("charAt")
	for k, name := range jitSearchNames {
		r.jitSearches[jitSearchStrings+k], r.jitSearches[jitSearchArrays+k] = 0, 0
		if m := own(name); m.IsObject() {
			r.jitSearches[jitSearchStrings+k] = m.Object()
		}
		if m := r.objGetOwn(r.proto.array, r.atoms.intern(name)); m.ok() && m.value().IsObject() {
			r.jitSearches[jitSearchArrays+k] = m.value().Object()
		}
	}
	r.jitBigToString = 0
	if m := r.objGetOwn(r.proto.bigint, r.atoms.intern("toString")); m.ok() && m.value().IsObject() {
		r.jitBigToString = m.value().Object()
	}
	r.jitParseInt = 0
	if m := r.objGetOwn(r.global, r.atoms.intern("parseInt")); m.ok() && m.value().IsObject() {
		r.jitParseInt = m.value().Object()
	}
	r.jitPlainSet = [8]uint64{}
	if m := r.objGetOwn(r.global, r.atoms.intern("Math")); m.ok() && m.value().IsObject() {
		for _, v := range r.objVals(m.value().Object()) {
			if !v.IsObject() {
				continue
			}
			if fd := r.objFn(v.Object()); fd != nil && fd.mathOp != 0 {
				s := jitPlainSlot(uintptr(v.Object()))
				r.jitPlainSet[s>>6] |= 1 << (s & 63)
			}
		}
	}
	for _, o := range r.leafFns {
		if fd := r.objFn(o); fd != nil && (jitLeafOp(fd.elemOp) || fd.elemOp == elemPush) {
			s := jitPlainSlot(uintptr(o))
			r.jitPlainSet[s>>6] |= 1 << (s & 63)
		}
	}
	if r.callFn != 0 {
		// G.call(recv, ...) of a leaf G (jitPlainCall).
		s := jitPlainSlot(uintptr(r.callFn))
		r.jitPlainSet[s>>6] |= 1 << (s & 63)
	}
	for _, ctor := range r.typedArrayCtors {
		if ctor != 0 {
			// new TypedArray(length) (jitNewPlain).
			s := jitPlainSlot(uintptr(ctor))
			r.jitPlainSet[s>>6] |= 1 << (s & 63)
		}
	}
	for _, ctor := range r.collectionCtors {
		if ctor != 0 {
			// new Map() (jitNewPlain).
			s := jitPlainSlot(uintptr(ctor))
			r.jitPlainSet[s>>6] |= 1 << (s & 63)
		}
	}
	for k, p := range [2]Object{r.proto.mapIter, r.proto.setIter} {
		r.jitMapNexts[k] = 0
		if p == 0 {
			continue
		}
		if m := r.objGetOwn(p, atomNext); m.ok() && m.value().IsObject() {
			if fd := r.objFn(m.value().Object()); fd != nil && fd.iterNext == iterNextMap {
				r.jitMapNexts[k] = m.value().Object()
			}
		}
	}
	// %TypedArray%[Symbol.species]'s getter, as the realm made it, which a
	// typed array's map and filter ask their species is
	// (jitPlainTypedSpecies).
	r.jitTypedSpecies = 0
	if r.typedArrayCtor != 0 {
		if sp := r.objGetOwn(r.typedArrayCtor, r.atoms.internSymbol(r.wellKnown.species)); sp.ok() && sp.flags()&propAccessor != 0 {
			if g, _, ok := r.accessorOf(sp.value()); ok {
				r.jitTypedSpecies = g
			}
		}
	}
	for kind, name := range jitLoopNames {
		r.jitLoops[kind], r.jitTypedLoops[kind] = 0, 0
		if m := r.objGetOwn(r.proto.array, r.atoms.intern(name)); name != "" && m.ok() && m.value().IsObject() {
			r.jitLoops[kind] = m.value().Object()
		}
		if r.typedArrayProto == 0 {
			continue
		}
		if m := r.objGetOwn(r.typedArrayProto, r.atoms.intern(name)); name != "" && m.ok() && m.value().IsObject() {
			r.jitTypedLoops[kind] = m.value().Object()
		}
	}
}

// jitLoopKind is the kind of loop native code makes of a call of o
// (abi.LoopForEach and those after it): the realm's Array.prototype.forEach,
// or another of jitLoops; abi.LoopTyped with it for one of jitTypedLoops;
// or 0.
func (r *Realm) jitLoopKind(o Object) int {
	if o != 0 {
		for kind, fn := range r.jitLoops {
			if fn == o {
				return kind
			}
		}
		for kind, fn := range r.jitTypedLoops {
			if fn == o {
				return kind | abi.LoopTyped
			}
		}
	}
	return 0
}

// jitLoopArgc is how many arguments a loop of kind gives its callback, as the
// built-in gives it.
func jitLoopArgc(kind int) int {
	switch kind & abi.LoopKindMask {
	case abi.LoopReduce:
		return 4
	case abi.LoopSort:
		return 2
	}
	return 3
}

// jitLoopPasses is how many arguments the loop native code makes of a call of
// o, a built-in of the realm (jitLoopKind), gives its callback, or -1 for a
// function no such loop is of.
func (r *Realm) jitLoopPasses(o Object) int {
	kind := r.jitLoopKind(o)
	if kind == 0 {
		return -1
	}
	return jitLoopArgc(kind)
}

// jitLoopFn is the built-in whose call a loop of kind is (jitLoopKind), or
// 0.
func (r *Runtime) jitLoopFn(kind int) Object {
	base := kind & abi.LoopKindMask
	if base <= 0 || base >= abi.LoopKinds {
		return 0
	}
	if kind&abi.LoopTyped != 0 {
		return r.jitTypedLoops[base]
	}
	return r.jitLoops[base]
}

// jitLoopTyped is the typed array a loop of a %TypedArray%.prototype
// method's is made over, as Go reads it (jitTypedLoops): a view of a
// number type or a BigInt type (jit_bigtyped.go) and a fixed length, its prototype its type's, the realm's --
// an instance of a subclass, a view that tracks a resizable buffer's
// length, are Go's -- its storage looked at, which native code reads its
// length and elements by (fixedStorage); or nil.
func (r *Runtime) jitLoopTyped(v Value) *typedArrayData {
	if !v.IsObject() || r.objClass(v.Object()) != ClassTypedArray {
		return nil
	}
	t, ok := r.objData(v.Object()).(*typedArrayData)
	if !ok || t.tracking || int(t.kind) >= len(r.typedArrayProtos) || r.objProto(v.Object()) != r.typedArrayProtos[t.kind] {
		return nil
	}
	if t.st == nil && t.fixedStorage() == nil {
		return nil
	}
	return t
}

// jitIsSubstring reports whether o is the realm's String.prototype
// substring, slice, substr or charAt, called with argc arguments: one,
// charAt's, one or two, the others'.
func (r *Runtime) jitIsSubstring(o Object, argc int) bool {
	kind, ok := r.jitSubstringOf(o)
	return ok && (kind != ssa.SubstrAt || argc == 1) && argc >= 1 && argc <= 2
}

// jitSubstringOf is which of the realm's String.prototype substring,
// slice, substr and charAt o is (jitRealmFields), as OpSubstringChar's Aux
// says, if it is one.
func (r *Runtime) jitSubstringOf(o Object) (kind int, ok bool) {
	for _, m := range []struct {
		v    Value
		kind int
	}{{r.jitSubstring, 0}, {r.jitSlice, ssa.SubstrSlice}, {r.jitSubstr, ssa.SubstrLength}, {r.jitCharAt, ssa.SubstrAt}} {
		if m.v.IsObject() && m.v.Object() == o {
			return m.kind, true
		}
	}
	return 0, false
}

// jitCodeFields is the JIT's in a template's closureCode, which every
// closure made from the template shares, as V8's closures share their
// function's feedback and code through its SharedFunctionInfo: how hot the
// function is, its permanent refusal, and the hint of its code, a slot in
// the runtime's hint table (jitState.hints), not a pointer -- none of which
// registers a weak key on cold or refused calls. A closure made anew, as
// each call of a function making an arrow makes one, is as warm as its
// function, and knows its code from its first call: each closure's own,
// the hint of every new one had been 0 until Go made a call of it, which
// ran it in the interpreter, and a generic call of one natively
// (ssa.CallSite's Generic), which finds its code by its hint, had been
// Go's; and a function whose closures are each called a few times, AWFY
// DeltaBlue's forEach callbacks, was never compiled, its calls each warm-up
// of a closure of its own. jitResumeSkip is how many resumptions of a
// generator or an async function whose code is judged slow
// (jitResumeSlow) or refused for host operations alone (jitRegResumed) Go
// makes in the interpreter without looking at the code again
// (jitResumeSkipped), what they count counted ahead.
type jitCodeFields struct {
	jitResumeSkip uint8
	jitHint       [4]byte
	// jitRegRefused says the function is not compiled from its register
	// code; jitReg is its code, nil until compiled (jit_tier.go).
	jitRegRefused bool
	// jitRegHostOnly says the cache held the function's code refused for
	// host operations alone at the last resumption Go made of it, and
	// jitRegColdWork is the work its resumptions have done since, which
	// asks again at jitHotWork (jitRegResumed), kept by the closure's
	// template: no lookup of the cache at each resumption.
	jitRegHostOnly bool
	// jitRan says the function was run without a frame, which no budget
	// counts, since the last look for functions that no longer run
	// (jitIdleLook).
	jitRan bool
	// jitFedWas is how many layouts the caches of the property sites held,
	// up to 255, as they were last emptied while the function idled
	// (jitIdleLook), 0 if they never were.
	jitFedWas uint8
	// superKnown says that a super() of native code has learned the
	// template's function as a parent (jitRegSuperSeen), for one that
	// learns no more to ask nothing of any other. In the padding before
	// jitRegColdWork.
	superKnown     bool
	jitRegColdWork uint16
	// jitLearned counts what the template's caches have learned: a new
	// entry, an entry's holder or index changed, an entry forgotten, a
	// named site taken past its cases, a keyed site given up, a read or
	// an addition noted past what an entry holds, a literal's root or
	// layout (siteLearned) -- never a hit, a fill with what a cache held
	// before, nor a fill of a named site past its cases, compiled
	// megamorphic whatever it holds (jitCacheLearned, jitFillCache). It is the
	// mark the tier compares (jitFeedbackMark). In the padding before
	// jitReg.
	jitLearned uint32
	jitReg     *jitRegEntry
	// jitRegKey is the template's function's key in the realm its closures
	// run in (jitRegKeyOf), made at its first use.
	jitRegKey jitKey
	// jitRegCounts are what the feedback dispatcher counted of the
	// function's register code (jit_freq.go): its runs, then the
	// calls made at each of its call sites; nil until its call sites'
	// caches are made, and in a runtime that runs no JIT.
	jitRegCounts []uint64
	// jitRegOps is the function's register code's operand lattice
	// (jit_lattice.go): a byte for each instruction, of the kinds of
	// value the operands of an arithmetic, comparison or bitwise one met
	// (abi.Operands), which the feedback dispatcher ORs in, and two past
	// them, whether it has run to a return and whether a compile took it
	// for nothing (jitLatticeRan); nil in a runtime that runs no feedback
	// dispatcher.
	jitRegOps []uint8
	// jitRegTick counts down the work of the function's register code
	// left of its budget, from jitRegTickSet, which the feedback
	// dispatcher's returns count, each its return's position plus one
	// (jitRegArm): at 0 or less they mark its calls for Go (jitEnters),
	// which spends their work (jitRegCallTier).
	jitRegTick, jitRegTickSet int64
	// jitRegEdges counts down the work of the function's budget left for
	// its frames' back edges in the interpreter, from jitRegEdgesSet: each
	// backward jump its distance, which the feedback dispatcher's jumps
	// (nativegen's feedback.go) and the Go table's (regEdgeTick) subtract,
	// as V8's JumpLoop spends its function's budget. At 0 or less they end
	// the budget of back edges, so that the jump's check (regBackEdge)
	// spends the work counted (jitRegLoop) and counts again
	// (jitRegArmEdges). 0, the template's at first, has its first back
	// edge's check begin it.
	jitRegEdges, jitRegEdgesSet int64
	// jitBL is the template's baseline code (jit_baseline.go), its
	// function's, which every template of it is given (blGive), nil until
	// then, and jitBLMap its pc map's address, which the baseline table's
	// resume stub reads: 0 while there is none.
	jitBL    *jitBaseline
	jitBLMap uintptr
	// jitBLEntry is the template's entry word: its baseline code's start,
	// where the owned calls enter a callee (nativegen's enterDispatch); 0
	// where it has none.
	jitBLEntry uintptr
	// jitBLOff is how far past the feedback table the table lies that the
	// template's frames dispatch through in a feedback context: 0, the
	// template's at first, while it has no baseline code, else the
	// baseline table's. Written where jitBLMap is (blGive, jitBLDrop),
	// read at every entry of the handlers (nativeSetTop). jitBLTypedOff is
	// the typed code's, past the typed table (blTypedOffSet): the typed
	// baseline table's too where the map is due (blTypedDueMap), whose
	// stub notes it, and clears the map but not this word: the stub then
	// goes on in the typed table.
	jitBLOff, jitBLTypedOff uintptr
	// jitBLTyped is the template's typed code's baseline code, and
	// jitBLTypedMap its pc map's address, which the typed baseline
	// table's resume stub reads: 0 while there is none.
	jitBLTyped    *jitBaseline
	jitBLTypedMap uintptr
	// jitBLUsed is set by the typed code's baseline code at its entry from
	// the table and at a back edge's spent budget; the function's baseline
	// code sets its own word (blUse's used).
	jitBLUsed uint64
	// blLeft counts the baseline tier's budget of the template's code:
	// armed at the budget's end less the work (blArm), the feedback
	// dispatcher's returns add the run's work -- the returning
	// instruction's position, as V8's Return spends its budget -- and its
	// back edges their distances, and the add that overflows spends it,
	// the template then asked for (blDue). 0, which no add brings to an
	// overflow, where nothing is counted.
	blLeft int64
	// jitCallFB is the template's per-call-site feedback vector
	// (jit_callfeed.go): shared jitIn seen targets and the targets met by
	// the handlers at each call site, nil until a site becomes polymorphic
	// or is wired to a GoCallState. Last, after every field the handlers
	// read before it.
	jitCallFB []jitCallFeed
	// jitRegArmRuns is the function's runs counted (jitRegCounts' slot 0)
	// when its budget's work left was last armed (jitRegArmTicks): the runs
	// since, which the work no longer says (jitRegRunsSince).
	jitRegArmRuns uint64
}

// hint is the hint of the code of cl's function, its template's closures'
// (jitCodeFields), 0 for a closure with nothing of a template's.
func (cl *closure) hint() uint32 {
	if cl.closureCode == nil {
		return 0
	}
	return binary.LittleEndian.Uint32(cl.closureCode.jitHint[:])
}

// setHint has cl's template name slot h of the hint table, 0 for none. One with no
// record names none: the walk that takes back what the templates name goes by the
// records (regForgetHints), and a template that has died names none once a function
// is made of it or it is given a record anew (forgetCaches).
func (cl *closure) setHint(h uint32) {
	if cc := cl.closureCode; cc != nil && (h == 0 || cc.recordID != 0) {
		binary.LittleEndian.PutUint32(cc.jitHint[:], h)
	}
}

func (cc *closureCode) forgetHint() { cc.jitHint = [4]byte{} }

// jitHintSlot is a slot of the hint table (jitState.hints): its function's
// address, which is not a reference -- the cache's keys are weak -- but
// what a closure's function must be for the closure's hint to name the
// slot's link (regHint).
type jitHintSlot struct {
	_  uintptr
	fn uintptr
	// link is the function's link, which a generic call reads (abi's
	// HintTable); the slot is padded to a power of two, which native code
	// indexes it by.
	link *jitLink
	_    uintptr
}

// jitKey is what the cache keeps code by: a function and the realm the code
// is for, as V8 keeps optimized code by native context. Code is compiled for
// its realm -- its literals' pools, the prototypes and the functions it
// checks against, what it calls natively -- and a realm that runs the same
// bytecode, a compiled program run in two, warms up and compiles its own.
// A function's lowering is the realm's no more than its bytecode is, and
// is shared (jitState.lowered). Both halves are weak: a realm a host has
// let go, as a function collected, takes its entries with it (age).
type jitKey struct {
	weak.Pointer[bytecode.Function]
	realm weak.Pointer[Realm]
}

// gone reports whether k's function or its realm has been collected.
func (k jitKey) gone() bool { return k.Value() == nil || k.realm.Value() == nil }

// jitRealmKey is the current realm's half of a jitKey. Native code runs in
// the realm it was compiled for, and a call of a function of another
// switches r.Realm before it gets here, so that is the running function's,
// or, in a compile, the compiled function's (jitRegCompile).
func (r *Runtime) jitRealmKey() weak.Pointer[Realm] {
	re := r.Realm
	if re.jitSelf == (weak.Pointer[Realm]{}) {
		re.jitSelf = weak.Make(re)
	}
	return re.jitSelf
}

// jitKeyOf is the key of fn's code for the current realm.
func (r *Runtime) jitKeyOf(fn *bytecode.Function) jitKey {
	return jitKey{weak.Make(fn), r.jitRealmKey()}
}

// jitRegKeyOf is jitKeyOf(cl.fn), which register code's every call of Go,
// exit and level of a native call asks, kept by cl's template
// (jitCodeFields' jitRegKey), not found by the function's address:
// weak.Make finds or makes the runtime's handle of fn at each call -- a
// search of its span's specials -- a sixth of AWFY's CD under the register
// JIT. A closure of another realm than the running one's -- the callee of a
// native caller's call of Go, asked to be compiled once the call has
// returned (jitRegKnownCallee) -- has its own realm's (regKeyOfClosure):
// its code, and what is learned of it, are that realm's, whoever asks.
func (r *Runtime) jitRegKeyOf(cl *closure) jitKey {
	cc := cl.closureCode
	if cc == nil || cl.realm != r.Realm {
		return r.jitState().regKeyOfClosure(cl)
	}
	if cc.jitRegKey.Pointer == (weak.Pointer[bytecode.Function]{}) {
		cc.jitRegKey = r.jitKeyOf(cl.fn)
		r.jitCodeOfTemplate(cc)
	}
	return cc.jitRegKey
}

type jitEntry struct {
	// osr is the code compiled for frames waiting at the function's loops
	// (jitRegLoopCode), each for the loop whose header is its osrAt, or a
	// refusal there: the function's, as V8 keeps a function's code for
	// on-stack replacement in its feedback vector's slot of the loop,
	// whatever code of its own the function has. It goes at its own
	// deoptimization, at one of the function's code inside its loop, at
	// the install of function code built from more learning than it was
	// (jitRegCached), and with the function's code when that is let go of
	// (regDropOSR). osrJob is such code's compile in the background,
	// which the frames waiting at the loop wait out in the interpreter
	// until it is installed (jitRegInstall).
	osr    []*jitRegEntry
	osrJob *jitRegJob
	// ssaSerial counts the code's compiles: which code a site's
	// deoptimization was in (jitPolySite's missed).
	ssaSerial uint32
	// inlineSize is the function's register code's size, inlining's
	// (jitRegInlineSize), plus 1: 0 until it is first asked.
	inlineSize int32
	// inlineability is what the register code inlineRC alone decides of
	// the function's inlining (jitRegInlineabilityOf), nil until asked.
	inlineability ir.Inlineability
	inlineRC      *bytecode.RegCode
	// ssaStats is what the code did: how often it was entered, left for
	// Go, failed a guard (by bytecode PC) and polled.
	ssaStats jitSSAStats
	reopt    bool
	reopts   uint8
	// overAsked says the code was marked to be compiled again for a number
	// stored over an element that was none (jitOverSeen).
	overAsked bool
	// calledIn counts native callers' calls of the code that its links
	// counted (jitLink's in) before they counted afresh or were let go
	// of: the calls its report counts (JITReport's Native) went down at
	// each, -jitreport's figures for the function negative.
	calledIn uint64
	// bridgeWork is the work of the runs the handlers' bridge entered and
	// that returned with no call of Go (jit_bridge.go): the back edges they
	// took, each at its code's loops' mean length, which the bridge's
	// return counts natively. It is the function's work toward its next
	// compile (jitRegSpent) as a run Go entered counts its stretches'
	// (ssaStats' work), and judges nothing: without it, a function the
	// bridge entered spent its budget at its calls alone, and its code was
	// compiled again later (Typescript's walker, 1,254 invocations at the
	// base and 1,577 with the bridge).
	bridgeWork uint64
	// bridgeKey is the key the function's state is kept under (regLearned),
	// set as it is adopted: the cache's entry of the key is the one code of
	// the function whose entry word (jitRegEntry's bridgeWord) the
	// function's state -- a slow judgment, a compile due again, a callee
	// left to Go -- is read into (jitBridgeWordOf).
	bridgeKey jitKey
	// reoptAsks counts the times the code was marked to be compiled again
	// for what it learned (jitRegReopt): a compile in the background
	// prepared before the last of them (jitRegJob's asks) was built from
	// feedback asked ahead of it, and its install leaves the mark set.
	reoptAsks uint32
	// ssaHostsLeft are the PCs of the host operations of its own the code
	// leaves to Go (ssa.Func's HostsLeft): a call there its code has never
	// been seen to make is one seldom made (jitRegFeedback's InlineExit).
	// Each install makes it anew, never writing the list it replaces, so
	// that a copy of its header is the list as it was when copied.
	ssaHostsLeft []int32
	// regCallsMade marks, of register code's learning, the register pcs of
	// the calls Go made for its code or at its exits (jitRegCallSeen), a
	// bit each, of register code regCallsMadeOf instructions long: a call
	// its code leaves to Go and has never made is seldom made
	// (jitRegFeedback's InlineExit). A pc's first call makes the set anew,
	// a copy with its bit, never writing the set it replaces, so that a
	// copy of its header is the set as it was when copied. A count, made
	// in place, had been read only for whether it was 0.
	regCallsMade   []uint64
	regCallsMadeOf int
	// invalid marks code an eager deoptimization invalidated: Go enters it no
	// more, nor do native callers call it (its link), and the interpreter
	// runs the function until it has spent a fresh budget, tierBudget,
	// when it is compiled again (jitRegInvalidate, jitRegHot) -- as V8's
	// deoptimizer invalidates a function's current code and resets its
	// interrupt budget, and the interpreter's spending it tiers the
	// function up again. tierMark is the function's caches' feedback
	// (jitFeedbackMark) when the budget began, taken from a template
	// (tierMarkOf): a change since on that template delays the compile by
	// another budget, V8-like (NotifyICChanged, which raises the budget at
	// the change itself, not at the check once it is spent). deopts
	// counts the code's eager deoptimizations, compiles apart, with no
	// limit, as V8 sets none: each widens the site it failed at
	// (jitRegSiteDeopted), so that they are bounded by the function's
	// sites.
	invalid      bool
	osrRequestPC uint32 // loop header where the frame asked for code (requested)
	tierBudget   int64
	tierMark     uint64
	deopts       uint16
	// warming marks an entry made before its function is compiled
	// (jitRegHot), which holds its budget, tierBudget, and its caches'
	// mark, tierMark, while the interpreter spends it (jitRegWarmUp).
	warming bool
	// requested marks a function whose budget a frame's back edges spent
	// in one of its loops, which a function's code has no entry at: its
	// code is asked for there and compiled at its next call (jitRegHot),
	// and the frame goes on in the interpreter. Until then its frames'
	// back edges count osrBudget, and each time they have spent it, a
	// check finding a frame still in a loop raises osrUrgency; once that
	// is past the loop's depth, and the first raise has not gone
	// back to an earlier header or a later raise has come, code is built
	// at that loop's header for the frame (jitRegEntry's frameOnly), as
	// top-level code is. Compiled at the check, the function's code of a
	// function called once -- an emulator's set-up loop over 65,536
	// addresses -- was never entered, and was compiled again at each of
	// its loop's deoptimizations.
	requested  bool
	osrUrgency uint8
	// fedArmed marks a callee its native callers know while its runs are
	// short of the feedback's budget (jitRegArmFed): the call of Go its
	// count's end sends makes it unknown again (jitRegCallTier), so that
	// the call asks whether to compile it for them.
	fedArmed  bool
	osrBudget int64
	// fwdWaited are the callers whose warm-ups a forwarder's budget was
	// counted again for, while each was live (jitRegForwardWaits).
	fwdWaited []jitFwdWait
	// regFed says the back edges of a register function's frames have
	// spent the work its caches are given before its budget begins
	// (jitRegLoop).
	regFed bool
	// learning marks valid code that learned at its exits what to be
	// compiled again for, which it is once it has spent tierBudget past
	// tierBase, with tierMark unchanged (jitRegLearnedDue).
	learning bool
	tierBase int64
	// tierLearned is what a register function's code had learned
	// (jitLearnedCount) when its budget for it last began, which a call
	// of Go its native run makes compares (jitRegLearnedDueWith).
	tierLearned int
	// starts counts Go's entries at a function's start, not into a loop;
	// goOns the runs of it the interpreter went on with where its code
	// left them (jitRegGoOn).
	starts, goOns uint64
	// osrWork is the work the interpreter did in the function's loops
	// before Go entered its code at one of them (jitRegLoop), which its
	// budget for what it learned counts as an invocation's (jitRegSpent).
	osrWork int64
	// jitLearned is what the function's code has learned, which outlives
	// its compiles, and which its code for on-stack replacement shares.
	*jitLearned
	// genLearned marks a generator's step learned since the code was
	// compiled (jitRegGenStepSeen).
	genLearned bool
	// polyReopt marks code to be compiled again for its property sites
	// (jitLearned's poly).
	polyReopt bool
	// nativeOut counts the native callers' calls that left native code
	// from inside it (jitRegUnwound); notNative marks code native callers
	// no longer call, for leaving on too many (jitUnwindShare), until Go
	// has made nativeRetry calls to it, more for each time it was found to
	// (nativeBackoff, jitNativeRetry).
	nativeOut     uint64
	notNative     bool
	nativeRetry   uint32
	nativeBackoff uint8
	// regCallers are, for a function's register code (jitState's
	// regLearned), the keys of the functions whose register code calls it
	// natively, through its link, at a plain call (jitRegPlainLinks), up
	// to jitNativeCallers: compiled again to inline it once its calls are
	// decided (jitRegCallersReopt). Keys,
	// which hold no function alive: what a caller learned outlives its
	// code.
	regCallers []jitKey
	// regCounted marks, for a function's register code, the state the
	// JIT keeps for it (jitState's regLearned), whose bytes (bytes) count
	// in what the JIT holds (regHeld, regAccount); regFlushed marks one
	// whose code the cache let go of (regLetGo), whose next compile is one
	// again of code dropped (jitState's recompiled).
	regCounted, regFlushed bool
	// inlineReopt marks code to be compiled again for the calls found to
	// inline. upgradeReopts counts the times it was to inline a call it
	// makes natively, its callee now inlining its own calls
	// (jitRegCallersReopt), and unwindReopts the times it was for leaving
	// native code on too many of its native callers' calls (jitRegUnwound).
	inlineReopt bool
	// reoptStuck says the compile reopt asks for was put off for want of
	// room, none queued in the background (jitRegReoptimize): the calls of
	// Go its learning would remove count in the code's judgments again
	// (jitRegGoLearned) until it learns more (jitRegReopt).
	reoptStuck    bool
	upgradeReopts uint8
	unwindReopts  uint8
	// entrySlow marks code Go no longer enters (jitRegStretchWork); loopSlow
	// code whose native stretches within an invocation do not pay -- its
	// exits (jitRegStretchWork), its calls of Go (jitRegRunGoProfit) --
	// which Go does not enter by on-stack replacement either.
	entrySlow bool
	loopSlow  bool
	// typed marks typed code's (asmTwin), compiled at its module's link
	// with no speculation: no stretch, call of Go or exit judges it, as
	// none of them is a speculation's cost (jitRegStretchWork).
	typed bool
	// deferred marks a refusal for want of room in the JIT's budget, made at
	// the cache generation in generation: it is retried once that has moved
	// on.
	deferred bool
	// codeLost marks a state whose code a major collection let go of, for an
	// object it was compiled for that had died, or that came back from parking
	// without its code (jitCodeLost): the flush has
	// it hold no object once its function goes unused (regFlush), as where
	// it lets go of the code itself.
	codeLost   bool
	generation uint64
	// reoptRoom is how many bytes more than it holds the entry's last
	// compile needed and was refused, for want of room in the budget: the
	// room a compile again asks for before it compiles (jitRegReoptimize).
	reoptRoom int
	// bytes is what a function's register state holds, as last measured
	// (regAccount), which the cache counts against the JIT's budget while
	// it holds the state; busy marks a state whose function is being
	// compiled, which the cache does not let go of meanwhile to make room.
	bytes int
	busy  uint8
	// used is the cache's epoch (jitState.epoch) at which the state was
	// last found used -- its uses other than at the look before, seen --
	// or made; serial orders states by when they were made. The cache lets
	// the least recently used go to make room (makeRoom). flushSeen is its
	// uses at the cache's last look for code to flush (regFlush).
	used, seen, serial uint64
	flushSeen          uint64
	// slowCalls counts the calls the interpreter made, that did not enter
	// its code (entrySlow).
	slowCalls uint64
	// invoked is how many times the interpreter invoked the function
	// before it had code (jitRegInvoked, jitRegArm) -- invocations, not the
	// work its loops' back edges spent of its budget, which a call's
	// frequency is not made of (jitRegCalledOften). Its code keeps it
	// (jitRegCompileFor). See invocations.
	invoked int64
	// slowFrom is the count, of slowCalls, jitNativeRetry calls before Go
	// enters the code again, judging it afresh (jitRegRetrySlow), and
	// slowBackoff how many times it has: jitNativeRetry<<slowBackoff calls
	// are declined in between.
	slowFrom    uint64
	slowBackoff uint8
	// reoptNow says the compile again its code is due for (reopt) waits
	// on no budget (jitRegLearnedDue): asked for an inlined callee that
	// leaves the code at every call (jitRegInlineDue), which is no
	// feedback to settle.
	reoptNow bool
	// oftenAsks counts the times Go asked whether to compile the function
	// for a native caller while the caller's frequency of calling it was
	// not known yet (jitRegNativeCalleeN): up to jitCountsEnough, its
	// calls Go's meanwhile, which ask again.
	oftenAsks uint32
	// tierMarkOf is the template tierMark was taken from: a mark of
	// another's is no change of what the caches learned
	// (jitRegMarkMoved). After every field the native handlers read
	// (NativeLayout).
	tierMarkOf weak.Pointer[closureCode]
	// takes counts the levels of the function's code the handlers' bridge
	// entered that Go took over (jitBridgeTake), which count no entry of
	// the function's -- the bridge's entry counted the call, in its link --
	// nor a stretch its code is judged by (judgedStretches), and slowJudged the
	// times its code was judged slow (entrySlow); the report shows both
	// (JITFunction's Takes and SlowJudged).
	takes, slowJudged uint64
	// gaveWork is the work the stretches Go began at the code's entries did
	// in the code they gave the frame to by calls in tail position
	// (jitRegTailTo), which the stretches' one crossing bought too: the
	// code is judged by it beside the work done in its own (judgedWork).
	// Laid last, past the fields the native handlers read (NativeLayout).
	gaveWork uint64
	// nativeFrom is slowCalls as it stood when notNative was last set: the
	// calls declined since count toward native callers calling the code
	// again, as nativeRetry's do (jitRegRetrySlow).
	nativeFrom uint64
	// tierChange is tierBudget as it stood when a cache of the function
	// last changed state since the mark was taken (jitICChanged), and
	// tierChanged says one did: the raise a moved mark asks for once the
	// budget is spent is counted from that change (jitRegWarmUp).
	tierChange  int64
	tierChanged bool
	// loopRetried says the code, found slow for its loops (loopSlow), was
	// given another try (jitRegRetrySlow) whose calls of Go are not judged
	// yet (jitRegRunGoProfit): every run Go begins meanwhile is judged at
	// them, one begun at the code's start too (jitRegRun's judges).
	loopRetried bool
	// tierChangeMark is the caches' mark after the change tierChange
	// notes: a mark that differs from it at the budget's end is of a
	// change since that no fill noted, and the raise is counted from the
	// check (jitRegWarmUp).
	tierChangeMark uint64
	// refeed is tierBudget as it stood once the function's sites' caches
	// were emptied (idleRefeed), until the compile's check that finds them
	// fed again (jitRegFedAgain), 0 where they were not; unfed the runs
	// invoked counted before it, which left its caches nothing
	// (jitRegFedOwn).
	refeed, unfed int64
	// majorTraceGen records the last major engine-heap GC generation that
	// traced this learned state from a live template or active frame.
	majorTraceGen uint64
}

// judgedWork is the work l's code is judged by (jitRegStretchWork): the
// work done in its own code, and what the stretches its entries began did
// in the code they gave the frame to (gaveWork).
func (l *jitEntry) judgedWork() uint64 {
	return l.ssaStats.work + l.gaveWork
}

// jitLink is where native callers call a function's code, as V8's code
// calls a function through the code it holds, whatever code that is now:
// the address of the code's entry at its start, which they jump to (mir's
// native calls, ssa.CallSite's Entry), or 0 while there is none they may
// -- no code, code that leaves too often (notNative), code the cache
// dropped -- when a native call of it is Go's (mir's goCall); and the calls they
// made to it since its code was last compiled, which they count
// (CallSite's Count). It outlives the function's entries: the cache may
// drop an entry, its code with it, and compile the function again, and
// the callers' code, which holds the link's address, calls the new code
// through it, never code that is gone, nor leaves for Go at every call
// for want of a target compiled since. Callers' code is compiled to call
// any code of the function: what it writes for the callee -- its
// arguments, its receiver if its body reads one (UsesThis), the receiver
// coerced -- is the function's, not one compile's.
//
// The function's link is found by its key (jitState.regLinks).
type jitLink struct {
	entry uintptr
	// body is the code's entry at its start, past its call entry, where a
	// call in tail position goes on in the frame it gives up (mir's
	// tailJump): 0 whenever entry is.
	body uintptr
	in   uint64
	// refs counts the code that calls through the link, which keeps it
	// while any does (regPruneLinks).
	refs int
	key  jitKey
	// The function's frame and flags (abi.LinkCoerce...), for a generic
	// call (abi.Encoding's Link fields).
	params, locals, frame, flags uint64
	// hint is, for a register link (regLinkOf), its slot of the hint
	// table (regHint), which generic calls find it by; 0 for none.
	hint uint32
	// gen is, for a generator's function, its code's generator entry,
	// where a loop's step that resumes one natively jumps (ssa.CallSite's
	// Gens), or 0 while there is none it may: 0 whenever entry is, for
	// the same reasons, and for a generator's code entry always is.
	gen uintptr
}

// setCode has native callers call code through l: its call entry, which
// makes the callee's frame (abi.Context's ReturnTo), and its start, where
// a call in tail position goes on; and a generator's steps its generator
// entry. Code with no call entry has each native call of it made by Go
// (mir's goCall).
func (l *jitLink) setCode(code *jit.SSACode) {
	l.entry, l.body, l.gen = code.CallEntry(), code.EntryAddress(0), code.GenEntry()
	if l.entry == 0 {
		l.body = 0
	}
}

// clearCode has native callers call l's function's code no more: they
// leave its calls, and its generators' steps, to Go.
func (l *jitLink) clearCode() {
	l.entry, l.body, l.gen = 0, 0, 0
}

// Weak keys prevent a refusal or cached program from retaining a source graph.
// Native entry cannot call Go, so buffers are shared only until a guard exit.
type jitState struct {
	// manyRealms says a look of the cache's has found code kept for
	// another realm than the current one's (jitFlushRealms).
	manyRealms bool
	// recompiled counts the compiles of functions whose code the cache
	// had let go of (regLetGo).
	recompiled uint64
	// unavailable marks a runtime the OS will not give executable memory.
	unavailable bool
	// reporting marks a runtime whose JIT notes why its runs ended in the
	// interpreter and what its calls of Go made, for RegNativeStats
	// (SetJITReport).
	reporting bool
	// rt is the runtime s is the state of, whose current realm is the
	// realm of the entries it asks for (jitKey).
	rt *Runtime
	// regCache is the code compiled from functions' register code, by the
	// same keys (jit_native.go): the cache's other form.
	regCache map[jitKey]*jitRegEntry
	// regLinks are the links native callers call functions' register code
	// through, by the same keys (jit_call.go).
	regLinks map[jitKey]*jitLink
	// regGoOn is the frame the interpreter runs where register code left
	// it with no entry, and regForced marks the interpreter's check made
	// due at once at its next back edge, where Go goes on in its code
	// (jitRegGoOnAt, jitRegLoop); regGoOnFrom is the code whose run left
	// it, which a frame that goes on in it again went on in already
	// (jitRegLoopCode). regGoOnOSR says whether that run was
	// begun at a loop's header, by on-stack replacement (jitRegStretch's
	// osr), and regGoOnRun hands it to the run that goes on with the
	// frame (jitRegGoOnAt): 1 for a run begun at the function's start, 2
	// for one begun at a loop, 0 for a run of its own. regGoOnDepth is the
	// frames' depth when it was left: a back edge of a frame above it, a
	// callee the rest of its turn calls, is no check of it (jitRegLoop).
	// regGoOnDue hands on, as regGoOnRun its run, that a level's frame left
	// only for a compile due (jitDrive's due).
	regGoOn      *frame
	regGoOnFrom  *jitRegEntry
	regGoOnDepth int
	regForced    bool
	regGoOnOSR   bool
	regGoOnRun   uint8
	regGoOnDue   bool
	// regGives says the run jitRegRun is about to go on with
	// (jitRegGoOnAt) may have its frame given to another function's code
	// by a call in tail position (jitRegTailTo): its continuation in the
	// interpreter is jitRegRun's, which runs the code of the closure the
	// frame has then, where that is not the one it began with. regGiveHeld
	// holds the code of each function the frame of the stretch under way
	// was given away from, whose native code the stretch may still be in,
	// let go of as the stretch ends.
	regGives    bool
	regGiveHeld []*jitRegEntry
	// regGoCallee is the closure a call of Go native code made is about to
	// enter, and regGoEntered the one Go entered for it (jitRegEnter): the
	// call counts once toward its native callers calling it again, at the
	// entry, not again at its learning (jitRegKnownCallee).
	regGoCallee, regGoEntered *closure
	// calleeAsked is the address of the closure a call of Go native code
	// made last had counted toward its compile for its native callers
	// since the call returned (jitRegNativeCalleeN): the call's callee,
	// where the call's learning counted it, which jitRegCalleeAsk then does
	// not -- or the function the site's cache holds, another. An address,
	// which keeps nothing alive: the closure of a realm dropped since,
	// held, had kept the realm.
	calleeAsked uintptr
	// tailsGiven counts the frames Go entered code with that native code
	// gave to another function's code in place (jitRegTailTo).
	tailsGiven uint64
	// hostRefusals counts the compiles refused for host operations alone
	// (jitRegCompile's hostOnly), which a refusal not made again is not
	// (jitRegHostOnlySame).
	hostRefusals uint64
	// regPaused is the frame of a native call a poll unwound, or a call of a
	// function whose template had no register code (codePaused), which Go
	// goes on with in its code (jitRegFinishLevel): each is a pause, and the
	// call leaves native code, as its native callers count it
	// (jitRegUnwound), at the first exit after it that is neither nor its
	// return.
	regPaused *frame
	// regHeld is what the register code in regCache takes (held), and
	// what the JIT keeps for each function besides, its learned state in
	// regLearned (regAccount).
	regHeld int
	// regLearned is what the code made from a function's register code
	// learned at its exits, by the function's key, kept across its
	// compiles: an entry holding only what it learned (jitLearned), by
	// register pc -- the pcs whose guards failed, which its next compiles
	// build generic (jitRegFeedback's Generic), and the property sites'
	// cases, primitives and megamorphic marks (jitRegPropertySeen).
	// regSerial numbers the
	// register code's compiles (jitRegEntry's serial).
	regLearned map[jitKey]*jitEntry
	regSerial  uint32
	// regLowered are the programs of functions' register code, by the
	// function's key (jitRegLower).
	regLowered map[jitKey]*jitLowering
	// hintsTaken are the closures whose functions' hints the compiles under
	// way, hintsDepth of them, have taken (jitHintsOnce).
	hintsTaken []*closure
	hintsDepth int
	// regLowerLook is the cache's age (agedAt) at the flush's last look at
	// regLowered, before which a program not asked for since is let go of
	// (regFlush).
	regLowerLook uint64
	// regBuilds are the feedback of the register compiles under way on
	// the runtime's goroutine, built or installed (jitRegCompile,
	// jitRegInstall): the links their code is to call through, which no
	// code holds yet (jitLink's refs), are let go of by none meanwhile
	// (regUnlink).
	regBuilds []**jitRegFeedback
	// regHostOps counts register code's host exits by the register
	// instruction Go ran whole, by its operation, for tests
	// (RegNativeStats' HostOps): an array, not a map of the operation's
	// name, whose hashing and string had cost each exit more than the
	// rest of counting it.
	regHostOps [bytecode.ROpCount]uint64
	// regEnded counts the runs of register code that ended in the
	// interpreter (interpreted) by why they did, the instruction they
	// left at and its function, while the JIT reports (RegNativeStats'
	// Ended); regEndWhy is why jitRegLeft last left a frame to it.
	regEnded  map[string]uint64
	regEndWhy string
	// wholeLeft counts the instructions Go ran whole for native code that
	// did not go on natively (jitRegWhole), for tests (RegNativeStats').
	wholeLeft uint64
	// regGoOps counts register code's calls of Go that may run script by
	// what they made (noteRegGoCall), while the JIT reports
	// (RegNativeStats' GoCallOps).
	regGoOps map[jitRegGoKey]uint64
	// regLearnedCalls counts those of them of a callee the code was
	// compiled to call at the instruction (RegNativeStats' LearnedGoCalls).
	regLearnedCalls uint64
	// flushGC is the collector's cycle (jitGCEpoch) the flush last let go
	// of what a cycle's end does at (flush).
	flushGC uint64
	// resumed counts native calls whose callee Go finished, after which
	// their callers' code went on natively (jitRegUnwind); resumedLevels
	// those whose caller was itself a level Go was finishing.
	resumed, resumedLevels uint64
	// loopsFinished counts the loops of built-ins' calls Go went on with
	// at an exit (jitRegLoopFinish).
	loopsFinished uint64
	// sortsRestarted counts the sorts native code made (ssa's sortCall)
	// that left it, which Go then sorted again from the first.
	sortsRestarted uint64
	// materialized counts the closures Go made at exits that native code
	// had not made (jitRegMaterialize).
	materialized uint64
	// searchArgs are a search's arguments (jitSearch), given to its Go
	// function, which keeps nothing of them, and cleared after.
	searchArgs [2]Value
	// ssaShared is what the contexts from ssaSharedFrom on hold of what
	// they share (jitShareContexts); ssaSharedGen counts the times either,
	// or bounds, changed, which a call of Go compares, not the struct.
	// sharedLooks counts the entries that looked it up anew, which an
	// entry whose contexts still hold it (jitSharedHolds) does not.
	ssaShared     jitShared
	ssaSharedFrom int
	ssaSharedGen  uint64
	sharedLooks   uint64
	// bounds are how deep the contexts' native calls may go, which they
	// all point to (abi.Bounds), and jitShareContexts writes; levelBound
	// the LevelLimit the VM's frames alone would give, which more contexts
	// raise it to (jitAddContexts).
	bounds     abi.Bounds
	levelBound uint64
	// rtCtx is the runtime context (F3-DESIGN 3): the one context native
	// code runs every level in, its runtime-wide words written where Go
	// writes the contexts' (jitGrowContexts, jitShareContexts,
	// jitStackRoom), with In words of its own.
	rtCtx *abi.Context
	// viewTop is one past the deepest context Go last made a view of a
	// native callee's level in (jitLevelViews).
	viewTop int
	// walkLevel, past one, is the context of the one level the walk's check
	// (jitTestConfig's walkCheck) checks where an unwinding makes a frame
	// of or ends each of its levels -- the whole walk checked once, at its
	// start -- 0 elsewhere.
	walkLevel int
	// ctxShrunk counts the times contexts were given back
	// (jitShrinkContexts), and ctxMost is the most there have been.
	ctxShrunk uint64
	ctxMost   int
	// hintTable is hints for native code (abi.HintTable), which every
	// context points to, as they do to mega (abi.MegaCache).
	hintTable abi.HintTable
	mega      *abi.MegaCache
	// megaHeld is what mega is part of, while the JIT holds it (megaHold).
	megaHeld *megaTables
	// charStrings are the runtime's strings of one character below 256, by
	// code unit, which native code makes a string's elements and
	// String.fromCharCode's of (abi.Context.CharStrings): the strings
	// unitString hands out.
	charStrings *[256]Value
	// typeofCells are the runtime's strings typeof answers, in
	// typeofNames' order, which native code loads typeof's answer from
	// (ssa.OpTypeofCell): typeofString's strings.
	typeofCells *[8]Value
	// builders are the strings loops' appends build (jitAppend), until
	// native code leaves for Go (jitFreezeBuilders); appended counts the
	// appends made in place.
	builders []String
	appended uint64
	// arena holds the code of every entry, in its code range: address
	// space reserved for the runtime's budget, committed a chunk at a
	// time, however many functions the runtime compiles.
	arena *jit.Arena
	// blFirst says every template is given baseline code at its first
	// run, and blOnly that the optimizing tier compiles nothing
	// (JITBaselineFirst, JITBaselineOnly, jitTestConfig's baselineFirst).
	// blBytes is what the baseline code made holds, with its maps, which the
	// budget counts (held); blCompiles, blInsns, blOwnedInsns and
	// blTime what the compiles made and took.
	blFirst, blOnly, blTier bool
	// blCodes are the functions' baseline code, by their register code,
	// and when each was last seen used: the flush's tick and the cache's
	// epoch. The register codes are held weakly, so that the code of a
	// program dropped is collected with it, and kept while its program
	// is, for the program's next run; what a collected register code's
	// baseline code held is given back as the tier next looks
	// (blDropDead).
	blCodes map[weak.Pointer[regCode]]*blUse
	// blLook is the cache's epoch at its last look at them (blVictims).
	blLook uint64
	// blTyped counts the typed codes given baseline code (jitBLTypedCompile).
	blTyped                                    int
	blBytes, blCompiles, blInsns, blOwnedInsns int
	blTime                                     time.Duration
	blMisses, blRuns                           [256]uint64
	// blEntryFails counts the baseline code's entries whose loads found
	// no number (baseline's Template.EntryFails).
	blEntryFails uint64
	// blGoCompares counts the comparisons baseline code had Go make
	// (nativeBLCompare), where the runtime counts (JITBaselineCount).
	blGoCompares uint64
	// blGoProps counts the property reads and writes of megamorphic sites
	// baseline code had Go make (nativeBLProp), where the runtime counts.
	blGoProps uint64
	// blPhases is JITBaselineStats' Phases.
	blPhases [4]time.Duration
	// blQueue are the templates due their baseline code that wait for
	// their batch (jitBLEnqueue), held weakly, and blQueued its count of
	// their instructions. A queue that never fills -- a program run and
	// done -- keeps no closure alive (V8-like: V8's batch compiler's queue
	// is a WeakFixedArray of its functions' SharedFunctionInfos).
	blQueue  []blQueued
	blQueued int
	// blJobs are the batches compiled in the background, blPending their
	// functions' register codes, blBgTime what their workers took, and
	// blSerial numbers the compiles.
	blJobs    []*blJob
	blPending map[*regCode]bool
	blBgTime  time.Duration
	blSerial  int
	// blBgCompiles counts the compiles installed from the background, and
	// blDues the templates' budget checks.
	blBgCompiles, blDues int
	// blZoneGrows counts the buffers the installed compiles grew within
	// their zones past what they reserved (baseline.Stats' ZoneGrows), and
	// blOutgrown the compiles whose assembler's buffer outgrew its room
	// into the Go heap (Outgrown).
	blZoneGrows, blOutgrown int
	// regexpHost places the runtime's patterns' native code in the arena,
	// within the budget (jitRegExpNative); nil until the first pattern.
	regexpHost *regexp.NativeHost
	// generation advances whenever the cache releases code, which is when a
	// program refused for want of budget may fit.
	generation uint64
	// hints holds each register link a closure remembers in a slot, from 1
	// (jitCodeFields, hint; regHint); hintFree are the slots free, which no
	// template names.
	hints    []jitHintSlot
	hintFree []uint32
	// budget is what the JIT may hold (jitBudget), as of the last compile;
	// lowerBytes what its lowerings hold (jitLowering.bytes), which, with
	// its register code (regHeld) and what the runtime's JIT holds besides
	// (sharedBytes), it holds (held).
	budget     int
	lowerBytes int
	// perInstr is about how many bytes of the budget an entry holds for
	// each instruction of its function's bytecode, from the last compiles:
	// how much room a compile is likely to need (makeRoom).
	perInstr int
	// victims is makeRoom's list of what it may reclaim, made at victimsAt
	// (1 plus the epoch): its first victimHeap are a heap in the order it
	// reclaims them (jitVictimCompare), which the looks after it in the
	// epoch take from the top of (victimTake); victimLeft is what those
	// held when listed.
	victims     []jitVictim
	victimsAt   uint64
	victimHeap  int
	victimLeft  int
	hosts       uint64
	entries     uint64
	guards      uint64
	budgets     uint64
	osrs        uint64
	compiled    uint64
	reoptimized uint64
	// unwound counts the native calls Go finished (jitRegUnwind) after their
	// callees left native code or paused at a poll, and callsLeft those
	// whose callees left it: at an exit, not a poll, or after a poll paused
	// them (jitRegUnwound).
	unwound, callsLeft uint64
	// invalidated counts the codes invalidated (jitRegInvalidate), and
	// topDeopts those invalidated at a site already built at the top of its
	// ladder (jitRegSiteDeopted), which widens it no further: none should
	// be, and the tests that run code deoptimizing over and over check it.
	// siteTop says the deoptimization counted last was such a one, for the
	// tier trace's (JITTierEvent's Top).
	invalidated, topDeopts uint64
	siteTop                bool
	// siteStale says the deoptimization counted last was of code compiled
	// no later than the site's last one counted (jitRegSiteDeopted), which
	// teaches nothing more (jitRegDeoptSeen).
	siteStale bool
	// shapeDeopts counts the deoptimizations at property sites of code Go
	// entered, for a shape the code was not compiled for or a site that
	// knew none (jitRegDeoptSeen), and at calls that knew none
	// (jitRegUnfedSeen); shapeHosts such exits inside inlined callees,
	// which leave the operation to Go (jitRegInlineLeft): among guards and
	// hosts, the exits that feed the sites' caches.
	shapeDeopts, shapeHosts uint64
	// budgetSeed varies the back-edge budget (backEdgeBudget), which is
	// stressBudget under QJS_JIT_STRESS's budget.
	budgetSeed   uint32
	stressBudget int
	// charCodeAtKey is the atom jitStringMethod looks charCodeAt up by,
	// once charCodeAtKnown: one never freed, a built-in's name.
	charCodeAtKey   Atom
	charCodeAtKnown bool
	// Room, so that no field past it moves.
	_ int
	// lowered are the functions' programs (jitRegLower), and whether each may
	// be inlined (its jitLowerInline lowering's error).
	lowered     map[weak.Pointer[bytecode.Function]]*jitLowering
	interpreted uint64
	// inBaseline counts those of interpreted whose template had baseline
	// code to go on in (JITStats' InBaseline).
	inBaseline uint64
	// slowResumes counts the looks at code judged slow that resumptions
	// made, each for the next jitSSAProbe too (jitRegEnter).
	slowResumes uint64
	// osrLearned counts the loops' entries compiled apart from their
	// functions' code (jitRegLoopCode).
	osrLearned  uint64
	wentOn      uint64
	stressExits uint64
	// ssaCtxs are the contexts native code runs in, one for each run of
	// native code (jitRegStretch), and those Go makes its views of native
	// callees' levels in (jitLevelViews), ctxTop the
	// first free; ssaCtx is the one Go entered last, whose exit it reads.
	// They are made jitContexts at a time, linked (abi.Context.Next), and
	// never move: more are added while native code runs in them
	// (jitGrowContexts).
	ssaCtxs []*abi.Context
	ctxTop  int
	ssaCtx  *abi.Context
	// runCtxs is how many contexts there are, len(ssaCtxs), for native code
	// to read. A run begins in one of them that has another past it, which
	// its start needs: Go's entries and the handlers' bridge each
	// compare ctxTop+1 with this one number, so it lies by ctxTop. Written
	// where contexts are added and given back.
	runCtxs int
	// goRuns are, by context, what a run of native code began there has
	// pinned (jitRegPinLevel); goPinned the code calls of Go are suspended
	// in, innermost last.
	// regGoMark is goMark for register code: the last call of Go a native
	// callee's code made (jitRegCalleeProfit).
	regGoMark jitRegGoMark
	// lazy are the native levels whose frames calls of Go put off, the
	// innermost call's last; the Runtime's jitLazyTop is the depth below
	// which they are (jitLazyLevels).
	lazy []jitLazyLevels
	// lazyCalls counts the calls that put frames off, and lazyMade the
	// times frames put off were made.
	lazyCalls, lazyMade uint64
	goRuns              []jitGoRun
	// calleeOpen is, by context, what closures a native callee made
	// captured of its locals, not closed yet (abi.Context's Open), and
	// calleeFrame the frame a callee's context stands for while Go makes
	// one or closes them (jitCalleeFrame).
	calleeOpen  [][]upvalue
	calleeFrame frame
	goPinned    []*jitRegEntry
	// regRuns are the register frames native code made from register
	// code runs on, by context (jitRegStretch), which its calls of Go
	// make theirs on (jitRegGoCall); regPending is a call of Go one made
	// that its exit finishes.
	regRuns    []jitRegRun
	regPending jitGoPending
	// regNestLevels and regNestFrames hold, as a stack, the levels a call
	// of Go from a native callee's code under way runs past and the frames
	// Go made of them (jitRegGoCallNested): such calls nest, script they
	// run making native calls that call Go, each taking its stretch past
	// the one it runs in.
	regNestLevels []jitRegLevel
	regNestFrames []*frame
	// regRunAt is one past the context of the run of register code whose
	// native code runs now (jitRegStretch), 0 where none does or a stack
	// form's run is the innermost: the run a call of Go from a native
	// callee's code is of (jitRegRootOf), known without a walk down its
	// levels. Set with the clock its code went on at (jitRunMark).
	regRunAt int
	// bridged counts the levels the handlers entered by their code's call
	// entry (the bridge) that run natively, not taken by Go: each call of
	// Go from native code takes them first (jitBridgeTakeAll), while it is
	// not 0. The bridge counts it up and its return down, natively.
	// regBridge is, by context, the stretch of a level Go took
	// (jitBridgeTake) until its code leaves (nativeJITExit).
	bridged   int
	regBridge []jitStretch
	// bridgeIns counts the bridge's entries; bridgeNoCtx its calls left
	// to Go for want of a context free; noContext the runs Go did not
	// enter for the same want (jitRegStretch), each a call the
	// interpreter ran (JITBridgeCounts).
	bridgeIns, bridgeNoCtx, noContext uint64
	// bridgeCleaned is bridgeIns when the contexts were last cleaned of
	// what the bridge's levels left in them (jitBridgeClean).
	bridgeCleaned uint64
	// jitIns, jitInFallbacks and jitInEnds count the calls of callees
	// with no optimized code levels made by the handlers (jitIn, natively),
	// the ones jitIn left to Go where a level could have made them, and
	// the callees' frames Go ended (jitInEnd) (JITInCounts).
	jitIns, jitInFallbacks, jitInEnds uint64
	// linkIns, linkTails and linkEnds count the native calls of callees
	// with no optimized code made by the handlers (linkIn), those of them
	// calls in tail position that gave their frame up (linkTail), and the
	// callees' frames Go ended (jitLinkInEnd) (JITLinkCounts); linkThrow is
	// what such a callee threw, which Go ended, pending for the lazy exit
	// its call's level leaves by (jitLazyLeft).
	linkIns, linkTails, linkEnds uint64
	linkThrow                    error
	// jitInRefused counts, by reason, the calls jitIn left to Go
	// (JITInRefusals).
	jitInRefused [jitInReasons]uint64
	// cmpResume is a comparison the native routine began (jitCompare)
	// that Go goes on with: the operand whose valueOf it called and what
	// that answered, which the comparison's call of Go takes in place of
	// the operand's conversion (jitRegCompareMade). jitCmps and
	// jitCmpCalls count the comparisons the routine made whole and the
	// calls of script it made for them, counted natively, and jitCmpPlain
	// those Go made for it with no frame (jitGoStagedPlain;
	// JITCompareCounts).
	cmpResume                         jitCmpResume
	jitCmps, jitCmpCalls, jitCmpPlain uint64
	// jitInL is the level whose callee jitIn runs by the handlers, the
	// address of its In words (an *abi.InWords), written natively (jitIn,
	// jitBack), the one before it in them (InPrevL): the levels whose
	// frames below their callees' Go makes where it reads one
	// (jitInMakeFrames), each level's context its In words' slot's
	// (jitInCtx). A plain word, never the collector's to trace: the In
	// words are the state's (inBlocks).
	jitInL uintptr
	// regLazyLevels and regLazyFrames hold, as a stack, the levels of
	// calls of Go from native callees' code that put them off
	// (jitLazyLevels' reg) and the frames Go made of them once one was
	// read (jitRegMakeLazy).
	regLazyLevels []jitRegLevel
	regLazyFrames []*frame
	// regRoom is the most slots any register code compiled takes past its
	// window (jitRegEntry's scratch and frame), which the contexts' StackEnd
	// leaves below the VM's stack's end (jitStackEnd): a native call of
	// register code, or a call in tail position, checks the room for the
	// callee's window alone, a constant, and its code's frame fits past it.
	regRoom uint64
	// regLevels is the most contexts past its own any register code
	// compiled makes its inlined frames in at an exit (jitRegEntry's
	// inlineLevels), which only its start checks: the contexts past every one
	// native code runs in are kept that far (jitShrinkContexts).
	regLevels int
	// regLevelsFound counts the levels of native calls Go found the code
	// of and pinned (jitRegLevelAt): the work a call of Go from a native
	// callee's code does for the levels below it.
	regLevelsFound uint64
	// regNestedCalls counts the calls of Go from native callees' code
	// (jitRegGoCallNested), and regLazyMade the times the levels such a
	// call put off were made (jitRegMakeLazy), and regLazyLevelsPut the
	// levels such calls put off.
	regNestedCalls, regLazyMade, regLazyLevelsPut uint64
	// regRetired are register entries the cache let go of while their
	// code was in use -- runs in it, native calls of it Go has the levels
	// of, or pinned (goPinned): a native call of it under way, which a
	// call of Go from its level returned to -- where a level running it
	// finds it (jitRegLevelAt), closed once none is (regClose,
	// jitRegCloseRetired).
	regRetired []*jitRegEntry
	// regSelves are the entries that have code or are compiled, by their
	// ids (jitRegSelf), which native calls' contexts name them by;
	// regSelfIdle the ids given back, taken again first; regUnnamed how
	// many times Go read a native call's context that named no entry of
	// its function's (jitRegCodeNamed), or a level's that was marked no
	// native call's (jitRegLevelCode): a breach, 0 in every run.
	regSelves   []*jitRegEntry
	regSelfIdle []uint32
	regUnnamed  uint64
	// regJobs are the register compiles in the background, in the order
	// they were handed over, and regPendingJobs each by its function's
	// key (jit_bg.go).
	regJobs        []*jitRegJob
	regPendingJobs map[jitKey]*jitRegJob
	// regSnapMisses counts the register compiles in the background whose
	// build asked what their snapshot was not asked, built at the install.
	regSnapMisses uint64
	// regResumes counts the suspended frames of register code entered in
	// their native code where they resumed (jitRegEnter from regGenRun).
	regResumes uint64
	ssaEntries uint64
	ssaRecords uint64
	// rehomed counts the registers Go brought up to date at loops' polls
	// (jitRegRehome), and rehomeDue the polls that may to pass over before
	// the next that does.
	rehomed   uint64
	rehomeDue int
	// backendPanics counts the compiles a backend refused for panicking.
	backendPanics uint64
	// inlined counts the callees the code placed inlines, and inlinedCode
	// their size (ssa.Func's Inlined, InlinedCode).
	inlined, inlinedCode uint64
	// bigLeafs counts the BigInts' operators native code had made
	// without a call of Go (jitBigLeaf), bigLeafNew the new blocks it
	// made them in, none having been given back.
	bigLeafs, bigLeafNew uint64
	// leafFast counts the leaves' calls native code made through the VM's
	// routine for them (jitLeafGo), leafRefused those it left to an exit.
	leafFast, leafRefused uint64
	// goFast counts the other calls of Go native code made through the
	// VM's routine for them (jitGoDirect), goStub those made through a
	// routine of their own (abi.Encoding's GoStubs, jit_gostub.go).
	goFast, goStub uint64
	// frameOps counts native code's calls of Go that make an operation on
	// a frame of register code (jitRegFrameOp), each finding its level:
	// what native code leaves to them, its tests and the frames' work
	// count; calleeFrameOps those on a native callee's level (abi.Context's
	// Live), not the frame Go entered the code with.
	frameOps, calleeFrameOps uint64
	// ssaKeeps is the most keep cells (abi.Context.Keep) any code compiled
	// uses: what Go clears in a native callee's context.
	ssaKeeps int
	// exitScratch is what exits that leave their frames to Go are read
	// into (jit.ExitScratch).
	exitScratch jit.ExitScratch
	// scans counts the cache's looks for what to reclaim (makeRoom),
	// evicted the entries dropped to make room, flushed those
	// dropped for going unused (flush), and refusedRoom the times there was
	// none to be made. floor is what the
	// JIT held at the last look that it could not reclaim -- young code,
	// code that runs, what the runtime's JIT needs -- and floorAt 1 plus the
	// epoch of that look, or 0 once something it held has gone since: until
	// then, the floor only rises, and a need past the budget above it is
	// refused without another look. agedAt is 1 plus the epoch the cache
	// last found its entries' uses in (age), and flushedAt the flush's tick
	// at its last look for code to flush (flush).
	scans, serial, evicted, flushed, refusedRoom uint64
	floor                                        int
	floorAt, agedAt, flushedAt                   uint64
	// settling marks settle's look past the budget, which takes young
	// code too (regVictims, regReclaim); inSettle, settle itself, whose
	// looks settle nothing again (keepWithin); and settleAfter counts the
	// compiles and installs under way, each of which ends with a settle.
	settling, inSettle bool
	settleAfter        uint16

	// What follows is last so that it moves no field before it, which
	// the interpreter's and the native code's calls of Go read.
	//
	// copies are the object spreads Go learned to make by their layouts
	// (jitCopyFast), made the first time one is learned.
	copies *[jitCopyEntries]jitCopyEntry
	// arrayIter is where arrays find their iteration's methods, to spread
	// them by their elements (jitArrayIterates), of the realm last asked, with
	// which it goes (sweepJITWeak).
	arrayIter jitArrayIter
	// The cache's clocks' time (running): from clockFrom, less
	// compileTime, what the compiles took, and, compiling, the compile
	// begun at compileFrom; compiling counts the compiles begun within
	// it.
	clockFrom, compileFrom time.Duration // by spanclock.Coarse, clockFrom once clocked
	clocked                bool
	compileTime            time.Duration
	compiling              int
	draining               bool
	// goneDue says that the code of functions a cycle of the collector's found
	// dead is to go yet (flush).
	goneDue bool
	// onSpot, while set, has a runtime that compiles in the background
	// compile on the spot (jitInBackground): a typed link's compile the
	// background has no room for (jitTypedLinked).
	onSpot                   bool
	bgSubmitted, bgDiscarded uint64
	// bgTakenBack counts the compiles in the background taken back to be
	// made on the spot, no worker having begun them (jitRegTakeBack).
	bgTakenBack uint64
	// bgDropped counts the compiles in the background dropped unbegun,
	// their functions gone unused (jitRegDropStale), and jobsTick is the
	// flush's tick that last looked for them.
	bgDropped, jobsTick uint64
	// goroutineTimes is the runtime goroutine's part of its compiles,
	// timed while JITCompileClock is set, timingGoroutine while one is
	// being timed (JITGoroutineTimes).
	goroutineTimes  JITGoroutineTimes
	timingGoroutine bool
	// keptFound is the room a snapshot's walk finds a node's calls' targets
	// in (jitWalkData's found), kept from one compile to the next.
	keptFound []jitKeptTarget
	// hookTime is the time the host's hooks took while a compile was
	// timed (jitHookTimed), which its time leaves out.
	hookTime time.Duration
	// arrayRooms are pools with large inherited hints. The weak list
	// releases completed samples without keeping discarded code's pools.
	arrayRooms []weak.Pointer[abi.ObjectPool]
	// plainWrites counts the property writes Go made without a frame for
	// native code (jitGoCallPlain's, RegNativeStats' PlainWrites).
	plainWrites uint64
	// enc and opts are how the runtime's compiles are made: the process's
	// (jitEncoding, mir.Settings), but where a test made the runtime
	// otherwise (jitSetEncoding).
	enc  abi.Encoding
	opts mir.Options
	// regParked is the code parked as the runtime returned to its host,
	// out of regCache, by its function's key (jitRegPark), and parkedOldest
	// no later than the flush's tick the oldest of it was parked at
	// (regAgeParked).
	regParked    map[jitKey]*jitRegEntry
	parkedOldest uint64
	// parkRun is parking's clock (parkClock) as the last parking that
	// parked code ended, parkCost what it, the unparkings since and the
	// looks since that parked nothing cost (parkSpan), and parkedLast the
	// entries it parked (parkDue, parkEach).
	parkRun, parkCost time.Duration
	parkedLast        int
	// parkedPools are the object pools of parked code, each with what its
	// source holds weakly (jitParked's pools).
	parkedPools map[*abi.ObjectPool]*jitParked
	// fillingPool pins an ObjectPool currently being filled so incremental
	// pool.Refs[0..Count) entries remain rooted if allocation triggers GC.
	fillingPool *abi.ObjectPool
	// parkings counts the parkings, parkedCount the code parked, and
	// unparked the code put back in the cache as it was (jitRegUnpark),
	// for tests and the report (JITStats).
	parkings, parkedCount, unparked uint64
	// poolsTakenParked counts the parked pools code was installed taking,
	// and parkedRefills the refills asked of a parked pool, which Go then
	// leaves to make the site's objects (jitRefillPool): neither happens
	// where parking keeps its rule (jitParked's pool), for tests.
	poolsTakenParked, parkedRefills uint64
	// workLooks counts the flushes that looked for idle workspaces to let
	// go of (jit.DropIdleWorkspaces), for tests.
	workLooks uint64
	// siteRegs is the call sites' pass's table by register
	// (jitCallSiteFacts), reused from one closure's pass to the next: the
	// pass ends on the runtime's goroutine, and nothing it hands on points
	// into it.
	siteRegs []int32
	// jitInDepthOff counts the levels whose frame depth jitIn made a
	// callee's frame past otherwise than Go makes it (jitInEnd,
	// jitInMakeFrames): none, which the tests check, the depth jitIn takes
	// the level's depth word's (abi.LevelDepth).
	jitInDepthOff uint64
	// inlineDueNow counts the compiles again asked for at once for an
	// inlined callee that left native code past jitInlineExits
	// (jitRegInlineDue, JITInlineDueNow).
	inlineDueNow uint64
	// jitInMissed counts, by jitInMissedNames' reasons, the calls of Go
	// of functions the handlers may run (jitInCallee) that jitIn could
	// not reach: made from an inlined callee's frame (JITInRefusals). Last
	// in the state, past every word native code reads.
	jitInMissed [jitInMissedReasons]uint64
	// jitInAsks counts the calls of Go of callees jitIn may not call yet,
	// whose native callers' frequency of calling them is not known yet
	// (jitRegNativeCalleeN's oftenAsks).
	jitInAsks uint64
	// jitInAsked counts what Go asked of jitIn at its calls of Go of a
	// function from native code: the census (jitInGoCall) and the learning
	// (jitInLearn), none of them a built-in's (jitInClosure).
	jitInAsked uint64
	// blRoomLook and blRoomFull are the epoch of blMakeRoom's last look
	// and whether it found no room then: the room asked for again within
	// that epoch is not looked for again, nothing there aging meanwhile;
	// blVictimBuf is its list of victims, reused. After the fields the
	// handlers read, which they would move.
	blRoomLook  uint64
	blRoomFull  bool
	blVictimBuf []jitVictim
	// blMegaMisses counts the misses of baseline code that went to the
	// handlers' megamorphic steps, by baseline.MegaOps' index, where the
	// runtime counts (baseline's Template.MegaMisses): after the fields the
	// handlers read, which it would move.
	blMegaMisses [3]uint64
	// blTypedCodes are the typed codes given baseline code at their links
	// (jitBLTypedCompile), keyed weakly by their typed register code: a
	// collected module's code is given back as the tier looks, and idle or
	// aged code is let go of (blFlush, blMakeRoom) and made again at its
	// template's next call (blTypedDueMap): its slice header where it was,
	// among fields the handlers read past it, which a field added here
	// would move.
	blTypedCodes []*blTypedUse
	// blAt holds the address of each register code blCodes has code for
	// (blUse's at): a template's first run asks it before blCodes
	// (blAdopt), whose key would make the register code's weak handle --
	// for every function each of a host's one-shot scripts ran, which the
	// collector then processed. A dead code's address that a new code
	// takes says it may have code, and blCodes says it has none. After
	// the fields the handlers read, which it would move.
	blAt map[uintptr]struct{}
	// depBreaks counts the code a broken dependency invalidated or found
	// invalid, lazyPatched the native calls under way it sent to their
	// code's lazy exit, and lazyExits the levels that left there, by
	// such a return or by a deep call's path's check that failed
	// (abi.ExitJoinLeft) (jit_deps.go): past the fields the handlers read.
	depBreaks, lazyPatched, lazyExits uint64
	// depRefused counts the code invalid at its install, a dependency of
	// which broke while it was compiled (jitDepsCommit).
	depRefused uint64
	// arraySampled are the pools of `new Array()` whose sources hold
	// samples, let go of at a turn's end (jitArraySamplesLetGo): past the
	// fields the handlers read.
	arraySampled []weak.Pointer[abi.ObjectPool]
	// cmpCaches are the caches of the comparisons and operators native code
	// calls Go for, each the entry's whose code calls it (jitRegEntry's
	// cmps): what they name of the heap is swept at every collection
	// (sweepJITCmps), whatever holds their entry.
	cmpCaches []weak.Pointer[jitCmpCache]
	// goEntries counts Go's entries of optimized code, a call's
	// (jitRegEnter) or a frame's at a loop's header (jitRegLoop), by where
	// they came from, jitFrom's kinds (JITGoEntries). entryFrom is the kind
	// a caller on Go's call path names for its callee entryFromCl before
	// the path reaches jitRegEnter (jitNoteEntry), which reads and clears
	// both; the caller clears them as the call returns (jitNoteDone), so that
	// a name a call Go declined is never left to keep its closure, and its
	// realm, alive.
	goEntries   [jitFromKinds]uint64
	entryFrom   uint8
	entryFromCl *closure
	// bridgeTakes counts the levels the handlers' bridge entered that Go
	// took over (jitBridgeTake): at a call of Go the level made, and at an
	// exit (JITBridgeTakes).
	bridgeTakes [2]uint64
	// slowJudged counts the times code was judged slow: by its stretches'
	// work (jitRegStretchWork), and by its native callers' calls of Go of
	// it (JITSlowJudged).
	slowJudged [2]uint64
	// drivesFree are the drives the native loop's levels' runs took and gave
	// back (jitDriveNew, jitDriveFree), cleared.
	drivesFree []*jitDrive
	// bridgeNewToGo counts the constructions baseline code's handlers made
	// the object of and then left to Go, the bridge's check refusing the
	// constructor's code, Go making the object again: its census's
	// (JITBridgeNewToGo).
	bridgeNewToGo uint64
	// loopRuns counts the runs Go entered that a native loop drove, a loop
	// of its own each, by kind (jitLoopRunEntered...): its census's
	// (JITLoopRuns, JITLoopRunsBy).
	loopRuns [jitLoopRunKinds]uint64
	// inNC is the native context of the native loop that runs the
	// innermost run's stretch (nativeLevelGoOn, jitBridgeTake), 0 where
	// Go's loop runs it or a level's calls by the handlers may not be made
	// on it: the native context jitIn pushes a callee's frame on, which
	// every context names through its Region (the jitState). inFail and
	// inGoFast are where jitIn goes where it does not make the call -- the
	// call of Go (jit's CallGo), and the routine of a call of a function
	// (abi.GoStubCall's, jitCallStub) for a call that came by JITInFast --
	// and inCmpAt and inCmpGo the native comparison's routine
	// (jitCompareStub's) and the routine of Go it goes on to for what it
	// does not make (jitCompareRestStub). Words native code reads.
	inNC, inFail, inGoFast, inCmpAt, inCmpGo uintptr
	// levelErr is what a level's stretch ended with where Go could not go
	// on with it after a callee jitIn ran (jitInEnd: its code closed),
	// which the loop's exit of the level takes (nativeJITExit).
	levelErr error
	// nestLeft and nestPC say a run in a native loop of its own
	// (jitRegLoopNest) ended where its code left its frame for good, at
	// register pc nestPC (nativeJITExit).
	nestLeft bool
	nestPC   int
	// takenFor is the context of the level whose call of Go took a level
	// the bridge entered over (jitBridgeTakeAll), which jitIn could not
	// make for that (jitInGoCall's census), until the census reads it.
	takenFor uintptr
	// unlooped counts the runs Go entered with no native loop, their code
	// making no call one serves (jitRegEnter): its census's
	// (JITLoopUnneeded).
	unlooped uint64
	// levelRet says the frame of a level Go unwound as frames of a native
	// loop returned natively (the levelBack routine, which writes it):
	// the loop's exit is its (nativeJITExit, jitLevelReturned). A word
	// native code writes.
	levelRet uintptr
	// unwinds are the native calls Go unwound as frames of the native
	// loop that ran their run (jitUnwindBegin), innermost last, each until
	// its last level ends; unwindNC is that loop's native context while Go
	// ends a stretch it runs (nativeJITExitEnd), and unwindBegun says the
	// stretch's end began an unwinding.
	unwinds     []*jitUnwind
	unwindNC    *nativeCtx
	unwindBegun bool
	// unwoundLevels counts the levels Go unwound that ran as frames of a
	// native loop, by how they went on: finished from where they left, or
	// resumed where their native call returns to -- a level below a top Go
	// finished alone, which the loop enters again in the run's context
	// (jitUnwindTopEnd), among them (JITLoopRunsBy's).
	unwoundLevels [2]uint64
	// boundsKey is the level and the frame depth the bridge's entry last
	// made the contexts' bounds for (bridgeIn: levelBound, bounds), which
	// an entry at the same two -- a loop's calls of one callee -- finds
	// made; each of Go's writes of the bounds sets it to none (-1), so
	// that the next entry makes them again (jitBoundsWritten).
	boundsKey [2]int64
	// fbScratch is the memory the runtime's synchronous optimizing
	// compiles' feedback draws from (jitCompileScratch), one compile at a
	// time (acquireFeedbackScratch), made at the first and kept as long as
	// the state. Past the fields native code reads, so that no offset it
	// reads moves.
	fbScratch *jitCompileScratch
	// jitInMadeLevels counts the levels jitInMakeFrames made Go's frames
	// of, and jitInEndRuns the frames jitInEnd ran again or made a tail
	// call of (errRegRestart, errTailCall): a test's, to see that the path
	// it is about ran. Past the fields native code reads, as fbScratch is.
	jitInMadeLevels, jitInEndRuns uint64
	// rx holds the runtime's scratch state for native RegExp glue routines
	// (jit_regexpglue.go), nil until the first RegExp leaf call. Past the
	// fields the handlers read, so no offset moves.
	rx        *jitRegExpScratch
	rxNative  uint64
	str       *jitStringScratch
	strNative uint64
	// blTypedDropped counts blTypedCodes' entries that hold no code, let
	// go of while their modules live, and blTypedWaiting those of them
	// whose compile again waits for room (blTypedRequeue). Past the
	// fields the handlers read, so no offset moves.
	blTypedDropped, blTypedWaiting int
	// notGathered counts the callees background compiles' builds would
	// have inlined that their walks did not gather (TakeJITNotGathered);
	// past the fields the handlers read too.
	notGathered int
	// exitNotes are the slots the exits and call states Go applied since
	// it last made the objects they named wrote with an object escape
	// analysis left unmade, as their descriptions name one, and how many
	// words looked like one's that none named (jit.ExitNotes, Apply,
	// abi.RecordVirtual): those Go makes the objects of
	// (jitRegMaterialize), which empties them. Past the fields the
	// handlers read, so that no offset moves.
	exitNotes jit.ExitNotes
	// cellsSlabs keeps Go-heap []upvalue backing arrays (allocated by
	// jitFillCells and jitMakeCells) reachable to Go's GC while active native
	// frames hold raw pointers to them in LevelCells on the off-heap mmap
	// ValueStack, or a pool has blocks of them, past a turn's end too. Past
	// the fields the handlers read, so that no offset moves.
	cellsSlabs []cellsSlab
	// crashes counts the compiles that crashed (jitNoteCrash), and
	// crashList describes the first jitCrashKept of them (JITCrashes).
	// Past the fields the handlers read.
	crashes   int
	crashList []JITCrash
	// blStressCount is the count of the baseline stress mode
	// (baseline.Template's StressAddr) of the runtime's code: its own, so
	// that which instruction the stress picks follows the runtime's runs
	// alone, not those of the process's other runtimes, a test's beside
	// it among them. Past the fields the handlers read.
	blStressCount int64
	// regCodes are the entries whose optimized code is placed, by its
	// address, ascending: where Go finds the code an address lies in
	// (regCodeAt), which the walk finds by the call marker instead
	// (jitRegWalk).
	regCodes []*jitRegEntry
	// chainScratch is the levels a count of them between a run's and a
	// level's walks (regLevelsIn), and the lazy frames' and
	// an unwinding's chain (jitRegMakeLazy, jitRegUnwindLevelsTo), which
	// take it while they read their chain, kept for the next. Past the
	// fields the handlers read.
	chainScratch []jitChainLevel
	// viewlessCalls counts the calls of Go native callees made that Go made
	// from the run's context, with no view (jitRegGoCallFromRun).
	viewlessCalls uint64
	// takesOwnByRecords counts the takes of a level the handlers' bridge
	// entered whose context held a native callee's words, its own found by
	// the frame records (jitBridgeOwn), no view made.
	takesOwnByRecords uint64
	// resumedTops counts the native calls whose callee, the top of its
	// run's native calls past the run's own callee, Go finished alone, its
	// caller gone on in the run's native code, which the levels below it
	// never left (jitRegTopExit). Past the fields the handlers read.
	resumedTops uint64
	// viewsMade counts the levels Go made views of (jitLevelViews), and
	// goCalls the calls of Go native code made; viewRuns is, by run, what
	// views of its levels Go has (jitViewRun).
	viewsMade, goCalls uint64
	viewRuns           []jitViewRun
	// inlineGoLeft counts the calls of Go from frames the code inlined that
	// Go did not make, for want of the state of the frames they are made
	// from (jitGoFrameCall): each left the inlined frame to an exit.
	inlineGoLeft uint64
	// recordFrameOps counts the calls of Go that make an operation on a
	// native callee's frame with no view of its level, which Go read from
	// its window, its header and its frame record (jitRegFrameCallee).
	recordFrameOps uint64
	// viewRunsUp counts the runs whose views reach past their own context
	// (viewRuns' top past the run's index, setViewTop): with none, no
	// call of Go has a view to write back (jitViewBackRun), a word's test
	// at each call.
	viewRunsUp int
	// movedRuns are the runs' contexts moved aside while runs past them
	// run, innermost last, and moveCopies by slot the copies their slots
	// hold meanwhile (jitTestConfig's moveRuns).
	movedRuns  []jitMovedRun
	moveCopies []*abi.Context
	// hostDirect counts the calls of Go jitHostCall made at once
	// (jitHostCallDirect).
	hostDirect uint64
	// pinGen is the monotonic generation stamped on goRuns and jitRegEntry
	// so jitRegPinLevel checks whether an entry is already pinned in O(1).
	pinGen uint64
	// unwindPool recycles jitUnwind structs for native loop unwinds.
	unwindPool []*jitUnwind
	// tailSeen says jitRegTailExitSeen learns from a call in tail position
	// Go made for the stack's depth, not for want of its callee's code: it
	// asks a callee's compile only until the callee has code or was
	// refused (jitRegTailAsks).
	tailSeen bool
	// goStubCharCode counts, of goStub's calls, charCodeAt's
	// (jitCharCodeGo).
	goStubCharCode uint64
	// inlineRefused counts, while s reports, the calls the compiles placed
	// did not inline, by why, and by why and the function compiled
	// (jitNoteInlineRefusals).
	inlineRefused, inlineRefusedIn map[string]uint64
	// regLeftStart is the frame whose run, begun at its function's start,
	// left its code for the rest of its invocation -- invalidated by a
	// deoptimization, say -- and regLeftDepth the frames' depth then
	// (jitRegLeaveTo): code entered for the frame at a loop's header after
	// (jitRegLoop), where its loops pay, runs judged as begun at the start,
	// as a frame valid code left goes on judged as the run that left it
	// (regGoOnOSR), not as on-stack replacement's, whose calls of Go are
	// judged as they come (jitRegRunGoProfit).
	regLeftStart *frame
	regLeftDepth int
	// tailGiven counts the calls in tail position deep in the stack Go
	// made of a built-in with the native callee's level's frame given up
	// (jitRegBuiltinPutOff). Last, so that no offset native code reads
	// moves.
	tailGiven uint64
	// goWindow counts the built-ins' calls Go made on the callee's window
	// native code wrote their operands to (abi.GoOpWindow,
	// jitRegBuiltinMade), and goTarget those of them of the built-in the
	// code compiled in (ssa.CallSite's Builtin, jitCallBuiltinGo). Last,
	// as tailGiven.
	goWindow, goTarget uint64
	// icChanges counts the changes of a cache's state noted for a
	// function spending its budget before a compile (jitICChanged), for
	// the test that each fill that changes one is noted.
	icChanges uint64
	// learnedPrunes counts the prunes of a function's learned calls whose
	// targets died (jitEntry's pruneTargets), and learnedPruneSteps the
	// entries they walked: a count that grows with a program's runs, not
	// with what it learns, is a prune made again of what has not changed.
	// Last, as tailGiven: native code reads no field after them.
	learnedPrunes, learnedPruneSteps uint64
	// lazyNative are the built-ins' frames calls of Go from native code put
	// off, the innermost's last (jitLazyNative). Last, as tailGiven.
	lazyNative []jitLazyNative
	// lazyNativeCalls counts the built-ins' calls whose frames were put
	// off, lazyNativeMade those of them made because a frame was read.
	lazyNativeCalls, lazyNativeMade uint64
	// bridges is the bridge stack: an entry for each level the bridge
	// entered and Go has not taken over, innermost last, which bridgeIn
	// pushes and levelEnd or Go's take pops (jitBridgeEntry). Go grows it
	// (jitBridgeLink); the bridge's check leaves a call to Go where it is
	// full. Last, as tailGiven: no field native code reads moves.
	bridges []jitBridgeEntry
	// inBlocks holds the contexts' In words for the collector, a chunk
	// for each of ssaCtxs' chunks, and rtIn the runtime context's: a
	// context's In is an address (abi.Context). Last, as tailGiven.
	inBlocks [][]abi.InWords
	rtIn     abi.InWords
	// insideRelied counts the layouts code relied on every object of
	// having its values in it, insideBroken those of them an object of
	// which then had not, and insideDirect and insideLoaded the cases of
	// the installed code's operations that so load no pointer to the
	// values, and that do (JITInsideCounts).
	insideRelied, insideBroken, insideDirect, insideLoaded uint64
	// inLeft are the calls whose callees the handlers run of code a broken
	// dependency has made invalid since (jitInLeave).
	inLeft []jitInLeft
	// lazyRecv is the receiver of the call whose answer, no object, is
	// pending from its lazy exit (jitLazyLeft): a construction's answer in
	// its place (jitPendingAnswer).
	lazyRecv Value
	// pollEpoch and pollHeapEpoch are the Go and engine-heap collector cycles
	// a native poll last swept the stale slots for, and pollSweeps how many
	// did (jitPollSweep).
	pollEpoch     uint32
	pollHeapEpoch uint64
	pollSweeps    uint64
	// bridgeGivenArgs counts the levels among bridgeTakes whose frame a
	// call in tail position had given to code that keeps its arguments
	// (jitBridgeGivenArgs).
	bridgeGivenArgs uint64
	// bridgeUntaken counts the calls of Go made where there were levels
	// the handlers' bridge entered, of operations that read their
	// operands alone, which take none (jitGoTakes). Last, as tailGiven.
	bridgeUntaken uint64
	// buildersFull is the length of builders at which jitAppend next looks
	// for the frozen ones to let go of, or 0 for its least.
	buildersFull int
	// parkedHeld is a test's, called where what parked code held has been
	// read and not yet written back (jitParked's put). Past the fields the
	// handlers read.
	parkedHeld func()
	// regDue are the retired entries (regRetired) jitRegCloseRetired looks
	// at next, and regUsed those a walk found used, with the runs under way
	// then, fewest first; regDueSpare is the room regDue's last look
	// leaves, and regRetiredLooks counts the entries looked at. Past the
	// fields the handlers read.
	regDue, regDueSpare []*jitRegEntry
	regUsed             []retiredUse
	regRetiredLooks     uint64
	// regRetiredBytes is what the retired entries hold, which the budget
	// counts (held), and regRetiredMost the most they have held.
	regRetiredBytes, regRetiredMost int
	// levelGivenRuns and levelTailCalls are the frames of levels Go unwound
	// (jitLevelEnd) that Go ran again, given to another function, and those
	// that ended in a tail call Go made; nestGiven the frames given while a
	// loop at a header ran them (nativeCtx's nested). Last, as tailGiven.
	levelGivenRuns, levelTailCalls, nestGiven uint64
	// noEntryRefusals counts the compiles refused for a native call whose
	// callee may have no call entry (jitNoEntryRefused), 0 in every run.
	// Last, so that no field native code reads moves.
	noEntryRefusals uint64

	// inStaged is what Go made of a comparison or an operator at the end of
	// its call of an operand's method, for the time the call's frames end
	// (jitInStagedMade, jitInStagedDone).
	inStaged jitInStaged
	// inStagedRoom keeps the fields after it where they are, inStaged's run
	// a word shorter than it was; named, since a blank field would give the
	// type an equality function of its own.
	inStagedRoom uintptr

	// codePaused says that the last exit was at a call of a function the
	// code knows by its code whose template had none yet (jitCodeWanting),
	// set as Go goes on after the call and taken by what counts the exit
	// (jitTakePaused): a pause, as a poll is, the stretch and the native
	// call it ended going on with the next. Last, as noEntryRefusals.
	codePaused bool
	// unframed counts the comparisons and operators their routine left to
	// Go for which Go found no frame of the calling level's: [1] those
	// with an operand's method's answer in hand, [0] the rest
	// (jitCompareLeft).
	unframed [2]uint64
	// majorTraceGen increments on each major engine-heap collection so
	// sweepJITWeak can evict regCache/regParked/regLearned entries whose
	// owning templates and active frames are no longer reachable.
	majorTraceGen uint64
	// tracingKept is set while a major collection visits the templates the
	// learning keeps (traceJITKeptTemplates).
	tracingKept bool

	// waits are the levels of native code waiting at a call whose callee
	// Go finishes (jit_waits.go).
	waits []jitWait
	// cellsSlabsKept is how many of cellsSlabs stayed when they were last
	// gone through (jitLetCellsSlabsGo).
	cellsSlabsKept int
	// young lists what a minor collection looks at of the code and of what
	// it learned.
	young jitYoung
	// look is what a look ahead has still to be at (jitLookPart).
	look jitLook

	// noContextFor and resumedAt are tests', set on a runtime's state
	// (jitState); last, as noEntryRefusals. noContextFor is asked where Go
	// makes the contexts up to one a native level needs (jitContextsFor) --
	// where it has them too, in the build with the checks -- and has it
	// panic, as for one no level's, where it answers true. resumedAt is told
	// the code of each level Go goes on with natively, at the level's depth,
	// in that build alone (jitResumeDepth).
	noContextFor func(r *Runtime, k int) bool
	resumedAt    func(r *Runtime, e *jitRegEntry)
	// blHeld is what a look at all the baseline code reads of the stack
	// (blOnStack). At the end, as noEntryRefusals.
	blHeld blHeldLook
	// regCalls is what a look at the register code knows of the native
	// calls under way (regCalled).
	regCalls regCallsLook
	// elemsUnlearned counts RegNativeStats' ElementsUnlearned
	// (jitRegOddKeySeen); at the end, as noEntryRefusals.
	elemsUnlearned uint64
	// spentArg is what a context's GoArgs hold where they name nothing: 0,
	// or jitSpentArg where the heap poisons what dies. At the end, as
	// noEntryRefusals.
	spentArg uint64
	// leafArgs is where a leaf's arguments lie side by side while it runs
	// (jitLeafArgs). They are words and no Values, since they stay there when
	// it is over, and what they name may die then.
	leafArgs [abi.MaxGoArgs]uint64
	// stackRegions is walkActiveStack's, empty between two walks.
	stackRegions []jitStackRegion
	// madeWindows is jitMadeWindows' room. showing is not 0 while Go writes
	// the slots of inlined frames and makes the frames (jitRegCallFrames):
	// what it has written is in no frame yet. No collection comes while the
	// frames put off are made (jitMakeLazyFrames), some of them below others
	// that are: it would read those that are not.
	madeWindows []int
	showing     int
	// calleeWords are the words, in the headers of the levels there are, that
	// name the function each level's native call found (abi.LevelCallCallee),
	// from a collection's marking to its sweep, which has those of the dead name
	// none (traceJITActiveLevels, sweepJITWeak). It is empty at any other time.
	calleeWords []*uint64
	// deadPoisons counts the frames jitPoisonDead wrote its poisons to, and
	// deadLowered are the programs it took an inlined callee's liveness
	// from: the package's tests' and the verifier's build's.
	deadPoisons uint64
	deadLowered map[*bytecode.RegCode]*ir.Program
	// roomPools are the pools of blank objects of the constructions known by
	// their function's code, nil until there is one: past the fields the
	// handlers read.
	roomPools *jitRoomPools
	// freshNews are constructions given up at a class that looked made for
	// one object (jitRegFreshNew).
	freshNews []jitFreshNew
	// snapMissed counts, while a report is asked for, the compiles
	// regSnapMisses does, by the question and the function compiled
	// (jitCountSnapMiss).
	snapMissed map[string]uint64
	// namesHeld counts, by its place among the runtime's own atoms, how many
	// compiled codes, and compiles under way, hold a name (holdNames). Past the
	// fields the handlers read, so that no offset moves.
	namesHeld []uint32
	// hintLeft are the slots of the hint table (hints) whose link was let go
	// of, which templates may name still (regForgetHints), and hintWalked
	// counts the templates looked at to have them name none.
	hintLeft   []uint32
	hintWalked int
	// callNames are the words in the contexts that name calls' descriptions,
	// by what they name, while code is being closed (jitForgetCalls): room
	// kept from one time to the next, empty between. Past the fields the
	// handlers read.
	callNames []jitCallName
	// layoutsHeld is set while native code waits for a call of Go past which
	// it goes by the layouts it checked before (ssa.LayoutsOwn): a store
	// after it compares none, and so would not tell of a method it writes.
	// Nothing is protected meanwhile (armMethods). A poll sets it, within
	// which no script runs and so none is made again; a keyed read sets it
	// where it fills a cache alone (sharedProp), which a compile at a poll
	// may come to as well, and puts back what it found. The in operator
	// needs none: what it remembers holds a chain's cell (chainCell), which
	// gives a prototype a layout of its own and protects none.
	layoutsHeld bool
}

func (r *Runtime) initJIT(enabled bool, memoryLimit int64, noBaseline bool) {
	r.jitMemoryLimit = memoryLimit
	// Debugger interrupt callbacks may evaluate code and mutate frames or arrays.
	// Native budget exits retain borrowed views, so debugger runtimes stay in Go.
	// Compiled code leaves the bits of numbers in the value stack, which a
	// collection tells from references by what the scan of the goroutine's
	// stack knows (heap.Visitor's VisitLoose), and Go's code between native
	// calls keeps references in variables: without the scan there is no JIT.
	r.jitEnabled = enabled && r.debug == nil && r.heap != nil && r.heap.ScansStack()
	r.jitCallThreshold, r.jitICThreshold = jitInvocationsForCompile, jitInvocationsAfterICUpdate
	r.jitStress = jitStressDefault
	if t := r.test; t != nil {
		r.jitTest = t.jit
	}
	if r.jitEnabled {
		r.jitBreakStart()
	}
	r.jitTest.jitStubWorks()
	r.jitBaseline = r.jitEnabled && !noBaseline && !r.jitTest.noBaseline
	r.jitFeed = r.jitEnabled && !JITBaselineOnly && !r.jitTest.baselineOnly
	if r.jitEnabled {
		if r.heapStack != nil {
			r.heapStack.TraceActive = r.traceActiveStack
		}
		// The process's spare memory for compiles made in the background,
		// ahead of the first compile (zone.Prefill): a compile writes no
		// page the first time. The code's spare chunks are the JIT
		// state's arena's, made with it (jit.Arena's Prefill).
		zone.Prefill()
	}
	if r.jitStress.threshold {
		r.jitCallThreshold, r.jitICThreshold = 1, 1
	}
}

// jitHeldBytes is what the JIT holds for the runtime (jitState.held).
func (r *Runtime) jitHeldBytes() int64 {
	if r.jit == nil {
		return 0
	}
	return int64(r.jit.held())
}

// jitMapSlot is what the JIT counts for an entry of a map it keeps by a
// function's weak key, besides the entry's value: the key, the value's
// word, a share of the map's table, and the weak pointer's record on the
// function.
const jitMapSlot = 64

// What the JIT counts for each thing it keeps, apart from the slices it
// holds: a link, a lowering, an object pool, a context.
var (
	jitEntryFixed    = int(unsafe.Sizeof(jitEntry{})) + int(unsafe.Sizeof(jitLearned{})) + int(unsafe.Sizeof(jitHintSlot{})) + 2*jitMapSlot
	jitLinkFixed     = int(unsafe.Sizeof(jitLink{})) + jitMapSlot
	jitLoweringFixed = int(unsafe.Sizeof(jitLowering{})) + jitMapSlot
	jitPoolFixed     = int(unsafe.Sizeof(abi.ObjectPool{})) + int(unsafe.Sizeof(jitPoolSource{}))
	jitContextBytes  = int(unsafe.Sizeof(abi.Context{})) + int(unsafe.Sizeof(abi.InWords{}))
	// jitContextShare is what a context holds, with its places in what is
	// kept by context (sharedBytes).
	jitContextShare = jitContextBytes + int(unsafe.Sizeof((*abi.Context)(nil))) + int(unsafe.Sizeof(jitGoRun{})) + int(unsafe.Sizeof([]upvalue(nil)))
)

// jitCapBytes is the memory s's backing array holds.
func jitCapBytes[T any](s []T) int {
	var t T
	return cap(s) * int(unsafe.Sizeof(t))
}

// learnedBytes is what e holds of what it has learned, which outlives its
// compiles: the sites that failed, its calls, literals and reads met with
// more shapes, and the object pools of its literals and constructions,
// with the objects made for them.
func (e *jitEntry) learnedBytes() int {
	n := jitCapBytes(e.failed) + jitCapBytes(e.failedEntries) + jitCapBytes(e.siteDeopts) + jitCapBytes(e.resumed) + jitCapBytes(e.bigints) + jitCapBytes(e.bigwide) + jitCapBytes(e.literals) + jitCapBytes(e.poly) + jitCapBytes(e.typedReads) +
		jitCapBytes(e.stringReads) + jitCapBytes(e.keyedReads) + jitCapBytes(e.keyedWrites) + jitCapBytes(e.keyedGetters) + jitCapBytes(e.strSites) + jitCapBytes(e.bigSites) + jitCapBytes(e.numSites) + jitCapBytes(e.boolSites) + jitCapBytes(e.nativeCalls) + jitCapBytes(e.genericCalls) + jitCapBytes(e.leafMissed) + jitCapBytes(e.unfedCalls) + jitCapBytes(e.viaLeaves) + jitCapBytes(e.inlines) + jitCapBytes(e.notInline) +
		jitCapBytes(e.regCallers) + jitCapBytes(e.callSites) + jitCapBytes(e.settling)
	for i := range e.poly {
		p := &e.poly[i]
		n += jitCapBytes(p.cases) + jitCapBytes(p.reads) + jitCapBytes(p.adds) + jitCapBytes(p.missed)
	}
	for i := range e.literals {
		n += jitPoolBytes(e.literals[i].pool)
	}
	n += jitPoolBytes(e.cellsPool)
	for i := range e.madePools {
		n += jitPoolBytes(e.madePools[i].pool)
	}
	for i := range e.creates {
		n += jitPoolBytes(e.creates[i].pool)
	}
	for _, calls := range [2][]jitInline{e.inlines, e.nativeCalls} {
		for i := range calls {
			n += jitPoolBytes(calls[i].pool)
		}
	}
	return n
}

// jitPoolBytes is what pool holds: itself, and as many objects as it is
// filled with (Size), each as big as the last it holds.
func jitPoolBytes(pool *abi.ObjectPool) int {
	if pool == nil {
		return 0
	}
	n := jitPoolFixed
	if pool.Cells != 0 {
		// A function's cells (jitFillCells): the 4-byte refs, then the 16-byte cells.
		return n + int(pool.Size)*int(pool.Cells)*(4+16)
	}
	if src := (*jitPoolSource)(pool.Source); src != nil && src.byCode {
		return 0 // the runtime's (sharedBytes)
	}
	if src := (*jitPoolSource)(pool.Source); src != nil && src.tmpl != 0 && src.tmpl.templateID() != 0 {
		// A closure's functions (jitFillClosures): function object + upvalue refs.
		return n + int(pool.Size)*(int(objectSize)+32)
	}
	if src := (*jitPoolSource)(pool.Source); src != nil && src.unmade {
		return n
	}
	if c := pool.Count; c > 0 && c <= abi.PoolCapacity {
		n += int(pool.Size) * int(objectSize)
	}
	return n
}

// held is what the JIT holds for the runtime: its register code and its
// functions' state (regHeld), the code the cache let go of while it was in
// use (regRetired), the programs it has lowered (jitRegLower), and what it
// holds besides (sharedBytes). The baseline tier's code is
// not of it: it is bounded apart (blBudget), and never takes the
// optimizing tier's room.
func (s *jitState) held() int {
	return s.lowerBytes + s.sharedBytes() + s.regHeld + s.regRetiredBytes
}

// ctxCounted is how many of the contexts the budget counts: the first
// chunk, which a runtime running native code holds whatever its depth --
// the rest are the native levels' stack, bounded by the VM's depth limit
// and given back once unused (jitContexts, jitShrinkContexts).
func (s *jitState) ctxCounted() int { return min(len(s.ssaCtxs), jitContexts) }

// sharedBytes is what the JIT holds for the runtime apart from its entries
// and lowerings: its state; the first chunk of the contexts native code
// runs in, with their places in what is kept by context (ctxCounted) --
// not the native levels' stack past it, which the VM's depth limit
// bounds, as V8's stack is not of its code space; and its hint table and
// links. Not the workspace a compile is made in,
// which is the process's, the runtime's only while it compiles
// (jit.Workspace), a compile's working memory as V8's compile zones are
// not its code space: they hold what the recent compiles needed
// (ssa.Workspace's Rewind), and counted against the budget they had code
// dropped for them and were let go themselves to make room, for the next
// compile to make again -- Octane's Typescript, its median compile a
// megabyte and its biggest forty, allocated twice as much as with them
// kept, Box2D three times, and dropped dozens of functions' code.
func (s *jitState) sharedBytes() int {
	n := int(unsafe.Sizeof(*s)) + s.ctxCounted()*jitContextShare + jitCapBytes(s.hints) +
		jitCapBytes(s.hintFree) + jitCapBytes(s.hintLeft) + jitCapBytes(s.victims) +
		jitCapBytes(s.goPinned) + jitCapBytes(s.arrayRooms)
	if p := s.roomPools; p != nil {
		n += int(unsafe.Sizeof(*p)) + len(p.marks)*jitPoolFixed
		for _, pool := range p.pools {
			n += jitPoolBytes(pool)
		}
	}
	if s.regexpHost != nil {
		if s.seesCollections() {
			n += s.regexpHost.Held()
		} else {
			n += s.regexpHost.Placed()
		}
	}
	return n
}

// seesCollections reports whether what the JIT holds, which decides what
// its cache lets go of (makeRoom), counts the code of the patterns the
// collector has taken out as it takes them (regexp.NativeHost's Held).
// Not while the cache's clocks are held (JITHoldClocks, a test's held
// clocks), for a run that is to make the same compiles as another: the
// collector runs there when memory reaches a limit, at a point of the
// program no two runs share, and a pattern's code is counted out by its
// cleanup on another goroutine. Its code is counted as placed (Placed),
// as in a run the collector never ran in.
func (s *jitState) seesCollections() bool {
	t := &s.rt.jitTest
	switch {
	case t.epochNow != nil || t.flushNow != nil:
		return true
	case t.clocks != nil:
		return !t.clocksHeld
	}
	return !jitClocksHeld.Load()
}

// jitVictim is what the cache may reclaim to make room (makeRoom): a
// lowering or an entry, by its class.
type jitVictim struct {
	_   [0]func() // not comparable: no equality function (docs/optimizing.md)
	key jitKey
	// bl is an ordinary baseline code victim's register code, and tu a
	// typed one's entry (blTypedVictims).
	bl weak.Pointer[regCode]
	tu *blTypedUse
	// e is the register state of a state's victim (regReclaim).
	e  *jitEntry
	re *jitRegEntry
	l  *jitLowering
	// serial numbers the victim among those of its class and epoch: a
	// state's or a lowering's (jitState's serial), or a compile's
	// (jitState's regSerial) where compiled says so -- two counts, whose
	// numbers meet (regVictimSerial).
	reg, compiled bool
	class         uint8
	used, serial  uint64
	bytes         int
}

// jitVictimCompare orders what makeRoom reclaims (jitVictim): by class,
// the least recently used first, then the least recently made, a state's
// or a lowering's serial before a compile's that has the same number. It
// is a total order -- no two victims of a listing compare equal -- so that
// what the cache lets go of never rests on the order its maps gave: two
// refusals, one numbered by its state and one by its compile, had tied.
func jitVictimCompare(a, b *jitVictim) int {
	if a.class != b.class {
		return int(a.class) - int(b.class)
	}
	// Small enough to inline into the sort's and the heap's comparisons:
	// the serial and whether it is a compile's as one number, which no
	// count reaches the top bit of.
	x, y := a.used, b.used
	if x == y {
		x, y = a.serial<<1, b.serial<<1
		if a.compiled {
			x++
		}
		if b.compiled {
			y++
		}
	}
	if x < y {
		return -1
	}
	if x > y {
		return 1
	}
	return 0
}

// The classes of what the cache reclaims, in the order it does: a
// function's programs, lowered again at a compile's cost of a few percent;
// a refusal remembered, which spares a compile only; then code, which
// costs a whole compile to make again.
const (
	jitVictimLowering = iota
	jitVictimRefusal
	jitVictimBaseline
	jitVictimCode
)

// makeRoom reclaims what the JIT holds, until it holds need bytes less
// than its budget, and reports whether it does: as V8 bounds its code, and
// all that describes it, by memory, reclaiming code by its age, not by how
// many functions have it. It reclaims, in their order (jitVictim's
// classes), the least recently used first: programs lowered for functions
// the cache has no entry for; refusals remembered; and code not used in this
// epoch or the one before (jitCodeAge), as V8 flushes only code old
// enough. A function's code is never dropped for another's while it is
// young: a program with more hot functions than the budget holds had
// compiled each at every pass, each dropping the next one run. Nor an
// entry whose code
// runs (inUse), or that is being compiled (busy). If even all it may
// reclaim would not make the room, it reclaims nothing, and the newcomer
// runs in the interpreter until some code is old.
func (s *jitState) makeRoom(need int) bool {
	held := s.held()
	if held+need <= s.budget {
		return true
	}
	now := s.epoch()
	if s.floorAt == now+1 && s.floor+need > s.budget {
		// No more could be reclaimed at a look in this epoch, and nothing
		// held then has gone since.
		s.refusedRoom++
		return false
	}
	defer s.regLookEnd(s.regLookBegin())
	s.age(now)
	if held = s.held(); held+need <= s.budget {
		return true
	}
	if len(s.regParked) != 0 {
		// Code parked as the runtime returned to its host, which nothing
		// has used since, goes first (jitRegPark).
		for key, e := range s.regParked {
			s.regUnparkFailed(key, e)
		}
		if held = s.held(); held+need <= s.budget {
			return true
		}
	}
	// The order listed at this epoch's first look, taken from where the
	// last look left it: listing and sorting all the cache holds at each
	// look made a run of compiles that each found the budget full
	// quadratic -- a loop evaluating sixty thousand scripts, each a
	// refusal the cache remembers, took minutes. What was listed but has
	// gone, or is no longer reclaimable, is passed over; listed anew once
	// the rest, as listed, could not make the room.
	if s.victimsAt != now+1 || held-s.victimLeft+need > s.budget {
		if !s.listVictims(now, need) {
			s.refusedRoom++
			return false
		}
	}
	// Code a run has pinned is closed once all that goes is known: its
	// room is made by then.
	retired := s.regRetiredBytes
	for s.victimHeap > 0 && s.held()-(s.regRetiredBytes-retired)+need > s.budget {
		x := s.victimTake()
		s.victimLeft -= x.bytes
		s.reclaim(&x, now)
	}
	if s.regRetiredBytes != retired {
		s.regUnpinLeft()
	}
	if s.victimHeap == 0 {
		// Let go, not kept empty: it is listed anew at the next look, and
		// what it held counted against the budget meanwhile.
		s.victims, s.victimsAt, s.victimLeft = nil, 0, 0
	}
	return s.held()+need <= s.budget
}

// listVictims lists, in makeRoom's order, what the cache may reclaim at
// epoch now, for makeRoom's looks in the epoch to take from, and reports
// whether reclaiming it all would make room for need; if not, it lists
// nothing, and the floor is noted.
func (s *jitState) listVictims(now uint64, need int) bool {
	s.scans++
	clear(s.victims)
	v, reclaimable := s.victims[:0], 0
	for key, l := range s.lowered {
		v = append(v, jitVictim{key: jitKey{Pointer: key}, l: l, class: jitVictimLowering, used: l.used, serial: l.made, bytes: l.bytes})
	}
	v = s.regVictims(v, now)
	for i := range v {
		reclaimable += v[i].bytes
	}
	// The floor is what would stay held were it all reclaimed: not the
	// list kept from the epoch's last look either, which goes, as this one
	// would once its last is taken (makeRoom). Counted, it made the floor
	// its size too high: a compile at a budget within that of the room was
	// refused with room for it.
	if floor := s.held() - jitCapBytes(s.victims) - reclaimable; floor+need > s.budget {
		s.floor, s.floorAt = floor, now+1
		s.victims, s.victimsAt, s.victimHeap, s.victimLeft = nil, 0, 0, 0
		return false
	}
	// A heap, not a sorted list: a look takes only what makes its room,
	// and the default budget's listings, of some 11,000 victims each, were
	// mostly their sort. Taken from the top, it gives them in the sorted
	// order, the order being total.
	jitVictimsHeap(v)
	if jitVictimsCheck != nil {
		jitVictimsCheck(v)
	}
	s.victims, s.victimsAt, s.victimHeap, s.victimLeft = v, now+1, len(v), reclaimable
	return true
}

// jitVictimsCheck, set in the verifier's build, panics unless v, a heap
// listVictims made, gives its victims in the order of jitVictimCompare, no
// two of them equal.
var jitVictimsCheck func(v []jitVictim)

// jitVictimsHeap orders v as a heap whose top is the first victim in
// makeRoom's order (jitVictimCompare).
func jitVictimsHeap(v []jitVictim) {
	for i := len(v)/2 - 1; i >= 0; i-- {
		jitVictimsDown(v, i)
	}
}

// jitVictimsDown moves v[i] down the heap v to where it belongs.
func jitVictimsDown(v []jitVictim, i int) {
	for {
		c := 2*i + 1
		if c >= len(v) {
			return
		}
		if c+1 < len(v) && jitVictimCompare(&v[c+1], &v[c]) < 0 {
			c++
		}
		if jitVictimCompare(&v[c], &v[i]) >= 0 {
			return
		}
		v[i], v[c] = v[c], v[i]
		i = c
	}
}

// victimTake takes the first victim in makeRoom's order from the heap of
// victims (victimHeap), and clears its place, which holds nothing then.
func (s *jitState) victimTake() jitVictim {
	n := s.victimHeap - 1
	v := s.victims
	x := v[0]
	v[0], v[n] = v[n], jitVictim{}
	s.victimHeap = n
	jitVictimsDown(v[:n], 0)
	return x
}

// reclaim drops x, a victim makeRoom listed, if it is still one at epoch
// now -- still held, not running, not being compiled, and code still old.
func (s *jitState) reclaim(x *jitVictim, now uint64) {
	switch x.class {
	case jitVictimLowering:
		if x.reg {
			s.regTrimLowering(x.key, x.l)
			return
		}
		if l := s.lowered[x.key.Pointer]; l == x.l {
			s.dropLowering(x.key.Pointer, x.l)
		}
	case jitVictimBaseline:
		if x.tu != nil {
			s.blReclaimTyped(x.tu)
		} else if u := s.blCodes[x.bl]; u != nil && u.b != nil && !s.blOnStack(u.b) {
			s.jitBLDrop(x.bl, u)
		}
		x.bl, x.tu = weak.Pointer[regCode]{}, nil
	default:
		s.regReclaim(x, now)
	}
}

// jitFlushAge is how many of the flush's ticks (flushNow) apart the
// cache looks for code to flush (flush): code unused between two looks
// is, a second of the program's apart. V8's code ages so before it is
// flushed. A test of the cache's room sets its runtime's past any tick it
// reaches (jitTestConfig's flushAge).
const jitFlushAge = 20

// flushAge is the runtime's jitFlushAge.
func (s *jitState) flushAge() uint64 {
	if a := s.rt.jitTest.flushAge; a != 0 {
		return a
	}
	return jitFlushAge
}

// flushNow is the flush's clock: jitEpochTime's ticks of the program's
// time (running) alone. The cache's epochs count the collector's cycles
// too, which a program that collects all the while -- a test's collector,
// run in a loop -- has go by within a call: code a function runs once a
// call was flushed within it.
func (s *jitState) flushNow() uint64 {
	t := &s.rt.jitTest
	if f := t.flushNow; f != nil {
		return f()
	}
	if c := t.clocks; c != nil {
		if tick, ok := c(s); ok {
			return tick
		}
	}
	if jitClocksHeld.Load() {
		return 0
	}
	return uint64(s.running() / jitEpochTime)
}

// flush drops, once every jitFlushAge ticks, the entries unused since its
// last look, whatever room the budget has, as V8 flushes code that has
// gone unused for long: what an entry learned and compiled holds the
// objects it was compiled for -- the callees its calls were seen to call,
// the closures it inlined, the holders its checks compare -- and its
// function's bytecode, which keys it, outlives them all, kept by the
// function that made the closures. Octane's zlib, once run, had kept its
// 128 MB heap so, through the closures its own code had called. An
// entry whose code runs, or young (jitCodeAge), stays (regFlush). What
// its code learned of its sites is kept (regLearned), and the function is
// compiled again once it is hot again. It looks at a back-edge check
// (backEdgeBudget), before a compile (age) and as the runtime returns to
// its host (jitReturned).
func (s *jitState) flush() {
	if jitBridgeWordsCheck != nil {
		defer jitBridgeWordsCheck(s, true)
	}
	if g := jitGCEpoch.Load(); g != s.flushGC {
		// A collection ended since the last look: the megamorphic cache
		// (abi.MegaCache) is emptied, as V8 clears its stub caches after
		// every full collection (heap.cc's ClearStubCaches). An entry
		// holds its shape, which holds its prototype, and so the
		// prototype's methods and every binding they capture: kept until
		// another shape took its place, a finished program's shapes had
		// kept its whole heap alive -- AWFY DeltaBlue's, 17 MB, through
		// Havlak, every collection of which marked it again. One the last
		// turn let go of is not taken back (turnCachesTake).
		s.flushGC = g
		s.megaClear()
		// And the code and state of the functions it collected are let go
		// of (regDropGone): no call reaches such code again, and kept
		// until a look of the cache's (age), which only a compile wanting
		// room or the next epoch's makes, it held what it learned -- at
		// Octane's end, an entry of zlib's evaluated code held its asm.js
		// functions, and through them their 128 MB heap. Not while the
		// cache's clocks are held (seesCollections): the room it makes is
		// the collector's timing's, which a run that is to make the same
		// compiles as another may not see.
		//
		// It reads a weak pointer for each, which may wait while the next
		// cycle marks (package weakref): it is put off then, until that has
		// ended at the latest.
		due := s.seesCollections()
		s.goneDue = due && !s.goneDue && s.rt.heap.GoMarks()
		if due && !s.goneDue {
			s.regDropGone()
		}
	} else if s.goneDue && !s.rt.heap.GoMarks() {
		s.goneDue = false
		s.regDropGone()
	}
	tick := s.flushNow()
	if tick != s.jobsTick {
		// An epoch's tick: compiles in the background whose functions went
		// unused since the last dropped, unbegun.
		s.jobsTick = tick
		if s.inFlight() {
			s.rt.jitRegDropStale()
		}
	}
	if tick < s.flushedAt+s.flushAge() {
		return
	}
	defer s.regLookEnd(s.regLookBegin())
	s.flushedAt = tick
	// The process's workspaces no compile has given back since the last
	// such look go, a flush age idle as the code the flush lets go of, and
	// the memory of the baseline compilers and batch buffers no compile
	// used since, and the spare chunks no compile or placing took since;
	// and the arena's pages that releases left with no code are given back
	// to the system.
	jit.DropIdleWorkspaces()
	blDropIdle()
	s.arena.DropIdleSpares()
	s.arena.DiscardFreed()
	zone.DropIdleSpares()
	s.workLooks++
	s.jitShrinkContexts()
	s.regFlush(tick, s.epoch())
	s.blFlush(tick)
	jitFlushRealms[struct{}](s)
	if s.roomPools != nil {
		s.roomPoolsIdle()
	}
	s.keepWithin()
}

// settle has the JIT hold no more than its budget once a compile has
// ended. Room for a compile is never made of young code (jitCodeAge), so
// that two functions do not take each other's room in turn; but what grew
// since the room was made -- a function's state measured again as its code
// is let go of (regLetGo), the programs a compile lowered for its callees
// -- had the JIT hold past its budget with young code alone left to
// reclaim, and nothing that would take it: 479,888 bytes of a 458,752-byte
// budget, its floor noted above the budget. Past it, settle's look takes
// young code too, the least recently used first, and none that runs.
func (s *jitState) settle() {
	s.inSettle = true
	defer func() { s.inSettle = false }()
	if s.held() <= s.budget || s.makeRoom(0) {
		return
	}
	s.settling = true
	s.floorAt, s.victims, s.victimsAt, s.victimHeap, s.victimLeft = 0, nil, 0, 0, 0
	s.makeRoom(0)
	// Its list and its floor, which counted young code as reclaimable,
	// are not the next look's.
	s.settling = false
	s.floorAt, s.victims, s.victimsAt, s.victimHeap, s.victimLeft = 0, nil, 0, 0, 0
}

// keepWithin has the JIT hold no more than its budget once a look of the
// cache's (age, flush) has counted what it holds anew, where no compile's
// end settles it after: every function's state measured again (regAge),
// grown by what its code learned at its exits since, and the states kept
// with no room for them (regLearnedOf), counted from the look on. The
// look's own makeRoom takes what is old; past it, young code goes too
// (settle), as at a compile's end. Looked at outside a compile -- at a
// function's first sample, a link's hint, the contexts' growth, a regular
// expression's compile, a back edge's flush -- the JIT had held past its
// budget until the next compile ended: with all it held young, the look
// found that reclaiming all it might would not make the room, so reclaimed
// none of it -- not even the states it had just counted, which it might
// have -- and noted its floor, and the compiles after it were deferred,
// none to end with a settle. A state grown a few kilobytes past all the
// look could take besides code so left the JIT 125 KB past a budget of
// 257 KB (TestJITHeldWithinBudgetAfterALook), and a program of 300 hot
// functions at a budget of 1 MB ended holding 1,233,688 bytes on arm64
// under load (TestJITMemoryLimitOption). Within a compile or a background
// compile's install (settleAfter), the end settles, as before; within
// settle, it is settling.
func (s *jitState) keepWithin() {
	if s.settleAfter != 0 || s.inSettle {
		return
	}
	if s.budget = s.rt.jitBudget(); s.held() > s.budget {
		s.settle()
	}
}

// settleKeeping is settle, keeping keep, register code a compile just made,
// which its caller is about to enter, and the code it goes with (regRunning's
// busy).
func (s *jitState) settleKeeping(keep ...*jitRegEntry) {
	for _, e := range keep {
		if e != nil {
			e.busy++
		}
	}
	s.settle()
	for _, e := range keep {
		if e != nil {
			e.busy--
		}
	}
}

// learn has perInstr follow what an entry of a function of instructions
// instructions came to hold, bytes: rounded up, so that a compile asks for
// no less room than an entry like it took -- an eighth of the way to it, at
// least a byte where it is more: truncated, a step of less than one had
// left perInstr short of what entries took, by up to 7 bytes an instruction,
// and a budget filled by such compiles took the last one and threw it away.
func (s *jitState) learn(instructions, bytes int) {
	n := max(instructions, 1)
	x := (bytes + n - 1) / n
	if s.perInstr == 0 {
		s.perInstr = x
		return
	}
	d := x - s.perInstr
	if d > 0 {
		d = (d + 7) / 8
	} else {
		d /= 8
	}
	s.perInstr += d
}

// age has the cache find, once an epoch, which of its entries were used
// since it last looked, by their uses, and measure each again, as what an
// entry learns grows its slices and pools; and drop the entries, lowerings
// and links of the functions collected since, whose weak keys are empty,
// and the links neither an entry nor code has (regAge); and flush code
// gone unused (flush).
func (s *jitState) age(now uint64) {
	if s.agedAt == now+1 {
		return
	}
	s.agedAt = now + 1
	s.flush()
	s.regAge(now)
	s.keepWithin()
}

// dropLowering forgets fn's lowering, l.
func (s *jitState) dropLowering(key weak.Pointer[bytecode.Function], l *jitLowering) {
	delete(s.lowered, key)
	s.lowerBytes -= l.bytes
	s.floorAt = 0
}

// jitCodeAge is how many epochs code goes unused before the cache may
// drop it for another function's (makeRoom), and jitEpochTime how long an
// epoch lasts at most.
const (
	jitCodeAge   = 2
	jitEpochTime = 50 * time.Millisecond
)

// epoch is the cache's clock: the collector's cycles (jitGCEpoch), as V8
// ages code by them, and, for a program that allocates little -- a
// numeric kernel, one phase of a program's after another -- each
// jitEpochTime of the program's time (running) besides.
func (s *jitState) epoch() uint64 {
	t := &s.rt.jitTest
	if f := t.epochNow; f != nil {
		return f()
	}
	if c := t.clocks; c != nil {
		if tick, ok := c(s); ok {
			return tick
		}
	}
	if jitClocksHeld.Load() {
		return 0
	}
	g, k := jitGCEpoch.Load(), jitRepeatCycles.Load()
	return g - min(k, g) + uint64(s.running()/jitEpochTime)
}

// jitClocksHeld, which a host sets for its runs (JITHoldClocks), stops
// every runtime's cache's clocks (epoch, flushNow); a test sets its own
// runtime's (jitTestConfig's epochNow, flushNow and clocks).
var jitClocksHeld atomic.Bool

// running is the program's time, which the cache's clocks run on: the
// time since the runtime's JIT state was made, less what its compiles
// took (compileBegin), which is the JIT's, not the program's. Code aged
// by the compiles' time had the more of it dropped, and compiled again,
// the more the JIT compiled: Octane's Typescript, its compiles a fifth of
// its time, looked for code to flush a time more each run of three, and
// compiled 70 to 190 functions again; a compile made longer, by a tenth,
// compiled more again. V8 ages code by the collector's cycles and by what
// the program runs, not by its compiler's work.
//
// Every poll of native code asks for it (backEdgeBudget), so it goes by
// Go's clock (spanclock.Coarse), which is a few loads everywhere:
// spanclock.Now is a call of the system on Windows. That Go's clock may
// stand still for 16 ms there makes a tick of jitEpochTime that much late.
// What the compiles took goes by the same clock, or the time could step
// back after one.
func (s *jitState) running() time.Duration {
	now := spanclock.Coarse()
	if !s.clocked {
		s.clocked, s.clockFrom = true, now
	}
	d := now - s.clockFrom - s.compileTime
	if s.compiling != 0 {
		d -= now - s.compileFrom
	}
	return d
}

// compileBegin begins a compile, whose time the cache's clocks leave out
// (running) until compileEnd ends it; a compile made within one -- a
// callee's -- is part of it.
func (s *jitState) compileBegin() {
	if s.compiling == 0 {
		s.compileFrom = spanclock.Coarse()
	}
	s.compiling++
}

// compileEnd ends the compile compileBegin began.
func (s *jitState) compileEnd() {
	if s.compiling--; s.compiling == 0 {
		s.compileTime += spanclock.Coarse() - s.compileFrom
	}
}

// jitGCEpoch counts the collector's cycles, process-wide: a finalizer the
// collector runs once a cycle counts it and sets itself again
// (jitArmEpoch), from the first runtime that runs the JIT on. It is set on
// the same object, and makes nothing (gcSentinel).
var (
	jitGCEpoch   atomic.Uint64
	jitEpochOnce sync.Once
)

// jitRepeatCycles are the collector's cycles JITCompileRepeat's compiles
// ran, which the cache's clock leaves out, as it leaves out their time,
// part of their compile's (running): the program's code ages, and is
// flushed, as it would have without them.
var jitRepeatCycles atomic.Uint64

// jitEpochMark is what the epoch's finalizer is set on: an object with a
// pointer, so that it is not a tiny allocation, whose finalizer could wait
// for the objects sharing its block.
type jitEpochMark struct{ _ *byte }

func jitArmEpoch(m *jitEpochMark) { runtime.SetFinalizer(m, jitEpochOver) }

func jitEpochOver(m *jitEpochMark) {
	jitGCEpoch.Add(1)
	jitArmEpoch(m)
}

// leaveJIT releases r's compiled code (releaseJIT) once a panic has
// unwound every run of it (releaseLeft): it counts as run by nothing first,
// nor do the contexts it ran in. Where the panic was a fault of the
// engine's that left this state broken, which the release meets, the state
// is dropped whole and goes, its code with it, as the collector finds it
// unused: a Close does not panic for it, but a test's runtime is told
// (leaveFailed). A release that keeps the state, for code that counts as run
// still, is such a fault.
func (r *Runtime) leaveJIT() {
	s := r.jit
	if s == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			r.jit = nil
			r.leaveFailed(p)
		}
	}()
	r.jitLazyTop, s.lazy, s.regLazyLevels, s.calleeOpen = 0, nil, nil, nil
	s.ctxTop, s.bridged = 0, 0
	r.jitRunSet(jitRunMark{})
	s.goRuns, s.goPinned = nil, nil
	unused := func(e *jitRegEntry) {
		e.runs, e.busy, e.levels, e.pins = 0, 0, 0, 0
		if e.life != nil {
			for _, o := range e.life.osr {
				o.runs, o.busy, o.levels, o.pins = 0, 0, 0, 0
			}
		}
	}
	for _, e := range s.regCache {
		unused(e)
	}
	for _, e := range s.regParked {
		unused(e)
	}
	s.abandonJobs()
	for n := len(s.regRetired); n != 0; n = len(s.regRetired) {
		e := s.regRetired[n-1]
		unused(e)
		s.regCloseUnused(e)
	}
	r.releaseJIT()
	if r.jit != nil {
		panic(fmt.Sprintf("vm: the JIT's state is not released: %d functions' code, %d let go of, context %d", len(s.regCache), len(s.regRetired), s.ctxTop))
	}
}

// releaseJIT releases a closed runtime's compiled code, and reports whether
// it may have run optimized code: whether a function's compile by the
// optimizing tier was ever given an id (regSelves, which only grows).
func (r *Runtime) releaseJIT() bool {
	if r.jit == nil {
		return false
	}
	optimized := len(r.jit.regSelves) != 0
	if b := r.jitTest.breaks; b != nil {
		b.turnEnd(r.jit)
	}
	if t := r.test; t != nil && t.releasing != nil {
		t.releasing(r)
	}
	r.jit.abandonJobs()
	r.jit.dropRegCode()
	// The baseline code, whose chunks are unmapped (or kept as the
	// process's spares) once no code is left in them: a closed runtime's
	// had stayed mapped for the process's life.
	r.jit.blRelease()
	// Not while a native run is under way, suspended in a call of Go that
	// released it: it goes on with the state its contexts and pins are in.
	// Nor while a run Go drives holds code it let go of (regRetired),
	// left at an exit whose instruction Go is running -- a host function a
	// conversion there called, say -- which goes on with that code's
	// stretches when the instruction is done.
	if len(r.jit.regCache) == 0 && r.jit.ctxTop == 0 && len(r.jit.regRetired) == 0 {
		r.jit.arena.ReleaseEmpty()
		r.jit.forgetStack()
		r.jit = nil
		for _, re := range r.realmTable {
			if re != nil {
				re.rx = nil // no code is left that reads it (jitRegExpRealm)
			}
		}
	}
	return optimized
}

// jitBudget bounds what the JIT holds (jitState.held): its code and all
// that describes it, what it has learned, the programs it lowered, the
// first contexts its code runs in -- not its compiles' working memory, which
// what the recent compiles needed bounds, nor the contexts a deeper
// recursion of native calls takes, which the VM's depth limit bounds
// (sharedBytes). The memory meter
// never counts it: a script's memory, and so whether it fails with
// ErrMemoryLimit, is the same with the JIT on and off. It is the runtime's
// JIT memory limit (Config.JITMemoryLimit) if it has one; else a runtime
// with a memory limit gives the JIT at most an eighth of it, which keeps
// the process bounded.
func (r *Runtime) jitBudget() int {
	if r.jitMemoryLimit > 0 {
		return int(min(r.jitMemoryLimit, int64(maxJITBudget)))
	}
	if r.meter != nil {
		return int(min(int64(jitCacheBytes), r.meter.limit/8))
	}
	return jitCacheBytes
}

// jitCompiles reports whether a compile of fn could fit the budget at all:
// whether what the compile's entry and its lowering will hold -- the code,
// its entries' and exits' descriptions, the program lowered -- fits it
// (jitCompileBytes), as the budget bounds what the JIT holds, not a
// compile's working memory (jitBudget), which is linear in the function's
// size as what it holds is. It costs a few comparisons and never measures
// the heap, so a refusal can be cheaply repeated; the compile's code is
// measured as it is placed (jitRegPlace, makeRoom). It is what bounds how
// large a function is compiled: some 16,000 instructions at the default
// budget, 65,000 at 32 MiB, whatever its slots.
func jitCompiles(fn *bytecode.Function, budget int) bool {
	return jitCompileBytes(fn) <= int64(budget)
}

// What a compile's entry and lowering hold, about, for each instruction of
// the function and each of its slots (jitCompileBytes): of the functions
// of the V8 suite, Octane and AWFY, compiled from their register code, an
// instruction's share of the code, the descriptions and the program is 260
// bytes at the median, 421 at the 99th percentile and 638 at most, of a
// function of fifty; pdfjs's wrapper of 107,000 instructions and 17,897
// slots, 538.
const (
	jitCompileInstrBytes = 512
	jitCompileSlotBytes  = 64
)

// jitCompileBytes is what a compile of fn will hold, about: its
// instructions' and slots' shares (jitCompileInstrBytes,
// jitCompileSlotBytes) and 32 KiB. It had been a word for each slot at
// each instruction, of no fewer than 256 slots -- the dense tables of
// slots by instructions that the frame states, the liveness and the
// builder's definitions had been, linear now -- which refused a function
// of 4,080 instructions at the default budget, and of 1,000 slots one of
// 1,000. The instructions are counted in the unit the shares were
// measured in, an instruction of the stack bytecode the front end once
// made, of which register code has 0.85: each counts 20/17 of one.
func jitCompileBytes(fn *bytecode.Function) int64 {
	rc := fn.RegCode()
	if rc == nil {
		return 32 << 10
	}
	n := (len(rc.Code)*20 + 8) / 17
	return int64(n)*jitCompileInstrBytes + int64(rc.NumRegs+len(fn.Upvalues))*jitCompileSlotBytes + 32<<10
}

// jitState is the runtime's JIT state, made at its first use.
func (r *Runtime) jitState() *jitState {
	if r.jit == nil {
		r.jit = &jitState{rt: r, arena: jit.NewArenaFor(r.jitBudget()), stressBudget: int(r.jitStress.budget),
			blFirst: JITBaselineFirst || r.jitTest.baselineFirst, blOnly: JITBaselineOnly || r.jitTest.baselineOnly,
			blTier: JITBaselineTier || r.jitTest.baselineTier || r.jitBaseline}
		// The major collections are counted from here on (jitMajorStarts):
		// a mark may be open.
		r.jitMajorStarts()
		// Its code range reserved and its spare chunks made in the
		// background, ahead of its first placing: a placing writes no
		// page the first time.
		r.jit.arena.Prefill()
		r.heap.HoldsRawWords()
		r.jit.jitSetEncoding()
		r.jit.jitBoundsWritten()
		if r.heap.Poisons() {
			r.jit.spentArg = jitSpentArg
		}
		r.jit.bridges = make([]jitBridgeEntry, 0, jitBridgesFirst)
		// The frame depths every run's calls are held to (abi.Bounds'
		// DepthLimit and DepthTail), which no entry changes.
		r.jit.bounds.DepthLimit, r.jit.bounds.DepthTail = r.jitDepthBounds()
		if r.meter == nil && r.jitNumbers == nil {
			// Its pool of strings, filled at its first use.
			r.jitNumbers = &abi.ObjectPool{Source: unsafe.Pointer(&jitPoolSource{numbers: true})}
		}
		r.jit.str = newJITStringScratch(r)
		// The budget the state is held to from its making, as the
		// optimizing tier's compiles set it: a state the baseline tier
		// made first, at a template's first run, had none (0) until the
		// optimizing tier's first compile, every byte it held past it.
		r.jit.budget = r.jitBudget()
		// Parking's period begins with the state (parkDue).
		r.jit.parkRun = r.jit.parkClock()
		jitEpochOnce.Do(func() { jitArmEpoch(&jitEpochMark{}) })
	}
	return r.jit
}

// jitOn reports whether this runtime runs the JIT's optimizing tier,
// whose feedback its frames give (jitFeed). The call path tests it before
// each hook, so with the JIT off a call pays this flag test and nothing
// else; without the JIT built in it is the constant false.
func (r *Runtime) jitOn() bool { return r.jitFeed }

// jitCounting reports whether this runtime's frames count the JIT's
// budgets, the feedback dispatcher's (nativeDispatch): any tier's.
func (r *Runtime) jitCounting() bool { return r.jitEnabled }

// backEdgeBudget is the back-edge budget after a check: about
// backEdgeCheckInterval, varied from one check to the next. The budget is
// the interpreter's and native code's alike, and runs out
// in whatever loop runs then. Were it the same every time, a loop whose
// iteration takes, with its callees' loops, a number of back edges that
// divides it would run it out at the same place in every period -- in a
// callee, say, never at the loop's own back edge, which is then never
// promoted: a fixed sampling period aliasing with a periodic program.
// Varied, each back edge is as likely as any other to be the one. Before
// the JIT has any state, nothing native runs, and it is the interval.
func (s *jitState) backEdgeBudget() int {
	if s == nil {
		return backEdgeCheckInterval
	}
	// The call caches, once each of the collector's cycles, for the loops
	// native code runs, which do not come to sweepStaleSlots
	// (releaseRegCallsAtCycle).
	s.rt.releaseRegCallsAtCycle()
	s.flush()
	if s.stressBudget != 0 {
		return s.stressBudget
	}
	if s.rt.jitTest.breaks != nil && !jitBreakOwnPolls() {
		return jitBreakPolls
	}
	// xorshift32, never 0.
	x := s.budgetSeed
	if x == 0 {
		x = 0x9e3779b9
	}
	x ^= x << 13
	x ^= x >> 17
	x ^= x << 5
	s.budgetSeed = x
	return backEdgeCheckInterval/2 + int(x%backEdgeCheckInterval)
}

// SetJITWarmUp has r compile a function once calls invocations' worth of
// its budget are spent, and wait afterICUpdate invocations' worth after a
// change of its caches' feedback, in place of V8's counts
// (jitInvocationsForCompile, jitInvocationsAfterICUpdate): for tests of
// what native code does once compiled, which run a function a few times.
// QJS_JIT_STRESS's threshold, compiling at once, stays.
func (r *Runtime) SetJITWarmUp(calls, afterICUpdate int) {
	if r.jitStress.threshold {
		return
	}
	r.jitCallThreshold = uint16(min(max(calls, 1), 0xffff))
	r.jitICThreshold = uint16(min(max(afterICUpdate, 1), 0xffff))
}

// jitHotWork is how much work Go's calls of a function with no loop and no
// array work do -- its instructions, at each call -- before it is compiled
// (LowerRegHot): a hundredth of what V8 counts before it optimizes.
// Richards' setup methods, called twice in each of its runs, are not;
// Towers' recursion, eight thousand calls in each, is in its first.
const jitHotWork = 16 << 10
