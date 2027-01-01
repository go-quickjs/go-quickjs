package mir

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// arm64's fixed registers. SP, X18 (the platform's), X28 (Go's g), X29 (the
// frame pointer) and X30 (the link register) are never touched; X27 is the
// encoder's temporary.
const (
	a64Ctx    = arm64.Reg(0)
	a64Locals = arm64.Reg(1)
	a64Stack  = arm64.Reg(2)
	a64A      = arm64.Reg(15)
	a64B      = arm64.Reg(16)
	a64C      = arm64.Reg(17)
	a64Cage   = arm64.Reg(25)
	a64D      = arm64.Reg(26)
	a64F0     = arm64.FReg(0)
	a64F1     = arm64.FReg(1)
	a64F2     = arm64.FReg(2)
)

// A native call's registers, as amd64's (callRet...): at its callee's call
// entry, where it returns to, the callee's closure and its link; at its
// return, the result, and where it goes on in a64CallLink.
const (
	a64CallRet     = a64A
	a64CallClosure = a64C
	a64CallLink    = a64B
	// a64Depth is amd64's regDepth: a native call's callee's depth.
	a64Depth  = arm64.Reg(20)
	a64RetNum = a64A
)

// a64Compiler is arm64's code generator over the shared core. It follows
// amd64's (amd64.go) step for step; where the two differ, the comments say
// why.
type a64Compiler struct {
	*core
	a *arm64.Asm
	// popEmpty and popEmptyUsed are amd64's.
	popEmpty     arm64.Label
	popEmptyUsed bool
	pairBase     arm64.Reg // base of the last paired property load
	// consts are the words every context holds (abi.Context's Consts).
	consts  [abi.NumConsts]uint64
	labels  []arm64.Label // by block ID
	stubs   map[stubKey]arm64.Label
	stubAt  []int
	stubFor []a64Stub
	// cold is amd64's: a closure, or nil for the next of coldItems.
	cold []coldEntry
	// numberStr, numberUsed and numberAt are amd64's.
	numberStr, numberInt32 arm64.Label
	numberUsed             bool
	numberAt               *ssa.Value
	// addAt and addDone are amd64's.
	addAt   *ssa.Value
	addDone arm64.Label
	// cursorGuard and cursorEnd are amd64's, the word left in B.
	cursorGuard *ssa.Value
	cursorEnd   int
	// stringAddStr and stringAddUsed are amd64's.
	stringAddStr  arm64.Label
	stringAddUsed bool
	// stringForm and stringFormUsed are amd64's.
	stringForm     arm64.Label
	stringFormUsed bool
	// callV, callTop and allocDone are amd64's.
	callV     *ssa.Value
	callTop   arm64.Label
	callSkip  int
	allocDone arm64.Label
	// genDone is amd64's: where a generator a loop's step resumed natively
	// goes once it finishes (genFinish).
	genDone     arm64.Label
	genDoneUsed bool
	// tail is where exits that filled records go (recordsTail), if any
	// does; recorded marks the exit being emitted as one.
	tail               arm64.Label
	tailUsed, recorded bool
	// table is where exits that leave their frames to Go go (tableExit),
	// if any does, with exits their descriptions.
	table     arm64.Label
	tableUsed bool
	exits     []*abi.ExitDescriptor
	// probe and probeUsed are amd64's.
	probe     [2]arm64.Label
	probeUsed [2]bool
	// ret and resume are amd64's.
	ret                 arm64.Label
	retUsed, resumeUsed bool
	// lazy is the lazy exit routine's label (lazyExit), where a deep
	// call in tail position made natively returns to (tailReturn).
	lazy     arm64.Label
	lazyUsed bool
	// keepHdr is amd64's: the exits' routine that keeps the header.
	keepHdr     arm64.Label
	keepHdrUsed bool
	// conts are amd64's: the native calls' continuations and lazy
	// prefixes (a64Cont).
	conts []a64Cont
	// joinLeft is amd64's (joinCheck).
	joinLeft     arm64.Label
	joinLeftUsed bool
	// retTail is amd64's (returnFast).
	retTail     arm64.Label
	retTailUsed bool
	// calling, goFails, goCatch, goCatches and catches are amd64's.
	calling     arm64.Label
	callingUsed bool
	goFails     []a64GoFail
	goCatch     arm64.Label
	goCatches   []a64GoFail
	catches     []a64CatchStub
	goBuiltin   uintptr
	live        arm64.Label
	liveUsed    bool
	// bigLive, bigLiveUsed and goCallBig are amd64's.
	bigLive                arm64.Label
	bigLiveUsed, goCallBig bool
	// saving is the routine every call of Go that saves every register
	// shares (goSaving), if any makes one.
	saving      arm64.Label
	savingUsed  bool
	growing     arm64.Label // as amd64's
	growingUsed bool
	// stubSaving and stubSavingUsed are amd64's.
	stubSaving     arm64.Label
	stubSavingUsed bool
	// refStoring is the routine of the stores storeRef makes (refStore).
	refStoring     arm64.Label
	refStoringUsed bool
	// rememberObj and elemBarrier are the shared StickyImmix write-barrier
	// routines under EngineHeap (arm64_heap.go).
	rememberObj, elemBarrier         arm64.Label
	rememberObjUsed, elemBarrierUsed bool
	// typedWay are the code's ways to the process's routines for a typed
	// array's element, its read and its write, each for a site that learns
	// and for one that does not (typedOther).
	typedWay     [4]arm64.Label
	typedWayUsed [4]bool
	// appending is the routine the element writes Go makes share where a
	// number at an array's length may be appended natively
	// (appendingCall), as amd64's.
	appending     arm64.Label
	appendingUsed bool
	// entered, enteredAt and enteredAtSet are amd64's.
	entered      *ssa.Block
	enteredAt    arm64.Label
	enteredAtSet bool
	bodyAt       arm64.Label
	bodyAtSet    bool
	// The C2 loops' and budget loops' state and tables, amd64's, and
	// c2Jumps the assembler's branches (Branches).
	c2Rts           []a64C2Rt
	c2Due, c2DueSet arm64.Label
	c2DueMade       bool
	// c2FormOf, c2FormIs and c2FormSet keep c2Form's last answer.
	c2FormOf, c2FormIs    int
	c2FormSet             bool
	c2Wants, c2CatchWants []int32
	c2Out                 bool
	c2St                  int32
	// coldFrom is where the cold paths the cold path being emitted
	// appends start (giveCold), or -1.
	coldFrom       int
	budgetsChecked bool
	c2Bad          []bool
	wayMarks       *arm64Ways // as amd64's
	c2Binds        []arm64.Label
	c2Leaves       []int32
	c2Jumps        []arm64.Jump
	c2Line         []c2Mark
	c2StubAt       []c2StubOf
	c2Wraps        []a64C2Wrap
	c2WrapAt       []a64C2WrapPos
	c2Tags         []int32
	// budget, budgetCold, budgetStubs and budgetReal are amd64's.
	budget     int
	budgetCold int
	// coldBudget is, by its index in cold, the budget a cold path is
	// emitted with (setBudget), or noBudget where it takes the one in force
	// when it is.
	coldBudget  []int
	budgetStubs map[budgetStub]arm64.Label
	budgetReal  map[arm64.Label]arm64.Label
	// coldItems and coldNext are amd64's: the k-th nil entry
	// of cold is coldItems[k], emitted in cold's order (runCold).
	coldItems []a64Cold
	coldNext  int
}

// a64ColdKind is amd64ColdKind for arm64's cold paths.
type a64ColdKind uint8

const (
	a64ColdBudgetFlush a64ColdKind = iota
	a64ColdBudgetStub
	a64ColdPropMissBool
	a64ColdTypedStaleArray
	a64ColdTypedReadOther
	a64ColdTypedWriteOther
	a64ColdElemReadTyped
	a64ColdElemReadArray
	a64ColdElemCellSlow
	a64ColdElemWriteSlow
	a64ColdElemWriteArray
	a64ColdElemWriteTyped
	a64ColdElemStoreTyped
	a64ColdInlineBarrier
	a64ColdElemStoreBarrier
	a64ColdElemStoreSlow
	a64ColdStoreCellEnd
	a64ColdStoreCellHole
	a64ColdGoCall
	a64ColdCallEntryRaise
	a64ColdEntryPoll
	a64ColdEdgePollBudget
	a64ColdEdgePoll
	a64ColdLeafFail
	a64ColdPoolRefill
	a64ColdGrow
	a64ColdToInt32
	a64ColdGoRestore
	a64ColdHolderMega
	a64ColdHolderScan
	a64ColdLengthTyped
	a64ColdLengthArgs
	a64ColdLengthStale
	a64ColdEqGo
	a64ColdEqStringUnits
	a64ColdEqLoose
	a64ColdStringUnitGo
	a64ColdStringUTF8
	a64ColdStringForm
	a64ColdThinString
	a64ColdThreeByteUnit
	a64ColdPopEmpty
	a64ColdPushGrow
	a64ColdPropNone
	a64ColdPropPrim
	a64ColdBranchEdge
	a64ColdNullish
	a64ColdMegaProbe
	a64ColdStoreByFlag
	a64ColdLinkTo
	a64ColdWindowLeft
	a64ColdStrictRope
	a64ColdPropScan
	a64ColdTailSelf
	a64ColdTailGoBuiltin
	a64ColdTailPoll
	a64ColdTailLink
	a64ColdTailWindowRoot
	a64ColdTailGenericViaFail
	a64ColdTailGenericRoot
	a64ColdStringAddSite
	a64ColdStringAddRoutine
	a64ColdAddNumbers
	a64ColdNumberSite
	a64ColdGoLiveFail
	a64ColdNumberRoutine
	a64ColdKeyFill
	a64ColdModStub
	a64ColdModGo
	a64ColdRandomFill
	a64ColdPowStub
	a64ColdPowGo
	a64ColdStringAbsent
	a64ColdNumberGo
	a64ColdIterClose
	a64ColdWindowHighWater
	a64ColdC2Poll
	a64ColdAddRoom
)

// a64Cold is amd64's amd64Cold: a kind's fields are those of amd64's of
// the same name, but for these, which differ or are named otherwise:
//
//	TypedWriteGeneric  flags != 0, the value in F2
//	GoCall             amd64's CallGo, with no guard and no site: v, op the
//	                   call's word; l1 back; flags != 0 a call through the
//	                   window (goCallWindow)
//	CallResultMarked   amd64's CallKeepMarked
//	PoolRefill         v, op the pool; l1 where Go's refusal goes; l2 the retry
//	ToInt32            v the double; l1 back, its ToInt32 in A
//	ModStub            l1 done; op stub; r, flags the F registers of x and y
//	ModGo              l1 done, l2 stub; r, flags the F registers of x and y
//	NumberGo           v; l1 done; r the F register of the result
//	WindowHighWater    amd64's; i1 a second scratch register
//
// Of amd64's Eq... kinds it has EqGo alone, and no TruthOther.
type a64Cold struct {
	_                  [0]func()
	kind               a64ColdKind
	r                  arm64.Reg
	flags              uint8
	safeAtBlock        bool
	l0, l1, l2, l3, l4 arm64.Label
	i0, i1             int32
	safePos            int32
	op                 uint64
	v                  *ssa.Value
	add                *ssa.PropertyAdd
	b                  *ssa.Block
	site               *ssa.CallSite
}

// a64GoFail is amd64's goFail.
type a64GoFail struct {
	st       *abi.GoCallState
	back, to arm64.Label
}

// a64CatchStub is amd64's catchStub.
type a64CatchStub struct {
	call      *ssa.Value
	state     *ssa.FrameState
	label     arm64.Label
	keep, reg int
	to        *ssa.Block
}

type a64Stub struct {
	key   stubKey
	label arm64.Label
}

// CompileARM64 compiles f for arm64, given the VM's value encoding.
func CompileARM64(f *ssa.Func, enc abi.Encoding) (*Code, error) {
	return compileARM64(nil, f, enc, Settings())
}

// CompileARM64With is CompileARM64 with the switches opts, in place of
// the package's (Settings).
func CompileARM64With(f *ssa.Func, enc abi.Encoding, opts Options) (*Code, error) {
	return compileARM64(nil, f, enc, opts)
}

// arm64GPRs and arm64FPRs are the registers arm64's allocator assigns,
// never changed.
var arm64GPRs, arm64FPRs = func() (gprs, fprs []int) {
	for r := 3; r <= 14; r++ {
		gprs = append(gprs, r)
	}
	for r := 19; r <= 24; r++ {
		gprs = append(gprs, r)
	}
	for r := 3; r <= 31; r++ {
		fprs = append(fprs, r)
	}
	return gprs, fprs
}()

var arm64Regs = registerFile{gprs: arm64GPRs, fprs: arm64FPRs}

func compileARM64(w *Workspace, f *ssa.Func, enc abi.Encoding, opts Options) (*Code, error) {
	var c2Off []int
	for {
		code, off, err := compileARM64Once(w, f, enc, opts, c2Off)
		if err != nil || len(off) == 0 {
			if code != nil {
				code.C2Refused = len(c2Off)
			}
			return code, err
		}
		// As amd64's: loops emitted again, polling in memory.
		c2Off = append(c2Off, off...)
	}
}

// compileARM64Once is amd64's compileAMD64Once.
func compileARM64Once(w *Workspace, f *ssa.Func, enc abi.Encoding, opts Options, c2Off []int) (code *Code, off []int, err error) {
	var k *core
	defer func() {
		if v := recover(); v != nil {
			if e, ok := v.(*AllocationError); ok {
				panic(e)
			}
			if e, ok := v.(error); ok && (errors.Is(e, ErrLayout) || errors.Is(e, ErrNoCallEntry)) {
				// As amd64's: refused, which the VM's tests fail on.
				code, off, err = nil, nil, fmt.Errorf("%w: %w", ErrUnsupported, e)
				return
			}
			if e, ok := v.(error); ok && errors.Is(e, ErrUnsupported) {
				code, off, err = nil, nil, e
				return
			}
			code, off, err = nil, nil, k.recovered(v)
		}
	}()
	k, err = prepare(w, f, enc, opts, arm64Regs)
	if err != nil {
		return nil, nil, err
	}
	var c *a64Compiler
	if w != nil {
		c = &w.arm64.c
	} else {
		c = new(a64Compiler)
	}
	*c = a64Compiler{core: k, consts: enc.ConstWords(), budget: -1, c2St: -1, coldFrom: -1}
	k.c2Off = c2Off
	c.stubAt = k.ints(2 * f.NumStates())
	if w != nil {
		g := &w.arm64
		if g.stubs == nil {
			g.stubs = map[stubKey]arm64.Label{}
		}
		g.a.Reset()
		clear(g.stubs)
		clear(g.budgetStubs)
		clear(g.budgetReal)
		c.a, c.stubs, c.budgetStubs, c.budgetReal, c.stubFor, c.cold = &g.a, g.stubs, g.budgetStubs, g.budgetReal, g.stubFor[:0], g.cold[:0]
		c.coldItems = g.coldItems[:0]
		c.coldBudget = g.coldBudget[:0]
		c.goFails, c.exits, c.conts = g.goFails[:0], g.exits[:0], g.conts[:0]
		c.labels = slices.Grow(g.labels[:0], numBlocks(f))[:numBlocks(f)]
		defer func() {
			g.labels, g.stubFor, g.cold, g.coldBudget = c.labels[:0], c.stubFor[:0], clearFuncs(c.cold), c.coldBudget[:0]
			// As amd64's: the cold items cleared, the budget
			// stubs' maps kept empty, the calls' states let go of.
			clear(c.coldItems)
			clear(c.conts)
			g.coldItems, g.conts = c.coldItems[:0], c.conts[:0]
			if g.budgetStubs == nil {
				g.budgetStubs, g.budgetReal = c.budgetStubs, c.budgetReal
			}
			clear(g.budgetStubs)
			clear(g.budgetReal)
			clear(c.goFails)
			g.goFails = c.goFails
			clear(c.exits)
			g.exits = c.exits[:0]
			if c.c2Bad != nil {
				g.c2Bad, g.c2Binds, g.c2Leaves, g.c2Jumps, g.c2Line = c.c2Bad[:0], c.c2Binds[:0], c.c2Leaves[:0], c.c2Jumps[:0], c.c2Line[:0]
				g.c2StubAt, g.c2Rts, g.c2Wraps, g.c2WrapAt, g.c2Tags = c.c2StubAt[:0], c.c2Rts[:0], c.c2Wraps[:0], c.c2WrapAt[:0], c.c2Tags[:0]
				g.c2Wants, g.c2CatchWants = c.c2Wants[:0], c.c2CatchWants[:0]
			}
		}()
	} else {
		c.a, c.stubs = &arm64.Asm{}, map[stubKey]arm64.Label{}
		c.labels = make([]arm64.Label, numBlocks(f))
	}
	c.a.Narrow(uint(c.opts.NarrowPools))
	c.startWays()
	c2Loops := 0
	if c2 := c.decideC2(); c2 || c.budgetChecks() {
		c.budgetsChecked = c.opts.CheckBudgets || verifyBudgets
		// As amd64's: where each jump goes, checked once the code is
		// emitted (c2Check), a budget in a register's as a C2 loop's.
		n := len(c.c2s) + len(c.budgets)
		if w != nil {
			g := &w.arm64
			c.c2Bad = slices.Grow(g.c2Bad[:0], n)[:n]
			clear(c.c2Bad)
			c.c2Binds, c.c2Leaves, c.c2Jumps, c.c2Line = g.c2Binds[:0], g.c2Leaves[:0], g.c2Jumps[:0], g.c2Line[:0]
			c.c2StubAt, c.c2Rts, c.c2Wraps, c.c2WrapAt, c.c2Tags = g.c2StubAt[:0], g.c2Rts[:0], g.c2Wraps[:0], g.c2WrapAt[:0], g.c2Tags[:0]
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
	for i, b := range emit {
		c.entered = nil
		if f.CallEntry && b == c.entryAt(0) && b.PC < 0 {
			// As amd64's: Go's entry reads the frame's registers and jumps
			// past native callers' entry, which makes them.
			c.setBudget(c.blockCtx(b))
			c.a.Bind(c.labels[b.ID])
			for _, e := range f.Entries {
				if e.Block == b {
					entries[e.PC] = c.a.Len()
				}
			}
			start := c.a.NewLabel()
			c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
			c.a.Load(a64Stack, a64Ctx, abi.OffStack)
			c.a.B(start)
			callAt = c.a.Len()
			c.callEntry()
			c.a.Bind(start)
			body := c.a.NewLabel()
			c.a.Bind(body)
			c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
			c.entered = b
			c.enteredAt, c.enteredAtSet = start, true
			c.bodyAt, c.bodyAtSet = body, true
		} else {
			if f.CallEntry && b == c.entryAt(0) {
				// As amd64's: native callers' entry.
				callAt = c.a.Len()
				c.callEntry()
			}
			// Bound in its loop's context (c2Check).
			c.setBudget(c.blockCtx(b))
			c.a.Bind(c.labels[b.ID])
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
	// As amd64's: at no place.
	c.safePos, c.safeAtBlock = -1, false
	if filled {
		c.filled = filling{cold: c.a.Len()}
	}
	// As amd64's: the exits, their descriptions' room reserved at once.
	if c.opts.TableExits {
		c.reserveExitDescs(len(c.stubFor))
	}
	ws := c.c2SortWraps(0)
	for i := 0; i < len(c.stubFor); i++ {
		s := c.stubFor[i]
		c.c2WrapsFor(ws, s.label)
		c.a.Bind(s.label)
		c.exitTo(s.key.state, s.key.kind)
		if filled {
			c.fillCold()
		}
	}
	stubs, wraps := len(c.stubFor), len(c.c2Wraps)
	// The cold paths, their calls' of Go states' room reserved.
	if n := c.countColdGoStates(); n > 0 {
		c.expectGoStates(n)
	}
	for i := 0; i < len(c.cold); i++ {
		c.coldPath(i)
		if filled {
			c.fillCold()
		}
	}
	// As amd64's: the continuations of calls of Go at handlers.
	for _, k := range c.catches {
		c.a.Bind(k.label)
		c.catchTo(k)
		if filled {
			c.fillCold()
		}
	}
	// Cold code's guards' exits.
	if c.opts.TableExits {
		c.reserveExitDescs(len(c.stubFor) - stubs)
	}
	ws = c.c2SortWraps(wraps)
	for i := stubs; i < len(c.stubFor); i++ {
		s := c.stubFor[i]
		c.c2WrapsFor(ws, s.label)
		c.a.Bind(s.label)
		c.exitTo(s.key.state, s.key.kind)
		if filled {
			c.fillCold()
		}
	}
	// As amd64's: the C2 loops' routines.
	c.c2Routines()
	// Last: cold code's exits may come here too.
	if c.tailUsed {
		c.a.Bind(c.tail)
		c.recordsTail()
	}
	if c.tableUsed {
		c.a.Bind(c.table)
		c.tableExit()
	}
	if c.keepHdrUsed {
		c.a.Bind(c.keepHdr)
		c.keepRoutine()
	}
	lazyAt := -1
	if c.resumeUsed {
		resumeAt = c.a.Len()
		c.resumeCall()
		if !c.lazyUsed {
			c.lazy, c.lazyUsed = c.a.NewLabel(), true
		}
		for _, k := range c.conts {
			c.callMarker(k.index, nil, k.lazy)
			c.a.B(c.lazy)
		}
		lazyAt = c.a.Len()
		c.a.Bind(c.lazy)
		c.lazyExit(abi.ExitLazy)
		if c.joinLeftUsed {
			c.a.Bind(c.joinLeft)
			c.lazyExit(abi.ExitJoinLeft)
		}
	}
	tailAt := -1
	if c.f.TailEntry && c.f.CallEntry && c.entryAt(0) != nil {
		tailAt = c.a.Len()
		c.tailEntry()
	}
	genAt := -1
	if c.f.GenEntry {
		genAt = c.a.Len()
		c.genEntry()
	}
	if c.genDoneUsed {
		c.a.Bind(c.genDone)
		c.genFinish()
	}
	if c.appendingUsed {
		c.a.Bind(c.appending)
		c.appendingCall()
	}
	refStoring := c.refStoringUsed
	if refStoring {
		c.a.Bind(c.refStoring)
		c.refStoringCall()
	}
	if c.liveUsed {
		c.a.Bind(c.live)
		c.liveCall(c.enc.CallGo)
	}
	if c.bigLiveUsed {
		// As amd64's: a call the leaf has given up goes the way any other
		// does.
		c.a.Bind(c.bigLive)
		c.a.LoadU8(a64B, a64C, abi.OffGoCallBigOff)
		c.a.Cbnz(a64B, c.live, false)
		c.liveCall(c.enc.BigFast)
	}
	if c.growingUsed {
		c.a.Bind(c.growing)
		c.growingCall()
	}
	if c.callingUsed {
		// As amd64's: laid out just before saving.
		c.a.Bind(c.calling)
		c.a.Store(a64Ctx, abi.OffGoState, a64C)
		c.a.Store(a64Ctx, abi.OffFrameMap, a64C)
		c.a.Store(a64Ctx, abi.OffGoSite, a64A)
	}
	if c.savingUsed {
		c.a.Bind(c.saving)
		c.savingCall(false)
	}
	if c.stubSavingUsed {
		c.a.Bind(c.stubSaving)
		c.savingCall(true)
	}
	if c.refStoringUsed && !refStoring {
		// As amd64's: where nothing before it stored so.
		c.a.Bind(c.refStoring)
		c.refStoringCall()
	}
	if c.rememberObjUsed {
		c.a.Bind(c.rememberObj)
		c.rememberObjRoutine()
	}
	if c.elemBarrierUsed {
		c.a.Bind(c.elemBarrier)
		c.elemBarrierRoutine()
	}
	for i, to := range [4]uint64{c.enc.TypedRead[0], c.enc.TypedRead[1], c.enc.TypedWrite[0], c.enc.TypedWrite[1]} {
		if c.typedWayUsed[i] {
			c.a.Bind(c.typedWay[i])
			c.movImm(a64D, to)
			c.a.Br(a64D)
		}
	}
	for _, g := range c.goFails {
		g.st.Fail = int32(c.a.Offset(g.to) - c.a.Offset(g.back))
	}
	for _, g := range c.goCatches {
		g.st.Catch = int32(c.a.Offset(g.to) - c.a.Offset(g.back))
	}
	for _, k := range c.conts {
		k.st.Cont, k.st.Lazy = uint32(c.a.Offset(k.cont)), uint32(c.a.Offset(k.lazy))
	}
	c.endWays()
	if c.c2Bad != nil {
		c.a.Binds, c.a.Leaves, c.a.Branches = nil, nil, nil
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
	var dst []byte
	if w != nil {
		dst = w.arm64.code
	}
	bytes, err := c.a.FinishInto(dst)
	if err != nil {
		return nil, nil, err
	}
	if w != nil {
		w.arm64.code = bytes
	}
	var jumps *Filled
	if filled {
		jumps = c.filledJumps(func(at int) int { return at }, func(l int32) int { return c.a.Offset(arm64.Label(l)) })
	}
	c.finishExits()
	c.lap(PhaseEncode)
	if t := c.opts.Timing; t != nil {
		t.Compiles++
	}
	stubSnap := c.stubSavingUsed
	return &Code{Bytes: bytes, Entries: entries, CallEntry: callAt, Resume: resumeAt, Lazy: lazyAt, NoElements: c.noElements || c.f.NoElements, Cells: c.cells, Bindings: c.f.Bindings, Broken: c.broken, Inside: c.inside, InsideCases: c.insideCases, GenEntry: genAt, TailEntry: tailAt, Text: len(bytes), Exits: keptExits(c.exits, w != nil),
		Calls: c.calls, Frame: c.exitLayout(), Spills: c.spills, Snapshot: c.snapshotSlots(c.savingUsed || stubSnap), FramePast: c.pastStack(), EntryHomes: c.entryHomes(), GoCalls: c.goCalls, C2Loops: c2Loops, RegBudgets: c.regBudgets(), Filled: jumps, core: c.core}, nil, nil
}

// lvr is amd64's: the base register of the level's own words (core's lvo),
// the context's.
func (c *a64Compiler) lvr() arm64.Reg { return a64Ctx }

// kvr is amd64's: the operands' register, the keep cells' base.
func (c *a64Compiler) kvr() arm64.Reg { return a64Stack }

// ownBase is the base register of the level's own word w (ownDisp): its
// header's, the operands' register, where its code lays w, or its
// context's.
func (c *a64Compiler) ownBase(w abi.LevelWord) arm64.Reg {
	if c.header[w] >= 0 {
		return c.kvr()
	}
	return c.lvr()
}

// ownDisp is the displacement from ownBase(w) of the level's own header
// word w, or, where its code lays no such word, of its context's word at
// off.
func (c *a64Compiler) ownDisp(w abi.LevelWord, off int32) int32 {
	if c.header[w] >= 0 {
		return c.hvo(w)
	}
	return c.lvo(off)
}

// slotAddr is the base register and displacement of a frame slot's word.
func (c *a64Compiler) slotAddr(slot int, scratch arm64.Reg) (arm64.Reg, int32) {
	off := c.enc.NumOffset
	if h, ok := c.regHome(slot); ok {
		// A register's home, past the frame's values (layRegHomes).
		return a64Stack, int32(h)*c.enc.ValueSize + off
	}
	switch {
	case slot < c.f.FrameLocals:
		return a64Locals, int32(slot)*c.enc.ValueSize + off
	case slot == c.f.ThisSlot:
		// As amd64's: the header's binding.
		return c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis+off)
	case slot < c.f.Locals-c.f.Scratch:
		c.a.Load(scratch, c.kvr(), c.hvo(abi.LevelUpvalues))
		c.a.LoadU32(scratch, scratch, int32(slot-c.f.FrameLocals)*4)
		c.refToPtr(scratch, scratch)
		c.a.LoadU32(scratch, scratch, c.enc.HeaderAux32)
		c.refToPtr(scratch, scratch)
		return scratch, 0
	}
	// An operand's, or, below Locals, a register program's scratch slot
	// (ssa.Func's Scratch): the context's Stack is past those, which are
	// past the window.
	return a64Stack, int32(c.f.SlotAt(slot)-c.f.Locals)*c.enc.ValueSize + off
}

// slotSource puts in dst a slot's source, as amd64's does.
func (c *a64Compiler) slotSource(slot int, dst arm64.Reg) {
	base, disp := c.slotAddr(slot, dst)
	c.a.AddImm(dst, base, int64(disp-c.enc.NumOffset), true)
}

// cellWord returns the base and displacement of a word in cell. A local's
// address is a displacement from the window itself.
func (c *a64Compiler) cellWord(cell *ssa.Value, off int32, scratch arm64.Reg) (arm64.Reg, int32) {
	if cell.Op == ssa.OpLocalCell {
		return a64Locals, int32(cell.Index)*c.enc.ValueSize + off
	}
	return c.gpr(cell, scratch), off
}

// gpr returns a register holding v's word, loading a spilled or lazy value
// into scratch.
func (c *a64Compiler) gpr(v *ssa.Value, scratch arm64.Reg) arm64.Reg {
	if c.isLazy(v) {
		c.materialize(v, scratch)
		return scratch
	}
	if k, ok := keepCellIndex(v); ok && !c.hasLoc[v.ID] {
		c.a.AddImm(scratch, c.kvr(), int64(c.keepDisp(k)), true)
		return scratch
	}
	l, ok := c.loc(v)
	if !ok {
		panic(fmt.Sprintf("no location for %v (%v)", v, v.Op))
	}
	if l.reg >= 0 {
		return arm64.Reg(l.reg)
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

// fpr returns a floating-point register holding v.
func (c *a64Compiler) fpr(v *ssa.Value, scratch arm64.FReg) arm64.FReg {
	l, ok := c.loc(v)
	if !ok {
		panic(fmt.Sprintf("no location for %v (%v)", v, v.Op))
	}
	if l.reg >= 0 {
		return arm64.FReg(l.reg)
	}
	c.spillLoadF(scratch, l.spill)
	return scratch
}

// gdst and fdst are the register an instruction computing v writes: v's
// own, or scratch A or F0 when v is spilled, which setG and setF then
// store. A64's instructions read their operands before they write, so the
// register may be an operand's.
func (c *a64Compiler) gdst(v *ssa.Value) arm64.Reg {
	if l := c.locAt(v); l.reg >= 0 {
		return arm64.Reg(l.reg)
	}
	return a64A
}

// gprInto puts v's word in dst, as amd64's does.
func (c *a64Compiler) gprInto(v *ssa.Value, dst arm64.Reg) {
	if c.isLazy(v) {
		c.materialize(v, dst)
		return
	}
	if k, ok := keepCellIndex(v); ok && !c.hasLoc[v.ID] {
		c.a.AddImm(dst, c.kvr(), int64(c.keepDisp(k)), true)
		return
	}
	if l := c.locAt(v); l.reg >= 0 {
		if arm64.Reg(l.reg) != dst {
			c.a.MovRR(dst, arm64.Reg(l.reg))
		}
		return
	}
	if isWideInt(v) {
		c.spillLoadWide(dst, c.locAt(v).spill)
		return
	}
	c.spillLoad(dst, c.locAt(v).spill)
}

func (c *a64Compiler) fdst(v *ssa.Value) arm64.FReg {
	if l := c.locAt(v); l.reg >= 0 {
		return arm64.FReg(l.reg)
	}
	return a64F0
}

// constF64 puts a double's bits in dst: from the zero register, as an
// FMOV immediate, or through A.
func (c *a64Compiler) constF64(dst arm64.FReg, bits uint64) {
	if bits == 0 {
		c.a.FMovToF(dst, arm64.ZR)
		return
	}
	if imm, ok := arm64.FloatImm(bits); ok {
		c.a.FMovImm(dst, imm)
		return
	}
	c.movImm(a64A, numberConst(bits))
	c.a.FMovToF(dst, a64A)
}

// setG stores src into v's location.
func (c *a64Compiler) setG(v *ssa.Value, src arm64.Reg) {
	l := c.locAt(v)
	if l.reg >= 0 {
		if arm64.Reg(l.reg) != src {
			c.a.MovRR(arm64.Reg(l.reg), src)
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

// setF stores src into v's location.
func (c *a64Compiler) setF(v *ssa.Value, src arm64.FReg) {
	l := c.locAt(v)
	if l.reg >= 0 {
		if arm64.FReg(l.reg) != src {
			c.a.FMov(arm64.FReg(l.reg), src)
		}
		return
	}
	c.spillStoreF(l.spill, src)
}

// spillAddr is the base register and displacement of spill slot: in the
// frame, past its values and homes (spillDisp), from the operands'
// register.
func (c *a64Compiler) spillAddr(slot int) (arm64.Reg, int32) {
	return a64Stack, c.spillDisp(slot)
}

// spillLoad loads spill slot's word into dst.
func (c *a64Compiler) spillLoad(dst arm64.Reg, slot int) {
	c.loadsSlots(slot, 1)
	base, d := c.spillAddr(slot)
	c.a.Load(dst, base, d)
}

// spillLoadWide reconstructs a raw 64-bit integer (Int64/Uint64) from two
// zero-extended 32-bit half spill slots [slot, slot+1] into dst, using X27.
func (c *a64Compiler) spillLoadWide(dst arm64.Reg, slot int) {
	c.loadsSlots(slot, 2)
	base, d := c.spillAddr(slot)
	c.a.LoadU32(dst, base, d)
	c.a.LoadU32(arm64.X27, base, c.spillDisp(slot+1))
	c.a.AddLsl(dst, dst, arm64.X27, 32)
}

// spillStore stores src to spill slot.
func (c *a64Compiler) spillStore(slot int, src arm64.Reg) {
	c.a.Store(a64Stack, c.spillDisp(slot), src)
	c.storedSlots(slot, 1)
}

// spillStoreWide splits a raw 64-bit integer in src across two zero-extended
// 32-bit half spill slots [slot, slot+1] so it never decodes as a heap Ref.
//
// Past a store's reach the address takes the temporary, which can then hold
// no half: the word is written across the two slots, its high half where it
// goes, and the rest after it.
func (c *a64Compiler) spillStoreWide(slot int, src arm64.Reg) {
	if d := c.spillDisp(slot); c.spillDisp(slot+1) > 4095*8 {
		c.a.Store(a64Stack, d+4, src)
		c.a.Store32(a64Stack, d+12, arm64.ZR)
		c.a.Store32(a64Stack, d, src)
		c.a.Store32(a64Stack, d+4, arm64.ZR)
		c.storedSlots(slot, 2)
		return
	}
	c.a.AndImm(arm64.X27, src, 0xFFFFFFFF, true)
	c.a.Store(a64Stack, c.spillDisp(slot), arm64.X27)
	c.a.ShiftImm(arm64.Lsr, arm64.X27, src, 32, true)
	c.a.Store(a64Stack, c.spillDisp(slot+1), arm64.X27)
	c.storedSlots(slot, 2)
}

// spillLoadF loads spill slot's double into dst.
func (c *a64Compiler) spillLoadF(dst arm64.FReg, slot int) {
	c.loadsSlots(slot, 1)
	base, d := c.spillAddr(slot)
	c.a.LoadF(dst, base, d)
}

// spillStoreF stores src's double to spill slot.
func (c *a64Compiler) spillStoreF(slot int, src arm64.FReg) {
	c.a.StoreF(a64Stack, c.spillDisp(slot), src)
	c.storedSlots(slot, 1)
}

// materialize computes a lazy value's word into dst.
func (c *a64Compiler) materialize(v *ssa.Value, dst arm64.Reg) {
	switch v.Op {
	case ssa.OpToInt32:
		if c.enc.JSCVT {
			c.jsToInt32(v, dst, false)
			return
		}
		c.toInt32(v, dst)
	case ssa.OpBoxObject:
		r := c.gpr(v.Args[1], dst)
		c.a.AndImm(dst, r, 0xFFFFFFFF, true)
		c.movImm(arm64.X27, c.enc.TagObject)
		c.a.Op(arm64.Orr, dst, dst, arm64.X27, true)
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
		c.a.Load(dst, base, off)
		if c.useFlags[v.ID]&receiverAddr != 0 {
			c.refToPtr(dst, dst)
		} else {
			c.a.AndImm(dst, dst, 0xFFFFFFFF, true)
		}
	case ssa.OpConstCell:
		c.movImm(dst, v.Const.Bits)
	case ssa.OpLocalCell:
		// As amd64's: the captured local's slot in the frame.
		c.a.AddImm(dst, a64Locals, int64(v.Index)*int64(c.enc.ValueSize), true)
	case ssa.OpCallCell:
		c.a.AddImm(dst, c.kvr(), int64(c.keepDisp(v.Args[0].Index)), true)
	case ssa.OpBoxF64:
		if x := i32Boxed(v); x != nil {
			// As amd64's: an int32's number, made of the int32.
			c.a.Scvtf(a64F1, c.gpr(x, dst), false)
			c.a.FMovFromF(dst, a64F1)
			break
		}
		c.boxF64(c.fpr(v.Args[0], a64F1), dst)
	case ssa.OpBoxBool:
		c.boxBool(c.gpr(v.Args[0], a64B), dst)
	case ssa.OpConstI32:
		c.movImm(dst, v.Const.Bits)
	case ssa.OpLoadSlot:
		// As amd64's: a slot an entry loads for its unboxing alone.
		base, disp := c.slotAddr(v.Aux, dst)
		c.a.Load(dst, base, disp)
	default:
		panic("materialize " + v.Op.String())
	}
}

// boxF64 puts x's bits in dst, with NaN canonical.
func (c *a64Compiler) boxF64(x arm64.FReg, dst arm64.Reg) {
	done := c.a.NewLabel()
	c.a.FMovFromF(dst, x)
	c.a.FCmp(x, x)
	c.a.BCond(arm64.VC, done)
	c.movImm(dst, c.enc.CanonicalNaN)
	c.a.Bind(done)
}

// boxBool puts the word for b (0 or 1) in dst. dst may be b.
func (c *a64Compiler) boxBool(b, dst arm64.Reg) {
	tr, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Cbnz(b, tr, false)
	c.movImm(dst, c.enc.False)
	c.a.B(done)
	c.a.Bind(tr)
	c.movImm(dst, c.enc.True)
	c.a.Bind(done)
}

// stubLabel returns the exit stub for a state and kind: found by the
// state's ID (stubAt), an exit to Go or a deoptimization, or else in a
// map, which a guard asked for the one it shares with others of its
// instruction had cost.
func (c *a64Compiler) stubLabel(s *ssa.FrameState, kind uint64) arm64.Label {
	if c2LoopOf(c.budget) >= 0 {
		return c.c2Stub(s, kind)
	}
	if c.budget >= 0 {
		// As amd64's: the budget's register stored back, then the exit.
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
			c.budgetStubs, c.budgetReal = map[budgetStub]arm64.Label{}, map[arm64.Label]arm64.Label{}
		}
		c.budgetStubs[k], c.budgetReal[l] = l, real
		reg := arm64.Reg(c.budgetReg(b))
		c.addCold(a64Cold{kind: a64ColdBudgetStub, r: reg, l0: l, l1: real})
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
			return arm64.Label(l - 1)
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
	c.stubFor = append(c.stubFor, a64Stub{k, l})
	return l
}

// exitTo writes a frame state into the frame and returns with an exit
// record, as amd64's does.
func (c *a64Compiler) exitTo(s *ssa.FrameState, kind uint64) {
	c.exitThen(s, kind, nil)
}

// exitThen is exitTo, going on at then, if it is not nil, instead of
// returning to Go, as amd64's does.
func (c *a64Compiler) exitThen(s *ssa.FrameState, kind uint64, then *arm64.Label) {
	if then == nil && c.opts.TableExits {
		if d := c.exitDescriptor(s, kind, uint8(a64Locals), uint8(a64Stack)); d != nil {
			c.exits = append(c.exits, d)
			c.a.MovAddr(a64A, uint64(uintptr(unsafe.Pointer(d))))
			if !c.tableUsed {
				c.table, c.tableUsed = c.a.NewLabel(), true
			}
			c.a.B(c.table)
			return
		}
	}
	c.noUnmadeAt(s)
	if then != nil && s.Inline != nil {
		// What it goes on at reads the function's own slots alone.
		panic(fmt.Errorf("%w: an exit inside an inlined callee that goes on natively", ErrLayout))
	}
	if then == nil {
		// As amd64's: the level's frame registers where Go reads the
		// exit's level from.
		c.frameOut()
		c.keepHeader()
	}
	was := c.exitView
	c.exitView = true
	c.recordRoom(s)
	c.recorded = false
	c.a.Store(a64Ctx, abi.OffRecords, arm64.ZR)
	var deferred []exitSlot
	var written []bool
	if then != nil {
		written = c.exitWrites(s, c.captured)
	}
	for i, v := range s.All() {
		if (v.Op == ssa.OpLoadSlot && v.Aux == i && then != nil || c.ownSlot(v, i)) || c.captured(i) || then != nil && c.noSlot(i) {
			continue
		}
		defer_ := then != nil && c.exitDeferred(v, i, written)
		if defer_ {
			// Written once the records are applied, as amd64's.
			deferred = append(deferred, exitSlot{i, v})
			continue
		}
		if x := bigKept(v); x != nil {
			if then == nil {
				// Exiting to Go: defer 64-bit BigInt boxing to
				// jitRegApplyRecords so the exit never calls Go (which
				// would clear keepHeader's CodeKept and run without a
				// per-exit safepoint).
				w := c.gpr(x, a64A)
				flag := uint64(abi.RecordBigI64)
				if x.Type == ssa.Uint64 {
					flag = abi.RecordBigU64
				}
				c.appendRecord(c.recSlot(i, false)|flag, w)
				continue
			}
			// A BigInt's box, made of the BigInt in its cell (bigRebox),
			// as amd64's.
			w := c.bigRebox(v)
			c.appendRecord(c.recSlot(i, then != nil)|abi.RecordScalar, w)
			continue
		}
		var w arm64.Reg
		if remat(v) {
			c.materialize(v, a64A)
			w = a64A
		} else {
			w = c.gpr(v, a64A)
		}
		// A record of its word, as amd64's: no slot is written before
		// every value is read.
		c.appendRecord(c.recSlot(i, then != nil)|abi.RecordScalar, w)
	}
	inl := uint64(0)
	if s.Inline != nil {
		// As amd64's: the inlined frames' run in the frame's Inlines and
		// the first of the callers' frames' slots, for Go
		// (abi.Context's ExitInlines). The operands' first: where the
		// interpreter's frame has them for an exit to Go (recordsToGo).
		base, past := a64Stack, int64(0)
		if then == nil && (c.f.ParamsOnly || c.f.FrameArgs) && !c.f.GenEntry {
			base, past = a64Locals, int64(c.f.FrameLocals+c.f.Scratch)
		}
		c.a.Load(a64C, a64Ctx, abi.OffStackBase)
		c.a.Op(arm64.Sub, a64C, base, a64C, true)
		c.a.ShiftImm(arm64.Lsr, a64C, a64C, c.valueShift(), true)
		if past != 0 {
			c.a.AddImm(a64C, a64C, past, true)
		}
		c.a.AddImm(a64C, a64C, -int64(c.f.Locals), true)
		c.a.Store(a64Ctx, abi.OffInlineFirst, a64C)
		c.exitLayout()
		at, n := c.exitInlines(s.Inline, kind, true)
		inl = numberConst(uint64(at)<<16 | uint64(n))
		kind = abi.ExitHost
	}
	if then != nil && c.recorded {
		// As amd64's: an exit that goes on natively leaves for Go only
		// where its records are applied, the frame's registers for that.
		c.frameOut()
	}
	if then == nil || c.recorded || inl != 0 {
		// As amd64's: the inlined frames' word, for an exit that leaves
		// for Go.
		c.movImm(a64A, inl)
		c.a.Store(a64Ctx, abi.OffExitInlines, a64A)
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

// exitScalars writes the deferred 8-byte engine-heap slot values once the
// exit's records are applied, then jumps to then.
func (c *a64Compiler) exitScalars(scalars []exitSlot, then arm64.Label) {
	for _, sv := range scalars {
		i, v := sv.slot, sv.v
		var w arm64.Reg
		if remat(v) {
			c.materialize(v, a64A)
			w = a64A
		} else {
			w = c.gpr(v, a64A)
		}
		base, disp := c.slotAddr(i, a64C)
		c.a.Store(base, disp, w)
	}
	c.a.B(then)
}

// storeCode names the code in ctx, the context of the native call that
// runs it (abi.Context's Code, ssa.Func's Self), by way of scratch, as
// amd64's entries do.
func (c *a64Compiler) storeCode(ctx, scratch arm64.Reg) {
	if c.f.Self == 0 {
		c.a.Store(ctx, abi.OffCode, arm64.ZR)
		return
	}
	c.a.MovImm(scratch, uint64(c.f.Self))
	c.a.Store(ctx, abi.OffCode, scratch)
}

// movImm sets dst to the word v: a load of the context's copy where v is
// one of its constants and a move would take more than one instruction,
// as a tag's does, and otherwise the move.
func (c *a64Compiler) movImm(dst arm64.Reg, v uint64) {
	zeros, ones := 0, 0
	for i := 0; i < 4; i++ {
		switch uint16(v >> (16 * i)) {
		case 0:
			zeros++
		case 0xFFFF:
			ones++
		}
	}
	if max(zeros, ones) < 3 {
		for i, w := range c.consts {
			if w == v {
				c.a.Load(dst, a64Ctx, abi.OffConsts+int32(i)*8)
				return
			}
		}
	}
	c.a.MovImm(dst, v)
}

// tableExit is where exits that leave their frames to Go go, as amd64's:
// with the description's address in A, it saves the registers a
// description may name and returns to Go with an abi.ExitTable exit.
func (c *a64Compiler) tableExit() {
	c.frameOut()
	c.a.Store(a64Ctx, abi.OffExitDesc, a64A)
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Locals)*8, a64Locals)
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Stack)*8, a64Stack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(a64Ctx, abi.OffRegs+int32(r)*8, arm64.Reg(r))
	}
	for _, x := range c.usedRegs(c.fprs, true) {
		c.a.StoreF(a64Ctx, abi.OffXRegs+int32(x)*8, arm64.FReg(x))
	}
	c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
	c.movImm(a64A, abi.ExitTable)
	c.a.Store(a64Ctx, abi.OffExitKind, a64A)
	c.a.Ret()
}

// appendRecord adds an abi.Record for slot, as amd64's does. It uses B
// and C.
func (c *a64Compiler) appendRecord(slot uint64, word arm64.Reg) {
	c.recorded = true
	c.a.Load(a64C, a64Ctx, abi.OffRecords)
	c.a.ShiftImm(arm64.Lsl, a64C, a64C, 5, true)
	c.a.Op(arm64.Add, a64C, a64C, a64Ctx, true)
	c.a.Store(a64C, abi.OffRecord+16, word)
	c.movImm(a64B, slot)
	c.a.Store(a64C, abi.OffRecord, a64B)
	c.a.Load(a64C, a64Ctx, abi.OffRecords)
	c.a.AddImm(a64C, a64C, 1, true)
	c.a.Store(a64Ctx, abi.OffRecords, a64C)
}

// record fills the exit record and returns to Go, or goes on at then, as
// amd64's does.
func (c *a64Compiler) record(kind, pc, depth, site uint64, then *arm64.Label) {
	if !c.recorded && then != nil {
		// As amd64's: on natively with nothing for Go to apply, no exit
		// made, nothing reads its words.
		c.a.B(*then)
		return
	}
	c.movImm(a64A, kind)
	c.a.Store(a64Ctx, abi.OffExitKind, a64A)
	c.movImm(a64A, pc)
	c.a.Store(a64Ctx, abi.OffExitPC, a64A)
	c.movImm(a64A, depth)
	c.a.Store(a64Ctx, abi.OffExitDepth, a64A)
	c.movImm(a64A, site)
	c.a.Store(a64Ctx, abi.OffExitSite, a64A)
	switch {
	case !c.recorded && then == nil:
		c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
		c.a.Ret()
		return
	case !c.recorded:
		c.a.B(*then)
		return
	case then != nil:
		c.a.Adr(a64A, *then)
		c.a.Store(a64Ctx, abi.OffTailReturn, a64A)
	}
	if !c.tailUsed {
		c.tail, c.tailUsed = c.a.NewLabel(), true
	}
	c.a.B(c.tail)
}

// recordsToGo is amd64's.
func (c *a64Compiler) recordsToGo() {
	if c.f.GenEntry || !c.f.FrameArgs && (!c.f.ParamsOnly || c.f.Params >= c.f.FrameLocals) {
		return
	}
	skip := c.a.NewLabel()
	c.a.Load(a64B, a64Ctx, abi.OffTailReturn)
	c.a.Cbnz(a64B, skip, true)
	c.a.AddImm(a64Stack, a64Locals, int64(c.f.FrameLocals+c.f.Scratch)*int64(c.enc.ValueSize), true)
	c.a.Bind(skip)
}

// recordsTail applies an exit's records natively, as amd64's does. D
// counts the records; F1 keeps how many.
func (c *a64Compiler) recordsTail() {
	ret, write, bigRec, nextWrite := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(a64D, a64Ctx, abi.OffRecords)
	c.a.Cbz(a64D, ret, true)
	c.a.FMovToF(a64F1, a64D)
	c.recordsToGo()
	c.a.Store(a64Ctx, abi.OffRecords, arm64.ZR)
	c.a.MovImm(a64D, 0)
	c.a.Bind(write)
	c.a.ShiftImm(arm64.Lsl, a64A, a64D, 5, true)
	c.a.Op(arm64.Add, a64A, a64A, a64Ctx, true)
	c.a.Load(a64C, a64A, abi.OffRecord)
	c.movImm(a64B, abi.RecordBigI64|abi.RecordBigU64)
	c.a.Tst(a64C, a64B, true)
	c.a.BCond(arm64.NE, bigRec)
	c.movImm(a64B, ^uint64(abi.RecordScalar))
	c.a.Op(arm64.And, a64C, a64C, a64B, true)
	c.sourceAddr()
	c.a.Load(a64B, a64A, abi.OffRecord+16)
	c.a.Store(a64C, c.enc.NumOffset, a64B)
	c.a.B(nextWrite)
	c.a.Bind(bigRec)
	// Compact deferred 64-bit BigInt record into ctx.Record[rem] for Go
	// (jitRegApplyRecords) and initialize the slot to Undefined.
	c.a.Load(a64B, a64A, abi.OffRecord+16)
	c.a.Load(a64A, a64Ctx, abi.OffRecords)
	c.a.AddImm(arm64.X27, a64A, 1, true)
	c.a.Store(a64Ctx, abi.OffRecords, arm64.X27)
	c.a.ShiftImm(arm64.Lsl, a64A, a64A, 5, true)
	c.a.Op(arm64.Add, a64A, a64A, a64Ctx, true)
	c.a.Store(a64A, abi.OffRecord, a64C)
	c.a.Store(a64A, abi.OffRecord+16, a64B)
	c.movImm(a64B, ^uint64(abi.RecordBigI64|abi.RecordBigU64))
	c.a.Op(arm64.And, a64C, a64C, a64B, true)
	c.sourceAddr()
	c.movImm(a64B, c.enc.Undefined)
	c.a.Store(a64C, c.enc.NumOffset, a64B)
	c.a.Bind(nextWrite)
	c.a.AddImm(a64D, a64D, 1, true)
	c.a.FMovFromF(a64B, a64F1)
	c.a.Cmp(a64D, a64B, true)
	c.a.BCond(arm64.LO, write)
	c.a.Bind(ret)
	// A native call's writing of its caller's state goes on in the
	// caller's code (exitThen).
	toGo := c.a.NewLabel()
	c.a.Load(a64B, a64Ctx, abi.OffTailReturn)
	c.a.Cbz(a64B, toGo, true)
	c.a.Store(a64Ctx, abi.OffTailReturn, arm64.ZR)
	c.a.Br(a64B)
	c.a.Bind(toGo)
	c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
	c.a.Ret()
}

// returnNative returns, to the native caller, if there is one, with the
// result's 8-byte NaN-boxed word in a64RetNum, or to Go, as amd64's: the
// code's first return makes it, the others jump there.
func (c *a64Compiler) returnNative() {
	if c.retUsed {
		c.a.B(c.ret)
		return
	}
	c.ret, c.retUsed = c.a.NewLabel(), true
	c.a.Bind(c.ret)
	toGo := c.a.NewLabel()
	c.nativeCaller(a64CallLink, toGo, false)
	c.a.Load(a64RetNum, a64Ctx, abi.OffRet)
	c.returnTail()
	c.a.Bind(toGo)
	// As amd64's: the level that left, in the context.
	c.frameOut()
	c.a.Ret()
}

// returnFast returns directly to a native caller. On the path to Go it
// reports whether the result word is already in the context: a property
// returned straight from its table supplies it here.
func (c *a64Compiler) returnFast(x *ssa.Value) bool {
	toGo := c.a.NewLabel()
	paired := x.Op == ssa.OpLoadCell && c.isLazy(x)
	var off int32
	if paired {
		// Both paths need the value.
		off = c.pairAt
		c.a.Load(a64RetNum, c.pairBase, off+c.enc.NumOffset)
		if tail := x.Block.Values; tail[len(tail)-1].Op == ssa.OpCheckInit {
			check := tail[len(tail)-1]
			c.movImm(a64B, c.enc.Uninitialized)
			c.a.Cmp(a64RetNum, a64B, true)
			c.guardFor(check).jump(arm64.EQ)
		}
	} else {
		c.gprInto(x, a64RetNum)
	}
	c.nativeCaller(a64CallLink, toGo, false)
	if !c.retTailUsed {
		c.retTail, c.retTailUsed = c.a.NewLabel(), true
		c.a.Bind(c.retTail)
		if c.f.CellsBack && !(c.f.CellsKept && c.f.GenEntry) {
			c.cellsBack()
		}
		c.returnTail()
	} else {
		c.a.B(c.retTail)
	}
	c.a.Bind(toGo)
	if paired {
		c.a.Store(a64Ctx, abi.OffRet, a64RetNum)
	}
	return paired
}

// cellsBack returns a native callee's unused cell block to its pool on return,
// clearing each cell's value to Undefined and clearing LevelCells and
// LevelCellsKeep (using the Go write barrier while Go's GC marks). Preserves
// a64RetNum across refStore via ctx.GoArgs[0].
func (c *a64Compiler) cellsBack() {
	skip := c.a.NewLabel()
	if c.f.CellsKept {
		c.a.Load(a64B, c.kvr(), c.hvo(abi.LevelCellsKept))
		c.a.Cbnz(a64B, skip, true)
	}
	c.a.Load(a64D, c.kvr(), c.hvo(abi.LevelCells))
	c.a.Cbz(a64D, skip, true)
	c.movImm(a64B, uint64(c.f.CellsPool))
	c.a.Load(a64C, a64B, abi.OffPoolCount)
	c.a.CmpImm(a64C, abi.PoolCapacity, true)
	c.a.BCond(arm64.HS, skip)
	// Save return value in ctx.GoArgs[0].Num before using a64A/refStore.
	c.a.Store(a64Ctx, abi.OffGoArgs+goArgNum, a64RetNum)
	// Reset each engine-heap cell's closed value to Undefined (non-pointer, no barrier).
	c.movImm(a64B, c.enc.Undefined)
	for k := range int32(c.f.CellsCount) {
		c.a.LoadU32(a64C, a64D, k*4)
		c.refToPtr(a64A, a64C)
		c.a.Store(a64A, c.enc.CellValue, a64B)
	}
	// Publish block into pool.Objects[count] with Go write barrier, then increment count.
	c.movImm(a64A, uint64(c.f.CellsPool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.ShiftImm(arm64.Lsl, a64B, a64B, 3, true)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.AddImm(a64A, a64A, int64(abi.OffPoolObjects), true)
	c.a.MovRR(a64C, a64D)
	c.storeByFlag()
	c.movImm(a64A, uint64(c.f.CellsPool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.AddImm(a64B, a64B, 1, true)
	c.a.Store(a64A, abi.OffPoolCount, a64B)
	// Clear LevelCells in the mmap frame and LevelCellsKeep in the Go-heap Context.
	c.a.Store(c.kvr(), c.hvo(abi.LevelCells), arm64.ZR)
	c.a.AddImm(a64A, a64Ctx, int64(abi.OffLevelCellsKeep), true)
	c.movImm(a64C, 0)
	c.storeByFlag()
	c.a.Load(a64RetNum, a64Ctx, abi.OffGoArgs+goArgNum)
	c.a.Bind(skip)
}

// countBudget decrements the shared poll budget and leaves the flags
// for the branch, as amd64's DEC does. The store preserves them.
func (c *a64Compiler) countBudget() {
	c.a.Load(a64B, a64Ctx, abi.OffBackEdges)
	c.a.Load(a64A, a64B, 0)
	c.a.SubsImm(a64A, a64A, 1, true)
	c.a.Store(a64B, 0, a64A)
}

// budgetStore and budgetLoad are amd64's. Each uses B.
func (c *a64Compiler) budgetStore(r arm64.Reg) {
	c.a.Load(a64B, a64Ctx, abi.OffBackEdges)
	c.a.Store(a64B, 0, r)
}

func (c *a64Compiler) budgetLoad(r arm64.Reg) {
	c.a.Load(r, a64Ctx, abi.OffBackEdges)
	c.a.Load(r, r, 0)
}

// edgeSpare is amd64's, by the virtual counter, whose frequency says the while
// (abi.EdgeTickShift): 0 on a machine that does not give it, and no budget.
func (c *a64Compiler) edgeSpare(spent func(poll arm64.Label), give func()) {
	if c.enc.EdgeClock == abi.EdgeClockNone || c.enc.CallGo == 0 {
		return
	}
	poll, stamp := c.a.NewLabel(), c.a.NewLabel()
	spent(poll)
	switch c.enc.EdgeClock {
	case abi.EdgeClockStopped:
		c.movImm(a64A, 1<<20)
	case abi.EdgeClockCredit:
		c.a.LoadU32(a64A, a64B, abi.EdgeCreditDisp)
		c.a.ShiftImm(arm64.Lsl, a64A, a64A, abi.EdgeCreditShift, false)
	default:
		c.a.CounterTicks(a64A)
		if c.enc.EdgeClock == abi.EdgeClockCoarse {
			c.a.ShiftImm(arm64.Lsr, a64A, a64A, 20, true)
			c.a.ShiftImm(arm64.Lsl, a64A, a64A, 20, true)
		}
	}
	c.movImm(a64C, 1)
	c.a.Op(arm64.Orr, a64A, a64A, a64C, false)
	c.a.LoadU32(a64C, a64B, abi.EdgeStampDisp)
	c.a.Cbz(a64C, stamp, false)
	c.a.Op(arm64.Sub, a64C, a64A, a64C, false)
	c.a.AddImm(a64C, a64C, -abi.EdgeTickLeast, false)
	if c.enc.EdgeClock == abi.EdgeClockCredit {
		c.movImm(a64D, abi.EdgeTicks)
	} else {
		c.a.CounterFreq(a64D)
		c.a.ShiftImm(arm64.Lsr, a64D, a64D, abi.EdgeTickShift, true)
	}
	c.a.Op(arm64.Subs, arm64.ZR, a64C, a64D, false)
	c.a.BCond(arm64.HS, stamp)
	c.a.Load(a64A, a64B, abi.EdgeCreditDisp)
	c.a.AddImm(a64A, a64A, abi.EdgeBudget, true)
	c.a.Store(a64B, abi.EdgeCreditDisp, a64A)
	give()
	c.a.Bind(stamp)
	c.a.Store32(a64B, abi.EdgeStampDisp, a64A)
	c.a.Bind(poll)
}

// memorySpare is amd64's.
func (c *a64Compiler) memorySpare(on arm64.Label) {
	c.edgeSpare(func(poll arm64.Label) {
		c.a.Load(a64B, a64Ctx, abi.OffBackEdges)
		c.a.Load(a64A, a64B, 0)
		c.a.Cbnz(a64A, poll, true)
	}, func() {
		c.movImm(a64A, abi.EdgeBudget)
		c.a.Store(a64B, 0, a64A)
		c.a.B(on)
	})
}

// budgetStart and budgetFlush are amd64's.
func (c *a64Compiler) budgetStart(r arm64.Reg) { c.a.MovRR(r, arm64.ZR) }

func (c *a64Compiler) budgetFlush(r arm64.Reg) {
	store, back := c.a.NewLabel(), c.a.NewLabel()
	c.a.Cbnz(r, store, true)
	c.setOut(true)
	c.a.Bind(back)
	c.addCold(a64Cold{kind: a64ColdBudgetFlush, r: r, l0: store, l1: back})
}

// setBudget is amd64's.
func (c *a64Compiler) setBudget(b int) {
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

// encodeA64Guard and decodeA64Guard are amd64's encodeGuard and
// decodeGuard: v's own guard 1, a label's 2 and the label, one that
// never jumps 0; another value's guard is not encoded, and panics.
func encodeA64Guard(v *ssa.Value, g a64Guard) (arm64.Label, uint8) {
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

func (c *a64Compiler) decodeA64Guard(v *ssa.Value, l arm64.Label, flags uint8) a64Guard {
	switch flags & 3 {
	case 1:
		return a64Guard{c: c, v: v}
	case 2:
		return a64GuardLabel(c, l)
	}
	return a64Guard{}
}

// countColdGoStates is amd64's: a size hint for expectGoStates, which may
// be short or over.
func (c *a64Compiler) countColdGoStates() int {
	n := 0
	for i := range c.coldItems {
		switch c.coldItems[i].kind {
		case a64ColdEntryPoll, a64ColdEdgePoll, a64ColdEdgePollBudget, a64ColdC2Poll, a64ColdAddRoom, a64ColdPoolRefill, a64ColdElemStoreSlow, a64ColdElemWriteSlow, a64ColdElemCellSlow, a64ColdTypedStaleArray, a64ColdGoCall, a64ColdEqGo, a64ColdLengthStale, a64ColdStringUnitGo, a64ColdPushGrow, a64ColdStrictRope, a64ColdTailPoll, a64ColdStringAddSite, a64ColdKeyFill, a64ColdModGo, a64ColdRandomFill, a64ColdPowGo, a64ColdStringAbsent, a64ColdNumberGo, a64ColdIterClose:
			n++
		case a64ColdTailSelf:
			if c.coldItems[i].v.Key&ssa.TailWindow != 0 {
				n++
			}
		case a64ColdNumberSite:
			if c.coldItems[i].flags != 0 {
				n++
			} else {
				n += 2
			}
		}
	}
	return n
}

// addColdFunc is amd64's.
func (c *a64Compiler) addColdFunc(fn func()) {
	c.cold = append(c.cold, coldEntry{fn: fn, pos: int32(c.safePos), atBlock: c.safeAtBlock, view: c.exitView})
}

// addCold appends cold path item, as amd64's: a nil entry in cold, which
// keeps its place among the closures, and the item in coldItems.
func (c *a64Compiler) addCold(item a64Cold) {
	item.safePos = int32(c.safePos)
	item.safeAtBlock = c.safeAtBlock
	c.cold = append(c.cold, coldEntry{})
	c.coldItems = append(c.coldItems, item)
}

// runCold is amd64's: the i'th cold path, its closure or the next cold
// item, copied and coldNext moved past it before it is emitted, so that
// a path it adds is appended after it, in order.
func (c *a64Compiler) runCold(i int) {
	if p := c.cold[i]; p.fn != nil {
		c.lay(p)
		return
	}
	it := c.coldItems[c.coldNext]
	c.coldNext++
	prevPos, prevBlock := c.safePos, c.safeAtBlock
	defer func() { c.safePos, c.safeAtBlock = prevPos, prevBlock }()
	switch it.kind {
	case a64ColdEdgePoll, a64ColdEdgePollBudget, a64ColdC2Poll:
		// Past the edge's moves: what lives into the header, its phis
		// among it.
		c.safePos, c.safeAtBlock = c.bstart[it.b.ID], true
	default:
		// As amd64's: where it was added.
		c.safePos, c.safeAtBlock = int(it.safePos), it.safeAtBlock
	}
	switch it.kind {
	case a64ColdBudgetFlush:
		c.a.Bind(it.l0)
		c.budgetStore(it.r)
		c.setOut(true)
		c.a.B(it.l1)
	case a64ColdBudgetStub:
		c.a.Bind(it.l0)
		c.budgetFlush(it.r)
		c.a.B(it.l1)
	case a64ColdPropMissBool:
		c.a.Bind(it.l0)
		c.movImm(a64A, 1)
		c.setG(it.v, a64A)
		c.a.B(it.l1)
	case a64ColdTypedStaleArray:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		c.storeGoArgHeld(0, c.gpr(it.v, a64C))
		if it.flags != 0 {
			to := it.l2
			c.goSaving(uint64(ssa.GoTypedView), &to)
		} else {
			c.goSaving(uint64(ssa.GoTypedView), nil)
		}
		c.a.B(it.l1)
		c.setCtx(saved)
	case a64ColdTypedReadOther:
		c.a.Bind(it.l0)
		c.typedReadOther(it.v, it.l1, it.l2, it.l3, a64F0)
	case a64ColdTypedWriteOther:
		c.a.Bind(it.l0)
		c.typedWriteOther(it.v, it.l1, it.l2, it.flags != 0)
	case a64ColdElemReadTyped:
		// As amd64's: the cases end at the join with the double in v's
		// register; a spilled v's is stored from F0 first.
		c.a.Bind(it.l0)
		d := c.fdst(it.v)
		if d != a64F0 {
			c.typedRead(it.v, it.l1, false, false, d)
			break
		}
		fromTyped := c.a.NewLabel()
		c.typedRead(it.v, fromTyped, false, false, a64F0)
		c.a.Bind(fromTyped)
		c.setF(it.v, a64F0)
		c.a.B(it.l1)
	case a64ColdElemReadArray:
		guard := c.guardFor(it.v)
		c.a.Bind(it.l0)
		c.indexBounded(it.v.Args[1], guard)
		c.elementRead(it.v.Args[0], false, guard)
		c.a.FMovToF(a64F0, a64B)
		c.a.B(it.l1)
	case a64ColdElemCellSlow:
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.storeGoArgHeld(0, c.gpr(it.v.Args[0], a64C))
		c.keyBits(it.v.Args[1])
		c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
		stub := it.l2
		c.goSaving(uint64(ssa.GoElemCell), &stub)
		if c.elemWord(it.v) {
			c.movImm(a64B, c.constWord(ir.Value{Kind: ir.Undefined}))
		} else {
			c.movImm(a64A, c.enc.UndefinedCell)
		}
		c.a.B(it.l1)
	case a64ColdElemWriteSlow:
		c.a.Bind(it.l0)
		stub := it.l2
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.storeGoArgHeld(0, c.gpr(it.v.Args[0], a64C))
		c.keyBits(it.v.Args[1])
		c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
		c.a.FMovFromF(a64A, c.fpr(it.v.Args[2], a64F0))
		c.a.Store(a64Ctx, abi.OffGoArgs+2*size+c.enc.NumOffset, a64A)
		// The site's cell, as amd64's.
		c.movImm(a64A, uint64(ssa.TypedCellOf(it.v)))
		c.a.Store(a64Ctx, abi.OffGoArgs+3*size+goArgRef, a64A)
		if it.v.Index != ssa.StoreFresh && c.f.ArrayProtos[0].Object != 0 {
			c.goAppending(&stub)
		} else {
			c.goSaving(uint64(ssa.GoElemWrite)|uint64(it.v.Index&ssa.StoreFresh)<<abi.GoOpIndexShift, &stub)
		}
		c.a.B(it.l1)
	case a64ColdElemWriteArray:
		fail := a64GuardLabel(c, it.l2)
		c.a.Bind(it.l0)
		c.index(it.v.Args[1], fail)
		c.refToPtr(a64C, c.gpr(it.v.Args[0], a64C))
		c.a.LoadU8(a64B, a64C, c.enc.ObjectFlags)
		c.movImm(a64C, uint64(c.enc.FlagShared))
		c.a.Tst(a64B, a64C, false)
		fail.jump(arm64.NE)
		c.element(it.v.Args[0], fail)
		c.boxF64(c.fpr(it.v.Args[2], a64F0), a64B)
		c.a.Store(a64A, c.enc.NumOffset, a64B)
		c.a.B(it.l1)
	case a64ColdElemWriteTyped:
		c.a.Bind(it.l0)
		again := c.a.NewLabel()
		c.a.Bind(again)
		c.typedWrite(it.v, it.l1, it.l2, again, false, false, false)
	case a64ColdElemStoreTyped:
		// A typed array's element: a number stored natively, as amd64's.
		x := it.v.Args[2]
		c.a.Bind(it.l0)
		again := c.a.NewLabel()
		c.a.Bind(again)
		var tw arm64.Reg
		if remat(x) {
			c.materialize(x, a64A)
			tw = a64A
		} else {
			tw = c.gpr(x, a64A)
		}
		c.movImm(a64B, abi.NumberLimit)
		c.a.Cmp(tw, a64B, true)
		c.a.BCond(arm64.HS, it.l2)
		c.a.FMovToF(a64F2, tw)
		c.typedWrite(it.v, it.l1, it.l2, again, true, false, false)
	case a64ColdInlineBarrier:
		// The owner in i0 was not logged. Only a reference
		// stored in it needs the collector told of the owner.
		c.a.Bind(it.l0)
		// Sign-extend the prefix so the comparison with 0xfff9
		// takes a small immediate on both machines.
		c.a.ShiftImm(arm64.Asr, a64B, it.r, 48, true)
		c.a.CmpImm(a64B, int64(int16(c.enc.HeapRefPrefix)), true)
		c.a.BCond(arm64.NE, it.l1)
		c.ptrToRef(a64C, arm64.Reg(it.i0))
		c.heapRememberObjTo(it.l1)
	case a64ColdElemStoreBarrier:
		// As amd64's: the element's address in a64A.
		c.a.Bind(it.l0)
		c.a.MovRR(a64C, a64A)
		c.refToPtr(a64A, c.gpr(it.v.Args[0], a64A))
		c.a.LoadU32(a64A, a64A, c.enc.ArrElems)
		c.refToPtr(a64B, a64A)
		c.a.Op(arm64.Sub, a64C, a64C, a64B, true)
		c.a.ShiftImm(arm64.Lsr, a64C, a64C, 3, true)
		c.a.AddImm(a64A, a64A, -int64(c.enc.ValueArrayHdrSize/8), true)
		c.heapElemBarrierNoTag(a64A, a64C)
		c.a.B(it.l1)
	case a64ColdElemStoreSlow:
		// Any other store Go makes if it can (ssa.GoElemStore), as amd64's.
		v := it.v
		x := v.Args[2]
		stub := it.l2
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.storeGoArgHeld(0, c.gpr(v.Args[0], a64C))
		c.keyBits(v.Args[1])
		c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
		c.goArg(v, abi.OffGoArgs+2*size, x)
		c.movImm(a64A, uint64(ssa.TypedCellOf(v)))
		c.storeGoArgPtr(3, a64A)
		c.goSaving(uint64(ssa.GoElemStore)|uint64(v.Index&ssa.StoreFresh)<<abi.GoOpIndexShift, &stub)
		c.a.B(it.l1)
	case a64ColdStoreCellEnd:
		array := it.v.Args[0]
		fail := a64GuardLabel(c, it.l2)
		c.a.Bind(it.l0)
		fail.jump(arm64.NE)
		c.a.FMovToF(a64F1, a64A)
		c.arrayGuards(c.gpr(array, a64C), c.f.ArrayProtos, fail)
		c.a.FMovFromF(a64A, a64F1)
		c.refToPtr(a64C, c.gpr(array, a64C))
		c.a.LoadU32(a64B, a64C, c.enc.ArrElems)
		c.a.Cbz(a64B, it.l2, false)
		c.refToPtr(a64B, a64B)
		c.a.LoadU32(arm64.X27, a64B, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
		c.a.Cmp(a64A, arm64.X27, false)
		fail.jump(arm64.HS)
		c.a.LoadU32(arm64.X27, a64C, c.enc.ArrLen) // not the index (amd64's appendCellAt)
		c.a.AddImm(arm64.X27, arm64.X27, 1, false)
		c.a.Store32(a64C, c.enc.ArrLen, arm64.X27)
		c.a.Store32(a64C, c.enc.ArrArrayLen, arm64.X27)
		c.a.Store32(a64B, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, arm64.X27)
		c.a.AddLsl(a64A, a64B, a64A, 3)
		c.a.B(it.l1)
	case a64ColdStoreCellHole:
		fail := a64GuardLabel(c, it.l2)
		c.a.Bind(it.l0)
		c.a.FMovToF(a64F1, a64A)
		c.arrayGuards(c.gpr(it.v.Args[0], a64C), c.f.ArrayProtos, fail)
		c.a.FMovFromF(a64A, a64F1)
		c.a.B(it.l1)
	case a64ColdGoCall:
		c.a.Bind(it.l0)
		c.frameCallOut(it.v)
		if it.flags != 0 {
			c.goCallWindow(it.v, it.op, true, 0)
		} else {
			c.goCallOp(it.v, it.op, true)
		}
		c.goFrames = nil
		c.a.B(it.l1)
	case a64ColdWindowHighWater:
		// As amd64's: a generic call's window past its callee's
		// parameters, the high water raised past it.
		locals, t, u := arm64.Reg(it.op), it.r, arm64.Reg(it.i1)
		c.a.Bind(it.l0)
		c.a.Load(t, a64Ctx, abi.OffStackBase)
		c.a.Op(arm64.Sub, a64A, locals, t, true)
		c.a.ShiftImm(arm64.Lsr, a64A, a64A, c.valueShift(), true)
		c.a.AddImm(a64A, a64A, int64(it.i0), true)
		kept := c.a.NewLabel()
		c.a.Load(t, a64Ctx, abi.OffStackHigh)
		c.a.Load(u, t, 0)
		c.a.Cmp(a64A, u, true)
		c.a.BCond(arm64.LS, kept)
		c.a.Store(t, 0, a64A)
		c.a.Bind(kept)
		c.a.B(it.l1)
	case a64ColdCallEntryRaise:
		const at, top = arm64.Reg(5), arm64.Reg(6)
		c.a.Bind(it.l0)
		kept := c.a.NewLabel()
		c.a.Load(at, a64Ctx, abi.OffStackHigh)
		c.a.Load(a64A, at, 0)
		c.a.Cmp(top, a64A, true)
		c.a.BCond(arm64.LS, kept)
		c.a.Store(at, 0, top)
		c.a.MovRR(a64A, top)
		c.a.Bind(kept)
		c.a.Store(a64Ctx, abi.OffHighSeen, a64A)
		c.a.B(it.l1)
	case a64ColdEntryPoll:
		state := it.v.State
		c.a.Bind(it.l0)
		c.memorySpare(it.l1)
		if c.enc.CallGo != 0 {
			stub := c.stubLabel(state, abi.ExitPoll)
			c.goSaving(uint64(ssa.GoPoll), &stub)
			c.a.B(it.l1)
			return
		}
		c.exitTo(state, abi.ExitPoll)
	case a64ColdEdgePollBudget:
		// As amd64's: entered in the loop's context, left for Go's once
		// the budget is stored, back in it at the header.
		saved := c.budget
		r, to := it.r, it.b
		header := to.Header
		c.a.Bind(it.l0)
		// As amd64's: -1, the register held nothing; the budget read.
		exhausted := c.a.NewLabel()
		c.a.CmpImm(r, -1, true)
		c.a.BCond(arm64.NE, exhausted)
		c.budgetLoad(r)
		c.a.SubsImm(r, r, 1, true)
		c.a.BCond(arm64.GT, it.l1)
		c.a.Bind(exhausted)
		c.edgeSpare(func(poll arm64.Label) {
			c.a.Cbnz(r, poll, true)
			c.a.Load(a64B, a64Ctx, abi.OffBackEdges)
			c.a.Load(a64A, a64B, 0)
			c.a.CmpImm(a64A, 0, true)
			c.a.BCond(arm64.LE, poll)
		}, func() {
			c.movImm(r, abi.EdgeBudget)
			c.a.B(it.l1)
		})
		c.budgetStore(r)
		c.setCtx(-1)
		if c.enc.CallGo != 0 {
			stub := c.stubLabel(header, abi.ExitPoll)
			c.goCalling(c.pollState(to, uint8(a64Locals), uint8(a64Stack)), &stub)
			c.budgetLoad(r)
			c.setCtx(saved)
			c.a.B(c.labels[to.ID])
			return
		}
		c.exitTo(header, abi.ExitPoll)
		c.setCtx(saved)
	case a64ColdEdgePoll:
		to := it.b
		header := to.Header
		c.a.Bind(it.l0)
		c.memorySpare(it.l1)
		if c.enc.CallGo != 0 {
			// Go gives the loop another budget (ssa.GoPoll).
			stub := c.stubLabel(header, abi.ExitPoll)
			c.goCalling(c.pollState(to, uint8(a64Locals), uint8(a64Stack)), &stub)
			c.a.B(it.l1)
			return
		}
		c.exitTo(header, abi.ExitPoll)
	case a64ColdLeafFail:
		c.refused()
		c.a.Bind(it.l0)
		c.leafRestore(it.v, true)
		c.a.B(it.l1)
	case a64ColdC2Poll:
		c.c2Cold(&it)
	case a64ColdAddRoom:
		c.a.Bind(it.l0)
		c.addRoom(it.v, it.add, it.l2)
		c.a.B(it.l1)
	case a64ColdPoolRefill:
		c.a.Bind(it.l0)
		if it.op == 0 {
			// As amd64's: the one the construction found, and its function.
			c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.storeGoArgPtr(1, a64A)
			c.a.Load(a64A, a64Ctx, abi.OffCallPool)
		} else {
			c.movImm(a64A, it.op)
		}
		c.storeGoArgPtr(0, a64A)
		c.callGo(it.v, uint64(ssa.GoRefill), 0)
		c.a.Load(a64B, a64Ctx, abi.OffGoStatus)
		c.a.Cbnz(a64B, it.l1, true)
		c.a.B(it.l2)
	case a64ColdGrow:
		c.a.Bind(it.l0)
		if it.r != a64B {
			c.a.MovRR(a64B, it.r)
		}
		c.a.Adr(a64A, it.l1)
		c.a.Adr(a64C, it.l2)
		c.a.B(c.growing)
	case a64ColdToInt32:
		zero, positive := c.a.NewLabel(), c.a.NewLabel()
		c.a.Bind(it.l0)
		c.a.FMovFromF(a64A, c.fpr(it.v, a64F0))
		// e = exponent; NaN and the infinities give 0.
		c.a.ShiftImm(arm64.Lsr, a64C, a64A, 52, true)
		c.movImm(a64D, 0x7FF)
		c.a.Op(arm64.And, a64C, a64C, a64D, false)
		c.a.CmpImm(a64C, 0x7FF, false)
		c.a.BCond(arm64.EQ, zero)
		c.a.AddImm(a64C, a64C, -1075, false)
		c.a.CmpImm(a64C, 32, false)
		c.a.BCond(arm64.HS, zero)
		c.a.MovRR(a64B, a64A) // the sign is bit 63
		c.a.ShiftImm(arm64.Lsl, a64A, a64A, 12, true)
		c.a.ShiftImm(arm64.Lsr, a64A, a64A, 12, true)
		c.a.ShiftReg(arm64.Lsl, a64A, a64A, a64C, true)
		c.a.CmpImm(a64B, 0, true)
		c.a.BCond(arm64.PL, positive)
		c.a.Neg(a64A, a64A, false)
		c.a.Bind(positive)
		c.a.B(it.l1)
		c.a.Bind(zero)
		c.movImm(a64A, 0)
		c.a.B(it.l1)
	case a64ColdGoRestore:
		c.refused()
		c.a.Bind(it.l0)
		c.goRestoreSaves(it.v, it.flags, true)
		c.a.B(it.l1)
	case a64ColdHolderMega:
		guard := c.decodeA64Guard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		c.mega(it.v, guard, it.l1)
	case a64ColdHolderScan:
		guard := c.decodeA64Guard(it.v, it.l3, it.flags)
		c.a.Bind(it.l0)
		c.scan(it.v, guard, it.l1, it.l2)
	case a64ColdLengthTyped:
		// A typed array's, as amd64's.
		v := it.v
		guard := c.decodeA64Guard(v, it.l3, it.flags)
		c.a.Bind(it.l0)
		if v.Index&ssa.LengthOfFunction != 0 && c.enc.FuncName != 0 {
			c.functionLength(v, it.l1, it.l2, guard)
		}
		c.a.CmpImm(a64B, int64(c.enc.ClassTypedArray), false)
		if v.Index&ssa.LengthOfArguments != 0 && v.IC != nil && len(v.IC.Cases) != 0 && c.enc.ClassArguments != 0 {
			// Or an arguments object's, as amd64's.
			args := c.a.NewLabel()
			c.a.BCond(arm64.NE, args)
			c.addCold(a64Cold{kind: a64ColdLengthArgs, v: v, l0: args, l1: it.l2, l2: it.l3, flags: it.flags})
		} else {
			guard.jump(arm64.NE)
		}
		if c.enc.TypedEpoch == 0 {
			// An encoding with no typed arrays.
			if to, ok := guard.label(); ok {
				c.a.B(to)
			}
			return
		}
		retry, stale := c.a.NewLabel(), c.a.NewLabel()
		c.a.Bind(retry)
		c.refToPtr(a64B, a64C)
		c.typedView(a64B, a64A, a64D, stale, guard)
		// Where the copy's is no length to give, Go's.
		c.a.LoadU8(a64A, a64B, c.enc.TypedKind+2)
		c.a.CmpImm(a64A, 0, false)
		guard.jump(arm64.NE)
		c.a.Load(a64C, a64B, c.enc.TypedLength)
		c.a.B(it.l1)
		if c.enc.CallGo != 0 {
			c.addCold(a64Cold{kind: a64ColdLengthStale, v: v, l0: stale, l1: retry, l2: it.l3, i0: int32(c.budget), flags: it.flags})
		}
	case a64ColdLengthArgs:
		guard := c.decodeA64Guard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		c.argumentsLength(it.v, it.l1, guard)
	case a64ColdLengthStale:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		c.storeGoArgObj(0, a64C, a64A)
		guard := c.decodeA64Guard(it.v, it.l2, it.flags)
		if to, ok := guard.label(); ok {
			c.goSaving(uint64(ssa.GoTypedView), &to)
		} else {
			c.goSaving(uint64(ssa.GoTypedView), nil)
		}
		// The typed array again, which Go leaves where it was.
		c.loadGoArgObj(a64C, 0)
		c.a.B(it.l1)
		c.setCtx(saved)
	case a64ColdEqGo:
		v := it.v
		stub := it.l1
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.goArg(v, abi.OffGoArgs, v.Args[0])
		c.goArg(v, abi.OffGoArgs+size, v.Args[1])
		c.goSaving(uint64(ssa.GoEqual)|uint64(v.Index&1)<<abi.GoOpIndexShift, &stub)
		c.a.Load(a64A, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.Cbnz(a64A, it.l2, true)
		c.a.B(it.l3)
	case a64ColdEqStringUnits:
		c.a.Bind(it.l0)
		wx, wy := c.gpr(it.v.Args[0], a64A), c.gpr(it.v.Args[1], a64B)
		var notStr arm64.Label
		if it.flags != 0 {
			notStr = c.a.NewLabel()
			c.a.Op(arm64.Eor, a64C, wx, wy, true)
			c.a.ShiftImm(arm64.Lsr, a64C, a64C, 32, true)
			c.a.Cbnz(a64C, it.l3, true)
			c.heapCmpTag(wx, a64C, c.enc.TagString)
			c.a.BCond(arm64.NE, notStr)
		}
		c.refToPtr(a64A, wx)
		c.a.FMovToF(a64F1, a64A)
		c.refToPtr(a64C, wy)
		c.a.LoadU32(a64A, a64A, c.enc.StrLength)
		c.a.LoadU32(a64B, a64C, c.enc.StrLength)
		c.a.Cmp(a64A, a64B, false)
		c.a.BCond(arm64.NE, it.l3)
		c.stringBytes(it.l1, it.l2, it.l3)
		if it.flags != 0 {
			c.a.Bind(notStr)
			c.heapCmpShiftedTag(wx, a64C, c.enc.TagString, c.enc.TagHeapBigInt)
			c.a.BCond(arm64.EQ, it.l1)
			c.a.B(it.l3)
		}
	case a64ColdEqLoose:
		v := it.v
		x, y := v.Args[0], v.Args[1]
		exit, yes, no, units := it.l1, it.l2, it.l3, it.l4
		c.a.Bind(it.l0)
		wx, wy := c.gpr(x, a64A), c.gpr(y, a64B)
		xNullish, yNullish := c.a.NewLabel(), c.a.NewLabel()
		for _, w := range [2]uint64{c.enc.Null, c.enc.Undefined} {
			c.movImm(a64C, w)
			c.a.Cmp(wx, a64C, true)
			c.a.BCond(arm64.EQ, xNullish)
			c.a.Cmp(wy, a64C, true)
			c.a.BCond(arm64.EQ, yNullish)
		}
		xBool := c.a.NewLabel()
		for _, w := range [2]uint64{c.enc.True, c.enc.False} {
			c.movImm(a64C, w)
			c.a.Cmp(wx, a64C, true)
			c.a.BCond(arm64.EQ, xBool)
		}
		// Two distinct-Ref values of the same tag: objects and symbols are
		// loosely unequal; strings compare inline via units.
		notObj := c.a.NewLabel()
		c.heapCmpTag(wx, a64C, c.enc.TagObject)
		c.a.BCond(arm64.NE, notObj)
		c.heapCmpTag(wy, a64C, c.enc.TagObject)
		c.a.BCond(arm64.EQ, no)
		c.a.B(exit)
		c.a.Bind(notObj)
		notSym := c.a.NewLabel()
		c.heapCmpTag(wx, a64C, c.enc.TagSymbol)
		c.a.BCond(arm64.NE, notSym)
		c.heapCmpTag(wy, a64C, c.enc.TagSymbol)
		c.a.BCond(arm64.EQ, no)
		c.a.B(exit)
		c.a.Bind(notSym)
		c.heapCmpTag(wx, a64C, c.enc.TagString)
		c.a.BCond(arm64.NE, exit)
		c.heapCmpTag(wy, a64C, c.enc.TagString)
		c.a.BCond(arm64.EQ, units)
		c.a.B(exit)
		c.a.Bind(xBool)
		for _, w := range [2]uint64{c.enc.True, c.enc.False} {
			c.movImm(a64C, w)
			c.a.Cmp(wy, a64C, true)
			c.a.BCond(arm64.EQ, no)
		}
		c.a.B(exit)
		for _, k := range [2]struct {
			at arm64.Label
			w  arm64.Reg
		}{{xNullish, wy}, {yNullish, wx}} {
			c.a.Bind(k.at)
			for _, w := range [2]uint64{c.enc.Null, c.enc.Undefined} {
				c.movImm(a64C, w)
				c.a.Cmp(k.w, a64C, true)
				c.a.BCond(arm64.EQ, yes)
			}
			c.heapCmpTag(k.w, a64C, c.enc.TagObject)
			c.a.BCond(arm64.NE, no)
			c.refToPtr(a64C, k.w)
			c.a.LoadU8(a64C, a64C, c.enc.ObjectFlags)
			c.movImm(a64A, uint64(c.enc.FlagHTMLDDA))
			c.a.Tst(a64C, a64A, false)
			c.a.BCond(arm64.NE, yes)
			c.a.B(no)
		}
	case a64ColdStringUnitGo:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		if stub := c.enc.GoStubs[abi.GoStubCharCode]; stub != 0 && len(c.usedRegs(c.gprs, false))+len(c.usedRegs(c.fprs, true)) <= 2*(abi.MaxGoArgs-2) {
			strSlot := abi.OffGoArgs + int32(abi.MaxGoArgs-2)*size
			idxSlot := abi.OffGoArgs + int32(abi.MaxGoArgs-1)*size
			c.storeGoArgStr(abi.MaxGoArgs-2, a64C, a64B)
			c.a.Store(a64Ctx, idxSlot+c.enc.NumOffset, a64A)
			c.mathStubSaving(stub)
			c.a.Store(a64Ctx, strSlot+c.enc.NumOffset, arm64.ZR)
			c.a.Load(a64A, a64Ctx, idxSlot+c.enc.NumOffset)
		} else {
			c.storeGoArgStr(0, a64C, a64B)
			c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
			c.goSaving(uint64(ssa.GoCharCode), nil)
			c.a.Load(a64A, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
		}
		c.a.B(it.l1)
		c.setCtx(saved)
	case a64ColdStringUTF8:
		// Out-of-line read of a unit of a string that is not flat ASCII, as
		// amd64's.
		// Entry: a64C = string Ref, a64D = string ptr, a64B = Kind, a64A = index (< Length).
		// On miss, jumps to it.l2 (fail / stringUnitGo) with a64C and a64A intact.
		c.a.Bind(it.l0)
		flat, other := c.a.NewLabel(), c.a.NewLabel()
		c.a.CmpImm(a64B, int64(abi.StrKindThin), false)
		c.a.BCond(arm64.NE, flat)
		c.a.LoadU32(a64B, a64D, abi.StrThinTo)
		c.refToPtr(a64D, a64B)
		c.a.LoadU8(a64B, a64D, c.enc.HeaderKind)
		c.a.CmpImm(a64B, int64(c.enc.KindFlatASCII), false)
		c.a.BCond(arm64.NE, flat)
		c.a.AddImm(a64B, a64D, int64(c.enc.StringHdrSize), true)
		c.a.Op(arm64.Add, a64B, a64B, a64A, true)
		c.a.LoadU8(a64A, a64B, 0)
		c.a.B(it.l1)
		c.a.Bind(flat)
		c.a.CmpImm(a64B, int64(c.enc.KindFlatASCII+1), false) // heap.KindFlatUTF8String
		c.a.BCond(arm64.NE, other)
		threeByte := c.a.NewLabel()
		c.a.LoadU32(a64B, a64D, c.enc.StringHdrSize) // Units16 Ref
		c.a.Cbz(a64B, threeByte, false)
		c.refToPtr(a64B, a64B)
		c.a.AddImm(a64B, a64B, int64(c.enc.ValueArrayHdrSize), true) // RawArrayHdrSize == 16
		c.a.AddLsl(a64B, a64B, a64A, 1)
		c.a.LoadU16(a64A, a64B, 0)
		c.a.B(it.l1)
		c.a.Bind(threeByte)
		// Fixed-width 3-byte WTF-8: ByteLen == 3 * Length rules out 1/2/4-byte units.
		c.a.LoadU32(a64B, a64D, c.enc.StrLength)
		c.a.AddLsl(a64B, a64B, a64B, 1) // 3 * Length
		c.a.LoadU32(arm64.X27, a64D, c.enc.StrByteLen)
		c.a.Cmp(a64B, arm64.X27, true)
		c.a.BCond(arm64.NE, it.l2)
		c.a.AddImm(a64B, a64D, int64(c.enc.StringHdrSize+8), true) // FlatUTF8DataOffset == 24
		c.a.AddLsl(a64A, a64A, a64A, 1)                            // 3 * idx
		c.a.Op(arm64.Add, a64B, a64B, a64A, true)
		c.a.LoadU8(a64A, a64B, 0)
		c.a.AndImm(a64A, a64A, 15, false)
		c.a.LoadU8(a64D, a64B, 1)
		c.a.AndImm(a64D, a64D, 63, false)
		c.a.AddLsl(a64A, a64D, a64A, 6)
		c.a.LoadU8(a64D, a64B, 2)
		c.a.AndImm(a64D, a64D, 63, false)
		c.a.AddLsl(a64A, a64D, a64A, 6)
		c.a.B(it.l1)
		c.a.Bind(other)
		if !c.stringFormUsed {
			c.stringForm, c.stringFormUsed = c.a.NewLabel(), true
			c.addCold(a64Cold{kind: a64ColdStringForm})
		}
		back := c.a.NewLabel()
		c.a.Adr(a64B, back)
		c.a.Store(a64Ctx, abi.OffProbeBack, a64B)
		c.a.B(c.stringForm)
		c.a.Bind(back)
		c.a.CmpImm(a64B, 0, true)
		c.a.BCond(arm64.LT, it.l2)
		c.a.MovRR(a64A, a64B)
		c.a.B(it.l1)
	case a64ColdStringForm:
		c.a.Bind(c.stringForm)
		c.stringFormUnit()
	case a64ColdThinString:
		// amd64's.
		c.a.Bind(it.l0)
		c.a.LoadU8(arm64.Reg(it.i0), it.r, c.enc.HeaderKind)
		c.a.CmpImm(arm64.Reg(it.i0), int64(abi.StrKindThin), false)
		c.a.BCond(arm64.NE, it.l2)
		c.a.LoadU32(it.r, it.r, abi.StrThinTo)
		c.refToPtr(it.r, it.r)
		c.a.B(it.l1)
	case a64ColdThreeByteUnit:
		// Fixed-width 3-byte WTF-8 unit read for stringKeyUnit (codePointAt):
		// Entry: a64C = FlatUTF8String cage ptr, a64A = index (< Length).
		c.a.Bind(it.l0)
		c.a.LoadU32(a64B, a64C, c.enc.StrLength)
		c.a.AddLsl(a64B, a64B, a64B, 1) // 3 * Length
		c.a.LoadU32(arm64.X27, a64C, c.enc.StrByteLen)
		c.a.Cmp(a64B, arm64.X27, true)
		c.a.BCond(arm64.NE, it.l2)
		c.a.AddImm(a64B, a64C, int64(c.enc.StringHdrSize+8), true) // FlatUTF8DataOffset == 24
		c.a.AddLsl(a64A, a64A, a64A, 1)                            // 3 * idx
		c.a.Op(arm64.Add, a64B, a64B, a64A, true)
		c.a.LoadU8(a64A, a64B, 0)
		c.a.AndImm(a64A, a64A, 15, false)
		c.a.LoadU8(a64D, a64B, 1)
		c.a.AndImm(a64D, a64D, 63, false)
		c.a.AddLsl(a64A, a64D, a64A, 6)
		c.a.LoadU8(a64D, a64B, 2)
		c.a.AndImm(a64D, a64D, 63, false)
		c.a.AddLsl(a64A, a64D, a64A, 6)
		c.a.B(it.l1)
	case a64ColdPopEmpty:
		// As amd64's: an empty array's pop is undefined.
		c.a.Bind(it.l0)
		at := c.keepDisp(int(it.i0))
		c.movImm(a64B, c.enc.Undefined)
		c.a.Store(c.kvr(), at+c.enc.NumOffset, a64B)
		c.a.B(it.l1)
	case a64ColdPushGrow:
		c.a.Bind(it.l0)
		c.pushGrow(it.v, it.site)
		c.a.B(it.l1)
	case a64ColdPropNone:
		c.a.Bind(it.l0)
		c.movImm(a64A, 0)
		c.a.B(it.l1)
	case a64ColdPropPrim:
		c.a.Bind(it.l0)
		v := it.v
		w := c.gpr(v.Args[1], a64B)
		got, notStr, notNum, isBool := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
		loadRealmProto := func(off int32) {
			c.a.Load(a64A, a64Ctx, abi.OffHost)
			c.a.Load(a64A, a64A, c.enc.HostRealm)
			c.a.LoadU32(a64A, a64A, off)
		}
		if v.NameKey() != c.enc.LengthKey {
			c.heapCmpTag(w, a64A, c.enc.TagString)
			c.a.BCond(arm64.NE, notStr)
			loadRealmProto(c.enc.RealmProtoStr)
			c.a.B(got)
			c.a.Bind(notStr)
		}
		c.movImm(a64A, abi.NumberLimit)
		c.a.Cmp(w, a64A, true)
		c.a.BCond(arm64.HS, notNum)
		loadRealmProto(c.enc.RealmProtoNum)
		c.a.B(got)
		c.a.Bind(notNum)
		c.movImm(a64A, c.enc.True)
		c.a.Cmp(w, a64A, true)
		c.a.BCond(arm64.EQ, isBool)
		c.movImm(a64A, c.enc.False)
		c.a.Cmp(w, a64A, true)
		c.a.BCond(arm64.NE, it.l2)
		c.a.Bind(isBool)
		loadRealmProto(c.enc.RealmProtoBool)
		c.a.Bind(got)
		back := c.a.NewLabel()
		c.movImm(a64C, uint64(v.NameKey()))
		c.a.Store(a64Ctx, abi.OffProbeKey, a64C)
		c.movImm(a64C, uint64(abi.MegaKeyHash(v.NameKey())))
		c.a.Store(a64Ctx, abi.OffProbeHash, a64C)
		c.a.Adr(a64C, back)
		c.a.Store(a64Ctx, abi.OffProbeBack, a64C)
		c.a.B(c.probe[0])
		c.a.Bind(back)
		c.a.Cbz(a64A, it.l2, true)
		c.a.B(it.l1)
	case a64ColdNullish:
		c.a.Bind(it.l0)
		c.movImm(a64A, c.enc.Null)
		c.a.Cmp(it.r, a64A, true)
		c.a.BCond(arm64.EQ, it.l1)
		c.movImm(a64A, c.enc.Undefined)
		c.a.Cmp(it.r, a64A, true)
		c.a.BCond(arm64.EQ, it.l1)
		c.a.B(it.l2)
	case a64ColdBranchEdge:
		c.a.Bind(it.l0)
		c.budgetCold = len(c.cold)
		c.edge(it.b, it.b.Succs[it.i0], nil)
	case a64ColdMegaProbe:
		c.a.Bind(c.probe[it.i0])
		c.megaProbe(it.i0 == 1)
	case a64ColdStoreByFlag:
		c.a.Bind(it.l0)
		c.ptrStore(true)
		c.a.B(it.l1)
	case a64ColdWindowLeft:
		c.a.Bind(it.l0)
		c.windowLeftRaise(it.i0)
		c.a.B(it.l1)
	case a64ColdLinkTo:
		c.a.Bind(it.l0)
		c.windowLeftRaise(it.i0)
		c.a.Load(a64A, a64Ctx, abi.OffRegion)
		c.a.Cbz(a64A, it.l1, true)
		if it.flags != 0 {
			c.a.Load(a64C, a64Ctx, abi.OffStackTop)
			c.a.Load(a64C, a64C, 0)
			c.a.Load(a64A, a64Ctx, abi.OffStackBase)
			c.a.AddLsl(a64C, a64A, a64C, c.valueShift())
			if it.site == nil || it.site.ByCode != 0 {
				c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
			} else {
				c.movImm(a64A, uint64(it.site.Callee))
			}
			c.movImm(a64B, c.enc.TagObject)
			c.a.Op(arm64.Orr, a64A, a64A, a64B, true)
			c.a.Store(a64C, 0, a64A)
		}
		c.frameOut()
		c.a.Load(a64B, a64Ctx, abi.OffIn)
		c.a.AdrJump(a64A, it.l1)
		c.a.Store(a64B, abi.OffInLinkFail, a64A)
		c.a.Adr(a64A, it.l2)
		c.movImm(a64C, it.op)
		c.movImm(a64D, c.enc.LinkInRoutine)
		c.a.Br(a64D)
	case a64ColdStrictRope:
		// As amd64's.
		c.a.Bind(it.l0)
		_, k, _ := strConstOf(it.v)
		c.a.LoadU32(a64A, a64C, c.enc.StrByteLen)
		c.a.CmpImm(a64A, int64(len(k)), false)
		c.a.BCond(arm64.NE, it.l3)
		if c.enc.CallGo != 0 && exitKind(it.v.Aux) == abi.ExitHost {
			// Go compares them (ssa.GoEqual), strictly.
			size := int32(unsafe.Sizeof(abi.GoArg{}))
			c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
			c.goArg(it.v, abi.OffGoArgs+size, it.v.Args[1])
			exit := it.l1
			c.goSaving(uint64(ssa.GoEqual)|1<<abi.GoOpIndexShift, &exit)
			c.a.Load(a64A, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
			c.a.Cbnz(a64A, it.l2, true)
			c.a.B(it.l3)
			return
		}
		c.a.B(it.l1)
	case a64ColdPropScan:
		guard := c.decodeA64Guard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		if it.i0 != 0 {
			c.scanTable(it.v, guard, it.l1, 0)
		} else {
			c.scan(it.v, guard, it.l1, 0)
		}
	case a64ColdTailSelf:
		guard := c.decodeA64Guard(it.v, it.l2, it.flags)
		c.a.Bind(it.l0)
		c.tailDeep(it.v, guard, it.l1)
		c.a.B(it.l1)
	case a64ColdTailGoBuiltin:
		c.a.Bind(it.l0)
		c.tailGoBuiltin(it.l1, it.l2, false)
	case a64ColdTailPoll:
		state := it.v.State
		c.a.Bind(it.l0)
		if c.enc.CallGo != 0 {
			stub := c.stubLabel(state, abi.ExitPoll)
			c.goSaving(uint64(ssa.GoPoll), &stub)
			c.a.B(it.l1)
			return
		}
		c.exitTo(state, abi.ExitPoll)
	case a64ColdTailLink:
		fn, this := it.flags&1 != 0, it.flags&2 != 0
		kind := uint64(abi.GoCallMethod)
		if this {
			kind = 0
		}
		c.a.Bind(it.l0)
		c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelDepth))
		c.a.ShiftImm(arm64.Lsl, a64A, a64A, 63, true)
		c.a.Cbnz(a64A, it.l1, true)
		c.a.Load(a64A, a64Ctx, abi.OffRegion)
		c.a.Cbz(a64A, it.l1, true)
		if fn {
			c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.storeGoArgObj(0, a64A, a64B)
		}
		c.frameOut()
		c.a.Load(a64B, a64Ctx, abi.OffIn)
		c.a.AdrJump(a64A, it.l1)
		c.a.Store(a64B, abi.OffInLinkFail, a64A)
		c.movImm(a64A, kind<<8|uint64(it.i0-2))
		c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelDepth))
		c.movImm(a64D, c.enc.LinkTailRoutine)
		c.a.Br(a64D)
	case a64ColdTailWindowRoot:
		prevBudget := c.budget
		c.setCtx(int(int64(it.op)))
		via, fn, writeFn := it.flags&1 != 0, it.flags&2 != 0, it.flags&8 != 0
		n := int(it.i0)
		st := c.goCalls[it.i1]
		stub := it.l1
		c.a.Bind(it.l0)
		c.a.Store(a64Ctx, abi.OffSpillTemp, a64A)
		if via {
			c.goArgsShift(n, -1)
		} else if fn {
			// As amd64's: the callee in an operand the engine-heap tracer sees.
			c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.storeGoArgObj(0, a64A, a64B)
		}
		c.goCalling(st, &stub)
		if via {
			c.goArgsShift(n, 1)
		} else if writeFn {
			c.a.Load(a64A, a64Ctx, abi.OffGoArgs+goArgNum)
			c.a.Store(a64Locals, 0, a64A)
		}
		c.a.Load(a64Depth, a64Ctx, abi.OffSpillTemp)
		c.a.B(it.l2)
		c.setCtx(prevBudget)
	case a64ColdTailGenericViaFail:
		c.a.Bind(it.l0)
		c.movImm(a64A, it.op)
		c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), a64A)
		c.a.B(it.l1)
	case a64ColdTailGenericRoot:
		prevBudget := c.budget
		c.setCtx(int(int64(it.op)))
		st := c.goCalls[it.i1]
		stub := it.l1
		c.a.Bind(it.l0)
		c.goCalling(st, &stub)
		// The callee's closure and link, as Go found them.
		c.a.Load(a64B, a64Ctx, abi.OffCallClosure)
		c.a.Load(a64C, a64Ctx, abi.OffCallLink)
		c.a.B(it.l2)
		c.setCtx(prevBudget)
	case a64ColdStringAddSite:
		c.a.Bind(it.l0)
		c.stringAddSite(it.v, it.l1, it.l2)
	case a64ColdAddNumbers:
		c.a.Bind(it.l0)
		c.addNumbers(it.v, it.l1, it.l2)
	case a64ColdStringAddRoutine:
		c.a.Bind(it.l0)
		c.stringAddRoutine()
	case a64ColdNumberSite:
		c.a.Bind(it.l0)
		c.numberSite(it.v, it.site, int(it.i0), it.flags != 0, it.l1, it.l2)
	case a64ColdGoLiveFail:
		c.refused()
		c.a.Bind(it.l0)
		c.goLiveRestore(it.v, true)
		c.a.B(it.l1)
	case a64ColdNumberRoutine:
		c.a.Bind(it.l0)
		c.numberStringCall()
	case a64ColdKeyFill:
		saved := c.budget
		c.setCtx(int(it.i0))
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
		c.movImm(a64A, uint64(uint32(it.v.Const.Bits)))
		c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
		c.goSaving(uint64(ssa.GoKeyFill)|uint64(it.v.Index&ssa.KeyIsAny)<<abi.GoOpIndexShift, nil)
		c.a.Load(a64A, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.Cbnz(a64A, it.l1, true)
		c.a.B(it.l2)
		c.setCtx(saved)
	case a64ColdModStub:
		c.a.Bind(it.l0)
		x, y := arm64.FReg(it.r), arm64.FReg(it.flags)
		if x != a64F0 {
			c.a.FMov(a64F0, x)
		}
		if y != a64F1 {
			c.a.FMov(a64F1, y)
		}
		c.mathStubSaving(it.op)
		c.a.B(it.l1)
	case a64ColdModGo:
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.FMovFromF(a64A, arm64.FReg(it.r))
		c.a.Store(a64Ctx, abi.OffGoArgs+c.enc.NumOffset, a64A)
		c.a.FMovFromF(a64A, arm64.FReg(it.flags))
		c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
		stub := it.l2
		c.goSaving(uint64(ssa.GoMod), &stub)
		c.a.LoadF(a64F0, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.B(it.l1)
	case a64ColdRandomFill:
		c.a.Bind(it.l0)
		c.goSaving(uint64(ssa.GoRandom), nil)
		c.a.LoadF(a64F0, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.B(it.l1)
	case a64ColdPowStub:
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.LoadF(a64F0, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.LoadF(a64F1, a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset)
		c.mathStubSaving(it.op)
		c.a.B(it.l1)
	case a64ColdPowGo:
		c.a.Bind(it.l0)
		stub := it.l2
		c.goSaving(uint64(ssa.GoPow), &stub)
		c.a.LoadF(a64F0, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.B(it.l1)
	case a64ColdStringAbsent:
		c.a.Bind(it.l0)
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.storeGoArgStr(0, a64C, a64B)
		c.a.Scvtf(a64F0, a64A, true)
		c.a.FMovFromF(a64A, a64F0)
		c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
		stub := it.l2
		c.goSaving(uint64(ssa.GoStringAbsent), &stub)
		c.movImm(a64A, c.enc.UndefinedCell)
		c.a.B(it.l1)
	case a64ColdNumberGo:
		d := arm64.FReg(it.r)
		c.a.Bind(it.l0)
		other := c.a.NewLabel()
		c.digits(it.v.Args[0], d, other)
		c.a.B(it.l1)
		c.a.Bind(other)
		stub := c.stubLabel(it.v.State, exitKind(it.v.Aux))
		c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
		c.goSaving(uint64(ssa.GoNumber), &stub)
		c.a.LoadF(d, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
		c.a.B(it.l1)
	case a64ColdIterClose:
		c.a.Bind(it.l0)
		c.goArg(it.v, abi.OffGoArgs, it.v.Args[0])
		c.goLive(it.v, uint64(ssa.GoIterClose), it.l2)
		c.a.B(it.l1)
	}
}

// coldPath emits the i'th cold path, with the budget it was appended under
// (setBudget's coldBudget), the one in force after it.
func (c *a64Compiler) coldPath(i int) {
	if i >= len(c.coldBudget) || c.coldBudget[i] == noBudget {
		c.runCold(i)
		return
	}
	b := c.coldBudget[i]
	if c.cold[i].fn == nil && a64Routine(c.coldItems[c.coldNext].kind) {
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

// a64Routine reports whether a cold item of kind k is a routine the code's
// paths share (coldPath).
func a64Routine(k a64ColdKind) bool {
	return k == a64ColdMegaProbe || k == a64ColdStringAddRoutine || k == a64ColdNumberRoutine || k == a64ColdStringForm
}

// giveCold gives the cold paths a cold path has appended since coldFrom
// the loop it is emitted in, where it counts its budget in a register or
// polls by its induction variable (c2Ctx): they go on in that loop, whose
// register they store back. Those it appends outside it (setCtx) go on
// outside.
func (c *a64Compiler) giveCold() {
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

// returnTail ends a native call, from the callee's context, as amd64's:
// to where the caller's frame record says, below the window, or, in a
// generator's code, below the room past the step's frame (genFrame).
func (c *a64Compiler) returnTail() {
	vs := c.enc.ValueSize
	const ended, endedCtx = arm64.Reg(4), arm64.Reg(5)
	if c.f.GenEntry {
		// As amd64's: the record below W, a constant of the code below
		// the operands.
		c.a.AddImm(ended, a64Stack, -int64(c.f.FrameLocals+c.f.Scratch)*int64(vs), true)
	} else {
		c.a.MovRR(ended, a64Locals)
	}
	// As amd64's: the stack's top back at the ended window, its index.
	c.a.Load(a64Stack, a64Ctx, abi.OffStackTop)
	c.a.Load(a64CallLink, a64Ctx, abi.OffStackBase)
	c.a.Op(arm64.Sub, a64CallLink, ended, a64CallLink, true)
	c.a.ShiftImm(arm64.Lsr, a64CallLink, a64CallLink, c.valueShift(), true)
	c.a.Store(a64Stack, 0, a64CallLink)
	// As amd64's: every return's registers -- X4 the window that ended,
	// the caller's window in a64Locals, the value in a64RetNum, X5 the
	// context of the level that ended -- and an optimized caller's context,
	// the same.
	c.a.Load(a64CallLink, ended, -32)
	c.a.Load(a64Locals, ended, -8)
	c.a.MovRR(endedCtx, a64Ctx)
	c.a.Load(a64Stack, ended, -16)
	c.a.Br(a64CallLink)
}

// returnTailTo is amd64's: returnTail to a64CallLink, the context's
// ReturnTo, for resumeCall.
func (c *a64Compiler) returnTailTo() {
	const ended = arm64.Reg(4)
	c.a.Load(a64Stack, a64Ctx, abi.OffStackTop)
	c.a.Load(ended, a64Ctx, abi.OffResumeBase)
	c.a.Store(a64Stack, 0, ended)
	c.a.Load(a64Locals, a64Ctx, abi.OffStackBase)
	c.a.AddLsl(ended, a64Locals, ended, c.valueShift())
	c.a.Store(a64Ctx, abi.OffReturnTo, arm64.ZR)
	c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
	c.a.Load(a64Stack, a64Ctx, abi.OffStack)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	c.a.Br(a64CallLink)
}

// resumeCall is where Go goes on after a native call it finished, as
// amd64's.
func (c *a64Compiler) resumeCall() {
	c.a.Load(a64CallLink, a64Ctx, abi.OffReturnTo)
	c.a.Load(a64RetNum, a64Ctx, abi.OffRetValue+c.enc.NumOffset)
	c.returnTailTo()
}

// nativeCaller jumps to to where a native call's caller waits for the
// code's level to return, if waits, or where none does, otherwise, as
// amd64's: the depth word's low bit clear (calledNatively), read into r.
func (c *a64Compiler) nativeCaller(r arm64.Reg, to arm64.Label, waits bool) {
	c.calledNatively(r)
	if waits {
		c.a.BCond(arm64.EQ, to)
	} else {
		c.a.BCond(arm64.NE, to)
	}
}

// returned is amd64's, but notes that a call was gone on past, not which.
func (c *a64Compiler) returned() {
	if !c.opts.CheckBroken {
		return
	}
	if c.broken == nil {
		c.broken = new([2]uint32)
	}
	whole := c.a.NewLabel()
	c.a.Store(a64Ctx, abi.OffProbeBack, a64B)
	c.movImm(a64B, uint64(uintptr(unsafe.Pointer(c.broken))))
	c.a.LoadU32(a64B, a64B, 0)
	c.a.Cbz(a64B, whole, false)
	c.movImm(a64B, uint64(uintptr(unsafe.Pointer(c.broken))))
	c.a.Store32(a64B, 4, a64B)
	c.a.Bind(whole)
	c.a.Load(a64B, a64Ctx, abi.OffProbeBack)
}

// tailReturn is amd64's: back, or the call's lazy prefix for a deep call
// in tail position made natively, both noted for st (a64Cont).
func (c *a64Compiler) tailReturn(v *ssa.Value, st *abi.CallState, back arm64.Label) arm64.Label {
	lazy := c.a.NewLabel()
	cont := back
	if v.IC != nil && v.IC.LazyReturn {
		cont = lazy
	}
	c.conts = append(c.conts, a64Cont{st: st, cont: cont, lazy: lazy, call: v, index: c.callIndex(st)})
	return cont
}

// keepHeader is amd64's: at an exit to Go, to the routine the exits
// share (keepRoutine), where to come back to in the context.
func (c *a64Compiler) keepHeader() {
	if !c.keepHdrUsed {
		c.keepHdr, c.keepHdrUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.Adr(a64A, back)
	c.a.Store(a64Ctx, abi.OffExitBack, a64A)
	c.a.B(c.keepHdr)
	c.a.Bind(back)
}

// keepRoutine is amd64's: the header's words to the InWords' kept header,
// a pointer of Go's through Go's write barrier while Go's collector marks,
// and back to the exit.
func (c *a64Compiler) keepRoutine() {
	for w := abi.LevelWord(0); w < abi.NumLevelWords; w++ {
		if c.header[w] < 0 {
			continue
		}
		disp := abi.KeptDisp(w)
		c.a.Load(a64C, c.kvr(), c.hvo(w))
		if !w.GoRef() {
			c.a.Load(a64A, a64Ctx, abi.OffIn)
			c.a.Store(a64A, disp, a64C)
			continue
		}
		marking, done := c.a.NewLabel(), c.a.NewLabel()
		c.movImm(a64B, c.enc.WriteBarrier)
		c.a.LoadU8(a64B, a64B, 0)
		c.a.Cbnz(a64B, marking, false)
		c.a.Load(a64A, a64Ctx, abi.OffIn)
		c.a.Store(a64A, disp, a64C)
		c.a.B(done)
		c.a.Bind(marking)
		c.a.Load(a64A, a64Ctx, abi.OffIn)
		c.a.AddImm(a64A, a64A, int64(disp), true)
		c.refStore()
		c.a.Bind(done)
	}
	c.a.Load(a64A, a64Ctx, abi.OffIn)
	c.a.MovImm(a64B, 1)
	c.a.Store(a64A, abi.OffKeptValid, a64B)
	c.a.Load(a64B, a64Ctx, abi.OffLocals)
	c.a.Store(a64A, abi.OffKeptLocals, a64B)
	c.movImm(a64B, keptCode(uint64(c.f.Self)))
	c.a.Store(a64A, abi.OffKeptCode, a64B)
	c.a.Store(a64Ctx, abi.OffCode, a64B)
	c.a.Load(a64B, a64Ctx, abi.OffExitBack)
	c.a.Br(a64B)
}

// areaArgc is amd64's: the context's Argc, at most abi.MaxGoArgs.
func (c *a64Compiler) areaArgc(r arm64.Reg) {
	c.a.Load(r, a64Ctx, abi.OffArgc)
	if c.callRegs() == 2 {
		c.a.AndImm(r, r, ^uint64(abi.ArgcInPlace), true)
	}
	c.a.CmpImm(r, abi.MaxGoArgs, true)
	fits := c.a.NewLabel()
	c.a.BCond(arm64.LS, fits)
	c.movImm(r, abi.MaxGoArgs)
	c.a.Bind(fits)
}

// argsEntry is amd64's: the arguments in the argument area, from the
// context's Args, the highest first, through A, D, p and q.
func (c *a64Compiler) argsEntry(base, p, q arm64.Reg, inPlace bool) {
	vs := int32(c.enc.ValueSize)
	num := int32(unsafe.Offsetof(abi.GoArg{}.Num))
	if unsafe.Sizeof(abi.GoArg{}) != 16 || vs != 8 {
		panic(fmt.Errorf("%w: an argument area of %d-byte values", ErrLayout, vs))
	}
	emitCopy := func(done arm64.Label) {
		n := a64A
		c.a.MovRR(n, q)
		loop := c.a.NewLabel()
		c.a.Cbz(n, done, true)
		c.a.AddImm(p, a64Ctx, int64(abi.OffArgs), true)
		c.a.AddImm(q, base, int64(c.callRegs())*int64(vs), true)
		c.a.Bind(loop)
		c.a.Load(a64B, p, num)
		c.a.Store(q, 0, a64B)
		c.a.AddImm(p, p, int64(goArgSize), true)
		c.a.AddImm(q, q, int64(vs), true)
		c.a.AddImm(n, n, -1, true)
		c.a.Cbnz(n, loop, true)
	}
	// q arrives holding the clamped count from areaArgc (callEntry, tailEntry).
	c.a.Load(a64D, a64Ctx, abi.OffArgc)
	c.a.Store(c.kvr(), c.hvo(abi.LevelArgcRef), arm64.ZR)
	if inPlace && c.callRegs() == 2 {
		copyArgs, done := c.a.NewLabel(), c.a.NewLabel()
		c.a.TstImm(a64D, abi.ArgcInPlace, true)
		c.a.BCond(arm64.EQ, copyArgs)
		c.a.AndImm(a64D, a64D, ^uint64(abi.ArgcInPlace), true)
		c.a.Store(c.kvr(), c.hvo(abi.LevelArgc), a64D)
		c.a.Bind(done)
		c.addColdFunc(func() {
			c.a.Bind(copyArgs)
			c.a.Store(c.kvr(), c.hvo(abi.LevelArgc), a64D)
			emitCopy(done)
			c.a.B(done)
		})
		return
	}
	c.a.Store(c.kvr(), c.hvo(abi.LevelArgc), a64D)
	done := c.a.NewLabel()
	emitCopy(done)
	c.a.Bind(done)
}

// calleeDepth is amd64's: a64Depth the callee's depth word. It uses no
// other register.
func (c *a64Compiler) calleeDepth() { c.depthWord(false) }

// genDepth is amd64's: calleeDepth of the call that resumes a generator.
func (c *a64Compiler) genDepth() { c.depthWord(true) }

// depthWord is calleeDepth's, and genDepth's where gen says.
func (c *a64Compiler) depthWord(gen bool) {
	n := int64(1 + c.callSkip)
	if gen {
		n = int64(abi.GenFrames + c.callSkip)
	}
	if c.header[abi.LevelLoop] >= 0 && c.callSkip == 0 {
		none, done := c.a.NewLabel(), c.a.NewLabel()
		c.a.Load(a64Depth, c.kvr(), c.hvo(abi.LevelLoop))
		c.a.Cbz(a64Depth, none, true)
		c.depthPlus(n+1, gen)
		c.a.B(done)
		c.a.Bind(none)
		c.depthPlus(n, gen)
		c.a.Bind(done)
		return
	}
	c.depthPlus(n, gen)
}

// depthPlus is a64Depth the frame's depth word, its low bit clear, plus
// what a call of n frames adds (abi.CallDepthAdd): the clear one AND,
// the sum two ADDs of an immediate each -- the level's, unshifted, and
// the frames', shifted by twelve. A generator's resumption's, where gen
// says, has both low bits set by one ORR, and the level's ADD clears the
// low one (abi.GenDepthAdd).
func (c *a64Compiler) depthPlus(n int64, gen bool) {
	c.a.Load(a64Depth, c.kvr(), c.hvo(abi.LevelDepth))
	if gen {
		c.a.OrImm(a64Depth, a64Depth, abi.DepthEntered|abi.DepthGens, true)
		c.a.AddImm(a64Depth, a64Depth, abi.GenDepthAdd(0), true)
	} else {
		c.a.AndImm(a64Depth, a64Depth, ^uint64(abi.DepthEntered), true)
		c.a.AddImm(a64Depth, a64Depth, abi.CallDepthAdd(0), true)
	}
	c.a.AddImm(a64Depth, a64Depth, abi.DepthFrames(n), true)
}

// calledNatively is amd64's, through r: EQ then says a native call
// entered the level.
func (c *a64Compiler) calledNatively(r arm64.Reg) {
	c.a.LoadU8(r, c.kvr(), c.hvo(abi.LevelDepth))
	c.a.ShiftImm(arm64.Lsl, r, r, 63, true)
	c.a.CmpImm(r, 0, true)
}

// derivedEntry is amd64's, through t.
func (c *a64Compiler) derivedEntry(t0, t1, t2 arm64.Reg) {
	regs := [3]arm64.Reg{t0, t1, t2}
	var batch [3]derivedWord
	nb := 0
	flush := func() {
		for i := range nb {
			c.a.Load(regs[i], a64Ctx, batch[i].from)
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
		c.a.Store(a64Ctx, abi.OffNewTarget, arm64.ZR)
	}
}

// functionAt is amd64's: the address of the captures of the function at disp of
// at in the header, of a window whose register 0 it is. It uses t, and loads
// the cage's register, which an entry does not come with.
func (c *a64Compiler) functionAt(base, at arm64.Reg, disp int32, t arm64.Reg) {
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	c.a.LoadU32(t, at, disp)
	c.capturesOf(t, t)
	c.a.Store(base, c.hvo(abi.LevelUpvalues), t)
}

// capturesOf is amd64's: the address of the captures of the function whose
// reference ref is, in dst.
func (c *a64Compiler) capturesOf(dst, ref arm64.Reg) {
	c.refToPtr(dst, ref)
	c.a.AddImm(dst, dst, int64(c.enc.FuncCaptures), true)
}

// headerAt is amd64's: the level's header words an entry makes, past the
// operands' first, in base, its closure cl. Where its captured bindings' cells
// are is functionAt's to say.
func (c *a64Compiler) headerAt(base, cl arm64.Reg) {
	c.a.Store(base, c.hvo(abi.LevelClosure), cl)
	c.a.Store(base, c.hvo(abi.LevelOpen), arm64.ZR)
	if c.header[abi.LevelCells] >= 0 {
		c.a.Store(base, c.hvo(abi.LevelCells), arm64.ZR)
	}
	// As amd64's: the core's depth word too.
	c.a.Store(base, c.hvo(abi.LevelDepth), a64Depth)
	if c.header[abi.LevelLoop] >= 0 {
		// As amd64's: no loop under way, where the code makes them.
		c.a.Store(base, c.hvo(abi.LevelLoop), arm64.ZR)
	}
	for _, w := range [5]abi.LevelWord{
		abi.LevelCallCallee,
		abi.LevelNewTarget,
		abi.LevelFunction,
		abi.LevelGenObject,
		abi.LevelGenCursor,
	} {
		if c.header[w] >= 0 {
			c.a.Store(base, c.hvo(w), arm64.ZR)
		}
	}
}

// callWord is amd64's: the caller's operands' first, a64Stack, in X19,
// which the callee's entry writes as its frame record's call.
func (c *a64Compiler) callWord() {
	c.a.MovRR(arm64.Reg(19), a64Stack)
}

// a64Cont is amd64Cont: a native call's continuation and lazy prefix.
type a64Cont struct {
	_          [0]func()
	st         *abi.CallState
	cont, lazy arm64.Label
	// call is amd64Cont's.
	call *ssa.Value
	// index is amd64Cont's.
	index int32
	// link is amd64Cont's.
	link *abi.GoCallState
}

// callMarker is amd64's: the call marker of the code's index'th call
// state, two words of data, 8-byte aligned (a NOP before them where they
// would not be, never run either), a linked one's call's description
// before it (link). It binds l, the label it is read by its distance from,
// right after it: one run, which no pool of the assembler's comes into.
func (c *a64Compiler) callMarker(index int32, link *abi.GoCallState, l arm64.Label) {
	pad := c.a.Len() % 8
	n := pad + abi.CallMarkerSize
	if link != nil {
		n += abi.CallLinkSize
	}
	c.a.Fixed(n, l, func() {
		if pad != 0 {
			c.a.Word(0xd503201f) // NOP, never run: the data 8-aligned
		}
		m := abi.CallMarker(uint32(c.f.Self), uint32(index))
		if link != nil {
			c.a.Data64(uint64(uintptr(unsafe.Pointer(link))))
			m = abi.CallMarker(uint32(c.f.Self), uint32(index)|abi.CallMarkerLinked)
		}
		c.a.Data64(m)
	})
}

// bindCont is amd64's: back bound past its call's marker.
func (c *a64Compiler) bindCont(back arm64.Label) {
	bound := false
	for _, k := range c.conts {
		if k.cont == back {
			c.callMarker(k.index, k.link, back)
			bound = true
			break
		}
	}
	if !bound {
		c.a.Bind(back)
	}
	c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	c.returned()
}

// lazyExit is where a native call of the code returns once the code is
// invalid, as amd64's, kind its exit's.
func (c *a64Compiler) lazyExit(kind uint64) {
	// a64CallLink, the return's own address, is free; the answer is in
	// a64RetNum, a64A. As amd64's: the level's frame registers where Go
	// reads them.
	c.frameOut()
	// As amd64's: the address the return went to, or a deep call's
	// continuation, in ExitSite.
	c.a.Store(a64Ctx, abi.OffExitSite, a64CallLink)
	// The window that ended, in X4, as amd64's.
	c.a.Store(a64Ctx, abi.OffResumeBase, arm64.Reg(4))
	c.a.MovRR(a64CallLink, a64Ctx)
	c.a.Store(a64CallLink, abi.OffRetValue+c.enc.NumOffset, a64RetNum)
	c.movImm(a64CallLink, kind)
	c.a.Store(a64Ctx, abi.OffExitKind, a64CallLink)
	c.a.Ret()
}

// joinCheck is amd64's.
func (c *a64Compiler) joinCheck(v *ssa.Value) {
	left, joined := c.a.NewLabel(), c.a.NewLabel()
	for i := 1; i+1 < len(v.Args); i += 2 {
		k, x := v.Args[i], v.Args[i+1]
		if ks, ok := keepCellIndex(x.Shadow); ok {
			c.a.Load(a64B, c.kvr(), c.keepDisp(ks))
		} else if x.Shadow != nil && cellSource(x.Shadow) {
			base, off := c.cellWord(x.Shadow, 0, a64A)
			c.a.Load(a64B, base, off)
		} else if x.Shadow != nil {
			done := c.a.NewLabel()
			c.movImm(a64B, 0)
			r := c.gpr(x.Shadow, a64A)
			c.a.Cbz(r, done, true)
			c.a.Load(a64B, r, 0)
			c.a.Bind(done)
		} else if o, static := c.origin.Of(x); static && o >= 0 {
			base, disp := c.slotAddr(o, a64A)
			c.a.Load(a64B, base, disp)
		} else {
			c.a.MovRR(a64B, c.gpr(x, a64A))
		}
		c.a.Load(a64C, c.kvr(), c.keepDisp(k.Index))
		c.a.Cmp(a64B, a64C, true)
		c.a.BCond(arm64.NE, left)
	}
	c.a.B(joined)
	c.a.Bind(left)
	call := v.Args[0]
	c.gprInto(call, a64RetNum)
	// As amd64's: the call's continuation in a64CallLink.
	c.a.MovRR(a64CallLink, arm64.ZR)
	for _, k := range c.conts {
		if k.call == call {
			c.a.Adr(a64CallLink, k.cont)
			break
		}
	}
	if !c.joinLeftUsed {
		c.joinLeft, c.joinLeftUsed = c.a.NewLabel(), true
	}
	c.a.B(c.joinLeft)
	c.a.Bind(joined)
}

// windowHighWater is amd64's: the VM's stack's high water raised past the
// n slots of the window at D. It uses A, B and C.
func (c *a64Compiler) windowHighWater(n int) {
	c.a.Load(a64A, a64Ctx, abi.OffStackBase)
	c.a.Op(arm64.Sub, a64A, a64D, a64A, true)
	c.a.ShiftImm(arm64.Lsr, a64A, a64A, c.valueShift(), true)
	c.a.AddImm(a64A, a64A, int64(n), true)
	kept := c.a.NewLabel()
	c.a.Load(a64B, a64Ctx, abi.OffStackHigh)
	c.a.Load(a64C, a64B, 0)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.LS, kept)
	c.a.Store(a64B, 0, a64A)
	c.a.Bind(kept)
}

// windowLeft is amd64's: the cold path to to of a native call that wrote n
// slots of its callee's window and leaves without the callee's call entry,
// the high water raised past them.
func (c *a64Compiler) windowLeft(n int, to arm64.Label) arm64.Label {
	l := c.a.NewLabel()
	c.addCold(a64Cold{kind: a64ColdWindowLeft, l0: l, l1: to, i0: int32(n)})
	return l
}

// windowLeftRaise raises the VM's stack's high water n slots past the
// stack's top. It uses A, B and C.
func (c *a64Compiler) windowLeftRaise(n int32) {
	c.a.Load(a64A, a64Ctx, abi.OffStackTop)
	c.a.Load(a64A, a64A, 0)
	c.a.AddImm(a64A, a64A, int64(n), true)
	kept := c.a.NewLabel()
	c.a.Load(a64B, a64Ctx, abi.OffStackHigh)
	c.a.Load(a64C, a64B, 0)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.LS, kept)
	c.a.Store(a64B, 0, a64A)
	c.a.Bind(kept)
}

// callEntry is the function's call entry, as amd64's. It uses every
// register.
func (c *a64Compiler) callEntry() {
	vs := int32(c.enc.ValueSize)
	// As amd64's: the frame's registers made here, the locals' address in
	// base.
	const base, at, top = a64Locals, arm64.Reg(5), arm64.Reg(6)
	// As amd64's: the frame record's words kept past the frame's making.
	const recRet, recWin, recCall = arm64.Reg(7), arm64.Reg(8), arm64.Reg(19)
	// As amd64's: the caller's context, no level's words in it.
	c.a.MovRR(recRet, a64CallRet)
	c.a.MovRR(recWin, a64Locals)
	c.a.Load(at, a64Ctx, abi.OffStackTop)
	c.a.Load(base, at, 0)
	c.a.AddImm(top, base, int64(c.callFrameSize()), true)
	if c.f.FrameArgs {
		// As amd64's: the argument area's slots; clamped count kept in a64D
		// past HighSeen's check.
		c.areaArgc(a64D)
		c.a.AddLsl(top, top, a64D, 0)
	}
	c.a.Store(at, 0, top)
	// The high water as amd64's: raised past the frame only where the
	// context found it lower (abi.Context's HighSeen).
	same, raise := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(a64A, a64Ctx, abi.OffHighSeen)
	c.a.Cmp(top, a64A, true)
	c.a.BCond(arm64.HI, raise)
	c.addCold(a64Cold{kind: a64ColdCallEntryRaise, l0: raise, l1: same})
	c.a.Bind(same)
	c.a.Load(at, a64Ctx, abi.OffStackBase)
	c.a.AddLsl(base, at, base, c.valueShift())
	c.a.AddImm(a64Stack, base, int64(c.callRegs()+c.f.Scratch)*int64(vs), true)
	if c.f.FrameArgs {
		// Clamped argument count from a64D -> top, reused by argsEntry.
		c.a.MovRR(top, a64D)
		c.a.AddLsl(a64Stack, a64Stack, top, c.valueShift())
	}
	c.headerAt(a64Stack, a64CallClosure)
	c.functionAt(a64Stack, a64Locals, 0, a64CallClosure)
	c.a.Load(at, a64CallLink, c.enc.LinkIn)
	c.a.AddImm(at, at, 1, true)
	c.a.Store(a64CallLink, c.enc.LinkIn, at)
	c.derivedEntry(a64A, a64B, a64C)
	if c.f.FrameArgs {
		c.argsEntry(base, at, top, true)
	}
	if !c.f.ParamsOnly && !c.f.StartOnly && c.f.Params < c.f.InitLocals() {
		c.movImm(a64A, c.enc.Undefined)
		for i := c.f.Params; i < c.f.InitLocals(); i++ {
			c.a.Store(base, int32(i)*vs+c.enc.NumOffset, a64A)
		}
	}
	// As amd64's: last, its record, the call's word in recCall.
	c.frameRecord(base, recRet, recCall, recWin)
}

// block emits one block. next is the block laid out after it.
func (c *a64Compiler) block(b *ssa.Block, next *ssa.Block) {
	c.setBudget(c.blockCtx(b))
	defer c.setBudget(-1)
	if f := c.flushIn(b); f >= 0 {
		// As amd64's: a loop's way out to a block of its own, bound in
		// the loop's context.
		c.budgetFlush(arm64.Reg(c.budgetReg(f)))
		c.setBudget(-1)
		c.setOut(false)
	}
	if b.PC < 0 {
		if b != c.entered {
			c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
			c.a.Load(a64Stack, a64Ctx, abi.OffStack)
			c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
		}
		if c.opts.PoisonSpills {
			for i := range min(c.keepBase()-c.core.spillBase(), poisonedSlots) {
				c.movImm(a64A, SpillPoison(uint64(c.f.Self), i))
				c.a.Store(a64Stack, c.spillDisp(i), a64A)
			}
		}
		if c.f.StartOnly && c.f.Params < c.f.InitLocals() && b == c.entryAt(0) {
			// As amd64's: the frame's locals past its parameters, undefined.
			vs := int32(c.enc.ValueSize)
			c.movImm(a64A, c.enc.Undefined)
			for i := c.f.Params; i < c.f.InitLocals(); i++ {
				c.a.Store(a64Locals, int32(i)*vs+c.enc.NumOffset, a64A)
			}
		}
	}
	for _, v := range b.Values {
		if c.skipValue(v) {
			continue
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
				c.spillStoreF(slot, arm64.FReg(reg))
			} else if isWideInt(v) {
				c.spillStoreWide(slot, arm64.Reg(reg))
			} else {
				c.spillStore(slot, arm64.Reg(reg))
			}
		}
		if k := c2LoopOf(c.budget); k >= 0 && v == c.c2s[k].a {
			// As amd64's: the turn's i is a - 1 from here.
			c.setBudget(c2Ctx(k, c2AtA))
		}
	}
	c.safePos, c.safeAtBlock = c.endPos(b), false
	switch b.Kind {
	case ssa.BlockPlain:
		c.edge(b, b.Succs[0], next)
	case ssa.BlockIf:
		c.branch(b, next)
	case ssa.BlockReturn:
		c.leaveLoop()
		if c.f.GenEntry || !c.returnFast(b.Control) {
			r := c.gpr(b.Control, a64A)
			c.a.Store(a64Ctx, abi.OffRet, r)
		}
		c.movImm(a64A, abi.ExitReturn)
		c.a.Store(a64Ctx, abi.OffExitKind, a64A)
		c.movImm(a64A, uint64(b.PC))
		c.a.Store(a64Ctx, abi.OffExitSite, a64A)
		if c.f.GenEntry {
			// As amd64's: a generator a loop's step resumed natively
			// finishes there.
			c.genReturn()
			c.returnNative()
			break
		}
		// As amd64's: to Go, the level that left in the context.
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
func (c *a64Compiler) edge(from, to, next *ssa.Block) {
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
	defer c.setBudget(from_)
	fromC2, toCtx := c2LoopOf(from_), c.c2EntryCtx(to)
	toC2 := c2LoopOf(toCtx)
	if fromC2 >= 0 && fromC2 != toC2 {
		// As amd64's: out of a C2 loop, its count charged out before the
		// moves.
		c.c2Shared(from_, false)
		c.setBudget(-1)
	}
	if from_ >= 0 && from_ != to_ && c.flushIn(to) != from_ {
		// As amd64's: out of a budget loop, its register stored back, or
		// at the start of the block it goes to.
		c.budgetFlush(arm64.Reg(c.budgetReg(from_)))
		c.setBudget(-1)
		c.setOut(false)
	}
	c.phiMoves(to, idx)
	// As amd64's: the poll's test jumps to the header where nothing of the edge
	// follows it.
	last := to != next && (to_ < 0 || to_ == from_) && (toC2 < 0 || toC2 == fromC2)
	if to.LoopHeader && to.Backedge[idx] && toC2 >= 0 && toC2 == fromC2 {
		if c.c2BackEdge(toC2, to, last); last {
			return
		}
	} else if to.LoopHeader && to.Backedge[idx] && to_ >= 0 && to_ == from_ {
		// As amd64's: round a budget loop, its register counted.
		r := arm64.Reg(c.budgetReg(to_))
		poll := c.a.NewLabel()
		c.a.SubsImm(r, r, 1, true)
		if last {
			header := c.labels[to.ID]
			c.a.BCond(arm64.GT, header)
			c.a.B(poll)
			c.addCold(a64Cold{kind: a64ColdEdgePollBudget, l0: poll, l1: header, r: r, b: to})
			return
		}
		turned := c.a.NewLabel()
		c.a.BCond(arm64.LE, poll)
		c.a.Bind(turned)
		c.addCold(a64Cold{kind: a64ColdEdgePollBudget, l0: poll, l1: turned, r: r, b: to})
	} else if to.LoopHeader && to.Backedge[idx] {
		poll := c.a.NewLabel()
		c.countBudget()
		if last {
			header := c.labels[to.ID]
			c.a.BCond(arm64.GT, header)
			c.a.B(poll)
			c.addCold(a64Cold{kind: a64ColdEdgePoll, l0: poll, l1: header, b: to})
			return
		}
		c.a.BCond(arm64.LE, poll)
		// As amd64's: back from the poll to what follows it on the edge.
		polled := c.a.NewLabel()
		c.a.Bind(polled)
		c.addCold(a64Cold{kind: a64ColdEdgePoll, l0: poll, l1: polled, b: to})
	}
	if to_ >= 0 && to_ != from_ {
		// As amd64's: into a budget loop, its register empty.
		c.budgetStart(arm64.Reg(c.budgetReg(to_)))
		c.setBudget(to_)
	}
	if toC2 >= 0 && toC2 != fromC2 {
		// As amd64's: into a C2 loop, after the moves, its base and due
		// turn.
		c.setBudget(toCtx)
		c.c2Shared(toCtx, true)
	}
	if to != next {
		c.a.B(c.labels[to.ID])
	}
}

// phiMoves performs the parallel move of an edge's phi arguments, as the
// core schedules it.
func (c *a64Compiler) phiMoves(to *ssa.Block, idx int) {
	for _, st := range c.phiSchedule(to, idx) {
		switch {
		case st.park == nil:
			c.moveValue(st.dst, st.src, st.parked)
		case isFloat(st.park):
			c.a.FMov(a64F0, c.fpr(st.park, a64F0))
		default:
			c.a.MovRR(a64C, c.gpr(st.park, a64C))
		}
	}
}

// moveValue copies src into dst's location; parked sources are in scratch.
func (c *a64Compiler) moveValue(dst, src *ssa.Value, parked bool) {
	if isFloat(dst) {
		x := a64F0
		if !parked {
			x = c.fpr(src, a64F1)
		}
		c.setF(dst, x)
		return
	}
	if l := c.locAt(dst); l.reg >= 0 && !parked {
		c.gprInto(src, arm64.Reg(l.reg))
		return
	}
	r := a64C
	if !parked {
		r = c.gpr(src, a64A)
	}
	c.setG(dst, r)
}

// a64Compare is the condition an FCMP of x with y leaves for a comparison
// operator: each is false when unordered, but NE, which JavaScript's !=
// wants true for NaN.
func a64Compare(op ir.Operator) arm64.Cond {
	switch op {
	case ir.Lt:
		return arm64.MI
	case ir.Le:
		return arm64.LS
	case ir.Gt:
		return arm64.GT
	case ir.Ge:
		return arm64.GE
	case ir.Eq:
		return arm64.EQ
	}
	return arm64.NE
}

// cmpI32 is amd64's: the W registers compared, a constant the
// immediate, and the condition returned. It uses A and B.
func (c *a64Compiler) cmpI32(v *ssa.Value) arm64.Cond {
	op, x, y := ir.Operator(v.Aux&^ssa.CmpUnsigned), v.Args[0], v.Args[1]
	if x.Op == ssa.OpConstI32 && y.Op != ssa.OpConstI32 {
		x, y, op = y, x, mirrored(op)
	}
	if y.Op == ssa.OpConstI32 {
		c.a.CmpImm(c.gpr(x, a64A), int64(int32(uint32(y.Const.Bits))), false)
	} else {
		c.a.Cmp(c.gpr(x, a64A), c.gpr(y, a64B), false)
	}
	switch op {
	case ir.Eq:
		return arm64.EQ
	case ir.Ne:
		return arm64.NE
	}
	return a64CmpCond(op, v.Aux&ssa.CmpUnsigned != 0)
}

// a64Target is where a branch's test goes, as amd64's target: to yes
// where its value is true, to no where it is false; fall is the label
// bound right after the test's code, or a64NoLabel.
type a64Target struct{ yes, no, fall arm64.Label }

// a64NoLabel is a target's fall where no label follows the test.
const a64NoLabel = arm64.Label(-1)

// not is t for the negation of its value.
func (t a64Target) not() a64Target { return a64Target{t.no, t.yes, t.fall} }

// jumpIf goes to t.yes where cond holds, and to t.no where it does not:
// one jump where either follows.
func (c *a64Compiler) jumpIf(t a64Target, cond arm64.Cond) {
	switch {
	case t.fall == t.no:
		c.a.BCond(cond, t.yes)
	case t.fall == t.yes:
		c.a.BCond(cond.Invert(), t.no)
	default:
		c.a.BCond(cond, t.yes)
		c.a.B(t.no)
	}
}

// jumpIfZero goes to t.yes where r is zero, and to t.no where it is not.
func (c *a64Compiler) jumpIfZero(t a64Target, r arm64.Reg, wide bool) {
	switch {
	case t.fall == t.no:
		c.a.Cbz(r, t.yes, wide)
	case t.fall == t.yes:
		c.a.Cbnz(r, t.no, wide)
	default:
		c.a.Cbz(r, t.yes, wide)
		c.a.B(t.no)
	}
}

// jumpTo goes to l, one of t's, unless it follows.
func (c *a64Compiler) jumpTo(t a64Target, l arm64.Label) {
	if l != t.fall {
		c.a.B(l)
	}
}

// branch emits an If block's end, as amd64's does: the test of its
// control, which jumps to each successor's edge, or to the successor
// itself where the edge moves nothing; then the edges' code.
func (c *a64Compiler) branch(b *ssa.Block, next *ssa.Block) {
	type way struct {
		to     *ssa.Block
		label  arm64.Label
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
	// As amd64's: an edge out of a loop the other stays in, with the cold
	// code.
	var out [2]bool
	for i, w := range ways {
		o := ways[1-i]
		out[i] = !w.direct && c.leaves(b, w.to, o.to) && (!o.direct || o.to == next)
	}
	fall := a64NoLabel
	switch {
	case !ways[0].direct && !out[0]:
		fall = ways[0].label
	case !ways[1].direct && !out[1]:
		fall = ways[1].label
	case next != nil:
		fall = c.labels[next.ID]
	}
	c.test(b.Control, a64Target{yes.label, no.label, fall})
	for i, w := range ways {
		if w.direct {
			continue
		}
		if out[i] {
			c.addCold(a64Cold{kind: a64ColdBranchEdge, l0: w.label, b: b, i0: w.succ})
			continue
		}
		c.a.Bind(w.label)
		to := next
		if i == 0 && !ways[1].direct && !out[1] {
			to = nil
		}
		c.edge(b, w.to, to)
	}
}

// test emits a branch's test of v, a boolean, as amd64's does: a value
// the branch computes (core.fused) is compared here; any other is in its
// location.
func (c *a64Compiler) test(v *ssa.Value, t a64Target) {
	if !c.isFused(v) {
		c.jumpIfZero(t.not(), c.gpr(v, a64A), false)
		return
	}
	arg := func(i int) *ssa.Value { return v.Args[i] }
	switch v.Op {
	case ssa.OpNot:
		c.test(arg(0), t.not())
	case ssa.OpTruthF64:
		c.a.FMovToF(a64F1, arm64.ZR)
		c.a.FCmp(c.fpr(arg(0), a64F0), a64F1)
		if t.fall == t.yes {
			c.a.BCond(arm64.EQ, t.no)
			c.a.BCond(arm64.VS, t.no)
		} else {
			c.a.BCond(arm64.MI, t.yes)
			c.jumpIf(t, arm64.GT)
		}
	case ssa.OpCmpF64:
		c.a.FCmp(c.fpr(arg(0), a64F0), c.fpr(arg(1), a64F1))
		c.jumpIf(t, a64Compare(ir.Operator(v.Aux)))
	case ssa.OpCmpI64:
		c.a.Cmp(c.gpr(arg(0), a64A), c.gpr(arg(1), a64B), true)
		c.jumpIf(t, a64CmpCond(ir.Operator(v.Aux), arg(0).Type == ssa.Uint64))
	case ssa.OpCmpI32:
		if x := arg(0); c.isFused(x) {
			c.a.TstImm(c.gpr(x.Args[0], a64A), uint64(uint32(x.Args[1].Const.Bits)), false)
			if ir.Operator(v.Aux&^ssa.CmpUnsigned) == ir.Ne {
				t = t.not()
			}
			c.jumpIf(t, arm64.EQ)
			break
		}
		if y := arg(1); y.Op == ssa.OpConstI32 && uint32(y.Const.Bits) == 0 {
			if op := ir.Operator(v.Aux &^ ssa.CmpUnsigned); op == ir.Eq || op == ir.Ne {
				if op == ir.Ne {
					t = t.not()
				}
				c.jumpIfZero(t, c.gpr(arg(0), a64A), false)
				break
			}
		}
		c.jumpIf(t, c.cmpI32(v))
	case ssa.OpStrictNullish:
		w := c.gpr(arg(0), a64B)
		word := c.enc.Null
		if v.Aux == 1 {
			word = c.enc.Undefined
		}
		if v.Aux == 2 {
			c.movImm(a64A, c.enc.Undefined)
			c.a.Cmp(w, a64A, true)
			c.a.BCond(arm64.EQ, t.yes)
		}
		c.movImm(a64A, word)
		c.a.Cmp(w, a64A, true)
		c.jumpIf(t, arm64.EQ)
	case ssa.OpCellNone:
		c.jumpIfZero(t, c.gpr(arg(0), a64B), true)
	case ssa.OpObjectIs:
		c.movImm(a64B, v.Const.Bits)
		c.a.Cmp(c.gpr(arg(0), a64A), a64B, arg(0).Type != ssa.Tagged)
		c.jumpIf(t, arm64.EQ)
	case ssa.OpTailShallow:
		c.tailLevel(v)
		c.jumpIf(t, arm64.LO)
	case ssa.OpCodeIs:
		c.codeIs(c.gpr(arg(0), a64C), v.Calls()[0], a64GuardLabel(c, t.no))
		c.jumpIf(t, arm64.EQ)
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

// tests is the target a test's code goes to, as amd64's is: to's, or
// labels of its own, the false case following the code, or the true one
// if yesFirst.
func (c *a64Compiler) tests(to *a64Target, yesFirst bool) a64Target {
	if to != nil {
		return *to
	}
	t := a64Target{c.a.NewLabel(), c.a.NewLabel(), a64NoLabel}
	t.fall = t.no
	if yesFirst {
		t.fall = t.yes
	}
	return t
}

// setBool ends a test's code that makes a boolean, as amd64's does: yes
// at t.yes, its negation at t.no, where no branch tests it (to nil).
func (c *a64Compiler) setBool(v *ssa.Value, to *a64Target, t a64Target, yes uint64) {
	if to != nil {
		return
	}
	done := c.a.NewLabel()
	first, second := t.no, t.yes
	if t.fall == t.yes {
		first, second = t.yes, t.no
	}
	word := func(l arm64.Label) uint64 {
		if l == t.yes {
			return yes
		}
		return yes ^ 1
	}
	c.a.Bind(first)
	c.movImm(a64A, word(first))
	c.a.B(done)
	c.a.Bind(second)
	c.movImm(a64A, word(second))
	c.a.Bind(done)
	c.setG(v, a64A)
}

// looseNullish is x == null, as amd64's: null's or undefined's word, or an
// object with [[IsHTMLDDA]].
func (c *a64Compiler) looseNullish(v *ssa.Value, to *a64Target) {
	a := v.Args[0]
	t := c.tests(to, false)
	w := c.gpr(a, a64B)
	if to != nil && loopNullish(v) {
		// The object path still tests [[IsHTMLDDA]]. Only primitives
		// need the comparisons with null and undefined.
		primitive := c.a.NewLabel()
		c.heapCmpTag(w, a64A, c.enc.TagObject)
		c.a.BCond(arm64.NE, primitive)
		other := t.no
		if c.useFlags[v.ID]&loopObject != 0 {
			other = c.stubLabel(v.State, exitKind(v.Aux))
		}
		c.addCold(a64Cold{kind: a64ColdNullish, r: w, l0: primitive, l1: t.yes, l2: other})
	} else {
		for _, word := range []uint64{c.enc.Null, c.enc.Undefined} {
			c.movImm(a64A, word)
			c.a.Cmp(w, a64A, true)
			c.a.BCond(arm64.EQ, t.yes)
		}
		c.heapCmpTag(w, a64A, c.enc.TagObject)
		c.a.BCond(arm64.NE, t.no)
	}
	c.refToPtr(a64C, w)
	c.a.LoadU8(a64A, a64C, c.enc.ObjectFlags)
	c.a.TstImm(a64A, uint64(c.enc.FlagHTMLDDA), false)
	c.jumpIf(t, arm64.NE)
	c.setBool(v, to, t, 1)
}

// strictConst is amd64's (x === k of a constant k's word, or of an ASCII
// string constant's bytes). It uses A, B, C and D.
func (c *a64Compiler) strictConst(v *ssa.Value, to *a64Target) bool {
	if x, k, ok := v.WordConstant(); ok {
		t := c.tests(to, true)
		w := c.gpr(x, a64A)
		switch {
		case k.Kind == ir.Number && k.Bits&^(1<<63) > 0x7FF0000000000000:
			// NaN equals nothing.
			c.jumpTo(t, t.no)
		case k.Kind == ir.Number && k.Bits&^(1<<63) == 0:
			// 0 and -0, whose words differ by the sign alone.
			c.a.ShiftImm(arm64.Lsl, a64B, w, 1, true)
			c.jumpIfZero(t, a64B, true)
		default:
			c.movImm(a64B, c.constWord(k))
			c.a.Cmp(w, a64B, true)
			c.jumpIf(t, arm64.EQ)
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
	w := c.gpr(x, a64A)
	c.heapCmpTag(w, a64B, c.enc.TagString)
	c.a.BCond(arm64.NE, no)
	c.refToPtr(a64C, w)
	c.a.LoadU32(a64A, a64C, c.enc.StrLength)
	c.a.CmpImm(a64A, int64(len(k)), false)
	c.a.BCond(arm64.NE, no)
	if len(k) > 0 {
		again, rope := c.a.NewLabel(), c.a.NewLabel()
		c.a.Bind(again)
		c.a.LoadU8(a64A, a64C, c.enc.HeaderKind)
		c.a.CmpImm(a64A, int64(c.enc.KindFlatASCII), false)
		c.a.BCond(arm64.NE, c.thinString(a64C, a64A, again, rope))
		chunk := func(at, size int) {
			var u uint64
			for i := size - 1; i >= 0; i-- {
				u = u<<8 | uint64(k[at+i])
			}
			text := c.enc.StringHdrSize + int32(at)
			switch size {
			case 8:
				c.a.Load(a64A, a64C, text)
			case 4:
				c.a.LoadU32(a64A, a64C, text)
			case 2:
				c.a.LoadU16(a64A, a64C, text)
			default:
				c.a.LoadU8(a64A, a64C, text)
			}
			c.movImm(a64D, numberConst(u))
			c.a.Cmp(a64A, a64D, true)
			c.a.BCond(arm64.NE, no)
		}
		strBytes(len(k), chunk)
		c.jumpTo(t, yes)
		exit := c.stubLabel(v.State, exitKind(v.Aux))
		c.addCold(a64Cold{kind: a64ColdStrictRope, v: v, l0: rope, l1: exit, l2: yes, l3: no})
	} else {
		c.jumpTo(t, yes)
	}
	c.setBool(v, to, t, 1)
	return true
}

// eqTagged is OpEqTagged, as amd64's.
func (c *a64Compiler) eqTagged(v *ssa.Value, guard a64Guard, to *a64Target) {
	if (v.Op == ssa.OpEqWord || v.Index == 1) && c.strictConst(v, to) {
		return
	}
	x, y := v.Args[0], v.Args[1]
	t := c.tests(to, true)
	yes, no := t.yes, t.no
	differ, number := c.a.NewLabel(), c.a.NewLabel()
	exit := c.stubLabel(v.State, exitKind(v.Aux))
	if c.enc.CallGo != 0 && exitKind(v.Aux) == abi.ExitHost {
		// As amd64's: what native code does not compare, Go does
		// (ssa.GoEqual).
		stub := exit
		exit = c.a.NewLabel()
		c.addCold(a64Cold{kind: a64ColdEqGo, v: v, l0: exit, l1: stub, l2: yes, l3: no})
	}
	wx, wy := c.gpr(x, a64A), c.gpr(y, a64B)
	c.a.Cmp(wx, wy, true)
	c.a.BCond(arm64.NE, differ)
	c.movImm(a64C, abi.NumberLimit)
	c.a.Cmp(wx, a64C, true)
	c.a.BCond(arm64.LO, number)
	// Every non-number 8-byte Value with equal bits (oddball, same-Ref
	// object/string/symbol/HeapBigInt, or same ShortBigInt) equals itself.
	c.a.B(yes)
	c.a.Bind(number)
	c.a.FMovToF(a64F0, wx)
	c.a.FCmp(a64F0, a64F0)
	c.a.BCond(arm64.VS, no)
	c.a.B(yes)
	c.a.Bind(differ)
	if v.Op == ssa.OpEqWord || v.Index == 1 {
		// Strict === of unequal 64-bit words: equal only for +0/-0
		// ((wx|wy)<<1 == 0) or two distinct-Ref Strings or HeapBigInts.
		// All numbers, oddballs, and TagObject values are strictly below
		// TagString, so only >= TagString jumps to the cold same-tag check.
		sameTag := c.a.NewLabel()
		c.addCold(a64Cold{kind: a64ColdEqStringUnits, v: v, l0: sameTag, l1: exit, l2: yes, l3: no, flags: 1})
		if c.enc.TagString < c.enc.TagHeapBigInt {
			c.movImm(a64C, c.enc.TagString)
			c.a.Cmp(wx, a64C, true)
			c.a.BCond(arm64.HS, sameTag)
		} else {
			c.a.Op(arm64.Eor, a64C, wx, wy, true)
			c.a.ShiftImm(arm64.Lsr, a64C, a64C, 32, true)
			c.a.Cbz(a64C, sameTag, true)
		}
		c.a.Op(arm64.Orr, a64C, wx, wy, true)
		c.a.Op(arm64.Adds, arm64.ZR, a64C, a64C, true)
		c.jumpIf(t, arm64.EQ)
		c.setBool(v, to, t, 1)
		return
	}
	// Loose == of unequal bit patterns: two numbers compare as numbers;
	// null/undefined/HTMLDDA, booleans, distinct objects/symbols, and
	// distinct strings go to a64ColdEqLoose.
	loose, units := c.a.NewLabel(), c.a.NewLabel()
	c.addCold(a64Cold{kind: a64ColdEqLoose, v: v, l0: loose, l1: exit, l2: yes, l3: no, l4: units})
	c.addCold(a64Cold{kind: a64ColdEqStringUnits, v: v, l0: units, l1: exit, l2: yes, l3: no})
	c.movImm(a64C, abi.NumberLimit)
	c.a.Cmp(wx, a64C, true)
	c.a.BCond(arm64.HS, loose)
	c.a.Cmp(wy, a64C, true)
	c.a.BCond(arm64.HS, loose)
	c.a.FMovToF(a64F0, wx)
	c.a.FMovToF(a64F1, wy)
	c.a.FCmp(a64F0, a64F1)
	c.jumpIf(t, arm64.EQ)
	c.setBool(v, to, t, 1)
}

// stringBytes compares two strings of equal UTF-16 length by their bytes, as
// amd64's does: their engine-heap StringHeader cage pointers are in a64F1 and
// a64C, the length in a64A. Supports both KindFlatASCIIString (+StringHdrSize)
// and KindFlatUTF8String (+StringHdrSize+8), and a flattened rope as the string
// it leads to; other strings and those longer than abi.MaxEqualUnits exit.
func (c *a64Compiler) stringBytes(exit, yes, no arm64.Label) {
	c.a.CmpImm(a64A, abi.MaxEqualUnits, true)
	c.a.BCond(arm64.HI, exit)
	c.a.FMovFromF(a64A, a64F1)
	x, y := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(x)
	c.a.LoadU8(a64B, a64A, c.enc.HeaderKind)
	c.a.AddImm(a64B, a64B, -int64(c.enc.KindFlatASCII), false)
	c.a.CmpImm(a64B, 1, false)
	c.a.BCond(arm64.HI, c.thinString(a64A, a64B, x, exit))
	c.a.AddImm(a64D, a64A, int64(c.enc.StringHdrSize), true)
	c.a.AddLsl(a64D, a64D, a64B, 3) // x data ptr
	c.a.Bind(y)
	c.a.LoadU8(a64B, a64C, c.enc.HeaderKind)
	c.a.AddImm(a64B, a64B, -int64(c.enc.KindFlatASCII), false)
	c.a.CmpImm(a64B, 1, false)
	c.a.BCond(arm64.HI, c.thinString(a64C, a64B, y, exit))
	c.a.LoadU32(arm64.X27, a64A, c.enc.StrByteLen)
	c.a.LoadU32(a64A, a64C, c.enc.StrByteLen)
	c.a.Cmp(arm64.X27, a64A, false)
	c.a.BCond(arm64.NE, no)
	c.a.AddImm(a64C, a64C, int64(c.enc.StringHdrSize), true)
	c.a.AddLsl(a64C, a64C, a64B, 3) // y data ptr
	c.a.MovRR(a64B, a64A)           // byteLen
	c.a.MovRR(a64A, a64D)           // x data ptr
	words, bytes := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(words)
	c.a.CmpImm(a64B, 8, true)
	c.a.BCond(arm64.LO, bytes)
	c.a.Load(a64D, a64A, 0)
	c.a.Load(arm64.X27, a64C, 0)
	c.a.Cmp(a64D, arm64.X27, true)
	c.a.BCond(arm64.NE, no)
	c.a.AddImm(a64A, a64A, 8, true)
	c.a.AddImm(a64C, a64C, 8, true)
	c.a.AddImm(a64B, a64B, -8, true)
	c.a.B(words)
	c.a.Bind(bytes)
	c.a.Cbz(a64B, yes, true)
	c.a.LoadU8(a64D, a64A, 0)
	c.a.LoadU8(arm64.X27, a64C, 0)
	c.a.Cmp(a64D, arm64.X27, false)
	c.a.BCond(arm64.NE, no)
	c.a.AddImm(a64A, a64A, 1, true)
	c.a.AddImm(a64C, a64C, 1, true)
	c.a.AddImm(a64B, a64B, -1, true)
	c.a.B(bytes)
}

// arrayOf finds the array a value is and checks its class, as amd64's.
func (c *a64Compiler) arrayOf(v *ssa.Value, guard a64Guard) {
	if !c.objectOf(v, a64C, guard) {
		return
	}
	if v.Known {
		c.setG(v, a64C)
		return
	}
	c.refToPtr(a64A, a64C)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectClass)
	c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
	if v.Index == ssa.ArrayOfArguments && c.enc.ClassArguments != 0 {
		// Or an unmapped arguments object, as amd64's.
		ok := c.a.NewLabel()
		c.a.BCond(arm64.EQ, ok)
		c.a.CmpImm(a64B, int64(c.enc.ClassArguments), false)
		guard.jump(arm64.NE)
		c.a.LoadU8(a64B, a64A, c.enc.ObjectFlags)
		c.movImm(a64D, uint64(c.enc.FlagMapped))
		c.a.Tst(a64B, a64D, false)
		guard.jump(arm64.NE)
		c.a.Bind(ok)
		c.setG(v, a64C)
		return
	}
	guard.jump(arm64.NE)
	c.setG(v, a64C)
}

// instanceOf is amd64's: whether its value has the object its second
// argument is among its prototypes (OpInstanceOf). It uses A, B, C, D and X27.
func (c *a64Compiler) instanceOf(v *ssa.Value, guard a64Guard, to *a64Target) {
	a := v.Args[0]
	if a.Shadow == nil && c.origin.At(a) < 0 {
		// A primitive, never an instance.
		if to != nil {
			c.jumpTo(*to, to.no)
			return
		}
		c.movImm(a64B, 0)
		c.setG(v, a64B)
		return
	}
	no, yes, have, loop := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	if to != nil {
		no = to.no
	}
	w := c.gpr(a, a64A)
	c.heapCmpTag(w, a64B, c.enc.TagObject)
	c.a.BCond(arm64.NE, no)
	c.a.AndImm(a64C, w, 0xFFFFFFFF, true)
	c.a.CmpImm(a64C, 0, true)
	guard.jump(arm64.EQ)
	c.refToPtr(a64B, a64C)
	p := c.gpr(v.Args[1], a64A)
	c.a.Load(arm64.X27, a64Ctx, abi.OffShapeTable)
	ended := c.a.NewLabel()
	c.addColdFunc(func() {
		c.a.Bind(ended)
		c.a.LoadU8(a64C, a64B, c.enc.ObjectClass)
		c.a.CmpImm(a64C, int64(c.enc.ClassProxy), false)
		guard.jump(arm64.EQ)
		if c.enc.FlagPoly != 0 {
			c.a.LoadU8(a64C, a64B, c.enc.ObjectFlags+1)
			c.a.TstImm(a64C, uint64(c.enc.FlagPoly), false)
			c.a.BCond(arm64.EQ, no)
			// Slot 0 holds Obj(proto) or Null (whose low 32 bits are 0 == RefNull).
			c.heapObjPropsPtr(a64C, a64B)
			c.a.LoadU32(a64C, a64C, 0)
			c.a.Cbnz(a64C, have, false)
		}
		c.a.B(no)
	})
	c.a.Bind(loop)
	c.a.LoadU32(a64C, a64B, c.enc.HeaderAux32)
	c.a.AddLsl(a64D, arm64.X27, a64C, 3)
	c.a.Load(a64C, a64D, 0)
	c.a.Cbz(a64C, ended, true)
	c.a.LoadU32(a64C, a64C, c.enc.ShapeProto)
	c.a.Bind(have)
	c.a.Cmp(a64C, p, false) // the references, the value's low 32 bits
	c.a.BCond(arm64.EQ, yes)
	c.a.Cbz(a64C, ended, false)
	c.refToPtr(a64B, a64C)
	c.a.B(loop)
	c.a.Bind(yes)
	if to != nil {
		c.jumpTo(*to, to.yes)
		return
	}
	done := c.a.NewLabel()
	c.movImm(a64B, 1)
	c.a.B(done)
	c.a.Bind(no)
	c.movImm(a64B, 0)
	c.a.Bind(done)
	c.setG(v, a64B)
}

// primitive is amd64's (OpPrimitive). It uses A and B.
func (c *a64Compiler) primitive(v *ssa.Value, guard a64Guard) {
	ok := c.a.NewLabel()
	w := c.gpr(v.Args[0], a64B)
	c.movImm(a64A, abi.NumberLimit)
	c.a.Cmp(w, a64A, true)
	c.a.BCond(arm64.LO, ok)
	c.heapCmpTag(w, a64A, c.enc.TagString)
	c.a.BCond(arm64.EQ, ok)
	for _, word := range []uint64{c.enc.True, c.enc.False, c.enc.Null} {
		c.movImm(a64A, word)
		c.a.Cmp(w, a64A, true)
		c.a.BCond(arm64.EQ, ok)
	}
	c.movImm(a64A, c.enc.Undefined)
	c.a.Cmp(w, a64A, true)
	guard.jump(arm64.NE)
	c.a.Bind(ok)
}

// typeIs is amd64's (OpTypeIs). It uses A, B and C.
func (c *a64Compiler) typeIs(v *ssa.Value, guard a64Guard, to *a64Target) {
	a := v.Args[0]
	t := c.tests(to, false)
	// it is the type's, as amd64's.
	it := t
	if to != nil && v.Const.Bits == 1 {
		it = t.not()
	}
	yes, no := it.yes, it.no
	w := c.gpr(a, a64B)
	cmp := func(word uint64) {
		c.movImm(a64A, word)
		c.a.Cmp(w, a64A, true)
	}
	is := func(word uint64) {
		cmp(word)
		c.a.BCond(arm64.EQ, yes)
	}
	switch v.Index {
	case ir.TypeNumber:
		cmp(abi.NumberLimit)
		c.jumpIf(it, arm64.LO)
	case ir.TypeString:
		c.heapCmpTag(w, a64A, c.enc.TagString)
		c.jumpIf(it, arm64.EQ)
	case ir.TypeBoolean:
		if c.enc.True>>32 == c.enc.False>>32 {
			c.heapCmpTag(w, a64A, c.enc.True)
			c.jumpIf(it, arm64.EQ)
		} else {
			is(c.enc.True)
			cmp(c.enc.False)
			c.jumpIf(it, arm64.EQ)
		}
	case ir.TypeSymbol:
		c.heapCmpTag(w, a64A, c.enc.TagSymbol)
		c.jumpIf(it, arm64.EQ)
	case ir.TypeBigInt:
		cmp(c.enc.ShortBigBase)
		c.a.BCond(arm64.HS, yes)
		c.heapCmpTag(w, a64A, c.enc.TagHeapBigInt)
		c.jumpIf(it, arm64.EQ)
	case ir.TypeNone:
		c.jumpTo(it, no)
	case ir.TypeReceiver:
		c.heapCmpTag(w, a64A, c.enc.TagObject)
		c.jumpIf(it, arm64.EQ)
	case ir.TypeUndefined, ir.TypeFunction, ir.TypeObject:
		switch v.Index {
		case ir.TypeUndefined:
			is(c.enc.Undefined)
		case ir.TypeObject:
			is(c.enc.Null)
		}
		c.heapCmpTag(w, a64A, c.enc.TagObject)
		c.a.BCond(arm64.NE, no)
		c.refToPtr(a64C, w)
		c.a.LoadU8(a64A, a64C, c.enc.ObjectFlags)
		c.movImm(a64B, uint64(c.enc.FlagHTMLDDA))
		c.a.Tst(a64A, a64B, false)
		if v.Index == ir.TypeUndefined {
			c.jumpIf(it, arm64.NE)
		} else {
			c.a.BCond(arm64.NE, no)
			fn, obj := yes, no
			if v.Index == ir.TypeObject {
				fn, obj = no, yes
			}
			c.a.LoadU8(a64A, a64C, c.enc.ObjectClass)
			c.a.CmpImm(a64A, int64(c.enc.ClassFunction), false)
			c.a.BCond(arm64.EQ, fn)
			c.a.CmpImm(a64A, int64(c.enc.ClassProxy), false)
			guard.jump(arm64.EQ)
			c.jumpTo(it, obj)
		}
	}
	c.setBool(v, to, t, v.Const.Bits^1)
}

func (c *a64Compiler) objectOf(v *ssa.Value, dst arm64.Reg, guard a64Guard) bool {
	w := c.gpr(v.Args[0], a64A)
	if !v.Known && c.useFlags[v.ID]&knownTag == 0 {
		c.heapCmpTag(w, a64B, c.enc.TagObject)
		guard.jump(arm64.NE)
	}
	if c.useFlags[v.ID]&receiverAddr != 0 {
		c.refToPtr(dst, w)
	} else {
		c.a.AndImm(dst, w, 0xFFFFFFFF, true)
	}
	return true
}

// reference finds the reference a is, of the kind whose word is word, into
// C, as amd64's does. It uses A and B.
func (c *a64Compiler) reference(a *ssa.Value, word uint64, guard a64Guard) bool {
	w := c.gpr(a, a64A)
	c.heapCmpTag(w, a64B, word)
	guard.jump(arm64.NE)
	c.a.AndImm(a64C, w, 0xFFFFFFFF, true)
	return true
}

// sourceRef extracts the 32-bit compressed engine-heap Ref of a into C.
func (c *a64Compiler) sourceRef(a *ssa.Value) {
	w := c.gpr(a, a64A)
	c.a.AndImm(a64C, w, 0xFFFFFFFF, true)
}

// sourceAddr turns the slot in C, a record's, into the address of its
// value, as amd64's does. It uses B.
func (c *a64Compiler) sourceAddr() {
	captured, stack, found := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpImm(a64C, int64(c.f.FrameLocals), true)
	c.a.BCond(arm64.HS, captured)
	c.a.AddLsl(a64C, a64Locals, a64C, c.valueShift())
	c.a.B(found)
	c.a.Bind(captured)
	c.a.CmpImm(a64C, int64(c.f.Locals), true)
	c.a.BCond(arm64.HS, stack)
	if t := c.f.ThisSlot; t >= 0 {
		notThis := c.a.NewLabel()
		c.a.CmpImm(a64C, int64(t), true)
		c.a.BCond(arm64.NE, notThis)
		c.a.AddImm(a64C, c.ownBase(abi.LevelThisNum), int64(c.ownDisp(abi.LevelThisNum, abi.OffThis+c.enc.NumOffset)-c.enc.NumOffset), true)
		c.a.B(found)
		c.a.Bind(notThis)
	}
	c.a.AddImm(a64C, a64C, -int64(c.f.FrameLocals), true)
	c.a.ShiftImm(arm64.Lsl, a64C, a64C, 2, true)
	c.a.Load(a64B, c.kvr(), c.hvo(abi.LevelUpvalues))
	c.a.Op(arm64.Add, a64C, a64C, a64B, true)
	c.a.LoadU32(a64C, a64C, 0)
	c.refToPtr(a64C, a64C)
	c.a.LoadU32(a64C, a64C, c.enc.HeaderAux32)
	c.refToPtr(a64C, a64C)
	c.a.B(found)
	c.a.Bind(stack)
	c.a.AddImm(a64C, a64C, -int64(c.f.Locals), true)
	c.a.AddLsl(a64C, a64Stack, a64C, c.valueShift())
	c.a.Bind(found)
}

// propStore stores a value in a property, global binding, or upvalue cell
// and runs the StickyImmix write barrier.
func (c *a64Compiler) propStore(v *ssa.Value, guard a64Guard) {
	c.heapPropStore(v, guard)
}

// refStore is amd64's: the word's address in A, the pointer in C, through
// the routine the stores share (refStoringCall), which comes back to the
// site, at GoSite.
func (c *a64Compiler) refStore() {
	if !c.refStoringUsed {
		c.refStoring, c.refStoringUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.Adr(a64B, back)
	c.a.Store(a64Ctx, abi.OffGoSite, a64B)
	c.a.B(c.refStoring)
	c.a.Bind(back)
}

// refStoringCall is amd64's: back to the site at once for a nil over a nil
// alone -- a pointer stored over itself goes through the barrier, which may
// be what shades it (amd64's refStoringCall); or every allocatable
// register saved, storeRef called, which comes back where B says, with the
// link register; the frame's registers read again, every allocatable one
// restored, and back to the site.
func (c *a64Compiler) refStoringCall() {
	none := c.a.NewLabel()
	c.a.Load(a64B, a64A, 0)
	c.a.Op(arm64.Orr, a64B, a64B, a64C, true)
	c.a.Cbz(a64B, none, true)
	// The frame's registers in the save area, not the context's Locals and
	// Stack, which an entry or an exit may hold for Go there meanwhile
	// (genFrame's).
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Locals)*8, a64Locals)
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Stack)*8, a64Stack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), arm64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreF(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), arm64.FReg(r))
	}
	back := c.a.NewLabel()
	c.a.Adr(a64B, back)
	// The frame's locals, read again below, are the jump's register.
	c.movImm(a64Locals, c.enc.StoreRef)
	c.a.Br(a64Locals)
	c.a.Bind(back)
	c.a.Load(a64Locals, a64Ctx, abi.OffRegs+int32(a64Locals)*8)
	c.a.Load(a64Stack, a64Ctx, abi.OffRegs+int32(a64Stack)*8)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(arm64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadF(arm64.FReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	c.a.Bind(none)
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
}

// goAppending is amd64's: an element write's store, its operands in the
// context's GoArgs, through appendingCall; if Go refuses, stub.
func (c *a64Compiler) goAppending(stub *arm64.Label) {
	if !c.appendingUsed {
		c.appending, c.appendingUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	left := c.goLeave()
	c.a.Adr(a64A, back)
	c.a.Store(a64Ctx, abi.OffGoSite, a64A)
	c.a.B(c.appending)
	c.a.Bind(back)
	c.goBack(left)
	c.a.Load(a64B, a64Ctx, abi.OffGoStatus)
	c.a.Cbnz(a64B, *stub, true)
}

// appendingCall is the routine goAppending's sites share, as amd64's: a
// number at its array's length appended natively where the array and its
// prototypes let it, anything else Go's, through savingCall. It uses A, B,
// C, D, F0 and F1.
func (c *a64Compiler) appendingCall() {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	protos := c.f.ArrayProtos
	toGo := c.a.NewLabel()
	fail := a64GuardLabel(c, toGo)
	// The key, an index in [0, 2**32), as index makes it, and the array's
	// length.
	c.a.Load(a64A, a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset)
	c.a.FMovToF(a64F0, a64A)
	c.a.Fcvtzs(a64A, a64F0)
	c.a.Scvtf(a64F1, a64A, true)
	c.a.FCmp(a64F1, a64F0)
	fail.jump(arm64.NE)
	c.a.ShiftImm(arm64.Lsr, a64B, a64A, 32, true)
	c.a.CmpImm(a64B, 0, true)
	fail.jump(arm64.NE)
	c.loadGoArgObj(a64C, 0)
	c.refToPtr(a64D, a64C)
	c.a.LoadU32(a64B, a64D, c.enc.ArrLen)
	c.a.Cmp(a64A, a64B, true)
	hole := c.a.NewLabel()
	c.a.BCond(arm64.LO, hole)
	fail.jump(arm64.NE)
	c.a.LoadU32(a64B, a64D, c.enc.ArrElems)
	c.a.Cbz(a64B, toGo, false)
	c.refToPtr(a64B, a64B)
	c.a.LoadU32(a64B, a64B, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
	c.a.Cmp(a64A, a64B, true)
	fail.jump(arm64.HS)
	c.arrayGuards(a64C, protos, fail)
	// The element at the length, then the length and InitLen one more.
	c.loadGoArgObj(a64C, 0)
	c.refToPtr(a64C, a64C)
	c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
	c.a.AddImm(a64D, a64B, 1, false)
	c.a.Store32(a64C, c.enc.ArrLen, a64D)
	c.a.Store32(a64C, c.enc.ArrArrayLen, a64D)
	c.a.LoadU32(a64A, a64C, c.enc.ArrElems)
	c.refToPtr(a64A, a64A)
	c.a.Store32(a64A, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64D)
	c.a.AddLsl(a64A, a64A, a64B, 3)
	c.a.Load(a64B, a64Ctx, abi.OffGoArgs+2*size+c.enc.NumOffset)
	c.a.FMovToF(a64F0, a64B)
	c.boxF64(a64F0, a64B)
	c.a.Store(a64A, 0, a64B)
	c.a.Store(a64Ctx, abi.OffGoStatus, arm64.ZR)
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
	// As amd64's: a key below the length, a hole the number fills.
	c.a.Bind(hole)
	c.a.LoadU32(a64B, a64D, c.enc.ArrElems)
	c.a.Cbz(a64B, toGo, false)
	c.refToPtr(a64B, a64B)
	c.a.AddLsl(a64A, a64B, a64A, 3)
	c.a.Load(a64B, a64A, 0)
	c.movImm(a64D, c.holeWord())
	c.a.Cmp(a64B, a64D, true)
	fail.jump(arm64.NE)
	c.a.MovRR(a64D, a64A)
	c.arrayGuards(a64C, protos, fail)
	c.a.Load(a64B, a64Ctx, abi.OffGoArgs+2*size+c.enc.NumOffset)
	c.a.FMovToF(a64F0, a64B)
	c.boxF64(a64F0, a64B)
	c.a.Store(a64D, 0, a64B)
	c.a.Store(a64Ctx, abi.OffGoStatus, arm64.ZR)
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
	c.a.Bind(toGo)
	c.movImm(a64A, uint64(ssa.GoElemWrite))
	c.a.Store(a64Ctx, abi.OffGoOp, a64A)
	// As amd64's: keep cell 0's slot, which Go's write reads nothing of.
	c.movImm(a64A, c.keepSlot(0))
	c.a.Store(a64Ctx, abi.OffGoKeep, a64A)
	if !c.savingUsed {
		c.saving, c.savingUsed = c.a.NewLabel(), true
	}
	c.a.B(c.saving)
}

// arrayGuards is amd64's: array p may take an element where it has none.
// It uses A, B and C.
func (c *a64Compiler) arrayGuards(p arm64.Reg, protos [2]ssa.Holder, fail a64Guard) {
	c.refToPtr(a64A, p)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectClass)
	c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
	fail.jump(arm64.NE)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectFlags)
	want := c.enc.FlagExtensible | c.enc.FlagLengthWritable
	c.movImm(a64A, uint64(want|c.enc.FlagSparse|c.enc.FlagShared))
	c.a.Op(arm64.And, a64B, a64B, a64A, false)
	c.a.CmpImm(a64B, int64(want), false)
	fail.jump(arm64.NE)
	c.loadProtoPlain(a64B, p)
	c.movImm(a64A, uint64(protos[0].Object))
	c.a.Cmp(a64B, a64A, true)
	fail.jump(arm64.NE)
	c.noElementsDep()
}

// goSaving calls Go, op, every allocatable register saved, as amd64's
// does.
func (c *a64Compiler) goSaving(op uint64, stub *arm64.Label) {
	c.goSavingKeep(op, 0, stub)
}

// goSavingKeep is goSaving whose result Go writes to keep cell keep.
func (c *a64Compiler) goSavingKeep(op uint64, keep int, stub *arm64.Label) {
	st, _ := c.goState(op, keep, nil, nil)
	c.goCalling(st, stub)
}

// goCallingLive is amd64's.
func (c *a64Compiler) goCallingLive(v *ssa.Value, st *abi.GoCallState, stub arm64.Label) {
	c.askSaves(&st.Safepoint, v, nil)
	saves := c.savesOf(v)
	for _, sv := range saves {
		if sv.float {
			c.spillStoreF(sv.slot, arm64.FReg(sv.reg))
		} else if sv.wide {
			c.spillStoreWide(sv.slot, arm64.Reg(sv.reg))
		} else {
			c.spillStore(sv.slot, arm64.Reg(sv.reg))
		}
	}
	back, fail := c.a.NewLabel(), c.a.NewLabel()
	target := c.enc.GoFast
	if s := c.goStub(st); s != 0 {
		target = s
	}
	direct := target != 0 && !c.goCallBig
	if direct {
		c.frameOut()
	}
	df := c.goLiveFlags(st, target, direct)
	left := c.goLeave()
	c.movImm(a64C, uint64(uintptr(unsafe.Pointer(st))))
	if df&goLiveMap != 0 {
		c.a.Store(a64Ctx, abi.OffFrameMap, a64C)
	}
	c.a.Adr(a64A, back)
	c.comesBack(&st.Safepoint, back)
	if direct {
		// As amd64's: through the VM's routine for calls of Go, GoFast or
		// the operation's own; a call of a function to JITInFast where the
		// level has a region, which goes on to GoStubCall's where it does
		// not make the call, as amd64's.
		if c.enc.JITInFast != 0 && jitInOp(st.Op) {
			fast, jump := c.a.NewLabel(), c.a.NewLabel()
			c.a.Load(a64B, a64Ctx, abi.OffRegion)
			c.a.Cbz(a64B, fast, true)
			c.movImm(a64B, c.enc.JITInFast)
			c.a.B(jump)
			c.a.Bind(fast)
			c.movImm(a64B, target)
			c.a.Bind(jump)
		} else {
			c.movImm(a64B, target)
		}
		if b := c.goBuiltin; b != 0 {
			// As amd64's: the window's function compared with the built-in
			// compiled in, the same to GoStubBuiltin.
			other := c.a.NewLabel()
			c.a.Load(a64D, a64Ctx, abi.OffStackTop)
			c.a.Load(a64D, a64D, 0)
			c.a.Load(a64C, a64Ctx, abi.OffStackBase)
			c.a.AddLsl(a64D, a64C, a64D, c.valueShift())
			c.a.Load(a64D, a64D, 0)
			c.movImm(a64C, c.enc.TagObject|uint64(uint32(b)))
			c.a.Cmp(a64D, a64C, true)
			c.a.BCond(arm64.NE, other)
			c.movImm(a64B, c.enc.GoStubs[abi.GoStubBuiltin])
			c.a.Bind(other)
			c.movImm(a64C, uint64(uintptr(unsafe.Pointer(st))))
		}
		c.a.Br(a64B)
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
		c.a.B(*routine)
	}
	c.a.Bind(back)
	c.returned()
	c.goRestoreSaves(v, df, false)
	c.goBack(left)
	c.goFails = append(c.goFails, a64GoFail{st, back, fail})
	c.c2Want(false, false)
	c.addCold(a64Cold{kind: a64ColdGoRestore, v: v, l0: fail, l1: c.realStub(stub), flags: df})
	if catch := c.goCatch; catch != 0 {
		// As amd64's: a throw the frame's handler takes, the registers
		// restored, to its continuation.
		at := c.a.NewLabel()
		c.goCatches = append(c.goCatches, a64GoFail{st, back, at})
		c.c2Want(true, false)
		c.addCold(a64Cold{kind: a64ColdGoRestore, v: v, l0: at, l1: catch, flags: df})
	}
}

// goRestoreSaves is amd64's: after goCallingLive's call v, what v saved
// read back, and the frame's registers where the call went straight
// through Go's routine (goLiveDirect); what only the refusal reads only
// where refused.
func (c *a64Compiler) goRestoreSaves(v *ssa.Value, flags uint8, refused bool) {
	if flags&goLiveMap != 0 {
		c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
	}
	if flags&goLiveDirect != 0 {
		c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
		c.a.Load(a64Stack, a64Ctx, abi.OffStack)
		c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	}
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.cold && !refused:
			// Read after the call by its refusal alone.
		case sv.float:
			c.spillLoadF(arm64.FReg(sv.reg), sv.slot)
		case sv.wide:
			c.spillLoadWide(arm64.Reg(sv.reg), sv.slot)
		default:
			c.spillLoad(arm64.Reg(sv.reg), sv.slot)
		}
	}
}

// goLive is amd64's: Go called for v, what lives across it saved.
func (c *a64Compiler) goLive(v *ssa.Value, op uint64, stub arm64.Label) {
	c.frameOut()
	if c.enc.GoFast == 0 || c.goCallBig {
		c.goSaving(op, &stub)
		return
	}
	st, _ := c.goState(op, 0, nil, nil)
	c.askSaves(&st.Safepoint, v, nil)
	saves := c.savesOf(v)
	for _, sv := range saves {
		if sv.float {
			c.spillStoreF(sv.slot, arm64.FReg(sv.reg))
		} else if sv.wide {
			c.spillStoreWide(sv.slot, arm64.Reg(sv.reg))
		} else {
			c.spillStore(sv.slot, arm64.Reg(sv.reg))
		}
	}
	left := c.goLeave()
	back, fail := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(a64C, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Adr(a64A, back)
	c.comesBack(&st.Safepoint, back)
	c.movImm(a64B, c.enc.GoFast)
	c.a.Br(a64B)
	c.a.Bind(back)
	c.goLiveRestore(v, false)
	c.goBack(left)
	to := c.realStub(stub)
	c.goFails = append(c.goFails, a64GoFail{st, back, fail})
	c.c2Want(false, false)
	c.addCold(a64Cold{kind: a64ColdGoLiveFail, l0: fail, l1: to, v: v})
}

func (c *a64Compiler) goLiveRestore(v *ssa.Value, refused bool) {
	c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
	c.a.Load(a64Stack, a64Ctx, abi.OffStack)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.cold && !refused:
			// What its state reads, read by its refusal's exit alone.
		case sv.float:
			c.spillLoadF(arm64.FReg(sv.reg), sv.slot)
		case sv.wide:
			c.spillLoadWide(arm64.Reg(sv.reg), sv.slot)
		default:
			c.spillLoad(arm64.Reg(sv.reg), sv.slot)
		}
	}
}

// liveCall is amd64's.
func (c *a64Compiler) liveCall(target uint64) {
	c.frameOut()
	resume := c.a.NewLabel()
	c.a.Store(a64Ctx, abi.OffGoState, a64C)
	c.a.Store(a64Ctx, abi.OffFrameMap, a64C)
	c.a.Store(a64Ctx, abi.OffGoSite, a64A)
	c.a.Adr(a64A, resume)
	c.a.Store(a64Ctx, abi.OffGoResume, a64A)
	c.movImm(a64A, target)
	c.a.Br(a64A)
	c.a.Bind(resume)
	c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
	c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
	c.a.Load(a64Stack, a64Ctx, abi.OffStack)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
}

// goCalling is amd64's: the description's address in C, where the call
// comes back in A, through the routine the calls of Go share.
func (c *a64Compiler) goCalling(st *abi.GoCallState, stub *arm64.Label) {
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
	c.movImm(a64C, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Adr(a64A, back)
	c.comesBack(&st.Safepoint, back)
	c.a.B(c.calling)
	c.a.Bind(back)
	c.returned()
	c.goBack(left)
	if stub != nil {
		to := c.realStub(*stub)
		c.goFails = append(c.goFails, a64GoFail{st, back, to})
		c.c2Want(false, to == *stub)
	}
	if c.goCatch != 0 {
		// As amd64's: a throw the frame's handler takes to its
		// continuation, the routine having restored the registers.
		c.goCatches = append(c.goCatches, a64GoFail{st, back, c.goCatch})
		c.c2Want(true, false)
	}
}

// catchStub is amd64's: the continuation of v, a call of Go of the code's
// own frame, at the handler in force at it, or 0.
func (c *a64Compiler) catchStub(v *ssa.Value) arm64.Label {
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
	c.catches = append(c.catches, a64CatchStub{call: v, state: s, label: l, keep: v.Index, reg: int(h.Reg), to: to})
	return l
}

// catchTo is amd64's: k's continuation, the frame written (exitThen), what
// was thrown stored to the handler's register, a plain store, and on at
// the handler's entry.
func (c *a64Compiler) catchTo(k a64CatchStub) {
	c.safePos, c.safeAtBlock = c.vpos[k.call.ID], false
	defer func() { c.safePos = -1 }()
	c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
	then := c.a.NewLabel()
	c.exitThen(k.state, abi.ExitHost, &then)
	c.a.Bind(then)
	if c.noSlot(k.reg) {
		// As amd64's: what was thrown is read nowhere.
		c.catchJump(k)
		return
	}
	keep := c.keepDisp(k.keep)
	c.a.Load(a64B, c.kvr(), keep+c.enc.NumOffset)
	base, disp := c.slotAddr(k.reg, a64A)
	c.a.Store(base, disp, a64B)
	c.catchJump(k)
}

// catchJump is amd64's.
func (c *a64Compiler) catchJump(k a64CatchStub) {
	c.a.B(c.labels[k.to.ID])
}

// byCode is amd64's: the callee's register code checked, its object's
// address in C, and the object, its closure and its captured bindings kept in the
// context; the closure loaded once for the sites checked so in turn, with
// what templateCode loads. It uses every scratch register.
func (c *a64Compiler) byCode(t *ssa.CallSite, again arm64.Label, more bool, next arm64.Label) (other arm64.Label) {
	// A miss has the callee in C again, for the next site to check.
	miss, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), a64C)
	c.objectData(a64B, a64C, a64C, c.enc.FuncData, a64GuardLabel(c, miss))
	c.a.Load(a64B, a64B, c.enc.FuncClosure)
	c.a.Cbz(a64B, miss, true)
	c.templateCode()
	if again != 0 {
		c.a.Bind(again)
	}
	differs := miss
	if more {
		other = c.a.NewLabel()
		differs = other
	}
	c.sameCode(t, a64GuardLabel(c, differs), a64GuardLabel(c, miss))
	c.a.BCond(arm64.NE, miss)
	if t.MakersNewTarget {
		// As amd64's: an arrow a construction made is Go's to call.
		free := c.a.NewLabel()
		c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
		c.heapFuncDataUnchecked(a64A, a64A)
		c.a.Load(a64A, a64A, c.enc.FuncExtra)
		c.a.Cbz(a64A, free, true)
		c.a.Load(a64A, a64A, c.enc.ExtraRare)
		c.a.Cbnz(a64A, miss, true)
		c.a.Bind(free)
	}
	c.a.Store(a64Ctx, abi.OffCallClosure, a64B)
	c.a.B(done)
	c.a.Bind(miss)
	c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.a.B(next)
	c.a.Bind(done)
	return other
}

// codeIs is amd64's: p's closure compared with t's register code,
// environment and realm, to fail where one differs, the last compare's flags
// left. It uses every scratch register.
func (c *a64Compiler) codeIs(p arm64.Reg, t *ssa.CallSite, fail a64Guard) {
	c.objectData(a64B, p, a64C, c.enc.FuncData, fail)
	c.a.Load(a64B, a64B, c.enc.FuncClosure)
	c.a.CmpImm(a64B, 0, true)
	fail.jump(arm64.EQ)
	c.templateCode()
	c.sameCode(t, fail, fail)
}

// templateCode is amd64's: the template of the closure in B in A, its
// register code in D.
func (c *a64Compiler) templateCode() {
	c.a.Load(a64A, a64B, c.enc.ClosureCode)
	c.a.Load(a64D, a64A, c.enc.CodeReg)
}

// sameEnvRealm is amd64's: closure's environment and realm compared with env
// and realm, to fail where either differs. It uses t and u.
func (c *a64Compiler) sameEnvRealm(closure, t, u arm64.Reg, env, realm uintptr, fail a64Guard) {
	c.a.Load(t, closure, c.enc.ClosureCode)
	c.a.LoadU32(t, t, c.enc.CodeEnv)
	c.movImm(u, uint64(env))
	c.a.Cmp(t, u, true)
	fail.jump(arm64.NE)
	c.a.Load(t, closure, c.enc.ClosureRealm)
	c.movImm(u, uint64(realm))
	c.a.Cmp(t, u, true)
	fail.jump(arm64.NE)
}

// sameCode is amd64's: what templateCode loaded, the template's environment
// and the closure's realm compared with t's, to other where the register
// code differs. It uses A and C.
func (c *a64Compiler) sameCode(t *ssa.CallSite, other, fail a64Guard) {
	c.movImm(a64C, uint64(t.ByCode))
	c.a.Cmp(a64D, a64C, true)
	other.jump(arm64.NE)
	c.a.LoadU32(a64A, a64A, c.enc.CodeEnv)
	c.movImm(a64C, uint64(t.Env))
	c.a.Cmp(a64A, a64C, true)
	fail.jump(arm64.NE)
	c.a.Load(a64A, a64B, c.enc.ClosureRealm)
	c.movImm(a64C, uint64(t.Realm))
	c.a.Cmp(a64A, a64C, true)
}

// superParent is amd64's: the parent of the function running in C, or
// miss where the this is bound, a base parent would be given no object, or
// a site that looks into the parent would find none. It uses A and B.
func (c *a64Compiler) superParent(sites []*ssa.CallSite, x *ssa.Value, miss arm64.Label) {
	w := a64A
	if remat(x) {
		c.materialize(x, a64A)
	} else {
		w = c.gpr(x, a64A)
	}
	c.movImm(a64B, c.enc.Uninitialized)
	c.a.Cmp(w, a64B, true)
	c.a.BCond(arm64.NE, miss)
	if anyBase(sites) {
		c.a.LoadU32(a64A, c.ownBase(abi.LevelInstanceNum), c.ownDisp(abi.LevelInstanceNum, abi.OffInstance)+4)
		c.movImm(a64B, c.enc.TagObject>>32)
		c.a.Cmp(a64A, a64B, false)
		c.a.BCond(arm64.NE, miss)
	}
	c.a.Load(a64A, c.ownBase(abi.LevelFunction), c.ownDisp(abi.LevelFunction, abi.OffFunction))
	c.loadProtoPlain(a64C, a64A)
	if anyByCode(sites) {
		c.a.Cbz(a64C, miss, true)
	}
}

// superFunction is amd64's.
func (c *a64Compiler) superFunction(t *ssa.CallSite, dst arm64.Reg) {
	if t.ByCode != 0 {
		c.siteCallee(t, dst)
		return
	}
	c.movImm(dst, uint64(derivedFunction(t)))
}

// siteCallee is amd64's.
func (c *a64Compiler) siteCallee(t *ssa.CallSite, dst arm64.Reg) {
	if t.ByCode != 0 {
		c.a.Load(dst, c.kvr(), c.hvo(abi.LevelCallCallee))
		return
	}
	c.movImm(dst, uint64(t.Callee))
}

// arrowBound is amd64's.
func (c *a64Compiler) arrowBound(ref, extra arm64.Reg, miss, done arm64.Label) {
	shared := c.a.NewLabel()
	c.a.Cbnz(ref, shared, true)
	c.a.LoadU32(ref, extra, c.enc.ExtraThisAt)
	c.a.Load(extra, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.refToPtr(extra, extra)
	c.a.Op(arm64.Add, extra, extra, ref, true)
	c.a.Store(a64Ctx, abi.OffCallThis, extra)
	c.a.B(done)
	c.a.Bind(shared)
	c.a.LoadU8(extra, ref, c.enc.ThisBindingInit)
	c.a.Cbz(extra, miss, false)
	c.a.AddImm(ref, ref, int64(c.enc.ThisBindingValue), true)
	c.a.Store(a64Ctx, abi.OffCallThis, ref)
	c.a.B(done)
}

// arrowThis is amd64's: the address of the this arrow t captured, the
// callee in C unless t checks its function, or next, the callee in C again.
func (c *a64Compiler) arrowThis(t *ssa.CallSite, next arm64.Label) {
	miss, done := c.a.NewLabel(), c.a.NewLabel()
	if t.ByCode == 0 {
		c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), a64C)
	}
	c.a.Load(a64B, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.heapFuncDataUnchecked(a64B, a64B)
	c.a.Load(a64B, a64B, c.enc.FuncExtra)
	c.a.Cbz(a64B, miss, true)
	c.a.Load(a64A, a64B, c.enc.ExtraLexThisRef)
	c.arrowBound(a64A, a64B, miss, done)
	c.a.Bind(miss)
	c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.a.B(next)
	c.a.Bind(done)
}

// mega is amd64's: v's property looked up by the probe the code's sites
// share (megaProbe), its value's address in A, or a failure.
func (c *a64Compiler) mega(v *ssa.Value, guard a64Guard, found arm64.Label) {
	c.megaLook(v)
	guard.jump(arm64.EQ)
	c.a.B(found)
}

// megaLook is mega's probe: the address of the value in A, or 0, which
// the flags say.
func (c *a64Compiler) megaLook(v *ssa.Value) {
	write := b2i(v.Op == ssa.OpPropWrite)
	if !c.probeUsed[write] {
		c.probe[write], c.probeUsed[write] = c.a.NewLabel(), true
		c.addCold(a64Cold{kind: a64ColdMegaProbe, i0: int32(write)})
	}
	back := c.a.NewLabel()
	c.movImm(a64C, uint64(v.NameKey()))
	c.a.Store(a64Ctx, abi.OffProbeKey, a64C)
	c.movImm(a64C, uint64(abi.MegaKeyHash(v.NameKey())))
	c.a.Store(a64Ctx, abi.OffProbeHash, a64C)
	c.a.Adr(a64C, back)
	c.a.Store(a64Ctx, abi.OffProbeBack, a64C)
	if p := c.gpr(v.Args[0], a64A); p != a64A {
		c.a.MovRR(a64A, p)
	}
	c.a.B(c.probe[write])
	c.a.Bind(back)
	c.a.CmpImm(a64A, 0, true)
}

// megaBack ends a probe, back at the site that made it.
func (c *a64Compiler) megaBack() {
	c.a.Load(a64B, a64Ctx, abi.OffProbeBack)
	c.a.Br(a64B)
}

// megaProbe is amd64's: the probe a function's sites share, the receiver in
// A, back with the value's address in A, or 0 -- a write's addition too
// (megaAdd). It uses every scratch register, F2, and for a read F1: a
// write's value's word waits there.
func (c *a64Compiler) megaProbe(write bool) {
	fail, hit, next := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(a64A, a64A)
	// The entry's first word in D: the shape's number, as the header has it,
	// above the key.
	c.a.LoadU32(a64C, a64A, c.enc.HeaderAux32)
	c.a.Load(a64D, a64Ctx, abi.OffProbeKey)
	c.a.AddLsl(a64D, a64D, a64C, 32)
	c.a.Load(a64B, a64Ctx, abi.OffProbeHash)
	c.a.Op(arm64.Eor, a64C, a64C, a64B, false)
	c.a.AndImm(a64C, a64C, abi.MegaSets-1, false)
	c.a.Load(a64B, a64Ctx, abi.OffMega)
	c.a.AddLsl(a64C, a64B, a64C, abi.MegaSetShift)
	// The set's ways, in turn.
	c.a.Load(a64B, a64C, abi.OffMegaKey)
	c.a.Cmp(a64B, a64D, true)
	c.a.BCond(arm64.NE, next)
	c.addColdFunc(func() {
		c.a.Bind(next)
		for range abi.MegaWays - 1 {
			c.a.AddImm(a64C, a64C, int64(abi.MegaSize), true)
			c.a.Load(a64B, a64C, abi.OffMegaKey)
			c.a.Cmp(a64B, a64D, true)
			c.a.BCond(arm64.EQ, hit)
		}
		c.a.B(fail)
	})
	c.a.Bind(hit)
	c.a.LoadU32(a64D, a64C, abi.OffMegaIndex)
	if write {
		c.a.TstImm(a64D, abi.MegaWritable, false)
		c.a.BCond(arm64.EQ, fail)
		// Absent+writable is a property addition (megaAdd).
		add := c.a.NewLabel()
		c.a.TstImm(a64D, abi.MegaAbsent, false)
		c.a.BCond(arm64.NE, add)
		c.addColdFunc(func() {
			c.a.Bind(add)
			c.megaAdd(fail)
		})
	} else {
		far := c.a.NewLabel()
		c.a.TstImm(a64D, abi.MegaFar, false)
		c.a.BCond(arm64.NE, far)
		c.addColdFunc(func() {
			c.a.Bind(far)
			c.megaFar(fail)
		})
	}
	c.megaSlot()
	c.a.Bind(fail)
	c.movImm(a64A, 0)
	c.megaBack()
}

// megaSlot is amd64's: a probe's end with the address of the property at the
// place an entry's Index, in D, says, in the table of the object at A.
func (c *a64Compiler) megaSlot() {
	c.a.AndImm(a64D, a64D, abi.MegaFar-1, false)
	c.heapObjPropsPtr(a64A, a64A)
	c.a.AddLsl(a64A, a64A, a64D, c.valueShift())
	c.megaBack()
}

// megaFar is amd64's: a read's entry whose property is not the receiver's own
// (abi.MegaFar), the receiver in A, the entry in C, its Index in D.
func (c *a64Compiler) megaFar(fail arm64.Label) {
	chain, cell, undefined, walk, end := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.TstImm(a64D, abi.MegaNear, false)
	c.a.BCond(arm64.EQ, chain)
	// Its prototype's, while it has the shape the entry names.
	c.a.LoadU32(a64A, a64C, abi.OffMegaNext)
	c.refToPtr(a64A, a64A)
	c.a.LoadU32(a64C, a64C, abi.OffMegaNearShape)
	c.a.LoadU32(a64B, a64A, c.enc.HeaderAux32)
	c.a.Cmp(a64B, a64C, false)
	c.a.BCond(arm64.NE, fail)
	c.megaSlot()

	c.a.Bind(chain)
	c.a.TstImm(a64D, abi.MegaCell, false)
	c.a.BCond(arm64.NE, cell)
	// Along the chain: the object in A, its prototype next in D, the chain's
	// place in C.
	c.a.FMovToF(a64F1, a64D)
	c.a.Load(a64C, a64C, abi.OffMegaChain)
	c.a.Bind(walk)
	c.a.LoadU32(a64B, a64C, 0)
	c.a.Cbz(a64B, end, false)
	c.loadProtoAt(a64D, a64A)
	c.a.Cbz(a64D, fail, false)
	c.refToPtr(a64A, a64D)
	c.a.LoadU32(a64B, a64C, 0)
	c.a.LoadU32(a64D, a64A, c.enc.HeaderAux32)
	c.a.Cmp(a64B, a64D, false)
	c.a.BCond(arm64.NE, fail)
	c.a.AddImm(a64C, a64C, int64(abi.MegaLinkSize), true)
	c.a.B(walk)
	c.a.Bind(end)
	c.a.FMovFromF(a64D, a64F1)
	absent := c.a.NewLabel()
	c.a.TstImm(a64D, abi.MegaAbsent, false)
	c.a.BCond(arm64.NE, absent)
	c.megaSlot()
	c.a.Bind(absent)
	c.loadProtoAt(a64D, a64A)
	c.a.Cbnz(a64D, fail, false)
	c.a.Bind(undefined)
	c.movImm(a64A, c.enc.UndefinedCell)
	c.megaBack()

	c.a.Bind(cell)
	c.a.Load(a64A, a64C, abi.OffMegaChain)
	c.a.LoadU8(a64A, a64A, c.enc.CellValid)
	c.a.Cbz(a64A, fail, false)
	c.a.TstImm(a64D, abi.MegaAbsent, false)
	c.a.BCond(arm64.NE, undefined)
	c.a.LoadU32(a64A, a64C, abi.OffMegaNext)
	c.refToPtr(a64A, a64A)
	c.megaSlot()
}

// megaAdd is megaProbe's property addition on the 8-byte engine heap, of the
// receiver in A and the entry in C:
// verifies the prototype chain matches abi.OffMegaChain, checks extensible
// and capacity (inline or out-of-line PropStore), advances property count
// and shape recordID, and returns the new slot's address in a64A. Preserves
// a64F1 and a64F2.
func (c *a64Compiler) megaAdd(fail arm64.Label) {
	absent, end, ool := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.FMovToF(a64F2, a64A)
	c.storeGoArgPtr(0, a64C)
	c.a.Load(a64C, a64C, abi.OffMegaChain)
	c.a.Bind(absent)
	c.loadProtoAt(a64D, a64A)
	c.a.LoadU32(a64B, a64C, 0)
	c.a.Cbz(a64B, end, false)
	c.a.Cbz(a64D, fail, false)
	c.refToPtr(a64A, a64D)
	c.a.LoadU32(a64D, a64A, c.enc.HeaderAux32)
	c.a.Cmp(a64D, a64B, false)
	c.a.BCond(arm64.NE, fail)
	c.a.AddImm(a64C, a64C, int64(abi.MegaLinkSize), true)
	c.a.B(absent)
	c.a.Bind(end)
	c.a.Cbnz(a64D, fail, false)
	// Extensible, with backing storage and room, as addAlong checks it.
	c.a.FMovFromF(a64D, a64F2)
	c.a.LoadU8(a64B, a64D, c.enc.ObjectFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagExtensible), false)
	c.a.BCond(arm64.EQ, fail)
	c.a.LoadU32(a64C, a64D, c.enc.ObjVals)
	c.a.Cbz(a64C, fail, false)
	c.a.LoadU8(a64B, a64D, c.enc.ObjValn)
	c.a.CmpImm(a64B, 255, false)
	c.a.BCond(arm64.EQ, ool)
	// Inline properties: ObjValn < ObjInlineCap.
	c.a.LoadU8(a64C, a64D, c.enc.ObjInlineCap)
	c.a.Cmp(a64B, a64C, false)
	c.a.BCond(arm64.HS, fail)
	c.a.Load(a64C, a64Ctx, abi.OffGoArgs+goArgRef)
	c.a.Load(a64C, a64C, abi.OffMegaNext)
	c.a.Cbz(a64C, fail, true)
	c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
	c.a.Cbz(a64C, fail, false)
	c.a.AddImm(a64A, a64B, 1, false)
	c.a.Store8(a64D, c.enc.ObjValn, a64A)
	c.a.Store32(a64D, c.enc.HeaderAux32, a64C)
	c.heapObjPropsPtr(a64A, a64D)
	c.a.AddLsl(a64A, a64A, a64B, 3)
	c.megaLayoutBarrier()
	c.megaBack()
	// Out-of-line PropStore: VAInitLen < VAAllocCap.
	c.a.Bind(ool)
	c.a.LoadU32(a64A, a64D, c.enc.ObjVals)
	c.refToPtr(a64A, a64A)
	c.a.LoadU32(a64B, a64A, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.LoadU32(a64C, a64A, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
	c.a.Cmp(a64B, a64C, false)
	c.a.BCond(arm64.HS, fail)
	c.a.Load(a64C, a64Ctx, abi.OffGoArgs+goArgRef)
	c.a.Load(a64C, a64C, abi.OffMegaNext)
	c.a.Cbz(a64C, fail, true)
	c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
	c.a.Cbz(a64C, fail, false)
	c.a.AddImm(arm64.X27, a64B, 1, false)
	c.a.Store32(a64A, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, arm64.X27)
	c.a.Store32(a64D, c.enc.HeaderAux32, a64C)
	c.a.AddLsl(a64A, a64A, a64B, 3)
	c.megaLayoutBarrier()
	c.megaBack()
}

// megaLayoutBarrier is heapLayoutBarrier in megaAdd: of the object whose
// address is in a64D, the slot's in a64A kept, in a64F0.
func (c *a64Compiler) megaLayoutBarrier() {
	done := c.a.NewLabel()
	c.a.LoadU8(arm64.X27, a64D, c.enc.HeaderFlags)
	c.a.TstImm(arm64.X27, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.a.FMovToF(a64F0, a64A)
	c.ptrToRef(a64C, a64D)
	c.heapRememberObj()
	c.a.FMovFromF(a64A, a64F0)
	c.a.Bind(done)
}

// genericCheck is amd64's: call v, of a function none of its sites is, the
// callee in C, made through the function's link, or miss.
func (c *a64Compiler) genericCheck(v *ssa.Value, site *ssa.CallSite, target int, checked, miss arm64.Label) {
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), a64C)
	c.objectData(a64B, a64C, a64C, c.enc.FuncData, a64GuardLabel(c, miss))
	c.a.Load(a64B, a64B, c.enc.FuncClosure)
	c.a.Cbz(a64B, miss, true)
	// Its environment, its template's, and its realm.
	c.sameEnvRealm(a64B, a64A, a64C, site.GenericEnv, site.GenericRealm, a64GuardLabel(c, miss))
	c.a.Store(a64Ctx, abi.OffCallClosure, a64B)
	c.a.Load(a64A, a64B, c.enc.ClosureCode)
	c.a.Cbz(a64A, miss, true)
	c.a.LoadU32(a64A, a64A, c.enc.ClosureHint)
	c.a.Load(a64C, a64Ctx, abi.OffHints)
	c.a.Load(a64C, a64C, abi.OffHintLen)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.HS, miss)
	c.a.ShiftImm(arm64.Lsl, a64A, a64A, 5, true)
	c.a.Load(a64C, a64Ctx, abi.OffHints)
	c.a.Load(a64C, a64C, abi.OffHintSlots)
	c.a.Op(arm64.Add, a64C, a64C, a64A, true)
	c.a.Load(a64A, a64B, c.enc.ClosureFn)
	c.a.Load(a64B, a64C, c.enc.HintSlotFn)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.NE, miss)
	c.a.Load(a64C, a64C, c.enc.HintSlotLink)
	c.a.Cbz(a64C, miss, true)
	c.a.Store(a64Ctx, abi.OffCallLink, a64C)
	c.a.Load(a64A, a64C, c.enc.LinkFlags)
	c.movImm(a64B, genericMask(site))
	c.a.Tst(a64A, a64B, true)
	c.a.BCond(arm64.NE, miss)
	// As amd64's: an arrow, given the this it captured.
	notArrow := c.a.NewLabel()
	c.movImm(a64B, abi.LinkArrow)
	c.a.Tst(a64A, a64B, true)
	c.a.BCond(arm64.EQ, notArrow)
	c.a.Load(a64B, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.heapFuncDataUnchecked(a64B, a64B)
	c.a.Load(a64B, a64B, c.enc.FuncExtra)
	c.a.Cbz(a64B, miss, true)
	c.a.Load(a64C, a64B, c.enc.ExtraLexThisRef)
	c.arrowBound(a64C, a64B, miss, notArrow)
	c.a.Bind(notArrow)
	c.movImm(a64B, abi.LinkCoerce)
	c.a.Tst(a64A, a64B, true)
	if site.Method || site.Forward {
		// As amd64's: a forwarding call's receiver is x of f.apply(x,
		// arguments), and a call through call's x of G.call(x, ...).
		recv := v.Args[0]
		if site.Forward || site.Via != 0 {
			recv = v.Args[forwardThis(site)]
		}
		object := c.a.NewLabel()
		c.a.BCond(arm64.EQ, object)
		c.heapCmpTag(c.gpr(recv, a64A), a64B, c.enc.TagObject)
		c.a.BCond(arm64.NE, miss)
		c.a.Bind(object)
	} else {
		c.a.BCond(arm64.NE, miss)
	}
	c.a.Load(a64A, a64Ctx, abi.OffStackTop)
	c.a.Load(a64A, a64A, 0)
	c.a.Load(a64C, a64Ctx, abi.OffCallLink)
	c.a.Load(a64B, a64C, c.enc.LinkFrame)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.Load(a64B, a64Ctx, abi.OffStackEnd)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.HI, c.noRoom(a64A, miss))
	if site.Window != 0 {
		// As amd64's: the arguments the call writes past the window.
		c.a.Load(a64A, a64Ctx, abi.OffStackTop)
		c.a.Load(a64A, a64A, 0)
		c.a.AddImm(a64A, a64A, int64(2+site.Argc), true)
		c.a.Cmp(a64A, a64B, true)
		c.a.BCond(arm64.HI, c.noRoom(a64A, miss))
	}
	c.movImm(a64B, uint64(target))
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallTarget), a64B)
	c.a.B(checked)
}

// tableCheck is amd64's: typed code's call through a function table, the
// callee in C, made through the link of the entry its index found.
func (c *a64Compiler) tableCheck(v *ssa.Value, site *ssa.CallSite, target int, checked, miss arm64.Label) {
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), a64C)
	c.a.Load(a64B, a64Ctx, abi.OffCallTable)
	c.a.Load(a64A, a64B, abi.OffTableCallee)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.NE, miss)
	c.a.Load(a64A, a64B, abi.OffTableLink)
	c.a.Cbz(a64A, miss, true)
	c.a.Store(a64Ctx, abi.OffCallLink, a64A)
	c.a.Load(a64A, a64A, c.enc.LinkFlags)
	c.movImm(a64C, abi.LinkNotGeneric|abi.LinkArgs|abi.LinkArrow|abi.LinkCoerce)
	c.a.Tst(a64A, a64C, true)
	c.a.BCond(arm64.NE, miss)
	c.a.Load(a64A, a64B, abi.OffTableClosure)
	c.a.Store(a64Ctx, abi.OffCallClosure, a64A)
	c.a.Load(a64A, a64Ctx, abi.OffStackTop)
	c.a.Load(a64A, a64A, 0)
	c.a.Load(a64C, a64Ctx, abi.OffCallLink)
	c.a.Load(a64B, a64C, c.enc.LinkFrame)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.Load(a64B, a64Ctx, abi.OffStackEnd)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.HI, c.noRoom(a64A, miss))
	if site.Window != 0 {
		c.a.Load(a64A, a64Ctx, abi.OffStackTop)
		c.a.Load(a64A, a64A, 0)
		c.a.AddImm(a64A, a64A, int64(2+site.Argc), true)
		c.a.Cmp(a64A, a64B, true)
		c.a.BCond(arm64.HI, c.noRoom(a64A, miss))
	}
	c.movImm(a64B, uint64(target))
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallTarget), a64B)
	c.a.B(checked)
}

// objectPart is amd64's: what an object of class cls keeps off bytes
// past its ExternSlot payload, into dst. It uses t too, which must not be obj.
func (c *a64Compiler) objectPart(dst, obj, t arm64.Reg, cls uint8, off int32, fail a64Guard) {
	if t == obj {
		panic("mir: objectPart's scratch register is its object's")
	}
	c.refToPtr(dst, obj)
	c.a.LoadU8(t, dst, c.enc.ObjectClass)
	c.a.CmpImm(t, int64(cls), false)
	fail.jump(arm64.NE)
	c.a.Load(dst, dst, c.enc.ObjectData)
	c.a.CmpImm(dst, 0, true)
	fail.jump(arm64.EQ)
	c.a.Load(dst, dst, c.enc.ExternSlotData+8)
	if off != 0 {
		c.a.AddImm(dst, dst, int64(off), true)
	}
}

// loadProtoPlain is amd64's: loadProto without the test of FlagPoly.
func (c *a64Compiler) loadProtoPlain(dst, obj arm64.Reg) {
	c.refToPtr(dst, obj)
	c.loadProtoPlainAt(dst, dst)
}

// loadProtoPlainAt is loadProtoPlain of the object at address objPtr.
func (c *a64Compiler) loadProtoPlainAt(dst, objPtr arm64.Reg) {
	none := c.a.NewLabel()
	c.a.LoadU32(dst, objPtr, c.enc.HeaderAux32)
	c.a.Load(arm64.X27, a64Ctx, abi.OffShapeTable)
	c.a.AddLsl(arm64.X27, arm64.X27, dst, 3)
	c.a.Load(dst, arm64.X27, 0)
	c.a.Cbz(dst, none, true)
	c.a.LoadU32(dst, dst, c.enc.ShapeProto)
	c.a.Bind(none)
}

// loadProtoAt has dst be the prototype Object Ref of the object at address
// obj, which may be dst: 0 for one with no shape, or, for one that keeps it in
// its first property (FlagPoly), that value's Ref. As amd64's, it appends no
// cold path.
func (c *a64Compiler) loadProtoAt(dst, obj arm64.Reg) {
	none := c.a.NewLabel()
	if c.enc.FlagPoly != 0 {
		shaped := c.a.NewLabel()
		c.a.LoadU8(arm64.X27, obj, c.enc.ObjectFlags+1)
		c.a.ShiftImm(arm64.Lsr, arm64.X27, arm64.X27, uint8(bits.TrailingZeros8(c.enc.FlagPoly)), false)
		c.a.ShiftImm(arm64.Lsl, arm64.X27, arm64.X27, 31, false)
		c.a.Cbz(arm64.X27, shaped, false)
		c.heapObjPropsPtr(dst, obj)
		c.a.Load(dst, dst, 0)
		// Slot 0 holds Obj(proto) or Null (whose low 32 bits are 0 == RefNull).
		c.a.AndImm(dst, dst, 0xFFFFFFFF, true)
		c.a.B(none)
		c.a.Bind(shaped)
	}
	c.a.LoadU32(dst, obj, c.enc.HeaderAux32)
	c.a.Load(arm64.X27, a64Ctx, abi.OffShapeTable)
	c.a.AddLsl(arm64.X27, arm64.X27, dst, 3)
	c.a.Load(dst, arm64.X27, 0)
	c.a.Cbz(dst, none, true)
	c.a.LoadU32(dst, dst, c.enc.ShapeProto)
	c.a.Bind(none)
}

// objectData is amd64's: dst the Go payload pointer of the ExternSlot data of
// the object in obj with type word typ. Uses t and A (dst must be neither).
func (c *a64Compiler) objectData(dst, obj, t arm64.Reg, typ uint64, fail a64Guard) {
	if typ == c.enc.FuncData {
		c.heapFuncData(dst, obj, t, fail)
		return
	}
	c.refToPtr(dst, obj)
	c.a.LoadU8(t, dst, c.enc.ObjectFlags)
	c.a.TstImm(t, uint64(c.enc.FlagData), false)
	fail.jump(arm64.EQ)
	c.heapExternOf(dst, dst, t, c.enc.ObjectData, typ, fail)
}

// savingCall is amd64's: every used allocatable register saved behind the
// frame, the link word past them, the top raised past it for the call of Go,
// and all of it undone after, the words cleared (clearWords).
func (c *a64Compiler) savingCall(stub bool) {
	c.frameOut()
	vs := c.enc.ValueSize
	gprs, fprs := c.usedRegs(c.gprs, false), c.usedRegs(c.fprs, true)
	at := c.snapshotDisp()
	n := int32(len(gprs) + len(fprs))
	for i, r := range gprs {
		c.a.Store(c.kvr(), at+int32(i)*vs+c.enc.NumOffset, arm64.Reg(r))
	}
	for i, r := range fprs {
		c.a.StoreF(c.kvr(), at+int32(len(gprs)+i)*vs+c.enc.NumOffset, arm64.FReg(r))
	}
	t, u := arm64.Reg(c.gprs[0]), arm64.Reg(c.gprs[1])
	c.a.Load(a64Locals, a64Ctx, abi.OffStackTop)
	c.a.Load(t, a64Locals, 0)
	c.a.Store(c.kvr(), at+n*vs+c.enc.NumOffset, t)
	c.a.AddImm(t, t, int64(n+1), true)
	c.a.Store(a64Locals, 0, t)
	high := c.a.NewLabel()
	c.a.Load(a64Locals, a64Ctx, abi.OffStackHigh)
	c.a.Load(u, a64Locals, 0)
	c.a.Cmp(t, u, true)
	c.a.BCond(arm64.LS, high)
	c.a.Store(a64Locals, 0, t)
	c.a.Bind(high)
	back := c.a.NewLabel()
	c.a.Adr(a64A, back)
	if stub {
		c.a.Br(a64B)
	} else {
		c.a.Store(a64Ctx, abi.OffGoResume, a64A)
		c.movImm(a64A, c.enc.CallGo)
		if c.enc.JITIn != 0 {
			goOn := c.a.NewLabel()
			c.a.Load(a64B, a64Ctx, abi.OffRegion)
			c.a.Cbz(a64B, goOn, true)
			c.movImm(a64A, c.enc.JITIn)
			c.a.Bind(goOn)
		}
		c.a.Br(a64A)
	}
	c.a.Bind(back)
	c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
	c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
	c.a.Load(a64Stack, a64Ctx, abi.OffStack)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	c.a.Load(t, c.kvr(), at+n*vs+c.enc.NumOffset)
	c.a.Load(u, a64Ctx, abi.OffStackTop)
	c.a.Store(u, 0, t)
	for i, r := range gprs {
		c.a.Load(arm64.Reg(r), c.kvr(), at+int32(i)*vs+c.enc.NumOffset)
	}
	for i, r := range fprs {
		c.a.LoadF(arm64.FReg(r), c.kvr(), at+int32(len(gprs)+i)*vs+c.enc.NumOffset)
	}
	c.clearWords(c.kvr(), at+c.enc.NumOffset, n)
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
}

// clearWords is amd64's.
func (c *a64Compiler) clearWords(base arm64.Reg, off, n int32) {
	for i := int32(0); i < n; i++ {
		if at := off + i*8; i+1 < n && at <= 504 {
			c.a.StorePair(base, at, arm64.ZR, arm64.ZR)
			i++
		} else {
			c.a.Store(base, at, arm64.ZR)
		}
	}
}

// propertyBase returns the address of a property's receiver. A
// receiver used only by fixed property accesses can keep it from
// its object guard. Other uses need the compressed Ref.
func (c *a64Compiler) propertyBase(obj *ssa.Value, scratch arm64.Reg) arm64.Reg {
	p := c.gpr(obj, scratch)
	if c.useFlags[obj.ID]&receiverAddr != 0 && obj.Op == ssa.OpObjectOf {
		return p
	}
	c.refToPtr(scratch, p)
	return scratch
}

// property returns the base register and displacement of the slot.
// An own slot in the object uses the receiver's register directly.
// An unpaired cell or a search leaves the whole address in a64A.
func (c *a64Compiler) property(v *ssa.Value, guard a64Guard) (arm64.Reg, int32) {
	if v.Holders() != nil || len(v.Cases()) != 0 {
		index, disp := c.holderSlot(v)
		c.holder(v, index, guard)
		return a64A, disp
	}
	found := c.a.NewLabel()
	if v.Const.Bits != 0 {
		base := a64A
		if c.useFlags[v.Args[0].ID]&directReceiver == 0 {
			base = c.propertyBase(v.Args[0], a64A)
		}
		if !v.Known {
			scan := c.a.NewLabel()
			c.a.LoadU32(a64B, base, c.enc.HeaderAux32)
			if id := c.constShapeID(uintptr(v.Const.Bits)); id != 0 {
				c.a.CmpImm(a64B, int64(id), false)
				if !v.Megamorphic() {
					guard.jump(arm64.NE)
				} else {
					c.a.BCond(arm64.NE, scan)
					gl, gf := encodeA64Guard(v, guard)
					c.addCold(a64Cold{kind: a64ColdPropScan, v: v, l0: scan, l1: found, l2: gl, flags: gf})
				}
			} else {
				c.movImm(a64C, v.Const.Bits)
				c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
				if !v.Megamorphic() {
					c.a.CmpImm(a64C, 0, false)
					guard.jump(arm64.EQ)
					c.a.Cmp(a64B, a64C, false)
					guard.jump(arm64.NE)
				} else {
					c.a.Cbz(a64C, scan, false)
					c.a.Cmp(a64B, a64C, false)
					c.a.BCond(arm64.NE, scan)
					gl, gf := encodeA64Guard(v, guard)
					c.addCold(a64Cold{kind: a64ColdPropScan, v: v, l0: scan, l1: found, l2: gl, flags: gf})
				}
			}
		}
		slot := !v.Megamorphic() && (v.Op == ssa.OpPropRead || v.Op == ssa.OpPropWrite) || c.pairedCell(v)
		if c.insideDep(uintptr(v.Const.Bits)) {
			// In the object, past ObjectHeader (ObjectRoom), as amd64's.
			at := c.enc.ObjectRoom + int32(v.Index)*c.enc.ValueSize
			if slot {
				c.a.Bind(found)
				return base, at
			}
			c.a.AddImm(a64A, base, int64(at), true)
			c.a.Bind(found)
			return a64A, 0
		}
		c.heapObjPropsPtr(a64A, base)
		if slot {
			c.a.Bind(found)
			return a64A, int32(v.Index) * c.enc.ValueSize
		}
		if v.Index != 0 {
			c.a.AddImm(a64A, a64A, int64(int32(v.Index)*c.enc.ValueSize), true)
		}
		c.a.Bind(found)
		return a64A, 0
	}
	if !v.Megamorphic() && !v.Scans() {
		// As amd64's: every receiver fails.
		c.a.Cmp(a64B, a64B, true)
		guard.jump(arm64.EQ)
		c.a.Bind(found)
		return a64A, 0
	}
	if c.looksForNames(v) {
		// As amd64's: a function's own name inline.
		scan := c.a.NewLabel()
		c.ownName(v, guard, scan)
		gl, gf := encodeA64Guard(v, guard)
		c.addCold(a64Cold{kind: a64ColdPropScan, v: v, l0: scan, l1: found, l2: gl, i0: 1, flags: gf})
	} else {
		c.scan(v, guard, found, 0)
	}
	c.a.Bind(found)
	return a64A, 0
}

// ownName is amd64's: the name's address in A. It uses B, C and D.
func (c *a64Compiler) ownName(v *ssa.Value, guard a64Guard, other arm64.Label) {
	p := c.gpr(v.Args[0], a64C)
	c.objectData(a64B, p, a64D, c.enc.FuncData, a64GuardLabel(c, other))
	c.a.LoadU8(a64A, a64B, c.enc.FuncOwnProps)
	c.a.Cbnz(a64A, other, false)
	c.a.Load(a64A, a64B, c.enc.FuncName)
	c.a.CmpImm(a64A, 0, true)
	guard.jump(arm64.EQ)
	c.a.AddImm(a64A, a64B, int64(c.enc.FuncName), true)
}

// scan searches an object's small table for the key a property operation
// names, as amd64's does, going to found with the value's address in A.
func (c *a64Compiler) scan(v *ssa.Value, guard a64Guard, found, mega arm64.Label) {
	if c.looksForNames(v) {
		table := c.a.NewLabel()
		c.ownName(v, guard, table)
		c.a.B(found)
		c.a.Bind(table)
	}
	c.scanTable(v, guard, found, mega)
}

// scanTable is amd64's: scan past a function's own name.
func (c *a64Compiler) scanTable(v *ssa.Value, guard a64Guard, found, mega arm64.Label) {
	p := c.gpr(v.Args[0], a64A)
	c.refToPtr(a64A, p)
	p = a64A
	c.a.LoadU8(a64B, p, c.enc.ObjectClass)
	c.a.CmpImm(a64B, int64(c.enc.ClassObject), false)
	if v.Op == ssa.OpPropWrite {
		guard.jump(arm64.NE)
		if n := addsUnder(v); n != 0 && c.enc.Mega && v.Megamorphic() {
			// As amd64's: likely an addition, the megamorphic cache's.
			table := c.a.NewLabel()
			c.a.LoadU8(a64B, p, c.enc.ObjectPropsLen)
			c.a.CmpImm(a64B, int64(n), false)
			c.a.BCond(arm64.HS, table)
			c.megaLook(v)
			c.a.BCond(arm64.NE, found)
			c.a.Bind(table)
			c.refToPtr(a64A, c.gpr(v.Args[0], a64A))
		}
	} else {
		// As amd64's: a read searches a function's table too.
		object := c.a.NewLabel()
		c.a.BCond(arm64.EQ, object)
		c.a.CmpImm(a64B, int64(c.enc.ClassFunction), false)
		guard.jump(arm64.NE)
		c.a.Bind(object)
	}
	// As amd64's: its count of properties, one its header has not told below.
	c.a.LoadU8(a64B, p, c.enc.ObjValn)
	c.a.CmpImm(a64B, abi.MaxScan, false)
	large, counted := c.a.NewLabel(), c.a.NewLabel()
	c.a.BCond(arm64.HI, large)
	c.a.Bind(counted)
	if c.enc.Mega && mega == 0 && v.Megamorphic() {
		mega = c.a.NewLabel()
		gl, gf := encodeA64Guard(v, guard)
		c.addCold(a64Cold{kind: a64ColdHolderMega, v: v, l0: mega, l1: found, l2: gl, flags: gf})
	}
	// No properties, no shape -- but the megamorphic cache's, a read's or
	// a write's addition, as amd64's.
	c.a.CmpImm(a64B, 0, true)
	if mega != 0 && v.Megamorphic() {
		c.a.BCond(arm64.EQ, mega)
	} else {
		guard.jump(arm64.EQ)
	}
	c.a.LoadU32(a64C, p, c.enc.HeaderAux32)
	noSh := c.a.NewLabel()
	c.heapShapePtr(a64A, a64C, a64D, noSh)
	if v.Op == ssa.OpPropWrite {
		// The first write to a protected method must break its chain.
		c.a.LoadU8(a64C, a64A, c.enc.ShapePristine)
		c.a.CmpImm(a64C, 0, false)
		guard.jump(arm64.NE)
	}
	c.a.Load(a64A, a64A, c.enc.ShapeKeys)
	have := c.a.NewLabel()
	c.a.B(have)
	c.a.Bind(noSh)
	if mega != 0 && v.Megamorphic() {
		c.a.B(mega)
	} else {
		c.a.Cmp(a64C, a64C, true)
		guard.jump(arm64.EQ)
	}
	c.a.Bind(have)
	mask, want := int64(c.enc.PropNotData), int64(0)
	if v.Op == ssa.OpPropWrite {
		mask, want = int64(c.enc.PropNotWritable), int64(c.enc.PropWritable)
	}
	c.movImm(a64D, uint64(mask))
	// A loop over the keys, those left in a64B (> 0), as amd64's.
	loop, hit := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.LoadU32(a64C, a64A, c.enc.PropertyKey)
	c.a.CmpImm(a64C, int64(v.NameKey()), false)
	c.a.BCond(arm64.EQ, hit)
	c.a.AddImm(a64A, a64A, int64(c.enc.KeySize), true)
	c.a.SubsImm(a64B, a64B, 1, true)
	c.a.BCond(arm64.NE, loop)
	if mega != 0 && v.Megamorphic() {
		// As amd64's: not its own, a prototype's, which the megamorphic
		// cache may have, or a write's addition.
		c.a.B(mega)
	} else {
		guard.jump(arm64.EQ)
	}
	c.a.Bind(hit)
	c.a.LoadU8(a64C, a64A, c.enc.PropertyFlags)
	c.a.Op(arm64.And, a64C, a64C, a64D, false)
	c.a.CmpImm(a64C, want, false)
	guard.jump(arm64.NE)
	// As amd64's: the value at the key's position.
	c.refToPtr(a64A, c.gpr(v.Args[0], a64A))
	c.heapObjPropsLen(a64C, a64A, a64D)
	c.a.Op(arm64.Sub, a64C, a64C, a64B, true)
	c.a.ShiftImm(arm64.Lsl, a64C, a64C, 3, true)
	c.heapObjPropsPtr(a64A, a64A)
	c.a.Op(arm64.Add, a64A, a64A, a64C, true)
	c.a.B(found)

	c.a.Bind(large)
	// As amd64's: too large to search, the megamorphic cache's.
	tooLarge := func(cond arm64.Cond) {
		if mega != 0 {
			c.a.BCond(cond, mega)
		} else {
			guard.jump(cond)
		}
	}
	c.a.CmpImm(a64B, 255, false)
	tooLarge(arm64.NE)
	c.a.LoadU32(a64C, p, c.enc.ObjVals)
	c.refToPtr(a64C, a64C)
	c.a.LoadU32(a64B, a64C, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.CmpImm(a64B, abi.MaxScan, false)
	tooLarge(arm64.HI)
	c.a.B(counted)
}

// keyAt is amd64's: the object in A has a property at v's index, of v's
// key, its shape's keys left in B. It uses C and D.
func (c *a64Compiler) keyAt(v *ssa.Value, guard a64Guard) {
	c.refToPtr(a64D, a64A)
	c.a.LoadU32(a64B, a64D, c.enc.HeaderAux32)
	noSh := c.a.NewLabel()
	c.heapShapePtr(a64B, a64B, a64C, noSh)
	c.a.LoadU32(a64C, a64B, c.enc.ShapeLen)
	c.a.CmpImm(a64C, int64(v.Index), true)
	guard.jump(arm64.LS)
	c.a.Load(a64B, a64B, c.enc.ShapeKeys)
	c.a.LoadU32(a64C, a64B, int32(v.Index)*c.enc.KeySize+c.enc.PropertyKey)
	c.a.CmpImm(a64C, int64(v.NameKey()), false)
	guard.jump(arm64.NE)
	done := c.a.NewLabel()
	c.a.B(done)
	c.a.Bind(noSh)
	c.a.Cmp(a64B, a64B, true)
	guard.jump(arm64.EQ)
	c.a.Bind(done)
}

// arrayLiteral is amd64's: the pool's next array, held in F2, the operands
// written in as its elements, its length set, then the array kept in the
// call's keep cell and the result set last.
func (c *a64Compiler) arrayLiteral(v *ssa.Value, site *ssa.CallSite, loaded bool) {
	at := c.keepDisp(v.Index)
	if !loaded {
		c.movImm(a64A, uint64(site.Pool))
		c.a.Load(a64B, a64A, abi.OffPoolCount)
	}
	c.poolPop()
	c.a.FMovToF(a64F2, a64C)
	c.arrayElements(v, site)
	c.a.FMovFromF(a64C, a64F2)
	c.movImm(a64A, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64A, a64A, a64C, true)
	c.a.Store(c.kvr(), at, a64A)
	c.setG(v, a64A)
}

// arrayElements writes the elements into the array Ref in F2, runs a single
// StickyImmix range barrier if any element may hold a heap Ref, and sets its
// length and ValueArray InitLen.
func (c *a64Compiler) arrayElements(v *ssa.Value, site *ssa.CallSite) {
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
	c.a.FMovFromF(a64C, a64F2)
	c.refToPtr(a64C, a64C)
	c.movImm(a64B, uint64(len(args)))
	c.a.Store32(a64C, c.enc.ArrLen, a64B)
	c.a.Store32(a64C, c.enc.ArrArrayLen, a64B)
	if len(args) == 0 {
		return
	}
	c.a.LoadU32(a64A, a64C, c.enc.ArrElems)
	if needBarrier {
		c.a.AddImm(a64C, a64A, -int64(c.enc.ValueArrayHdrSize/8), true)
		c.a.Store(a64Ctx, abi.OffNumberTemps+16, a64C) // storeRef
	}
	c.refToPtr(a64A, a64A) // elemsPtr
	c.a.Store32(a64A, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64B)
	c.a.Store(a64Ctx, abi.OffNumberTemps+8, a64A) // save elemsPtr
	for i, x := range args {
		var w arm64.Reg
		if holeConst(x) {
			// Array holes are represented in SSA by OpConst(ir.Uninitialized)
			// but stored in engine-heap ValueArrays as TagHole.
			c.movImm(a64D, c.holeWord())
			w = a64D
		} else if remat(x) {
			c.materialize(x, a64D)
			w = a64D
		} else {
			w = c.gpr(x, a64D)
		}
		c.a.Load(a64B, a64Ctx, abi.OffNumberTemps+8)
		c.a.Store(a64B, int32(i)*vs, w)
		if !needBarrier {
			c.checkPlain(x, w)
		}
	}
	if needBarrier {
		c.a.Load(a64A, a64Ctx, abi.OffNumberTemps+16)
		c.heapElemRangeBarrierConst(a64A, len(args))
	}
}

// poolPop pops the last engine-heap Ref from the pool in a64A (its count, > 0,
// in a64B) into a64C and clears its cell.
func (c *a64Compiler) poolPop() {
	c.a.AddImm(a64B, a64B, -1, true)
	c.a.Store(a64A, abi.OffPoolCount, a64B)
	c.a.AddLsl(a64B, a64A, a64B, 2)
	c.a.LoadU32(a64C, a64B, abi.OffPoolRefs)
	c.a.Store32(a64B, abi.OffPoolRefs, arm64.ZR)
}

// poolTake is amd64's: the pool's last object is the result.
func (c *a64Compiler) poolTake(v *ssa.Value, site *ssa.CallSite) {
	c.movImm(a64A, uint64(site.Pool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.poolTakeLoaded(v, site)
}

// poolTakeLoaded is poolTake when a64A already holds site.Pool and a64B its
// positive count.
func (c *a64Compiler) poolTakeLoaded(v *ssa.Value, site *ssa.CallSite) {
	c.poolPop()
	at := c.keepDisp(v.Index)
	c.movImm(a64A, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64A, a64A, a64C, true)
	c.a.Store(c.kvr(), at, a64A)
	c.setG(v, a64A)
}

// callRecords is amd64's: a native call's records written.
func (c *a64Compiler) callRecords(v *ssa.Value, recs []callRecord) bool {
	was := c.exitView
	c.exitView = true
	wroteD := false
	for _, r := range recs {
		if r.big {
			// Box unboxed BigInt into its keep cell and record the tagged Value
			// without writing back to r.x.Args[1]'s register, which may have
			// been reused by a live call operand.
			c.heapBigBoxAt(r.x.Args[1], false, false)
			c.a.Load(a64A, c.kvr(), c.keepDisp(r.x.Args[1].Index))
			c.a.Store(c.kvr(), c.spillDisp(r.at), a64A)
			c.storedSlots(r.at, 1)
			wroteD = true
			continue
		}
		if !r.num {
			continue
		}
		w := a64A
		switch {
		case remat(r.x) && !c.held(r.x, v):
			c.materialize(r.x, a64A)
		default:
			w = c.gpr(r.x, a64A)
		}
		c.a.Store(c.kvr(), c.spillDisp(r.at), w)
		c.storedSlots(r.at, 1)
	}
	c.exitView = was
	return wroteD
}

// genEntry is amd64's: the code's generator entry, the step's
// context in the context register, the call entry's registers, where the
// step goes on if the code cannot resume the generator in X10, the
// generator and the step's cursor in the next context. It uses every
// register.
func (c *a64Compiler) genEntry() {
	const next, g, t, u = arm64.Reg(12), arm64.Reg(13), arm64.Reg(11), arm64.Reg(8)
	miss := c.a.NewLabel()
	c.a.MovRR(next, a64Ctx)
	c.a.Load(g, next, abi.OffGenObject)
	// Room for the window and what is past it, as a call entry makes it.
	c.a.Load(t, a64Ctx, abi.OffStackTop)
	c.a.Load(t, t, 0)
	c.a.AddImm(t, t, int64(c.frameSize()), true)
	c.a.Load(u, a64Ctx, abi.OffStackEnd)
	c.a.Cmp(t, u, true)
	c.a.BCond(arm64.HI, miss)
	c.a.Load(u, g, c.enc.GenSaved)
	c.a.Cbnz(u, miss, true)
	c.a.LoadU32(t, g, c.enc.GenPC)
	for _, gr := range c.f.GenResumes {
		blk := c.entryAt(gr.PC)
		if blk == nil {
			continue
		}
		skip := c.a.NewLabel()
		c.a.CmpImm(t, int64(gr.Place), false)
		c.a.BCond(arm64.NE, skip)
		c.a.LoadU8(u, g, c.enc.GenStarted)
		c.a.CmpImm(u, int64(b2i(gr.Started)), false)
		c.a.BCond(arm64.NE, miss)
		c.genFrame(gr, blk)
		c.a.Bind(skip)
	}
	c.a.Bind(miss)
	c.a.Br(arm64.Reg(10))
}

// genFrame is amd64's: the generator's frame its values, which keep
// its whole register file, nothing copied; room past the VM's stack's top
// for what the code keeps past its registers and for the window Go makes
// of them where the code leaves native code; the value sent in written to
// the yield's register, a plain store; the context made, the generator
// running, and on at blk; the level's frame record below the room, in the
// step's frame's last four slots, the step's registers as it left them.
func (c *a64Compiler) genFrame(gr ssa.GenResume, blk *ssa.Block) {
	vs := int32(c.enc.ValueSize)
	const next, g, t, u, ret = arm64.Reg(12), arm64.Reg(13), arm64.Reg(11), arm64.Reg(8), arm64.Reg(10)
	// As amd64's: where the step goes on, in the miss's register.
	c.a.MovRR(ret, a64CallRet)
	c.a.Load(a64A, a64CallLink, c.enc.LinkIn)
	c.a.AddImm(a64A, a64A, 1, true)
	c.a.Store(a64CallLink, c.enc.LinkIn, a64A)
	// The room past the VM's stack's top, which moves past it, its high
	// water with it.
	c.a.Load(u, a64Ctx, abi.OffStackTop)
	c.a.Load(t, u, 0)
	c.a.AddImm(a64A, t, int64(c.frameSize()), true)
	c.a.Store(u, 0, a64A)
	// The high water read into the link's register, done with: the
	// closure's, a64C, the header's below.
	same := c.a.NewLabel()
	c.a.Load(u, a64Ctx, abi.OffStackHigh)
	c.a.Load(a64B, u, 0)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.LS, same)
	c.a.Store(u, 0, a64A)
	c.a.Bind(same)
	c.a.Load(u, a64Ctx, abi.OffStackBase)
	c.a.AddLsl(t, u, t, c.valueShift())
	c.a.AddImm(a64A, t, int64(c.f.FrameLocals+c.f.Scratch)*int64(vs), true)
	c.a.Store(next, abi.OffStack, a64A)
	c.headerAt(a64A, a64CallClosure)
	c.functionAt(a64A, g, c.enc.GenCallee, u)
	// As amd64's: the generator and the cursor in the level's header.
	c.a.Store(a64A, c.hvo(abi.LevelGenObject), g)
	c.a.Load(u, next, abi.OffGenCursor)
	c.a.Store(a64A, c.hvo(abi.LevelGenCursor), u)
	// As amd64's: the record in the step's context, the next context and
	// the generator read again past a store while the collector marks.
	c.frameRecord(t, ret, a64Stack, a64Locals)
	// Its registers, the generator's values.
	c.a.Load(u, g, c.enc.GenVals)
	c.a.Store(next, abi.OffLocals, u)
	c.a.MovImm(a64A, uint64(c.enc.GenExecuting))
	c.a.Store8(g, c.enc.GenState, a64A)
	c.a.MovRR(a64Ctx, next)
	if gr.Sent >= 0 {
		// The 8-byte engine-heap Value sent in, stored directly in g.vals.
		at := int32(gr.Sent) * vs
		c.a.Load(a64A, a64Ctx, abi.OffGenSent+goArgNum)
		c.a.Store(u, at, a64A)
	}
	c.a.B(c.labels[blk.ID])
}

// copyValues copies n 8-byte Values from src+soff to dst+doff, one by one
// for a few and by a loop over X5, X6 and X7 past them. It uses A, and moves
// neither src nor dst.
func (c *a64Compiler) copyValues(dst arm64.Reg, doff int32, src arm64.Reg, soff int32, n int32) {
	vs := int32(c.enc.ValueSize)
	if n <= 16 {
		for i := range n {
			c.a.Load(a64A, src, soff+i*vs)
			c.a.Store(dst, doff+i*vs, a64A)
		}
		return
	}
	const from, to, end = arm64.Reg(5), arm64.Reg(6), arm64.Reg(7)
	c.a.AddImm(from, src, int64(soff), true)
	c.a.AddImm(to, dst, int64(doff), true)
	c.a.AddImm(end, from, int64(n*vs), true)
	loop := c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Load(a64A, from, 0)
	c.a.Store(to, 0, a64A)
	c.a.AddImm(from, from, int64(vs), true)
	c.a.AddImm(to, to, int64(vs), true)
	c.a.Cmp(from, end, true)
	c.a.BCond(arm64.LO, loop)
}

// yieldExit is amd64's: a generator's yield, suspended natively in
// code a loop's step or a call of next resumed natively, a window Go made
// of the generator's values written back to them, the value in the
// yield's register returned to the step; the exit otherwise.
func (c *a64Compiler) yieldExit(b *ssa.Block) {
	s := b.State
	vs := int32(c.enc.ValueSize)
	if !c.recordsFit(s) {
		c.a.B(c.stubLabel(s, abi.ExitHost))
		return
	}
	c.nativeCaller(a64A, c.stubLabel(s, abi.ExitHost), false)
	then := c.a.NewLabel()
	c.exitThen(s, abi.ExitHost, &then)
	c.a.Bind(then)
	if n := int32(c.f.FrameLocals); n > 0 {
		// As amd64's: written back from a window Go made of them alone.
		own := c.a.NewLabel()
		c.a.Load(a64B, c.kvr(), c.hvo(abi.LevelGenObject))
		c.a.Load(a64B, a64B, c.enc.GenVals)
		c.a.Cmp(a64B, a64Locals, true)
		c.a.BCond(arm64.EQ, own)
		c.windowWriteBack(0, n)
		c.a.Bind(own)
	}
	c.a.Load(a64B, c.kvr(), c.hvo(abi.LevelGenObject))
	// As amd64's: the context's generator its own again.
	c.a.Store(a64Ctx, abi.OffGenObject, a64B)
	c.a.MovImm(a64A, uint64(s.PC)+1)
	c.a.Store32(a64B, c.enc.GenPC, a64A)
	c.a.MovImm(a64A, uint64(c.enc.GenSuspendedYield))
	c.a.Store8(a64B, c.enc.GenState, a64A)
	c.a.MovImm(a64A, 1)
	c.a.Store8(a64B, c.enc.GenStarted, a64A)
	// Ensure an old generator that wrote young engine-heap values into g.vals
	// while executing natively is logged before suspending.
	genLogged := c.a.NewLabel()
	c.a.LoadU32(a64C, a64B, 0)
	c.a.Cbz(a64C, genLogged, false)
	c.refToPtr(a64A, a64C)
	c.a.LoadU8(a64A, a64A, c.enc.HeaderFlags)
	c.a.TstImm(a64A, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, genLogged)
	c.heapRememberObj()
	c.a.Bind(genLogged)
	slot := int32(b.YieldSlot)
	c.a.Load(a64RetNum, a64Locals, slot*vs)
	c.returnTail()
}

// windowWriteBack copies the window's n 8-byte Values from from back to the
// generator's Go-slice values.
func (c *a64Compiler) windowWriteBack(from, n int32) {
	vs := int32(c.enc.ValueSize)
	c.a.Load(a64B, c.kvr(), c.hvo(abi.LevelGenObject))
	c.a.Load(a64B, a64B, c.enc.GenVals)
	c.copyValues(a64B, 0, a64Locals, from*vs, n)
}

// genReturn is amd64's: a return of a generator a loop's step resumed
// natively to genFinish.
func (c *a64Compiler) genReturn() {
	if !c.genDoneUsed {
		c.genDone, c.genDoneUsed = c.a.NewLabel(), true
	}
	c.nativeCaller(a64A, c.genDone, true)
}

// genFinish is amd64's: the generator done, its step's cursor too, the
// step's result its done.
func (c *a64Compiler) genFinish() {
	c.a.Load(a64B, c.kvr(), c.hvo(abi.LevelGenObject))
	c.a.MovImm(a64A, uint64(c.enc.GenCompleted))
	c.a.Store8(a64B, c.enc.GenState, a64A)
	// As amd64's: a call of next, no cursor, its value the body's, the
	// context's generator none.
	call := c.a.NewLabel()
	c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelGenCursor))
	c.a.Cbz(a64C, call, true)
	c.a.MovImm(a64A, 1)
	c.a.Store8(a64C, c.enc.IterDone, a64A)
	c.movImm(a64RetNum, c.enc.Uninitialized)
	c.returnTail()
	c.a.Bind(call)
	c.a.Store(c.lvr(), c.lvo(abi.OffGenObject), arm64.ZR)
	c.a.Load(a64RetNum, a64Ctx, abi.OffRet)
	c.returnTail()
}

// tailLevel is amd64's: the level a call in tail position is made in,
// past v's Index of frames inlined in it, compared with abi.Bounds'
// TailLevel. It uses a64A and a64B.
func (c *a64Compiler) tailLevel(v *ssa.Value) {
	c.depthPast(int64(v.Index), abi.OffBoundsDepthTail, a64A, a64B)
}

// depthPast is amd64's: the flags for whether the frame n past the
// level's own is at or past the depth abi.Bounds says at off, which HS
// then says. It uses a and b.
func (c *a64Compiler) depthPast(n int64, off int32, a, b arm64.Reg) {
	c.a.Load(a, c.kvr(), c.hvo(abi.LevelDepth))
	if n != 0 {
		c.a.AddImm(a, a, abi.DepthFrames(n), true)
	}
	c.a.Load(b, a64Ctx, abi.OffBounds)
	c.a.Load(b, b, off)
	c.a.Cmp(a, b, true)
}

func (c *a64Compiler) call(v *ssa.Value, guard a64Guard) {
	sites, s := v.Calls(), v.State
	stub := c.stubLabel(s, exitKind(v.Aux))
	if len(sites) == 0 {
		c.a.B(stub)
		return
	}
	// As amd64's: a call in tail position with its inlined frame left out
	// (ssa.Value's LeftOut), described by that frame's own call's state,
	// its misses exits at its own.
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
	// As amd64's: a call of a function from an inlined frame runs its
	// callee as many contexts further on as the frame is inlined deep.
	if ds.Inline != nil && site.Go == 0 && !site.Push && !site.Pop && !site.Alloc && !site.Receiver && !site.Literal {
		c.callSkip = callSkipOf(ds)
	}
	vs := int32(c.enc.ValueSize)
	if site.Alloc && site.Argc == 1 && c.enc.CallGo != 0 && len(v.Args) <= abi.MaxGoArgs {
		c.allocDone = c.a.NewLabel()
	}
	if site.Go != 0 {
		c.goCall(v, site, c.guardFor(v))
		return
	}
	if site.Literal {
		// As amd64's: an object literal's object, its pool's next.
		c.movImm(a64A, uint64(site.Pool))
		c.a.Load(a64B, a64A, abi.OffPoolCount)
		c.refillOnEmpty(site.Pool, stub)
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
		// As amd64's: an accessor's or a super()'s, no function among the
		// operands.
		calleeSlot = sp - site.Argc
	} else {
		callee = v.Args[len(v.Args)-site.Argc-1]
	}
	join, generic := arm64.Label(0), false
	// As amd64's: one cold call Go makes in the call's place, which every
	// way the call does not make it natively goes to.
	var goCold arm64.Label
	goColdUsed := false
	goCall := func() arm64.Label {
		if !goColdUsed {
			goCold, goColdUsed = c.a.NewLabel(), true
			var flags uint8
			if windowGoCall(v, site) {
				flags = 1
			}
			c.addCold(a64Cold{kind: a64ColdGoCall, l0: goCold, l1: join, op: goCallWord(site), flags: flags, v: v})
		}
		return goCold
	}
	if !site.Alloc && !site.Receiver {
		if c.enc.CallGo != 0 && (len(v.Args) <= abi.MaxGoArgs || windowGoCall(v, site)) {
			join, generic = c.a.NewLabel(), true
		}
		if leftOut != nil {
			// Its misses exit (goCall's).
			goCold, goColdUsed = stub, true
		}
		if generic {
			defer c.a.Bind(join)
		}
	}
	// As amd64's: a push or a pop takes no context.
	if !site.Push && !site.Pop && (c.f.GenEntry || c.f.FrameLevels < 1+c.callSkip) {
		if generic && c.callSkip == 0 && leftOut == nil {
			// As amd64's: none past the deepest context, the call Go's; one
			// made from an inlined frame leaves it.
			c.depthPast(int64(1+c.callSkip), abi.OffBoundsDepthLimit, a64B, a64C)
			c.a.BCond(arm64.HS, goCall())
		} else {
			c.depthPast(int64(1+c.callSkip), abi.OffBoundsDepthLimit, a64B, a64C)
			guard.jump(arm64.HS)
		}
	}
	switch {
	case site.Spread && generic:
		c.spreadArgs(v, site, goCall())
	case site.Forward && !site.Spread:
		// As amd64's: the frame's arguments, past the context's room for
		// them, Go's.
		c.loadOwnArgc(a64B)
		c.a.CmpImm(a64B, abi.MaxGoArgs, true)
		if generic {
			c.a.BCond(arm64.HI, goCall())
		} else {
			guard.jump(arm64.HI)
		}
	}
	// As amd64's: past its sites, any other function (genericCheck), from
	// the root's frame or an inlined one's.
	gen := generic && site.Generic && (site.Via == 0 || genericVia(site)) && site.Pool == 0 && !site.Push && !site.Pop && !site.Alloc && !site.Receiver &&
		!site.Literal && (!site.Forward || site.Window != 0) && vs == 8 && c.enc.HintSlotSize == 32
	monoTagCmp := callee != nil && len(sites) == 1 && !gen && sites[0].ByCode == 0 && !sites[0].Super && sites[0].Via == 0 &&
		sites[0].Parent == 0 && (sites[0].Pool == 0 || sites[0].Receiver) && !sites[0].Alloc && !sites[0].ArrowThis && sites[0].Callee != 0
	if site.FromPair {
		// As amd64's: an accessor's, its function read from its pair.
		c.a.LoadU32(a64C, c.kvr(), c.hvo(abi.LevelCallCallee))
		c.a.CmpImm(a64C, 0, false)
		if generic {
			c.a.BCond(arm64.EQ, goCall())
		} else {
			guard.jump(arm64.EQ)
		}
	} else if site.Super {
		// As amd64's: the parent, by the function running.
		miss := stub
		if generic {
			miss = goCall()
		}
		c.superParent(sites, v.Args[0], miss)
	} else if callee == nil {
		c.movImm(a64C, uint64(site.Callee))
	} else {
		if site.Via != 0 && (len(sites) != 1 || site.Window == 0 && !c.operandsLive(s, calleeSlot-1)) {
			c.a.B(stub)
			return
		}
		if !monoTagCmp {
			w := c.gpr(callee, a64A)
			c.heapCmpTag(w, a64B, c.enc.TagObject)
			guard.jump(arm64.NE)
			c.a.AndImm(a64C, w, 0xFFFFFFFF, true)
		}
	}
	checked := c.a.NewLabel()
	genOnly := gen && len(sites) == 1 && site.Callee == 0 && site.ByCode == 0 && site.Table == 0
	if !gen && len(sites) == 1 && site.Callee == 0 && site.ByCode == 0 && site.Table == 0 && !site.Push && !site.Pop && !site.Alloc && !site.Receiver && !site.Super && site.Accessor == ssa.AccessorNone {
		c.a.B(stub)
		return
	}
	// As amd64's: a call of one function writes its operands where the
	// callee has them, unrecorded.
	direct, ops := len(sites) == 1 && !gen && !site.ArrowThis && !site.FrameArgs && !site.Forward && (site.ThisSlot < 0 || site.Method || site.Pool != 0 || site.Super || site.PlainThis), calleeSlot
	if site.Method {
		ops--
	}
	direct = direct && c.operandsLive(s, ops)
	// As amd64's: register code's call (ssa.CallSite's Window) writes its
	// own operands to the callee's window, whatever function the checks
	// find; one Go would make where it does not make it natively leaves.
	win := site.Window != 0
	if win {
		if !generic {
			c.a.B(stub)
			return
		}
		direct = false
	}
	// As amd64's: such a call's room check leaves the VM's stack's top in
	// D, where nothing after it reads the callee.
	keepTop := (direct || win && len(sites) == 1 && !gen && !site.Push && !site.Pop && !site.Alloc && !site.Receiver) && site.Parent == 0 && site.Pool == 0
	// As amd64's: a forwarding call's miss past its functions, or of a
	// receiver Go coerces, Go's.
	forwardGo := site.Forward && generic
	miss := stub
	if forwardGo && (site.Generic || site.Spread) || (site.FromPair || site.Super) && generic {
		miss = goCall()
	}
	var grow arm64.Label
	growUsed := false
	var again arm64.Label // as amd64's
	for k, t := range sites {
		if genOnly {
			break
		}
		// As amd64's: the last function's checks fail straight to the stub.
		last := k == len(sites)-1 && !gen
		next := miss
		if !last {
			next = c.a.NewLabel()
		}
		done := func() {
			if !last {
				c.a.B(checked)
				c.a.Bind(next)
			}
		}
		want := t.Callee
		if t.Via != 0 {
			want = t.Via
		}
		if monoTagCmp {
			if !c.methodIs(callee, uint64(want)) {
				w := c.gpr(callee, a64A)
				// refToPtr uses only the low word. Keep the checked
				// constructor in C for the prototype guard.
				c.movImm(a64C, c.enc.TagObject|uint64(uint32(want)))
				c.a.Cmp(w, a64C, true)
				c.a.BCond(arm64.NE, next)
			} else if t.Receiver {
				c.movImm(a64C, uint64(want))
			}
		} else if t.ByCode != 0 {
			again = c.byCode(t, again, byCodeNext(sites, k), next)
		} else {
			c.movImm(a64B, uint64(want))
			c.a.Cmp(a64C, a64B, true)
			c.a.BCond(arm64.NE, next)
		}
		if len(sites) > 1 || gen {
			// As amd64's: which one (abi.Context's CallTarget).
			c.movImm(a64B, uint64(k))
			c.a.Store(c.kvr(), c.hvo(abi.LevelCallTarget), a64B)
		}
		if t.Via != 0 {
			c.viaGuards(t, v.Args[0], guard)
		}
		if t.ArrowThis {
			c.arrowThis(t, next)
		}
		if t.Super && t.Parent != 0 {
			// As amd64's: the class it extends still that one.
			c.loadProtoPlain(a64A, a64C)
			c.movImm(a64B, uint64(t.Parent))
			c.a.Cmp(a64A, a64B, true)
			c.a.BCond(arm64.NE, miss)
		}
		if t.Pop {
			c.popGuards(t, v.Args[0], v.Known, guard)
			done()
			continue
		}
		if t.Push {
			// As amd64's: no room for its values, push's leaf.
			room := guard
			if t.Argc > 0 && pushGrows(t, c.enc) {
				grow, growUsed = c.a.NewLabel(), true
				room = a64GuardLabel(c, grow)
			}
			c.pushGuards(t, v.Args[0], v.Known, guard, room)
			done()
			continue
		}
		if t.Alloc || t.Receiver {
			c.constructGuards(t, guard)
			if t.Alloc && t.Argc == 1 {
				c.lengthGuards(t, v.Args[len(v.Args)-1], guard)
			}
			done()
			continue
		}
		// No code native callers may call is met at the call itself, as
		// amd64's (ErrNoCallEntry).
		if t.Coerce && (t.Via != 0 || t.Forward || !methodReceiver(callee, v.Args[0])) {
			recv := v.Args[0]
			if t.Via != 0 || t.Forward {
				recv = v.Args[forwardThis(t)]
			}
			c.heapCmpTag(c.gpr(recv, a64A), a64B, c.enc.TagObject)
			if forwardGo || win && generic && c.callSkip == 0 && leftOut == nil {
				// As amd64's: Go coerces it.
				c.a.BCond(arm64.NE, goCall())
			} else {
				guard.jump(arm64.NE)
			}
		}
		if win {
			// As amd64's: the callee's window, or the arguments the call
			// writes where they are more than its registers, a constant,
			// the room its code takes past the window left below the
			// context's StackEnd. C keeps the callee, which a
			// construction's checks read; the stack's top is kept in D.
			room := int64(max(t.LocalCount, 2+site.Argc))
			if t.FrameArgs {
				// As amd64's: the argument area's slots.
				room += int64(windowArgc(t))
			}
			if keepTop {
				c.a.Load(a64D, a64Ctx, abi.OffStackTop)
				c.a.Load(a64D, a64D, 0)
				c.a.AddImm(a64B, a64D, room, true)
			} else {
				c.a.Load(a64B, a64Ctx, abi.OffStackTop)
				c.a.Load(a64B, a64B, 0)
				c.a.AddImm(a64B, a64B, room, true)
			}
		} else if keepTop {
			c.a.Load(a64D, a64Ctx, abi.OffStackTop)
			c.a.Load(a64D, a64D, 0)
			c.a.AddImm(a64B, a64D, int64(t.LocalCount+t.MaxStack), true)
		} else {
			c.a.Load(a64B, a64Ctx, abi.OffStackTop)
			c.a.Load(a64B, a64B, 0)
			c.a.AddImm(a64B, a64B, int64(t.LocalCount+t.MaxStack), true)
		}
		c.a.Load(a64A, a64Ctx, abi.OffStackEnd)
		c.a.Cmp(a64B, a64A, true)
		if l, ok := guard.label(); ok {
			c.a.BCond(arm64.HI, c.noRoom(a64B, l))
		}
		if t.Parent != 0 {
			// As amd64's: the callee's prototype still the parent.
			c.loadProtoPlain(a64B, a64C)
			c.movImm(a64A, uint64(t.Parent))
			c.a.Cmp(a64B, a64A, true)
			guard.jump(arm64.NE)
		}
		if t.Pool != 0 {
			if t.ByCode != 0 && generic {
				// As amd64's: Go's, from native code.
				c.constructGuards(t, a64GuardLabel(c, goCall()))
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
		// As amd64's: a function none of them is, called through its link,
		// or by Go from native code; G.call(x, ...)'s G found by the
		// call's receiver.
		miss := c.a.NewLabel()
		if genericVia(site) {
			c.genericViaCallee(v, site, miss)
		}
		if site.Table != 0 {
			c.tableCheck(v, site, genTargets, checked, miss)
		} else {
			c.genericCheck(v, site, genTargets, checked, miss)
		}
		c.a.Bind(miss)
		if c.callSkip != 0 && leftOut == nil {
			// As amd64's: from an inlined frame, on past the checks,
			// marked Go's, for the call's state; one left out leaves.
			c.movImm(a64B, uint64(genTargets+1))
			c.a.Store(c.kvr(), c.hvo(abi.LevelCallTarget), a64B)
			c.a.B(checked)
		} else {
			c.a.B(goCall())
		}
	}
	c.a.Bind(checked)
	if site.Push {
		c.push(v)
		if growUsed {
			pushed := c.a.NewLabel()
			c.a.Bind(pushed)
			c.addCold(a64Cold{kind: a64ColdPushGrow, v: v, site: site, l0: grow, l1: pushed})
		}
		if !c.resultDropped(v) {
			c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
			c.setG(v, a64A)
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
			// constructGuards leaves the pool in a64A.
			c.a.Load(a64B, a64A, abi.OffPoolCount)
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
	// As amd64's: the state, described (callState), the call writing only
	// what the caller's code keeps nowhere else.
	operands := -1
	if !direct && !win {
		operands = calleeSlot - 1
	}
	if site.Forward {
		// As amd64's: f, apply and the receiver, nothing below them.
		operands = calleeSlot
	}
	// As amd64's: register code's call leaves out the operands it
	// consumes (ssa.Value's Consumes).
	skipLo, skipHi := 0, 0
	if direct {
		skipLo, skipHi = ops, sp
	}
	st, recs := c.callState(v, ds, skipLo, skipHi, site.Window, operands)
	// As amd64's: the function left out of the window where no callee
	// reads it (windowCallees).
	callees, described := c.windowCallees(site, sites, gen)
	st.Callees, st.Which, st.Through = described, len(sites) > 1 || gen, throughCall(sites)
	recClobberedD := c.callRecords(v, recs)
	c.movImm(a64A, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Store(a64Ctx, abi.OffCallState, a64A)
	if c.callSkip != 0 && (goColdUsed || c.checks()) {
		// As amd64's: its call of Go writes the state too.
		c.cs.frameCalls = append(c.cs.frameCalls, frameCall{v: v, st: st, recs: recs, late: !goColdUsed})
	}
	args, this := sp-site.Argc, calleeSlot-1
	if site.Via != 0 {
		args, this = args+1, args
	}
	if site.Forward {
		this = sp - 1
	}
	// A receiver written straight into the callee's context: one it reads,
	// or a method call's, which a callee that does not read it has too --
	// a frame Go makes for it (jitRegGoCallNested, jitRegUnwind) shows it
	// in a stack trace, as the interpreter's does.
	receiver := direct && site.Pool == 0 && !site.Super && !site.PlainThis && (site.ThisSlot >= 0 || site.Method && this < sp)
	// At a plain call of one function, the callee's window starts a
	// fixed distance from the caller's operands. Even a compact frame
	// or one with an argument area has the same end from there.
	plain := win && keepTop && callees == nil && plainWindow(site)
	if plain {
		window := c.snapshotDisp()
		c.directOperand(v, v.Args[0], a64Stack, window)
		for i := range site.Argc {
			c.directOperand(v, v.Args[1+i], a64Stack, window+int32(2+i)*vs)
		}
		if n := windowSlots(site); windowPastCallee(sites, n) {
			c.windowLeftRaise(int32(n))
		}
	} else if win {
		// As amd64's: the callee's window past the VM's stack's top, in D,
		// which pointerWord does not use, given the call's operands
		// straight from where the code has them -- the function in its
		// register 0, a method call's receiver in 1, the arguments from 2
		// -- and, in setup, what each callee's own window needs besides:
		// made of the stack's top the room check left in D, if no record
		// was written since (callRecords).
		if !keepTop || recClobberedD {
			c.a.Load(a64D, a64Ctx, abi.OffStackTop)
			c.a.Load(a64D, a64D, 0)
		}
		c.a.Load(a64B, a64Ctx, abi.OffStackBase)
		c.a.AddLsl(a64D, a64B, a64D, c.valueShift())
		m := 0
		switch {
		case site.Forward:
			// As amd64's: f, where a callee reads it, and its receiver; the
			// arguments the frame's.
			if callees == nil {
				c.directOperand(v, v.Args[0], a64D, 0)
			}
			c.directOperand(v, v.Args[forwardThis(site)], a64D, vs)
		case site.Via != 0:
			// As amd64's: G its function, x its receiver.
			c.directOperand(v, v.Args[0], a64D, 0)
			c.directOperand(v, v.Args[2], a64D, vs)
			for i := range site.Argc - 1 {
				c.directOperand(v, v.Args[3+i], a64D, int32(2+i)*vs)
			}
		case site.Super:
			// As amd64's: the arguments, past the this slot; the function
			// and the instance, in setup (windowSuper).
			for i := range site.Argc {
				c.directOperand(v, v.Args[1+i], a64D, int32(2+i)*vs)
			}
		case site.Accessor != ssa.AccessorNone:
			// As amd64's (windowAccessor): a getter's or a setter's, the
			// function, where the callee reads it, the site's or its
			// pair's, the receiver in 1, a setter's value in 2.
			if callees == nil {
				if site.FromPair {
					c.a.LoadU32(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
					c.movImm(a64B, c.enc.TagObject)
					c.a.Op(arm64.Orr, a64A, a64A, a64B, true)
				} else {
					c.movImm(a64A, c.enc.TagObject|uint64(uint32(site.Callee)))
				}
				c.a.Store(a64D, 0, a64A)
			}
			c.directOperand(v, v.Args[0], a64D, vs)
			if site.Argc == 1 {
				c.directOperand(v, v.Args[1], a64D, 2*vs)
			}
		default:
			if site.Method {
				m = 1
				c.directOperand(v, v.Args[0], a64D, vs)
			}
			if callees == nil {
				c.directOperand(v, v.Args[m], a64D, 0)
			}
			for i := range site.Argc {
				c.directOperand(v, v.Args[m+1+i], a64D, int32(2+i)*vs)
			}
		}
		if n := windowSlots(site); windowPastCallee(sites, n) {
			c.windowHighWater(n)
		}
	}
	if direct {
		// The callee's frame's address, in D, which pointerWord does not
		// use: made of the stack's top the room check left there, if no
		// record was written since (callRecords).
		if !keepTop || recClobberedD {
			c.a.Load(a64D, a64Ctx, abi.OffStackTop)
			c.a.Load(a64D, a64D, 0)
		}
		c.a.Load(a64B, a64Ctx, abi.OffStackBase)
		c.a.AddLsl(a64D, a64B, a64D, c.valueShift())
		// From the call's state, as its records are (exitView).
		was := c.exitView
		c.exitView = true
		for i := 0; i < site.Params && args+i < sp && i < site.LocalCount; i++ {
			c.directOperand(v, s.Slot(args+i), a64D, int32(i)*vs)
		}
		if receiver {
			// The callee's context's, the next.
			c.a.MovRR(a64D, a64Ctx)
			c.directOperand(v, s.Slot(this), a64D, abi.OffThis)
		}
		c.exitView = was
	}
	c.storeSaves(v)

	// As amd64's: the callee makes its own frame and context at its call
	// entry, the call writing what only it knows; a callee with none Go
	// makes, from native code in code that calls Go; a call that may not
	// call Go is not compiled (ErrNoCallEntry).
	const tmp = arm64.Reg(6)
	back := c.a.NewLabel()
	c.resumeUsed = true
	cs := a64CallSetup{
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
		inPlace:    true,
	}
	// As amd64's: where the call goes from its written window for a callee
	// with no call entry.
	noEntry := goCall
	if win {
		var left arm64.Label
		made := false
		noEntry = func() arm64.Label {
			if !made {
				left, made = c.windowLeft(windowSlots(site), goCall()), true
			}
			return left
		}
	}
	// As amd64's: a callee with no call entry, the handlers' linkIn first
	// (linkTo).
	var lk a64LinkIn
	var lkp *a64LinkIn
	if win && generic && linkInSite(site, c.enc) && c.callSkip == 0 && leftOut == nil {
		lk = a64LinkIn{v: v, site: site, callees: callees, back: cs.back}
		lkp = &lk
		c.linkCont(lkp, st)
	}
	for i, t := range sites {
		if genOnly {
			break
		}
		next := c.a.NewLabel()
		if i < len(sites)-1 || gen {
			c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallTarget))
			c.a.CmpImm(a64A, int64(i), true)
			c.a.BCond(arm64.NE, next)
		}
		if t.Entry == 0 {
			// Not a function's (push, pop, a construction with nothing to
			// run), which the checks do not send here.
			c.a.B(stub)
			c.a.Bind(next)
			continue
		}
		if !generic {
			// As amd64's: a callee that may have no call entry, at a call
			// that may not call Go, is not compiled.
			panic(fmt.Errorf("%w: %v", ErrNoCallEntry, v))
		}
		c.movImm(a64CallLink, uint64(t.Entry)-uint64(c.enc.LinkEntry))
		c.a.Load(a64D, a64CallLink, c.enc.LinkEntry)
		if lkp != nil {
			c.a.Cbz(a64D, c.linkTo(lkp, t, goCall), true)
		} else {
			c.a.Cbz(a64D, noEntry(), true)
		}
		c.callSetupSite(&cs, t)
		c.calleeDepth()
		c.a.Br(a64D)
		c.a.Bind(next)
	}
	if gen {
		// As amd64's: its frame made as its link says, and register
		// code's calls (Window) alone checked so.
		if !win {
			panic(fmt.Errorf("%w: %v", ErrNoCallEntry, v))
		}
		if c.callSkip != 0 && leftOut == nil {
			// As amd64's: one the generic check did not take, Go's.
			c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallTarget))
			c.a.CmpImm(a64A, int64(genTargets+1), true)
			c.a.BCond(arm64.EQ, noEntry())
		}
		c.a.Load(a64CallLink, a64Ctx, abi.OffCallLink)
		c.a.Load(a64D, a64CallLink, c.enc.LinkEntry)
		// As amd64's: no code, Go's call, with no entry from Go of its own,
		// or the handlers' linkIn's first.
		var noEntryLabel arm64.Label
		if lkp != nil {
			noEntryLabel = c.linkTo(lkp, nil, goCall)
		} else {
			noEntryLabel = noEntry()
		}
		c.a.Cbz(a64D, noEntryLabel, true)
		c.callSetupGen(&cs)
		c.calleeDepth()
		c.a.Br(a64D)
	}
	// As amd64's: the callee returned, its result in a64RetNum.
	c.bindCont(back)
	at := c.keepDisp(v.Index)
	if c.resultDropped(v) && !site.Super {
		// As amd64's: a result nothing uses, stored nowhere.
		c.restoreSaves(v)
		return
	}
	if givesReceiver(sites) {
		// As amd64's: a base constructor's result that is not an object
		// is the receiver the call wrote in its window's register 1.
		// Every return (returnTail, returnTailTo, retPop) leaves the ended
		// window in X4.
		object := c.a.NewLabel()
		c.heapCmpTag(a64RetNum, a64B, c.enc.TagObject)
		c.a.BCond(arm64.EQ, object)
		c.a.Load(a64RetNum, arm64.Reg(4), c.enc.ValueSize)
		c.a.Bind(object)
	}
	if verifyResults && (site.Pool != 0 || site.Super) {
		// As amd64's: whichever constructor ran, the result is an object.
		object := c.a.NewLabel()
		c.heapCmpTag(a64RetNum, a64B, c.enc.TagObject)
		c.a.BCond(arm64.EQ, object)
		c.a.Word(0xD4200000) // BRK
		c.a.Bind(object)
	}
	if site.Super {
		// As amd64's: the this it binds, the context's This.
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis), a64RetNum)
	}
	c.a.Store(c.kvr(), at, a64RetNum)
	c.restoreSaves(v)
	c.setG(v, a64RetNum)
}

// a64CallSetup is amd64's amd64CallSetup: every field set before the
// first setup is emitted, a copy made only for the cold path of a callee
// with no call entry.
type a64CallSetup struct {
	_          [0]func()
	site       *ssa.CallSite
	st         *abi.CallState
	back       arm64.Label
	vs         int32
	sp         int
	calleeSlot int
	this       int
	plain      bool
	win        bool
	direct     bool
	receiver   bool
	inPlace    bool
}

// a64LinkIn is amd64's amd64LinkIn.
type a64LinkIn struct {
	_       [0]func()
	v       *ssa.Value
	site    *ssa.CallSite
	callees []uintptr
	back    arm64.Label
	gs      *abi.GoCallState
}

// linkCont is amd64's.
func (c *a64Compiler) linkCont(lk *a64LinkIn, st *abi.CallState) {
	lk.gs, _ = c.goState(goCallWord(lk.site), lk.v.Index, lk.v, nil)
	c.askSame(&lk.gs.Safepoint, &st.Safepoint)
	for i := range c.conts {
		if k := &c.conts[i]; k.cont == lk.back && k.cont != k.lazy {
			k.link = lk.gs
		}
	}
}

// linkTo is amd64's: the cold path of the native call lk.v where its
// callee has no call entry, on to the VM's linkIn with the call's
// continuation in a64A and its description in a64C, else goCall's call of
// Go; the window's address made of the stack's top, in scratch registers
// alone.
func (c *a64Compiler) linkTo(lk *a64LinkIn, t *ssa.CallSite, goCall func() arm64.Label) arm64.Label {
	l := c.a.NewLabel()
	var fl uint8
	if lk.callees != nil {
		fl = 1
	}
	c.addCold(a64Cold{
		kind:  a64ColdLinkTo,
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

// callSetupSite is amd64's callSetupSite: it keeps a64CallLink and a64D, the
// callee's entry.
func (c *a64Compiler) callSetupSite(cs *a64CallSetup, t *ssa.CallSite) {
	const calleeCtx, locals, tmp, top, high2 = arm64.Reg(3), arm64.Reg(5), arm64.Reg(6), arm64.Reg(7), arm64.Reg(8)
	if cs.win {
		c.verifyNoNewTarget(top)
		if cs.plain {
			c.a.AddImm(locals, a64Stack, int64(c.snapshotDisp()), true)
			c.checkWindow(locals, tmp, top)
		} else if !windowReady(t) {
			c.callFrame(locals, tmp)
		}
		if t.Forward {
			c.windowForward(t, locals, calleeCtx)
		} else {
			c.windowSetup(t, locals, top, high2)
			if t.FrameArgs {
				if cs.inPlace && t.Params == 2 {
					c.nextCtx(calleeCtx)
					c.movImm(top, uint64(windowArgc(t))|abi.ArgcInPlace)
					c.a.Store(calleeCtx, abi.OffArgc, top)
				} else {
					c.windowArgs(t, locals, calleeCtx, top)
				}
			}
		}
		if t.Tail {
			// As amd64's: whether its calls in tail position may give its
			// frame up, set at every call of it.
			c.nextCtx(calleeCtx)
			c.movImm(top, b2u(t.TailFrame))
			c.a.Store(calleeCtx, abi.OffTailFrame, top)
			c.a.Store(calleeCtx, abi.OffFrameThis, arm64.ZR)
		}
		if t.Pool != 0 {
			// As amd64's: a construction's receiver, the pool's last
			// object, its cell cleared, in the window's register 1 and
			// the callee's context's This, its new.target there; none
			// where its super() makes the object (Unmade).
			c.nextCtx(calleeCtx)
			c.sitePoolTop(t, top, high2, tmp)
			if t.Derived {
				// As amd64's: a derived constructor's instance, its
				// this unbound, the function whose code it is.
				c.a.Store(calleeCtx, abi.OffInstance, high2)
				c.a.Store(locals, cs.vs, high2)
				c.movImm(tmp, c.enc.Uninitialized)
				c.a.Store(calleeCtx, abi.OffThis, tmp)
				c.siteCallee(t, top)
				c.a.Store(calleeCtx, abi.OffNewTarget, top)
				if t.Parent != 0 {
					c.movImm(tmp, uint64(t.Parent))
					c.a.Store(calleeCtx, abi.OffFunction, tmp)
					c.movImm(tmp, c.enc.TagObject|uint64(uint32(t.Parent)))
					c.a.Store(locals, 0, tmp)
				} else {
					c.a.Store(calleeCtx, abi.OffFunction, top)
				}
			} else {
				c.a.Store(calleeCtx, abi.OffThis, high2)
				c.a.Store(locals, cs.vs, high2)
				if t.NewTarget {
					c.siteCallee(t, top)
					c.a.Store(calleeCtx, abi.OffNewTarget, top)
				}
				if t.Parent != 0 {
					c.movImm(tmp, c.enc.TagObject|uint64(uint32(t.Parent)))
					c.a.Store(locals, 0, tmp)
				}
			}
		}
		if t.Super {
			c.windowSuper(t, locals, calleeCtx, top, tmp)
		}
		if t.ByCode != 0 {
			c.a.Load(a64CallClosure, a64Ctx, abi.OffCallClosure)
		} else {
			c.movImm(a64CallClosure, uint64(t.Closure))
		}
		c.a.Adr(a64CallRet, cs.back)
		c.callWord()
		return
	}
	framed := false
	argc, first := t.Argc, cs.sp-t.Argc
	if t.Via != 0 {
		argc, first = argc-1, first+1
	}
	if t.Forward {
		// As amd64's: the frame's own arguments (forwardArgs).
		argc = 0
		c.callFrame(locals, tmp)
		framed = true
		if t.FrameArgs {
			c.a.MovRR(calleeCtx, a64Ctx)
		}
		c.forwardArgs(t, locals, calleeCtx)
	}
	for i := 0; i < t.Params && i < t.LocalCount && !t.Forward; i++ {
		at := int32(i) * cs.vs
		if i < argc && cs.direct {
			continue
		}
		if !framed {
			c.callFrame(locals, tmp)
			framed = true
		}
		if i < argc {
			nb, nd := c.callWordAt(cs.st, first+i)
			c.a.Load(top, nb, nd)
			c.a.Store(locals, at, top)
			continue
		}
		c.movImm(top, c.enc.Undefined)
		c.a.Store(locals, at, top)
	}
	if t.Tail || t.Pool != 0 || t.Super || t.ArrowThis || t.PlainThis || t.FrameArgs || t.Function || (t.ThisSlot >= 0 || cs.site.Method) && !cs.direct || !cs.receiver {
		c.nextCtx(calleeCtx)
	}
	if t.Function && !t.Derived && !t.Super {
		// As amd64's: its function object.
		if t.ByCode != 0 {
			c.a.Load(top, c.kvr(), c.hvo(abi.LevelCallCallee))
		} else {
			c.movImm(top, uint64(t.Callee))
		}
		c.a.Store(calleeCtx, abi.OffFunction, top)
	}
	if t.FrameArgs && !t.Forward {
		// As amd64's: all its arguments and their count.
		c.movImm(top, uint64(argc))
		c.a.Store(calleeCtx, abi.OffArgc, top)
		for i := range argc {
			at := abi.OffArgs + int32(i)*goArgSize
			nb, nd := c.callWordAt(cs.st, first+i)
			c.a.Load(top, nb, nd)
			c.a.Store(calleeCtx, at+goArgNum, top)
		}
	}
	if t.Tail {
		c.movImm(top, b2u(t.TailFrame))
		c.a.Store(calleeCtx, abi.OffTailFrame, top)
		c.a.Store(calleeCtx, abi.OffFrameThis, arm64.ZR)
	}
	if t.Pool != 0 {
		// As amd64's: the pool's last object, or none.
		c.sitePoolTop(t, top, high2, tmp)
		if t.Derived {
			// As amd64's: a derived constructor's instance, its this
			// unbound, the function whose code it is.
			c.a.Store(calleeCtx, abi.OffInstance, high2)
			c.movImm(tmp, c.enc.Uninitialized)
			c.a.Store(calleeCtx, abi.OffThis, tmp)
			c.superFunction(t, tmp)
			c.a.Store(calleeCtx, abi.OffFunction, tmp)
		} else {
			c.a.Store(calleeCtx, abi.OffThis, high2)
		}
		if t.NewTarget {
			// A construction's new.target, for its code's header.
			c.siteCallee(t, top)
			c.a.Store(calleeCtx, abi.OffNewTarget, top)
		}
	} else if t.Super {
		// As amd64's: the instance, a derived parent's to bind, new.target
		// handed on, the function whose code runs.
		c.a.Load(top, c.ownBase(abi.LevelInstanceNum), c.ownDisp(abi.LevelInstanceNum, abi.OffInstance))
		if t.Derived {
			c.a.Store(calleeCtx, abi.OffInstance, top)
			c.movImm(tmp, c.enc.Uninitialized)
			c.a.Store(calleeCtx, abi.OffThis, tmp)
		} else {
			c.a.Store(calleeCtx, abi.OffThis, top)
		}
		if t.NewTarget {
			c.a.Load(top, c.ownBase(abi.LevelNewTarget), c.ownDisp(abi.LevelNewTarget, abi.OffNewTarget))
			c.a.Store(calleeCtx, abi.OffNewTarget, top)
		}
		c.superFunction(t, top)
		c.a.Store(calleeCtx, abi.OffFunction, top)
	} else if t.ArrowThis {
		// As amd64's: the this it captured.
		c.a.Load(high2, a64Ctx, abi.OffCallThis)
		c.a.Load(top, high2, 0)
		c.a.Store(calleeCtx, abi.OffThis, top)
	} else if t.PlainThis && t.Global != 0 {
		// As amd64's: a sloppy callee's, the global object.
		c.movImm(top, c.enc.TagObject|uint64(uint32(t.Global)))
		c.a.Store(calleeCtx, abi.OffThis, top)
	} else if t.PlainThis {
		// A strict callee's: undefined.
		c.movImm(top, c.enc.Undefined)
		c.a.Store(calleeCtx, abi.OffThis, top)
	} else if (t.ThisSlot >= 0 || cs.site.Method || t.Forward) && !cs.direct {
		nb, nd := c.callWordAt(cs.st, cs.this)
		c.a.Load(top, nb, nd)
		c.a.Store(calleeCtx, abi.OffThis, top)
	} else if !cs.receiver {
		// A plain call's receiver, undefined, as the interpreter's frame
		// has it.
		c.movImm(top, c.enc.Undefined)
		c.a.Store(calleeCtx, abi.OffThis, top)
	}
	if t.ByCode != 0 {
		c.a.Load(a64CallClosure, a64Ctx, abi.OffCallClosure)
	} else {
		c.movImm(a64CallClosure, uint64(t.Closure))
	}
	c.a.Adr(a64CallRet, cs.back)
	c.callWord()
}

// callSetupGen is amd64's callSetupGen: a function none of the sites is,
// its frame made as its link says. It keeps a64CallLink and a64D, as
// callSetupSite does.
func (c *a64Compiler) callSetupGen(cs *a64CallSetup) {
	const calleeCtx, locals, tmp, top, high2 = arm64.Reg(3), arm64.Reg(5), arm64.Reg(6), arm64.Reg(7), arm64.Reg(8)
	site := cs.site
	c.callFrame(locals, tmp)
	if cs.win && site.Forward {
		// As amd64's (genWindowForward), a callee that keeps its
		// arguments given the frame's (frameArgsCopy).
		c.genWindowForward(site, locals, calleeCtx, top, tmp, high2)
		kept := c.a.NewLabel()
		c.a.Load(top, a64CallLink, c.enc.LinkFlags)
		c.a.TstImm(top, abi.LinkArgs, true)
		c.a.BCond(arm64.EQ, kept)
		c.givenArgs(site, tmp, arm64.Reg(4))
		c.frameArgsCopy(calleeCtx, tmp, arm64.Reg(4), top, high2)
		c.a.Bind(kept)
		c.a.Load(a64CallClosure, a64Ctx, abi.OffCallClosure)
		c.a.Adr(a64CallRet, cs.back)
		c.callWord()
		return
	}
	if cs.win {
		// As amd64's (genWindowSetup), a callee that keeps its
		// arguments given them from its window (windowArgsTo).
		c.genWindowSetup(site, locals, calleeCtx, top, tmp, high2)
		if genericMask(site)&abi.LinkArgs == 0 {
			kept, copyArgs := c.a.NewLabel(), c.a.NewLabel()
			c.a.Load(top, a64CallLink, c.enc.LinkFlags)
			c.a.TstImm(top, abi.LinkArgs, true)
			c.a.BCond(arm64.EQ, kept)
			c.a.Load(top, a64CallLink, c.enc.LinkParams)
			c.a.CmpImm(top, 2, true)
			c.a.BCond(arm64.NE, copyArgs)
			c.movImm(top, uint64(windowArgc(site))|abi.ArgcInPlace)
			c.a.Store(calleeCtx, abi.OffArgc, top)
			c.a.B(kept)
			c.a.Bind(copyArgs)
			c.windowArgsTo(windowArgc(site), locals, calleeCtx, top)
			c.a.Bind(kept)
		}
		c.a.Load(a64CallClosure, a64Ctx, abi.OffCallClosure)
		c.a.Adr(a64CallRet, cs.back)
		c.callWord()
		return
	}
	c.a.MovRR(calleeCtx, a64Ctx)
	notail := c.a.NewLabel()
	c.a.Load(top, a64CallLink, c.enc.LinkFlags)
	c.movImm(tmp, abi.LinkTail)
	c.a.Tst(top, tmp, true)
	c.a.BCond(arm64.EQ, notail)
	c.movImm(top, 1)
	c.a.Store(calleeCtx, abi.OffTailFrame, top)
	c.a.Store(calleeCtx, abi.OffFrameThis, arm64.ZR)
	c.a.Bind(notail)
	fill := c.a.NewLabel()
	first := cs.sp - site.Argc
	for i := 0; i < site.Argc; i++ {
		c.a.Load(top, a64CallLink, c.enc.LinkParams)
		c.a.CmpImm(top, int64(i), true)
		c.a.BCond(arm64.LS, fill)
		nb, nd := c.callWordAt(cs.st, first+i)
		c.a.Load(top, nb, nd)
		c.a.Store(locals, int32(i)*cs.vs, top)
	}
	c.a.Bind(fill)
	// Undefined in its other parameters, from the arguments on.
	loop, filled := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(a64A, uint64(site.Argc))
	c.movImm(high2, c.enc.Undefined)
	c.a.Bind(loop)
	c.a.Load(tmp, a64CallLink, c.enc.LinkParams)
	c.a.Cmp(a64A, tmp, true)
	c.a.BCond(arm64.HS, filled)
	c.a.ShiftImm(arm64.Lsl, top, a64A, c.valueShift(), true)
	c.a.Op(arm64.Add, top, top, locals, true)
	c.a.Store(top, 0, high2)
	c.a.AddImm(a64A, a64A, 1, true)
	c.a.B(loop)
	c.a.Bind(filled)
	arrow, thisDone := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(top, a64CallLink, c.enc.LinkFlags)
	c.movImm(tmp, abi.LinkArrow)
	c.a.Tst(top, tmp, true)
	c.a.BCond(arm64.NE, arrow)
	if site.Method {
		nb, nd := c.callWordAt(cs.st, cs.calleeSlot-1)
		c.a.Load(top, nb, nd)
		c.a.Store(calleeCtx, abi.OffThis, top)
	} else {
		c.movImm(top, c.enc.Undefined)
		c.a.Store(calleeCtx, abi.OffThis, top)
	}
	c.a.B(thisDone)
	// As amd64's: an arrow's this the one it captured.
	c.a.Bind(arrow)
	c.a.Load(tmp, a64Ctx, abi.OffCallThis)
	c.a.Load(top, tmp, 0)
	c.a.Store(calleeCtx, abi.OffThis, top)
	c.a.Bind(thisDone)
	c.a.Load(a64CallClosure, a64Ctx, abi.OffCallClosure)
	c.a.Adr(a64CallRet, cs.back)
	c.callWord()
}

// nextCtx is amd64's: the context the call's callee runs in, the one.
func (c *a64Compiler) nextCtx(r arm64.Reg) {
	c.a.MovRR(r, a64Ctx)
}

// frameOut is amd64's: the level's window and operands' first in the
// context where native code leaves for Go.
func (c *a64Compiler) frameOut() {
	c.a.Store(a64Ctx, abi.OffLocals, a64Locals)
	c.a.Store(a64Ctx, abi.OffStack, a64Stack)
	// As amd64's: the code's id, through the assembler's scratch (X27),
	// no register of the code's taken; the store's offset is in range.
	c.a.MovImm(arm64.Reg(27), uint64(c.f.Self))
	c.a.Store(a64Ctx, abi.OffCode, arm64.Reg(27))
}

// baseIndex is amd64's: the index of the level's window in the VM's
// stack, into r.
func (c *a64Compiler) baseIndex(r arm64.Reg) {
	c.a.Load(r, a64Ctx, abi.OffStackBase)
	c.a.Op(arm64.Sub, r, a64Locals, r, true)
	c.a.ShiftImm(arm64.Lsr, r, r, c.valueShift(), true)
}

// callWordAt locates a slot's 8-byte Value word in the call's records, which
// name it by its place, or the frame.
func (c *a64Compiler) callWordAt(st *abi.CallState, slot int) (base arm64.Reg, disp int32) {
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
	return c.slotAddr(slot, a64C)
}

// callFrame computes the callee's frame address past the stack's top.
func (c *a64Compiler) callFrame(locals, tmp arm64.Reg) {
	c.a.Load(locals, a64Ctx, abi.OffStackTop)
	c.a.Load(locals, locals, 0)
	c.a.Load(tmp, a64Ctx, abi.OffStackBase)
	c.a.AddLsl(locals, tmp, locals, c.valueShift())
}

// savePair reports two consecutive single-word register saves in reach
// of STP and LDP. The two slots keep their own safepoint descriptions.
func (c *a64Compiler) savePair(s []saved) bool {
	return len(s) >= 2 && s[0].frame == 0 && !s[0].wide && !s[0].float &&
		s[1].frame == 0 && !s[1].wide && !s[1].float && s[0].reg != s[1].reg &&
		s[1].slot == s[0].slot+1 && c.enc.ValueSize == 8 && uint32(c.spillDisp(s[0].slot)) <= 504
}

// restoreSaves is amd64's.
func (c *a64Compiler) restoreSaves(v *ssa.Value) { c.restoreSavesOf(v, true) }

// restoreSavesOf is amd64's.
func (c *a64Compiler) restoreSavesOf(v *ssa.Value, refused bool) {
	for saves := c.savesOf(v); len(saves) != 0; saves = saves[1:] {
		sv := saves[0]
		if c.savePair(saves) && (refused || !sv.cold && !saves[1].cold) {
			c.loadsSlots(sv.slot, 2)
			c.a.LoadPair(arm64.Reg(sv.reg), arm64.Reg(saves[1].reg), a64Stack, c.spillDisp(sv.slot))
			saves = saves[1:]
			continue
		}
		if sv.cold && !refused {
			continue
		}
		if sv.frame != 0 {
			base, disp := c.slotAddr(sv.frame-1, a64A)
			if sv.float {
				c.a.LoadF(arm64.FReg(sv.reg), base, disp)
			} else {
				c.a.Load(arm64.Reg(sv.reg), base, disp)
			}
			continue
		}
		switch {
		case sv.float:
			c.spillLoadF(arm64.FReg(sv.reg), sv.slot)
		case sv.wide:
			c.spillLoadWide(arm64.Reg(sv.reg), sv.slot)
		default:
			c.spillLoad(arm64.Reg(sv.reg), sv.slot)
		}
	}
}

// pushGuards checks a call of Array.prototype.push may append, as amd64's
// does. It uses A, B, C and D. For t.Argc == 1 it leaves a64D=arrPtr,
// a64B=oldLen, a64A=elemsPtr, and a64C=elemsRef for push(); otherwise it
// leaves the receiver's engine-heap Object Ref in a64C.
func (c *a64Compiler) pushGuards(t *ssa.CallSite, recv *ssa.Value, known bool, guard, room a64Guard) {
	w := c.gpr(recv, a64A)
	if !known {
		c.heapCmpTag(w, a64B, c.enc.TagObject)
		guard.jump(arm64.NE)
	}
	c.a.AndImm(a64C, w, 0xFFFFFFFF, true)
	c.refToPtr(a64D, a64C)
	if !known {
		c.a.LoadU8(a64B, a64D, c.enc.ObjectClass)
		c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
		guard.jump(arm64.NE)
	}
	c.a.LoadU8(a64B, a64D, c.enc.ObjectFlags)
	want := c.enc.FlagExtensible | c.enc.FlagLengthWritable
	c.movImm(a64A, uint64(want|c.enc.FlagSparse|c.enc.FlagShared))
	c.a.Op(arm64.And, a64B, a64B, a64A, false)
	c.a.CmpImm(a64B, int64(want), false)
	guard.jump(arm64.NE)
	c.loadProtoPlainAt(a64B, a64D)
	c.movImm(a64A, uint64(t.Protos[0].Object))
	c.a.Cmp(a64B, a64A, true)
	guard.jump(arm64.NE)
	c.noElementsDep()
	// Room for every argument, as amd64's.
	if t.Argc == 1 {
		c.a.LoadU32(a64C, a64D, c.enc.ArrElems)
		c.a.CmpImm(a64C, 0, false)
		room.jump(arm64.EQ)
		c.refToPtr(a64A, a64C)
		c.a.LoadU32(arm64.X27, a64A, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
		c.a.LoadU32(a64B, a64D, c.enc.ArrLen)
		c.a.Cmp(a64B, arm64.X27, true)
		room.jump(arm64.HS)
	} else if t.Argc > 1 {
		c.a.LoadU32(a64A, a64D, c.enc.ArrElems)
		c.a.CmpImm(a64A, 0, false)
		room.jump(arm64.EQ)
		c.refToPtr(a64A, a64A)
		c.a.LoadU32(a64A, a64A, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
		c.a.LoadU32(a64B, a64D, c.enc.ArrLen)
		c.a.AddImm(a64B, a64B, int64(t.Argc-1), true)
		c.a.Cmp(a64B, a64A, true)
		room.jump(arm64.HS)
	}
}

// noElementsDep is amd64's: the code depends on the realm's no-elements
// protector in place of checking the array's prototypes.
func (c *a64Compiler) noElementsDep() { c.noElements = true }

// popGuards checks a call of Array.prototype.pop may pop, as amd64's
// does. It uses A, B, C and D.
func (c *a64Compiler) popGuards(t *ssa.CallSite, recv *ssa.Value, known bool, guard a64Guard) {
	w := c.gpr(recv, a64A)
	if !known {
		c.heapCmpTag(w, a64B, c.enc.TagObject)
		guard.jump(arm64.NE)
	}
	c.a.AndImm(a64C, w, 0xFFFFFFFF, true)
	c.refToPtr(a64D, a64C)
	if !known {
		c.a.LoadU8(a64B, a64D, c.enc.ObjectClass)
		c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
		guard.jump(arm64.NE)
	}
	c.a.LoadU8(a64B, a64D, c.enc.ObjectFlags)
	c.movImm(a64A, uint64(c.enc.FlagLengthWritable|c.enc.FlagSparse|c.enc.FlagShared))
	c.a.Op(arm64.And, a64B, a64B, a64A, false)
	c.a.CmpImm(a64B, int64(c.enc.FlagLengthWritable), false)
	guard.jump(arm64.NE)
	c.loadProtoPlainAt(a64B, a64D)
	c.movImm(a64A, uint64(t.Protos[0].Object))
	c.a.Cmp(a64B, a64A, true)
	guard.jump(arm64.NE)
	if !c.popEmptyUsed {
		c.popEmpty, c.popEmptyUsed = c.a.NewLabel(), true
	}
	c.refToPtr(a64D, a64C)
	c.a.LoadU32(a64B, a64D, c.enc.ArrLen)
	c.a.Cbz(a64B, c.popEmpty, false)
	c.a.AddImm(a64B, a64B, -1, true)
	c.a.LoadU32(a64A, a64D, c.enc.ArrElems)
	c.refToPtr(a64A, a64A)
	c.a.AddLsl(a64A, a64A, a64B, 3)
	c.a.Load(a64B, a64A, 0)
	c.movImm(a64C, c.holeWord())
	c.a.Cmp(a64B, a64C, true)
	guard.jump(arm64.EQ)
}

// pop pops a call of Array.prototype.pop's receiver's last element, as
// amd64's does. It uses A, B, C and D.
func (c *a64Compiler) pop(v *ssa.Value) {
	c.sourceRef(v.Args[0])
	c.refToPtr(a64D, a64C)
	c.a.LoadU32(a64B, a64D, c.enc.ArrLen)
	c.a.AddImm(a64B, a64B, -1, true)
	c.a.Store32(a64D, c.enc.ArrLen, a64B)
	c.a.Store32(a64D, c.enc.ArrArrayLen, a64B)
	c.a.LoadU32(a64A, a64D, c.enc.ArrElems)
	c.refToPtr(a64A, a64A)
	c.a.Store32(a64A, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64B)
	c.a.AddLsl(a64A, a64A, a64B, 3)
	at := c.keepDisp(v.Index)
	c.a.Load(a64B, a64A, 0)
	c.a.Store(c.kvr(), at, a64B)
	c.movImm(a64C, c.enc.Undefined)
	c.a.Store(a64A, 0, a64C)
	if c.popEmptyUsed {
		end := c.a.NewLabel()
		c.a.Bind(end)
		c.addCold(a64Cold{kind: a64ColdPopEmpty, l0: c.popEmpty, l1: end, i0: int32(v.Index)})
		c.popEmptyUsed = false
	}
	c.setG(v, a64B)
}

// push appends a call of Array.prototype.push's arguments, as amd64's
// does. It uses A, B, C, D, F0, F1 and F2.
func (c *a64Compiler) push(v *ssa.Value) {
	recv, xs := v.Args[0], v.Args[2:]
	at := c.keepDisp(v.Index)
	dropped := c.resultDropped(v)
	haveRecv := len(v.Calls()) == 1
	if len(xs) == 0 {
		if !dropped {
			if !haveRecv {
				c.sourceRef(recv)
			}
			c.refToPtr(a64D, a64C)
			c.a.LoadU32(a64B, a64D, c.enc.ArrLen)
			c.a.Scvtf(a64F0, a64B, true)
			c.a.FMovFromF(a64A, a64F0)
			c.a.Store(c.kvr(), at, a64A)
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
		if !haveRecv {
			c.sourceRef(recv)
		}
		c.refToPtr(a64C, a64C)
		c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
		c.a.AddImm(a64A, a64B, int64(len(xs)), true)
		c.a.Store32(a64C, c.enc.ArrLen, a64A)
		c.a.Store32(a64C, c.enc.ArrArrayLen, a64A)
		c.a.LoadU32(a64C, a64C, c.enc.ArrElems)
		if anyRef {
			c.a.AddImm(a64D, a64C, -int64(c.enc.ValueArrayHdrSize/8), true)
			c.a.Store(a64Ctx, abi.OffNumberTemps, a64D)
			c.a.Store(a64Ctx, abi.OffNumberTemps+8, a64B)
			c.a.Store(a64Ctx, abi.OffNumberTemps+16, a64A)
		} else if !dropped {
			c.a.Store(a64Ctx, abi.OffNumberTemps+16, a64A)
		}
		c.refToPtr(a64C, a64C)
		c.a.Store32(a64C, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64A)
		c.a.AddLsl(a64C, a64C, a64B, 3)
		c.a.Store(a64Ctx, abi.OffNumberTemps+24, a64C)
		for k, x := range xs {
			var w arm64.Reg
			if remat(x) && !c.held(x, v) {
				c.materialize(x, a64A)
				w = a64A
			} else {
				w = c.gpr(x, a64A)
			}
			c.a.Load(a64C, a64Ctx, abi.OffNumberTemps+24)
			c.a.Store(a64C, int32(k)*8, w)
			if c.plainStore(x) {
				c.checkPlain(x, w)
			}
		}
		if !dropped {
			c.a.Load(a64A, a64Ctx, abi.OffNumberTemps+16)
			c.a.Scvtf(a64F0, a64A, true)
			c.a.FMovFromF(a64A, a64F0)
			c.a.Store(c.kvr(), at, a64A)
		}
		if anyRef {
			c.a.Load(a64A, a64Ctx, abi.OffNumberTemps)
			c.heapElemRangeBarrier(a64A, abi.OffNumberTemps+8, abi.OffNumberTemps+16)
		}
		return
	}
	if len(xs) == 1 && haveRecv && !(remat(xs[0]) && !c.held(xs[0], v)) {
		// pushGuards left a64D=arrPtr, a64B=oldLen, a64A=elemsPtr, a64C=elemsRef.
		x := xs[0]
		noPtr := c.plainStore(x)
		if !noPtr {
			c.a.FMovToF(a64F1, a64C) // save elemsRef
		}
		c.a.AddImm(a64C, a64B, 1, true)
		c.a.Store32(a64D, c.enc.ArrLen, a64C)
		c.a.Store32(a64D, c.enc.ArrArrayLen, a64C)
		c.a.Store32(a64A, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64C)
		if !dropped {
			c.a.Scvtf(a64F0, a64C, true)
		}
		c.a.AddLsl(a64C, a64A, a64B, 3)
		w := c.gpr(x, a64D)
		c.a.Store(a64C, 0, w)
		if !dropped {
			c.a.FMovFromF(a64A, a64F0)
			c.a.Store(c.kvr(), at, a64A)
		}
		if noPtr {
			c.checkPlain(x, w)
		} else {
			if w != a64D {
				c.a.MovRR(a64D, w)
			}
			c.a.FMovFromF(a64A, a64F1)
			c.a.AddImm(a64A, a64A, -int64(c.enc.ValueArrayHdrSize/8), true)
			c.a.MovRR(a64C, a64B)
			c.heapElemBarrier(a64A, a64C, a64D)
		}
		return
	}
	for k, x := range xs {
		var w arm64.Reg
		if remat(x) && !c.held(x, v) {
			c.materialize(x, a64A)
			w = a64A
		} else {
			w = c.gpr(x, a64A)
		}
		c.a.MovRR(a64D, w)
		c.sourceRef(recv)
		noPtr := c.plainStore(x)
		c.refToPtr(a64C, a64C)
		c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
		c.a.AddImm(a64A, a64B, 1, true)
		c.a.Store32(a64C, c.enc.ArrLen, a64A)
		c.a.Store32(a64C, c.enc.ArrArrayLen, a64A)
		c.a.LoadU32(a64C, a64C, c.enc.ArrElems)
		if !noPtr {
			c.a.FMovToF(a64F1, a64C) // save elemsRef
		}
		c.refToPtr(a64C, a64C)
		c.a.Store32(a64C, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64A)
		c.a.AddLsl(a64C, a64C, a64B, 3)
		c.a.Store(a64C, 0, a64D)
		last := k == len(xs)-1
		if last && !dropped {
			c.a.Scvtf(a64F0, a64A, true)
			c.a.FMovFromF(a64A, a64F0)
			c.a.Store(c.kvr(), at, a64A)
		}
		if noPtr {
			c.checkPlain(x, a64D)
		} else {
			c.a.FMovFromF(a64A, a64F1)
			c.a.AddImm(a64A, a64A, -int64(c.enc.ValueArrayHdrSize/8), true)
			c.a.MovRR(a64C, a64B)
			c.heapElemBarrier(a64A, a64C, a64D)
		}
	}
}

// forwardArgs is amd64's: a forwarding call's arguments, the frame's own,
// to the callee's frame at locals and, where it reads them past its
// parameters, to its context. It uses x4, x6, x7, x8, a64A and a64C (keeping
// a64CallLink/a64B intact).
func (c *a64Compiler) forwardArgs(t *ssa.CallSite, locals, calleeCtx arm64.Reg) {
	const stride, n, w, x = arm64.Reg(4), arm64.Reg(6), arm64.Reg(7), arm64.Reg(8)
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
			c.a.CmpImm(n, int64(i), true)
			c.a.BCond(arm64.LS, undef)
			c.a.Load(w, a64A, 0)
			c.a.Store(locals, at, w)
			c.a.Op(arm64.Add, a64A, a64A, stride, true)
			c.a.B(next)
		}
		c.a.Bind(undef)
		c.movImm(w, c.enc.Undefined)
		c.a.Store(locals, at, w)
		c.a.Bind(next)
	}
}

// genericViaCallee is amd64's: the callee in C the realm's call, and G,
// the call's receiver, a reference, left in C for genericCheck; anything
// else goes to miss. It uses A and B.
func (c *a64Compiler) genericViaCallee(v *ssa.Value, site *ssa.CallSite, miss arm64.Label) {
	c.movImm(a64B, uint64(site.Via))
	c.a.Cmp(a64C, a64B, true)
	c.a.BCond(arm64.NE, miss)
	recv := v.Args[0]
	w := c.gpr(recv, a64A)
	c.heapExtractRef(a64C, w, a64B, c.enc.TagObject, miss)
}

func (c *a64Compiler) viaGuards(t *ssa.CallSite, recv *ssa.Value, guard a64Guard) {
	w := c.gpr(recv, a64A)
	c.heapCmpTag(w, a64B, c.enc.TagObject)
	guard.jump(arm64.NE)
	c.a.AndImm(a64C, w, 0xFFFFFFFF, true)
	c.movImm(a64B, uint64(t.Callee))
	c.a.Cmp(a64C, a64B, true)
	guard.jump(arm64.NE)
}

// lengthGuards checks a `new Array(n)` can take its array from its pool,
// as amd64's does: n, x, an integer in [0, the pool's Room], past
// abi.PoolSmallRoom more than half of it, or up to abi.PoolRoomLimit once
// Go has filled the pool again with arrays of n's room. It uses A, B, C,
// F0 and F1.
func (c *a64Compiler) lengthGuards(t *ssa.CallSite, x *ssa.Value, guard a64Guard) {
	var w arm64.Reg
	if remat(x) {
		c.materialize(x, a64A)
		w = a64A
	} else {
		w = c.gpr(x, a64A)
	}
	if !c.scalar(x) {
		c.movImm(a64B, abi.NumberLimit)
		c.a.Cmp(w, a64B, true)
		guard.jump(arm64.HS)
	}
	c.a.FMovToF(a64F0, w)
	c.a.Fcvtzs(a64A, a64F0)
	c.a.Scvtf(a64F1, a64A, true)
	c.a.FCmp(a64F1, a64F0)
	guard.jump(arm64.NE)
	c.movImm(a64B, uint64(t.Pool))
	c.a.Load(a64C, a64B, abi.OffPoolRoom)
	c.a.Cmp(a64A, a64C, true)
	fits, past := c.a.NewLabel(), c.a.NewLabel()
	c.a.BCond(arm64.HI, past)
	// Within its room: any n of a small room, else one of its class, more
	// than half of it, as amd64's.
	c.a.CmpImm(a64C, abi.PoolSmallRoom, true)
	c.a.BCond(arm64.LS, fits)
	c.a.ShiftImm(arm64.Lsr, a64C, a64C, 1, true)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.HI, fits)
	v, top := c.callV, c.callTop
	var grow arm64.Label
	if v == nil {
		// No call to make again: Go makes it.
		guard.jump(arm64.LS)
	} else {
		grow = c.a.NewLabel()
		c.a.B(grow)
	}
	c.a.Bind(past)
	// Past its room: a negative n, unsigned, is past every room. Past
	// what any pool's arrays have room for, as amd64's: Go's.
	c.a.CmpImm(a64A, abi.PoolRoomLimit, true)
	if done := c.allocDone; done != 0 {
		big, op, v := c.a.NewLabel(), goOpWord(&ssa.CallSite{Go: ssa.GoCall, Argc: t.Argc, New: true}), c.callV
		c.a.BCond(arm64.HI, big)
		c.addColdFunc(func() {
			c.a.Bind(big)
			c.goCallOp(v, op, true)
			c.a.B(done)
		})
	} else {
		guard.jump(arm64.HI)
	}
	if v == nil {
		// No call to make again: Go makes it. n is at most the limit, as
		// the flags still say.
		guard.jump(arm64.LS)
	} else {
		c.a.B(grow)
		pool := t.Pool
		stub := c.stubLabel(v.State, exitKind(v.Aux))
		c.addColdFunc(func() {
			c.a.Bind(grow)
			c.a.AddImm(a64A, a64A, 1, true)
			c.a.Store(a64B, abi.OffPoolWant, a64A)
			c.movImm(a64A, uint64(pool))
			c.storeGoArgPtr(0, a64A)
			c.callGo(v, uint64(ssa.GoRefill), 0)
			c.a.Load(a64B, a64Ctx, abi.OffGoStatus)
			c.a.Cbnz(a64B, stub, true)
			c.a.B(top)
		})
	}
	c.a.Bind(fits)
}

// allocLength makes the length of `new Array(n)`'s array, call v's
// result, n, as amd64's does. It uses A, B, C and F0.
func (c *a64Compiler) allocLength(v, x *ssa.Value) {
	var w arm64.Reg
	if remat(x) {
		c.materialize(x, a64A)
		w = a64A
	} else {
		w = c.gpr(x, a64A)
	}
	c.a.FMovToF(a64F0, w)
	c.a.Fcvtzs(a64B, a64F0)
	c.a.Load(a64C, c.kvr(), c.keepDisp(v.Index))
	c.refToPtr(a64C, a64C)
	c.a.Store32(a64C, c.enc.ArrLen, a64B)
	c.a.Store32(a64C, c.enc.ArrArrayLen, a64B)
	noElems := c.a.NewLabel()
	c.a.LoadU32(a64A, a64C, c.enc.ArrElems)
	c.a.Cbz(a64A, noElems, false)
	c.refToPtr(a64A, a64A)
	c.a.Store32(a64A, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64B)
	c.a.Bind(noElems)
}

// sitePoolTop is amd64's: the receiver of construction t into obj, the last
// object of its pool, its cell cleared, or undefined. It uses top and tmp.
func (c *a64Compiler) sitePoolTop(t *ssa.CallSite, top, obj, tmp arm64.Reg) {
	if t.Unmade {
		c.movImm(obj, c.enc.Undefined)
		return
	}
	c.sitePool(t, tmp)
	c.a.Load(top, tmp, abi.OffPoolCount)
	c.a.AddImm(top, top, -1, true)
	c.a.Store(tmp, abi.OffPoolCount, top)
	c.a.ShiftImm(arm64.Lsl, top, top, 2, true)
	c.a.Op(arm64.Add, top, top, tmp, true)
	c.a.LoadU32(obj, top, abi.OffPoolRefs)
	c.a.Store32(top, abi.OffPoolRefs, arm64.ZR)
	c.movImm(tmp, c.enc.TagObject)
	c.a.Op(arm64.Orr, obj, obj, tmp, true)
}

// constructRoot is amd64's: the pool in the context's CallPool, its next
// object given the layout of the function met. It uses A, B, C, D and X27.
func (c *a64Compiler) constructRoot(t *ssa.CallSite, guard a64Guard) {
	failLbl, _ := guard.label()
	c.a.Load(a64D, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.refToPtr(a64D, a64D)
	c.heapObjPropsLen(a64B, a64D, a64A)
	c.a.CmpImm(a64B, int64(t.ProtoIndex), true)
	guard.jump(arm64.LS)
	c.a.LoadU32(a64B, a64D, c.enc.HeaderAux32)
	c.heapShapePtr(a64B, a64B, a64A, failLbl)
	c.a.Load(a64B, a64B, c.enc.ShapeKeys)
	c.a.LoadU32(a64B, a64B, int32(t.ProtoIndex)*c.enc.KeySize+c.enc.PropertyKey)
	c.movImm(a64A, uint64(t.ProtoKey))
	c.a.Cmp(a64B, a64A, false)
	guard.jump(arm64.NE)
	c.heapObjPropsPtr(a64B, a64D)
	c.a.Load(a64B, a64B, int32(t.ProtoIndex)*c.enc.ValueSize)
	c.a.Load(a64C, a64D, c.enc.FuncExtern)
	c.a.Load(a64C, a64C, c.enc.ExternSlotData+8)
	c.a.Load(a64C, a64C, c.enc.FuncCtorRoot)
	c.a.CmpImm(a64C, 0, true)
	guard.jump(arm64.EQ)
	c.a.LoadU32(a64A, a64C, c.enc.ShapeProto)
	c.movImm(a64D, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64A, a64A, a64D, true)
	c.a.Cmp(a64A, a64B, true)
	guard.jump(arm64.NE)
	c.a.LoadU8(a64B, a64C, c.enc.ShapePoolRoom)
	c.movImm(a64A, uint64(t.Rooms))
	c.a.AddLsl(a64A, a64A, a64B, 3)
	c.a.Load(a64A, a64A, 0)
	c.a.CmpImm(a64A, 0, true)
	guard.jump(arm64.EQ)
	c.a.Store(a64Ctx, abi.OffCallPool, a64A)
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	if c.callV != nil {
		c.refillOnEmpty(0, c.stubLabel(c.callV.State, exitKind(c.callV.Aux)))
	} else {
		c.a.CmpImm(a64B, 0, true)
		guard.jump(arm64.EQ)
	}
	c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
	c.a.AddLsl(a64A, a64A, a64B, 2)
	c.a.LoadU32(a64A, a64A, abi.OffPoolRefs-4)
	if verifyPools {
		// As amd64's.
		held := c.a.NewLabel()
		c.a.Cbnz(a64A, held, true)
		c.a.Word(0xD4200000) // BRK
		c.a.Bind(held)
	}
	c.refToPtr(a64A, a64A)
	c.a.Store32(a64A, c.enc.HeaderAux32, a64C)
	c.heapLayoutBarrier(false)
}

// sitePool is amd64's.
func (c *a64Compiler) sitePool(t *ssa.CallSite, dst arm64.Reg) {
	if t.ByCode != 0 {
		c.a.Load(dst, a64Ctx, abi.OffCallPool)
		return
	}
	c.movImm(dst, uint64(t.Pool))
}

// constructGuards checks a construction can take its receiver from its
// pool, as amd64's does; the function's Ref is in C. It uses A, B, C and D.
func (c *a64Compiler) constructGuards(t *ssa.CallSite, guard a64Guard) {
	if t.Unmade {
		return
	}
	if t.ByCode != 0 {
		c.constructRoot(t, guard)
		return
	}
	c.movImm(a64A, uint64(t.Pool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	if c.callV != nil {
		c.refillOnEmpty(t.Pool, c.stubLabel(c.callV.State, exitKind(c.callV.Aux)))
	} else {
		c.a.CmpImm(a64B, 0, true)
		guard.jump(arm64.EQ)
	}
	if t.Alloc {
		return
	}
	failLbl, _ := guard.label()
	c.refToPtr(a64D, a64C)
	known := c.a.NewLabel()
	if t.ProtoShape != 0 {
		c.a.LoadU32(a64B, a64D, c.enc.HeaderAux32)
		c.movImm(a64A, uint64(t.ProtoShape))
		c.a.Cmp(a64B, a64A, false)
		c.a.BCond(arm64.EQ, known)
	}
	c.heapObjPropsLen(a64B, a64D, a64A)
	c.a.CmpImm(a64B, int64(t.ProtoIndex), true)
	guard.jump(arm64.LS)
	c.a.LoadU32(a64B, a64D, c.enc.HeaderAux32)
	c.heapShapePtr(a64B, a64B, a64A, failLbl)
	c.a.Load(a64B, a64B, c.enc.ShapeKeys)
	c.a.LoadU32(a64B, a64B, int32(t.ProtoIndex)*c.enc.KeySize+c.enc.PropertyKey)
	c.movImm(a64A, uint64(t.ProtoKey))
	c.a.Cmp(a64B, a64A, false)
	guard.jump(arm64.NE)
	c.a.Bind(known)
	c.heapObjPropsPtr(a64B, a64D)
	c.a.Load(a64B, a64B, int32(t.ProtoIndex)*c.enc.ValueSize)
	c.movImm(a64A, uint64(t.Pool))
	c.a.LoadU32(a64C, a64A, abi.OffPoolProtoRef)
	c.movImm(a64D, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64C, a64C, a64D, true)
	c.a.Cmp(a64B, a64C, true)
	guard.jump(arm64.NE)
}

// directOperand writes a call's operand x at disp from base -- the callee's
// frame or this context -- as amd64's does. It uses A.
func (c *a64Compiler) directOperand(v, x *ssa.Value, base arm64.Reg, disp int32) {
	var w arm64.Reg
	if remat(x) && !c.held(x, v) {
		c.materialize(x, a64A)
		w = a64A
	} else {
		w = c.gpr(x, a64A)
	}
	c.a.Store(base, disp, w)
}

// windowSuper is amd64's: register code's super(...), its callee's window
// at locals given the function whose code runs and the instance, its
// context, ctx, what a super()'s has. It uses a and b.
func (c *a64Compiler) windowSuper(t *ssa.CallSite, locals, ctx, a, b arm64.Reg) {
	vs := int32(c.enc.ValueSize)
	c.a.MovRR(ctx, a64Ctx)
	c.a.Load(a, c.ownBase(abi.LevelInstanceNum), c.ownDisp(abi.LevelInstanceNum, abi.OffInstance))
	c.a.Store(locals, vs, a)
	if t.Derived {
		c.a.Store(ctx, abi.OffInstance, a)
		c.movImm(b, c.enc.Uninitialized)
		c.a.Store(ctx, abi.OffThis, b)
	} else {
		c.a.Store(ctx, abi.OffThis, a)
	}
	c.superFunction(t, b)
	c.movImm(a, c.enc.TagObject)
	c.a.Op(arm64.Orr, a, a, b, true)
	c.a.Store(locals, 0, a)
	c.a.Store(ctx, abi.OffFunction, b)
	if t.NewTarget {
		c.a.Load(a, c.ownBase(abi.LevelNewTarget), c.ownDisp(abi.LevelNewTarget, abi.OffNewTarget))
		c.a.Store(ctx, abi.OffNewTarget, a)
	}
}

// loadOwnArgc is amd64's: the current level's argument count into dst.
func (c *a64Compiler) loadOwnArgc(dst arm64.Reg) {
	if c.header[abi.LevelArgc] >= 0 {
		c.a.Load(dst, c.kvr(), c.hvo(abi.LevelArgc))
		return
	}
	c.a.Load(dst, a64Ctx, abi.OffIn)
	c.a.Load(dst, dst, abi.OffInRootArgc)
}

// ownArgs is amd64's: the count in n, where the arguments start in A, and
// the element stride in stride (8 for native callee arg area, goArgSize=16 for
// Go-entered InWords.RootArgs). Keeps a64CallLink (a64B) intact.
func (c *a64Compiler) ownArgs(n, stride arm64.Reg) {
	if c.header[abi.LevelArgc] < 0 {
		c.a.Load(a64A, a64Ctx, abi.OffIn)
		c.a.Load(n, a64A, abi.OffInRootArgc)
		c.a.AddImm(a64A, a64A, int64(abi.OffInRootArgs), true)
		c.movImm(stride, uint64(goArgSize))
		return
	}
	entered, have := c.a.NewLabel(), c.a.NewLabel()
	c.calledNatively(n)
	c.a.BCond(arm64.NE, entered)
	c.a.Load(n, c.kvr(), c.hvo(abi.LevelArgc))
	c.a.AddImm(a64A, a64Locals, int64(c.callRegs())*int64(c.enc.ValueSize), true)
	c.movImm(stride, uint64(c.enc.ValueSize))
	c.a.B(have)
	c.a.Bind(entered)
	c.a.Load(a64A, a64Ctx, abi.OffIn)
	c.a.Load(n, a64A, abi.OffInRootArgc)
	c.a.AddImm(a64A, a64A, int64(abi.OffInRootArgs), true)
	c.movImm(stride, uint64(goArgSize))
	c.a.Bind(have)
}

// frameArgsCopy is amd64's: the frame's arguments its context holds, n of
// them, and their count, to the callee's context, calleeCtx. Expects base in
// a64A and element stride in stride (from ownArgs). It uses w, x, a64A and a64C.
func (c *a64Compiler) frameArgsCopy(calleeCtx, n, stride, w, x arm64.Reg) {
	c.a.Store(calleeCtx, abi.OffArgc, n)
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.AddImm(a64C, calleeCtx, int64(abi.OffArgs), true)
	c.a.MovRR(w, n)
	c.a.Bind(loop)
	c.a.Cbz(w, done, true)
	c.a.Load(x, a64A, 0)
	c.a.Store(a64C, goArgNum, x)
	c.a.Op(arm64.Add, a64A, a64A, stride, true)
	c.a.AddImm(a64C, a64C, int64(goArgSize), true)
	c.a.AddImm(w, w, -1, true)
	c.a.B(loop)
	c.a.Bind(done)
}

// windowForward is amd64's: register code's f.apply(x, arguments), its
// callee's parameters the frame's arguments. It uses registers 6 to 8,
// a64A and a64C.
func (c *a64Compiler) windowForward(t *ssa.CallSite, locals, ctx arm64.Reg) {
	vs := int32(c.enc.ValueSize)
	c.a.MovRR(ctx, a64Ctx)
	c.a.AddImm(locals, locals, int64(2*vs), true)
	param := *t
	param.Params, param.LocalCount = t.Params-2, t.LocalCount-2
	c.forwardArgs(&param, locals, ctx)
	c.a.AddImm(locals, locals, int64(-2*vs), true)
	if t.ArrowThis {
		a, b := arm64.Reg(7), arm64.Reg(8)
		c.a.Load(b, a64Ctx, abi.OffCallThis)
		c.a.Load(a, b, 0)
		c.a.Store(locals, vs, a)
	}
}

// windowArgs is amd64's: a register callee that keeps its arguments
// given them in its context, ctx, from its window at locals. It uses a.
func (c *a64Compiler) windowArgs(t *ssa.CallSite, locals, ctx, a arm64.Reg) {
	c.nextCtx(ctx)
	c.windowArgsTo(windowArgc(t), locals, ctx, a)
}

// windowArgsTo is amd64's: windowArgs of argc arguments, the callee's
// context in ctx already.
func (c *a64Compiler) windowArgsTo(argc int, locals, ctx, a arm64.Reg) {
	vs := int32(c.enc.ValueSize)
	c.movImm(a, uint64(argc))
	c.a.Store(ctx, abi.OffArgc, a)
	for i := range argc {
		at := abi.OffArgs + int32(i)*goArgSize
		c.a.Load(a, locals, int32(2+i)*vs)
		c.a.Store(ctx, at+goArgNum, a)
	}
}

// genWindowSetup is amd64's: a generic call's of register code, its
// callee's window at locals, its link in a64CallLink, a window past the
// callee's parameters raising the high water out of line. It leaves the
// callee's context in ctx; it uses a, b and u.
func (c *a64Compiler) genWindowSetup(site *ssa.CallSite, locals, ctx, a, b, u arm64.Reg) {
	vs := int32(c.enc.ValueSize)
	loop, filled, past := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	n := 2 + windowArgc(site)
	c.movImm(a64A, uint64(n))
	// Undefined in u before the check: past it, a plain call's receiver is
	// written of it; the cold path uses a, which is read again past it.
	c.movImm(u, c.enc.Undefined)
	if n > 2 {
		c.a.Load(b, a64CallLink, c.enc.LinkParams)
		c.a.Cmp(a64A, b, true)
		c.a.BCond(arm64.HI, past)
		c.addCold(a64Cold{kind: a64ColdWindowHighWater, l0: past, l1: filled, i0: int32(n), i1: int32(a), op: uint64(locals), r: b})
	}
	c.a.Bind(loop)
	c.a.Load(b, a64CallLink, c.enc.LinkParams)
	c.a.Cmp(a64A, b, true)
	c.a.BCond(arm64.HS, filled)
	c.a.ShiftImm(arm64.Lsl, a, a64A, c.valueShift(), true)
	c.a.Op(arm64.Add, a, a, locals, true)
	c.a.Store(a, 0, u)
	c.a.AddImm(a64A, a64A, 1, true)
	c.a.B(loop)
	c.a.Bind(filled)
	notail := c.a.NewLabel()
	c.nextCtx(ctx)
	c.a.Load(a, a64CallLink, c.enc.LinkFlags)
	c.movImm(b, abi.LinkTail)
	c.a.Tst(a, b, true)
	c.a.BCond(arm64.EQ, notail)
	c.movImm(a, 1)
	c.a.Store(ctx, abi.OffTailFrame, a)
	c.a.Store(ctx, abi.OffFrameThis, arm64.ZR)
	c.a.Bind(notail)
	arrow, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(a, a64CallLink, c.enc.LinkFlags)
	c.movImm(b, abi.LinkArrow)
	c.a.Tst(a, b, true)
	c.a.BCond(arm64.NE, arrow)
	if !site.Method {
		c.a.Store(locals, vs, u)
	}
	c.a.B(done)
	c.a.Bind(arrow)
	c.a.Load(b, a64Ctx, abi.OffCallThis)
	c.a.Load(a, b, 0)
	c.a.Store(locals, vs, a)
	c.a.Bind(done)
}

// genWindowForward is amd64's: a generic call's f.apply(x, arguments), its
// parameters the frame's arguments, read from its context's Args, as its
// link says. It leaves the callee's context in ctx; it uses a, b, u and
// a64A.
func (c *a64Compiler) genWindowForward(site *ssa.CallSite, locals, ctx, a, b, u arm64.Reg) {
	vs := int32(c.enc.ValueSize)
	loop, undef, next, filled := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	// As amd64's: the arguments where they are (givenArgs, A walking
	// them, X4 the stride), ctx counting those left, b the parameters
	// left, a the window's, u the words.
	const stride = arm64.Reg(4)
	c.givenArgs(site, ctx, stride)
	c.a.Load(b, a64CallLink, c.enc.LinkParams)
	c.a.AddImm(b, b, -2, true)
	c.a.AddImm(a, locals, int64(2*vs), true)
	c.a.Bind(loop)
	c.a.CmpImm(b, 0, true)
	c.a.BCond(arm64.LE, filled)
	c.a.Cbz(ctx, undef, true)
	c.a.Load(u, a64A, 0)
	c.a.Store(a, 0, u)
	c.a.Op(arm64.Add, a64A, a64A, stride, true)
	c.a.AddImm(ctx, ctx, -1, true)
	c.a.B(next)
	c.a.Bind(undef)
	c.movImm(u, c.enc.Undefined)
	c.a.Store(a, 0, u)
	c.a.Bind(next)
	c.a.AddImm(a, a, int64(vs), true)
	c.a.AddImm(b, b, -1, true)
	c.a.B(loop)
	c.a.Bind(filled)
	notail := c.a.NewLabel()
	c.nextCtx(ctx)
	c.a.Load(a, a64CallLink, c.enc.LinkFlags)
	c.movImm(b, abi.LinkTail)
	c.a.Tst(a, b, true)
	c.a.BCond(arm64.EQ, notail)
	c.movImm(a, 1)
	c.a.Store(ctx, abi.OffTailFrame, a)
	c.a.Store(ctx, abi.OffFrameThis, arm64.ZR)
	c.a.Bind(notail)
	done := c.a.NewLabel()
	c.a.Load(a, a64CallLink, c.enc.LinkFlags)
	c.movImm(b, abi.LinkArrow)
	c.a.Tst(a, b, true)
	c.a.BCond(arm64.EQ, done)
	c.a.Load(b, a64Ctx, abi.OffCallThis)
	c.a.Load(a, b, 0)
	c.a.Store(locals, vs, a)
	c.a.Bind(done)
}

// windowSetup is amd64's: what register code's native call of t
// (ssa.CallSite's Window) gives its callee's window, at locals, besides
// the operands the call wrote there -- undefined in its parameters past
// the arguments, and a plain call's receiver: an arrow's captured this,
// the global object or undefined. It uses a and b.
func (c *a64Compiler) windowSetup(t *ssa.CallSite, locals, a, b arm64.Reg) {
	vs := int32(c.enc.ValueSize)
	if n := windowArgc(t); 2+n < t.Params && 2+n < t.LocalCount {
		c.movImm(a, c.enc.Undefined)
	}
	for i := 2 + windowArgc(t); i < t.Params && i < t.LocalCount; i++ {
		c.a.Store(locals, int32(i)*vs, a)
	}
	switch {
	case t.Pool != 0 || t.Super:
		// As amd64's: a construction's or super()'s receiver is written by callSetupSite / windowSuper.
	case t.ArrowThis:
		c.a.Load(b, a64Ctx, abi.OffCallThis)
		c.a.Load(a, b, 0)
		c.a.Store(locals, vs, a)
	case t.Method:
	case t.Global != 0:
		c.movImm(a, c.enc.TagObject|uint64(uint32(t.Global)))
		c.a.Store(locals, vs, a)
	default:
		c.movImm(a, c.enc.Undefined)
		c.a.Store(locals, vs, a)
	}
}

// sameBits is amd64's: to guard unless v's operand is the value at the
// address its Const says.
func (c *a64Compiler) sameBits(v *ssa.Value, guard a64Guard) {
	x := v.Args[0]
	var w arm64.Reg
	if remat(x) {
		c.materialize(x, a64A)
		w = a64A
	} else {
		w = c.gpr(x, a64A)
	}
	c.movImm(a64C, v.Const.Bits)
	c.a.Load(a64B, a64C, 0)
	c.a.Cmp(w, a64B, true)
	guard.jump(arm64.NE)
}

// goCall calls Go, as amd64's does.
func (c *a64Compiler) goCall(v *ssa.Value, site *ssa.CallSite, guard a64Guard) {
	if k, replace, ok := numberParts(site, len(v.Args), c.enc); ok && c.numberAt != v {
		// As amd64's: an operand's string where it is an int32.
		c.numberCall(v, site, guard, k, replace)
		return
	}
	if stringAdds(site, len(v.Args), c.enc) && c.numberAt != v {
		// As amd64's: a short string's sum natively.
		c.stringAddCall(v, site, guard)
		return
	}
	if numbersAdd(site, v.Args, c.enc) && c.numberAt != v {
		c.addCall(v, site, guard)
		return
	}
	if (site.Copies != 0 || site.DefineNext || site.ArrayIter != 0 || site.Append) && len(v.Args) == 2 && c.enc.ShapeNext != 0 {
		// As amd64's: an object spread by the layouts where the VM has
		// made one so, a literal's field along its shape's first
		// transition, an array spread by its elements, an element
		// appended, any other Go's.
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
		c.a.B(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if restMakes(site, len(v.Args), c.enc) {
		// As amd64's: an object pattern's rest by its source's layout.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		for i, x := range v.Args {
			c.goArg(v, abi.OffGoArgs+int32(i)*int32(unsafe.Sizeof(abi.GoArg{})), x)
		}
		c.restMake(v, site, slow)
		c.a.B(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if site.Go == ssa.GoKeyedWrite && len(v.Args) == 3 {
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.keyedStore(v, slow)
		c.a.B(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if argReads(site, c.f, c.enc) {
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.argRead(v, site, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if keyedReads(site, len(v.Args), c.f, c.enc) {
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.keyedRead(v, slow)
		c.a.B(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if site.Go == ssa.GoHas && site.Argc == 0 && len(v.Args) == 2 {
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.keyedHas(v, slow)
		c.a.B(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if lengthWrites(site, len(v.Args), c.enc) {
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.lengthWrite(v, slow)
		c.a.B(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if genForOfs(v, c.enc) {
		// As amd64's: a for...of's cursor over a generator from the
		// generator's room (genForOf); any other Go makes.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.genForOf(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if genMakes(v, c.enc) {
		// As amd64's: a call of a generator function native code
		// makes from its pool (genMake); any other Go makes.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.genMake(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if genNexts(v, c.enc) {
		// As amd64's: a call of a generator's next resumed natively
		// (genNext); any other Go makes.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.genNext(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if site.StepResult && len(site.Results) != 0 && c.enc.IterState != 0 {
		// As amd64's: a loop's step's answer native code reads itself.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.stepResult(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if forInStarts(site, len(v.Args), c.enc) {
		// As amd64's: a for...in's cursor taken from the runtime's last.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.forInStart(v, slow, join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if site.Step && c.enc.IterState != 0 {
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.iterStep(v, slow)
		c.a.B(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if site.Go == ssa.GoClosure && site.Deep {
		// As amd64's: natively from its pool, or else the call's exit.
		stub := c.stubLabel(v.State, exitKind(v.Aux))
		if site.Pool == 0 {
			c.a.B(stub)
			return
		}
		c.closureTake(v, site, stub)
		return
	}
	if site.Go == ssa.GoClosure && site.Pool != 0 {
		// As amd64's: natively from its pool where it can be, by Go
		// otherwise.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.closureTake(v, site, slow)
		c.a.B(join)
		c.a.Bind(slow)
		c.movImm(a64A, uint64(site.Pool))
		c.storeGoArgPtr(0, a64A)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		return
	}
	if frameMades(site, c.f, c.enc) {
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.frameMade(v, site, slow)
		c.a.B(join)
		c.a.Bind(slow)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		return
	}
	if site.Go == ssa.GoCells && site.Pool != 0 {
		// As amd64's: natively from the function's pool where it can be,
		// by Go otherwise.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.cellsTake(v, site, slow)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		c.a.B(join)
		c.a.Bind(slow)
		c.movImm(a64A, uint64(site.Pool))
		c.storeGoArgPtr(0, a64A)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		return
	}
	if site.Go == ssa.GoClose && site.Pool != 0 {
		// As amd64's: natively from the function's pool of cells where it
		// can be, by Go otherwise; nothing in a native call's frame of code
		// whose cells go back to their pool.
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		if c.f.CellsBack && !c.f.CellsKept {
			c.calledNatively(a64A)
			c.a.BCond(arm64.EQ, join)
		}
		c.cellsClose(v, site, slow)
		c.a.B(join)
		c.a.Bind(slow)
		c.movImm(a64A, uint64(site.Pool))
		c.storeGoArgPtr(0, a64A)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(join)
		return
	}
	if site.Go == ssa.GoClose && !c.f.Cells {
		// As amd64's: only while closures have captured the frame's locals,
		// in code whose captured locals are in its frame.
		skip := c.a.NewLabel()
		c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelOpen))
		c.a.Cbz(a64A, skip, true)
		c.goCallOp(v, goOpWord(site), false)
		c.a.Bind(skip)
		return
	}
	if site.Big && c.enc.BigFast != 0 {
		// As amd64's: through the VM's routine for BigInts.
		c.goCallBig = true
		defer func() { c.goCallBig = false }()
	}
	if createMakes(v, c.enc) {
		// As amd64's: Object.create's object from its pool (createMake).
		slow, join := c.a.NewLabel(), c.a.NewLabel()
		c.createMake(v, slow, join)
		c.a.Bind(slow)
		c.leafCall(v, site)
		c.a.Bind(join)
		c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
		c.setG(v, a64A)
		return
	}
	if leafFast(site, c.enc) {
		c.leafCall(v, site)
		return
	}
	if goWindowSite(v, site) {
		// As amd64's: a built-in's call its site learned, its operands to
		// the callee's window.
		c.goCallWindow(v, goOpWord(site), false, site.Builtin)
		return
	}
	c.goCallOp(v, goOpWord(site), false)
}

// createMake is amd64's: the argument an object, the pool's prototype, the
// pool not empty, its next object the result; anything else to slow, the
// leaf's call. It uses every scratch register.
func (c *a64Compiler) createMake(v *ssa.Value, slow, done arm64.Label) {
	site := v.Calls()[0]
	x := v.Args[len(v.Args)-1]
	fail := a64GuardLabel(c, slow)
	w := c.gpr(x, a64A)
	c.heapExtractRef(a64C, w, a64B, c.enc.TagObject, slow)
	c.movImm(a64A, uint64(site.Pool))
	c.a.LoadU32(a64B, a64A, abi.OffPoolProtoRef)
	c.a.Cmp(a64C, a64B, false)
	fail.jump(arm64.NE)
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.Cbz(a64B, slow, true)
	c.poolTakeLoaded(v, site)
	c.a.B(done)
}

// leafCall is amd64's: the description's address in C, where to come back
// in A, the result's word back in B.
func (c *a64Compiler) leafCall(v *ssa.Value, site *ssa.CallSite) {
	st, _ := c.goState(goOpWord(site), v.Index, v, nil)
	c.leafCallOf(v, st, v.Args, c.leafTarget(site))
}

// pushGrow is amd64's: a push with no room for its values, push's leaf.
func (c *a64Compiler) pushGrow(v *ssa.Value, site *ssa.CallSite) {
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

// leafCallOf is amd64's: leafCall of st's leaf, its operands ops.
func (c *a64Compiler) leafCallOf(v *ssa.Value, st *abi.GoCallState, ops []*ssa.Value, target uint64) {
	c.frameOut()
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
			c.spillStoreF(sv.slot, arm64.FReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, arm64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, arm64.Reg(sv.reg))
		}
	}
	back, fail := c.a.NewLabel(), c.a.NewLabel()
	left := c.goLeave()
	c.movImm(a64C, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Adr(a64A, back)
	c.comesBack(&st.Safepoint, back)
	c.movImm(a64B, target)
	c.a.Br(a64B)
	c.a.Bind(back)
	c.leafRestore(v, false)
	// As amd64's: the result, in B, kept before the charge.
	c.setG(v, a64B)
	c.goBack(left)
	stub := c.realStub(c.stubLabel(v.State, exitKind(v.Aux)))
	c.goFails = append(c.goFails, a64GoFail{st, back, fail})
	c.c2Want(false, false)
	c.addCold(a64Cold{kind: a64ColdLeafFail, l0: fail, l1: stub, v: v})
}

// leafRestore is amd64's: after leaf call v, the frame's registers and
// what v saved read back, on the refusal's way where refused.
func (c *a64Compiler) leafRestore(v *ssa.Value, refused bool) {
	c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
	c.a.Load(a64Stack, a64Ctx, abi.OffStack)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	c.restoreSavesOf(v, refused)
}

// storeCells makes the block in r the level's cells, nothing holding them
// yet: LevelCellsKept cleared, LevelCells stored in the mmap stack frame,
// and LevelCellsKeep rooted in the Go-heap Context with the Go write barrier
// so Go's GC keeps the *upvalue backing array alive while the frame runs.
// Uses a64A, a64B, a64C.
func (c *a64Compiler) storeCells(r arm64.Reg) {
	if r != a64C {
		c.a.MovRR(a64C, r)
	}
	c.a.Store(c.kvr(), c.hvo(abi.LevelCellsKept), arm64.ZR)
	c.a.Store(c.kvr(), c.hvo(abi.LevelCells), a64C)
	c.a.AddImm(a64A, a64Ctx, int64(abi.OffLevelCellsKeep), true)
	c.storeByFlag()
}

// cellsTake is amd64's: an entry's cells from the function's pool, where the
// context is a native call's. Each pool entry is a Go *upvalue slice header
// pointer of engine-heap CellHeader Refs (uint32). It uses A, B, C, D and F0.
func (c *a64Compiler) cellsTake(v *ssa.Value, site *ssa.CallSite, slow arm64.Label) {
	top := c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.calledNatively(a64A)
	c.a.BCond(arm64.NE, slow)
	c.movImm(a64A, uint64(site.Pool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.Cbz(a64B, empty, true)
	c.a.AddImm(a64B, a64B, -1, true)
	c.a.Store(a64A, abi.OffPoolCount, a64B)
	c.a.ShiftImm(arm64.Lsl, a64B, a64B, 3, true)
	c.a.Op(arm64.Add, a64B, a64B, a64A, true)
	c.a.Load(a64C, a64B, abi.OffPoolObjects)
	// Publish cells block in LevelCells before clearing pool slot so Go's GC
	// keeps the *upvalue backing array alive across the pool-slot clear.
	c.storeCells(a64C)
	// Recompute pool.Objects[pool.Count] after storeCells: storeByFlag may
	// call Go's write barrier and clobber scratch FP registers.
	c.movImm(a64A, uint64(site.Pool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.ShiftImm(arm64.Lsl, a64B, a64B, 3, true)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.AddImm(a64A, a64A, int64(abi.OffPoolObjects), true)
	c.movImm(a64C, 0)
	c.storeByFlag()
	vs := c.enc.ValueSize
	undefined := func(x int32) bool { return x&1 == 0 || c.capturedPastParams(x>>1) }
	c.a.Load(a64D, c.kvr(), c.hvo(abi.LevelCells))
	c.movImm(a64B, c.enc.Undefined)
	for k, x := range site.Captures {
		if undefined(x) {
			c.a.LoadU32(a64C, a64D, int32(k)*4)
			c.refToPtr(a64A, a64C)
			c.a.Store(a64A, c.enc.CellValue, a64B)
		}
	}
	for k, x := range site.Captures {
		if undefined(x) {
			continue
		}
		c.a.Load(a64B, c.kvr(), c.hvo(abi.LevelCells))
		c.a.LoadU32(a64D, a64B, int32(k)*4)
		c.refToPtr(a64A, a64D)
		c.a.Load(a64B, a64Locals, (x>>1)*vs)
		c.a.Store(a64A, c.enc.CellValue, a64B)
		c.heapObjBarrier(a64D, a64B)
	}
}

// cellsClose is amd64's: a scope's end, each local from Argc on given its
// block's cell, holding what the old one holds, which is closed. It uses
// A, B, C, D, F0 and F1.
func (c *a64Compiler) cellsClose(v *ssa.Value, site *ssa.CallSite, slow arm64.Label) {
	top := c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.movImm(a64A, uint64(site.Pool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.Cbz(a64B, empty, true)
	c.a.AddImm(a64B, a64B, -1, true)
	c.a.Store(a64A, abi.OffPoolCount, a64B)
	c.a.ShiftImm(arm64.Lsl, a64B, a64B, 3, true)
	c.a.Op(arm64.Add, a64B, a64B, a64A, true)
	c.a.Load(a64C, a64B, abi.OffPoolObjects)
	// Keep the taken Go *upvalue block rooted in GoArgs[1].Ref across barriers.
	block := abi.OffGoArgs + goArgSize + goArgRef
	c.a.AddImm(a64A, a64Ctx, int64(block), true)
	c.storeByFlag()
	// Recompute pool.Objects[pool.Count] after storeByFlag.
	c.movImm(a64A, uint64(site.Pool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.ShiftImm(arm64.Lsl, a64B, a64B, 3, true)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.AddImm(a64A, a64A, int64(abi.OffPoolObjects), true)
	c.movImm(a64C, 0)
	c.storeByFlag()
	for k := range site.Captures {
		if !site.ClosesCell(k) {
			continue
		}
		// Load oldCellRef = cells[k] and read its current value through Aux32.
		c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCells))
		c.a.LoadU32(a64D, a64A, int32(k)*4)
		c.refToPtr(a64A, a64D)
		c.a.LoadU32(a64B, a64A, c.enc.HeaderAux32)
		c.refToPtr(a64B, a64B)
		c.a.Load(a64B, a64B, 0)
		// Close old cell: Value = val, Aux32 = oldCellRef + CellValue/8, Aux16 = 0.
		c.a.Store(a64A, c.enc.CellValue, a64B)
		c.a.AddImm(a64C, a64D, int64(c.enc.CellValue/8), false)
		c.a.Store32(a64A, c.enc.HeaderAux32, a64C)
		c.a.Store16(a64A, c.enc.HeaderAux16, arm64.ZR)
		c.heapObjBarrier(a64D, a64B)
		// Reload val from oldCell.Value (still at cells[k]) after barrier,
		// then populate newCellRef = newCells[k] and replace cells[k].
		c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCells))
		c.a.LoadU32(a64B, a64A, int32(k)*4)
		c.refToPtr(a64B, a64B)
		c.a.Load(a64B, a64B, c.enc.CellValue)
		c.a.Load(a64C, a64Ctx, block)
		c.a.LoadU32(a64D, a64C, int32(k)*4)
		c.refToPtr(a64C, a64D)
		c.a.Store(a64C, c.enc.CellValue, a64B)
		c.a.Store32(a64A, int32(k)*4, a64D)
		c.heapObjBarrier(a64D, a64B)
	}
	c.a.AddImm(a64A, a64Ctx, int64(block), true)
	c.movImm(a64C, 0)
	c.storeByFlag()
}

// closureTake is amd64's: a closure taken from its pool, its captured
// bindings' cells and an arrow's this written. It uses A, B and C.
func (c *a64Compiler) closureTake(v *ssa.Value, site *ssa.CallSite, slow arm64.Label) {
	if c.f.CellsKept && capturesCells(site) {
		c.movImm(a64A, 1)
		c.a.Store(c.kvr(), c.hvo(abi.LevelCellsKept), a64A)
	}
	top := c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.movImm(a64A, uint64(site.Pool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.Cbz(a64B, empty, true)
	c.poolTakeLoaded(v, site)
	// a64C holds the Function Object Ref taken from the pool. If the pooled
	// function survived a minor GC and became old, writing young upvalue cell
	// Refs or lexThis into it requires the StickyImmix object barrier.
	if len(site.Captures) > 0 || site.LexThis {
		logged := c.a.NewLabel()
		c.refToPtr(a64A, a64C)
		c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
		c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
		c.a.BCond(arm64.NE, logged)
		c.a.FMovToF(a64F0, a64C)
		c.heapRememberObj()
		c.a.FMovFromF(a64C, a64F0)
		c.a.Bind(logged)
	}
	c.refToPtr(a64B, a64C)
	for k, x := range site.Captures {
		base := c.hvo(abi.LevelUpvalues)
		if x&1 != 0 {
			base = c.hvo(abi.LevelCells)
		}
		c.a.Load(a64A, c.kvr(), base)
		c.a.LoadU32(a64A, a64A, (x>>1)*4)
		c.a.Store32(a64B, c.enc.FuncCaptures+int32(k)*4, a64A)
	}
	if site.LexThis {
		base, at := c.lexThisAt(site)
		c.a.Load(a64A, base, at)
		c.a.Store(a64B, site.LexThisAt, a64A)
	}
}

// lexThisAt is amd64's: the frame's register 1 for register code's
// (ssa.CallSite's LexThisReg), or the context's This.
func (c *a64Compiler) lexThisAt(site *ssa.CallSite) (arm64.Reg, int32) {
	if site.LexThisReg {
		return a64Locals, c.enc.ValueSize
	}
	return c.lvr(), c.lvo(abi.OffThis)
}

// genStep is iterStep's step of a cursor over a generator of one of the
// functions the step has met (ssa.CallSite's Gens), its state in D, by a
// native call of its code at its generator entry (genCall); anything else
// to notGen (not the realm's next) or slow (Go's step). It uses A, B, C, D.
func (c *a64Compiler) genStep(v *ssa.Value, notGen, slow, done arm64.Label) {
	site := v.Calls()[0]
	fail := a64GuardLabel(c, slow)
	c.a.Load(a64B, a64D, c.enc.IterNext)
	c.movImm(a64C, c.enc.TagObject|uint64(uint32(site.GenNext)))
	c.a.Cmp(a64B, a64C, true)
	c.a.BCond(arm64.NE, notGen)
	c.a.Load(a64A, a64D, c.enc.IterIter)
	c.heapExtractRef(a64C, a64A, a64B, c.enc.TagObject, slow)
	c.objectPart(a64B, a64C, a64A, c.enc.ClassGenerator, 0, fail)
	c.a.LoadU8(a64C, a64B, c.enc.GenState)
	c.a.CmpImm(a64C, int64(c.enc.GenSuspendedYield), false)
	fail.jump(arm64.HI)
	c.a.LoadU8(a64C, a64B, c.enc.GenDelegating)
	c.a.Cbnz(a64C, slow, false)
	c.a.Load(a64C, a64B, c.enc.GenRare)
	c.a.Cbnz(a64C, slow, true)
	// The generator's frame's depth, as amd64's.
	c.depthPast(int64(abi.GenFrames+c.callSkip), abi.OffBoundsDepthLimit, a64C, a64A)
	fail.jump(arm64.HS)
	// The generator and the cursor, where the generator's code reads them
	// (genEntry).
	c.a.MovRR(a64C, a64Ctx)
	c.a.Store(a64C, abi.OffGenObject, a64B)
	c.a.Store(a64C, abi.OffGenCursor, a64D)
	// A loop sends undefined.
	c.movImm(a64A, c.enc.Undefined)
	c.a.Store(a64C, abi.OffGenSent+goArgNum, a64A)
	c.a.Load(a64D, a64B, c.enc.GenClosure)
	for _, t := range site.Gens {
		next := c.a.NewLabel()
		c.a.Load(a64C, a64D, c.enc.ClosureFn)
		c.movImm(a64A, uint64(t.Fn))
		c.a.Cmp(a64C, a64A, true)
		c.a.BCond(arm64.NE, next)
		// Its environment, its template's, and its realm.
		c.sameEnvRealm(a64D, a64C, a64A, t.Env, t.Realm, fail)
		c.genCall(v, t, slow, done)
		c.a.Bind(next)
	}
	c.a.B(slow)
}

// genCall is amd64's, the generator's closure in D: the call of the
// generator's code at its generator entry, its state described, what is
// live saved; its result to the step's keep cell, or, at its miss, Go's
// step.
func (c *a64Compiler) genCall(v *ssa.Value, t ssa.GenStep, slow, done arm64.Label) {
	site := v.Calls()[0]
	c.movImm(a64C, uint64(t.Entry))
	c.a.Load(a64C, a64C, 0)
	c.a.Cbz(a64C, slow, true)
	c.a.Store(a64Ctx, abi.OffGenEntry, a64C)
	c.a.Store(a64Ctx, abi.OffCallClosure, a64D)
	st, recs := c.callState(v, v.State, 0, 0, 0, -1)
	c.callRecords(v, recs)
	c.movImm(a64A, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Store(a64Ctx, abi.OffCallState, a64A)
	saves := c.savesOf(v)
	for _, sv := range saves {
		switch {
		case sv.float:
			c.spillStoreF(sv.slot, arm64.FReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, arm64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, arm64.Reg(sv.reg))
		}
	}
	// As amd64's: the cursor's word, where a register holds it, for the
	// miss.
	x, kept := v.Args[0], -1
	if l := c.locAt(x); !c.isLazy(x) && l.reg >= 0 {
		kept = l.reg
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgNum, arm64.Reg(kept))
	}
	restore := func() {
		for _, sv := range saves {
			switch {
			case sv.float:
				c.spillLoadF(arm64.FReg(sv.reg), sv.slot)
			case sv.wide:
				c.spillLoadWide(arm64.Reg(sv.reg), sv.slot)
			default:
				c.spillLoad(arm64.Reg(sv.reg), sv.slot)
			}
		}
	}
	back, miss := c.a.NewLabel(), c.a.NewLabel()
	c.resumeUsed = true
	c.a.Adr(a64CallRet, c.tailReturn(v, st, back))
	c.a.Load(a64CallClosure, a64Ctx, abi.OffCallClosure)
	c.movImm(a64CallLink, uint64(t.Entry)-uint64(c.enc.LinkGen))
	c.a.Adr(arm64.Reg(10), miss)
	c.a.Load(a64D, a64Ctx, abi.OffGenEntry)
	c.genDepth()
	c.a.Br(a64D)
	// The generator returned, or Go finished it: its 8-byte Value in a64RetNum.
	c.bindCont(back)
	if site.Fill {
		value := c.a.NewLabel()
		c.movImm(a64B, c.enc.Uninitialized)
		c.a.Cmp(a64RetNum, a64B, true)
		c.a.BCond(arm64.NE, value)
		c.movImm(a64RetNum, c.enc.Undefined)
		c.a.Bind(value)
	}
	at := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), at, a64RetNum)
	restore()
	c.a.B(done)
	// Its code could not resume it: Go steps it, from the registers as
	// they were.
	c.a.Bind(miss)
	restore()
	if kept >= 0 {
		c.a.Load(arm64.Reg(kept), a64Ctx, abi.OffGoArgs+goArgNum)
	}
	c.a.B(slow)
}

// genForOf is amd64's: a for...of's cursor over a generator, the one in its
// room. It uses A, B, C, D and F0.
func (c *a64Compiler) genForOf(v *ssa.Value, slow, done arm64.Label) {
	site := v.Calls()[0]
	fail := a64GuardLabel(c, slow)
	w := c.gpr(v.Args[0], a64A)
	c.heapExtractRef(a64D, w, a64C, c.enc.TagObject, slow)
	c.a.FMovToF(a64F0, a64D) // save genObjRef
	c.objectPart(a64B, a64D, a64A, c.enc.ClassGenerator, 0, fail)
	c.a.LoadU8(a64A, a64B, c.enc.GenRoom)
	c.a.Cbz(a64A, slow, false)
	c.refToPtr(a64B, a64D)
	c.heapObjPropsLen(a64A, a64B, a64C)
	c.a.Cbnz(a64A, slow, false)
	c.loadProtoPlain(a64C, a64D)
	c.a.Cbz(a64C, slow, false)
	c.refToPtr(a64B, a64C)
	c.a.LoadU8(a64A, a64B, c.enc.ObjectClass)
	c.a.CmpImm(a64A, int64(c.enc.ClassObject), false)
	fail.jump(arm64.NE)
	c.heapObjPropsLen(a64A, a64B, a64D)
	c.a.Cbnz(a64A, slow, false)
	c.loadProtoPlain(a64C, a64C)
	c.a.Cbz(a64C, slow, false)
	c.movImm(a64A, uint64(site.GenIter))
	c.a.LoadU32(a64B, a64A, c.enc.GenIterFrom)
	c.a.Cmp(a64C, a64B, false)
	fail.jump(arm64.NE)
	c.a.Load(a64C, a64A, c.enc.GenIterCell)
	c.a.Cbz(a64C, slow, true)
	c.a.LoadU8(a64C, a64C, 0)
	c.a.Cbz(a64C, slow, false)
	for _, k := range [...]struct {
		obj, idx int32
		want     uintptr
	}{{c.enc.GenIterNextObj, c.enc.GenIterNextIdx, site.GenNext}, {c.enc.GenIterIterObj, c.enc.GenIterIterIdx, site.GenIterFn}} {
		c.movImm(a64A, uint64(site.GenIter))
		c.a.LoadU32(a64C, a64A, k.obj)
		c.a.Cbz(a64C, slow, false)
		c.a.LoadU32(a64A, a64A, k.idx)
		c.refToPtr(a64C, a64C)
		c.heapObjPropsLen(a64B, a64C, a64D)
		c.a.Cmp(a64A, a64B, true)
		fail.jump(arm64.HS)
		c.heapObjPropsPtr(a64B, a64C)
		c.a.AddLsl(a64B, a64B, a64A, 3)
		c.a.Load(a64B, a64B, 0)
		c.movImm(a64A, c.enc.TagObject|uint64(uint32(k.want)))
		c.a.Cmp(a64B, a64A, true)
		fail.jump(arm64.NE)
	}
	c.a.FMovFromF(a64D, a64F0) // genObjRef
	c.heapExoticData(a64B, a64D)
	c.a.AddImm(a64C, a64B, int64(c.enc.GenRoomCursor), true)
	c.a.LoadU32(a64A, a64C, 0) // blk.cur.obj Ref
	c.a.Cbz(a64A, slow, false)
	c.a.Store8(a64B, c.enc.GenRoom, arm64.ZR)
	st := c.enc.IterState
	c.movImm(a64B, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64D, a64D, a64B, true)
	c.a.Store(a64C, st+c.enc.IterIter, a64D)
	c.movImm(a64D, c.enc.TagObject|uint64(uint32(site.GenNext)))
	c.a.Store(a64C, st+c.enc.IterNext, a64D)
	// Ensure curObj is logged if old before holding a young genObjRef.
	c.a.MovRR(a64C, a64A)
	c.a.FMovToF(a64F0, a64C) // save curObjRef
	curLogged := c.a.NewLabel()
	c.refToPtr(a64A, a64C)
	c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, curLogged)
	c.heapRememberObj()
	c.a.Bind(curLogged)
	c.a.FMovFromF(a64C, a64F0)
	c.movImm(a64A, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64C, a64C, a64A, true)
	c.a.Store(c.kvr(), c.keepDisp(v.Index), a64C)
	c.a.B(done)
}

// genMake is amd64's: a call of a generator function, the pool's next
// generator, the receiver and the arguments written to it. It uses A, B,
// C, D and F2, which holds the generator Ref while the arguments are read:
// not F1, which gpr loads a spilled number into to box it (materialize).
func (c *a64Compiler) genMake(v *ssa.Value, slow, done arm64.Label) {
	site := v.Calls()[0]
	fail := a64GuardLabel(c, slow)
	at := 0
	if site.Method {
		at = 1
	}
	callee := v.Args[at]
	w := c.gpr(callee, a64A)
	c.heapExtractRef(a64B, w, a64C, c.enc.TagObject, slow)
	c.movImm(a64C, uint64(uint32(site.GenMake)))
	c.a.Cmp(a64B, a64C, false)
	fail.jump(arm64.NE)
	// As amd64's: its prototype the pool's, a generator in the pool.
	c.refToPtr(a64D, a64B)
	c.heapObjPropsLen(a64A, a64D, a64C)
	c.a.CmpImm(a64A, int64(site.ProtoIndex), true)
	fail.jump(arm64.LS)
	c.a.LoadU32(a64A, a64D, c.enc.HeaderAux32)
	c.heapShapePtr(a64A, a64A, a64C, slow)
	c.a.Load(a64A, a64A, c.enc.ShapeKeys)
	c.a.LoadU32(a64A, a64A, int32(site.ProtoIndex)*c.enc.KeySize+c.enc.PropertyKey)
	c.movImm(a64C, uint64(site.ProtoKey))
	c.a.Cmp(a64A, a64C, false)
	fail.jump(arm64.NE)
	c.heapObjPropsPtr(a64A, a64D)
	c.a.Load(a64C, a64A, int32(site.ProtoIndex)*c.enc.ValueSize)
	c.movImm(a64A, uint64(site.Pool))
	c.a.LoadU32(a64B, a64A, abi.OffPoolProtoRef)
	c.movImm(a64D, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64B, a64B, a64D, true)
	c.a.Cmp(a64C, a64B, true)
	fail.jump(arm64.NE)
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.Cbz(a64B, slow, true)
	c.poolPop()
	c.heapExoticData(a64D, a64C)
	c.a.FMovToF(a64F2, a64D) // save genPtr
	needBarrier := false
	put := func(x *ssa.Value, off int32, vals bool) {
		plain := c.plainStore(x)
		if !plain {
			needBarrier = true
		}
		r := c.gpr(x, a64A)
		c.a.FMovFromF(a64D, a64F2)
		if vals {
			c.a.Load(a64D, a64D, c.enc.GenVals)
		}
		c.a.Store(a64D, off, r)
		if plain {
			c.checkPlain(x, r)
		}
	}
	genMakeArgs(v, c.enc, put)
	// Ensure genObjRef is logged if old (from pool) after writing any ref arg.
	c.a.FMovFromF(a64D, a64F2)
	c.a.LoadU32(a64C, a64D, 0)
	if needBarrier {
		genLogged := c.a.NewLabel()
		c.refToPtr(a64A, a64C)
		c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
		c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
		c.a.BCond(arm64.NE, genLogged)
		c.heapRememberObj()
		c.a.FMovFromF(a64D, a64F2)
		c.a.LoadU32(a64C, a64D, 0)
		c.a.Bind(genLogged)
	}
	c.movImm(a64A, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64C, a64C, a64A, true)
	c.a.Store(c.kvr(), c.keepDisp(v.Index), a64C)
	c.a.B(done)
}

// genNext is amd64's: a call of the realm's generators' next on a generator
// of one of the functions the call has met, by a native call of its code
// (genNextCall); anything else to slow, Go's. The value sent in waits in F0
// for the checks: not F1, which gpr loads a spilled number into to box it.
func (c *a64Compiler) genNext(v *ssa.Value, slow, done arm64.Label) {
	site := v.Calls()[0]
	fail := a64GuardLabel(c, slow)
	recv, callee := v.Args[0], v.Args[1]
	if site.Argc == 1 {
		c.a.FMovToF(a64F0, c.gpr(v.Args[2], a64A))
	}
	// The function called, the realm's next.
	w := c.gpr(callee, a64A)
	c.movImm(a64C, c.enc.TagObject|uint64(uint32(site.GenNext)))
	c.a.Cmp(w, a64C, true)
	fail.jump(arm64.NE)
	// The receiver, a generator.
	rw := c.gpr(recv, a64A)
	c.heapExtractRef(a64B, rw, a64C, c.enc.TagObject, slow)
	c.objectPart(a64B, a64B, a64C, c.enc.ClassGenerator, 0, fail)
	c.a.LoadU8(a64C, a64B, c.enc.GenState)
	c.a.CmpImm(a64C, int64(c.enc.GenSuspendedYield), false)
	fail.jump(arm64.HI)
	c.a.LoadU8(a64C, a64B, c.enc.GenDelegating)
	c.a.Cbnz(a64C, slow, false)
	c.a.Load(a64C, a64B, c.enc.GenRare)
	c.a.Cbnz(a64C, slow, true)
	// The generator's frame's depth, as amd64's.
	c.depthPast(int64(abi.GenFrames+c.callSkip), abi.OffBoundsDepthLimit, a64C, a64A)
	fail.jump(arm64.HS)
	// The generator, no cursor and the value sent in, where the
	// generator's code reads them (genEntry).
	c.a.MovRR(a64C, a64Ctx)
	c.a.Store(a64C, abi.OffGenObject, a64B)
	c.a.Store(a64C, abi.OffGenCursor, arm64.ZR)
	if site.Argc == 1 {
		c.a.FMovFromF(a64A, a64F0)
		c.a.Store(a64C, abi.OffGenSent+goArgNum, a64A)
	} else {
		c.movImm(a64A, c.enc.Undefined)
		c.a.Store(a64C, abi.OffGenSent+goArgNum, a64A)
	}
	c.a.Load(a64D, a64B, c.enc.GenClosure)
	for _, t := range site.Gens {
		next := c.a.NewLabel()
		c.a.Load(a64C, a64D, c.enc.ClosureFn)
		c.movImm(a64A, uint64(t.Fn))
		c.a.Cmp(a64C, a64A, true)
		c.a.BCond(arm64.NE, next)
		// Its environment, its template's, and its realm.
		c.sameEnvRealm(a64D, a64C, a64A, t.Env, t.Realm, fail)
		c.genNextCall(v, t, slow, done)
		c.a.Bind(next)
	}
	c.a.B(slow)
}

// genNextCall is amd64's, the generator's closure in D: the call of the
// generator's code at its generator entry, its state described, what is
// live saved; at its return, the call's result made -- the object Go made,
// or { value, done } from the pool, or by Go (ssa.GoIterResult) if the pool
// is empty -- or, at its miss, Go's call.
func (c *a64Compiler) genNextCall(v *ssa.Value, t ssa.GenStep, slow, done arm64.Label) {
	site := v.Calls()[0]
	vs := int32(c.enc.ValueSize)
	c.movImm(a64C, uint64(t.Entry))
	c.a.Load(a64C, a64C, 0)
	c.a.Cbz(a64C, slow, true)
	c.a.Store(a64Ctx, abi.OffGenEntry, a64C)
	c.a.Store(a64Ctx, abi.OffCallClosure, a64D)
	st, recs := c.callState(v, v.State, 0, 0, 0, -1)
	c.callRecords(v, recs)
	c.movImm(a64A, uint64(uintptr(unsafe.Pointer(st))))
	c.a.Store(a64Ctx, abi.OffCallState, a64A)
	saves := c.savesOf(v)
	for _, sv := range saves {
		switch {
		case sv.float:
			c.spillStoreF(sv.slot, arm64.FReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, arm64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, arm64.Reg(sv.reg))
		}
	}
	restore := func() {
		for _, sv := range saves {
			switch {
			case sv.float:
				c.spillLoadF(arm64.FReg(sv.reg), sv.slot)
			case sv.wide:
				c.spillLoadWide(arm64.Reg(sv.reg), sv.slot)
			default:
				c.spillLoad(arm64.Reg(sv.reg), sv.slot)
			}
		}
	}
	back, miss := c.a.NewLabel(), c.a.NewLabel()
	c.resumeUsed = true
	c.a.Adr(a64CallRet, c.tailReturn(v, st, back))
	c.a.Load(a64CallClosure, a64Ctx, abi.OffCallClosure)
	c.movImm(a64CallLink, uint64(t.Entry)-uint64(c.enc.LinkGen))
	c.a.Adr(arm64.Reg(10), miss)
	c.a.Load(a64D, a64Ctx, abi.OffGenEntry)
	c.genDepth()
	c.a.Br(a64D)
	// The generator returned, or Go finished it: its 8-byte Value to the
	// call's keep cell first.
	c.bindCont(back)
	at := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), at, a64RetNum)
	restore()
	// The object Go made, the context's generator 1; or done, 0, or not.
	c.a.Load(a64A, a64Ctx, abi.OffGenObject)
	c.a.CmpImm(a64A, 1, true)
	c.a.BCond(arm64.EQ, done)
	word := c.a.NewLabel()
	c.movImm(a64C, c.enc.False)
	c.a.Cbnz(a64A, word, true)
	c.movImm(a64C, c.enc.True)
	c.a.Bind(word)
	c.a.FMovToF(a64F1, a64C)
	// Take the pool's next { value, done } result object, or Go's if empty.
	goMake := c.a.NewLabel()
	c.movImm(a64A, uint64(site.Pool))
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.Cbz(a64B, goMake, true)
	c.poolPop()
	c.a.FMovToF(a64F0, a64C) // save resObjRef
	c.refToPtr(a64A, a64C)
	c.heapObjPropsPtr(a64A, a64A)
	c.a.Load(a64D, c.kvr(), at)
	c.a.Store(a64A, 0, a64D)
	c.a.FMovFromF(a64B, a64F1)
	c.a.Store(a64A, vs, a64B)
	c.heapObjBarrier(a64C, a64D)
	c.a.FMovFromF(a64C, a64F0)
	c.movImm(a64A, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64C, a64C, a64A, true)
	c.a.Store(c.kvr(), at, a64C)
	c.a.B(done)
	c.addColdFunc(func() {
		// Go makes the object, of the value the keep cell holds, and
		// fills the pool again if it ran out.
		c.a.Bind(goMake)
		c.a.Load(a64A, c.kvr(), at)
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgNum, a64A)
		c.a.FMovFromF(a64A, a64F1)
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgSize+goArgNum, a64A)
		c.movImm(a64A, uint64(site.Pool))
		c.storeGoArgPtr(2, a64A)
		c.callGo(v, uint64(ssa.GoIterResult), v.Index)
		c.a.B(done)
	})
	// Its code could not resume it: Go makes the call, from the registers
	// as they were.
	c.a.Bind(miss)
	restore()
	c.a.B(slow)
}

// stepResult is a loop's step's answer read natively, as amd64's. It uses
// A, B, C and D.
func (c *a64Compiler) stepResult(v *ssa.Value, slow, join arm64.Label) {
	cur, res := v.Args[0], v.Args[1]
	vs := int32(c.enc.ValueSize)
	keep := c.keepDisp(v.Index)
	w := c.gpr(res, a64A)
	c.heapExtractRef(a64B, w, a64C, c.enc.TagObject, slow)
	c.refToPtr(a64B, a64B)
	done, store := c.a.NewLabel(), c.a.NewLabel()
	layouts := v.Calls()[0].Results
	for i, l := range layouts {
		last, other := i == len(layouts)-1, slow
		if !last {
			other = c.a.NewLabel()
		}
		c.heapShapeCmp(a64B, l.Shape, a64C, a64D, other)
		c.heapObjPropsPtr(a64D, a64B)
		c.a.Load(a64C, a64D, int32(l.DoneAt)*vs)
		value := c.a.NewLabel()
		if l.ValueAt >= 0 {
			c.movImm(a64B, c.enc.False)
			c.a.Cmp(a64C, a64B, true)
			c.a.BCond(arm64.EQ, value)
		}
		c.movImm(a64B, c.enc.True)
		c.a.Cmp(a64C, a64B, true)
		c.a.BCond(arm64.NE, slow)
		c.a.B(done)
		if l.ValueAt >= 0 {
			c.a.Bind(value)
			c.a.Load(a64A, a64D, int32(l.ValueAt)*vs)
			if !last {
				c.a.B(store)
			}
		}
		if !last {
			c.a.Bind(other)
		}
	}
	c.a.Bind(store)
	c.a.Store(c.kvr(), keep, a64A)
	c.a.B(join)
	// Done: no value, the cursor's state done.
	c.a.Bind(done)
	c.a.AndImm(a64B, c.gpr(cur, a64A), 0xFFFFFFFF, true)
	c.heapExoticData(a64B, a64B)
	c.movImm(a64C, 1)
	c.a.Store8(a64B, c.enc.IterState+c.enc.IterDone, a64C)
	none := c.enc.Uninitialized
	if v.Calls()[0].Fill {
		none = c.enc.Undefined
	}
	c.movImm(a64A, none)
	c.a.Store(c.kvr(), keep, a64A)
	c.a.B(join)
}

// iterStep is amd64's: a loop's step over an array, made in place. It
// uses A, B, C and D, F0 and F1, and no other.
func (c *a64Compiler) iterStep(v *ssa.Value, slow arm64.Label) {
	x := v.Args[0]
	if len(v.Args) == 2 {
		// Found before the loop (ssa's CursorState).
		if p := c.gpr(v.Args[1], a64D); p != a64D {
			c.a.MovRR(a64D, p)
		}
	} else if forInCursor(x, c.enc) {
		// A for...in's own, whose step is made in the code's way.
		done := c.a.NewLabel()
		c.forInState(a64D, c.gpr(x, a64A), a64GuardLabel(c, slow))
		c.a.LoadU8(a64C, a64D, c.enc.IterDone)
		c.a.Cbnz(a64C, slow, false)
		c.forInStep(v, slow, slow, done, true)
		c.a.Bind(done)
		return
	} else if v.Calls()[0].Cursor {
		// A cursor, which a guard found (cursorOf): its Ref in B
		// still where the guard's code ended right before, as amd64's.
		if g := c.cursorGuard; g == nil || g.Args[0] != x || g.Block != v.Block || c.cursorEnd != c.a.Len() {
			c.a.AndImm(a64B, c.gpr(x, a64A), 0xFFFFFFFF, true)
		}
		c.heapExoticData(a64D, a64B)
		c.a.AddImm(a64D, a64D, int64(c.enc.IterState), true)
	} else {
		w := c.gpr(x, a64A)
		c.heapExtractRef(a64B, w, a64C, c.enc.TagObject, slow)
		c.objectPart(a64D, a64B, a64C, c.enc.ClassCursor, c.enc.IterState, a64GuardLabel(c, slow))
	}
	c.a.LoadU8(a64C, a64D, c.enc.IterDone)
	c.a.Cbnz(a64C, slow, false)
	c.a.Load(a64A, a64D, c.enc.IterIdx)
	c.a.LoadU32(a64C, a64D, c.enc.IterArr)
	// No array: a for...in's, which forInStep steps, a generator's, which
	// genStep resumes natively, or a Map's or a Set's iterator, which
	// mapStep steps.
	nexts, gens, forIn := stepNexts(v, c.enc), stepGens(v, c.enc), c.enc.ForInState != 0
	others := slow
	if nexts != ([2]uintptr{}) || gens || forIn {
		others = c.a.NewLabel()
		done := c.a.NewLabel()
		defer c.a.Bind(done)
		c.addColdFunc(func() {
			c.a.Bind(others)
			if forIn {
				notForIn := slow
				if gens || nexts != ([2]uintptr{}) {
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
				if notGen == slow {
					return
				}
				c.a.Bind(notGen)
			}
			if nexts != ([2]uintptr{}) {
				c.mapStep(v, nexts, slow)
				c.a.B(done)
			}
		})
	}
	c.a.Cbz(a64C, others, false)
	c.refToPtr(a64C, a64C)
	c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.HS, slow)
	c.a.LoadU32(a64B, a64C, c.enc.ArrElems)
	c.refToPtr(a64B, a64B)
	c.a.AddLsl(a64A, a64B, a64A, 3)
	c.a.Load(a64B, a64A, 0)
	c.movImm(a64C, c.holeWord())
	c.a.Cmp(a64B, a64C, true)
	c.a.BCond(arm64.EQ, slow)
	keep := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), keep, a64B)
	c.a.Load(a64C, a64D, c.enc.IterIdx)
	c.a.AddImm(a64C, a64C, 1, true)
	c.a.Store(a64D, c.enc.IterIdx, a64C)
}

// forInState is amd64's: dst the state of cursor w, one a for...in's start in
// the same code made. It uses B and C, and dst, which is not C or w.
func (c *a64Compiler) forInState(dst, w arm64.Reg, fail a64Guard) {
	own, found := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(dst, a64Ctx, abi.OffHost)
	c.a.Load(dst, dst, c.enc.HostForInLast)
	c.a.Cbz(dst, own, true)
	c.a.LoadU32(a64C, dst, 0) // its Object, forInObject's first field
	c.a.Cmp(a64C, w, false)
	c.a.BCond(arm64.NE, own)
	c.a.AddImm(dst, dst, int64(c.enc.IterState), true)
	c.a.Bind(found)
	c.addColdFunc(func() {
		c.a.Bind(own)
		c.a.AndImm(a64B, w, 0xFFFFFFFF, true)
		c.objectPart(dst, a64B, a64C, c.enc.ClassCursor, c.enc.IterState, fail)
		c.a.B(found)
	})
}

// forInStep is amd64's: a for...in's step over the keys of its object's
// layout, over an array's indices (forInIndex) or over an ordinary
// object's record's indices before its names, the cursor's state in D,
// or on to notForIn for another cursor. With inline the cursor is a
// for...in's (forInState), and the code runs into a layout's key's step,
// done to be bound right after it. It uses A, B, C and D, and F0.
func (c *a64Compiler) forInStep(v *ssa.Value, notForIn, slow, done arm64.Label, inline bool) {
	fail := a64GuardLabel(c, slow)
	in := c.enc.ForInState
	if !inline {
		c.a.LoadU8(a64C, a64D, c.enc.IterForIn)
		c.a.Cbz(a64C, notForIn, false)
	}
	// An array's indices, walked first.
	c.a.Load(a64A, a64D, c.enc.IterIdx)
	c.a.Load(a64C, a64D, in+c.enc.ForInIndexKeys)
	c.a.Cmp(a64A, a64C, true)
	indices := slow
	byIndex := forInIndices(c.f)
	if byIndex {
		indices = c.a.NewLabel()
	}
	c.a.BCond(arm64.LT, indices)
	// Before layoutEnd, where no key is a record's index, the object of the
	// keys' layout still; past it, the end or a record's keys, out of line
	// (other), as amd64's.
	keep := c.keepDisp(v.Index)
	end, other, key := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(a64C, a64D, in+c.enc.ForInLayoutEnd)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.GE, other)
	// inShape goes to slow unless the object keeps the layout its names came
	// from. It uses B and C.
	inShape := func() {
		c.a.LoadU32(a64B, a64D, in+c.enc.ForInObj)
		c.a.LoadU32(a64C, a64D, in+c.enc.ForInShapeID)
		c.refToPtr(a64B, a64B)
		c.a.LoadU32(a64B, a64B, c.enc.HeaderAux32)
		c.a.Cmp(a64B, a64C, false)
		fail.jump(arm64.NE)
	}
	inShape()
	c.a.Bind(key)
	c.a.Load(a64C, a64D, in+c.enc.ForInKeys)
	c.a.LoadIdx(a64B, a64C, a64A, true)
	c.a.Store(c.kvr(), keep, a64B)
	c.a.AddImm(a64A, a64A, 1, true)
	c.a.Store(a64D, c.enc.IterIdx, a64A)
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
	c.a.B(done)
	rest()
}

// forInStepRest is amd64's: a for...in's walk's end, at end, and past the
// names walked alone, at other, a record's keys, handed out at key.
func (c *a64Compiler) forInStepRest(v *ssa.Value, end, other, key, slow, done arm64.Label, inShape func()) {
	fail := a64GuardLabel(c, slow)
	in, keep := c.enc.ForInState, c.keepDisp(v.Index)
	// Done: the cursor marked so, the answer the uninitialized value.
	c.a.Bind(end)
	c.movImm(a64A, 1)
	c.a.Store8(a64D, c.enc.IterDone, a64A)
	c.movImm(a64A, c.enc.Uninitialized)
	c.a.Store(c.kvr(), keep, a64A)
	c.a.B(done)
	// Past layoutEnd: past the last key, done, whatever the object; or an
	// ordinary object's record's keys (the VM's recordForIn), whose shape
	// is never nil -- a name while the object keeps it, or one of the
	// record's indices, walked before the names.
	c.a.Bind(other)
	// At layoutEnd, the flags still its compare's: the end, as amd64's.
	c.a.BCond(arm64.EQ, end)
	rec, ord := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(a64C, a64D, in+c.enc.ForInRecKeys)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.LT, rec)
	c.a.Load(a64C, a64D, in+c.enc.ForInKeys+8)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.GE, end)
	inShape()
	c.a.B(key)
	// A record's index, as amd64's: of a record of one word, while it has the
	// indices the keys were made of; an ordElems record's on to ord.
	c.a.Bind(rec)
	c.a.LoadU32(a64B, a64D, in+c.enc.ForInRecRef)
	c.a.Cbz(a64B, ord, false)
	c.refToPtr(a64B, a64B)
	c.a.Load(a64B, a64B, c.enc.RecordWordMask)
	c.a.Load(a64C, a64D, in+c.enc.ForInRecWord)
	c.a.Cmp(a64B, a64C, true)
	c.a.BCond(arm64.EQ, key)
	// An ordElems record, in B: its index's key, made already, while the
	// record has it among its dense values, whatever the object's shape; a
	// record of one word past its word goes to slow.
	c.a.Bind(ord)
	c.a.Load(a64B, a64D, in+c.enc.ForInRec)
	c.a.Cmp(a64B, arm64.ZR, true)
	fail.jump(arm64.EQ)
	// The step's only read of the keys' atoms: below recKeys, so the walk
	// has keys, and the atoms are theirs (none is read at no keys).
	c.a.Load(a64C, a64D, in+c.enc.ForInAtoms)
	c.a.AddLsl(a64C, a64C, a64A, 2)
	c.a.LoadU32(a64C, a64C, 0)
	c.a.AndImm(a64C, a64C, 1<<31-1, false)
	c.a.Load(a64A, a64B, c.enc.RecordDense+8)
	c.a.Cmp(a64C, a64A, true)
	fail.jump(arm64.HS)
	c.a.Load(a64A, a64B, c.enc.RecordDense)
	c.a.AddLsl(a64A, a64A, a64C, 3)
	c.a.Load(a64B, a64A, 0)
	c.movImm(a64C, c.holeWord())
	c.a.Cmp(a64B, a64C, true)
	fail.jump(arm64.EQ)
	c.a.Load(a64A, a64D, c.enc.IterIdx)
	c.a.B(key)
}

// forInStart is amd64's: a for...in's cursor of its operand taken from the
// runtime's last, done, walking the keys of its object's layout, or slow.
// It uses A, B, C and D, and F0.
func (c *a64Compiler) forInStart(v *ssa.Value, slow, join arm64.Label) {
	x := v.Args[0]
	in := c.enc.IterState + c.enc.ForInState
	keep := c.keepDisp(v.Index)
	again, taken := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(again)
	w := c.gpr(x, a64A)
	c.heapExtractRef(a64B, w, a64C, c.enc.TagObject, slow)
	c.refToPtr(a64D, a64B)
	c.a.LoadU8(a64C, a64D, c.enc.ObjectClass)
	c.a.CmpImm(a64C, int64(c.enc.ClassObject), false)
	c.a.BCond(arm64.NE, slow)
	c.forInPlain(a64D, slow)
	// As amd64's: the keys of its layout, a shared one's.
	c.a.LoadU32(a64C, a64D, c.enc.HeaderAux32)
	c.heapShapePtr(a64C, a64C, a64A, slow)
	c.a.LoadU8(a64A, a64C, c.enc.ShapeUnique)
	c.a.Cbnz(a64A, slow, false)
	c.a.Load(a64A, a64C, c.enc.ShapeSide)
	// A layout with no keys of its own made for a loop: one with a record
	// of its index keys may have the runtime's last record keys instead
	// (forInStartRecord).
	record := c.a.NewLabel()
	c.a.Cbz(a64A, record, true)
	c.a.Load(a64D, a64A, c.enc.SideForIn)
	c.a.Cbz(a64D, record, true)
	c.a.FMovToF(a64F0, a64B) // save objRef
	c.forInProtos(slow)
	// As amd64's: the runtime's last cursor (*forInObject), done, used again.
	c.a.Load(a64A, a64Ctx, abi.OffHost)
	c.a.Load(a64A, a64A, c.enc.HostForInLast)
	c.a.Cbz(a64A, slow, true)
	c.a.LoadU8(a64C, a64A, c.enc.IterState+c.enc.IterDone)
	busy := c.a.NewLabel()
	c.a.Cbz(a64C, busy, false)
	c.addColdFunc(func() {
		// Its loop runs still: its spare, as amd64's forInSpare. D and F0
		// stay as they are.
		c.a.Bind(busy)
		c.a.Load(a64C, a64A, int32(c.enc.ForInSpare))
		c.a.Cbz(a64C, slow, true)
		c.a.LoadU8(a64B, a64C, c.enc.IterState+c.enc.IterDone)
		c.a.Cbz(a64B, slow, false)
		marked := c.a.NewLabel()
		c.movImm(a64B, c.enc.WriteBarrier)
		c.a.LoadU8(a64B, a64B, 0)
		c.a.Cbnz(a64B, marked, false)
		c.a.Load(a64B, a64Ctx, abi.OffHost)
		c.a.Store(a64B, c.enc.HostForInLast, a64C)
		c.a.MovRR(a64A, a64C)
		c.a.B(taken)
		c.a.Bind(marked)
		c.a.Load(a64A, a64Ctx, abi.OffHost)
		c.a.AddImm(a64A, a64A, int64(c.enc.HostForInLast), true)
		c.ptrStore(true)
		c.a.B(again)
	})
	c.a.Bind(taken)
	c.a.Store8(a64A, c.enc.IterState+c.enc.IterDone, arm64.ZR)
	c.a.Store(a64A, c.enc.IterState+c.enc.IterIdx, arm64.ZR)
	c.a.FMovFromF(a64B, a64F0)
	c.a.Store32(a64A, in+c.enc.ForInObj, a64B)
	c.refToPtr(a64B, a64B)
	c.a.LoadU32(a64B, a64B, c.enc.HeaderAux32)
	c.a.Store32(a64A, in+c.enc.ForInShapeID, a64B)
	// Box forInObject.obj (uint32 at offset 0) as TagObject into keep cell.
	c.a.LoadU32(a64C, a64A, 0)
	c.movImm(a64B, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64C, a64C, a64B, true)
	c.a.Store(c.kvr(), keep, a64C)
	// As amd64's: the keys the last loop left, or others, out of line.
	other := c.a.NewLabel()
	c.a.Load(a64C, a64D, c.enc.EnumKeys)
	c.a.Cbz(a64C, other, true)
	c.a.Load(a64B, a64A, in+c.enc.ForInKeys)
	c.a.Cmp(a64C, a64B, true)
	c.a.BCond(arm64.NE, other)
	c.a.B(join)
	c.addColdFunc(func() {
		c.a.Bind(other)
		c.a.Store(a64A, in+c.enc.ForInIndexKeys, arm64.ZR)
		c.a.Store(a64A, in+c.enc.ForInRecKeys, arm64.ZR)
		for _, word := range []int32{8, 16} {
			c.a.Load(a64C, a64D, c.enc.EnumKeys+word)
			c.a.Store(a64A, in+c.enc.ForInKeys+word, a64C)
			if word == 8 {
				c.a.Store(a64A, in+c.enc.ForInLayoutEnd, a64C)
			}
		}
		// Not marking: D holds the keys (SideForIn), A the cursor.
		marked := c.a.NewLabel()
		c.movImm(a64B, c.enc.WriteBarrier)
		c.a.LoadU8(a64B, a64B, 0)
		c.a.Cbnz(a64B, marked, false)
		c.a.Load(a64C, a64D, c.enc.EnumKeys)
		c.a.Store(a64A, in+c.enc.ForInKeys, a64C)
		c.a.Load(a64C, a64D, c.enc.EnumAtoms)
		c.a.Store(a64A, in+c.enc.ForInAtoms, a64C)
		c.a.B(join)
		// While the collector marks: each Go pointer word through refStore,
		// which keeps no scratch register, reloading what it stores.
		c.a.Bind(marked)
		cursor := func(field int32) {
			c.a.Load(a64A, a64Ctx, abi.OffHost)
			c.a.Load(a64A, a64A, c.enc.HostForInLast)
			c.a.AddImm(a64A, a64A, int64(in+field), true)
		}
		for _, f := range [][2]int32{{c.enc.EnumKeys, c.enc.ForInKeys}, {c.enc.EnumAtoms, c.enc.ForInAtoms}} {
			c.a.MovRR32(a64B, c.gpr(x, a64B))
			c.refToPtr(a64B, a64B)
			c.a.LoadU32(a64B, a64B, c.enc.HeaderAux32)
			c.heapShapePtr(a64C, a64B, a64A, slow)
			c.a.Load(a64C, a64C, c.enc.ShapeSide)
			c.a.Load(a64C, a64C, c.enc.SideForIn)
			c.a.Load(a64C, a64C, f[0])
			cursor(f[1])
			c.ptrStore(true)
		}
		c.a.B(join)
	})
	c.addColdFunc(func() { c.forInStartRecord(v, record, slow, join) })
}

// forInStartRecord is amd64's: a for...in's start over an ordinary object
// of a shared layout with a record of its index keys of one word, the
// object Ref in B and its *shape in C, walking the runtime's last record keys
// where they are of its layout and of the word its record still is. It
// uses A, B, C and D, and F0.
func (c *a64Compiler) forInStartRecord(v *ssa.Value, record, slow, join arm64.Label) {
	in := c.enc.IterState + c.enc.ForInState
	keep := c.keepDisp(v.Index)
	dk := c.enc.HostDictKeys
	c.a.Bind(record)
	c.refToPtr(a64D, a64B)
	c.a.LoadU8(a64A, a64D, c.enc.ObjectFlags+1)
	c.a.TstImm(a64A, uint64(c.enc.FlagRecord), false)
	c.a.BCond(arm64.EQ, slow)
	c.a.Load(a64A, a64Ctx, abi.OffHost)
	c.a.Load(a64D, a64A, dk+c.enc.DictShape)
	c.a.Cmp(a64C, a64D, true)
	c.a.BCond(arm64.NE, slow)
	c.a.LoadU8(a64D, a64A, dk+c.enc.DictWord)
	c.a.Cbz(a64D, slow, false)
	c.a.Load(a64D, a64A, dk+c.enc.DictAt)
	c.a.Cmp(a64D, arm64.ZR, true)
	c.a.BCond(arm64.LT, slow)
	c.a.FMovToF(a64F0, a64B) // save objRef
	c.refToPtr(a64C, a64B)
	c.heapObjPropsPtr(a64C, a64C)
	c.a.Op(arm64.Add, a64C, a64C, a64D, true)
	c.a.Load(a64C, a64C, 0)
	c.recordWord(a64C, a64B, slow)
	c.a.Cbz(a64C, slow, true)
	c.a.Load(a64D, a64A, dk+c.enc.DictBits)
	c.a.Cmp(a64C, a64D, true)
	c.a.BCond(arm64.NE, slow)
	c.a.Load(a64C, a64A, dk+c.enc.DictShape)
	c.forInProtos(slow)
	// As amd64's: the runtime's last cursor, done, used again, of the
	// record's count and word, and itself, layoutEnd -1 and no ordElems.
	c.a.Load(a64B, a64Ctx, abi.OffHost)
	c.a.Load(a64A, a64B, c.enc.HostForInLast)
	c.a.Cbz(a64A, slow, true)
	c.a.LoadU8(a64C, a64A, c.enc.IterState+c.enc.IterDone)
	c.a.Cbz(a64C, slow, false)
	c.a.Store8(a64A, c.enc.IterState+c.enc.IterDone, arm64.ZR)
	c.a.Store(a64A, c.enc.IterState+c.enc.IterIdx, arm64.ZR)
	c.a.Store(a64A, in+c.enc.ForInIndexKeys, arm64.ZR)
	c.movImm(a64C, ^uint64(0))
	c.a.Store(a64A, in+c.enc.ForInLayoutEnd, a64C)
	for _, f := range [][2]int32{{c.enc.DictN, c.enc.ForInRecKeys}, {c.enc.DictBits, c.enc.ForInRecWord}} {
		c.a.Load(a64C, a64B, dk+f[0])
		c.a.Store(a64A, in+f[1], a64C)
	}
	c.a.Load(a64C, a64B, dk+c.enc.DictAt)
	c.a.FMovFromF(a64D, a64F0)
	c.refToPtr(a64D, a64D)
	c.heapObjPropsPtr(a64D, a64D)
	c.a.Op(arm64.Add, a64C, a64C, a64D, true)
	c.a.LoadU32(a64C, a64C, 0)
	c.a.Store32(a64A, in+c.enc.ForInRecRef, a64C)
	c.a.Load(a64D, a64B, dk+c.enc.DictKeys)
	for _, word := range []int32{8, 16} {
		c.a.Load(a64C, a64D, c.enc.EnumKeys+word)
		c.a.Store(a64A, in+c.enc.ForInKeys+word, a64C)
	}
	c.a.FMovFromF(a64B, a64F0)
	c.a.Store32(a64A, in+c.enc.ForInObj, a64B)
	c.refToPtr(a64B, a64B)
	c.a.LoadU32(a64B, a64B, c.enc.HeaderAux32)
	c.a.Store32(a64A, in+c.enc.ForInShapeID, a64B)
	c.a.LoadU32(a64C, a64A, 0)
	c.movImm(a64B, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64C, a64C, a64B, true)
	c.a.Store(c.kvr(), keep, a64C)
	// Fast path when not marking: a64D holds DictKeys, a64A holds HostForInLast.
	marked := c.a.NewLabel()
	c.movImm(a64B, c.enc.WriteBarrier)
	c.a.LoadU8(a64B, a64B, 0)
	c.a.Cbnz(a64B, marked, false)
	c.a.Load(a64C, a64D, c.enc.EnumKeys)
	c.a.Store(a64A, in+c.enc.ForInKeys, a64C)
	c.a.Load(a64C, a64D, c.enc.EnumAtoms)
	c.a.Store(a64A, in+c.enc.ForInAtoms, a64C)
	c.a.Store(a64A, in+c.enc.ForInRec, arm64.ZR)
	c.a.B(join)
	c.a.Bind(marked)
	cursor := func(field int32) {
		c.a.Load(a64A, a64Ctx, abi.OffHost)
		c.a.Load(a64A, a64A, c.enc.HostForInLast)
		c.a.AddImm(a64A, a64A, int64(in+field), true)
	}
	for _, f := range [][2]int32{{c.enc.EnumKeys, c.enc.ForInKeys}, {c.enc.EnumAtoms, c.enc.ForInAtoms}} {
		c.a.Load(a64C, a64Ctx, abi.OffHost)
		c.a.Load(a64C, a64C, dk+c.enc.DictKeys)
		c.a.Load(a64C, a64C, f[0])
		cursor(f[1])
		c.ptrStore(true)
	}
	c.movImm(a64C, 0)
	cursor(c.enc.ForInRec)
	c.ptrStore(true)
	c.a.B(join)
}

// recordWord is amd64's: val, the slot of an object's record of index keys,
// made the record's word, or other. It uses t.
func (c *a64Compiler) recordWord(val, t arm64.Reg, other arm64.Label) {
	c.heapExtractRef(val, val, t, c.enc.RecordTag, other)
	c.refToPtr(val, val)
	c.a.LoadU8(t, val, c.enc.HeaderKind)
	c.a.CmpImm(t, int64(c.enc.KindRecordWord), false)
	c.a.BCond(arm64.NE, other)
	c.a.Load(val, val, c.enc.RecordWordMask)
}

// forInProtos is amd64's: slow unless the prototypes of the object whose
// *shape is in C are none, or a chain the realm found no enumerable key on,
// each with no elements. It uses A, B and C.
func (c *a64Compiler) forInProtos(slow arm64.Label) {
	protos, chain, walk := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU32(a64A, a64C, c.enc.ShapeProto)
	c.a.Cbz(a64A, protos, false)
	c.a.Load(a64B, a64Ctx, abi.OffHost)
	c.a.Load(a64B, a64B, c.enc.HostRealm)
	for i := range int32(2) {
		next := c.a.NewLabel()
		at := c.enc.ForInChains + i*c.enc.ChainSize
		c.a.LoadU32(a64C, a64B, at+c.enc.ChainProto)
		c.a.Cmp(a64A, a64C, false)
		c.a.BCond(arm64.NE, next)
		c.a.Load(a64C, a64B, at+c.enc.ChainCell)
		c.a.LoadU8(a64C, a64C, c.enc.CellValid)
		c.a.Cbz(a64C, next, false)
		c.a.AddImm(a64B, a64B, int64(at), true)
		c.a.B(chain)
		c.a.Bind(next)
	}
	c.a.B(slow)
	// The chain's own word of what is above its first object, as amd64's.
	c.a.Bind(chain)
	c.refToPtr(a64A, a64A)
	c.forInPlain(a64A, slow)
	c.a.LoadU32(a64A, a64B, c.enc.ChainProto+4)
	c.a.Cbz(a64A, protos, false)
	c.a.LoadU32(a64C, a64B, c.enc.ChainProto)
	c.a.Cmp(a64A, a64C, false)
	c.a.BCond(arm64.EQ, walk)
	c.refToPtr(a64A, a64A)
	c.forInPlain(a64A, slow)
	c.a.B(protos)
	c.a.Bind(walk)
	c.refToPtr(a64B, a64A)
	c.forInPlain(a64B, slow)
	c.a.LoadU32(a64C, a64B, c.enc.HeaderAux32)
	c.heapShapePtr(a64C, a64C, a64B, protos)
	c.a.LoadU32(a64A, a64C, c.enc.ShapeProto)
	c.a.Cbnz(a64A, walk, false)
	c.a.Bind(protos)
}

// forInPlain is amd64's: slow unless the object at cage pointer o has no
// elements and its prototype is its layout's. It uses C.
func (c *a64Compiler) forInPlain(o arm64.Reg, slow arm64.Label) {
	c.a.LoadU16(a64C, o, c.enc.ObjectFlags)
	c.a.TstImm(a64C, uint64(c.enc.FlagExt)|uint64(c.enc.FlagPoly)<<8, false)
	c.a.BCond(arm64.NE, slow)
}

// forInIndex is amd64's: forInStep's step over an array's indices, the
// cursor's state in D and the walk's index in A, its key the VM's string
// of it, recorded in the VM's table of key strings. It uses A, B, C and
// D, and F0.
func (c *a64Compiler) forInIndex(v *ssa.Value, slow, done arm64.Label) {
	fail := a64GuardLabel(c, slow)
	keep := c.keepDisp(v.Index)
	// The element, an array's dense one, no hole.
	c.a.LoadU32(a64C, a64D, c.enc.ForInState+c.enc.ForInObj)
	c.a.Cbz(a64C, slow, false)
	c.refToPtr(a64C, a64C)
	c.a.LoadU8(a64B, a64C, c.enc.ObjectClass)
	c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
	fail.jump(arm64.NE)
	c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
	c.a.Cmp(a64A, a64B, true)
	fail.jump(arm64.HS)
	c.a.LoadU32(a64C, a64C, c.enc.ArrElems)
	c.refToPtr(a64C, a64C)
	c.a.AddLsl(a64C, a64C, a64A, 3)
	c.a.Load(a64C, a64C, 0)
	c.movImm(a64B, c.holeWord())
	c.a.Cmp(a64C, a64B, true)
	fail.jump(arm64.EQ)
	// Its string Ref, made already (Runtime.intStrings is *[1024]String).
	c.a.CmpImm(a64A, abi.IntStrings, true)
	fail.jump(arm64.HS)
	c.movImm(a64C, uint64(c.f.IntStrings))
	c.a.AddLsl(a64C, a64C, a64A, 2)
	c.a.LoadU32(a64C, a64C, 0)
	c.a.Cbz(a64C, slow, false)
	// The key (boxed as TagString), and the walk advanced.
	c.movImm(a64B, c.enc.TagString)
	c.a.Op(arm64.Orr, a64B, a64C, a64B, true)
	c.a.Store(c.kvr(), keep, a64B)
	c.a.AddImm(a64B, a64A, 1, true)
	c.a.Store(a64D, c.enc.IterIdx, a64B)
	// The string's entry in the table of key strings, in D, and its atom,
	// the index's, in B.
	c.a.FMovToF(a64F0, a64A)
	c.keyAtomSet(a64D, a64C, a64B)
	c.a.FMovFromF(a64A, a64F0)
	c.movImm(a64B, abi.AtomIndexTag)
	c.a.Op(arm64.Orr, a64B, a64A, a64B, false)
	// The string's entry, if its set has one: its atom and none written
	// where they are not the index's.
	write, fix := c.a.NewLabel(), c.a.NewLabel()
	c.keyAtomFind(a64D, a64C, a64A, write)
	c.a.LoadU32(a64A, a64D, abi.KeyAtomAtom)
	c.a.Cmp(a64A, a64B, false)
	c.a.BCond(arm64.NE, fix)
	c.a.LoadU8(a64A, a64D, abi.KeyAtomNone)
	c.a.Cbz(a64A, done, false)
	c.a.Bind(fix)
	c.a.Store32(a64D, abi.KeyAtomAtom, a64B)
	c.movImm(a64A, 0)
	c.a.Store8(a64D, abi.KeyAtomNone, a64A)
	c.a.B(done)
	// Else the way the set's next says, which moves on.
	c.a.Bind(write)
	c.a.LoadU8(a64A, a64D, abi.KeyAtomNext)
	c.a.AddImm(a64A, a64A, 1, false)
	c.a.AndImm(a64A, a64A, 1<<abi.KeyAtomsWaysLog-1, false)
	c.a.Store8(a64D, abi.KeyAtomNext, a64A)
	c.a.AddImm(a64A, a64A, 1<<abi.KeyAtomsWaysLog-1, false)
	c.a.AndImm(a64A, a64A, 1<<abi.KeyAtomsWaysLog-1, false)
	c.a.AddLsl(a64D, a64D, a64A, keyAtomShift)
	c.a.Store32(a64D, abi.KeyAtomAtom, a64B)
	c.movImm(a64A, 0)
	c.a.Store8(a64D, abi.KeyAtomNone, a64A)
	c.a.Store32(a64D, abi.KeyAtomString, a64C)
	c.a.B(done)
}

// keyAtomSet is amd64's: the first entry of the set of the VM's table of
// key strings where the string whose Ref is in s is, in dst; tmp is its
// scratch, s kept. Matches vm's keySet.
func (c *a64Compiler) keyAtomSet(dst, s, tmp arm64.Reg) {
	c.a.ShiftImm(arm64.Lsr, dst, s, abi.KeyAtomsAddrShift-3, true)
	c.movImm(tmp, abi.KeyAtomsMul)
	c.a.Mul(dst, dst, tmp)
	c.a.ShiftImm(arm64.Lsr, dst, dst, 64-abi.KeyAtomsBits+abi.KeyAtomsWaysLog, true)
	c.a.ShiftImm(arm64.Lsl, dst, dst, keyAtomShift+abi.KeyAtomsWaysLog, true)
	c.movImm(tmp, uint64(c.f.KeyAtoms))
	c.a.Op(arm64.Add, dst, dst, tmp, true)
}

// keyAtomFind is amd64's: set moved to the entry of the string whose
// Ref is in s, or miss, set as it was, where the set has none; tmp is
// its scratch.
func (c *a64Compiler) keyAtomFind(set, s, tmp arm64.Reg, miss arm64.Label) {
	const ways = 1 << abi.KeyAtomsWaysLog
	var hit [ways]arm64.Label
	found := c.a.NewLabel()
	for w := range ways {
		hit[w] = c.a.NewLabel()
		c.a.LoadU32(tmp, set, int32(w)*abi.KeyAtomSize+abi.KeyAtomString)
		c.a.Cmp(tmp, s, false)
		c.a.BCond(arm64.EQ, hit[w])
	}
	c.a.B(miss)
	for w := range ways {
		c.a.Bind(hit[w])
		if w > 0 {
			c.a.AddImm(set, set, int64(w)*abi.KeyAtomSize, true)
		}
		if w < ways-1 {
			c.a.B(found)
		}
	}
	c.a.Bind(found)
}

// keyIs is amd64's: whether its value is a string the VM's table of key
// strings names atom Const.Bits by, or any atom but an index's. It uses
// A, B and C.
func (c *a64Compiler) keyIs(v *ssa.Value, to *a64Target) {
	t := c.tests(to, false)
	key := v.Args[0]
	if c.f.KeyAtoms == 0 {
		c.jumpTo(t, t.no)
		c.setBool(v, to, t, 1)
		return
	}
	miss := t.no
	fill := v.Index&ssa.KeyIsFill != 0 && c.enc.CallGo != 0
	if fill {
		miss = c.a.NewLabel()
	}
	if w := c.gpr(key, a64A); w != a64A {
		c.a.MovRR(a64A, w)
	}
	c.heapExtractRef(a64B, a64A, a64C, c.enc.TagString, t.no)
	c.keyAtomSet(a64A, a64B, a64C)
	c.keyAtomFind(a64A, a64B, a64C, miss)
	c.a.LoadU8(a64C, a64A, abi.KeyAtomNone)
	c.a.Cbnz(a64C, miss, false)
	c.a.LoadU32(a64C, a64A, abi.KeyAtomAtom)
	if fill {
		c.addCold(a64Cold{kind: a64ColdKeyFill, l0: miss, l1: t.yes, l2: t.no, v: v, i0: int32(c.budget)})
	}
	if v.Index&ssa.KeyIsAny != 0 {
		// Any atom but an index's, whose top bit is set.
		c.a.ShiftImm(arm64.Lsr, a64C, a64C, 31, false)
		c.a.CmpImm(a64C, 0, false)
		c.jumpIf(t, arm64.EQ)
	} else {
		c.movImm(a64B, uint64(v.NameKey()))
		c.a.Cmp(a64C, a64B, false)
		c.jumpIf(t, arm64.EQ)
	}
	c.setBool(v, to, t, 1)
}

// keyedRead is amd64's: an array's dense element, no hole, read natively
// by an index or by a key string the VM handed out for one, at a site
// whose reads Go makes for other receivers and keys. It uses A, B, C, D
// and F2, and no other.
func (c *a64Compiler) keyedRead(v *ssa.Value, slow arm64.Label) {
	fail := a64GuardLabel(c, slow)
	recv, key := v.Args[0], v.Args[1]
	named, have := c.a.NewLabel(), c.a.NewLabel()
	if w := c.gpr(key, a64A); w != a64A {
		c.a.MovRR(a64A, w)
	}
	c.movImm(a64B, abi.NumberLimit)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.HS, named)
	c.a.FMovToF(a64F2, a64A)
	c.a.Fcvtzs(a64B, a64F2)
	c.a.Scvtf(a64F2, a64B, true)
	c.a.FMovFromF(a64C, a64F2)
	c.a.Cmp(a64C, a64A, true)
	fail.jump(arm64.NE)
	c.a.FMovToF(a64F2, a64B)
	c.a.B(have)
	c.a.Bind(named)
	c.heapExtractRef(a64B, a64A, a64C, c.enc.TagString, slow)
	c.keyAtomSet(a64A, a64B, a64C)
	c.keyAtomFind(a64A, a64B, a64C, slow)
	c.a.LoadU8(a64C, a64A, abi.KeyAtomNone)
	c.a.Cbnz(a64C, slow, false)
	c.a.LoadU32(a64B, a64A, abi.KeyAtomAtom)
	c.a.ShiftImm(arm64.Lsr, a64C, a64B, 31, false)
	c.a.Cbz(a64C, slow, false)
	c.movImm(a64C, abi.AtomIndexTag-1)
	c.a.Op(arm64.And, a64B, a64B, a64C, false)
	c.a.FMovToF(a64F2, a64B)
	c.a.Bind(have)
	w := c.gpr(recv, a64A)
	c.heapExtractRef(a64B, w, a64C, c.enc.TagObject, slow)
	c.refToPtr(a64B, a64B)
	c.a.LoadU8(a64C, a64B, c.enc.ObjectClass)
	c.a.CmpImm(a64C, int64(c.enc.ClassArray), false)
	fail.jump(arm64.NE)
	c.a.FMovFromF(a64A, a64F2)
	c.a.LoadU32(a64C, a64B, c.enc.ArrLen)
	c.a.Cmp(a64A, a64C, true)
	fail.jump(arm64.HS)
	c.a.LoadU32(a64B, a64B, c.enc.ArrElems)
	c.refToPtr(a64B, a64B)
	c.a.AddLsl(a64A, a64B, a64A, 3)
	c.a.Load(a64C, a64A, 0)
	c.movImm(a64D, c.holeWord())
	c.a.Cmp(a64C, a64D, true)
	fail.jump(arm64.EQ)
	keep := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), keep, a64C)
}

// argRead is amd64's: arguments.length or arguments[k] of the function's
// own arguments, read natively from its context where its call wrote
// them, the object not made. It goes on at join; anything else goes to
// slow. It uses A, B, C, D and F2.
func (c *a64Compiler) argRead(v *ssa.Value, site *ssa.CallSite, slow, join arm64.Label) {
	fail := a64GuardLabel(c, slow)
	keep := c.keepDisp(v.Index)
	c.calledNatively(a64A)
	fail.jump(arm64.NE)
	local := v.Args[0]
	if site.Argc != 1 {
		local = v.Args[1]
	}
	w := c.gpr(local, a64A)
	c.heapCmpTag(w, a64C, c.enc.TagObject)
	fail.jump(arm64.EQ)
	if site.Argc == 1 {
		c.a.Load(a64A, c.ownBase(abi.LevelArgc), c.ownDisp(abi.LevelArgc, abi.OffArgc))
		c.a.CmpImm(a64A, abi.MaxGoArgs, true)
		fail.jump(arm64.HI)
		c.a.Scvtf(a64F2, a64A, true)
		c.a.FMovFromF(a64C, a64F2)
		c.a.Store(c.kvr(), keep, a64C)
		c.a.B(join)
		return
	}
	if w := c.gpr(v.Args[0], a64A); w != a64A {
		c.a.MovRR(a64A, w)
	}
	c.movImm(a64B, abi.NumberLimit)
	c.a.Cmp(a64A, a64B, true)
	fail.jump(arm64.HS)
	c.a.FMovToF(a64F2, a64A)
	c.a.Fcvtzs(a64B, a64F2)
	c.a.Scvtf(a64F2, a64B, true)
	c.a.FMovFromF(a64C, a64F2)
	c.a.Cmp(a64C, a64A, true)
	fail.jump(arm64.NE)
	if n := site.Argc - 2; n > 0 {
		c.a.CmpImm(a64B, int64(n), true)
		fail.jump(arm64.LO)
	}
	c.a.Load(a64C, c.ownBase(abi.LevelArgc), c.ownDisp(abi.LevelArgc, abi.OffArgc))
	c.a.Cmp(a64B, a64C, true)
	fail.jump(arm64.HS)
	c.a.CmpImm(a64B, abi.MaxGoArgs, true)
	fail.jump(arm64.HS)
	// As amd64's: from the argument area past the registers.
	area := int32(c.callRegs()) * c.enc.ValueSize
	c.a.AddLsl(a64D, a64Locals, a64B, c.valueShift())
	c.a.Load(a64C, a64D, area)
	c.a.Store(c.kvr(), keep, a64C)
	c.a.B(join)
}

// frameMade is amd64's: a rest parameter's array or an unmapped arguments
// object taken from its pool, of the arguments a native call wrote to the
// context, their count its length; a count past the pool's room, or an
// empty pool, has Go fill it again and the take made again from its
// start. It uses A, B, C, D, F0, F1 and F2.
func (c *a64Compiler) frameMade(v *ssa.Value, site *ssa.CallSite, slow arm64.Label) {
	vs := int32(c.enc.ValueSize)
	// As amd64's: the arguments from the argument area.
	area := int32(c.callRegs()) * vs
	from := int32(0)
	if site.Made == ssa.MadeRest {
		from = int32(site.MadeFrom)
	}
	top, grow := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(top)
	empty := c.poolRefill(v, site.Pool, top, slow)
	c.calledNatively(a64A)
	c.a.BCond(arm64.NE, slow)
	count := func(r arm64.Reg) {
		c.a.Load(r, c.ownBase(abi.LevelArgc), c.ownDisp(abi.LevelArgc, abi.OffArgc))
		if from > 0 {
			zero, pos := c.a.NewLabel(), c.a.NewLabel()
			c.a.CmpImm(r, int64(from), true)
			c.a.BCond(arm64.LO, zero)
			c.a.AddImm(r, r, -int64(from), true)
			c.a.B(pos)
			c.a.Bind(zero)
			c.movImm(r, 0)
			c.a.Bind(pos)
		}
	}
	c.a.Load(a64B, c.ownBase(abi.LevelArgc), c.ownDisp(abi.LevelArgc, abi.OffArgc))
	c.a.CmpImm(a64B, abi.MaxGoArgs, true)
	c.a.BCond(arm64.HI, slow)
	count(a64B)
	c.movImm(a64A, uint64(site.Pool))
	c.a.Load(a64C, a64A, abi.OffPoolRoom)
	c.a.Cmp(a64B, a64C, true)
	c.a.BCond(arm64.HI, grow)
	c.a.Load(a64C, a64A, abi.OffPoolCount)
	c.a.Cbz(a64C, empty, true)
	keep := c.keepDisp(v.Index)
	c.addColdFunc(func() {
		c.a.Bind(grow)
		c.a.AddImm(a64B, a64B, 1, true)
		c.a.Store(a64A, abi.OffPoolWant, a64B)
		c.a.B(empty)
	})
	c.poolTake(v, site)
	// Commit length and copy count elements from the argument area into its
	// ValueArray, running a single StickyImmix range barrier after the copy loop.
	_ = keep
	c.refToPtr(a64C, a64C)
	count(a64B)
	c.a.Store(a64Ctx, abi.OffNumberTemps+16, a64B) // total n
	c.a.Store32(a64C, c.enc.ArrLen, a64B)
	c.a.Store32(a64C, c.enc.ArrArrayLen, a64B)
	if site.Made == ssa.MadeArguments {
		c.a.Scvtf(a64F2, a64B, true)
		c.heapObjPropsPtr(a64A, a64C)
		c.a.FMovFromF(a64D, a64F2)
		c.a.Store(a64A, 0, a64D)
	}
	copied := c.a.NewLabel()
	c.a.Cbz(a64B, copied, true)
	c.a.LoadU32(a64A, a64C, c.enc.ArrElems)
	c.a.AddImm(a64C, a64A, -int64(c.enc.ValueArrayHdrSize/8), true)
	c.a.Store(a64Ctx, abi.OffNumberTemps, a64C) // storeRef
	c.refToPtr(a64A, a64A)                      // dstBase
	c.a.Store32(a64A, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64B)
	c.movImm(a64D, 0) // slot index i = 0
	loop := c.a.NewLabel()
	c.a.Bind(loop)
	c.a.AddLsl(a64C, a64Locals, a64D, c.valueShift())
	c.a.Load(a64C, a64C, area+from*vs)
	c.a.AddLsl(arm64.X27, a64A, a64D, 3)
	c.a.Store(arm64.X27, 0, a64C)
	c.a.AddImm(a64D, a64D, 1, true)
	c.a.Cmp(a64D, a64B, true)
	c.a.BCond(arm64.LO, loop)
	c.a.Load(a64A, a64Ctx, abi.OffNumberTemps)
	c.heapElemRangeBarrier(a64A, -1, abi.OffNumberTemps+16)
	c.a.Bind(copied)
}

// keyedStore is amd64's: an array's dense element stored natively at a
// site whose stores Go makes for other receivers. It uses A, B, C, D, F0,
// F1 and F2, and no other.
func (c *a64Compiler) keyedStore(v *ssa.Value, slow arm64.Label) {
	fail := a64GuardLabel(c, slow)
	recv, key, x := v.Args[0], v.Args[1], v.Args[2]
	w := c.gpr(x, a64A)
	c.a.FMovToF(a64F0, w)
	if w := c.gpr(key, a64A); w != a64A {
		c.a.MovRR(a64A, w)
	}
	c.movImm(a64B, abi.NumberLimit)
	c.a.Cmp(a64A, a64B, true)
	fail.jump(arm64.HS)
	c.a.FMovToF(a64F2, a64A)
	c.a.Fcvtzs(a64B, a64F2)
	c.a.Scvtf(a64F2, a64B, true)
	c.a.FMovFromF(a64C, a64F2)
	c.a.Cmp(a64C, a64A, true)
	fail.jump(arm64.NE)
	c.a.FMovToF(a64F2, a64B)
	w = c.gpr(recv, a64A)
	c.heapExtractRef(a64B, w, a64C, c.enc.TagObject, slow)
	c.refToPtr(a64B, a64B)
	c.a.LoadU8(a64C, a64B, c.enc.ObjectClass)
	c.a.CmpImm(a64C, int64(c.enc.ClassArray), false)
	fail.jump(arm64.NE)
	// Elements an array literal's arrays share are Go's to copy first.
	c.a.LoadU8(a64C, a64B, c.enc.ObjectFlags)
	c.movImm(a64D, uint64(c.enc.FlagShared))
	c.a.Tst(a64C, a64D, false)
	fail.jump(arm64.NE)
	c.a.FMovFromF(a64A, a64F2)
	c.a.LoadU32(a64C, a64B, c.enc.ArrLen)
	c.a.Cmp(a64A, a64C, true)
	fail.jump(arm64.HS)
	noRef := c.plainStore(x)
	c.a.LoadU32(a64B, a64B, c.enc.ArrElems)
	if !noRef {
		c.a.FMovToF(a64F1, a64B) // save elemsRef for barrier
	}
	c.refToPtr(a64B, a64B)
	c.a.AddLsl(a64A, a64B, a64A, 3)
	c.a.Load(a64C, a64A, 0)
	c.movImm(a64D, c.holeWord())
	c.a.Cmp(a64C, a64D, true)
	fail.jump(arm64.EQ)
	c.a.FMovFromF(a64D, a64F0)
	c.a.Store(a64A, 0, a64D)
	if noRef {
		c.checkPlain(x, a64D)
	} else {
		// StickyImmix element barrier on the backing ValueArray.
		c.a.FMovFromF(a64A, a64F1)
		c.a.AddImm(a64A, a64A, -int64(c.enc.ValueArrayHdrSize/8), true)
		c.a.FMovFromF(a64C, a64F2)
		c.heapElemBarrier(a64A, a64C, a64D)
	}
	keep := c.keepDisp(v.Index)
	c.movImm(a64C, c.enc.Undefined)
	c.a.Store(c.kvr(), keep, a64C)
}

// numberCall is amd64's: v's operand k tested in line, an int32 converted
// to a string out of line.
func (c *a64Compiler) numberCall(v *ssa.Value, site *ssa.CallSite, guard a64Guard, k int, replace bool) {
	cold, call, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	x := v.Args[k]
	if remat(x) {
		c.materialize(x, a64A)
	} else if w := c.gpr(x, a64A); w != a64A {
		c.a.MovRR(a64A, w)
	}
	c.movImm(a64B, abi.NumberLimit)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.HS, call)
	if replace {
		c.numberInt(call)
	}
	c.a.B(cold)
	c.addCold(a64Cold{kind: a64ColdNumberSite, l0: cold, l1: call, l2: done, v: v, site: site, i0: int32(k), flags: uint8(b2u(replace))})
	c.a.Bind(call)
	c.numberAt = v
	c.goCall(v, site, guard)
	c.numberAt = nil
	c.a.Bind(done)
}

// numberSite is amd64's.
func (c *a64Compiler) numberSite(v *ssa.Value, site *ssa.CallSite, k int, replace bool, call, done arm64.Label) {
	keep := c.keepDisp(v.Index)
	at := abi.OffGoArgs + int32(k)*goArgSize
	top, made, refill := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	convert := func() {
		if replace {
			c.goArg(nil, at, v.Args[k])
			c.numberTo(at, frameSlot(keep, c.hdrNumberOutCtx))
		} else {
			for i, x := range v.Args {
				c.goArg(nil, abi.OffGoArgs+int32(i)*goArgSize, x)
			}
			c.numberTo(at, at)
		}
	}
	answered := func() {
		c.a.Cbz(a64A, made, true)
		c.a.CmpImm(a64A, numberRefill, true)
		c.a.BCond(arm64.NE, call)
	}
	if replace {
		c.numberToInt(at, frameSlot(keep, c.hdrNumberOutCtx))
	} else {
		w := a64B
		if remat(v.Args[0]) {
			c.materialize(v.Args[0], a64B)
		} else {
			w = c.gpr(v.Args[0], a64B)
		}
		c.heapCmpTag(w, a64C, c.enc.TagString)
		if numbersAdd(site, v.Args, c.enc) {
			str := c.a.NewLabel()
			c.a.BCond(arm64.EQ, str)
			c.addNumbers(v, call, done)
			c.a.Bind(str)
		} else {
			c.a.BCond(arm64.NE, call)
		}
		c.numberInt(call)
		convert()
	}
	answered()
	c.a.Bind(refill)
	c.a.Load(a64A, a64Ctx, abi.OffHost)
	c.a.Load(a64A, a64A, c.enc.HostNumberPool)
	c.storeGoArgPtr(0, a64A)
	c.callGo(v, uint64(ssa.GoRefill), 0)
	c.a.Load(a64B, a64Ctx, abi.OffGoStatus)
	c.a.Cbnz(a64B, call, true)
	c.a.Bind(top)
	convert()
	answered()
	c.a.B(refill)
	c.a.Bind(made)
	if replace {
		c.a.Load(a64A, c.kvr(), keep)
		c.setG(v, a64A)
	} else {
		c.goCallWritten(v, goOpWord(site), false)
	}
	c.a.B(done)
}

// numberTo is amd64's: its answer in a64A. It uses a64A to a64D and
// a64F0 to a64F2.
func (c *a64Compiler) numberTo(in, out int32) {
	c.numberRoutine()
	back := c.a.NewLabel()
	c.movImm(a64B, numberSlots(in, out))
	c.a.Adr(a64A, back)
	c.a.B(c.numberStr)
	c.a.Bind(back)
}

// blockTake is amd64's: pops a blank FlatASCIIString Ref from HostNumberPool
// into a64F0. It uses a64A to a64D.
func (c *a64Compiler) blockTake(ret1, ret2 arm64.Label) {
	c.a.Load(a64C, a64Ctx, abi.OffHost)
	c.a.Load(a64C, a64C, c.enc.HostNumberPool)
	c.a.Cbz(a64C, ret1, true)
	c.a.Load(a64A, a64C, abi.OffPoolCount)
	c.a.Cbz(a64A, ret2, true)
	c.a.AddImm(a64A, a64A, -1, true)
	c.a.Store(a64C, abi.OffPoolCount, a64A)
	c.a.ShiftImm(arm64.Lsl, a64D, a64A, 2, true)
	c.a.Op(arm64.Add, a64C, a64C, a64D, true)
	c.a.LoadU32(a64A, a64C, abi.OffPoolRefs)
	c.a.Store32(a64C, abi.OffPoolRefs, arm64.ZR)
	c.a.FMovToF(a64F0, a64A)
}

// stringAddCall is amd64's: v's operands tested in line, the sum made out
// of line.
func (c *a64Compiler) stringAddCall(v *ssa.Value, site *ssa.CallSite, guard a64Guard) {
	call, done := c.a.NewLabel(), c.a.NewLabel()
	units := [2]int{-1, -1}
	for i := range 2 {
		if s, ok := constString(v.Args[i]); ok && asciiString(s) {
			units[i] = len(s)
		}
	}
	room := abi.NumberStringRoom
	if units[0] >= room || units[1] >= room {
		c.numberAt = v
		c.goCall(v, site, guard)
		c.numberAt = nil
		return
	}
	word := func(i int) {
		x := v.Args[i]
		if remat(x) {
			c.materialize(x, a64A)
		} else if w := c.gpr(x, a64A); w != a64A {
			c.a.MovRR(a64A, w)
		}
	}
	isStr := func(cond arm64.Cond, to arm64.Label) {
		c.heapCmpTag(a64A, a64D, c.enc.TagString)
		c.a.BCond(cond, to)
	}
	length := func() {
		c.refToPtr(a64B, a64A)
		c.a.LoadU32(a64A, a64B, c.enc.StrLength)
	}
	strNum := func(s, n int, cold arm64.Label) {
		if units[s] < 0 {
			word(s)
			isStr(arm64.NE, call)
			length()
			c.a.CmpImm(a64A, int64(room-1), true)
			c.a.BCond(arm64.HI, call)
		}
		word(n)
		c.movImm(a64D, abi.NumberLimit)
		c.a.Cmp(a64A, a64D, true)
		c.a.BCond(arm64.HS, call)
		c.numberInt(call)
		c.a.B(cold)
	}
	colds := [3]arm64.Label{c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()}
	switch {
	case units[0] >= 0 && units[1] >= 0:
		c.a.B(call)
	case units[0] >= 0:
		str := c.a.NewLabel()
		word(1)
		isStr(arm64.EQ, str)
		strNum(0, 1, colds[1])
		c.a.Bind(str)
		length()
		c.a.CmpImm(a64A, int64(room-units[0]), true)
		c.a.BCond(arm64.HI, call)
		c.a.B(colds[0])
	case units[1] >= 0:
		str := c.a.NewLabel()
		word(0)
		isStr(arm64.EQ, str)
		strNum(1, 0, colds[2])
		c.a.Bind(str)
		length()
		c.a.CmpImm(a64A, int64(room-units[1]), true)
		c.a.BCond(arm64.HI, call)
		c.a.B(colds[0])
	default:
		left, num := c.a.NewLabel(), c.a.NewLabel()
		word(0)
		isStr(arm64.NE, left)
		word(1)
		isStr(arm64.NE, num)
		word(0)
		length()
		c.a.FMovToF(a64F2, a64A)
		word(1)
		length()
		c.a.FMovFromF(a64C, a64F2)
		c.a.Op(arm64.Add, a64A, a64A, a64C, true)
		c.a.CmpImm(a64A, int64(room), true)
		c.a.BCond(arm64.HI, call)
		c.a.B(colds[0])
		c.a.Bind(num)
		strNum(0, 1, colds[1])
		other := c.a.NewLabel()
		c.addCold(a64Cold{kind: a64ColdAddNumbers, l0: left, l1: other, l2: done, v: v})
		c.a.Bind(other)
		strNum(1, 0, colds[2])
	}
	for k := range colds {
		c.addCold(a64Cold{kind: a64ColdStringAddSite, l0: colds[k], l1: call, l2: done, v: v})
	}
	c.a.Bind(call)
	c.numberAt = v
	c.goCall(v, site, guard)
	c.numberAt = nil
	c.a.Bind(done)
}

// addCall is amd64's: v's call, but two numbers' sum where goArg finds the
// left operand one.
func (c *a64Compiler) addCall(v *ssa.Value, site *ssa.CallSite, guard a64Guard) {
	done := c.a.NewLabel()
	c.numberAt, c.addAt, c.addDone = v, v, done
	c.goCall(v, site, guard)
	c.numberAt, c.addAt = nil, nil
	c.a.Bind(done)
}

// addNumbers is amd64's: v's sum of two numbers, ordered of them alone, to
// v and its keep cell.
func (c *a64Compiler) addNumbers(v *ssa.Value, call, done arm64.Label) {
	keep := c.keepDisp(v.Index)
	for i, f := range [...]arm64.FReg{a64F2, a64F0} {
		w := a64A
		if x := v.Args[i]; remat(x) {
			c.materialize(x, a64A)
		} else {
			w = c.gpr(x, a64A)
		}
		c.a.FMovToF(f, w)
	}
	c.a.FArith(arm64.FAdd, a64F2, a64F2, a64F0)
	c.a.FCmp(a64F2, a64F2)
	c.a.BCond(arm64.VS, call)
	c.a.FMovFromF(a64A, a64F2)
	c.a.Store(c.kvr(), keep+c.enc.NumOffset, a64A)
	c.setG(v, a64A)
	c.a.B(done)
}

// stringAddSite is amd64's.
func (c *a64Compiler) stringAddSite(v *ssa.Value, call, done arm64.Label) {
	keep := c.keepDisp(v.Index)
	if !c.stringAddUsed {
		c.stringAddStr, c.stringAddUsed = c.a.NewLabel(), true
		c.addCold(a64Cold{kind: a64ColdStringAddRoutine, l0: c.stringAddStr})
	}
	top, made, back := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(top)
	c.goArg(nil, abi.OffGoArgs, v.Args[0])
	c.goArg(nil, abi.OffGoArgs+goArgSize, v.Args[1])
	c.movImm(a64B, numberSlots(0, frameSlot(keep, c.hdrNumberOutCtx)))
	c.a.Store(a64Ctx, abi.OffNumberSlots, a64B)
	c.a.Adr(a64A, back)
	c.a.B(c.stringAddStr)
	c.a.Bind(back)
	c.a.Cbz(a64A, made, true)
	c.a.CmpImm(a64A, numberRefill, true)
	c.a.BCond(arm64.NE, call)
	c.a.Load(a64A, a64Ctx, abi.OffHost)
	c.a.Load(a64A, a64A, c.enc.HostNumberPool)
	c.storeGoArgPtr(0, a64A)
	c.callGo(v, uint64(ssa.GoRefill), 0)
	c.a.Load(a64B, a64Ctx, abi.OffGoStatus)
	c.a.Cbnz(a64B, call, true)
	c.a.B(top)
	c.a.Bind(made)
	c.a.Load(a64A, c.kvr(), keep)
	c.setG(v, a64A)
	c.a.B(done)
}

// stringAddRoutine is amd64's: concatenates two short flat ASCII/UTF-8 strings
// (or a flat string and an int32) into a pooled engine-heap flat string.
// It uses a64A to a64D and a64F0 to a64F2.
func (c *a64Compiler) stringAddRoutine() {
	arg := func(i int) int32 { return abi.OffGoArgs + int32(i)*goArgSize }
	tmp := func(i int) int32 { return abi.OffNumberTemps + int32(i)*8 }
	const tLen0, tLen1, tUnits, tFlags = 0, 1, 2, 3
	const (
		flagNotASCII  = 1
		flagEndsHigh  = 2 // heap.StrFlagEndsHigh
		flagStartsLow = 4 // heap.StrFlagStartsLow
		flagLeftHigh  = 8
		strFlagBuild  = 8 // heap.StrFlagBuilding
	)
	ret0, ret1, ret2, back := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Store(a64Ctx, abi.OffNumberBack, a64A)
	c.a.Store(a64Ctx, tmp(tUnits), arm64.ZR)
	c.a.Store(a64Ctx, tmp(tFlags), arm64.ZR)
	for i := range 2 {
		num, next, again, thin := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
		c.a.Bind(again)
		c.a.Load(a64A, a64Ctx, arg(i))
		c.heapCmpTag(a64A, a64D, c.enc.TagString)
		c.a.BCond(arm64.NE, num)
		c.refToPtr(a64C, a64A)
		c.a.LoadU8(a64B, a64C, c.enc.HeaderKind)
		c.a.AddImm(a64B, a64B, -int64(c.enc.KindFlatASCII), false)
		c.a.CmpImm(a64B, 1, false)
		c.a.BCond(arm64.HI, thin)
		c.addColdFunc(func() {
			// As amd64's.
			c.a.Bind(thin)
			c.a.CmpImm(a64B, int64(abi.StrKindThin)-int64(c.enc.KindFlatASCII), false)
			c.a.BCond(arm64.NE, ret1)
			c.a.LoadU32(a64A, a64C, abi.StrThinTo)
			c.movImm(a64B, c.enc.TagString)
			c.a.Op(arm64.Orr, a64A, a64A, a64B, true)
			c.a.Store(a64Ctx, arg(i), a64A)
			c.a.B(again)
		})
		c.a.LoadU16(a64D, a64C, c.enc.HeaderAux16)
		c.a.TstImm(a64D, strFlagBuild, false)
		c.a.BCond(arm64.NE, ret1)
		isASCII := c.a.NewLabel()
		c.a.Cbz(a64B, isASCII, false)
		c.a.Load(a64A, a64Ctx, tmp(tFlags))
		c.movImm(arm64.X27, flagNotASCII)
		c.a.Op(arm64.Orr, a64A, a64A, arm64.X27, true)
		if i == 0 {
			noLow := c.a.NewLabel()
			c.a.TstImm(a64D, flagStartsLow, false)
			c.a.BCond(arm64.EQ, noLow)
			c.movImm(arm64.X27, flagStartsLow)
			c.a.Op(arm64.Orr, a64A, a64A, arm64.X27, true)
			c.a.Bind(noLow)
			noHigh := c.a.NewLabel()
			c.a.TstImm(a64D, flagEndsHigh, false)
			c.a.BCond(arm64.EQ, noHigh)
			c.movImm(arm64.X27, flagLeftHigh)
			c.a.Op(arm64.Orr, a64A, a64A, arm64.X27, true)
			c.a.Bind(noHigh)
		} else {
			noJoin := c.a.NewLabel()
			c.a.TstImm(a64D, flagStartsLow, false)
			c.a.BCond(arm64.EQ, noJoin)
			c.a.TstImm(a64A, flagLeftHigh, true)
			c.a.BCond(arm64.NE, ret1)
			c.a.Bind(noJoin)
			noHigh := c.a.NewLabel()
			c.a.TstImm(a64D, flagEndsHigh, false)
			c.a.BCond(arm64.EQ, noHigh)
			c.movImm(arm64.X27, flagEndsHigh)
			c.a.Op(arm64.Orr, a64A, a64A, arm64.X27, true)
			c.a.Bind(noHigh)
		}
		c.a.Store(a64Ctx, tmp(tFlags), a64A)
		c.a.Bind(isASCII)
		c.a.LoadU32(a64B, a64C, c.enc.StrByteLen)
		c.a.Cbz(a64B, ret1, false)
		c.a.Store(a64Ctx, tmp(i), a64B)
		c.a.LoadU32(a64B, a64C, c.enc.StrLength)
		c.a.Load(a64A, a64Ctx, tmp(tUnits))
		c.a.Op(arm64.Add, a64A, a64A, a64B, true)
		c.a.Store(a64Ctx, tmp(tUnits), a64A)
		c.a.B(next)
		c.a.Bind(num)
		c.movImm(a64D, abi.NumberLimit)
		c.a.Cmp(a64A, a64D, true)
		c.a.BCond(arm64.HS, ret1)
		c.numberInt(ret1)
		c.digitCount()
		c.a.Store(a64Ctx, tmp(i), a64C)
		c.a.Load(a64A, a64Ctx, tmp(tUnits))
		c.a.Op(arm64.Add, a64A, a64A, a64C, true)
		c.a.Store(a64Ctx, tmp(tUnits), a64A)
		c.a.Bind(next)
	}
	c.a.Load(a64A, a64Ctx, tmp(tLen0))
	c.a.Load(a64B, a64Ctx, tmp(tLen1))
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.Load(a64B, a64Ctx, tmp(tFlags))
	roomUTF8, roomOK := c.a.NewLabel(), c.a.NewLabel()
	c.a.TstImm(a64B, flagNotASCII, true)
	c.a.BCond(arm64.NE, roomUTF8)
	c.a.CmpImm(a64A, abi.NumberStringRoom, true)
	c.a.BCond(arm64.HI, ret1)
	c.a.B(roomOK)
	c.a.Bind(roomUTF8)
	c.a.CmpImm(a64A, abi.NumberStringRoom-8, true)
	c.a.BCond(arm64.HI, ret1)
	c.a.Bind(roomOK)
	c.blockTake(ret1, ret2)
	c.a.FMovFromF(a64C, a64F0)
	c.refToPtr(a64C, a64C)
	c.a.Load(a64B, a64Ctx, tmp(tFlags))
	dstUTF8, dstReady := c.a.NewLabel(), c.a.NewLabel()
	c.a.TstImm(a64B, flagNotASCII, true)
	c.a.BCond(arm64.NE, dstUTF8)
	c.a.AddImm(a64C, a64C, int64(c.enc.StringHdrSize), true)
	c.a.B(dstReady)
	c.a.Bind(dstUTF8)
	c.movImm(a64A, uint64(c.enc.KindFlatASCII+1))
	c.a.Store8(a64C, c.enc.HeaderKind, a64A)
	c.a.AndImm(a64B, a64B, flagEndsHigh|flagStartsLow, false)
	c.a.Store16(a64C, c.enc.HeaderAux16, a64B)
	c.a.Store(a64C, c.enc.StringHdrSize, arm64.ZR) // Units16 = RefNull
	c.a.AddImm(a64C, a64C, int64(c.enc.StringHdrSize+8), true)
	c.a.Bind(dstReady)
	for i := range 2 {
		num, next := c.a.NewLabel(), c.a.NewLabel()
		c.a.Load(a64A, a64Ctx, arg(i))
		c.heapCmpTag(a64A, a64D, c.enc.TagString)
		c.a.BCond(arm64.NE, num)
		c.refToPtr(a64A, a64A)
		c.a.LoadU8(a64B, a64A, c.enc.HeaderKind)
		c.a.AddImm(a64B, a64B, -int64(c.enc.KindFlatASCII), false)
		c.a.AddImm(a64A, a64A, int64(c.enc.StringHdrSize), true)
		c.a.AddLsl(a64A, a64A, a64B, 3)
		c.a.Load(a64B, a64Ctx, tmp(i))
		c.bytesCopy()
		c.a.B(next)
		c.a.Bind(num)
		c.a.FMovToF(a64F1, a64C)
		c.numberInt(ret1)
		c.a.FMovFromF(a64C, a64F1)
		c.a.Load(a64D, a64Ctx, tmp(i))
		c.a.Op(arm64.Add, a64C, a64C, a64D, true)
		c.a.FMovToF(a64F1, a64C)
		c.digitWrite(tmp(i))
		c.a.FMovFromF(a64C, a64F1)
		c.a.Bind(next)
	}
	c.a.FMovFromF(a64C, a64F0)
	c.refToPtr(a64D, a64C)
	c.a.Load(a64A, a64Ctx, tmp(tLen0))
	c.a.Load(a64B, a64Ctx, tmp(tLen1))
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.Store32(a64D, c.enc.StrByteLen, a64A)
	c.a.Load(a64A, a64Ctx, tmp(tUnits))
	c.a.Store32(a64D, c.enc.StrLength, a64A)
	c.numberOut()
	c.a.Bind(ret0)
	c.movImm(a64A, 0)
	c.a.B(back)
	c.a.Bind(ret1)
	c.movImm(a64A, numberGo)
	c.a.B(back)
	c.a.Bind(ret2)
	c.movImm(a64A, numberRefill)
	c.a.Bind(back)
	c.a.Load(a64C, a64Ctx, abi.OffNumberBack)
	c.a.Br(a64C)
}

// digitCount is amd64's: the count in a64C. It uses a64A, a64B and a64D.
func (c *a64Compiler) digitCount() {
	positive, count, counted := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.movImm(a64C, 1)
	c.a.CmpImm(a64B, 0, true)
	c.a.BCond(arm64.GE, positive)
	c.a.Neg(a64B, a64B, true)
	c.a.AddImm(a64C, a64C, 1, true)
	c.a.Bind(positive)
	c.movImm(a64A, 10)
	c.movImm(a64D, 10)
	c.a.Bind(count)
	c.a.Cmp(a64B, a64A, true)
	c.a.BCond(arm64.LO, counted)
	c.a.AddImm(a64C, a64C, 1, true)
	c.a.Mul(a64A, a64A, a64D)
	c.a.B(count)
	c.a.Bind(counted)
}

// digitWrite is amd64's: the int32 in a64B written to end at a64C, its
// end in a64F1 too. It uses a64A to a64D.
func (c *a64Compiler) digitWrite(count int32) {
	positive, digit, unsigned := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpImm(a64B, 0, true)
	c.a.BCond(arm64.GE, positive)
	c.a.Neg(a64B, a64B, true)
	c.a.Bind(positive)
	c.movImm(a64D, 10)
	c.a.Bind(digit)
	c.a.Udiv(a64A, a64B, a64D)
	c.a.Msub(a64B, a64A, a64D, a64B)
	c.a.AddImm(a64B, a64B, '0', true)
	c.a.StorePre(a64C, -1, a64B, 1)
	c.a.MovRR(a64B, a64A)
	c.a.Cbnz(a64B, digit, true)
	c.a.FMovFromF(a64A, a64F1)
	c.a.Load(a64B, a64Ctx, count)
	c.a.Op(arm64.Sub, a64A, a64A, a64B, true)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.EQ, unsigned)
	c.movImm(a64B, '-')
	c.a.Store8(a64A, 0, a64B)
	c.a.Bind(unsigned)
}

// bytesCopy is amd64's: a64B bytes from a64A to a64C, a64C left past
// them. It uses a64D and a64F2.
func (c *a64Compiler) bytesCopy() {
	small, tiny, one, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpImm(a64B, 8, true)
	c.a.BCond(arm64.LO, small)
	c.a.LoadF(a64F2, a64A, 0)
	c.a.StoreF(a64C, 0, a64F2)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.Op(arm64.Add, a64C, a64C, a64B, true)
	c.a.LoadF(a64F2, a64A, -8)
	c.a.StoreF(a64C, -8, a64F2)
	c.a.B(done)
	c.a.Bind(small)
	c.a.CmpImm(a64B, 4, true)
	c.a.BCond(arm64.LO, tiny)
	c.a.LoadS(a64F2, a64A, 0)
	c.a.StoreS(a64C, 0, a64F2)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.Op(arm64.Add, a64C, a64C, a64B, true)
	c.a.LoadS(a64F2, a64A, -4)
	c.a.StoreS(a64C, -4, a64F2)
	c.a.B(done)
	c.a.Bind(tiny)
	c.a.Cbz(a64B, done, true)
	c.a.CmpImm(a64B, 2, true)
	c.a.BCond(arm64.LO, one)
	c.a.LoadU16(a64D, a64A, 0)
	c.a.Store16(a64C, 0, a64D)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.Op(arm64.Add, a64C, a64C, a64B, true)
	c.a.LoadU16(a64D, a64A, -2)
	c.a.Store16(a64C, -2, a64D)
	c.a.B(done)
	c.a.Bind(one)
	c.a.LoadU8(a64D, a64A, 0)
	c.a.Store8(a64C, 0, a64D)
	c.a.AddImm(a64C, a64C, 1, true)
	c.a.Bind(done)
}

// numberToInt is amd64's: the bits in a64A, the int32 in a64B.
func (c *a64Compiler) numberToInt(in, out int32) {
	c.numberRoutine()
	back := c.a.NewLabel()
	c.a.Store(a64Ctx, in+c.enc.NumOffset, a64A)
	c.movImm(a64C, numberSlots(in, out))
	c.a.Store(a64Ctx, abi.OffNumberSlots, a64C)
	c.a.Adr(a64C, back)
	c.a.Store(a64Ctx, abi.OffNumberBack, a64C)
	c.a.B(c.numberInt32)
	c.a.Bind(back)
}

// numberRoutine is amd64's.
func (c *a64Compiler) numberRoutine() {
	if c.numberUsed {
		return
	}
	c.numberStr, c.numberInt32, c.numberUsed = c.a.NewLabel(), c.a.NewLabel(), true
	c.addCold(a64Cold{kind: a64ColdNumberRoutine, l0: c.numberStr})
}

// numberStringCall is amd64's: the slots in a64B at its entry, where it
// goes back to in a64A.
func (c *a64Compiler) numberStringCall() {
	ret0, ret1, ret2, back := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	small, have, miss := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Store(a64Ctx, abi.OffNumberSlots, a64B)
	c.a.Store(a64Ctx, abi.OffNumberBack, a64A)
	c.numberBits()
	c.movImm(a64B, abi.NumberLimit)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.HS, ret1)
	c.numberInt(ret1)
	c.a.Bind(c.numberInt32)
	c.a.CmpImm(a64B, abi.IntStrings, true)
	c.a.BCond(arm64.LO, small)
	c.numberEntry()
	c.a.Load(a64D, a64C, abi.NumberStringKey)
	c.a.Cmp(a64D, a64A, true)
	c.a.BCond(arm64.NE, miss)
	c.a.LoadU32(a64C, a64C, abi.NumberStringText)
	c.a.Cbnz(a64C, have, false)
	c.a.B(miss)
	c.a.Bind(small)
	c.a.Load(a64C, a64Ctx, abi.OffHost)
	c.a.Load(a64C, a64C, c.enc.HostIntStrings)
	c.a.Cbz(a64C, ret1, true)
	c.a.AddLsl(a64C, a64C, a64B, 2)
	c.a.LoadU32(a64C, a64C, 0)
	c.a.Cbnz(a64C, have, false)
	c.a.Bind(miss)
	c.numberMake(ret1, ret2)
	c.a.B(ret0)
	c.a.Bind(have)
	c.numberOut()
	c.a.Bind(ret0)
	c.movImm(a64A, 0)
	c.a.B(back)
	c.a.Bind(ret1)
	c.movImm(a64A, numberGo)
	c.a.B(back)
	c.a.Bind(ret2)
	c.movImm(a64A, numberRefill)
	c.a.Bind(back)
	c.a.Load(a64C, a64Ctx, abi.OffNumberBack)
	c.a.Br(a64C)
}

// numberSlotAddr is amd64's: in A, the address of the slot NumberSlots
// names at half, the context's or, its top bit set, the frame's.
func (c *a64Compiler) numberSlotAddr(half int32) {
	c.a.LoadS32(a64A, a64Ctx, abi.OffNumberSlots+half)
	if half == 0 {
		// Input slot is always a context GoArgs offset.
		c.a.Op(arm64.Add, a64A, a64A, a64Ctx, true)
		return
	}
	if !c.hdrNumberOutCtx {
		// Output slot is always a keep cell in the frame (a64Stack).
		c.a.Op(arm64.Add, a64A, a64A, a64Stack, true)
		return
	}
	frame, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpImm(a64A, 0, true)
	c.a.BCond(arm64.LT, frame)
	c.a.Op(arm64.Add, a64A, a64A, a64Ctx, true)
	c.a.B(done)
	c.a.Bind(frame)
	c.a.AndImm(a64A, a64A, 0x7fffffff, true)
	c.a.Op(arm64.Add, a64A, a64A, a64Stack, true)
	c.a.Bind(done)
}

// numberBits is amd64's: the value's word in a64A.
func (c *a64Compiler) numberBits() {
	c.numberSlotAddr(0)
	c.a.Load(a64A, a64A, c.enc.NumOffset)
}

// numberInt is amd64's: the integer in a64B. It uses a64C and a64F2.
func (c *a64Compiler) numberInt(fail arm64.Label) {
	c.a.FMovToF(a64F2, a64A)
	c.a.Fcvtzs(a64B, a64F2)
	c.a.Scvtf(a64F2, a64B, true)
	c.a.FMovFromF(a64C, a64F2)
	c.a.Cmp(a64C, a64A, true)
	c.a.BCond(arm64.NE, fail)
	c.a.Sxtw(a64C, a64B)
	c.a.Cmp(a64C, a64B, true)
	c.a.BCond(arm64.NE, fail)
}

// numberEntry has in a64C the address of the number string cache's entry
// of the integer in a64B, the cache's offset in the runtime included. It
// uses a64D.
func (c *a64Compiler) numberEntry() {
	c.a.AndImm(a64C, a64B, abi.NumberStrings-1, true)
	c.movImm(a64D, abi.NumberStringSize)
	c.a.Mul(a64C, a64C, a64D)
	c.a.Load(a64D, a64Ctx, abi.OffHost)
	c.a.Op(arm64.Add, a64C, a64C, a64D, true)
	c.a.AddImm(a64C, a64C, int64(c.enc.HostNumberStrings), true)
}

// numberOut is amd64's: the engine-heap String Ref in a64C boxed as TagString
// and written to the output slot.
func (c *a64Compiler) numberOut() {
	c.numberSlotAddr(4)
	c.a.AndImm(a64C, a64C, 0xFFFFFFFF, true)
	c.movImm(a64B, c.enc.TagString)
	c.a.Op(arm64.Orr, a64C, a64C, a64B, true)
	c.a.Store(a64A, 0, a64C)
}

// numberMake is amd64's: the blank string Ref kept in a64F0, its end in a64F1.
func (c *a64Compiler) numberMake(ret1, ret2 arm64.Label) {
	c.blockTake(ret1, ret2)
	positive, count, counted, digit := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.FMovFromF(a64C, a64F0)
	c.refToPtr(a64C, a64C)
	c.a.AddImm(a64C, a64C, int64(c.enc.StringHdrSize), true)
	c.a.CmpImm(a64B, 0, true)
	c.a.BCond(arm64.GE, positive)
	c.movImm(a64A, '-')
	c.a.Store8(a64C, 0, a64A)
	c.a.AddImm(a64C, a64C, 1, true)
	c.a.Neg(a64B, a64B, true)
	c.a.Bind(positive)
	c.a.AddImm(a64C, a64C, 1, true)
	c.movImm(a64A, 10)
	c.movImm(a64D, 10)
	c.a.Bind(count)
	c.a.Cmp(a64B, a64A, true)
	c.a.BCond(arm64.LO, counted)
	c.a.AddImm(a64C, a64C, 1, true)
	c.a.Mul(a64A, a64A, a64D)
	c.a.B(count)
	c.a.Bind(counted)
	c.a.FMovToF(a64F1, a64C)
	c.a.Bind(digit)
	c.a.Udiv(a64A, a64B, a64D)
	c.a.Msub(a64B, a64A, a64D, a64B)
	c.a.AddImm(a64B, a64B, '0', true)
	c.a.StorePre(a64C, -1, a64B, 1)
	c.a.MovRR(a64B, a64A)
	c.a.Cbnz(a64B, digit, true)
	c.a.FMovFromF(a64A, a64F1)
	c.a.FMovFromF(a64C, a64F0)
	c.refToPtr(a64C, a64C)
	c.a.Op(arm64.Sub, a64A, a64A, a64C, true)
	c.a.AddImm(a64A, a64A, -int64(c.enc.StringHdrSize), true)
	c.a.Store32(a64C, c.enc.StrLength, a64A)
	c.a.Store32(a64C, c.enc.StrByteLen, a64A)
	table, candidate, kept := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.numberBits()
	c.numberInt(ret1)
	c.a.CmpImm(a64B, abi.IntStrings, true)
	c.a.BCond(arm64.LO, table)
	c.numberEntry()
	c.a.Load(a64D, a64C, abi.NumberStringCandidate)
	c.a.Cmp(a64D, a64A, true)
	c.a.BCond(arm64.NE, candidate)
	c.a.Store(a64C, abi.NumberStringKey, a64A)
	c.a.FMovFromF(a64A, a64F0)
	c.a.Store32(a64C, abi.NumberStringText, a64A)
	c.a.B(kept)
	c.a.Bind(candidate)
	c.a.Store(a64C, abi.NumberStringCandidate, a64A)
	c.a.B(kept)
	c.a.Bind(table)
	c.a.Load(a64C, a64Ctx, abi.OffHost)
	c.a.Load(a64C, a64C, c.enc.HostIntStrings)
	c.a.AddLsl(a64A, a64C, a64B, 2)
	c.a.FMovFromF(a64C, a64F0)
	c.a.Store32(a64A, 0, a64C)
	c.a.Bind(kept)
	c.a.FMovFromF(a64C, a64F0)
	c.numberOut()
}

// ptrStore is amd64's: the pointer of Go's in a64C to the address in a64A,
// as it is, or, marking, through storeRef (refStore) unless both it and
// the one it overwrites are nil. Marking, it uses a64A, a64B, a64C and
// a64D.
func (c *a64Compiler) ptrStore(marking bool) {
	if !marking {
		c.a.Store(a64A, 0, a64C)
		return
	}
	c.refStore()
}

// keepObject is amd64's: the boxed TagObject Value at the context's from
// stored as call v's result in its keep cell.
func (c *a64Compiler) keepObject(v *ssa.Value, from int32) {
	keep := c.keepDisp(v.Index)
	c.a.Load(a64C, a64Ctx, from)
	c.a.Store(c.kvr(), keep, a64C)
}

// copyProps is amd64's: the object spread v by the VM's table of spreads
// by layout, or slow, having written nothing.
func (c *a64Compiler) copyProps(v *ssa.Value, site *ssa.CallSite, slow arm64.Label) {
	tgt, src := abi.OffGoArgs, abi.OffGoArgs+goArgSize
	tEntry := abi.OffNumberTemps + 0
	tNext := abi.OffNumberTemps + 8
	tLeft := abi.OffNumberTemps + 16
	tDstIdx := abi.OffNumberTemps + 24
	// Verify both tgt and src are engine-heap Objects with nonzero Ref.
	c.a.Load(a64A, a64Ctx, tgt)
	c.heapExtractRef(a64D, a64A, a64C, c.enc.TagObject, slow)
	c.a.Load(a64A, a64Ctx, src)
	c.heapExtractRef(a64B, a64A, a64C, c.enc.TagObject, slow)
	// Resolve src *shape into a64A and tgt *shape into a64C.
	c.refToPtr(a64B, a64B)
	c.a.LoadU32(a64A, a64B, c.enc.HeaderAux32)
	c.heapShapePtr(a64A, a64A, a64C, slow)
	c.refToPtr(a64D, a64D)
	c.a.LoadU32(a64C, a64D, c.enc.HeaderAux32)
	c.heapShapePtr(a64C, a64C, a64B, slow)
	c.a.LoadU32(a64B, a64A, c.enc.ShapeNum)
	c.a.LoadU32(a64D, a64C, c.enc.ShapeNum)
	c.a.EorLsl(a64B, a64B, a64D, 4)
	c.a.Ubfx(a64B, a64B, 0, abi.CopyBits)
	c.movImm(a64D, uint64(site.Copies))
	c.a.AddLsl(a64B, a64D, a64B, abi.CopyEntryShift)
	c.a.Load(a64D, a64B, abi.CopySrc)
	c.a.Cmp(a64A, a64D, true)
	c.a.BCond(arm64.NE, slow)
	c.a.Load(a64D, a64B, abi.CopyFrom)
	c.a.Cmp(a64C, a64D, true)
	c.a.BCond(arm64.NE, slow)
	// Verify CopyTo shape has a live recordID before mutating tgt.
	c.a.Load(a64C, a64B, abi.CopyTo)
	c.a.Cbz(a64C, slow, true)
	c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
	c.a.Cbz(a64C, slow, false)
	c.a.Store(a64Ctx, tEntry, a64B)
	// Check tgt has backing storage (Vals != 0) and enough capacity for
	// oldLen + copyLen (+ 1 if CopyRec != 0).
	c.a.Load(a64A, a64Ctx, tgt)
	c.refToPtr(a64A, a64A)
	c.a.LoadU32(a64C, a64A, c.enc.ObjVals)
	c.a.Cbz(a64C, slow, false)
	c.a.Load(a64D, a64B, abi.CopySlots+8) // copyLen
	c.a.Store(a64Ctx, tLeft, a64D)
	c.heapObjPropsLen(a64B, a64A, a64C) // oldLen
	c.a.Store(a64Ctx, tDstIdx, a64B)
	c.a.Op(arm64.Add, a64D, a64B, a64D, true) // neededLen
	// If CopyRec != 0, validate target flags, source RecordWordObj, and
	// non-empty pool with sufficient room before mutating anything.
	noRecCheck := c.a.NewLabel()
	c.a.Load(a64B, a64Ctx, tEntry)
	c.a.LoadU32(a64C, a64B, abi.CopyRec)
	c.a.Cbz(a64C, noRecCheck, false)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectFlags+1)
	c.a.TstImm(a64B, uint64(c.enc.FlagRecord|c.enc.FlagWatched), false)
	c.a.BCond(arm64.NE, slow)
	c.a.AddImm(a64D, a64D, 1, true) // +1 slot for the copied RecordWord
	c.a.Load(a64A, a64Ctx, src)
	c.refToPtr(a64A, a64A)
	c.a.LoadU32(a64A, a64A, c.enc.ObjVals)
	c.a.Cbz(a64A, slow, false)
	c.refToPtr(a64A, a64A)
	c.a.AddImm(a64C, a64C, -1, false)
	c.a.AddLsl(a64A, a64A, a64C, 3)
	c.a.Load(a64A, a64A, 0) // recVal
	c.heapExtractRef(a64A, a64A, a64C, c.enc.RecordTag, slow)
	c.refToPtr(a64A, a64A) // srcRecPtr
	c.a.LoadU8(a64C, a64A, c.enc.HeaderKind)
	c.a.CmpImm(a64C, int64(c.enc.KindRecordWord), false)
	c.a.BCond(arm64.NE, slow)
	c.a.Load(a64B, a64Ctx, tEntry)
	c.a.Load(a64C, a64B, abi.CopyPool)
	c.a.Cbz(a64C, slow, true)
	c.a.Load(a64B, a64C, abi.OffPoolCount)
	c.a.Cbz(a64B, slow, true)
	// The pool's room holds the source's values: as many as its room, or as
	// its mask has bits.
	c.a.Load(a64B, a64C, abi.OffPoolRoom)
	c.a.LoadU16(a64C, a64A, c.enc.HeaderAux16)
	fits, bits := c.a.NewLabel(), c.a.NewLabel()
	c.a.Cmp(a64C, a64B, true)
	c.a.BCond(arm64.LS, fits)
	c.a.Load(a64A, a64A, c.enc.RecordWordMask)
	c.a.Bind(bits)
	c.a.Cbz(a64A, fits, true)
	c.a.Cbz(a64B, slow, true)
	c.a.AddImm(a64B, a64B, -1, true)
	c.a.AddImm(a64C, a64A, -1, true)
	c.a.Op(arm64.And, a64A, a64A, a64C, true)
	c.a.B(bits)
	c.a.Bind(fits)
	c.a.Load(a64A, a64Ctx, tgt)
	c.refToPtr(a64A, a64A)
	c.a.Bind(noRecCheck)
	c.heapObjPropsCap(a64C, a64A, a64B)
	c.a.Cmp(a64D, a64C, true)
	c.a.BCond(arm64.HI, slow)
	// If inline (Valn != 255), newLen must stay < 255.
	oolCap := c.a.NewLabel()
	c.a.LoadU8(a64B, a64A, c.enc.ObjValn)
	c.a.CmpImm(a64B, 255, false)
	c.a.BCond(arm64.EQ, oolCap)
	c.a.CmpImm(a64D, 255, true)
	c.a.BCond(arm64.HS, slow)
	c.a.Bind(oolCap)
	c.a.Load(a64B, a64Ctx, tEntry)
	c.a.Load(a64C, a64B, abi.CopySlots)
	c.a.Store(a64Ctx, tNext, a64C)
	loop, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(a64D, a64Ctx, tLeft)
	c.a.Cbz(a64D, done, true)
	c.a.Bind(loop)
	c.a.Load(a64A, a64Ctx, tNext)
	c.a.LoadU32(a64B, a64A, 0) // src slot index
	c.a.AddImm(a64A, a64A, 4, true)
	c.a.Store(a64Ctx, tNext, a64A)
	c.a.Load(a64A, a64Ctx, src)
	c.refToPtr(a64A, a64A)
	c.heapObjPropsPtr(a64A, a64A)
	c.a.AddLsl(a64A, a64A, a64B, 3)
	c.a.Load(a64C, a64A, 0) // val
	c.a.Load(a64A, a64Ctx, tgt)
	c.refToPtr(a64A, a64A)
	c.heapObjPropsPtr(a64A, a64A)
	c.a.Load(a64B, a64Ctx, tDstIdx)
	c.a.AddLsl(a64A, a64A, a64B, 3)
	c.a.Store(a64A, 0, a64C)
	// Run StickyImmix property barrier if val is a HeapRef.
	nextIter := c.a.NewLabel()
	c.a.ShiftImm(arm64.Lsr, a64A, a64C, 48, true)
	c.a.CmpImm(a64A, int64(c.enc.HeapRefPrefix), true)
	c.a.BCond(arm64.NE, nextIter)
	c.a.Load(a64D, a64Ctx, tgt)
	c.a.AndImm(a64D, a64D, 0xFFFFFFFF, true)
	c.a.MovRR(a64A, a64C)
	c.a.MovRR(a64C, a64B)
	c.heapPropBarrier(a64D, a64A, -1, a64C)
	c.a.Bind(nextIter)
	c.a.Load(a64B, a64Ctx, tDstIdx)
	c.a.AddImm(a64B, a64B, 1, true)
	c.a.Store(a64Ctx, tDstIdx, a64B)
	c.a.Load(a64D, a64Ctx, tLeft)
	c.a.AddImm(a64D, a64D, -1, true)
	c.a.Store(a64Ctx, tLeft, a64D)
	c.a.Cbnz(a64D, loop, true)
	c.a.Bind(done)
	// If CopyRec != 0, pop a pooled RecordWordObj, copy mask and values,
	// append TagElemsRecordSlot|dstRecRef to tgt, and set objElemRecord.
	recDone := c.a.NewLabel()
	c.a.Load(a64B, a64Ctx, tEntry)
	c.a.LoadU32(a64C, a64B, abi.CopyRec)
	c.a.Cbz(a64C, recDone, false)
	c.a.Load(a64A, a64B, abi.CopyPool)
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.AddImm(a64B, a64B, -1, true)
	c.a.Store(a64A, abi.OffPoolCount, a64B)
	c.a.AddLsl(a64A, a64A, a64B, 2)
	c.a.LoadU32(a64D, a64A, abi.OffPoolRefs) // dstRecRef
	c.a.Store32(a64A, abi.OffPoolRefs, arm64.ZR)
	c.a.Store(a64Ctx, tNext, a64D) // reuse tNext for dstRecRef
	// Copy Mask and popcnt(Mask) values from srcRecPtr to dstRecPtr.
	c.a.Load(a64A, a64Ctx, src)
	c.refToPtr(a64A, a64A)
	c.heapObjPropsPtr(a64A, a64A)
	c.a.AddImm(a64C, a64C, -1, false)
	c.a.AddLsl(a64A, a64A, a64C, 3)
	c.a.LoadU32(a64A, a64A, 0) // srcRecRef
	c.refToPtr(a64A, a64A)
	c.refToPtr(a64B, a64D) // dstRecPtr
	c.a.Load(a64C, a64A, c.enc.RecordWordMask)
	c.a.Store(a64B, c.enc.RecordWordMask, a64C)
	recCopied := c.a.NewLabel()
	c.a.Cbz(a64C, recCopied, true)
	c.a.AddImm(a64A, a64A, int64(c.enc.RecordWordHdrSize), true)
	c.a.AddImm(a64B, a64B, int64(c.enc.RecordWordHdrSize), true)
	recLoop := c.a.NewLabel()
	c.a.Bind(recLoop)
	c.a.Load(a64D, a64A, 0)
	c.a.Store(a64B, 0, a64D)
	c.a.AddImm(a64A, a64A, 8, true)
	c.a.AddImm(a64B, a64B, 8, true)
	c.a.AddImm(a64D, a64C, -1, true)
	c.a.Op(arm64.And, a64C, a64C, a64D, true)
	c.a.Cbnz(a64C, recLoop, true)
	// StickyImmix object barrier on dstRecRef if old & unlogged.
	c.a.Load(a64C, a64Ctx, tNext)
	c.refToPtr(a64A, a64C)
	c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, recCopied)
	c.heapRememberObj()
	c.a.Bind(recCopied)
	// Append TagElemsRecordSlot|dstRecRef to tgt.Props[tDstIdx] and set objElemRecord.
	c.a.Load(a64C, a64Ctx, tNext)
	c.movImm(a64B, c.enc.RecordTag)
	c.a.Op(arm64.Orr, a64C, a64C, a64B, true)
	c.a.Load(a64A, a64Ctx, tgt)
	c.refToPtr(a64A, a64A)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectFlags+1)
	c.movImm(a64D, uint64(c.enc.FlagRecord))
	c.a.Op(arm64.Orr, a64B, a64B, a64D, false)
	c.a.Store8(a64A, c.enc.ObjectFlags+1, a64B)
	c.heapObjPropsPtr(a64A, a64A)
	c.a.Load(a64B, a64Ctx, tDstIdx)
	c.a.AddLsl(a64A, a64A, a64B, 3)
	c.a.Store(a64A, 0, a64C)
	c.a.Load(a64D, a64Ctx, tgt)
	c.a.AndImm(a64D, a64D, 0xFFFFFFFF, true)
	c.a.MovRR(a64A, a64C)
	c.a.MovRR(a64C, a64B)
	c.heapPropBarrier(a64D, a64A, -1, a64C)
	c.a.Load(a64B, a64Ctx, tDstIdx)
	c.a.AddImm(a64B, a64B, 1, true)
	c.a.Store(a64Ctx, tDstIdx, a64B)
	c.a.Bind(recDone)
	// Commit updated length (Valn or VAInitLen) and CopyTo shape recordID.
	c.a.Load(a64A, a64Ctx, tgt)
	c.refToPtr(a64A, a64A)
	c.a.Load(a64C, a64Ctx, tDstIdx) // newLen
	oolLen, lenDone := c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU8(a64B, a64A, c.enc.ObjValn)
	c.a.CmpImm(a64B, 255, false)
	c.a.BCond(arm64.EQ, oolLen)
	c.a.Store8(a64A, c.enc.ObjValn, a64C)
	c.a.B(lenDone)
	c.a.Bind(oolLen)
	c.heapObjPropsPtr(a64B, a64A)
	c.a.Store32(a64B, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64C)
	c.a.Bind(lenDone)
	c.a.Load(a64B, a64Ctx, tEntry)
	c.a.Load(a64B, a64B, abi.CopyTo)
	c.a.LoadU32(a64B, a64B, c.enc.ShapeRecordID)
	c.a.Store32(a64A, c.enc.HeaderAux32, a64B)
	if c.isTold(v.Args[0]) {
		c.checkTold()
	} else {
		c.heapLayoutBarrier(false)
	}
	c.keepObject(v, tgt)
}

// restMake is amd64's: the object pattern's rest v by its source's layout,
// or slow, having written nothing.
func (c *a64Compiler) restMake(v *ssa.Value, site *ssa.CallSite, slow arm64.Label) {
	src, keys := abi.OffGoArgs, len(v.Args)-1
	at := func(i int32) int32 { return abi.OffGoArgs + int32(len(v.Args))*goArgSize + i*8 }
	entry, made, dst, vals, slots := at(0), at(1), at(2), at(3), at(4)
	c.a.Load(a64A, a64Ctx, src+goArgNum)
	c.heapExtractRef(a64B, a64A, a64C, c.enc.TagObject, slow)
	c.refToPtr(a64B, a64B)
	c.a.LoadU8(a64A, a64B, c.enc.ObjectClass)
	c.a.CmpImm(a64A, int64(c.enc.ClassObject), false)
	c.a.BCond(arm64.NE, slow)
	c.a.LoadU8(a64A, a64B, c.enc.ObjectFlags)
	c.a.TstImm(a64A, uint64(c.enc.FlagExt), false)
	c.a.BCond(arm64.NE, slow)
	c.a.Store(a64Ctx, vals, a64B)
	c.a.LoadU32(a64B, a64B, c.enc.HeaderAux32)
	c.heapShapePtr(a64A, a64B, a64C, slow)
	c.a.Load(a64A, a64A, c.enc.ShapeSide)
	c.a.Cbz(a64A, slow, true)
	next, met, other := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.movImm(a64D, uint64(uint32(site.ObjectRest)))
	c.a.Load(a64A, a64A, abi.SideRest)
	c.a.Bind(next)
	c.a.Cbz(a64A, slow, true)
	c.a.LoadU32(a64C, a64A, abi.RestN)
	c.a.CmpImm(a64C, int64(keys), false)
	c.a.BCond(arm64.NE, other)
	c.a.LoadU32(a64C, a64A, abi.RestProto)
	c.a.Cmp(a64C, a64D, false)
	c.a.BCond(arm64.NE, other)
	for i := range int32(keys) {
		c.a.Load(a64C, a64Ctx, src+(i+1)*goArgSize+goArgNum)
		c.a.Load(a64B, a64A, abi.RestKeys+i*8)
		c.a.Cmp(a64C, a64B, true)
		c.a.BCond(arm64.NE, other)
	}
	c.a.B(met)
	c.a.Bind(other)
	c.a.Load(a64A, a64A, abi.RestNext)
	c.a.B(next)
	c.a.Bind(met)
	c.a.Store(a64Ctx, entry, a64A)
	c.a.Load(a64A, a64A, abi.RestPool)
	c.a.Cbz(a64A, slow, true)
	c.a.Load(a64B, a64A, abi.OffPoolCount)
	c.a.Cbz(a64B, slow, true)
	c.poolPop()
	c.refToPtr(a64B, a64C)
	c.heapObjPropsPtr(a64B, a64B)
	c.a.Store(a64Ctx, dst, a64B)
	c.movImm(a64A, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64C, a64C, a64A, true)
	c.a.Store(a64Ctx, made, a64C)
	c.keepObject(v, made)
	c.a.Load(a64A, a64Ctx, vals)
	c.heapObjPropsPtr(a64A, a64A)
	c.a.Load(a64B, a64Ctx, entry)
	gather, block, loop, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU32(a64D, a64B, abi.RestBlock)
	c.a.Cbz(a64D, gather, false)
	c.a.Load(a64B, a64Ctx, dst)
	c.a.ShiftImm(arm64.Lsl, a64D, a64D, 3, true)
	c.a.Bind(block)
	c.a.AddImm(a64D, a64D, -8, true)
	c.a.LoadIdx(a64C, a64A, a64D, false)
	c.a.StoreIdx(a64B, a64D, a64C)
	c.a.Cbnz(a64D, block, true)
	c.a.B(done)
	c.a.Bind(gather)
	c.a.Store(a64Ctx, vals, a64A)
	c.a.Load(a64D, a64B, abi.RestSlots+8)
	c.a.Cbz(a64D, done, true)
	c.a.Load(a64B, a64B, abi.RestSlots)
	c.a.Store(a64Ctx, slots, a64B)
	c.a.Bind(loop)
	c.a.AddImm(a64D, a64D, -1, true)
	c.a.Load(a64B, a64Ctx, slots)
	c.a.AddLsl(a64B, a64B, a64D, 2)
	c.a.LoadU32(a64B, a64B, 0)
	c.a.Load(a64A, a64Ctx, vals)
	c.a.LoadIdx(a64C, a64A, a64B, true)
	c.a.Load(a64A, a64Ctx, dst)
	c.a.AddLsl(a64A, a64A, a64D, 3)
	c.a.Store(a64A, 0, a64C)
	c.a.Cbnz(a64D, loop, true)
	c.a.Bind(done)
	young := c.a.NewLabel()
	c.a.LoadU32(a64C, a64Ctx, made)
	c.refToPtr(a64A, a64C)
	c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, young)
	c.heapRememberObj()
	c.a.Bind(young)
}

// defineNext is amd64's: a literal's field along its object's shape's
// first transition, or slow, having written nothing.
func (c *a64Compiler) defineNext(v *ssa.Value, site *ssa.CallSite, slow arm64.Label) {
	obj, val := abi.OffGoArgs, abi.OffGoArgs+goArgSize
	c.a.Load(a64A, a64Ctx, obj)
	c.heapExtractRef(a64A, a64A, a64B, c.enc.TagObject, slow)
	c.refToPtr(a64A, a64A)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectFlags)
	c.movImm(a64C, uint64(c.enc.FlagExtensible))
	c.a.Op(arm64.And, a64B, a64B, a64C, false)
	c.a.Cbz(a64B, slow, false)
	c.a.LoadU32(a64B, a64A, c.enc.HeaderAux32)
	c.heapShapePtr(a64B, a64B, a64C, slow)
	c.a.Load(a64D, a64B, c.enc.ShapeNext)
	c.a.Cbz(a64D, slow, true)
	c.a.LoadU32(a64C, a64B, c.enc.ShapeNextKey)
	c.movImm(arm64.X27, uint64(site.NameKey()))
	c.a.Cmp(a64C, arm64.X27, false)
	c.a.BCond(arm64.NE, slow)
	c.a.LoadU8(a64C, a64B, c.enc.ShapeNextFlags)
	c.a.CmpImm(a64C, int64(c.enc.PropDefault), false)
	c.a.BCond(arm64.NE, slow)
	// Next shape must have a live recordID.
	c.a.LoadU32(a64C, a64D, c.enc.ShapeRecordID)
	c.a.Cbz(a64C, slow, false)
	c.a.FMovToF(a64F0, a64C) // save next recordID
	// Must have backing buffer (Vals != 0).
	c.a.LoadU32(a64B, a64A, c.enc.ObjVals)
	c.a.Cbz(a64B, slow, false)
	c.heapObjPropsLen(a64B, a64A, a64C)
	c.a.FMovToF(a64F1, a64B)
	c.heapObjPropsCap(a64C, a64A, a64B)
	c.a.FMovFromF(a64B, a64F1)
	c.a.Cmp(a64B, a64C, true)
	c.a.BCond(arm64.HS, slow)
	indexed := c.a.NewLabel()
	c.a.CmpImm(a64B, int64(c.enc.LinearScan), true)
	c.a.BCond(arm64.LO, indexed)
	c.a.Load(a64C, a64D, c.enc.ShapeIndex)
	c.a.Cbz(a64C, slow, true)
	c.a.Bind(indexed)
	// Check inline vs out-of-line length update.
	ool, lenUpdated := c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU8(a64C, a64A, c.enc.ObjValn)
	c.a.CmpImm(a64C, 255, false)
	c.a.BCond(arm64.EQ, ool)
	c.a.CmpImm(a64B, 254, true)
	c.a.BCond(arm64.HS, slow)
	c.a.AddImm(a64C, a64B, 1, false)
	c.a.Store8(a64A, c.enc.ObjValn, a64C)
	c.a.B(lenUpdated)
	c.a.Bind(ool)
	c.heapObjPropsPtr(a64C, a64A)
	c.a.AddImm(a64D, a64B, 1, false)
	c.a.Store32(a64C, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64D)
	c.a.Bind(lenUpdated)
	// Commit next shape recordID and store the new property value.
	c.a.FMovFromF(a64C, a64F0)
	c.a.Store32(a64A, c.enc.HeaderAux32, a64C)
	if c.isTold(v.Args[0]) {
		c.checkTold()
	} else {
		c.a.FMovToF(a64F1, a64B)
		c.heapLayoutBarrier(true)
		c.a.FMovFromF(a64B, a64F1)
	}
	c.heapObjPropsPtr(a64C, a64A)
	c.a.AddLsl(a64C, a64C, a64B, 3)
	c.a.Load(a64A, a64Ctx, val)
	c.a.Store(a64C, 0, a64A)
	// Run StickyImmix property barrier.
	c.a.Load(a64D, a64Ctx, obj)
	c.a.AndImm(a64D, a64D, 0xFFFFFFFF, true)
	c.a.MovRR(a64C, a64B)
	c.heapPropBarrier(a64D, a64A, -1, a64C)
	c.keepObject(v, obj)
}

// arrayOperand is amd64's: a64B holds the Object Ref of the operand at the
// context's at, an array with no element kept as a property, or slow. It
// uses a64A and a64C.
func (c *a64Compiler) arrayOperand(at int32, slow arm64.Label) {
	c.a.Load(a64A, a64Ctx, at)
	c.heapExtractRef(a64B, a64A, a64C, c.enc.TagObject, slow)
	c.refToPtr(a64C, a64B)
	c.a.LoadU8(a64A, a64C, c.enc.ObjectClass)
	c.a.CmpImm(a64A, int64(c.enc.ClassArray), false)
	c.a.BCond(arm64.NE, slow)
	c.a.LoadU8(a64A, a64C, c.enc.ObjectFlags)
	c.movImm(a64C, uint64(c.enc.FlagSparse))
	c.a.Op(arm64.And, a64A, a64A, a64C, false)
	c.a.Cbnz(a64A, slow, false)
}

// iteratesPlainly is amd64's: slow unless the array whose Ref a64B holds
// iterates as Array.prototype's intrinsics do. It uses every scratch
// register.
func (c *a64Compiler) iteratesPlainly(iter uintptr, slow arm64.Label) {
	c.refToPtr(a64D, a64B)
	c.heapObjPropsLen(a64A, a64D, a64C)
	c.a.Cbnz(a64A, slow, true)
	c.movImm(a64C, uint64(iter))
	c.loadProtoPlain(a64A, a64B)
	c.a.Load(a64D, a64C, abi.IterProto)
	c.a.Cmp(a64A, a64D, true)
	c.a.BCond(arm64.NE, slow)
	for _, cell := range []int32{abi.IterCellArray, abi.IterCellIter} {
		c.a.Load(a64A, a64C, cell)
		c.a.Cbz(a64A, slow, true)
		c.a.LoadU8(a64A, a64A, 0)
		c.a.Cbz(a64A, slow, false)
	}
	for _, m := range [][3]int32{{abi.IterValuesObj, abi.IterValuesAt, abi.IterValuesFn}, {abi.IterNextObj, abi.IterNextAt, abi.IterNextFn}} {
		c.a.Load(a64A, a64C, m[0])
		c.refToPtr(a64A, a64A)
		c.heapObjPropsPtr(a64A, a64A)
		c.a.LoadU32(a64B, a64C, m[1])
		c.a.AddLsl(a64A, a64A, a64B, 3)
		c.a.Load(a64A, a64A, 0)
		c.a.Load(a64D, a64C, m[2])
		c.movImm(a64B, c.enc.TagObject)
		c.a.Op(arm64.Orr, a64D, a64D, a64B, true)
		c.a.Cmp(a64A, a64D, true)
		c.a.BCond(arm64.NE, slow)
	}
}

// spreadArgs is amd64's: the array a call spreads (ssa.CallSite's Spread),
// its elements' address and count left in the context, or slow. It uses
// every scratch register.
func (c *a64Compiler) spreadArgs(v *ssa.Value, site *ssa.CallSite, slow arm64.Label) {
	c.goArg(v, spreadArray, v.Args[2])
	c.arrayOperand(spreadArray, slow)
	if site.ArrayIter != 0 {
		c.iteratesPlainly(site.ArrayIter, slow)
		c.a.LoadU32(a64B, a64Ctx, spreadArray+goArgNum)
	}
	c.refToPtr(a64B, a64B)
	c.a.LoadU32(a64A, a64B, c.enc.ArrLen)
	c.a.CmpImm(a64A, abi.MaxGoArgs, true)
	c.a.BCond(arm64.HI, slow)
	c.a.LoadU32(a64C, a64B, c.enc.ArrElems)
	c.refToPtr(a64C, a64C)
	c.a.Store(a64Ctx, spreadCount, a64A)
	c.a.Store(a64Ctx, spreadFrom, a64C)
	loop, done, hole := c.a.NewLabel(), c.a.NewLabel(), slow
	if site.Protos[0].Object != 0 {
		hole = c.a.NewLabel()
		c.addColdFunc(func() {
			c.a.Bind(hole)
			c.spreadHoles(site, slow)
			c.a.B(done)
		})
	}
	c.a.AddLsl(a64A, a64C, a64A, 3)
	c.movImm(a64D, c.holeWord())
	c.a.Bind(loop)
	c.a.Cmp(a64C, a64A, true)
	c.a.BCond(arm64.HS, done)
	c.a.Load(a64B, a64C, 0)
	c.a.Cmp(a64B, a64D, true)
	c.a.BCond(arm64.EQ, hole)
	c.a.AddImm(a64C, a64C, 8, true)
	c.a.B(loop)
	c.a.Bind(done)
}

// spreadHoles is amd64's: the elements spreadArgs found copied to the
// context, undefined for each hole, or slow.
func (c *a64Compiler) spreadHoles(site *ssa.CallSite, slow arm64.Label) {
	c.a.LoadU32(a64B, a64Ctx, spreadArray+goArgNum)
	c.loadProtoPlain(a64A, a64B)
	c.movImm(a64C, uint64(site.Protos[0].Object))
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.NE, slow)
	c.noElementsDep()
	c.a.Load(a64A, a64Ctx, spreadCount)
	c.a.Load(a64B, a64Ctx, spreadFrom)
	c.a.AddLsl(a64A, a64B, a64A, 3)
	c.a.Store(a64Ctx, spreadEnd, a64A)
	c.a.AddImm(a64C, a64Ctx, int64(spreadHeld), true)
	c.a.Store(a64Ctx, spreadFrom, a64C)
	loop, value := c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Load(a64A, a64B, 0)
	c.movImm(a64D, c.holeWord())
	c.a.Cmp(a64A, a64D, true)
	c.a.BCond(arm64.NE, value)
	c.movImm(a64A, c.enc.Undefined)
	c.a.Bind(value)
	c.a.Store(a64C, 0, a64A)
	c.a.AddImm(a64B, a64B, 8, true)
	c.a.AddImm(a64C, a64C, 8, true)
	c.a.Load(a64A, a64Ctx, spreadEnd)
	c.a.Cmp(a64B, a64A, true)
	c.a.BCond(arm64.LO, loop)
}

// givenArgs is amd64's: the count of a forwarding call's arguments in n,
// where they start in a64A, the bytes from one to the next in stride.
func (c *a64Compiler) givenArgs(site *ssa.CallSite, n, stride arm64.Reg) {
	if !site.Spread {
		c.ownArgs(n, stride)
		return
	}
	c.a.Load(n, a64Ctx, spreadCount)
	c.a.Load(a64A, a64Ctx, spreadFrom)
	c.movImm(stride, uint64(c.enc.ValueSize))
}

// spreadElems is amd64's: an array spread by its elements, or slow, the
// target's length as it was.
func (c *a64Compiler) spreadElems(v *ssa.Value, site *ssa.CallSite, slow arm64.Label) {
	tgt, src := abi.OffGoArgs, abi.OffGoArgs+goArgSize
	tStoreRef := abi.OffNumberTemps + 0
	tOldLen := abi.OffNumberTemps + 8
	tNewLen := abi.OffNumberTemps + 16
	c.arrayOperand(src, slow)
	c.iteratesPlainly(site.ArrayIter, slow)
	c.arrayOperand(tgt, slow)
	c.refToPtr(a64B, a64B) // tgtPtr
	c.a.Load(a64C, a64Ctx, src)
	c.refToPtr(a64C, a64C)                // srcPtr
	c.a.LoadU32(a64D, a64C, c.enc.ArrLen) // srcLen
	c.a.LoadU32(a64A, a64B, c.enc.ArrLen) // tgtOldLen
	c.a.Store(a64Ctx, tOldLen, a64A)
	c.a.Op(arm64.Add, a64A, a64D, a64A, true) // newLen
	c.a.Store(a64Ctx, tNewLen, a64A)
	done := c.a.NewLabel()
	c.a.Cbz(a64D, done, true)
	c.a.LoadU32(a64C, a64C, c.enc.ArrElems)
	c.a.Cbz(a64C, slow, false)
	c.refToPtr(a64C, a64C)
	c.a.FMovToF(a64F0, a64C) // srcElemsPtr
	c.a.LoadU32(a64C, a64B, c.enc.ArrElems)
	c.a.Cbz(a64C, slow, false)
	c.a.AddImm(arm64.X27, a64C, -int64(c.enc.ValueArrayHdrSize/8), true)
	c.a.Store(a64Ctx, tStoreRef, arm64.X27) // storeRef
	c.refToPtr(a64C, a64C)                  // tgtElemsPtr
	c.a.LoadU32(a64B, a64C, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.HI, slow)
	// Tight copy loop: a64A = cur, a64B = dst, a64C = left, X27 = holeWord, a64D = val.
	c.a.Load(a64B, a64Ctx, tOldLen)
	c.a.AddLsl(a64B, a64C, a64B, 3)
	c.a.MovRR(a64C, a64D)
	c.a.FMovFromF(a64A, a64F0)
	c.movImm(arm64.X27, c.holeWord())
	loop := c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Load(a64D, a64A, 0)
	c.a.Cmp(a64D, arm64.X27, true)
	c.a.BCond(arm64.EQ, slow)
	c.a.Store(a64B, 0, a64D)
	c.a.AddImm(a64A, a64A, 8, true)
	c.a.AddImm(a64B, a64B, 8, true)
	c.a.AddImm(a64C, a64C, -1, true)
	c.a.Cbnz(a64C, loop, true)
	// Commit new length and run single StickyImmix range barrier for [oldLen, newLen).
	c.a.Load(a64A, a64Ctx, tgt)
	c.refToPtr(a64A, a64A)
	c.a.Load(a64C, a64Ctx, tNewLen)
	c.a.Store32(a64A, c.enc.ArrLen, a64C)
	c.a.Store32(a64A, c.enc.ArrArrayLen, a64C)
	c.a.Load(a64A, a64Ctx, tStoreRef)
	c.refToPtr(a64B, a64A)
	c.a.Store32(a64B, c.enc.VAInitLen, a64C)
	c.heapElemRangeBarrier(a64A, tOldLen, tNewLen)
	c.a.Bind(done)
	c.keepObject(v, tgt)
}

// appendElem is amd64's: an element appended where its array has room,
// or slow, having written nothing.
func (c *a64Compiler) appendElem(v *ssa.Value, slow arm64.Label) {
	tgt, val := abi.OffGoArgs, abi.OffGoArgs+goArgSize
	c.arrayOperand(tgt, slow)
	c.refToPtr(a64B, a64B)
	c.a.LoadU32(a64C, a64B, c.enc.ArrElems)
	c.a.Cbz(a64C, slow, false)
	c.a.FMovToF(a64F0, a64C) // save elemsRef
	c.refToPtr(a64C, a64C)
	c.a.LoadU32(a64A, a64B, c.enc.ArrLen)
	c.a.LoadU32(a64D, a64C, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
	c.a.Cmp(a64A, a64D, true)
	c.a.BCond(arm64.HS, slow)
	c.a.AddImm(a64D, a64A, 1, true)
	c.a.Store32(a64B, c.enc.ArrLen, a64D)
	c.a.Store32(a64B, c.enc.ArrArrayLen, a64D)
	c.a.Store32(a64C, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64D)
	c.a.AddLsl(a64C, a64C, a64A, 3)
	if holeConst(v.Args[1]) {
		c.movImm(a64D, c.holeWord())
	} else {
		c.a.Load(a64D, a64Ctx, val)
	}
	c.a.Store(a64C, 0, a64D)
	// StickyImmix element barrier on the backing ValueArray.
	c.a.MovRR(a64C, a64A)
	c.a.FMovFromF(a64A, a64F0)
	c.a.AddImm(a64A, a64A, -int64(c.enc.ValueArrayHdrSize/8), true)
	c.heapElemBarrier(a64A, a64C, a64D)
	c.keepObject(v, tgt)
}

// keyedHas is amd64's: key in obj natively where obj is an array and key
// an index, true where it names one of its dense elements that is no hole,
// false where it names none of a dense array whose prototypes are as they
// were; and where key is a string the VM's cache answers for obj. It uses
// A, B, C, D, F1 and F2, and no other.
func (c *a64Compiler) keyedHas(v *ssa.Value, slow arm64.Label) {
	fail := a64GuardLabel(c, slow)
	key, recv := v.Args[0], v.Args[1]
	protos := c.f.ArrayProtos
	absent, named := slow, slow
	if protos[0].Object != 0 {
		absent = c.a.NewLabel()
	}
	if c.f.HasCache != 0 {
		named = c.a.NewLabel()
	}
	if w := c.gpr(key, a64A); w != a64A {
		c.a.MovRR(a64A, w)
	}
	c.movImm(a64B, abi.NumberLimit)
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.HS, named)
	c.a.FMovToF(a64F2, a64A)
	c.a.Fcvtzs(a64B, a64F2)
	c.a.Scvtf(a64F2, a64B, true)
	c.a.FMovFromF(a64C, a64F2)
	c.a.Cmp(a64C, a64A, true)
	fail.jump(arm64.NE)
	c.a.FMovToF(a64F2, a64B)
	w := c.gpr(recv, a64A)
	c.heapExtractRef(a64B, w, a64C, c.enc.TagObject, slow)
	c.a.FMovToF(a64F1, a64B) // save objRef
	c.refToPtr(a64B, a64B)
	c.a.LoadU8(a64C, a64B, c.enc.ObjectClass)
	c.a.CmpImm(a64C, int64(c.enc.ClassArray), false)
	fail.jump(arm64.NE)
	c.a.FMovFromF(a64A, a64F2)
	c.a.LoadU32(a64C, a64B, c.enc.ArrLen)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.HS, absent)
	c.a.LoadU32(a64B, a64B, c.enc.ArrElems)
	c.refToPtr(a64B, a64B)
	c.a.AddLsl(a64A, a64B, a64A, 3)
	c.a.Load(a64C, a64A, 0)
	c.movImm(a64D, c.holeWord())
	c.a.Cmp(a64C, a64D, true)
	c.a.BCond(arm64.EQ, absent)
	keep := c.keepDisp(v.Index)
	answer := func(yes bool) {
		word := c.enc.False
		if yes {
			word = c.enc.True
		}
		c.movImm(a64C, word)
		c.a.Store(c.kvr(), keep, a64C)
	}
	answer(true)
	done := c.a.NewLabel()
	if protos[0].Object != 0 {
		c.a.B(done)
		c.a.Bind(absent)
		c.a.FMovFromF(a64A, a64F2)
		c.a.ShiftImm(arm64.Lsr, a64A, a64A, 31, true)
		c.a.Cbnz(a64A, slow, true)
		c.a.FMovFromF(a64D, a64F1) // objRef
		c.refToPtr(a64B, a64D)
		c.a.LoadU8(a64B, a64B, c.enc.ObjectFlags)
		c.movImm(a64C, uint64(c.enc.FlagSparse))
		c.a.Tst(a64B, a64C, false)
		fail.jump(arm64.NE)
		c.loadProtoPlain(a64B, a64D)
		c.movImm(a64C, uint64(protos[0].Object))
		c.a.Cmp(a64B, a64C, true)
		fail.jump(arm64.NE)
		c.noElementsDep()
		answer(false)
	}
	if c.f.HasCache != 0 {
		c.a.B(done)
		// A string, its Ref in F2, of an object, its Ref in F1 and its *shape
		// in C, which the cache's entry at its slot, in A, answers.
		c.a.Bind(named)
		c.heapExtractRef(a64B, a64A, a64C, c.enc.TagString, slow)
		c.a.FMovToF(a64F2, a64B) // keyRef
		w := c.gpr(recv, a64A)
		c.heapExtractRef(a64B, w, a64C, c.enc.TagObject, slow)
		c.a.FMovToF(a64F1, a64B) // objRef
		c.refToPtr(a64B, a64B)
		c.a.LoadU32(a64C, a64B, c.enc.HeaderAux32)
		c.heapShapePtr(a64C, a64C, a64D, slow)
		c.a.FMovFromF(a64A, a64F2)
		// Matches vm.hasSetOf: ((uint64(key) >> 1) ^ (shapePtr >> 4)) * HasCacheMul.
		c.a.ShiftImm(arm64.Lsr, a64A, a64A, 1, true)
		c.a.ShiftImm(arm64.Lsr, a64D, a64C, 4, true)
		c.a.Op(arm64.Eor, a64A, a64A, a64D, true)
		c.movImm(a64D, abi.HasCacheMul)
		c.a.Mul(a64A, a64A, a64D)
		c.a.ShiftImm(arm64.Lsr, a64A, a64A, 64-abi.HasCacheBits+abi.HasCacheWaysLog, true)
		c.a.ShiftImm(arm64.Lsl, a64A, a64A, hasEntryShift+abi.HasCacheWaysLog, true)
		c.movImm(a64D, uint64(c.f.HasCache))
		c.a.Load(a64D, a64D, 0)
		c.a.Op(arm64.Add, a64A, a64A, a64D, true)
		hit := c.a.NewLabel()
		for way := range abi.HasCacheWays {
			next := slow
			if way < abi.HasCacheWays-1 {
				next = c.a.NewLabel()
			}
			c.a.LoadU32(a64D, a64A, abi.HasEntryKey)
			c.a.FMovFromF(a64B, a64F2)
			c.a.Cmp(a64D, a64B, false)
			c.a.BCond(arm64.NE, next)
			c.a.Load(a64D, a64A, abi.HasEntryShape)
			c.a.Cmp(a64D, a64C, true)
			c.a.BCond(arm64.NE, next)
			c.a.LoadU32(a64B, a64C, c.enc.ShapeProto)
			c.a.LoadU32(a64D, a64A, abi.HasEntryProto)
			c.a.Cmp(a64B, a64D, false)
			c.a.BCond(arm64.NE, next)
			if way < abi.HasCacheWays-1 {
				c.a.B(hit)
				c.a.Bind(next)
				c.a.AddImm(a64A, a64A, abi.HasEntrySize, true)
			}
		}
		c.a.Bind(hit)
		c.a.Load(a64B, a64A, abi.HasEntryCell)
		c.a.LoadU8(a64B, a64B, 0)
		c.a.Cbz(a64B, slow, false)
		c.a.LoadU8(a64B, a64A, abi.HasEntryHas)
		no := c.a.NewLabel()
		c.a.Cbz(a64B, no, false)
		answer(true)
		c.a.B(done)
		c.a.Bind(no)
		answer(false)
	}
	c.a.Bind(done)
}

// lengthWrite is amd64's: an array's length written natively where it
// shortens a dense array or leaves it as it is. It uses A, B, C, D, F1 and
// F2, and no other.
func (c *a64Compiler) lengthWrite(v *ssa.Value, slow arm64.Label) {
	fail := a64GuardLabel(c, slow)
	recv, x := v.Args[0], v.Args[1]
	if w := c.gpr(x, a64A); w != a64A {
		c.a.MovRR(a64A, w)
	}
	c.movImm(a64B, abi.NumberLimit)
	c.a.Cmp(a64A, a64B, true)
	fail.jump(arm64.HS)
	c.a.FMovToF(a64F1, a64A)
	c.a.Fcvtzs(a64B, a64F1)
	c.a.Scvtf(a64F1, a64B, true)
	c.a.FMovFromF(a64C, a64F1)
	c.a.Cmp(a64C, a64A, true)
	fail.jump(arm64.NE)
	c.a.FMovToF(a64F2, a64B)
	w := c.gpr(recv, a64A)
	c.heapExtractRef(a64B, w, a64C, c.enc.TagObject, slow)
	c.refToPtr(a64B, a64B)
	c.a.LoadU8(a64C, a64B, c.enc.ObjectClass)
	c.a.CmpImm(a64C, int64(c.enc.ClassArray), false)
	fail.jump(arm64.NE)
	c.a.LoadU8(a64C, a64B, c.enc.ObjectFlags)
	c.movImm(a64D, uint64(c.enc.FlagLengthWritable|c.enc.FlagSparse|c.enc.FlagShared))
	c.a.Op(arm64.And, a64C, a64C, a64D, false)
	c.a.CmpImm(a64C, int64(c.enc.FlagLengthWritable), false)
	fail.jump(arm64.NE)
	c.heapObjPropsLen(a64C, a64B, a64D)
	c.a.Cbnz(a64C, slow, true)
	c.a.FMovFromF(a64A, a64F2)
	c.a.LoadU32(a64C, a64B, c.enc.ArrLen)
	c.a.Cmp(a64A, a64C, true)
	fail.jump(arm64.HI)
	c.a.Store32(a64B, c.enc.ArrLen, a64A)
	c.a.Store32(a64B, c.enc.ArrArrayLen, a64A)
	loop, cleared := c.a.NewLabel(), c.a.NewLabel()
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.HS, cleared)
	c.a.LoadU32(a64B, a64B, c.enc.ArrElems)
	c.refToPtr(a64B, a64B)
	c.a.Store32(a64B, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64A)
	c.a.ShiftImm(arm64.Lsl, a64A, a64A, 3, true)
	c.a.ShiftImm(arm64.Lsl, a64C, a64C, 3, true)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.Op(arm64.Add, a64C, a64C, a64B, true)
	c.movImm(a64D, c.enc.Undefined)
	c.a.Bind(loop)
	c.a.Cmp(a64A, a64C, true)
	c.a.BCond(arm64.HS, cleared)
	c.a.Store(a64A, 0, a64D)
	c.a.AddImm(a64A, a64A, 8, true)
	c.a.B(loop)
	c.a.Bind(cleared)
	keep := c.keepDisp(v.Index)
	c.movImm(a64C, c.enc.Undefined)
	c.a.Store(c.kvr(), keep, a64C)
}

// storeByFlag is amd64's: ptrStore, plainly or marking as the collector's
// flag says, the pointer of Go's in a64C to the address in a64A.
func (c *a64Compiler) storeByFlag() {
	marked, done := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(a64B, c.enc.WriteBarrier)
	c.a.LoadU8(a64B, a64B, 0)
	c.a.Cbnz(a64B, marked, false)
	c.ptrStore(false)
	c.a.Bind(done)
	c.addCold(a64Cold{kind: a64ColdStoreByFlag, l0: marked, l1: done})
}

// mapStep is amd64's: a for...of's step of a Map's or a Set's iterator.
// Under the engine heap, jsMap uses a ValueArray entriesRef plus a separate
// seqs slice, so Map/Set iteration delegates to Go's iterStep via slow.
// mapStep is amd64's: a for...of's step over a Map's or Set's keys or values,
// the cursor's state in D, or on to slow for any other iterator or deleted/end
// entry. It uses A, B, C, D, F0 and F1, and no other.
func (c *a64Compiler) mapStep(v *ssa.Value, nexts [2]uintptr, slow arm64.Label) {
	fail := a64GuardLabel(c, slow)
	have := c.a.NewLabel()
	c.a.Load(a64A, a64D, c.enc.IterNext)
	c.heapExtractRef(a64B, a64A, a64C, c.enc.TagObject, slow)
	for _, n := range nexts {
		if n != 0 {
			c.movImm(a64C, uint64(n))
			c.a.Cmp(a64B, a64C, false)
			c.a.BCond(arm64.EQ, have)
		}
	}
	c.a.B(slow)
	c.a.Bind(have)
	c.a.Load(a64A, a64D, c.enc.IterIter)
	c.heapExtractRef(a64B, a64A, a64C, c.enc.TagObject, slow)
	c.objectData(a64D, a64B, a64C, c.enc.MapIterData, fail)
	c.a.LoadU8(a64C, a64D, c.enc.MapIterDone)
	c.a.Cbnz(a64C, slow, false)
	kind := c.a.NewLabel()
	c.a.LoadU8(a64C, a64D, c.enc.MapIterKind)
	c.a.CmpImm(a64C, int64(c.enc.MapKeys), false)
	c.a.BCond(arm64.EQ, kind)
	c.a.CmpImm(a64C, int64(c.enc.MapValues), false)
	fail.jump(arm64.NE)
	c.a.Bind(kind)
	c.a.Load(a64A, a64D, c.enc.MapIterMap)
	c.a.Cbz(a64A, slow, true)
	c.a.LoadU32(a64B, a64D, c.enc.MapIterGen)
	c.a.LoadU32(a64C, a64A, c.enc.MapGen)
	c.a.Cmp(a64B, a64C, false)
	fail.jump(arm64.NE)
	c.a.Load(a64B, a64D, c.enc.MapIterAt)
	c.a.Load(a64C, a64A, c.enc.MapEntriesLen)
	c.a.Cmp(a64B, a64C, true)
	fail.jump(arm64.HS)
	c.a.FMovToF(a64F0, a64A) // save *jsMap
	c.a.FMovToF(a64F1, a64B) // save idx
	c.a.LoadU32(a64A, a64A, c.enc.MapEntries)
	c.a.Cbz(a64A, slow, false)
	c.refToPtr(a64A, a64A)
	c.a.AddImm(a64A, a64A, int64(c.enc.ValueArrayHdrSize), true)
	c.a.AddLsl(a64A, a64A, a64B, 4) // 2 8-byte Values (key, value) per entry
	c.a.Load(a64C, a64A, 0)
	c.movImm(a64B, c.enc.MapDeleted)
	c.a.Cmp(a64C, a64B, true)
	fail.jump(arm64.EQ)
	values, got := c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU8(a64B, a64D, c.enc.MapIterKind)
	c.a.CmpImm(a64B, int64(c.enc.MapKeys), false)
	c.a.BCond(arm64.NE, values)
	c.a.B(got)
	c.a.Bind(values)
	c.a.Load(a64C, a64A, 8)
	c.a.Bind(got)
	c.movImm(a64B, c.enc.Uninitialized)
	c.a.Cmp(a64C, a64B, true)
	fail.jump(arm64.EQ)
	c.a.Store(c.kvr(), c.keepDisp(v.Index), a64C)
	c.a.FMovFromF(a64B, a64F1)
	c.a.AddImm(a64C, a64B, 1, true)
	c.a.Store(a64D, c.enc.MapIterAt, a64C)
	c.a.FMovFromF(a64A, a64F0)
	c.a.Load(a64A, a64A, c.enc.MapSeqs)
	c.a.AddLsl(a64A, a64A, a64B, 3)
	c.a.Load(a64B, a64A, 0)
	c.a.Store(a64D, c.enc.MapIterLast, a64B)
}

// goCallOp is goCall's, of the call of Go op, as amd64's, every
// allocatable register saved across it if saving.
// goArg writes x's 8-byte Value to the context's operand at at, as amd64's does.
func (c *a64Compiler) goArg(v *ssa.Value, at int32, x *ssa.Value) {
	var w arm64.Reg
	if remat(x) && (v == nil || !c.held(x, v)) {
		c.materialize(x, a64A)
		w = a64A
	} else {
		w = c.gpr(x, a64A)
	}
	c.a.Store(a64Ctx, at+goArgNum, w)
	if v != nil && c.addAt == v {
		number := c.a.NewLabel()
		c.movImm(a64B, abi.NumberLimit)
		c.a.Cmp(w, a64B, true)
		c.a.BCond(arm64.LO, c.addLeft(v, at, number))
		c.a.Bind(number)
	}
}

// addLeft is amd64's.
func (c *a64Compiler) addLeft(v *ssa.Value, at int32, number arm64.Label) arm64.Label {
	if v == nil || c.addAt != v || at != abi.OffGoArgs {
		return number
	}
	c.addAt = nil
	nums := c.a.NewLabel()
	c.addCold(a64Cold{kind: a64ColdAddNumbers, l0: nums, l1: number, l2: c.addDone, v: v})
	return nums
}

// tailSelf is a call in tail position, as amd64's: deep in the stack, a
// call of the frame's own closure is a jump to the code's start, its
// arguments the frame's parameters; in a native callee's frame, one of a
// function the call has, a jump to its code, its frame in this one's
// place (tailJump). Register code's writes its window to its registers, as
// amd64's (ssa.TailWindow), and polls only where its start does not
// (ssa.TailPolled). All but the depth's check is out of line (tailDeep),
// as amd64's.
func (c *a64Compiler) tailSelf(v *ssa.Value, guard a64Guard) {
	shallow, deep := c.a.NewLabel(), c.a.NewLabel()
	c.depthPast(0, abi.OffBoundsDepthTail, a64A, a64B)
	c.a.BCond(arm64.HS, deep)
	gl, gf := encodeA64Guard(v, guard)
	c.addCold(a64Cold{kind: a64ColdTailSelf, v: v, l0: deep, l1: shallow, l2: gl, flags: gf})
	c.a.Bind(shallow)
}

// tailGoBuiltin is amd64's: on to shallow, the call of Go, for a native
// callee's frame's call of a function of no closure -- in a64C where
// loaded, else in the level's header -- else to leave. It uses a64A to
// a64C.
func (c *a64Compiler) tailGoBuiltin(leave, shallow arm64.Label, loaded bool) {
	c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelDepth))
	c.a.ShiftImm(arm64.Lsl, a64A, a64A, 63, true)
	c.a.Cbnz(a64A, leave, true)
	if !loaded {
		c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelCallCallee))
	}
	c.objectData(a64B, a64C, a64C, c.enc.FuncData, a64GuardLabel(c, leave))
	c.a.Load(a64B, a64B, c.enc.FuncClosure)
	c.a.Cbnz(a64B, leave, true)
	c.a.B(shallow)
}

// tailDeep is tailSelf's call deep in the stack, out of line, as amd64's:
// a callee it has nothing to jump to in a native callee's frame goes on to
// shallow where the call made there is Go's (ssa.TailGo).
func (c *a64Compiler) tailDeep(v *ssa.Value, guard a64Guard, shallow arm64.Label) {
	args, entry := v.Args[1:], c.entryAt(0)
	var this *ssa.Value
	if v.Key&1 != 0 {
		args, this = args[:len(args)-1], args[len(args)-1]
	}
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	if entry == nil || len(args)+1 > abi.MaxGoArgs {
		c.a.B(stub)
		return
	}
	miss := stub
	if v.Key&ssa.TailGo != 0 && c.enc.CallGo != 0 {
		// As amd64's: a native callee's frame's call of Go of a built-in,
		// a frame Go entered and a closure's call leaving.
		miss = c.a.NewLabel()
		c.addCold(a64Cold{kind: a64ColdTailGoBuiltin, l0: miss, l1: stub, l2: shallow})
	}
	if v.Key&ssa.TailPolled == 0 {
		poll, polled := c.a.NewLabel(), c.a.NewLabel()
		c.countBudget()
		c.a.BCond(arm64.LE, poll)
		c.addCold(a64Cold{kind: a64ColdTailPoll, v: v, l0: poll, l1: polled})
		c.a.Bind(polled)
	}
	c.a.Load(a64A, c.ownBase(abi.LevelTailFrame), c.ownDisp(abi.LevelTailFrame, abi.OffTailFrame))
	c.a.CmpImm(a64A, 0, true)
	guard.jump(arm64.EQ)
	if v.Key&ssa.TailCells != 0 {
		// As amd64's: a native callee's frame alone (ssa.TailCells).
		c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelDepth))
		c.a.ShiftImm(arm64.Lsl, a64A, a64A, 63, true)
		c.a.Cbnz(a64A, stub, true)
	}
	if !c.reference(v.Args[0], c.enc.TagObject, guard) {
		return
	}
	c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), a64C)
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	// As amd64's: the window's function and a plain call's receiver not
	// staged (tailUnstaged).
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
	c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.objectData(a64B, a64C, a64C, c.enc.FuncData, guard)
	c.a.Load(a64B, a64B, c.enc.FuncClosure)
	c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelClosure))
	c.a.Cmp(a64A, a64B, true)
	c.a.BCond(arm64.NE, other)
	// As amd64's: the function itself, not another of its template.
	c.a.LoadU32(a64A, a64Locals, 0)
	c.a.LoadU32(a64C, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.a.Cmp(a64A, a64C, false)
	c.a.BCond(arm64.NE, other)
	slots := int(v.Const.Bits)
	if v.Key&ssa.TailWindow != 0 {
		// Register code's window: its function, receiver, parameters and
		// bindings, which the interpreter's call makes and its code's
		// start reads -- not its temporaries, which the code writes before
		// it reads them, as a native call leaves them (windowSetup).
		slots = min(slots, c.tailRegs())
	}
	for i := range slots {
		nb, nd := c.slotAddr(i, a64C)
		if i == 0 && fnDirect {
			c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.AndImm(a64A, a64A, 0xFFFFFFFF, true)
			c.movImm(a64B, c.enc.TagObject)
			c.a.Op(arm64.Orr, a64A, a64A, a64B, true)
			c.a.Store(nb, nd, a64A)
			continue
		}
		if i == 1 && v.Key&ssa.TailArrow != 0 {
			// An arrow's register 1, the this it captured, which a call
			// of itself keeps (amd64's).
			continue
		}
		if i < v.Index && i < len(args) && !(i == 0 && fnDirect || i == 1 && thisUndef) {
			at := abi.OffGoArgs + int32(i)*size
			c.a.Load(a64A, a64Ctx, at+goArgNum)
			c.a.Store(nb, nd, a64A)
			continue
		}
		c.movImm(a64A, c.enc.Undefined)
		c.a.Store(nb, nd, a64A)
	}
	if v.Key&2 != 0 {
		at := abi.OffGoArgs + int32(len(args))*size
		none := c.a.NewLabel()
		c.a.Load(a64A, a64Ctx, at+goArgNum)
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis), a64A)
		c.a.Load(a64C, c.ownBase(abi.LevelFrameThis), c.ownDisp(abi.LevelFrameThis, abi.OffFrameThis))
		c.a.Cbz(a64C, none, true)
		c.a.Store(a64C, 0, a64A)
		c.a.Bind(none)
	}
	if v.Key&ssa.TailWindow != 0 {
		// Register code's receiver, its register 1: the VM's frame's too,
		// if Go entered the code with it (amd64's).
		at := abi.OffGoArgs + size
		none := c.a.NewLabel()
		c.a.Load(a64C, c.ownBase(abi.LevelFrameThis), c.ownDisp(abi.LevelFrameThis, abi.OffFrameThis))
		c.a.Cbz(a64C, none, true)
		if v.Key&ssa.TailArrow != 0 {
			// An arrow's: the this it captured, its register 1, kept.
			nb, nd := c.slotAddr(1, a64B)
			c.a.Load(a64A, nb, nd)
			c.a.Store(a64C, 0, a64A)
		} else if thisUndef {
			c.movImm(a64A, c.enc.Undefined)
			c.a.Store(a64C, 0, a64A)
		} else {
			c.a.Load(a64A, a64Ctx, at+goArgNum)
			c.a.Store(a64C, 0, a64A)
		}
		c.a.Bind(none)
	}
	c.a.B(c.startLabel())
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
	if window && c.enc.HintSlotSize == 32 && c.enc.LinkBody != 0 && c.enc.LinkFrame != 0 && c.enc.LinkParams != 0 && c.enc.LinkFlags != 0 {
		for _, t := range v.Calls() {
			// Any site of the call's, generic or not: past the functions it
			// jumps to, any other with code goes through its link, where Go
			// had made the call at a host exit at every such call, the call
			// never compiled again for it -- as a deep call in tail
			// position is one the caller's next compile does not learn.
			if t.Go == 0 && !t.Forward && !t.Super && t.Pool == 0 && (t.Via == 0 || genericVia(t)) && t.Table == 0 && t.Global == 0 && t.GenericRealm != 0 {
				gen = t
				break
			}
		}
	}
	lt := c.tailLink(v, len(args), fnDirect, thisUndef, miss)
	if len(sites) == 0 && gen == nil {
		c.a.B(lt)
		return
	}
	if !window || c.enc.CallGo == 0 {
		// As amd64's: a native callee's frame, or register code's in a
		// frame Go entered too (windowTailJump).
		c.nativeCaller(a64A, stub, false)
	}
	var again arm64.Label
	for k, t := range sites {
		next := c.a.NewLabel()
		c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelCallCallee))
		if t.Via != 0 {
			c.movImm(a64B, uint64(t.Via))
			c.a.Cmp(a64C, a64B, true)
			c.a.BCond(arm64.NE, next)
			gFn := abi.OffGoArgs + size
			c.a.Load(a64A, a64Ctx, gFn+goArgNum)
			c.heapExtractRef(a64C, a64A, a64B, c.enc.TagObject, next)
		}
		if t.ByCode != 0 {
			if t.Via != 0 {
				byMiss, byHit := c.a.NewLabel(), c.a.NewLabel()
				c.byCode(t, 0, false, byMiss)
				c.a.B(byHit)
				c.a.Bind(byMiss)
				c.movImm(a64A, uint64(t.Via))
				c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), a64A)
				c.a.B(next)
				c.a.Bind(byHit)
			} else {
				again = c.byCode(t, again, byCodeNext(sites, k), next)
			}
		} else {
			c.movImm(a64B, uint64(t.Callee))
			c.a.Cmp(a64C, a64B, true)
			c.a.BCond(arm64.NE, next)
		}
		if window {
			c.windowTailJump(v, t, len(args), fnDirect, thisUndef, guard, lt)
		} else {
			c.tailJump(t, len(args), this != nil, guard)
		}
		c.a.Bind(next)
	}
	if gen != nil && (gen.Via == 0 || len(args) >= 2 && !thisUndef) {
		miss := lt
		if gen.Via != 0 {
			miss = stub
		}
		c.genericWindowTailJump(v, gen, len(args), fnDirect, thisUndef, miss)
	}
	c.a.B(lt)
}

// tailLink is amd64's: the VM's linkTail where a call in tail position's
// callee has no code it jumps to, the call's kind and argument count in
// a64A, the level's depth word in a64C.
func (c *a64Compiler) tailLink(v *ssa.Value, n int, fn, this bool, stub arm64.Label) arm64.Label {
	if c.enc.LinkTailRoutine == 0 || v.Key&ssa.TailWindow == 0 || c.f.GenEntry || n < 2 || n > abi.MaxGoArgs || n-2 > 0xff {
		return stub
	}
	l := c.a.NewLabel()
	c.addCold(a64Cold{kind: a64ColdTailLink, l0: l, l1: stub, i0: int32(n), flags: uint8(b2u(fn) | b2u(this)<<1)})
	return l
}

// startLabel is amd64's.
func (c *a64Compiler) startLabel() arm64.Label {
	if c.bodyAtSet {
		return c.bodyAt
	}
	if c.enteredAtSet {
		return c.enteredAt
	}
	return c.labels[c.entryAt(0).ID]
}

// checkWindow is amd64's: a trap where the window at window is not where the
// VM's stack's top is. It uses a, b and the flags.
func (c *a64Compiler) checkWindow(window, a, b arm64.Reg) {
	if !c.enc.CheckRefs {
		return
	}
	ok := c.a.NewLabel()
	c.callFrame(a, b)
	c.a.Cmp(a, window, true)
	c.a.BCond(arm64.EQ, ok)
	c.a.Word(0xD4200000) // BRK
	c.a.Bind(ok)
}

// verifyNoNewTarget is amd64's, through r.
func (c *a64Compiler) verifyNoNewTarget(r arm64.Reg) {
	if !verifyResults {
		return
	}
	none := c.a.NewLabel()
	c.a.Load(r, a64Ctx, abi.OffNewTarget)
	c.a.Cbz(r, none, true)
	c.a.Word(0xD4200000) // BRK
	c.a.Bind(none)
}

// tailEntry is register code's entry for another function's call in tail
// position (ssa.Func's TailEntry), as amd64's: what its call entry makes
// past the window, of its own frame's size -- the VM's stack's top and
// high water -- its bindings past its parameters undefined, then the
// start.
func (c *a64Compiler) tailEntry() {
	vs := int32(c.enc.ValueSize)
	c.a.AddImm(a64Stack, a64Locals, int64(c.callRegs()+c.f.Scratch)*int64(vs), true)
	if c.f.FrameArgs {
		// As amd64's: past its argument area, clamped count kept in R6 for
		// StackTop and argsEntry.
		c.areaArgc(arm64.Reg(6))
		c.a.AddLsl(a64Stack, a64Stack, arm64.Reg(6), c.valueShift())
	}
	// As amd64's: the frame given, its header, of the closure its caller's
	// call found.
	c.a.Store(a64Ctx, abi.OffGiven, a64Ctx)
	c.verifyNoNewTarget(a64B)
	c.a.Load(a64B, a64Ctx, abi.OffCallClosure)
	c.headerAt(a64Stack, a64B)
	c.functionAt(a64Stack, a64Locals, 0, a64B)
	c.derivedEntry(a64A, a64B, a64C)
	c.baseIndex(a64B)
	c.a.AddImm(a64B, a64B, int64(c.callFrameSize()), true)
	if c.f.FrameArgs {
		c.a.AddLsl(a64B, a64B, arm64.Reg(6), 0)
	}
	c.a.Load(a64C, a64Ctx, abi.OffStackTop)
	c.a.Store(a64C, 0, a64B)
	same := c.a.NewLabel()
	c.a.Load(a64D, a64Ctx, abi.OffHighSeen)
	c.a.Cmp(a64B, a64D, true)
	c.a.BCond(arm64.LS, same)
	kept := c.a.NewLabel()
	c.a.Load(a64C, a64Ctx, abi.OffStackHigh)
	c.a.Load(a64D, a64C, 0)
	c.a.Cmp(a64B, a64D, true)
	c.a.BCond(arm64.LS, kept)
	c.a.Store(a64C, 0, a64B)
	c.a.MovRR(a64D, a64B)
	c.a.Bind(kept)
	c.a.Store(a64Ctx, abi.OffHighSeen, a64D)
	c.a.Bind(same)
	if c.f.FrameArgs {
		// As amd64's: its arguments in its argument area.
		c.argsEntry(a64Locals, arm64.Reg(5), arm64.Reg(6), false)
	}
	if c.tailInits() {
		c.movImm(a64A, c.enc.Undefined)
		for i := c.f.Params; i < c.f.InitLocals(); i++ {
			c.a.Store(a64Locals, int32(i)*vs, a64A)
		}
	}
	if c.enteredAtSet {
		// As amd64's: past Go's entries' reads of the frame's registers.
		c.a.B(c.enteredAt)
		return
	}
	c.a.B(c.labels[c.entryAt(0).ID])
}

// windowTailJump is tailSelf's call of t, register code's callee, as
// amd64's.
func (c *a64Compiler) windowTailJump(v *ssa.Value, t *ssa.CallSite, n int, fn, this bool, guard a64Guard, noBody arm64.Label) {
	vs, size := int32(c.enc.ValueSize), int32(unsafe.Sizeof(abi.GoArg{}))
	link := uint64(t.Entry) - uint64(c.enc.LinkEntry)
	c.movImm(a64A, link)
	c.a.Load(a64B, a64A, c.enc.LinkBody)
	c.a.CmpImm(a64B, 0, true)
	// A callee with no body to jump to: linkTail's, as amd64's.
	c.a.BCond(arm64.EQ, noBody)
	// As amd64's: the room for its window, a constant.
	c.baseIndex(a64B)
	c.a.AddImm(a64B, a64B, int64(t.LocalCount), true)
	c.a.Load(a64A, a64Ctx, abi.OffStackEnd)
	c.a.Cmp(a64B, a64A, true)
	guard.jump(arm64.HI)
	// As amd64's: the frame's depth set directly into a64Depth past the last
	// exit on the hot native-callee path; saved in SpillTemp only on the cold
	// Go-entered root path.
	c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelDepth))
	via := t.Via != 0
	// As amd64's: the window's function, where fn, the callee.
	writeFn := !via && fn && t.Params > 0 && t.LocalCount > 0
	rest := c.a.NewLabel()
	if via && c.enc.CallGo != 0 {
		// As amd64's: in a frame Go entered, Go gives it to f first, the
		// operands staged one down for it and back after.
		coldRoot := c.a.NewLabel()
		c.a.ShiftImm(arm64.Lsl, a64B, a64A, 63, true)
		c.a.Cbnz(a64B, coldRoot, true)
		c.a.MovRR(a64Depth, a64A)
		st, _ := c.goState(ssa.TailToOp(n < 3, v.State.PC), 0, v, nil)
		st.Depth = uint32(max(0, n-3))
		stub := c.stubLabel(v.State, exitKind(v.Aux))
		c.addCold(a64Cold{kind: a64ColdTailWindowRoot, l0: coldRoot, l1: stub, l2: rest, i0: int32(n), i1: int32(len(c.goCalls) - 1), op: uint64(int64(c.budget)), flags: 1})
	} else if via {
		// As amd64's: code that calls no Go, only in a native callee's
		// frame (bit 0 clear).
		c.a.ShiftImm(arm64.Lsl, a64B, a64A, 63, true)
		c.a.CmpImm(a64B, 0, true)
		guard.jump(arm64.NE)
		c.a.MovRR(a64Depth, a64A)
	} else if c.enc.CallGo != 0 {
		// As amd64's: in a frame Go entered, Go gives it to the callee
		// first (ssa.GoTailTo) out of line, or the call leaves at v's exit.
		coldRoot := c.a.NewLabel()
		// a64A holds LevelDepth from above: bit 0 clear for a native callee.
		c.a.ShiftImm(arm64.Lsl, a64B, a64A, 63, true)
		c.a.Cbnz(a64B, coldRoot, true)
		c.a.MovRR(a64Depth, a64A)
		if writeFn {
			c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.AndImm(a64A, a64A, 0xFFFFFFFF, true)
			c.movImm(a64B, c.enc.TagObject)
			c.a.Op(arm64.Orr, a64A, a64A, a64B, true)
			c.a.Store(a64Locals, 0, a64A)
		}
		st, _ := c.goState(ssa.TailToOp(this, v.State.PC), 0, v, nil)
		// As amd64's: staged argument count past callee and receiver for FrameArgs callees.
		st.Depth = uint32(max(0, n-2))
		stub := c.stubLabel(v.State, exitKind(v.Aux))
		c.addCold(a64Cold{kind: a64ColdTailWindowRoot, l0: coldRoot, l1: stub, l2: rest, i0: int32(n), i1: int32(len(c.goCalls) - 1), op: uint64(int64(c.budget)), flags: uint8(b2u(fn)<<1 | b2u(this)<<2 | b2u(writeFn)<<3)})
	} else {
		c.a.MovRR(a64Depth, a64A)
		if writeFn {
			c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
			c.a.AndImm(a64A, a64A, 0xFFFFFFFF, true)
			c.movImm(a64B, c.enc.TagObject)
			c.a.Op(arm64.Orr, a64A, a64A, a64B, true)
			c.a.Store(a64Locals, 0, a64A)
		}
	}
	c.a.Bind(rest)
	// As amd64's: its receiver and parameters alone, the receiver
	// undefined where this.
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
			c.a.Load(a64A, a64Ctx, g+goArgNum)
			c.a.Store(a64Locals, at, a64A)
		default:
			c.movImm(a64A, c.enc.Undefined)
			c.a.Store(a64Locals, at, a64A)
		}
	}
	if t.ByCode == 0 {
		// As amd64's: its closure, for its tail entry's header.
		c.movImm(a64A, uint64(t.Closure))
		c.a.Store(a64Ctx, abi.OffCallClosure, a64A)
	}
	c.a.Store(a64Ctx, abi.OffTailReturn, arm64.ZR)
	if t.Tail {
		c.movImm(a64A, b2u(t.TailFrame))
		c.a.Store(c.lvr(), c.lvo(abi.OffTailFrame), a64A)
		if via {
			c.a.Store(c.lvr(), c.lvo(abi.OffFrameThis), arm64.ZR)
		}
	}
	if t.FrameArgs {
		// As amd64's: all its arguments and their count in the context,
		// from the operands staged past the function and the receiver.
		first := 2 + shift
		argc := max(0, n-first)
		c.movImm(a64A, uint64(argc))
		c.a.Store(a64Ctx, abi.OffArgc, a64A)
		for i := first; i < n; i++ {
			g := abi.OffGoArgs + int32(i)*size
			at := abi.OffArgs + int32(i-first)*size
			c.a.Load(a64A, a64Ctx, g+int32(unsafe.Offsetof(abi.GoArg{}.Num)))
			c.a.Store(a64Ctx, at+int32(unsafe.Offsetof(abi.GoArg{}.Num)), a64A)
		}
	}
	if t.Count != 0 {
		c.movImm(a64A, uint64(t.Count))
		c.a.Load(a64B, a64A, 0)
		c.a.AddImm(a64B, a64B, 1, true)
		c.a.Store(a64A, 0, a64B)
	}
	// As amd64's: on at its tail entry, which makes what its call entry
	// makes past the window.
	c.movImm(a64A, link)
	c.a.Load(a64A, a64A, c.enc.LinkBody)
	c.a.Br(a64A)
}

// genericWindowTailJump is amd64's: a generic register callee's tail jump in
// place from a native callee's frame, looking up its link via the hint table.
// goArgsShift is amd64's: the first n operands staged in GoArgs one down
// (by -1) or back up (by 1). It uses A.
func (c *a64Compiler) goArgsShift(n, by int) {
	move := func(i int) {
		from, to := abi.OffGoArgs+int32(i)*goArgSize, abi.OffGoArgs+int32(i+by)*goArgSize
		c.a.Load(a64A, a64Ctx, from+goArgNum)
		c.a.Store(a64Ctx, to+goArgNum, a64A)
		c.a.Load(a64A, a64Ctx, from+goArgRef)
		c.a.Store(a64Ctx, to+goArgRef, a64A)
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

func (c *a64Compiler) genericWindowTailJump(v *ssa.Value, g *ssa.CallSite, n int, fn, this bool, stub arm64.Label) {
	vs, size := int32(c.enc.ValueSize), goArgSize
	if g.Via != 0 {
		// As amd64's: G.call(x, ...)'s G the callee, the operands staged
		// one on, the context's CallCallee G's while the jump is made.
		c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelCallCallee))
		c.movImm(a64D, uint64(g.Via))
		c.a.Cmp(a64C, a64D, true)
		c.a.BCond(arm64.NE, stub)
		c.a.Load(a64A, a64Ctx, abi.OffGoArgs+size+goArgNum)
		c.heapCmpTag(a64A, a64D, c.enc.TagObject)
		c.a.BCond(arm64.NE, stub)
		c.goArgsShift(n, -1)
		c.a.Load(a64C, a64Ctx, abi.OffGoArgs+goArgNum)
		c.a.AndImm(a64C, a64C, 0xFFFFFFFF, true)
		c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), a64C)
		fail, out, via := c.a.NewLabel(), stub, g.Via
		c.addCold(a64Cold{kind: a64ColdTailGenericViaFail, l0: fail, l1: out, op: uint64(via)})
		stub = fail
		n, fn, this = n-1, false, false
	}
	c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelDepth))
	c.a.Store(a64Ctx, abi.OffSpillTemp, a64A)
	if c.enc.CallGo == 0 {
		c.a.ShiftImm(arm64.Lsl, a64A, a64A, 63, true)
		c.a.Cbnz(a64A, stub, true)
	}
	c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelCallCallee))
	c.objectData(a64B, a64C, a64C, c.enc.FuncData, a64GuardLabel(c, stub))
	c.a.Load(a64B, a64B, c.enc.FuncClosure)
	c.a.Cbz(a64B, stub, true)
	c.a.Load(a64A, a64B, c.enc.ClosureCode)
	c.a.Cbz(a64A, stub, true)
	c.a.LoadU32(a64C, a64A, c.enc.CodeEnv)
	c.movImm(a64D, uint64(g.GenericEnv))
	c.a.Cmp(a64C, a64D, true)
	c.a.BCond(arm64.NE, stub)
	c.a.Load(a64C, a64B, c.enc.ClosureRealm)
	c.movImm(a64D, uint64(g.GenericRealm))
	c.a.Cmp(a64C, a64D, true)
	c.a.BCond(arm64.NE, stub)
	c.a.LoadU32(a64A, a64A, c.enc.ClosureHint)
	c.a.Load(a64C, a64Ctx, abi.OffHints)
	c.a.Load(a64D, a64C, abi.OffHintLen)
	c.a.Cmp(a64A, a64D, true)
	c.a.BCond(arm64.HS, stub)
	c.a.ShiftImm(arm64.Lsl, a64A, a64A, 5, true)
	c.a.Load(a64C, a64C, abi.OffHintSlots)
	c.a.Op(arm64.Add, a64C, a64C, a64A, true)
	c.a.Load(a64A, a64B, c.enc.ClosureFn)
	c.a.Load(a64D, a64C, c.enc.HintSlotFn)
	c.a.Cmp(a64A, a64D, true)
	c.a.BCond(arm64.NE, stub)
	c.a.Load(a64C, a64C, c.enc.HintSlotLink)
	c.a.Cbz(a64C, stub, true)
	c.a.Load(a64A, a64C, c.enc.LinkBody)
	c.a.Cbz(a64A, stub, true)
	c.a.Load(a64A, a64C, c.enc.LinkFlags)
	c.movImm(a64D, abi.LinkNoTail)
	c.a.Tst(a64A, a64D, true)
	c.a.BCond(arm64.NE, stub)
	c.movImm(a64D, abi.LinkCoerce)
	c.a.Tst(a64A, a64D, true)
	if !this && n >= 2 {
		noCoerce := c.a.NewLabel()
		c.a.BCond(arm64.EQ, noCoerce)
		c.a.Load(a64A, a64Ctx, abi.OffGoArgs+size+goArgNum)
		c.heapCmpTag(a64A, a64D, c.enc.TagObject)
		c.a.BCond(arm64.NE, stub)
		c.a.Bind(noCoerce)
	} else {
		c.a.BCond(arm64.NE, stub)
	}
	c.baseIndex(a64A)
	c.a.Load(a64D, a64C, c.enc.LinkFrame)
	c.a.Op(arm64.Add, a64A, a64A, a64D, true)
	c.a.Load(a64D, a64Ctx, abi.OffStackEnd)
	c.a.Cmp(a64A, a64D, true)
	c.a.BCond(arm64.HI, stub)
	if fn {
		// As amd64's: the callee read back from the operands below.
		c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelCallCallee))
		c.a.AndImm(a64A, a64A, 0xFFFFFFFF, true)
		c.movImm(a64D, c.enc.TagObject)
		c.a.Op(arm64.Orr, a64A, a64A, a64D, true)
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgNum, a64A)
	}
	commit := c.a.NewLabel()
	if c.enc.CallGo != 0 {
		// As amd64's: in a frame Go entered, Go gives it to the callee
		// first (ssa.GoTailTo), out of line, or the call leaves at stub.
		coldRoot := c.a.NewLabel()
		c.a.Load(a64A, a64Ctx, abi.OffSpillTemp)
		c.a.ShiftImm(arm64.Lsl, a64A, a64A, 63, true)
		c.a.Cbnz(a64A, coldRoot, true)
		st, _ := c.goState(ssa.TailToOp(this || n < 2, v.State.PC), 0, v, nil)
		st.Depth = uint32(max(0, n-2))
		c.addCold(a64Cold{kind: a64ColdTailGenericRoot, l0: coldRoot, l1: stub, l2: commit, i0: int32(n), i1: int32(len(c.goCalls) - 1), op: uint64(int64(c.budget)), flags: uint8(b2u(this))})
	}
	c.a.Bind(commit)
	// Point of no return: commit closure, link, tail flags, args, and window registers.
	c.a.Store(a64Ctx, abi.OffCallClosure, a64B)
	c.a.Store(a64Ctx, abi.OffCallLink, a64C)
	c.a.Store(a64Ctx, abi.OffTailReturn, arm64.ZR)
	notail := c.a.NewLabel()
	c.a.Load(a64A, a64C, c.enc.LinkFlags)
	c.movImm(a64D, abi.LinkTail)
	c.a.Tst(a64A, a64D, true)
	c.a.BCond(arm64.EQ, notail)
	c.movImm(a64D, 1)
	c.a.Store(c.lvr(), c.lvo(abi.OffTailFrame), a64D)
	c.a.Store(c.lvr(), c.lvo(abi.OffFrameThis), arm64.ZR)
	c.a.Bind(notail)
	noargs := c.a.NewLabel()
	c.movImm(a64D, abi.LinkArgs)
	c.a.Tst(a64A, a64D, true)
	c.a.BCond(arm64.EQ, noargs)
	argc := max(0, n-2)
	c.movImm(a64A, uint64(argc))
	c.a.Store(a64Ctx, abi.OffArgc, a64A)
	for i := 2; i < n; i++ {
		ga := abi.OffGoArgs + int32(i)*size
		at := abi.OffArgs + int32(i-2)*size
		c.a.Load(a64A, a64Ctx, ga+int32(unsafe.Offsetof(abi.GoArg{}.Num)))
		c.a.Store(a64Ctx, at+int32(unsafe.Offsetof(abi.GoArg{}.Num)), a64A)
	}
	c.a.Bind(noargs)
	if c.enc.LinkIn != 0 {
		c.a.Load(a64A, a64C, c.enc.LinkIn)
		c.a.AddImm(a64A, a64A, 1, true)
		c.a.Store(a64C, c.enc.LinkIn, a64A)
	}
	// Write locals[0] (callee) and locals[1] (this) before touching past callRegs.
	c.a.Load(a64A, a64Ctx, abi.OffGoArgs+goArgNum)
	c.a.Store(a64Locals, 0, a64A)
	if this || n < 2 {
		c.movImm(a64A, c.enc.Undefined)
		c.a.Store(a64Locals, vs, a64A)
	} else {
		c.a.Load(a64A, a64Ctx, abi.OffGoArgs+size+goArgNum)
		c.a.Store(a64Locals, vs, a64A)
	}
	// Copy parameters 2..LinkParams-1 from GoArgs[2..n-1], Undefined past n.
	const idx, dst, src = arm64.Reg(5), arm64.Reg(6), arm64.Reg(7)
	c.a.Load(a64B, a64C, c.enc.LinkParams)
	c.movImm(idx, 2)
	c.a.AddImm(dst, a64Locals, int64(2*vs), true)
	if n > 2 {
		c.a.AddImm(src, a64Ctx, int64(abi.OffGoArgs+2*size), true)
	}
	c.movImm(a64D, c.enc.Undefined)
	loop, undef, next, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.Cmp(idx, a64B, true)
	c.a.BCond(arm64.HS, done)
	if n > 2 {
		c.a.CmpImm(idx, int64(n), true)
		c.a.BCond(arm64.HS, undef)
		c.a.Load(a64A, src, goArgNum)
		c.a.Store(dst, 0, a64A)
		c.a.AddImm(src, src, int64(size), true)
		c.a.B(next)
	}
	c.a.Bind(undef)
	c.a.Store(dst, 0, a64D)
	c.a.Bind(next)
	c.a.AddImm(dst, dst, int64(vs), true)
	c.a.AddImm(idx, idx, 1, true)
	c.a.B(loop)
	c.a.Bind(done)
	c.a.Load(a64A, a64C, c.enc.LinkBody)
	c.a.Load(a64Depth, a64Ctx, abi.OffSpillTemp)
	c.a.Br(a64A)
}

// awaitReady is amd64's: an async function's await that goes on in place
// (ssa.OpAwaitReady).
func (c *a64Compiler) awaitReady(v *ssa.Value, guard a64Guard) {
	c.a.Load(a64A, c.kvr(), c.hvo(abi.LevelAwaitJob))
	c.a.CmpImm(a64A, 0, true)
	guard.jump(arm64.EQ)
	c.a.Load(a64A, a64Ctx, abi.OffJobHead)
	c.a.Load(a64A, a64A, 0)
	c.a.Load(a64B, a64Ctx, abi.OffJobCount)
	c.a.Load(a64B, a64B, 0)
	c.a.Cmp(a64A, a64B, true)
	guard.jump(arm64.NE)
	if c.heapNoRef(v.Args[0]) {
		d := c.gdst(v)
		c.movImm(d, 0)
		c.setG(v, d)
		return
	}
	w := c.gpr(v.Args[0], a64B)
	c.heapCmpTag(w, a64A, c.enc.TagObject)
	d := c.gdst(v)
	c.a.Cset(d, arm64.EQ)
	c.setG(v, d)
}

// entryPoll is register code's poll at its start (ssa.OpPoll), as
// amd64's.
func (c *a64Compiler) entryPoll(v *ssa.Value) {
	poll, polled := c.a.NewLabel(), c.a.NewLabel()
	c.countBudget()
	c.a.BCond(arm64.LE, poll)
	c.addCold(a64Cold{kind: a64ColdEntryPoll, l0: poll, l1: polled, v: v})
	c.a.Bind(polled)
}

// tailJump is tailSelf's call of t, as amd64's.
func (c *a64Compiler) tailJump(t *ssa.CallSite, n int, this bool, guard a64Guard) {
	vs, size := int32(c.enc.ValueSize), int32(unsafe.Sizeof(abi.GoArg{}))
	c.movImm(a64A, uint64(t.Entry))
	c.a.Load(a64A, a64A, 0)
	c.a.CmpImm(a64A, 0, true)
	guard.jump(arm64.EQ)
	c.baseIndex(a64B)
	c.a.AddImm(a64B, a64B, int64(t.LocalCount+t.MaxStack), true)
	c.a.Load(a64A, a64Ctx, abi.OffStackEnd)
	c.a.Cmp(a64B, a64A, true)
	guard.jump(arm64.HI)
	for i := 0; i < t.LocalCount; i++ {
		at := int32(i) * vs
		if i < t.Params && i < n {
			g := abi.OffGoArgs + int32(i)*size
			c.a.Load(a64A, a64Ctx, g+goArgNum)
			c.a.Store(a64Locals, at, a64A)
			continue
		}
		c.movImm(a64A, c.enc.Undefined)
		c.a.Store(a64Locals, at, a64A)
	}
	if this {
		g := abi.OffGoArgs + int32(n)*size
		c.a.Load(a64A, a64Ctx, g+goArgNum)
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis), a64A)
	} else {
		c.movImm(a64A, c.enc.Undefined)
		c.a.Store(c.ownBase(abi.LevelThisNum), c.ownDisp(abi.LevelThisNum, abi.OffThis), a64A)
	}
	if t.ByCode == 0 {
		// As amd64's: its closure, for its tail entry's header.
		c.movImm(a64A, uint64(t.Closure))
		c.a.Store(a64Ctx, abi.OffCallClosure, a64A)
	}
	c.a.Store(a64Ctx, abi.OffTailReturn, arm64.ZR)
	if t.Tail {
		c.movImm(a64A, b2u(t.TailFrame))
		c.a.Store(c.lvr(), c.lvo(abi.OffTailFrame), a64A)
	}
	if t.Count != 0 {
		c.movImm(a64A, uint64(t.Count))
		c.a.Load(a64B, a64A, 0)
		c.a.AddImm(a64B, a64B, 1, true)
		c.a.Store(a64A, 0, a64B)
	}
	same := c.a.NewLabel()
	c.baseIndex(a64B)
	c.a.AddImm(a64B, a64B, int64(t.LocalCount+t.MaxStack), true)
	c.a.Load(a64A, a64Ctx, abi.OffStackTop)
	c.a.Store(a64A, 0, a64B)
	c.a.Load(a64A, a64Ctx, abi.OffStackHigh)
	c.a.Load(a64C, a64A, 0)
	c.a.Cmp(a64B, a64C, true)
	c.a.BCond(arm64.LS, same)
	c.a.Store(a64A, 0, a64B)
	c.a.Bind(same)
	c.movImm(a64A, uint64(t.Entry)-uint64(c.enc.LinkEntry))
	c.a.Load(a64A, a64A, c.enc.LinkBody)
	c.a.Br(a64A)
}

func (c *a64Compiler) goCallOp(v *ssa.Value, op uint64, saving bool) {
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	// As amd64's: its operands written, the rest described.
	for i, x := range goOperands(v, op) {
		c.goArg(v, abi.OffGoArgs+int32(i)*size, x)
	}
	c.goCallWritten(v, op, saving)
}

// goCallWritten is amd64's.
func (c *a64Compiler) goCallWritten(v *ssa.Value, op uint64, saving bool) {
	if framesOperator(v) {
		cs, recs := c.callState(v, v.State, 0, 0, 0, -1)
		c.callRecords(v, recs)
		c.movImm(a64A, uint64(uintptr(unsafe.Pointer(cs))))
		c.a.Store(a64Ctx, abi.OffCallState, a64A)
		c.goFrames = cs
	}
	st, _ := c.goState(op, v.Index, v, nil)
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	c.goCatch = c.catchStub(v)
	if saving {
		c.goCalling(st, &stub)
	} else {
		c.goCallingLive(v, st, stub)
	}
	c.goCatch, c.goFrames = 0, nil
	c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index)+c.enc.NumOffset)
	c.setG(v, a64A)
}

// goCallWindow is amd64's: a call of Go of more operands than the context
// has room for (windowGoCall), or of a built-in its site learned
// (goWindowSite), written to the callee's window past the VM's stack's
// top, in D, the room checked first, past the register snapshot where
// saving says the call goes through the saving routine, its word saying
// so (abi.GoOpWindow).
func (c *a64Compiler) goCallWindow(v *ssa.Value, op uint64, saving bool, builtin uintptr) {
	vs := int32(c.enc.ValueSize)
	op |= abi.GoOpWindow
	method := op>>abi.GoOpKindShift&0xff == abi.GoCallMethod
	st, _ := c.goState(op, v.Index, v, nil)
	builtin = goBuiltinOf(st, saving, builtin, c.enc)
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	room := int64(len(v.Args) + 1)
	if method {
		room--
	}
	snap := int32(c.snapshotSlots(saving))
	c.a.Load(a64D, a64Ctx, abi.OffStackTop)
	c.a.Load(a64D, a64D, 0)
	// Past the register snapshot, as amd64's.
	c.a.AddImm(a64D, a64D, int64(snap), true)
	c.a.AddImm(a64B, a64D, room, true)
	c.a.Load(a64A, a64Ctx, abi.OffStackEnd)
	c.a.Cmp(a64B, a64A, true)
	c.a.BCond(arm64.HI, c.noRoom(a64B, stub))
	c.a.Load(a64B, a64Ctx, abi.OffStackBase)
	c.a.AddLsl(a64D, a64B, a64D, c.valueShift())
	for i, x := range goOperands(v, op) {
		c.directOperand(v, x, a64D, windowGoDisp(i, method, vs))
	}
	// As amd64's: the high water past the window.
	c.windowHighWater(int(room))
	c.goCatch, c.goBuiltin = c.catchStub(v), builtin
	if saving {
		c.goCalling(st, &stub)
	} else {
		c.goCallingLive(v, st, stub)
	}
	c.goCatch, c.goBuiltin = 0, 0
	c.a.Load(a64A, c.kvr(), c.keepDisp(v.Index))
	c.setG(v, a64A)
}

// callGo is a call of Go, as amd64's is.
func (c *a64Compiler) callGo(v *ssa.Value, op uint64, keep int) {
	c.checkUnmapped(op)
	c.frameOut()
	c.movImm(a64A, numberConst(op))
	c.a.Store(a64Ctx, abi.OffGoOp, a64A)
	c.movImm(a64A, c.keepSlot(keep))
	c.a.Store(a64Ctx, abi.OffGoKeep, a64A)
	// As amd64's: no description, none another level left taken for it.
	c.a.Store(a64Ctx, abi.OffGoState, arm64.ZR)
	c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.float:
			c.spillStoreF(sv.slot, arm64.FReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, arm64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, arm64.Reg(sv.reg))
		}
	}
	left := c.goLeave()
	back := c.a.NewLabel()
	c.a.Adr(a64A, back)
	c.a.Store(a64Ctx, abi.OffGoResume, a64A)
	c.movImm(a64A, c.enc.CallGo)
	c.a.Br(a64A)
	c.a.Bind(back)
	c.a.Store(a64Ctx, abi.OffFrameMap, arm64.ZR)
	c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
	c.a.Load(a64Stack, a64Ctx, abi.OffStack)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.float:
			c.spillLoadF(arm64.FReg(sv.reg), sv.slot)
		case sv.wide:
			c.spillLoadWide(arm64.Reg(sv.reg), sv.slot)
		default:
			c.spillLoad(arm64.Reg(sv.reg), sv.slot)
		}
	}
	c.goBack(left)
}

// noRoom is amd64's: where the call under way goes that finds no room in the
// VM's stack for what ends at slot end.
func (c *a64Compiler) noRoom(end arm64.Reg, fail arm64.Label) arm64.Label {
	if c.callV == nil || c.enc.StackRoom == 0 {
		return fail
	}
	if !c.growingUsed {
		c.growing, c.growingUsed = c.a.NewLabel(), true
	}
	none := c.a.NewLabel()
	c.addCold(a64Cold{kind: a64ColdGrow, l0: none, l1: c.callTop, l2: fail, r: end, v: c.callV})
	return none
}

// growingCall is amd64's: the VM asked for more of its stack, up to slot B,
// the call made again at the address in A, or failing at that in C.
func (c *a64Compiler) growingCall() {
	c.a.Store(a64Ctx, abi.OffExitBack, a64C)
	c.movImm(a64C, c.enc.StackRoom)
	c.a.Br(a64C)
}

// refillOnEmpty, its pool's count in B, is amd64's: stub is the call's
// exit, for a pool Go cannot fill.
func (c *a64Compiler) refillOnEmpty(pool uintptr, stub arm64.Label) {
	v, top := c.callV, c.callTop
	if v == nil {
		c.a.Cbz(a64B, stub, true)
		return
	}
	refill := c.a.NewLabel()
	c.a.Cbz(a64B, refill, true)
	c.addCold(a64Cold{kind: a64ColdPoolRefill, l0: refill, l1: stub, l2: top, op: uint64(pool), v: v})
}

// poolRefill is amd64's: where a take from an empty pool goes, out of
// line, to have Go fill it (ssa.GoRefill) and take again from top, or to
// slow where Go cannot.
func (c *a64Compiler) poolRefill(v *ssa.Value, pool uintptr, top, slow arm64.Label) arm64.Label {
	empty := c.a.NewLabel()
	c.addCold(a64Cold{kind: a64ColdPoolRefill, l0: empty, l1: slow, l2: top, op: uint64(pool), v: v})
	return empty
}

// keepRef extracts the 32-bit engine-heap Ref from a tagged value.
func (c *a64Compiler) keepRef(v *ssa.Value) {
	c.a.AndImm(a64B, c.gpr(v.Args[0], a64A), 0xFFFFFFFF, true)
	c.setG(v, a64B)
}

// keep copies an 8-byte Value into a keep cell, as amd64's.
func (c *a64Compiler) keep(v *ssa.Value) {
	at := c.keepDisp(v.Index)
	c.a.Store(c.kvr(), at, c.gpr(v.Args[0], a64A))
	c.cellAddr(v, at)
}

// cellAddr is amd64's.
func (c *a64Compiler) cellAddr(v *ssa.Value, at int32) {
	if _, ok := c.loc(v); !ok {
		return
	}
	d := c.gdst(v)
	c.a.AddImm(d, c.kvr(), int64(at), true)
	c.setG(v, d)
}

// bigUnbox is the BigInt a tagged value is, as amd64's.
func (c *a64Compiler) bigUnbox(v *ssa.Value, guard a64Guard) {
	c.heapBigUnbox(v, guard)
}

// bigBox is a BigInt in the int64 range as a value, written to its keep
// cell, as amd64's.
func (c *a64Compiler) bigBox(v *ssa.Value) {
	c.heapBigBox(v)
}

// newTarget is amd64's: the function object in the header, undefined for
// none, in v's keep cell.
func (c *a64Compiler) newTarget(v *ssa.Value) {
	c.a.Load(a64C, c.kvr(), c.hvo(abi.LevelNewTarget))
	c.movImm(a64A, c.enc.TagObject)
	c.a.Op(arm64.Orr, a64A, a64A, a64C, true)
	c.movImm(a64B, c.enc.Undefined)
	c.a.CmpImm(a64C, 0, true)
	c.a.Csel(a64A, a64B, a64A, arm64.EQ, true)
	c.a.Store(c.kvr(), c.keepDisp(v.Index), a64A)
	c.setG(v, a64A)
}

// holder finds the property a read whose receiver's shape it knows names,
// for whichever of the shapes it met the receiver's is, into A, as amd64's
// does.
func (c *a64Compiler) holder(v *ssa.Value, index int32, guard a64Guard) {
	var first ssa.HolderChain
	if v.Holders() != nil {
		first = *v.Holders()
	}
	if v.Known {
		if c.useFlags[v.ID]&methodWord != 0 {
			return
		}
		if addr := v.MethodCell(); addr != 0 && c.chainDep(first.Holders[0]) {
			c.movImm(a64A, uint64(addr))
			return
		}

		if first.Table != 0 && c.chainDep(first.Holders[0]) {
			c.movImm(a64A, uint64(first.Table)+uint64(index))
			c.refToPtr(a64A, a64A)
			return
		}
		// As amd64's: the receiver and each holder known to be of the
		// shapes the read names, the last holder's table.
		var last ssa.Holder
		for i := 0; ; i++ {
			x, ok := first.At(i)
			if !ok {
				break
			}
			last = x
		}
		c.movImm(a64A, uint64(last.Object))
		c.refToPtr(a64A, a64A)
		c.heapObjPropsPtr(a64A, a64A)
		if index != 0 {
			c.a.AddImm(a64A, a64A, int64(index*c.enc.ValueSize), true)
		}
		return
	}
	cases := v.Cases()
	// As amd64's: at a megamorphic site, a receiver of a shape not among
	// the cases has its own table searched, and so does one whose
	// prototypes are no longer the case's; at any other, either fails.
	wide := v.Megamorphic()
	done, scan, mega := c.a.NewLabel(), c.a.NewLabel(), arm64.Label(0)
	stale := scan
	if wide && c.enc.Mega && v.Op != ssa.OpPropWrite {
		// As amd64's: prototypes no longer the case's, the megamorphic
		// cache's chain.
		mega = c.a.NewLabel()
		stale = mega
		gl, gf := encodeA64Guard(v, guard)
		c.addCold(a64Cold{kind: a64ColdHolderMega, v: v, l0: mega, l1: done, l2: gl, flags: gf})
	}
	if wide {
		gl, gf := encodeA64Guard(v, guard)
		c.addCold(a64Cold{kind: a64ColdHolderScan, v: v, l0: scan, l1: done, l2: mega, l3: gl, flags: gf})
	}
	miss := func(to arm64.Label) {
		if wide {
			c.a.BCond(arm64.NE, to)
		} else {
			guard.jump(arm64.NE)
		}
	}
	receiver := c.propertyBase(v.Args[0], a64D)
	c.a.LoadU32(a64B, receiver, c.enc.HeaderAux32)
	var prevSlot uint64
	for i := 0; i <= len(cases); i++ {
		k := ssa.PropertyCase{Shape: uintptr(v.Const.Bits), Index: index, Holders: first.Holders, More: first.More, Table: first.Table, Method: first.Method}
		if i > 0 {
			k = cases[i-1]
		}
		id := c.constShapeID(k.Shape)
		if id != 0 && c.useFlags[v.ID]&indexedTable != 0 {
			// Every case has a protected slot. Put the Ref or method in A
			// before the comparison so a match branches straight
			// to the common load. A miss just replaces the Ref.
			c.chainDep(k.Holders[0])
			// A miss leaves the last choice in A. A nearby one
			// then takes one add or subtract instead of two moves.
			slot := uint64(k.Table) + uint64(k.Index)
			if c.useFlags[v.ID]&selectedMethod != 0 {
				slot = c.enc.TagObject | uint64(k.Method)
			}
			if delta := int64(slot) - int64(prevSlot); prevSlot != 0 && delta > -4096 && delta < 4096 {
				c.a.AddImm(a64A, a64A, delta, true)
			} else {
				c.movImm(a64A, slot)
			}
			prevSlot = slot
			c.a.CmpImm(a64B, int64(id), false)
			if i == len(cases) {
				guard.jump(arm64.NE)
			} else {
				c.a.BCond(arm64.EQ, done)
			}
			continue
		}
		prevSlot = 0
		next := c.a.NewLabel()
		if id != 0 {
			c.a.CmpImm(a64B, int64(id), false)
			if i == len(cases) {
				miss(scan)
			} else {
				c.a.BCond(arm64.NE, next)
			}
		} else {
			c.movImm(a64C, uint64(k.Shape))
			c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
			if i == len(cases) {
				c.a.CmpImm(a64C, 0, false)
				if wide {
					c.a.BCond(arm64.EQ, scan)
				} else {
					guard.jump(arm64.EQ)
				}
				c.a.Cmp(a64B, a64C, false)
				miss(scan)
			} else {
				c.a.Cbz(a64C, next, false)
				c.a.Cmp(a64B, a64C, false)
				c.a.BCond(arm64.NE, next)
			}
		}

		if c.useFlags[v.ID]&methodWord != 0 {
			return
		}
		if addr := v.MethodCell(); addr != 0 && c.chainDep(first.Holders[0]) {
			c.movImm(a64A, uint64(addr))
			return
		}
		if k.Holders[0].Object == 0 {
			if c.insideDep(k.Shape) {
				c.a.AddImm(a64A, receiver, int64(c.enc.ObjectRoom+k.Index*c.enc.ValueSize), true)
			} else {
				c.heapObjPropsPtr(a64A, receiver)
				if k.Index != 0 {
					c.a.AddImm(a64A, a64A, int64(k.Index*c.enc.ValueSize), true)
				}
			}
		} else if !wide && k.Table != 0 && c.chainDep(k.Holders[0]) {
			// A Ref counts eight-byte slots, as does the property index.
			if c.useFlags[v.ID]&selectedMethod != 0 {
				c.movImm(a64A, c.enc.TagObject|uint64(k.Method))
			} else {
				c.movImm(a64A, uint64(k.Table)+uint64(k.Index))
				if c.useFlags[v.ID]&indexedTable == 0 {
					c.refToPtr(a64A, a64A)
				}
			}
		} else {
			if !wide && c.chainDep(k.Holders[0]) {
				c.movImm(a64A, uint64(chainLast(k.Holders, k.More).Object))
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
				c.movImm(a64A, uint64(h.Object))
				c.refToPtr(a64D, a64A)
				c.a.LoadU32(a64B, a64D, c.enc.HeaderAux32)
				if id := c.constShapeID(h.Shape); id != 0 {
					c.a.CmpImm(a64B, int64(id), false)
					miss(stale)
				} else {
					c.movImm(a64C, uint64(h.Shape))
					c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
					c.a.CmpImm(a64C, 0, false)
					if wide {
						c.a.BCond(arm64.EQ, stale)
					} else {
						guard.jump(arm64.EQ)
					}
					c.a.Cmp(a64B, a64C, false)
					miss(stale)
				}
			}
			c.refToPtr(a64A, a64A)
			c.heapObjPropsPtr(a64A, a64A)
			if k.Index != 0 {
				c.a.AddImm(a64A, a64A, int64(k.Index*c.enc.ValueSize), true)
			}
		}
		if i < len(cases) {
			c.a.B(done)
			c.a.Bind(next)
		}
	}
	c.a.Bind(done)
}

// protoChain checks the prototypes chain is, as amd64's does, the last left
// in A. It uses A, B and C.
func (c *a64Compiler) protoChain(chain []ssa.Holder, guard a64Guard, null bool) {
	if len(chain) != 0 && c.chainDep(chain[0]) {
		// As compiled, by the chain's validity cell, as amd64's.
		c.movImm(a64A, uint64(chain[len(chain)-1].Object))
		return
	}
	// Each object's layout, which says its prototype, as amd64's.
	for _, h := range chain {
		c.movImm(a64A, uint64(h.Object))
		c.refToPtr(a64D, a64A)
		c.a.LoadU32(a64B, a64D, c.enc.HeaderAux32)
		if id := c.constShapeID(h.Shape); id != 0 {
			c.a.CmpImm(a64B, int64(id), false)
			guard.jump(arm64.NE)
		} else {
			c.movImm(a64C, uint64(h.Shape))
			c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
			c.a.CmpImm(a64C, 0, false)
			guard.jump(arm64.EQ)
			c.a.Cmp(a64B, a64C, false)
			guard.jump(arm64.NE)
		}
	}
}

// integer converts the double x to an integer in r, failing unless it is
// one an int64 holds exactly: FCVTZS saturates, so a result of 2**63-1,
// which no double converts to exactly, means x is 2**63 or more. It uses
// D and F2.
func (c *a64Compiler) integer(r arm64.Reg, x arm64.FReg, guard a64Guard) {
	c.a.Fcvtzs(r, x)
	c.a.Scvtf(a64F2, r, true)
	c.a.FCmp(a64F2, x)
	guard.jump(arm64.NE)
	c.movImm(a64D, math.MaxInt64)
	c.a.Cmp(r, a64D, true)
	guard.jump(arm64.EQ)
}

// remainder is JavaScript's % of two integers, as amd64's is. SDIV never
// faults -- -2**63 / -1 is -2**63, whose MSUB remainder is 0 -- so no
// divisor needs a case of its own.
func (c *a64Compiler) remainder(v *ssa.Value, guard a64Guard) {
	x, y := c.fpr(v.Args[0], a64F0), c.fpr(v.Args[1], a64F1)
	zero, done := c.a.NewLabel(), c.a.NewLabel()
	divisor := c.stubLabel(v.State, exitKind(v.Aux))
	if stub := c.mathStub(ssa.GoMod); stub != 0 {
		// As amd64's: through the remainder's own routine, the operands in
		// F0 and F1 from the registers the checks below leave as they are
		// -- y is never in F0, nor x in F1.
		slow := c.a.NewLabel()
		guard, divisor = a64GuardLabel(c, slow), slow
		c.addCold(a64Cold{kind: a64ColdModStub, l0: slow, l1: done, op: stub, r: arm64.Reg(x), flags: uint8(y)})
	} else if c.enc.CallGo != 0 {
		// What is not integers Go computes (ssa.GoMod), the operands' bits
		// in the context's GoArgs, from registers the checks below leave as
		// they are.
		slow, stub := c.a.NewLabel(), divisor
		guard, divisor = a64GuardLabel(c, slow), slow
		c.addCold(a64Cold{kind: a64ColdModGo, l0: slow, l1: done, l2: stub, r: arm64.Reg(x), flags: uint8(y)})
	}
	c.integer(a64A, x, guard)
	c.integer(a64C, y, guard)
	c.a.Cbz(a64C, divisor, true)
	c.a.Sdiv(a64B, a64A, a64C)
	c.a.Msub(a64B, a64B, a64C, a64A)
	c.a.Cbz(a64B, zero, true)
	c.a.Scvtf(a64F0, a64B, true)
	c.a.B(done)
	c.a.Bind(zero)
	c.a.FMovFromF(a64A, x)
	c.movImm(a64B, 1<<63)
	c.a.Op(arm64.And, a64A, a64A, a64B, true)
	c.a.FMovToF(a64F0, a64A)
	c.a.Bind(done)
	c.setF(v, a64F0)
}

// round is Math.round(x), as amd64's is.
func (c *a64Compiler) round(v *ssa.Value) {
	if x := c.fpr(v.Args[0], a64F1); x != a64F1 {
		c.a.FMov(a64F1, x)
	}
	down, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.FRint(arm64.FRintP, a64F0, a64F1)
	c.constF64(a64F2, math.Float64bits(0.5))
	c.a.FArith(arm64.FSub, a64F0, a64F0, a64F2)
	c.a.FCmp(a64F0, a64F1)
	c.a.BCond(arm64.GT, down)
	c.a.FRint(arm64.FRintP, a64F0, a64F1)
	c.a.B(done)
	c.a.Bind(down)
	c.a.FArith(arm64.FSub, a64F0, a64F0, a64F2)
	c.a.Bind(done)
	c.setF(v, a64F0)
}

// sign is Math.sign(x), as amd64's is.
func (c *a64Compiler) sign(v *ssa.Value) {
	if x := c.fpr(v.Args[0], a64F0); x != a64F0 {
		c.a.FMov(a64F0, x)
	}
	above, done := c.a.NewLabel(), c.a.NewLabel()
	c.constF64(a64F1, 0)
	c.a.FCmp(a64F0, a64F1)
	c.a.BCond(arm64.VS, done)
	c.a.BCond(arm64.EQ, done)
	c.a.BCond(arm64.GT, above)
	c.constF64(a64F0, math.Float64bits(-1))
	c.a.B(done)
	c.a.Bind(above)
	c.constF64(a64F0, math.Float64bits(1))
	c.a.Bind(done)
	c.setF(v, a64F0)
}

// mathCall has Go compute a Math function of numbers, as amd64's does.
func (c *a64Compiler) mathCall(v *ssa.Value) {
	c.frameOut()
	if stub := c.mathStub(ssa.GoOp(v.Index)); stub != 0 {
		// As amd64's: the operands in F0 and F1, the result in F0.
		if x := c.fpr(v.Args[0], a64F0); x != a64F0 {
			c.a.FMov(a64F0, x)
		}
		if len(v.Args) > 1 {
			if y := c.fpr(v.Args[1], a64F1); y != a64F1 {
				c.a.FMov(a64F1, y)
			}
		}
		if ssa.GoOp(v.Index) == ssa.GoMath {
			c.movImm(a64C, uint64(v.Aux))
		}
		c.mathStubLive(v, stub)
		c.setF(v, a64F0)
		return
	}
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	for i, x := range v.Args {
		c.a.FMovFromF(a64A, c.fpr(x, a64F0))
		c.a.Store(a64Ctx, abi.OffGoArgs+int32(i)*size+c.enc.NumOffset, a64A)
	}
	if ssa.GoOp(v.Index) == ssa.GoMath {
		c.movImm(a64A, uint64(v.Aux))
		c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
	}
	if c.enc.GoFast != 0 {
		// As amd64's: what lives across it saved, through GoFast.
		st, _ := c.goState(uint64(v.Index), 0, nil, nil)
		c.askSaves(&st.Safepoint, v, nil)
		saves := c.savesOf(v)
		for _, sv := range saves {
			switch {
			case sv.float:
				c.spillStoreF(sv.slot, arm64.FReg(sv.reg))
			case sv.wide:
				c.spillStoreWide(sv.slot, arm64.Reg(sv.reg))
			default:
				c.spillStore(sv.slot, arm64.Reg(sv.reg))
			}
		}
		left := c.goLeave()
		back := c.a.NewLabel()
		c.movImm(a64C, uint64(uintptr(unsafe.Pointer(st))))
		c.a.Adr(a64A, back)
		c.comesBack(&st.Safepoint, back)
		c.movImm(a64B, c.enc.GoFast)
		c.a.Br(a64B)
		c.a.Bind(back)
		c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
		c.a.Load(a64Stack, a64Ctx, abi.OffStack)
		c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
		for _, sv := range saves {
			switch {
			case sv.float:
				c.spillLoadF(arm64.FReg(sv.reg), sv.slot)
			case sv.wide:
				c.spillLoadWide(arm64.Reg(sv.reg), sv.slot)
			default:
				c.spillLoad(arm64.Reg(sv.reg), sv.slot)
			}
		}
		c.goBack(left)
	} else {
		c.goSaving(uint64(v.Index), nil)
	}
	c.a.LoadF(a64F0, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
	c.setF(v, a64F0)
}

// mathStubLive is amd64's: the operands in F0 and F1, which function in C
// for ssa.GoMath, where to come back in A, the routine's address in B; the
// result comes back in F0.
func (c *a64Compiler) mathStubLive(v *ssa.Value, stub uint64) {
	c.frameOut()
	for _, sv := range c.savesOf(v) {
		switch {
		case sv.frame != 0, sv.cold:
		case sv.float:
			c.spillStoreF(sv.slot, arm64.FReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, arm64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, arm64.Reg(sv.reg))
		}
	}
	left := c.goLeave()
	back := c.a.NewLabel()
	c.a.Adr(a64A, back)
	c.movImm(a64B, stub)
	c.a.Br(a64B)
	c.a.Bind(back)
	c.a.Load(a64Locals, a64Ctx, abi.OffLocals)
	c.a.Load(a64Stack, a64Ctx, abi.OffStack)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	c.restoreSavesOf(v, false)
	c.goBack(left)
}

// mathStubSaving is amd64's: every allocatable register saved around the
// routine, by stubSaving.
func (c *a64Compiler) mathStubSaving(stub uint64) {
	if !c.stubSavingUsed {
		c.stubSaving, c.stubSavingUsed = c.a.NewLabel(), true
	}
	left := c.goLeave()
	back := c.a.NewLabel()
	c.a.Adr(a64A, back)
	c.a.Store(a64Ctx, abi.OffGoSite, a64A)
	c.movImm(a64B, stub)
	c.a.B(c.stubSaving)
	c.a.Bind(back)
	c.goBack(left)
}

// random is Math.random(), as amd64's is.
func (c *a64Compiler) random(v *ssa.Value) {
	fill, done := c.a.NewLabel(), c.a.NewLabel()
	c.movImm(a64C, v.Const.Bits)
	c.a.Load(a64A, a64C, c.enc.RandomCount)
	c.a.Cbz(a64A, fill, true)
	c.a.AddImm(a64A, a64A, -1, true)
	c.a.Store(a64C, c.enc.RandomCount, a64A)
	c.a.ShiftImm(arm64.Lsl, a64A, a64A, 3, true)
	c.a.Op(arm64.Add, a64A, a64A, a64C, true)
	c.a.LoadF(a64F0, a64A, c.enc.RandomNumbers)
	c.a.Bind(done)
	c.setF(v, a64F0)
	c.addCold(a64Cold{kind: a64ColdRandomFill, l0: fill, l1: done})
}

// power is Math.pow(x, y) where its answer is exact, as amd64's is.
func (c *a64Compiler) power(v *ssa.Value, guard a64Guard) {
	if x := c.fpr(v.Args[0], a64F0); x != a64F0 {
		c.a.FMov(a64F0, x)
	}
	if y := c.fpr(v.Args[1], a64F1); y != a64F1 {
		c.a.FMov(a64F1, y)
	}
	general, loop, skip, last, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.constF64(a64F2, math.Float64bits(2))
	c.a.FCmp(a64F1, a64F2)
	c.a.BCond(arm64.NE, general)
	c.a.FArith(arm64.FMul, a64F0, a64F0, a64F0)
	c.a.B(done)
	c.a.Bind(general)
	if stub := c.mathStub(ssa.GoPow); stub != 0 {
		// As amd64's: through pow's own routine, the operands in F0 and F1,
		// read back from the context's GoArgs.
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.FMovFromF(a64A, a64F0)
		c.a.Store(a64Ctx, abi.OffGoArgs+c.enc.NumOffset, a64A)
		c.a.FMovFromF(a64A, a64F1)
		c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
		slow := c.a.NewLabel()
		guard = a64GuardLabel(c, slow)
		c.addCold(a64Cold{kind: a64ColdPowStub, l0: slow, l1: done, op: stub})
	} else if c.enc.CallGo != 0 {
		// What is not exact Go computes (ssa.GoPow).
		size := int32(unsafe.Sizeof(abi.GoArg{}))
		c.a.FMovFromF(a64A, a64F0)
		c.a.Store(a64Ctx, abi.OffGoArgs+c.enc.NumOffset, a64A)
		c.a.FMovFromF(a64A, a64F1)
		c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
		slow, stub := c.a.NewLabel(), c.stubLabel(v.State, exitKind(v.Aux))
		guard = a64GuardLabel(c, slow)
		c.addCold(a64Cold{kind: a64ColdPowGo, l0: slow, l1: done, l2: stub})
	}
	// y an integer from 0 to 64 (unsigned, so none below), x an integer.
	c.integer(a64C, a64F1, guard)
	c.a.CmpImm(a64C, 64, true)
	guard.jump(arm64.HI)
	c.integer(a64A, a64F0, guard)
	// The result in F2, x's powers in F0.
	c.constF64(a64F2, math.Float64bits(1))
	c.a.Cbz(a64C, last, true)
	c.movImm(a64D, 1)
	c.a.Bind(loop)
	c.a.Tst(a64C, a64D, true)
	c.a.BCond(arm64.EQ, skip)
	c.a.FArith(arm64.FMul, a64F2, a64F2, a64F0)
	c.a.Bind(skip)
	c.a.ShiftImm(arm64.Lsr, a64C, a64C, 1, true)
	c.a.Cbz(a64C, last, true)
	c.a.FArith(arm64.FMul, a64F0, a64F0, a64F0)
	c.a.B(loop)
	c.a.Bind(last)
	// At most 2**53, its bits compared as an integer's, the sign cleared.
	c.a.FAbs(a64F1, a64F2)
	c.a.FMovFromF(a64A, a64F1)
	c.movImm(a64B, math.Float64bits(1<<53))
	c.a.Cmp(a64A, a64B, true)
	guard.jump(arm64.HI)
	c.a.FMov(a64F0, a64F2)
	c.a.Bind(done)
	c.setF(v, a64F0)
}

// length is x.length, as amd64's is.
func (c *a64Compiler) length(v *ssa.Value, guard a64Guard) {
	a := v.Args[0]
	array, have, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(a, a64A)
	c.heapCmpTag(w, a64B, c.enc.TagString) // upper 32 bits stay in a64B
	c.a.BCond(arm64.NE, array)
	c.refToPtr(a64C, w)
	c.a.LoadU32(a64C, a64C, c.enc.StrLength)
	c.a.B(have)
	c.a.Bind(array)
	c.heapCmpShiftedTag(w, a64B, c.enc.TagString, c.enc.TagObject)
	guard.jump(arm64.NE)
	c.a.AndImm(a64C, w, 0xFFFFFFFF, true)
	c.refToPtr(a64A, a64C)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectClass)
	if v.Index&ssa.LengthOfObject != 0 && v.IC != nil && len(v.IC.Cases) != 0 {
		notObj := c.a.NewLabel()
		c.a.CmpImm(a64B, int64(c.enc.ClassObject), false)
		c.a.BCond(arm64.NE, notObj)
		c.shapeLengthCases(v, done, guard)
		c.a.Bind(notObj)
	}
	c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
	typed := c.a.NewLabel()
	c.a.BCond(arm64.NE, typed)
	gl, gf := encodeA64Guard(v, guard)
	c.addCold(a64Cold{kind: a64ColdLengthTyped, v: v, l0: typed, l1: have, l2: done, l3: gl, flags: gf})
	c.a.LoadU32(a64C, a64A, c.enc.ArrLen)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectFlags)
	c.movImm(a64D, uint64(c.enc.FlagSparse))
	c.a.Tst(a64B, a64D, false)
	c.a.BCond(arm64.EQ, have)
	c.a.LoadU32(a64B, a64A, c.enc.ArrArrayLen)
	c.a.Cmp(a64B, a64C, true)
	c.a.BCond(arm64.LS, have)
	c.a.MovRR(a64C, a64B)
	c.a.Bind(have)
	c.a.Scvtf(a64F0, a64C, true)
	c.a.Bind(done)
	c.setF(v, a64F0)
}

// functionLength is amd64's: the object in C, its class in B, the length in
// C or F0. It uses A and D.
func (c *a64Compiler) functionLength(v *ssa.Value, have, done arm64.Label, guard a64Guard) {
	other := c.a.NewLabel()
	c.a.CmpImm(a64B, int64(c.enc.ClassFunction), false)
	c.a.BCond(arm64.NE, other)
	itself := func(own a64Guard) {
		c.objectData(a64B, a64C, a64D, c.enc.FuncData, guard)
		c.a.LoadU8(a64A, a64B, c.enc.FuncOwnProps)
		c.a.CmpImm(a64A, 0, false)
		own.jump(arm64.NE)
		c.a.LoadS32(a64C, a64B, c.enc.FuncLength)
		c.a.B(have)
	}
	if v.Index&ssa.LengthOfOwn != 0 {
		synth := c.a.NewLabel()
		c.refToPtr(a64A, a64C)
		c.a.LoadU8(a64B, a64A, c.enc.ObjValn)
		c.a.Cbz(a64B, synth, false)
		c.ownLength(done, a64GuardLabel(c, synth), guard)
		c.a.Bind(synth)
		itself(guard)
	} else {
		made := c.a.NewLabel()
		itself(a64GuardLabel(c, made))
		c.a.Bind(made)
		c.ownLength(done, guard, guard)
	}
	c.a.Bind(other)
}

// ownLength is amd64's: the object in C, the length in F0. It uses A, B and
// D.
func (c *a64Compiler) ownLength(done arm64.Label, none, guard a64Guard) {
	table, noShape := c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(a64A, a64C)
	c.a.LoadU32(a64A, a64A, c.enc.HeaderAux32)
	c.heapShapePtr(a64A, a64A, a64D, noShape)
	c.a.B(table)
	c.a.Bind(noShape)
	c.a.Cmp(a64A, a64A, true)
	none.jump(arm64.EQ)
	c.a.Bind(table)
	c.a.Load(a64A, a64A, c.enc.ShapeKeys)
	c.a.LoadU32(a64B, a64A, c.enc.PropertyKey)
	c.a.CmpImm(a64B, int64(c.enc.LengthKey), false)
	none.jump(arm64.NE)
	c.a.LoadU8(a64B, a64A, c.enc.PropertyFlags)
	c.movImm(a64D, uint64(c.enc.PropNotData))
	c.a.Tst(a64B, a64D, false)
	none.jump(arm64.NE)
	c.refToPtr(a64B, a64C)
	c.heapObjPropsPtr(a64B, a64B)
	c.a.Load(a64B, a64B, 0)
	c.movImm(a64D, abi.NumberLimit)
	c.a.Cmp(a64B, a64D, true)
	guard.jump(arm64.HS)
	c.a.FMovToF(a64F0, a64B)
	c.a.B(done)
}

// argumentsLength reads the length of the arguments object in C, its class
// in B, into F0, then on to done, as amd64's. It uses A, B and D.
func (c *a64Compiler) argumentsLength(v *ssa.Value, done arm64.Label, guard a64Guard) {
	c.a.CmpImm(a64B, int64(c.enc.ClassArguments), false)
	guard.jump(arm64.NE)
	c.shapeLengthCases(v, done, guard)
}

func (c *a64Compiler) shapeLengthCases(v *ssa.Value, done arm64.Label, guard a64Guard) {
	c.refToPtr(a64B, a64C)
	c.a.LoadU32(a64A, a64B, c.enc.HeaderAux32)
	cases := v.IC.Cases
	for i, cs := range cases {
		next := c.a.NewLabel()
		if id := c.constShapeID(cs.Shape); id != 0 {
			c.a.CmpImm(a64A, int64(id), false)
			if i == len(cases)-1 {
				guard.jump(arm64.NE)
			} else {
				c.a.BCond(arm64.NE, next)
			}
		} else {
			c.movImm(a64D, uint64(cs.Shape))
			c.a.LoadU32(a64D, a64D, c.enc.ShapeRecordID)
			if i == len(cases)-1 {
				c.a.CmpImm(a64D, 0, false)
				guard.jump(arm64.EQ)
				c.a.Cmp(a64A, a64D, false)
				guard.jump(arm64.NE)
			} else {
				c.a.Cbz(a64D, next, false)
				c.a.Cmp(a64A, a64D, false)
				c.a.BCond(arm64.NE, next)
			}
		}
		c.heapObjPropsPtr(a64B, a64B)
		c.a.Load(a64B, a64B, int32(cs.Index)*c.enc.ValueSize)
		c.movImm(a64D, abi.NumberLimit)
		c.a.Cmp(a64B, a64D, true)
		guard.jump(arm64.HS)
		c.a.FMovToF(a64F0, a64B)
		c.a.B(done)
		c.a.Bind(next)
	}
}

// stringCode is charCodeAt called on a string, as amd64's is.
func (c *a64Compiler) stringCode(v *ssa.Value, guard a64Guard) {
	if !c.reference(v.Args[0], c.enc.TagObject, guard) {
		return
	}
	c.a.Load(a64B, a64Ctx, abi.OffCharCode)
	c.a.AndImm(a64B, a64B, 0xFFFFFFFF, true)
	c.a.Cmp(a64C, a64B, true)
	guard.jump(arm64.NE)
	if !c.stringUnit(v, v.Args[1], v.Args[2], guard) {
		return
	}
	c.a.Scvtf(a64F0, a64A, true)
	c.setF(v, a64F0)
}

// stringChar is s[i] (ssa.OpStringChar), as amd64's: past the string's
// end, the undefined cell where Go says so (ssa.GoStringAbsent), its out
// of line path made only where the read is, as amd64's.
func (c *a64Compiler) stringChar(v *ssa.Value, guard a64Guard) {
	if !c.reference(v.Args[0], c.enc.TagString, guard) {
		return
	}
	var past a64Guard
	done := arm64.Label(0)
	if c.enc.CallGo != 0 && c.enc.UndefinedCell != 0 {
		slow, stub := c.a.NewLabel(), c.stubLabel(v.State, exitKind(v.Aux))
		done = c.a.NewLabel()
		past = a64GuardLabel(c, slow)
		c.addCold(a64Cold{kind: a64ColdStringAbsent, l0: slow, l1: done, l2: stub})
	}
	c.stringUnitPast(v.Args[1], guard, past, c.stubLabel(v.State, exitKind(v.Aux)))
	c.charAddr(v, guard)
	if done != 0 {
		c.a.Bind(done)
	}
	c.setG(v, a64A)
}

// codeChar is String.fromCharCode(c) (ssa.OpCodeChar), as amd64's.
func (c *a64Compiler) codeChar(v *ssa.Value, guard a64Guard) {
	c.index(v.Args[0], guard)
	c.charCell(v, guard)
}

// stringKeyUnit is amd64's: the index in A, the unit's address in B and
// the unit in A, the units left from it in C where units. It uses A, B, C,
// F0 and F1.
func (c *a64Compiler) stringKeyUnit(v *ssa.Value, rel, units bool, none arm64.Label) {
	fail := a64GuardLabel(c, none)
	s, key := v.Args[0], v.Args[1]
	if c.heapNoRef(s) {
		c.a.B(none)
		return
	}
	if key.Op == ssa.OpBoxF64 {
		if k := c.fpr(key.Args[0], a64F0); k != a64F0 {
			c.a.FMov(a64F0, k)
		}
	} else {
		var w arm64.Reg
		if remat(key) {
			c.materialize(key, a64A)
			w = a64A
		} else {
			w = c.gpr(key, a64A)
		}
		c.movImm(a64B, abi.NumberLimit)
		c.a.Cmp(w, a64B, true)
		fail.jump(arm64.HS)
		c.a.FMovToF(a64F0, w)
	}
	c.reference(s, c.enc.TagString, fail)
	c.refToPtr(a64C, a64C)
	again := c.a.NewLabel()
	c.a.Bind(again)
	c.a.LoadU8(a64B, a64C, c.enc.HeaderKind)
	c.a.CmpImm(a64B, int64(c.enc.KindFlatASCII), false)
	kindOK := c.a.NewLabel()
	c.a.BCond(arm64.EQ, kindOK)
	c.a.CmpImm(a64B, int64(c.enc.KindFlatASCII)+1, false)
	c.a.BCond(arm64.NE, c.thinString(a64C, a64B, again, none))
	c.a.Bind(kindOK)
	c.a.Fcvtzs(a64A, a64F0)
	c.a.Scvtf(a64F1, a64A, true)
	c.a.FCmp(a64F1, a64F0)
	fail.jump(arm64.NE)
	c.a.LoadU32(a64B, a64C, c.enc.StrLength)
	if rel {
		nonNegative := c.a.NewLabel()
		c.a.CmpImm(a64A, 0, true)
		c.a.BCond(arm64.GE, nonNegative)
		c.a.Op(arm64.Add, a64A, a64A, a64B, true)
		c.a.Bind(nonNegative)
	}
	c.a.Cmp(a64A, a64B, true)
	fail.jump(arm64.HS)
	c.a.LoadU8(arm64.X27, a64C, c.enc.HeaderKind)
	utf8, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpImm(arm64.X27, int64(c.enc.KindFlatASCII), false)
	c.a.BCond(arm64.NE, utf8)
	c.a.AddImm(a64B, a64C, int64(c.enc.StringHdrSize), true)
	c.a.Op(arm64.Add, a64B, a64B, a64A, true)
	c.a.LoadU8(a64A, a64B, 0)
	direct := none
	if units {
		direct = c.a.NewLabel()
		one := c.a.NewLabel()
		c.addCold(a64Cold{kind: a64ColdThreeByteUnit, l0: direct, l1: one, l2: none})
		c.a.Bind(one)
		c.movImm(a64C, 1)
	}
	c.a.B(done)
	c.a.Bind(utf8)
	// KindFlatUTF8String: read the cached UTF-16 RawArray at StringHdrSize,
	// or decode fixed-width 3-byte WTF-8 out of line when units is true.
	c.a.LoadU32(a64D, a64C, c.enc.StringHdrSize)
	c.a.Cbz(a64D, direct, false)
	c.refToPtr(a64D, a64D)
	c.a.Op(arm64.Sub, a64B, a64B, a64A, true)
	c.a.AddImm(arm64.X27, a64D, int64(c.enc.StringHdrSize), true)
	c.a.AddLsl(arm64.X27, arm64.X27, a64A, 1)
	c.a.MovRR(a64C, a64B)
	c.a.MovRR(a64B, arm64.X27)
	c.a.LoadU16(a64A, a64B, 0)
	c.a.Bind(done)
}

// stringCodePointOr is ssa.OpStringCodePointOr, as amd64's. It uses A, B,
// C, F0 and F1.
func (c *a64Compiler) stringCodePointOr(v *ssa.Value) {
	none, unit, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.stringKeyUnit(v, false, true, none)
	c.a.CmpImm(a64C, 1, true)
	c.a.BCond(arm64.LS, unit)
	c.a.AddImm(a64C, a64A, -0xD800, false)
	c.a.CmpImm(a64C, 0x400, false)
	c.a.BCond(arm64.HS, unit)
	c.a.LoadU16(a64B, a64B, 2)
	c.a.AddImm(a64B, a64B, -0xDC00, false)
	c.a.CmpImm(a64B, 0x400, false)
	c.a.BCond(arm64.HS, unit)
	c.a.ShiftImm(arm64.Lsl, a64C, a64C, 10, false)
	c.a.Op(arm64.Add, a64C, a64C, a64B, false)
	c.a.AddImm(a64A, a64C, 0x10000, false)
	c.a.Bind(unit)
	c.a.Scvtf(a64F0, a64A, true)
	c.a.B(done)
	c.a.Bind(none)
	c.movImm(a64A, math.Float64bits(-1))
	c.a.FMovToF(a64F0, a64A)
	c.a.Bind(done)
	c.setF(v, a64F0)
}

// stringAtOr is ssa.OpStringAtOr, as amd64's. It uses A, B, C, F0 and F1.
func (c *a64Compiler) stringAtOr(v *ssa.Value) {
	none, done := c.a.NewLabel(), c.a.NewLabel()
	c.stringKeyUnit(v, true, false, none)
	c.a.CmpImm(a64A, 256, true)
	c.a.BCond(arm64.HS, none)
	c.a.Load(a64B, a64Ctx, abi.OffCharStrings)
	c.a.Cbz(a64B, none, true)
	c.a.AddLsl(a64A, a64B, a64A, c.valueShift())
	c.a.B(done)
	c.a.Bind(none)
	c.movImm(a64A, 0)
	c.a.Bind(done)
	c.setG(v, a64A)
}

// cursorCell is ssa.OpCursorCell, as amd64's. It uses A, B, C and D.
func (c *a64Compiler) cursorCell(v *ssa.Value) {
	x := v.Args[0]
	none, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, a64A)
	c.a.AndImm(a64B, w, 0xFFFFFFFF, true)
	if v.Index == 1 {
		c.heapExoticData(a64A, a64B)
		c.a.AddImm(a64A, a64A, int64(c.enc.IterState+c.enc.IterNext), true)
		c.setG(v, a64A)
		return
	}
	if v.Index == ssa.CursorState {
		c.heapExoticData(a64A, a64B)
		c.a.AddImm(a64A, a64A, int64(c.enc.IterState), true)
		c.setG(v, a64A)
		return
	}
	c.a.Cbz(a64B, none, true)
	c.objectPart(a64D, a64B, a64C, c.enc.ClassCursor, c.enc.IterState, a64GuardLabel(c, none))
	c.a.LoadU8(a64C, a64D, c.enc.IterDone)
	c.a.Cbnz(a64C, none, false)
	c.a.LoadU8(a64C, a64D, c.enc.IterForIn)
	c.a.Cbnz(a64C, none, false)
	c.a.LoadU32(a64C, a64D, c.enc.IterArr)
	c.a.Cbnz(a64C, none, false)
	c.a.Load(a64C, a64D, c.enc.IterNext)
	if v.Const.Bits != 0 {
		c.movImm(a64B, c.enc.TagObject|uint64(uint32(v.Const.Bits)))
		c.a.Cmp(a64C, a64B, true)
		c.a.BCond(arm64.NE, none)
	} else {
		// Any function of a closure, as amd64's.
		c.heapCmpTag(a64C, a64B, c.enc.TagObject)
		c.a.BCond(arm64.NE, none)
		c.a.AndImm(a64C, a64C, 0xFFFFFFFF, true)
		c.objectData(a64C, a64C, a64B, c.enc.FuncData, a64GuardLabel(c, none))
		c.a.Load(a64C, a64C, c.enc.FuncClosure)
		c.a.Cbz(a64C, none, true)
	}
	c.a.AddImm(a64A, a64D, int64(c.enc.IterIter), true)
	c.a.B(done)
	c.a.Bind(none)
	c.movImm(a64A, 0)
	c.a.Bind(done)
	c.setG(v, a64A)
}

// typeofCell is ssa.OpTypeofCell, as amd64's. It uses A, B and C.
func (c *a64Compiler) typeofCell(v *ssa.Value) {
	a := v.Args[0]
	none, done := c.a.NewLabel(), c.a.NewLabel()
	var at [8]arm64.Label
	for i := range at {
		at[i] = c.a.NewLabel()
	}
	w := c.gpr(a, a64B)
	object := c.a.NewLabel()
	base := uint32(abi.NumberLimit >> 32)
	addImm := uint32(0) - base
	heapBase := (uint32(c.enc.TagObject>>32) - base) &^ 0xFFF
	fitsAdd := func(x uint32) bool { return x < 4096 || (x&0xFFF == 0 && x < 1<<24) }
	if uint64(abi.NumberLimit)&0xFFFFFFFF == 0 && c.enc.True>>32 == c.enc.False>>32 && uint32(c.enc.ShortBigBase) == 0 &&
		base != 0 && uint32(c.enc.TagObject>>32) >= base && uint32(c.enc.ShortBigBase>>32) >= base &&
		fitsAdd(addImm) && fitsAdd(heapBase) &&
		fitsAdd(uint32(c.enc.Undefined>>32)-base) &&
		fitsAdd(uint32(c.enc.Null>>32)-base) &&
		fitsAdd(uint32(c.enc.True>>32)-base) &&
		fitsAdd(uint32(c.enc.ShortBigBase>>32)-base) &&
		fitsAdd(uint32(c.enc.TagString>>32)-base-heapBase) &&
		fitsAdd(uint32(c.enc.TagObject>>32)-base-heapBase) &&
		fitsAdd(uint32(c.enc.TagSymbol>>32)-base-heapBase) &&
		fitsAdd(uint32(c.enc.TagHeapBigInt>>32)-base-heapBase) {
		c.a.ShiftImm(arm64.Lsr, a64A, w, 32, true)
		c.a.AddsImm(a64A, a64A, int64(addImm), false)
		c.a.BCond(arm64.LO, at[ssa.TypeofNumber])
		c.a.SubsImm(a64C, a64A, int64(heapBase), false)
		c.a.CmpImm(a64C, int64(uint32(c.enc.TagString>>32)-base-heapBase), false)
		c.a.BCond(arm64.EQ, at[ssa.TypeofString])
		c.a.CmpImm(a64C, int64(uint32(c.enc.TagObject>>32)-base-heapBase), false)
		c.a.BCond(arm64.EQ, object)
		c.a.CmpImm(a64A, int64(uint32(c.enc.Undefined>>32)-base), false)
		c.a.BCond(arm64.EQ, at[ssa.TypeofUndefined])
		c.a.CmpImm(a64A, int64(uint32(c.enc.Null>>32)-base), false)
		c.a.BCond(arm64.EQ, at[ssa.TypeofObject])
		c.a.CmpImm(a64A, int64(uint32(c.enc.True>>32)-base), false)
		c.a.BCond(arm64.EQ, at[ssa.TypeofBoolean])
		c.a.CmpImm(a64C, int64(uint32(c.enc.TagSymbol>>32)-base-heapBase), false)
		c.a.BCond(arm64.EQ, at[ssa.TypeofSymbol])
		c.a.CmpImm(a64A, int64(uint32(c.enc.ShortBigBase>>32)-base), false)
		c.a.BCond(arm64.HS, at[ssa.TypeofBigInt])
		c.a.CmpImm(a64C, int64(uint32(c.enc.TagHeapBigInt>>32)-base-heapBase), false)
		c.a.BCond(arm64.EQ, at[ssa.TypeofBigInt])
		c.a.B(none)
	} else {
		cmp := func(word uint64) {
			c.movImm(a64A, word)
			c.a.Cmp(w, a64A, true)
		}
		cmp(abi.NumberLimit)
		c.a.BCond(arm64.LO, at[ssa.TypeofNumber])
		for _, k := range []struct {
			word uint64
			i    int
		}{{c.enc.Undefined, ssa.TypeofUndefined}, {c.enc.Null, ssa.TypeofObject},
			{c.enc.True, ssa.TypeofBoolean}, {c.enc.False, ssa.TypeofBoolean}} {
			cmp(k.word)
			c.a.BCond(arm64.EQ, at[k.i])
		}
		c.heapCmpTag(w, a64A, c.enc.TagString)
		c.a.BCond(arm64.EQ, at[ssa.TypeofString])
		c.heapCmpTag(w, a64A, c.enc.TagSymbol)
		c.a.BCond(arm64.EQ, at[ssa.TypeofSymbol])
		c.heapCmpTag(w, a64A, c.enc.TagObject)
		c.a.BCond(arm64.EQ, object)
		cmp(c.enc.ShortBigBase)
		c.a.BCond(arm64.HS, at[ssa.TypeofBigInt])
		c.heapCmpTag(w, a64A, c.enc.TagHeapBigInt)
		c.a.BCond(arm64.EQ, at[ssa.TypeofBigInt])
		c.a.B(none)
	}
	c.a.Bind(object)
	c.refToPtr(a64C, w)
	c.a.LoadU8(a64A, a64C, c.enc.ObjectFlags)
	c.a.TstImm(a64A, uint64(c.enc.FlagHTMLDDA), false)
	c.a.BCond(arm64.NE, at[ssa.TypeofUndefined])
	c.a.LoadU8(a64A, a64C, c.enc.ObjectClass)
	c.a.CmpImm(a64A, int64(c.enc.ClassFunction), false)
	c.a.BCond(arm64.EQ, at[ssa.TypeofFunction])
	c.a.CmpImm(a64A, int64(c.enc.ClassProxy), false)
	c.a.BCond(arm64.EQ, none)
	c.a.B(at[ssa.TypeofObject])
	for i, l := range at {
		c.a.Bind(l)
		c.movImm(a64A, v.Const.Bits+uint64(i)*uint64(c.enc.ValueSize))
		c.a.B(done)
	}
	c.a.Bind(none)
	c.movImm(a64A, 0)
	c.a.Bind(done)
	c.setG(v, a64A)
}

// numberIs is ssa.OpNumberIs, as amd64's. It uses A, B, F0 and F1.
func (c *a64Compiler) numberIs(v *ssa.Value) {
	x := v.Args[0]
	no, done := c.a.NewLabel(), c.a.NewLabel()
	if x.Op == ssa.OpBoxF64 {
		if k := c.fpr(x.Args[0], a64F0); k != a64F0 {
			c.a.FMov(a64F0, k)
		}
		c.a.FMovFromF(a64A, a64F0)
	} else {
		if remat(x) {
			c.materialize(x, a64A)
		} else if w := c.gpr(x, a64A); w != a64A {
			c.a.MovRR(a64A, w)
		}
		c.movImm(a64B, abi.NumberLimit)
		c.a.Cmp(a64A, a64B, true)
		c.a.BCond(arm64.HS, no)
		c.a.FMovToF(a64F0, a64A)
	}
	switch v.Aux {
	case ssa.NumberIsNaN:
		c.a.FCmp(a64F0, a64F0)
		c.a.Cset(a64A, arm64.VS)
	case ssa.NumberIsFinite:
		c.a.FArith(arm64.FSub, a64F1, a64F0, a64F0)
		c.a.FCmp(a64F1, a64F1)
		c.a.Cset(a64A, arm64.VC)
	default:
		c.a.ShiftImm(arm64.Lsl, a64A, a64A, 1, true)
		c.a.ShiftImm(arm64.Lsr, a64A, a64A, 1, true)
		if v.Aux == ssa.NumberIsSafeInteger {
			c.movImm(a64B, math.Float64bits(1<<53-1))
			c.a.Cmp(a64A, a64B, true)
			c.a.BCond(arm64.HI, no)
		} else {
			small := c.a.NewLabel()
			c.movImm(a64B, math.Float64bits(1<<53))
			c.a.Cmp(a64A, a64B, true)
			c.a.BCond(arm64.LO, small)
			c.movImm(a64B, math.Float64bits(math.Inf(1)))
			c.a.Cmp(a64A, a64B, true)
			c.a.Cset(a64A, arm64.LO)
			c.a.B(done)
			c.a.Bind(small)
		}
		c.a.Fcvtzs(a64A, a64F0)
		c.a.Scvtf(a64F1, a64A, true)
		c.a.FCmp(a64F1, a64F0)
		c.a.Cset(a64A, arm64.EQ)
	}
	c.a.B(done)
	c.a.Bind(no)
	c.movImm(a64A, 0)
	c.a.Bind(done)
	c.setG(v, a64A)
}

// codeCharOr is ssa.OpCodeCharOr, as amd64's. It uses A, B, F0 and F1.
func (c *a64Compiler) codeCharOr(v *ssa.Value) {
	none, done := c.a.NewLabel(), c.a.NewLabel()
	fail := a64GuardLabel(c, none)
	c.index(v.Args[0], fail)
	c.a.CmpImm(a64A, 256, true)
	fail.jump(arm64.HS)
	c.a.Load(a64B, a64Ctx, abi.OffCharStrings)
	c.a.Cbz(a64B, none, true)
	c.a.AddLsl(a64A, a64B, a64A, c.valueShift())
	c.a.B(done)
	c.a.Bind(none)
	c.movImm(a64A, 0)
	c.a.Bind(done)
	c.setG(v, a64A)
}

// iterRelease is amd64's, of the state at a64B. It uses a64C.
func (c *a64Compiler) iterRelease() {
	if c.enc.IterState != 0 {
		c.movImm(a64C, 1)
		c.a.Store8(a64B, c.enc.IterDone+abi.IterReleased, a64C)
	}
}

// oddball is ssa.OpOddballF64, as amd64's. It uses A.
func (c *a64Compiler) oddball(v *ssa.Value, fail a64Guard) {
	r := c.gpr(v.Args[0], a64B)
	d := c.fdst(v)
	done, tagged, zero := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.ShiftImm(arm64.Lsr, a64A, r, 51, true)
	c.a.CmpImm(a64A, 0x1FFF, false)
	c.a.BCond(arm64.EQ, tagged)
	c.a.FMovToF(d, r)
	c.a.B(done)
	c.a.Bind(tagged)
	for _, k := range []struct {
		word, bits uint64
	}{{c.enc.Undefined, 0x7FF8000000000000}, {c.enc.True, 0x3FF0000000000000}} {
		next := c.a.NewLabel()
		c.movImm(a64A, k.word)
		c.a.Cmp(r, a64A, true)
		c.a.BCond(arm64.NE, next)
		c.movImm(a64A, k.bits)
		c.a.FMovToF(d, a64A)
		c.a.B(done)
		c.a.Bind(next)
	}
	c.movImm(a64A, c.enc.Null)
	c.a.Cmp(r, a64A, true)
	c.a.BCond(arm64.EQ, zero)
	c.movImm(a64A, c.enc.False)
	c.a.Cmp(r, a64A, true)
	if v.Index == 1 && c.enc.CallGo != 0 && exitKind(v.Aux) == abi.ExitHost {
		// As amd64's: a string of a few decimal digits converted natively
		// (digits), anything else by Go (ssa.GoNumber).
		slow := c.a.NewLabel()
		c.a.BCond(arm64.NE, slow)
		c.addCold(a64Cold{kind: a64ColdNumberGo, l0: slow, l1: done, v: v, r: arm64.Reg(d)})
	} else {
		fail.jump(arm64.NE)
	}
	c.a.Bind(zero)
	c.movImm(a64A, 0)
	c.a.FMovToF(d, a64A)
	c.a.Bind(done)
	c.setF(v, d)
}

// digits is amd64's, its number in d, the end of the string's bytes kept
// in D. It uses A to D and F1.
func (c *a64Compiler) digits(x *ssa.Value, d arm64.FReg, other arm64.Label) {
	dot := abi.OffNumberTemps
	w := c.gpr(x, a64A)
	c.heapCmpTag(w, a64B, c.enc.TagString)
	c.a.BCond(arm64.NE, other)
	c.refToPtr(a64C, w)
	again := c.a.NewLabel()
	c.a.Bind(again)
	c.a.LoadU8(a64A, a64C, c.enc.HeaderKind)
	c.a.CmpImm(a64A, int64(c.enc.KindFlatASCII), false)
	c.a.BCond(arm64.NE, c.thinString(a64C, a64A, again, other))
	c.a.LoadU32(a64A, a64C, c.enc.StrLength)
	c.a.AddImm(a64A, a64A, -1, true)
	c.a.CmpImm(a64A, maxDigits-1, true)
	c.a.BCond(arm64.HI, other)
	c.a.AddImm(a64B, a64C, int64(c.enc.StringHdrSize), true)
	c.a.Op(arm64.Add, a64D, a64B, a64A, true)
	c.a.AddImm(a64D, a64D, 1, true)
	c.movImm(a64A, 0)
	c.a.Store(a64Ctx, dot, a64A)
	first := dot + 8
	c.a.LoadU8(a64C, a64B, 0)
	c.a.Store(a64Ctx, first, a64C)
	digits, sign := c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpImm(a64C, '-', false)
	c.a.BCond(arm64.EQ, sign)
	c.a.CmpImm(a64C, '+', false)
	c.a.BCond(arm64.NE, digits)
	c.a.Bind(sign)
	c.a.AddImm(a64B, a64B, 1, true)
	c.a.Cmp(a64B, a64D, true)
	c.a.BCond(arm64.EQ, other)
	c.a.Bind(digits)
	loop, next, point := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Bind(loop)
	c.a.LoadU8(a64C, a64B, 0)
	c.a.AddImm(a64C, a64C, -'0', false)
	c.a.CmpImm(a64C, 9, false)
	c.a.BCond(arm64.HI, point)
	// m = m*10 + d: m + m<<2, then d + that<<1.
	c.a.AddLsl(a64A, a64A, a64A, 2)
	c.a.AddLsl(a64A, a64C, a64A, 1)
	c.a.Bind(next)
	c.a.AddImm(a64B, a64B, 1, true)
	c.a.Cmp(a64B, a64D, true)
	c.a.BCond(arm64.LO, loop)
	c.a.Scvtf(d, a64A, true)
	end := c.a.NewLabel()
	c.a.Load(a64C, a64Ctx, dot)
	c.a.Cbz(a64C, end, true)
	c.a.Op(arm64.Subs, a64B, a64B, a64C, true)
	c.a.BCond(arm64.EQ, other)
	c.movImm(a64C, 1)
	tens := c.a.NewLabel()
	c.a.Bind(tens)
	c.a.AddLsl(a64C, a64C, a64C, 2)
	c.a.AddLsl(a64C, a64C, a64C, 0)
	c.a.SubsImm(a64B, a64B, 1, true)
	c.a.BCond(arm64.NE, tens)
	c.a.Scvtf(a64F1, a64C, true)
	c.a.FArith(arm64.FDiv, d, d, a64F1)
	c.a.B(end)
	c.a.Bind(point)
	c.a.CmpImm(a64C, '.'-'0', false)
	c.a.BCond(arm64.NE, other)
	c.a.Load(a64C, a64Ctx, dot)
	c.a.Cbnz(a64C, other, true)
	c.a.AddImm(a64C, a64B, 1, true)
	c.a.Store(a64Ctx, dot, a64C)
	c.a.B(next)
	c.a.Bind(end)
	positive := c.a.NewLabel()
	c.a.Load(a64C, a64Ctx, first)
	c.a.CmpImm(a64C, '-', false)
	c.a.BCond(arm64.NE, positive)
	c.a.FNeg(d, d)
	c.a.Bind(positive)
}

// forInDone is ssa.OpForInDone, as amd64's. It uses A to C.
func (c *a64Compiler) forInDone(v *ssa.Value) {
	if c.enc.IterState == 0 {
		return
	}
	x := v.Args[0]
	var w arm64.Reg
	if remat(x) {
		c.materialize(x, a64A)
		w = a64A
	} else {
		w = c.gpr(x, a64A)
	}
	done := c.a.NewLabel()
	if forInCursor(x, c.enc) {
		c.forInState(a64B, w, a64GuardLabel(c, done))
	} else {
		c.heapCmpTag(w, a64B, c.enc.TagObject)
		c.a.BCond(arm64.NE, done)
		c.a.AndImm(a64B, w, 0xFFFFFFFF, true)
		c.a.Cbz(a64B, done, true)
		c.objectPart(a64B, a64B, a64C, c.enc.ClassCursor, c.enc.IterState, a64GuardLabel(c, done))
		c.a.LoadU8(a64C, a64B, c.enc.IterForIn)
		c.a.Cbz(a64C, done, false)
	}
	c.movImm(a64A, 1)
	c.a.Store8(a64B, c.enc.IterDone, a64A)
	c.a.Bind(done)
}

// freeze is ssa.OpFreeze, as amd64's: if v's operand is a building string
// (StrFlagBuilding in Header.Aux16), clears its building bit so later appends
// will not mutate it in place.
func (c *a64Compiler) freeze(v *ssa.Value) {
	x := v.Args[0]
	var w arm64.Reg
	if remat(x) {
		c.materialize(x, a64A)
		w = a64A
	} else {
		w = c.gpr(x, a64A)
	}
	done := c.a.NewLabel()
	c.heapExtractRef(a64B, w, a64C, c.enc.TagString, done)
	c.refToPtr(a64B, a64B)
	c.a.LoadU8(a64C, a64B, c.enc.HeaderAux16)
	c.a.AndImm(a64D, a64C, uint64(abi.StrFlagBuilding), true)
	c.a.Cbz(a64D, done, true)
	c.a.AndImm(a64C, a64C, ^uint64(abi.StrFlagBuilding), true)
	c.a.Store8(a64B, c.enc.HeaderAux16, a64C)
	c.a.Bind(done)
}

// charCell is the cell of the runtime's string of the code unit in A,
// below 256, as amd64's.
func (c *a64Compiler) charCell(v *ssa.Value, guard a64Guard) {
	c.charAddr(v, guard)
	c.setG(v, a64A)
}

// charAddr is charCell's cell, in A.
func (c *a64Compiler) charAddr(v *ssa.Value, guard a64Guard) {
	c.a.CmpImm(a64A, 256, true)
	guard.jump(arm64.HS)
	c.a.Load(a64B, a64Ctx, abi.OffCharStrings)
	c.a.Cbz(a64B, c.stubLabel(v.State, exitKind(v.Aux)), true)
	c.a.AddLsl(a64A, a64B, a64A, c.valueShift())
}

// stringUnit reads the code unit at index key of str, a string, into A, as
// amd64's, and reports whether the code goes on. It uses B and C.
func (c *a64Compiler) stringUnit(v, str, key *ssa.Value, guard a64Guard) bool {
	if !c.reference(str, c.enc.TagString, guard) {
		return false
	}
	c.stringUnitAt(key, guard, c.stubLabel(v.State, exitKind(v.Aux)))
	return true
}

// stringUnitAt is stringUnit once the string is in C, failing at fail, as
// guard does.
func (c *a64Compiler) stringUnitAt(key *ssa.Value, guard a64Guard, fail arm64.Label) {
	c.stringUnitPast(key, guard, a64Guard{}, fail)
}

// stringUnitPast is stringUnitAt, an index past the string's end going to
// past, if not nil, the string Ref in C and the index in A. A rope or non-ASCII
// string goes to Go (stringUnitGo), or to fail where the code cannot call Go.
func (c *a64Compiler) stringUnitPast(key *ssa.Value, guard, past a64Guard, fail arm64.Label) {
	if past.c == nil {
		past = guard
	}
	c.index(key, guard)
	c.refToPtr(a64D, a64C)
	c.a.LoadU32(a64B, a64D, c.enc.StrLength)
	c.a.Cmp(a64A, a64B, true)
	past.jump(arm64.HS)
	done := c.a.NewLabel()
	if c.enc.CallGo != 0 {
		fail = c.stringUnitGo(done)
	}
	nonASCII := c.a.NewLabel()
	c.a.LoadU8(a64B, a64D, c.enc.HeaderKind)
	c.a.CmpImm(a64B, int64(c.enc.KindFlatASCII), false)
	c.a.BCond(arm64.NE, nonASCII)
	c.a.AddImm(a64B, a64D, int64(c.enc.StringHdrSize), true)
	c.a.Op(arm64.Add, a64B, a64B, a64A, true)
	c.a.LoadU8(a64A, a64B, 0)
	c.a.Bind(done)
	c.addCold(a64Cold{kind: a64ColdStringUTF8, l0: nonASCII, l1: done, l2: fail})
}

// thinString is amd64's.
func (c *a64Compiler) thinString(str, tmp arm64.Reg, again, other arm64.Label) arm64.Label {
	thin := c.a.NewLabel()
	c.addCold(a64Cold{kind: a64ColdThinString, r: str, i0: int32(tmp), l0: thin, l1: again, l2: other})
	return thin
}

// stringFormUnit is amd64's, of the string at the address in D and the index in
// A, which it leaves as it is, as it does C: the unit, or -1, in B. It uses D and
// X27.
func (c *a64Compiler) stringFormUnit() {
	a := c.a
	at := arm64.X27
	back := func() {
		a.Load(at, a64Ctx, abi.OffProbeBack)
		a.Br(at)
	}
	kind := func() { a.LoadU8(a64B, a64D, c.enc.HeaderKind) }
	ascii := func(no arm64.Label) {
		a.LoadU16(a64B, a64D, c.enc.HeaderAux16)
		a.TstImm(a64B, uint64(abi.StrFlagASCII), false)
		a.BCond(arm64.EQ, no)
	}
	parent := func() {
		a.LoadU32(a64B, a64D, abi.StrSliceParent)
		c.refToPtr(a64D, a64B)
		kind()
	}
	// The flags are of whether each unit is of three bytes.
	narrow := func() {
		a.LoadU32(a64B, a64D, c.enc.StrLength)
		a.AddLsl(a64B, a64B, a64B, 1)
		a.LoadU32(at, a64D, c.enc.StrByteLen)
		a.Cmp(a64B, at, true)
	}
	notSlice, extern, wide, wideFlat, wideSlice, units, three, none := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// The index, a slice's offset added, is kept in the context, since A keeps
	// the one it was given, and at and B are all the registers there are.
	idx := abi.OffNumberTemps
	a.Store(a64Ctx, idx, a64A)
	threeSlice, threeExtern, threeAt := a.NewLabel(), a.NewLabel(), a.NewLabel()
	add := func(off int32) {
		a.LoadU32(a64B, a64D, off)
		a.Op(arm64.Add, a64B, a64B, a64A, true)
		a.Store(a64Ctx, idx, a64B)
	}
	kind()
	a.CmpImm(a64B, int64(abi.StrKindSlice), false)
	a.BCond(arm64.NE, notSlice)
	ascii(wideSlice)
	add(abi.StrSliceByteOffset)
	parent()
	a.AddImm(a64B, a64B, -int64(c.enc.KindFlatASCII), false)
	a.CmpImm(a64B, 1, false)
	a.BCond(arm64.HI, extern)
	a.AddImm(a64D, a64D, int64(c.enc.StringHdrSize), true)
	a.AddLsl(a64D, a64D, a64B, 3)
	a.Load(at, a64Ctx, idx)
	a.Op(arm64.Add, a64D, a64D, at, true)
	a.LoadU8(a64B, a64D, 0)
	back()

	a.Bind(notSlice)
	a.CmpImm(a64B, int64(abi.StrKindExtern), false)
	a.BCond(arm64.NE, none)
	ascii(wide)
	a.Bind(extern)
	a.Load(a64D, a64D, abi.StrExternData)
	a.Load(at, a64Ctx, idx)
	a.Op(arm64.Add, a64D, a64D, at, true)
	a.LoadU8(a64B, a64D, 0)
	back()

	a.Bind(wideSlice)
	a.LoadU32(a64B, a64D, abi.StrSliceUnits)
	a.Cbnz(a64B, units, false)
	narrow()
	a.BCond(arm64.EQ, threeSlice)
	add(abi.StrSliceUnitOffset)
	parent()
	a.CmpImm(a64B, int64(c.enc.KindFlatASCII)+1, false)
	a.BCond(arm64.EQ, wideFlat)
	a.CmpImm(a64B, int64(abi.StrKindExtern), false)
	a.BCond(arm64.NE, none)
	a.Bind(wide)
	a.LoadU32(a64B, a64D, abi.StrExternUnits)
	a.Cbnz(a64B, units, false)
	narrow()
	a.BCond(arm64.NE, none)
	a.Load(a64D, a64D, abi.StrExternData)
	a.B(three)
	a.Bind(wideFlat)
	a.LoadU32(a64B, a64D, c.enc.StringHdrSize)
	a.Cbnz(a64B, units, false)
	narrow()
	a.BCond(arm64.NE, none)
	a.AddImm(a64D, a64D, int64(c.enc.StringHdrSize+8), true)
	a.Bind(three)
	a.Load(at, a64Ctx, idx)
	a.AddLsl(at, at, at, 1)
	a.Bind(threeAt)
	a.Op(arm64.Add, a64D, a64D, at, true)
	a.LoadU8(a64B, a64D, 0)
	a.AndImm(a64B, a64B, 15, false)
	for i := int32(1); i <= 2; i++ {
		a.LoadU8(at, a64D, i)
		a.AndImm(at, at, 63, false)
		a.AddLsl(a64B, at, a64B, 6)
	}
	back()

	// A slice of three bytes each, whatever its parent's others are.
	a.Bind(threeSlice)
	a.LoadU32(at, a64D, abi.StrSliceByteOffset)
	a.Op(arm64.Add, at, at, a64A, true)
	a.AddLsl(at, at, a64A, 1)
	parent()
	a.CmpImm(a64B, abi.StrKindExtern, false)
	a.BCond(arm64.EQ, threeExtern)
	a.AddImm(a64D, a64D, int64(c.enc.StringHdrSize+8), true)
	a.B(threeAt)
	a.Bind(threeExtern)
	a.Load(a64D, a64D, abi.StrExternData)
	a.B(threeAt)

	a.Bind(units)
	c.refToPtr(a64D, a64B)
	a.AddImm(a64D, a64D, int64(c.enc.ValueArrayHdrSize), true) // RawArrayHdrSize == 16
	a.Load(at, a64Ctx, idx)
	a.AddLsl(a64D, a64D, at, 1)
	a.LoadU16(a64B, a64D, 0)
	back()
	a.Bind(none)
	c.movImm(a64B, ^uint64(0))
	back()
}

// stringUnitGo is amd64's: the string in C and the index in A to Go
// (ssa.GoCharCode), out of line, the unit back in A at done.
func (c *a64Compiler) stringUnitGo(done arm64.Label) arm64.Label {
	slow := c.a.NewLabel()
	c.addCold(a64Cold{kind: a64ColdStringUnitGo, l0: slow, l1: done, i0: int32(c.budget)})
	return slow
}

// substringChar is s.substring(i, j), s.slice(i, j), s.substr(i, j) or
// s.charAt(i) (ssa.OpSubstringChar), as amd64's. It uses A, B, C, D, F0,
// F1 and F2.
func (c *a64Compiler) substringChar(v *ssa.Value) {
	none, done := c.a.NewLabel(), c.a.NewLabel()
	fail := a64GuardLabel(c, none)
	if v.Aux != ssa.SubstrAt {
		c.movImm(a64D, math.Float64bits(1))
		c.a.FMovToF(a64F2, a64D)
		if v.Aux == ssa.SubstrLength {
			c.a.FCmp(c.fpr(v.Args[2], a64F1), a64F2)
		} else {
			c.a.FArith(arm64.FAdd, a64F2, a64F2, c.fpr(v.Args[1], a64F0))
			c.a.FCmp(a64F2, c.fpr(v.Args[2], a64F1))
		}
		fail.jump(arm64.NE)
	}
	c.reference(v.Args[0], c.enc.TagString, fail)
	c.stringUnitAt(v.Args[1], fail, none)
	c.a.CmpImm(a64A, 256, true)
	fail.jump(arm64.HS)
	c.a.Load(a64B, a64Ctx, abi.OffCharStrings)
	c.a.Cbz(a64B, none, true)
	c.a.AddLsl(a64A, a64B, a64A, c.valueShift())
	c.a.B(done)
	c.a.Bind(none)
	c.movImm(a64A, 0)
	c.a.Bind(done)
	c.setG(v, a64A)
}

// index converts an element's key to an index in A, failing unless it is an
// integer in [0, 2**32). FCVTZS saturates, so a key of 2**63 or more gives
// 2**63-1, whose top half is not clear. It uses B and F1.
func (c *a64Compiler) index(key *ssa.Value, guard a64Guard) {
	c.indexChecked(key, guard, true)
}

// indexBounded is index for callers that immediately compare the result
// unsigned against a dense array length (< 2^32): negative and >= 2^32
// integers fail that comparison without a separate high-word check. The
// comparison must be of all 64 bits (amd64's indexBounded).
func (c *a64Compiler) indexBounded(key *ssa.Value, guard a64Guard) {
	c.indexChecked(key, guard, false)
}

// indexChecked is amd64's indexChecked: key as a 64-bit integer, failing
// to guard where it is none, and, if checkHigh, where a double's is 2^32
// or past.
func (c *a64Compiler) indexChecked(key *ssa.Value, guard a64Guard, checkHigh bool) {
	if key.Type == ssa.Int32 {
		// As amd64's: an int32 sign-extended, a negative one past any
		// length (element's unsigned comparison).
		c.a.Sxtw(a64A, c.gpr(key, a64A))
		return
	}
	if i, ok := constIndex(key); ok {
		// As amd64's: a constant index, nothing to check.
		c.movImm(a64A, i)
		return
	}
	k := c.fpr(key, a64F0)
	c.a.Fcvtzs(a64A, k)
	if !checkHigh && c.useFlags[key.ID]&wholeIndex != 0 {
		return
	}
	c.a.Scvtf(a64F1, a64A, true)
	c.a.FCmp(a64F1, k)
	guard.jump(arm64.NE)
	if checkHigh {
		c.a.ShiftImm(arm64.Lsr, a64B, a64A, 32, true)
		c.a.CmpImm(a64B, 0, true)
		guard.jump(arm64.NE)
	}
}

// keyBits is amd64's: the key's double's bits in A. It uses F0.
func (c *a64Compiler) keyBits(key *ssa.Value) {
	if key.Type == ssa.Int32 {
		c.a.Scvtf(a64F0, c.gpr(key, a64A), false)
		c.a.FMovFromF(a64A, a64F0)
		return
	}
	if _, ok := constIndex(key); ok {
		c.movImm(a64A, key.Const.Bits)
		return
	}
	c.a.FMovFromF(a64A, c.fpr(key, a64F0))
}

// elementRead loads an array's element at the index in A into B, as amd64's
// element does, by the cage's pinned register. It uses A and C. The array's
// cage pointer is in C where loaded says so.
func (c *a64Compiler) elementRead(array *ssa.Value, loaded bool, guard a64Guard) {
	if !loaded {
		c.refToPtr(a64C, c.gpr(array, a64C))
	}
	c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
	c.a.Cmp(a64A, a64B, true)
	guard.jump(arm64.HS)
	c.a.LoadU32(a64B, a64C, c.enc.ArrElems)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.LoadIdx(a64B, a64Cage, a64A, true)
	c.movImm(a64C, abi.NumberLimit)
	c.a.Cmp(a64B, a64C, true)
	guard.jump(arm64.HS)
}

// element turns the index in A into the address of an array's element in
// A, and its value in B, for a store: elementRead's checks. It uses C.
func (c *a64Compiler) element(array *ssa.Value, guard a64Guard) {
	c.refToPtr(a64C, c.gpr(array, a64C))
	c.elementPtr(guard)
}

// elementPtr is element when C already holds the array's cage pointer.
func (c *a64Compiler) elementPtr(guard a64Guard) {
	c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
	c.a.Cmp(a64A, a64B, true)
	guard.jump(arm64.HS)
	c.elementAddr()
	c.a.Load(a64B, a64A, 0)
	c.movImm(a64C, abi.NumberLimit)
	c.a.Cmp(a64B, a64C, true)
	guard.jump(arm64.HS)
}

// elementAddr takes the array in C and the checked index in A.
func (c *a64Compiler) elementAddr() {
	c.a.LoadU32(a64B, a64C, c.enc.ArrElems)
	c.refToPtr(a64B, a64B)
	c.a.AddLsl(a64A, a64B, a64A, 3)
}

// indexedOf finds an array or a typed array (OpIndexedOf), as amd64's.
func (c *a64Compiler) indexedOf(v *ssa.Value, guard a64Guard) {
	if !c.objectOf(v, a64C, guard) {
		return
	}
	if v.Known {
		c.setG(v, a64C)
		return
	}
	ok := c.a.NewLabel()
	c.refToPtr(a64A, a64C)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectClass)
	c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
	c.a.BCond(arm64.EQ, ok)
	c.a.CmpImm(a64B, int64(c.enc.ClassTypedArray), false)
	guard.jump(arm64.NE)
	c.a.Bind(ok)
	c.setG(v, a64C)
}

// typedArray jumps to typed unless the object array, from OpIndexedOf, is
// an Array. It uses B.
func (c *a64Compiler) typedArray(array *ssa.Value, typed arm64.Label) {
	c.refToPtr(a64B, c.gpr(array, a64B))
	c.a.LoadU8(a64B, a64B, c.enc.ObjectClass)
	c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
	c.a.BCond(arm64.NE, typed)
}

// typedArrayPtr is typedArray leaving array's cage pointer in C (which
// indexBounded preserves) so a following elementPtr avoids a second refToPtr.
func (c *a64Compiler) typedArrayPtr(array *ssa.Value, typed arm64.Label) {
	c.refToPtr(a64C, c.gpr(array, a64C))
	c.a.LoadU8(a64B, a64C, c.enc.ObjectClass)
	c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
	c.a.BCond(arm64.NE, typed)
}

// arrayClass jumps to array if the object of an element read or write of
// a number compiled for a typed array's element type, from OpIndexedOf,
// is an Array, as amd64's. It uses B, and leaves the object's address in C
// (typedElement's havePtr).
func (c *a64Compiler) arrayClass(of *ssa.Value, array arm64.Label) {
	c.refToPtr(a64C, c.gpr(of, a64C))
	c.a.LoadU8(a64B, a64C, c.enc.ObjectClass)
	c.a.CmpImm(a64B, int64(c.enc.ClassArray), false)
	c.a.BCond(arm64.EQ, array)
}

// typedClass fails unless the object array, from OpIndexedOf, is a typed
// array, as amd64's. It uses B.
func (c *a64Compiler) typedClass(array *ssa.Value, fail a64Guard) {
	c.refToPtr(a64B, c.gpr(array, a64B))
	c.a.LoadU8(a64B, a64B, c.enc.ObjectClass)
	c.a.CmpImm(a64B, int64(c.enc.ClassTypedArray), false)
	fail.jump(arm64.NE)
}

// typedElement finds a typed array's element, as amd64's: its address in
// A, the first element's in B, the view's element type in C -- for a
// store, with the byte after it. It uses A, B, C, D and F1. Once Go has
// made the view's copy anew, it starts again at again, if not nil, as
// amd64's.
func (c *a64Compiler) typedElement(array, key *ssa.Value, store, havePtr bool, fail a64Guard, again *arm64.Label) {
	if c.enc.TypedEpoch == 0 {
		// An encoding with no typed arrays.
		if to, ok := fail.label(); ok {
			c.a.B(to)
		}
		return
	}
	c.typedIndex(array, key, havePtr, fail, again)
	c.typedParts(a64C, store)
}

// typedParts puts in B and kind what typedElement leaves in B and C, of the
// typed array whose address is in C.
func (c *a64Compiler) typedParts(kind arm64.Reg, store bool) {
	c.a.Load(a64B, a64C, c.enc.TypedElems)
	if store {
		c.a.LoadU16(kind, a64C, c.enc.TypedKind)
	} else {
		c.a.LoadU8(kind, a64C, c.enc.TypedKind)
	}
}

// typedIndex is typedElement up to its view, found to have the element key
// names, as amd64's: the index in A, the typed array's address in C. It uses B,
// D and F1.
func (c *a64Compiler) typedIndex(array, key *ssa.Value, havePtr bool, fail a64Guard, again *arm64.Label) {
	stale := c.a.NewLabel()
	var retry arm64.Label
	if havePtr {
		body := c.a.NewLabel()
		if again != nil {
			retry = *again
		} else {
			retry = c.a.NewLabel()
		}
		c.addColdFunc(func() {
			c.a.Bind(retry)
			c.refToPtr(a64C, c.gpr(array, a64C))
			c.a.B(body)
		})
		c.a.Bind(body)
	} else {
		if again != nil {
			retry = *again
		} else {
			retry = c.a.NewLabel()
			c.a.Bind(retry)
		}
		c.refToPtr(a64C, c.gpr(array, a64C))
	}
	c.typedView(a64C, a64B, a64D, stale, fail)
	// The key an integer -- FCMP of NaN is unordered, not equal -- below
	// the length, compared unsigned.
	if i, ok := constIndex(key); ok {
		// A constant index, nothing to check (index's).
		c.movImm(a64A, i)
	} else if key.Type == ssa.Int32 {
		c.a.Sxtw(a64A, c.gpr(key, a64A))
	} else {
		k := c.fpr(key, a64F0)
		c.a.Fcvtzs(a64A, k)
		c.a.Scvtf(a64F1, a64A, true)
		c.a.FCmp(a64F1, k)
		fail.jump(arm64.NE)
	}
	c.a.Load(a64D, a64C, c.enc.TypedLength)
	c.a.Cmp(a64A, a64D, true)
	fail.jump(arm64.HS)
	// As amd64's: out of line, Go makes the view's copy anew, and the code
	// goes back to retry; fail's label is taken as the item is added, the
	// same as when it runs, made by the length check's jump above.
	if c.enc.CallGo != 0 {
		var failLabel arm64.Label
		var hasFail uint8
		if to, ok := fail.label(); ok {
			failLabel, hasFail = to, 1
		}
		c.addCold(a64Cold{kind: a64ColdTypedStaleArray, l0: stale, l1: retry, l2: failLabel, flags: hasFail, i0: int32(c.budget), v: array})
	}
}

// typedView jumps to stale unless the view whose pointer is in view has
// its copy as of the context's epoch, as amd64's. It uses t and u.
func (c *a64Compiler) typedView(view, t, u arm64.Reg, stale arm64.Label, fail a64Guard) {
	c.a.Load(t, a64Ctx, abi.OffTypedEpoch)
	c.a.Load(t, t, 0)
	c.a.Load(u, view, c.enc.TypedEpoch)
	c.a.Cmp(t, u, true)
	if c.enc.CallGo == 0 {
		fail.jump(arm64.NE)
		return
	}
	c.a.BCond(arm64.NE, stale)
}

// typedAt turns the index in A into the address of the element of type
// kind whose view's first element is at B, as amd64's.
func (c *a64Compiler) typedAt(kind int32) {
	c.a.AddLsl(a64A, a64B, a64A, typedShift(kind))
}

// typedCases is amd64's: a case for each element type a site that has met several
// has in line (ssa.TypedKindsOf), the index in A and the typed array's address in
// C, both as they were past them. It uses B and D, a case any scratch register.
func (c *a64Compiler) typedCases(v *ssa.Value, store bool, done arm64.Label, emit func(kind int32)) {
	kinds := ssa.TypedKindsOf(v)
	if kinds == 0 {
		return
	}
	c.typedParts(a64D, store)
	for _, t := range typedKinds {
		if kinds>>t.kind&1 == 0 {
			continue
		}
		next := c.a.NewLabel()
		c.a.CmpImm(a64D, int64(t.kind), false)
		c.a.BCond(arm64.NE, next)
		c.typedAt(t.kind)
		emit(t.kind)
		c.a.B(done)
		c.a.Bind(next)
	}
}

// typedOther is amd64's: the process's routine reads, or where write writes, the element
// of v, of any type, whose index is in A and whose typed array's address in C, the
// double in F0: on to slow where it does not. It uses B, C, D and F1.
func (c *a64Compiler) typedOther(v *ssa.Value, write bool, slow arm64.Label) {
	if c.enc.TypedRead[0] == 0 {
		c.a.B(slow)
		return
	}
	if ssa.TypedHalf(v) {
		c.a.LoadU8(a64B, a64C, c.enc.TypedKind)
		c.a.CmpImm(a64B, abi.ElemFloat16, false)
		c.a.BCond(arm64.EQ, slow)
	}
	cell := typedLearns(v)
	i := 2*b2i(write) + b2i(cell == 0)
	if !c.typedWayUsed[i] {
		c.typedWay[i], c.typedWayUsed[i] = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.AdrJump(a64B, back)
	c.a.Store(a64Ctx, abi.OffGoSite, a64B)
	if cell != 0 {
		c.movImm(a64B, cell)
	}
	c.a.B(c.typedWay[i])
	c.a.Bind(back)
	c.a.BCond(arm64.NE, slow)
}

// elemStore stores any value in an Array's element, as amd64's, firing the
// StickyImmix element barrier if storing a heap Ref. It uses A, B, C, D, F0
// and F1.
func (c *a64Compiler) elemStore(v *ssa.Value) {
	x := v.Args[2]
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	slow, done := c.a.NewLabel(), c.a.NewLabel()
	if c.enc.CallGo == 0 {
		slow = stub
	}
	fail := a64GuardLabel(c, slow)
	typed := c.a.NewLabel()
	fresh := v.Index == ssa.StoreFresh
	// No typed array's, as amd64's (argumentsOf).
	noTyped := fresh || untyped(v)
	if !noTyped {
		c.typedArray(v.Args[0], typed)
	}
	c.indexBounded(v.Args[1], fail)
	found := c.a.NewLabel()
	if fresh {
		c.freshCell(v.Args[0], fail)
	} else {
		c.storeCell(v, slow, found)
	}
	c.a.Bind(found)
	var w arm64.Reg
	if remat(x) && !c.held(x, v) {
		c.materialize(x, a64B)
		w = a64B
	} else {
		w = c.gpr(x, a64B)
	}
	c.a.Store(a64A, 0, w)
	if c.plainStore(x) {
		c.checkPlain(x, w)
	} else {
		// As amd64's.
		c.a.ShiftImm(arm64.Lsr, a64C, w, 48, true)
		c.a.CmpImm(a64C, int64(c.enc.HeapRefPrefix), true)
		c.a.BCond(arm64.NE, done)
		c.refToPtr(a64C, c.gpr(v.Args[0], a64C))
		c.a.LoadU32(a64C, a64C, c.enc.ArrElems)
		c.refToPtr(a64C, a64C)
		c.a.LoadU8(a64C, a64C, c.enc.HeaderFlags-c.enc.ValueArrayHdrSize)
		// The mask in each byte, a pattern the instruction has.
		c.a.AndImm(a64C, a64C, uint64(c.enc.FlagCarded|c.enc.FlagLogged)*0x01010101, false)
		c.a.CmpImm(a64C, int64(c.enc.FlagLogged), false)
		tell := c.a.NewLabel()
		c.a.BCond(arm64.NE, tell)
		c.addCold(a64Cold{kind: a64ColdElemStoreBarrier, l0: tell, l1: done, v: v})
	}
	c.a.Bind(done)
	if !noTyped {
		c.addCold(a64Cold{kind: a64ColdElemStoreTyped, l0: typed, l1: done, l2: slow, v: v})
	}
	if slow == stub {
		return
	}
	c.addCold(a64Cold{kind: a64ColdElemStoreSlow, l0: slow, l1: done, l2: stub, v: v})
}

// typedReadElem is amd64's: the element of type kind at A's address read
// into d, as a double. It uses A.
func (c *a64Compiler) typedReadElem(kind int32, d arm64.FReg) {
	switch kind {
	case abi.ElemInt8:
		c.a.LoadS8(a64A, a64A, 0)
	case abi.ElemUint8, abi.ElemUint8Clamped:
		c.a.LoadU8(a64A, a64A, 0)
	case abi.ElemInt16:
		c.a.LoadS16(a64A, a64A, 0)
	case abi.ElemUint16:
		c.a.LoadU16(a64A, a64A, 0)
	case abi.ElemInt32:
		c.a.LoadS32(a64A, a64A, 0)
	case abi.ElemUint32:
		c.a.LoadU32(a64A, a64A, 0)
	case abi.ElemFloat32:
		c.a.LoadS(d, a64A, 0)
		c.a.FCvtFromSingle(d, d)
		return
	case abi.ElemFloat64:
		c.a.LoadF(d, a64A, 0)
		return
	}
	c.a.Scvtf(d, a64A, true)
}

// typedReadOther is amd64's: past the index and the view (typedIndex), a case in
// line of each type the site has met, then the process's routine, into d and on to
// done; then slow, where Go reads it (ssa.GoTypedRead), exiting to stub if it
// refuses, and learns its type.
func (c *a64Compiler) typedReadOther(v *ssa.Value, done, slow, stub arm64.Label, d arm64.FReg) {
	c.typedCases(v, false, done, func(kind int32) { c.typedReadElem(kind, d) })
	c.typedOther(v, false, slow)
	if c.enc.TypedRead[0] != 0 {
		if d != a64F0 {
			c.a.FMov(d, a64F0)
		}
		c.a.B(done)
	}
	if c.enc.CallGo == 0 {
		return
	}
	c.a.Bind(slow)
	size := int32(unsafe.Sizeof(abi.GoArg{}))
	c.storeGoArgHeld(0, c.gpr(v.Args[0], a64C))
	c.keyBits(v.Args[1])
	c.a.Store(a64Ctx, abi.OffGoArgs+size+c.enc.NumOffset, a64A)
	c.movImm(a64A, uint64(ssa.TypedCellOf(v)))
	c.storeGoArgPtr(2, a64A)
	c.goSaving(uint64(ssa.GoTypedRead), &stub)
	c.a.LoadF(d, a64Ctx, abi.OffGoArgs+c.enc.NumOffset)
	c.a.B(done)
}

// typedRead reads a typed array's element into d, as amd64's: inline
// for the one element type its site met, if hot.
func (c *a64Compiler) typedRead(v *ssa.Value, done arm64.Label, hot, havePtr bool, d arm64.FReg) {
	stub := c.stubLabel(v.State, exitKind(v.Aux))
	slow := stub
	if c.enc.CallGo != 0 {
		slow = c.a.NewLabel()
	}
	if c.enc.TypedEpoch == 0 {
		// An encoding with no typed arrays.
		c.a.B(slow)
		if slow != stub {
			c.a.Bind(slow)
			c.a.B(stub)
		}
		return
	}
	c.typedIndex(v.Args[0], v.Args[1], havePtr, a64GuardLabel(c, slow), nil)
	kind := ssa.TypedKindOf(v)
	if kind < 0 {
		c.typedReadOther(v, done, slow, stub, d)
		return
	}
	other := c.a.NewLabel()
	c.a.LoadU8(a64D, a64C, c.enc.TypedKind)
	c.a.CmpImm(a64D, int64(kind), false)
	c.a.BCond(arm64.NE, other)
	c.a.Load(a64B, a64C, c.enc.TypedElems)
	c.typedAt(kind)
	c.typedReadElem(kind, d)
	if hot {
		// The out-of-line cases read into F0 (runCold).
		c.addCold(a64Cold{kind: a64ColdTypedReadOther, l0: other, l1: done, l2: slow, l3: stub, v: v})
		return
	}
	c.a.B(done)
	c.a.Bind(other)
	c.typedReadOther(v, done, slow, stub, d)
}

// typedWriteElem is amd64's: the double of typedWrite's value -- F2 if
// inF2, else v's value operand -- stored in the element of type kind at
// A's address, converted to the type; an integer element's conversion
// that FCVTZS saturates fails. A Uint8Clamped element is always stored
// here, rounded by FRINTN. It uses B, C and F1.
func (c *a64Compiler) typedWriteElem(v *ssa.Value, kind int32, fail a64Guard, inF2 bool) {
	var x arm64.FReg
	if inF2 {
		x = a64F2
	} else {
		x = c.fpr(v.Args[2], a64F0)
	}
	switch kind {
	case abi.ElemFloat64:
		c.a.StoreF(a64A, 0, x)
	case abi.ElemFloat32:
		c.a.FCvtToSingle(a64F1, x)
		c.a.StoreS(a64A, 0, a64F1)
	case abi.ElemUint8Clamped:
		// Saturated, and rounded half to even: LE after FCMP holds for
		// an unordered pair, NaN's.
		low, high, store := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
		c.a.FMovToF(a64F1, arm64.ZR)
		c.a.FCmp(x, a64F1)
		c.a.BCond(arm64.LE, low)
		c.movImm(a64B, math.Float64bits(255))
		c.a.FMovToF(a64F1, a64B)
		c.a.FCmp(x, a64F1)
		c.a.BCond(arm64.GE, high)
		c.a.FRint(arm64.FRintN, a64F1, x)
		c.a.Fcvtzs(a64B, a64F1)
		c.a.B(store)
		c.a.Bind(low)
		c.movImm(a64B, 0)
		c.a.B(store)
		c.a.Bind(high)
		c.movImm(a64B, 255)
		c.a.Bind(store)
		c.a.Store8(a64A, 0, a64B)
	default:
		// ToInt32's bits: FCVTZS's where |x| < 2**63, NaN's 0 among
		// them; Go's where it saturates.
		c.a.Fcvtzs(a64B, x)
		c.movImm(a64C, math.MaxInt64)
		c.a.Cmp(a64B, a64C, true)
		fail.jump(arm64.EQ)
		c.movImm(a64C, 1<<63)
		c.a.Cmp(a64B, a64C, true)
		fail.jump(arm64.EQ)
		switch kind {
		case abi.ElemInt8, abi.ElemUint8:
			c.a.Store8(a64A, 0, a64B)
		case abi.ElemInt16, abi.ElemUint16:
			c.a.Store16(a64A, 0, a64B)
		default:
			c.a.Store32(a64A, 0, a64B)
		}
	}
}

// typedWriteOther is amd64's: a case in line of each type the site has met
// (typedWriteElem), then the process's routine, then slow, whose Go learns the
// type.
func (c *a64Compiler) typedWriteOther(v *ssa.Value, done, slow arm64.Label, inF2 bool) {
	fail := a64GuardLabel(c, slow)
	c.typedCases(v, true, done, func(kind int32) { c.typedWriteElem(v, kind, fail, inF2) })
	x := a64F2
	if !inF2 {
		x = c.fpr(v.Args[2], a64F0)
	}
	if x != a64F0 {
		c.a.FMov(a64F0, x)
	}
	c.typedOther(v, true, slow)
	if c.enc.TypedWrite[0] != 0 {
		c.a.B(done)
	}
}

// typedWrite stores a number in a typed array's element, as amd64's.
// The value is in F2 if inF2, else where fpr finds v's value operand;
// again is where the store starts again once Go has made the view's copy anew,
// F2 made again there by the caller where inF2.
func (c *a64Compiler) typedWrite(v *ssa.Value, done, slow, again arm64.Label, inF2, hot, havePtr bool) {
	fail := a64GuardLabel(c, slow)
	if c.enc.TypedEpoch == 0 {
		// An encoding with no typed arrays.
		c.a.B(slow)
		return
	}
	c.typedIndex(v.Args[0], v.Args[1], havePtr, fail, &again)
	kind := ssa.TypedKindOf(v)
	if kind < 0 {
		c.typedWriteOther(v, done, slow, inF2)
		return
	}
	other := c.a.NewLabel()
	c.a.LoadU16(a64D, a64C, c.enc.TypedKind)
	c.a.CmpImm(a64D, int64(kind), false)
	c.a.BCond(arm64.NE, other)
	c.a.Load(a64B, a64C, c.enc.TypedElems)
	c.typedAt(kind)
	c.typedWriteElem(v, kind, fail, inF2)
	if hot {
		var flags uint8
		if inF2 {
			flags = 1
		}
		c.addCold(a64Cold{kind: a64ColdTypedWriteOther, l0: other, l1: done, l2: slow, flags: flags, v: v})
		return
	}
	c.a.B(done)
	c.a.Bind(other)
	c.typedWriteOther(v, done, slow, inF2)
}

// stringPropAt leaves the place of the property v, an OpStringProp, found on the
// object at D, as amd64's does.
func (c *a64Compiler) stringPropAt(v *ssa.Value) {
	c.heapObjPropsPtr(a64A, a64D)
	c.pairBase, c.pairAt = a64A, int32(v.Index)*c.enc.ValueSize
	if !c.pairedCell(v) {
		c.a.AddImm(a64A, a64A, int64(c.pairAt), true)
		c.setG(v, a64A)
	}
}

// elementCell turns the index in A into the address of an array's element
// there, in A, failing unless it is within the dense elements and not a
// hole, as amd64's does. It uses B and C.
func (c *a64Compiler) elementCell(array *ssa.Value, guard a64Guard) {
	p := c.gpr(array, a64C)
	c.refToPtr(a64C, p)
	c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
	c.a.Cmp(a64A, a64B, true)
	guard.jump(arm64.HS)
	c.a.LoadU32(a64B, a64C, c.enc.ArrElems)
	c.refToPtr(a64B, a64B)
	c.a.AddLsl(a64A, a64B, a64A, 3)
	c.a.Load(a64B, a64A, 0)
	c.movImm(a64C, c.holeWord())
	c.a.Cmp(a64B, a64C, true)
	guard.jump(arm64.EQ)
}

// elementWord is elementCell that leaves the element's word, in B, and not its
// address.
func (c *a64Compiler) elementWord(array *ssa.Value, guard a64Guard) {
	c.refToPtr(a64C, c.gpr(array, a64C))
	c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
	c.a.Cmp(a64A, a64B, true)
	guard.jump(arm64.HS)
	c.a.LoadU32(a64B, a64C, c.enc.ArrElems)
	c.a.Op(arm64.Add, a64A, a64A, a64B, true)
	c.a.LoadIdx(a64B, a64Cage, a64A, true)
	c.movImm(a64C, c.holeWord())
	c.a.Cmp(a64B, a64C, true)
	guard.jump(arm64.EQ)
}

// storeCell is amd64's: elementCell for elemStore, a hole stored into
// where the array may take it, or a store at its length where it has room
// appended, the cell's address in A at found, a cell it does not find going
// to slow.
func (c *a64Compiler) storeCell(v *ssa.Value, slow, found arm64.Label) {
	array := v.Args[0]
	fail := a64GuardLabel(c, slow)
	// Elements an array literal's arrays share (FlagShared) are written
	// by none of them: Go gives the array a copy of its own first.
	c.refToPtr(a64C, c.gpr(array, a64C))
	c.a.LoadU8(a64B, a64C, c.enc.ObjectFlags)
	c.movImm(a64D, uint64(c.enc.FlagShared))
	c.a.Tst(a64B, a64D, false)
	fail.jump(arm64.NE)
	protos := c.f.ArrayProtos
	if protos[0].Object == 0 {
		c.elementCell(array, fail)
		return
	}
	c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
	c.a.Cmp(a64A, a64B, true)
	end := c.a.NewLabel()
	c.a.BCond(arm64.HS, end)
	c.addCold(a64Cold{kind: a64ColdStoreCellEnd, l0: end, l1: found, l2: slow, v: v})
	c.a.LoadU32(a64B, a64C, c.enc.ArrElems)
	c.refToPtr(a64B, a64B)
	c.a.AddLsl(a64A, a64B, a64A, 3)
	c.a.Load(a64B, a64A, 0)
	c.movImm(a64C, c.holeWord())
	c.a.Cmp(a64B, a64C, true)
	hole := c.a.NewLabel()
	c.a.BCond(arm64.EQ, hole)
	c.addCold(a64Cold{kind: a64ColdStoreCellHole, l0: hole, l1: found, l2: slow, v: v})
}

// freshCell is amd64's: storeCell for a store into an array a loop made
// (ssa.StoreFresh), at its length where it has room, the cell's address in
// A.
func (c *a64Compiler) freshCell(array *ssa.Value, fail a64Guard) {
	c.refToPtr(a64C, c.gpr(array, a64C))
	c.a.LoadU32(a64B, a64C, c.enc.ArrLen)
	c.a.Cmp(a64A, a64B, true)
	fail.jump(arm64.NE)
	c.a.LoadU32(a64B, a64C, c.enc.ArrElems)
	c.a.CmpImm(a64B, 0, false)
	fail.jump(arm64.EQ)
	c.refToPtr(a64B, a64B)
	c.a.LoadU32(a64D, a64B, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
	c.a.Cmp(a64A, a64D, true)
	fail.jump(arm64.HS)
	c.a.LoadU32(a64D, a64C, c.enc.ArrLen) // not the index (amd64's appendCellAt)
	c.a.AddImm(a64D, a64D, 1, true)
	c.a.Store32(a64C, c.enc.ArrLen, a64D)
	c.a.Store32(a64C, c.enc.ArrArrayLen, a64D)
	c.a.Store32(a64B, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, a64D)
	c.a.AddLsl(a64A, a64B, a64A, 3)
}

// numberCell loads the word into B and checks that it is a number.
func (c *a64Compiler) numberCell(guard a64Guard, base arm64.Reg, disp int32) {
	c.a.Load(a64B, base, disp+c.enc.NumOffset)
	c.movImm(a64C, abi.NumberLimit)
	c.a.Cmp(a64B, a64C, true)
	guard.jump(arm64.HS)
}

// guardFor is a guard of v's for code that may keep it: a jump to the stub
// that exits to v's state.
func (c *a64Compiler) guardFor(v *ssa.Value) a64Guard { return a64Guard{c: c, v: v} }

// cursorOf is ssa.OpCursorOf, as amd64's. It uses A, B and C.
func (c *a64Compiler) cursorOf(v *ssa.Value, guard a64Guard) {
	if c.enc.IterState == 0 {
		return
	}
	x := v.Args[0]
	if forInCursor(x, c.enc) {
		return // as amd64's
	}
	w := c.gpr(x, a64A)
	c.heapCmpTag(w, a64C, c.enc.TagObject)
	guard.jump(arm64.NE)
	c.a.AndImm(a64B, w, 0xFFFFFFFF, true)
	c.a.CmpImm(a64B, 0, true)
	guard.jump(arm64.EQ)
	c.refToPtr(a64C, a64B)
	c.a.LoadU8(a64C, a64C, c.enc.ObjectClass)
	c.a.CmpImm(a64C, int64(c.enc.ClassCursor), false)
	guard.jump(arm64.NE)
	c.cursorGuard, c.cursorEnd = v, c.a.Len()
}

// iterClosed is amd64's.
func (c *a64Compiler) iterClosed(v *ssa.Value, guard a64Guard) {
	x, ok := v.Args[0], c.a.NewLabel()
	if c.enc.IterState == 0 {
		c.a.B(c.stubLabel(v.State, exitKind(v.Aux)))
		return
	}
	closed := a64NoLabel
	if v.Index == 1 && c.enc.CallGo != 0 && exitKind(v.Aux) == abi.ExitHost {
		open, stub := c.a.NewLabel(), c.stubLabel(v.State, exitKind(v.Aux))
		closed = c.a.NewLabel()
		c.addCold(a64Cold{kind: a64ColdIterClose, l0: open, l1: closed, l2: stub, v: v})
		guard = a64GuardLabel(c, open)
	}
	fail, _ := guard.label()
	w := c.gpr(x, a64A)
	c.heapCmpTag(w, a64C, c.enc.TagObject)
	guard.jump(arm64.NE)
	c.a.AndImm(a64B, w, 0xFFFFFFFF, true)
	c.a.CmpImm(a64B, 0, true)
	guard.jump(arm64.EQ)
	c.objectPart(a64B, a64B, a64C, c.enc.ClassCursor, c.enc.IterState, guard)
	c.a.LoadU8(a64C, a64B, c.enc.IterDone)
	c.a.Cbnz(a64C, ok, false)
	c.a.LoadU32(a64C, a64B, c.enc.IterArr)
	c.a.CmpImm(a64C, 0, true)
	guard.jump(arm64.EQ)
	if v.Const.Bits == 0 {
		// No cell: a done cursor's alone, which jumps to ok.
		c.a.B(fail)
	} else {
		c.movImm(a64C, v.Const.Bits)
		c.a.Load(a64C, a64C, 0)
		c.a.CmpImm(a64C, 0, true)
		guard.jump(arm64.EQ)
		c.a.LoadU8(a64C, a64C, 0)
		c.a.CmpImm(a64C, 0, false)
		guard.jump(arm64.EQ)
	}
	c.a.Bind(ok)
	c.iterRelease()
	if closed != a64NoLabel {
		c.a.Bind(closed)
	}
}

// a64Guard is where a guard that fails goes: v's exit (guardFor), a label
// (a64GuardLabel), or, the zero value, nowhere, as on amd64.
type a64Guard struct {
	c  *a64Compiler
	v  *ssa.Value
	to arm64.Label
}

// a64GuardLabel is a guard that jumps to l.
func a64GuardLabel(c *a64Compiler, l arm64.Label) a64Guard { return a64Guard{c: c, to: l} }

// label is where the guard jumps, and false for one that never does.
func (g a64Guard) label() (arm64.Label, bool) {
	switch {
	case g.v != nil:
		return g.c.stubLabel(g.v.State, exitKind(g.v.Aux)), true
	case g.c != nil:
		return g.to, true
	}
	return 0, false
}

// jump emits the guard's jump, taken on cond.
func (g a64Guard) jump(cond arm64.Cond) {
	switch {
	case g.v != nil:
		g.c.a.BCond(cond, g.c.stubLabel(g.v.State, exitKind(g.v.Aux)))
	case g.c != nil:
		g.c.a.BCond(cond, g.to)
	}
}

// value emits one value.
func (c *a64Compiler) value(v *ssa.Value, b *ssa.Block) {
	arg := func(i int) *ssa.Value { return v.Args[i] }
	// guard is for the guards emitted here; one passed on, which may be
	// kept for cold code, is made only for the values that pass one
	// (guardFor), not for every value.
	guard := c.guardFor(v)
	switch v.Op {
	case ssa.OpLoadSlot:
		if isFloat(v) {
			// Typed code's raw float64 slot, its word's bits.
			base, disp := c.slotAddr(v.Aux, a64A)
			c.a.LoadF(a64F0, base, disp)
			c.setF(v, a64F0)
			break
		}
		d := c.gdst(v)
		base, disp := c.slotAddr(v.Aux, d)
		c.a.Load(d, base, disp)
		c.setG(v, d)
	case ssa.OpHeapLoad, ssa.OpHeapStore:
		c.heapAccess(v)
	case ssa.OpTableCallee:
		// As amd64's: the entry's address, for the call right after it.
		c.a.MovRR32(a64A, c.gpr(arg(0), a64A))
		c.a.ShiftImm(arm64.Lsl, a64A, a64A, uint8(abi.TableEntryShift), true)
		c.movImm(a64B, v.Const.Bits)
		c.a.Op(arm64.Add, a64A, a64A, a64B, true)
		c.a.Store(a64Ctx, abi.OffCallTable, a64A)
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
		c.a.LoadF(a64F0, c.gpr(arg(0), a64A), c.enc.NumOffset)
		c.setF(v, a64F0)
	case ssa.OpCellNumStore:
		// The cell holds a number throughout: no barrier.
		w := c.gpr(arg(1), a64B)
		c.a.Store(c.gpr(arg(0), a64A), c.enc.NumOffset, w)
	case ssa.OpConst:
		d := c.gdst(v)
		c.movImm(d, c.constWord(v.Const))
		c.setG(v, d)
	case ssa.OpConstCell:
		d := c.gdst(v)
		c.materialize(v, d)
		c.setG(v, d)
	case ssa.OpUpvalueCell:
		// As amd64's: the binding's cell, then where its value is now, a
		// captured local's of the code's own with Aux 1.
		d := c.gdst(v)
		base := c.hvo(abi.LevelUpvalues)
		if v.Aux == 1 {
			base = c.hvo(abi.LevelCells)
		}
		switch v.Aux {
		case 2:
			c.movImm(d, v.Const.Bits)
			c.capturesOf(d, d)
		case 3:
			// Of the function its operand is.
			c.capturesOf(d, c.gpr(arg(0), d))
		default:
			c.a.Load(d, c.kvr(), base)
		}
		c.a.LoadU32(d, d, int32(v.Index)*4)
		c.refToPtr(d, d)
		c.a.LoadU32(d, d, c.enc.HeaderAux32)
		c.refToPtr(d, d)
		c.setG(v, d)
	case ssa.OpConstF64:
		if c.isLazy(v) {
			return
		}
		d := c.fdst(v)
		c.constF64(d, v.Const.Bits)
		c.setF(v, d)
	case ssa.OpUnboxF64:
		r := c.gpr(arg(0), a64B)
		c.movImm(a64A, abi.NumberLimit)
		c.a.Cmp(r, a64A, true)
		guard.jump(arm64.HS)
		d := c.fdst(v)
		c.a.FMovToF(d, r)
		c.setF(v, d)
	case ssa.OpNumberF64:
		// As amd64's: the word of a value proven a number.
		d := c.fdst(v)
		c.a.FMovToF(d, c.gpr(arg(0), a64B))
		c.setF(v, d)
	case ssa.OpOddballF64:
		c.oddball(v, guard)
	case ssa.OpCheckInit:
		r := c.gpr(arg(0), a64B)
		c.movImm(a64A, c.enc.Uninitialized)
		c.a.Cmp(r, a64A, true)
		guard.jump(arm64.EQ)
	case ssa.OpCheckTrue:
		r := c.gpr(arg(0), a64B)
		c.movImm(a64A, c.enc.True)
		c.a.Cmp(r, a64A, true)
		guard.jump(arm64.NE)
	case ssa.OpTruth:
		c.truth(v, c.guardFor(v), nil)
	case ssa.OpArrayOf:
		c.arrayOf(v, c.guardFor(v))
	case ssa.OpIndexedOf:
		c.indexedOf(v, c.guardFor(v))
	case ssa.OpObjectOf:
		if v.Index == ssa.ObjectOfTry {
			// As amd64's: 0 where it is no object.
			zero, done := c.a.NewLabel(), c.a.NewLabel()
			if c.reference(v.Args[0], c.enc.TagObject, a64GuardLabel(c, zero)) {
				c.a.B(done)
			}
			c.a.Bind(zero)
			c.movImm(a64C, 0)
			c.a.Bind(done)
			c.setG(v, a64C)
			break
		}
		if c.useFlags[v.ID]&directReceiver != 0 {
			w := c.gpr(v.Args[0], a64A)
			if !v.Known && c.useFlags[v.ID]&knownTag == 0 {
				c.heapCmpTag(w, a64B, c.enc.TagObject)
				c.guardFor(v).jump(arm64.NE)
			}
			// UXTW takes the reference straight from the tagged word.
			c.refToPtr(a64A, w)
			break
		}
		if c.unread(v) {
			if !v.Known && c.useFlags[v.ID]&knownTag == 0 {
				c.heapCmpTag(c.gpr(v.Args[0], a64A), a64B, c.enc.TagObject)
				c.guardFor(v).jump(arm64.NE)
			}
			break
		}
		d := c.gdst(v)
		if c.objectOf(v, d, c.guardFor(v)) {
			c.setG(v, d)
		}
	case ssa.OpInstanceOf:
		c.instanceOf(v, c.guardFor(v), nil)
	case ssa.OpTypeIs:
		c.typeIs(v, c.guardFor(v), nil)
	case ssa.OpKeyIs:
		c.keyIs(v, nil)
	case ssa.OpAccessorFn:
		// As amd64's: the pair's getter or setter, for the call after it.
		p := c.gpr(arg(0), a64A)
		none, found := c.a.NewLabel(), c.a.NewLabel()
		c.a.Load(a64C, p, c.enc.NumOffset)
		c.heapCmpTag(a64C, a64B, c.enc.TagAccessor)
		c.a.BCond(arm64.NE, none)
		c.refToPtr(a64C, a64C)
		at := c.enc.AccessorGetter
		if v.Index == 1 {
			at = c.enc.AccessorSetter
		}
		c.a.LoadU32(a64C, a64C, at)
		c.a.B(found)
		c.a.Bind(none)
		c.movImm(a64C, 0)
		c.a.Bind(found)
		c.a.Store(c.kvr(), c.hvo(abi.LevelCallCallee), a64C)
	case ssa.OpCall:
		c.call(v, c.guardFor(v))
	case ssa.OpCallCell:
		c.cellAddr(v, c.keepDisp(v.Args[0].Index))
	case ssa.OpKeepRef:
		c.keepRef(v)
	case ssa.OpKeep:
		c.keep(v)
	case ssa.OpBigUnbox:
		c.bigUnbox(v, guard)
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
	case ssa.OpAddI64, ssa.OpSubI64:
		op := arm64.Adds
		if v.Op == ssa.OpSubI64 {
			op = arm64.Subs
		}
		c.a.Op(op, a64A, c.gpr(arg(0), a64A), c.gpr(arg(1), a64B), true)
		// Outside the int64 range: a BigInt on the heap, Go's.
		guard.jump(arm64.VS)
		c.setG(v, a64A)
	case ssa.OpMulI64:
		// The product's high word is its low word's sign unless it is
		// outside the int64 range.
		x, y := c.gpr(arg(0), a64A), c.gpr(arg(1), a64B)
		c.a.Mul(a64C, x, y)
		c.a.Smulh(a64B, x, y)
		c.a.ShiftImm(arm64.Asr, a64A, a64C, 63, true)
		c.a.Cmp(a64B, a64A, true)
		guard.jump(arm64.NE)
		c.setG(v, a64C)
	case ssa.OpCmpI64:
		c.a.Cmp(c.gpr(arg(0), a64A), c.gpr(arg(1), a64B), true)
		c.a.Cset(a64A, a64CmpCond(ir.Operator(v.Aux), arg(0).Type == ssa.Uint64))
		c.setG(v, a64A)
	case ssa.OpCmpI32:
		c.a.Cset(a64A, c.cmpI32(v))
		c.setG(v, a64A)
	case ssa.OpKept:
		c.setG(v, c.gpr(arg(1), a64A))
	case ssa.OpJoinCheck:
		c.joinCheck(v)
	case ssa.OpFrameRoom:
		if v.Key == ssa.FrameRoomLevels {
			// The contexts alone, as amd64's.
			c.depthPast(int64(v.Const.Bits), abi.OffBoundsDepthLimit, a64A, a64B)
			guard.jump(arm64.HS)
			break
		}
		c.a.Load(a64B, a64Ctx, abi.OffStackBase)
		c.a.Op(arm64.Sub, a64A, a64Stack, a64B, true)
		c.a.ShiftImm(arm64.Lsr, a64A, a64A, c.valueShift(), true)
		c.a.AddImm(a64A, a64A, int64(v.Index), true)
		c.a.Load(a64B, a64Ctx, abi.OffStackEnd)
		c.a.Cmp(a64A, a64B, true)
		guard.jump(arm64.HI)
		if v.Key == 1 {
			// Room for homes alone, as amd64's.
			break
		}
		c.depthPast(int64(max(v.Const.Bits, 1)), abi.OffBoundsDepthLimit, a64A, a64B)
		guard.jump(arm64.HS)
	case ssa.OpTailSelf:
		c.tailSelf(v, guard)
	case ssa.OpIterClosed:
		c.iterClosed(v, guard)
	case ssa.OpCursorOf:
		c.cursorOf(v, guard)
	case ssa.OpSameSymbol:
		if c.reference(v.Args[0], c.enc.TagSymbol, guard) {
			c.movImm(a64B, v.Const.Bits)
			c.a.Cmp(a64C, a64B, true)
			guard.jump(arm64.NE)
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
			guard.jump(arm64.HS)
			break
		}
		// As amd64's: deep in a native callee's frame the call of Go made
		// all the same (ssa.TailGo), a frame Go entered leaving.
		leave, ok := guard.label()
		if !ok {
			guard.jump(arm64.HS)
			break
		}
		deep, on := c.a.NewLabel(), c.a.NewLabel()
		c.a.BCond(arm64.HS, deep)
		c.addColdFunc(func() {
			c.a.Bind(deep)
			if !c.reference(v.Args[0], c.enc.TagObject, guard) {
				return
			}
			c.tailGoBuiltin(leave, on, true)
		})
		c.a.Bind(on)
	case ssa.OpSameObject:
		if v.Index == 1 {
			// A typed array of the prototype at Const.Bits, as amd64's.
			p := c.gpr(arg(0), a64A)
			c.refToPtr(a64B, p)
			c.a.LoadU8(a64B, a64B, c.enc.ObjectClass)
			c.a.CmpImm(a64B, int64(c.enc.ClassTypedArray), false)
			guard.jump(arm64.NE)
			c.loadProtoPlain(a64B, p)
			c.movImm(a64C, v.Const.Bits)
			c.a.Cmp(a64B, a64C, true)
			guard.jump(arm64.NE)
			break
		}
		if o := arg(0); c.knownObject(o) {
			if c.methodIs(o.Args[0], v.Const.Bits) {
				break
			}
			c.movImm(a64B, c.enc.TagObject|v.Const.Bits)
			c.a.Cmp(c.gpr(o.Args[0], a64A), a64B, true)
		} else {
			c.movImm(a64B, v.Const.Bits)
			c.a.Cmp(c.gpr(o, a64A), a64B, true)
		}
		guard.jump(arm64.NE)
	case ssa.OpSameCode:
		// As amd64's: byCode's check, as a guard.
		c.codeIs(c.gpr(arg(0), a64C), v.Calls()[0], guard)
		guard.jump(arm64.NE)
	case ssa.OpUnbound:
		// As amd64's.
		c.objectData(a64B, c.gpr(arg(0), a64C), a64C, c.enc.FuncData, guard)
		c.a.LoadU8(a64B, a64B, int32(c.enc.FuncBound))
		c.a.CmpImm(a64B, 0, false)
		guard.jump(arm64.NE)
	case ssa.OpHolderCell:
		if c.isLazy(v) {
			break // the following load supplies the method
		}
		// As amd64's: the chain from the prototype on, then the last one's
		// table.
		c.protoChain(v.Holders().List(), guard, false)
		c.refToPtr(a64A, a64A)
		c.heapObjPropsPtr(a64A, a64A)
		d := c.gdst(v)
		c.a.AddImm(d, a64A, int64(int32(v.Index)*c.enc.ValueSize), true)
		c.setG(v, d)
	case ssa.OpChainCheck:
		var chainBuf [8]ssa.Holder
		c.protoChain(v.Add().ChainInto(chainBuf[:0]), guard, true)
	case ssa.OpProtoIs:
		// As amd64's, as constructGuards checks the prototype.
		p := c.gpr(arg(0), a64A)
		if p != a64A {
			c.a.MovRR(a64A, p)
		}
		known := c.a.NewLabel()
		if id := v.Const.Bits >> 32; id != 0 {
			c.refToPtr(a64D, a64A)
			c.a.LoadU32(a64B, a64D, c.enc.HeaderAux32)
			c.movImm(a64C, id)
			c.a.Cmp(a64B, a64C, false)
			c.a.BCond(arm64.EQ, known)
		}
		c.keyAt(v, guard)
		c.a.Bind(known)
		c.heapObjPropsPtr(a64B, a64D)
		c.a.Load(a64C, a64B, int32(v.Index)*c.enc.ValueSize)
		c.movImm(a64A, c.enc.TagObject|uint64(uint32(v.Const.Bits)))
		c.a.Cmp(a64C, a64A, true)
		guard.jump(arm64.NE)
	case ssa.OpAccessorIs:
		// The cell's accessor pair, and its getter's or its setter's
		// function.
		p := c.gpr(arg(0), a64A)
		c.a.Load(a64C, p, c.enc.NumOffset)
		at := c.enc.AccessorGetter
		if v.Index == 1 {
			at = c.enc.AccessorSetter
		}
		c.heapCmpTag(a64C, a64B, c.enc.TagAccessor)
		guard.jump(arm64.NE)
		c.refToPtr(a64C, a64C)
		c.a.LoadU32(a64C, a64C, at)
		c.movImm(a64B, v.Const.Bits)
		c.a.Cmp(a64C, a64B, true)
		guard.jump(arm64.NE)
	case ssa.OpPropRead:
		base, disp := c.property(v, c.guardFor(v))
		c.numberCell(guard, base, disp)
		d := c.fdst(v)
		c.a.FMovToF(d, a64B)
		c.setF(v, d)
	case ssa.OpPropCell:
		if v.Tries() {
			// As amd64's: none where it finds no property.
			none, found := c.a.NewLabel(), c.a.NewLabel()
			if v.Args[0].Op == ssa.OpObjectOf && v.Args[0].Index == ssa.ObjectOfTry {
				// No object: probe primitive prototype in megamorphic cache, or none.
				if len(v.Args) == 2 && c.enc.RealmProtoStr != 0 && v.Key&(1<<31) == 0 {
					if !c.probeUsed[0] {
						c.probe[0], c.probeUsed[0] = c.a.NewLabel(), true
						c.addCold(a64Cold{kind: a64ColdMegaProbe, i0: 0})
					}
					prim := c.a.NewLabel()
					c.a.Cbz(c.gpr(v.Args[0], a64A), prim, true)
					c.addCold(a64Cold{kind: a64ColdPropPrim, l0: prim, l1: found, l2: none, v: v})
				} else {
					c.a.Cbz(c.gpr(v.Args[0], a64A), none, true)
				}
			}
			c.property(v, a64GuardLabel(c, none))
			c.a.Bind(found)
			c.setG(v, a64A)
			c.addCold(a64Cold{kind: a64ColdPropNone, l0: none, l1: found})
			break
		}
		c.pairBase, c.pairAt = c.property(v, c.guardFor(v))
		if !c.pairedCell(v) {
			c.setG(v, a64A)
		}
	case ssa.OpCellNone:
		c.a.CmpImm(c.gpr(arg(0), a64B), 0, true)
		c.a.Cset(a64A, arm64.EQ)
		c.setG(v, a64A)
	case ssa.OpObjectIs:
		c.movImm(a64B, v.Const.Bits)
		c.a.Cmp(c.gpr(arg(0), a64A), a64B, arg(0).Type != ssa.Tagged)
		c.a.Cset(a64A, arm64.EQ)
		c.setG(v, a64A)
	case ssa.OpTailShallow:
		c.tailLevel(v)
		c.a.Cset(a64A, arm64.LO)
		c.setG(v, a64A)
	case ssa.OpCodeIs:
		miss, done := c.a.NewLabel(), c.a.NewLabel()
		c.codeIs(c.gpr(arg(0), a64C), v.Calls()[0], a64GuardLabel(c, miss))
		c.a.Cset(a64A, arm64.EQ)
		c.a.B(done)
		c.a.Bind(miss)
		c.movImm(a64A, 0)
		c.a.Bind(done)
		c.setG(v, a64A)
	case ssa.OpGlobalCell, ssa.OpBindingCell:
		if v.Op == ssa.OpGlobalCell && v.Epoch != 0 {
			// As amd64's: the count unchanged and the scope's object the
			// one compiled for, the binding at its position; the count
			// compared whole.
			c.a.Load(a64A, a64Ctx, abi.OffGlobalEpoch)
			c.a.Load(a64B, a64A, 0)
			c.a.CmpImm(a64B, int64(v.Epoch-1), true)
			guard.jump(arm64.NE)
			c.movImm(a64A, v.Const.Bits)
			c.a.Load(a64B, a64Ctx, abi.OffGlobal)
			c.a.Cmp(a64A, a64B, true)
			guard.jump(arm64.NE)
			c.refToPtr(a64A, a64A)
			c.heapObjPropsPtr(a64A, a64A)
			d := c.gdst(v)
			c.a.AddImm(d, a64A, int64(int32(v.Index)*c.enc.ValueSize), true)
			c.setG(v, d)
			break
		}
		// As amd64's: unshadowed, then the binding in the scope's object
		// or the one at Const's address.
		if v.Op == ssa.OpGlobalCell || v.Global {
			unshadowed := c.a.NewLabel()
			word := int64(v.Key >> 6)
			c.a.Load(a64B, a64Ctx, abi.OffLexNames)
			c.a.Load(a64A, a64B, 8)
			c.a.CmpImm(a64A, word, true)
			c.a.BCond(arm64.LS, unshadowed)
			c.a.Load(a64B, a64B, 0)
			c.a.Load(a64B, a64B, int32(word*8))
			c.movImm(a64A, numberConst(1<<(v.Key&63)))
			c.a.Tst(a64B, a64A, true)
			guard.jump(arm64.NE)
			c.a.Bind(unshadowed)
		}
		if v.Op == ssa.OpBindingCell {
			c.movImm(a64A, v.Const.Bits)
		} else {
			c.a.Load(a64A, a64Ctx, abi.OffGlobal)
			c.a.Cbz(a64A, c.stubLabel(v.State, exitKind(v.Aux)), true)
		}
		c.keyAt(v, guard)
		c.a.LoadU8(a64B, a64B, int32(v.Index)*c.enc.KeySize+c.enc.PropertyFlags)
		c.movImm(a64C, uint64(c.enc.PropNotData|c.enc.PropUninit))
		c.a.Tst(a64B, a64C, false)
		guard.jump(arm64.NE)
		c.refToPtr(a64A, a64A)
		c.heapObjPropsPtr(a64A, a64A)
		c.a.AddImm(a64A, a64A, int64(int32(v.Index)*c.enc.ValueSize), true)
		c.setG(v, a64A)
	case ssa.OpLexCell:
		// As amd64's: the bindings' object, the binding's key, and out of
		// its temporal dead zone.
		c.a.Load(a64A, a64Ctx, abi.OffGlobalLex)
		c.a.Cbz(a64A, c.stubLabel(v.State, exitKind(v.Aux)), true)
		c.keyAt(v, guard)
		c.refToPtr(a64A, a64A)
		c.heapObjPropsPtr(a64A, a64A)
		c.a.AddImm(a64A, a64A, int64(int32(v.Index)*c.enc.ValueSize), true)
		c.a.Load(a64B, a64A, c.enc.NumOffset)
		c.movImm(a64C, c.enc.Uninitialized)
		c.a.Cmp(a64B, a64C, true)
		guard.jump(arm64.EQ)
		c.setG(v, a64A)
	case ssa.OpStringMethod:
		// As amd64's: where String.prototype has it now, its shape checked.
		c.heapCmpTag(c.gpr(arg(0), a64A), a64B, c.enc.TagString)
		guard.jump(arm64.NE)
		c.a.Load(a64A, a64Ctx, abi.OffStringProto)
		c.a.Cbz(a64A, c.stubLabel(v.State, exitKind(v.Aux)), true)
		c.refToPtr(a64D, a64A)
		c.a.LoadU32(a64B, a64D, c.enc.HeaderAux32)
		c.a.Load(a64C, a64Ctx, abi.OffStringShape)

		c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
		c.a.CmpImm(a64C, 0, false)
		guard.jump(arm64.EQ)
		c.a.Cmp(a64B, a64C, false)
		guard.jump(arm64.NE)
		c.heapObjPropsPtr(a64A, a64D)
		c.a.Load(a64B, a64Ctx, abi.OffCharCodeAtOffset)
		c.a.Op(arm64.Add, a64A, a64A, a64B, true)
		c.setG(v, a64A)
	case ssa.OpStringProp:
		// As amd64's: a string's method where String.prototype has it, its
		// shape the one the code was compiled for; or a BigInt's, a
		// number's or a boolean's; or one a prototype of the kind's has.
		var chain []ssa.Holder
		if h := v.Holders(); h != nil {
			chain = h.List()
		}
		switch w := c.gpr(arg(0), a64A); v.Primitive() {
		case ssa.PrimitiveBigInt:
			ok := c.a.NewLabel()
			c.movImm(a64B, c.enc.ShortBigBase)
			c.a.Cmp(w, a64B, true)
			c.a.BCond(arm64.HS, ok)
			c.heapCmpTag(w, a64B, c.enc.TagHeapBigInt)
			guard.jump(arm64.NE)
			c.a.Bind(ok)
		case ssa.PrimitiveNumber:
			c.movImm(a64B, abi.NumberLimit)
			c.a.Cmp(w, a64B, true)
			guard.jump(arm64.HS)
		case ssa.PrimitiveBoolean:
			yes := c.a.NewLabel()
			c.movImm(a64B, c.enc.True)
			c.a.Cmp(w, a64B, true)
			c.a.BCond(arm64.EQ, yes)
			c.movImm(a64B, c.enc.False)
			c.a.Cmp(w, a64B, true)
			guard.jump(arm64.NE)
			c.a.Bind(yes)
		default:
			c.heapCmpTag(w, a64B, c.enc.TagString)
			guard.jump(arm64.NE)
			if len(chain) == 0 {
				c.a.Load(a64A, a64Ctx, abi.OffStringMethods)
				c.a.Cbz(a64A, c.stubLabel(v.State, exitKind(v.Aux)), true)
			}
		}
		if len(chain) != 0 && c.chainDep(chain[0]) {
			// As amd64's, by the chain's validity cell.
			c.movImm(a64A, uint64(chain[len(chain)-1].Object))
			c.refToPtr(a64D, a64A)
			c.stringPropAt(v)
			break
		}
		if len(chain) != 0 {
			c.protoChain(chain[:len(chain)-1], guard, false)
			c.movImm(a64A, uint64(chain[len(chain)-1].Object))
		}
		c.refToPtr(a64D, a64A)
		c.a.LoadU32(a64B, a64D, c.enc.HeaderAux32)
		if id := c.constShapeID(uintptr(v.Const.Bits)); id != 0 {
			c.a.CmpImm(a64B, int64(id), false)
			guard.jump(arm64.NE)
			c.movImm(a64C, v.Const.Bits)
		} else {
			c.movImm(a64C, v.Const.Bits)
			c.a.LoadU32(a64A, a64C, c.enc.ShapeRecordID)
			c.a.CmpImm(a64A, 0, false)
			guard.jump(arm64.EQ)
			c.a.Cmp(a64B, a64A, false)
			guard.jump(arm64.NE)
		}
		c.a.Load(a64B, a64C, c.enc.ShapeKeys)
		c.a.LoadU32(a64B, a64B, int32(v.Index)*c.enc.KeySize+c.enc.PropertyKey)
		c.a.CmpImm(a64B, int64(v.NameKey()), false)
		guard.jump(arm64.NE)
		c.stringPropAt(v)
	case ssa.OpStringCode:
		c.stringCode(v, c.guardFor(v))
	case ssa.OpStringChar:
		c.stringChar(v, c.guardFor(v))
	case ssa.OpSubstringChar:
		c.substringChar(v)
	case ssa.OpCodeChar:
		c.codeChar(v, c.guardFor(v))
	case ssa.OpCodeCharOr:
		c.codeCharOr(v)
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
		// As amd64's: abi.Context's Loop.
		c.movImm(a64A, numberConst(v.Const.Bits))
		c.a.Store(c.kvr(), c.hvo(abi.LevelLoop), a64A)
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
				c.a.MovRR(d, a64A)
			} else if c.useFlags[cell.ID]&indexedTable != 0 {
				c.a.LoadIdx(d, a64Cage, a64A, true)
			} else {
				c.a.Load(d, c.pairBase, c.pairAt+c.enc.NumOffset)
			}
			c.setG(v, d)
			break
		} else if c.elemWord(cell) {
			c.a.MovRR(d, a64B) // which the guard left
			c.setG(v, d)
			break
		}
		base, off := c.cellWord(arg(0), c.enc.NumOffset, a64A)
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
			c.typedRead(v, done, true, true, a64F0)
			c.a.Bind(done)
			c.addCold(a64Cold{kind: a64ColdElemReadArray, l0: typed, l1: done, v: v})
			c.setF(v, a64F0)
			break
		}
		if !v.Known {
			c.typedArrayPtr(arg(0), typed)
			c.addCold(a64Cold{kind: a64ColdElemReadTyped, l0: typed, l1: done, v: v})
		}
		c.indexBounded(arg(1), c.guardFor(v))
		c.elementRead(arg(0), !v.Known, c.guardFor(v))
		d := c.fdst(v)
		c.a.FMovToF(d, a64B)
		c.setF(v, d)
		c.a.Bind(done)
	case ssa.OpElemCell:
		fail, done := c.guardFor(v), c.a.NewLabel()
		if c.enc.CallGo != 0 && c.enc.UndefinedCell != 0 && v.Index != ssa.ElemPresent {
			// An element it does not find Go says is undefined, where it
			// can (ssa.GoElemCell), but for a loop's (ssa.ElemPresent).
			slow, stub := c.a.NewLabel(), c.stubLabel(v.State, exitKind(v.Aux))
			fail = a64GuardLabel(c, slow)
			c.addCold(a64Cold{kind: a64ColdElemCellSlow, l0: slow, l1: done, l2: stub, v: v})
		}
		c.indexBounded(arg(1), fail)
		if c.elemWord(v) {
			c.elementWord(arg(0), fail)
			c.a.Bind(done)
			break
		}
		c.elementCell(arg(0), fail)
		c.a.Bind(done)
		c.setG(v, a64A)
	case ssa.OpElemStore:
		c.elemStore(v)
	case ssa.OpElemWrite:
		done, typed := c.a.NewLabel(), c.a.NewLabel()
		slow := c.stubLabel(v.State, exitKind(v.Aux))
		if c.enc.CallGo != 0 {
			// Any other store Go makes if it can (ssa.GoElemWrite).
			stub := slow
			slow = c.a.NewLabel()
			c.addCold(a64Cold{kind: a64ColdElemWriteSlow, l0: slow, l1: done, l2: stub, v: v})
		}
		fail := a64GuardLabel(c, slow)
		if ssa.TypedKindOf(v) >= 0 && !untyped(v) {
			// A site that met typed arrays of one element type: theirs
			// inline, an Array's out of line.
			again := c.a.NewLabel()
			c.arrayClass(arg(0), typed)
			c.typedWrite(v, done, slow, again, false, true, true)
			c.addCold(a64Cold{kind: a64ColdElemWriteArray, l0: typed, l1: done, l2: slow, v: v})
			c.a.Bind(done)
			break
		}
		fresh := v.Index == ssa.StoreFresh
		havePtr := !fresh && !untyped(v)
		if havePtr {
			c.addCold(a64Cold{kind: a64ColdElemWriteTyped, l0: typed, l1: done, l2: slow, v: v})
			c.typedArrayPtr(arg(0), typed)
		}
		checked := c.useFlags[v.ID]&readSlot != 0
		if checked && arg(1).Type == ssa.Float64 && arg(1).Op != ssa.OpConstF64 {
			c.a.Fcvtzs(a64A, c.fpr(arg(1), a64F0))
		} else {
			c.indexBounded(arg(1), fail)
		}
		if fresh {
			// The new cell holds a hole: writing the number's word is all,
			// as for an existing numeric element.
			c.freshCell(arg(0), fail)
		} else {
			// Shared elements (FlagShared) are Go's to copy before the store.
			if !havePtr {
				c.refToPtr(a64C, c.gpr(arg(0), a64C))
			}
			c.a.LoadU8(a64B, a64C, c.enc.ObjectFlags)
			c.a.TstImm(a64B, uint64(c.enc.FlagShared), false)
			fail.jump(arm64.NE)
			if checked {
				c.elementAddr()
			} else {
				c.elementPtr(fail)
			}
		}
		if x := arg(2); exactF64(x) {
			c.a.StoreF(a64A, c.enc.NumOffset, c.fpr(x, a64F0))
		} else {
			c.boxF64(c.fpr(x, a64F0), a64B)
			c.a.Store(a64A, c.enc.NumOffset, a64B)
		}
		c.a.Bind(done)
	case ssa.OpBoxF64:
		d := c.gdst(v)
		if x := arg(0); exactF64(x) {
			// As amd64's: an integer's number is no NaN.
			c.a.FMovFromF(d, c.fpr(x, a64F0))
		} else {
			c.boxF64(c.fpr(x, a64F0), d)
		}
		c.setG(v, d)
	case ssa.OpBoxBool:
		c.boxBool(c.gpr(arg(0), a64B), a64A)
		c.setG(v, a64A)
	case ssa.OpAddF64, ssa.OpSubF64, ssa.OpMulF64, ssa.OpDivF64:
		d := c.fdst(v)
		c.a.FArith(a64FOp(v.Op), d, c.fpr(arg(0), a64F0), c.fpr(arg(1), a64F1))
		c.setF(v, d)
	case ssa.OpModF64:
		c.remainder(v, c.guardFor(v))
	case ssa.OpPowF64:
		c.power(v, c.guardFor(v))
	case ssa.OpNegF64:
		d := c.fdst(v)
		c.a.FNeg(d, c.fpr(arg(0), a64F0))
		c.setF(v, d)
	case ssa.OpSqrtF64:
		d := c.fdst(v)
		c.a.FSqrt(d, c.fpr(arg(0), a64F0))
		c.setF(v, d)
	case ssa.OpAbsF64:
		d := c.fdst(v)
		c.a.FAbs(d, c.fpr(arg(0), a64F0))
		c.setF(v, d)
	case ssa.OpFloorF64, ssa.OpCeilF64, ssa.OpTruncF64:
		op := arm64.FRintM
		if v.Op == ssa.OpCeilF64 {
			op = arm64.FRintP
		} else if v.Op == ssa.OpTruncF64 {
			op = arm64.FRintZ
		}
		d := c.fdst(v)
		c.a.FRint(op, d, c.fpr(arg(0), a64F0))
		c.setF(v, d)
	case ssa.OpRoundF64:
		c.round(v)
	case ssa.OpSignF64:
		c.sign(v)
	case ssa.OpFroundF64:
		c.a.FCvtToSingle(a64F0, c.fpr(arg(0), a64F0))
		d := c.fdst(v)
		c.a.FCvtFromSingle(d, a64F0)
		c.setF(v, d)
	case ssa.OpMathCall:
		c.mathCall(v)
	case ssa.OpRandomF64:
		c.random(v)
	case ssa.OpMaxF64, ssa.OpMinF64:
		// FMAX and FMIN are Math.max's and Math.min's, NaN and zeros alike.
		op := arm64.FMax
		if v.Op == ssa.OpMinF64 {
			op = arm64.FMin
		}
		d := c.fdst(v)
		c.a.FArith(op, d, c.fpr(arg(0), a64F0), c.fpr(arg(1), a64F1))
		c.setF(v, d)
	case ssa.OpTruthF64:
		c.a.FMovToF(a64F1, arm64.ZR)
		c.a.FCmp(c.fpr(arg(0), a64F0), a64F1)
		d := c.gdst(v)
		c.a.Cset(d, arm64.NE)
		c.a.Cset(a64C, arm64.VC)
		c.a.Op(arm64.And, d, d, a64C, false)
		c.setG(v, d)
	case ssa.OpCmpF64:
		c.a.FCmp(c.fpr(arg(0), a64F0), c.fpr(arg(1), a64F1))
		d := c.gdst(v)
		c.a.Cset(d, a64Compare(ir.Operator(v.Aux)))
		c.setG(v, d)
	case ssa.OpStrictNullish:
		word := c.enc.Null
		if v.Aux == 1 {
			word = c.enc.Undefined
		}
		w := c.gpr(arg(0), a64B)
		if v.Aux == 2 {
			// Null, or undefined: both compared before the result, which
			// may be the operand's register, is written.
			c.movImm(a64A, c.enc.Undefined)
			c.a.Cmp(w, a64A, true)
			c.a.Cset(a64C, arm64.EQ)
			c.movImm(a64A, word)
			c.a.Cmp(w, a64A, true)
			c.a.Cset(a64A, arm64.EQ)
			d := c.gdst(v)
			c.a.Op(arm64.Orr, d, a64A, a64C, false)
			c.setG(v, d)
			break
		}
		c.movImm(a64A, word)
		c.a.Cmp(w, a64A, true)
		d := c.gdst(v)
		c.a.Cset(d, arm64.EQ)
		c.setG(v, d)
	case ssa.OpLooseNullish:
		c.looseNullish(v, nil)
	case ssa.OpEqTagged, ssa.OpEqWord:
		c.eqTagged(v, c.guardFor(v), nil)
	case ssa.OpNot:
		c.a.CmpImm(c.gpr(arg(0), a64A), 0, false)
		d := c.gdst(v)
		c.a.Cset(d, arm64.EQ)
		c.setG(v, d)
	case ssa.OpToInt32:
		if c.enc.JSCVT {
			d := c.gdst(v)
			c.jsToInt32(v, d, b.LoopHeader)
			c.setG(v, d)
			break
		}
		d := c.gdst(v)
		c.toInt32(v, d)
		c.setG(v, d)
	case ssa.OpAndI32, ssa.OpOrI32, ssa.OpXorI32:
		x, k := arg(0), arg(1)
		if x.Op == ssa.OpConstI32 && k.Op != ssa.OpConstI32 {
			x, k = k, x
		}
		d := c.gdst(v)
		xr := c.gpr(x, a64A)
		if k.Op != ssa.OpConstI32 || !c.a.LogicImm(a64ALU(v.Op), d, xr, k.Const.Bits, false) {
			c.a.Op(a64ALU(v.Op), d, xr, c.gpr(k, a64B), false)
		}
		c.setG(v, d)
	case ssa.OpShlI32, ssa.OpSarI32, ssa.OpShrU32:
		// The W forms take the count modulo 32, as JavaScript does; a
		// constant count is the instruction's.
		d := c.gdst(v)
		if k := arg(1); k.Op == ssa.OpConstI32 {
			c.a.ShiftImm(a64Shift(v.Op), d, c.gpr(arg(0), a64A), uint8(k.Const.Bits&31), false)
		} else {
			c.a.ShiftReg(a64Shift(v.Op), d, c.gpr(arg(0), a64A), c.gpr(k, a64C), false)
		}
		c.setG(v, d)
	case ssa.OpAddI32, ssa.OpSubI32:
		// As amd64's: the low 32 bits, a constant operand the immediate.
		x, k := arg(0), arg(1)
		if x.Op == ssa.OpConstI32 && k.Op != ssa.OpConstI32 && v.Op == ssa.OpAddI32 {
			x, k = k, x
		}
		d := c.gdst(v)
		xr := c.gpr(x, a64A)
		switch {
		case k.Op == ssa.OpConstI32 && v.Op == ssa.OpAddI32:
			c.a.AddImm(d, xr, int64(int32(uint32(k.Const.Bits))), false)
		case k.Op == ssa.OpConstI32:
			c.a.AddImm(d, xr, -int64(int32(uint32(k.Const.Bits))), false)
		case v.Op == ssa.OpAddI32:
			c.a.Op(arm64.Add, d, xr, c.gpr(k, a64B), false)
		default:
			c.a.Op(arm64.Sub, d, xr, c.gpr(k, a64B), false)
		}
		c.setG(v, d)
	case ssa.OpConstI32:
		d := c.gdst(v)
		c.movImm(d, v.Const.Bits)
		c.setG(v, d)
	case ssa.OpAddI32Ov, ssa.OpSubI32Ov:
		// As amd64's: the flags' overflow (V), before the result is
		// written: ADDS or SUBS, B.VS to the guard.
		x, k := arg(0), arg(1)
		if x.Op == ssa.OpConstI32 && k.Op != ssa.OpConstI32 && v.Op == ssa.OpAddI32Ov {
			x, k = k, x
		}
		xr := c.gpr(x, a64A)
		switch {
		case k.Op == ssa.OpConstI32 && v.Op == ssa.OpAddI32Ov:
			c.a.AddsImm(a64A, xr, int64(int32(uint32(k.Const.Bits))), false)
		case k.Op == ssa.OpConstI32:
			c.a.SubsImm(a64A, xr, int64(int32(uint32(k.Const.Bits))), false)
		case v.Op == ssa.OpAddI32Ov:
			c.a.Op(arm64.Adds, a64A, xr, c.gpr(k, a64B), false)
		default:
			c.a.Op(arm64.Subs, a64A, xr, c.gpr(k, a64B), false)
		}
		guard.jump(arm64.VS)
		c.setG(v, a64A)
	case ssa.OpCheckI32:
		// As amd64's: converted, its low 32 bits converted back, the same
		// -- NaN, unordered, is not equal -- and not -0.
		x := c.fpr(arg(0), a64F0)
		c.a.Fcvtzs(a64A, x)
		c.a.Scvtf(a64F1, a64A, false)
		c.a.FCmp(a64F1, x)
		guard.jump(arm64.NE)
		c.a.FMovFromF(a64B, x)
		c.movImm(a64C, 1<<63)
		c.a.Cmp(a64B, a64C, true)
		guard.jump(arm64.EQ)
		c.setG(v, a64A)

	case ssa.OpNotI32:
		c.a.Mvn(a64A, c.gpr(arg(0), a64A), false)
		c.setG(v, a64A)
	case ssa.OpMulI32:
		d := c.gdst(v)
		c.a.MulW(d, c.gpr(arg(0), a64A), c.gpr(arg(1), a64B))
		c.setG(v, d)
	case ssa.OpPrimitive:
		c.primitive(v, c.guardFor(v))
	case ssa.OpClz32:
		d := c.gdst(v)
		c.a.ClzW(d, c.gpr(arg(0), a64A))
		c.setG(v, d)
	case ssa.OpI32ToF64:
		d := c.fdst(v)
		c.a.Scvtf(d, c.gpr(arg(0), a64A), false)
		c.setF(v, d)
	case ssa.OpBoolToI32, ssa.OpBoolToF64:
		// As amd64's: 1 or 0.
		c.a.CmpImm(c.gpr(arg(0), a64A), 0, false)
		c.a.Cset(a64A, arm64.NE)
		if v.Op == ssa.OpBoolToI32 {
			c.setG(v, a64A)
			break
		}
		c.a.Scvtf(a64F0, a64A, false)
		c.setF(v, a64F0)
	case ssa.OpU32ToF64:
		c.a.Ucvtf(a64F0, c.gpr(arg(0), a64A), false)
		c.setF(v, a64F0)
	default:
		panic("value " + v.Op.String())
	}
}

// truth computes JavaScript truthiness for the kinds the slot IR decides it
// for, exiting for the rest.
func (c *a64Compiler) truth(v *ssa.Value, guard a64Guard, to *a64Target) {
	r := c.gpr(v.Args[0], a64B)
	t := c.tests(to, false)
	number, yes, no := c.a.NewLabel(), t.yes, t.no
	c.movImm(a64A, abi.NumberLimit)
	c.a.Cmp(r, a64A, true)
	c.a.BCond(arm64.LO, number)
	for _, w := range [4]struct {
		word uint64
		to   arm64.Label
	}{{c.enc.True, yes}, {c.enc.False, no}, {c.enc.Undefined, no}, {c.enc.Null, no}} {
		c.movImm(a64A, w.word)
		c.a.Cmp(r, a64A, true)
		c.a.BCond(arm64.EQ, w.to)
	}
	// An object is true unless it is [[IsHTMLDDA]], a string unless it is
	// empty, and a symbol, as amd64's are; the uninitialized marker is not
	// decided here.
	notObject := c.a.NewLabel()
	c.heapCmpTag(r, a64A, c.enc.TagObject)
	c.a.BCond(arm64.NE, notObject)
	c.refToPtr(a64C, r)
	c.a.LoadU8(a64A, a64C, c.enc.ObjectFlags)
	c.movImm(a64D, uint64(c.enc.FlagHTMLDDA))
	c.a.Tst(a64A, a64D, false)
	c.a.BCond(arm64.NE, no)
	c.a.B(yes)
	c.a.Bind(notObject)
	// ShortBigInt: truthy unless 0n (bits == ShortBigBase).
	notShortBig := c.a.NewLabel()
	c.movImm(a64A, c.enc.ShortBigBase)
	c.a.Cmp(r, a64A, true)
	c.a.BCond(arm64.LO, notShortBig)
	c.a.BCond(arm64.EQ, no)
	c.a.B(yes)
	c.a.Bind(notShortBig)
	// HeapBigInt is always outside 50-bit range so never 0n -> always truthy.
	c.heapCmpTag(r, a64A, c.enc.TagHeapBigInt)
	c.a.BCond(arm64.EQ, yes)
	// Symbol is always truthy.
	c.heapCmpTag(r, a64A, c.enc.TagSymbol)
	c.a.BCond(arm64.EQ, yes)
	// String: truthy iff Length != 0.
	c.heapCmpTag(r, a64A, c.enc.TagString)
	guard.jump(arm64.NE)
	c.refToPtr(a64C, r)
	c.a.LoadU32(a64A, a64C, c.enc.StrLength)
	c.a.Cbnz(a64A, yes, false)
	c.a.B(no)
	c.a.Bind(number)
	// A number is true unless zero or NaN: not equal to zero, and ordered.
	c.a.FMovToF(a64F0, r)
	c.a.FMovToF(a64F1, arm64.ZR)
	c.a.FCmp(a64F0, a64F1)
	if to != nil {
		// Below zero or above it: neither holds when unordered.
		if t.fall == t.yes {
			c.a.BCond(arm64.EQ, t.no)
			c.a.BCond(arm64.VS, t.no)
		} else {
			c.a.BCond(arm64.MI, t.yes)
			c.jumpIf(t, arm64.GT)
		}
		return
	}
	done := c.a.NewLabel()
	c.a.Cset(a64A, arm64.NE)
	c.a.Cset(a64C, arm64.VC)
	c.a.Op(arm64.And, a64A, a64A, a64C, false)
	c.a.B(done)
	c.a.Bind(yes)
	c.movImm(a64A, 1)
	c.a.B(done)
	c.a.Bind(no)
	c.movImm(a64A, 0)
	c.a.Bind(done)
	c.setG(v, a64A)
}

// toInt32 is ToUint32's bits. FCVTZS is exact for |x| < 2**63 and gives 0
// for NaN, as ToUint32 does; it saturates past that, to 2**63-1 or -2**63,
// which a cold path redoes from the exponent and significand, as amd64's
// does.
func (c *a64Compiler) toInt32(v *ssa.Value, dst arm64.Reg) {
	xv := v.Args[0]
	if v.Aux == ssa.ToInt32Exact {
		// As amd64's: an int32's number, truncated.
		c.a.Fcvtzs(a64A, c.fpr(xv, a64F0))
		c.a.MovRR32(dst, a64A)
		return
	}
	slow, back := c.a.NewLabel(), c.a.NewLabel()
	x := c.fpr(xv, a64F0)
	c.a.Fcvtzs(a64A, x)
	// FCVTZS saturates. Only the two endpoints wrap into the two
	// smallest signed integers on adding one, so subtracting two
	// overflows for exactly those results.
	c.a.AddImm(a64B, a64A, 1, true)
	c.a.CmpImm(a64B, 2, true)
	c.a.BCond(arm64.VS, slow)
	c.a.Bind(back)
	c.a.MovRR32(dst, a64A)
	c.addCold(a64Cold{kind: a64ColdToInt32, l0: slow, l1: back, v: xv})
}

// a64FOp, a64ALU and a64Shift are the instructions for SSA's arithmetic,
// bitwise and shift operations.
func a64FOp(op ssa.Op) arm64.FOp {
	switch op {
	case ssa.OpAddF64:
		return arm64.FAdd
	case ssa.OpSubF64:
		return arm64.FSub
	case ssa.OpMulF64:
		return arm64.FMul
	}
	return arm64.FDiv
}

func a64ALU(op ssa.Op) arm64.ALU {
	switch op {
	case ssa.OpAndI32:
		return arm64.And
	case ssa.OpOrI32:
		return arm64.Orr
	}
	return arm64.Eor
}

func a64Shift(op ssa.Op) arm64.Shift {
	switch op {
	case ssa.OpShlI32:
		return arm64.Lsl
	case ssa.OpSarI32:
		return arm64.Asr
	}
	return arm64.Lsr
}

// heapAccess is amd64's heapAccess: typed code's heap load or store.
func (c *a64Compiler) heapAccess(v *ssa.Value) {
	kind := v.Aux
	size := abi.ElemSize(kind)
	float := kind == abi.ElemFloat32 || kind == abi.ElemFloat64
	out, done := c.a.NewLabel(), c.a.NewLabel()
	c.a.Sxtw(a64A, c.gpr(v.Args[0], a64A))
	if size > 1 {
		c.a.AndImm(a64A, a64A, uint64(int64(-size)), true)
	}
	n := len(v.Args)
	c.a.Cmp(a64A, c.gpr(v.Args[n-1], a64B), true)
	c.a.BCond(arm64.HS, out)
	c.a.Op(arm64.Add, a64A, a64A, c.gpr(v.Args[n-2], a64B), true)
	if v.Op == ssa.OpHeapStore {
		if float {
			x := c.fpr(v.Args[1], a64F0)
			if kind == abi.ElemFloat64 {
				c.a.StoreF(a64A, 0, x)
			} else {
				c.a.FCvtToSingle(a64F1, x)
				c.a.StoreS(a64A, 0, a64F1)
			}
		} else {
			x := c.gpr(v.Args[1], a64B)
			switch size {
			case 1:
				c.a.Store8(a64A, 0, x)
			case 2:
				c.a.Store16(a64A, 0, x)
			default:
				c.a.Store32(a64A, 0, x)
			}
		}
		c.a.Bind(out)
		c.a.Bind(done)
		return
	}
	switch kind {
	case abi.ElemInt8:
		c.a.LoadS8(a64A, a64A, 0)
	case abi.ElemUint8:
		c.a.LoadU8(a64A, a64A, 0)
	case abi.ElemInt16:
		c.a.LoadS16(a64A, a64A, 0)
	case abi.ElemUint16:
		c.a.LoadU16(a64A, a64A, 0)
	case abi.ElemFloat32:
		c.a.LoadS(a64F0, a64A, 0)
		c.a.FCvtFromSingle(a64F0, a64F0)
	case abi.ElemFloat64:
		c.a.LoadF(a64F0, a64A, 0)
	default:
		c.a.LoadS32(a64A, a64A, 0)
	}
	c.a.B(done)
	c.a.Bind(out)
	if float {
		c.movImm(a64A, math.Float64bits(math.NaN()))
		c.a.FMovToF(a64F0, a64A)
	} else {
		c.movImm(a64A, 0)
	}
	c.a.Bind(done)
	if float {
		c.setF(v, a64F0)
	} else {
		c.setG(v, a64A)
	}
}

// divide32 is amd64's divide32: the operands widened to 64 bits, sign- or
// zero-extended, so that MinInt32 / -1 is 2^31, whose low half is
// MinInt32, and MinInt32 % -1 0; SDIV and UDIV fault at nothing and give
// 0 for a zero divisor, and a remainder of one is 0 too, not MSUB's x.
func (c *a64Compiler) divide32(v *ssa.Value) {
	signed := v.Op == ssa.OpDivI32 || v.Op == ssa.OpRemI32
	rem := v.Op == ssa.OpRemI32 || v.Op == ssa.OpRemU32
	if !signed && v.Args[1].Op == ssa.OpConstI32 {
		d := uint32(v.Args[1].Const.Bits)
		switch {
		case d == 0:
			c.movImm(a64A, 0)
			c.setG(v, a64A)
			return
		case d == 1:
			if rem {
				c.movImm(a64A, 0)
			} else {
				c.a.MovRR32(a64A, c.gpr(v.Args[0], a64A))
			}
			c.setG(v, a64A)
			return
		case d&(d-1) == 0:
			x := c.gpr(v.Args[0], a64C)
			if rem {
				if !c.a.LogicImm(arm64.And, a64A, x, uint64(d-1), false) {
					c.movImm(a64B, uint64(d-1))
					c.a.Op(arm64.And, a64A, x, a64B, false)
				}
			} else {
				c.a.ShiftImm(arm64.Lsr, a64A, x, uint8(bits.TrailingZeros32(d)), false)
			}
			c.setG(v, a64A)
			return
		default:
			if m, sh, ok := u32DivMagic(d); ok {
				x := c.gpr(v.Args[0], a64C)
				c.a.MovRR32(a64C, x)
				c.movImm(a64B, numberConst(m))
				c.a.Mul(a64A, a64C, a64B)
				c.a.ShiftImm(arm64.Lsr, a64A, a64A, sh, true)
				if rem {
					c.movImm(a64B, uint64(d))
					c.a.MsubW(a64A, a64A, a64B, a64C)
				}
				c.setG(v, a64A)
				return
			}
		}
	}
	x, y := c.gpr(v.Args[0], a64C), c.gpr(v.Args[1], a64B)
	if signed {
		c.a.Sxtw(a64C, x)
		c.a.Sxtw(a64B, y)
		c.a.Sdiv(a64A, a64C, a64B)
	} else {
		c.a.MovRR32(a64C, x)
		c.a.MovRR32(a64B, y)
		c.a.Udiv(a64A, a64C, a64B)
	}
	if rem {
		done := c.a.NewLabel()
		c.a.Cbz(a64B, done, true)
		c.a.Msub(a64A, a64A, a64B, a64C)
		c.a.Bind(done)
	}
	c.setG(v, a64A)
}

// frameRecord is amd64's: the 32-byte engine-heap frame record below window w:
// -32 return addr, -24 closure (written by headerAt), -16 call word, -8 caller
// window.
func (c *a64Compiler) frameRecord(w, ret, call, win arm64.Reg) {
	c.a.Store(w, -32, ret)
	c.a.Store(w, -16, call)
	c.a.Store(w, -8, win)
}

// storeSaves is amd64's: what native call v saves of its registers, stored to
// its slots.
func (c *a64Compiler) storeSaves(v *ssa.Value) {
	for saves := c.savesOf(v); len(saves) != 0; saves = saves[1:] {
		sv := saves[0]
		if c.savePair(saves) {
			c.a.StorePair(a64Stack, c.spillDisp(sv.slot), arm64.Reg(sv.reg), arm64.Reg(saves[1].reg))
			c.storedSlots(sv.slot, 2)
			saves = saves[1:]
			continue
		}
		switch {
		case sv.frame != 0:
		case sv.float:
			c.spillStoreF(sv.slot, arm64.FReg(sv.reg))
		case sv.wide:
			c.spillStoreWide(sv.slot, arm64.Reg(sv.reg))
		default:
			c.spillStore(sv.slot, arm64.Reg(sv.reg))
		}
	}
}

// frameCallOut is amd64's: a call made from inlined frames stores its saves
// and writes its state's records and address before its call of Go.
func (c *a64Compiler) frameCallOut(v *ssa.Value) {
	for _, fc := range c.cs.frameCalls {
		if fc.v == v {
			c.goFrames = fc.st
			if fc.late {
				return
			}
			c.storeSaves(v)
			c.callRecords(v, fc.recs)
			c.movImm(a64A, uint64(uintptr(unsafe.Pointer(fc.st))))
			c.a.Store(a64Ctx, abi.OffCallState, a64A)
			return
		}
	}
}
