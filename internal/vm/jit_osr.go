//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

// jitLearned is what a function's code has taught the JIT, which outlives
// its compiles, as opposed to what one compile made (jitEntry): the part of
// V8's feedback vector its bytecode's caches do not hold. Every code of the
// function shares it -- its code and its code for on-stack replacement --
// so that what one learns at its exits, the next compile of either is
// compiled for.
type jitLearned struct {
	// reg marks what a function's register code's native code learned
	// (jitState's regLearned), whose pcs are register pcs throughout;
	// regLink is the link native callers call its code through
	// (jitState's regLinks, regLinkOf), nil until a caller asks for one,
	// read without a key made.
	reg bool
	// polyTaken marks poly as a snapshot holds it (jitPolyTake): the next
	// write of a site makes the list anew (jitPolySiteAt). Of the
	// runtime's goroutine alone, as the list is. In the padding after reg.
	polyTaken bool
	// callbackSeen says a compile found a loop's callback seen that it had
	// left unmade (ssa.Func's CallbackSeen): the compiles after it are told
	// each is (ssa.MadeCallback's Seen). In that padding too.
	callbackSeen bool
	// parked says that parked code holds it (jitParked's learned), whose
	// pointers are cleared and whose sweep is that code's. In that padding
	// too, as is young, its place in the list of what a minor collection
	// looks at (jitYoung), from 1, 0 where it is not in it.
	parked bool
	young  int32
	// letGo counts the native calls let go of once learned, one more for
	// each site they were let go of at (jitRegSpreadIterated): in what the
	// code learned (jitLearnedCount) in their place, so that letting go of
	// one is learning too, and code compiled before it learned less. byCodes
	// counts those learned by their object and called by their code since
	// (calledByCode), learning that leaves the list as long as it was: a
	// loop's own code, which calls them by their object still, learned less.
	letGo   uint32
	byCodes uint32
	regLink *jitLink
	// lists are the runtime's lists, which have it as it takes a reference
	// (took); nil in what is listed nowhere, a compile's copy.
	lists *jitYoung
	// failed and failedEntries are the sites, by slot IR PC, and the
	// entries, by PC, whose speculation failed in the code (jitRegDeoptSeen).
	// failed is sorted, inserted into by jitHintInsert and searched by
	// halves, as bigints, bigwide and notInline are: each grows by a site
	// at a deoptimization, each followed by a compile that asks of every
	// site, and searched from its start each had cost a function that
	// learned n sites n² steps.
	failed        []int32
	failedEntries []uint32
	// siteDeopts counts the deoptimizations of the function's code at each
	// site (jitRegSiteDeopted): at jitSiteDeopts the site is built at the
	// top of its ladder, generic.
	siteDeopts []jitSiteDeopt
	// bigints are the sites, by slot IR PC, of arithmetic and comparisons
	// whose guard failed at BigInts in the int64 range: the code compiled
	// again makes them on those natively (jitRegBigIntSeen), until that
	// speculation fails, and the site is generic (failed). bigwide are
	// those of them whose guard failed at BigInts from 0 to 2^64-1, some
	// past the int64 range: made natively as those (ssa's BigIntWide).
	// Both sorted (failed).
	bigints, bigwide []int32
	// resumed are the PCs after calls Go has gone on at (jitRegGoOn), which
	// the next compile has entries at (ssa.ResumeFeedback).
	resumed []uint32
	// literals are the object literals the code makes natively, each with
	// its pool, kept across compiles (jitFeedback.Literal).
	literals []jitLiteral
	// regLitReads are, for register code, the caches of regexp_lit's
	// reads of its method, and of reads whose own caches never filled
	// made for the object their receiver is known to be, by register pc
	// (jitRegFeedback's regLitProperty, regKnownRead).
	regLitReads map[int32]*propCache
	// cellsPool is the pool the code takes its captured locals' cells
	// from at its entries, kept across compiles (jitFeedback.CellsPool).
	cellsPool *abi.ObjectPool
	// madePools are the pools of the rest parameters' arrays and the
	// arguments objects native code makes, by register pc, kept across
	// compiles (jitRegFeedback.FrameMade).
	madePools []jitMadePool
	// poly are the property sites' cases and accessors the code met that
	// their caches cannot hold, and whether each is megamorphic, which it
	// is compiled again for (jitRegDeoptSeen, jitPolySeenOp): sorted by
	// pc, one site at a pc (jitPolySiteAt, jitPolyAt).
	poly []jitPolySite
	// typedReads are the element reads, by PC, whose result no native
	// operation takes as a number, whose receivers have been typed arrays
	// (ssa.ElementFeedback), stringReads those whose receivers have been
	// strings (ssa.StringElementFeedback), and keyedReads those Go makes,
	// whose receivers have been objects read by a name (ssa.KeyedFeedback);
	// keyedWrites are the element writes Go makes, whose receivers have
	// been objects native code does not store to (ssa.KeyedWriteFeedback).
	// Each list, keyedGetters too, is sorted, with no entry twice -- an
	// entry is its PC with its marks above it (jitBigRead, jitArgsRead),
	// looked for as it is, each mark's -- written as the hints' lists are
	// (jitHintInsert: none written in place, the copies a snapshot shares
	// kept) and searched by halves (jitHintHas): a function's lookups at
	// its exits and its build's at each element access had been searches
	// from the start, quadratic in a large function's accesses.
	typedReads  []int32
	stringReads []int32
	keyedReads  []int32
	keyedWrites []int32
	// keyedGetters are the element reads, by PC, that met an object's
	// property by its name that is a getter's, which Go calls: a callee
	// with one is not inlined (jitMegaGetter), its read leaving native
	// code in the inlined frame at each call.
	keyedGetters []int32
	// regHints are, for register code, the hints its lowerings are made
	// with, by register pc (jitRegLower): the additions that met strings,
	// and the element reads made as numbers that met what is none
	// (jitRegElemSeen, jitRegStringAddSeen).
	regHints jitcompile.Hints
	// hintSteps are the entries the recording of regHints and of the
	// element lists above looked at (jitHintAppend, jitHintInsert,
	// jitHintHas, jitRegIndexSeen): a count of work, as ssa.Func's
	// HolderSteps, which TestJITCompileWork and TestJITCompileLinear hold
	// linear in a function's size.
	hintSteps int
	// genSteps are the loops' steps that have met generators the code may
	// resume natively (ssa.GenStepFeedback), with the generators' closures,
	// which keep alive what the code compares their closures with.
	genSteps []jitGenStep
	// stepResults are, for register code, the loops' steps that have met
	// an iterator written in script, whose next the code calls natively
	// (its nativeCalls at the step, jitRegStepNextSeen), with the layouts
	// its results were of, jitStepLayouts at most, which the code reads
	// natively (ssa.CallSite's StepResult).
	stepResults []jitStepResult
	// genResults are the pools of the calls of next the code makes
	// natively (jitGenResultPool); genMakes the calls of generator
	// functions whose generators it makes natively (jitRegGenMakeSeen).
	genResults []jitGenResult
	genMakes   []jitGenMake
	// creates are the calls of Object.create whose objects the code makes
	// natively, with their pools (jitCreatePool).
	creates []jitCreate
	// strSites are the method reads that met a string receiver, which the
	// code reads off String.prototype once compiled again
	// (jitFeedback.StringProperty).
	strSites []uint32
	// bigSites are those that met a BigInt receiver, which the code reads
	// off BigInt.prototype (jitFeedback's StringProperty); numSites and
	// boolSites those that met a number or a boolean, off Number.prototype
	// or Boolean.prototype, which had the method (jitPrimitiveSeen).
	bigSites  []uint32
	numSites  []uint32
	boolSites []uint32
	// nativeCalls are the calls the code makes natively, or will when
	// compiled again, each with the function it was seen to call.
	nativeCalls []jitInline
	// pruned is what the last pruneTargets left: nothing to prune until
	// the collector has run or a list has changed.
	pruned jitPruneMark
	// genericCalls are the calls, by register pc, that met at an exit a
	// function native callers never call -- a built-in, a bound function
	// -- past those they call natively: Go calls such a function from
	// native code once compiled again (jitRegGenericSeen); and the
	// constructions that met more functions than they construct with
	// natively, each of which Go makes (jitRegGenericNew).
	genericCalls []int32
	// leafMissed are the calls, by register pc, whose check of the leaf
	// they were compiled to call (jitRegFeedback's Leaf) met another
	// built-in at an exit: no leaf's from then on, the call made by Go from
	// native code whatever it calls (jitRegLeafMissed).
	leafMissed []int32
	// unfedCalls are the calls, by register pc, whose code deoptimized at
	// them for want of feedback (jitRegUnfedSeen): calls of Go from native
	// code from then on where the interpreter still has taught nothing of
	// them -- a call of what is no function, which fills no cache.
	unfedCalls []int32
	// viaLeaves are the method calls the code made through the realm's
	// Function.prototype.call of a leaf, G.call(x, ...) of a built-in --
	// hasOwnProperty.call(o, k) -- each with G, which the code compiled
	// again calls as a leaf's call (jitRegFeedback's ViaLeaf).
	viaLeaves []jitViaLeaf
	// inlines are the calls the code inlines, or will when compiled again,
	// each with the function it was seen to call (jitRegCallSeen); notInline
	// are those that stopped being: what the callee does kept leaving
	// native code, sorted (failed).
	inlines   []jitInline
	notInline []int32
	// callSites is what jitRegCallSettling knows of each call, by PC: how
	// often it
	// has left native code, up to jitCallsToInline, then jitCallDone or
	// jitCallInlined; nil until a call does.
	callSites []uint8
	// settling are the functions each call met at its exits before it was
	// decided (callSites' count), by PC, one of each code: as V8's call
	// feedback holds every target a call met before its function is
	// optimized, one that met more than one function is polymorphic, made
	// natively to each, not inlined for the one it met last (jitRegCallSeen).
	settling []jitInline
	// sweptAt is the major collection (jitYoung's major) whose sweep has been
	// at what is here: the function's template, its code and the list of what
	// was learned each lead to it.
	sweptAt uint64
	// clean is the major collection whose look ahead found that nothing here
	// names anything that will die, 0 since it took a reference (took).
	clean uint64
}

