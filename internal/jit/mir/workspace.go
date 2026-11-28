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
	bools     arena.Arena[bool]
	ints      arena.Arena[int]
	int32s    arena.Arena[int32]
	words     arena.Arena[uint64]
	sets      arena.Arena[valueSet]
	values    arena.Arena[*ssa.Value]
	blocks    arena.Arena[*ssa.Block]
	intervals arena.Arena[interval]
	recs      arena.Arena[useRec]
	gms       arena.Arena[gmember]
	ivRefs    arena.Arena[*interval]
	locs      arena.Arena[loc]
	saved     arena.Arena[saved]
	exitNodes arena.Arena[exitNodeInfo]
	asks      arena.Arena[stateAsk]
	liveOps   arena.Arena[ir.LiveOp]
	liveSets  arena.Arena[ir.LiveSet]
	slotWalk  ssa.SlotWalk
	// live is the builder of allocate's block liveness's sets
	// (blockLiveness).
	live ir.LiveBuilder
	// laterUses is allocate's list of the states a block's uses meet.
	laterUses []laterUse
	sched     schedule
	// core is the compile's analysis, here for the size of it, and calls
	// the lists its calls' states are built from.
	core  core
	calls callScratch
	// xuses is allocate's list of uses in other blocks, kept from compile
	// to compile, and gpool its room for the phis' groups' members; of
	// each, what the last compile used.
	xuses                []xuse
	states               []*ssa.FrameState
	kv                   []*ssa.Value
	gpool                []uint64
	xusesUsed, gpoolUsed int
	// need is the most the compiles that ended in the collector's cycle
	// cycle used of the scratch tables (scratchUsed), and needBefore the
	// most of those of the cycle before: the tables keep what those
	// needed, as the arenas keep theirs (arena's RewindAt).
	need, needBefore int
	cycle            uint64
	ready            bool
	// What a compile's exit descriptions share (abi.ExitFrame) is built
	// here, then copied out once at its length (core's finishExits).
	exitWords    map[uint64]int32
	exitHeadBuf  []int32
	exitNextBuf  []int32
	exitSlotsBuf []abi.ExitSlot
	exitTreeBuf  []uint32
	exitKidsBuf  []uint32
	exitCrossBuf []int32
	exitWordsBuf []uint64
	// exitInlinesBuf is the frame's inlined callees' (abi.ExitFrame's
	// Inlines).
	exitInlinesBuf []abi.ExitInline
	// Each code generator's assembler and tables, including arm64's
	// buffer for encoding its instruction words as little-endian bytes.
	amd64 struct {
		c          compiler
		a          amd64.Asm
		labels     []amd64.Label
		stubs      map[stubKey]amd64.Label
		stubFor    []stub
		cold       []func()
		coldBudget []int
		pool       []poolConst
		poolTab    []int32
		goFails    []goFail
		exits      []*abi.ExitDescriptor
	}
	arm64 struct {
		c          a64Compiler
		a          arm64.Asm
		code       []byte
		labels     []arm64.Label
		stubs      map[stubKey]arm64.Label
		stubFor    []a64Stub
		cold       []func()
		coldBudget []int
		goFails    []a64GoFail
		exits      []*abi.ExitDescriptor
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
}

// callScratch is what the states of a compile's calls are built with: the
// records of one call as callState sorts them, and all of them so far
// (core's finishCalls).
type callScratch struct {
	refs, rest, out            []callRecord
	refRecs, restRecs, records []abi.CallRecord
}

// clearFuncs empties fs, dropping the closures it held, for reuse.
func clearFuncs(fs []func()) []func() {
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
	w.ints.KeepBig()
	w.int32s.KeepBig()
	w.words.KeepBig()
	w.sets.KeepBig()
	w.values.KeepBig()
	w.blocks.KeepBig()
	w.intervals.KeepBig()
	w.recs.KeepBig()
	w.gms.KeepBig()
	w.ivRefs.KeepBig()
	w.locs.KeepBig()
	w.saved.KeepBig()
	w.exitNodes.KeepBig()
	w.asks.KeepBig()
	w.liveOps.KeepBig()
	w.liveSets.KeepBig()
}

