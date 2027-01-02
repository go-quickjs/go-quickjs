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
// link; at its return (returnNative), the result, and where it goes on in
// callLink.
const (
	callRet     = scratchA
	callClosure = scratchC
	callLink    = scratchB
	retNum      = scratchA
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
	cold []coldEntry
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
	// cursorEnd the code's length where its code ended, its state's
	// address left in scratchB.
	cursorGuard *ssa.Value
	cursorEnd   int
	// stringAddStr is the routine of short additions' sites
	// (stringAddRoutine), once stringAddUsed.
	stringAddStr  amd64.Label
	stringAddUsed bool
	// stringForm is the routine that reads a code unit of a string that is
	// not flat (stringFormUnit), once stringFormUsed.
	stringForm     amd64.Label
	stringFormUsed bool
	// callV is the call being emitted, callTop where it starts: a pool it
	// takes from that ran out is filled by a call of Go, and the call made
	// again from there (refillOnEmpty).
	callV   *ssa.Value
	callTop amd64.Label
	// callSkip is, for a call of a function made from an inlined frame,
	// how deep the frame is inlined (callSkipOf), and 0 otherwise.
	callSkip int
	// allocDone, where not 0, is where `new Array(n)`'s construction goes
	// on once Go has made its array, a length past what a pool's arrays
	// have room for (lengthGuards).
	allocDone amd64.Label
	// tail is where exits that filled records go (recordsTail), if any
	// does; recorded marks the exit being emitted as one.
	tail               amd64.Label
	tailUsed, recorded bool
	// table is where an exit that leaves its frame to Go goes (tableExit),
	// if any does; exits are those exits' descriptions.
	table     amd64.Label
	tableUsed bool
	exits     []*abi.ExitDescriptor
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
	// growing is where the code asks for more of the VM's stack for a call
	// that found no room (growingCall), once one may (noRoom).
	growing     amd64.Label
	growingUsed bool
	// stubSaving is saving for the calls of Go through a routine of their
	// own (abi.Encoding's GoStubs) that save every register (stubSaving's
	// callers), if any makes one.
	stubSaving     amd64.Label
	stubSavingUsed bool
	// refStoring is the routine of the stores of Go-heap pointer words
	// storeRef makes (refStore).
	refStoring     amd64.Label
	refStoringUsed bool
	// rememberObj and elemBarrier are the routines invoking the StickyImmix
	// engine-heap write barriers (ctx.RememberObj and ctx.ElemBarrier).
	rememberObj, elemBarrier         amd64.Label
	rememberObjUsed, elemBarrierUsed bool
	// typedWay are the code's ways to the process's routines for a typed
	// array's element, its read and its write, each for a site that learns
	// and for one that does not (typedOther).
	typedWay     [4]amd64.Label
	typedWayUsed [4]bool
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
	wayMarks       *amd64Ways // what checkWays is to have, or nil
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
	// bodyAt is past enteredAt, where a self-tail-call (tailDeep) resumes
	// in the same frame.
	bodyAt    amd64.Label
	bodyAtSet bool
	// genDone is where a generator's code a loop's step resumed natively
	// goes once the generator finishes (genDone), if its code has a
	// generator entry (ssa.Func's GenEntry).
	genDone     amd64.Label
	genDoneUsed bool
	// ann is what each stretch of the code is for, while Annotate is set.
	ann *annotation
	// coldItems are the cold paths made as items rather than closures
	// (amd64Cold): the k-th nil entry of cold is coldItems[k], emitted in
	// cold's order among the closures, and coldNext the next of them to
	// emit (runCold). The workspace keeps the array, cleared, for the next
	// compile (compileAMD64).
	coldItems []amd64Cold
	coldNext  int
}

// amd64ColdKind is which cold path an amd64Cold is, named for what it
// emits; runCold has each kind's code.
type amd64ColdKind uint8

const (
	amd64ColdBudgetFlush amd64ColdKind = iota
	amd64ColdBudgetStub
	amd64ColdPropMissBool
	amd64ColdTypedStaleArray
	amd64ColdTypedReadOther
	amd64ColdTypedWriteOther
	amd64ColdElemReadTyped
	amd64ColdElemReadArray
	amd64ColdElemCellSlow
	amd64ColdElemWriteSlow
	amd64ColdElemWriteArray
	amd64ColdElemWriteTyped
	amd64ColdElemStoreTyped
	amd64ColdInlineBarrier
	amd64ColdElemStoreBarrier
	amd64ColdElemStoreSlow
	amd64ColdStoreCellEnd
	amd64ColdStoreCellHole
	amd64ColdCallEntryRaise
	amd64ColdEntryPoll
	amd64ColdEdgePollBudget
	amd64ColdEdgePoll
	amd64ColdLeafFail
	amd64ColdPoolRefill
	amd64ColdGrow
	amd64ColdToInt32
	amd64ColdCallGo
	amd64ColdGoRestore
	amd64ColdHolderMega
	amd64ColdHolderScan
	amd64ColdLengthTyped
	amd64ColdLengthArgs
	amd64ColdEqGo
	amd64ColdEqStringUnits
	amd64ColdEqLoose
	amd64ColdTruthOther
	amd64ColdPushGrow
	amd64ColdLengthStale
	amd64ColdStringUnitGo
	amd64ColdStringUTF8
	amd64ColdStringForm
	amd64ColdThinString
	amd64ColdThreeByteUnit
	amd64ColdPopEmpty
	amd64ColdPropNone
	amd64ColdPropPrim
	amd64ColdBranchEdge
	amd64ColdNullish
	amd64ColdMegaProbe
	amd64ColdLinkTo
	amd64ColdWindowLeft
	amd64ColdStrictRope
	amd64ColdPropScan
	amd64ColdTailSelf
	amd64ColdTailGoBuiltin
	amd64ColdTailPoll
	amd64ColdTailLink
	amd64ColdTailWindowRoot
	amd64ColdTailGenericViaFail
	amd64ColdTailGenericRoot
	amd64ColdStringAddSite
	amd64ColdStringAddRoutine
	amd64ColdAddNumbers
	amd64ColdNumberSite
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
//	PropMissBool       v; l1 back
//	TypedStaleArray    v the array; l1 retry; l2 fail if flags != 0; i0 the budget
//	TypedReadOther     v; l1 done, l2 slow, l3 v's exit stub
//	TypedWriteOther    v; l1 done, l2 slow; flags != 0, in xScratch2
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
//	EqLoose            v; l1 exit, l2 yes, l3 no; guard l4
//	TruthOther         v; l1 yes, l2 no; guard l3
//	PushGrow           v, site; l1 back
//	ThreeByteUnit      l1 back, l2 miss
//	StringUnitGo       l1 back; i0 the budget
//	PropNone           l1 found, with no cell (0)
//	PropPrim           v, its Args[1] the primitive receiver, whose realm's
//	                   prototype it probes (probe[0]); l1 found, l2 none
//	BranchEdge         b; i0 which of b's successors the edge goes to (edge)
//	MegaProbe          no l0: bound at probe[i0]; i0 1 a write's, 0 a read's
//	LinkTo             site, nil for the callee the generic check found; op
//	                   the call's GoCallState (linkIn's description); l1
//	                   goCall's call of Go, l2 the call's continuation;
//	                   flags != 0 the callee written to the window's register
//	                   0; i0 the slots the call wrote to the window
//	WindowLeft         i0 the slots the call wrote to the window; l1 where it
//	                   goes
//	StrictRope         v; l1 v's exit stub, l2 yes, l3 no
//	PropScan           v; l1 found; guard l2
//	TailSelf           v the call; l1 shallow, the call made after it; guard l2
//	TailGoBuiltin      l1 v's exit stub, l2 shallow, the call of Go
//	TailPoll           v, whose state the poll exits to; l1 back
//	TailLink           i0 the operands staged; flags&1 the callee CallCallee
//	                   keeps, flags&2 the receiver undefined, neither staged;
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
//	StringForm         l0 stringForm
//	ThinString         l1 again, l2 other; r the string's address, i0 a scratch register
//	AddNumbers         v; l1 call, l2 done
//	NumberSite         v, site; l1 call, l2 done; i0 operand index; flags != 0 replace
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
	safeAtBlock        bool
	l0, l1, l2, l3, l4 amd64.Label
	i0, i1             int32
	safePos            int32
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

// catchStub is the continuation of call, a call of Go, at its state, whose throw
// the frame's handler takes, at label: the frame written as the state
// has it, what was thrown, in the call's keep cell keep, given to the
// handler's register reg, and the code going on at the handler's entry,
// the block to.
type catchStub struct {
	call      *ssa.Value
	state     *ssa.FrameState
	label     amd64.Label
	keep, reg int
	to        *ssa.Block
}

type stub struct {
	key   stubKey
	label amd64.Label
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
			if e, ok := v.(error); ok && (errors.Is(e, ErrLayout) || errors.Is(e, ErrNoCallEntry)) {
				// A word the frame's layout did not lay, or a call whose
				// callee may have no call entry: refused, which the VM's
				// tests fail on.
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
		c.coldItems = g.coldItems[:0]
		c.coldBudget = g.coldBudget[:0]
		c.goFails, c.exits, c.conts = g.goFails[:0], g.exits[:0], g.conts[:0]
		c.labels = slices.Grow(g.labels[:0], numBlocks(f))[:numBlocks(f)]
		defer func() {
			g.labels, g.stubFor, g.cold, g.pool, g.poolTab, g.coldBudget = c.labels[:0], c.stubFor[:0], clearFuncs(c.cold), c.pool[:0], c.poolTab[:0], c.coldBudget[:0]
			// The cold items, cleared so that the workspace
			// keeps none of the compile's values alive; the budget
			// stubs' maps, which stubLabel makes at the first, kept
			// empty.
			clear(c.coldItems)
			clear(c.conts)
			g.coldItems, g.conts = c.coldItems[:0], c.conts[:0]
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
	c.startWays()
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
		c.expectGoStates(c.countMainGoStates())
	}
	emit := c.emitOrder()
	filled := c.opts.Fill != 0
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
			}
		}
		var next *ssa.Block
		if i+1 < len(emit) {
			next = emit[i+1]
		}
		if filled && c.opts.Fill.fills(i) {
			next = nil // filling follows
		}
		c.block(b, next)
		c.endTold(b, next)
		if filled {
			c.fillBlock(i, len(emit))
		}
	}
	// What is laid from here on is of no place until it says of which (runCold,
	// addColdFunc): a call of Go at none has no map, which finishCalls refuses.
	c.safePos, c.safeAtBlock = -1, false
	c.a.MarkPadJCCEnd(hasLoop)
	if filled {
		c.filled = filling{cold: c.a.Len()}
	}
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
		if filled {
			c.fillCold()
		}
	}
	stubs, wraps := len(c.stubFor), len(c.c2Wraps)
	// The cold paths, in the order they were added, with room for their
	// calls' of Go states reserved (countColdGoStates).
	if nGo := c.countColdGoStates(); nGo > 0 {
		c.expectGoStates(nGo)
	}
	for i := 0; i < len(c.cold); i++ {
		c.markCold(i)
		c.coldPath(i)
		if filled {
			c.fillCold()
		}
	}
	c.tagCold()
	// The continuations of calls of Go at handlers (catchStub), the cold
	// code's among them.
	for _, k := range c.catches {
		c.a.Bind(k.label)
		c.mark("catch")
		c.catchTo(k)
		if filled {
			c.fillCold()
		}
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
		if filled {
			c.fillCold()
		}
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
		c.a.CmpMem8(scratchC, abi.OffGoCallBigOff, 0)
		c.a.Jcc(amd64.CondNE, c.live)
		c.liveCall(c.enc.BigFast)
	}
	if c.growingUsed {
		c.a.Bind(c.growing)
		c.mark("routine growing")
		c.growingCall()
	}
	if c.callingUsed {
		// Laid out just before saving, which it goes on to.
		c.a.Bind(c.calling)
		c.mark("routine calling")
		c.a.Store(regCtx, abi.OffGoState, scratchC)
		c.a.Store(regCtx, abi.OffFrameMap, scratchC)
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
	if c.rememberObjUsed {
		c.a.Bind(c.rememberObj)
		c.mark("routine rememberObj")
		c.rememberObjRoutine()
	}
	if c.elemBarrierUsed {
		c.a.Bind(c.elemBarrier)
		c.mark("routine elemBarrier")
		c.elemBarrierRoutine()
	}
	for i, to := range [4]uint64{c.enc.TypedRead[0], c.enc.TypedRead[1], c.enc.TypedWrite[0], c.enc.TypedWrite[1]} {
		if c.typedWayUsed[i] {
			c.a.Bind(c.typedWay[i])
			c.mark("routine typedElement")
			c.a.JmpLabelMem(c.poolLabel(to))
		}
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
	c.endWays()
	if c.c2Bad != nil {
		c.a.Binds, c.a.Leaves, c.a.JumpLog = nil, nil, nil
		if off := c.c2Check(); len(off) > 0 {
			return nil, off, nil
		}
	}
	c.makeMaps()
	if c.ways != nil {
		c.waysIn(entries, callAt, lazyAt, resumeAt, genAt, tailAt)
		c.checkWays()
	}
	c.lap(PhaseEmit)
	bytes, err := c.a.Finish()
	if err != nil {
		return nil, nil, err
	}
	var jumps *Filled
	if filled {
		jumps = c.filledJumps(c.a.Moved, func(l int32) int { return c.a.Offset(amd64.Label(l)) })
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
	return &Code{Bytes: bytes, Entries: entries, CallEntry: callAt, Resume: resumeAt, Lazy: lazyAt, NoElements: c.noElements || c.f.NoElements, Cells: c.cells, Bindings: c.f.Bindings, Broken: c.broken, Inside: c.inside, InsideCases: c.insideCases, GenEntry: genAt, TailEntry: tailAt, Text: c.a.Moved(text), Exits: keptExits(c.exits, w != nil),
		Calls: c.calls, Frame: c.exitLayout(), Spills: c.spills, Snapshot: c.snapshotSlots(c.savingUsed || c.stubSavingUsed), FramePast: c.pastStack(), EntryHomes: c.entryHomes(), GoCalls: c.goCalls, Marks: marks, Listing: listing, C2Loops: c2Loops, RegBudgets: c.regBudgets(), Filled: jumps, core: c.core}, nil, nil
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
	c.a.LoadSDLabel(d, c.poolLabel(numberConst(v)))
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
func (c *compiler) slotAddr(slot int, scratch amd64.Reg) (amd64.Reg, int32) {
	off := c.enc.NumOffset
	if h, ok := c.regHome(slot); ok {
		// A register's home, past the frame's values (layRegHomes).
		return regStack, int32(h)*c.enc.ValueSize + off
	}
	switch {
	case slot < c.f.FrameLocals:
		return regLocals, int32(slot)*c.enc.ValueSize + off
	case slot == c.f.ThisSlot:
		// A derived constructor's this binding, its header's.
		return c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis+off)
	case slot < c.f.Locals-c.f.Scratch:
		c.a.Load(scratch, c.kvr(), c.hvo(abi.LevelUpvalues))
		c.a.LoadU32(scratch, scratch, int32(slot-c.f.FrameLocals)*4)
		c.refToPtr(scratch, refReg(scratch))
		c.a.LoadU32(scratch, scratch, c.enc.HeaderAux32)
		c.refToPtr(scratch, refReg(scratch))
		return scratch, 0
	}
	// An operand's, or, below Locals, a register program's scratch slot
	// (ssa.Func's Scratch): the context's Stack is past those, which are
	// past the window.
	return regStack, int32(c.f.SlotAt(slot)-c.f.Locals)*c.enc.ValueSize + off
}

// slotSource puts in dst a slot's source (ssa's origin.go): the address
// of its value -- a local's or an operand's in the frame, the receiver's in
// the context, a captured binding's in its cell.
func (c *compiler) slotSource(slot int, dst amd64.Reg) {
	base, disp := c.slotAddr(slot, dst)
	c.a.Lea(dst, base, disp-c.enc.NumOffset)
}

// cellWord returns the base and displacement of a word in cell. A local's
// address is a displacement from the window itself.
func (c *compiler) cellWord(cell *ssa.Value, off int32, scratch amd64.Reg) (amd64.Reg, int32) {
	if cell.Op == ssa.OpLocalCell {
		return regLocals, int32(cell.Index)*c.enc.ValueSize + off
	}
	return c.gpr(cell, scratch), off
}

// gpr returns a register holding v's word, loading a spilled or lazy value
// into scratch. An object's address (heapObject) is addr's.
func (c *compiler) gpr(v *ssa.Value, scratch amd64.Reg) amd64.Reg {
	if v.Type == ssa.Ptr && heapObject(v) {
		panic(fmt.Sprintf("mir: %v read as a word, not as an object's address", v))
	}
	return c.gprOf(v, scratch)
}

func (c *compiler) gprOf(v *ssa.Value, scratch amd64.Reg) amd64.Reg {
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
	if isWideInt(v) {
		c.spillLoadWide(scratch, l.spill)
		return scratch
	}
	if k, ok := c.keptAt(v); ok {
		c.a.Load(scratch, c.kvr(), c.keepDisp(k))
		return scratch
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
	if isWideInt(v) {
		c.spillLoadWide(dst, c.locAt(v).spill)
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
	if isWideInt(v) {
		c.spillStoreWide(l.spill, src)
		return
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

// A spill slot is a slot of the frame, past its values and its registers'
// homes, at a displacement from the operands' register (spillDisp).

// spillBase is the operands' register, held in SI through a loan of DX.
func (c *compiler) spillBase() amd64.Reg {
	if c.stackLent {
		return regLocals
	}
	return regStack
}

// spillLoad loads spill slot's word into dst.
func (c *compiler) spillLoad(dst amd64.Reg, slot int) {
	c.loadsSlots(slot, 1)
	c.a.Load(dst, c.spillBase(), c.spillDisp(slot))
}

// spillStore stores src to spill slot.
func (c *compiler) spillStore(slot int, src amd64.Reg) {
	c.a.Store(c.spillBase(), c.spillDisp(slot), src)
	c.storedSlots(slot, 1)
}

// spillLoadWide reconstructs a raw 64-bit integer spilled across two
// consecutive zero-extended 32-bit half slots [slot, slot+1] into dst
// without clobbering any other register.
func (c *compiler) spillLoadWide(dst amd64.Reg, slot int) {
	c.loadsSlots(slot, 2)
	c.a.LoadU32(dst, c.spillBase(), c.spillDisp(slot+1))
	c.a.ShiftImm(amd64.Shl, dst, 32, true)
	c.a.OpMem(amd64.Or, dst, c.spillBase(), c.spillDisp(slot), true)
}

// spillStoreWide stores a raw 64-bit integer src across two consecutive
// zero-extended 32-bit half slots [slot, slot+1] so neither slot can decode
// as a 0xFFF9 heap reference, preserving src and clobbering no other register.
func (c *compiler) spillStoreWide(slot int, src amd64.Reg) {
	c.a.Store32(c.spillBase(), c.spillDisp(slot), src)
	c.a.StoreImm32(c.spillBase(), c.spillDisp(slot)+4, 0)
	c.a.ShiftImm(amd64.Ror, src, 32, true)
	c.a.Store32(c.spillBase(), c.spillDisp(slot+1), src)
	c.a.StoreImm32(c.spillBase(), c.spillDisp(slot+1)+4, 0)
	c.storedSlots(slot, 2)
	c.a.ShiftImm(amd64.Ror, src, 32, true)
}

// spillLoadSD loads spill slot's double into dst.
func (c *compiler) spillLoadSD(dst amd64.XReg, slot int) {
	c.loadsSlots(slot, 1)
	c.a.LoadSD(dst, c.spillBase(), c.spillDisp(slot))
}

// spillStoreSD stores src's double to spill slot.
func (c *compiler) spillStoreSD(slot int, src amd64.XReg) {
	c.a.StoreSD(c.spillBase(), c.spillDisp(slot), src)
	c.storedSlots(slot, 1)
}

// materialize computes a lazy value's word into dst.
func (c *compiler) materialize(v *ssa.Value, dst amd64.Reg) {
	switch v.Op {
	case ssa.OpToInt32:
		c.toInt32(v, dst)
	case ssa.OpBoxObject:
		c.ptrToRef(dst, c.addr(v.Args[1], dst))
		c.a.OpMem(amd64.Or, dst, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
	case ssa.OpLoadCell:
		c.movImm(dst, c.exitConstWord(v))
	case ssa.OpConst:
		c.movImm(dst, c.constWord(v.Const))
	case ssa.OpConstSource:
		if v.Aux < 0 {
			c.movImm(dst, 0)
		} else {
			c.slotSource(v.Aux, dst)
		}
	case ssa.OpObjectOf, ssa.OpArrayOf, ssa.OpIndexedOf:
		base, off := c.slotAddr(v.Args[0].Aux, dst)
		c.a.LoadU32(dst, base, off)
		c.refToPtr(dst, refReg(dst))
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
		base, disp := c.slotAddr(v.Aux, dst)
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

// edgeSpare has a poll that found the budget spent give another in place of the
// call of Go that follows, where the last was not long ago (abi.EdgeTicks).
// spent jumps to its label where something else than counting ended the budget,
// and leaves the counter's address in scratchB; give gives the budget, whose
// credit the clock of back edges has then, and goes on. Where the call is made
// the counter's low half is the runtime's stamp for the next. It uses every
// scratch register.
func (c *compiler) edgeSpare(spent func(poll amd64.Label), give func()) {
	if c.enc.EdgeClock == abi.EdgeClockNone || c.enc.CallGo == 0 {
		return
	}
	poll, late, stamp := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	spent(poll)
	switch c.enc.EdgeClock {
	case abi.EdgeClockStopped:
		c.movImm(scratchA, 1<<20)
	case abi.EdgeClockCredit:
		c.a.LoadU32(scratchA, scratchB, abi.EdgeCreditDisp)
		c.a.ShiftImm(amd64.Shl, scratchA, abi.EdgeCreditShift, false)
	default:
		// It writes RAX, scratchA, and RDX.
		c.a.MovRR(scratchC, amd64.RDX)
		c.a.Rdtsc()
		c.a.MovRR(amd64.RDX, scratchC)
		if c.enc.EdgeClock == abi.EdgeClockCoarse {
			c.a.OpImm(amd64.And, scratchA, -1<<20, false)
		}
	}
	c.a.OpImm(amd64.Or, scratchA, 1, false)
	c.a.LoadU32(scratchC, scratchB, abi.EdgeStampDisp)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, stamp)
	c.a.Op(amd64.Sub, scratchA, scratchC, false)
	c.a.OpImm(amd64.Sub, scratchA, abi.EdgeTickLeast, false)
	c.a.OpImm(amd64.Cmp, scratchA, abi.EdgeTicks, false)
	c.a.Jcc(amd64.CondAE, late)
	c.a.Load(scratchA, scratchB, abi.EdgeCreditDisp)
	c.a.OpImm(amd64.Add, scratchA, abi.EdgeBudget, true)
	c.a.Store(scratchB, abi.EdgeCreditDisp, scratchA)
	give()
	c.a.Bind(late)
	c.a.Op(amd64.Add, scratchA, scratchC, false)
	c.a.OpImm(amd64.Add, scratchA, abi.EdgeTickLeast, false)
	c.a.Bind(stamp)
	c.a.Store32(scratchB, abi.EdgeStampDisp, scratchA)
	c.a.Bind(poll)
}

// memorySpare is edgeSpare of a budget in memory, going on at on. The counts
// alone leave it 0; a host's stop, which writes 0, is one below by the next. A
// stop written between that count and the look here is lost with the budget:
// the next poll asks for the stop itself (the VM's checkInterruptNow).
func (c *compiler) memorySpare(on amd64.Label) {
	c.edgeSpare(func(poll amd64.Label) {
		c.a.Load(scratchB, regCtx, abi.OffBackEdges)
		c.a.CmpMemImm8(scratchB, 0, 0)
		c.a.Jcc(amd64.CondNE, poll)
	}, func() {
		c.a.StoreImm(scratchB, 0, abi.EdgeBudget)
		c.a.Jmp(on)
	})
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
// blocks of the cold paths' states are made at (expectGoStates). It may be
// short -- the closures and other kinds make states too, and the slab
// grows for them -- or over, where a kind makes none (no CallGo).
func (c *compiler) countColdGoStates() int {
	n := 0
	for i := range c.coldItems {
		switch c.coldItems[i].kind {
		case amd64ColdEntryPoll, amd64ColdEdgePoll, amd64ColdEdgePollBudget, amd64ColdC2Poll, amd64ColdAddRoom, amd64ColdPoolRefill, amd64ColdElemStoreSlow, amd64ColdElemWriteSlow, amd64ColdElemCellSlow, amd64ColdTypedStaleArray, amd64ColdCallGo, amd64ColdEqGo, amd64ColdLengthStale, amd64ColdStringUnitGo, amd64ColdPushGrow, amd64ColdStrictRope, amd64ColdTailPoll, amd64ColdStringAddSite, amd64ColdKeyFill, amd64ColdModGo, amd64ColdRandomFill, amd64ColdPowGo, amd64ColdStringAbsent, amd64ColdNumberGo, amd64ColdIterClose:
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

// addColdFunc appends the cold path that fn emits, a closure, with what it is
// emitted by: the place it is appended at (safePos), whose live values the map of
// a call of Go that it makes is to name, and whether a split value is read from
// its slot there (exitView). coldPath keeps the budget.
func (c *compiler) addColdFunc(fn func()) {
	c.cold = append(c.cold, coldEntry{fn: fn, pos: int32(c.safePos), atBlock: c.safeAtBlock, view: c.exitView})
}

// addCold appends cold path item: a nil entry in cold, which keeps its
// place among the closures (and its budget, setBudget), and the item in
// coldItems.
func (c *compiler) addCold(item amd64Cold) {
	item.safePos = int32(c.safePos)
	item.safeAtBlock = c.safeAtBlock
	c.cold = append(c.cold, coldEntry{})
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
	if p := c.cold[i]; p.fn != nil {
		c.lay(p)
		return
	}
	it := c.coldItems[c.coldNext]
	c.coldNext++
	prevPos, prevBlock := c.safePos, c.safeAtBlock
	defer func() { c.safePos, c.safeAtBlock = prevPos, prevBlock }()
	switch it.kind {
	case amd64ColdEdgePoll, amd64ColdEdgePollBudget, amd64ColdC2Poll:
		// Past the edge's moves: what lives into the header, its phis
		// among it.
		c.safePos, c.safeAtBlock = c.bstart[it.b.ID], true
	default:
		// Where it was added: its value may be another's operand, a typed
		// array read long after it was found to be one, or a branch's test.
		c.safePos, c.safeAtBlock = int(it.safePos), it.safeAtBlock
	}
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
	case amd64ColdPropMissBool:
		c.a.Bind(it.l0)
		c.movImm(scratchA, 1)
		c.setG(it.v, scratchA)
		c.a.Jmp(it.l1)
	case amd64ColdTypedStaleArray:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		c.storeGoArgAddr(0, it.v, scratchA)
		if it.flags != 0 {
			to := it.l2
			c.goSaving(uint64(ssa.GoTypedView), &to)
		} else {
			c.goSaving(uint64(ssa.GoTypedView), nil)
		}
		c.a.Jmp(it.l1)
		c.setCtx(saved)
	case amd64ColdTypedReadOther:
		c.a.Bind(it.l0)
		c.typedReadOther(it.v, it.l1, it.l2, it.l3, xScratch0)
	case amd64ColdTypedWriteOther:
		c.a.Bind(it.l0)
		c.typedWriteOther(it.v, it.l1, it.l2, it.flags != 0)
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
		c.element(it.v.Args[0], it.v.Args[1], guard)
		c.a.MovQToX(xScratch0, scratchB)
		c.a.Jmp(it.l1)
	case amd64ColdElemCellSlow:
		c.a.Bind(it.l0)
		c.storeGoArgAddr(0, it.v.Args[0], scratchA)
		c.keyBits(it.v.Args[1])
		c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, scratchA)
		stub := it.l2
		c.goSaving(uint64(ssa.GoElemCell), &stub)
		if c.elemWord(it.v) {
			c.movImm(scratchB, c.constWord(ir.Value{Kind: ir.Undefined}))
		} else {
			c.movImm(scratchA, c.enc.UndefinedCell)
		}
		c.a.Jmp(it.l1)
	case amd64ColdElemWriteSlow:
		c.a.Bind(it.l0)
		stub := it.l2
		c.storeGoArgAddr(0, it.v.Args[0], scratchA)
		c.keyBits(it.v.Args[1])
		c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, scratchA)
		c.a.MovQFromX(scratchA, c.xmm(it.v.Args[2], xScratch0))
		c.a.Store(regCtx, abi.OffGoArgs+2*goArgSize+goArgNum, scratchA)
		// The site's cell, or 0, which Go learns in that the number went
		// over what is none (abi.TypedCellOver).
		c.movImm(scratchA, uint64(ssa.TypedCellOf(it.v)))
		c.a.Store(regCtx, abi.OffGoArgs+3*goArgSize+goArgRef, scratchA)
		if it.v.Index != ssa.StoreFresh && c.f.ArrayProtos[0].Object != 0 {
			c.goAppending(&stub)
		} else {
			c.goSaving(uint64(ssa.GoElemWrite)|uint64(it.v.Index&ssa.StoreFresh)<<abi.GoOpIndexShift, &stub)
		}
		c.a.Jmp(it.l1)
	case amd64ColdElemWriteArray:
		fail := guardLabel(c, it.l2)
		c.a.Bind(it.l0)
		c.a.TestMem8(c.addr(it.v.Args[0], scratchC), c.enc.ObjectFlags, c.enc.FlagShared)
		fail.jump(amd64.CondNE)
		at := c.element(it.v.Args[0], it.v.Args[1], fail)
		c.boxF64(c.xmm(it.v.Args[2], xScratch0), scratchB)
		c.elementStore(at)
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
	case amd64ColdInlineBarrier:
		// The owner in scratchA was not logged. Only a reference
		// stored in it needs the collector told of the owner.
		c.a.Bind(it.l0)
		c.a.MovRR(scratchB, it.r)
		// Sign-extend the prefix so the comparison with 0xfff9
		// takes a small immediate on both machines.
		c.a.ShiftImm(amd64.Sar, scratchB, 48, true)
		c.a.OpImm(amd64.Cmp, scratchB, int32(int16(c.enc.HeapRefPrefix)), false)
		c.a.Jcc(amd64.CondNE, it.l1)
		c.ptrToRef(scratchC, scratchA)
		c.heapRememberObjTo(it.l1)
	case amd64ColdElemStoreBarrier:
		// The store of a reference whose elements' store the collector may
		// have to be told of, the element's address in scratchA.
		c.a.Bind(it.l0)
		c.a.MovRR(scratchC, scratchA)
		c.a.LoadU32(scratchA, c.addr(it.v.Args[0], scratchA), c.enc.ArrElems)
		c.refToPtr(scratchB, refA)
		c.a.Op(amd64.Sub, scratchC, scratchB, true)
		c.a.ShiftImm(amd64.Shr, scratchC, 3, true)
		c.a.OpImm(amd64.Sub, scratchA, c.enc.ValueArrayHdrSize/8, true)
		c.heapElemBarrierNoTag(refA, scratchC)
		c.a.Jmp(it.l1)
	case amd64ColdElemStoreSlow:
		// Any other store Go makes if it can (ssa.GoElemStore): the array,
		// the key and the value's words in the context's GoArgs.
		v := it.v
		x := v.Args[2]
		stub := it.l2
		c.a.Bind(it.l0)
		c.storeGoArgAddr(0, v.Args[0], scratchA)
		c.keyBits(v.Args[1])
		c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, scratchA)
		var w amd64.Reg
		if remat(x) {
			c.materialize(x, scratchA)
			w = scratchA
		} else {
			w = c.gpr(x, scratchA)
		}
		c.a.Store(regCtx, abi.OffGoArgs+2*goArgSize+goArgNum, w)
		// The site's cell, or 0, which Go sets the bit of a BigInt typed
		// array's element type in (ssa.GoElemStore).
		c.movImm(scratchA, uint64(ssa.TypedCellOf(v)))
		c.storeGoArgPtr(3, scratchA)
		c.goSaving(uint64(ssa.GoElemStore)|uint64(v.Index&ssa.StoreFresh)<<abi.GoOpIndexShift, &stub)
		c.a.Jmp(it.l1)
	case amd64ColdStoreCellEnd:
		fail := guardLabel(c, it.l2)
		c.a.Bind(it.l0)
		fail.jump(amd64.CondNE)
		if i, ok := dispIndex(it.v.Args[1]); ok {
			c.movImm(scratchA, uint64(i)) // compared in memory (elementLen)
		}
		c.addrInto(it.v.Args[0], scratchC)
		c.arrayGuards(scratchC, c.f.ArrayProtos, fail)
		c.roomFor(fail)
		c.appendCellAt()
		c.a.Jmp(it.l1)
	case amd64ColdStoreCellHole:
		fail := guardLabel(c, it.l2)
		c.a.Bind(it.l0)
		c.arrayGuards(c.addr(it.v.Args[0], scratchC), c.f.ArrayProtos, fail)
		c.a.Jmp(it.l1)
	case amd64ColdWindowHighWater:
		// A generic call's window past its callee's parameters
		// (genWindowSetup): the high water raised past it.
		locals, t := amd64.Reg(it.op), it.r
		c.a.Bind(it.l0)
		c.a.Load(t, regCtx, abi.OffStackBase)
		c.a.MovRR(scratchA, locals)
		c.a.Op(amd64.Sub, scratchA, t, true)
		c.a.ShiftImm(amd64.Shr, scratchA, c.valueShift(), true)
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
		c.memorySpare(it.l1)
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
		c.edgeSpare(func(poll amd64.Label) {
			// Spent by its turns, and the count in memory, which the
			// register was loaded from, not written by a stop since. A
			// check Go made due leaves 1 there, and no stamp.
			c.a.Op(amd64.Test, r, r, true)
			c.a.Jcc(amd64.CondNE, poll)
			c.a.Load(scratchB, regCtx, abi.OffBackEdges)
			c.a.CmpMemImm8(scratchB, 0, 0)
			c.a.Jcc(amd64.CondLE, poll)
		}, func() {
			c.movImm(r, abi.EdgeBudget)
			c.a.Jmp(it.l1)
		})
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
		c.memorySpare(it.l1)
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
	case amd64ColdPoolRefill:
		c.a.Bind(it.l0)
		if it.op == 0 {
			// The one the construction found (constructRoot), and the
			// function it constructs with, whose objects' room Go learns.
			c.a.Load(scratchA, regCtx, abi.OffCallPool)
			c.a.Store(regCtx, abi.OffGoArgs+goArgRef, scratchA)
			c.a.LoadU32(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgRef, scratchA)
		} else {
			c.storeImm(regCtx, abi.OffGoArgs+goArgRef, it.op, scratchA)
		}
		c.callGo(it.v, uint64(ssa.GoRefill), 0)
		c.a.Load(scratchB, regCtx, abi.OffGoStatus)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		slow := it.l1
		if it.flags != 0 {
			slow = c.stubLabel(it.v.State, exitKind(it.v.Aux))
		}
		c.a.Jcc(amd64.CondNE, slow)
		c.a.Jmp(it.l2)
	case amd64ColdGrow:
		c.a.Bind(it.l0)
		if it.r != scratchB {
			c.a.MovRR(scratchB, it.r)
		}
		c.a.LeaLabel(scratchA, it.l1)
		c.a.LeaLabel(scratchC, it.l2)
		c.a.Jmp(c.growing)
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
		c.goFrames = nil
		c.a.Jmp(it.l1)
	case amd64ColdGoRestore:
		c.refused()
		c.a.Bind(it.l0)
		c.goRestoreSaves(it.v, it.flags, true)
		c.a.Jmp(it.l1)
	case amd64ColdC2Poll:
		c.c2Cold(&it)
	case amd64ColdAddRoom:
		c.a.Bind(it.l0)
		c.addRoom(it.v, it.add, it.l2)
		c.a.Jmp(it.l1)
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
			c.functionLength(v, it.l1, it.l2, guard)
		}
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassTypedArray), false)
		if v.Index&ssa.LengthOfArguments != 0 && v.IC != nil && len(v.IC.Cases) != 0 && c.enc.ClassArguments != 0 {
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
			// An encoding with no typed arrays.
			if to, ok := guard.label(); ok {
				c.a.Jmp(to)
			}
			return
		}
		retry, stale := c.a.NewLabel(), c.a.NewLabel()
		c.a.Bind(retry)
		c.typedView(scratchC, scratchA, stale, guard)
		// Where the copy's is no length to give -- a view detached or out
		// of its buffer, one another agent may grow, one with a length
		// property of its own -- Go's.
		c.a.TestMem8(scratchC, c.enc.TypedKind+2, 1)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchC, scratchC, c.enc.TypedLength)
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
		c.a.Store(regCtx, abi.OffGoArgs+goArgNum, scratchC) // as storeGoArgAddr
		guard := c.decodeGuard(it.v, it.l2, it.flags)
		if to, ok := guard.label(); ok {
			c.goSaving(uint64(ssa.GoTypedView), &to)
		} else {
			c.goSaving(uint64(ssa.GoTypedView), nil)
		}
		// The typed array again, which Go leaves where it was.
		c.a.Load(scratchC, regCtx, abi.OffGoArgs+goArgNum)
		c.a.Jmp(it.l1)
		c.setCtx(saved)
	case amd64ColdStringUnitGo:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		if stub := c.enc.GoStubs[abi.GoStubCharCode]; stub != 0 && len(c.usedRegs(c.gprs, false))+len(c.usedRegs(c.fprs, true)) <= 2*(abi.MaxGoArgs-2) {
			strSlot := abi.OffGoArgs + int32(abi.MaxGoArgs-2)*goArgSize
			idxSlot := abi.OffGoArgs + int32(abi.MaxGoArgs-1)*goArgSize
			c.storeGoArgStr(abi.MaxGoArgs-2, scratchC, scratchB)
			c.a.Store(regCtx, idxSlot+goArgNum, scratchA)
			c.mathStubSaving(stub)
			c.a.StoreImm(regCtx, strSlot+goArgNum, 0)
			c.a.Load(scratchA, regCtx, idxSlot+goArgNum)
		} else {
			c.storeGoArgStr(0, scratchC, scratchB)
			c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, scratchA)
			c.goSaving(uint64(ssa.GoCharCode), nil)
			c.a.Load(scratchA, regCtx, abi.OffGoArgs+goArgNum)
		}
		c.a.Jmp(it.l1)
		c.setCtx(saved)
	case amd64ColdStringUTF8:
		// Out-of-line read of a unit of a string that is not flat ASCII: a
		// flattened rope's, of the string it leads to; a flat string's of its
		// cached units or of three-byte WTF-8; any other form's by the routine
		// that the code's sites share (stringFormUnit).
		// Entry: scratchB = string cage ptr, scratchC = Kind, scratchA = index (< Length),
		// xScratch0 = string Ref.
		// On miss, jumps to guard/slow with scratchC = string Ref and scratchA = index.
		miss := c.decodeGuard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		flat, other := c.a.NewLabel(), c.a.NewLabel()
		c.a.OpImm(amd64.Cmp, scratchC, int32(abi.StrKindThin), false)
		c.a.Jcc(amd64.CondNE, flat)
		c.a.LoadU32(scratchC, scratchB, abi.StrThinTo)
		c.refToPtr(scratchB, refC)
		c.a.LoadU8(scratchC, scratchB, c.enc.HeaderKind)
		c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.KindFlatASCII), false)
		c.a.Jcc(amd64.CondNE, flat)
		c.a.LeaIdx(scratchB, scratchB, scratchA, 1, c.enc.StringHdrSize)
		c.a.LoadU8(scratchA, scratchB, 0)
		c.a.Jmp(it.l1)
		c.a.Bind(flat)
		c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.KindFlatASCII+1), false) // heap.KindFlatUTF8String
		c.a.MovQFromX(scratchC, xScratch0)                                  // restore sRef (preserves flags)
		c.a.Jcc(amd64.CondNE, other)
		threeByte := c.a.NewLabel()
		c.a.LoadU32(scratchC, scratchB, c.enc.StringHdrSize) // Units16 Ref
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		c.a.Jcc(amd64.CondE, threeByte)
		c.refToPtr(scratchB, refC)
		c.a.LeaIdx(scratchB, scratchB, scratchA, 2, c.enc.ValueArrayHdrSize) // RawArrayHdrSize == 16
		c.a.LoadU16(scratchA, scratchB, 0)
		c.a.Jmp(it.l1)
		c.a.Bind(threeByte)
		// Fixed-width 3-byte WTF-8: ByteLen == 3 * Length rules out 1/2/4-byte units.
		c.a.LoadU32(scratchC, scratchB, c.enc.StrLength)
		c.a.LeaIdx(scratchC, scratchC, scratchC, 2, 0) // 3 * Length
		c.a.CmpMem(scratchC, scratchB, c.enc.StrByteLen, false)
		c.a.MovQFromX(scratchC, xScratch0) // restore sRef (preserves flags)
		miss.jump(amd64.CondNE)
		c.a.LeaIdx(scratchC, scratchA, scratchA, 2, c.enc.StringHdrSize+8) // FlatUTF8DataOffset + 3*idx
		c.a.Op(amd64.Add, scratchB, scratchC, true)
		c.a.LoadU8(scratchA, scratchB, 0)
		c.a.OpImm(amd64.And, scratchA, 15, false)
		c.a.LoadU8(scratchC, scratchB, 1)
		c.a.OpImm(amd64.And, scratchC, 63, false)
		c.a.ShiftImm(amd64.Shl, scratchA, 6, false)
		c.a.Op(amd64.Or, scratchA, scratchC, false)
		c.a.LoadU8(scratchC, scratchB, 2)
		c.a.OpImm(amd64.And, scratchC, 63, false)
		c.a.ShiftImm(amd64.Shl, scratchA, 6, false)
		c.a.Op(amd64.Or, scratchA, scratchC, false)
		c.a.Jmp(it.l1)
		c.a.Bind(other)
		if !c.stringFormUsed {
			c.stringForm, c.stringFormUsed = c.a.NewLabel(), true
			c.addCold(amd64Cold{kind: amd64ColdStringForm})
		}
		back := c.a.NewLabel()
		c.a.MovQToX(xScratch1, scratchA)
		c.a.LeaLabel(scratchC, back)
		c.a.Store(regCtx, abi.OffProbeBack, scratchC)
		c.a.Jmp(c.stringForm)
		c.a.Bind(back)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondNS, it.l1)
		c.a.MovQFromX(scratchC, xScratch0)
		c.a.MovQFromX(scratchA, xScratch1)
		if to, ok := miss.label(); ok {
			c.a.Jmp(to)
		}
	case amd64ColdStringForm:
		c.a.Bind(c.stringForm)
		c.stringFormUnit()
	case amd64ColdThinString:
		// A string that is not flat, its address in it.r: a flattened rope is
		// the one it leads to, and any other goes to it.l2.
		c.a.Bind(it.l0)
		c.a.CmpMem8(it.r, c.enc.HeaderKind, abi.StrKindThin)
		c.a.Jcc(amd64.CondNE, it.l2)
		c.a.LoadU32(it.r, it.r, abi.StrThinTo)
		c.a.ShiftImm(amd64.Shl, it.r, 3, true)
		c.a.AddMem(it.r, regCtx, abi.OffCageBase)
		c.a.Jmp(it.l1)
	case amd64ColdThreeByteUnit:
		// Fixed-width 3-byte WTF-8 unit read for stringKeyUnit (codePointAt):
		// Entry: scratchC = FlatUTF8String cage ptr, scratchA = index (< Length).
		c.a.Bind(it.l0)
		c.a.LoadU32(scratchB, scratchC, c.enc.StrLength)
		c.a.LeaIdx(scratchB, scratchB, scratchB, 2, 0) // 3 * Length
		c.a.CmpMem(scratchB, scratchC, c.enc.StrByteLen, false)
		c.a.Jcc(amd64.CondNE, it.l2)
		c.a.LeaIdx(scratchB, scratchA, scratchA, 2, c.enc.StringHdrSize+8) // FlatUTF8DataOffset + 3*idx
		c.a.Op(amd64.Add, scratchB, scratchC, true)
		c.a.LoadU8(scratchA, scratchB, 0)
		c.a.OpImm(amd64.And, scratchA, 15, false)
		c.a.LoadU8(scratchC, scratchB, 1)
		c.a.OpImm(amd64.And, scratchC, 63, false)
		c.a.ShiftImm(amd64.Shl, scratchA, 6, false)
		c.a.Op(amd64.Or, scratchA, scratchC, false)
		c.a.LoadU8(scratchC, scratchB, 2)
		c.a.OpImm(amd64.And, scratchC, 63, false)
		c.a.ShiftImm(amd64.Shl, scratchA, 6, false)
		c.a.Op(amd64.Or, scratchA, scratchC, false)
		c.a.Jmp(it.l1)
	case amd64ColdPopEmpty:
		// An empty array's pop: undefined, its length 0 as it was.
		c.a.Bind(it.l0)
		at := c.keepDisp(int(it.i0))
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
		c.goArg(v, abi.OffGoArgs, v.Args[0])
		c.goArg(v, abi.OffGoArgs+goArgSize, v.Args[1])
		c.goSaving(uint64(ssa.GoEqual)|uint64(v.Index&1)<<abi.GoOpIndexShift, &stub)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+goArgNum)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondNE, it.l2)
		c.a.Jmp(it.l3)
	case amd64ColdEqStringUnits:
		c.a.Bind(it.l0)
		wx, wy := c.gpr(it.v.Args[0], scratchA), c.gpr(it.v.Args[1], scratchB)
		var notStr amd64.Label
		if it.flags != 0 {
			notStr = c.a.NewLabel()
			c.a.MovRR(scratchC, wx)
			c.a.Op(amd64.Xor, scratchC, wy, true)
			c.a.ShiftImm(amd64.Shr, scratchC, 32, true)
			c.a.Jcc(amd64.CondNE, it.l3)
			c.heapCmpTag(wx, scratchC, c.enc.TagString)
			c.a.Jcc(amd64.CondNE, notStr)
		}
		c.valueToPtr(scratchA, wx)
		c.a.MovQToX(xScratch1, scratchA)
		c.valueToPtr(scratchC, wy)
		c.a.LoadU32(scratchA, scratchA, c.enc.StrLength)
		c.a.LoadU32(scratchB, scratchC, c.enc.StrLength)
		c.a.Op(amd64.Cmp, scratchA, scratchB, false)
		c.a.Jcc(amd64.CondNE, it.l3)
		c.stringBytes(it.l1, it.l2, it.l3)
		if it.flags != 0 {
			c.a.Bind(notStr)
			c.a.OpImm(amd64.Cmp, scratchC, int32(uint32(c.enc.TagHeapBigInt>>32)), false)
			c.a.Jcc(amd64.CondE, it.l1)
			c.a.Jmp(it.l3)
		}
	case amd64ColdEqLoose:
		v := it.v
		x, y := v.Args[0], v.Args[1]
		exit, yes, no, units := it.l1, it.l2, it.l3, it.l4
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
		// Two distinct-Ref values of the same tag: objects and symbols are
		// loosely unequal; strings compare inline via units.
		notObj := c.a.NewLabel()
		c.heapCmpTag(wx, scratchC, c.enc.TagObject)
		c.a.Jcc(amd64.CondNE, notObj)
		c.heapCmpTag(wy, scratchC, c.enc.TagObject)
		c.a.Jcc(amd64.CondE, no)
		c.a.Jmp(exit)
		c.a.Bind(notObj)
		notSym := c.a.NewLabel()
		c.heapCmpTag(wx, scratchC, c.enc.TagSymbol)
		c.a.Jcc(amd64.CondNE, notSym)
		c.heapCmpTag(wy, scratchC, c.enc.TagSymbol)
		c.a.Jcc(amd64.CondE, no)
		c.a.Jmp(exit)
		c.a.Bind(notSym)
		c.heapCmpTag(wx, scratchC, c.enc.TagString)
		c.a.Jcc(amd64.CondNE, exit)
		c.heapCmpTag(wy, scratchC, c.enc.TagString)
		c.a.Jcc(amd64.CondE, units)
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
			at amd64.Label
			w  amd64.Reg
		}{{xNullish, wy}, {yNullish, wx}} {
			c.a.Bind(k.at)
			for _, w := range [2]uint64{c.enc.Null, c.enc.Undefined} {
				c.cmpWord(k.w, w)
				c.a.Jcc(amd64.CondE, yes)
			}
			c.heapCmpTag(k.w, scratchC, c.enc.TagObject)
			c.a.Jcc(amd64.CondNE, no)
			c.valueToPtr(scratchC, k.w)
			c.a.TestMem8(scratchC, c.enc.ObjectFlags, c.enc.FlagHTMLDDA)
			c.a.Jcc(amd64.CondNE, yes)
			c.a.Jmp(no)
		}
	case amd64ColdPushGrow:
		c.a.Bind(it.l0)
		c.pushGrow(it.v, it.site)
		c.a.Jmp(it.l1)
	case amd64ColdTruthOther:
		// Undefined; a BigInt, true unless it is zero (ShortBigBase); a
		// symbol, always true; and a string, true unless empty. The
		// uninitialized marker is not decided here.
		v := it.v
		yes, no := it.l1, it.l2
		guard := c.decodeGuard(v, it.l3, it.flags)
		c.a.Bind(it.l0)
		r := c.gpr(v.Args[0], scratchB)
		c.cmpWord(r, c.enc.Undefined)
		c.a.Jcc(amd64.CondE, no)
		// ShortBigInt (>= ShortBigBase): 0n is exact ShortBigBase, any other is truthy.
		c.cmpWord(r, c.enc.ShortBigBase)
		c.a.Jcc(amd64.CondE, no)
		c.a.Jcc(amd64.CondA, yes)
		// HeapBigInt and Symbol are always truthy.
		c.heapCmpTag(r, scratchA, c.enc.TagHeapBigInt)
		c.a.Jcc(amd64.CondE, yes)
		c.heapCmpTag(r, scratchA, c.enc.TagSymbol)
		c.a.Jcc(amd64.CondE, yes)
		// String: truthy iff StrLength != 0.
		c.heapCmpTag(r, scratchA, c.enc.TagString)
		guard.jump(amd64.CondNE)
		c.valueToPtr(scratchA, r)
		c.a.LoadU32(scratchA, scratchA, c.enc.StrLength)
		c.a.Op(amd64.Test, scratchA, scratchA, false)
		c.a.Jcc(amd64.CondNE, yes)
		c.a.Jmp(no)
	case amd64ColdPropNone:
		c.a.Bind(it.l0)
		c.movImm(scratchA, 0)
		c.a.Jmp(it.l1)
	case amd64ColdPropPrim:
		c.a.Bind(it.l0)
		v := it.v
		w := c.gpr(v.Args[1], scratchB)
		got, notStr, notNum, isBool := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
		loadRealmProto := func(off int32) {
			c.a.Load(scratchA, regCtx, abi.OffHost)
			c.a.Load(scratchA, scratchA, c.enc.HostRealm)
			c.a.LoadU32(scratchA, scratchA, off)
		}
		if v.NameKey() != c.enc.LengthKey {
			c.heapCmpTag(w, scratchA, c.enc.TagString)
			c.a.Jcc(amd64.CondNE, notStr)
			loadRealmProto(c.enc.RealmProtoStr)
			c.a.Jmp(got)
			c.a.Bind(notStr)
		}
		c.cmpWord(w, abi.NumberLimit)
		c.a.Jcc(amd64.CondAE, notNum)
		loadRealmProto(c.enc.RealmProtoNum)
		c.a.Jmp(got)
		c.a.Bind(notNum)
		c.cmpWord(w, c.enc.True)
		c.a.Jcc(amd64.CondE, isBool)
		c.cmpWord(w, c.enc.False)
		c.a.Jcc(amd64.CondNE, it.l2)
		c.a.Bind(isBool)
		loadRealmProto(c.enc.RealmProtoBool)
		c.a.Bind(got)
		c.refToPtr(scratchA, refA)
		back := c.a.NewLabel()
		c.a.StoreImm(regCtx, abi.OffProbeKey, int32(v.NameKey()))
		c.a.StoreImm(regCtx, abi.OffProbeHash, int32(abi.MegaKeyHash(v.NameKey())))
		c.a.LeaLabel(scratchC, back)
		c.a.Store(regCtx, abi.OffProbeBack, scratchC)
		c.a.Jmp(c.probe[0])
		c.a.Bind(back)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondE, it.l2)
		c.a.Jmp(it.l1)
	case amd64ColdNullish:
		c.a.Bind(it.l0)
		c.cmpWord(it.r, c.enc.Null)
		c.a.Jcc(amd64.CondE, it.l1)
		c.cmpWord(it.r, c.enc.Undefined)
		c.a.Jcc(amd64.CondE, it.l1)
		c.a.Jmp(it.l2)
	case amd64ColdBranchEdge:
		c.a.Bind(it.l0)
		// Only what the edge appends is its (setBudget).
		c.budgetCold = len(c.cold)
		c.edge(it.b, it.b.Succs[it.i0], nil)
	case amd64ColdMegaProbe:
		c.a.Align(64)
		c.a.Bind(c.probe[it.i0])
		c.megaProbe(it.i0 == 1)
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
				c.a.LoadU32(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			} else {
				c.movImm(scratchA, uint64(it.site.Callee))
			}
			c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
			c.a.Store(scratchC, 0, scratchA)
		}
		c.frameOut()
		c.a.Load(scratchB, regCtx, abi.OffIn)
		c.a.LeaLabel(scratchA, it.l1)
		c.a.Store(scratchB, abi.OffInLinkFail, scratchA)
		c.a.LeaLabel(scratchA, it.l2)
		c.movImm(scratchC, it.op)
		c.movImm(scratchB, c.enc.LinkInRoutine)
		c.a.JmpReg(scratchB)
	case amd64ColdStrictRope:
		// A string of the constant's length, at scratchC, that is not flat
		// ASCII: of other bytes than the constant's, as many, it has some that
		// are not ASCII, and is another.
		c.a.Bind(it.l0)
		_, k, _ := strConstOf(it.v)
		c.a.LoadU32(scratchA, scratchC, c.enc.StrByteLen)
		c.a.OpImm(amd64.Cmp, scratchA, int32(len(k)), false)
		c.a.Jcc(amd64.CondNE, it.l3)
		if c.enc.CallGo != 0 && exitKind(it.v.Aux) == abi.ExitHost {
			// Go compares them (ssa.GoEqual), strictly.
			c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
			c.goArg(it.v, abi.OffGoArgs+goArgSize, it.v.Args[1])
			exit := it.l1
			c.goSaving(uint64(ssa.GoEqual)|1<<abi.GoOpIndexShift, &exit)
			c.a.Load(scratchA, regCtx, abi.OffGoArgs+goArgNum)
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
			c.a.LoadU32(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.storeGoArgObj(0, scratchA, scratchB)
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
			// The callee for Go, in an operand the engine-heap tracer sees.
			c.a.LoadU32(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.storeGoArgObj(0, scratchA, scratchB)
		}
		c.goCalling(st, &stub)
		if via {
			c.goArgsShift(n, 1)
		} else if writeFn {
			c.a.Load(scratchA, regCtx, abi.OffGoArgs+goArgNum)
			c.a.Store(regLocals, 0, scratchA)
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
		st := c.goCalls[it.i1]
		stub := it.l1
		c.a.Bind(it.l0)
		c.goCalling(st, &stub)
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
	case amd64ColdStringAddRoutine:
		c.a.Bind(it.l0)
		c.mark("routine stringAdd")
		c.stringAddRoutine()
	case amd64ColdNumberSite:
		c.a.Bind(it.l0)
		c.numberSite(it.v, it.site, int(it.i0), it.flags != 0, it.l1, it.l2)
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
		c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
		c.movImm(scratchA, uint64(uint32(it.v.Const.Bits)))
		c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, scratchA)
		c.goSaving(uint64(ssa.GoKeyFill)|uint64(it.v.Index&ssa.KeyIsAny)<<abi.GoOpIndexShift, nil)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+goArgNum)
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
		c.a.MovQFromX(scratchA, xScratch0)
		c.a.Store(regCtx, abi.OffGoArgs+goArgNum, scratchA)
		c.a.MovQFromX(scratchA, xScratch1)
		c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, scratchA)
		stub := it.l2
		c.goSaving(uint64(ssa.GoMod), &stub)
		c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+goArgNum)
		c.a.Jmp(it.l1)
	case amd64ColdRandomFill:
		c.a.Bind(it.l0)
		c.goSaving(uint64(ssa.GoRandom), nil)
		c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+goArgNum)
		c.a.Jmp(it.l1)
	case amd64ColdPowStub:
		c.a.Bind(it.l0)
		c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+goArgNum)
		c.a.LoadSD(xScratch1, regCtx, abi.OffGoArgs+goArgSize+goArgNum)
		c.mathStubSaving(it.op)
		c.a.Jmp(it.l1)
	case amd64ColdPowGo:
		c.a.Bind(it.l0)
		stub := it.l2
		c.goSaving(uint64(ssa.GoPow), &stub)
		c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+goArgNum)
		c.a.Jmp(it.l1)
	case amd64ColdStringAbsent:
		c.a.Bind(it.l0)
		c.storeGoArgStr(0, scratchC, scratchB)
		c.a.Cvtsi2sd(xScratch0, scratchA, true)
		c.a.MovQFromX(scratchA, xScratch0)
		c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, scratchA)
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
	if c.cold[i].fn == nil && amd64Routine(c.coldItems[c.coldNext].kind) {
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
	return k == amd64ColdMegaProbe || k == amd64ColdStringAddRoutine || k == amd64ColdNumberRoutine || k == amd64ColdStringForm
}

// giveCold gives the cold paths a cold path has appended since coldFrom
// the loop it is emitted in, where it counts its budget in a register or
// polls by its induction variable (c2Ctx): they go on in that loop, whose
// register they store back. Those it appends outside it (setCtx) go on
// outside.
func (c *compiler) giveCold() {
	if b := c.budget; b != -1 {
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

// returnNative returns, the result in the context's Ret: to a native
// caller, if one called (call), with the result's 8-byte NaN-boxed word in
// retNum -- its frame gone (returnTail); otherwise to Go. The code's first
// return makes it; the others jump there.
func (c *compiler) returnNative() {
	if c.retUsed {
		c.a.Jmp(c.ret)
		return
	}
	c.ret, c.retUsed = c.a.NewLabel(), true
	c.a.Bind(c.ret)
	toGo := c.a.NewLabel()
	c.nativeCaller(toGo)
	c.a.Load(retNum, regCtx, abi.OffRet)
	c.returnTail()
	c.a.Bind(toGo)
	// To Go, which reads the level that left in the context: its own.
	c.frameOut()
	c.a.Ret()
}

// returnFast returns directly to a native caller. On the path to Go it
// reports whether the result word is already in the context: a property
// returned straight from its table supplies it here.
func (c *compiler) returnFast(x *ssa.Value) bool {
	toGo := c.a.NewLabel()
	// The word first: making it may use callLink, scratchB.
	paired := x.Op == ssa.OpLoadCell && c.isLazy(x)
	var off int32
	if paired {
		// Both paths need the value.
		off = c.pairAt
		c.a.Load(retNum, scratchA, off+c.enc.NumOffset)
		if tail := x.Block.Values; tail[len(tail)-1].Op == ssa.OpCheckInit {
			check := tail[len(tail)-1]
			c.cmpWord(retNum, c.enc.Uninitialized)
			c.guardFor(check).jump(amd64.CondE)
		}
	} else {
		c.gprInto(x, retNum)
	}
	c.nativeCaller(toGo)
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
		c.a.Store(regCtx, abi.OffRet, retNum)
	}
	return paired
}

// cellsBack returns a native callee's unused cell block to its pool on return,
// clearing each cell's value to Undefined and clearing LevelCells and
// LevelCellsKeep (using the Go write barrier while Go's GC marks). Preserves
// retNum across refStore via ctx.GoArgs[0].
func (c *compiler) cellsBack() {
	skip := c.a.NewLabel()
	if c.f.CellsKept {
		c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelCellsKept))
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondNE, skip)
	}
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCells))
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, skip)
	c.movImm(scratchB, uint64(c.f.CellsPool))
	c.a.Load(scratchB, scratchB, abi.OffPoolCount)
	c.a.OpImm(amd64.Cmp, scratchB, abi.PoolCapacity, true)
	c.a.Jcc(amd64.CondAE, skip)
	// Save return value in ctx.GoArgs[0].Num and block pointer in xScratch0.
	c.a.Store(regCtx, abi.OffGoArgs+goArgNum, retNum)
	c.a.MovQToX(xScratch0, scratchC)
	// Reset each engine-heap cell's closed value to Undefined (non-pointer, no barrier).
	c.cellsUndefined(int(c.f.CellsCount), nil)
	// Publish block into pool.Objects[count] with Go write barrier, then increment count.
	c.movImm(scratchA, uint64(c.f.CellsPool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.OpImm(amd64.Add, scratchA, abi.OffPoolObjects, true)
	c.a.MovQFromX(scratchC, xScratch0)
	c.storeByFlag()
	c.movImm(scratchA, uint64(c.f.CellsPool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	// Clear LevelCells in the mmap frame and LevelCellsKeep in the Go-heap Context.
	c.storeImm(c.kvr(), c.hvo(abi.LevelCells), 0, scratchB)
	c.a.Lea(scratchA, regCtx, abi.OffLevelCellsKeep)
	c.movImm(scratchC, 0)
	c.storeByFlag()
	c.a.Load(retNum, regCtx, abi.OffGoArgs+goArgNum)
	c.a.Bind(skip)
}

// cellsUndefined sets the n cells of the block at scratchC undefined, no
// reference and so with no barrier: those of them only names, where it is
// given. The cage's base and undefined's word are loaded once, for all of
// them. It uses scratchA, scratchB and xScratch1, and leaves scratchC.
func (c *compiler) cellsUndefined(n int, only func(k int) bool) {
	loaded := false
	for k := range n {
		if only != nil && !only(k) {
			continue
		}
		if !loaded {
			loaded = true
			c.movImm(scratchA, c.enc.Undefined)
			c.a.MovQToX(xScratch1, scratchA)
			c.a.Load(scratchB, regCtx, abi.OffCageBase)
		}
		c.a.LoadU32(scratchA, scratchC, int32(k)*4)
		c.checkRef(scratchA)
		c.a.StoreSDIdx(scratchB, scratchA, 8, c.enc.CellValue, xScratch1)
	}
}

// returnTail ends a native call, from the callee's context, the result in
// retNum, as its caller's code goes on: the VM's stack's top back where the
// callee's frame began, the context no call's, the caller's context and
// frame's registers; then to where the call returns, in callLink.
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
	c.a.ShiftImm(amd64.Shr, callLink, c.valueShift(), true)
	c.a.Store(regStack, 0, callLink)
	// Every return's registers, the handlers' retPop's too: R8 the window
	// that ended, the caller's window in the window's register, the value
	// in retNum, and R9 the context of the level that ended (the handlers'
	// 0), which a continuation of the handlers' finds the native context
	// that entered it by (its Native); and an optimized caller's context,
	// the same: native calls take none of their own. A continuation that
	// needs the record's call reads it below R8 itself.
	c.a.Load(callLink, amd64.R8, -32)
	c.a.Load(regLocals, amd64.R8, -8)
	c.a.MovRR(amd64.R9, regCtx)
	// The caller's operands' first, its record's call word (callWord): an
	// optimized caller's, which its continuation goes on with; the
	// handlers' continuations set their own.
	c.a.Load(regStack, amd64.R8, -16)
	c.a.JmpReg(callLink)
}

// returnTailTo is returnTail where the call returns to callLink, the
// context's ReturnTo, where Go goes on after a call whose callee it
// finished (resumeCall).
func (c *compiler) returnTailTo() {
	// Go's transit words in the context (W8.G): where the ended frame
	// began (Base), and the caller's window and operands' first (Locals,
	// Stack). Leave the ended window in R8 as returnTail and retPop do,
	// so base constructors' continuations read the instance from [R8+8].
	c.a.Load(regStack, regCtx, abi.OffStackTop)
	c.a.Load(amd64.R8, regCtx, abi.OffResumeBase)
	c.a.Store(regStack, 0, amd64.R8)
	c.a.ShiftImm(amd64.Shl, amd64.R8, c.valueShift(), true)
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
// Options' CheckBroken: the first call the code goes on past after
// something it depends on has broken is noted (Code's Broken), site saying
// which it is (BrokenSite). It keeps every register, in a word of
// the context's no call holds past its own (abi.Context's ProbeBack).
func (c *compiler) returned(site uint32) {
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
	c.a.CmpMemImm8(scratchB, 4, 0)
	c.a.Jcc(amd64.CondNE, whole)
	c.a.StoreImm(scratchB, 4, int32(site))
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
	c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
	c.returned(BrokenSite(nil))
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
// left it in the caller's level, the answer in retNum. The answer goes to
// the context's RetValue -- the one every level runs in, where Go reads it
// as the level's (the VM's jitLazyLeft) -- a plain store, as resumeCall's
// keep cell takes it, and the level returns to Go with abi.ExitLazy,
// writing its frame's registers and nothing else: the
// call's state, which it wrote before the call, describes the frame still,
// a call made from inlined frames' too. kind is
// abi.ExitLazy, or abi.ExitJoinLeft for a deep call's path's check that
// fails (joinCheck), which comes here as such a return would.
func (c *compiler) lazyExit(kind uint64) {
	// callLink, the return's own address, is free; retNum is scratchA. The
	// level's frame registers where Go reads them (the context is every
	// level's), and the address the return went to -- the call's lazy
	// prefix, or, from a deep call's path's check (joinCheck), its
	// continuation -- by which Go finds the call's state (jit's
	// SSACode.CallAt) in the context's ExitSite: a call's callees write the
	// context's CallState over its own.
	c.frameOut()
	c.a.Store(regCtx, abi.OffExitSite, callLink)
	// The window that ended, which every return leaves in R8: a
	// construction's receiver is in it (the VM's jitLazyLeft).
	c.a.Store(regCtx, abi.OffResumeBase, amd64.R8)
	c.a.MovRR(callLink, regCtx)
	c.a.Store(callLink, abi.OffRetValue+c.enc.NumOffset, retNum)
	c.storeImm(regCtx, abi.OffExitKind, kind, callLink)
	c.a.Ret()
}

// joinCheck is a deep call's path's check past its call (ssa's
// OpJoinCheck): each copy's 8-byte Value, in its keep cell, against the
// one its value's origin holds now. All the same, the path goes on. One
// that differs leaves as the call would have returned to the lazy exit:
// the answer's Value in retNum, in the level's context, which the callee
// returned to -- then the lazy exit's routine, with abi.ExitJoinLeft
// (joinLeft). The path is laid out after the function's others
// (ssa.Block's Deferred): none of it is where the stack is shallow.
func (c *compiler) joinCheck(v *ssa.Value) {
	left, joined := c.a.NewLabel(), c.a.NewLabel()
	for i := 1; i+1 < len(v.Args); i += 2 {
		k, x := v.Args[i], v.Args[i+1]
		if ks, ok := keepCellIndex(x.Shadow); ok {
			c.a.Load(scratchB, c.kvr(), c.keepDisp(ks))
		} else if x.Shadow != nil && cellSource(x.Shadow) {
			base, off := c.cellWord(x.Shadow, 0, scratchA)
			c.a.Load(scratchB, base, off)
		} else if x.Shadow != nil {
			done := c.a.NewLabel()
			c.movImm(scratchB, 0)
			r := c.gpr(x.Shadow, scratchA)
			c.a.Op(amd64.Test, r, r, true)
			c.a.Jcc(amd64.CondE, done)
			c.a.Load(scratchB, r, 0)
			c.a.Bind(done)
		} else if o, static := c.origin.Of(x); static && o >= 0 {
			base, disp := c.slotAddr(o, scratchA)
			c.a.Load(scratchB, base, disp)
		} else {
			c.a.MovRR(scratchB, c.gpr(x, scratchA))
		}
		c.a.CmpMem(scratchB, c.kvr(), c.keepDisp(k.Index), true)
		c.a.Jcc(amd64.CondNE, left)
	}
	c.a.Jmp(joined)
	c.a.Bind(left)
	call := v.Args[0]
	c.gprInto(call, retNum)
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
	c.a.ShiftImm(amd64.Shl, base, c.valueShift(), true)
	c.a.AddMem(base, regCtx, abi.OffStackBase)
	// A register program's scratch slots between its window's registers
	// -- its parameters alone (callRegs) -- and its operands (ssa.Func's
	// Scratch).
	c.a.Lea(regStack, base, int32(c.callRegs()+c.f.Scratch)*vs)
	if c.f.FrameArgs {
		// Clamped argument count from scratchA -> top, reused by argsEntry.
		c.a.MovRR(top, scratchA)
		c.a.ShiftImm(amd64.Shl, scratchA, c.valueShift(), true)
		c.a.Op(amd64.Add, regStack, scratchA, true)
	}
	c.headerAt(regStack, callClosure)
	c.functionAt(regStack, regLocals, 0, scratchA)
	c.a.IncMem(callLink, c.enc.LinkIn)
	c.derivedEntry(scratchA, scratchB, scratchC)
	if c.f.FrameArgs {
		c.argsEntry(base, at, top, true)
	}
	if !c.f.ParamsOnly && !c.f.StartOnly && c.f.Params < c.f.InitLocals() {
		c.movImm(scratchA, c.enc.Undefined)
		for i := c.f.Params; i < c.f.InitLocals(); i++ {
			c.a.Store(base, int32(i)*vs+c.enc.NumOffset, scratchA)
		}
	}
	// Last, once the frame's registers are set: its record (frameRecord),
	// the call's word in recCall, which every caller sets.
	c.frameRecord(base, recRet, recCall, recWin)
}

// frameRecord writes the frame record of a level the code's call entry
// (callEntry) makes below its window, w -- in its caller's frame's last
// four slots, past every value of it (recordBase) -- in the shape the
// handlers' records have, as V8's prologue writes its frame's linkage: the
// continuation, where the call returns to (ret), at -32; the call's word
// (call), for an optimized caller its operands' first (callWord), its call
// being the state its continuation names, at -16; and the caller's window
// (win) at -8. The slot at -24, the handlers' caller's closure, is left as
// it was: an optimized level's closure is its context's. The bridge, which
// enters a level from the handlers with their record written, gives the
// entry the words that record holds (the VM's bridgeIn), which the writes
// leave as they are.
func (c *compiler) frameRecord(w, ret, call, win amd64.Reg) {
	c.a.Store(w, -32, ret)
	c.a.Store(w, -16, call)
	c.a.Store(w, -8, win)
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
	c.returnTail()
	c.a.Bind(call)
	c.a.StoreImm(c.lvr(), c.lvo(abi.OffGenObject), 0)
	c.a.Load(retNum, regCtx, abi.OffRet)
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
		c.a.CmpMem8(g, c.enc.GenStarted, uint8(b2i(gr.Started)))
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
// the room, W, in the step's frame's last four slots, as a callee's below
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
	c.a.ShiftImm(amd64.Shl, t, c.valueShift(), true)
	c.a.AddMem(t, regCtx, abi.OffStackBase)
	c.a.Lea(scratchA, t, int32(c.f.FrameLocals+c.f.Scratch)*vs)
	// The operands' first, where the entry at blk reads it (as the
	// generator's values, Locals, below).
	c.a.Store(next, abi.OffStack, scratchA)
	c.headerAt(scratchA, callClosure)
	c.functionAt(scratchA, g, c.enc.GenCallee, u)
	// The generator and the cursor, which the step wrote to the context,
	// in the level's header, where its code reads them.
	c.a.Store(scratchA, c.hvo(abi.LevelGenObject), g)
	c.a.Load(u, next, abi.OffGenCursor)
	c.a.Store(scratchA, c.hvo(abi.LevelGenCursor), u)
	c.frameRecord(t, ret, regStack, regLocals)
	// Its registers, the generator's values.
	c.a.Load(u, g, c.enc.GenVals)
	c.a.Store(next, abi.OffLocals, u)
	c.a.MovImm(scratchA, uint64(c.enc.GenExecuting))
	c.a.Store8(g, c.enc.GenState, scratchA)
	c.a.MovRR(regCtx, next)
	if gr.Sent >= 0 {
		// The 8-byte engine-heap Value sent in (abi.Context's GenSent),
		// stored directly in g.vals.
		at := int32(gr.Sent) * vs
		c.a.Load(scratchA, regCtx, abi.OffGenSent+goArgNum)
		c.a.Store(u, at, scratchA)
	}
	c.a.Jmp(c.labels[blk.ID])
}

// copyValues copies n 8-byte Values from src+soff to dst+doff: one by one
// for a few, by a loop over R9, R10 and R15 past them. It uses scratchA,
// and moves neither src nor dst.
func (c *compiler) copyValues(dst amd64.Reg, doff int32, src amd64.Reg, soff int32, n int32) {
	vs := int32(c.enc.ValueSize)
	if n <= 16 {
		for i := range n {
			c.a.Load(scratchA, src, soff+i*vs)
			c.a.Store(dst, doff+i*vs, scratchA)
		}
		return
	}
	const from, to, end = amd64.R9, amd64.R10, amd64.R15
	c.a.Lea(from, src, soff)
	c.a.Lea(to, dst, doff)
	c.a.Lea(end, from, n*vs)
	loop := c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Load(scratchA, from, 0)
	c.a.Store(to, 0, scratchA)
	c.a.OpImm(amd64.Add, from, vs, true)
	c.a.OpImm(amd64.Add, to, vs, true)
	c.a.Op(amd64.Cmp, from, end, true)
	c.a.Jcc(amd64.CondB, loop)
}

// yieldExit is the exit of b, a generator's yield (ssa.Block's
// Yield): in code a loop's step or a call of next resumed natively, the
// frame written, as an exit writes it -- into the generator's values, which
// are its registers (genFrame), or, where Go made a window of them when
// the code left native code, into the window, which is written back to
// them -- and the generator suspended past the yield, as regGenRun suspends
// it; and the value, in the yield's register (ssa.Block's YieldSlot),
// returned to the step. The code's handlers are by register pc: nothing of
// them is saved. Where Go entered the code, or the frame's records are more
// than the context has room for (recordsFit), it is the exit, Go suspending
// the generator.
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
	// Ensure an old generator that wrote young engine-heap values into g.vals
	// while executing natively is logged before suspending.
	genLogged := c.a.NewLabel()
	c.a.LoadU32(scratchC, scratchB, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, genLogged)
	c.refToPtr(scratchA, refC)
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, uint8(c.enc.FlagLogged))
	c.a.Jcc(amd64.CondNE, genLogged)
	c.heapRememberObj()
	c.a.Bind(genLogged)
	slot := int32(b.YieldSlot)
	c.a.Load(retNum, regLocals, slot*vs)
	c.returnTail()
}

// windowWriteBack copies the window's n 8-byte Values from from back to the
// generator's Go-slice values, for yieldExit, where Go made the window of
// them.
func (c *compiler) windowWriteBack(from, n int32) {
	vs := int32(c.enc.ValueSize)
	c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelGenObject))
	c.a.Load(scratchB, scratchB, c.enc.GenVals)
	c.copyValues(scratchB, 0, regLocals, from*vs, n)
}

// callRecords writes a native call's records, recs, as callState
// described them: the 8-byte Value of each slot the code keeps nowhere
// else.
func (c *compiler) callRecords(v *ssa.Value, recs []callRecord) bool {
	was := c.exitView
	c.exitView = true
	wroteC := false
	for _, r := range recs {
		if r.big {
			// Box unboxed BigInt into its keep cell and record the tagged Value
			// without writing back to r.x.Args[1]'s register, which may have
			// been reused by a live call operand.
			c.heapBigBoxAt(r.x.Args[1], false, false)
			c.a.Load(scratchA, c.kvr(), c.keepDisp(r.x.Args[1].Index))
			c.a.Store(c.kvr(), c.spillDisp(r.at), scratchA)
			c.storedSlots(r.at, 1)
			wroteC = true
			continue
		}
		if !r.num {
			continue
		}
		w := scratchA
		switch {
		case remat(r.x) && !c.held(r.x, v):
			c.materialize(r.x, scratchA)
		default:
			w = c.gpr(r.x, scratchA)
		}
		c.a.Store(c.kvr(), c.spillDisp(r.at), w)
		c.storedSlots(r.at, 1)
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
	c.spendSaves(v)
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
		// construction takes it (Alloc).
		c.movImm(scratchA, uint64(site.Pool))
		c.a.Load(scratchB, scratchA, abi.OffPoolCount)
		c.refillOnEmpty(site.Pool, guard)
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
		// (superParent).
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
		if c.enc.CallGo != 0 && (len(v.Args) <= abi.MaxGoArgs || windowGoCall(v, site)) {
			join, generic = c.a.NewLabel(), true
		}
		if leftOut != nil {
			// Its misses exit (goCall's).
			goCold, goColdUsed = c.stubLabel(s, exitKind(v.Aux)), true
		}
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
	switch {
	case site.Spread && generic:
		c.spreadArgs(v, site, goCall())
	case site.Forward && !site.Spread:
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
	// Past its sites, any other function, through its link
	// (genericCheck), from the root's frame or an inlined one's, its
	// callee's the next context (nextCtx) -- one left out at a call in
	// tail position too, its frame the callee's caller's, as for its
	// sites' functions: the call of several classes' methods deep in the
	// stack, Prefixes' normalize inlined in autoprefixer's checker, had
	// left at each function past them. A forwarding call's too, register
	// code's (genWindowForward).
	gen := generic && site.Generic && (site.Via == 0 || genericVia(site)) && site.Pool == 0 && !site.Push && !site.Pop && !site.Alloc && !site.Receiver &&
		!site.Literal && (!site.Forward || site.Window != 0) && vs == 8 && c.enc.HintSlotSize == 32
	monoTagCmp := callee != nil && len(sites) == 1 && !gen && sites[0].ByCode == 0 && !sites[0].Super && sites[0].Via == 0 &&
		sites[0].Parent == 0 && (sites[0].Pool == 0 || sites[0].Receiver) && !sites[0].Alloc && !sites[0].ArrowThis && sites[0].Callee != 0
	// The callee is one of the functions, which has native code. A call
	// through Function.prototype.call is made of its one function, its
	// operands written where the callee has them (directOperand).
	if site.FromPair {
		// An accessor's, whose function was read from its pair
		// (ssa.OpAccessorFn): one with none, and one its sites' checks do
		// not find, is Go's, which reads or writes the property.
		c.a.LoadU32(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		if generic {
			c.a.Jcc(amd64.CondE, goCall())
		} else {
			guard.jump(amd64.CondE)
		}
	} else if site.Super {
		// The parent, found by the function running, whichever closure of
		// the code's it is: one none of the sites is, Go constructs with.
		miss := c.stubLabel(s, exitKind(v.Aux))
		if generic {
			miss = goCall()
		}
		c.superParent(sites, v.Args[0], miss)
	} else if callee == nil {
		c.movImm(scratchC, uint64(site.Callee))
	} else {
		if site.Via != 0 && (len(sites) != 1 || site.Window == 0 && !c.operandsLive(s, calleeSlot-1)) {
			c.a.Jmp(c.stubLabel(s, exitKind(v.Aux)))
			return
		}
		if !monoTagCmp {
			w := c.gpr(callee, scratchA)
			c.heapCmpTag(w, scratchB, c.enc.TagObject)
			guard.jump(amd64.CondNE)
			c.a.MovRR32(scratchC, w)
		}
	}
	checked := c.a.NewLabel()
	var grow amd64.Label
	growUsed := false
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
	// left native code at each such call. So is any miss of a call that
	// spreads an array, whose function Go's call learns, or, a built-in,
	// never does.
	forwardGo := site.Forward && generic
	miss := stub
	if forwardGo && (site.Generic || site.Spread) || (site.FromPair || site.Super) && generic {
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
		if monoTagCmp {
			if !c.methodIs(callee, uint64(want)) {
				w := c.gpr(callee, scratchA)
				c.cmpWord(w, c.enc.TagObject|uint64(uint32(want)))
				c.a.Jcc(amd64.CondNE, next)
			}
			if t.Receiver {
				// The prototype check needs the function's Ref.
				c.movImm(scratchC, uint64(want))
			}
		} else if t.ByCode != 0 {
			again = c.byCode(t, again, byCodeNext(sites, k), next)
		} else {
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
		if t.Super && t.Parent != 0 {
			// A class with no constructor of its own: the class it
			// extends, whose code runs, still that one.
			c.loadProtoPlain(scratchB, refC)
			c.cmpWord(scratchB, uint64(t.Parent))
			c.a.Jcc(amd64.CondNE, miss)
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
		// met at the call itself (below): Go's call where the call may call
		// Go, and none compiled where it may not (ErrNoCallEntry).
		if t.Coerce && (t.Via != 0 || t.Forward || !methodReceiver(callee, v.Args[0])) {
			// A receiver that is not an object is coerced, which Go does:
			// the method call's, or the first argument of a call through
			// Function.prototype.call, or a forwarding call's receiver.
			recv := v.Args[0]
			if t.Via != 0 || t.Forward {
				recv = v.Args[forwardThis(t)]
			}
			c.heapCmpTag(c.gpr(recv, scratchA), scratchB, c.enc.TagObject)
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
		if l, how := encodeGuard(v, guard); how == 0 {
			guard.jump(amd64.CondA)
		} else {
			if how == 1 {
				l = c.stubLabel(s, exitKind(v.Aux))
			}
			c.a.Jcc(amd64.CondA, c.noRoom(scratchB, l))
		}
		if t.Parent != 0 && !t.Super {
			// A derived class's, made with its parent's code: the parent
			// super() would read, the callee's prototype, still that one.
			c.loadProtoPlain(scratchB, refC)
			c.cmpWord(scratchB, uint64(t.Parent))
			guard.jump(amd64.CondNE)
		}
		if t.Pool != 0 {
			if t.ByCode != 0 && generic {
				// One whose layout Go has yet to make, or of a prototype
				// since replaced: Go's, from native code.
				c.constructGuards(t, guardLabel(c, goCall()))
			} else {
				c.constructGuards(t, guard)
			}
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
		if !c.resultDropped(v) {
			c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index))
			c.setG(v, scratchA)
		}
		return
	}
	if site.Pop {
		c.pop(v)
		return
	}
	if site.Alloc || site.Receiver {
		if site.Alloc && site.Argc >= 2 {
			c.arrayLiteral(v, site, false)
		} else if site.Receiver {
			// constructGuards leaves the pool in scratchA.
			c.a.Load(scratchB, scratchA, abi.OffPoolCount)
			c.poolTakeLoaded(v, site)
		} else {
			c.poolTake(v, site)
		}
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
	st.Callees, st.Which, st.Through = described, len(sites) > 1 || gen, throughCall(sites)
	recClobberedC := c.callRecords(v, recs)
	c.movImm(scratchA, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Store(regCtx, abi.OffCallState, scratchA)
	if c.callSkip != 0 && (goColdUsed || c.checks()) {
		// Its call of Go writes the state too (frameCallOut).
		c.cs.frameCalls = append(c.cs.frameCalls, frameCall{v: v, st: st, recs: recs, late: !goColdUsed})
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
	// At a plain call of one function, the callee's window starts a
	// fixed distance from the caller's operands. Even a compact frame
	// or one with an argument area has the same end from there.
	plain := win && keepTop && callees == nil && plainWindow(site)
	if plain {
		window := c.snapshotDisp()
		c.directOperand(v, v.Args[0], regStack, window)
		for i := range site.Argc {
			c.directOperand(v, v.Args[1+i], regStack, window+int32(2+i)*vs)
		}
		if n := windowSlots(site); windowPastCallee(sites, n) {
			c.windowLeftRaise(int32(n))
		}
	} else if win {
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
		c.a.ShiftImm(amd64.Shl, scratchC, c.valueShift(), true)
		c.a.AddMem(scratchC, regCtx, abi.OffStackBase)
		c.a.MovQToX(xScratch2, scratchC)
		frameInX = true
		m := 0
		switch {
		case site.Forward:
			// f.apply(x, arguments): f its function, where a callee reads
			// it (windowCallees), x its receiver; the arguments the
			// frame's, in its context (windowForward).
			if callees == nil {
				c.directOperand(v, v.Args[0], scratchC, 0)
			}
			c.directOperand(v, v.Args[forwardThis(site)], scratchC, vs)
		case site.Via != 0:
			// G.call(x, ...) through Function.prototype.call (ssa.CallSite's
			// Via): G, the method call's receiver, its function, x its
			// receiver, the rest its arguments.
			c.directOperand(v, v.Args[0], scratchC, 0)
			c.directOperand(v, v.Args[2], scratchC, vs)
			for i := range site.Argc - 1 {
				c.directOperand(v, v.Args[3+i], scratchC, int32(2+i)*vs)
			}
		case site.Super:
			// super(...): the arguments, past the this slot; the function
			// and the instance its receiver, in setup (windowSuper).
			for i := range site.Argc {
				c.directOperand(v, v.Args[1+i], scratchC, int32(2+i)*vs)
			}
		case site.Accessor != ssa.AccessorNone:
			// A getter's or a setter's (ssa.AccessorSite's Call), of a
			// read or a write, which has no window of its own: the
			// function, where the callee reads it, the site's, the
			// receiver the read's or the write's object, a setter's value
			// its argument (windowAccessor).
			c.windowAccessor(v, site, callees == nil)
		default:
			if site.Method {
				m = 1
				c.directOperand(v, v.Args[0], scratchC, vs)
			}
			if callees == nil {
				c.directOperand(v, v.Args[m], scratchC, 0)
			}
			for i := range site.Argc {
				c.directOperand(v, v.Args[m+1+i], scratchC, int32(2+i)*vs)
			}
		}
		if n := windowSlots(site); windowPastCallee(sites, n) {
			c.windowHighWater(n)
		}
	}
	if direct {
		// The callee's frame, past the VM's stack's top, in scratchC, which
		// the operands are written through; kept in xScratch2 as well,
		// which directOperand does not use, where an operand's word is
		// read or the arguments it is not given are written (frame). A
		// call of numbers had moved it there and back.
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
		c.a.ShiftImm(amd64.Shl, scratchC, c.valueShift(), true)
		c.a.AddMem(scratchC, regCtx, abi.OffStackBase)
		if frameInX {
			c.a.MovQToX(xScratch2, scratchC)
		}
		// From the call's state, as its records are (exitView).
		was := c.exitView
		c.exitView = true
		for i := 0; i < site.Params && args+i < sp && i < site.LocalCount; i++ {
			c.directOperand(v, s.Slot(args+i), scratchC, int32(i)*vs)
		}
		if receiver {
			c.directOperand(v, s.Slot(this), regCtx, abi.OffThis)
		}
		c.exitView = was
	}
	// What is live across the call, in registers, is saved -- but what the
	// frame holds throughout (frameResident); nothing else is in a register
	// from here on but what the call makes.
	c.storeSaves(v)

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
	// a call a few levels deep costing what all of them do. A call that may
	// not call Go is not compiled (ErrNoCallEntry).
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
		plain:      plain,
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
		c.linkCont(lkp, st)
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
		if !generic {
			// A callee that may have no call entry, at a call that may not
			// call Go: not compiled (ErrNoCallEntry).
			panic(fmt.Errorf("%w: %v", ErrNoCallEntry, v))
		}
		c.movImm(callLink, uint64(t.Entry)-uint64(c.enc.LinkEntry))
		c.a.Load(scratchA, callLink, c.enc.LinkEntry)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		if lkp != nil {
			c.a.Jcc(amd64.CondE, c.linkTo(lkp, t, goCall))
		} else {
			c.a.Jcc(amd64.CondE, noEntry())
		}
		c.callSetupSite(&cs, t)
		c.calleeDepth()
		c.a.JmpMem(callLink, c.enc.LinkEntry)
		c.a.Bind(next)
	}
	if gen {
		// A function none of them is (genericCheck): its frame made as its
		// link says, read from its link at run time; a callee with no call
		// entry Go's call, from native code, as a site's of a callee with
		// none is register code's -- no entry from Go of its own, which
		// nothing would jump to -- or the handlers' linkIn's first. Only
		// register code's calls (Window) are checked so; another is not
		// compiled (ErrNoCallEntry).
		if !win {
			panic(fmt.Errorf("%w: %v", ErrNoCallEntry, v))
		}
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
	}
	// The callee returned (returnNative), its result's 8-byte NaN-boxed Value
	// in retNum: v, kept (OpCallCell).
	c.bindCont(back)
	at := c.keepDisp(v.Index)
	if c.resultDropped(v) && !site.Super {
		// A result nothing uses, its keep cell's or the code's: stored
		// nowhere. The receiver a construction would give for it is its
		// frame's.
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
		c.heapCmpTag(retNum, scratchB, c.enc.TagObject)
		c.a.Jcc(amd64.CondE, object)
		c.a.Load(retNum, amd64.R8, c.enc.ValueSize)
		c.a.Bind(object)
	}
	if verifyResults && (site.Pool != 0 || site.Super) {
		// Whichever constructor ran, the result is an object.
		object := c.a.NewLabel()
		c.heapCmpTag(retNum, scratchB, c.enc.TagObject)
		c.a.Jcc(amd64.CondE, object)
		c.a.Ud2()
		c.a.Bind(object)
	}
	if site.Super {
		// The this it binds, the context's This, which an exit does not
		// write (the VM's jitDerivedFrame, jitBindThis).
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis+c.enc.NumOffset), retNum)
	}
	c.a.Store(c.kvr(), at+c.enc.NumOffset, retNum)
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
	plain      bool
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
func (c *compiler) linkCont(lk *amd64LinkIn, st *abi.CallState) {
	lk.gs, _ = c.goState(goCallWord(lk.site), lk.v.Index, lk.v, nil)
	// The level waits for the callee as it does for a native one: the same
	// is live in its frame, in the same slots.
	c.askSame(&lk.gs.Safepoint, &st.Safepoint)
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
// description in scratchC; else goCall's call of Go. Where the function
// has to be put back, xScratch2 holds the window address (frameInX).
// The allocatable registers are as at the call of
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
		c.verifyNoNewTarget(tmp)
		if cs.plain {
			c.a.Lea(locals, regStack, c.snapshotDisp())
			c.checkWindow(locals, tmp)
		} else if !windowReady(t) {
			c.callFrame(locals, cs.frameInX)
		}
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
			// its new.target there. A derived constructor's is its
			// instance (abi.Context's Instance), its this unbound, the
			// function whose code it is its Function, which its super()
			// reads; a class's with no constructor of its own, run with
			// its parent's code (ssa.CallSite's Parent), has that function
			// in register 0.
			c.nextCtx(calleeCtx)
			c.sitePoolTop(t, top, high2, tmp)
			if t.Derived {
				c.a.Store(calleeCtx, abi.OffInstance+c.enc.NumOffset, high2)
				c.a.Store(locals, cs.vs+c.enc.NumOffset, high2)
				c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Uninitialized, tmp)
				c.siteCallee(t, top)
				c.a.Store(calleeCtx, abi.OffNewTarget, top)
				if t.Parent != 0 {
					c.movImm(tmp, uint64(t.Parent))
					c.a.Store(calleeCtx, abi.OffFunction, tmp)
					c.a.OpMem(amd64.Or, tmp, regCtx, abi.OffConsts, true)
					c.a.Store(locals, c.enc.NumOffset, tmp)
				} else {
					c.a.Store(calleeCtx, abi.OffFunction, top)
				}
			} else {
				c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, high2)
				c.a.Store(locals, cs.vs+c.enc.NumOffset, high2)
				if t.NewTarget {
					c.siteCallee(t, top)
					c.a.Store(calleeCtx, abi.OffNewTarget, top)
				}
				if t.Parent != 0 {
					c.movImm(tmp, c.enc.TagObject|uint64(uint32(t.Parent)))
					c.a.Store(locals, c.enc.NumOffset, tmp)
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
			nb, nd := c.callWords(cs.st, first+i)
			c.a.Load(top, nb, nd)
			c.a.Store(locals, at+c.enc.NumOffset, top)
			continue
		}
		c.storeImm(locals, at+c.enc.NumOffset, c.enc.Undefined, top)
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
			at := abi.OffArgs + int32(i)*goArgSize
			nb, nd := c.callWords(cs.st, first+i)
			c.a.Load(top, nb, nd)
			c.a.Store(calleeCtx, at+goArgNum, top)
		}
	}
	if t.Tail {
		// Whether its calls in tail position may give its frame up;
		// its frame Go makes, from its context, if it leaves.
		c.storeImm(calleeCtx, abi.OffTailFrame, b2u(t.TailFrame), top)
		c.storeImm(calleeCtx, abi.OffFrameThis, 0, top)
	}
	if t.Pool != 0 {
		// The receiver: the pool's last object, or none.
		c.sitePoolTop(t, top, high2, tmp)
		if t.Derived {
			// A derived constructor's: its instance, its this unbound
			// until its super() binds it, and the function whose code
			// it is, whose parent its super() constructs with.
			c.a.Store(calleeCtx, abi.OffInstance+c.enc.NumOffset, high2)
			c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Uninitialized, tmp)
			c.superFunction(t, tmp)
			c.a.Store(calleeCtx, abi.OffFunction, tmp)
		} else {
			c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, high2)
		}
		if t.NewTarget {
			// A construction's new.target, for its code's header.
			c.siteCallee(t, top)
			c.a.Store(calleeCtx, abi.OffNewTarget, top)
		}
	} else if t.Super {
		// A super()'s: the instance its construction made, the
		// parent's receiver -- a derived parent's to bind, its this
		// unbound -- new.target handed on, and the function whose
		// code runs, the parent or the class it runs the code of.
		c.a.Load(top, c.ownBase(abi.LevelInstanceNum), c.ownDisp(abi.LevelInstanceNum, abi.OffInstance+c.enc.NumOffset))
		if t.Derived {
			c.a.Store(calleeCtx, abi.OffInstance+c.enc.NumOffset, top)
			c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Uninitialized, tmp)
		} else {
			c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, top)
		}
		if t.NewTarget {
			c.a.Load(top, c.ownBase(abi.LevelNewTarget), c.ownDisp(abi.LevelNewTarget, abi.OffNewTarget))
			c.a.Store(calleeCtx, abi.OffNewTarget, top)
		}
		c.superFunction(t, top)
		c.a.Store(calleeCtx, abi.OffFunction, top)
	} else if t.ArrowThis {
		// The this it captured (arrowThis).
		c.a.Load(high2, regCtx, abi.OffCallThis)
		c.a.Load(top, high2, c.enc.NumOffset)
		c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, top)
	} else if t.PlainThis && t.Global != 0 {
		// A sloppy callee's, called plainly: the global object.
		c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.TagObject|uint64(uint32(t.Global)), top)
	} else if t.PlainThis {
		// A strict callee's, called plainly: undefined.
		c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Undefined, top)
	} else if (t.ThisSlot >= 0 || cs.site.Method || t.Forward) && !cs.direct {
		nb, nd := c.callWords(cs.st, cs.this)
		c.a.Load(top, nb, nd)
		c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, top)
	} else if !cs.receiver {
		// A plain call's receiver, undefined, as the interpreter's frame
		// has it.
		c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Undefined, top)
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
		c.genWindowForward(site, locals, calleeCtx, top, tmp)
		kept := c.a.NewLabel()
		c.a.TestMem8(callLink, c.enc.LinkFlags, abi.LinkArgs)
		c.a.Jcc(amd64.CondE, kept)
		c.givenArgs(site, tmp, amd64.R9)
		c.frameArgsCopy(calleeCtx, tmp, amd64.R9, top, high2)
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
		nb, nd := c.callWords(cs.st, first+i)
		c.a.Load(top, nb, nd)
		c.a.Store(locals, int32(i)*cs.vs+c.enc.NumOffset, top)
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
	c.a.ShiftImm(amd64.Shl, top, c.valueShift(), true)
	c.a.Op(amd64.Add, top, locals, true)
	c.storeImm(top, c.enc.NumOffset, c.enc.Undefined, high2)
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
		nb, nd := c.callWords(cs.st, cs.calleeSlot-1)
		c.a.Load(top, nb, nd)
		c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, top)
	} else {
		c.storeImm(calleeCtx, abi.OffThis+c.enc.NumOffset, c.enc.Undefined, top)
	}
	c.a.Jmp(thisDone)
	c.a.Bind(arrow)
	c.a.Load(tmp, regCtx, abi.OffCallThis)
	c.a.Load(top, tmp, c.enc.NumOffset)
	c.a.Store(calleeCtx, abi.OffThis+c.enc.NumOffset, top)
	c.a.Bind(thisDone)
	c.a.Load(callClosure, regCtx, abi.OffCallClosure)
	c.a.LeaLabel(callRet, cs.back)
	c.callWord()
}

// functionAt writes the header's address of the captures of the level's
// function, a value or a reference at disp of at: its window's register 0,
// which every call writes. They lie in the function, which the window or what
// called it keeps. It uses t.
func (c *compiler) functionAt(base, at amd64.Reg, disp int32, t amd64.Reg) {
	c.a.LoadU32(t, at, disp)
	c.capturesOf(t, t)
	c.a.Store(base, c.hvo(abi.LevelUpvalues), t)
}

// capturesOf puts in dst the address of the captures of the function whose
// reference ref is.
func (c *compiler) capturesOf(dst, ref amd64.Reg) {
	c.refToPtr(dst, refReg(ref))
	c.a.OpImm(amd64.Add, dst, c.enc.FuncCaptures, true)
}

// headerAt writes the level's header words an entry makes, past the operands'
// first, in base: its closure, cl's; no closures open on its locals; no cells
// of them until its start makes them (ssa.GoCells), whatever ran in the frame's
// slots before -- a zero stored plainly, as the closure is, the frame needing
// no barrier; and no loop of a built-in's call under way. Where its captured
// bindings' cells are is functionAt's to say.
func (c *compiler) headerAt(base, cl amd64.Reg) {
	c.a.Store(base, c.hvo(abi.LevelClosure), cl)
	c.a.StoreImm(base, c.hvo(abi.LevelOpen), 0)
	if c.header[abi.LevelCells] >= 0 {
		c.a.StoreImm(base, c.hvo(abi.LevelCells), 0)
	}
	// The core's depth word (abi.LevelDepth), which every entry's caller
	// passes it (regDepth); no loop of a built-in's call under way,
	// where the code makes such loops (abi.LevelLoop).
	c.a.Store(base, c.hvo(abi.LevelDepth), regDepth)
	if c.header[abi.LevelLoop] >= 0 {
		c.a.StoreImm(base, c.hvo(abi.LevelLoop), 0)
	}
	for _, w := range [5]abi.LevelWord{
		abi.LevelCallCallee,
		abi.LevelNewTarget,
		abi.LevelFunction,
		abi.LevelGenObject,
		abi.LevelGenCursor,
	} {
		if c.header[w] >= 0 {
			c.a.StoreImm(base, c.hvo(w), 0)
		}
	}
}

// derivedEntry has a derived constructor's call entry (ssa.Func's This)
// take into its header the words its native caller -- a construction, a
// super() -- wrote in its context for it: its this binding, its instance,
// its new.target and its function (abi.LevelThisNum, LevelInstanceNum,
// LevelNewTarget, LevelFunction), and code with calls of itself in tail
// position its TailFrame and FrameThis -- the words of derivedWords its
// header lays. The context's NewTarget it leaves with none (ssa.CallSite's
// NewTarget). A pointer is stored as the context's was, plainly: the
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
	if c.header[abi.LevelNewTarget] >= 0 {
		// Taken: a call that gives none finds none there.
		c.a.StoreImm(regCtx, abi.OffNewTarget, 0)
	}
}

// checkWindow traps, in the code of a heap that checks what is done to it,
// where the window at window, a fixed distance from the caller's operands, is
// not where the VM's stack's top is. It uses r and the flags.
func (c *compiler) checkWindow(window, r amd64.Reg) {
	if !c.enc.CheckRefs {
		return
	}
	ok := c.a.NewLabel()
	c.callFrame(r, false)
	c.a.Op(amd64.Cmp, r, window, true)
	c.a.Jcc(amd64.CondE, ok)
	c.a.Ud2()
	c.a.Bind(ok)
}

// verifyNoNewTarget, in a quickjs_verify build, runs into a trap where the
// context's NewTarget is not none: as it is wherever native code is but
// between a construction's or a super()'s write of it and its callee's
// entry (derivedEntry). Through r.
func (c *compiler) verifyNoNewTarget(r amd64.Reg) {
	if !verifyResults {
		return
	}
	none := c.a.NewLabel()
	c.a.Load(r, regCtx, abi.OffNewTarget)
	c.a.Op(amd64.Test, r, r, true)
	c.a.Jcc(amd64.CondE, none)
	c.a.Ud2()
	c.a.Bind(none)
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
// into the code writes them; and their count in its header
// (abi.LevelArgc), before the entry fills its locals. When inPlace is true
// and callRegs == 2, a caller that set abi.ArgcInPlace in Context.Argc has
// already placed the arguments at base[2..], so the copy loop is moved out
// of line. q arrives holding the clamped argument count from areaArgc. It
// uses scratchB, scratchC and the registers p and q, which the entry is
// done with.
func (c *compiler) argsEntry(base, p, q amd64.Reg, inPlace bool) {
	vs := int32(c.enc.ValueSize)
	if unsafe.Sizeof(abi.GoArg{}) != 16 || vs != 8 {
		panic(fmt.Errorf("%w: an argument area of %d-byte values", ErrLayout, vs))
	}
	areaDisp := int32(c.callRegs()) * vs
	emitCopy := func(done amd64.Label) {
		c.a.Op(amd64.Test, q, q, true)
		c.a.Jcc(amd64.CondE, done)
		c.a.Lea(p, regCtx, abi.OffArgs)
		c.a.Lea(scratchC, base, areaDisp)
		loop := c.a.NewLabel()
		c.a.Bind(loop)
		c.a.Load(scratchB, p, goArgNum)
		c.a.Store(scratchC, 0, scratchB)
		c.a.OpImm(amd64.Add, p, goArgSize, true)
		c.a.OpImm(amd64.Add, scratchC, vs, true)
		c.a.OpImm(amd64.Sub, q, 1, true)
		c.a.Jcc(amd64.CondNE, loop)
	}
	// q arrives holding the clamped count from areaArgc (callEntry, tailEntry).
	c.a.Load(scratchB, regCtx, abi.OffArgc)
	c.a.StoreImm(c.kvr(), c.hvo(abi.LevelArgcRef), 0)
	if inPlace && c.callRegs() == 2 {
		copyArgs, done := c.a.NewLabel(), c.a.NewLabel()
		c.a.TestImm(scratchB, abi.ArgcInPlace, false)
		c.a.Jcc(amd64.CondE, copyArgs)
		c.a.OpImm(amd64.And, scratchB, ^int32(abi.ArgcInPlace), true)
		c.a.Store(c.kvr(), c.hvo(abi.LevelArgc), scratchB)
		c.a.Bind(done)
		c.addColdFunc(func() {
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
	c.a.ShiftImm(amd64.Shr, r, c.valueShift(), true)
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

// callWords locates a slot's 8-byte Value word in the call's records, which
// name it by its place, or the frame.
func (c *compiler) callWords(st *abi.CallState, slot int) (amd64.Reg, int32) {
	place := c.f.SlotAt(slot)
	for i := range st.Records {
		if rec := &st.Records[i]; int(rec.Slot) == place {
			at := c.recordSpill(rec)
			return c.kvr(), c.spillDisp(at)
		}
	}
	if st.SharesSlot(place) {
		panic(fmt.Errorf("%w: a call's operand it wrote no word of", ErrLayout))
	}
	return c.slotAddr(slot, scratchC)
}

// callFrame computes the callee's frame address past the stack's top.
func (c *compiler) callFrame(locals amd64.Reg, framed bool) {
	if framed {
		c.a.MovQFromX(locals, xScratch2)
		return
	}
	c.a.Load(locals, regCtx, abi.OffStackTop)
	c.a.Load(locals, locals, 0)
	c.a.ShiftImm(amd64.Shl, locals, c.valueShift(), true)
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
			base, disp := c.slotAddr(sv.frame-1, scratchA)
			if sv.float {
				c.a.LoadSD(amd64.XReg(sv.reg), base, disp)
			} else {
				c.a.Load(amd64.Reg(sv.reg), base, disp)
			}
			continue
		}
		if sv.float {
			c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
		} else if sv.wide {
			c.spillLoadWide(amd64.Reg(sv.reg), sv.slot)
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
	if (site.Copies != 0 || site.DefineNext || site.ArrayIter != 0 || site.Append) && len(v.Args) == 2 && c.enc.ValueSize == 8 && c.enc.ShapeNext != 0 {
		// An object spread by the layouts where the VM has made one so
		// (copyProps), a literal's field along its shape's first
		// transition (defineNext), an array spread by its elements
		// (spreadElems), an element appended (appendElem), any other
		// Go's.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.goArg(v, abi.OffGoArgs, v.Args[0])
		c.goArg(v, abi.OffGoArgs+goArgSize, v.Args[1])
		switch {
		case site.DefineNext:
			c.defineNext(v, site, slow)
		case site.ArrayIter != 0:
			c.spreadElems(v, site, slow)
		case site.Append:
			c.appendElem(v, slow)
		default:
			c.copyProps(v, site, slow)
		}
		c.a.Jmp(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), guard, false)
		c.a.Bind(join)
		c.a.Load(scratchA, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
		c.setG(v, scratchA)
		return
	}
	if restMakes(site, len(v.Args), c.enc) {
		// An object pattern's rest by its source's layout, where the VM has
		// made one so (restMake);
		// any other Go's.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		for i, x := range v.Args {
			c.goArg(v, abi.OffGoArgs+int32(i)*int32(unsafe.Sizeof(abi.GoArg{})), x)
		}
		c.restMake(v, site, slow)
		c.a.Jmp(join)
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
	if site.StepResult && len(site.Results) != 0 && c.enc.IterState != 0 {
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
	if site.Go == ssa.GoKeyedWrite && len(v.Args) == 3 && c.enc.ValueSize == 8 {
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
	if site.Go == ssa.GoHas && site.Argc == 0 && len(v.Args) == 2 && c.enc.ValueSize == 8 {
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
		c.storeImm(regCtx, abi.OffGoArgs+goArgRef, uint64(site.Pool), scratchA)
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
		c.storeImm(regCtx, abi.OffGoArgs+goArgRef, uint64(site.Pool), scratchA)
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
		c.storeImm(regCtx, abi.OffGoArgs+goArgRef, uint64(site.Pool), scratchA)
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
// cell cleared -- as V8's code allocates the object
// CreateObjectWithoutProperties would. Anything else goes to slow, the
// leaf's call, which fills the pool again (the VM's jitCreateFill). It
// goes on at done. It uses every scratch register.
func (c *compiler) createMake(v *ssa.Value, slow, done amd64.Label) {
	site := v.Calls()[0]
	x := v.Args[len(v.Args)-1]
	fail := guardLabel(c, slow)
	w := c.gpr(x, scratchA)
	c.heapCmpTag(w, scratchB, c.enc.TagObject)
	fail.jump(amd64.CondNE)
	c.a.MovRR32(scratchC, w)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.CmpMem(scratchC, scratchA, abi.OffPoolProtoRef, false)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.poolTakeLoaded(v, site)
	c.a.Jmp(done)
}

// leafCall calls a leaf (ssa.GoLeaf) through the VM's routine for them
// (abi.Encoding's LeafFast), as V8's code calls a fast API function: the
// receiver's and the arguments' words written to the context's operands
// -- not the function's, which Go takes from the call's description
// (abi.GoCallState's Leaf) -- what is live in registers saved, the
// description's address in RCX and where to come back in RAX, and a jump
// to the routine, which comes straight back, the result's word in R11,
// or, where Go did nothing, to the refusal's code. Neither the code's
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
	c.askSaves(&st.Safepoint, v, nil)
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.frame != 0:
			// Read back from the frame's slot, which holds it.
		case sv.float:
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, amd64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	back, fail := c.a.NewLabel(), c.a.NewLabel()
	left := c.goLeave()
	c.frameOut()
	c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
	c.a.LeaLabel(scratchA, back)
	c.comesBack(&st.Safepoint, back)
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
		c.heapCmpTag(w, scratchC, c.enc.TagString)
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
	c.a.Store(regCtx, abi.OffGoArgs+goArgRef, scratchA)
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

// blockTake takes the runtime's pool's next blank engine-heap FlatASCIIString
// Ref (abi.Encoding's HostNumberPool) into xScratch0, or goes to ret1 where
// the runtime has no pool and to ret2 where the pool has run out. Uses
// scratchA and scratchC (preserving scratchB).
func (c *compiler) blockTake(ret1, ret2 amd64.Label) {
	c.a.Load(scratchC, regCtx, abi.OffHost)
	c.a.Load(scratchC, scratchC, c.enc.HostNumberPool)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, ret1)
	c.a.Load(scratchA, scratchC, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, ret2)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.Store(scratchC, abi.OffPoolCount, scratchA)
	c.a.LeaIdx(scratchC, scratchC, scratchA, 4, abi.OffPoolRefs)
	c.a.LoadU32(scratchA, scratchC, 0)
	c.a.StoreImm32(scratchC, 0, 0)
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
	if !remat(x) {
		if c.isLazy(x) {
			if x.Op == ssa.OpLoadSlot {
				base, disp := c.slotAddr(x.Aux, scratchA)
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
	// The string operand's length in code units in scratchA, its tagged
	// Value already in scratchA.
	length := func() {
		c.valueToPtr(scratchB, scratchA)
		c.a.LoadU32(scratchA, scratchB, c.enc.StrLength)
	}
	// Where operand i is a string and the other a number: the number an
	// int32, the string's length at most room less a digit.
	strNum := func(s, n int, cold amd64.Label) {
		if units[s] < 0 {
			word(s)
			c.heapCmpTag(scratchA, scratchC, c.enc.TagString)
			c.a.Jcc(amd64.CondNE, call)
			length()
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
		c.heapCmpTag(scratchA, scratchC, c.enc.TagString)
		c.a.Jcc(amd64.CondE, str)
		strNum(0, 1, colds[1])
		c.a.Bind(str)
		length()
		c.a.OpImm(amd64.Cmp, scratchA, int32(room-units[0]), true)
		c.a.Jcc(amd64.CondA, call)
		c.a.Jmp(colds[0])
	case units[1] >= 0:
		// x + "k".
		str := c.a.NewLabel()
		word(0)
		c.heapCmpTag(scratchA, scratchC, c.enc.TagString)
		c.a.Jcc(amd64.CondE, str)
		strNum(1, 0, colds[2])
		c.a.Bind(str)
		length()
		c.a.OpImm(amd64.Cmp, scratchA, int32(room-units[1]), true)
		c.a.Jcc(amd64.CondA, call)
		c.a.Jmp(colds[0])
	default:
		left, num := c.a.NewLabel(), c.a.NewLabel()
		word(0)
		c.heapCmpTag(scratchA, scratchC, c.enc.TagString)
		c.a.Jcc(amd64.CondNE, left)
		word(1)
		c.heapCmpTag(scratchA, scratchC, c.enc.TagString)
		c.a.Jcc(amd64.CondNE, num)
		// Two strings: their lengths' sum at most the room.
		word(0)
		length()
		c.a.MovQToX(xScratch2, scratchA)
		word(1)
		length()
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
// NaN, is the call. The sum goes to v and to its keep cell, as Go writes
// it. It is entered with nothing in the scratch registers, goes on at done
// or at call, the call in line, and uses every scratch register.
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
	c.a.Jmp(done)
}

// stringAddSite is stringAddCall's code out of line: the operands to the
// context's GoArgs, the routine's answer v's result, the pool filled again
// where it ran out, the call in line otherwise.
func (c *compiler) stringAddSite(v *ssa.Value, call, done amd64.Label) {
	keep := c.keepDisp(v.Index)
	if !c.stringAddUsed {
		c.stringAddStr, c.stringAddUsed = c.a.NewLabel(), true
		c.addCold(amd64Cold{kind: amd64ColdStringAddRoutine, l0: c.stringAddStr})
	}
	top, made, back := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(top)
	c.goArg(nil, abi.OffGoArgs, v.Args[0])
	c.goArg(nil, abi.OffGoArgs+goArgSize, v.Args[1])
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
	c.a.Store(regCtx, abi.OffGoArgs+goArgRef, scratchA)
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
// and 1, a FlatASCII string or an int32 each, the keep cell of the sum in
// abi.Context's NumberSlots' high half: each operand's bytes (or an int32's
// digits, counted), their sum at most a blank string's room, neither empty,
// a blank FlatASCII string of the runtime's pool taken (blockTake), the
// bytes copied and the digits written into it, its StrLength and StrByteLen
// written, and the tagged String Value given to the keep cell. Its counts
// are kept in abi.Context's NumberTemps. It answers in scratchA as
// numberStringCall does and uses every scratch register.
func (c *compiler) stringAddRoutine() {
	arg := func(i int) int32 { return abi.OffGoArgs + int32(i)*goArgSize }
	tmp := func(i int) int32 { return abi.OffNumberTemps + int32(i)*8 }
	const tLen0, tLen1, tUnits, tFlags = 0, 1, 2, 3
	// Bits in tFlags: bit 0 = notASCII, bit 1 = result EndsHigh (StrFlagEndsHigh),
	// bit 2 = result StartsLow (StrFlagStartsLow), bit 3 = left EndsHigh.
	const (
		flagNotASCII  = 1
		flagEndsHigh  = 2 // heap.StrFlagEndsHigh
		flagStartsLow = 4 // heap.StrFlagStartsLow
		flagLeftHigh  = 8
		strFlagBuild  = 8 // heap.StrFlagBuilding
	)
	ret0, ret1, ret2, back := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Store(regCtx, abi.OffNumberBack, scratchA)
	c.storeImm(regCtx, tmp(tUnits), 0, scratchA)
	c.storeImm(regCtx, tmp(tFlags), 0, scratchA)
	for i := range 2 {
		num, next, again := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
		c.a.Bind(again)
		c.a.Load(scratchA, regCtx, arg(i)+goArgNum)
		c.heapCmpTag(scratchA, scratchB, c.enc.TagString)
		c.a.Jcc(amd64.CondNE, num)
		c.valueToPtr(scratchC, scratchA)
		thin := c.a.NewLabel()
		c.a.LoadU8(scratchB, scratchC, c.enc.HeaderKind)
		c.a.OpImm(amd64.Sub, scratchB, int32(c.enc.KindFlatASCII), false)
		c.a.OpImm(amd64.Cmp, scratchB, 1, false)
		c.a.Jcc(amd64.CondA, thin)
		c.addColdFunc(func() {
			// A flattened rope is the string it leads to, for all that reads
			// the operand after this.
			c.a.Bind(thin)
			c.a.OpImm(amd64.Cmp, scratchB, int32(abi.StrKindThin)-int32(c.enc.KindFlatASCII), false)
			c.a.Jcc(amd64.CondNE, ret1)
			c.a.LoadU32(scratchA, scratchC, abi.StrThinTo)
			c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts+8, true) // Consts[1] == TagString
			c.a.Store(regCtx, arg(i)+goArgNum, scratchA)
			c.a.Jmp(again)
		})
		// Reject strings currently being grown in place by a builder.
		c.a.TestMem8(scratchC, c.enc.HeaderAux16, strFlagBuild)
		c.a.Jcc(amd64.CondNE, ret1)
		// Record notASCII and surrogate boundary flags when KindFlatUTF8String.
		isASCII := c.a.NewLabel()
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondE, isASCII)
		c.a.Load(scratchA, regCtx, tmp(tFlags))
		c.a.OpImm(amd64.Or, scratchA, flagNotASCII, true)
		c.a.LoadU8(scratchB, scratchC, c.enc.HeaderAux16)
		if i == 0 {
			// Copy StrFlagStartsLow (bit 2) and record left's StrFlagEndsHigh (bit 1 -> bit 3).
			noLow := c.a.NewLabel()
			c.a.TestImm(scratchB, flagStartsLow, false)
			c.a.Jcc(amd64.CondE, noLow)
			c.a.OpImm(amd64.Or, scratchA, flagStartsLow, true)
			c.a.Bind(noLow)
			noHigh := c.a.NewLabel()
			c.a.TestImm(scratchB, flagEndsHigh, false)
			c.a.Jcc(amd64.CondE, noHigh)
			c.a.OpImm(amd64.Or, scratchA, flagLeftHigh, true)
			c.a.Bind(noHigh)
		} else {
			// Bail to Go if left EndsHigh and right StartsLow (surrogate pair join).
			noJoin := c.a.NewLabel()
			c.a.TestImm(scratchB, flagStartsLow, false)
			c.a.Jcc(amd64.CondE, noJoin)
			c.a.TestImm(scratchA, flagLeftHigh, false)
			c.a.Jcc(amd64.CondNE, ret1)
			c.a.Bind(noJoin)
			noHigh := c.a.NewLabel()
			c.a.TestImm(scratchB, flagEndsHigh, false)
			c.a.Jcc(amd64.CondE, noHigh)
			c.a.OpImm(amd64.Or, scratchA, flagEndsHigh, true)
			c.a.Bind(noHigh)
		}
		c.a.Store(regCtx, tmp(tFlags), scratchA)
		c.a.Bind(isASCII)
		c.a.LoadU32(scratchB, scratchC, c.enc.StrByteLen)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondE, ret1)
		c.a.Store(regCtx, tmp(i), scratchB)
		c.a.LoadU32(scratchB, scratchC, c.enc.StrLength)
		c.a.AddMem(scratchB, regCtx, tmp(tUnits))
		c.a.Store(regCtx, tmp(tUnits), scratchB)
		c.a.Jmp(next)
		// An int32's digits and its sign, counted.
		c.a.Bind(num)
		c.cmpWord(scratchA, abi.NumberLimit)
		c.a.Jcc(amd64.CondAE, ret1)
		c.numberInt(ret1)
		c.digitCount()
		c.a.Store(regCtx, tmp(i), scratchC)
		c.a.AddMem(scratchC, regCtx, tmp(tUnits))
		c.a.Store(regCtx, tmp(tUnits), scratchC)
		c.a.Bind(next)
	}
	c.a.Load(scratchA, regCtx, tmp(tLen0))
	c.a.AddMem(scratchA, regCtx, tmp(tLen1))
	// Pooled block holds StringHdrSize + NumberStringRoom bytes (32B):
	// FlatASCIIString payload starts at StringHdrSize (16B -> up to 16B),
	// FlatUTF8String payload starts at StringHdrSize+8 (24B -> up to 8B).
	c.a.Load(scratchB, regCtx, tmp(tFlags))
	c.a.TestImm(scratchB, flagNotASCII, false)
	roomUTF8, roomOK := c.a.NewLabel(), c.a.NewLabel()
	c.a.Jcc(amd64.CondNE, roomUTF8)
	c.a.OpImm(amd64.Cmp, scratchA, abi.NumberStringRoom, true)
	c.a.Jcc(amd64.CondA, ret1)
	c.a.Jmp(roomOK)
	c.a.Bind(roomUTF8)
	c.a.OpImm(amd64.Cmp, scratchA, abi.NumberStringRoom-8, true)
	c.a.Jcc(amd64.CondA, ret1)
	c.a.Bind(roomOK)
	c.blockTake(ret1, ret2)
	// Initialize destination header for FlatUTF8String if notASCII, and place
	// payload write pointer in xScratch1.
	c.a.MovQFromX(scratchC, xScratch0)
	c.refToPtr(scratchC, refC)
	c.a.Load(scratchB, regCtx, tmp(tFlags))
	c.a.TestImm(scratchB, flagNotASCII, false)
	dstUTF8, dstReady := c.a.NewLabel(), c.a.NewLabel()
	c.a.Jcc(amd64.CondNE, dstUTF8)
	c.a.Lea(scratchC, scratchC, c.enc.StringHdrSize)
	c.a.Jmp(dstReady)
	c.a.Bind(dstUTF8)
	c.movImm(scratchA, uint64(c.enc.KindFlatASCII+1))
	c.a.Store8(scratchC, c.enc.HeaderKind, scratchA)
	c.a.OpImm(amd64.And, scratchB, flagEndsHigh|flagStartsLow, false)
	c.a.Store16(scratchC, c.enc.HeaderAux16, scratchB)
	c.a.StoreImm(scratchC, c.enc.StringHdrSize, 0) // Units16 = RefNull
	c.a.Lea(scratchC, scratchC, c.enc.StringHdrSize+8)
	c.a.Bind(dstReady)
	c.a.MovQToX(xScratch1, scratchC)
	for i := range 2 {
		num, next := c.a.NewLabel(), c.a.NewLabel()
		c.a.Load(scratchA, regCtx, arg(i)+goArgNum)
		c.heapCmpTag(scratchA, scratchB, c.enc.TagString)
		c.a.Jcc(amd64.CondNE, num)
		c.valueToPtr(scratchA, scratchA)
		c.a.LoadU8(scratchB, scratchA, c.enc.HeaderKind)
		c.a.OpImm(amd64.Sub, scratchB, int32(c.enc.KindFlatASCII), false)
		c.a.LeaIdx(scratchA, scratchA, scratchB, 8, c.enc.StringHdrSize)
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
	// Store ByteLen and UTF-16 Length.
	c.a.MovQFromX(scratchC, xScratch0)
	c.refToPtr(scratchB, refC)
	c.a.Load(scratchA, regCtx, tmp(tLen0))
	c.a.AddMem(scratchA, regCtx, tmp(tLen1))
	c.a.Store32(scratchB, c.enc.StrByteLen, scratchA)
	c.a.Load(scratchA, regCtx, tmp(tUnits))
	c.a.Store32(scratchB, c.enc.StrLength, scratchA)
	c.numberOut()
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
// the other offset. The string kept is stored as a reference into a table
// of the runtime's, the string given as a value into the frame: neither
// takes a barrier. Anything else is Go's: no number, -0, NaN, an infinity,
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
	c.a.LoadU32(scratchC, scratchC, hns+abi.NumberStringText)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondNE, have)
	c.a.Jmp(miss)
	c.a.Bind(small)
	c.a.Load(scratchC, regCtx, abi.OffHost)
	c.a.Load(scratchC, scratchC, c.enc.HostIntStrings)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, ret1)
	c.a.LeaIdx(scratchC, scratchC, scratchB, 4, 0)
	c.a.LoadU32(scratchC, scratchC, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondNE, have)
	// Not made yet: made here.
	c.a.Bind(miss)
	c.numberMake(ret1, ret2)
	c.a.Jmp(ret0)
	// Made already, 32-bit String Ref in scratchC.
	c.a.Bind(have)
	c.numberOut()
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

// numberBits loads the word of the value numberStringCall converts into
// scratchA.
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

// numberOut boxes the 32-bit String Ref in scratchC as TagString and stores
// it into the output slot numberStringCall converts for. Uses scratchA and
// scratchC.
func (c *compiler) numberOut() {
	c.a.MovRR32(scratchC, scratchC)
	c.a.OpMem(amd64.Or, scratchC, regCtx, abi.OffConsts+8, true) // Consts[1] == TagString
	c.numberSlotAddr(4)
	c.a.Store(scratchA, 0, scratchC)
}

// numberMake makes the FlatASCIIString of the integer in scratchB,
// numberStringCall's string not made yet, and gives it where it goes: to
// ret1 where the runtime has no pool, to ret2 where it has run out. The
// pool's next blank string Ref is taken (blockTake).
func (c *compiler) numberMake(ret1, ret2 amd64.Label) {
	hns := c.enc.HostNumberStrings
	c.blockTake(ret1, ret2)
	// Its sign, then one place past its last digit for each power of ten
	// it reaches, and its digits from the last, each the remainder of the
	// quotient by ten made by the reciprocal's multiplication, exact below
	// 2^34/6.
	positive, count, counted, digit := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.MovQFromX(scratchC, xScratch0)
	c.refToPtr(scratchC, refC)
	c.a.Lea(scratchC, scratchC, c.enc.StringHdrSize)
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
	c.refToPtr(scratchC, refC)
	c.a.Op(amd64.Sub, scratchA, scratchC, true)
	c.a.OpImm(amd64.Sub, scratchA, c.enc.StringHdrSize, true)
	c.a.Store32(scratchC, c.enc.StrByteLen, scratchA)
	c.a.Store32(scratchC, c.enc.StrLength, scratchA)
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
	c.a.MovQFromX(scratchA, xScratch0)
	c.a.Store32(scratchC, hns+abi.NumberStringText, scratchA)
	c.a.Jmp(kept)
	c.a.Bind(candidate)
	c.a.Store(scratchC, hns+abi.NumberStringCandidate, scratchA)
	c.a.Jmp(kept)
	c.a.Bind(table)
	c.a.Load(scratchC, regCtx, abi.OffHost)
	c.a.Load(scratchC, scratchC, c.enc.HostIntStrings)
	c.a.LeaIdx(scratchA, scratchC, scratchB, 4, 0)
	c.a.MovQFromX(scratchC, xScratch0)
	c.a.Store32(scratchA, 0, scratchC)
	c.a.Bind(kept)
	c.a.MovQFromX(scratchC, xScratch0)
	c.numberOut()
}

// ptrStore stores the pointer of Go's in scratchC at the address in
// scratchA: as it is, or, marking, with Go's write barrier (refStore),
// which shades the pointer it overwrites and the one it writes. Marking,
// it uses every scratch register.
func (c *compiler) ptrStore(marking bool) {
	if !marking {
		c.a.Store(scratchA, 0, scratchC)
		return
	}
	c.refStore()
}

// keepObject writes the 8-byte tagged object Value at the context's from,
// an operand's, as call v's result, to its keep cell. It uses scratchA.
func (c *compiler) keepObject(v *ssa.Value, from int32) {
	keep := c.keepDisp(v.Index)
	c.a.Load(scratchA, regCtx, from)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, scratchA)
}

// copyProps makes the object spread v, of its target and its source
// (ssa.CallSite's Copies), as the VM's table of spreads by layout says
// (abi.CopyBits) -- both objects, the entry's for their shapes, no index
// record, room in the target's table for the values -- and goes to slow
// otherwise, having written nothing: the source's values at the entry's
// positions appended to the target's table, its length and its shape the
// entry's, as the VM's jitCopyFast makes it, as V8's CloneObjectIC copies
// a fast object by its map. The operands' words, which goCall wrote, and
// what the copy keeps between its steps, are in the context's GoArgs. The
// result is the target, in the call's keep cell. It uses every scratch
// register.
func (c *compiler) copyProps(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	tgt, src := abi.OffGoArgs, abi.OffGoArgs+goArgSize
	// The copy's state: the entry, the values left, the next position,
	// where the next value goes, the source's values, the next slot index,
	// the target shape's recordID, and whether tgt's props are out-of-line.
	at := func(i int32) int32 { return abi.OffGoArgs + 2*goArgSize + i*8 }
	entry, left, next, dst, vals, slotIdx, nextID, isOOL := at(0), at(1), at(2), at(3), at(4), at(5), at(6), at(7)
	needLen, dstRec := at(8), at(9)
	for _, o := range []int32{tgt, src} {
		c.a.Load(scratchA, regCtx, o+goArgNum)
		c.heapExtractRef(scratchB, scratchA, scratchC, c.enc.TagObject, slow)
	}
	// Resolve source shape into scratchA and target shape into scratchC.
	c.refToPtr(scratchB, refB) // srcPtr (last iteration loaded src)
	c.a.LoadU32(scratchB, scratchB, c.enc.HeaderAux32)
	c.heapShapePtr(scratchA, scratchB, scratchC, slow)
	c.a.Store(regCtx, vals, scratchA) // temporarily hold srcShape
	c.a.LoadU32(scratchB, regCtx, tgt+goArgNum)
	c.refToPtr(scratchB, refB)
	c.a.LoadU32(scratchB, scratchB, c.enc.HeaderAux32)
	c.heapShapePtr(scratchC, scratchB, scratchA, slow)
	c.a.Load(scratchA, regCtx, vals) // srcShape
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
	// Verify target shape matches CopyFrom.
	c.a.LoadU32(scratchA, regCtx, tgt+goArgNum)
	c.refToPtr(scratchA, refA)
	c.a.LoadU32(scratchA, scratchA, c.enc.HeaderAux32)
	c.a.Store(regCtx, entry, scratchB)
	c.heapShapePtr(scratchC, scratchA, scratchB, slow)
	c.a.Load(scratchB, regCtx, entry)
	c.a.CmpMem(scratchC, scratchB, abi.CopyFrom, true)
	c.a.Jcc(amd64.CondNE, slow)
	// Target shape CopyTo must have a live recordID before mutating tgt.
	c.a.Load(scratchC, scratchB, abi.CopyTo)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU32(scratchC, scratchC, c.enc.ShapeRecordID)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(regCtx, nextID, scratchC)
	// Room in tgt's property backing store (inline or out-of-line PropStore):
	// copyLen (+ 1 if CopyRec != 0).
	c.a.Load(scratchC, scratchB, abi.CopySlots+8)
	c.a.Store(regCtx, left, scratchC)
	c.a.Store(regCtx, needLen, scratchC)
	// If CopyRec != 0, validate target flags, source RecordWordObj, and
	// non-empty pool with sufficient room before mutating anything.
	noRecCheck := c.a.NewLabel()
	c.a.LoadU32(scratchC, scratchB, abi.CopyRec)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, noRecCheck)
	c.a.LoadU32(scratchA, regCtx, tgt+goArgNum)
	c.refToPtr(scratchA, refA)
	c.a.TestMem8(scratchA, c.enc.ObjectFlags+1, c.enc.FlagRecord|c.enc.FlagWatched)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.IncMem(regCtx, needLen)
	c.a.LoadU32(scratchA, regCtx, src+goArgNum)
	c.refToPtr(scratchA, refA)
	c.a.LoadU32(scratchA, scratchA, c.enc.ObjVals)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondE, slow)
	c.refToPtr(scratchA, refA)
	c.a.OpImm(amd64.Sub, scratchC, 1, false)
	c.a.LoadIdx(scratchA, scratchA, scratchC, 8, 0) // recVal
	c.heapExtractRef(scratchA, scratchA, scratchC, c.enc.RecordTag, slow)
	c.refToPtr(scratchA, refA) // srcRecPtr
	c.a.LoadU8(scratchC, scratchA, c.enc.HeaderKind)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.KindRecordWord), false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchB, regCtx, entry)
	c.a.Load(scratchC, scratchB, abi.CopyPool)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchB, scratchC, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, slow)
	// The pool's room holds the source's values: as many as its room, or as
	// its mask has bits.
	c.a.LoadU16(scratchB, scratchA, c.enc.HeaderAux16)
	c.a.CmpMem(scratchB, scratchC, abi.OffPoolRoom, true)
	c.a.Jcc(amd64.CondBE, noRecCheck)
	c.a.Load(scratchB, scratchC, abi.OffPoolRoom)
	c.a.Load(scratchA, scratchA, c.enc.RecordWordMask)
	bits := c.a.NewLabel()
	c.a.Bind(bits)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, noRecCheck)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Jcc(amd64.CondB, slow)
	c.a.Lea(scratchC, scratchA, -1)
	c.a.Op(amd64.And, scratchA, scratchC, true)
	c.a.Jmp(bits)
	c.a.Bind(noRecCheck)
	c.a.Load(scratchC, regCtx, needLen)
	c.a.LoadU32(scratchA, regCtx, tgt+goArgNum)
	c.refToPtr(scratchA, refA)
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjVals)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, slow)
	ool, haveRoom := c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjValn)
	c.a.OpImm(amd64.Cmp, scratchB, 255, false)
	c.a.Jcc(amd64.CondE, ool)
	// Inline: oldLen + n <= InlineCap and oldLen + n < 255.
	c.a.Store(regCtx, slotIdx, scratchB)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.OpImm(amd64.Cmp, scratchC, 255, true)
	c.a.Jcc(amd64.CondAE, slow)
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjInlineCap)
	c.a.Op(amd64.Cmp, scratchC, scratchB, false)
	c.a.Jcc(amd64.CondA, slow)
	c.a.StoreImm(regCtx, isOOL, 0)
	c.a.Jmp(haveRoom)
	c.a.Bind(ool)
	c.heapObjPropsPtr(scratchB, scratchA)
	c.a.LoadU32(scratchB, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.Store(regCtx, slotIdx, scratchB)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.heapObjPropsPtr(scratchB, scratchA)
	c.a.CmpMem(scratchC, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap, false)
	c.a.Jcc(amd64.CondA, slow)
	c.a.StoreImm(regCtx, isOOL, 1)
	c.a.Bind(haveRoom)
	c.heapObjPropsPtr(scratchC, scratchA)
	c.a.Load(scratchB, regCtx, slotIdx)
	c.a.LeaIdx(scratchB, scratchC, scratchB, 8, 0)
	c.a.Store(regCtx, dst, scratchB)
	// Source properties pointer (only needed when left > 0).
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchC, regCtx, left)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.LoadU32(scratchA, regCtx, src+goArgNum)
	c.refToPtr(scratchA, refA)
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjVals)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, slow)
	c.refToPtr(scratchB, refB)
	c.a.Store(regCtx, vals, scratchB)
	c.a.Load(scratchB, regCtx, entry)
	c.a.Load(scratchC, scratchB, abi.CopySlots)
	c.a.Store(regCtx, next, scratchC)
	// Each 8-byte Value from its position in the source's table.
	c.a.Bind(loop)
	c.a.Load(scratchA, regCtx, next)
	c.a.LoadU32(scratchB, scratchA, 0)
	c.a.OpImm(amd64.Add, scratchA, 4, true)
	c.a.Store(regCtx, next, scratchA)
	c.a.Load(scratchA, regCtx, vals)
	c.a.LoadIdx(scratchC, scratchA, scratchB, 8, 0)
	c.a.Load(scratchB, regCtx, dst)
	c.a.Store(scratchB, 0, scratchC)
	c.a.OpImm(amd64.Add, scratchB, 8, true)
	c.a.Store(regCtx, dst, scratchB)
	c.a.LoadU32(scratchA, regCtx, tgt+goArgNum)
	c.a.Load(scratchB, regCtx, slotIdx)
	c.heapPropBarrier(refA, scratchC, -1, scratchB)
	c.a.Load(scratchB, regCtx, slotIdx)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.Store(regCtx, slotIdx, scratchB)
	c.a.DecMem(regCtx, left)
	c.a.Jcc(amd64.CondNE, loop)
	c.a.Bind(done)
	// If CopyRec != 0, pop a pooled RecordWordObj, copy mask and values,
	// append TagElemsRecordSlot|dstRecRef to tgt, and set objElemRecord.
	recDone := c.a.NewLabel()
	c.a.Load(scratchB, regCtx, entry)
	c.a.LoadU32(scratchC, scratchB, abi.CopyRec)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, recDone)
	c.a.Load(scratchA, scratchB, abi.CopyPool)
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.LeaIdx(scratchA, scratchA, scratchB, 4, abi.OffPoolRefs)
	c.a.LoadU32(scratchB, scratchA, 0) // dstRecRef
	c.a.Store(regCtx, dstRec, scratchB)
	c.a.Op(amd64.Xor, scratchB, scratchB, false)
	c.a.Store32(scratchA, 0, scratchB)
	// Copy Mask and popcnt(Mask) values from srcRecPtr to dstRecPtr.
	c.a.LoadU32(scratchA, regCtx, src+goArgNum)
	c.refToPtr(scratchA, refA)
	c.heapObjPropsPtr(scratchA, scratchA)
	c.a.OpImm(amd64.Sub, scratchC, 1, false)
	c.a.LeaIdx(scratchA, scratchA, scratchC, 8, 0)
	c.a.LoadU32(scratchA, scratchA, 0) // srcRecRef
	c.refToPtr(scratchA, refA)
	c.a.Load(scratchB, regCtx, dstRec)
	c.refToPtr(scratchB, refB) // dstRecPtr
	c.a.Load(scratchC, scratchA, c.enc.RecordWordMask)
	c.a.Store(scratchB, c.enc.RecordWordMask, scratchC)
	recCopied := c.a.NewLabel()
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, recCopied)
	c.a.OpImm(amd64.Add, scratchA, c.enc.RecordWordHdrSize, true)
	c.a.OpImm(amd64.Add, scratchB, c.enc.RecordWordHdrSize, true)
	c.a.Store(regCtx, vals, scratchA)
	c.a.Store(regCtx, next, scratchB)
	c.a.Store(regCtx, left, scratchC)
	recLoop := c.a.NewLabel()
	c.a.Bind(recLoop)
	c.a.Load(scratchA, regCtx, vals)
	c.a.Load(scratchC, scratchA, 0)
	c.a.OpImm(amd64.Add, scratchA, 8, true)
	c.a.Store(regCtx, vals, scratchA)
	c.a.Load(scratchB, regCtx, next)
	c.a.Store(scratchB, 0, scratchC)
	c.a.OpImm(amd64.Add, scratchB, 8, true)
	c.a.Store(regCtx, next, scratchB)
	c.a.Load(scratchC, regCtx, left)
	c.a.Lea(scratchA, scratchC, -1)
	c.a.Op(amd64.And, scratchC, scratchA, true)
	c.a.Store(regCtx, left, scratchC)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondNE, recLoop)
	// StickyImmix object barrier on dstRecRef if old & unlogged.
	c.a.Load(scratchC, regCtx, dstRec)
	c.refToPtr(scratchA, refC)
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondNE, recCopied)
	c.heapRememberObj()
	c.a.Bind(recCopied)
	// Append TagElemsRecordSlot|dstRecRef to tgt.Props[slotIdx] and set objElemRecord.
	c.a.Load(scratchC, regCtx, dstRec)
	c.movImm(scratchB, c.enc.RecordTag)
	c.a.Op(amd64.Or, scratchC, scratchB, true)
	c.a.LoadU32(scratchA, regCtx, tgt+goArgNum)
	c.refToPtr(scratchA, refA)
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjectFlags+1)
	c.a.OpImm(amd64.Or, scratchB, int32(c.enc.FlagRecord), false)
	c.a.Store8(scratchA, c.enc.ObjectFlags+1, scratchB)
	c.a.Load(scratchB, regCtx, dst)
	c.a.Store(scratchB, 0, scratchC)
	c.a.LoadU32(scratchA, regCtx, tgt+goArgNum)
	c.a.Load(scratchB, regCtx, slotIdx)
	c.heapPropBarrier(refA, scratchC, -1, scratchB)
	c.a.IncMem(regCtx, slotIdx)
	c.a.Bind(recDone)
	// Commit new length, then the target shape's recordID.
	c.a.LoadU32(scratchA, regCtx, tgt+goArgNum)
	c.refToPtr(scratchA, refA)
	c.a.Load(scratchC, regCtx, slotIdx)
	commitOOL, committed := c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpMemImm8(regCtx, isOOL, 0)
	c.a.Jcc(amd64.CondNE, commitOOL)
	c.a.Store8(scratchA, c.enc.ObjValn, scratchC)
	c.a.Jmp(committed)
	c.a.Bind(commitOOL)
	c.heapObjPropsPtr(scratchB, scratchA)
	c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchC)
	c.a.Bind(committed)
	c.a.Load(scratchC, regCtx, nextID)
	c.a.Store32(scratchA, c.enc.HeaderAux32, scratchC)
	if c.isTold(v.Args[0]) {
		c.checkTold()
	} else {
		c.heapLayoutBarrier(false)
	}
	c.keepObject(v, tgt+goArgNum)
}

// restMake makes the object pattern's rest v, of its source and the keys
// left out, v's operands, which wait in the context's GoArgs, by its
// source's layout, where the VM has made one of the same keys (the entry of
// the layout's side abi.SideRest says) and an object is left of the entry's
// pool: an object of the layout the rest has, given the source's values
// where the entry says they are, its properties in the object itself
// (jitRestPooled). Anything else goes to slow, having written nothing. The
// object is v's keep.
func (c *compiler) restMake(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	src, keys := abi.OffGoArgs, len(v.Args)-1
	at := func(i int32) int32 { return abi.OffGoArgs + int32(len(v.Args))*goArgSize + i*8 }
	// The copy's state: the entry, the object taken, its values, the
	// source's and the positions.
	entry, made, dst, vals, slots := at(0), at(1), at(2), at(3), at(4)
	c.a.Load(scratchA, regCtx, src+goArgNum)
	c.heapExtractRef(scratchB, scratchA, scratchC, c.enc.TagObject, slow)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem8(scratchB, c.enc.ObjectClass, c.enc.ClassObject)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.TestMem8(scratchB, c.enc.ObjectFlags, c.enc.FlagExt)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Store(regCtx, vals, scratchB)
	c.a.LoadU32(scratchB, scratchB, c.enc.HeaderAux32)
	c.heapShapePtr(scratchA, scratchB, scratchC, slow)
	c.a.Load(scratchA, scratchA, c.enc.ShapeSide)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	// The entry of the same keys, told by their strings, and the realm's
	// prototype.
	next, met, other := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchA, scratchA, abi.SideRest)
	c.a.Bind(next)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU32(scratchC, scratchA, abi.RestN)
	c.a.OpImm(amd64.Cmp, scratchC, int32(keys), false)
	c.a.Jcc(amd64.CondNE, other)
	c.a.LoadU32(scratchC, scratchA, abi.RestProto)
	c.a.OpImm(amd64.Cmp, scratchC, int32(uint32(site.ObjectRest)), false)
	c.a.Jcc(amd64.CondNE, other)
	for i := range int32(keys) {
		c.a.Load(scratchC, regCtx, src+(i+1)*goArgSize+goArgNum)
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
	c.refToPtr(scratchB, refC)
	c.heapObjPropsPtr(scratchB, scratchB)
	c.a.Store(regCtx, dst, scratchB)
	c.movImm(scratchA, c.enc.TagObject)
	c.a.Op(amd64.Or, scratchC, scratchA, true)
	c.a.Store(regCtx, made, scratchC)
	c.keepObject(v, made)
	c.a.Load(scratchA, regCtx, vals)
	c.heapObjPropsPtr(scratchA, scratchA)
	c.a.Load(scratchB, regCtx, entry)
	gather, block, loop, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	// Its source's first values, from the last to the first.
	c.a.LoadU32(scratchC, scratchB, abi.RestBlock)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, gather)
	c.a.Load(scratchB, regCtx, dst)
	c.a.ShiftImm(amd64.Shl, scratchC, 3, true)
	c.a.Bind(block)
	c.a.LoadSDIdx(xScratch0, scratchA, scratchC, -8)
	c.a.StoreSDIdx(scratchB, scratchC, 1, -8, xScratch0)
	c.a.OpImm(amd64.Sub, scratchC, 8, true)
	c.a.Jcc(amd64.CondNE, block)
	c.a.Jmp(done)
	// Or each value from its position in the source's, the last first, as
	// many as scratchC left.
	c.a.Bind(gather)
	c.a.Store(regCtx, vals, scratchA)
	c.a.Load(scratchC, scratchB, abi.RestSlots+8)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.Load(scratchB, scratchB, abi.RestSlots)
	c.a.Store(regCtx, slots, scratchB)
	c.a.Bind(loop)
	c.a.Load(scratchB, regCtx, slots)
	c.a.LeaIdx(scratchB, scratchB, scratchC, 4, -4)
	c.a.LoadU32(scratchB, scratchB, 0)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Load(scratchA, regCtx, vals)
	c.a.LoadSDIdx(xScratch0, scratchA, scratchB, 0)
	c.a.Load(scratchA, regCtx, dst)
	c.a.StoreSDIdx(scratchA, scratchC, 8, -8, xScratch0)
	c.a.OpImm(amd64.Sub, scratchC, 1, true)
	c.a.Jcc(amd64.CondNE, loop)
	c.a.Bind(done)
	// An object a collection has found in the pool is old: it is remembered
	// for the young values it was given.
	young := c.a.NewLabel()
	c.a.LoadU32(scratchC, regCtx, made)
	c.refToPtr(scratchA, refC)
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondNE, young)
	c.heapRememberObj()
	c.a.Bind(young)
}

// defineNext defines a literal's field v, of its object and its value
// (ssa.CallSite's DefineNext), along the first transition of the object's
// shape where that is by the field's key with the default attributes, as
// the VM's appendTransition does -- an extensible object, room in its
// table, the next shape's index where it needs one -- and goes to slow
// otherwise, having written nothing. The operands' words, which goCall
// wrote, and the transition's state are in the context's GoArgs. The
// result is the object, in the call's keep cell. It uses every scratch
// register.
func (c *compiler) defineNext(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	obj, val := abi.OffGoArgs, abi.OffGoArgs+goArgSize
	nextShape, nextID, oldLen, isOOL := abi.OffNumberTemps, abi.OffNumberTemps+8, abi.OffNumberTemps+16, abi.OffNumberTemps+24
	c.a.Load(scratchA, regCtx, obj+goArgNum)
	c.heapExtractRef(scratchA, scratchA, scratchB, c.enc.TagObject, slow)
	c.refToPtr(scratchA, refA)
	c.a.TestMem8(scratchA, c.enc.ObjectFlags, c.enc.FlagExtensible)
	c.a.Jcc(amd64.CondE, slow)
	// The shape's first transition, by the key, with the attributes.
	c.a.LoadU32(scratchB, scratchA, c.enc.HeaderAux32)
	c.heapShapePtr(scratchB, scratchB, scratchC, slow)
	c.a.Load(scratchC, scratchB, c.enc.ShapeNext)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(regCtx, nextShape, scratchC)
	c.a.LoadU32(scratchC, scratchC, c.enc.ShapeRecordID)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(regCtx, nextID, scratchC)
	c.movImm(scratchC, uint64(site.NameKey()))
	c.a.CmpMem(scratchC, scratchB, c.enc.ShapeNextKey, false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.LoadU8(scratchC, scratchB, c.enc.ShapeNextFlags)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.PropDefault), false)
	c.a.Jcc(amd64.CondNE, slow)
	// Room in inline or out-of-line property storage.
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjVals)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, slow)
	ool, haveRoom := c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjValn)
	c.a.OpImm(amd64.Cmp, scratchB, 255, false)
	c.a.Jcc(amd64.CondE, ool)
	c.a.LoadU8(scratchC, scratchA, c.enc.ObjInlineCap)
	c.a.Op(amd64.Cmp, scratchB, scratchC, false)
	c.a.Jcc(amd64.CondAE, slow)
	c.a.OpImm(amd64.Cmp, scratchB, 254, false)
	c.a.Jcc(amd64.CondAE, slow)
	c.a.Store(regCtx, oldLen, scratchB)
	c.a.StoreImm(regCtx, isOOL, 0)
	c.a.Jmp(haveRoom)
	c.a.Bind(ool)
	c.heapObjPropsPtr(scratchC, scratchA)
	c.a.LoadU32(scratchB, scratchC, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.CmpMem(scratchB, scratchC, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap, false)
	c.a.Jcc(amd64.CondAE, slow)
	c.a.Store(regCtx, oldLen, scratchB)
	c.a.StoreImm(regCtx, isOOL, 1)
	c.a.Bind(haveRoom)
	// Next shape's index if its table needs one.
	indexed := c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchB, c.enc.LinearScan, true)
	c.a.Jcc(amd64.CondB, indexed)
	c.a.Load(scratchC, regCtx, nextShape)
	c.a.Load(scratchC, scratchC, c.enc.ShapeIndex)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Bind(indexed)
	// Store the 8-byte Value at oldLen, commit new length and shape recordID.
	c.heapObjPropsPtr(scratchC, scratchA)
	c.a.Load(scratchB, regCtx, oldLen)
	c.a.LeaIdx(scratchC, scratchC, scratchB, 8, 0)
	c.a.Load(scratchB, regCtx, val+goArgNum)
	c.a.Store(scratchC, 0, scratchB)
	c.a.Load(scratchB, regCtx, oldLen)
	c.a.Lea32(scratchC, scratchB, 1)
	commitOOL, committed := c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpMemImm8(regCtx, isOOL, 0)
	c.a.Jcc(amd64.CondNE, commitOOL)
	c.a.Store8(scratchA, c.enc.ObjValn, scratchC)
	c.a.Jmp(committed)
	c.a.Bind(commitOOL)
	c.heapObjPropsPtr(scratchB, scratchA)
	c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchC)
	c.a.Bind(committed)
	c.a.Load(scratchC, regCtx, nextID)
	c.a.Store32(scratchA, c.enc.HeaderAux32, scratchC)
	if c.isTold(v.Args[0]) {
		c.checkTold()
	} else {
		c.heapLayoutBarrier(false)
	}
	c.a.LoadU32(scratchA, regCtx, obj+goArgNum)
	c.a.Load(scratchB, regCtx, oldLen)
	c.a.Load(scratchC, regCtx, val+goArgNum)
	c.heapPropBarrier(refA, scratchC, -1, scratchB)
	c.keepObject(v, obj+goArgNum)
}

// arrayOperand has scratchB hold the cage pointer of the operand whose
// 8-byte Value is at the context's at+goArgNum, an array -- TagObject with
// nonzero Ref, ClassArray, no element kept as a property -- and goes to
// slow otherwise. It uses scratchA and scratchC.
func (c *compiler) arrayOperand(at int32, slow amd64.Label) {
	c.a.Load(scratchA, regCtx, at+goArgNum)
	c.heapExtractRef(scratchB, scratchA, scratchC, c.enc.TagObject, slow)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem8(scratchB, c.enc.ObjectClass, c.enc.ClassArray)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.TestMem8(scratchB, c.enc.ObjectFlags, c.enc.FlagSparse)
	c.a.Jcc(amd64.CondNE, slow)
}

// iteratesPlainly goes to slow unless the array scratchB points to, whose
// Value is the context's operand at at, iterates as Array.prototype's
// intrinsics do, each element in turn: it is of the realm's prototype, with
// no property of its own, the validity cells of the two chains iter's words
// name are set, and the two methods' places hold the intrinsics
// (abi.IterCellArray). It uses every scratch register.
func (c *compiler) iteratesPlainly(iter uintptr, at int32, slow amd64.Label) {
	c.a.CmpMem8(scratchB, c.enc.ObjValn, 0)
	c.a.Jcc(amd64.CondNE, slow)
	c.movImm(scratchC, uint64(iter))
	c.a.LoadU32(scratchA, regCtx, at+goArgNum)
	c.loadProtoPlain(scratchA, refA)
	c.a.CmpMem(scratchA, scratchC, abi.IterProto, true)
	c.a.Jcc(amd64.CondNE, slow)
	for _, cell := range []int32{abi.IterCellArray, abi.IterCellIter} {
		c.a.Load(scratchA, scratchC, cell)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondE, slow)
		c.a.CmpMem8(scratchA, 0, 0)
		c.a.Jcc(amd64.CondE, slow)
	}
	for _, m := range [][3]int32{{abi.IterValuesObj, abi.IterValuesAt, abi.IterValuesFn}, {abi.IterNextObj, abi.IterNextAt, abi.IterNextFn}} {
		c.a.Load(scratchA, scratchC, m[0])
		c.refToPtr(scratchA, refA)
		c.heapObjPropsPtr(scratchA, scratchA)
		c.a.LoadU32(scratchB, scratchC, m[1])
		c.a.LoadIdx(scratchA, scratchA, scratchB, 8, 0)
		c.a.Load(scratchB, scratchC, m[2])
		c.a.OpMem(amd64.Or, scratchB, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		c.a.Jcc(amd64.CondNE, slow)
	}
}

// spreadArgs finds the arguments of a call that spreads an array
// (ssa.CallSite's Spread), v's last operand, before anything of the call is
// written: an array that iterates plainly (iteratesPlainly) -- or one the
// register code made for the call (ArrayIter 0) -- of as many elements as
// the context has room for, whose address and count it leaves in the
// context for the call to copy (givenArgs), which nothing can write
// before, or a copy's, where some are holes (spreadHoles). Go makes the
// call of any other, from slow. It uses every scratch register.
func (c *compiler) spreadArgs(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	c.goArg(v, spreadArray, v.Args[2])
	c.arrayOperand(spreadArray, slow)
	if site.ArrayIter != 0 {
		c.iteratesPlainly(site.ArrayIter, spreadArray, slow)
		c.a.LoadU32(scratchB, regCtx, spreadArray+goArgNum)
		c.refToPtr(scratchB, refB)
	}
	c.a.LoadU32(scratchA, scratchB, c.enc.ArrLen)
	c.a.OpImm(amd64.Cmp, scratchA, abi.MaxGoArgs, false)
	c.a.Jcc(amd64.CondA, slow)
	// Its elements lie anywhere where it has none: nothing reads them.
	c.a.LoadU32(scratchC, scratchB, c.enc.ArrElems)
	c.refToPtr(scratchC, refC)
	c.a.Store(regCtx, spreadCount, scratchA)
	c.a.Store(regCtx, spreadFrom, scratchC)
	loop, done, hole := c.a.NewLabel(), c.a.NewLabel(), slow
	if site.Protos[0].Object != 0 {
		hole = c.a.NewLabel()
		c.addColdFunc(func() {
			c.a.Bind(hole)
			c.spreadHoles(site, slow)
			c.a.Jmp(done)
		})
	}
	c.a.LeaIdx(scratchA, scratchC, scratchA, 8, 0)
	c.a.Bind(loop)
	c.a.Op(amd64.Cmp, scratchC, scratchA, true)
	c.a.Jcc(amd64.CondAE, done)
	c.a.Load(scratchB, scratchC, 0)
	c.cmpWord(scratchB, c.holeWord())
	c.a.Jcc(amd64.CondE, hole)
	c.a.OpImm(amd64.Add, scratchC, 8, true)
	c.a.Jmp(loop)
	c.a.Bind(done)
}

// spreadHoles copies the elements spreadArgs found, a hole among them, to
// the context, undefined for each hole, and leaves the copy's address in
// their place: what the array's iteration reads there, its prototype the
// realm's Array.prototype (site's Protos) and no element or index up its
// chain (noElementsDep). It goes to slow for an array of another prototype.
// It uses every scratch register.
func (c *compiler) spreadHoles(site *ssa.CallSite, slow amd64.Label) {
	c.a.LoadU32(scratchA, regCtx, spreadArray+goArgNum)
	c.loadProtoPlain(scratchA, refA)
	c.cmpWord(scratchA, uint64(site.Protos[0].Object))
	c.a.Jcc(amd64.CondNE, slow)
	c.noElementsDep()
	c.a.Load(scratchA, regCtx, spreadCount)
	c.a.Load(scratchB, regCtx, spreadFrom)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, 0)
	c.a.Store(regCtx, spreadEnd, scratchA)
	c.a.Lea(scratchC, regCtx, spreadHeld)
	c.a.Store(regCtx, spreadFrom, scratchC)
	loop, value := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Load(scratchA, scratchB, 0)
	c.cmpWord(scratchA, c.holeWord())
	c.a.Jcc(amd64.CondNE, value)
	c.movImm(scratchA, c.enc.Undefined)
	c.a.Bind(value)
	c.a.Store(scratchC, 0, scratchA)
	c.a.OpImm(amd64.Add, scratchB, 8, true)
	c.a.OpImm(amd64.Add, scratchC, 8, true)
	c.a.CmpMem(scratchB, regCtx, spreadEnd, true)
	c.a.Jcc(amd64.CondB, loop)
}

// givenArgs loads into n how many arguments a forwarding call of site hands
// its callee, into scratchA where the first of them is, and into stride how
// many bytes on the next lies: the frame's own (ownArgs), or the elements
// of the array it spreads (spreadArgs).
func (c *compiler) givenArgs(site *ssa.CallSite, n, stride amd64.Reg) {
	if !site.Spread {
		c.ownArgs(n, stride)
		return
	}
	c.a.Load(n, regCtx, spreadCount)
	c.a.Load(scratchA, regCtx, spreadFrom)
	c.movImm(stride, uint64(c.enc.ValueSize))
}

// spreadElems spreads v's source into its target, an array literal's
// array (ssa.CallSite's ArrayIter): an array of the realm's prototype, no
// property of its own, whose iteration is Array.prototype's intrinsics' --
// the chains' validity cells set, the two methods' places holding them
// (abi.IterCellArray) -- its elements, no hole among them, appended to the
// target's, in its room, as V8's code spreads a fast array under its
// ArrayIteratorProtector; it goes to slow otherwise, the target's length
// as it was. The operands' words, which goCall wrote, and the copy's state,
// are in the context's GoArgs. The result is the target, in the call's
// keep cell. It uses every scratch register.
func (c *compiler) spreadElems(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	tgt, src := abi.OffGoArgs, abi.OffGoArgs+goArgSize
	left, oldLenOff, newLenOff, storeRefOff := abi.OffNumberTemps, abi.OffNumberTemps+8, abi.OffNumberTemps+16, abi.OffNumberTemps+24
	c.arrayOperand(src, slow)
	c.iteratesPlainly(site.ArrayIter, src, slow)
	// The target, its length and the source's, its capacity or less.
	c.arrayOperand(tgt, slow)
	c.a.TestMem8(scratchB, c.enc.ObjectFlags, c.enc.FlagShared)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.LoadU32(scratchC, regCtx, src+goArgNum)
	c.refToPtr(scratchC, refC)
	c.a.LoadU32(scratchA, scratchC, c.enc.ArrLen)
	c.a.Store(regCtx, left, scratchA)
	empty := c.a.NewLabel()
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondE, empty)
	c.a.LoadU32(scratchC, scratchC, c.enc.ArrElems)
	c.refToPtr(scratchC, refC)
	c.a.MovQToX(xScratch0, scratchC) // cur = srcElemsPtr
	c.a.LoadU32(scratchC, scratchB, c.enc.ArrLen)
	c.a.Store(regCtx, oldLenOff, scratchC)
	c.a.Op(amd64.Add, scratchA, scratchC, true)
	c.a.Store(regCtx, newLenOff, scratchA)
	c.a.LoadU32(scratchB, scratchB, c.enc.ArrElems)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Lea(scratchC, scratchB, -c.enc.ValueArrayHdrSize/8)
	c.a.Store(regCtx, storeRefOff, scratchC)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem(scratchA, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap, false)
	c.a.Jcc(amd64.CondA, slow)
	c.a.Load(scratchC, regCtx, oldLenOff)
	c.a.LeaIdx(scratchB, scratchB, scratchC, 8, 0) // dst = tgtElemsPtr + oldLen*8
	c.a.MovQFromX(scratchA, xScratch0)             // cur = srcElemsPtr
	// Tight copy loop for each 8-byte element (bailing to slow on any hole),
	// followed by a single StickyImmix range barrier for [oldLen, newLen).
	loop := c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Load(scratchC, scratchA, 0)
	c.cmpWord(scratchC, c.holeWord())
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(scratchB, 0, scratchC)
	c.a.OpImm(amd64.Add, scratchA, 8, true)
	c.a.OpImm(amd64.Add, scratchB, 8, true)
	c.a.DecMem(regCtx, left)
	c.a.Jcc(amd64.CondNE, loop)
	// Commit new length to both ArrayHeader.Length and ValueArrayHeader.InitLen.
	c.a.LoadU32(scratchA, regCtx, tgt+goArgNum)
	c.refToPtr(scratchA, refA)
	c.a.Load(scratchC, regCtx, newLenOff)
	c.a.Store32(scratchA, c.enc.ArrLen, scratchC)
	c.a.Store32(scratchA, c.enc.ArrArrayLen, scratchC)
	c.a.Load(scratchA, regCtx, storeRefOff)
	c.refToPtr(scratchB, refA)
	c.a.Store32(scratchB, c.enc.VAInitLen, scratchC)
	c.heapElemRangeBarrier(refA, oldLenOff, newLenOff)
	c.a.Bind(empty)
	c.keepObject(v, tgt+goArgNum)
}

// appendElem appends v's 8-byte Value to its array, an array literal's
// array (ssa.CallSite's Append), where it has room, the length one more;
// it goes to slow otherwise, having written nothing. The operands' words
// are in the context's GoArgs, which goCall wrote; a hole, which register
// code gives array_push only as the constant loaded just before it, is
// written as holeWord. The result is the array, in the call's keep cell. It
// uses every scratch register.
func (c *compiler) appendElem(v *ssa.Value, slow amd64.Label) {
	tgt, val := abi.OffGoArgs, abi.OffGoArgs+goArgSize
	c.arrayOperand(tgt, slow)
	c.a.TestMem8(scratchB, c.enc.ObjectFlags, c.enc.FlagShared)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.LoadU32(scratchC, scratchB, c.enc.ArrElems)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, slow)
	c.a.LoadU32(scratchA, scratchB, c.enc.ArrLen)
	c.refToPtr(scratchC, refC)
	c.a.CmpMem(scratchA, scratchC, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap, false)
	c.a.Jcc(amd64.CondAE, slow)
	c.a.MovQToX(xScratch0, scratchA) // save oldLen
	c.a.Lea32(scratchA, scratchA, 1)
	c.a.Store32(scratchB, c.enc.ArrLen, scratchA)
	c.a.Store32(scratchB, c.enc.ArrArrayLen, scratchA)
	c.a.Store32(scratchC, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchA)
	c.a.MovQFromX(scratchB, xScratch0)
	if holeConst(v.Args[1]) {
		c.movImm(scratchA, c.holeWord())
	} else {
		c.a.Load(scratchA, regCtx, val+goArgNum)
	}
	c.a.StoreIdx(scratchC, scratchB, 8, 0, scratchA)
	c.a.LoadU32(scratchC, regCtx, tgt+goArgNum)
	c.refToPtr(scratchC, refC)
	c.a.LoadU32(scratchC, scratchC, c.enc.ArrElems)
	c.a.OpImm(amd64.Sub, scratchC, c.enc.ValueArrayHdrSize/8, true)
	c.heapElemBarrier(refC, scratchB, scratchA)
	c.keepObject(v, tgt+goArgNum)
}

// superParent has scratchC be the parent the super() of sites, all of
// one call (ssa.CallSite's Super), constructs with: the prototype of the
// function running (abi.Context's Function), read at every super(), as the
// VM's parentConstructorOf reads it. It jumps to miss, the call Go's, where
// the this, x, is bound -- a second super(), which runs the parent and then
// throws -- where the frame has no object (ssa.CallSite's Unmade) and one of
// sites is a base constructor, which is given it, or, for a site that looks
// into the parent (ByCode), where there is none. It uses scratchA.
func (c *compiler) superParent(sites []*ssa.CallSite, x *ssa.Value, miss amd64.Label) {
	if remat(x) {
		c.materialize(x, scratchA)
		c.cmpWord(scratchA, c.enc.Uninitialized)
	} else {
		c.cmpWord(c.gpr(x, scratchA), c.enc.Uninitialized)
	}
	c.a.Jcc(amd64.CondNE, miss)
	if anyBase(sites) {
		// Its upper half, where an object's value has its Ref in the lower.
		c.a.CmpMem32Imm(c.ownBase(abi.LevelInstanceNum), c.ownDisp(abi.LevelInstanceNum, abi.OffInstance)+4, int32(c.enc.TagObject>>32))
		c.a.Jcc(amd64.CondNE, miss)
	}
	c.a.Load(scratchA, c.ownBase(abi.LevelFunction), c.ownDisp(abi.LevelFunction, abi.OffFunction))
	c.loadProtoPlain(scratchC, refA)
	if anyByCode(sites) {
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		c.a.Jcc(amd64.CondE, miss)
	}
}

// superFunction has dst be the function whose code t, a super()'s parent
// or a derived class constructed, runs: the one its checks found, of one
// checked by its code, else the one it names (derivedFunction).
func (c *compiler) superFunction(t *ssa.CallSite, dst amd64.Reg) {
	if t.ByCode != 0 {
		c.siteCallee(t, dst)
		return
	}
	c.movImm(dst, uint64(derivedFunction(t)))
}

// siteCallee has dst be the function t calls: the one its checks found
// (abi.LevelCallCallee), of one checked by its code, else the one it names.
func (c *compiler) siteCallee(t *ssa.CallSite, dst amd64.Reg) {
	if t.ByCode != 0 {
		c.a.Load(dst, c.kvr(), c.hvo(abi.LevelCallCallee))
		return
	}
	c.movImm(dst, uint64(t.Callee))
}

// closureTake makes call v, a closure Go makes from its pool natively
// (ssa.CallSite's Captures), as V8's code allocates one: where the pool
// has one, its next object, kept in the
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
	top := c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, empty)
	c.poolTakeLoaded(v, site)
	// scratchC holds the Function Object Ref taken from the pool. If the pooled
	// function survived a minor GC and became old, writing young upvalue cell
	// Refs or lexThis into it requires the StickyImmix object barrier.
	if len(site.Captures) > 0 || site.LexThis {
		logged := c.a.NewLabel()
		c.refToPtr(scratchA, refC)
		c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
		c.a.Jcc(amd64.CondNE, logged)
		c.a.MovQToX(xScratch0, scratchC)
		c.heapRememberObj()
		c.a.MovQFromX(scratchC, xScratch0)
		c.a.Bind(logged)
	}
	c.refToPtr(scratchB, refC)
	at := int32(-1) // the list scratchC holds the address of, its word's place
	for k, x := range site.Captures {
		base := c.hvo(abi.LevelUpvalues)
		if x&1 != 0 {
			base = c.hvo(abi.LevelCells)
		}
		if k == 0 || base != at {
			c.a.Load(scratchC, c.kvr(), base)
			at = base
		}
		c.a.LoadU32(scratchA, scratchC, (x>>1)*4)
		c.a.Store32(scratchB, c.enc.FuncCaptures+int32(k)*4, scratchA)
	}
	if site.LexThis {
		base, at := c.lexThisAt(site)
		c.a.Load(scratchA, base, at)
		c.a.Store(scratchB, site.LexThisAt, scratchA)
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
// allocates a function's context: where the context is a native call's
// (abi.Context's Live) -- the frame Go entered the code with has its cells
// open on its slots, which Go makes -- and the pool has a block, its next,
// linked when Go made it, is the context's Cells, each cell holding its
// argument or undefined (CallSite's Captures), as the VM's jitMakeCells
// makes them, whether Go's collector marks or not. Anything else goes to
// slow, where Go makes them. Each entry of such code had been a call of
// Go: two million a run in AWFY's Havlak, 260,000 in DeltaBlue. It uses
// every scratch register.
func (c *compiler) cellsTake(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	top := c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.calledNatively()
	c.a.Jcc(amd64.CondNE, slow)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, empty)
	// The pool's last block (*upvalue backing slice), published in LevelCells
	// before clearing the pool slot so Go's GC keeps it alive across barriers.
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects)
	c.a.Store(c.kvr(), c.hvo(abi.LevelCells), scratchC)
	c.storeImm(c.kvr(), c.hvo(abi.LevelCellsKept), 0, scratchA)
	c.a.Lea(scratchA, regCtx, abi.OffLevelCellsKeep)
	c.storeByFlag()
	// Recompute pool.Objects[pool.Count] after storeByFlag: Go's write
	// barrier may clobber scratch XMM registers.
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.OpImm(amd64.Add, scratchA, abi.OffPoolObjects, true)
	c.movImm(scratchC, 0)
	c.storeByFlag()
	vs := c.enc.ValueSize
	undefined := func(k int) bool {
		x := site.Captures[k]
		return x&1 == 0 || c.capturedPastParams(x>>1)
	}
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCells))
	c.cellsUndefined(len(site.Captures), undefined)
	for k, x := range site.Captures {
		if undefined(k) {
			continue
		}
		c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelCells))
		c.a.LoadU32(scratchC, scratchB, int32(k)*4)
		c.checkRef(scratchC)
		c.a.Load(scratchA, regCtx, abi.OffCageBase)
		c.a.Load(scratchB, regLocals, (x>>1)*vs)
		c.a.StoreIdx(scratchA, scratchC, 8, c.enc.CellValue, scratchB)
		c.heapObjBarrier(refC, scratchB)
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
	top := c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, empty)
	// The pool's last block (*upvalue slice), kept rooted in GoArgs[1].Ref
	// while its cells are populated.
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.Load(scratchC, scratchB, abi.OffPoolObjects)
	block := abi.OffGoArgs + goArgSize + goArgRef
	c.a.Lea(scratchA, regCtx, block)
	c.storeByFlag()
	// Recompute pool.Objects[pool.Count] after storeByFlag.
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.ShiftImm(amd64.Shl, scratchB, 3, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.OpImm(amd64.Add, scratchA, abi.OffPoolObjects, true)
	c.movImm(scratchC, 0)
	c.storeByFlag()
	for k := range site.Captures {
		if !site.ClosesCell(k) {
			continue
		}
		// Load oldCellRef = cells[k] and read its current value via Aux32.
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.a.LoadU32(scratchC, scratchA, int32(k)*4)
		c.refToPtr(scratchA, refC)
		c.a.LoadU32(scratchB, scratchA, c.enc.HeaderAux32)
		c.refToPtr(scratchB, refB)
		c.a.Load(scratchB, scratchB, 0)
		// Close old cell: Value = val, Aux32 = oldCellRef + CellValue/8, Aux16 = 0.
		c.a.Store(scratchA, c.enc.CellValue, scratchB)
		c.a.MovQToX(xScratch0, scratchB)
		c.a.Lea32(scratchB, scratchC, c.enc.CellValue/8)
		c.a.Store32(scratchA, c.enc.HeaderAux32, scratchB)
		c.a.Op(amd64.Xor, scratchB, scratchB, false)
		c.a.Store16(scratchA, c.enc.HeaderAux16, scratchB)
		c.a.MovQFromX(scratchB, xScratch0)
		c.heapObjBarrier(refC, scratchB)
		// Reload val from oldCell.Value (still at cells[k]) after barrier,
		// then populate newCellRef = newCells[k] and replace cells[k].
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.a.LoadU32(scratchB, scratchA, int32(k)*4)
		c.refToPtr(scratchB, refB)
		c.a.Load(scratchB, scratchB, c.enc.CellValue)
		c.a.Load(scratchA, regCtx, block)
		c.a.LoadU32(scratchC, scratchA, int32(k)*4)
		c.refToPtr(scratchA, refC)
		c.a.Store(scratchA, c.enc.CellValue, scratchB)
		c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelCells))
		c.a.Store32(scratchA, int32(k)*4, scratchC)
		c.heapObjBarrier(refC, scratchB)
	}
	c.a.Lea(scratchA, regCtx, block)
	c.movImm(scratchC, 0)
	c.storeByFlag()
}

// stepResult makes call v, a loop's step's answer (ssa.CallSite's
// StepResult), of its cursor and the result of its iterator's next, where
// the result is an object of one of the site's layouts (Results) whose
// done is false or true: false, its value to the call's keep cell, a plain
// store, as a call's result is; true, the uninitialized value there --
// undefined for a destructuring's step (Fill) -- and the cursor's state
// marked done, as Go's step marks it. It goes on at join; anything else
// goes to slow, where Go makes it. It uses every scratch register.
func (c *compiler) stepResult(v *ssa.Value, slow, join amd64.Label) {
	cur, res := v.Args[0], v.Args[1]
	vs := int32(c.enc.ValueSize)
	keep := c.keepDisp(v.Index)
	w := c.gpr(res, scratchA)
	c.heapExtractRef(scratchB, w, scratchC, c.enc.TagObject, slow)
	c.refToPtr(scratchB, refB)
	// Each layout's done and value by its positions; what follows them is
	// the same.
	done, store := c.a.NewLabel(), c.a.NewLabel()
	layouts := v.Calls()[0].Results
	for i, l := range layouts {
		last, other := i == len(layouts)-1, slow
		if !last {
			other = c.a.NewLabel()
		}
		c.heapShapeCmp(scratchB, l.Shape, scratchC, other)
		c.heapObjPropsPtr(scratchB, scratchB)
		c.a.Load(scratchC, scratchB, int32(l.DoneAt)*vs)
		value := c.a.NewLabel()
		if l.ValueAt >= 0 {
			c.cmpWord(scratchC, c.enc.False)
			c.a.Jcc(amd64.CondE, value)
		}
		c.cmpWord(scratchC, c.enc.True)
		c.a.Jcc(amd64.CondNE, slow)
		c.a.Jmp(done)
		if l.ValueAt >= 0 {
			c.a.Bind(value)
			c.a.Load(scratchA, scratchB, int32(l.ValueAt)*vs)
			if !last {
				c.a.Jmp(store)
			}
		}
		if !last {
			c.a.Bind(other)
		}
	}
	c.a.Bind(store)
	c.a.Store(c.kvr(), keep, scratchA)
	c.a.Jmp(join)
	// Done: no value, the cursor's state done.
	c.a.Bind(done)
	c.heapCursorData(scratchB, c.gpr(cur, scratchA))
	c.movImm(scratchC, 1)
	c.a.Store8(scratchB, c.enc.IterState+c.enc.IterDone, scratchC)
	none := c.enc.Uninitialized
	if v.Calls()[0].Fill {
		none = c.enc.Undefined
	}
	c.storeImm(c.kvr(), keep, none, scratchA)
	c.a.Jmp(join)
}

// iterStep makes call v, a loop's step (ssa.CallSite's Step), where the
// cursor's state, read in place (abi.Encoding's IterState), walks an array
// whose next element is within its dense elements and no hole: the
// element's word is copied into the call's keep cell, a plain store, and
// the index advanced, as iterNext does -- as V8's code iterates an array
// without a call. Any other step goes to slow, where Go
// makes it. It uses every scratch register and every scratch XMM
// register, and no other.
func (c *compiler) iterStep(v *ssa.Value, slow amd64.Label) {
	x := v.Args[0]
	if len(v.Args) == 2 {
		// Found before the loop (ssa's CursorState).
		if p := c.gpr(v.Args[1], scratchB); p != scratchB {
			c.a.MovRR(scratchB, p)
		}
	} else if forInCursor(x, c.enc) {
		// A for...in's own, whose step is made in the code's way.
		done := c.a.NewLabel()
		c.forInState(c.gpr(x, scratchA), guardLabel(c, slow))
		c.a.CmpMem8(scratchB, c.enc.IterDone, 0)
		c.a.Jcc(amd64.CondNE, slow)
		c.a.Load(scratchA, scratchB, c.enc.IterIdx)
		c.forInStep(v, slow, slow, done, true)
		c.a.Bind(done)
		return
	} else if v.Calls()[0].Cursor {
		// A cursor, which a guard found (cursorOf): its Go *iterObject in
		// scratchB still where the guard's code ended right before, in
		// the block; read again otherwise.
		if g := c.cursorGuard; g == nil || g.Args[0] != x || g.Block != v.Block || c.cursorEnd != c.a.Len() {
			c.heapCursorData(scratchB, c.gpr(x, scratchA))
		}
		c.a.Lea(scratchB, scratchB, c.enc.IterState)
	} else {
		c.exoticState(c.gpr(x, scratchA), c.enc.ClassCursor, c.enc.IterState, guardLabel(c, slow))
	}
	c.a.CmpMem8(scratchB, c.enc.IterDone, 0)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchA, scratchB, c.enc.IterIdx)
	c.a.LoadU32(scratchC, scratchB, c.enc.IterArr)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	// No array: a for...in's, which forInStep steps, a generator, which
	// genStep resumes natively, or a Map's or a Set's iterator, which
	// mapStep steps, out of the array's way, with the code's cold paths.
	nexts, gens, forIn := stepNexts(v, c.enc), stepGens(v, c.enc), c.enc.ForInState != 0
	others := slow
	if nexts != ([2]uintptr{}) || gens || forIn {
		others = c.a.NewLabel()
		done := c.a.NewLabel()
		defer c.a.Bind(done)
		c.addColdFunc(func() {
			c.a.Bind(others)
			c.a.MovQToX(xScratch2, scratchB)
			if forIn {
				notForIn := slow
				if nexts != ([2]uintptr{}) || gens {
					notForIn = c.a.NewLabel()
				}
				c.forInStep(v, notForIn, slow, done, false)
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
	// The index, no more than a length of 32 bits, in scratchA and the
	// cursor's state in scratchB throughout.
	c.refToPtr(scratchC, refC)
	c.a.CmpMem(scratchA, scratchC, c.enc.ArrLen, false)
	c.a.Jcc(amd64.CondAE, slow)
	c.a.LoadU32(scratchC, scratchC, c.enc.ArrElems)
	c.a.Op(amd64.Add, scratchC, scratchA, true)
	c.a.ShiftImm(amd64.Shl, scratchC, 3, true)
	c.a.AddMem(scratchC, regCtx, abi.OffCageBase)
	c.a.Load(scratchC, scratchC, 0)
	c.cmpWord(scratchC, c.holeWord())
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(c.kvr(), c.keepDisp(v.Index), scratchC)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.Store(scratchB, c.enc.IterIdx, scratchA)
}

// exoticState has scratchB be the address off bytes into the Go payload of the
// object of class cls the word w is, a class whose objects all have one, or
// goes to fail where w, not scratchB's, is none. It uses scratchC.
func (c *compiler) exoticState(w amd64.Reg, cls uint8, off int32, fail guardTo) {
	c.heapCmpTag(w, scratchC, c.enc.TagObject)
	fail.jump(amd64.CondNE)
	c.objectAddr(scratchB, w)
	c.a.CmpMem8(scratchB, c.enc.ObjectClass, cls)
	fail.jump(amd64.CondNE)
	c.heapExoticDataAt(scratchB, scratchB)
	if off != 0 {
		c.a.Lea(scratchB, scratchB, off)
	}
}

// forInState has scratchB be the state of cursor w, one a for...in's start
// in the same code made (forInCursor): the runtime's last cursor's where w is
// that one, and out of line w's own (exoticState). It uses scratchC.
func (c *compiler) forInState(w amd64.Reg, fail guardTo) {
	own, found := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchB, regCtx, abi.OffHost)
	c.a.Load(scratchB, scratchB, c.enc.HostForInLast)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, own)
	c.a.CmpMem(w, scratchB, 0, false) // its Object, forInObject's first field
	c.a.Jcc(amd64.CondNE, own)
	c.a.Lea(scratchB, scratchB, c.enc.IterState)
	c.a.Bind(found)
	c.addColdFunc(func() {
		c.a.Bind(own)
		c.exoticState(w, c.enc.ClassCursor, c.enc.IterState, fail)
		c.a.Jmp(found)
	})
}

// forInStep is iterStep's step of a for...in's cursor, its state in
// scratchB and xScratch2 and its index in scratchA, or on to notForIn for any other cursor, as
// iterNext steps it. Past its last key the cursor is done, and the answer
// the uninitialized value, which no step yields. One walking the keys of
// its object's layout (the VM's shapeKeys), its object of that layout
// still -- so that no key has been deleted since -- has the next key
// copied into the call's keep cell, and the walk advanced, as
// V8's ForInNext loads a key from the enum cache where the receiver's map
// is still the cache's. One walking an array's indices hands out the next
// while it is one of the array's elements still (forInIndex), and one
// walking an ordinary object's record's indices before its names the next
// while the record has it among its dense values, or, of a record of one
// word, while it has the indices the keys were made of. Anything
// else goes to slow, where Go steps it. It goes on at done. The key goes
// to the context, the walk's index and the done byte to the cursor, an
// int and a byte, and an index's string to the VM's table of key strings,
// by its reference, with no barrier. It uses every scratch register, and
// xScratch0 and xScratch1. With inline the cursor is a for...in's
// (forInState), a layout's key's step is what the code runs into, done to be
// bound right after it, and the rest is laid out of line; any other jumps to
// done.
func (c *compiler) forInStep(v *ssa.Value, notForIn, slow, done amd64.Label, inline bool) {
	fail := guardLabel(c, slow)
	in := c.enc.ForInState
	if !inline {
		c.a.TestMem8(scratchB, c.enc.IterForIn, 0xff)
		c.a.Jcc(amd64.CondE, notForIn)
	}
	// An array's indices, walked first.
	c.a.CmpMem(scratchA, scratchB, in+c.enc.ForInIndexKeys, true)
	indices := slow
	byIndex := forInIndices(c.f)
	if byIndex {
		indices = c.a.NewLabel()
	}
	c.a.Jcc(amd64.CondL, indices)
	// Before layoutEnd, where no key is a record's index, the object of the
	// keys' layout still: nothing deleted from it. Past it, the end or a
	// record's keys, out of line (other).
	keep := c.keepDisp(v.Index)
	end, other, key := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpMem(scratchA, scratchB, in+c.enc.ForInLayoutEnd, true)
	c.a.Jcc(amd64.CondGE, other)
	// inShape goes to slow unless the object keeps the layout its names
	// came from. It uses scratchC.
	inShape := func() {
		c.a.LoadU32(scratchC, scratchB, in+c.enc.ForInObj)
		c.refToPtr(scratchC, refC)
		c.a.LoadU32(scratchC, scratchC, c.enc.HeaderAux32)
		c.a.CmpMem(scratchC, scratchB, in+c.enc.ForInShapeID, false)
		fail.jump(amd64.CondNE)
	}
	inShape()
	c.a.Bind(key)
	c.a.Load(scratchC, scratchB, in+c.enc.ForInKeys)
	c.a.LoadIdx(scratchC, scratchC, scratchA, 8, 0)
	c.a.Store(c.kvr(), keep, scratchC)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.Store(scratchB, c.enc.IterIdx, scratchA)
	rest := func() {
		c.forInStepRest(v, end, other, key, slow, done, inShape)
		if byIndex {
			c.a.Bind(indices)
			c.forInIndex(v, slow, done)
		}
	}
	if inline {
		c.addColdFunc(rest)
		return
	}
	c.a.Jmp(done)
	rest()
}

// forInStepRest is what forInStep has out of the way of a layout's key: the
// walk's end, at end, and past the names walked alone, at other, a record's
// keys, handed out at key.
func (c *compiler) forInStepRest(v *ssa.Value, end, other, key, slow, done amd64.Label, inShape func()) {
	fail := guardLabel(c, slow)
	in, keep := c.enc.ForInState, c.keepDisp(v.Index)
	// Done: the cursor marked so, the answer the uninitialized value.
	c.a.Bind(end)
	c.a.MovImm(scratchA, 1)
	c.a.Store8(scratchB, c.enc.IterDone, scratchA)
	c.storeImm(c.kvr(), keep, c.enc.Uninitialized, scratchA)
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
	inShape()
	c.a.Jmp(key)
	// A record's index: of a record of one word, its key while the record
	// has the indices the keys were made of (ForInRecWord); of an ordElems
	// record on to ord.
	c.a.Bind(rec)
	c.a.LoadU32(scratchC, scratchB, in+c.enc.ForInRecRef)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, ord)
	c.refToPtr(scratchC, refC)
	c.a.Load(scratchC, scratchC, c.enc.RecordWordMask)
	c.a.CmpMem(scratchC, scratchB, in+c.enc.ForInRecWord, true)
	c.a.Jcc(amd64.CondE, key)
	// An ordElems record: its index's key, made already, while the record
	// has it among its dense values, whatever the object's shape; a record
	// of one word past its word goes to slow.
	c.a.Bind(ord)
	c.a.CmpMemImm8(scratchB, in+c.enc.ForInRec, 0)
	fail.jump(amd64.CondE)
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
	c.a.Load(scratchA, scratchA, c.enc.RecordDense)
	c.a.LoadIdx(scratchC, scratchA, scratchC, 8, 0)
	c.cmpWord(scratchC, c.holeWord())
	fail.jump(amd64.CondE)
	c.a.Load(scratchA, scratchB, c.enc.IterIdx)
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
// walked yet. The pointers of Go's it writes -- the walk's keys and
// atoms -- go through Go's write barrier while Go's collector marks
// (refStore), the rest, the object's reference and the keep cell's word
// among them, as they are: the same work, marking or not. It goes on at
// join. It uses every
// scratch register, and xScratch0 and xScratch1.
func (c *compiler) forInStart(v *ssa.Value, slow, join amd64.Label) {
	x := v.Args[0]
	in := c.enc.IterState + c.enc.ForInState
	keep := c.keepDisp(v.Index)
	again, taken := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(again)
	w := c.gpr(x, scratchA)
	c.heapCmpTag(w, scratchC, c.enc.TagObject)
	c.a.Jcc(amd64.CondNE, slow)
	c.objectAddr(scratchB, w)
	c.a.CmpMem8(scratchB, c.enc.ObjectClass, c.enc.ClassObject)
	c.a.Jcc(amd64.CondNE, slow)
	c.forInPlain(scratchB, slow)
	// The keys of its layout, a shared one's.
	c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
	c.heapShapePtr(scratchC, scratchC, scratchA, slow)
	c.a.CmpMem8(scratchC, c.enc.ShapeUnique, 0)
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
	c.a.CmpMem8(scratchA, c.enc.IterState+c.enc.IterDone, 0)
	c.forInSpare(slow, again, taken)
	c.a.Bind(taken)
	// Used again: not done, at its first key, walking the object. The last
	// loop over an object of this layout has left the rest as it is to be,
	// and nothing of it is written again: a loop that is left early, or of
	// few keys, is little else. Keys that are the cursor's by their address
	// are the layout's (the VM's shapeKeys), an allocation of its own that
	// never changes, and whoever gave the cursor them gave it their count,
	// no index's and no record's with them. Other keys, or none, whose
	// address says nothing, are written out of line.
	c.a.MovImm(scratchC, 0)
	c.a.Store8(scratchA, c.enc.IterState+c.enc.IterDone, scratchC)
	c.a.StoreImm(scratchA, c.enc.IterState+c.enc.IterIdx, 0)
	// The cursor's Object, forInObject's first field, boxed as TagObject.
	c.a.LoadU32(scratchC, scratchA, 0)
	c.a.OpMem(amd64.Or, scratchC, regCtx, abi.OffConsts, true)
	c.a.Store(c.kvr(), keep, scratchC)
	c.forInObject(x, in)
	c.a.MovQFromX(scratchB, xScratch0)
	other := c.a.NewLabel()
	c.a.Load(scratchC, scratchB, c.enc.EnumKeys)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, other)
	c.a.CmpMem(scratchC, scratchA, in+c.enc.ForInKeys, true)
	c.a.Jcc(amd64.CondNE, other)
	c.a.Jmp(join)
	c.addColdFunc(func() {
		// The keys' length and capacity, its length again where the names
		// walked alone end (layoutEnd), no index's and no record's; then the
		// Go pointer words.
		c.a.Bind(other)
		c.a.StoreImm(scratchA, in+c.enc.ForInIndexKeys, 0)
		c.a.StoreImm(scratchA, in+c.enc.ForInRecKeys, 0)
		for _, word := range []int32{8, 16} {
			c.a.Load(scratchC, scratchB, c.enc.EnumKeys+word)
			c.a.Store(scratchA, in+c.enc.ForInKeys+word, scratchC)
			if word == 8 {
				c.a.Store(scratchA, in+c.enc.ForInLayoutEnd, scratchC)
			}
		}
		marked := c.a.NewLabel()
		c.movImm(scratchC, c.enc.WriteBarrier)
		c.markingLoaded(scratchC)
		c.a.Jcc(amd64.CondNE, marked)
		c.a.Load(scratchC, scratchB, c.enc.EnumKeys)
		c.a.Store(scratchA, in+c.enc.ForInKeys, scratchC)
		c.a.Load(scratchC, scratchB, c.enc.EnumAtoms)
		c.a.Store(scratchA, in+c.enc.ForInAtoms, scratchC)
		c.a.Jmp(join)
		// While the collector marks: each Go pointer word through storeRef,
		// which keeps no scratch register, what it stores found again.
		c.a.Bind(marked)
		cursor := func(field int32) {
			c.a.Load(scratchA, regCtx, abi.OffHost)
			c.a.Load(scratchA, scratchA, c.enc.HostForInLast)
			c.a.Lea(scratchA, scratchA, in+field)
		}
		for _, f := range [][2]int32{{c.enc.EnumKeys, c.enc.ForInKeys}, {c.enc.EnumAtoms, c.enc.ForInAtoms}} {
			c.valueToPtr(scratchB, c.gpr(x, scratchB))
			c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
			c.heapShapePtr(scratchC, scratchC, scratchB, slow)
			c.a.Load(scratchC, scratchC, c.enc.ShapeSide)
			c.a.Load(scratchC, scratchC, c.enc.SideForIn)
			c.a.Load(scratchC, scratchC, f[0])
			cursor(f[1])
			c.refStore()
		}
		c.a.Jmp(join)
	})
	c.addColdFunc(func() { c.forInStartRecord(v, record, slow, join) })
}

// forInSpare has a start take the spare of the runtime's last cursor, in
// scratchA, where that one's loop still runs, as the flags say (ZF): done, it
// is the last from then on, as the VM's newForInObject takes it, and in
// scratchA at taken. While Go's collector marks the pointer goes through its
// write barrier and the start is made over from again, where the last is done.
// It uses scratchB and scratchC.
func (c *compiler) forInSpare(slow, again, taken amd64.Label) {
	busy := c.a.NewLabel()
	c.a.Jcc(amd64.CondE, busy)
	c.addColdFunc(func() {
		c.a.Bind(busy)
		c.a.Load(scratchC, scratchA, int32(c.enc.ForInSpare))
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		c.a.Jcc(amd64.CondE, slow)
		c.a.CmpMem8(scratchC, c.enc.IterState+c.enc.IterDone, 0)
		c.a.Jcc(amd64.CondE, slow)
		marked := c.a.NewLabel()
		c.movImm(scratchB, c.enc.WriteBarrier)
		c.markingLoaded(scratchB)
		c.a.Jcc(amd64.CondNE, marked)
		c.a.Load(scratchB, regCtx, abi.OffHost)
		c.a.Store(scratchB, c.enc.HostForInLast, scratchC)
		c.a.MovRR(scratchA, scratchC)
		c.a.Jmp(taken)
		c.a.Bind(marked)
		c.a.Load(scratchA, regCtx, abi.OffHost)
		c.a.Lea(scratchA, scratchA, c.enc.HostForInLast)
		c.refStore()
		c.a.Jmp(again)
	})
}

// forInStartRecord is forInStart's start over an ordinary object of a
// shared layout with a record of its index keys of one word (the VM's
// recordForIn), at record with the object cage pointer in scratchB and its
// shape in scratchC: where the runtime's last record keys (the VM's dictKeys,
// at abi.Encoding's HostDictKeys) are of that layout and of the word the
// object's record still is, at their place in its table (DictAt, -1
// where the layout's places may move), with an index at least, the
// cursor walks them as the VM's startForIn has it walk them: the record's
// indices (DictN of them), then the layout's names, the record
// and its word for each step to ask (ForInRecRef, ForInRecWord), no ordElems,
// and layoutEnd -1. Its prototypes, the cursor it takes and the pointer
// words it writes are forInStart's, the same work marking or not. Any
// other goes to slow.
func (c *compiler) forInStartRecord(v *ssa.Value, record, slow, join amd64.Label) {
	in := c.enc.IterState + c.enc.ForInState
	keep := c.keepDisp(v.Index)
	dk := c.enc.HostDictKeys
	c.a.Bind(record)
	c.a.TestMem8(scratchB, c.enc.ObjectFlags+1, c.enc.FlagRecord)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchA, regCtx, abi.OffHost)
	c.a.CmpMem(scratchC, scratchA, dk+c.enc.DictShape, true)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.CmpMem8(scratchA, dk+c.enc.DictWord, 0)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Load(scratchC, scratchA, dk+c.enc.DictAt)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondS, slow)
	c.a.MovQToX(xScratch1, scratchB)
	c.heapObjPropsPtr(scratchB, scratchB)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.Load(scratchC, scratchC, 0)
	c.recordWord(scratchC, scratchB, slow)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.CmpMem(scratchC, scratchA, dk+c.enc.DictBits, true)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.Load(scratchA, scratchA, dk+c.enc.DictKeys)
	c.a.MovQToX(xScratch0, scratchA)
	c.a.MovQFromX(scratchB, xScratch1)
	c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
	c.heapShapePtr(scratchC, scratchC, scratchA, slow)
	c.forInProtos(slow)
	// The runtime's last cursor, done, used again: not done, at its first
	// key, of no array index; the record's count and word, and itself; the
	// keys' length and capacity, layoutEnd -1; then the object Ref and Go
	// pointer words, the record's (ordElems) nil.
	c.a.Load(scratchA, regCtx, abi.OffHost)
	c.a.Load(scratchA, scratchA, c.enc.HostForInLast)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.CmpMem8(scratchA, c.enc.IterState+c.enc.IterDone, 0)
	c.a.Jcc(amd64.CondE, slow)
	c.a.MovImm(scratchC, 0)
	c.a.Store8(scratchA, c.enc.IterState+c.enc.IterDone, scratchC)
	c.a.StoreImm(scratchA, c.enc.IterState+c.enc.IterIdx, 0)
	c.a.StoreImm(scratchA, in+c.enc.ForInIndexKeys, 0)
	c.a.StoreImm(scratchA, in+c.enc.ForInLayoutEnd, -1)
	c.a.Load(scratchB, regCtx, abi.OffHost)
	for _, f := range [][2]int32{{c.enc.DictN, c.enc.ForInRecKeys}, {c.enc.DictBits, c.enc.ForInRecWord}} {
		c.a.Load(scratchC, scratchB, dk+f[0])
		c.a.Store(scratchA, in+f[1], scratchC)
	}
	c.a.Load(scratchC, scratchB, dk+c.enc.DictAt)
	c.a.MovQFromX(scratchB, xScratch1)
	c.heapObjPropsPtr(scratchB, scratchB)
	c.a.Op(amd64.Add, scratchC, scratchB, true)
	c.a.LoadU32(scratchC, scratchC, 0)
	c.a.Store32(scratchA, in+c.enc.ForInRecRef, scratchC)
	c.a.MovQFromX(scratchB, xScratch0)
	for _, word := range []int32{8, 16} {
		c.a.Load(scratchC, scratchB, c.enc.EnumKeys+word)
		c.a.Store(scratchA, in+c.enc.ForInKeys+word, scratchC)
	}
	// Cursor Object Ref (forInObject.obj at offset 0) boxed as TagObject in keep.
	c.a.LoadU32(scratchC, scratchA, 0)
	c.a.OpMem(amd64.Or, scratchC, regCtx, abi.OffConsts, true)
	c.a.Store(c.kvr(), keep, scratchC)
	c.forInObject(v.Args[0], in)
	marked := c.a.NewLabel()
	c.movImm(scratchC, c.enc.WriteBarrier)
	c.markingLoaded(scratchC)
	c.a.Jcc(amd64.CondNE, marked)
	c.a.Load(scratchC, scratchB, c.enc.EnumKeys)
	c.a.Store(scratchA, in+c.enc.ForInKeys, scratchC)
	c.a.Load(scratchC, scratchB, c.enc.EnumAtoms)
	c.a.Store(scratchA, in+c.enc.ForInAtoms, scratchC)
	c.a.StoreImm(scratchA, in+c.enc.ForInRec, 0)
	c.a.Jmp(join)
	// While the collector marks: each Go pointer word through storeRef,
	// which keeps no scratch register, what it stores found again -- the
	// keys from the runtime's record keys, which nothing between changes.
	c.a.Bind(marked)
	cursor := func(field int32) {
		c.a.Load(scratchA, regCtx, abi.OffHost)
		c.a.Load(scratchA, scratchA, c.enc.HostForInLast)
		c.a.Lea(scratchA, scratchA, in+field)
	}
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
	c.a.Jmp(join)
}

// forInObject has the cursor whose object is at scratchA, its walk in bytes
// past it, walk the object x, whose address is in xScratch1: its reference,
// and its layout's identity, which its keys are of. It uses scratchC.
func (c *compiler) forInObject(x *ssa.Value, in int32) {
	c.a.MovQFromX(scratchC, xScratch1)
	c.a.LoadU32(scratchC, scratchC, c.enc.HeaderAux32)
	c.a.Store32(scratchA, in+c.enc.ForInShapeID, scratchC)
	c.a.Store32(scratchA, in+c.enc.ForInObj, c.gpr(x, scratchC)) // the lower half of its word
}

// recordWord has val, the Value in the slot an object keeps its record of
// index keys in, be the record's word, the indices it has
// (abi.Encoding's RecordWordMask). A slot with no record, or with one of
// another kind, the VM's ordElems, goes to other. It uses t.
func (c *compiler) recordWord(val, t amd64.Reg, other amd64.Label) {
	c.heapExtractRef(val, val, t, c.enc.RecordTag, other)
	c.refToPtr(val, refReg(val))
	c.a.CmpMem8(val, c.enc.HeaderKind, c.enc.KindRecordWord)
	c.a.Jcc(amd64.CondNE, other)
	c.a.Load(val, val, c.enc.RecordWordMask)
}

// forInProtos goes to slow unless the prototypes of the object whose shape
// is in scratchC are none, or a chain the realm found no enumerable key
// on, each with no elements, as forInStart asks. It uses every scratch
// register.
func (c *compiler) forInProtos(slow amd64.Label) {
	protos, chain, walk := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU32(scratchA, scratchC, c.enc.ShapeProto)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondE, protos)
	c.a.Load(scratchB, regCtx, abi.OffHost)
	c.a.Load(scratchB, scratchB, c.enc.HostRealm)
	for i := range int32(2) {
		next := c.a.NewLabel()
		at := c.enc.ForInChains + i*c.enc.ChainSize
		c.a.LoadU32(scratchC, scratchB, at+c.enc.ChainProto)
		c.a.Op(amd64.Cmp, scratchA, scratchC, false)
		c.a.Jcc(amd64.CondNE, next)
		c.a.Load(scratchC, scratchB, at+c.enc.ChainCell)
		c.a.CmpMem8(scratchC, c.enc.CellValid, 0)
		c.a.Lea(scratchB, scratchB, at) // the flags are the compare's
		c.a.Jcc(amd64.CondNE, chain)
		if i == 0 {
			c.a.Lea(scratchB, scratchB, -at)
		}
		c.a.Bind(next)
	}
	c.a.Jmp(slow)
	// The chain's own word of what is above its first object: nothing, one
	// more, or, the first again, a longer chain, whose layouts say.
	c.a.Bind(chain)
	c.refToPtr(scratchA, refA)
	c.forInPlain(scratchA, slow)
	c.a.LoadU32(scratchA, scratchB, c.enc.ChainProto+4)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondE, protos)
	c.a.CmpMem(scratchA, scratchB, c.enc.ChainProto, false)
	c.a.Jcc(amd64.CondE, walk)
	c.refToPtr(scratchA, refA)
	c.forInPlain(scratchA, slow)
	c.a.Jmp(protos)
	c.a.Bind(walk)
	c.refToPtr(scratchB, refA)
	c.forInPlain(scratchB, slow)
	c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
	c.heapShapePtr(scratchC, scratchC, scratchB, protos)
	c.a.LoadU32(scratchA, scratchC, c.enc.ShapeProto)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondNE, walk)
	c.a.Bind(protos)
}

// forInPlain goes to slow unless the object at cage pointer o has no
// elements and its prototype is its layout's (abi.Encoding's FlagPoly), as
// forInStart asks of the object and of each of its prototypes. It uses
// scratchC.
func (c *compiler) forInPlain(o amd64.Reg, slow amd64.Label) {
	c.a.TestMem8(o, c.enc.ObjectFlags+1, c.enc.FlagPoly)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.TestMem8(o, c.enc.ObjectFlags, c.enc.FlagExt)
	c.a.Jcc(amd64.CondNE, slow)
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
// (keyedRead). The string needs no barrier into the keep cell, as an
// element copied out of its array does not, nor its reference into the
// entry, which takes it after the atom and is not written where it holds
// it already. Anything else goes to slow, where Go steps
// it, nothing written. It goes on at done. It uses every scratch
// register, and xScratch0 and xScratch1.
func (c *compiler) forInIndex(v *ssa.Value, slow, done amd64.Label) {
	fail := guardLabel(c, slow)
	keep := c.keepDisp(v.Index)
	// The element, an array's dense one, no hole.
	c.a.LoadU32(scratchC, scratchB, c.enc.ForInState+c.enc.ForInObj)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	fail.jump(amd64.CondE)
	c.a.MovQToX(xScratch1, scratchB)
	c.refToPtr(scratchC, refC)
	c.a.CmpMem8(scratchC, c.enc.ObjectClass, c.enc.ClassArray)
	fail.jump(amd64.CondNE)
	c.a.LoadU32(scratchB, scratchC, c.enc.ArrLen)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	fail.jump(amd64.CondAE)
	c.a.LoadU32(scratchC, scratchC, c.enc.ArrElems)
	c.refToPtr(scratchC, refC)
	c.a.LoadIdx(scratchC, scratchC, scratchA, 8, 0)
	c.cmpWord(scratchC, c.holeWord())
	fail.jump(amd64.CondE)
	// Its string Ref, made already (Runtime.intStrings is *[1024]String).
	c.a.OpImm(amd64.Cmp, scratchA, abi.IntStrings, true)
	fail.jump(amd64.CondAE)
	c.a.MovQToX(xScratch0, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 2, true)
	c.movImm(scratchC, uint64(c.f.IntStrings))
	c.a.LoadU32Idx(scratchC, scratchC, scratchA, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	fail.jump(amd64.CondE)
	// The key (boxed as TagString), and the walk advanced.
	c.a.MovRR32(scratchA, scratchC)
	c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts+8, true) // Consts[1] == TagString
	c.a.Store(c.kvr(), keep, scratchA)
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
	c.a.CmpMem8(scratchA, abi.KeyAtomNone, 0)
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
	c.a.Store32(scratchA, abi.KeyAtomString, scratchC)
	c.a.Jmp(done)
}

// keyAtomShift is log2 of abi.KeyAtomSize, which an entry's slot is
// shifted by.
const keyAtomShift = 4

// keyAtomSet puts in dst the address of the first entry of the set of the
// VM's table of key strings (abi.KeyAtomsBits) where the string whose
// uint32 Ref is in s is, if anywhere. tmp is its scratch; s is kept.
func (c *compiler) keyAtomSet(dst, s, tmp amd64.Reg) {
	c.a.MovRR32(dst, s)
	c.a.ShiftImm(amd64.Shr, dst, abi.KeyAtomsAddrShift-3, true)
	c.movImm(tmp, abi.KeyAtomsMul)
	c.a.Imul(dst, tmp)
	c.a.ShiftImm(amd64.Shr, dst, 64-abi.KeyAtomsBits+abi.KeyAtomsWaysLog, true)
	c.a.ShiftImm(amd64.Shl, dst, keyAtomShift+abi.KeyAtomsWaysLog, true)
	c.movImm(tmp, uint64(c.f.KeyAtoms))
	c.a.Op(amd64.Add, dst, tmp, true)
}

// keyAtomFind moves set, the first entry of a set of the VM's table of key
// strings (keyAtomSet), to the entry of the string whose uint32 Ref is in s,
// or goes to miss, set as it was, where none of the set's is.
func (c *compiler) keyAtomFind(set, s amd64.Reg, miss amd64.Label) {
	const ways = 1 << abi.KeyAtomsWaysLog
	var hit [ways]amd64.Label
	found := c.a.NewLabel()
	for w := range ways {
		hit[w] = c.a.NewLabel()
		c.a.CmpMem(s, set, int32(w)*abi.KeyAtomSize+abi.KeyAtomString, false)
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
	return site.Go == ssa.GoIndex && n == 2 && enc.ValueSize == 8 && f.KeyAtoms != 0
}

// keyedRead makes call v, obj[key], which Go reads from native code
// (ssa.GoIndex), where obj is an array and key names one of its dense
// elements that is no hole -- the array's own data property: a number
// whose truncation is itself, or a string the VM has handed out as a key
// whose atom, in its table of them (abi.KeyAtomsBits), is that index, as a
// for...in over an array's indices hands them out (forInIndex). The
// element's 8-byte Value is copied to the call's keep cell. Anything else
// goes to slow, where Go reads it. It uses every scratch register and
// xScratch2, and no other.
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
	c.heapExtractRef(scratchB, scratchA, scratchC, c.enc.TagString, slow)
	c.keyAtomSet(scratchA, scratchB, scratchC)
	c.keyAtomFind(scratchA, scratchB, slow)
	c.a.CmpMem8(scratchA, abi.KeyAtomNone, 0)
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
	c.heapExtractRef(scratchB, w, scratchC, c.enc.TagObject, slow)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem8(scratchB, c.enc.ObjectClass, c.enc.ClassArray)
	fail.jump(amd64.CondNE)
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.LoadU32(scratchC, scratchB, c.enc.ArrLen)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	fail.jump(amd64.CondAE)
	c.a.LoadU32(scratchB, scratchB, c.enc.ArrElems)
	c.refToPtr(scratchB, refB)
	c.a.LoadIdx(scratchC, scratchB, scratchA, 8, 0)
	c.cmpWord(scratchC, c.holeWord())
	fail.jump(amd64.CondE)
	keep := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), keep, scratchC)
}

// argRead makes call v, arguments.length or arguments[k] of the function's
// own arguments (ssa.GoArgument), where the code runs as a native callee
// (abi.Context's Live) -- its call wrote its arguments and their count to
// its frame's argument area (ssa.CallSite's FrameArgs) -- and the arguments
// object, the local of its last operand, is not made: their count, or
// argument k of a number k whose truncation is itself, from the first a
// mapped object would not alias (the parameters, the call's operands past
// the key and the local) up to their count. It goes on at join; anything
// else goes to slow, where Go reads it as it did. It uses every scratch
// register and xScratch2.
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
	c.heapCmpTag(w, scratchC, c.enc.TagObject)
	fail.jump(amd64.CondE)
	if site.Argc == 1 {
		// arguments.length: their count, as a number.
		c.a.Load(scratchA, c.ownBase(abi.LevelArgc), c.ownDisp(abi.LevelArgc, abi.OffArgc))
		c.a.OpImm(amd64.Cmp, scratchA, abi.MaxGoArgs, true)
		fail.jump(amd64.CondA)
		c.a.Cvtsi2sd(xScratch2, scratchA, true)
		c.a.MovQFromX(scratchC, xScratch2)
		c.a.Store(c.kvr(), keep, scratchC)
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
	// Its 8-byte Value, from the argument area past the registers (argsEntry),
	// a native call's frame's, as Live says.
	area := int32(c.callRegs()) * c.enc.ValueSize
	c.a.LoadIdx(scratchC, regLocals, scratchB, 8, area)
	c.a.Store(c.kvr(), keep, scratchC)
	c.a.Jmp(join)
}

// argReads reports whether call site, a read of the function's own
// arguments, is made natively where its call wrote them to its frame
// (argRead): code that keeps them (ssa.CallSite's FrameArgs), no
// generator's, whose steps' contexts hold no call's arguments.
func argReads(site *ssa.CallSite, f *ssa.Func, enc abi.Encoding) bool {
	return site.Go == ssa.GoArgument && site.FrameArgs && !f.GenEntry && enc.ValueSize == 8
}

// frameMades reports whether call site, a rest parameter's array or an
// arguments object (ssa.CallSite's Made), is made natively where the code
// runs as a native callee (frameMade): no generator's, whose steps'
// contexts hold no call's arguments.
func frameMades(site *ssa.CallSite, f *ssa.Func, enc abi.Encoding) bool {
	return site.Go == ssa.GoHost && site.Made != ssa.MadeNone && site.Pool != 0 && !f.GenEntry && enc.ValueSize == 8
}

// frameMade makes call v, a rest parameter's array or an unmapped
// arguments object (ssa.CallSite's Made), of the arguments a native call
// wrote to the code's frame argument area, as V8's code allocates them
// inline from its frame: the next of its pool's objects taken (poolTake),
// the arguments from MadeFrom copied into its dense ValueArray elements,
// their count its length. A count past the pool's room has Go fill it
// again with objects of room for it (Want), and an empty pool fill it
// again (poolRefill), the take made again from its start, every check
// again; anything else goes to slow, where Go makes it on the frame. It
// uses every scratch register and xScratch0..xScratch2.
func (c *compiler) frameMade(v *ssa.Value, site *ssa.CallSite, slow amd64.Label) {
	vs := int32(c.enc.ValueSize)
	// The arguments, from the argument area past the registers
	// (argsEntry), a native call's frame's, as Live says.
	area := int32(c.callRegs()) * vs
	from := int32(0)
	if site.Made == ssa.MadeRest {
		from = int32(site.MadeFrom)
	}
	top, grow := c.a.NewLabel(), c.a.NewLabel()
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
	keep := c.keepDisp(v.Index)
	c.addColdFunc(func() {
		c.a.Bind(grow)
		// Room for n, 1 plus n, asked of Go's filling.
		c.a.OpImm(amd64.Add, scratchB, 1, true)
		c.a.Store(scratchA, abi.OffPoolWant, scratchB)
		c.a.Jmp(empty)
	})
	c.poolTake(v, site)
	// scratchC holds the taken Object Ref. Commit length and copy count
	// elements from the argument area into its ValueArray, running a single
	// StickyImmix range barrier after the copy loop.
	_ = keep
	c.refToPtr(scratchC, refC)
	count(scratchB)
	c.a.Store(regCtx, abi.OffNumberTemps+16, scratchB) // total n
	c.a.Store32(scratchC, c.enc.ArrLen, scratchB)
	c.a.Store32(scratchC, c.enc.ArrArrayLen, scratchB)
	if site.Made == ssa.MadeArguments {
		c.a.Cvtsi2sd(xScratch2, scratchB, true)
		c.heapObjPropsPtr(scratchA, scratchC)
		c.a.MovQFromX(scratchB, xScratch2)
		c.a.Store(scratchA, 0, scratchB)
		c.a.Load(scratchB, regCtx, abi.OffNumberTemps+16)
	}
	copied := c.a.NewLabel()
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, copied)
	c.a.LoadU32(scratchA, scratchC, c.enc.ArrElems)
	c.a.Lea(scratchC, scratchA, -c.enc.ValueArrayHdrSize/8)
	c.a.Store(regCtx, abi.OffNumberTemps, scratchC) // storeRef
	c.refToPtr(scratchA, refA)                      // dstBase
	c.a.Store32(scratchA, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchB)
	c.a.Op(amd64.Xor, scratchB, scratchB, false) // idx = 0
	loop := c.a.NewLabel()
	c.a.Bind(loop)
	c.a.LoadIdx(scratchC, regLocals, scratchB, 8, area+from*vs)
	c.a.StoreIdx(scratchA, scratchB, 8, 0, scratchC)
	c.a.OpImm(amd64.Add, scratchB, 1, true)
	c.a.CmpMem(scratchB, regCtx, abi.OffNumberTemps+16, true)
	c.a.Jcc(amd64.CondB, loop)
	c.a.Load(scratchA, regCtx, abi.OffNumberTemps)
	c.heapElemRangeBarrier(refA, -1, abi.OffNumberTemps+16)
	c.a.Bind(copied)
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
	c.a.Load(scratchA, scratchB, c.enc.IterNext)
	c.cmpWord(scratchA, c.enc.TagObject|uint64(uint32(site.GenNext)))
	c.a.Jcc(amd64.CondNE, notGen)
	c.a.Load(scratchA, scratchB, c.enc.IterIter)
	c.exoticState(scratchA, c.enc.ClassGenerator, 0, fail)
	c.a.CmpMem8(scratchB, c.enc.GenState, c.enc.GenSuspendedYield)
	fail.jump(amd64.CondA)
	c.a.CmpMem8(scratchB, c.enc.GenDelegating, 0)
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
		c.sameEnvRealm(scratchA, scratchC, t.Env, t.Realm, fail)
		c.genCall(v, t, slow, done)
		c.a.Bind(next)
	}
	c.a.Jmp(slow)
}

// genCall calls the generator's code at its generator entry (genStep), its
// closure in scratchA, generator in scratchB and cursor in xScratch2.
func (c *compiler) genCall(v *ssa.Value, t ssa.GenStep, slow, done amd64.Label) {
	site := v.Calls()[0]
	c.movImm(scratchC, uint64(t.Entry))
	c.a.Load(scratchC, scratchC, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(regCtx, abi.OffGenEntry, scratchC)
	c.a.Store(regCtx, abi.OffCallClosure, scratchA)
	c.a.Store(regCtx, abi.OffGenObject, scratchB)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.Store(regCtx, abi.OffGenCursor, scratchB)
	// A loop sends undefined.
	c.storeImm(regCtx, abi.OffGenSent+goArgNum, c.enc.Undefined, scratchB)
	st, recs := c.callState(v, v.State, 0, 0, 0, -1)
	c.callRecords(v, recs)
	c.movImm(scratchA, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Store(regCtx, abi.OffCallState, scratchA)
	saves := c.savesOf(v)
	for _, sv := range saves {
		switch {
		case sv.float:
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, amd64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	// The cursor's word, where a register holds it, for the miss.
	x, kept := v.Args[0], -1
	if l := c.locAt(x); !c.isLazy(x) && l.reg >= 0 {
		kept = l.reg
		c.a.Store(regCtx, abi.OffGoArgs+goArgNum, amd64.Reg(kept))
	}
	restore := func() {
		for _, sv := range saves {
			switch {
			case sv.float:
				c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
			case sv.wide:
				c.spillLoadWide(amd64.Reg(sv.reg), sv.slot)
			default:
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
	// The generator returned, or Go finished it: its 8-byte Value in retNum.
	c.bindCont(back)
	if site.Fill {
		value := c.a.NewLabel()
		c.cmpWord(retNum, c.enc.Uninitialized)
		c.a.Jcc(amd64.CondNE, value)
		c.movImm(retNum, c.enc.Undefined)
		c.a.Bind(value)
	}
	c.a.Store(c.kvr(), c.keepDisp(v.Index), retNum)
	restore()
	c.a.Jmp(done)
	// Its code could not resume it: Go steps it, from the registers as
	// they were.
	c.a.Bind(miss)
	restore()
	if kept >= 0 {
		c.a.Load(amd64.Reg(kept), regCtx, abi.OffGoArgs+goArgNum)
	}
	c.a.Jmp(slow)
}

// genForOf takes a for...of cursor over a generator from the generator's
// room (genLoopBlock.cur). It uses scratchA..C and xScratch0.
func (c *compiler) genForOf(v *ssa.Value, slow, done amd64.Label) {
	site := v.Calls()[0]
	fail := guardLabel(c, slow)
	w := c.gpr(v.Args[0], scratchA)
	c.heapExtractRef(scratchB, w, scratchC, c.enc.TagObject, slow)
	c.a.MovQToX(xScratch2, scratchB) // save genObjRef
	c.objectPart(scratchC, refB, scratchA, c.enc.ClassGenerator, 0, fail)
	c.a.CmpMem8(scratchC, c.enc.GenRoom, 0)
	c.a.Jcc(amd64.CondE, slow)
	c.refToPtr(scratchA, refB)
	c.heapObjPropsLen(scratchC, scratchA, scratchB)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.MovQFromX(scratchB, xScratch2)
	c.loadProtoPlain(scratchC, refB)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, slow)
	c.a.MovQToX(xScratch1, scratchC) // save protoRef
	c.refToPtr(scratchA, refC)
	c.a.CmpMem8(scratchA, c.enc.ObjectClass, c.enc.ClassObject)
	fail.jump(amd64.CondNE)
	c.heapObjPropsLen(scratchB, scratchA, scratchC)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondNE, slow)
	c.a.MovQFromX(scratchC, xScratch1)
	c.loadProtoPlain(scratchC, refC)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, slow)
	c.movImm(scratchA, uint64(site.GenIter))
	c.a.LoadU32(scratchB, scratchA, c.enc.GenIterFrom)
	c.a.Op(amd64.Cmp, scratchC, scratchB, false)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchC, scratchA, c.enc.GenIterCell)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.TestMem8(scratchC, 0, 0xFF)
	c.a.Jcc(amd64.CondE, slow)
	for _, k := range [...]struct {
		obj, idx int32
		want     uintptr
	}{{c.enc.GenIterNextObj, c.enc.GenIterNextIdx, site.GenNext}, {c.enc.GenIterIterObj, c.enc.GenIterIterIdx, site.GenIterFn}} {
		c.movImm(scratchA, uint64(site.GenIter))
		c.a.LoadU32(scratchC, scratchA, k.obj)
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		c.a.Jcc(amd64.CondE, slow)
		c.a.LoadU32(scratchA, scratchA, k.idx)
		c.refToPtr(scratchC, refC)
		c.a.MovQToX(xScratch0, scratchA) // save k.idx
		c.a.MovQToX(xScratch1, scratchC) // save holder ptr
		c.heapObjPropsLen(scratchB, scratchC, scratchA)
		c.a.MovQFromX(scratchA, xScratch0)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		fail.jump(amd64.CondAE)
		c.a.MovQFromX(scratchC, xScratch1)
		c.heapObjPropsPtr(scratchB, scratchC)
		c.a.LoadIdx(scratchB, scratchB, scratchA, 8, 0)
		c.cmpWord(scratchB, c.enc.TagObject|uint64(uint32(k.want)))
		fail.jump(amd64.CondNE)
	}
	c.a.MovQFromX(scratchA, xScratch2) // genObjRef
	c.heapExoticData(scratchB, refA)
	c.a.Lea(scratchC, scratchB, c.enc.GenRoomCursor)
	c.a.LoadU32(scratchA, scratchC, 0) // blk.cur.obj Ref
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondE, slow)
	c.a.MovQToX(xScratch1, scratchA) // save curObjRef
	c.a.Op(amd64.Xor, scratchA, scratchA, false)
	c.a.Store8(scratchB, c.enc.GenRoom, scratchA)
	st := c.enc.IterState
	c.a.MovQFromX(scratchB, xScratch2)
	c.movImm(scratchA, c.enc.TagObject)
	c.a.Op(amd64.Or, scratchB, scratchA, true)
	c.a.Store(scratchC, st+c.enc.IterIter, scratchB)
	c.storeImm(scratchC, st+c.enc.IterNext, c.enc.TagObject|uint64(uint32(site.GenNext)), scratchB)
	// Ensure curObj is logged if old before holding a young genObjRef.
	c.a.MovQFromX(scratchC, xScratch1)
	curLogged := c.a.NewLabel()
	c.refToPtr(scratchA, refC)
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, uint8(c.enc.FlagLogged))
	c.a.Jcc(amd64.CondNE, curLogged)
	c.heapRememberObj()
	c.a.Bind(curLogged)
	c.a.MovQFromX(scratchC, xScratch1)
	c.movImm(scratchA, c.enc.TagObject)
	c.a.Op(amd64.Or, scratchC, scratchA, true)
	c.a.Store(c.kvr(), c.keepDisp(v.Index), scratchC)
	c.a.Jmp(done)
}

// genMake takes the pool's next generator for a call of a generator function
// and writes the receiver and arguments to it. It uses scratchA..C and
// xScratch2 (holding genObjRef while arguments are read).
func (c *compiler) genMake(v *ssa.Value, slow, done amd64.Label) {
	site := v.Calls()[0]
	fail := guardLabel(c, slow)
	at := 0
	if site.Method {
		at = 1
	}
	callee := v.Args[at]
	w := c.gpr(callee, scratchA)
	c.heapExtractRef(scratchB, w, scratchC, c.enc.TagObject, slow)
	c.a.OpImm(amd64.Cmp, scratchB, int32(uint32(site.GenMake)), false)
	fail.jump(amd64.CondNE)
	// Its prototype the pool's, a generator in the pool.
	c.refToPtr(scratchB, refB)
	c.a.MovQToX(xScratch2, scratchB) // save callee ptr
	c.heapObjPropsLen(scratchA, scratchB, scratchC)
	c.a.OpImm(amd64.Cmp, scratchA, int32(site.ProtoIndex), true)
	fail.jump(amd64.CondBE)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.LoadU32(scratchA, scratchB, c.enc.HeaderAux32)
	c.heapShapePtr(scratchA, scratchA, scratchC, slow)
	c.a.Load(scratchA, scratchA, c.enc.ShapeKeys)
	c.a.LoadU32(scratchA, scratchA, int32(site.ProtoIndex)*c.enc.KeySize+c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchA, int32(site.ProtoKey), false)
	fail.jump(amd64.CondNE)
	c.a.MovQFromX(scratchB, xScratch2)
	c.heapObjPropsPtr(scratchA, scratchB)
	c.a.Load(scratchC, scratchA, int32(site.ProtoIndex)*c.enc.ValueSize)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.LoadU32(scratchB, scratchA, abi.OffPoolProtoRef)
	c.movImm(scratchA, c.enc.TagObject)
	c.a.Op(amd64.Or, scratchB, scratchA, true)
	c.a.Op(amd64.Cmp, scratchC, scratchB, true)
	fail.jump(amd64.CondNE)
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, slow)
	c.poolPop()
	c.heapExoticData(scratchB, refC)
	c.a.MovQToX(xScratch2, scratchB) // save genPtr
	needBarrier := false
	put := func(x *ssa.Value, off int32, vals bool) {
		plain := c.plainStore(x)
		if !plain {
			needBarrier = true
		}
		r := c.gpr(x, scratchA)
		c.a.MovQFromX(scratchB, xScratch2)
		if vals {
			c.a.Load(scratchB, scratchB, c.enc.GenVals)
		}
		c.a.Store(scratchB, off, r)
		if plain {
			c.checkPlain(x, r)
		}
	}
	genMakeArgs(v, c.enc, put)
	// Ensure genObjRef is logged if old (from pool) after writing any ref arg.
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.LoadU32(scratchC, scratchB, 0)
	if needBarrier {
		genLogged := c.a.NewLabel()
		c.refToPtr(scratchA, refC)
		c.a.TestMem8(scratchA, c.enc.HeaderFlags, uint8(c.enc.FlagLogged))
		c.a.Jcc(amd64.CondNE, genLogged)
		c.heapRememberObj()
		c.a.MovQFromX(scratchB, xScratch2)
		c.a.LoadU32(scratchC, scratchB, 0)
		c.a.Bind(genLogged)
	}
	c.movImm(scratchA, c.enc.TagObject)
	c.a.Op(amd64.Or, scratchC, scratchA, true)
	c.a.Store(c.kvr(), c.keepDisp(v.Index), scratchC)
	c.a.Jmp(done)
}

// genNext calls the realm's generators' next natively on a generator of one
// of the functions the call has met (genNextCall); anything else to slow.
func (c *compiler) genNext(v *ssa.Value, slow, done amd64.Label) {
	site := v.Calls()[0]
	fail := guardLabel(c, slow)
	recv, callee := v.Args[0], v.Args[1]
	if site.Argc == 1 {
		c.a.MovQToX(xScratch0, c.gpr(v.Args[2], scratchA))
	}
	// The function called, the realm's next.
	w := c.gpr(callee, scratchA)
	c.cmpWord(w, c.enc.TagObject|uint64(uint32(site.GenNext)))
	fail.jump(amd64.CondNE)
	// The receiver, a generator.
	rw := c.gpr(recv, scratchA)
	c.exoticState(rw, c.enc.ClassGenerator, 0, fail)
	c.a.CmpMem8(scratchB, c.enc.GenState, c.enc.GenSuspendedYield)
	fail.jump(amd64.CondA)
	c.a.CmpMem8(scratchB, c.enc.GenDelegating, 0)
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
		c.sameEnvRealm(scratchA, scratchC, t.Env, t.Realm, fail)
		c.genNextCall(v, t, slow, done)
		c.a.Bind(next)
	}
	c.a.Jmp(slow)
}

// genNextCall calls the generator's code at its generator entry (genNext),
// builds { value, done } from site.Pool (or GoIterResult if empty), and
// returns at done.
func (c *compiler) genNextCall(v *ssa.Value, t ssa.GenStep, slow, done amd64.Label) {
	site := v.Calls()[0]
	vs := int32(c.enc.ValueSize)
	c.movImm(scratchC, uint64(t.Entry))
	c.a.Load(scratchC, scratchC, 0)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, slow)
	c.a.Store(regCtx, abi.OffGenEntry, scratchC)
	c.a.Store(regCtx, abi.OffCallClosure, scratchA)
	c.a.Store(regCtx, abi.OffGenObject, scratchB)
	c.a.StoreImm(regCtx, abi.OffGenCursor, 0)
	if site.Argc == 1 {
		c.a.MovQFromX(scratchB, xScratch0)
		c.a.Store(regCtx, abi.OffGenSent+goArgNum, scratchB)
	} else {
		c.storeImm(regCtx, abi.OffGenSent+goArgNum, c.enc.Undefined, scratchB)
	}
	st, recs := c.callState(v, v.State, 0, 0, 0, -1)
	c.callRecords(v, recs)
	c.movImm(scratchA, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Store(regCtx, abi.OffCallState, scratchA)
	saves := c.savesOf(v)
	for _, sv := range saves {
		switch {
		case sv.float:
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, amd64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	restore := func() {
		for _, sv := range saves {
			switch {
			case sv.float:
				c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
			case sv.wide:
				c.spillLoadWide(amd64.Reg(sv.reg), sv.slot)
			default:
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
	// The generator returned, or Go finished it: its 8-byte Value to keep cell.
	c.bindCont(back)
	at := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), at, retNum)
	restore()
	// The object Go made, the context's generator 1; or done, 0, or not.
	c.a.Load(scratchA, regCtx, abi.OffGenObject)
	c.a.OpImm(amd64.Cmp, scratchA, 1, true)
	c.a.Jcc(amd64.CondE, done)
	word := c.a.NewLabel()
	c.movImm(scratchC, c.enc.False)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondNE, word)
	c.movImm(scratchC, c.enc.True)
	c.a.Bind(word)
	c.a.MovQToX(xScratch1, scratchC)
	// Take the pool's next { value, done } result object, or Go's if empty.
	goMake := c.a.NewLabel()
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, goMake)
	c.poolPop()
	c.a.MovQToX(xScratch0, scratchC) // save resObjRef
	c.refToPtr(scratchA, refC)
	c.heapObjPropsPtr(scratchA, scratchA)
	c.a.Load(scratchB, c.kvr(), at)
	c.a.Store(scratchA, 0, scratchB)
	c.a.MovQFromX(scratchB, xScratch1)
	c.a.Store(scratchA, vs, scratchB)
	c.a.Load(scratchB, c.kvr(), at)
	c.heapObjBarrier(refC, scratchB)
	c.a.MovQFromX(scratchC, xScratch0)
	c.movImm(scratchA, c.enc.TagObject)
	c.a.Op(amd64.Or, scratchC, scratchA, true)
	c.a.Store(c.kvr(), at, scratchC)
	c.a.Jmp(done)
	c.addColdFunc(func() {
		// Go makes the object, of the value the keep cell holds, and
		// fills the pool again if it ran out.
		c.a.Bind(goMake)
		c.a.Load(scratchA, c.kvr(), at)
		c.a.Store(regCtx, abi.OffGoArgs+goArgNum, scratchA)
		c.a.MovQFromX(scratchA, xScratch1)
		c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, scratchA)
		c.movImm(scratchA, uint64(site.Pool))
		c.storeGoArgPtr(2, scratchA)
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
// cursor's state in scratchB. It uses every scratch register.
func (c *compiler) mapStep(v *ssa.Value, nexts [2]uintptr, slow amd64.Label) {
	fail := guardLabel(c, slow)
	have := c.a.NewLabel()
	for _, n := range nexts {
		if n != 0 {
			c.movImm(scratchC, c.enc.TagObject|uint64(n))
			c.a.CmpMem(scratchC, scratchB, c.enc.IterNext, true)
			c.a.Jcc(amd64.CondE, have)
		}
	}
	c.a.Jmp(slow)
	c.a.Bind(have)
	c.a.Load(scratchA, scratchB, c.enc.IterIter)
	c.heapCmpTag(scratchA, scratchC, c.enc.TagObject)
	c.a.Jcc(amd64.CondNE, slow)
	c.objectAddr(scratchB, scratchA)
	c.a.TestMem8(scratchB, c.enc.ObjectFlags, c.enc.FlagData) // or its header has no such field
	fail.jump(amd64.CondE)
	c.heapExternOf(scratchA, scratchB, scratchC, c.enc.ObjectData, c.enc.MapIterData, fail)
	// The iterator's own, a *mapIterData, stays in scratchA.
	c.a.CmpMem8(scratchA, c.enc.MapIterDone, 0)
	fail.jump(amd64.CondNE)
	kind := c.a.NewLabel()
	c.a.CmpMem8(scratchA, c.enc.MapIterKind, c.enc.MapValues)
	c.a.Jcc(amd64.CondE, kind)
	c.a.CmpMem8(scratchA, c.enc.MapIterKind, c.enc.MapKeys)
	fail.jump(amd64.CondNE)
	c.a.Bind(kind)
	c.a.Load(scratchB, scratchA, c.enc.MapIterMap) // the *jsMap
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	fail.jump(amd64.CondE)
	c.a.LoadU32(scratchC, scratchA, c.enc.MapIterGen)
	c.a.CmpMem(scratchC, scratchB, c.enc.MapGen, false)
	fail.jump(amd64.CondNE)
	c.a.Load(scratchC, scratchA, c.enc.MapIterAt)
	c.a.CmpMem(scratchC, scratchB, c.enc.MapEntriesLen, true)
	fail.jump(amd64.CondAE)
	// The entry's address, its key and its value a word each: a map of
	// entries has a place for them.
	c.a.LoadU32(scratchB, scratchB, c.enc.MapEntries)
	c.a.LeaIdx(scratchB, scratchB, scratchC, 2, 0)
	c.a.Load(scratchC, regCtx, abi.OffCageBase)
	c.a.LeaIdx(scratchC, scratchC, scratchB, 8, c.enc.ValueArrayHdrSize)
	c.a.Load(scratchB, scratchC, 0)
	c.cmpWord(scratchB, c.enc.MapDeleted)
	fail.jump(amd64.CondE)
	got := c.a.NewLabel()
	c.a.CmpMem8(scratchA, c.enc.MapIterKind, c.enc.MapKeys)
	c.a.Jcc(amd64.CondE, got)
	c.a.Load(scratchB, scratchC, 8)
	c.a.Bind(got)
	c.cmpWord(scratchB, c.enc.Uninitialized)
	fail.jump(amd64.CondE)
	c.a.Store(c.kvr(), c.keepDisp(v.Index), scratchB)
	c.a.Load(scratchC, scratchA, c.enc.MapIterAt)
	c.a.Load(scratchB, scratchA, c.enc.MapIterMap)
	c.a.Load(scratchB, scratchB, c.enc.MapSeqs)
	c.a.LoadIdx(scratchB, scratchB, scratchC, 8, 0)
	c.a.Store(scratchA, c.enc.MapIterLast, scratchB)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.Store(scratchA, c.enc.MapIterAt, scratchC)
}

// lengthWrite makes call v, an array's length written by a call of Go
// (lengthWrites): its receiver an array, dense, no property of its own,
// whose length may be written, and the value a number that is an integer
// from 0 to its length -- the length set, the elements past it cleared to
// TagHole as the VM's setArrayLength shortens it. Its result, undefined, is
// in the call's keep cell. Anything else goes to slow, where Go makes it.
// It uses every scratch register and xScratch2, and no other.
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
	c.heapExtractRef(scratchB, w, scratchC, c.enc.TagObject, slow)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem8(scratchB, c.enc.ObjectClass, c.enc.ClassArray)
	fail.jump(amd64.CondNE)
	c.a.LoadU8(scratchC, scratchB, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchC, int32(c.enc.FlagLengthWritable|c.enc.FlagSparse|c.enc.FlagShared), false)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.FlagLengthWritable), false)
	fail.jump(amd64.CondNE)
	c.a.CmpMem8(scratchB, c.enc.ObjValn, 0)
	fail.jump(amd64.CondNE)
	// The length, no more than the array's, which becomes it; the
	// elements from it to the old one cleared to TagHole.
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.LoadU32(scratchC, scratchB, c.enc.ArrLen)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	fail.jump(amd64.CondA)
	c.a.Store32(scratchB, c.enc.ArrLen, scratchA)
	c.a.Store32(scratchB, c.enc.ArrArrayLen, scratchA)
	cleared := c.a.NewLabel()
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondAE, cleared)
	c.a.LoadU32(scratchB, scratchB, c.enc.ArrElems)
	c.refToPtr(scratchB, refB)
	c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchA)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, 0)
	c.a.LeaIdx(scratchC, scratchB, scratchC, 8, 0)
	c.movImm(scratchB, c.holeWord())
	loop := c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondAE, cleared)
	c.a.Store(scratchA, 0, scratchB)
	c.a.OpImm(amd64.Add, scratchA, 8, true)
	c.a.Jmp(loop)
	c.a.Bind(cleared)
	keep := c.keepDisp(v.Index)
	c.storeImm(c.kvr(), keep, c.enc.Undefined, scratchA)
}

// storeByFlag is ptrStore, plainly or marking as the flag of Go's collector
// says: the pointer of Go's in scratchC to the address in scratchA. It
// uses every scratch register.
func (c *compiler) storeByFlag() {
	marked, done := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(scratchB, c.enc.WriteBarrier)
	c.markingLoaded(scratchB)
	c.a.Jcc(amd64.CondNE, marked)
	c.ptrStore(false)
	c.a.Bind(done)
	c.addColdFunc(func() {
		c.a.Bind(marked)
		c.ptrStore(true)
		c.a.Jmp(done)
	})
}

// keyedStore makes call v, an element's write Go makes from native code
// (ssa.GoKeyedWrite), where the receiver is an array and the key one of
// its dense elements', no hole: the value's word stored over the
// element's, with the element barrier, as native code stores an array's
// element, so that a site whose stores Go makes for the objects it
// meets still stores to arrays as it had. Its result, undefined, is in the
// call's keep cell. Anything else goes to slow, where Go stores it. It
// uses every scratch register and every scratch XMM register, and no other.
func (c *compiler) keyedStore(v *ssa.Value, slow amd64.Label) {
	fail := guardLabel(c, slow)
	recv, key, x := v.Args[0], v.Args[1], v.Args[2]
	// The 8-byte value, in xScratch0.
	w := c.gpr(x, scratchA)
	c.a.MovQToX(xScratch0, w)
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
	// The receiver, an array, unshared.
	w = c.gpr(recv, scratchA)
	c.heapExtractRef(scratchB, w, scratchC, c.enc.TagObject, slow)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem8(scratchB, c.enc.ObjectClass, c.enc.ClassArray)
	fail.jump(amd64.CondNE)
	// Elements an array literal's arrays share are Go's to copy first.
	c.a.TestMem8(scratchB, c.enc.ObjectFlags, c.enc.FlagShared)
	fail.jump(amd64.CondNE)
	// The element, within the dense ones and no hole: a writable data
	// property's.
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.LoadU32(scratchC, scratchB, c.enc.ArrLen)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	fail.jump(amd64.CondAE)
	noRef := c.plainStore(x)
	c.a.LoadU32(scratchB, scratchB, c.enc.ArrElems)
	if !noRef {
		c.a.Lea(scratchC, scratchB, -c.enc.ValueArrayHdrSize/8)
		c.a.MovQToX(xScratch1, scratchC) // storeRef
	}
	c.refToPtr(scratchB, refB)
	c.a.LoadIdx(scratchC, scratchB, scratchA, 8, 0)
	c.cmpWord(scratchC, c.holeWord())
	fail.jump(amd64.CondE)
	c.a.MovQFromX(scratchC, xScratch0)
	c.a.StoreIdx(scratchB, scratchA, 8, 0, scratchC)
	if noRef {
		c.checkPlain(x, scratchC)
	} else {
		c.a.MovQFromX(scratchB, xScratch1)
		c.heapElemBarrier(refB, scratchA, scratchC)
	}
	keep := c.keepDisp(v.Index)
	c.storeImm(c.kvr(), keep, c.enc.Undefined, scratchA)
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
	// The object, an array, its Ref in xScratch1.
	w := c.gpr(recv, scratchA)
	c.heapExtractRef(scratchB, w, scratchC, c.enc.TagObject, slow)
	c.a.MovQToX(xScratch1, scratchB)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem8(scratchB, c.enc.ObjectClass, c.enc.ClassArray)
	fail.jump(amd64.CondNE)
	// The element, within the dense ones -- a negative key is, unsigned,
	// a count past them -- and no hole.
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.LoadU32(scratchC, scratchB, c.enc.ArrLen)
	c.a.Op(amd64.Cmp, scratchA, scratchC, true)
	c.a.Jcc(amd64.CondAE, absent)
	c.a.LoadU32(scratchB, scratchB, c.enc.ArrElems)
	c.refToPtr(scratchB, refB)
	c.a.LoadIdx(scratchC, scratchB, scratchA, 8, 0)
	c.cmpWord(scratchC, c.holeWord())
	c.a.Jcc(amd64.CondE, absent)
	keep := c.keepDisp(v.Index)
	answer := func(yes bool) {
		word := c.enc.False
		if yes {
			word = c.enc.True
		}
		c.storeImm(c.kvr(), keep, word, scratchA)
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
		c.refToPtr(scratchB, refC)
		c.a.TestMem8(scratchB, c.enc.ObjectFlags, c.enc.FlagSparse)
		fail.jump(amd64.CondNE)
		c.loadProtoPlain(scratchB, refC)
		c.cmpWord(scratchB, uint64(protos[0].Object))
		fail.jump(amd64.CondNE)
		c.noElementsDep()
		answer(false)
	}
	if c.f.HasCache != 0 {
		c.a.Jmp(done)
		// A string, its uint32 Ref in xScratch2, of an object, its uint32 Ref
		// in xScratch1 and its shape in scratchC, which the cache's entry
		// at its slot, in scratchA, answers.
		c.a.Bind(named)
		c.heapExtractRef(scratchB, scratchA, scratchC, c.enc.TagString, slow)
		c.a.MovQToX(xScratch2, scratchB)
		w := c.gpr(recv, scratchA)
		c.heapExtractRef(scratchB, w, scratchC, c.enc.TagObject, slow)
		c.a.MovQToX(xScratch1, scratchB)
		c.refToPtr(scratchB, refB)
		c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
		c.heapShapePtr(scratchC, scratchC, scratchA, slow)
		c.a.MovQFromX(scratchA, xScratch2)
		c.a.ShiftImm(amd64.Shr, scratchA, 1, true)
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
			c.a.CmpMem(scratchB, scratchA, abi.HasEntryKey, false)
			c.a.Jcc(amd64.CondNE, next)
			c.a.CmpMem(scratchC, scratchA, abi.HasEntryShape, true)
			c.a.Jcc(amd64.CondNE, next)
			// An object that keeps its prototype in its table (FlagPoly)
			// is read as of none, which matches no entry: the VM keeps none
			// for such an object of no prototype, and answers it.
			c.a.LoadU32(scratchB, scratchC, c.enc.ShapeProto)
			c.a.CmpMem(scratchB, scratchA, abi.HasEntryProto, false)
			c.a.Jcc(amd64.CondNE, next)
			if way < abi.HasCacheWays-1 {
				c.a.Jmp(hit)
				c.a.Bind(next)
				c.a.OpImm(amd64.Add, scratchA, abi.HasEntrySize, true)
			}
		}
		c.a.Bind(hit)
		c.a.Load(scratchB, scratchA, abi.HasEntryCell)
		c.a.CmpMem8(scratchB, 0, 0)
		fail.jump(amd64.CondE)
		c.a.CmpMem8(scratchA, abi.HasEntryHas, 0)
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
	for i, x := range goOperands(v, op) {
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
		c.goFrames = cs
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
	c.goCatch, c.goFrames = 0, nil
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
	c.a.Jcc(amd64.CondA, c.noRoom(scratchB, stub))
	c.a.ShiftImm(amd64.Shl, scratchC, 3, true)
	c.a.AddMem(scratchC, regCtx, abi.OffStackBase)
	c.a.MovQToX(xScratch2, scratchC)
	for i, x := range goOperands(v, op) {
		c.directOperand(v, x, scratchC, windowGoDisp(i, method, vs))
	}
	// Past what the frame Go makes there raises the high water to: the
	// callee's own, of fewer parameters than the call has arguments.
	c.windowHighWater(int(room))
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

// goArg writes x's 8-byte Value to the context's operand at at (abi.GoArg),
// reusing x's location when held at v rather than re-boxing, and clears Ref.
func (c *compiler) goArg(v *ssa.Value, at int32, x *ssa.Value) {
	var w amd64.Reg
	if remat(x) && (v == nil || !c.held(x, v)) {
		c.materialize(x, scratchA)
		w = scratchA
	} else {
		w = c.gpr(x, scratchA)
	}
	c.a.Store(regCtx, at+goArgNum, w)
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
// call of the function the frame runs writes its arguments to the frame's
// parameters, undefined to its other locals, and enters the code at its
// start again, a loop in the frame; in a native callee's frame, a call of
// a function the call has (tailJump) puts that function's frame in this
// one's place and goes on in its code. Each argument's word is read into
// the context's operands first, since a parameter may be where one is; no
// collection runs between, native code running none. The call polls, as a
// back-edge does, but where the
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
		c.movImm(b, numberConst(uint64(d)))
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
	if !c.reference(v, v.Args[0], c.enc.TagObject, guard) {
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
	other := c.a.NewLabel()
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.heapFuncData(scratchB, refC, scratchA, guard)
	c.a.Load(scratchB, scratchB, c.enc.FuncClosure)
	c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelClosure))
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	c.a.Jcc(amd64.CondNE, other)
	// The function itself, not another of its template, which has the same
	// closure, and captures and, an arrow, a this of its own.
	c.a.LoadU32(scratchA, regLocals, 0)
	c.a.LoadU32(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.a.Op(amd64.Cmp, scratchA, scratchC, false)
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
		nb, nd := c.slotAddr(i, scratchC)
		if i == 0 && fnDirect {
			c.a.LoadU32(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
			c.a.Store(nb, nd, scratchA)
			continue
		}
		if i == 1 && v.Key&ssa.TailArrow != 0 {
			// An arrow's register 1, the this it captured, which a call
			// of itself keeps: the receiver staged is the call's.
			continue
		}
		if i < v.Index && i < len(args) && !(i == 0 && fnDirect || i == 1 && thisUndef) {
			at := abi.OffGoArgs + int32(i)*size
			c.a.Load(scratchA, regCtx, at+goArgNum)
			c.a.Store(nb, nd, scratchA)
			continue
		}
		c.storeImm(nb, nd, c.enc.Undefined, scratchA)
	}
	if v.Key&2 != 0 {
		// The receiver, the context's and the VM's frame's, if Go
		// entered the code with it.
		at := abi.OffGoArgs + int32(len(args))*size
		none := c.a.NewLabel()
		c.a.Load(scratchA, regCtx, at+goArgNum)
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis), scratchA)
		c.a.Load(scratchC, c.ownBase(abi.LevelFrameThis), c.ownDisp(abi.LevelFrameThis, abi.OffFrameThis))
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		c.a.Jcc(amd64.CondE, none)
		c.a.Store(scratchC, 0, scratchA)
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
			nb, nd := c.slotAddr(1, scratchB)
			c.a.Load(scratchA, nb, nd)
			c.a.Store(scratchC, 0, scratchA)
		} else if thisUndef {
			c.storeImm(scratchC, 0, c.enc.Undefined, scratchA)
		} else {
			c.a.Load(scratchA, regCtx, at+goArgNum)
			c.a.Store(scratchC, 0, scratchA)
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
	if window && c.enc.ValueSize == 8 && c.enc.HintSlotSize == 32 && c.enc.LinkBody != 0 && c.enc.LinkFrame != 0 && c.enc.LinkParams != 0 && c.enc.LinkFlags != 0 {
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
			c.a.Load(scratchA, regCtx, gFn+goArgNum)
			c.heapExtractRef(scratchC, scratchA, scratchB, c.enc.TagObject, next)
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
	c.heapFuncData(scratchB, refC, scratchA, guardLabel(c, leave))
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
// its function, the callee, whose Object Ref the context's CallCallee
// keeps, and a plain call's receiver, undefined, which the callee's
// window is given without them.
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
		c.a.ShiftImm(amd64.Shl, scratchA, 3, true)
		c.a.Op(amd64.Add, regStack, scratchA, true)
	}
	// The frame is another function's now (abi.Context's Given): any
	// nonzero word says so.
	c.a.Store(regCtx, abi.OffGiven, regCtx)
	// Its header, of the closure its caller's call found (windowTailJump).
	c.verifyNoNewTarget(scratchA)
	c.a.Load(scratchA, regCtx, abi.OffCallClosure)
	c.headerAt(regStack, scratchA)
	c.functionAt(regStack, regLocals, 0, scratchA)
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
		// context (windowTailJump), in its argument area; R10 holds the
		// clamped argument count from areaArgc.
		c.argsEntry(regLocals, amd64.R9, amd64.R10, false)
	}
	if c.tailInits() {
		c.movImm(scratchA, c.enc.Undefined)
		for i := c.f.Params; i < c.f.InitLocals(); i++ {
			c.a.Store(regLocals, int32(i)*vs, scratchA)
		}
	}
	if c.enteredAtSet {
		// Past Go's entries' reads of the frame's registers (startLabel).
		c.a.Jmp(c.enteredAt)
		return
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
			c.a.LoadU32(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts, true)
			c.a.Store(regLocals, 0, scratchA)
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
			c.a.LoadU32(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts, true)
			c.a.Store(regLocals, 0, scratchA)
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
			c.a.Load(scratchA, regCtx, g+goArgNum)
			c.a.Store(regLocals, at, scratchA)
		default:
			c.storeImm(regLocals, at, c.enc.Undefined, scratchA)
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
		first := 2 + shift
		argc := max(0, n-first)
		c.storeImm(regCtx, abi.OffArgc, uint64(argc), scratchA)
		for i := first; i < n; i++ {
			g := abi.OffGoArgs + int32(i)*size
			at := abi.OffArgs + int32(i-first)*size
			c.a.Load(scratchA, regCtx, g+goArgNum)
			c.a.Store(regCtx, at+goArgNum, scratchA)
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
		c.a.Load(scratchA, regCtx, from+goArgNum)
		c.a.Store(regCtx, to+goArgNum, scratchA)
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
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+size+goArgNum)
		c.heapExtractRef(scratchC, scratchA, scratchB, c.enc.TagObject, stub)
		c.goArgsShift(n, -1)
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
	c.heapFuncData(scratchB, refC, scratchA, guardLabel(c, stub))
	c.a.Load(scratchB, scratchB, c.enc.FuncClosure)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, stub)
	c.a.Load(scratchA, scratchB, c.enc.ClosureCode)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, stub)
	c.a.LoadU32(scratchC, scratchA, c.enc.CodeEnv)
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
	c.a.Load(scratchA, scratchC, c.enc.LinkFlags)
	c.a.TestImm(scratchA, abi.LinkNoTail, false)
	c.a.Jcc(amd64.CondNE, stub)
	if !this && n >= 2 {
		noCoerce := c.a.NewLabel()
		c.a.TestImm(scratchA, abi.LinkCoerce, false)
		c.a.Jcc(amd64.CondE, noCoerce)
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+size+goArgNum)
		c.heapCmpTag(scratchA, scratchA, c.enc.TagObject)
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
		c.a.LoadU32(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
		c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts, true)
		c.a.Store(regCtx, abi.OffGoArgs+goArgNum, scratchA)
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
		c.a.Load(scratchA, regCtx, ga+goArgNum)
		c.a.Store(regCtx, at+goArgNum, scratchA)
	}
	c.a.Bind(noargs)
	if c.enc.LinkIn != 0 {
		c.a.IncMem(scratchC, c.enc.LinkIn)
	}
	// Write locals[0] (callee) and locals[1] (this) before touching past callRegs.
	c.a.Load(scratchA, regCtx, abi.OffGoArgs+goArgNum)
	c.a.Store(regLocals, 0, scratchA)
	if this || n < 2 {
		c.storeImm(regLocals, vs, c.enc.Undefined, scratchA)
	} else {
		c.a.Load(scratchA, regCtx, abi.OffGoArgs+size+goArgNum)
		c.a.Store(regLocals, vs, scratchA)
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
		c.a.Load(scratchA, src, goArgNum)
		c.a.Store(dst, 0, scratchA)
		c.a.OpImm(amd64.Add, src, size, true)
		c.a.Jmp(next)
	}
	c.a.Bind(undef)
	c.storeImm(dst, 0, c.enc.Undefined, scratchA)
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
// empty (JobHead, JobCount), then whether the operand is an object, by its
// tag.
func (c *compiler) awaitReady(v *ssa.Value, guard guardTo) {
	c.a.Load(scratchA, c.kvr(), c.hvo(abi.LevelAwaitJob))
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	guard.jump(amd64.CondE)
	c.a.Load(scratchA, regCtx, abi.OffJobHead)
	c.a.Load(scratchA, scratchA, 0)
	c.a.Load(scratchB, regCtx, abi.OffJobCount)
	c.a.CmpMem(scratchA, scratchB, 0, true)
	guard.jump(amd64.CondNE)
	if c.heapNoRef(v.Args[0]) {
		d := c.gdst(v)
		c.a.Op(amd64.Xor, d, d, false)
		c.setG(v, d)
		return
	}
	c.heapCmpTag(c.gpr(v.Args[0], scratchB), scratchB, c.enc.TagObject)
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
			c.a.Load(scratchA, regCtx, g+goArgNum)
			c.a.Store(regLocals, at, scratchA)
			continue
		}
		c.storeImm(regLocals, at, c.enc.Undefined, scratchA)
	}
	if this {
		g := abi.OffGoArgs + int32(n)*size
		c.a.Load(scratchA, regCtx, g+goArgNum)
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis), scratchA)
	} else {
		c.storeImm(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis), c.enc.Undefined, scratchA)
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

// byCode checks that the callee, the function object whose address is in
// scratchC, runs t's register code, in t's environment and realm, jumping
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
	c.objectData(scratchB, refC, scratchC, c.enc.FuncData, guardLabel(c, miss))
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
		c.heapFuncDataUnchecked(scratchA, refA)
		c.a.Load(scratchA, scratchA, c.enc.FuncExtra)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondE, free)
		c.a.Load(scratchA, scratchA, c.enc.ExtraRare)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondNE, miss)
		c.a.Bind(free)
	}
	c.a.Store(regCtx, abi.OffCallClosure, scratchB)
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
	c.heapFuncDataUnchecked(scratchB, refB)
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
// value in the arrow itself, LevelCallCallee's, where extra says. It goes on to done, or, the binding
// not bound, to miss. It writes ref and extra.
func (c *compiler) arrowBound(ref, extra amd64.Reg, miss, done amd64.Label) {
	shared := c.a.NewLabel()
	c.a.Op(amd64.Test, ref, ref, true)
	c.a.Jcc(amd64.CondNE, shared)
	c.a.LoadU32(ref, extra, c.enc.ExtraThisAt)
	c.a.Load(extra, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.refToPtr(extra, refReg(extra))
	c.a.Op(amd64.Add, extra, ref, true)
	c.a.Store(regCtx, abi.OffCallThis, extra)
	c.a.Jmp(done)
	c.a.Bind(shared)
	c.a.CmpMem8(ref, c.enc.ThisBindingInit, 0)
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
	c.objectData(scratchB, refC, scratchC, c.enc.FuncData, guardLabel(c, miss))
	c.a.Load(scratchB, scratchB, c.enc.FuncClosure)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	c.a.Jcc(amd64.CondE, miss)
	// Its environment, its template's, and its realm.
	c.sameEnvRealm(scratchB, scratchA, site.GenericEnv, site.GenericRealm, guardLabel(c, miss))
	c.a.Store(regCtx, abi.OffCallClosure, scratchB)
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
	c.heapFuncDataUnchecked(scratchB, refB)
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
			recv = v.Args[forwardThis(site)]
		}
		object := c.a.NewLabel()
		c.a.Jcc(amd64.CondE, object)
		c.heapCmpTag(c.gpr(recv, scratchA), scratchB, c.enc.TagObject)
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
	c.a.Jcc(amd64.CondA, c.noRoom(scratchA, miss))
	if site.Window != 0 {
		// And the arguments register code's call writes past the callee's
		// window, which may be more than its registers (windowSetup).
		c.a.Load(scratchA, regCtx, abi.OffStackTop)
		c.a.Load(scratchA, scratchA, 0)
		c.a.OpImm(amd64.Add, scratchA, int32(2+site.Argc), true)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		c.a.Jcc(amd64.CondA, c.noRoom(scratchA, miss))
	}
	c.a.StoreImm(c.kvr(), c.hvo(abi.LevelCallTarget), int32(target))
	c.a.Jmp(checked)
}

// genericViaCallee is the start of a generic call through
// Function.prototype.call's checks (genericVia), the callee in scratchC:
// the realm's call, and its receiver, G, a reference, which it leaves in
// scratchC for genericCheck to find G's link from. Anything else goes to
// miss, where Go makes the call. It uses scratchA and scratchB.
func (c *compiler) genericViaCallee(v *ssa.Value, site *ssa.CallSite, miss amd64.Label) {
	c.cmpWord(scratchC, uint64(site.Via))
	c.a.Jcc(amd64.CondNE, miss)
	recv := v.Args[0]
	if recv.Shadow == nil && c.origin.At(recv) < 0 {
		// A primitive, never a function.
		c.a.Jmp(miss)
		return
	}
	c.heapCmpTag(c.gpr(recv, scratchA), scratchB, c.enc.TagObject)
	c.a.Jcc(amd64.CondNE, miss)
	c.sourceRef(recv)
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
	// Room in the VM's stack, as genericCheck's.
	c.a.Load(scratchA, regCtx, abi.OffStackTop)
	c.a.Load(scratchA, scratchA, 0)
	c.a.Load(scratchC, regCtx, abi.OffCallLink)
	c.a.Load(scratchB, scratchC, c.enc.LinkFrame)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.Load(scratchB, regCtx, abi.OffStackEnd)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	c.a.Jcc(amd64.CondA, c.noRoom(scratchA, miss))
	if site.Window != 0 {
		c.a.Load(scratchA, regCtx, abi.OffStackTop)
		c.a.Load(scratchA, scratchA, 0)
		c.a.OpImm(amd64.Add, scratchA, int32(2+site.Argc), true)
		c.a.Op(amd64.Cmp, scratchA, scratchB, true)
		c.a.Jcc(amd64.CondA, c.noRoom(scratchA, miss))
	}
	c.a.StoreImm(c.kvr(), c.hvo(abi.LevelCallTarget), int32(target))
	c.a.Jmp(checked)
}

// objectPart finds, into dst, what an exotic object Ref in obj of class cls
// keeps off bytes into its Go payload (its ExternSlot's): anything of another
// class goes to fail. It uses t too, which must not be obj or dst.
func (c *compiler) objectPart(dst amd64.Reg, obj refReg, t amd64.Reg, cls uint8, off int32, fail guardTo) {
	if t == amd64.Reg(obj) {
		panic("mir: objectPart's scratch register is its object's")
	}
	c.refToPtr(dst, obj)
	c.a.CmpMem8(dst, c.enc.ObjectClass, cls)
	fail.jump(amd64.CondNE)
	c.a.Load(dst, dst, c.enc.ObjectData)
	c.a.Op(amd64.Test, dst, dst, true)
	fail.jump(amd64.CondE)
	c.a.Load(dst, dst, c.enc.ExternSlotData+8)
	if off != 0 {
		c.a.Lea(dst, dst, off)
	}
}

// loadProtoPlain puts the prototype Object Ref (0 if none) of the object Ref
// in obj in dst: loadProtoAt without the test of FlagPoly. Clobbers dst
// only.
func (c *compiler) loadProtoPlain(dst amd64.Reg, obj refReg) {
	c.refToPtr(dst, obj)
	c.loadProtoPlainAt(dst, dst, dst)
}

// loadProtoPlainAt is loadProtoPlain of the object at address obj. It uses
// tmp, which may be obj, unless that is dst (heapShapeOf).
func (c *compiler) loadProtoPlainAt(dst, obj, tmp amd64.Reg) {
	none := c.a.NewLabel()
	c.a.LoadU32(dst, obj, c.enc.HeaderAux32)
	c.heapShapeOf(dst, tmp)
	c.a.Jcc(amd64.CondE, none)
	c.a.LoadU32(dst, dst, c.enc.ShapeProto)
	c.a.Bind(none)
}

// loadProtoAt has dst be the prototype Object Ref (0 if none) of the object
// at address obj, which may be dst: its shape's (abi.Encoding's ShapeProto),
// or, for an object that keeps it in its first property (FlagPoly), that
// slot's Ref. It uses tmp as loadProtoPlainAt does; appends no cold path.
func (c *compiler) loadProtoAt(dst, obj, tmp amd64.Reg) {
	none := c.a.NewLabel()
	if c.enc.FlagPoly != 0 {
		shaped := c.a.NewLabel()
		c.a.TestMem8(obj, c.enc.ObjectFlags+1, c.enc.FlagPoly)
		c.a.Jcc(amd64.CondE, shaped)
		c.heapObjPropsPtr(dst, obj)
		// Slot 0 holds Obj(proto) or Null (whose low 32 bits are 0 == RefNull).
		c.a.LoadU32(dst, dst, 0)
		c.a.Jmp(none)
		c.a.Bind(shaped)
	}
	c.a.LoadU32(dst, obj, c.enc.HeaderAux32)
	c.heapShapeOf(dst, tmp)
	c.a.Jcc(amd64.CondE, none)
	c.a.LoadU32(dst, dst, c.enc.ShapeProto)
	c.a.Bind(none)
}

// objectData has dst be the Go data pointer of an exotic object Ref in obj,
// failing unless it has a payload (FlagData) whose type word is typ. It
// uses t (must differ from dst).
func (c *compiler) objectData(dst amd64.Reg, obj refReg, t amd64.Reg, typ uint64, fail guardTo) {
	if typ == c.enc.FuncData {
		c.heapFuncData(dst, obj, t, fail)
		return
	}
	c.refToPtr(dst, obj)
	c.a.TestMem8(dst, c.enc.ObjectFlags, c.enc.FlagData) // or its header has no such field
	fail.jump(amd64.CondE)
	c.heapExternOf(dst, dst, t, c.enc.ObjectData, typ, fail)
}

// codeIs compares the closure of p, a function object's address, with t's
// register code, its template's environment and its realm (ssa.CallSite's
// ByCode, Env and Realm), as byCode checks a native call's callee: it
// goes to fail where the object is no function of a closure, or one of
// them differs, and leaves the last compare's flags, equal where the
// closure is one of t's. Loads alone; it uses every scratch register.
func (c *compiler) codeIs(p amd64.Reg, t *ssa.CallSite, fail guardTo) {
	c.heapFuncDataAt(scratchB, p, scratchA, fail)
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

// sameEnvRealm compares closure's environment, a Ref of its code's, and its
// realm with env and realm, and goes to fail where either differs. It uses
// tmp.
func (c *compiler) sameEnvRealm(closure, tmp amd64.Reg, env, realm uintptr, fail guardTo) {
	c.a.Load(tmp, closure, c.enc.ClosureCode)
	c.a.LoadU32(tmp, tmp, c.enc.CodeEnv)
	c.cmpWord(tmp, uint64(env))
	fail.jump(amd64.CondNE)
	c.a.Load(tmp, closure, c.enc.ClosureRealm)
	c.cmpWord(tmp, uint64(realm))
	fail.jump(amd64.CondNE)
}

// sameCode compares what templateCode loaded, the template's environment and
// the closure's realm with t's (ssa.CallSite's ByCode, Env and Realm): it
// goes to other where the register code differs, with what templateCode
// loaded in place still, to fail where the environment does, and leaves the
// last compare's flags. It uses scratchA.
func (c *compiler) sameCode(t *ssa.CallSite, other, fail guardTo) {
	c.cmpWord(scratchC, uint64(t.ByCode))
	other.jump(amd64.CondNE)
	c.a.LoadU32(scratchA, scratchA, c.enc.CodeEnv)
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
	c.checkUnmapped(op)
	c.storeImm(regCtx, abi.OffGoOp, numberConst(op), scratchA)
	c.storeImm(regCtx, abi.OffGoKeep, c.keepSlot(keep), scratchA)
	// No description (jit.ExpandGoCall takes GoOp and GoKeep as they are):
	// the run's context is every level's, and a description another
	// level's call of Go left there would be taken for this call's.
	c.a.StoreImm(regCtx, abi.OffGoState, 0)
	c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.float:
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, amd64.Reg(sv.reg))
		default:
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
	c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
	c.a.Load(regLocals, regCtx, abi.OffLocals)
	c.a.Load(regStack, regCtx, abi.OffStack)
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.float:
			c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
		case sv.wide:
			c.spillLoadWide(amd64.Reg(sv.reg), sv.slot)
		default:
			c.spillLoad(amd64.Reg(sv.reg), sv.slot)
		}
	}
	c.goBack(left)
}

// noRoom is where the call under way goes that finds no room in the VM's
// stack for what ends at slot end, a scratch register: out of line, to have
// Go commit more of the stack (growingCall), the call then made again from
// its start (callTop), which has written nothing yet and whose operands were
// evaluated before it; to fail where there is no more. The code does not
// leave: Go would go on in the level's own context, and make one for each
// level below it, 20 KB apiece.
func (c *compiler) noRoom(end amd64.Reg, fail amd64.Label) amd64.Label {
	if c.callV == nil || c.enc.StackRoom == 0 {
		return fail
	}
	if !c.growingUsed {
		c.growing, c.growingUsed = c.a.NewLabel(), true
	}
	none := c.a.NewLabel()
	c.addCold(amd64Cold{kind: amd64ColdGrow, l0: none, l1: c.callTop, l2: fail, r: end, v: c.callV})
	return none
}

// growingCall is what the code's calls that find no room in the VM's stack
// share (noRoom): the VM is asked for more, up to slot scratchB, by a routine
// that keeps every register the code uses (abi.Encoding's StackRoom), and it
// goes on at the address in scratchA, where the call is made again, or, where
// there is no more to be had, at that in scratchC.
func (c *compiler) growingCall() {
	c.a.Store(regCtx, abi.OffExitBack, scratchC)
	c.movImm(scratchC, c.enc.StackRoom)
	c.a.JmpReg(scratchC)
}

// refillOnEmpty, its pool's count in scratchB, goes on if the pool has an
// object; if not, Go fills it (ssa.GoRefill), called from native code as
// V8's code calls its runtime when its space runs out, and the call is
// made again from its start, every check again. Only if Go cannot does
// the guard fail.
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

// receiverAddr puts in scratchC the address of a call's receiver, recv, an
// object, or leaves by guard unless it is known to be one. It uses scratchB.
func (c *compiler) receiverAddr(recv *ssa.Value, known bool, guard guardTo) {
	if recv.Op == ssa.OpBoxObject && c.isLazy(recv) {
		c.addrInto(recv.Args[1], scratchC)
		return
	}
	w := scratchC
	if remat(recv) {
		c.materialize(recv, w)
	} else {
		w = c.gpr(recv, w)
	}
	if !known {
		c.heapCmpTag(w, scratchB, c.enc.TagObject)
		guard.jump(amd64.CondNE)
	}
	c.objectAddr(scratchC, w)
}

// receiverArray is receiverAddr of a receiver that is to be an Array, which
// known says it is. It reports false for a primitive, which never is one: it
// has left then, whatever the call's value.
func (c *compiler) receiverArray(recv *ssa.Value, known bool, guard guardTo) bool {
	if recv.Shadow == nil && c.origin.At(recv) < 0 {
		c.a.Op(amd64.Test, regCtx, regCtx, true) // never 0
		guard.jump(amd64.CondNE)
		return false
	}
	c.receiverAddr(recv, known, guard)
	if !known {
		c.a.CmpMem8(scratchC, c.enc.ObjectClass, c.enc.ClassArray)
		guard.jump(amd64.CondNE)
	}
	return true
}

// pushGuards checks a call of Array.prototype.push may append as its fast
// path does (ssa.CallSite's Push): the receiver, recv, a dense array,
// extensible, its length writable, with room, of the first of the
// prototypes, which are as they were, with no elements. Leaves the array's
// address in scratchC. It uses every scratch register.
func (c *compiler) pushGuards(t *ssa.CallSite, recv *ssa.Value, known bool, guard, room guardTo) {
	if !c.receiverArray(recv, known, guard) {
		return
	}
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectFlags)
	want := c.enc.FlagExtensible | c.enc.FlagLengthWritable
	c.a.OpImm(amd64.And, scratchB, int32(want|c.enc.FlagSparse|c.enc.FlagShared), false)
	c.a.OpImm(amd64.Cmp, scratchB, int32(want), false)
	guard.jump(amd64.CondNE)
	c.loadProtoPlainAt(scratchB, scratchC, scratchA)
	c.cmpWord(scratchB, uint64(t.Protos[0].Object))
	guard.jump(amd64.CondNE)
	c.noElementsDep()
	// Room for every argument: past the length, below the ValueArray AllocCap.
	if t.Argc > 0 {
		c.a.LoadU32(scratchA, scratchC, c.enc.ArrLen)
		if t.Argc > 1 {
			c.a.OpImm(amd64.Add, scratchA, int32(t.Argc-1), true)
		}
		c.roomFor(room)
	}
}

// roomFor leaves by room unless the elements of the array at the address in
// scratchC have room for one at the index in scratchA. It leaves the
// elements' address in scratchB.
func (c *compiler) roomFor(room guardTo) {
	c.a.LoadU32(scratchB, scratchC, c.enc.ArrElems)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	room.jump(amd64.CondE)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem(scratchA, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap, false)
	room.jump(amd64.CondAE)
}

// appendCellAt is appendCell for a store at an index, in scratchA, that has
// been found to be the array's length. The length it writes is one more than
// the one the array has, loaded again, not one more than the index: they are
// the same number, but in a loop of a[a.length] = x the index is the length
// the last turn wrote, made a double, often passed on in the context's
// GoArgs, and made an integer again. With the new length made of it each
// turn waited for all of that of the turn before, 28 cycles an element on
// Zen 5, and with the length its own load it waits for the load alone. No
// answer tells the two apart: TestMirAppendsCountFromTheLength does.
func (c *compiler) appendCellAt() {
	c.a.LoadU32(scratchA, scratchC, c.enc.ArrLen)
	c.appendCell()
}

// appendCell makes the array at the address in scratchC, its length in
// scratchA and its elements' address in scratchB (roomFor), one longer, and
// leaves the address of its new last element, which holds nothing yet, in
// scratchA. It uses scratchB no more than it finds it.
func (c *compiler) appendCell() {
	c.a.OpImm(amd64.Add, scratchA, 1, false)
	c.a.Store32(scratchC, c.enc.ArrLen, scratchA)
	c.a.Store32(scratchC, c.enc.ArrArrayLen, scratchA)
	c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchA)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, -8)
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
// hole. An empty one goes to popEmpty, where pop answers undefined. It leaves
// the array's address in scratchC and uses every scratch register.
func (c *compiler) popGuards(t *ssa.CallSite, recv *ssa.Value, known bool, guard guardTo) {
	if !c.receiverArray(recv, known, guard) {
		return
	}
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectFlags)
	c.a.OpImm(amd64.And, scratchB, int32(c.enc.FlagLengthWritable|c.enc.FlagSparse|c.enc.FlagShared), false)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.FlagLengthWritable), false)
	guard.jump(amd64.CondNE)
	c.loadProtoPlainAt(scratchB, scratchC, scratchA)
	c.cmpWord(scratchB, uint64(t.Protos[0].Object))
	guard.jump(amd64.CondNE)
	// Empty, or its last element no hole.
	if !c.popEmptyUsed {
		c.popEmpty, c.popEmptyUsed = c.a.NewLabel(), true
	}
	c.a.LoadU32(scratchB, scratchC, c.enc.ArrLen)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, c.popEmpty)
	c.a.LoadU32(scratchA, scratchC, c.enc.ArrElems)
	c.refToPtr(scratchA, refA)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.LoadIdx(scratchB, scratchA, scratchB, 8, 0)
	c.cmpWord(scratchB, c.holeWord())
	guard.jump(amd64.CondE)
}

// pop pops a call of Array.prototype.pop's receiver's last element,
// checked (popGuards): the length one less, the element's 8-byte Value the
// call's result, kept (OpCallCell), its cell cleared to TagHole; an empty
// array's, which its checks send to popEmpty, is undefined, kept so too.
// It uses every scratch register.
func (c *compiler) pop(v *ssa.Value) {
	if c.enc.ValueSize != 8 {
		panic("mir: a value that is not 8 bytes")
	}
	if len(v.Calls()) != 1 {
		c.receiverAddr(v.Args[0], true, guardTo{})
	} // else popGuards left the array's address in scratchC
	c.a.LoadU32(scratchB, scratchC, c.enc.ArrLen)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store32(scratchC, c.enc.ArrLen, scratchB)
	c.a.Store32(scratchC, c.enc.ArrArrayLen, scratchB)
	c.a.LoadU32(scratchA, scratchC, c.enc.ArrElems)
	c.refToPtr(scratchA, refA)
	c.a.Store32(scratchA, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchB)
	c.a.LeaIdx(scratchA, scratchA, scratchB, 8, 0)
	at := c.keepDisp(v.Index)
	c.a.Load(scratchB, scratchA, 0)
	c.a.Store(c.kvr(), at, scratchB)
	c.storeImm(scratchA, 0, c.enc.Undefined, scratchC)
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
// checked (pushGuards), in their order: each 8-byte Value past the last
// element, the length one more (with StickyImmix element barrier); the last
// length is the call's result, kept (OpCallCell). It uses every scratch
// register, xScratch0 to xScratch2.
func (c *compiler) push(v *ssa.Value) {
	vs := int32(c.enc.ValueSize)
	recv, xs := v.Args[0], v.Args[2:]
	if vs != 8 {
		panic("mir: a value that is not 8 bytes")
	}
	at := c.keepDisp(v.Index)
	dropped := c.resultDropped(v)
	have := len(v.Calls()) == 1 // pushGuards left the array's address in scratchC
	if len(xs) == 0 {
		if !dropped {
			if !have {
				c.receiverAddr(recv, true, guardTo{})
			}
			c.a.LoadU32(scratchB, scratchC, c.enc.ArrLen)
			c.a.Cvtsi2sd(xScratch0, scratchB, true)
			c.a.StoreSD(c.kvr(), at, xScratch0)
		}
		return
	}
	if len(xs) > 1 {
		anyRef := false
		for _, x := range xs {
			if !c.plainStore(x) {
				anyRef = true
				break
			}
		}
		if !have {
			c.receiverAddr(recv, true, guardTo{})
		}
		c.a.LoadU32(scratchB, scratchC, c.enc.ArrLen)
		c.a.Lea32(scratchA, scratchB, int32(len(xs)))
		c.a.Store32(scratchC, c.enc.ArrLen, scratchA)
		c.a.Store32(scratchC, c.enc.ArrArrayLen, scratchA)
		if anyRef {
			c.a.Store(regCtx, abi.OffNumberTemps+8, scratchB)
			c.a.Store(regCtx, abi.OffNumberTemps+16, scratchA)
		} else if !dropped {
			c.a.Store(regCtx, abi.OffNumberTemps+16, scratchA)
		}
		c.a.LoadU32(scratchC, scratchC, c.enc.ArrElems)
		if anyRef {
			c.a.Lea(scratchA, scratchC, -c.enc.ValueArrayHdrSize/8)
			c.a.Store(regCtx, abi.OffNumberTemps, scratchA)
		}
		c.refToPtr(scratchC, refC)
		if anyRef {
			c.a.Load(scratchA, regCtx, abi.OffNumberTemps+16)
		}
		c.a.Store32(scratchC, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchA)
		c.a.LeaIdx(scratchC, scratchC, scratchB, 8, 0)
		c.a.Store(regCtx, abi.OffNumberTemps+24, scratchC)
		for k, x := range xs {
			w := scratchA
			if remat(x) && !c.held(x, v) {
				c.materialize(x, w)
			} else {
				w = c.gpr(x, w)
			}
			c.a.Load(scratchC, regCtx, abi.OffNumberTemps+24)
			c.a.Store(scratchC, int32(k)*8, w)
			if c.plainStore(x) {
				c.checkPlain(x, w)
			}
		}
		if !dropped {
			c.a.Load(scratchA, regCtx, abi.OffNumberTemps+16)
			c.a.Cvtsi2sd(xScratch2, scratchA, true)
			c.a.StoreSD(c.kvr(), at, xScratch2)
		}
		if anyRef {
			c.a.Load(scratchA, regCtx, abi.OffNumberTemps)
			c.heapElemRangeBarrier(refA, abi.OffNumberTemps+8, abi.OffNumberTemps+16)
		}
		return
	}
	for k, x := range xs {
		// A value made in more registers than one is made first, kept in
		// xScratch0; it uses neither scratchC nor xScratch2.
		boxed := remat(x) && !c.held(x, v)
		early := c.isLazy(x) && x.Op == ssa.OpToInt32 || boxed && x.Op == ssa.OpBoxBool
		if have && len(xs) == 1 && !early && !boxed {
			// pushGuards -> roomFor left scratchC=arrPtr, scratchA=oldLen, scratchB=elemsPtr.
			c.a.OpImm(amd64.Add, scratchA, 1, false)
			c.a.Store32(scratchC, c.enc.ArrLen, scratchA)
			c.a.Store32(scratchC, c.enc.ArrArrayLen, scratchA)
			c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchA)
			result := !dropped
			if result {
				c.a.Cvtsi2sd(xScratch2, scratchA, true)
			}
			c.a.MovRR(scratchC, scratchB)     // elemsPtr for StoreIdx & appendBarrier
			c.a.Lea32(scratchB, scratchA, -1) // oldLen for StoreIdx & appendBarrier
			w := c.gpr(x, scratchA)
			c.a.StoreIdx(scratchC, scratchB, 8, 0, w)
			if result {
				c.a.StoreSD(c.kvr(), at, xScratch2)
			}
			if c.plainStore(x) {
				c.checkPlain(x, w)
			} else {
				c.appendBarrier(w)
			}
			return
		}
		if early {
			c.materialize(x, scratchA)
			c.a.MovQToX(xScratch0, scratchA)
		}
		if !have {
			c.receiverAddr(recv, true, guardTo{})
		}
		have = false
		// The array, checked: its length grown, then the element stored.
		c.a.LoadU32(scratchB, scratchC, c.enc.ArrLen)
		c.a.Lea32(scratchA, scratchB, 1)
		c.a.Store32(scratchC, c.enc.ArrLen, scratchA)
		c.a.Store32(scratchC, c.enc.ArrArrayLen, scratchA)
		c.a.LoadU32(scratchC, scratchC, c.enc.ArrElems)
		c.refToPtr(scratchC, refC)
		c.a.Store32(scratchC, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchA)
		result := k == len(xs)-1 && !dropped
		if result {
			c.a.Cvtsi2sd(xScratch2, scratchA, true)
		}
		w := scratchA
		switch {
		case early:
			c.a.MovQFromX(w, xScratch0)
		case boxed:
			c.materialize(x, w)
		default:
			w = c.gpr(x, w)
		}
		c.a.StoreIdx(scratchC, scratchB, 8, 0, w)
		if result {
			// Only now: the value may be read from the call's own cell.
			c.a.StoreSD(c.kvr(), at, xScratch2)
		}
		if c.plainStore(x) {
			c.checkPlain(x, w)
		} else {
			c.appendBarrier(w)
		}
	}
}

// appendBarrier is heapElemBarrier after the word w was stored at the index
// in scratchB of the elements whose address is in scratchC. It uses every
// scratch register, w last where it is one.
func (c *compiler) appendBarrier(w amd64.Reg) {
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	if w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.a.ShiftImm(amd64.Shr, scratchA, 48, true)
	c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.HeapRefPrefix), false)
	c.a.Jcc(amd64.CondNE, done)
	c.a.LoadU8(scratchA, scratchC, -c.enc.ValueArrayHdrSize+c.enc.HeaderFlags)
	c.a.TestImm(scratchA, int32(c.enc.FlagCarded), false)
	c.a.Jcc(amd64.CondE, uncarded)
	// Carded: nothing to do only if young (ColorMask == 0).
	c.a.TestImm(scratchA, 3, false)
	c.a.Jcc(amd64.CondE, done)
	c.a.Lea(scratchA, scratchC, -c.enc.ValueArrayHdrSize)
	c.ptrToRef(scratchA, scratchA)
	c.a.MovRR(scratchC, scratchB)
	c.heapElemBarrierCall()
	c.a.Jmp(done)
	c.a.Bind(uncarded)
	c.a.TestImm(scratchA, int32(c.enc.FlagLogged), false)
	c.a.Jcc(amd64.CondNE, done)
	c.a.OpImm(amd64.Sub, scratchC, c.enc.ValueArrayHdrSize, true)
	c.ptrToRef(scratchC, scratchC)
	c.heapRememberObj()
	c.a.Bind(done)
}

// forwardArgs writes a forwarding call's arguments (ssa.CallSite's
// Forward), the array's it spreads or the frame's own -- its context's Argc
// of them, no more than abi.MaxGoArgs, in its Args -- to the callee's frame
// at locals: each of its parameters the argument, or undefined past them;
// and, where the callee reads its arguments past its parameters
// (FrameArgs), all of them and their count to its context, calleeCtx, as
// V8's CallForwardVarargs copies its caller's arguments. Plain stores, as a
// call writes its arguments, the collector marking or not: what they copy,
// the caller's context holds for as long as the callee runs, the records
// and frames below keeping it alive. It uses R9, RBX, R12, R13, scratchA
// and scratchC (keeping callLink/scratchB intact).
func (c *compiler) forwardArgs(t *ssa.CallSite, locals, calleeCtx amd64.Reg) {
	const stride, n, w, x = amd64.R9, amd64.RBX, amd64.R12, amd64.R13
	vs := int32(c.enc.ValueSize)
	c.givenArgs(t, n, stride)
	if t.FrameArgs {
		c.frameArgsCopy(calleeCtx, n, stride, w, x)
		c.givenArgs(t, n, stride)
	}
	for i := 0; i < t.Params && i < t.LocalCount; i++ {
		at := int32(i) * vs
		undef, next := c.a.NewLabel(), c.a.NewLabel()
		if i < abi.MaxGoArgs {
			c.a.OpImm(amd64.Cmp, n, int32(i), true)
			c.a.Jcc(amd64.CondBE, undef)
			c.a.Load(w, scratchA, 0)
			c.a.Store(locals, at, w)
			c.a.Op(amd64.Add, scratchA, stride, true)
			c.a.Jmp(next)
		}
		c.a.Bind(undef)
		c.storeImm(locals, at, c.enc.Undefined, w)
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

// ownArgs loads into n how many arguments the level's call gave it, into
// scratchA where the first of them is, and into stride the byte stride
// between consecutive elements (8 for a native callee's []Value argument
// area past its registers, 16 for a Go-entered level's InWords.RootArgs
// [MaxGoArgs]abi.GoArg where Value sits at offset 0).
func (c *compiler) ownArgs(n, stride amd64.Reg) {
	if c.header[abi.LevelArgc] < 0 {
		c.a.Load(scratchA, regCtx, abi.OffIn)
		c.a.Load(n, scratchA, abi.OffInRootArgc)
		c.a.Lea(scratchA, scratchA, abi.OffInRootArgs)
		c.movImm(stride, uint64(goArgSize))
		return
	}
	entered, have := c.a.NewLabel(), c.a.NewLabel()
	c.calledNatively()
	c.a.Jcc(amd64.CondNE, entered)
	c.a.Load(n, c.kvr(), c.hvo(abi.LevelArgc))
	c.a.Lea(scratchA, regLocals, int32(c.callRegs())*c.enc.ValueSize)
	c.movImm(stride, uint64(c.enc.ValueSize))
	c.a.Jmp(have)
	c.a.Bind(entered)
	c.a.Load(scratchA, regCtx, abi.OffIn)
	c.a.Load(n, scratchA, abi.OffInRootArgc)
	c.a.Lea(scratchA, scratchA, abi.OffInRootArgs)
	c.movImm(stride, uint64(goArgSize))
	c.a.Bind(have)
}

// frameArgsCopy gives the callee's context, calleeCtx, the frame's
// arguments, n of them from scratchA on with byte stride in stride
// (ownArgs), and their count: each 8-byte Value written into GoArg.Num with
// GoArg.Ref cleared. It uses w, x, scratchA and scratchC.
func (c *compiler) frameArgsCopy(calleeCtx, n, stride, w, x amd64.Reg) {
	c.a.Store(calleeCtx, abi.OffArgc, n)
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Lea(scratchC, calleeCtx, abi.OffArgs)
	c.a.MovRR(w, n)
	c.a.Bind(loop)
	c.a.Op(amd64.Test, w, w, true)
	c.a.Jcc(amd64.CondE, done)
	c.a.Load(x, scratchA, 0)
	c.a.Store(scratchC, goArgNum, x)
	c.a.Op(amd64.Add, scratchA, stride, true)
	c.a.OpImm(amd64.Add, scratchC, goArgSize, true)
	c.a.OpImm(amd64.Sub, w, 1, true)
	c.a.Jmp(loop)
	c.a.Bind(done)
}

// viaGuards checks a call through Function.prototype.call, whose callee was
// found to be it, calls its function: the receiver, recv, is that one. It
// uses every scratch register.
func (c *compiler) viaGuards(t *ssa.CallSite, recv *ssa.Value, guard guardTo) {
	if recv.Shadow == nil && c.origin.At(recv) < 0 {
		// A primitive, never the function.
		c.a.Op(amd64.Test, regCtx, regCtx, true)
		guard.jump(amd64.CondNE)
		return
	}
	w := scratchC
	if remat(recv) {
		c.materialize(recv, w)
	} else {
		w = c.gpr(recv, w)
	}
	c.cmpWord(w, c.enc.TagObject|uint64(uint32(t.Callee)))
	guard.jump(amd64.CondNE)
	c.movImm(scratchC, uint64(uint32(t.Callee)))
}

// arrayLiteral makes an array literal's array: the pool's next, whose room
// holds the elements, the call's operands (arrayElements). It is kept in
// the call's keep cell only once every operand is read: an operand may be
// read from that very cell, where the literal kept the array it made before
// -- v = [v] in a loop.
func (c *compiler) arrayLiteral(v *ssa.Value, site *ssa.CallSite, loaded bool) {
	vs := int32(c.enc.ValueSize)
	if vs != 8 {
		panic("mir: a value that is not 8 bytes")
	}
	at := c.keepDisp(v.Index)
	if !loaded {
		c.movImm(scratchA, uint64(site.Pool))
		c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	}
	c.poolPop()
	c.a.Store(regCtx, abi.OffNumberTemps, scratchC) // objRef
	c.arrayElements(v, site)
	c.a.LoadU32(scratchA, regCtx, abi.OffNumberTemps)
	c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
	c.a.Store(c.kvr(), at, scratchA)
	c.setG(v, scratchA)
}

// arrayElements writes an array literal's elements, the call's operands,
// into the array whose Object Ref sits at OffNumberTemps, runs a single
// StickyImmix range barrier if any operand may hold a heap Ref, and sets
// ArrayHeader.Length and ValueArrayHeader.InitLen.
func (c *compiler) arrayElements(v *ssa.Value, site *ssa.CallSite) {
	vs := int32(c.enc.ValueSize)
	args := v.Args
	if !site.Literal {
		args = v.Args[len(v.Args)-site.Argc:]
	}
	needBarrier := false
	for _, x := range args {
		if !holeConst(x) && !c.plainStore(x) {
			needBarrier = true
			break
		}
	}
	// Resolve objPtr, commit length, and resolve elemsPtr once before the loop.
	c.a.LoadU32(scratchC, regCtx, abi.OffNumberTemps)
	c.refToPtr(scratchC, refC)
	c.movImm(scratchA, uint64(len(args)))
	c.a.Store32(scratchC, c.enc.ArrLen, scratchA)
	c.a.Store32(scratchC, c.enc.ArrArrayLen, scratchA)
	if len(args) == 0 {
		return
	}
	c.a.LoadU32(scratchB, scratchC, c.enc.ArrElems)
	if needBarrier {
		c.a.Lea(scratchC, scratchB, -c.enc.ValueArrayHdrSize/8)
		c.a.Store(regCtx, abi.OffNumberTemps+16, scratchC) // storeRef
	}
	c.refToPtr(scratchB, refB)
	c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchA)
	c.a.Store(regCtx, abi.OffNumberTemps+8, scratchB) // elemsPtr
	for i, x := range args {
		var w amd64.Reg
		if holeConst(x) {
			// Array holes are represented in SSA by OpConst(ir.Uninitialized)
			// but stored in engine-heap ValueArrays as TagHole.
			c.movImm(scratchA, c.holeWord())
			w = scratchA
		} else if remat(x) {
			c.materialize(x, scratchA)
			w = scratchA
		} else {
			w = c.gpr(x, scratchA)
		}
		c.a.Load(scratchB, regCtx, abi.OffNumberTemps+8)
		c.a.Store(scratchB, int32(i)*vs, w)
		if !needBarrier {
			c.checkPlain(x, w)
		}
	}
	if needBarrier {
		c.a.Load(scratchA, regCtx, abi.OffNumberTemps+16)
		c.heapElemRangeBarrierConst(refA, len(args))
	}
}

// poolPop pops the last object Ref (uint32) from the pool in scratchA (its
// count, > 0, in scratchB) into scratchC and clears its slot in pool.Refs.
func (c *compiler) poolPop() {
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Store(scratchA, abi.OffPoolCount, scratchB)
	c.a.LeaIdx(scratchB, scratchA, scratchB, 4, abi.OffPoolRefs)
	c.a.LoadU32(scratchC, scratchB, 0)
	c.a.Op(amd64.Xor, scratchA, scratchA, false)
	c.a.Store32(scratchB, 0, scratchA)
}

// poolTake has a call's result be its pool's last object Ref, its slot
// cleared, boxed as TagObject in the keep cell (OpCallCell).
func (c *compiler) poolTake(v *ssa.Value, site *ssa.CallSite) {
	c.movImm(scratchA, uint64(site.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.poolTakeLoaded(v, site)
}

// poolTakeLoaded is poolTake when scratchA already holds site.Pool and
// scratchB its positive count. Leaves the popped Object Ref in scratchC.
func (c *compiler) poolTakeLoaded(v *ssa.Value, site *ssa.CallSite) {
	c.poolPop()
	at := c.keepDisp(v.Index)
	c.a.MovRR32(scratchA, scratchC)
	c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
	c.a.Store(c.kvr(), at, scratchA)
	c.setG(v, scratchA)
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
		c.addColdFunc(func() {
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
		c.addColdFunc(func() {
			c.a.Bind(grow)
			// 1 plus n: an n of 0, which a room past abi.PoolSmallRoom
			// is too large for, is asked for too.
			c.a.OpImm(amd64.Add, scratchA, 1, true)
			c.a.Store(scratchB, abi.OffPoolWant, scratchA)
			c.storeImm(regCtx, abi.OffGoArgs+goArgRef, uint64(pool), scratchA)
			c.a.StoreImm(regCtx, abi.OffGoArgs+goArgNum, 0)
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
	c.a.LoadU32(scratchC, c.kvr(), c.keepDisp(v.Index))
	c.refToPtr(scratchC, refC)
	c.a.Store32(scratchC, c.enc.ArrLen, scratchB)
	c.a.Store32(scratchC, c.enc.ArrArrayLen, scratchB)
	c.a.LoadU32(scratchA, scratchC, c.enc.ArrElems)
	c.refToPtr(scratchA, refA)
	c.a.Store32(scratchA, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchB)
}

// constructRoot finds the pool that t, a construction checked by its
// function's code, takes its object from, and gives the pool's next object
// the layout that the objects of the function it met (LevelCallCallee) start
// from: its root's (abi.Encoding's FuncCtorRoot), if it has one, of the
// prototype its own property holds now. The root says which of the site's
// Rooms the pool is (ShapePoolRoom): of blank objects with the room its own
// come to need, whichever of the code's closures it is of. The pool's
// address is left in the context (CallPool) for the call's frame, or for Go
// to fill it. A call that is not made after all leaves the object with the
// layout, which the next writes over, or a collection, which empties the
// pool, forgets. It uses every scratch register.
func (c *compiler) constructRoot(t *ssa.CallSite, guard guardTo) {
	c.a.LoadU32(scratchC, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.refToPtr(scratchC, refC)
	c.heapObjPropsLen(scratchB, scratchC, scratchA)
	c.a.OpImm(amd64.Cmp, scratchB, int32(t.ProtoIndex), true)
	guard.jump(amd64.CondBE)
	c.a.LoadU32(scratchB, scratchC, c.enc.HeaderAux32)
	c.heapShapeOf(scratchB, scratchA)
	guard.jump(amd64.CondE)
	c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
	c.a.LoadU32(scratchB, scratchB, int32(t.ProtoIndex)*c.enc.KeySize+c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchB, int32(t.ProtoKey), false)
	guard.jump(amd64.CondNE)
	c.heapObjPropsPtr(scratchB, scratchC)
	c.a.Load(scratchB, scratchB, int32(t.ProtoIndex)*c.enc.ValueSize)
	c.heapExternDataAt(scratchC, scratchC, c.enc.FuncExtern)
	c.a.Load(scratchC, scratchC, c.enc.FuncCtorRoot)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	guard.jump(amd64.CondE)
	c.a.LoadU32(scratchA, scratchC, c.enc.ShapeProto)
	c.a.OpMem(amd64.Or, scratchA, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	guard.jump(amd64.CondNE)
	c.a.LoadU8(scratchB, scratchC, c.enc.ShapePoolRoom)
	c.movImm(scratchA, uint64(t.Rooms))
	c.a.LoadIdx(scratchA, scratchA, scratchB, 8, 0)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	guard.jump(amd64.CondE)
	c.a.Store(regCtx, abi.OffCallPool, scratchA)
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.refillOnEmpty(0, guard)
	c.a.LoadU32(scratchC, scratchC, c.enc.ShapeRecordID)
	c.a.ShiftImm(amd64.Shl, scratchB, 2, true)
	c.a.Op(amd64.Add, scratchA, scratchB, true)
	c.a.LoadU32(scratchA, scratchA, abi.OffPoolRefs-4)
	if verifyPools {
		// One taken already is no object to write to.
		held := c.a.NewLabel()
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		c.a.Jcc(amd64.CondNE, held)
		c.a.Ud2()
		c.a.Bind(held)
	}
	c.refToPtr(scratchA, refA)
	c.a.Store32(scratchA, c.enc.HeaderAux32, scratchC)
	c.heapLayoutBarrier(false)
}

// sitePoolTop has obj be the receiver of construction t: the last object of
// its pool, which has one (constructGuards), its cell cleared; undefined
// where the constructor's super() makes the object (ssa.CallSite's Unmade),
// and the pool holds none. It uses top and tmp.
func (c *compiler) sitePoolTop(t *ssa.CallSite, top, obj, tmp amd64.Reg) {
	if t.Unmade {
		c.movImm(obj, c.enc.Undefined)
		return
	}
	c.sitePool(t, tmp)
	c.a.Load(top, tmp, abi.OffPoolCount)
	c.a.OpImm(amd64.Sub, top, 1, true)
	c.a.Store(tmp, abi.OffPoolCount, top)
	c.a.ShiftImm(amd64.Shl, top, 2, true)
	c.a.Op(amd64.Add, top, tmp, true)
	c.a.LoadU32(obj, top, abi.OffPoolRefs)
	c.a.StoreImm32(top, abi.OffPoolRefs, 0)
	c.a.OpMem(amd64.Or, obj, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
}

// sitePool puts in dst the address of the pool that t, a construction whose
// checks were made (constructGuards), takes its object from.
func (c *compiler) sitePool(t *ssa.CallSite, dst amd64.Reg) {
	if t.ByCode != 0 {
		c.a.Load(dst, regCtx, abi.OffCallPool)
		return
	}
	c.movImm(dst, uint64(t.Pool))
}

// constructGuards checks a construction can take its receiver from its
// pool (abi.ObjectPool): the pool has one, and the function, whose Ref
// is in scratchC, has the prototype the pool's were made with still, its
// own property where it was. One that makes no object (ssa.CallSite's
// Unmade) has nothing to check. It uses every scratch register.
//
// A construction checked by its function's code (ssa.CallSite's ByCode) has
// its object from one of the runtime's pools (constructRoot).
func (c *compiler) constructGuards(t *ssa.CallSite, guard guardTo) {
	if t.Unmade {
		return
	}
	if t.ByCode != 0 {
		c.constructRoot(t, guard)
		return
	}
	c.movImm(scratchA, uint64(t.Pool))
	c.a.Load(scratchB, scratchA, abi.OffPoolCount)
	c.refillOnEmpty(t.Pool, guard)
	if t.Alloc {
		// A built-in's, whose prototype the realm fixed.
		return
	}
	c.refToPtr(scratchC, refC)
	known := c.a.NewLabel()
	if t.ProtoShape != 0 {
		// Of the layout it was compiled for, which has the key there; one that
		// was given a property since is asked.
		c.a.CmpMem32Imm(scratchC, c.enc.HeaderAux32, int32(t.ProtoShape))
		c.a.Jcc(amd64.CondE, known)
	}
	c.heapObjPropsLen(scratchB, scratchC, scratchA)
	c.a.OpImm(amd64.Cmp, scratchB, int32(t.ProtoIndex), true)
	guard.jump(amd64.CondBE)
	c.a.LoadU32(scratchB, scratchC, c.enc.HeaderAux32)
	c.a.Load(scratchA, regCtx, abi.OffShapeTable)
	c.a.LoadIdx(scratchB, scratchA, scratchB, 8, 0)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	guard.jump(amd64.CondE)
	c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
	c.a.LoadU32(scratchB, scratchB, int32(t.ProtoIndex)*c.enc.KeySize+c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchB, int32(t.ProtoKey), false)
	guard.jump(amd64.CondNE)
	c.a.Bind(known)
	c.heapObjPropsPtr(scratchB, scratchC)
	c.a.Load(scratchC, scratchB, int32(t.ProtoIndex)*c.enc.ValueSize)
	c.movImm(scratchA, uint64(t.Pool))
	c.a.LoadU32(scratchB, scratchA, abi.OffPoolProtoRef)
	c.a.OpMem(amd64.Or, scratchB, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
	c.a.Op(amd64.Cmp, scratchC, scratchB, true)
	guard.jump(amd64.CondNE)
}

// directOperand writes an operand of call v to its callee's window or
// frame, or to the context.
func (c *compiler) directOperand(v, x *ssa.Value, base amd64.Reg, disp int32) {
	var w amd64.Reg
	if remat(x) && !c.held(x, v) {
		c.materialize(x, scratchA)
		w = scratchA
	} else {
		w = c.gpr(x, scratchA)
	}
	c.a.Store(base, disp, w)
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
		c.storeImm(locals, int32(i)*vs, c.enc.Undefined, a)
	}
	switch {
	case t.Pool != 0 || t.Super:
		// A construction's or super()'s receiver is written by callSetupSite / windowSuper.
	case t.ArrowThis:
		c.a.Load(b, regCtx, abi.OffCallThis)
		c.a.Load(a, b, 0)
		c.a.Store(locals, vs, a)
	case t.Method:
	case t.Global != 0:
		c.storeImm(locals, vs, c.enc.TagObject|uint64(uint32(t.Global)), a)
	default:
		c.storeImm(locals, vs, c.enc.Undefined, a)
	}
}

// windowAccessor writes a getter or setter's window at scratchC.
// Where fn says the callee reads it, register 0 gets the function
// found by the guards or the accessor pair (FromPair). Register 1
// gets the receiver and a setter's register 2 its value.
func (c *compiler) windowAccessor(v *ssa.Value, site *ssa.CallSite, fn bool) {
	vs := int32(c.enc.ValueSize)
	if fn {
		if site.FromPair {
			c.a.LoadU32(scratchA, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.movImm(scratchB, c.enc.TagObject)
			c.a.Op(amd64.Or, scratchA, scratchB, true)
			c.a.Store(scratchC, 0, scratchA)
		} else {
			c.storeImm(scratchC, 0, c.enc.TagObject|uint64(uint32(site.Callee)), scratchA)
		}
	}
	c.directOperand(v, v.Args[0], scratchC, vs)
	if site.Argc == 1 {
		c.directOperand(v, v.Args[1], scratchC, 2*vs)
	}
}

// windowHighWater raises the VM's stack's high water past the n slots of
// a call's window, at the address in xScratch2, which the call wrote past
// the stack's top. It uses scratchA and scratchB.
func (c *compiler) windowHighWater(n int) {
	c.a.MovQFromX(scratchA, xScratch2)
	c.a.Load(scratchB, regCtx, abi.OffStackBase)
	c.a.Op(amd64.Sub, scratchA, scratchB, true)
	c.a.ShiftImm(amd64.Shr, scratchA, 3, true)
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

// plainWindow reports whether register code gives the callee a plain
// call's window: function, implicit receiver and positional arguments.
func plainWindow(t *ssa.CallSite) bool {
	return !t.Method && !t.ArrowThis && !t.Forward && !t.Super && t.Via == 0 && t.Accessor == ssa.AccessorNone
}

// windowReady reports whether the operands already fill the callee's
// window. A method has its receiver, and with every parameter supplied
// and no arguments to copy, setup needs no address of the window.
func windowReady(t *ssa.CallSite) bool {
	return t.Method && !t.ArrowThis && !t.Forward && !t.FrameArgs && t.Pool == 0 && !t.Super &&
		2+windowArgc(t) >= min(t.Params, t.LocalCount)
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
// runs (superFunction) in its register 0, the instance the construction
// made (abi.Context's Instance) in 1 -- the receiver of a base parent,
// whose context's This it is; a derived parent's instance, its this
// unbound -- and new.target handed on and that function in its context,
// ctx, as Go's super() gives them. It uses a and b.
func (c *compiler) windowSuper(t *ssa.CallSite, locals, ctx, a, b amd64.Reg) {
	vs := int32(c.enc.ValueSize)
	c.a.MovRR(ctx, regCtx)
	c.a.Load(a, c.ownBase(abi.LevelInstanceNum), c.ownDisp(abi.LevelInstanceNum, abi.OffInstance))
	c.a.Store(locals, vs, a)
	if t.Derived {
		c.a.Store(ctx, abi.OffInstance, a)
		c.storeImm(ctx, abi.OffThis, c.enc.Uninitialized, b)
	} else {
		c.a.Store(ctx, abi.OffThis, a)
	}
	c.superFunction(t, b)
	c.movImm(a, c.enc.TagObject)
	c.a.Op(amd64.Or, a, b, true)
	c.a.Store(locals, 0, a)
	c.a.Store(ctx, abi.OffFunction, b)
	if t.NewTarget {
		c.a.Load(a, c.ownBase(abi.LevelNewTarget), c.ownDisp(abi.LevelNewTarget, abi.OffNewTarget))
		c.a.Store(ctx, abi.OffNewTarget, a)
	}
}

// windowForward is windowSetup for register code's f.apply(x, arguments)
// (ssa.CallSite's Forward and Window), its callee's window at locals, its
// function and receiver written: its parameters the frame's arguments,
// undefined past them; and, for a callee that keeps its arguments
// (FrameArgs), all of them and their count in its context, ctx. An arrow's
// receiver is the this it captured. It uses RBX, R12, R13, scratchA,
// scratchB and scratchC.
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
		c.a.Load(a, b, 0)
		c.a.Store(locals, vs, a)
	}
}

// windowArgs gives a register callee that keeps its arguments
// (ssa.CallSite's FrameArgs) all of them and their count in its context,
// ctx, read from its window at locals, where the call wrote them -- a call
// through Function.prototype.call's past its receiver (windowArgc) -- as
// Go's call gives them. It uses a.
func (c *compiler) windowArgs(t *ssa.CallSite, locals, ctx, a amd64.Reg) {
	c.nextCtx(ctx)
	c.windowArgsTo(windowArgc(t), locals, ctx, a)
}

// windowArgsTo is windowArgs of argc arguments, the callee's context in
// ctx already.
func (c *compiler) windowArgsTo(argc int, locals, ctx, a amd64.Reg) {
	vs := int32(c.enc.ValueSize)
	c.storeImm(ctx, abi.OffArgc, uint64(argc), a)
	for i := range argc {
		at := abi.OffArgs + int32(i)*goArgSize
		c.a.Load(a, locals, int32(2+i)*vs)
		c.a.Store(ctx, at+goArgNum, a)
	}
}

// genWindowSetup is windowSetup for a generic call of register code
// (ssa.CallSite's Generic and Window), its callee's window at locals, its
// link in callLink. It leaves the callee's context in ctx; it uses a and b.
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
	c.a.LeaIdx(a, locals, scratchA, 8, 0)
	c.storeImm(a, 0, c.enc.Undefined, b)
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
		c.storeImm(locals, vs, c.enc.Undefined, a)
	}
	c.a.Jmp(done)
	c.a.Bind(arrow)
	c.a.Load(b, regCtx, abi.OffCallThis)
	c.a.Load(a, b, 0)
	c.a.Store(locals, vs, a)
	c.a.Bind(done)
}

// genWindowForward is windowForward for a generic call (ssa.CallSite's
// Generic) of register code's f.apply(x, arguments), its callee's window at
// locals, its function and receiver written, its link in callLink. It
// leaves the callee's context in ctx; it uses a, b, scratchA, scratchB and
// scratchC.
func (c *compiler) genWindowForward(site *ssa.CallSite, locals, ctx, a, b amd64.Reg) {
	vs := int32(c.enc.ValueSize)
	loop, undef, next, filled := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	// The arguments where they are (givenArgs): ctx counts those
	// left, scratchA walks them by stride R9, b the callee's
	// parameters left, a its window's, scratchC the Value (callClosure,
	// loaded after). Keeps callLink (scratchB) intact.
	const stride = amd64.R9
	c.givenArgs(site, ctx, stride)
	c.a.Load(b, callLink, c.enc.LinkParams)
	c.a.OpImm(amd64.Sub, b, 2, true)
	c.a.Lea(a, locals, 2*vs)
	c.a.Bind(loop)
	c.a.Op(amd64.Test, b, b, true)
	c.a.Jcc(amd64.CondLE, filled)
	c.a.Op(amd64.Test, ctx, ctx, true)
	c.a.Jcc(amd64.CondE, undef)
	c.a.Load(scratchC, scratchA, 0)
	c.a.Store(a, 0, scratchC)
	c.a.Op(amd64.Add, scratchA, stride, true)
	c.a.OpImm(amd64.Sub, ctx, 1, true)
	c.a.Jmp(next)
	c.a.Bind(undef)
	c.storeImm(a, 0, c.enc.Undefined, scratchC)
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
	c.a.Load(a, b, 0)
	c.a.Store(locals, vs, a)
	c.a.Bind(done)
}

// sameBits goes to guard unless v's operand is the 8-byte Value at the
// address its Const says, bit for bit (ssa.OpSameBits).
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
	c.a.CmpMem(w, scratchC, 0, true)
	guard.jump(amd64.CondNE)
}

// exitTo writes a frame state into the frame and returns with an exit
// record. A slot holding what was loaded from it at this entry is left as
// it is. Every other slot is a record (abi.Record): its value's word,
// boxes and constants recomputed from their operands. The stub writes no
// slot itself: the records are applied, by Go or natively, once every value
// is read, so the frame is as it was at entry while they are read.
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
	if then != nil && s.Inline != nil {
		// What it goes on at reads the function's own slots alone.
		panic(fmt.Errorf("%w: an exit inside an inlined callee that goes on natively", ErrLayout))
	}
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
			// Written once the records are applied (exitScalars).
			deferred = append(deferred, exitSlot{i, v})
			continue
		}
		if x := bigKept(v); x != nil {
			if then == nil {
				// Exiting to Go: defer 64-bit BigInt boxing to
				// jitRegApplyRecords so the exit never calls Go (which
				// would clear keepHeader's CodeKept and run without a
				// per-exit safepoint).
				w := c.gpr(x, scratchA)
				flag := uint64(abi.RecordBigI64)
				if x.Type == ssa.Uint64 {
					flag = abi.RecordBigU64
				}
				c.appendRecord(c.recSlot(i, false)|flag, w)
				continue
			}
			// A BigInt's box, made of the BigInt in its cell (bigRebox) --
			// a loop header's state names it before it is made there, and
			// one only states name is made nowhere else.
			w := c.bigRebox(v)
			c.appendRecord(c.recSlot(i, then != nil)|abi.RecordScalar, w)
			continue
		}
		var w amd64.Reg
		if remat(v) {
			c.materialize(v, scratchA)
			w = scratchA
		} else {
			w = c.gpr(v, scratchA)
		}
		// A record of the value's word, a reference's as a primitive's, as
		// every slot the exit writes is: where the value was read from may
		// hold another by now. The records are applied once all are made
		// (recordsTail, Go's jitRegApplyRecords), so no slot is read after
		// one has been written over -- V8's deoptimizer's translation into
		// output frames before it writes them.
		c.appendRecord(c.recSlot(i, then != nil)|abi.RecordScalar, w)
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
		inl = numberConst(uint64(at)<<16 | uint64(n))
		// Where the interpreter's frame has its operands, past every
		// register (recordsToGo), for an exit to Go.
		base, past := regStack, int32(0)
		if then == nil && (c.f.ParamsOnly || c.f.FrameArgs) && !c.f.GenEntry {
			base, past = regLocals, int32(c.f.FrameLocals+c.f.Scratch)
		}
		c.a.MovRR(scratchC, base)
		c.a.Load(scratchA, regCtx, abi.OffStackBase)
		c.a.Op(amd64.Sub, scratchC, scratchA, true)
		c.a.ShiftImm(amd64.Shr, scratchC, c.valueShift(), true)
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

// exitScalars writes the deferred 8-byte engine-heap slot values for an
// exit that goes on natively once its records are applied, then jumps to
// then: the translation comes first (recordsTail), and each deferred slot's
// value is read from registers, spill slots, constants, or unchanged slots
// and stored directly as one 8-byte NaN-boxed word.
func (c *compiler) exitScalars(scalars []exitSlot, then amd64.Label) {
	for _, sv := range scalars {
		i, v := sv.slot, sv.v
		var w amd64.Reg
		if remat(v) {
			c.materialize(v, scratchA)
			w = scratchA
		} else {
			w = c.gpr(v, scratchA)
		}
		base, disp := c.slotAddr(i, scratchC)
		c.a.Store(base, disp, w)
	}
	c.a.Jmp(then)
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
// kept header, a pointer of Go's through Go's write barrier while Go's
// collector marks (refStore); Valid, the window and the code noted, the
// context's Code marked as kept (abi.CodeKept); and back to the exit
// (abi.Context's ExitBack).
func (c *compiler) keepRoutine() {
	for w := abi.LevelWord(0); w < abi.NumLevelWords; w++ {
		if c.header[w] < 0 {
			continue
		}
		c.a.Load(scratchC, c.kvr(), c.hvo(w))
		if !w.GoRef() {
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
	c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
	c.storeImm(regCtx, abi.OffExitKind, abi.ExitTable, scratchA)
	c.a.Ret()
}

// appendRecord adds an abi.Record for slot, its Word word, which must not
// be scratchB or scratchC, which it uses.
func (c *compiler) appendRecord(slot uint64, word amd64.Reg) {
	c.recorded = true
	c.a.Load(scratchC, regCtx, abi.OffRecords)
	c.a.ShiftImm(amd64.Shl, scratchC, 5, true)
	c.a.Op(amd64.Add, scratchC, regCtx, true)
	c.a.Store(scratchC, abi.OffRecord+16, word)
	c.storeImm(scratchC, abi.OffRecord, slot, scratchB)
	c.a.Load(scratchC, regCtx, abi.OffRecords)
	c.a.OpImm(amd64.Add, scratchC, 1, true)
	c.a.Store(regCtx, abi.OffRecords, scratchC)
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
		c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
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

// recordsToGo, between an exit's records' reads and their writes, has an
// exit to Go (no TailReturn) write the operands where the interpreter's
// frame has them, past every register and the scratch slots: in a frame a
// native call entered with its parameters alone (ssa.Func's ParamsOnly)
// the code keeps them past those, and its records' reads are done. It
// moves the operands' register alone, not the context's Stack, which
// tells Go the frame's layout as it is (the VM's jitLevelCompact), as
// after an exit Go writes from its description. A generator's code, whose
// registers are its values, keeps its own.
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

// recordsTail applies an exit's records natively, as the VM's
// jitRegApplyRecords does in Go, and returns. Each record's Word is its
// slot's value, written plainly: the frame needs no barrier, of Go's
// collector or of the engine's, and no collection runs before they are
// written. A 64-bit BigInt's record is left for Go to make.
func (c *compiler) recordsTail() {
	ret, write, bigRec, nextWrite := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchA, regCtx, abi.OffRecords)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	c.a.Jcc(amd64.CondE, ret)
	c.a.MovQToX(xScratch2, scratchA)
	c.recordsToGo()
	c.storeImm(regCtx, abi.OffRecords, 0, scratchB)
	c.a.Op(amd64.Xor, scratchA, scratchA, false)
	c.a.Bind(write)
	c.a.MovQToX(xScratch1, scratchA)
	c.a.ShiftImm(amd64.Shl, scratchA, 5, true)
	c.a.Op(amd64.Add, scratchA, regCtx, true)
	c.a.Load(scratchC, scratchA, abi.OffRecord)
	c.movImm(scratchB, abi.RecordBigI64|abi.RecordBigU64)
	c.a.Op(amd64.Test, scratchC, scratchB, true)
	c.a.Jcc(amd64.CondNE, bigRec)
	c.movImm(scratchB, ^uint64(abi.RecordScalar))
	c.a.Op(amd64.And, scratchC, scratchB, true)
	c.sourceAddr()
	c.a.Load(scratchB, scratchA, abi.OffRecord+16)
	c.a.Store(scratchC, c.enc.NumOffset, scratchB)
	c.a.Jmp(nextWrite)
	c.a.Bind(bigRec)
	// Compact deferred 64-bit BigInt record into ctx.Record[rem] for Go
	// (jitRegApplyRecords) and initialize the slot to Undefined.
	c.a.Load(scratchB, scratchA, abi.OffRecord+16)
	c.a.Load(scratchA, regCtx, abi.OffRecords)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.Store(regCtx, abi.OffRecords, scratchA)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.ShiftImm(amd64.Shl, scratchA, 5, true)
	c.a.Op(amd64.Add, scratchA, regCtx, true)
	c.a.Store(scratchA, abi.OffRecord, scratchC)
	c.a.Store(scratchA, abi.OffRecord+16, scratchB)
	c.movImm(scratchB, ^uint64(abi.RecordBigI64|abi.RecordBigU64))
	c.a.Op(amd64.And, scratchC, scratchB, true)
	c.sourceAddr()
	c.movImm(scratchB, c.enc.Undefined)
	c.a.Store(scratchC, c.enc.NumOffset, scratchB)
	c.a.Bind(nextWrite)
	c.a.MovQFromX(scratchA, xScratch1)
	c.a.OpImm(amd64.Add, scratchA, 1, true)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	c.a.Jcc(amd64.CondB, write)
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
	c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
	c.a.Ret()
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
		if c.opts.PoisonSpills {
			for i := range min(c.keepBase()-c.core.spillBase(), poisonedSlots) {
				c.movImm(scratchA, SpillPoison(uint64(c.f.Self), i))
				c.a.Store(c.spillBase(), c.spillDisp(i), scratchA)
			}
		}
		if c.f.StartOnly && c.f.Params < c.f.InitLocals() && b == c.entryAt(0) {
			// The frame's locals past its parameters, undefined, which
			// native callers leave to the code (ssa.Func's StartOnly).
			vs := int32(c.enc.ValueSize)
			c.movImm(scratchA, c.enc.Undefined)
			for i := c.f.Params; i < c.f.InitLocals(); i++ {
				c.a.Store(regLocals, int32(i)*vs, scratchA)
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
		if v.ID < len(c.vpos) {
			c.safePos, c.safeAtBlock = c.vpos[v.ID], false
		}
		c.value(v, b)
		c.noteTold(v)
		if reg, slot, split := c.split(v); split {
			// Its slot, which the frame states read (core's split).
			if isFloat(v) {
				c.spillStoreSD(slot, amd64.XReg(reg))
			} else if isWideInt(v) {
				c.spillStoreWide(slot, amd64.Reg(reg))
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
	c.safePos, c.safeAtBlock = c.endPos(b), false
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
	// Where nothing of the edge follows the poll, the turn's one jump is the
	// poll's test, taken to the header, and past it the poll's: a jump each turn
	// does not make.
	last := to != next && (to_ < 0 || to_ == from_) && (toC2 < 0 || toC2 == fromC2)
	if to.LoopHeader && to.Backedge[idx] && toC2 >= 0 && toC2 == fromC2 {
		if c.c2BackEdge(toC2, to, last); last {
			return
		}
	} else if to.LoopHeader && to.Backedge[idx] && to_ >= 0 && to_ == from_ {
		// Round a loop that counts its budget in a register: no memory's
		// store and load on the turn's critical path. Run out, stored
		// back for the poll, which gives it a new one, read again.
		r := amd64.Reg(c.budgetReg(to_))
		poll := c.a.NewLabel()
		c.a.OpImm(amd64.Sub, r, 1, true)
		if last {
			header := c.labels[to.ID]
			c.a.Jcc(amd64.CondG, header)
			c.a.Jmp(poll)
			c.addCold(amd64Cold{kind: amd64ColdEdgePollBudget, l0: poll, l1: header, r: r, b: to})
			return
		}
		turned := c.a.NewLabel()
		c.a.Jcc(amd64.CondLE, poll)
		c.a.Bind(turned)
		c.addCold(amd64Cold{kind: amd64ColdEdgePollBudget, l0: poll, l1: turned, r: r, b: to})
	} else if to.LoopHeader && to.Backedge[idx] {
		poll := c.a.NewLabel()
		c.a.Load(scratchB, regCtx, abi.OffBackEdges)
		c.a.DecMem(scratchB, 0)
		if last {
			header := c.labels[to.ID]
			c.a.Jcc(amd64.CondG, header)
			c.a.Jmp(poll)
			c.addCold(amd64Cold{kind: amd64ColdEdgePoll, l0: poll, l1: header, b: to})
			return
		}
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
		if x := arg(0); c.isFused(x) {
			c.a.TestImm32(c.gpr(x.Args[0], scratchA), uint32(x.Args[1].Const.Bits))
			if ir.Operator(v.Aux&^ssa.CmpUnsigned) == ir.Ne {
				t = t.not()
			}
			c.jumpIf(t, amd64.CondE)
			break
		}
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
		c.cmpObject(arg(0), v.Const.Bits)
		c.jumpIf(t, amd64.CondE)
	case ssa.OpTailShallow:
		c.tailLevel(v)
		c.jumpIf(t, amd64.CondB)
	case ssa.OpCodeIs:
		c.codeIs(c.addr(arg(0), scratchC), v.Calls()[0], guardLabel(c, t.no))
		c.jumpIf(t, amd64.CondE)
	case ssa.OpLooseNullish:
		c.looseNullish(v, &t)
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
	if v.Known {
		c.setObjectOf(v, guard)
		return
	}
	p, ok := c.objectOf(v, -1, true, guard)
	if !ok {
		return
	}
	c.a.CmpMem8(p, c.enc.ObjectClass, c.enc.ClassArray)
	if v.Index == ssa.ArrayOfArguments && c.enc.ClassArguments != 0 {
		// Or an unmapped arguments object, whose elements are an array's.
		array := c.a.NewLabel()
		c.a.Jcc(amd64.CondE, array)
		c.a.CmpMem8(p, c.enc.ObjectClass, c.enc.ClassArguments)
		guard.jump(amd64.CondNE)
		c.a.TestMem8(p, c.enc.ObjectFlags, c.enc.FlagMapped)
		guard.jump(amd64.CondNE)
		c.a.Bind(array)
		c.setG(v, p)
		return
	}
	guard.jump(amd64.CondNE)
	c.setG(v, p)
}

// instanceOf answers whether its value has the object its second argument
// is among its prototypes (OpInstanceOf): false for a value not an object;
// otherwise along the chain from the object's own prototype, leaving to Go
// at a proxy. It uses every scratch register. Where a branch tests it (to,
// test), it jumps to to's labels. The prototypes are compared by their
// references, as the layouts and the object's value have them: a prototype's
// address is made only to go on from it. An object whose layout says no
// prototype ends the chain, or keeps it as its first property, or is a proxy,
// which has none (makeProxy): only there, out of line, are the three told
// apart.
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
	c.heapCmpTag(w, scratchB, c.enc.TagObject)
	c.a.Jcc(amd64.CondNE, no)
	c.objectAddr(scratchB, w)
	p := c.gpr(v.Args[1], scratchA)
	yes, have := c.a.NewLabel(), c.a.NewLabel()
	ended := c.a.NewLabel()
	c.addColdFunc(func() {
		c.a.Bind(ended)
		c.a.CmpMem8(scratchB, c.enc.ObjectClass, c.enc.ClassProxy)
		guard.jump(amd64.CondE)
		if c.enc.FlagPoly != 0 {
			c.a.TestMem8(scratchB, c.enc.ObjectFlags+1, c.enc.FlagPoly)
			c.a.Jcc(amd64.CondE, no)
			// Slot 0 holds the prototype, or null, whose low 32 bits are 0.
			c.heapObjPropsPtr(scratchC, scratchB)
			c.a.LoadU32(scratchC, scratchC, 0)
			c.a.Op(amd64.Test, scratchC, scratchC, false)
			c.a.Jcc(amd64.CondNE, have)
		}
		c.a.Jmp(no)
	})
	tmp := scratchA
	if p == tmp {
		tmp = scratchC
	}
	c.a.Bind(loop)
	c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
	c.heapShapeOf(scratchC, tmp)
	c.a.Jcc(amd64.CondE, ended)
	c.a.LoadU32(scratchC, scratchC, c.enc.ShapeProto)
	c.a.Bind(have)
	c.a.Op(amd64.Cmp, scratchC, p, false)
	c.a.Jcc(amd64.CondE, yes)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, ended)
	c.refToPtr(scratchB, refC)
	c.a.Jmp(loop)
	c.a.Bind(yes)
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
		c.heapCmpTag(w, scratchB, c.enc.TagString)
		c.jumpIf(it, amd64.CondE)
	case ir.TypeBoolean:
		if c.enc.True>>32 == c.enc.False>>32 {
			c.heapCmpTag(w, scratchA, c.enc.True)
			c.jumpIf(it, amd64.CondE)
		} else {
			is(c.enc.True)
			c.cmpWord(w, c.enc.False)
			c.jumpIf(it, amd64.CondE)
		}
	case ir.TypeSymbol:
		c.heapCmpTag(w, scratchB, c.enc.TagSymbol)
		c.jumpIf(it, amd64.CondE)
	case ir.TypeBigInt:
		c.cmpWord(w, c.enc.ShortBigBase)
		c.a.Jcc(amd64.CondAE, yes)
		c.heapCmpTag(w, scratchB, c.enc.TagHeapBigInt)
		c.jumpIf(it, amd64.CondE)
	case ir.TypeNone:
		c.jumpTo(it, no)
	case ir.TypeReceiver:
		c.heapCmpTag(w, scratchB, c.enc.TagObject)
		c.jumpIf(it, amd64.CondE)
	case ir.TypeUndefined, ir.TypeFunction, ir.TypeObject:
		if c.enc.CPU.BMI2 {
			c.a.Rorx(scratchA, w, 32)
		} else {
			c.a.MovRR(scratchA, w)
			c.a.ShiftImm(amd64.Shr, scratchA, 32, true)
		}
		switch v.Index {
		case ir.TypeUndefined:
			c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.Undefined>>32)), false)
			c.a.Jcc(amd64.CondE, yes)
		case ir.TypeObject:
			c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.Null>>32)), false)
			c.a.Jcc(amd64.CondE, yes)
		}
		c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.TagObject>>32)), false)
		c.a.Jcc(amd64.CondNE, no)
		if a.Shadow == nil && c.origin.At(a) < 0 {
			c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
		} else {
			c.objectAddr(scratchC, w)
			c.a.TestMem8(scratchC, c.enc.ObjectFlags, c.enc.FlagHTMLDDA)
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
// ssa.KeyIsAny any atom but an index's (ssa.OpKeyIs): its uint32 Ref looked
// for in the string's set, as keyedRead looks for it, the entry naming an
// atom and that one. A value that is no string, a string of none or of
// another atom, is false; so is any where the table is not the code's to
// read. A string with no entry, or one of none, is false too, but with
// Index's ssa.KeyIsFill, where Go fills the entry and answers
// (ssa.GoKeyFill), out of line. It uses every scratch register.
func (c *compiler) keyIs(v *ssa.Value, to *target) {
	t := c.tests(to, false)
	key := v.Args[0]
	if c.f.KeyAtoms == 0 || c.enc.ValueSize != 8 {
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
	c.heapExtractRef(scratchB, scratchA, scratchC, c.enc.TagString, t.no)
	c.keyAtomSet(scratchA, scratchB, scratchC)
	c.keyAtomFind(scratchA, scratchB, miss)
	c.a.CmpMem8(scratchA, abi.KeyAtomNone, 0)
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
		c.a.OpImm(amd64.Cmp, scratchC, int32(v.NameKey()), false)
		c.jumpIf(t, amd64.CondE)
	}
	c.setBool(v, to, t, 1)
}

// primitive guards that its operand is a number, a string, a boolean, null
// or undefined (OpPrimitive): below NumberLimit, TagString, or one of the
// primitive words; anything else exits. It uses scratchA and scratchB.
func (c *compiler) primitive(v *ssa.Value, guard guardTo) {
	ok := c.a.NewLabel()
	w := c.gpr(v.Args[0], scratchB)
	c.cmpWord(w, abi.NumberLimit)
	c.a.Jcc(amd64.CondB, ok)
	c.heapCmpTag(w, scratchA, c.enc.TagString)
	c.a.Jcc(amd64.CondE, ok)
	for _, word := range []uint64{c.enc.True, c.enc.False, c.enc.Null} {
		c.cmpWord(w, word)
		c.a.Jcc(amd64.CondE, ok)
	}
	c.cmpWord(w, c.enc.Undefined)
	guard.jump(amd64.CondNE)
	c.a.Bind(ok)
}

// objectOf finds the object v's operand is and puts its address in the
// register it returns: into's where that is one (>= 0), or scratchC. It exits
// to v's state where the operand is no object, and returns false where it
// never is one, having left the code there. A value known to be an object
// (ssa.Value's Known) has its tag checked already. It uses scratchA and
// scratchB. Where address is not set it checks alone.
//
// No Value has an object's tag and reference 0, so nothing looks for one: in
// the code of a heap that checks what is done to it objectAddr traps there.
func (c *compiler) objectOf(v *ssa.Value, into int, address bool, guard guardTo) (amd64.Reg, bool) {
	a := v.Args[0]
	if a.Shadow == nil && c.origin.At(a) < 0 {
		// A primitive is never an object.
		c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
		return 0, false
	}
	w := scratchA
	if v.Known && remat(a) {
		c.materialize(a, w)
	} else {
		w = c.gpr(a, scratchA)
	}
	if !v.Known && c.useFlags[v.ID]&knownTag == 0 {
		c.heapCmpTag(w, scratchB, c.enc.TagObject)
		guard.jump(amd64.CondNE)
	}
	dst := scratchC
	if into >= 0 {
		dst = amd64.Reg(into)
	}
	if !address {
		return dst, true
	}
	c.objectAddr(dst, w)
	return dst, true
}

// setObjectOf is setG of v, the object its operand is (objectOf).
func (c *compiler) setObjectOf(v *ssa.Value, guard guardTo) {
	into := -1
	if l, ok := c.loc(v); ok {
		into = l.reg
	}
	unread := c.unread(v)
	if p, ok := c.objectOf(v, into, !unread, guard); ok && !unread {
		c.setG(v, p)
	}
}

// reference finds the 32-bit engine-heap Ref a is, of the kind whose 32-bit
// upper tag is tag (TagObject, TagString, etc.), into scratchC, exiting to
// v's state when a is not one (none has reference 0: objectOf). It uses
// scratchA and scratchB.
func (c *compiler) reference(v, a *ssa.Value, tag uint64, guard guardTo) bool {
	if a.Shadow == nil && c.origin.At(a) < 0 {
		// A primitive is never a reference.
		c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
		return false
	}
	w := c.gpr(a, scratchA)
	c.heapCmpTag(w, scratchB, tag)
	guard.jump(amd64.CondNE)
	c.a.MovRR32(scratchC, w)
	c.checkRefSet(scratchC)
	return true
}

// sourceRef loads the low 32-bit engine-heap Ref of a into scratchC.
func (c *compiler) sourceRef(a *ssa.Value) {
	if remat(a) {
		c.materialize(a, scratchC)
		c.a.MovRR32(scratchC, scratchC)
		return
	}
	r := c.gpr(a, scratchC)
	c.a.MovRR32(scratchC, r)
}

// sourceAddr turns the slot in scratchC, a record's, into the address of
// its value (slotSource). It uses scratchB.
func (c *compiler) sourceAddr() {
	captured, stack, found := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.f.FrameLocals), false)
	c.a.Jcc(amd64.CondGE, captured)
	c.a.ShiftImm(amd64.Shl, scratchC, 3, true)
	c.a.Op(amd64.Add, scratchC, regLocals, true)
	c.a.Jmp(found)
	c.a.Bind(captured)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.f.Locals), false)
	c.a.Jcc(amd64.CondGE, stack)
	if t := c.f.ThisSlot; t >= 0 {
		notThis := c.a.NewLabel()
		c.a.OpImm(amd64.Cmp, scratchC, int32(t), false)
		c.a.Jcc(amd64.CondNE, notThis)
		c.a.Lea(scratchC, c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis))
		c.a.Jmp(found)
		c.a.Bind(notThis)
	}
	c.a.OpImm(amd64.Sub, scratchC, int32(c.f.FrameLocals), false)
	c.a.ShiftImm(amd64.Shl, scratchC, 2, true)
	c.a.Load(scratchB, c.kvr(), c.hvo(abi.LevelUpvalues))
	c.a.LoadU32Idx(scratchC, scratchB, scratchC, 0)
	c.refToPtr(scratchC, refC)
	c.a.LoadU32(scratchC, scratchC, c.enc.HeaderAux32)
	c.refToPtr(scratchC, refC)
	c.a.Jmp(found)
	c.a.Bind(stack)
	c.a.OpImm(amd64.Sub, scratchC, int32(c.f.Locals), false)
	c.a.ShiftImm(amd64.Shl, scratchC, 3, true)
	c.a.Op(amd64.Add, scratchC, regStack, true)
	c.a.Bind(found)
}

// propStore stores an 8-byte Value in a property, global binding, or upvalue
// cell using the engine-heap layout and StickyImmix barriers (amd64_heap.go).
func (c *compiler) propStore(v *ssa.Value, guard guardTo) {
	c.heapPropStore(v, guard)
}

// refStore stores a pointer of Go's in Go's memory while Go's collector
// marks, with Go's write barrier, which shades the pointer it overwrites
// and the one it writes, as V8's code calls its write barrier: the word's
// address in scratchA, the pointer in scratchC. No value goes through it:
// one names an object of the engine's heap, which has barriers of its own.
// Every allocatable register is saved across it, and none of the scratch
// ones. The stores share a routine (refStoring), which saves them and
// jumps to storeRef (abi.Encoding's StoreRef); a site is where it comes
// back to, which Go never refuses. A nil over a nil has nothing to write
// or to shade, and goes straight back, the registers unsaved. A pointer
// stored back where it already is goes through the barrier all the same
// (refStoringCall).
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
// A pointer stored over itself is not skipped. That a word holds a
// pointer says nothing of whether the collector has shaded it: what
// native code holds where the collector does not look, a register, is
// shaded by this store of it, into a word that holds it already too.
func (c *compiler) refStoringCall() {
	work := c.a.NewLabel()
	c.a.Load(scratchB, scratchA, 0)
	c.a.Op(amd64.Or, scratchB, scratchC, true)
	c.a.Jcc(amd64.CondNE, work)
	c.a.JmpMem(regCtx, abi.OffGoSite)
	c.a.Bind(work)
	// The frame's registers in the save area, not the context's Locals and
	// Stack, which an entry or an exit may hold for Go there meanwhile
	// (genFrame's).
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
	c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+size+goArgNum)
	c.a.Cvttsd2si(scratchA, xScratch0)
	c.a.Cvtsi2sd(xScratch1, scratchA, true)
	c.a.SSEOp(amd64.UcomiSD, xScratch1, xScratch0)
	fail.jump(amd64.CondNE)
	fail.jump(amd64.CondP)
	c.a.Load(scratchC, regCtx, abi.OffGoArgs+goArgNum) // its address (storeGoArgAddr)
	c.a.LoadU32(scratchB, scratchC, c.enc.ArrLen)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	hole := c.a.NewLabel()
	c.a.Jcc(amd64.CondB, hole)
	fail.jump(amd64.CondNE) // past it, or negative
	c.arrayGuards(scratchC, protos, fail)
	c.roomFor(fail)
	c.appendCellAt()
	store := c.a.NewLabel()
	c.a.Bind(store)
	c.a.LoadSD(xScratch0, regCtx, abi.OffGoArgs+2*size+goArgNum)
	c.boxF64(xScratch0, scratchB)
	c.a.Store(scratchA, 0, scratchB)
	c.storeImm(regCtx, abi.OffGoStatus, 0, scratchB)
	c.a.Load(scratchA, regCtx, abi.OffGoSite)
	c.a.JmpReg(scratchA)
	// A key below the length: a hole, which the number fills as V8's code
	// stores into a holey array's, where the array may take an append; any
	// other element Go writes. A number needs no barrier.
	c.a.Bind(hole)
	c.a.LoadU32(scratchB, scratchC, c.enc.ArrElems)
	c.refToPtr(scratchB, refB)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, 0)
	c.a.Load(scratchB, scratchA, 0)
	c.cmpWord(scratchB, c.holeWord())
	fail.jump(amd64.CondNE)
	c.arrayGuards(scratchC, protos, fail)
	c.a.Jmp(store)
	c.a.Bind(toGo)
	c.storeImm(regCtx, abi.OffGoOp, uint64(ssa.GoElemWrite), scratchA)
	// Keep cell 0's slot, which Go's write of the element reads nothing of.
	c.storeImm(regCtx, abi.OffGoKeep, c.keepSlot(0), scratchA)
	if !c.savingUsed {
		c.saving, c.savingUsed = c.a.NewLabel(), true
	}
	c.a.Jmp(c.saving)
}

// arrayGuards checks that the array at address p may take an element where it has none
// -- appended at its length, or stored into a hole -- as Go's jitStoreElem
// would store it: an Array, extensible, its length writable, its elements
// dense, and its prototypes the function's (ssa.Func's ArrayProtos), as
// they were. It uses scratchB.
func (c *compiler) arrayGuards(p amd64.Reg, protos [2]ssa.Holder, fail guardTo) {
	c.a.CmpMem8(p, c.enc.ObjectClass, c.enc.ClassArray)
	fail.jump(amd64.CondNE)
	c.a.LoadU8(scratchB, p, c.enc.ObjectFlags)
	want := c.enc.FlagExtensible | c.enc.FlagLengthWritable
	c.a.OpImm(amd64.And, scratchB, int32(want|c.enc.FlagSparse|c.enc.FlagShared), false)
	c.a.OpImm(amd64.Cmp, scratchB, int32(want), false)
	fail.jump(amd64.CondNE)
	c.loadProtoPlainAt(scratchB, p, scratchB)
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
	c.checkPlaced()
	c.askMap(&st.Safepoint, c.safePos, c.safeAtBlock)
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
	c.comesBack(&st.Safepoint, back)
	c.a.Jmp(c.calling)
	c.a.Bind(back)
	c.returned(BrokenSite(st))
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
	c.askSaves(&st.Safepoint, v, nil)
	saves := c.savesOf(v)
	for _, sv := range saves {
		if sv.float {
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		} else if sv.wide {
			c.spillStoreWide(sv.slot, amd64.Reg(sv.reg))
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
	df := c.goLiveFlags(st, target, direct)
	left := c.goLeave()
	c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
	if df&goLiveMap != 0 {
		c.a.Store(regCtx, abi.OffFrameMap, scratchC)
	}
	c.a.LeaLabel(scratchA, back)
	c.comesBack(&st.Safepoint, back)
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
			// Builtin): the window's function, its reference, compared
			// with it, and the same, to the routine that asks nothing of
			// the site (GoStubBuiltin), as V8's code guards a call's target
			// before it calls the builtin directly; any other, GoStubCall.
			other := c.a.NewLabel()
			c.a.Load(scratchA, regCtx, abi.OffStackTop)
			c.a.Load(scratchA, scratchA, 0)
			c.a.ShiftImm(amd64.Shl, scratchA, 3, true)
			c.a.AddMem(scratchA, regCtx, abi.OffStackBase)
			c.a.Load(scratchA, scratchA, 0)
			c.movImm(scratchC, c.enc.TagObject|uint64(uint32(b)))
			c.a.Op(amd64.Cmp, scratchA, scratchC, true)
			c.a.Jcc(amd64.CondNE, other)
			c.movImm(scratchB, c.enc.GoStubs[abi.GoStubBuiltin])
			c.a.Bind(other)
			c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
			c.a.LeaLabel(scratchA, back)
			c.comesBack(&st.Safepoint, back)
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
	c.returned(BrokenSite(st))
	c.goRestoreSaves(v, df, false)
	c.goBack(left)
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
// and, where the call went straight through Go's routine (goLiveDirect in
// flags), the frame's registers too, the call's map cleared where the site
// set it (goLiveMap): where the call goes on, refused false, and on
// the way of its refusal or its catch (amd64ColdGoRestore), refused true,
// which alone reads back what only the refusal reads (saved's cold).
func (c *compiler) goRestoreSaves(v *ssa.Value, flags uint8, refused bool) {
	if flags&goLiveMap != 0 {
		c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
	}
	if flags&goLiveDirect != 0 {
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
		case sv.wide:
			c.spillLoadWide(amd64.Reg(sv.reg), sv.slot)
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
	c.catches = append(c.catches, catchStub{call: v, state: s, label: l, keep: v.Index, reg: int(h.Reg), to: to})
	return l
}

// catchTo is k's continuation (catchStub): the frame written as an exit at
// its state writes it, its records applied natively (exitThen); what was
// thrown, in the call's keep cell, stored to the handler's register, a
// plain store, as the interpreter's regCatch gives it; and the code going
// on at the handler's
// entry, which reads the frame's registers, as Go's going on there after
// an exit would.
func (c *compiler) catchTo(k catchStub) {
	// Where the call is: what its state is made of lives there.
	c.safePos, c.safeAtBlock = c.vpos[k.call.ID], false
	defer func() { c.safePos = -1 }()
	c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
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
	c.a.Load(scratchB, c.kvr(), keep)
	base, disp := c.slotAddr(k.reg, scratchA)
	c.a.Store(base, disp, scratchB)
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
	c.askSaves(&st.Safepoint, v, nil)
	saves := c.savesOf(v)
	for _, sv := range saves {
		if sv.float {
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		} else if sv.wide {
			c.spillStoreWide(sv.slot, amd64.Reg(sv.reg))
		} else {
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
	left := c.goLeave()
	back, fail := c.a.NewLabel(), c.a.NewLabel()
	c.frameOut()
	c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
	c.a.LeaLabel(scratchA, back)
	c.comesBack(&st.Safepoint, back)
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
		case sv.wide:
			c.spillLoadWide(amd64.Reg(sv.reg), sv.slot)
		default:
			c.spillLoad(amd64.Reg(sv.reg), sv.slot)
		}
	}
}

// liveCall is the routine of goCallingLive's calls: the description, which
// is the call's map while it is under way (FrameMap), and where the call
// goes on (GoSite) in the context, Go called -- through
// target, CallGo or BigFast -- its return to the code's resumeLive -- the
// frame's registers read again -- and on to GoSite.
func (c *compiler) liveCall(target uint64) {
	resume := c.a.NewLabel()
	c.frameOut()
	c.a.Store(regCtx, abi.OffGoState, scratchC)
	c.a.Store(regCtx, abi.OffFrameMap, scratchC)
	c.a.Store(regCtx, abi.OffGoSite, scratchA)
	c.a.LeaLabel(scratchA, resume)
	c.a.Store(regCtx, abi.OffGoResume, scratchA)
	c.movImm(scratchA, target)
	c.a.JmpReg(scratchA)
	c.a.Bind(resume)
	c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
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
// each a slot, the register's word as it is, of which the collector reads
// those the call's map names (abi.SafepointMap) and no other -- and past
// them a link word, the frame's end as a
// slot of the stack, the stack's top raised past it for the call, as
// Maglev's code pushes a register snapshot around a runtime call from
// deferred code: nothing kept for it in the context, nothing in the frame.
// Go called (callGo), back here, the frame's registers read again, the top
// lowered to the link's, every register restored and its word cleared
// (clearWords); then on to GoSite. Go
// and a call the handlers make from it place what they run above the top,
// and Go finds the registers through the frame's end (abi.SnapshotWord).
func (c *compiler) savingCall(stub bool) {
	vs := c.enc.ValueSize
	c.frameOut()
	gprs, fprs := c.usedRegs(c.gprs, false), c.usedRegs(c.fprs, true)
	if stub && len(gprs)+len(fprs) <= 2*(abi.MaxGoArgs-2) {
		// Non-reentering routines (GoStubPow, GoStubMod, GoStubCharCode)
		// neither call JavaScript, refuse, nor touch ctx.GoArgs[0..MaxGoArgs-3],
		// so their saved registers fit there with no stack snapshot or
		// stackTop update (GoArgs[MaxGoArgs-2..MaxGoArgs-1] hold GoStubCharCode's args).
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
	for i, r := range gprs {
		c.a.Store(c.kvr(), at+int32(i)*vs+c.enc.NumOffset, amd64.Reg(r))
	}
	for i, r := range fprs {
		c.a.StoreSD(c.kvr(), at+int32(len(gprs)+i)*vs+c.enc.NumOffset, amd64.XReg(r))
	}
	// The registers saved, any allocatable one is free: t holds the link,
	// the frame's end, and the top past it.
	t := amd64.Reg(c.gprs[0])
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
	c.a.StoreImm(regCtx, abi.OffFrameMap, 0)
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
	c.clearWords(c.kvr(), at+c.enc.NumOffset, int(n))
	c.a.Load(scratchA, regCtx, abi.OffGoSite)
	c.a.JmpReg(scratchA)
}

// clearWords clears the n words from off of base, where a routine kept the
// code's registers (savingCall), once it has them back. It keeps them
// whatever they hold: a reference that died in its register since, or a
// BigInt's 64 bits, which may be those of one. Left there they would lie in
// the frame laid over them next, whose slots the collector reads unwritten
// ones and all (docs/engine-heap-design.md, "The value stack", S1 and S2).
// It uses scratchA.
func (c *compiler) clearWords(base amd64.Reg, off int32, n int) {
	x := amd64.XReg(c.fprs[0])
	c.a.MovQFromX(scratchA, x)
	c.a.Vec(amd64.Pxor, x, x)
	i := 0
	for ; i+2 <= n; i += 2 {
		c.a.StoreVec(base, off+int32(i)*8, x)
	}
	if i < n {
		c.a.StoreSD(base, off+int32(i)*8, x)
	}
	c.a.MovQToX(x, scratchA)
}

// stringPropAt leaves the place of the property v, an OpStringProp, found on the
// object at scratchA: to the load that follows it (pairedCell), or in v's
// register.
func (c *compiler) stringPropAt(v *ssa.Value) {
	c.heapObjPropsPtr(scratchA, scratchA)
	c.pairAt = int32(v.Index) * c.enc.ValueSize
	if !c.pairedCell(v) {
		c.a.OpImm(amd64.Add, scratchA, c.pairAt, true)
		c.setG(v, scratchA)
	}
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
		c.objectConst(scratchA, uint64(chain[len(chain)-1].Object))
		return
	}
	// Each object's layout, which says its prototype, the next or, for
	// the last where null is set, none (holder).
	for _, h := range chain {
		c.objectConst(scratchA, uint64(h.Object))
		if id := c.constShapeID(h.Shape); id != 0 {
			c.a.CmpMem32Imm(scratchA, c.enc.HeaderAux32, int32(id))
			guard.jump(amd64.CondNE)
		} else {
			c.movImm(scratchB, uint64(h.Shape))
			c.a.LoadU32(scratchB, scratchB, c.enc.ShapeRecordID)
			c.a.Op(amd64.Test, scratchB, scratchB, false)
			guard.jump(amd64.CondE)
			c.a.CmpMem(scratchB, scratchA, c.enc.HeaderAux32, false)
			guard.jump(amd64.CondNE)
		}
	}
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
		return c.holder(v, guard)
	}
	found := c.a.NewLabel()
	if v.Const.Bits != 0 {
		// Compute objPtr once into scratchA and reuse it for both the shape
		// guard and slot addressing.
		if c.useFlags[v.Args[0].ID]&directReceiver == 0 {
			c.addrInto(v.Args[0], scratchA)
		}
		// The shape the site knows, inline, unless an earlier operation
		// checked it (ssa.Value's Known); any other, out of line.
		if !v.Known {
			scan := c.a.NewLabel()
			if id := c.constShapeID(uintptr(v.Const.Bits)); id != 0 {
				c.a.CmpMem32Imm(scratchA, c.enc.HeaderAux32, int32(id))
				if !v.Megamorphic() {
					guard.jump(amd64.CondNE)
				} else {
					c.a.Jcc(amd64.CondNE, scan)
					gl, gf := encodeGuard(v, guard)
					c.addCold(amd64Cold{kind: amd64ColdPropScan, v: v, l0: scan, l1: found, l2: gl, flags: gf})
				}
			} else {
				c.movImm(scratchB, v.Const.Bits)
				c.a.LoadU32(scratchB, scratchB, c.enc.ShapeRecordID)
				c.a.Op(amd64.Test, scratchB, scratchB, false)
				if !v.Megamorphic() {
					guard.jump(amd64.CondE)
				} else {
					c.a.Jcc(amd64.CondE, scan)
				}
				c.a.CmpMem(scratchB, scratchA, c.enc.HeaderAux32, false)
				if !v.Megamorphic() {
					guard.jump(amd64.CondNE)
				} else {
					c.a.Jcc(amd64.CondNE, scan)
					gl, gf := encodeGuard(v, guard)
					c.addCold(amd64Cold{kind: amd64ColdPropScan, v: v, l0: scan, l1: found, l2: gl, flags: gf})
				}
			}
		}
		slot := !v.Megamorphic() && (v.Op == ssa.OpPropRead || v.Op == ssa.OpPropWrite) || c.pairedCell(v)
		if c.insideDep(uintptr(v.Const.Bits)) {
			// In the object, past ObjectHeader (ObjectRoom), whose shape says so.
			at := c.enc.ObjectRoom + int32(v.Index)*c.enc.ValueSize
			if slot {
				c.a.Bind(found)
				return at
			}
			c.a.Lea(scratchA, scratchA, at)
			c.a.Bind(found)
			return 0
		}
		c.heapObjPropsPtr(scratchA, scratchA)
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
	c.heapFuncDataAt(scratchB, c.addr(v.Args[0], scratchC), scratchA, guardLabel(c, other))
	c.a.CmpMem8(scratchB, c.enc.FuncOwnProps, 0)
	c.a.Jcc(amd64.CondNE, other)
	c.a.Load(scratchA, scratchB, c.enc.FuncName)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	guard.jump(amd64.CondE)
	c.a.Lea(scratchA, scratchB, c.enc.FuncName)
}

// scan searches an object's small table for the key a property operation
// names, as the VM's own small objects are searched, and goes to found
// with the address of its value in scratchA; the entry must be plain data,
// and writable for a write. A read searches a function's too, whose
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
	c.addrInto(v.Args[0], scratchA)
	c.a.CmpMem8(scratchA, c.enc.ObjectClass, c.enc.ClassObject)
	if v.Op == ssa.OpPropWrite {
		guard.jump(amd64.CondNE)
		if n := addsUnder(v); n != 0 && c.enc.Mega && v.Megamorphic() {
			// An addition, by its receiver's few properties: the
			// megamorphic cache's first, since the receiver's keys,
			// searched, have none of the name.
			table := c.a.NewLabel()
			c.a.CmpMem8(scratchA, c.enc.ObjectPropsLen, uint8(min(n, 255)))
			c.a.Jcc(amd64.CondAE, table)
			c.megaLook(v)
			c.a.Jcc(amd64.CondNE, found)
			c.a.Bind(table)
			c.addrInto(v.Args[0], scratchA)
		}
	} else {
		object := c.a.NewLabel()
		c.a.Jcc(amd64.CondE, object)
		c.a.CmpMem8(scratchA, c.enc.ObjectClass, c.enc.ClassFunction)
		guard.jump(amd64.CondNE)
		c.a.Bind(object)
	}
	// Its count of properties, where its header has it: more than are
	// searched, or 255 for one its property table has, is told below (large).
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjValn)
	c.a.OpImm(amd64.Cmp, scratchB, abi.MaxScan, false)
	large, counted := c.a.NewLabel(), c.a.NewLabel()
	c.a.Jcc(amd64.CondA, large)
	c.a.Bind(counted)
	if c.enc.Mega && mega == 0 && v.Megamorphic() {
		mega = c.a.NewLabel()
		gl, gf := encodeGuard(v, guard)
		c.addCold(amd64Cold{kind: amd64ColdHolderMega, v: v, l0: mega, l1: found, l2: gl, flags: gf})
	}
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	if mega != 0 && v.Megamorphic() {
		c.a.Jcc(amd64.CondE, mega)
	} else {
		guard.jump(amd64.CondE)
	}
	c.a.LoadU32(scratchA, scratchA, c.enc.HeaderAux32)
	c.a.Load(scratchC, regCtx, abi.OffShapeTable)
	c.a.LoadIdx(scratchA, scratchC, scratchA, 8, 0)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	guard.jump(amd64.CondE)
	if v.Op == ssa.OpPropWrite {
		// The first write to a protected method must break its chain.
		c.a.CmpMem8(scratchA, c.enc.ShapePristine, 0)
		guard.jump(amd64.CondNE)
	}
	c.a.Load(scratchA, scratchA, c.enc.ShapeKeys)
	mask, want := int32(c.enc.PropNotData), int32(0)
	if v.Op == ssa.OpPropWrite {
		mask, want = int32(c.enc.PropNotWritable), int32(c.enc.PropWritable)
	}
	loop, hit := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.LoadU32(scratchC, scratchA, c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchC, int32(v.NameKey()), false)
	c.a.Jcc(amd64.CondE, hit)
	c.a.OpImm(amd64.Add, scratchA, c.enc.KeySize, true)
	c.a.OpImm(amd64.Sub, scratchB, 1, true)
	c.a.Jcc(amd64.CondNE, loop)
	if mega != 0 && v.Megamorphic() {
		c.a.Jmp(mega)
	} else {
		guard.jump(amd64.CondE)
	}
	c.a.Bind(hit)
	c.a.LoadU8(scratchC, scratchA, c.enc.PropertyFlags)
	c.a.OpImm(amd64.And, scratchC, mask, false)
	c.a.OpImm(amd64.Cmp, scratchC, want, false)
	guard.jump(amd64.CondNE)
	// The value at the key's position: propsLen - remaining.
	c.addrInto(v.Args[0], scratchA)
	c.a.MovQToX(xScratch0, scratchB)
	c.heapObjPropsLen(scratchC, scratchA, scratchB)
	c.a.MovQFromX(scratchB, xScratch0)
	c.a.Op(amd64.Sub, scratchC, scratchB, true)
	c.heapObjPropsPtr(scratchA, scratchA)
	c.a.LeaIdx(scratchA, scratchA, scratchC, 8, 0)
	c.a.Jmp(found)

	c.a.Bind(large)
	// Too large to search: the megamorphic cache's (mega).
	tooLarge := func(cond amd64.Cond) {
		if mega != 0 {
			c.a.Jcc(cond, mega)
		} else {
			guard.jump(cond)
		}
	}
	c.a.OpImm(amd64.Cmp, scratchB, 255, false)
	tooLarge(amd64.CondNE)
	c.a.LoadU32(scratchC, scratchA, c.enc.ObjVals)
	c.refToPtr(scratchC, refC)
	c.a.LoadU32(scratchB, scratchC, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.OpImm(amd64.Cmp, scratchB, abi.MaxScan, false)
	tooLarge(amd64.CondA)
	c.a.Jmp(counted)
}

// mega looks the property v names up in the megamorphic cache
// (abi.MegaCache) for the receiver's shape, by the probe the code's sites
// share (megaProbe), and goes to found with the address of its value in
// scratchA, or fails: Go fills the entry at the exit.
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
	c.a.StoreImm(regCtx, abi.OffProbeKey, int32(v.NameKey()))
	c.a.StoreImm(regCtx, abi.OffProbeHash, int32(abi.MegaKeyHash(v.NameKey())))
	c.a.LeaLabel(scratchC, back)
	c.a.Store(regCtx, abi.OffProbeBack, scratchC)
	c.addrInto(v.Args[0], scratchA)
	c.a.Jmp(c.probe[write])
	c.a.Bind(back)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
}

// megaProbe is the probe of the megamorphic cache a function's sites share
// (mega), for a read or a write: the receiver's address in scratchA, the
// key and its hash's part in the context (ProbeKey, ProbeHash), it goes
// back (ProbeBack) with the address of the 8-byte Value in scratchA or 0.
// It uses every scratch register, xScratch0, xScratch1 and xScratch2.
func (c *compiler) megaProbe(write bool) {
	fail, hit, next := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	// The entry's first word in scratchB: the shape's number, as the header
	// has it, above the key. An object of no shape has 0, which no entry has.
	c.a.LoadU32(scratchC, scratchA, c.enc.HeaderAux32)
	c.a.MovRR(scratchB, scratchC)
	c.a.ShiftImm(amd64.Shl, scratchB, 32, true)
	c.a.OpMem(amd64.Or, scratchB, regCtx, abi.OffProbeKey, true)
	c.a.OpMem(amd64.Xor, scratchC, regCtx, abi.OffProbeHash, false)
	c.a.OpImm(amd64.And, scratchC, abi.MegaSets-1, false)
	c.a.ShiftImm(amd64.Shl, scratchC, abi.MegaSetShift, false)
	c.a.OpMem(amd64.Add, scratchC, regCtx, abi.OffMega, true)
	// The set's ways, in turn.
	c.a.CmpMem(scratchB, scratchC, abi.OffMegaKey, true)
	c.a.Jcc(amd64.CondNE, next)
	c.addColdFunc(func() {
		c.a.Bind(next)
		for range abi.MegaWays - 1 {
			c.a.OpImm(amd64.Add, scratchC, abi.MegaSize, true)
			c.a.CmpMem(scratchB, scratchC, abi.OffMegaKey, true)
			c.a.Jcc(amd64.CondE, hit)
		}
		c.a.Jmp(fail)
	})
	c.a.Bind(hit)
	c.a.LoadU32(scratchB, scratchC, abi.OffMegaIndex)
	if write {
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondNS, fail)
		// Absent+writable is a property addition (megaAdd).
		add := c.a.NewLabel()
		c.a.TestImm(scratchB, abi.MegaAbsent, false)
		c.a.Jcc(amd64.CondNE, add)
		c.addColdFunc(func() {
			c.a.Bind(add)
			c.megaAdd(fail)
		})
	} else {
		far := c.a.NewLabel()
		c.a.TestImm(scratchB, abi.MegaFar, false)
		c.a.Jcc(amd64.CondNE, far)
		c.addColdFunc(func() {
			c.a.Bind(far)
			c.megaFar(fail)
		})
	}
	c.megaSlot()
	c.a.Bind(fail)
	c.movImm(scratchA, 0)
	c.a.JmpMem(regCtx, abi.OffProbeBack)
}

// megaSlot ends a probe with the address of the property at the place an
// entry's Index, in scratchB, says, in the table of the object at scratchA.
func (c *compiler) megaSlot() {
	c.a.OpImm(amd64.And, scratchB, abi.MegaFar-1, false)
	c.heapObjPropsPtr(scratchA, scratchA)
	c.a.LeaIdx(scratchA, scratchA, scratchB, 8, 0)
	c.a.JmpMem(regCtx, abi.OffProbeBack)
}

// megaFar is megaProbe's, a read's, of an entry whose property is not the
// receiver's own (abi.MegaFar): the receiver in scratchA, the entry in
// scratchC, its Index in scratchB.
func (c *compiler) megaFar(fail amd64.Label) {
	chain, cell, undefined, walk, end := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.TestImm(scratchB, abi.MegaNear, false)
	c.a.Jcc(amd64.CondE, chain)
	// Its prototype's, while it has the shape the entry names.
	c.a.LoadU32(scratchA, scratchC, abi.OffMegaNext)
	c.refToPtr(scratchA, refA)
	c.a.LoadU32(scratchC, scratchC, abi.OffMegaNearShape)
	c.a.CmpMem(scratchC, scratchA, c.enc.HeaderAux32, false)
	c.a.Jcc(amd64.CondNE, fail)
	c.megaSlot()

	c.a.Bind(chain)
	c.a.TestImm(scratchB, abi.MegaCell, false)
	c.a.Jcc(amd64.CondNE, cell)
	// Along the chain: the object in scratchA, its prototype next in
	// scratchB, the chain's place in scratchC.
	c.a.MovQToX(xScratch1, scratchB)
	c.a.Load(scratchC, scratchC, abi.OffMegaChain)
	c.a.Bind(walk)
	c.a.LoadU32(scratchB, scratchC, 0)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, end)
	c.loadProtoAt(scratchB, scratchA, scratchA)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, fail)
	c.a.MovRR(scratchA, scratchB)
	c.refToPtr(scratchA, refA)
	c.a.LoadU32(scratchB, scratchC, 0)
	c.a.CmpMem(scratchB, scratchA, c.enc.HeaderAux32, false)
	c.a.Jcc(amd64.CondNE, fail)
	c.a.OpImm(amd64.Add, scratchC, abi.MegaLinkSize, true)
	c.a.Jmp(walk)
	c.a.Bind(end)
	c.a.MovQFromX(scratchB, xScratch1)
	absent := c.a.NewLabel()
	c.a.TestImm(scratchB, abi.MegaAbsent, false)
	c.a.Jcc(amd64.CondNE, absent)
	c.megaSlot()
	c.a.Bind(absent)
	c.loadProtoAt(scratchB, scratchA, scratchA)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondNE, fail)
	c.a.Bind(undefined)
	c.movImm(scratchA, c.enc.UndefinedCell)
	c.a.JmpMem(regCtx, abi.OffProbeBack)

	c.a.Bind(cell)
	c.a.Load(scratchA, scratchC, abi.OffMegaChain)
	c.a.CmpMem8(scratchA, c.enc.CellValid, 0)
	c.a.Jcc(amd64.CondE, fail)
	c.a.TestImm(scratchB, abi.MegaAbsent, false)
	c.a.Jcc(amd64.CondNE, undefined)
	c.a.LoadU32(scratchA, scratchC, abi.OffMegaNext)
	c.refToPtr(scratchA, refA)
	c.megaSlot()
}

// megaAdd is megaProbe's property addition on the 8-byte engine heap, of the
// receiver in scratchA and the entry in scratchC:
// verifies the prototype chain matches abi.OffMegaChain, checks extensible
// and capacity (inline or out-of-line PropStore), advances property count
// and shape recordID, and returns the new slot's address in scratchA.
// Preserves xScratch1 and xScratch2.
func (c *compiler) megaAdd(fail amd64.Label) {
	absent, end, ool := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.MovQToX(xScratch2, scratchA)
	c.storeGoArgPtr(0, scratchC)
	c.a.Load(scratchC, scratchC, abi.OffMegaChain)
	c.a.Bind(absent)
	c.loadProtoAt(scratchB, scratchA, scratchA)
	c.a.LoadU32(scratchA, scratchC, 0)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	c.a.Jcc(amd64.CondE, end)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, fail)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem(scratchA, scratchB, c.enc.HeaderAux32, false)
	c.a.Jcc(amd64.CondNE, fail)
	c.a.OpImm(amd64.Add, scratchC, abi.MegaLinkSize, true)
	c.a.MovRR(scratchA, scratchB)
	c.a.Jmp(absent)
	c.a.Bind(end)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondNE, fail)
	// Extensible, with backing storage and room, as addAlong checks it.
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.TestMem8(scratchB, c.enc.ObjectFlags, uint8(c.enc.FlagExtensible))
	c.a.Jcc(amd64.CondE, fail)
	c.a.LoadU32(scratchC, scratchB, c.enc.ObjVals)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, fail)
	c.a.LoadU8(scratchA, scratchB, c.enc.ObjValn)
	c.a.OpImm(amd64.Cmp, scratchA, 255, false)
	c.a.Jcc(amd64.CondE, ool)
	// Inline properties: ObjValn < ObjInlineCap.
	c.a.LoadU8(scratchC, scratchB, c.enc.ObjInlineCap)
	c.a.Op(amd64.Cmp, scratchA, scratchC, false)
	c.a.Jcc(amd64.CondAE, fail)
	c.a.Load(scratchC, regCtx, abi.OffGoArgs+goArgRef)
	c.a.Load(scratchC, scratchC, abi.OffMegaNext)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, fail)
	c.a.LoadU32(scratchC, scratchC, c.enc.ShapeRecordID)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, fail)
	c.a.Store32(scratchB, c.enc.HeaderAux32, scratchC)
	c.megaLayoutBarrier()
	c.a.MovRR(scratchC, scratchA)
	c.a.OpImm(amd64.Add, scratchC, 1, false)
	c.a.Store8(scratchB, c.enc.ObjValn, scratchC)
	c.heapObjPropsPtr(scratchC, scratchB)
	c.a.LeaIdx(scratchA, scratchC, scratchA, 8, 0)
	c.a.JmpMem(regCtx, abi.OffProbeBack)
	// Out-of-line PropStore: VAInitLen < VAAllocCap.
	c.a.Bind(ool)
	c.a.MovQToX(xScratch0, scratchB) // save objPtr
	c.a.LoadU32(scratchB, scratchB, c.enc.ObjVals)
	c.refToPtr(scratchB, refB)
	c.a.LoadU32(scratchA, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.LoadU32(scratchC, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
	c.a.Op(amd64.Cmp, scratchA, scratchC, false)
	c.a.Jcc(amd64.CondAE, fail)
	c.a.Load(scratchC, regCtx, abi.OffGoArgs+goArgRef)
	c.a.Load(scratchC, scratchC, abi.OffMegaNext)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Jcc(amd64.CondE, fail)
	c.a.LoadU32(scratchC, scratchC, c.enc.ShapeRecordID)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondE, fail)
	c.a.MovQFromX(scratchB, xScratch0)
	c.a.Store32(scratchB, c.enc.HeaderAux32, scratchC)
	c.megaLayoutBarrier()
	c.a.LoadU32(scratchB, scratchB, c.enc.ObjVals)
	c.refToPtr(scratchB, refB)
	c.a.MovRR(scratchC, scratchA)
	c.a.OpImm(amd64.Add, scratchC, 1, false)
	c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchC)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, 0)
	c.a.JmpMem(regCtx, abi.OffProbeBack)
}

// megaLayoutBarrier is heapLayoutBarrier in megaAdd: of the object whose
// address is in scratchB and xScratch2, scratchA and scratchB kept.
func (c *compiler) megaLayoutBarrier() {
	done := c.a.NewLabel()
	c.a.TestMem8(scratchB, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondNE, done)
	c.a.MovQToX(xScratch0, scratchA)
	c.ptrToRef(scratchC, scratchB)
	c.heapRememberObj()
	c.a.MovQFromX(scratchA, xScratch0)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.Bind(done)
}

// keyAt checks that the object at the address in scratchA has a property at
// v's index (ssa.Value's Index), of v's key, leaving its shape's keys in
// scratchB for the attributes there. It uses scratchC.
func (c *compiler) keyAt(v *ssa.Value, guard guardTo) {
	c.a.LoadU32(scratchB, scratchA, c.enc.HeaderAux32)
	c.a.Load(scratchC, regCtx, abi.OffShapeTable)
	c.a.LoadIdx(scratchB, scratchC, scratchB, 8, 0)
	c.a.Op(amd64.Test, scratchB, scratchB, true)
	guard.jump(amd64.CondE)
	// An object has as many properties as its shape (checkShape).
	c.a.LoadU32(scratchC, scratchB, c.enc.ShapeLen)
	c.a.OpImm(amd64.Cmp, scratchC, int32(v.Index), true)
	guard.jump(amd64.CondBE)
	c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
	c.a.LoadU32(scratchC, scratchB, int32(v.Index)*c.enc.KeySize+c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchC, int32(v.NameKey()), false)
	guard.jump(amd64.CondNE)
}

// stringBytes compares two strings of one length, in code units, by their
// bytes, as the VM does (String.Equals): their engine-heap StringHeader
// cage pointers are in xScratch1 and scratchC, the length in scratchA.
// A flattened rope is the string it leads to; other strings that are not flat
// and those longer than abi.MaxEqualUnits exit; strings of different byte
// lengths differ.
func (c *compiler) stringBytes(exit, yes, no amd64.Label) {
	// regLocals and regStack its byte registers, read back from the
	// context at its ends.
	c.a.OpImm(amd64.Cmp, scratchA, abi.MaxEqualUnits, true)
	c.a.Jcc(amd64.CondA, exit)
	c.a.MovQFromX(scratchA, xScratch1)
	// Verify both strings are flat (KindFlatASCII or KindFlatUTF8 = KindFlatASCII+1)
	// and compute each string's payload address (StringHdrSize or StringHdrSize+8).
	x, y := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(x)
	c.a.LoadU8(scratchB, scratchA, c.enc.HeaderKind)
	c.a.OpImm(amd64.Sub, scratchB, int32(c.enc.KindFlatASCII), false)
	c.a.OpImm(amd64.Cmp, scratchB, 1, false)
	c.a.Jcc(amd64.CondA, c.thinString(scratchA, scratchB, x, exit))
	c.a.LeaIdx(scratchB, scratchA, scratchB, 8, c.enc.StringHdrSize)
	c.a.MovQToX(xScratch0, scratchB) // x data ptr
	c.a.Bind(y)
	c.a.LoadU8(scratchB, scratchC, c.enc.HeaderKind)
	c.a.OpImm(amd64.Sub, scratchB, int32(c.enc.KindFlatASCII), false)
	c.a.OpImm(amd64.Cmp, scratchB, 1, false)
	c.a.Jcc(amd64.CondA, c.thinString(scratchC, scratchB, y, exit))
	c.a.LeaIdx(scratchB, scratchC, scratchB, 8, c.enc.StringHdrSize)
	c.a.MovQToX(xScratch1, scratchB) // y data ptr
	c.a.LoadU32(scratchB, scratchC, c.enc.StrByteLen)
	c.a.LoadU32(scratchA, scratchA, c.enc.StrByteLen)
	c.a.Op(amd64.Cmp, scratchA, scratchB, false)
	c.a.Jcc(amd64.CondNE, no)
	c.a.MovQFromX(scratchA, xScratch0)
	c.a.MovQFromX(scratchC, xScratch1)
	c.frameOut()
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

// keepRef leaves x's word as v.
func (c *compiler) keepRef(v *ssa.Value) {
	x := v.Args[0]
	c.setG(v, c.gpr(x, scratchA))
}

// keep copies an 8-byte Value into the frame's keep cell v.Index, and
// leaves the cell's address as v (ssa's OpKeep).
func (c *compiler) keep(v *ssa.Value) {
	at := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), at, c.gpr(v.Args[0], scratchB))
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

// bigUnbox is the BigInt a tagged value is (ssa's OpBigUnbox), using the
// engine-heap ShortBigInt / HeapBigInt layout (amd64_heap.go).
func (c *compiler) bigUnbox(v *ssa.Value, guard guardTo) {
	c.heapBigUnbox(v, guard)
}

// bigBox boxes an unboxed BigInt into keep cell v.Index (amd64_heap.go).
func (c *compiler) bigBox(v *ssa.Value) {
	c.heapBigBox(v)
}

// newTarget is the function's new.target as a value (ssa's OpNewTarget):
// the function object in its header (abi.LevelNewTarget), undefined for
// none, written to the keep cell v.Index as bigBox writes a BigInt's box.
func (c *compiler) newTarget(v *ssa.Value) {
	c.a.Load(scratchC, c.kvr(), c.hvo(abi.LevelNewTarget))
	c.movImm(scratchA, c.enc.TagObject)
	c.a.Op(amd64.Or, scratchA, scratchC, true)
	c.movImm(scratchB, c.enc.Undefined)
	c.a.Op(amd64.Test, scratchC, scratchC, true)
	c.a.Cmov(amd64.CondE, scratchA, scratchB, true)
	c.a.Store(c.kvr(), c.keepDisp(v.Index), scratchA)
	c.setG(v, scratchA)
}

// holder finds the property a read whose receiver's shape it knows names
// -- on a prototype, which it checks, or the receiver's own -- into
// scratchA, the address of its 8-byte Value; and, for a read that met
// objects of several shapes, as V8's polymorphic inline caches do, for
// whichever of them the receiver's is (ssa.PropertyCase). Any other shape
// fails. The result is the displacement the load takes from scratchA.
func (c *compiler) holder(v *ssa.Value, guard guardTo) int32 {
	index, disp := c.holderSlot(v)
	var first ssa.HolderChain
	if v.Holders() != nil {
		first = *v.Holders()
	}
	if v.Known {
		if c.useFlags[v.ID]&methodWord != 0 {
			return 0
		}
		if addr := v.MethodCell(); addr != 0 && c.chainDep(first.Holders[0]) {
			c.movImm(scratchA, uint64(addr))
			return 0
		}

		// No layout to compare. Taking the table itself still needs
		// the cell, as a reservation can move it at the same layout.
		if first.Table != 0 && !c.chainDep(first.Holders[0]) {
			first.Table = 0
		}
		return c.holderAddress(v, chainLast(first.Holders, first.More), first.Table, index, disp)
	}
	rest := v.Cases()
	ncases := 1 + len(rest)
	wide := v.Megamorphic()
	done, scan, mega := c.a.NewLabel(), c.a.NewLabel(), amd64.Label(0)
	stale := scan
	if wide && c.enc.Mega && v.Op != ssa.OpPropWrite {
		mega = c.a.NewLabel()
		stale = mega
		gl, gf := encodeGuard(v, guard)
		c.addCold(amd64Cold{kind: amd64ColdHolderMega, v: v, l0: mega, l1: done, l2: gl, flags: gf})
	}
	if wide {
		gl, gf := encodeGuard(v, guard)
		c.addCold(amd64Cold{kind: amd64ColdHolderScan, v: v, l0: scan, l1: done, l2: mega, l3: gl, flags: gf})
	}
	missCond := func(cond amd64.Cond, to amd64.Label) {
		if wide {
			c.a.Jcc(cond, to)
		} else {
			guard.jump(cond)
		}
	}
	// Read the shape through the receiver's register. Only a case
	// using an own slot needs the address again.
	receiver := c.addr(v.Args[0], scratchC)
	// Only a dispatch among several shapes needs the ID again.
	if ncases > 1 {
		c.a.LoadU32(scratchA, receiver, c.enc.HeaderAux32)
	}
	for i := range ncases {
		k := ssa.PropertyCase{Shape: uintptr(v.Const.Bits), Index: index, Holders: first.Holders, More: first.More, Table: first.Table, Method: first.Method}
		if i > 0 {
			k = rest[i-1]
		}
		next := c.a.NewLabel()
		if id := c.constShapeID(k.Shape); id != 0 {
			if ncases == 1 {
				c.a.CmpMem32Imm(receiver, c.enc.HeaderAux32, int32(id))
			} else {
				c.a.OpImm(amd64.Cmp, scratchA, int32(id), false)
			}
			if i == ncases-1 {
				missCond(amd64.CondNE, scan)
			} else {
				c.a.Jcc(amd64.CondNE, next)
			}
		} else {
			c.movImm(scratchB, uint64(k.Shape))
			c.a.LoadU32(scratchB, scratchB, c.enc.ShapeRecordID)
			c.a.Op(amd64.Test, scratchB, scratchB, false)
			if i == ncases-1 {
				missCond(amd64.CondE, scan)
			} else {
				c.a.Jcc(amd64.CondE, next)
			}
			if ncases == 1 {
				c.a.CmpMem(scratchB, receiver, c.enc.HeaderAux32, false)
			} else {
				c.a.Op(amd64.Cmp, scratchA, scratchB, false)
			}
			if i == ncases-1 {
				missCond(amd64.CondNE, scan)
			} else {
				c.a.Jcc(amd64.CondNE, next)
			}
		}

		if c.useFlags[v.ID]&methodWord != 0 {
			return 0
		}
		if addr := v.MethodCell(); addr != 0 && c.chainDep(first.Holders[0]) {
			c.movImm(scratchA, uint64(addr))
			return 0
		}
		if k.Holders[0].Object == 0 {
			c.a.MovRR(scratchA, receiver)
			if c.insideDep(k.Shape) {
				c.a.OpImm(amd64.Add, scratchA, c.enc.ObjectRoom+k.Index*c.enc.ValueSize, true)
			} else {
				c.heapObjPropsPtr(scratchA, scratchA)
				if k.Index != 0 {
					c.a.OpImm(amd64.Add, scratchA, k.Index*c.enc.ValueSize, true)
				}
			}
		} else if !wide && c.chainDep(k.Holders[0]) {
			if c.useFlags[v.ID]&selectedMethod != 0 {
				c.movImm(scratchA, c.enc.TagObject|uint64(k.Method))
			} else if c.useFlags[v.ID]&indexedTable != 0 {
				c.movImm(scratchA, uint64(k.Table)+uint64(k.Index))
			} else {
				disp = c.holderAddress(v, chainLast(k.Holders, k.More), k.Table, k.Index, disp)
			}
		} else {
			for j := 0; j < len(k.Holders)+len(k.More); j++ {
				var h ssa.Holder
				if j < len(k.Holders) {
					h = k.Holders[j]
				} else {
					h = k.More[j-len(k.Holders)]
				}
				if h.Object == 0 {
					break
				}
				c.objectConst(scratchA, uint64(h.Object))
				if id := c.constShapeID(h.Shape); id != 0 {
					c.a.CmpMem32Imm(scratchA, c.enc.HeaderAux32, int32(id))
					missCond(amd64.CondNE, stale)
				} else {
					c.movImm(scratchB, uint64(h.Shape))
					c.a.LoadU32(scratchB, scratchB, c.enc.ShapeRecordID)
					c.a.Op(amd64.Test, scratchB, scratchB, false)
					missCond(amd64.CondE, stale)
					c.a.CmpMem(scratchB, scratchA, c.enc.HeaderAux32, false)
					missCond(amd64.CondNE, stale)
				}
			}
			c.heapObjPropsPtr(scratchA, scratchA)
			if k.Index != 0 {
				c.a.OpImm(amd64.Add, scratchA, k.Index*c.enc.ValueSize, true)
			}
		}
		if i < ncases-1 {
			c.a.Jmp(done)
			c.a.Bind(next)
		}
	}
	c.a.Bind(done)
	return disp
}

// holderAddress addresses a slot from its holder, the object the code
// keeps. A table can move before the install rejects a stale compile, so
// even then the only heap address in the code is the holder's. Where one
// load takes the displacement, include the distance to the table in it.
func (c *compiler) holderAddress(v *ssa.Value, last ssa.Holder, table uint32, index, disp int32) int32 {
	c.objectConst(scratchA, uint64(last.Object))
	if table != 0 {
		at := (int64(table) - int64(last.Object) + int64(index)) * 8
		if len(v.Cases()) == 0 && (c.pairedCell(v) || v.Op == ssa.OpPropRead) {
			at += int64(disp)
			if int64(int32(at)) == at {
				return int32(at)
			}
		} else if int64(int32(at)) == at {
			c.a.OpImm(amd64.Add, scratchA, int32(at), true)
			return disp
		}
	}
	c.heapObjPropsPtr(scratchA, scratchA)
	if index != 0 {
		c.a.OpImm(amd64.Add, scratchA, index*c.enc.ValueSize, true)
	}
	return disp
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
// word; the result over the first. Go refuses none.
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
		c.askSaves(&st.Safepoint, v, nil)
		saves := c.savesOf(v)
		for _, sv := range saves {
			switch {
			case sv.float:
				c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
			case sv.wide:
				c.spillStoreWide(sv.slot, amd64.Reg(sv.reg))
			default:
				c.spillStore(sv.slot, amd64.Reg(sv.reg))
			}
		}
		left := c.goLeave()
		back := c.a.NewLabel()
		c.frameOut()
		c.movImm(scratchC, uint64(uintptr(unsafe.Pointer(st))))
		c.a.LeaLabel(scratchA, back)
		c.comesBack(&st.Safepoint, back)
		c.movImm(scratchB, c.enc.GoFast)
		c.a.JmpReg(scratchB)
		c.a.Bind(back)
		c.a.Load(regLocals, regCtx, abi.OffLocals)
		c.a.Load(regStack, regCtx, abi.OffStack)
		for _, sv := range saves {
			switch {
			case sv.float:
				c.spillLoadSD(amd64.XReg(sv.reg), sv.slot)
			case sv.wide:
				c.spillLoadWide(amd64.Reg(sv.reg), sv.slot)
			default:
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
		case sv.wide:
			c.spillStoreWide(sv.slot, amd64.Reg(sv.reg))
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
	w := c.gpr(a, scratchA)
	c.heapCmpTag(w, scratchB, c.enc.TagString) // the tag stays in scratchB
	c.a.Jcc(amd64.CondNE, array)
	c.valueToPtr(scratchC, w)
	c.a.LoadU32(scratchC, scratchC, c.enc.StrLength)
	c.a.Jmp(have)
	c.a.Bind(array)
	c.a.OpImm(amd64.Cmp, scratchB, int32(uint32(c.enc.TagObject>>32)), false)
	guard.jump(amd64.CondNE)
	// The object's address stays in scratchC, for amd64ColdLengthTyped and
	// shapeLengthCases, its class in scratchB.
	c.objectAddr(scratchC, w)
	c.a.LoadU8(scratchB, scratchC, c.enc.ObjectClass)
	if v.Index&ssa.LengthOfObject != 0 && v.IC != nil && len(v.IC.Cases) != 0 {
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
	c.a.TestMem8(scratchC, c.enc.ObjectFlags, c.enc.FlagSparse)
	sparse := c.a.NewLabel()
	c.a.Jcc(amd64.CondNE, sparse)
	c.a.LoadU32(scratchC, scratchC, c.enc.ArrLen)
	c.addColdFunc(func() {
		// The longer of its elements and its length as it was set.
		c.a.Bind(sparse)
		c.a.LoadU32(scratchB, scratchC, c.enc.ArrArrayLen)
		c.a.LoadU32(scratchC, scratchC, c.enc.ArrLen)
		c.a.Op(amd64.Cmp, scratchB, scratchC, true)
		c.a.Jcc(amd64.CondBE, have)
		c.a.MovRR(scratchC, scratchB)
		c.a.Jmp(have)
	})
	c.a.Bind(have)
	c.a.Cvtsi2sd(xScratch0, scratchC, true)
	c.a.Bind(done)
	c.setX(v, xScratch0)
}

// functionLength reads the length of the object whose address is in scratchC,
// its class in scratchB, where it is a function (ssa.LengthOfFunction): in
// scratchC, on to have, where the function answers it itself, or in
// xScratch0, on to done, where it is the first property of its table, a
// number. Another function's is the guard's failure; any other object goes
// on past it, as it was. The table is asked first where the site met a
// function with a length of its own first (ssa.LengthOfOwn): a function
// whose table begins with a length does not answer it itself, and what says
// whether it does lies four loads away, in its Go record.
func (c *compiler) functionLength(v *ssa.Value, have, done amd64.Label, guard guardTo) {
	other := c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassFunction), false)
	c.a.Jcc(amd64.CondNE, other)
	itself := func(own guardTo) {
		c.heapExternOf(scratchB, scratchC, scratchA, c.enc.FuncExtern, c.enc.FuncData, guard)
		c.a.CmpMem8(scratchB, c.enc.FuncOwnProps, 0)
		own.jump(amd64.CondNE)
		c.a.LoadS32(scratchC, scratchB, c.enc.FuncLength)
		c.a.Jmp(have)
	}
	if v.Index&ssa.LengthOfOwn != 0 {
		synth := c.a.NewLabel()
		c.a.CmpMem8(scratchC, c.enc.ObjValn, 0)
		c.a.Jcc(amd64.CondE, synth)
		c.ownLength(done, guardLabel(c, synth), guard)
		c.a.Bind(synth)
		itself(guard)
	} else {
		made := c.a.NewLabel()
		itself(guardLabel(c, made))
		c.a.Bind(made)
		c.ownLength(done, guard, guard)
	}
	c.a.Bind(other)
}

// ownLength reads the first property of the table of the object whose
// address is in scratchC, which has one: in xScratch0, on to done, where it
// is a data property length, a number; to none where it is no such
// property, and the guard's failure where it is no number.
func (c *compiler) ownLength(done amd64.Label, none, guard guardTo) {
	c.a.LoadU32(scratchB, scratchC, c.enc.HeaderAux32)
	c.heapShapeOf(scratchB, scratchA)
	none.jump(amd64.CondE)
	c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
	c.a.LoadU32(scratchA, scratchB, c.enc.PropertyKey)
	c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.LengthKey), false)
	none.jump(amd64.CondNE)
	c.a.TestMem8(scratchB, c.enc.PropertyFlags, uint8(c.enc.PropNotData))
	none.jump(amd64.CondNE)
	c.heapObjPropsPtr(scratchA, scratchC)
	c.a.Load(scratchB, scratchA, 0)
	c.cmpWord(scratchB, abi.NumberLimit)
	guard.jump(amd64.CondAE)
	c.a.MovQToX(xScratch0, scratchB)
	c.a.Jmp(done)
}

// argumentsLength reads the length of the arguments object at scratchC,
// its class in scratchB (length): the number its shape, one of v's cases',
// has at the case's Index, in xScratch0, then on to done; any other
// object, or a length no number, is the guard's failure.
func (c *compiler) argumentsLength(v *ssa.Value, done amd64.Label, guard guardTo) {
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.ClassArguments), false)
	guard.jump(amd64.CondNE)
	c.shapeLengthCases(v, done, guard)
}

// shapeLengthCases reads the length of the object at the address in scratchC
// as argumentsLength does, whatever its class.
func (c *compiler) shapeLengthCases(v *ssa.Value, done amd64.Label, guard guardTo) {
	c.a.LoadU32(scratchA, scratchC, c.enc.HeaderAux32)
	c.a.Op(amd64.Test, scratchA, scratchA, false)
	guard.jump(amd64.CondE)
	cases := v.IC.Cases
	for i, cs := range cases {
		next := c.a.NewLabel()
		if id := c.constShapeID(cs.Shape); id != 0 {
			c.a.OpImm(amd64.Cmp, scratchA, int32(id), false)
		} else {
			c.movImm(scratchB, uint64(cs.Shape))
			c.a.LoadU32(scratchB, scratchB, c.enc.ShapeRecordID)
			c.a.Op(amd64.Cmp, scratchA, scratchB, false)
		}
		if i == len(cases)-1 {
			guard.jump(amd64.CondNE)
		} else {
			c.a.Jcc(amd64.CondNE, next)
		}
		c.heapObjPropsPtr(scratchB, scratchC)
		c.a.Load(scratchB, scratchB, int32(cs.Index)*c.enc.ValueSize)
		c.cmpWord(scratchB, abi.NumberLimit)
		guard.jump(amd64.CondAE)
		c.a.MovQToX(xScratch0, scratchB)
		c.a.Jmp(done)
		c.a.Bind(next)
	}
}

// stringCode is charCodeAt called on a string: the callee must be the
// intrinsic and the index an integer below the string's length, and
// anything else exits; the code unit is a byte of an ASCII string, or Go's
// (stringUnit).
func (c *compiler) stringCode(v *ssa.Value, guard guardTo) {
	if !c.reference(v, v.Args[0], c.enc.TagObject, guard) {
		return
	}
	c.a.LoadU32(scratchB, regCtx, abi.OffCharCode)
	c.a.Op(amd64.Cmp, scratchC, scratchB, false)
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
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, 0)
	c.a.Jmp(done)
	c.a.Bind(none)
	c.movImm(scratchA, 0)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// stringKeyUnit reads the code unit of v's string, a flat ASCII one, at v's
// key, a number, for s.codePointAt(i) and s.at(i) (ssa.OpStringCodePointOr,
// OpStringAtOr): the unit in scratchA, and where units, 1 in scratchC
// (ASCII cannot start a surrogate pair); anything else jumps to none. It
// uses every scratch register, xScratch0 and xScratch1.
func (c *compiler) stringKeyUnit(v *ssa.Value, rel, units bool, none amd64.Label) {
	fail := guardLabel(c, none)
	s, key := v.Args[0], v.Args[1]
	if c.heapNoRef(s) {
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
	c.reference(v, s, c.enc.TagString, fail)
	c.refToPtr(scratchC, refC)
	again := c.a.NewLabel()
	c.a.Bind(again)
	c.a.LoadU8(scratchB, scratchC, 0)
	kindOK := c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.KindFlatASCII), false)
	c.a.Jcc(amd64.CondE, kindOK)
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.KindFlatASCII)+1, false)
	c.a.Jcc(amd64.CondNE, c.thinString(scratchC, scratchB, again, none))
	c.a.Bind(kindOK)
	// An integer of 32 bits, as any index of a string is: truncated and back,
	// the key itself (NaN and anything past 2**31 are not); -0 is 0.
	c.a.Cvttsd2si32(scratchA, xScratch0)
	c.a.Cvtsi2sd(xScratch1, scratchA, false)
	c.a.SSEOp(amd64.UcomiSD, xScratch1, xScratch0)
	fail.jump(amd64.CondNE)
	fail.jump(amd64.CondP)
	if rel {
		nonNegative := c.a.NewLabel()
		c.a.Op(amd64.Test, scratchA, scratchA, false)
		c.a.Jcc(amd64.CondNS, nonNegative)
		c.a.OpMem(amd64.Add, scratchA, scratchC, c.enc.StrLength, false)
		c.a.Bind(nonNegative)
	}
	// Below the length, unsigned: an index still below 0 is past it.
	c.a.CmpMem(scratchA, scratchC, c.enc.StrLength, false)
	fail.jump(amd64.CondAE)
	utf8, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.KindFlatASCII), false)
	c.a.Jcc(amd64.CondNE, utf8)
	c.a.LoadU8Idx(scratchA, scratchC, scratchA, c.enc.StringHdrSize)
	direct := none
	if units {
		direct = c.a.NewLabel()
		one := c.a.NewLabel()
		c.addCold(amd64Cold{kind: amd64ColdThreeByteUnit, l0: direct, l1: one, l2: none})
		c.a.Bind(one)
		// Neither an ASCII nor a three-byte unit can begin a surrogate pair.
		c.movImm(scratchC, 1)
	}
	c.a.Jmp(done)
	c.a.Bind(utf8)
	// KindFlatUTF8String: read the cached UTF-16 RawArray at StringHdrSize,
	// or decode fixed-width 3-byte WTF-8 out of line when units is true.
	c.a.LoadU32(scratchB, scratchC, c.enc.StringHdrSize)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, direct)
	c.refToPtr(scratchB, refB)
	c.a.LeaIdx(scratchB, scratchB, scratchA, 2, c.enc.StringHdrSize)
	if units {
		c.a.LoadU32(scratchC, scratchC, c.enc.StrLength)
		c.a.Op(amd64.Sub, scratchC, scratchA, true)
	}
	c.a.LoadU16(scratchA, scratchB, 0)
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
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, 0)
	c.a.Jmp(done)
	c.a.Bind(none)
	c.movImm(scratchA, 0)
	c.a.Bind(done)
	c.setG(v, scratchA)
}

// cursorCell is ssa.OpCursorCell into v's register: of a cursor, its
// state's iterator's cell (Index 0) where the state is not done, walks no
// array, is no for...in's and its next's Value matches Const's Object Ref
// (or, Const 0, its next is a function that runs a closure), 0 otherwise;
// or its next's cell (Index 1); or the state's address (Index
// ssa.CursorState). It uses every scratch register.
func (c *compiler) cursorCell(v *ssa.Value) {
	x := v.Args[0]
	none, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, scratchA)
	if v.Index == 1 {
		c.heapCursorData(scratchB, w)
		c.a.Lea(scratchA, scratchB, c.enc.IterState+c.enc.IterNext)
		c.setG(v, scratchA)
		return
	}
	if v.Index == ssa.CursorState {
		c.heapCursorData(scratchB, w)
		c.a.Lea(scratchA, scratchB, c.enc.IterState)
		c.setG(v, scratchA)
		return
	}
	c.exoticState(w, c.enc.ClassCursor, c.enc.IterState, guardLabel(c, none))
	c.a.CmpMem8(scratchB, c.enc.IterDone, 0)
	c.a.Jcc(amd64.CondNE, none)
	c.a.CmpMem8(scratchB, c.enc.IterForIn, 0)
	c.a.Jcc(amd64.CondNE, none)
	c.a.LoadU32(scratchC, scratchB, c.enc.IterArr)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
	c.a.Jcc(amd64.CondNE, none)
	c.a.Load(scratchC, scratchB, c.enc.IterNext)
	if v.Const.Bits != 0 {
		c.cmpWord(scratchC, c.enc.TagObject|uint64(uint32(v.Const.Bits)))
		c.a.Jcc(amd64.CondNE, none)
	} else {
		// Any function of a closure: not a built-in's or a bound one's,
		// whose data has none.
		c.heapCmpTag(scratchC, scratchA, c.enc.TagObject)
		c.a.Jcc(amd64.CondNE, none)
		c.a.MovRR32(scratchC, scratchC)
		c.objectData(scratchC, refC, scratchA, c.enc.FuncData, guardLabel(c, none))
		c.a.Load(scratchC, scratchC, c.enc.FuncClosure)
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		c.a.Jcc(amd64.CondE, none)
	}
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
	object := c.a.NewLabel()
	if uint64(abi.NumberLimit)&0xFFFFFFFF == 0 && c.enc.True>>32 == c.enc.False>>32 && uint32(c.enc.ShortBigBase) == 0 {
		if c.enc.CPU.BMI2 {
			c.a.Rorx(scratchA, w, 32)
		} else {
			c.a.MovRR(scratchA, w)
			c.a.ShiftImm(amd64.Shr, scratchA, 32, true)
		}
		numHi := uint32(uint64(abi.NumberLimit) >> 32)
		c.a.OpImm(amd64.Cmp, scratchA, int32(numHi), false)
		c.a.Jcc(amd64.CondB, at[ssa.TypeofNumber])
		c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.TagString>>32)), false)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofString])
		c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.TagObject>>32)), false)
		c.a.Jcc(amd64.CondE, object)
		c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.Undefined>>32)), false)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofUndefined])
		c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.Null>>32)), false)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofObject])
		c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.True>>32)), false)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofBoolean])
		c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.TagSymbol>>32)), false)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofSymbol])
		c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.ShortBigBase>>32)), false)
		c.a.Jcc(amd64.CondAE, at[ssa.TypeofBigInt])
		c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(c.enc.TagHeapBigInt>>32)), false)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofBigInt])
		c.a.Jmp(none)
	} else {
		c.cmpWord(w, abi.NumberLimit)
		c.a.Jcc(amd64.CondB, at[ssa.TypeofNumber])
		for _, k := range []struct {
			word uint64
			i    int
		}{{c.enc.Undefined, ssa.TypeofUndefined}, {c.enc.Null, ssa.TypeofObject},
			{c.enc.True, ssa.TypeofBoolean}, {c.enc.False, ssa.TypeofBoolean}} {
			c.cmpWord(w, k.word)
			c.a.Jcc(amd64.CondE, at[k.i])
		}
		c.heapCmpTag(w, scratchA, c.enc.TagString)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofString])
		c.heapCmpTag(w, scratchA, c.enc.TagSymbol)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofSymbol])
		c.heapCmpTag(w, scratchA, c.enc.TagHeapBigInt)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofBigInt])
		c.heapCmpTag(w, scratchA, c.enc.TagObject)
		c.a.Jcc(amd64.CondE, object)
		c.cmpWord(w, c.enc.ShortBigBase)
		c.a.Jcc(amd64.CondAE, at[ssa.TypeofBigInt])
		c.a.Jmp(none)
	}
	c.a.Bind(object)
	if a.Shadow == nil && c.origin.At(a) < 0 {
		// A primitive, never an object's reference.
		c.a.Jmp(none)
	} else {
		c.objectAddr(scratchC, w)
		c.a.TestMem8(scratchC, c.enc.ObjectFlags, c.enc.FlagHTMLDDA)
		c.a.Jcc(amd64.CondNE, at[ssa.TypeofUndefined])
		c.a.CmpMem8(scratchC, c.enc.ObjectClass, c.enc.ClassFunction)
		c.a.Jcc(amd64.CondE, at[ssa.TypeofFunction])
		c.a.CmpMem8(scratchC, c.enc.ObjectClass, c.enc.ClassProxy)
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
// the string where it is, as strictConst does: its kind, flat ASCII
// alone, its length and its bytes. The end of its bytes is kept in the
// context's SpillTemp, and where its point is in its second GoArgs's
// word, which a call of Go writes before it reads
// them. string_to_int's s | 0 had been a call of Go at every turn, three
// quarters of its time.
func (c *compiler) digits(x *ssa.Value, other amd64.Label) {
	if x.Shadow == nil && c.origin.At(x) < 0 {
		c.a.Jmp(other)
		return
	}
	dot, first, endPtr := abi.OffNumberTemps, abi.OffNumberTemps+8, abi.OffNumberTemps+16
	c.heapExtractRef(scratchC, c.gpr(x, scratchA), scratchB, c.enc.TagString, other)
	c.refToPtr(scratchC, refC)
	again := c.a.NewLabel()
	c.a.Bind(again)
	c.a.LoadU8(scratchA, scratchC, 0)
	c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.KindFlatASCII), false)
	c.a.Jcc(amd64.CondNE, c.thinString(scratchC, scratchA, again, other))
	// One to maxDigits bytes: its length, less one, at most maxDigits-1
	// unsigned.
	c.a.LoadU32(scratchA, scratchC, c.enc.StrLength)
	c.a.OpImm(amd64.Sub, scratchA, 1, true)
	c.a.OpImm(amd64.Cmp, scratchA, maxDigits-1, true)
	c.a.Jcc(amd64.CondA, other)
	c.a.Lea(scratchB, scratchC, c.enc.StringHdrSize)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 1, 1)
	c.a.Store(regCtx, endPtr, scratchA)
	c.movImm(scratchA, 0)
	c.a.Store(regCtx, dot, scratchA)
	c.a.LoadU8(scratchC, scratchB, 0)
	c.a.Store(regCtx, first, scratchC)
	digits, sign := c.a.NewLabel(), c.a.NewLabel()
	c.a.OpImm(amd64.Cmp, scratchC, '-', false)
	c.a.Jcc(amd64.CondE, sign)
	c.a.OpImm(amd64.Cmp, scratchC, '+', false)
	c.a.Jcc(amd64.CondNE, digits)
	c.a.Bind(sign)
	c.a.Lea(scratchB, scratchB, 1)
	c.a.CmpMem(scratchB, regCtx, endPtr, true)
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
	c.a.CmpMem(scratchB, regCtx, endPtr, true)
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

// freeze is ssa.OpFreeze: if v's operand is a building string
// (StrFlagBuilding in Header.Aux16), clears its building bit so later appends
// will not mutate it in place. A byte flag, no pointer: no write barrier.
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
	c.heapExtractRef(scratchB, w, scratchC, c.enc.TagString, done)
	c.refToPtr(scratchB, refB)
	c.a.LoadU8(scratchC, scratchB, c.enc.HeaderAux16)
	c.a.TestImm(scratchC, abi.StrFlagBuilding, false)
	c.a.Jcc(amd64.CondE, done)
	c.a.OpImm(amd64.And, scratchC, ^int32(abi.StrFlagBuilding), false)
	c.a.Store8(scratchB, c.enc.HeaderAux16, scratchC)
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
	if forInCursor(x, c.enc) {
		c.forInState(w, guardLabel(c, done))
	} else {
		c.exoticState(w, c.enc.ClassCursor, c.enc.IterState, guardLabel(c, done))
		c.a.CmpMem8(scratchB, c.enc.IterForIn, 0)
		c.a.Jcc(amd64.CondE, done)
	}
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
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, 0)
}

// stringUnit reads the code unit at index key of str, a string, into
// scratchA, failing for any other value or an index past its end, and
// reports whether the code goes on. The unit is a byte of a flat ASCII
// string; non-ASCII or non-flat strings go to Go (stringUnitGo), or fail
// where the code cannot call Go. It uses scratchB and scratchC.
func (c *compiler) stringUnit(v, str, key *ssa.Value, guard guardTo) bool {
	return c.stringUnitPast(v, str, key, guard, guardTo{})
}

// stringUnitPast is stringUnit, an index past the string's end going to
// past, if not nil, the string Ref in scratchC and the index in scratchA.
func (c *compiler) stringUnitPast(v, str, key *ssa.Value, guard, past guardTo) bool {
	if past.c == nil {
		past = guard
	}
	if !c.reference(v, str, c.enc.TagString, guard) {
		return false
	}
	c.index(key, guard)
	// Keep String Ref in scratchC for past/stringUnitGo; resolve cage pointer once in scratchB.
	c.refToPtr(scratchB, refC)
	c.a.CmpMem(scratchA, scratchB, c.enc.StrLength, false)
	past.jump(amd64.CondAE)
	done := c.a.NewLabel()
	slow := guard
	if c.enc.CallGo != 0 {
		slow = c.stringUnitGo(done)
	}
	nonASCII := c.a.NewLabel()
	c.a.MovQToX(xScratch0, scratchC) // save String Ref for cold nonASCII / stringUnitGo
	c.a.LoadU8(scratchC, scratchB, c.enc.HeaderKind)
	c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.KindFlatASCII), false)
	c.a.Jcc(amd64.CondNE, nonASCII)
	c.a.LeaIdx(scratchB, scratchB, scratchA, 1, c.enc.StringHdrSize)
	c.a.LoadU8(scratchA, scratchB, 0)
	c.a.Bind(done)
	sl, sf := encodeGuard(v, slow)
	c.addCold(amd64Cold{kind: amd64ColdStringUTF8, l0: nonASCII, l1: done, l2: sl, v: v, flags: sf})
	return true
}

// thinString is where code goes with a string whose kind is not flat, its address
// in str: with that of the string a flattened rope leads to back to again, where
// the kind is read, and with any other string to other. It uses tmp.
func (c *compiler) thinString(str, tmp amd64.Reg, again, other amd64.Label) amd64.Label {
	thin := c.a.NewLabel()
	c.addCold(amd64Cold{kind: amd64ColdThinString, r: str, i0: int32(tmp), l0: thin, l1: again, l2: other})
	return thin
}

// stringFormUnit is the routine that reads the code unit at the index in
// scratchA, below the length, of the string at the address in scratchB, which is
// neither flat nor a flattened rope, as the VM's strCharCodeAt does: of a string
// whose bytes Go holds, and of a part of that or of a flat one. It goes back
// (ProbeBack) with the unit in scratchA, or with -1 where the string has no units
// yet and they are not three bytes each, and for any other form. It uses scratchC.
func (c *compiler) stringFormUnit() {
	a := c.a
	back := func() { a.JmpMem(regCtx, abi.OffProbeBack) }
	kind := func() { a.LoadU8(scratchC, scratchB, c.enc.HeaderKind) }
	notSlice, extern, wide, wideFlat, wideSlice, units, three, none := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	parent := func() {
		a.LoadU32(scratchC, scratchB, abi.StrSliceParent)
		c.refToPtr(scratchB, refC)
	}
	threeSlice, threeExtern, threeAt := a.NewLabel(), a.NewLabel(), a.NewLabel()
	kind()
	a.OpImm(amd64.Cmp, scratchC, int32(abi.StrKindSlice), false)
	a.Jcc(amd64.CondNE, notSlice)
	a.TestMem8(scratchB, c.enc.HeaderAux16, abi.StrFlagASCII)
	a.Jcc(amd64.CondE, wideSlice)
	// A byte of the parent's, whatever the parent's others are.
	a.LoadU32(scratchC, scratchB, abi.StrSliceByteOffset)
	a.Op(amd64.Add, scratchA, scratchC, true)
	parent()
	kind()
	a.OpImm(amd64.Sub, scratchC, int32(c.enc.KindFlatASCII), false)
	a.OpImm(amd64.Cmp, scratchC, 1, false)
	a.Jcc(amd64.CondA, extern)
	// Its header, and a word more past a flat string's of other text.
	a.LeaIdx(scratchB, scratchB, scratchC, 8, c.enc.StringHdrSize)
	a.LeaIdx(scratchB, scratchB, scratchA, 1, 0)
	a.LoadU8(scratchA, scratchB, 0)
	back()

	a.Bind(notSlice)
	a.OpImm(amd64.Cmp, scratchC, int32(abi.StrKindExtern), false)
	a.Jcc(amd64.CondNE, none)
	a.TestMem8(scratchB, c.enc.HeaderAux16, abi.StrFlagASCII)
	a.Jcc(amd64.CondE, wide)
	a.Bind(extern)
	a.Load(scratchB, scratchB, abi.StrExternData)
	a.LeaIdx(scratchB, scratchB, scratchA, 1, 0)
	a.LoadU8(scratchA, scratchB, 0)
	back()

	// A unit of its own units, or of its parent's.
	a.Bind(wideSlice)
	a.LoadU32(scratchC, scratchB, abi.StrSliceUnits)
	a.Op(amd64.Test, scratchC, scratchC, false)
	a.Jcc(amd64.CondNE, units)
	a.LoadU32(scratchC, scratchB, c.enc.StrLength)
	a.LeaIdx(scratchC, scratchC, scratchC, 2, 0)
	a.CmpMem(scratchC, scratchB, c.enc.StrByteLen, false)
	a.Jcc(amd64.CondE, threeSlice)
	a.LoadU32(scratchC, scratchB, abi.StrSliceUnitOffset)
	a.Op(amd64.Add, scratchA, scratchC, true)
	parent()
	kind()
	a.OpImm(amd64.Cmp, scratchC, int32(c.enc.KindFlatASCII)+1, false)
	a.Jcc(amd64.CondE, wideFlat)
	a.OpImm(amd64.Cmp, scratchC, int32(abi.StrKindExtern), false)
	a.Jcc(amd64.CondNE, none)
	a.Bind(wide)
	a.LoadU32(scratchC, scratchB, abi.StrExternUnits)
	a.Op(amd64.Test, scratchC, scratchC, false)
	a.Jcc(amd64.CondNE, units)
	a.LoadU32(scratchC, scratchB, c.enc.StrLength)
	a.LeaIdx(scratchC, scratchC, scratchC, 2, 0)
	a.CmpMem(scratchC, scratchB, c.enc.StrByteLen, false)
	a.Jcc(amd64.CondNE, none)
	a.Load(scratchB, scratchB, abi.StrExternData)
	a.Jmp(three)
	a.Bind(wideFlat)
	a.LoadU32(scratchC, scratchB, c.enc.StringHdrSize)
	a.Op(amd64.Test, scratchC, scratchC, false)
	a.Jcc(amd64.CondNE, units)
	a.LoadU32(scratchC, scratchB, c.enc.StrLength)
	a.LeaIdx(scratchC, scratchC, scratchC, 2, 0)
	a.CmpMem(scratchC, scratchB, c.enc.StrByteLen, false)
	a.Jcc(amd64.CondNE, none)
	a.OpImm(amd64.Add, scratchB, c.enc.StringHdrSize+8, true)
	a.Bind(three)
	a.LeaIdx(scratchA, scratchA, scratchA, 2, 0)
	a.Bind(threeAt)
	a.Op(amd64.Add, scratchB, scratchA, true)
	a.LoadU8(scratchA, scratchB, 0)
	a.OpImm(amd64.And, scratchA, 15, false)
	for i := int32(1); i <= 2; i++ {
		a.LoadU8(scratchC, scratchB, i)
		a.OpImm(amd64.And, scratchC, 63, false)
		a.ShiftImm(amd64.Shl, scratchA, 6, false)
		a.Op(amd64.Or, scratchA, scratchC, false)
	}
	back()

	// A slice of three bytes each, whatever its parent's others are.
	a.Bind(threeSlice)
	a.LeaIdx(scratchA, scratchA, scratchA, 2, 0)
	a.LoadU32(scratchC, scratchB, abi.StrSliceByteOffset)
	a.Op(amd64.Add, scratchA, scratchC, true)
	parent()
	kind()
	a.OpImm(amd64.Cmp, scratchC, abi.StrKindExtern, false)
	a.Jcc(amd64.CondE, threeExtern)
	a.OpImm(amd64.Add, scratchB, c.enc.StringHdrSize+8, true)
	a.Jmp(threeAt)
	a.Bind(threeExtern)
	a.Load(scratchB, scratchB, abi.StrExternData)
	a.Jmp(threeAt)

	a.Bind(units)
	c.refToPtr(scratchB, refC)
	a.LeaIdx(scratchB, scratchB, scratchA, 2, c.enc.ValueArrayHdrSize) // RawArrayHdrSize == 16
	a.LoadU16(scratchA, scratchB, 0)
	back()
	a.Bind(none)
	c.movImm(scratchA, ^uint64(0))
	back()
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
	if !checkHigh && c.useFlags[key.ID]&wholeIndex != 0 {
		return
	}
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
	if _, ok := constIndex(key); ok {
		c.movImm(scratchA, key.Const.Bits)
		return
	}
	c.a.MovQFromX(scratchA, c.xmm(key, xScratch0))
}

// dispIndex is constIndex for an index whose element is at a displacement
// from its array's first: no register has it.
func dispIndex(key *ssa.Value) (int32, bool) {
	i, ok := constIndex(key)
	if !ok || i >= maxTypedDisp {
		return 0, false
	}
	return int32(i), true
}

// elementLen compares the dense elements' count of the array at p with the
// index key names, and leaves the flags for CondBE to say that there is none
// there: a constant index in memory, any other one from scratchA, where it
// puts it. p is not in scratchA, scratchB or an xScratch register.
func (c *compiler) elementLen(p amd64.Reg, key *ssa.Value, fail guardTo) {
	if i, ok := dispIndex(key); ok {
		c.a.CmpMem32Imm(p, c.enc.ArrLen, i)
		return
	}
	c.indexBounded(key, fail)
	c.a.LoadU32(scratchB, p, c.enc.ArrLen)
	c.a.Op(amd64.Cmp, scratchB, scratchA, true)
}

// elementsFrom has t and scratchA, by 8, and what it returns be where the
// element elementLen found of the array at p is, which may be t.
func (c *compiler) elementsFrom(p amd64.Reg, key *ssa.Value, t amd64.Reg) int32 {
	i, ok := dispIndex(key)
	if ok {
		c.a.LoadU32(scratchA, p, c.enc.ArrElems)
	} else {
		c.a.LoadU32(scratchB, p, c.enc.ArrElems)
		c.a.Op(amd64.Add, scratchA, scratchB, true)
	}
	c.a.Load(t, regCtx, abi.OffCageBase)
	return i << 3
}

// elementPtr is element when array's cage pointer is already in p, which may
// be scratchC.
func (c *compiler) elementPtr(p amd64.Reg, key *ssa.Value, fail guardTo) int32 {
	c.elementLen(p, key, fail)
	fail.jump(amd64.CondBE)
	at := c.elementsFrom(p, key, scratchC)
	c.a.LoadIdx(scratchB, scratchC, scratchA, 8, at)
	c.cmpWord(scratchB, abi.NumberLimit)
	fail.jump(amd64.CondAE)
	return at
}

// element loads an array's element at the index key names into scratchB,
// failing unless it is present and holds a number. The element is where
// scratchC, scratchA, by 8, and what it returns say (elementStore), until a
// call may give the array another store.
func (c *compiler) element(array, key *ssa.Value, fail guardTo) int32 {
	return c.elementPtr(c.addr(array, scratchC), key, fail)
}

// elementStore stores scratchB in the element element or elementPtr found,
// which returned at.
func (c *compiler) elementStore(at int32) {
	c.a.StoreIdx(scratchC, scratchA, 8, at+c.enc.NumOffset, scratchB)
}

// indexedOf finds an array or a typed array Object Ref (OpIndexedOf), into
// v's register: what an element read or written as a number takes, telling
// the two apart as it runs (typedElement).
func (c *compiler) indexedOf(v *ssa.Value, guard guardTo) {
	if v.Known {
		c.setObjectOf(v, guard)
		return
	}
	p, ok := c.objectOf(v, -1, true, guard)
	if !ok {
		return
	}
	indexed := c.a.NewLabel()
	c.a.CmpMem8(p, c.enc.ObjectClass, c.enc.ClassArray)
	c.a.Jcc(amd64.CondE, indexed)
	c.a.CmpMem8(p, c.enc.ObjectClass, c.enc.ClassTypedArray)
	guard.jump(amd64.CondNE)
	c.a.Bind(indexed)
	c.setG(v, p)
}

// typedArray jumps to typed unless the object Ref array, from OpIndexedOf,
// is an Array. It uses scratchB.
func (c *compiler) typedArray(array *ssa.Value, typed amd64.Label) {
	c.a.CmpMem8(c.addr(array, scratchB), c.enc.ObjectClass, c.enc.ClassArray)
	c.a.Jcc(amd64.CondNE, typed)
}

// arrayClass jumps to array if the object Ref of an element read or write
// of a number compiled for a typed array's element type (ssa.TypedKindOf),
// from OpIndexedOf, is an Array, whose element it makes out of line. It
// uses scratchB.
func (c *compiler) arrayClass(of *ssa.Value, array amd64.Label) {
	c.a.CmpMem8(c.addr(of, scratchB), c.enc.ObjectClass, c.enc.ClassArray)
	c.a.Jcc(amd64.CondE, array)
}

// typedClass fails unless the object Ref array, from OpIndexedOf, is a
// typed array. It uses scratchB.
func (c *compiler) typedClass(array *ssa.Value, fail guardTo) {
	c.a.CmpMem8(c.addr(array, scratchB), c.enc.ObjectClass, c.enc.ClassTypedArray)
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
// the caller makes what it holds in scratch registers --
// and else at the first of typedElement's own instructions.
func (c *compiler) typedElement(array, key *ssa.Value, store bool, fail guardTo, again *amd64.Label) {
	if c.enc.TypedEpoch == 0 {
		// An encoding with no typed arrays.
		if to, ok := fail.label(); ok {
			c.a.Jmp(to)
		}
		return
	}
	view, i, ok := c.typedIndex(array, key, fail, again)
	if ok {
		c.movImm(scratchA, uint64(i))
	}
	c.typedParts(view, store)
}

// typedParts puts in scratchB and scratchC what typedElement leaves in them,
// of the typed array whose address is in view.
func (c *compiler) typedParts(view amd64.Reg, store bool) {
	c.a.Load(scratchB, view, c.enc.TypedElems)
	if store {
		c.a.LoadU16(scratchC, view, c.enc.TypedKind)
	} else {
		c.a.LoadU8(scratchC, view, c.enc.TypedKind)
	}
}

// typedElementOf is typedElement where the element is of type kind, the one
// its site was compiled for, of 1<<shift bytes: its address scratchA and what
// it returns, and nothing in the other registers. A view of another type goes
// to other, which typedIndexed begins.
func (c *compiler) typedElementOf(array, key *ssa.Value, store bool, kind int32, shift uint8, fail guardTo, again *amd64.Label, other guardTo) int32 {
	view, i, ok := c.typedIndex(array, key, fail, again)
	if store {
		c.a.CmpMem16Imm8(view, c.enc.TypedKind, int8(kind))
	} else {
		c.a.CmpMem8(view, c.enc.TypedKind, uint8(kind))
	}
	other.jump(amd64.CondNE)
	if ok {
		c.a.Load(scratchA, view, c.enc.TypedElems)
		return i << shift
	}
	c.a.Load(scratchB, view, c.enc.TypedElems)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 1<<shift, 0)
	return 0
}

// typedIndexed has in scratchA the index typedIndex found, i where that is a
// constant one, and returns the typed array's address, in scratchC or a register
// nothing may write.
func (c *compiler) typedIndexed(array, key *ssa.Value) amd64.Reg {
	if i, ok := constIndex(key); ok {
		c.movImm(scratchA, i)
	}
	return c.addr(array, scratchC)
}

// maxTypedDisp is the first index whose element is not at a displacement of
// the view's first, whatever its type.
const maxTypedDisp = 1 << 27

// typedIndex is typedElement up to its view, found to have the element key
// names: a constant index, which it returns, or one it puts in scratchA. The
// typed array's address is in the register it returns, scratchC or one that
// nothing may write.
func (c *compiler) typedIndex(array, key *ssa.Value, fail guardTo, again *amd64.Label) (amd64.Reg, int32, bool) {
	stale := c.a.NewLabel()
	var retry amd64.Label
	if again != nil {
		retry = *again
	} else {
		retry = c.a.NewLabel()
		c.a.Bind(retry)
	}
	view := c.addr(array, scratchC)
	c.typedView(view, scratchB, stale, fail)
	// The key an integer -- not NaN, which converts to 1<<63 -- below the
	// length, compared unsigned: a negative one is past it. An int32 key
	// is one if not negative.
	i, constant := constIndex(key)
	constant = constant && i < maxTypedDisp
	if constant {
		// A constant index, nothing to check (index's) but the length.
		c.a.CmpMemImm(view, c.enc.TypedLength, int32(i))
		fail.jump(amd64.CondBE)
	} else {
		if i != 0 {
			// A constant one too large to be a displacement.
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
		c.a.CmpMem(scratchA, view, c.enc.TypedLength, true)
		fail.jump(amd64.CondAE)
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
	return view, int32(i), constant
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

// typedCases has a case for each element type a site that has met several has in
// line (ssa.TypedKindsOf), the index in scratchA and the typed array's address
// in view: the element's address in scratchA, emit's, and on to done. Past them
// scratchA is as it was. It uses scratchB and scratchC.
func (c *compiler) typedCases(v *ssa.Value, view amd64.Reg, store bool, done amd64.Label, emit func(kind int32)) {
	kinds := ssa.TypedKindsOf(v)
	if kinds == 0 {
		return
	}
	c.typedParts(view, store)
	for _, t := range typedKinds {
		if kinds>>t.kind&1 == 0 {
			continue
		}
		next := c.a.NewLabel()
		c.a.OpImm(amd64.Cmp, scratchC, t.kind, false)
		c.a.Jcc(amd64.CondNE, next)
		c.a.LeaIdx(scratchA, scratchB, scratchA, 1<<t.shift, 0)
		emit(t.kind)
		c.a.Jmp(done)
		c.a.Bind(next)
	}
}

// typedLearns is the cell the routine asks whether v's site has met an element's
// type, or 0 where it need not: the site has met more types than it would have
// cases of in line, and a further one changes nothing of its code.
func typedLearns(v *ssa.Value) uint64 {
	if ssa.TypedMany(v) {
		return 0
	}
	return uint64(ssa.TypedCellOf(v))
}

// typedOther has the process's routine (abi.Encoding's TypedRead, or TypedWrite
// where write) read or write the element of v, of any type, whose index is in
// scratchA and whose typed array's address in view, the double in xScratch0: on
// to slow, every other register as it was, where it does not, as where there is
// none. The code's sites go to it by one jump of the code's (typedWay). That is
// a type the site has not met yet, too, which Go learns as it makes the element.
//
// The routine comes back by the context's GoSite, a word the calls of Go that
// save registers and the barriers' routines use: it calls none of them, and is
// reached with none of them under way.
func (c *compiler) typedOther(v *ssa.Value, view amd64.Reg, write bool, slow amd64.Label) {
	if c.enc.TypedRead[0] == 0 {
		c.a.Jmp(slow)
		return
	}
	if ssa.TypedHalf(v) {
		// The routine has no case of it.
		c.a.CmpMem8(view, c.enc.TypedKind, abi.ElemFloat16)
		c.a.Jcc(amd64.CondE, slow)
	}
	cell := typedLearns(v)
	i := 2*b2i(write) + b2i(cell == 0)
	if !c.typedWayUsed[i] {
		c.typedWay[i], c.typedWayUsed[i] = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	if view != scratchC {
		c.a.MovRR(scratchC, view)
	}
	c.a.LeaLabel(scratchB, back)
	c.a.Store(regCtx, abi.OffGoSite, scratchB)
	if cell != 0 {
		c.movImm(scratchB, cell)
	}
	c.a.Jmp(c.typedWay[i])
	c.a.Bind(back)
	c.a.Jcc(amd64.CondNE, slow)
}

// elemStore stores any value in an Array's element (OpElemStore), as
// propStore stores one in a property: the element there, a hole the array
// may take an element at, or one at its length where it has room
// (storeCell), firing the StickyImmix element barrier if storing a heap
// Ref. What it does not store -- a typed array's element, past the dense
// elements -- Go stores (ssa.GoElemStore). It uses every scratch register
// and xScratch0 to xScratch2.
func (c *compiler) elemStore(v *ssa.Value) {
	x := v.Args[2]
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	slow, done := c.a.NewLabel(), c.a.NewLabel()
	if c.enc.CallGo == 0 {
		slow = stub
	}
	fail := guardLabel(c, slow)
	typed := c.a.NewLabel()
	fresh := v.Index == ssa.StoreFresh
	// An object an OpArrayOf of ArrayOfArguments found is an Array or an
	// unmapped arguments object, never a typed array: storeCell stores
	// into the second's element there, and arrayGuards, which take an
	// Array alone, fail it anywhere else.
	noTyped := fresh || untyped(v)
	if !noTyped {
		c.typedArray(v.Args[0], typed)
	}
	// The element's cell, in scratchA.
	found := c.a.NewLabel()
	if fresh {
		c.indexBounded(v.Args[1], fail)
		c.freshCell(v.Args[0], fail)
	} else {
		c.storeCell(v, stub, slow, found)
	}
	c.a.Bind(found)
	var w amd64.Reg
	if remat(x) && !c.held(x, v) {
		c.materialize(x, scratchB)
		w = scratchB
	} else {
		w = c.gpr(x, scratchB)
	}
	c.a.Store(scratchA, 0, w)
	// Also into an array the loop made itself (StoreFresh): a collection at a
	// call of the loop's leaves it old, and the store after it is of a young
	// value.
	if c.plainStore(x) {
		c.checkPlain(x, w)
	} else {
		// Nothing to do but for a reference stored in elements that are not
		// known to the collector yet, or have cards.
		c.a.MovRR(scratchC, w)
		c.a.ShiftImm(amd64.Shr, scratchC, 48, true)
		c.a.OpImm(amd64.Cmp, scratchC, int32(c.enc.HeapRefPrefix), false)
		c.a.Jcc(amd64.CondNE, done)
		c.a.LoadU32(scratchC, c.addr(v.Args[0], scratchC), c.enc.ArrElems)
		c.elemsLogged(scratchB, refC)
		tell := c.a.NewLabel()
		c.a.Jcc(amd64.CondNE, tell)
		c.addCold(amd64Cold{kind: amd64ColdElemStoreBarrier, l0: tell, l1: done, v: v})
	}
	c.a.Bind(done)
	if !noTyped {
		c.addCold(amd64Cold{kind: amd64ColdElemStoreTyped, l0: typed, l1: done, l2: slow, v: v})
	}
	if slow == stub {
		return
	}
	c.addCold(amd64Cold{kind: amd64ColdElemStoreSlow, l0: slow, l1: done, l2: stub, v: v})
}

// typedReadElem reads the element of type kind whose address is scratchA
// and at into d, as a double. It uses scratchA.
func (c *compiler) typedReadElem(kind, at int32, d amd64.XReg) {
	switch kind {
	case abi.ElemInt8:
		c.a.LoadS8(scratchA, scratchA, at)
	case abi.ElemUint8, abi.ElemUint8Clamped:
		c.a.LoadU8(scratchA, scratchA, at)
	case abi.ElemInt16:
		c.a.LoadS16(scratchA, scratchA, at)
	case abi.ElemUint16:
		c.a.LoadU16(scratchA, scratchA, at)
	case abi.ElemInt32:
		c.a.LoadS32(scratchA, scratchA, at)
	case abi.ElemUint32:
		c.a.LoadU32(scratchA, scratchA, at)
	case abi.ElemFloat32:
		c.a.LoadSS(d, scratchA, at)
		c.a.Cvtss2sd(d, d)
		return
	case abi.ElemFloat64:
		c.a.LoadSD(d, scratchA, at)
		return
	}
	c.a.Cvtsi2sd(d, scratchA, true)
}

// typedReadOther is typedRead's read of an element of no single type its site is
// compiled for, its index and view checked (typedIndex): a case in line of each
// type the site has met, where those are a few (typedCases), and the process's
// routine for any type native code makes (typedOther), into d and on to done; the
// rest at slow, where Go reads it (ssa.GoTypedRead), exiting to stub if it
// refuses, and learns its type. Without calls of Go, slow is the stub.
func (c *compiler) typedReadOther(v *ssa.Value, done, slow, stub amd64.Label, d amd64.XReg) {
	view := c.typedIndexed(v.Args[0], v.Args[1])
	c.typedCases(v, view, false, done, func(kind int32) { c.typedReadElem(kind, 0, d) })
	if ssa.TypedKindsOf(v) != 0 {
		view = c.addr(v.Args[0], scratchC)
	}
	c.typedOther(v, view, false, slow)
	if c.enc.TypedRead[0] != 0 {
		if d != xScratch0 {
			c.a.SSEOp(amd64.MovAPD, d, xScratch0)
		}
		c.a.Jmp(done)
	}
	if c.enc.CallGo == 0 {
		return
	}
	c.a.Bind(slow)
	c.storeGoArgAddr(0, v.Args[0], scratchA)
	c.keyBits(v.Args[1])
	c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, scratchA)
	c.movImm(scratchA, uint64(ssa.TypedCellOf(v)))
	c.storeGoArgPtr(2, scratchA)
	c.goSaving(uint64(ssa.GoTypedRead), &stub)
	c.a.LoadSD(d, regCtx, abi.OffGoArgs+goArgNum)
	c.a.Jmp(done)
}

// typedRead reads a typed array's element (OpElemRead) into d -- xScratch0,
// or v's own register where nothing follows done but its uses -- then
// goes on at done; Go reads one native code does not (ssa.GoTypedRead),
// which, if it refuses, exits to v's state. A site compiled for one
// element type (ssa.TypedKindOf) reads it with no other's case, the type
// checked; any other type it reads as one that met none or several does
// (typedReadOther), out of line if hot -- a read made where the code
// goes on, which falls through to done -- and after it otherwise.
func (c *compiler) typedRead(v *ssa.Value, done amd64.Label, hot bool, d amd64.XReg) {
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	slow := stub
	if c.enc.CallGo != 0 {
		slow = c.a.NewLabel()
	}
	fail := guardLabel(c, slow)
	if c.enc.TypedEpoch == 0 {
		// An encoding with no typed arrays.
		c.a.Jmp(slow)
		if slow != stub {
			c.a.Bind(slow)
			c.a.Jmp(stub)
		}
		return
	}
	kind := ssa.TypedKindOf(v)
	if kind < 0 {
		c.typedIndex(v.Args[0], v.Args[1], fail, nil)
		c.typedReadOther(v, done, slow, stub, d)
		return
	}
	other := c.a.NewLabel()
	at := c.typedElementOf(v.Args[0], v.Args[1], false, kind, typedShift(kind), fail, nil, guardLabel(c, other))
	c.typedReadElem(kind, at, d)
	if hot {
		// The out-of-line cases read into xScratch0 (runCold).
		c.addCold(amd64Cold{kind: amd64ColdTypedReadOther, l0: other, l1: done, l2: slow, l3: stub, v: v})
		return
	}
	c.a.Jmp(done)
	c.a.Bind(other)
	c.typedReadOther(v, done, slow, stub, d)
}

// typedWriteElem stores the double of typedWrite's value -- xScratch2 if
// inX2, else v's value operand -- in the element of type kind whose
// address is scratchA and at, converted to the type. A Uint8Clamped element
// goes to slow where the encoding cannot round (abi.Encoding's Round);
// an integer element's conversion CVTTSD2SI cannot make fails. It uses
// scratchB, scratchC and xScratch1.
func (c *compiler) typedWriteElem(v *ssa.Value, kind, at int32, fail guardTo, slow amd64.Label, inX2 bool) {
	var x amd64.XReg
	if inX2 {
		x = xScratch2
	} else {
		x = c.xmm(v.Args[2], xScratch0)
	}
	switch kind {
	case abi.ElemFloat64:
		c.a.StoreSD(scratchA, at, x)
	case abi.ElemFloat32:
		c.a.Cvtsd2ss(xScratch1, x)
		c.a.MovQFromX(scratchB, xScratch1)
		c.a.Store32(scratchA, at, scratchB)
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
		c.a.Store8(scratchA, at, scratchB)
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
			c.a.Store8(scratchA, at, scratchB)
		case abi.ElemInt16, abi.ElemUint16:
			c.a.Store16(scratchA, at, scratchB)
		default:
			c.a.Store32(scratchA, at, scratchB)
		}
	}
}

// typedWriteOther is typedWrite's store of an element of no single type its site
// is compiled for, as typedReadOther reads one: a case in line of each type the
// site has met (typedWriteElem), then the process's routine, then slow, whose Go
// learns the type.
func (c *compiler) typedWriteOther(v *ssa.Value, done, slow amd64.Label, inX2 bool) {
	fail := guardLabel(c, slow)
	view := c.typedIndexed(v.Args[0], v.Args[1])
	c.typedCases(v, view, true, done, func(kind int32) { c.typedWriteElem(v, kind, 0, fail, slow, inX2) })
	if ssa.TypedKindsOf(v) != 0 {
		view = c.addr(v.Args[0], scratchC)
	}
	x := xScratch2
	if !inX2 {
		x = c.xmm(v.Args[2], xScratch0)
	}
	if x != xScratch0 {
		c.a.SSEOp(amd64.MovAPD, xScratch0, x)
	}
	c.typedOther(v, view, true, slow)
	if c.enc.TypedWrite[0] != 0 {
		c.a.Jmp(done)
	}
}

// typedWrite stores a number in a typed array's element (OpElemWrite),
// converted to its type, then goes on at done; what it does not store --
// a conversion it does not make, a view it does not find in its buffer --
// goes to slow. The value, a double, is in xScratch2 if inX2, else where
// xmm finds v's value operand; again is where the store starts again once Go
// has made the view's copy anew: where
// inX2, the caller makes xScratch2 again there. A site compiled for one
// element type stores it as typedRead reads one: inline if hot, falling
// through to done.
func (c *compiler) typedWrite(v *ssa.Value, done, slow, again amd64.Label, inX2, hot bool) {
	fail := guardLabel(c, slow)
	if c.enc.TypedEpoch == 0 {
		// An encoding with no typed arrays.
		c.a.Jmp(slow)
		return
	}
	kind := ssa.TypedKindOf(v)
	if kind < 0 {
		c.typedIndex(v.Args[0], v.Args[1], fail, &again)
		c.typedWriteOther(v, done, slow, inX2)
		return
	}
	other := c.a.NewLabel()
	at := c.typedElementOf(v.Args[0], v.Args[1], true, kind, typedShift(kind), fail, &again, guardLabel(c, other))
	c.typedWriteElem(v, kind, at, fail, slow, inX2)
	if hot {
		var flags uint8
		if inX2 {
			flags = 1
		}
		c.addCold(amd64Cold{kind: amd64ColdTypedWriteOther, l0: other, l1: done, l2: slow, flags: flags, v: v})
		return
	}
	c.a.Jmp(done)
	c.a.Bind(other)
	c.typedWriteOther(v, done, slow, inX2)
}

// elementCell puts the address of an array's element at the index key names
// in scratchA, failing unless it is within the dense elements and not a hole
// (whose word is the uninitialized marker's). It uses scratchB and scratchC.
func (c *compiler) elementCell(array, key *ssa.Value, fail guardTo) {
	p := c.addr(array, scratchC)
	c.elementLen(p, key, fail)
	fail.jump(amd64.CondBE)
	at := c.elementsFrom(p, key, scratchB)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, at)
	c.a.Load(scratchB, scratchA, 0)
	c.cmpWord(scratchB, c.holeWord())
	fail.jump(amd64.CondE)
}

// elementWord is elementCell that leaves the element's word, in scratchB, and
// not its address.
func (c *compiler) elementWord(array, key *ssa.Value, fail guardTo) {
	p := c.addr(array, scratchC)
	c.elementLen(p, key, fail)
	fail.jump(amd64.CondBE)
	at := c.elementsFrom(p, key, scratchB)
	c.a.LoadIdx(scratchB, scratchB, scratchA, 8, at)
	c.cmpWord(scratchB, c.holeWord())
	fail.jump(amd64.CondE)
}

// storeCell is elementCell for a store of any value (elemStore): a hole
// is stored into as well, as V8's code stores into a holey array's, where
// the array may take an element it has none of (arrayGuards), the cell's
// address in scratchA at found. Holes had each been a call of Go
// (ssa.GoElemStore): AWFY's Storage fills new Array(4) with its trees,
// 5.5 million such stores a run, Havlak 3.6 million. So, where appends, is
// a store at the array's length where it has room, as appendingCall
// appends a number: the length one more, the cell the one past the old
// last element. v is the store, its array v.Args[0]; a cell it does not
// find goes to slow.
func (c *compiler) storeCell(v *ssa.Value, stub, slow, found amd64.Label) {
	array := v.Args[0]
	fail := guardLabel(c, slow)
	// Elements an array literal's arrays share (FlagShared) are written
	// by none of them: Go gives the array a copy of its own first.
	p := c.addr(array, scratchC)
	c.a.TestMem8(p, c.enc.ObjectFlags, c.enc.FlagShared)
	fail.jump(amd64.CondNE)
	protos := c.f.ArrayProtos
	if protos[0].Object == 0 {
		c.elementCell(array, v.Args[1], fail)
		return
	}
	c.elementLen(p, v.Args[1], fail)
	end := c.a.NewLabel()
	c.a.Jcc(amd64.CondBE, end)
	c.addCold(amd64Cold{kind: amd64ColdStoreCellEnd, l0: end, l1: found, l2: slow, l3: stub, v: v})
	at := c.elementsFrom(p, v.Args[1], scratchB)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, at)
	c.a.Load(scratchB, scratchA, 0)
	c.cmpWord(scratchB, c.holeWord())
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
	p := c.addr(array, scratchC)
	c.a.LoadU32(scratchB, p, c.enc.ArrLen)
	c.a.Op(amd64.Cmp, scratchA, scratchB, true)
	fail.jump(amd64.CondNE)
	c.a.LoadU32(scratchB, p, c.enc.ArrElems)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	fail.jump(amd64.CondE)
	c.refToPtr(scratchB, refB)
	c.a.CmpMem(scratchA, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap, false)
	fail.jump(amd64.CondAE)
	c.a.LoadU32(scratchA, p, c.enc.ArrLen) // not the index (appendCellAt)
	c.a.Lea(scratchA, scratchA, 1)
	c.a.Store32(p, c.enc.ArrLen, scratchA)
	c.a.Store32(p, c.enc.ArrArrayLen, scratchA)
	c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchA)
	c.a.LeaIdx(scratchA, scratchB, scratchA, 8, -8)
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
	w := c.gpr(x, scratchA)
	c.exoticState(w, c.enc.ClassCursor, c.enc.IterState, guard)
	c.a.CmpMem8(scratchB, c.enc.IterDone, 0)
	c.a.Jcc(amd64.CondNE, ok)
	c.a.LoadU32(scratchC, scratchB, c.enc.IterArr)
	c.a.Op(amd64.Test, scratchC, scratchC, false)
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
		c.a.CmpMem8(scratchC, 0, 0)
		guard.jump(amd64.CondE)
	}
	c.a.Bind(ok)
	c.iterRelease()
	if closed != noLabel {
		// A cursor Go closed is no array's, which iterRelease gives back.
		c.a.Bind(closed)
	}
}

// cursorOf is ssa.OpCursorOf: its operand an object of the cursors' class, as iterStep finds a cursor, or v's exit. A
// step the guard is for (CallSite's Cursor) is made natively only where the
// cursor's state is known (IterState), and so is the guard.
func (c *compiler) cursorOf(v *ssa.Value, guard guardTo) {
	if c.enc.IterState == 0 {
		return
	}
	x := v.Args[0]
	if forInCursor(x, c.enc) {
		return // one always, whose step finds its state itself (forInState)
	}
	w := c.gpr(x, scratchA)
	c.heapCmpTag(w, scratchC, c.enc.TagObject)
	guard.jump(amd64.CondNE)
	c.objectAddr(scratchC, w)
	c.a.CmpMem8(scratchC, c.enc.ObjectClass, c.enc.ClassCursor)
	guard.jump(amd64.CondNE)
	c.heapExoticDataAt(scratchB, scratchC)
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
			// Typed code's raw float64 slot, its word's bits.
			base, disp := c.slotAddr(v.Aux, scratchA)
			c.a.LoadSD(xScratch0, base, disp)
			c.setX(v, xScratch0)
			break
		}
		d := c.gdst(v)
		base, disp := c.slotAddr(v.Aux, d)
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
		// The cell holds a number throughout: no barrier.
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
		// Aux 2, a captured binding of the function whose reference
		// Const.Bits is, or, Aux 3, of the function its operand is,
		// checked by its code (OpSameCode).
		d := c.gdst(v)
		at := int32(v.Index) * 4
		base := c.hvo(abi.LevelUpvalues)
		if v.Aux == 1 {
			base = c.hvo(abi.LevelCells)
		}
		switch v.Aux {
		case 2:
			c.objectConst(d, v.Const.Bits)
			at += c.enc.FuncCaptures
		case 3:
			c.addrInto(arg(0), d)
			at += c.enc.FuncCaptures
		default:
			c.a.Load(d, c.kvr(), base)
		}
		c.a.LoadU32(d, d, at)
		if c.enc.CheckRefs || d == scratchB {
			c.refToPtr(d, refReg(d))
			c.a.LoadU32(d, d, c.enc.HeaderAux32)
			c.refToPtr(d, refReg(d))
			c.setG(v, d)
			break
		}
		// Both references from one load of the cage's base.
		c.a.Load(scratchB, regCtx, abi.OffCageBase)
		c.a.LoadU32IdxScaled(d, scratchB, d, 3, c.enc.HeaderAux32)
		c.a.LeaIdx(d, scratchB, d, 8, 0)
		c.setG(v, d)
	case ssa.OpConstF64:
		if c.isLazy(v) {
			return
		}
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
		// A value proven a number (ssa.OpNumberF64): its word.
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
			if c.reference(v, v.Args[0], c.enc.TagObject, guardLabel(c, zero)) {
				c.refToPtr(scratchC, refC)
				c.a.Jmp(done)
			}
			c.a.Bind(zero)
			c.movImm(scratchC, 0)
			c.a.Bind(done)
			c.setG(v, scratchC)
			break
		}
		if c.useFlags[v.ID]&directReceiver != 0 {
			c.objectOf(v, int(scratchA), true, c.guardFor(v))
			break
		}
		c.setObjectOf(v, c.guardFor(v))
	case ssa.OpInstanceOf:
		c.instanceOf(v, c.guardFor(v), nil)
	case ssa.OpTypeIs:
		c.typeIs(v, c.guardFor(v), nil)
	case ssa.OpKeyIs:
		c.keyIs(v, nil)
	case ssa.OpSameObject:
		if v.Index == 1 {
			// A typed array of the prototype at Const.Bits.
			p := c.addr(arg(0), scratchA)
			c.a.CmpMem8(p, c.enc.ObjectClass, c.enc.ClassTypedArray)
			guard.jump(amd64.CondNE)
			c.loadProtoPlainAt(scratchB, p, scratchC)
			c.cmpWord(scratchB, v.Const.Bits)
			guard.jump(amd64.CondNE)
			break
		}
		if o := arg(0); c.knownObject(o) {
			if c.methodIs(o.Args[0], v.Const.Bits) {
				break
			}
			c.cmpWord(c.gpr(o.Args[0], scratchA), c.enc.TagObject|v.Const.Bits)
		} else {
			c.cmpObject(o, v.Const.Bits)
		}
		guard.jump(amd64.CondNE)
	case ssa.OpSameCode:
		// A function whose closure runs the site's function in its
		// template's environment and realm: byCode's check, as a guard.
		// Loads alone.
		c.codeIs(c.addr(arg(0), scratchC), v.Calls()[0], guard)
		guard.jump(amd64.CondNE)
	case ssa.OpUnbound:
		// A function whose data does not say it is bound.
		c.heapFuncDataAt(scratchB, c.addr(arg(0), scratchC), scratchC, guard)
		c.a.CmpMem8(scratchB, int32(c.enc.FuncBound), 0)
		guard.jump(amd64.CondNE)
	case ssa.OpHolderCell:
		if c.isLazy(v) {
			break // the following load supplies the method
		}
		// A prototype's property, of the receiver the code does not make
		// (ssa's escape.go): the chain from its prototype on, as a read's
		// holders are checked (holder), then the last one's table.
		c.protoChain(v.Holders().List(), guard, false)
		c.heapObjPropsPtr(scratchA, scratchA)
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
		c.addrInto(arg(0), scratchA)
		known := c.a.NewLabel()
		if id := uint32(v.Const.Bits >> 32); id != 0 {
			c.a.CmpMem32Imm(scratchA, c.enc.HeaderAux32, int32(id))
			c.a.Jcc(amd64.CondE, known)
		}
		c.keyAt(v, guard)
		c.a.Bind(known)
		c.heapObjPropsPtr(scratchB, scratchA)
		c.a.Load(scratchC, scratchB, int32(v.Index)*c.enc.ValueSize)
		c.cmpWord(scratchC, c.enc.TagObject|uint64(uint32(v.Const.Bits)))
		guard.jump(amd64.CondNE)
	case ssa.OpAccessorIs:
		// The cell's accessor pair, and its getter's or its setter's
		// function.
		p := c.gpr(arg(0), scratchA)
		c.a.Load(scratchC, p, c.enc.NumOffset)
		c.heapCmpTag(scratchC, scratchB, c.enc.TagAccessor)
		guard.jump(amd64.CondNE)
		c.valueToPtr(scratchC, scratchC)
		at := c.enc.AccessorGetter
		if v.Index == 1 {
			at = c.enc.AccessorSetter
		}
		c.a.LoadU32(scratchC, scratchC, at)
		c.cmpWord(scratchC, v.Const.Bits)
		guard.jump(amd64.CondNE)
	case ssa.OpAccessorFn:
		// The accessor pair's getter or setter, for the call right after it
		// (ssa.CallSite's FromPair): kept as a call's callee checked by its
		// code is (byCode).
		p := c.gpr(arg(0), scratchA)
		none, found := c.a.NewLabel(), c.a.NewLabel()
		c.a.Load(scratchC, p, c.enc.NumOffset)
		c.heapCmpTag(scratchC, scratchB, c.enc.TagAccessor)
		c.a.Jcc(amd64.CondNE, none)
		c.valueToPtr(scratchC, scratchC)
		at := c.enc.AccessorGetter
		if v.Index == 1 {
			at = c.enc.AccessorSetter
		}
		c.a.LoadU32(scratchC, scratchC, at)
		c.a.Jmp(found)
		c.a.Bind(none)
		c.movImm(scratchC, 0)
		c.a.Bind(found)
		c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), scratchC)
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
	case ssa.OpNewTarget:
		c.newTarget(v)
	case ssa.OpBigElemRead:
		c.bigElemRead(v, c.guardFor(v))
	case ssa.OpBigElemWrite:
		c.bigElemWrite(v, c.guardFor(v))
	case ssa.OpConstI64:
		d := c.gdst(v)
		c.movImm(d, numberConst(v.Const.Bits))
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
		c.a.ShiftImm(amd64.Shr, scratchA, 3, true)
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
		if c.reference(v, v.Args[0], c.enc.TagSymbol, guard) {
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
		c.addColdFunc(func() {
			c.a.Bind(deep)
			if !c.reference(v, v.Args[0], c.enc.TagObject, guard) {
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
				r := c.addr(v.Args[0], scratchA)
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
		c.pairAt = c.property(v, c.guardFor(v))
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
		c.cmpObject(arg(0), v.Const.Bits)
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
		c.codeIs(c.addr(arg(0), scratchC), v.Calls()[0], guardLabel(c, miss))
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
			c.objectConst(scratchA, v.Const.Bits)
			c.heapObjPropsPtr(scratchA, scratchA)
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
			c.movImm(scratchA, numberConst(1<<(v.Key&63)))
			c.a.Op(amd64.Test, scratchB, scratchA, true)
			guard.jump(amd64.CondNE)
			c.a.Bind(unshadowed)
		}
		if v.Op == ssa.OpBindingCell {
			c.objectConst(scratchA, v.Const.Bits)
		} else {
			c.a.Load(scratchA, regCtx, abi.OffGlobal)
			c.a.Op(amd64.Test, scratchA, scratchA, true)
			guard.jump(amd64.CondE)
			c.refToPtr(scratchA, refA)
		}
		c.keyAt(v, guard)
		c.a.TestMem8(scratchB, int32(v.Index)*c.enc.KeySize+c.enc.PropertyFlags, c.enc.PropNotData|c.enc.PropUninit)
		guard.jump(amd64.CondNE)
		c.heapObjPropsPtr(scratchA, scratchA)
		c.a.OpImm(amd64.Add, scratchA, int32(v.Index)*c.enc.ValueSize, true)
		c.setG(v, scratchA)
	case ssa.OpLexCell:
		// The script-level lexical bindings' object, where the global
		// scope is the realm's; then the binding where it was, the
		// name's, and out of its temporal dead zone.
		c.a.Load(scratchA, regCtx, abi.OffGlobalLex)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		guard.jump(amd64.CondE)
		c.refToPtr(scratchA, refA)
		c.keyAt(v, guard)
		c.heapObjPropsPtr(scratchA, scratchA)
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
		c.heapCmpTag(c.gpr(arg(0), scratchA), scratchB, c.enc.TagString)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchA, regCtx, abi.OffStringProto)
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		guard.jump(amd64.CondE)
		c.refToPtr(scratchA, refA)
		c.a.LoadU32(scratchB, scratchA, c.enc.HeaderAux32)
		c.a.Load(scratchC, regCtx, abi.OffStringShape)
		c.a.Op(amd64.Test, scratchC, scratchC, true)
		guard.jump(amd64.CondE)
		c.a.LoadU32(scratchC, scratchC, c.enc.ShapeRecordID)
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		guard.jump(amd64.CondE)
		c.a.Op(amd64.Cmp, scratchB, scratchC, false)
		guard.jump(amd64.CondNE)
		c.heapObjPropsPtr(scratchA, scratchA)
		c.a.Load(scratchB, regCtx, abi.OffCharCodeAtOffset)
		c.a.Op(amd64.Add, scratchA, scratchB, true)
		c.setG(v, scratchA)
	case ssa.OpStringProp:
		// A string's method where String.prototype has it, its shape the
		// one the code was compiled for, which says where; or another
		// primitive's where the prototype the realm fixed for it has it: a
		// BigInt's, short or heap-tagged; a number's, below NumberLimit; a
		// boolean's, true's or false's. Where a prototype of the kind's has
		// it, the holders from the kind's prototype on are checked as a
		// read's are (protoChain), the last's table read.
		var chain []ssa.Holder
		if h := v.Holders(); h != nil {
			chain = h.List()
		}
		switch w := c.gpr(arg(0), scratchA); v.Primitive() {
		case ssa.PrimitiveBigInt:
			ok := c.a.NewLabel()
			c.cmpWord(w, c.enc.ShortBigBase)
			c.a.Jcc(amd64.CondAE, ok)
			c.heapCmpTag(w, scratchB, c.enc.TagHeapBigInt)
			guard.jump(amd64.CondNE)
			c.a.Bind(ok)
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
			c.heapCmpTag(w, scratchB, c.enc.TagString)
			guard.jump(amd64.CondNE)
			if len(chain) == 0 {
				c.a.Load(scratchA, regCtx, abi.OffStringMethods)
				c.a.Op(amd64.Test, scratchA, scratchA, true)
				guard.jump(amd64.CondE)
			}
		}
		if len(chain) != 0 && c.chainDep(chain[0]) {
			// Where the code was compiled for, by the chain's validity cell.
			c.objectConst(scratchA, uint64(chain[len(chain)-1].Object))
			c.stringPropAt(v)
			break
		}
		if len(chain) != 0 {
			c.protoChain(chain[:len(chain)-1], guard, false)
			c.objectConst(scratchA, uint64(chain[len(chain)-1].Object))
		} else {
			c.refToPtr(scratchA, refA)
		}
		c.a.LoadU32(scratchB, scratchA, c.enc.HeaderAux32)
		if id := c.constShapeID(uintptr(v.Const.Bits)); id != 0 {
			c.a.OpImm(amd64.Cmp, scratchB, int32(id), false)
			guard.jump(amd64.CondNE)
		} else {
			c.movImm(scratchC, v.Const.Bits)
			c.a.LoadU32(scratchC, scratchC, c.enc.ShapeRecordID)
			c.a.Op(amd64.Test, scratchC, scratchC, false)
			guard.jump(amd64.CondE)
			c.a.Op(amd64.Cmp, scratchB, scratchC, false)
			guard.jump(amd64.CondNE)
		}
		c.movImm(scratchC, v.Const.Bits)
		c.a.Load(scratchB, scratchC, c.enc.ShapeKeys)
		c.a.LoadU32(scratchB, scratchB, int32(v.Index)*c.enc.KeySize+c.enc.PropertyKey)
		c.a.OpImm(amd64.Cmp, scratchB, int32(v.NameKey()), false)
		guard.jump(amd64.CondNE)
		c.stringPropAt(v)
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
		c.storeImm(c.kvr(), c.hvo(abi.LevelLoop), numberConst(v.Const.Bits), scratchA)
	case ssa.OpFreeze:
		c.freeze(v)
	case ssa.OpForInDone:
		c.forInDone(v)
	case ssa.OpLoadCell:
		d := c.gdst(v)
		if cell := arg(0); c.pairedCell(cell) {
			if c.useFlags[cell.ID]&methodWord != 0 {
				c.movImm(d, c.enc.TagObject|uint64(cell.Holders().Method))
			} else if c.useFlags[cell.ID]&selectedMethod != 0 {
				c.a.MovRR(d, scratchA)
			} else if c.useFlags[cell.ID]&indexedTable != 0 {
				c.a.Load(scratchB, regCtx, abi.OffCageBase)
				c.a.LoadIdx(d, scratchB, scratchA, 8, 0)
			} else {
				c.a.Load(d, scratchA, c.pairAt+c.enc.NumOffset)
			}
			c.setG(v, d)
			break
		} else if c.elemWord(cell) {
			c.a.MovRR(d, scratchB) // which the guard left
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
		c.element(arg(0), arg(1), c.guardFor(v))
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
		if c.elemWord(v) {
			c.elementWord(arg(0), arg(1), fail)
			c.a.Bind(done)
			break
		}
		c.elementCell(arg(0), arg(1), fail)
		c.a.Bind(done)
		c.setG(v, scratchA)
	case ssa.OpElemStore:
		c.elemStore(v)
	case ssa.OpElemWrite:
		done, typed := c.a.NewLabel(), c.a.NewLabel()
		slow := c.stubLabel(v.State, exitKind(v.Aux))
		if c.enc.CallGo != 0 {
			// Any other store Go makes if it can (ssa.GoElemWrite): the
			// array, the key and the value in the context's GoArgs.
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
		fresh := v.Index == ssa.StoreFresh
		if !fresh && !untyped(v) {
			c.addCold(amd64Cold{kind: amd64ColdElemWriteTyped, l0: typed, l1: done, l2: slow, v: v})
			c.typedArray(arg(0), typed)
		}
		if fresh {
			c.indexBounded(arg(1), fail)
			// The new cell holds a hole: writing the number's word is all,
			// as for an existing numeric element.
			c.freshCell(arg(0), fail)
			if x := arg(2); exactF64(x) {
				c.a.StoreSD(scratchA, c.enc.NumOffset, c.xmm(x, xScratch0))
			} else {
				c.boxF64(c.xmm(x, xScratch0), scratchB)
				c.a.Store(scratchA, c.enc.NumOffset, scratchB)
			}
		} else {
			// Shared elements (FlagShared) are Go's to copy before the store.
			p := c.addr(arg(0), scratchC)
			c.a.TestMem8(p, c.enc.ObjectFlags, c.enc.FlagShared)
			fail.jump(amd64.CondNE)
			var at int32
			if c.useFlags[v.ID]&readSlot != 0 {
				key := arg(1)
				if key.Type == ssa.Float64 && key.Op != ssa.OpConstF64 {
					c.a.Cvttsd2si(scratchA, c.xmm(key, xScratch0))
				} else if _, ok := dispIndex(key); !ok {
					c.indexBounded(key, fail)
				}
				at = c.elementsFrom(p, key, scratchC)
			} else {
				at = c.elementPtr(p, arg(1), fail)
			}
			if x := arg(2); exactF64(x) {
				c.a.MovQFromX(scratchB, c.xmm(x, xScratch0))
			} else {
				c.boxF64(c.xmm(x, xScratch0), scratchB)
			}
			c.elementStore(at)
		}
		c.a.Bind(done)
	case ssa.OpBoxF64:
		d := c.gdst(v)
		if x := arg(0); exactF64(x) {
			// An integer's number is no NaN.
			c.a.MovQFromX(d, c.xmm(x, xScratch0))
		} else {
			c.boxF64(c.xmm(x, xScratch0), d)
		}
		c.setG(v, d)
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
		c.looseNullish(v, nil)
	case ssa.OpEqTagged, ssa.OpEqWord:
		c.eqTagged(v, c.guardFor(v), nil)
	case ssa.OpNot:
		c.a.MovRR32(scratchA, c.gpr(arg(0), scratchA))
		c.a.OpImm(amd64.Xor, scratchA, 1, false)
		c.setG(v, scratchA)
	case ssa.OpToInt32:
		d := c.gdst(v)
		c.toInt32(v, d)
		c.setG(v, d)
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
		d := c.xdst(v)
		c.intToF64(d, c.gpr(arg(0), scratchA), false)
		c.setX(v, d)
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
// object with [[IsHTMLDDA]].
func (c *compiler) looseNullish(v *ssa.Value, to *target) {
	a := v.Args[0]
	t := c.tests(to, false)
	w := c.gpr(a, scratchB)
	if to != nil && loopNullish(v) {
		// The object path still tests [[IsHTMLDDA]]. Only primitives
		// need the comparisons with null and undefined.
		primitive := c.a.NewLabel()
		c.heapCmpTag(w, scratchA, c.enc.TagObject)
		c.a.Jcc(amd64.CondNE, primitive)
		other := t.no
		if c.useFlags[v.ID]&loopObject != 0 {
			other = c.stubLabel(v.State, exitKind(v.Aux))
		}
		c.addCold(amd64Cold{kind: amd64ColdNullish, r: w, l0: primitive, l1: t.yes, l2: other})
	} else {
		for _, word := range []uint64{c.enc.Null, c.enc.Undefined} {
			c.cmpWord(w, word)
			c.a.Jcc(amd64.CondE, t.yes)
		}
		c.heapCmpTag(w, scratchA, c.enc.TagObject)
		c.a.Jcc(amd64.CondNE, t.no)
	}
	c.valueToPtr(scratchC, w)
	c.a.TestMem8(scratchC, c.enc.ObjectFlags, c.enc.FlagHTMLDDA)
	c.jumpIf(t, amd64.CondNE)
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
func (c *compiler) strictConst(v *ssa.Value, to *target) bool {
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
	if c.heapNoRef(x) {
		c.jumpTo(t, no)
		c.setBool(v, to, t, 1)
		return true
	}
	w := c.gpr(x, scratchA)
	tmp := scratchA
	if w == scratchA {
		tmp = scratchB
	}
	c.heapCmpTag(w, tmp, c.enc.TagString)
	c.a.Jcc(amd64.CondNE, no)
	// Most comparisons end at the length, asked for before the string's
	// address is made: a switch compares with each of its cases.
	c.a.MovRR32(scratchC, w)
	c.a.Load(scratchA, regCtx, abi.OffCageBase)
	c.a.CmpIdx32Imm8(scratchA, scratchC, 8, c.enc.StrLength, int8(len(k)))
	c.a.Jcc(amd64.CondNE, no)
	if len(k) > 0 {
		c.a.LeaIdx(scratchC, scratchA, scratchC, 8, 0)
		again, rope := c.a.NewLabel(), c.a.NewLabel()
		c.a.Bind(again)
		c.a.LoadU8(scratchA, scratchC, c.enc.HeaderKind)
		c.a.OpImm(amd64.Cmp, scratchA, int32(c.enc.KindFlatASCII), false)
		c.a.Jcc(amd64.CondNE, c.thinString(scratchC, scratchA, again, rope))
		chunk := func(at, size int) {
			var u uint64
			for i := size - 1; i >= 0; i-- {
				u = u<<8 | uint64(k[at+i])
			}
			text := c.enc.StringHdrSize + int32(at)
			switch size {
			case 8:
				c.a.Load(scratchA, scratchC, text)
				c.cmpWord(scratchA, numberConst(u))
			case 4:
				c.a.LoadU32(scratchA, scratchC, text)
				c.a.OpImm(amd64.Cmp, scratchA, int32(uint32(u)), false)
			case 2:
				c.a.LoadU16(scratchA, scratchC, text)
				c.a.OpImm(amd64.Cmp, scratchA, int32(u), false)
			default:
				c.a.LoadU8(scratchA, scratchC, text)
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

// eqTagged is OpEqTagged: x == y or x === y by the two 8-byte NaN-boxed
// words. Equal bit patterns are equal unless NaN; unequal bit patterns
// compare numbers (+0/-0) inline, and delegate distinct-Ref Strings,
// HeapBigInts, and loose coercions to cold paths or GoEqual.
func (c *compiler) eqTagged(v *ssa.Value, guard guardTo, to *target) {
	if (v.Op == ssa.OpEqWord || v.Index == 1) && c.strictConst(v, to) {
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
	// Equal 64-bit words: a number (NaN unequal to itself), or any
	// non-number 8-byte Value (oddball, same-Ref object/string/symbol/
	// HeapBigInt, or same ShortBigInt) which always equals itself.
	c.cmpWord(wx, abi.NumberLimit)
	c.a.Jcc(amd64.CondB, number)
	c.a.Jmp(yes)
	c.a.Bind(number)
	c.a.MovQToX(xScratch0, wx)
	c.a.SSEOp(amd64.UcomiSD, xScratch0, xScratch0)
	c.a.Jcc(amd64.CondP, no)
	c.a.Jmp(yes)
	// Unequal 64-bit words.
	c.a.Bind(differ)
	if v.Op == ssa.OpEqWord || v.Index == 1 {
		// Strict === of unequal 64-bit words: equal only for +0/-0
		// ((wx|wy)<<1 == 0) or two distinct-Ref Strings or HeapBigInts.
		// All numbers, oddballs, and TagObject values are strictly below
		// TagString, so only >= TagString jumps to the cold same-tag check.
		sameTag := c.a.NewLabel()
		c.addCold(amd64Cold{kind: amd64ColdEqStringUnits, v: v, l0: sameTag, l1: exit, l2: yes, l3: no, flags: 1})
		if c.enc.TagString < c.enc.TagHeapBigInt {
			c.cmpWord(wx, c.enc.TagString)
			c.a.Jcc(amd64.CondAE, sameTag)
		} else {
			c.a.MovRR(scratchC, wx)
			c.a.Op(amd64.Xor, scratchC, wy, true)
			c.a.ShiftImm(amd64.Shr, scratchC, 32, true)
			c.a.Jcc(amd64.CondE, sameTag)
		}
		c.a.MovRR(scratchC, wx)
		c.a.Op(amd64.Or, scratchC, wy, true)
		c.a.Op(amd64.Add, scratchC, scratchC, true)
		c.jumpIf(t, amd64.CondE)
		c.setBool(v, to, t, 1)
		return
	}
	// Loose == of unequal bit patterns: two numbers compare as numbers;
	// null/undefined/HTMLDDA, booleans, distinct objects/symbols, and
	// distinct strings go to amd64ColdEqLoose.
	loose, units := c.a.NewLabel(), c.a.NewLabel()
	c.addCold(amd64Cold{kind: amd64ColdEqLoose, v: v, l0: loose, l1: exit, l2: yes, l3: no, l4: units})
	c.addCold(amd64Cold{kind: amd64ColdEqStringUnits, v: v, l0: units, l1: exit, l2: yes, l3: no})
	c.cmpWord(wx, abi.NumberLimit)
	c.a.Jcc(amd64.CondAE, loose)
	c.cmpWord(wy, abi.NumberLimit)
	c.a.Jcc(amd64.CondAE, loose)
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
	// true unless it is Annex B's [[IsHTMLDDA]]; null.
	for _, w := range [2]struct {
		word uint64
		to   amd64.Label
	}{{c.enc.True, yes}, {c.enc.False, no}} {
		c.cmpWord(r, w.word)
		c.a.Jcc(amd64.CondE, w.to)
	}
	notObject := c.a.NewLabel()
	c.heapCmpTag(r, scratchA, c.enc.TagObject)
	c.a.Jcc(amd64.CondNE, notObject)
	c.valueToPtr(scratchC, r)
	c.a.TestMem8(scratchC, c.enc.ObjectFlags, c.enc.FlagHTMLDDA)
	c.a.Jcc(amd64.CondNE, no)
	c.a.Jmp(yes)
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
func (c *compiler) toInt32(v *ssa.Value, dst amd64.Reg) {
	xv := v.Args[0]
	if v.Aux == ssa.ToInt32Exact {
		// An int32's number (ssa.ToInt32Exact): truncated.
		c.a.Cvttsd2si(scratchA, c.xmm(xv, xScratch0))
		c.a.MovRR32(dst, scratchA)
		return
	}
	slow, back := c.a.NewLabel(), c.a.NewLabel()
	x := c.xmm(xv, xScratch0)
	c.a.Cvttsd2si(scratchA, x)
	// Subtracting one overflows only for CVTTSD2SI's indefinite result.
	c.a.OpImm(amd64.Cmp, scratchA, 1, true)
	c.a.Jcc(amd64.CondO, slow)
	c.a.Bind(back)
	c.a.MovRR32(dst, scratchA)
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
					c.movImm(scratchC, numberConst(m))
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
					c.movImm(scratchB, numberConst(m))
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

// storeSaves stores what native call v saves of its registers (savesOf), but
// what the frame holds throughout (frameResident), to its slots, which v's
// state names as the words' places while the call runs. Every register is
// left as it was.
func (c *compiler) storeSaves(v *ssa.Value) {
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.frame != 0:
		case sv.float:
			c.spillStoreSD(sv.slot, amd64.XReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, amd64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, amd64.Reg(sv.reg))
		}
	}
}

// frameCall is a call made from inlined frames whose call of Go writes its
// state (frameCallOut): the state and the records callState took
// from callScratch.out, which stand until the end of emission.
type frameCall struct {
	v    *ssa.Value
	st   *abi.CallState
	recs []callRecord
	// late says that every way to the call of Go leaves the native one past
	// where it has written all of it: noted for checkWays alone.
	late bool
}

// frameCallOut writes, where v is a call made from inlined frames whose
// native path describes its state (frameCalls), that state's records and
// its address in the context (abi.Context's CallState), as the native path
// writes them, for the call of Go to find the frames the call is made from
// by (the VM's jitGoFrameCall). Without it, Go had read the word as the
// last call the run's levels made left it: every level runs in the run's
// context, and a callee's call had written it over. The registers the call
// saves, which the state reads in their slots, it stores first: most ways to
// the call of Go leave the native one before it has.
func (c *compiler) frameCallOut(v *ssa.Value) {
	for _, fc := range c.cs.frameCalls {
		if fc.v == v {
			c.goFrames = fc.st
			if fc.late {
				return
			}
			c.storeSaves(v)
			c.callRecords(v, fc.recs)
			c.movImm(scratchA, uint64(uintptr(unsafe.Pointer(fc.st))))
			c.a.Store(regCtx, abi.OffCallState, scratchA)
			return
		}
	}
}