// A function's code is entered at its start alone (ssa.Func's Unentered):
// an entry at a loop's header would merge, at the header, what comes round
// the loop with what the entry loads, and lose what the code knows there --
// the shapes of the objects the loop does not change, its values unboxed --
// for a frame that needs it once. So a frame in a loop -- one found there
// by two checks in a row, or one the function's code left to the
// interpreter there (jitRegLoopCode) -- goes on in code compiled for that
// loop and kept apart, as V8 keeps code for on-stack replacement: the same
// function, entered at that loop's header alone, the code before the loop
// not built (ssa.BuildInAt). Native callers go on calling the function's
// code, and later invocations enter it.
//
// That code is an entry of its own, one of osr on the function's for each
// loop, so that all a run of code goes by -- what it holds alive, what it
// was compiled for, its stats, whether it is valid, whether it pays -- is
// that code's, and a run of it is a run like any other. It shares what the
// function learned (jitLearned): what it learns is the next compile of the
// function's code to be made for, and the frame goes on from that code in
// the interpreter, and at the loop in code for it compiled anew. It is not
// in the cache: no closure's hint names it, and its bytes count in the
// function's entry's (measure), whose room it takes, which goes with it
// (dropReg). Its link is its own, never in the runtime's: nothing calls
// through it, so that compiling it changes what no native caller calls.
// Top-level code, which nothing calls, is compiled for the loop a frame of
// it waits at as its code (jitRegFrameAt), its other loops' code kept
// apart the same way.