// Bytes is the memory the workspace keeps between compiles: its arenas'
// chunks, its move schedule's tables and its code generators' assemblers
// and tables.
func (w *Workspace) Bytes() int {
	n := w.bools.Bytes() + w.ints.Bytes() + w.int32s.Bytes() + w.words.Bytes() + w.sets.Bytes() + w.values.Bytes() + w.blocks.Bytes() +
		w.intervals.Bytes() + w.recs.Bytes() + w.gms.Bytes() + w.ivRefs.Bytes() + w.locs.Bytes() + w.saved.Bytes() + w.exitNodes.Bytes() + w.asks.Bytes() +
		w.liveOps.Bytes() + w.liveSets.Bytes() + w.live.Bytes()
	n += capBytes(w.calls.refs) + capBytes(w.calls.rest) + capBytes(w.calls.out) + capBytes(w.calls.refRecs) + capBytes(w.calls.restRecs) + capBytes(w.calls.records)
	n += capBytes(w.sched.moves) + capBytes(w.sched.steps) + capBytes(w.sched.readers) + capBytes(w.sched.writers) + capBytes(w.sched.reading) + capBytes(w.sched.ahead) + capBytes(w.sched.behind) + capBytes(w.xuses) + capBytes(w.states) + capBytes(w.kv) + capBytes(w.gpool)
	n += w.amd64.a.Bytes() + capBytes(w.amd64.labels) + capBytes(w.amd64.stubFor) + capBytes(w.amd64.cold) + capBytes(w.amd64.pool) + capBytes(w.amd64.poolTab)
	n += w.arm64.a.Bytes() + capBytes(w.arm64.code) + capBytes(w.arm64.labels) + capBytes(w.arm64.stubFor) + capBytes(w.arm64.cold)
	n += capBytes(w.arm64.goFails) + capBytes(w.amd64.goFails) + capBytes(w.amd64.exits) + capBytes(w.arm64.exits)
	// A map's entries, as their keys and values, at least.
	n += (len(w.amd64.stubs) + len(w.arm64.stubs)) * int(unsafe.Sizeof(stubKey{})+unsafe.Sizeof(amd64.Label(0)))
	n += len(w.exitWords) * 12
	n += capBytes(w.exitSlotsBuf) + capBytes(w.exitTreeBuf) + capBytes(w.exitKidsBuf) + capBytes(w.exitCrossBuf) + capBytes(w.exitWordsBuf) + capBytes(w.exitHeadBuf) + capBytes(w.exitNextBuf) + capBytes(w.exitInlinesBuf)
	return n
}

// capBytes is the memory s's backing array holds.
func capBytes[T any](s []T) int {
	var t T
	return cap(s) * int(unsafe.Sizeof(t))
}

// Rewind takes back everything a compile in the workspace used: RewindAt
// in the collector's cycle of the last compile.
func (w *Workspace) Rewind() { w.RewindAt(w.cycle) }

// RewindAt takes back everything a compile in the workspace used, which
// ended in the collector's cycle cycle, which the caller counts: the
// arenas and the scratch tables keep what the compiles of this cycle and
// the one before needed.
func (w *Workspace) RewindAt(cycle uint64) {
	w.bools.RewindAt(cycle)
	w.ints.RewindAt(cycle)
	w.int32s.RewindAt(cycle)
	w.words.RewindAt(cycle)
	w.sets.RewindAt(cycle)
	w.values.RewindAt(cycle)
	w.blocks.RewindAt(cycle)
	w.intervals.RewindAt(cycle)
	w.recs.RewindAt(cycle)
	w.gms.RewindAt(cycle)
	w.ivRefs.RewindAt(cycle)
	w.locs.RewindAt(cycle)
	w.saved.RewindAt(cycle)
	w.exitNodes.RewindAt(cycle)
	w.asks.RewindAt(cycle)
	w.liveOps.RewindAt(cycle)
	w.liveSets.RewindAt(cycle)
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
	if w.Bytes()-w.arenaBytes() > 2*max(w.need, w.needBefore) {
		w.sched, w.xuses, w.states, w.kv, w.gpool, w.xusesUsed, w.gpoolUsed = schedule{}, nil, nil, nil, nil, 0, 0
		w.calls = callScratch{}
		w.live = ir.LiveBuilder{}
		w.exitWords = nil
		w.exitSlotsBuf, w.exitTreeBuf, w.exitWordsBuf, w.exitHeadBuf, w.exitNextBuf = nil, nil, nil, nil, nil
		w.exitKidsBuf, w.exitCrossBuf = nil, nil
		w.exitInlinesBuf = nil
		w.amd64.a, w.amd64.labels, w.amd64.stubs, w.amd64.stubFor, w.amd64.cold, w.amd64.pool, w.amd64.poolTab = amd64.Asm{}, nil, nil, nil, nil, nil, nil
		w.arm64.a, w.arm64.labels, w.arm64.stubs, w.arm64.stubFor, w.arm64.cold = arm64.Asm{}, nil, nil, nil, nil
		w.arm64.code = nil
		w.arm64.goFails, w.arm64.exits = nil, nil
		w.amd64.goFails, w.amd64.exits = nil, nil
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
	return n
}

// arenaBytes is what the workspace's arenas keep.
func (w *Workspace) arenaBytes() int {
	return w.bools.Bytes() + w.ints.Bytes() + w.int32s.Bytes() + w.words.Bytes() + w.sets.Bytes() + w.values.Bytes() + w.blocks.Bytes() +
		w.intervals.Bytes() + w.recs.Bytes() + w.gms.Bytes() + w.ivRefs.Bytes() + w.locs.Bytes() + w.saved.Bytes() + w.exitNodes.Bytes() + w.asks.Bytes() +
		w.liveOps.Bytes() + w.liveSets.Bytes()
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

func (c *core) ints(n int) []int {
	if c.ws != nil {
		return c.ws.ints.Make(n)
	}
	return make([]int, n)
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

// stateList is an empty list for findLazy's states: the workspace's, if
// there is one, which keepStates gives back, emptied.
func (c *core) stateList() []*ssa.FrameState {
	if c.ws != nil {
		return c.ws.states[:0]
	}
	return nil
}

func (c *core) keepStates(s []*ssa.FrameState) {
	if c.ws != nil {
		clear(s)
		c.ws.states = s[:0]
	}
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
