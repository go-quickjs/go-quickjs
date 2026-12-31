package mir

import (
	"runtime"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/arena"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A Workspace is the memory a runtime's compiles share, as ssa.Workspace is
// for building: a compile in one (CompileIn) takes its analysis and
// allocation tables from the workspace's arenas, and Rewind takes them all
// back at once, keeping the chunks. The Code's Entries are its own; its
// Bytes hold until the workspace's next compile, and its Locations, for
// tests, may not be asked for after the Rewind.
type Workspace struct {
	bools       arena.Arena[bool]
	bytes       arena.Arena[byte] // findLazy's flags (core's bytes)
	ints        arena.Arena[int]
	intSlices   arena.Arena[[]int]
	int32s      arena.Arena[int32]
	words       arena.Arena[uint64]
	sets        arena.Arena[valueSet]
	values      arena.Arena[*ssa.Value]
	blocks      arena.Arena[*ssa.Block]
	intervals   arena.Arena[interval]
	recs        arena.Arena[useRec]
	gms         arena.Arena[gmember]
	regEdges    arena.Arena[registerEdge]
	ivRefs      arena.Arena[*interval]
	locs        arena.Arena[loc]
	saved       arena.Arena[saved]
	exitNodes   arena.Arena[exitNodeInfo]
	asks        arena.Arena[stateAsk]
	rehomePlans arena.Arena[rehomePlan] // findRehomes' plans
	liveOps     arena.Arena[ir.LiveOp]
	liveSets    arena.Arena[ir.LiveSet]
	rangeRefs   arena.Arena[rangeRef]
	keepIvs     arena.Arena[keepIv]
	// rangesBuf is the live ranges of the values with holes
	// (buildLiveRanges), kept from compile to compile, and rangesUsed
	// how many of them the last compile used.
	rangesBuf  []liveRange
	rangesUsed int
	holeSegs   [64][8]liveRange
	slotWalk   ssa.SlotWalk
	// live is the builder of allocate's block liveness's sets
	// (blockLiveness).
	live ir.LiveBuilder
	// laterUses is allocate's list of the states a block's uses meet,
	// and slotNodes its deduplicated leaf nodes for leaf-only blocks.
	laterUses []laterUse
	slotNodes []*ssa.SlotNode
	sched     schedule
	// core is the compile's analysis, here for the size of it, and calls
	// the lists its calls' states are built from.
	core      core
	calls     callScratch
	callShare callShare
	// xuses is allocate's list of uses in other blocks, kept from compile
	// to compile, and gpool its room for the phis' groups' members; of
	// each, what the last compile used.
	xuses                []xuse
	states               []*ssa.FrameState
	kv                   []*ssa.Value
	gpool                []uint64
	xusesUsed, gpoolUsed int
	// need is the most the compiles that ended in the cycle cycle used
	// of the scratch tables (scratchUsed), and needBefore the most of
	// those of the cycle before: the tables keep what those needed, as
	// the arenas keep theirs (arena's RewindAt).
	need, needBefore int
	cycle            uint64
	ready            bool
	// encp is the copy of the encoding the last compile's code keeps
	// (core's encoding), which the next compile's shares where its
	// encoding is the same. It outlives the compiles, kept by their codes,
	// and nothing writes it once made, so the codes may read it from any
	// goroutine.
	encp *abi.Encoding
	// What a compile's exit descriptions share (abi.ExitFrame) is built
	// here, then copied out once at its length (core's finishExits).
	exitWords      map[uint64]int32
	exitHeadBuf    []int32
	exitNextBuf    []int32
	exitInlHeadBuf []int32
	exitInlRunsBuf []exitInlRun
	exitSlotsBuf   []abi.ExitSlot
	exitTreeBuf    []uint32
	exitKidsBuf    []uint32
	exitWordsBuf   []uint64
	// exitInlinesBuf is the frame's inlined callees' (abi.ExitFrame's
	// Inlines).
	exitInlinesBuf []abi.ExitInline
	// goCallsBuf, callsBuf and cellsBuf are where a compile lists its
	// calls' of Go states, its native calls' states and its validity
	// cells (core's goCalls, calls, cells), which finishExits copies out
	// for the code and gives back emptied; none may reach the code. What
	// a compile that did not finish left in them RewindAt clears.
	goCallsBuf []*abi.GoCallState
	callsBuf   []*abi.CallState
	cellsBuf   []uintptr
	toldBuf    []*ssa.Value
	// findRehomes' tables: rehomesBuf its plans by block ID (core's
	// rehomes), cleared at RewindAt; rehomePinned the
	// list of the header being looked at, which its
	// plan copies; rehomeStack rehomeFollow's search's stack; and
	// rehomeSlots pollState's list of the slots, which the poll's state
	// copies. None of them reaches the code.
	rehomesBuf   []*rehomePlan
	rehomePinned []int32
	rehomeStack  []*ssa.Value
	rehomeSlots  []abi.ExitSlot
	// Each code generator's assembler and tables, including arm64's
	// buffer for encoding its instruction words as little-endian bytes:
	// its budget stubs' maps (compiler's budgetStubs, budgetReal), made at
	// the first one needed and kept empty, and its cold items (compiler's
	// coldItems), given back cleared when a compile ends, so that they keep
	// none of its values alive.
	amd64 struct {
		c           compiler
		a           amd64.Asm
		labels      []amd64.Label
		stubs       map[stubKey]amd64.Label
		budgetStubs map[budgetStub]amd64.Label
		budgetReal  map[amd64.Label]amd64.Label
		stubFor     []stub
		cold        []coldEntry
		coldItems   []amd64Cold
		coldBudget  []int
		pool        []poolConst
		poolTab     []int32
		goFails     []goFail
		exits       []*abi.ExitDescriptor
		conts       []amd64Cont
		// The C2 check's tables (compiler's c2Bad, c2Binds, c2Leaves,
		// c2Line, c2Tags, c2Rts, c2StubAt), and the exits' wrappers (c2Wraps,
		// c2WrapAt).
		c2Bad    []bool
		c2Binds  []amd64.Label
		c2Leaves []int32
		c2Jumps  []amd64.Jump
		c2Line   []c2Mark
		c2StubAt []c2StubOf
		c2Rts    []c2Rt
		c2Wraps  []c2Wrap
		c2WrapAt []c2WrapPos
		c2Tags   []int32
		// c2Wants and c2CatchWants, by goFails and goCatches (compiler's).
		c2Wants, c2CatchWants []int32
	}
	arm64 struct {
		c           a64Compiler
		a           arm64.Asm
		code        []byte
		labels      []arm64.Label
		stubs       map[stubKey]arm64.Label
		budgetStubs map[budgetStub]arm64.Label
		budgetReal  map[arm64.Label]arm64.Label
		stubFor     []a64Stub
		cold        []coldEntry
		coldItems   []a64Cold
		coldBudget  []int
		goFails     []a64GoFail
		exits       []*abi.ExitDescriptor
		conts       []a64Cont
		// amd64's C2 tables, and the assembler's branches (c2Jumps).
		c2Bad                 []bool
		c2Binds               []arm64.Label
		c2Leaves              []int32
		c2Jumps               []arm64.Jump
		c2Line                []c2Mark
		c2StubAt              []c2StubOf
		c2Rts                 []a64C2Rt
		c2Wraps               []a64C2Wrap
		c2WrapAt              []a64C2WrapPos
		c2Tags                []int32
		c2Wants, c2CatchWants []int32
	}
	// findBudgets' tables, kept from compile to compile: innerLoops'
	// searches' stack and path, the blocks of the components with a header
	// in them and where each one's are, the edges into them, the loops
	// found and the values their registers are given.
	budgetStack []*ssa.Block
	budgetPath  []loopFrame
	budgetBody  []*ssa.Block
	budgetComps []loopComp
	budgetOuts  []loopEdge
	budgets     []budget
	budgetVals  []ssa.Value
	c2s         []c2Loop
	// chains is turnChain's memo, kept with its stamps from compile to
	// compile, never cleared: a compile of a large function with a small
	// loop had cleared two words of every value for it.
	chains chainTables
}

// callScratch is what the states of a compile's calls are built with: the
// records of one call as callState sorts them, and all of them so far
// (core's finishCalls).
type callScratch struct {
	// Calls made from inlined frames whose fallback writes their
	// state and records again before calling Go (frameCallOut).
	frameCalls                 []frameCall
	refs, rest, out            []callRecord
	refRecs, restRecs, records []abi.CallRecord
	goArgs                     []abi.GoCallArg
	callees                    []uintptr
	// ranges are where each call's records are in records and out
	// (decideRecords): out holds those the calls write themselves.
	ranges []recRange
	// shared is the last stateRecords' node of the frame's CallTree, and
	// sharedBuf the nodes it is of.
	shared    uint32
	sharedBuf []uint32
	maps      mapTable
}

// clearFuncs empties fs, dropping the closures it held, for reuse.
func clearFuncs(fs []coldEntry) []coldEntry {
	clear(fs)
	return fs[:0]
}

// init has the workspace's arenas keep the big tables a compile makes.
func (w *Workspace) init() {
	if w.ready {
		return
	}
	w.ready = true
	w.bools.KeepBig()
	w.bytes.KeepBig()
	w.ints.KeepBig()
	w.intSlices.KeepBig()
	w.int32s.KeepBig()
	w.words.KeepBig()
	w.sets.KeepBig()
	w.values.KeepBig()
	w.blocks.KeepBig()
	w.intervals.KeepBig()
	w.recs.KeepBig()
	w.gms.KeepBig()
	w.regEdges.KeepBig()
	w.ivRefs.KeepBig()
	w.locs.KeepBig()
	w.saved.KeepBig()
	w.exitNodes.KeepBig()
	w.asks.KeepBig()
	w.rehomePlans.KeepBig()
	w.liveOps.KeepBig()
	w.liveSets.KeepBig()
	w.rangeRefs.KeepBig()
	w.keepIvs.KeepBig()
}

// Bytes is the memory the workspace keeps between compiles: its arenas'
// chunks, its move schedule's tables and its code generators' assemblers
// and tables.
func (w *Workspace) Bytes() int {
	n := w.bools.Bytes() + w.bytes.Bytes() + w.ints.Bytes() + w.intSlices.Bytes() + w.int32s.Bytes() + w.words.Bytes() + w.sets.Bytes() + w.values.Bytes() + w.blocks.Bytes() +
		w.intervals.Bytes() + w.recs.Bytes() + w.gms.Bytes() + w.regEdges.Bytes() + w.ivRefs.Bytes() + w.locs.Bytes() + w.saved.Bytes() + w.exitNodes.Bytes() + w.asks.Bytes() +
		w.rehomePlans.Bytes() + w.liveOps.Bytes() + w.liveSets.Bytes() + w.rangeRefs.Bytes() + w.keepIvs.Bytes() + capBytes(w.rangesBuf) + int(unsafe.Sizeof(w.holeSegs)) + w.live.Bytes()
	n += capBytes(w.calls.frameCalls) + capBytes(w.calls.refs) + capBytes(w.calls.rest) + capBytes(w.calls.out) + capBytes(w.calls.refRecs) + capBytes(w.calls.restRecs) + capBytes(w.calls.records) + capBytes(w.calls.goArgs) + capBytes(w.calls.callees) + capBytes(w.calls.ranges)
	n += capBytes(w.sched.moves) + capBytes(w.sched.steps) + capBytes(w.sched.readers) + capBytes(w.sched.writers) + capBytes(w.sched.reading) + capBytes(w.sched.ahead) + capBytes(w.sched.behind) + capBytes(w.xuses) + capBytes(w.states) + capBytes(w.kv) + capBytes(w.gpool)
	n += w.amd64.a.Bytes() + capBytes(w.amd64.labels) + capBytes(w.amd64.stubFor) + capBytes(w.amd64.cold) + capBytes(w.amd64.coldItems) + capBytes(w.amd64.pool) + capBytes(w.amd64.poolTab)
	n += w.arm64.a.Bytes() + capBytes(w.arm64.code) + capBytes(w.arm64.labels) + capBytes(w.arm64.stubFor) + capBytes(w.arm64.cold) + capBytes(w.arm64.coldItems)
	n += capBytes(w.arm64.goFails) + capBytes(w.amd64.goFails) + capBytes(w.amd64.exits) + capBytes(w.arm64.exits) + capBytes(w.amd64.conts) + capBytes(w.arm64.conts)
	// A map's entries, as their keys and values, at least.
	n += (len(w.amd64.stubs) + len(w.arm64.stubs)) * int(unsafe.Sizeof(stubKey{})+unsafe.Sizeof(amd64.Label(0)))
	n += len(w.exitWords) * 12
	n += capBytes(w.exitSlotsBuf) + capBytes(w.exitTreeBuf) + capBytes(w.exitKidsBuf) + capBytes(w.exitWordsBuf) + capBytes(w.exitHeadBuf) + capBytes(w.exitNextBuf) + capBytes(w.exitInlHeadBuf) + capBytes(w.exitInlRunsBuf) + capBytes(w.exitInlinesBuf)
	n += capBytes(w.goCallsBuf) + capBytes(w.callsBuf) + capBytes(w.cellsBuf) + capBytes(w.toldBuf) + capBytes(w.rehomesBuf) + capBytes(w.rehomePinned) + capBytes(w.rehomeStack) + capBytes(w.rehomeSlots) + capBytes(w.slotNodes)
	n += w.callShare.bytes() + w.calls.maps.bytes()
	return n
}

// capBytes is the memory s's backing array holds.
func capBytes[T any](s []T) int {
	var t T
	return cap(s) * int(unsafe.Sizeof(t))
}

// Rewind takes back everything a compile in the workspace used: RewindAt
// in the cycle of the last compile.
func (w *Workspace) Rewind() { w.RewindAt(w.cycle) }

// RewindAt takes back everything a compile in the workspace used, which
// ended in cycle cycle, which the caller counts (jit's Workspace's
// rewind): the arenas and the scratch tables keep what the compiles of
// this cycle and the one before needed.
func (w *Workspace) RewindAt(cycle uint64) {
	w.bools.RewindAt(cycle)
	w.bytes.RewindAt(cycle)
	w.ints.RewindAt(cycle)
	w.intSlices.RewindAt(cycle)
	w.int32s.RewindAt(cycle)
	w.words.RewindAt(cycle)
	w.sets.RewindAt(cycle)
	w.values.RewindAt(cycle)
	w.blocks.RewindAt(cycle)
	w.intervals.RewindAt(cycle)
	w.recs.RewindAt(cycle)
	w.gms.RewindAt(cycle)
	w.regEdges.RewindAt(cycle)
	w.ivRefs.RewindAt(cycle)
	w.locs.RewindAt(cycle)
	w.saved.RewindAt(cycle)
	w.exitNodes.RewindAt(cycle)
	w.asks.RewindAt(cycle)
	w.rehomePlans.RewindAt(cycle)
	w.liveOps.RewindAt(cycle)
	w.liveSets.RewindAt(cycle)
	w.rangeRefs.RewindAt(cycle)
	w.keepIvs.RewindAt(cycle)
	w.rangesBuf = w.rangesBuf[:0]
	// The last compile's loop headers' plans, which were in the arenas.
	clear(w.rehomesBuf)
	w.rehomesBuf = w.rehomesBuf[:0]
	clear(w.slotNodes[:cap(w.slotNodes)])
	w.slotNodes = w.slotNodes[:0]
	// What a compile that did not finish (a refusal, a recovered panic)
	// left of its calls' states, which finishExits clears for one that
	// did: let go of, so that the workspace keeps none of its states,
	// descriptors and frames alive.
	clear(w.goCallsBuf[:cap(w.goCallsBuf)])
	w.goCallsBuf = w.goCallsBuf[:0]
	clear(w.callsBuf[:cap(w.callsBuf)])
	w.callsBuf = w.callsBuf[:0]
	clear(w.calls.frameCalls[:cap(w.calls.frameCalls)])
	w.calls.frameCalls = w.calls.frameCalls[:0]
	w.callShare.release()
	w.calls.maps.release()
	if c := w.core.told; cap(c) > cap(w.toldBuf) {
		w.toldBuf = c[:0]
	}
	clear(w.toldBuf[:cap(w.toldBuf)])
	w.toldBuf = w.toldBuf[:0]
	w.core, w.amd64.c, w.arm64.c = core{}, compiler{}, a64Compiler{}
	// The scratch tables -- the move schedule's, the uses', the groups',
	// the exit descriptions' and the assemblers' -- go once they hold more
	// than twice what any of the compiles of this cycle and the one before
	// used of them, as the arenas keep what those compiles used: a compile
	// bigger than they grew them. (Compared with what the arenas keep,
	// they went with every compile whose tables had grown as the arenas'
	// shrank; with what the last sixteen compiles used, with every big
	// compile sixteen after the last as big.)
	if cycle != w.cycle {
		w.needBefore = 0
		if cycle == w.cycle+1 {
			w.needBefore = w.need
		}
		w.need, w.cycle = 0, cycle
	}
	w.need = max(w.need, w.scratchUsed())
	w.rangesUsed = 0
	if w.Bytes()-w.arenaBytes() > 2*max(w.need, w.needBefore) {
		w.sched, w.xuses, w.states, w.kv, w.gpool, w.xusesUsed, w.gpoolUsed = schedule{}, nil, nil, nil, nil, 0, 0
		w.calls, w.callShare = callScratch{}, callShare{}
		w.live = ir.LiveBuilder{}
		w.exitWords = nil
		w.exitSlotsBuf, w.exitTreeBuf, w.exitWordsBuf, w.exitHeadBuf, w.exitNextBuf = nil, nil, nil, nil, nil
		w.exitInlHeadBuf, w.exitInlRunsBuf = nil, nil
		w.exitKidsBuf = nil
		w.exitInlinesBuf = nil
		w.goCallsBuf, w.callsBuf, w.cellsBuf, w.toldBuf = nil, nil, nil, nil
		w.rehomesBuf, w.rehomePinned, w.rehomeStack, w.rehomeSlots = nil, nil, nil, nil
		w.slotNodes = nil
		w.rangesBuf, w.rangesUsed = nil, 0
		w.amd64.a, w.amd64.labels, w.amd64.stubs, w.amd64.budgetStubs, w.amd64.budgetReal, w.amd64.stubFor, w.amd64.cold, w.amd64.coldItems, w.amd64.pool, w.amd64.poolTab = amd64.Asm{}, nil, nil, nil, nil, nil, nil, nil, nil, nil
		w.arm64.a, w.arm64.labels, w.arm64.stubs, w.arm64.budgetStubs, w.arm64.budgetReal, w.arm64.stubFor, w.arm64.cold, w.arm64.coldItems = arm64.Asm{}, nil, nil, nil, nil, nil, nil, nil
		w.arm64.code = nil
		w.arm64.goFails, w.arm64.exits, w.arm64.conts = nil, nil, nil
		w.amd64.goFails, w.amd64.exits, w.amd64.conts = nil, nil, nil
	}
}

// scratchUsed is what the last compile used of the scratch tables: of the
// assemblers' and the uses' and groups' lists, their lengths, of the
// others, as they are emptied for reuse, all they hold.
func (w *Workspace) scratchUsed() int {
	n := w.Bytes() - w.arenaBytes()
	n -= w.amd64.a.Bytes() + w.arm64.a.Bytes() + capBytes(w.arm64.code) + capBytes(w.xuses) + capBytes(w.gpool)
	n += w.amd64.a.Used() + w.arm64.a.Used() + len(w.arm64.code)
	n += w.xusesUsed*int(unsafe.Sizeof(xuse{})) + w.gpoolUsed*8
	n -= capBytes(w.arm64.goFails) + capBytes(w.amd64.goFails)
	n += len(w.arm64.goFails)*int(unsafe.Sizeof(a64GoFail{})) + len(w.amd64.goFails)*int(unsafe.Sizeof(goFail{}))
	n += (w.rangesUsed - cap(w.rangesBuf)) * int(unsafe.Sizeof(liveRange{}))
	return n
}

// UsedBytes is the memory the compile since the last rewind took from the
// workspace's arenas: its work, which jit's pool counts its cycles by.
func (w *Workspace) UsedBytes() int {
	return w.bools.UsedBytes() + w.bytes.UsedBytes() + w.ints.UsedBytes() + w.intSlices.UsedBytes() + w.int32s.UsedBytes() + w.words.UsedBytes() + w.sets.UsedBytes() + w.values.UsedBytes() + w.blocks.UsedBytes() +
		w.intervals.UsedBytes() + w.recs.UsedBytes() + w.gms.UsedBytes() + w.regEdges.UsedBytes() + w.ivRefs.UsedBytes() + w.locs.UsedBytes() + w.saved.UsedBytes() + w.exitNodes.UsedBytes() + w.asks.UsedBytes() +
		w.rehomePlans.UsedBytes() + w.liveOps.UsedBytes() + w.liveSets.UsedBytes() + w.rangeRefs.UsedBytes() + w.keepIvs.UsedBytes()
}

// arenaBytes is what the workspace's arenas keep.
func (w *Workspace) arenaBytes() int {
	return w.bools.Bytes() + w.bytes.Bytes() + w.ints.Bytes() + w.intSlices.Bytes() + w.int32s.Bytes() + w.words.Bytes() + w.sets.Bytes() + w.values.Bytes() + w.blocks.Bytes() +
		w.intervals.Bytes() + w.recs.Bytes() + w.gms.Bytes() + w.regEdges.Bytes() + w.ivRefs.Bytes() + w.locs.Bytes() + w.saved.Bytes() + w.exitNodes.Bytes() + w.asks.Bytes() +
		w.rehomePlans.Bytes() + w.liveOps.Bytes() + w.liveSets.Bytes() + w.rangeRefs.Bytes() + w.keepIvs.Bytes()
}

// CompileIn is Compile, in w.
func CompileIn(w *Workspace, f *ssa.Func, enc abi.Encoding) (*Code, error) {
	return CompileWith(w, f, enc, Settings())
}

// CompileWith is CompileIn, with the switches opts says, not the
// package's variables: for a compile prepared on one goroutine and made on
// another.
func CompileWith(w *Workspace, f *ssa.Func, enc abi.Encoding, opts Options) (*Code, error) {
	w.init()
	if runtime.GOARCH == "arm64" {
		c, err := compileARM64(w, f, enc, opts)
		if c != nil && opts.Annotate {
			// The SSA compiled, as amd64's code has it; arm64's code has
			// no marks.
			c.Listing = f.String()
		}
		return c, err
	}
	return compileAMD64(w, f, enc, opts)
}

// CompileAMD64In and CompileARM64In are CompileWith for amd64 and for
// arm64 whatever the host, in w: for a measure of a compile in a workspace
// its compiles before have grown (TestJITCompileWork).
func CompileAMD64In(w *Workspace, f *ssa.Func, enc abi.Encoding, opts Options) (*Code, error) {
	w.init()
	return compileAMD64(w, f, enc, opts)
}

func CompileARM64In(w *Workspace, f *ssa.Func, enc abi.Encoding, opts Options) (*Code, error) {
	w.init()
	return compileARM64(w, f, enc, opts)
}

// The core's tables, from its workspace if it has one.

func (c *core) bools(n int) []bool {
	if c.ws != nil {
		return c.ws.bools.Make(n)
	}
	return make([]bool, n)
}

// bytes is n zero bytes, from the workspace's arena if there is one.
func (c *core) bytes(n int) []byte {
	if c.ws != nil {
		return c.ws.bytes.Make(n)
	}
	return make([]byte, n)
}

func (c *core) ints(n int) []int {
	if c.ws != nil {
		return c.ws.ints.Make(n)
	}
	return make([]int, n)
}

func (c *core) intSlices(n int) [][]int {
	if c.ws != nil {
		return c.ws.intSlices.Make(n)
	}
	return make([][]int, n)
}

// liveOps and liveSets are blockLiveness's tables, and liveBuilder its
// builder of n slots' sets: the workspace's, if there is one.
func (c *core) liveOps(n int) []ir.LiveOp {
	if c.ws != nil {
		return c.ws.liveOps.Make(n)
	}
	return make([]ir.LiveOp, n)
}

func (c *core) liveSets(n int) []ir.LiveSet {
	if c.ws != nil {
		return c.ws.liveSets.Make(n)
	}
	return make([]ir.LiveSet, n)
}

func (c *core) liveBuilder(n int) *ir.LiveBuilder {
	if c.ws != nil {
		c.ws.live.Reset(n)
		return &c.ws.live
	}
	return ir.NewLiveBuilder(n)
}

func (c *core) int32s(n int) []int32 {
	if c.ws != nil {
		return c.ws.int32s.Make(n)
	}
	return make([]int32, n)
}

// groupPool is n words for allocate's groups, which it may grow: the
// workspace's, if there is one, which keepGroupPool gives back, as they
// are, not cleared.
func (c *core) groupPool(n int) []uint64 {
	if c.ws != nil {
		if cap(c.ws.gpool) < n {
			c.ws.gpool = make([]uint64, n, 2*n)
		}
		return c.ws.gpool[:n]
	}
	return make([]uint64, n)
}

func (c *core) keepGroupPool(s []uint64) {
	if c.ws != nil {
		c.ws.gpool, c.ws.gpoolUsed = s[:0], len(s)
	}
}

// rangeRefs, rangesBuf and keepRangesBuf are buildLiveRanges' tables, in
// the workspace if there is one: each value's place in the ranges, and
// the ranges, an empty list to append to and kept for the next compile.
func (c *core) rangeRefs(n int) []rangeRef {
	if c.ws != nil {
		return c.ws.rangeRefs.Make(n)
	}
	return make([]rangeRef, n)
}

func (c *core) keepIvSlice(n int) []keepIv {
	if c.ws != nil {
		return c.ws.keepIvs.Make(n)
	}
	return make([]keepIv, n)
}

func (c *core) appendKeepIv(s []keepIv, x keepIv) []keepIv {
	if c.ws != nil {
		return c.ws.keepIvs.Append(s, x)
	}
	return append(s, x)
}

func (c *core) rangesBuf() []liveRange {
	if c.ws != nil {
		return c.ws.rangesBuf[:0]
	}
	return nil
}

func (c *core) keepRangesBuf(s []liveRange) {
	if c.ws != nil {
		c.ws.rangesBuf, c.ws.rangesUsed = s[:0], len(s)
	}
}

// words is n zero words, a value set, from the workspace if there is one.
// It is not inlined: its callers are many and cold, and each inlined copy
// grew the package's code before the layout lock's next anchor (XJ).
//
//go:noinline
func (c *core) words(n int) valueSet {
	if c.ws != nil {
		return c.ws.words.Make(n)
	}
	return make(valueSet, n)
}

// appendInt and appendValue are append(s, x), growing s in the workspace
// if there is one.
func (c *core) appendInt(s []int, x int) []int {
	if c.ws != nil {
		return c.ws.ints.Append(s, x)
	}
	return append(s, x)
}

func (c *core) appendValue(s []*ssa.Value, v *ssa.Value) []*ssa.Value {
	if c.ws != nil {
		return c.ws.values.Append(s, v)
	}
	return append(s, v)
}

func (c *core) valueList(n int) []*ssa.Value {
	if c.ws != nil {
		return c.ws.values.Make(n)
	}
	return make([]*ssa.Value, n)
}

func (c *core) blockList(n int) []*ssa.Block {
	if c.ws != nil {
		return c.ws.blocks.Make(n)
	}
	return make([]*ssa.Block, n)
}

// xuseList is an empty list for allocate's uses in other blocks: the
// workspace's, if there is one, which keepXuses gives back.
func (c *core) xuseList() []xuse {
	if c.ws != nil {
		return c.ws.xuses[:0]
	}
	return nil
}

// keepList is an empty list for allocate's values of keeps and calls
// (kv): the workspace's, if there is one, which keepKeepList gives back,
// emptied.
func (c *core) keepList() []*ssa.Value {
	if c.ws != nil {
		return c.ws.kv[:0]
	}
	return nil
}

func (c *core) keepKeepList(s []*ssa.Value) {
	if c.ws != nil {
		clear(s)
		c.ws.kv = s[:0]
	}
}

func (c *core) keepXuses(s []xuse) {
	if c.ws != nil {
		c.ws.xuses, c.ws.xusesUsed = s[:0], len(s)
	}
}

func (c *core) intervalList(n int) []interval {
	if c.ws != nil {
		return c.ws.intervals.Make(n)
	}
	return make([]interval, n)
}

func (c *core) useRecs(n int) []useRec {
	if c.ws != nil {
		return c.ws.recs.Make(n)
	}
	return make([]useRec, n)
}

func (c *core) groupMembers(n int) []gmember {
	if c.ws != nil {
		return c.ws.gms.Make(n)
	}
	return make([]gmember, n)
}

func (c *core) intervalRefs(n int) []*interval {
	if c.ws != nil {
		return c.ws.ivRefs.Make(n)
	}
	return make([]*interval, n)
}

// appendSaved is append(s, v), growing s in the workspace if there is one.
func (c *core) appendSaved(s []saved, v saved) []saved {
	if c.ws != nil {
		return c.ws.saved.Append(s, v)
	}
	return append(s, v)
}

func (c *core) locList(n int) []loc {
	if c.ws != nil {
		return c.ws.locs.Make(n)
	}
	return make([]loc, n)
}

// exitNodeList is a table of n exitNodeInfos, by state slot node ID, all
// zero.
func (c *core) exitNodeList(n int) []exitNodeInfo {
	if c.ws != nil {
		return c.ws.exitNodes.Make(n)
	}
	return make([]exitNodeInfo, n)
}

// stateAsks is a table of n stateAsks, all zero (allocate's useStates).
func (c *core) stateAsks(n int) []stateAsk {
	if c.ws != nil {
		return c.ws.asks.Make(n)
	}
	return make([]stateAsk, n)
}

// slotWalker is the walk of states' slots' nodes the compile uses: the
// workspace's, whose tables the next compile keeps.
func (c *core) slotWalker() *ssa.SlotWalk {
	if c.walk == nil {
		c.walk = &c.ownWalk
		if c.ws != nil {
			c.walk = &c.ws.slotWalk
		}
	}
	return c.walk
}
