package mir

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/jit/stringunit"
)

// The fixed registers. RSP, RBP and R14 (Go's g) are never touched.
// regDepth carries a native call's callee's frame depth (abi.LevelDepth)
// from its caller to its entry, which stores it in the frame's core, as
// RBX carries the call's word (callWord): set at every jump to an entry
// (calleeDepth; a call in tail position its frame's own), by the handlers'
// bridge and by a generator's step. Nothing is kept in it across a call.
const regDepth = amd64.R13

const (
	regCtx    = amd64.RDI
	regLocals = amd64.RSI
	regStack  = amd64.RDX
	scratchA  = amd64.RAX
	scratchC  = amd64.RCX // also shift counts
	scratchB  = amd64.R11
	xScratch0 = amd64.XReg(0)
	xScratch1 = amd64.XReg(1)
	xScratch2 = amd64.XReg(15)
)

// A native call's registers (abi.Context's ReturnTo): at its callee's call
// entry (callEntry), where it returns to, the callee's closure and its
// link -- and, for enterExit, the callee's function object in callObject;
// at its return (returnNative), the result's words, and where it goes on in
// callLink.
const (
	callRet     = scratchA
	callClosure = scratchC
	callLink    = scratchB
	callObject  = amd64.R9
	retNum      = scratchA
	retRef      = scratchC
)

// compiler is amd64's code generator over the shared core.
type compiler struct {
	*core
	a         *amd64.Asm
	stackLent bool
	// popEmpty is where a call of Array.prototype.pop whose checks
	// (popGuards) found its array empty goes, while popEmptyUsed says the
	// call's pop has yet to place it (pop).
	popEmpty     amd64.Label
	popEmptyUsed bool
	// consts are the words every context holds (abi.Context's Consts).
	consts [abi.NumConsts]uint64
	// pool is the code's own constants, placed after its last instruction
	// (movImm), found by poolTab: by a hash of the constant, 1 plus its
	// index in pool, or 0, open addressed, at most half full.
	pool    []poolConst
	poolTab []int32
	// label of each block's code.
	labels []amd64.Label // by block ID
	// stubs: one exit per frame state and kind, by state ID and kind
	// (stubAt, 1 plus the label, or 0), or in the map.
	stubs   map[stubKey]amd64.Label
	stubAt  []int
	stubFor []stub
	// cold code, emitted after everything else: a closure, or nil for
	// the next of coldItems (addCold, runCold).
	cold []func()
	// numberStr is the routine that converts numbers to strings
	// (numberStringCall), once numberUsed, numberInt32 its entry past its
	// tests (numberToInt); numberAt the call whose site it is made for,
	// made as it would be without it where it is not.
	numberStr, numberInt32 amd64.Label
	numberUsed             bool
	numberAt               *ssa.Value
	// addAt is the addition whose left operand goArg sends to the code of
	// two numbers where it is one (addCall), which goes on at addDone.
	addAt   *ssa.Value
	addDone amd64.Label
	// cursorGuard is the last cursor's guard made (cursorOf), and
	// cursorEnd the code's length where its code ended, its pointer word
	// left in scratchB.
	cursorGuard *ssa.Value
	cursorEnd   int
	// stringAddStr is the routine of short additions' sites
	// (stringAddRoutine), once stringAddUsed.
	stringAddStr  amd64.Label
	stringAddUsed bool
	// refClear is the routine that clears the pointer word of a sum's keep
	// cell (refClearRoutine), once refClearUsed.
	refClear     amd64.Label
	refClearUsed bool
	// callV is the call being emitted, callTop where it starts: a pool it
	// takes from that ran out is filled by a call of Go, and the call made
	// again from there (refillOnEmpty).
	callV   *ssa.Value
	callTop amd64.Label
	// callSkip is, for a call of a function made from an inlined frame,
	// how deep the frame is inlined (callSkipOf), and 0 otherwise.
	callSkip int
	// frameCalls are the states of the calls made from inlined frames
	// whose call of Go (amd64ColdCallGo) writes them, and their records,
	// in frameRecs, before it calls Go: Go makes the call's frames of them
	// (the VM's jitGoFrameCall).
	frameCalls []frameCall
	frameRecs  []callRecord
	// allocDone, where not 0, is where `new Array(n)`'s construction goes
	// on once Go has made its array, a length past what a pool's arrays
	// have room for (lengthGuards).
	allocDone amd64.Label
	// tail is where exits that filled records go (recordsTail), if any
	// does; recorded marks the exit being emitted as one. tailMarked is
	// where the tail goes while the collector marks, laid out past every
	// other routine (recordsTailMarked), and tailRet where it returns.
	tail                amd64.Label
	tailMarked, tailRet amd64.Label
	tailUsed, recorded  bool
	// table is where an exit that leaves its frame to Go goes (tableExit),
	// if any does; exits are those exits' descriptions.
	table     amd64.Label
	tableUsed bool
	exits     []*abi.ExitDescriptor
	// enter is where native calls to callees with no native code go
	// (enterExit), if any does.
	enter     amd64.Label
	enterUsed bool
	// ret is the code's return (returnNative), which its first return
	// makes and every other jumps to; resume is where Go goes on after a
	// native call it finished (resumeCall), if the code makes any.
	ret                 amd64.Label
	retUsed, resumeUsed bool
	// lazy is the lazy exit routine's label (lazyExit), where a deep
	// call in tail position made natively returns to (tailReturn).
	lazy     amd64.Label
	lazyUsed bool
	// keep is the routine the exits keep the level's header by
	// (keepRoutine), if any exit does.
	keepHdr     amd64.Label
	keepHdrUsed bool
	// conts are the code's native calls' continuations and lazy
	// prefixes (lazyPrefix), whose offsets their states get once the
	// code is laid out (abi.CallState's Cont and Lazy).
	conts []amd64Cont
	// joinLeft is the routine a deep call's path's check that fails
	// leaves by (joinCheck), the lazy exit's with abi.ExitJoinLeft.
	joinLeft     amd64.Label
	joinLeftUsed bool
	// retTail is where the code's returns to native callers go on
	// (returnFast), once the first has made it.
	retTail     amd64.Label
	retTailUsed bool
	// calling is where every call of Go goes (goCalling), which goes on
	// to saving; goFails are the calls whose refusals Go sends to a label
	// of their own (abi.GoCallState's Fail), set once the code is laid out.
	calling     amd64.Label
	callingUsed bool
	goFails     []goFail
	// goCatch is, while a call of Go whose throw the frame's handler
	// takes is emitted, its continuation there (catchStub), 0 otherwise;
	// goCatches are those calls, whose catches Go sends to their
	// continuations (abi.GoCallState's Catch), and catches the
	// continuations, emitted with the exits.
	goCatch   amd64.Label
	goCatches []goFail
	catches   []catchStub
	// goBuiltin is, while a call of Go of the built-in its site learned is
	// emitted (ssa.CallSite's Builtin), the built-in's address, which
	// goCallingLive compares the call's function with; 0 otherwise.
	goBuiltin uintptr
	// probe is the megamorphic probe of the code's reads, and of its
	// writes, which its sites share (megaProbe), if any uses one.
	probe     [2]amd64.Label
	probeUsed [2]bool
	// live is the routine of the calls of Go that save what they need
	// themselves (goCallingLive).
	live     amd64.Label
	liveUsed bool
	// bigLive is the routine of goCallingLive's calls of BigInts' operators
	// (ssa.CallSite's Big), liveCall's to abi.Encoding's BigFast, and
	// goCallBig says the call being made is one.
	bigLive                amd64.Label
	bigLiveUsed, goCallBig bool
	// saving is the routine every call of Go that saves every register
	// shares (goSaving), if any makes one.
	saving     amd64.Label
	savingUsed bool
	// stubSaving is saving for the calls of Go through a routine of their
	// own (abi.Encoding's GoStubs) that save every register (stubSaving's
	// callers), if any makes one.
	stubSaving     amd64.Label
	stubSavingUsed bool
	// refStoring is the routine of the stores of pointer words storeRef
	// makes (refStore).
	refStoring     amd64.Label
	refStoringUsed bool
	// appending is the routine the element writes Go makes share where a
	// number at an array's length may be appended natively (appendingCall),
	// which goes on to saving for the rest.
	appending     amd64.Label
	appendingUsed bool
	// budget is the budget loop (core's budgets) whose register counts the
	// back-edge budget where the code being emitted is, or -1;
	// budgetCold how many of cold were appended before the code went
	// there; budgetStubs the stubs that store the register back before
	// the exit (stubLabel), by state, kind and loop, and budgetReal the
	// exit's own stub each is in front of.
	budget     int
	budgetCold int
	// coldBudget is, by its index in cold, the budget a cold path is
	// emitted with (setBudget), or noBudget where it takes the one in force
	// when it is.
	coldBudget  []int
	budgetStubs map[budgetStub]amd64.Label
	budgetReal  map[amd64.Label]amd64.Label
	// c2Out says the code being emitted in a loop's context has its count
	// out of the loop's -- a C2 loop's charged out on its way out of the
	// code, or with Go (c2Leave), a register's budget stored back
	// (budgetFlush) -- and c2St is the state c2Mark last noted. c2Bad, by
	// C2 loop and then by budget loop, says the loop's emission is
	// refused, and is nil where the code has neither; c2Leaves, c2Jumps,
	// c2Line and c2Tags are what c2Check checks (the assembler's Leaves
	// and JumpLog, set where a loop's count is in the code's hands, and
	// c2Mark's, which tags the labels bound since the last change, c2Binds,
	// the assembler's Binds); c2StubAt finds the exits' wrappers (c2Stub).
	c2Rts []c2Rt
	// c2Due and c2DueSet are the routine that sets a C2 loop's due turn
	// (c2DueRt), entered with and without the address to go on at, made
	// where c2DueMade says.
	c2Due, c2DueSet amd64.Label
	c2DueMade       bool
	// c2FormOf, c2FormIs and c2FormSet keep c2Form's last answer.
	c2FormOf, c2FormIs int
	c2FormSet          bool
	// c2Wants and c2CatchWants are, by goFails and goCatches, the state
	// each's way is to be in (c2Want).
	c2Wants, c2CatchWants []int32
	c2Out                 bool
	c2St                  int32
	// coldFrom is where the cold paths the cold path being emitted
	// appends start (giveCold), or -1.
	coldFrom       int
	budgetsChecked bool
	c2Bad          []bool
	c2Binds        []amd64.Label
	c2Leaves       []int32
	c2Jumps        []amd64.Jump
	c2Line         []c2Mark
	c2StubAt       []c2StubOf
	// c2Wraps are the exits' wrappers (c2Stub), and c2WrapAt where each is
	// as it is emitted.
	c2Wraps  []c2Wrap
	c2WrapAt []c2WrapPos
	c2Tags   []int32
	// entered is the block whose entries read the frame's registers
	// before native callers' entry (compile's layout), while it is laid
	// out: its own code does not read them again.
	entered *ssa.Block
	// enteredAt is where entered's entries and native callers' entry go
	// on, past Go's entries' reads of the frame's registers, if entered
	// is laid out: a tail call's entry goes on there too (tailEntry).
	enteredAt    amd64.Label
	enteredAtSet bool
	// bodyAt is past enteredAt's clearSpillRefs, where a self-tail-call
	// (tailDeep) resumes in the same frame whose refless header and spill
	// slots were already cleared on entry.
	bodyAt    amd64.Label
	bodyAtSet bool
	// genDone is where a generator's code a loop's step resumed natively
	// goes once the generator finishes (genDone), if its code has a
	// generator entry (ssa.Func's GenEntry).
	genDone     amd64.Label
	genDoneUsed bool
	// ann is what each stretch of the code is for, while Annotate is set.
	ann *annotation
	// keepCold is where the run of keeps being emitted goes while the
	// collector marks (keep), and keeping its keeps so far, which the
	// run's end copies to coldKeeps.
	keepCold amd64.Label
	keeping  []*ssa.Value
	// coldItems are the cold paths made as items rather than closures
	// (amd64Cold): the k-th nil entry of cold is coldItems[k], emitted in
	// cold's order among the closures, and coldNext the next of them to
	// emit (runCold). coldKeeps holds the keeps of the cold paths of
	// keeps' runs (amd64ColdKeep), each run's a stretch of it. All three
	// start empty with the compiler; the workspace keeps their arrays,
	// cleared, for the next compile (compileAMD64).
	coldItems []amd64Cold
	coldKeeps []*ssa.Value
	coldNext  int
}

// amd64ColdKind is which cold path an amd64Cold is, named for what it
// emits; runCold has each kind's code.
type amd64ColdKind uint8

const (
	amd64ColdBudgetFlush amd64ColdKind = iota
	amd64ColdBudgetStub
	amd64ColdKeep
	amd64ColdValueStore
	amd64ColdPropMissBool
	amd64ColdAddAlongMarking
	amd64ColdTypedStaleArray
	amd64ColdTypedReadGeneric
	amd64ColdTypedWriteGeneric
	amd64ColdElemReadTyped
	amd64ColdElemReadArray
	amd64ColdElemCellSlow
	amd64ColdElemWriteSlow
	amd64ColdElemWriteArray
	amd64ColdElemWriteTyped
	amd64ColdElemStoreTyped
	amd64ColdElemStoreSlow
	amd64ColdStoreCellEnd
	amd64ColdStoreCellHole
	amd64ColdCallEntryRaise
	amd64ColdEntryPoll
	amd64ColdEdgePollBudget
	amd64ColdEdgePoll
	amd64ColdLeafFail
	amd64ColdMarkingTake
	amd64ColdPoolRefill
	amd64ColdToInt32
	amd64ColdCallGo
	amd64ColdGoRestore
	amd64ColdHolderMega
	amd64ColdHolderScan
	amd64ColdLengthTyped
	amd64ColdLengthArgs
	amd64ColdEqGo
	amd64ColdEqStringUnits
	amd64ColdEqNotString
	amd64ColdEqLoose
	amd64ColdTruthOther
	amd64ColdPushGrow
	amd64ColdCallKeepMarked
	amd64ColdLengthStale
	amd64ColdThreeByteUnit
	amd64ColdStringUnitGo
	amd64ColdPopMarked
	amd64ColdPopEmpty
	amd64ColdPropNone
	amd64ColdPropPrim
	amd64ColdBranchEdge
	amd64ColdMegaProbe
	amd64ColdStoreByFlag
	amd64ColdPoolShade
	amd64ColdLinkTo
	amd64ColdWindowLeft
	amd64ColdFrameRecord
	amd64ColdStrictRope
	amd64ColdPropScan
	amd64ColdTailSelf
	amd64ColdTailGoBuiltin
	amd64ColdTailPoll
	amd64ColdTailShade
	amd64ColdTailLink
	amd64ColdTailWindowRoot
	amd64ColdTailGenericViaFail
	amd64ColdTailGenericRoot
	amd64ColdStringAddSite
	amd64ColdStringAddRoutine
	amd64ColdAddNumbers
	amd64ColdRefClear
	amd64ColdNumberSite
	amd64ColdPushMarked
	amd64ColdCellsTakeMarking
	amd64ColdCellsCloseMarking
	amd64ColdClosureTakeMarking
	amd64ColdGoLiveFail
	amd64ColdNumberRoutine
	amd64ColdKeyFill
	amd64ColdModStub
	amd64ColdModGo
	amd64ColdRandomFill
	amd64ColdPowStub
	amd64ColdPowGo
	amd64ColdStringAbsent
	amd64ColdNumberGo
	amd64ColdIterClose
	amd64ColdWindowHighWater
	amd64ColdC2Poll
	amd64ColdAddRoom
)

// amd64Cold is a cold path as data, added (addCold) in place of a closure,
// which with its captures is allocated for each: what the code that adds
// it knows of it, from which runCold emits it once the function's blocks
// are laid out. l0 is where every kind starts, bound there; a guard a kind
// keeps is a label and flags (encodeGuard). The other fields, by kind
// (amd64Cold... left out):
//
//	BudgetFlush        r the loop's register; l1 back
//	BudgetStub         r; l1 the exit's own stub (budgetReal)
//	Keep               l1 back; i0, i1 the run's start and length in coldKeeps
//	ValueStore         l1 back; i0 the cell's displacement (valueStore's disp)
//	PropMissBool       v; l1 back
//	AddAlongMarking    v, add; l1 done
//	TypedStaleArray    v the array; l1 retry; l2 fail if flags != 0; i0 the budget
//	TypedReadGeneric   v; l1 done, l2 slow, l3 again, l4 v's exit stub
//	TypedWriteGeneric  v; l1 done, l2 slow, l3 again; flags != 0, in xScratch2
//	ElemReadTyped      v; l1 done
//	ElemReadArray      v; l1 done
//	ElemCellSlow       v; l1 done, l2 v's exit stub
//	ElemWriteSlow      v; l1 done, l2 v's exit stub
//	ElemWriteArray     v; l1 done, l2 slow
//	ElemWriteTyped     v; l1 done, l2 slow
//	ElemStoreTyped     v; l1 done, l2 slow
//	ElemStoreSlow      v; l1 done, l2 v's exit stub
//	StoreCellEnd       v; l1 found, l2 slow, l3 v's exit stub
//	StoreCellHole      v; l1 found, l2 slow
//	CallEntryRaise     l1 back
//	EntryPoll          v, whose state the poll exits to; l1 back
//	EdgePollBudget     r, b the edge's block; l1 the turn taken
//	EdgePoll           b; l1 back
//	LeafFail           v; l1 v's exit stub
//	MarkingTake        v, site; l1 back
//	PoolRefill         v, op the pool; l1 slow (v's exit stub if flags != 0);
//	                   l2 the retry
//	ToInt32            v the double; l1 back, its ToInt32 in scratchA
//	CallGo             v, site, op the call's word; l1 back; guard l2
//	GoRestore          v; l1 where it goes on; flags&1 direct
//	HolderMega         v; l1 done; guard l2
//	HolderScan         v; l1 done, l2 the megamorphic probe; guard l3
//	LengthTyped        v; l1 have, l2 done; guard l3
//	LengthArgs         v; l1 done; guard l2
//	LengthStale        v; l1 retry; guard l2; i0 the budget
//	EqGo               v; l1 v's exit stub, l2 yes, l3 no
//	EqStringUnits      l1 exit, l2 yes, l3 no
//	EqNotString        v; l1 exit, l2 yes
//	EqLoose            v; l1 exit, l2 yes, l3 no; guard l4
//	TruthOther         v; l1 yes, l2 no; guard l3
//	PushGrow           v, site; l1 back
//	CallKeepMarked     l1 back; i0 the keep cell (keepDisp's k); flags != 0 a super()'s
//	ThreeByteUnit      l1 back, l2 miss
//	StringUnitGo       l1 back; i0 the budget
//	PopMarked          l1 back; i0 the keep cell (keepDisp's k)
//	PropNone           l1 found, with no cell (0)
//	PropPrim           v, its Args[1] the primitive receiver, whose realm's
//	                   prototype it probes (probe[0]); l1 found, l2 none
//	BranchEdge         b; i0 which of b's successors the edge goes to (edge)
//	MegaProbe          no l0: bound at probe[i0]; i0 1 a write's, 0 a read's
//	StoreByFlag        l1 done
//	PoolShade          op the pool, whose next object it shades; l1 back
//	LinkTo             site, nil for the callee the generic check found; op
//	                   the call's GoCallState (linkIn's description); l1
//	                   goCall's call of Go, l2 the call's continuation;
//	                   flags != 0 the callee written to the window's register
//	                   0; i0 the slots the call wrote to the window
//	WindowLeft         i0 the slots the call wrote to the window; l1 where it
//	                   goes
//	FrameRecord        r the window, i0 the offset from it of the record's
//	                   pointer word, flags the register of the caller's window
//	                   stored there; l1 done
//	StrictRope         v; l1 v's exit stub, l2 yes, l3 no
//	PropScan           v; l1 found; guard l2
//	TailSelf           v the call; l1 shallow, the call made after it; guard l2
//	TailGoBuiltin      l1 v's exit stub, l2 shallow, the call of Go
//	TailPoll           v, whose state the poll exits to; l1 back
//	TailShade          i0 the operands staged; flags&1 the callee CallCallee
//	                   keeps, flags&2 the receiver undefined, neither staged;
//	                   l1 back
//	TailLink           i0 the operands staged; flags&1, flags&2 TailShade's;
//	                   l1 where the call goes otherwise (tailDeep's miss)
//	TailWindowRoot     l1 v's exit stub, l2 rest; i0 the operands staged, i1
//	                   the call of Go's state in goCalls; op the budget;
//	                   flags&1 a call through Function.prototype.call, &2 the
//	                   callee in CallCallee, &4 the receiver undefined, &8 the
//	                   callee written to the window's register 0
//	TailGenericViaFail op the site's Via, put back in CallCallee; l1 where the
//	                   call leaves
//	TailGenericRoot    l1 where the call leaves, l2 commit; i0 the operands
//	                   staged, i1 the call of Go's state in goCalls; op the
//	                   budget; flags&1 the receiver undefined
//	StringAddSite      v; l1 call, l2 done
//	StringAddRoutine   l0 stringAddStr
//	AddNumbers         v; l1 call, l2 done
//	RefClear           l0 refClear
//	NumberSite         v, site; l1 call, l2 done; i0 operand index; flags != 0 replace
//	PushMarked         v; l1 done; flags != 0 reload result
//	CellsTakeMarking   site; l1 done, l2 slow, l3 empty
//	CellsCloseMarking  site; l1 done, l2 empty
//	ClosureTakeMarking v, site; l1 done, l2 empty
//	GoLiveFail         v; l1 target stub
//	NumberRoutine      l0 numberStr
//	KeyFill            v; l1 yes, l2 no; i0 budget
//	ModStub            l1 done; op stub
//	ModGo              l1 done, l2 stub
//	RandomFill         l1 done
//	PowStub            l1 done; op stub
//	PowGo              l1 done, l2 stub
//	StringAbsent       l1 done, l2 stub
//	NumberGo           v; l1 done
//	IterClose          v; l1 closed, l2 stub
//	WindowHighWater    l1 back; i0 the window's slots; op its address's
//	                   register; r a scratch register
//
// "The budget" is the budget loop the path was added in (setBudget),
// which it runs with. The zero-length func field makes the type not
// comparable, so that the compiler makes no equality function for it.
type amd64Cold struct {
	_                  [0]func()
	kind               amd64ColdKind
	r                  amd64.Reg
	flags              uint8
	l0, l1, l2, l3, l4 amd64.Label
	i0, i1             int32
	op                 uint64
	v                  *ssa.Value
	add                *ssa.PropertyAdd
	b                  *ssa.Block
	site               *ssa.CallSite
}

// goFail is a call of Go's description, where it goes on (back), and
// where Go sends it if it does nothing (to).
type goFail struct {
	st       *abi.GoCallState
	back, to amd64.Label
}

// catchStub is the continuation of a call of Go at its state, whose throw
// the frame's handler takes, at label: the frame written as the state
// has it, what was thrown, in the call's keep cell keep, given to the
// handler's register reg, and the code going on at the handler's entry,
// the block to.
type catchStub struct {
	state     *ssa.FrameState
	label     amd64.Label
	keep, reg int
	to        *ssa.Block
}

type stub struct {
	key   stubKey
	label amd64.Label
}

// amd64ExitScalarClear is a slot whose pointer word exitScalars clears out
// of line.
type amd64ExitScalarClear struct {
	_           [0]func()
	clear, done amd64.Label
	slot        int
	word        amd64.Reg
	own         bool
}

// CompileAMD64 compiles f for amd64, given the VM's value encoding.
func CompileAMD64(f *ssa.Func, enc abi.Encoding) (*Code, error) {
	return compileAMD64(nil, f, enc, Settings())
}

// CompileAMD64With is CompileAMD64 with the switches opts, in place of
// the package's (Settings).
func CompileAMD64With(f *ssa.Func, enc abi.Encoding, opts Options) (*Code, error) {
	return compileAMD64(nil, f, enc, opts)
}

// amd64GPRs and amd64XMMs are the registers amd64's allocator assigns,
// never changed.
var (
	amd64GPRs = []int{int(amd64.RBX), int(amd64.R8), int(amd64.R9), int(amd64.R10),
		int(amd64.R12), int(amd64.R13), int(amd64.R15)}
	amd64XMMs = func() (xmms []int) {
		for r := amd64.XReg(2); r < xScratch2; r++ {
			xmms = append(xmms, int(r))
		}
		return xmms
	}()
)

var amd64Regs = registerFile{gprs: amd64GPRs, fprs: amd64XMMs, localAMD64: true}

func compileAMD64(w *Workspace, f *ssa.Func, enc abi.Encoding, opts Options) (*Code, error) {
	var c2Off []int
	for {
		code, off, err := compileAMD64Once(w, f, enc, opts, c2Off)
		if err != nil || len(off) == 0 {
			if code != nil {
				code.C2Refused = len(c2Off)
			}
			return code, err
		}
		// Loops the emission left or entered by a way that does not keep
		// their count, C2's or a register's (c2Check): emitted again,
		// polling in memory.
		c2Off = append(c2Off, off...)
	}
}

// compileAMD64Once is compileAMD64's compile, or the headers of the C2
// loops it must emit without C2 (c2Check).
func compileAMD64Once(w *Workspace, f *ssa.Func, enc abi.Encoding, opts Options, c2Off []int) (code *Code, off []int, err error) {
	var k *core
	defer func() {
		if v := recover(); v != nil {
			if e, ok := v.(*AllocationError); ok {
				panic(e)
			}
			if e, ok := v.(error); ok && errors.Is(e, ErrLayout) {
				// A word the frame's layout did not lay: the emitter's bug,
				// which the VM's tests fail on (ErrLayout).
				code, err = nil, fmt.Errorf("%w: %w", ErrUnsupported, e)
				return
			}
			if e, ok := v.(error); ok && errors.Is(e, ErrUnsupported) {
				code, err = nil, e
				return
			}
			code, err = nil, k.recovered(v)
		}
	}()
	k, err = prepare(w, f, enc, opts, amd64Regs)
	if err != nil {
		return nil, nil, err
	}
	var c *compiler
	if w != nil {
		c = &w.amd64.c
	} else {
		c = new(compiler)
	}
	*c = compiler{core: k, consts: enc.ConstWords(), budget: -1, c2St: -1, coldFrom: -1}
	k.c2Off = c2Off
	c.computeEntryClear(true)
	if opts.Annotate {
		c.ann = &annotation{}
	}
	c.stubAt = k.ints(2 * f.NumStates())
	if w != nil {
		g := &w.amd64
		if g.stubs == nil {
			g.stubs = map[stubKey]amd64.Label{}
		}
		g.a.Reset()
		clear(g.stubs)
		clear(g.budgetStubs)
		clear(g.budgetReal)
		c.a, c.stubs, c.budgetStubs, c.budgetReal, c.stubFor, c.cold, c.pool, c.poolTab = &g.a, g.stubs, g.budgetStubs, g.budgetReal, g.stubFor[:0], g.cold[:0], g.pool[:0], g.poolTab[:0]
		c.coldItems, c.coldKeeps, c.keeping = g.coldItems[:0], g.coldKeeps[:0], g.keeping[:0]
		c.coldBudget = g.coldBudget[:0]
		c.goFails, c.exits, c.conts = g.goFails[:0], g.exits[:0], g.conts[:0]
		c.labels = slices.Grow(g.labels[:0], numBlocks(f))[:numBlocks(f)]
		defer func() {
			g.labels, g.stubFor, g.cold, g.pool, g.poolTab, g.coldBudget = c.labels[:0], c.stubFor[:0], clearFuncs(c.cold), c.pool[:0], c.poolTab[:0], c.coldBudget[:0]
			// The cold items and keeps, cleared so that the workspace
			// keeps none of the compile's values alive; the budget
			// stubs' maps, which stubLabel makes at the first, kept
			// empty.
			clear(c.coldItems)
			clear(c.coldKeeps)
			clear(c.keeping[:cap(c.keeping)])
			clear(c.conts)
			g.coldItems, g.coldKeeps, g.keeping, g.conts = c.coldItems[:0], c.coldKeeps[:0], c.keeping[:0], c.conts[:0]
			if g.budgetStubs == nil {
				g.budgetStubs, g.budgetReal = c.budgetStubs, c.budgetReal
			}
			clear(g.budgetStubs)
			clear(g.budgetReal)
			// The calls' states and the exits' descriptions they point
			// to, which the code keeps, are not the workspace's to keep
			// alive; the calls' length is what the workspace counts as
			// used (scratchUsed).
			clear(c.goFails)
			g.goFails = c.goFails
			clear(c.exits)
			g.exits = c.exits[:0]
			if c.c2Bad != nil {
				g.c2Bad, g.c2Binds, g.c2Leaves, g.c2Jumps, g.c2Line, g.c2Rts = c.c2Bad[:0], c.c2Binds[:0], c.c2Leaves[:0], c.c2Jumps[:0], c.c2Line[:0], c.c2Rts[:0]
				g.c2StubAt, g.c2Wraps, g.c2WrapAt, g.c2Tags = c.c2StubAt[:0], c.c2Wraps[:0], c.c2WrapAt[:0], c.c2Tags[:0]
				g.c2Wants, g.c2CatchWants = c.c2Wants[:0], c.c2CatchWants[:0]
			}
		}()
	} else {
		c.a, c.stubs = &amd64.Asm{}, map[stubKey]amd64.Label{}
		c.labels = make([]amd64.Label, numBlocks(f))
	}
	c.a.PadJCC = c.enc.PadJCC
	c2Loops := 0
	if c2 := c.decideC2(); c2 || c.budgetChecks() {
		c.budgetsChecked = c.opts.CheckBudgets || verifyBudgets
		// Where each jump goes, checked once the code is emitted (c2Check).
		n := len(c.c2s) + len(c.budgets)
		if w != nil {
			g := &w.amd64
			c.c2Bad = slices.Grow(g.c2Bad[:0], n)[:n]
			clear(c.c2Bad)
			c.c2Binds, c.c2Leaves, c.c2Jumps, c.c2Line, c.c2Rts = g.c2Binds[:0], g.c2Leaves[:0], g.c2Jumps[:0], g.c2Line[:0], g.c2Rts[:0]
			c.c2StubAt, c.c2Wraps, c.c2WrapAt, c.c2Tags = g.c2StubAt[:0], g.c2Wraps[:0], g.c2WrapAt[:0], g.c2Tags[:0]
			c.c2Wants, c.c2CatchWants = g.c2Wants[:0], g.c2CatchWants[:0]
		} else {
			c.c2Bad = make([]bool, n)
		}
		for _, l := range c.c2s {
			if l.on {
				c2Loops++
			}
		}
	}
	var entries map[int]int
	if len(f.Entries) > 0 {
		entries = make(map[int]int, len(f.Entries))
	}
	for _, b := range c.order {
		c.labels[b.ID] = c.a.NewLabel()
	}
	callAt, resumeAt := -1, -1
	c.enteredAtSet = false
	c.bodyAtSet = false
	if c.enc.CallGo != 0 {
		c.reserveGoSlab(c.countMainGoStates())
	}
	emit := c.emitOrder()
	hasLoop := false
	for i, b := range emit {
		c.entered = nil
		if f.CallEntry && b == c.entryAt(0) && b.PC < 0 {
			// Go's entry at the start reads the frame's registers and
			// jumps past native callers' entry, which makes the frame,
			// those registers with it, and goes on at the start: a native
			// call reads them from the context no more, and Go's entry
			// takes a jump.
			c.a.Bind(c.labels[b.ID])
			if c.ann != nil {
				c.mark(fmt.Sprintf("b%d", b.ID))
			}
			for _, e := range f.Entries {
				if e.Block == b {
					entries[e.PC] = c.a.Len()
				}
			}
			start := c.a.NewLabel()
			c.a.Load(regLocals, regCtx, abi.OffLocals)
			c.a.Load(regStack, regCtx, abi.OffStack)
			c.a.Jmp(start)
			callAt = c.a.Len()
			c.mark("call entry")
			c.callEntry()
			c.a.Bind(start)
			c.clearSpillRefs(false)
			if c.hdrTailsSelf {
				// As startsLoop does for block loops: align the self-tail-call
				// target to a 64-byte op-cache line.
				c.a.Align(64)
				hasLoop = true
			}
			body := c.a.NewLabel()
			c.a.Bind(body)
			c.entered = b
			c.enteredAt, c.enteredAtSet = start, true
			c.bodyAt, c.bodyAtSet = body, true
		} else {
			if f.CallEntry && b == c.entryAt(0) {
				// Native callers' entry, which makes the frame and goes on
				// at the start.
				callAt = c.a.Len()
				c.mark("call entry")
				c.callEntry()
				if b.PC >= 0 {
					c.clearSpillRefs(false)
				}
			}
			if c.startsLoop(emit, i) {
				// A loop's code starts a 64-byte line, the op cache's: so
				// its lines are the same whatever comes before it in the
				// function, and its hot code is in as few as its length
				// allows. microbench's prop_write and array_length_read,
				// their loops main's to the instruction, were 4 to 5%
				// slower than main at every placement with their loops'
				// starts a few bytes on.
				c.a.Align(64)
				hasLoop = true
			}
			// Bound in its loop's context (c2Check).
			c.setBudget(c.blockCtx(b))
			c.a.Bind(c.labels[b.ID])
			if c.ann != nil {
				c.mark(fmt.Sprintf("b%d", b.ID))
			}
			if b.PC < 0 {
				for _, e := range f.Entries {
					if e.Block == b {
						entries[e.PC] = c.a.Len()
					}
				}
				c.clearSpillRefs(true)
			}
		}
		var next *ssa.Block
		if i+1 < len(emit) {
			next = emit[i+1]
		}
		c.block(b, next)
	}
	c.a.MarkPadJCCEnd(hasLoop)
	// The exits, each a description where they have one (TableExits):
	// room for one each reserved at once, a size hint, which the
	// descriptions not made leave unused.
	if c.opts.TableExits {
		c.reserveExitDescs(len(c.stubFor))
	}
	ws := c.c2SortWraps(0)
	for i := 0; i < len(c.stubFor); i++ {
		s := c.stubFor[i]
		c.c2WrapsFor(ws, s.label)
		c.a.Bind(s.label)
		c.mark("exit")
		c.exitTo(s.key.state, s.key.kind)
	}
	stubs, wraps := len(c.stubFor), len(c.c2Wraps)
	// The cold paths, in the order they were added, with room for their
	// calls' of Go states reserved (countColdGoStates).
	if nGo := c.countColdGoStates(); nGo > 0 {
		c.reserveGoSlab(nGo)
	}
	for i := 0; i < len(c.cold); i++ {
		c.markCold(i)
		c.coldPath(i)
	}
	c.tagCold()
	// The continuations of calls of Go at handlers (catchStub), the cold
	// code's among them.
	for _, k := range c.catches {
		c.a.Bind(k.label)
		c.mark("catch")
		c.catchTo(k)
	}
	// Cold code's guards' exits, their descriptions' room reserved as
	// the others' was.
	if c.opts.TableExits {
		c.reserveExitDescs(len(c.stubFor) - stubs)
	}
	ws = c.c2SortWraps(wraps)
	for i := stubs; i < len(c.stubFor); i++ {
		s := c.stubFor[i]
		c.c2WrapsFor(ws, s.label)
		c.a.Bind(s.label)
		c.mark("exit")
		c.exitTo(s.key.state, s.key.kind)
	}
	// The C2 loops' charges (c2Rt), which the cold code and its exits ask
	// for.
	c.c2Routines()
	// Last: cold code's exits may come here too.
	if c.tailUsed {
		c.a.Bind(c.tail)
		c.mark("routine tail")
		c.recordsTail()
	}
	if c.tableUsed {
		c.a.Bind(c.table)
		c.mark("routine table")
		c.tableExit()
	}
	if c.keepHdrUsed {
		c.a.Bind(c.keepHdr)
		c.mark("routine keep")
		c.keepRoutine()
	}
	if c.enterUsed {
		c.a.Bind(c.enter)
		c.mark("routine enter")
		c.enterExit()
	}
	lazyAt := -1
	if c.resumeUsed {
		resumeAt = c.a.Len()
		c.mark("routine resume")
		c.resumeCall()
		c.mark("routine lazy prefixes")
		if !c.lazyUsed {
			c.lazy, c.lazyUsed = c.a.NewLabel(), true
		}
		for _, k := range c.conts {
			c.callMarker(k.index, nil)
			c.a.Bind(k.lazy)
			c.a.Jmp(c.lazy)
		}
		lazyAt = c.a.Len()
		c.mark("routine lazy")
		c.a.Bind(c.lazy)
		c.lazyExit(abi.ExitLazy)
		if c.joinLeftUsed {
			c.mark("routine joinLeft")
			c.a.Bind(c.joinLeft)
			c.lazyExit(abi.ExitJoinLeft)
		}
	}
	tailAt := -1
	if c.f.TailEntry && c.f.CallEntry && c.entryAt(0) != nil {
		tailAt = c.a.Len()
		c.mark("routine tailEntry")
		c.tailEntry()
	}
	genAt := -1
	if c.f.GenEntry {
		genAt = c.a.Len()
		c.mark("routine genEntry")
		c.genEntry()
	}
	if c.genDoneUsed {
		c.a.Bind(c.genDone)
		c.mark("routine genDone")
		c.genFinish()
	}
	if c.appendingUsed {
		c.a.Bind(c.appending)
		c.mark("routine appending")
		c.appendingCall()
	}
	refStoring := c.refStoringUsed
	if refStoring {
		c.a.Bind(c.refStoring)
		c.mark("routine refStoring")
		c.refStoringCall()
	}
	if c.liveUsed {
		c.a.Bind(c.live)
		c.mark("routine live")
		c.liveCall(c.enc.CallGo)
	}
	if c.bigLiveUsed {
		// A call the leaf has given up (abi.GoCallState's BigOff) goes the
		// way any other does.
		c.a.Bind(c.bigLive)
		c.mark("routine bigLive")
		c.a.LoadU8(scratchB, scratchC, abi.OffGoCallBigOff)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondNE, c.live)
		c.liveCall(c.enc.BigFast)
	}
	if c.callingUsed {
		// Laid out just before saving, which it goes on to.
		c.a.Bind(c.calling)
		c.mark("routine calling")
		c.a.Store(regCtx, abi.OffGoState, scratchC)
		c.a.Store(regCtx, abi.OffGoSite, scratchA)
	}
	if c.savingUsed {
		c.a.Bind(c.saving)
		c.mark("routine saving")
		c.savingCall(false)
	}
	if c.stubSavingUsed {
		c.a.Bind(c.stubSaving)
		c.mark("routine stubSaving")
		c.savingCall(true)
	}
	if c.tailUsed {
		// Past every routine the code runs while the collector does not
		// mark, which it would otherwise move.
		c.a.Bind(c.tailMarked)
		c.mark("routine tail marking")
		c.recordsTailMarked()
	}
	if c.refStoringUsed && !refStoring {
		// Its stores' routine, where nothing before it stored so.
		c.a.Bind(c.refStoring)
		c.mark("routine refStoring")
		c.refStoringCall()
	}
	// Last: the code's own constants (movImm), past every instruction.
	text := c.a.Len()
	c.mark("constants")
	if len(c.pool) > 0 {
		// Each at a multiple of its eight bytes from the code's start,
		// which is placed at one: a load of one never spans two of the
		// cache's lines, as one past the text's end did wherever the
		// text's length put it.
		c.a.Align(8)
	}
	for _, k := range c.pool {
		c.a.Bind(k.label)
		c.a.Quad(k.v)
	}
	if c.c2Bad != nil {
		c.a.Binds, c.a.Leaves, c.a.JumpLog = nil, nil, nil
		if off := c.c2Check(); len(off) > 0 {
			return nil, off, nil
		}
	}
	c.lap(PhaseEmit)
	bytes, err := c.a.Finish()
	if err != nil {
		return nil, nil, err
	}
	for pc, at := range entries {
		// Where the jumps shortened before it moved it.
		entries[pc] = c.a.Moved(at)
	}
	if callAt >= 0 {
		callAt = c.a.Moved(callAt)
	}
	for _, g := range c.goFails {
		// Finish moved the labels where the code has them.
		g.st.Fail = int32(c.a.Offset(g.to) - c.a.Offset(g.back))
	}
	for _, g := range c.goCatches {
		g.st.Catch = int32(c.a.Offset(g.to) - c.a.Offset(g.back))
	}
	for _, k := range c.conts {
		k.st.Cont, k.st.Lazy = uint32(c.a.Offset(k.cont)), uint32(c.a.Offset(k.lazy))
	}
	if lazyAt >= 0 {
		lazyAt = c.a.Moved(lazyAt)
	}
	if resumeAt >= 0 {
		resumeAt = c.a.Moved(resumeAt)
	}
	if genAt >= 0 {
		genAt = c.a.Moved(genAt)
	}
	if tailAt >= 0 {
		tailAt = c.a.Moved(tailAt)
	}
	c.finishExits()
	marks, listing := c.finishMarks()
	// Finish's rounds, which may grow faster than the jumps.
	c.steps += c.a.Steps
	c.lap(PhaseEncode)
	if t := c.opts.Timing; t != nil {
		t.Compiles++
	}
	stubSnap := c.stubSavingUsed && len(c.usedRegs(c.gprs, false))+len(c.usedRegs(c.fprs, true)) > 2*(abi.MaxGoArgs-1)
	return &Code{Bytes: bytes, Entries: entries, CallEntry: callAt, Resume: resumeAt, Lazy: lazyAt, NoElements: c.noElements || c.f.NoElements, Cells: c.cells, Bindings: c.f.Bindings, Broken: c.broken, Inside: c.inside, InsideCases: c.insideCases, GenEntry: genAt, TailEntry: tailAt, Text: c.a.Moved(text), Exits: keptExits(c.exits, w != nil),
		Calls: c.calls, Frame: c.exitLayout(), Spills: c.spills, Snapshot: c.snapshotSlots(c.savingUsed || stubSnap), FramePast: c.pastStack(), EntryHomes: c.entryHomes(), GoCalls: c.goCalls, Marks: marks, Listing: listing, C2Loops: c2Loops, RegBudgets: c.regBudgets(), core: c.core}, nil, nil
}

// movImm sets dst to the word v: a load of the context's copy where v is
// one of its constants, four bytes where a 64-bit immediate takes ten, and
// otherwise the shortest move of the immediate.
func (c *compiler) movImm(dst amd64.Reg, v uint64) {
	if v>>32 != 0 && int64(v) != int64(int32(v)) {
		for i, w := range c.consts {
			if w == v {
				c.a.Load(dst, regCtx, abi.OffConsts+int32(i)*8)
				return
			}
		}
		// Any other, from the code's own constants, after its last
		// instruction: seven bytes, read through the data cache, where ten
		// bytes of instruction had filled the op cache -- a shape's or a
		// prototype's address in each guard, a tenth of the code's hottest
		// bytes, whose size decides how much of it the op cache holds.
		c.a.LoadLabel(dst, c.poolLabel(v))
		return
	}
	c.a.MovImm(dst, v)
}

// intToF64 is d = the integer in src, 64 bits if wide, else 32, as a
// double: cvtsi2sd, which writes d's low half alone, after an xorpd of d,
// a zeroing idiom the processor's renaming makes. Without it, every value
// conversion of a function waited for the one before, which wrote the
// same scratch register: the conversion of a loop's int32 for its exit's
// value, made at every turn, held up the next turn's conversion that its
// arithmetic waits for.
func (c *compiler) intToF64(d amd64.XReg, src amd64.Reg, wide bool) {
	c.a.SSEOp(amd64.XorPD, d, d)
	c.a.Cvtsi2sd(d, src, wide)
}

// constF64 makes the double whose bits are v in d: 0 by xorpd, any other
// loaded from the context's constants or the code's own (movImm).
func (c *compiler) constF64(d amd64.XReg, v uint64) {
	if v == 0 {
		c.a.SSEOp(amd64.XorPD, d, d)
		return
	}
	for i, w := range c.consts {
		if w == v {
			c.a.LoadSD(d, regCtx, abi.OffConsts+int32(i)*8)
			return
		}
	}
	c.a.LoadSDLabel(d, c.poolLabel(v))
}

// markingLoaded sets the flags for the collector's marking flag, the byte
// at r's address, loading it into r: a store's test of it, where calls
// and frames test the byte where it is (TestMem8). On Zen 2 the test of
// the byte in memory before each of a loop's global stores had the loop
// 6% slower (the micro-benchmark global_write, 2.54 -> 2.70 ns), where
// it made calls a few per cent faster.
func (c *compiler) markingLoaded(r amd64.Reg) {
	c.a.LoadU8(r, r, 0)
	c.a.Op(amd64.Test, r, r, false)
}

// poolLabel is where the code's own constant v is (movImm), made if it is
// not one yet.
func (c *compiler) poolLabel(v uint64) amd64.Label {
	if 2*(len(c.pool)+1) > len(c.poolTab) {
		// Twice the room, the constants placed again.
		n := max(64, 2*len(c.poolTab))
		if cap(c.poolTab) < n {
			c.poolTab = make([]int32, n)
		}
		c.poolTab = c.poolTab[:n]
		clear(c.poolTab)
		for i, k := range c.pool {
			h := poolHash(k.v, n)
			for c.poolTab[h] != 0 {
				h = (h + 1) & (n - 1)
			}
			c.poolTab[h] = int32(i + 1)
		}
	}
	n := len(c.poolTab)
	h := poolHash(v, n)
	for ; c.poolTab[h] != 0; h = (h + 1) & (n - 1) {
		if k := c.pool[c.poolTab[h]-1]; k.v == v {
			return k.label
		}
	}
	k := poolConst{v: v, label: c.a.NewLabel()}
	c.pool = append(c.pool, k)
	c.poolTab[h] = int32(len(c.pool))
	return k.label
}

// poolHash is where constant v is first looked for among n.
func poolHash(v uint64, n int) int {
	return int((v * 0x9E3779B97F4A7C15) >> 40 & uint64(n-1))
}

// cmpWord compares r with the word v, the flags as a compare with a
// register holding v sets them, in one instruction, which leaves no
// register holding v: v as an immediate where it is a 32-bit value
// sign-extended; else the context's copy, where it is one of its
// constants (four bytes); else the code's own (movImm), seven -- where a
// constant's load and a compare had taken seven or ten, a shape's guard
// among them, the code's most frequent.
func (c *compiler) cmpWord(r amd64.Reg, v uint64) {
	if int64(v) == int64(int32(v)) {
		c.a.OpImm(amd64.Cmp, r, int32(v), true)
		return
	}
	for i, w := range c.consts {
		if w == v {
			c.a.CmpMem(r, regCtx, abi.OffConsts+int32(i)*8, true)
			return
		}
	}
	c.a.CmpLabel(r, c.poolLabel(v))
}

// poolConst is a constant of a function's code, a word placed after its
// last instruction, at label (movImm).
type poolConst struct {
	v     uint64
	label amd64.Label
}

// storeImm stores the word v at [base + disp]: as an immediate, in one
// instruction, where it is a 32-bit value sign-extended -- a context's
// field, an exit's PC, a record's slot -- else through scratch, which
// holds v after; where an immediate does, scratch is as it was.
func (c *compiler) storeImm(base amd64.Reg, disp int32, v uint64, scratch amd64.Reg) {
	if int64(v) == int64(int32(v)) {
		c.a.StoreImm(base, disp, int32(v))
		return
	}
	c.movImm(scratch, v)
	c.a.Store(base, disp, scratch)
}

// lvr is the base register of the level's own words (core's lvo): the
// context's, which holds them today.
func (c *compiler) lvr() amd64.Reg { return regCtx }

// kvr is the base register of the frame's keep cells (keepDisp): the
// operands' register.
func (c *compiler) kvr() amd64.Reg { return regStack }

// ownBase is the base register of the level's own word w (ownDisp): its
// header's, the operands' register, where its code lays w, or its
// context's.
func (c *compiler) ownBase(w abi.LevelWord) amd64.Reg {
	if c.header[w] >= 0 {
		return c.kvr()
	}
	return c.lvr()
}

// ownDisp is the displacement from ownBase(w) of the level's own header
// word w, or, where its code lays no such word, of its context's word at
// off.
func (c *compiler) ownDisp(w abi.LevelWord, off int32) int32 {
	if c.header[w] >= 0 {
		return c.hvo(w)
	}
	return c.lvo(off)
}

// slotAddr is the base register and displacement of a frame slot's word.
// A captured binding's value is found through its cell, into scratch.
func (c *compiler) slotAddr(slot int, ref bool, scratch amd64.Reg) (amd64.Reg, int32) {
	off := c.enc.NumOffset
	if ref {
		off = c.enc.RefOffset
	}
	if h, ok := c.regHome(slot); ok {
		// A register's home, past the frame's values (layRegHomes).
		return regStack, int32(h)*c.enc.ValueSize + off
	}
	switch {
	case slot < c.f.FrameLocals:
		return regLocals, int32(slot)*c.enc.ValueSize + off
	case slot == c.f.ThisSlot:
		// A derived constructor's this binding, its header's.
		w := abi.LevelThisNum
		if ref {
			w = abi.LevelThis
		}
		return c.ownBase(w), c.ownDisp(w, abi.OffThis+off)
	case slot < c.f.Locals-c.f.Scratch:
		c.a.Load(scratch, c.kvr(), c.hvo(abi.LevelUpvalues))
		c.a.Load(scratch, scratch, int32(slot-c.f.FrameLocals)*8)
		c.a.Load(scratch, scratch, c.enc.UpvalueSlot)
		return scratch, off
	}
	// An operand's, or, below Locals, a register program's scratch slot
	// (ssa.Func's Scratch): the context's Stack is past those, which are
	// past the window.
	return regStack, int32(slot-c.f.Locals)*c.enc.ValueSize + off
}

// slotSource puts in dst a slot's source (ssa's origin.go): the address
// of its value -- a local's or an operand's in the frame, the receiver's in
// the context, a captured binding's in its cell.
func (c *compiler) slotSource(slot int, dst amd64.Reg) {
	base, disp := c.slotAddr(slot, false, dst)
	c.a.Lea(dst, base, disp-c.enc.NumOffset)
}

// cellWord returns the base and displacement of a word in cell. A local's
// address is a displacement from the window itself.
func (c *compiler) cellWord(cell *ssa.Value, off int32, scratch amd64.Reg) (amd64.Reg, int32) {
	if c.tableCell(cell) {
		l := c.locAt(cell)
		if l.reg >= 0 {
			return amd64.Reg(l.reg), int32(cell.Index)*c.enc.ValueSize + off
		}
		c.spillLoad(scratch, l.spill)
		return scratch, int32(cell.Index)*c.enc.ValueSize + off
	}
	if cell.Op == ssa.OpLocalCell {
		return regLocals, int32(cell.Index)*c.enc.ValueSize + off
	}
	return c.gpr(cell, scratch), off
}

// gpr returns a register holding v's word, loading a spilled or lazy value
// into scratch.
func (c *compiler) gpr(v *ssa.Value, scratch amd64.Reg) amd64.Reg {
	if c.tableCell(v) {
		base, off := c.cellWord(v, 0, scratch)
		c.a.Lea(scratch, base, off)
		return scratch
	}
	if c.isLazy(v) {
		c.materialize(v, scratch)
		return scratch
	}
	if k, ok := keepCellIndex(v); ok && !c.hasLoc[v.ID] {
		c.a.Lea(scratch, c.kvr(), c.keepDisp(k))
		return scratch
	}
	l, ok := c.loc(v)
	if !ok {
		panic(fmt.Sprintf("no location for %v (%v)", v, v.Op))
	}
	if l.reg >= 0 {
		return amd64.Reg(l.reg)
	}
	c.spillLoad(scratch, l.spill)
	return scratch
}

// xmm returns an SSE register holding v.
func (c *compiler) xmm(v *ssa.Value, scratch amd64.XReg) amd64.XReg {
	l, ok := c.loc(v)
	if !ok {
		panic(fmt.Sprintf("no location for %v (%v)", v, v.Op))
	}
	if l.reg >= 0 {
		return amd64.XReg(l.reg)
	}
	c.spillLoadSD(scratch, l.spill)
	return scratch
}

// gdst is the register v's word is made in: its own, or scratchA if it is
// spilled, which setG then stores.
func (c *compiler) gdst(v *ssa.Value) amd64.Reg {
	if l := c.locAt(v); l.reg >= 0 {
		return amd64.Reg(l.reg)
	}
	return scratchA
}

// xdst is the XMM register v's double is made in: its own, or xScratch0
// if it is spilled, which setX then stores.
func (c *compiler) xdst(v *ssa.Value) amd64.XReg {
	if l := c.locAt(v); l.reg >= 0 {
		return amd64.XReg(l.reg)
	}
	return xScratch0
}

// gprInto puts v's word in dst: moved, loaded from its spill slot, or
// made there if it is lazy.
func (c *compiler) gprInto(v *ssa.Value, dst amd64.Reg) {
	if c.tableCell(v) {
		c.gpr(v, dst)
		return
	}
	if c.isLazy(v) {
		c.materialize(v, dst)
		return
	}
	if k, ok := keepCellIndex(v); ok && !c.hasLoc[v.ID] {
		c.a.Lea(dst, c.kvr(), c.keepDisp(k))
		return
	}
	if l := c.locAt(v); l.reg >= 0 {
		if amd64.Reg(l.reg) != dst {
			c.a.MovRR(dst, amd64.Reg(l.reg))
		}
		return
	}
	c.spillLoad(dst, c.locAt(v).spill)
}

// setG stores src into v's location.
func (c *compiler) setG(v *ssa.Value, src amd64.Reg) {
	l := c.locAt(v)
	if l.reg >= 0 {
		if amd64.Reg(l.reg) != src {
			c.a.MovRR(amd64.Reg(l.reg), src)
		}
		return
	}
	if c.isLazy(v) {
		return // the guard ran, but its pointer is in its entry slot
	}
	c.spillStore(l.spill, src)
}

// setX stores src into v's location.
func (c *compiler) setX(v *ssa.Value, src amd64.XReg) {
	l := c.locAt(v)
	if l.reg >= 0 {
		if amd64.XReg(l.reg) != src {
			c.a.SSEOp(amd64.MovAPD, amd64.XReg(l.reg), src)
		}
		return
	}
	c.spillStoreSD(l.spill, src)
}

// A spill slot is the number word of a slot of the frame, past its values
// and its registers' homes, at a displacement from the operands' register
// (spillDisp).

// spillBase is the operands' register, held in SI through a loan of DX.
func (c *compiler) spillBase() amd64.Reg {
	if c.stackLent {
		return regLocals
	}
	return regStack
}

// spillLoad loads spill slot's word into dst.
func (c *compiler) spillLoad(dst amd64.Reg, slot int) {
	c.a.Load(dst, c.spillBase(), c.spillDisp(slot))
}

// spillStore stores src to spill slot, its number word, clearing its pointer
// word as well where clearSpillRefs did not clear the slot at entry.
func (c *compiler) spillStore(slot int, src amd64.Reg) {
	c.a.Store(c.spillBase(), c.spillDisp(slot), src)
	if !c.spillEntryClear(slot) {
		c.a.StoreImm(c.spillBase(), c.spillRefDisp(slot), 0)
	}
}

// spillLoadSD loads spill slot's double into dst.
func (c *compiler) spillLoadSD(dst amd64.XReg, slot int) {
	c.a.LoadSD(dst, c.spillBase(), c.spillDisp(slot))
}

// spillStoreSD stores src's double to spill slot, its number word, clearing
// its pointer word as well where clearSpillRefs did not clear it at entry.
func (c *compiler) spillStoreSD(slot int, src amd64.XReg) {
	c.a.StoreSD(c.spillBase(), c.spillDisp(slot), src)
	if !c.spillEntryClear(slot) {
		c.a.StoreImm(c.spillBase(), c.spillRefDisp(slot), 0)
	}
}

// clearSpillRefs clears, at an entry of the code -- its native callers',
// Go's, a tail call's -- the pointer words of the frame's entry-cleared
// spill slots (computeEntryClear), which no store of those slots writes,
// and of its header's slots that hold no pointer (layHeader), a long
// contiguous run of them by a loop (spillRefRun): past the operands' first,
// the operands' register's, or, where fromCtx, the context's (abi.Context's
// Stack) -- Go's entries alone, whose block loads the register after.
func (c *compiler) clearSpillRefs(fromCtx bool) {
	nClear := c.entryClearCount()
	var reflessBuf [abi.NumLevelWords]int32
	refless := c.headerReflessInto(&reflessBuf)
	if nClear == 0 && len(refless) == 0 {
		return
	}
	base := regStack
	if fromCtx {
		c.a.Load(scratchA, regCtx, abi.OffStack)
		base = scratchA
	}
	zeroReg := len(refless)+nClear >= 2
	if zeroReg {
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
	}
	for _, slot := range refless {
		disp := slot*c.enc.ValueSize + c.enc.RefOffset
		if zeroReg {
			c.a.Store(base, disp, scratchC)
		} else {
			c.a.StoreImm(base, disp, 0)
		}
	}
	if nClear == 0 {
		return
	}
	vs := c.enc.ValueSize
	clobberedA := false
	for i := 0; i < c.spills; {
		if !c.spillEntryClear(i) {
			i++
			continue
		}
		lo := i
		for i < c.spills && c.spillEntryClear(i) {
			i++
		}
		hi := i
		if clobberedA && fromCtx {
			c.a.Load(scratchA, regCtx, abi.OffStack)
			clobberedA = false
		}
		run := hi - lo
		if run <= spillRefRun {
			for s := lo; s < hi; s++ {
				if zeroReg {
					c.a.Store(base, c.spillRefDisp(s), scratchC)
				} else {
					c.a.StoreImm(base, c.spillRefDisp(s), 0)
				}
			}
			continue
		}
		rem := run & 3
		main := lo + run - rem
		loop := c.a.NewLabel()
		c.a.Lea(scratchB, base, c.spillRefDisp(main))
		c.a.Lea(scratchA, base, c.spillRefDisp(lo))
		clobberedA = true
		c.a.Bind(loop)
		c.a.Store(scratchA, 0, scratchC)
		c.a.Store(scratchA, vs, scratchC)
		c.a.Store(scratchA, 2*vs, scratchC)
		c.a.Store(scratchA, 3*vs, scratchC)
		c.a.OpImm(amd64.Add, scratchA, 4*vs, true)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		c.a.Jcc(amd64.CondB, loop)
		for s := main; s < hi; s++ {
			c.a.Store(scratchA, int32(s-main)*vs, scratchC)
		}
	}
}

// materialize computes a lazy value's word into dst.
func (c *compiler) materialize(v *ssa.Value, dst amd64.Reg) {
	switch v.Op {
	case ssa.OpToInt32:
		c.toInt32(v)
		if dst != scratchA {
			c.a.MovRR(dst, scratchA)
		}
	case ssa.OpBoxObject:
		c.movImm(dst, c.enc.Object)
	case ssa.OpConst:
		c.movImm(dst, c.constWord(v.Const))
	case ssa.OpConstSource:
		if v.Aux < 0 {
			c.movImm(dst, 0)
		} else {
			c.slotSource(v.Aux, dst)
		}
	case ssa.OpObjectOf, ssa.OpArrayOf, ssa.OpIndexedOf:
		base, off := c.slotAddr(v.Args[0].Aux, true, dst)
		c.a.Load(dst, base, off)
	case ssa.OpConstCell:
		c.movImm(dst, v.Const.Bits)
	case ssa.OpLocalCell:
		// The captured local's slot in the frame.
		c.a.Lea(dst, regLocals, int32(v.Index)*c.enc.ValueSize)
	case ssa.OpCallCell:
		c.a.Lea(dst, c.kvr(), c.keepDisp(v.Args[0].Index))
	case ssa.OpBoxF64:
		if x := i32Boxed(v); x != nil {
			// An int32's number, made of the int32 (core's i32Boxed).
			c.intToF64(xScratch1, c.gpr(x, dst), false)
			c.a.MovQFromX(dst, xScratch1)
			break
		}
		c.boxF64(c.xmm(v.Args[0], xScratch1), dst)
	case ssa.OpBoxBool:
		c.boxBool(c.gpr(v.Args[0], scratchB), dst)
	case ssa.OpConstI32:
		c.movImm(dst, v.Const.Bits)
	case ssa.OpLoadSlot:
		// A slot an entry loads for its unboxing alone (findLazy).
		base, disp := c.slotAddr(v.Aux, false, dst)
		c.a.Load(dst, base, disp)
	default:
		panic("materialize " + v.Op.String())
	}
}

// boxF64 puts x's bits in dst, with NaN canonical.
func (c *compiler) boxF64(x amd64.XReg, dst amd64.Reg) {
	done := c.a.NewLabel()
	c.a.MovQFromX(dst, x)
	c.a.SSEOp(amd64.UcomiSD, x, x)
	c.a.Jcc(amd64.CondNP, done)
	c.movImm(dst, c.enc.CanonicalNaN)
	c.a.Bind(done)
}

// boxBool puts the word for b (0 or 1) in dst. dst may be b.
func (c *compiler) boxBool(b, dst amd64.Reg) {
	tr, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Op(amd64.Test, b, b, false)
	c.a.Jcc(amd64.CondNE, tr)
	c.movImm(dst, c.enc.False)
	c.a.Jmp(done)
	c.a.Bind(tr)
	c.movImm(dst, c.enc.True)
	c.a.Bind(done)
}

// stubLabel returns the exit stub for a state and kind: found by the
// state's ID (stubAt), an exit to Go or a deoptimization, or else in a
// map, which a guard asked for the one it shares with others of its
// instruction had cost.
func (c *compiler) stubLabel(s *ssa.FrameState, kind uint64) amd64.Label {
	if c2LoopOf(c.budget) >= 0 {
		return c.c2Stub(s, kind)
	}
	if c.budget >= 0 {
		// In a loop that counts its budget in a register: the register
		// stored back, then the exit (budgetStub).
		k := budgetStub{s, kind, c.budget}
		if l, ok := c.budgetStubs[k]; ok {
			return l
		}
		b := c.budget
		c.setCtx(-1)
		real := c.stubLabel(s, kind)
		c.setCtx(b)
		l := c.a.NewLabel()
		if c.budgetStubs == nil {
			c.budgetStubs, c.budgetReal = map[budgetStub]amd64.Label{}, map[amd64.Label]amd64.Label{}
		}
		c.budgetStubs[k], c.budgetReal[l] = l, real
		reg := amd64.Reg(c.budgetReg(b))
		c.addCold(amd64Cold{kind: amd64ColdBudgetStub, r: reg, l0: l, l1: real})
		return l
	}
	i := -1
	switch kind {
	case abi.ExitHost:
		i = 2 * s.ID()
	case abi.ExitDeopt:
		i = 2*s.ID() + 1
	}
	if i >= 0 && i < len(c.stubAt) {
		if l := c.stubAt[i]; l != 0 {
			return amd64.Label(l - 1)
		}
	}
	k := stubKey{s, kind}
	if i < 0 || i >= len(c.stubAt) {
		if l, ok := c.stubs[k]; ok {
			return l
		}
	}
	l := c.a.NewLabel()
	if i >= 0 && i < len(c.stubAt) {
		c.stubAt[i] = int(l) + 1
	} else {
		c.stubs[k] = l
	}
	c.stubFor = append(c.stubFor, stub{k, l})
	return l
}

// budgetStore stores the back-edge budget a loop counts in register r
// back where Go reads it (abi.Context's BackEdges), and budgetLoad loads
// it there. Each uses scratchB.
func (c *compiler) budgetStore(r amd64.Reg) {
	c.a.Load(scratchB, regCtx, abi.OffBackEdges)
	c.a.Store(scratchB, 0, r)
}

func (c *compiler) budgetLoad(r amd64.Reg) {
	c.a.Load(r, regCtx, abi.OffBackEdges)
	c.a.Load(r, r, 0)
}

// The register is read from memory only at a loop's first back edge, not
// on the way in: on entry it is 0 (budgetStart), which says it holds
// nothing yet, and the first back edge, finding it -1, reads the budget
// and takes its turn from it (edge). budgetFlush stores it back where it
// holds the budget -- not 0 -- on the way out, and before a call of Go,
// after which it holds nothing again. A loop entered for no turn, as
// microbench's method_call's callee's is on every call, then touches no
// memory for its budget: the register's load on the way in and store on
// the way out had made method_call 6% slower.
func (c *compiler) budgetStart(r amd64.Reg) { c.a.Op(amd64.Xor, r, r, false) }

// budgetFlush's store is cold: a loop left after no turn goes straight on.
// The code past it has the budget stored back (setOut), the register's
// count Go's, for c2Check.
func (c *compiler) budgetFlush(r amd64.Reg) {
	store, back := c.a.NewLabel(), c.a.NewLabel()
	c.a.Op(amd64.Test, r, r, true)
	c.a.Jcc(amd64.CondNE, store)
	c.setOut(true)
	c.a.Bind(back)
	c.addCold(amd64Cold{kind: amd64ColdBudgetFlush, r: r, l0: store, l1: back})
}

// setBudget has the code emitted from here on be in budget loop b, or in
// none (-1): the cold paths appended until now go on in the loop they were
// appended in, whose register their stubs and calls of Go store back.
func (c *compiler) setBudget(b int) {
	if b >= 0 && c.budgetReg(b) < 0 {
		b = -1
	}
	if c.coldFrom >= 0 {
		// In a cold path (coldPath): what it appended so far goes on in
		// the context it was appended in.
		c.giveCold()
	}
	for len(c.coldBudget) < len(c.cold) {
		c.coldBudget = append(c.coldBudget, noBudget)
	}
	if old := c.budget; old != -1 {
		for i := c.budgetCold; i < len(c.cold); i++ {
			if c.coldBudget[i] == noBudget {
				c.coldBudget[i] = old
			}
		}
	}
	c.budget, c.budgetCold = b, len(c.cold)
	if c.c2Bad != nil {
		c.c2Mark()
	}
}

// encodeGuard is guard g, kept by a cold item of value v, as a label and
// flags, which decodeGuard turns back into g: 1 for v's own guard (its
// exit stub, made as the path runs), 2 and the label for a label's, 0
// for one that never jumps. Another value's guard is not encoded: it
// panics.
func encodeGuard(v *ssa.Value, g guardTo) (amd64.Label, uint8) {
	switch {
	case g.v != nil:
		if g.v != v {
			panic("mir: guard value mismatch")
		}
		return 0, 1
	case g.c != nil:
		return g.to, 2
	}
	return 0, 0
}

// decodeGuard is the guard encodeGuard encoded for v as l and the low
// two bits of flags.
func (c *compiler) decodeGuard(v *ssa.Value, l amd64.Label, flags uint8) guardTo {
	switch flags & 3 {
	case 1:
		return guardTo{c: c, v: v}
	case 2:
		return guardLabel(c, l)
	}
	return guardTo{}
}

// countColdGoStates is how many calls of Go's states (goState) the cold
// items of the kinds that make one each will make: only the size the
// cold paths' block of states is reserved at (reserveGoSlab). It may be
// short -- the closures and other kinds make states too, and the slab
// grows for them -- or over, where a kind makes none (no CallGo).
func (c *compiler) countColdGoStates() int {
	n := 0
	for i := range c.coldItems {
		switch c.coldItems[i].kind {
		case amd64ColdEntryPoll, amd64ColdEdgePoll, amd64ColdEdgePollBudget, amd64ColdC2Poll, amd64ColdPoolRefill, amd64ColdElemStoreSlow, amd64ColdElemWriteSlow, amd64ColdElemCellSlow, amd64ColdTypedStaleArray, amd64ColdCallGo, amd64ColdEqGo, amd64ColdLengthStale, amd64ColdStringUnitGo, amd64ColdPushGrow, amd64ColdStrictRope, amd64ColdTailPoll, amd64ColdStringAddSite, amd64ColdKeyFill, amd64ColdModGo, amd64ColdRandomFill, amd64ColdPowGo, amd64ColdStringAbsent, amd64ColdNumberGo, amd64ColdIterClose:
			n++
		case amd64ColdTailSelf:
			if c.coldItems[i].v.Key&ssa.TailWindow != 0 {
				n++
			}
		case amd64ColdNumberSite:
			if c.coldItems[i].flags != 0 {
				n++
			} else {
				n += 2
			}
		}
	}
	return n
}

// addCold appends cold path item: a nil entry in cold, which keeps its
// place among the closures (and its budget, setBudget), and the item in
// coldItems.
func (c *compiler) addCold(item amd64Cold) {
	c.cold = append(c.cold, nil)
	c.appendColdItem(item)
}

//go:noinline
func (c *compiler) appendColdItem(item amd64Cold) {
	c.coldItems = append(c.coldItems, item)
}

// runCold emits the i'th cold path: its closure, or, for a nil entry,
// the next cold item. Cold paths are emitted in cold's order, so the
// k-th nil entry is coldItems[k]. The item is copied and coldNext moved
// past it before it is emitted: a path it adds (addCold) is appended
// after it, in order, and may grow coldItems under it.
func (c *compiler) runCold(i int) {
	if fn := c.cold[i]; fn != nil {
		fn()
		return
	}
	it := c.coldItems[c.coldNext]
	c.coldNext++
	switch it.kind {
	case amd64ColdBudgetFlush:
		c.a.Bind(it.l0)
		c.budgetStore(it.r)
		c.setOut(true)
		c.a.Jmp(it.l1)
	case amd64ColdBudgetStub:
		c.a.Bind(it.l0)
		c.budgetFlush(it.r)
		c.a.Jmp(it.l1)
	case amd64ColdKeep:
		c.a.Bind(it.l0)
		for _, k := range c.coldKeeps[it.i0 : it.i0+it.i1] {
			c.keepStore(k, true)
		}
		c.a.Jmp(it.l1)
	case amd64ColdValueStore:
		c.a.Bind(it.l0)
		c.valueStore(it.i0)
		c.a.Jmp(it.l1)
	case amd64ColdPropMissBool:
		c.a.Bind(it.l0)
		c.movImm(scratchA, 1)
		c.setG(it.v, scratchA)
		c.a.Jmp(it.l1)
	case amd64ColdAddAlongMarking:
		c.a.Bind(it.l0)
		c.addAlongMarking(it.v, it.add, it.l1)
	case amd64ColdAddRoom:
		c.a.Bind(it.l0)
		c.addRoom(it.v, it.add, it.l2)
		c.a.Jmp(it.l1)
	case amd64ColdTypedStaleArray:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, c.gpr(it.v, scratchC))
		if it.flags != 0 {
			to := it.l2
			c.goSaving(uint64(ssa.GoTypedView), &to)
		} else {
			c.goSaving(uint64(ssa.GoTypedView), nil)
		}
		c.a.Jmp(it.l1)
		c.setCtx(saved)
	case amd64ColdTypedReadGeneric:
		c.a.Bind(it.l0)
		c.typedReadGeneric(it.v, it.l1, it.l2, it.l3, it.l4, xScratch0)
	case amd64ColdTypedWriteGeneric:
		c.a.Bind(it.l0)
		c.typedWriteGeneric(it.v, it.l1, it.l2, it.l3, it.flags != 0)
	case amd64ColdElemReadTyped:
		// Each of the typed read's cases ends at the inline read's join
		// with the double in v's register, as the inline read leaves it;
		// a spilled v's is stored from xScratch0 first.
		c.a.Bind(it.l0)
		d := c.xdst(it.v)
		if d != xScratch0 {
			c.typedRead(it.v, it.l1, false, d)
			break
		}
		fromTyped := c.a.NewLabel()
		c.typedRead(it.v, fromTyped, false, xScratch0)
		c.a.Bind(fromTyped)
		c.setX(it.v, xScratch0)
		c.a.Jmp(it.l1)
	case amd64ColdElemReadArray:
		guard := c.guardFor(it.v)
		c.a.Bind(it.l0)
		c.indexBounded(it.v.Args[1], guard)
		c.element(it.v.Args[0], guard)
		c.a.MovQToX(xScratch0, scratchB)
		c.a.Jmp(it.l1)
	case amd64ColdElemCellSlow:
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, c.gpr(it.v.Args[0], scratchC))
		c.keyBits(it.v.Args[1])
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
		stub := it.l2
		c.goSaving(uint64(ssa.GoElemCell), &stub)
		c.movImm(scratchA, c.enc.UndefinedCell)
		c.a.Jmp(it.l1)
	case amd64ColdElemWriteSlow:
		c.a.Bind(it.l0)
		stub := it.l2
		c.storageFree(it.v.Args[0], it.v.Args[3:], stub)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, c.gpr(it.v.Args[0], scratchC))
		c.keyBits(it.v.Args[1])
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
		c.a.MovQFromX(scratchA, c.xmm(it.v.Args[2], xScratch0))
		c.a.Store(regCtx, abi.OffGoArgs+2*size+c.enc.NumOffset, scratchA)
		// The site's cell, or 0, which Go learns in that the number went
		// over what is none (abi.TypedCellOver).
		c.movImm(scratchA, uint64(ssa.TypedCellOf(it.v)))
		c.a.Store(regCtx, abi.OffGoArgs+3*size+c.enc.RefOffset, scratchA)
		if it.v.Index != ssa.StoreFresh && c.f.ArrayProtos[0].Object != 0 && c.enc.ValueSize == 16 {
			c.goAppending(&stub)
		} else {
			c.goSaving(uint64(ssa.GoElemWrite)|uint64(it.v.Index&ssa.StoreFresh)<<abi.GoOpIndexShift, &stub)
		}
		c.a.Jmp(it.l1)
	case amd64ColdElemWriteArray:
		fail := guardLabel(c, it.l2)
		c.a.Bind(it.l0)
		c.indexBounded(it.v.Args[1], fail)
		c.a.TestMem8(c.gpr(it.v.Args[0], scratchC), c.enc.ObjectFlags, c.enc.FlagShared)
		fail.jump(amd64.CondNE)
		c.element(it.v.Args[0], fail)
		c.boxF64(c.xmm(it.v.Args[2], xScratch0), scratchB)
		c.a.Store(scratchA, c.enc.NumOffset, scratchB)
		c.a.Jmp(it.l1)
	case amd64ColdElemWriteTyped:
		c.a.Bind(it.l0)
		again := c.a.NewLabel()
		c.a.Bind(again)
		c.typedWrite(it.v, it.l1, it.l2, again, false, false)
	case amd64ColdElemStoreTyped:
		// A typed array's element: a number stored natively, converted
		// to its type, as OpElemWrite stores one.
		x := it.v.Args[2]
		c.a.Bind(it.l0)
		again := c.a.NewLabel()
		c.a.Bind(again)
		var tw amd64.Reg
		if remat(x) {
			c.materialize(x, scratchA)
			tw = scratchA
		} else {
			tw = c.gpr(x, scratchA)
		}
		c.cmpWord(tw, abi.NumberLimit)
		c.a.Jcc(amd64.CondAE, it.l2)
		c.a.MovQToX(xScratch2, tw)
		c.typedWrite(it.v, it.l1, it.l2, again, true, false)
	case amd64ColdElemStoreSlow:
		// Any other store Go makes if it can (ssa.GoElemStore): the array,
		// the key and the value's words in the context's GoArgs.
		v := it.v
		x := v.Args[2]
		stub := it.l2
		c.a.Bind(it.l0)
		c.storageFree(v.Args[0], v.Args[3:], stub)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, c.gpr(v.Args[0], scratchC))
		c.keyBits(v.Args[1])
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
		var w amd64.Reg
		if remat(x) {
			c.materialize(x, scratchA)
			w = scratchA
		} else {
			w = c.gpr(x, scratchA)
		}
		c.a.Store(regCtx, abi.OffGoArgs+2*size+c.enc.NumOffset, w)
		number, have := c.a.NewLabel(), c.a.NewLabel()
		if x.Shadow != nil || c.origin.At(x) >= 0 {
			c.cmpWord(w, abi.NumberLimit)
			c.a.Jcc(amd64.CondB, number)
		}
		c.pointerWord(x, w)
		c.a.Jmp(have)
		c.a.Bind(number)
		c.movImm(scratchB, 0)
		c.a.Bind(have)
		c.a.Store(regCtx, abi.OffGoArgs+2*size+c.enc.RefOffset, scratchB)
		// The site's cell, or 0, which Go sets the bit of a BigInt typed
		// array's element type in (ssa.GoElemStore).
		c.movImm(scratchA, uint64(ssa.TypedCellOf(v)))
		c.a.Store(regCtx, abi.OffGoArgs+3*size+c.enc.RefOffset, scratchA)
		c.goSaving(uint64(ssa.GoElemStore)|uint64(v.Index&ssa.StoreFresh)<<abi.GoOpIndexShift, &stub)
		c.a.Jmp(it.l1)
	case amd64ColdStoreCellEnd:
		array, checks := it.v.Args[0], it.v.Args[3:]
		fail := guardLabel(c, it.l2)
		c.a.Bind(it.l0)
		fail.jump(amd64.CondNE)
		c.a.Load(scratchB, c.gpr(array, scratchC), c.enc.ObjectElems+16)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		fail.jump(amd64.CondAE)
		c.a.MovQToX(xScratch0, scratchA)
		c.arrayGuards(c.gpr(array, scratchC), c.f.ArrayProtos, fail)
		c.a.MovQFromX(scratchA, xScratch0)
		p := c.gpr(array, scratchC)
		if len(checks) != 0 {
			// The cell first, which the checks compare, the index kept in
			// xScratch0.
			c.a.Load(scratchB, p, c.enc.ObjectElems)
			c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
			c.a.Op(amd64.Add, scratchA, scratchB, true)
			c.cellChecks(checks, it.l3)
			c.a.MovQFromX(scratchB, xScratch0)
			c.a.OpImm(amd64.Add, scratchB, 1, true)
			c.a.Store(c.gpr(array, scratchC), c.enc.ObjectElems+8, scratchB)
			c.a.Jmp(it.l1)
			return
		}
		c.a.MovRR(scratchB, scratchA)
		c.a.OpImm(amd64.Add, scratchB, 1, true)
		c.a.Store(p, c.enc.ObjectElems+8, scratchB)
		c.a.Load(scratchB, p, c.enc.ObjectElems)
		c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.a.Jmp(it.l1)
	case amd64ColdStoreCellHole:
		fail := guardLabel(c, it.l2)
		c.a.Bind(it.l0)
		c.a.MovQToX(xScratch0, scratchA)
		c.arrayGuards(c.gpr(it.v.Args[0], scratchC), c.f.ArrayProtos, fail)
		c.a.MovQFromX(scratchA, xScratch0)
		c.a.Jmp(it.l1)
	case amd64ColdWindowHighWater:
		// A generic call's window past its callee's parameters
		// (genWindowSetup): the high water raised past it.
		locals, t := amd64.Reg(it.op), it.r
		c.a.Bind(it.l0)
		c.a.Load(t, regCtx, abi.OffStackBase)
		c.a.MovRR(scratchA, locals)
		c.a.Op(amd64.Sub, scratchA, t, true)
		c.a.ShiftImm(amd64.Shr, scratchA, 4, true)
		c.a.OpImm(amd64.Add, scratchA, it.i0, true)
		kept := c.a.NewLabel()
		c.a.Load(t, regCtx, abi.OffStackHigh)
		c.a.CmpMem(scratchA, t, 0, true)
		c.a.Jcc(amd64.CondBE, kept)
		c.a.Store(t, 0, scratchA)
		c.a.Bind(kept)
		c.a.Jmp(it.l1)
	case amd64ColdCallEntryRaise:
		const at, top = amd64.R9, amd64.R10
		c.a.Bind(it.l0)
		kept := c.a.NewLabel()
		c.a.Load(at, regCtx, abi.OffStackHigh)
		c.a.CmpMem(top, at, 0, true)
		c.a.Jcc(amd64.CondBE, kept)
		c.a.Store(at, 0, top)
		c.a.Bind(kept)
		c.a.Load(at, at, 0)
		c.a.Store(regCtx, abi.OffHighSeen, at)
		c.a.Jmp(it.l1)
	case amd64ColdEntryPoll:
		state := it.v.State
		c.a.Bind(it.l0)
		if c.enc.CallGo != 0 {
			stub := c.stubLabel(state, abi.ExitPoll)
			c.goSaving(uint64(ssa.GoPoll), &stub)
			c.a.Jmp(it.l1)
			return
		}
		c.exitTo(state, abi.ExitPoll)
	case amd64ColdEdgePollBudget:
		// Entered in the loop's context, left for Go's once the budget
		// is stored, and back in it at the header (c2Check).
		saved := c.budget
		r, to := it.r, it.b
		header := to.Header
		c.a.Bind(it.l0)
		// -1: the register held nothing (budgetStart): the budget
		// read, this turn taken from it.
		exhausted := c.a.NewLabel()
		c.a.OpImm(amd64.Cmp, r, -1, true)
		c.a.Jcc(amd64.CondNE, exhausted)
		c.budgetLoad(r)
		c.a.OpImm(amd64.Sub, r, 1, true)
		c.a.Jcc(amd64.CondG, it.l1)
		c.a.Bind(exhausted)
		c.budgetStore(r)
		c.setCtx(-1)
		if c.enc.CallGo != 0 {
			stub := c.stubLabel(header, abi.ExitPoll)
			c.goCalling(c.pollState(to, uint8(regLocals), uint8(regStack)), &stub)
			c.budgetLoad(r)
			c.setCtx(saved)
			c.a.Jmp(c.labels[to.ID])
			return
		}
		c.exitTo(header, abi.ExitPoll)
		c.setCtx(saved)
	case amd64ColdEdgePoll:
		to := it.b
		header := to.Header
		c.a.Bind(it.l0)
		if c.enc.CallGo != 0 {
			// Go gives the loop another budget (ssa.GoPoll): a native
			// callee's poll had left native code, and Go finished every
			// level of its callers.
			stub := c.stubLabel(header, abi.ExitPoll)
			c.goCalling(c.pollState(to, uint8(regLocals), uint8(regStack)), &stub)
			c.a.Jmp(it.l1)
			return
		}
		// The phis hold the header's values now; the state names them,
		// or values live across the loop.
		c.exitTo(header, abi.ExitPoll)
	case amd64ColdLeafFail:
		c.refused()
		c.a.Bind(it.l0)
		c.leafRestore(it.v, true)
		c.a.Jmp(it.l1)
	case amd64ColdMarkingTake:
		c.a.Bind(it.l0)
		if it.site.Literal && it.site.Argc != 0 || it.site.Alloc && it.site.Argc >= 2 {
			c.arrayElements(it.v, it.site, true)
		}
		c.poolTakeMarking(it.v, it.site)
		c.a.Jmp(it.l1)
	case amd64ColdPoolRefill:
		c.a.Bind(it.l0)
		c.storeImm(regCtx, abi.OffGoArgs+c.enc.RefOffset, it.op, scratchA)
		c.callGo(it.v, uint64(ssa.GoRefill), 0)
		c.a.Load(scratchB, regCtx, abi.OffGoStatus)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		slow := it.l1
		if it.flags != 0 {
			slow = c.stubLabel(it.v.State, exitKind(it.v.Aux))
		}
		c.a.Jcc(amd64.CondNE, slow)
		c.a.Jmp(it.l2)
	case amd64ColdToInt32:
		zero, positive := c.a.NewLabel(), c.a.NewLabel()
		c.a.Bind(it.l0)
		c.a.MovQFromX(scratchA, c.xmm(it.v, xScratch0))
		// e = exponent; NaN and the infinities give 0.
		c.a.MovRR(scratchC, scratchA)
		c.a.ShiftImm(amd64.Shr, scratchC, 52, true)
		c.a.OpImm(amd64.And, scratchC, 0x7FF, false)
		c.a.OpImm(amd64.Cmp, scratchC, 0x7FF, false)
		c.a.Jcc(amd64.CondE, zero)
		// |x| >= 2^63 here, so e = exponent - 1075 >= 11, and the low 32
		// bits of the integer are the significand's low bits shifted by e,
		// zero once e >= 32; the implicit leading bit lands past bit 62.
		c.a.OpImm(amd64.Sub, scratchC, 1075, false)
		c.a.OpImm(amd64.Cmp, scratchC, 32, false)
		c.a.Jcc(amd64.CondAE, zero)
		c.a.MovRR(scratchB, scratchA) // the sign is bit 63
		c.a.ShiftImm(amd64.Shl, scratchA, 12, true)
		c.a.ShiftImm(amd64.Shr, scratchA, 12, true)
		c.a.ShiftCL(amd64.Shl, scratchA, true)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondNS, positive)
		c.a.MovRR32(scratchC, scratchA)
		c.a.Op(amd64.Xor, scratchA, scratchA, false)
		c.a.Op(amd64.Sub, scratchA, scratchC, false)
		c.a.Bind(positive)
		c.a.Jmp(it.l1)
		c.a.Bind(zero)
		c.a.Op(amd64.Xor, scratchA, scratchA, false)
		c.a.Jmp(it.l1)
	case amd64ColdCallGo:
		guard := c.decodeGuard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		c.frameCallOut(it.v)
		if windowGoCall(it.v, it.site) {
			c.goCallWindow(it.v, it.op, guard, true, 0)
		} else {
			c.goCallOp(it.v, it.op, guard, true)
		}
		c.a.Jmp(it.l1)
	case amd64ColdGoRestore:
		c.refused()
		c.a.Bind(it.l0)
		c.goRestoreSaves(it.v, it.flags&1 != 0, true)
		c.a.Jmp(it.l1)
	case amd64ColdC2Poll:
		c.c2Cold(&it)
	case amd64ColdHolderMega:
		guard := c.decodeGuard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		c.mega(it.v, guard, it.l1)
	case amd64ColdHolderScan:
		guard := c.decodeGuard(it.v, it.l3, it.flags)
		c.a.Bind(it.l0)
		c.scan(it.v, guard, it.l1, it.l2)
	case amd64ColdLengthTyped:
		// A typed array's, its length in elements, where its view is in its
		// buffer, as an element read finds it (typedElement).
		v := it.v
		guard := c.decodeGuard(v, it.l3, it.flags)
		c.a.Bind(it.l0)
		if v.Index&ssa.LengthOfFunction != 0 && c.enc.FuncName != 0 {
			c.functionLength(it.l1, it.l2, guard)
		}
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassTypedArray), false)
		if v.Index&ssa.LengthOfObject == 0 && v.IC != nil && len(v.IC.Cases) != 0 && c.enc.ClassArguments != 0 {
			// Or an arguments object's, where the site has met one
			// (ssa.ArgumentsFeedback): its own data property in the shapes
			// of its cases, a number.
			args := c.a.NewLabel()
			c.a.Jcc(amd64.CondNE, args)
			c.addCold(amd64Cold{kind: amd64ColdLengthArgs, v: v, l0: args, l1: it.l2, l2: it.l3, flags: it.flags})
		} else {
			guard.jump(amd64.CondNE)
		}
		if c.enc.TypedEpoch == 0 {
			guard.jump(amd64.CondE)
			return
		}
		retry, stale := c.a.NewLabel(), c.a.NewLabel()
		c.a.Bind(retry)
		c.a.Load(scratchB, scratchC, c.enc.ObjectExt+c.enc.ObjectData+8)
		c.typedView(scratchB, scratchA, stale, guard)
		// Where the copy's is no length to give -- a view detached or out
		// of its buffer, one another agent may grow -- Go's.
		c.a.TestMem8(scratchB, c.enc.TypedKind+2, 1)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchC, scratchB, c.enc.TypedLength)
		c.a.Jmp(it.l1)
		if c.enc.CallGo != 0 {
			// Where the view's copy is stale, Go makes it anew
			// (ssa.GoTypedView), as for typedElement, and the code reads
			// it again at retry.
			c.addCold(amd64Cold{kind: amd64ColdLengthStale, v: v, l0: stale, l1: retry, l2: it.l3, i0: int32(c.budget), flags: it.flags})
		}
	case amd64ColdLengthStale:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchC)
		guard := c.decodeGuard(it.v, it.l2, it.flags)
		if to, ok := guard.label(); ok {
			c.goSaving(uint64(ssa.GoTypedView), &to)
		} else {
			c.goSaving(uint64(ssa.GoTypedView), nil)
		}
		// The typed array again, which Go leaves where it was.
		c.a.Load(scratchC, regCtx, abi.OffGoArgs+c.enc.RefOffset)
		c.a.Jmp(it.l1)
		c.setCtx(saved)
	case amd64ColdThreeByteUnit:
		c.a.Bind(it.l0)
		stringunit.AMD64(c.a, scratchC, scratchA, scratchB, c.enc.StringData, c.enc.StringLength, it.l2)
		c.a.Jmp(it.l1)
	case amd64ColdStringUnitGo:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		if stub := c.enc.GoStubs[abi.GoStubCharCode]; stub != 0 && len(c.usedRegs(c.gprs, false))+len(c.usedRegs(c.fprs, true)) <= 2*(abi.MaxGoArgs-1) {
			slot := abi.OffGoArgs + int32(abi.MaxGoArgs-1)*size
			c.a.Store(regCtx, slot+c.enc.RefOffset, scratchC)
			c.a.Store(regCtx, slot+c.enc.NumOffset, scratchA)
			c.mathStubSaving(stub)
			c.a.Load(scratchA, regCtx, slot+c.enc.NumOffset)
		} else {
			c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchC)
			c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
			c.goSaving(uint64(ssa.GoCharCode), nil)
			c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.NumOffset)
		}
		c.a.Jmp(it.l1)
		c.setCtx(saved)
	case amd64ColdPopMarked:
		c.a.Bind(it.l0)
		c.a.OpImm(amd64.Add, scratchA, c.enc.RefOffset, true)
		c.movImm(scratchC, 0)
		c.refStore()
		c.a.Load(scratchB, c.kvr(), c.keepDisp(int(it.i0))+c.enc.NumOffset)
		c.a.Jmp(it.l1)
	case amd64ColdPopEmpty:
		// An empty array's pop: undefined, its length 0 as it was.
		c.a.Bind(it.l0)
		at := c.keepDisp(int(it.i0))
		c.storeImm(c.kvr(), at+c.enc.RefOffset, 0, scratchC)
		c.movImm(scratchB, c.enc.Undefined)
		c.a.Store(c.kvr(), at+c.enc.NumOffset, scratchB)
		c.a.Jmp(it.l1)
	case amd64ColdLengthArgs:
		guard := c.decodeGuard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		c.argumentsLength(it.v, it.l1, guard)
	case amd64ColdEqGo:
		v := it.v
		stub := it.l1
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.goArg(v, abi.OffGoArgs, v.Args[0])
		c.goArg(v, abi.OffGoArgs+size, v.Args[1])
		c.goSaving(uint64(ssa.GoEqual)|uint64(v.Index&1)<<abi.GoOpIndexShift, &stub)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondNE, it.l2)
		c.a.Jmp(it.l3)
	case amd64ColdEqStringUnits:
		c.a.Bind(it.l0)
		c.a.Load(scratchA, scratchA, c.enc.StringLength)
		c.a.Load(scratchB, scratchC, c.enc.StringLength)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		c.a.Jcc(amd64.CondNE, it.l3)
		c.stringBytes(it.l1, it.l2, it.l3)
	case amd64ColdEqNotString:
		c.a.Bind(it.l0)
		wx := c.gpr(it.v.Args[0], scratchA)
		// A loop's step's answer compared with the uninitialized value, a
		// cursor done (ssa's iterStep), is one word too.
		for _, w := range [3]uint64{c.enc.True, c.enc.False, c.enc.Uninitialized} {
			c.cmpWord(wx, w)
			c.a.Jcc(amd64.CondE, it.l2)
		}
		c.a.Jmp(it.l1)
	case amd64ColdEqLoose:
		v := it.v
		x, y := v.Args[0], v.Args[1]
		exit, yes, no := it.l1, it.l2, it.l3
		guard := c.decodeGuard(v, it.l4, it.flags)
		c.a.Bind(it.l0)
		wx, wy := c.gpr(x, scratchA), c.gpr(y, scratchB)
		xNullish, yNullish := c.a.NewLabel(), c.a.NewLabel()
		for _, w := range [2]uint64{c.enc.Null, c.enc.Undefined} {
			c.movImm(scratchC, w)
			c.a.Op(amd64.Cmp, wx, scratchC, true)
			c.a.Jcc(amd64.CondE, xNullish)
			c.a.Op(amd64.Cmp, wy, scratchC, true)
			c.a.Jcc(amd64.CondE, yNullish)
		}
		xBool := c.a.NewLabel()
		for _, w := range [2]uint64{c.enc.True, c.enc.False} {
			c.cmpWord(wx, w)
			c.a.Jcc(amd64.CondE, xBool)
		}
		c.a.Jmp(exit)
		// x a boolean, and y the other boolean -- the words differ --
		// or what converts.
		c.a.Bind(xBool)
		for _, w := range [2]uint64{c.enc.True, c.enc.False} {
			c.cmpWord(wy, w)
			c.a.Jcc(amd64.CondE, no)
		}
		c.a.Jmp(exit)
		// One is null or undefined, the other of another word.
		for _, k := range [2]struct {
			at    amd64.Label
			other *ssa.Value
			w     amd64.Reg
		}{{xNullish, y, wy}, {yNullish, x, wx}} {
			c.a.Bind(k.at)
			for _, w := range [2]uint64{c.enc.Null, c.enc.Undefined} {
				c.cmpWord(k.w, w)
				c.a.Jcc(amd64.CondE, yes)
			}
			c.cmpWord(k.w, c.enc.Object)
			c.a.Jcc(amd64.CondNE, no)
			if c.knownReference(v, k.other, guard) {
				c.a.LoadU8(scratchC, scratchC, c.enc.ObjectFlags)
				c.a.OpImm(amd64.And, scratchC, int32(c.enc.FlagHTMLDDA), false)
				c.a.Jcc(amd64.CondNE, yes)
			}
			c.a.Jmp(no)
		}
	case amd64ColdPushGrow:
		c.a.Bind(it.l0)
		c.pushGrow(it.v, it.site)
		c.a.Jmp(it.l1)
	case amd64ColdCallKeepMarked:
		// The number word first, read back after: refStore keeps no
		// scratch register.
		at := c.keepDisp(int(it.i0))
		c.a.Bind(it.l0)
		c.a.Store(c.kvr(), at+c.enc.NumOffset, retNum)
		c.a.Lea(scratchA, c.kvr(), at+c.enc.RefOffset)
		c.refStore()
		if it.flags != 0 {
			c.a.Load(scratchA, c.kvr(), at+c.enc.NumOffset)
			c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis+c.enc.NumOffset), scratchA)
			c.a.Load(scratchC, c.kvr(), at+c.enc.RefOffset)
			c.a.Lea(scratchA, c.ownBase(abi.LevelThis), c.ownDisp(abi.LevelThis, abi.OffThis+c.enc.RefOffset))
			c.refStore()
		}
		c.a.Load(retNum, c.kvr(), at+c.enc.NumOffset)
		c.a.Jmp(it.l1)
	case amd64ColdTruthOther:
		// Undefined; a BigInt, true unless it is zero, which is held in its
		// value, in the int64 range's encoding, its high bits' word
		// ShortBigHigh, as a loop's bit test, if (e & 1n), meets it; and a
		// string, true unless it is empty; and a symbol, true, which had
		// deoptimized at every test. The uninitialized marker is not
		// decided here.
		v := it.v
		yes, no := it.l1, it.l2
		guard := c.decodeGuard(v, it.l3, it.flags)
		c.a.Bind(it.l0)
		r := c.gpr(v.Args[0], scratchB)
		c.cmpWord(r, c.enc.Undefined)
		c.a.Jcc(amd64.CondE, no)
		if c.enc.HeapBigTag != 0 {
			notBig := c.a.NewLabel()
			c.cmpWord(r, c.enc.HeapBigTag)
			c.a.Jcc(amd64.CondE, yes)
			c.movImm(scratchA, c.enc.ShortBigWideTag)
			c.a.Op(amd64.Cmp, r, scratchA, true)
			c.a.Jcc(amd64.CondB, notBig)
			c.cmpWord(r, c.enc.ShortBigTag)
			c.a.Jcc(amd64.CondNE, yes)
			if c.knownReference(v, v.Args[0], guard) {
				c.cmpWord(scratchC, c.enc.ShortBigHigh)
				c.a.Jcc(amd64.CondE, no)
				c.a.Jmp(yes)
			}
			c.a.Bind(notBig)
		}
		if c.enc.Symbol != 0 {
			c.cmpWord(r, c.enc.Symbol)
			c.a.Jcc(amd64.CondE, yes)
		}
		c.cmpWord(r, c.enc.String)
		guard.jump(amd64.CondNE)
		if c.knownReference(v, v.Args[0], guard) {
			c.a.Load(scratchA, scratchC, c.enc.StringLength)
			c.a.Op(amd64.Test, scratchA, scratchA, true)
			c.a.Jcc(amd64.CondNE, yes)
			c.a.Jmp(no)
		}
	case amd64ColdPropNone:
		c.a.Bind(it.l0)
		c.movImm(scratchA, 0)
		c.a.Jmp(it.l1)
	case amd64ColdPropPrim:
		c.a.Bind(it.l0)
		v := it.v
		w := c.gpr(v.Args[1], scratchB)
		got, notStr, notNum, isBool := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
		if v.Key != c.enc.LengthKey {
			c.cmpWord(w, c.enc.String)
			c.a.Jcc(amd64.CondNE, notStr)
			c.a.Load(scratchA, regCtx, abi.OffHost)
			c.a.Load(scratchA, scratchA, c.enc.HostRealm)
			c.a.Load(scratchA, scratchA, c.enc.RealmProtoStr)
			c.a.Jmp(got)
			c.a.Bind(notStr)
		}
		c.cmpWord(w, abi.NumberLimit)
		c.a.Jcc(amd64.CondAE, notNum)
		c.a.Load(scratchA, regCtx, abi.OffHost)
		c.a.Load(scratchA, scratchA, c.enc.HostRealm)
		c.a.Load(scratchA, scratchA, c.enc.RealmProtoNum)
		c.a.Jmp(got)
		c.a.Bind(notNum)
		c.cmpWord(w, c.enc.True)
		c.a.Jcc(amd64.CondE, isBool)
		c.cmpWord(w, c.enc.False)
		c.a.Jcc(amd64.CondNE, it.l2)
		c.a.Bind(isBool)
		c.a.Load(scratchA, regCtx, abi.OffHost)
		c.a.Load(scratchA, scratchA, c.enc.HostRealm)
		c.a.Load(scratchA, scratchA, c.enc.RealmProtoBool)
		c.a.Bind(got)
		back := c.a.NewLabel()
		c.a.StoreImm(regCtx, abi.OffProbeKey, int32(v.Key))
		c.a.StoreImm(regCtx, abi.OffProbeHash, int32(abi.MegaKeyHash(uint32(v.Key))))
		c.a.LeaLabel(scratchC, back)
		c.a.Store(regCtx, abi.OffProbeBack, scratchC)
		c.a.Jmp(c.probe[0])
		c.a.Bind(back)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondE, it.l2)
		c.a.Jmp(it.l1)
	case amd64ColdBranchEdge:
		c.a.Bind(it.l0)
		// Only what the edge appends is its (setBudget).
		c.budgetCold = len(c.cold)
		c.edge(it.b, it.b.Succs[it.i0], nil)
	case amd64ColdMegaProbe:
		c.a.Align(64)
		c.a.Bind(c.probe[it.i0])
		c.megaProbe(it.i0 == 1)
	case amd64ColdStoreByFlag:
		c.a.Bind(it.l0)
		c.ptrStore(true)
		c.a.Jmp(it.l1)
	case amd64ColdPoolShade:
		c.a.Bind(it.l0)
		empty := c.a.NewLabel()
		c.movImm(scratchA, it.op)
		c.a.Load(scratchB, scratchA, abi.OffPoolCount)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondE, empty)
		c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.a.Lea(scratchA, scratchA, abi.OffPoolObjects-8)
		c.a.Load(scratchC, scratchA, 0)
		c.refStore()
		c.a.Bind(empty)
		c.a.Jmp(it.l1)
	case amd64ColdWindowLeft:
		c.a.Bind(it.l0)
		c.windowLeftRaise(it.i0)
		c.a.Jmp(it.l1)
	case amd64ColdLinkTo:
		c.a.Bind(it.l0)
		c.windowLeftRaise(it.i0)
		c.a.CmpMemImm8(regCtx, abi.OffRegion, 0)
		c.a.Jcc(amd64.CondE, it.l1)
		if it.flags != 0 {
			c.a.MovQFromX(scratchC, xScratch2)
			if it.site == nil || it.site.ByCode != 0 {
				c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			} else {
				c.movImm(scratchA, uint64(it.site.Callee))
			}
			c.a.Store(scratchC, c.enc.RefOffset, scratchA)
			c.storeImm(scratchC, c.enc.NumOffset, c.enc.Object, scratchA)
		}
		c.frameOut()
		c.a.Load(scratchB, regCtx, abi.OffIn)
		c.a.LeaLabel(scratchA, it.l1)
		c.a.Store(scratchB, abi.OffInLinkFail, scratchA)
		c.a.LeaLabel(scratchA, it.l2)
		c.movImm(scratchC, it.op)
		c.movImm(scratchB, c.enc.LinkInRoutine)
		c.a.JmpReg(scratchB)
	case amd64ColdFrameRecord:
		c.a.Bind(it.l0)
		c.a.Lea(scratchA, it.r, it.i0)
		c.a.MovRR(scratchC, amd64.Reg(it.flags))
		c.refStore()
		c.a.Jmp(it.l1)
	case amd64ColdStrictRope:
		c.a.Bind(it.l0)
		if c.enc.CallGo != 0 && exitKind(it.v.Aux) == abi.ExitHost {
			// Go compares them (ssa.GoEqual), strictly.
			size := int32(unsafe.Sizeof(abi.GoArg{}))
			c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
			c.goArg(it.v, abi.OffGoArgs+size, it.v.Args[1])
			exit := it.l1
			c.goSaving(uint64(ssa.GoEqual)|1<<abi.GoOpIndexShift, &exit)
			c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.NumOffset)
			c.a.Op(amd64.Test, scratchA, scratchA, true)
			c.a.Jcc(amd64.CondNE, it.l2)
			c.a.Jmp(it.l3)
			return
		}
		c.a.Jmp(it.l1)
	case amd64ColdPropScan:
		guard := c.decodeGuard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		if it.i0 != 0 {
			// Its function's own name looked for already (property).
			c.scanTable(it.v, guard, it.l1, 0)
		} else {
			c.scan(it.v, guard, it.l1, 0)
		}
	case amd64ColdTailSelf:
		guard := c.decodeGuard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		c.tailDeep(it.v, guard, it.l1)
		c.a.Jmp(it.l1)
	case amd64ColdTailGoBuiltin:
		c.a.Bind(it.l0)
		c.tailGoBuiltin(it.l1, it.l2, false)
	case amd64ColdTailPoll:
		state := it.v.State
		c.a.Bind(it.l0)
		if c.enc.CallGo != 0 {
			stub := c.stubLabel(state, abi.ExitPoll)
			c.goSaving(uint64(ssa.GoPoll), &stub)
			c.a.Jmp(it.l1)
			return
		}
		c.exitTo(state, abi.ExitPoll)
	case amd64ColdTailShade:
		c.a.Bind(it.l0)
		c.tailShade(int(it.i0), it.flags&1 != 0, it.flags&2 != 0)
		c.a.Jmp(it.l1)
	case amd64ColdTailLink:
		fn, this := it.flags&1 != 0, it.flags&2 != 0
		kind := uint64(abi.GoCallMethod)
		if this {
			kind = 0
		}
		c.a.Bind(it.l0)
		c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelDepth))
		c.a.TestImm(scratchC, 1, false)
		c.a.Jcc(amd64.CondNE, it.l1)
		c.a.CmpMemImm8(regCtx, abi.OffRegion, 0)
		c.a.Jcc(amd64.CondE, it.l1)
		if fn {
			// The callee, staged as the call's first operand: the header's
			// CallCallee holds it.
			c.storeImm(regCtx, abi.OffGoArgs+c.enc.NumOffset, c.enc.Object, scratchA)
			c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchA)
		}
		c.frameOut()
		c.a.Load(scratchB, regCtx, abi.OffIn)
		c.a.LeaLabel(scratchA, it.l1)
		c.a.Store(scratchB, abi.OffInLinkFail, scratchA)
		c.movImm(scratchA, kind<<8|uint64(it.i0-2))
		c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelDepth))
		c.movImm(scratchB, c.enc.LinkTailRoutine)
		c.a.JmpReg(scratchB)
	case amd64ColdTailWindowRoot:
		prevBudget := c.budget
		c.setCtx(int(int64(it.op)))
		via, fn, writeFn := it.flags&1 != 0, it.flags&2 != 0, it.flags&8 != 0
		n := int(it.i0)
		st := c.goCalls[it.i1]
		stub := it.l1
		c.a.Bind(it.l0)
		c.a.Store(regCtx, abi.OffSpillTemp, scratchA)
		if via {
			c.goArgsShift(n, -1)
		} else if fn {
			// The callee for Go, in an operand the collector sees: the
			// context's CallCallee is a word it does not.
			c.storeImm(regCtx, abi.OffGoArgs+c.enc.NumOffset, c.enc.Object, scratchA)
			c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchA)
		}
		c.goCalling(st, &stub)
		marked, shaded := c.a.NewLabel(), c.a.NewLabel()
		c.movImm(scratchB, c.enc.WriteBarrier)
		c.a.TestMem8(scratchB, 0, 0xFF)
		c.a.Jcc(amd64.CondNE, marked)
		c.a.Bind(shaded)
		if via {
			c.addCold(amd64Cold{kind: amd64ColdTailShade, l0: marked, l1: shaded, i0: int32(n - 1)})
			c.goArgsShift(n, 1)
		} else {
			c.addCold(amd64Cold{kind: amd64ColdTailShade, l0: marked, l1: shaded, i0: int32(n), flags: (it.flags >> 2 & 1) << 1})
			if writeFn {
				c.storeImm(regLocals, c.enc.NumOffset, c.enc.Object, scratchA)
				c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.RefOffset)
				c.a.Store(regLocals, c.enc.RefOffset, scratchA)
			}
		}
		c.a.Load(regDepth, regCtx, abi.OffSpillTemp)
		c.a.Jmp(it.l2)
		c.setCtx(prevBudget)
	case amd64ColdTailGenericViaFail:
		c.a.Bind(it.l0)
		c.movImm(scratchA, it.op)
		c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), scratchA)
		c.a.Jmp(it.l1)
	case amd64ColdTailGenericRoot:
		prevBudget := c.budget
		c.setCtx(int(int64(it.op)))
		n := int(it.i0)
		st := c.goCalls[it.i1]
		stub := it.l1
		c.a.Bind(it.l0)
		c.goCalling(st, &stub)
		// The collector may have begun to mark while Go ran: the
		// operands shaded as the frame is written with them.
		marked, shaded := c.a.NewLabel(), c.a.NewLabel()
		c.movImm(scratchB, c.enc.WriteBarrier)
		c.a.TestMem8(scratchB, 0, 0xFF)
		c.a.Jcc(amd64.CondNE, marked)
		c.a.Bind(shaded)
		c.addCold(amd64Cold{kind: amd64ColdTailShade, l0: marked, l1: shaded, i0: int32(n), flags: (it.flags & 1) << 1})
		// The callee's closure and link, which Go found as the checks
		// did (the VM's jitRegTailTo).
		c.a.Load(scratchB, regCtx, abi.OffCallClosure)
		c.a.Load(scratchC, regCtx, abi.OffCallLink)
		c.a.Jmp(it.l2)
		c.setCtx(prevBudget)
	case amd64ColdStringAddSite:
		c.a.Bind(it.l0)
		c.stringAddSite(it.v, it.l1, it.l2)
	case amd64ColdAddNumbers:
		c.a.Bind(it.l0)
		c.addNumbers(it.v, it.l1, it.l2)
	case amd64ColdRefClear:
		c.a.Bind(it.l0)
		c.refClearRoutine()
	case amd64ColdStringAddRoutine:
		c.a.Bind(it.l0)
		c.mark("routine stringAdd")
		c.stringAddRoutine()
	case amd64ColdNumberSite:
		c.a.Bind(it.l0)
		c.numberSite(it.v, it.site, int(it.i0), it.flags != 0, it.l1, it.l2)
	case amd64ColdPushMarked:
		c.a.Bind(it.l0)
		c.a.MovQFromX(scratchA, xScratch2)
		c.a.OpImm(amd64.Add, scratchA, c.enc.RefOffset, true)
		c.a.MovQFromX(scratchC, xScratch1)
		c.refStore()
		if it.flags != 0 {
			c.a.Load(scratchA, c.kvr(), c.keepDisp(it.v.Index)+c.enc.NumOffset)
		}
		c.a.Jmp(it.l1)
	case amd64ColdCellsTakeMarking:
		c.a.Bind(it.l0)
		c.cellsTakeMarking(it.site, it.l2, it.l3)
		c.a.Jmp(it.l1)
	case amd64ColdCellsCloseMarking:
		c.a.Bind(it.l0)
		c.cellsCloseMarking(it.site, it.l2)
		c.a.Jmp(it.l1)
	case amd64ColdClosureTakeMarking:
		c.a.Bind(it.l0)
		c.closureTakeMarking(it.v, it.site, it.l2)
		c.a.Jmp(it.l1)
	case amd64ColdGoLiveFail:
		c.refused()
		c.a.Bind(it.l0)
		c.goLiveRestore(it.v, true)
		c.a.Jmp(it.l1)
	case amd64ColdNumberRoutine:
		c.a.Bind(it.l0)
		c.mark("routine numberString")
		c.numberStringCall()
	case amd64ColdKeyFill:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
		c.movImm(scratchA, uint64(uint32(it.v.Const.Bits)))
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
		c.goSaving(uint64(ssa.GoKeyFill)|uint64(it.v.Index&ssa.KeyIsAny)<<abi.GoOpIndexShift, nil)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondNE, it.l1)
		c.a.Jmp(it.l2)
		c.setCtx(saved)
	case amd64ColdModStub:
		c.a.Bind(it.l0)
		c.mathStubSaving(it.op)
		c.a.Jmp(it.l1)
	case amd64ColdModGo:
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.MovQFromX(scratchA, xScratch0)
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.NumOffset, scratchA)
		c.a.MovQFromX(scratchA, xScratch1)
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
		stub := it.l2
		c.goSaving(uint64(ssa.GoMod), &stub)
		c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.Jmp(it.l1)
	case amd64ColdRandomFill:
		c.a.Bind(it.l0)
		c.goSaving(uint64(ssa.GoRandom), nil)
		c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.Jmp(it.l1)
	case amd64ColdPowStub:
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.LoadSD(xScratch1, regCtx, abi.OffGoArgs+size+c.enc.NumOffset)
		c.mathStubSaving(it.op)
		c.a.Jmp(it.l1)
	case amd64ColdPowGo:
		c.a.Bind(it.l0)
		stub := it.l2
		c.goSaving(uint64(ssa.GoPow), &stub)
		c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.Jmp(it.l1)
	case amd64ColdStringAbsent:
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchC)
		c.a.Cvtsi2sd(xScratch0, scratchA, true)
		c.a.MovQFromX(scratchA, xScratch0)
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
		stub := it.l2
		c.goSaving(uint64(ssa.GoStringAbsent), &stub)
		c.movImm(scratchA, c.enc.UndefinedCell)
		c.a.Jmp(it.l1)
	case amd64ColdNumberGo:
		c.a.Bind(it.l0)
		other := c.a.NewLabel()
		c.digits(it.v.Args[0], other)
		c.a.Jmp(it.l1)
		c.a.Bind(other)
		stub := c.stubLabel(it.v.State, exitKind(it.v.Aux))
		c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
		c.goSaving(uint64(ssa.GoNumber), &stub)
		c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.Jmp(it.l1)
	case amd64ColdIterClose:
		c.a.Bind(it.l0)
		c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
		c.goLive(it.v, uint64(ssa.GoIterClose), it.l2)
		c.a.Jmp(it.l1)
	}
}

// coldPath emits the i'th cold path, with the budget it was appended under
// (setBudget's coldBudget), the one in force after it.
func (c *compiler) coldPath(i int) {
	if i >= len(c.coldBudget) || c.coldBudget[i] == noBudget {
		c.runCold(i)
		return
	}
	b := c.coldBudget[i]
	if c.cold[i] == nil && amd64Routine(c.coldItems[c.coldNext].kind) {
		// A routine the code's paths share, which goes back where it was
		// entered from, reading no count (c2Routine): in no loop's
		// context, wherever it was asked for.
		b = -1
	}
	saved, out := c.budget, c.c2Out
	c.c2Out = false
	c.setCtx(b)
	c.coldFrom = len(c.cold)
	c.runCold(i)
	c.giveCold()
	c.coldFrom = -1
	c.c2Out = out
	c.setCtx(saved)
}

// amd64Routine reports whether a cold item of kind k is a routine the code's
// paths share (coldPath).
func amd64Routine(k amd64ColdKind) bool {
	return k == amd64ColdMegaProbe || k == amd64ColdStringAddRoutine || k == amd64ColdNumberRoutine || k == amd64ColdRefClear
}

// giveCold gives the cold paths a cold path has appended since coldFrom
// the loop it is emitted in, where it counts its budget in a register:
// they go on in that loop, whose register they store back. Those it
// appends outside it (setCtx) go on outside.
func (c *compiler) giveCold() {
	if b := c.budget; b >= 0 {
		for len(c.coldBudget) < len(c.cold) {
			c.coldBudget = append(c.coldBudget, noBudget)
		}
		for j := c.coldFrom; j < len(c.cold); j++ {
			if c.coldBudget[j] == noBudget {
				c.coldBudget[j] = b
			}
		}
	}
	c.coldFrom = len(c.cold)
}

// returnNative returns, the result in the context's Ret and RetFrom: to a
// native caller, if one called (call), with the result's words in retNum
// and retRef -- its pointer word from where RetFrom says the reference is
// -- its frame gone (returnTail); otherwise to Go. The code's first return
// makes it; the others jump there.
func (c *compiler) returnNative() {
	if c.retUsed {
		c.a.Jmp(c.ret)
		return
	}
	c.ret, c.retUsed = c.a.NewLabel(), true
	c.a.Bind(c.ret)
	toGo, word := c.a.NewLabel(), c.a.NewLabel()
	c.nativeCaller(toGo)
	c.a.Load(retNum, regCtx, abi.OffRet)
	c.a.Load(retRef, regCtx, abi.OffRetFrom)
	c.a.Op(amd64.Test, retRef, retRef, true)
	c.a.Jcc(amd64.CondE, word)
	c.a.Load(retRef, retRef, c.enc.RefOffset)
	c.a.Bind(word)
	c.returnTail()
	c.a.Bind(toGo)
	// To Go, which reads the level that left in the context: its own.
	c.frameOut()
	c.a.Ret()
}

// returnFast returns directly to a native caller. On the path to Go it
// reports whether the result words are already in the context: a property
// returned straight from its table supplies them here.
func (c *compiler) returnFast(x *ssa.Value) bool {
	toGo := c.a.NewLabel()
	// The words first: making them may use callLink, scratchB.
	paired := x.Op == ssa.OpLoadCell && c.isLazy(x)
	var off int32
	if paired {
		// The shape guard left the table in A. Both paths need the tag.
		off = int32(x.Shadow.Index) * c.enc.ValueSize
		c.a.MovRR(retRef, scratchA)
		c.a.Load(retNum, retRef, off+c.enc.NumOffset)
		if tail := x.Block.Values; tail[len(tail)-1].Op == ssa.OpCheckInit {
			check := tail[len(tail)-1]
			c.cmpWord(retNum, c.enc.Uninitialized)
			c.guardFor(check).jump(amd64.CondE)
		}
	} else {
		c.gprInto(x, retNum)
		if c.scalar(x) {
			c.movImm(retRef, 0)
		} else {
			c.pointerWord(x, retNum)
			c.a.MovRR(retRef, scratchB)
		}
	}
	c.nativeCaller(toGo)
	if paired {
		c.a.Load(retRef, retRef, off+c.enc.RefOffset)
	}
	if !c.retTailUsed {
		c.retTail, c.retTailUsed = c.a.NewLabel(), true
		c.a.Bind(c.retTail)
		if c.f.CellsBack && !(c.f.CellsKept && c.f.GenEntry) {
			c.cellsBack()
		}
		c.returnTail()
	} else {
		c.a.Jmp(c.retTail)
	}
	c.a.Bind(toGo)
	if paired {
		// Go reads the reference through RetFrom at its ABI boundary.
		if off != 0 {
			c.a.Lea(retRef, retRef, off)
		}
		c.a.Store(regCtx, abi.OffRet, retNum)
		c.a.Store(regCtx, abi.OffRetFrom, retRef)
	}
	return paired
}

// cellsBack gives the cells a native call's frame took (ssa.Func's
// CellsBack), its context's, back to their pool as it returns natively,
// where the pool has room: each cell its block's again, holding undefined,
// its slot pointing there, as Go makes them (the VM's jitFillCells), and
// the block the pool's next -- while the collector marks, with Go's write
// barrier (cellsBackMarking). Nothing else holds them: no closure took
// them. It keeps retNum, retRef and callLink, using the allocatable
// registers, none live at a return.
func (c *compiler) cellsBack() {
	const block, pool, count, cell, word, at = amd64.R8, amd64.R9, amd64.R10, amd64.R12, amd64.R13, amd64.R15
	skip, marking := c.a.NewLabel(), c.a.NewLabel()
	if c.f.CellsKept {
		// Not where something may hold them (abi.Context's CellsKept).
		c.a.Load(block, c.kvr(), c.hvo(abi.LevelCellsKept))
		c.a.Op(amd64.Test, block, block, true)
		c.a.Jcc(amd64.CondNE, skip)
	}
	c.a.Load(block, c.kvr(), c.hvo(abi.LevelCells))
	c.a.Op(amd64.Test, block, block, true)
	c.a.Jcc(amd64.CondE, skip)
	c.movImm(pool, uint64(c.f.CellsPool))
	c.a.Load(count, pool, abi.OffPoolCount)
	c.a.OpImm(amd64.Cmp, count, abi.PoolCapacity, true)
	c.a.Jcc(amd64.CondAE, skip)
	c.movImm(word, c.enc.WriteBarrier)
	c.a.TestMem8(word, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marking)
	c.movImm(word, c.enc.Undefined)
	n := int32(c.f.CellsCount)
	for k := range n {
		c.a.Lea(cell, block, 8*n+k*c.enc.UpvalueSize)
		c.a.Store(block, k*8, cell)
		c.a.Lea(at, cell, c.enc.UpvalueClosed)
		c.a.Store(cell, c.enc.UpvalueSlot, at)
		c.a.Store(cell, c.enc.UpvalueClosed+c.enc.NumOffset, word)
		c.a.StoreImm(cell, c.enc.UpvalueClosed+c.enc.RefOffset, 0)
	}
	c.a.MovRR(at, count)
	c.a.ShiftImm(amd64.Shl, at, 3, true)
	c.a.Op(amd64.Add, at, pool, true)
	c.a.Store(at, abi.OffPoolObjects, block)
	c.a.OpImm(amd64.Add, count, 1, true)
	c.a.Store(pool, abi.OffPoolCount, count)
	c.a.StoreImm(c.kvr(), c.hvo(abi.LevelCells), 0)
	c.a.Jmp(skip)
	c.a.Bind(marking)
	c.cellsBackMarking()
	c.a.Bind(skip)
}

// cellsBackMarking is cellsBack while the collector marks, the pool known
// to have room: each pointer word written -- the block's cells, each
// cell's slot and the pointer word of what it holds, the pool's next --
// with Go's write barrier (refStore), which uses the scratch registers
// retNum, retRef and callLink are: those are kept in the context's GoArgs
// while it runs, and the block is read again from the context's Cells
// after each store.
func (c *compiler) cellsBackMarking() {
	ret, link := abi.OffGoArgs, abi.OffGoArgs+c.enc.ValueSize
	c.a.Store(regCtx, ret+c.enc.NumOffset, retNum)
	c.a.Store(regCtx, ret+c.enc.RefOffset, retRef)
	c.a.Store(regCtx, link+c.enc.NumOffset, callLink)
	n := int32(c.f.CellsCount)
	for k := range n {
		cell := 8*n + k*c.enc.UpvalueSize
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.a.Lea(scratchC, scratchA, cell)
		c.a.Lea(scratchA, scratchA, k*8)
		c.refStore()
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.a.Lea(scratchC, scratchA, cell+c.enc.UpvalueClosed)
		c.a.Lea(scratchA, scratchA, cell+c.enc.UpvalueSlot)
		c.refStore()
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.movImm(scratchC, c.enc.Undefined)
		c.a.Store(scratchA, cell+c.enc.UpvalueClosed+c.enc.NumOffset, scratchC)
		c.a.Lea(scratchA, scratchA, cell+c.enc.UpvalueClosed+c.enc.RefOffset)
		c.movImm(scratchC, 0)
		c.refStore()
	}
	c.movImm(scratchB, uint64(c.f.CellsPool))
	c.a.Load(scratchA, scratchB, abi.OffPoolCount)
	c.a.ShiftImm(amd64.Shl, scratchA, 3, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.OpImm(amd64.Add, scratchA, abi.OffPoolObjects, true)
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCells))
	c.refStore()
	c.movImm(scratchB, uint64(c.f.CellsPool))
	c.a.Load(scratchA, scratchB, abi.OffPoolCount)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.Store(scratchB, abi.OffPoolCount, scratchA)
	c.a.StoreImm(c.kvr(), c.hvo(abi.LevelCells), 0)
	c.a.Load(retNum, regCtx, ret+c.enc.NumOffset)
	c.a.Load(retRef, regCtx, ret+c.enc.RefOffset)
	c.a.Load(callLink, regCtx, link+c.enc.NumOffset)
	c.a.StoreImm(regCtx, ret+c.enc.RefOffset, 0)
}

// returnTail ends a native call, from the callee's context, the result in
// retNum and retRef, as its caller's code goes on: the VM's stack's top
// back where the callee's frame began, the context no call's, the caller's
// context and frame's registers; then to where the call returns, in
// callLink. The caller stores the result's pointer -- in its keep cell,
// and, a super()'s, its This -- with no write barrier, the collector
// marking or not, for the callee may have called Go and the collector
// begun marking meanwhile, or Go have finished the callee (resumeCall):
// the result is a source's, or Go's, written with its barrier (RetValue),
// and the cell's old value one nothing native reads again -- a value live
// across the call is copied out of its cell first (ssa's keep.go).
func (c *compiler) returnTail() {
	vs := c.enc.ValueSize
	if c.f.GenEntry {
		// A generator's level, whose registers are its values: its
		// record lies below W, the room genFrame made past the step's
		// frame, a constant of the code below its operands.
		c.a.Lea(amd64.R8, regStack, -int32(c.f.FrameLocals+c.f.Scratch)*vs)
	} else {
		c.a.MovRR(amd64.R8, regLocals)
	}
	// The VM's stack's top back at the ended window, R8's index.
	c.a.Load(regStack, regCtx, abi.OffStackTop)
	c.a.MovRR(callLink, amd64.R8)
	c.a.OpMem(amd64.Sub, callLink, regCtx, abi.OffStackBase, true)
	c.a.ShiftImm(amd64.Shr, callLink, 4, true)
	c.a.Store(regStack, 0, callLink)
	// Every return's registers, the handlers' retPop's too: R8 the window
	// that ended, the caller's window in the window's register, the value
	// in retNum and retRef, and R9 the context of the level that ended
	// (the handlers' 0), which a continuation of the handlers' finds the
	// native context that entered it by (its Native); and an optimized
	// caller's context, the same: native calls take none of their own. A
	// continuation that needs the record's call reads it below R8 itself.
	c.a.Load(callLink, amd64.R8, -2*vs+c.enc.NumOffset)
	c.a.Load(regLocals, amd64.R8, -vs+c.enc.RefOffset)
	c.a.MovRR(amd64.R9, regCtx)
	// The caller's operands' first, its record's call word (callWord): an
	// optimized caller's, which its continuation goes on with; the
	// handlers' continuations set their own.
	c.a.Load(regStack, amd64.R8, -vs+c.enc.NumOffset)
	c.a.JmpReg(callLink)
}

// returnTailTo is returnTail where the call returns to callLink, the
// context's ReturnTo, where Go goes on after a call whose callee it
// finished (resumeCall).
func (c *compiler) returnTailTo() {
	// Go's transit words in the context (W8.G): where the ended frame
	// began (Base), and the caller's window and operands' first (Locals,
	// Stack). Leave the ended window in R8 as returnTail and retPop do,
	// so base constructors' continuations read the instance from [R8+16+8].
	c.a.Load(regStack, regCtx, abi.OffStackTop)
	c.a.Load(amd64.R8, regCtx, abi.OffResumeBase)
	c.a.Store(regStack, 0, amd64.R8)
	c.a.ShiftImm(amd64.Shl, amd64.R8, 4, true)
	c.a.OpMem(amd64.Add, amd64.R8, regCtx, abi.OffStackBase, true)
	c.a.StoreImm(regCtx, abi.OffReturnTo, 0)
	c.a.Load(regLocals, regCtx, abi.OffLocals)
	c.a.Load(regStack, regCtx, abi.OffStack)
	c.a.JmpReg(callLink)
}

// nativeCaller jumps to toGo unless a native call's caller waits for the
// code's level to return: its context a native call's (abi.LiveCall),
// whose caller's frame record holds where it returns to -- below the
// level's window, or, a generator's level a step resumed, below the room
// past the step's frame (genFrame).
func (c *compiler) nativeCaller(toGo amd64.Label) {
	c.a.Jcc(c.testNativeCaller(), toGo)
}

// testNativeCaller sets the flags for nativeCaller's test and returns the
// condition that holds where no native caller waits: the depth word's low
// bit set (calledNatively), Go's entry's.
func (c *compiler) testNativeCaller() amd64.Cond {
	c.calledNatively()
	return amd64.CondNE
}

// resumeCall is where Go goes on in the code after a native call whose
// callee it finished (jit's SSACode.Resume), in the callee's context: the
// result from its RetValue, and on as a callee's return goes on, to its
// ReturnTo.
func (c *compiler) resumeCall() {
	c.a.Load(callLink, regCtx, abi.OffReturnTo)
	c.a.Load(retNum, regCtx, abi.OffRetValue+c.enc.NumOffset)
	c.a.Load(retRef, regCtx, abi.OffRetValue+c.enc.RefOffset)
	c.returnTailTo()
}

// tailReturn is where v, a native call of state st, returns to: back,
// past it, or, for a call in tail position made where the stack is deep
// with its inlined frame left out (ssa.Value's LeftOut), its lazy prefix,
// a jump to the code's lazy exit, whose exit Go goes on from in the
// interpreter at the state the call is described by, the frame's own
// call's, with the callee's answer (abi.ExitLazy): the code does not go
// on past such a call, so that the frame's code where the stack is
// shallow meets nothing of its at a join (ssa's planInlined). It notes
// both for the call's state (amd64Cont).
func (c *compiler) tailReturn(v *ssa.Value, st *abi.CallState, back amd64.Label) amd64.Label {
	lazy := c.a.NewLabel()
	cont := back
	if v.IC != nil && v.IC.LazyReturn {
		cont = lazy
	}
	c.conts = append(c.conts, amd64Cont{st: st, cont: cont, lazy: lazy, call: v, index: c.callIndex(st)})
	return cont
}

// returned is laid where a call the code made has returned to it, with
// Options' CheckBroken: a count of the times something the code depends on
// had broken by then (Code's Broken). It keeps every register, in a word of
// the context's no call holds past its own (abi.Context's ProbeBack).
func (c *compiler) returned() {
	if !c.opts.CheckBroken {
		return
	}
	if c.broken == nil {
		c.broken = new([2]uint32)
	}
	whole := c.a.NewLabel()
	c.a.Store(regCtx, abi.OffProbeBack, scratchB)
	c.movImm(scratchB, uint64(uintptr(unsafe.Pointer(c.broken))))
	c.a.CmpMemImm8(scratchB, 0, 0)
	c.a.Jcc(amd64.CondE, whole)
	c.a.StoreImm(scratchB, 4, 1)
	c.a.Bind(whole)
	c.a.Load(scratchB, regCtx, abi.OffProbeBack)
}

// callMarker lays the call marker of the native call whose state is the
// code's index'th (abi.CallMarker): its 8 bytes, the code's id and the
// call's index, which Go reads at a frame record's continuation less 8 to
// find the call's state with no search (jit's Arena.CodeWord, SSACode.CallOf),
// just before the label it precedes -- a call's continuation or lazy
// prefix. Never run: what comes before it is an unconditional jump, the
// call's own (a native call is a jump, not a call instruction, and its
// callee returns to the continuation by another) or the lazy prefix
// before it, and nothing jumps to it (the encoder verifier's checkCode).
// A continuation's whose call goes to the VM's linkIn where its callee has
// no code (link, linkTo's description) is linked (abi.CallMarkerLinked):
// the description's address before it, which a call in tail position of
// the callee reads (tailLink).
func (c *compiler) callMarker(index int32, link *abi.GoCallState) {
	cur := ""
	if c.ann != nil {
		cur = c.ann.cur
	}
	c.mark("call marker")
	m := abi.CallMarker(uint32(c.f.Self), uint32(index))
	if link != nil {
		c.a.Quad(uint64(uintptr(unsafe.Pointer(link))))
		m = abi.CallMarker(uint32(c.f.Self), uint32(index)|abi.CallMarkerLinked)
	}
	c.a.Quad(m)
	if c.ann != nil {
		c.mark(cur)
	}
}

// bindCont binds back, a native call's continuation (tailReturn), past its
// call marker (callMarker).
func (c *compiler) bindCont(back amd64.Label) {
	for _, k := range c.conts {
		if k.cont == back {
			c.callMarker(k.index, k.link)
			break
		}
	}
	c.a.Bind(back)
	c.returned()
}

// amd64Cont is a native call's continuation, where its callee returns to
// (tailReturn), and its lazy prefix, a jump to the code's lazy exit laid
// before it: where Go sends the call's return once the code is invalid
// (the VM's jitLazyFrames), one address a call, so that a record's
// continuation names its call's state whichever it is (jit's
// SSACode.CallAt).
type amd64Cont struct {
	// Nothing compares one: no equality function of its own
	// (layouteq.txt).
	_          [0]func()
	st         *abi.CallState
	cont, lazy amd64.Label
	// index is st's among the code's call states (Code's Calls), which its
	// call markers hold (callMarker).
	index int32
	// call is the call's value, by which a deep call's path's check finds
	// its continuation (joinCheck).
	call *ssa.Value
	// link is, for a continuation of a call that goes to the VM's linkIn
	// (linkTo), the call's description linkIn is given, which its call
	// marker is preceded by (callMarker); nil for any other.
	link *abi.GoCallState
}

// lazyExit is where a native call of the code returns once the code is
// invalid (jit's SSACode.LazyExit, abi.ExitLazy): a callee's return has
// left it in the caller's level, the answer in retNum and retRef. The
// answer goes to the context's RetValue -- the one every level runs in,
// where Go reads it as the level's (the VM's jitLazyLeft) -- its pointer
// word with no barrier, as resumeCall's keep cell takes it: it is the
// callee's source's, or Go's -- and the level returns to Go with
// abi.ExitLazy, writing its frame's registers and nothing else: the
// call's state, which it wrote before the call, describes the frame still,
// a call made from inlined frames' too. kind is
// abi.ExitLazy, or abi.ExitJoinLeft for a deep call's path's check that
// fails (joinCheck), which comes here as such a return would.
func (c *compiler) lazyExit(kind uint64) {
	// callLink, the return's own address, is free; retNum and retRef are
	// scratchA and scratchC. The level's frame registers where Go reads
	// them (the context is every level's), and the address the return
	// went to -- the call's lazy prefix, or, from a deep call's path's
	// check (joinCheck), its continuation -- by which Go finds the call's
	// state (jit's SSACode.CallAt) in the context's ExitSite: a call's
	// callees write the context's CallState over its own.
	c.frameOut()
	c.a.Store(regCtx, abi.OffExitSite, callLink)
	// The window that ended, which every return leaves in R8: a
	// construction's receiver is in it (the VM's jitLazyLeft).
	c.a.Store(regCtx, abi.OffResumeBase, amd64.R8)
	c.a.MovRR(callLink, regCtx)
	c.a.Store(callLink, abi.OffRetValue+c.enc.NumOffset, retNum)
	c.a.Store(callLink, abi.OffRetValue+c.enc.RefOffset, retRef)
	c.storeImm(regCtx, abi.OffExitKind, kind, callLink)
	c.a.Ret()
}

// joinCheck is a deep call's path's check past its call (ssa's
// OpJoinCheck): each copy's pointer word, in its keep cell, against the
// one its value's origin holds now. All the same, the path goes on. One
// that differs leaves as the call would have returned to the lazy exit:
// the answer's words in retNum and retRef, its number word the call's and
// its pointer word in the call's keep cell, in the level's context, which
// the callee returned to -- then the lazy exit's routine, with abi.ExitJoinLeft (joinLeft). The path is laid
// out after the function's others (ssa.Block's Deferred): none of it is
// where the stack is shallow.
func (c *compiler) joinCheck(v *ssa.Value) {
	left, joined := c.a.NewLabel(), c.a.NewLabel()
	for i := 1; i+1 < len(v.Args); i += 2 {
		k, x := v.Args[i], v.Args[i+1]
		c.pointerWord(x, c.gpr(x, scratchA))
		c.a.CmpMem(scratchB, c.kvr(), c.keepDisp(k.Index)+c.enc.RefOffset, true)
		c.a.Jcc(amd64.CondNE, left)
	}
	c.a.Jmp(joined)
	c.a.Bind(left)
	call := v.Args[0]
	c.gprInto(call, retNum)
	c.a.Load(retRef, c.kvr(), c.keepDisp(call.Index)+c.enc.RefOffset)
	// The call's continuation in callLink, as a return's, by which Go
	// finds the call's state (lazyExit).
	c.a.MovImm(callLink, 0)
	for _, k := range c.conts {
		if k.call == call {
			c.a.LeaLabel(callLink, k.cont)
			break
		}
	}
	if !c.joinLeftUsed {
		c.joinLeft, c.joinLeftUsed = c.a.NewLabel(), true
	}
	c.a.Jmp(c.joinLeft)
	c.a.Bind(joined)
}

// callEntry is the function's call entry, where its native callers jump
// (call), which makes its frame and its context, as V8's callee makes its
// own: the context the caller's next, which a call of the function runs
// in; the frame past the VM's stack's top, which the caller wrote the
// arguments to, the stack's top and high water past it; where the call
// returns to and the callee's closure, in callRet and callClosure, and the
// closure's captured bindings; the call counted in the function's link,
// in callLink; and, for code whose start reads its locals past its
// parameters from the frame, those undefined, unless the start does it
// (ssa.Func's StartOnly) -- register code's are constants there, with no
// slot (ssa.Func's ParamsOnly). It goes on at the start, laid out next. It
// uses every register.
func (c *compiler) callEntry() {
	vs := int32(c.enc.ValueSize)
	// The frame's registers are made here: the locals' address in base.
	const base, at, top = regLocals, amd64.R9, amd64.R10
	// Where the call returns to, and the caller's window, for the frame's
	// record (frameRecord), kept past what the frame's making uses.
	const recRet, recWin, recCall = amd64.R8, amd64.R12, amd64.RBX
	// The context the caller's: native calls take none of their own, the
	// level's words in its frame (F3-DESIGN 3).
	c.a.MovRR(recRet, callRet)
	c.a.MovRR(recWin, regLocals)
	c.a.Load(at, regCtx, abi.OffStackTop)
	c.a.Load(base, at, 0)
	c.a.Lea(top, base, int32(c.callFrameSize()))
	if c.f.FrameArgs {
		// The argument area past the registers (argsEntry): as many
		// slots as the call has arguments; clamped count kept in scratchA
		// past HighSeen's check.
		c.areaArgc(scratchA)
		c.a.Op(amd64.Add, top, scratchA, true)
	}
	c.a.Store(at, 0, top)
	// The high water, raised past the frame where it was lower, as the
	// context last found it (abi.Context's HighSeen): a frame no higher
	// leaves it as it is, with no load of it. Its check had been a tenth
	// of a recursive call's cycles.
	same, raise := c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpMem(top, regCtx, abi.OffHighSeen, true)
	c.a.Jcc(amd64.CondA, raise)
	c.addCold(amd64Cold{kind: amd64ColdCallEntryRaise, l0: raise, l1: same})
	c.a.Bind(same)
	c.a.ShiftImm(amd64.Shl, base, 4, true)
	c.a.AddMem(base, regCtx, abi.OffStackBase)
	// A register program's scratch slots between its window's registers
	// -- its parameters alone (callRegs) -- and its operands (ssa.Func's
	// Scratch).
	c.a.Lea(regStack, base, int32(c.callRegs()+c.f.Scratch)*vs)
	if c.f.FrameArgs {
		// Clamped argument count from scratchA -> top (as byte offset, reused by argsEntry).
		c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
		c.a.MovRR(top, scratchA)
		c.a.Op(amd64.Add, regStack, scratchA, true)
	}
	c.headerEntry(callClosure)
	c.a.IncMem(callLink, c.enc.LinkIn)
	c.derivedEntry(scratchA, scratchB, scratchC)
	if c.f.FrameArgs {
		c.argsEntry(base, at, top, true)
	}
	if !c.f.ParamsOnly && !c.f.StartOnly && c.f.Params < c.f.InitLocals() {
		c.movImm(scratchA, c.enc.Undefined)
		c.movImm(scratchB, 0)
		for i := c.f.Params; i < c.f.InitLocals(); i++ {
			c.a.Store(base, int32(i)*vs+c.enc.NumOffset, scratchA)
			c.a.Store(base, int32(i)*vs+c.enc.RefOffset, scratchB)
		}
	}
	// Last, once the frame's registers are in the context, which the
	// barrier's routine reads again: its record (frameRecord), the call's
	// word in recCall, which every caller sets.
	c.frameRecord(base, recRet, recCall, recWin, false, nil)
	if c.f.FrameArgs {
		// The arguments' pointers through the barrier while the collector
		// marks, past the record, nothing kept in a register but the
		// window.
		c.argsShade(false)
	}
}

// frameRecord writes the frame record of a level the code's call entry
// (callEntry), or Go's call of a callee with no entry (enterExit), makes
// below its window, w -- in its caller's frame's last two slots, past
// every value of it (recordBase) -- in the shape the handlers' records
// have, as V8's prologue writes its frame's linkage: the continuation, where the call returns to (ret), in the
// first slot's number word; the call (call) in the second's, for an
// optimized caller its operands' first (callWord), its call being the
// state its continuation names; and
// the caller's window (win) in its pointer word. The first slot's pointer
// word, the handlers' caller's closure, is left as it was: an optimized
// level's closure is its context's. Every slot a native frame writes reads
// as a valid Value to what walks the stack -- the memory meter, the
// collector's scan, stack traces: the second slot is a number with a
// pointer into the stack. The window is a pointer word the collector
// reads, written as the marking rule says: not at all where it is the
// word there already (a recursion's calls from one depth), else with Go's
// write barrier while the collector marks (refStore), which uses the
// scratch registers. The bridge, which enters a level from the handlers
// with their record written, gives the entry the words that record holds
// (the VM's bridgeIn), which the writes leave as they are. The store while
// the collector marks is a cold path, or, in a routine laid past the cold
// paths (enterExit), inline. That store keeps only the registers the code
// allocates; reload, where not nil, reads again past it what the entry
// goes on with.
func (c *compiler) frameRecord(w, ret, call, win amd64.Reg, inline bool, reload func()) {
	vs := c.enc.ValueSize
	c.a.Store(w, -2*vs+c.enc.NumOffset, ret)
	c.a.Store(w, -vs+c.enc.NumOffset, call)
	at := -vs + c.enc.RefOffset
	done, marking := c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpMem(win, w, at, true)
	c.a.Jcc(amd64.CondE, done)
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marking)
	c.a.Store(w, at, win)
	if inline {
		c.a.Jmp(done)
		c.a.Bind(marking)
		c.a.Lea(scratchA, w, at)
		c.a.MovRR(scratchC, win)
		c.refStore()
		if reload != nil {
			reload()
		}
		c.a.Jmp(done)
	} else if reload == nil {
		c.addCold(amd64Cold{
			kind:  amd64ColdFrameRecord,
			l0:    marking,
			l1:    done,
			r:     w,
			flags: uint8(win),
			i0:    at,
		})
	} else {
		c.cold = append(c.cold, func() {
			c.a.Bind(marking)
			c.a.Lea(scratchA, w, at)
			c.a.MovRR(scratchC, win)
			c.refStore()
			reload()
			c.a.Jmp(done)
		})
	}
	c.a.Bind(done)
}

// genReturn sends a return of a generator a loop's step resumed natively
// (genEntry) to genFinish; one Go resumed falls through, to return to Go.
func (c *compiler) genReturn() {
	if !c.genDoneUsed {
		c.genDone, c.genDoneUsed = c.a.NewLabel(), true
	}
	c.a.Jcc(c.testNativeCaller().Invert(), c.genDone)
}

// genFinish finishes a generator a loop's step resumed natively, which
// returned, as Go finishes one: the generator done, the step's cursor done -- whose iterator, finished, a loop's end
// does not close -- and the step's result the uninitialized value, done
// (ssa.CallSite's Step), its value dropped, as a loop drops it.
func (c *compiler) genFinish() {
	c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelGenObject))
	c.a.MovImm(scratchA, uint64(c.enc.GenCompleted))
	c.a.Store8(scratchB, c.enc.GenState, scratchA)
	// A call of next (no cursor): the body's value the call's, and the
	// context's generator none, which tells the caller the generator is
	// done (genNextCall). The value is where the return left it for a
	// return to Go (returnNative).
	call := c.a.NewLabel()
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelGenCursor))
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, call)
	c.a.MovImm(scratchA, 1)
	c.a.Store8(scratchC, c.enc.IterDone, scratchA)
	c.movImm(retNum, c.enc.Uninitialized)
	c.movImm(retRef, 0)
	c.returnTail()
	c.a.Bind(call)
	c.a.StoreImm(c.lvr(), c.lvo(abi.OffGenObject), 0)
	word := c.a.NewLabel()
	c.a.Load(retNum, regCtx, abi.OffRet)
	c.a.Load(retRef, regCtx, abi.OffRetFrom)
	c.a.Op(amd64.Test, retRef, retRef, true)
	c.a.Jcc(amd64.CondE, word)
	c.a.Load(retRef, retRef, c.enc.RefOffset)
	c.a.Bind(word)
	c.returnTail()
}

// genEntry is the code's generator entry (ssa.Func's GenEntry), where a
// loop's step or a call of next that resumes a generator of the function
// natively jumps (genCall, genNextCall), as V8's code for a generator is
// called to resume it: with the step's context in the context register,
// where the call returns to, the generator's closure and its function's
// link in the call entry's registers (callEntry), where the step goes on
// if the code cannot resume the generator in R10, and the generator and
// the step's cursor in the next context's GenObject and GenCursor. Where
// the VM's stack has room for the frame, the generator has saved nothing
// besides its place (none of its registers captured: abi's GenSaved
// nil), and the code has an entry for its place (ssa.Func's GenResumes),
// it makes the frame (genFrame) and goes on there; otherwise it changes
// nothing and goes back to the step at R10, which Go makes. It uses every
// register.
func (c *compiler) genEntry() {
	// g not regDepth, which the step's caller set (calleeDepth).
	const next, g, t = amd64.R12, amd64.R15, amd64.RBX
	miss := c.a.NewLabel()
	c.a.MovRR(next, regCtx)
	c.a.Load(g, next, abi.OffGenObject)
	// Room for the window and what is past it, as a call entry makes it.
	c.a.Load(t, regCtx, abi.OffStackTop)
	c.a.Load(t, t, 0)
	c.a.OpImm(amd64.Add, t, int32(c.frameSize()), true)
	c.a.CmpMem(t, regCtx, abi.OffStackEnd, true)
	c.a.Jcc(amd64.CondA, miss)
	c.a.Load(t, g, c.enc.GenSaved)
	c.a.Op(amd64.Test, t, t, true)
	c.a.Jcc(amd64.CondNE, miss)
	c.a.LoadU32(t, g, c.enc.GenPC)
	for _, gr := range c.f.GenResumes {
		blk := c.entryAt(gr.PC)
		if blk == nil {
			continue
		}
		skip := c.a.NewLabel()
		c.a.OpImm(amd64.Cmp, t, int32(gr.Place), false)
		c.a.Jcc(amd64.CondNE, skip)
		c.a.LoadU8(amd64.R8, g, c.enc.GenStarted)
		c.a.OpImm(amd64.Cmp, amd64.R8, int32(b2i(gr.Started)), false)
		c.a.Jcc(amd64.CondNE, miss)
		c.genFrame(gr, blk)
		c.a.Bind(skip)
	}
	c.a.Bind(miss)
	c.a.JmpReg(amd64.R10)
}

// genFrame is genEntry's for the resumption gr, at blk, the
// entry for its place: the generator's frame made -- its registers the
// generator's values, which keep the whole register file, the callee's and this's included (the VM's
// regCode's genFrom of a synchronous generator, 0), nothing copied -- room
// past the VM's stack's top for what the code keeps past its registers,
// its scratch slots and its calls' windows, as callEntry makes it, and
// for the window Go makes of the values where the code leaves native code
// (the VM's jitRegGenLevel); the value sent in written to the yield's
// register; the context made, the generator running, and on at blk, whose
// entry loads the registers it reads. The level's frame record lies below
// the room, W, in the step's frame's last two slots, as a callee's below
// its window: where the step goes on, the step's operands' first and its
// window, regStack and regLocals as the step left them -- the level's
// returns go there (returnTail), its registers being the generator's
// values. The next context, the generator and the call's registers are
// genEntry's.
func (c *compiler) genFrame(gr ssa.GenResume, blk *ssa.Block) {
	vs := int32(c.enc.ValueSize)
	const next, g, t, u, ret = amd64.R12, amd64.R15, amd64.RBX, amd64.R8, amd64.R10
	// Where the step goes on, for the record; R10, the miss's, is free.
	c.a.MovRR(ret, callRet)
	c.a.IncMem(callLink, c.enc.LinkIn)
	// The room past the VM's stack's top, which moves past it, its high
	// water with it.
	c.a.Load(u, regCtx, abi.OffStackTop)
	c.a.Load(t, u, 0)
	c.a.Lea(scratchA, t, int32(c.frameSize()))
	c.a.Store(u, 0, scratchA)
	same := c.a.NewLabel()
	c.a.Load(u, regCtx, abi.OffStackHigh)
	c.a.CmpMem(scratchA, u, 0, true)
	c.a.Jcc(amd64.CondBE, same)
	c.a.Store(u, 0, scratchA)
	c.a.Bind(same)
	c.a.ShiftImm(amd64.Shl, t, 4, true)
	c.a.AddMem(t, regCtx, abi.OffStackBase)
	c.a.Lea(scratchA, t, int32(c.f.FrameLocals+c.f.Scratch)*vs)
	// The operands' first, where the entry at blk reads it (as the
	// generator's values, Locals, below).
	c.a.Store(next, abi.OffStack, scratchA)
	c.headerAt(scratchA, callClosure, u)
	// The generator and the cursor, which the step wrote to the context,
	// in the level's header, where its code reads them.
	c.a.Store(scratchA, c.hvo(abi.LevelGenObject), g)
	c.a.Load(u, next, abi.OffGenCursor)
	c.a.Store(scratchA, c.hvo(abi.LevelGenCursor), u)
	// The record, in the step's context still, whose registers a store
	// while the collector marks reads again (refStore); the next context
	// and the generator read again past such a store, which keeps no
	// other register. Inline: genEntry is laid past the cold paths.
	c.frameRecord(t, ret, regStack, regLocals, true, func() {
		c.a.MovRR(next, regCtx)
		c.a.Load(g, next, abi.OffGenObject)
	})
	// Its registers, the generator's values.
	c.a.Load(u, g, c.enc.GenVals)
	c.a.Store(next, abi.OffLocals, u)
	c.a.MovImm(scratchA, uint64(c.enc.GenExecuting))
	c.a.Store8(g, c.enc.GenState, scratchA)
	c.a.MovRR(regCtx, next)
	if gr.Sent >= 0 {
		// The value sent in, which the step or the call wrote to the
		// context (abi.Context's GenSent), the yield's result: its
		// pointer word, stored in the generator, with Go's write barrier
		// while the collector marks (refStore), which keeps the context's
		// register alone -- the generator's values read again from it.
		at := int32(gr.Sent) * vs
		c.a.Load(scratchA, regCtx, abi.OffGenSent+c.enc.NumOffset)
		c.a.Store(u, at+c.enc.NumOffset, scratchA)
		marked, stored := c.a.NewLabel(), c.a.NewLabel()
		c.movImm(scratchC, c.enc.WriteBarrier)
		c.a.TestMem8(scratchC, 0, 0xFF)
		c.a.Jcc(amd64.CondNE, marked)
		c.a.Load(scratchA, regCtx, abi.OffGenSent+c.enc.RefOffset)
		c.a.Store(u, at+c.enc.RefOffset, scratchA)
		c.a.Jmp(stored)
		c.a.Bind(marked)
		c.a.Load(scratchA, regCtx, abi.OffLocals)
		c.a.Lea(scratchA, scratchA, at+c.enc.RefOffset)
		c.a.Load(scratchC, regCtx, abi.OffGenSent+c.enc.RefOffset)
		c.refStore()
		c.a.Bind(stored)
	}
	c.a.Jmp(c.labels[blk.ID])
}

// copyValues copies n values, both words of each, from src+soff to
// dst+doff: one by one for a few, by a loop over R9, R10 and R15 past
// them. It uses scratchA, and moves neither src nor dst.
func (c *compiler) copyValues(dst amd64.Reg, doff int32, src amd64.Reg, soff int32, n int32) {
	vs := int32(c.enc.ValueSize)
	words := [2]int32{c.enc.NumOffset, c.enc.RefOffset}
	if n <= 16 {
		for i := range n {
			for _, w := range words {
				c.a.Load(scratchA, src, soff+i*vs+w)
				c.a.Store(dst, doff+i*vs+w, scratchA)
			}
		}
		return
	}
	const from, to, end = amd64.R9, amd64.R10, amd64.R15
	c.a.Lea(from, src, soff)
	c.a.Lea(to, dst, doff)
	c.a.Lea(end, from, n*vs)
	loop := c.a.NewLabel()
	c.a.Bind(loop)
	for _, w := range words {
		c.a.Load(scratchA, from, w)
		c.a.Store(to, w, scratchA)
	}
	c.a.OpImm(amd64.Add, from, vs, true)
	c.a.OpImm(amd64.Add, to, vs, true)
	c.a.Op(amd64.Cmp, from, end, true)
	c.a.Jcc(amd64.CondB, loop)
}

// yieldExit is the exit of b, a generator's yield (ssa.Block's
// Yield): in code a loop's step or a call of next resumed natively, the
// frame written, as an exit writes it -- into the generator's values, which are
// its registers (genFrame), or, where Go made a window of them when
// the code left native code, into the window, which is written back to
// them, their pointer words with Go's write barrier while the collector
// marks -- and the generator suspended
// past the yield, as regGenRun suspends it; and the value, in the yield's
// register (ssa.Block's YieldSlot), returned to the step. The code's
// handlers are by register pc: nothing of them is saved. Where Go entered
// the code, or the frame's records are more than the context has room for
// (recordsFit), it is the exit, Go suspending the generator.
func (c *compiler) yieldExit(b *ssa.Block) {
	s := b.State
	vs := int32(c.enc.ValueSize)
	if !c.recordsFit(s) {
		c.a.Jmp(c.stubLabel(s, abi.ExitHost))
		return
	}
	c.a.Jcc(c.testNativeCaller(), c.stubLabel(s, abi.ExitHost))
	then := c.a.NewLabel()
	c.exitThen(s, abi.ExitHost, &then)
	c.a.Bind(then)
	if n := int32(c.f.FrameLocals); n > 0 {
		// Registers in a window Go made of them (the VM's
		// jitRegGenLevel), written back; none where they are the
		// generator's values themselves (genFrame).
		own := c.a.NewLabel()
		c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelGenObject))
		c.a.Load(scratchB, scratchB, c.enc.GenVals)
		c.a.Op(amd64.Cmp, scratchB, regLocals, true)
		c.a.Jcc(amd64.CondE, own)
		c.windowWriteBack(0, n)
		c.a.Bind(own)
	}
	c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelGenObject))
	// The context's generator its own again, a call of next's "not done"
	// (genNextCall): a generator's step the level made since wrote its own
	// there, the one context being every level's.
	c.a.Store(regCtx, abi.OffGenObject, scratchB)
	c.a.MovImm(scratchA, uint64(s.PC)+1)
	c.a.Store32(scratchB, c.enc.GenPC, scratchA)
	c.a.MovImm(scratchA, uint64(c.enc.GenSuspendedYield))
	c.a.Store8(scratchB, c.enc.GenState, scratchA)
	c.a.MovImm(scratchA, 1)
	c.a.Store8(scratchB, c.enc.GenStarted, scratchA)
	slot := int32(b.YieldSlot)
	c.a.Load(retNum, regLocals, slot*vs+c.enc.NumOffset)
	c.a.Load(retRef, regLocals, slot*vs+c.enc.RefOffset)
	c.returnTail()
}

// windowWriteBack writes the window's n registers from from back to the
// generator's values, for yieldExit, where Go made the window of
// them: their pointer words with Go's write barrier while the collector
// marks.
func (c *compiler) windowWriteBack(from, n int32) {
	vs := int32(c.enc.ValueSize)
	marked, copied := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.a.TestMem8(scratchC, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelGenObject))
	c.a.Load(scratchB, scratchB, c.enc.GenVals)
	c.copyValues(scratchB, 0, regLocals, from*vs, n)
	c.a.Bind(copied)
	c.cold = append(c.cold, func() {
		// Each pointer word through storeRef, which keeps no scratch
		// register: the offset the copy is at kept in the context
		// (RecordAt), the generator's values read again from it at each.
		c.a.Bind(marked)
		loop := c.a.NewLabel()
		c.storeImm(regCtx, abi.OffRecordAt, 0, scratchA)
		c.a.Bind(loop)
		c.a.Load(scratchB, regCtx, abi.OffRecordAt)
		c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelGenObject))
		c.a.Load(scratchC, scratchC, c.enc.GenVals)
		c.a.Op(amd64.Add, scratchC, scratchB, true)
		c.a.Op(amd64.Add, scratchB, regLocals, true)
		c.a.Load(scratchA, scratchB, from*vs+c.enc.NumOffset)
		c.a.Store(scratchC, c.enc.NumOffset, scratchA)
		c.a.Lea(scratchA, scratchC, c.enc.RefOffset)
		c.a.Load(scratchC, scratchB, from*vs+c.enc.RefOffset)
		c.refStore()
		c.a.Load(scratchB, regCtx, abi.OffRecordAt)
		c.a.OpImm(amd64.Add, scratchB, vs, true)
		c.a.Store(regCtx, abi.OffRecordAt, scratchB)
		c.a.OpImm(amd64.Cmp, scratchB, n*vs, true)
		c.a.Jcc(amd64.CondB, loop)
		c.a.Jmp(copied)
	})
}

// callRecords writes a native call's records, recs, as callState
// described them: the words of each slot's value the code keeps nowhere
// else.
func (c *compiler) callRecords(v *ssa.Value, recs []callRecord) bool {
	was := c.exitView
	c.exitView = true
	wroteC := false
	for _, r := range recs {
		if r.big {
			// A BigInt's box's words, made of the BigInt.
			c.bigBoxWords(r.x.Args[1])
			c.a.Store(c.kvr(), c.spillDisp(r.at), scratchA)
			c.a.Store(c.kvr(), c.spillRefDisp(r.at), scratchC)
			wroteC = true
			continue
		}
		w := scratchA
		switch {
		case !r.num:
			// Nothing to write: the description finds both words.
		case remat(r.x) && !c.held(r.x, v):
			c.materialize(r.x, scratchA)
		default:
			w = c.gpr(r.x, scratchA)
		}
		// The record's slot of the frame (abi.CallRecord's At), the
		// call's alone: a ref record's one no spill takes, its pointer
		// word stored with no barrier, as the call's operands are, its
		// source lasting the call (README, "Native calls").
		if r.num {
			c.a.Store(c.kvr(), c.spillDisp(r.at), w)
			if !r.ref && !c.spillEntryClear(r.at) {
				c.a.StoreImm(c.kvr(), c.spillRefDisp(r.at), 0)
			}
		}
		if r.ref {
			if c.pointerWord(r.x, w) {
				wroteC = true
			}
			c.a.Store(c.kvr(), c.spillRefDisp(r.at), scratchB)
		}
	}
	c.exitView = was
	return wroteC
}

// call calls natively the function a call calls, if it is one of those it
// was seen to call (ssa's OpCall), as V8's code calls another's, and goes
// on after it with the result: the callee's frame is made in the VM's
// stack and its context is the next one; it returns here (returnNative).
// Nothing is written to this frame: what is used after the call is in
// memory, spilled (allocate), and kept, if read from a cell (ssa's
// keep.go). The call's state is described instead (abi.CallState): each
// slot that is not the frame's as it is, by where its words are after the
// call -- a spill or save slot, a constant, a slot holding its value from
// entry, a keep cell -- or, where they are nowhere else, recorded at the
// call (abi.RecordDirect), for Go to make the frame from if the callee
// leaves native code (abi.Context.Live); the callee's arguments are copied
// from there. Which function it calls is looked for twice: before,
// among what each needs, and after, from the callee's record. Anything
// that does not allow the call fails the guard: Go makes it.
func (c *compiler) call(v *ssa.Value, guard guardTo) {
	sites, s := v.Calls(), v.State
	if len(sites) == 0 {
		c.a.Jmp(c.stubLabel(s, exitKind(v.Aux)))
		return
	}
	// A call in tail position with its inlined frame left out
	// (ssa.Value's LeftOut): described by the state at that frame's own
	// call, its callee in the frame's level, as many contexts on as that
	// state is inlined deep; every way it is not made natively leaves at
	// its own state, the frame's, where the interpreter makes it -- no call
	// of Go, which would make the frame's frames.
	ds := s
	leftOut := v.LeftOut()
	if leftOut != nil {
		ds = leftOut
	}
	c.callV, c.callTop = v, c.a.NewLabel()
	c.a.Bind(c.callTop)
	defer func() { c.callV, c.allocDone, c.callSkip = nil, 0, 0 }()
	site := sites[0]
	// A call of a function made from an inlined frame gives its callee a
	// depth as many frames further on as it is inlined deep (callSkipOf,
	// calleeDepth), its callee in the next context all the same; every
	// way it does not make it natively leaves the frame, Go making the
	// frames it is in (ssa.InlineState), as at any of their exits.
	if ds.Inline != nil && site.Go == 0 && !site.Push && !site.Pop && !site.Alloc && !site.Receiver && !site.Literal {
		c.callSkip = callSkipOf(ds)
	}
	vs := int32(c.enc.ValueSize)
	if site.Alloc && site.Argc == 1 && c.enc.CallGo != 0 && len(v.Args) <= abi.MaxGoArgs {
		c.allocDone = c.a.NewLabel()
	}
	if site.Go != 0 {
		c.goCall(v, site, guard)
		return
	}
	if site.Literal {
		// An object literal's object: its pool's next, as a built-in's
		// construction takes it (Alloc) -- its pool's cell cleared with Go's
		// write barrier while the collector marks (markingTake).
		c.movImm(scratchA, uint64(site.Pool))
		c.a.Load(scratchB, scratchA, abi.OffPoolCount)
		c.refillOnEmpty(site.Pool, guard)
		defer c.a.Bind(c.markingTake(v, site))
		if site.Argc == 0 {
			c.poolTakeLoaded(v, site)
			return
		}
		c.arrayLiteral(v, site, true)
		return
	}
	// The call's operands end the state's slots but for the arguments a
	// parameter list's prologue keeps past them (ssa.FrameState's Args).
	sp := s.Own() - s.Args
	calleeSlot := sp - site.Argc - 1
	var callee *ssa.Value
	if site.Accessor != ssa.AccessorNone || site.Super {
		// An accessor's getter or setter (ssa.AccessorSite): no function
		// among the operands, which are the receiver and a setter's value
		// -- the guards before the call found it is Callee's. A super()'s
		// (ssa.CallSite's Super): its arguments the operands on the stack,
		// its parent found by the running function's prototype
		// (superGuards).
		calleeSlot = sp - site.Argc
	} else {
		callee = v.Args[len(v.Args)-site.Argc-1]
	}
	join, generic := amd64.Label(0), false
	// goCold is the call Go makes in the call's place from native code,
	// out of line, which every way the call does not make it natively goes
	// to: one copy a call, where there had been one at each -- a callee
	// past the deepest context, one with no code, one none of the sites is
	// -- the same instructions each time.
	var goCold amd64.Label
	goColdUsed := false
	goCall := func() amd64.Label {
		if !goColdUsed {
			goCold, goColdUsed = c.a.NewLabel(), true
			gl, gf := encodeGuard(v, guard)
			c.addCold(amd64Cold{kind: amd64ColdCallGo, v: v, site: site, op: goCallWord(site), l0: goCold, l1: join, l2: gl, flags: gf})
		}
		return goCold
	}
	if !site.Alloc && !site.Receiver {
		// Natively, the collector marking or not: what the call writes --
		// the records, the callee's context and frame -- outlives none of
		// what it is written from, and overwrites what nothing reads again;
		// the result, which outlives the callee's frame it comes from, is
		// stored with Go's barrier while the collector marks (below), as is
		// what a push or a pop moves (push, pop). A receiver taken from a
		// pool is shaded first (poolShade). A call that does not make it
		// natively Go makes, where the code may call Go (join).
		if c.enc.CallGo != 0 && (len(v.Args) <= abi.MaxGoArgs || windowGoCall(v, site)) {
			join, generic = c.a.NewLabel(), true
		}
		if leftOut != nil {
			// Its misses exit (goCall's).
			goCold, goColdUsed = c.stubLabel(s, exitKind(v.Aux)), true
		}
		c.poolShade(sites)
		if generic {
			defer c.a.Bind(join)
		}
	}
	// A context, unless entry's OpFrameRoom (FrameLevels) already proved room
	// for this call's depth. A push or a pop takes none, native code making it
	// itself: any other function met there fails its check and leaves, where
	// Go's call at the deepest frame would run it, after which the code takes
	// no cell but an element's to have been written (ssa's movesElements).
	if !site.Push && !site.Pop && (c.f.GenEntry || c.f.FrameLevels < 1+c.callSkip) {
		if generic && c.callSkip == 0 && leftOut == nil {
			// None past the deepest the runtime has: the call is Go's, from
			// native code, which runs the callee in the existing tiers, the
			// code going on after it, as where its callee has no code -- a
			// recursion deeper than the contexts had left native code at its
			// deepest call, Go finishing the level in the interpreter. One
			// made from an inlined frame leaves it, its state not yet written.
			c.depthPast(int32(1+c.callSkip), abi.OffBoundsDepthLimit, scratchB, scratchC)
			c.a.Jcc(amd64.CondAE, goCall())
		} else {
			c.depthPast(int32(1+c.callSkip), abi.OffBoundsDepthLimit, scratchB, scratchC)
			guard.jump(amd64.CondAE)
		}
	}
	if site.Forward {
		// The frame's arguments, which its context holds but where Go
		// entered the code with more than it has room for
		// (abi.MaxGoArgs): Go makes that call, from the frame's.
		c.loadOwnArgc(scratchB)
		c.a.OpImm(amd64.Cmp, scratchB, abi.MaxGoArgs, true)
		if generic {
			c.a.Jcc(amd64.CondA, goCall())
		} else {
			guard.jump(amd64.CondA)
		}
	}
	// The callee is one of the functions, which has native code. A call
	// through Function.prototype.call is made of its one function, its
	// operands written where the callee has them (directOperand).
	if callee == nil {
		c.movImm(scratchC, uint64(site.Callee))
	} else {
		if callee.Shadow == nil && c.origin.At(callee) < 0 || site.Via != 0 && (len(sites) != 1 || site.Window == 0 && !c.operandsLive(s, calleeSlot-1)) {
			c.a.Jmp(c.stubLabel(s, exitKind(v.Aux)))
			return
		}
		c.cmpWord(c.gpr(callee, scratchA), c.enc.Object)
		guard.jump(amd64.CondNE)
		c.sourceRef(callee, guard)
	}
	checked := c.a.NewLabel()
	var grow amd64.Label
	growUsed := false
	// Past its sites, any other function, through its link
	// (genericCheck), from the root's frame or an inlined one's, its
	// callee's the next context (nextCtx) -- one left out at a call in
	// tail position too, its frame the callee's caller's, as for its
	// sites' functions: the call of several classes' methods deep in the
	// stack, Prefixes' normalize inlined in autoprefixer's checker, had
	// left at each function past them. A forwarding call's too, register
	// code's (genWindowForward).
	gen := generic && site.Generic && (site.Via == 0 || genericVia(site)) && site.Pool == 0 && !site.Push && !site.Pop && !site.Alloc && !site.Receiver &&
		!site.Literal && (!site.Forward || site.Window != 0) && vs == 16 && c.enc.HintSlotSize == 32
	genOnly := gen && len(sites) == 1 && site.Callee == 0 && site.ByCode == 0 && site.Table == 0
	if !gen && len(sites) == 1 && site.Callee == 0 && site.ByCode == 0 && site.Table == 0 && !site.Push && !site.Pop && !site.Alloc && !site.Receiver && !site.Super && site.Accessor == ssa.AccessorNone {
		c.a.Jmp(c.stubLabel(s, exitKind(v.Aux)))
		return
	}
	// A call of one function has its operands -- the function, the
	// receiver, the arguments -- written straight where the callee has
	// them (directOperand), not recorded: Go never reads them, as a callee
	// that leaves native code is finished from its own frame, and its
	// result replaces them (the VM's jitRegUnwind).
	// But a callee that reads its arguments past its parameters is given
	// all of them in its context (FrameArgs), copied from where the state
	// keeps them.
	direct, ops := len(sites) == 1 && !gen && !site.ArrowThis && !site.FrameArgs && !site.Forward && (site.ThisSlot < 0 || site.Method || site.Pool != 0 || site.Super || site.PlainThis), calleeSlot
	if site.Method {
		ops--
	}
	direct = direct && c.operandsLive(s, ops)
	// Register code's call (ssa.CallSite's Window): its operands are the
	// call's own values, which it writes to the callee's window whatever
	// function the checks find (below), its state's slots the caller's
	// registers, none of them the call's to skip.
	win := site.Window != 0
	if win {
		if !generic {
			// Each call Go makes where it does not make it natively: a
			// callee with no code, a context past the deepest.
			c.a.Jmp(c.stubLabel(s, exitKind(v.Aux)))
			return
		}
		direct = false
	}
	// The room check of such a call leaves the VM's stack's top in
	// scratchC, where nothing after it reads the callee, for the callee's
	// frame's address to be made of (topInC): a direct call's, or register
	// code's of one function.
	keepTop := (direct || win && len(sites) == 1 && !gen && !site.Push && !site.Pop && !site.Alloc && !site.Receiver) && site.Parent == 0 && site.Pool == 0
	var stub amd64.Label
	if !gen {
		stub = c.stubLabel(s, exitKind(v.Aux))
	}
	// A forwarding call's miss, past as many functions as it calls
	// natively (Generic), or of a receiver Go coerces, is Go's: it had
	// left native code at each such call.
	forwardGo := site.Forward && generic
	miss := stub
	if forwardGo && site.Generic {
		miss = goCall()
	}
	// Where a check of the function by its code goes on from the one before
	// it (byCode).
	var again amd64.Label
	for k, t := range sites {
		if genOnly {
			break
		}
		// The last function's checks fail straight to the stub, which a
		// jump past a jump had reached; it goes on to the call.
		last := k == len(sites)-1 && !gen
		next := miss
		if !last {
			next = c.a.NewLabel()
		}
		done := func() {
			if !last {
				c.a.Jmp(checked)
				c.a.Bind(next)
			}
		}
		want := t.Callee
		if t.Via != 0 {
			want = t.Via
		}
		if t.ByCode != 0 {
			again = c.byCode(t, again, byCodeNext(sites, k), next)
		} else if !(t.Super && len(sites) == 1) {
			c.cmpWord(scratchC, uint64(want))
			c.a.Jcc(amd64.CondNE, next)
		}
		if len(sites) > 1 || gen {
			// Which one, for its frame to be made for (abi.Context's
			// CallTarget): a closure checked by its code is no one object.
			c.a.StoreImm(c.kvr(), c.hvo(abi.LevelCallTarget), int32(k))
		}
		if t.Via != 0 {
			c.viaGuards(t, v.Args[0], guard)
		}
		if t.ArrowThis {
			c.arrowThis(t, next)
		}
		if t.Super {
			c.superGuards(t, v.Args[0], guard)
		}
		if t.Pop {
			// Array.prototype.pop, its fast path's.
			c.popGuards(t, v.Args[0], v.Known, guard)
			done()
			continue
		}
		if t.Push {
			// Array.prototype.push, its fast path's; an array with no room
			// for its values grown by push's leaf (pushGrow).
			room := guard
			if t.Argc > 0 && pushGrows(t, c.enc) {
				grow, growUsed = c.a.NewLabel(), true
				room = guardLabel(c, grow)
			}
			c.pushGuards(t, v.Args[0], v.Known, guard, room)
			done()
			continue
		}
		if t.Alloc || t.Receiver {
			// A built-in's construction with nothing to run: its object;
			// or an inlined construction's receiver.
			c.constructGuards(t, guard)
			if t.Alloc && t.Argc == 1 {
				c.lengthGuards(t, v.Args[len(v.Args)-1], guard)
			}
			done()
			continue
		}
		// No code native callers may call (abi.Context's nativeEntry 0) is
		// no reason to leave: Go runs the callee once its frame is made
		// (enterExit).
		if t.Coerce {
			// A receiver that is not an object is coerced, which Go does:
			// the method call's, or the first argument of a call through
			// Function.prototype.call, or a forwarding call's receiver.
			recv := v.Args[0]
			if t.Via != 0 || t.Forward {
				recv = v.Args[2]
			}
			c.cmpWord(c.gpr(recv, scratchA), c.enc.Object)
			if forwardGo || win && generic && c.callSkip == 0 && leftOut == nil {
				// Go coerces it, making the call from native code: register
				// code's -- a sloppy G.call(null, ...) -- had left native
				// code at every call.
				c.a.Jcc(amd64.CondNE, goCall())
			} else {
				guard.jump(amd64.CondNE)
			}
		}
		// Room in the VM's stack.
		if win {
			// The callee's window, or the arguments the call writes where
			// they are more than its registers (LocalCount): what its code
			// takes past the window, which each compile of it sets, the
			// context's StackEnd leaves room for below the VM's stack's end
			// (abi.Context's StackEnd), so that the check is of a constant:
			// the link's room, read at every call, had been two loads
			// more. scratchC keeps the callee, which a
			// construction's checks read, or else the stack's top.
			room := int32(max(t.LocalCount, 2+site.Argc))
			if t.FrameArgs {
				// A callee that keeps its arguments lays them in an
				// argument area past its registers (argsEntry): as many
				// slots more as the call gives.
				room += int32(windowArgc(t))
			}
			if keepTop {
				c.a.Load(scratchC, regCtx, abi.OffStackTop)
				c.a.Load(scratchC, scratchC, 0)
				c.a.Lea(scratchB, scratchC, room)
			} else {
				c.a.Load(scratchB, regCtx, abi.OffStackTop)
				c.a.Load(scratchB, scratchB, 0)
				c.a.OpImm(amd64.Add, scratchB, room, true)
			}
		} else if keepTop {
			c.a.Load(scratchC, regCtx, abi.OffStackTop)
			c.a.Load(scratchC, scratchC, 0)
			c.a.Lea(scratchB, scratchC, int32(t.LocalCount+t.MaxStack))
		} else {
			c.a.Load(scratchB, regCtx, abi.OffStackTop)
			c.a.Load(scratchB, scratchB, 0)
			c.a.OpImm(amd64.Add, scratchB, int32(t.LocalCount+t.MaxStack), true)
		}
		c.a.CmpMem(scratchB, regCtx, abi.OffStackEnd, true)
		guard.jump(amd64.CondA)
		if t.Parent != 0 {
			// A derived class's, made with its parent's code: the parent
			// super() would read, the callee's prototype, still that one.
			c.loadProtoPlain(scratchB, scratchC)
			c.cmpWord(scratchB, uint64(t.Parent))
			guard.jump(amd64.CondNE)
		}
		if t.Pool != 0 {
			c.constructGuards(t, guard)
		}
		done()
	}
	genTargets := len(sites)
	if genOnly {
		genTargets = 0
	}
	if gen {
		// A function none of them is, at a call that has met as many as it
		// calls natively: called natively all the same, through its link
		// (genericCheck), as V8's code makes a call its feedback has seen
		// too many functions at through the code the function points to;
		// or, one a generic call does not make, by Go from native code
		// (ssa.GoCall). Each had left native code: Vector's forEach, given
		// more callbacks than jitCallTargets in AWFY's DeltaBlue, at each
		// call of them. A miss at any other call leaves, as before: Go
		// learns there what to call natively, and a call Go made in its
		// place had AWFY's List run a tenth slower.
		miss := c.a.NewLabel()
		if genericVia(site) {
			// G.call(x, ...): the callee the realm's call, G the call's
			// receiver, which the generic check finds through its link.
			c.genericViaCallee(v, site, miss)
		}
		if site.Table != 0 {
			c.tableCheck(v, site, genTargets, checked, miss)
		} else {
			c.genericCheck(v, site, genTargets, checked, miss)
		}
		c.a.Bind(miss)
		if c.callSkip != 0 && leftOut == nil {
			// Made from an inlined frame, Go's call makes the frames of
			// the call's state (the VM's jitGoFrameCall), which the call
			// writes past its checks: on there, marked Go's, where the
			// generic case's dispatch sends it to Go's call. One left out
			// leaves (goCall's exit), as its misses do.
			c.a.StoreImm(c.kvr(), c.hvo(abi.LevelCallTarget), int32(genTargets+1))
			c.a.Jmp(checked)
		} else {
			c.a.Jmp(goCall())
		}
	}
	c.a.Bind(checked)
	if site.Push {
		c.push(v)
		if growUsed {
			pushed := c.a.NewLabel()
			c.a.Bind(pushed)
			c.addCold(amd64Cold{kind: amd64ColdPushGrow, v: v, site: site, l0: grow, l1: pushed})
		}
		return
	}
	if site.Pop {
		c.pop(v)
		return
	}
	if site.Alloc || site.Receiver {
		// Its checks made, nothing written: while the collector marks, its
		// pool's cell cleared with Go's write barrier.
		join := c.markingTake(v, site)
		if site.Alloc && site.Argc >= 2 {
			c.arrayLiteral(v, site, false)
		} else {
			c.poolTake(v, site)
		}
		c.a.Bind(join)
		if site.Alloc && site.Argc == 1 {
			c.allocLength(v, v.Args[len(v.Args)-1])
		}
		if c.allocDone != 0 {
			c.a.Bind(c.allocDone)
		}
		return
	}
	// The state, described (callState): every slot the frame does not hold
	// as it is, for Go to make the frame from if the callee leaves; the
	// call writes only the words of its records the caller's code keeps
	// nowhere else -- all of a call's operands' it does not write straight
	// where the callee has them, which it copies from there (words) -- and
	// the description's address.
	operands := -1
	if !direct && !win {
		operands = calleeSlot - 1
	}
	if site.Forward {
		// f, apply and the receiver: nothing below them.
		operands = calleeSlot
	}
	// Register code's call leaves out of its state the operands it
	// consumes (ssa.Value's Consumes): its window's registers the frame
	// reads no more, which a callee that leaves is
	// finished without -- each had been a record's words stored at every
	// call.
	skipLo, skipHi := 0, 0
	if direct {
		skipLo, skipHi = ops, sp
	}
	st, recs := c.callState(v, ds, skipLo, skipHi, site.Window, operands)
	// Register code's call of functions none of which reads its function
	// object leaves it out of the callee's window, for Go to find where it
	// makes a frame of the callee's level (windowCallees).
	callees, described := c.windowCallees(site, sites, gen)
	st.Callees, st.Which = described, len(sites) > 1 || gen
	recClobberedC := c.callRecords(v, recs)
	c.movImm(scratchA, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Store(regCtx, abi.OffCallState, scratchA)
	if goColdUsed && c.callSkip != 0 {
		// Its call of Go writes the state too (frameCallOut).
		at := len(c.frameRecs)
		c.frameRecs = append(c.frameRecs, recs...)
		c.frameCalls = append(c.frameCalls, frameCall{v: v, st: st, lo: at, hi: len(c.frameRecs)})
	}
	args, this := sp-site.Argc, calleeSlot-1
	if site.Via != 0 {
		// Through Function.prototype.call: the first argument is the
		// receiver.
		args, this = args+1, args
	}
	if site.Forward {
		// apply_arguments': f, apply, the receiver.
		this = sp - 1
	}
	// A receiver written straight into the callee's context: one it reads,
	// or a method call's, which a callee that does not read it has too --
	// a frame Go makes for it (jitRegGoCallNested, jitRegUnwind) shows it
	// in a stack trace, as the interpreter's does.
	receiver := direct && site.Pool == 0 && !site.Super && !site.PlainThis && (site.ThisSlot >= 0 || site.Method && this < sp)
	// Whether xScratch2 keeps the callee's frame's address (below).
	frameInX := false
	if win {
		// Register code's (ssa.CallSite's Window): the callee's window past
		// the VM's stack's top, its address in xScratch2 too, given the
		// call's operands straight from where the code has them, whatever
		// function the checks found -- the function in its register 0, a
		// method call's receiver in 1, the arguments from 2 -- and, in
		// setup, what each callee's own window needs besides. The stack's
		// top the room check left, if no record was written since
		// (callRecords uses scratchC).
		if !keepTop || recClobberedC {
			c.a.Load(scratchC, regCtx, abi.OffStackTop)
			c.a.Load(scratchC, scratchC, 0)
		}
		c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
		c.a.AddMem(scratchC, regCtx, abi.OffStackBase)
		c.a.MovQToX(xScratch2, scratchC)
		frameInX = true
		inC, m := true, 0
		switch {
		case site.Forward:
			// f.apply(x, arguments): f its function, where a callee reads
			// it (windowCallees), x its receiver; the arguments the
			// frame's, in its context (windowForward).
			if callees == nil {
				c.directOperand(v, v.Args[0], true, 0, &inC)
			}
			c.directOperand(v, v.Args[2], true, vs, &inC)
		case site.Via != 0:
			// G.call(x, ...) through Function.prototype.call (ssa.CallSite's
			// Via): G, the method call's receiver, its function, x its
			// receiver, the rest its arguments.
			c.directOperand(v, v.Args[0], true, 0, &inC)
			c.directOperand(v, v.Args[2], true, vs, &inC)
			for i := range site.Argc - 1 {
				c.directOperand(v, v.Args[3+i], true, int32(2+i)*vs, &inC)
			}
		case site.Super:
			// super(...): the arguments, past the this slot; the function
			// and the instance its receiver, in setup (windowSuper).
			for i := range site.Argc {
				c.directOperand(v, v.Args[1+i], true, int32(2+i)*vs, &inC)
			}
		case site.Accessor != ssa.AccessorNone:
			// A getter's or a setter's (ssa.AccessorSite's Call), of a
			// read or a write, which has no window of its own: the
			// function, where the callee reads it, the site's, the
			// receiver the read's or the write's object, a setter's value
			// its argument (windowAccessor).
			c.windowAccessor(v, site, callees == nil, &inC)
		default:
			if site.Method {
				m = 1
				c.directOperand(v, v.Args[0], true, vs, &inC)
			}
			if callees == nil {
				c.directOperand(v, v.Args[m], true, 0, &inC)
			}
			for i := range site.Argc {
				c.directOperand(v, v.Args[m+1+i], true, int32(2+i)*vs, &inC)
			}
		}
		if n := windowSlots(site); windowPastCallee(sites, n) {
			c.windowHighWater(n)
		}
	}
	if direct {
		// The callee's frame, past the VM's stack's top, in scratchC, which
		// the operands are written through; kept in xScratch2 as well,
		// which pointerWord does not use, where an operand's pointer word
		// is read (directOperand) or the arguments it is not given are
		// written (frame). A call of numbers had moved it there and back.
		argc := site.Argc
		if site.Via != 0 {
			argc--
		}
		for i := 0; i < site.Params && i < site.LocalCount; i++ {
			if i >= argc || !c.scalar(s.Slot(args+i)) {
				frameInX = true
			}
		}
		// The stack's top the room check left, if no record was written
		// since (callRecords uses scratchC).
		if !keepTop || recClobberedC {
			c.a.Load(scratchC, regCtx, abi.OffStackTop)
			c.a.Load(scratchC, scratchC, 0)
		}
		c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
		c.a.AddMem(scratchC, regCtx, abi.OffStackBase)
		if frameInX {
			c.a.MovQToX(xScratch2, scratchC)
		}
		inC := true
		// From the call's state, as its records are (exitView).
		was := c.exitView
		c.exitView = true
		for i := 0; i < site.Params && args+i < sp && i < site.LocalCount; i++ {
			c.directOperand(v, s.Slot(args+i), true, int32(i)*vs, &inC)
		}
		if receiver {
			c.directOperand(v, s.Slot(this), false, abi.OffThis, &inC)
		}
		c.exitView = was
	}
	// What is live across the call, in registers, is saved -- but what the
	// frame holds throughout (frameResident); nothing else is in a register
	// from here on but what the call makes.
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.frame != 0:
		case sv.float:
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		default:
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	// The callee makes its own frame and context at its call entry
	// (callEntry): the call writes what only it knows -- the arguments not
	// written yet, the receiver, a construction's, whether a call in tail
	// position may give the frame up -- and jumps there, with where it
	// returns to, the callee's closure and its link (abi.Context's
	// ReturnTo). A callee with no call entry (its link's entry 0: one not
	// compiled yet, or that native callers no longer call, the VM's
	// notNative) Go makes: called from native code, in code that calls Go,
	// native code going on after it at join -- entered from Go at its
	// start instead, the callee
	// had Go make the frame of every native level below it and finish each,
	// a call a few levels deep costing what all of them do; otherwise, and
	// for a generic call's, once its frame is made (enterExit).
	back := c.a.NewLabel()
	c.resumeUsed = true
	cs := amd64CallSetup{
		site:       site,
		st:         st,
		back:       c.tailReturn(v, st, back),
		vs:         vs,
		sp:         sp,
		calleeSlot: calleeSlot,
		this:       this,
		win:        win,
		direct:     direct,
		receiver:   receiver,
		frameInX:   frameInX,
		inPlace:    true,
	}
	// Where the callee has no code native callers call (its link's entry
	// 0), and the call is register code's of a function, plain or a
	// method's, made from the frame's own code: the handlers' linkIn
	// (linkTo), which makes the call natively by the register
	// interpreter's handlers on the level's native loop, else the call of
	// Go it was.
	var lk amd64LinkIn
	var lkp *amd64LinkIn
	if win && generic && linkInSite(site, c.enc) && c.callSkip == 0 && leftOut == nil {
		lk = amd64LinkIn{v: v, site: site, callees: callees, back: cs.back}
		lkp = &lk
		c.linkCont(lkp)
	}
	// noEntry is where the call goes from its written window for a callee
	// with no call entry: goCall's, the high water raised past the window
	// first (windowLeft).
	noEntry := goCall
	if win {
		var left amd64.Label
		made := false
		noEntry = func() amd64.Label {
			if !made {
				left, made = c.windowLeft(windowSlots(site), goCall()), true
			}
			return left
		}
	}
	// Which one the checks found (abi.Context's CallTarget).
	for i, t := range sites {
		if genOnly {
			break
		}
		next := c.a.NewLabel()
		if i < len(sites)-1 || gen {
			c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallTarget))
			c.a.OpImm(amd64.Cmp, scratchA, int32(i), true)
			c.a.Jcc(amd64.CondNE, next)
		}
		if t.Entry == 0 {
			// Not a function's (push, pop, a construction with nothing to
			// run), which the checks do not send here.
			c.a.Jmp(c.stubLabel(s, exitKind(v.Aux)))
			c.a.Bind(next)
			continue
		}
		c.movImm(callLink, uint64(t.Entry)-uint64(c.enc.LinkEntry))
		c.a.Load(scratchA, callLink, c.enc.LinkEntry)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		if generic {
			if lkp != nil {
				c.a.Jcc(amd64.CondE, c.linkTo(lkp, t, goCall))
			} else {
				c.a.Jcc(amd64.CondE, noEntry())
			}
			c.callSetupSite(&cs, t)
			c.calleeDepth()
			c.a.JmpMem(callLink, c.enc.LinkEntry)
			c.a.Bind(next)
			continue
		}
		none := c.a.NewLabel()
		c.a.Jcc(amd64.CondE, none)
		c.callSetupSite(&cs, t)
		c.calleeDepth()
		c.a.JmpMem(callLink, c.enc.LinkEntry)
		// A callee with no call entry: Go enters it (callEnter), its
		// setup emitted again from the cold path's own copy.
		csCopy := cs
		csCopy.inPlace = false
		c.cold = append(c.cold, func() {
			c.a.Bind(none)
			c.callSetupSite(&csCopy, t)
			if t.ByCode != 0 {
				c.a.Load(callObject, c.kvr(), c.hvo(abi.LevelCallCallee))
			} else {
				c.movImm(callObject, uint64(t.Callee))
			}
			c.callEnter()
		})
		c.a.Bind(next)
	}
	if gen {
		// A function none of them is (genericCheck): its frame made as its
		// link says, read from its link at run time.
		none := c.a.NewLabel()
		if c.callSkip != 0 && leftOut == nil {
			// A function the generic check did not take, from an inlined
			// frame: Go's call, its state written (above).
			c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallTarget))
			c.a.OpImm(amd64.Cmp, scratchA, int32(genTargets+1), true)
			c.a.Jcc(amd64.CondE, noEntry())
		}
		c.a.Load(callLink, regCtx, abi.OffCallLink)
		c.a.Load(scratchA, callLink, c.enc.LinkEntry)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		if win {
			// No code: Go's call, from native code, as a site's of a
			// callee with none is register code's -- no entry from Go of
			// its own, which nothing would jump to -- or the handlers'
			// linkIn's first.
			var noEntryLabel amd64.Label
			if lkp != nil {
				noEntryLabel = c.linkTo(lkp, nil, goCall)
			} else {
				noEntryLabel = noEntry()
			}
			c.a.Jcc(amd64.CondE, noEntryLabel)
			c.callSetupGen(&cs)
			c.calleeDepth()
			c.a.JmpMem(callLink, c.enc.LinkEntry)
		} else {
			c.a.Jcc(amd64.CondE, none)
			c.callSetupGen(&cs)
			c.calleeDepth()
			c.a.JmpMem(callLink, c.enc.LinkEntry)
			// No call entry: Go enters it, as a site's (above).
			csCopy := cs
			c.cold = append(c.cold, func() {
				c.a.Bind(none)
				c.callSetupGen(&csCopy)
				c.a.Load(callObject, c.kvr(), c.hvo(abi.LevelCallCallee))
				c.callEnter()
			})
		}
	}
	// The callee returned (returnNative), its result's words in retNum and
	// retRef: v, its pointer word kept (OpCallCell).
	c.bindCont(back)
	at := c.keepDisp(v.Index)
	if c.resultDropped(v) && !site.Super {
		// A result nothing uses, its keep cell's or the code's: stored
		// nowhere, nor tested for the collector's marking. The receiver a
		// construction would give for it is its frame's.
		c.restoreSaves(v)
		return
	}
	if givesReceiver(sites) {
		// A base constructor's construction's result, if not an object,
		// is its receiver -- a construction's new object, a super()'s
		// instance -- which the call wrote in the callee's window's
		// register 1. Every return (returnTail, returnTailTo, retPop)
		// leaves the ended window in R8. A derived constructor's result
		// is its own (derived_ret natively, Go's jitDerivedResult).
		object := c.a.NewLabel()
		c.movImm(scratchB, c.enc.Object)
		c.a.Op(amd64.Cmp, retNum, scratchB, true)
		c.a.Jcc(amd64.CondE, object)
		c.a.MovRR(retNum, scratchB)
		c.a.Load(retRef, amd64.R8, c.enc.ValueSize+c.enc.RefOffset)
		c.a.Bind(object)
	}
	if verifyResults && (site.Pool != 0 || site.Super) {
		// Whichever constructor ran, the result is an object.
		object := c.a.NewLabel()
		c.movImm(scratchB, c.enc.Object)
		c.a.Op(amd64.Cmp, retNum, scratchB, true)
		c.a.Jcc(amd64.CondE, object)
		c.a.Ud2()
		c.a.Bind(object)
	}
	// While the collector marks, the result's pointer word is stored with
	// Go's write barrier (refStore): the keep cell, and a super()'s This,
	// outlive the callee's frame the result comes from, which the next
	// native call overwrites with none.
	marked, stored := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	if site.Super {
		// The this it binds, the context's This, which an exit does not
		// write (the VM's jitDerivedFrame, jitBindThis).
		c.a.Store(c.ownBase(abi.LevelThis), c.ownDisp(abi.LevelThis, abi.OffThis+c.enc.RefOffset), retRef)
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis+c.enc.NumOffset), retNum)
	}
	c.a.Store(c.kvr(), at+c.enc.RefOffset, retRef)
	c.a.Store(c.kvr(), at+c.enc.NumOffset, retNum)
	c.a.Bind(stored)
	var superFlag uint8
	if site.Super {
		superFlag = 1
	}
	c.addCold(amd64Cold{kind: amd64ColdCallKeepMarked, l0: marked, l1: stored, i0: int32(v.Index), flags: superFlag})
	c.restoreSaves(v)
	c.setG(v, retNum)
}

// amd64CallSetup is what callSetupSite and callSetupGen read of the call
// being emitted (call): its site, its state, where it returns to (back),
// the value's size, the stack's top, the callee's and the receiver's
// slots, and how its operands are passed. Every field is set before the
// first setup is emitted and none changes after, so a copy emits what the
// call's own does: the cold path of a callee with no call entry (a site's
// where the call is not generic, the generic call's where it is through
// no window) keeps a copy of its own, made only there, which its closure
// captures in place of the call's, which stays on the stack.
type amd64CallSetup struct {
	_          [0]func()
	site       *ssa.CallSite
	st         *abi.CallState
	back       amd64.Label
	vs         int32
	sp         int
	calleeSlot int
	this       int
	win        bool
	direct     bool
	receiver   bool
	frameInX   bool
	inPlace    bool
}

// amd64LinkIn is a native call's way to the VM's linkIn (linkTo): the call
// v, its site, the functions its window leaves out (windowCallees), its
// continuation, and the description linkIn reads (goState), made once.
type amd64LinkIn struct {
	_       [0]func()
	v       *ssa.Value
	site    *ssa.CallSite
	callees []uintptr
	back    amd64.Label
	gs      *abi.GoCallState
}

// linkCont makes lk's description, the one the VM's linkIn is given
// (linkTo), and marks the call's continuation linked with it (callMarker),
// where the continuation is the call's own, not its lazy prefix.
func (c *compiler) linkCont(lk *amd64LinkIn) {
	lk.gs, _ = c.goState(goCallWord(lk.site), lk.v.Index, lk.v, nil)
	for i := range c.conts {
		if k := &c.conts[i]; k.cont == lk.back && k.cont != k.lazy {
			k.link = lk.gs
		}
	}
}

// linkTo is the cold path of the native call lk.v where its callee -- t, a
// site's, or for nil the function the generic check found -- has no call
// entry: where the level's context names a Region, the callee's function
// in its window's register 0 where the window leaves it out, the level's
// window and operands' first in the context (frameOut), the call of Go
// goCall makes in the In words' InLinkFail, and on to the VM's linkIn
// (abi.Encoding's LinkInRoutine) with the call's continuation in scratchA and its
// description in scratchC; else goCall's call of Go. The window's address
// is in xScratch2 (frameInX), the allocatable registers as at the call of
// Go, which linkIn goes on to with them where it does not make the call.
// The VM's stack's high water is raised past the window first
// (windowLeft's).
func (c *compiler) linkTo(lk *amd64LinkIn, t *ssa.CallSite, goCall func() amd64.Label) amd64.Label {
	l := c.a.NewLabel()
	var fl uint8
	if lk.callees != nil {
		fl = 1
	}
	c.addCold(amd64Cold{
		kind:  amd64ColdLinkTo,
		flags: fl,
		l0:    l,
		l1:    goCall(),
		l2:    lk.back,
		op:    uint64(uintptr(unsafe.Pointer(lk.gs))),
		site:  t,
		i0:    int32(windowSlots(lk.site)),
	})
	return l
}

// callSetupSite writes what the call of t knows of its callee's frame and
// context. It keeps callLink, the callee's link.
func (c *compiler) callSetupSite(cs *amd64CallSetup, t *ssa.CallSite) {
	const calleeCtx, locals, tmp, top, high2 = amd64.R8, amd64.R10, amd64.RBX, amd64.R12, amd64.R13
	if cs.win {
		c.callFrame(locals, cs.frameInX)
		if t.Forward {
			c.windowForward(t, locals, calleeCtx)
		} else {
			c.windowSetup(t, locals, top, high2)
			if t.FrameArgs {
				if cs.inPlace && t.Params == 2 {
					c.nextCtx(calleeCtx)
					c.storeImm(calleeCtx, abi.OffArgc, uint64(windowArgc(t))|abi.ArgcInPlace, top)
				} else {
					c.windowArgs(t, locals, calleeCtx, top)
				}
			}
		}
		if t.Tail {
			// Whether its calls in tail position may give its frame up
			// (abi.Context's TailFrame), as the call site says: set at
			// every call of such a callee, so that none reads a
			// flag an earlier frame in the context left -- a
			// construction's, which no tail call gives up.
			c.nextCtx(calleeCtx)
			c.storeImm(calleeCtx, abi.OffTailFrame, b2u(t.TailFrame), top)
			c.storeImm(calleeCtx, abi.OffFrameThis, 0, top)
		}
		if t.Pool != 0 {
			// A construction's receiver, the pool's last object, its cell
			// cleared, in the window's register 1 and the callee's
			// context's This, which the result is if not an object, and
			// its new.target there. A derived
			// constructor's is its instance (abi.Context's Instance),
			// its this unbound, the function whose code it is its
			// Function, which its super() reads; a class's with no
			// constructor of its own, run with its parent's code
			// (ssa.CallSite's Parent), has that function in register 0.
			c.nextCtx(calleeCtx)
			c.movImm(tmp, uint64(t.Pool))
			c.a.Load(top, tmp, abi.OffPoolCount)
			c.a.OpImm(amd64.Sub, top, 1, true)
			c.a.Store(tmp, abi.OffPoolCount, top)
			c.a.ShiftImm(amd64.Shl, top, 3, true)
			c.a.Op(amd64.Add, top, tmp, true)
			c.a.Load(high2, top, abi.OffPoolObjects)
			c.storeImm(top, abi.OffPoolObjects, 0, tmp)
			c.movImm(tmp, c.enc.Object)
			if t.Derived {
				c.a.Store(calleeCtx, abi.OffInstance+c.enc.RefOffset, high2)
				c.a.Store(calleeCtx, abi.OffInstance+c.enc.NumOffset, tmp)
				c.a.Store(locals, cs.vs+c.enc.RefOffset, high2)
				c.a.Store(locals, cs.vs+c.enc.NumOffset, tmp)
				c.storeImm(calleeCtx, abi.OffThis+c.enc.RefOffset, 0, tmp)
				c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Uninitialized, tmp)
				c.movImm(top, uint64(t.Callee))
				c.a.Store(calleeCtx, abi.OffNewTarget, top)
				if t.Parent != 0 {
					c.movImm(tmp, uint64(t.Parent))
					c.a.Store(calleeCtx, abi.OffFunction, tmp)
					c.a.Store(locals, c.enc.RefOffset, tmp)
					c.storeImm(locals, c.enc.NumOffset, c.enc.Object, tmp)
				} else {
					c.a.Store(calleeCtx, abi.OffFunction, top)
				}
			} else {
				c.a.Store(calleeCtx, abi.OffThis+c.enc.RefOffset, high2)
				c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, tmp)
				c.a.Store(locals, cs.vs+c.enc.RefOffset, high2)
				c.a.Store(locals, cs.vs+c.enc.NumOffset, tmp)
				c.storeImm(calleeCtx, abi.OffNewTarget, uint64(t.Callee), top)
				if t.Parent != 0 {
					c.a.Store(locals, c.enc.NumOffset, tmp)
					c.storeImm(locals, c.enc.RefOffset, uint64(t.Parent), tmp)
				}
			}
		}
		if t.Super {
			c.windowSuper(t, locals, calleeCtx, top, tmp)
		}
		if t.ByCode != 0 {
			c.a.Load(callClosure, regCtx, abi.OffCallClosure)
		} else {
			c.movImm(callClosure, uint64(t.Closure))
		}
		c.a.LeaLabel(callRet, cs.back)
		c.callWord()
		return
	}
	framed := false
	// The arguments, its parameters', past the receiver of a call
	// through Function.prototype.call; undefined in the others.
	argc, first := t.Argc, cs.sp-t.Argc
	if t.Via != 0 {
		argc, first = argc-1, first+1
	}
	if t.Forward {
		// The frame's own, as many as its context's Argc says: copied
		// from its Args (forwardArgs).
		argc = 0
		c.callFrame(locals, cs.frameInX)
		framed = true
		if t.FrameArgs {
			c.a.MovRR(calleeCtx, regCtx)
		}
		c.forwardArgs(t, locals, calleeCtx)
	}
	for i := 0; i < t.Params && i < t.LocalCount && !t.Forward; i++ {
		at := int32(i) * cs.vs
		if i < argc && cs.direct {
			continue
		}
		if !framed {
			c.callFrame(locals, cs.frameInX)
			framed = true
		}
		if i < argc {
			nb, nd, rb, rd := c.callWords(cs.st, first+i)
			c.a.Load(top, nb, nd)
			c.a.Store(locals, at+c.enc.NumOffset, top)
			c.a.Load(top, rb, rd)
			c.a.Store(locals, at+c.enc.RefOffset, top)
			continue
		}
		c.storeImm(locals, at+c.enc.NumOffset, c.enc.Undefined, top)
		c.storeImm(locals, at+c.enc.RefOffset, 0, top)
	}
	if t.Tail || t.Pool != 0 || t.Super || t.ArrowThis || t.PlainThis || t.FrameArgs || t.Function || (t.ThisSlot >= 0 || cs.site.Method) && !cs.direct || !cs.receiver {
		c.nextCtx(calleeCtx)
	}
	if t.Function && !t.Derived && !t.Super {
		// Its function object, which its code reads (abi.Context's
		// Function): a derived construction's and a super()'s are
		// written below.
		if t.ByCode != 0 {
			c.a.Load(top, c.kvr(), c.hvo(abi.LevelCallCallee))
		} else {
			c.movImm(top, uint64(t.Callee))
		}
		c.a.Store(calleeCtx, abi.OffFunction, top)
	}
	if t.FrameArgs && !t.Forward {
		// All its arguments and their count, which the frames Go makes
		// of its level have (abi.Context's Args).
		c.storeImm(calleeCtx, abi.OffArgc, uint64(argc), top)
		for i := range argc {
			at := abi.OffArgs + int32(i)*int32(unsafe.Sizeof(abi.GoArg{}))
			nb, nd, rb, rd := c.callWords(cs.st, first+i)
			c.a.Load(top, nb, nd)
			c.a.Store(calleeCtx, at+int32(unsafe.Offsetof(abi.GoArg{}.Num)), top)
			c.a.Load(top, rb, rd)
			c.a.Store(calleeCtx, at+int32(unsafe.Offsetof(abi.GoArg{}.Ref)), top)
		}
	}
	if t.Tail {
		// Whether its calls in tail position may give its frame up;
		// its frame Go makes, from its context, if it leaves.
		c.storeImm(calleeCtx, abi.OffTailFrame, b2u(t.TailFrame), top)
		c.storeImm(calleeCtx, abi.OffFrameThis, 0, top)
	}
	if t.Pool != 0 {
		// The receiver: the pool's last object, its cell cleared.
		c.movImm(tmp, uint64(t.Pool))
		c.a.Load(top, tmp, abi.OffPoolCount)
		c.a.OpImm(amd64.Sub, top, 1, true)
		c.a.Store(tmp, abi.OffPoolCount, top)
		c.a.ShiftImm(amd64.Shl, top, 3, true)
		c.a.Op(amd64.Add, top, tmp, true)
		c.a.Load(high2, top, abi.OffPoolObjects)
		c.storeImm(top, abi.OffPoolObjects, 0, tmp)
		if t.Derived {
			// A derived constructor's: its instance, its this unbound
			// until its super() binds it, and the function whose code
			// it is, whose parent its super() constructs with.
			c.a.Store(calleeCtx, abi.OffInstance+c.enc.RefOffset, high2)
			c.storeImm(calleeCtx, abi.OffInstance+c.enc.NumOffset, c.enc.Object, tmp)
			c.storeImm(calleeCtx, abi.OffThis+c.enc.RefOffset, 0, tmp)
			c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Uninitialized, tmp)
			c.storeImm(calleeCtx, abi.OffFunction, uint64(derivedFunction(t)), tmp)
		} else {
			c.a.Store(calleeCtx, abi.OffThis+c.enc.RefOffset, high2)
			c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Object, tmp)
		}
		// A construction's new.target, for Go to make its frame with.
		c.storeImm(calleeCtx, abi.OffNewTarget, uint64(t.Callee), top)
	} else if t.Super {
		// A super()'s: the instance its construction made, the
		// parent's receiver -- a derived parent's to bind, its this
		// unbound -- new.target handed on, and the function whose
		// code runs, the parent or the class it runs the code of.
		c.a.Load(top, c.ownBase(abi.LevelInstance), c.ownDisp(abi.LevelInstance, abi.OffInstance+c.enc.RefOffset))
		if t.Derived {
			c.a.Store(calleeCtx, abi.OffInstance+c.enc.RefOffset, top)
			c.storeImm(calleeCtx, abi.OffInstance+c.enc.NumOffset, c.enc.Object, tmp)
			c.storeImm(calleeCtx, abi.OffThis+c.enc.RefOffset, 0, tmp)
			c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Uninitialized, tmp)
		} else {
			c.a.Store(calleeCtx, abi.OffThis+c.enc.RefOffset, top)
			c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Object, tmp)
		}
		c.a.Load(top, c.ownBase(abi.LevelNewTarget), c.ownDisp(abi.LevelNewTarget, abi.OffNewTarget))
		c.a.Store(calleeCtx, abi.OffNewTarget, top)
		c.storeImm(calleeCtx, abi.OffFunction, uint64(derivedFunction(t)), top)
	} else if t.ArrowThis {
		// The this it captured (arrowThis).
		c.a.Load(high2, regCtx, abi.OffCallThis)
		c.a.Load(top, high2, c.enc.NumOffset)
		c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, top)
		c.a.Load(top, high2, c.enc.RefOffset)
		c.a.Store(calleeCtx, abi.OffThis+c.enc.RefOffset, top)
	} else if t.PlainThis && t.Global != 0 {
		// A sloppy callee's, called plainly: the global object.
		c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Object, top)
		c.storeImm(calleeCtx, abi.OffThis+c.enc.RefOffset, uint64(t.Global), top)
	} else if t.PlainThis {
		// A strict callee's, called plainly: undefined.
		c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Undefined, top)
		c.storeImm(calleeCtx, abi.OffThis+c.enc.RefOffset, 0, top)
	} else if (t.ThisSlot >= 0 || cs.site.Method || t.Forward) && !cs.direct {
		nb, nd, rb, rd := c.callWords(cs.st, cs.this)
		c.a.Load(top, nb, nd)
		c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, top)
		c.a.Load(top, rb, rd)
		c.a.Store(calleeCtx, abi.OffThis+c.enc.RefOffset, top)
	} else if !cs.receiver {
		// A plain call's receiver, undefined, as the interpreter's frame
		// has it.
		c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Undefined, top)
		c.storeImm(calleeCtx, abi.OffThis+c.enc.RefOffset, 0, top)
	}
	// The closure the checks found, or t's.
	if t.ByCode != 0 {
		c.a.Load(callClosure, regCtx, abi.OffCallClosure)
	} else {
		c.movImm(callClosure, uint64(t.Closure))
	}
	c.a.LeaLabel(callRet, cs.back)
	c.callWord()
}

// callSetupGen is callSetupSite for a function none of the sites is
// (genericCheck): its frame made as its link says, read from callLink at
// run time. It keeps callLink.
func (c *compiler) callSetupGen(cs *amd64CallSetup) {
	const calleeCtx, locals, tmp, top, high2 = amd64.R8, amd64.R10, amd64.RBX, amd64.R12, amd64.R13
	site := cs.site
	c.callFrame(locals, cs.frameInX)
	if cs.win && site.Forward {
		// f.apply(x, arguments)'s (genWindowForward); a callee that
		// keeps its arguments given the frame's, as a call compiled
		// for it gives them (forwardArgs).
		c.genWindowForward(locals, calleeCtx, top, tmp)
		kept := c.a.NewLabel()
		c.a.TestMem8(callLink, c.enc.LinkFlags, abi.LinkArgs)
		c.a.Jcc(amd64.CondE, kept)
		c.ownArgs(tmp)
		c.frameArgsCopy(calleeCtx, tmp, top, high2)
		c.a.Bind(kept)
		c.a.Load(callClosure, regCtx, abi.OffCallClosure)
		c.a.LeaLabel(callRet, cs.back)
		c.callWord()
		return
	}
	if cs.win {
		// Register code's (genWindowSetup); a callee that keeps its
		// arguments given them from its window, as a call compiled
		// for it gives them (windowArgs), where genericMask lets
		// such a callee through.
		c.genWindowSetup(site, locals, calleeCtx, top, tmp)
		if genericMask(site)&abi.LinkArgs == 0 {
			kept, copyArgs := c.a.NewLabel(), c.a.NewLabel()
			c.a.TestMem8(callLink, c.enc.LinkFlags, abi.LinkArgs)
			c.a.Jcc(amd64.CondE, kept)
			c.a.Load(top, callLink, c.enc.LinkParams)
			c.a.OpImm(amd64.Cmp, top, 2, true)
			c.a.Jcc(amd64.CondNE, copyArgs)
			c.storeImm(calleeCtx, abi.OffArgc, uint64(windowArgc(site))|abi.ArgcInPlace, top)
			c.a.Jmp(kept)
			c.a.Bind(copyArgs)
			c.windowArgsTo(windowArgc(site), locals, calleeCtx, top)
			c.a.Bind(kept)
		}
		c.a.Load(callClosure, regCtx, abi.OffCallClosure)
		c.a.LeaLabel(callRet, cs.back)
		c.callWord()
		return
	}
	c.a.MovRR(calleeCtx, regCtx)
	notail := c.a.NewLabel()
	c.a.Load(top, callLink, c.enc.LinkFlags)
	c.a.OpImm(amd64.And, top, abi.LinkTail, true)
	c.a.Jcc(amd64.CondE, notail)
	// No construction's (abi.LinkNotGeneric), nor an arrow's that
	// shares a derived constructor's this (genericCheck): its frame is
	// one a call in tail position gives up.
	c.storeImm(calleeCtx, abi.OffTailFrame, 1, top)
	c.storeImm(calleeCtx, abi.OffFrameThis, 0, top)
	c.a.Bind(notail)
	// The arguments, its parameters'.
	fill := c.a.NewLabel()
	first := cs.sp - site.Argc
	for i := 0; i < site.Argc; i++ {
		c.a.Load(top, callLink, c.enc.LinkParams)
		c.a.OpImm(amd64.Cmp, top, int32(i), true)
		c.a.Jcc(amd64.CondBE, fill)
		nb, nd, rb, rd := c.callWords(cs.st, first+i)
		c.a.Load(top, nb, nd)
		c.a.Store(locals, int32(i)*cs.vs+c.enc.NumOffset, top)
		c.a.Load(top, rb, rd)
		c.a.Store(locals, int32(i)*cs.vs+c.enc.RefOffset, top)
	}
	c.a.Bind(fill)
	// Undefined in its other parameters, from the arguments on; its
	// call entry makes its other locals undefined.
	loop, filled := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchA, uint64(site.Argc))
	c.a.Bind(loop)
	c.a.Load(tmp, callLink, c.enc.LinkParams)
	c.a.Op(amd64.Cmp, scratchA, tmp, true)
	c.a.Jcc(amd64.CondAE, filled)
	c.a.MovRR(top, scratchA)
	c.a.ShiftImm(amd64.Shl, top, 4, true)
	c.a.Op(amd64.Add, top, locals, true)
	c.storeImm(top, c.enc.NumOffset, c.enc.Undefined, high2)
	c.storeImm(top, c.enc.RefOffset, 0, high2)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.Jmp(loop)
	c.a.Bind(filled)
	// A method call's receiver, which its body may read; undefined for
	// a plain call's, a function that would coerce it not called so
	// (genericCheck); an arrow's, the this it captured.
	arrow, thisDone := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(top, callLink, c.enc.LinkFlags)
	c.a.OpImm(amd64.And, top, abi.LinkArrow, true)
	c.a.Jcc(amd64.CondNE, arrow)
	if site.Method {
		nb, nd, rb, rd := c.callWords(cs.st, cs.calleeSlot-1)
		c.a.Load(top, nb, nd)
		c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, top)
		c.a.Load(top, rb, rd)
		c.a.Store(calleeCtx, abi.OffThis+c.enc.RefOffset, top)
	} else {
		c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Undefined, top)
		c.storeImm(calleeCtx, abi.OffThis+c.enc.RefOffset, 0, top)
	}
	c.a.Jmp(thisDone)
	c.a.Bind(arrow)
	c.a.Load(tmp, regCtx, abi.OffCallThis)
	c.a.Load(top, tmp, c.enc.NumOffset)
	c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, top)
	c.a.Load(top, tmp, c.enc.RefOffset)
	c.a.Store(calleeCtx, abi.OffThis+c.enc.RefOffset, top)
	c.a.Bind(thisDone)
	c.a.Load(callClosure, regCtx, abi.OffCallClosure)
	c.a.LeaLabel(callRet, cs.back)
	c.callWord()
}

// headerEntry writes the level's header words an entry makes, past
// regStack, which it has set: its closure, cl's, and the closure's captured
// bindings, through cl, which it leaves holding them; no closures open on
// its locals; no cells of them until its start makes them (ssa.GoCells),
// whatever ran in the frame's slots before -- a pointer cleared without a
// write barrier, as the closure's is stored, as they were in the context;
// and no loop of a built-in's call under way.
func (c *compiler) headerEntry(cl amd64.Reg) { c.headerAt(regStack, cl, cl) }

// headerAt is headerEntry with the operands' first in base and the
// captured bindings loaded into t, which may be cl.
func (c *compiler) headerAt(base, cl, t amd64.Reg) {
	c.a.Store(base, c.hvo(abi.LevelClosure), cl)
	c.a.Load(t, cl, c.enc.ClosureUpvalues)
	c.a.Store(base, c.hvo(abi.LevelUpvalues), t)
	c.a.StoreImm(base, c.hvo(abi.LevelOpen), 0)
	if c.header[abi.LevelCells] >= 0 {
		c.a.StoreImm(base, c.hvo(abi.LevelCells), 0)
	}
	// The core's number word, the level's depth, which every entry's
	// caller passes it (regDepth); no loop of a built-in's call under way,
	// where the code makes such loops (abi.LevelLoop).
	c.a.Store(base, c.hvo(abi.LevelDepth), regDepth)
	if c.header[abi.LevelLoop] >= 0 {
		c.a.StoreImm(base, c.hvo(abi.LevelLoop), 0)
		c.a.StoreImm(base, c.hvo(abi.LevelLoopRef), 0)
	}
}

// derivedEntry has a derived constructor's call entry (ssa.Func's This)
// take into its header the words its native caller -- a construction, a
// super() -- wrote in its context for it: its this binding, its instance,
// its new.target and its function (abi.LevelThis, LevelInstance,
// LevelNewTarget, LevelFunction), and code with calls of itself in tail
// position its TailFrame and FrameThis -- the words of derivedWords its
// header lays. A pointer is stored as the context's was, plainly: the
// caller's operands keep it alive. It uses t.
func (c *compiler) derivedEntry(t0, t1, t2 amd64.Reg) {
	regs := [3]amd64.Reg{t0, t1, t2}
	var batch [3]derivedWord
	nb := 0
	flush := func() {
		for i := range nb {
			c.a.Load(regs[i], regCtx, batch[i].from)
		}
		for i := range nb {
			c.a.Store(c.kvr(), c.hvo(batch[i].w), regs[i])
		}
		nb = 0
	}
	for _, m := range c.derivedWords() {
		if c.header[m.w] < 0 {
			continue
		}
		batch[nb] = m
		nb++
		if nb == len(regs) {
			flush()
		}
	}
	if nb != 0 {
		flush()
	}
}

// areaArgc loads into r how many of the call's arguments the argument area
// holds (argsEntry): the context's Argc, as many as its Args hold at most
// (abi.MaxGoArgs) -- the handlers' bridge gives a count past them, and the
// code reads such a call's arguments through Go.
func (c *compiler) areaArgc(r amd64.Reg) {
	fits := c.a.NewLabel()
	c.a.Load(r, regCtx, abi.OffArgc)
	if c.callRegs() == 2 {
		c.a.OpImm(amd64.And, r, ^int32(abi.ArgcInPlace), true)
	}
	c.a.OpImm(amd64.Cmp, r, abi.MaxGoArgs, true)
	c.a.Jcc(amd64.CondBE, fits)
	c.movImm(r, abi.MaxGoArgs)
	c.a.Bind(fits)
}

// argsEntry lays the arguments of a call of code that keeps them
// (ssa.Func's FrameArgs) in its frame's argument area, past its
// registers at base, below its operands (callEntry laid regStack past
// it): every one the call gave, from the context's Args, where each way
// into the code writes them, the highest first; and their count in its
// header (abi.LevelArgc), before the entry fills its locals. A pointer is
// stored plainly, as the context's was: the caller's operands keep it
// alive. When inPlace is true and callRegs == 2, a caller that set
// abi.ArgcInPlace in Context.Argc has already placed the arguments at
// base[2..], so the copy loop is moved out of line. It uses scratchA,
// scratchB and the registers p and q, which the entry is done with.
func (c *compiler) argsEntry(base, p, q amd64.Reg, inPlace bool) {
	vs := int32(c.enc.ValueSize)
	num, ref := int32(unsafe.Offsetof(abi.GoArg{}.Num)), int32(unsafe.Offsetof(abi.GoArg{}.Ref))
	if unsafe.Sizeof(abi.GoArg{}) != 16 || vs != 16 {
		panic(fmt.Errorf("%w: an argument area of %d-byte values", ErrLayout, vs))
	}
	areaDisp := int32(c.callRegs()) * vs
	emitCopy := func(done amd64.Label) {
		loop := c.a.NewLabel()
		c.a.OpImm(amd64.Sub, q, vs, true)
		c.a.Jcc(amd64.CondB, done)
		// Copy each argument highest-first as two 8-byte scalar loads/stores using
		// indexed addressing rather than pointer bumps or 16-byte vector loads
		// (avoiding x86-64 store-to-load forwarding stalls after 8-byte caller stores).
		c.a.Bind(loop)
		c.a.LoadIdx(scratchB, regCtx, q, 1, abi.OffArgs+num)
		c.a.LoadIdx(scratchC, regCtx, q, 1, abi.OffArgs+ref)
		c.a.StoreIdx(base, q, 1, areaDisp+c.enc.NumOffset, scratchB)
		c.a.StoreIdx(base, q, 1, areaDisp+c.enc.RefOffset, scratchC)
		c.a.OpImm(amd64.Sub, q, vs, true)
		c.a.Jcc(amd64.CondAE, loop)
	}
	// q arrives holding the clamped byte count (areaArgc << 4) from callEntry / tailEntry.
	c.a.Load(scratchB, regCtx, abi.OffArgc)
	c.a.StoreImm(c.kvr(), c.hvo(abi.LevelArgcRef), 0)
	if inPlace && c.callRegs() == 2 {
		copyArgs, done := c.a.NewLabel(), c.a.NewLabel()
		c.a.TestImm(scratchB, abi.ArgcInPlace, false)
		c.a.Jcc(amd64.CondE, copyArgs)
		c.a.OpImm(amd64.And, scratchB, ^int32(abi.ArgcInPlace), true)
		c.a.Store(c.kvr(), c.hvo(abi.LevelArgc), scratchB)
		c.a.Bind(done)
		c.cold = append(c.cold, func() {
			c.a.Bind(copyArgs)
			c.a.Store(c.kvr(), c.hvo(abi.LevelArgc), scratchB)
			emitCopy(done)
			c.a.Jmp(done)
		})
		return
	}
	c.a.Store(c.kvr(), c.hvo(abi.LevelArgc), scratchB)
	done := c.a.NewLabel()
	emitCopy(done)
	c.a.Bind(done)
}

// argsShade stores again, while the collector marks, each pointer word
// argsEntry copied to the frame's argument area, with Go's write barrier
// (refStore), which shades it: argsEntry copies plainly, from the
// context's Args, which the collector does not see, into the VM's stack,
// which it may have scanned already, as the marking rule has native code
// store no pointer. Idle, the flag's test alone. The window is regLocals;
// inline where the entry is laid past the code's cold paths (tailEntry),
// else out of line. It uses the scratch registers; every register the code
// allocates is kept (refStore).
func (c *compiler) argsShade(inline bool) {
	vs := int32(c.enc.ValueSize)
	marked, done := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	shade := func() {
		c.a.Bind(marked)
		// Each argument the area holds, its count read again from the
		// context after each store: refStore keeps no scratch register.
		at := int32(c.callRegs())*vs + c.enc.RefOffset
		for k := int32(0); k < abi.MaxGoArgs; k++ {
			c.areaArgc(scratchB)
			c.a.OpImm(amd64.Cmp, scratchB, k, true)
			c.a.Jcc(amd64.CondBE, done)
			c.a.Lea(scratchA, regLocals, at+k*vs)
			c.a.Load(scratchC, scratchA, 0)
			c.refStore()
		}
		c.a.Jmp(done)
	}
	if inline {
		c.a.Jmp(done)
		shade()
	} else {
		c.cold = append(c.cold, shade)
	}
	c.a.Bind(done)
}

// calleeDepth sets regDepth to the depth word of the callee of the native
// call being emitted (abi.LevelDepth): the frame's own, its low bit
// clear, one frame more, and as many more as the frame the call is made
// from is inlined deep (callSkip), and one more again for a built-in's
// frame where the call is a loop's of it (abi.LevelLoop set), as the
// interpreter counts them; and one level more (abi.CallDepthAdd).
func (c *compiler) calleeDepth() {
	c.depthPlus(amd64.And, ^abi.DepthEntered, abi.CallDepthAdd(int64(1+c.callSkip)))
}

// genDepth is calleeDepth of the call that resumes a generator (genCall,
// genNextCall), which makes the frame of the realm's next and the
// generator's own (abi.GenFrames): the word says a generator's resumption is
// among the levels (abi.DepthGens), in as many instructions.
func (c *compiler) genDepth() {
	c.depthPlus(amd64.Or, abi.DepthEntered|abi.DepthGens, abi.GenDepthAdd(int64(abi.GenFrames+c.callSkip)))
}

// depthPlus is calleeDepth's and genDepth's: the frame's own word, its low
// bits set by op with bits, plus add and a built-in's loop's frame.
func (c *compiler) depthPlus(op amd64.ALU, bits int32, add int64) {
	c.a.Load(regDepth, c.kvr(), c.hvo(abi.LevelDepth))
	c.a.OpImm(op, regDepth, bits, true)
	c.a.OpImm(amd64.Add, regDepth, int32(add), true)
	if c.header[abi.LevelLoop] >= 0 && c.callSkip == 0 {
		none := c.a.NewLabel()
		c.a.CmpMemImm8(c.kvr(), c.hvo(abi.LevelLoop), 0)
		c.a.Jcc(amd64.CondE, none)
		c.a.OpImm(amd64.Add, regDepth, int32(abi.DepthFrames(1)), true)
		c.a.Bind(none)
	}
}

// calledNatively sets the flags for whether a native call entered the
// level, which CondE then says: its depth's low bit clear (abi.LevelDepth,
// which Go's entry, and Go taking a level over, sets), where the context's
// Live had said LiveCall.
func (c *compiler) calledNatively() {
	c.a.TestMem8(c.kvr(), c.hvo(abi.LevelDepth), 1)
}

// frameOut stores the level's window and operands' first (regLocals,
// regStack) in the context where native code leaves for Go -- a call of
// Go's routine, a store through the barrier's -- which the routine reads
// back on its way back: every level runs in the one context, so it holds
// no level's words of its own (F3-DESIGN 3).
func (c *compiler) frameOut() {
	c.a.Store(regCtx, abi.OffLocals, regLocals)
	c.a.Store(regCtx, abi.OffStack, regStack)
	// And the code's id (abi.Context's Code), the level's own, which no
	// entry stores now: an immediate, no register taken.
	c.a.StoreImm(regCtx, abi.OffCode, int32(c.f.Self))
}

// baseIndex loads into r the index in the VM's stack of the level's window
// (regLocals), where its frame begins: what the context's Base said while
// each level had a context of its own.
func (c *compiler) baseIndex(r amd64.Reg) {
	c.a.MovRR(r, regLocals)
	c.a.OpMem(amd64.Sub, r, regCtx, abi.OffStackBase, true)
	c.a.ShiftImm(amd64.Shr, r, 4, true)
}

// callWord sets the word the callee's entry writes as its frame record's
// call (frameRecord): an optimized caller's operands' first, regStack, by
// which Go finds the caller's frame from the record (the VM's
// jitRegWalk), its call's state being the one its continuation names
// (jit's SSACode.CallAt); the handlers' records hold the address of the
// caller's call in its register code there.
func (c *compiler) callWord() {
	c.a.MovRR(amd64.RBX, regStack)
}

// nextCtx loads into r the context the callee of the call being emitted
// runs in: the next, a call made from inlined frames' too, whose frames
// its depth counts (calleeDepth) and its call's state describes.
func (c *compiler) nextCtx(r amd64.Reg) {
	c.a.MovRR(r, regCtx)
}

// callWords locates a slot's words in the call's records or the frame.
func (c *compiler) callWords(st *abi.CallState, slot int) (nb amd64.Reg, nd int32, rb amd64.Reg, rd int32) {
	for i := range st.Records {
		if rec := &st.Records[i]; int(rec.Slot) == slot {
			at := c.recordSpill(rec)
			return c.kvr(), c.spillDisp(at), c.kvr(), c.spillRefDisp(at)
		}
	}
	if st.SharesSlot(slot) {
		panic(fmt.Errorf("%w: a call's operand it wrote no word of", ErrLayout))
	}
	nb, nd = c.slotAddr(slot, false, scratchC)
	rb, rd = c.slotAddr(slot, true, scratchC)
	return nb, nd, rb, rd
}

// callEnter branches to the shared fallback that enters a callee through Go.
func (c *compiler) callEnter() {
	if !c.enterUsed {
		c.enter, c.enterUsed = c.a.NewLabel(), true
	}
	c.a.Jmp(c.enter)
}

// callFrame computes the callee's frame address past the stack's top.
func (c *compiler) callFrame(locals amd64.Reg, framed bool) {
	if framed {
		c.a.MovQFromX(locals, xScratch2)
		return
	}
	c.a.Load(locals, regCtx, abi.OffStackTop)
	c.a.Load(locals, locals, 0)
	c.a.ShiftImm(amd64.Shl, locals, 4, true)
	c.a.AddMem(locals, regCtx, abi.OffStackBase)
}

// restoreSaves reads back what native call v saved (savesOf), or the frame
// holds.
func (c *compiler) restoreSaves(v *ssa.Value) { c.restoreSavesOf(v, true) }

// restoreSavesOf is restoreSaves, but for what only a call of Go's refusal
// reads after it (saved's cold), unless refused.
func (c *compiler) restoreSavesOf(v *ssa.Value, refused bool) {
	for _, sv := range c.savesOf(v) {
		if sv.cold && !refused {
			continue
		}
		if sv.frame != 0 {
			base, disp := c.slotAddr(sv.frame-1, false, scratchA)
			if sv.float {
				c.a.LoadSD(amd64.XReg(sv.reg), base, disp)
			} else {
				c.a.Load(amd64.Reg(sv.reg), base, disp)
			}
			continue
		}
		if sv.float {
			c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
		} else {
			c.spillLoad(amd64.Reg(sv.reg), sv.slot)
		}
	}
}

// goCall calls Go (ssa.CallSite's Go), as V8's code calls a runtime
// function: the operands' words to the context's GoArgs, as integers -- no
// pointer is stored, so the collector may mark meanwhile; each operand's
// source still holds it -- and what is live in registers saved, it jumps
// to callGo (abi.Encoding's CallGo), which comes back to back. Go wrote
// the result to the call's keep cell (OpCallCell); if it did nothing, the
// guard fails, and Go makes the operation. Go may have done anything, the
// collector included: the frame's registers are read again, and every
// store after it tests the collector's flag, as every store does.
func (c *compiler) goCall(v *ssa.Value, site *ssa.CallSite, guard guardTo) {
	if k, replace, ok := numberParts(site, len(v.Args), c.enc); ok && c.numberAt != v {
		// An operand's string where it is an int32, natively, alike
		// whether the collector marks or not.
		c.numberCall(v, site, guard, k, replace)
		return
	}
	if stringAdds(site, len(v.Args), c.enc) && c.numberAt != v {
		// A short string's sum natively, alike whether the collector marks
		// or not.
		c.stringAddCall(v, site, guard)
		return
	}
	if numbersAdd(site, v.Args, c.enc) && c.numberAt != v {
		c.addCall(v, site, guard)
		return
	}
	if (site.Copies != 0 || site.DefineNext || site.ArrayIter != 0 || site.Append) && len(v.Args) == 2 && c.enc.ValueSize == 16 && c.enc.WriteBarrier != 0 && c.enc.ShapeNext != 0 {
		// An object spread by the layouts where the VM has made one so
		// (copyProps), a literal's field along its shape's first
		// transition (defineNext), an array spread by its elements
		// (spreadElems), an element appended (appendElem), any other
		// Go's.
		// Each made alike whether the collector marks or not, its pointer
		// words stored through storeRef while it marks (byMarking).
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.goArg(v, abi.OffGoArgs, v.Args[0])
		c.goArg(v, abi.OffGoArgs+size, v.Args[1])
		c.byMarking(join, func(marking bool) {
			switch {
			case site.DefineNext:
				c.defineNext(v, site, slow, marking)
			case site.ArrayIter != 0:
				c.spreadElems(v, site, slow, marking)
			case site.Append:
				c.appendElem(v, slow, marking)
			default:
				c.copyProps(v, site, slow, marking)
			}
		})
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if restMakes(site, len(v.Args), c.enc) {
		// An object pattern's rest by its source's layout, where the VM has
		// made one so (restMake), alike whether the collector marks or not;
		// any other Go's.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		for i, x := range v.Args {
			c.goArg(v, abi.OffGoArgs+int32(i)*int32(unsafe.Sizeof(abi.GoArg{})), x)
		}
		c.byMarking(join, func(marking bool) { c.restMake(v, site, slow, marking) })
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if genForOfs(v, c.enc) {
		// A for...of's cursor over a generator native code takes from the
		// generator's room (genForOf); any other Go makes.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.genForOf(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if genMakes(v, c.enc) {
		// A call of a generator function whose generator native code
		// makes from its pool (genMake); any other Go makes.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.genMake(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if genNexts(v, c.enc) {
		// A call of a generator's next native code makes itself
		// (genNext); any other Go makes.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.genNext(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if site.StepResult && site.ResultShape != 0 && c.enc.IterState != 0 {
		// A loop's step's answer native code reads itself (stepResult);
		// any other Go makes.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.stepResult(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if forInStarts(site, len(v.Args), c.enc) {
		// A for...in's cursor native code takes from the runtime's last,
		// of the keys of its object's layout (forInStart); any other Go
		// makes.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.forInStart(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if site.Step && c.enc.IterState != 0 {
		// A loop's step over an array native code makes itself; any other
		// Go makes.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.iterStep(v, slow)
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if site.Go == ssa.GoKeyedWrite && len(v.Args) == 3 && c.enc.ValueSize == 16 && c.enc.WriteBarrier != 0 {
		// An array's element in its dense elements natively (keyedStore),
		// any other store Go's.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.keyedStore(v, slow)
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if argReads(site, c.f, c.enc) {
		// The function's own arguments, natively where its call wrote
		// them to its context (argRead), any other read Go's.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.argRead(v, site, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if keyedReads(site, len(v.Args), c.f, c.enc) {
		// An array's dense element, no hole, by an index or by a key
		// string the VM handed out for one, natively (keyedRead), any
		// other read Go's.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.keyedRead(v, slow)
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if site.Go == ssa.GoHas && site.Argc == 0 && len(v.Args) == 2 && c.enc.ValueSize == 16 {
		// An index of an array's dense elements, no hole, natively
		// (keyedHas), any other key Go's.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.keyedHas(v, slow)
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if lengthWrites(site, len(v.Args), c.enc) {
		// An array's length, natively where it shortens a dense array or
		// leaves it as it is (lengthWrite), by Go otherwise.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.lengthWrite(v, slow)
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if site.Go == ssa.GoClosure && site.Deep {
		// The root's closure left unmade, made where a call left out
		// takes it (ssa.CallSite's Deep): natively from its pool, or else
		// the call's exit, where the interpreter makes it -- never Go's
		// call, which makes a closure at the root's instruction on the
		// root's frame.
		stub := c.stubLabel(v.State, exitKind(v.Aux))
		if site.Pool == 0 {
			c.a.Jmp(stub)
			return
		}
		c.closureTake(v, site, stub)
		return
	}
	if site.Go == ssa.GoClosure && site.Pool != 0 {
		// Natively from its pool where it can be (closureTake), by Go
		// otherwise, which fills the pool again.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.closureTake(v, site, slow)
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.storeImm(regCtx, abi.OffGoArgs+c.enc.RefOffset, uint64(site.Pool), scratchA)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		return
	}
	if frameMades(site, c.f, c.enc) {
		// A rest parameter's array, an arguments object: natively from
		// its pool where the code runs as a native callee (frameMade), by
		// Go on the frame otherwise.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.frameMade(v, site, slow)
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		return
	}
	if site.Go == ssa.GoCells && site.Pool != 0 {
		// Natively from the function's pool where it can be (cellsTake),
		// by Go otherwise, which fills the pool again.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.cellsTake(v, site, slow)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.storeImm(regCtx, abi.OffGoArgs+c.enc.RefOffset, uint64(site.Pool), scratchA)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		return
	}
	if site.Go == ssa.GoClose && site.Pool != 0 {
		// Natively from the function's pool of cells where it can be
		// (cellsClose), by Go otherwise, which fills the pool again.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		if c.f.CellsBack && !c.f.CellsKept {
			// Nothing in a native call's frame of code whose cells go back
			// to their pool (ssa.Func's CellsBack): no closure has taken
			// them, to keep the old ones. A frame Go entered the code with
			// may have closures the interpreter made on its cells.
			c.calledNatively()
			c.a.Jcc(amd64.CondE, join)
		}
		c.cellsClose(v, site, slow)
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.storeImm(regCtx, abi.OffGoArgs+c.enc.RefOffset, uint64(site.Pool), scratchA)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		return
	}
	if site.Go == ssa.GoClose && !c.f.Cells {
		// Only while closures have captured the frame's locals
		// (abi.Context's Open): its result nothing reads. Code whose
		// captured locals are in cells of their own gives them fresh
		// ones at every scope's end, Open or not: a native callee's
		// closures capture cells no frame has open.
		skip := c.a.NewLabel()
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelOpen))
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondE, skip)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(skip)
		return
	}
	if site.Big && c.enc.BigFast != 0 {
		// Through the VM's routine for BigInts (abi.Encoding's BigFast).
		c.goCallBig = true
		defer func() { c.goCallBig = false }()
	}
	if createMakes(v, c.enc) {
		// Object.create's object from its pool (createMake); any other
		// the leaf's.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.createMake(v, slow, join)
		c.a.Bind(slow)
		c.leafCall(v, site)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if leafFast(site, c.enc) {
		c.leafCall(v, site)
		return
	}
	if goWindowSite(v, site) {
		// A built-in's call its site learned: its operands to the callee's
		// window, where Go calls it on them in place.
		c.goCallWindow(v, goOpWord(site), guard, false, site.Builtin)
		return
	}
	c.goCallOp(v, goOpWord(site), guard, false)
}

// createMake makes v, a leaf's call of Object.create of one argument
// (createMakes), where the argument is an object, the pool's prototype,
// and the pool has an object: the pool's next, made as the leaf makes
// one of that prototype, the call's result in its keep cell, the pool's
// cell cleared -- with Go's write barrier while the collector marks
// (markingTake) -- as V8's code allocates the object
// CreateObjectWithoutProperties would. Anything else goes to slow, the
// leaf's call, which fills the pool again (the VM's jitCreateFill). It
// goes on at done. It uses every scratch register.
func (c *compiler) createMake(v *ssa.Value, slow, done amd64.Label) {
	site := v.Calls()[0]
	x := v.Args[len(v.Args)-1]
	if x.Shadow == nil && c.origin.At(x) < 0 {
		// Never an object, null among them: the leaf's.
		c.a.Jmp(slow)
		return
	}
	fail := guardLabel(c, slow)
	c.cmpWord(c.gpr(x, scratchA), c.enc.Object)
	fail.jump(amd64.CondNE)
	c.sourceRef(x, fail)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.CmpMem(scratchC, scratchA, abi.OffPoolProto, true)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	join := c.markingTake(v, site)
	c.poolTakeLoaded(v, site)
	c.a.Bind(join)
	c.a.Jmp(done)
}

// leafCall calls a leaf (ssa.GoLeaf) through the VM's routine for them
// (abi.Encoding's LeafFast), as V8's code calls a fast API function: the
// receiver's and the arguments' words written to the context's operands
// -- not the function's, which Go takes from the call's description
// (abi.GoCallState's Leaf) -- what is live in registers saved, the
// description's address in RCX and where to come back in RAX, and a jump
// to the routine, which comes straight back, the result's number word in
// R11, or, where Go did nothing, to the refusal's code. Neither the code's
// routine of calls of Go nor Go's expansion of the call is on the way.
func (c *compiler) leafCall(v *ssa.Value, site *ssa.CallSite) {
	st, _ := c.goState(goOpWord(site), v.Index, v, nil)
	c.leafCallOf(v, st, v.Args, c.leafTarget(site))
}

// pushGrow is the call of a push whose array has no room for its values
// (pushGuards' room): push's leaf, the realm's Array.prototype.push at the
// site's Callee (the VM's jitLeafGo), which grows the array as the
// built-in does, and goes on after it, the receiver and the values written
// where a leaf's call writes them; refused, the call's exit. A push of one
// had left native code for its growth, for the interpreter to learn the
// room of the literal the array came from; native code's literal learns it
// itself (the VM's jitFillLiteral).
func (c *compiler) pushGrow(v *ssa.Value, site *ssa.CallSite) {
	ls := ssa.CallSite{Go: ssa.GoLeaf, Argc: site.Argc, Method: true}
	st, _ := c.goState(goOpWord(&ls), v.Index, v, nil)
	st.Leaf, st.Unused, st.Give = site.Callee, c.resultDropped(v), 0
	var opsBuf [8]*ssa.Value
	var ops []*ssa.Value
	if len(v.Args) <= len(opsBuf) {
		ops = opsBuf[:len(v.Args)]
	} else {
		ops = make([]*ssa.Value, len(v.Args))
	}
	ops[0], ops[1] = v.Args[1], v.Args[0]
	copy(ops[2:], v.Args[2:])
	c.leafCallOf(v, st, ops, c.enc.LeafFast)
}

// leafCallOf is leafCall of the leaf st describes, its operands ops: the
// function's, which it does not write, the receiver's, the arguments'.
func (c *compiler) leafCallOf(v *ssa.Value, st *abi.GoCallState, ops []*ssa.Value, target uint64) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	for i, x := range ops {
		if i != 0 {
			c.goArg(v, abi.OffGoArgs+int32(i)*size, x)
		}
	}
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.frame != 0:
			// Read back from the frame's slot, which holds it.
		case sv.float:
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		default:
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	back, fail := c.a.NewLabel(), c.a.NewLabel()
	left := c.goLeave()
	c.frameOut()
	c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
	c.a.LeaLabel(scratchA, back)
	c.movImm(scratchB, target)
	c.a.JmpReg(scratchB)
	c.a.Bind(back)
	c.leafRestore(v, false)
	// The result, in scratchB, kept before the charge, which uses it.
	c.setG(v, scratchB)
	c.goBack(left)
	stub := c.realStub(c.stubLabel(v.State, exitKind(v.Aux)))
	c.goFails = append(c.goFails, goFail{st, back, fail})
	c.c2Want(false, false)
	c.addCold(amd64Cold{kind: amd64ColdLeafFail, l0: fail, l1: stub, v: v})
}

// leafRestore reads back, after leaf call v, what the leaf's routine wrote
// over: the frame's registers and what v saved (restoreSavesOf), on the
// way back to the code where refused is false, and on the refusal's way
// to v's exit (amd64ColdLeafFail) where it is true.
func (c *compiler) leafRestore(v *ssa.Value, refused bool) {
	// The frame's registers first, which the frame's own slots are
	// read back through; what only the refusal reads only on its way.
	c.a.Load(regLocals, regCtx, abi.OffLocals)
	c.a.Load(regStack, regCtx, abi.OffStack)
	c.restoreSavesOf(v, refused)
}

// byMarking emits made, a path of a call of Go native code makes itself,
// for the collector idle, and, out of line, for it marking, where the
// path's stores of pointer words go through storeRef (ptrStore): either
// goes on at join, as the rule for the write barrier says
// (internal/jit/README.md): the same work whether the collector marks or
// not. made uses no value's register, only the context's GoArgs the
// operands' words are in, and constants. It uses scratchA.
func (c *compiler) byMarking(join amd64.Label, made func(marking bool)) {
	marked := c.a.NewLabel()
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	made(false)
	c.a.Jmp(join)
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		made(true)
		c.a.Jmp(join)
	})
}

// numberCall makes v, a call of Go one operand of which, k, native code
// converts to a string where it is an int32 (numberParts) with the routine
// the code's sites share (numberStringCall), as V8's code makes
// NumberToString. In line, the operand is tested -- no number, and the
// call is made as it was; for the call's result, a number no int32, a
// fraction among them, and it is the call too; an append's, which is
// seldom a number, tests the rest out of line -- and the int32 goes out of
// line, where the routine converts it: where
// replace, its string is v's result; otherwise it takes the operand's
// place among those the call is given, a call of its own out of line. The
// runtime's pool of strings run out, a call of Go fills it again and the
// conversion is made again, as an object pool's (poolRefill); where the
// routine leaves it, or Go does not fill the pool, the call in line.
func (c *compiler) numberCall(v *ssa.Value, site *ssa.CallSite, guard guardTo, k int, replace bool) {
	cold, call, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	x := v.Args[k]
	if remat(x) {
		c.materialize(x, scratchA)
	} else if w := c.gpr(x, scratchA); w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.cmpWord(scratchA, abi.NumberLimit)
	c.a.Jcc(amd64.CondAE, call)
	if replace {
		c.numberInt(call)
	}
	c.a.Jmp(cold)
	c.addCold(amd64Cold{kind: amd64ColdNumberSite, l0: cold, l1: call, l2: done, v: v, site: site, i0: int32(k), flags: uint8(b2u(replace))})
	c.a.Bind(call)
	c.numberAt = v
	c.goCall(v, site, guard)
	c.numberAt = nil
	c.a.Bind(done)
}

// numberSite is numberCall's code out of line, which goes on at done, or
// at call, the call in line.
func (c *compiler) numberSite(v *ssa.Value, site *ssa.CallSite, k int, replace bool, call, done amd64.Label) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	keep := c.keepDisp(v.Index)
	at := abi.OffGoArgs + int32(k)*size
	top, made, refill := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	convert := func() {
		if replace {
			c.goArg(nil, at, v.Args[k])
			c.numberTo(at, frameSlot(keep, c.hdrNumberOutCtx))
		} else {
			for i, x := range v.Args {
				c.goArg(nil, abi.OffGoArgs+int32(i)*size, x)
			}
			c.numberTo(at, at)
		}
	}
	answered := func() {
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondE, made)
		c.a.OpImm(amd64.Cmp, scratchA, numberRefill, true)
		c.a.Jcc(amd64.CondNE, call)
	}
	if replace {
		// The int32 the test in line found: the routine past its tests.
		c.numberToInt(at, frameSlot(keep, c.hdrNumberOutCtx))
	} else {
		// A number appended to a string alone, any other sum Go's, and an
		// int32 alone, any other number Go's to convert: tested here, out
		// of line, where an append's operand is seldom a number.
		w := scratchB
		if remat(v.Args[0]) {
			c.materialize(v.Args[0], scratchB)
		} else {
			w = c.gpr(v.Args[0], scratchB)
		}
		c.cmpWord(w, c.enc.String)
		if numbersAdd(site, v.Args, c.enc) {
			// Two numbers, their sum (addNumbers).
			str := c.a.NewLabel()
			c.a.Jcc(amd64.CondE, str)
			c.addNumbers(v, call, done)
			c.a.Bind(str)
		} else {
			c.a.Jcc(amd64.CondNE, call)
		}
		c.numberInt(call)
		convert()
	}
	answered()
	c.a.Bind(refill)
	c.a.Load(scratchA, regCtx, abi.OffHost)
	c.a.Load(scratchA, scratchA, c.enc.HostNumberPool)
	c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchA)
	c.callGo(v, uint64(ssa.GoRefill), 0)
	c.a.Load(scratchB, regCtx, abi.OffGoStatus)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNE, call)
	c.a.Bind(top)
	convert()
	answered()
	c.a.Jmp(refill)
	c.a.Bind(made)
	if replace {
		c.a.Load(scratchA, c.kvr(), keep+c.enc.NumOffset)
		c.setG(v, scratchA)
	} else {
		c.goCallWritten(v, goOpWord(site), false)
	}
	c.a.Jmp(done)
}

// numberTo converts the value at the context's in to its string, where it
// is a number, at out, through the routine (numberStringCall): its
// answer in scratchA, 0 for made, numberGo for left to Go, numberRefill
// for the pool run out. It uses every scratch register.
// numberSlotAddr is, in scratchA, the address of the slot abi.Context's
// NumberSlots names at half (0, in; 4, out): an offset in the context, or,
// its top bit set, one from the operands' register, a keep cell's
// (frameSlot).
func (c *compiler) numberSlotAddr(half int32) {
	c.a.LoadS32(scratchA, regCtx, abi.OffNumberSlots+half)
	if half == 0 {
		// Input slot is always a context GoArgs offset.
		c.a.Op(amd64.Add, scratchA, regCtx, true)
		return
	}
	if !c.hdrNumberOutCtx {
		// Output slot is always a keep cell in the frame (regStack).
		c.a.Op(amd64.Add, scratchA, regStack, true)
		return
	}
	frame, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondS, frame)
	c.a.Op(amd64.Add, scratchA, regCtx, true)
	c.a.Jmp(done)
	c.a.Bind(frame)
	c.a.OpImm(amd64.And, scratchA, 0x7fffffff, true)
	c.a.Op(amd64.Add, scratchA, regStack, true)
	c.a.Bind(done)
}

func (c *compiler) numberTo(in, out int32) {
	c.numberRoutine()
	back := c.a.NewLabel()
	c.movImm(scratchB, numberSlots(in, out))
	c.a.LeaLabel(scratchA, back)
	c.a.Jmp(c.numberStr)
	c.a.Bind(back)
}

// blockTake takes the runtime's pool's next blank string (abi.Encoding's
// HostNumberPool) into xScratch0, or goes to ret1 where the runtime has no
// pool and to ret2 where the pool has run out; marking, the string is given
// first to the value at abi.Context's NumberSlots' high offset through
// storeRef (refStore), which keeps nothing in a register. The pool's cell
// keeps the string until the pool is filled again: a string given to Go as
// an operand is otherwise only in the context's GoArgs, which the collector
// does not see. It uses every scratch register.
func (c *compiler) blockTake(marking bool, ret1, ret2 amd64.Label) {
	c.a.Load(scratchC, regCtx, abi.OffHost)
	c.a.Load(scratchC, scratchC, c.enc.HostNumberPool)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, ret1)
	c.a.Load(scratchA, scratchC, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, ret2)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.Store(scratchC, abi.OffPoolCount, scratchA)
	c.a.LeaIdx(scratchC, scratchC, scratchA, 8, abi.OffPoolObjects)
	c.a.Load(scratchA, scratchC, 0)
	if !marking {
		c.a.MovQToX(xScratch0, scratchA)
		return
	}
	c.a.MovRR(scratchC, scratchA)
	c.numberSlotAddr(4)
	c.a.Lea(scratchA, scratchA, c.enc.RefOffset)
	c.refStore()
	c.numberSlotAddr(4)
	c.a.Load(scratchA, scratchA, c.enc.RefOffset)
	c.a.MovQToX(xScratch0, scratchA)
}

// wordIn is a register the word of x, a value, is in to be read: its own,
// or scratch.
func (c *compiler) wordIn(x *ssa.Value, scratch amd64.Reg) amd64.Reg {
	if remat(x) {
		c.materialize(x, scratch)
		return scratch
	}
	return c.gpr(x, scratch)
}

// wordX is dst = the word of x, a value, as a double, or with add dst += it:
// from its spill slot or the entry slot it is read from (isLazy) where it is
// in no register. It uses scratchA, and xScratch0 to add a register's.
func (c *compiler) wordX(dst amd64.XReg, x *ssa.Value, add bool) {
	if !remat(x) && !c.tableCell(x) {
		if c.isLazy(x) {
			if x.Op == ssa.OpLoadSlot {
				base, disp := c.slotAddr(x.Aux, false, scratchA)
				if add {
					c.a.AddSDMem(dst, base, disp)
				} else {
					c.a.LoadSD(dst, base, disp)
				}
				return
			}
		} else if l, ok := c.loc(x); ok && l.reg < 0 {
			if add {
				c.a.AddSDMem(dst, c.spillBase(), c.spillDisp(l.spill))
			} else {
				c.spillLoadSD(dst, l.spill)
			}
			return
		}
	}
	w := c.wordIn(x, scratchA)
	if add {
		c.a.MovQToX(xScratch0, w)
		c.a.SSEOp(amd64.AddSD, dst, xScratch0)
	} else {
		c.a.MovQToX(dst, w)
	}
}

// stringAddCall makes v, an addition of Go's of two operands that are no
// empty string's constant (stringAdds), as V8's StringAdd_CheckNone makes
// a short one: two flat strings, or a string and an int32, whose sum is
// short enough for a blank string of the runtime's pool, made in one,
// their bytes copied and the number's digits written, as Go's Concat and
// concatInt make it. In line, the operands' words are tested -- a string
// and a string, a string and a number -- and the strings' lengths in code
// units, the number an int32: anything else is the call as it was, in
// line. The rest is out of line (stringAddSite), through one routine the
// code's sites share (stringAddRoutine).
func (c *compiler) stringAddCall(v *ssa.Value, site *ssa.CallSite, guard guardTo) {
	call, done := c.a.NewLabel(), c.a.NewLabel()
	units := [2]int{-1, -1}
	for i := range 2 {
		if s, ok := constString(v.Args[i]); ok && asciiString(s) {
			units[i] = len(s)
		}
	}
	room := abi.NumberStringRoom
	if units[0] >= room || units[1] >= room {
		// A constant too long for the room: the call alone.
		c.numberAt = v
		c.goCall(v, site, guard)
		c.numberAt = nil
		return
	}
	// The operand's word in scratchA, and in a register to read alone.
	word := func(i int) {
		if w := c.wordIn(v.Args[i], scratchA); w != scratchA {
			c.a.MovRR(scratchA, w)
		}
	}
	wordIn := func(i int) amd64.Reg { return c.wordIn(v.Args[i], scratchA) }
	// The string operand i's length in code units in scratchA, its word in
	// scratchA at first; the pointer word read where it came from.
	length := func(i int) {
		c.pointerWord(v.Args[i], scratchA)
		c.a.Load(scratchA, scratchB, c.enc.StringLength)
	}
	// Where operand i is a string and the other a number: the number an
	// int32, the string's length at most room less a digit.
	strNum := func(s, n int, cold amd64.Label) {
		if units[s] < 0 {
			word(s)
			c.cmpWord(scratchA, c.enc.String)
			c.a.Jcc(amd64.CondNE, call)
			length(s)
			c.a.OpImm(amd64.Cmp, scratchA, int32(room-1), true)
			c.a.Jcc(amd64.CondA, call)
		}
		word(n)
		c.cmpWord(scratchA, abi.NumberLimit)
		c.a.Jcc(amd64.CondAE, call)
		c.numberInt(call)
		c.a.Jmp(cold)
	}
	colds := [3]amd64.Label{c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()}
	switch {
	case units[0] >= 0 && units[1] >= 0:
		// Two constants: Go's, which the compiler seldom leaves.
		c.a.Jmp(call)
	case units[0] >= 0:
		// "k" + x: a string, or a number.
		str := c.a.NewLabel()
		word(1)
		c.cmpWord(scratchA, c.enc.String)
		c.a.Jcc(amd64.CondE, str)
		strNum(0, 1, colds[1])
		c.a.Bind(str)
		length(1)
		c.a.OpImm(amd64.Cmp, scratchA, int32(room-units[0]), true)
		c.a.Jcc(amd64.CondA, call)
		c.a.Jmp(colds[0])
	case units[1] >= 0:
		// x + "k".
		str := c.a.NewLabel()
		word(0)
		c.cmpWord(scratchA, c.enc.String)
		c.a.Jcc(amd64.CondE, str)
		strNum(1, 0, colds[2])
		c.a.Bind(str)
		length(0)
		c.a.OpImm(amd64.Cmp, scratchA, int32(room-units[1]), true)
		c.a.Jcc(amd64.CondA, call)
		c.a.Jmp(colds[0])
	default:
		left, num := c.a.NewLabel(), c.a.NewLabel()
		c.cmpWord(wordIn(0), c.enc.String)
		c.a.Jcc(amd64.CondNE, left)
		c.cmpWord(wordIn(1), c.enc.String)
		c.a.Jcc(amd64.CondNE, num)
		// Two strings: their lengths' sum at most the room.
		word(0)
		length(0)
		c.a.MovQToX(xScratch2, scratchA)
		word(1)
		length(1)
		c.a.MovQFromX(scratchC, xScratch2)
		c.a.Op(amd64.Add, scratchA, scratchC, true)
		c.a.OpImm(amd64.Cmp, scratchA, int32(room), true)
		c.a.Jcc(amd64.CondA, call)
		c.a.Jmp(colds[0])
		c.a.Bind(num)
		strNum(0, 1, colds[1])
		// No string on the left: two numbers, out of line, or a number and
		// a string.
		other := c.a.NewLabel()
		c.addCold(amd64Cold{kind: amd64ColdAddNumbers, l0: left, l1: other, l2: done, v: v})
		c.a.Bind(other)
		strNum(1, 0, colds[2])
	}
	for k := range colds {
		c.addCold(amd64Cold{kind: amd64ColdStringAddSite, l0: colds[k], l1: call, l2: done, v: v})
	}
	c.a.Bind(call)
	c.numberAt = v
	c.goCall(v, site, guard)
	c.numberAt = nil
	c.a.Bind(done)
}

// addCall makes v, an addition of Go's no other of whose native forms asks
// what its operands are (numbersAdd) -- a string put before the one a
// binding holds --, the call, whose operands' writing asks of the left one
// whether it is a number (goArg): two numbers' sum then, out of line
// (addNumbers), for no test more.
func (c *compiler) addCall(v *ssa.Value, site *ssa.CallSite, guard guardTo) {
	done := c.a.NewLabel()
	c.numberAt, c.addAt, c.addDone = v, v, done
	c.goCall(v, site, guard)
	c.numberAt, c.addAt = nil, nil
	c.a.Bind(done)
}

// addNumbers makes v, an addition of Go's (numbersAdd), of two numbers: the
// site met a string once, and may meet none again. One test does for both
// operands: the word of a value that is no number is a NaN, so that the sum
// of the two words is ordered of two numbers alone -- anything else, and a
// NaN, is the call. The sum goes to v and, its pointer word nil, to its
// keep cell, as Go writes it, a string left there by a turn before cleared
// (refClearRoutine). It is entered with nothing in the scratch registers,
// goes on at done or at call, the call in line, and uses every scratch
// register.
func (c *compiler) addNumbers(v *ssa.Value, call, done amd64.Label) {
	keep := c.keepDisp(v.Index)
	c.wordX(xScratch2, v.Args[0], false)
	c.wordX(xScratch2, v.Args[1], true)
	c.a.SSEOp(amd64.UcomiSD, xScratch2, xScratch2)
	c.a.Jcc(amd64.CondP, call)
	w := scratchA
	if l := c.locAt(v); l.reg >= 0 {
		w = amd64.Reg(l.reg)
	}
	c.a.MovQFromX(w, xScratch2)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, w)
	c.setG(v, w)
	c.a.CmpMemImm8(c.kvr(), keep+c.enc.RefOffset, 0)
	c.a.Jcc(amd64.CondE, done)
	if !c.refClearUsed {
		c.refClear, c.refClearUsed = c.a.NewLabel(), true
		c.addCold(amd64Cold{kind: amd64ColdRefClear, l0: c.refClear})
	}
	c.a.Lea(scratchA, c.kvr(), keep+c.enc.RefOffset)
	c.a.LeaLabel(scratchB, done)
	c.a.Jmp(c.refClear)
}

// refClearRoutine is the routine the code's sums of numbers share
// (addNumbers) where the keep cell holds a string from before: it stores nil
// at scratchA, a pointer word's address, and goes on at scratchB.
func (c *compiler) refClearRoutine() {
	marked, back := c.a.NewLabel(), c.a.NewLabel()
	c.a.Store(regCtx, abi.OffNumberBack, scratchB)
	c.movImm(scratchC, 0)
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Store(scratchA, 0, scratchC)
	c.a.Jmp(back)
	c.a.Bind(marked)
	c.refStore()
	c.a.Bind(back)
	c.a.Load(scratchC, regCtx, abi.OffNumberBack)
	c.a.JmpReg(scratchC)
}

// stringAddSite is stringAddCall's code out of line: the operands to the
// context's GoArgs, the routine's answer v's result, the pool filled again
// where it ran out, the call in line otherwise.
func (c *compiler) stringAddSite(v *ssa.Value, call, done amd64.Label) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	keep := c.keepDisp(v.Index)
	if !c.stringAddUsed {
		c.stringAddStr, c.stringAddUsed = c.a.NewLabel(), true
		c.addCold(amd64Cold{kind: amd64ColdStringAddRoutine, l0: c.stringAddStr})
	}
	top, made, back := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(top)
	c.goArg(nil, abi.OffGoArgs, v.Args[0])
	c.goArg(nil, abi.OffGoArgs+size, v.Args[1])
	c.movImm(scratchB, numberSlots(0, frameSlot(keep, c.hdrNumberOutCtx)))
	c.a.Store(regCtx, abi.OffNumberSlots, scratchB)
	c.a.LeaLabel(scratchA, back)
	c.a.Jmp(c.stringAddStr)
	c.a.Bind(back)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, made)
	c.a.OpImm(amd64.Cmp, scratchA, numberRefill, true)
	c.a.Jcc(amd64.CondNE, call)
	c.a.Load(scratchA, regCtx, abi.OffHost)
	c.a.Load(scratchA, scratchA, c.enc.HostNumberPool)
	c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchA)
	c.callGo(v, uint64(ssa.GoRefill), 0)
	c.a.Load(scratchB, regCtx, abi.OffGoStatus)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNE, call)
	c.a.Jmp(top)
	c.a.Bind(made)
	c.a.Load(scratchA, c.kvr(), keep+c.enc.NumOffset)
	c.setG(v, scratchA)
	c.a.Jmp(done)
}

// stringAddRoutine is the routine stringAddSite's sites share, entered with
// where it goes back to in scratchA, the operands in the context's GoArgs 0
// and 1, a string or an int32 each, the keep cell of the sum in
// abi.Context's NumberSlots' high half: each operand's bytes -- a flat
// string's, not one a loop builds, or an int32's digits, counted -- their
// sum at most a blank string's room, neither empty, no pair of surrogates
// split across the join, a blank string of the runtime's pool taken
// (blockTake), the bytes copied and the digits written into it, its
// lengths and flags written as Go's Concat writes them, and the string
// given to the keep cell. Its counts are kept in abi.Context's
// NumberTemps. Every pointer word stored goes through storeRef while the
// collector marks (ptrStore): the same work otherwise. It answers in
// scratchA as numberStringCall does and uses every scratch register.
func (c *compiler) stringAddRoutine() {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	arg := func(i int) int32 { return abi.OffGoArgs + int32(i)*size }
	tmp := func(i int) int32 { return abi.OffNumberTemps + int32(i)*8 }
	const tLen0, tLen1, tUnits, tFlags = 0, 1, 2, 3
	const flagNotASCII, flagStartsLow, flagEndsHigh, flagLeftHigh = 1, 2, 4, 8
	ret0, ret1, ret2, back := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	flag := func(bit int32) {
		c.a.Load(scratchA, regCtx, tmp(tFlags))
		c.a.OpImm(amd64.Or, scratchA, bit, true)
		c.a.Store(regCtx, tmp(tFlags), scratchA)
	}
	byteSet := func(base amd64.Reg, disp int32, bit int32) {
		skip := c.a.NewLabel()
		c.a.LoadU8(scratchB, base, disp)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondE, skip)
		flag(bit)
		c.a.Bind(skip)
	}
	c.a.Store(regCtx, abi.OffNumberBack, scratchA)
	c.storeImm(regCtx, tmp(tUnits), 0, scratchA)
	c.storeImm(regCtx, tmp(tFlags), 0, scratchA)
	for i := range 2 {
		num, next := c.a.NewLabel(), c.a.NewLabel()
		c.a.Load(scratchA, regCtx, arg(i)+c.enc.NumOffset)
		c.cmpWord(scratchA, c.enc.String)
		c.a.Jcc(amd64.CondNE, num)
		c.a.Load(scratchC, regCtx, arg(i)+c.enc.RefOffset)
		c.a.Load(scratchB, scratchC, c.enc.StringLeft)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondNE, ret1)
		c.a.LoadU8(scratchB, scratchC, c.enc.StringBuilding)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondNE, ret1)
		c.a.Load(scratchB, scratchC, c.enc.StringData+8)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondE, ret1)
		c.a.Store(regCtx, tmp(i), scratchB)
		c.a.Load(scratchB, scratchC, c.enc.StringLength)
		c.a.Load(scratchA, regCtx, tmp(tUnits))
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.a.Store(regCtx, tmp(tUnits), scratchA)
		ascii := c.a.NewLabel()
		c.a.LoadU8(scratchB, scratchC, c.enc.StringASCII)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondNE, ascii)
		flag(flagNotASCII)
		c.a.Bind(ascii)
		if i == 0 {
			byteSet(scratchC, c.enc.StringStartsLow, flagStartsLow)
			c.a.Load(scratchC, regCtx, arg(0)+c.enc.RefOffset)
			byteSet(scratchC, c.enc.StringEndsHigh, flagLeftHigh)
		} else {
			// A pair joined: Go's (Concat).
			low := c.a.NewLabel()
			c.a.LoadU8(scratchB, scratchC, c.enc.StringStartsLow)
			c.a.Op(amd64.Test, scratchB, scratchB, false)
			c.a.Jcc(amd64.CondE, low)
			c.a.Load(scratchA, regCtx, tmp(tFlags))
			c.a.OpImm(amd64.And, scratchA, flagLeftHigh, true)
			c.a.Jcc(amd64.CondNE, ret1)
			c.a.Bind(low)
			c.a.Load(scratchC, regCtx, arg(1)+c.enc.RefOffset)
			byteSet(scratchC, c.enc.StringEndsHigh, flagEndsHigh)
		}
		c.a.Jmp(next)
		// An int32's digits and its sign, counted.
		c.a.Bind(num)
		c.cmpWord(scratchA, abi.NumberLimit)
		c.a.Jcc(amd64.CondAE, ret1)
		c.numberInt(ret1)
		c.digitCount()
		c.a.Store(regCtx, tmp(i), scratchC)
		c.a.Load(scratchA, regCtx, tmp(tUnits))
		c.a.Op(amd64.Add, scratchA, scratchC, true)
		c.a.Store(regCtx, tmp(tUnits), scratchA)
		c.a.Bind(next)
	}
	c.a.Load(scratchA, regCtx, tmp(tLen0))
	c.a.AddMem(scratchA, regCtx, tmp(tLen1))
	c.a.OpImm(amd64.Cmp, scratchA, abi.NumberStringRoom, true)
	c.a.Jcc(amd64.CondA, ret1)
	marked := c.a.NewLabel()
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.a.TestMem8(scratchC, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	for _, marking := range []bool{false, true} {
		if marking {
			c.a.Bind(marked)
		}
		c.blockTake(marking, ret1, ret2)
		// The parts, from the room's start: a string's bytes, an int32's
		// digits, the next part's place in xScratch1.
		c.a.MovQFromX(scratchC, xScratch0)
		c.a.Lea(scratchC, scratchC, c.enc.NumberBlockBytes)
		c.a.MovQToX(xScratch1, scratchC)
		for i := range 2 {
			num, next := c.a.NewLabel(), c.a.NewLabel()
			c.a.Load(scratchA, regCtx, arg(i)+c.enc.NumOffset)
			c.cmpWord(scratchA, c.enc.String)
			c.a.Jcc(amd64.CondNE, num)
			c.a.Load(scratchA, regCtx, arg(i)+c.enc.RefOffset)
			c.a.Load(scratchA, scratchA, c.enc.StringData)
			c.a.Load(scratchB, regCtx, tmp(i))
			c.a.MovQFromX(scratchC, xScratch1)
			c.bytesCopy()
			c.a.MovQToX(xScratch1, scratchC)
			c.a.Jmp(next)
			c.a.Bind(num)
			c.numberInt(ret1)
			c.a.MovQFromX(scratchC, xScratch1)
			c.a.AddMem(scratchC, regCtx, tmp(i))
			c.a.MovQToX(xScratch1, scratchC)
			c.digitWrite(tmp(i))
			c.a.Bind(next)
		}
		// Its lengths and flags.
		c.a.MovQFromX(scratchC, xScratch0)
		c.a.Load(scratchA, regCtx, tmp(tLen0))
		c.a.AddMem(scratchA, regCtx, tmp(tLen1))
		c.a.Store(scratchC, c.enc.StringData+8, scratchA)
		c.a.Load(scratchA, regCtx, tmp(tUnits))
		c.a.Store(scratchC, c.enc.StringLength, scratchA)
		c.a.Load(scratchA, regCtx, tmp(tFlags))
		c.a.MovRR(scratchB, scratchA)
		c.a.OpImm(amd64.And, scratchB, flagNotASCII, true)
		c.a.OpImm(amd64.Xor, scratchB, 1, true)
		c.a.Store8(scratchC, c.enc.StringASCII, scratchB)
		c.a.MovRR(scratchB, scratchA)
		c.a.ShiftImm(amd64.Shr, scratchB, 1, true)
		c.a.OpImm(amd64.And, scratchB, 1, true)
		c.a.Store8(scratchC, c.enc.StringStartsLow, scratchB)
		c.a.ShiftImm(amd64.Shr, scratchA, 2, true)
		c.a.OpImm(amd64.And, scratchA, 1, true)
		c.a.Store8(scratchC, c.enc.StringEndsHigh, scratchA)
		if !marking {
			c.numberOut(false)
		} else {
			// Its pointer word given already (blockTake).
			c.numberSlotAddr(4)
			c.movImm(scratchB, c.enc.String)
			c.a.Store(scratchA, c.enc.NumOffset, scratchB)
		}
		c.a.Jmp(ret0)
	}
	c.a.Bind(ret0)
	c.movImm(scratchA, 0)
	c.a.Jmp(back)
	c.a.Bind(ret1)
	c.movImm(scratchA, numberGo)
	c.a.Jmp(back)
	c.a.Bind(ret2)
	c.movImm(scratchA, numberRefill)
	c.a.Bind(back)
	c.a.Load(scratchC, regCtx, abi.OffNumberBack)
	c.a.JmpReg(scratchC)
}

// digitCount has in scratchC how many bytes the int32 in scratchB's string
// has, its sign among them. It uses scratchA and scratchB.
func (c *compiler) digitCount() {
	positive, count, counted := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchC, 1)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNS, positive)
	c.a.ImulImm(scratchB, scratchB, -1, true)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.Bind(positive)
	c.movImm(scratchA, 10)
	c.a.Bind(count)
	c.a.Op(amd64.Cmp, scratchB, scratchA, true)
	c.a.Jcc(amd64.CondB, counted)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.ImulImm(scratchA, scratchA, 10, true)
	c.a.Jmp(count)
	c.a.Bind(counted)
}

// digitWrite writes the int32 in scratchB's string, of the length at the
// context's count, ending at the address in scratchC: its digits from the
// last, each the remainder of the quotient by ten made by the reciprocal's
// multiplication (numberMake's), and its sign before them. It uses every
// scratch register and xScratch2.
func (c *compiler) digitWrite(count int32) {
	positive, digit, unsigned := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNS, positive)
	c.a.ImulImm(scratchB, scratchB, -1, true)
	c.a.Bind(positive)
	c.a.Bind(digit)
	c.a.ImulImm(scratchA, scratchB, 0x66666667, true)
	c.a.ShiftImm(amd64.Shr, scratchA, 34, true)
	c.a.MovQToX(xScratch2, scratchA)
	c.a.LeaIdx(scratchA, scratchA, scratchA, 4, 0)
	c.a.Op(amd64.Add, scratchA, scratchA, true)
	c.a.Op(amd64.Sub, scratchB, scratchA, true)
	c.a.OpImm(amd64.Add, scratchB, '0', true)
	c.a.OpImm(amd64.Sub, scratchC, 1, true)
	c.a.Store8(scratchC, 0, scratchB)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNE, digit)
	// One place left before the digits: the sign's.
	c.a.MovQFromX(scratchA, xScratch1)
	c.a.Load(scratchB, regCtx, count)
	c.a.Op(amd64.Sub, scratchA, scratchB, true)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondE, unsigned)
	c.movImm(scratchB, '-')
	c.a.Store8(scratchA, 0, scratchB)
	c.a.Bind(unsigned)
}

// bytesCopy copies the scratchB bytes, at most 16, at the address in
// scratchA to the address in scratchC, which it leaves past them, reading
// none past the last: two moves of 8, of 4 or of 2 that may overlap, or
// one byte. It uses xScratch2.
func (c *compiler) bytesCopy() {
	small, tiny, one, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchB, 8, true)
	c.a.Jcc(amd64.CondB, small)
	c.a.LoadSD(xScratch2, scratchA, 0)
	c.a.StoreSD(scratchC, 0, xScratch2)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.LoadSD(xScratch2, scratchA, -8)
	c.a.StoreSD(scratchC, -8, xScratch2)
	c.a.Jmp(done)
	c.a.Bind(small)
	c.a.OpImm(amd64.Cmp, scratchB, 4, true)
	c.a.Jcc(amd64.CondB, tiny)
	c.a.LoadSS(xScratch2, scratchA, 0)
	c.a.StoreSS(scratchC, 0, xScratch2)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.LoadSS(xScratch2, scratchA, -4)
	c.a.StoreSS(scratchC, -4, xScratch2)
	c.a.Jmp(done)
	c.a.Bind(tiny)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.OpImm(amd64.Cmp, scratchB, 2, true)
	c.a.Jcc(amd64.CondB, one)
	c.a.MovQToX(xScratch2, scratchB)
	c.a.LoadU16(scratchB, scratchA, 0)
	c.a.Store16(scratchC, 0, scratchB)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.LoadU16(scratchB, scratchA, -2)
	c.a.Store16(scratchC, -2, scratchB)
	c.a.Jmp(done)
	c.a.Bind(one)
	c.a.LoadU8(scratchB, scratchA, 0)
	c.a.Store8(scratchC, 0, scratchB)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.Bind(done)
}

// numberToInt is numberTo of an int32 numberCall's test found, its bits in
// scratchA and itself in scratchB: the routine entered past its tests
// (numberStringCall's numberInt), the bits written to the value at in.
func (c *compiler) numberToInt(in, out int32) {
	c.numberRoutine()
	back := c.a.NewLabel()
	c.a.Store(regCtx, in+c.enc.NumOffset, scratchA)
	c.movImm(scratchC, numberSlots(in, out))
	c.a.Store(regCtx, abi.OffNumberSlots, scratchC)
	c.a.LeaLabel(scratchC, back)
	c.a.Store(regCtx, abi.OffNumberBack, scratchC)
	c.a.Jmp(c.numberInt32)
	c.a.Bind(back)
}

// numberRoutine has the code's routine of numberTo's sites
// (numberStringCall) emitted, out of line, once.
func (c *compiler) numberRoutine() {
	if c.numberUsed {
		return
	}
	c.numberStr, c.numberInt32, c.numberUsed = c.a.NewLabel(), c.a.NewLabel(), true
	c.addCold(amd64Cold{kind: amd64ColdNumberRoutine, l0: c.numberStr})
}

// numberStringCall is the routine numberTo's sites share, V8-like: of the
// value at the offset abi.Context's NumberSlots gives -- in scratchB at its
// entry, where it goes back to in scratchA -- a number that is an int32
// and not -0 takes its string from the runtime's (abi.Encoding's
// HostIntStrings, an integer below IntStrings', HostNumberStrings, the
// number string cache's entry at its low bits holding its bits), as V8's
// SmiToString takes its preallocated table's and its cache's; where the
// runtime has not made it yet, it is made, as V8's code makes a Smi's
// string on a miss (IntToDecimalString): its digits by the reciprocal of
// ten into a blank string of the runtime's pool (HostNumberPool) and its
// lengths written, then kept as Go's numberString keeps it -- in the
// table, or in the entry where it missed there last too (its candidate),
// the entry made its candidate otherwise. The string goes to the value at
// the other offset. Each pointer word it stores -- the string kept, the
// string given -- goes through storeRef while the collector marks
// (ptrStore), the same work otherwise. Anything else is Go's: no number, -0, NaN, an infinity,
// a fraction, an integer past int32 -- which V8 sends to its double cache
// and its runtime too -- and, where the runtime has no pool, a memory
// meter counting what it makes, a string not made yet. It answers in
// scratchA (numberTo) and uses every scratch register.
func (c *compiler) numberStringCall() {
	ret0, ret1, ret2, back := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	small, have, miss := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	hns := c.enc.HostNumberStrings
	c.a.Store(regCtx, abi.OffNumberSlots, scratchB)
	c.a.Store(regCtx, abi.OffNumberBack, scratchA)
	c.numberBits()
	c.cmpWord(scratchA, abi.NumberLimit)
	c.a.Jcc(amd64.CondAE, ret1)
	c.numberInt(ret1)
	c.a.Bind(c.numberInt32)
	c.a.OpImm(amd64.Cmp, scratchB, abi.IntStrings, true)
	c.a.Jcc(amd64.CondB, small)
	c.numberEntry()
	c.a.CmpMem(scratchA, scratchC, hns+abi.NumberStringKey, true)
	c.a.Jcc(amd64.CondNE, miss)
	c.a.Load(scratchC, scratchC, hns+abi.NumberStringText)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondNE, have)
	c.a.Jmp(miss)
	c.a.Bind(small)
	c.a.Load(scratchC, regCtx, abi.OffHost)
	c.a.Load(scratchC, scratchC, c.enc.HostIntStrings)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, ret1)
	c.a.LoadIdx(scratchC, scratchC, scratchB, 8, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondNE, have)
	// Not made yet: made here.
	c.a.Bind(miss)
	marked := c.a.NewLabel()
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.a.TestMem8(scratchC, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.numberMake(false, ret1, ret2)
	c.a.Jmp(ret0)
	c.a.Bind(marked)
	c.numberMake(true, ret1, ret2)
	c.a.Jmp(ret0)
	// Made already, in scratchC.
	c.a.Bind(have)
	haveMarked := c.a.NewLabel()
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, haveMarked)
	c.numberOut(false)
	c.a.Jmp(ret0)
	c.a.Bind(haveMarked)
	c.numberOut(true)
	c.a.Bind(ret0)
	c.movImm(scratchA, 0)
	c.a.Jmp(back)
	c.a.Bind(ret1)
	c.movImm(scratchA, numberGo)
	c.a.Jmp(back)
	c.a.Bind(ret2)
	c.movImm(scratchA, numberRefill)
	c.a.Bind(back)
	c.a.Load(scratchC, regCtx, abi.OffNumberBack)
	c.a.JmpReg(scratchC)
}

// numberBits loads the number word of the value numberStringCall
// converts into scratchA.
func (c *compiler) numberBits() {
	c.numberSlotAddr(0)
	c.a.Load(scratchA, scratchA, c.enc.NumOffset)
}

// numberInt has in scratchB the integer the number whose bits are in
// scratchA is, where it is an int32 and not -0, and goes to fail
// otherwise. It uses scratchC and xScratch2.
func (c *compiler) numberInt(fail amd64.Label) {
	c.a.MovQToX(xScratch2, scratchA)
	c.a.Cvttsd2si(scratchB, xScratch2)
	c.a.Cvtsi2sd(xScratch2, scratchB, true)
	c.a.MovQFromX(scratchC, xScratch2)
	c.a.Op(amd64.Cmp, scratchC, scratchA, true)
	c.a.Jcc(amd64.CondNE, fail)
	c.a.Movsxd(scratchC, scratchB)
	c.a.Op(amd64.Cmp, scratchC, scratchB, true)
	c.a.Jcc(amd64.CondNE, fail)
}

// numberEntry has in scratchC the address of the number string cache's
// entry of the integer in scratchB, less the cache's offset in the
// runtime (abi.Encoding's HostNumberStrings).
func (c *compiler) numberEntry() {
	c.a.MovRR(scratchC, scratchB)
	c.a.OpImm(amd64.And, scratchC, abi.NumberStrings-1, true)
	c.a.LeaIdx(scratchC, scratchC, scratchC, 2, 0)
	c.a.ShiftImm(amd64.Shl, scratchC, 3, true)
	c.a.AddMem(scratchC, regCtx, abi.OffHost)
}

// numberOut gives the string in scratchC to the value numberStringCall
// converts for (ptrStore). It uses every scratch register.
func (c *compiler) numberOut(marking bool) {
	c.numberSlotAddr(4)
	c.movImm(scratchB, c.enc.String)
	c.a.Store(scratchA, c.enc.NumOffset, scratchB)
	c.a.Lea(scratchA, scratchA, c.enc.RefOffset)
	c.ptrStore(marking)
}

// numberMake makes the string of the integer in scratchB, whose bits are
// in scratchA, numberStringCall's string not made yet, and gives it where
// it goes: to ret1 where the runtime has no pool, to ret2 where it has run
// out. The pool's next string is taken (blockTake); marking, the string
// goes where it is given first, read again from there after each store
// through storeRef, which keeps nothing in a register.
func (c *compiler) numberMake(marking bool, ret1, ret2 amd64.Label) {
	hns := c.enc.HostNumberStrings
	c.blockTake(marking, ret1, ret2)
	if marking {
		c.numberBits()
		c.numberInt(ret1)
	}
	// Its sign, then one place past its last digit for each power of ten
	// it reaches, and its digits from the last, each the remainder of the
	// quotient by ten made by the reciprocal's multiplication, exact below
	// 2^34/6.
	positive, count, counted, digit := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.MovQFromX(scratchC, xScratch0)
	c.a.Lea(scratchC, scratchC, c.enc.NumberBlockBytes)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNS, positive)
	c.movImm(scratchA, '-')
	c.a.Store8(scratchC, 0, scratchA)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.ImulImm(scratchB, scratchB, -1, true)
	c.a.Bind(positive)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.movImm(scratchA, 10)
	c.a.Bind(count)
	c.a.Op(amd64.Cmp, scratchB, scratchA, true)
	c.a.Jcc(amd64.CondB, counted)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.ImulImm(scratchA, scratchA, 10, true)
	c.a.Jmp(count)
	c.a.Bind(counted)
	c.a.MovQToX(xScratch1, scratchC)
	c.a.Bind(digit)
	c.a.ImulImm(scratchA, scratchB, 0x66666667, true)
	c.a.ShiftImm(amd64.Shr, scratchA, 34, true)
	c.a.MovQToX(xScratch2, scratchA)
	c.a.LeaIdx(scratchA, scratchA, scratchA, 4, 0)
	c.a.Op(amd64.Add, scratchA, scratchA, true)
	c.a.Op(amd64.Sub, scratchB, scratchA, true)
	c.a.OpImm(amd64.Add, scratchB, '0', true)
	c.a.OpImm(amd64.Sub, scratchC, 1, true)
	c.a.Store8(scratchC, 0, scratchB)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNE, digit)
	// Its length, in bytes and in code units alike.
	c.a.MovQFromX(scratchA, xScratch1)
	c.a.MovQFromX(scratchC, xScratch0)
	c.a.Op(amd64.Sub, scratchA, scratchC, true)
	c.a.OpImm(amd64.Sub, scratchA, c.enc.NumberBlockBytes, true)
	c.a.Store(scratchC, c.enc.StringData+8, scratchA)
	c.a.Store(scratchC, c.enc.StringLength, scratchA)
	// Kept: in the table, or in the cache's entry.
	table, candidate, kept := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.numberBits()
	c.numberInt(ret1)
	c.a.OpImm(amd64.Cmp, scratchB, abi.IntStrings, true)
	c.a.Jcc(amd64.CondB, table)
	c.numberEntry()
	c.a.CmpMem(scratchA, scratchC, hns+abi.NumberStringCandidate, true)
	c.a.Jcc(amd64.CondNE, candidate)
	c.a.Store(scratchC, hns+abi.NumberStringKey, scratchA)
	c.a.Lea(scratchA, scratchC, hns+abi.NumberStringText)
	c.a.MovQFromX(scratchC, xScratch0)
	c.ptrStore(marking)
	c.a.Jmp(kept)
	c.a.Bind(candidate)
	c.a.Store(scratchC, hns+abi.NumberStringCandidate, scratchA)
	c.a.Jmp(kept)
	c.a.Bind(table)
	c.a.Load(scratchC, regCtx, abi.OffHost)
	c.a.Load(scratchC, scratchC, c.enc.HostIntStrings)
	c.a.LeaIdx(scratchA, scratchC, scratchB, 8, 0)
	c.a.MovQFromX(scratchC, xScratch0)
	c.ptrStore(marking)
	c.a.Bind(kept)
	if !marking {
		c.a.MovQFromX(scratchC, xScratch0)
		c.numberOut(false)
		return
	}
	// Its pointer word given already.
	c.numberSlotAddr(4)
	c.movImm(scratchB, c.enc.String)
	c.a.Store(scratchA, c.enc.NumOffset, scratchB)
}

// ptrStore stores the pointer word in scratchC at the address in scratchA:
// as it is, or, marking, with Go's write barrier (refStore), which shades
// the word it overwrites and the one it writes. Marking, it uses every
// scratch register.
func (c *compiler) ptrStore(marking bool) {
	if !marking {
		c.a.Store(scratchA, 0, scratchC)
		return
	}
	c.refStore()
}

// keepObject writes the object whose pointer word is at the context's
// from, an operand's, as call v's result, to its keep cell (ptrStore). It
// uses every scratch register.
func (c *compiler) keepObject(v *ssa.Value, from int32, marking bool) {
	keep := c.keepDisp(v.Index)
	c.storeImm(c.kvr(), keep+c.enc.NumOffset, c.enc.Object, scratchB)
	c.a.Load(scratchC, regCtx, from)
	c.a.Lea(scratchA, c.kvr(), keep+c.enc.RefOffset)
	c.ptrStore(marking)
}

// copyProps makes the object spread v, of its target and its source
// (ssa.CallSite's Copies), as the VM's table of spreads by layout says
// (abi.CopyBits) -- both objects, the entry's for their shapes, room in the
// target's table for the values -- and goes to slow otherwise, having
// written nothing: the source's values at the entry's positions appended
// to the target's table, its length and its shape the entry's, as the VM's
// jitCopyFast makes it, as V8's CloneObjectIC copies a fast object by its
// map; while the collector marks, each pointer word -- the values', the
// shape's, the result's -- with Go's write barrier (ptrStore). The
// operands' words, which byMarking's caller wrote, and what the copy keeps
// between its steps, are in the context's GoArgs, integers the collector
// does not read, the operands kept by their sources. The result is the
// target, in the call's keep cell. It uses every scratch register.
func (c *compiler) copyProps(v *ssa.Value, site *ssa.CallSite, slow amd64.Label, marking bool) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	tgt, src := abi.OffGoArgs, abi.OffGoArgs+size
	// The copy's state: the entry, the values left, the next position,
	// where the next value goes, the source's values and the target's
	// length after.
	at := func(i int32) int32 { return abi.OffGoArgs + 2*size + i*8 }
	entry, left, next, dst, vals, length := at(0), at(1), at(2), at(3), at(4), at(5)
	// A source's record of its index keys, of one word: its values, the
	// pool of values the entry takes its copy's from, 1 for the record's
	// place in the target's table or 0, the values taken, the record's word
	// and the source's room for its values.
	rec, recPool, extra, taken, recBits, recRoom := at(6), at(7), at(8), at(9), at(10), at(11)
	// The room the target's record is given: its own allocation's for it,
	// or the pool's.
	newRoom := at(12)
	for _, o := range []int32{tgt, src} {
		c.a.Load(scratchA, regCtx, o+c.enc.NumOffset)
		c.cmpWord(scratchA, c.enc.Object)
		c.a.Jcc(amd64.CondNE, slow)
		c.a.Load(scratchB, regCtx, o+c.enc.RefOffset)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondE, slow)
	}
	// The entry for the source's shape, in scratchA, and the target's, in
	// scratchC: in scratchB.
	c.a.Load(scratchA, scratchB, c.enc.ObjectShape)
	c.a.Load(scratchC, regCtx, tgt+c.enc.RefOffset)
	c.a.Load(scratchC, scratchC, c.enc.ObjectShape)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU32(scratchB, scratchA, c.enc.ShapeNum)
	c.a.LoadU32(scratchC, scratchC, c.enc.ShapeNum)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, false)
	c.a.Op(amd64.Xor, scratchB, scratchC, false)
	c.a.OpImm(amd64.And, scratchB, 1<<abi.CopyBits-1, false)
	c.a.ShiftImm(amd64.Shl, scratchB, abi.CopyEntryShift, true)
	c.movImm(scratchC, uint64(site.Copies))
	c.a.Op(amd64.Add, scratchB, scratchC, true)
	c.a.CmpMem(scratchA, scratchB, abi.CopySrc, true)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchA, regCtx, tgt+c.enc.RefOffset)
	c.a.Load(scratchC, scratchA, c.enc.ObjectShape)
	c.a.CmpMem(scratchC, scratchB, abi.CopyFrom, true)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Store(regCtx, entry, scratchB)
	// A source with a record of its index keys (abi.CopyRec): the record,
	// of one word, and a target with none, no watched prototype. Its
	// values go to the room the target's own allocation has for them
	// (ObjectRecBlock), as many as it has indices, where that holds them;
	// else to values from the entry's pool, as many as its room, which is
	// no more than the pool's records', one in the pool.
	noRec := c.a.NewLabel()
	c.a.StoreImm(regCtx, rec, 0)
	c.a.StoreImm(regCtx, extra, 0)
	c.a.LoadU32(scratchC, scratchB, abi.CopyRec)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, noRec)
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjectFlags+1)
	c.a.OpImm(amd64.And, scratchB, int32(c.enc.FlagRecord|c.enc.FlagWatched), false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.Load(scratchB, regCtx, src+c.enc.RefOffset)
	c.a.Load(scratchB, scratchB, c.enc.ObjectProps)
	c.a.Op(amd64.Add, scratchB, scratchC, true)
	// A record of one word: its number word's sign bit clear (an ordElems
	// has a tag's).
	c.a.Load(scratchC, scratchB, c.enc.NumOffset-16)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondS, slow)
	c.a.Store(regCtx, recBits, scratchC)
	c.a.Load(scratchC, scratchB, c.enc.RefOffset-16)
	c.a.Store(regCtx, rec, scratchC)
	// Its indices' count, a bit a turn.
	count, counted := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchC, regCtx, recBits)
	c.movImm(scratchB, 0)
	c.a.Bind(count)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, counted)
	c.a.Lea(scratchA, scratchC, -1)
	c.a.Op(amd64.And, scratchC, scratchA, true)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.Jmp(count)
	c.a.Bind(counted)
	pool, joined := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchA, regCtx, tgt+c.enc.RefOffset)
	c.a.LoadU8(scratchC, scratchA, c.enc.ObjectRecBlock)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, pool)
	c.a.Op(amd64.Cmp, scratchC, scratchB, false)
	c.a.Jcc(amd64.CondB, pool)
	c.a.Store(regCtx, newRoom, scratchC)
	c.a.Store(regCtx, recRoom, scratchB)
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjectRecAt)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.OpImm(amd64.Add, scratchB, c.enc.ObjectRecordBlock, true)
	c.a.Store(regCtx, taken, scratchB)
	c.a.StoreImm(regCtx, recPool, 0)
	c.a.Jmp(joined)
	c.a.Bind(pool)
	c.a.Load(scratchB, regCtx, entry)
	c.a.Load(scratchB, scratchB, abi.CopyPool)
	c.a.Store(regCtx, recPool, scratchB)
	c.a.Load(scratchA, regCtx, src+c.enc.RefOffset)
	c.a.LoadU8(scratchA, scratchA, c.enc.ObjectRecRoom)
	c.a.Store(regCtx, recRoom, scratchA)
	c.a.CmpMem(scratchA, scratchB, abi.OffPoolRoom, true)
	c.a.Jcc(amd64.CondA, slow)
	c.a.Load(scratchA, scratchB, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchA, scratchB, abi.OffPoolRoom)
	c.a.Store(regCtx, newRoom, scratchA)
	c.a.Bind(joined)
	c.a.StoreImm(regCtx, extra, 1)
	c.a.Load(scratchA, regCtx, tgt+c.enc.RefOffset)
	c.a.Load(scratchB, regCtx, entry)
	c.a.Bind(noRec)
	// Room: the target's length and the values', and the record's place,
	// its capacity or less.
	c.a.Load(scratchC, scratchB, abi.CopySlots+8)
	c.a.Store(regCtx, left, scratchC)
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjectPropsLen)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.AddMem(scratchC, regCtx, extra)
	c.a.CmpMem(scratchC, scratchA, c.enc.ObjectPropsCap, false)
	c.a.Jcc(amd64.CondA, slow)
	c.a.Store(regCtx, length, scratchC)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Load(scratchC, scratchA, c.enc.ObjectProps)
	c.a.Op(amd64.Add, scratchB, scratchC, true)
	c.a.Store(regCtx, dst, scratchB)
	c.a.Load(scratchA, regCtx, src+c.enc.RefOffset)
	c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
	c.a.Store(regCtx, vals, scratchA)
	c.a.Load(scratchB, regCtx, entry)
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	if !marking {
		// As on arm64, copy consecutive slots a whole value at a time.
		gather, block := c.a.NewLabel(), c.a.NewLabel()
		c.a.LoadU32(scratchC, scratchB, abi.CopyBlock)
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		c.a.Jcc(amd64.CondE, gather)
		c.a.Load(scratchB, regCtx, dst)
		c.a.Bind(block)
		c.a.LoadVec(xScratch0, scratchA, 0)
		c.a.StoreVec(scratchB, 0, xScratch0)
		c.a.OpImm(amd64.Add, scratchA, 16, true)
		c.a.OpImm(amd64.Add, scratchB, 16, true)
		c.a.OpImm(amd64.Sub, scratchC, 1, true)
		c.a.Jcc(amd64.CondNE, block)
		c.a.Store(regCtx, dst, scratchB)
		c.a.Jmp(done)
		c.a.Bind(gather)
	}
	c.a.Load(scratchC, scratchB, abi.CopySlots)
	c.a.Store(regCtx, next, scratchC)
	// Each value, both its words, from its position in the source's.
	c.a.Load(scratchC, regCtx, left)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.Bind(loop)
	c.a.Load(scratchA, regCtx, next)
	c.a.LoadU32(scratchB, scratchA, 0)
	c.a.OpImm(amd64.Add, scratchA, 4, true)
	c.a.Store(regCtx, next, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Load(scratchA, regCtx, vals)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchA, scratchB, c.enc.NumOffset)
	c.a.Load(scratchC, scratchB, c.enc.RefOffset)
	c.a.Load(scratchB, regCtx, dst)
	c.a.Store(scratchB, c.enc.NumOffset, scratchA)
	c.a.Lea(scratchA, scratchB, c.enc.RefOffset)
	c.ptrStore(marking)
	c.a.Load(scratchB, regCtx, dst)
	c.a.OpImm(amd64.Add, scratchB, 16, true)
	c.a.Store(regCtx, dst, scratchB)
	c.a.DecMem(regCtx, left)
	c.a.Jcc(amd64.CondNE, loop)
	c.a.Bind(done)
	c.copyRecord(rec, recPool, extra, taken, recBits, recRoom, newRoom, left, next, dst, vals, tgt, marking)
	// The length, then the shape, which has the keys.
	c.a.Load(scratchA, regCtx, tgt+c.enc.RefOffset)
	c.a.Load(scratchC, regCtx, length)
	c.a.Store32(scratchA, c.enc.ObjectPropsLen, scratchC)
	c.a.Load(scratchB, regCtx, entry)
	c.a.Load(scratchC, scratchB, abi.CopyTo)
	c.a.Lea(scratchA, scratchA, c.enc.ObjectShape)
	c.ptrStore(marking)
	c.keepObject(v, tgt+c.enc.RefOffset, marking)
}

// restMake makes the object pattern's rest v, of its source and the keys
// left out (ssa.CallSite's ObjectRest), as the VM made one before of the source's
// layout and those keys' strings (abi.RestKeys): the next object of that
// one's pool, which has its layout and its length, given the source's
// values at the one's positions -- and goes to slow otherwise, having
// written nothing: for a source that is no object or keeps side fields, a
// layout with no such rest of the realm's, a pool with no object left, which
// Go fills again. While the collector marks, each pointer word is stored
// with Go's write barrier (ptrStore). The operands' words, which
// byMarking's caller wrote, and what the copy keeps between its steps are
// in the context's GoArgs, integers the collector does not read; the
// object, taken from the pool, is in the call's keep cell, its result,
// before anything else is stored. It uses every scratch register and
// xScratch0.
func (c *compiler) restMake(v *ssa.Value, site *ssa.CallSite, slow amd64.Label, marking bool) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	src, keys := abi.OffGoArgs, len(v.Args)-1
	at := func(i int32) int32 { return abi.OffGoArgs + int32(len(v.Args))*size + i*8 }
	// The copy's state: the entry, the object taken, its values, the
	// source's, the positions and how many values are left.
	entry, made, dst, vals, slots, left := at(0), at(1), at(2), at(3), at(4), at(5)
	c.a.Load(scratchA, regCtx, src+c.enc.NumOffset)
	c.cmpWord(scratchA, c.enc.Object)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchB, regCtx, src+c.enc.RefOffset)
	c.a.LoadU8(scratchA, scratchB, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchA, int32(c.enc.FlagExt), false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchA, scratchB, c.enc.ObjectShape)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchA, scratchA, c.enc.ShapeSide)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	// The entry of the same keys, told by their strings' addresses, no
	// other value's pointer word, and the realm's prototype.
	next, met := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchA, scratchA, abi.SideRest)
	c.a.Bind(next)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	other := c.a.NewLabel()
	c.a.LoadU32(scratchC, scratchA, abi.RestN)
	c.a.OpImm(amd64.Cmp, scratchC, int32(keys), false)
	c.a.Jcc(amd64.CondNE, other)
	c.movImm(scratchC, uint64(site.ObjectRest))
	c.a.CmpMem(scratchC, scratchA, abi.RestProto, true)
	c.a.Jcc(amd64.CondNE, other)
	for i := range int32(keys) {
		c.a.Load(scratchC, regCtx, src+(i+1)*size+c.enc.RefOffset)
		c.a.CmpMem(scratchC, scratchA, abi.RestKeys+i*8, true)
		c.a.Jcc(amd64.CondNE, other)
	}
	c.a.Jmp(met)
	c.a.Bind(other)
	c.a.Load(scratchA, scratchA, abi.RestNext)
	c.a.Jmp(next)
	c.a.Bind(met)
	// An object of its pool, the pool's cell cleared: nothing has seen it.
	c.a.Store(regCtx, entry, scratchA)
	c.a.Load(scratchA, scratchA, abi.RestPool)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, slow)
	c.poolPop()
	c.a.Store(regCtx, made, scratchC)
	c.a.Load(scratchA, scratchC, c.enc.ObjectProps)
	c.a.Store(regCtx, dst, scratchA)
	c.keepObject(v, made, marking)
	c.a.Load(scratchA, regCtx, src+c.enc.RefOffset)
	c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
	c.a.Load(scratchB, regCtx, entry)
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	if !marking {
		// Its source's first values, whole values from the last to the
		// first.
		gather, block := c.a.NewLabel(), c.a.NewLabel()
		c.a.LoadU32(scratchC, scratchB, abi.RestBlock)
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		c.a.Jcc(amd64.CondE, gather)
		c.a.Load(scratchB, regCtx, dst)
		c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
		c.a.Bind(block)
		c.a.LoadVecIdx(xScratch0, scratchA, scratchC, -16)
		c.a.StoreVecIdx(scratchB, scratchC, -16, xScratch0)
		c.a.OpImm(amd64.Sub, scratchC, 16, true)
		c.a.Jcc(amd64.CondNE, block)
		c.a.Jmp(done)
		c.a.Bind(gather)
	}
	c.a.Store(regCtx, vals, scratchA)
	c.a.Load(scratchC, scratchB, abi.RestSlots+8)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.Load(scratchB, scratchB, abi.RestSlots)
	c.a.Store(regCtx, slots, scratchB)
	// Each value from its position in the source's, the last first, as many
	// as scratchC left.
	c.a.Bind(loop)
	c.a.Load(scratchB, regCtx, slots)
	c.a.LeaIdx(scratchB, scratchB, scratchC, 4, -4)
	c.a.LoadU32(scratchB, scratchB, 0)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.AddMem(scratchB, regCtx, vals)
	if marking {
		c.a.Store(regCtx, left, scratchC)
	}
	c.a.Lea(scratchA, scratchC, -1)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.AddMem(scratchA, regCtx, dst)
	if marking {
		c.a.Load(scratchC, scratchB, c.enc.NumOffset)
		c.a.Store(scratchA, c.enc.NumOffset, scratchC)
		c.a.Load(scratchC, scratchB, c.enc.RefOffset)
		c.a.Lea(scratchA, scratchA, c.enc.RefOffset)
		c.ptrStore(true)
		c.a.Load(scratchC, regCtx, left)
	} else {
		c.a.LoadVec(xScratch0, scratchB, 0)
		c.a.StoreVec(scratchA, 0, xScratch0)
	}
	c.a.OpImm(amd64.Sub, scratchC, 1, true)
	c.a.Jcc(amd64.CondNE, loop)
	c.a.Bind(done)
}

// copyRecord is copyProps's copy of the source's record of its index keys,
// a record of one word, where it has one (the context's extra 1): its
// values at taken, the target's own room for them, or, where recPool is
// not 0, values taken from that pool, its place cleared; the source's
// values, recRoom of them, copied there, both words each; and the target's
// table given at dst the record's word and the values, its room newRoom
// and the flag that it has one -- as the VM's jitCopyFast makes it. Each
// pointer word goes through Go's write barrier while the collector marks
// (ptrStore); left, next and vals are its own between its steps. It uses
// every scratch register.
func (c *compiler) copyRecord(rec, recPool, extra, taken, recBits, recRoom, newRoom, left, next, dst, vals, tgt int32, marking bool) {
	none, values := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchC, regCtx, extra)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, none)
	c.a.Load(scratchB, regCtx, recPool)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, values)
	c.a.Load(scratchA, scratchB, abi.OffPoolCount)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.Store(scratchB, abi.OffPoolCount, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 3, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Lea(scratchA, scratchA, abi.OffPoolObjects)
	c.a.Load(scratchC, scratchA, 0)
	c.a.Store(regCtx, taken, scratchC)
	c.movImm(scratchC, 0)
	c.ptrStore(marking)
	// The source's values to the ones taken.
	c.a.Bind(values)
	c.a.Load(scratchC, regCtx, recRoom)
	c.a.Store(regCtx, left, scratchC)
	c.a.Load(scratchC, regCtx, rec)
	c.a.Store(regCtx, vals, scratchC)
	c.a.Load(scratchA, regCtx, taken)
	c.a.Store(regCtx, next, scratchA)
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchC, regCtx, left)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.Bind(loop)
	c.a.Load(scratchB, regCtx, vals)
	c.a.Load(scratchA, scratchB, c.enc.NumOffset)
	c.a.Load(scratchC, scratchB, c.enc.RefOffset)
	c.a.OpImm(amd64.Add, scratchB, 16, true)
	c.a.Store(regCtx, vals, scratchB)
	c.a.Load(scratchB, regCtx, next)
	c.a.Store(scratchB, c.enc.NumOffset, scratchA)
	c.a.Lea(scratchA, scratchB, c.enc.RefOffset)
	c.ptrStore(marking)
	c.a.Load(scratchB, regCtx, next)
	c.a.OpImm(amd64.Add, scratchB, 16, true)
	c.a.Store(regCtx, next, scratchB)
	c.a.DecMem(regCtx, left)
	c.a.Jcc(amd64.CondNE, loop)
	c.a.Bind(done)
	// The target's place of it, the record's word and the values, its
	// room, and its flag.
	c.a.Load(scratchB, regCtx, dst)
	c.a.Load(scratchC, regCtx, recBits)
	c.a.Store(scratchB, c.enc.NumOffset, scratchC)
	c.a.Lea(scratchA, scratchB, c.enc.RefOffset)
	c.a.Load(scratchC, regCtx, taken)
	c.ptrStore(marking)
	c.a.Load(scratchA, regCtx, tgt+c.enc.RefOffset)
	c.a.Load(scratchC, regCtx, newRoom)
	c.a.Store8(scratchA, c.enc.ObjectRecRoom, scratchC)
	c.a.LoadU8(scratchC, scratchA, c.enc.ObjectFlags+1)
	c.a.OpImm(amd64.Or, scratchC, int32(c.enc.FlagRecord), false)
	c.a.Store8(scratchA, c.enc.ObjectFlags+1, scratchC)
	c.a.Bind(none)
}

// defineNext defines a literal's field v, of its object and its value
// (ssa.CallSite's DefineNext), along the first transition of the object's
// shape where that is by the field's key with the default attributes, as
// the VM's appendTransition does -- an extensible object, room in its
// table, the next shape's index where it needs one -- and goes to slow
// otherwise, having written nothing; while the collector marks, each
// pointer word -- the value's, the shape's, the result's -- with Go's
// write barrier (ptrStore). The operands' words, which byMarking's caller
// wrote, and the next shape, are in the context's GoArgs. The result is
// the object, in the call's keep cell. It uses every scratch register.
func (c *compiler) defineNext(v *ssa.Value, site *ssa.CallSite, slow amd64.Label, marking bool) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	obj, val, next := abi.OffGoArgs, abi.OffGoArgs+size, abi.OffGoArgs+2*size
	c.a.Load(scratchA, regCtx, obj+c.enc.NumOffset)
	c.cmpWord(scratchA, c.enc.Object)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchA, regCtx, obj+c.enc.RefOffset)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchB, int32(c.enc.FlagExtensible), false)
	c.a.Jcc(amd64.CondE, slow)
	// The shape's first transition, by the key, with the attributes.
	c.a.Load(scratchB, scratchA, c.enc.ObjectShape)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchC, scratchB, c.enc.ShapeNext)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(regCtx, next, scratchC)
	c.movImm(scratchC, uint64(site.Key))
	c.a.CmpMem(scratchC, scratchB, c.enc.ShapeNextKey, false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.LoadU8(scratchC, scratchB, c.enc.ShapeNextFlags)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.PropDefault), false)
	c.a.Jcc(amd64.CondNE, slow)
	// Room, and the next shape's index if its table needs one.
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjectPropsLen)
	c.a.CmpMem(scratchB, scratchA, c.enc.ObjectPropsCap, false)
	c.a.Jcc(amd64.CondAE, slow)
	indexed := c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchB, c.enc.LinearScan, true)
	c.a.Jcc(amd64.CondB, indexed)
	c.a.Load(scratchC, regCtx, next)
	c.a.Load(scratchC, scratchC, c.enc.ShapeIndex)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Bind(indexed)
	// The value at the length, both its words, then the length, then the
	// shape, which has the key.
	c.a.Load(scratchC, scratchA, c.enc.ObjectProps)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.Load(scratchB, regCtx, val+c.enc.NumOffset)
	c.a.Store(scratchC, c.enc.NumOffset, scratchB)
	c.a.Lea(scratchA, scratchC, c.enc.RefOffset)
	c.a.Load(scratchC, regCtx, val+c.enc.RefOffset)
	c.ptrStore(marking)
	c.a.Load(scratchA, regCtx, obj+c.enc.RefOffset)
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjectPropsLen)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.Store32(scratchA, c.enc.ObjectPropsLen, scratchB)
	c.a.Load(scratchC, regCtx, next)
	c.a.Lea(scratchA, scratchA, c.enc.ObjectShape)
	c.ptrStore(marking)
	c.keepObject(v, obj+c.enc.RefOffset, marking)
}

// arrayOperand has scratchB hold the pointer of the operand whose words are
// at the context's at, an array -- its number word an object's, its class
// an array's, no element kept as a property -- and goes to slow otherwise.
// It uses scratchA.
func (c *compiler) arrayOperand(at int32, slow amd64.Label) {
	c.a.Load(scratchA, regCtx, at+c.enc.NumOffset)
	c.cmpWord(scratchA, c.enc.Object)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchB, regCtx, at+c.enc.RefOffset)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU8(scratchA, scratchB, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.ClassArray), false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.LoadU8(scratchA, scratchB, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchA, int32(c.enc.FlagSparse), false)
	c.a.Jcc(amd64.CondNE, slow)
}

// spreadElems spreads v's source into its target, an array literal's
// array (ssa.CallSite's ArrayIter): an array of the realm's prototype, no
// property of its own, whose iteration is Array.prototype's intrinsics' --
// the chains' validity cells set, the two methods' places holding them
// (abi.IterCellArray) -- its elements, no hole among them, appended to the
// target's, in its room, as V8's code spreads a fast array under its
// ArrayIteratorProtector; it goes to slow otherwise, the target's length
// as it was. While the collector marks, each pointer word -- the
// elements', the result's -- is stored with Go's write barrier
// (ptrStore). The operands' words, which byMarking's caller wrote, and the
// copy's state, are in the context's GoArgs. The result is the target, in
// the call's keep cell. It uses every scratch register.
func (c *compiler) spreadElems(v *ssa.Value, site *ssa.CallSite, slow amd64.Label, marking bool) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	tgt, src := abi.OffGoArgs, abi.OffGoArgs+size
	at := func(i int32) int32 { return abi.OffGoArgs + 2*size + i*8 }
	from, left, cur, dst, length := at(0), at(1), at(2), at(3), at(4)
	c.arrayOperand(src, slow)
	c.a.Store(regCtx, from, scratchB)
	c.a.LoadU32(scratchA, scratchB, c.enc.ObjectPropsLen)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondNE, slow)
	c.movImm(scratchC, uint64(site.ArrayIter))
	c.loadProtoPlain(scratchA, scratchB)
	c.a.CmpMem(scratchA, scratchC, abi.IterProto, true)
	c.a.Jcc(amd64.CondNE, slow)
	for _, cell := range []int32{abi.IterCellArray, abi.IterCellIter} {
		c.a.Load(scratchA, scratchC, cell)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondE, slow)
		c.a.LoadU8(scratchA, scratchA, 0)
		c.a.Op(amd64.Test, scratchA, scratchA, false)
		c.a.Jcc(amd64.CondE, slow)
	}
	for _, m := range [][3]int32{{abi.IterValuesObj, abi.IterValuesAt, abi.IterValuesFn}, {abi.IterNextObj, abi.IterNextAt, abi.IterNextFn}} {
		c.a.Load(scratchA, scratchC, m[0])
		c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
		c.a.LoadU32(scratchB, scratchC, m[1])
		c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.a.Load(scratchA, scratchA, c.enc.RefOffset)
		c.a.CmpMem(scratchA, scratchC, m[2], true)
		c.a.Jcc(amd64.CondNE, slow)
	}
	// The target, its length and the source's, its capacity or less.
	c.arrayOperand(tgt, slow)
	c.a.Load(scratchC, regCtx, from)
	c.a.Load(scratchA, scratchC, c.enc.ObjectElems+8)
	c.a.Store(regCtx, left, scratchA)
	c.a.Load(scratchC, scratchC, c.enc.ObjectElems)
	c.a.Store(regCtx, cur, scratchC)
	c.a.Load(scratchC, scratchB, c.enc.ObjectElems+8)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	c.a.CmpMem(scratchA, scratchB, c.enc.ObjectElems+16, true)
	c.a.Jcc(amd64.CondA, slow)
	c.a.Store(regCtx, length, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.Load(scratchA, scratchB, c.enc.ObjectElems)
	c.a.Op(amd64.Add, scratchC, scratchA, true)
	c.a.Store(regCtx, dst, scratchC)
	// Each element, no hole, both its words.
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchA, regCtx, left)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.Bind(loop)
	c.a.Load(scratchA, regCtx, cur)
	c.a.Load(scratchB, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchB, c.enc.Uninitialized)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchC, scratchA, c.enc.RefOffset)
	c.a.OpImm(amd64.Add, scratchA, 16, true)
	c.a.Store(regCtx, cur, scratchA)
	c.a.Load(scratchA, regCtx, dst)
	c.a.Store(scratchA, c.enc.NumOffset, scratchB)
	c.a.Lea(scratchA, scratchA, c.enc.RefOffset)
	c.ptrStore(marking)
	c.a.Load(scratchA, regCtx, dst)
	c.a.OpImm(amd64.Add, scratchA, 16, true)
	c.a.Store(regCtx, dst, scratchA)
	c.a.DecMem(regCtx, left)
	c.a.Jcc(amd64.CondNE, loop)
	c.a.Bind(done)
	c.a.Load(scratchA, regCtx, tgt+c.enc.RefOffset)
	c.a.Load(scratchC, regCtx, length)
	c.a.Store(scratchA, c.enc.ObjectElems+8, scratchC)
	c.keepObject(v, tgt+c.enc.RefOffset, marking)
}

// appendElem appends v's value to its array, an array literal's array
// (ssa.CallSite's Append), where it has room, both its words at the
// length, the length one more -- while the collector marks, the pointer
// words, the element's and the result's, with Go's write barrier
// (ptrStore); it goes to slow otherwise, having written nothing. The
// operands' words are in the context's GoArgs, which byMarking's caller
// wrote. The result is the array, in the call's keep cell. It uses every
// scratch register.
func (c *compiler) appendElem(v *ssa.Value, slow amd64.Label, marking bool) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	tgt, val := abi.OffGoArgs, abi.OffGoArgs+size
	c.arrayOperand(tgt, slow)
	c.a.Load(scratchA, scratchB, c.enc.ObjectElems+8)
	c.a.CmpMem(scratchA, scratchB, c.enc.ObjectElems+16, true)
	c.a.Jcc(amd64.CondAE, slow)
	c.a.Load(scratchC, scratchB, c.enc.ObjectElems)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.Store(scratchB, c.enc.ObjectElems+8, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchC, scratchA, true)
	c.a.Load(scratchA, regCtx, val+c.enc.NumOffset)
	c.a.Store(scratchC, c.enc.NumOffset-16, scratchA)
	c.a.Lea(scratchA, scratchC, c.enc.RefOffset-16)
	c.a.Load(scratchC, regCtx, val+c.enc.RefOffset)
	c.ptrStore(marking)
	c.keepObject(v, tgt+c.enc.RefOffset, marking)
}

// superGuards checks a super() may call t's parent natively
// (ssa.CallSite's Super): the function running is the one the code was
// compiled for (abi.Context's Function), its prototype -- the parent, read
// at every super(), as the VM's parentConstructorOf reads it -- still
// t's Callee, and, a class with no constructor of its own skipped, its
// prototype still Parent; and the this, x, unbound: a second super() Go
// makes, which runs the parent and then throws. It uses scratchA and
// scratchB.
func (c *compiler) superGuards(t *ssa.CallSite, x *ssa.Value, guard guardTo) {
	c.a.Load(scratchA, c.ownBase(abi.LevelFunction), c.ownDisp(abi.LevelFunction, abi.OffFunction))
	c.cmpWord(scratchA, uint64(t.Active))
	guard.jump(amd64.CondNE)
	c.loadProtoPlain(scratchB, scratchA)
	c.cmpWord(scratchB, uint64(t.Callee))
	guard.jump(amd64.CondNE)
	if t.Parent != 0 {
		c.loadProtoPlain(scratchB, scratchB)
		c.cmpWord(scratchB, uint64(t.Parent))
		guard.jump(amd64.CondNE)
	}
	if remat(x) {
		c.materialize(x, scratchA)
		c.cmpWord(scratchA, c.enc.Uninitialized)
	} else {
		c.cmpWord(c.gpr(x, scratchA), c.enc.Uninitialized)
	}
	guard.jump(amd64.CondNE)
}

// closureTake makes call v, a closure Go makes from its pool natively
// (ssa.CallSite's Captures), as V8's code allocates one: where the
// collector does not mark and the pool has one, its next object, kept in the
// call's keep cell as a literal's is, its captured bindings' cells written
// into its closure's, from the context's Cells and Upvalues, and an
// arrow's this into what it captured. Anything else goes to slow, where Go
// makes it. It uses every scratch register.
func (c *compiler) closureTake(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	if c.f.CellsKept && capturesCells(site) {
		// The code's cells held past its return (abi.Context's CellsKept),
		// made here or by Go.
		c.storeImm(c.kvr(), c.hvo(abi.LevelCellsKept), 1, scratchA)
	}
	marked, done, top := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, empty)
	c.addCold(amd64Cold{kind: amd64ColdClosureTakeMarking, l0: marked, l1: done, l2: empty, v: v, site: site})
	defer c.a.Bind(done)
	c.poolTakeLoaded(v, site)
	// The object in scratchC: its function data, then its closure's
	// captured bindings' cells.
	c.a.Load(scratchC, scratchC, c.enc.ObjectExt+c.enc.ObjectData+8)
	c.a.Load(scratchB, scratchC, c.enc.FuncClosure)
	c.a.Load(scratchB, scratchB, c.enc.ClosureUpvalues)
	for k, x := range site.Captures {
		base := c.hvo(abi.LevelUpvalues)
		if x&1 != 0 {
			base = c.hvo(abi.LevelCells)
		}
		c.a.Load(scratchA, c.kvr(), base)
		c.a.Load(scratchA, scratchA, (x>>1)*8)
		c.a.Store(scratchB, int32(k)*8, scratchA)
	}
	if site.LexThis {
		base, at := c.lexThisAt(site)
		c.a.Load(scratchB, scratchC, c.enc.FuncExtra)
		for w := int32(0); w < c.enc.ValueSize; w += 8 {
			c.a.Load(scratchA, base, at+w)
			c.a.Store(scratchB, c.enc.ExtraLexThis+w, scratchA)
		}
	}
}

// lexThisAt is where a closure taken from its pool finds the this its
// arrow captures (ssa.CallSite's LexThis): the frame's register 1, register
// code's this (LexThisReg), or the context's This.
func (c *compiler) lexThisAt(site *ssa.CallSite) (amd64.Reg, int32) {
	if site.LexThisReg {
		return regLocals, c.enc.ValueSize
	}
	return c.lvr(), c.lvo(abi.OffThis)
}

// capturesCells reports whether closure site's closure captures a cell of
// the code's own (ssa.CallSite's Captures, |1 its cells').
func capturesCells(site *ssa.CallSite) bool {
	for _, x := range site.Captures {
		if x&1 != 0 {
			return true
		}
	}
	return false
}

// poolRefill is where a take from the pool at pool -- a closure's
// (closureTake), a function's cells' (cellsTake, cellsClose) -- goes when
// the pool has run out: out of line, Go fills it again (ssa.GoRefill),
// called from native code with no frame to find, as V8's code calls its
// runtime when its space runs out, and the take is made again from top,
// every check again -- the collector may have begun marking meanwhile.
// Only where Go cannot fill it does the take go to slow, the call of Go
// that makes it on the frame. Each refill had been such a call, which
// made the object on the frame too: AWFY's callbacks, 58,000 of them in
// three runs, each finding its native callee's level. It uses every
// scratch register.
func (c *compiler) poolRefill(v *ssa.Value, pool uintptr, top, slow amd64.Label) amd64.Label {
	empty := c.a.NewLabel()
	c.addCold(amd64Cold{kind: amd64ColdPoolRefill, l0: empty, l1: slow, l2: top, op: uint64(pool), v: v})
	return empty
}

// cellsTake makes an entry's cells (ssa.GoCells) natively, as V8's code
// allocates a function's context: where the collector does not mark, the
// context is a native call's (abi.Context's Live) -- the frame Go entered
// the code with has its cells open on its slots, which Go makes -- and
// the pool has a block, its next, linked when Go made it, is the context's
// Cells, each cell holding its argument or undefined (CallSite's
// Captures), as the VM's jitMakeCells makes them. Anything else goes to
// slow, where Go makes them. Each entry of such code had been a call of
// Go: two million a run in AWFY's Havlak, 260,000 in DeltaBlue. It uses
// every scratch register.
func (c *compiler) cellsTake(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	marked, done, top := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.addCold(amd64Cold{kind: amd64ColdCellsTakeMarking, l0: marked, l1: done, l2: slow, l3: empty, site: site})
	defer c.a.Bind(done)
	c.calledNatively()
	c.a.Jcc(amd64.CondNE, slow)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, empty)
	// The pool's last block, its cell cleared.
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects)
	c.storeImm(scratchB, abi.OffPoolObjects, 0, scratchA)
	c.a.Store(c.kvr(), c.hvo(abi.LevelCells), scratchC)
	// Fresh: nothing holds them yet. Written in every code, those that
	// never read it too: it is the slot's number word, by which the memory
	// meter reads the pointer beside it.
	c.storeImm(c.kvr(), c.hvo(abi.LevelCellsKept), 0, scratchA)
	vs, n := c.enc.ValueSize, int32(len(site.Captures))
	for k, x := range site.Captures {
		at := 8*n + int32(k)*c.enc.UpvalueSize + c.enc.UpvalueClosed
		if x&1 == 0 || c.capturedPastParams(x>>1) {
			c.storeImm(scratchC, at+c.enc.NumOffset, c.enc.Undefined, scratchA)
			c.storeImm(scratchC, at+c.enc.RefOffset, 0, scratchA)
			continue
		}
		slot := x >> 1
		c.a.Load(scratchA, regLocals, slot*vs+c.enc.NumOffset)
		c.a.Store(scratchC, at+c.enc.NumOffset, scratchA)
		c.a.Load(scratchA, regLocals, slot*vs+c.enc.RefOffset)
		c.a.Store(scratchC, at+c.enc.RefOffset, scratchA)
	}
}

// cellsClose ends a scope natively (ssa.GoClose) in code whose captured
// locals are in cells of their own, as V8's code allocates a block's
// context at each iteration: where the pool has a block, its next, each
// local from the call's Argc on (its Closes of them, where it names a
// count: ClosesCell) gets the block's cell of it, holding what
// the old cell holds, in the context's Cells, and the old one is closed
// -- what it held copied into it, its slot pointing there -- as the VM's
// closeUpvaluesFrom closes it. The closures that captured it keep it; the
// next iteration's capture the new one. The frame Go entered the code
// with has its cells open on its slots: one closed so is no longer, and
// Go opens its new one there once native code has left it
// (jitRegReopenCells). Anything else goes to slow, where Go makes them.
// It uses every scratch register, and xScratch0 and xScratch1.
func (c *compiler) cellsClose(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	marked, done, top := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.addCold(amd64Cold{kind: amd64ColdCellsCloseMarking, l0: marked, l1: done, l2: empty, site: site})
	defer c.a.Bind(done)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, empty)
	// The pool's last block, its cell cleared, in scratchC.
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects)
	c.storeImm(scratchB, abi.OffPoolObjects, 0, scratchA)
	n := int32(len(site.Captures))
	for k := range site.Captures {
		if !site.ClosesCell(k) {
			continue
		}
		at := 8*n + int32(k)*c.enc.UpvalueSize
		// The old cell, and what it holds.
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.a.Load(scratchA, scratchA, int32(k)*8)
		c.a.Load(scratchB, scratchA, c.enc.UpvalueSlot)
		c.a.LoadSD(xScratch0, scratchB, c.enc.NumOffset)
		c.a.LoadSD(xScratch1, scratchB, c.enc.RefOffset)
		// Closed.
		c.a.StoreSD(scratchA, c.enc.UpvalueClosed+c.enc.NumOffset, xScratch0)
		c.a.StoreSD(scratchA, c.enc.UpvalueClosed+c.enc.RefOffset, xScratch1)
		c.a.Lea(scratchB, scratchA, c.enc.UpvalueClosed)
		c.a.Store(scratchA, c.enc.UpvalueSlot, scratchB)
		// The new one, which points at what it holds already
		// (jitFillCells), the context's.
		c.a.StoreSD(scratchC, at+c.enc.UpvalueClosed+c.enc.NumOffset, xScratch0)
		c.a.StoreSD(scratchC, at+c.enc.UpvalueClosed+c.enc.RefOffset, xScratch1)
		c.a.Lea(scratchB, scratchC, at)
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.a.Store(scratchA, int32(k)*8, scratchB)
	}
}

// cellsCloseMarking is cellsClose while the collector marks: the pool's
// cell cleared, and each pointer word written -- what a cell holds, the
// old one's slot, the context's cell -- with Go's write barrier
// (refStore). The block is kept in the context's second GoArgs while it
// runs; the old cell is read again from the context's Cells after each.
func (c *compiler) cellsCloseMarking(site *ssa.CallSite, empty amd64.Label) {
	block := abi.OffGoArgs + c.enc.ValueSize + c.enc.RefOffset
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, empty)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects)
	c.a.Store(regCtx, block, scratchC)
	c.a.Lea(scratchA, scratchB, abi.OffPoolObjects)
	c.movImm(scratchC, 0)
	c.refStore()
	old := func(k int) {
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.a.Load(scratchA, scratchA, int32(k)*8)
	}
	n := int32(len(site.Captures))
	for k := range site.Captures {
		if !site.ClosesCell(k) {
			continue
		}
		at := 8*n + int32(k)*c.enc.UpvalueSize
		// The old cell closed: what it holds, then its slot.
		old(k)
		c.a.Load(scratchB, scratchA, c.enc.UpvalueSlot)
		c.a.Load(scratchC, scratchB, c.enc.NumOffset)
		c.a.Store(scratchA, c.enc.UpvalueClosed+c.enc.NumOffset, scratchC)
		c.a.Load(scratchC, scratchB, c.enc.RefOffset)
		c.a.Lea(scratchA, scratchA, c.enc.UpvalueClosed+c.enc.RefOffset)
		c.refStore()
		old(k)
		c.a.Lea(scratchC, scratchA, c.enc.UpvalueClosed)
		c.a.Lea(scratchA, scratchA, c.enc.UpvalueSlot)
		c.refStore()
		// The new one holding it.
		old(k)
		c.a.Load(scratchB, regCtx, block)
		c.a.Load(scratchC, scratchA, c.enc.UpvalueClosed+c.enc.NumOffset)
		c.a.Store(scratchB, at+c.enc.UpvalueClosed+c.enc.NumOffset, scratchC)
		c.a.Load(scratchC, scratchA, c.enc.UpvalueClosed+c.enc.RefOffset)
		c.a.Lea(scratchA, scratchB, at+c.enc.UpvalueClosed+c.enc.RefOffset)
		c.refStore()
		// The context's.
		c.a.Load(scratchB, regCtx, block)
		c.a.Lea(scratchC, scratchB, at)
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.a.Lea(scratchA, scratchA, int32(k)*8)
		c.refStore()
	}
	// The block is the context's now; the GoArgs keep nothing.
	c.storeImm(regCtx, block, 0, scratchA)
}

// cellsTakeMarking is cellsTake while the collector marks: the pool's cell
// cleared, and each cell's argument's pointer word written, with Go's
// write barrier (refStore) -- the cells outlive the frame the arguments
// come from, in the closures that capture them. The block is read again
// from the context's Cells after each.
func (c *compiler) cellsTakeMarking(site *ssa.CallSite, slow, empty amd64.Label) {
	c.calledNatively()
	c.a.Jcc(amd64.CondNE, slow)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, empty)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects)
	c.a.Store(c.kvr(), c.hvo(abi.LevelCells), scratchC)
	c.storeImm(c.kvr(), c.hvo(abi.LevelCellsKept), 0, scratchA)
	c.a.Lea(scratchA, scratchB, abi.OffPoolObjects)
	c.movImm(scratchC, 0)
	c.refStore()
	vs, n := c.enc.ValueSize, int32(len(site.Captures))
	for k, x := range site.Captures {
		at := 8*n + int32(k)*c.enc.UpvalueSize + c.enc.UpvalueClosed
		c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelCells))
		if x&1 == 0 || c.capturedPastParams(x>>1) {
			c.storeImm(scratchB, at+c.enc.NumOffset, c.enc.Undefined, scratchA)
			c.storeImm(scratchB, at+c.enc.RefOffset, 0, scratchA)
			continue
		}
		slot := x >> 1
		c.a.Load(scratchA, regLocals, slot*vs+c.enc.NumOffset)
		c.a.Store(scratchB, at+c.enc.NumOffset, scratchA)
		c.a.Lea(scratchA, scratchB, at+c.enc.RefOffset)
		c.a.Load(scratchC, regLocals, slot*vs+c.enc.RefOffset)
		c.refStore()
	}
}

// closureTakeMarking is closureTake while the collector marks: the pool's
// cell cleared, and each cell and an arrow's this written into what the
// closure keeps, with Go's write barrier (refStore) -- the closure outlives
// the context they come from. What refStore keeps in no register is read
// again from where it was written: the closure from the call's keep cell.
func (c *compiler) closureTakeMarking(v *ssa.Value, site *ssa.CallSite, empty amd64.Label) {
	at := c.keepDisp(v.Index)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, empty)
	c.poolTakeMarking(v, site)
	// The function's data, from the object in the keep cell, into scratchC.
	data := func() {
		c.a.Load(scratchC, c.kvr(), at+c.enc.RefOffset)
		c.a.Load(scratchC, scratchC, c.enc.ObjectExt+c.enc.ObjectData+8)
	}
	for k, x := range site.Captures {
		base := c.hvo(abi.LevelUpvalues)
		if x&1 != 0 {
			base = c.hvo(abi.LevelCells)
		}
		data()
		c.a.Load(scratchB, scratchC, c.enc.FuncClosure)
		c.a.Load(scratchB, scratchB, c.enc.ClosureUpvalues)
		c.a.Lea(scratchA, scratchB, int32(k)*8)
		c.a.Load(scratchC, c.kvr(), base)
		c.a.Load(scratchC, scratchC, (x>>1)*8)
		c.refStore()
	}
	if site.LexThis {
		base, at := c.lexThisAt(site)
		data()
		c.a.Load(scratchB, scratchC, c.enc.FuncExtra)
		c.a.Load(scratchA, base, at+c.enc.NumOffset)
		c.a.Store(scratchB, c.enc.ExtraLexThis+c.enc.NumOffset, scratchA)
		c.a.Lea(scratchA, scratchB, c.enc.ExtraLexThis+c.enc.RefOffset)
		c.a.Load(scratchC, base, at+c.enc.RefOffset)
		c.refStore()
	}
	c.movImm(scratchA, c.enc.Object)
	c.setG(v, scratchA)
}

// stepResult makes call v, a loop's step's answer (ssa.CallSite's
// StepResult), of its cursor and the result of its iterator's next, where
// the result is an object of the site's ResultShape whose done, at
// DoneAt, is false or true: false, its value, at ValueAt, to the call's
// keep cell, its pointer word stored with Go's write barrier while the
// collector marks, as a call's result is; true, the uninitialized value
// there and the cursor's state marked done, as Go's step marks it. It
// goes on at join; anything else goes to slow, where Go makes it. It uses
// every scratch register.
func (c *compiler) stepResult(v *ssa.Value, slow, join amd64.Label) {
	site := v.Calls()[0]
	cur, res := v.Args[0], v.Args[1]
	vs := int32(c.enc.ValueSize)
	keep := c.keepDisp(v.Index)
	w := c.gpr(res, scratchA)
	c.cmpWord(w, c.enc.Object)
	c.a.Jcc(amd64.CondNE, slow)
	c.pointerWord(res, w)
	c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
	c.cmpWord(scratchC, uint64(site.ResultShape))
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchB, scratchB, c.enc.ObjectProps)
	c.a.Load(scratchC, scratchB, int32(site.DoneAt)*vs+c.enc.NumOffset)
	value := c.a.NewLabel()
	c.cmpWord(scratchC, c.enc.False)
	c.a.Jcc(amd64.CondE, value)
	c.cmpWord(scratchC, c.enc.True)
	c.a.Jcc(amd64.CondNE, slow)
	// Done: no value, the cursor's state done.
	c.pointerWord(cur, c.gpr(cur, scratchA))
	c.movImm(scratchC, 1)
	c.a.Store8(scratchB, c.enc.IterState+c.enc.IterDone, scratchC)
	c.storeImm(c.kvr(), keep+c.enc.NumOffset, c.enc.Uninitialized, scratchA)
	c.storeImm(c.kvr(), keep+c.enc.RefOffset, 0, scratchA)
	c.a.Jmp(join)
	c.a.Bind(value)
	c.a.Load(scratchA, scratchB, int32(site.ValueAt)*vs+c.enc.NumOffset)
	c.a.Load(scratchC, scratchB, int32(site.ValueAt)*vs+c.enc.RefOffset)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchA)
	marked := c.a.NewLabel()
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchC)
	c.a.Jmp(join)
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		c.a.Lea(scratchA, c.kvr(), keep+c.enc.RefOffset)
		c.refStore()
		c.a.Jmp(join)
	})
}

// iterStep makes call v, a loop's step (ssa.CallSite's Step), where the
// cursor's state, read in place (abi.Encoding's IterState), walks an array
// whose next element is within its dense elements and no hole, and the
// collector does not mark: the element is copied into the call's keep cell,
// both words, and the index advanced, as iterNext does -- as V8's code
// iterates an array without a call. Any other step goes to slow, where Go
// makes it. It uses every scratch register and every scratch XMM
// register, and no other.
func (c *compiler) iterStep(v *ssa.Value, slow amd64.Label) {
	x := v.Args[0]
	if v.Calls()[0].Cursor {
		// A cursor, which a guard found (cursorOf): its pointer word in
		// scratchB still where the guard's code ended right before, in
		// the block, a guard left in its loop's header; read again
		// otherwise, past a guard on the way into the loop.
		if g := c.cursorGuard; g == nil || g.Args[0] != x || g.Block != v.Block || c.cursorEnd != c.a.Len() {
			c.refWord(x)
		}
		c.a.Lea(scratchB, scratchB, c.enc.IterState)
	} else {
		c.pointerWord(x, c.gpr(x, scratchA))
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondE, slow)
		c.objectPart(scratchB, scratchB, scratchC, c.enc.ClassCursor, c.enc.IterState, guardLabel(c, slow))
	}
	c.a.LoadU8(scratchC, scratchB, c.enc.IterDone)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.MovQToX(xScratch2, scratchB)
	c.a.Load(scratchA, scratchB, c.enc.IterIdx)
	c.a.Load(scratchC, scratchB, c.enc.IterArr)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	// No array: a for...in's, which forInStep steps, a generator, which
	// genStep resumes natively, or a Map's or a Set's iterator, which
	// mapStep steps, out of the array's way, with the code's cold paths.
	nexts, gens, forIn := stepNexts(v, c.enc), stepGens(v, c.enc), c.enc.ForInState != 0
	others := slow
	if nexts != ([2]uintptr{}) || gens || forIn {
		others = c.a.NewLabel()
		done := c.a.NewLabel()
		defer c.a.Bind(done)
		c.cold = append(c.cold, func() {
			c.a.Bind(others)
			if forIn {
				notForIn := slow
				if nexts != ([2]uintptr{}) || gens {
					notForIn = c.a.NewLabel()
				}
				c.forInStep(v, notForIn, slow, done)
				if notForIn == slow {
					return
				}
				c.a.Bind(notForIn)
			}
			if gens {
				notGen := slow
				if nexts != ([2]uintptr{}) {
					notGen = c.a.NewLabel()
				}
				c.genStep(v, notGen, slow, done)
				if nexts != ([2]uintptr{}) {
					c.a.Bind(notGen)
				}
			}
			if nexts != ([2]uintptr{}) {
				c.mapStep(v, nexts, slow)
				c.a.Jmp(done)
			}
		})
	}
	c.a.Jcc(amd64.CondE, others)
	c.a.Load(scratchB, scratchC, c.enc.ObjectElems+8)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	c.a.Jcc(amd64.CondAE, slow)
	c.a.Load(scratchB, scratchC, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchB, c.enc.Uninitialized)
	c.a.Jcc(amd64.CondE, slow)
	keep := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchB)
	c.a.Load(scratchC, scratchA, c.enc.RefOffset)
	c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchC)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.Load(scratchC, scratchB, c.enc.IterIdx)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.Store(scratchB, c.enc.IterIdx, scratchC)
}

// forInStep is iterStep's step of a for...in's cursor, its state in
// scratchB and xScratch2, or on to notForIn for any other cursor, as
// iterNext steps it. Past its last key the cursor is done, and the answer
// the uninitialized value, which no step yields. One walking the keys of
// its object's layout (the VM's shapeKeys), its object of that layout
// still -- so that no key has been deleted since -- has the next key
// copied into the call's keep cell, both words, and the walk advanced, as
// V8's ForInNext loads a key from the enum cache where the receiver's map
// is still the cache's. One walking an array's indices hands out the next
// while it is one of the array's elements still (forInIndex), and one
// walking an ordinary object's record's indices before its names the next
// while the record has it among its dense values, or, of a record of one
// word, while the word is the one the keys were made of. Anything
// else goes to slow, where Go steps it. It goes on at done. The key goes
// to the context, the walk's index and the done byte to the cursor, an
// int and a byte, and an index's string to the VM's table of key strings,
// its pointer through the write barrier while the collector marks. It
// uses every scratch register, and xScratch0 and xScratch1.
func (c *compiler) forInStep(v *ssa.Value, notForIn, slow, done amd64.Label) {
	fail := guardLabel(c, slow)
	in := c.enc.ForInState
	c.a.LoadU8(scratchC, scratchB, c.enc.IterForIn)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, notForIn)
	// An array's indices, walked first.
	c.a.Load(scratchA, scratchB, c.enc.IterIdx)
	c.a.Load(scratchC, scratchB, in+c.enc.ForInIndexKeys)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	indices := slow
	if forInIndices(c.f) {
		indices = c.a.NewLabel()
		defer func() {
			c.a.Bind(indices)
			c.forInIndex(v, slow, done)
		}()
	}
	c.a.Jcc(amd64.CondL, indices)
	// Before layoutEnd, where no key is a record's index, the object of the
	// keys' layout still: nothing deleted from it. Past it, the end or a
	// record's keys, out of line (other).
	keep := c.keepDisp(v.Index)
	end, other, key := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchC, scratchB, in+c.enc.ForInLayoutEnd)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondGE, other)
	c.a.Load(scratchC, scratchB, in+c.enc.ForInShape)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	fail.jump(amd64.CondE)
	c.a.Load(scratchA, scratchB, in+c.enc.ForInObj)
	c.a.Load(scratchA, scratchA, c.enc.ObjectShape)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	fail.jump(amd64.CondNE)
	c.a.Bind(key)
	c.a.Load(scratchA, scratchB, c.enc.IterIdx)
	c.a.Load(scratchC, scratchB, in+c.enc.ForInKeys)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	c.a.Load(scratchC, scratchA, c.enc.NumOffset)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchC)
	c.a.Load(scratchC, scratchA, c.enc.RefOffset)
	c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchC)
	c.a.Load(scratchC, scratchB, c.enc.IterIdx)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.Store(scratchB, c.enc.IterIdx, scratchC)
	c.a.Jmp(done)
	// Done: the cursor marked so, the answer the uninitialized value.
	c.a.Bind(end)
	c.a.MovImm(scratchA, 1)
	c.a.Store8(scratchB, c.enc.IterDone, scratchA)
	c.movImm(scratchA, c.enc.Uninitialized)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchA)
	c.a.StoreImm(c.kvr(), keep+c.enc.RefOffset, 0)
	c.a.Jmp(done)
	// Past layoutEnd: past the last key, done, whatever the object; or an
	// ordinary object's record's keys (the VM's recordForIn), whose shape
	// is never nil -- a name while the object keeps it, or one of the
	// record's indices, walked before the names.
	c.a.Bind(other)
	// At layoutEnd, the flags still its compare's: the end of a cursor of no
	// record's index (a record's cursor's layoutEnd, -1, is no index).
	c.a.Jcc(amd64.CondE, end)
	rec, ord := c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpMem(scratchA, scratchB, in+c.enc.ForInRecKeys, true)
	c.a.Jcc(amd64.CondL, rec)
	c.a.CmpMem(scratchA, scratchB, in+c.enc.ForInKeys+8, true)
	c.a.Jcc(amd64.CondGE, end)
	c.a.Load(scratchC, scratchB, in+c.enc.ForInShape)
	c.a.Load(scratchA, scratchB, in+c.enc.ForInObj)
	c.a.CmpMem(scratchC, scratchA, c.enc.ObjectShape, true)
	fail.jump(amd64.CondNE)
	c.a.Jmp(key)
	// A record's index: of a record of one word, its key while the object
	// keeps the shape and the word at the cursor's ForInRecAt in its table
	// is the word the keys were made of (ForInRecWord), asked first; of an
	// ordElems record, whose ForInRecWord no slot holds, on to ord.
	c.a.Bind(rec)
	c.a.Load(scratchC, scratchB, in+c.enc.ForInShape)
	c.a.Load(scratchA, scratchB, in+c.enc.ForInObj)
	c.a.CmpMem(scratchC, scratchA, c.enc.ObjectShape, true)
	c.a.Jcc(amd64.CondNE, ord)
	c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
	c.a.AddMem(scratchA, scratchB, in+c.enc.ForInRecAt)
	c.a.Load(scratchA, scratchA, c.enc.NumOffset)
	c.a.CmpMem(scratchA, scratchB, in+c.enc.ForInRecWord, true)
	c.a.Jcc(amd64.CondNE, ord)
	c.a.Jmp(key)
	// An ordElems record: its index's key, made already, while the record
	// has it among its dense values, whatever the object's shape; a record
	// of one word past its word goes to slow.
	c.a.Bind(ord)
	c.a.CmpMemImm8(scratchB, in+c.enc.ForInRec, 0)
	fail.jump(amd64.CondE)
	c.a.Load(scratchA, scratchB, c.enc.IterIdx)
	// The step's only read of the keys' atoms: below recKeys, so the walk
	// has keys, and the atoms are theirs (none is read at no keys).
	c.a.MovRR(scratchC, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchC, 2, true)
	c.a.AddMem(scratchC, scratchB, in+c.enc.ForInAtoms)
	c.a.LoadU32(scratchC, scratchC, 0)
	c.a.OpImm(amd64.And, scratchC, 1<<31-1, false)
	c.a.Load(scratchA, scratchB, in+c.enc.ForInRec)
	c.a.CmpMem(scratchC, scratchA, c.enc.RecordDense+8, true)
	fail.jump(amd64.CondAE)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.AddMem(scratchC, scratchA, c.enc.RecordDense)
	c.a.Load(scratchC, scratchC, c.enc.NumOffset)
	c.cmpWord(scratchC, c.enc.Uninitialized)
	fail.jump(amd64.CondE)
	c.a.Jmp(key)
}

// forInStart makes call v, a for...in's cursor of its operand (ssa.CallSite's
// ForIn), as the VM's startForIn makes it for an ordinary object whose
// keys are its layout's own, as V8's ForInPrepare takes the receiver's
// map's enum cache: an object of class Object with no elements, its
// prototype its layout's, its layout shared and its keys made already
// (abi.Encoding's SideForIn), and its prototypes -- none, or a chain the
// realm found no enumerable key on, its validity cell valid
// (ForInChains), each of them with no elements, which the cell does not
// see -- whose cursor is the runtime's last, done (HostForInLast), used
// again as newForInObject uses it: not done, at its first key, walking
// the object's keys, the cursor to the call's keep cell. Any other goes
// to slow, where Go makes it, without a frame where it can
// (jitForInPlain), which also makes the keys of a layout no loop has
// walked yet. The pointer words it writes -- the walk's keys, atoms,
// object and shape, and the cursor to the keep cell -- go through Go's
// write barrier while the collector marks (refStore), the rest as they
// are: the same work, marking or not. It goes on at join. It uses every
// scratch register, and xScratch0 and xScratch1.
func (c *compiler) forInStart(v *ssa.Value, slow, join amd64.Label) {
	x := v.Args[0]
	in := c.enc.IterState + c.enc.ForInState
	keep := c.keepDisp(v.Index)
	w := c.gpr(x, scratchA)
	c.cmpWord(w, c.enc.Object)
	c.a.Jcc(amd64.CondNE, slow)
	c.pointerWord(x, w)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU8(scratchC, scratchB, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.ClassObject), false)
	c.a.Jcc(amd64.CondNE, slow)
	c.forInPlain(scratchB, slow)
	// The keys of its layout, a shared one's.
	c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU8(scratchA, scratchC, c.enc.ShapeUnique)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondNE, slow)
	// A layout with no keys of its own made for a loop: one with a record
	// of its index keys may have the runtime's last record keys' instead
	// (forInStartRecord).
	record := c.a.NewLabel()
	c.a.Load(scratchA, scratchC, c.enc.ShapeSide)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, record)
	c.a.Load(scratchA, scratchA, c.enc.SideForIn)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, record)
	c.a.MovQToX(xScratch0, scratchA)
	c.a.MovQToX(xScratch1, scratchB)
	c.forInProtos(slow)
	// The runtime's last cursor, done.
	c.a.Load(scratchA, regCtx, abi.OffHost)
	c.a.Load(scratchA, scratchA, c.enc.HostForInLast)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU8(scratchC, scratchA, c.enc.IterState+c.enc.IterDone)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, slow)
	// Used again: not done, at its first key, of no index, the keys'
	// length and capacity, its length again where the names walked alone end
	// (layoutEnd); then the pointer words (the atoms', one a key, have no
	// length of their own).
	c.a.MovImm(scratchC, 0)
	c.a.Store8(scratchA, c.enc.IterState+c.enc.IterDone, scratchC)
	c.a.StoreImm(scratchA, c.enc.IterState+c.enc.IterIdx, 0)
	c.a.StoreImm(scratchA, in+c.enc.ForInIndexKeys, 0)
	c.a.StoreImm(scratchA, in+c.enc.ForInRecKeys, 0)
	c.a.MovQFromX(scratchB, xScratch0)
	for _, word := range []int32{8, 16} {
		c.a.Load(scratchC, scratchB, c.enc.EnumKeys+word)
		c.a.Store(scratchA, in+c.enc.ForInKeys+word, scratchC)
		if word == 8 {
			c.a.Store(scratchA, in+c.enc.ForInLayoutEnd, scratchC)
		}
	}
	c.storeImm(c.kvr(), keep+c.enc.NumOffset, c.enc.Object, scratchC)
	marked := c.a.NewLabel()
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.markingLoaded(scratchC)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Load(scratchC, scratchB, c.enc.EnumKeys)
	c.a.Store(scratchA, in+c.enc.ForInKeys, scratchC)
	c.a.Load(scratchC, scratchB, c.enc.EnumAtoms)
	c.a.Store(scratchA, in+c.enc.ForInAtoms, scratchC)
	c.a.MovQFromX(scratchB, xScratch1)
	c.a.Store(scratchA, in+c.enc.ForInObj, scratchB)
	c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
	c.a.Store(scratchA, in+c.enc.ForInShape, scratchC)
	c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchA)
	c.a.Jmp(join)
	c.cold = append(c.cold, func() {
		// While the collector marks: each pointer word through storeRef,
		// which keeps no scratch register, what it stores found again.
		c.a.Bind(marked)
		cursor := func(field int32) {
			c.a.Load(scratchA, regCtx, abi.OffHost)
			c.a.Load(scratchA, scratchA, c.enc.HostForInLast)
			c.a.Lea(scratchA, scratchA, in+field)
		}
		object := func() {
			c.pointerWord(x, c.gpr(x, scratchA))
		}
		object()
		c.a.MovRR(scratchC, scratchB)
		cursor(c.enc.ForInObj)
		c.refStore()
		object()
		c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
		cursor(c.enc.ForInShape)
		c.refStore()
		for _, f := range [][2]int32{{c.enc.EnumKeys, c.enc.ForInKeys}, {c.enc.EnumAtoms, c.enc.ForInAtoms}} {
			object()
			c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
			c.a.Load(scratchC, scratchC, c.enc.ShapeSide)
			c.a.Load(scratchC, scratchC, c.enc.SideForIn)
			c.a.Load(scratchC, scratchC, f[0])
			cursor(f[1])
			c.refStore()
		}
		c.a.Load(scratchC, regCtx, abi.OffHost)
		c.a.Load(scratchC, scratchC, c.enc.HostForInLast)
		c.a.Lea(scratchA, c.kvr(), keep+c.enc.RefOffset)
		c.refStore()
		c.a.Jmp(join)
	})
	c.cold = append(c.cold, func() { c.forInStartRecord(v, record, slow, join) })
}

// forInStartRecord is forInStart's start over an ordinary object of a
// shared layout with a record of its index keys of one word (the VM's
// recordForIn), at record with the object in scratchB and its shape in
// scratchC: where the runtime's last record keys (the VM's dictKeys, at
// abi.Encoding's HostDictKeys) are of that layout and of the word the
// object's record still is, at their place in its table (DictAt, -1
// where the layout's places may move), with an index at least, the
// cursor walks them as the VM's startForIn has it walk them: the record's
// indices (DictN of them), then the layout's names, the record's place
// and word for each step to ask (ForInRecAt, ForInRecWord), no ordElems,
// and layoutEnd -1. Its prototypes, the cursor it takes and the pointer
// words it writes are forInStart's, the same work marking or not. Any
// other goes to slow.
func (c *compiler) forInStartRecord(v *ssa.Value, record, slow, join amd64.Label) {
	x := v.Args[0]
	in := c.enc.IterState + c.enc.ForInState
	keep := c.keepDisp(v.Index)
	dk := c.enc.HostDictKeys
	c.a.Bind(record)
	c.a.LoadU8(scratchA, scratchB, c.enc.ObjectFlags+1)
	c.a.OpImm(amd64.And, scratchA, int32(c.enc.FlagRecord), false)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchA, regCtx, abi.OffHost)
	c.a.CmpMem(scratchC, scratchA, dk+c.enc.DictShape, true)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.LoadU8(scratchC, scratchA, dk+c.enc.DictWord)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchC, scratchA, dk+c.enc.DictAt)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondS, slow)
	c.a.AddMem(scratchC, scratchB, c.enc.ObjectProps)
	c.a.Load(scratchC, scratchC, c.enc.NumOffset)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.CmpMem(scratchC, scratchA, dk+c.enc.DictBits, true)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchA, scratchA, dk+c.enc.DictKeys)
	c.a.MovQToX(xScratch0, scratchA)
	c.a.MovQToX(xScratch1, scratchB)
	c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
	c.forInProtos(slow)
	// The runtime's last cursor, done, used again: not done, at its first
	// key, of no array index; the record's count, place and word; the
	// keys' length and capacity, layoutEnd -1; then the pointer words, the
	// record's (ordElems) nil.
	c.a.Load(scratchA, regCtx, abi.OffHost)
	c.a.Load(scratchA, scratchA, c.enc.HostForInLast)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU8(scratchC, scratchA, c.enc.IterState+c.enc.IterDone)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, slow)
	c.a.MovImm(scratchC, 0)
	c.a.Store8(scratchA, c.enc.IterState+c.enc.IterDone, scratchC)
	c.a.StoreImm(scratchA, c.enc.IterState+c.enc.IterIdx, 0)
	c.a.StoreImm(scratchA, in+c.enc.ForInIndexKeys, 0)
	c.a.StoreImm(scratchA, in+c.enc.ForInLayoutEnd, -1)
	c.a.Load(scratchB, regCtx, abi.OffHost)
	for _, f := range [][2]int32{{c.enc.DictN, c.enc.ForInRecKeys}, {c.enc.DictAt, c.enc.ForInRecAt}, {c.enc.DictBits, c.enc.ForInRecWord}} {
		c.a.Load(scratchC, scratchB, dk+f[0])
		c.a.Store(scratchA, in+f[1], scratchC)
	}
	c.a.MovQFromX(scratchB, xScratch0)
	for _, word := range []int32{8, 16} {
		c.a.Load(scratchC, scratchB, c.enc.EnumKeys+word)
		c.a.Store(scratchA, in+c.enc.ForInKeys+word, scratchC)
	}
	c.storeImm(c.kvr(), keep+c.enc.NumOffset, c.enc.Object, scratchC)
	marked := c.a.NewLabel()
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.markingLoaded(scratchC)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Load(scratchC, scratchB, c.enc.EnumKeys)
	c.a.Store(scratchA, in+c.enc.ForInKeys, scratchC)
	c.a.Load(scratchC, scratchB, c.enc.EnumAtoms)
	c.a.Store(scratchA, in+c.enc.ForInAtoms, scratchC)
	c.a.StoreImm(scratchA, in+c.enc.ForInRec, 0)
	c.a.MovQFromX(scratchB, xScratch1)
	c.a.Store(scratchA, in+c.enc.ForInObj, scratchB)
	c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
	c.a.Store(scratchA, in+c.enc.ForInShape, scratchC)
	c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchA)
	c.a.Jmp(join)
	// While the collector marks: each pointer word through storeRef,
	// which keeps no scratch register, what it stores found again -- the
	// keys from the runtime's record keys, which nothing between changes.
	c.a.Bind(marked)
	cursor := func(field int32) {
		c.a.Load(scratchA, regCtx, abi.OffHost)
		c.a.Load(scratchA, scratchA, c.enc.HostForInLast)
		c.a.Lea(scratchA, scratchA, in+field)
	}
	object := func() {
		c.pointerWord(x, c.gpr(x, scratchA))
	}
	object()
	c.a.MovRR(scratchC, scratchB)
	cursor(c.enc.ForInObj)
	c.refStore()
	object()
	c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
	cursor(c.enc.ForInShape)
	c.refStore()
	for _, f := range [][2]int32{{c.enc.EnumKeys, c.enc.ForInKeys}, {c.enc.EnumAtoms, c.enc.ForInAtoms}} {
		c.a.Load(scratchC, regCtx, abi.OffHost)
		c.a.Load(scratchC, scratchC, dk+c.enc.DictKeys)
		c.a.Load(scratchC, scratchC, f[0])
		cursor(f[1])
		c.refStore()
	}
	c.a.MovImm(scratchC, 0)
	cursor(c.enc.ForInRec)
	c.refStore()
	c.a.Load(scratchC, regCtx, abi.OffHost)
	c.a.Load(scratchC, scratchC, c.enc.HostForInLast)
	c.a.Lea(scratchA, c.kvr(), keep+c.enc.RefOffset)
	c.refStore()
	c.a.Jmp(join)
}

// forInProtos goes to slow unless the prototypes of the object whose shape
// is in scratchC are none, or a chain the realm found no enumerable key
// on, each with no elements, as forInStart asks. It uses every scratch
// register.
func (c *compiler) forInProtos(slow amd64.Label) {
	protos, walk := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchA, scratchC, c.enc.ShapeProto)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, protos)
	c.a.Load(scratchB, regCtx, abi.OffHost)
	c.a.Load(scratchB, scratchB, c.enc.HostRealm)
	for i := range int32(2) {
		next := c.a.NewLabel()
		at := c.enc.ForInChains + i*c.enc.ChainSize
		c.a.Load(scratchC, scratchB, at+c.enc.ChainProto)
		c.a.Op(amd64.Cmp, scratchA, scratchC, true)
		c.a.Jcc(amd64.CondNE, next)
		c.a.Load(scratchC, scratchB, at+c.enc.ChainCell)
		c.a.LoadU8(scratchC, scratchC, c.enc.CellValid)
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		c.a.Jcc(amd64.CondNE, walk)
		c.a.Bind(next)
	}
	c.a.Jmp(slow)
	c.a.Bind(walk)
	c.forInPlain(scratchA, slow)
	c.a.Load(scratchC, scratchA, c.enc.ObjectShape)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, protos)
	c.a.Load(scratchA, scratchC, c.enc.ShapeProto)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondNE, walk)
	c.a.Bind(protos)
}

// forInPlain goes to slow unless the object at o has no elements and its
// prototype is its layout's (abi.Encoding's FlagPoly), as forInStart asks
// of the object and of each of its prototypes. It uses scratchC.
func (c *compiler) forInPlain(o amd64.Reg, slow amd64.Label) {
	none := c.a.NewLabel()
	c.a.LoadU8(scratchC, o, c.enc.ObjectFlags+1)
	c.a.OpImm(amd64.And, scratchC, int32(c.enc.FlagPoly), false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.LoadU8(scratchC, o, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchC, int32(c.enc.FlagExt), false)
	c.a.Jcc(amd64.CondE, none)
	c.a.Load(scratchC, o, c.enc.ObjectExt+c.enc.ExtElems+8)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Bind(none)
}

// forInIndices reports whether a for...in's step over an array's indices
// is native code's (forInIndex): where the VM's tables of key strings are
// the code's to read and write (ssa.Func's KeyAtoms and IntStrings).
func forInIndices(f *ssa.Func) bool { return f.KeyAtoms != 0 && f.IntStrings != 0 }

// forInIndex is forInStep's step over an array's indices -- those of an
// array whose keys were its elements and nothing else (the VM's
// elemKeysOnly) -- the cursor's state in scratchB and the walk's index,
// below the count of them, in scratchA: where that index is still one of
// the array's dense elements, no hole, below abi.IntStrings, and the VM
// has made its string, the string is the key, in the call's keep cell, the
// walk is advanced, and the string is recorded with its atom in the VM's
// table of key strings handed out (abi.KeyAtomsBits), as iterNext's
// keyString records it, so that an element read by it finds the index
// (keyedRead). The string, which the VM's table of them holds, needs no
// barrier into the keep cell, as an element copied out of its array does
// not; the entry, which outlives the cell, takes it through the write
// barrier while the collector marks, after the atom, and is not written
// where it holds it already. Anything else goes to slow, where Go steps
// it, nothing written. It goes on at done. It uses every scratch
// register, and xScratch0 and xScratch1.
func (c *compiler) forInIndex(v *ssa.Value, slow, done amd64.Label) {
	fail := guardLabel(c, slow)
	keep := c.keepDisp(v.Index)
	// The element, an array's dense one, no hole.
	c.a.Load(scratchC, scratchB, c.enc.ForInState+c.enc.ForInObj)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	fail.jump(amd64.CondE)
	c.a.MovQToX(xScratch1, scratchB)
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArray), false)
	fail.jump(amd64.CondNE)
	c.a.CmpMem(scratchA, scratchC, c.enc.ObjectElems+8, true)
	fail.jump(amd64.CondAE)
	c.a.Load(scratchC, scratchC, c.enc.ObjectElems)
	c.a.MovRR(scratchB, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.Load(scratchC, scratchC, c.enc.NumOffset)
	c.cmpWord(scratchC, c.enc.Uninitialized)
	fail.jump(amd64.CondE)
	// Its string, made already.
	c.a.OpImm(amd64.Cmp, scratchA, abi.IntStrings, true)
	fail.jump(amd64.CondAE)
	c.a.MovQToX(xScratch0, scratchA)
	c.movImm(scratchC, uint64(c.f.IntStrings))
	c.a.ShiftImm(amd64.Shl, scratchA, 3, true)
	c.a.Op(amd64.Add, scratchC, scratchA, true)
	c.a.Load(scratchC, scratchC, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	fail.jump(amd64.CondE)
	// The key, and the walk advanced.
	c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchC)
	c.movImm(scratchA, c.enc.String)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchA)
	c.a.MovQFromX(scratchB, xScratch1)
	c.a.MovQFromX(scratchA, xScratch0)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.Store(scratchB, c.enc.IterIdx, scratchA)
	// The string's entry in the table of key strings, in scratchA, and its
	// atom, the index's, in scratchB.
	c.a.MovQToX(xScratch1, scratchC)
	c.keyAtomSet(scratchA, scratchC, scratchB)
	c.a.MovQFromX(scratchB, xScratch0)
	c.a.OpImm(amd64.Or, scratchB, -1<<31, false)
	// The string's entry, if its set has one: its atom and none written
	// where they are not the index's.
	write, fix := c.a.NewLabel(), c.a.NewLabel()
	c.keyAtomFind(scratchA, scratchC, write)
	c.a.LoadU32(scratchC, scratchA, abi.KeyAtomAtom)
	c.a.Op(amd64.Cmp, scratchC, scratchB, false)
	c.a.Jcc(amd64.CondNE, fix)
	c.a.LoadU8(scratchC, scratchA, abi.KeyAtomNone)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, done)
	c.a.Bind(fix)
	c.a.Store32(scratchA, abi.KeyAtomAtom, scratchB)
	c.a.MovImm(scratchC, 0)
	c.a.Store8(scratchA, abi.KeyAtomNone, scratchC)
	c.a.Jmp(done)
	// Else the way the set's next says, which moves on.
	c.a.Bind(write)
	c.a.LoadU8(scratchC, scratchA, abi.KeyAtomNext)
	c.a.OpImm(amd64.Add, scratchC, 1, false)
	c.a.OpImm(amd64.And, scratchC, 1<<abi.KeyAtomsWaysLog-1, false)
	c.a.Store8(scratchA, abi.KeyAtomNext, scratchC)
	c.a.OpImm(amd64.Add, scratchC, 1<<abi.KeyAtomsWaysLog-1, false)
	c.a.OpImm(amd64.And, scratchC, 1<<abi.KeyAtomsWaysLog-1, false)
	c.a.ShiftImm(amd64.Shl, scratchC, keyAtomShift, true)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	c.a.Store32(scratchA, abi.KeyAtomAtom, scratchB)
	c.a.MovImm(scratchC, 0)
	c.a.Store8(scratchA, abi.KeyAtomNone, scratchC)
	c.a.MovQFromX(scratchC, xScratch1)
	if abi.KeyAtomString != 0 {
		c.a.OpImm(amd64.Add, scratchA, abi.KeyAtomString, true)
	}
	c.storeByFlag()
	c.a.Jmp(done)
}

// keyAtomShift is log2 of abi.KeyAtomSize, which an entry's slot is
// shifted by.
const keyAtomShift = 4

// keyAtomSet puts in dst the address of the first entry of the set of the
// VM's table of key strings (abi.KeyAtomsBits) where the string whose
// pointer is in s is, if anywhere. tmp is its scratch; s is kept.
func (c *compiler) keyAtomSet(dst, s, tmp amd64.Reg) {
	c.a.MovRR(dst, s)
	c.a.ShiftImm(amd64.Shr, dst, abi.KeyAtomsAddrShift, true)
	c.movImm(tmp, abi.KeyAtomsMul)
	c.a.Imul(dst, tmp)
	c.a.ShiftImm(amd64.Shr, dst, 64-abi.KeyAtomsBits+abi.KeyAtomsWaysLog, true)
	c.a.ShiftImm(amd64.Shl, dst, keyAtomShift+abi.KeyAtomsWaysLog, true)
	c.movImm(tmp, uint64(c.f.KeyAtoms))
	c.a.Op(amd64.Add, dst, tmp, true)
}

// keyAtomFind moves set, the first entry of a set of the VM's table of key
// strings (keyAtomSet), to the entry of the string whose pointer is in s,
// or goes to miss, set as it was, where none of the set's is.
func (c *compiler) keyAtomFind(set, s amd64.Reg, miss amd64.Label) {
	const ways = 1 << abi.KeyAtomsWaysLog
	var hit [ways]amd64.Label
	found := c.a.NewLabel()
	for w := range ways {
		hit[w] = c.a.NewLabel()
		c.a.CmpMem(s, set, int32(w)*abi.KeyAtomSize+abi.KeyAtomString, true)
		c.a.Jcc(amd64.CondE, hit[w])
	}
	c.a.Jmp(miss)
	for w := range ways {
		c.a.Bind(hit[w])
		if w > 0 {
			c.a.OpImm(amd64.Add, set, int32(w)*abi.KeyAtomSize, true)
		}
		if w < ways-1 {
			c.a.Jmp(found)
		}
	}
	c.a.Bind(found)
}

var _ [0]struct{} = [1<<keyAtomShift - abi.KeyAtomSize]struct{}{}
var _ [0]struct{} = [abi.KeyAtomSize - 1<<keyAtomShift]struct{}{}

// keyedReads reports whether call site's element read, of n operands, is
// made natively where it is an array's dense element (keyedRead): an
// element read Go makes (ssa.GoIndex), where the VM's table of key strings
// is the code's to read.
func keyedReads(site *ssa.CallSite, n int, f *ssa.Func, enc abi.Encoding) bool {
	return site.Go == ssa.GoIndex && n == 2 && enc.ValueSize == 16 && f.KeyAtoms != 0
}

// keyedRead makes call v, obj[key], which Go reads from native code
// (ssa.GoIndex), where obj is an array and key names one of its dense
// elements that is no hole -- the array's own data property: a number
// whose truncation is itself, or a string the VM has handed out as a key
// whose atom, in its table of them (abi.KeyAtomsBits), is that index, as a
// for...in over an array's indices hands them out (forInIndex). The
// element's words are copied to the call's keep cell, as an array's
// element read copies them. Anything else goes to slow, where Go reads it.
// It uses every scratch register and xScratch2, and no other.
func (c *compiler) keyedRead(v *ssa.Value, slow amd64.Label) {
	fail := guardLabel(c, slow)
	recv, key := v.Args[0], v.Args[1]
	named, have := c.a.NewLabel(), c.a.NewLabel()
	// The index, in xScratch2: a number whose truncation is itself.
	if w := c.gpr(key, scratchA); w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.cmpWord(scratchA, abi.NumberLimit)
	c.a.Jcc(amd64.CondAE, named)
	c.a.MovQToX(xScratch2, scratchA)
	c.a.Cvttsd2si(scratchB, xScratch2)
	c.a.Cvtsi2sd(xScratch2, scratchB, true)
	c.a.MovQFromX(scratchC, xScratch2)
	c.a.Op(amd64.Cmp, scratchC, scratchA, true)
	fail.jump(amd64.CondNE)
	c.a.MovQToX(xScratch2, scratchB)
	c.a.Jmp(have)
	// Or a string whose entry in the table of key strings is an index's.
	c.a.Bind(named)
	c.cmpWord(scratchA, c.enc.String)
	fail.jump(amd64.CondNE)
	c.pointerWord(key, scratchA)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.keyAtomSet(scratchA, scratchB, scratchC)
	c.keyAtomFind(scratchA, scratchB, slow)
	c.a.LoadU8(scratchC, scratchA, abi.KeyAtomNone)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	fail.jump(amd64.CondNE)
	c.a.LoadU32(scratchB, scratchA, abi.KeyAtomAtom)
	c.a.MovRR(scratchC, scratchB)
	c.a.ShiftImm(amd64.Shr, scratchC, 31, false)
	fail.jump(amd64.CondE)
	c.a.OpImm(amd64.And, scratchB, abi.AtomIndexTag-1, false)
	c.a.MovQToX(xScratch2, scratchB)
	// The object, an array, and the element, within the dense ones -- a
	// negative index is, unsigned, a count past them -- and no hole.
	c.a.Bind(have)
	w := c.gpr(recv, scratchA)
	c.cmpWord(w, c.enc.Object)
	fail.jump(amd64.CondNE)
	c.pointerWord(recv, w)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.a.LoadU8(scratchC, scratchB, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.ClassArray), false)
	fail.jump(amd64.CondNE)
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.CmpMem(scratchA, scratchB, c.enc.ObjectElems+8, true)
	fail.jump(amd64.CondAE)
	c.a.Load(scratchB, scratchB, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchC, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchC, c.enc.Uninitialized)
	fail.jump(amd64.CondE)
	keep := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchC)
	c.a.Load(scratchC, scratchA, c.enc.RefOffset)
	c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchC)
}

// argRead makes call v, arguments.length or arguments[k] of the function's
// own arguments (ssa.GoArgument), where the code runs as a native callee
// (abi.Context's Live) -- its call wrote its arguments and their count to
// its context (ssa.CallSite's FrameArgs) -- and the arguments object, the
// local of its last operand, is not made: their count, or argument k of a
// number k whose truncation is itself, from the first a mapped object
// would not alias (the parameters, the call's operands past the key and
// the local) up to their count.
// The value goes to the call's keep cell, its pointer word through
// storeRef while the collector marks (byMarking): the context's words are
// none the collector sees, the caller's frame keeping the object alive
// while the code runs, and the barrier's store shades it. It goes on at
// join; anything else goes to slow, where Go reads it as it did. It uses
// every scratch register and xScratch2.
func (c *compiler) argRead(v *ssa.Value, site *ssa.CallSite, slow, join amd64.Label) {
	fail := guardLabel(c, slow)
	keep := c.keepDisp(v.Index)
	c.calledNatively()
	fail.jump(amd64.CondNE)
	// The local the object is kept in: the one operand of the count's
	// read, the second of an argument's.
	local := v.Args[0]
	if site.Argc != 1 {
		local = v.Args[1]
	}
	w := c.gpr(local, scratchA)
	c.cmpWord(w, c.enc.Object)
	fail.jump(amd64.CondE)
	if site.Argc == 1 {
		// arguments.length: their count, as a number.
		c.a.Load(scratchA, c.ownBase(abi.LevelArgc), c.ownDisp(abi.LevelArgc, abi.OffArgc))
		c.a.OpImm(amd64.Cmp, scratchA, abi.MaxGoArgs, true)
		fail.jump(amd64.CondA)
		c.a.Cvtsi2sd(xScratch2, scratchA, true)
		c.a.MovQFromX(scratchC, xScratch2)
		c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchC)
		c.storeImm(c.kvr(), keep+c.enc.RefOffset, 0, scratchA)
		c.a.Jmp(join)
		return
	}
	// The index, in scratchB: a number whose truncation is itself, past
	// the parameters a mapped object aliases and below the count -- a
	// negative one is, unsigned, a count past them.
	if w := c.gpr(v.Args[0], scratchA); w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.cmpWord(scratchA, abi.NumberLimit)
	fail.jump(amd64.CondAE)
	c.a.MovQToX(xScratch2, scratchA)
	c.a.Cvttsd2si(scratchB, xScratch2)
	c.a.Cvtsi2sd(xScratch2, scratchB, true)
	c.a.MovQFromX(scratchC, xScratch2)
	c.a.Op(amd64.Cmp, scratchC, scratchA, true)
	fail.jump(amd64.CondNE)
	if n := site.Argc - 2; n > 0 {
		c.a.OpImm(amd64.Cmp, scratchB, int32(n), true)
		fail.jump(amd64.CondB)
	}
	c.a.CmpMem(scratchB, c.ownBase(abi.LevelArgc), c.ownDisp(abi.LevelArgc, abi.OffArgc), true)
	fail.jump(amd64.CondAE)
	// Within the argument area whatever the count says (areaArgc), as
	// Go's reads bound them (jitContextArgs).
	c.a.OpImm(amd64.Cmp, scratchB, abi.MaxGoArgs, true)
	fail.jump(amd64.CondAE)
	// Its words, from the argument area past the registers (argsEntry),
	// a native call's frame's, as Live says.
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Op(amd64.Add, scratchB, regLocals, true)
	area := int32(c.callRegs()) * c.enc.ValueSize
	c.a.Load(scratchC, scratchB, area+c.enc.NumOffset)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchC)
	c.a.Load(scratchC, scratchB, area+c.enc.RefOffset)
	c.byMarking(join, func(marking bool) {
		c.a.Lea(scratchA, c.kvr(), keep+c.enc.RefOffset)
		c.ptrStore(marking)
	})
}

// argReads reports whether call site, a read of the function's own
// arguments, is made natively where its call wrote them to its context
// (argRead): code that keeps them (ssa.CallSite's FrameArgs), no
// generator's, whose steps' contexts hold no call's arguments.
func argReads(site *ssa.CallSite, f *ssa.Func, enc abi.Encoding) bool {
	return site.Go == ssa.GoArgument && site.FrameArgs && !f.GenEntry && enc.ValueSize == 16 && enc.WriteBarrier != 0 &&
		unsafe.Sizeof(abi.GoArg{}) == 16
}

// frameMades reports whether call site, a rest parameter's array or an
// arguments object (ssa.CallSite's Made), is made natively where the code
// runs as a native callee (frameMade): no generator's, whose steps'
// contexts hold no call's arguments.
func frameMades(site *ssa.CallSite, f *ssa.Func, enc abi.Encoding) bool {
	return site.Go == ssa.GoHost && site.Made != ssa.MadeNone && site.Pool != 0 && !f.GenEntry && enc.ValueSize == 16 &&
		enc.WriteBarrier != 0 && unsafe.Sizeof(abi.GoArg{}) == 16
}

// frameMade makes call v, a rest parameter's array or an unmapped
// arguments object (ssa.CallSite's Made), of the arguments a native call
// wrote to the code's context (abi.Context's Args, Argc), as V8's code
// allocates them inline from its frame: the next of its pool's objects --
// `new Array(n)`'s arrays of the pool's Room, or arguments objects with
// room for as many elements, their properties those of the realm's
// arguments objects -- taken (poolTake), the arguments from MadeFrom its
// elements, their count its length. A count past the pool's room has Go
// fill it again with objects of room for it (Want), and an empty pool
// fill it again (poolRefill), the take made again from its start, every
// check again; anything else -- a frame Go entered the code with, more
// arguments than a context holds -- goes to slow, where Go makes it on the
// frame. While the collector marks, the pool's cell is cleared and the
// elements' pointer words stored with Go's write barrier (refStore): the
// object outlives the context its elements come from. It uses every
// scratch register and xScratch2.
func (c *compiler) frameMade(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	vs := int32(c.enc.ValueSize)
	// The arguments, from the argument area past the registers
	// (argsEntry), a native call's frame's, as Live says.
	area := int32(c.callRegs()) * vs
	from := int32(0)
	if site.Made == ssa.MadeRest {
		from = int32(site.MadeFrom)
	}
	marked, done, top, grow := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.calledNatively()
	c.a.Jcc(amd64.CondNE, slow)
	// count loads their count, less the parameters before a rest
	// parameter's, into r.
	count := func(r amd64.Reg) {
		c.a.Load(r, c.ownBase(abi.LevelArgc), c.ownDisp(abi.LevelArgc, abi.OffArgc))
		if from > 0 {
			pos := c.a.NewLabel()
			c.a.OpImm(amd64.Sub, r, from, true)
			c.a.Jcc(amd64.CondAE, pos)
			c.movImm(r, 0)
			c.a.Bind(pos)
		}
	}
	c.a.Load(scratchB, c.ownBase(abi.LevelArgc), c.ownDisp(abi.LevelArgc, abi.OffArgc))
	c.a.OpImm(amd64.Cmp, scratchB, abi.MaxGoArgs, true)
	c.a.Jcc(amd64.CondA, slow)
	count(scratchB)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.CmpMem(scratchB, scratchA, abi.OffPoolRoom, true)
	c.a.Jcc(amd64.CondA, grow)
	c.a.Load(scratchC, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, empty)
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	keep := c.keepDisp(v.Index)
	// length writes the object's length, n in scratchB, the object in
	// scratchC: its elements' count, and an arguments object's length
	// property, its first.
	length := func() {
		c.a.Store(scratchC, c.enc.ObjectElems+8, scratchB)
		if site.Made == ssa.MadeArguments {
			c.a.Cvtsi2sd(xScratch2, scratchB, true)
			c.a.Load(scratchA, scratchC, c.enc.ObjectProps)
			c.a.MovQFromX(scratchB, xScratch2)
			c.a.Store(scratchA, c.enc.NumOffset, scratchB)
		}
	}
	c.cold = append(c.cold, func() {
		c.a.Bind(grow)
		// Room for n, 1 plus n, asked of Go's filling.
		c.a.OpImm(amd64.Add, scratchB, 1, true)
		c.a.Store(scratchA, abi.OffPoolWant, scratchB)
		c.a.Jmp(empty)
	})
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		c.poolTakeMarking(v, site)
		// Each element, the object read again from the keep cell and the
		// count from the context after each store: refStore keeps no
		// scratch register.
		for k := int32(0); from+k < abi.MaxGoArgs; k++ {
			count(scratchB)
			c.a.OpImm(amd64.Cmp, scratchB, k, true)
			c.a.Jcc(amd64.CondBE, done)
			c.a.Load(scratchA, c.kvr(), keep+c.enc.RefOffset)
			c.a.Load(scratchA, scratchA, c.enc.ObjectElems)
			c.a.Load(scratchC, regLocals, area+(from+k)*vs+c.enc.NumOffset)
			c.a.Store(scratchA, k*vs+c.enc.NumOffset, scratchC)
			c.a.OpImm(amd64.Add, scratchA, k*vs+c.enc.RefOffset, true)
			c.a.Load(scratchC, regLocals, area+(from+k)*vs+c.enc.RefOffset)
			c.refStore()
		}
		c.a.Jmp(done)
	})
	c.poolTake(v, site)
	// The elements, from the context's Args at from: scratchA walks the
	// object's, scratchB the context's, to their end in xScratch2.
	loop, copied := c.a.NewLabel(), c.a.NewLabel()
	count(scratchB)
	c.a.Load(scratchA, c.kvr(), keep+c.enc.RefOffset)
	c.a.Load(scratchA, scratchA, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Lea(scratchC, regLocals, area+from*vs)
	c.a.Op(amd64.Add, scratchB, scratchC, true)
	c.a.MovQToX(xScratch2, scratchB)
	c.a.MovRR(scratchB, scratchC)
	c.a.Bind(loop)
	c.a.MovQFromX(scratchC, xScratch2)
	c.a.Op(amd64.Cmp, scratchB, scratchC, true)
	c.a.Jcc(amd64.CondAE, copied)
	c.a.Load(scratchC, scratchB, c.enc.NumOffset)
	c.a.Store(scratchA, c.enc.NumOffset, scratchC)
	c.a.Load(scratchC, scratchB, c.enc.RefOffset)
	c.a.Store(scratchA, c.enc.RefOffset, scratchC)
	c.a.OpImm(amd64.Add, scratchA, vs, true)
	c.a.OpImm(amd64.Add, scratchB, vs, true)
	c.a.Jmp(loop)
	c.a.Bind(copied)
	c.a.Bind(done)
	count(scratchB)
	c.a.Load(scratchC, c.kvr(), keep+c.enc.RefOffset)
	length()
}

// genStep is iterStep's step of a cursor over a generator of one of the
// functions the step has met (ssa.CallSite's Gens), the cursor's state in
// scratchB and xScratch2: the iterator's next the realm's generators'
// (GenNext), or on to notGen; the iterator a generator, suspended at its
// start or at a yield, not in a yield*, of no rare part, its closure one of
// the functions', of the caller's environment and realm, whose code has a
// generator entry (genCall). Anything else goes to slow, where Go steps
// it. It goes on at done with the step's result in its keep cell.
func (c *compiler) genStep(v *ssa.Value, notGen, slow, done amd64.Label) {
	site := v.Calls()[0]
	fail := guardLabel(c, slow)
	c.a.Load(scratchA, scratchB, c.enc.IterNext+c.enc.RefOffset)
	c.cmpWord(scratchA, uint64(site.GenNext))
	c.a.Jcc(amd64.CondNE, notGen)
	c.a.Load(scratchC, scratchB, c.enc.IterIter+c.enc.NumOffset)
	c.cmpWord(scratchC, c.enc.Object)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchA, scratchB, c.enc.IterIter+c.enc.RefOffset)
	c.objectPart(scratchB, scratchA, scratchC, c.enc.ClassGenerator, c.enc.GenObject, fail)
	c.a.LoadU8(scratchC, scratchB, c.enc.GenState)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.GenSuspendedYield), false)
	fail.jump(amd64.CondA)
	c.a.LoadU8(scratchC, scratchB, c.enc.GenDelegating)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchC, scratchB, c.enc.GenRare)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	fail.jump(amd64.CondNE)
	// The generator's frame's depth, its next's below it, below the limit.
	c.depthPast(int32(abi.GenFrames+c.callSkip), abi.OffBoundsDepthLimit, scratchC, scratchA)
	fail.jump(amd64.CondAE)
	c.a.Load(scratchA, scratchB, c.enc.GenClosure)
	for _, t := range site.Gens {
		next := c.a.NewLabel()
		c.a.Load(scratchC, scratchA, c.enc.ClosureFn)
		c.cmpWord(scratchC, uint64(t.Fn))
		c.a.Jcc(amd64.CondNE, next)
		// Its environment, its template's, and its realm.
		for _, f := range [...]struct {
			off  int32
			code bool
			want uintptr
		}{{c.enc.CodeEnv, true, t.Env}, {c.enc.ClosureRealm, false, t.Realm}} {
			from := scratchA
			if f.code {
				c.a.Load(scratchC, scratchA, c.enc.ClosureCode)
				from = scratchC
			}
			c.a.Load(scratchC, from, f.off)
			c.cmpWord(scratchC, uint64(f.want))
			fail.jump(amd64.CondNE)
		}
		c.genCall(v, t, slow, done)
		c.a.Bind(next)
	}
	c.a.Jmp(slow)
}

// genCall is genStep's call of the generator's code at its generator entry
// (genEntry), through its function's link, t's: the generator's closure in
// scratchA, the generator in scratchB, the cursor's state in xScratch2. The
// state is described as a native call's (call), for Go to make the frame
// from if the generator leaves native code, and what is live saved; the
// generator, its cursor and the entry are written where genEntry reads
// them. The generator returns its value, or, finished, the uninitialized
// value -- for a destructuring's step (ssa.CallSite's Fill), undefined --
// which goes to the step's keep cell, as a call's result; or its code goes
// back to the step's miss, where Go makes it. A link with no entry -- code
// not compiled yet, or that native callers do not call -- Go makes too.
func (c *compiler) genCall(v *ssa.Value, t ssa.GenStep, slow, done amd64.Label) {
	site := v.Calls()[0]
	c.movImm(scratchC, uint64(t.Entry))
	c.a.Load(scratchC, scratchC, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(regCtx, abi.OffGenEntry, scratchC)
	c.a.Store(regCtx, abi.OffCallClosure, scratchA)
	c.a.MovRR(scratchC, regCtx)
	c.a.Store(scratchC, abi.OffGenObject, scratchB)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.Store(scratchC, abi.OffGenCursor, scratchB)
	// A loop sends undefined.
	c.storeImm(scratchC, abi.OffGenSent+c.enc.NumOffset, c.enc.Undefined, scratchB)
	c.a.StoreImm(scratchC, abi.OffGenSent+c.enc.RefOffset, 0)
	st, recs := c.callState(v, v.State, 0, 0, 0, -1)
	c.callRecords(v, recs)
	c.movImm(scratchA, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Store(regCtx, abi.OffCallState, scratchA)
	saves := c.savesOf(v)
	for _, sv := range saves {
		if sv.float {
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		} else {
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	// The cursor's word, where a register holds it, for the miss, which
	// Go makes from it: genEntry may write any register.
	x, kept := v.Args[0], -1
	if l := c.locAt(x); !c.isLazy(x) && l.reg >= 0 {
		kept = l.reg
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.NumOffset, amd64.Reg(kept))
	}
	restore := func() {
		for _, sv := range saves {
			if sv.float {
				c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
			} else {
				c.spillLoad(amd64.Reg(sv.reg), sv.slot)
			}
		}
	}
	back, miss := c.a.NewLabel(), c.a.NewLabel()
	c.resumeUsed = true
	c.a.LeaLabel(callRet, c.tailReturn(v, st, back))
	c.a.Load(callClosure, regCtx, abi.OffCallClosure)
	c.movImm(callLink, uint64(t.Entry)-uint64(c.enc.LinkGen))
	c.a.LeaLabel(amd64.R10, miss)
	c.genDepth()
	c.a.JmpMem(regCtx, abi.OffGenEntry)
	// The generator returned (yieldExit, genFinish), or Go finished it
	// (resumeCall): its result's words in retNum and retRef.
	c.bindCont(back)
	if site.Fill {
		value := c.a.NewLabel()
		c.cmpWord(retNum, c.enc.Uninitialized)
		c.a.Jcc(amd64.CondNE, value)
		c.movImm(retNum, c.enc.Undefined)
		c.movImm(retRef, 0)
		c.a.Bind(value)
	}
	// Its pointer word stored with Go's write barrier while the collector
	// marks, as a call's result is: the keep cell outlives the frame it
	// came from.
	at := c.keepDisp(v.Index)
	marked, stored := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Store(c.kvr(), at+c.enc.RefOffset, retRef)
	c.a.Store(c.kvr(), at+c.enc.NumOffset, retNum)
	c.a.Bind(stored)
	restore()
	c.a.Jmp(done)
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		c.a.Store(c.kvr(), at+c.enc.NumOffset, retNum)
		c.a.Lea(scratchA, c.kvr(), at+c.enc.RefOffset)
		c.refStore()
		c.a.Jmp(stored)
	})
	// Its code could not resume it: Go steps it, from the registers as
	// they were.
	c.a.Bind(miss)
	restore()
	if kept >= 0 {
		c.a.Load(amd64.Reg(kept), regCtx, abi.OffGoArgs+c.enc.NumOffset)
	}
	c.a.Jmp(slow)
}

// genForOf makes v, a for...of's cursor Go would make (ssa.CallSite's
// GenIter), of a generator with room for its loop's cursor that iterates
// as the intrinsics do, the VM's startForOf's first case: the cursor the
// room's, its object's class a cursor's, its iterator the generator and
// its next the realm's, the room taken -- the pointer words written with
// Go's write barrier while the collector marks. Anything else goes to
// slow, where Go makes it. It goes on at done, the cursor in the call's
// keep cell. It uses every scratch register and xScratch0.
func (c *compiler) genForOf(v *ssa.Value, slow, done amd64.Label) {
	site := v.Calls()[0]
	fail := guardLabel(c, slow)
	x := v.Args[0]
	r := c.gpr(x, scratchA)
	c.cmpWord(r, c.enc.Object)
	fail.jump(amd64.CondNE)
	c.pointerWord(x, r)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	// A generator with its room, no property of its own.
	c.a.LoadU8(scratchA, scratchB, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.ClassGenerator), false)
	fail.jump(amd64.CondNE)
	c.a.LoadU8(scratchA, scratchB, c.enc.GenObject+c.enc.GenRoom)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	fail.jump(amd64.CondE)
	c.a.LoadU32(scratchA, scratchB, c.enc.ObjectPropsLen)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	fail.jump(amd64.CondNE)
	// Its prototype an ordinary object with none, the chain up from that
	// the cache's, valid.
	c.loadProtoPlain(scratchC, scratchB)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	fail.jump(amd64.CondE)
	c.a.LoadU8(scratchA, scratchC, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.ClassObject), false)
	fail.jump(amd64.CondNE)
	c.a.LoadU32(scratchA, scratchC, c.enc.ObjectPropsLen)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	fail.jump(amd64.CondNE)
	c.loadProtoPlain(scratchC, scratchC)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	fail.jump(amd64.CondE)
	c.movImm(scratchA, uint64(site.GenIter))
	c.a.CmpMem(scratchC, scratchA, c.enc.GenIterFrom, true)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchC, scratchA, c.enc.GenIterCell)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	fail.jump(amd64.CondE)
	c.a.LoadU8(scratchC, scratchC, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	fail.jump(amd64.CondE)
	c.a.MovQToX(xScratch0, scratchB)
	// Its next and Symbol.iterator, where the cache found them, the
	// realm's.
	for _, k := range [...]struct {
		obj, idx int32
		want     uintptr
	}{{c.enc.GenIterNextObj, c.enc.GenIterNextIdx, site.GenNext}, {c.enc.GenIterIterObj, c.enc.GenIterIterIdx, site.GenIterFn}} {
		c.movImm(scratchA, uint64(site.GenIter))
		c.a.Load(scratchC, scratchA, k.obj)
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		fail.jump(amd64.CondE)
		c.a.LoadU32(scratchA, scratchA, k.idx)
		c.a.LoadU32(scratchB, scratchC, c.enc.ObjectPropsLen)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		fail.jump(amd64.CondAE)
		c.a.Load(scratchB, scratchC, c.enc.ObjectProps)
		c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
		c.a.Op(amd64.Add, scratchB, scratchA, true)
		c.a.Load(scratchB, scratchB, c.enc.RefOffset)
		c.cmpWord(scratchB, uint64(k.want))
		fail.jump(amd64.CondNE)
	}
	// The room's cursor: its class, its iterator's and next's number
	// words; the room taken.
	c.a.MovQFromX(scratchB, xScratch0)
	c.a.Lea(scratchC, scratchB, c.enc.GenRoomCursor)
	c.a.MovImm(scratchA, uint64(c.enc.ClassCursor))
	c.a.Store8(scratchC, c.enc.ObjectClass, scratchA)
	st := c.enc.IterState
	c.movImm(scratchA, c.enc.Object)
	c.a.Store(scratchC, st+c.enc.IterIter+c.enc.NumOffset, scratchA)
	c.a.Store(scratchC, st+c.enc.IterNext+c.enc.NumOffset, scratchA)
	c.a.MovImm(scratchA, 0)
	c.a.Store8(scratchB, c.enc.GenObject+c.enc.GenRoom, scratchA)
	keep := c.keepDisp(v.Index)
	c.storeImm(c.kvr(), keep+c.enc.NumOffset, c.enc.Object, scratchA)
	// Its pointer words, and the cursor to the call's keep cell -- with Go's
	// write barrier while the collector marks (refStore), which keeps no
	// scratch register: the cursor is read again from the keep cell.
	marked := c.a.NewLabel()
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Store(scratchC, st+c.enc.IterIter+c.enc.RefOffset, scratchB)
	c.movImm(scratchA, uint64(site.GenNext))
	c.a.Store(scratchC, st+c.enc.IterNext+c.enc.RefOffset, scratchA)
	c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchC)
	c.a.Jmp(done)
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		c.a.Lea(scratchA, c.kvr(), keep+c.enc.RefOffset)
		c.refStore()
		c.a.Load(scratchC, c.kvr(), keep+c.enc.RefOffset)
		c.a.Lea(scratchA, scratchC, st+c.enc.IterIter+c.enc.RefOffset)
		c.a.Lea(scratchC, scratchC, -c.enc.GenRoomCursor)
		c.refStore()
		c.a.Load(scratchC, c.kvr(), keep+c.enc.RefOffset)
		c.a.Lea(scratchA, scratchC, st+c.enc.IterNext+c.enc.RefOffset)
		c.movImm(scratchC, uint64(site.GenNext))
		c.refStore()
		c.a.Jmp(done)
	})
}

// genMake makes v, a call Go would make of a generator function
// (ssa.CallSite's GenMake), where it calls that function and the function's
// prototype is the pool's: the pool's next generator, made as a call of the
// function with no arguments makes one, the call's receiver -- or
// undefined, a plain call's -- and its arguments, up to the function's
// parameters and locals, written to it, as V8's code allocates a
// generator object -- while the collector marks too, the pool's cell
// cleared and the pointer words written through Go's write barrier
// (genMakeMarking). For any other function it goes to slow, where Go makes
// the call -- and, the pool run out, fills it again. It reads the call's
// operands after its checks, which call nothing. It goes on at done, the
// generator in the call's keep cell. It uses every scratch register and
// xScratch0.
func (c *compiler) genMake(v *ssa.Value, slow, done amd64.Label) {
	site := v.Calls()[0]
	fail := guardLabel(c, slow)
	at := 0
	if site.Method {
		at = 1
	}
	callee := v.Args[at]
	c.pointerWord(callee, c.gpr(callee, scratchA))
	c.cmpWord(scratchB, uint64(site.GenMake))
	fail.jump(amd64.CondNE)
	// Its prototype the pool's, as a construction's is checked
	// (constructGuards), and a generator in the pool: one run out, Go's
	// call fills again (the VM's jitGoCall).
	c.a.LoadU32(scratchA, scratchB, c.enc.ObjectPropsLen)
	c.a.OpImm(amd64.Cmp, scratchA, int32(site.ProtoIndex), true)
	fail.jump(amd64.CondBE)
	c.a.Load(scratchA, scratchB, c.enc.ObjectShape)
	c.a.Load(scratchA, scratchA, c.enc.ShapeKeys)
	c.a.LoadU32(scratchA, scratchA, int32(site.ProtoIndex)*c.enc.KeySize+c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchA, int32(site.ProtoKey), false)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchA, scratchB, c.enc.ObjectProps)
	c.a.Load(scratchC, scratchA, int32(site.ProtoIndex)*c.enc.ValueSize+c.enc.RefOffset)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolProto)
	c.a.Op(amd64.Cmp, scratchC, scratchB, true)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	marked := c.a.NewLabel()
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.a.TestMem8(scratchC, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	// The pool's next generator, its cell cleared: nothing has seen it.
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects)
	c.a.StoreImm(scratchB, abi.OffPoolObjects, 0)
	c.a.MovQToX(xScratch0, scratchC)
	// put writes x's words at off from the generator, or, vals, from its
	// values.
	put := func(x *ssa.Value, off int32, vals bool) {
		r := c.gpr(x, scratchA)
		if c.scalar(x) {
			c.movImm(scratchB, 0)
		} else {
			c.pointerWord(x, r)
		}
		c.a.MovQFromX(scratchC, xScratch0)
		if vals {
			c.a.Load(scratchC, scratchC, c.enc.GenObject+c.enc.GenVals)
		}
		c.a.Store(scratchC, off+c.enc.NumOffset, r)
		c.a.Store(scratchC, off+c.enc.RefOffset, scratchB)
	}
	genMakeArgs(v, c.enc, put)
	keep := c.keepDisp(v.Index)
	c.a.MovQFromX(scratchC, xScratch0)
	c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchC)
	c.storeImm(c.kvr(), keep+c.enc.NumOffset, c.enc.Object, scratchA)
	c.a.Jmp(done)
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		c.genMakeMarking(v)
		c.a.Jmp(done)
	})
}

// genMakeMarking is genMake's taking of the generator while the collector
// marks, its checks made: the receiver's and the arguments' pointer words
// written into it with the barrier (refStore), as an array literal's
// elements are -- the generator outlives the frame they come from -- while
// the pool still holds it, then the pool's cell cleared with Go's write
// barrier (poolTakeMarking), which shades the generator. refStore keeps no
// scratch register, so the generator is read again from the pool at each.
// Kept in the call's keep cell only once every operand is read, as an
// array literal's array is (arrayLiteral): an operand may be kept there.
func (c *compiler) genMakeMarking(v *ssa.Value) {
	site := v.Calls()[0]
	genMakeArgs(v, c.enc, func(x *ssa.Value, off int32, vals bool) {
		r := c.gpr(x, scratchA)
		if c.scalar(x) {
			c.movImm(scratchB, 0)
		} else {
			c.pointerWord(x, r)
		}
		c.a.MovQToX(xScratch0, r)
		c.a.MovQToX(xScratch1, scratchB)
		c.poolNext(site.Pool)
		if vals {
			c.a.Load(scratchC, scratchC, c.enc.GenObject+c.enc.GenVals)
		}
		c.a.MovQFromX(scratchB, xScratch0)
		c.a.Store(scratchC, off+c.enc.NumOffset, scratchB)
		c.a.Lea(scratchA, scratchC, off+c.enc.RefOffset)
		c.a.MovQFromX(scratchC, xScratch1)
		c.refStore()
	})
	c.poolTakeMarking(v, site)
}

// genNext makes v, a method call Go would make (ssa.CallSite's Gens on a
// call), where it calls the realm's generators' next (GenNext) on a
// generator of one of the functions the call has met, suspended at its
// start or at a yield, not in a yield*, of no rare part, its closure of
// the caller's environment and realm, whose code has a generator entry:
// by a native call of the generator's code (genNextCall), as a loop's step
// makes one (genStep), the call's argument the value sent in. Anything
// else goes to slow, where Go makes the call; the call made, it goes on at
// done, the result in the call's keep cell.
func (c *compiler) genNext(v *ssa.Value, slow, done amd64.Label) {
	site := v.Calls()[0]
	fail := guardLabel(c, slow)
	recv, callee := v.Args[0], v.Args[1]
	if site.Argc == 1 {
		// The value sent in, its words, which the call writes once its
		// checks pass.
		x := v.Args[2]
		r := c.gpr(x, scratchA)
		c.a.MovQToX(xScratch0, r)
		if c.scalar(x) {
			c.movImm(scratchB, 0)
		} else {
			c.pointerWord(x, r)
		}
		c.a.MovQToX(xScratch1, scratchB)
	}
	// The function called, the realm's next: its pointer word.
	c.pointerWord(callee, c.gpr(callee, scratchA))
	c.cmpWord(scratchB, uint64(site.GenNext))
	fail.jump(amd64.CondNE)
	// The receiver, a generator.
	r := c.gpr(recv, scratchA)
	c.cmpWord(r, c.enc.Object)
	fail.jump(amd64.CondNE)
	c.pointerWord(recv, r)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.objectPart(scratchB, scratchB, scratchC, c.enc.ClassGenerator, c.enc.GenObject, fail)
	c.a.LoadU8(scratchC, scratchB, c.enc.GenState)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.GenSuspendedYield), false)
	fail.jump(amd64.CondA)
	c.a.LoadU8(scratchC, scratchB, c.enc.GenDelegating)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchC, scratchB, c.enc.GenRare)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	fail.jump(amd64.CondNE)
	// The generator's frame's depth, its next's below it, below the limit.
	c.depthPast(int32(abi.GenFrames+c.callSkip), abi.OffBoundsDepthLimit, scratchC, scratchA)
	fail.jump(amd64.CondAE)
	c.a.Load(scratchA, scratchB, c.enc.GenClosure)
	for _, t := range site.Gens {
		next := c.a.NewLabel()
		c.a.Load(scratchC, scratchA, c.enc.ClosureFn)
		c.cmpWord(scratchC, uint64(t.Fn))
		c.a.Jcc(amd64.CondNE, next)
		// Its environment, its template's, and its realm.
		for _, f := range [...]struct {
			off  int32
			code bool
			want uintptr
		}{{c.enc.CodeEnv, true, t.Env}, {c.enc.ClosureRealm, false, t.Realm}} {
			from := scratchA
			if f.code {
				c.a.Load(scratchC, scratchA, c.enc.ClosureCode)
				from = scratchC
			}
			c.a.Load(scratchC, from, f.off)
			c.cmpWord(scratchC, uint64(f.want))
			fail.jump(amd64.CondNE)
		}
		c.genNextCall(v, t, slow, done)
		c.a.Bind(next)
	}
	c.a.Jmp(slow)
}

// genNextCall is genNext's call of the generator's code at its generator
// entry (genEntry), as genCall's for a step: the generator's closure in
// scratchA, the generator in scratchB, the value sent in, of a call of one
// argument, in xScratch0 and xScratch1. The next context has no cursor
// (abi.Context's GenCursor): the generator's code returns what it yields,
// or, its body returned, what that returned, with the context's generator
// 0 (genFinish); and where Go finished its level, the result object, the
// context's generator 1. The call's result is { value, done } of the
// first two, the pool's next object (ssa.CallSite's Pool) with the value
// and the done written to it, with Go's write barrier while the collector
// marks -- or, the pool empty, Go's (ssa.GoIterResult), which fills it
// again -- and the third as it is. Code that could not resume the generator goes back
// to slow, where Go makes the call.
func (c *compiler) genNextCall(v *ssa.Value, t ssa.GenStep, slow, done amd64.Label) {
	site := v.Calls()[0]
	vs := int32(c.enc.ValueSize)
	c.movImm(scratchC, uint64(t.Entry))
	c.a.Load(scratchC, scratchC, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(regCtx, abi.OffGenEntry, scratchC)
	c.a.Store(regCtx, abi.OffCallClosure, scratchA)
	c.a.MovRR(scratchC, regCtx)
	c.a.Store(scratchC, abi.OffGenObject, scratchB)
	c.a.StoreImm(scratchC, abi.OffGenCursor, 0)
	if site.Argc == 1 {
		c.a.MovQFromX(scratchB, xScratch0)
		c.a.Store(scratchC, abi.OffGenSent+c.enc.NumOffset, scratchB)
		c.a.MovQFromX(scratchB, xScratch1)
		c.a.Store(scratchC, abi.OffGenSent+c.enc.RefOffset, scratchB)
	} else {
		c.storeImm(scratchC, abi.OffGenSent+c.enc.NumOffset, c.enc.Undefined, scratchB)
		c.a.StoreImm(scratchC, abi.OffGenSent+c.enc.RefOffset, 0)
	}
	st, recs := c.callState(v, v.State, 0, 0, 0, -1)
	c.callRecords(v, recs)
	c.movImm(scratchA, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Store(regCtx, abi.OffCallState, scratchA)
	saves := c.savesOf(v)
	for _, sv := range saves {
		if sv.float {
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		} else {
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	restore := func() {
		for _, sv := range saves {
			if sv.float {
				c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
			} else {
				c.spillLoad(amd64.Reg(sv.reg), sv.slot)
			}
		}
	}
	back, miss := c.a.NewLabel(), c.a.NewLabel()
	c.resumeUsed = true
	c.a.LeaLabel(callRet, c.tailReturn(v, st, back))
	c.a.Load(callClosure, regCtx, abi.OffCallClosure)
	c.movImm(callLink, uint64(t.Entry)-uint64(c.enc.LinkGen))
	c.a.LeaLabel(amd64.R10, miss)
	c.genDepth()
	c.a.JmpMem(regCtx, abi.OffGenEntry)
	// The generator returned (yieldExit, genFinish), or Go finished it
	// (resumeCall): what it gave in retNum and retRef, to the call's keep
	// cell first, its pointer word with Go's write barrier while the
	// collector marks.
	c.bindCont(back)
	at := c.keepDisp(v.Index)
	marked, stored := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Store(c.kvr(), at+c.enc.RefOffset, retRef)
	c.a.Store(c.kvr(), at+c.enc.NumOffset, retNum)
	c.a.Bind(stored)
	restore()
	// The result object Go made, which the keep cell holds; or done, the
	// context's generator 0, or not.
	c.a.MovRR(scratchA, regCtx)
	c.a.Load(scratchA, scratchA, abi.OffGenObject)
	c.a.OpImm(amd64.Cmp, scratchA, 1, true)
	c.a.Jcc(amd64.CondE, done)
	word := c.a.NewLabel()
	c.movImm(scratchC, c.enc.False)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondNE, word)
	c.movImm(scratchC, c.enc.True)
	c.a.Bind(word)
	c.a.MovQToX(xScratch1, scratchC)
	// The pool's next object: the value and the done its two properties,
	// and it the call's result -- with Go's write barrier while the
	// collector marks (marking). A pool run out Go fills again, making the
	// object (goMake).
	goMake, marking := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, goMake)
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.a.TestMem8(scratchC, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marking)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects)
	c.a.StoreImm(scratchB, abi.OffPoolObjects, 0)
	c.a.Load(scratchA, scratchC, c.enc.ObjectProps)
	c.a.Load(scratchB, c.kvr(), at+c.enc.NumOffset)
	c.a.Store(scratchA, c.enc.NumOffset, scratchB)
	c.a.Load(scratchB, c.kvr(), at+c.enc.RefOffset)
	c.a.Store(scratchA, c.enc.RefOffset, scratchB)
	c.a.MovQFromX(scratchB, xScratch1)
	c.a.Store(scratchA, vs+c.enc.NumOffset, scratchB)
	c.a.StoreImm(scratchA, vs+c.enc.RefOffset, 0)
	c.a.Store(c.kvr(), at+c.enc.RefOffset, scratchC)
	c.storeImm(c.kvr(), at+c.enc.NumOffset, c.enc.Object, scratchA)
	c.a.Jmp(done)
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		c.a.Store(c.kvr(), at+c.enc.NumOffset, retNum)
		c.a.Lea(scratchA, c.kvr(), at+c.enc.RefOffset)
		c.refStore()
		c.a.Jmp(stored)
		// While the collector marks: the pool's next object given the
		// value while the pool holds it, its pointer word with the barrier
		// (refStore), then taken (poolTakeMarking), its cell cleared with
		// the barrier, which shades it, and the keep cell given it in the
		// value's place -- shaded by the store into the object.
		c.a.Bind(marking)
		c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
		c.a.Op(amd64.Add, scratchB, scratchA, true)
		c.a.Load(scratchC, scratchB, abi.OffPoolObjects-8)
		c.a.Load(scratchC, scratchC, c.enc.ObjectProps)
		c.a.Load(scratchA, c.kvr(), at+c.enc.NumOffset)
		c.a.Store(scratchC, c.enc.NumOffset, scratchA)
		c.a.MovQFromX(scratchA, xScratch1)
		c.a.Store(scratchC, vs+c.enc.NumOffset, scratchA)
		c.a.StoreImm(scratchC, vs+c.enc.RefOffset, 0)
		c.a.Lea(scratchA, scratchC, c.enc.RefOffset)
		c.a.Load(scratchC, c.kvr(), at+c.enc.RefOffset)
		c.refStore()
		c.poolTakeMarking(v, site)
		c.a.Jmp(done)
		// Go makes the object, of the value the keep cell holds, and
		// fills the pool again if it ran out.
		c.a.Bind(goMake)
		c.a.Load(scratchA, c.kvr(), at+c.enc.NumOffset)
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.NumOffset, scratchA)
		c.a.Load(scratchA, c.kvr(), at+c.enc.RefOffset)
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchA)
		c.a.MovQFromX(scratchA, xScratch1)
		c.a.Store(regCtx, abi.OffGoArgs+vs+c.enc.NumOffset, scratchA)
		c.storeImm(regCtx, abi.OffGoArgs+2*vs+c.enc.RefOffset, uint64(site.Pool), scratchA)
		c.callGo(v, uint64(ssa.GoIterResult), v.Index)
		c.a.Jmp(done)
	})
	// Its code could not resume it: Go makes the call, from the registers
	// as they were.
	c.a.Bind(miss)
	restore()
	c.a.Jmp(slow)
}

// mapStep is iterStep's step of a for...of over a Map's or a Set's
// iterator whose next is one of nexts (ssa.CallSite's MapNexts), the
// cursor's state in scratchB: the entry at the iterator's place, where it
// is live and the iterator has not lost its place -- its key, or its value,
// to the call's keep cell, and its place moved past it, as jsMap's next
// moves it -- as V8 inlines a Map iterator's next. Anything else goes to
// slow, where Go steps it: a deleted entry, the end, a collection
// compacted since, an iterator of entries, whose step makes an array. It
// uses every scratch register and xScratch2, and no other.
func (c *compiler) mapStep(v *ssa.Value, nexts [2]uintptr, slow amd64.Label) {
	fail := guardLabel(c, slow)
	// The iterator's next, one of the realm's.
	have := c.a.NewLabel()
	c.a.Load(scratchA, scratchB, c.enc.IterNext+c.enc.RefOffset)
	for _, n := range nexts {
		if n != 0 {
			c.cmpWord(scratchA, uint64(n))
			c.a.Jcc(amd64.CondE, have)
		}
	}
	c.a.Jmp(slow)
	c.a.Bind(have)
	// The iterator, an object whose data is a Map's or a Set's iterator's,
	// not done, of keys or of values.
	c.a.Load(scratchC, scratchB, c.enc.IterIter+c.enc.NumOffset)
	c.cmpWord(scratchC, c.enc.Object)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchA, scratchB, c.enc.IterIter+c.enc.RefOffset)
	c.objectData(scratchB, scratchA, scratchC, c.enc.MapIterData, fail)
	c.a.LoadU8(scratchC, scratchB, c.enc.MapIterDone)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	fail.jump(amd64.CondNE)
	kind := c.a.NewLabel()
	c.a.LoadU8(scratchC, scratchB, c.enc.MapIterKind)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.MapKeys), false)
	c.a.Jcc(amd64.CondE, kind)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.MapValues), false)
	fail.jump(amd64.CondNE)
	c.a.Bind(kind)
	c.a.MovQToX(xScratch2, scratchB)
	// Its collection, not compacted since it found its place, and its
	// place within the entries.
	c.a.Load(scratchA, scratchB, c.enc.MapIterMap)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	fail.jump(amd64.CondE)
	c.a.LoadU32(scratchC, scratchB, c.enc.MapIterGen)
	c.a.CmpMem(scratchC, scratchA, c.enc.MapGen, false)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchB, scratchB, c.enc.MapIterAt)
	c.a.CmpMem(scratchB, scratchA, c.enc.MapEntries+8, true)
	fail.jump(amd64.CondAE)
	// The entry, live, and its key or value no hole.
	c.a.Load(scratchA, scratchA, c.enc.MapEntries)
	c.movImm(scratchC, uint64(c.enc.MapEntrySize))
	c.a.Imul(scratchC, scratchB)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	c.a.Load(scratchC, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchC, c.enc.MapDeleted)
	fail.jump(amd64.CondE)
	// The key, or the value, to the keep cell.
	keep := c.keepDisp(v.Index)
	values, stored := c.a.NewLabel(), c.a.NewLabel()
	c.a.MovQFromX(scratchC, xScratch2)
	c.a.LoadU8(scratchC, scratchC, c.enc.MapIterKind)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.MapKeys), false)
	c.a.Jcc(amd64.CondNE, values)
	for i, at := range [2]int32{0, c.enc.MapEntryValue} {
		if i == 1 {
			c.a.Jmp(stored)
			c.a.Bind(values)
		}
		c.a.Load(scratchC, scratchA, at+c.enc.NumOffset)
		c.cmpWord(scratchC, c.enc.Uninitialized)
		fail.jump(amd64.CondE)
		c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchC)
		c.a.Load(scratchC, scratchA, at+c.enc.RefOffset)
		c.a.Store(c.kvr(), keep+c.enc.RefOffset, scratchC)
	}
	c.a.Bind(stored)
	// Its place past the entry, which is its last.
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.MovQFromX(scratchC, xScratch2)
	c.a.Store(scratchC, c.enc.MapIterAt, scratchB)
	c.a.Load(scratchB, scratchA, c.enc.MapEntrySeq)
	c.a.Store(scratchC, c.enc.MapIterLast, scratchB)
}

// lengthWrite makes call v, an array's length written by a call of Go
// (lengthWrites): its receiver an array, dense, no property of its own,
// whose length may be written, and the value a number that is an integer
// from 0 to its length -- the length set, the elements past it cleared, as
// the VM's setArrayLength shortens it; while the collector marks, each
// pointer cleared with Go's write barrier, which shades it (lengthClear).
// Its result, undefined, is in the call's keep cell. Anything else goes to
// slow, where Go makes it. It uses every scratch register and xScratch2,
// and no other.
func (c *compiler) lengthWrite(v *ssa.Value, slow amd64.Label) {
	fail := guardLabel(c, slow)
	recv, x := v.Args[0], v.Args[1]
	// The value: a number whose truncation is itself, kept in xScratch2.
	if w := c.gpr(x, scratchA); w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.cmpWord(scratchA, abi.NumberLimit)
	fail.jump(amd64.CondAE)
	c.a.MovQToX(xScratch2, scratchA)
	c.a.Cvttsd2si(scratchB, xScratch2)
	c.a.Cvtsi2sd(xScratch2, scratchB, true)
	c.a.MovQFromX(scratchC, xScratch2)
	c.a.Op(amd64.Cmp, scratchC, scratchA, true)
	fail.jump(amd64.CondNE)
	c.a.MovQToX(xScratch2, scratchB)
	// The receiver: a dense array of no property of its own, whose length
	// may be written.
	w := c.gpr(recv, scratchA)
	c.cmpWord(w, c.enc.Object)
	fail.jump(amd64.CondNE)
	c.pointerWord(recv, w)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.a.LoadU8(scratchC, scratchB, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.ClassArray), false)
	fail.jump(amd64.CondNE)
	c.a.LoadU8(scratchC, scratchB, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchC, int32(c.enc.FlagLengthWritable|c.enc.FlagSparse|c.enc.FlagShared), false)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.FlagLengthWritable), false)
	fail.jump(amd64.CondNE)
	c.a.LoadU32(scratchC, scratchB, c.enc.ObjectPropsLen)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	fail.jump(amd64.CondNE)
	// The length, no more than the array's, which becomes it; the
	// elements from it to the old one cleared.
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.Load(scratchC, scratchB, c.enc.ObjectElems+8)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	fail.jump(amd64.CondA)
	c.a.Store(scratchB, c.enc.ObjectElems+8, scratchA)
	c.a.Load(scratchB, scratchB, c.enc.ObjectElems)
	// A value is 16 bytes (lengthWrites).
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	loop, cleared, marked := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.markingLoaded(scratchB)
	c.a.Jcc(amd64.CondNE, marked)
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		c.lengthClear()
		c.a.Jmp(cleared)
	})
	c.a.Bind(loop)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondAE, cleared)
	for at := int32(0); at < c.enc.ValueSize; at += 8 {
		c.a.StoreImm(scratchA, at, 0)
	}
	c.a.OpImm(amd64.Add, scratchA, c.enc.ValueSize, true)
	c.a.Jmp(loop)
	c.a.Bind(cleared)
	keep := c.keepDisp(v.Index)
	c.storeImm(c.kvr(), keep+c.enc.NumOffset, c.enc.Undefined, scratchA)
	c.a.Lea(scratchA, c.kvr(), keep+c.enc.RefOffset)
	c.movImm(scratchC, 0)
	c.storeByFlag()
}

// lengthClear is lengthWrite's clearing while the collector marks: the
// elements from scratchA to scratchC, addresses of an array's, made empty,
// each one's number word as it is, its pointer word, where it has one,
// with Go's write barrier (ptrStore), which shades what it clears, as the
// VM's setArrayLength clears them with Go's. Where it is, and where it
// ends, it keeps in the context's GoArgs, which the call does not read.
func (c *compiler) lengthClear() {
	cur, end := abi.OffGoArgs, abi.OffGoArgs+8
	c.a.Store(regCtx, cur, scratchA)
	c.a.Store(regCtx, end, scratchC)
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Load(scratchA, regCtx, cur)
	c.a.CmpMem(scratchA, regCtx, end, true)
	c.a.Jcc(amd64.CondAE, done)
	c.a.StoreImm(scratchA, c.enc.NumOffset, 0)
	c.a.Lea(scratchA, scratchA, c.enc.RefOffset)
	c.movImm(scratchC, 0)
	c.ptrStore(true)
	c.a.Load(scratchA, regCtx, cur)
	c.a.OpImm(amd64.Add, scratchA, c.enc.ValueSize, true)
	c.a.Store(regCtx, cur, scratchA)
	c.a.Jmp(loop)
	c.a.Bind(done)
}

// storeByFlag is ptrStore, plainly or marking as the collector's flag says:
// the pointer word in scratchC to the address in scratchA. It uses every
// scratch register.
func (c *compiler) storeByFlag() {
	marked, done := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.markingLoaded(scratchB)
	c.a.Jcc(amd64.CondNE, marked)
	c.ptrStore(false)
	c.a.Bind(done)
	c.addCold(amd64Cold{kind: amd64ColdStoreByFlag, l0: marked, l1: done})
}

// keyedStore makes call v, an element's write Go makes from native code
// (ssa.GoKeyedWrite), where the receiver is an array and the key one of
// its dense elements', no hole, while the collector does not mark: the
// value's words stored over the element's, as native code stores an
// array's element, so that a site whose stores Go makes for the objects it
// meets still stores to arrays as it had. Its result, undefined, is in the
// call's keep cell. Anything else goes to slow, where Go stores it. It
// uses every scratch register and every scratch XMM register, and no other.
func (c *compiler) keyedStore(v *ssa.Value, slow amd64.Label) {
	fail := guardLabel(c, slow)
	recv, key, x := v.Args[0], v.Args[1], v.Args[2]
	// The value's words, in xScratch0 and xScratch1.
	w := c.gpr(x, scratchA)
	c.a.MovQToX(xScratch0, w)
	c.pointerWord(x, w)
	c.a.MovQToX(xScratch1, scratchB)
	// The key, a number whose truncation is itself, in xScratch2.
	if w := c.gpr(key, scratchA); w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.cmpWord(scratchA, abi.NumberLimit)
	fail.jump(amd64.CondAE)
	c.a.MovQToX(xScratch2, scratchA)
	c.a.Cvttsd2si(scratchB, xScratch2)
	c.a.Cvtsi2sd(xScratch2, scratchB, true)
	c.a.MovQFromX(scratchC, xScratch2)
	c.a.Op(amd64.Cmp, scratchC, scratchA, true)
	fail.jump(amd64.CondNE)
	c.a.MovQToX(xScratch2, scratchB)
	// The receiver, an array, the collector not marking.
	w = c.gpr(recv, scratchA)
	c.cmpWord(w, c.enc.Object)
	fail.jump(amd64.CondNE)
	c.pointerWord(recv, w)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.a.LoadU8(scratchC, scratchB, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.ClassArray), false)
	fail.jump(amd64.CondNE)
	// Elements an array literal's arrays share are Go's to copy first.
	c.a.TestMem8(scratchB, c.enc.ObjectFlags, c.enc.FlagShared)
	fail.jump(amd64.CondNE)
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.markingLoaded(scratchC)
	fail.jump(amd64.CondNE)
	// The element, within the dense ones and no hole: a writable data
	// property's.
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.CmpMem(scratchA, scratchB, c.enc.ObjectElems+8, true)
	fail.jump(amd64.CondAE)
	c.a.Load(scratchB, scratchB, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchC, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchC, c.enc.Uninitialized)
	fail.jump(amd64.CondE)
	c.a.MovQFromX(scratchC, xScratch0)
	c.a.Store(scratchA, c.enc.NumOffset, scratchC)
	c.a.MovQFromX(scratchC, xScratch1)
	c.a.Store(scratchA, c.enc.RefOffset, scratchC)
	keep := c.keepDisp(v.Index)
	c.storeImm(c.kvr(), keep+c.enc.NumOffset, c.enc.Undefined, scratchA)
	c.storeImm(c.kvr(), keep+c.enc.RefOffset, 0, scratchA)
}

// keyedHas makes call v, key in obj, which Go answers from native code
// (ssa.GoHas), where obj is an array and key an integer index: true where
// it names one of the array's dense elements that is no hole -- the
// array's own data property; false where it names none, the array is
// dense, so that no index is a property of its own, and its prototypes are
// the function's (ssa.Func's ArrayProtos), as they were, with no element
// nor index of theirs (noElementsDep) -- the index below 2**31, which is
// what an atom of an index carries, and what the VM's look at their tables
// tells of. A key string is looked up in the VM's cache of the operator's
// answers (ssa.Func's HasCache, abi.HasCacheBits), which Go fills: the
// entry of the string, the object's shape and its prototype, its chain's
// validity cell valid, answers. The answer is in the call's keep cell, as
// Go's is. Anything else goes to slow, where Go answers it: a key of
// another kind, an object of another class, a sparse array, prototypes
// that have changed, a string the cache does not answer for the object.
// It uses every scratch register, xScratch1 and xScratch2, and no other.
func (c *compiler) keyedHas(v *ssa.Value, slow amd64.Label) {
	fail := guardLabel(c, slow)
	key, recv := v.Args[0], v.Args[1]
	protos := c.f.ArrayProtos
	absent, named := slow, slow
	if protos[0].Object != 0 {
		absent = c.a.NewLabel()
	}
	if c.f.HasCache != 0 {
		named = c.a.NewLabel()
	}
	// The key, a number whose truncation is itself, in xScratch2.
	if w := c.gpr(key, scratchA); w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.cmpWord(scratchA, abi.NumberLimit)
	c.a.Jcc(amd64.CondAE, named)
	c.a.MovQToX(xScratch2, scratchA)
	c.a.Cvttsd2si(scratchB, xScratch2)
	c.a.Cvtsi2sd(xScratch2, scratchB, true)
	c.a.MovQFromX(scratchC, xScratch2)
	c.a.Op(amd64.Cmp, scratchC, scratchA, true)
	fail.jump(amd64.CondNE)
	c.a.MovQToX(xScratch2, scratchB)
	// The object, an array, in xScratch1.
	w := c.gpr(recv, scratchA)
	c.cmpWord(w, c.enc.Object)
	fail.jump(amd64.CondNE)
	c.pointerWord(recv, w)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.a.LoadU8(scratchC, scratchB, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.ClassArray), false)
	fail.jump(amd64.CondNE)
	c.a.MovQToX(xScratch1, scratchB)
	// The element, within the dense ones -- a negative key is, unsigned,
	// a count past them -- and no hole.
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.CmpMem(scratchA, scratchB, c.enc.ObjectElems+8, true)
	c.a.Jcc(amd64.CondAE, absent)
	c.a.Load(scratchB, scratchB, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchC, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchC, c.enc.Uninitialized)
	c.a.Jcc(amd64.CondE, absent)
	keep := c.keepDisp(v.Index)
	answer := func(yes bool) {
		word := c.enc.False
		if yes {
			word = c.enc.True
		}
		c.storeImm(c.kvr(), keep+c.enc.NumOffset, word, scratchA)
		c.storeImm(c.kvr(), keep+c.enc.RefOffset, 0, scratchA)
	}
	answer(true)
	done := c.a.NewLabel()
	if protos[0].Object != 0 {
		c.a.Jmp(done)
		// No such element: an index an atom carries, of a dense array
		// whose prototypes are as they were.
		c.a.Bind(absent)
		c.a.MovQFromX(scratchA, xScratch2)
		c.a.ShiftImm(amd64.Shr, scratchA, 31, true)
		fail.jump(amd64.CondNE)
		c.a.MovQFromX(scratchC, xScratch1)
		c.a.LoadU8(scratchB, scratchC, c.enc.ObjectFlags)
		c.a.OpImm(amd64.And, scratchB, int32(c.enc.FlagSparse), false)
		fail.jump(amd64.CondNE)
		c.loadProtoPlain(scratchB, scratchC)
		c.cmpWord(scratchB, uint64(protos[0].Object))
		fail.jump(amd64.CondNE)
		c.noElementsDep()
		answer(false)
	}
	if c.f.HasCache != 0 {
		c.a.Jmp(done)
		// A string, its pointer in xScratch2, of an object, its pointer
		// in xScratch1 and its shape in scratchC, which the cache's entry
		// at its slot, in scratchA, answers.
		c.a.Bind(named)
		c.cmpWord(scratchA, c.enc.String)
		fail.jump(amd64.CondNE)
		c.pointerWord(key, scratchA)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		fail.jump(amd64.CondE)
		c.a.MovQToX(xScratch2, scratchB)
		w := c.gpr(recv, scratchA)
		c.cmpWord(w, c.enc.Object)
		fail.jump(amd64.CondNE)
		c.pointerWord(recv, w)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		fail.jump(amd64.CondE)
		c.a.MovQToX(xScratch1, scratchB)
		c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		fail.jump(amd64.CondE)
		c.a.MovQFromX(scratchA, xScratch2)
		c.a.ShiftImm(amd64.Shr, scratchA, 4, true)
		c.a.MovRR(scratchB, scratchC)
		c.a.ShiftImm(amd64.Shr, scratchB, 4, true)
		c.a.Op(amd64.Xor, scratchA, scratchB, true)
		c.movImm(scratchB, abi.HasCacheMul)
		c.a.Imul(scratchA, scratchB)
		c.a.ShiftImm(amd64.Shr, scratchA, 64-abi.HasCacheBits+abi.HasCacheWaysLog, true)
		c.a.ShiftImm(amd64.Shl, scratchA, hasEntryShift+abi.HasCacheWaysLog, true)
		c.movImm(scratchB, uint64(c.f.HasCache))
		c.a.AddMem(scratchA, scratchB, 0)
		// The set's entries, the newest first.
		hit := c.a.NewLabel()
		for way := range abi.HasCacheWays {
			next := slow
			if way < abi.HasCacheWays-1 {
				next = c.a.NewLabel()
			}
			c.a.MovQFromX(scratchB, xScratch2)
			c.a.CmpMem(scratchB, scratchA, abi.HasEntryKey, true)
			c.a.Jcc(amd64.CondNE, next)
			c.a.CmpMem(scratchC, scratchA, abi.HasEntryShape, true)
			c.a.Jcc(amd64.CondNE, next)
			c.a.MovQFromX(scratchB, xScratch1)
			// An object that keeps its prototype in its table (FlagPoly)
			// is read as of none, which matches no entry: the VM keeps none
			// for such an object of no prototype, and answers it.
			c.loadProtoPlain(scratchB, scratchB)
			c.a.CmpMem(scratchB, scratchA, abi.HasEntryProto, true)
			c.a.Jcc(amd64.CondNE, next)
			if way < abi.HasCacheWays-1 {
				c.a.Jmp(hit)
				c.a.Bind(next)
				c.a.OpImm(amd64.Add, scratchA, abi.HasEntrySize, true)
			}
		}
		c.a.Bind(hit)
		c.a.Load(scratchB, scratchA, abi.HasEntryCell)
		c.a.LoadU8(scratchB, scratchB, 0)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		fail.jump(amd64.CondE)
		c.a.LoadU8(scratchB, scratchA, abi.HasEntryHas)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		no := c.a.NewLabel()
		c.a.Jcc(amd64.CondE, no)
		answer(true)
		c.a.Jmp(done)
		c.a.Bind(no)
		answer(false)
	}
	c.a.Bind(done)
}

// iterRelease marks the cursor closed whose iteration state is at scratchB
// released (abi.IterReleased, the byte past Encoding's IterDone), as the
// VM's iter_close does for an array's: its loop or pattern reads it no
// more, and the next cursor over an array takes its place. Another's mark
// nothing reads. It uses scratchC.
func (c *compiler) iterRelease() {
	if c.enc.IterState != 0 {
		c.movImm(scratchC, 1)
		c.a.Store8(scratchB, c.enc.IterDone+abi.IterReleased, scratchC)
	}
}

// hasEntryShift is log2 of abi.HasEntrySize, which an entry's slot is
// shifted by.
const hasEntryShift = 6

var _ [0]struct{} = [abi.HasEntrySize - 1<<hasEntryShift]struct{}{}

// stepNexts are the Map's and Set's iterators' next functions a loop's
// step v natively steps the iterators of (ssa.CallSite's MapNexts), none
// where the encoding has no Map iterators' layout.
func stepNexts(v *ssa.Value, enc abi.Encoding) [2]uintptr {
	if enc.MapIterData == 0 || len(v.Calls()) != 1 {
		return [2]uintptr{}
	}
	return v.Calls()[0].MapNexts
}

// goCallOp is goCall's, of the call of Go op (ssa.CallSite's Go, and what
// goOpWord adds), described (goState). saving -- a native call's, made by
// Go -- it goes through the routine that saves every allocatable register
// across it (goCalling), not only what lives past it: a native call's
// state, which its exit reads, has its operands in registers that need not
// live past it (allocate), as a call of Go's state does not. Otherwise it
// saves what lives past it itself (goCallingLive), which costs a call
// less.
func (c *compiler) goCallOp(v *ssa.Value, op uint64, guard guardTo, saving bool) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	// Its operands, which it writes: a description's, which Go would read
	// at every call (goState), had cost more than the stores they save.
	for i, x := range v.Args {
		c.goArg(v, abi.OffGoArgs+int32(i)*size, x)
	}
	c.goCallWritten(v, op, saving)
}

// goCallWritten is goCallOp of operands written to the context's GoArgs
// already.
func (c *compiler) goCallWritten(v *ssa.Value, op uint64, saving bool) {
	if framesOperator(v) {
		// The frames it is made from, as a native call's (call).
		cs, recs := c.callState(v, v.State, 0, 0, 0, -1)
		c.callRecords(v, recs)
		c.movImm(scratchA, uint64(uintptr(unsafe.Pointer(cs))))
		c.a.Store(regCtx, abi.OffCallState, scratchA)
	}
	st, _ := c.goState(op, v.Index, v, nil)
	// Refused, it leaves, as its guard does: Go sends it there.
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	c.goCatch = c.catchStub(v)
	if saving {
		c.goCalling(st, &stub)
	} else {
		c.goCallingLive(v, st, stub)
	}
	c.goCatch = 0
	c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
	c.setG(v, scratchA)
}

// goCallWindow is goCallOp for a call of Go of more operands than the
// context has room for (windowGoCall), or of a built-in its site learned
// (goWindowSite): they are written to the callee's window past the VM's
// stack's top, where Go reads them, the room checked first, as a native
// call's -- without it, the call leaves -- and the call's word says so
// (abi.GoOpWindow). The window starts where the top is while Go runs:
// past the register snapshot the saving routine pushes at the frame's
// end (savingCall), where saving says the call goes through it, at the
// frame's end otherwise (goCallingLive).
func (c *compiler) goCallWindow(v *ssa.Value, op uint64, guard guardTo, saving bool, builtin uintptr) {
	vs := int32(c.enc.ValueSize)
	op |= abi.GoOpWindow
	method := op>>abi.GoOpKindShift&0xff == abi.GoCallMethod
	st, _ := c.goState(op, v.Index, v, nil)
	builtin = goBuiltinOf(st, saving, builtin, c.enc)
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	room := int32(len(v.Args) + 1)
	if method {
		room--
	}
	snap := int32(c.snapshotSlots(saving))
	c.a.Load(scratchC, regCtx, abi.OffStackTop)
	c.a.Load(scratchC, scratchC, 0)
	c.a.Lea(scratchC, scratchC, snap)
	c.a.Lea(scratchB, scratchC, room)
	c.a.CmpMem(scratchB, regCtx, abi.OffStackEnd, true)
	c.a.Jcc(amd64.CondA, stub)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.AddMem(scratchC, regCtx, abi.OffStackBase)
	c.a.MovQToX(xScratch2, scratchC)
	inC := true
	for i, x := range v.Args {
		c.directOperand(v, x, true, windowGoDisp(i, method, vs), &inC)
	}
	// Past what the frame Go makes there raises the high water to: the
	// callee's own, of fewer parameters than the call has arguments.
	c.windowHighWater(int(room))
	c.windowShade(v, method, snap)
	if saving {
		c.goCatch = c.catchStub(v)
		c.goCalling(st, &stub)
		c.goCatch = 0
	} else {
		c.goCatch, c.goBuiltin = c.catchStub(v), builtin
		c.goCallingLive(v, st, stub)
		c.goCatch, c.goBuiltin = 0, 0
	}
	c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
	c.setG(v, scratchA)
}

// windowShade stores again, through storeRef while the collector marks,
// the pointer words goCallWindow wrote of call v's operands to the
// callee's window snap slots past the VM's stack's top, as every pointer
// native code stores while it marks: the window is memory the collector
// scans and may have scanned already, and an operand's other holders need
// not keep it until the mark ends. Idle, the flag's test alone; the
// stores out of line. It uses the scratch registers; every register the
// code allocates is kept (refStore).
func (c *compiler) windowShade(v *ssa.Value, method bool, snap int32) {
	if c.enc.WriteBarrier == 0 {
		return
	}
	vs := int32(c.enc.ValueSize)
	marked, done := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		for i, x := range v.Args {
			if c.scalar(x) {
				continue
			}
			// The window's address again at each: refStore keeps no
			// scratch register.
			c.a.Load(scratchA, regCtx, abi.OffStackTop)
			c.a.Load(scratchA, scratchA, 0)
			c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
			c.a.AddMem(scratchA, regCtx, abi.OffStackBase)
			c.a.Lea(scratchA, scratchA, snap*vs+windowGoDisp(i, method, vs)+c.enc.RefOffset)
			c.a.Load(scratchC, scratchA, 0)
			c.refStore()
		}
		c.a.Jmp(done)
	})
	c.a.Bind(done)
}

// goArg writes x's words to the context's operand at at (abi.GoArg): its
// number word (reusing x's location when held at v rather than re-boxing),
// and its pointer word read where it came from, or 0 for a known non-pointer.
func (c *compiler) goArg(v *ssa.Value, at int32, x *ssa.Value) {
	var w amd64.Reg
	if remat(x) && (v == nil || !c.held(x, v)) {
		c.materialize(x, scratchA)
		w = scratchA
	} else {
		w = c.gpr(x, scratchA)
	}
	c.a.Store(regCtx, at+c.enc.NumOffset, w)
	if x.Shadow != nil || c.origin.At(x) >= 0 {
		number, have := c.a.NewLabel(), c.a.NewLabel()
		c.cmpWord(w, abi.NumberLimit)
		c.a.Jcc(amd64.CondB, c.addLeft(v, at, number))
		c.pointerWord(x, w)
		c.a.Jmp(have)
		c.a.Bind(number)
		c.movImm(scratchB, 0)
		c.a.Bind(have)
		c.a.Store(regCtx, at+c.enc.RefOffset, scratchB)
		return
	}
	c.storeImm(regCtx, at+c.enc.RefOffset, 0, scratchB)
	if v != nil && c.addAt == v {
		number := c.a.NewLabel()
		c.cmpWord(w, abi.NumberLimit)
		c.a.Jcc(amd64.CondB, c.addLeft(v, at, number))
		c.a.Bind(number)
	}
}

// addLeft is where goArg goes with the operand at at of v, a call of Go, a
// number: on at number, or, with the left operand of the addition addCall
// makes, to the code of two numbers, which goes on there with any other.
func (c *compiler) addLeft(v *ssa.Value, at int32, number amd64.Label) amd64.Label {
	if v == nil || c.addAt != v || at != abi.OffGoArgs {
		return number
	}
	c.addAt = nil
	nums := c.a.NewLabel()
	c.addCold(amd64Cold{kind: amd64ColdAddNumbers, l0: nums, l1: number, l2: c.addDone, v: v})
	return nums
}

// tailSelf is a call in tail position (ssa.OpTailSelf). Where the stack is
// shallow the call is made after it. Deeper, the frame is given up, as
// the interpreter gives it up, from a frame the interpreter gives up: a
// call of the closure the frame runs writes its arguments to the frame's
// parameters, undefined to its other locals, and enters the code at its
// start again, a loop in the frame; in a native callee's frame, a call of
// a function the call has (tailJump) puts that function's frame in this
// one's place and goes on in its code. Each argument's words are read into
// the context's operands first, since a parameter may be where one is --
// where the collector does not see them: while it marks, each pointer is
// stored through Go's write barrier first (refStore, into the context's
// Shade), which shades it, whatever of the frame it has scanned as the
// frame is written. The call polls, as a back-edge does, but where the
// code's start, which it jumps to, polls (ssa.TailPolled). Register code's
// (ssa.TailWindow) writes its window, the function, the receiver and the
// arguments, to its registers, and the receiver to the VM's frame where Go
// entered the code with one (abi.Context's FrameThis). Any other call
// leaves for Go to make. All but the depth's check is out of line
// (tailDeep), as a call's paths that are not its own are: the frame given
// up only past tailCallDepth frames, a call in tail position is a call
// where the stack is shallow, whose site had been some 750 bytes of
// register code's call path -- the jump to another function's code, its
// window written register by register, among them -- that it jumped over.
func (c *compiler) tailSelf(v *ssa.Value, guard guardTo) {
	shallow, deep := c.a.NewLabel(), c.a.NewLabel()
	c.depthPast(0, abi.OffBoundsDepthTail, scratchA, scratchB)
	c.a.Jcc(amd64.CondAE, deep)
	gl, gf := encodeGuard(v, guard)
	c.addCold(amd64Cold{kind: amd64ColdTailSelf, v: v, l0: deep, l1: shallow, l2: gl, flags: gf})
	c.a.Bind(shallow)
}

// tailLevel compares the level a call in tail position is made in, past
// the frames inlined in it, its call's included (v's Index), with the
// level whose frame is tailCallDepth deep (abi.Bounds' TailLevel): below
// it the stack is shallow (OpTailRoom, OpTailShallow). It uses scratchA
// and scratchB.
func (c *compiler) tailLevel(v *ssa.Value) {
	// The level's depth past the frames inlined in it, its call's
	// included.
	c.depthPast(int32(v.Index), abi.OffBoundsDepthTail, scratchA, scratchB)
}

// depthPast sets the flags for whether the frame n frames past the
// level's own -- its depth word (abi.LevelDepth) and n frames more
// (abi.DepthFrames) -- is at or past the depth abi.Bounds says at off
// (DepthLimit, DepthTail, depth words' depths with no level), which
// CondAE then says: the word's level and low bit, below its depth, never
// make it so. It uses a and b.
func (c *compiler) depthPast(n, off int32, a, b amd64.Reg) {
	c.a.Load(a, c.kvr(), c.hvo(abi.LevelDepth))
	if d := abi.DepthFrames(int64(n)); d == int64(int32(d)) && d != 0 {
		c.a.OpImm(amd64.Add, a, int32(d), true)
	} else if d != 0 {
		c.movImm(b, uint64(d))
		c.a.Op(amd64.Add, a, b, true)
	}
	c.a.Load(b, regCtx, abi.OffBounds)
	c.a.CmpMem(a, b, off, true)
}

// tailDeep is tailSelf's call deep in the stack, out of line: it leaves,
// jumps or exits, or, where it has nothing to make, falls through to the
// call made after it. Where that call is Go's (ssa.TailGo), a callee it
// has nothing to jump to in a native callee's frame goes on to shallow,
// that call of Go, which Go makes with the frame given up where it can
// and refuses where it cannot, the call then leaving.
func (c *compiler) tailDeep(v *ssa.Value, guard guardTo, shallow amd64.Label) {
	args, entry := v.Args[1:], c.entryAt(0)
	var this *ssa.Value
	if v.Key&1 != 0 {
		args, this = args[:len(args)-1], args[len(args)-1]
	}
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	if entry == nil || len(args)+1 > abi.MaxGoArgs {
		c.a.Jmp(stub)
		return
	}
	miss := stub
	if v.Key&ssa.TailGo != 0 && c.enc.CallGo != 0 {
		// A native callee's frame's (its depth word's low bit clear) call
		// of a function of no closure, a built-in's, which the checks keep
		// in the level's header (CallCallee): the call of Go. A frame Go
		// entered, whose call of Go would not give it up, and a closure's
		// call, leave.
		miss = c.a.NewLabel()
		c.addCold(amd64Cold{kind: amd64ColdTailGoBuiltin, l0: miss, l1: stub, l2: shallow})
	}
	if v.Key&ssa.TailPolled == 0 {
		poll, polled := c.a.NewLabel(), c.a.NewLabel()
		c.a.Load(scratchB, regCtx, abi.OffBackEdges)
		c.a.DecMem(scratchB, 0)
		c.a.Jcc(amd64.CondLE, poll)
		c.addCold(amd64Cold{kind: amd64ColdTailPoll, v: v, l0: poll, l1: polled})
		c.a.Bind(polled)
	}
	c.a.Load(scratchA, c.ownBase(abi.LevelTailFrame), c.ownDisp(abi.LevelTailFrame, abi.OffTailFrame))
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	guard.jump(amd64.CondE)
	if v.Key&ssa.TailCells != 0 {
		// Code whose captured registers are in cells of their own: a
		// native callee's frame alone (its depth word's low bit clear),
		// whose cells are closed and none of whose slots a closure shares;
		// one Go entered has them open on the frame, and Go makes the
		// call (ssa.TailCells).
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelDepth))
		c.a.TestImm(scratchA, 1, false)
		c.a.Jcc(amd64.CondNE, stub)
	}
	if !c.reference(v, v.Args[0], c.enc.Object, guard) {
		return
	}
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), scratchC)
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	fnDirect, thisUndef := tailUnstaged(v, args)
	for i, x := range args {
		if !(i == 0 && fnDirect || i == 1 && thisUndef) {
			c.goArg(v, abi.OffGoArgs+int32(i)*size, x)
		}
	}
	if this != nil {
		c.goArg(v, abi.OffGoArgs+int32(len(args))*size, this)
	}
	marked, shaded := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Bind(shaded)
	staged := len(args)
	if this != nil {
		staged++
	}
	c.addCold(amd64Cold{kind: amd64ColdTailShade, l0: marked, l1: shaded, i0: int32(staged), flags: uint8(b2u(fnDirect) | b2u(thisUndef)<<1)})
	other := c.a.NewLabel()
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.objectData(scratchB, scratchC, scratchC, c.enc.FuncData, guard)
	c.a.Load(scratchB, scratchB, c.enc.FuncClosure)
	c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelClosure))
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	c.a.Jcc(amd64.CondNE, other)
	slots := int(v.Const.Bits)
	if v.Key&ssa.TailWindow != 0 {
		// Register code's window: its function, receiver, parameters and
		// bindings, which the interpreter's call makes and its code's
		// start reads -- not its temporaries, which the code writes before
		// it reads them, as a native call leaves them (windowSetup).
		slots = min(slots, c.tailRegs())
	}
	for i := range slots {
		nb, nd := c.slotAddr(i, false, scratchC)
		rb, rd := c.slotAddr(i, true, scratchC)
		if i == 0 && fnDirect {
			c.storeImm(nb, nd, c.enc.Object, scratchB)
			c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.Store(rb, rd, scratchA)
			continue
		}
		if i == 1 && v.Key&ssa.TailArrow != 0 {
			// An arrow's register 1, the this it captured, which a call
			// of itself keeps: the receiver staged is the call's.
			continue
		}
		if i < v.Index && i < len(args) && !(i == 0 && fnDirect || i == 1 && thisUndef) {
			at := abi.OffGoArgs + int32(i)*size
			c.a.Load(scratchA, regCtx, at+c.enc.NumOffset)
			c.a.Store(nb, nd, scratchA)
			c.a.Load(scratchA, regCtx, at+c.enc.RefOffset)
			c.a.Store(rb, rd, scratchA)
			continue
		}
		c.movImm(scratchA, c.enc.Undefined)
		c.a.Store(nb, nd, scratchA)
		c.storeImm(rb, rd, 0, scratchB)
	}
	if v.Key&2 != 0 {
		// The receiver, the context's and the VM's frame's, if Go
		// entered the code with it.
		at := abi.OffGoArgs + int32(len(args))*size
		none := c.a.NewLabel()
		c.a.Load(scratchA, regCtx, at+c.enc.NumOffset)
		c.a.Load(scratchB, regCtx, at+c.enc.RefOffset)
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis+c.enc.NumOffset), scratchA)
		c.a.Store(c.ownBase(abi.LevelThis), c.ownDisp(abi.LevelThis, abi.OffThis+c.enc.RefOffset), scratchB)
		c.a.Load(scratchC, c.ownBase(abi.LevelFrameThis), c.ownDisp(abi.LevelFrameThis, abi.OffFrameThis))
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		c.a.Jcc(amd64.CondE, none)
		c.a.Store(scratchC, c.enc.NumOffset, scratchA)
		c.a.Store(scratchC, c.enc.RefOffset, scratchB)
		c.a.Bind(none)
	}
	if v.Key&ssa.TailWindow != 0 {
		// Register code's receiver, its register 1, written above: the
		// VM's frame's too, if Go entered the code with it, which
		// load_this reads.
		at := abi.OffGoArgs + size
		none := c.a.NewLabel()
		c.a.Load(scratchC, c.ownBase(abi.LevelFrameThis), c.ownDisp(abi.LevelFrameThis, abi.OffFrameThis))
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		c.a.Jcc(amd64.CondE, none)
		if v.Key&ssa.TailArrow != 0 {
			// An arrow's: the this it captured, its register 1, kept.
			nb, nd := c.slotAddr(1, false, scratchB)
			rb, rd := c.slotAddr(1, true, scratchB)
			c.a.Load(scratchA, nb, nd)
			c.a.Store(scratchC, c.enc.NumOffset, scratchA)
			c.a.Load(scratchA, rb, rd)
			c.a.Store(scratchC, c.enc.RefOffset, scratchA)
		} else if thisUndef {
			c.storeImm(scratchC, c.enc.NumOffset, c.enc.Undefined, scratchA)
			c.storeImm(scratchC, c.enc.RefOffset, 0, scratchA)
		} else {
			c.a.Load(scratchA, regCtx, at+c.enc.NumOffset)
			c.a.Store(scratchC, c.enc.NumOffset, scratchA)
			c.a.Load(scratchA, regCtx, at+c.enc.RefOffset)
			c.a.Store(scratchC, c.enc.RefOffset, scratchA)
		}
		c.a.Bind(none)
	}
	c.a.Jmp(c.startLabel())
	c.a.Bind(other)
	window := v.Key&ssa.TailWindow != 0
	var sitesBuf [8]*ssa.CallSite
	sites := sitesBuf[:0]
	// The call's first function is jumped to too where the call is
	// generic (its Generic, the case of any other function, which is the
	// call's and not the function's): left out, a call whose functions
	// a compile knew from its site's feedback before any exit taught them
	// -- the first the one it calls most -- had every such call of it
	// deep in the stack leave native code, never learned, two thousand
	// times a run of buble's findScope.
	for _, t := range v.Calls() {
		if t.Go == 0 && !t.Literal && !t.Push && !t.Pop && !t.Alloc && !t.Receiver && (t.Via == 0 || window && len(args) >= 2 && !thisUndef) && t.Pool == 0 && !t.Coerce && t.Entry != 0 && (!t.FrameArgs || window) && !t.Function &&
			(t.Window != 0) == window && (!window || !t.ArrowThis && t.Global == 0 && t.Table == 0 && !t.Forward && !t.Super) {
			sites = append(sites, t)
		}
	}
	var gen *ssa.CallSite
	if window && c.enc.ValueSize == 16 && c.enc.HintSlotSize == 32 && c.enc.LinkBody != 0 && c.enc.LinkFrame != 0 && c.enc.LinkParams != 0 && c.enc.LinkFlags != 0 {
		for _, t := range v.Calls() {
			// Any site of the call's, generic or not: past the functions it
			// jumps to, any other with code goes through its link, where Go
			// had made the call at a host exit at every such call, the call
			// never compiled again for it -- as a deep call in tail
			// position is one the caller's next compile does not learn.
			// So is a generic call through Function.prototype.call
			// (genericVia): G.call(x, ...) of any G with code.
			if t.Go == 0 && !t.Forward && !t.Super && t.Pool == 0 && (t.Via == 0 || genericVia(t)) && t.Table == 0 && t.Global == 0 && t.GenericRealm != 0 {
				gen = t
				break
			}
		}
	}
	// A callee with no code the frame's checks jump to -- one no site
	// learned, or one a site learned whose link has no body
	// (windowTailJump's noBody): the VM's linkTail first, in a native
	// callee's level.
	lt := c.tailLink(v, len(args), fnDirect, thisUndef, miss)
	if len(sites) == 0 && gen == nil {
		c.a.Jmp(lt)
		return
	}
	if !window || c.enc.CallGo == 0 {
		// A native callee's frame, which returns to native code: register
		// code's in a frame Go entered too, which Go gives to the callee
		// first (windowTailJump).
		guard.jump(c.testNativeCaller())
	}
	var again amd64.Label
	for k, t := range sites {
		next := c.a.NewLabel()
		c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
		if t.Via != 0 {
			c.cmpWord(scratchC, uint64(t.Via))
			c.a.Jcc(amd64.CondNE, next)
			gFn := abi.OffGoArgs + size
			c.a.Load(scratchA, regCtx, gFn+c.enc.NumOffset)
			c.cmpWord(scratchA, c.enc.Object)
			c.a.Jcc(amd64.CondNE, next)
			c.a.Load(scratchC, regCtx, gFn+c.enc.RefOffset)
		}
		if t.ByCode != 0 {
			if t.Via != 0 {
				byMiss, byHit := c.a.NewLabel(), c.a.NewLabel()
				c.byCode(t, 0, false, byMiss)
				c.a.Jmp(byHit)
				c.a.Bind(byMiss)
				c.movImm(scratchA, uint64(t.Via))
				c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), scratchA)
				c.a.Jmp(next)
				c.a.Bind(byHit)
			} else {
				again = c.byCode(t, again, byCodeNext(sites, k), next)
			}
		} else {
			c.cmpWord(scratchC, uint64(t.Callee))
			c.a.Jcc(amd64.CondNE, next)
		}
		if window {
			c.windowTailJump(v, t, len(args), fnDirect, thisUndef, guard, lt)
		} else {
			c.tailJump(t, len(args), this != nil, guard)
		}
		c.a.Bind(next)
	}
	if gen != nil && (gen.Via == 0 || len(args) >= 2 && !thisUndef) {
		// Its misses linkTail's, but through Function.prototype.call, whose
		// operands they leave moved (goArgsShift).
		miss := lt
		if gen.Via != 0 {
			miss = stub
		}
		c.genericWindowTailJump(v, gen, len(args), fnDirect, thisUndef, miss)
	}
	c.a.Jmp(lt)
}

// tailGoBuiltin goes, deep in the stack, at a call in tail position whose
// function is in scratchC where loaded, else in the level's header
// (CallCallee), to shallow, the call of Go the code makes there
// (ssa.TailGo), where the frame is a native callee's (its depth word's low
// bit clear) and the function is of no closure -- a built-in, a bound
// function -- and to leave otherwise: Go gives the frame up for a built-in
// (the VM's jitRegBuiltinPutOff), which only it may, and refuses the rest
// at once. It uses scratchA to scratchC.
func (c *compiler) tailGoBuiltin(leave, shallow amd64.Label, loaded bool) {
	c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelDepth))
	c.a.TestImm(scratchA, 1, false)
	c.a.Jcc(amd64.CondNE, leave)
	if !loaded {
		c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
	}
	c.objectData(scratchB, scratchC, scratchA, c.enc.FuncData, guardLabel(c, leave))
	c.a.Load(scratchB, scratchB, c.enc.FuncClosure)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNE, leave)
	c.a.Jmp(shallow)
}

// tailLink is where tailDeep's call in tail position v, of register code,
// whose n operands are staged in the context's GoArgs -- the function, the
// receiver, the arguments; the function in the header's CallCallee where
// fn, the receiver undefined where this -- goes where its callee has no
// code it jumps to: in a native callee's level, a context that names a
// Region, the VM's linkTail (abi.Encoding's LinkTailRoutine), which gives
// the level's frame up and makes the call by the handlers in its caller's
// call's place, or goes on at stub, the call's exit, the code as it left
// it (linkTail's inputs: the function staged, the level's words in the
// context, the call's kind and argument count in scratchA, the level's
// depth word in scratchC, the exit in the In words' InLinkFail); anywhere
// else stub. Its label, or stub where the code has no such call.
func (c *compiler) tailLink(v *ssa.Value, n int, fn, this bool, stub amd64.Label) amd64.Label {
	if c.enc.LinkTailRoutine == 0 || v.Key&ssa.TailWindow == 0 || c.f.GenEntry || n < 2 || n > abi.MaxGoArgs || n-2 > 0xff {
		return stub
	}
	l := c.a.NewLabel()
	c.addCold(amd64Cold{kind: amd64ColdTailLink, l0: l, l1: stub, i0: int32(n), flags: uint8(b2u(fn) | b2u(this)<<1)})
	return l
}

// tailShade shades, while the collector marks, the staged operands of a
// call in tail position (tailDeep) -- the first staged of them, the
// callee the context's CallCallee keeps where fnDirect, the receiver
// where thisUndef not staged -- through the barrier's routine, as the
// frame is written with them. It uses every scratch register.
func (c *compiler) tailShade(staged int, fnDirect, thisUndef bool) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	for i := range staged {
		c.a.Lea(scratchA, regCtx, abi.OffShade)
		switch {
		case i == 0 && fnDirect:
			// The callee, which the frame's register 0 is given.
			c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
		case i == 1 && thisUndef:
			continue
		default:
			c.a.Load(scratchC, regCtx, abi.OffGoArgs+int32(i)*size+c.enc.RefOffset)
		}
		c.refStore()
	}
	// Shaded, kept no longer (abi.Context's Shade).
	c.storeImm(regCtx, abi.OffShade, 0, scratchB)
}

// tailInits reports whether register code's tail entry (tailEntry) has
// bindings to make: its call entry makes those past its parameters, but
// for code whose frame a call enters has none (ssa.Func's ParamsOnly).
func (c *core) tailInits() bool {
	return !c.f.ParamsOnly && !c.f.StartOnly && c.f.Params < c.f.InitLocals()
}

// tailRegs is how many of its window's registers a call of the code's own
// function in tail position in place (tailDeep) writes: those its start
// reads from the frame -- the parameters, and the bindings past them where
// the start reads those too (ssa.Func's ParamsOnly).
func (c *core) tailRegs() int {
	if c.f.ParamsOnly {
		return c.f.Params
	}
	return c.f.InitLocals()
}

// tailUnstaged reports which of register code's window's operands of v, a
// call in tail position (ssa.OpTailSelf, TailWindow), args, tailDeep
// writes to the frame without staging them in the context's operands:
// its function, the callee, whose pointer word the context's CallCallee
// keeps, and a plain call's receiver, undefined, which the callee's
// window is given without them. Each staged had been four words stored
// and four loaded more at every call.
func tailUnstaged(v *ssa.Value, args []*ssa.Value) (fn, this bool) {
	if v.Key&ssa.TailWindow == 0 {
		return false, false
	}
	fn = len(args) > 0 && args[0] == v.Args[0]
	this = len(args) > 1 && args[1].Op == ssa.OpConst && args[1].Const.Kind == ir.Undefined
	return fn, this
}

// tailEntry is register code's entry for another function's call in tail
// position (ssa.Func's TailEntry), which windowTailJump jumps to with the
// frame's window written in place of the caller's, in the operands'
// window register, the context the caller's: it makes what its call entry
// makes past the window, of its own frame's size -- its operands' address
// and the VM's stack's top and high water past its frame -- and its bindings past its parameters undefined, as the call entry
// makes them -- the call wrote its window's parameters alone, as a native
// call's does (windowSetup) -- and goes on at the start, as Go's entry
// does. Made here, of the code's own constants, they are no loads of its
// link at every call in tail position.
func (c *compiler) tailEntry() {
	vs := int32(c.enc.ValueSize)
	c.a.Lea(regStack, regLocals, int32(c.callRegs()+c.f.Scratch)*vs)
	if c.f.FrameArgs {
		// Past its argument area, as its call entry lays it; clamped count
		// kept in R10 for StackTop and argsEntry.
		c.areaArgc(amd64.R10)
		c.a.MovRR(scratchA, amd64.R10)
		c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
		c.a.Op(amd64.Add, regStack, scratchA, true)
	}
	// The frame is another function's now (abi.Context's Given): any
	// nonzero word says so.
	c.a.Store(regCtx, abi.OffGiven, regCtx)
	// Its header, of the closure its caller's call found (windowTailJump).
	c.a.Load(scratchA, regCtx, abi.OffCallClosure)
	c.headerAt(regStack, scratchA, scratchA)
	c.derivedEntry(scratchA, scratchB, scratchC)
	c.baseIndex(scratchB)
	c.a.OpImm(amd64.Add, scratchB, int32(c.callFrameSize()), true)
	if c.f.FrameArgs {
		c.a.Op(amd64.Add, scratchB, amd64.R10, true)
	}
	c.a.Load(scratchC, regCtx, abi.OffStackTop)
	c.a.Store(scratchC, 0, scratchB)
	same := c.a.NewLabel()
	c.a.CmpMem(scratchB, regCtx, abi.OffHighSeen, true)
	c.a.Jcc(amd64.CondBE, same)
	kept := c.a.NewLabel()
	c.a.Load(scratchC, regCtx, abi.OffStackHigh)
	c.a.CmpMem(scratchB, scratchC, 0, true)
	c.a.Jcc(amd64.CondBE, kept)
	c.a.Store(scratchC, 0, scratchB)
	c.a.Bind(kept)
	c.a.Load(scratchC, scratchC, 0)
	c.a.Store(regCtx, abi.OffHighSeen, scratchC)
	c.a.Bind(same)
	if c.f.FrameArgs {
		// Its arguments, which the call in tail position wrote in the
		// context (windowTailJump), in its argument area; shift clamped count
		// to byte offset for argsEntry.
		c.a.ShiftImm(amd64.Shl, amd64.R10, 4, true)
		c.argsEntry(regLocals, amd64.R9, amd64.R10, false)
	}
	if c.tailInits() {
		c.movImm(scratchA, c.enc.Undefined)
		c.movImm(scratchB, 0)
		for i := c.f.Params; i < c.f.InitLocals(); i++ {
			c.a.Store(regLocals, int32(i)*vs+c.enc.NumOffset, scratchA)
			c.a.Store(regLocals, int32(i)*vs+c.enc.RefOffset, scratchB)
		}
	}
	if c.f.FrameArgs {
		// As the call entry's, in line: laid past the cold paths.
		c.argsShade(true)
	}
	if c.enteredAtSet {
		// Past Go's entries' reads of the frame's registers (startLabel).
		c.a.Jmp(c.enteredAt)
		return
	}
	if c.entryAt(0).PC >= 0 {
		// A start Go enters at no entry of its own, whose label clears
		// nothing (clearSpillRefs).
		c.clearSpillRefs(false)
	}
	c.a.Jmp(c.labels[c.entryAt(0).ID])
}

// startLabel is where code that keeps the frame goes on at the code's
// start -- a call of itself in tail position, a tail call's entry: past
// Go's entries' reads of the frame's registers from the context where the
// entry block has them (enteredAt), since the context holds another
// level's words (every level runs in its run's context), else the entry
// block's label.
func (c *compiler) startLabel() amd64.Label {
	if c.bodyAtSet {
		return c.bodyAt
	}
	if c.enteredAtSet {
		return c.enteredAt
	}
	return c.labels[c.entryAt(0).ID]
}

// windowTailJump is tailSelf's call of t, register code's callee
// (ssa.CallSite's Window), of n operands staged in the context's -- its
// window's function, receiver and arguments -- in a native callee's frame:
// t's code, which native callers may call, takes the frame's place, its
// window the frame's -- its registers the operands up to its parameters,
// undefined past them -- its context this one, and goes on at its tail
// entry (Code.TailEntry),
// which makes what its call entry makes past the window, returning where
// this frame would have. The room checked is its window's, a constant:
// what its code takes past the window the context's StackEnd leaves below
// the VM's stack's end.
//
// Its function, where fn, is the callee the context's CallCallee keeps,
// and its receiver, where this, undefined: neither staged (tailUnstaged).
//
// A callee whose link has no body to jump to -- no code yet, or code the
// cache let go of -- goes to noBody, the call's way to linkTail (tailLink),
// as a callee no site learned does: it had left at the guard, never
// reaching it, every deep call in tail position of a learned callee with
// no code an exit -- 140,000 a run of Web Tooling's tools.
//
// In a frame Go entered the code with (the context's ReturnTo 0), the
// frame is Go's record too -- its function, receiver and code, which Go
// reads at every call of Go the code makes and at its exits -- so that Go
// gives it to the callee first, as the interpreter's tail call does
// (ssa.GoTailTo), and refuses where the interpreter would make the call,
// the call then leaving for Go at v's exit, as it did before.
func (c *compiler) windowTailJump(v *ssa.Value, t *ssa.CallSite, n int, fn, this bool, guard guardTo, noBody amd64.Label) {
	vs, size := int32(c.enc.ValueSize), int32(unsafe.Sizeof(abi.GoArg{}))
	link := uint64(t.Entry) - uint64(c.enc.LinkEntry)
	c.movImm(scratchA, link)
	c.a.Load(scratchB, scratchA, c.enc.LinkBody)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, noBody)
	c.baseIndex(scratchB)
	c.a.OpImm(amd64.Add, scratchB, int32(t.LocalCount), true)
	c.a.Load(scratchA, regCtx, abi.OffStackEnd)
	c.a.Op(amd64.Cmp, scratchB, scratchA, true)
	guard.jump(amd64.CondA)
	// The frame's depth, the callee's (regDepth): read before the window's
	// writes, which may reach the frame's core, and set in regDepth only past
	// the last exit, regDepth being an allocatable register a value of the
	// state may be in. The Go-entered root path is cold and saves it in
	// SpillTemp around its Go call.
	c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelDepth))
	via := t.Via != 0
	// The window's function, where fn: the callee, which the call's
	// checks keep in the level's header (CallCallee).
	writeFn := !via && fn && t.Params > 0 && t.LocalCount > 0
	rest := c.a.NewLabel()
	if via && c.enc.CallGo != 0 {
		// A call through Function.prototype.call in tail position: in a
		// frame Go entered, Go gives it to f first as to any callee
		// (ssa.GoTailTo), the operands staged one down for it -- f the
		// window's function, x its receiver -- and back for the window's
		// writes below. Left to Go there, a chain of such calls that one
		// exit had sent into a frame Go entered left at each call after.
		coldRoot := c.a.NewLabel()
		c.a.TestImm(scratchA, 1, false)
		c.a.Jcc(amd64.CondNE, coldRoot)
		c.a.MovRR(regDepth, scratchA)
		st, _ := c.goState(ssa.TailToOp(n < 3, v.State.PC), 0, v, nil)
		st.Depth = uint32(max(0, n-3))
		stub := c.stubLabel(v.State, exitKind(v.Aux))
		c.addCold(amd64Cold{kind: amd64ColdTailWindowRoot, l0: coldRoot, l1: stub, l2: rest, i0: int32(n), i1: int32(len(c.goCalls) - 1), op: uint64(int64(c.budget)), flags: 1})
	} else if via {
		// Code that calls no Go: only in a native callee's frame (bit 0
		// clear); a Go-entered root falls back to Go.
		c.a.TestImm(scratchA, 1, false)
		guard.jump(amd64.CondNE)
		c.a.MovRR(regDepth, scratchA)
	} else if c.enc.CallGo != 0 {
		coldRoot := c.a.NewLabel()
		// scratchA holds LevelDepth from above: bit 0 clear for a native callee.
		c.a.TestImm(scratchA, 1, false)
		c.a.Jcc(amd64.CondNE, coldRoot)
		// Past the last exit on the hot native-callee path: set regDepth directly.
		c.a.MovRR(regDepth, scratchA)
		if writeFn {
			c.storeImm(regLocals, c.enc.NumOffset, c.enc.Object, scratchA)
			c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.Store(regLocals, c.enc.RefOffset, scratchA)
		}
		st, _ := c.goState(ssa.TailToOp(this, v.State.PC), 0, v, nil)
		// Staged argument count past callee and receiver, so jitRegTailTo
		// knows the argument area size tailEntry will lay for FrameArgs callees.
		st.Depth = uint32(max(0, n-2))
		stub := c.stubLabel(v.State, exitKind(v.Aux))
		c.addCold(amd64Cold{kind: amd64ColdTailWindowRoot, l0: coldRoot, l1: stub, l2: rest, i0: int32(n), i1: int32(len(c.goCalls) - 1), op: uint64(int64(c.budget)), flags: uint8(b2u(fn)<<1 | b2u(this)<<2 | b2u(writeFn)<<3)})
	} else {
		c.a.MovRR(regDepth, scratchA)
		if writeFn {
			c.storeImm(regLocals, c.enc.NumOffset, c.enc.Object, scratchA)
			c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.Store(regLocals, c.enc.RefOffset, scratchA)
		}
	}
	c.a.Bind(rest)
	// Its window's receiver and parameters, undefined past the operands,
	// as a native call writes them (windowSetup): the rest of its bindings
	// its tail entry makes, as its call entry does, and its temporaries it
	// writes before it reads them.
	shift := 0
	if via {
		shift = 1
	}
	for i := 0; i < t.Params && i < t.LocalCount; i++ {
		at := int32(i) * vs
		src := i + shift
		switch {
		case i == 0 && writeFn:
			// Its function, written above.
		case src < n && !(i == 1 && this && !via):
			g := abi.OffGoArgs + int32(src)*size
			c.a.Load(scratchA, regCtx, g+c.enc.NumOffset)
			c.a.Store(regLocals, at+c.enc.NumOffset, scratchA)
			c.a.Load(scratchA, regCtx, g+c.enc.RefOffset)
			c.a.Store(regLocals, at+c.enc.RefOffset, scratchA)
		default:
			c.storeImm(regLocals, at+c.enc.NumOffset, c.enc.Undefined, scratchA)
			c.storeImm(regLocals, at+c.enc.RefOffset, 0, scratchA)
		}
	}
	if t.ByCode == 0 {
		// Its closure, where a call's checks keep the one they found, for
		// its tail entry to make its header of (tailEntry): the callee's
		// header lies where its own code lays it, past its frame's values.
		c.movImm(scratchA, uint64(t.Closure))
		c.a.Store(regCtx, abi.OffCallClosure, scratchA)
	}
	c.storeImm(regCtx, abi.OffTailReturn, 0, scratchA)
	if t.Tail {
		c.storeImm(c.lvr(), c.lvo(abi.OffTailFrame), b2u(t.TailFrame), scratchA)
		if via {
			c.storeImm(c.lvr(), c.lvo(abi.OffFrameThis), 0, scratchA)
		}
	}
	if t.FrameArgs {
		// A callee that keeps its arguments (ssa.CallSite's FrameArgs):
		// all of them and their count in the context, now its own, as a
		// native call writes them (abi.Context's Args) -- from the
		// operands staged past the function and the receiver, each
		// pointer shaded there while the collector marks. Left to Go, a
		// render's every createElement in tail position deep in the stack
		// had left native code at its call.
		first := 2 + shift
		argc := max(0, n-first)
		c.storeImm(regCtx, abi.OffArgc, uint64(argc), scratchA)
		for i := first; i < n; i++ {
			g := abi.OffGoArgs + int32(i)*size
			at := abi.OffArgs + int32(i-first)*size
			c.a.Load(scratchA, regCtx, g+int32(unsafe.Offsetof(abi.GoArg{}.Num)))
			c.a.Store(regCtx, at+int32(unsafe.Offsetof(abi.GoArg{}.Num)), scratchA)
			c.a.Load(scratchA, regCtx, g+int32(unsafe.Offsetof(abi.GoArg{}.Ref)))
			c.a.Store(regCtx, at+int32(unsafe.Offsetof(abi.GoArg{}.Ref)), scratchA)
		}
	}
	if t.Count != 0 {
		c.movImm(scratchA, uint64(t.Count))
		c.a.IncMem(scratchA, 0)
	}
	c.movImm(scratchA, link)
	c.a.JmpMem(scratchA, c.enc.LinkBody)
}

// goArgsShift moves the first n operands staged in the context's GoArgs one
// down (by -1: each to the one before, the first dropped) or back up (by 1,
// the first left as it was), for a call through Function.prototype.call
// whose operands Go reads as a call of its function's. It uses scratchA.
func (c *compiler) goArgsShift(n, by int) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	move := func(i int) {
		from, to := abi.OffGoArgs+int32(i)*size, abi.OffGoArgs+int32(i+by)*size
		c.a.Load(scratchA, regCtx, from+c.enc.NumOffset)
		c.a.Store(regCtx, to+c.enc.NumOffset, scratchA)
		c.a.Load(scratchA, regCtx, from+c.enc.RefOffset)
		c.a.Store(regCtx, to+c.enc.RefOffset, scratchA)
	}
	if by < 0 {
		for i := 1; i < n; i++ {
			move(i)
		}
		return
	}
	for i := n - 2; i >= 0; i-- {
		move(i)
	}
}

// genericWindowTailJump jumps to a generic register callee's TailEntry in place
// at v, a deep call in tail position, looking up its link via the hint table as
// genericCheck does. Falls back to stub if the callee has no TailEntry or its
// flags forbid an in-place generic tail jump. In a frame Go entered the code
// with (its depth word's low bit set), Go gives the frame to the callee first,
// as windowTailJump has it do (ssa.GoTailTo, the VM's jitRegTailTo), and
// refuses where the interpreter would make the call, the call leaving at
// stub: left to Go there, a chain of calls in tail position that one exit
// had sent into a frame Go entered left native code at every call after.
//
// Of a generic call through Function.prototype.call (genericVia), the
// callee checked to be the realm's call, G.call(x, ...)'s G, the call's
// receiver, is the callee: the operands staged one on -- G the window's
// function, x its receiver, the rest its arguments -- and the context's
// CallCallee G's while the jump is made, the call's again where it leaves.
func (c *compiler) genericWindowTailJump(v *ssa.Value, g *ssa.CallSite, n int, fn, this bool, stub amd64.Label) {
	vs, size := int32(c.enc.ValueSize), int32(unsafe.Sizeof(abi.GoArg{}))
	if g.Via != 0 {
		c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
		c.cmpWord(scratchC, uint64(g.Via))
		c.a.Jcc(amd64.CondNE, stub)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+size+c.enc.NumOffset)
		c.cmpWord(scratchA, c.enc.Object)
		c.a.Jcc(amd64.CondNE, stub)
		c.goArgsShift(n, -1)
		c.a.Load(scratchC, regCtx, abi.OffGoArgs+c.enc.RefOffset)
		c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), scratchC)
		fail, out, via := c.a.NewLabel(), stub, g.Via
		c.addCold(amd64Cold{kind: amd64ColdTailGenericViaFail, l0: fail, l1: out, op: uint64(via)})
		stub = fail
		n, fn, this = n-1, false, false
	}
	c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelDepth))
	if c.enc.CallGo == 0 {
		c.a.TestImm(scratchA, 1, false)
		c.a.Jcc(amd64.CondNE, stub)
	}
	c.a.Store(regCtx, abi.OffSpillTemp, scratchA)
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.objectData(scratchB, scratchC, scratchC, c.enc.FuncData, guardLabel(c, stub))
	c.a.Load(scratchB, scratchB, c.enc.FuncClosure)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, stub)
	c.a.Load(scratchA, scratchB, c.enc.ClosureCode)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, stub)
	c.a.Load(scratchC, scratchA, c.enc.CodeEnv)
	c.cmpWord(scratchC, uint64(g.GenericEnv))
	c.a.Jcc(amd64.CondNE, stub)
	c.a.Load(scratchC, scratchB, c.enc.ClosureRealm)
	c.cmpWord(scratchC, uint64(g.GenericRealm))
	c.a.Jcc(amd64.CondNE, stub)
	c.a.LoadU32(scratchA, scratchA, c.enc.ClosureHint)
	c.a.Load(scratchC, regCtx, abi.OffHints)
	c.a.Load(scratchC, scratchC, abi.OffHintLen)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondAE, stub)
	c.a.ShiftImm(amd64.Shl, scratchA, 5, true)
	c.a.Load(scratchC, regCtx, abi.OffHints)
	c.a.Load(scratchC, scratchC, abi.OffHintSlots)
	c.a.Op(amd64.Add, scratchC, scratchA, true)
	c.a.Load(scratchA, scratchB, c.enc.ClosureFn)
	c.a.CmpMem(scratchA, scratchC, c.enc.HintSlotFn, true)
	c.a.Jcc(amd64.CondNE, stub)
	c.a.Load(scratchC, scratchC, c.enc.HintSlotLink)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, stub)
	c.a.Load(scratchA, scratchC, c.enc.LinkBody)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, stub)
	const forbid = abi.LinkNotGeneric | abi.LinkArrow
	c.a.Load(scratchA, scratchC, c.enc.LinkFlags)
	c.a.TestImm(scratchA, forbid, false)
	c.a.Jcc(amd64.CondNE, stub)
	if !this && n >= 2 {
		noCoerce := c.a.NewLabel()
		c.a.TestImm(scratchA, abi.LinkCoerce, false)
		c.a.Jcc(amd64.CondE, noCoerce)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+size+c.enc.NumOffset)
		c.cmpWord(scratchA, c.enc.Object)
		c.a.Jcc(amd64.CondNE, stub)
		c.a.Bind(noCoerce)
	} else {
		c.a.TestImm(scratchA, abi.LinkCoerce, false)
		c.a.Jcc(amd64.CondNE, stub)
	}
	c.baseIndex(scratchA)
	c.a.AddMem(scratchA, scratchC, c.enc.LinkFrame)
	c.a.CmpMem(scratchA, regCtx, abi.OffStackEnd, true)
	c.a.Jcc(amd64.CondA, stub)
	if fn {
		// The callee, read back from the operands below: the header's
		// CallCallee is the caller's code's, which Go relays for the
		// callee where it gives it the frame.
		c.storeImm(regCtx, abi.OffGoArgs+c.enc.NumOffset, c.enc.Object, scratchA)
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchA)
	}
	commit := c.a.NewLabel()
	if c.enc.CallGo != 0 {
		coldRoot := c.a.NewLabel()
		c.a.TestMem8(regCtx, abi.OffSpillTemp, 1)
		c.a.Jcc(amd64.CondNE, coldRoot)
		st, _ := c.goState(ssa.TailToOp(this || n < 2, v.State.PC), 0, v, nil)
		// The arguments past the callee and the receiver, for the argument
		// area jitRegTailTo makes room for (windowTailJump's).
		st.Depth = uint32(max(0, n-2))
		c.addCold(amd64Cold{kind: amd64ColdTailGenericRoot, l0: coldRoot, l1: stub, l2: commit, i0: int32(n), i1: int32(len(c.goCalls) - 1), op: uint64(int64(c.budget)), flags: uint8(b2u(this))})
	}
	c.a.Bind(commit)
	// Point of no return: commit closure, link, tail flags, args, and window registers.
	c.a.Store(regCtx, abi.OffCallClosure, scratchB)
	c.a.Store(regCtx, abi.OffCallLink, scratchC)
	c.storeImm(regCtx, abi.OffTailReturn, 0, scratchA)
	notail := c.a.NewLabel()
	c.a.Load(scratchA, scratchC, c.enc.LinkFlags)
	c.a.TestImm(scratchA, abi.LinkTail, false)
	c.a.Jcc(amd64.CondE, notail)
	c.storeImm(c.lvr(), c.lvo(abi.OffTailFrame), 1, scratchA)
	c.storeImm(c.lvr(), c.lvo(abi.OffFrameThis), 0, scratchA)
	c.a.Bind(notail)
	noargs := c.a.NewLabel()
	c.a.Load(scratchA, scratchC, c.enc.LinkFlags)
	c.a.TestImm(scratchA, abi.LinkArgs, false)
	c.a.Jcc(amd64.CondE, noargs)
	argc := max(0, n-2)
	c.storeImm(regCtx, abi.OffArgc, uint64(argc), scratchA)
	for i := 2; i < n; i++ {
		ga := abi.OffGoArgs + int32(i)*size
		at := abi.OffArgs + int32(i-2)*size
		c.a.Load(scratchA, regCtx, ga+int32(unsafe.Offsetof(abi.GoArg{}.Num)))
		c.a.Store(regCtx, at+int32(unsafe.Offsetof(abi.GoArg{}.Num)), scratchA)
		c.a.Load(scratchA, regCtx, ga+int32(unsafe.Offsetof(abi.GoArg{}.Ref)))
		c.a.Store(regCtx, at+int32(unsafe.Offsetof(abi.GoArg{}.Ref)), scratchA)
	}
	c.a.Bind(noargs)
	if c.enc.LinkIn != 0 {
		c.a.IncMem(scratchC, c.enc.LinkIn)
	}
	// Write locals[0] (callee) and locals[1] (this) before touching past callRegs.
	if fn {
		c.storeImm(regLocals, c.enc.NumOffset, c.enc.Object, scratchA)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.RefOffset)
		c.a.Store(regLocals, c.enc.RefOffset, scratchA)
	} else {
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.Store(regLocals, c.enc.NumOffset, scratchA)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.RefOffset)
		c.a.Store(regLocals, c.enc.RefOffset, scratchA)
	}
	if this || n < 2 {
		c.storeImm(regLocals, vs+c.enc.NumOffset, c.enc.Undefined, scratchA)
		c.storeImm(regLocals, vs+c.enc.RefOffset, 0, scratchA)
	} else {
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+size+c.enc.NumOffset)
		c.a.Store(regLocals, vs+c.enc.NumOffset, scratchA)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+size+c.enc.RefOffset)
		c.a.Store(regLocals, vs+c.enc.RefOffset, scratchA)
	}
	// Copy parameters 2..LinkParams-1 from GoArgs[2..n-1], Undefined past n.
	const idx, dst, src = amd64.R8, amd64.R9, amd64.R10
	c.a.Load(scratchB, scratchC, c.enc.LinkParams)
	c.movImm(idx, 2)
	c.a.Lea(dst, regLocals, 2*vs)
	if n > 2 {
		c.a.Lea(src, regCtx, abi.OffGoArgs+2*size)
	}
	loop, undef, next, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Op(amd64.Cmp, idx, scratchB, true)
	c.a.Jcc(amd64.CondAE, done)
	if n > 2 {
		c.a.OpImm(amd64.Cmp, idx, int32(n), true)
		c.a.Jcc(amd64.CondAE, undef)
		c.a.Load(scratchA, src, c.enc.NumOffset)
		c.a.Store(dst, c.enc.NumOffset, scratchA)
		c.a.Load(scratchA, src, c.enc.RefOffset)
		c.a.Store(dst, c.enc.RefOffset, scratchA)
		c.a.OpImm(amd64.Add, src, size, true)
		c.a.Jmp(next)
	}
	c.a.Bind(undef)
	c.storeImm(dst, c.enc.NumOffset, c.enc.Undefined, scratchA)
	c.storeImm(dst, c.enc.RefOffset, 0, scratchA)
	c.a.Bind(next)
	c.a.OpImm(amd64.Add, dst, vs, true)
	c.a.OpImm(amd64.Add, idx, 1, true)
	c.a.Jmp(loop)
	c.a.Bind(done)
	c.a.Load(regDepth, regCtx, abi.OffSpillTemp)
	c.a.JmpMem(scratchC, c.enc.LinkBody)
}

// entryPoll is register code's poll at its start (ssa.OpPoll), as a
// back edge's: the back-edge budget counted down, and, spent, Go called
// (ssa.GoPoll), which checks for cancellation, the deadline and the memory
// limit, or an exit to v's state (abi.ExitPoll).
func (c *compiler) entryPoll(v *ssa.Value) {
	poll, polled := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchB, regCtx, abi.OffBackEdges)
	c.a.DecMem(scratchB, 0)
	c.a.Jcc(amd64.CondLE, poll)
	c.addCold(amd64Cold{kind: amd64ColdEntryPoll, l0: poll, l1: polled, v: v})
	c.a.Bind(polled)
}

// awaitReady is an async function's await that goes on in place
// (ssa.OpAwaitReady): an exit to v's state unless the frame is one its
// await's job resumed (abi.Context's AwaitJob) and the VM's job queue is
// empty (JobHead, JobCount), then whether the operand is an object, whose
// number word is every object's.
func (c *compiler) awaitReady(v *ssa.Value, guard guardTo) {
	c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelAwaitJob))
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	guard.jump(amd64.CondE)
	c.a.Load(scratchA, regCtx, abi.OffJobHead)
	c.a.Load(scratchA, scratchA, 0)
	c.a.Load(scratchB, regCtx, abi.OffJobCount)
	c.a.CmpMem(scratchA, scratchB, 0, true)
	guard.jump(amd64.CondNE)
	c.cmpWord(c.gpr(v.Args[0], scratchB), c.enc.Object)
	c.a.Setcc(amd64.CondE, scratchA)
	c.a.MovZX8(scratchA, scratchA)
	c.setG(v, scratchA)
}

// tailJump is tailSelf's call of t, its n arguments, and its receiver if
// this, in the context's operands: its code, which native callers may call,
// is entered at its start (its link's body, past its call entry) with its
// frame in this one's place -- the arguments its parameters, undefined its
// other locals -- and this context its own, as a native call's call entry
// makes them (callEntry), returning where this frame would have.
func (c *compiler) tailJump(t *ssa.CallSite, n int, this bool, guard guardTo) {
	vs, size := int32(c.enc.ValueSize), int32(unsafe.Sizeof(abi.GoArg{}))
	c.movImm(scratchA, uint64(t.Entry))
	c.a.Load(scratchA, scratchA, 0)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	guard.jump(amd64.CondE)
	c.baseIndex(scratchB)
	c.a.OpImm(amd64.Add, scratchB, int32(t.LocalCount+t.MaxStack), true)
	c.a.Load(scratchA, regCtx, abi.OffStackEnd)
	c.a.Op(amd64.Cmp, scratchB, scratchA, true)
	guard.jump(amd64.CondA)
	for i := 0; i < t.LocalCount; i++ {
		at := int32(i) * vs
		if i < t.Params && i < n {
			g := abi.OffGoArgs + int32(i)*size
			c.a.Load(scratchA, regCtx, g+c.enc.NumOffset)
			c.a.Store(regLocals, at+c.enc.NumOffset, scratchA)
			c.a.Load(scratchA, regCtx, g+c.enc.RefOffset)
			c.a.Store(regLocals, at+c.enc.RefOffset, scratchA)
			continue
		}
		c.storeImm(regLocals, at+c.enc.NumOffset, c.enc.Undefined, scratchA)
		c.storeImm(regLocals, at+c.enc.RefOffset, 0, scratchA)
	}
	if this {
		g := abi.OffGoArgs + int32(n)*size
		c.a.Load(scratchA, regCtx, g+c.enc.NumOffset)
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis+c.enc.NumOffset), scratchA)
		c.a.Load(scratchA, regCtx, g+c.enc.RefOffset)
		c.a.Store(c.ownBase(abi.LevelThis), c.ownDisp(abi.LevelThis, abi.OffThis+c.enc.RefOffset), scratchA)
	} else {
		c.storeImm(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis+c.enc.NumOffset), c.enc.Undefined, scratchA)
		c.storeImm(c.ownBase(abi.LevelThis), c.ownDisp(abi.LevelThis, abi.OffThis+c.enc.RefOffset), 0, scratchA)
	}
	if t.ByCode == 0 {
		// Its closure, where a call's checks keep the one they found, for
		// its tail entry to make its header of (tailEntry).
		c.movImm(scratchA, uint64(t.Closure))
		c.a.Store(regCtx, abi.OffCallClosure, scratchA)
	}
	c.storeImm(regCtx, abi.OffTailReturn, 0, scratchA)
	if t.Tail {
		c.storeImm(c.lvr(), c.lvo(abi.OffTailFrame), b2u(t.TailFrame), scratchA)
	}
	if t.Count != 0 {
		c.movImm(scratchA, uint64(t.Count))
		c.a.Load(scratchB, scratchA, 0)
		c.a.OpImm(amd64.Add, scratchB, 1, true)
		c.a.Store(scratchA, 0, scratchB)
	}
	// The VM's stack's top past its frame.
	same := c.a.NewLabel()
	c.baseIndex(scratchB)
	c.a.OpImm(amd64.Add, scratchB, int32(t.LocalCount+t.MaxStack), true)
	c.a.Load(scratchA, regCtx, abi.OffStackTop)
	c.a.Store(scratchA, 0, scratchB)
	c.a.Load(scratchA, regCtx, abi.OffStackHigh)
	c.a.Load(scratchC, scratchA, 0)
	c.a.Op(amd64.Cmp, scratchB, scratchC, true)
	c.a.Jcc(amd64.CondBE, same)
	c.a.Store(scratchA, 0, scratchB)
	c.a.Bind(same)
	c.movImm(scratchA, uint64(t.Entry)-uint64(c.enc.LinkEntry))
	c.a.JmpMem(scratchA, c.enc.LinkBody)
}

// byCode checks that the callee, the function object whose pointer word is
// in scratchC, runs t's register code, in t's environment and realm, jumping
// to next if not (ssa.CallSite's ByCode); and keeps the object, its closure
// and its captured bindings' first cell in the context (abi.Context's
// CallCallee), for the call to give its callee. It uses every scratch
// register.
//
// Of a call of several functions, the closure is loaded once: where more
// says that the site after t is checked so too (byCodeNext), a closure of
// another function goes on at that one's compare, not at next, with what
// templateCode loaded. The label it goes to is
// returned, for the next site's check to be given as again; 0 at the last.
func (c *compiler) byCode(t *ssa.CallSite, again amd64.Label, more bool, next amd64.Label) (other amd64.Label) {
	// A miss has the callee in scratchC again, for the next site to check.
	miss, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), scratchC)
	c.objectData(scratchB, scratchC, scratchC, c.enc.FuncData, guardLabel(c, miss))
	c.a.Load(scratchB, scratchB, c.enc.FuncClosure)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, miss)
	c.templateCode()
	if again != 0 {
		c.a.Bind(again)
	}
	differs := miss
	if more {
		other = c.a.NewLabel()
		differs = other
	}
	c.sameCode(t, guardLabel(c, differs), guardLabel(c, miss))
	c.a.Jcc(amd64.CondNE, miss)
	if t.MakersNewTarget {
		// An arrow a construction made, whose new.target it captured, is
		// Go's to call.
		free := c.a.NewLabel()
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
		c.a.Load(scratchA, scratchA, c.enc.ObjectExt+c.enc.ObjectData+8)
		c.a.Load(scratchA, scratchA, c.enc.FuncExtra)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondE, free)
		c.a.Load(scratchA, scratchA, c.enc.ExtraRare)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondNE, miss)
		c.a.Bind(free)
	}
	c.a.Store(regCtx, abi.OffCallClosure, scratchB)
	c.a.Load(scratchA, scratchB, c.enc.ClosureUpvalues)
	c.a.Store(regCtx, abi.OffCallUpvalues, scratchA)
	c.a.Jmp(done)
	c.a.Bind(miss)
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.a.Jmp(next)
	c.a.Bind(done)
	return other
}

// byCodeNext reports whether the function after k's of a call's, sites, is
// checked by its code as k's is, of the same callee.
func byCodeNext(sites []*ssa.CallSite, k int) bool {
	return k+1 < len(sites) && sites[k+1].ByCode != 0 && (sites[k+1].Via != 0) == (sites[k].Via != 0)
}

// arrowThis has a call of site t, an arrow that reads this, which the
// call's checks found, the callee in scratchC unless t checks the function
// (ByCode), keep the address of the this the arrow captured (abi.Context's
// CallThis), which its frame is given in place of the call's receiver --
// or go to next, the callee in scratchC again, for an arrow that shares a
// derived constructor's binding of this, which Go calls.
func (c *compiler) arrowThis(t *ssa.CallSite, next amd64.Label) {
	miss, done := c.a.NewLabel(), c.a.NewLabel()
	if t.ByCode == 0 {
		c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), scratchC)
	}
	c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.a.Load(scratchB, scratchB, c.enc.ObjectExt+c.enc.ObjectData+8)
	c.a.Load(scratchB, scratchB, c.enc.FuncExtra)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, miss)
	c.a.Load(scratchA, scratchB, c.enc.ExtraLexThisRef)
	c.arrowBound(scratchA, scratchB, miss, done)
	c.a.Bind(miss)
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.a.Jmp(next)
	c.a.Bind(done)
}

// arrowBound gives a call of an arrow the this it captured (abi.Context's
// CallThis): the binding of a derived constructor's this it shares, in
// ref, once bound -- it changes no more -- or, where it shares none, the
// value in what it captured, extra. It goes on to done, or, the binding
// not bound, to miss. It writes ref and extra.
func (c *compiler) arrowBound(ref, extra amd64.Reg, miss, done amd64.Label) {
	shared := c.a.NewLabel()
	c.a.Op(amd64.Test, ref, ref, true)
	c.a.Jcc(amd64.CondNE, shared)
	c.a.OpImm(amd64.Add, extra, c.enc.ExtraLexThis, true)
	c.a.Store(regCtx, abi.OffCallThis, extra)
	c.a.Jmp(done)
	c.a.Bind(shared)
	c.a.LoadU8(extra, ref, c.enc.ThisBindingInit)
	c.a.Op(amd64.Test, extra, extra, false)
	c.a.Jcc(amd64.CondE, miss)
	c.a.OpImm(amd64.Add, ref, c.enc.ThisBindingValue, true)
	c.a.Store(regCtx, abi.OffCallThis, ref)
	c.a.Jmp(done)
}

// genericCheck has call v, of a function none of its sites is, the callee
// in scratchC, make it through the function's link (ssa.CallSite's
// Generic): the callee a closure of the caller's environment and realm,
// whose hint names a slot of the hint table (abi.HintTable) holding its
// function and its link, a function a generic call makes (genericMask) --
// and, if it coerces its receiver, a method call's receiver an object --
// with room in the VM's stack for its frame. Then it is the call's target,
// past its sites; otherwise it goes to miss, where Go makes the call.
func (c *compiler) genericCheck(v *ssa.Value, site *ssa.CallSite, target int, checked, miss amd64.Label) {
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), scratchC)
	c.objectData(scratchB, scratchC, scratchC, c.enc.FuncData, guardLabel(c, miss))
	c.a.Load(scratchB, scratchB, c.enc.FuncClosure)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, miss)
	// Its environment, its template's, and its realm.
	for _, f := range [...]struct {
		off  int32
		code bool
		want uintptr
	}{{c.enc.CodeEnv, true, site.GenericEnv}, {c.enc.ClosureRealm, false, site.GenericRealm}} {
		from := scratchB
		if f.code {
			c.a.Load(scratchA, scratchB, c.enc.ClosureCode)
			from = scratchA
		}
		c.a.Load(scratchA, from, f.off)
		c.cmpWord(scratchA, uint64(f.want))
		c.a.Jcc(amd64.CondNE, miss)
	}
	c.a.Store(regCtx, abi.OffCallClosure, scratchB)
	c.a.Load(scratchA, scratchB, c.enc.ClosureUpvalues)
	c.a.Store(regCtx, abi.OffCallUpvalues, scratchA)
	// Its hint's slot, its template's closures': its function's, holding
	// its link.
	c.a.Load(scratchA, scratchB, c.enc.ClosureCode)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, miss)
	c.a.LoadU32(scratchA, scratchA, c.enc.ClosureHint)
	c.a.Load(scratchC, regCtx, abi.OffHints)
	c.a.Load(scratchC, scratchC, abi.OffHintLen)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondAE, miss)
	c.a.ShiftImm(amd64.Shl, scratchA, 5, true)
	c.a.Load(scratchC, regCtx, abi.OffHints)
	c.a.Load(scratchC, scratchC, abi.OffHintSlots)
	c.a.Op(amd64.Add, scratchC, scratchA, true)
	c.a.Load(scratchA, scratchB, c.enc.ClosureFn)
	c.a.Load(scratchB, scratchC, c.enc.HintSlotFn)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	c.a.Jcc(amd64.CondNE, miss)
	c.a.Load(scratchC, scratchC, c.enc.HintSlotLink)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, miss)
	c.a.Store(regCtx, abi.OffCallLink, scratchC)
	c.a.Load(scratchA, scratchC, c.enc.LinkFlags)
	c.a.MovRR(scratchB, scratchA)
	c.a.OpImm(amd64.And, scratchB, int32(genericMask(site)), true)
	c.a.Jcc(amd64.CondNE, miss)
	// An arrow, given the this it captured (CallThis), as a call of one the
	// VM has seen gives it (arrowThis): one that shares a derived
	// constructor's binding, Go calls. Arrows that read this, or whose
	// bodies end in a call, had been no generic call's, their calls past a
	// site's targets each made by Go: AWFY's DeltaBlue's forEach, of
	// (c) => c.execute(), at each.
	notArrow := c.a.NewLabel()
	c.a.MovRR(scratchB, scratchA)
	c.a.OpImm(amd64.And, scratchB, abi.LinkArrow, true)
	c.a.Jcc(amd64.CondE, notArrow)
	c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.a.Load(scratchB, scratchB, c.enc.ObjectExt+c.enc.ObjectData+8)
	c.a.Load(scratchB, scratchB, c.enc.FuncExtra)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, miss)
	c.a.Load(scratchC, scratchB, c.enc.ExtraLexThisRef)
	c.arrowBound(scratchC, scratchB, miss, notArrow)
	c.a.Bind(notArrow)
	c.a.OpImm(amd64.And, scratchA, abi.LinkCoerce, true)
	if site.Method || site.Forward {
		// A method call's receiver, or a forwarding call's, x of
		// f.apply(x, arguments), or x of G.call(x, ...): an object needs
		// no coercing.
		recv := v.Args[0]
		if site.Forward || site.Via != 0 {
			recv = v.Args[2]
		}
		object := c.a.NewLabel()
		c.a.Jcc(amd64.CondE, object)
		c.cmpWord(c.gpr(recv, scratchA), c.enc.Object)
		c.a.Jcc(amd64.CondNE, miss)
		c.a.Bind(object)
	} else {
		c.a.Jcc(amd64.CondNE, miss)
	}
	// Room in the VM's stack.
	c.a.Load(scratchA, regCtx, abi.OffStackTop)
	c.a.Load(scratchA, scratchA, 0)
	c.a.Load(scratchC, regCtx, abi.OffCallLink)
	c.a.Load(scratchB, scratchC, c.enc.LinkFrame)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, regCtx, abi.OffStackEnd)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	c.a.Jcc(amd64.CondA, miss)
	if site.Window != 0 {
		// And the arguments register code's call writes past the callee's
		// window, which may be more than its registers (windowSetup).
		c.a.Load(scratchA, regCtx, abi.OffStackTop)
		c.a.Load(scratchA, scratchA, 0)
		c.a.OpImm(amd64.Add, scratchA, int32(2+site.Argc), true)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		c.a.Jcc(amd64.CondA, miss)
	}
	c.a.StoreImm(c.kvr(), c.hvo(abi.LevelCallTarget), int32(target))
	c.a.Jmp(checked)
}

// genericViaCallee is the start of a generic call through
// Function.prototype.call's checks (genericVia), the callee in scratchC:
// the realm's call, and its receiver, G, a reference, which it leaves in
// scratchC for genericCheck to find G's link from. Anything else goes to
// miss, where Go makes the call. It uses scratchA.
func (c *compiler) genericViaCallee(v *ssa.Value, site *ssa.CallSite, miss amd64.Label) {
	c.cmpWord(scratchC, uint64(site.Via))
	c.a.Jcc(amd64.CondNE, miss)
	recv := v.Args[0]
	if recv.Shadow == nil && c.origin.At(recv) < 0 {
		// A primitive, never a function.
		c.a.Jmp(miss)
		return
	}
	c.cmpWord(c.gpr(recv, scratchA), c.enc.Object)
	c.a.Jcc(amd64.CondNE, miss)
	c.sourceRef(recv, guardLabel(c, miss))
}

// tableCheck is genericCheck of typed code's call through a function
// table (ssa.CallSite's Table): the function's entry, which the call's
// index found (OpTableCallee, the context's CallTable), its callee the
// function in scratchC -- the table's element at that index -- and its
// closure, captured bindings and link the ones the call gives its callee,
// the link's code entered by the call's generic path. An entry with no
// link, or one a generic call does not make, is Go's call.
func (c *compiler) tableCheck(v *ssa.Value, site *ssa.CallSite, target int, checked, miss amd64.Label) {
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), scratchC)
	c.a.Load(scratchB, regCtx, abi.OffCallTable)
	c.a.CmpMem(scratchC, scratchB, abi.OffTableCallee, true)
	c.a.Jcc(amd64.CondNE, miss)
	c.a.Load(scratchA, scratchB, abi.OffTableLink)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, miss)
	c.a.Store(regCtx, abi.OffCallLink, scratchA)
	c.a.Load(scratchA, scratchA, c.enc.LinkFlags)
	c.a.OpImm(amd64.And, scratchA, abi.LinkNotGeneric|abi.LinkArgs|abi.LinkArrow|abi.LinkCoerce, true)
	c.a.Jcc(amd64.CondNE, miss)
	c.a.Load(scratchA, scratchB, abi.OffTableClosure)
	c.a.Store(regCtx, abi.OffCallClosure, scratchA)
	c.a.Load(scratchA, scratchB, abi.OffTableUpvalues)
	c.a.Store(regCtx, abi.OffCallUpvalues, scratchA)
	// Room in the VM's stack, as genericCheck's.
	c.a.Load(scratchA, regCtx, abi.OffStackTop)
	c.a.Load(scratchA, scratchA, 0)
	c.a.Load(scratchC, regCtx, abi.OffCallLink)
	c.a.Load(scratchB, scratchC, c.enc.LinkFrame)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, regCtx, abi.OffStackEnd)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	c.a.Jcc(amd64.CondA, miss)
	if site.Window != 0 {
		c.a.Load(scratchA, regCtx, abi.OffStackTop)
		c.a.Load(scratchA, scratchA, 0)
		c.a.OpImm(amd64.Add, scratchA, int32(2+site.Argc), true)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		c.a.Jcc(amd64.CondA, miss)
	}
	c.a.StoreImm(c.kvr(), c.hvo(abi.LevelCallTarget), int32(target))
	c.a.Jmp(checked)
}

// objectPart finds, into dst, what an object of class cls keeps off
// bytes past it in its allocation, obj being the object: anything of
// another class goes to fail. It uses t too, which must not be obj, whose
// address the class's byte read into t would overwrite.
func (c *compiler) objectPart(dst, obj, t amd64.Reg, cls uint8, off int32, fail guardTo) {
	if t == obj {
		panic("mir: objectPart's scratch register is its object's")
	}
	c.a.LoadU8(t, obj, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, t, int32(cls), false)
	fail.jump(amd64.CondNE)
	c.a.Lea(dst, obj, off)
}

// loadProtoPlain is loadProto without the test of FlagPoly, for an object
// whose prototype the code then compares with an object, or can know is
// in its shape: one its shape was found to be a shape that says it, or one
// of a class that keeps none in its table, which only an ordinary object
// does. An object that does keep it there has a shape whose prototype is
// nil, so that compared with an object it matches none, and the code
// leaves; what tests for no prototype, or walks a chain it knows nothing
// of -- instanceof, a megamorphic probe, the end of a chain checked for
// none -- reads loadProto's.
func (c *compiler) loadProtoPlain(dst, obj amd64.Reg) {
	none := c.a.NewLabel()
	c.a.Load(dst, obj, c.enc.ObjectShape)
	c.a.Op(amd64.Test, dst, dst, true)
	c.a.Jcc(amd64.CondE, none)
	c.a.Load(dst, dst, c.enc.ShapeProto)
	c.a.Bind(none)
}

// loadProto has dst be the prototype of the object in obj, which may be
// dst: its shape's (abi.Encoding's ShapeProto), nil for an object with no
// shape, which has none; or, for an object that keeps it in its first
// property (FlagPoly), that value's pointer word. Some of its callers emit
// code they may not keep, so it appends no cold path.
func (c *compiler) loadProto(dst, obj amd64.Reg) {
	none := c.a.NewLabel()
	if c.enc.FlagPoly != 0 {
		shaped := c.a.NewLabel()
		c.a.TestMem8(obj, c.enc.ObjectFlags+1, c.enc.FlagPoly)
		c.a.Jcc(amd64.CondE, shaped)
		c.a.Load(dst, obj, c.enc.ObjectProps)
		c.a.Load(dst, dst, c.enc.RefOffset)
		c.a.Jmp(none)
		c.a.Bind(shaped)
	}
	c.a.Load(dst, obj, c.enc.ObjectShape)
	c.a.Op(amd64.Test, dst, dst, true)
	c.a.Jcc(amd64.CondE, none)
	c.a.Load(dst, dst, c.enc.ShapeProto)
	c.a.Bind(none)
}

// objectData has dst be the pointer word of the data (abi.Encoding's
// ObjectData) of the object in obj, failing unless it has its side fields
// with data (FlagData, at ObjectExt) and its data's type word is typ. It
// uses t and scratchA, which dst must be neither of; dst and t may each be
// obj, which only the first instruction reads: what it reads after that it
// reads through dst, the side fields' address.
func (c *compiler) objectData(dst, obj, t amd64.Reg, typ uint64, fail guardTo) {
	c.a.Lea(dst, obj, c.enc.ObjectExt)
	c.a.LoadU8(t, dst, c.enc.ObjectFlags-c.enc.ObjectExt)
	c.a.OpImm(amd64.And, t, int32(c.enc.FlagData), false)
	fail.jump(amd64.CondE)
	c.a.Load(t, dst, c.enc.ObjectData)
	c.cmpWord(t, typ)
	fail.jump(amd64.CondNE)
	c.a.Load(dst, dst, c.enc.ObjectData+8)
}

// codeIs compares the closure of p, a function object's pointer, with t's
// register code, its template's environment and its realm (ssa.CallSite's
// ByCode, Env and Realm), as byCode checks a native call's callee: it
// goes to fail where the object is no function of a closure, or one of
// them differs, and leaves the last compare's flags, equal where the
// closure is one of t's. Loads alone; it uses every scratch register.
func (c *compiler) codeIs(p amd64.Reg, t *ssa.CallSite, fail guardTo) {
	c.objectData(scratchB, p, scratchA, c.enc.FuncData, fail)
	c.a.Load(scratchB, scratchB, c.enc.FuncClosure)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.templateCode()
	c.sameCode(t, fail, fail)
}

// templateCode loads the template of the closure in scratchB into scratchA
// and its register code into scratchC, for sameCode. A template with no
// register code, its functions called by none in the runtime yet, has 0
// there, which is no site's: the call is Go's, which gives it the code.
func (c *compiler) templateCode() {
	c.a.Load(scratchA, scratchB, c.enc.ClosureCode)
	c.a.Load(scratchC, scratchA, c.enc.CodeReg)
}

// sameCode compares what templateCode loaded, the template's environment and
// the closure's realm with t's (ssa.CallSite's ByCode, Env and Realm): it
// goes to other where the register code differs, with what templateCode
// loaded in place still, to fail where the environment does, and leaves the
// last compare's flags. It uses scratchA.
func (c *compiler) sameCode(t *ssa.CallSite, other, fail guardTo) {
	c.cmpWord(scratchC, uint64(t.ByCode))
	other.jump(amd64.CondNE)
	c.a.Load(scratchA, scratchA, c.enc.CodeEnv)
	c.cmpWord(scratchA, uint64(t.Env))
	fail.jump(amd64.CondNE)
	c.a.Load(scratchA, scratchB, c.enc.ClosureRealm)
	c.cmpWord(scratchA, uint64(t.Realm))
}

// callGo is a call of Go, op, its operands in the context's GoArgs: what
// is live saved, then to callGo (abi.Encoding's CallGo), which comes back
// here; the frame's registers read again, what was live restored. The
// caller tests GoStatus.
func (c *compiler) callGo(v *ssa.Value, op uint64, keep int) {
	c.storeImm(regCtx, abi.OffGoOp, op, scratchA)
	c.storeImm(regCtx, abi.OffGoKeep, c.keepSlot(keep), scratchA)
	// No description (jit.ExpandGoCall takes GoOp and GoKeep as they are):
	// the run's context is every level's, and a description another
	// level's call of Go left there would be taken for this call's.
	c.a.StoreImm(regCtx, abi.OffGoState, 0)
	for _, sv := range c.savesOf(v) {
		if sv.float {
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		} else {
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	back := c.a.NewLabel()
	left := c.goLeave()
	c.frameOut()
	c.a.LeaLabel(scratchA, back)
	c.a.Store(regCtx, abi.OffGoResume, scratchA)
	c.movImm(scratchA, c.enc.CallGo)
	c.a.JmpReg(scratchA)
	c.a.Bind(back)
	c.a.Load(regLocals, regCtx, abi.OffLocals)
	c.a.Load(regStack, regCtx, abi.OffStack)
	for _, sv := range c.savesOf(v) {
		if sv.float {
			c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
		} else {
			c.spillLoad(amd64.Reg(sv.reg), sv.slot)
		}
	}
	c.goBack(left)
}

// markingTake tests the collector's flag before call v takes its pool's
// next object (poolTake, arrayLiteral), which stores pointers -- the
// pool's cell cleared, the object kept, an array literal's elements --
// with no write barrier: while the collector marks, the take is made with
// one (arrayElements, then poolTakeMarking), and native code goes on at
// the label returned, which the caller binds after its take.
func (c *compiler) markingTake(v *ssa.Value, site *ssa.CallSite) amd64.Label {
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.a.TestMem8(scratchC, 0, 0xFF)
	marked, join := c.a.NewLabel(), c.a.NewLabel()
	c.a.Jcc(amd64.CondNE, marked)
	c.addCold(amd64Cold{kind: amd64ColdMarkingTake, l0: marked, l1: join, v: v, site: site})
	return join
}

// refillOnEmpty, its pool's count in scratchB, goes on if the pool has an
// object; if not, Go fills it (ssa.GoRefill), called from native code as
// V8's code calls its runtime when its space runs out, and the call is
// made again from its start, every check again: the collector may have
// begun marking meanwhile. Only if Go cannot does the guard fail.
func (c *compiler) refillOnEmpty(pool uintptr, guard guardTo) {
	v, top := c.callV, c.callTop
	if v == nil {
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		guard.jump(amd64.CondE)
		return
	}
	refill := c.a.NewLabel()
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, refill)
	c.addCold(amd64Cold{kind: amd64ColdPoolRefill, flags: 1, l0: refill, l2: top, op: uint64(pool), v: v})
}

// pushGuards checks a call of Array.prototype.push may append as its fast
// path does (ssa.CallSite's Push): the receiver, recv, a dense array,
// extensible, its length writable, with room, of the first of the
// prototypes, which are as they were, with no elements. It uses every
// scratch register.
func (c *compiler) pushGuards(t *ssa.CallSite, recv *ssa.Value, known bool, guard, room guardTo) {
	if recv.Shadow == nil && c.origin.At(recv) < 0 {
		// A primitive, never an array: scratchC, the callee, is not 0.
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		guard.jump(amd64.CondNE)
		return
	}
	if !known {
		c.cmpWord(c.gpr(recv, scratchA), c.enc.Object)
		guard.jump(amd64.CondNE)
	}
	c.sourceRef(recv, guard)
	if !known {
		c.a.LoadU8(scratchB, scratchC, c.enc.ObjectClass)
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArray), false)
		guard.jump(amd64.CondNE)
	}
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectFlags)
	want := c.enc.FlagExtensible | c.enc.FlagLengthWritable
	c.a.OpImm(amd64.And, scratchB, int32(want|c.enc.FlagSparse|c.enc.FlagShared), false)
	c.a.OpImm(amd64.Cmp, scratchB, int32(want), false)
	guard.jump(amd64.CondNE)
	// Room for every argument: past the length, below the capacity.
	if t.Argc > 0 {
		c.a.Load(scratchB, scratchC, c.enc.ObjectElems+8)
		if t.Argc > 1 {
			c.a.OpImm(amd64.Add, scratchB, int32(t.Argc-1), true)
		}
		c.a.Load(scratchA, scratchC, c.enc.ObjectElems+16)
		c.a.Op(amd64.Cmp, scratchB, scratchA, true)
		room.jump(amd64.CondAE)
	}
	c.loadProtoPlain(scratchB, scratchC)
	c.cmpWord(scratchB, uint64(t.Protos[0].Object))
	guard.jump(amd64.CondNE)
	c.noElementsDep()
}

// noElementsDep takes the array's prototypes, the realm's Array.prototype
// and Object.prototype (ssa.Func's ArrayProtos, a CallSite's Protos), to
// hold no element and no index in their tables, the first the second's
// prototype and the second the last of the chain -- none, then, with an
// element or an indexed property a setter could be asked about -- without
// checking them: the code depends on the realm's no-elements protector
// (Code's NoElements), which Go breaks where either is given an element,
// an index or a new prototype, invalidating the code, as V8's code
// depends on its NoElementsProtector in place of checking the prototypes.
// The receiver's prototype is still compared with the first: it is the
// receiver's, not the protector's.
func (c *compiler) noElementsDep() { c.noElements = true }

// popGuards checks a call of Array.prototype.pop may pop as its fast path
// does (ssa.CallSite's Pop): the receiver, recv, a dense array of the
// realm's prototype, its length writable, whose last element is not a
// hole. An empty one goes to popEmpty, where pop answers undefined: its
// length set to 0 is no change, which a writable length takes with
// nothing to run. It uses every scratch register.
func (c *compiler) popGuards(t *ssa.CallSite, recv *ssa.Value, known bool, guard guardTo) {
	if recv.Shadow == nil && c.origin.At(recv) < 0 {
		// A primitive, never an array: scratchC, the callee, is not 0.
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		guard.jump(amd64.CondNE)
		return
	}
	if !known {
		c.cmpWord(c.gpr(recv, scratchA), c.enc.Object)
		guard.jump(amd64.CondNE)
	}
	c.sourceRef(recv, guard)
	if !known {
		c.a.LoadU8(scratchB, scratchC, c.enc.ObjectClass)
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArray), false)
		guard.jump(amd64.CondNE)
	}
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchB, int32(c.enc.FlagLengthWritable|c.enc.FlagSparse|c.enc.FlagShared), false)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.FlagLengthWritable), false)
	guard.jump(amd64.CondNE)
	c.loadProtoPlain(scratchB, scratchC)
	c.cmpWord(scratchB, uint64(t.Protos[0].Object))
	guard.jump(amd64.CondNE)
	// Empty, or its last element no hole.
	if !c.popEmptyUsed {
		c.popEmpty, c.popEmptyUsed = c.a.NewLabel(), true
	}
	c.a.Load(scratchB, scratchC, c.enc.ObjectElems+8)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, c.popEmpty)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Load(scratchA, scratchC, c.enc.ObjectElems)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchB, c.enc.Uninitialized)
	guard.jump(amd64.CondE)
}

// pop pops a call of Array.prototype.pop's receiver's last element,
// checked (popGuards): the length one less, the element's words the
// call's result, kept (OpCallCell), its cell undefined; an empty
// array's, which its checks send to popEmpty, is undefined, kept so too.
// It uses every scratch register.
func (c *compiler) pop(v *ssa.Value) {
	if c.enc.ValueSize != 16 {
		panic("mir: a value that is not 16 bytes")
	}
	c.sourceRef(v.Args[0], guardTo{})
	c.a.Load(scratchB, scratchC, c.enc.ObjectElems+8)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchC, c.enc.ObjectElems+8, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Load(scratchA, scratchC, c.enc.ObjectElems)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	at := c.keepDisp(v.Index)
	c.a.Load(scratchB, scratchA, c.enc.RefOffset)
	c.a.Store(c.kvr(), at+c.enc.RefOffset, scratchB)
	c.a.Load(scratchB, scratchA, c.enc.NumOffset)
	c.a.Store(c.kvr(), at+c.enc.NumOffset, scratchB)
	c.storeImm(scratchA, c.enc.NumOffset, c.enc.Undefined, scratchC)
	// While the collector marks, the element's pointer word cleared with
	// Go's write barrier (refStore), which shades the value popped: the
	// keep cell it goes to may be what the collector has scanned, the array
	// what it has not.
	marked, done := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.a.TestMem8(scratchC, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.storeImm(scratchA, c.enc.RefOffset, 0, scratchC)
	c.a.Bind(done)
	c.addCold(amd64Cold{kind: amd64ColdPopMarked, l0: marked, l1: done, i0: int32(v.Index)})
	if c.popEmptyUsed {
		// An empty array's, which its checks sent to popEmpty.
		end := c.a.NewLabel()
		c.a.Bind(end)
		c.addCold(amd64Cold{kind: amd64ColdPopEmpty, l0: c.popEmpty, l1: end, i0: int32(v.Index)})
		c.popEmptyUsed = false
	}
	c.setG(v, scratchB)
}

// push appends a call of Array.prototype.push's arguments to its receiver,
// checked (pushGuards), in their order: each value's words past the last
// element, the length one more; the last length is the call's result,
// kept (OpCallCell). It uses every scratch register, xScratch0 to
// xScratch2.
func (c *compiler) push(v *ssa.Value) {
	vs := int32(c.enc.ValueSize)
	recv, xs := v.Args[0], v.Args[2:]
	if vs != 16 {
		panic("mir: a value that is not 16 bytes")
	}
	at := c.keepDisp(v.Index)
	dropped := c.resultDropped(v)
	haveRecv := len(v.Calls()) == 1
	if len(xs) == 0 {
		if !dropped {
			if !haveRecv {
				c.sourceRef(recv, guardTo{})
			}
			c.a.Load(scratchB, scratchC, c.enc.ObjectElems+8)
			c.a.Cvtsi2sd(xScratch0, scratchB, true)
			c.a.MovQFromX(scratchA, xScratch0)
			c.a.Store(c.kvr(), at+c.enc.NumOffset, scratchA)
			c.storeImm(c.kvr(), at+c.enc.RefOffset, 0, scratchB)
			c.setG(v, scratchA)
		}
		return
	}
	for k, x := range xs {
		if k == 0 && haveRecv {
			// pushGuards left the receiver's *Object in scratchC.
			c.a.MovQToX(xScratch2, scratchC)
		}
		// The value's words: its number word in xScratch0, and (only when
		// it may hold a pointer) its pointer word in xScratch1.
		var w amd64.Reg
		if remat(x) {
			c.materialize(x, scratchA)
			w = scratchA
		} else {
			w = c.gpr(x, scratchA)
		}
		c.a.MovQToX(xScratch0, w)
		noPtr := x.Shadow == nil && c.origin.At(x) < 0
		if !noPtr {
			number, have := c.a.NewLabel(), c.a.NewLabel()
			c.cmpWord(w, abi.NumberLimit)
			c.a.Jcc(amd64.CondB, number)
			c.pointerWord(x, w)
			c.a.Jmp(have)
			c.a.Bind(number)
			c.movImm(scratchB, 0)
			c.a.Bind(have)
			c.a.MovQToX(xScratch1, scratchB)
		}
		// The array, checked: its length grown, then the element's address.
		if k == 0 && haveRecv {
			c.a.MovQFromX(scratchC, xScratch2)
		} else {
			c.sourceRef(recv, guardTo{})
		}
		c.a.Load(scratchB, scratchC, c.enc.ObjectElems+8)
		c.a.Lea(scratchA, scratchB, 1)
		c.a.Store(scratchC, c.enc.ObjectElems+8, scratchA)
		c.a.Load(scratchC, scratchC, c.enc.ObjectElems)
		c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
		c.a.Op(amd64.Add, scratchC, scratchB, true)
		c.a.MovQFromX(scratchB, xScratch0)
		c.a.Store(scratchC, c.enc.NumOffset, scratchB)
		last := k == len(xs)-1
		if noPtr {
			c.storeImm(scratchC, c.enc.RefOffset, 0, scratchB)
			if last && !dropped {
				c.a.Cvtsi2sd(xScratch0, scratchA, true)
				c.a.MovQFromX(scratchA, xScratch0)
				c.a.Store(c.kvr(), at+c.enc.NumOffset, scratchA)
				c.storeImm(c.kvr(), at+c.enc.RefOffset, 0, scratchB)
			}
			continue
		}
		c.a.MovQFromX(scratchB, xScratch1)
		c.a.Store(scratchC, c.enc.RefOffset, scratchB)
		c.a.MovQToX(xScratch2, scratchC)
		if last && !dropped {
			// The result: the last length, a number.
			c.a.Cvtsi2sd(xScratch0, scratchA, true)
			c.a.MovQFromX(scratchA, xScratch0)
			c.a.Store(c.kvr(), at+c.enc.NumOffset, scratchA)
			c.storeImm(c.kvr(), at+c.enc.RefOffset, 0, scratchB)
		}
		// While the collector marks, the element's pointer word stored
		// again with Go's write barrier (refStore), which shades it: the
		// array outlives where the value came from.
		marked, done := c.a.NewLabel(), c.a.NewLabel()
		c.movImm(scratchB, c.enc.WriteBarrier)
		c.markingLoaded(scratchB)
		c.a.Jcc(amd64.CondNE, marked)
		c.a.Bind(done)
		c.addCold(amd64Cold{kind: amd64ColdPushMarked, l0: marked, l1: done, v: v, flags: uint8(b2u(last && !dropped))})
	}
	if !dropped {
		c.setG(v, scratchA)
	}
}

// forwardArgs writes a forwarding call's arguments (ssa.CallSite's
// Forward), the frame's own -- its context's Argc of them, no more than
// abi.MaxGoArgs, in its Args -- to the callee's frame at locals: each of
// its parameters the argument, or undefined past them; and, where the
// callee reads its arguments past its parameters (FrameArgs), all of them
// and their count to its context, calleeCtx, as V8's CallForwardVarargs
// copies its caller's arguments. Plain stores, as a call writes its
// arguments, the collector marking or not: what they copy, the caller's
// context holds for as long as the callee runs, the records and frames
// below keeping it alive. It uses RBX, R12, R13, scratchA and scratchC.
func (c *compiler) forwardArgs(t *ssa.CallSite, locals, calleeCtx amd64.Reg) {
	const n, w, x = amd64.RBX, amd64.R12, amd64.R13
	if unsafe.Sizeof(abi.GoArg{}) != 16 {
		panic("mir: an argument that is not 16 bytes")
	}
	vs := int32(c.enc.ValueSize)
	num, ref := int32(unsafe.Offsetof(abi.GoArg{}.Num)), int32(unsafe.Offsetof(abi.GoArg{}.Ref))
	c.ownArgs(n)
	if t.FrameArgs {
		c.frameArgsCopy(calleeCtx, n, w, x)
		c.ownArgs(n)
	}
	for i := 0; i < t.Params && i < t.LocalCount; i++ {
		at := int32(i) * vs
		undef, next := c.a.NewLabel(), c.a.NewLabel()
		if i < abi.MaxGoArgs {
			c.a.OpImm(amd64.Cmp, n, int32(i), true)
			c.a.Jcc(amd64.CondBE, undef)
			off := int32(i) * 16
			c.a.Load(w, scratchA, off+num)
			c.a.Store(locals, at+c.enc.NumOffset, w)
			c.a.Load(w, scratchA, off+ref)
			c.a.Store(locals, at+c.enc.RefOffset, w)
			c.a.Jmp(next)
		}
		c.a.Bind(undef)
		c.storeImm(locals, at+c.enc.NumOffset, c.enc.Undefined, w)
		c.storeImm(locals, at+c.enc.RefOffset, 0, w)
		c.a.Bind(next)
	}
}

// loadOwnArgc loads the current level's argument count into dst: from its
// frame header when laid there (LevelArgc), or from the run's InWords
// (RootArgc) for a Go-entered root level without LevelArgc.
func (c *compiler) loadOwnArgc(dst amd64.Reg) {
	if c.header[abi.LevelArgc] >= 0 {
		c.a.Load(dst, c.kvr(), c.hvo(abi.LevelArgc))
		return
	}
	c.a.Load(dst, regCtx, abi.OffIn)
	c.a.Load(dst, dst, abi.OffInRootArgc)
}

// ownArgs loads into n how many arguments the level's call gave it, and
// into scratchA where the first of them is, the rest 16 bytes apart, each
// a value's words: a native call's level's, in its frame's argument area
// past its registers (argsEntry), its count in its header; a level Go
// entered, in its InWords' RootArgs (the VM's jitForwardEntry), separate
// from Context.Args which native calls in the run share as a transit buffer.
func (c *compiler) ownArgs(n amd64.Reg) {
	if c.header[abi.LevelArgc] < 0 {
		c.a.Load(scratchA, regCtx, abi.OffIn)
		c.a.Load(n, scratchA, abi.OffInRootArgc)
		c.a.Lea(scratchA, scratchA, abi.OffInRootArgs)
		return
	}
	entered, have := c.a.NewLabel(), c.a.NewLabel()
	c.calledNatively()
	c.a.Jcc(amd64.CondNE, entered)
	c.a.Load(n, c.kvr(), c.hvo(abi.LevelArgc))
	c.a.Lea(scratchA, regLocals, int32(c.callRegs())*c.enc.ValueSize)
	c.a.Jmp(have)
	c.a.Bind(entered)
	c.a.Load(scratchA, regCtx, abi.OffIn)
	c.a.Load(n, scratchA, abi.OffInRootArgc)
	c.a.Lea(scratchA, scratchA, abi.OffInRootArgs)
	c.a.Bind(have)
}

// frameArgsCopy gives the callee's context, calleeCtx, the frame's
// arguments, n of them from scratchA on (ownArgs), and their count: plain
// stores, as forwardArgs' are. It uses w, x, scratchA and scratchC.
func (c *compiler) frameArgsCopy(calleeCtx, n, w, x amd64.Reg) {
	c.a.Store(calleeCtx, abi.OffArgc, n)
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Lea(scratchC, calleeCtx, abi.OffArgs)
	c.a.MovRR(w, n)
	c.a.ShiftImm(amd64.Shl, w, 4, true)
	c.a.Op(amd64.Add, w, scratchA, true)
	c.a.Bind(loop)
	c.a.Op(amd64.Cmp, scratchA, w, true)
	c.a.Jcc(amd64.CondAE, done)
	c.a.Load(x, scratchA, 0)
	c.a.Store(scratchC, 0, x)
	c.a.Load(x, scratchA, 8)
	c.a.Store(scratchC, 8, x)
	c.a.OpImm(amd64.Add, scratchA, 16, true)
	c.a.OpImm(amd64.Add, scratchC, 16, true)
	c.a.Jmp(loop)
	c.a.Bind(done)
}

// viaGuards checks a call through Function.prototype.call, whose callee was
// found to be it, calls its function: the receiver, recv, is that one. It
// uses every scratch register.
func (c *compiler) viaGuards(t *ssa.CallSite, recv *ssa.Value, guard guardTo) {
	if recv.Shadow == nil && c.origin.At(recv) < 0 {
		// A primitive, never the function.
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		guard.jump(amd64.CondNE)
		return
	}
	c.cmpWord(c.gpr(recv, scratchA), c.enc.Object)
	guard.jump(amd64.CondNE)
	c.sourceRef(recv, guard)
	c.cmpWord(scratchC, uint64(t.Callee))
	guard.jump(amd64.CondNE)
}

// arrayLiteral makes an array literal's array: the pool's next, whose room
// holds the elements, the call's operands (arrayElements). The array is
// fresh, so nothing else sees it meanwhile, and the collector is not
// marking. It is kept in the call's keep cell only once every operand is
// read: an operand's pointer word may be read from that very cell, where
// the literal kept the array it made before -- v = [v] in a loop.
func (c *compiler) arrayLiteral(v *ssa.Value, site *ssa.CallSite, loaded bool) {
	vs := int32(c.enc.ValueSize)
	if vs != 16 {
		panic("mir: a value that is not 16 bytes")
	}
	at := c.keepDisp(v.Index)
	if !loaded {
		c.movImm(scratchA, uint64(site.Pool))
		c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	}
	c.poolPop()
	c.a.MovQToX(xScratch0, scratchC)
	c.arrayElements(v, site, false)
	c.a.MovQFromX(scratchC, xScratch0)
	c.a.Store(c.kvr(), at+c.enc.RefOffset, scratchC)
	c.movImm(scratchA, c.enc.Object)
	c.a.Store(c.kvr(), at+c.enc.NumOffset, scratchA)
	c.setG(v, scratchA)
}

// arrayElements writes an array literal's elements, the call's operands,
// into its array, both words of each, and sets its length: the array in
// xScratch0, taken from its pool; viaGo, while the collector marks, the
// pool's next, which the pool still holds, each with Go's write barrier
// (valueStore), which keeps no scratch register, so the array is read
// again from the pool at each. Either way the array is not yet in the
// call's keep cell, which an operand's pointer word may be read from
// (arrayLiteral). The caller keeps the array and sets the result: its
// register may be an operand's.
func (c *compiler) arrayElements(v *ssa.Value, site *ssa.CallSite, viaGo bool) {
	vs := int32(c.enc.ValueSize)
	args := v.Args
	if !site.Literal {
		args = v.Args[len(v.Args)-site.Argc:]
	}
	for i, x := range args {
		// The element's words: its number word in w, its pointer word in
		// scratchB.
		var w amd64.Reg
		if remat(x) {
			c.materialize(x, scratchA)
			w = scratchA
		} else {
			w = c.gpr(x, scratchA)
		}
		number, have := c.a.NewLabel(), c.a.NewLabel()
		if x.Shadow != nil || c.origin.At(x) >= 0 {
			c.cmpWord(w, abi.NumberLimit)
			c.a.Jcc(amd64.CondB, number)
		}
		c.pointerWord(x, w)
		c.a.Jmp(have)
		c.a.Bind(number)
		c.movImm(scratchB, 0)
		c.a.Bind(have)
		if viaGo {
			// The cell's address in scratchA, the words in xScratch0 and
			// scratchC.
			c.a.MovQToX(xScratch0, w)
			c.a.MovQToX(xScratch1, scratchB)
			c.poolNext(site.Pool)
			c.a.Load(scratchA, scratchC, c.enc.ObjectElems)
			c.a.OpImm(amd64.Add, scratchA, int32(i)*vs, true)
			c.a.MovQFromX(scratchC, xScratch1)
			c.valueStore(0)
			continue
		}
		c.a.MovQFromX(scratchC, xScratch0)
		c.a.Load(scratchC, scratchC, c.enc.ObjectElems)
		c.a.Store(scratchC, int32(i)*vs+c.enc.NumOffset, w)
		c.a.Store(scratchC, int32(i)*vs+c.enc.RefOffset, scratchB)
	}
	if viaGo {
		c.poolNext(site.Pool)
	} else {
		c.a.MovQFromX(scratchC, xScratch0)
	}
	c.storeImm(scratchC, c.enc.ObjectElems+8, uint64(len(args)), scratchB)
}

// poolNext loads into scratchC the next object of the pool at pool, which
// the pool still holds: it has one. It uses scratchB.
func (c *compiler) poolNext(pool uintptr) {
	c.movImm(scratchC, uint64(pool))
	c.a.Load(scratchB, scratchC, abi.OffPoolCount)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchC, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects-8)
}

// poolPop pops the last object from the pool in scratchA (its count, > 0, in
// scratchB) into scratchC and clears its cell.
func (c *compiler) poolPop() {
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.LeaIdx(scratchB, scratchA, scratchB, 8, abi.OffPoolObjects)
	c.a.Load(scratchC, scratchB, 0)
	c.storeImm(scratchB, 0, 0, scratchA)
}

// poolTake has a call's result be its pool's last object, its cell
// cleared, kept (OpCallCell): nothing runs, so nothing is recorded or
// saved. The pool has one, and the collector is not marking.
func (c *compiler) poolTake(v *ssa.Value, site *ssa.CallSite) {
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.poolTakeLoaded(v, site)
}

// poolTakeLoaded is poolTake when scratchA already holds site.Pool and
// scratchB its positive count.
func (c *compiler) poolTakeLoaded(v *ssa.Value, site *ssa.CallSite) {
	c.poolPop()
	at := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), at+c.enc.RefOffset, scratchC)
	c.movImm(scratchA, c.enc.Object)
	c.a.Store(c.kvr(), at+c.enc.NumOffset, scratchA)
	c.setG(v, scratchA)
}

// poolTakeMarking is poolTake while the collector marks: the pool's cell
// cleared with Go's write barrier (refStore), which shades the object it
// overwrites -- the pool may be what the collector has not scanned yet,
// the keep cell the object goes to what it has.
func (c *compiler) poolTakeMarking(v *ssa.Value, site *ssa.CallSite) {
	at := c.keepDisp(v.Index)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects)
	c.a.Store(c.kvr(), at+c.enc.RefOffset, scratchC)
	c.storeImm(c.kvr(), at+c.enc.NumOffset, c.enc.Object, scratchA)
	c.a.Lea(scratchA, scratchB, abi.OffPoolObjects)
	c.movImm(scratchC, 0)
	c.refStore()
	c.movImm(scratchA, c.enc.Object)
	c.setG(v, scratchA)
}

// poolShade has, while the collector marks, the next object of each pool
// a call of sites takes its receiver from (CallSite's Pool) shaded: stored
// where it is with Go's write barrier (refStore), which shades what it
// overwrites, the object itself -- the call's setup then takes it, its
// cell cleared, with none. It is made before anything else of the call,
// nothing in a scratch register.
func (c *compiler) poolShade(sites []*ssa.CallSite) {
	var poolsBuf [8]uintptr
	pools := poolsBuf[:0]
	for _, t := range sites {
		if t.Pool != 0 && !slices.Contains(pools, t.Pool) {
			pools = append(pools, t.Pool)
		}
	}
	if len(pools) == 0 {
		return
	}
	marked, back := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Bind(back)
	if len(pools) == 1 {
		c.addCold(amd64Cold{kind: amd64ColdPoolShade, l0: marked, l1: back, op: uint64(pools[0])})
		return
	}
	poolsCopy := slices.Clone(pools)
	c.cold = append(c.cold, func() {
		c.a.Bind(marked)
		for _, pool := range poolsCopy {
			empty := c.a.NewLabel()
			c.movImm(scratchA, uint64(pool))
			c.a.Load(scratchB, scratchA, abi.OffPoolCount)
			c.a.Op(amd64.Test, scratchB, scratchB, true)
			c.a.Jcc(amd64.CondE, empty)
			c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
			c.a.Op(amd64.Add, scratchA, scratchB, true)
			c.a.Lea(scratchA, scratchA, abi.OffPoolObjects-8)
			c.a.Load(scratchC, scratchA, 0)
			c.refStore()
			c.a.Bind(empty)
		}
		c.a.Jmp(back)
	})
}

// lengthGuards checks a `new Array(n)` can take its array from its pool:
// n, the operand x, a number that is an integer in [0, the pool's Room]
// (abi.ObjectPool), and past abi.PoolSmallRoom more than half of it. One
// past Room, up to abi.PoolRoomLimit, or at most half a room past
// PoolSmallRoom, has Go fill the pool again with arrays of n's room
// (Want), and the call is made again from its start, every check again,
// as an empty pool is (refillOnEmpty); any other n fails the guard: Go
// makes the array, as V8's code calls the Array constructor past the
// length it allocates inline. It uses every scratch register.
func (c *compiler) lengthGuards(t *ssa.CallSite, x *ssa.Value, guard guardTo) {
	var w amd64.Reg
	if remat(x) {
		c.materialize(x, scratchA)
		w = scratchA
	} else {
		w = c.gpr(x, scratchA)
	}
	if x.Shadow != nil || c.origin.At(x) >= 0 {
		// It may hold a reference, whose word is no number's.
		c.cmpWord(w, abi.NumberLimit)
		guard.jump(amd64.CondAE)
	}
	c.a.MovQToX(xScratch0, w)
	c.a.Cvttsd2si(scratchA, xScratch0)
	c.a.Cvtsi2sd(xScratch1, scratchA, true)
	c.a.SSEOp(amd64.UcomiSD, xScratch1, xScratch0)
	guard.jump(amd64.CondNE)
	guard.jump(amd64.CondP)
	c.movImm(scratchB, uint64(t.Pool))
	c.a.Load(scratchC, scratchB, abi.OffPoolRoom)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	fits, past := c.a.NewLabel(), c.a.NewLabel()
	c.a.Jcc(amd64.CondA, past)
	// Within its room: any n of a small room, else one of its class, more
	// than half of it.
	c.a.OpImm(amd64.Cmp, scratchC, abi.PoolSmallRoom, true)
	c.a.Jcc(amd64.CondBE, fits)
	c.a.ShiftImm(amd64.Shr, scratchC, 1, true)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondA, fits)
	v, top := c.callV, c.callTop
	var grow amd64.Label
	if v == nil {
		// No call to make again: Go makes it.
		guard.jump(amd64.CondBE)
	} else {
		grow = c.a.NewLabel()
		c.a.Jmp(grow)
	}
	c.a.Bind(past)
	// Past its room: a negative n, unsigned, is past every room. Past
	// what any pool's arrays have room for, Go makes the construction,
	// called from native code, which goes on after it (allocDone) -- a
	// RangeError Go throws for a negative n -- as V8's code calls its
	// ArrayConstructor builtin for an array too large to allocate inline:
	// it had left native code, `new Array(5000)` once a call of AWFY's
	// Sieve.
	c.a.OpImm(amd64.Cmp, scratchA, abi.PoolRoomLimit, true)
	if done := c.allocDone; done != 0 {
		big, op, v := c.a.NewLabel(), goOpWord(&ssa.CallSite{Go: ssa.GoCall, Argc: t.Argc, New: true}), c.callV
		c.a.Jcc(amd64.CondA, big)
		c.cold = append(c.cold, func() {
			c.a.Bind(big)
			c.goCallOp(v, op, guard, true)
			c.a.Jmp(done)
		})
	} else {
		guard.jump(amd64.CondA)
	}
	if v == nil {
		// No call to make again: Go makes it. n is at most the limit, as
		// the flags still say.
		guard.jump(amd64.CondBE)
	} else {
		c.a.Jmp(grow)
		pool := t.Pool
		c.cold = append(c.cold, func() {
			c.a.Bind(grow)
			// 1 plus n: an n of 0, which a room past abi.PoolSmallRoom
			// is too large for, is asked for too.
			c.a.OpImm(amd64.Add, scratchA, 1, true)
			c.a.Store(scratchB, abi.OffPoolWant, scratchA)
			c.storeImm(regCtx, abi.OffGoArgs+c.enc.RefOffset, uint64(pool), scratchA)
			c.callGo(v, uint64(ssa.GoRefill), 0)
			c.a.Load(scratchB, regCtx, abi.OffGoStatus)
			c.a.Op(amd64.Test, scratchB, scratchB, true)
			c.a.Jcc(amd64.CondNE, c.stubLabel(v.State, exitKind(v.Aux)))
			c.a.Jmp(top)
		})
	}
	c.a.Bind(fits)
}

// allocLength makes the length of `new Array(n)`'s array, call v's
// result, n, the operand x lengthGuards checked: its element count, the
// elements below it holes already. It uses every scratch register.
func (c *compiler) allocLength(v, x *ssa.Value) {
	var w amd64.Reg
	if remat(x) {
		c.materialize(x, scratchA)
		w = scratchA
	} else {
		w = c.gpr(x, scratchA)
	}
	c.a.MovQToX(xScratch0, w)
	c.a.Cvttsd2si(scratchB, xScratch0)
	c.a.Load(scratchC, c.kvr(), c.keepDisp(v.Index)+c.enc.RefOffset)
	c.a.Store(scratchC, c.enc.ObjectElems+8, scratchB)
}

// constructGuards checks a construction can take its receiver from its
// pool (abi.ObjectPool): the pool has one, and the function, whose pointer
// is in scratchC, has the prototype the pool's were made with still, its
// own property where it was. It uses every scratch register.
func (c *compiler) constructGuards(t *ssa.CallSite, guard guardTo) {
	c.movImm(scratchA, uint64(t.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.refillOnEmpty(t.Pool, guard)
	if t.Alloc {
		// A built-in's, whose prototype the realm fixed.
		return
	}
	c.a.LoadU32(scratchB, scratchC, c.enc.ObjectPropsLen)
	c.a.OpImm(amd64.Cmp, scratchB, int32(t.ProtoIndex), true)
	guard.jump(amd64.CondBE)
	c.a.Load(scratchB, scratchC, c.enc.ObjectShape)
	c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
	c.a.LoadU32(scratchB, scratchB, int32(t.ProtoIndex)*c.enc.KeySize+c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchB, int32(t.ProtoKey), false)
	guard.jump(amd64.CondNE)
	c.a.Load(scratchB, scratchC, c.enc.ObjectProps)
	c.a.Load(scratchC, scratchB, int32(t.ProtoIndex)*c.enc.ValueSize+c.enc.RefOffset)
	c.a.Load(scratchB, scratchA, abi.OffPoolProto)
	c.a.Op(amd64.Cmp, scratchC, scratchB, true)
	guard.jump(amd64.CondNE)
}

// directOperand writes call v's operand x, both words, where its callee
// has it: at disp in the callee's frame, if local, and otherwise at disp
// from the context. The frame's address is in scratchC where *inC says
// so, and otherwise in xScratch2 (call's frameInX): a scalar's write keeps
// scratchC -- materialize makes a value in its own register, its operand
// read into scratchB or xScratch1 -- and a pointer word's read does not.
// It uses every scratch register.
func (c *compiler) directOperand(v, x *ssa.Value, local bool, disp int32, inC *bool) {
	const base = scratchC
	at := func() {
		switch {
		case !local:
			c.a.MovRR(scratchC, regCtx)
			*inC = false
		case !*inC:
			c.a.MovQFromX(scratchC, xScratch2)
			*inC = true
		}
	}
	var w amd64.Reg
	if remat(x) && !c.held(x, v) {
		c.materialize(x, scratchA)
		w = scratchA
	} else {
		w = c.gpr(x, scratchA)
	}
	if c.scalar(x) {
		// No pointer word to read: a number's, a boolean's.
		at()
		c.a.Store(base, disp+c.enc.NumOffset, w)
		c.a.StoreImm(base, disp+c.enc.RefOffset, 0)
		return
	}
	// The pointer word first; only clear *inC when pointerWord wrote scratchC.
	if c.pointerWord(x, w) {
		*inC = false
	}
	at()
	c.a.Store(base, disp+c.enc.NumOffset, w)
	c.a.Store(base, disp+c.enc.RefOffset, scratchB)
}

// windowSetup writes what register code's native call of t (ssa.CallSite's
// Window) gives its callee's window, at locals, besides the operands the
// call wrote there: undefined in its parameters past the arguments, and a
// plain call's receiver -- the this an arrow captured (arrowThis, in the
// context's CallThis), the global object or undefined (PlainThis). It
// uses a and b.
func (c *compiler) windowSetup(t *ssa.CallSite, locals, a, b amd64.Reg) {
	vs := int32(c.enc.ValueSize)
	for i := 2 + windowArgc(t); i < t.Params && i < t.LocalCount; i++ {
		c.storeImm(locals, int32(i)*vs+c.enc.NumOffset, c.enc.Undefined, a)
		c.storeImm(locals, int32(i)*vs+c.enc.RefOffset, 0, a)
	}
	switch {
	case t.Pool != 0 || t.Super:
		// A construction's or super()'s receiver is written by callSetupSite / windowSuper.
	case t.ArrowThis:
		c.a.Load(b, regCtx, abi.OffCallThis)
		c.a.Load(a, b, c.enc.NumOffset)
		c.a.Store(locals, vs+c.enc.NumOffset, a)
		c.a.Load(a, b, c.enc.RefOffset)
		c.a.Store(locals, vs+c.enc.RefOffset, a)
	case t.Method:
	case t.Global != 0:
		c.storeImm(locals, vs+c.enc.NumOffset, c.enc.Object, a)
		c.storeImm(locals, vs+c.enc.RefOffset, uint64(t.Global), a)
	default:
		c.storeImm(locals, vs+c.enc.NumOffset, c.enc.Undefined, a)
		c.storeImm(locals, vs+c.enc.RefOffset, 0, a)
	}
}

// windowAccessor writes the window of register code's native call v of a
// getter or a setter, site (ssa.CallSite's Accessor and Window), past the
// VM's stack's top, its address in scratchC where *inC says so and in
// xScratch2: the accessor's function in its register 0, where fn says the
// callee reads it -- the site's, which the read's or the write's guards
// found -- the receiver in 1, a setter's value in 2, as a method call's
// window has them. It uses every scratch register.
func (c *compiler) windowAccessor(v *ssa.Value, site *ssa.CallSite, fn bool, inC *bool) {
	vs := int32(c.enc.ValueSize)
	if fn {
		if !*inC {
			c.a.MovQFromX(scratchC, xScratch2)
			*inC = true
		}
		c.storeImm(scratchC, c.enc.NumOffset, c.enc.Object, scratchA)
		c.storeImm(scratchC, c.enc.RefOffset, uint64(site.Callee), scratchA)
	}
	c.directOperand(v, v.Args[0], true, vs, inC)
	if site.Argc == 1 {
		c.directOperand(v, v.Args[1], true, 2*vs, inC)
	}
}

// windowHighWater raises the VM's stack's high water past the n slots of
// a call's window, at the address in xScratch2, which the call wrote past
// the stack's top: a native call's, where they reach past what the
// callee's call entry raises it to (windowPastCallee) -- more arguments
// than its parameters -- and a call of Go's of more operands than the
// context holds (goCallWindow), whose callee's frame Go makes there to
// its own size. Past it, a sweep that had lowered the high water to the
// top would leave them uncleared, holding what they held, and a closed
// runtime's stack would go back to the pool with them. It uses scratchA
// and scratchB.
func (c *compiler) windowHighWater(n int) {
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.Load(scratchB, regCtx, abi.OffStackBase)
	c.a.Op(amd64.Sub, scratchA, scratchB, true)
	c.a.ShiftImm(amd64.Shr, scratchA, 4, true)
	c.a.OpImm(amd64.Add, scratchA, int32(n), true)
	kept := c.a.NewLabel()
	c.a.Load(scratchB, regCtx, abi.OffStackHigh)
	c.a.CmpMem(scratchA, scratchB, 0, true)
	c.a.Jcc(amd64.CondBE, kept)
	c.a.Store(scratchB, 0, scratchA)
	c.a.Bind(kept)
}

// windowLeft is the cold path to to of a native call that wrote n slots of
// its callee's window past the VM's stack's top and leaves without the
// callee's call entry, which would have raised the high water past them:
// raised here, whatever the call of Go or the exit at to does. A turn's end
// clears up to the high water alone, and what lies past it stays on the
// stack.
func (c *compiler) windowLeft(n int, to amd64.Label) amd64.Label {
	l := c.a.NewLabel()
	c.addCold(amd64Cold{kind: amd64ColdWindowLeft, l0: l, l1: to, i0: int32(n)})
	return l
}

// windowLeftRaise raises the VM's stack's high water n slots past the
// stack's top. It uses scratchA and scratchB.
func (c *compiler) windowLeftRaise(n int32) {
	c.a.Load(scratchA, regCtx, abi.OffStackTop)
	c.a.Load(scratchA, scratchA, 0)
	c.a.OpImm(amd64.Add, scratchA, n, true)
	kept := c.a.NewLabel()
	c.a.Load(scratchB, regCtx, abi.OffStackHigh)
	c.a.CmpMem(scratchA, scratchB, 0, true)
	c.a.Jcc(amd64.CondBE, kept)
	c.a.Store(scratchB, 0, scratchA)
	c.a.Bind(kept)
}

// windowArgc is how many arguments register code's native call of t
// writes to its callee's window: the call's, but for one through
// Function.prototype.call (ssa.CallSite's Via), whose first is the
// callee's receiver.
func windowArgc(t *ssa.CallSite) int {
	if t.Via != 0 {
		return t.Argc - 1
	}
	return t.Argc
}

// windowSuper is windowSetup for register code's super(...) (ssa.CallSite's
// Super and Window), its callee's window at locals: the function whose code
// runs (derivedFunction) in its register 0, the instance the construction
// made (abi.Context's Instance) in 1 -- the receiver of a base parent,
// whose context's This it is; a derived parent's instance, its this
// unbound -- and new.target handed on and that function in its context,
// ctx, as Go's super() gives them. It uses a and b.
func (c *compiler) windowSuper(t *ssa.CallSite, locals, ctx, a, b amd64.Reg) {
	vs := int32(c.enc.ValueSize)
	fn := derivedFunction(t)
	c.a.MovRR(ctx, regCtx)
	c.movImm(b, c.enc.Object)
	c.a.Store(locals, c.enc.NumOffset, b)
	c.a.Store(locals, vs+c.enc.NumOffset, b)
	c.a.Load(a, c.ownBase(abi.LevelInstance), c.ownDisp(abi.LevelInstance, abi.OffInstance+c.enc.RefOffset))
	c.a.Store(locals, vs+c.enc.RefOffset, a)
	if t.Derived {
		c.a.Store(ctx, abi.OffInstance+c.enc.RefOffset, a)
		c.a.Store(ctx, abi.OffInstance+c.enc.NumOffset, b)
		c.storeImm(ctx, abi.OffThis+c.enc.RefOffset, 0, b)
		c.storeImm(ctx, abi.OffThis+c.enc.NumOffset, c.enc.Uninitialized, b)
	} else {
		c.a.Store(ctx, abi.OffThis+c.enc.RefOffset, a)
		c.a.Store(ctx, abi.OffThis+c.enc.NumOffset, b)
	}
	c.movImm(b, uint64(fn))
	c.a.Store(locals, c.enc.RefOffset, b)
	c.a.Store(ctx, abi.OffFunction, b)
	c.a.Load(a, c.ownBase(abi.LevelNewTarget), c.ownDisp(abi.LevelNewTarget, abi.OffNewTarget))
	c.a.Store(ctx, abi.OffNewTarget, a)
}

// windowForward is windowSetup for register code's f.apply(x, arguments)
// (ssa.CallSite's Forward and Window), its callee's window at locals, its
// function and receiver written: its parameters the frame's arguments,
// which its context holds (abi.Context's Args), undefined past them; and,
// for a callee that keeps its arguments (FrameArgs), all of them and
// their count in its context, ctx, as Go's forwarding call gives them,
// plain stores of what the caller's context holds while the callee
// runs. An arrow's receiver is the this it captured. It uses RBX, R12,
// R13, scratchA and scratchC.
func (c *compiler) windowForward(t *ssa.CallSite, locals, ctx amd64.Reg) {
	vs := int32(c.enc.ValueSize)
	c.a.MovRR(ctx, regCtx)
	c.a.Lea(locals, locals, 2*vs)
	param := *t
	param.Params, param.LocalCount = t.Params-2, t.LocalCount-2
	c.forwardArgs(&param, locals, ctx)
	c.a.Lea(locals, locals, -2*vs)
	if t.ArrowThis {
		const a, b = amd64.R12, amd64.R13
		c.a.Load(b, regCtx, abi.OffCallThis)
		c.a.Load(a, b, c.enc.NumOffset)
		c.a.Store(locals, vs+c.enc.NumOffset, a)
		c.a.Load(a, b, c.enc.RefOffset)
		c.a.Store(locals, vs+c.enc.RefOffset, a)
	}
}

// windowArgs gives a register callee that keeps its arguments
// (ssa.CallSite's FrameArgs) all of them and their count in its context,
// ctx, read from its window at locals, where the call wrote them -- a call
// through Function.prototype.call's past its receiver (windowArgc) -- as
// Go's call gives them: plain stores, the
// collector marking or not, of what the VM's stack holds as long as the
// callee runs. It uses a.
func (c *compiler) windowArgs(t *ssa.CallSite, locals, ctx, a amd64.Reg) {
	c.nextCtx(ctx)
	c.windowArgsTo(windowArgc(t), locals, ctx, a)
}

// windowArgsTo is windowArgs of argc arguments, the callee's context in
// ctx already.
func (c *compiler) windowArgsTo(argc int, locals, ctx, a amd64.Reg) {
	vs := int32(c.enc.ValueSize)
	num, ref := int32(unsafe.Offsetof(abi.GoArg{}.Num)), int32(unsafe.Offsetof(abi.GoArg{}.Ref))
	c.storeImm(ctx, abi.OffArgc, uint64(argc), a)
	for i := range argc {
		at := abi.OffArgs + int32(i)*int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.Load(a, locals, int32(2+i)*vs+c.enc.NumOffset)
		c.a.Store(ctx, at+num, a)
		c.a.Load(a, locals, int32(2+i)*vs+c.enc.RefOffset)
		c.a.Store(ctx, at+ref, a)
	}
}

// genWindowSetup is windowSetup for a generic call of register code
// (ssa.CallSite's Generic and Window), its callee's window at locals, its
// link in callLink: what its link says of the function, read at run time --
// undefined in its parameters past the arguments, its link's LinkParams
// counting the window's function and receiver; the this an arrow captured
// (CallThis, which genericCheck found), or, for a plain call, undefined in
// its receiver's register (genericCheck leaves a function that coerces it
// to Go); and whether its calls in tail position may give its frame up
// (abi.LinkTail, Context's TailFrame). A window past the callee's
// parameters, which its call entry's frame may not reach, raises the high
// water past it, out of line (windowHighWater's). It leaves the callee's
// context in ctx; it uses a and b.
func (c *compiler) genWindowSetup(site *ssa.CallSite, locals, ctx, a, b amd64.Reg) {
	vs := int32(c.enc.ValueSize)
	loop, filled, past := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	n := 2 + windowArgc(site)
	c.movImm(scratchA, uint64(n))
	if n > 2 {
		c.a.Load(b, callLink, c.enc.LinkParams)
		c.a.Op(amd64.Cmp, scratchA, b, true)
		c.a.Jcc(amd64.CondA, past)
		c.addCold(amd64Cold{kind: amd64ColdWindowHighWater, l0: past, l1: filled, i0: int32(n), op: uint64(locals), r: b})
	}
	c.a.Bind(loop)
	c.a.Load(b, callLink, c.enc.LinkParams)
	c.a.Op(amd64.Cmp, scratchA, b, true)
	c.a.Jcc(amd64.CondAE, filled)
	c.a.MovRR(a, scratchA)
	c.a.ShiftImm(amd64.Shl, a, 4, true)
	c.a.Op(amd64.Add, a, locals, true)
	c.storeImm(a, c.enc.NumOffset, c.enc.Undefined, b)
	c.storeImm(a, c.enc.RefOffset, 0, b)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.Jmp(loop)
	c.a.Bind(filled)
	notail := c.a.NewLabel()
	c.nextCtx(ctx)
	c.a.Load(a, callLink, c.enc.LinkFlags)
	c.a.OpImm(amd64.And, a, abi.LinkTail, true)
	c.a.Jcc(amd64.CondE, notail)
	c.storeImm(ctx, abi.OffTailFrame, 1, a)
	c.storeImm(ctx, abi.OffFrameThis, 0, a)
	c.a.Bind(notail)
	arrow, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(a, callLink, c.enc.LinkFlags)
	c.a.OpImm(amd64.And, a, abi.LinkArrow, true)
	c.a.Jcc(amd64.CondNE, arrow)
	if !site.Method {
		c.storeImm(locals, vs+c.enc.NumOffset, c.enc.Undefined, a)
		c.storeImm(locals, vs+c.enc.RefOffset, 0, a)
	}
	c.a.Jmp(done)
	c.a.Bind(arrow)
	c.a.Load(b, regCtx, abi.OffCallThis)
	c.a.Load(a, b, c.enc.NumOffset)
	c.a.Store(locals, vs+c.enc.NumOffset, a)
	c.a.Load(a, b, c.enc.RefOffset)
	c.a.Store(locals, vs+c.enc.RefOffset, a)
	c.a.Bind(done)
}

// genWindowForward is windowForward for a generic call (ssa.CallSite's
// Generic) of register code's f.apply(x, arguments), its callee's window at
// locals, its function and receiver written, its link in callLink: what its
// link says of the function, read at run time, as genWindowSetup reads it
// -- its parameters, past the window's function and receiver (LinkParams),
// the frame's arguments, as many as its context's Argc says, read from its
// Args, undefined past them; whether its calls in tail position may give
// its frame up; an arrow's receiver the this it captured -- as V8's
// CallForwardVarargs of a function its feedback has not seen copies its
// caller's arguments to its frame and calls it through the generic Call.
// Plain stores, as forwardArgs' are. It leaves the callee's context in
// ctx; it uses a, b and scratchA.
func (c *compiler) genWindowForward(locals, ctx, a, b amd64.Reg) {
	vs := int32(c.enc.ValueSize)
	num, ref := int32(unsafe.Offsetof(abi.GoArg{}.Num)), int32(unsafe.Offsetof(abi.GoArg{}.Ref))
	loop, undef, next, filled := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	// The frame's arguments where they are (ownArgs): ctx counts those
	// left, scratchA walks them, b the callee's parameters left, a its
	// window's, scratchC the words (callClosure, loaded after).
	c.ownArgs(ctx)
	c.a.Load(b, callLink, c.enc.LinkParams)
	c.a.OpImm(amd64.Sub, b, 2, true)
	c.a.Lea(a, locals, 2*vs)
	c.a.Bind(loop)
	c.a.Op(amd64.Test, b, b, true)
	c.a.Jcc(amd64.CondLE, filled)
	c.a.Op(amd64.Test, ctx, ctx, true)
	c.a.Jcc(amd64.CondE, undef)
	c.a.Load(scratchC, scratchA, num)
	c.a.Store(a, c.enc.NumOffset, scratchC)
	c.a.Load(scratchC, scratchA, ref)
	c.a.Store(a, c.enc.RefOffset, scratchC)
	c.a.OpImm(amd64.Add, scratchA, 16, true)
	c.a.OpImm(amd64.Sub, ctx, 1, true)
	c.a.Jmp(next)
	c.a.Bind(undef)
	c.storeImm(a, c.enc.NumOffset, c.enc.Undefined, scratchC)
	c.storeImm(a, c.enc.RefOffset, 0, scratchC)
	c.a.Bind(next)
	c.a.OpImm(amd64.Add, a, vs, true)
	c.a.OpImm(amd64.Sub, b, 1, true)
	c.a.Jmp(loop)
	c.a.Bind(filled)
	notail := c.a.NewLabel()
	c.nextCtx(ctx)
	c.a.Load(a, callLink, c.enc.LinkFlags)
	c.a.OpImm(amd64.And, a, abi.LinkTail, true)
	c.a.Jcc(amd64.CondE, notail)
	c.storeImm(ctx, abi.OffTailFrame, 1, a)
	c.storeImm(ctx, abi.OffFrameThis, 0, a)
	c.a.Bind(notail)
	done := c.a.NewLabel()
	c.a.Load(a, callLink, c.enc.LinkFlags)
	c.a.OpImm(amd64.And, a, abi.LinkArrow, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.Load(b, regCtx, abi.OffCallThis)
	c.a.Load(a, b, c.enc.NumOffset)
	c.a.Store(locals, vs+c.enc.NumOffset, a)
	c.a.Load(a, b, c.enc.RefOffset)
	c.a.Store(locals, vs+c.enc.RefOffset, a)
	c.a.Bind(done)
}

// sameBits goes to guard unless v's operand is the value at the address its
// Const says, bit for bit (ssa.OpSameBits): its number word, and its pointer
// word too where that may be anything but none, a number's.
func (c *compiler) sameBits(v *ssa.Value, guard guardTo) {
	x := v.Args[0]
	var w amd64.Reg
	if remat(x) {
		c.materialize(x, scratchA)
		w = scratchA
	} else {
		w = c.gpr(x, scratchA)
	}
	c.movImm(scratchC, v.Const.Bits)
	c.a.CmpMem(w, scratchC, c.enc.NumOffset, true)
	guard.jump(amd64.CondNE)
	if v.Index == 1 {
		return
	}
	c.pointerWord(x, w)
	c.movImm(scratchC, v.Const.Bits)
	c.a.CmpMem(scratchB, scratchC, c.enc.RefOffset, true)
	guard.jump(amd64.CondNE)
}

// pointerWord leaves in scratchB the pointer word of a value whose number
// word is in w, read where it came from -- its shadow, or the slot its
// origin is -- or 0 for a primitive's. It uses scratchC.
// pointerWord loads x's pointer word into scratchB and reports whether it
// wrote scratchC.
func (c *compiler) pointerWord(x *ssa.Value, w amd64.Reg) bool {
	if k, ok := keepCellIndex(x.Shadow); ok {
		c.a.Load(scratchB, c.kvr(), c.keepDisp(k)+c.enc.RefOffset)
		return false
	}
	switch o, static := c.origin.Of(x); {
	case x.Shadow != nil && cellSource(x.Shadow):
		base, off := c.cellWord(x.Shadow, c.enc.RefOffset, scratchC)
		c.a.Load(scratchB, base, off)
		return base == scratchC
	case x.Shadow != nil:
		done := c.a.NewLabel()
		c.movImm(scratchB, 0)
		r := c.gpr(x.Shadow, scratchC)
		c.a.Op(amd64.Test, r, r, true)
		c.a.Jcc(amd64.CondE, done)
		c.a.Load(scratchB, r, c.enc.RefOffset)
		c.a.Bind(done)
		return r == scratchC
	case static && o >= 0 && x.Op == ssa.OpLoadSlot:
		// What the slot held at entry, which it holds still: its pointer
		// word is the value's, 0 for a primitive's -- where its test
		// (isReference) had read it twice.
		base, disp := c.slotAddr(o, true, scratchC)
		c.a.Load(scratchB, base, disp)
		return base == scratchC
	case static && o >= 0:
		done := c.a.NewLabel()
		c.movImm(scratchB, 0)
		c.isReference(x, w, o, done)
		base, disp := c.slotAddr(o, true, scratchC)
		c.a.Load(scratchB, base, disp)
		c.a.Bind(done)
		return true
	default:
		c.movImm(scratchB, 0)
		return false
	}
}

// refWord is pointerWord of x, a value a guard found a reference
// (cursorOf): read where it came from, with no test of its number word,
// which it does not read. It uses scratchC.
func (c *compiler) refWord(x *ssa.Value) {
	if _, keep := keepCellIndex(x.Shadow); !keep && x.Shadow == nil {
		if o, static := c.origin.Of(x); static && o >= 0 {
			base, disp := c.slotAddr(o, true, scratchC)
			c.a.Load(scratchB, base, disp)
			return
		}
	}
	// Anything else pointerWord reads without its number word.
	c.pointerWord(x, scratchA)
}

// exitTo writes a frame state into the frame and returns with an exit
// record. A slot holding what was loaded from it at this entry is left as
// it is. Every other slot is a record (abi.Record): its value's word,
// boxes and constants recomputed from their operands, its pointer word
// none -- or the reference its origin slot held, which the record copies,
// or the source's, where that is known only at run time (a shadow). The
// stub writes no slot itself: the records are applied, by Go or natively,
// once every value is read, so the frame is as it was at entry while they
// are read, and the origin slots still hold their references.
func (c *compiler) exitTo(s *ssa.FrameState, kind uint64) {
	c.exitThen(s, kind, nil)
}

// exitThen is exitTo, going on at then, if it is not nil, instead of
// returning to Go: the records are applied first (recordsTail), which a
// caller of it makes sure they are, the collector not marking.
func (c *compiler) exitThen(s *ssa.FrameState, kind uint64, then *amd64.Label) {
	if then == nil && c.opts.TableExits {
		// To Go, which writes the frame from the exit's description.
		if d := c.exitDescriptor(s, kind, uint8(regLocals), uint8(regStack)); d != nil {
			c.exits = append(c.exits, d)
			c.a.MovAddr(scratchA, uint64(uintptr(unsafe.Pointer(d))))
			if !c.tableUsed {
				c.table, c.tableUsed = c.a.NewLabel(), true
			}
			c.a.Jmp(c.table)
			return
		}
	}
	c.noUnmadeAt(s)
	if then == nil {
		// The level's frame registers, where Go reads the exit's level
		// from (the context is every level's).
		c.frameOut()
		c.keepHeader()
	}
	was := c.exitView
	c.exitView = true
	c.recordRoom(s)
	c.recorded = false
	c.movImm(scratchC, 0)
	c.a.Store(regCtx, abi.OffRecords, scratchC)
	var deferred []exitSlot
	var written []bool
	if then != nil {
		written = c.exitWrites(s, c.captured)
	}
	for i, v := range s.All() {
		if (v.Op == ssa.OpLoadSlot && v.Aux == i && then != nil || c.ownSlot(v, i)) || c.captured(i) || then != nil && c.noSlot(i) {
			// Unchanged: a captured binding's own value (capturedUnchanged);
			// or between a caller's slots and an inlined callee's.
			continue
		}
		defer_ := then != nil && c.exitDeferred(v, i, written)
		if defer_ {
			// A primitive written once the records are applied
			// (exitScalars); a reference here is a record, as below.
			deferred = append(deferred, exitSlot{i, v})
			if v.Shadow == nil {
				if o, ok := c.origin.Of(v); !ok || o < 0 || o == i {
					continue
				}
			}
		}
		if bigKept(v) != nil {
			// A BigInt's box, made of the BigInt in its cell (bigRebox) --
			// a loop header's state names it before it is made there, and
			// one only states name is made nowhere else -- which the
			// record copies.
			w := c.bigRebox(v)
			at := c.keepDisp(v.Args[1].Index)
			c.appendRecord(c.recSlot(i, then != nil)|abi.RecordMaybe, func() amd64.Reg {
				c.a.Lea(scratchB, c.kvr(), at)
				return scratchB
			}, 0, false, &w)
			continue
		}
		var w amd64.Reg
		if remat(v) {
			c.materialize(v, scratchA)
			w = scratchA
		} else {
			w = c.gpr(v, scratchA)
		}
		next := c.a.NewLabel()
		if k, ok := keepCellIndex(v.Shadow); ok {
			at := c.keepDisp(k)
			c.appendRecord(c.recSlot(i, then != nil)|abi.RecordMaybe, func() amd64.Reg {
				c.a.Lea(scratchB, c.kvr(), at)
				return scratchB
			}, 0, false, &w)
			c.a.Jmp(next)
		} else if v.Shadow != nil {
			// Where it came from is known only at run time: Go looks,
			// unless it is nowhere or this slot.
			scalar := c.a.NewLabel()
			from := c.gpr(v.Shadow, scratchB)
			c.a.Op(amd64.Test, from, from, true)
			c.a.Jcc(amd64.CondE, scalar)
			c.slotSource(i, scratchC)
			c.a.Op(amd64.Cmp, from, scratchC, true)
			c.a.Jcc(amd64.CondE, next)
			c.appendRecord(c.recSlot(i, then != nil)|abi.RecordMaybe, c.gprAfter(v.Shadow), 0, false, &w)
			c.a.Jmp(next)
			c.a.Bind(scalar)
		} else if o, ok := c.origin.Of(v); ok && o >= 0 {
			scalar := c.a.NewLabel()
			c.isReference(v, w, o, scalar)
			if _, homed := c.regHome(i); o != i || homed && then == nil {
				// Copied from where the code keeps it: another slot's, or,
				// for an exit to Go, the register's own home, which the
				// window does not hold.
				c.appendRecord(c.recSlot(i, then != nil), nil, uint64(c.liveSlot(o)), true, nil)
			}
			c.a.Jmp(next)
			c.a.Bind(scalar)
		}
		if defer_ {
			c.a.Bind(next)
			continue
		}
		// A record, the number word and no pointer word, as every slot the
		// exit writes is: the records are applied once all are read
		// (recordsTail, Go's jitRegApplyRecords), so no slot is read
		// after one has been written over -- V8's deoptimizer's
		// translation into output frames before it writes them.
		c.appendRecord(c.recSlot(i, then != nil)|abi.RecordScalar, nil, 0, true, &w)
		c.a.Bind(next)
	}
	inl := uint64(0)
	if s.Inline != nil {
		// Inlined callees' frames, written past their callers' operands:
		// their run in the frame's Inlines (exitInlines), the innermost
		// of the exit's kind, and where the first of the callers' frames'
		// slots is in the VM's stack, which each frame's Base counts from,
		// for Go to make them from (abi.Context's ExitInlines); this
		// level's exit is at the call, as each but the innermost's is.
		c.exitLayout()
		at, n := c.exitInlines(s.Inline, kind, true)
		inl = uint64(at)<<16 | uint64(n)
		// Where the interpreter's frame has its operands, past every
		// register (recordsToGo), for an exit to Go.
		base, past := regStack, int32(0)
		if then == nil && (c.f.ParamsOnly || c.f.FrameArgs) && !c.f.GenEntry {
			base, past = regLocals, int32(c.f.FrameLocals+c.f.Scratch)
		}
		c.a.MovRR(scratchC, base)
		c.a.Load(scratchA, regCtx, abi.OffStackBase)
		c.a.Op(amd64.Sub, scratchC, scratchA, true)
		c.a.ShiftImm(amd64.Shr, scratchC, 4, true)
		c.a.OpImm(amd64.Sub, scratchC, int32(c.f.Locals)-past, true)
		c.a.Store(regCtx, abi.OffInlineFirst, scratchC)
		kind = abi.ExitHost
	}
	if then != nil && c.recorded {
		// An exit that goes on natively leaves for Go only where its
		// records are applied: the frame's registers for that alone.
		c.frameOut()
	}
	if then == nil || c.recorded || inl != 0 {
		// The inlined frames' word, which Go reads only where the exit
		// leaves for it: one that goes on natively with no records
		// leaves it as Go last cleared it.
		c.storeImm(regCtx, abi.OffExitInlines, inl, scratchA)
	}
	if len(deferred) == 0 {
		c.record(kind, uint64(s.PC), uint64(s.Depth), uint64(int64(s.Site)), then)
		c.exitView = was
		return
	}
	applied := c.a.NewLabel()
	if c.recorded {
		// With no records the scalars follow at once: no jump to them.
		c.record(kind, uint64(s.PC), uint64(s.Depth), uint64(int64(s.Site)), &applied)
	}
	c.a.Bind(applied)
	c.exitScalars(deferred, *then)
	c.exitView = was
}

// exitScalars writes, for an exit that goes on natively, the slots whose
// values it found primitives (exitDeferred), once its records are
// applied: each value said a primitive again, as before the records --
// what says so reads only the value, its slot and slots the exit leaves
// as they are -- read where it is and stored, as the interpreter's frame
// has it. The translation comes first all the same: what the records
// write was read before any slot was written (recordsTail), and these
// values are read from registers, spill slots, constants and slots no
// write of the exit's changes. A slot that held a reference has its
// pointer word cleared after its number word is stored -- through the
// write barrier while the collector marks -- so that it reads as the
// number throughout. A slot so written takes four instructions where its
// record and the record's two passes took some thirty.
func (c *compiler) exitScalars(scalars []exitSlot, then amd64.Label) {
	var clearsBuf [8]amd64ExitScalarClear
	clears := clearsBuf[:0]
	for _, sv := range scalars {
		i, v := sv.slot, sv.v
		if isKeepCell(v.Shadow) {
			// Read from a keep cell, which is never nil: exitThen made its
			// record (abi.RecordMaybe).
			continue
		}
		var w amd64.Reg
		if remat(v) {
			c.materialize(v, scratchA)
			w = scratchA
		} else {
			w = c.gpr(v, scratchA)
		}
		clear, done, store := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
		if v.Shadow != nil {
			// A primitive where its source is none; else its slot's own
			// reference, or a record's.
			from := c.gpr(v.Shadow, scratchB)
			c.a.Op(amd64.Test, from, from, true)
			c.a.Jcc(amd64.CondNE, done)
		} else if o, ok := c.origin.Of(v); ok && o >= 0 && o != i {
			// A primitive unless its origin's reference.
			c.isReference(v, w, o, store)
			c.a.Jmp(done)
		}
		own := false
		if v.Shadow == nil {
			o, ok := c.origin.Of(v)
			own = ok && o == i
		}
		c.a.Bind(store)
		base, disp := c.slotAddr(i, true, scratchC)
		c.a.Load(scratchC, base, disp)
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		c.a.Jcc(amd64.CondNE, clear)
		base, disp = c.slotAddr(i, false, scratchC)
		c.a.Store(base, disp, w)
		c.a.Bind(done)
		clears = append(clears, amd64ExitScalarClear{
			clear: clear,
			done:  done,
			slot:  i,
			word:  w,
			own:   own,
		})
	}
	// On past the exit; then the clearing of pointer words, seldom run,
	// past that jump: an exit may be emitted among the cold paths, past
	// which nothing more is emitted.
	c.a.Jmp(then)
	for _, cl := range clears {
		c.a.Bind(cl.clear)
		if cl.own {
			// Its slot's reference, which it is where the number
			// word is its own too: the slot as it is.
			base, disp := c.slotAddr(cl.slot, false, scratchC)
			c.a.Load(scratchC, base, disp)
			c.a.Op(amd64.Cmp, cl.word, scratchC, true)
			c.a.Jcc(amd64.CondE, cl.done)
		}
		base, disp := c.slotAddr(cl.slot, false, scratchC)
		c.a.Store(base, disp, cl.word)
		marked := c.a.NewLabel()
		c.movImm(scratchB, c.enc.WriteBarrier)
		c.a.TestMem8(scratchB, 0, 0xFF)
		c.a.Jcc(amd64.CondNE, marked)
		base, disp = c.slotAddr(cl.slot, true, scratchC)
		c.a.StoreImm(base, disp, 0)
		c.a.Jmp(cl.done)
		c.a.Bind(marked)
		base, disp = c.slotAddr(cl.slot, true, scratchA)
		c.a.Lea(scratchA, base, disp)
		c.movImm(scratchC, 0)
		c.refStore()
		c.a.Jmp(cl.done)
	}
}

// keepHeader keeps, at an exit to Go, the level's header words in its
// InWords (abi.HeaderKept) before the exit writes the interpreter's frame
// -- past every register, where a native call entered the frame with its
// parameters alone, and the inlined frames' past its operands -- over the
// region past its values: the frame read before it is written, at the one
// layout Go's copier keeps them by (abi.KeptDisp, jit.KeepHeader). The
// copy is a routine of the code's, which the exits share (keepRoutine),
// gone to with where to come back to in the context (abi.Context's
// ExitBack).
func (c *compiler) keepHeader() {
	if !c.keepHdrUsed {
		c.keepHdr, c.keepHdrUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchA, back)
	c.a.Store(regCtx, abi.OffExitBack, scratchA)
	c.a.Jmp(c.keepHdr)
	c.a.Bind(back)
}

// keepRoutine is the routine every exit to Go goes through first
// (keepHeader): each word the code's header lays copied to the InWords'
// kept header, a pointer word through Go's write barrier while the
// collector marks (refStore); Valid, the window and the
// code noted, the context's Code marked as kept (abi.CodeKept); and back
// to the exit (abi.Context's ExitBack).
func (c *compiler) keepRoutine() {
	for w := abi.LevelWord(0); w < abi.NumLevelWords; w++ {
		if c.header[w] < 0 {
			continue
		}
		c.a.Load(scratchC, c.kvr(), c.hvo(w))
		if !w.Ref() {
			c.a.Load(scratchA, regCtx, abi.OffIn)
			c.a.Store(scratchA, abi.KeptDisp(w), scratchC)
			continue
		}
		// The routine is cold: the store with the barrier in line.
		marking, done := c.a.NewLabel(), c.a.NewLabel()
		c.movImm(scratchA, c.enc.WriteBarrier)
		c.a.TestMem8(scratchA, 0, 0xFF)
		c.a.Jcc(amd64.CondNE, marking)
		c.a.Load(scratchA, regCtx, abi.OffIn)
		c.a.Store(scratchA, abi.KeptDisp(w), scratchC)
		c.a.Jmp(done)
		c.a.Bind(marking)
		c.a.Load(scratchA, regCtx, abi.OffIn)
		c.a.Lea(scratchA, scratchA, abi.KeptDisp(w))
		c.refStore()
		c.a.Bind(done)
	}
	// Whose header it is: the level's window and code.
	c.a.Load(scratchA, regCtx, abi.OffIn)
	c.storeImm(scratchA, abi.OffKeptValid, 1, scratchB)
	c.a.Load(scratchB, regCtx, abi.OffLocals)
	c.a.Store(scratchA, abi.OffKeptLocals, scratchB)
	c.movImm(scratchB, keptCode(uint64(c.f.Self)))
	c.a.Store(scratchA, abi.OffKeptCode, scratchB)
	c.a.Store(regCtx, abi.OffCode, scratchB)
	c.a.JmpMem(regCtx, abi.OffExitBack)
}

// keptCode is the word the exits' copy of the header (keepRoutine) names
// the code self by, in the copy and in the context: marked as kept
// (abi.CodeKept), but for code with no id.
func keptCode(self uint64) uint64 {
	if self == 0 {
		return 0
	}
	return self | abi.CodeKept
}

// tableExit is where every exit that leaves its frame to Go goes, its
// description's address in scratchA: it saves the registers values may be
// in, and the frame's, in the context, and returns to Go (abi.ExitTable),
// which writes the frame (jit.ApplyExit).
func (c *compiler) tableExit() {
	c.frameOut()
	c.a.Store(regCtx, abi.OffExitDesc, scratchA)
	c.a.Store(regCtx, abi.OffRegs+int32(regLocals)*8, regLocals)
	c.a.Store(regCtx, abi.OffRegs+int32(regStack)*8, regStack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(regCtx, abi.OffRegs+int32(r)*8, amd64.Reg(r))
	}
	for _, x := range c.usedRegs(c.fprs, true) {
		c.a.StoreSD(regCtx, abi.OffXRegs+int32(x)*8, amd64.XReg(x))
	}
	c.storeImm(regCtx, abi.OffExitKind, abi.ExitTable, scratchA)
	c.a.Ret()
}

// enterExit is where a native call goes whose callee has no call entry
// (callEntry): with the call entry's registers, and the callee's function
// object in callObject, it makes the callee's frame and context as a call
// entry does, from the callee's link, its frame record too (frameRecord),
// and returns to Go with
// abi.ExitEnter, for Go to run the callee and resume the caller after the
// call (ReturnTo) -- not a host exit, which writes the caller's frame and
// has Go make the call.
func (c *compiler) enterExit() {
	const base, at, top = amd64.R8, amd64.R10, amd64.R12
	c.a.MovRR(regCtx, regCtx)
	c.a.Store(regCtx, abi.OffReturnTo, callRet)
	// The callee, whose closure Go finds through it: the level has no
	// code, so no header (layHeader).
	c.a.Store(regCtx, abi.OffEnterCallee, callObject)
	c.a.Load(at, regCtx, abi.OffStackTop)
	c.a.Load(base, at, 0)
	c.a.Store(regCtx, abi.OffBase, base)
	c.a.Load(top, callLink, c.enc.LinkFrame)
	c.a.Op(amd64.Add, top, base, true)
	c.a.Store(at, 0, top)
	same := c.a.NewLabel()
	c.a.Load(at, regCtx, abi.OffStackHigh)
	c.a.CmpMem(top, at, 0, true)
	c.a.Jcc(amd64.CondBE, same)
	c.a.Store(at, 0, top)
	c.a.Bind(same)
	c.a.ShiftImm(amd64.Shl, base, 4, true)
	c.a.AddMem(base, regCtx, abi.OffStackBase)
	c.a.Store(regCtx, abi.OffLocals, base)
	c.a.Load(at, callLink, c.enc.LinkLocals)
	c.a.ShiftImm(amd64.Shl, at, 4, true)
	c.a.Op(amd64.Add, at, base, true)
	c.a.Store(regCtx, abi.OffStack, at)
	// No code runs the call: Go runs its callee (abi.Context's Code).
	c.a.StoreImm(regCtx, abi.OffCode, 0)
	c.a.IncMem(callLink, c.enc.LinkIn)
	// Its record, as the call entry writes it, the call's word in RBX,
	// which the call set.
	c.frameRecord(base, callRet, amd64.RBX, regLocals, true, nil)
	c.movImm(scratchA, 0)
	for _, off := range []int32{abi.OffRecords, abi.OffExitPC, abi.OffExitDepth} {
		c.a.Store(regCtx, off, scratchA)
	}
	c.storeImm(regCtx, abi.OffExitSite, ^uint64(0), scratchA)
	c.storeImm(regCtx, abi.OffExitKind, abi.ExitEnter, scratchA)
	c.a.Ret()
}

// isReference falls through when v, whose word is in w, is the reference
// slot o held at entry, and jumps to primitive when it is not: when the
// slot held none, or when v is not a load of it and its word is not the
// slot's. Native code makes no word of a reference's kind, so an equal
// word is the slot's value. It uses scratchC.
func (c *compiler) isReference(v *ssa.Value, w amd64.Reg, o int, primitive amd64.Label) {
	base, disp := c.slotAddr(o, true, scratchC)
	c.a.Load(scratchC, base, disp)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, primitive)
	if v.Op != ssa.OpLoadSlot {
		base, disp = c.slotAddr(o, false, scratchC)
		c.a.Load(scratchC, base, disp)
		c.a.Op(amd64.Cmp, w, scratchC, true)
		c.a.Jcc(amd64.CondNE, primitive)
	}
}

// appendRecord adds an abi.Record for slot: its Arg from arg, which
// yields a register once the record's address is in scratchC, or imm when
// useImm; and its Word from word, if not nil, which must not be scratchB
// or scratchC. It uses scratchB and scratchC.
func (c *compiler) appendRecord(slot uint64, arg func() amd64.Reg, imm uint64, useImm bool, word *amd64.Reg) {
	c.recorded = true
	c.a.Load(scratchC, regCtx, abi.OffRecords)
	c.a.ShiftImm(amd64.Shl, scratchC, 5, true)
	c.a.Op(amd64.Add, scratchC, regCtx, true)
	if word != nil {
		c.a.Store(scratchC, abi.OffRecord+16, *word)
	}
	c.storeImm(scratchC, abi.OffRecord, slot, scratchB)
	if useImm {
		c.storeImm(scratchC, abi.OffRecord+8, imm, scratchB)
	} else {
		c.a.Store(scratchC, abi.OffRecord+8, arg())
	}
	c.a.Load(scratchC, regCtx, abi.OffRecords)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.Store(regCtx, abi.OffRecords, scratchC)
}

// gprAfter returns a function yielding a register holding v, loading it
// into scratchB if it has none; for appendRecord, which has freed scratchB
// by then.
func (c *compiler) gprAfter(v *ssa.Value) func() amd64.Reg {
	return func() amd64.Reg { return c.gpr(v, scratchB) }
}

// record fills the exit record and returns to Go.
func (c *compiler) record(kind, pc, depth, site uint64, then *amd64.Label) {
	if !c.recorded && then != nil {
		// On natively with nothing for Go to apply: no exit is made, and
		// nothing reads its words.
		c.a.Jmp(*then)
		return
	}
	c.storeImm(regCtx, abi.OffExitKind, kind, scratchA)
	c.storeImm(regCtx, abi.OffExitPC, pc, scratchA)
	c.storeImm(regCtx, abi.OffExitDepth, depth, scratchA)
	c.storeImm(regCtx, abi.OffExitSite, site, scratchA)
	switch {
	case !c.recorded && then == nil:
		c.a.Ret()
		return
	case !c.recorded:
		c.a.Jmp(*then)
		return
	case then != nil:
		c.a.LeaLabel(scratchA, *then)
		c.a.Store(regCtx, abi.OffTailReturn, scratchA)
	}
	if !c.tailUsed {
		c.tail, c.tailUsed = c.a.NewLabel(), true
	}
	c.a.Jmp(c.tail)
}

// recordsTail applies an exit's records natively, as the VM's
// jitRegApplyRecords does in Go, and returns, whether the collector marks
// (abi.Encoding's WriteBarrier) or not. It reads every value the records
// write before writing any, since one may read a slot another writes: the
// first pass (recordsRead) leaves each record's value in its Word and, for
// its pointer word, its Arg; the second writes them. The collector does
// not look at the records, where the pointers are held meanwhile. While
// it does not mark, it cannot begin to, native code not being a safe
// point, and the second pass writes the words as they are. While it
// marks, it runs alongside, and has the frame's slots scanned or not: so
// the tail goes on in recordsTailMarked, where, as a call in tail
// position's operands are, every pointer the first pass read is shaded
// first, stored through storeRef into the context's Shade, before any
// slot it came from is written over; and the second pass stores each
// pointer word through storeRef too (ptrStore), which shades the one it
// overwrites. Those stores keep no scratch register, so the record the
// passes are at is kept in the context (abi.Context's RecordAt). The flag
// cannot change meanwhile: Go sets it only with the world stopped.
// recordsToGo, between an exit's records' reads and their writes, has an
// exit to Go (no TailReturn) write the operands where the interpreter's
// frame has them, past every register and the scratch slots: in a frame a
// native call entered with its parameters alone (ssa.Func's ParamsOnly)
// the code keeps them past those, and its records' reads are done. It
// moves the operands' register alone, not the context's Stack, which
// tells Go the frame's layout as it is (the VM's jitLevelCompact), as
// after an exit Go writes from its description: so the marked pass, whose
// barrier routine reads the register again from the context (refStore),
// moves it again before each write. A generator's code, whose registers
// are its values, keeps its own.
func (c *compiler) recordsToGo() {
	if c.f.GenEntry || !c.f.FrameArgs && (!c.f.ParamsOnly || c.f.Params >= c.f.FrameLocals) {
		return
	}
	skip := c.a.NewLabel()
	c.a.Load(scratchB, regCtx, abi.OffTailReturn)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNE, skip)
	c.a.Lea(regStack, regLocals, int32(c.f.FrameLocals+c.f.Scratch)*c.enc.ValueSize)
	c.a.Bind(skip)
}

func (c *compiler) recordsTail() {
	ret, write := c.a.NewLabel(), c.a.NewLabel()
	c.tailMarked, c.tailRet = c.a.NewLabel(), ret
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, c.tailMarked)
	c.a.Load(scratchA, regCtx, abi.OffRecords)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, ret)
	c.recordsRead()
	c.recordsToGo()
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.Bind(write)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.MovQToX(xScratch1, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 5, true)
	c.a.Op(amd64.Add, scratchA, regCtx, true)
	c.a.Load(scratchC, scratchA, abi.OffRecord)
	c.movImm(scratchB, ^uint64(abi.RecordScalar|abi.RecordMaybe))
	c.a.Op(amd64.And, scratchC, scratchB, true)
	c.sourceAddr()
	c.a.Load(scratchB, scratchA, abi.OffRecord+16)
	c.a.Store(scratchC, c.enc.NumOffset, scratchB)
	c.a.Load(scratchB, scratchA, abi.OffRecord+8)
	c.a.Store(scratchC, c.enc.RefOffset, scratchB)
	c.a.MovQFromX(scratchA, xScratch1)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondNE, write)
	c.storeImm(regCtx, abi.OffRecords, 0, scratchB)
	c.a.Bind(ret)
	// A native call's writing of its caller's state goes on in the
	// caller's code (exitThen).
	toGo := c.a.NewLabel()
	c.a.Load(scratchB, regCtx, abi.OffTailReturn)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, toGo)
	c.storeImm(regCtx, abi.OffTailReturn, 0, scratchA)
	c.a.JmpReg(scratchB)
	c.a.Bind(toGo)
	c.a.Ret()
}

// recordsTailMarked is recordsTail while the collector marks, which goes
// on there at tailMarked: the same passes, with the shading between them
// and the second's pointer words through storeRef; then back to the
// tail's return (tailRet).
func (c *compiler) recordsTailMarked() {
	ret := c.tailRet
	shade, shaded, store := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchA, regCtx, abi.OffRecords)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, ret)
	c.recordsRead()
	// Each pointer read, from the last record to the first.
	c.a.Load(scratchA, regCtx, abi.OffRecords)
	c.a.Store(regCtx, abi.OffRecordAt, scratchA)
	c.a.Bind(shade)
	c.a.Load(scratchA, regCtx, abi.OffRecordAt)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.Store(regCtx, abi.OffRecordAt, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 5, true)
	c.a.Op(amd64.Add, scratchA, regCtx, true)
	c.a.Load(scratchC, scratchA, abi.OffRecord+8)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, shaded)
	c.a.Lea(scratchA, regCtx, abi.OffShade)
	c.refStore()
	c.a.Bind(shaded)
	c.a.Load(scratchA, regCtx, abi.OffRecordAt)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondNE, shade)
	// Shaded, kept no longer (abi.Context's Shade).
	c.storeImm(regCtx, abi.OffShade, 0, scratchB)
	// Then the writes, in the same order as the plain pass's.
	c.a.Load(scratchA, regCtx, abi.OffRecords)
	c.a.Store(regCtx, abi.OffRecordAt, scratchA)
	c.a.Bind(store)
	c.a.Load(scratchA, regCtx, abi.OffRecordAt)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.Store(regCtx, abi.OffRecordAt, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 5, true)
	c.a.Op(amd64.Add, scratchA, regCtx, true)
	c.a.Load(scratchC, scratchA, abi.OffRecord)
	c.movImm(scratchB, ^uint64(abi.RecordScalar|abi.RecordMaybe))
	c.a.Op(amd64.And, scratchC, scratchB, true)
	c.recordsToGo()
	c.sourceAddr()
	c.a.Load(scratchB, scratchA, abi.OffRecord+16)
	c.a.Store(scratchC, c.enc.NumOffset, scratchB)
	c.a.Load(scratchB, scratchA, abi.OffRecord+8)
	c.a.Lea(scratchA, scratchC, c.enc.RefOffset)
	c.a.MovRR(scratchC, scratchB)
	c.ptrStore(true)
	c.a.Load(scratchA, regCtx, abi.OffRecordAt)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondNE, store)
	c.storeImm(regCtx, abi.OffRecords, 0, scratchB)
	c.a.Jmp(ret)
}

// recordsRead is recordsTail's first pass, the count of records, not 0,
// in scratchA: from the last record to the first, each record's value
// read into its Word and, its pointer word, its Arg -- another slot's
// value, a reference; its source's, if that holds a reference; else the
// primitive Word, with no pointer. It leaves the count in xScratch2, and
// uses every scratch register and xScratch1.
func (c *compiler) recordsRead() {
	read, maybe, scalar, copyValue, next := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.MovQToX(xScratch2, scratchA)
	// scratchA the record's address, xScratch1 its index.
	c.a.Bind(read)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.MovQToX(xScratch1, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 5, true)
	c.a.Op(amd64.Add, scratchA, regCtx, true)
	c.a.Load(scratchC, scratchA, abi.OffRecord)
	c.movImm(scratchB, abi.RecordScalar)
	c.a.Op(amd64.Test, scratchC, scratchB, true)
	c.a.Jcc(amd64.CondNE, scalar)
	c.movImm(scratchB, abi.RecordMaybe)
	c.a.Op(amd64.Test, scratchC, scratchB, true)
	c.a.Jcc(amd64.CondNE, maybe)
	// Another slot's value, a reference.
	c.a.Load(scratchC, scratchA, abi.OffRecord+8)
	c.sourceAddr()
	c.a.Bind(copyValue)
	c.a.Load(scratchB, scratchC, c.enc.NumOffset)
	c.a.Store(scratchA, abi.OffRecord+16, scratchB)
	c.a.Load(scratchB, scratchC, c.enc.RefOffset)
	c.a.Store(scratchA, abi.OffRecord+8, scratchB)
	c.a.Jmp(next)
	// Its source's value if that holds a reference, else the primitive.
	c.a.Bind(maybe)
	c.a.Load(scratchC, scratchA, abi.OffRecord+8)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, scalar)
	c.a.Load(scratchB, scratchC, c.enc.RefOffset)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNE, copyValue)
	// The primitive Word, with no pointer.
	c.a.Bind(scalar)
	c.storeImm(scratchA, abi.OffRecord+8, 0, scratchB)
	c.a.Bind(next)
	c.a.MovQFromX(scratchA, xScratch1)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondNE, read)
}

// block emits one block. next is the block laid out after it.
func (c *compiler) block(b *ssa.Block, next *ssa.Block) {
	c.setBudget(c.blockCtx(b))
	defer c.setBudget(-1)
	if f := c.flushIn(b); f >= 0 {
		// A loop's way out to a block of its own, bound in the loop's
		// context (blockCtx): its budget stored back.
		c.budgetFlush(amd64.Reg(c.budgetReg(f)))
		c.setBudget(-1)
		c.setOut(false)
	}
	if b.PC < 0 {
		if b != c.entered {
			c.a.Load(regLocals, regCtx, abi.OffLocals)
			c.a.Load(regStack, regCtx, abi.OffStack)
		}
		if c.f.StartOnly && c.f.Params < c.f.InitLocals() && b == c.entryAt(0) {
			// The frame's locals past its parameters, undefined, which
			// native callers leave to the code (ssa.Func's StartOnly).
			vs := int32(c.enc.ValueSize)
			c.movImm(scratchA, c.enc.Undefined)
			c.movImm(scratchB, 0)
			for i := c.f.Params; i < c.f.InitLocals(); i++ {
				c.a.Store(regLocals, int32(i)*vs+c.enc.NumOffset, scratchA)
				c.a.Store(regLocals, int32(i)*vs+c.enc.RefOffset, scratchB)
			}
		}
	}
	var runs []stackRun
	if c.stackFirst != nil && c.stackFirst[b.ID] != 0 {
		runs = c.stackRuns[c.stackFirst[b.ID]-1:]
	}
	for _, v := range b.Values {
		if c.skipValue(v) {
			continue
		}
		c.markValue(v)
		if len(runs) > 0 && v == runs[0].first {
			c.a.MovQToX(xScratch2, regLocals)
			c.a.MovRR(regLocals, regStack)
			c.stackLent = true
		}
		c.emitted = v
		c.value(v, b)
		if reg, slot, split := c.split(v); split {
			// Its slot, which the frame states read (core's split).
			if isFloat(v) {
				c.spillStoreSD(slot, amd64.XReg(reg))
			} else {
				c.spillStore(slot, amd64.Reg(reg))
			}
		}
		if k := c2LoopOf(c.budget); k >= 0 && v == c.c2s[k].a {
			// The turn's i is a - 1 from here (c2Loop).
			c.setBudget(c2Ctx(k, c2AtA))
		}
		if c.stackLent && v == runs[0].last {
			c.a.MovRR(regStack, regLocals)
			c.a.MovQFromX(regLocals, xScratch2)
			c.stackLent = false
			runs = runs[1:]
		}
		c.tagCold()
	}
	if c.ann != nil {
		c.mark(fmt.Sprintf("b%d end %v", b.ID, b.Kind))
	}
	defer c.tagCold()
	switch b.Kind {
	case ssa.BlockPlain:
		c.edge(b, b.Succs[0], next)
	case ssa.BlockIf:
		c.branch(b, next)
	case ssa.BlockReturn:
		c.leaveLoop()
		if c.f.GenEntry || !c.returnFast(b.Control) {
			r := c.gpr(b.Control, scratchA)
			c.a.Store(regCtx, abi.OffRet, r)
			c.movImm(scratchC, 0)
			c.a.Store(regCtx, abi.OffRetFrom, scratchC)
			if k, ok := keepCellIndex(b.Control.Shadow); ok {
				c.a.Lea(scratchC, c.kvr(), c.keepDisp(k))
				c.a.Store(regCtx, abi.OffRetFrom, scratchC)
			} else if s := b.Control.Shadow; s != nil {
				// RetFrom is the source, 0 for a primitive's; Go checks that
				// the slot or cell holds a reference.
				c.a.Store(regCtx, abi.OffRetFrom, c.gpr(s, scratchC))
			} else if o, ok := c.origin.Of(b.Control); ok && o >= 0 {
				done := c.a.NewLabel()
				c.isReference(b.Control, r, o, done)
				c.slotSource(o, scratchC)
				c.a.Store(regCtx, abi.OffRetFrom, scratchC)
				c.a.Bind(done)
			}
		}
		c.storeImm(regCtx, abi.OffExitKind, abi.ExitReturn, scratchA)
		// Where it returned from, roughly -- its block's PC -- for the work
		// the stretch did (the VM's jitRegStretchWork).
		c.storeImm(regCtx, abi.OffExitSite, uint64(b.PC), scratchA)
		if c.f.GenEntry {
			// A generator a loop's step resumed natively finishes there
			// (genFinish); one Go resumed returns to Go.
			c.genReturn()
			c.returnNative()
			break
		}
		// To Go: a native caller was returned to (returnFast). The level
		// that left, its own, in the context, where Go reads it.
		c.frameOut()
		c.a.Ret()
	case ssa.BlockExit:
		c.leaveLoop()
		if b.Yield && c.f.GenEntry {
			c.yieldExit(b)
			break
		}
		c.exitTo(b.State, exitKind(int(b.ExitKind)))
	}
}

// edge emits the moves for an edge's phis, a poll on a back-edge, and a jump
// unless the target is laid out next.
func (c *compiler) edge(from, to, next *ssa.Block) {
	if c.ann != nil {
		c.mark(fmt.Sprintf("edge b%d->b%d", from.ID, to.ID))
		defer c.tagCold()
	}
	idx := -1
	for i, p := range to.Preds {
		if p == from {
			idx = i
		}
	}
	from_, to_ := c.budget, c.loopBudget(to)
	if c.budgetReg(to_) < 0 {
		to_ = -1
	}
	// A block's other edges are its loop's still.
	defer c.setBudget(from_)
	fromC2, toCtx := c2LoopOf(from_), c.c2EntryCtx(to)
	toC2 := c2LoopOf(toCtx)
	if fromC2 >= 0 && fromC2 != toC2 {
		// Out of a C2 loop: its count charged out, before the moves, which
		// may write the turn's i (c2Loop), and no turn of it left for Go
		// (c2Leave).
		c.c2Shared(from_, false)
		c.setBudget(-1)
	}
	if from_ >= 0 && from_ != to_ && c.flushIn(to) != from_ {
		// Out of a loop that counts its budget in a register: stored back,
		// before the moves, which may write its register -- or at the
		// start of the block it goes to (flushIn), which has no moves and
		// whose label is the loop's (blockCtx).
		c.budgetFlush(amd64.Reg(c.budgetReg(from_)))
		c.setBudget(-1)
		c.setOut(false)
	}
	c.phiMoves(to, idx)
	if to.LoopHeader && to.Backedge[idx] && toC2 >= 0 && toC2 == fromC2 {
		c.c2BackEdge(toC2, to)
	} else if to.LoopHeader && to.Backedge[idx] && to_ >= 0 && to_ == from_ {
		// Round a loop that counts its budget in a register: no memory's
		// store and load on the turn's critical path. Run out, stored
		// back for the poll, which gives it a new one, read again.
		r := amd64.Reg(c.budgetReg(to_))
		poll, turned := c.a.NewLabel(), c.a.NewLabel()
		c.a.OpImm(amd64.Sub, r, 1, true)
		c.a.Jcc(amd64.CondLE, poll)
		c.a.Bind(turned)
		c.addCold(amd64Cold{kind: amd64ColdEdgePollBudget, l0: poll, l1: turned, r: r, b: to})
	} else if to.LoopHeader && to.Backedge[idx] {
		poll := c.a.NewLabel()
		c.a.Load(scratchB, regCtx, abi.OffBackEdges)
		c.a.DecMem(scratchB, 0)
		c.a.Jcc(amd64.CondLE, poll)
		// Back from the poll to what follows it on the edge -- an entry's
		// load of a loop's budget (below) -- not to the header.
		polled := c.a.NewLabel()
		c.a.Bind(polled)
		c.addCold(amd64Cold{kind: amd64ColdEdgePoll, l0: poll, l1: polled, b: to})
	}
	if to_ >= 0 && to_ != from_ {
		// Into a loop that counts its budget in a register, after the
		// moves: what the register held is dead here (budget).
		c.budgetStart(amd64.Reg(c.budgetReg(to_)))
		c.setBudget(to_)
	}
	if toC2 >= 0 && toC2 != fromC2 {
		// Into a C2 loop, after the moves: the turn's i it enters at its
		// count's base, and its due turn (c2Enter).
		c.setBudget(toCtx)
		c.c2Shared(toCtx, true)
	}
	if to != next {
		c.a.Jmp(c.labels[to.ID])
	}
}

// phiMoves performs the parallel move of an edge's phi arguments into the
// phis' locations, as the core schedules it.
func (c *compiler) phiMoves(to *ssa.Block, idx int) {
	for _, st := range c.phiSchedule(to, idx) {
		switch {
		case st.park == nil:
			c.moveValue(st.dst, st.src, st.parked)
		case isFloat(st.park):
			c.a.SSEOp(amd64.MovAPD, xScratch0, c.xmm(st.park, xScratch0))
		default:
			c.a.MovRR(scratchC, c.gpr(st.park, scratchC))
		}
	}
}

// moveValue copies src into dst's location; parked sources are in scratch.
func (c *compiler) moveValue(dst, src *ssa.Value, parked bool) {
	if isFloat(dst) {
		// A spilled source loads through xScratch1: xScratch0 may hold a
		// parked value still to be moved.
		x := xScratch0
		if !parked {
			x = c.xmm(src, xScratch1)
		}
		c.setX(dst, x)
		return
	}
	if l := c.locAt(dst); l.reg >= 0 && !parked {
		// Straight into its register.
		c.gprInto(src, amd64.Reg(l.reg))
		return
	}
	r := scratchC
	if !parked {
		r = c.gpr(src, scratchA)
	}
	c.setG(dst, r)
}

// target is where a branch's test goes (test): to yes where its value is
// true, to no where it is false. fall is the label bound right after the
// test's code, to which it need not jump, or noLabel.
type target struct{ yes, no, fall amd64.Label }

// noLabel is a target's fall where no label follows the test.
const noLabel = amd64.Label(-1)

// not is t for the negation of its value.
func (t target) not() target { return target{t.no, t.yes, t.fall} }

// jumpIf goes to t.yes where cond holds, and to t.no where it does not:
// one jump where either follows.
func (c *compiler) jumpIf(t target, cond amd64.Cond) {
	switch {
	case t.fall == t.no:
		c.a.Jcc(cond, t.yes)
	case t.fall == t.yes:
		c.a.Jcc(cond.Invert(), t.no)
	default:
		c.a.Jcc(cond, t.yes)
		c.a.Jmp(t.no)
	}
}

// jumpTo goes to l, one of t's, unless it follows.
func (c *compiler) jumpTo(t target, l amd64.Label) {
	if l != t.fall {
		c.a.Jmp(l)
	}
}

// jumpIfEqual goes to t.yes where UCOMISD found its operands equal, and to
// t.no where they differ or are unordered, which sets ZF too.
func (c *compiler) jumpIfEqual(t target) {
	c.a.Jcc(amd64.CondNE, t.no)
	if t.fall == t.yes {
		c.a.Jcc(amd64.CondP, t.no)
		return
	}
	c.a.Jcc(amd64.CondNP, t.yes)
	c.jumpTo(t, t.no)
}

// branch emits an If block's end: the test of its control (test), which
// jumps to each successor's edge, or to the successor itself where the
// edge moves nothing (emptyEdge); then the edges' code, the one laid out
// last falling through to next where it can. An edge out of a loop the
// other edge stays in is laid out with the cold code (leaves), where the
// other way then falls through from the test: to next, or to its own
// edge's code. Where it jumps to a successor laid out further on, it
// jumps on every turn whichever way the code goes.
func (c *compiler) branch(b *ssa.Block, next *ssa.Block) {
	type way struct {
		to     *ssa.Block
		label  amd64.Label
		succ   int32
		direct bool
	}
	at := func(to *ssa.Block, succ int32) way {
		if c.emptyEdge(b, to) {
			return way{to, c.labels[to.ID], succ, true}
		}
		return way{to, c.a.NewLabel(), succ, false}
	}
	yes, no := at(b.Succs[0], 0), at(b.Succs[1], 1)
	ways := [2]way{no, yes}
	if no.to == next && yes.to != next {
		ways[0], ways[1] = yes, no
	}
	var out [2]bool
	for i, w := range ways {
		o := ways[1-i]
		out[i] = !w.direct && c.leaves(b, w.to, o.to) && (!o.direct || o.to == next)
	}
	// What follows the test: the first edge's code laid out here, or next.
	fall := noLabel
	switch {
	case !ways[0].direct && !out[0]:
		fall = ways[0].label
	case !ways[1].direct && !out[1]:
		fall = ways[1].label
	case next != nil:
		fall = c.labels[next.ID]
	}
	c.test(b.Control, target{yes.label, no.label, fall})
	for i, w := range ways {
		if w.direct {
			continue
		}
		if out[i] {
			c.addCold(amd64Cold{kind: amd64ColdBranchEdge, l0: w.label, b: b, i0: w.succ})
			continue
		}
		c.a.Bind(w.label)
		to := next
		if i == 0 && !ways[1].direct && !out[1] {
			to = nil // the other edge's code follows
		}
		c.edge(b, w.to, to)
	}
}

// test emits a branch's test of v, a boolean: to t.yes where it is true,
// to t.no where it is false. A value the branch computes (core.fused) is
// compared here, jumping on the flags; any other is in its location.
func (c *compiler) test(v *ssa.Value, t target) {
	if !c.isFused(v) {
		r := c.gpr(v, scratchA)
		c.a.Op(amd64.Test, r, r, false)
		c.jumpIf(t, amd64.CondNE)
		return
	}
	if v.Op != ssa.OpNot {
		c.markValue(v)
	}
	arg := func(i int) *ssa.Value { return v.Args[i] }
	switch v.Op {
	case ssa.OpNot:
		c.test(arg(0), t.not())
	case ssa.OpTruthF64:
		c.a.SSEOp(amd64.XorPD, xScratch1, xScratch1)
		c.a.SSEOp(amd64.UcomiSD, c.xmm(arg(0), xScratch0), xScratch1)
		c.jumpIf(t, amd64.CondNE)
	case ssa.OpCmpF64:
		x, y := c.xmm(arg(0), xScratch0), c.xmm(arg(1), xScratch1)
		switch ir.Operator(v.Aux) {
		case ir.Lt:
			c.a.SSEOp(amd64.UcomiSD, y, x)
			c.jumpIf(t, amd64.CondA)
		case ir.Le:
			c.a.SSEOp(amd64.UcomiSD, y, x)
			c.jumpIf(t, amd64.CondAE)
		case ir.Gt:
			c.a.SSEOp(amd64.UcomiSD, x, y)
			c.jumpIf(t, amd64.CondA)
		case ir.Ge:
			c.a.SSEOp(amd64.UcomiSD, x, y)
			c.jumpIf(t, amd64.CondAE)
		case ir.Eq:
			c.a.SSEOp(amd64.UcomiSD, x, y)
			c.jumpIfEqual(t)
		case ir.Ne:
			c.a.SSEOp(amd64.UcomiSD, x, y)
			c.jumpIfEqual(t.not())
		default:
			panic(fmt.Sprintf("cmpf %v", ir.Operator(v.Aux)))
		}
	case ssa.OpCmpI64:
		c.a.Op(amd64.Cmp, c.gpr(arg(0), scratchA), c.gpr(arg(1), scratchB), true)
		c.jumpIf(t, bigCmpCond(ir.Operator(v.Aux), arg(0).Type == ssa.Uint64))
	case ssa.OpCmpI32:
		c.jumpIf(t, c.cmpI32(v))
	case ssa.OpStrictNullish:
		w := c.gpr(arg(0), scratchB)
		switch v.Aux {
		case 0:
			c.cmpWord(w, c.enc.Null)
		case 1:
			c.cmpWord(w, c.enc.Undefined)
		default:
			c.cmpWord(w, c.enc.Null)
			c.a.Jcc(amd64.CondE, t.yes)
			c.cmpWord(w, c.enc.Undefined)
		}
		c.jumpIf(t, amd64.CondE)
	case ssa.OpCellNone:
		r := c.gpr(arg(0), scratchB)
		c.a.Op(amd64.Test, r, r, true)
		c.jumpIf(t, amd64.CondE)
	case ssa.OpObjectIs:
		c.cmpWord(c.gpr(arg(0), scratchA), v.Const.Bits)
		c.jumpIf(t, amd64.CondE)
	case ssa.OpTailShallow:
		c.tailLevel(v)
		c.jumpIf(t, amd64.CondB)
	case ssa.OpCodeIs:
		c.codeIs(c.gpr(arg(0), scratchC), v.Calls()[0], guardLabel(c, t.no))
		c.jumpIf(t, amd64.CondE)
	case ssa.OpLooseNullish:
		c.looseNullish(v, c.guardFor(v), &t)
	case ssa.OpEqTagged, ssa.OpEqWord:
		c.eqTagged(v, c.guardFor(v), &t)
	case ssa.OpTypeIs:
		c.typeIs(v, c.guardFor(v), &t)
	case ssa.OpKeyIs:
		c.keyIs(v, &t)
	case ssa.OpInstanceOf:
		c.instanceOf(v, c.guardFor(v), &t)
	case ssa.OpTruth:
		c.truth(v, c.guardFor(v), &t)
	default:
		panic("test " + v.Op.String())
	}
}

// tests is the target a test's code goes to: to's, where a branch tests
// it, or labels of its own, where it makes a boolean (setBool), the false
// case following the code, or the true one if yesFirst.
func (c *compiler) tests(to *target, yesFirst bool) target {
	if to != nil {
		return *to
	}
	t := target{c.a.NewLabel(), c.a.NewLabel(), noLabel}
	t.fall = t.no
	if yesFirst {
		t.fall = t.yes
	}
	return t
}

// setBool ends a test's code that makes a boolean, where no branch tests
// it (to nil): yes at t.yes, its negation at t.no -- 1 and 0, but for a
// test whose value is negated -- into v's location, the label t falls to
// first.
func (c *compiler) setBool(v *ssa.Value, to *target, t target, yes uint64) {
	if to != nil {
		return
	}
	done := c.a.NewLabel()
	first, second := t.no, t.yes
	if t.fall == t.yes {
		first, second = t.yes, t.no
	}
	word := func(l amd64.Label) uint64 {
		if l == t.yes {
			return yes
		}
		return yes ^ 1
	}
	c.a.Bind(first)
	c.movImm(scratchA, word(first))
	c.a.Jmp(done)
	c.a.Bind(second)
	c.movImm(scratchA, word(second))
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// arrayOf finds the array a value is, as objectOf finds an object, and
// checks its class, unless the value is known to be of it (ssa.Value's
// Known).
func (c *compiler) arrayOf(v *ssa.Value, guard guardTo) {
	if !c.objectOf(v, guard) {
		return
	}
	if v.Known {
		c.setG(v, scratchC)
		return
	}
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArray), false)
	if v.Index == ssa.ArrayOfArguments && c.enc.ClassArguments != 0 {
		// Or an unmapped arguments object, whose elements are an array's.
		ok := c.a.NewLabel()
		c.a.Jcc(amd64.CondE, ok)
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArguments), false)
		guard.jump(amd64.CondNE)
		c.a.TestMem8(scratchC, c.enc.ObjectFlags, c.enc.FlagMapped)
		guard.jump(amd64.CondNE)
		c.a.Bind(ok)
		c.setG(v, scratchC)
		return
	}
	guard.jump(amd64.CondNE)
	c.setG(v, scratchC)
}

// instanceOf answers whether its value has the object its second argument
// is among its prototypes (OpInstanceOf): false for a value not an object;
// otherwise along the chain from the object's own prototype, leaving to Go
// at a proxy. It uses every scratch register. Where a branch tests it (to,
// test), it jumps to to's labels.
func (c *compiler) instanceOf(v *ssa.Value, guard guardTo, to *target) {
	a := v.Args[0]
	if a.Shadow == nil && c.origin.At(a) < 0 {
		// A primitive, never an instance.
		if to != nil {
			c.jumpTo(*to, to.no)
			return
		}
		c.movImm(scratchB, 0)
		c.setG(v, scratchB)
		return
	}
	no, loop := c.a.NewLabel(), c.a.NewLabel()
	if to != nil {
		no = to.no
	}
	w := c.gpr(a, scratchA)
	c.cmpWord(w, c.enc.Object)
	c.a.Jcc(amd64.CondNE, no)
	c.sourceRef(a, guard)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	guard.jump(amd64.CondE)
	p := c.gpr(v.Args[1], scratchA)
	c.a.Bind(loop)
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassProxy), false)
	guard.jump(amd64.CondE)
	c.loadProto(scratchC, scratchC)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, no)
	c.a.Op(amd64.Cmp, scratchC, p, true)
	c.a.Jcc(amd64.CondNE, loop)
	if to != nil {
		c.jumpTo(*to, to.yes)
		return
	}
	done := c.a.NewLabel()
	c.movImm(scratchB, 1)
	c.a.Jmp(done)
	c.a.Bind(no)
	c.movImm(scratchB, 0)
	c.a.Bind(done)
	c.setG(v, scratchB)
}

// typeIs tells whether typeof its value is the type v.Index says
// (OpTypeIs): a number's word is below NumberLimit, a string's, a
// boolean's, undefined's and a symbol's are theirs, a BigInt's from
// HeapBigTag up, and null's is an object's; an object with [[IsHTMLDDA]]
// is undefined, one of ClassFunction a function, one of ClassProxy, which
// is a function where its target is, exits, and any other is an object --
// the VM makes no other callable. A name of no type (ir.TypeNone) is no
// value's. It uses every scratch register.
func (c *compiler) typeIs(v *ssa.Value, guard guardTo, to *target) {
	a := v.Args[0]
	t := c.tests(to, false)
	// it is the type's: yes where the operand is of it. A branch on
	// typeof x !== t (Const's bit) swaps its targets.
	it := t
	if to != nil && v.Const.Bits == 1 {
		it = t.not()
	}
	yes, no := it.yes, it.no
	w := c.gpr(a, scratchB)
	is := func(word uint64) {
		c.cmpWord(w, word)
		c.a.Jcc(amd64.CondE, yes)
	}
	switch v.Index {
	case ir.TypeNumber:
		c.cmpWord(w, abi.NumberLimit)
		c.jumpIf(it, amd64.CondB)
	case ir.TypeString:
		c.cmpWord(w, c.enc.String)
		c.jumpIf(it, amd64.CondE)
	case ir.TypeBoolean:
		is(c.enc.True)
		c.cmpWord(w, c.enc.False)
		c.jumpIf(it, amd64.CondE)
	case ir.TypeSymbol:
		c.cmpWord(w, c.enc.Symbol)
		c.jumpIf(it, amd64.CondE)
	case ir.TypeBigInt:
		c.cmpWord(w, c.enc.HeapBigTag)
		c.jumpIf(it, amd64.CondAE)
	case ir.TypeNone:
		c.jumpTo(it, no)
	case ir.TypeReceiver:
		c.cmpWord(w, c.enc.Object)
		c.jumpIf(it, amd64.CondE)
	case ir.TypeUndefined, ir.TypeFunction, ir.TypeObject:
		switch v.Index {
		case ir.TypeUndefined:
			is(c.enc.Undefined)
		case ir.TypeObject:
			is(c.enc.Null)
		}
		c.cmpWord(w, c.enc.Object)
		c.a.Jcc(amd64.CondNE, no)
		if c.knownReference(v, a, guard) {
			c.a.LoadU8(scratchA, scratchC, c.enc.ObjectFlags)
			c.a.OpImm(amd64.And, scratchA, int32(c.enc.FlagHTMLDDA), false)
			if v.Index == ir.TypeUndefined {
				c.jumpIf(it, amd64.CondNE)
			} else {
				c.a.Jcc(amd64.CondNE, no)
				fn, obj := yes, no
				if v.Index == ir.TypeObject {
					fn, obj = no, yes
				}
				c.a.LoadU8(scratchA, scratchC, c.enc.ObjectClass)
				c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.ClassFunction), false)
				c.a.Jcc(amd64.CondE, fn)
				c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.ClassProxy), false)
				guard.jump(amd64.CondE)
				c.jumpTo(it, obj)
			}
		}
	}
	c.setBool(v, to, t, v.Const.Bits^1)
}

// keyIs answers whether its value is a string the VM's table of key
// strings (abi.KeyAtomsBits) names atom Const.Bits by, or with Index
// ssa.KeyIsAny any atom but an index's (ssa.OpKeyIs): its
// pointer word looked for in the string's set, as keyedRead looks for it,
// the entry naming an atom and that one. A value that is no string, a
// string of none or of another atom, is false; so is any where the table
// is not the code's to read. A string with no entry, or one of none, is
// false too, but with Index's ssa.KeyIsFill, where Go fills the entry and
// answers (ssa.GoKeyFill), out of line. It uses every scratch register.
func (c *compiler) keyIs(v *ssa.Value, to *target) {
	t := c.tests(to, false)
	key := v.Args[0]
	if c.f.KeyAtoms == 0 || c.enc.ValueSize != 16 {
		c.jumpTo(t, t.no)
		c.setBool(v, to, t, 1)
		return
	}
	miss := t.no
	fill := v.Index&ssa.KeyIsFill != 0 && c.enc.CallGo != 0
	if fill {
		miss = c.a.NewLabel()
	}
	if w := c.gpr(key, scratchA); w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.cmpWord(scratchA, c.enc.String)
	c.a.Jcc(amd64.CondNE, t.no)
	c.pointerWord(key, scratchA)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, t.no)
	c.keyAtomSet(scratchA, scratchB, scratchC)
	c.keyAtomFind(scratchA, scratchB, miss)
	c.a.LoadU8(scratchC, scratchA, abi.KeyAtomNone)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondNE, miss)
	c.a.LoadU32(scratchC, scratchA, abi.KeyAtomAtom)
	if fill {
		c.addCold(amd64Cold{kind: amd64ColdKeyFill, l0: miss, l1: t.yes, l2: t.no, v: v, i0: int32(c.budget)})
	}
	if v.Index&ssa.KeyIsAny != 0 {
		// Any atom but an index's, whose top bit is set.
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		c.jumpIf(t, amd64.CondNS)
	} else {
		c.a.OpImm(amd64.Cmp, scratchC, int32(uint32(v.Const.Bits)), false)
		c.jumpIf(t, amd64.CondE)
	}
	c.setBool(v, to, t, 1)
}

// primitive guards that its operand is a number, a string, a boolean, null
// or undefined (OpPrimitive): its number word below NumberLimit or one of
// theirs; anything else exits. It uses scratchA and scratchB.
func (c *compiler) primitive(v *ssa.Value, guard guardTo) {
	ok := c.a.NewLabel()
	w := c.gpr(v.Args[0], scratchB)
	c.cmpWord(w, abi.NumberLimit)
	c.a.Jcc(amd64.CondB, ok)
	for _, word := range []uint64{c.enc.String, c.enc.True, c.enc.False, c.enc.Null} {
		c.cmpWord(w, word)
		c.a.Jcc(amd64.CondE, ok)
	}
	c.cmpWord(w, c.enc.Undefined)
	guard.jump(amd64.CondNE)
	c.a.Bind(ok)
}

// objectOf finds the object a value is, into scratchC: the pointer word of
// the slot it came from, which still holds it (origin.go). A value with an
// object's word is its origin's object, since native code makes no such
// word. It reports false when the value can never be one, having emitted
// the jump to the exit. A guard whose value is known to be an object
// (ssa.Value's Known) compares no word.
func (c *compiler) objectOf(v *ssa.Value, guard guardTo) bool {
	if v.Known {
		return c.knownReference(v, v.Args[0], guard)
	}
	return c.reference(v, v.Args[0], c.enc.Object, guard)
}

// reference finds the reference a is, of the kind whose word is word, into
// scratchC, as objectOf finds an object, exiting to v's state when a is not
// one. It uses scratchA and scratchB.
func (c *compiler) reference(v, a *ssa.Value, word uint64, guard guardTo) bool {
	if a.Shadow == nil && c.origin.At(a) < 0 {
		// A primitive is never a reference.
		c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
		return false
	}
	c.cmpWord(c.gpr(a, scratchA), word)
	guard.jump(amd64.CondNE)
	return c.knownReference(v, a, guard)
}

// knownReference is reference of a value whose word the code has just
// compared with the kind's, and gone on only where it is that word: no
// second compare.
func (c *compiler) knownReference(v, a *ssa.Value, guard guardTo) bool {
	if a.Shadow == nil && c.origin.At(a) < 0 {
		c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
		return false
	}
	c.sourceRef(a, guard)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	guard.jump(amd64.CondE)
	return true
}

// sourceRef loads the pointer word of a, a value with a source -- an origin
// that is a slot, or a shadow -- from there into scratchC. A shadow of 0,
// a primitive's, exits. It uses scratchA and scratchB.
func (c *compiler) sourceRef(a *ssa.Value, guard guardTo) {
	if c.pairedCell(a.Shadow) {
		return // the preceding property load left its reference in C
	}
	if k, ok := keepCellIndex(a.Shadow); ok {
		c.a.Load(scratchC, c.kvr(), c.keepDisp(k)+c.enc.RefOffset)
		return
	}
	o := c.origin.At(a)
	if s := a.Shadow; s != nil && cellSource(s) {
		base, off := c.cellWord(s, c.enc.RefOffset, scratchC)
		c.a.Load(scratchC, base, off)
	} else if s != nil {
		// The source is known at run time: a local's, a captured
		// binding's, the receiver's, an operand's or a heap cell's address
		// (origin.go).
		r := c.gpr(s, scratchC)
		c.a.Op(amd64.Test, r, r, true)
		guard.jump(amd64.CondE)
		c.a.Load(scratchC, r, c.enc.RefOffset)
	} else {
		base, disp := c.slotAddr(o, true, scratchC)
		c.a.Load(scratchC, base, disp)
	}
}

// sourceAddr turns the slot in scratchC, a record's, into the address of
// its value (slotSource); a heap cell's address, at or above
// the code's slots (slotsEnd), it leaves as it is. It uses scratchB.
func (c *compiler) sourceAddr() {
	captured, stack, found := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchC, c.slotsEnd(), true)
	c.a.Jcc(amd64.CondAE, found)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.f.FrameLocals), false)
	c.a.Jcc(amd64.CondGE, captured)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.Op(amd64.Add, scratchC, regLocals, true)
	c.a.Jmp(found)
	c.a.Bind(captured)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.f.Locals), false)
	c.a.Jcc(amd64.CondGE, stack)
	if t := c.f.ThisSlot; t >= 0 {
		notThis := c.a.NewLabel()
		c.a.OpImm(amd64.Cmp, scratchC, int32(t), false)
		c.a.Jcc(amd64.CondNE, notThis)
		c.a.Lea(scratchC, c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis+c.enc.NumOffset)-c.enc.NumOffset)
		c.a.Jmp(found)
		c.a.Bind(notThis)
	}
	c.a.OpImm(amd64.Sub, scratchC, int32(c.f.FrameLocals), false)
	c.a.ShiftImm(amd64.Shl, scratchC, 3, true)
	c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelUpvalues))
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.Load(scratchC, scratchC, 0)
	c.a.Load(scratchC, scratchC, c.enc.UpvalueSlot)
	c.a.Jmp(found)
	c.a.Bind(stack)
	c.a.OpImm(amd64.Sub, scratchC, int32(c.f.Locals), false)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.Op(amd64.Add, scratchC, regStack, true)
	c.a.Bind(found)
}

// propStore stores a value in a property, as the VM's setPropCached does
// in an own writable data property: its number word, and its pointer
// word, which it finds where the value came from, none for a primitive
// (pointerWord). A store that changes a pointer word -- the value's, or the
// one it replaces -- is left to Go while the collector marks
// (abi.Encoding's WriteBarrier), as is a store to a cell a live reference
// was loaded from (the operands after the value: ssa's storeChecks).
// Everything that exits comes before the first write. It uses every
// scratch register and xScratch1.
func (c *compiler) propStore(v *ssa.Value, guard guardTo) {
	var miss amd64.Label
	if v.Type == ssa.Bool {
		miss = c.a.NewLabel()
		if o := v.Args[0]; o.Op == ssa.OpObjectOf && o.Index == ssa.ObjectOfTry {
			// A megamorphic write's receiver that is no object: a miss,
			// which Go writes (ssa's OpPropWrite).
			r := c.gpr(o, scratchB)
			c.a.Op(amd64.Test, r, r, true)
			c.a.Jcc(amd64.CondE, miss)
		}
	}
	x := v.Args[1]
	noRef := x.Shadow == nil && c.origin.At(x) < 0
	hasAdd := v.Add() != nil || len(v.Adds()) != 0
	if noRef {
		if hasAdd {
			// addAlong reads xScratch1 for the value's pointer word (nil).
			c.a.SSEOp(amd64.XorPD, xScratch1, xScratch1)
		}
	} else {
		var w amd64.Reg
		if remat(x) {
			c.materialize(x, scratchA)
			w = scratchA
		} else {
			w = c.gpr(x, scratchA)
		}
		// A number, the usual value, has none, which a compare says; anything
		// else's is read where it came from.
		number, have := c.a.NewLabel(), c.a.NewLabel()
		c.cmpWord(w, abi.NumberLimit)
		c.a.Jcc(amd64.CondB, number)
		c.pointerWord(x, w)
		c.a.Jmp(have)
		c.a.Bind(number)
		c.movImm(scratchB, 0)
		c.a.Bind(have)
		c.a.MovQToX(xScratch1, scratchB)
	}
	added := c.a.NewLabel()
	if hasAdd {
		// A property the cache adds, along the transition of the object's
		// shape among those the site met, or else one the object has.
		end, loaded := c.a.NewLabel(), false
		for i := range 1 + len(v.Adds()) {
			add := additionAt(v, i)
			if add == nil {
				continue
			}
			next := c.a.NewLabel()
			again := additionAgain(v, i)
			miss := end
			if again {
				miss = next
			}
			c.addAlong(v, add, loaded, next, miss)
			c.a.Jmp(added)
			c.a.Bind(next)
			loaded = !again
		}
		c.a.Bind(end)
		if v.Add() != nil && v.Add().Define {
			// A literal's field: added so, or by Go -- on the branch its
			// result controls, where it has one.
			if v.Type == ssa.Bool {
				c.a.Jmp(miss)
				c.a.Bind(added)
				c.propStored(v, miss)
				return
			}
			c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
			c.a.Bind(added)
			return
		}
	}
	var disp int32
	if v.Upvalue {
		// A captured binding's cell, which holds any value.
		if r := c.gpr(v.Args[0], scratchA); r != scratchA {
			c.a.MovRR(scratchA, r)
		}
	} else if v.Global {
		// A global binding's cell, found as a read finds it, and
		// writable: its attributes are its object's shape's, at the cell's
		// position.
		if r := c.gpr(v.Args[0], scratchA); r != scratchA {
			c.a.MovRR(scratchA, r)
		}
		cell := v.Args[0]
		switch cell.Op {
		case ssa.OpGlobalCell:
			c.a.Load(scratchB, regCtx, abi.OffGlobal)
		case ssa.OpLexCell:
			c.a.Load(scratchB, regCtx, abi.OffGlobalLex)
		case ssa.OpBindingCell:
			c.movImm(scratchB, cell.Const.Bits)
		default:
			panic("mir: a global binding's write of no binding's cell")
		}
		c.a.Load(scratchB, scratchB, c.enc.ObjectShape)
		c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
		c.a.LoadU8(scratchB, scratchB, int32(cell.Index)*c.enc.KeySize+c.enc.PropertyFlags)
		c.a.OpImm(amd64.And, scratchB, int32(c.enc.PropNotWritable), false)
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.PropWritable), false)
		guard.jump(amd64.CondNE)
	} else if v.Type == ssa.Bool {
		// A megamorphic site's write whose misses Go makes, on the branch
		// its result, true there, controls (ssa's OpPropWrite).
		disp = c.property(v, guardLabel(c, miss))
	} else {
		disp = c.property(v, guard)
	}
	for _, s := range v.Args[2:] {
		// A live value read from this cell keeps its pointer word there:
		// unless it is none, a primitive's (storeChecks).
		other := c.a.NewLabel()
		c.a.Op(amd64.Cmp, c.gpr(s, scratchB), scratchA, true)
		c.a.Jcc(amd64.CondNE, other)
		c.a.Load(scratchB, scratchA, c.enc.RefOffset)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		guard.jump(amd64.CondNE)
		c.a.Bind(other)
	}
	scalar, viaGo, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	if noRef {
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
		c.a.CmpMem(scratchC, scratchA, disp+c.enc.RefOffset, true)
		c.a.Jcc(amd64.CondE, scalar)
	} else {
		c.a.MovQFromX(scratchC, xScratch1)
		c.a.Load(scratchB, scratchA, disp+c.enc.RefOffset)
		c.a.Op(amd64.Or, scratchB, scratchC, true)
		c.a.Jcc(amd64.CondE, scalar)
	}
	// A pointer word written or overwritten: while the collector marks,
	// with Go's write barrier (valueStore).
	c.a.MovQToX(xScratch0, c.gpr(x, scratchB))
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.markingLoaded(scratchB)
	c.a.Jcc(amd64.CondNE, viaGo)
	c.a.Bind(scalar)
	c.a.Store(scratchA, disp+c.enc.NumOffset, c.gpr(x, scratchB))
	c.a.Store(scratchA, disp+c.enc.RefOffset, scratchC)
	c.a.Bind(done)
	c.a.Bind(added)
	if v.Type == ssa.Bool {
		c.propStored(v, miss)
	}
	c.addCold(amd64Cold{kind: amd64ColdValueStore, l0: viaGo, l1: done, i0: disp})
}

// propStored is the result of v, a write that says whether it left its
// store to Go (propStore): false where it is reached, stored; true from
// miss.
func (c *compiler) propStored(v *ssa.Value, miss amd64.Label) {
	stored := c.a.NewLabel()
	c.movImm(scratchA, 0)
	c.setG(v, scratchA)
	c.a.Bind(stored)
	c.addCold(amd64Cold{kind: amd64ColdPropMissBool, l0: miss, l1: stored, v: v})
}

// valueStore stores a value into a cell while the collector marks, as
// V8's code calls its write barrier: the cell at scratchA + disp, the
// value's words in xScratch0 and scratchC. Its number word is stored as any
// is, its pointer word with Go's write barrier (refStore). Every
// allocatable register is saved across it, and none of the scratch ones.
func (c *compiler) valueStore(disp int32) {
	c.a.MovQFromX(scratchB, xScratch0)
	c.a.Store(scratchA, disp+c.enc.NumOffset, scratchB)
	c.a.OpImm(amd64.Add, scratchA, disp+c.enc.RefOffset, true)
	c.refStore()
}

// refStore stores a pointer word while the collector marks, with Go's
// write barrier, which shades the pointer it overwrites and the one it
// writes, as V8's code calls its write barrier: the word's address in
// scratchA, the pointer in scratchC. Every allocatable register is saved
// across it, and none of the scratch ones. The stores share a routine
// (refStoring), which saves them and jumps to storeRef (abi.Encoding's
// StoreRef); a site is where it comes back to, which Go never refuses. A
// nil over a nil -- a primitive's over a primitive's, a literal's number
// in a new object -- has nothing to write or to shade, and goes straight
// back, the registers unsaved: a fifth of a render's stores, a third of a
// literal's. An object's pointer stored back where it already is goes
// through the barrier all the same (refStoringCall).
func (c *compiler) refStore() {
	if !c.refStoringUsed {
		c.refStoring, c.refStoringUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchB, back)
	c.a.Store(regCtx, abi.OffGoSite, scratchB)
	c.a.Jmp(c.refStoring)
	c.a.Bind(back)
}

// refStoringCall is the routine refStore's sites share: back to the site at
// once for a nil over a nil; or every allocatable register saved in the
// context's register area, as savingCall saves them; storeRef, which comes
// back to it, where scratchB says; the frame's registers read again, and every
// allocatable one restored; then back to the site, at GoSite.
//
// A pointer stored over itself is not skipped. That a slot holds a
// pointer says nothing of whether the collector has shaded it: native
// code writes some pointer words with no barrier by design -- a native
// call's operands into its callee's frame, a loop's step into a keep cell
// -- and what it holds where the collector does not look, an exit's
// records among them, is shaded by this store of it, into a slot that
// holds it already too. Skipping such a store left an object reachable
// only from the VM's stack, already scanned, which the collector freed:
// AWFY's Havlak, the collector run often, met it in its stack.
func (c *compiler) refStoringCall() {
	work := c.a.NewLabel()
	c.a.Load(scratchB, scratchA, 0)
	c.a.Op(amd64.Or, scratchB, scratchC, true)
	c.a.Jcc(amd64.CondNE, work)
	c.a.JmpMem(regCtx, abi.OffGoSite)
	c.a.Bind(work)
	// The frame's registers in the save area, not the context's Locals and
	// Stack, which an entry or an exit may hold for Go there meanwhile
	// (genFrame's, enterExit's).
	c.a.Store(regCtx, abi.OffRegs+int32(regLocals)*8, regLocals)
	c.a.Store(regCtx, abi.OffRegs+int32(regStack)*8, regStack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), amd64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreSD(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), amd64.XReg(r))
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchB, back)
	// The frame's locals, read again below, are the jump's register.
	c.movImm(regLocals, c.enc.StoreRef)
	c.a.JmpReg(regLocals)
	c.a.Bind(back)
	c.a.Load(regLocals, regCtx, abi.OffRegs+int32(regLocals)*8)
	c.a.Load(regStack, regCtx, abi.OffRegs+int32(regStack)*8)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(amd64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadSD(amd64.XReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	c.a.JmpMem(regCtx, abi.OffGoSite)
}

// goAppending is goSaving of an element write's store (ssa.GoElemWrite),
// its operands in the context's GoArgs, through appendingCall, which
// appends a number at an array's length natively where it may and calls
// Go for the rest: if Go refuses, stub.
func (c *compiler) goAppending(stub *amd64.Label) {
	if !c.appendingUsed {
		c.appending, c.appendingUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	left := c.goLeave()
	c.a.LeaLabel(scratchA, back)
	c.a.Store(regCtx, abi.OffGoSite, scratchA)
	c.a.Jmp(c.appending)
	c.a.Bind(back)
	c.goBack(left)
	c.a.Load(scratchB, regCtx, abi.OffGoStatus)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNE, *stub)
}

// appendingCall is the routine the element writes Go makes share
// (goAppending), their array, key and number in the context's GoArgs: a
// number at its array's length it appends, as Go's jitStoreElem would and
// a push does natively (pushGuards, push), where the array has room, is
// extensible, its length writable and dense, and its prototypes are the
// function's (ssa.Func's ArrayProtos), as they were -- the element's words
// the number's and a nil pointer, the length one more, neither a pointer
// written, so no barrier -- and goes back to the site, at GoSite, with
// nothing refused; anything else Go stores, through savingCall, which goes
// back there. Go had made each such append, a call of it from native code
// for every element an array was filled with: one routine of the code's
// makes them, as savingCall makes its calls of Go, so that a site, which
// any element write, a typed array's included, has, is no longer.
func (c *compiler) appendingCall() {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	protos := c.f.ArrayProtos
	toGo := c.a.NewLabel()
	fail := guardLabel(c, toGo)
	// The key, an index in [0, 2**32), as index makes it, and the array's
	// length.
	c.a.Load(scratchA, regCtx, abi.OffGoArgs+size+c.enc.NumOffset)
	c.a.MovQToX(xScratch0, scratchA)
	c.a.Cvttsd2si(scratchA, xScratch0)
	c.a.Cvtsi2sd(xScratch1, scratchA, true)
	c.a.SSEOp(amd64.UcomiSD, xScratch1, xScratch0)
	fail.jump(amd64.CondNE)
	fail.jump(amd64.CondP)
	c.a.MovRR(scratchB, scratchA)
	c.a.ShiftImm(amd64.Shr, scratchB, 32, true)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchC, regCtx, abi.OffGoArgs+c.enc.RefOffset)
	c.a.Load(scratchB, scratchC, c.enc.ObjectElems+8)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	hole := c.a.NewLabel()
	c.a.Jcc(amd64.CondB, hole)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchB, scratchC, c.enc.ObjectElems+16)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	fail.jump(amd64.CondAE)
	c.arrayGuards(scratchC, protos, fail)
	// The length one more, then the element at the old one: the address
	// past it, less a value.
	c.a.Load(scratchC, regCtx, abi.OffGoArgs+c.enc.RefOffset)
	c.a.Load(scratchA, scratchC, c.enc.ObjectElems+8)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.Store(scratchC, c.enc.ObjectElems+8, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Load(scratchB, scratchC, c.enc.ObjectElems)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, regCtx, abi.OffGoArgs+2*size+c.enc.NumOffset)
	c.a.MovQToX(xScratch0, scratchB)
	c.boxF64(xScratch0, scratchB)
	c.a.Store(scratchA, c.enc.NumOffset-16, scratchB)
	c.storeImm(scratchA, c.enc.RefOffset-16, 0, scratchB)
	c.storeImm(regCtx, abi.OffGoStatus, 0, scratchB)
	c.a.Load(scratchA, regCtx, abi.OffGoSite)
	c.a.JmpReg(scratchA)
	// A key below the length: a hole, which the number fills as V8's code
	// stores into a holey array's, where the array may take an append; any
	// other element Go writes. A hole has no pointer word, nor does the
	// number: no barrier.
	c.a.Bind(hole)
	c.a.Load(scratchB, scratchC, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchB, c.enc.Uninitialized)
	fail.jump(amd64.CondNE)
	c.a.MovQToX(xScratch1, scratchA)
	c.arrayGuards(scratchC, protos, fail)
	c.a.MovQFromX(scratchA, xScratch1)
	c.a.Load(scratchB, regCtx, abi.OffGoArgs+2*size+c.enc.NumOffset)
	c.a.MovQToX(xScratch0, scratchB)
	c.boxF64(xScratch0, scratchB)
	c.a.Store(scratchA, c.enc.NumOffset, scratchB)
	c.storeImm(regCtx, abi.OffGoStatus, 0, scratchB)
	c.a.Load(scratchA, regCtx, abi.OffGoSite)
	c.a.JmpReg(scratchA)
	c.a.Bind(toGo)
	c.storeImm(regCtx, abi.OffGoOp, uint64(ssa.GoElemWrite), scratchA)
	// Keep cell 0's slot, which Go's write of the element reads nothing of.
	c.storeImm(regCtx, abi.OffGoKeep, c.keepSlot(0), scratchA)
	if !c.savingUsed {
		c.saving, c.savingUsed = c.a.NewLabel(), true
	}
	c.a.Jmp(c.saving)
}

// arrayGuards checks that array p may take an element where it has none
// -- appended at its length, or stored into a hole -- as Go's jitStoreElem
// would store it: an Array, extensible, its length writable, its elements
// dense, so that no index is a property of its own, and its prototypes the
// function's (ssa.Func's ArrayProtos), as they were, holding no element nor
// index that could intercept the store. It uses scratchA and scratchB.
func (c *compiler) arrayGuards(p amd64.Reg, protos [2]ssa.Holder, fail guardTo) {
	c.a.LoadU8(scratchB, p, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArray), false)
	fail.jump(amd64.CondNE)
	c.a.LoadU8(scratchB, p, c.enc.ObjectFlags)
	want := c.enc.FlagExtensible | c.enc.FlagLengthWritable
	c.a.OpImm(amd64.And, scratchB, int32(want|c.enc.FlagSparse|c.enc.FlagShared), false)
	c.a.OpImm(amd64.Cmp, scratchB, int32(want), false)
	fail.jump(amd64.CondNE)
	c.loadProtoPlain(scratchB, p)
	c.cmpWord(scratchB, uint64(protos[0].Object))
	fail.jump(amd64.CondNE)
	c.noElementsDep()
}

// goSaving calls Go, op, its operands in the context's GoArgs, every
// allocatable register saved across it in the context's register area,
// which only an exit uses; if Go refuses, stub, if any.
func (c *compiler) goSaving(op uint64, stub *amd64.Label) {
	c.goSavingKeep(op, 0, stub)
}

// goSavingKeep is goSaving whose result Go writes to keep cell keep.
func (c *compiler) goSavingKeep(op uint64, keep int, stub *amd64.Label) {
	st, _ := c.goState(op, keep, nil, nil)
	c.goCalling(st, stub)
}

// goCalling calls Go as st describes it (abi.GoCallState): through the
// routine the code's calls of Go share (calling, then savingCall), which
// comes back here, the description's address in scratchC and where it
// comes back in scratchA -- a site is little more than its description, not
// every register's save and restore, nor its GoOp, GoKeep and operands'
// stores, as V8's code calls its RecordWrite and CallRuntime builtins. If
// Go does nothing, it goes on at stub instead, if not nil, which Go sends
// it to (Fail): no site tests GoStatus.
func (c *compiler) goCalling(st *abi.GoCallState, stub *amd64.Label) {
	st.Saved = true
	if !c.callingUsed {
		c.calling, c.callingUsed = c.a.NewLabel(), true
	}
	if !c.savingUsed {
		c.saving, c.savingUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	left := c.goLeave()
	c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
	c.a.LeaLabel(scratchA, back)
	c.a.Jmp(c.calling)
	c.a.Bind(back)
	c.returned()
	c.goBack(left)
	if stub != nil {
		// Go sends a refusal straight to the exit's own stub: the budget
		// is where Go left it, a C2 loop's count charged out.
		to := c.realStub(*stub)
		c.goFails = append(c.goFails, goFail{st, back, to})
		c.c2Want(false, to == *stub)
	}
	if c.goCatch != 0 {
		// A throw the frame's handler takes Go sends to its continuation,
		// the routine having restored the registers.
		c.goCatches = append(c.goCatches, goFail{st, back, c.goCatch})
		c.c2Want(true, false)
	}
}

// goCallingLive calls Go as st describes it, for call v, whose state's
// values live past it (allocate): what is live in registers saved and
// restored here, through the routine such calls share (goLive), which
// saves nothing. Refused, it goes to stub once it has restored them.
func (c *compiler) goCallingLive(v *ssa.Value, st *abi.GoCallState, stub amd64.Label) {
	saves := c.savesOf(v)
	for _, sv := range saves {
		if sv.float {
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		} else {
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	back, fail := c.a.NewLabel(), c.a.NewLabel()
	target := c.enc.GoFast
	if s := c.goStub(st); s != 0 {
		// The operation's own routine (abi.GoStub), which takes what
		// GoFast takes.
		target = s
	}
	direct := target != 0 && !c.goCallBig
	left := c.goLeave()
	c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
	c.a.LeaLabel(scratchA, back)
	if direct {
		c.frameOut()
		// Through the VM's routine for calls of Go (abi.Encoding's
		// GoFast, or the operation's own), which comes straight back, as a
		// leaf's does.
		c.movImm(scratchB, target)
		if c.enc.JITInFast != 0 && jitInOp(st.Op) {
			// A call of a function, which the handlers may make where the
			// level has a region (abi.Context's Region): to the VM's
			// routine that makes it so, which goes on to the call's own
			// routine (GoStubCall) where it may not.
			goOn := c.a.NewLabel()
			c.a.CmpMemImm8(regCtx, abi.OffRegion, 0)
			c.a.Jcc(amd64.CondE, goOn)
			c.movImm(scratchB, c.enc.JITInFast)
			c.a.Bind(goOn)
		}
		if b := c.goBuiltin; b != 0 {
			// The built-in the site learned, compiled in (ssa.CallSite's
			// Builtin): the window's function, its pointer word, compared
			// with it, and the same, to the routine that asks nothing of
			// the site (GoStubBuiltin), as V8's code guards a call's target
			// before it calls the builtin directly; any other, GoStubCall.
			other := c.a.NewLabel()
			c.a.Load(scratchA, regCtx, abi.OffStackTop)
			c.a.Load(scratchA, scratchA, 0)
			c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
			c.a.AddMem(scratchA, regCtx, abi.OffStackBase)
			c.a.Load(scratchA, scratchA, c.enc.RefOffset)
			c.movImm(scratchC, uint64(b))
			c.a.Op(amd64.Cmp, scratchA, scratchC, true)
			c.a.Jcc(amd64.CondNE, other)
			c.movImm(scratchB, c.enc.GoStubs[abi.GoStubBuiltin])
			c.a.Bind(other)
			c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
			c.a.LeaLabel(scratchA, back)
		}
		c.a.JmpReg(scratchB)
	} else {
		if !c.liveUsed {
			c.live, c.liveUsed = c.a.NewLabel(), true
		}
		routine := &c.live
		if c.goCallBig {
			if !c.bigLiveUsed {
				c.bigLive, c.bigLiveUsed = c.a.NewLabel(), true
			}
			routine = &c.bigLive
		}
		c.a.Jmp(*routine)
	}
	c.a.Bind(back)
	c.returned()
	c.goRestoreSaves(v, direct, false)
	c.goBack(left)
	var df uint8
	if direct {
		df = 1
	}
	c.goFails = append(c.goFails, goFail{st, back, fail})
	c.c2Want(false, false)
	c.addCold(amd64Cold{kind: amd64ColdGoRestore, v: v, l0: fail, l1: c.realStub(stub), flags: df})
	if catch := c.goCatch; catch != 0 {
		// A throw the frame's handler takes, its registers restored as a
		// refusal's, to its continuation (catchStub).
		at := c.a.NewLabel()
		c.goCatches = append(c.goCatches, goFail{st, back, at})
		c.c2Want(true, false)
		c.addCold(amd64Cold{kind: amd64ColdGoRestore, v: v, l0: at, l1: catch, flags: df})
	}
}

// goRestoreSaves reads back, after goCallingLive's call v, what v saved,
// and, where the call went straight through Go's routine (direct), the
// frame's registers too: where the call goes on, refused false, and on
// the way of its refusal or its catch (amd64ColdGoRestore), refused true,
// which alone reads back what only the refusal reads (saved's cold).
func (c *compiler) goRestoreSaves(v *ssa.Value, direct, refused bool) {
	if direct {
		// The frame's registers, which the routine does not read again.
		c.a.Load(regLocals, regCtx, abi.OffLocals)
		c.a.Load(regStack, regCtx, abi.OffStack)
	}
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.cold && !refused:
			// Read after the call by its refusal alone.
		case sv.float:
			c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
		default:
			c.spillLoad(amd64.Reg(sv.reg), sv.slot)
		}
	}
}

// catchStub is the continuation of v, a call of Go of the code's own frame
// -- no inlined callee's -- where the frame's handler in force at it takes
// what it threw (abi.GoCallState's Catch), as V8's optimized code goes on
// at the handler its handler table names for a call that throws; 0 where
// there is none: no handler there, none with an entry of the code's, code
// that does not make some of its objects or closures, which an exit
// leaves Go to make (escape.go, calledClosures), a state of more records
// than the context has room for (recordsFit), or code whose captured
// registers are in cells of their own, which Go opens on the frame at an
// exit (the VM's jitRegReopenCells) and the handler's entry makes anew. In a loop that counts its
// budget in a register, the call stored it back before it called Go
// (goLeave), and Go, which may have changed it, holds it: nothing stores
// the register again.
func (c *compiler) catchStub(v *ssa.Value) amd64.Label {
	f, s := c.f, v.State
	if s == nil || s.Inline != nil || s.Site < 0 || s.Site >= len(f.HandlerAt) || f.HandlerAt[s.Site] == 0 ||
		f.Virtuals != 0 || f.Unmade != 0 || f.Called != 0 || f.Kinds != nil || f.Cells {
		return 0
	}
	h := f.Handlers[f.HandlerAt[s.Site]-1]
	var to *ssa.Block
	for _, e := range f.Entries {
		if e.PC == int(h.PC) {
			to = e.Block
			break
		}
	}
	if to == nil || h.Reg < 0 || int(h.Reg) >= f.FrameLocals || !c.recordsFit(s) {
		return 0
	}
	l := c.a.NewLabel()
	c.catches = append(c.catches, catchStub{state: s, label: l, keep: v.Index, reg: int(h.Reg), to: to})
	return l
}

// catchTo is k's continuation (catchStub): the frame written as an exit at
// its state writes it, its records applied natively (exitThen); what was
// thrown, in the call's keep cell, stored to the handler's register, its
// pointer word with Go's write barrier while the collector marks, as the
// interpreter's regCatch gives it; and the code going on at the handler's
// entry, which reads the frame's registers, as Go's going on there after
// an exit would.
func (c *compiler) catchTo(k catchStub) {
	then := c.a.NewLabel()
	c.exitThen(k.state, abi.ExitHost, &then)
	c.a.Bind(then)
	if c.noSlot(k.reg) {
		// A register nothing reads from memory past the handler's entry,
		// which has no slot (noSlot): what was thrown is read nowhere.
		c.catchJump(k)
		return
	}
	keep := c.keepDisp(k.keep)
	c.a.Load(scratchB, c.kvr(), keep+c.enc.NumOffset)
	base, disp := c.slotAddr(k.reg, false, scratchA)
	c.a.Store(base, disp, scratchB)
	marked, done := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchA, c.enc.WriteBarrier)
	c.a.TestMem8(scratchA, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, marked)
	for _, marking := range []bool{false, true} {
		if marking {
			c.a.Bind(marked)
		}
		c.a.Load(scratchC, c.kvr(), keep+c.enc.RefOffset)
		base, disp := c.slotAddr(k.reg, true, scratchA)
		c.a.Lea(scratchA, base, disp)
		c.ptrStore(marking)
		c.a.Jmp(done)
	}
	c.a.Bind(done)
	c.catchJump(k)
}

// catchJump goes on at k's handler's entry, the homes its loads read
// written by the frame state catchTo wrote (layRegHomes).
func (c *compiler) catchJump(k catchStub) {
	c.a.Jmp(c.labels[k.to.ID])
}

// goLive calls Go, op, its operands in the context's GoArgs, for v, a
// value whose operation calls Go out of line (core's goesLive): what lives
// across v in registers saved and restored (savesOf), not every register,
// through the VM's routine for calls of Go (GoFast), as mathCall's; the
// budget a loop counts in a register stored back around it, as goCalling
// does. If Go refuses, it goes to stub once it has restored them -- the
// stub's part past the budget's store, the budget where Go left it. Where
// there is no GoFast, it is goSaving.
func (c *compiler) goLive(v *ssa.Value, op uint64, stub amd64.Label) {
	if c.enc.GoFast == 0 || c.goCallBig {
		c.goSaving(op, &stub)
		return
	}
	st, _ := c.goState(op, 0, nil, nil)
	saves := c.savesOf(v)
	for _, sv := range saves {
		if sv.float {
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		} else {
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	left := c.goLeave()
	back, fail := c.a.NewLabel(), c.a.NewLabel()
	c.frameOut()
	c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
	c.a.LeaLabel(scratchA, back)
	c.movImm(scratchB, c.enc.GoFast)
	c.a.JmpReg(scratchB)
	c.a.Bind(back)
	c.goLiveRestore(v, false)
	c.goBack(left)
	to := c.realStub(stub)
	c.goFails = append(c.goFails, goFail{st, back, fail})
	c.c2Want(false, false)
	c.addCold(amd64Cold{kind: amd64ColdGoLiveFail, l0: fail, l1: to, v: v})
}

func (c *compiler) goLiveRestore(v *ssa.Value, refused bool) {
	c.a.Load(regLocals, regCtx, abi.OffLocals)
	c.a.Load(regStack, regCtx, abi.OffStack)
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.cold && !refused:
			// What its state reads, read by its refusal's exit alone.
		case sv.float:
			c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
		default:
			c.spillLoad(amd64.Reg(sv.reg), sv.slot)
		}
	}
}

// liveCall is the routine of goCallingLive's calls: the description and
// where the call goes on (GoSite) in the context, Go called -- through
// target, CallGo or BigFast -- its return to the code's resumeLive -- the
// frame's registers read again -- and on to GoSite.
func (c *compiler) liveCall(target uint64) {
	resume := c.a.NewLabel()
	c.frameOut()
	c.a.Store(regCtx, abi.OffGoState, scratchC)
	c.a.Store(regCtx, abi.OffGoSite, scratchA)
	c.a.LeaLabel(scratchA, resume)
	c.a.Store(regCtx, abi.OffGoResume, scratchA)
	c.movImm(scratchA, target)
	c.a.JmpReg(scratchA)
	c.a.Bind(resume)
	c.a.Load(regLocals, regCtx, abi.OffLocals)
	c.a.Load(regStack, regCtx, abi.OffStack)
	c.a.JmpMem(regCtx, abi.OffGoSite)
}

// savingCall is the routine the code's calls of Go that save every register
// share (goSaving), and with stub stubSaving, which calls Go through the
// routine whose address is in scratchB, its return in scratchA (abi.Encoding's
// GoStubs), the scratch registers its operands and result are in left as they
// are. It saves the code's allocatable registers past the frame's end, where
// a native callee's window would start, on the VM's stack (snapshotSlots):
// each a slot, its number word the register's word, its pointer word nil --
// no reference is ever only in a register across a call of Go, so the
// collector need see none -- and past them a link word, the frame's end as a
// slot of the stack, the stack's top raised past it for the call, as
// Maglev's code pushes a register snapshot around a runtime call from
// deferred code: nothing kept for it in the context, nothing in the frame.
// Go called (callGo), back here, the frame's registers read again, the top
// lowered to the link's, every register restored; then on to GoSite. Go
// and a call the handlers make from it place what they run above the top,
// and Go finds the registers through the frame's end (abi.SnapshotWord).
func (c *compiler) savingCall(stub bool) {
	vs := c.enc.ValueSize
	c.frameOut()
	gprs, fprs := c.usedRegs(c.gprs, false), c.usedRegs(c.fprs, true)
	if stub && len(gprs)+len(fprs) <= 2*(abi.MaxGoArgs-1) {
		// Non-reentering routines (GoStubPow, GoStubMod, GoStubCharCode)
		// neither call JavaScript, refuse, nor touch ctx.GoArgs[0..MaxGoArgs-2],
		// so their saved registers fit there with no stack snapshot or
		// stackTop update (GoArgs[MaxGoArgs-1] holds GoStubCharCode's args).
		for i, r := range gprs {
			c.a.Store(regCtx, abi.OffGoArgs+int32(i)*8, amd64.Reg(r))
		}
		for i, r := range fprs {
			c.a.StoreSD(regCtx, abi.OffGoArgs+int32(len(gprs)+i)*8, amd64.XReg(r))
		}
		back := c.a.NewLabel()
		c.a.LeaLabel(scratchA, back)
		c.a.JmpReg(scratchB)
		c.a.Bind(back)
		c.a.Load(regLocals, regCtx, abi.OffLocals)
		c.a.Load(regStack, regCtx, abi.OffStack)
		for i, r := range gprs {
			c.a.Load(amd64.Reg(r), regCtx, abi.OffGoArgs+int32(i)*8)
		}
		for i, r := range fprs {
			c.a.LoadSD(amd64.XReg(r), regCtx, abi.OffGoArgs+int32(len(gprs)+i)*8)
		}
		c.a.Load(scratchA, regCtx, abi.OffGoSite)
		c.a.JmpReg(scratchA)
		return
	}
	at := c.snapshotDisp()
	n := int32(len(gprs) + len(fprs))
	// A float register's slot in one 16-byte store, its high half zeroed
	// first; a general one's pointer word from a register zeroed once the
	// words are stored, a 7-byte store where a zero immediate's is 11.
	pair := c.enc.NumOffset == 0 && c.enc.RefOffset == 8
	for i, r := range gprs {
		c.a.Store(c.kvr(), at+int32(i)*vs+c.enc.NumOffset, amd64.Reg(r))
	}
	for i, r := range fprs {
		k := int32(len(gprs) + i)
		if pair {
			c.a.MovQX(amd64.XReg(r), amd64.XReg(r))
			c.a.StoreVec(c.kvr(), at+k*vs, amd64.XReg(r))
			continue
		}
		c.a.StoreSD(c.kvr(), at+k*vs+c.enc.NumOffset, amd64.XReg(r))
		c.a.StoreImm(c.kvr(), at+k*vs+c.enc.RefOffset, 0)
	}
	// The registers saved, any allocatable one is free: t the zero, then
	// the link, the frame's end, and the top past it.
	t := amd64.Reg(c.gprs[0])
	c.a.Op(amd64.Xor, t, t, false)
	for i := range gprs {
		c.a.Store(c.kvr(), at+int32(i)*vs+c.enc.RefOffset, t)
	}
	c.a.Store(c.kvr(), at+n*vs+c.enc.RefOffset, t)
	c.a.Load(regLocals, regCtx, abi.OffStackTop)
	c.a.Load(t, regLocals, 0)
	c.a.Store(c.kvr(), at+n*vs+c.enc.NumOffset, t)
	c.a.Lea(t, t, n+1)
	c.a.Store(regLocals, 0, t)
	high := c.a.NewLabel()
	c.a.Load(regLocals, regCtx, abi.OffStackHigh)
	c.a.CmpMem(t, regLocals, 0, true)
	c.a.Jcc(amd64.CondBE, high)
	c.a.Store(regLocals, 0, t)
	c.a.Bind(high)
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchA, back)
	if stub {
		c.a.JmpReg(scratchB)
	} else {
		c.a.Store(regCtx, abi.OffGoResume, scratchA)
		c.movImm(scratchA, c.enc.CallGo)
		if c.enc.JITIn != 0 {
			// A level whose callees with no optimized code the handlers
			// may run (abi.Context's Region): to the VM's routine that
			// calls them so, past the snapshot, which finds the level's
			// frame's end by the link word (its jitIn's InSnap), and goes
			// on to CallGo where it may not.
			goOn := c.a.NewLabel()
			c.a.CmpMemImm8(regCtx, abi.OffRegion, 0)
			c.a.Jcc(amd64.CondE, goOn)
			c.movImm(scratchA, c.enc.JITIn)
			c.a.Bind(goOn)
		}
		c.a.JmpReg(scratchA)
	}
	c.a.Bind(back)
	c.a.Load(regLocals, regCtx, abi.OffLocals)
	c.a.Load(regStack, regCtx, abi.OffStack)
	c.a.Load(scratchC, c.kvr(), at+n*vs+c.enc.NumOffset)
	c.a.Load(scratchB, regCtx, abi.OffStackTop)
	c.a.Store(scratchB, 0, scratchC)
	for i, r := range gprs {
		c.a.Load(amd64.Reg(r), c.kvr(), at+int32(i)*vs+c.enc.NumOffset)
	}
	for i, r := range fprs {
		c.a.LoadSD(amd64.XReg(r), c.kvr(), at+int32(len(gprs)+i)*vs+c.enc.NumOffset)
	}
	// The snapshot left as it is, past the stack's top: no reader takes a
	// word there for a value's. The collector reads its pointer words
	// alone, which the save cleared; Go reads its registers only while
	// the call is under way (jit's exitFrame snap); and Go makes the
	// unmade objects the exits name, never a word that looks like one
	// (the VM's jitRegMaterialize), so that a later frame laid over a
	// double's bits takes nothing from them.
	c.a.Load(scratchA, regCtx, abi.OffGoSite)
	c.a.JmpReg(scratchA)
}

// protoChain checks the prototypes chain is, a receiver's the code does not
// make (ssa's escape.go), whose prototype is the first, as holder and
// addAlong check those of one it has: each has its shape, which says its
// prototype, so that each after the first is the prototype of the one
// before -- and, if null, the last has none. It leaves the last in
// scratchA. It uses every scratch register.
func (c *compiler) protoChain(chain []ssa.Holder, guard guardTo, null bool) {
	if len(chain) != 0 && c.chainDep(chain[0]) {
		// As compiled, by the chain's validity cell (chainDep).
		c.movImm(scratchA, uint64(chain[len(chain)-1].Object))
		return
	}
	// Each object's layout, which says its prototype, the next or, for
	// the last where null is set, none (holder).
	for _, h := range chain {
		c.movImm(scratchA, uint64(h.Object))
		c.a.Load(scratchB, scratchA, c.enc.ObjectShape)
		c.cmpWord(scratchB, uint64(h.Shape))
		guard.jump(amd64.CondNE)
	}
}

// addAlong adds the property a write's cache adds (ssa.PropertyAdd), as
// the VM's appendTransition does, when the object may take it -- of the
// shape it is added to, extensible, its prototypes those the cache found
// nothing on that intercepts the write, room in its table -- and goes to
// miss otherwise, before it writes anything -- to other where the object is
// of another shape, which is left in scratchB, and where loaded says it
// was already: a site's additions, tried in turn, load it once, and
// scratchA is as it was. It writes the length, the
// next shape, a pointer, and the entry past the last, the value's pointer
// word from xScratch1: while the collector marks, the pointers with Go's
// write barrier (addAlongMarking). An object that may take it but for the
// room Go gives room and adds it to where the write may call Go so
// (ssa.Value's RoomCall, addRoom), which leaves at the write's exit
// where Go does not. It uses every scratch register.
func (c *compiler) addAlong(v *ssa.Value, add *ssa.PropertyAdd, loaded bool, other, miss amd64.Label) {
	x := v.Args[1]
	if c.enc.ValueSize != 16 {
		// The offset is a shift.
		c.a.Jmp(miss)
		return
	}
	var o amd64.Reg
	if !loaded {
		o = c.gpr(v.Args[0], scratchA)
		c.a.Load(scratchB, o, c.enc.ObjectShape)
	}
	c.cmpWord(scratchB, uint64(add.From))
	c.a.Jcc(amd64.CondNE, other)
	if loaded {
		o = c.gpr(v.Args[0], scratchA)
	}
	c.a.LoadU8(scratchB, o, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchB, int32(c.enc.FlagExtensible), false)
	c.a.Jcc(amd64.CondE, miss)
	// The prototype chain the cache found, as the VM's propCache.adds
	// checks it: each prototype's layout, which says the next, as From says
	// the first, and the last's none (holder); none for a literal's field,
	// which its prototypes do not intercept; none where the code depends
	// on the chain's validity cell (chainDep).
	if !add.Define {
		var chainBuf [8]ssa.Holder
		if chain := add.ChainInto(chainBuf[:0]); len(chain) == 0 || !c.chainDep(chain[0]) {
			for _, h := range chain {
				c.movImm(scratchC, uint64(h.Object))
				c.a.Load(scratchB, scratchC, c.enc.ObjectShape)
				c.cmpWord(scratchB, uint64(h.Shape))
				c.a.Jcc(amd64.CondNE, miss)
			}
		}
	}
	// Room: the table's length below its capacity. Where it has none, the
	// write's call of Go gives it room and adds the property (addRoom),
	// or else it misses, as for any other object.
	marked, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU32(scratchB, o, c.enc.ObjectPropsLen)
	c.a.LoadU32(scratchC, o, c.enc.ObjectPropsCap)
	c.a.Op(amd64.Cmp, scratchB, scratchC, true)
	if v.RoomCall() && v.RoomAdd(add) && c.enc.CallGo != 0 {
		full := c.a.NewLabel()
		c.a.Jcc(amd64.CondAE, full)
		c.addCold(amd64Cold{kind: amd64ColdAddRoom, l0: full, l1: done, l2: c.stubLabel(v.State, exitKind(v.Aux)), v: v, add: add})
	} else {
		c.a.Jcc(amd64.CondAE, miss)
	}
	// The collector not marking; while it marks, the pointers are stored
	// with Go's write barrier (addAlongMarking).
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.markingLoaded(scratchC)
	c.a.Jcc(amd64.CondNE, marked)
	c.addCold(amd64Cold{kind: amd64ColdAddAlongMarking, l0: marked, l1: done, v: v, add: add})
	// The length, then the shape, which has the key, then the value, at
	// the old length times a value's size, 16.
	if c.insideAdd(add) {
		// The place is the shape's to say: past From's properties, in the
		// object.
		c.a.OpImm(amd64.Add, scratchB, 1, true)
		c.a.Store32(o, c.enc.ObjectPropsLen, scratchB)
		c.storeImm(o, c.enc.ObjectShape, uint64(add.Next), scratchB)
		c.a.Lea(scratchC, o, c.enc.ObjectRoom+(add.Slot-1)*c.enc.ValueSize)
	} else {
		c.a.MovRR(scratchC, scratchB)
		c.a.OpImm(amd64.Add, scratchB, 1, true)
		c.a.Store32(o, c.enc.ObjectPropsLen, scratchB)
		c.storeImm(o, c.enc.ObjectShape, uint64(add.Next), scratchB)
		c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
		c.a.Load(scratchB, o, c.enc.ObjectProps)
		c.a.Op(amd64.Add, scratchC, scratchB, true)
	}
	// The pointer word first: making a lazy value's number word may use
	// xScratch1.
	c.a.MovQFromX(scratchB, xScratch1)
	c.a.Store(scratchC, c.enc.RefOffset, scratchB)
	c.a.Store(scratchC, c.enc.NumOffset, c.gpr(x, scratchA))
	c.a.Bind(done)
}

// addRoom is addAlong's addition, add, to an object that has no room for
// it, every other check made: Go gives the object room and adds the
// property (ssa.GoAddProp), whether or not the collector marks, and the
// code goes on past the write, the object of the next shape. The call's
// description says where Go reads its operands (goState) -- the receiver,
// the value, where the code keeps them, and the next shape, a constant,
// the key in the operation's index -- so that the call is the routine's
// jump and little more; one it cannot say, the code writes to the
// context's GoArgs itself, the value's pointer word from xScratch1. No
// reference live after the write was read from a property table, which
// Go moves (ssa's roomChecks). Where Go refuses, the code leaves at stub,
// the write's exit, nothing changed: the interpreter adds the property
// there, once.
func (c *compiler) addRoom(v *ssa.Value, add *ssa.PropertyAdd, stub amd64.Label) {
	recv := v.Args[0]
	if recv.Op == ssa.OpObjectOf {
		// The receiver as a value, whose pointer word is the object.
		recv = recv.Args[0]
	}
	st, written := c.goState(uint64(ssa.GoAddProp)|uint64(v.Key)<<abi.GoOpIndexShift, 0, v, []*ssa.Value{recv, v.Args[1], v.Args[1]})
	st.Args[2], written[2] = abi.GoCallArg{Kind: abi.GoArgConst, Word: uint64(add.Next)}, false
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	if written[1] {
		// The pointer word first: making a lazy value's number word may
		// use xScratch1.
		c.a.MovQFromX(scratchB, xScratch1)
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.RefOffset, scratchB)
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, c.gpr(v.Args[1], scratchA))
	}
	if written[0] {
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, c.gpr(v.Args[0], scratchC))
	}
	c.goCalling(st, &stub)
}

// addAlongMarking is addAlong's add while the collector marks, the table's
// length in scratchB, the value's pointer word in xScratch1: the length,
// then the shape and the value's pointer word with Go's write barrier
// (refStore), which keeps neither a scratch register nor xScratch1 -- the
// entry's address and the pointer word wait in the context's GoArgs,
// integers the collector does not read, the value kept by its source --
// then done.
func (c *compiler) addAlongMarking(v *ssa.Value, add *ssa.PropertyAdd, done amd64.Label) {
	x := v.Args[1]
	o := c.gpr(v.Args[0], scratchA)
	c.a.MovRR(scratchC, scratchB)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.Store32(o, c.enc.ObjectPropsLen, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.Load(scratchB, o, c.enc.ObjectProps)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.Store(regCtx, abi.OffGoArgs+c.enc.NumOffset, scratchC)
	c.a.MovQFromX(scratchB, xScratch1)
	c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchB)
	c.a.Lea(scratchA, o, c.enc.ObjectShape)
	c.movImm(scratchC, uint64(add.Next))
	c.refStore()
	// The number word, then the pointer word: making a lazy value's number
	// word may use xScratch1.
	c.a.Load(scratchC, regCtx, abi.OffGoArgs+c.enc.NumOffset)
	c.a.Store(scratchC, c.enc.NumOffset, c.gpr(x, scratchA))
	c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.NumOffset)
	c.a.OpImm(amd64.Add, scratchA, c.enc.RefOffset, true)
	c.a.Load(scratchC, regCtx, abi.OffGoArgs+c.enc.RefOffset)
	c.refStore()
	c.a.Jmp(done)
}

// property finds the property a property operation names and leaves the
// address of its value in scratchA. An object of the shape the site's cache
// knows has it at the cached index: the shape settles where it is and what
// it is. At a megamorphic site (ssa.Value's Megamorphic) any other ordinary
// object with a small table is searched for the key, as the VM's own small
// objects are, the entry plain data, and writable for a write, and a
// larger one looked for in the megamorphic cache (scan); at any other site
// it fails, as V8's map checks deoptimize, the interpreter making the
// operation and its cache learning the shape. It uses scratchB and
// scratchC.
// Its result is the displacement of the slot from scratchA.
func (c *compiler) property(v *ssa.Value, guard guardTo) int32 {
	if v.Holders() != nil || len(v.Cases()) != 0 {
		c.holder(v, guard)
		return 0
	}
	found := c.a.NewLabel()
	if v.Const.Bits != 0 {
		// The shape the site knows, inline, unless an earlier operation
		// checked it (ssa.Value's Known); any other, out of line.
		if !v.Known {
			scan := c.a.NewLabel()
			p := c.gpr(v.Args[0], scratchA)
			c.a.Load(scratchB, p, c.enc.ObjectShape)
			c.movImm(scratchA, v.Const.Bits)
			c.a.Op(amd64.Cmp, scratchB, scratchA, true)
			if !v.Megamorphic() {
				guard.jump(amd64.CondNE)
			} else {
				c.a.Jcc(amd64.CondNE, scan)
				gl, gf := encodeGuard(v, guard)
				c.addCold(amd64Cold{kind: amd64ColdPropScan, v: v, l0: scan, l1: found, l2: gl, flags: gf})
			}
		}
		p := c.gpr(v.Args[0], scratchA)
		// A write that compares another live cell needs the address.
		// Other monomorphic accesses carry the slot displacement.
		slot := !v.Megamorphic() && (v.Op == ssa.OpPropRead || v.Op == ssa.OpPropWrite && len(v.Args) == 2) || c.pairedCell(v) || c.tableCell(v)
		if c.insideDep(uintptr(v.Const.Bits)) {
			// In the object, whose shape says so.
			at := c.enc.ObjectRoom + int32(v.Index)*c.enc.ValueSize
			if c.pairedCell(v) || c.tableCell(v) {
				// What reads the cell knows its slot from the table's start.
				c.a.Lea(scratchA, p, c.enc.ObjectRoom)
				c.a.Bind(found)
				return int32(v.Index) * c.enc.ValueSize
			}
			if slot {
				if p != scratchA {
					c.a.MovRR(scratchA, p)
				}
				c.a.Bind(found)
				return at
			}
			c.a.Lea(scratchA, p, at)
			c.a.Bind(found)
			return 0
		}
		c.a.Load(scratchA, p, c.enc.ObjectProps)
		if slot {
			c.a.Bind(found)
			return int32(v.Index) * c.enc.ValueSize
		}
		if v.Index != 0 {
			c.a.OpImm(amd64.Add, scratchA, int32(v.Index)*c.enc.ValueSize, true)
		}
		c.a.Bind(found)
		return 0
	}
	if !v.Megamorphic() && !v.Scans() {
		// No shape the site knows, nor a megamorphic cache's: every
		// receiver fails -- a write's past the additions it tried.
		c.a.Op(amd64.Cmp, scratchB, scratchB, true)
		guard.jump(amd64.CondE)
		c.a.Bind(found)
		return 0
	}
	if c.looksForNames(v) {
		// A function's own name inline, the rest out of line.
		scan := c.a.NewLabel()
		c.ownName(v, guard, scan)
		gl, gf := encodeGuard(v, guard)
		c.addCold(amd64Cold{kind: amd64ColdPropScan, v: v, l0: scan, l1: found, l2: gl, i0: 1, flags: gf})
	} else {
		c.scan(v, guard, found, 0)
	}
	c.a.Bind(found)
	return 0
}

// looksForNames reports whether v's code looks for a function's own name
// (ownName).
func (c *core) looksForNames(v *ssa.Value) bool { return v.OwnNames() && c.enc.FuncName != 0 }

// ownName leaves in scratchA the address of the name of a function that
// answers it itself, for a site that has met one (ssa.PropertySite's
// OwnNames): one not made yet is the guard's failure, and Go makes it; an
// object that is no such function goes to other. It uses every scratch
// register.
func (c *compiler) ownName(v *ssa.Value, guard guardTo, other amd64.Label) {
	p := c.gpr(v.Args[0], scratchC)
	c.a.LoadU8(scratchB, p, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassFunction), false)
	c.a.Jcc(amd64.CondNE, other)
	c.objectData(scratchB, p, scratchA, c.enc.FuncData, guardLabel(c, other))
	c.a.LoadU8(scratchA, scratchB, c.enc.FuncOwnProps)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondNE, other)
	c.a.Load(scratchA, scratchB, c.enc.FuncName+c.enc.NumOffset)
	c.cmpWord(scratchA, c.enc.String)
	guard.jump(amd64.CondNE)
	c.a.Lea(scratchA, scratchB, c.enc.FuncName)
}

// scan searches an object's small table for the key a property operation
// names, as the VM's own small objects are searched, unrolled, and goes to
// found with the address of its value in scratchA; the entry must be plain
// data, and writable for a write. A read searches a function's too, whose
// prototype the VM's caches never learn (synthesized): RayTrace calls
// methods as Flog.RayTracer.Vector.prototype.subtract(...), and the read
// left native code at every call. A property the VM makes on demand, which
// the table may not hold yet, is not found, and Go reads it. Anything else
// fails.
//
// Too large to search, the megamorphic cache's (mega) -- at mega, if not
// 0, the site's probe -- and, for a read that has met more than its cases
// hold (ssa.Value's Megamorphic), not its own either: one that may yet
// learn a case leaves, to learn it.
//
// Before all of it, at a site that has met one, a function's own name
// (ownName).
func (c *compiler) scan(v *ssa.Value, guard guardTo, found, mega amd64.Label) {
	if c.looksForNames(v) {
		table := c.a.NewLabel()
		c.ownName(v, guard, table)
		c.a.Jmp(found)
		c.a.Bind(table)
	}
	c.scanTable(v, guard, found, mega)
}

// scanTable is scan past a function's own name.
func (c *compiler) scanTable(v *ssa.Value, guard guardTo, found, mega amd64.Label) {
	p := c.gpr(v.Args[0], scratchA)
	c.a.LoadU8(scratchB, p, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassObject), false)
	if v.Op == ssa.OpPropWrite {
		guard.jump(amd64.CondNE)
		if n := addsUnder(v); n != 0 && c.enc.Mega && v.Megamorphic() {
			// An addition, by its receiver's few properties: the
			// megamorphic cache's first, since the receiver's keys,
			// searched, have none of the name.
			table := c.a.NewLabel()
			c.a.LoadU32(scratchB, p, c.enc.ObjectPropsLen)
			c.a.OpImm(amd64.Cmp, scratchB, n, false)
			c.a.Jcc(amd64.CondAE, table)
			c.megaLook(v)
			c.a.Jcc(amd64.CondNE, found)
			c.a.Bind(table)
			p = c.gpr(v.Args[0], scratchA)
		}
	} else {
		object := c.a.NewLabel()
		c.a.Jcc(amd64.CondE, object)
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassFunction), false)
		guard.jump(amd64.CondNE)
		c.a.Bind(object)
	}
	c.a.LoadU32(scratchB, p, c.enc.ObjectPropsLen)
	c.a.OpImm(amd64.Cmp, scratchB, abi.MaxScan, true)
	if c.enc.Mega && mega == 0 && v.Megamorphic() {
		mega = c.a.NewLabel()
		gl, gf := encodeGuard(v, guard)
		c.addCold(amd64Cold{kind: amd64ColdHolderMega, v: v, l0: mega, l1: found, l2: gl, flags: gf})
	}
	if mega != 0 {
		// Too large to search: the megamorphic cache's (mega).
		c.a.Jcc(amd64.CondA, mega)
	} else {
		guard.jump(amd64.CondA)
	}
	// No properties, no shape -- but the megamorphic cache's, which names a
	// property its prototypes have or none has: a leaf's child, read of an
	// empty object; or a property a write adds, as to an object
	// Object.create has just made.
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	if mega != 0 && v.Megamorphic() {
		c.a.Jcc(amd64.CondE, mega)
	} else {
		guard.jump(amd64.CondE)
	}
	c.a.Load(scratchA, p, c.enc.ObjectShape)
	c.a.Load(scratchA, scratchA, c.enc.ShapeKeys)
	mask, want := int32(c.enc.PropNotData), int32(0)
	if v.Op == ssa.OpPropWrite {
		mask, want = int32(c.enc.PropNotWritable), int32(c.enc.PropWritable)
	}
	// A loop over the keys, those left in scratchB (> 0): the slow path's few
	// dozen bytes, where it had been unrolled into hundreds, at every site
	// -- a third of all the code made.
	loop, hit := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.LoadU32(scratchC, scratchA, c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchC, int32(v.Key), false)
	c.a.Jcc(amd64.CondE, hit)
	c.a.OpImm(amd64.Add, scratchA, c.enc.KeySize, true)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Jcc(amd64.CondNE, loop)
	if mega != 0 && v.Megamorphic() {
		// Not its own: a prototype's, which the megamorphic cache may
		// have, as V8's megamorphic loads look further rather than
		// deoptimize. Box2D's contacts, of seven classes, each read
		// IsSensor of their base class's prototype, and the read left
		// native code for the shapes past its cases. Or a write's
		// addition, which the cache may name too, as V8's megamorphic
		// stores take a transition the stub cache holds.
		c.a.Jmp(mega)
	} else {
		guard.jump(amd64.CondE)
	}
	c.a.Bind(hit)
	c.a.LoadU8(scratchC, scratchA, c.enc.PropertyFlags)
	c.a.OpImm(amd64.And, scratchC, mask, false)
	c.a.OpImm(amd64.Cmp, scratchC, want, false)
	guard.jump(amd64.CondNE)
	// The value at the key's position: the table's length less the keys
	// that were left, the one found among them.
	p = c.gpr(v.Args[0], scratchC)
	c.a.LoadU32(scratchC, p, c.enc.ObjectPropsLen)
	c.a.Op(amd64.Sub, scratchC, scratchB, true)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	p = c.gpr(v.Args[0], scratchA)
	c.a.Load(scratchA, p, c.enc.ObjectProps)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	c.a.Jmp(found)
}

// mega looks the property v names up in the megamorphic cache
// (abi.MegaCache) for the receiver's shape, by the probe the code's sites
// share (megaProbe), and goes to found with the address of its value in
// scratchA, or fails: Go fills the entry at the exit. A probe of its own
// at every site, unrolled, had been a few hundred bytes of each read's.
func (c *compiler) mega(v *ssa.Value, guard guardTo, found amd64.Label) {
	c.megaLook(v)
	guard.jump(amd64.CondE)
	c.a.Jmp(found)
}

// megaLook is mega's probe: the address of the value in scratchA, or 0, which
// the flags say.
func (c *compiler) megaLook(v *ssa.Value) {
	write := b2i(v.Op == ssa.OpPropWrite)
	if !c.probeUsed[write] {
		c.probe[write], c.probeUsed[write] = c.a.NewLabel(), true
		c.addCold(amd64Cold{kind: amd64ColdMegaProbe, i0: int32(write)})
	}
	back := c.a.NewLabel()
	c.a.StoreImm(regCtx, abi.OffProbeKey, int32(v.Key))
	c.a.StoreImm(regCtx, abi.OffProbeHash, int32(abi.MegaKeyHash(uint32(v.Key))))
	c.a.LeaLabel(scratchC, back)
	c.a.Store(regCtx, abi.OffProbeBack, scratchC)
	if p := c.gpr(v.Args[0], scratchA); p != scratchA {
		c.a.MovRR(scratchA, p)
	}
	c.a.Jmp(c.probe[write])
	c.a.Bind(back)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
}

// megaProbe is the probe of the megamorphic cache a function's sites share
// (mega), for a read or a write: the receiver in scratchA, the key and its
// hash's part in the context (abi.Context's ProbeKey, ProbeHash), it goes
// back (ProbeBack) with the address of the value in scratchA -- the
// receiver's own data property, plain, and writable for a write; or, for a
// read, a prototype's, along the entry's chain, each prototype the one it
// names with its shape, or none of them, the value undefined
// (abi.MegaAbsent); or, for a write, the property the entry adds, none of
// the prototypes having it (megaAdd) -- or 0. It uses every scratch
// register, xScratch2, and for a read xScratch1: a write's value's pointer
// word waits there.
func (c *compiler) megaProbe(write bool) {
	fail := c.a.NewLabel()
	c.a.MovQToX(xScratch2, scratchA)
	c.a.Load(scratchB, scratchA, c.enc.ObjectShape)
	// abi.MegaSet's hash, of the shape's number: an object of no shape
	// misses, as it does in Go.
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, fail)
	c.a.LoadU32(scratchC, scratchB, c.enc.ShapeNum)
	c.a.LoadU32(scratchA, regCtx, abi.OffProbeHash)
	c.a.Op(amd64.Xor, scratchC, scratchA, false)
	c.a.OpImm(amd64.And, scratchC, abi.MegaSets-1, false)
	c.a.ShiftImm(amd64.Shl, scratchC, abi.MegaSetShift, true)
	c.a.Load(scratchA, regCtx, abi.OffMega)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	// The set's ways, in turn.
	hit := c.a.NewLabel()
	for w := int32(0); w < abi.MegaWays; w++ {
		next := c.a.NewLabel()
		c.a.Load(scratchC, scratchA, w*abi.MegaSize+abi.OffMegaShape)
		c.a.Op(amd64.Cmp, scratchB, scratchC, true)
		c.a.Jcc(amd64.CondNE, next)
		c.a.LoadU32(scratchC, scratchA, w*abi.MegaSize+abi.OffMegaKey)
		c.a.CmpMem(scratchC, regCtx, abi.OffProbeKey, false)
		c.a.Jcc(amd64.CondNE, next)
		if w != 0 {
			c.a.OpImm(amd64.Add, scratchA, w*abi.MegaSize, true)
		}
		c.a.Jmp(hit)
		c.a.Bind(next)
	}
	c.a.Jmp(fail)
	c.a.Bind(hit)
	c.a.LoadU32(scratchC, scratchA, abi.OffMegaIndex)
	var add amd64.Label
	if write {
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		c.a.Jcc(amd64.CondNS, fail)
		if c.enc.ObjectPropsCap != 0 && c.enc.FlagExtensible != 0 && c.enc.ValueSize == 16 {
			// Writable and absent: an addition (abi.MegaEntry's Next).
			add = c.a.NewLabel()
			c.a.MovRR(scratchB, scratchC)
			c.a.OpImm(amd64.And, scratchB, abi.MegaAbsent, false)
			c.a.Jcc(amd64.CondNE, add)
		}
	} else {
		// A prototype's: the live chain, checked by shape from the
		// receiver's prototype on, the last the holder; or, absent, all of
		// them, the last's prototype none; or, with abi.MegaCell set, the
		// chain's validity cell (OffMegaChain) and the holder (OffMegaNext).
		own, cell, cellAbsent, loop, holder, absent, end := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
		c.a.MovQToX(xScratch1, scratchC)
		c.a.Load(scratchB, scratchA, abi.OffMegaChain)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondE, own)
		c.a.TestImm(scratchC, abi.MegaCell, false)
		c.a.Jcc(amd64.CondNE, cell)
		c.a.MovRR(scratchA, scratchB)
		c.a.MovQFromX(scratchB, xScratch2)
		c.loadProto(scratchB, scratchB)
		c.a.OpImm(amd64.Cmp, scratchC, abi.MegaAbsent, false)
		c.a.Jcc(amd64.CondAE, absent)
		c.a.Bind(loop)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondE, fail)
		c.a.Load(scratchC, scratchB, c.enc.ObjectShape)
		c.a.CmpMem(scratchC, scratchA, abi.OffLinkShape, true)
		c.a.Jcc(amd64.CondNE, fail)
		c.a.Load(scratchC, scratchA, abi.MegaLinkSize+abi.OffLinkShape)
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		c.a.Jcc(amd64.CondE, holder)
		c.a.OpImm(amd64.Add, scratchA, abi.MegaLinkSize, true)
		c.loadProto(scratchB, scratchB)
		c.a.Jmp(loop)
		c.a.Bind(holder)
		c.a.MovQFromX(scratchC, xScratch1)
		c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
		c.a.Load(scratchA, scratchB, c.enc.ObjectProps)
		c.a.Op(amd64.Add, scratchA, scratchC, true)
		c.a.JmpMem(regCtx, abi.OffProbeBack)
		c.a.Bind(absent)
		c.a.Load(scratchC, scratchA, abi.OffLinkShape)
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		c.a.Jcc(amd64.CondE, end)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondE, fail)
		c.a.CmpMem(scratchC, scratchB, c.enc.ObjectShape, true)
		c.a.Jcc(amd64.CondNE, fail)
		c.loadProto(scratchB, scratchB)
		c.a.OpImm(amd64.Add, scratchA, abi.MegaLinkSize, true)
		c.a.Jmp(absent)
		c.a.Bind(end)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondNE, fail)
		c.movImm(scratchA, c.enc.UndefinedCell)
		c.a.JmpMem(regCtx, abi.OffProbeBack)
		c.a.Bind(cell)
		c.a.LoadU8(scratchB, scratchB, c.enc.CellValid)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondE, fail)
		c.a.TestImm(scratchC, abi.MegaAbsent, false)
		c.a.Jcc(amd64.CondNE, cellAbsent)
		c.a.OpImm(amd64.And, scratchC, abi.MegaCell-1, false)
		c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
		c.a.Load(scratchA, scratchA, abi.OffMegaNext)
		c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
		c.a.Op(amd64.Add, scratchA, scratchC, true)
		c.a.JmpMem(regCtx, abi.OffProbeBack)
		c.a.Bind(cellAbsent)
		c.movImm(scratchA, c.enc.UndefinedCell)
		c.a.JmpMem(regCtx, abi.OffProbeBack)
		c.a.Bind(own)
		c.a.MovQFromX(scratchC, xScratch1)
	}
	c.a.OpImm(amd64.And, scratchC, abi.MegaWritable-1, false)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	c.a.JmpMem(regCtx, abi.OffProbeBack)
	if add != 0 {
		c.a.Bind(add)
		c.megaAdd(fail)
	}
	c.a.Bind(fail)
	c.movImm(scratchA, 0)
	c.a.JmpMem(regCtx, abi.OffProbeBack)
}

// megaAdd is megaProbe's addition, the entry's address in scratchA, the
// receiver in xScratch2 -- the entry's address waits in the context's
// GoArgs, an integer the collector does not read, xScratch1 holding the
// value's pointer word: where none of the receiver's prototypes has the
// key -- all of them of the shapes the entry names, the last's
// prototype none -- and the receiver is extensible, with
// room in its table, the property is added as addAlong adds one: the
// length one more, the shape the entry's Next, which has the key, and back
// with the address of the entry past the old length in scratchA, for the
// write to store the value at, as at any other it finds. While the
// collector marks, the shape is stored through Go's write barrier
// (refStore), which keeps no scratch register nor xScratch1: the value's
// address and its pointer word wait in GoArgs too. The write's store of the
// value has its own barrier.
// Anything else goes to fail, before it writes anything.
func (c *compiler) megaAdd(fail amd64.Label) {
	absent, end, marked := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, scratchA)
	c.a.Load(scratchA, scratchA, abi.OffMegaChain)
	c.a.MovQFromX(scratchB, xScratch2)
	c.loadProto(scratchB, scratchB)
	c.a.Bind(absent)
	c.a.Load(scratchC, scratchA, abi.OffLinkShape)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, end)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, fail)
	c.a.CmpMem(scratchC, scratchB, c.enc.ObjectShape, true)
	c.a.Jcc(amd64.CondNE, fail)
	c.loadProto(scratchB, scratchB)
	c.a.OpImm(amd64.Add, scratchA, abi.MegaLinkSize, true)
	c.a.Jmp(absent)
	c.a.Bind(end)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondNE, fail)
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchB, int32(c.enc.FlagExtensible), false)
	c.a.Jcc(amd64.CondE, fail)
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjectPropsLen)
	c.a.LoadU32(scratchC, scratchA, c.enc.ObjectPropsCap)
	c.a.Op(amd64.Cmp, scratchB, scratchC, true)
	c.a.Jcc(amd64.CondAE, fail)
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.markingLoaded(scratchC)
	c.a.Jcc(amd64.CondNE, marked)
	// The length, then the shape, then the entry's address: the old length
	// times a value's size, 16, past the table's start.
	c.a.MovRR(scratchC, scratchB)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.Store32(scratchA, c.enc.ObjectPropsLen, scratchB)
	c.a.Load(scratchB, regCtx, abi.OffGoArgs+c.enc.RefOffset)
	c.a.Load(scratchB, scratchB, abi.OffMegaNext)
	c.a.Store(scratchA, c.enc.ObjectShape, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	c.a.JmpMem(regCtx, abi.OffProbeBack)
	c.a.Bind(marked)
	c.a.MovRR(scratchC, scratchB)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.Store32(scratchA, c.enc.ObjectPropsLen, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchC, 4, true)
	c.a.Load(scratchB, scratchA, c.enc.ObjectProps)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.Store(regCtx, abi.OffGoArgs+c.enc.NumOffset, scratchC)
	c.a.MovQFromX(scratchB, xScratch1)
	c.a.Store(regCtx, abi.OffGoArgs+c.enc.ValueSize+c.enc.NumOffset, scratchB)
	c.a.Lea(scratchA, scratchA, c.enc.ObjectShape)
	c.a.Load(scratchC, regCtx, abi.OffGoArgs+c.enc.RefOffset)
	c.a.Load(scratchC, scratchC, abi.OffMegaNext)
	c.refStore()
	c.a.Load(scratchB, regCtx, abi.OffGoArgs+c.enc.ValueSize+c.enc.NumOffset)
	c.a.MovQToX(xScratch1, scratchB)
	c.a.Load(scratchA, regCtx, abi.OffGoArgs+c.enc.NumOffset)
	c.a.JmpMem(regCtx, abi.OffProbeBack)
}

// keyAt checks that the object in scratchA has a property at v's index
// (ssa.Value's Index), of v's key, leaving its shape's keys in scratchB for
// the attributes there. It uses scratchC.
func (c *compiler) keyAt(v *ssa.Value, guard guardTo) {
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjectPropsLen)
	c.a.OpImm(amd64.Cmp, scratchB, int32(v.Index), true)
	guard.jump(amd64.CondBE)
	c.a.Load(scratchB, scratchA, c.enc.ObjectShape)
	c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
	c.a.LoadU32(scratchC, scratchB, int32(v.Index)*c.enc.KeySize+c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchC, int32(v.Key), false)
	guard.jump(amd64.CondNE)
}

// stringBytes compares two strings of one length, in code units, by their
// bytes, as the VM does (String.Equals): their pointers are in xScratch1
// and scratchC, the length in scratchA. A rope, which Go flattens, and a
// string longer than abi.MaxEqualUnits exit; strings of different byte
// lengths differ. The loop borrows regLocals and regStack, as remainder
// does, and reloads them from the context before it leaves.
func (c *compiler) stringBytes(exit, yes, no amd64.Label) {
	// regLocals and regStack its byte registers, read back from the
	// context at its ends.
	c.frameOut()
	c.a.OpImm(amd64.Cmp, scratchA, abi.MaxEqualUnits, true)
	c.a.Jcc(amd64.CondA, exit)
	c.a.MovQFromX(scratchA, xScratch1)
	for _, s := range []amd64.Reg{scratchA, scratchC} {
		c.a.Load(scratchB, s, c.enc.StringLeft)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondNE, exit)
	}
	c.a.Load(scratchB, scratchC, c.enc.StringData+8)
	c.a.Load(scratchA, scratchA, c.enc.StringData+8)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	c.a.Jcc(amd64.CondNE, no)
	c.a.MovQFromX(scratchA, xScratch1)
	c.a.Load(scratchA, scratchA, c.enc.StringData)
	c.a.Load(scratchC, scratchC, c.enc.StringData)
	words, bytes, same, differ := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(words)
	c.a.OpImm(amd64.Cmp, scratchB, 8, true)
	c.a.Jcc(amd64.CondB, bytes)
	c.a.Load(regLocals, scratchA, 0)
	c.a.Load(regStack, scratchC, 0)
	c.a.Op(amd64.Cmp, regLocals, regStack, true)
	c.a.Jcc(amd64.CondNE, differ)
	c.a.OpImm(amd64.Add, scratchA, 8, true)
	c.a.OpImm(amd64.Add, scratchC, 8, true)
	c.a.OpImm(amd64.Sub, scratchB, 8, true)
	c.a.Jmp(words)
	c.a.Bind(bytes)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, same)
	c.a.LoadU8(regLocals, scratchA, 0)
	c.a.LoadU8(regStack, scratchC, 0)
	c.a.Op(amd64.Cmp, regLocals, regStack, false)
	c.a.Jcc(amd64.CondNE, differ)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Jmp(bytes)
	for _, l := range []struct{ at, to amd64.Label }{{same, yes}, {differ, no}} {
		c.a.Bind(l.at)
		c.a.Load(regLocals, regCtx, abi.OffLocals)
		c.a.Load(regStack, regCtx, abi.OffStack)
		c.a.Jmp(l.to)
	}
}

// keepSource leaves in scratchC where a tagged value came from, as an
// exit's record has it: its shadow; the source of the slot its origin is,
// if the value is that slot's reference at entry; or 0 for a primitive. It
// uses scratchA.
func (c *compiler) keepSource(x *ssa.Value) {
	switch o, static := c.origin.Of(x); {
	case isKeepCell(x.Shadow):
		k, _ := keepCellIndex(x.Shadow)
		c.a.Lea(scratchC, c.kvr(), c.keepDisp(k))
	case x.Shadow != nil:
		if r := c.gpr(x.Shadow, scratchC); r != scratchC {
			c.a.MovRR(scratchC, r)
		}
	case static && o >= 0:
		scalar, done := c.a.NewLabel(), c.a.NewLabel()
		c.isReference(x, c.gpr(x, scratchA), o, scalar)
		c.slotSource(o, scratchC)
		c.a.Jmp(done)
		c.a.Bind(scalar)
		c.movImm(scratchC, 0)
		c.a.Bind(done)
	default:
		c.movImm(scratchC, 0)
	}
}

// keepRef is a tagged value's pointer word, read where it came from
// (pointerWord), or 0 for a primitive's (ssa's OpKeepRef); read while the
// collector marks too, which only writes would need a barrier for.
func (c *compiler) keepRef(v *ssa.Value) {
	x := v.Args[0]
	c.pointerWord(x, c.gpr(x, scratchA))
	c.setG(v, scratchB)
}

// keep copies a value, its pointer word read before (keepRef), into the
// context's keep cell v.Index, and leaves the cell's address as v (ssa's
// OpKeep). The keeps a store makes are a run of values one after another
// (core's keepRuns), between which nothing could change the collector's
// phase: the run tests the write-barrier flag once, at its first keep, and
// while the collector marks goes to a copy of itself that stores each
// pointer word with Go's write barrier (refStore). A keep had moved its
// number word through an SSE register around its own test, and made its
// cell's address in three instructions: thirteen of them, where a store
// and a call keep four values or more.
func (c *compiler) keep(v *ssa.Value) {
	run := c.keepRun(v)
	if run&keepFirst != 0 {
		c.keepCold, c.keeping = c.a.NewLabel(), c.keeping[:0]
		c.movImm(scratchB, c.enc.WriteBarrier)
		c.a.TestMem8(scratchB, 0, 0xFF)
		c.a.Jcc(amd64.CondNE, c.keepCold)
	}
	c.keeping = append(c.keeping, v)
	c.keepStore(v, false)
	if run&keepLast != 0 {
		done := c.a.NewLabel()
		c.a.Bind(done)
		start := int32(len(c.coldKeeps))
		c.coldKeeps = append(c.coldKeeps, c.keeping...)
		c.addCold(amd64Cold{kind: amd64ColdKeep, l0: c.keepCold, l1: done, i0: start, i1: int32(len(c.keeping))})
	}
}

// keepStore is keep's for v: its value's number word, then its pointer
// word -- with Go's write barrier, if marking -- into its cell, and the
// cell's address as v.
func (c *compiler) keepStore(v *ssa.Value, marking bool) {
	at := c.keepDisp(v.Index)
	if len(v.Args) == 1 {
		// Its pointer word read here, where its ref had read it
		// (ssa's fuseKeepRefs): into scratchB, the number word after.
		x := v.Args[0]
		w := c.gpr(x, scratchA)
		ref := scratchC
		if !c.pairedCell(x.Shadow) {
			c.pointerWord(x, w)
			ref = scratchB
		}
		c.a.Store(c.kvr(), at+c.enc.NumOffset, w)
		if marking {
			if ref != scratchC {
				c.a.MovRR(scratchC, ref)
			}
			c.a.Lea(scratchA, c.kvr(), at+c.enc.RefOffset)
			c.refStore()
		} else {
			c.a.Store(c.kvr(), at+c.enc.RefOffset, ref)
		}
		c.cellAddr(v, at)
		return
	}
	c.a.Store(c.kvr(), at+c.enc.NumOffset, c.gpr(v.Args[0], scratchB))
	if marking {
		c.gprInto(v.Args[1], scratchC)
		c.a.Lea(scratchA, c.kvr(), at+c.enc.RefOffset)
		c.refStore()
	} else {
		c.a.Store(c.kvr(), at+c.enc.RefOffset, c.gpr(v.Args[1], scratchC))
	}
	c.cellAddr(v, at)
}

// cellAddr leaves the address of the keep cell at (keepDisp), a slot of
// the frame, as v: in one instruction, where it is in a register.
func (c *compiler) cellAddr(v *ssa.Value, at int32) {
	if _, ok := c.loc(v); !ok {
		return
	}
	d := c.gdst(v)
	c.a.Lea(d, c.kvr(), at)
	c.setG(v, d)
}

// bigUnbox is the BigInt a tagged value is (ssa's OpBigUnbox), one held in
// the value, which it guards: its number word's high bits the tag, and a
// source its pointer word is read from (keepSource), whose distance from
// ShortBigHigh is the BigInt's high bits.
func (c *compiler) bigUnbox(v *ssa.Value, guard guardTo) {
	x := v.Args[0]
	low := 64 - c.enc.ShortBigLowBits
	r := c.gpr(x, scratchB)
	c.a.MovRR(scratchA, r)
	c.a.ShiftImm(amd64.Shr, scratchA, c.enc.ShortBigLowBits, true)
	c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.ShortBigTag>>c.enc.ShortBigLowBits), true)
	guard.jump(amd64.CondNE)
	c.keepSource(x)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	guard.jump(amd64.CondE)
	c.a.Load(scratchA, scratchC, c.enc.RefOffset)
	c.movImm(scratchB, c.enc.ShortBigHigh)
	c.a.Op(amd64.Sub, scratchA, scratchB, true)
	c.a.ShiftImm(amd64.Shl, scratchA, c.enc.ShortBigLowBits, true)
	if r = c.gpr(x, scratchC); r != scratchC {
		c.a.MovRR(scratchC, r)
	}
	c.a.ShiftImm(amd64.Shl, scratchC, low, true)
	c.a.ShiftImm(amd64.Shr, scratchC, low, true)
	c.a.Op(amd64.Or, scratchA, scratchC, true)
	c.setG(v, scratchA)
}

// bigBox is an unboxed BigInt as a value (ssa's OpBigBox): its low bits and
// the tag its number word, which is v, and ShortBigHigh past its high bits
// its pointer word -- a Uint64's past the int64 range in the wide encoding
// (bigBoxWords) -- both written to the context's keep cell
// v.Index; while the collector marks, with Go's write barrier
// (valueStore), as keep writes one.
func (c *compiler) bigBox(v *ssa.Value) {
	viaGo, done := c.a.NewLabel(), c.a.NewLabel()
	at := c.keepDisp(v.Index)
	c.bigBoxWords(v)
	c.a.MovQToX(xScratch0, scratchA)
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.a.TestMem8(scratchB, 0, 0xFF)
	c.a.Jcc(amd64.CondNE, viaGo)
	c.a.Store(c.kvr(), at+c.enc.RefOffset, scratchC)
	c.a.Store(c.kvr(), at+c.enc.NumOffset, scratchA)
	c.a.Bind(done)
	c.setG(v, scratchA)
	c.cold = append(c.cold, func() {
		c.a.Bind(viaGo)
		c.a.Lea(scratchA, c.kvr(), at)
		c.valueStore(0)
		// The scratch registers are Go's across its write barrier.
		c.a.Load(scratchA, c.kvr(), at+c.enc.NumOffset)
		c.a.Jmp(done)
	})
}

// holder finds the property a read whose receiver's shape it knows names
// -- on a prototype, which it checks, or the receiver's own -- into
// scratchA, the address of its value; and, for a read that met objects of
// several shapes, as V8's polymorphic inline caches do, for whichever of
// them the receiver's is (ssa.PropertyCase). Any other shape fails.
func (c *compiler) holder(v *ssa.Value, guard guardTo) {
	var first ssa.HolderChain
	if v.Holders() != nil {
		first = *v.Holders()
	}
	if v.Known {
		// The receiver and each holder known to be of the shapes the read
		// names (ssa.Value's Known), which it compares none of: the last
		// holder's table.
		c.knownHolder(v, &first)
		return
	}
	// The cases: the value's own, then the rest it met (v.Cases), taken
	// in turn rather than listed anew, which allocated at every read.
	rest := v.Cases()
	ncases := 1 + len(rest)
	// At a megamorphic site (ssa.Value's Megamorphic), a receiver of a
	// shape not among the cases has its own table searched (scan), as V8's
	// megamorphic loads look further rather than deoptimize, and leaves
	// only if the property is not its own: RayTrace's IntersectionInfo,
	// given its properties in more orders than the cases hold, some on its
	// prototype, left its readers at every one. A receiver whose
	// prototypes are no longer the case's -- a method added to one, or
	// taken off -- is searched so too, rather than leave: the megamorphic
	// cache has the chain as it is now (mega). At any other site either
	// fails, as V8's map checks deoptimize: the interpreter makes the
	// operation, and its cache learns the shape.
	wide := v.Megamorphic()
	done, scan, mega := c.a.NewLabel(), c.a.NewLabel(), amd64.Label(0)
	stale := scan
	if wide && c.enc.Mega && v.Op != ssa.OpPropWrite {
		// Prototypes no longer the case's, the megamorphic cache's chain;
		// the receiver's own table, the case's shape says, has no key.
		mega = c.a.NewLabel()
		stale = mega
		gl, gf := encodeGuard(v, guard)
		c.addCold(amd64Cold{kind: amd64ColdHolderMega, v: v, l0: mega, l1: done, l2: gl, flags: gf})
	}
	if wide {
		gl, gf := encodeGuard(v, guard)
		c.addCold(amd64Cold{kind: amd64ColdHolderScan, v: v, l0: scan, l1: done, l2: mega, l3: gl, flags: gf})
	}
	miss := func(to amd64.Label) {
		if wide {
			c.a.Jcc(amd64.CondNE, to)
		} else {
			guard.jump(amd64.CondNE)
		}
	}
	for i := range ncases {
		k := ssa.PropertyCase{Shape: uintptr(v.Const.Bits), Index: int32(v.Index), Holders: first.Holders, More: first.More}
		if i > 0 {
			k = rest[i-1]
		}
		next := c.a.NewLabel()
		p := c.gpr(v.Args[0], scratchA)
		c.a.Load(scratchB, p, c.enc.ObjectShape)
		c.cmpWord(scratchB, uint64(k.Shape))
		if i == ncases-1 {
			miss(scan)
		} else {
			c.a.Jcc(amd64.CondNE, next)
		}
		if p != scratchA {
			c.a.MovRR(scratchA, p)
		}
		// The holders, the prototypes from the receiver's on: those a cache
		// holds, then those past them (More). A layout says its object's
		// prototype, and one a cache remembers is given a new identity for
		// a new prototype (the VM's setProto), so that the receiver's
		// layout says the first holder, and each holder's the next: only
		// the holders' layouts are compared, as the VM's propCache.holder
		// compares them, not each prototype read through its object's --
		// and none where the code depends on the chain's validity cell
		// (chainDep), which the VM invalidates before any of them changes:
		// the last holder's table is the property's. A megamorphic site
		// compares them still, to search where they changed.
		if !wide && c.chainDep(k.Holders[0]) {
			c.movImm(scratchA, uint64(chainLast(k.Holders, k.More).Object))
		}
		for j := 0; j < len(k.Holders)+len(k.More) && (wide || k.Holders[0].Cell == 0); j++ {
			var h ssa.Holder
			if j < len(k.Holders) {
				h = k.Holders[j]
			} else {
				h = k.More[j-len(k.Holders)]
			}
			if h.Object == 0 {
				break
			}
			c.movImm(scratchA, uint64(h.Object))
			c.a.Load(scratchB, scratchA, c.enc.ObjectShape)
			c.cmpWord(scratchB, uint64(h.Shape))
			miss(stale)
		}
		if k.Holders[0].Object == 0 && c.insideDep(k.Shape) {
			c.a.OpImm(amd64.Add, scratchA, c.enc.ObjectRoom+k.Index*c.enc.ValueSize, true)
		} else {
			c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
			c.a.OpImm(amd64.Add, scratchA, k.Index*c.enc.ValueSize, true)
		}
		if i < ncases-1 {
			c.a.Jmp(done)
			c.a.Bind(next)
		}
	}
	c.a.Bind(done)
}

// knownHolder is holder's for a read whose receiver and holders are known
// to be of the shapes it names: the address of the property's value in
// the last holder's table, into scratchA.
func (c *compiler) knownHolder(v *ssa.Value, h *ssa.HolderChain) {
	var last ssa.Holder
	for i := 0; ; i++ {
		x, ok := h.At(i)
		if !ok {
			break
		}
		last = x
	}
	c.movImm(scratchA, uint64(last.Object))
	c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
	c.a.OpImm(amd64.Add, scratchA, int32(v.Index)*c.enc.ValueSize, true)
}

// remainder is JavaScript's % of two integers, by integer division: both
// exact integers below 2**63 in magnitude, the divisor not zero. A zero
// remainder takes the dividend's sign, -0 included, as fmod's does; a
// divisor of -1 leaves exactly that without dividing, which could fault.
// Anything else Go computes as math.Mod does -- SSE has no remainder, and
// Go computes one in software -- called from here (ssa.GoMod), as V8's
// code calls its fmod, or, from code that cannot call Go, after an exit.
func (c *compiler) remainder(v *ssa.Value, guard guardTo) {
	if x := c.xmm(v.Args[0], xScratch0); x != xScratch0 {
		c.a.SSEOp(amd64.MovAPD, xScratch0, x)
	}
	if y := c.xmm(v.Args[1], xScratch1); y != xScratch1 {
		c.a.SSEOp(amd64.MovAPD, xScratch1, y)
	}
	zero, done := c.a.NewLabel(), c.a.NewLabel()
	if stub := c.mathStub(ssa.GoMod); stub != 0 {
		// Through the remainder's own routine (abi.GoStub), the operands in
		// the scratch registers the guards below leave as they are.
		slow := c.a.NewLabel()
		guard = guardLabel(c, slow)
		c.addCold(amd64Cold{kind: amd64ColdModStub, l0: slow, l1: done, op: stub})
	} else if c.enc.CallGo != 0 {
		// The operands' bits in the context's GoArgs, from the scratch
		// registers the guards below leave as they are.
		slow, stub := c.a.NewLabel(), c.stubLabel(v.State, exitKind(v.Aux))
		guard = guardLabel(c, slow)
		c.addCold(amd64Cold{kind: amd64ColdModGo, l0: slow, l1: done, l2: stub})
	}
	for _, p := range []struct {
		r amd64.Reg
		x amd64.XReg
	}{{scratchA, xScratch0}, {scratchC, xScratch1}} {
		c.a.Cvttsd2si(p.r, p.x)
		c.a.Cvtsi2sd(xScratch2, p.r, true)
		c.a.SSEOp(amd64.UcomiSD, xScratch2, p.x)
		guard.jump(amd64.CondNE)
		guard.jump(amd64.CondP)
	}
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	guard.jump(amd64.CondE)
	c.a.OpImm(amd64.Cmp, scratchC, -1, true)
	c.a.Jcc(amd64.CondE, zero)
	// IDIV takes RDX, the operands' base, kept in xScratch2 meanwhile.
	c.a.MovQToX(xScratch2, regStack)
	c.a.Cqo()
	c.a.Idiv(scratchC)
	c.a.MovRR(scratchB, regStack)
	c.a.MovQFromX(regStack, xScratch2)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, zero)
	c.a.Cvtsi2sd(xScratch0, scratchB, true)
	c.a.Jmp(done)
	c.a.Bind(zero)
	c.a.MovQFromX(scratchA, xScratch0)
	c.movImm(scratchB, 1<<63)
	c.a.Op(amd64.And, scratchA, scratchB, true)
	c.a.MovQToX(xScratch0, scratchA)
	c.a.Bind(done)
	c.setX(v, xScratch0)
}

// power is Math.pow(x, y) where its answer is exact (ssa.ExactPow): x*x
// for y 2; an integer x to an integer power from 0 to 64 by repeated
// squaring, its result at most 2**53. Anything else Go computes, called
// from here, or, from code that cannot call Go, fails the guard: Go makes
// the call.
//
// extremum is Math.max(x, y) or Math.min(x, y) (ssa.OpMaxF64,
// ssa.OpMinF64): NaN if either is -- the sum -- the larger or the smaller,
// and of equal operands, which are zeros of either sign or the same
// number, their bits and'ed for max (+0 if either is), or'ed for min.
func (c *compiler) extremum(v *ssa.Value) {
	if x := c.xmm(v.Args[0], xScratch0); x != xScratch0 {
		c.a.SSEOp(amd64.MovAPD, xScratch0, x)
	}
	y := c.xmm(v.Args[1], xScratch1)
	nan, differ, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.SSEOp(amd64.UcomiSD, xScratch0, y)
	c.a.Jcc(amd64.CondP, nan)
	c.a.Jcc(amd64.CondNE, differ)
	if v.Op == ssa.OpMaxF64 {
		c.a.SSEOp(amd64.AndPD, xScratch0, y)
	} else {
		c.a.SSEOp(amd64.OrPD, xScratch0, y)
	}
	c.a.Jmp(done)
	c.a.Bind(nan)
	c.a.SSEOp(amd64.AddSD, xScratch0, y)
	c.a.Jmp(done)
	c.a.Bind(differ)
	// x above y (CF and ZF clear) keeps x for max; below (CF), for min.
	if v.Op == ssa.OpMaxF64 {
		c.a.Jcc(amd64.CondA, done)
	} else {
		c.a.Jcc(amd64.CondB, done)
	}
	c.a.SSEOp(amd64.MovAPD, xScratch0, y)
	c.a.Bind(done)
	c.setX(v, xScratch0)
}

// round is Math.round(x) (ssa.OpRoundF64), as ssa.Round has it: the
// ceiling, less one if the ceiling less a half is above x -- computed
// again otherwise, which keeps its -0.
func (c *compiler) round(v *ssa.Value) {
	if x := c.xmm(v.Args[0], xScratch1); x != xScratch1 {
		c.a.SSEOp(amd64.MovAPD, xScratch1, x)
	}
	down, done := c.a.NewLabel(), c.a.NewLabel()
	c.roundSD(xScratch1, amd64.RoundCeil)
	c.movImm(scratchA, math.Float64bits(0.5))
	c.a.MovQToX(xScratch2, scratchA)
	c.a.SSEOp(amd64.SubSD, xScratch0, xScratch2)
	c.a.SSEOp(amd64.UcomiSD, xScratch0, xScratch1)
	c.a.Jcc(amd64.CondA, down)
	c.roundSD(xScratch1, amd64.RoundCeil)
	c.a.Jmp(done)
	c.a.Bind(down)
	c.a.SSEOp(amd64.SubSD, xScratch0, xScratch2)
	c.a.Bind(done)
	c.setX(v, xScratch0)
}

// sign is Math.sign(x) (ssa.OpSignF64): 1 above zero, -1 below, x itself
// for a zero or NaN.
func (c *compiler) sign(v *ssa.Value) {
	if x := c.xmm(v.Args[0], xScratch0); x != xScratch0 {
		c.a.SSEOp(amd64.MovAPD, xScratch0, x)
	}
	above, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.SSEOp(amd64.XorPD, xScratch2, xScratch2)
	c.a.SSEOp(amd64.UcomiSD, xScratch0, xScratch2)
	c.a.Jcc(amd64.CondP, done)
	c.a.Jcc(amd64.CondE, done)
	c.a.Jcc(amd64.CondA, above)
	c.movImm(scratchA, math.Float64bits(-1))
	c.a.MovQToX(xScratch0, scratchA)
	c.a.Jmp(done)
	c.a.Bind(above)
	c.movImm(scratchA, math.Float64bits(1))
	c.a.MovQToX(xScratch0, scratchA)
	c.a.Bind(done)
	c.setX(v, xScratch0)
}

// random is Math.random() (ssa.OpRandomF64), as V8's code takes it: the
// count of the runtime's cache, at Const, less one, and the number there.
// An empty cache has Go fill it (ssa.GoRandom), out of line, its next
// number Go's result.
func (c *compiler) random(v *ssa.Value) {
	fill, done := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchC, v.Const.Bits)
	c.a.Load(scratchA, scratchC, c.enc.RandomCount)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, fill)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.Store(scratchC, c.enc.RandomCount, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 3, true)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	c.a.LoadSD(xScratch0, scratchA, c.enc.RandomNumbers)
	c.a.Bind(done)
	c.setX(v, xScratch0)
	c.addCold(amd64Cold{kind: amd64ColdRandomFill, l0: fill, l1: done})
}

// mathCall has Go compute a Math function of numbers (ssa.OpMathCall), as
// V8's code calls its ieee754 functions: the operands' bits in the
// context's GoArgs and, for ssa.GoMath, which function in the second's
// number word; the result in the first's. Go refuses none.
func (c *compiler) mathCall(v *ssa.Value) {
	if stub := c.mathStub(ssa.GoOp(v.Index)); stub != 0 {
		// Through the function's own routine (abi.GoStub): the operands in
		// xScratch0 and xScratch1, the result in xScratch0.
		if x := c.xmm(v.Args[0], xScratch0); x != xScratch0 {
			c.a.SSEOp(amd64.MovAPD, xScratch0, x)
		}
		if len(v.Args) > 1 {
			if y := c.xmm(v.Args[1], xScratch1); y != xScratch1 {
				c.a.SSEOp(amd64.MovAPD, xScratch1, y)
			}
		}
		if ssa.GoOp(v.Index) == ssa.GoMath {
			c.movImm(scratchC, uint64(v.Aux))
		}
		c.mathStubLive(v, stub)
		c.setX(v, xScratch0)
		return
	}
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	for i, x := range v.Args {
		c.a.MovQFromX(scratchA, c.xmm(x, xScratch0))
		c.a.Store(regCtx, abi.OffGoArgs+int32(i)*size+c.enc.NumOffset, scratchA)
	}
	if ssa.GoOp(v.Index) == ssa.GoMath {
		c.storeImm(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, uint64(v.Aux), scratchA)
	}
	if c.enc.GoFast != 0 {
		// What lives across it saved (savesOf), not every register, and
		// through the VM's routine for calls of Go, as a call's: no
		// refusal, Go always answering.
		st, _ := c.goState(uint64(v.Index), 0, nil, nil)
		saves := c.savesOf(v)
		for _, sv := range saves {
			if sv.float {
				c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
			} else {
				c.spillStore(sv.slot, amd64.Reg(sv.reg))
			}
		}
		left := c.goLeave()
		back := c.a.NewLabel()
		c.frameOut()
		c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
		c.a.LeaLabel(scratchA, back)
		c.movImm(scratchB, c.enc.GoFast)
		c.a.JmpReg(scratchB)
		c.a.Bind(back)
		c.a.Load(regLocals, regCtx, abi.OffLocals)
		c.a.Load(regStack, regCtx, abi.OffStack)
		for _, sv := range saves {
			if sv.float {
				c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
			} else {
				c.spillLoad(amd64.Reg(sv.reg), sv.slot)
			}
		}
		c.goBack(left)
	} else {
		c.goSaving(uint64(v.Index), nil)
	}
	c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+c.enc.NumOffset)
	c.setX(v, xScratch0)
}

// mathStubLive calls Go's Math function for v, a Math function's call
// (ssa.OpMathCall), through the function's own routine, stub (abi.GoStub):
// its operands already in xScratch0 and xScratch1 -- and which function in
// scratchC, for ssa.GoMath -- what lives across v in registers saved and
// restored (savesOf), and a budget a loop counts in a register stored back
// around it, as goLive's. It jumps there with where to come back in
// scratchA; the result comes back in xScratch0. Go refuses none, so no
// description is made, and nothing is saved for a refusal (saved's cold).
func (c *compiler) mathStubLive(v *ssa.Value, stub uint64) {
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.frame != 0, sv.cold:
			// Read back from the frame's slot, which holds it; or read by
			// a refusal alone, which there is none of.
		case sv.float:
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		default:
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	left := c.goLeave()
	back := c.a.NewLabel()
	c.frameOut()
	c.a.LeaLabel(scratchA, back)
	c.movImm(scratchB, stub)
	c.a.JmpReg(scratchB)
	c.a.Bind(back)
	c.a.Load(regLocals, regCtx, abi.OffLocals)
	c.a.Load(regStack, regCtx, abi.OffStack)
	c.restoreSavesOf(v, false)
	c.goBack(left)
}

// mathStubSaving is mathStubLive for an operation that is no call to the
// allocation, which keeps what lives across it in registers it does not
// save (power's and remainder's calls of Go, out of line): every
// allocatable register saved and restored around the routine, by the
// routine the code's such calls share (stubSaving), as goSaving's are, but
// Go reached through stub with nothing else on the way. The operands are in
// xScratch0 and xScratch1, the result comes back in xScratch0.
func (c *compiler) mathStubSaving(stub uint64) {
	if !c.stubSavingUsed {
		c.stubSaving, c.stubSavingUsed = c.a.NewLabel(), true
	}
	left := c.goLeave()
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchA, back)
	c.a.Store(regCtx, abi.OffGoSite, scratchA)
	c.movImm(scratchB, stub)
	c.a.Jmp(c.stubSaving)
	c.a.Bind(back)
	c.goBack(left)
}

// power is Math.pow(x, y) where its answer is exact (ssa.ExactPow): x*x
// for y 2; an integer x to an integer power from 0 to 64 by repeated
// squaring, its result at most 2**53. Anything else Go computes, called
// from here (ssa.GoPow), or, from code that cannot call Go, fails the
// guard: Go makes the call.
func (c *compiler) power(v *ssa.Value, guard guardTo) {
	if x := c.xmm(v.Args[0], xScratch0); x != xScratch0 {
		c.a.SSEOp(amd64.MovAPD, xScratch0, x)
	}
	if y := c.xmm(v.Args[1], xScratch1); y != xScratch1 {
		c.a.SSEOp(amd64.MovAPD, xScratch1, y)
	}
	general, loop, skip, last, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchA, math.Float64bits(2))
	c.a.MovQToX(xScratch2, scratchA)
	c.a.SSEOp(amd64.UcomiSD, xScratch1, xScratch2)
	c.a.Jcc(amd64.CondP, general)
	c.a.Jcc(amd64.CondNE, general)
	c.a.SSEOp(amd64.MulSD, xScratch0, xScratch0)
	c.a.Jmp(done)
	c.a.Bind(general)
	if stub := c.mathStub(ssa.GoPow); stub != 0 {
		// What is not exact Go computes through pow's own routine
		// (abi.GoStub), as V8's code calls its ieee754 pow: the operands in
		// xScratch0 and xScratch1, read back from the context's GoArgs,
		// where they are kept from here -- the last guard below is past the
		// squarings, which overwrite x.
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.MovQFromX(scratchA, xScratch0)
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.NumOffset, scratchA)
		c.a.MovQFromX(scratchA, xScratch1)
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
		slow := c.a.NewLabel()
		guard = guardLabel(c, slow)
		c.addCold(amd64Cold{kind: amd64ColdPowStub, l0: slow, l1: done, op: stub})
	} else if c.enc.CallGo != 0 {
		// What is not exact Go computes (ssa.GoPow), as V8's code calls
		// its ieee754 pow: the operands' bits in the context's GoArgs.
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.MovQFromX(scratchA, xScratch0)
		c.a.Store(regCtx, abi.OffGoArgs+c.enc.NumOffset, scratchA)
		c.a.MovQFromX(scratchA, xScratch1)
		c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
		slow, stub := c.a.NewLabel(), c.stubLabel(v.State, exitKind(v.Aux))
		guard = guardLabel(c, slow)
		c.addCold(amd64Cold{kind: amd64ColdPowGo, l0: slow, l1: done, l2: stub})
	}
	// y an integer from 0 to 64 (unsigned, so none below), x an integer.
	for _, p := range []struct {
		r amd64.Reg
		x amd64.XReg
	}{{scratchC, xScratch1}, {scratchA, xScratch0}} {
		c.a.Cvttsd2si(p.r, p.x)
		c.a.Cvtsi2sd(xScratch2, p.r, true)
		c.a.SSEOp(amd64.UcomiSD, xScratch2, p.x)
		guard.jump(amd64.CondNE)
		guard.jump(amd64.CondP)
	}
	c.a.OpImm(amd64.Cmp, scratchC, 64, true)
	guard.jump(amd64.CondA)
	// The result in xScratch2, x's powers in xScratch0.
	c.movImm(scratchA, math.Float64bits(1))
	c.a.MovQToX(xScratch2, scratchA)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, last)
	c.a.Bind(loop)
	c.a.MovRR(scratchB, scratchC)
	c.a.OpImm(amd64.And, scratchB, 1, true)
	c.a.Jcc(amd64.CondE, skip)
	c.a.SSEOp(amd64.MulSD, xScratch2, xScratch0)
	c.a.Bind(skip)
	c.a.ShiftImm(amd64.Shr, scratchC, 1, true)
	c.a.Jcc(amd64.CondE, last)
	c.a.SSEOp(amd64.MulSD, xScratch0, xScratch0)
	c.a.Jmp(loop)
	c.a.Bind(last)
	// At most 2**53, its bits compared as an integer's, the sign cleared.
	c.a.MovQFromX(scratchA, xScratch2)
	c.movImm(scratchB, 1<<63-1)
	c.a.Op(amd64.And, scratchA, scratchB, true)
	c.cmpWord(scratchA, math.Float64bits(1<<53))
	guard.jump(amd64.CondA)
	c.a.SSEOp(amd64.MovAPD, xScratch0, xScratch2)
	c.a.Bind(done)
	c.setX(v, xScratch0)
}

// length is x.length: a string's, which it keeps rope or not, or an
// array's, the dense count or a sparse array's length when that is larger,
// as Object.arrayLength has it.
func (c *compiler) length(v *ssa.Value, guard guardTo) {
	a := v.Args[0]
	if a.Shadow == nil && c.origin.At(a) < 0 {
		c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
		return
	}
	array, have, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.cmpWord(c.gpr(a, scratchA), c.enc.String)
	c.a.Jcc(amd64.CondNE, array)
	c.knownReference(v, a, guard)
	c.a.Load(scratchC, scratchC, c.enc.StringLength)
	c.a.Jmp(have)
	c.a.Bind(array)
	c.reference(v, a, c.enc.Object, guard)
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectClass)
	if v.Index&ssa.LengthOfObject != 0 && v.IC != nil && len(v.IC.Cases) != 0 && c.enc.ObjectShape != 0 {
		notObj := c.a.NewLabel()
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassObject), false)
		c.a.Jcc(amd64.CondNE, notObj)
		c.shapeLengthCases(v, done, guard)
		c.a.Bind(notObj)
	}
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArray), false)
	typed := c.a.NewLabel()
	c.a.Jcc(amd64.CondNE, typed)
	gl, gf := encodeGuard(v, guard)
	c.addCold(amd64Cold{kind: amd64ColdLengthTyped, v: v, l0: typed, l1: have, l2: done, l3: gl, flags: gf})
	p := scratchA
	c.a.MovRR(p, scratchC)
	c.a.Load(scratchC, p, c.enc.ObjectElems+8)
	c.a.LoadU8(scratchB, p, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchB, int32(c.enc.FlagSparse), false)
	c.a.Jcc(amd64.CondE, have)
	c.a.LoadU32(scratchB, p, c.enc.ObjectArrayLen)
	c.a.Op(amd64.Cmp, scratchB, scratchC, true)
	c.a.Jcc(amd64.CondBE, have)
	c.a.MovRR(scratchC, scratchB)
	c.a.Bind(have)
	c.a.Cvtsi2sd(xScratch0, scratchC, true)
	c.a.Bind(done)
	c.setX(v, xScratch0)
}

// functionLength reads the length of the object in scratchC, its class in
// scratchB, where it is a function (ssa.LengthOfFunction): in scratchC, on
// to have, where the function answers it itself, or in xScratch0, on to
// done, where it is the first property of its table, a number. Another
// function's is the guard's failure; any other object goes on past it, as
// it was.
func (c *compiler) functionLength(have, done amd64.Label, guard guardTo) {
	made, other := c.a.NewLabel(), c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassFunction), false)
	c.a.Jcc(amd64.CondNE, other)
	c.objectData(scratchB, scratchC, scratchA, c.enc.FuncData, guard)
	c.a.LoadU8(scratchA, scratchB, c.enc.FuncOwnProps)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondNE, made)
	c.a.LoadS32(scratchC, scratchB, c.enc.FuncLength)
	c.a.Jmp(have)
	c.a.Bind(made)
	c.a.Load(scratchA, scratchC, c.enc.ObjectShape)
	c.a.Load(scratchA, scratchA, c.enc.ShapeKeys)
	c.a.LoadU32(scratchB, scratchA, c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.LengthKey), false)
	guard.jump(amd64.CondNE)
	c.a.LoadU8(scratchB, scratchA, c.enc.PropertyFlags)
	c.a.OpImm(amd64.And, scratchB, int32(c.enc.PropNotData), false)
	guard.jump(amd64.CondNE)
	c.a.Load(scratchB, scratchC, c.enc.ObjectProps)
	c.a.Load(scratchB, scratchB, c.enc.NumOffset)
	c.cmpWord(scratchB, abi.NumberLimit)
	guard.jump(amd64.CondAE)
	c.a.MovQToX(xScratch0, scratchB)
	c.a.Jmp(done)
	c.a.Bind(other)
}

// argumentsLength reads the length of the arguments object in scratchC,
// its class in scratchB (length): the number its shape, one of v's cases',
// has at the case's Index, in xScratch0, then on to done; any other
// object, or a length no number, is the guard's failure.
func (c *compiler) argumentsLength(v *ssa.Value, done amd64.Label, guard guardTo) {
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArguments), false)
	guard.jump(amd64.CondNE)
	c.shapeLengthCases(v, done, guard)
}

func (c *compiler) shapeLengthCases(v *ssa.Value, done amd64.Label, guard guardTo) {
	c.a.Load(scratchA, scratchC, c.enc.ObjectShape)
	cases := v.IC.Cases
	for i, cs := range cases {
		next := c.a.NewLabel()
		c.cmpWord(scratchA, uint64(cs.Shape))
		if i == len(cases)-1 {
			guard.jump(amd64.CondNE)
		} else {
			c.a.Jcc(amd64.CondNE, next)
		}
		c.a.Load(scratchB, scratchC, c.enc.ObjectProps)
		c.a.Load(scratchB, scratchB, int32(cs.Index)*c.enc.ValueSize+c.enc.NumOffset)
		c.cmpWord(scratchB, abi.NumberLimit)
		guard.jump(amd64.CondAE)
		c.a.MovQToX(xScratch0, scratchB)
		c.a.Jmp(done)
		c.a.Bind(next)
	}
}

// stringCode is charCodeAt called on a string: the callee must be the
// intrinsic and the index an integer below the string's length, and
// anything else exits; the code unit is a byte of an ASCII string's UTF-8,
// or one of the code units a string caches, or Go's (stringUnit).
func (c *compiler) stringCode(v *ssa.Value, guard guardTo) {
	if !c.reference(v, v.Args[0], c.enc.Object, guard) {
		return
	}
	c.a.Load(scratchB, regCtx, abi.OffCharCode+c.enc.RefOffset)
	c.a.Op(amd64.Cmp, scratchC, scratchB, true)
	guard.jump(amd64.CondNE)
	if !c.stringUnit(v, v.Args[1], v.Args[2], guard) {
		return
	}
	c.a.Cvtsi2sd(xScratch0, scratchA, true)
	c.setX(v, xScratch0)
}

// stringChar is s[i] (ssa.OpStringChar): the cell of the runtime's string
// of the code unit at the index, if it is below 256, into v's register;
// at an index past the string's end, the undefined cell where Go says
// nothing up String.prototype's chain has it (ssa.GoStringAbsent), out of
// line, as an array's element read past its end (OpElemCell). The out of
// line path is made only where the read is: where the operand can never be
// a string (reference), the code ends at the exit, its join never bound,
// and a path that went back to it had left Finish a jump to no place.
func (c *compiler) stringChar(v *ssa.Value, guard guardTo) {
	var past guardTo
	slow, done := amd64.Label(0), amd64.Label(0)
	absent := c.enc.CallGo != 0 && c.enc.UndefinedCell != 0
	if absent {
		slow, done = c.a.NewLabel(), c.a.NewLabel()
		past = guardLabel(c, slow)
	}
	if !c.stringUnitPast(v, v.Args[0], v.Args[1], guard, past) {
		return
	}
	if absent {
		c.addCold(amd64Cold{kind: amd64ColdStringAbsent, l0: slow, l1: done, l2: c.stubLabel(v.State, exitKind(v.Aux))})
	}
	c.charAddr(guard)
	if done != 0 {
		c.a.Bind(done)
	}
	c.setG(v, scratchA)
}

// substringChar is s.substring(i, j) or s.slice(i, j), j being i + 1,
// s.substr(i, j), j being 1, or s.charAt(i) (ssa.OpSubstringChar, its Aux
// SubstrLength, SubstrAt): the cell of the runtime's string of the code
// unit at i, below 256, of a string s (stringUnit), into v's register; 0 for
// anything else, which Go makes -- a negative i too, which slice and
// substr count from the end. It uses every scratch register, xScratch0
// and xScratch1.
func (c *compiler) substringChar(v *ssa.Value) {
	none, done := c.a.NewLabel(), c.a.NewLabel()
	fail := guardLabel(c, none)
	if v.Aux != ssa.SubstrAt {
		c.movImm(scratchA, math.Float64bits(1))
		c.a.MovQToX(xScratch1, scratchA)
		if v.Aux != ssa.SubstrLength {
			c.a.SSEOp(amd64.AddSD, xScratch1, c.xmm(v.Args[1], xScratch0))
		}
		c.a.SSEOp(amd64.UcomiSD, xScratch1, c.xmm(v.Args[2], xScratch0))
		fail.jump(amd64.CondNE)
		fail.jump(amd64.CondP)
	}
	if s := v.Args[0]; s.Shadow == nil && c.origin.At(s) < 0 {
		// A primitive, never a string's reference (reference, which would
		// leave where this has no state to leave with).
		c.a.Jmp(none)
	} else {
		c.stringUnit(v, s, v.Args[1], fail)
	}
	c.a.OpImm(amd64.Cmp, scratchA, 256, true)
	fail.jump(amd64.CondAE)
	c.a.Load(scratchB, regCtx, abi.OffCharStrings)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Jmp(done)
	c.a.Bind(none)
	c.movImm(scratchA, 0)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// stringKeyUnit reads the code unit of v's string, a flat one, at v's key,
// a number, for s.codePointAt(i) and s.at(i) (ssa.OpStringCodePointOr,
// OpStringAtOr): the index in scratchA -- below 0, where rel, counting from
// the string's end -- the address of its unit in scratchB and the unit in
// scratchA, and, where units, how many units are left from it in scratchC;
// anything else jumps to none. It uses every scratch register, xScratch0
// and xScratch1.
func (c *compiler) stringKeyUnit(v *ssa.Value, rel, units bool, none amd64.Label) {
	fail := guardLabel(c, none)
	s, key := v.Args[0], v.Args[1]
	if s.Shadow == nil && c.origin.At(s) < 0 {
		// A primitive, never a string's reference.
		c.a.Jmp(none)
		return
	}
	if key.Op == ssa.OpBoxF64 {
		// A number's own, unboxed.
		if k := c.xmm(key.Args[0], xScratch0); k != xScratch0 {
			c.a.SSEOp(amd64.MovAPD, xScratch0, k)
		}
	} else {
		var w amd64.Reg
		if remat(key) {
			c.materialize(key, scratchA)
			w = scratchA
		} else {
			w = c.gpr(key, scratchA)
		}
		c.cmpWord(w, abi.NumberLimit)
		fail.jump(amd64.CondAE)
		c.a.MovQToX(xScratch0, w)
	}
	c.reference(v, s, c.enc.String, fail)
	c.a.Load(scratchB, scratchC, c.enc.StringLeft)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondNE)
	// An integer: truncated and back, the key itself (NaN and anything past
	// 2**63 are not); -0 is 0.
	c.a.Cvttsd2si(scratchA, xScratch0)
	c.a.Cvtsi2sd(xScratch1, scratchA, true)
	c.a.SSEOp(amd64.UcomiSD, xScratch1, xScratch0)
	fail.jump(amd64.CondNE)
	fail.jump(amd64.CondP)
	c.a.Load(scratchB, scratchC, c.enc.StringLength)
	if rel {
		nonNegative := c.a.NewLabel()
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondNS, nonNegative)
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.a.Bind(nonNegative)
	}
	// Below the length, unsigned: an index still below 0 is past it.
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	fail.jump(amd64.CondAE)
	ascii, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU8(scratchB, scratchC, c.enc.StringASCII)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondNE, ascii)
	c.a.Load(scratchB, scratchC, c.enc.StringU16)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	direct := none
	if units {
		direct = c.a.NewLabel()
	}
	c.a.Jcc(amd64.CondE, direct)
	if units {
		c.a.Load(scratchC, scratchC, c.enc.StringLength)
		c.a.Op(amd64.Sub, scratchC, scratchA, true)
	}
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.LoadU16(scratchA, scratchB, 0)
	c.a.Jmp(done)
	c.a.Bind(ascii)
	c.a.Load(scratchB, scratchC, c.enc.StringData)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.LoadU8(scratchA, scratchB, 0)
	if units {
		one := c.a.NewLabel()
		c.addCold(amd64Cold{kind: amd64ColdThreeByteUnit, l0: direct, l1: one, l2: none})
		c.a.Bind(one)
		// Neither an ASCII nor a three-byte unit can begin a pair.
		c.movImm(scratchC, 1)
	}
	c.a.Bind(done)
}

// stringCodePointOr is s.codePointAt(i) (ssa.OpStringCodePointOr): the
// code point at i of a flat string s into v's register -- the unit there,
// or, a leading surrogate's with a trailing one after it, the pair's -- or
// -1 for anything else, which Go makes. It uses every scratch register,
// xScratch0 and xScratch1.
func (c *compiler) stringCodePointOr(v *ssa.Value) {
	none, unit, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.stringKeyUnit(v, false, true, none)
	// A pair: a leading surrogate, a unit after it, a trailing surrogate.
	c.a.OpImm(amd64.Cmp, scratchC, 1, true)
	c.a.Jcc(amd64.CondBE, unit)
	c.a.MovRR(scratchC, scratchA)
	c.a.OpImm(amd64.Sub, scratchC, 0xD800, false)
	c.a.OpImm(amd64.Cmp, scratchC, 0x400, false)
	c.a.Jcc(amd64.CondAE, unit)
	c.a.LoadU16(scratchB, scratchB, 2)
	c.a.OpImm(amd64.Sub, scratchB, 0xDC00, false)
	c.a.OpImm(amd64.Cmp, scratchB, 0x400, false)
	c.a.Jcc(amd64.CondAE, unit)
	c.a.ShiftImm(amd64.Shl, scratchC, 10, false)
	c.a.Op(amd64.Add, scratchC, scratchB, false)
	c.a.OpImm(amd64.Add, scratchC, 0x10000, false)
	c.a.MovRR(scratchA, scratchC)
	c.a.Bind(unit)
	c.a.Cvtsi2sd(xScratch0, scratchA, true)
	c.a.Jmp(done)
	c.a.Bind(none)
	c.movImm(scratchA, math.Float64bits(-1))
	c.a.MovQToX(xScratch0, scratchA)
	c.a.Bind(done)
	c.setX(v, xScratch0)
}

// stringAtOr is s.at(i) (ssa.OpStringAtOr): the cell of the runtime's
// string of the code unit at i -- below 0, counting from the end -- below
// 256, of a flat string s, into v's register; 0 for anything else, which
// Go makes. It uses every scratch register, xScratch0 and xScratch1.
func (c *compiler) stringAtOr(v *ssa.Value) {
	none, done := c.a.NewLabel(), c.a.NewLabel()
	c.stringKeyUnit(v, true, false, none)
	c.a.OpImm(amd64.Cmp, scratchA, 256, true)
	c.a.Jcc(amd64.CondAE, none)
	c.a.Load(scratchB, regCtx, abi.OffCharStrings)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, none)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Jmp(done)
	c.a.Bind(none)
	c.movImm(scratchA, 0)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// cursorCell is ssa.OpCursorCell into v's register: of a cursor, its
// state's iterator's cell (Index 0) where the state is not done, walks no
// array, is no for...in's and its next's pointer word is Const's, 0
// otherwise; or its next's cell (Index 1). It uses every scratch
// register.
func (c *compiler) cursorCell(v *ssa.Value) {
	x := v.Args[0]
	none, done := c.a.NewLabel(), c.a.NewLabel()
	c.pointerWord(x, c.gpr(x, scratchA))
	if v.Index == 1 {
		c.a.Lea(scratchA, scratchB, c.enc.IterState+c.enc.IterNext)
		c.setG(v, scratchA)
		return
	}
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, none)
	c.objectPart(scratchB, scratchB, scratchC, c.enc.ClassCursor, c.enc.IterState, guardLabel(c, none))
	c.a.LoadU8(scratchC, scratchB, c.enc.IterDone)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondNE, none)
	c.a.LoadU8(scratchC, scratchB, c.enc.IterForIn)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondNE, none)
	c.a.Load(scratchC, scratchB, c.enc.IterArr)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondNE, none)
	c.a.Load(scratchC, scratchB, c.enc.IterNext+c.enc.RefOffset)
	c.cmpWord(scratchC, v.Const.Bits)
	c.a.Jcc(amd64.CondNE, none)
	c.a.Lea(scratchA, scratchB, c.enc.IterIter)
	c.a.Jmp(done)
	c.a.Bind(none)
	c.movImm(scratchA, 0)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// typeofCell is typeof x's answer (ssa.OpTypeofCell): the cell of the
// runtime's string of x's type, in the table at v's Const -- undefined,
// object, boolean, number, string, symbol, bigint and function's, a value
// each -- into v's register, told by x's word as typeIs tells it, and by
// an object's flags and class; 0 for a proxy, which Go asks. It uses
// every scratch register.
func (c *compiler) typeofCell(v *ssa.Value) {
	a := v.Args[0]
	none, done := c.a.NewLabel(), c.a.NewLabel()
	var at [8]amd64.Label
	for i := range at {
		at[i] = c.a.NewLabel()
	}
	w := c.gpr(a, scratchB)
	c.cmpWord(w, abi.NumberLimit)
	c.a.Jcc(amd64.CondB, at[ssa.TypeofNumber])
	for _, k := range []struct {
		word uint64
		i    int
	}{{c.enc.String, ssa.TypeofString}, {c.enc.Undefined, ssa.TypeofUndefined}, {c.enc.Null, ssa.TypeofObject},
		{c.enc.True, ssa.TypeofBoolean}, {c.enc.False, ssa.TypeofBoolean}, {c.enc.Symbol, ssa.TypeofSymbol}} {
		c.cmpWord(w, k.word)
		c.a.Jcc(amd64.CondE, at[k.i])
	}
	object := c.a.NewLabel()
	c.cmpWord(w, c.enc.Object)
	c.a.Jcc(amd64.CondE, object)
	c.cmpWord(w, c.enc.HeapBigTag)
	c.a.Jcc(amd64.CondAE, at[ssa.TypeofBigInt])
	c.a.Jmp(none)
	c.a.Bind(object)
	if a.Shadow == nil && c.origin.At(a) < 0 {
		// A primitive, never an object's reference.
		c.a.Jmp(none)
	} else {
		fail := guardLabel(c, none)
		c.sourceRef(a, fail)
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		fail.jump(amd64.CondE)
		c.a.LoadU8(scratchA, scratchC, c.enc.ObjectFlags)
		c.a.OpImm(amd64.And, scratchA, int32(c.enc.FlagHTMLDDA), false)
		c.a.Jcc(amd64.CondNE, at[ssa.TypeofUndefined])
		c.a.LoadU8(scratchA, scratchC, c.enc.ObjectClass)
		c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.ClassFunction), false)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofFunction])
		c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.ClassProxy), false)
		c.a.Jcc(amd64.CondE, none)
		c.a.Jmp(at[ssa.TypeofObject])
	}
	for i, l := range at {
		c.a.Bind(l)
		c.movImm(scratchA, v.Const.Bits+uint64(i)*uint64(c.enc.ValueSize))
		c.a.Jmp(done)
	}
	c.a.Bind(none)
	c.movImm(scratchA, 0)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// numberIs is Number.isNaN(x), isFinite, isInteger or isSafeInteger
// (ssa.OpNumberIs, its Aux the predicate): false for x no number, and the
// predicate of a number, 0 or 1 into v's register. It uses every scratch
// register, xScratch0 and xScratch1.
func (c *compiler) numberIs(v *ssa.Value) {
	x := v.Args[0]
	no, done := c.a.NewLabel(), c.a.NewLabel()
	if x.Op == ssa.OpBoxF64 {
		if k := c.xmm(x.Args[0], xScratch0); k != xScratch0 {
			c.a.SSEOp(amd64.MovAPD, xScratch0, k)
		}
		c.a.MovQFromX(scratchA, xScratch0)
	} else {
		w := scratchA
		if remat(x) {
			c.materialize(x, scratchA)
		} else if w = c.gpr(x, scratchA); w != scratchA {
			c.a.MovRR(scratchA, w)
		}
		c.cmpWord(scratchA, abi.NumberLimit)
		c.a.Jcc(amd64.CondAE, no)
		c.a.MovQToX(xScratch0, scratchA)
	}
	switch v.Aux {
	case ssa.NumberIsNaN:
		c.a.SSEOp(amd64.UcomiSD, xScratch0, xScratch0)
		c.a.Setcc(amd64.CondP, scratchA)
	case ssa.NumberIsFinite:
		// x - x is 0 for a finite x, NaN for an infinity or NaN.
		c.a.SSEOp(amd64.MovAPD, xScratch1, xScratch0)
		c.a.SSEOp(amd64.SubSD, xScratch1, xScratch0)
		c.a.SSEOp(amd64.UcomiSD, xScratch1, xScratch1)
		c.a.Setcc(amd64.CondNP, scratchA)
	default:
		// |x|'s bits, which order as the magnitudes do: past 2**53 every
		// number is an integer -- a finite one, below the infinity's bits;
		// below, x is one where truncating it and back gives it.
		c.a.ShiftImm(amd64.Shl, scratchA, 1, true)
		c.a.ShiftImm(amd64.Shr, scratchA, 1, true)
		if v.Aux == ssa.NumberIsSafeInteger {
			c.movImm(scratchB, math.Float64bits(1<<53-1))
			c.a.Op(amd64.Cmp, scratchA, scratchB, true)
			c.a.Jcc(amd64.CondA, no)
		} else {
			small := c.a.NewLabel()
			c.movImm(scratchB, math.Float64bits(1<<53))
			c.a.Op(amd64.Cmp, scratchA, scratchB, true)
			c.a.Jcc(amd64.CondB, small)
			c.movImm(scratchB, math.Float64bits(math.Inf(1)))
			c.a.Op(amd64.Cmp, scratchA, scratchB, true)
			c.a.Setcc(amd64.CondB, scratchA)
			c.a.Jmp(done)
			c.a.Bind(small)
		}
		c.a.Cvttsd2si(scratchA, xScratch0)
		c.a.Cvtsi2sd(xScratch1, scratchA, true)
		c.a.SSEOp(amd64.UcomiSD, xScratch1, xScratch0)
		c.a.Setcc(amd64.CondE, scratchA)
	}
	c.a.Jmp(done)
	c.a.Bind(no)
	c.movImm(scratchA, 0)
	c.a.Bind(done)
	c.a.MovZX8(scratchA, scratchA)
	c.setG(v, scratchA)
}

// codeChar is String.fromCharCode(c) (ssa.OpCodeChar): the cell of the
// runtime's string of code unit c, an integer below 256, into v's
// register.
func (c *compiler) codeChar(v *ssa.Value, guard guardTo) {
	c.index(v.Args[0], guard)
	c.charCell(v, guard)
}

// codeCharOr is ssa.OpCodeCharOr: codeChar's cell into v's register, or 0
// for a code it has none for. It uses scratchA, scratchB, xScratch0 and
// xScratch1.
func (c *compiler) codeCharOr(v *ssa.Value) {
	none, done := c.a.NewLabel(), c.a.NewLabel()
	fail := guardLabel(c, none)
	c.index(v.Args[0], fail)
	c.charAddr(fail)
	c.a.Jmp(done)
	c.a.Bind(none)
	c.movImm(scratchA, 0)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// oddball is ssa.OpOddballF64: v's operand's number, an oddball's as
// ToNumber makes it -- NaN for undefined, 0 for null and false, 1 for true
// -- into xScratch0 and v's register; anything else fails. It uses
// scratchA.
func (c *compiler) oddball(v *ssa.Value, fail guardTo) {
	r := c.gpr(v.Args[0], scratchB)
	done, tagged, zero := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.MovRR(scratchA, r)
	c.a.ShiftImm(amd64.Shr, scratchA, 51, true)
	c.a.OpImm(amd64.Cmp, scratchA, 0x1FFF, false)
	c.a.Jcc(amd64.CondE, tagged)
	c.a.MovQToX(xScratch0, r)
	c.a.Jmp(done)
	c.a.Bind(tagged)
	for _, k := range []struct {
		word, bits uint64
	}{{c.enc.Undefined, 0x7FF8000000000000}, {c.enc.True, 0x3FF0000000000000}} {
		next := c.a.NewLabel()
		c.cmpWord(r, k.word)
		c.a.Jcc(amd64.CondNE, next)
		c.movImm(scratchA, k.bits)
		c.a.MovQToX(xScratch0, scratchA)
		c.a.Jmp(done)
		c.a.Bind(next)
	}
	c.cmpWord(r, c.enc.Null)
	c.a.Jcc(amd64.CondE, zero)
	c.cmpWord(r, c.enc.False)
	if v.Index == 1 && c.enc.CallGo != 0 && exitKind(v.Aux) == abi.ExitHost {
		// Anything else -- a string -- converted out of line: a string of
		// a few decimal digits natively (digits), any other by Go
		// (ssa.GoNumber); what it refuses leaves.
		slow := c.a.NewLabel()
		c.a.Jcc(amd64.CondNE, slow)
		c.addCold(amd64Cold{kind: amd64ColdNumberGo, l0: slow, l1: done, v: v})
	} else {
		fail.jump(amd64.CondNE)
	}
	c.a.Bind(zero)
	c.movImm(scratchA, 0)
	c.a.MovQToX(xScratch0, scratchA)
	c.a.Bind(done)
	c.setX(v, xScratch0)
}

// digits converts x, a value OpOddballF64 meets that is no number and no
// constant, to its number in xScratch0 where it is a flat string of one
// to maxDigits ASCII bytes, an optional sign and digits with at most one decimal point
// among them and a digit after it, which ToNumber reads as the number
// they spell, leading zeros and all; and jumps to other for anything
// else -- another string, a rope, a space, an exponent, an object
// -- which Go converts. The digits make an integer m below 10^15, and k
// after the point make the number m / 10^k, both exact doubles, whose
// quotient the division rounds correctly (Clinger's fast path). It reads
// the string where it is, as strictConst does: its pointer word from its
// source, its halves, its ASCII flag, its length and its bytes. The end of
// its bytes is kept in the context's SpillTemp, and where its point is in
// its second GoArgs's word, which a call of Go writes before it reads
// them. string_to_int's s | 0 had been a call of Go at every turn, three
// quarters of its time.
func (c *compiler) digits(x *ssa.Value, other amd64.Label) {
	if x.Shadow == nil && c.origin.At(x) < 0 {
		c.a.Jmp(other)
		return
	}
	dot := abi.OffGoArgs + int32(unsafe.Sizeof(abi.GoArg{}))
	c.cmpWord(c.gpr(x, scratchA), c.enc.String)
	c.a.Jcc(amd64.CondNE, other)
	c.sourceRef(x, guardLabel(c, other))
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, other)
	c.a.Load(scratchA, scratchC, c.enc.StringLeft)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondNE, other)
	c.a.LoadU8(scratchA, scratchC, c.enc.StringASCII)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondE, other)
	// One to maxDigits bytes: its length, less one, at most maxDigits-1
	// unsigned.
	c.a.Load(scratchA, scratchC, c.enc.StringLength)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.OpImm(amd64.Cmp, scratchA, maxDigits-1, true)
	c.a.Jcc(amd64.CondA, other)
	c.a.Load(scratchB, scratchC, c.enc.StringData)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 1, 1)
	c.a.Store(regCtx, abi.OffSpillTemp, scratchA)
	c.movImm(scratchA, 0)
	c.a.Store(regCtx, dot, scratchA)
	first := dot + int32(unsafe.Sizeof(abi.GoArg{}))
	c.a.LoadU8(scratchC, scratchB, 0)
	c.a.Store(regCtx, first, scratchC)
	digits, sign := c.a.NewLabel(), c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchC, '-', false)
	c.a.Jcc(amd64.CondE, sign)
	c.a.OpImm(amd64.Cmp, scratchC, '+', false)
	c.a.Jcc(amd64.CondNE, digits)
	c.a.Bind(sign)
	c.a.Lea(scratchB, scratchB, 1)
	c.a.CmpMem(scratchB, regCtx, abi.OffSpillTemp, true)
	c.a.Jcc(amd64.CondE, other)
	c.a.Bind(digits)
	loop, next, point := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.LoadU8(scratchC, scratchB, 0)
	c.a.OpImm(amd64.Sub, scratchC, '0', false)
	c.a.OpImm(amd64.Cmp, scratchC, 9, false)
	c.a.Jcc(amd64.CondA, point)
	// m = m*10 + d: m*5, then d + (m*5)*2.
	c.a.LeaIdx(scratchA, scratchA, scratchA, 4, 0)
	c.a.LeaIdx(scratchA, scratchC, scratchA, 2, 0)
	c.a.Bind(next)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.CmpMem(scratchB, regCtx, abi.OffSpillTemp, true)
	c.a.Jcc(amd64.CondB, loop)
	c.a.Cvtsi2sd(xScratch0, scratchA, true)
	// Past a point, k = the end less where the digits after it start, at
	// least one: m / 10^k.
	c.a.Load(scratchC, regCtx, dot)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	end := c.a.NewLabel()
	c.a.Jcc(amd64.CondE, end)
	c.a.Op(amd64.Sub, scratchB, scratchC, true)
	c.a.Jcc(amd64.CondE, other)
	c.movImm(scratchC, 1)
	tens := c.a.NewLabel()
	c.a.Bind(tens)
	c.a.LeaIdx(scratchC, scratchC, scratchC, 4, 0)
	c.a.Op(amd64.Add, scratchC, scratchC, true)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Jcc(amd64.CondNE, tens)
	c.a.Cvtsi2sd(xScratch1, scratchC, true)
	c.a.SSEOp(amd64.DivSD, xScratch0, xScratch1)
	c.a.Jmp(end)
	// Not a digit: the first point, where the digits after it start
	// recorded; anything else is Go's.
	c.a.Bind(point)
	c.a.OpImm(amd64.Cmp, scratchC, '.'-'0', false)
	c.a.Jcc(amd64.CondNE, other)
	c.a.Load(scratchC, regCtx, dot)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondNE, other)
	c.a.Lea(scratchC, scratchB, 1)
	c.a.Store(regCtx, dot, scratchC)
	c.a.Jmp(next)
	c.a.Bind(end)
	positive := c.a.NewLabel()
	c.a.Load(scratchC, regCtx, first)
	c.a.OpImm(amd64.Cmp, scratchC, '-', false)
	c.a.Jcc(amd64.CondNE, positive)
	c.movImm(scratchA, 1<<63)
	c.a.MovQToX(xScratch1, scratchA)
	c.a.SSEOp(amd64.XorPD, xScratch0, xScratch1)
	c.a.Bind(positive)
}

// With at most fifteen bytes the integer significand and the power of ten
// used as its divisor are both exactly representable in float64.
const maxDigits = 15

// freeze is ssa.OpFreeze: the building byte of the string v's operand is,
// if it is one and the byte is set, cleared; nothing else is touched. A read
// freezes whatever string a binding holds, and the empty string, which every
// runtime shares, is what most bindings start as: a byte stored regardless
// would bounce its cache line between them, as strFreeze says. It uses
// scratchA to scratchC.
func (c *compiler) freeze(v *ssa.Value) {
	x := v.Args[0]
	var w amd64.Reg
	if remat(x) {
		c.materialize(x, scratchA)
		w = scratchA
	} else {
		w = c.gpr(x, scratchA)
	}
	done := c.a.NewLabel()
	c.movImm(scratchB, c.enc.String)
	c.a.Op(amd64.Cmp, w, scratchB, true)
	c.a.Jcc(amd64.CondNE, done)
	c.pointerWord(x, w)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.LoadU8(scratchC, scratchB, c.enc.StringBuilding)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, done)
	c.movImm(scratchC, 0)
	c.a.Store8(scratchB, c.enc.StringBuilding, scratchC)
	c.a.Bind(done)
}

// forInDone is ssa.OpForInDone: the done byte of the for...in cursor v's
// operand is, if it is one, set, as the interpreter's iter_close sets it
// for a loop left early; nothing else is touched. A byte, no pointer: no
// barrier, whether the collector marks or not. It uses scratchA to
// scratchC.
func (c *compiler) forInDone(v *ssa.Value) {
	if c.enc.IterState == 0 {
		// An encoding with no cursors: the next loop makes its own.
		return
	}
	x := v.Args[0]
	var w amd64.Reg
	if remat(x) {
		c.materialize(x, scratchA)
		w = scratchA
	} else {
		w = c.gpr(x, scratchA)
	}
	done := c.a.NewLabel()
	c.cmpWord(w, c.enc.Object)
	c.a.Jcc(amd64.CondNE, done)
	c.pointerWord(x, w)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, done)
	c.objectPart(scratchB, scratchB, scratchC, c.enc.ClassCursor, c.enc.IterState, guardLabel(c, done))
	c.a.LoadU8(scratchC, scratchB, c.enc.IterForIn)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, done)
	c.a.MovImm(scratchA, 1)
	c.a.Store8(scratchB, c.enc.IterDone, scratchA)
	c.a.Bind(done)
}

// charCell is the cell of the runtime's string of the code unit in
// scratchA, below 256 (abi.Context.CharStrings), into v's register.
func (c *compiler) charCell(v *ssa.Value, guard guardTo) {
	c.charAddr(guard)
	c.setG(v, scratchA)
}

// charAddr is charCell's cell, in scratchA.
func (c *compiler) charAddr(guard guardTo) {
	c.a.OpImm(amd64.Cmp, scratchA, 256, true)
	guard.jump(amd64.CondAE)
	c.a.Load(scratchB, regCtx, abi.OffCharStrings)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	guard.jump(amd64.CondE)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
}

// stringUnit reads the code unit at index key of str, a string, into
// scratchA, failing for any other value or an index past its end, and
// reports whether the code goes on. The unit is a byte of a flat ASCII
// string's UTF-8 or one of the code units a flat string caches; of a rope,
// or of a string whose units are not made, Go reads it (stringUnitGo), or
// where the code cannot call Go, it fails. It uses scratchB and scratchC.
func (c *compiler) stringUnit(v, str, key *ssa.Value, guard guardTo) bool {
	return c.stringUnitPast(v, str, key, guard, guardTo{})
}

// stringUnitPast is stringUnit, an index past the string's end going to
// past, if not nil, the string in scratchC and the index in scratchA.
func (c *compiler) stringUnitPast(v, str, key *ssa.Value, guard, past guardTo) bool {
	if past.c == nil {
		past = guard
	}
	if !c.reference(v, str, c.enc.String, guard) {
		return false
	}
	c.index(key, guard)
	c.a.Load(scratchB, scratchC, c.enc.StringLength)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	past.jump(amd64.CondAE)
	units, done := c.a.NewLabel(), c.a.NewLabel()
	slow := guard
	if c.enc.CallGo != 0 {
		slow = c.stringUnitGo(done)
	}
	c.a.Load(scratchB, scratchC, c.enc.StringLeft)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	slow.jump(amd64.CondNE)
	c.a.LoadU8(scratchB, scratchC, c.enc.StringASCII)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, units)
	c.a.Load(scratchB, scratchC, c.enc.StringData)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.LoadU8(scratchA, scratchB, 0)
	c.a.Jmp(done)
	c.a.Bind(units)
	c.a.Load(scratchB, scratchC, c.enc.StringU16)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	direct := c.a.NewLabel()
	c.a.Jcc(amd64.CondE, direct)
	c.a.Op(amd64.Add, scratchA, scratchA, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.LoadU16(scratchA, scratchB, 0)
	fail, _ := slow.label()
	c.addCold(amd64Cold{kind: amd64ColdThreeByteUnit, l0: direct, l1: done, l2: fail})
	c.a.Bind(done)
	return true
}

// stringUnitGo is where stringUnit sends a string whose unit native code
// does not read -- a rope, or a flat string whose code units are not made
// -- out of line: a plain call of Go (ssa.GoCharCode), the string in
// scratchC and the index, below its length, in scratchA, which flattens
// the string or makes its units, as the interpreter's charCodeAt does, and
// gives back the unit, into scratchA, going on at done. It never refuses:
// how a string is held is no reason to leave the code, nor anything to
// learn from.
func (c *compiler) stringUnitGo(done amd64.Label) guardTo {
	slow := c.a.NewLabel()
	c.addCold(amd64Cold{kind: amd64ColdStringUnitGo, l0: slow, l1: done, i0: int32(c.budget)})
	return guardLabel(c, slow)
}

// index converts an element's key, a double, to an index in scratchA,
// failing unless it is an integer in [0, 2**32): truncation and back must
// give the key (NaN and anything past 2**63 do not), and the top half must
// be clear. Negative zero is index 0. A constant that is such an integer
// is the index itself (constIndex), with nothing to check. It uses scratchB
// and xScratch1.
func (c *compiler) index(key *ssa.Value, fail guardTo) {
	c.indexChecked(key, fail, true)
}

// indexBounded is index for callers that immediately compare the result
// unsigned against a dense array length (< 2^32): negative and >= 2^32
// integers fail that comparison without a separate high-word check. The
// comparison must be of all 64 bits: of the low 32 alone, an index of
// 2^32+5 would be element 5.
func (c *compiler) indexBounded(key *ssa.Value, fail guardTo) {
	c.indexChecked(key, fail, false)
}

// indexChecked puts key, an element access's key, in scratchA as a 64-bit
// integer, failing to fail where it is none; and, if checkHigh, where a
// double's is 2^32 or past (index). A negative key, and without checkHigh
// a large one, is left to the caller's unsigned 64-bit comparison with a
// length (indexBounded).
func (c *compiler) indexChecked(key *ssa.Value, fail guardTo, checkHigh bool) {
	if key.Type == ssa.Int32 {
		// An int32 (ssa's truncInts): an index unless negative.
		c.intIndex(key)
		return
	}
	if i, ok := constIndex(key); ok {
		c.movImm(scratchA, i)
		return
	}
	k := c.xmm(key, xScratch0)
	c.a.Cvttsd2si(scratchA, k)
	c.a.Cvtsi2sd(xScratch1, scratchA, true)
	c.a.SSEOp(amd64.UcomiSD, xScratch1, k)
	fail.jump(amd64.CondNE)
	fail.jump(amd64.CondP)
	if checkHigh {
		c.a.MovRR(scratchB, scratchA)
		c.a.ShiftImm(amd64.Shr, scratchB, 32, true)
		fail.jump(amd64.CondNE)
	}
}

// intIndex is index's for an int32 key: sign-extended into scratchA, so
// that a negative one is past any length, which the unsigned comparison
// with it after fails -- no test of its own.
func (c *compiler) intIndex(key *ssa.Value) {
	c.a.Movsxd(scratchA, c.gpr(key, scratchA))
}

// keyBits puts an element's key in scratchA as the double's bits Go reads
// it as: an int32 key (ssa's truncInts) converted. It uses xScratch0.
func (c *compiler) keyBits(key *ssa.Value) {
	if key.Type == ssa.Int32 {
		c.a.Cvtsi2sd(xScratch0, c.gpr(key, scratchA), false)
		c.a.MovQFromX(scratchA, xScratch0)
		return
	}
	c.a.MovQFromX(scratchA, c.xmm(key, xScratch0))
}

// element turns the index in scratchA into the address of an array's
// element there, in scratchA, and its number word, in scratchB, failing
// unless the element is present and holds a number. It uses scratchC.
func (c *compiler) element(array *ssa.Value, fail guardTo) {
	p := c.gpr(array, scratchC)
	c.a.Load(scratchB, p, c.enc.ObjectElems+8)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	fail.jump(amd64.CondAE)
	c.a.Load(scratchB, p, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchB, abi.NumberLimit)
	fail.jump(amd64.CondAE)
}

// indexedOf finds an array or a typed array (OpIndexedOf), into v's
// register: what an element read or written as a number takes, telling
// the two apart as it runs (typedElement).
func (c *compiler) indexedOf(v *ssa.Value, guard guardTo) {
	if !c.objectOf(v, guard) {
		return
	}
	if v.Known {
		c.setG(v, scratchC)
		return
	}
	ok := c.a.NewLabel()
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArray), false)
	c.a.Jcc(amd64.CondE, ok)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassTypedArray), false)
	guard.jump(amd64.CondNE)
	c.a.Bind(ok)
	c.setG(v, scratchC)
}

// typedArray jumps to typed unless the object array, from OpIndexedOf, is
// an Array. It uses scratchB.
func (c *compiler) typedArray(array *ssa.Value, typed amd64.Label) {
	c.a.LoadU8(scratchB, c.gpr(array, scratchB), c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArray), false)
	c.a.Jcc(amd64.CondNE, typed)
}

// arrayClass jumps to array if the object of an element read or write of
// a number compiled for a typed array's element type (ssa.TypedKindOf),
// from OpIndexedOf, is an Array, whose element it makes out of line. It
// uses scratchB.
func (c *compiler) arrayClass(of *ssa.Value, array amd64.Label) {
	c.a.LoadU8(scratchB, c.gpr(of, scratchB), c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArray), false)
	c.a.Jcc(amd64.CondE, array)
}

// typedClass fails unless the object array, from OpIndexedOf, is a typed
// array. It uses scratchB.
func (c *compiler) typedClass(array *ssa.Value, fail guardTo) {
	c.a.LoadU8(scratchB, c.gpr(array, scratchB), c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassTypedArray), false)
	fail.jump(amd64.CondNE)
}

// typedElement finds the element of the typed array array that key's
// number names, as V8's keyed access finds a JSTypedArray's: its view
// (abi.Encoding's TypedElems), which every typed array has, read from the
// object; the view's copy of where its elements are and how many checked
// to be current (typedView); the key an integer below that many, which a
// view detached or out of its buffer has none of: the element's address
// in scratchA, the first element's in scratchB, and the view's element
// type in scratchC -- for a store, with the byte after it, set where the
// bytes may not be written, which no type's case then matches. It uses
// every scratch register. array is an Array or a typed array
// (OpIndexedOf), which the caller has found is no Array. Once Go has made
// the view's copy anew, the code starts again at again, if not nil -- where
// the caller makes what it holds in scratch registers, as for typedSeen --
// and else at the first of typedElement's own instructions.
func (c *compiler) typedElement(array, key *ssa.Value, store bool, fail guardTo, again *amd64.Label) {
	if c.enc.TypedEpoch == 0 {
		// An encoding with no typed arrays.
		if to, ok := fail.label(); ok {
			c.a.Jmp(to)
		}
		return
	}
	stale := c.a.NewLabel()
	var retry amd64.Label
	if again != nil {
		retry = *again
	} else {
		retry = c.a.NewLabel()
		c.a.Bind(retry)
	}
	c.a.Load(scratchC, c.gpr(array, scratchC), c.enc.ObjectExt+c.enc.ObjectData+8)
	c.typedView(scratchC, scratchB, stale, fail)
	// The key an integer -- not NaN, which converts to 1<<63 -- below the
	// length, compared unsigned: a negative one is past it. An int32 key
	// is one if not negative.
	if i, ok := constIndex(key); ok {
		// A constant index, nothing to check (index's).
		c.movImm(scratchA, i)
	} else if key.Type == ssa.Int32 {
		c.intIndex(key)
	} else {
		k := c.xmm(key, xScratch0)
		c.a.Cvttsd2si(scratchA, k)
		c.a.Cvtsi2sd(xScratch1, scratchA, true)
		c.a.SSEOp(amd64.UcomiSD, xScratch1, k)
		fail.jump(amd64.CondNE)
		fail.jump(amd64.CondP)
	}
	c.a.CmpMem(scratchA, scratchC, c.enc.TypedLength, true)
	fail.jump(amd64.CondAE)
	c.a.Load(scratchB, scratchC, c.enc.TypedElems)
	if store {
		c.a.LoadU16(scratchC, scratchC, c.enc.TypedKind)
	} else {
		c.a.LoadU8(scratchC, scratchC, c.enc.TypedKind)
	}
	// The address of the element, which the element type's size scales:
	// its shift is the type's (elemShift), the shifted index added to the
	// first element's address, in scratchB, at each type's case.
	//
	// Out of line, stale, where the view's copy is not current: the typed
	// array stored in the first of the context's GoArgs, Go makes the
	// copy anew (ssa.GoTypedView), and the code goes back to retry, where
	// it reads the view again; what Go refuses goes to fail. Without
	// calls of Go there is no such path (typedView fails instead). fail's
	// label is taken here, as the item is added, not as it runs: the same
	// label, since a label's guard is fixed and a value's guard's stub
	// (stubLabel) was made and kept by the length check's jump above, in
	// the same budget loop.
	if c.enc.CallGo != 0 {
		var failLabel amd64.Label
		var hasFail uint8
		if to, ok := fail.label(); ok {
			failLabel, hasFail = to, 1
		}
		c.addCold(amd64Cold{kind: amd64ColdTypedStaleArray, l0: stale, l1: retry, l2: failLabel, flags: hasFail, i0: int32(c.budget), v: array})
	}
}

// typedView jumps to stale unless the typed array's view whose pointer is
// in view has its copy of where its elements are and how many as of the
// context's epoch (abi.Context's TypedEpoch): no buffer's bytes have moved
// or changed length since Go made it. Without calls of Go, which would
// make it anew, it fails instead. It uses t.
func (c *compiler) typedView(view, t amd64.Reg, stale amd64.Label, fail guardTo) {
	c.a.Load(t, regCtx, abi.OffTypedEpoch)
	c.a.Load(t, t, 0)
	c.a.CmpMem(t, view, c.enc.TypedEpoch, true)
	if c.enc.CallGo == 0 {
		fail.jump(amd64.CondNE)
		return
	}
	c.a.Jcc(amd64.CondNE, stale)
}

// typedKinds are the element types native code reads and writes, the most
// common in compiled code first, and their sizes' shifts.
var typedKinds = [...]struct {
	kind  int32
	shift uint8
}{
	{abi.ElemInt32, 2}, {abi.ElemUint8, 0}, {abi.ElemFloat64, 3}, {abi.ElemInt8, 0},
	{abi.ElemUint16, 1}, {abi.ElemInt16, 1}, {abi.ElemUint32, 2}, {abi.ElemFloat32, 2},
	{abi.ElemUint8Clamped, 0},
}

// typedShift is the shift of the size of kind, an element type native
// code makes (typedKinds).
func typedShift(kind int32) uint8 {
	for _, t := range typedKinds {
		if t.kind == kind {
			return t.shift
		}
	}
	panic(fmt.Sprintf("mir: no element type %d", kind))
}

// typedAt turns the index in scratchA into the address of the element of
// type kind whose view's first element is at scratchB.
func (c *compiler) typedAt(kind int32) {
	if shift := typedShift(kind); shift != 0 {
		c.a.ShiftImm(amd64.Shl, scratchA, shift, true)
	}
	c.a.Op(amd64.Add, scratchA, scratchB, true)
}

// typedSeen has v, an element read or write of a number whose site learns
// the element types of its typed arrays (ssa.TypedCellOf), learn the one in
// scratchC, which typedElement found, where the site's cell has no bit of
// it yet: Go sets the bit (ssa.GoTypedSeen), for the code to be compiled
// again for it, and the read or write starts again at again, every
// scratch register written. What it learned it skips at once after, the
// bit tested in the cell. It keeps scratchA, scratchB and scratchC, and
// uses xScratch1.
func (c *compiler) typedSeen(v *ssa.Value, again amd64.Label) {
	cell := ssa.TypedCellOf(v)
	if cell == 0 || c.enc.CallGo == 0 {
		return
	}
	known := c.a.NewLabel()
	c.a.MovQToX(xScratch1, scratchA)
	c.movImm(scratchA, uint64(cell))
	c.a.Load(scratchA, scratchA, c.enc.NumOffset)
	c.a.Bt(scratchA, scratchC)
	c.a.MovQFromX(scratchA, xScratch1)
	c.a.Jcc(amd64.CondB, known)
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, c.gpr(v.Args[0], scratchC))
	c.movImm(scratchA, uint64(cell))
	c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.RefOffset, scratchA)
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	c.goSaving(uint64(ssa.GoTypedSeen), &stub)
	c.a.Jmp(again)
	c.a.Bind(known)
}

// elemStore stores any value in an Array's element (OpElemStore), as
// propStore stores one in a property: the element there, a hole the array
// may take an element at, or one at its length where it has room
// (storeCell), the cells the store's checks name compared with its cell
// first -- before an append grows the length, which a check that exits
// would leave grown -- a pointer word written or overwritten with Go's
// write barrier while the collector marks (valueStore). What it does not
// store -- a typed array's element, past the dense elements -- Go stores
// (ssa.GoElemStore); where the store has checks, references live after it
// read from elements, only if none was read from the array's storage
// (storageFree), which Go's store could write over, or move as it grows
// the array: the store exits otherwise. It uses every scratch register and
// xScratch0 to xScratch2.
func (c *compiler) elemStore(v *ssa.Value) {
	x := v.Args[2]
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	slow, done := c.a.NewLabel(), c.a.NewLabel()
	checked := len(v.Args) > 3
	if c.enc.CallGo == 0 || checked && c.enc.ValueSize != 16 {
		slow = stub
	}
	fail := guardLabel(c, slow)
	typed := c.a.NewLabel()
	fresh := v.Index == ssa.StoreFresh && c.enc.ValueSize == 16
	// An object an OpArrayOf of ArrayOfArguments found is an Array or an
	// unmapped arguments object, never a typed array: storeCell stores
	// into the second's element there, and arrayGuards, which take an
	// Array alone, fail it anywhere else.
	noTyped := fresh || untyped(v)
	if !noTyped {
		c.typedArray(v.Args[0], typed)
	}
	// The value's pointer word, as propStore finds it, in xScratch2.
	noRef := x.Shadow == nil && c.origin.At(x) < 0
	if !noRef {
		var w amd64.Reg
		if remat(x) {
			c.materialize(x, scratchA)
			w = scratchA
		} else {
			w = c.gpr(x, scratchA)
		}
		number, have := c.a.NewLabel(), c.a.NewLabel()
		c.cmpWord(w, abi.NumberLimit)
		c.a.Jcc(amd64.CondB, number)
		c.pointerWord(x, w)
		c.a.Jmp(have)
		c.a.Bind(number)
		c.movImm(scratchB, 0)
		c.a.Bind(have)
		c.a.MovQToX(xScratch2, scratchB)
	}
	// The element's cell, in scratchA.
	c.indexBounded(v.Args[1], fail)
	found := c.a.NewLabel()
	if fresh {
		c.freshCell(v.Args[0], fail)
	} else {
		c.storeCell(v, stub, slow, found)
	}
	c.a.Bind(found)
	c.cellChecks(v.Args[3:], stub)
	scalar, viaGo := c.a.NewLabel(), c.a.NewLabel()
	if noRef {
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
		c.a.CmpMem(scratchC, scratchA, c.enc.RefOffset, true)
		c.a.Jcc(amd64.CondE, scalar)
	} else {
		c.a.MovQFromX(scratchC, xScratch2)
		c.a.Load(scratchB, scratchA, c.enc.RefOffset)
		c.a.Op(amd64.Or, scratchB, scratchC, true)
		c.a.Jcc(amd64.CondE, scalar)
	}
	// A pointer word written or overwritten: while the collector marks,
	// with Go's write barrier (valueStore).
	c.a.MovQToX(xScratch0, c.gpr(x, scratchB))
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.markingLoaded(scratchB)
	c.a.Jcc(amd64.CondNE, viaGo)
	c.a.Bind(scalar)
	c.a.Store(scratchA, c.enc.NumOffset, c.gpr(x, scratchB))
	c.a.Store(scratchA, c.enc.RefOffset, scratchC)
	c.a.Bind(done)
	if !noTyped {
		c.addCold(amd64Cold{kind: amd64ColdElemStoreTyped, l0: typed, l1: done, l2: slow, v: v})
	}
	c.addCold(amd64Cold{kind: amd64ColdValueStore, l0: viaGo, l1: done})
	if slow == stub {
		return
	}
	c.addCold(amd64Cold{kind: amd64ColdElemStoreSlow, l0: slow, l1: done, l2: stub, v: v})
}

// typedReadElem reads the element of type kind whose address is in
// scratchA into d, as a double. It uses scratchA.
func (c *compiler) typedReadElem(kind int32, d amd64.XReg) {
	switch kind {
	case abi.ElemInt8:
		c.a.LoadS8(scratchA, scratchA, 0)
	case abi.ElemUint8, abi.ElemUint8Clamped:
		c.a.LoadU8(scratchA, scratchA, 0)
	case abi.ElemInt16:
		c.a.LoadS16(scratchA, scratchA, 0)
	case abi.ElemUint16:
		c.a.LoadU16(scratchA, scratchA, 0)
	case abi.ElemInt32:
		c.a.LoadS32(scratchA, scratchA, 0)
	case abi.ElemUint32:
		c.a.LoadU32(scratchA, scratchA, 0)
	case abi.ElemFloat32:
		c.a.LoadSS(d, scratchA, 0)
		c.a.Cvtss2sd(d, d)
		return
	case abi.ElemFloat64:
		c.a.LoadSD(d, scratchA, 0)
		return
	}
	c.a.Cvtsi2sd(d, scratchA, true)
}

// typedReadGeneric is typedRead's read of any element type, after
// typedElement: the type learned (typedSeen), then, for each element
// type native code makes, a case of the type in scratchC -- the
// element's address into scratchA, the index shifted by the type's size
// and added to the first element's address in scratchB -- that reads it
// (typedReadElem) and goes on at done; another type goes to slow, where
// Go reads it (ssa.GoTypedRead), exiting to stub if it refuses. Without
// calls of Go, slow is the stub and nothing follows the cases.
func (c *compiler) typedReadGeneric(v *ssa.Value, done, slow, again, stub amd64.Label, d amd64.XReg) {
	c.typedSeen(v, again)
	for _, t := range typedKinds {
		next := c.a.NewLabel()
		c.a.OpImm(amd64.Cmp, scratchC, t.kind, false)
		c.a.Jcc(amd64.CondNE, next)
		if t.shift != 0 {
			c.a.ShiftImm(amd64.Shl, scratchA, t.shift, true)
		}
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.typedReadElem(t.kind, d)
		c.a.Jmp(done)
		c.a.Bind(next)
	}
	c.a.Jmp(slow)
	if c.enc.CallGo == 0 {
		return
	}
	c.a.Bind(slow)
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	c.a.Store(regCtx, abi.OffGoArgs+c.enc.RefOffset, c.gpr(v.Args[0], scratchC))
	c.keyBits(v.Args[1])
	c.a.Store(regCtx, abi.OffGoArgs+size+c.enc.NumOffset, scratchA)
	c.goSaving(uint64(ssa.GoTypedRead), &stub)
	c.a.LoadSD(d, regCtx, abi.OffGoArgs+c.enc.NumOffset)
	c.a.Jmp(done)
}

// typedRead reads a typed array's element (OpElemRead) into d -- xScratch0,
// or v's own register where nothing follows done but its uses -- then
// goes on at done; Go reads one native code does not (ssa.GoTypedRead),
// which, if it refuses, exits to v's state. A site compiled for one
// element type (ssa.TypedKindOf) reads it with no other's case, the type
// checked; any other type it reads as one that met none or several does,
// the type's case found, out of line if hot -- a read made where the code
// goes on, which falls through to done -- and after it otherwise.
func (c *compiler) typedRead(v *ssa.Value, done amd64.Label, hot bool, d amd64.XReg) {
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	slow := stub
	if c.enc.CallGo != 0 {
		slow = c.a.NewLabel()
	}
	again := c.a.NewLabel()
	c.a.Bind(again)
	c.typedElement(v.Args[0], v.Args[1], false, guardLabel(c, slow), &again)
	kind := ssa.TypedKindOf(v)
	if kind < 0 {
		c.typedReadGeneric(v, done, slow, again, stub, d)
		return
	}
	other := c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchC, kind, false)
	c.a.Jcc(amd64.CondNE, other)
	c.typedAt(kind)
	c.typedReadElem(kind, d)
	if hot {
		// The out-of-line cases read into xScratch0 (runCold).
		c.addCold(amd64Cold{kind: amd64ColdTypedReadGeneric, l0: other, l1: done, l2: slow, l3: again, l4: stub, v: v})
		return
	}
	c.a.Jmp(done)
	c.a.Bind(other)
	c.typedReadGeneric(v, done, slow, again, stub, d)
}

// typedWriteElem stores the double of typedWrite's value -- xScratch2 if
// inX2, else v's value operand -- in the element of type kind whose
// address is in scratchA, converted to the type. A Uint8Clamped element
// goes to slow where the encoding cannot round (abi.Encoding's Round);
// an integer element's conversion CVTTSD2SI cannot make fails. It uses
// scratchB, scratchC and xScratch1.
func (c *compiler) typedWriteElem(v *ssa.Value, kind int32, fail guardTo, slow amd64.Label, inX2 bool) {
	var x amd64.XReg
	if inX2 {
		x = xScratch2
	} else {
		x = c.xmm(v.Args[2], xScratch0)
	}
	switch kind {
	case abi.ElemFloat64:
		c.a.StoreSD(scratchA, 0, x)
	case abi.ElemFloat32:
		c.a.Cvtsd2ss(xScratch1, x)
		c.a.MovQFromX(scratchB, xScratch1)
		c.a.Store32(scratchA, 0, scratchB)
	case abi.ElemUint8Clamped:
		if !c.enc.Round {
			c.a.Jmp(slow)
			return
		}
		// Saturated, and rounded half to even: 0 for NaN and what is
		// not above 0, 255 for what is not below it.
		low, high, store := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
		c.a.SSEOp(amd64.XorPD, xScratch1, xScratch1)
		c.a.SSEOp(amd64.UcomiSD, x, xScratch1)
		c.a.Jcc(amd64.CondBE, low)
		c.movImm(scratchB, math.Float64bits(255))
		c.a.MovQToX(xScratch1, scratchB)
		c.a.SSEOp(amd64.UcomiSD, x, xScratch1)
		c.a.Jcc(amd64.CondAE, high)
		c.a.RoundSD(xScratch1, x, amd64.RoundNearest)
		c.a.Cvttsd2si(scratchB, xScratch1)
		c.a.Jmp(store)
		c.a.Bind(low)
		c.a.Op(amd64.Xor, scratchB, scratchB, false)
		c.a.Jmp(store)
		c.a.Bind(high)
		c.movImm(scratchB, 255)
		c.a.Bind(store)
		c.a.Store8(scratchA, 0, scratchB)
	default:
		// ToInt32's bits, whose low ones each integer type keeps:
		// CVTTSD2SI's where |x| < 2**63, Go's beyond, and for NaN and
		// the infinities.
		c.a.Cvttsd2si(scratchB, x)
		c.movImm(scratchC, 1<<63)
		c.a.Op(amd64.Cmp, scratchB, scratchC, true)
		fail.jump(amd64.CondE)
		switch kind {
		case abi.ElemInt8, abi.ElemUint8:
			c.a.Store8(scratchA, 0, scratchB)
		case abi.ElemInt16, abi.ElemUint16:
			c.a.Store16(scratchA, 0, scratchB)
		default:
			c.a.Store32(scratchA, 0, scratchB)
		}
	}
}

// typedWriteGeneric is typedWrite's store of any element type, after
// typedElement, as typedReadGeneric reads one: the type learned
// (typedSeen), then a case of each type native code makes, which stores
// the value (typedWriteElem) and goes on at done; another type goes to
// slow.
func (c *compiler) typedWriteGeneric(v *ssa.Value, done, slow, again amd64.Label, inX2 bool) {
	fail := guardLabel(c, slow)
	c.typedSeen(v, again)
	for _, t := range typedKinds {
		next := c.a.NewLabel()
		c.a.OpImm(amd64.Cmp, scratchC, t.kind, false)
		c.a.Jcc(amd64.CondNE, next)
		if t.shift != 0 {
			c.a.ShiftImm(amd64.Shl, scratchA, t.shift, true)
		}
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.typedWriteElem(v, t.kind, fail, slow, inX2)
		c.a.Jmp(done)
		c.a.Bind(next)
	}
	c.a.Jmp(slow)
}

// typedWrite stores a number in a typed array's element (OpElemWrite),
// converted to its type, then goes on at done; what it does not store --
// a conversion it does not make, a view it does not find in its buffer --
// goes to slow. The value, a double, is in xScratch2 if inX2, else where
// xmm finds v's value operand; again is where the store may start again,
// which it does once it has learned an element type (typedSeen): where
// inX2, the caller makes xScratch2 again there. A site compiled for one
// element type stores it as typedRead reads one: inline if hot, falling
// through to done.
func (c *compiler) typedWrite(v *ssa.Value, done, slow, again amd64.Label, inX2, hot bool) {
	fail := guardLabel(c, slow)
	c.typedElement(v.Args[0], v.Args[1], true, fail, &again)
	kind := ssa.TypedKindOf(v)
	if kind < 0 {
		c.typedWriteGeneric(v, done, slow, again, inX2)
		return
	}
	other := c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchC, kind, false)
	c.a.Jcc(amd64.CondNE, other)
	c.typedAt(kind)
	c.typedWriteElem(v, kind, fail, slow, inX2)
	if hot {
		var flags uint8
		if inX2 {
			flags = 1
		}
		c.addCold(amd64Cold{kind: amd64ColdTypedWriteGeneric, l0: other, l1: done, l2: slow, l3: again, flags: flags, v: v})
		return
	}
	c.a.Jmp(done)
	c.a.Bind(other)
	c.typedWriteGeneric(v, done, slow, again, inX2)
}

// elementCell turns the index in scratchA into the address of an array's
// element there, in scratchA, failing unless it is within the dense
// elements and not a hole (whose word is the uninitialized marker's). It
// uses scratchB and scratchC.
func (c *compiler) elementCell(array *ssa.Value, fail guardTo) {
	p := c.gpr(array, scratchC)
	c.a.Load(scratchB, p, c.enc.ObjectElems+8)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	fail.jump(amd64.CondAE)
	c.a.Load(scratchB, p, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchB, c.enc.Uninitialized)
	fail.jump(amd64.CondE)
}

// cellChecks has a store of the cell in scratchA go to stub where one of
// checks, the references live after it (ssa's storeChecks), was read from
// that cell, which holds its pointer word -- unless it holds none, a
// primitive's. It keeps scratchA, and uses scratchB.
func (c *compiler) cellChecks(checks []*ssa.Value, stub amd64.Label) {
	for _, s := range checks {
		other := c.a.NewLabel()
		c.a.Op(amd64.Cmp, c.gpr(s, scratchB), scratchA, true)
		c.a.Jcc(amd64.CondNE, other)
		c.a.Load(scratchB, scratchA, c.enc.RefOffset)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondNE, stub)
		c.a.Bind(other)
	}
}

// storageFree has a store with checks (ssa's storeChecks), which Go is
// to make, go to stub unless no reference live after it, its checks,
// points into array's storage -- its elements' cells, up to its capacity --
// which Go's store may write over, or move as it grows the array; any
// other cell, another array's, an object's property's, Go's store leaves
// as it is. A typed array has no cells. It uses scratchA, scratchB and
// scratchC.
func (c *compiler) storageFree(array *ssa.Value, checks []*ssa.Value, stub amd64.Label) {
	if len(checks) == 0 {
		return
	}
	free := c.a.NewLabel()
	p := c.gpr(array, scratchC)
	if !argumentsOf(array) {
		// An unmapped arguments object's elements are cells as an
		// Array's are.
		c.a.LoadU8(scratchA, p, c.enc.ObjectClass)
		c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.ClassArray), false)
		c.a.Jcc(amd64.CondNE, free)
	}
	c.a.Load(scratchA, p, c.enc.ObjectElems)
	c.a.Load(scratchB, p, c.enc.ObjectElems+16)
	c.a.ShiftImm(amd64.Shl, scratchB, 4, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	for _, s := range checks {
		next := c.a.NewLabel()
		r := c.gpr(s, scratchC)
		c.a.Op(amd64.Cmp, r, scratchA, true)
		c.a.Jcc(amd64.CondB, next)
		c.a.Op(amd64.Cmp, r, scratchB, true)
		c.a.Jcc(amd64.CondB, stub)
		c.a.Bind(next)
	}
	c.a.Bind(free)
}

// storeCell is elementCell for a store of any value (elemStore): a hole
// is stored into as well, as V8's code stores into a holey array's, where
// the array may take an element it has none of (arrayGuards), the cell's
// address in scratchA at found. A hole has no pointer word: the store's
// barrier is the value's alone. Holes had each been a call of Go
// (ssa.GoElemStore): AWFY's Storage fills new Array(4) with its trees,
// 5.5 million such stores a run, Havlak 3.6 million. So, where appends, is
// a store at the array's length where it has room, as appendingCall
// appends a number: the length one more, the cell the one past the old
// last element -- whatever an earlier element there left in it, which the
// store's barrier overwrites as Go's append would. A store with checks
// makes them on the cell before the length grows (cellChecks), going to
// stub at one that fails: one exiting after had left it grown, and such a
// store had not appended, its every append leaving native code --
// Typescript's getParameterList filling result, [] at first, with
// result[result.length] = parameterSymbol, a parameter it read from
// args.members live past the store, at each parameter. v is the store,
// its array v.Args[0] and its checks v.Args[3:]; a cell it does not find
// goes to slow.
func (c *compiler) storeCell(v *ssa.Value, stub, slow, found amd64.Label) {
	array := v.Args[0]
	fail := guardLabel(c, slow)
	// Elements an array literal's arrays share (FlagShared) are written
	// by none of them: Go gives the array a copy of its own first.
	c.a.TestMem8(c.gpr(array, scratchC), c.enc.ObjectFlags, c.enc.FlagShared)
	fail.jump(amd64.CondNE)
	protos := c.f.ArrayProtos
	if protos[0].Object == 0 || c.enc.ValueSize != 16 {
		c.elementCell(array, fail)
		return
	}
	p := c.gpr(array, scratchC)
	c.a.Load(scratchB, p, c.enc.ObjectElems+8)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	end := c.a.NewLabel()
	c.a.Jcc(amd64.CondAE, end)
	c.addCold(amd64Cold{kind: amd64ColdStoreCellEnd, l0: end, l1: found, l2: slow, l3: stub, v: v})
	c.a.Load(scratchB, p, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, scratchA, c.enc.NumOffset)
	c.cmpWord(scratchB, c.enc.Uninitialized)
	hole := c.a.NewLabel()
	c.a.Jcc(amd64.CondE, hole)
	c.addCold(amd64Cold{kind: amd64ColdStoreCellHole, l0: hole, l1: found, l2: slow, v: v})
}

// freshCell is storeCell for a store into an array a loop made
// (ssa.StoreFresh), the index in scratchA: at the length, where the array
// has room, the length one more and the cell the one past the old last
// element, in scratchA; anything else fails. Nothing else is checked: the
// array is an Array no code but the loop's has, and the element is defined
// there whatever its prototypes hold.
func (c *compiler) freshCell(array *ssa.Value, fail guardTo) {
	p := c.gpr(array, scratchC)
	c.a.Load(scratchB, p, c.enc.ObjectElems+8)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchB, p, c.enc.ObjectElems+16)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	fail.jump(amd64.CondAE)
	c.a.MovRR(scratchB, scratchA)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.Store(p, c.enc.ObjectElems+8, scratchB)
	c.a.Load(scratchB, p, c.enc.ObjectElems)
	c.a.ShiftImm(amd64.Shl, scratchA, 4, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
}

// guardFor is a guard of v's for code that may keep it: a jump to the stub
// that exits to v's state.
func (c *compiler) guardFor(v *ssa.Value) guardTo { return guardTo{c: c, v: v} }

// iterClosed is OpIterClosed: the cursor's state, done, or an array's
// walked in place while its chain's validity cell is valid. What it finds
// open, with Index 1, Go closes where that runs no script
// (ssa.GoIterClose), out of line, native code going on after it; what Go
// refuses, and anything else, leaves.
func (c *compiler) iterClosed(v *ssa.Value, guard guardTo) {
	x, ok := v.Args[0], c.a.NewLabel()
	if c.enc.IterState == 0 {
		c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
		return
	}
	closed := noLabel
	if v.Index == 1 && c.enc.CallGo != 0 && exitKind(v.Aux) == abi.ExitHost {
		open, stub := c.a.NewLabel(), c.stubLabel(v.State, exitKind(v.Aux))
		closed = c.a.NewLabel()
		c.addCold(amd64Cold{kind: amd64ColdIterClose, l0: open, l1: closed, l2: stub, v: v})
		guard = guardLabel(c, open)
	}
	fail, _ := guard.label()
	c.pointerWord(x, c.gpr(x, scratchA))
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	guard.jump(amd64.CondE)
	c.objectPart(scratchB, scratchB, scratchC, c.enc.ClassCursor, c.enc.IterState, guard)
	c.a.LoadU8(scratchC, scratchB, c.enc.IterDone)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondNE, ok)
	c.a.Load(scratchC, scratchB, c.enc.IterArr)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	guard.jump(amd64.CondE)
	// An array's, while nothing up its iterator's chain has a return
	// method: the chain's validity cell, found at Const's address, is
	// there and valid (ssa.WalkedCloseFeedback).
	if v.Const.Bits == 0 {
		// No cell: a done cursor's alone, which jumps to ok.
		c.a.Jmp(fail)
	} else {
		c.movImm(scratchC, v.Const.Bits)
		c.a.Load(scratchC, scratchC, 0)
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		guard.jump(amd64.CondE)
		c.a.LoadU8(scratchC, scratchC, 0)
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		guard.jump(amd64.CondE)
	}
	c.a.Bind(ok)
	c.iterRelease()
	if closed != noLabel {
		// A cursor Go closed is no array's, which iterRelease gives back.
		c.a.Bind(closed)
	}
}

// cursorOf is ssa.OpCursorOf: its operand's pointer word not 0, an object
// of the cursors' class, as iterStep finds a cursor, or v's exit. A step
// the guard is for (CallSite's Cursor) is made natively only where the
// cursor's state is known (IterState), and so is the guard.
func (c *compiler) cursorOf(v *ssa.Value, guard guardTo) {
	if c.enc.IterState == 0 {
		return
	}
	x := v.Args[0]
	c.pointerWord(x, c.gpr(x, scratchA))
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	guard.jump(amd64.CondE)
	c.a.LoadU8(scratchC, scratchB, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.ClassCursor), false)
	guard.jump(amd64.CondNE)
	c.cursorGuard, c.cursorEnd = v, c.a.Len()
}

// guardTo is where a guard that fails goes: v's exit (guardFor), a label
// (guardLabel), or, the zero value, nowhere. It is a value rather than a
// function because a guard is passed on at nearly every value and often
// kept by cold code: a closure each took a tenth of a compile's objects.
type guardTo struct {
	c  *compiler
	v  *ssa.Value
	to amd64.Label
}

// guardLabel is a guard that jumps to l.
func guardLabel(c *compiler, l amd64.Label) guardTo { return guardTo{c: c, to: l} }

// label is where the guard jumps, and false for one that never does.
func (g guardTo) label() (amd64.Label, bool) {
	switch {
	case g.v != nil:
		return g.c.stubLabel(g.v.State, exitKind(g.v.Aux)), true
	case g.c != nil:
		return g.to, true
	}
	return 0, false
}

// jump emits the guard's jump, taken on cond.
func (g guardTo) jump(cond amd64.Cond) {
	switch {
	case g.v != nil:
		g.c.a.Jcc(cond, g.c.stubLabel(g.v.State, exitKind(g.v.Aux)))
	case g.c != nil:
		g.c.a.Jcc(cond, g.to)
	}
}

// value emits one value.
func (c *compiler) value(v *ssa.Value, b *ssa.Block) {
	arg := func(i int) *ssa.Value { return v.Args[i] }
	// guard is for the guards emitted here; one passed on, which may be
	// kept for cold code, is made only for the values that pass one
	// (guardFor), not for every value.
	guard := c.guardFor(v)
	switch v.Op {
	case ssa.OpLoadSlot:
		if isFloat(v) {
			// Typed code's raw float64 slot, its number word's bits.
			base, disp := c.slotAddr(v.Aux, false, scratchA)
			c.a.LoadSD(xScratch0, base, disp)
			c.setX(v, xScratch0)
			break
		}
		d := c.gdst(v)
		base, disp := c.slotAddr(v.Aux, false, d)
		c.a.Load(d, base, disp)
		c.setG(v, d)
	case ssa.OpHeapLoad, ssa.OpHeapStore:
		c.heapAccess(v)
	case ssa.OpTableCallee:
		// The entry's address, for the call right after it (tableCheck).
		c.a.MovRR32(scratchA, c.gpr(arg(0), scratchA))
		c.a.ShiftImm(amd64.Shl, scratchA, uint8(abi.TableEntryShift), true)
		c.movImm(scratchB, v.Const.Bits)
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.a.Store(regCtx, abi.OffCallTable, scratchA)
	case ssa.OpHeapBase, ssa.OpHeapLen:
		d := c.gdst(v)
		c.movImm(d, v.Const.Bits)
		off := int32(abi.OffHeapBase)
		if v.Op == ssa.OpHeapLen {
			off = abi.OffHeapLen
		}
		c.a.Load(d, d, off)
		c.setG(v, d)
	case ssa.OpDivI32, ssa.OpDivU32, ssa.OpRemI32, ssa.OpRemU32:
		c.divide32(v)
	case ssa.OpCellNumLoad:
		c.a.LoadSD(xScratch0, c.gpr(arg(0), scratchA), c.enc.NumOffset)
		c.setX(v, xScratch0)
	case ssa.OpCellNumStore:
		// The number word alone: the pointer word is none, a number's.
		w := c.gpr(arg(1), scratchB)
		c.a.Store(c.gpr(arg(0), scratchA), c.enc.NumOffset, w)
	case ssa.OpConst:
		d := c.gdst(v)
		c.movImm(d, c.constWord(v.Const))
		c.setG(v, d)
	case ssa.OpConstCell:
		d := c.gdst(v)
		c.materialize(v, d)
		c.setG(v, d)
	case ssa.OpUpvalueCell:
		// The binding's cell, then where its value is now: a captured
		// binding's, or, Aux 1, a captured local's of the code's own, or,
		// Aux 2, a captured binding of the closure whose cells are at
		// Const.Bits, or, Aux 3, of the closure of the function object
		// its operand is, checked by its code (OpSameCode).
		d := c.gdst(v)
		base := c.hvo(abi.LevelUpvalues)
		if v.Aux == 1 {
			base = c.hvo(abi.LevelCells)
		}
		switch v.Aux {
		case 2:
			c.movImm(d, v.Const.Bits)
		case 3:
			c.a.Load(d, c.gpr(arg(0), d), c.enc.ObjectExt+c.enc.ObjectData+8)
			c.a.Load(d, d, c.enc.FuncClosure)
			c.a.Load(d, d, c.enc.ClosureUpvalues)
		default:
			c.a.Load(d, c.kvr(), base)
		}
		c.a.Load(d, d, int32(v.Index)*8)
		c.a.Load(d, d, c.enc.UpvalueSlot)
		c.setG(v, d)
	case ssa.OpConstF64:
		// Made in its own register: 0 by xorpd, any other loaded from the
		// constants, where it had been loaded into a general register,
		// moved to an SSE one and copied to its own -- a tenth of a
		// recursion's instructions, which compares and subtracts constants.
		d := xScratch0
		if l := c.locAt(v); l.reg >= 0 {
			d = amd64.XReg(l.reg)
		}
		c.constF64(d, v.Const.Bits)
		c.setX(v, d)
	case ssa.OpUnboxF64:
		r := c.gpr(arg(0), scratchB)
		c.a.MovRR(scratchA, r)
		c.a.ShiftImm(amd64.Shr, scratchA, 51, true)
		c.a.OpImm(amd64.Cmp, scratchA, 0x1FFF, false)
		guard.jump(amd64.CondE)
		if l := c.locAt(v); l.reg < 0 {
			c.spillStore(l.spill, r)
		} else {
			c.a.MovQToX(amd64.XReg(l.reg), r)
		}
	case ssa.OpNumberF64:
		// A value proven a number (ssa.OpNumberF64): its number word.
		r := c.gpr(arg(0), scratchC)
		if l := c.locAt(v); l.reg < 0 {
			c.spillStore(l.spill, r)
		} else {
			c.a.MovQToX(amd64.XReg(l.reg), r)
		}
	case ssa.OpOddballF64:
		c.oddball(v, guard)
	case ssa.OpCheckInit:
		r := c.gpr(arg(0), scratchB)
		c.cmpWord(r, c.enc.Uninitialized)
		guard.jump(amd64.CondE)
	case ssa.OpCheckTrue:
		r := c.gpr(arg(0), scratchB)
		c.movImm(scratchA, c.enc.True)
		c.a.Op(amd64.Cmp, r, scratchA, true)
		guard.jump(amd64.CondNE)
	case ssa.OpTruth:
		c.truth(v, c.guardFor(v), nil)
	case ssa.OpArrayOf:
		c.arrayOf(v, c.guardFor(v))
	case ssa.OpIndexedOf:
		c.indexedOf(v, c.guardFor(v))
	case ssa.OpObjectOf:
		if v.Index == ssa.ObjectOfTry {
			// A megamorphic read's receiver: 0 where it is no object,
			// whose cell is then none (OpPropCell's Try).
			zero, done := c.a.NewLabel(), c.a.NewLabel()
			if a := v.Args[0]; a.Shadow != nil || c.origin.At(a) >= 0 {
				jump := guardLabel(c, zero)
				c.cmpWord(c.gpr(a, scratchA), c.enc.Object)
				jump.jump(amd64.CondNE)
				c.sourceRef(a, jump)
				c.a.Jmp(done)
			}
			c.a.Bind(zero)
			c.movImm(scratchC, 0)
			c.a.Bind(done)
			c.setG(v, scratchC)
			break
		}
		if c.objectOf(v, c.guardFor(v)) {
			c.setG(v, scratchC)
		}
	case ssa.OpInstanceOf:
		c.instanceOf(v, c.guardFor(v), nil)
	case ssa.OpTypeIs:
		c.typeIs(v, c.guardFor(v), nil)
	case ssa.OpKeyIs:
		c.keyIs(v, nil)
	case ssa.OpSameObject:
		if v.Index == 1 {
			// A typed array of the prototype at Const.Bits.
			p := c.gpr(arg(0), scratchA)
			c.a.LoadU8(scratchB, p, c.enc.ObjectClass)
			c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassTypedArray), false)
			guard.jump(amd64.CondNE)
			c.loadProtoPlain(scratchB, p)
			c.cmpWord(scratchB, v.Const.Bits)
			guard.jump(amd64.CondNE)
			break
		}
		c.cmpWord(c.gpr(arg(0), scratchA), v.Const.Bits)
		guard.jump(amd64.CondNE)
	case ssa.OpSameCode:
		// A function whose closure runs the site's function in its
		// template's environment and realm: byCode's check, as a guard.
		// Loads alone.
		c.codeIs(c.gpr(arg(0), scratchC), v.Calls()[0], guard)
		guard.jump(amd64.CondNE)
	case ssa.OpUnbound:
		// A function whose data does not say it is bound.
		c.objectData(scratchB, c.gpr(arg(0), scratchC), scratchC, c.enc.FuncData, guard)
		c.a.LoadU8(scratchB, scratchB, int32(c.enc.FuncBound))
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		guard.jump(amd64.CondNE)
	case ssa.OpHolderCell:
		// A prototype's property, of the receiver the code does not make
		// (ssa's escape.go): the chain from its prototype on, as a read's
		// holders are checked (holder), then the last one's table.
		c.protoChain(v.Holders().List(), guard, false)
		c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
		c.a.OpImm(amd64.Add, scratchA, int32(v.Index)*c.enc.ValueSize, true)
		c.setG(v, scratchA)
	case ssa.OpChainCheck:
		// The prototypes an addition to such a receiver found nothing on
		// that intercepts it, as addAlong checks them, then none.
		var chainBuf [8]ssa.Holder
		c.protoChain(v.Add().ChainInto(chainBuf[:0]), guard, true)
	case ssa.OpProtoIs:
		// A construction's receiver's prototype, as constructGuards checks
		// it, against the one the code was compiled for.
		p := c.gpr(arg(0), scratchC)
		if p != scratchC {
			c.a.MovRR(scratchC, p)
		}
		c.a.LoadU32(scratchB, scratchC, c.enc.ObjectPropsLen)
		c.a.OpImm(amd64.Cmp, scratchB, int32(v.Index), true)
		guard.jump(amd64.CondBE)
		c.a.Load(scratchB, scratchC, c.enc.ObjectShape)
		c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
		c.a.LoadU32(scratchB, scratchB, int32(v.Index)*c.enc.KeySize+c.enc.PropertyKey)
		c.a.OpImm(amd64.Cmp, scratchB, int32(v.Key), false)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchB, scratchC, c.enc.ObjectProps)
		c.a.Load(scratchC, scratchB, int32(v.Index)*c.enc.ValueSize+c.enc.RefOffset)
		c.cmpWord(scratchC, v.Const.Bits)
		guard.jump(amd64.CondNE)
	case ssa.OpAccessorIs:
		// The cell's accessor pair, and its getter's or its setter's
		// function.
		p := c.gpr(arg(0), scratchA)
		c.a.Load(scratchB, p, c.enc.NumOffset)
		c.cmpWord(scratchB, c.enc.Accessor)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchB, p, c.enc.RefOffset)
		at := c.enc.AccessorGetter
		if v.Index == 1 {
			at = c.enc.AccessorSetter
		}
		c.a.Load(scratchB, scratchB, at)
		c.cmpWord(scratchB, v.Const.Bits)
		guard.jump(amd64.CondNE)
	case ssa.OpCall:
		c.call(v, c.guardFor(v))
	case ssa.OpCallCell:
		c.cellAddr(v, c.keepDisp(v.Args[0].Index))
	case ssa.OpKeepRef:
		c.keepRef(v)
	case ssa.OpKeep:
		c.keep(v)
	case ssa.OpKept:
		c.setG(v, c.gpr(arg(1), scratchA))
	case ssa.OpJoinCheck:
		c.joinCheck(v)
	case ssa.OpBigUnbox:
		c.bigUnbox(v, c.guardFor(v))
	case ssa.OpBigUnboxU64, ssa.OpBigLow, ssa.OpBigSign, ssa.OpAddW, ssa.OpSubW, ssa.OpMulW, ssa.OpAndW, ssa.OpOrW, ssa.OpXorW,
		ssa.OpShlW, ssa.OpShrW, ssa.OpSarW, ssa.OpZextW, ssa.OpSextW, ssa.OpAddU64, ssa.OpSubU64, ssa.OpMulU64, ssa.OpShlI64, ssa.OpShlU64,
		ssa.OpDivI64, ssa.OpModI64, ssa.OpDivU64, ssa.OpModU64, ssa.OpBigOfF64, ssa.OpPowI64:
		c.bigWord(v, c.guardFor(v))
	case ssa.OpBigBox:
		c.bigBox(v)
	case ssa.OpBigElemRead:
		c.bigElemRead(v, c.guardFor(v))
	case ssa.OpBigElemWrite:
		c.bigElemWrite(v, c.guardFor(v))
	case ssa.OpConstI64:
		d := c.gdst(v)
		c.movImm(d, v.Const.Bits)
		c.setG(v, d)
	case ssa.OpBigCell:
		c.cellAddr(v, c.keepDisp(v.Args[0].Index))
	case ssa.OpAddI64, ssa.OpSubI64, ssa.OpMulI64:
		x, y := c.gpr(arg(0), scratchA), c.gpr(arg(1), scratchB)
		if x != scratchA {
			c.a.MovRR(scratchA, x)
		}
		switch v.Op {
		case ssa.OpAddI64:
			c.a.Op(amd64.Add, scratchA, y, true)
		case ssa.OpSubI64:
			c.a.Op(amd64.Sub, scratchA, y, true)
		default:
			c.a.Imul(scratchA, y)
		}
		// Outside the int64 range: a BigInt on the heap, Go's.
		c.guardFor(v).jump(amd64.CondO)
		c.setG(v, scratchA)
	case ssa.OpCmpI32:
		c.a.Setcc(c.cmpI32(v), scratchA)
		c.a.MovZX8(scratchA, scratchA)
		c.setG(v, scratchA)
	case ssa.OpCmpI64:
		c.a.Op(amd64.Cmp, c.gpr(arg(0), scratchA), c.gpr(arg(1), scratchB), true)
		cond := bigCmpCond(ir.Operator(v.Aux), arg(0).Type == ssa.Uint64)
		c.a.Setcc(cond, scratchA)
		c.a.MovZX8(scratchA, scratchA)
		c.setG(v, scratchA)
	case ssa.OpFrameRoom:
		if v.Key == ssa.FrameRoomLevels {
			// The contexts alone, the slots' room the VM's (ssa.Func's
			// FrameRoom).
			c.depthPast(int32(v.Const.Bits), abi.OffBoundsDepthLimit, scratchA, scratchB)
			guard.jump(amd64.CondAE)
			break
		}
		c.a.MovRR(scratchA, regStack)
		c.a.Load(scratchB, regCtx, abi.OffStackBase)
		c.a.Op(amd64.Sub, scratchA, scratchB, true)
		c.a.ShiftImm(amd64.Shr, scratchA, 4, true)
		c.a.OpImm(amd64.Add, scratchA, int32(v.Index), true)
		c.a.Load(scratchB, regCtx, abi.OffStackEnd)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		guard.jump(amd64.CondA)
		if v.Key == 1 {
			// Room for homes alone (ssa's escape.go).
			break
		}
		c.depthPast(int32(max(v.Const.Bits, 1)), abi.OffBoundsDepthLimit, scratchA, scratchB)
		guard.jump(amd64.CondAE)
	case ssa.OpTailSelf:
		c.tailSelf(v, guard)
	case ssa.OpIterClosed:
		c.iterClosed(v, guard)
	case ssa.OpCursorOf:
		c.cursorOf(v, guard)
	case ssa.OpSameSymbol:
		if c.reference(v, v.Args[0], c.enc.Symbol, guard) {
			c.cmpWord(scratchC, v.Const.Bits)
			guard.jump(amd64.CondNE)
		}
	case ssa.OpSameBits:
		c.sameBits(v, guard)
	case ssa.OpPoll:
		c.entryPoll(v)
	case ssa.OpAwaitReady:
		c.awaitReady(v, guard)
	case ssa.OpTailRoom:
		c.tailLevel(v)
		if v.Key&ssa.TailGo == 0 || c.enc.CallGo == 0 {
			guard.jump(amd64.CondAE)
			break
		}
		// The call made past it Go's (ssa.TailGo): deep in a native
		// callee's frame (its depth word's low bit clear) made all the
		// same, Go giving the frame up where it can and refusing where it
		// cannot, the call then leaving; a frame Go entered leaves here.
		leave, ok := guard.label()
		if !ok {
			guard.jump(amd64.CondAE)
			break
		}
		deep, on := c.a.NewLabel(), c.a.NewLabel()
		c.a.Jcc(amd64.CondAE, deep)
		c.cold = append(c.cold, func() {
			c.a.Bind(deep)
			if !c.reference(v, v.Args[0], c.enc.Object, guard) {
				return
			}
			c.tailGoBuiltin(leave, on, true)
		})
		c.a.Bind(on)
	case ssa.OpPropRead:
		disp := c.property(v, c.guardFor(v))
		c.a.Load(scratchB, scratchA, disp+c.enc.NumOffset)
		c.cmpWord(scratchB, abi.NumberLimit)
		guard.jump(amd64.CondAE)
		d := c.xdst(v)
		c.a.MovQToX(d, scratchB)
		c.setX(v, d)
	case ssa.OpPropCell:
		if v.Tries() {
			// A megamorphic read's cell: none where it finds no
			// property, for Go to read on a branch of its own.
			none, found := c.a.NewLabel(), c.a.NewLabel()
			if v.Args[0].Op == ssa.OpObjectOf && v.Args[0].Index == ssa.ObjectOfTry {
				// No object: probe primitive prototype in megamorphic cache, or none.
				r := c.gpr(v.Args[0], scratchA)
				c.a.Op(amd64.Test, r, r, true)
				if len(v.Args) == 2 && c.enc.RealmProtoStr != 0 && v.Key&(1<<31) == 0 {
					if !c.probeUsed[0] {
						c.probe[0], c.probeUsed[0] = c.a.NewLabel(), true
						c.addCold(amd64Cold{kind: amd64ColdMegaProbe, i0: 0})
					}
					prim := c.a.NewLabel()
					c.a.Jcc(amd64.CondE, prim)
					c.addCold(amd64Cold{kind: amd64ColdPropPrim, l0: prim, l1: found, l2: none, v: v})
				} else {
					c.a.Jcc(amd64.CondE, none)
				}
			}
			c.property(v, guardLabel(c, none))
			c.a.Bind(found)
			c.setG(v, scratchA)
			c.addCold(amd64Cold{kind: amd64ColdPropNone, l0: none, l1: found})
			break
		}
		c.property(v, c.guardFor(v))
		if !c.pairedCell(v) {
			c.setG(v, scratchA)
		}
	case ssa.OpCellNone:
		r := c.gpr(arg(0), scratchB)
		c.a.Op(amd64.Test, r, r, true)
		c.a.Setcc(amd64.CondE, scratchA)
		c.a.MovZX8(scratchA, scratchA)
		c.setG(v, scratchA)
	case ssa.OpObjectIs:
		c.cmpWord(c.gpr(arg(0), scratchA), v.Const.Bits)
		c.a.Setcc(amd64.CondE, scratchA)
		c.a.MovZX8(scratchA, scratchA)
		c.setG(v, scratchA)
	case ssa.OpTailShallow:
		c.tailLevel(v)
		c.a.Setcc(amd64.CondB, scratchA)
		c.a.MovZX8(scratchA, scratchA)
		c.setG(v, scratchA)
	case ssa.OpCodeIs:
		miss, done := c.a.NewLabel(), c.a.NewLabel()
		c.codeIs(c.gpr(arg(0), scratchC), v.Calls()[0], guardLabel(c, miss))
		c.a.Setcc(amd64.CondE, scratchA)
		c.a.MovZX8(scratchA, scratchA)
		c.a.Jmp(done)
		c.a.Bind(miss)
		c.movImm(scratchA, 0)
		c.a.Bind(done)
		c.setG(v, scratchA)
	case ssa.OpGlobalCell, ssa.OpBindingCell:
		if v.Op == ssa.OpGlobalCell && v.Epoch != 0 {
			// The global object's bindings as they were, but for appends,
			// and none shadowed by a lexical binding declared since
			// (ssa.GlobalSite's Epoch); the scope's object the one
			// compiled for, at Const's address: the binding is at its
			// position. The count is compared whole: its low half comes
			// back to the same value after 2**32 changes.
			c.a.Load(scratchA, regCtx, abi.OffGlobalEpoch)
			c.a.Load(scratchB, scratchA, 0)
			c.a.OpImm(amd64.Cmp, scratchB, int32(v.Epoch-1), true)
			guard.jump(amd64.CondNE)
			c.movImm(scratchA, v.Const.Bits)
			c.a.CmpMem(scratchA, regCtx, abi.OffGlobal, true)
			guard.jump(amd64.CondNE)
			c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
			c.a.OpImm(amd64.Add, scratchA, int32(v.Index)*c.enc.ValueSize, true)
			c.setG(v, scratchA)
			break
		}
		// No script-level lexical binding of the name, which would shadow
		// it: its bit clear, or past the set's words. Then the binding
		// where it was, the name's, and plain, initialized data: in the
		// scope's object, or in the one the VM keeps at Const's address.
		if v.Op == ssa.OpGlobalCell || v.Global {
			unshadowed := c.a.NewLabel()
			word := int32(v.Key >> 6)
			c.a.Load(scratchB, regCtx, abi.OffLexNames)
			c.a.Load(scratchA, scratchB, 8)
			c.a.OpImm(amd64.Cmp, scratchA, word, true)
			c.a.Jcc(amd64.CondBE, unshadowed)
			c.a.Load(scratchB, scratchB, 0)
			c.a.Load(scratchB, scratchB, word*8)
			c.movImm(scratchA, 1<<(v.Key&63))
			c.a.Op(amd64.Test, scratchB, scratchA, true)
			guard.jump(amd64.CondNE)
			c.a.Bind(unshadowed)
		}
		if v.Op == ssa.OpBindingCell {
			c.movImm(scratchA, v.Const.Bits)
		} else {
			c.a.Load(scratchA, regCtx, abi.OffGlobal)
			c.a.Op(amd64.Test, scratchA, scratchA, true)
			guard.jump(amd64.CondE)
		}
		c.keyAt(v, guard)
		c.a.LoadU8(scratchB, scratchB, int32(v.Index)*c.enc.KeySize+c.enc.PropertyFlags)
		c.a.OpImm(amd64.And, scratchB, int32(c.enc.PropNotData|c.enc.PropUninit), false)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
		c.a.OpImm(amd64.Add, scratchA, int32(v.Index)*c.enc.ValueSize, true)
		c.setG(v, scratchA)
	case ssa.OpLexCell:
		// The script-level lexical bindings' object, where the global
		// scope is the realm's; then the binding where it was, the
		// name's, and out of its temporal dead zone.
		c.a.Load(scratchA, regCtx, abi.OffGlobalLex)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		guard.jump(amd64.CondE)
		c.keyAt(v, guard)
		c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
		c.a.OpImm(amd64.Add, scratchA, int32(v.Index)*c.enc.ValueSize, true)
		c.a.Load(scratchB, scratchA, c.enc.NumOffset)
		c.cmpWord(scratchB, c.enc.Uninitialized)
		guard.jump(amd64.CondE)
		c.setG(v, scratchA)
	case ssa.OpStringMethod:
		// A string's charCodeAt where String.prototype has it now, its shape
		// the one Go found the intrinsic in: the call compares what it
		// holds with the intrinsic (stringCode), which a call made
		// meanwhile may have replaced.
		c.cmpWord(c.gpr(arg(0), scratchA), c.enc.String)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchA, regCtx, abi.OffStringProto)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		guard.jump(amd64.CondE)
		c.a.Load(scratchB, scratchA, c.enc.ObjectShape)
		c.a.Load(scratchC, regCtx, abi.OffStringShape)
		c.a.Op(amd64.Cmp, scratchB, scratchC, true)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
		c.a.Load(scratchB, regCtx, abi.OffCharCodeAtOffset)
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.setG(v, scratchA)
	case ssa.OpStringProp:
		// A string's method where String.prototype has it, its shape the
		// one the code was compiled for, which says where; or another
		// primitive's where the prototype the realm fixed for it has it: a
		// BigInt's, its number word from HeapBigTag up; a number's, below
		// NumberLimit; a boolean's, true's or false's. Where a prototype of
		// the kind's has it, the holders from the kind's prototype on are
		// checked as a read's are (protoChain), the last's table read.
		var chain []ssa.Holder
		if h := v.Holders(); h != nil {
			chain = h.List()
		}
		switch w := c.gpr(arg(0), scratchA); v.Primitive() {
		case ssa.PrimitiveBigInt:
			c.cmpWord(w, c.enc.HeapBigTag)
			guard.jump(amd64.CondB)
		case ssa.PrimitiveNumber:
			c.cmpWord(w, abi.NumberLimit)
			guard.jump(amd64.CondAE)
		case ssa.PrimitiveBoolean:
			yes := c.a.NewLabel()
			c.cmpWord(w, c.enc.True)
			c.a.Jcc(amd64.CondE, yes)
			c.cmpWord(w, c.enc.False)
			guard.jump(amd64.CondNE)
			c.a.Bind(yes)
		default:
			c.cmpWord(w, c.enc.String)
			guard.jump(amd64.CondNE)
			if len(chain) == 0 {
				c.a.Load(scratchA, regCtx, abi.OffStringMethods)
				c.a.Op(amd64.Test, scratchA, scratchA, true)
				guard.jump(amd64.CondE)
			}
		}
		if len(chain) != 0 {
			c.protoChain(chain[:len(chain)-1], guard, false)
			c.movImm(scratchA, uint64(chain[len(chain)-1].Object))
		}
		c.a.Load(scratchB, scratchA, c.enc.ObjectShape)
		c.cmpWord(scratchB, v.Const.Bits)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchB, scratchA, c.enc.ObjectShape)
		c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
		c.a.LoadU32(scratchB, scratchB, int32(v.Index)*c.enc.KeySize+c.enc.PropertyKey)
		c.a.OpImm(amd64.Cmp, scratchB, int32(v.Key), false)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchA, scratchA, c.enc.ObjectProps)
		c.a.OpImm(amd64.Add, scratchA, int32(v.Index)*c.enc.ValueSize, true)
		c.setG(v, scratchA)
	case ssa.OpStringCode:
		c.stringCode(v, c.guardFor(v))
	case ssa.OpStringChar:
		c.stringChar(v, c.guardFor(v))
	case ssa.OpCodeChar:
		c.codeChar(v, c.guardFor(v))
	case ssa.OpCodeCharOr:
		c.codeCharOr(v)
	case ssa.OpSubstringChar:
		c.substringChar(v)
	case ssa.OpStringCodePointOr:
		c.stringCodePointOr(v)
	case ssa.OpStringAtOr:
		c.stringAtOr(v)
	case ssa.OpNumberIs:
		c.numberIs(v)
	case ssa.OpTypeofCell:
		c.typeofCell(v)
	case ssa.OpCursorCell:
		c.cursorCell(v)
	case ssa.OpLoopMark:
		// A loop of a built-in's call under way, or done (abi.Context's
		// Loop).
		c.storeImm(c.kvr(), c.hvo(abi.LevelLoop), v.Const.Bits, scratchA)
	case ssa.OpFreeze:
		c.freeze(v)
	case ssa.OpForInDone:
		c.forInDone(v)
	case ssa.OpLoadCell:
		d := c.gdst(v)
		if cell := arg(0); c.pairedCell(cell) {
			// The guard left the table in A. Keep the reference in C
			// across the next tag check or write-barrier test.
			at := int32(cell.Index) * c.enc.ValueSize
			if c.useFlags[v.ID]&propNeedsRef != 0 {
				c.a.Load(scratchC, scratchA, at+c.enc.RefOffset)
			}
			c.a.Load(d, scratchA, at+c.enc.NumOffset)
			c.setG(v, d)
			break
		}
		base, off := c.cellWord(arg(0), c.enc.NumOffset, scratchA)
		c.a.Load(d, base, off)
		c.setG(v, d)
	case ssa.OpPropWrite:
		c.propStore(v, c.guardFor(v))
	case ssa.OpLength:
		c.length(v, c.guardFor(v))
	case ssa.OpElemRead:
		typed, done := c.a.NewLabel(), c.a.NewLabel()
		if ssa.TypedKindOf(v) >= 0 && !v.Known {
			// A site that met typed arrays of one element type: theirs
			// inline, an Array's out of line.
			c.arrayClass(arg(0), typed)
			c.typedRead(v, done, true, xScratch0)
			c.a.Bind(done)
			c.addCold(amd64Cold{kind: amd64ColdElemReadArray, l0: typed, l1: done, v: v})
			c.setX(v, xScratch0)
			break
		}
		if !v.Known {
			c.typedArray(arg(0), typed)
			c.addCold(amd64Cold{kind: amd64ColdElemReadTyped, l0: typed, l1: done, v: v})
		}
		c.indexBounded(arg(1), c.guardFor(v))
		c.element(arg(0), c.guardFor(v))
		d := c.xdst(v)
		c.a.MovQToX(d, scratchB)
		c.setX(v, d)
		c.a.Bind(done)
	case ssa.OpElemCell:
		fail, done := c.guardFor(v), c.a.NewLabel()
		if c.enc.CallGo != 0 && c.enc.UndefinedCell != 0 && v.Index != ssa.ElemPresent {
			// An element it does not find Go says is undefined, where it
			// can (ssa.GoElemCell): the read is then of a cell that is --
			// but for a loop's, which a hole leaves (ssa.ElemPresent).
			slow, stub := c.a.NewLabel(), c.stubLabel(v.State, exitKind(v.Aux))
			fail = guardLabel(c, slow)
			c.addCold(amd64Cold{kind: amd64ColdElemCellSlow, l0: slow, l1: done, l2: stub, v: v})
		}
		c.indexBounded(arg(1), fail)
		c.elementCell(arg(0), fail)
		c.a.Bind(done)
		c.setG(v, scratchA)
	case ssa.OpElemStore:
		c.elemStore(v)
	case ssa.OpElemWrite:
		done, typed := c.a.NewLabel(), c.a.NewLabel()
		slow := c.stubLabel(v.State, exitKind(v.Aux))
		if c.enc.CallGo != 0 && (len(v.Args) == 3 || c.enc.ValueSize == 16) {
			// Any other store Go makes if it can (ssa.GoElemWrite): the
			// array, the key and the value in the context's GoArgs. One
			// with checks (ssa's storeChecks), references live after it
			// read from elements, only where none was read from the
			// array's storage, which Go's store could write over, or move
			// as it grows the array (storageFree): it exits otherwise, as
			// elemStore's does.
			stub := slow
			slow = c.a.NewLabel()
			c.addCold(amd64Cold{kind: amd64ColdElemWriteSlow, l0: slow, l1: done, l2: stub, v: v})
		}
		fail := guardLabel(c, slow)
		if ssa.TypedKindOf(v) >= 0 && !untyped(v) {
			// A site that met typed arrays of one element type: theirs
			// inline, an Array's out of line.
			again := c.a.NewLabel()
			c.arrayClass(arg(0), typed)
			c.a.Bind(again)
			c.typedWrite(v, done, slow, again, false, true)
			c.addCold(amd64Cold{kind: amd64ColdElemWriteArray, l0: typed, l1: done, l2: slow, v: v})
			c.a.Bind(done)
			break
		}
		fresh := v.Index == ssa.StoreFresh && c.enc.ValueSize == 16
		if !fresh && !untyped(v) {
			c.addCold(amd64Cold{kind: amd64ColdElemWriteTyped, l0: typed, l1: done, l2: slow, v: v})
			c.typedArray(arg(0), typed)
		}
		c.indexBounded(arg(1), fail)
		if fresh {
			// The new cell has no reference. Only its number word
			// needs writing, as for an existing numeric element.
			c.freshCell(arg(0), fail)
		} else {
			// Shared elements (FlagShared) are Go's to copy before the store.
			c.a.TestMem8(c.gpr(arg(0), scratchC), c.enc.ObjectFlags, c.enc.FlagShared)
			fail.jump(amd64.CondNE)
			c.element(arg(0), fail)
		}
		c.boxF64(c.xmm(arg(2), xScratch0), scratchB)
		c.a.Store(scratchA, c.enc.NumOffset, scratchB)
		c.a.Bind(done)
	case ssa.OpBoxF64:
		if x := arg(0); exactF64(x) {
			// An integer's number is no NaN.
			c.a.MovQFromX(scratchA, c.xmm(x, xScratch0))
		} else {
			c.boxF64(c.xmm(x, xScratch0), scratchA)
		}
		c.setG(v, scratchA)
	case ssa.OpBoxBool:
		c.boxBool(c.gpr(arg(0), scratchB), scratchA)
		c.setG(v, scratchA)
	case ssa.OpAddF64, ssa.OpSubF64, ssa.OpMulF64, ssa.OpDivF64:
		// SSE's form is d op= y: d is v's own register, unless v is spilled
		// or that register is y's, which d's copy of x would overwrite.
		x, y := c.xmm(arg(0), xScratch0), c.xmm(arg(1), xScratch1)
		if !c.enc.AVX && (v.Op == ssa.OpAddF64 || v.Op == ssa.OpMulF64) {
			if l := c.locAt(v); l.reg >= 0 && amd64.XReg(l.reg) == y && x != y {
				x, y = y, x
			}
		}
		d := xScratch0
		if l := c.locAt(v); l.reg >= 0 && (c.enc.AVX || amd64.XReg(l.reg) != y || y == x) {
			d = amd64.XReg(l.reg)
		}
		if c.enc.AVX && x != d {
			c.a.ArithSD3(sseOp(v.Op), d, x, y)
			c.setX(v, d)
			break
		}
		if x != d {
			c.a.SSEOp(amd64.MovAPD, d, x)
		}
		c.a.SSEOp(sseOp(v.Op), d, y)
		c.setX(v, d)
	case ssa.OpModF64:
		c.remainder(v, c.guardFor(v))
	case ssa.OpPowF64:
		c.power(v, c.guardFor(v))
	case ssa.OpMaxF64, ssa.OpMinF64:
		c.extremum(v)
	case ssa.OpFloorF64, ssa.OpCeilF64, ssa.OpTruncF64:
		mode := uint8(amd64.RoundFloor)
		if v.Op == ssa.OpCeilF64 {
			mode = amd64.RoundCeil
		} else if v.Op == ssa.OpTruncF64 {
			mode = amd64.RoundTrunc
		}
		c.roundSD(c.xmm(arg(0), xScratch1), mode)
		c.setX(v, xScratch0)
	case ssa.OpRoundF64:
		c.round(v)
	case ssa.OpSignF64:
		c.sign(v)
	case ssa.OpFroundF64:
		c.a.Cvtsd2ss(xScratch0, c.xmm(arg(0), xScratch0))
		c.a.Cvtss2sd(xScratch0, xScratch0)
		c.setX(v, xScratch0)
	case ssa.OpMathCall:
		c.mathCall(v)
	case ssa.OpRandomF64:
		c.random(v)
	case ssa.OpNegF64:
		x := c.xmm(arg(0), xScratch0)
		if x != xScratch0 {
			c.a.SSEOp(amd64.MovAPD, xScratch0, x)
		}
		c.movImm(scratchA, 1<<63)
		c.a.MovQToX(xScratch1, scratchA)
		c.a.SSEOp(amd64.XorPD, xScratch0, xScratch1)
		c.setX(v, xScratch0)
	case ssa.OpSqrtF64:
		c.a.SSEOp(amd64.SqrtSD, xScratch0, c.xmm(arg(0), xScratch0))
		c.setX(v, xScratch0)
	case ssa.OpAbsF64:
		x := c.xmm(arg(0), xScratch0)
		if x != xScratch0 {
			c.a.SSEOp(amd64.MovAPD, xScratch0, x)
		}
		c.movImm(scratchA, 1<<63-1)
		c.a.MovQToX(xScratch1, scratchA)
		c.a.SSEOp(amd64.AndPD, xScratch0, xScratch1)
		c.setX(v, xScratch0)
	case ssa.OpTruthF64:
		c.a.SSEOp(amd64.XorPD, xScratch1, xScratch1)
		c.a.SSEOp(amd64.UcomiSD, c.xmm(arg(0), xScratch0), xScratch1)
		d := c.gdst(v)
		c.a.Setcc(amd64.CondNE, d)
		c.a.MovZX8(d, d)
		c.setG(v, d)
	case ssa.OpCmpF64:
		c.compare(v)
	case ssa.OpStrictNullish:
		word := c.enc.Null
		if v.Aux == 1 {
			word = c.enc.Undefined
		}
		w := c.gpr(arg(0), scratchB)
		c.movImm(scratchA, word)
		c.a.Op(amd64.Cmp, w, scratchA, true)
		c.a.Setcc(amd64.CondE, scratchA)
		if v.Aux == 2 {
			// Null, or undefined.
			c.movImm(scratchC, c.enc.Undefined)
			c.a.Op(amd64.Cmp, w, scratchC, true)
			c.a.Setcc(amd64.CondE, scratchC)
			c.a.Op(amd64.Or, scratchA, scratchC, false)
		}
		c.a.MovZX8(scratchA, scratchA)
		c.setG(v, scratchA)
	case ssa.OpLooseNullish:
		c.looseNullish(v, c.guardFor(v), nil)
	case ssa.OpEqTagged, ssa.OpEqWord:
		c.eqTagged(v, c.guardFor(v), nil)
	case ssa.OpNot:
		c.a.MovRR32(scratchA, c.gpr(arg(0), scratchA))
		c.a.OpImm(amd64.Xor, scratchA, 1, false)
		c.setG(v, scratchA)
	case ssa.OpToInt32:
		c.toInt32(v)
		c.setG(v, scratchA)
	case ssa.OpAndI32, ssa.OpOrI32, ssa.OpXorI32, ssa.OpAddI32, ssa.OpSubI32:
		// A constant operand is the instruction's immediate: the first,
		// of an operation but a difference, swapped to the second. Operate
		// directly in v's destination register when it does not alias the
		// second operand.
		op := aluOp(v.Op)
		x, k := arg(0), arg(1)
		if x.Op == ssa.OpConstI32 && k.Op != ssa.OpConstI32 && v.Op != ssa.OpSubI32 {
			x, k = k, x
		}
		d := c.gdst(v)
		if k.Op == ssa.OpConstI32 {
			imm := int32(uint32(k.Const.Bits))
			xr := c.gpr(x, d)
			if xr != d {
				if v.Op == ssa.OpAddI32 {
					c.a.Lea32(d, xr, imm)
					c.setG(v, d)
					break
				}
				if v.Op == ssa.OpSubI32 && imm != math.MinInt32 {
					c.a.Lea32(d, xr, -imm)
					c.setG(v, d)
					break
				}
				c.a.MovRR32(d, xr)
			}
			c.a.OpImm(op, d, imm, false)
			c.setG(v, d)
			break
		}
		xr := c.gpr(x, scratchA)
		kr := c.gpr(k, scratchC)
		if d != scratchA && d == kr && v.Op != ssa.OpSubI32 {
			xr, kr = kr, xr
		}
		if v.Op == ssa.OpAddI32 && xr != d && kr != d {
			// Avoid a 3-component slow LEA ([rbp/r13 + idx + 0]): swap so
			// the non-rbp/r13 operand is base, or fall back to mov+add if both are.
			base, idx := xr, kr
			if base&7 == 5 && idx&7 != 5 {
				base, idx = idx, base
			}
			if base&7 != 5 && idx != amd64.RSP {
				c.a.LeaIdx32(d, base, idx, 1, 0)
				c.setG(v, d)
				break
			}
		}
		if d != scratchA && d != kr {
			if xr != d {
				c.a.MovRR32(d, xr)
			}
			c.a.Op(op, d, kr, false)
			c.setG(v, d)
			break
		}
		c.a.MovRR32(scratchA, xr)
		c.a.Op(op, scratchA, kr, false)
		c.setG(v, scratchA)
	case ssa.OpConstI32:
		d := c.gdst(v)
		c.movImm(d, v.Const.Bits)
		c.setG(v, d)
	case ssa.OpAddI32Ov, ssa.OpSubI32Ov:
		// An int32 sum or difference the code takes to stay one (ssa's
		// intPhis): the guard where the result overflows, before it is
		// written.
		op := amd64.Add
		if v.Op == ssa.OpSubI32Ov {
			op = amd64.Sub
		}
		x, k := arg(0), arg(1)
		if x.Op == ssa.OpConstI32 && k.Op != ssa.OpConstI32 && v.Op == ssa.OpAddI32Ov {
			x, k = k, x
		}
		c.a.MovRR32(scratchA, c.gpr(x, scratchA))
		if k.Op == ssa.OpConstI32 {
			c.a.OpImm(op, scratchA, int32(uint32(k.Const.Bits)), false)
		} else {
			c.a.Op(op, scratchA, c.gpr(k, scratchB), false)
		}
		guard.jump(amd64.CondO)
		c.setG(v, scratchA)
	case ssa.OpCheckI32:
		// An int32: the double converted, its low 32 bits converted back,
		// the same -- not NaN, which is unordered -- and not -0.
		x := c.xmm(arg(0), xScratch0)
		c.a.Cvttsd2si(scratchA, x)
		c.a.Cvtsi2sd(xScratch1, scratchA, false)
		c.a.SSEOp(amd64.UcomiSD, xScratch1, x)
		guard.jump(amd64.CondNE)
		guard.jump(amd64.CondP)
		c.a.MovQFromX(scratchB, x)
		c.cmpWord(scratchB, 1<<63)
		guard.jump(amd64.CondE)
		c.setG(v, scratchA)
	case ssa.OpShlI32, ssa.OpSarI32, ssa.OpShrU32:
		op := shiftOp(v.Op)
		if k := arg(1); k.Op == ssa.OpConstI32 {
			// A constant count, the instruction's: modulo 32, as
			// JavaScript's. Operate in the destination register directly.
			d := c.gdst(v)
			src := c.gpr(arg(0), d)
			if d != src {
				c.a.MovRR32(d, src)
			}
			c.a.ShiftImm(op, d, uint8(k.Const.Bits&31), false)
			c.setG(v, d)
			break
		}
		c.a.MovRR32(scratchC, c.gpr(arg(1), scratchC))
		c.a.MovRR32(scratchA, c.gpr(arg(0), scratchA))
		c.a.ShiftCL(op, scratchA, false)
		c.setG(v, scratchA)
	case ssa.OpNotI32:
		d := c.gdst(v)
		src := c.gpr(arg(0), d)
		if d != src {
			c.a.MovRR32(d, src)
		}
		c.a.Not32(d)
		c.setG(v, d)
	case ssa.OpMulI32:
		d := c.gdst(v)
		if k := arg(1); k.Op == ssa.OpConstI32 {
			c.a.ImulImm(d, c.gpr(arg(0), scratchA), int32(k.Const.Bits), false)
			c.setG(v, d)
			break
		}
		if k := arg(0); k.Op == ssa.OpConstI32 {
			c.a.ImulImm(d, c.gpr(arg(1), scratchA), int32(k.Const.Bits), false)
			c.setG(v, d)
			break
		}
		a, b := arg(0), arg(1)
		if l, ok := c.loc(b); ok && l.reg >= 0 && amd64.Reg(l.reg) == d {
			a, b = b, a
		}
		src := c.gpr(a, d)
		if d != src {
			c.a.MovRR32(d, src)
		}
		c.a.Imul32(d, c.gpr(b, scratchC))
		c.setG(v, d)
	case ssa.OpPrimitive:
		c.primitive(v, c.guardFor(v))
	case ssa.OpClz32:
		// Math.clz32 of x, 32 bits: 32 less the index of the highest set
		// bit of 2x+1, of 64, which BSR finds, as Go's compiler counts
		// them below GOAMD64=v3. 2x+1 is never 0, which leaves BSR's
		// result undefined, and its bit 0 makes x of 0 answer 32. LZCNT
		// would count them itself, but where the CPU has no LZCNT its
		// bytes run as BSR's, a different answer, and nothing the VM
		// asks the CPU says it has it (cpu.X86 has no such flag, as it
		// has SSE4.1's for jitEncoding's Round); BSR, which every x86-64
		// has, gives every CPU the same code, the code the tests run.
		c.a.MovRR32(scratchA, c.gpr(arg(0), scratchA))
		c.a.ShiftImm(amd64.Shl, scratchA, 1, true)
		c.a.OpImm(amd64.Or, scratchA, 1, true)
		c.a.Bsr(scratchB, scratchA, true)
		c.a.MovImm(scratchA, 32)
		c.a.Op(amd64.Sub, scratchA, scratchB, false)
		c.setG(v, scratchA)
	case ssa.OpI32ToF64:
		c.intToF64(xScratch0, c.gpr(arg(0), scratchA), false)
		c.setX(v, xScratch0)
	case ssa.OpBoolToI32, ssa.OpBoolToF64:
		// Any word but 0 is true (boxBool): 1 or 0.
		b := c.gpr(arg(0), scratchA)
		c.a.Op(amd64.Test, b, b, false)
		c.a.Setcc(amd64.CondNE, scratchA)
		c.a.MovZX8(scratchA, scratchA)
		if v.Op == ssa.OpBoolToI32 {
			c.setG(v, scratchA)
			break
		}
		c.intToF64(xScratch0, scratchA, false)
		c.setX(v, xScratch0)
	case ssa.OpU32ToF64:
		c.a.MovRR32(scratchA, c.gpr(arg(0), scratchA))
		c.intToF64(xScratch0, scratchA, true)
		c.setX(v, xScratch0)
	default:
		panic("value " + v.Op.String())
	}
}

// compare materializes a float comparison as 0 or 1.
func (c *compiler) compare(v *ssa.Value) {
	x, y := c.xmm(v.Args[0], xScratch0), c.xmm(v.Args[1], xScratch1)
	switch ir.Operator(v.Aux) {
	case ir.Lt:
		c.a.SSEOp(amd64.UcomiSD, y, x)
		c.a.Setcc(amd64.CondA, scratchA)
	case ir.Le:
		c.a.SSEOp(amd64.UcomiSD, y, x)
		c.a.Setcc(amd64.CondAE, scratchA)
	case ir.Gt:
		c.a.SSEOp(amd64.UcomiSD, x, y)
		c.a.Setcc(amd64.CondA, scratchA)
	case ir.Ge:
		c.a.SSEOp(amd64.UcomiSD, x, y)
		c.a.Setcc(amd64.CondAE, scratchA)
	case ir.Eq:
		c.a.SSEOp(amd64.UcomiSD, x, y)
		c.a.Setcc(amd64.CondE, scratchA)
		c.a.Setcc(amd64.CondNP, scratchC)
		c.a.Op(amd64.And, scratchA, scratchC, false)
	case ir.Ne:
		c.a.SSEOp(amd64.UcomiSD, x, y)
		c.a.Setcc(amd64.CondNE, scratchA)
		c.a.Setcc(amd64.CondP, scratchC)
		c.a.Op(amd64.Or, scratchA, scratchC, false)
	}
	c.a.MovZX8(scratchA, scratchA)
	c.setG(v, scratchA)
}

// looseNullish is x == null: x's word is null's or undefined's, or x is an
// object with [[IsHTMLDDA]], found through its origin as objectOf finds it.
func (c *compiler) looseNullish(v *ssa.Value, guard guardTo, to *target) {
	a := v.Args[0]
	t := c.tests(to, false)
	w := c.gpr(a, scratchB)
	for _, word := range []uint64{c.enc.Null, c.enc.Undefined} {
		c.cmpWord(w, word)
		c.a.Jcc(amd64.CondE, t.yes)
	}
	c.cmpWord(w, c.enc.Object)
	c.a.Jcc(amd64.CondNE, t.no)
	if c.knownReference(v, a, guard) {
		c.a.LoadU8(scratchA, scratchC, c.enc.ObjectFlags)
		c.a.OpImm(amd64.And, scratchA, int32(c.enc.FlagHTMLDDA), false)
		c.jumpIf(t, amd64.CondNE)
	}
	c.setBool(v, to, t, 1)
}

// strictConst is OpEqTagged's x === k where k is a constant whose
// strict equality is a test of x's word -- a number, a boolean, null or
// undefined (WordConstant) -- or an ASCII string constant (strConstOf): x
// is a string of k's length, its bytes k's, compared with k's as
// immediates, a word at a time, as V8's code compares a string with an
// internalized constant it cannot compare by address; a rope of that
// length is Go's (ssa.GoEqual) or exits, as eqTagged's two strings are.
// It reports false for any other comparison, which eqTagged makes.
func (c *compiler) strictConst(v *ssa.Value, guard guardTo, to *target) bool {
	if x, k, ok := v.WordConstant(); ok {
		t := c.tests(to, true)
		w := c.gpr(x, scratchA)
		switch {
		case k.Kind == ir.Number && k.Bits&^(1<<63) > 0x7FF0000000000000:
			// NaN equals nothing.
			c.jumpTo(t, t.no)
		case k.Kind == ir.Number && k.Bits&^(1<<63) == 0:
			// 0 and -0, whose words differ by the sign alone.
			c.a.MovRR(scratchA, w)
			c.a.ShiftImm(amd64.Shl, scratchA, 1, true)
			c.a.Op(amd64.Test, scratchA, scratchA, true)
			c.jumpIf(t, amd64.CondE)
		default:
			c.cmpWord(w, c.constWord(k))
			c.jumpIf(t, amd64.CondE)
		}
		c.setBool(v, to, t, 1)
		return true
	}
	x, k, ok := strConstOf(v)
	if !ok {
		return false
	}
	t := c.tests(to, true)
	yes, no := t.yes, t.no
	w := c.gpr(x, scratchA)
	c.cmpWord(w, c.enc.String)
	c.a.Jcc(amd64.CondNE, no)
	if x.Shadow == nil && c.origin.At(x) < 0 {
		// A primitive, never a string's reference.
		c.jumpTo(t, no)
		c.setBool(v, to, t, 1)
		return true
	}
	if !c.knownReference(v, x, guard) {
		c.setBool(v, to, t, 1)
		return true
	}
	c.a.Load(scratchA, scratchC, c.enc.StringLength)
	c.a.OpImm(amd64.Cmp, scratchA, int32(len(k)), true)
	c.a.Jcc(amd64.CondNE, no)
	if len(k) > 0 {
		rope := c.a.NewLabel()
		c.a.Load(scratchA, scratchC, c.enc.StringLeft)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondNE, rope)
		c.a.Load(scratchB, scratchC, c.enc.StringData)
		chunk := func(at, size int) {
			var u uint64
			for i := size - 1; i >= 0; i-- {
				u = u<<8 | uint64(k[at+i])
			}
			switch size {
			case 8:
				c.a.Load(scratchA, scratchB, int32(at))
				c.cmpWord(scratchA, u)
			case 4:
				c.a.LoadU32(scratchA, scratchB, int32(at))
				c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(u)), false)
			case 2:
				c.a.LoadU16(scratchA, scratchB, int32(at))
				c.a.OpImm(amd64.Cmp, scratchA, int32(u), false)
			default:
				c.a.LoadU8(scratchA, scratchB, int32(at))
				c.a.OpImm(amd64.Cmp, scratchA, int32(u), false)
			}
			c.a.Jcc(amd64.CondNE, no)
		}
		strBytes(len(k), chunk)
		c.jumpTo(t, yes)
		exit := c.stubLabel(v.State, exitKind(v.Aux))
		c.addCold(amd64Cold{kind: amd64ColdStrictRope, v: v, l0: rope, l1: exit, l2: yes, l3: no})
	} else {
		c.jumpTo(t, yes)
	}
	c.setBool(v, to, t, 1)
	return true
}

// eqTagged is OpEqTagged: x == y or x === y by the two words, and for two
// objects by their pointers, found as objectOf finds an object's. What
// most comparisons meet is inline -- one word, a number or an object; two
// words, numbers or not -- and the rest out of line: two strings, the
// constants a word may be, loose equality's null and undefined. All of it
// inline had made the comparison 500 bytes a site, of the code's hottest,
// whose size decides how much of it the op cache holds.
func (c *compiler) eqTagged(v *ssa.Value, guard guardTo, to *target) {
	if (v.Op == ssa.OpEqWord || v.Index == 1) && c.strictConst(v, guard, to) {
		return
	}
	x, y := v.Args[0], v.Args[1]
	t := c.tests(to, true)
	yes, no := t.yes, t.no
	differ, number := c.a.NewLabel(), c.a.NewLabel()
	exit := c.stubLabel(v.State, exitKind(v.Aux))
	if c.enc.CallGo != 0 && exitKind(v.Aux) == abi.ExitHost {
		// What native code does not compare Go does (ssa.GoEqual), out
		// of line; what it refuses leaves.
		stub := exit
		exit = c.a.NewLabel()
		c.addCold(amd64Cold{kind: amd64ColdEqGo, v: v, l0: exit, l1: stub, l2: yes, l3: no})
	}
	wx, wy := c.gpr(x, scratchA), c.gpr(y, scratchB)
	c.a.Op(amd64.Cmp, wx, wy, true)
	c.a.Jcc(amd64.CondNE, differ)
	// One word: a number (NaN unequal to itself), objects, or, out of
	// line, a primitive or strings.
	c.cmpWord(wx, abi.NumberLimit)
	c.a.Jcc(amd64.CondB, number)
	// The words are one: x's an object's or a string's is y's too.
	notObject := c.a.NewLabel()
	c.cmpWord(wx, c.enc.Object)
	c.a.Jcc(amd64.CondNE, notObject)
	if c.knownReference(v, x, guard) {
		c.a.MovQToX(xScratch1, scratchC)
		if c.knownReference(v, y, guard) {
			c.a.MovQFromX(scratchA, xScratch1)
			c.a.Op(amd64.Cmp, scratchA, scratchC, true)
			c.a.Jcc(amd64.CondE, yes)
			c.a.Jmp(no)
		}
	}
	// Two strings, inline as far as one string, which an interned
	// property name or literal compared with itself is; their lengths and
	// units out of line, with every other word's constants.
	c.a.Bind(notObject)
	for _, w := range [2]uint64{c.enc.Null, c.enc.Undefined} {
		// x === undefined, which most tests of a value against one are.
		c.cmpWord(wx, w)
		c.a.Jcc(amd64.CondE, yes)
	}
	notString, units := c.a.NewLabel(), c.a.NewLabel()
	c.cmpWord(wx, c.enc.String)
	c.a.Jcc(amd64.CondNE, notString)
	if c.knownReference(v, x, guard) {
		c.a.MovQToX(xScratch1, scratchC)
		if c.knownReference(v, y, guard) {
			c.a.MovQFromX(scratchA, xScratch1)
			c.a.Op(amd64.Cmp, scratchA, scratchC, true)
			c.a.Jcc(amd64.CondE, yes)
			c.a.Jmp(units)
			c.addCold(amd64Cold{kind: amd64ColdEqStringUnits, l0: units, l1: exit, l2: yes, l3: no})
		}
	}
	c.addCold(amd64Cold{kind: amd64ColdEqNotString, v: v, l0: notString, l1: exit, l2: yes})
	c.a.Bind(number)
	c.a.MovQToX(xScratch0, wx)
	c.a.SSEOp(amd64.UcomiSD, xScratch0, xScratch0)
	c.a.Jcc(amd64.CondP, no)
	c.a.Jmp(yes)
	// Two words: two numbers compare as numbers; anything else is
	// strictly unequal. Loosely, null and undefined equal each other and
	// an object with [[IsHTMLDDA]] alone, with nothing converted, and two
	// booleans are as strictly: x == false of a boolean x, which had left
	// for Go each time x was true; any other two are Go's -- out of line.
	c.a.Bind(differ)
	other := no
	if v.Index != 1 {
		loose := c.a.NewLabel()
		other = loose
		gl, gf := encodeGuard(v, guard)
		c.addCold(amd64Cold{kind: amd64ColdEqLoose, v: v, l0: loose, l1: exit, l2: yes, l3: no, l4: gl, flags: gf})
	}
	c.cmpWord(wx, abi.NumberLimit)
	c.a.Jcc(amd64.CondAE, other)
	c.cmpWord(wy, abi.NumberLimit)
	c.a.Jcc(amd64.CondAE, other)
	c.a.MovQToX(xScratch0, wx)
	c.a.MovQToX(xScratch1, wy)
	c.a.SSEOp(amd64.UcomiSD, xScratch0, xScratch1)
	c.jumpIfEqual(t)
	c.setBool(v, to, t, 1)
}

// truth computes JavaScript truthiness for the kinds the slot IR decides it
// for, exiting for the rest: a number, an object, a boolean and null inline,
// as most tests meet them, the rest out of line.
func (c *compiler) truth(v *ssa.Value, guard guardTo, to *target) {
	r := c.gpr(v.Args[0], scratchB)
	t := c.tests(to, false)
	number, yes, no := c.a.NewLabel(), t.yes, t.no
	c.a.MovRR(scratchA, r)
	c.a.ShiftImm(amd64.Shr, scratchA, 51, true)
	c.a.OpImm(amd64.Cmp, scratchA, 0x1FFF, false)
	c.a.Jcc(amd64.CondNE, number)
	// A boolean, which most tests meet that are not of numbers; an object,
	// true unless it is Annex B's [[IsHTMLDDA]], through its pointer, where
	// it came from; null.
	for _, w := range [2]struct {
		word uint64
		to   amd64.Label
	}{{c.enc.True, yes}, {c.enc.False, no}} {
		c.cmpWord(r, w.word)
		c.a.Jcc(amd64.CondE, w.to)
	}
	notObject := c.a.NewLabel()
	c.cmpWord(r, c.enc.Object)
	c.a.Jcc(amd64.CondNE, notObject)
	if c.knownReference(v, v.Args[0], guard) {
		c.a.LoadU8(scratchA, scratchC, c.enc.ObjectFlags)
		c.a.OpImm(amd64.And, scratchA, int32(c.enc.FlagHTMLDDA), false)
		c.a.Jcc(amd64.CondNE, no)
		c.a.Jmp(yes)
	}
	c.a.Bind(notObject)
	other := c.a.NewLabel()
	c.cmpWord(r, c.enc.Null)
	c.a.Jcc(amd64.CondE, no)
	c.a.Jmp(other)
	gl, gf := encodeGuard(v, guard)
	c.addCold(amd64Cold{kind: amd64ColdTruthOther, v: v, l0: other, l1: yes, l2: no, l3: gl, flags: gf})
	c.a.Bind(number)
	// A number is true unless zero or NaN: ucomisd sets ZF for zero and for
	// NaN, and PF only for NaN.
	c.a.MovQToX(xScratch0, r)
	c.a.SSEOp(amd64.XorPD, xScratch1, xScratch1)
	c.a.SSEOp(amd64.UcomiSD, xScratch0, xScratch1)
	if to != nil {
		// ZF alone says: NaN sets it too.
		c.jumpIf(t, amd64.CondNE)
		return
	}
	done := c.a.NewLabel()
	c.a.Setcc(amd64.CondNE, scratchA)
	c.a.Setcc(amd64.CondNP, scratchC)
	c.a.Op(amd64.And, scratchA, scratchC, false)
	c.a.MovZX8(scratchA, scratchA)
	c.a.Jmp(done)
	c.a.Bind(yes)
	c.movImm(scratchA, 1)
	c.a.Jmp(done)
	c.a.Bind(no)
	c.movImm(scratchA, 0)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// toInt32 is ToUint32's bits: CVTTSD2SI covers |x| < 2^63; beyond, and for
// NaN and the infinities, a cold path works from the exponent and
// significand.
func (c *compiler) toInt32(v *ssa.Value) {
	xv := v.Args[0]
	if v.Aux == ssa.ToInt32Exact {
		// An int32's number (ssa.ToInt32Exact): truncated.
		c.a.Cvttsd2si(scratchA, c.xmm(xv, xScratch0))
		c.a.MovRR32(scratchA, scratchA)
		return
	}
	slow, back := c.a.NewLabel(), c.a.NewLabel()
	x := c.xmm(xv, xScratch0)
	c.a.Cvttsd2si(scratchA, x)
	c.cmpWord(scratchA, 1<<63)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Bind(back)
	c.a.MovRR32(scratchA, scratchA)
	c.addCold(amd64Cold{kind: amd64ColdToInt32, l0: slow, l1: back, v: xv})
}

// sseOp, aluOp and shiftOp are the instructions for SSA's arithmetic,
// cmpI32 compares an OpCmpI32's operands, 32 bits, a constant as the
// immediate -- the first swapped to the second, the operator mirrored --
// and returns the condition the comparison holds at. It uses scratchA and
// scratchB.
func (c *compiler) cmpI32(v *ssa.Value) amd64.Cond {
	op, x, y := ir.Operator(v.Aux&^ssa.CmpUnsigned), v.Args[0], v.Args[1]
	if x.Op == ssa.OpConstI32 && y.Op != ssa.OpConstI32 {
		x, y, op = y, x, mirrored(op)
	}
	if y.Op == ssa.OpConstI32 {
		c.a.OpImm(amd64.Cmp, c.gpr(x, scratchA), int32(uint32(y.Const.Bits)), false)
	} else {
		c.a.Op(amd64.Cmp, c.gpr(x, scratchA), c.gpr(y, scratchB), false)
	}
	switch op {
	case ir.Eq:
		return amd64.CondE
	case ir.Ne:
		return amd64.CondNE
	}
	return bigCmpCond(op, v.Aux&ssa.CmpUnsigned != 0)
}

// mirrored is the comparison of y and x that op of x and y is.
func mirrored(op ir.Operator) ir.Operator {
	switch op {
	case ir.Lt:
		return ir.Gt
	case ir.Le:
		return ir.Ge
	case ir.Gt:
		return ir.Lt
	case ir.Ge:
		return ir.Le
	}
	return op
}

// bitwise and shift operations.
func sseOp(op ssa.Op) amd64.SSE {
	switch op {
	case ssa.OpAddF64:
		return amd64.AddSD
	case ssa.OpSubF64:
		return amd64.SubSD
	case ssa.OpMulF64:
		return amd64.MulSD
	}
	return amd64.DivSD
}

func aluOp(op ssa.Op) amd64.ALU {
	switch op {
	case ssa.OpAndI32:
		return amd64.And
	case ssa.OpOrI32:
		return amd64.Or
	case ssa.OpAddI32:
		return amd64.Add
	case ssa.OpSubI32:
		return amd64.Sub
	}
	return amd64.Xor
}

func shiftOp(op ssa.Op) amd64.Shift {
	switch op {
	case ssa.OpShlI32:
		return amd64.Shl
	case ssa.OpSarI32:
		return amd64.Sar
	}
	return amd64.Shr
}

// spillOperand is the displacement from the operands' register of x's
// spill slot (spillDisp), where x is in one and in no register: what an
// instruction may read as a memory operand.
func (c *compiler) spillOperand(x *ssa.Value) (int32, bool) {
	if c.isLazy(x) {
		return 0, false
	}
	l, ok := c.loc(x)
	if !ok || l.reg >= 0 || l.spill < 0 {
		return 0, false
	}
	return c.spillDisp(l.spill), true
}

// heapAccess is typed code's heap load or store (ssa's OpHeapLoad,
// OpHeapStore): the byte address, its low bits cleared to the element's
// size and sign-extended, compared unsigned with the heap's length, its
// last operand -- one negative is past any length -- and the element read
// or written at the heap's base, the operand before; out of the heap a
// load gives 0 or NaN and a store does nothing. A store writes no
// pointer: the marking rule is the interpreter's.
func (c *compiler) heapAccess(v *ssa.Value) {
	kind := v.Aux
	size := int32(abi.ElemSize(kind))
	float := kind == abi.ElemFloat32 || kind == abi.ElemFloat64
	out, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Movsxd(scratchA, c.gpr(v.Args[0], scratchA))
	if size > 1 {
		c.a.OpImm(amd64.And, scratchA, -size, true)
	}
	// The length compared and the base added where they are: a register,
	// or a spill slot of the context's own, read as a memory operand
	// (core's memOperand).
	n := len(v.Args)
	if off, ok := c.spillOperand(v.Args[n-1]); ok {
		c.a.CmpMem(scratchA, c.spillBase(), off, true)
	} else {
		c.a.Op(amd64.Cmp, scratchA, c.gpr(v.Args[n-1], scratchC), true)
	}
	c.a.Jcc(amd64.CondAE, out)
	if off, ok := c.spillOperand(v.Args[n-2]); ok {
		c.a.AddMem(scratchA, c.spillBase(), off)
	} else {
		c.a.Op(amd64.Add, scratchA, c.gpr(v.Args[n-2], scratchC), true)
	}
	if v.Op == ssa.OpHeapStore {
		if float {
			x := c.xmm(v.Args[1], xScratch0)
			if kind == abi.ElemFloat64 {
				c.a.StoreSD(scratchA, 0, x)
			} else {
				c.a.Cvtsd2ss(xScratch1, x)
				c.a.MovQFromX(scratchC, xScratch1)
				c.a.Store32(scratchA, 0, scratchC)
			}
		} else {
			x := c.gpr(v.Args[1], scratchC)
			switch size {
			case 1:
				c.a.Store8(scratchA, 0, x)
			case 2:
				c.a.Store16(scratchA, 0, x)
			default:
				c.a.Store32(scratchA, 0, x)
			}
		}
		c.a.Bind(out)
		c.a.Bind(done)
		return
	}
	switch kind {
	case abi.ElemInt8:
		c.a.LoadS8(scratchA, scratchA, 0)
	case abi.ElemUint8:
		c.a.LoadU8(scratchA, scratchA, 0)
	case abi.ElemInt16:
		c.a.LoadS16(scratchA, scratchA, 0)
	case abi.ElemUint16:
		c.a.LoadU16(scratchA, scratchA, 0)
	case abi.ElemFloat32:
		c.a.LoadU32(scratchA, scratchA, 0)
		c.a.MovQToX(xScratch0, scratchA)
		c.a.Cvtss2sd(xScratch0, xScratch0)
	case abi.ElemFloat64:
		c.a.LoadSD(xScratch0, scratchA, 0)
	default:
		c.a.LoadS32(scratchA, scratchA, 0)
	}
	c.a.Jmp(done)
	c.a.Bind(out)
	if float {
		c.movImm(scratchA, math.Float64bits(math.NaN()))
		c.a.MovQToX(xScratch0, scratchA)
	} else {
		c.a.Op(amd64.Xor, scratchA, scratchA, false)
	}
	c.a.Bind(done)
	if float {
		c.setX(v, xScratch0)
	} else {
		c.setG(v, scratchA)
	}
}

// divide32 is typed code's integer division or remainder (ssa's OpDivI32
// ...): the operands widened to 64 bits, sign- or zero-extended, and
// divided there, where no int32's quotient overflows -- MinInt32 / -1 is
// 2^31, whose low half is MinInt32, and MinInt32 % -1 is 0 -- and a zero
// divisor gives 0 without dividing. IDIV and DIV take RDX, the operands'
// base, which is read again after them, as bigDivide's.
func (c *compiler) divide32(v *ssa.Value) {
	signed := v.Op == ssa.OpDivI32 || v.Op == ssa.OpRemI32
	rem := v.Op == ssa.OpRemI32 || v.Op == ssa.OpRemU32
	if !signed && v.Args[1].Op == ssa.OpConstI32 {
		d := uint32(v.Args[1].Const.Bits)
		switch {
		case d == 0:
			c.a.Op(amd64.Xor, scratchA, scratchA, false)
			c.setG(v, scratchA)
			return
		case d == 1:
			if rem {
				c.a.Op(amd64.Xor, scratchA, scratchA, false)
			} else {
				c.a.MovRR32(scratchA, c.gpr(v.Args[0], scratchA))
			}
			c.setG(v, scratchA)
			return
		case d&(d-1) == 0:
			c.a.MovRR32(scratchA, c.gpr(v.Args[0], scratchA))
			if rem {
				c.a.OpImm(amd64.And, scratchA, int32(d-1), false)
			} else {
				c.a.ShiftImm(amd64.Shr, scratchA, uint8(bits.TrailingZeros32(d)), false)
			}
			c.setG(v, scratchA)
			return
		default:
			if m, sh, ok := u32DivMagic(d); ok {
				c.a.MovRR32(scratchA, c.gpr(v.Args[0], scratchA))
				if rem {
					c.a.MovRR32(scratchB, scratchA)
					c.movImm(scratchC, m)
					c.a.Imul(scratchB, scratchC)
					c.a.ShiftImm(amd64.Shr, scratchB, sh, true)
					if d <= math.MaxInt32 {
						c.a.ImulImm(scratchB, scratchB, int32(d), false)
					} else {
						c.movImm(scratchC, uint64(d))
						c.a.Imul32(scratchB, scratchC)
					}
					c.a.Op(amd64.Sub, scratchA, scratchB, false)
				} else {
					c.movImm(scratchB, m)
					c.a.Imul(scratchA, scratchB)
					c.a.ShiftImm(amd64.Shr, scratchA, sh, true)
				}
				c.setG(v, scratchA)
				return
			}
		}
	}
	zero, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.MovRR32(scratchC, c.gpr(v.Args[1], scratchC))
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, zero)
	c.a.MovRR32(scratchA, c.gpr(v.Args[0], scratchA))
	// DIV takes RDX, the operands' base, kept in scratchB meanwhile.
	c.a.MovRR(scratchB, regStack)
	if signed {
		c.a.Movsxd(scratchA, scratchA)
		c.a.Movsxd(scratchC, scratchC)
		c.a.Cqo()
		c.a.Idiv(scratchC)
	} else {
		c.a.Op(amd64.Xor, regStack, regStack, false)
		c.a.Div(scratchC)
	}
	if rem {
		c.a.MovRR(scratchA, regStack)
	}
	c.a.MovRR(regStack, scratchB)
	c.a.Jmp(done)
	c.a.Bind(zero)
	c.a.Op(amd64.Xor, scratchA, scratchA, false)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// roundSD rounds x to an integer in xScratch0, as mode says (RoundFloor,
// RoundCeil, RoundTrunc): SSE4.1's ROUNDSD where the encoding has it
// (abi.Encoding's Round), and otherwise SSE2's alone, as V8's portable
// code and Go's math.Trunc do: x past 2^52 in magnitude -- an integer
// already -- NaN and the infinities as they are; else x truncated to an
// int64 and converted back, which is exact, its sign made x's -- so that
// -0.5 truncates to -0 -- and a floor one less where that is above x, a
// ceiling one more where it is below. x is neither xScratch0 nor
// xScratch2, which it uses with scratchA, B and C.
func (c *compiler) roundSD(x amd64.XReg, mode uint8) {
	if c.enc.Round {
		c.a.RoundSD(xScratch0, x, mode)
		return
	}
	done := c.a.NewLabel()
	c.a.SSEOp(amd64.MovAPD, xScratch0, x)
	c.a.MovQFromX(scratchB, x)
	c.movImm(scratchA, 1<<63-1)
	c.a.Op(amd64.And, scratchA, scratchB, true)
	c.movImm(scratchC, math.Float64bits(1<<52))
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondAE, done)
	c.a.Cvttsd2si(scratchA, x)
	c.a.Cvtsi2sd(xScratch0, scratchA, true)
	c.movImm(scratchC, 1<<63)
	c.a.Op(amd64.And, scratchB, scratchC, true)
	c.a.MovQFromX(scratchA, xScratch0)
	c.a.Op(amd64.Or, scratchA, scratchB, true)
	c.a.MovQToX(xScratch0, scratchA)
	if mode != amd64.RoundTrunc {
		c.movImm(scratchA, math.Float64bits(1))
		c.a.MovQToX(xScratch2, scratchA)
		c.a.SSEOp(amd64.UcomiSD, xScratch0, x)
		if mode == amd64.RoundFloor {
			// Above x: one less.
			c.a.Jcc(amd64.CondBE, done)
			c.a.SSEOp(amd64.SubSD, xScratch0, xScratch2)
		} else {
			// Below x: one more.
			c.a.Jcc(amd64.CondAE, done)
			c.a.SSEOp(amd64.AddSD, xScratch0, xScratch2)
		}
	}
	c.a.Bind(done)
}

// frameCall is a call made from inlined frames whose call of Go writes its
// state (frameCallOut): the state, and its records, frameRecs[lo:hi].
type frameCall struct {
	v      *ssa.Value
	st     *abi.CallState
	lo, hi int
}

// frameCallOut writes, where v is a call made from inlined frames whose
// native path describes its state (frameCalls), that state's records and
// its address in the context (abi.Context's CallState), as the native path
// writes them, for the call of Go to find the frames the call is made from
// by (the VM's jitGoFrameCall). Without it, Go had read the word as the
// last call the run's levels made left it: every level runs in the run's
// context, and a callee's call had written it over.
func (c *compiler) frameCallOut(v *ssa.Value) {
	for _, fc := range c.frameCalls {
		if fc.v == v {
			c.callRecords(v, c.frameRecs[fc.lo:fc.hi])
			c.movImm(scratchA, uint64(uintptr(unsafe.Pointer(fc.st))))
			c.a.Store(regCtx, abi.OffCallState, scratchA)
			return
		}
	}
}
